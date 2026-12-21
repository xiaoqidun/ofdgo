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
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/gfxgo/svg"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/ooxgo"
)

// OOXML与OFD物理度量换算基准、光栅分辨率及DOCX块类型常量
const (
	ooxMMPerPt           = 25.4 / 72.0
	ooxPtPerMM           = 72.0 / 25.4
	ooxDefaultWidthPt    = 595.28
	ooxDefaultHeightPt   = 841.89
	ooxSVGFallbackDPI    = 300.0
	ooxStampRasterDPI    = 300.0
	ooxSVGMaxRasterDim   = 4096
	ooxDocxBlockLine     = uint8(0)
	ooxDocxBlockTable    = uint8(1)
	ooxDocxBlockImage    = uint8(2)
	ooxDocxBlockShape    = uint8(3)
	ooxVertPunctNormal   = uint8(0)
	ooxVertPunctRotate90 = uint8(1)
	ooxVertPunctTopRight = uint8(2)
)

// ErrOOXPassword 表示受加密保护的Office文档需要正确的解密口令
var (
	ErrOOXPassword    = errors.New("office password required")
	ooxCFBMagic       = [8]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	errOOXSVGFallback = errors.New("oox svg raster fallback")
	ooxPatternBits    = map[string][8]uint8{
		"pct5":       {0x80, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00},
		"pct10":      {0x80, 0x00, 0x08, 0x00, 0x80, 0x00, 0x08, 0x00},
		"pct20":      {0x88, 0x00, 0x22, 0x00, 0x88, 0x00, 0x22, 0x00},
		"pct25":      {0xAA, 0x00, 0x55, 0x00, 0xAA, 0x00, 0x55, 0x00},
		"pct30":      {0xAA, 0x44, 0xAA, 0x11, 0xAA, 0x44, 0xAA, 0x11},
		"pct40":      {0xAA, 0x55, 0xAA, 0x22, 0xAA, 0x55, 0xAA, 0x88},
		"pct50":      {0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55},
		"pct60":      {0x55, 0xAA, 0x55, 0xDD, 0x55, 0xAA, 0x55, 0x77},
		"pct70":      {0x55, 0xBB, 0x55, 0xEE, 0x55, 0xBB, 0x55, 0xEE},
		"pct75":      {0x55, 0xFF, 0xAA, 0xFF, 0x55, 0xFF, 0xAA, 0xFF},
		"pct80":      {0x77, 0xFF, 0xDD, 0xFF, 0x77, 0xFF, 0xDD, 0xFF},
		"pct90":      {0x7F, 0xFF, 0xF7, 0xFF, 0x7F, 0xFF, 0xF7, 0xFF},
		"horz":       {0xFF, 0x00, 0x00, 0x00, 0xFF, 0x00, 0x00, 0x00},
		"ltHorz":     {0xFF, 0x00, 0x00, 0x00, 0xFF, 0x00, 0x00, 0x00},
		"dkHorz":     {0xFF, 0xFF, 0x00, 0x00, 0xFF, 0xFF, 0x00, 0x00},
		"narHorz":    {0xFF, 0x00, 0xFF, 0x00, 0xFF, 0x00, 0xFF, 0x00},
		"dashHorz":   {0xF0, 0x00, 0x00, 0x00, 0x0F, 0x00, 0x00, 0x00},
		"vert":       {0x88, 0x88, 0x88, 0x88, 0x88, 0x88, 0x88, 0x88},
		"ltVert":     {0x88, 0x88, 0x88, 0x88, 0x88, 0x88, 0x88, 0x88},
		"dkVert":     {0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC},
		"narVert":    {0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA},
		"dashVert":   {0x80, 0x80, 0x80, 0x80, 0x08, 0x08, 0x08, 0x08},
		"dnDiag":     {0x88, 0x44, 0x22, 0x11, 0x88, 0x44, 0x22, 0x11},
		"ltDnDiag":   {0x88, 0x44, 0x22, 0x11, 0x88, 0x44, 0x22, 0x11},
		"dkDnDiag":   {0xCC, 0x66, 0x33, 0x99, 0xCC, 0x66, 0x33, 0x99},
		"wdDnDiag":   {0xE0, 0x70, 0x38, 0x1C, 0x0E, 0x07, 0x83, 0xC1},
		"dashDnDiag": {0x80, 0x40, 0x20, 0x10, 0x00, 0x00, 0x00, 0x00},
		"upDiag":     {0x11, 0x22, 0x44, 0x88, 0x11, 0x22, 0x44, 0x88},
		"ltUpDiag":   {0x11, 0x22, 0x44, 0x88, 0x11, 0x22, 0x44, 0x88},
		"dkUpDiag":   {0x33, 0x66, 0xCC, 0x99, 0x33, 0x66, 0xCC, 0x99},
		"wdUpDiag":   {0x07, 0x0E, 0x1C, 0x38, 0x70, 0xE0, 0xC1, 0x83},
		"dashUpDiag": {0x00, 0x00, 0x00, 0x00, 0x10, 0x20, 0x40, 0x80},
		"cross":      {0xFF, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
		"diagCross":  {0x81, 0x42, 0x24, 0x18, 0x18, 0x24, 0x42, 0x81},
		"smGrid":     {0xFF, 0x88, 0x88, 0x88, 0xFF, 0x88, 0x88, 0x88},
		"lgGrid":     {0xFF, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
		"dotGrid":    {0xAA, 0x80, 0x00, 0x80, 0x00, 0x80, 0x00, 0x80},
		"smCheck":    {0xCC, 0xCC, 0x33, 0x33, 0xCC, 0xCC, 0x33, 0x33},
		"lgCheck":    {0xF0, 0xF0, 0xF0, 0xF0, 0x0F, 0x0F, 0x0F, 0x0F},
		"smConfetti": {0x40, 0x04, 0x00, 0x80, 0x08, 0x20, 0x02, 0x10},
		"lgConfetti": {0xC0, 0xC0, 0x0C, 0x0C, 0x30, 0x30, 0x03, 0x03},
		"horzBrick":  {0xFF, 0x80, 0x80, 0x80, 0xFF, 0x08, 0x08, 0x08},
		"diagBrick":  {0x81, 0x42, 0x24, 0x18, 0x08, 0x04, 0x02, 0x01},
		"solidDmnd":  {0x10, 0x38, 0x7C, 0xFE, 0x7C, 0x38, 0x10, 0x00},
		"openDmnd":   {0x10, 0x28, 0x44, 0x82, 0x44, 0x28, 0x10, 0x00},
		"dotDmnd":    {0x82, 0x00, 0x28, 0x00, 0x82, 0x00, 0x28, 0x00},
		"plaid":      {0xAA, 0x55, 0xAA, 0x55, 0xF0, 0xF0, 0xF0, 0xF0},
		"sphere":     {0x38, 0x7C, 0xEE, 0xFE, 0xFE, 0x7C, 0x38, 0x00},
		"weave":      {0x88, 0x54, 0x22, 0x11, 0x28, 0x44, 0x82, 0x11},
		"divot":      {0x00, 0x40, 0x20, 0x40, 0x00, 0x04, 0x02, 0x04},
		"shingle":    {0x81, 0x41, 0x22, 0x14, 0x08, 0x10, 0x20, 0xC0},
		"wave":       {0x00, 0x38, 0x44, 0x82, 0x01, 0x38, 0x44, 0x82},
		"trellis":    {0xFF, 0x66, 0xFF, 0x99, 0xFF, 0x66, 0xFF, 0x99},
		"zigZag":     {0x81, 0x42, 0x24, 0x18, 0x81, 0x42, 0x24, 0x18},
	}
)

// ooxImportConfig 配置OOXML按需选页下推参数
type ooxImportConfig struct {
	pages     []int
	pageRange string
}

// ooxImportInput 为OOXML随机读取提供支持取消Context动态切换的封装
type ooxImportInput struct {
	mu    sync.RWMutex
	ctx   context.Context
	input *Input
}

// ooxFontKey 按字体内容摘要与集合面索引去重内嵌SFNT字体
type ooxFontKey struct {
	hash  [32]byte
	index int
}

// ooxFontPtrKey 按字体字节首地址、长度与集合面索引提供O(1)快路径去重键
type ooxFontPtrKey struct {
	ptr   *byte
	size  int
	index int
}

// ooxExtFontKey 按字体族与粗斜体样式去重命名外部字体
type ooxExtFontKey struct {
	family string
	bold   bool
	italic bool
}

// ooxImportedFont 保存注册至OFD编辑器的字体标识与度量信息
type ooxImportedFont struct {
	id      string
	metrics FontMetrics
}

// ooxCachedImage 缓存已注册OFD图像资源的标识与原始像素尺寸
type ooxCachedImage struct {
	id string
	w  int
	h  int
}

// ooxGroupFrame 保存场景遍历过程中的累计仿射矩阵、累计不透明度与组级视觉效果
type ooxGroupFrame struct {
	matrix  gfxgo.Matrix
	opacity float64
	effects *ooxgo.SceneEffects
}

// ooxClipEntry 保存已变换至页面毫米坐标系的矢量裁剪路径与填充规则
type ooxClipEntry struct {
	path    gfxgo.Path
	evenOdd bool
}

// ooxPendingLink 保存页面中待写入标准OFD链接注解的超链接区域与目标
type ooxPendingLink struct {
	box        Box
	uri        string
	targetPage int
}

// ooxVertSlot 保存竖排模式下单个字形的纵坐标槽位用于竖排装饰线与着重号对齐
type ooxVertSlot struct {
	r       rune
	topY    float64
	botY    float64
	centerY float64
}

// ooxPlannedGlyph 保存SceneText单个字形预计算后的定位坐标、旋转方向与彩色图层变换矩阵
type ooxPlannedGlyph struct {
	glyph     ooxgo.SceneGlyph
	posPt     gfxgo.Point
	advPt     float64
	charDir   int
	colorMat  gfxgo.Matrix
	bmpRect   gfxgo.Rect
	hasColor  bool
	hasBitmap bool
}

// ooxSVGTarget 实现gfxgo.Target将嵌入式SVG矢量场景直接转换为原生OFD路径与图像对象
type ooxSVGTarget struct {
	ctx       context.Context
	session   *ooxImportSession
	baseMatMM gfxgo.Matrix
	matStack  []gfxgo.Matrix
	opStack   []float64
	clipStack []ooxClipEntry
	clipDepth []int
	objects   []GraphicObject
	fallback  bool
}

// ooxImportSession 实现DOCX/XLSX/PPTX按页渐进导入与懒加载编辑会话
type ooxImportSession struct {
	input             *Input
	inputReader       *ooxImportInput
	ooxReader         *ooxgo.Reader
	ooxRenderer       *ooxgo.Renderer
	editor            *Editor
	renderer          *Renderer
	runtime           *Runtime
	options           ImportOptions
	cfg               ooxImportConfig
	format            string
	docID             string
	encryptionOptions *EncryptionOptions
	sourcePages       []int
	globalToLocal     map[int]int
	selectedOnly      bool
	pageIDs           []string
	ready             []bool
	fontsByData       map[ooxFontKey]*ooxImportedFont
	fontsByPtr        map[ooxFontPtrKey]*ooxImportedFont
	fontDataKeep      [][]byte
	fontsByExt        map[ooxExtFontKey]*ooxImportedFont
	imagesByHash      map[[32]byte]ooxCachedImage
	report            ImportReport
	syncMu            *sync.RWMutex
	live              *pdfLiveReader
	targetSync        *pdfLiveReader
	err               error
	finished          bool
	transferred       bool
}

// ooxExportTable 保存从OFDGo.Table标引或几何网格识别提取出的页面结构化表格及占用区域
type ooxExportTable struct {
	table     Table
	framePt   gfxgo.Rect
	objectIDs map[string]bool
	fontNames map[string]string
	anchors   [][]int
	order     int
}

// ooxExtractedText 保存从OFD页面提取出的可编辑文本图元与排版属性（坐标单位pt）
type ooxExtractedText struct {
	text       string
	bounds     gfxgo.Rect
	fontFamily string
	fontSize   float64
	bold       bool
	italic     bool
	underline  bool
	strikeout  bool
	rotation   float64
	color      gfxgo.Color
	linkURI    string
	order      int
}

// ooxExtractedPath 保存从OFD页面提取出的矢量形状、自定义路径或线段图元（坐标单位pt）
type ooxExtractedPath struct {
	bounds      gfxgo.Rect
	preset      string
	path        gfxgo.Path
	custom      bool
	isLine      bool
	p0          gfxgo.Point
	p1          gfxgo.Point
	rotation    float64
	cornerRatio float64
	fill        *ooxgo.ScenePaint
	stroke      *ooxgo.SceneStroke
	order       int
}

// ooxExtractedImage 保存从OFD页面提取出的位图数据、裁剪翻转旋转属性与布局位置（坐标单位pt）
type ooxExtractedImage struct {
	bounds   gfxgo.Rect
	rotation float64
	flipH    bool
	flipV    bool
	crop     gfxgo.Rect
	data     []byte
	format   string
	linkURI  string
	isStamp  bool
	order    int
}

// ooxExtractedPage 汇总单页OFD提取出的尺寸、原点偏移、表格、文字、路径、图像与外链信息
type ooxExtractedPage struct {
	originX float64
	originY float64
	width   float64
	height  float64
	tables  []ooxExportTable
	texts   []ooxExtractedText
	paths   []ooxExtractedPath
	images  []ooxExtractedImage
	links   []PageLink
}

// ooxPageCollector 实现PageVisitor以单遍遍历OFD页面并提取可编辑结构化图元
type ooxPageCollector struct {
	ctx      context.Context
	renderer *Renderer
	pageBox  Box
	links    []PageLink
	tables   []ooxExportTable
	texts    []ooxExtractedText
	paths    []ooxExtractedPath
	images   []ooxExtractedImage
	order    int
}

// ooxVisualLine 表示按阅读顺序聚合完成的单行视觉文本片段集合
type ooxVisualLine struct {
	bounds    gfxgo.Rect
	items     []ooxExtractedText
	text      string
	fontSize  float64
	boldRatio float64
	minOrder  int
	maxOrder  int
}

// ooxDocxBlockItem 表示DOCX页面按纵坐标排序的统一流式块（文本行、表格、图片或矢量图形）
type ooxDocxBlockItem struct {
	kind  uint8
	y     float64
	line  *ooxVisualLine
	table *ooxExportTable
	image *ooxExtractedImage
	shape *ooxExtractedPath
}

// ooxGridSeg 表示用于几何表格重建的水平或垂直基准线段（坐标单位pt）
type ooxGridSeg struct {
	horiz  bool
	pos    float64
	start  float64
	end    float64
	pathID int
	stroke *ooxgo.SceneStroke
}

// ooxSheetSpan 表示XLSX散落文本行分列与全局X坐标对齐用的逻辑单元格片段
type ooxSheetSpan struct {
	minX  float64
	text  string
	items []ooxExtractedText
}

// ooxPPTXZItem 表示PPTX页面按原始Z-Order统一归并排序的单个图元引用
type ooxPPTXZItem struct {
	kind  uint8
	order int
	index int
}

// ooxDocxHFResult 保存多页文档检测出的页眉页脚模板与各页应剔除的正文行索引
type ooxDocxHFResult struct {
	headerText string
	footerText string
	skipByPage map[int]map[int]bool
}

// wrapOOXOpenError 将底层OOXML加密或口令错误联合包装为ErrOOXPassword与通用凭据错误
// 入参: err 打开Office文档返回的错误, hasPassword 是否提供了非空口令
// 返回: error 包装后的错误
func wrapOOXOpenError(err error, hasPassword bool) error {
	if errors.Is(err, ooxgo.ErrEncrypted) {
		credErr := ErrCredentialsRequired
		if hasPassword {
			credErr = ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %w: %v", ErrOOXPassword, credErr, err)
	}
	if errors.Is(err, ooxgo.ErrInvalidPassword) {
		return fmt.Errorf("%w: %w: %v", ErrOOXPassword, ErrInvalidCredentials, err)
	}
	return err
}

// ooxFormatString 将ooxgo格式标识映射为ofdgo标准格式常量
// 入参: format ooxgo格式标识
// 返回: string ofdgo标准格式常量
func ooxFormatString(format string) string {
	switch format {
	case ooxgo.FormatDOCX:
		return FormatDOCX
	case ooxgo.FormatXLSX:
		return FormatXLSX
	case ooxgo.FormatPPTX:
		return FormatPPTX
	default:
		return ""
	}
}

// ooxArchiveHasMainPart 校验OPC压缩包是否实际包含对应Office格式的主文档目录部件，防止残缺假包误判
// 入参: archive 已打开的ZIP阅读器, format ofdgo标准Office格式常量
// 返回: bool 是否存在真实主文档目录文件
func ooxArchiveHasMainPart(archive *zip.Reader, format string) bool {
	if archive == nil {
		return false
	}
	var prefix string
	switch format {
	case FormatDOCX:
		prefix = "word/"
	case FormatXLSX:
		prefix = "xl/"
	case FormatPPTX:
		prefix = "ppt/"
	default:
		return false
	}
	for _, f := range archive.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".xml") {
			return true
		}
	}
	return false
}

// newOOXImport 建立Office文档页面索引、元数据与书签大纲，不提前转换页面图元
// 入参: ctx 取消Context, input 调用方持有的随机输入源, options 导入选项
// 返回: *ooxImportSession 渐进导入会话, error 读取、解密或校验错误
func newOOXImport(ctx context.Context, input *Input, options ImportOptions) (*ooxImportSession, error) {
	return newOOXImportWithConfig(ctx, input, options, ooxImportConfig{})
}

// importOOXForConvert 在Convert路径下前置校验页码并按需下推至OOXML导入，跳过未选页转换
// 入参: ctx 取消Context, input 随机输入源, options 导入选项, pages 零基页索引, pageRange 一基页码表达式
// 返回: *Editor 编辑文档, ImportReport 导入报告, bool 是否已下推完成选页, error 导入或页码校验错误
func importOOXForConvert(ctx context.Context, input *Input, options ImportOptions, pages []int, pageRange string) (*Editor, ImportReport, bool, error) {
	hasSelection := len(pages) > 0 || strings.TrimSpace(pageRange) != ""
	session, err := newOOXImportWithConfig(ctx, input, options, ooxImportConfig{
		pages:     pages,
		pageRange: pageRange,
	})
	if err != nil {
		return nil, ImportReport{}, hasSelection, err
	}
	defer session.Close()
	editor, report, err := session.Finish(ctx)
	return editor, report, hasSelection, err
}

// newOOXImportWithConfig 建立Office文档导入会话并支持按需选页下推
// 入参: ctx 取消Context, input 调用方持有的随机输入源, options 导入选项, cfg 选页配置
// 返回: *ooxImportSession 渐进导入会话, error 读取、解密或初始化错误
func newOOXImportWithConfig(ctx context.Context, input *Input, options ImportOptions, cfg ooxImportConfig) (*ooxImportSession, error) {
	if options.Runtime == nil {
		options.Runtime, _ = NewRuntime(RuntimeOptions{})
	}
	ctx = options.Runtime.context(ctx)
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("missing Office source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return nil, fmt.Errorf("invalid Office fallback raster DPI")
	}
	if options.DocumentIndex != 0 {
		return nil, fmt.Errorf("Office input does not support document index")
	}
	renderer := NewRenderer(&Reader{runtime: options.Runtime}, options.RendererOptions...)
	if err := renderer.compatibility.Validate(); err != nil {
		return nil, err
	}
	keep := false
	options.Password = slices.Clone(options.Password)
	defer func() {
		if !keep {
			clear(options.Password)
		}
	}()
	progress := editorProgress(options.OnProgress).withContext(ctx)
	if err := progress.report("open", 0, 0); err != nil {
		return nil, err
	}
	inputReader := &ooxImportInput{ctx: ctx, input: input}
	openOpts := make([]ooxgo.ReaderOption, 0, 3)
	if len(options.Password) > 0 {
		pwCopy := slices.Clone(options.Password)
		openOpts = append(openOpts, ooxgo.WithPassword(pwCopy))
		clear(pwCopy)
	}
	if options.Strict {
		openOpts = append(openOpts, ooxgo.WithStrict(true))
	}
	if len(renderer.fontDirs) > 0 || len(renderer.fontFS) > 0 {
		openOpts = append(openOpts, ooxgo.WithFonts(ooxgo.FontOptions{Lookup: ooxBuildFontLookup(renderer)}))
	}
	ooxReader, err := ooxgo.Open(inputReader, input.Size(), openOpts...)
	if err != nil {
		return nil, wrapOOXOpenError(err, len(options.Password) > 0)
	}
	defer func() {
		if !keep {
			_ = ooxReader.Close()
		}
	}()
	ooxRenderer, err := ooxgo.NewRenderer(ooxReader, ooxgo.RenderOptions{})
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			_ = ooxRenderer.Close()
		}
	}()
	totalPages, err := ooxReader.PageCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Office page count: %w", err)
	}
	if totalPages <= 0 {
		return nil, fmt.Errorf("Office document contains no pages")
	}
	selected := cfg.pages
	hasSelection := len(cfg.pages) > 0 || strings.TrimSpace(cfg.pageRange) != ""
	if strings.TrimSpace(cfg.pageRange) != "" {
		selected, err = ParsePageRange(cfg.pageRange, totalPages)
		if err != nil {
			return nil, err
		}
	}
	indices, err := exportPageIndices(totalPages, selected)
	if err != nil {
		return nil, err
	}
	editor := NewEditor()
	defer func() {
		if !keep {
			_ = editor.Close()
		}
	}()
	editor.runtime = options.Runtime
	editor.SetCompatibility(renderer.Compatibility())
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	actualFormat := ooxFormatString(ooxReader.Format())
	if actualFormat == "" {
		actualFormat = FormatDOCX
	}
	if err := progress.report("pages", 0, len(indices)); err != nil {
		return nil, err
	}
	globalToLocal := make(map[int]int, len(indices))
	pageIDs := make([]string, len(indices))
	for i, srcIdx := range indices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wPt, hPt, sErr := ooxRenderer.PageSize(ctx, srcIdx)
		if sErr != nil || !finite(wPt) || !finite(hPt) || wPt <= 0 || hPt <= 0 {
			wPt, hPt = ooxDefaultWidthPt, ooxDefaultHeightPt
		}
		if _, err := editor.AddPage(wPt*ooxMMPerPt, hPt*ooxMMPerPt); err != nil {
			return nil, err
		}
		pageIDs[i] = editor.pages[i].ID
		globalToLocal[srcIdx] = i
		if err := progress.report("pages", i+1, len(indices)); err != nil {
			return nil, err
		}
	}
	if props, err := ooxReader.Properties(); err == nil {
		applyOOXProperties(&editor.Info, props)
	}
	session := &ooxImportSession{
		input:         input,
		inputReader:   inputReader,
		ooxReader:     ooxReader,
		ooxRenderer:   ooxRenderer,
		editor:        editor,
		renderer:      renderer,
		runtime:       options.Runtime,
		options:       options,
		cfg:           cfg,
		format:        actualFormat,
		docID:         editor.Info.DocID,
		sourcePages:   indices,
		globalToLocal: globalToLocal,
		selectedOnly:  hasSelection && len(indices) < totalPages,
		pageIDs:       pageIDs,
		ready:         make([]bool, len(indices)),
		fontsByData:   make(map[ooxFontKey]*ooxImportedFont),
		fontsByPtr:    make(map[ooxFontPtrKey]*ooxImportedFont),
		fontsByExt:    make(map[ooxExtFontKey]*ooxImportedFont),
		imagesByHash:  make(map[[32]byte]ooxCachedImage),
		report:        ImportReport{InputFormat: actualFormat, Documents: 1},
		syncMu:        &sync.RWMutex{},
	}
	if err := session.importOutlines(ctx); err != nil {
		return nil, err
	}
	if err := progress.report("convert", 0, len(indices)); err != nil {
		return nil, err
	}
	keep = true
	return session, nil
}

// ooxBuildFontLookup 将Renderer配置的自定义字体目录与字体文件系统桥接为ooxgo.FontLookupFunc
// 入参: r 配置了自定义字体源的渲染器
// 返回: ooxgo.FontLookupFunc 字体查找回调
func ooxBuildFontLookup(r *Renderer) ooxgo.FontLookupFunc {
	type loadedFont struct {
		data []byte
		sfnt *basefont.SFNT
	}
	var mu sync.Mutex
	cache := make(map[fontSourceKey]*loadedFont)
	loadKey := func(key fontSourceKey) *loadedFont {
		mu.Lock()
		if entry, ok := cache[key]; ok {
			mu.Unlock()
			return entry
		}
		mu.Unlock()
		data, err := r.readFontSourceKey(key)
		var entry *loadedFont
		if err == nil && len(data) > 0 {
			sfnt, _ := basefont.ParseSFNT(data)
			entry = &loadedFont{data: data, sfnt: sfnt}
		} else {
			entry = &loadedFont{}
		}
		mu.Lock()
		cache[key] = entry
		mu.Unlock()
		return entry
	}
	collectCustom := func(names []string, bold, italic bool) []fontSource {
		var sources []fontSource
		seen := make(map[fontSourceKey]bool)
		for _, dir := range r.fontDirs {
			for _, match := range r.matchFontFiles(dir, names, bold, italic) {
				sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
			}
		}
		for idx := range r.fontFS {
			for _, match := range r.matchFontFS(idx, names, bold, italic) {
				sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFS, index: idx, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
			}
		}
		sortFontSources(sources)
		return sources
	}
	return func(q ooxgo.FontQuery) ([]byte, int, error) {
		var names []string
		if fam := strings.TrimSpace(q.Family); fam != "" {
			names = []string{fam}
		}
		tryList := func(sources []fontSource, requireRune bool) ([]byte, int, bool) {
			for _, src := range sources {
				key := fontSourceKey{kind: src.kind, index: src.index, face: src.face, name: src.name}
				entry := loadKey(key)
				if entry == nil || len(entry.data) == 0 {
					continue
				}
				if requireRune && q.Rune != 0 && entry.sfnt != nil && entry.sfnt.GlyphIndex(q.Rune) == 0 {
					continue
				}
				faceIdx := 0
				if len(entry.data) >= 4 && string(entry.data[:4]) == "ttcf" {
					faceIdx = src.face
				}
				return entry.data, faceIdx, true
			}
			return nil, 0, false
		}
		if len(names) > 0 {
			matched := collectCustom(names, q.Bold, q.Italic)
			if data, idx, ok := tryList(matched, q.Rune != 0); ok {
				return data, idx, nil
			}
			if q.Rune == 0 {
				if data, idx, ok := tryList(matched, false); ok {
					return data, idx, nil
				}
			}
		}
		if q.Rune != 0 {
			allCustom := collectCustom(nil, q.Bold, q.Italic)
			if data, idx, ok := tryList(allCustom, true); ok {
				return data, idx, nil
			}
		}
		return nil, 0, nil
	}
}

// ooxContextError 判断错误或Context是否属于取消或超时状态
// 入参: ctx 取消Context, err 待检错误
// 返回: bool 是否因取消或超时终止
func ooxContextError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil)
}

// applyOOXProperties 将ooxgo.DocProperties元数据映射写入OFD DocInfo
// 入参: info 目标OFD文档信息, props 源OOXML属性
func applyOOXProperties(info *DocInfo, props ooxgo.DocProperties) {
	if info == nil {
		return
	}
	if v := strings.TrimSpace(props.Title); v != "" {
		info.Title = v
	}
	if v := strings.TrimSpace(props.Creator); v != "" {
		info.Author = v
	}
	if v := strings.TrimSpace(props.Subject); v != "" {
		info.Subject = v
	}
	if v := strings.TrimSpace(props.Description); v != "" {
		info.Abstract = v
	}
	if v := xpsCoreDate(props.Created); v != "" {
		info.CreationDate = v
	}
	if v := xpsCoreDate(props.Modified); v != "" {
		info.ModDate = v
	}
	if raw := strings.TrimSpace(props.Keywords); raw != "" {
		var keywords []string
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == '，' || r == '；' }) {
			if kw := strings.TrimSpace(part); kw != "" {
				keywords = append(keywords, kw)
			}
		}
		if len(keywords) > 0 {
			info.Keywords = keywords
		}
	}
}

// ooxCombineMatrix 合并外层与局部gfxgo仿射矩阵，自动忽略零矩阵与单位矩阵
// 入参: parent 外层矩阵, local 局部矩阵
// 返回: gfxgo.Matrix 合成后的仿射矩阵
func ooxCombineMatrix(parent, local gfxgo.Matrix) gfxgo.Matrix {
	if parent.IsZero() {
		parent = gfxgo.Identity()
	}
	if local.IsZero() || local.IsIdentity() {
		return parent
	}
	if parent.IsIdentity() {
		return local
	}
	return parent.Mul(local)
}

// ooxClampOpacity 将不透明度规范化至(0,1]区间，非正数视为默认不透明1.0
// 入参: v 原始不透明度
// 返回: float64 规范化不透明度
func ooxClampOpacity(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 1.0
	}
	if v >= 1.0 {
		return 1.0
	}
	return v
}

// ooxClampByte 将[0,1]浮点值夹紧量化为0至255整数通道值
// 入参: v 浮点通道值
// 返回: int 整数通道值
func ooxClampByte(v float64) int {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return int(math.Round(v * 255.0))
}

// ooxColorToFill 将非预乘gfxgo.Color及附加不透明度转换为OFD FillColor
// 入参: c 源颜色, opacity 附加不透明度
// 返回: *FillColor OFD填充颜色，全透明时返回nil
func ooxColorToFill(c gfxgo.Color, opacity float64) *FillColor {
	alpha := ooxClampByte(float64(c.A) * ooxClampOpacity(opacity))
	if alpha <= 0 {
		return nil
	}
	var alphaPtr *int
	if alpha < 255 {
		a := alpha
		alphaPtr = &a
	}
	return &FillColor{
		Value: fmt.Sprintf("%d %d %d", ooxClampByte(float64(c.R)), ooxClampByte(float64(c.G)), ooxClampByte(float64(c.B))),
		Alpha: alphaPtr,
	}
}

// ooxBuildShdSegments 将场景渐变色标排序并转换为OFD ShdSegment切片
// 入参: stops 原始色标, opacity 附加不透明度
// 返回: []ShdSegment 有序渐变分段
func ooxBuildShdSegments(stops []ooxgo.SceneGradientStop, opacity float64) []ShdSegment {
	if len(stops) == 0 {
		return nil
	}
	sorted := slices.Clone(stops)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Offset < sorted[j].Offset
	})
	segs := make([]ShdSegment, 0, len(sorted))
	prev := 0.0
	for i, st := range sorted {
		a := ooxClampByte(float64(st.Color.A) * ooxClampOpacity(opacity))
		var alphaPtr *int
		if a < 255 {
			av := a
			alphaPtr = &av
		}
		pos := min(max(st.Offset, 0.0), 1.0)
		if i > 0 && pos < prev {
			pos = prev
		}
		prev = pos
		segs = append(segs, ShdSegment{
			Position: pos,
			Color: ShdColor{
				Value: fmt.Sprintf("%d %d %d", ooxClampByte(float64(st.Color.R)), ooxClampByte(float64(st.Color.G)), ooxClampByte(float64(st.Color.B))),
				Alpha: alphaPtr,
			},
		})
	}
	return segs
}

// ooxSpreadToMapType 将场景渐变延展模式映射为OFD梯度MapType与正周期MapUnit
// 入参: spread 延展模式(0=Pad,1=Repeat,2=Reflect), unit 基准周期毫米长度
// 返回: string OFD映射类型, float64 OFD周期长度
func ooxSpreadToMapType(spread uint8, unit float64) (string, float64) {
	switch spread {
	case 1:
		return "Repeat", max(unit, 1e-4)
	case 2:
		return "Reflect", max(unit, 1e-4)
	default:
		return "Direct", 0
	}
}

// ooxTransformGlyphPaint 将1-EM空间COLR v1字形画刷经字形矩阵变换至文本局部pt空间并解析前景色标
// 入参: src 原始字形画刷, stopUseFg 各色标是否取前景色, fg 文本前景色, gm 1-EM到文本局部pt矩阵
// 返回: ooxgo.ScenePaint 变换后的场景画刷
func ooxTransformGlyphPaint(src *ooxgo.ScenePaint, stopUseFg []bool, fg gfxgo.Color, gm gfxgo.Matrix) ooxgo.ScenePaint {
	if src == nil {
		return ooxgo.ScenePaint{}
	}
	cp := *src
	if len(src.Stops) > 0 {
		stops := make([]ooxgo.SceneGradientStop, len(src.Stops))
		for i, st := range src.Stops {
			col := st.Color
			if i < len(stopUseFg) && stopUseFg[i] {
				col = gfxgo.Color{R: fg.R, G: fg.G, B: fg.B, A: fg.A * st.Color.A}
			}
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: col}
		}
		cp.Stops = stops
	}
	switch cp.Kind {
	case ooxgo.ScenePaintLinear:
		cp.Start = gm.TransformPoint(src.Start)
		cp.End = gm.TransformPoint(src.End)
	case ooxgo.ScenePaintRadial:
		cp.Start = gm.TransformPoint(src.Start)
		cp.End = gm.TransformPoint(src.End)
		p := gm.AffineParams()
		sc := 0.5 * (math.Hypot(p[0], p[1]) + math.Hypot(p[2], p[3]))
		cp.StartRadius = src.StartRadius * sc
		cp.Radius = src.Radius * sc
	case ooxgo.ScenePaintSweep:
		cp.Start = gm.TransformPoint(src.Start)
		p := gm.AffineParams()
		rot := math.Atan2(p[1], p[0])
		cp.StartAngle = src.StartAngle + rot
		cp.EndAngle = src.EndAngle + rot
	}
	return cp
}

// ooxBuildRadialShd 按奇异值分解构造精确支持双圆、椭圆、非等比变换与延展模式的OFD径向渐变填充
// 入参: startPt 起始焦点或内圆心pt, endPt 终止圆心pt, startRadiusPt 起始半径pt, radiusPt 终止半径pt, spread 延展模式, stops 色标, matMM 局部pt到页面mm矩阵, box 宿主外接框mm, opacity 附加不透明度
// 返回: *FillColor OFD径向渐变或退化纯色填充
func ooxBuildRadialShd(startPt, endPt gfxgo.Point, startRadiusPt, radiusPt float64, spread uint8, stops []ooxgo.SceneGradientStop, matMM gfxgo.Matrix, box Box, opacity float64) *FillColor {
	if len(stops) == 0 {
		return nil
	}
	if len(stops) == 1 || (radiusPt <= 1e-6 && startRadiusPt <= 1e-6) {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	params := matMM.AffineParams()
	a, b, c, d := params[0], params[1], params[2], params[3]
	xx := a*a + c*c
	yy := b*b + d*d
	xy := a*b + c*d
	major := (xx + yy + math.Hypot(xx-yy, 2*xy)) / 2
	det := a*d - b*c
	if !finite(major) || !finite(det) || major <= 1e-12 || math.Abs(det) <= 1e-12 {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	scale := math.Sqrt(major)
	ecc := math.Sqrt(max(0.0, 1.0-det*det/(major*major)))
	angle := math.Atan2(2*xy, xx-yy) * 90.0 / math.Pi
	if !finite(ecc) || ecc >= 1.0-1e-6 {
		ecc = 0
		angle = 0
		scale = 0.5 * (math.Hypot(a, b) + math.Hypot(c, d))
	} else if ecc <= 1e-6 {
		ecc = 0
		angle = 0
	}
	startR := max(startRadiusPt, 0.0) * scale
	endR := max(radiusPt, 0.0) * scale
	if !finite(startR) || !finite(endR) || (startR <= 1e-6 && endR <= 1e-6) {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	focus := startPt
	if startRadiusPt <= 1e-6 && radiusPt > 1e-6 {
		dx, dy := focus.X-endPt.X, focus.Y-endPt.Y
		if dist := math.Hypot(dx, dy); dist >= radiusPt*(1-1e-4) && dist > 1e-12 {
			s := radiusPt * (1 - 1e-3) / dist
			focus = gfxgo.Pt(endPt.X+dx*s, endPt.Y+dy*s)
		}
	}
	p0 := matMM.TransformPoint(focus)
	p1 := matMM.TransformPoint(endPt)
	segs := ooxBuildShdSegments(stops, opacity)
	if len(segs) < 2 {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	mapType, mapUnit := ooxSpreadToMapType(spread, max(math.Abs(endR-startR), max(endR, startR)))
	return &FillColor{
		RadialShd: &RadialShd{
			MapType:      mapType,
			MapUnit:      mapUnit,
			Eccentricity: ecc,
			Angle:        angle,
			Extend:       "3",
			StartPoint:   ofdCompactNumber(p0.X-box.X) + " " + ofdCompactNumber(p0.Y-box.Y),
			StartRadius:  startR,
			EndPoint:     ofdCompactNumber(p1.X-box.X) + " " + ofdCompactNumber(p1.Y-box.Y),
			EndRadius:    endR,
			Segment:      segs,
		},
	}
}

// ooxBuildPatternFill 将DrawingML预置图案转换为OFD原生矢量Pattern填充
// 入参: pattern 图案名称, fg 前景色, bg 背景色, opacity 附加不透明度
// 返回: *FillColor OFD图案填充
func ooxBuildPatternFill(pattern string, fg, bg gfxgo.Color, opacity float64) *FillColor {
	bits, ok := ooxPatternBits[pattern]
	if !ok {
		bits = ooxPatternBits["pct50"]
	}
	pixMM := 0.75 * ooxMMPerPt
	cellMM := 8.0 * pixMM
	var cellObjs []GraphicObject
	fillTrue := true
	strokeFalse := false
	if bgFill := ooxColorToFill(bg, opacity); bgFill != nil {
		cellObjs = append(cellObjs, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        formatCompactBox(Box{W: cellMM, H: cellMM}),
				Fill:            &fillTrue,
				Stroke:          &strokeFalse,
				FillColor:       bgFill,
				AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdCompactNumber(cellMM), ofdCompactNumber(cellMM), ofdCompactNumber(cellMM), ofdCompactNumber(cellMM)),
			},
		})
	}
	if fgFill := ooxColorToFill(fg, opacity); fgFill != nil {
		var pb []byte
		for y := 0; y < 8; y++ {
			mask := bits[y]
			if mask == 0 {
				continue
			}
			y0 := float64(y) * pixMM
			y1 := float64(y+1) * pixMM
			x := 0
			for x < 8 {
				if (mask>>(7-uint(x)))&1 == 0 {
					x++
					continue
				}
				xStart := x
				for x < 8 && (mask>>(7-uint(x)))&1 != 0 {
					x++
				}
				x0 := float64(xStart) * pixMM
				x1 := float64(x) * pixMM
				if len(pb) > 0 {
					pb = append(pb, ' ')
				}
				pb = append(pb, 'M', ' ')
				pb = appendCompactNumber(pb, x0)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y0)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x1)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y0)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x1)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y1)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x0)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y1)
				pb = append(pb, ' ', 'C')
			}
		}
		if len(pb) > 0 {
			cellObjs = append(cellObjs, GraphicObject{
				Type: "PathObject",
				PathObject: &PathObject{
					Boundary:        formatCompactBox(Box{W: cellMM, H: cellMM}),
					Fill:            &fillTrue,
					Stroke:          &strokeFalse,
					FillColor:       fgFill,
					AbbreviatedData: string(pb),
				},
			})
		}
	}
	if len(cellObjs) == 0 {
		return nil
	}
	return &FillColor{
		Pattern: &Pattern{
			Width:         cellMM,
			Height:        cellMM,
			XStep:         cellMM,
			YStep:         cellMM,
			ReflectMethod: "Normal",
			RelativeTo:    "Object",
			CellContent:   PatternContent{Objects: cellObjs},
		},
	}
}

// ooxResolveNoRotatePaint 当画刷声明RotWithShape=false且变换矩阵含旋转或翻转时将填充参数展开至未旋转页面坐标空间
// 入参: paint 场景画刷, matPt 局部pt到页面pt变换矩阵, worldBoundsPt 路径变换至页面pt空间后的轴对齐包围框
// 返回: ooxgo.ScenePaint 转换后画刷, gfxgo.Matrix 对应局部pt到页面mm矩阵, bool 是否执行了抵消旋转转换
func ooxResolveNoRotatePaint(paint ooxgo.ScenePaint, matPt gfxgo.Matrix, worldBoundsPt gfxgo.Rect) (ooxgo.ScenePaint, gfxgo.Matrix, bool) {
	scaleMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)
	matMM := scaleMM.Mul(matPt)
	if paint.RotWithShape == nil || *paint.RotWithShape {
		return paint, matMM, false
	}
	if paint.Kind == ooxgo.ScenePaintNone || paint.Kind == ooxgo.ScenePaintSolid || matPt.IsZero() || matPt.IsIdentity() {
		return paint, matMM, false
	}
	a := matPt.AffineParams()
	if math.Abs(a[1]) <= 1e-6 && math.Abs(a[2]) <= 1e-6 && a[0] > 0 && a[3] > 0 {
		return paint, matMM, false
	}
	if worldBoundsPt.Empty() {
		return paint, matMM, false
	}
	wp := paint
	wp.RotWithShape = nil
	switch paint.Kind {
	case ooxgo.ScenePaintLinear:
		dir := paint.End.Sub(paint.Start)
		u := gfxgo.Pt(1, 0)
		if dir.LenSq() > 1e-12 {
			u = dir.Norm()
		}
		wc := worldBoundsPt.Center()
		halfLen := 0.5 * (math.Abs(worldBoundsPt.Width()*u.X) + math.Abs(worldBoundsPt.Height()*u.Y))
		if halfLen <= 1e-6 {
			halfLen = 0.5
		}
		wp.Start = gfxgo.Pt(wc.X-u.X*halfLen, wc.Y-u.Y*halfLen)
		wp.End = gfxgo.Pt(wc.X+u.X*halfLen, wc.Y+u.Y*halfLen)
		wp.Bounds = worldBoundsPt
	case ooxgo.ScenePaintRadial:
		wc := worldBoundsPt.Center()
		ft := paint.FillToRect
		if ft[0] != 0 || ft[1] != 0 || ft[2] != 0 || ft[3] != 0 {
			fx := min(max(0.5*(ft[0]+(1.0-ft[2])), 0.0), 1.0)
			fy := min(max(0.5*(ft[1]+(1.0-ft[3])), 0.0), 1.0)
			wc = gfxgo.Pt(worldBoundsPt.Min.X+worldBoundsPt.Width()*fx, worldBoundsPt.Min.Y+worldBoundsPt.Height()*fy)
		}
		r := max(
			max(wc.Dist(worldBoundsPt.Min), wc.Dist(worldBoundsPt.Max)),
			max(wc.Dist(gfxgo.Pt(worldBoundsPt.Max.X, worldBoundsPt.Min.Y)), wc.Dist(gfxgo.Pt(worldBoundsPt.Min.X, worldBoundsPt.Max.Y))),
		)
		if r <= 1e-6 {
			r = 1
		}
		wp.Start = wc
		wp.End = wc
		wp.Radius = r
		wp.Bounds = worldBoundsPt
	case ooxgo.ScenePaintPathGradient, ooxgo.ScenePaintImage:
		wp.Bounds = worldBoundsPt
	}
	return wp, scaleMM, true
}

// ooxPaintToFillColor 将ScenePaint纯色、线性渐变、径向渐变、路径渐变或预置图案转换为OFD FillColor
// 入参: paint 场景画刷, matMM 局部pt到页面mm的仿射矩阵, box 宿主对象毫米外接框, opacity 附加不透明度
// 返回: *FillColor OFD填充节点
func ooxPaintToFillColor(paint ooxgo.ScenePaint, matMM gfxgo.Matrix, box Box, opacity float64) *FillColor {
	if paint.RotWithShape != nil && !*paint.RotWithShape && box.W > 0 && box.H > 0 {
		matPt := gfxgo.Scale(ooxPtPerMM, ooxPtPerMM).Mul(matMM)
		wbPt := gfxgo.RectXYWH(box.X*ooxPtPerMM, box.Y*ooxPtPerMM, box.W*ooxPtPerMM, box.H*ooxPtPerMM)
		paint, matMM, _ = ooxResolveNoRotatePaint(paint, matPt, wbPt)
	}
	switch paint.Kind {
	case ooxgo.ScenePaintSolid:
		return ooxColorToFill(paint.Color, opacity)
	case ooxgo.ScenePaintLinear:
		if len(paint.Stops) == 0 {
			return nil
		}
		if len(paint.Stops) == 1 {
			return ooxColorToFill(paint.Stops[0].Color, opacity)
		}
		p0 := matMM.TransformPoint(paint.Start)
		p1 := matMM.TransformPoint(paint.End)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		ex, ey := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(ex-sx, ey-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		segs := ooxBuildShdSegments(paint.Stops, opacity)
		if len(segs) < 2 {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		mapType, mapUnit := ooxSpreadToMapType(paint.Spread, dist)
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(ex) + " " + ofdCompactNumber(ey),
				Segment:    segs,
			},
		}
	case ooxgo.ScenePaintRadial:
		return ooxBuildRadialShd(paint.Start, paint.End, paint.StartRadius, paint.Radius, paint.Spread, paint.Stops, matMM, box, opacity)
	case ooxgo.ScenePaintSweep:
		if len(paint.Stops) == 0 {
			return nil
		}
		if len(paint.Stops) == 1 {
			return ooxColorToFill(paint.Stops[0].Color, opacity)
		}
		r := 10.0
		if !paint.Bounds.Empty() {
			if br := max(paint.Bounds.Width(), paint.Bounds.Height()) * 0.5; br > 1e-6 {
				r = br
			}
		}
		sp0 := gfxgo.Pt(paint.Start.X+math.Cos(paint.StartAngle)*r, paint.Start.Y+math.Sin(paint.StartAngle)*r)
		sp1 := gfxgo.Pt(paint.Start.X+math.Cos(paint.EndAngle)*r, paint.Start.Y+math.Sin(paint.EndAngle)*r)
		if sp0.Dist(sp1) <= 1e-4*r {
			sp0 = gfxgo.Pt(paint.Start.X-math.Cos(paint.StartAngle)*r, paint.Start.Y-math.Sin(paint.StartAngle)*r)
			sp1 = gfxgo.Pt(paint.Start.X+math.Cos(paint.StartAngle)*r, paint.Start.Y+math.Sin(paint.StartAngle)*r)
		}
		p0 := matMM.TransformPoint(sp0)
		p1 := matMM.TransformPoint(sp1)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		ex, ey := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(ex-sx, ey-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		segs := ooxBuildShdSegments(paint.Stops, opacity)
		if len(segs) < 2 {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		mapType, mapUnit := ooxSpreadToMapType(paint.Spread, dist)
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(ex) + " " + ofdCompactNumber(ey),
				Segment:    segs,
			},
		}
	case ooxgo.ScenePaintPathGradient:
		if len(paint.Stops) == 0 {
			return nil
		}
		if len(paint.Stops) == 1 {
			return ooxColorToFill(paint.Stops[0].Color, opacity)
		}
		b := paint.Bounds
		if b.Empty() {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		cx, cy := b.Center().X, b.Center().Y
		ft := paint.FillToRect
		if ft[0] != 0 || ft[1] != 0 || ft[2] != 0 || ft[3] != 0 {
			fx := min(max(0.5*(ft[0]+(1.0-ft[2])), 0.0), 1.0)
			fy := min(max(0.5*(ft[1]+(1.0-ft[3])), 0.0), 1.0)
			cx = b.Min.X + b.Width()*fx
			cy = b.Min.Y + b.Height()*fy
		}
		maxDist := 0.0
		for _, corner := range [4]gfxgo.Point{{X: b.Min.X, Y: b.Min.Y}, {X: b.Max.X, Y: b.Min.Y}, {X: b.Max.X, Y: b.Max.Y}, {X: b.Min.X, Y: b.Max.Y}} {
			if d := math.Hypot(corner.X-cx, corner.Y-cy); d > maxDist {
				maxDist = d
			}
		}
		if maxDist <= 1e-6 {
			return ooxColorToFill(paint.Stops[len(paint.Stops)-1].Color, opacity)
		}
		center := gfxgo.Pt(cx, cy)
		return ooxBuildRadialShd(center, center, 0, maxDist, paint.Spread, paint.Stops, matMM, box, opacity)
	case ooxgo.ScenePaintPattern:
		return ooxBuildPatternFill(paint.Pattern, paint.Color, paint.BgColor, opacity)
	default:
		return nil
	}
}

// ooxIsMetafileData 按字节魔数探测原始数据是否为EMF、EMF+或WMF矢量图元文件
// 入参: data 原始字节
// 返回: bool 是否为EMF/WMF格式
func ooxIsMetafileData(data []byte) bool {
	if len(data) >= 44 && binary.LittleEndian.Uint32(data[0:4]) == 1 && bytes.Equal(data[40:44], []byte(" EMF")) {
		return true
	}
	if len(data) >= 22 && binary.LittleEndian.Uint32(data[0:4]) == 0x9AC6CDD7 {
		return true
	}
	if len(data) >= 18 {
		wType := binary.LittleEndian.Uint16(data[0:2])
		hdrSize := binary.LittleEndian.Uint16(data[2:4])
		ver := binary.LittleEndian.Uint16(data[4:6])
		if (wType == 1 || wType == 2) && hdrSize == 9 && (ver == 0x0100 || ver == 0x0300) {
			return true
		}
	}
	return false
}

// ooxIsSVGData 按头部字节探测原始数据是否为内嵌SVG矢量文档
// 入参: data 原始字节
// 返回: bool 是否为SVG格式
func ooxIsSVGData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	head := bytes.ToLower(data[:min(len(data), 512)])
	return bytes.Contains(head, []byte("<svg"))
}

// ooxImageCropGeometry 根据图像显示区域与归一化Crop矩形计算完整底图矩形及毫米裁剪入口
// 入参: visRect 逻辑可见区域pt, crop 归一化裁剪区, matMM 局部pt到页面mm矩阵
// 返回: gfxgo.Rect 可见区pt, gfxgo.Rect 完整底图区pt, *ooxClipEntry 附加裁剪入口
func ooxImageCropGeometry(visRect, crop gfxgo.Rect, matMM gfxgo.Matrix) (gfxgo.Rect, gfxgo.Rect, *ooxClipEntry) {
	fullRect := visRect
	if crop.Empty() || (crop.Min.X == 0 && crop.Min.Y == 0 && crop.Max.X == 1 && crop.Max.Y == 1) {
		return visRect, fullRect, nil
	}
	cw, ch := crop.Max.X-crop.Min.X, crop.Max.Y-crop.Min.Y
	if cw <= 1e-6 || ch <= 1e-6 {
		return visRect, fullRect, nil
	}
	fullW := visRect.Width() / cw
	fullH := visRect.Height() / ch
	fullX := visRect.Min.X - crop.Min.X*fullW
	fullY := visRect.Min.Y - crop.Min.Y*fullH
	fullRect = gfxgo.RectXYWH(fullX, fullY, fullW, fullH)
	var pb gfxgo.PathBuilder
	pb.AddRect(visRect)
	return visRect, fullRect, &ooxClipEntry{path: pb.Build().Transform(matMM)}
}

// ooxApplyImageColorEffects 对解码后的位图应用OOXML亮度、对比度、灰度、二值化、双色调与透明色替换特效
// 入参: src 源位图, eff 图像颜色特效参数
// 返回: image.Image 特效处理后位图, bool 是否发生了像素改动
func ooxApplyImageColorEffects(src image.Image, eff *ooxgo.SceneImageEffects) (image.Image, bool) {
	if src == nil || eff == nil {
		return src, false
	}
	hasOp := eff.Grayscale || eff.HasBiLevel || eff.HasDuotone || eff.HasAlphaMod ||
		math.Abs(eff.Luminance) > 1e-4 || math.Abs(eff.Contrast) > 1e-4 ||
		(eff.ColorFrom != nil && eff.ColorTo != nil) || eff.ColorReplace != nil
	if !hasOp {
		return src, false
	}
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			rf := float64(c.R) / 255.0
			gf := float64(c.G) / 255.0
			bf := float64(c.B) / 255.0
			af := float64(c.A) / 255.0
			if eff.ColorFrom != nil && eff.ColorTo != nil {
				dr := rf - float64(eff.ColorFrom.R)
				dg := gf - float64(eff.ColorFrom.G)
				db := bf - float64(eff.ColorFrom.B)
				if math.Abs(dr) < 0.08 && math.Abs(dg) < 0.08 && math.Abs(db) < 0.08 {
					rf, gf, bf, af = float64(eff.ColorTo.R), float64(eff.ColorTo.G), float64(eff.ColorTo.B), float64(eff.ColorTo.A)
				}
			}
			if eff.ColorReplace != nil && af > 0 {
				rf, gf, bf = float64(eff.ColorReplace.R), float64(eff.ColorReplace.G), float64(eff.ColorReplace.B)
			}
			if math.Abs(eff.Contrast) > 1e-4 {
				factor := 1.0 + eff.Contrast
				rf = (rf-0.5)*factor + 0.5
				gf = (gf-0.5)*factor + 0.5
				bf = (bf-0.5)*factor + 0.5
			}
			if math.Abs(eff.Luminance) > 1e-4 {
				rf += eff.Luminance
				gf += eff.Luminance
				bf += eff.Luminance
			}
			rf = min(max(rf, 0.0), 1.0)
			gf = min(max(gf, 0.0), 1.0)
			bf = min(max(bf, 0.0), 1.0)
			if eff.Grayscale {
				lum := 0.2126*rf + 0.7152*gf + 0.0722*bf
				rf, gf, bf = lum, lum, lum
			}
			if eff.HasBiLevel {
				lum := 0.2126*rf + 0.7152*gf + 0.0722*bf
				if lum >= eff.BiLevel {
					rf, gf, bf = 1, 1, 1
				} else {
					rf, gf, bf = 0, 0, 0
				}
			}
			if eff.HasDuotone {
				lum := 0.2126*rf + 0.7152*gf + 0.0722*bf
				c0, c1 := eff.Duotone[0], eff.Duotone[1]
				rf = float64(c0.R) + (float64(c1.R)-float64(c0.R))*lum
				gf = float64(c0.G) + (float64(c1.G)-float64(c0.G))*lum
				bf = float64(c0.B) + (float64(c1.B)-float64(c0.B))*lum
			}
			if eff.HasAlphaMod {
				af = min(max(af*eff.AlphaModFix, 0.0), 1.0)
			}
			dst.SetNRGBA(x-b.Min.X, y-b.Min.Y, color.NRGBA{
				R: uint8(ooxClampByte(rf)),
				G: uint8(ooxClampByte(gf)),
				B: uint8(ooxClampByte(bf)),
				A: uint8(ooxClampByte(af)),
			})
		}
	}
	return dst, true
}

// ooxOffsetSubpath 将离散顶点子路径沿局部法向平移指定偏移距离
// 入参: pts 顶点列表, closed 是否闭合, offset 法向偏移毫米
// 返回: gfxgo.Path 偏移后的矢量路径
func ooxOffsetSubpath(pts []gfxgo.Point, closed bool, offset float64) gfxgo.Path {
	n := len(pts)
	if n < 2 {
		return gfxgo.Path{}
	}
	normals := make([]gfxgo.Point, n)
	for i := 0; i < n; i++ {
		var dx, dy float64
		count := 0
		if i > 0 {
			vx, vy := pts[i].X-pts[i-1].X, pts[i].Y-pts[i-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		} else if closed {
			vx, vy := pts[0].X-pts[n-1].X, pts[0].Y-pts[n-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		}
		if i+1 < n {
			vx, vy := pts[i+1].X-pts[i].X, pts[i+1].Y-pts[i].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		} else if closed {
			vx, vy := pts[0].X-pts[n-1].X, pts[0].Y-pts[n-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		}
		if count > 0 {
			if l := math.Hypot(dx, dy); l > 1e-6 {
				normals[i] = gfxgo.Pt(dx/l, dy/l)
			}
		}
	}
	var pb gfxgo.PathBuilder
	pb.MoveTo(gfxgo.Pt(pts[0].X+normals[0].X*offset, pts[0].Y+normals[0].Y*offset))
	for i := 1; i < n; i++ {
		pb.LineTo(gfxgo.Pt(pts[i].X+normals[i].X*offset, pts[i].Y+normals[i].Y*offset))
	}
	if closed {
		pb.Close()
	}
	return pb.Build()
}

// ooxCompoundBands 返回DrawingML复合线型对应的法向中心偏移比与子线宽比配置
// 入参: compound 复合线型名
// 返回: [][2]float64 每条平行子线的[偏移比,线宽比]
func ooxCompoundBands(compound string) [][2]float64 {
	switch compound {
	case "dbl":
		return [][2]float64{{-0.33, 0.34}, {0.33, 0.34}}
	case "thickThin":
		return [][2]float64{{-0.22, 0.56}, {0.39, 0.22}}
	case "thinThick":
		return [][2]float64{{-0.39, 0.22}, {0.22, 0.56}}
	case "tri":
		return [][2]float64{{-0.40, 0.20}, {0.0, 0.24}, {0.40, 0.20}}
	default:
		return nil
	}
}

// ooxOffsetPath 将页面毫米坐标gfxgo.Path离散并沿法向量平移指定距离，用于展开复合多重描边
// 入参: p 毫米坐标源路径, offset 法向偏移毫米
// 返回: gfxgo.Path 偏移后的路径
func ooxOffsetPath(p gfxgo.Path, offset float64) gfxgo.Path {
	if math.Abs(offset) <= 1e-6 {
		return p
	}
	flat := p.Flatten(0.08)
	var out gfxgo.PathBuilder
	var cur []gfxgo.Point
	flush := func(closed bool) {
		if len(cur) >= 2 {
			sub := ooxOffsetSubpath(cur, closed, offset)
			for seg := range sub.Segments() {
				switch seg.Verb {
				case gfxgo.VerbMove:
					out.MoveTo(seg.P0)
				case gfxgo.VerbLine:
					out.LineTo(seg.P0)
				case gfxgo.VerbClose:
					out.Close()
				}
			}
		}
		cur = cur[:0]
	}
	for seg := range flat.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			flush(false)
			cur = append(cur, seg.P0)
		case gfxgo.VerbLine:
			if len(cur) == 0 || math.Hypot(seg.P0.X-cur[len(cur)-1].X, seg.P0.Y-cur[len(cur)-1].Y) > 1e-5 {
				cur = append(cur, seg.P0)
			}
		case gfxgo.VerbClose:
			flush(true)
		}
	}
	flush(false)
	return out.Build()
}

// ooxPathEndpoints 提取路径首段起点切向与末段终点切向，供箭头端点几何构造使用
// 入参: p 毫米坐标路径
// 返回: gfxgo.Point 起点, gfxgo.Point 起点外指方向, gfxgo.Point 终点, gfxgo.Point 终点外指方向, bool 是否有效
func ooxPathEndpoints(p gfxgo.Path) (gfxgo.Point, gfxgo.Point, gfxgo.Point, gfxgo.Point, bool) {
	flat := p.Flatten(0.1)
	var pts []gfxgo.Point
	for seg := range flat.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove, gfxgo.VerbLine:
			if len(pts) == 0 || math.Hypot(seg.P0.X-pts[len(pts)-1].X, seg.P0.Y-pts[len(pts)-1].Y) > 1e-5 {
				pts = append(pts, seg.P0)
			}
		}
	}
	if len(pts) < 2 {
		return gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, false
	}
	hdx, hdy := pts[0].X-pts[1].X, pts[0].Y-pts[1].Y
	hl := math.Hypot(hdx, hdy)
	tdx, tdy := pts[len(pts)-1].X-pts[len(pts)-2].X, pts[len(pts)-1].Y-pts[len(pts)-2].Y
	tl := math.Hypot(tdx, tdy)
	if hl <= 1e-6 || tl <= 1e-6 {
		return gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, false
	}
	return pts[0], gfxgo.Pt(hdx/hl, hdy/hl), pts[len(pts)-1], gfxgo.Pt(tdx/tl, tdy/tl), true
}

// ooxBuildArrowHeadPath 构造起止线端箭头在毫米坐标系下的矢量轮廓与开放描边标志
// 入参: tip 端点坐标mm, dir 沿端点向外单位方向, end 箭头规格, lineW 描边线宽mm
// 返回: gfxgo.Path 箭头路径, bool 是否为开放描边箭头
func ooxBuildArrowHeadPath(tip, dir gfxgo.Point, end *ooxgo.SceneLineEnd, lineW float64) (gfxgo.Path, bool) {
	if end == nil || end.Type == "" || end.Type == "none" {
		return gfxgo.Path{}, false
	}
	wMul, lMul := 3.0, 3.0
	switch end.Width {
	case "sm":
		wMul = 2.0
	case "lg":
		wMul = 5.0
	}
	switch end.Length {
	case "sm":
		lMul = 2.0
	case "lg":
		lMul = 5.0
	}
	baseW := max(lineW, 0.25)
	aw := baseW * wMul * 0.5
	al := baseW * lMul
	nx, ny := -dir.Y, dir.X
	bx, by := tip.X-dir.X*al, tip.Y-dir.Y*al
	var pb gfxgo.PathBuilder
	switch end.Type {
	case "oval":
		r := max(aw, al*0.5)
		pb.AddCircle(tip, r)
		return pb.Build(), false
	case "diamond":
		mx, my := tip.X-dir.X*(al*0.5), tip.Y-dir.Y*(al*0.5)
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(mx+nx*aw, my+ny*aw))
		pb.LineTo(gfxgo.Pt(bx, by))
		pb.LineTo(gfxgo.Pt(mx-nx*aw, my-ny*aw))
		pb.Close()
		return pb.Build(), false
	case "stealth":
		ix, iy := tip.X-dir.X*(al*0.68), tip.Y-dir.Y*(al*0.68)
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(gfxgo.Pt(ix, iy))
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		pb.Close()
		return pb.Build(), false
	case "arrow":
		pb.MoveTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(tip)
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		return pb.Build(), true
	default:
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		pb.Close()
		return pb.Build(), false
	}
}

// ooxBuildTableFromScene 将ooxgo.SceneTable语义表格转换为符合OFDGo.Table校验契约的Table与元数据
// 入参: st 源场景表格
// 返回: Table 标准化OFD表格, Box 毫米外接尺寸, bool 是否有效
func ooxBuildTableFromScene(st ooxgo.SceneTable) (Table, Box, bool) {
	if st.Rows <= 0 || st.Cols <= 0 || st.Bounds.Width() <= 0 || st.Bounds.Height() <= 0 {
		return Table{}, Box{}, false
	}
	cols := make([]TableColumn, st.Cols)
	defaultColW := st.Bounds.Width() / float64(st.Cols)
	totalW := 0.0
	for c := 0; c < st.Cols; c++ {
		wPt := defaultColW
		if c < len(st.ColWidths) && st.ColWidths[c] > 0 {
			wPt = st.ColWidths[c]
		}
		wMM := max(wPt*ooxMMPerPt, 1.0)
		cols[c] = TableColumn{Width: wMM}
		totalW += wMM
	}
	rows := make([]TableRow, st.Rows)
	defaultRowH := st.Bounds.Height() / float64(st.Rows)
	totalH := 0.0
	for r := 0; r < st.Rows; r++ {
		hPt := defaultRowH
		if r < len(st.RowHeights) && st.RowHeights[r] > 0 {
			hPt = st.RowHeights[r]
		}
		hMM := max(hPt*ooxMMPerPt, 1.0)
		rows[r] = TableRow{Height: hMM, Header: r == 0}
		totalH += hMM
	}
	cells := make([][]TableCell, st.Rows)
	for r := 0; r < st.Rows; r++ {
		cells[r] = make([]TableCell, st.Cols)
		for c := 0; c < st.Cols; c++ {
			cells[r][c] = TableCell{RowSpan: 1, ColSpan: 1}
		}
	}
	for _, sc := range st.Cells {
		if sc.Row < 0 || sc.Row >= st.Rows || sc.Col < 0 || sc.Col >= st.Cols {
			continue
		}
		if cells[sc.Row][sc.Col].Covered {
			continue
		}
		rs := max(sc.RowSpan, 1)
		cs := max(sc.ColSpan, 1)
		if sc.Row+rs > st.Rows {
			rs = st.Rows - sc.Row
		}
		if sc.Col+cs > st.Cols {
			cs = st.Cols - sc.Col
		}
		conflict := false
		for dr := 0; dr < rs && !conflict; dr++ {
			for dc := 0; dc < cs; dc++ {
				if (dr != 0 || dc != 0) && cells[sc.Row+dr][sc.Col+dc].Covered {
					conflict = true
					break
				}
			}
		}
		if conflict {
			rs, cs = 1, 1
		}
		cell := TableCell{RowSpan: rs, ColSpan: cs}
		if sc.Background != nil && sc.Background.A > 0 {
			cell.Background = fmt.Sprintf("%d %d %d", ooxClampByte(float64(sc.Background.R)), ooxClampByte(float64(sc.Background.G)), ooxClampByte(float64(sc.Background.B)))
		}
		switch strings.ToLower(strings.TrimSpace(sc.VAlign)) {
		case "top":
			cell.VAlign = TableVAlignTop
		case "bottom":
			cell.VAlign = TableVAlignBottom
		case "center", "middle":
			cell.VAlign = TableVAlignMiddle
		}
		txt := sanitizeTableText(sc.Text)
		if txt != "" {
			align := strings.ToLower(strings.TrimSpace(sc.Align))
			if align != "left" && align != "center" && align != "right" && align != "justify" {
				align = "left"
			}
			cell.Content = RichText{
				Layout: TextLayout{Align: align, Wrap: true},
				Runs:   []RichTextRun{{Text: txt, Format: TextFormat{Size: 10.5 * ooxMMPerPt}}},
			}
		}
		cells[sc.Row][sc.Col] = cell
		for dr := 0; dr < rs; dr++ {
			for dc := 0; dc < cs; dc++ {
				if dr != 0 || dc != 0 {
					cells[sc.Row+dr][sc.Col+dc] = TableCell{Covered: true}
				}
			}
		}
	}
	tbl := Table{
		Columns: cols,
		Rows:    rows,
		Cells:   cells,
		Style:   TableStyle{Border: TableBorder{Style: TableBorderSolid, Width: 0.25, Color: "128 128 128"}},
	}
	if !tableGridValid(tbl) {
		return Table{}, Box{}, false
	}
	return tbl, Box{W: totalW, H: totalH}, true
}

// ooxPathToOFDAbbreviated 将页面毫米坐标gfxgo.Path转换为相对(ox,oy)的OFD AbbreviatedData指令串
// 入参: p 页面毫米坐标路径, ox 局部原点X, oy 局部原点Y
// 返回: string OFD路径指令串, bool 是否含有效绘制指令
func ooxPathToOFDAbbreviated(p gfxgo.Path, ox, oy float64) (string, bool) {
	if p.Empty() {
		return "", false
	}
	curves := p.ToCurves(0.01)
	var b []byte
	hasOp := false
	sep := func() {
		if len(b) > 0 {
			b = append(b, ' ')
		}
	}
	appendPt := func(pt gfxgo.Point) bool {
		x, y := pt.X-ox, pt.Y-oy
		if !finite(x) || !finite(y) {
			return false
		}
		b = append(b, ' ')
		b = appendCompactNumber(b, x)
		b = append(b, ' ')
		b = appendCompactNumber(b, y)
		return true
	}
	for seg := range curves.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			sep()
			b = append(b, 'M')
			if !appendPt(seg.P0) {
				return "", false
			}
		case gfxgo.VerbLine:
			sep()
			b = append(b, 'L')
			if !appendPt(seg.P0) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbQuad:
			sep()
			b = append(b, 'Q')
			if !appendPt(seg.P0) || !appendPt(seg.P1) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbCubic:
			sep()
			b = append(b, 'B')
			if !appendPt(seg.P0) || !appendPt(seg.P1) || !appendPt(seg.P2) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbClose:
			sep()
			b = append(b, 'C')
			hasOp = true
		}
	}
	return string(b), hasOp
}

// ooxMapLineCap 将gfxgo线帽枚举映射为OFD Cap属性名
// 入参: c gfxgo线帽类型
// 返回: string OFD Cap值
func ooxMapLineCap(c gfxgo.LineCap) string {
	switch c {
	case gfxgo.CapRound:
		return "Round"
	case gfxgo.CapSquare:
		return "Square"
	default:
		return "Butt"
	}
}

// ooxMapLineJoin 将gfxgo连接枚举映射为OFD Join属性名
// 入参: j gfxgo连接类型
// 返回: string OFD Join值
func ooxMapLineJoin(j gfxgo.LineJoin) string {
	switch j {
	case gfxgo.JoinRound:
		return "Round"
	case gfxgo.JoinBevel:
		return "Bevel"
	default:
		return "Miter"
	}
}

// ooxFormatMatrix 紧凑格式化OFD六参数CTM变换矩阵字符串
// 入参: a, b, c, d, e, f 仿射矩阵六参数
// 返回: string OFD CTM字符串
func ooxFormatMatrix(a, b, c, d, e, f float64) string {
	var buf [128]byte
	out := appendCompactNumber(buf[:0], a)
	out = append(out, ' ')
	out = appendCompactNumber(out, b)
	out = append(out, ' ')
	out = appendCompactNumber(out, c)
	out = append(out, ' ')
	out = appendCompactNumber(out, d)
	out = append(out, ' ')
	out = appendCompactNumber(out, e)
	out = append(out, ' ')
	out = appendCompactNumber(out, f)
	return string(out)
}

// ooxRectToBox 将毫米坐标gfxgo.Rect规范化为正尺寸OFD Box
// 入参: r 毫米矩形
// 返回: Box 标准化外接框
func ooxRectToBox(r gfxgo.Rect) Box {
	w := r.Width()
	h := r.Height()
	if w < 1e-6 {
		w = 1e-6
	}
	if h < 1e-6 {
		h = 1e-6
	}
	return Box{X: r.Min.X, Y: r.Min.Y, W: w, H: h}
}

// ooxBuildClips 将页面毫米坐标裁剪栈及可选附加裁剪转换为相对宿主objBox的OFD Clips节点
// 入参: stack 裁剪栈, extra 附加裁剪, objBox 宿主对象毫米外接框
// 返回: *Clips OFD裁剪节点, bool 是否完全裁剪为空
func ooxBuildClips(stack []ooxClipEntry, extra *ooxClipEntry, objBox Box) (*Clips, bool) {
	total := len(stack)
	if extra != nil {
		total++
	}
	if total == 0 {
		return nil, false
	}
	clips := make([]Clip, 0, total)
	const tol = 1e-4
	for i := range total {
		var entry ooxClipEntry
		if i < len(stack) {
			entry = stack[i]
		} else {
			entry = *extra
		}
		if entry.path.Empty() {
			return nil, true
		}
		cb := entry.path.Bounds()
		if cb.Empty() || cb.Max.X <= objBox.X-tol || cb.Max.Y <= objBox.Y-tol || cb.Min.X >= objBox.X+objBox.W+tol || cb.Min.Y >= objBox.Y+objBox.H+tol {
			return nil, true
		}
		cBox := ooxRectToBox(cb)
		if !xpsBoxFinite(cBox) {
			return nil, true
		}
		abbr, ok := ooxPathToOFDAbbreviated(entry.path, cBox.X, cBox.Y)
		if !ok {
			return nil, true
		}
		po := PathObject{
			Boundary:        formatCompactBox(Box{X: cBox.X - objBox.X, Y: cBox.Y - objBox.Y, W: cBox.W, H: cBox.H}),
			AbbreviatedData: abbr,
		}
		if entry.evenOdd {
			po.Rule = "Even-Odd"
		}
		clips = append(clips, Clip{Area: []ClipArea{{Path: []PathObject{po}}}})
	}
	if len(clips) == 0 {
		return nil, false
	}
	return &Clips{Clip: clips}, false
}

// ooxIsCJKRune 判断Unicode码点是否属于中日韩表意文字、假名、谚文或全角标点区间
// 入参: r Unicode码点
// 返回: bool 是否为东亚字符
func ooxIsCJKRune(r rune) bool {
	if (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0x3000 && r <= 0x30FF) || (r >= 0xFF00 && r <= 0xFFEF) || (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0x20000 && r <= 0x2FA1F) {
		return true
	}
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// ooxVerticalPunctStyle 返回东亚竖排标点的顺时针旋转90度或右上象限偏移模式
// 入参: r Unicode码点
// 返回: uint8 竖排标点模式常量
func ooxVerticalPunctStyle(r rune) uint8 {
	switch r {
	case '（', '）', '《', '》', '【', '】', '「', '」', '『', '』', '〈', '〉', '〔', '〕', '｛', '｝', '［', '］', '〖', '〗',
		'—', '–', '―', '…', '‥', '～', '〜', '＝', '：', '；', '－':
		return ooxVertPunctRotate90
	case '。', '，', '、', '．':
		return ooxVertPunctTopRight
	}
	return ooxVertPunctNormal
}

// ooxEncodeTextValue 将Unicode字符序列按OFD TextCode转义规范编码为文本内容
// 入参: runes 字符切片
// 返回: string OFD TextCode文本
func ooxEncodeTextValue(runes []rune) string {
	var sb strings.Builder
	sb.Grow(len(runes) * 2)
	for _, r := range runes {
		if r < ' ' || r == '\\' || r == '\ufffe' || r == '\uffff' {
			fmt.Fprintf(&sb, "\\%04X", r)
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// ooxDocProperties 将当前OFD阅读器的DocInfo元数据映射为ooxgo.DocProperties
// 入参: r 渲染器
// 返回: ooxgo.DocProperties OOXML文档属性
func ooxDocProperties(r *Renderer) ooxgo.DocProperties {
	props := ooxgo.DocProperties{Application: ofdCreator}
	if r == nil || r.reader == nil {
		return props
	}
	info, err := r.reader.DocInfo()
	if err != nil || info == nil {
		return props
	}
	props.Title = strings.TrimSpace(info.Title)
	props.Subject = strings.TrimSpace(info.Subject)
	props.Creator = strings.TrimSpace(info.Author)
	props.Description = strings.TrimSpace(info.Abstract)
	props.Created = strings.TrimSpace(info.CreationDate)
	props.Modified = strings.TrimSpace(info.ModDate)
	if len(info.Keywords) > 0 {
		var parts []string
		for _, kw := range info.Keywords {
			if s := strings.TrimSpace(kw); s != "" {
				parts = append(parts, s)
			}
		}
		props.Keywords = strings.Join(parts, ", ")
	}
	return props
}

// ooxRGBAtoGFX 将OFD预乘color.RGBA转换为非预乘gfxgo.Color
// 入参: c 预乘RGBA颜色
// 返回: gfxgo.Color 非预乘颜色
func ooxRGBAtoGFX(c color.RGBA) gfxgo.Color {
	n := unpremultiplyRGBA(c)
	return gfxgo.Color{
		R: float32(n.R) / 255.0,
		G: float32(n.G) / 255.0,
		B: float32(n.B) / 255.0,
		A: float32(n.A) / 255.0,
	}
}

// ooxParseRGBString 解析OFD空格分隔的RGB三元组颜色字符串为gfxgo.Color
// 入参: raw OFD颜色字符串
// 返回: gfxgo.Color 非预乘颜色, bool 是否解析成功
func ooxParseRGBString(raw string) (gfxgo.Color, bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) < 3 {
		return gfxgo.Color{}, false
	}
	r, err1 := parseColorComponent(fields[0])
	g, err2 := parseColorComponent(fields[1])
	b, err3 := parseColorComponent(fields[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return gfxgo.Color{}, false
	}
	return gfxgo.Color{
		R: float32(clampColor(r)) / 255.0,
		G: float32(clampColor(g)) / 255.0,
		B: float32(clampColor(b)) / 255.0,
		A: 1.0,
	}, true
}

// ooxResolvePaintToScene 将OFD Paint画刷转换为单位为pt的ooxgo.ScenePaint
// 入参: paint OFD画刷, shading 局部毫米到页面毫米的渐变矩阵
// 返回: *ooxgo.ScenePaint 场景画刷，不可见时返回nil
func ooxResolvePaintToScene(paint Paint, shading Matrix) *ooxgo.ScenePaint {
	switch paint.Kind {
	case PaintSolid:
		if paint.Color.A == 0 {
			return nil
		}
		sp := ooxgo.SolidScenePaint(ooxRGBAtoGFX(paint.Color))
		return &sp
	case PaintLinear:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil
		}
		sx, sy := shading.Transform(paint.Gradient.Start.X, paint.Gradient.Start.Y)
		ex, ey := shading.Transform(paint.Gradient.End.X, paint.Gradient.End.Y)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: ooxRGBAtoGFX(st.Color)}
		}
		sp := ooxgo.LinearScenePaint(gfxgo.Pt(sx*ooxPtPerMM, sy*ooxPtPerMM), gfxgo.Pt(ex*ooxPtPerMM, ey*ooxPtPerMM), stops)
		return &sp
	case PaintRadial:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil
		}
		cx, cy := shading.Transform(paint.Gradient.End.X, paint.Gradient.End.Y)
		scale := math.Sqrt(math.Abs(shading.a*shading.d - shading.b*shading.c))
		if scale <= 0 {
			scale = 1
		}
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: ooxRGBAtoGFX(st.Color)}
		}
		sp := ooxgo.RadialScenePaint(gfxgo.Pt(cx*ooxPtPerMM, cy*ooxPtPerMM), paint.Gradient.EndRadius*scale*ooxPtPerMM, stops)
		return &sp
	default:
		return nil
	}
}

// ooxMapOFDCap 将OFD线帽名称映射为gfxgo.LineCap
// 入参: capStr OFD Cap名称
// 返回: gfxgo.LineCap gfxgo线帽
func ooxMapOFDCap(capStr string) gfxgo.LineCap {
	switch strings.ToLower(strings.TrimSpace(capStr)) {
	case "round":
		return gfxgo.CapRound
	case "square":
		return gfxgo.CapSquare
	default:
		return gfxgo.CapButt
	}
}

// ooxMapOFDJoin 将OFD连接名称映射为gfxgo.LineJoin
// 入参: joinStr OFD Join名称
// 返回: gfxgo.LineJoin gfxgo连接
func ooxMapOFDJoin(joinStr string) gfxgo.LineJoin {
	switch strings.ToLower(strings.TrimSpace(joinStr)) {
	case "round":
		return gfxgo.JoinRound
	case "bevel":
		return gfxgo.JoinBevel
	default:
		return gfxgo.JoinMiter
	}
}

// ooxGeometryPathToGFX 将页面pt坐标GeometryPath无损转换为gfxgo.Path（圆弧自动转为三次贝塞尔）
// 入参: gp 页面pt坐标路径
// 返回: gfxgo.Path 转换后的路径, gfxgo.Rect 外接矩形, bool 是否有效
func ooxGeometryPathToGFX(gp GeometryPath) (gfxgo.Path, gfxgo.Rect, bool) {
	if len(gp) == 0 {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	var pb gfxgo.PathBuilder
	var cur Point
	hasStart := false
	for _, seg := range gp {
		switch seg.Verb {
		case GeometryMove:
			if !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.MoveTo(gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
			hasStart = true
		case GeometryLine:
			if !hasStart || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.LineTo(gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryQuad:
			if !hasStart || !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.QuadTo(gfxgo.Pt(seg.Control1.X, seg.Control1.Y), gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryCubic:
			if !hasStart || !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.Control2.X) || !finite(seg.Control2.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.CubicTo(gfxgo.Pt(seg.Control1.X, seg.Control1.Y), gfxgo.Pt(seg.Control2.X, seg.Control2.Y), gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryArc:
			if !hasStart {
				continue
			}
			curves, err := arcCurves(cur, seg, 0.05)
			if err != nil {
				if finite(seg.End.X) && finite(seg.End.Y) {
					pb.LineTo(gfxgo.Pt(seg.End.X, seg.End.Y))
					cur = seg.End
				}
				continue
			}
			for _, cv := range curves {
				if cv.Verb == GeometryCubic {
					pb.CubicTo(gfxgo.Pt(cv.Control1.X, cv.Control1.Y), gfxgo.Pt(cv.Control2.X, cv.Control2.Y), gfxgo.Pt(cv.End.X, cv.End.Y))
					cur = cv.End
				} else if cv.Verb == GeometryLine {
					pb.LineTo(gfxgo.Pt(cv.End.X, cv.End.Y))
					cur = cv.End
				}
			}
		case GeometryClose:
			if hasStart {
				pb.Close()
			}
		}
	}
	path := pb.Build()
	if path.Empty() {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	bounds := path.Bounds()
	if !finite(bounds.Min.X) || !finite(bounds.Min.Y) || !finite(bounds.Max.X) || !finite(bounds.Max.Y) {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	return path, bounds, true
}

// ooxClassifyPath 精确分析页面pt坐标路径：规则直线/矩形/圆角矩形/椭圆输出原生预设，复杂矢量标记custom并保留完整gfxgo.Path
// 入参: gp 页面pt坐标路径
// 返回: string 预设名, bool 是否自定义路径, bool 是否直线, gfxgo.Point 起点, gfxgo.Point 终点, float64 旋转角度, float64 圆角比, gfxgo.Path 完整路径, gfxgo.Rect 外接框, bool 是否有效
func ooxClassifyPath(gp GeometryPath) (string, bool, bool, gfxgo.Point, gfxgo.Point, float64, float64, gfxgo.Path, gfxgo.Rect, bool) {
	path, bounds, ok := ooxGeometryPathToGFX(gp)
	if !ok {
		return "", false, false, gfxgo.Point{}, gfxgo.Point{}, 0, 0, gfxgo.Path{}, gfxgo.Rect{}, false
	}
	moves, lines, curves, closes := 0, 0, 0, 0
	var linePts []gfxgo.Point
	var firstPt, lastPt gfxgo.Point
	for seg := range path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			moves++
			if moves == 1 {
				firstPt = seg.P0
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbLine:
			lines++
			if math.Hypot(seg.P0.X-lastPt.X, seg.P0.Y-lastPt.Y) > 1e-3 {
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbQuad:
			curves++
			lastPt = seg.P1
		case gfxgo.VerbCubic:
			curves++
			lastPt = seg.P2
		case gfxgo.VerbClose:
			closes++
		}
	}
	if moves == 1 && lines == 1 && curves == 0 && closes == 0 {
		return "line", false, true, firstPt, lastPt, 0, 0, path, bounds, true
	}
	w, h := bounds.Width(), bounds.Height()
	tol := max(min(w, h)*0.015, 0.35)
	if moves == 1 && curves == 0 && w > 1e-3 && h > 1e-3 {
		pts := linePts
		if len(pts) >= 2 && math.Hypot(pts[0].X-pts[len(pts)-1].X, pts[0].Y-pts[len(pts)-1].Y) <= tol {
			pts = pts[:len(pts)-1]
		}
		if len(pts) == 4 && (closes > 0 || math.Hypot(firstPt.X-lastPt.X, firstPt.Y-lastPt.Y) <= tol) {
			axisAligned := true
			for _, pt := range pts {
				onX := math.Abs(pt.X-bounds.Min.X) <= tol || math.Abs(pt.X-bounds.Max.X) <= tol
				onY := math.Abs(pt.Y-bounds.Min.Y) <= tol || math.Abs(pt.Y-bounds.Max.Y) <= tol
				if !onX || !onY {
					axisAligned = false
					break
				}
			}
			if axisAligned {
				return "rect", false, false, firstPt, lastPt, 0, 0, path, bounds, true
			}
			v0 := gfxgo.Pt(pts[1].X-pts[0].X, pts[1].Y-pts[0].Y)
			v1 := gfxgo.Pt(pts[2].X-pts[1].X, pts[2].Y-pts[1].Y)
			v2 := gfxgo.Pt(pts[3].X-pts[2].X, pts[3].Y-pts[2].Y)
			v3 := gfxgo.Pt(pts[0].X-pts[3].X, pts[0].Y-pts[3].Y)
			l0, l1, l2, l3 := math.Hypot(v0.X, v0.Y), math.Hypot(v1.X, v1.Y), math.Hypot(v2.X, v2.Y), math.Hypot(v3.X, v3.Y)
			if l0 > 1e-3 && l1 > 1e-3 && math.Abs(l0-l2) <= tol && math.Abs(l1-l3) <= tol {
				dot01 := (v0.X*v1.X + v0.Y*v1.Y) / (l0 * l1)
				dot12 := (v1.X*v2.X + v1.Y*v2.Y) / (l1 * l2)
				if math.Abs(dot01) <= 0.02 && math.Abs(dot12) <= 0.02 {
					cx := 0.25 * (pts[0].X + pts[1].X + pts[2].X + pts[3].X)
					cy := 0.25 * (pts[0].Y + pts[1].Y + pts[2].Y + pts[3].Y)
					rot := math.Atan2(v0.Y, v0.X) * 180.0 / math.Pi
					unrot := gfxgo.RectXYWH(cx-l0*0.5, cy-l1*0.5, l0, l1)
					return "rect", false, false, firstPt, lastPt, rot, 0, path, unrot, true
				}
			}
		}
	}
	if moves == 1 && lines == 0 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		cx, cy := bounds.Center().X, bounds.Center().Y
		rx, ry := w*0.5, h*0.5
		isEllipse := true
		for seg := range path.Segments() {
			if seg.Verb == gfxgo.VerbMove || seg.Verb == gfxgo.VerbCubic {
				ep := seg.P0
				if seg.Verb == gfxgo.VerbCubic {
					ep = seg.P2
				}
				nx := (ep.X - cx) / rx
				ny := (ep.Y - cy) / ry
				if math.Abs(nx*nx+ny*ny-1.0) > 0.06 || (math.Abs(nx) > 0.08 && math.Abs(ny) > 0.08) {
					isEllipse = false
					break
				}
			}
		}
		if isEllipse {
			return "ellipse", false, false, firstPt, lastPt, 0, 0, path, bounds, true
		}
	}
	if moves == 1 && lines == 4 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		horizLen, vertLen := 0.0, 0.0
		hCnt, vCnt := 0, 0
		validRR := true
		prev := firstPt
		for seg := range path.Segments() {
			switch seg.Verb {
			case gfxgo.VerbMove:
				prev = seg.P0
			case gfxgo.VerbLine:
				dx, dy := math.Abs(seg.P0.X-prev.X), math.Abs(seg.P0.Y-prev.Y)
				if dy <= tol && dx > tol {
					hCnt++
					horizLen += dx
				} else if dx <= tol && dy > tol {
					vCnt++
					vertLen += dy
				} else {
					validRR = false
				}
				prev = seg.P0
			case gfxgo.VerbQuad:
				prev = seg.P1
			case gfxgo.VerbCubic:
				prev = seg.P2
			}
		}
		if validRR && hCnt == 2 && vCnt == 2 {
			rx := max(0.0, (w-horizLen*0.5)*0.5)
			ry := max(0.0, (h-vertLen*0.5)*0.5)
			r := 0.5 * (rx + ry)
			shortSide := min(w, h)
			if r > tol && math.Abs(rx-ry) <= max(r*0.25, tol) && shortSide > 1e-3 {
				ratio := min(max(r/shortSide, 0.0), 0.5)
				return "roundRect", false, false, firstPt, lastPt, 0, ratio, path, bounds, true
			}
		}
	}
	return "rect", true, false, firstPt, lastPt, 0, 0, path, bounds, true
}

// ooxDecomposeImageMatrix 从单位图像映射到页面毫米空间的仿射矩阵精确分解未旋转pt边界、旋转角与翻转标志
// 入参: mat 图像到页面毫米矩阵, pageBox 页面物理毫米框
// 返回: gfxgo.Rect 未旋转居中包围框pt, float64 顺时针旋转角度, bool 水平翻转, bool 垂直翻转
func ooxDecomposeImageMatrix(mat Matrix, pageBox Box) (gfxgo.Rect, float64, bool, bool) {
	cxMM, cyMM := mat.Transform(0.5, 0.5)
	wPt := math.Hypot(mat.a, mat.b) * ooxPtPerMM
	hPt := math.Hypot(mat.c, mat.d) * ooxPtPerMM
	cxPt := (cxMM - pageBox.X) * ooxPtPerMM
	cyPt := (cyMM - pageBox.Y) * ooxPtPerMM
	bounds := gfxgo.RectXYWH(cxPt-wPt*0.5, cyPt-hPt*0.5, wPt, hPt)
	det := mat.a*mat.d - mat.b*mat.c
	var rot float64
	var flipH, flipV bool
	if det < 0 {
		if mat.a < 0 && math.Abs(mat.b) < 1e-4 && mat.d > 0 {
			flipH = true
		} else {
			flipV = true
			rot = math.Atan2(mat.b, mat.a) * 180.0 / math.Pi
		}
	} else {
		rot = math.Atan2(mat.b, mat.a) * 180.0 / math.Pi
	}
	if math.Abs(rot) < 0.05 {
		rot = 0
	}
	return bounds, rot, flipH, flipV
}

// ooxTableCellPlainText 提取OFD TableCell富文本中的完整纯文本内容
// 入参: cell 表格单元格
// 返回: string 纯文本
func ooxTableCellPlainText(cell TableCell) string {
	var sb strings.Builder
	for _, run := range cell.Content.Runs {
		sb.WriteString(run.Text)
	}
	return strings.TrimSpace(sb.String())
}

// ooxParseNumericString 识别数值、货币、百分比与千分位格式串，跳过前导零编码与超长证号税号
// 入参: s 单元格原始文本
// 返回: float64 浮点数值, string Excel数字格式码, bool 是否应作为数值写入
func ooxParseNumericString(s string) (float64, string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 24 {
		return 0, "", false
	}
	neg := false
	work := trimmed
	if strings.HasPrefix(work, "-") {
		neg = true
		work = strings.TrimSpace(work[1:])
	} else if strings.HasPrefix(work, "+") {
		work = strings.TrimSpace(work[1:])
	}
	currency := ""
	switch {
	case strings.HasPrefix(work, "¥"):
		currency = "¥"
		work = strings.TrimSpace(strings.TrimPrefix(work, "¥"))
	case strings.HasPrefix(work, "￥"):
		currency = "¥"
		work = strings.TrimSpace(strings.TrimPrefix(work, "￥"))
	case strings.HasPrefix(work, "$"):
		currency = "$"
		work = strings.TrimSpace(strings.TrimPrefix(work, "$"))
	case strings.HasPrefix(work, "€"):
		currency = "€"
		work = strings.TrimSpace(strings.TrimPrefix(work, "€"))
	}
	if !neg && strings.HasPrefix(work, "-") {
		neg = true
		work = strings.TrimSpace(work[1:])
	}
	isPct := false
	if currency == "" && strings.HasSuffix(work, "%") {
		isPct = true
		work = strings.TrimSpace(strings.TrimSuffix(work, "%"))
	}
	if work == "" || strings.ContainsAny(work, "eE ") {
		return 0, "", false
	}
	hasComma := strings.Contains(work, ",")
	clean := strings.ReplaceAll(work, ",", "")
	if clean == "" {
		return 0, "", false
	}
	digits := 0
	dotIdx := -1
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		if ch >= '0' && ch <= '9' {
			digits++
		} else if ch == '.' && dotIdx < 0 {
			dotIdx = i
		} else {
			return 0, "", false
		}
	}
	if digits == 0 || digits > 15 {
		return 0, "", false
	}
	if clean[0] == '0' && len(clean) > 1 && clean[1] != '.' && currency == "" && !isPct {
		return 0, "", false
	}
	v, err := strconv.ParseFloat(clean, 64)
	if err != nil || !finite(v) {
		return 0, "", false
	}
	if neg {
		v = -v
	}
	decPlaces := 0
	if dotIdx >= 0 {
		decPlaces = len(clean) - dotIdx - 1
	}
	if isPct {
		v /= 100.0
		switch {
		case decPlaces <= 0:
			return v, "0%", true
		case decPlaces == 1:
			return v, "0.0%", true
		default:
			return v, "0.00%", true
		}
	}
	if currency != "" {
		if decPlaces > 0 {
			return v, currency + "#,##0.00", true
		}
		return v, currency + "#,##0", true
	}
	if hasComma {
		if decPlaces > 0 {
			return v, "#,##0." + strings.Repeat("0", min(decPlaces, 4)), true
		}
		return v, "#,##0", true
	}
	if decPlaces >= 2 && decPlaces <= 4 && strings.HasSuffix(clean, "0") {
		return v, "0." + strings.Repeat("0", decPlaces), true
	}
	return v, "", true
}

// ooxNormalizeHeadingKey 规范化标题文本用于OFD大纲与页内视觉行精确匹配
// 入参: s 原始标题文本
// 返回: string 去空白折叠后的小写匹配键
func ooxNormalizeHeadingKey(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if !unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// ooxCollectOutlineLevels 递归采集OFD多级书签大纲标题及其1至9级完整标题层级映射
// 入参: elems 大纲节点列表, level 当前层级, out 标题到层级输出表
func ooxCollectOutlineLevels(elems []OutlineElem, level int, out map[string]int) {
	clamped := min(max(level, 1), 9)
	for _, item := range elems {
		if key := ooxNormalizeHeadingKey(item.Title); key != "" {
			if _, exists := out[key]; !exists {
				out[key] = clamped
			}
		}
		if len(item.OutlineElem) > 0 {
			ooxCollectOutlineLevels(item.OutlineElem, level+1, out)
		}
	}
}

// ooxCollectPageTables 从Reader读取全部OFDGo.Table内部标引并按页面规范ID分组返回
// 入参: ctx 取消Context, reader OFD阅读器
// 返回: map[string][]ooxExportTable 页ID到表格列表映射
func ooxCollectPageTables(ctx context.Context, reader *Reader) map[string][]ooxExportTable {
	if reader == nil {
		return nil
	}
	tags, err := reader.CustomTagsContext(ctx)
	if err != nil || len(tags) == 0 {
		return nil
	}
	var result map[string][]ooxExportTable
	for _, tag := range tags {
		if tag.TypeID != tableTagType || tag.NameSpace != tableNamespace {
			continue
		}
		structure, sErr := reader.readStructureContext(ctx, tag)
		if sErr != nil || structure.Root == nil || structure.Root.Name != "Table" {
			continue
		}
		for _, item := range structure.Root.Children {
			if item.Name != "Entry" {
				continue
			}
			var meta tableMetadata
			if parseTableMetadata(item.Text, &meta) != nil || len(meta.Value.Rows) == 0 || len(meta.Value.Columns) == 0 {
				continue
			}
			frameBox := meta.Frame
			if frameBox.W <= 0 || frameBox.H <= 0 {
				frameBox = meta.Extent
			}
			framePt := gfxgo.RectXYWH(frameBox.X*ooxPtPerMM, frameBox.Y*ooxPtPerMM, frameBox.W*ooxPtPerMM, frameBox.H*ooxPtPerMM)
			pageObjs := make(map[string]map[string]bool)
			for _, child := range item.Children {
				for _, ref := range child.References {
					pageKey := editorResourceID(ref.PageID)
					if pageKey == "" {
						continue
					}
					ids := pageObjs[pageKey]
					if ids == nil {
						ids = make(map[string]bool)
						pageObjs[pageKey] = ids
					}
					for _, oid := range ref.ObjectIDs {
						if k := editorResourceID(oid); k != "" {
							ids[k] = true
						}
					}
				}
			}
			for pageKey, ids := range pageObjs {
				if result == nil {
					result = make(map[string][]ooxExportTable)
				}
				result[pageKey] = append(result[pageKey], ooxExportTable{
					table:     meta.Value,
					framePt:   framePt,
					objectIDs: ids,
					anchors:   meta.Anchors,
					order:     -1,
				})
			}
		}
	}
	return result
}

// ooxHasImageColorEffects 判断图像颜色特效配置是否包含需光栅化处理的有效滤镜
// 入参: eff 可选图像颜色特效
// 返回: bool 是否含有效颜色特效
func ooxHasImageColorEffects(eff *ooxgo.SceneImageEffects) bool {
	return eff != nil && (eff.Grayscale || eff.HasBiLevel || eff.HasDuotone || eff.HasAlphaMod || math.Abs(eff.Luminance) > 1e-4 || math.Abs(eff.Contrast) > 1e-4 || (eff.ColorFrom != nil && eff.ColorTo != nil) || eff.ColorReplace != nil)
}

// ooxHydrateTableFrames 结合页面对象真实Boundary与字体定义补齐OFDGo.Table的页面pt位置框和单元格字体族映射
// 入参: r 渲染器, page 页面内容, pageBox 页面物理毫米框, tables 待补齐的页面表格切片
// 返回: []ooxExportTable 独立补齐后的表格副本
func ooxHydrateTableFrames(r *Renderer, page *PageContent, pageBox Box, tables []ooxExportTable) []ooxExportTable {
	if len(tables) == 0 || page == nil {
		return tables
	}
	out := make([]ooxExportTable, len(tables))
	copy(out, tables)
	objBounds := make(map[string]gfxgo.Rect)
	compResByObj := make(map[string]string)
	var collectBlock func(objs []GraphicObject, texts []TextObject, paths []PathObject, imgs []ImageObject, comps []CompositeObject, blocks []PageBlock)
	recordBound := func(id, bStr string) {
		k := editorResourceID(id)
		if k == "" || bStr == "" {
			return
		}
		if b, err := ParseBox(bStr); err == nil && b.W > 0 && b.H > 0 {
			objBounds[k] = gfxgo.RectXYWH((b.X-pageBox.X)*ooxPtPerMM, (b.Y-pageBox.Y)*ooxPtPerMM, b.W*ooxPtPerMM, b.H*ooxPtPerMM)
		}
	}
	collectBlock = func(objs []GraphicObject, texts []TextObject, paths []PathObject, imgs []ImageObject, comps []CompositeObject, blocks []PageBlock) {
		if len(objs) > 0 {
			for _, o := range objs {
				switch o.Type {
				case "TextObject":
					if o.TextObject != nil {
						recordBound(o.TextObject.ID, o.TextObject.Boundary)
					}
				case "PathObject":
					if o.PathObject != nil {
						recordBound(o.PathObject.ID, o.PathObject.Boundary)
					}
				case "ImageObject":
					if o.ImageObject != nil {
						recordBound(o.ImageObject.ID, o.ImageObject.Boundary)
					}
				case "CompositeObject":
					if o.CompositeObject != nil {
						recordBound(o.CompositeObject.ID, o.CompositeObject.Boundary)
						if k := editorResourceID(o.CompositeObject.ID); k != "" && o.CompositeObject.ResourceID != "" {
							compResByObj[k] = o.CompositeObject.ResourceID
						}
					}
				}
			}
		} else {
			for _, t := range texts {
				recordBound(t.ID, t.Boundary)
			}
			for _, p := range paths {
				recordBound(p.ID, p.Boundary)
			}
			for _, im := range imgs {
				recordBound(im.ID, im.Boundary)
			}
			for _, cp := range comps {
				recordBound(cp.ID, cp.Boundary)
				if k := editorResourceID(cp.ID); k != "" && cp.ResourceID != "" {
					compResByObj[k] = cp.ResourceID
				}
			}
		}
		for _, pb := range blocks {
			collectBlock(pb.Objects, pb.TextObject, pb.PathObject, pb.ImageObject, pb.CompositeObject, pb.PageBlock)
		}
	}
	for _, layer := range page.Content.Layer {
		collectBlock(layer.Objects, layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject, layer.PageBlock)
	}
	for i := range out {
		var union gfxgo.Rect
		hasUnion := false
		var compResID string
		for oid := range out[i].objectIDs {
			if rb, ok := objBounds[oid]; ok {
				if !hasUnion {
					union = rb
					hasUnion = true
				} else {
					union = union.Union(rb)
				}
			}
			if compResID == "" && compResByObj[oid] != "" {
				compResID = compResByObj[oid]
			}
		}
		if hasUnion && union.Width() > 0 && union.Height() > 0 {
			out[i].framePt = union
		}
		if r != nil && compResID != "" && len(out[i].anchors) > 0 {
			if unit := r.compositeDefinition(compResID); unit != nil {
				unitObjs := unit.Objects
				masters := tableMasterCoords(out[i].table)
				if len(masters) == len(out[i].anchors) && len(unitObjs) > 0 {
					cloned := out[i].table.Clone()
					for mi, coord := range masters {
						runs := cloned.Cells[coord.row][coord.col].Content.Runs
						ancs := out[i].anchors[mi]
						for ri := 0; ri < len(runs) && ri < len(ancs); ri++ {
							idx := ancs[ri]
							if runs[ri].Format.Font == "" && idx >= 0 && idx < len(unitObjs) && unitObjs[idx].Type == "TextObject" && unitObjs[idx].TextObject != nil {
								runs[ri].Format.Font = unitObjs[idx].TextObject.Font
							}
						}
					}
					out[i].table = cloned
				}
			}
		}
		if r != nil {
			fnames := make(map[string]string)
			for _, row := range out[i].table.Cells {
				for _, cell := range row {
					for _, run := range cell.Content.Runs {
						fid := run.Format.Font
						if fid == "" {
							continue
						}
						if _, exists := fnames[fid]; exists {
							continue
						}
						if fd := r.fontDefinition(fid); fd != nil {
							if fd.FamilyName != "" {
								fnames[fid] = fd.FamilyName
							} else if fd.FontName != "" {
								fnames[fid] = fd.FontName
							}
						}
					}
				}
			}
			out[i].fontNames = fnames
		}
	}
	return out
}

// ooxExtractPage 单遍遍历OFD页面并提取文字、矢量路径、图片、链接与结构化表格
// 入参: ctx 取消Context, r 渲染器, page 页面内容, pageBox 页面物理毫米框, tables 本页OFDGo.Table列表
// 返回: *ooxExtractedPage 提取结果, error 遍历错误
func ooxExtractPage(ctx context.Context, r *Renderer, page *PageContent, pageBox Box, tables []ooxExportTable) (*ooxExtractedPage, error) {
	if page == nil {
		return nil, fmt.Errorf("page is nil")
	}
	hydrated := ooxHydrateTableFrames(r, page, pageBox, tables)
	links, _ := r.PageLinksContext(ctx, page)
	collector := &ooxPageCollector{
		ctx:      ctx,
		renderer: r,
		pageBox:  pageBox,
		links:    links,
		tables:   hydrated,
	}
	if err := r.WalkPageContext(ctx, page, collector); err != nil {
		return nil, err
	}
	ep := &ooxExtractedPage{
		originX: pageBox.X,
		originY: pageBox.Y,
		width:   pageBox.W * ooxPtPerMM,
		height:  pageBox.H * ooxPtPerMM,
		tables:  collector.tables,
		texts:   collector.texts,
		paths:   collector.paths,
		images:  collector.images,
		links:   links,
	}
	ooxAbsorbTextDecorations(ep)
	return ep, nil
}

// ooxAbsorbTextDecorations 识别紧贴文本底部或中部的水平细线并将其合并为文本的下划线或删除线属性
// 入参: ep 单页提取结果
func ooxAbsorbTextDecorations(ep *ooxExtractedPage) {
	if ep == nil || len(ep.texts) == 0 || len(ep.paths) == 0 {
		return
	}
	consumed := make([]bool, len(ep.paths))
	for pi, p := range ep.paths {
		if p.custom {
			continue
		}
		var x0, x1, yMid, thick float64
		if p.isLine {
			if math.Abs(p.p0.Y-p.p1.Y) > 1.0 {
				continue
			}
			x0, x1 = min(p.p0.X, p.p1.X), max(p.p0.X, p.p1.X)
			yMid = 0.5 * (p.p0.Y + p.p1.Y)
			if p.stroke != nil {
				thick = p.stroke.Width
			}
		} else if p.preset == "rect" && p.bounds.Height() <= 2.2 && p.bounds.Width() >= 6.0 {
			x0, x1 = p.bounds.Min.X, p.bounds.Max.X
			yMid = p.bounds.Center().Y
			thick = p.bounds.Height()
		} else {
			continue
		}
		segW := x1 - x0
		if segW < 6.0 || thick > 2.5 {
			continue
		}
		matched := false
		for ti := range ep.texts {
			tb := ep.texts[ti].bounds
			if tb.Width() < 2.0 || math.Abs(ep.texts[ti].rotation) > 2.0 {
				continue
			}
			ovL := max(x0, tb.Min.X)
			ovR := min(x1, tb.Max.X)
			if ovR-ovL < min(segW, tb.Width())*0.65 || segW > tb.Width()*1.35 {
				continue
			}
			fs := max(ep.texts[ti].fontSize, 6.0)
			if yMid >= tb.Max.Y-fs*0.25 && yMid <= tb.Max.Y+fs*0.35 {
				ep.texts[ti].underline = true
				matched = true
			} else if yMid >= tb.Min.Y+tb.Height()*0.30 && yMid <= tb.Min.Y+tb.Height()*0.70 {
				ep.texts[ti].strikeout = true
				matched = true
			}
		}
		if matched {
			consumed[pi] = true
		}
	}
	kept := ep.paths[:0]
	for pi, p := range ep.paths {
		if !consumed[pi] {
			kept = append(kept, p)
		}
	}
	ep.paths = kept
}

// ooxDetectGridTables 从未归属OFDGo.Table的矢量框线与文本自动几何重建表格并合并入ep.tables
// 入参: ep 单页提取结果
func ooxDetectGridTables(ep *ooxExtractedPage) {
	if ep == nil || len(ep.paths) < 3 {
		return
	}
	type rectFill struct {
		bounds gfxgo.Rect
		color  gfxgo.Color
		pathID int
	}
	var segs []ooxGridSeg
	var fills []rectFill
	for pi, p := range ep.paths {
		if p.custom {
			continue
		}
		if p.isLine {
			if p.stroke == nil {
				continue
			}
			dx := math.Abs(p.p1.X - p.p0.X)
			dy := math.Abs(p.p1.Y - p.p0.Y)
			if dy <= 1.5 && dx >= 8.0 {
				segs = append(segs, ooxGridSeg{horiz: true, pos: 0.5 * (p.p0.Y + p.p1.Y), start: min(p.p0.X, p.p1.X), end: max(p.p0.X, p.p1.X), pathID: pi, stroke: p.stroke})
			} else if dx <= 1.5 && dy >= 6.0 {
				segs = append(segs, ooxGridSeg{horiz: false, pos: 0.5 * (p.p0.X + p.p1.X), start: min(p.p0.Y, p.p1.Y), end: max(p.p0.Y, p.p1.Y), pathID: pi, stroke: p.stroke})
			}
			continue
		}
		if p.preset != "rect" || math.Abs(p.rotation) > 1.0 {
			continue
		}
		bw, bh := p.bounds.Width(), p.bounds.Height()
		if bw >= ep.width*0.92 && bh >= ep.height*0.92 {
			continue
		}
		if bh <= 2.5 && bw >= 8.0 {
			var st *ooxgo.SceneStroke
			if p.stroke != nil {
				st = p.stroke
			} else if p.fill != nil && p.fill.Kind == ooxgo.ScenePaintSolid {
				st = &ooxgo.SceneStroke{Paint: *p.fill, Width: max(bh, 0.5)}
			}
			segs = append(segs, ooxGridSeg{horiz: true, pos: p.bounds.Center().Y, start: p.bounds.Min.X, end: p.bounds.Max.X, pathID: pi, stroke: st})
			continue
		}
		if bw <= 2.5 && bh >= 6.0 {
			var st *ooxgo.SceneStroke
			if p.stroke != nil {
				st = p.stroke
			} else if p.fill != nil && p.fill.Kind == ooxgo.ScenePaintSolid {
				st = &ooxgo.SceneStroke{Paint: *p.fill, Width: max(bw, 0.5)}
			}
			segs = append(segs, ooxGridSeg{horiz: false, pos: p.bounds.Center().X, start: p.bounds.Min.Y, end: p.bounds.Max.Y, pathID: pi, stroke: st})
			continue
		}
		if bw >= 10.0 && bh >= 8.0 {
			if p.fill != nil && p.fill.Kind == ooxgo.ScenePaintSolid && p.fill.Color.A > 0 {
				fills = append(fills, rectFill{bounds: p.bounds, color: p.fill.Color, pathID: pi})
			}
			if p.stroke != nil {
				segs = append(segs,
					ooxGridSeg{horiz: true, pos: p.bounds.Min.Y, start: p.bounds.Min.X, end: p.bounds.Max.X, pathID: pi, stroke: p.stroke},
					ooxGridSeg{horiz: true, pos: p.bounds.Max.Y, start: p.bounds.Min.X, end: p.bounds.Max.X, pathID: pi, stroke: p.stroke},
					ooxGridSeg{horiz: false, pos: p.bounds.Min.X, start: p.bounds.Min.Y, end: p.bounds.Max.Y, pathID: pi, stroke: p.stroke},
					ooxGridSeg{horiz: false, pos: p.bounds.Max.X, start: p.bounds.Min.Y, end: p.bounds.Max.Y, pathID: pi, stroke: p.stroke},
				)
			}
		}
	}
	if len(segs) < 4 || len(segs) > 8000 {
		return
	}
	parent := make([]int, len(segs))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	const connTol = 3.0
	var hIndices, vIndices []int
	for i, sg := range segs {
		if sg.horiz {
			hIndices = append(hIndices, i)
		} else {
			vIndices = append(vIndices, i)
		}
	}
	if len(hIndices) < 2 || len(vIndices) < 2 {
		return
	}
	sort.Slice(hIndices, func(i, j int) bool {
		a, b := segs[hIndices[i]], segs[hIndices[j]]
		if a.pos != b.pos {
			return a.pos < b.pos
		}
		return a.start < b.start
	})
	for i := 0; i < len(hIndices); i++ {
		ai := hIndices[i]
		a := segs[ai]
		for j := i + 1; j < len(hIndices); j++ {
			bi := hIndices[j]
			b := segs[bi]
			if b.pos-a.pos > connTol {
				break
			}
			if a.end >= b.start-connTol && b.end >= a.start-connTol {
				union(ai, bi)
			}
		}
	}
	sort.Slice(vIndices, func(i, j int) bool {
		a, b := segs[vIndices[i]], segs[vIndices[j]]
		if a.pos != b.pos {
			return a.pos < b.pos
		}
		return a.start < b.start
	})
	for i := 0; i < len(vIndices); i++ {
		ai := vIndices[i]
		a := segs[ai]
		for j := i + 1; j < len(vIndices); j++ {
			bi := vIndices[j]
			b := segs[bi]
			if b.pos-a.pos > connTol {
				break
			}
			if a.end >= b.start-connTol && b.end >= a.start-connTol {
				union(ai, bi)
			}
		}
	}
	hByStart := slices.Clone(hIndices)
	sort.Slice(hByStart, func(i, j int) bool {
		return segs[hByStart[i]].start < segs[hByStart[j]].start
	})
	activeH := make([]int, 0, 32)
	hp := 0
	for _, vi := range vIndices {
		v := segs[vi]
		for hp < len(hByStart) && segs[hByStart[hp]].start-connTol <= v.pos {
			activeH = append(activeH, hByStart[hp])
			hp++
		}
		keptH := activeH[:0]
		for _, hi := range activeH {
			h := segs[hi]
			if h.end+connTol < v.pos {
				continue
			}
			keptH = append(keptH, hi)
			if h.pos >= v.start-connTol && h.pos <= v.end+connTol {
				union(hi, vi)
			}
		}
		activeH = keptH
	}
	compsMap := make(map[int][]int)
	for i := range segs {
		r := find(i)
		compsMap[r] = append(compsMap[r], i)
	}
	type gridComp struct {
		root     int
		minOrder int
		idxs     []int
	}
	compList := make([]gridComp, 0, len(compsMap))
	for root, idxs := range compsMap {
		minOrd := 1 << 30
		for _, idx := range idxs {
			if ord := ep.paths[segs[idx].pathID].order; ord < minOrd {
				minOrd = ord
			}
		}
		compList = append(compList, gridComp{root: root, minOrder: minOrd, idxs: idxs})
	}
	sort.Slice(compList, func(i, j int) bool {
		if compList[i].minOrder != compList[j].minOrder {
			return compList[i].minOrder < compList[j].minOrder
		}
		return compList[i].root < compList[j].root
	})
	clusterCoords := func(vals []float64, tol float64) []float64 {
		if len(vals) == 0 {
			return nil
		}
		sort.Float64s(vals)
		var out []float64
		sum, cnt := vals[0], 1
		for i := 1; i < len(vals); i++ {
			if vals[i]-sum/float64(cnt) <= tol {
				sum += vals[i]
				cnt++
			} else {
				out = append(out, sum/float64(cnt))
				sum, cnt = vals[i], 1
			}
		}
		out = append(out, sum/float64(cnt))
		return out
	}
	usedPaths := make(map[int]bool)
	usedTexts := make(map[int]bool)
	for _, comp := range compList {
		idxs := comp.idxs
		var hSegs, vSegs []ooxGridSeg
		var yRaw, xRaw []float64
		minOrder := comp.minOrder
		var sampleStroke *ooxgo.SceneStroke
		for _, idx := range idxs {
			sg := segs[idx]
			if sampleStroke == nil && sg.stroke != nil {
				sampleStroke = sg.stroke
			}
			if sg.horiz {
				hSegs = append(hSegs, sg)
				yRaw = append(yRaw, sg.pos)
			} else {
				vSegs = append(vSegs, sg)
				xRaw = append(xRaw, sg.pos)
			}
		}
		if len(hSegs) < 2 || len(vSegs) < 2 {
			continue
		}
		ys := clusterCoords(yRaw, 2.5)
		xs := clusterCoords(xRaw, 2.5)
		nRows := len(ys) - 1
		nCols := len(xs) - 1
		if nRows < 1 || nCols < 1 || (nRows == 1 && nCols == 1) {
			continue
		}
		framePt := gfxgo.Rect{Min: gfxgo.Pt(xs[0], ys[0]), Max: gfxgo.Pt(xs[nCols], ys[nRows])}
		if framePt.Width() < 24.0 || framePt.Height() < 12.0 {
			continue
		}
		hBuckets := make([][]ooxGridSeg, len(ys))
		for _, h := range hSegs {
			idx := sort.SearchFloat64s(ys, h.pos-3.0)
			for idx < len(ys) && ys[idx] <= h.pos+3.0 {
				hBuckets[idx] = append(hBuckets[idx], h)
				idx++
			}
		}
		vBuckets := make([][]ooxGridSeg, len(xs))
		for _, v := range vSegs {
			idx := sort.SearchFloat64s(xs, v.pos-3.0)
			for idx < len(xs) && xs[idx] <= v.pos+3.0 {
				vBuckets[idx] = append(vBuckets[idx], v)
				idx++
			}
		}
		hasHWall := func(rEdge, c int) bool {
			x0, x1 := xs[c], xs[c+1]
			span := x1 - x0
			if span <= 1e-3 {
				return true
			}
			covered := 0.0
			for _, h := range hBuckets[rEdge] {
				ov := min(h.end, x1) - max(h.start, x0)
				if ov > 0 {
					covered += ov
				}
			}
			return covered >= span*0.65
		}
		hasVWall := func(r, cEdge int) bool {
			y0, y1 := ys[r], ys[r+1]
			span := y1 - y0
			if span <= 1e-3 {
				return true
			}
			covered := 0.0
			for _, v := range vBuckets[cEdge] {
				ov := min(v.end, y1) - max(v.start, y0)
				if ov > 0 {
					covered += ov
				}
			}
			return covered >= span*0.65
		}
		topHits, botHits, leftHits, rightHits := 0, 0, 0, 0
		for c := 0; c < nCols; c++ {
			if hasHWall(0, c) {
				topHits++
			}
			if hasHWall(nRows, c) {
				botHits++
			}
		}
		for r := 0; r < nRows; r++ {
			if hasVWall(r, 0) {
				leftHits++
			}
			if hasVWall(r, nCols) {
				rightHits++
			}
		}
		if topHits == 0 && botHits == 0 || leftHits == 0 && rightHits == 0 {
			continue
		}
		var inTexts []int
		for ti, txt := range ep.texts {
			if usedTexts[ti] {
				continue
			}
			if ooxBoxCenterInRect(txt.bounds, gfxgo.Rect{Min: gfxgo.Pt(framePt.Min.X-2, framePt.Min.Y-2), Max: gfxgo.Pt(framePt.Max.X+2, framePt.Max.Y+2)}) {
				inTexts = append(inTexts, ti)
			}
		}
		if len(inTexts) == 0 && nRows*nCols <= 4 {
			continue
		}
		cells := make([][]TableCell, nRows)
		for r := 0; r < nRows; r++ {
			cells[r] = make([]TableCell, nCols)
		}
		covered := make([][]bool, nRows)
		for r := 0; r < nRows; r++ {
			covered[r] = make([]bool, nCols)
		}
		for r := 0; r < nRows; r++ {
			for c := 0; c < nCols; c++ {
				if covered[r][c] {
					cells[r][c] = TableCell{Covered: true}
					continue
				}
				cs := 1
				for c+cs < nCols && !covered[r][c+cs] && !hasVWall(r, c+cs) {
					cs++
				}
				rs := 1
				for r+rs < nRows {
					canExtend := true
					for dc := 0; dc < cs; dc++ {
						if covered[r+rs][c+dc] || hasHWall(r+rs, c+dc) {
							canExtend = false
							break
						}
					}
					if canExtend && c+cs < nCols && !hasVWall(r+rs, c+cs) {
						canExtend = false
					}
					if !canExtend {
						break
					}
					rs++
				}
				for dr := 0; dr < rs; dr++ {
					for dc := 0; dc < cs; dc++ {
						if dr != 0 || dc != 0 {
							covered[r+dr][c+dc] = true
						}
					}
				}
				cells[r][c] = TableCell{RowSpan: rs, ColSpan: cs}
			}
		}
		cols := make([]TableColumn, nCols)
		for c := 0; c < nCols; c++ {
			cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
		}
		rows := make([]TableRow, nRows)
		for r := 0; r < nRows; r++ {
			rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0), Header: r == 0}
		}
		cellTexts := make([][][]ooxExtractedText, nRows)
		for r := 0; r < nRows; r++ {
			cellTexts[r] = make([][]ooxExtractedText, nCols)
		}
		compUsedTexts := make(map[int]bool)
		compUsedPaths := make(map[int]bool)
		for _, ti := range inTexts {
			center := ep.texts[ti].bounds.Center()
			rHit := -1
			for r := 0; r < nRows; r++ {
				if center.Y >= ys[r]-2.0 && center.Y <= ys[r+1]+2.0 {
					rHit = r
					break
				}
			}
			cHit := -1
			for c := 0; c < nCols; c++ {
				if center.X >= xs[c]-2.0 && center.X <= xs[c+1]+2.0 {
					cHit = c
					break
				}
			}
			if rHit < 0 || cHit < 0 {
				continue
			}
			mr, mc := rHit, cHit
			for rr := rHit; rr >= 0; rr-- {
				found := false
				for cc := cHit; cc >= 0; cc-- {
					if !cells[rr][cc].Covered && rr+max(cells[rr][cc].RowSpan, 1) > rHit && cc+max(cells[rr][cc].ColSpan, 1) > cHit {
						mr, mc = rr, cc
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			cellTexts[mr][mc] = append(cellTexts[mr][mc], ep.texts[ti])
			compUsedTexts[ti] = true
		}
		fnames := make(map[string]string)
		for r := 0; r < nRows; r++ {
			for c := 0; c < nCols; c++ {
				if cells[r][c].Covered {
					continue
				}
				rs := max(cells[r][c].RowSpan, 1)
				cs := max(cells[r][c].ColSpan, 1)
				cb := gfxgo.Rect{Min: gfxgo.Pt(xs[c], ys[r]), Max: gfxgo.Pt(xs[c+cs], ys[r+rs])}
				for _, rf := range fills {
					if !usedPaths[rf.pathID] && !compUsedPaths[rf.pathID] && ooxBoxCenterInRect(rf.bounds, cb) && rf.bounds.Width() >= cb.Width()*0.7 && rf.bounds.Height() >= cb.Height()*0.7 {
						cells[r][c].Background = fmt.Sprintf("%d %d %d", ooxClampByte(float64(rf.color.R)), ooxClampByte(float64(rf.color.G)), ooxClampByte(float64(rf.color.B)))
						compUsedPaths[rf.pathID] = true
						break
					}
				}
				items := cellTexts[r][c]
				if len(items) == 0 {
					continue
				}
				vLines := ooxClusterTextLines(items)
				var runs []RichTextRun
				align := "left"
				if len(vLines) > 0 {
					lGap := vLines[0].bounds.Min.X - cb.Min.X
					rGap := cb.Max.X - vLines[0].bounds.Max.X
					if vLines[0].bounds.Width() < cb.Width()*0.8 && lGap > 4 && rGap > 4 && math.Abs(lGap-rGap) <= max(cb.Width()*0.12, 6.0) {
						align = "center"
					} else if vLines[0].bounds.Width() < cb.Width()*0.75 && lGap > cb.Width()*0.2 && rGap <= 8 {
						align = "right"
					}
				}
				for li, ln := range vLines {
					if li > 0 {
						runs = append(runs, RichTextRun{Text: "\n", Format: TextFormat{Size: ln.fontSize * ooxMMPerPt}})
					}
					for k, it := range ln.items {
						txt := it.text
						if k > 0 && it.bounds.Min.X-ln.items[k-1].bounds.Max.X > max(it.fontSize*0.28, 2.0) && !strings.HasPrefix(txt, " ") {
							txt = " " + txt
						}
						clrStr := fmt.Sprintf("%d %d %d", ooxClampByte(float64(it.color.R)), ooxClampByte(float64(it.color.G)), ooxClampByte(float64(it.color.B)))
						if it.fontFamily != "" {
							fnames[it.fontFamily] = it.fontFamily
						}
						runs = append(runs, RichTextRun{
							Text: txt,
							Format: TextFormat{
								Font:      it.fontFamily,
								Size:      it.fontSize * ooxMMPerPt,
								Bold:      it.bold,
								Italic:    it.italic,
								Underline: it.underline,
								Strikeout: it.strikeout,
								Color:     clrStr,
							},
						})
					}
				}
				cells[r][c].Content = RichText{Layout: TextLayout{Align: align, Wrap: true}, Runs: runs}
			}
		}
		bdrClr := "120 130 150"
		bdrW := 0.25
		if sampleStroke != nil {
			bdrW = max(sampleStroke.Width*ooxMMPerPt, 0.15)
			if sampleStroke.Paint.Kind == ooxgo.ScenePaintSolid {
				c := sampleStroke.Paint.Color
				bdrClr = fmt.Sprintf("%d %d %d", ooxClampByte(float64(c.R)), ooxClampByte(float64(c.G)), ooxClampByte(float64(c.B)))
			}
		}
		tbl := Table{
			Columns: cols,
			Rows:    rows,
			Cells:   cells,
			Style:   TableStyle{Border: TableBorder{Style: TableBorderSolid, Width: bdrW, Color: bdrClr}},
		}
		if !tableGridValid(tbl) {
			continue
		}
		for ti := range compUsedTexts {
			usedTexts[ti] = true
		}
		for pi := range compUsedPaths {
			usedPaths[pi] = true
		}
		for _, idx := range idxs {
			usedPaths[segs[idx].pathID] = true
		}
		ep.tables = append(ep.tables, ooxExportTable{
			table:     tbl,
			framePt:   framePt,
			fontNames: fnames,
			order:     minOrder,
		})
	}
	if len(usedPaths) > 0 {
		kept := ep.paths[:0]
		for i, p := range ep.paths {
			if !usedPaths[i] {
				kept = append(kept, p)
			}
		}
		ep.paths = kept
	}
	if len(usedTexts) > 0 {
		kept := ep.texts[:0]
		for i, t := range ep.texts {
			if !usedTexts[i] {
				kept = append(kept, t)
			}
		}
		ep.texts = kept
	}
}

// ooxBoxCenterInRect 判断矩形中心点是否落在目标矩形内
// 入参: box 待检矩形, target 目标区域
// 返回: bool 是否命中
func ooxBoxCenterInRect(box, target gfxgo.Rect) bool {
	c := box.Center()
	return c.X >= target.Min.X && c.X <= target.Max.X && c.Y >= target.Min.Y && c.Y <= target.Max.Y
}

// ooxRectContainsRect 判断外矩形在容差内是否包含内矩形
// 入参: outer 外矩形, inner 内矩形, tol 容差pt
// 返回: bool 是否包含
func ooxRectContainsRect(outer, inner gfxgo.Rect, tol float64) bool {
	if outer.Empty() || inner.Empty() {
		return false
	}
	return inner.Min.X >= outer.Min.X-tol && inner.Min.Y >= outer.Min.Y-tol && inner.Max.X <= outer.Max.X+tol && inner.Max.Y <= outer.Max.Y+tol
}

// ooxSplitTextColumns 检测页面是否存在双栏或多栏正文布局，返回跨栏顶部/底部文本与按栏拆分后的文本列表及栏数与栏间距
// 入参: items 页面文本对象切片, pageW 页面宽pt
// 返回: [][]ooxExtractedText 按阅读顺序排好的分组（跨栏顶部、各栏由左到右、跨栏底部）, int 栏数, float64 栏间距pt
func ooxSplitTextColumns(items []ooxExtractedText, pageW float64) ([][]ooxExtractedText, int, float64) {
	if len(items) < 6 || pageW <= 120 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	minX, maxX := pageW, 0.0
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		if it.bounds.Min.X < minX {
			minX = it.bounds.Min.X
		}
		if it.bounds.Max.X > maxX {
			maxX = it.bounds.Max.X
		}
	}
	spanW := maxX - minX
	if spanW < 150 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	narrowItems := make([]ooxExtractedText, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.text) != "" && it.bounds.Width() < spanW*0.58 {
			narrowItems = append(narrowItems, it)
		}
	}
	if len(narrowItems) < 6 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	bins := int(math.Ceil(spanW / 2.0))
	if bins < 20 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	occ := make([]int, bins)
	for _, it := range narrowItems {
		b0 := max(0, int(math.Floor((it.bounds.Min.X-minX)/2.0)))
		b1 := min(bins-1, int(math.Ceil((it.bounds.Max.X-minX)/2.0)))
		for b := b0; b <= b1; b++ {
			occ[b]++
		}
	}
	type gapSpan struct {
		x0, x1 float64
	}
	var gaps []gapSpan
	start := -1
	for b := 0; b < bins; b++ {
		if occ[b] == 0 {
			if start < 0 {
				start = b
			}
		} else if start >= 0 {
			gx0 := minX + float64(start)*2.0
			gx1 := minX + float64(b)*2.0
			if gx1-gx0 >= 12.0 && gx0 > minX+spanW*0.18 && gx1 < maxX-spanW*0.18 {
				gaps = append(gaps, gapSpan{x0: gx0, x1: gx1})
			}
			start = -1
		}
	}
	if len(gaps) == 0 || len(gaps) > 3 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	cuts := make([]float64, len(gaps))
	avgGutter := 0.0
	for i, g := range gaps {
		cuts[i] = 0.5 * (g.x0 + g.x1)
		avgGutter += g.x1 - g.x0
	}
	avgGutter /= float64(len(gaps))
	nCols := len(cuts) + 1
	cols := make([][]ooxExtractedText, nCols)
	var spanning []ooxExtractedText
	colMinY := math.Inf(1)
	colMaxY := math.Inf(-1)
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		crosses := false
		for _, cut := range cuts {
			if it.bounds.Min.X < cut-2.0 && it.bounds.Max.X > cut+2.0 {
				crosses = true
				break
			}
		}
		if crosses {
			spanning = append(spanning, it)
			continue
		}
		cx := it.bounds.Center().X
		colIdx := 0
		for colIdx < len(cuts) && cx > cuts[colIdx] {
			colIdx++
		}
		cols[colIdx] = append(cols[colIdx], it)
		if it.bounds.Min.Y < colMinY {
			colMinY = it.bounds.Min.Y
		}
		if it.bounds.Max.Y > colMaxY {
			colMaxY = it.bounds.Max.Y
		}
	}
	validCols := 0
	for _, col := range cols {
		if len(col) >= 2 {
			validCols++
		}
	}
	if validCols < 2 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	var topSpan, botSpan []ooxExtractedText
	for _, it := range spanning {
		if it.bounds.Center().Y <= colMinY+12.0 {
			topSpan = append(topSpan, it)
		} else {
			botSpan = append(botSpan, it)
		}
	}
	var groups [][]ooxExtractedText
	if len(topSpan) > 0 {
		groups = append(groups, topSpan)
	}
	for _, col := range cols {
		if len(col) > 0 {
			groups = append(groups, col)
		}
	}
	if len(botSpan) > 0 {
		groups = append(groups, botSpan)
	}
	return groups, nCols, avgGutter
}

// ooxClusterTextLines 将页面文本对象按视觉行纵坐标聚类并按横坐标升序排列
// 入参: items 页面文本对象切片
// 返回: []ooxVisualLine 有序视觉行列表
func ooxClusterTextLines(items []ooxExtractedText) []ooxVisualLine {
	if len(items) == 0 {
		return nil
	}
	sorted := make([]ooxExtractedText, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		sorted = append(sorted, it)
	}
	if len(sorted) == 0 {
		return nil
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		yi := sorted[i].bounds.Center().Y
		yj := sorted[j].bounds.Center().Y
		if yi != yj {
			return yi < yj
		}
		return sorted[i].bounds.Min.X < sorted[j].bounds.Min.X
	})
	var lines []ooxVisualLine
	for _, it := range sorted {
		cy := it.bounds.Center().Y
		placed := false
		if len(lines) > 0 {
			last := &lines[len(lines)-1]
			tol := max(min(last.fontSize, it.fontSize)*0.55, 4.0)
			if math.Abs(cy-last.bounds.Center().Y) <= tol && math.Abs(it.rotation-last.items[0].rotation) <= 2.0 {
				last.items = append(last.items, it)
				last.bounds = last.bounds.Union(it.bounds)
				placed = true
			}
		}
		if !placed {
			lines = append(lines, ooxVisualLine{
				bounds:   it.bounds,
				items:    []ooxExtractedText{it},
				fontSize: it.fontSize,
			})
		}
	}
	for i := range lines {
		ln := &lines[i]
		sort.SliceStable(ln.items, func(a, b int) bool {
			return ln.items[a].bounds.Min.X < ln.items[b].bounds.Min.X
		})
		var sb strings.Builder
		totalChars := 0
		weightedSize := 0.0
		boldChars := 0
		minOrd := ln.items[0].order
		maxOrd := ln.items[0].order
		for k, it := range ln.items {
			if it.order < minOrd {
				minOrd = it.order
			}
			if it.order > maxOrd {
				maxOrd = it.order
			}
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				if gap > max(it.fontSize*0.28, 2.0) && !strings.HasSuffix(sb.String(), " ") && !strings.HasPrefix(it.text, " ") {
					sb.WriteByte(' ')
				}
			}
			sb.WriteString(it.text)
			n := len([]rune(strings.TrimSpace(it.text)))
			if n <= 0 {
				n = 1
			}
			totalChars += n
			weightedSize += it.fontSize * float64(n)
			if it.bold {
				boldChars += n
			}
		}
		ln.text = strings.TrimSpace(sb.String())
		ln.minOrder = minOrd
		ln.maxOrder = maxOrd
		if totalChars > 0 {
			ln.fontSize = weightedSize / float64(totalChars)
			ln.boldRatio = float64(boldChars) / float64(totalChars)
		}
	}
	return lines
}

// ooxNormalizeHFPattern 将页眉页脚文本中的数字折叠为页码占位符用于多页重复识别
// 入参: s 原始视觉行文本
// 返回: string 规范化模式串, bool 是否包含页码数字
func ooxNormalizeHFPattern(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	var sb strings.Builder
	hasNum := false
	inNum := false
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			if !inNum {
				sb.WriteString("{N}")
				inNum = true
				hasNum = true
			}
			continue
		}
		inNum = false
		if !unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String(), hasNum
}

// ooxDetectDocxHeadersFooters 在多页文档中识别顶部重复页眉与底部重复页脚或页码并输出待剔除行索引
// 入参: pages 已提取页面列表, pageLines 各页视觉行列表
// 返回: ooxDocxHFResult 检测出的页眉页脚与跳行表
func ooxDetectDocxHeadersFooters(pages []*ooxExtractedPage, pageLines [][]ooxVisualLine) ooxDocxHFResult {
	res := ooxDocxHFResult{skipByPage: make(map[int]map[int]bool)}
	if len(pages) < 2 {
		return res
	}
	type cand struct {
		pages map[int]int
		raw   string
		hasN  bool
	}
	hdrCands := make(map[string]*cand)
	ftrCands := make(map[string]*cand)
	for pi, ep := range pages {
		lines := pageLines[pi]
		topLim := ep.height * 0.12
		botLim := ep.height * 0.88
		for li, ln := range lines {
			if ln.text == "" || len([]rune(ln.text)) > 80 {
				continue
			}
			pat, hasN := ooxNormalizeHFPattern(ln.text)
			if pat == "" {
				continue
			}
			if ln.bounds.Max.Y <= topLim {
				c := hdrCands[pat]
				if c == nil {
					c = &cand{pages: make(map[int]int), raw: ln.text, hasN: hasN}
					hdrCands[pat] = c
				}
				if _, exists := c.pages[pi]; !exists {
					c.pages[pi] = li
				}
			} else if ln.bounds.Min.Y >= botLim {
				c := ftrCands[pat]
				if c == nil {
					c = &cand{pages: make(map[int]int), raw: ln.text, hasN: hasN}
					ftrCands[pat] = c
				}
				if _, exists := c.pages[pi]; !exists {
					c.pages[pi] = li
				}
			}
		}
	}
	minHits := max(2, (len(pages)+1)/2)
	pickBest := func(m map[string]*cand) (string, *cand) {
		bestPat := ""
		var best *cand
		for pat, c := range m {
			if len(c.pages) >= minHits && (best == nil || len(c.pages) > len(best.pages) || (len(c.pages) == len(best.pages) && pat < bestPat)) {
				bestPat = pat
				best = c
			}
		}
		return bestPat, best
	}
	formatHF := func(pat string, c *cand) string {
		if !c.hasN {
			return c.raw
		}
		if strings.Count(pat, "{N}") == 2 {
			out := strings.Replace(pat, "{N}", "{PAGE}", 1)
			return strings.Replace(out, "{N}", "{NUMPAGES}", 1)
		}
		if pat == "{N}" || strings.Contains(pat, "页") || strings.Contains(pat, "-") || strings.Contains(pat, "—") {
			return strings.ReplaceAll(pat, "{N}", "{PAGE}")
		}
		return c.raw
	}
	if pat, c := pickBest(hdrCands); c != nil {
		res.headerText = formatHF(pat, c)
		for pi, li := range c.pages {
			if res.skipByPage[pi] == nil {
				res.skipByPage[pi] = make(map[int]bool)
			}
			res.skipByPage[pi][li] = true
		}
	}
	if pat, c := pickBest(ftrCands); c != nil {
		res.footerText = formatHF(pat, c)
		for pi, li := range c.pages {
			if res.skipByPage[pi] == nil {
				res.skipByPage[pi] = make(map[int]bool)
			}
			res.skipByPage[pi][li] = true
		}
	}
	return res
}

// ooxDetectListPrefix 识别视觉行首的项目符号或有序列表编号前缀并返回拆分结果
// 入参: text 视觉行文本
// 返回: string 列表标签, string 剥离前缀后的正文, bool 是否命中列表
func ooxDetectListPrefix(text string) (string, string, bool) {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) < 2 {
		return "", trimmed, false
	}
	switch runes[0] {
	case '•', '▪', '◦', '◆', '❖', '●', '○', '■', '□', '-', '·':
		if len(runes) >= 3 && (runes[1] == ' ' || runes[1] == '\t') {
			rest := strings.TrimSpace(string(runes[2:]))
			if rest != "" {
				return string(runes[0]) + " ", rest, true
			}
		}
	}
	i := 0
	for i < len(runes) && i < 4 && runes[i] >= '0' && runes[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(runes) && (runes[i] == '.' || runes[i] == '、' || runes[i] == ')') {
		rest := strings.TrimSpace(string(runes[i+1:]))
		if rest != "" && (runes[i] == '、' || runes[i+1] == ' ' || runes[i+1] == '\t') {
			return string(runes[:i+1]) + " ", rest, true
		}
	}
	if (runes[0] == '(' || runes[0] == '（') && len(runes) >= 4 {
		j := 1
		for j < len(runes) && j < 4 && runes[j] >= '0' && runes[j] <= '9' {
			j++
		}
		if j > 1 && j < len(runes) && (runes[j] == ')' || runes[j] == '）') {
			rest := strings.TrimSpace(string(runes[j+1:]))
			if rest != "" {
				return string(runes[:j+1]) + " ", rest, true
			}
		}
	}
	return "", trimmed, false
}

// ooxTableBorderToSceneStroke 将OFD TableBorder转换为ooxgo.SceneStroke
// 入参: b 单元格边, fallback 默认边框
// 返回: *ooxgo.SceneStroke 描边对象，隐藏边返回nil, bool 是否显式设置
func ooxTableBorderToSceneStroke(b *TableBorder, fallback TableBorder) (*ooxgo.SceneStroke, bool) {
	if b == nil {
		return nil, false
	}
	if b.Style == TableBorderNone {
		return nil, true
	}
	eff := mergeTableBorder(fallback, *b)
	clr := gfxgo.Color{R: 0.55, G: 0.60, B: 0.64, A: 1}
	if parsed, ok := ooxParseRGBString(eff.Color); ok {
		clr = parsed
	}
	w := eff.Width * ooxPtPerMM
	if w <= 0 {
		w = 0.5
	}
	st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(clr), Width: w}
	switch eff.Style {
	case TableBorderDashed:
		st.Dash = []float64{4 * w, 2 * w}
	case TableBorderDotted:
		st.Dash = []float64{w, 2 * w}
	}
	return st, true
}

// ooxTableBorderToExcel 将OFD TableBorder转换为XLSX CellBorder
// 入参: b 单元格边, fallback 默认边框
// 返回: *ooxgo.CellBorder Excel边框对象，隐藏边返回nil
func ooxTableBorderToExcel(b *TableBorder, fallback TableBorder) *ooxgo.CellBorder {
	eff := fallback
	if b != nil {
		if b.Style == TableBorderNone {
			return nil
		}
		eff = mergeTableBorder(fallback, *b)
	}
	if eff.Style == TableBorderNone {
		return nil
	}
	clr := gfxgo.Color{R: 0.65, G: 0.68, B: 0.72, A: 1}
	if parsed, ok := ooxParseRGBString(eff.Color); ok {
		clr = parsed
	}
	style := "thin"
	switch eff.Style {
	case TableBorderDashed:
		style = "dashed"
	case TableBorderDotted:
		style = "dotted"
	default:
		if eff.Width*ooxPtPerMM >= 1.8 {
			style = "thick"
		} else if eff.Width*ooxPtPerMM >= 1.1 {
			style = "medium"
		}
	}
	return &ooxgo.CellBorder{Style: style, Color: &clr}
}

// ooxBuildPPTXSlide 将单页提取结果按物理尺寸1:1及原始Z-Order映射为可编辑PPTX幻灯片（保留自定义矢量路径、图片旋转裁剪、原生表格与多段富文本）
// 入参: slide 目标幻灯片, ep 单页提取结果, slideW 幻灯片宽pt, slideH 幻灯片高pt
func ooxBuildPPTXSlide(slide *ooxgo.Slide, ep *ooxExtractedPage, slideW, slideH float64) {
	if slide == nil || ep == nil {
		return
	}
	scaleX, scaleY := 1.0, 1.0
	if ep.width > 0 && ep.height > 0 && (math.Abs(ep.width-slideW) > 1.0 || math.Abs(ep.height-slideH) > 1.0) {
		scale := min(slideW/ep.width, slideH/ep.height)
		scaleX, scaleY = scale, scale
	}
	scaleRect := func(r gfxgo.Rect) gfxgo.Rect {
		return gfxgo.Rect{
			Min: gfxgo.Pt(r.Min.X*scaleX, r.Min.Y*scaleY),
			Max: gfxgo.Pt(r.Max.X*scaleX, r.Max.Y*scaleY),
		}
	}
	lines := ooxClusterTextLines(ep.texts)
	type textGroup struct {
		lines    []ooxVisualLine
		bounds   gfxgo.Rect
		minOrder int
		maxOrder int
		rotation float64
		align    string
	}
	var tGroups []textGroup
	for _, ln := range lines {
		if ln.text == "" {
			continue
		}
		rot := 0.0
		if len(ln.items) > 0 {
			rot = ln.items[0].rotation
		}
		align := "left"
		if ep.width > 0 {
			lGap := ln.bounds.Min.X
			rGap := ep.width - ln.bounds.Max.X
			if ln.bounds.Width() < ep.width*0.72 && lGap > 24 && rGap > 24 && math.Abs(lGap-rGap) <= max(ep.width*0.06, 10.0) {
				align = "center"
			} else if ln.bounds.Width() < ep.width*0.60 && lGap > ep.width*0.30 && rGap <= 36 {
				align = "right"
			}
		}
		merged := false
		if len(tGroups) > 0 && math.Abs(rot) <= 1.0 {
			prev := &tGroups[len(tGroups)-1]
			lastLn := prev.lines[len(prev.lines)-1]
			vGap := ln.bounds.Min.Y - lastLn.bounds.Max.Y
			lineH := max(lastLn.bounds.Height(), lastLn.fontSize)
			sameLeft := math.Abs(ln.bounds.Min.X-lastLn.bounds.Min.X) <= max(lastLn.fontSize*2.5, 24.0)
			sameCenter := align == "center" && prev.align == "center" && math.Abs(ln.bounds.Center().X-lastLn.bounds.Center().X) <= 16.0
			sameRight := align == "right" && prev.align == "right" && math.Abs(ln.bounds.Max.X-lastLn.bounds.Max.X) <= 12.0
			if math.Abs(prev.rotation) <= 1.0 && prev.align == align && (sameLeft || sameCenter || sameRight) && vGap >= -2.0 && vGap <= lineH*1.1 && math.Abs(ln.fontSize-lastLn.fontSize) <= 2.5 && ln.minOrder >= prev.maxOrder {
				blocked := false
				uBox := prev.bounds.Union(ln.bounds)
				for _, p := range ep.paths {
					if p.order > prev.maxOrder && p.order < ln.minOrder && !p.bounds.Intersect(uBox).Empty() {
						blocked = true
						break
					}
				}
				if !blocked {
					for _, im := range ep.images {
						if im.order > prev.maxOrder && im.order < ln.minOrder && !im.bounds.Intersect(uBox).Empty() {
							blocked = true
							break
						}
					}
				}
				if !blocked {
					prev.lines = append(prev.lines, ln)
					prev.bounds = uBox
					if ln.maxOrder > prev.maxOrder {
						prev.maxOrder = ln.maxOrder
					}
					merged = true
				}
			}
		}
		if !merged {
			tGroups = append(tGroups, textGroup{
				lines:    []ooxVisualLine{ln},
				bounds:   ln.bounds,
				minOrder: ln.minOrder,
				maxOrder: ln.maxOrder,
				rotation: rot,
				align:    align,
			})
		}
	}
	zItems := make([]ooxPPTXZItem, 0, len(ep.paths)+len(ep.images)+len(ep.tables)+len(tGroups))
	for i, p := range ep.paths {
		zItems = append(zItems, ooxPPTXZItem{kind: 0, order: p.order, index: i})
	}
	for i, im := range ep.images {
		zItems = append(zItems, ooxPPTXZItem{kind: 1, order: im.order, index: i})
	}
	for i, et := range ep.tables {
		ord := et.order
		if ord < 0 {
			ord = 0
		}
		zItems = append(zItems, ooxPPTXZItem{kind: 2, order: ord, index: i})
	}
	for i, tg := range tGroups {
		zItems = append(zItems, ooxPPTXZItem{kind: 3, order: tg.minOrder, index: i})
	}
	sort.SliceStable(zItems, func(i, j int) bool {
		if zItems[i].order != zItems[j].order {
			return zItems[i].order < zItems[j].order
		}
		return zItems[i].kind < zItems[j].kind
	})
	usedLinks := make(map[string]bool)
	for _, zi := range zItems {
		switch zi.kind {
		case 0:
			p := ep.paths[zi.index]
			sb := scaleRect(p.bounds)
			if !p.custom && !p.isLine && p.fill != nil && p.stroke == nil && sb.Width() >= slideW*0.95 && sb.Height() >= slideH*0.95 && slide.Background == nil && len(slide.Elements) == 0 {
				cp := *p.fill
				slide.Background = &cp
				continue
			}
			if p.custom && !p.path.Empty() {
				if sb.Width() < 0.25 && sb.Height() < 0.25 {
					continue
				}
				localMat := gfxgo.Translate(-sb.Min.X, -sb.Min.Y).Mul(gfxgo.Scale(scaleX, scaleY))
				localPath := p.path.Transform(localMat)
				slide.AddCustomShape(localPath, sb, p.fill, p.stroke)
				continue
			}
			if p.isLine {
				if p.stroke == nil {
					continue
				}
				x0, y0 := p.p0.X*scaleX, p.p0.Y*scaleY
				x1, y1 := p.p1.X*scaleX, p.p1.Y*scaleY
				lb := gfxgo.Rect{
					Min: gfxgo.Pt(min(x0, x1), min(y0, y1)),
					Max: gfxgo.Pt(max(x0, x1), max(y0, y1)),
				}
				el := slide.AddShape("line", lb, nil, p.stroke)
				if x1 < x0 {
					el.FlipH = true
				}
				if y1 < y0 {
					el.FlipV = true
				}
				continue
			}
			if sb.Width() < 0.25 && sb.Height() < 0.25 {
				continue
			}
			el := slide.AddShape(p.preset, sb, p.fill, p.stroke)
			if math.Abs(p.rotation) > 0.05 {
				el.Rotation = p.rotation
			}
			if p.preset == "roundRect" && p.cornerRatio > 0 {
				el.AdjustValues = map[string]float64{"adj": p.cornerRatio}
			}
		case 1:
			img := ep.images[zi.index]
			ib := scaleRect(img.bounds)
			if ib.Width() < 0.5 || ib.Height() < 0.5 || len(img.data) == 0 {
				continue
			}
			el := slide.AddImage(ib, img.data, img.format)
			el.Rotation = img.rotation
			el.FlipH = img.flipH
			el.FlipV = img.flipV
			if !img.crop.Empty() {
				el.Crop = img.crop
			}
			if img.linkURI != "" {
				el.LinkURI = img.linkURI
				usedLinks[img.linkURI] = true
			}
		case 2:
			et := ep.tables[zi.index]
			nRows := len(et.table.Rows)
			nCols := len(et.table.Columns)
			if nRows == 0 || nCols == 0 {
				continue
			}
			colW := make([]float64, nCols)
			totalW := 0.0
			for c, col := range et.table.Columns {
				w := max(col.Width*ooxPtPerMM*scaleX, 12.0)
				colW[c] = w
				totalW += w
			}
			rowH := make([]float64, nRows)
			totalH := 0.0
			for rIdx, row := range et.table.Rows {
				h := max(row.Height*ooxPtPerMM*scaleY, 12.0)
				rowH[rIdx] = h
				totalH += h
			}
			tb := scaleRect(et.framePt)
			if tb.Width() <= 0 || tb.Height() <= 0 {
				tb = gfxgo.RectXYWH(36, 36, totalW, totalH)
			}
			el := slide.AddTable(tb, colW, rowH)
			defBorder := et.table.Style.Border
			for rIdx := 0; rIdx < nRows && rIdx < len(et.table.Cells); rIdx++ {
				for cIdx := 0; cIdx < nCols && cIdx < len(et.table.Cells[rIdx]); cIdx++ {
					src := et.table.Cells[rIdx][cIdx]
					dst := &el.Table.Rows[rIdx][cIdx]
					if src.Covered {
						dst.Merged = true
						continue
					}
					dst.RowSpan = max(src.RowSpan, 1)
					dst.ColSpan = max(src.ColSpan, 1)
					dst.Text = ooxTableCellPlainText(src)
					if bg, ok := ooxParseRGBString(src.Background); ok {
						dst.Fill = &bg
					}
					sides := [4]*TableBorder{src.Borders.Top, src.Borders.Right, src.Borders.Bottom, src.Borders.Left}
					for sIdx, sb := range sides {
						if sb != nil {
							st, _ := ooxTableBorderToSceneStroke(sb, defBorder)
							dst.Borders[sIdx] = st
						} else if defBorder.Style != TableBorderNone {
							st, _ := ooxTableBorderToSceneStroke(&defBorder, defBorder)
							dst.Borders[sIdx] = st
						}
					}
					switch src.VAlign {
					case TableVAlignTop:
						dst.VAlign = "top"
					case TableVAlignBottom:
						dst.VAlign = "bottom"
					default:
						dst.VAlign = "middle"
					}
					align := src.Content.Layout.Align
					if align == "" {
						align = "left"
					}
					var paras []ooxgo.SlideParagraph
					var curRuns []ooxgo.SlideRun
					for _, run := range src.Content.Runs {
						if run.Text == "" {
							continue
						}
						clr := gfxgo.Black
						if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
							clr = parsed
						}
						sz := run.Format.Size * ooxPtPerMM * scaleY
						if sz <= 0 {
							sz = 11
						}
						fam := et.fontNames[run.Format.Font]
						if fam == "" && run.Format.Font != "" && !strings.HasPrefix(run.Format.Font, "font") {
							if _, numErr := strconv.Atoi(run.Format.Font); numErr != nil {
								fam = run.Format.Font
							}
						}
						if fam == "" {
							fam = "Microsoft YaHei"
						}
						parts := strings.Split(run.Text, "\n")
						for pi, part := range parts {
							if pi > 0 {
								paras = append(paras, ooxgo.SlideParagraph{Align: align, Runs: curRuns})
								curRuns = nil
							}
							if part == "" {
								continue
							}
							curRuns = append(curRuns, ooxgo.SlideRun{
								Text:       part,
								FontFamily: fam,
								FontSize:   sz,
								Bold:       run.Format.Bold || (rIdx < len(et.table.Rows) && et.table.Rows[rIdx].Header),
								Italic:     run.Format.Italic,
								Underline:  run.Format.Underline,
								Strikeout:  run.Format.Strikeout,
								Color:      clr,
							})
						}
					}
					if len(curRuns) > 0 {
						paras = append(paras, ooxgo.SlideParagraph{Align: align, Runs: curRuns})
					}
					if len(paras) > 0 {
						dst.Paragraphs = paras
					}
				}
			}
		case 3:
			tg := tGroups[zi.index]
			tb := scaleRect(tg.bounds)
			maxFS := 10.0
			for _, ln := range tg.lines {
				if ln.fontSize > maxFS {
					maxFS = ln.fontSize
				}
			}
			padW := max(maxFS*0.6*scaleX, 6.0)
			padH := max(maxFS*0.25*scaleY, 3.0)
			tb = gfxgo.RectXYWH(max(0, tb.Min.X-1), max(0, tb.Min.Y-1), tb.Width()+padW, tb.Height()+padH)
			paras := make([]ooxgo.SlideParagraph, 0, len(tg.lines))
			for _, ln := range tg.lines {
				runs := make([]ooxgo.SlideRun, 0, len(ln.items))
				for k, it := range ln.items {
					txt := it.text
					if k > 0 {
						gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
						if gap > max(it.fontSize*0.28, 2.0) && !strings.HasPrefix(txt, " ") {
							txt = " " + txt
						}
					}
					fam := it.fontFamily
					if fam == "" {
						fam = "Microsoft YaHei"
					}
					sz := max(it.fontSize*scaleY, 6.0)
					if it.linkURI != "" {
						usedLinks[it.linkURI] = true
					}
					runs = append(runs, ooxgo.SlideRun{
						Text:       txt,
						FontFamily: fam,
						FontSize:   sz,
						Bold:       it.bold,
						Italic:     it.italic,
						Underline:  it.underline,
						Strikeout:  it.strikeout,
						Color:      it.color,
						LinkURI:    it.linkURI,
					})
				}
				paras = append(paras, ooxgo.SlideParagraph{Align: tg.align, Runs: runs})
			}
			slide.Elements = append(slide.Elements, &ooxgo.SlideElement{
				Kind:        "textbox",
				Name:        fmt.Sprintf("TextBox %d", len(slide.Elements)+1),
				Bounds:      tb,
				Rotation:    tg.rotation,
				PresetGeom:  "rect",
				Paragraphs:  paras,
				TextPadding: [4]float64{0, 0, 0, 0},
				TextVAlign:  "top",
				TextWrap:    true,
			})
		}
	}
	for _, lk := range ep.links {
		uri := strings.TrimSpace(lk.URI)
		if uri == "" || usedLinks[uri] || lk.Box.W <= 0 || lk.Box.H <= 0 {
			continue
		}
		lb := scaleRect(gfxgo.RectXYWH((lk.Box.X-ep.originX)*ooxPtPerMM, (lk.Box.Y-ep.originY)*ooxPtPerMM, lk.Box.W*ooxPtPerMM, lk.Box.H*ooxPtPerMM))
		el := slide.AddShape("rect", lb, nil, nil)
		el.LinkURI = uri
	}
}

// ooxApplyMergeBorders 为合并单元格区域内全部从属格补齐外围边框与背景填充，防止Excel导出断线
// 入参: sh 目标工作表, r0 起始行, c0 起始列, r1 结束行, c1 结束列, base 主单元格样式
func ooxApplyMergeBorders(sh *ooxgo.Sheet, r0, c0, r1, c1 int, base *ooxgo.CellStyle) {
	if sh == nil || base == nil || (r0 == r1 && c0 == c1) {
		return
	}
	for r := r0; r <= r1; r++ {
		for c := c0; c <= c1; c++ {
			if r == r0 && c == c0 {
				continue
			}
			sub := *base
			sub.Borders = [4]*ooxgo.CellBorder{}
			if r == r0 {
				sub.Borders[0] = base.Borders[0]
			}
			if c == c1 {
				sub.Borders[1] = base.Borders[1]
			}
			if r == r1 {
				sub.Borders[2] = base.Borders[2]
			}
			if c == c0 {
				sub.Borders[3] = base.Borders[3]
			}
			sh.SetCellStyle(r, c, &sub)
		}
	}
}

// ooxWriteInvoiceSheet 将OFD电子发票结构化字段与货物明细写入“发票明细”工作表（带边框补全、货币百分比格式、SUM汇总公式与横向适应页宽打印）
// 入参: wb 目标工作簿, invoices 发票列表
func ooxWriteInvoiceSheet(wb *ooxgo.Workbook, invoices []Invoice) {
	sh := wb.AddSheet("发票明细")
	sh.PageSetup.Landscape = true
	sh.PageSetup.FitToPage = true
	sh.PageSetup.FitToWidth = 1
	sh.PageSetup.FitToHeight = 0
	sh.PageSetup.PrintGridLines = true
	sh.PageSetup.HorizontalCentered = true
	headerBg := gfxgo.Color{R: 0.89, G: 0.93, B: 0.98, A: 1}
	titleBg := gfxgo.Color{R: 0.22, G: 0.36, B: 0.58, A: 1}
	sumBg := gfxgo.Color{R: 0.94, G: 0.96, B: 0.99, A: 1}
	white := gfxgo.White
	borderClr := gfxgo.Color{R: 0.72, G: 0.76, B: 0.82, A: 1}
	thin := &ooxgo.CellBorder{Style: "thin", Color: &borderClr}
	allBorders := [4]*ooxgo.CellBorder{thin, thin, thin, thin}
	titleStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 12, Bold: true, FontColor: &white, FillColor: &titleBg, HAlign: "center", VAlign: "center", Borders: allBorders}
	headerStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &headerBg, HAlign: "center", VAlign: "center", Borders: allBorders}
	labelStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &headerBg, HAlign: "left", VAlign: "center", Borders: allBorders}
	cellStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, VAlign: "center", WrapText: true, Borders: allBorders}
	numStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, HAlign: "right", VAlign: "center", Borders: allBorders}
	moneyStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, HAlign: "right", VAlign: "center", NumFmt: "¥#,##0.00", Borders: allBorders}
	sumLabelStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &sumBg, HAlign: "center", VAlign: "center", Borders: allBorders}
	sumMoneyStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &sumBg, HAlign: "right", VAlign: "center", NumFmt: "¥#,##0.00", Borders: allBorders}
	row := 0
	setText := func(r, c int, val string, st *ooxgo.CellStyle) {
		sh.SetCellValue(r, c, val)
		sh.SetCellStyle(r, c, st)
	}
	setNumOrText := func(r, c int, val string, asMoney bool) *ooxgo.CellStyle {
		if fv, numFmt, ok := ooxParseNumericString(val); ok {
			sh.SetCellValue(r, c, fv)
			if asMoney {
				st := *moneyStyle
				if numFmt != "" && (strings.HasPrefix(numFmt, "¥") || strings.HasPrefix(numFmt, "$") || strings.HasPrefix(numFmt, "€")) {
					st.NumFmt = numFmt
				}
				sh.SetCellStyle(r, c, &st)
				return &st
			}
			st := *numStyle
			if numFmt != "" {
				st.NumFmt = numFmt
			}
			sh.SetCellStyle(r, c, &st)
			return &st
		}
		sh.SetCellValue(r, c, val)
		sh.SetCellStyle(r, c, cellStyle)
		return cellStyle
	}
	for idx, inv := range invoices {
		if idx > 0 {
			row++
		}
		title := "电子发票明细"
		if inv.Kind != "" {
			title = title + "（" + inv.Kind + "）"
		}
		setText(row, 0, title, titleStyle)
		_ = sh.MergeCells(row, 0, row, 7)
		ooxApplyMergeBorders(sh, row, 0, row, 7, titleStyle)
		sh.SetRowHeight(row, 24)
		row++
		kvPairs := [][4]string{
			{"发票代码", inv.Code, "发票号码", inv.Number},
			{"开票日期", inv.Date, "价税合计", inv.TotalAmount},
			{"合计金额", inv.Amount, "合计税额", inv.TaxAmount},
			{"购买方名称", inv.Buyer.Name, "购买方税号", inv.Buyer.TaxID},
			{"购买方地址电话", strings.TrimSpace(inv.Buyer.Address + " " + inv.Buyer.Phone), "购买方开户行账号", strings.TrimSpace(inv.Buyer.Bank + " " + inv.Buyer.Account)},
			{"销售方名称", inv.Seller.Name, "销售方税号", inv.Seller.TaxID},
			{"销售方地址电话", strings.TrimSpace(inv.Seller.Address + " " + inv.Seller.Phone), "销售方开户行账号", strings.TrimSpace(inv.Seller.Bank + " " + inv.Seller.Account)},
		}
		for _, kv := range kvPairs {
			setText(row, 0, kv[0], labelStyle)
			var leftSt *ooxgo.CellStyle
			if kv[0] == "合计金额" {
				leftSt = setNumOrText(row, 1, kv[1], true)
			} else {
				setText(row, 1, kv[1], cellStyle)
				leftSt = cellStyle
			}
			_ = sh.MergeCells(row, 1, row, 3)
			ooxApplyMergeBorders(sh, row, 1, row, 3, leftSt)
			setText(row, 4, kv[2], labelStyle)
			var rightSt *ooxgo.CellStyle
			if kv[2] == "价税合计" || kv[2] == "合计税额" {
				rightSt = setNumOrText(row, 5, kv[3], true)
			} else {
				setText(row, 5, kv[3], cellStyle)
				rightSt = cellStyle
			}
			_ = sh.MergeCells(row, 5, row, 7)
			ooxApplyMergeBorders(sh, row, 5, row, 7, rightSt)
			sh.SetRowHeight(row, 20)
			row++
		}
		if inv.Remarks != "" {
			setText(row, 0, "备注", labelStyle)
			setText(row, 1, inv.Remarks, cellStyle)
			_ = sh.MergeCells(row, 1, row, 7)
			ooxApplyMergeBorders(sh, row, 1, row, 7, cellStyle)
			sh.SetRowHeight(row, 20)
			row++
		}
		if len(inv.Items) > 0 {
			headers := []string{"项目名称", "规格型号", "单位", "数量", "单价", "金额", "税率", "税额"}
			for c, h := range headers {
				setText(row, c, h, headerStyle)
			}
			sh.SetRowHeight(row, 20)
			row++
			itemStart := row + 1
			for _, item := range inv.Items {
				setText(row, 0, item.Name, cellStyle)
				setText(row, 1, item.Specification, cellStyle)
				setText(row, 2, item.Unit, cellStyle)
				setNumOrText(row, 3, item.Quantity, false)
				setNumOrText(row, 4, item.UnitPrice, true)
				setNumOrText(row, 5, item.Amount, true)
				setNumOrText(row, 6, item.TaxRate, false)
				setNumOrText(row, 7, item.TaxAmount, true)
				sh.SetRowHeight(row, 19)
				row++
			}
			itemEnd := row
			setText(row, 0, "明细合计", sumLabelStyle)
			_ = sh.MergeCells(row, 0, row, 4)
			ooxApplyMergeBorders(sh, row, 0, row, 4, sumLabelStyle)
			sh.SetCellFormula(row, 5, fmt.Sprintf("SUM(F%d:F%d)", itemStart, itemEnd))
			sh.SetCellStyle(row, 5, sumMoneyStyle)
			setText(row, 6, "", sumLabelStyle)
			sh.SetCellFormula(row, 7, fmt.Sprintf("SUM(H%d:H%d)", itemStart, itemEnd))
			sh.SetCellStyle(row, 7, sumMoneyStyle)
			sh.SetRowHeight(row, 20)
			row++
		}
	}
	colWidths := []float64{130, 90, 50, 65, 95, 95, 60, 95}
	for c, w := range colWidths {
		sh.SetColWidth(c, w)
	}
}

// ooxWriteTableToSheet 将结构化表格精确写入XLSX工作表，保留合并格完整边框、富文本、真实字族与数值格式
// 入参: sh 目标工作表, et 提取表格结构, startRow 起始零基行号
// 返回: int 写入后的下一行号
func ooxWriteTableToSheet(sh *ooxgo.Sheet, et ooxExportTable, startRow int) int {
	tbl := et.table
	for c, col := range tbl.Columns {
		wPt := max(col.Width*ooxPtPerMM, 36.0)
		if prev, ok := sh.ColWidths[c]; !ok || wPt > prev {
			sh.SetColWidth(c, wPt)
		}
	}
	resolveFont := func(fid string) string {
		if et.fontNames != nil {
			if fam := et.fontNames[fid]; fam != "" {
				return fam
			}
		}
		if fid != "" {
			if _, err := strconv.Atoi(fid); err != nil {
				return fid
			}
		}
		return "Microsoft YaHei"
	}
	defBorder := tbl.Style.Border
	for rIdx, row := range tbl.Rows {
		outR := startRow + rIdx
		if row.Height > 0 {
			sh.SetRowHeight(outR, max(row.Height*ooxPtPerMM, 16.0))
		}
		if rIdx >= len(tbl.Cells) {
			continue
		}
		for cIdx, cell := range tbl.Cells[rIdx] {
			if cell.Covered {
				continue
			}
			rs := max(cell.RowSpan, 1)
			cs := max(cell.ColSpan, 1)
			borders := [4]*ooxgo.CellBorder{
				ooxTableBorderToExcel(cell.Borders.Top, defBorder),
				ooxTableBorderToExcel(cell.Borders.Right, defBorder),
				ooxTableBorderToExcel(cell.Borders.Bottom, defBorder),
				ooxTableBorderToExcel(cell.Borders.Left, defBorder),
			}
			st := &ooxgo.CellStyle{
				FontFamily: "Microsoft YaHei",
				FontSize:   10,
				Bold:       row.Header,
				VAlign:     "center",
				WrapText:   true,
				Borders:    borders,
			}
			switch cell.VAlign {
			case TableVAlignTop:
				st.VAlign = "top"
			case TableVAlignBottom:
				st.VAlign = "bottom"
			}
			if bg, ok := ooxParseRGBString(cell.Background); ok {
				st.FillColor = &bg
			}
			var richRuns []ooxgo.CellRichRun
			multiStyle := false
			for _, run := range cell.Content.Runs {
				if run.Text == "" {
					continue
				}
				fam := resolveFont(run.Format.Font)
				sz := run.Format.Size * ooxPtPerMM
				if sz <= 0 {
					sz = 10
				}
				var fc *gfxgo.Color
				if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
					cp := parsed
					fc = &cp
				}
				rr := ooxgo.CellRichRun{
					Text:       run.Text,
					FontFamily: fam,
					FontSize:   sz,
					Bold:       run.Format.Bold || row.Header,
					Italic:     run.Format.Italic,
					Underline:  run.Format.Underline,
					Strikeout:  run.Format.Strikeout,
					Color:      fc,
				}
				if len(richRuns) > 0 {
					prev := richRuns[0]
					sameColor := (prev.Color == nil && rr.Color == nil) || (prev.Color != nil && rr.Color != nil && *prev.Color == *rr.Color)
					if prev.FontFamily != rr.FontFamily || math.Abs(prev.FontSize-rr.FontSize) > 0.2 || prev.Bold != rr.Bold || prev.Italic != rr.Italic || prev.Underline != rr.Underline || prev.Strikeout != rr.Strikeout || !sameColor {
						multiStyle = true
					}
				}
				richRuns = append(richRuns, rr)
			}
			if len(richRuns) > 0 {
				first := richRuns[0]
				st.FontFamily = first.FontFamily
				st.FontSize = first.FontSize
				st.Bold = first.Bold
				st.Italic = first.Italic
				st.Underline = first.Underline
				st.Strikeout = first.Strikeout
				st.FontColor = first.Color
			}
			if cell.Content.Layout.Align != "" {
				st.HAlign = cell.Content.Layout.Align
			}
			text := ooxTableCellPlainText(cell)
			if multiStyle {
				sh.SetCellRichText(outR, cIdx, richRuns)
			} else if fv, numFmt, ok := ooxParseNumericString(text); ok {
				sh.SetCellValue(outR, cIdx, fv)
				if numFmt != "" {
					st.NumFmt = numFmt
				}
				if st.HAlign == "" {
					st.HAlign = "right"
				}
			} else {
				sh.SetCellValue(outR, cIdx, text)
			}
			sh.SetCellStyle(outR, cIdx, st)
			if rs > 1 || cs > 1 {
				_ = sh.MergeCells(outR, cIdx, outR+rs-1, cIdx+cs-1)
				ooxApplyMergeBorders(sh, outR, cIdx, outR+rs-1, cIdx+cs-1, st)
			}
		}
	}
	return startRow + len(tbl.Rows)
}

// ooxWriteLinesToSheet 使用全局X坐标柱状聚类对齐列位置，将页面非表格视觉文本行高保真写入XLSX工作表
// 入参: sh 目标工作表, lines 页面视觉行列表, startRow 起始零基行号
// 返回: int 写入后的下一行号
func ooxWriteLinesToSheet(sh *ooxgo.Sheet, lines []ooxVisualLine, startRow int) int {
	if len(lines) == 0 {
		return startRow
	}
	rowSpans := make([][]ooxSheetSpan, len(lines))
	var allX []float64
	avgFS := 0.0
	fsCnt := 0
	for li, ln := range lines {
		if len(ln.items) == 0 {
			continue
		}
		if ln.fontSize > 0 {
			avgFS += ln.fontSize
			fsCnt++
		}
		var spans []ooxSheetSpan
		var cur ooxSheetSpan
		var curBuf strings.Builder
		flushSpan := func() {
			if txt := strings.TrimSpace(curBuf.String()); txt != "" {
				cur.text = txt
				spans = append(spans, cur)
			}
			cur = ooxSheetSpan{}
			curBuf.Reset()
		}
		for k, it := range ln.items {
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				colThreshold := max(it.fontSize*1.35, 14.0)
				if gap >= colThreshold {
					flushSpan()
				} else if gap > max(it.fontSize*0.28, 2.0) && !strings.HasSuffix(curBuf.String(), " ") && !strings.HasPrefix(it.text, " ") {
					curBuf.WriteByte(' ')
				}
			}
			if len(cur.items) == 0 {
				cur.minX = it.bounds.Min.X
			} else {
				cur.minX = min(cur.minX, it.bounds.Min.X)
			}
			cur.items = append(cur.items, it)
			curBuf.WriteString(it.text)
		}
		flushSpan()
		rowSpans[li] = spans
		for _, sp := range spans {
			allX = append(allX, sp.minX)
		}
	}
	if fsCnt > 0 {
		avgFS /= float64(fsCnt)
	} else {
		avgFS = 10.0
	}
	colTol := max(avgFS*1.5, 14.0)
	sort.Float64s(allX)
	var colAnchors []float64
	if len(allX) > 0 {
		sum, cnt := allX[0], 1
		for i := 1; i < len(allX); i++ {
			if allX[i]-sum/float64(cnt) <= colTol {
				sum += allX[i]
				cnt++
			} else {
				colAnchors = append(colAnchors, sum/float64(cnt))
				sum, cnt = allX[i], 1
			}
		}
		colAnchors = append(colAnchors, sum/float64(cnt))
	}
	row := startRow
	colMaxW := make(map[int]float64)
	for li, spans := range rowSpans {
		if len(spans) == 0 {
			continue
		}
		lastCol := -1
		for _, sp := range spans {
			bestCol := 0
			if len(colAnchors) > 0 {
				bestDist := math.Inf(1)
				for ci, ax := range colAnchors {
					if d := math.Abs(sp.minX - ax); d < bestDist {
						bestDist = d
						bestCol = ci
					}
				}
			}
			if bestCol <= lastCol {
				bestCol = lastCol + 1
			}
			lastCol = bestCol
			first := sp.items[0]
			fam := first.fontFamily
			if fam == "" {
				fam = "Microsoft YaHei"
			}
			clr := first.color
			st := &ooxgo.CellStyle{
				FontFamily: fam,
				FontSize:   max(first.fontSize, 8.0),
				Bold:       first.bold,
				Italic:     first.italic,
				Underline:  first.underline,
				Strikeout:  first.strikeout,
				FontColor:  &clr,
				VAlign:     "center",
			}
			var richRuns []ooxgo.CellRichRun
			multiStyle := false
			linkURI := ""
			for k, it := range sp.items {
				if linkURI == "" && it.linkURI != "" {
					linkURI = it.linkURI
				}
				txt := it.text
				if k > 0 && it.bounds.Min.X-sp.items[k-1].bounds.Max.X > max(it.fontSize*0.28, 2.0) && !strings.HasPrefix(txt, " ") {
					txt = " " + txt
				}
				ic := it.color
				ifam := it.fontFamily
				if ifam == "" {
					ifam = "Microsoft YaHei"
				}
				rr := ooxgo.CellRichRun{
					Text:       txt,
					FontFamily: ifam,
					FontSize:   max(it.fontSize, 8.0),
					Bold:       it.bold,
					Italic:     it.italic,
					Underline:  it.underline,
					Strikeout:  it.strikeout,
					Color:      &ic,
				}
				if len(richRuns) > 0 {
					p0 := richRuns[0]
					if p0.FontFamily != rr.FontFamily || math.Abs(p0.FontSize-rr.FontSize) > 0.2 || p0.Bold != rr.Bold || p0.Italic != rr.Italic || p0.Underline != rr.Underline || p0.Strikeout != rr.Strikeout || *p0.Color != *rr.Color {
						multiStyle = true
					}
				}
				richRuns = append(richRuns, rr)
			}
			if multiStyle {
				sh.SetCellRichText(row, bestCol, richRuns)
			} else if fv, numFmt, ok := ooxParseNumericString(sp.text); ok {
				sh.SetCellValue(row, bestCol, fv)
				if numFmt != "" {
					st.NumFmt = numFmt
				}
				st.HAlign = "right"
			} else {
				sh.SetCellValue(row, bestCol, sp.text)
			}
			sh.SetCellStyle(row, bestCol, st)
			if linkURI != "" {
				sh.SetHyperlink(row, bestCol, linkURI, "")
			}
			estW := min(max(float64(len([]rune(sp.text)))*8.5+16, 48.0), 260.0)
			if estW > colMaxW[bestCol] {
				colMaxW[bestCol] = estW
			}
		}
		sh.SetRowHeight(row, max(lines[li].fontSize*1.5, 18.0))
		row++
	}
	for c, w := range colMaxW {
		if prev, ok := sh.ColWidths[c]; !ok || w > prev {
			sh.SetColWidth(c, w)
		}
	}
	return row
}

// ooxWriteImagesToSheet 将OFD页面提取的图像与签章外观按物理位置写入XLSX工作表绘图层
// 入参: sh 目标工作表, ep 单页提取结果, usedRows 已占用内容行数
func ooxWriteImagesToSheet(sh *ooxgo.Sheet, ep *ooxExtractedPage, usedRows int) {
	if sh == nil || ep == nil || len(ep.images) == 0 {
		return
	}
	maxCol := 8
	for c := range sh.ColWidths {
		if c+1 > maxCol {
			maxCol = c + 1
		}
	}
	totalRows := max(usedRows, 1)
	for i, img := range ep.images {
		if len(img.data) == 0 || img.bounds.Width() < 2 || img.bounds.Height() < 2 {
			continue
		}
		fromCol := 0
		fromRow := usedRows + 1
		if ep.width > 0 {
			fromCol = min(max(int(math.Floor(img.bounds.Min.X/ep.width*float64(maxCol))), 0), maxCol)
		}
		if ep.height > 0 && usedRows > 0 {
			fromRow = min(max(int(math.Floor(img.bounds.Min.Y/ep.height*float64(totalRows))), 0), usedRows+2)
		}
		sh.AddImage(ooxgo.SheetImage{
			Data:     img.data,
			Format:   img.format,
			Name:     fmt.Sprintf("Image %d", i+1),
			FromCol:  fromCol,
			FromRow:  fromRow,
			Width:    img.bounds.Width(),
			Height:   img.bounds.Height(),
			OneCell:  true,
			Rotation: img.rotation,
			FlipH:    img.flipH,
			FlipV:    img.flipV,
			Crop:     img.crop,
		})
	}
}

// ooxBuildWordTable 将结构化表格转换为原生可编辑ooxgo.WordTable（精确处理双跨合并格VMergeContinue、真实字族、多段内容与四边独立边框）
// 入参: et 提取表格结构, maxW 页面版心最大可用宽度pt
// 返回: ooxgo.WordTable Word表格模型
func ooxBuildWordTable(et ooxExportTable, maxW float64) ooxgo.WordTable {
	tbl := et.table
	nRows := len(tbl.Rows)
	nCols := len(tbl.Columns)
	colWidths := make([]float64, nCols)
	totalW := 0.0
	for c, col := range tbl.Columns {
		colWidths[c] = max(col.Width*ooxPtPerMM, 18.0)
		totalW += colWidths[c]
	}
	if maxW > 0 && totalW > maxW {
		scale := maxW / totalW
		for c := range colWidths {
			colWidths[c] *= scale
		}
	}
	defBorder := tbl.Style.Border
	defaultStroke, _ := ooxTableBorderToSceneStroke(&defBorder, defBorder)
	if defaultStroke == nil && defBorder.Style != TableBorderNone {
		defaultStroke = &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(gfxgo.Color{R: 0.55, G: 0.60, B: 0.64, A: 1}), Width: 0.5}
	}
	wt := ooxgo.WordTable{
		ColWidths: colWidths,
		Borders:   [6]*ooxgo.SceneStroke{defaultStroke, defaultStroke, defaultStroke, defaultStroke, defaultStroke, defaultStroke},
		Rows:      make([]ooxgo.WordTableRow, 0, nRows),
	}
	type ownerInfo struct {
		mr, mc, rs, cs int
		valid          bool
	}
	owners := make([][]ownerInfo, nRows)
	for r := 0; r < nRows; r++ {
		owners[r] = make([]ownerInfo, nCols)
	}
	for r := 0; r < nRows && r < len(tbl.Cells); r++ {
		for c := 0; c < nCols && c < len(tbl.Cells[r]); c++ {
			cell := tbl.Cells[r][c]
			if cell.Covered || owners[r][c].valid {
				continue
			}
			rs := min(max(cell.RowSpan, 1), nRows-r)
			cs := min(max(cell.ColSpan, 1), nCols-c)
			for dr := 0; dr < rs; dr++ {
				for dc := 0; dc < cs; dc++ {
					owners[r+dr][c+dc] = ownerInfo{mr: r, mc: c, rs: rs, cs: cs, valid: true}
				}
			}
		}
	}
	resolveFont := func(fid string) string {
		if et.fontNames != nil {
			if fam := et.fontNames[fid]; fam != "" {
				return fam
			}
		}
		if fid != "" {
			if _, err := strconv.Atoi(fid); err != nil {
				return fid
			}
		}
		return "Microsoft YaHei"
	}
	spanWidth := func(cStart, cs int) float64 {
		cw := 0.0
		for k := 0; k < cs && cStart+k < nCols; k++ {
			cw += colWidths[cStart+k]
		}
		return cw
	}
	for rIdx, row := range tbl.Rows {
		wRow := ooxgo.WordTableRow{
			Height:   row.Height * ooxPtPerMM,
			IsHeader: row.Header,
		}
		if rIdx < len(tbl.Cells) {
			for cIdx := 0; cIdx < nCols; {
				own := owners[rIdx][cIdx]
				if !own.valid {
					wRow.Cells = append(wRow.Cells, ooxgo.WordTableCell{Width: spanWidth(cIdx, 1), ColSpan: 1, RowSpan: 1})
					cIdx++
					continue
				}
				if own.mr < rIdx {
					if own.mc == cIdx {
						wRow.Cells = append(wRow.Cells, ooxgo.WordTableCell{
							Width:          spanWidth(cIdx, own.cs),
							ColSpan:        own.cs,
							RowSpan:        1,
							VMergeContinue: true,
						})
					}
					cIdx += max(own.cs, 1)
					continue
				}
				if own.mc < cIdx {
					cIdx++
					continue
				}
				src := tbl.Cells[rIdx][cIdx]
				cs := own.cs
				rs := own.rs
				wCell := ooxgo.WordTableCell{
					Width:      spanWidth(cIdx, cs),
					ColSpan:    cs,
					RowSpan:    rs,
					VAlign:     "center",
					Padding:    [4]float64{3, 5, 3, 5},
					HasPadding: [4]bool{true, true, true, true},
				}
				switch src.VAlign {
				case TableVAlignTop:
					wCell.VAlign = "top"
				case TableVAlignBottom:
					wCell.VAlign = "bottom"
				}
				if bg, ok := ooxParseRGBString(src.Background); ok {
					wCell.Shading = &bg
				}
				sides := [4]*TableBorder{src.Borders.Top, src.Borders.Right, src.Borders.Bottom, src.Borders.Left}
				for sIdx, sb := range sides {
					if sb != nil {
						st, explicit := ooxTableBorderToSceneStroke(sb, defBorder)
						wCell.Borders[sIdx] = st
						wCell.ExplicitBorders[sIdx] = explicit
					}
				}
				align := src.Content.Layout.Align
				if align == "" {
					align = "left"
				}
				var blocks []ooxgo.WordBlock
				var curRuns []ooxgo.WordRun
				for _, run := range src.Content.Runs {
					if run.Text == "" {
						continue
					}
					clr := gfxgo.Black
					if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
						clr = parsed
					}
					sz := run.Format.Size * ooxPtPerMM
					if sz <= 0 {
						sz = 10.5
					}
					fam := resolveFont(run.Format.Font)
					parts := strings.Split(run.Text, "\n")
					for pi, part := range parts {
						if pi > 0 {
							blocks = append(blocks, ooxgo.WordBlock{
								Kind:      "paragraph",
								Paragraph: &ooxgo.WordParagraph{Align: align, ExplicitAlign: true, Runs: curRuns},
							})
							curRuns = nil
						}
						if part == "" {
							continue
						}
						curRuns = append(curRuns, ooxgo.WordRun{
							Text:         part,
							FontFamily:   fam,
							FontEastAsia: fam,
							FontSize:     sz,
							Bold:         run.Format.Bold || row.Header,
							Italic:       run.Format.Italic,
							Underline:    run.Format.Underline,
							Strikeout:    run.Format.Strikeout,
							Color:        clr,
						})
					}
				}
				if len(curRuns) > 0 || len(blocks) == 0 {
					blocks = append(blocks, ooxgo.WordBlock{
						Kind:      "paragraph",
						Paragraph: &ooxgo.WordParagraph{Align: align, ExplicitAlign: true, Runs: curRuns},
					})
				}
				wCell.Blocks = blocks
				wRow.Cells = append(wRow.Cells, wCell)
				cIdx += cs
			}
		}
		wt.Rows = append(wt.Rows, wRow)
	}
	return wt
}

// ooxInferBodyFontSize 按字符数加权统计全部页面的正文众数字号（单位pt）
// 入参: pages 已提取的页面列表
// 返回: float64 正文众数字号pt
func ooxInferBodyFontSize(pages []*ooxExtractedPage) float64 {
	hist := make(map[int]int)
	for _, ep := range pages {
		for _, it := range ep.texts {
			n := len([]rune(strings.TrimSpace(it.text)))
			if n <= 0 || it.fontSize <= 0 {
				continue
			}
			bucket := int(math.Round(it.fontSize * 2.0))
			hist[bucket] += n
		}
	}
	bestBucket := 21
	bestCount := 0
	for bucket, cnt := range hist {
		if cnt > bestCount || (cnt == bestCount && bucket < bestBucket) {
			bestBucket = bucket
			bestCount = cnt
		}
	}
	if bestCount == 0 {
		return 10.5
	}
	return float64(bestBucket) / 2.0
}

// ooxBuildDOCXSection 结合多节异形页、页眉页脚、多栏布局、矢量红线与形状、表格、大纲树和真实段距行距将页面重组为可编辑DOCX文档
// 入参: doc 目标Word文档, pages 已提取页面列表, bodySize 正文众数字号pt, outlineLevels 大纲标题到层级映射
func ooxBuildDOCXSection(doc *ooxgo.WordDocument, pages []*ooxExtractedPage, bodySize float64, outlineLevels map[string]int) {
	if len(pages) == 0 {
		return
	}
	calcMargins := func(ep *ooxExtractedPage) (pageW, pageH, mLeft, mRight, mTop, mBot float64) {
		pageW, pageH = ep.width, ep.height
		if pageW <= 0 {
			pageW = ooxDefaultWidthPt
		}
		if pageH <= 0 {
			pageH = ooxDefaultHeightPt
		}
		minX, maxX := pageW, 0.0
		minY, maxY := pageH, 0.0
		for _, it := range ep.texts {
			minX = min(minX, it.bounds.Min.X)
			maxX = max(maxX, it.bounds.Max.X)
			minY = min(minY, it.bounds.Min.Y)
			maxY = max(maxY, it.bounds.Max.Y)
		}
		for _, et := range ep.tables {
			if !et.framePt.Empty() {
				minX = min(minX, et.framePt.Min.X)
				maxX = max(maxX, et.framePt.Max.X)
				minY = min(minY, et.framePt.Min.Y)
				maxY = max(maxY, et.framePt.Max.Y)
			}
		}
		mLeft, mRight, mTop, mBot = 72.0, 72.0, 64.0, 64.0
		if minX < maxX {
			mLeft = min(max(minX*0.85, 28.0), 90.0)
			mRight = min(max((pageW-maxX)*0.85, 28.0), 90.0)
		}
		if minY < maxY {
			mTop = min(max(minY*0.85, 28.0), 80.0)
			mBot = min(max((pageH-maxY)*0.85, 28.0), 80.0)
		}
		return pageW, pageH, mLeft, mRight, mTop, mBot
	}
	rawPageLines := make([][]ooxVisualLine, len(pages))
	for i, ep := range pages {
		rawPageLines[i] = ooxClusterTextLines(ep.texts)
	}
	hf := ooxDetectDocxHeadersFooters(pages, rawPageLines)
	makeHFBlock := func(txt string) *ooxgo.WordHeaderFooter {
		if strings.TrimSpace(txt) == "" {
			return nil
		}
		clr := gfxgo.Color{R: 0.45, G: 0.45, B: 0.45, A: 1}
		return &ooxgo.WordHeaderFooter{
			Blocks: []ooxgo.WordBlock{{
				Kind: "paragraph",
				Paragraph: &ooxgo.WordParagraph{
					Align:         "center",
					ExplicitAlign: true,
					Runs: []ooxgo.WordRun{{
						Text:         txt,
						FontFamily:   "Microsoft YaHei",
						FontEastAsia: "Microsoft YaHei",
						FontSize:     9.0,
						Color:        clr,
					}},
				},
			}},
		}
	}
	lineToRuns := func(ln *ooxVisualLine, stripPrefix string) []ooxgo.WordRun {
		runs := make([]ooxgo.WordRun, 0, len(ln.items))
		remStrip := stripPrefix
		for k, it := range ln.items {
			txt := it.text
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				if gap > max(it.fontSize*0.28, 2.0) && !strings.HasPrefix(txt, " ") {
					txt = " " + txt
				}
			}
			if remStrip != "" {
				tr := strings.TrimLeft(txt, " \t")
				if strings.HasPrefix(tr, strings.TrimSpace(remStrip)) {
					txt = strings.TrimLeft(strings.TrimPrefix(tr, strings.TrimSpace(remStrip)), " \t")
					remStrip = ""
				} else {
					remStrip = ""
				}
				if txt == "" {
					continue
				}
			}
			fam := it.fontFamily
			if fam == "" {
				fam = "Microsoft YaHei"
			}
			run := ooxgo.WordRun{
				Text:         txt,
				FontFamily:   fam,
				FontEastAsia: fam,
				FontSize:     it.fontSize,
				Bold:         it.bold,
				Italic:       it.italic,
				Underline:    it.underline,
				Strikeout:    it.strikeout,
				Color:        it.color,
				LinkURI:      it.linkURI,
			}
			if len(runs) > 0 {
				prev := &runs[len(runs)-1]
				if prev.FontFamily == run.FontFamily && math.Abs(prev.FontSize-run.FontSize) < 0.2 && prev.Bold == run.Bold && prev.Italic == run.Italic && prev.Underline == run.Underline && prev.Strikeout == run.Strikeout && prev.Color == run.Color && prev.LinkURI == run.LinkURI {
					prev.Text += run.Text
					continue
				}
			}
			runs = append(runs, run)
		}
		return runs
	}
	detectHeading := func(ln *ooxVisualLine) int {
		if len(outlineLevels) > 0 {
			if lvl, ok := outlineLevels[ooxNormalizeHeadingKey(ln.text)]; ok {
				return lvl
			}
		}
		runes := []rune(ln.text)
		if len(runes) == 0 || len(runes) > 60 {
			return 0
		}
		last := runes[len(runes)-1]
		if last == '，' || last == ',' || last == ';' || last == '；' {
			return 0
		}
		if ln.fontSize >= bodySize*1.45 {
			return 1
		}
		if ln.fontSize >= bodySize*1.22 {
			return 2
		}
		if ln.fontSize >= bodySize*1.08 && ln.boldRatio >= 0.7 {
			return 3
		}
		return 0
	}
	detectAlign := func(ln *ooxVisualLine, leftEdge, rightEdge float64) string {
		if rightEdge <= leftEdge {
			return "left"
		}
		lGap := ln.bounds.Min.X - leftEdge
		rGap := rightEdge - ln.bounds.Max.X
		w := ln.bounds.Width()
		avail := rightEdge - leftEdge
		if w < avail*0.75 && lGap > 18 && rGap > 18 && math.Abs(lGap-rGap) <= max(avail*0.08, 12.0) {
			return "center"
		}
		if w < avail*0.65 && lGap > avail*0.25 && rGap <= 18 {
			return "right"
		}
		return "left"
	}
	endsSentence := func(s string) bool {
		runes := []rune(strings.TrimSpace(s))
		if len(runes) == 0 {
			return true
		}
		switch runes[len(runes)-1] {
		case '。', '！', '？', '：', '.', '!', '?', ':':
			return true
		}
		return false
	}
	doc.Sections = nil
	var curSecW, curSecH float64
	var mLeft, mRight, contentW float64
	for pageIdx, ep := range pages {
		pw, ph, ml, mr, mt, mb := calcMargins(ep)
		newSection := pageIdx == 0 || math.Abs(pw-curSecW) > 2.0 || math.Abs(ph-curSecH) > 2.0 || (pw > ph) != (curSecW > curSecH)
		if newSection {
			sec := ooxgo.WordSection{
				PageWidth:    pw,
				PageHeight:   ph,
				Landscape:    pw > ph,
				MarginTop:    mt,
				MarginBottom: mb,
				MarginLeft:   ml,
				MarginRight:  mr,
				Header:       makeHFBlock(hf.headerText),
				Footer:       makeHFBlock(hf.footerText),
			}
			if pageIdx > 0 {
				sec.SectionType = "nextPage"
			}
			doc.AddSection(sec)
			curSecW, curSecH = pw, ph
			mLeft, mRight = ml, mr
			contentW = max(pw-ml-mr, 120.0)
		}
		skipLines := hf.skipByPage[pageIdx]
		var bodyTexts []ooxExtractedText
		if len(skipLines) == 0 {
			bodyTexts = ep.texts
		} else {
			skipIDs := make(map[int]bool)
			for li := range skipLines {
				if li >= 0 && li < len(rawPageLines[pageIdx]) {
					for _, it := range rawPageLines[pageIdx][li].items {
						skipIDs[it.order] = true
					}
				}
			}
			for _, it := range ep.texts {
				if !skipIDs[it.order] {
					bodyTexts = append(bodyTexts, it)
				}
			}
		}
		colGroups, colCount, colGutter := ooxSplitTextColumns(bodyTexts, pw)
		if colCount >= 2 {
			curSec := doc.Sections[len(doc.Sections)-1]
			if curSec != nil && curSec.Columns == nil {
				curSec.Columns = &ooxgo.WordColumns{Count: colCount, Space: max(colGutter, 18.0), EqualWidth: true}
			}
		}
		var orderedLines []ooxVisualLine
		for _, grp := range colGroups {
			orderedLines = append(orderedLines, ooxClusterTextLines(grp)...)
		}
		var shapes []ooxExtractedPath
		for _, p := range ep.paths {
			bw, bh := p.bounds.Width(), p.bounds.Height()
			if bw >= pw*0.92 && bh >= ph*0.92 && p.stroke == nil {
				continue
			}
			if p.isLine {
				if p.stroke == nil || math.Hypot(p.p1.X-p.p0.X, p.p1.Y-p.p0.Y) < 8.0 {
					continue
				}
				shapes = append(shapes, p)
				continue
			}
			if bw < 3.0 && bh < 3.0 {
				continue
			}
			if p.fill == nil && p.stroke == nil {
				continue
			}
			shapes = append(shapes, p)
		}
		blocks := make([]ooxDocxBlockItem, 0, len(orderedLines)+len(ep.tables)+len(ep.images)+len(shapes))
		for i := range orderedLines {
			blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockLine, y: orderedLines[i].bounds.Min.Y, line: &orderedLines[i]})
		}
		for i := range ep.tables {
			blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockTable, y: ep.tables[i].framePt.Min.Y, table: &ep.tables[i]})
		}
		for i := range ep.images {
			ib := ep.images[i].bounds
			if len(ep.images[i].data) == 0 || ib.Width() < 4 || ib.Height() < 4 {
				continue
			}
			blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockImage, y: ib.Min.Y, image: &ep.images[i]})
		}
		for i := range shapes {
			blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockShape, y: shapes[i].bounds.Min.Y, shape: &shapes[i]})
		}
		if colCount < 2 {
			sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].y < blocks[j].y })
		}
		leftEdge := mLeft
		rightEdge := pw - mRight
		for _, ln := range orderedLines {
			leftEdge = min(leftEdge, ln.bounds.Min.X)
			rightEdge = max(rightEdge, ln.bounds.Max.X)
		}
		var activePara *ooxgo.WordParagraph
		var prevLine *ooxVisualLine
		var lastBlockBottom float64
		flushPara := func() {
			if activePara != nil {
				doc.AddParagraph(*activePara)
				if prevLine != nil {
					lastBlockBottom = prevLine.bounds.Max.Y
				}
				activePara = nil
				prevLine = nil
			}
		}
		needPageBreak := pageIdx > 0 && !newSection
		for _, blk := range blocks {
			switch blk.kind {
			case ooxDocxBlockTable:
				flushPara()
				if needPageBreak {
					doc.AddParagraph(ooxgo.WordParagraph{
						PageBreakBefore:     true,
						SpaceBefore:         0,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1,
						LineRule:            "exact",
						Runs:                []ooxgo.WordRun{{FontSize: 1}},
					})
					needPageBreak = false
				}
				wt := ooxBuildWordTable(*blk.table, contentW)
				doc.AddTable(wt)
				lastBlockBottom = blk.table.framePt.Max.Y
			case ooxDocxBlockImage:
				flushPara()
				w := blk.image.bounds.Width()
				h := blk.image.bounds.Height()
				if w > contentW && w > 0 {
					scale := contentW / w
					w *= scale
					h *= scale
				}
				wImg := ooxgo.WordImage{
					Data:     blk.image.data,
					Format:   blk.image.format,
					Width:    w,
					Height:   h,
					Inline:   !blk.image.isStamp,
					Rotation: blk.image.rotation,
					FlipH:    blk.image.flipH,
					FlipV:    blk.image.flipV,
					Crop:     blk.image.crop,
				}
				if blk.image.isStamp {
					wImg.X = blk.image.bounds.Min.X
					wImg.Y = blk.image.bounds.Min.Y
					wImg.Wrap = "none"
					wImg.Anchor = &ooxgo.WordAnchor{
						RelFromH:     "page",
						RelFromV:     "page",
						PosX:         blk.image.bounds.Min.X,
						PosY:         blk.image.bounds.Min.Y,
						HasPosX:      true,
						HasPosY:      true,
						AllowOverlap: true,
					}
				}
				p := ooxgo.WordParagraph{
					PageBreakBefore: needPageBreak,
					Runs:            []ooxgo.WordRun{{Image: &wImg, LinkURI: blk.image.linkURI}},
				}
				doc.AddParagraph(p)
				lastBlockBottom = blk.image.bounds.Max.Y
				needPageBreak = false
			case ooxDocxBlockShape:
				sp := blk.shape
				isHorizRule := (sp.isLine && math.Abs(sp.p0.Y-sp.p1.Y) <= 1.5 && math.Abs(sp.p1.X-sp.p0.X) >= contentW*0.35) ||
					(!sp.isLine && sp.preset == "rect" && sp.bounds.Height() <= 3.5 && sp.bounds.Width() >= contentW*0.35)
				if isHorizRule {
					flushPara()
					var stroke *ooxgo.SceneStroke
					if sp.stroke != nil {
						cp := *sp.stroke
						stroke = &cp
					} else if sp.fill != nil && sp.fill.Kind == ooxgo.ScenePaintSolid {
						stroke = &ooxgo.SceneStroke{Paint: *sp.fill, Width: max(sp.bounds.Height(), 0.75)}
					}
					if stroke != nil {
						doc.AddParagraph(ooxgo.WordParagraph{
							PageBreakBefore:     needPageBreak,
							SpaceBefore:         2,
							SpaceAfter:          4,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							Borders:             [4]*ooxgo.SceneStroke{nil, nil, stroke, nil},
							ExplicitBorders:     [4]bool{false, false, true, false},
							Runs:                []ooxgo.WordRun{{FontSize: 2}},
						})
						lastBlockBottom = sp.bounds.Max.Y
						needPageBreak = false
						continue
					}
				}
				flushPara()
				w := max(sp.bounds.Width(), 1.0)
				h := max(sp.bounds.Height(), 1.0)
				preset := sp.preset
				if sp.isLine {
					preset = "line"
				}
				if preset == "" {
					preset = "rect"
				}
				ws := ooxgo.WordShape{
					PresetGeom: preset,
					Width:      w,
					Height:     h,
					Inline:     false,
					X:          sp.bounds.Min.X,
					Y:          sp.bounds.Min.Y,
					Rotation:   sp.rotation,
					Fill:       sp.fill,
					Stroke:     sp.stroke,
					BehindDoc:  true,
					Wrap:       "none",
					Anchor: &ooxgo.WordAnchor{
						RelFromH:     "page",
						RelFromV:     "page",
						PosX:         sp.bounds.Min.X,
						PosY:         sp.bounds.Min.Y,
						HasPosX:      true,
						HasPosY:      true,
						BehindDoc:    true,
						AllowOverlap: true,
					},
				}
				if sp.isLine {
					if sp.p1.X < sp.p0.X {
						ws.FlipH = true
					}
					if sp.p1.Y < sp.p0.Y {
						ws.FlipV = true
					}
				}
				doc.AddParagraph(ooxgo.WordParagraph{
					PageBreakBefore:     needPageBreak,
					SpaceBefore:         0,
					SpaceAfter:          0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					LineSpacing:         1,
					LineRule:            "exact",
					Runs:                []ooxgo.WordRun{{Shape: &ws}},
				})
				needPageBreak = false
			case ooxDocxBlockLine:
				ln := blk.line
				if ln.text == "" {
					continue
				}
				if lvl := detectHeading(ln); lvl > 0 {
					flushPara()
					sb := 10.0
					if lastBlockBottom > 0 && ln.bounds.Min.Y > lastBlockBottom {
						sb = min(max(ln.bounds.Min.Y-lastBlockBottom, 4.0), 28.0)
					}
					p := ooxgo.WordParagraph{
						StyleID:             "Heading" + strconv.Itoa(lvl),
						OutlineLevel:        lvl,
						Align:               detectAlign(ln, leftEdge, rightEdge),
						ExplicitAlign:       true,
						SpaceBefore:         sb,
						SpaceAfter:          4,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						KeepNext:            true,
						KeepLines:           true,
						PageBreakBefore:     needPageBreak,
						Runs:                lineToRuns(ln, ""),
					}
					doc.AddParagraph(p)
					lastBlockBottom = ln.bounds.Max.Y
					needPageBreak = false
					continue
				}
				listLbl, _, isList := ooxDetectListPrefix(ln.text)
				align := detectAlign(ln, leftEdge, rightEdge)
				runs := lineToRuns(ln, listLbl)
				canMerge := !isList && activePara != nil && prevLine != nil && align == "left" && activePara.Align == "left" && activePara.ListLabel == ""
				if canMerge {
					vGap := ln.bounds.Min.Y - prevLine.bounds.Max.Y
					lineH := max(prevLine.bounds.Height(), prevLine.fontSize)
					prevFilled := rightEdge-prevLine.bounds.Max.X <= max(bodySize*3.2, 36.0)
					newIndent := ln.bounds.Min.X-leftEdge > max(bodySize*1.4, 14.0)
					if vGap < -2.0 || vGap > lineH*1.2 || newIndent || (!prevFilled && endsSentence(prevLine.text)) || math.Abs(ln.fontSize-prevLine.fontSize) > 2.5 {
						canMerge = false
					}
				}
				if canMerge {
					if len(activePara.Runs) > 0 && len(runs) > 0 {
						prevTxt := activePara.Runs[len(activePara.Runs)-1].Text
						nextTxt := runs[0].Text
						if prevTxt != "" && nextTxt != "" {
							lastR, _ := utf8.DecodeLastRuneInString(prevTxt)
							firstR, _ := utf8.DecodeRuneInString(nextTxt)
							if lastR < 128 && firstR < 128 && !unicode.IsSpace(lastR) && !unicode.IsSpace(firstR) {
								runs[0].Text = " " + runs[0].Text
							}
						}
					}
					if prevLine != nil && prevLine.fontSize > 0 {
						pitch := ln.bounds.Center().Y - prevLine.bounds.Center().Y
						if ratio := pitch / max(prevLine.fontSize*1.2, 1.0); ratio >= 1.0 && ratio <= 2.5 {
							activePara.LineSpacing = ratio
						}
					}
					activePara.Runs = append(activePara.Runs, runs...)
					prevLine = ln
				} else {
					flushPara()
					sb := 0.0
					if lastBlockBottom > 0 && ln.bounds.Min.Y > lastBlockBottom {
						if gap := ln.bounds.Min.Y - lastBlockBottom; gap > 3.0 && gap < 36.0 {
							sb = gap * 0.6
						}
					}
					p := ooxgo.WordParagraph{
						Align:               align,
						ExplicitAlign:       true,
						SpaceBefore:         sb,
						SpaceAfter:          4,
						ExplicitSpaceBefore: sb > 0,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1.15,
						PageBreakBefore:     needPageBreak,
						Runs:                runs,
					}
					if isList {
						p.ListLabel = listLbl
						p.IndentLeft = max(bodySize*1.8, 18.0)
						p.FirstLine = -max(bodySize*1.2, 12.0)
					} else if align == "left" {
						if ind := ln.bounds.Min.X - leftEdge; ind > max(bodySize*1.2, 12.0) && ind < contentW*0.3 {
							p.FirstLine = ind
						}
					}
					activePara = &p
					prevLine = ln
					needPageBreak = false
				}
			}
		}
		flushPara()
	}
}

// setContext 更新OOXML输入包装器的当前取消Context
// 入参: ctx 新取消Context
func (r *ooxImportInput) setContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

// ReadAt 使用当前活动Context从底层Input随机读取指定偏移字节
// 入参: p 目标缓冲区, off 字节偏移
// 返回: int 实际读取字节数, error 读取或取消错误
func (r *ooxImportInput) ReadAt(p []byte, off int64) (int, error) {
	r.mu.RLock()
	ctx := r.ctx
	r.mu.RUnlock()
	return convertReader{ctx: ctx, input: r.input}.ReadAt(p, off)
}

// currentMatrix 返回当前SVG矢量转换栈顶的页面毫米变换矩阵
// 返回: gfxgo.Matrix 当前累计矩阵
func (t *ooxSVGTarget) currentMatrix() gfxgo.Matrix {
	if len(t.matStack) == 0 {
		return t.baseMatMM
	}
	return t.matStack[len(t.matStack)-1]
}

// currentOpacity 返回当前SVG矢量转换栈顶的累计不透明度
// 返回: float64 累计不透明度
func (t *ooxSVGTarget) currentOpacity() float64 {
	if len(t.opStack) == 0 {
		return 1.0
	}
	return t.opStack[len(t.opStack)-1]
}

// convertPaint 将gfxgo.Paint转换为OFD FillColor，遇复杂网格/扫描渐变等回退为高分辨率光栅图
// 入参: paint gfxgo着色器, matMM 局部到页面毫米矩阵, box 宿主毫米外接框, opacity 累计不透明度
// 返回: *FillColor OFD填充颜色, error 降级信号或错误
func (t *ooxSVGTarget) convertPaint(paint gfxgo.Paint, matMM gfxgo.Matrix, box Box, opacity float64) (*FillColor, error) {
	switch paint.Kind {
	case gfxgo.PaintSolid:
		return ooxColorToFill(paint.Color, opacity), nil
	case gfxgo.PaintLinear:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil, nil
		}
		if paint.Gradient.Spread == gfxgo.SpreadNone || paint.Gradient.Sample != nil {
			t.fallback = true
			return nil, errOOXSVGFallback
		}
		gMat := ooxCombineMatrix(matMM, paint.Gradient.Matrix)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: st.Color}
		}
		if len(stops) == 1 {
			return ooxColorToFill(stops[0].Color, opacity), nil
		}
		p0 := gMat.TransformPoint(paint.Gradient.Start)
		p1 := gMat.TransformPoint(paint.Gradient.End)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		ex, ey := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(ex-sx, ey-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(stops[len(stops)-1].Color, opacity), nil
		}
		mapType := "Direct"
		mapUnit := 0.0
		if paint.Gradient.Spread == gfxgo.SpreadRepeat {
			mapType = "Repeat"
			mapUnit = dist
		} else if paint.Gradient.Spread == gfxgo.SpreadReflect {
			mapType = "Reflect"
			mapUnit = dist
		}
		segs := ooxBuildShdSegments(stops, opacity)
		if len(segs) < 2 {
			return ooxColorToFill(stops[len(stops)-1].Color, opacity), nil
		}
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(ex) + " " + ofdCompactNumber(ey),
				Segment:    segs,
			},
		}, nil
	case gfxgo.PaintRadial:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil, nil
		}
		if paint.Gradient.Spread == gfxgo.SpreadNone || paint.Gradient.Sample != nil || paint.Gradient.R0 > 1e-4 {
			t.fallback = true
			return nil, errOOXSVGFallback
		}
		gMat := ooxCombineMatrix(matMM, paint.Gradient.Matrix)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: st.Color}
		}
		fc := ooxBuildRadialShd(paint.Gradient.Start, paint.Gradient.End, 0, paint.Gradient.R1, 0, stops, gMat, box, opacity)
		if fc != nil && fc.RadialShd != nil {
			if paint.Gradient.Spread == gfxgo.SpreadRepeat {
				fc.RadialShd.MapType = "Repeat"
				fc.RadialShd.MapUnit = max(fc.RadialShd.EndRadius, 1e-4)
			} else if paint.Gradient.Spread == gfxgo.SpreadReflect {
				fc.RadialShd.MapType = "Reflect"
				fc.RadialShd.MapUnit = max(fc.RadialShd.EndRadius, 1e-4)
			}
		}
		return fc, nil
	default:
		t.fallback = true
		return nil, errOOXSVGFallback
	}
}

// Fill 将SVG矢量填充命令直接转换为原生OFD PathObject
// 入参: path 路径, rule 填充规则, matrix 局部变换矩阵, paint 着色器
// 返回: error 转换或降级错误
func (t *ooxSVGTarget) Fill(path gfxgo.Path, rule gfxgo.FillRule, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() {
		return nil
	}
	effOp := t.currentOpacity()
	if effOp <= 1e-6 {
		return nil
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	mmPath := path.Transform(matMM)
	if mmPath.Empty() {
		return nil
	}
	box := ooxRectToBox(mmPath.Bounds())
	if !xpsBoxFinite(box) {
		return nil
	}
	abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y)
	if !ok {
		return nil
	}
	fc, err := t.convertPaint(paint, matMM, box, effOp)
	if err != nil || fc == nil {
		return err
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	fillTrue, strokeFalse := true, false
	po := &PathObject{
		Boundary:        formatCompactBox(box),
		Fill:            &fillTrue,
		Stroke:          &strokeFalse,
		FillColor:       fc,
		AbbreviatedData: abbr,
		Clips:           clipNode,
	}
	if rule == gfxgo.FillEvenOdd {
		po.Rule = "Even-Odd"
	}
	t.objects = append(t.objects, GraphicObject{Type: "PathObject", PathObject: po})
	return nil
}

// Stroke 将SVG矢量描边命令直接转换为原生OFD PathObject（复杂端点或对齐自动展开为填充轮廓）
// 入参: path 路径, style 描边样式, matrix 局部变换矩阵, paint 着色器
// 返回: error 转换或降级错误
func (t *ooxSVGTarget) Stroke(path gfxgo.Path, style gfxgo.StrokeStyle, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() || style.Width <= 0 {
		return nil
	}
	if style.Align != gfxgo.AlignCenter || style.StartCap != nil || style.EndCap != nil || style.DashCap != nil || style.Hairline || (!style.PenMatrix.IsZero() && !style.PenMatrix.IsIdentity()) {
		outlined, err := gfxgo.StrokePath(path, style)
		if err != nil {
			t.fallback = true
			return errOOXSVGFallback
		}
		return t.Fill(outlined, gfxgo.FillNonZero, matrix, paint)
	}
	effOp := t.currentOpacity()
	if effOp <= 1e-6 {
		return nil
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	mmPath := path.Transform(matMM)
	if mmPath.Empty() {
		return nil
	}
	params := matMM.AffineParams()
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3]))
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	lineWidthMM := style.Width * strokeScale
	miter := 4.0
	if style.MiterLimit != nil && *style.MiterLimit > 0 {
		miter = *style.MiterLimit
	}
	bounds := mmPath.Bounds()
	pad := lineWidthMM * min(max(miter, 1.0), 10.0)
	bounds.Min.X -= pad
	bounds.Min.Y -= pad
	bounds.Max.X += pad
	bounds.Max.Y += pad
	box := ooxRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return nil
	}
	abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y)
	if !ok {
		return nil
	}
	fc, err := t.convertPaint(paint, matMM, box, effOp)
	if err != nil || fc == nil {
		return err
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	fillFalse, strokeTrue := false, true
	po := &PathObject{
		Boundary:        formatCompactBox(box),
		Fill:            &fillFalse,
		Stroke:          &strokeTrue,
		StrokeColor:     (*StrokeColor)(fc),
		LineWidth:       lineWidthMM,
		LineWidthSet:    true,
		Cap:             ooxMapLineCap(style.Cap),
		Join:            ooxMapLineJoin(style.Join),
		MiterLimit:      miter,
		MiterLimitSet:   true,
		AbbreviatedData: abbr,
		Clips:           clipNode,
	}
	if len(style.Dashes) > 0 {
		var dashBuf []byte
		for i, d := range style.Dashes {
			if i > 0 {
				dashBuf = append(dashBuf, ' ')
			}
			dashBuf = appendCompactNumber(dashBuf, d*strokeScale)
		}
		if len(style.Dashes) == 1 {
			dashBuf = append(dashBuf, ' ')
			dashBuf = appendCompactNumber(dashBuf, style.Dashes[0]*strokeScale)
		}
		po.DashPattern = string(dashBuf)
		po.DashPatternSet = true
		if style.DashOffset != 0 {
			off := style.DashOffset * strokeScale
			po.DashOffset = &off
		}
	}
	t.objects = append(t.objects, GraphicObject{Type: "PathObject", PathObject: po})
	return nil
}

// DrawImage 将SVG内嵌位图表面无损编码注册并转换为原生OFD ImageObject
// 入参: surface 图像表面, dst 目标矩形, matrix 局部变换矩阵, filter 重采样模式, opacity 不透明度
// 返回: error 注册或降级错误
func (t *ooxSVGTarget) DrawImage(surface *gfxgo.Surface, dst gfxgo.Rect, matrix gfxgo.Matrix, _ gfxgo.FilterMode, opacity float32) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if surface == nil || dst.Empty() || opacity <= 0 {
		return nil
	}
	effOp := t.currentOpacity() * ooxClampOpacity(float64(opacity))
	if effOp <= 1e-6 {
		return nil
	}
	img := surface.ToImage()
	if img == nil {
		return nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(t.ctx, &pngBuf, img, pdfImageOpaque(img), 1); err != nil {
		return err
	}
	resID, err := t.session.registerEncodedPNG(t.ctx, pngBuf.Bytes(), img)
	if err != nil || resID == "" {
		return err
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	visMM := dst.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return nil
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	unitToDst := gfxgo.Translate(dst.Min.X, dst.Min.Y).Mul(gfxgo.Scale(dst.Width(), dst.Height()))
	p := matMM.Mul(unitToDst).AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := ooxClampByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	t.objects = append(t.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	return nil
}

// DrawMask 遇到SVG软蒙版绘制时回退为300DPI高分辨率光栅图以保持视觉准确
// 入参: _ 蒙版表面、目标矩形、变换矩阵、采样模式与画刷
// 返回: error 降级哨兵错误
func (t *ooxSVGTarget) DrawMask(_ *gfxgo.Surface, _ gfxgo.Rect, _ gfxgo.Matrix, _ gfxgo.FilterMode, _ gfxgo.Paint) error {
	t.fallback = true
	return errOOXSVGFallback
}

// DrawScene 递归重放SVG嵌套子场景并累乘变换矩阵与不透明度
// 入参: sub 子场景, matrix 局部变换矩阵, opacity 不透明度
// 返回: error 播放或降级错误
func (t *ooxSVGTarget) DrawScene(sub *gfxgo.Scene, matrix gfxgo.Matrix, opacity float32) error {
	if sub == nil || opacity <= 0 {
		return nil
	}
	t.matStack = append(t.matStack, ooxCombineMatrix(t.currentMatrix(), matrix))
	t.opStack = append(t.opStack, t.currentOpacity()*ooxClampOpacity(float64(opacity)))
	err := sub.Play(t.ctx, t)
	t.matStack = t.matStack[:len(t.matStack)-1]
	t.opStack = t.opStack[:len(t.opStack)-1]
	return err
}

// PushLayer 处理SVG图层裁剪与透明度，遇滤镜、软蒙版或非SrcOver混合模式时回退为300DPI无损PNG
// 入参: spec 图层规格, matrix 局部变换矩阵
// 返回: error 降级错误或nil
func (t *ooxSVGTarget) PushLayer(spec gfxgo.LayerSpec, matrix gfxgo.Matrix) error {
	if spec.Filter != nil || spec.BackdropFilter != nil || spec.Mask != nil || spec.Knockout || spec.Blend != gfxgo.BlendNormal {
		t.fallback = true
		return errOOXSVGFallback
	}
	nextMat := ooxCombineMatrix(t.currentMatrix(), matrix)
	nextOp := t.currentOpacity()
	if spec.Opacity != nil {
		op := float64(*spec.Opacity)
		if math.IsNaN(op) {
			op = 1.0
		} else {
			op = math.Max(0, math.Min(1, op))
		}
		nextOp *= op
	}
	t.matStack = append(t.matStack, nextMat)
	t.opStack = append(t.opStack, nextOp)
	t.clipDepth = append(t.clipDepth, len(t.clipStack))
	if !spec.Clip.Empty() {
		t.clipStack = append(t.clipStack, ooxClipEntry{
			path:    spec.Clip.Transform(nextMat),
			evenOdd: spec.ClipRule == gfxgo.FillEvenOdd,
		})
	}
	return nil
}

// PopLayer 弹出SVG图层矩阵、透明度与裁剪状态栈
// 返回: error 恒为nil
func (t *ooxSVGTarget) PopLayer() error {
	if len(t.matStack) > 1 {
		t.matStack = t.matStack[:len(t.matStack)-1]
	}
	if len(t.opStack) > 1 {
		t.opStack = t.opStack[:len(t.opStack)-1]
	}
	if len(t.clipDepth) > 0 {
		prevDepth := t.clipDepth[len(t.clipDepth)-1]
		t.clipDepth = t.clipDepth[:len(t.clipDepth)-1]
		if prevDepth <= len(t.clipStack) {
			t.clipStack = t.clipStack[:prevDepth]
		}
	}
	return nil
}

// PushTag 忽略SVG导出器语义标签
// 入参: _ 语义标签
// 返回: error 恒为nil
func (t *ooxSVGTarget) PushTag(_ gfxgo.Tag) error {
	return nil
}

// PopTag 忽略SVG导出器语义标签闭合
// 返回: error 恒为nil
func (t *ooxSVGTarget) PopTag() error {
	return nil
}

// Format 返回解密后的真实Office格式标识（docx、xlsx或pptx）
// 返回: string 格式标识
func (s *ooxImportSession) Format() string {
	if s == nil {
		return ""
	}
	return s.format
}

// DocumentCount 返回Office文档包内的逻辑文档数（恒为1）
// 返回: int 文档数量
func (s *ooxImportSession) DocumentCount() int {
	if s == nil || s.ooxReader == nil {
		return 0
	}
	return 1
}

// PageCount 返回当前会话文档总页数
// 返回: int 总页数
func (s *ooxImportSession) PageCount() int {
	return len(s.ready)
}

// Ready 返回指定零基页码是否已完成向OFD图元的转换
// 入参: index 零基页索引
// 返回: bool 是否已就绪
func (s *ooxImportSession) Ready(index int) bool {
	return index >= 0 && index < len(s.ready) && s.ready[index]
}

// needsReset 判断导入会话是否因不可恢复错误而需要Reset重建
// 返回: bool 是否需要重置
func (s *ooxImportSession) needsReset() bool {
	return s != nil && s.err != nil
}

// SetEncryption 设置Finish输出OFD文档的加密选项，传nil清除加密策略
// 入参: options 加密选项
// 返回: error 配置错误
func (s *ooxImportSession) SetEncryption(options *EncryptionOptions) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if !s.transferred {
		if err := s.editor.SetEncryption(options); err != nil {
			return err
		}
	}
	if s.encryptionOptions != nil {
		clear(s.encryptionOptions.Password)
	}
	s.encryptionOptions = cloneEncryptionOptions(options)
	return nil
}

// fallbackRasterDPI 返回有效的SVG光栅回退分辨率，优先采用ImportOptions.FallbackRasterDPI
// 返回: float64 分辨率DPI
func (s *ooxImportSession) fallbackRasterDPI() float64 {
	if s != nil && finite(s.options.FallbackRasterDPI) && s.options.FallbackRasterDPI > 0 {
		return s.options.FallbackRasterDPI
	}
	return ooxSVGFallbackDPI
}

// editorPageIndex 返回源局部页序在当前编辑器页面切片中的实时下标，已删除页返回-1
// 入参: localPage 零基局部页码
// 返回: int 编辑器页下标
func (s *ooxImportSession) editorPageIndex(localPage int) int {
	if s == nil || s.editor == nil || localPage < 0 {
		return -1
	}
	if localPage < len(s.pageIDs) {
		targetID := s.pageIDs[localPage]
		if targetID != "" {
			if localPage < len(s.editor.pages) && s.editor.pages[localPage].ID == targetID {
				return localPage
			}
			for i := range s.editor.pages {
				if s.editor.pages[i].ID == targetID {
					return i
				}
			}
			return -1
		}
	}
	if localPage < len(s.editor.pages) {
		return localPage
	}
	return -1
}

// importOutlines 将ooxgo文档大纲目录树同步写入OFD多级书签
// 入参: ctx 取消Context
// 返回: error 读取或写入错误
func (s *ooxImportSession) importOutlines(ctx context.Context) error {
	items, err := s.ooxReader.Outlines(ctx)
	if err != nil {
		if ooxContextError(ctx, err) {
			return err
		}
		return nil
	}
	if len(items) == 0 {
		return nil
	}
	var walk func(parent []int, list []ooxgo.OutlineItem) error
	walk = func(parent []int, list []ooxgo.OutlineItem) error {
		for _, item := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			title := strings.TrimSpace(item.Title)
			if title == "" {
				continue
			}
			targetPage := -1
			if item.Page >= 0 {
				if mapped, ok := s.globalToLocal[item.Page]; ok {
					targetPage = mapped
				}
			}
			if s.selectedOnly && targetPage < 0 && len(item.Children) == 0 {
				continue
			}
			nodePath, err := s.editor.AddOutline(parent, title, targetPage)
			if err != nil {
				if s.options.Strict {
					return err
				}
				continue
			}
			if targetPage >= 0 && targetPage < len(s.pageIDs) && item.Top > 0 {
				topMM := item.Top * ooxMMPerPt
				dest := &Dest{Type: "XYZ", PageID: s.pageIDs[targetPage], Top: &topMM}
				_ = s.editor.SetOutlineActions(nodePath, []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}})
			}
			if len(item.Children) > 0 {
				if err := walk(nodePath, item.Children); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(nil, items)
}

// ConvertPage 按需将单个Office页面场景无损转换为原生可编辑OFD图元与链接注解
// 入参: ctx 取消Context, index 零基页索引
// 返回: error 转换或取消错误
func (s *ooxImportSession) ConvertPage(ctx context.Context, index int) (err error) {
	if s.ooxReader == nil || s.ooxRenderer == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if index < 0 || index >= len(s.ready) {
		return fmt.Errorf("invalid page index: %d", index)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.ready[index] {
		return nil
	}
	targetIdx := s.editorPageIndex(index)
	if s.transferred && targetIdx < 0 {
		s.ready[index] = true
		return nil
	}
	savedPage := cloneEditorData(s.editor.pages[targetIdx])
	savedReport := s.report
	savedReport.Warnings = slices.Clone(s.report.Warnings)
	defer func() {
		if err == nil {
			return
		}
		if ooxContextError(ctx, err) {
			if curIdx := s.editorPageIndex(index); curIdx >= 0 {
				s.editor.pages[curIdx] = savedPage
			}
			s.editor.previewPages = nil
			s.report = savedReport
			s.ready[index] = false
			return
		}
		s.err = err
	}()
	ctx = s.runtime.context(ctx)
	s.inputReader.setContext(ctx)
	if err := s.convertScenePage(ctx, index, targetIdx); err != nil {
		return fmt.Errorf("import Office page %d: %w", index+1, err)
	}
	s.report.Pages++
	if err := editorProgress(s.options.OnProgress).withContext(ctx).report("convert", s.report.Pages, len(s.ready)); err != nil {
		return err
	}
	s.ready[index] = true
	return nil
}

// convertPages 批量转换多个零基页面索引
// 入参: ctx 取消Context, pages 目标零基页索引列表
// 返回: error 转换或取消错误
func (s *ooxImportSession) convertPages(ctx context.Context, pages []int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, index := range pages {
		if err := s.ConvertPage(ctx, index); err != nil {
			return err
		}
	}
	return nil
}

// convertScenePage 消费ooxgo.Renderer.PageScene并输出OFD路径、文字、图像、链接注解与OFDGo.Table语义标引
// 入参: ctx 取消Context, localPage 局部页码, targetIdx 编辑器目标页下标
// 返回: error 转换或提交错误
func (s *ooxImportSession) convertScenePage(ctx context.Context, localPage, targetIdx int) error {
	srcIdx := s.sourcePages[localPage]
	scene, err := s.ooxRenderer.PageScene(ctx, srcIdx)
	if err != nil {
		return err
	}
	if scene == nil {
		return nil
	}
	if scene.Width > 0 && scene.Height > 0 {
		wMM := scene.Width * ooxMMPerPt
		hMM := scene.Height * ooxMMPerPt
		s.editor.pages[targetIdx].Area.PhysicalBox = fmt.Sprintf("0 0 %s %s", ofdNumber(wMM), ofdNumber(hMM))
	}
	objects := make([]GraphicObject, 0, len(scene.Elements)+4)
	var objTableIdx []int
	var pendingLinks []ooxPendingLink
	if scene.Background.A > 0 && !(scene.Background.R > 0.999 && scene.Background.G > 0.999 && scene.Background.B > 0.999 && scene.Background.A > 0.999) {
		if fc := ooxColorToFill(scene.Background, 1.0); fc != nil && scene.Width > 0 && scene.Height > 0 {
			wMM := scene.Width * ooxMMPerPt
			hMM := scene.Height * ooxMMPerPt
			fillTrue := true
			strokeFalse := false
			objects = append(objects, GraphicObject{
				Type: "PathObject",
				PathObject: &PathObject{
					Boundary:        formatCompactBox(Box{W: wMM, H: hMM}),
					Fill:            &fillTrue,
					Stroke:          &strokeFalse,
					FillColor:       fc,
					AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdCompactNumber(wMM), ofdCompactNumber(wMM), ofdCompactNumber(hMM), ofdCompactNumber(hMM)),
				},
			})
			objTableIdx = append(objTableIdx, -1)
			s.report.PathObjects++
		}
	}
	elObjs, elTableIdx, elLinks, err := s.emitSceneElements(ctx, scene.Elements, ooxGroupFrame{matrix: gfxgo.Identity(), opacity: 1.0}, nil, scene.Tables)
	if err != nil {
		return err
	}
	objects = append(objects, elObjs...)
	objTableIdx = append(objTableIdx, elTableIdx...)
	pendingLinks = append(pendingLinks, elLinks...)
	for _, lk := range scene.Links {
		if lk.Bounds.Empty() {
			continue
		}
		box := ooxRectToBox(gfxgo.Rect{
			Min: gfxgo.Pt(lk.Bounds.Min.X*ooxMMPerPt, lk.Bounds.Min.Y*ooxMMPerPt),
			Max: gfxgo.Pt(lk.Bounds.Max.X*ooxMMPerPt, lk.Bounds.Max.Y*ooxMMPerPt),
		})
		uri := strings.TrimSpace(lk.URI)
		if lk.TargetPage >= 0 && (uri == "" || strings.HasPrefix(uri, "#")) {
			if mapped, ok := s.globalToLocal[lk.TargetPage]; ok {
				pendingLinks = append(pendingLinks, ooxPendingLink{box: box, targetPage: mapped})
			}
		} else if uri != "" {
			pendingLinks = append(pendingLinks, ooxPendingLink{box: box, uri: uri, targetPage: -1})
		}
	}
	prevCount := 0
	if len(s.editor.pages[targetIdx].Content.Layer) > 0 {
		prevCount = len(s.editor.pages[targetIdx].Content.Layer[0].Objects)
	}
	if len(objects) > 0 {
		val := &editorValidation{Editor: s.editor}
		if err := val.appendValidatedObjects(ctx, targetIdx, objects, false, nil); err != nil {
			return err
		}
	}
	if len(pendingLinks) > 0 {
		if err := s.commitPageLinks(ctx, targetIdx, pendingLinks); err != nil {
			return err
		}
	}
	if len(scene.Tables) > 0 && len(objects) > 0 {
		if err := s.commitPageTables(ctx, targetIdx, scene.Tables, prevCount, objTableIdx); err != nil {
			return err
		}
	}
	return nil
}

// emitSceneElements 递归遍历SceneElement显示列表并输出OFD图元、表格归属索引与链接热区
// 入参: ctx 取消Context, elems 场景元素列表, initState 初始状态, initClips 初始裁剪栈, tables 本页语义表格列表
// 返回: []GraphicObject 图元列表, []int 各图元所属表格索引(-1无归属), []ooxPendingLink 链接热区, error 转换错误
func (s *ooxImportSession) emitSceneElements(ctx context.Context, elems []ooxgo.SceneElement, initState ooxGroupFrame, initClips []ooxClipEntry, tables []ooxgo.SceneTable) ([]GraphicObject, []int, []ooxPendingLink, error) {
	objects := make([]GraphicObject, 0, len(elems))
	objTables := make([]int, 0, len(elems))
	var pendingLinks []ooxPendingLink
	groupStack := []ooxGroupFrame{initState}
	clipStack := append([]ooxClipEntry(nil), initClips...)
	var clipDepth []int
	toMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)
	tableByID := make(map[string]int, len(tables))
	tableMM := make([]gfxgo.Rect, len(tables))
	for i, st := range tables {
		if st.ID != "" {
			tableByID[st.ID] = i
		}
		tableMM[i] = gfxgo.Rect{
			Min: gfxgo.Pt(st.Bounds.Min.X*ooxMMPerPt, st.Bounds.Min.Y*ooxMMPerPt),
			Max: gfxgo.Pt(st.Bounds.Max.X*ooxMMPerPt, st.Bounds.Max.Y*ooxMMPerPt),
		}
	}
	matchTable := func(tid string, obj GraphicObject) int {
		if len(tables) == 0 {
			return -1
		}
		if tid != "" {
			if idx, ok := tableByID[tid]; ok {
				return idx
			}
		}
		var bStr string
		switch obj.Type {
		case "PathObject":
			if obj.PathObject != nil {
				bStr = obj.PathObject.Boundary
			}
		case "TextObject":
			if obj.TextObject != nil {
				bStr = obj.TextObject.Boundary
			}
		case "ImageObject":
			if obj.ImageObject != nil {
				bStr = obj.ImageObject.Boundary
			}
		}
		if bStr == "" {
			return -1
		}
		b, err := ParseBox(bStr)
		if err != nil {
			return -1
		}
		ob := gfxgo.RectXYWH(b.X, b.Y, b.W, b.H)
		tol := 2.0
		if obj.Type == "PathObject" && obj.PathObject != nil && obj.PathObject.LineWidth > 0 {
			tol = max(tol, obj.PathObject.LineWidth*5.0)
		}
		for i, tb := range tableMM {
			if ob.Width() > tb.Width()+tol*2.5 || ob.Height() > tb.Height()+tol*2.5 {
				continue
			}
			if ooxRectContainsRect(tb, ob, tol) {
				return i
			}
		}
		return -1
	}
	for _, el := range elems {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		cur := groupStack[len(groupStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			next := cur
			if el.Group != nil {
				next.matrix = ooxCombineMatrix(cur.matrix, el.Group.Matrix)
				next.opacity = cur.opacity * ooxClampOpacity(el.Group.Opacity)
				if el.Group.Effects != nil {
					next.effects = el.Group.Effects
				}
			}
			groupStack = append(groupStack, next)
		case ooxgo.SceneElementGroupPop:
			if len(groupStack) > 1 {
				groupStack = groupStack[:len(groupStack)-1]
			}
		case ooxgo.SceneElementClipPush:
			pushed := 0
			if el.Clip != nil && !el.Clip.Path.Empty() {
				clipMat := toMM.Mul(ooxCombineMatrix(cur.matrix, el.Clip.Matrix))
				clipStack = append(clipStack, ooxClipEntry{
					path:    el.Clip.Path.Transform(clipMat),
					evenOdd: el.Clip.Rule == gfxgo.FillEvenOdd,
				})
				pushed = 1
			}
			clipDepth = append(clipDepth, pushed)
		case ooxgo.SceneElementClipPop:
			if len(clipDepth) > 0 {
				pushed := clipDepth[len(clipDepth)-1]
				clipDepth = clipDepth[:len(clipDepth)-1]
				if pushed > 0 && len(clipStack) >= len(initClips)+pushed {
					clipStack = clipStack[:len(clipStack)-pushed]
				}
			}
		case ooxgo.SceneElementPath:
			pObjs, pErr := s.emitScenePath(ctx, el.Path, cur, clipStack)
			if pErr != nil {
				return nil, nil, nil, pErr
			}
			for _, o := range pObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable("", o))
			}
		case ooxgo.SceneElementText:
			textObjs, textLinks, tErr := s.emitSceneText(ctx, el.Text, cur, clipStack)
			if tErr != nil {
				return nil, nil, nil, tErr
			}
			tid := ""
			if el.Text != nil {
				tid = el.Text.TableID
			}
			for _, o := range textObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable(tid, o))
			}
			pendingLinks = append(pendingLinks, textLinks...)
		case ooxgo.SceneElementImage:
			imgObjs, imgLinks, iErr := s.emitSceneImage(ctx, el.Image, cur, clipStack)
			if iErr != nil {
				return nil, nil, nil, iErr
			}
			for _, o := range imgObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable("", o))
			}
			pendingLinks = append(pendingLinks, imgLinks...)
		}
	}
	return objects, objTables, pendingLinks, nil
}

// scenePaintToFillColor 将ScenePaint转换为OFD FillColor，支持平铺图像Pattern纹理填充
// 入参: ctx 取消Context, paint 场景画刷, matMM 局部pt到页面mm矩阵, box 宿主毫米外接框, opacity 累计不透明度
// 返回: *FillColor OFD填充颜色, error 注册错误
func (s *ooxImportSession) scenePaintToFillColor(ctx context.Context, paint ooxgo.ScenePaint, matMM gfxgo.Matrix, box Box, opacity float64) (*FillColor, error) {
	if paint.Kind != ooxgo.ScenePaintImage {
		return ooxPaintToFillColor(paint, matMM, box, opacity), nil
	}
	if len(paint.ImageData) == 0 {
		return nil, nil
	}
	resID, wPx, hPx, err := s.registerImageWithSize(ctx, paint.ImageData, paint.ImageFormat, paint.Bounds, paint.ImageEffects)
	if err != nil {
		if ooxContextError(ctx, err) || s.options.Strict {
			return nil, err
		}
		return nil, nil
	}
	if resID == "" {
		return nil, nil
	}
	tileW := max(float64(wPx)*0.75*ooxMMPerPt, 1.0)
	tileH := max(float64(hPx)*0.75*ooxMMPerPt, 1.0)
	if paint.TileScaleX > 0 {
		tileW *= paint.TileScaleX
	}
	if paint.TileScaleY > 0 {
		tileH *= paint.TileScaleY
	}
	if tileW < 0.5 {
		tileW = 0.5
	}
	if tileH < 0.5 {
		tileH = 0.5
	}
	reflectMethod := "Normal"
	switch strings.ToLower(strings.TrimSpace(paint.TileFlip)) {
	case "x":
		reflectMethod = "Column"
	case "y":
		reflectMethod = "Row"
	case "xy":
		reflectMethod = "RowAndColumn"
	}
	cellImg := ImageObject{
		Boundary:   formatCompactBox(Box{W: tileW, H: tileH}),
		CTM:        ooxFormatMatrix(tileW, 0, 0, tileH, 0, 0),
		ResourceID: resID,
	}
	if alpha := ooxClampByte(opacity); alpha < 255 {
		a := alpha
		cellImg.Alpha = &a
	}
	pat := &Pattern{
		Width:         tileW,
		Height:        tileH,
		XStep:         tileW,
		YStep:         tileH,
		ReflectMethod: reflectMethod,
		RelativeTo:    "Object",
		CellContent:   PatternContent{Objects: []GraphicObject{{Type: "ImageObject", ImageObject: &cellImg}}},
	}
	if paint.TileOffsetX != 0 || paint.TileOffsetY != 0 {
		pat.CTM = ooxFormatMatrix(1, 0, 0, 1, paint.TileOffsetX*ooxMMPerPt, paint.TileOffsetY*ooxMMPerPt)
	}
	return &FillColor{Pattern: pat}, nil
}

// emitScenePath 将ooxgo.ScenePath转换为OFD路径与图像对象，完整支持图案/图像填充、复合线型、线端箭头与阴影发光效果
// 入参: ctx 取消Context, p 场景路径, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, error 注册或取消错误
func (s *ooxImportSession) emitScenePath(ctx context.Context, p *ooxgo.ScenePath, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, error) {
	if p == nil || p.Path.Empty() {
		return nil, nil
	}
	hasFill := p.Fill.Kind != ooxgo.ScenePaintNone
	hasStroke := p.Stroke != nil && p.Stroke.Paint.Kind != ooxgo.ScenePaintNone && p.Stroke.Width > 0
	if !hasFill && !hasStroke {
		return nil, nil
	}
	effOp := state.opacity * ooxClampOpacity(p.Opacity)
	if effOp <= 1e-6 {
		return nil, nil
	}
	matPt := ooxCombineMatrix(state.matrix, p.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	mmPath := p.Path.Transform(matMM)
	if mmPath.Empty() {
		return nil, nil
	}
	params := matMM.AffineParams()
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3]))
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	var out []GraphicObject
	eff := p.Effects
	if eff == nil {
		eff = state.effects
	}
	if eff != nil {
		if eff.OuterShadow != nil {
			sh := eff.OuterShadow
			rad := sh.Dir * math.Pi / 180.0
			dxMM := math.Cos(rad) * sh.Dist * strokeScale
			dyMM := math.Sin(rad) * sh.Dist * strokeScale
			shPath := mmPath.Transform(gfxgo.Translate(dxMM, dyMM))
			shBounds := shPath.Bounds()
			shColor := sh.Color
			if shColor.A <= 0 {
				shColor = gfxgo.Color{R: 0, G: 0, B: 0, A: 0.35}
			}
			shFill := ooxColorToFill(shColor, effOp*0.65)
			if shFill != nil {
				pad := 0.0
				if hasStroke {
					pad = p.Stroke.Width * strokeScale
					shBounds.Min.X -= pad
					shBounds.Min.Y -= pad
					shBounds.Max.X += pad
					shBounds.Max.Y += pad
				}
				shBox := ooxRectToBox(shBounds)
				if xpsBoxFinite(shBox) {
					if abbr, ok := ooxPathToOFDAbbreviated(shPath, shBox.X, shBox.Y); ok {
						if clipNode, emptyClip := ooxBuildClips(clips, nil, shBox); !emptyClip {
							doF, doS := hasFill, hasStroke && !hasFill
							po := &PathObject{
								Boundary:        formatCompactBox(shBox),
								Fill:            &doF,
								Stroke:          &doS,
								AbbreviatedData: abbr,
								Clips:           clipNode,
							}
							if doF {
								po.FillColor = shFill
								if p.FillRule == gfxgo.FillEvenOdd {
									po.Rule = "Even-Odd"
								}
							}
							if doS {
								po.StrokeColor = (*StrokeColor)(shFill)
								po.LineWidth = p.Stroke.Width * strokeScale
								po.LineWidthSet = true
							}
							out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
							s.report.PathObjects++
						}
					}
				}
			}
		}
		if eff.Glow != nil && eff.Glow.Radius > 0 {
			gl := eff.Glow
			glClr := gl.Color
			if glClr.A <= 0 {
				glClr.A = 0.35
			}
			glStroke := ooxColorToFill(glClr, effOp*0.35)
			if glStroke != nil {
				glW := max(gl.Radius*2.0*strokeScale, 0.5)
				gb := mmPath.Bounds()
				gb.Min.X -= glW
				gb.Min.Y -= glW
				gb.Max.X += glW
				gb.Max.Y += glW
				gBox := ooxRectToBox(gb)
				if xpsBoxFinite(gBox) {
					if abbr, ok := ooxPathToOFDAbbreviated(mmPath, gBox.X, gBox.Y); ok {
						if clipNode, emptyClip := ooxBuildClips(clips, nil, gBox); !emptyClip {
							doF, doS := false, true
							out = append(out, GraphicObject{
								Type: "PathObject",
								PathObject: &PathObject{
									Boundary:        formatCompactBox(gBox),
									Fill:            &doF,
									Stroke:          &doS,
									StrokeColor:     (*StrokeColor)(glStroke),
									LineWidth:       glW,
									LineWidthSet:    true,
									Cap:             "Round",
									Join:            "Round",
									AbbreviatedData: abbr,
									Clips:           clipNode,
								},
							})
							s.report.PathObjects++
						}
					}
				}
			}
		}
	}
	mmBounds := mmPath.Bounds()
	worldBoundsPt := gfxgo.Rect{
		Min: gfxgo.Pt(mmBounds.Min.X*ooxPtPerMM, mmBounds.Min.Y*ooxPtPerMM),
		Max: gfxgo.Pt(mmBounds.Max.X*ooxPtPerMM, mmBounds.Max.Y*ooxPtPerMM),
	}
	fillPaint, fillMatMM, noRotFill := ooxResolveNoRotatePaint(p.Fill, matPt, worldBoundsPt)
	if hasFill && fillPaint.Kind == ooxgo.ScenePaintImage && !fillPaint.Tile && len(fillPaint.ImageData) > 0 {
		imgBounds := fillPaint.Bounds
		if imgBounds.Empty() {
			imgBounds = p.Path.Bounds()
		}
		if !imgBounds.Empty() {
			pathClip := ooxClipEntry{path: mmPath, evenOdd: p.FillRule == gfxgo.FillEvenOdd}
			subClips := make([]ooxClipEntry, len(clips)+1)
			copy(subClips, clips)
			subClips[len(clips)] = pathClip
			imgMat := p.Matrix
			imgState := state
			if noRotFill {
				imgMat = gfxgo.Identity()
				imgState = ooxGroupFrame{matrix: gfxgo.Identity(), opacity: state.opacity, effects: state.effects}
			}
			fillImg := &ooxgo.SceneImage{
				Data:         fillPaint.ImageData,
				Format:       fillPaint.ImageFormat,
				Bounds:       imgBounds,
				Crop:         fillPaint.Crop,
				Matrix:       imgMat,
				Opacity:      p.Opacity,
				ImageEffects: fillPaint.ImageEffects,
			}
			imgObjs, _, iErr := s.emitSceneImage(ctx, fillImg, imgState, subClips)
			if iErr != nil {
				return nil, iErr
			}
			out = append(out, imgObjs...)
			hasFill = false
		}
	}
	bounds := mmBounds
	lineWidthMM := 0.0
	if hasStroke {
		lineWidthMM = p.Stroke.Width * strokeScale
		miter := max(p.Stroke.MiterLimit, 1.0)
		pad := lineWidthMM * min(miter, 10.0)
		bounds.Min.X -= pad
		bounds.Min.Y -= pad
		bounds.Max.X += pad
		bounds.Max.Y += pad
	}
	box := ooxRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return out, nil
	}
	var fillColor *FillColor
	if hasFill {
		var fErr error
		fillColor, fErr = s.scenePaintToFillColor(ctx, fillPaint, fillMatMM, box, effOp)
		if fErr != nil {
			return nil, fErr
		}
	}
	var strokeColor *StrokeColor
	if hasStroke {
		fc, sErr := s.scenePaintToFillColor(ctx, p.Stroke.Paint, matMM, box, effOp)
		if sErr != nil {
			return nil, sErr
		}
		if fc != nil {
			strokeColor = (*StrokeColor)(fc)
		}
	}
	bands := [][2]float64(nil)
	if strokeColor != nil {
		bands = ooxCompoundBands(p.Stroke.Compound)
	}
	applyStrokeProps := func(po *PathObject, widthMM float64) {
		po.LineWidth = widthMM
		po.LineWidthSet = true
		po.Cap = ooxMapLineCap(p.Stroke.Cap)
		po.Join = ooxMapLineJoin(p.Stroke.Join)
		if p.Stroke.MiterLimit > 0 {
			po.MiterLimit = p.Stroke.MiterLimit
			po.MiterLimitSet = true
		}
		if len(p.Stroke.Dash) > 0 {
			var dashBuf []byte
			for i, d := range p.Stroke.Dash {
				if i > 0 {
					dashBuf = append(dashBuf, ' ')
				}
				dashBuf = appendCompactNumber(dashBuf, d*strokeScale)
			}
			if len(p.Stroke.Dash) == 1 {
				dashBuf = append(dashBuf, ' ')
				dashBuf = appendCompactNumber(dashBuf, p.Stroke.Dash[0]*strokeScale)
			}
			po.DashPattern = string(dashBuf)
			po.DashPatternSet = true
			if p.Stroke.DashOffset != 0 {
				off := p.Stroke.DashOffset * strokeScale
				po.DashOffset = &off
			}
		}
	}
	if len(bands) > 0 {
		if hasFill {
			fillBox := ooxRectToBox(mmBounds)
			bandFill, bfErr := s.scenePaintToFillColor(ctx, fillPaint, fillMatMM, fillBox, effOp)
			if bfErr != nil {
				return nil, bfErr
			}
			if bandFill != nil {
				if abbr, ok := ooxPathToOFDAbbreviated(mmPath, fillBox.X, fillBox.Y); ok {
					if clipNode, emptyClip := ooxBuildClips(clips, nil, fillBox); !emptyClip {
						doF, doS := true, false
						po := &PathObject{
							Boundary:        formatCompactBox(fillBox),
							Fill:            &doF,
							Stroke:          &doS,
							FillColor:       bandFill,
							AbbreviatedData: abbr,
							Clips:           clipNode,
						}
						if p.FillRule == gfxgo.FillEvenOdd {
							po.Rule = "Even-Odd"
						}
						out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
						s.report.PathObjects++
					}
				}
			}
		}
		for _, band := range bands {
			subPath := ooxOffsetPath(mmPath, band[0]*lineWidthMM)
			subW := max(band[1]*lineWidthMM, 0.05)
			sb := subPath.Bounds()
			pad := subW * 2.0
			sb.Min.X -= pad
			sb.Min.Y -= pad
			sb.Max.X += pad
			sb.Max.Y += pad
			sBox := ooxRectToBox(sb)
			if !xpsBoxFinite(sBox) {
				continue
			}
			abbr, ok := ooxPathToOFDAbbreviated(subPath, sBox.X, sBox.Y)
			if !ok {
				continue
			}
			clipNode, emptyClip := ooxBuildClips(clips, nil, sBox)
			if emptyClip {
				continue
			}
			sc, sErr := s.scenePaintToFillColor(ctx, p.Stroke.Paint, matMM, sBox, effOp)
			if sErr != nil || sc == nil {
				continue
			}
			doF, doS := false, true
			po := &PathObject{
				Boundary:        formatCompactBox(sBox),
				Fill:            &doF,
				Stroke:          &doS,
				StrokeColor:     (*StrokeColor)(sc),
				AbbreviatedData: abbr,
				Clips:           clipNode,
			}
			applyStrokeProps(po, subW)
			out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
			s.report.PathObjects++
		}
	} else if fillColor != nil || strokeColor != nil {
		if abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y); ok {
			if clipNode, emptyClip := ooxBuildClips(clips, nil, box); !emptyClip {
				doFill := fillColor != nil
				doStroke := strokeColor != nil
				po := &PathObject{
					Boundary:        formatCompactBox(box),
					Fill:            &doFill,
					Stroke:          &doStroke,
					FillColor:       fillColor,
					StrokeColor:     strokeColor,
					AbbreviatedData: abbr,
					Clips:           clipNode,
				}
				if doFill && p.FillRule == gfxgo.FillEvenOdd {
					po.Rule = "Even-Odd"
				}
				if doStroke {
					applyStrokeProps(po, lineWidthMM)
				}
				out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
				s.report.PathObjects++
			}
		}
	}
	if strokeColor != nil && (p.Stroke.HeadEnd != nil || p.Stroke.TailEnd != nil) {
		if hTip, hDir, tTip, tDir, ok := ooxPathEndpoints(mmPath); ok {
			emitEnd := func(tip, dir gfxgo.Point, end *ooxgo.SceneLineEnd) {
				ap, openStroke := ooxBuildArrowHeadPath(tip, dir, end, lineWidthMM)
				if ap.Empty() {
					return
				}
				ab := ap.Bounds()
				if openStroke {
					ab.Min.X -= lineWidthMM
					ab.Min.Y -= lineWidthMM
					ab.Max.X += lineWidthMM
					ab.Max.Y += lineWidthMM
				}
				aBox := ooxRectToBox(ab)
				if !xpsBoxFinite(aBox) {
					return
				}
				abbr, valid := ooxPathToOFDAbbreviated(ap, aBox.X, aBox.Y)
				if !valid {
					return
				}
				clipNode, emptyClip := ooxBuildClips(clips, nil, aBox)
				if emptyClip {
					return
				}
				ac, _ := s.scenePaintToFillColor(ctx, p.Stroke.Paint, matMM, aBox, effOp)
				if ac == nil {
					return
				}
				doF, doS := !openStroke, openStroke
				po := &PathObject{
					Boundary:        formatCompactBox(aBox),
					Fill:            &doF,
					Stroke:          &doS,
					AbbreviatedData: abbr,
					Clips:           clipNode,
				}
				if doF {
					po.FillColor = ac
				} else {
					po.StrokeColor = (*StrokeColor)(ac)
					po.LineWidth = lineWidthMM
					po.LineWidthSet = true
					po.Cap = "Round"
					po.Join = "Round"
				}
				out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
				s.report.PathObjects++
			}
			emitEnd(hTip, hDir, p.Stroke.HeadEnd)
			emitEnd(tTip, tDir, p.Stroke.TailEnd)
		}
	}
	return out, nil
}

// emitSceneText 将ooxgo.SceneText转换为原生可编辑OFD TextObject，支持组合音标偏移、彩色Emoji、竖排标点旋转与装饰线对齐
// 入参: ctx 取消Context, t 场景文本, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区列表, error 字体或图像注册错误
func (s *ooxImportSession) emitSceneText(ctx context.Context, t *ooxgo.SceneText, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, []ooxPendingLink, error) {
	if t == nil || (t.Text == "" && len(t.Glyphs) == 0) {
		return nil, nil, nil
	}
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	sizeMM := sizePt * ooxMMPerPt
	ascPt := sizePt * 0.85
	baseY := t.Baseline
	if baseY == 0 {
		baseY = t.Y + ascPt
	}
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	vMode := strings.ToLower(strings.TrimSpace(t.VerticalMode))
	if t.Vertical && vMode == "" {
		vMode = "eavert"
	}
	isStackVert := t.Vertical && (vMode == "eavert" || vMode == "wordartvert")
	isRotVert := t.Vertical && (vMode == "vert" || vMode == "vert270")
	hasExplicitGlyphs := len(t.Glyphs) > 0
	srcGlyphs := t.Glyphs
	vertStep := sizePt * 1.12
	if !hasExplicitGlyphs && t.Text != "" {
		runes := []rune(t.Text)
		if isStackVert && t.Height > 0 && len(runes) > 0 {
			vertStep = max(t.Height/float64(len(runes)), vertStep)
		}
		stepPt := sizePt * 0.55 * scaleX
		if !isStackVert && t.Width > 0 && len(runes) > 0 {
			stepPt = max(t.Width/float64(len(runes)), sizePt*0.5*scaleX)
		}
		srcGlyphs = make([]ooxgo.SceneGlyph, len(runes))
		for i, r := range runes {
			srcGlyphs[i] = ooxgo.SceneGlyph{
				Rune:    r,
				X:       float64(i) * stepPt / scaleX,
				Advance: stepPt / scaleX,
			}
		}
	}
	planned := make([]ooxPlannedGlyph, 0, len(srcGlyphs))
	vertSlots := make([]ooxVertSlot, 0, len(srcGlyphs))
	measuredEnd := 0.0
	curY := baseY
	colTop := baseY - ascPt
	colBot := colTop
	for origIdx, g := range srcGlyphs {
		gx := g.X*scaleX + float64(origIdx)*t.CharSpacing
		adv := g.Advance * scaleX
		if endX := gx + adv; endX > measuredEnd {
			measuredEnd = endX
		}
		hasColor := len(g.ColorLayers) > 0
		hasBitmap := !hasColor && len(g.BitmapData) > 0
		skew := 0.0
		if t.Italic || g.Italic {
			skew = 0.22 * sizePt
		}
		var pos gfxgo.Point
		var charDir int
		var colorMat gfxgo.Matrix
		var bmpRect gfxgo.Rect
		vertBaseY := curY
		if isStackVert {
			slotTop := curY - ascPt
			vpStyle := ooxVerticalPunctStyle(g.Rune)
			var slotBot, slotCenter float64
			switch {
			case vpStyle == ooxVertPunctRotate90 || g.RotatedVertical:
				ocx, ocy := 0.5, 0.38
				if !g.Outline.Empty() {
					oc := g.Outline.Bounds().Center()
					ocx, ocy = oc.X, oc.Y
				}
				dstX := t.X + sizePt*scaleX*0.5 + g.XOffset
				dstY := curY - sizePt*0.38 - g.YOffset
				pos = gfxgo.Pt(dstX-ocy*sizePt, dstY-ocx*sizePt*scaleX)
				charDir = 90
				colorMat = gfxgo.Translate(dstX, dstY).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, 0, 0)).Mul(gfxgo.Translate(-ocx, -ocy))
				bmpRect = gfxgo.RectXYWH(t.X+g.XOffset, slotTop-g.YOffset, sizePt*scaleX, sizePt)
				slotBot = curY + sizePt*0.15
				slotCenter = dstY
				curY += vertStep + t.CharSpacing
			case vpStyle == ooxVertPunctTopRight:
				shiftX, shiftY := 0.52, 0.52
				if !g.Outline.Empty() {
					oc := g.Outline.Bounds().Center()
					shiftX = 0.76 - oc.X
					shiftY = 0.72 - oc.Y
				}
				pos = gfxgo.Pt(t.X+shiftX*sizePt*scaleX+g.XOffset, curY-shiftY*sizePt-g.YOffset)
				colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+g.XOffset, curY-g.YOffset).Mul(gfxgo.Translate(shiftX, shiftY))
				bmpRect = gfxgo.RectXYWH(t.X+g.XOffset, slotTop-g.YOffset, sizePt*scaleX, sizePt)
				slotBot = curY + sizePt*0.15
				slotCenter = curY - sizePt*0.38
				curY += vertStep + t.CharSpacing
			case vMode == "eavert" && !hasColor && !hasBitmap && !ooxIsCJKRune(g.Rune):
				pos = gfxgo.Pt(t.X+sizePt*0.2+g.XOffset, curY-sizePt*0.75-g.YOffset)
				charDir = 90
				colorMat = gfxgo.Translate(t.X+sizePt*0.2+g.XOffset, curY-sizePt*0.75-g.YOffset).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, 0, 0))
				latinStep := max(adv, sizePt*0.6)
				slotBot = slotTop + latinStep
				slotCenter = 0.5 * (slotTop + slotBot)
				curY += latinStep + t.CharSpacing
			default:
				pos = gfxgo.Pt(t.X+g.XOffset, curY-g.YOffset)
				colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+g.XOffset, curY-g.YOffset)
				bmpRect = gfxgo.RectXYWH(t.X+g.XOffset, slotTop-g.YOffset, sizePt*scaleX, sizePt)
				slotBot = curY + sizePt*0.15
				slotCenter = curY - sizePt*0.38
				curY += vertStep + t.CharSpacing
			}
			if slotBot > colBot {
				colBot = slotBot
			}
			vertSlots = append(vertSlots, ooxVertSlot{r: g.Rune, topY: slotTop, botY: slotBot, centerY: slotCenter})
		} else {
			pos = gfxgo.Pt(t.X+gx+g.XOffset, baseY-g.YOffset)
			colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+gx+g.XOffset, baseY-g.YOffset)
			bmpRect = gfxgo.RectXYWH(t.X+gx+g.XOffset, baseY-ascPt-g.YOffset, sizePt*scaleX, sizePt)
		}
		if hasBitmap && g.BitmapMetrics.HasMetrics && g.BitmapMetrics.PPEM > 0 {
			pxScale := sizePt / float64(g.BitmapMetrics.PPEM)
			bw := g.BitmapMetrics.Width * pxScale * scaleX
			bh := g.BitmapMetrics.Height * pxScale
			originX := t.X + gx + g.XOffset
			originBaseY := baseY - g.YOffset
			if isStackVert {
				originX = t.X + g.XOffset
				originBaseY = vertBaseY - g.YOffset
			}
			if g.BitmapMetrics.IsOriginOnly {
				bmpRect = gfxgo.RectXYWH(originX+g.BitmapMetrics.OriginX*pxScale*scaleX, originBaseY-g.BitmapMetrics.OriginY*pxScale-bh, bw, bh)
			} else {
				bmpRect = gfxgo.RectXYWH(originX+g.BitmapMetrics.BearingX*pxScale*scaleX, originBaseY-g.BitmapMetrics.BearingY*pxScale, bw, bh)
			}
		}
		planned = append(planned, ooxPlannedGlyph{
			glyph:     g,
			posPt:     pos,
			advPt:     adv,
			charDir:   charDir,
			colorMat:  colorMat,
			bmpRect:   bmpRect,
			hasColor:  hasColor,
			hasBitmap: hasBitmap,
		})
	}
	lineW := t.Width
	if lineW <= 0 {
		lineW = measuredEnd
	}
	textLocalMat := t.Matrix
	if isRotVert {
		rw := lineW
		if rw <= 0 {
			rw = sizePt * float64(max(len(srcGlyphs), 1))
		}
		rh := t.Height
		if rh <= 0 {
			rh = sizePt * 1.2
		}
		var rotMat gfxgo.Matrix
		if vMode == "vert" {
			rotMat = gfxgo.Translate(t.X+rh, t.Y).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
		} else {
			rotMat = gfxgo.Translate(t.X, t.Y+rw).Mul(gfxgo.Rotate(-math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
		}
		textLocalMat = ooxCombineMatrix(textLocalMat, rotMat)
	}
	matPt := ooxCombineMatrix(state.matrix, textLocalMat)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	var objs []GraphicObject
	var links []ooxPendingLink
	if t.Background != nil && t.Background.A > 0 && t.Width > 0 && t.Height > 0 {
		var pb gfxgo.PathBuilder
		pb.AddRect(gfxgo.RectXYWH(t.X, t.Y, t.Width, t.Height))
		bgPath := &ooxgo.ScenePath{
			Path:     pb.Build(),
			Fill:     ooxgo.SolidScenePaint(*t.Background),
			FillRule: gfxgo.FillNonZero,
			Matrix:   textLocalMat,
			Opacity:  1.0,
		}
		if bgObjs, bErr := s.emitScenePath(ctx, bgPath, state, clips); bErr == nil {
			objs = append(objs, bgObjs...)
		}
	}
	params := matPt.AffineParams()
	linMat := Matrix{a: params[0], b: params[1], c: params[2], d: params[3]}
	useCTM := math.Abs(linMat.a-1) > 1e-5 || math.Abs(linMat.b) > 1e-5 || math.Abs(linMat.c) > 1e-5 || math.Abs(linMat.d-1) > 1e-5
	invLin := IdentityMatrix()
	if useCTM {
		var invOK bool
		invLin, invOK = linMat.Invert()
		if !invOK {
			useCTM = false
			invLin = IdentityMatrix()
		}
	}
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3])) * ooxMMPerPt
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	eff := t.Effects
	if eff == nil {
		eff = state.effects
	}
	emitColorGlyph := func(pg ooxPlannedGlyph) error {
		glyphMM := matMM.Mul(pg.colorMat)
		for _, cl := range pg.glyph.ColorLayers {
			if cl.Outline.Empty() {
				continue
			}
			layerPath := cl.Outline.Transform(pg.colorMat)
			if layerPath.Empty() {
				continue
			}
			var layerFill ooxgo.ScenePaint
			layerOp := 1.0
			if cl.Paint != nil && cl.Paint.Kind != ooxgo.ScenePaintNone {
				layerFill = ooxTransformGlyphPaint(cl.Paint, cl.StopUseFg, t.Color, pg.colorMat)
				if layerFill.Bounds.Empty() {
					layerFill.Bounds = layerPath.Bounds()
				}
			} else if cl.UseForeground {
				if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
					layerFill = *t.Fill
				} else {
					layerFill = ooxgo.SolidScenePaint(t.Color)
				}
				if cl.Alpha > 0 && cl.Alpha < 1-1e-4 {
					layerOp = cl.Alpha
				}
			} else {
				layerFill = ooxgo.SolidScenePaint(cl.Color)
			}
			layerClips := clips
			if (cl.HasClipBox && !cl.ClipBox.Empty()) || !cl.ClipOutline.Empty() {
				layerClips = make([]ooxClipEntry, len(clips), len(clips)+2)
				copy(layerClips, clips)
				if cl.HasClipBox && !cl.ClipBox.Empty() {
					var cbPB gfxgo.PathBuilder
					cbPB.AddRect(cl.ClipBox)
					if cp := cbPB.Build().Transform(glyphMM); !cp.Empty() {
						layerClips = append(layerClips, ooxClipEntry{path: cp})
					}
				}
				if !cl.ClipOutline.Empty() {
					if cp := cl.ClipOutline.Transform(glyphMM); !cp.Empty() {
						layerClips = append(layerClips, ooxClipEntry{path: cp})
					}
				}
			}
			sp := &ooxgo.ScenePath{
				Path:     layerPath,
				Fill:     layerFill,
				FillRule: gfxgo.FillNonZero,
				Matrix:   textLocalMat,
				Opacity:  layerOp,
			}
			cObjs, cErr := s.emitScenePath(ctx, sp, state, layerClips)
			if cErr != nil {
				return cErr
			}
			objs = append(objs, cObjs...)
		}
		return nil
	}
	emitBitmapGlyph := func(pg ooxPlannedGlyph) error {
		if len(pg.glyph.BitmapData) == 0 || pg.bmpRect.Empty() {
			return nil
		}
		imgObjs, _, iErr := s.emitSceneImage(ctx, &ooxgo.SceneImage{
			Data:    pg.glyph.BitmapData,
			Format:  pg.glyph.BitmapFormat,
			Bounds:  pg.bmpRect,
			Matrix:  textLocalMat,
			Opacity: 1.0,
		}, state, clips)
		if iErr != nil {
			return iErr
		}
		objs = append(objs, imgObjs...)
		return nil
	}
	emitRun := func(items []ooxPlannedGlyph) error {
		if len(items) == 0 {
			return nil
		}
		first := items[0].glyph
		family := t.FontFamily
		if first.FontFamily != "" {
			family = first.FontFamily
		}
		bold := t.Bold || first.Bold
		italic := t.Italic || first.Italic
		font, err := s.registerFont(first.FontData, first.FontIndex, family, bold, italic)
		if err != nil {
			return err
		}
		runes := make([]rune, len(items))
		gids := make([]uint16, len(items))
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		ascMM := sizeMM * 0.9
		descMM := sizeMM * 0.28
		charDir := items[0].charDir
		for i, pg := range items {
			r := pg.glyph.Rune
			if r == 0 {
				r = ' '
			}
			runes[i] = r
			gids[i] = pg.glyph.GID
			advMM := max(pg.advPt*ooxMMPerPt, sizeMM*0.35)
			gp := matMM.TransformPoint(pg.posPt)
			var corners [4]Point
			if charDir == 90 {
				spanY := max(advMM, sizeMM*1.1)
				corners = [4]Point{{-sizeMM * 0.35, -sizeMM * 0.2}, {sizeMM * 1.05, -sizeMM * 0.2}, {sizeMM * 1.05, spanY}, {-sizeMM * 0.35, spanY}}
			} else if isStackVert {
				corners = [4]Point{{-sizeMM * 0.2, -ascMM}, {sizeMM * 1.15, -ascMM}, {sizeMM * 1.15, vertStep * ooxMMPerPt}, {-sizeMM * 0.2, vertStep * ooxMMPerPt}}
			} else {
				corners = [4]Point{{0, -ascMM}, {advMM, -ascMM}, {advMM, descMM}, {0, descMM}}
			}
			for _, corner := range corners {
				cx, cy := linMat.Transform(corner.X, corner.Y)
				px, py := gp.X+cx, gp.Y+cy
				minX, maxX = min(minX, px), max(maxX, px)
				minY, maxY = min(minY, py), max(maxY, py)
			}
		}
		if len(runes) == 0 || !finite(minX) || !finite(minY) || !finite(maxX) || !finite(maxY) {
			return nil
		}
		margin := max(0.08, sizeMM*0.05)
		if t.Stroke != nil && t.Stroke.Width > 0 {
			margin += t.Stroke.Width * strokeScale
		}
		box := ooxRectToBox(gfxgo.Rect{Min: gfxgo.Pt(minX-margin, minY-margin), Max: gfxgo.Pt(maxX+margin, maxY+margin)})
		if !xpsBoxFinite(box) {
			return nil
		}
		clipNode, emptyClip := ooxBuildClips(clips, nil, box)
		if emptyClip {
			return nil
		}
		p0MM := matMM.TransformPoint(items[0].posPt)
		startX, startY := p0MM.X-box.X, p0MM.Y-box.Y
		if useCTM {
			startX, startY = invLin.Transform(startX, startY)
		}
		dxStr, dyStr := "", ""
		if len(items) > 1 {
			dxVals := make([]float64, len(items)-1)
			dyVals := make([]float64, len(items)-1)
			hasDX, hasDY := false, false
			prevX, prevY := startX, startY
			for i := 1; i < len(items); i++ {
				pm := matMM.TransformPoint(items[i].posPt)
				rx, ry := pm.X-box.X, pm.Y-box.Y
				if useCTM {
					rx, ry = invLin.Transform(rx, ry)
				}
				dx, dy := rx-prevX, ry-prevY
				if math.Abs(dx) >= 5e-7 {
					hasDX = true
				}
				if math.Abs(dy) >= 5e-7 {
					hasDY = true
				}
				dxVals[i-1] = dx
				dyVals[i-1] = dy
				prevX, prevY = rx, ry
			}
			if hasDX {
				dxStr, _ = formatCompactDeltas(dxVals, nil)
			}
			if hasDY {
				dyStr, _ = formatCompactDeltas(dyVals, nil)
			}
			if dxStr == "" && dyStr == "" {
				dxStr = formatRepeatedZeroDelta(len(items) - 1)
			}
		}
		var cgs []CGTransform
		if hasExplicitGlyphs && font.metrics != nil && len(gids) == len(runes) {
			numGlyphs := uint32(font.metrics.NumGlyphs())
			for i, r := range runes {
				gid := gids[i]
				if gid == 0 || uint32(gid) >= numGlyphs {
					continue
				}
				if font.metrics.GlyphIndex(r) != gid {
					cgs = append(cgs, CGTransform{
						CodePosition: i,
						CodeCount:    1,
						GlyphCount:   1,
						Glyphs:       strconv.FormatUint(uint64(gid), 10),
					})
				}
			}
		}
		var fillColor *FillColor
		if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
			fc, fErr := s.scenePaintToFillColor(ctx, *t.Fill, matMM, box, state.opacity)
			if fErr != nil {
				return fErr
			}
			fillColor = fc
		} else {
			fillColor = ooxColorToFill(t.Color, state.opacity)
		}
		var strokeColor *StrokeColor
		if t.Stroke != nil && t.Stroke.Paint.Kind != ooxgo.ScenePaintNone && t.Stroke.Width > 0 {
			sc, sErr := s.scenePaintToFillColor(ctx, t.Stroke.Paint, matMM, box, state.opacity)
			if sErr != nil {
				return sErr
			}
			if sc != nil {
				strokeColor = (*StrokeColor)(sc)
			}
		}
		if fillColor == nil && strokeColor == nil {
			return nil
		}
		readDir := 0
		if isStackVert {
			readDir = 90
		}
		buildTextObj := func(b Box, fc *FillColor, sc *StrokeColor, doF, doS bool, swMM float64, cn *Clips) *TextObject {
			to := &TextObject{
				Boundary:      formatCompactBox(b),
				Font:          font.id,
				Size:          sizeMM,
				ReadDirection: readDir,
				CharDirection: charDir,
				Fill:          &doF,
				Stroke:        &doS,
				FillColor:     fc,
				StrokeColor:   sc,
				TextCode: []TextCode{{
					X:      ofdCompactNumber(startX),
					Y:      ofdCompactNumber(startY),
					DeltaX: dxStr,
					DeltaY: dyStr,
					Value:  ooxEncodeTextValue(runes),
				}},
				CGTransform: cgs,
				Clips:       cn,
			}
			if t.CharScaleX > 0 && math.Abs(t.CharScaleX-1.0) > 1e-4 {
				to.HScale = t.CharScaleX
			}
			if useCTM {
				to.CTM = ooxFormatMatrix(linMat.a, linMat.b, linMat.c, linMat.d, 0, 0)
			}
			if bold {
				to.Weight = 700
				to.WeightSet = true
			}
			if italic {
				to.Italic = true
				to.ItalicSet = true
			}
			if doS && swMM > 0 {
				to.LineWidth = swMM
				to.LineWidthSet = true
				if t.Stroke != nil {
					to.Cap = ooxMapLineCap(t.Stroke.Cap)
					to.Join = ooxMapLineJoin(t.Stroke.Join)
					if t.Stroke.MiterLimit > 0 {
						to.MiterLimit = t.Stroke.MiterLimit
						to.MiterLimitSet = true
					}
				}
			}
			return to
		}
		if eff != nil && eff.OuterShadow != nil {
			sh := eff.OuterShadow
			rad := sh.Dir * math.Pi / 180.0
			shBox := Box{X: box.X + math.Cos(rad)*sh.Dist*strokeScale, Y: box.Y + math.Sin(rad)*sh.Dist*strokeScale, W: box.W, H: box.H}
			shClr := sh.Color
			if shClr.A <= 0 {
				shClr = gfxgo.Color{R: 0, G: 0, B: 0, A: 0.35}
			}
			if shFill := ooxColorToFill(shClr, state.opacity*0.65); shFill != nil && xpsBoxFinite(shBox) {
				if shClip, shEmpty := ooxBuildClips(clips, nil, shBox); !shEmpty {
					objs = append(objs, GraphicObject{Type: "TextObject", TextObject: buildTextObj(shBox, shFill, nil, true, false, 0, shClip)})
					s.report.TextObjects++
				}
			}
		}
		if eff != nil && eff.Glow != nil && eff.Glow.Radius > 0 {
			glClr := eff.Glow.Color
			if glClr.A <= 0 {
				glClr.A = 0.35
			}
			if glFill := ooxColorToFill(glClr, state.opacity*0.35); glFill != nil {
				objs = append(objs, GraphicObject{Type: "TextObject", TextObject: buildTextObj(box, nil, (*StrokeColor)(glFill), false, true, max(eff.Glow.Radius*2.0*strokeScale, 0.35), clipNode)})
				s.report.TextObjects++
			}
		}
		doFill := fillColor != nil
		doStroke := strokeColor != nil
		swMM := 0.0
		if doStroke && t.Stroke != nil {
			swMM = t.Stroke.Width * strokeScale
		}
		objs = append(objs, GraphicObject{Type: "TextObject", TextObject: buildTextObj(box, fillColor, strokeColor, doFill, doStroke, swMM, clipNode)})
		s.report.TextObjects++
		return nil
	}
	var runBuf []ooxPlannedGlyph
	flushRun := func() error {
		if len(runBuf) == 0 {
			return nil
		}
		err := emitRun(runBuf)
		runBuf = runBuf[:0]
		return err
	}
	for _, pg := range planned {
		if pg.hasColor {
			if err := flushRun(); err != nil {
				return nil, nil, err
			}
			if err := emitColorGlyph(pg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if pg.hasBitmap {
			if err := flushRun(); err != nil {
				return nil, nil, err
			}
			if err := emitBitmapGlyph(pg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if len(runBuf) > 0 {
			prev := runBuf[0]
			same := pg.charDir == prev.charDir && pg.glyph.FontIndex == prev.glyph.FontIndex && pg.glyph.FontFamily == prev.glyph.FontFamily && pg.glyph.Bold == prev.glyph.Bold && pg.glyph.Italic == prev.glyph.Italic && bytes.Equal(pg.glyph.FontData, prev.glyph.FontData)
			if !same {
				if err := flushRun(); err != nil {
					return nil, nil, err
				}
			}
		}
		runBuf = append(runBuf, pg)
	}
	if err := flushRun(); err != nil {
		return nil, nil, err
	}
	hasUnderline := t.Underline || (t.UnderlineStyle != "" && t.UnderlineStyle != "none")
	thick := max(sizePt*0.065, 0.5)
	uClr := t.Color
	if t.UnderlineColor != nil && t.UnderlineColor.A > 0 {
		uClr = *t.UnderlineColor
	}
	uStyle := strings.ToLower(strings.TrimSpace(t.UnderlineStyle))
	em := strings.ToLower(strings.TrimSpace(t.EmphasisMark))
	colW := sizePt * scaleX
	if isStackVert && colBot <= colTop {
		colBot = colTop + max(t.Height, sizePt)
	}
	colH := colBot - colTop
	if isStackVert {
		if (hasUnderline || t.Strikeout || t.DoubleStrike) && colH > 0 {
			if hasUnderline {
				ux := t.X + colW + max(sizePt*0.10, 0.8)
				var wordSegs [][2]float64
				if uStyle == "words" {
					for _, sl := range vertSlots {
						if !unicode.IsSpace(sl.r) && sl.r != 0 {
							wordSegs = append(wordSegs, [2]float64{sl.topY, sl.botY})
						}
					}
				}
				objs = append(objs, s.emitTextUnderline(ctx, true, uStyle, ux, colTop, colBot, sizePt, thick, uClr, wordSegs, textLocalMat, state, clips)...)
			}
			if t.DoubleStrike {
				sx := t.X + colW*0.5
				for _, dx := range [2]float64{-thick * 1.3, thick * 0.45} {
					var pb gfxgo.PathBuilder
					pb.AddRect(gfxgo.RectXYWH(sx+dx, colTop, thick*0.85, colH))
					if stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(t.Color), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, state, clips); sErr == nil {
						objs = append(objs, stObjs...)
					}
				}
			} else if t.Strikeout {
				sx := t.X + colW*0.5 - thick*0.5
				var pb gfxgo.PathBuilder
				pb.AddRect(gfxgo.RectXYWH(sx, colTop, thick, colH))
				if stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(t.Color), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, state, clips); sErr == nil {
					objs = append(objs, stObjs...)
				}
			}
		}
		if em != "" && em != "none" {
			ex := t.X + colW + max(sizePt*0.20, 1.6)
			centers := make([]gfxgo.Point, 0, len(vertSlots))
			for _, sl := range vertSlots {
				if !unicode.IsSpace(sl.r) && sl.r != 0 {
					centers = append(centers, gfxgo.Pt(ex, sl.centerY))
				}
			}
			objs = append(objs, s.emitTextEmphasisMarks(ctx, em, centers, sizePt, t.Color, textLocalMat, state, clips)...)
		}
	} else {
		if (hasUnderline || t.Strikeout || t.DoubleStrike) && lineW > 0 {
			if hasUnderline {
				uy := baseY + max(sizePt*0.12, 0.8)
				var wordSegs [][2]float64
				if uStyle == "words" {
					inWord := false
					wStart, wEnd := 0.0, 0.0
					for origIdx, g := range srcGlyphs {
						gx := t.X + g.X*scaleX + float64(origIdx)*t.CharSpacing
						adv := g.Advance * scaleX
						if g.Rune == ' ' || g.Rune == '\t' {
							if inWord && wEnd > wStart {
								wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
							}
							inWord = false
						} else {
							if !inWord {
								wStart = gx
								inWord = true
							}
							wEnd = gx + adv
						}
					}
					if inWord && wEnd > wStart {
						wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
					}
				}
				objs = append(objs, s.emitTextUnderline(ctx, false, uStyle, uy, t.X, t.X+lineW, sizePt, thick, uClr, wordSegs, textLocalMat, state, clips)...)
			}
			if t.DoubleStrike {
				for _, sy := range [2]float64{baseY - sizePt*0.36, baseY - sizePt*0.21} {
					var pb gfxgo.PathBuilder
					pb.AddRect(gfxgo.RectXYWH(t.X, sy, lineW, thick*0.85))
					if stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(t.Color), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, state, clips); sErr == nil {
						objs = append(objs, stObjs...)
					}
				}
			} else if t.Strikeout {
				var pb gfxgo.PathBuilder
				pb.AddRect(gfxgo.RectXYWH(t.X, baseY-sizePt*0.30, lineW, thick))
				if stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(t.Color), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, state, clips); sErr == nil {
					objs = append(objs, stObjs...)
				}
			}
		}
		if em != "" && em != "none" {
			ey := baseY + max(sizePt*0.24, 1.8)
			centers := make([]gfxgo.Point, 0, len(srcGlyphs))
			for origIdx, g := range srcGlyphs {
				if !unicode.IsSpace(g.Rune) && g.Rune != 0 {
					cx := t.X + g.X*scaleX + float64(origIdx)*t.CharSpacing + max(g.Advance*scaleX, sizePt*0.5)*0.5
					centers = append(centers, gfxgo.Pt(cx, ey))
				}
			}
			objs = append(objs, s.emitTextEmphasisMarks(ctx, em, centers, sizePt, t.Color, textLocalMat, state, clips)...)
		}
	}
	if uri := strings.TrimSpace(t.LinkURI); uri != "" && !strings.HasPrefix(uri, "#") {
		var linkRect gfxgo.Rect
		if isStackVert {
			if colW > 0 && colH > 0 {
				linkRect = gfxgo.RectXYWH(t.X, colTop, colW, colH)
			}
		} else {
			h := t.Height
			if h <= 0 {
				h = sizePt * 1.2
			}
			if lineW > 0 && h > 0 {
				linkRect = gfxgo.RectXYWH(t.X, t.Y, lineW, h)
			}
		}
		if !linkRect.Empty() {
			if box := ooxRectToBox(linkRect.Transform(matMM)); xpsBoxFinite(box) {
				links = append(links, ooxPendingLink{box: box, uri: uri, targetPage: -1})
			}
		}
	}
	return objs, links, nil
}

// emitTextUnderline 按横排或竖排方向生成指定线型的文本下划线图元
// 入参: ctx 取消Context, vertical 是否竖排, uStyle 线型名称, fixed 固定轴坐标pt, start 起点坐标pt, end 终点坐标pt, sizePt 字号pt, thick 线宽pt, uClr 下划线颜色, wordSegs 按词下划线区间列表, localMat 局部矩阵, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表
func (s *ooxImportSession) emitTextUnderline(ctx context.Context, vertical bool, uStyle string, fixed, start, end, sizePt, thick float64, uClr gfxgo.Color, wordSegs [][2]float64, localMat gfxgo.Matrix, state ooxGroupFrame, clips []ooxClipEntry) []GraphicObject {
	var objs []GraphicObject
	makePt := func(along, across float64) gfxgo.Point {
		if vertical {
			return gfxgo.Pt(across, along)
		}
		return gfxgo.Pt(along, across)
	}
	emitLine := func(across, w float64, dash []float64) {
		var pb gfxgo.PathBuilder
		pb.MoveTo(makePt(start, across))
		pb.LineTo(makePt(end, across))
		st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: w, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter, Dash: dash}
		if uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips); uErr == nil {
			objs = append(objs, uObjs...)
		}
	}
	switch uStyle {
	case "dbl", "double":
		emitLine(fixed, thick*0.85, nil)
		emitLine(fixed+thick*2.2, thick*0.85, nil)
	case "heavy", "thick":
		emitLine(fixed+thick, thick*2.0, nil)
	case "dotted", "dottedheavy":
		w := thick
		if uStyle == "dottedheavy" {
			w *= 1.6
		}
		emitLine(fixed+w*0.5, w, []float64{w, w * 1.5})
	case "dash", "dashed", "dashheavy", "dashlong", "dashlongheavy":
		w := thick
		dLen := w * 4.0
		if strings.Contains(uStyle, "heavy") {
			w *= 1.6
		}
		if strings.Contains(uStyle, "long") {
			dLen = w * 7.0
		}
		emitLine(fixed+w*0.5, w, []float64{dLen, w * 2.5})
	case "dotdash", "dotdashheavy":
		w := thick
		if strings.Contains(uStyle, "heavy") {
			w *= 1.6
		}
		emitLine(fixed+w*0.5, w, []float64{w * 4.0, w * 2.0, w, w * 2.0})
	case "dotdotdash", "dotdotdashheavy":
		w := thick
		if strings.Contains(uStyle, "heavy") {
			w *= 1.6
		}
		emitLine(fixed+w*0.5, w, []float64{w * 4.0, w * 2.0, w, w * 2.0, w, w * 2.0})
	case "wave", "wavy", "wavyheavy", "wavydbl":
		w := max(thick*0.9, 0.5)
		if uStyle == "wavyheavy" {
			w *= 1.6
		}
		amp := max(sizePt*0.09, 0.9)
		step := max(sizePt*0.24, 2.5)
		emitWave := func(wAcross float64) {
			var pb gfxgo.PathBuilder
			pb.MoveTo(makePt(start, wAcross))
			sign := 1.0
			for pos := start; pos < end; pos += step {
				nextPos := min(pos+step, end)
				mid := 0.5 * (pos + nextPos)
				pb.QuadTo(makePt(mid, wAcross+sign*amp), makePt(nextPos, wAcross))
				sign = -sign
			}
			st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: w, Cap: gfxgo.CapRound, Join: gfxgo.JoinRound}
			if uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips); uErr == nil {
				objs = append(objs, uObjs...)
			}
		}
		emitWave(fixed + amp)
		if uStyle == "wavydbl" {
			emitWave(fixed + amp + max(sizePt*0.14, 1.8))
		}
	case "words":
		var pb gfxgo.PathBuilder
		for _, seg := range wordSegs {
			pb.MoveTo(makePt(seg[0], fixed+thick*0.5))
			pb.LineTo(makePt(seg[1], fixed+thick*0.5))
		}
		if wp := pb.Build(); !wp.Empty() {
			st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: thick, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter}
			if uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: wp, Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips); uErr == nil {
				objs = append(objs, uObjs...)
			}
		}
	default:
		var pb gfxgo.PathBuilder
		if vertical {
			pb.AddRect(gfxgo.RectXYWH(fixed, start, thick, end-start))
		} else {
			pb.AddRect(gfxgo.RectXYWH(start, fixed, end-start, thick))
		}
		if uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(uClr), FillRule: gfxgo.FillNonZero, Matrix: localMat, Opacity: 1.0}, state, clips); uErr == nil {
			objs = append(objs, uObjs...)
		}
	}
	return objs
}

// emitTextEmphasisMarks 在指定字形中心点批量生成着重号装饰图元
// 入参: ctx 取消Context, em 着重号样式名, centers 中心点坐标列表pt, sizePt 字号pt, clr 颜色, localMat 局部矩阵, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表
func (s *ooxImportSession) emitTextEmphasisMarks(ctx context.Context, em string, centers []gfxgo.Point, sizePt float64, clr gfxgo.Color, localMat gfxgo.Matrix, state ooxGroupFrame, clips []ooxClipEntry) []GraphicObject {
	if len(centers) == 0 {
		return nil
	}
	er := max(sizePt*0.075, 0.7)
	var pb gfxgo.PathBuilder
	for _, pt := range centers {
		switch em {
		case "circle":
			pb.AddCircle(pt, er*1.1)
		case "comma":
			pb.MoveTo(gfxgo.Pt(pt.X-er*0.8, pt.Y-er*0.9))
			pb.LineTo(gfxgo.Pt(pt.X+er*0.9, pt.Y+er*0.2))
			pb.LineTo(gfxgo.Pt(pt.X+er*0.2, pt.Y+er*1.0))
			pb.Close()
		default:
			pb.AddCircle(pt, er)
		}
	}
	mp := pb.Build()
	if mp.Empty() {
		return nil
	}
	sp := &ooxgo.ScenePath{Path: mp, Matrix: localMat, Opacity: 1.0}
	if em == "circle" {
		sp.Stroke = &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(clr), Width: max(sizePt*0.04, 0.45)}
	} else {
		sp.Fill = ooxgo.SolidScenePaint(clr)
		sp.FillRule = gfxgo.FillNonZero
	}
	eObjs, eErr := s.emitScenePath(ctx, sp, state, clips)
	if eErr != nil {
		return nil
	}
	return eObjs
}

// emitMetafileImage 将EMF/EMF+/WMF图元文件零损展开为标准SceneElement并递归转为原生OFD矢量、文字与位图
// 入参: ctx 取消Context, img 场景图像, state 累计状态, clips 当前裁剪栈, effOp 累计不透明度
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区, bool 是否成功展开, error 转换错误
func (s *ooxImportSession) emitMetafileImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry, effOp float64) ([]GraphicObject, []ooxPendingLink, bool, error) {
	w, h := img.Bounds.Width(), img.Bounds.Height()
	if w <= 0 || h <= 0 {
		return nil, nil, false, nil
	}
	elems, ok := ooxgo.ExpandMetafile(img.Data, w, h)
	if !ok || len(elems) == 0 {
		return nil, nil, false, nil
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	_, fullRect, extraClip := ooxImageCropGeometry(img.Bounds, img.Crop, matMM)
	localMat := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y)
	if math.Abs(fullRect.Width()-w) > 1e-4 || math.Abs(fullRect.Height()-h) > 1e-4 {
		localMat = localMat.Mul(gfxgo.Scale(fullRect.Width()/w, fullRect.Height()/h))
	}
	subClips := clips
	if extraClip != nil {
		subClips = make([]ooxClipEntry, len(clips)+1)
		copy(subClips, clips)
		subClips[len(clips)] = *extraClip
	}
	subState := ooxGroupFrame{matrix: ooxCombineMatrix(matPt, localMat), opacity: effOp, effects: img.Effects}
	objs, _, links, err := s.emitSceneElements(ctx, elems, subState, subClips, nil)
	return objs, links, true, err
}

// makeSVGTextResolver 构造SVG文本转矢量轮廓桥接回调，复用OFD渲染器字体源与字体后端提取精确字形路径
// 返回: func(context.Context, svg.TextSpan) (gfxgo.Path, error) 文本轮廓解析回调
func (s *ooxImportSession) makeSVGTextResolver() func(context.Context, svg.TextSpan) (gfxgo.Path, error) {
	var mu sync.Mutex
	cache := make(map[ooxExtFontKey]FontOutlines)
	return func(ctx context.Context, span svg.TextSpan) (gfxgo.Path, error) {
		if span.Text == "" || s.renderer == nil || s.editor == nil || s.editor.backends.Fonts == nil {
			return gfxgo.Path{}, nil
		}
		fs := span.FontSize
		if !finite(fs) || fs <= 0 {
			fs = 12.0
		}
		bold := strings.Contains(strings.ToLower(span.FontWeight), "bold")
		if !bold {
			if w, err := strconv.Atoi(strings.TrimSpace(span.FontWeight)); err == nil && w >= 600 {
				bold = true
			}
		}
		lowStyle := strings.ToLower(span.FontStyle)
		italic := strings.Contains(lowStyle, "italic") || strings.Contains(lowStyle, "oblique")
		fam := strings.TrimSpace(span.FontFamily)
		if idx := strings.IndexByte(fam, ','); idx >= 0 {
			fam = strings.Trim(strings.TrimSpace(fam[:idx]), `"'`)
		}
		if fam == "" {
			fam = "SimSun"
		}
		cacheKey := ooxExtFontKey{family: fam, bold: bold, italic: italic}
		mu.Lock()
		outliner, cached := cache[cacheKey]
		mu.Unlock()
		if !cached {
			def := &Font{FontName: fam, FamilyName: fam, Bold: bold, Italic: italic}
			for _, src := range s.renderer.fontSources("", def) {
				key, ok := fontSourceCacheKey(src, def)
				if !ok {
					continue
				}
				data, err := s.renderer.readFontSourceKey(key)
				if err != nil || len(data) == 0 {
					continue
				}
				m, mErr := s.editor.backends.Fonts.OpenFont(data)
				if mErr != nil {
					continue
				}
				if fo, ok := m.(FontOutlines); ok {
					outliner = fo
					break
				}
			}
			mu.Lock()
			cache[cacheKey] = outliner
			mu.Unlock()
		}
		if outliner == nil {
			return gfxgo.Path{}, nil
		}
		upem := float64(outliner.UnitsPerEm())
		if upem <= 0 {
			upem = 1000.0
		}
		runes := []rune(span.Text)
		advs := make([]float64, len(runes))
		gids := make([]uint16, len(runes))
		totalAdv := 0.0
		for i, r := range runes {
			gid := outliner.GlyphIndex(r)
			gids[i] = gid
			adv := float64(outliner.GlyphAdvance(gid)) * fs / upem
			if adv <= 0 {
				adv = fs * 0.5
			}
			advs[i] = adv
			totalAdv += adv
		}
		x := span.X
		switch strings.ToLower(strings.TrimSpace(span.TextAnchor)) {
		case "middle":
			x -= totalAdv * 0.5
		case "end":
			x -= totalAdv
		}
		var pb gfxgo.PathBuilder
		sizeMM := fs * ooxMMPerPt
		for i, gid := range gids {
			if gid != 0 {
				if gp, gErr := outliner.GlyphOutline(gid, sizeMM); gErr == nil && len(gp) > 0 {
					for _, seg := range gp {
						switch seg.Verb {
						case GeometryMove:
							pb.MoveTo(gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryLine:
							pb.LineTo(gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryQuad:
							pb.QuadTo(gfxgo.Pt(x+seg.Control1.X*ooxPtPerMM, span.Y+seg.Control1.Y*ooxPtPerMM), gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryCubic:
							pb.CubicTo(gfxgo.Pt(x+seg.Control1.X*ooxPtPerMM, span.Y+seg.Control1.Y*ooxPtPerMM), gfxgo.Pt(x+seg.Control2.X*ooxPtPerMM, span.Y+seg.Control2.Y*ooxPtPerMM), gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryClose:
							pb.Close()
						}
					}
				}
			}
			x += advs[i]
		}
		return pb.Build(), nil
	}
}

// emitSVGImage 将内嵌SVG图像优先通过gfxgo.Target直转为原生OFD矢量路径，遇滤镜或软蒙版回退为300DPI无损PNG
// 入参: ctx 取消Context, img 场景图像, state 累计状态, clips 当前裁剪栈, effOp 累计不透明度
// 返回: []GraphicObject 生成图元列表, error 转换错误
func (s *ooxImportSession) emitSVGImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry, effOp float64) ([]GraphicObject, error) {
	decOpts := svg.DecodeOptions{ResolveText: s.makeSVGTextResolver()}
	doc, err := svg.Parse(ctx, bytes.NewReader(img.Data), decOpts)
	if err != nil {
		return nil, err
	}
	svgScene, err := doc.BuildScene(ctx, decOpts)
	if err != nil {
		return nil, err
	}
	vbX, vbY, vbW, vbH := 0.0, 0.0, doc.Width(), doc.Height()
	if vb, ok := doc.ViewBox(); ok && vb.Width() > 0 && vb.Height() > 0 {
		vbX, vbY, vbW, vbH = vb.Min.X, vb.Min.Y, vb.Width(), vb.Height()
	}
	if vbW <= 0 || vbH <= 0 {
		sb := svgScene.Bounds()
		if sb.Width() <= 0 || sb.Height() <= 0 {
			return nil, nil
		}
		vbX, vbY, vbW, vbH = sb.Min.X, sb.Min.Y, sb.Width(), sb.Height()
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	visRect, fullRect, extraClip := ooxImageCropGeometry(img.Bounds, img.Crop, matMM)
	subClips := clips
	if extraClip != nil {
		subClips = make([]ooxClipEntry, len(clips)+1)
		copy(subClips, clips)
		subClips[len(clips)] = *extraClip
	}
	if !ooxHasImageColorEffects(img.ImageEffects) {
		svgToPt := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width()/vbW, fullRect.Height()/vbH)).Mul(gfxgo.Translate(-vbX, -vbY))
		svgToMM := matMM.Mul(svgToPt)
		target := &ooxSVGTarget{
			ctx:       ctx,
			session:   s,
			baseMatMM: svgToMM,
			matStack:  []gfxgo.Matrix{svgToMM},
			opStack:   []float64{effOp},
			clipStack: append([]ooxClipEntry(nil), subClips...),
		}
		playErr := svgScene.Play(ctx, target)
		if playErr == nil && !target.fallback {
			for _, o := range target.objects {
				if o.Type == "PathObject" {
					s.report.PathObjects++
				} else if o.Type == "ImageObject" {
					s.report.ImageObjects++
				}
			}
			return target.objects, nil
		}
		if playErr != nil && !errors.Is(playErr, errOOXSVGFallback) {
			return nil, playErr
		}
	}
	dpi := s.fallbackRasterDPI()
	pxW := max(1, int(math.Ceil(fullRect.Width()*dpi/72.0)))
	pxH := max(1, int(math.Ceil(fullRect.Height()*dpi/72.0)))
	if pxW > ooxSVGMaxRasterDim || pxH > ooxSVGMaxRasterDim {
		scale := min(float64(ooxSVGMaxRasterDim)/float64(pxW), float64(ooxSVGMaxRasterDim)/float64(pxH))
		pxW = max(1, int(math.Round(float64(pxW)*scale)))
		pxH = max(1, int(math.Round(float64(pxH)*scale)))
	}
	rgba, rErr := gfxgo.RenderImage(ctx, svgScene, pxW, pxH, gfxgo.RenderOptions{
		Transform: gfxgo.Scale(float64(pxW)/vbW, float64(pxH)/vbH).Mul(gfxgo.Translate(-vbX, -vbY)),
		Limits:    gfxgo.DefaultLimits(),
	})
	if rErr != nil {
		return nil, rErr
	}
	var decoded image.Image = rgba
	if img.ImageEffects != nil {
		decoded, _ = ooxApplyImageColorEffects(decoded, img.ImageEffects)
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &pngBuf, decoded, pdfImageOpaque(decoded), 1); err != nil {
		return nil, err
	}
	resID, err := s.registerEncodedPNG(ctx, pngBuf.Bytes(), decoded)
	if err != nil || resID == "" {
		return nil, err
	}
	visMM := visRect.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, extraClip, box)
	if emptyClip {
		return nil, nil
	}
	unitToFull := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width(), fullRect.Height()))
	p := matMM.Mul(unitToFull).AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := ooxClampByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	return []GraphicObject{{Type: "ImageObject", ImageObject: imgObj}}, nil
}

// emitSceneImage 将ooxgo.SceneImage转换为OFD原生矢量(EMF/WMF/SVG)或ImageObject(PNG/JPEG及位图特效与裁剪)
// 入参: ctx 取消Context, img 场景图像, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区, error 注册或转换错误
func (s *ooxImportSession) emitSceneImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, []ooxPendingLink, error) {
	if img == nil || len(img.Data) == 0 || img.Bounds.Empty() {
		return nil, nil, nil
	}
	effOp := state.opacity * ooxClampOpacity(img.Opacity)
	if effOp <= 1e-6 {
		return nil, nil, nil
	}
	lowFmt := strings.ToLower(strings.TrimSpace(img.Format))
	if lowFmt == "emf" || lowFmt == "wmf" || ooxIsMetafileData(img.Data) {
		objs, links, ok, err := s.emitMetafileImage(ctx, img, state, clips, effOp)
		if err != nil {
			if ooxContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Metafile", Message: err.Error()})
			return nil, nil, nil
		}
		if ok {
			return objs, links, nil
		}
		s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Metafile", Message: "unsupported metafile stream"})
		return nil, nil, nil
	}
	if lowFmt == "svg" || (lowFmt == "" && ooxIsSVGData(img.Data)) {
		objs, err := s.emitSVGImage(ctx, img, state, clips, effOp)
		if err != nil {
			if ooxContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "SVG", Message: err.Error()})
			return nil, nil, nil
		}
		return objs, nil, nil
	}
	resID, err := s.registerImage(ctx, img.Data, img.Format, img.Bounds, img.ImageEffects)
	if err != nil {
		if ooxContextError(ctx, err) {
			return nil, nil, err
		}
		if s.options.Strict {
			return nil, nil, err
		}
		s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
		return nil, nil, nil
	}
	if resID == "" {
		return nil, nil, nil
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	visRect, fullRect, extraClip := ooxImageCropGeometry(img.Bounds, img.Crop, matMM)
	var out []GraphicObject
	if img.Effects != nil && img.Effects.OuterShadow != nil {
		sh := img.Effects.OuterShadow
		rad := sh.Dir * math.Pi / 180.0
		var pb gfxgo.PathBuilder
		pb.AddRect(gfxgo.RectXYWH(visRect.Min.X+math.Cos(rad)*sh.Dist, visRect.Min.Y+math.Sin(rad)*sh.Dist, visRect.Width(), visRect.Height()))
		shClr := sh.Color
		if shClr.A <= 0 {
			shClr = gfxgo.Color{R: 0, G: 0, B: 0, A: 0.35}
		}
		if shObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(shClr), FillRule: gfxgo.FillNonZero, Matrix: img.Matrix, Opacity: effOp * 0.65}, state, clips); sErr == nil {
			out = append(out, shObjs...)
		}
	}
	visMM := visRect.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return out, nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, extraClip, box)
	if emptyClip {
		return out, nil, nil
	}
	unitToFull := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width(), fullRect.Height()))
	imgToPageMM := matMM.Mul(unitToFull)
	p := imgToPageMM.AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return out, nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := ooxClampByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	out = append(out, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	return out, nil, nil
}

// registerFont 按内容摘要去重注册内嵌SFNT字体，无字节或解析失败时回退为命名外部字体
// 入参: data SFNT或TTC字体原始字节, index 集合内字体面索引, family 字体族名, bold 是否粗体, italic 是否斜体
// 返回: *ooxImportedFont 已注册字体记录, error 注册错误
func (s *ooxImportSession) registerFont(data []byte, index int, family string, bold, italic bool) (*ooxImportedFont, error) {
	if s.fontsByData == nil {
		s.fontsByData = make(map[ooxFontKey]*ooxImportedFont)
	}
	if s.fontsByPtr == nil {
		s.fontsByPtr = make(map[ooxFontPtrKey]*ooxImportedFont)
	}
	if s.fontsByExt == nil {
		s.fontsByExt = make(map[ooxExtFontKey]*ooxImportedFont)
	}
	if len(data) > 0 && s.editor.backends.FontResources != nil && s.editor.backends.Fonts != nil {
		ptrKey := ooxFontPtrKey{ptr: unsafe.SliceData(data), size: len(data), index: index}
		if cached, ok := s.fontsByPtr[ptrKey]; ok {
			return cached, nil
		}
		key := ooxFontKey{hash: sha256.Sum256(data), index: index}
		if cached, ok := s.fontsByData[key]; ok {
			s.fontsByPtr[ptrKey] = cached
			s.fontDataKeep = append(s.fontDataKeep, data)
			return cached, nil
		}
		ext := ".ttf"
		if len(data) >= 4 {
			switch string(data[:4]) {
			case "ttcf":
				ext = ".ttc"
			case "OTTO":
				ext = ".otf"
			}
		}
		name := strings.TrimSpace(family)
		if name == "" {
			name = "Font"
		}
		sfnt := data
		if fixed, repaired, _, fixErr := basefont.FixDataForNative(sfnt, false); fixErr == nil && fixed && len(repaired) > 0 {
			sfnt = repaired
		}
		parsed, err := s.editor.backends.FontResources.OpenFontResource(FontFile{Name: name + ext, Data: sfnt}, index)
		if err == nil && parsed != nil {
			metrics, mErr := s.editor.backends.Fonts.OpenFont(parsed.Data)
			if mErr == nil {
				id, addErr := s.editor.addFontResource(parsed, sha256.Sum256(parsed.Data))
				if addErr == nil {
					s.editor.fontMetrics[id] = metrics
					imported := &ooxImportedFont{
						id:      id,
						metrics: metrics,
					}
					s.fontsByData[key] = imported
					s.fontsByPtr[ptrKey] = imported
					s.fontDataKeep = append(s.fontDataKeep, data)
					return imported, nil
				}
			}
		}
	}
	fam := strings.TrimSpace(family)
	if fam == "" {
		fam = "SimSun"
	}
	extKey := ooxExtFontKey{family: fam, bold: bold, italic: italic}
	if cached, ok := s.fontsByExt[extKey]; ok {
		return cached, nil
	}
	id, err := s.editor.addExternalFont(fam, fam, "", bold, italic)
	if err != nil {
		return nil, err
	}
	imported := &ooxImportedFont{id: id}
	s.fontsByExt[extKey] = imported
	return imported, nil
}

// registerEncodedPNG 按内容摘要去重注册已编码PNG图像资源
// 入参: ctx 取消Context, pngBytes PNG字节, decoded 对应像素图
// 返回: string OFD媒体资源ID, error 注册错误
func (s *ooxImportSession) registerEncodedPNG(ctx context.Context, pngBytes []byte, decoded image.Image) (string, error) {
	if s.imagesByHash == nil {
		s.imagesByHash = make(map[[32]byte]ooxCachedImage)
	}
	pngSum := sha256.Sum256(pngBytes)
	if cached, ok := s.imagesByHash[pngSum]; ok {
		return cached.id, nil
	}
	id, err := s.editor.addDecodedImageContext(ctx, pngBytes, decoded)
	if err != nil {
		return "", err
	}
	w, h := 0, 0
	if decoded != nil {
		b := decoded.Bounds()
		w, h = b.Dx(), b.Dy()
	}
	s.imagesByHash[pngSum] = ooxCachedImage{id: id, w: w, h: h}
	return id, nil
}

// registerImage 按内容摘要去重注册图像资源，支持颜色特效与PNG/JPEG零损直嵌，其余位图与SVG编码为300DPI无损PNG嵌入
// 入参: ctx 取消Context, data 原始图像字节, format 格式标识, bounds 目标pt边界, eff 可选颜色特效
// 返回: string OFD媒体资源ID, error 解码或注册错误
func (s *ooxImportSession) registerImage(ctx context.Context, data []byte, format string, bounds gfxgo.Rect, eff *ooxgo.SceneImageEffects) (string, error) {
	id, _, _, err := s.registerImageWithSize(ctx, data, format, bounds, eff)
	return id, err
}

// registerImageWithSize 注册图像资源并返回媒体资源ID与原始像素宽高
// 入参: ctx 取消Context, data 原始图像字节, format 格式标识, bounds 目标pt边界, eff 可选颜色特效
// 返回: string OFD媒体资源ID, int 像素宽, int 像素高, error 解码或注册错误
func (s *ooxImportSession) registerImageWithSize(ctx context.Context, data []byte, format string, bounds gfxgo.Rect, eff *ooxgo.SceneImageEffects) (string, int, int, error) {
	if s.imagesByHash == nil {
		s.imagesByHash = make(map[[32]byte]ooxCachedImage)
	}
	hasEffects := ooxHasImageColorEffects(eff)
	sum := sha256.Sum256(data)
	if !hasEffects {
		if cached, ok := s.imagesByHash[sum]; ok {
			if cached.w > 0 && cached.h > 0 {
				return cached.id, cached.w, cached.h, nil
			}
			return cached.id, 64, 64, nil
		}
		if (baseimage.IsPNG(data) && !pngHasCICP(data)) || baseimage.IsJPEG(data) {
			if cfg, imgFmt, err := baseimage.DecodeConfigDataContext(ctx, data); err == nil && (imgFmt == "png" || imgFmt == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && validateImageStructure(ctx, data, imgFmt) == nil {
				id, addErr := s.editor.AddImageContext(ctx, data)
				if addErr == nil {
					s.imagesByHash[sum] = ooxCachedImage{id: id, w: cfg.Width, h: cfg.Height}
					return id, cfg.Width, cfg.Height, nil
				}
			}
		}
	}
	var decoded image.Image
	lowFmt := strings.ToLower(strings.TrimSpace(format))
	if lowFmt == "svg" || (lowFmt == "" && ooxIsSVGData(data)) {
		decOpts := svg.DecodeOptions{ResolveText: s.makeSVGTextResolver()}
		doc, err := svg.Parse(ctx, bytes.NewReader(data), decOpts)
		if err != nil {
			return "", 0, 0, err
		}
		scene, err := doc.BuildScene(ctx, decOpts)
		if err != nil {
			return "", 0, 0, err
		}
		vbX, vbY, vbW, vbH := 0.0, 0.0, doc.Width(), doc.Height()
		if vb, ok := doc.ViewBox(); ok && vb.Width() > 0 && vb.Height() > 0 {
			vbX, vbY, vbW, vbH = vb.Min.X, vb.Min.Y, vb.Width(), vb.Height()
		}
		if vbW <= 0 || vbH <= 0 {
			sb := scene.Bounds()
			if sb.Width() <= 0 || sb.Height() <= 0 {
				return "", 0, 0, nil
			}
			vbX, vbY, vbW, vbH = sb.Min.X, sb.Min.Y, sb.Width(), sb.Height()
		}
		wPt, hPt := bounds.Width(), bounds.Height()
		if wPt <= 0 || hPt <= 0 {
			wPt, hPt = vbW, vbH
		}
		dpi := s.fallbackRasterDPI()
		pxW := max(1, int(math.Ceil(wPt*dpi/72.0)))
		pxH := max(1, int(math.Ceil(hPt*dpi/72.0)))
		if pxW > ooxSVGMaxRasterDim || pxH > ooxSVGMaxRasterDim {
			scale := min(float64(ooxSVGMaxRasterDim)/float64(pxW), float64(ooxSVGMaxRasterDim)/float64(pxH))
			pxW = max(1, int(math.Round(float64(pxW)*scale)))
			pxH = max(1, int(math.Round(float64(pxH)*scale)))
		}
		rgba, err := gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
			Transform: gfxgo.Scale(float64(pxW)/vbW, float64(pxH)/vbH).Mul(gfxgo.Translate(-vbX, -vbY)),
			Limits:    gfxgo.DefaultLimits(),
		})
		if err != nil {
			return "", 0, 0, err
		}
		decoded = rgba
	} else {
		img, _, err := baseimage.DecodePixelsContext(ctx, data)
		if err != nil {
			return "", 0, 0, err
		}
		decoded = img
	}
	if hasEffects {
		decoded, _ = ooxApplyImageColorEffects(decoded, eff)
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &pngBuf, decoded, pdfImageOpaque(decoded), 1); err != nil {
		return "", 0, 0, err
	}
	pngBytes := pngBuf.Bytes()
	id, err := s.registerEncodedPNG(ctx, pngBytes, decoded)
	if err != nil {
		return "", 0, 0, err
	}
	b := decoded.Bounds()
	if !hasEffects {
		s.imagesByHash[sum] = ooxCachedImage{id: id, w: b.Dx(), h: b.Dy()}
	}
	return id, b.Dx(), b.Dy(), nil
}

// commitPageLinks 去重并将当前页收集的超链接及内部书签跳转批量写入标准OFD LinkAnnotation注解
// 入参: ctx 取消Context, targetIdx 编辑器目标页下标, rawLinks 原始链接列表
// 返回: error 注解写入错误
func (s *ooxImportSession) commitPageLinks(ctx context.Context, targetIdx int, rawLinks []ooxPendingLink) error {
	type linkKey struct {
		uri        string
		targetPage int
		x, y, w, h int
	}
	seen := make(map[linkKey]bool, len(rawLinks))
	var grouped []byte
	count := 0
	if err := s.editor.prepareSourceIDsContext(ctx); err != nil {
		return err
	}
	for _, item := range rawLinks {
		if !xpsBoxFinite(item.box) {
			continue
		}
		key := linkKey{
			uri:        item.uri,
			targetPage: item.targetPage,
			x:          int(math.Round(item.box.X * 10)),
			y:          int(math.Round(item.box.Y * 10)),
			w:          int(math.Round(item.box.W * 10)),
			h:          int(math.Round(item.box.H * 10)),
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		var target AnnotationLink
		if item.targetPage >= 0 && item.targetPage < len(s.pageIDs) {
			target.Dest = &Dest{Type: "Fit", PageID: s.pageIDs[item.targetPage]}
		} else if item.uri != "" {
			if u, uErr := url.Parse(item.uri); uErr != nil || (u.Scheme == "" && !strings.HasPrefix(item.uri, "//")) {
				continue
			}
			target.URI = &URI{URI: item.uri}
		} else {
			continue
		}
		annot, err := buildLinkAnnotation(LinkAnnotation{Box: item.box, Target: target, Creator: ofdCreator})
		if err != nil {
			continue
		}
		_, data, err := s.editor.prepareAnnotation(targetIdx, annot)
		if err != nil {
			return err
		}
		grouped = append(grouped, bytes.TrimPrefix(data, []byte(xml.Header))...)
		count++
	}
	if count == 0 {
		return nil
	}
	if err := s.editor.appendPageAnnotations(ctx, []int{targetIdx}, [][]byte{grouped}, true); err != nil {
		return err
	}
	s.report.Links += count
	return nil
}

// commitPageTables 将ooxgo.PageScene.Tables批量写入标准OFDGo.Table语义标引，支持增量同步与无损往返
// 入参: ctx 取消Context, targetIdx 编辑器目标页下标, tables 场景表格列表, prevCount 本页原有对象数, objTableIdx 新增对象对应的表格索引
// 返回: error 标引编码或提交错误
func (s *ooxImportSession) commitPageTables(ctx context.Context, targetIdx int, tables []ooxgo.SceneTable, prevCount int, objTableIdx []int) error {
	if len(tables) == 0 || targetIdx < 0 || targetIdx >= len(s.editor.pages) {
		return nil
	}
	layers := s.editor.pages[targetIdx].Content.Layer
	if len(layers) == 0 {
		return nil
	}
	pageObjs := layers[0].Objects
	idsByTable := make([][]string, len(tables))
	seenObj := make(map[string]bool)
	for i, tidx := range objTableIdx {
		if tidx < 0 || tidx >= len(tables) {
			continue
		}
		pos := prevCount + i
		if pos < 0 || pos >= len(pageObjs) {
			continue
		}
		oid := editorObjectID(pageObjs[pos])
		if oid == "" || seenObj[oid] {
			continue
		}
		seenObj[oid] = true
		idsByTable[tidx] = append(idsByTable[tidx], oid)
	}
	var items []tableMetadataItem
	for ti, st := range tables {
		if len(idsByTable[ti]) == 0 {
			continue
		}
		tbl, frame, ok := ooxBuildTableFromScene(st)
		if !ok {
			continue
		}
		masters := tableMasterCoords(tbl)
		if len(masters) == 0 {
			continue
		}
		anchors := make([][]int, len(masters))
		for mi, coord := range masters {
			nRuns := len(tbl.Cells[coord.row][coord.col].Content.Runs)
			if nRuns > 0 {
				anchors[mi] = make([]int, nRuns)
			}
		}
		digestSum := sha256.Sum256([]byte(fmt.Sprintf("oox-table:%d:%s:%s", targetIdx, st.ID, strings.Join(idsByTable[ti], ","))))
		meta := tableMetadata{
			Version: 1,
			Value:   tbl,
			Frame:   frame,
			Extent:  frame,
			Offset:  [2]float64{0, 0},
			Anchors: anchors,
			Digest:  hex.EncodeToString(digestSum[:]),
		}
		payload, err := json.Marshal(meta)
		if err != nil {
			continue
		}
		items = append(items, tableMetadataItem{
			page:    targetIdx,
			id:      strings.Join(idsByTable[ti], ","),
			payload: payload,
		})
	}
	if len(items) == 0 {
		return nil
	}
	return s.editor.appendTableAggregateMetadataBatch(ctx, targetIdx, items)
}

// Reader 准备指定页面并返回独立可读的OFD增量快照，index小于0时仅返回文档骨架
// 入参: ctx 取消Context, index 零基页索引或负值
// 返回: *Reader 增量阅读器快照, error 转换或构造错误
func (s *ooxImportSession) Reader(ctx context.Context, index int) (*Reader, error) {
	if s.ooxReader == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return nil, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if err := s.ConvertPage(ctx, index); err != nil {
			return nil, err
		}
	}
	if s.live == nil {
		skeleton, err := s.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		s.syncMu.Lock()
		s.live = next
		s.syncMu.Unlock()
	}
	if err := s.live.sync(ctx, s.editor, index); err != nil {
		return nil, err
	}
	return s.live.snapshot(index), nil
}

// SyncReader 按需转换指定页面并将新增资源与内容原地同步至目标阅读器
// 入参: ctx 取消Context, target 目标阅读器, index 零基页索引或负值
// 返回: error 转换或同步错误
func (s *ooxImportSession) SyncReader(ctx context.Context, target *Reader, index int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if err := s.ConvertPage(ctx, index); err != nil {
			return err
		}
	}
	if s.targetSync == nil || s.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		s.syncMu.Lock()
		s.targetSync = next
		s.syncMu.Unlock()
	}
	return s.targetSync.sync(ctx, s.editor, index)
}

// SyncReaderPages 批量按需转换指定页面并单次原子同步至目标阅读器
// 入参: ctx 取消Context, target 目标阅读器, pages 目标零基页索引列表
// 返回: error 转换或同步错误
func (s *ooxImportSession) SyncReaderPages(ctx context.Context, target *Reader, pages []int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	seen := make(map[int]bool, len(pages))
	valid := make([]int, 0, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if seen[index] {
			continue
		}
		seen[index] = true
		valid = append(valid, index)
	}
	if len(valid) > 0 {
		if err := s.convertPages(ctx, valid); err != nil {
			return err
		}
	}
	if s.targetSync == nil || s.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		s.syncMu.Lock()
		s.targetSync = next
		s.syncMu.Unlock()
	}
	return s.targetSync.syncPages(ctx, s.editor, valid)
}

// PageSynced 判断指定页面是否已同步至目标阅读器
// 入参: target 目标阅读器, index 零基页索引
// 返回: bool 是否已同步
func (s *ooxImportSession) PageSynced(target *Reader, index int) bool {
	if target == nil || target.doc == nil || index < 0 || index >= len(target.doc.Pages.Page) {
		return false
	}
	s.syncMu.RLock()
	targetSync := s.targetSync
	s.syncMu.RUnlock()
	if targetSync != nil {
		if matched, synced := targetSync.pageSynced(target, index); matched {
			return synced
		}
	}
	ready := target.currentPageReady()
	return ready != nil && ready[target.doc.Pages.Page[index].ID]
}

// PageText 直接基于ooxgo.Renderer.PageText提取可搜索可复制的OFD毫米坐标文本层
// 入参: ctx 取消Context, index 零基页索引, renderer 可选渲染器
// 返回: *PageText 页面文本层, error 提取错误
func (s *ooxImportSession) PageText(ctx context.Context, index int, _ *Renderer) (*PageText, error) {
	if s.ooxRenderer == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if index < 0 || index >= len(s.sourcePages) {
		return nil, fmt.Errorf("invalid page index: %d", index)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.inputReader.setContext(ctx)
	pt, err := s.ooxRenderer.PageText(ctx, s.sourcePages[index])
	if err != nil {
		return nil, err
	}
	out := &PageText{}
	if pt == nil {
		return out, nil
	}
	out.Runs = make([]TextRun, 0, len(pt.Runs))
	for i, run := range pt.Runs {
		if run.Text == "" {
			continue
		}
		runes := []rune(run.Text)
		box := Box{
			X: run.Bounds.Min.X * ooxMMPerPt,
			Y: run.Bounds.Min.Y * ooxMMPerPt,
			W: max(run.Bounds.Width()*ooxMMPerPt, 1e-4),
			H: max(run.Bounds.Height()*ooxMMPerPt, 1e-4),
		}
		boxes := make([]Box, len(runes))
		step := box.W / float64(len(runes))
		for k := range runes {
			boxes[k] = Box{X: box.X + float64(k)*step, Y: box.Y, W: step, H: box.H}
		}
		out.Runs = append(out.Runs, TextRun{
			ID:    strconv.Itoa(i + 1),
			Text:  run.Text,
			Boxes: boxes,
			Spans: []TextSpan{{
				Start:  0,
				End:    len(runes),
				Matrix: [6]float64{box.W, 0, 0, box.H, box.X, box.Y},
			}},
		})
	}
	return out, nil
}

// Reset 放弃已转换内容并重建OOXML导入会话，保留原文档标识与输出加密策略
// 入参: ctx 取消Context
// 返回: error 重建错误
func (s *ooxImportSession) Reset(ctx context.Context) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	next, err := newOOXImportWithConfig(ctx, s.input, s.options, s.cfg)
	if err != nil {
		return err
	}
	next.docID = s.docID
	next.editor.Info.DocID = s.docID
	if s.encryptionOptions != nil {
		if err := next.SetEncryption(s.encryptionOptions); err != nil {
			_ = next.Close()
			return err
		}
	}
	_ = s.Close()
	*s = *next
	return nil
}

// Finish 转换全部剩余页面并交付独立可编辑的*Editor与导入报告
// 入参: ctx 取消Context
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 转换错误
func (s *ooxImportSession) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if s.ooxReader == nil {
		return nil, ImportReport{}, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return nil, ImportReport{}, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, ImportReport{}, s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for i := range s.ready {
		if !s.ready[i] {
			if err := s.ConvertPage(ctx, i); err != nil {
				return nil, ImportReport{}, err
			}
		}
	}
	editor := s.editor
	s.docID = editor.Info.DocID
	s.finished = true
	s.editor = nil
	return editor, s.report, nil
}

// Close 释放OOXML阅读器、渲染器、增量快照、口令内存及未交付编辑器，不关闭调用方输入源
// 返回: error 关闭错误
func (s *ooxImportSession) Close() error {
	if s == nil {
		return nil
	}
	if s.syncMu != nil {
		s.syncMu.Lock()
		live := s.live
		s.live = nil
		s.targetSync = nil
		s.syncMu.Unlock()
		if live != nil && live.reader != nil {
			_ = live.reader.Close()
		}
	}
	if !s.finished && !s.transferred && s.editor != nil {
		_ = s.editor.Close()
	}
	var err error
	if s.ooxRenderer != nil {
		if rErr := s.ooxRenderer.Close(); rErr != nil && err == nil {
			err = rErr
		}
		s.ooxRenderer = nil
	}
	if s.ooxReader != nil {
		if rErr := s.ooxReader.Close(); rErr != nil && err == nil {
			err = rErr
		}
		s.ooxReader = nil
	}
	s.editor = nil
	s.input = nil
	s.fontsByData = nil
	s.fontsByPtr = nil
	s.fontDataKeep = nil
	s.fontsByExt = nil
	s.imagesByHash = nil
	if s.encryptionOptions != nil {
		clear(s.encryptionOptions.Password)
		s.encryptionOptions = nil
	}
	clear(s.options.Password)
	s.options = ImportOptions{}
	s.ready = nil
	return err
}

// takeEditor 转换指定就绪页并将OOXML导入会话挂接为编辑器的按需懒加载后备源
// 入参: ctx 取消Context, readyPages 立即转换的零基页码列表
// 返回: *Editor 可编辑文档, error 转换或会话错误
func (s *ooxImportSession) takeEditor(ctx context.Context, readyPages []int) (*Editor, error) {
	if s.ooxReader == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.transferred || s.editor == nil {
		return nil, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, s.err
	}
	if len(readyPages) > 0 {
		if err := s.convertPages(ctx, readyPages); err != nil {
			return nil, err
		}
	}
	editor := s.editor
	sourceByID := make(map[string]int, len(s.pageIDs))
	for i, id := range s.pageIDs {
		if id != "" {
			sourceByID[id] = i
		}
	}
	s.transferred = true
	if !s.hasPendingWork() {
		s.finished = true
		_ = s.Close()
		return editor, nil
	}
	editor.attachPendingImport(&editorPendingImport{
		session:        s,
		lazy:           s,
		sourcePageByID: sourceByID,
		baseRevision:   editor.revision,
	})
	editor.syncPendingReadySeq()
	return editor, nil
}

// hasPendingWork 判断已移交的OOXML导入会话是否仍有未转换页面
// 返回: bool 是否仍有待物化页面
func (s *ooxImportSession) hasPendingWork() bool {
	if s == nil || s.ooxReader == nil || s.finished {
		return false
	}
	for i := range s.ready {
		if !s.ready[i] && (!s.transferred || s.editorPageIndex(i) >= 0) {
			return true
		}
	}
	return false
}

// materializePage 按需物化单个尚未转换的Office源页面
// 入参: ctx 取消Context, sourceIndex 零基源页索引
// 返回: error 转换错误
func (s *ooxImportSession) materializePage(ctx context.Context, sourceIndex int) error {
	if s == nil || s.ooxReader == nil || s.finished || sourceIndex < 0 || sourceIndex >= len(s.ready) || s.ready[sourceIndex] {
		return nil
	}
	return s.ConvertPage(ctx, sourceIndex)
}

// materializePages 批量按需物化多个尚未转换的Office源页面
// 入参: ctx 取消Context, sourceIndices 零基源页索引列表
// 返回: error 转换错误
func (s *ooxImportSession) materializePages(ctx context.Context, sourceIndices []int) error {
	if s == nil || s.ooxReader == nil || s.finished {
		return nil
	}
	for _, idx := range sourceIndices {
		if idx >= 0 && idx < len(s.ready) && !s.ready[idx] {
			if s.editorPageIndex(idx) < 0 {
				s.ready[idx] = true
				continue
			}
			if err := s.ConvertPage(ctx, idx); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensurePendingNavigation OOXML大纲与元数据在打开阶段已完成解析，直接检查取消状态
// 入参: ctx 取消Context
// 返回: error 取消错误
func (s *ooxImportSession) ensurePendingNavigation(ctx context.Context) error {
	return ctx.Err()
}

// stepPending 按单页粒度推进懒加载编辑态的OOXML转换
// 入参: ctx 取消Context
// 返回: bool 是否全部完成, error 转换错误
func (s *ooxImportSession) stepPending(ctx context.Context) (bool, error) {
	if s == nil || s.ooxReader == nil || s.finished {
		return true, nil
	}
	for i := range s.ready {
		if !s.ready[i] {
			if s.editorPageIndex(i) < 0 {
				s.ready[i] = true
				continue
			}
			if err := s.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			return !s.hasPendingWork(), nil
		}
	}
	return true, nil
}

// completePending 补齐全部剩余未删除Office页面并标记会话完成
// 入参: ctx 取消Context
// 返回: error 转换错误
func (s *ooxImportSession) completePending(ctx context.Context, _ bool) error {
	if s == nil || s.ooxReader == nil || s.finished {
		return nil
	}
	if s.err != nil {
		return s.err
	}
	for i := range s.ready {
		if !s.ready[i] {
			if s.editorPageIndex(i) < 0 {
				s.ready[i] = true
				continue
			}
			if err := s.ConvertPage(ctx, i); err != nil {
				return err
			}
		}
	}
	s.finished = true
	return nil
}

// DrawObject 按绘制顺序消费OFD叶图元并提取文字、矢量路径与图像信息
// 入参: object OFD图形对象, state 继承的渲染状态
// 返回: error 提取错误
func (c *ooxPageCollector) DrawObject(object *GraphicObject, state RenderState) error {
	if state.Hidden || object == nil {
		return nil
	}
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			c.collectTextObject(*object.TextObject, state)
		}
	case "PathObject":
		if object.PathObject != nil {
			c.collectPathObject(*object.PathObject, state)
		}
	case "ImageObject":
		if object.ImageObject != nil {
			c.collectImageObject(*object.ImageObject, state)
		}
	}
	return nil
}

// DrawStamp 提取签章外观图像（PNG/JPEG直嵌，国标OFD矢量签章与带裁剪印章自动按300DPI透明光栅化为PNG）
// 入参: stamp 印章描述
// 返回: error 恒为nil
func (c *ooxPageCollector) DrawStamp(stamp Stamp) error {
	if len(stamp.Data) == 0 || stamp.Box.W <= 0 || stamp.Box.H <= 0 {
		return nil
	}
	visible := stamp.Bounds()
	if !finite(visible.W) || !finite(visible.H) || visible.W <= 0 || visible.H <= 0 {
		return nil
	}
	var data []byte
	var format string
	if stamp.Clip == nil && (baseimage.IsPNG(stamp.Data) || baseimage.IsJPEG(stamp.Data)) {
		data = slices.Clone(stamp.Data)
		format = "png"
		if baseimage.IsJPEG(stamp.Data) {
			format = "jpeg"
		}
	} else {
		pngBytes, err := c.rasterizeStamp(stamp, visible)
		if err != nil || len(pngBytes) == 0 {
			return nil
		}
		data = pngBytes
		format = "png"
	}
	bounds := gfxgo.RectXYWH((visible.X-c.pageBox.X)*ooxPtPerMM, (visible.Y-c.pageBox.Y)*ooxPtPerMM, visible.W*ooxPtPerMM, visible.H*ooxPtPerMM)
	c.order++
	c.images = append(c.images, ooxExtractedImage{
		bounds:  bounds,
		data:    data,
		format:  format,
		isStamp: true,
		order:   c.order,
	})
	return nil
}

// rasterizeStamp 构造透明背景单页子渲染器，将国标OFD矢量签章或带裁剪印章按300DPI渲染为高清透明PNG
// 入参: stamp 印章描述, visible 可见区域毫米框
// 返回: []byte 透明PNG字节, error 渲染错误
func (c *ooxPageCollector) rasterizeStamp(stamp Stamp, visible Box) ([]byte, error) {
	if c.renderer == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dpi := ooxStampRasterDPI
	wPx, hPx := math.Ceil(visible.W*dpi/25.4), math.Ceil(visible.H*dpi/25.4)
	if !finite(wPx) || !finite(hPx) || wPx <= 0 || hPx <= 0 {
		return nil, fmt.Errorf("invalid stamp dimensions")
	}
	if wPx > 2048 || hPx > 2048 {
		scale := min(2048.0/wPx, 2048.0/hPx)
		dpi = max(dpi*scale, 72.0)
	}
	preview := stamp
	preview.Type = strings.ToLower(strings.TrimSpace(stamp.Type))
	if preview.Type == "" {
		if mediaType, mediaData := probeSealMedia(stamp.Data); mediaType != "" {
			preview.Type = mediaType
			if len(mediaData) > 0 {
				preview.Data = mediaData
			}
		}
	}
	preview.Box = Box{X: stamp.Box.X - visible.X, Y: stamp.Box.Y - visible.Y, W: stamp.Box.W, H: stamp.Box.H}
	if stamp.Clip != nil {
		clip := *stamp.Clip
		preview.Clip = &clip
	}
	var rt *Runtime
	if c.renderer.reader != nil {
		rt = c.renderer.reader.runtime
	}
	subReader := &Reader{
		stamps:           map[string][]Stamp{"1": {preview}},
		sigIndexLoaded:   true,
		pageStampsLoaded: map[string]bool{"1": true},
		runtime:          rt,
		compatibility:    c.renderer.Compatibility(),
	}
	page := &PageContent{
		ID:   "1",
		Area: PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(visible.W), ofdNumber(visible.H))},
	}
	fontDirs, fontFS := c.renderer.FontSources()
	subOpts := []RendererOption{
		WithDPI(dpi),
		WithTransparentBackground(true),
		WithRenderCompatibility(c.renderer.Compatibility()),
		WithRenderBackends(c.renderer.Backends()),
	}
	if len(fontDirs) > 0 {
		subOpts = append(subOpts, WithFontDirs(fontDirs...))
	}
	if len(fontFS) > 0 {
		subOpts = append(subOpts, WithFontFS(fontFS...))
	}
	subRenderer := NewRenderer(subReader, subOpts...)
	defer subRenderer.Close()
	var buf bytes.Buffer
	if err := subRenderer.RenderToPNGContext(ctx, page, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// supportsClipRect 启用WalkPageContext的轴对齐矩形裁剪快轨
// 返回: bool 恒为true
func (c *ooxPageCollector) supportsClipRect() bool {
	return true
}

// effectiveClipRectPt 合并RenderState与对象自身Clips裁剪区并转换为页面pt轴对齐包围框
// 入参: state 继承渲染状态, objClips 对象自身裁剪, boundary 对象Boundary字符串, local 对象CTM矩阵
// 返回: gfxgo.Rect 有效裁剪矩形pt, bool 是否存在裁剪, bool 是否被完全裁剪为空
func (c *ooxPageCollector) effectiveClipRectPt(state RenderState, objClips *Clips, boundary string, local Matrix) (gfxgo.Rect, bool, bool) {
	if state.clipEmpty() {
		return gfxgo.Rect{}, true, true
	}
	hasClip := false
	var clipMM Box
	intersectMM := func(b Box) bool {
		if b.W <= 0 || b.H <= 0 {
			return false
		}
		if !hasClip {
			clipMM = b
			hasClip = true
			return true
		}
		x0 := max(clipMM.X, b.X)
		y0 := max(clipMM.Y, b.Y)
		x1 := min(clipMM.X+clipMM.W, b.X+b.W)
		y1 := min(clipMM.Y+clipMM.H, b.Y+b.H)
		if x1 <= x0 || y1 <= y0 {
			return false
		}
		clipMM = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		return true
	}
	if state.HasClipRect {
		if !intersectMM(state.ClipRect) {
			return gfxgo.Rect{}, true, true
		}
	} else if state.Clip != nil {
		if len(*state.Clip) == 0 {
			return gfxgo.Rect{}, true, true
		}
		if geom, err := c.renderer.Geometry(); err == nil {
			if b, bErr := geom.Bounds(*state.Clip); bErr == nil {
				if !intersectMM(b) {
					return gfxgo.Rect{}, true, true
				}
			}
		}
	}
	if objClips != nil && len(objClips.Clip) > 0 && c.renderer != nil {
		clipMat, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
		if objClips.usesObjectMatrix() {
			clipMat, _ = renderObjectMatrix(boundary, local, state)
		}
		if geom, err := c.renderer.Geometry(); err == nil {
			if gp, cErr := geom.Clip(c.renderer, objClips, clipMat, nil); cErr == nil && gp != nil {
				if len(*gp) == 0 {
					return gfxgo.Rect{}, true, true
				}
				if b, bErr := geom.Bounds(*gp); bErr == nil {
					if !intersectMM(b) {
						return gfxgo.Rect{}, true, true
					}
				}
			}
		}
	}
	if !hasClip {
		return gfxgo.Rect{}, false, false
	}
	return gfxgo.RectXYWH((clipMM.X-c.pageBox.X)*ooxPtPerMM, (clipMM.Y-c.pageBox.Y)*ooxPtPerMM, clipMM.W*ooxPtPerMM, clipMM.H*ooxPtPerMM), true, false
}

// resolveStyle 结合OFD DrawParam继承链解析对象有效填充、描边与线宽样式
// 入参: object 路径样式载体, defaults 继承默认参数, linear 线性矩阵
// 返回: semanticStyle 解析后的样式
func (c *ooxPageCollector) resolveStyle(object PathObject, defaults *DrawParam, linear Matrix) semanticStyle {
	defaults = c.renderer.drawParamDefaults(object.DrawParam, defaults)
	style := semanticStyle{options: StrokeOptions{Width: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}}
	if defaults != nil {
		style.fill = defaults.FillColor
		style.stroke = (*FillColor)(defaults.StrokeColor)
		if defaults.LineWidth > 0 || defaults.LineWidthSet {
			style.options.Width = defaults.LineWidth
		}
		if defaults.Cap != "" {
			style.options.Cap = defaults.Cap
		}
		if defaults.Join != "" {
			style.options.Join = defaults.Join
		}
		if defaults.MiterLimit > 0 || defaults.MiterLimitSet {
			style.options.MiterLimit = defaults.MiterLimit
			style.options.MiterLimitSet = defaults.MiterLimitSet
		}
		style.options.Dashes = parseFloats(defaults.DashPattern)
		if defaults.DashOffset != nil {
			style.options.DashOffset = *defaults.DashOffset
		}
	}
	if object.FillColor != nil {
		style.fill = object.FillColor
	}
	if object.StrokeColor != nil {
		style.stroke = (*FillColor)(object.StrokeColor)
	}
	if object.LineWidth > 0 || object.LineWidthSet {
		style.options.Width = object.LineWidth
	}
	if object.Cap != "" {
		style.options.Cap = object.Cap
	}
	if object.Join != "" {
		style.options.Join = object.Join
	}
	if object.MiterLimit > 0 || object.MiterLimitSet {
		style.options.MiterLimit = object.MiterLimit
		style.options.MiterLimitSet = object.MiterLimitSet
	}
	if object.DashPattern != "" || object.DashPatternSet {
		style.options.Dashes = parseFloats(object.DashPattern)
	}
	if object.DashOffset != nil {
		style.options.DashOffset = *object.DashOffset
	}
	style.fill = withFillAlpha(style.fill, object.Alpha)
	style.stroke = withFillAlpha(style.stroke, object.Alpha)
	if scale := math.Sqrt(math.Abs(linear.a*linear.d - linear.b*linear.c)); scale > 0 {
		style.options.Width *= scale
		style.options.DashOffset, style.options.Dashes = scaleDashPattern(style.options.DashOffset, style.options.Dashes, scale)
	}
	return style
}

// matchLinkURI 查询对象自身动作或页面链接热区对应的外部超链接地址
// 入参: actions 对象动作切片, boundsPt 对象pt包围盒
// 返回: string 外部URI
func (c *ooxPageCollector) matchLinkURI(actions []Action, boundsPt gfxgo.Rect) string {
	for _, act := range actions {
		if act.Event == "CLICK" && act.URI != nil {
			if uri := strings.TrimSpace(act.URI.URI); uri != "" {
				return uri
			}
		}
	}
	for _, lk := range c.links {
		uri := strings.TrimSpace(lk.URI)
		if uri == "" || lk.Box.W <= 0 || lk.Box.H <= 0 {
			continue
		}
		lr := gfxgo.RectXYWH((lk.Box.X-c.pageBox.X)*ooxPtPerMM, (lk.Box.Y-c.pageBox.Y)*ooxPtPerMM, lk.Box.W*ooxPtPerMM, lk.Box.H*ooxPtPerMM)
		if ooxBoxCenterInRect(boundsPt, lr) {
			return uri
		}
	}
	return ""
}

// inTableBounds 判断图元是否属于或落在本页已识别OFDGo.Table内部，同时记录表格首现Z-Order
// 入参: objID 对象标识, boundsPt 对象pt包围盒
// 返回: bool 是否已被原生表格覆盖
func (c *ooxPageCollector) inTableBounds(objID string, boundsPt gfxgo.Rect) bool {
	if len(c.tables) == 0 {
		return false
	}
	key := editorResourceID(objID)
	for i := range c.tables {
		if (key != "" && c.tables[i].objectIDs[key]) || ooxRectContainsRect(c.tables[i].framePt, boundsPt, 2.0) {
			if c.tables[i].order < 0 {
				c.order++
				c.tables[i].order = c.order
			}
			return true
		}
	}
	return false
}

// collectTextObject 提取OFD TextObject的原文、位置、裁剪、旋转角、字体样式、颜色与外链
// 入参: obj 文本对象, state 继承状态
func (c *ooxPageCollector) collectTextObject(obj TextObject, state RenderState) {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return
	}
	text := obj.Text()
	if text == "" {
		return
	}
	box, err := ParseBox(obj.Boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return
	}
	local := NewMatrix(obj.CTM)
	_, linear := renderObjectMatrix(obj.Boundary, local, state)
	origin, _ := renderObjectMatrix(obj.Boundary, IdentityMatrix(), state)
	pageRectMM := origin.TransformBox(Box{W: box.W, H: box.H})
	boundsPt := gfxgo.RectXYWH((pageRectMM.X-c.pageBox.X)*ooxPtPerMM, (pageRectMM.Y-c.pageBox.Y)*ooxPtPerMM, pageRectMM.W*ooxPtPerMM, pageRectMM.H*ooxPtPerMM)
	if clipPt, hasClip, emptyClip := c.effectiveClipRectPt(state, obj.Clips, obj.Boundary, local); emptyClip {
		return
	} else if hasClip {
		inter := boundsPt.Intersect(clipPt)
		if inter.Empty() || inter.Width()*inter.Height() < boundsPt.Width()*boundsPt.Height()*0.05 {
			return
		}
		boundsPt = inter
	}
	if c.inTableBounds(obj.ID, boundsPt) {
		return
	}
	sizeMM := obj.Size
	if !finite(sizeMM) || sizeMM <= 0 {
		sizeMM = 3.5
	}
	scaleY := linear.YScale()
	if !finite(scaleY) || scaleY <= 0 {
		scaleY = 1.0
	}
	fontSizePt := sizeMM * scaleY * ooxPtPerMM
	rotDeg := math.Atan2(linear.b, linear.a) * 180.0 / math.Pi
	if math.Abs(rotDeg) < 0.05 {
		rotDeg = 0
	}
	family := "Microsoft YaHei"
	bold := obj.Weight >= 600
	italic := obj.Italic
	if fd := c.renderer.fontDefinition(obj.Font); fd != nil {
		if fd.FamilyName != "" {
			family = fd.FamilyName
		} else if fd.FontName != "" {
			family = fd.FontName
		}
		bold = bold || fd.Bold
		italic = italic || fd.Italic
	}
	lowFam := strings.ToLower(family)
	if !bold && (strings.Contains(lowFam, "bold") || strings.Contains(lowFam, "heavy") || strings.Contains(family, "粗")) {
		bold = true
	}
	if !italic && (strings.Contains(lowFam, "italic") || strings.Contains(lowFam, "oblique")) {
		italic = true
	}
	style := c.resolveStyle(obj.pathStyle(), state.Defaults, linear)
	clr := gfxgo.Black
	if style.fill != nil {
		if paint, pErr := c.renderer.ResolvePaint(style.fill); pErr == nil && paint.Kind == PaintSolid && paint.Color.A > 0 {
			clr = ooxRGBAtoGFX(paint.Color)
		}
	}
	c.order++
	c.texts = append(c.texts, ooxExtractedText{
		text:       text,
		bounds:     boundsPt,
		fontFamily: family,
		fontSize:   fontSizePt,
		bold:       bold,
		italic:     italic,
		rotation:   rotDeg,
		color:      clr,
		linkURI:    c.matchLinkURI(obj.Actions, boundsPt),
		order:      c.order,
	})
}

// collectPathObject 提取OFD PathObject的完整矢量路径或预设几何、裁剪、填充画刷与描边样式
// 入参: obj 路径对象, state 继承状态
func (c *ooxPageCollector) collectPathObject(obj PathObject, state RenderState) {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return
	}
	shouldFill := obj.Fill != nil && *obj.Fill
	shouldStroke := obj.Stroke == nil || *obj.Stroke
	if !shouldFill && !shouldStroke {
		return
	}
	gp, err := ParseGeometryPath(obj.AbbreviatedData)
	if err != nil || len(gp) == 0 {
		return
	}
	local := NewMatrix(obj.CTM)
	matrix, linear := renderObjectMatrix(obj.Boundary, local, state)
	toPt := Matrix{a: ooxPtPerMM, d: ooxPtPerMM, e: -c.pageBox.X * ooxPtPerMM, f: -c.pageBox.Y * ooxPtPerMM}
	pagePtMat := toPt.Multiply(matrix)
	geom, gErr := c.renderer.Geometry()
	if gErr != nil {
		return
	}
	ptPath, tErr := geom.Transform(gp, pagePtMat)
	if tErr != nil || len(ptPath) == 0 {
		return
	}
	preset, custom, isLine, p0, p1, rotDeg, cornerRatio, fullPath, boundsPt, ok := ooxClassifyPath(ptPath)
	if !ok {
		return
	}
	if clipPt, hasClip, emptyClip := c.effectiveClipRectPt(state, obj.Clips, obj.Boundary, local); emptyClip {
		return
	} else if hasClip {
		if boundsPt.Max.X < clipPt.Min.X-0.5 || boundsPt.Min.X > clipPt.Max.X+0.5 || boundsPt.Max.Y < clipPt.Min.Y-0.5 || boundsPt.Min.Y > clipPt.Max.Y+0.5 {
			return
		}
		if !custom && !isLine && preset == "rect" && math.Abs(rotDeg) < 0.05 {
			inter := boundsPt.Intersect(clipPt)
			if inter.Empty() {
				return
			}
			boundsPt = inter
		}
	}
	if c.inTableBounds(obj.ID, boundsPt) {
		return
	}
	style := c.resolveStyle(obj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(obj.Boundary, IdentityMatrix(), state)
	shading = TranslationMatrix(-c.pageBox.X, -c.pageBox.Y).Multiply(shading)
	var fillPaint *ooxgo.ScenePaint
	if shouldFill && style.fill != nil {
		if fp, fErr := c.renderer.ResolvePaint(style.fill); fErr == nil {
			fillPaint = ooxResolvePaintToScene(fp, shading)
		}
	}
	var stroke *ooxgo.SceneStroke
	if shouldStroke {
		sp := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(obj.Alpha)}}
		if style.stroke != nil {
			if resolved, sErr := c.renderer.ResolvePaint(style.stroke); sErr == nil {
				sp = resolved
			}
		}
		if scPaint := ooxResolvePaintToScene(sp, shading); scPaint != nil {
			var dashes []float64
			for _, d := range style.options.Dashes {
				dashes = append(dashes, d*ooxPtPerMM)
			}
			stroke = &ooxgo.SceneStroke{
				Paint:      *scPaint,
				Width:      max(style.options.Width*ooxPtPerMM, 0.25),
				Cap:        ooxMapOFDCap(style.options.Cap),
				Join:       ooxMapOFDJoin(style.options.Join),
				MiterLimit: style.options.MiterLimit,
				Dash:       dashes,
				DashOffset: style.options.DashOffset * ooxPtPerMM,
			}
		}
	}
	if fillPaint == nil && stroke == nil {
		return
	}
	c.order++
	c.paths = append(c.paths, ooxExtractedPath{
		bounds:      boundsPt,
		preset:      preset,
		path:        fullPath,
		custom:      custom,
		isLine:      isLine,
		p0:          p0,
		p1:          p1,
		rotation:    rotDeg,
		cornerRatio: cornerRatio,
		fill:        fillPaint,
		stroke:      stroke,
		order:       c.order,
	})
}

// collectImageObject 提取OFD ImageObject的位图字节、精确分解旋转翻转与裁剪区及外链
// 入参: obj 图像对象, state 继承状态
func (c *ooxPageCollector) collectImageObject(obj ImageObject, state RenderState) {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return
	}
	box, err := ParseBox(obj.Boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return
	}
	local := NewMatrix(obj.CTM)
	if obj.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(obj.Boundary, local, state)
	boundsPt, rotDeg, flipH, flipV := ooxDecomposeImageMatrix(matrix, c.pageBox)
	if boundsPt.Width() < 0.5 || boundsPt.Height() < 0.5 {
		return
	}
	var crop gfxgo.Rect
	if clipPt, hasClip, emptyClip := c.effectiveClipRectPt(state, obj.Clips, obj.Boundary, local); emptyClip {
		return
	} else if hasClip {
		inter := boundsPt.Intersect(clipPt)
		if inter.Empty() {
			return
		}
		if math.Abs(rotDeg) < 0.05 && !flipH && !flipV && (inter.Min.X > boundsPt.Min.X+0.25 || inter.Min.Y > boundsPt.Min.Y+0.25 || inter.Max.X < boundsPt.Max.X-0.25 || inter.Max.Y < boundsPt.Max.Y-0.25) {
			crop = gfxgo.Rect{
				Min: gfxgo.Pt((inter.Min.X-boundsPt.Min.X)/boundsPt.Width(), (inter.Min.Y-boundsPt.Min.Y)/boundsPt.Height()),
				Max: gfxgo.Pt((inter.Max.X-boundsPt.Min.X)/boundsPt.Width(), (inter.Max.Y-boundsPt.Min.Y)/boundsPt.Height()),
			}
			boundsPt = inter
		}
	}
	if c.inTableBounds(obj.ID, boundsPt) {
		return
	}
	data, format, ok := c.extractImageBytes(obj)
	if !ok || len(data) == 0 {
		return
	}
	c.order++
	c.images = append(c.images, ooxExtractedImage{
		bounds:   boundsPt,
		rotation: rotDeg,
		flipH:    flipH,
		flipV:    flipV,
		crop:     crop,
		data:     data,
		format:   format,
		linkURI:  c.matchLinkURI(obj.Actions, boundsPt),
		order:    c.order,
	})
}

// extractImageBytes 从OFD图像对象零损直取PNG/JPEG字节或编码为无损PNG
// 入参: obj 图像对象
// 返回: []byte 图像字节, string 格式名, bool 是否成功
func (c *ooxPageCollector) extractImageBytes(obj ImageObject) ([]byte, string, bool) {
	img, _, _, err := c.renderer.imageObjectWithEffects(obj, obj.Alpha)
	if err != nil || img == nil {
		return nil, "", false
	}
	if encoded, ok := img.(*EncodedImage); ok && encoded.inner != nil && !encoded.inner.NeedsColorTransform() && (obj.Alpha == nil || *obj.Alpha >= 255) && obj.ImageMask == "" {
		raw := encoded.Bytes()
		if baseimage.IsPNG(raw) {
			return slices.Clone(raw), "png", true
		}
		if baseimage.IsJPEG(raw) {
			return slices.Clone(raw), "jpeg", true
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, "", false
	}
	return buf.Bytes(), "png", true
}

// ooxWriteOptions 组装OOXML写出选项，自动附带文档属性与可选Agile AES-256加密配置
// 入参: props 文档元数据属性
// 返回: []ooxgo.WriteOption 写出选项切片
func (r *Renderer) ooxWriteOptions(props ooxgo.DocProperties) []ooxgo.WriteOption {
	opts := []ooxgo.WriteOption{ooxgo.WithProperties(props)}
	if r != nil && len(r.outputPassword) > 0 {
		opts = append(opts, ooxgo.WithEncryption(ooxgo.EncryptionOptions{Password: r.outputPassword}))
	}
	return opts
}

// renderMultiPagePPTXContext 将当前OFD文档所选页面1:1导出为可编辑多页PPTX演示文稿
// 入参: ctx 取消Context, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPagePPTXContext(ctx context.Context, writer io.Writer, indices ...int) error {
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
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return err
	}
	return r.renderMultiPagePPTXPagesContext(ctx, pages, writer)
}

// renderMultiPagePPTXPagesContext 将已按目标顺序收集的OFD页面1:1导出为可编辑多页PPTX演示文稿
// 入参: ctx 取消Context, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPagePPTXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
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
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	pres := ooxgo.NewPresentation()
	pres.Properties = ooxDocProperties(r)
	slideW := max(pages[0].Box.W*ooxPtPerMM, 72.0)
	slideH := max(pages[0].Box.H*ooxPtPerMM, 72.0)
	pres.SetSize(slideW, slideH)
	for i, page := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		content, rErr := page.ReadContent(ctx, r.reader)
		if rErr != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, rErr)
		}
		ep, eErr := ooxExtractPage(ctx, r, content, page.Box, tablesByPage[editorResourceID(content.ID)])
		if eErr != nil {
			return fmt.Errorf("failed to extract page %d: %w", i+1, eErr)
		}
		slide := pres.AddSlide()
		slide.Name = fmt.Sprintf("Slide %d", i+1)
		ooxBuildPPTXSlide(slide, ep, slideW, slideH)
		if err := r.exportProgress(i+1, len(pages)); err != nil {
			return err
		}
	}
	writeOpts := r.ooxWriteOptions(pres.Properties)
	if len(options) > 0 {
		writeOpts = append(writeOpts, options...)
	}
	_, err := pres.WriteTo(writer, writeOpts...)
	return err
}

// renderMultiPageXLSXContext 将当前OFD文档所选页面导出为结构化XLSX工作簿（优先电子发票明细，其次OFDGo.Table与文本网格）
// 入参: ctx 取消Context, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageXLSXContext(ctx context.Context, writer io.Writer, indices ...int) error {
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
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return err
	}
	return r.renderMultiPageXLSXPagesContext(ctx, pages, writer)
}

// renderMultiPageXLSXPagesContext 将已按目标顺序收集的OFD页面导出为结构化XLSX工作簿
// 入参: ctx 取消Context, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageXLSXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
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
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	wb := ooxgo.NewWorkbook()
	wb.Properties = ooxDocProperties(r)
	if r.reader != nil && r.reader.HasInvoiceCandidates() {
		if invReport, invErr := r.reader.InvoicesContext(ctx); invErr == nil && len(invReport.Invoices) > 0 {
			ooxWriteInvoiceSheet(wb, invReport.Invoices)
		} else if ooxContextError(ctx, invErr) {
			return invErr
		}
	}
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	for i, page := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		content, rErr := page.ReadContent(ctx, r.reader)
		if rErr != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, rErr)
		}
		pageTables := tablesByPage[editorResourceID(content.ID)]
		ep, eErr := ooxExtractPage(ctx, r, content, page.Box, pageTables)
		if eErr != nil {
			return fmt.Errorf("failed to extract page %d: %w", i+1, eErr)
		}
		ooxDetectGridTables(ep)
		lines := ooxClusterTextLines(ep.texts)
		if len(ep.tables) > 0 || len(lines) > 0 || len(ep.images) > 0 || len(wb.Sheets) == 0 {
			sh := wb.AddSheet(fmt.Sprintf("第%d页", i+1))
			sh.PageSetup.Landscape = ep.width > ep.height
			sh.PageSetup.PaperWidth = ep.width
			sh.PageSetup.PaperHeight = ep.height
			sh.PageSetup.FitToPage = true
			sh.PageSetup.FitToWidth = 1
			sh.PageSetup.FitToHeight = 0
			sh.PageSetup.PrintGridLines = true
			row := 0
			for ti, et := range ep.tables {
				if ti > 0 {
					row++
				}
				row = ooxWriteTableToSheet(sh, et, row)
			}
			if len(lines) > 0 {
				if row > 0 {
					row++
				}
				row = ooxWriteLinesToSheet(sh, lines, row)
			}
			ooxWriteImagesToSheet(sh, ep, row)
		}
		if err := r.exportProgress(i+1, len(pages)); err != nil {
			return err
		}
	}
	writeOpts := r.ooxWriteOptions(wb.Properties)
	if len(options) > 0 {
		writeOpts = append(writeOpts, options...)
	}
	_, err := wb.WriteTo(writer, writeOpts...)
	return err
}

// renderMultiPageDOCXContext 将当前OFD文档所选页面流式重组为原生可编辑DOCX文档
// 入参: ctx 取消Context, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageDOCXContext(ctx context.Context, writer io.Writer, indices ...int) error {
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
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return err
	}
	return r.renderMultiPageDOCXPagesContext(ctx, pages, writer)
}

// renderMultiPageDOCXPagesContext 将已按目标顺序收集的OFD页面流式重组为原生可编辑DOCX文档
// 入参: ctx 取消Context, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageDOCXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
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
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	extracted := make([]*ooxExtractedPage, 0, len(pages))
	for i, page := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		content, rErr := page.ReadContent(ctx, r.reader)
		if rErr != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, rErr)
		}
		ep, eErr := ooxExtractPage(ctx, r, content, page.Box, tablesByPage[editorResourceID(content.ID)])
		if eErr != nil {
			return fmt.Errorf("failed to extract page %d: %w", i+1, eErr)
		}
		ooxDetectGridTables(ep)
		extracted = append(extracted, ep)
		if err := r.exportProgress(i+1, len(pages)); err != nil {
			return err
		}
	}
	outlineLevels := make(map[string]int)
	if r.reader != nil {
		if outlines, oErr := r.reader.Outlines(); oErr == nil && len(outlines) > 0 {
			ooxCollectOutlineLevels(outlines, 1, outlineLevels)
		}
	}
	bodySize := ooxInferBodyFontSize(extracted)
	doc := ooxgo.NewWordDocument()
	doc.Properties = ooxDocProperties(r)
	ooxBuildDOCXSection(doc, extracted, bodySize, outlineLevels)
	writeOpts := r.ooxWriteOptions(doc.Properties)
	if len(options) > 0 {
		writeOpts = append(writeOpts, options...)
	}
	_, err := doc.WriteTo(writer, writeOpts...)
	return err
}
