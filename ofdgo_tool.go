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
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	"github.com/xiaoqidun/jbig2"
	"github.com/xiaoqidun/jxlgo"
	"github.com/xiaoqidun/jxrgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
	"github.com/xiaoqidun/xpsgo"
	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

// 扩展图像格式标识常量，与文档格式标识共同构成拼拆全格式集合
const (
	// FormatGIF 表示GIF图像格式
	FormatGIF = "gif"
	// FormatWebP 表示WebP图像格式（仅支持解码输入）
	FormatWebP = "webp"
	// FormatBMP 表示BMP位图格式
	FormatBMP = "bmp"
	// FormatTIFF 表示单页或多页TIFF图像格式
	FormatTIFF = "tiff"
	// FormatJB2 表示JBIG2(.jb2)黑白二值图像格式
	FormatJB2 = "jb2"
	// FormatJP2 表示JPEG 2000图像格式
	FormatJP2 = "jp2"
	// FormatJXL 表示JPEG XL图像格式
	FormatJXL = "jxl"
	// FormatJXR 表示JPEG XR图像格式
	FormatJXR = "jxr"
)

// 纸张规格预设常量，与新建文档规范保持一致
const (
	// PaperKeep 表示保持原页或原图物理尺寸
	PaperKeep PaperPreset = "keep"
	// PaperImage 表示按图像自身尺寸随图适配
	PaperImage PaperPreset = "image"
	// PaperA4 表示标准A4纸张(210x297mm)
	PaperA4 PaperPreset = "a4"
	// PaperA3 表示标准A3纸张(297x420mm)
	PaperA3 PaperPreset = "a3"
	// PaperA5 表示标准A5纸张(148x210mm)
	PaperA5 PaperPreset = "a5"
	// PaperCustom 表示自定义毫米宽高纸张
	PaperCustom PaperPreset = "custom"
)

// 纸张方向常量
const (
	// PaperDirectionAuto 表示按每页或每图宽高自动匹配横竖方向
	PaperDirectionAuto PaperDirection = "auto"
	// PaperDirectionPortrait 表示固定竖向纸张
	PaperDirectionPortrait PaperDirection = "portrait"
	// PaperDirectionLandscape 表示固定横向纸张
	PaperDirectionLandscape PaperDirection = "landscape"
)

// 图像输出色彩处理模式常量
const (
	// ImageColorOriginal 保持原色输出
	ImageColorOriginal ImageColorMode = "color"
	// ImageColorGray 转为灰度图像输出
	ImageColorGray ImageColorMode = "gray"
	// ImageColorMono 转为黑白二值图像输出
	ImageColorMono ImageColorMode = "mono"
	// ImageColorTransparent 保留或透明化纯白页面底色输出
	ImageColorTransparent ImageColorMode = "alpha"
)

// 合并文档结构模式常量
const (
	// MergeStructureSingle 将全部来源页面融合为单个连续文档
	MergeStructureSingle MergeStructure = "single"
	// MergeStructureMulti 将OFD源按原生多文档结构并入同一包以保留各自签章
	MergeStructureMulti MergeStructure = "multi"
)

// 合并目录生成策略常量
const (
	// MergeOutlineFilename 按各源文件名自动生成一级目录节点
	MergeOutlineFilename MergeOutlineMode = "filename"
	// MergeOutlineKeep 保留并按页偏移汇总各源文档原有目录树
	MergeOutlineKeep MergeOutlineMode = "keep"
	// MergeOutlineNone 不生成目录
	MergeOutlineNone MergeOutlineMode = "none"
)

// 拆分策略常量
const (
	// SplitModeRanges 按自定义页码分段或可视化切刀点拆分
	SplitModeRanges SplitMode = "ranges"
	// SplitModePages 按固定每份页数拆分
	SplitModePages SplitMode = "pages"
	// SplitModeParts 按均匀目标份数拆分
	SplitModeParts SplitMode = "parts"
	// SplitModeOutline 按指定层级书签目录拆分并按章节标题命名
	SplitModeOutline SplitMode = "outline"
	// SplitModeSize 按单份体积字节上限自动拆分
	SplitModeSize SplitMode = "size"
	// SplitModeParity 按奇数页与偶数页拆分为两卷
	SplitModeParity SplitMode = "parity"
	// SplitModeTile 按单页幅面（双联中切、长图切纸、宫格切图）拆分
	SplitModeTile SplitMode = "tile"
	// SplitModeDocs 按多文档OFD或XPS包内子文档拆分为独立单文档
	SplitModeDocs SplitMode = "docs"
)

// 按幅面切分预设常量
const (
	// SplitTile2x1 左右二等分双联中切
	SplitTile2x1 SplitTilePreset = "2x1"
	// SplitTile1x2 上下二等分切分
	SplitTile1x2 SplitTilePreset = "1x2"
	// SplitTile2x2 四宫格2x2切分
	SplitTile2x2 SplitTilePreset = "2x2"
	// SplitTile3x3 九宫格3x3切分
	SplitTile3x3 SplitTilePreset = "3x3"
	// SplitTileA4 按A4纸张比例自动切分长页
	SplitTileA4 SplitTilePreset = "a4"
	// SplitTileA3 按A3纸张比例自动切分长页
	SplitTileA3 SplitTilePreset = "a3"
)

// 拼图排布方向常量
const (
	// StitchLayoutVertical 竖向拼接长图
	StitchLayoutVertical StitchLayout = "vertical"
	// StitchLayoutHorizontal 横向拼接长图
	StitchLayoutHorizontal StitchLayout = "horizontal"
	// StitchLayoutGrid 宫格或N-Up拼版
	StitchLayoutGrid StitchLayout = "grid"
)

// 长图拼接尺寸基准模式常量
const (
	// StitchSizeFirst 按首项尺寸对齐长图基准边
	StitchSizeFirst StitchLongSizeMode = "first"
	// StitchSizeMax 按全部素材最大边对齐
	StitchSizeMax StitchLongSizeMode = "max"
	// StitchSizeMin 按全部素材最小边对齐
	StitchSizeMin StitchLongSizeMode = "min"
	// StitchSizeCustom 按自定义像素值对齐
	StitchSizeCustom StitchLongSizeMode = "custom"
)

// 长图拼接对齐方式常量
const (
	// StitchAlignStart 靠前对齐
	StitchAlignStart StitchAlign = "start"
	// StitchAlignCenter 居中对齐
	StitchAlignCenter StitchAlign = "center"
	// StitchAlignEnd 靠后对齐
	StitchAlignEnd StitchAlign = "end"
)

// 宫格拼版图像缩放策略常量
const (
	// StitchScaleContain 等比完整适应单元格不裁边
	StitchScaleContain StitchScaleMode = "contain"
	// StitchScaleCover 等比居中铺满单元格
	StitchScaleCover StitchScaleMode = "cover"
)

// 宫格拼版裁切线样式常量
const (
	// StitchCutNone 不绘制裁切线
	StitchCutNone StitchCutLine = "none"
	// StitchCutDashed 绘制中缝虚线裁切线
	StitchCutDashed StitchCutLine = "dashed"
	// StitchCutBorder 绘制每个单元格细边框
	StitchCutBorder StitchCutLine = "border"
)

// 拼图与拼版分页模式常量
const (
	// StitchPagingAuto 超出单页网格容量时自动多页续排或超长分段
	StitchPagingAuto StitchPaging = "auto"
	// StitchPagingSingle 全部素材强制排入单张输出
	StitchPagingSingle StitchPaging = "single"
)

// 图像提取模式常量
const (
	// ImageExtractEmbedded 从文档内无损抽离内嵌原始图片资源
	ImageExtractEmbedded ImageExtractMode = "embedded"
	// ImageExtractPages 将文档页面、多页图像或专业图像按指定格式与色彩模式批量出图
	ImageExtractPages ImageExtractMode = "pages"
)

// errStopToolPDFWalk 用于在PDF页面树遍历命中最大目标页后立即早停
var errStopToolPDFWalk = errors.New("stop tool pdf page walk")

// errSplitLimitExceeded 在按字节上限拆分探测写出超限时立即哨兵早停
var errSplitLimitExceeded = errors.New("split max bytes limit exceeded")

// PaperPreset 纸张规格预设
type PaperPreset string

// PaperDirection 纸张方向策略
type PaperDirection string

// ImageColorMode 图像输出色彩模式
type ImageColorMode string

// MergeStructure 合并文档结构模式
type MergeStructure string

// MergeOutlineMode 合并目录生成策略
type MergeOutlineMode string

// SplitMode 文档与图像拆分模式
type SplitMode string

// SplitTilePreset 按幅面切分预设
type SplitTilePreset string

// StitchLayout 拼图与拼版布局方向
type StitchLayout string

// StitchLongSizeMode 长图拼接横截面基准模式
type StitchLongSizeMode string

// StitchAlign 长图拼接对齐方式
type StitchAlign string

// StitchScaleMode 宫格单元格缩放模式
type StitchScaleMode string

// StitchCutLine 宫格裁切线样式
type StitchCutLine string

// StitchPaging 拼图与拼版分页模式
type StitchPaging string

// ImageExtractMode 图像提取与出图模式
type ImageExtractMode string

// PaperOptions 配置拼拆合并与拼版的纸张规格、方向、边距与毫米宽高
// Preset支持keep/image/a4/a3/a5/custom，Direction支持auto/portrait/landscape
// Width、Height与Margin单位均为毫米，DPI为空时默认按96计算图像默认物理尺寸
type PaperOptions struct {
	Preset    PaperPreset
	Direction PaperDirection
	Width     float64
	Height    float64
	Margin    float64
	DPI       float64
}

// ProbeOptions 配置源文档或图像元信息探测时的解密与兼容参数
type ProbeOptions struct {
	InputFormat   string
	Credentials   *Credentials
	PasswordUTF8  bool
	DocumentIndex int
	Compatibility CompatibilityOptions
	Runtime       *Runtime
	ReaderOptions []ReaderOption
	OOXImport     OOXImportOptions
}

// OutlineNode 描述源文档探测到的扁平或树形目录节点
type OutlineNode struct {
	Title    string        `json:"title"`
	Page     int           `json:"page"`
	Level    int           `json:"level"`
	Children []OutlineNode `json:"children,omitempty"`
}

// PageSizeInfo 描述单个页面的物理宽高（毫米）与可选像素尺寸
type PageSizeInfo struct {
	WidthMM     float64 `json:"widthMM"`
	HeightMM    float64 `json:"heightMM"`
	PixelWidth  int     `json:"pixelWidth,omitempty"`
	PixelHeight int     `json:"pixelHeight,omitempty"`
}

// SourceInfo 汇总拼拆源文件的格式、总页数、子文档数、字节大小、目录树与逐页尺寸
type SourceInfo struct {
	Format        string         `json:"format"`
	IsImage       bool           `json:"isImage"`
	Pages         int            `json:"pages"`
	DocumentCount int            `json:"documentCount"`
	Bytes         int64          `json:"bytes"`
	Encrypted     bool           `json:"encrypted"`
	PageSizes     []PageSizeInfo `json:"pageSizes,omitempty"`
	Outlines      []OutlineNode  `json:"outlines,omitempty"`
}

// ThumbnailOptions 配置按需缩略图渲染的最大边长（像素，默认200）与源文档读取参数
type ThumbnailOptions struct {
	MaxSide         int
	InputFormat     string
	Credentials     *Credentials
	PasswordUTF8    bool
	DocumentIndex   int
	Compatibility   CompatibilityOptions
	Runtime         *Runtime
	ReaderOptions   []ReaderOption
	RendererOptions []RendererOption
	OOXImport       OOXImportOptions
}

// imageEncodeOptions 配置单帧或多页图像编码的目标格式、无损模式、质量、色彩模式与物理DPI
type imageEncodeOptions struct {
	Format    string
	Lossless  bool
	Quality   int
	ColorMode ImageColorMode
	DPI       float64
}

// decodedToolImage 保存已方向校正的像素图像、物理尺寸与来源格式
type decodedToolImage struct {
	image      image.Image
	format     string
	rawData    []byte
	xdpi       float64
	ydpi       float64
	oriented   bool
	singlePage bool
}

// MergeItem 描述拼拆合并队列中的单个文档或图像输入项
type MergeItem struct {
	Name          string
	Input         *Input
	InputFormat   string
	Credentials   *Credentials
	PasswordUTF8  bool
	DocumentIndex int
	Pages         []int
	PageRange     string
	Rotate        int
}

// MergePageSpec 描述显式页面编排序列中的单个输出页，Blank为true时插入空白隔页
type MergePageSpec struct {
	ItemIndex int
	PageIndex int
	Rotate    int
	Blank     bool
	WidthMM   float64
	HeightMM  float64
}

// MergeOptions 配置全格式文档与图像合并的编排、纸张（Paper.Margin单位毫米）、目录、页码、压缩、字体与输出选项，DPI默认150
type MergeOptions struct {
	OutputFormat          string
	Structure             MergeStructure
	OutlineMode           MergeOutlineMode
	Paper                 PaperOptions
	PadEvenPages          bool
	ContinuousPageNumbers bool
	PagePlan              []MergePageSpec
	Compression           CompressionOptions
	FontMode              FontMode
	OutputPassword        []byte
	AllowDecrypted        bool
	DPI                   float64
	Strict                bool
	SkipHiddenSlides      bool
	Compatibility         CompatibilityOptions
	OOXImport             OOXImportOptions
	Runtime               *Runtime
	Backends              *RenderBackends
	ReaderOptions         []ReaderOption
	RendererOptions       []RendererOption
	OnProgress            func(ConvertProgress) error
}

// MergeReport 汇总拼拆合并后的格式、总页数、总文档数、写出字节数、警告及字体变更
type MergeReport struct {
	OutputFormat string       `json:"outputFormat"`
	Pages        int          `json:"pages"`
	Documents    int          `json:"documents"`
	Bytes        int64        `json:"bytes"`
	Warnings     []Diagnostic `json:"warnings,omitempty"`
	FontChanges  []FontChange `json:"fontChanges,omitempty"`
}

// preparedMergeSource 缓存合并阶段已归一化的单个输入来源（图像帧或OFD中间字节快照）
type preparedMergeSource struct {
	name        string
	format      string
	isImage     bool
	frames      []decodedToolImage
	ofdBytes    []byte
	ofdInput    *Input
	ofdReader   *Reader
	ofdRenderer *Renderer
	pageRemap   map[int]int
	outlines    []OutlineNode
	pageCount   int
}

// SplitPlan 描述预算阶段生成的单个输出分卷计划
type SplitPlan struct {
	Index          int    `json:"index"`
	Name           string `json:"name"`
	Title          string `json:"title,omitempty"`
	Pages          []int  `json:"pages,omitempty"`
	RangeText      string `json:"rangeText,omitempty"`
	DocumentIndex  int    `json:"documentIndex,omitempty"`
	EstimatedBytes int64  `json:"estimatedBytes"`
	TileRow        int    `json:"tileRow,omitempty"`
	TileCol        int    `json:"tileCol,omitempty"`
	TileRows       int    `json:"tileRows,omitempty"`
	TileCols       int    `json:"tileCols,omitempty"`
}

// SplitPartInfo 描述实际写出回调交付的单个分卷元信息
type SplitPartInfo struct {
	Index     int    `json:"index"`
	Name      string `json:"name"`
	Title     string `json:"title,omitempty"`
	Extension string `json:"extension"`
	MIME      string `json:"mime"`
	Pages     []int  `json:"pages,omitempty"`
	RangeText string `json:"rangeText,omitempty"`
	Bytes     int64  `json:"bytes"`
}

// SplitOptions 配置文档与图像8模式拆分的策略、命名模板、压缩与输出方式；PartOutput非nil时须将Split的output传nil，DPI默认150
type SplitOptions struct {
	Mode            SplitMode
	Name            string
	InputFormat     string
	OutputFormat    string
	RangeExpr       string
	Ranges          []string
	Groups          [][]int
	PageCount       int
	PartCount       int
	OutlineLevel    int
	MaxBytes        int64
	TilePreset      SplitTilePreset
	TileCols        int
	TileRows        int
	NamingPattern   string
	DPI             float64
	Quality         int
	Compression     CompressionOptions
	Credentials     *Credentials
	PasswordUTF8    bool
	OutputPassword  []byte
	KeepPassword    bool
	AllowDecrypted  bool
	DocumentIndex   int
	Compatibility   CompatibilityOptions
	OOXImport       OOXImportOptions
	Runtime         *Runtime
	Backends        *RenderBackends
	ReaderOptions   []ReaderOption
	RendererOptions []RendererOption
	PartOutput      func(part SplitPartInfo, export func(io.Writer) error) error
	OnProgress      func(ConvertProgress) error
}

// SplitReport 汇总拆分后的总分卷数、总字节数、分卷清单与诊断提示
type SplitReport struct {
	InputFormat  string          `json:"inputFormat"`
	OutputFormat string          `json:"outputFormat"`
	Parts        []SplitPartInfo `json:"parts,omitempty"`
	TotalBytes   int64           `json:"totalBytes"`
	Warnings     []Diagnostic    `json:"warnings,omitempty"`
}

// splitOutlineAnchor 保存目录拆章时解析出的零基起始页与章节标题
type splitOutlineAnchor struct {
	page  int
	title string
}

// StitchItem 描述拼图或拼版队列中的单个图像或文档输入项
type StitchItem struct {
	Name          string
	Input         *Input
	InputFormat   string
	Credentials   *Credentials
	PasswordUTF8  bool
	DocumentIndex int
	Pages         []int
	PageRange     string
	Rotate        int
}

// StitchPartInfo 描述多段拼图输出时的单段文件信息
type StitchPartInfo struct {
	Index     int    `json:"index"`
	Name      string `json:"name"`
	Extension string `json:"extension"`
	MIME      string `json:"mime"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
}

// StitchOptions 配置长图拼接与多页合一宫格拼版的几何、纸张与输出选项；Gap/Margin/LongTargetPx/MaxSegmentPx单位为像素，Paper.Margin单位为毫米，DPI默认300，PartOutput非nil时须将Stitch的output传nil
type StitchOptions struct {
	Name            string
	Layout          StitchLayout
	OutputFormat    string
	Columns         int
	Rows            int
	LongSizeMode    StitchLongSizeMode
	LongTargetPx    int
	MaxSegmentPx    int
	Gap             int
	Margin          int
	Background      string
	Align           StitchAlign
	ScaleMode       StitchScaleMode
	CutLine         StitchCutLine
	Paging          StitchPaging
	Paper           PaperOptions
	DPI             float64
	Quality         int
	Compression     CompressionOptions
	OutputPassword  []byte
	AllowDecrypted  bool
	Compatibility   CompatibilityOptions
	OOXImport       OOXImportOptions
	Runtime         *Runtime
	Backends        *RenderBackends
	ReaderOptions   []ReaderOption
	RendererOptions []RendererOption
	PartOutput      func(part StitchPartInfo, export func(io.Writer) error) error
	OnProgress      func(ConvertProgress) error
}

// StitchReport 汇总拼图或拼版生成的格式、页数、输出尺寸与字节数
type StitchReport struct {
	OutputFormat string           `json:"outputFormat"`
	Pages        int              `json:"pages"`
	Width        int              `json:"width"`
	Height       int              `json:"height"`
	Bytes        int64            `json:"bytes"`
	Parts        []StitchPartInfo `json:"parts,omitempty"`
}

// ImageInspectOptions 配置扫描文档内嵌原始图像资源的去重、最小像素宽高过滤与预览缩略图选项（ThumbMaxSide单位像素）
type ImageInspectOptions struct {
	InputFormat   string
	Credentials   *Credentials
	PasswordUTF8  bool
	DocumentIndex int
	PageRange     string
	Pages         []int
	Deduplicate   bool
	MinWidth      int
	MinHeight     int
	IncludeThumb  bool
	ThumbMaxSide  int
	Compatibility CompatibilityOptions
	Runtime       *Runtime
	ReaderOptions []ReaderOption
}

// EmbeddedImageInfo 描述从文档中扫描到的单个内嵌原始图像资源详情
type EmbeddedImageInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Format       string `json:"format"`
	MIME         string `json:"mime"`
	Extension    string `json:"extension"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Bytes        int64  `json:"bytes"`
	SHA256       string `json:"sha256"`
	Pages        []int  `json:"pages,omitempty"`
	Occurrences  int    `json:"occurrences"`
	ThumbnailPNG []byte `json:"thumbnailPNG,omitempty"`
}

// ExtractedImageInfo 描述实际写出回调交付的单张图像信息
type ExtractedImageInfo struct {
	Index     int    `json:"index"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Format    string `json:"format"`
	Extension string `json:"extension"`
	MIME      string `json:"mime"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
}

// ImageExtractOptions 配置无损原图提取或页面出图/图像转码参数；MinWidth/MinHeight单位像素，DPI默认300，ImageOutput非nil时须将ExtractImages的output传nil
type ImageExtractOptions struct {
	Mode            ImageExtractMode
	Name            string
	InputFormat     string
	OutputFormat    string
	NamingPattern   string
	PageRange       string
	Pages           []int
	SelectedIDs     []string
	Deduplicate     bool
	MinWidth        int
	MinHeight       int
	DPI             float64
	Quality         int
	ColorMode       ImageColorMode
	Credentials     *Credentials
	PasswordUTF8    bool
	AllowDecrypted  bool
	DocumentIndex   int
	Compatibility   CompatibilityOptions
	OOXImport       OOXImportOptions
	Runtime         *Runtime
	Backends        *RenderBackends
	ReaderOptions   []ReaderOption
	RendererOptions []RendererOption
	ImageOutput     func(info ExtractedImageInfo, export func(io.Writer) error) error
	OnProgress      func(ConvertProgress) error
}

// ImageExtractReport 汇总提取或出图的总张数、总字节数与各图像清单
type ImageExtractReport struct {
	Mode         ImageExtractMode     `json:"mode"`
	InputFormat  string               `json:"inputFormat"`
	OutputFormat string               `json:"outputFormat"`
	Images       []ExtractedImageInfo `json:"images,omitempty"`
	TotalBytes   int64                `json:"totalBytes"`
}

// embeddedImageEntry 在内部收集原始图像字节及元信息用于资产检视或写出
type embeddedImageEntry struct {
	info EmbeddedImageInfo
	data []byte
}

// splitLimitWriter 在累计写入超过limit字节时立即返回哨兵错误终止无效编码
type splitLimitWriter struct {
	buf      bytes.Buffer
	limit    int64
	exceeded bool
}

// stitchSourceMeta 保存单个拼图输入项的轻量探测元数据，避免全量像素驻留
type stitchSourceMeta struct {
	item    StitchItem
	format  string
	isImage bool
	pages   int
}

// stitchFrameRef 描述拼图队列中单帧素材的来源坐标、旋转角度与像素尺寸
type stitchFrameRef struct {
	itemIdx int
	pageIdx int
	rotate  int
	width   int
	height  int
}

// stitchFrameLoader 以单源活跃滑窗方式按需解码或渲染拼图单帧，切源立即释放内存
type stitchFrameLoader struct {
	sources     []stitchSourceMeta
	neededPages [][]int
	dpi         float64
	options     StitchOptions
	activeIdx   int
	imgRaw      []byte
	tiffLayouts []baseimage.TIFFLayout
	multiFrames []decodedToolImage
	ofdCleanup  func()
	ofdRemap    map[int]int
	ofdRenderer *Renderer
	pdfReader   *pdfgo.Reader
	pdfPages    map[int]*pdfgo.Page
}

// NormalizeFormat 规范化文档与图像格式名称别名，返回标准小写格式标识
// 入参: raw 原始格式名或扩展名
// 返回: string 标准化格式标识
func NormalizeFormat(raw string) string {
	s := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
	switch s {
	case "openxps":
		return FormatOXPS
	case "htm":
		return FormatHTML
	case "jpeg":
		return FormatJPG
	case "tif":
		return FormatTIFF
	case "jbig2", "gbig2":
		return FormatJB2
	case "j2k", "jpx", "j2c":
		return FormatJP2
	case "wdp", "hdp":
		return FormatJXR
	case "docm", "dotx", "dotm":
		return FormatDOCX
	case "xlsm", "xltx", "xltm":
		return FormatXLSX
	case "pptm", "potx", "potm", "ppsx", "ppsm":
		return FormatPPTX
	default:
		return s
	}
}

// isToolImageFormat 判断标准格式标识是否属于图像格式
// 入参: format 规范化格式标识
// 返回: bool 是否为图像格式
func isToolImageFormat(format string) bool {
	switch NormalizeFormat(format) {
	case FormatPNG, FormatJPG, FormatGIF, FormatWebP, FormatBMP, FormatTIFF, FormatJB2, FormatJP2, FormatJXL, FormatJXR, FormatSVG:
		return true
	default:
		return false
	}
}

// FormatExtension 返回格式对应的标准文件扩展名（不含前导点）
// 入参: format 规范化格式标识
// 返回: string 标准扩展名
func FormatExtension(format string) string {
	switch NormalizeFormat(format) {
	case FormatOFD:
		return "ofd"
	case FormatPDF:
		return "pdf"
	case FormatXPS:
		return "xps"
	case FormatOXPS:
		return "oxps"
	case FormatDOCX:
		return "docx"
	case FormatXLSX:
		return "xlsx"
	case FormatPPTX:
		return "pptx"
	case FormatHTML:
		return "html"
	case FormatTXT:
		return "txt"
	case FormatPNG:
		return "png"
	case FormatJPG:
		return "jpg"
	case FormatGIF:
		return "gif"
	case FormatWebP:
		return "webp"
	case FormatBMP:
		return "bmp"
	case FormatTIFF:
		return "tiff"
	case FormatJB2:
		return "jb2"
	case FormatJP2:
		return "jp2"
	case FormatJXL:
		return "jxl"
	case FormatJXR:
		return "jxr"
	case FormatSVG:
		return "svg"
	default:
		return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(format)), ".")
	}
}

// FormatMIME 返回格式对应的标准MIME类型
// 入参: format 规范化格式标识
// 返回: string MIME类型
func FormatMIME(format string) string {
	switch NormalizeFormat(format) {
	case FormatOFD:
		return "application/ofd"
	case FormatPDF:
		return "application/pdf"
	case FormatXPS:
		return "application/vnd.ms-xpsdocument"
	case FormatOXPS:
		return "application/oxps"
	case FormatDOCX:
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case FormatXLSX:
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case FormatPPTX:
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case FormatHTML:
		return "text/html"
	case FormatTXT:
		return "text/plain"
	case FormatPNG:
		return "image/png"
	case FormatJPG:
		return "image/jpeg"
	case FormatGIF:
		return "image/gif"
	case FormatWebP:
		return "image/webp"
	case FormatBMP:
		return "image/bmp"
	case FormatTIFF:
		return "image/tiff"
	case FormatJB2:
		return "image/jbig2"
	case FormatJP2:
		return "image/jp2"
	case FormatJXL:
		return "image/jxl"
	case FormatJXR:
		return "image/vnd.ms-photo"
	case FormatSVG:
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

// detectImageHeaderFormat 根据文件头魔数识别全部受支持的图像与SVG格式
// 入参: data 文件头或完整数据字节
// 返回: string 规范化图像格式标识, bool 是否匹配图像格式
func detectImageHeaderFormat(data []byte) (string, bool) {
	if baseimage.IsPNG(data) {
		return FormatPNG, true
	}
	if baseimage.IsJPEG(data) {
		return FormatJPG, true
	}
	if baseimage.IsTIFF(data) {
		return FormatTIFF, true
	}
	if baseimage.IsJXL(data) {
		return FormatJXL, true
	}
	if baseimage.IsJXR(data) {
		return FormatJXR, true
	}
	if baseimage.IsJ2K(data) {
		return FormatJP2, true
	}
	if baseimage.IsJBIG2(data) {
		return FormatJB2, true
	}
	if len(data) >= 6 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))) {
		return FormatGIF, true
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return FormatWebP, true
	}
	if len(data) >= 2 && data[0] == 'B' && data[1] == 'M' {
		return FormatBMP, true
	}
	if looksLikeSVG(data) {
		return FormatSVG, true
	}
	return "", false
}

// looksLikeSVG 快速判断字节切片开头是否为SVG矢量文档
// 入参: data 文件头字节
// 返回: bool 是否为SVG文本
func looksLikeSVG(data []byte) bool {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) < 4 || trimmed[0] != '<' {
		return false
	}
	headLen := min(len(trimmed), 2048)
	lower := strings.ToLower(string(trimmed[:headLen]))
	return strings.Contains(lower, "<svg") && !strings.Contains(lower, "<html")
}

// readInputBytesContext 将Input完整读入内存切片并响应上下文取消
// 入参: ctx 取消上下文, input 输入源
// 返回: []byte 完整字节数据, error 读取或取消错误
func readInputBytesContext(ctx context.Context, input *Input) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("missing input")
	}
	size := input.Size()
	if size < 0 {
		return nil, fmt.Errorf("invalid input size")
	}
	data := make([]byte, size)
	var offset int64
	for offset < size {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk := min(size-offset, 4<<20)
		n, err := input.ReadAt(data[offset:offset+chunk], offset)
		offset += int64(n)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	return data[:offset], ctx.Err()
}

// readInputHeadContext 读取Input起始最多limit字节用于魔数探测
// 入参: ctx 取消上下文, input 输入源, limit 最大读取字节数
// 返回: []byte 头部切片, error 读取或取消错误
func readInputHeadContext(ctx context.Context, input *Input, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("missing input")
	}
	size := input.Size()
	if size <= 0 {
		return nil, fmt.Errorf("empty input")
	}
	n := int(min(size, int64(limit)))
	buf := make([]byte, n)
	read, err := input.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:read], ctx.Err()
}

// detectToolFormatContext 统一识别拼拆输入源的文档格式或图像格式
// 入参: ctx 取消上下文, input 输入源, hint 可选外部格式提示, readerOpts 可选阅读选项
// 返回: string 规范化格式标识, error 识别或取消错误
func detectToolFormatContext(ctx context.Context, input *Input, hint string, readerOpts ...ReaderOption) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if norm := NormalizeFormat(hint); norm != "" {
		return norm, nil
	}
	head, err := readInputHeadContext(ctx, input, 4096)
	if err != nil {
		return "", err
	}
	if imgFmt, ok := detectImageHeaderFormat(head); ok {
		return imgFmt, nil
	}
	return DetectFormatContext(ctx, input, readerOpts...)
}

// validateToolPaperOptions 校验纸张参数中全部浮点字段均为有限值且纸张预设与方向枚举合法
// 入参: opts 纸张配置
// 返回: error 参数错误
func validateToolPaperOptions(opts PaperOptions) error {
	if !finite(opts.Width) || !finite(opts.Height) || !finite(opts.Margin) || !finite(opts.DPI) {
		return fmt.Errorf("paper options must be finite")
	}
	switch PaperPreset(strings.ToLower(strings.TrimSpace(string(opts.Preset)))) {
	case "", PaperKeep, PaperImage, PaperA4, PaperA3, PaperA5, PaperCustom:
	default:
		return fmt.Errorf("unsupported paper preset %q", opts.Preset)
	}
	switch PaperDirection(strings.ToLower(strings.TrimSpace(string(opts.Direction)))) {
	case "", PaperDirectionAuto, PaperDirectionPortrait, PaperDirectionLandscape:
	default:
		return fmt.Errorf("unsupported paper direction %q", opts.Direction)
	}
	return nil
}

// validateToolColorMode 校验图像色彩处理模式枚举是否合法
// 入参: mode 色彩模式
// 返回: error 非法模式错误
func validateToolColorMode(mode ImageColorMode) error {
	switch ImageColorMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case "", ImageColorOriginal, ImageColorGray, ImageColorMono, ImageColorTransparent:
		return nil
	default:
		return fmt.Errorf("unsupported image color mode %q", mode)
	}
}

// applyToolEditorRendererOptions 将RendererOptions中的字体目录与字体文件系统透传至目标编辑器
// 入参: ed 目标编辑器, runtime 运行时, rendererOpts 渲染器选项列表
func applyToolEditorRendererOptions(ed *Editor, runtime *Runtime, rendererOpts []RendererOption) {
	if ed == nil || len(rendererOpts) == 0 {
		return
	}
	cfgRen := NewRenderer(&Reader{runtime: runtime}, rendererOpts...)
	if len(cfgRen.fontDirs) > 0 {
		ed.SetFontDirs(cfgRen.fontDirs...)
	}
	if len(cfgRen.fontFS) > 0 {
		ed.SetFontFS(cfgRen.fontFS...)
	}
	_ = cfgRen.Close()
}

// resolveToolPaperMM 按新建文档规则解析纸张预设、方向与自定义宽高，返回目标纸张物理毫米尺寸
// 入参: opts 纸张选项, srcWidthMM 来源物理宽(mm), srcHeightMM 来源物理高(mm)
// 返回: float64 目标宽(mm), float64 目标高(mm), bool 是否需要固定纸张重排
func resolveToolPaperMM(opts PaperOptions, srcWidthMM, srcHeightMM float64) (float64, float64, bool) {
	if !finite(srcWidthMM) || srcWidthMM <= 0 || !finite(srcHeightMM) || srcHeightMM <= 0 {
		srcWidthMM, srcHeightMM = 210, 297
	}
	preset := PaperPreset(strings.ToLower(strings.TrimSpace(string(opts.Preset))))
	if preset == "" || preset == PaperKeep || preset == PaperImage {
		return srcWidthMM, srcHeightMM, false
	}
	var w, h float64
	switch preset {
	case PaperA4:
		w, h = 210, 297
	case PaperA3:
		w, h = 297, 420
	case PaperA5:
		w, h = 148, 210
	case PaperCustom:
		w, h = opts.Width, opts.Height
		if !finite(w) || !finite(h) || w <= 0 || h <= 0 {
			w, h = 210, 297
		}
	default:
		return srcWidthMM, srcHeightMM, false
	}
	dir := PaperDirection(strings.ToLower(strings.TrimSpace(string(opts.Direction))))
	switch dir {
	case PaperDirectionLandscape:
		if w < h {
			w, h = h, w
		}
	case PaperDirectionPortrait:
		if w > h {
			w, h = h, w
		}
	default:
		if srcWidthMM > srcHeightMM && w < h {
			w, h = h, w
		} else if srcHeightMM > srcWidthMM && w > h {
			w, h = h, w
		}
	}
	return w, h, true
}

// normalizeRotationDegrees 将任意旋转角度规整为0/90/180/270之一
// 入参: deg 原始角度
// 返回: int 规整后的顺时针角度
func normalizeRotationDegrees(deg int) int {
	r := ((deg % 360) + 360) % 360
	switch {
	case r >= 45 && r < 135:
		return 90
	case r >= 135 && r < 225:
		return 180
	case r >= 225 && r < 315:
		return 270
	default:
		return 0
	}
}

// rotateImagePixelsContext 按顺时针90/180/270度无损旋转像素图像并响应上下文取消
// 入参: ctx 取消上下文, src 源像素图像, degrees 顺时针旋转角度
// 返回: image.Image 旋转后的图像, error 取消错误
func rotateImagePixelsContext(ctx context.Context, src image.Image, degrees int) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deg := normalizeRotationDegrees(degrees)
	if src == nil || deg == 0 {
		return src, nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src, nil
	}
	if s, ok := src.(*image.NRGBA); ok {
		return rotateNRGBAPixelsContext(ctx, s, deg)
	}
	if s, ok := src.(*image.RGBA); ok {
		return rotateRGBAPixelsContext(ctx, s, deg)
	}
	if deg == 180 {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				dst.Set(w-1-x, h-1-y, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst, ctx.Err()
	}
	dst := image.NewNRGBA(image.Rect(0, 0, h, w))
	if deg == 90 {
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				dst.Set(h-1-y, x, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst, ctx.Err()
	}
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for x := range w {
			dst.Set(y, w-1-x, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst, ctx.Err()
}

// rotateNRGBAPixelsContext 按90/180/270度直接切片旋转NRGBA图像避免接口反射
// 入参: ctx 取消上下文, src 源NRGBA图像, deg 已规整角度(90/180/270)
// 返回: *image.NRGBA 旋转结果, error 取消错误
func rotateNRGBAPixelsContext(ctx context.Context, src *image.NRGBA, deg int) (*image.NRGBA, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if deg == 180 {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
			dOff := (h - 1 - y) * dst.Stride
			sRow := src.Pix[sOff : sOff+w*4]
			dRow := dst.Pix[dOff : dOff+w*4]
			for x := range w {
				si := x * 4
				di := (w - 1 - x) * 4
				dRow[di] = sRow[si]
				dRow[di+1] = sRow[si+1]
				dRow[di+2] = sRow[si+2]
				dRow[di+3] = sRow[si+3]
			}
		}
		return dst, ctx.Err()
	}
	dst := image.NewNRGBA(image.Rect(0, 0, h, w))
	dPix := dst.Pix
	dStride := dst.Stride
	if deg == 90 {
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
			sRow := src.Pix[sOff : sOff+w*4]
			dx := (h - 1 - y) * 4
			for x := range w {
				si := x * 4
				di := x*dStride + dx
				dPix[di] = sRow[si]
				dPix[di+1] = sRow[si+1]
				dPix[di+2] = sRow[si+2]
				dPix[di+3] = sRow[si+3]
			}
		}
		return dst, ctx.Err()
	}
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
		sRow := src.Pix[sOff : sOff+w*4]
		dx := y * 4
		for x := range w {
			si := x * 4
			di := (w-1-x)*dStride + dx
			dPix[di] = sRow[si]
			dPix[di+1] = sRow[si+1]
			dPix[di+2] = sRow[si+2]
			dPix[di+3] = sRow[si+3]
		}
	}
	return dst, ctx.Err()
}

// rotateRGBAPixelsContext 按90/180/270度直接切片旋转RGBA图像避免接口反射
// 入参: ctx 取消上下文, src 源RGBA图像, deg 已规整角度(90/180/270)
// 返回: *image.RGBA 旋转结果, error 取消错误
func rotateRGBAPixelsContext(ctx context.Context, src *image.RGBA, deg int) (*image.RGBA, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if deg == 180 {
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
			dOff := (h - 1 - y) * dst.Stride
			sRow := src.Pix[sOff : sOff+w*4]
			dRow := dst.Pix[dOff : dOff+w*4]
			for x := range w {
				si := x * 4
				di := (w - 1 - x) * 4
				dRow[di] = sRow[si]
				dRow[di+1] = sRow[si+1]
				dRow[di+2] = sRow[si+2]
				dRow[di+3] = sRow[si+3]
			}
		}
		return dst, ctx.Err()
	}
	dst := image.NewRGBA(image.Rect(0, 0, h, w))
	dPix := dst.Pix
	dStride := dst.Stride
	if deg == 90 {
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
			sRow := src.Pix[sOff : sOff+w*4]
			dx := (h - 1 - y) * 4
			for x := range w {
				si := x * 4
				di := x*dStride + dx
				dPix[di] = sRow[si]
				dPix[di+1] = sRow[si+1]
				dPix[di+2] = sRow[si+2]
				dPix[di+3] = sRow[si+3]
			}
		}
		return dst, ctx.Err()
	}
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
		sRow := src.Pix[sOff : sOff+w*4]
		dx := y * 4
		for x := range w {
			si := x * 4
			di := (w-1-x)*dStride + dx
			dPix[di] = sRow[si]
			dPix[di+1] = sRow[si+1]
			dPix[di+2] = sRow[si+2]
			dPix[di+3] = sRow[si+3]
		}
	}
	return dst, ctx.Err()
}

// fillNRGBAColor 按行倍增切片复制填充NRGBA画布背景色，消除draw.Draw反射慢路径
// 入参: dst 目标画布, bg 填充色
func fillNRGBAColor(dst *image.NRGBA, bg color.RGBA) {
	if dst == nil {
		return
	}
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	rowBytes := w * 4
	firstRow := dst.Pix[:rowBytes]
	firstRow[0], firstRow[1], firstRow[2], firstRow[3] = bg.R, bg.G, bg.B, bg.A
	for filled := 4; filled < rowBytes; filled *= 2 {
		copy(firstRow[filled:], firstRow[:filled])
	}
	for y := 1; y < h; y++ {
		off := y * dst.Stride
		copy(dst.Pix[off:off+rowBytes], firstRow)
	}
}

// fillRGBAColor 按行倍增切片复制填充RGBA画布背景色
// 入参: dst 目标画布, bg 填充色
func fillRGBAColor(dst *image.RGBA, bg color.RGBA) {
	if dst == nil {
		return
	}
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	rowBytes := w * 4
	firstRow := dst.Pix[:rowBytes]
	firstRow[0], firstRow[1], firstRow[2], firstRow[3] = bg.R, bg.G, bg.B, bg.A
	for filled := 4; filled < rowBytes; filled *= 2 {
		copy(firstRow[filled:], firstRow[:filled])
	}
	for y := 1; y < h; y++ {
		off := y * dst.Stride
		copy(dst.Pix[off:off+rowBytes], firstRow)
	}
}

// clipToolBlitRect 裁剪目标绘制矩形到画布与源图像合法范围并同步偏移源起点
// 入参: dstRect 目标画布边界, dr 期望绘制矩形, srcRect 源图像边界, sp 期望源起点
// 返回: image.Rectangle 裁剪后绘制矩形, image.Point 对应源起点
func clipToolBlitRect(dstRect, dr, srcRect image.Rectangle, sp image.Point) (image.Rectangle, image.Point) {
	origMin := dr.Min
	dr = dr.Intersect(dstRect)
	if dr.Empty() {
		return image.Rectangle{}, sp
	}
	sp = sp.Add(dr.Min.Sub(origMin))
	if sp.X < srcRect.Min.X {
		delta := srcRect.Min.X - sp.X
		sp.X += delta
		dr.Min.X += delta
	}
	if sp.Y < srcRect.Min.Y {
		delta := srcRect.Min.Y - sp.Y
		sp.Y += delta
		dr.Min.Y += delta
	}
	maxW := srcRect.Max.X - sp.X
	maxH := srcRect.Max.Y - sp.Y
	if dr.Dx() > maxW {
		dr.Max.X = dr.Min.X + maxW
	}
	if dr.Dy() > maxH {
		dr.Max.Y = dr.Min.Y + maxH
	}
	if dr.Empty() {
		return image.Rectangle{}, sp
	}
	return dr, sp
}

// subImageZeroOrigin 零拷贝切取子区域并将原点归零，不支持切片共享的图像回退快速行复制
// 入参: src 源图像, r 源坐标系裁切矩形
// 返回: image.Image 原点归零的子图像视图
func subImageZeroOrigin(src image.Image, r image.Rectangle) image.Image {
	if src == nil {
		return nil
	}
	r = r.Intersect(src.Bounds())
	w, h := max(1, r.Dx()), max(1, r.Dy())
	if r.Empty() {
		return image.NewNRGBA(image.Rect(0, 0, w, h))
	}
	switch img := src.(type) {
	case *image.RGBA:
		off := img.PixOffset(r.Min.X, r.Min.Y)
		end := off + (h-1)*img.Stride + w*4
		return &image.RGBA{Pix: img.Pix[off:end], Stride: img.Stride, Rect: image.Rect(0, 0, w, h)}
	case *image.NRGBA:
		off := img.PixOffset(r.Min.X, r.Min.Y)
		end := off + (h-1)*img.Stride + w*4
		return &image.NRGBA{Pix: img.Pix[off:end], Stride: img.Stride, Rect: image.Rect(0, 0, w, h)}
	case *image.Gray:
		off := img.PixOffset(r.Min.X, r.Min.Y)
		end := off + (h-1)*img.Stride + w
		return &image.Gray{Pix: img.Pix[off:end], Stride: img.Stride, Rect: image.Rect(0, 0, w, h)}
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	blitToNRGBASrc(dst, dst.Bounds(), src, r.Min)
	return dst
}

// blitToNRGBASrc 按覆盖模式高速复制源图像像素到NRGBA画布，彻底消除draw.Draw反射慢路径
// 入参: dst 目标NRGBA画布, dr 目标矩形, src 源图像, sp 源起点
func blitToNRGBASrc(dst *image.NRGBA, dr image.Rectangle, src image.Image, sp image.Point) {
	if dst == nil || src == nil {
		return
	}
	dr, sp = clipToolBlitRect(dst.Bounds(), dr, src.Bounds(), sp)
	if dr.Empty() {
		return
	}
	w, h := dr.Dx(), dr.Dy()
	rowBytes := w * 4
	switch s := src.(type) {
	case *image.NRGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			copy(dst.Pix[dOff:dOff+rowBytes], s.Pix[sOff:sOff+rowBytes])
		}
	case *image.RGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+rowBytes]
			_ = dRow[rowBytes-1]
			_ = sRow[rowBytes-1]
			i := 0
			for i < rowBytes {
				if sRow[i+3] == 255 {
					runStart := i
					i += 4
					for i < rowBytes && sRow[i+3] == 255 {
						i += 4
					}
					copy(dRow[runStart:i], sRow[runStart:i])
					continue
				}
				sa := uint32(sRow[i+3])
				if sa == 0 {
					dRow[i], dRow[i+1], dRow[i+2], dRow[i+3] = 0, 0, 0, 0
				} else {
					r := min(uint32(255), (uint32(sRow[i])*255+sa/2)/sa)
					g := min(uint32(255), (uint32(sRow[i+1])*255+sa/2)/sa)
					b := min(uint32(255), (uint32(sRow[i+2])*255+sa/2)/sa)
					dRow[i], dRow[i+1], dRow[i+2], dRow[i+3] = uint8(r), uint8(g), uint8(b), uint8(sa)
				}
				i += 4
			}
		}
	case *image.Gray:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+w]
			_ = dRow[rowBytes-1]
			for x, v := range sRow {
				di := x * 4
				dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = v, v, v, 255
			}
		}
	case *image.YCbCr:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			_ = dRow[rowBytes-1]
			sy := sp.Y + y
			yi := s.YOffset(sp.X, sy)
			for x := range w {
				ci := s.COffset(sp.X+x, sy)
				r, g, b := color.YCbCrToRGB(s.Y[yi+x], s.Cb[ci], s.Cr[ci])
				di := x * 4
				dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = r, g, b, 255
			}
		}
	default:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			_ = dRow[rowBytes-1]
			sy := sp.Y + y
			for x := range w {
				c := color.NRGBAModel.Convert(src.At(sp.X+x, sy)).(color.NRGBA)
				di := x * 4
				dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = c.R, c.G, c.B, c.A
			}
		}
	}
}

// blitToNRGBAOver 按SrcOver模式将源图像高速合成到NRGBA画布，不透明游程按行切片copy直覆
// 入参: dst 目标NRGBA画布, dr 目标矩形, src 源图像, sp 源起点, dstOpaque 目标画布是否全不透明
func blitToNRGBAOver(dst *image.NRGBA, dr image.Rectangle, src image.Image, sp image.Point, dstOpaque bool) {
	if dst == nil || src == nil {
		return
	}
	dr, sp = clipToolBlitRect(dst.Bounds(), dr, src.Bounds(), sp)
	if dr.Empty() {
		return
	}
	switch src.(type) {
	case *image.Gray, *image.Gray16, *image.YCbCr, *image.CMYK:
		blitToNRGBASrc(dst, dr, src, sp)
		return
	}
	w, h := dr.Dx(), dr.Dy()
	rowBytes := w * 4
	switch s := src.(type) {
	case *image.NRGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+rowBytes]
			_ = dRow[rowBytes-1]
			_ = sRow[rowBytes-1]
			i := 0
			for i < rowBytes {
				sa := uint32(sRow[i+3])
				if sa == 255 {
					runStart := i
					i += 4
					for i < rowBytes && sRow[i+3] == 255 {
						i += 4
					}
					copy(dRow[runStart:i], sRow[runStart:i])
					continue
				}
				if sa == 0 {
					i += 4
					continue
				}
				invA := 255 - sa
				if dstOpaque || dRow[i+3] == 255 {
					dRow[i] = uint8((uint32(sRow[i])*sa + uint32(dRow[i])*invA + 127) / 255)
					dRow[i+1] = uint8((uint32(sRow[i+1])*sa + uint32(dRow[i+1])*invA + 127) / 255)
					dRow[i+2] = uint8((uint32(sRow[i+2])*sa + uint32(dRow[i+2])*invA + 127) / 255)
					dRow[i+3] = 255
				} else {
					da := uint32(dRow[i+3])
					if da == 0 {
						dRow[i], dRow[i+1], dRow[i+2], dRow[i+3] = sRow[i], sRow[i+1], sRow[i+2], uint8(sa)
					} else {
						outA255 := sa*255 + da*invA
						outA := (outA255 + 127) / 255
						if outA > 0 {
							daInv := da * invA
							dRow[i] = uint8((uint32(sRow[i])*sa*255 + uint32(dRow[i])*daInv + outA255/2) / outA255)
							dRow[i+1] = uint8((uint32(sRow[i+1])*sa*255 + uint32(dRow[i+1])*daInv + outA255/2) / outA255)
							dRow[i+2] = uint8((uint32(sRow[i+2])*sa*255 + uint32(dRow[i+2])*daInv + outA255/2) / outA255)
							dRow[i+3] = uint8(outA)
						}
					}
				}
				i += 4
			}
		}
	case *image.RGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+rowBytes]
			_ = dRow[rowBytes-1]
			_ = sRow[rowBytes-1]
			i := 0
			for i < rowBytes {
				sa := uint32(sRow[i+3])
				if sa == 255 {
					runStart := i
					i += 4
					for i < rowBytes && sRow[i+3] == 255 {
						i += 4
					}
					copy(dRow[runStart:i], sRow[runStart:i])
					continue
				}
				if sa == 0 {
					i += 4
					continue
				}
				invA := 255 - sa
				if dstOpaque || dRow[i+3] == 255 {
					dRow[i] = uint8(min(uint32(255), uint32(sRow[i])+(uint32(dRow[i])*invA+127)/255))
					dRow[i+1] = uint8(min(uint32(255), uint32(sRow[i+1])+(uint32(dRow[i+1])*invA+127)/255))
					dRow[i+2] = uint8(min(uint32(255), uint32(sRow[i+2])+(uint32(dRow[i+2])*invA+127)/255))
					dRow[i+3] = 255
				} else {
					da := uint32(dRow[i+3])
					outA255 := sa*255 + da*invA
					outA := (outA255 + 127) / 255
					if outA > 0 {
						daInv := da * invA
						dRow[i] = uint8(min(uint32(255), (uint32(sRow[i])*255*255+uint32(dRow[i])*daInv+outA255/2)/outA255))
						dRow[i+1] = uint8(min(uint32(255), (uint32(sRow[i+1])*255*255+uint32(dRow[i+1])*daInv+outA255/2)/outA255))
						dRow[i+2] = uint8(min(uint32(255), (uint32(sRow[i+2])*255*255+uint32(dRow[i+2])*daInv+outA255/2)/outA255))
						dRow[i+3] = uint8(outA)
					}
				}
				i += 4
			}
		}
	default:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			_ = dRow[rowBytes-1]
			sy := sp.Y + y
			for x := range w {
				c := color.NRGBAModel.Convert(src.At(sp.X+x, sy)).(color.NRGBA)
				sa := uint32(c.A)
				if sa == 0 {
					continue
				}
				di := x * 4
				if sa == 255 {
					dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = c.R, c.G, c.B, 255
					continue
				}
				invA := 255 - sa
				if dstOpaque || dRow[di+3] == 255 {
					dRow[di] = uint8((uint32(c.R)*sa + uint32(dRow[di])*invA + 127) / 255)
					dRow[di+1] = uint8((uint32(c.G)*sa + uint32(dRow[di+1])*invA + 127) / 255)
					dRow[di+2] = uint8((uint32(c.B)*sa + uint32(dRow[di+2])*invA + 127) / 255)
					dRow[di+3] = 255
				} else {
					da := uint32(dRow[di+3])
					outA255 := sa*255 + da*invA
					outA := (outA255 + 127) / 255
					if outA > 0 {
						daInv := da * invA
						dRow[di] = uint8((uint32(c.R)*sa*255 + uint32(dRow[di])*daInv + outA255/2) / outA255)
						dRow[di+1] = uint8((uint32(c.G)*sa*255 + uint32(dRow[di+1])*daInv + outA255/2) / outA255)
						dRow[di+2] = uint8((uint32(c.B)*sa*255 + uint32(dRow[di+2])*daInv + outA255/2) / outA255)
						dRow[di+3] = uint8(outA)
					}
				}
			}
		}
	}
}

// blitToRGBAOver 按SrcOver模式将源图像高速合成到全不透明RGBA画布
// 入参: dst 目标不透明RGBA画布, dr 目标矩形, src 源图像, sp 源起点
func blitToRGBAOver(dst *image.RGBA, dr image.Rectangle, src image.Image, sp image.Point) {
	if dst == nil || src == nil {
		return
	}
	dr, sp = clipToolBlitRect(dst.Bounds(), dr, src.Bounds(), sp)
	if dr.Empty() {
		return
	}
	w, h := dr.Dx(), dr.Dy()
	rowBytes := w * 4
	switch s := src.(type) {
	case *image.RGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+rowBytes]
			_ = dRow[rowBytes-1]
			_ = sRow[rowBytes-1]
			i := 0
			for i < rowBytes {
				sa := uint32(sRow[i+3])
				if sa == 255 {
					runStart := i
					i += 4
					for i < rowBytes && sRow[i+3] == 255 {
						i += 4
					}
					copy(dRow[runStart:i], sRow[runStart:i])
					continue
				}
				if sa > 0 {
					invA := 255 - sa
					dRow[i] = uint8(min(uint32(255), uint32(sRow[i])+(uint32(dRow[i])*invA+127)/255))
					dRow[i+1] = uint8(min(uint32(255), uint32(sRow[i+1])+(uint32(dRow[i+1])*invA+127)/255))
					dRow[i+2] = uint8(min(uint32(255), uint32(sRow[i+2])+(uint32(dRow[i+2])*invA+127)/255))
					dRow[i+3] = 255
				}
				i += 4
			}
		}
	case *image.NRGBA:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+rowBytes]
			_ = dRow[rowBytes-1]
			_ = sRow[rowBytes-1]
			i := 0
			for i < rowBytes {
				sa := uint32(sRow[i+3])
				if sa == 255 {
					runStart := i
					i += 4
					for i < rowBytes && sRow[i+3] == 255 {
						i += 4
					}
					copy(dRow[runStart:i], sRow[runStart:i])
					continue
				}
				if sa > 0 {
					invA := 255 - sa
					dRow[i] = uint8((uint32(sRow[i])*sa + uint32(dRow[i])*invA + 127) / 255)
					dRow[i+1] = uint8((uint32(sRow[i+1])*sa + uint32(dRow[i+1])*invA + 127) / 255)
					dRow[i+2] = uint8((uint32(sRow[i+2])*sa + uint32(dRow[i+2])*invA + 127) / 255)
					dRow[i+3] = 255
				}
				i += 4
			}
		}
	case *image.Gray:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			sOff := s.PixOffset(sp.X, sp.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			sRow := s.Pix[sOff : sOff+w]
			_ = dRow[rowBytes-1]
			for x, v := range sRow {
				di := x * 4
				dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = v, v, v, 255
			}
		}
	case *image.YCbCr:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			_ = dRow[rowBytes-1]
			sy := sp.Y + y
			yi := s.YOffset(sp.X, sy)
			for x := range w {
				ci := s.COffset(sp.X+x, sy)
				r, g, b := color.YCbCrToRGB(s.Y[yi+x], s.Cb[ci], s.Cr[ci])
				di := x * 4
				dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = r, g, b, 255
			}
		}
	default:
		for y := range h {
			dOff := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+rowBytes]
			_ = dRow[rowBytes-1]
			sy := sp.Y + y
			for x := range w {
				c := color.NRGBAModel.Convert(src.At(sp.X+x, sy)).(color.NRGBA)
				sa := uint32(c.A)
				if sa == 0 {
					continue
				}
				di := x * 4
				if sa == 255 {
					dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = c.R, c.G, c.B, 255
					continue
				}
				invA := 255 - sa
				dRow[di] = uint8((uint32(c.R)*sa + uint32(dRow[di])*invA + 127) / 255)
				dRow[di+1] = uint8((uint32(c.G)*sa + uint32(dRow[di+1])*invA + 127) / 255)
				dRow[di+2] = uint8((uint32(c.B)*sa + uint32(dRow[di+2])*invA + 127) / 255)
				dRow[di+3] = 255
			}
		}
	}
}

// isPrecompressedToolZipName 判断工具打包ZIP中的条目是否已属高压缩容器或图像格式
// 入参: name ZIP条目文件名
// 返回: bool 是否应采用zip.Store避免二次压缩
func isPrecompressedToolZipName(name string) bool {
	if isPrecompressedOutputExt(name) {
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".docx", ".xlsx", ".pptx", ".xps", ".oxps":
		return true
	}
	return false
}

// createToolZipEntry 按条目格式选择zip.Store或默认压缩方法创建ZIP条目写入器
// 入参: zw ZIP写入器, name 条目路径名
// 返回: io.Writer 条目写入器, error 创建错误
func createToolZipEntry(zw *zip.Writer, name string) (io.Writer, error) {
	if isPrecompressedToolZipName(name) {
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	}
	return zw.Create(name)
}

// writeEditorStoreOFD 以zip.Store无压缩模式快速导出编辑器内存OFD中转字节，消除中间Deflate开销
// 入参: ctx 取消上下文, ed 源编辑器, allowDecrypted 是否允许明文写出
// 返回: []byte 无压缩OFD字节, error 写出或取消错误
func writeEditorStoreOFD(ctx context.Context, ed *Editor, allowDecrypted bool) ([]byte, error) {
	if err := ed.EnsureComplete(ctx); err != nil {
		return nil, err
	}
	snapshot, err := ed.outputSnapshot(ctx, WriteOptions{Format: FormatOFD, AllowDecrypted: allowDecrypted})
	if err != nil {
		return nil, err
	}
	snapshot.output.storeOnly = true
	defer snapshot.output.release()
	var buf bytes.Buffer
	var count int64
	if _, err := snapshot.WriteTo(convertWriter{ctx: ctx, writer: &buf, count: &count}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// applyImageOrientationContext 对JPEG等带EXIF方向的像素执行显示方向纠偏并响应上下文取消
// 入参: ctx 取消上下文, src 原始像素图像, orientation EXIF方向值(1-8)
// 返回: image.Image 方向校正后的像素图像, error 取消错误
func applyImageOrientationContext(ctx context.Context, src image.Image, orientation int) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil || orientation <= 1 || orientation > 8 {
		return src, nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src, nil
	}
	dstW, dstH := w, h
	if orientation >= 5 {
		dstW, dstH = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := range dstH {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for x := range dstW {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			dst.Set(x, y, src.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst, ctx.Err()
}

// imageHasAlpha 判断像素图像是否可能包含非完全不透明像素
// 入参: src 源图像
// 返回: bool 是否含透明通道
func imageHasAlpha(src image.Image) bool {
	switch src.(type) {
	case *image.Gray, *image.Gray16, *image.YCbCr, *image.CMYK:
		return false
	}
	if opaque, ok := src.(interface{ Opaque() bool }); ok {
		return !opaque.Opaque()
	}
	return true
}

// applyImageColorMode 按色彩模式将图像转换为灰度、黑白二值或纯白透明化结果
// 入参: ctx 取消上下文, src 源图像, mode 目标色彩模式
// 返回: image.Image 处理后的图像, error 取消错误
func applyImageColorMode(ctx context.Context, src image.Image, mode ImageColorMode) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("nil source image")
	}
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	switch ImageColorMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case "", ImageColorOriginal:
		return src, nil
	case ImageColorGray:
		if imageHasAlpha(src) {
			src = flattenImageOpaque(src, white)
		}
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		dst := image.NewGray(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				dst.Set(x, y, color.GrayModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)))
			}
		}
		return dst, nil
	case ImageColorMono:
		if imageHasAlpha(src) {
			src = flattenImageOpaque(src, white)
		}
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		dst := image.NewGray(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				g := color.GrayModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.Gray)
				if g.Y >= 160 {
					dst.SetGray(x, y, color.Gray{Y: 255})
				} else {
					dst.SetGray(x, y, color.Gray{Y: 0})
				}
			}
		}
		return dst, nil
	case ImageColorTransparent:
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				if c.A > 0 && c.R >= 248 && c.G >= 248 && c.B >= 248 {
					c.A = 0
				}
				dst.SetNRGBA(x, y, c)
			}
		}
		return dst, nil
	default:
		return src, nil
	}
}

// flattenImageOpaque 将带透明通道的图像合成在指定不透明底色上，供不支持透明的目标格式使用
// 入参: src 源图像, bg 底色
// 返回: *image.RGBA 不透明合成结果
func flattenImageOpaque(src image.Image, bg color.RGBA) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	fillRGBAColor(dst, bg)
	blitToRGBAOver(dst, dst.Bounds(), src, b.Min)
	return dst
}

// isMultiPageToolImageFormat 判断目标图像格式是否原生支持标准多页容器输出
// 入参: format 规范化格式名
// 返回: bool 是否为多页图像格式
func isMultiPageToolImageFormat(format string) bool {
	switch NormalizeFormat(format) {
	case FormatTIFF, FormatJB2, FormatJXR:
		return true
	default:
		return false
	}
}

// resolveToolImageEncodeOptions 综合压缩档位、显式质量、色彩模式与DPI生成统一图像编码选项
// 入参: format 目标格式, comp 压缩配置, quality 显式质量(0使用默认), colorMode 色彩模式, dpi 物理DPI
// 返回: imageEncodeOptions 规范化图像编码选项
func resolveToolImageEncodeOptions(format string, comp CompressionOptions, quality int, colorMode ImageColorMode, dpi float64) imageEncodeOptions {
	opts := imageEncodeOptions{
		Format:    NormalizeFormat(format),
		Quality:   quality,
		ColorMode: colorMode,
		DPI:       dpi,
	}
	switch comp.Mode {
	case CompressionLossless:
		opts.Lossless = true
		opts.Quality = 100
	case CompressionLossy:
		opts.Lossless = false
		opts.Quality = comp.ImageQuality()
	default:
		if opts.Quality >= 100 {
			opts.Lossless = true
		} else if opts.Quality <= 0 {
			opts.Quality = 90
		}
	}
	return opts
}

// jxrEncodeOptionsForTool 将通用图像编码选项映射为jxrgo无损或有损编码参数、物理DPI与无限额配置
// 入参: opts 通用图像编码选项
// 返回: *jxrgo.EncodeOptions JPEG XR编码参数
func jxrEncodeOptionsForTool(opts imageEncodeOptions) *jxrgo.EncodeOptions {
	const unlimited = ^uint64(0)
	out := &jxrgo.EncodeOptions{
		Limits: jxrgo.Limits{
			MaxInputBytes:  unlimited,
			MaxPixels:      unlimited,
			MaxMemoryBytes: unlimited,
		},
	}
	if opts.DPI > 0 && finite(opts.DPI) {
		out.Resolution = &jxrgo.Resolution{X: opts.DPI, Y: opts.DPI}
	}
	if opts.Lossless || opts.Quality >= 100 {
		out.Lossy = false
		out.Quality = 100
		return out
	}
	q := opts.Quality
	if q <= 0 || q > 99 {
		q = 90
	}
	out.Lossy = true
	out.Quality = q
	return out
}

// j2kEncodeOptionsForTool 将通用图像编码选项映射为j2kgo无损5/3或有损9/7码率分层编码参数与无限额配置
// 入参: opts 通用图像编码选项
// 返回: *j2kgo.EncodeOptions JPEG 2000编码参数
func j2kEncodeOptionsForTool(opts imageEncodeOptions) *j2kgo.EncodeOptions {
	const unlimited = ^uint64(0)
	limits := j2kgo.Limits{
		MaxInputBytes:  unlimited,
		MaxSamples:     unlimited,
		MaxMemoryBytes: unlimited,
	}
	if opts.Lossless || opts.Quality >= 100 {
		return &j2kgo.EncodeOptions{
			Format:  j2kgo.FormatJP2,
			Wavelet: j2kgo.Wavelet53,
			Limits:  limits,
		}
	}
	q := opts.Quality
	if q <= 0 || q > 99 {
		q = 90
	}
	bpp := 0.45
	switch {
	case q >= 90:
		bpp = 2.4
	case q >= 80:
		bpp = 1.4
	case q >= 60:
		bpp = 0.85
	}
	return &j2kgo.EncodeOptions{
		Format:  j2kgo.FormatJP2,
		Wavelet: j2kgo.Wavelet97,
		Layers:  []j2kgo.Layer{{BitsPerPixel: bpp}},
		Limits:  limits,
	}
}

// jbig2EncodeOptionsForTool 将DPI转换为jbig2编码器所需的像素每米物理密度与无限额配置
// 入参: dpi 物理DPI
// 返回: *jbig2.Options JBIG2编码参数
func jbig2EncodeOptionsForTool(dpi float64) *jbig2.Options {
	const unlimited = ^uint64(0)
	out := &jbig2.Options{
		MaxPixels:    unlimited,
		MaxPageBytes: unlimited,
	}
	if dpi > 0 && finite(dpi) {
		ppmFloat := math.Round(dpi / 0.0254)
		if ppmFloat >= 1 && ppmFloat <= math.MaxUint32 {
			ppm := uint32(ppmFloat)
			out.ResolutionX = ppm
			out.ResolutionY = ppm
		}
	}
	return out
}

// tryToolLosslessTranscode 在原色模式下对JPG与JXL执行比特级无损互转，不可无损直转时返回false由像素路径兜底
// 入参: ctx 取消上下文, w 输出目标流, rawData 源图像字节, srcFmt 源规范格式, dstFmt 目标规范格式, opts 编码选项
// 返回: int64 写出字节数, bool 是否完成无损直转, error 取消或写入错误
func tryToolLosslessTranscode(ctx context.Context, w io.Writer, rawData []byte, srcFmt, dstFmt string, opts imageEncodeOptions) (int64, bool, error) {
	colorMode := ImageColorMode(strings.ToLower(strings.TrimSpace(string(opts.ColorMode))))
	if len(rawData) == 0 || (colorMode != "" && colorMode != ImageColorOriginal) {
		return 0, false, nil
	}
	if !opts.Lossless && opts.Quality > 0 && opts.Quality < 90 {
		return 0, false, nil
	}
	srcFmt = NormalizeFormat(srcFmt)
	dstFmt = NormalizeFormat(dstFmt)
	if srcFmt == FormatJPG && dstFmt == FormatJXL {
		var buf bytes.Buffer
		if err := baseimage.TranscodeJPEGToJXLContext(ctx, &buf, rawData); err != nil {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			return 0, false, nil
		}
		n, wErr := w.Write(buf.Bytes())
		return int64(n), true, wErr
	}
	if srcFmt == FormatJXL && dstFmt == FormatJPG {
		var buf bytes.Buffer
		if err := baseimage.ReconstructJPEGFromJXLContext(ctx, &buf, rawData); err != nil {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			return 0, false, nil
		}
		n, wErr := w.Write(buf.Bytes())
		return int64(n), true, wErr
	}
	return 0, false, nil
}

// encodeToolMultiPageImageContext 将多页图像编码为原生多页TIFF、多页JPEG XR或多页JBIG2容器
// 入参: ctx 取消上下文, w 输出目标流, pages 图像页列表, opts 编码选项
// 返回: error 编码、写入或取消错误
func encodeToolMultiPageImageContext(ctx context.Context, w io.Writer, pages []image.Image, opts imageEncodeOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("empty multi-page images")
	}
	format := NormalizeFormat(opts.Format)
	colorMode := ImageColorMode(strings.ToLower(strings.TrimSpace(string(opts.ColorMode))))
	switch format {
	case FormatTIFF, FormatJXR:
		processed := pages
		if colorMode != "" && colorMode != ImageColorOriginal {
			processed = make([]image.Image, len(pages))
			for i, page := range pages {
				converted, err := applyImageColorMode(ctx, page, colorMode)
				if err != nil {
					return err
				}
				processed[i] = converted
			}
		}
		if format == FormatTIFF {
			return baseimage.EncodeMultiPageTIFFContext(ctx, w, processed, &tiff.Options{Compression: tiff.Deflate})
		}
		return baseimage.EncodeMultiPageJXRContext(ctx, w, processed, jxrEncodeOptionsForTool(opts))
	case FormatJB2:
		monoPages := make([]image.Image, len(pages))
		for i, page := range pages {
			mono, err := applyImageColorMode(ctx, page, ImageColorMono)
			if err != nil {
				return err
			}
			monoPages[i] = mono
		}
		return jbig2.EncodeAllContext(ctx, w, monoPages, jbig2EncodeOptionsForTool(opts.DPI))
	default:
		return fmt.Errorf("format %q does not support multi-page image container", opts.Format)
	}
}

// encodeToolImageContext 将单帧像素图像编码为指定全格式目标字节流，联动四款自研库的无损/有损与分辨率参数
// 入参: ctx 取消上下文, w 输出目标流, src 源图像, opts 编码选项
// 返回: error 编码、写入或取消错误
func encodeToolImageContext(ctx context.Context, w io.Writer, src image.Image, opts imageEncodeOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if src == nil {
		return fmt.Errorf("nil image")
	}
	colorMode := ImageColorMode(strings.ToLower(strings.TrimSpace(string(opts.ColorMode))))
	img, err := applyImageColorMode(ctx, src, colorMode)
	if err != nil {
		return err
	}
	format := NormalizeFormat(opts.Format)
	if format == "" {
		format = FormatPNG
	}
	quality := opts.Quality
	if opts.Lossless {
		quality = 100
	} else if quality <= 0 || quality > 100 {
		quality = 90
	}
	switch format {
	case FormatPNG:
		var buf bytes.Buffer
		if err := pdfgo.EncodePNG(ctx, &buf, img); err != nil {
			return err
		}
		out := buf.Bytes()
		if opts.DPI > 0 && finite(opts.DPI) {
			density := baseimage.Density{X: opts.DPI / 0.0254, Y: opts.DPI / 0.0254, Unit: 1}
			if withDensity, ok := baseimage.WithPNGDensity(out, density); ok {
				out = withDensity
			}
		}
		_, err = w.Write(out)
		return err
	case FormatJPG:
		opaque := flattenImageOpaque(img, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, opaque, &jpeg.Options{Quality: quality}); err != nil {
			return err
		}
		out := buf.Bytes()
		if opts.DPI > 0 && finite(opts.DPI) {
			density := baseimage.Density{X: opts.DPI / 0.0254, Y: opts.DPI / 0.0254, Unit: 1}
			if withDensity, ok := baseimage.WithJPEGDensity(out, density); ok {
				out = withDensity
			}
		}
		_, err = w.Write(out)
		return err
	case FormatBMP:
		opaque := flattenImageOpaque(img, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		return bmp.Encode(w, opaque)
	case FormatTIFF:
		return tiff.Encode(w, img, &tiff.Options{Compression: tiff.Deflate})
	case FormatJB2:
		mono := img
		if colorMode != ImageColorMono {
			mono, err = applyImageColorMode(ctx, img, ImageColorMono)
			if err != nil {
				return err
			}
		}
		return jbig2.EncodeContext(ctx, w, mono, jbig2EncodeOptionsForTool(opts.DPI))
	case FormatJP2:
		return j2kgo.EncodeContext(ctx, w, img, j2kEncodeOptionsForTool(opts))
	case FormatJXL:
		jxlOpts := &jxlgo.EncodeOptions{
			Limits: jxlgo.Limits{
				MaxInputBytes:  jxlgo.LimitsUnlimited,
				MaxPixels:      jxlgo.LimitsUnlimited,
				MaxMemoryBytes: jxlgo.LimitsUnlimited,
			},
		}
		if opts.Lossless || quality >= 100 {
			jxlOpts.Lossless = true
			jxlOpts.Modular = true
		} else {
			jxlOpts.Distance = jxlgo.DistanceFromQuality(float32(quality))
		}
		return jxlgo.EncodeContext(ctx, w, img, jxlOpts)
	case FormatJXR:
		return jxrgo.EncodeContext(ctx, w, img, jxrEncodeOptionsForTool(opts))
	default:
		return fmt.Errorf("unsupported image output format %q", opts.Format)
	}
}

// toolBytesInput 将字节切片包装为只读Input，供内部中间OFD快照复用
// 入参: data 只读字节切片
// 返回: *Input 输入源, error 构造错误
func toolBytesInput(data []byte) (*Input, error) {
	return NewInput(bytes.NewReader(data), int64(len(data)))
}

// rasterizeSVGToImageContext 利用内部编辑器与渲染器将SVG矢量图按指定DPI高精度光栅化
// 入参: ctx 取消上下文, svgData SVG矢量源码, dpi 输出分辨率, runtime 可选运行时
// 返回: image.Image 光栅图像, float64 宽(mm), float64 高(mm), error 渲染或取消错误
func rasterizeSVGToImageContext(ctx context.Context, svgData []byte, dpi float64, runtime *Runtime) (image.Image, float64, float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	if dpi <= 0 {
		dpi = 150
	}
	wMM, hMM := measureSVGDimensionsMM(svgData)
	ed := NewEditor()
	defer ed.Close()
	if runtime != nil {
		ed.SetRuntime(runtime)
	}
	pageIdx, err := ed.AddPage(wMM, hMM)
	if err != nil {
		return nil, 0, 0, err
	}
	if _, err := ed.AddSVGContext(ctx, pageIdx, Box{X: 0, Y: 0, W: wMM, H: hMM}, svgData, SVGOptions{}); err != nil {
		return nil, 0, 0, err
	}
	ofdData, err := writeEditorStoreOFD(ctx, ed, true)
	if err != nil {
		return nil, 0, 0, err
	}
	in, err := toolBytesInput(ofdData)
	if err != nil {
		return nil, 0, 0, err
	}
	defer in.Close()
	rd, err := NewReaderContext(ctx, in, WithRuntime(runtime))
	if err != nil {
		return nil, 0, 0, err
	}
	defer rd.Close()
	ren := NewRenderer(rd, WithDPI(dpi))
	defer ren.Close()
	img, err := ren.RenderPageToImageContext(ctx, 0)
	return img, wMM, hMM, err
}

// measureSVGDimensionsMM 解析SVG根节点的width/height或viewBox并估算物理毫米尺寸
// 入参: svgData SVG矢量字节
// 返回: float64 宽(mm), float64 高(mm)
func measureSVGDimensionsMM(svgData []byte) (float64, float64) {
	dec := xml.NewDecoder(bytes.NewReader(svgData))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "svg") {
			continue
		}
		var rawW, rawH, viewBox string
		for _, attr := range se.Attr {
			switch strings.ToLower(attr.Name.Local) {
			case "width":
				rawW = strings.TrimSpace(attr.Value)
			case "height":
				rawH = strings.TrimSpace(attr.Value)
			case "viewbox":
				viewBox = strings.TrimSpace(attr.Value)
			}
		}
		w := parseToolSVGLengthMM(rawW)
		h := parseToolSVGLengthMM(rawH)
		if w > 0 && h > 0 {
			return w, h
		}
		if viewBox != "" {
			fields := strings.Fields(strings.ReplaceAll(viewBox, ",", " "))
			if len(fields) == 4 {
				vw := parseToolSVGLengthMM(fields[2])
				vh := parseToolSVGLengthMM(fields[3])
				if vw > 0 && vh > 0 {
					return vw, vh
				}
			}
		}
		break
	}
	return 210, 297
}

// parseToolSVGLengthMM 将SVG常见绝对长度值换算为毫米，无法解析或百分比时返回0
// 入参: raw SVG长度文本
// 返回: float64 毫米长度
func parseToolSVGLengthMM(raw string) float64 {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || strings.HasSuffix(s, "%") {
		return 0
	}
	factor := 25.4 / 96.0
	for _, unit := range []struct {
		suffix string
		scale  float64
	}{
		{"mm", 1},
		{"cm", 10},
		{"in", 25.4},
		{"pt", 25.4 / 72.0},
		{"pc", 25.4 / 6.0},
		{"px", 25.4 / 96.0},
	} {
		if strings.HasSuffix(s, unit.suffix) {
			s = strings.TrimSpace(strings.TrimSuffix(s, unit.suffix))
			factor = unit.scale
			break
		}
	}
	var val float64
	if _, err := fmt.Sscanf(s, "%f", &val); err != nil || val <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0
	}
	return val * factor
}

// readTIFFLayoutDPI 提取单个TIFF目录页的真实物理DPI，兼容多页TIFF(Tag 254==2)与扩展标签
// 入参: data 完整TIFF字节, layout 目录页布局, fallback 无有效密度时的默认DPI
// 返回: float64 横向DPI, float64 纵向DPI
func readTIFFLayoutDPI(data []byte, layout baseimage.TIFFLayout, fallback float64) (float64, float64) {
	if fallback <= 0 || !finite(fallback) {
		fallback = 96
	}
	if d, ok := baseimage.TIFFConversionDensity(data, layout, true); ok && d.Unit == 1 && d.X > 0 && d.Y > 0 && finite(d.X) && finite(d.Y) {
		return d.X * 0.0254, d.Y * 0.0254
	}
	if len(data) < 8 {
		return fallback, fallback
	}
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 'M' {
		order = binary.BigEndian
	}
	offset := uint64(layout.Offset)
	if offset < 8 || offset+2 > uint64(len(data)) {
		return fallback, fallback
	}
	count := uint64(order.Uint16(data[offset:]))
	if offset+2+count*12 > uint64(len(data)) {
		return fallback, fallback
	}
	unit := uint32(2)
	var x, y float64
	for i := range count {
		entry := data[offset+2+i*12 : offset+14+i*12]
		tag := order.Uint16(entry[:2])
		kind := order.Uint16(entry[2:4])
		num := order.Uint32(entry[4:8])
		switch tag {
		case 282, 283:
			if kind != 5 || num != 1 {
				continue
			}
			at := uint64(order.Uint32(entry[8:12]))
			if at+8 > uint64(len(data)) {
				continue
			}
			n := order.Uint32(data[at : at+4])
			d := order.Uint32(data[at+4 : at+8])
			if n > 0 && d > 0 {
				if tag == 282 {
					x = float64(n) / float64(d)
				} else {
					y = float64(n) / float64(d)
				}
			}
		case 296:
			if kind == 3 && num == 1 {
				unit = uint32(order.Uint16(entry[8:10]))
			}
		}
	}
	if x <= 0 || y <= 0 || !finite(x) || !finite(y) {
		return fallback, fallback
	}
	switch unit {
	case 2:
	case 3:
		x, y = x*2.54, y*2.54
	case 1:
		x, y = fallback, fallback*y/x
	default:
		return fallback, fallback
	}
	if layout.Orientation >= 5 {
		x, y = y, x
	}
	origW, origH := layout.Width, layout.Height
	if layout.Orientation >= 5 {
		origW, origH = layout.Height, layout.Width
	}
	disp := layout.DisplaySize()
	if origW > 0 && origH > 0 && disp.X > 0 && disp.Y > 0 && (disp.X != origW || disp.Y != origH) {
		x *= float64(disp.X) / float64(origW)
		y *= float64(disp.Y) / float64(origH)
	}
	if x > 0 && y > 0 && finite(x) && finite(y) {
		return x, y
	}
	return fallback, fallback
}

// probeJBIG2PagesInfo 零像素扫描JBIG2段头与页面信息段提取全部页尺寸与物理分辨率，无法确定高度时返回false供回退
// 入参: ctx 取消上下文, data 完整JBIG2字节
// 返回: []jbig2.PageInfo 页面信息列表, bool 是否零像素完成解析, error 取消错误
func probeJBIG2PagesInfo(ctx context.Context, data []byte) ([]jbig2.PageInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	jbig2Sig := []byte{0x97, 0x4A, 0x42, 0x32, 0x0D, 0x0A, 0x1A, 0x0A}
	if len(data) < 9 || !bytes.HasPrefix(data, jbig2Sig) {
		return nil, false, nil
	}
	fileFlags := data[8]
	offset := 9
	if (fileFlags & 0x02) == 0 {
		offset = 13
	}
	if len(data) <= offset {
		return nil, false, nil
	}
	segData := data[offset:]
	grouped := (fileFlags & 0x01) == 0
	parseHeader := func(pos uint64) (segType uint8, dataLen uint32, nextPos uint64, ok bool) {
		total := uint64(len(segData))
		if pos+6 > total {
			return 0, 0, 0, false
		}
		segNum := binary.BigEndian.Uint32(segData[pos : pos+4])
		flags := segData[pos+4]
		segType = flags & 0x3F
		pageAssocSize := uint64(1)
		if (flags & 0x40) != 0 {
			pageAssocSize = 4
		}
		refNumSize := uint64(1)
		if segNum > 65536 {
			refNumSize = 4
		} else if segNum > 256 {
			refNumSize = 2
		}
		cur := pos + 5
		b := segData[cur]
		var refCount uint64
		if (b >> 5) == 7 {
			if cur+4 > total {
				return 0, 0, 0, false
			}
			refCount = uint64(binary.BigEndian.Uint32(segData[cur:cur+4]) & 0x1FFFFFFF)
			cur += 4
			skipRetain := (refCount + 1 + 7) / 8
			if skipRetain > total-cur {
				return 0, 0, 0, false
			}
			cur += skipRetain
		} else {
			refCount = uint64(b >> 5)
			cur++
		}
		refBytes := refCount * refNumSize
		if refBytes > total-cur {
			return 0, 0, 0, false
		}
		cur += refBytes
		if pageAssocSize+4 > total-cur {
			return 0, 0, 0, false
		}
		cur += pageAssocSize
		dataLen = binary.BigEndian.Uint32(segData[cur : cur+4])
		cur += 4
		return segType, dataLen, cur, true
	}
	parsePageInfo := func(at uint64, dataLen uint32) (jbig2.PageInfo, bool) {
		if dataLen < 19 || at+uint64(dataLen) > uint64(len(segData)) {
			return jbig2.PageInfo{}, false
		}
		w := binary.BigEndian.Uint32(segData[at : at+4])
		h := binary.BigEndian.Uint32(segData[at+4 : at+8])
		if w == 0 || w > 0x7FFFFFFF || h == 0 || h == 0xFFFFFFFF || h > 0x7FFFFFFF {
			return jbig2.PageInfo{}, false
		}
		resX := binary.BigEndian.Uint32(segData[at+8 : at+12])
		resY := binary.BigEndian.Uint32(segData[at+12 : at+16])
		pFlags := segData[at+16]
		striping := binary.BigEndian.Uint16(segData[at+17 : at+19])
		return jbig2.PageInfo{
			Width:             w,
			Height:            h,
			ResolutionX:       resX,
			ResolutionY:       resY,
			DefaultPixelValue: (pFlags & 0x04) != 0,
			IsStriped:         (striping & 0x8000) != 0,
			MaxStripeSize:     striping & 0x7FFF,
		}, true
	}
	var pages []jbig2.PageInfo
	total := uint64(len(segData))
	if grouped {
		type jb2Hdr struct {
			segType uint8
			dataLen uint32
		}
		var headers []jb2Hdr
		var pos uint64
		for pos < total {
			if len(headers)&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			segType, dataLen, nextPos, ok := parseHeader(pos)
			if !ok {
				return nil, false, nil
			}
			headers = append(headers, jb2Hdr{segType: segType, dataLen: dataLen})
			pos = nextPos
			if segType == 51 {
				break
			}
		}
		dataOffset := pos
		for i, hdr := range headers {
			if i&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			if hdr.segType == 51 {
				break
			}
			if hdr.dataLen == 0xFFFFFFFF || uint64(hdr.dataLen) > total-dataOffset {
				return nil, false, nil
			}
			if hdr.segType == 48 {
				pi, ok := parsePageInfo(dataOffset, hdr.dataLen)
				if !ok {
					return nil, false, nil
				}
				pages = append(pages, pi)
			}
			dataOffset += uint64(hdr.dataLen)
		}
	} else {
		var pos uint64
		for steps := 0; pos < total; steps++ {
			if steps&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			segType, dataLen, nextPos, ok := parseHeader(pos)
			if !ok {
				return nil, false, nil
			}
			if segType == 51 {
				break
			}
			if dataLen == 0xFFFFFFFF || uint64(dataLen) > total-nextPos {
				return nil, false, nil
			}
			if segType == 48 {
				pi, ok := parsePageInfo(nextPos, dataLen)
				if !ok {
					return nil, false, nil
				}
				pages = append(pages, pi)
			}
			pos = nextPos + uint64(dataLen)
		}
	}
	if len(pages) == 0 {
		return nil, false, nil
	}
	return pages, true, nil
}

// decodeToolImageFirstFrameContext 仅解码单页或多页图像的第0帧，避免为缩略图整本解码多页TIFF/JB2/JXR/JXL
// 入参: ctx 取消上下文, data 图像完整字节, format 规范化图像格式, dpi 默认DPI, runtime 可选运行时
// 返回: decodedToolImage 首帧图像, error 解码或取消错误
func decodeToolImageFirstFrameContext(ctx context.Context, data []byte, format string, dpi float64, runtime *Runtime) (decodedToolImage, error) {
	if err := ctx.Err(); err != nil {
		return decodedToolImage{}, err
	}
	if dpi <= 0 || !finite(dpi) {
		dpi = 96
	}
	format = NormalizeFormat(format)
	switch format {
	case FormatTIFF:
		layouts, err := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data))
		if err != nil {
			return decodedToolImage{}, err
		}
		if len(layouts) == 0 {
			return decodedToolImage{}, fmt.Errorf("empty TIFF image")
		}
		img, err := baseimage.DecodeTIFF(ctx, data, layouts[0])
		if err != nil {
			return decodedToolImage{}, err
		}
		pixels, err := baseimage.PixelDataContext(ctx, img)
		if err != nil {
			return decodedToolImage{}, err
		}
		xdpi, ydpi := readTIFFLayoutDPI(data, layouts[0], dpi)
		return decodedToolImage{image: pixels, format: FormatTIFF, xdpi: xdpi, ydpi: ydpi, singlePage: len(layouts) == 1}, nil
	case FormatJB2:
		dec, err := jbig2.NewDecoderBytesWithOptions(data, baseimage.JBIG2DecodeOptions(ctx))
		if err != nil {
			return decodedToolImage{}, err
		}
		img, err := dec.Decode()
		if err != nil {
			return decodedToolImage{}, err
		}
		xdpi, ydpi := dpi, dpi
		if doc := dec.GetDocument(); doc != nil {
			if pi, ok := doc.GetPageInfo(0); ok {
				if pi.ResolutionX > 0 {
					xdpi = float64(pi.ResolutionX) * 0.0254
				}
				if pi.ResolutionY > 0 {
					ydpi = float64(pi.ResolutionY) * 0.0254
				} else if pi.ResolutionX > 0 {
					ydpi = xdpi
				}
				if pi.ResolutionX == 0 && pi.ResolutionY > 0 {
					xdpi = ydpi
				}
			}
		}
		return decodedToolImage{image: img, format: FormatJB2, rawData: data, xdpi: xdpi, ydpi: ydpi}, nil
	case FormatJXR:
		img, info, err := baseimage.DecodeJXRWithInfoContext(ctx, data, 0, nil)
		if err != nil {
			return decodedToolImage{}, err
		}
		xdpi, ydpi := dpi, dpi
		if info.Resolution.X > 0 && info.Resolution.Y > 0 && finite(info.Resolution.X) && finite(info.Resolution.Y) {
			xdpi, ydpi = info.Resolution.X, info.Resolution.Y
		}
		return decodedToolImage{image: img, format: FormatJXR, rawData: data, xdpi: xdpi, ydpi: ydpi}, nil
	case FormatJXL:
		img, jxlInfo, err := baseimage.DecodeJXLWithInfoContext(ctx, data, 0, nil)
		if err != nil {
			return decodedToolImage{}, err
		}
		xdpi, ydpi := dpi, dpi
		if dx, dy, ok := baseimage.JXLPageDensity(jxlInfo, dpi); ok && dx > 0 && dy > 0 && finite(dx) && finite(dy) {
			xdpi, ydpi = dx, dy
		}
		oriented := jxlInfo.Orientation > jxlgo.OrientationIdentity
		return decodedToolImage{image: img, format: FormatJXL, rawData: data, xdpi: xdpi, ydpi: ydpi, oriented: oriented, singlePage: !jxlInfo.HaveAnimation}, nil
	default:
		frames, err := decodeToolImagePagesContext(ctx, data, format, dpi, runtime)
		if err != nil {
			return decodedToolImage{}, err
		}
		if len(frames) == 0 {
			return decodedToolImage{}, fmt.Errorf("empty image")
		}
		return frames[0], nil
	}
}

// decodeToolImagePagesContext 解码单页或多页图像输入为有序图像帧切片，支持多页TIFF/JBIG2/JXR、多帧JXL与SVG
// 入参: ctx 取消上下文, data 图像完整字节, format 规范化图像格式, dpi SVG或无密度图默认DPI, runtime 可选运行时
// 返回: []decodedToolImage 帧列表, error 解码或取消错误
func decodeToolImagePagesContext(ctx context.Context, data []byte, format string, dpi float64, runtime *Runtime) ([]decodedToolImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dpi <= 0 || !finite(dpi) {
		dpi = 96
	}
	format = NormalizeFormat(format)
	if format == FormatSVG {
		img, wMM, hMM, err := rasterizeSVGToImageContext(ctx, data, max(dpi, 150), runtime)
		if err != nil {
			return nil, err
		}
		b := img.Bounds().Size()
		xdpi := float64(b.X) * 25.4 / max(wMM, 1)
		ydpi := float64(b.Y) * 25.4 / max(hMM, 1)
		return []decodedToolImage{{image: img, format: FormatSVG, rawData: data, xdpi: xdpi, ydpi: ydpi}}, nil
	}
	if format == FormatTIFF {
		layouts, err := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		frames := make([]decodedToolImage, 0, len(layouts))
		for _, layout := range layouts {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			img, err := baseimage.DecodeTIFF(ctx, data, layout)
			if err != nil {
				return nil, err
			}
			pixels, err := baseimage.PixelDataContext(ctx, img)
			if err != nil {
				return nil, err
			}
			xdpi, ydpi := readTIFFLayoutDPI(data, layout, dpi)
			frames = append(frames, decodedToolImage{image: pixels, format: FormatTIFF, xdpi: xdpi, ydpi: ydpi})
		}
		return frames, nil
	}
	if format == FormatJB2 {
		dec, err := jbig2.NewDecoderBytesWithOptions(data, baseimage.JBIG2DecodeOptions(ctx))
		if err != nil {
			return nil, err
		}
		imgs, decErr := dec.DecodeAll()
		if decErr != nil {
			return nil, decErr
		}
		if len(imgs) == 0 {
			return nil, fmt.Errorf("empty JBIG2 image")
		}
		doc := dec.GetDocument()
		frames := make([]decodedToolImage, len(imgs))
		single := len(imgs) == 1
		for i, pageImg := range imgs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			xdpi, ydpi := dpi, dpi
			if doc != nil {
				if pi, ok := doc.GetPageInfo(i); ok {
					if pi.ResolutionX > 0 {
						xdpi = float64(pi.ResolutionX) * 0.0254
					}
					if pi.ResolutionY > 0 {
						ydpi = float64(pi.ResolutionY) * 0.0254
					} else if pi.ResolutionX > 0 {
						ydpi = xdpi
					}
					if pi.ResolutionX == 0 && pi.ResolutionY > 0 {
						xdpi = ydpi
					}
				}
			}
			frames[i] = decodedToolImage{image: pageImg, format: FormatJB2, rawData: data, xdpi: xdpi, ydpi: ydpi, singlePage: single}
		}
		return frames, nil
	}
	if format == FormatJXR {
		pages, err := baseimage.DecodeJXRPagesContext(ctx, data)
		if err != nil {
			return nil, err
		}
		frames := make([]decodedToolImage, len(pages))
		single := len(pages) == 1
		for i, page := range pages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			xdpi, ydpi := dpi, dpi
			if page.XDPI > 0 && page.YDPI > 0 && finite(page.XDPI) && finite(page.YDPI) {
				xdpi, ydpi = page.XDPI, page.YDPI
			}
			frames[i] = decodedToolImage{image: page.Image, format: FormatJXR, rawData: data, xdpi: xdpi, ydpi: ydpi, singlePage: single}
		}
		return frames, nil
	}
	if format == FormatJXL {
		imgs, jxlInfo, err := baseimage.DecodeJXLFramesContext(ctx, data)
		if err != nil {
			return nil, err
		}
		xdpi, ydpi := dpi, dpi
		if dx, dy, ok := baseimage.JXLPageDensity(jxlInfo, dpi); ok && dx > 0 && dy > 0 && finite(dx) && finite(dy) {
			xdpi, ydpi = dx, dy
		}
		oriented := jxlInfo.Orientation > jxlgo.OrientationIdentity
		single := len(imgs) == 1
		frames := make([]decodedToolImage, len(imgs))
		for i, frameImg := range imgs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			frames[i] = decodedToolImage{image: frameImg, format: FormatJXL, rawData: data, xdpi: xdpi, ydpi: ydpi, oriented: oriented, singlePage: single}
		}
		return frames, nil
	}
	pixels, actualFmt, err := baseimage.DecodePixelsContext(ctx, data)
	if err != nil {
		return nil, err
	}
	xdpi, ydpi := dpi, dpi
	oriented := false
	info, mErr := baseimage.PageMetadataContext(ctx, data, actualFmt, dpi)
	if mErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if mErr == nil {
		if info.Orientation > 1 {
			pixels, err = applyImageOrientationContext(ctx, pixels, info.Orientation)
			if err != nil {
				return nil, err
			}
			oriented = true
		}
		if info.XDPI > 0 && info.YDPI > 0 && finite(info.XDPI) && finite(info.YDPI) {
			xdpi, ydpi = info.XDPI, info.YDPI
		}
	}
	return []decodedToolImage{{image: pixels, format: NormalizeFormat(actualFmt), rawData: data, xdpi: xdpi, ydpi: ydpi, oriented: oriented, singlePage: true}}, nil
}

// toolImagePageSizeMM 计算图像帧按自身物理密度换算后的物理毫米尺寸
// 入参: frame 已解码图像帧, fallbackDPI 无物理密度时的回退分辨率
// 返回: float64 宽(mm), float64 高(mm)
func toolImagePageSizeMM(frame decodedToolImage, fallbackDPI float64) (float64, float64) {
	if fallbackDPI <= 0 {
		fallbackDPI = 96
	}
	xdpi, ydpi := frame.xdpi, frame.ydpi
	if xdpi <= 0 || !finite(xdpi) {
		xdpi = fallbackDPI
	}
	if ydpi <= 0 || !finite(ydpi) {
		ydpi = fallbackDPI
	}
	b := frame.image.Bounds().Size()
	return float64(b.X) * 25.4 / xdpi, float64(b.Y) * 25.4 / ydpi
}

// resizeImageFitContext 按最大边长约束等比缩放图像，原图未超限时直接返回原图
// 入参: ctx 取消上下文, src 源图像, maxSide 最大边长像素
// 返回: image.Image 缩放后图像, error 取消或缩放错误
func resizeImageFitContext(ctx context.Context, src image.Image, maxSide int) (image.Image, error) {
	if src == nil || maxSide <= 0 {
		return src, nil
	}
	b := src.Bounds().Size()
	if b.X <= maxSide && b.Y <= maxSide {
		return src, nil
	}
	var dstW, dstH int
	if b.X >= b.Y {
		dstW = maxSide
		dstH = max(1, int(math.Round(float64(b.Y)*float64(maxSide)/float64(b.X))))
	} else {
		dstH = maxSide
		dstW = max(1, int(math.Round(float64(b.X)*float64(maxSide)/float64(b.Y))))
	}
	return gfxgo.ResizeImageContext(ctx, src, dstW, dstH, gfxgo.FilterBilinear)
}

// buildToolReaderOptions 组装拼拆内部阅读OFD/PDF/Office/XPS所需的阅读器选项
// 入参: compat 兼容选项, runtime 共享运行时, cred 凭据, extra 追加选项
// 返回: []ReaderOption 完整阅读器选项列表
func buildToolReaderOptions(compat CompatibilityOptions, runtime *Runtime, cred *Credentials, extra []ReaderOption) []ReaderOption {
	opts := make([]ReaderOption, 0, len(extra)+3)
	if cred != nil {
		opts = append(opts, WithCredentials(*cred))
	}
	opts = append(opts, extra...)
	if compat != (CompatibilityOptions{}) {
		opts = append(opts, WithCompatibility(compat))
	}
	if runtime != nil {
		opts = append(opts, WithRuntime(runtime))
	}
	return opts
}

// convertOFDOutlinesToTool 递归转换OFD目录大纲为拼拆通用目录树
// 入参: elems OFD大纲节点列表, level 当前层级(从1开始), pageIndexByID 页标识到1基页码映射
// 返回: []OutlineNode 通用目录树
func convertOFDOutlinesToTool(elems []OutlineElem, level int, pageIndexByID map[string]int) []OutlineNode {
	if len(elems) == 0 {
		return nil
	}
	out := make([]OutlineNode, 0, len(elems))
	for _, el := range elems {
		page := 0
		for _, act := range el.Actions {
			if act.Goto != nil && act.Goto.Dest != nil {
				if idx, ok := pageIndexByID[editorResourceID(act.Goto.Dest.PageID)]; ok {
					page = idx
					break
				}
			}
		}
		node := OutlineNode{
			Title:    strings.TrimSpace(el.Title),
			Page:     page,
			Level:    level,
			Children: convertOFDOutlinesToTool(el.OutlineElem, level+1, pageIndexByID),
		}
		if node.Title != "" || len(node.Children) > 0 {
			out = append(out, node)
		}
	}
	return out
}

// ProbeSource 探测文档或图像源的格式、页数、子文档数、每页尺寸及目录树，优先解析头信息并在多帧JXL或JBIG2时按需解码帧尺寸
// 入参: ctx 取消上下文, input 待探测输入源, options 探测与解密选项
// 返回: SourceInfo 源文件元信息, error 探测或取消错误
func ProbeSource(ctx context.Context, input *Input, options ProbeOptions) (SourceInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SourceInfo{}, err
	}
	if input == nil {
		return SourceInfo{}, fmt.Errorf("missing input")
	}
	effRuntime, effCompat, password, decrypter, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return SourceInfo{}, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
	format, err := detectToolFormatContext(ctx, input, options.InputFormat, readerOpts...)
	if err != nil {
		return SourceInfo{}, err
	}
	info := SourceInfo{
		Format:        format,
		IsImage:       isToolImageFormat(format),
		DocumentCount: 1,
		Bytes:         input.Size(),
	}
	if info.IsImage {
		if format != FormatSVG && format != FormatTIFF && format != FormatJB2 && format != FormatJXR && format != FormatJXL {
			head, hErr := readInputHeadContext(ctx, input, 256<<10)
			if hErr != nil {
				return SourceInfo{}, hErr
			}
			probeSingle := func(buf []byte) (SourceInfo, bool, error) {
				cfg, actualFmt, err := baseimage.DecodeConfigDataContext(ctx, buf)
				if err != nil {
					if ctx.Err() != nil {
						return SourceInfo{}, false, ctx.Err()
					}
					return SourceInfo{}, false, err
				}
				wPx, hPx := cfg.Width, cfg.Height
				xdpi, ydpi := 96.0, 96.0
				pInfo, mErr := baseimage.PageMetadataContext(ctx, buf, actualFmt, 96)
				if mErr != nil && ctx.Err() != nil {
					return SourceInfo{}, false, ctx.Err()
				}
				if mErr == nil {
					if pInfo.Orientation >= 5 && pInfo.Orientation <= 8 {
						wPx, hPx = hPx, wPx
					}
					if pInfo.XDPI > 0 && pInfo.YDPI > 0 && finite(pInfo.XDPI) && finite(pInfo.YDPI) {
						xdpi, ydpi = pInfo.XDPI, pInfo.YDPI
					}
				}
				out := info
				out.Pages = 1
				out.PageSizes = []PageSizeInfo{{
					WidthMM:     float64(wPx) * 25.4 / xdpi,
					HeightMM:    float64(hPx) * 25.4 / ydpi,
					PixelWidth:  wPx,
					PixelHeight: hPx,
				}}
				return out, true, nil
			}
			if res, ok, pErr := probeSingle(head); ok {
				return res, nil
			} else if ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			} else if int64(len(head)) >= input.Size() {
				return SourceInfo{}, pErr
			}
			data, err := readInputBytesContext(ctx, input)
			if err != nil {
				return SourceInfo{}, err
			}
			res, ok, pErr := probeSingle(data)
			if !ok {
				return SourceInfo{}, pErr
			}
			return res, nil
		}
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return SourceInfo{}, err
		}
		if format == FormatSVG {
			wMM, hMM := measureSVGDimensionsMM(data)
			info.Pages = 1
			info.PageSizes = []PageSizeInfo{{WidthMM: wMM, HeightMM: hMM}}
			return info, nil
		}
		if format == FormatTIFF {
			layouts, err := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data))
			if err != nil {
				return SourceInfo{}, err
			}
			info.Pages = len(layouts)
			info.PageSizes = make([]PageSizeInfo, 0, len(layouts))
			for _, l := range layouts {
				if err := ctx.Err(); err != nil {
					return SourceInfo{}, err
				}
				sz := l.DisplaySize()
				xdpi, ydpi := readTIFFLayoutDPI(data, l, 96.0)
				info.PageSizes = append(info.PageSizes, PageSizeInfo{
					WidthMM:     float64(sz.X) * 25.4 / xdpi,
					HeightMM:    float64(sz.Y) * 25.4 / ydpi,
					PixelWidth:  sz.X,
					PixelHeight: sz.Y,
				})
			}
			return info, nil
		}
		if format == FormatJB2 {
			if pagesInfo, ok, pErr := probeJBIG2PagesInfo(ctx, data); pErr != nil {
				return SourceInfo{}, pErr
			} else if ok {
				info.Pages = len(pagesInfo)
				info.PageSizes = make([]PageSizeInfo, 0, len(pagesInfo))
				for _, pi := range pagesInfo {
					xdpi, ydpi := 96.0, 96.0
					if pi.ResolutionX > 0 {
						xdpi = float64(pi.ResolutionX) * 0.0254
					}
					if pi.ResolutionY > 0 {
						ydpi = float64(pi.ResolutionY) * 0.0254
					} else if pi.ResolutionX > 0 {
						ydpi = xdpi
					}
					if pi.ResolutionX == 0 && pi.ResolutionY > 0 {
						xdpi = ydpi
					}
					wPx, hPx := int(pi.Width), int(pi.Height)
					info.PageSizes = append(info.PageSizes, PageSizeInfo{
						WidthMM:     float64(wPx) * 25.4 / xdpi,
						HeightMM:    float64(hPx) * 25.4 / ydpi,
						PixelWidth:  wPx,
						PixelHeight: hPx,
					})
				}
				return info, nil
			}
			frames, err := decodeToolImagePagesContext(ctx, data, format, 96, options.Runtime)
			if err != nil {
				return SourceInfo{}, err
			}
			info.Pages = len(frames)
			info.PageSizes = make([]PageSizeInfo, 0, len(frames))
			for _, f := range frames {
				wMM, hMM := toolImagePageSizeMM(f, 96)
				sz := f.image.Bounds().Size()
				info.PageSizes = append(info.PageSizes, PageSizeInfo{WidthMM: wMM, HeightMM: hMM, PixelWidth: sz.X, PixelHeight: sz.Y})
			}
			return info, nil
		}
		if format == FormatJXR {
			pages, err := baseimage.ReadJXRPagesInfoContext(ctx, data)
			if err != nil {
				return SourceInfo{}, err
			}
			info.Pages = len(pages)
			info.PageSizes = make([]PageSizeInfo, 0, len(pages))
			for _, p := range pages {
				xdpi, ydpi := 96.0, 96.0
				if p.XDPI > 0 && p.YDPI > 0 && finite(p.XDPI) && finite(p.YDPI) {
					xdpi, ydpi = p.XDPI, p.YDPI
				}
				info.PageSizes = append(info.PageSizes, PageSizeInfo{
					WidthMM:     float64(p.Width) * 25.4 / xdpi,
					HeightMM:    float64(p.Height) * 25.4 / ydpi,
					PixelWidth:  p.Width,
					PixelHeight: p.Height,
				})
			}
			return info, nil
		}
		if format == FormatJXL {
			jxlInfo, err := baseimage.DecodeJXLInfoContext(ctx, data)
			if err != nil {
				return SourceInfo{}, err
			}
			xdpi, ydpi := 96.0, 96.0
			if dx, dy, ok := baseimage.JXLPageDensity(jxlInfo, 96); ok && dx > 0 && dy > 0 && finite(dx) && finite(dy) {
				xdpi, ydpi = dx, dy
			}
			if jxlInfo.HaveAnimation {
				frames, _, fErr := baseimage.DecodeJXLFramesContext(ctx, data)
				if fErr != nil {
					return SourceInfo{}, fErr
				}
				info.Pages = len(frames)
				info.PageSizes = make([]PageSizeInfo, 0, len(frames))
				for _, f := range frames {
					sz := f.Bounds().Size()
					info.PageSizes = append(info.PageSizes, PageSizeInfo{
						WidthMM:     float64(sz.X) * 25.4 / xdpi,
						HeightMM:    float64(sz.Y) * 25.4 / ydpi,
						PixelWidth:  sz.X,
						PixelHeight: sz.Y,
					})
				}
				return info, nil
			}
			wPx, hPx := jxlInfo.Width, jxlInfo.Height
			if wPx <= 0 || hPx <= 0 {
				wPx, hPx = jxlInfo.CodedWidth, jxlInfo.CodedHeight
				if jxlInfo.Orientation >= jxlgo.OrientationTranspose {
					wPx, hPx = hPx, wPx
				}
			} else if jxlInfo.Orientation >= jxlgo.OrientationTranspose && jxlInfo.CodedWidth > 0 && jxlInfo.CodedHeight > 0 && jxlInfo.CodedWidth != jxlInfo.CodedHeight && wPx == jxlInfo.CodedWidth && hPx == jxlInfo.CodedHeight {
				wPx, hPx = hPx, wPx
			}
			info.Pages = 1
			info.PageSizes = []PageSizeInfo{{
				WidthMM:     float64(wPx) * 25.4 / xdpi,
				HeightMM:    float64(hPx) * 25.4 / ydpi,
				PixelWidth:  wPx,
				PixelHeight: hPx,
			}}
			return info, nil
		}
		return SourceInfo{}, fmt.Errorf("unsupported image format %q", format)
	}
	switch format {
	case FormatOFD:
		if options.DocumentIndex < 0 {
			return SourceInfo{}, fmt.Errorf("document index %d out of range", options.DocumentIndex)
		}
		if options.DocumentIndex > 0 {
			readerOpts = append(readerOpts, WithDocumentIndex(options.DocumentIndex))
		}
		rd, err := NewReaderContext(ctx, input, readerOpts...)
		if err != nil {
			return SourceInfo{}, err
		}
		defer rd.Close()
		info.DocumentCount = max(1, rd.DocumentCount())
		info.Encrypted = rd.encryption != nil
		doc, err := rd.docStructureContext(ctx)
		if err != nil {
			return SourceInfo{}, err
		}
		info.Pages = len(doc.Pages.Page)
		pageIndexByID := make(map[string]int, len(doc.Pages.Page))
		for i, p := range doc.Pages.Page {
			pageIndexByID[editorResourceID(p.ID)] = i + 1
		}
		areas, err := rd.PageAreasContext(ctx, doc.Pages.Page)
		if err != nil {
			if ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
			info.PageSizes = make([]PageSizeInfo, len(doc.Pages.Page))
			for i := range info.PageSizes {
				info.PageSizes[i] = PageSizeInfo{WidthMM: 210, HeightMM: 297}
			}
		} else {
			info.PageSizes = make([]PageSizeInfo, len(areas))
			for i, a := range areas {
				box := a.PhysicalBox
				if box == "" {
					box = doc.CommonData.PageArea.PhysicalBox
				}
				if parsed, pErr := ParseBox(box); pErr == nil && parsed.W > 0 && parsed.H > 0 {
					info.PageSizes[i] = PageSizeInfo{WidthMM: parsed.W, HeightMM: parsed.H}
				} else {
					info.PageSizes[i] = PageSizeInfo{WidthMM: 210, HeightMM: 297}
				}
			}
		}
		outlines, oErr := rd.OutlinesContext(ctx)
		if oErr != nil {
			if ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
		} else if len(outlines) > 0 {
			info.Outlines = convertOFDOutlinesToTool(outlines, 1, pageIndexByID)
		}
		return info, ctx.Err()
	case FormatPDF:
		pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: options.Runtime.pdfMaxStreamBytes()}
		if len(password) > 0 {
			pdfOpts.Password = slices.Clone(password)
			defer clear(pdfOpts.Password)
			pdfOpts.PasswordUTF8 = options.PasswordUTF8
		}
		rd, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfOpts)
		if err != nil {
			return SourceInfo{}, wrapPDFOpenError(err, len(password) > 0)
		}
		defer rd.Close()
		info.Encrypted = rd.Encryption() != nil
		pageByRef := make(map[pdfgo.Reference]int)
		var pageSizes []PageSizeInfo
		if err := rd.WalkPages(ctx, func(i int, pg *pdfgo.Page) error {
			pageByRef[pg.Reference] = i + 1
			box := pg.CropBox
			bw, bh := box.XMax-box.XMin, box.YMax-box.YMin
			if bw <= 0 || bh <= 0 {
				box = pg.MediaBox
				bw, bh = box.XMax-box.XMin, box.YMax-box.YMin
			}
			wMM, hMM := 210.0, 297.0
			if bw > 0 && bh > 0 {
				unit := pg.UserUnit
				if unit <= 0 {
					unit = 1
				}
				wMM = bw * unit * 25.4 / 72.0
				hMM = bh * unit * 25.4 / 72.0
				if rot := normalizeRotationDegrees(pg.Rotation); rot == 90 || rot == 270 {
					wMM, hMM = hMM, wMM
				}
			}
			pageSizes = append(pageSizes, PageSizeInfo{WidthMM: wMM, HeightMM: hMM})
			return nil
		}); err != nil {
			return SourceInfo{}, err
		}
		info.Pages = len(pageSizes)
		info.PageSizes = pageSizes
		var outlines []OutlineNode
		if oErr := rd.WalkOutlines(ctx, func(level int, item pdfgo.OutlineItem) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			page := 0
			if item.Destination != nil {
				dest, dErr := rd.ReadDestination(ctx, item.Destination)
				if dErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
				} else if pNo, ok := pageByRef[dest.Page]; ok {
					page = pNo
				}
			}
			outlines = append(outlines, OutlineNode{Title: strings.TrimSpace(item.Title), Page: page, Level: level + 1})
			return nil
		}); oErr != nil && ctx.Err() != nil {
			return SourceInfo{}, ctx.Err()
		}
		info.Outlines = nestFlatOutlines(outlines)
		return info, ctx.Err()
	case FormatXPS, FormatOXPS:
		xpsOpts := xpsgo.DefaultReaderOptions()
		options.Runtime.applyXPSLimits(&xpsOpts.Limits)
		pkg, err := xpsgo.NewReader(ctx, input, input.Size(), &xpsOpts)
		if err != nil {
			return SourceInfo{}, err
		}
		defer pkg.Close()
		info.DocumentCount = max(1, pkg.DocumentCount())
		docIdx := options.DocumentIndex
		if docIdx < 0 || docIdx >= info.DocumentCount {
			return SourceInfo{}, fmt.Errorf("document index %d out of range", options.DocumentIndex)
		}
		doc, err := pkg.Document(docIdx)
		if err != nil {
			return SourceInfo{}, err
		}
		pages := len(doc.Pages)
		info.Pages = pages
		info.PageSizes = make([]PageSizeInfo, pages)
		baseOffset := 0
		for d := range docIdx {
			if err := ctx.Err(); err != nil {
				return SourceInfo{}, err
			}
			prevDoc, dErr := pkg.Document(d)
			if dErr != nil {
				return SourceInfo{}, dErr
			}
			baseOffset += len(prevDoc.Pages)
		}
		pageNoByPart := make(map[string]int, pages)
		for i, pgRef := range doc.Pages {
			if p := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(pgRef.Part)), "/"); p != "" {
				pageNoByPart[strings.ToLower(p)] = i + 1
			}
		}
		for i := range pages {
			if err := ctx.Err(); err != nil {
				return SourceInfo{}, err
			}
			hdr, pErr := pkg.PageHeader(ctx, baseOffset+i)
			if pErr != nil && ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
			if pErr == nil && hdr != nil && hdr.Width > 0 && hdr.Height > 0 {
				info.PageSizes[i] = PageSizeInfo{WidthMM: hdr.Width * 25.4 / 96.0, HeightMM: hdr.Height * 25.4 / 96.0}
			} else {
				info.PageSizes[i] = PageSizeInfo{WidthMM: 210, HeightMM: 297}
			}
		}
		if ds, dsErr := pkg.DocumentStructure(ctx, docIdx); dsErr == nil && ds != nil && ds.Outline != nil && len(ds.Outline.Entries) > 0 {
			var flat []OutlineNode
			baseDir := path.Dir("/" + strings.TrimPrefix(strings.TrimSpace(ds.Part), "/"))
			for _, entry := range ds.Outline.Entries {
				title := strings.TrimSpace(entry.Description)
				if title == "" {
					continue
				}
				page := 0
				if target := strings.TrimSpace(entry.Target); target != "" {
					partPath, _, _ := strings.Cut(target, "#")
					if partPath != "" {
						resolved := partPath
						if !strings.HasPrefix(resolved, "/") {
							resolved = path.Join(baseDir, resolved)
						}
						resolved = strings.TrimPrefix(path.Clean(resolved), "/")
						if pNo, ok := pageNoByPart[strings.ToLower(resolved)]; ok {
							page = pNo
						}
					}
				}
				lvl := int(entry.Level)
				if lvl <= 0 {
					lvl = 1
				}
				flat = append(flat, OutlineNode{Title: title, Page: page, Level: lvl})
			}
			info.Outlines = nestFlatOutlines(flat)
		} else if dsErr != nil && ctx.Err() != nil {
			return SourceInfo{}, ctx.Err()
		}
		return info, ctx.Err()
	case FormatDOCX, FormatXLSX, FormatPPTX:
		encInfo, encErr := ooxgo.DetectEncryptionContext(ctx, input, input.Size())
		if encErr != nil {
			if ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
			if errors.Is(encErr, context.Canceled) || errors.Is(encErr, context.DeadlineExceeded) {
				return SourceInfo{}, encErr
			}
		}
		if encErr == nil && encInfo != nil {
			info.Encrypted = encInfo.PasswordProtected || encInfo.CertificateProtected
		}
		ooxOpts := ooxBuildOpenOptions(options.Runtime, input, password, decrypter, false, false, options.OOXImport.IncludeNotesSlides, options.OOXImport, nil, ooxgo.FontOptions{}, false, nil)
		rd, err := ooxgo.OpenContext(ctx, input, input.Size(), ooxOpts...)
		if err != nil {
			if ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
			return SourceInfo{}, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
		}
		defer rd.Close()
		pages, err := rd.PageCount(ctx)
		if err != nil {
			return SourceInfo{}, err
		}
		info.Pages = pages
		info.PageSizes = make([]PageSizeInfo, pages)
		for i := range pages {
			if err := ctx.Err(); err != nil {
				return SourceInfo{}, err
			}
			pi, pErr := rd.PageInfo(ctx, i)
			if pErr != nil && ctx.Err() != nil {
				return SourceInfo{}, ctx.Err()
			}
			if pErr == nil && pi.Width > 0 && pi.Height > 0 {
				info.PageSizes[i] = PageSizeInfo{WidthMM: pi.Width * 25.4 / 72.0, HeightMM: pi.Height * 25.4 / 72.0}
			} else {
				info.PageSizes[i] = PageSizeInfo{WidthMM: 210, HeightMM: 297}
			}
		}
		outlines, oErr := rd.Outlines(ctx)
		if oErr != nil && ctx.Err() != nil {
			return SourceInfo{}, ctx.Err()
		}
		if oErr == nil && len(outlines) > 0 {
			info.Outlines = convertOOXOutlinesToTool(outlines, 1)
		}
		return info, ctx.Err()
	default:
		return SourceInfo{}, fmt.Errorf("unsupported format %q", format)
	}
}

// convertOOXOutlinesToTool 递归转换Office大纲条目为通用拼拆目录树
// 入参: items Office大纲节点列表, defaultLevel 默认层级
// 返回: []OutlineNode 通用目录树
func convertOOXOutlinesToTool(items []ooxgo.OutlineItem, defaultLevel int) []OutlineNode {
	if len(items) == 0 {
		return nil
	}
	out := make([]OutlineNode, 0, len(items))
	for _, it := range items {
		lvl := it.Level
		if lvl <= 0 {
			lvl = defaultLevel
		}
		page := 0
		if it.Page >= 0 {
			page = it.Page + 1
		}
		out = append(out, OutlineNode{
			Title:    strings.TrimSpace(it.Title),
			Page:     page,
			Level:    lvl,
			Children: convertOOXOutlinesToTool(it.Children, lvl+1),
		})
	}
	return out
}

// nestFlatOutlines 将按层级顺序排列的扁平目录节点还原为嵌套树形结构
// 入参: flat 按遍历序排列的目录节点切片
// 返回: []OutlineNode 树形目录节点切片
func nestFlatOutlines(flat []OutlineNode) []OutlineNode {
	if len(flat) == 0 {
		return nil
	}
	var roots []OutlineNode
	type stackFrame struct {
		level int
		ptr   *OutlineNode
	}
	var stack []stackFrame
	for _, raw := range flat {
		node := raw
		if node.Level <= 0 {
			node.Level = 1
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= node.Level {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			roots = append(roots, node)
			stack = append(stack, stackFrame{level: node.Level, ptr: &roots[len(roots)-1]})
		} else {
			parent := stack[len(stack)-1].ptr
			parent.Children = append(parent.Children, node)
			stack = append(stack, stackFrame{level: node.Level, ptr: &parent.Children[len(parent.Children)-1]})
		}
	}
	return roots
}

// RenderThumbnail 按需渲染任意文档或图像源指定页的缩略图，返回PNG字节与固定image/png MIME类型
// 入参: ctx 取消上下文, input 源输入, pageIndex 零基页码, options 缩略图与解码参数
// 返回: []byte PNG缩略图字节, string MIME类型("image/png"), error 渲染或取消错误
func RenderThumbnail(ctx context.Context, input *Input, pageIndex int, options ThumbnailOptions) ([]byte, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if input == nil {
		return nil, "", fmt.Errorf("missing input")
	}
	if pageIndex < 0 {
		return nil, "", fmt.Errorf("page index out of range")
	}
	maxSide := options.MaxSide
	if maxSide <= 0 {
		maxSide = 220
	}
	effRuntime, effCompat, _, _, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return nil, "", err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
	format, err := detectToolFormatContext(ctx, input, options.InputFormat, readerOpts...)
	if err != nil {
		return nil, "", err
	}
	var rendered image.Image
	if isToolImageFormat(format) {
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return nil, "", err
		}
		if format == FormatTIFF {
			layouts, lErr := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data))
			if lErr != nil {
				return nil, "", lErr
			}
			if pageIndex >= len(layouts) {
				return nil, "", fmt.Errorf("page index %d out of range (%d)", pageIndex, len(layouts))
			}
			img, dErr := baseimage.DecodeTIFF(ctx, data, layouts[pageIndex])
			if dErr != nil {
				return nil, "", dErr
			}
			rendered, err = baseimage.PixelDataContext(ctx, img)
			if err != nil {
				return nil, "", err
			}
		} else if pageIndex == 0 {
			frame, dErr := decodeToolImageFirstFrameContext(ctx, data, format, 96, options.Runtime)
			if dErr != nil {
				return nil, "", dErr
			}
			rendered = frame.image
		} else {
			frames, dErr := decodeToolImagePagesContext(ctx, data, format, 96, options.Runtime)
			if dErr != nil {
				return nil, "", dErr
			}
			if pageIndex >= len(frames) {
				return nil, "", fmt.Errorf("page index %d out of range (%d)", pageIndex, len(frames))
			}
			rendered = frames[pageIndex].image
		}
	} else {
		rendered, err = renderToolDocumentPageImage(ctx, input, format, pageIndex, 72, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, nil, options.ReaderOptions, options.RendererOptions, options.OOXImport)
		if err != nil {
			return nil, "", err
		}
	}
	scaled, err := resizeImageFitContext(ctx, rendered, maxSide)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	if err := pdfgo.EncodePNG(ctx, &buf, scaled); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/png", nil
}

// renderOFDReaderPagesOrdered 复用OFD渲染器按原序渲染指定页，多页时自动使用Renderer.Fork有界滑窗并发
// 入参: ctx 取消上下文, rd OFD阅读器, indices 待渲染零基页码切片, dpi 渲染DPI, backends 可选渲染后端, rendererOpts 附加渲染选项, onPage 顺序消费回调
// 返回: error 渲染、回调或取消错误
func renderOFDReaderPagesOrdered(ctx context.Context, rd *Reader, indices []int, dpi float64, backends *RenderBackends, rendererOpts []RendererOption, onPage func(pos, pageIndex int, img image.Image) error) error {
	if len(indices) == 0 {
		return ctx.Err()
	}
	renOpts := make([]RendererOption, 0, len(rendererOpts)+2)
	renOpts = append(renOpts, rendererOpts...)
	if backends != nil {
		renOpts = append(renOpts, WithRenderBackends(*backends))
	}
	renOpts = append(renOpts, WithDPI(dpi))
	ren := NewRenderer(rd, renOpts...)
	defer ren.Close()
	workers := min(conversionWorkers(ctx), 8, len(indices))
	if workers <= 1 {
		for pos, pi := range indices {
			if err := ctx.Err(); err != nil {
				return err
			}
			img, rErr := ren.RenderPageToImageContext(ctx, pi)
			if rErr != nil {
				return rErr
			}
			if err := onPage(pos, pi, img); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	type renderSlot struct {
		img image.Image
		err error
	}
	window := min(len(indices), workers*2)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	forks := make([]*Renderer, 0, workers)
	for range workers {
		f, fErr := ren.Fork(runCtx)
		if fErr != nil {
			for _, opened := range forks {
				_ = opened.Close()
			}
			for pos, pi := range indices {
				if err := ctx.Err(); err != nil {
					return err
				}
				img, rErr := ren.RenderPageToImageContext(ctx, pi)
				if rErr != nil {
					return rErr
				}
				if err := onPage(pos, pi, img); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
		forks = append(forks, f)
	}
	defer func() {
		for _, opened := range forks {
			_ = opened.Close()
		}
	}()
	jobs := make(chan int, window)
	slots := make([]chan renderSlot, window)
	for i := range slots {
		slots[i] = make(chan renderSlot, 1)
	}
	var wg sync.WaitGroup
	for _, workerRen := range forks {
		wg.Add(1)
		go func(wRen *Renderer) {
			defer wg.Done()
			for pos := range jobs {
				if err := runCtx.Err(); err != nil {
					slots[pos%window] <- renderSlot{err: err}
					continue
				}
				img, err := wRen.RenderPageToImageContext(runCtx, indices[pos])
				slots[pos%window] <- renderSlot{img: img, err: err}
			}
		}(workerRen)
	}
	submitted := 0
	for submitted < window {
		jobs <- submitted
		submitted++
	}
	var firstErr error
	for pos := range indices {
		res := <-slots[pos%window]
		if firstErr == nil && res.err != nil {
			firstErr = res.err
			cancel()
		}
		if firstErr == nil {
			if cbErr := onPage(pos, indices[pos], res.img); cbErr != nil {
				firstErr = cbErr
				cancel()
			}
		}
		if submitted < len(indices) {
			if firstErr != nil {
				break
			}
			jobs <- submitted
			submitted++
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// renderToolDocumentPagesContext 单次打开或转换源文档并复用渲染器按序渲染所选页面，消除多页重复转换开销
// 入参: ctx 取消上下文, input 源输入, format 规范化文档格式, indices 零基页码列表, dpi 目标DPI, docIdx 文档索引, cred 凭据, pwdUTF8 PDF UTF-8口令, compat 兼容配置, runtime 运行时, backends 可选渲染后端, readerOpts 附加阅读器选项, rendererOpts 附加渲染器选项, ooxImport Office导入选项, onPage 每页渲染回调
// 返回: error 渲染、回调或取消错误
func renderToolDocumentPagesContext(ctx context.Context, input *Input, format string, indices []int, dpi float64, docIdx int, cred *Credentials, pwdUTF8 bool, compat CompatibilityOptions, runtime *Runtime, backends *RenderBackends, readerOpts []ReaderOption, rendererOpts []RendererOption, ooxImport OOXImportOptions, onPage func(pos, pageIndex int, img image.Image) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(indices) == 0 {
		return nil
	}
	if !finite(dpi) {
		return fmt.Errorf("invalid DPI")
	}
	if dpi <= 0 {
		dpi = 150
	}
	effRuntime, effCompat, password, _, cleanupOpts, err := resolveToolExecutionOptions(runtime, compat, cred, readerOpts)
	if err != nil {
		return err
	}
	defer cleanupOpts()
	if format == FormatPDF {
		maxPage := -1
		needed := make(map[int]struct{}, len(indices))
		for _, pi := range indices {
			if pi < 0 {
				return fmt.Errorf("page index %d out of range", pi)
			}
			needed[pi] = struct{}{}
			if pi > maxPage {
				maxPage = pi
			}
		}
		pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: effRuntime.pdfMaxStreamBytes()}
		if len(password) > 0 {
			pdfOpts.Password = slices.Clone(password)
			defer clear(pdfOpts.Password)
			pdfOpts.PasswordUTF8 = pwdUTF8
		}
		rd, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfOpts)
		if err != nil {
			return wrapPDFOpenError(err, len(password) > 0)
		}
		defer rd.Close()
		selectedPages := make(map[int]*pdfgo.Page, len(needed))
		if err := rd.WalkPages(ctx, func(i int, pg *pdfgo.Page) error {
			if _, ok := needed[i]; ok {
				selectedPages[i] = pg
			}
			if i >= maxPage {
				return errStopToolPDFWalk
			}
			return nil
		}); err != nil && !errors.Is(err, errStopToolPDFWalk) {
			return err
		}
		for pos, pi := range indices {
			if err := ctx.Err(); err != nil {
				return err
			}
			pg := selectedPages[pi]
			if pg == nil {
				return fmt.Errorf("page index %d out of range", pi)
			}
			img, rErr := rd.RenderPageImage(ctx, pg, pdfgo.RenderOptions{DPI: dpi})
			if rErr != nil {
				return rErr
			}
			if err := onPage(pos, pi, img); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if format == FormatOFD {
		if docIdx < 0 {
			return fmt.Errorf("document index %d out of range", docIdx)
		}
		opts := buildToolReaderOptions(effCompat, effRuntime, cred, readerOpts)
		if docIdx > 0 {
			opts = append(opts, WithDocumentIndex(docIdx))
		}
		rd, err := NewReaderContext(ctx, input, opts...)
		if err != nil {
			return err
		}
		defer rd.Close()
		return renderOFDReaderPagesOrdered(ctx, rd, indices, dpi, backends, rendererOpts, onPage)
	}
	seenPages := make(map[int]struct{}, len(indices))
	uniquePages := make([]int, 0, len(indices))
	for _, pi := range indices {
		if _, exists := seenPages[pi]; !exists {
			seenPages[pi] = struct{}{}
			uniquePages = append(uniquePages, pi)
		}
	}
	slices.Sort(uniquePages)
	rd, remap, cleanup, err := openToolOFDReader(ctx, input, format, docIdx, cred, pwdUTF8, effCompat, effRuntime, readerOpts, ooxImport, backends, rendererOpts, uniquePages, false, false, true)
	if err != nil {
		return err
	}
	defer cleanup()
	mappedIndices := make([]int, len(indices))
	for i, pi := range indices {
		if remap != nil {
			mappedIndices[i] = remap[pi]
		} else {
			mappedIndices[i] = pi
		}
	}
	return renderOFDReaderPagesOrdered(ctx, rd, mappedIndices, dpi, backends, rendererOpts, func(pos, _ int, img image.Image) error {
		return onPage(pos, indices[pos], img)
	})
}

// renderToolDocumentPageImage 将文档源指定页按目标DPI渲染为像素图像，支持OFD/PDF/XPS/Office全格式
// 入参: ctx 取消上下文, input 源输入, format 规范化文档格式, pageIndex 零基页码, dpi 目标DPI, docIdx 文档索引, cred 凭据, pwdUTF8 PDF UTF-8口令, compat 兼容配置, runtime 运行时, backends 可选渲染后端, readerOpts 附加阅读器选项, rendererOpts 附加渲染器选项, ooxImport Office导入选项
// 返回: image.Image 渲染像素图像, error 渲染或取消错误
func renderToolDocumentPageImage(ctx context.Context, input *Input, format string, pageIndex int, dpi float64, docIdx int, cred *Credentials, pwdUTF8 bool, compat CompatibilityOptions, runtime *Runtime, backends *RenderBackends, readerOpts []ReaderOption, rendererOpts []RendererOption, ooxImport OOXImportOptions) (image.Image, error) {
	var result image.Image
	err := renderToolDocumentPagesContext(ctx, input, format, []int{pageIndex}, dpi, docIdx, cred, pwdUTF8, compat, runtime, backends, readerOpts, rendererOpts, ooxImport, func(_, _ int, img image.Image) error {
		result = img
		return nil
	})
	return result, err
}

// isKnownToolFileExtension 判断扩展名（含或不含前导点）是否属于已知文档、图像或压缩包后缀
// 入参: ext 原始扩展名
// 返回: bool 是否为已知后缀
func isKnownToolFileExtension(ext string) bool {
	switch NormalizeFormat(ext) {
	case FormatOFD, FormatPDF, FormatXPS, FormatOXPS,
		FormatDOCX, FormatXLSX, FormatPPTX,
		FormatHTML, FormatTXT, "zip",
		FormatPNG, FormatJPG, FormatGIF, FormatWebP, FormatBMP, FormatTIFF,
		FormatJB2, FormatJP2, FormatJXL, FormatJXR, FormatSVG:
		return true
	default:
		return false
	}
}

// isWindowsReservedDeviceName 判断文件名首段是否命中Windows保留设备名
// 入参: name 清洗后的基础文件名
// 返回: bool 是否为Windows保留设备名
func isWindowsReservedDeviceName(name string) bool {
	head, _, _ := strings.Cut(strings.TrimSpace(name), ".")
	upper := strings.ToUpper(strings.TrimSpace(head))
	switch upper {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// sanitizeToolFileStem 清理文件名中的非法路径字符，仅剥离已知文档/图像后缀并规避Windows保留设备名
// 入参: name 原始名称, fallback 空名回退词
// 返回: string 干净的基础文件名
func sanitizeToolFileStem(name, fallback string) string {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if base == "" || base == "." || base == "/" {
		return fallback
	}
	ext := path.Ext(base)
	if ext != "" && isKnownToolFileExtension(ext) {
		base = base[:len(base)-len(ext)]
	}
	var b strings.Builder
	for _, r := range base {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			b.WriteByte('_')
		default:
			if r >= 0x20 {
				b.WriteRune(r)
			}
		}
	}
	clean := strings.Trim(strings.TrimSpace(b.String()), ".")
	if clean == "" || strings.Trim(clean, "_") == "" {
		return fallback
	}
	if isWindowsReservedDeviceName(clean) {
		clean = "_" + clean
	}
	return clean
}

// dedupToolFileName 对文件名集合执行不区分大小写的无冲突去重并登记最终结果
// 入参: used 已占用小写名称集合, name 候选文件名主干
// 返回: string 唯一文件名主干
func dedupToolFileName(used map[string]bool, name string) string {
	cand := name
	for seq := 2; used[strings.ToLower(cand)]; seq++ {
		cand = fmt.Sprintf("%s_%d", name, seq)
	}
	used[strings.ToLower(cand)] = true
	return cand
}

// isToolCompressionUnchanged 判断压缩配置是否完全未启用压缩、重质量或降采样干预
// 入参: comp 压缩配置
// 返回: bool 是否可走无损直通快路径
func isToolCompressionUnchanged(comp CompressionOptions) bool {
	return comp.Mode == CompressionUnchanged && comp.Quality == 0 && comp.MaxDPI == 0
}

// Merge 将多个异构文档与全格式图像按队列或显式页面编排合并为单一输出流
// 支持OFD/PDF/XPS/OXPS与多页TIFF/JXR/JB2输出、双面偶页补白、连续页码、纸张归一化与OFD多文档保签合并
// 入参: ctx 取消上下文, items 待合并输入项列表, output 目标输出流, options 合并选项
// 返回: MergeReport 合并报告, error 合并、写出或取消错误
func Merge(ctx context.Context, items []MergeItem, output io.Writer, options MergeOptions) (MergeReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MergeReport{}, err
	}
	if len(items) == 0 && len(options.PagePlan) == 0 {
		return MergeReport{}, fmt.Errorf("at least one merge input is required")
	}
	if output == nil {
		return MergeReport{}, fmt.Errorf("missing output writer")
	}
	outFmt := NormalizeFormat(options.OutputFormat)
	if outFmt == "" {
		outFmt = FormatOFD
	}
	switch outFmt {
	case FormatOFD, FormatPDF, FormatXPS, FormatOXPS, FormatTIFF, FormatJB2, FormatJXR:
	default:
		return MergeReport{}, fmt.Errorf("unsupported merge output format %q", options.OutputFormat)
	}
	if len(options.OutputPassword) > 0 && !formatSupportsPasswordEncryption(outFmt) {
		return MergeReport{}, fmt.Errorf("output format %s does not support encryption: %w", outFmt, ErrEncryptionPolicyRequired)
	}
	if options.FontMode > FontExternal || (options.FontMode != FontKeep && outFmt != FormatOFD) {
		return MergeReport{}, fmt.Errorf("font processing requires OFD output with a valid mode")
	}
	structure := MergeStructure(strings.ToLower(strings.TrimSpace(string(options.Structure))))
	switch structure {
	case "", MergeStructureSingle:
	case MergeStructureMulti:
		if outFmt != FormatOFD {
			return MergeReport{}, fmt.Errorf("multi-document merge structure requires OFD output")
		}
	default:
		return MergeReport{}, fmt.Errorf("unsupported merge structure %q", options.Structure)
	}
	outlineMode := MergeOutlineMode(strings.ToLower(strings.TrimSpace(string(options.OutlineMode))))
	switch outlineMode {
	case "", MergeOutlineFilename, MergeOutlineKeep, MergeOutlineNone:
	default:
		return MergeReport{}, fmt.Errorf("unsupported merge outline mode %q", options.OutlineMode)
	}
	options.Structure = structure
	options.OutlineMode = outlineMode
	if err := options.Compression.Validate(); err != nil {
		return MergeReport{}, err
	}
	if !finite(options.DPI) {
		return MergeReport{}, fmt.Errorf("DPI must be finite")
	}
	if err := validateToolPaperOptions(options.Paper); err != nil {
		return MergeReport{}, err
	}
	for i, sp := range options.PagePlan {
		if !finite(sp.WidthMM) || !finite(sp.HeightMM) {
			return MergeReport{}, fmt.Errorf("page plan %d dimensions must be finite", i)
		}
	}
	effRuntime, effCompat, _, _, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, nil, options.ReaderOptions)
	if err != nil {
		return MergeReport{}, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	for i, item := range items {
		if item.Input == nil {
			return MergeReport{}, fmt.Errorf("merge item %d has nil input", i)
		}
		if err := sameOutputFile(item.Input.info, output); err != nil {
			return MergeReport{}, err
		}
	}
	emitProgress := func(stage string, done, total int) error {
		if options.OnProgress == nil {
			return ctx.Err()
		}
		if err := options.OnProgress(ConvertProgress{Stage: stage, Completed: done, Total: total}); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := emitProgress("open", 0, len(items)); err != nil {
		return MergeReport{}, err
	}
	if options.Structure == MergeStructureMulti && outFmt == FormatOFD {
		return mergeMultiDocOFD(ctx, items, output, options, emitProgress)
	}
	sources := make([]*preparedMergeSource, len(items))
	defer func() {
		for _, src := range sources {
			src.close()
		}
	}()
	var neededByItem [][]int
	if len(options.PagePlan) > 0 {
		neededByItem = collectMergePagePlanNeeded(options.PagePlan, len(items))
	}
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return MergeReport{}, err
		}
		var needed []int
		useNeeded := len(options.PagePlan) > 0
		if useNeeded {
			needed = neededByItem[i]
		}
		src, err := prepareMergeSource(ctx, item, options, needed, useNeeded)
		if err != nil {
			return MergeReport{}, fmt.Errorf("merge item %d: %w", i+1, err)
		}
		sources[i] = src
		if err := emitProgress("open", i+1, len(items)); err != nil {
			return MergeReport{}, err
		}
	}
	plan, sourceFirstPage, sourcePageMap, err := buildEffectiveMergePlan(items, sources, options)
	if err != nil {
		return MergeReport{}, err
	}
	if len(plan) == 0 {
		return MergeReport{}, fmt.Errorf("no pages selected for merge")
	}
	if isMultiPageToolImageFormat(outFmt) {
		return mergeToMultiPageImage(ctx, outFmt, sources, plan, sourceFirstPage, sourcePageMap, output, options, emitProgress)
	}
	if err := emitProgress("pages", 0, len(plan)); err != nil {
		return MergeReport{}, err
	}
	ed, err := buildMergeDocEditor(ctx, sources, plan, sourceFirstPage, sourcePageMap, "", options, func(done int) error {
		return emitProgress("pages", done, len(plan))
	})
	if err != nil {
		return MergeReport{}, err
	}
	defer ed.Close()
	if options.ContinuousPageNumbers {
		if err := applyMergeContinuousPageNumbers(ctx, ed, 1, 0); err != nil {
			return MergeReport{}, err
		}
	}
	var fontChanges []FontChange
	if outFmt == FormatOFD && options.FontMode != FontKeep {
		if err := emitProgress("fonts", 0, 1); err != nil {
			return MergeReport{}, err
		}
		changes, fErr := ed.ProcessFonts(ctx, options.FontMode)
		if fErr != nil {
			return MergeReport{}, fErr
		}
		fontChanges = changes
		if err := emitProgress("fonts", 1, 1); err != nil {
			return MergeReport{}, err
		}
	}
	if err := emitProgress("write", 0, 1); err != nil {
		return MergeReport{}, err
	}
	writeOpts := WriteOptions{
		Format:         outFmt,
		Compression:    options.Compression,
		OutputPassword: options.OutputPassword,
		AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0,
	}
	written, err := ed.WriteToWithOptions(ctx, output, writeOpts)
	if err != nil {
		return MergeReport{}, err
	}
	if err := emitProgress("write", 1, 1); err != nil {
		return MergeReport{}, err
	}
	return MergeReport{
		OutputFormat: outFmt,
		Pages:        ed.PageCount(),
		Documents:    ed.DocumentCount(),
		Bytes:        written,
		FontChanges:  fontChanges,
	}, nil
}

// newMergeToolEditor 创建已注入运行时、兼容性、后端与字体来源的合并目标编辑器
// 入参: options 合并选项
// 返回: *Editor 配置完成的编辑器实例
func newMergeToolEditor(options MergeOptions) *Editor {
	ed := NewEditor()
	if options.Runtime != nil {
		ed.SetRuntime(options.Runtime)
	}
	if options.Compatibility != (CompatibilityOptions{}) {
		ed.SetCompatibility(options.Compatibility)
	}
	if options.Backends != nil {
		ed.SetRenderBackends(*options.Backends)
	}
	applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
	return ed
}

// buildMergeDocEditor 按逐页计划构造单文档编辑器，对同源连续页合批导入并支持标题与目录重映射
// 入参: ctx 取消上下文, sources 来源列表, plan 逐页计划, sourceFirstPage 来源首输出页映射, sourcePageMap 来源页码映射, docTitle 可选文档标题, options 合并选项, onPageStep 逐页进度回调
// 返回: *Editor 构建完成的编辑器, error 构建或取消错误
func buildMergeDocEditor(ctx context.Context, sources []*preparedMergeSource, plan []MergePageSpec, sourceFirstPage map[int]int, sourcePageMap map[int]map[int]int, docTitle string, options MergeOptions, onPageStep func(int) error) (*Editor, error) {
	if err := validateToolPaperOptions(options.Paper); err != nil {
		return nil, err
	}
	ed := newMergeToolEditor(options)
	ok := false
	defer func() {
		if !ok {
			_ = ed.Close()
		}
	}()
	lastW, lastH := 210.0, 297.0
	for stepIdx := 0; stepIdx < len(plan); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		spec := plan[stepIdx]
		if spec.Blank {
			bw, bh := spec.WidthMM, spec.HeightMM
			if bw <= 0 || bh <= 0 {
				bw, bh = lastW, lastH
			}
			bw, bh, _ = resolveToolPaperMM(options.Paper, bw, bh)
			if _, err := ed.AddPage(bw, bh); err != nil {
				return nil, err
			}
			lastW, lastH = bw, bh
			stepIdx++
			if onPageStep != nil {
				if err := onPageStep(stepIdx); err != nil {
					return nil, err
				}
			}
			continue
		}
		src := sources[spec.ItemIndex]
		if src.isImage {
			if spec.PageIndex < 0 || spec.PageIndex >= len(src.frames) {
				return nil, fmt.Errorf("image page %d out of range", spec.PageIndex+1)
			}
			pw, ph, err := appendMergeImagePage(ctx, ed, src.frames[spec.PageIndex], spec.Rotate, options.Paper, options.DPI)
			if err != nil {
				return nil, err
			}
			lastW, lastH = pw, ph
			stepIdx++
			if onPageStep != nil {
				if err := onPageStep(stepIdx); err != nil {
					return nil, err
				}
			}
			continue
		}
		batchSeen := map[int]struct{}{spec.PageIndex: {}}
		batchEnd := stepIdx + 1
		for batchEnd < len(plan) && !plan[batchEnd].Blank && plan[batchEnd].ItemIndex == spec.ItemIndex {
			if _, dup := batchSeen[plan[batchEnd].PageIndex]; dup {
				break
			}
			batchSeen[plan[batchEnd].PageIndex] = struct{}{}
			batchEnd++
		}
		pw, ph, err := appendMergeDocumentPagesBatch(ctx, ed, src, plan[stepIdx:batchEnd], options.Paper, options.Runtime, options.Compatibility)
		if err != nil {
			return nil, err
		}
		lastW, lastH = pw, ph
		stepIdx = batchEnd
		if onPageStep != nil {
			if err := onPageStep(stepIdx); err != nil {
				return nil, err
			}
		}
	}
	if title := strings.TrimSpace(docTitle); title != "" {
		info := ed.Info
		if strings.TrimSpace(info.Title) == "" {
			info.Title = title
			ed.SetInfo(info)
		}
	}
	if err := applyMergeOutlines(ed, sources, sourceFirstPage, sourcePageMap, options.OutlineMode); err != nil {
		return nil, err
	}
	ok = true
	return ed, nil
}

// canDirectImportMultiOFDItem 判断单个OFD合并项是否无需页面改写从而可原样无损直并保签
// 入参: item 单个合并项, options 全局合并选项
// 返回: bool 是否可直接整包导入
func canDirectImportMultiOFDItem(item MergeItem, options MergeOptions) bool {
	if len(options.PagePlan) > 0 || item.Pages != nil {
		return false
	}
	trimmedRange := strings.TrimSpace(item.PageRange)
	if trimmedRange != "" && trimmedRange != "全部" {
		return false
	}
	if normalizeRotationDegrees(item.Rotate) != 0 {
		return false
	}
	preset := PaperPreset(strings.ToLower(strings.TrimSpace(string(options.Paper.Preset))))
	if preset != "" && preset != PaperKeep && preset != PaperImage {
		return false
	}
	if options.PadEvenPages || options.ContinuousPageNumbers || options.FontMode != FontKeep {
		return false
	}
	return item.DocumentIndex == 0
}

// mergeMultiDocOFD 按OFD原生多文档结构合并多份输入，未改动OFD源保签直并，PDF/Office/图像及改页项自动分卷成独立子文档
// 入参: ctx 取消上下文, items 合并输入列表, output 输出流, options 合并选项, emitProgress 进度回调
// 返回: MergeReport 合并报告, error 错误信息
func mergeMultiDocOFD(ctx context.Context, items []MergeItem, output io.Writer, options MergeOptions, emitProgress func(string, int, int) error) (MergeReport, error) {
	allowDecrypted := options.AllowDecrypted || len(options.OutputPassword) > 0
	var ed *Editor
	defer func() {
		if ed != nil {
			_ = ed.Close()
		}
	}()
	appendSubEditor := func(subEd *Editor) error {
		if ed == nil {
			ed = subEd
			return nil
		}
		defer subEd.Close()
		subRd, rErr := subEd.Reader(ctx)
		if rErr != nil {
			return rErr
		}
		defer subRd.Close()
		_, impErr := ed.ImportDocumentsContext(ctx, subRd, nil, ed.DocumentCount(), DocumentImportOptions{AllowDecrypted: allowDecrypted})
		return impErr
	}
	if len(options.PagePlan) > 0 {
		sources := make([]*preparedMergeSource, len(items))
		defer func() {
			for _, src := range sources {
				src.close()
			}
		}()
		neededByItem := collectMergePagePlanNeeded(options.PagePlan, len(items))
		for i, item := range items {
			if err := ctx.Err(); err != nil {
				return MergeReport{}, err
			}
			src, err := prepareMergeSource(ctx, item, options, neededByItem[i], true)
			if err != nil {
				return MergeReport{}, fmt.Errorf("merge item %d: %w", i+1, err)
			}
			sources[i] = src
			if err := emitProgress("open", i+1, len(items)); err != nil {
				return MergeReport{}, err
			}
		}
		plan, _, _, err := buildEffectiveMergePlan(items, sources, options)
		if err != nil {
			return MergeReport{}, err
		}
		if len(plan) == 0 {
			return MergeReport{}, fmt.Errorf("no pages selected for merge")
		}
		type planSegment struct {
			itemIdx int
			specs   []MergePageSpec
		}
		var segments []planSegment
		for _, sp := range plan {
			if sp.Blank {
				if len(segments) == 0 {
					segments = append(segments, planSegment{itemIdx: -1, specs: []MergePageSpec{sp}})
				} else {
					segments[len(segments)-1].specs = append(segments[len(segments)-1].specs, sp)
				}
				continue
			}
			if len(segments) == 0 {
				segments = append(segments, planSegment{itemIdx: sp.ItemIndex, specs: []MergePageSpec{sp}})
			} else if segments[len(segments)-1].itemIdx == -1 {
				segments[len(segments)-1].itemIdx = sp.ItemIndex
				segments[len(segments)-1].specs = append(segments[len(segments)-1].specs, sp)
			} else if segments[len(segments)-1].itemIdx == sp.ItemIndex {
				segments[len(segments)-1].specs = append(segments[len(segments)-1].specs, sp)
			} else {
				segments = append(segments, planSegment{itemIdx: sp.ItemIndex, specs: []MergePageSpec{sp}})
			}
		}
		if err := emitProgress("pages", 0, len(segments)); err != nil {
			return MergeReport{}, err
		}
		for segIdx, seg := range segments {
			firstMap := make(map[int]int)
			pageMap := make(map[int]map[int]int)
			docTitle := ""
			if seg.itemIdx >= 0 && seg.itemIdx < len(sources) {
				docTitle = sources[seg.itemIdx].name
			}
			for step, sp := range seg.specs {
				if sp.Blank {
					continue
				}
				if _, ok := firstMap[sp.ItemIndex]; !ok {
					firstMap[sp.ItemIndex] = step + 1
				}
				pm := pageMap[sp.ItemIndex]
				if pm == nil {
					pm = make(map[int]int)
					pageMap[sp.ItemIndex] = pm
				}
				if _, ok := pm[sp.PageIndex+1]; !ok {
					pm[sp.PageIndex+1] = step + 1
				}
			}
			subEd, bErr := buildMergeDocEditor(ctx, sources, seg.specs, firstMap, pageMap, docTitle, options, nil)
			if bErr != nil {
				return MergeReport{}, bErr
			}
			if err := appendSubEditor(subEd); err != nil {
				return MergeReport{}, fmt.Errorf("merge document %d: %w", segIdx+1, err)
			}
			if err := emitProgress("pages", segIdx+1, len(segments)); err != nil {
				return MergeReport{}, err
			}
		}
	} else {
		if err := emitProgress("pages", 0, len(items)); err != nil {
			return MergeReport{}, err
		}
		for i, item := range items {
			if err := ctx.Err(); err != nil {
				return MergeReport{}, err
			}
			readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, item.Credentials, options.ReaderOptions)
			format, err := detectToolFormatContext(ctx, item.Input, item.InputFormat, readerOpts...)
			if err != nil {
				return MergeReport{}, fmt.Errorf("merge item %d: %w", i+1, err)
			}
			if format == FormatOFD && canDirectImportMultiOFDItem(item, options) {
				rd, rErr := NewReaderContext(ctx, item.Input, readerOpts...)
				if rErr != nil {
					return MergeReport{}, fmt.Errorf("merge document %d: %w", i+1, rErr)
				}
				if rd.encryption != nil && !allowDecrypted {
					_ = rd.Close()
					return MergeReport{}, ErrEncryptionPolicyRequired
				}
				startDoc := 0
				if ed == nil {
					firstEd, eErr := rd.EditorContext(ctx)
					_ = rd.Close()
					if eErr != nil {
						return MergeReport{}, fmt.Errorf("merge document %d: %w", i+1, eErr)
					}
					if options.Runtime != nil {
						firstEd.SetRuntime(options.Runtime)
					}
					if options.Compatibility != (CompatibilityOptions{}) {
						firstEd.SetCompatibility(options.Compatibility)
					}
					if options.Backends != nil {
						firstEd.SetRenderBackends(*options.Backends)
					}
					applyToolEditorRendererOptions(firstEd, options.Runtime, options.RendererOptions)
					ed = firstEd
				} else {
					startDoc = ed.DocumentCount()
					_, impErr := ed.ImportDocumentsContext(ctx, rd, nil, startDoc, DocumentImportOptions{AllowDecrypted: allowDecrypted})
					_ = rd.Close()
					if impErr != nil {
						return MergeReport{}, fmt.Errorf("merge document %d: %w", i+1, impErr)
					}
				}
				if options.OutlineMode == MergeOutlineNone || options.OutlineMode == MergeOutlineFilename {
					stem := sanitizeToolFileStem(item.Name, "document")
					for d := startDoc; d < ed.DocumentCount(); d++ {
						if err := ed.SelectDocumentContext(ctx, d); err != nil {
							return MergeReport{}, err
						}
						if options.OutlineMode == MergeOutlineNone {
							if err := ed.SetOutlines(nil); err != nil {
								return MergeReport{}, err
							}
						} else if ed.PageCount() > 0 {
							if err := ed.SetOutlines([]OutlineInfo{{Title: stem, Page: 1, Expanded: true}}); err != nil {
								return MergeReport{}, err
							}
						}
					}
				}
				if err := emitProgress("pages", i+1, len(items)); err != nil {
					return MergeReport{}, err
				}
				continue
			}
			src, err := prepareMergeSource(ctx, item, options, nil, false)
			if err != nil {
				return MergeReport{}, fmt.Errorf("merge item %d: %w", i+1, err)
			}
			singleOpts := options
			singleOpts.PagePlan = nil
			itemPlan, firstMap, pageMap, planErr := buildEffectiveMergePlan([]MergeItem{item}, []*preparedMergeSource{src}, singleOpts)
			if planErr != nil {
				src.close()
				return MergeReport{}, planErr
			}
			if len(itemPlan) == 0 {
				src.close()
				if err := emitProgress("pages", i+1, len(items)); err != nil {
					return MergeReport{}, err
				}
				continue
			}
			subEd, bErr := buildMergeDocEditor(ctx, []*preparedMergeSource{src}, itemPlan, firstMap, pageMap, src.name, options, nil)
			src.close()
			if bErr != nil {
				return MergeReport{}, fmt.Errorf("merge document %d: %w", i+1, bErr)
			}
			if err := appendSubEditor(subEd); err != nil {
				return MergeReport{}, fmt.Errorf("merge document %d: %w", i+1, err)
			}
			if err := emitProgress("pages", i+1, len(items)); err != nil {
				return MergeReport{}, err
			}
		}
	}
	if ed == nil {
		return MergeReport{}, fmt.Errorf("no pages selected for merge")
	}
	docCount := ed.DocumentCount()
	docPageCounts := make([]int, docCount)
	totalPages := 0
	for d := range docCount {
		if err := ed.SelectDocumentContext(ctx, d); err != nil {
			return MergeReport{}, err
		}
		docPageCounts[d] = ed.PageCount()
		totalPages += docPageCounts[d]
	}
	if options.ContinuousPageNumbers && totalPages > 0 {
		pageOffset := 0
		for d := range docCount {
			if docPageCounts[d] == 0 {
				continue
			}
			if err := ed.SelectDocumentContext(ctx, d); err != nil {
				return MergeReport{}, err
			}
			if err := applyMergeContinuousPageNumbers(ctx, ed, pageOffset+1, totalPages); err != nil {
				return MergeReport{}, err
			}
			pageOffset += docPageCounts[d]
		}
	}
	var fontChanges []FontChange
	if options.FontMode != FontKeep && docCount > 0 {
		if err := emitProgress("fonts", 0, 1); err != nil {
			return MergeReport{}, err
		}
		changes, fErr := ed.ProcessFonts(ctx, options.FontMode)
		if fErr != nil {
			return MergeReport{}, fErr
		}
		fontChanges = changes
		if err := emitProgress("fonts", 1, 1); err != nil {
			return MergeReport{}, err
		}
	}
	if docCount > 0 {
		if err := ed.SelectDocumentContext(ctx, 0); err != nil {
			return MergeReport{}, err
		}
	}
	if err := emitProgress("write", 0, 1); err != nil {
		return MergeReport{}, err
	}
	writeOpts := WriteOptions{
		Format:         FormatOFD,
		Compression:    options.Compression,
		OutputPassword: options.OutputPassword,
		AllowDecrypted: allowDecrypted,
	}
	written, err := ed.WriteToWithOptions(ctx, output, writeOpts)
	if err != nil {
		return MergeReport{}, err
	}
	if err := emitProgress("write", 1, 1); err != nil {
		return MergeReport{}, err
	}
	return MergeReport{
		OutputFormat: FormatOFD,
		Pages:        totalPages,
		Documents:    docCount,
		Bytes:        written,
		FontChanges:  fontChanges,
	}, nil
}

// collectMergePagePlanNeeded 预先按源项汇总显式PagePlan实际引用的去重升序零基页码列表
// 入参: plan 逐页计划, itemCount 来源项数量
// 返回: [][]int 每个来源项对应的去重升序页码切片
func collectMergePagePlanNeeded(plan []MergePageSpec, itemCount int) [][]int {
	sets := make([]map[int]struct{}, itemCount)
	for _, sp := range plan {
		if sp.Blank || sp.ItemIndex < 0 || sp.ItemIndex >= itemCount || sp.PageIndex < 0 {
			continue
		}
		if sets[sp.ItemIndex] == nil {
			sets[sp.ItemIndex] = make(map[int]struct{})
		}
		sets[sp.ItemIndex][sp.PageIndex] = struct{}{}
	}
	out := make([][]int, itemCount)
	for i, s := range sets {
		if len(s) == 0 {
			continue
		}
		arr := make([]int, 0, len(s))
		for p := range s {
			arr = append(arr, p)
		}
		slices.Sort(arr)
		out[i] = arr
	}
	return out
}

// dedupSortedPages 去重并升序排列零基页码切片，保留有效非负页码
// 入参: pages 原始零基页码列表
// 返回: []int 去重升序页码列表
func dedupSortedPages(pages []int) []int {
	if len(pages) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(pages))
	out := make([]int, 0, len(pages))
	for _, p := range pages {
		if p < 0 {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// prepareMergeSource 探测并载入单个合并输入来源，OFD直连只读Reader消除整包重压，非OFD按需仅转选页并用zip.Store中转
// 入参: ctx 取消上下文, item 合并输入项, options 全局合并选项, neededPages 显式计划涉及的去重升序页码, useNeeded 是否由显式PagePlan限定选页
// 返回: *preparedMergeSource 已就绪来源, error 载入或取消错误
func prepareMergeSource(ctx context.Context, item MergeItem, options MergeOptions, neededPages []int, useNeeded bool) (*preparedMergeSource, error) {
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, item.Credentials, options.ReaderOptions)
	format, err := detectToolFormatContext(ctx, item.Input, item.InputFormat, readerOpts...)
	if err != nil {
		return nil, err
	}
	src := &preparedMergeSource{
		name:    sanitizeToolFileStem(item.Name, "document"),
		format:  format,
		isImage: isToolImageFormat(format),
	}
	if src.isImage {
		data, err := readInputBytesContext(ctx, item.Input)
		if err != nil {
			return nil, err
		}
		dpi := options.Paper.DPI
		if dpi <= 0 {
			dpi = options.DPI
		}
		frames, err := decodeToolImagePagesContext(ctx, data, format, dpi, options.Runtime)
		if err != nil {
			return nil, err
		}
		src.frames = frames
		src.pageCount = len(frames)
		return src, nil
	}
	allowDecrypted := options.AllowDecrypted || len(options.OutputPassword) > 0
	wantKeepOutline := MergeOutlineMode(strings.ToLower(strings.TrimSpace(string(options.OutlineMode)))) == MergeOutlineKeep
	if format == FormatOFD {
		if item.DocumentIndex < 0 {
			return nil, fmt.Errorf("document index %d out of range", item.DocumentIndex)
		}
		opts := slices.Clone(readerOpts)
		if item.DocumentIndex > 0 {
			opts = append(opts, WithDocumentIndex(item.DocumentIndex))
		}
		rd, err := NewReaderContext(ctx, item.Input, opts...)
		if err != nil {
			return nil, err
		}
		if rd.encryption != nil && !allowDecrypted {
			_ = rd.Close()
			return nil, ErrEncryptionPolicyRequired
		}
		doc, err := rd.docStructureContext(ctx)
		if err != nil {
			_ = rd.Close()
			return nil, err
		}
		src.pageCount = len(doc.Pages.Page)
		if wantKeepOutline {
			outlines, oErr := rd.OutlinesContext(ctx)
			if oErr != nil {
				if ctx.Err() != nil {
					_ = rd.Close()
					return nil, ctx.Err()
				}
			} else if len(outlines) > 0 {
				pageIndexByID := make(map[string]int, len(doc.Pages.Page))
				for i, p := range doc.Pages.Page {
					pageIndexByID[editorResourceID(p.ID)] = i + 1
				}
				src.outlines = convertOFDOutlinesToTool(outlines, 1, pageIndexByID)
			}
		}
		src.ofdReader = rd
		return src, nil
	}
	if !allowDecrypted {
		effRuntime, _, password, decrypter, cleanupCred, credErr := resolveToolExecutionOptions(options.Runtime, options.Compatibility, item.Credentials, options.ReaderOptions)
		if credErr != nil {
			return nil, credErr
		}
		defer cleanupCred()
		switch format {
		case FormatPDF:
			if pdfEnc, encErr := pdfInputEncrypted(item.Input, item.Input.Size(), effRuntime, password, item.PasswordUTF8); encErr != nil {
				return nil, encErr
			} else if pdfEnc {
				return nil, ErrEncryptionPolicyRequired
			}
		case FormatDOCX, FormatXLSX, FormatPPTX:
			if ooxEnc, encErr := ooxgo.DetectEncryptionContext(ctx, item.Input, item.Input.Size()); encErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, wrapOOXOpenError(encErr, len(password) > 0 || decrypter != nil)
			} else if ooxEnc != nil && (ooxEnc.PasswordProtected || ooxEnc.CertificateProtected) {
				return nil, ErrEncryptionPolicyRequired
			}
		}
	}
	trimmedRange := strings.TrimSpace(item.PageRange)
	hasItemSelect := !useNeeded && (item.Pages != nil || (trimmedRange != "" && trimmedRange != "全部"))
	var probedTotal int
	var selectedUnique []int
	skipConvert := false
	if wantKeepOutline || useNeeded || hasItemSelect {
		probeInfo, pErr := ProbeSource(ctx, item.Input, ProbeOptions{
			InputFormat:   format,
			Credentials:   item.Credentials,
			PasswordUTF8:  item.PasswordUTF8,
			DocumentIndex: item.DocumentIndex,
			Compatibility: options.Compatibility,
			Runtime:       options.Runtime,
			ReaderOptions: options.ReaderOptions,
			OOXImport:     options.OOXImport,
		})
		if pErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		} else {
			probedTotal = probeInfo.Pages
			if wantKeepOutline {
				src.outlines = probeInfo.Outlines
			}
			if useNeeded {
				validNeeded := make([]int, 0, len(neededPages))
				for _, p := range neededPages {
					if p >= 0 && p < probedTotal {
						validNeeded = append(validNeeded, p)
					}
				}
				if len(validNeeded) == 0 {
					src.pageCount = probedTotal
					skipConvert = true
				} else if len(validNeeded) < probedTotal {
					selectedUnique = validNeeded
				}
			} else if hasItemSelect {
				if indices, idxErr := resolveItemPageIndices(item.Pages, item.PageRange, probedTotal); idxErr == nil {
					uniq := dedupSortedPages(indices)
					if len(uniq) == 0 {
						src.pageCount = probedTotal
						skipConvert = true
					} else if len(uniq) < probedTotal {
						selectedUnique = uniq
					}
				}
			}
		}
	}
	if skipConvert {
		return src, nil
	}
	ed, remap, err := convertToolExternalToEditor(ctx, item.Input, format, item.DocumentIndex, item.Credentials, item.PasswordUTF8, options.Compatibility, options.Runtime, options.ReaderOptions, options.OOXImport, options.Backends, options.RendererOptions, selectedUnique, options.Strict, options.SkipHiddenSlides)
	if err != nil {
		return nil, err
	}
	defer ed.Close()
	ofdData, err := writeEditorStoreOFD(ctx, ed, allowDecrypted)
	if err != nil {
		return nil, err
	}
	src.ofdBytes = ofdData
	src.pageRemap = remap
	if probedTotal > 0 && remap != nil {
		src.pageCount = probedTotal
	} else {
		src.pageCount = ed.PageCount()
	}
	return src, nil
}

// buildEffectiveMergePlan 将显式PagePlan或文件级队列、页码范围与偶页补白展开为最终逐页执行序列与源页码映射
// 入参: items 输入项列表, sources 已就绪来源列表, options 合并选项
// 返回: []MergePageSpec 最终逐页计划, map[int]int 源文件首个输出页(1基), map[int]map[int]int 各源页码到输出页码映射(均1基), error 参数校验错误
func buildEffectiveMergePlan(items []MergeItem, sources []*preparedMergeSource, options MergeOptions) ([]MergePageSpec, map[int]int, map[int]map[int]int, error) {
	firstPageByItem := make(map[int]int, len(items))
	pageMapByItem := make(map[int]map[int]int, len(items))
	recordMapping := func(itemIdx, srcPageZero, dstPageOne int) {
		if _, exists := firstPageByItem[itemIdx]; !exists {
			firstPageByItem[itemIdx] = dstPageOne
		}
		pm := pageMapByItem[itemIdx]
		if pm == nil {
			pm = make(map[int]int)
			pageMapByItem[itemIdx] = pm
		}
		if _, exists := pm[srcPageZero+1]; !exists {
			pm[srcPageZero+1] = dstPageOne
		}
	}
	if len(options.PagePlan) > 0 {
		plan := make([]MergePageSpec, 0, len(options.PagePlan))
		for i, sp := range options.PagePlan {
			if !sp.Blank {
				if sp.ItemIndex < 0 || sp.ItemIndex >= len(sources) {
					return nil, nil, nil, fmt.Errorf("page plan %d references invalid item %d", i, sp.ItemIndex)
				}
				if sp.PageIndex < 0 || sp.PageIndex >= sources[sp.ItemIndex].pageCount {
					return nil, nil, nil, fmt.Errorf("page plan %d page %d out of range", i, sp.PageIndex+1)
				}
				recordMapping(sp.ItemIndex, sp.PageIndex, len(plan)+1)
			}
			plan = append(plan, sp)
		}
		return plan, firstPageByItem, pageMapByItem, nil
	}
	var plan []MergePageSpec
	for i, item := range items {
		total := sources[i].pageCount
		if total <= 0 {
			continue
		}
		pageIndexes, idxErr := resolveItemPageIndices(item.Pages, item.PageRange, total)
		if idxErr != nil {
			return nil, nil, nil, fmt.Errorf("merge item %d page range: %w", i+1, idxErr)
		}
		if len(pageIndexes) == 0 {
			continue
		}
		rot := normalizeRotationDegrees(item.Rotate)
		for _, pi := range pageIndexes {
			recordMapping(i, pi, len(plan)+1)
			plan = append(plan, MergePageSpec{ItemIndex: i, PageIndex: pi, Rotate: rot})
		}
		if options.PadEvenPages && len(pageIndexes)%2 == 1 {
			plan = append(plan, MergePageSpec{Blank: true})
		}
	}
	return plan, firstPageByItem, pageMapByItem, nil
}

// appendMergeImagePage 将单帧图像按旋转角度、纸张规格与边距写入OFD目标编辑器新页
// 入参: ctx 取消上下文, ed 目标编辑器, frame 图像帧, rotate 旋转角度, paper 纸张选项, fallbackDPI 回退DPI
// 返回: float64 写入页宽(mm), float64 写入页高(mm), error 写入错误
func appendMergeImagePage(ctx context.Context, ed *Editor, frame decodedToolImage, rotate int, paper PaperOptions, fallbackDPI float64) (float64, float64, error) {
	if !finite(fallbackDPI) {
		return 0, 0, fmt.Errorf("DPI must be finite")
	}
	if err := validateToolPaperOptions(paper); err != nil {
		return 0, 0, err
	}
	deg := normalizeRotationDegrees(rotate)
	if frame.format == FormatSVG && len(frame.rawData) > 0 && deg == 0 {
		wMM, hMM := measureSVGDimensionsMM(frame.rawData)
		pw, ph, fixed := resolveToolPaperMM(paper, wMM, hMM)
		if !fixed {
			pw, ph = wMM, hMM
		}
		pageIdx, err := ed.AddPage(pw, ph)
		if err != nil {
			return 0, 0, err
		}
		margin := max(0, paper.Margin)
		availW := max(1, pw-2*margin)
		availH := max(1, ph-2*margin)
		scale := min(availW/max(wMM, 1), availH/max(hMM, 1))
		if !fixed {
			scale = 1
		}
		dw, dh := wMM*scale, hMM*scale
		box := Box{X: (pw - dw) / 2, Y: (ph - dh) / 2, W: dw, H: dh}
		if _, err := ed.AddSVGContext(ctx, pageIdx, box, frame.rawData, SVGOptions{}); err != nil {
			return 0, 0, err
		}
		return pw, ph, nil
	}
	img, err := rotateImagePixelsContext(ctx, frame.image, deg)
	if err != nil {
		return 0, 0, err
	}
	dpi := paper.DPI
	if dpi <= 0 {
		dpi = fallbackDPI
	}
	if dpi <= 0 {
		dpi = 96
	}
	fCopy := frame
	fCopy.image = img
	if deg == 90 || deg == 270 {
		fCopy.xdpi, fCopy.ydpi = frame.ydpi, frame.xdpi
	}
	wMM, hMM := toolImagePageSizeMM(fCopy, dpi)
	pw, ph, fixed := resolveToolPaperMM(paper, wMM, hMM)
	if !fixed {
		pw, ph = wMM, hMM
	}
	var imgBytes []byte
	if deg == 0 && !frame.oriented && len(frame.rawData) > 0 {
		switch frame.format {
		case FormatJPG:
			if needNorm, _ := ooxJPEGNormalizeInfo(ctx, frame.rawData); !needNorm && validateImageStructure(ctx, frame.rawData, "jpeg") == nil {
				imgBytes = frame.rawData
			}
		case FormatPNG:
			if !pngHasCICP(frame.rawData) && validateImageStructure(ctx, frame.rawData, "png") == nil {
				imgBytes = frame.rawData
			}
		case FormatJB2:
			if frame.singlePage && validateImageStructure(ctx, frame.rawData, "jbig2") == nil {
				imgBytes = frame.rawData
			}
		case FormatJXL:
			if frame.singlePage {
				var jpgBuf bytes.Buffer
				if rErr := baseimage.ReconstructJPEGFromJXLContext(ctx, &jpgBuf, frame.rawData); rErr == nil {
					cand := jpgBuf.Bytes()
					if needNorm, _ := ooxJPEGNormalizeInfo(ctx, cand); !needNorm && validateImageStructure(ctx, cand, "jpeg") == nil {
						imgBytes = cand
					}
				} else if ctx.Err() != nil {
					return 0, 0, ctx.Err()
				}
			}
		}
	}
	if len(imgBytes) == 0 {
		var buf bytes.Buffer
		if err := pdfgo.EncodePNG(ctx, &buf, img); err != nil {
			return 0, 0, err
		}
		imgBytes = buf.Bytes()
		if fCopy.xdpi > 0 && fCopy.ydpi > 0 && finite(fCopy.xdpi) && finite(fCopy.ydpi) {
			density := baseimage.Density{X: fCopy.xdpi / 0.0254, Y: fCopy.ydpi / 0.0254, Unit: 1}
			if withDensity, ok := baseimage.WithPNGDensity(imgBytes, density); ok {
				imgBytes = withDensity
			}
		}
	}
	resID, err := ed.AddImageContext(ctx, imgBytes)
	if err != nil {
		return 0, 0, err
	}
	pageIdx, err := ed.AddPage(pw, ph)
	if err != nil {
		return 0, 0, err
	}
	margin := max(0, paper.Margin)
	availW := max(1, pw-2*margin)
	availH := max(1, ph-2*margin)
	scale := min(availW/max(wMM, 1), availH/max(hMM, 1))
	if !fixed {
		scale = 1
	}
	dw, dh := wMM*scale, hMM*scale
	ox, oy := (pw-dw)/2, (ph-dh)/2
	ctm := MatrixFromValues([6]float64{dw, 0, 0, dh, 0, 0})
	_, err = ed.AddObject(pageIdx, GraphicObject{
		Type: "ImageObject",
		ImageObject: &ImageObject{
			ResourceID: resID,
			Boundary:   fmt.Sprintf("%s %s %s %s", ofdNumber(ox), ofdNumber(oy), ofdNumber(dw), ofdNumber(dh)),
			CTM:        ctm.String(),
		},
	})
	return pw, ph, err
}

// appendMergeDocumentPagesBatch 将同源连续页合批导入目标编辑器，并批量应用旋转与固定纸张归一化
// 入参: ctx 取消上下文, ed 目标编辑器, src 已就绪OFD来源, specs 同源连续页计划切片, paper 纸张选项, runtime 运行时, compat 兼容配置
// 返回: float64 末页宽(mm), float64 末页高(mm), error 导入或变换错误
func appendMergeDocumentPagesBatch(ctx context.Context, ed *Editor, src *preparedMergeSource, specs []MergePageSpec, paper PaperOptions, runtime *Runtime, compat CompatibilityOptions) (float64, float64, error) {
	if len(specs) == 0 {
		return 210, 297, nil
	}
	rd, err := src.ensureOFDReader(ctx, runtime, compat)
	if err != nil {
		return 0, 0, err
	}
	srcPages := make([]int, len(specs))
	for i, sp := range specs {
		srcPages[i] = src.mapPageIndex(sp.PageIndex)
	}
	startIdx := ed.PageCount()
	if _, err := ed.ImportPagesContext(ctx, rd, srcPages, startIdx, PageImportOptions{AllowDecrypted: true}); err != nil {
		return 0, 0, err
	}
	rotGroups := make(map[int][]int)
	for i, sp := range specs {
		if deg := normalizeRotationDegrees(sp.Rotate); deg != 0 {
			rotGroups[deg] = append(rotGroups[deg], startIdx+i)
		}
	}
	for _, deg := range []int{90, 180, 270} {
		if targets := rotGroups[deg]; len(targets) > 0 {
			if err := ed.RotatePagesContext(ctx, targets, deg); err != nil {
				return 0, 0, err
			}
		}
	}
	preset := PaperPreset(strings.ToLower(strings.TrimSpace(string(paper.Preset))))
	needPaper := preset != "" && preset != PaperKeep && preset != PaperImage
	if !needPaper {
		lastBox := editorPageBoxRect(ed, startIdx+len(specs)-1)
		return lastBox.W, lastBox.H, nil
	}
	destTargets := make(map[string]Matrix)
	templateMap := make(map[pageTemplateTransformKey]string)
	pw, ph := 210.0, 297.0
	for i := range specs {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		targetIdx := startIdx + i
		origBox := editorPageBoxRect(ed, targetIdx)
		origW, origH := origBox.W, origBox.H
		pw, ph = origW, origH
		if targetW, targetH, fixed := resolveToolPaperMM(paper, origW, origH); fixed {
			if math.Abs(targetW-origW) > 0.2 || math.Abs(targetH-origH) > 0.2 || math.Abs(origBox.X) > 1e-4 || math.Abs(origBox.Y) > 1e-4 {
				if err := ed.ResizePagesContext(ctx, []int{targetIdx}, targetW, targetH); err != nil {
					return 0, 0, err
				}
			}
			newBox := editorPageBoxRect(ed, targetIdx)
			pw, ph = newBox.W, newBox.H
			margin := max(0, paper.Margin)
			availW := max(1.0, pw-2*margin)
			availH := max(1.0, ph-2*margin)
			scale := min(availW/max(origW, 1), availH/max(origH, 1))
			tx := newBox.X + (pw-origW*scale)/2 - origBox.X*scale
			ty := newBox.Y + (ph-origH*scale)/2 - origBox.Y*scale
			if math.Abs(scale-1) > 1e-4 || math.Abs(tx) > 1e-4 || math.Abs(ty) > 1e-4 {
				mat := Matrix{a: scale, d: scale, e: tx, f: ty}
				if err := ed.transformPageContentExcluding(targetIdx, mat, nil, templateMap, destTargets, false); err != nil {
					return 0, 0, err
				}
			}
		}
	}
	if len(destTargets) > 0 {
		if err := ed.transformPageDestinationsBatch(destTargets); err != nil {
			return 0, 0, err
		}
	}
	return pw, ph, nil
}

// editorPageBoxRect 读取编辑器指定页面的完整物理区域（毫米），缺失时回退标准A4尺寸
// 入参: ed 编辑器, pageIdx 零基页码
// 返回: Box 页面物理盒(mm)
func editorPageBoxRect(ed *Editor, pageIdx int) Box {
	if ed != nil && pageIdx >= 0 && pageIdx < len(ed.pages) {
		if box, err := ed.pageAreaBox(pageIdx); err == nil && box.W > 0 && box.H > 0 {
			return box
		}
	}
	return Box{W: 210, H: 297}
}

// applyMergeOutlines 根据目录策略为合并后文档写入按文件名生成或按入选页精确重映射的目录树
// 入参: ed 目标编辑器, sources 来源列表, firstPageByItem 各来源首个输出页(1基), pageMapByItem 各来源页码到输出页码映射(均1基), mode 目录策略
// 返回: error 设置目录错误
func applyMergeOutlines(ed *Editor, sources []*preparedMergeSource, firstPageByItem map[int]int, pageMapByItem map[int]map[int]int, mode MergeOutlineMode) error {
	maxPage := ed.PageCount()
	switch MergeOutlineMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case MergeOutlineNone:
		return nil
	case MergeOutlineKeep:
		var merged []OutlineInfo
		for i, src := range sources {
			basePage, ok := firstPageByItem[i]
			if !ok || basePage < 1 || basePage > maxPage {
				continue
			}
			if len(src.outlines) > 0 {
				remapped := remapToolOutlines(src.outlines, pageMapByItem[i], maxPage)
				if len(remapped) > 0 {
					merged = append(merged, remapped...)
				} else if title := strings.TrimSpace(src.name); title != "" {
					merged = append(merged, OutlineInfo{Title: title, Page: basePage, Expanded: true})
				}
			} else if title := strings.TrimSpace(src.name); title != "" {
				merged = append(merged, OutlineInfo{Title: title, Page: basePage, Expanded: true})
			}
		}
		if len(merged) > 0 {
			return ed.SetOutlines(merged)
		}
		return nil
	default:
		var list []OutlineInfo
		for i, src := range sources {
			if basePage, ok := firstPageByItem[i]; ok && basePage >= 1 && basePage <= maxPage {
				if title := strings.TrimSpace(src.name); title != "" {
					list = append(list, OutlineInfo{Title: title, Page: basePage, Expanded: true})
				}
			}
		}
		if len(list) > 0 {
			return ed.SetOutlines(list)
		}
		return nil
	}
}

// remapToolOutlines 按实际入选页映射表重算目录页码，跳过未入选且无有效子项的节点并过滤空标题节点
// 入参: nodes 源目录节点, pageMap 源1基页码到目标1基页码映射, maxPage 合并后总页数
// 返回: []OutlineInfo 校验安全的目录树
func remapToolOutlines(nodes []OutlineNode, pageMap map[int]int, maxPage int) []OutlineInfo {
	var out []OutlineInfo
	for _, n := range nodes {
		children := remapToolOutlines(n.Children, pageMap, maxPage)
		title := strings.TrimSpace(n.Title)
		if title == "" {
			if len(children) > 0 {
				out = append(out, children...)
			}
			continue
		}
		if n.Page > 0 {
			dstPage, ok := pageMap[n.Page]
			if ok && dstPage >= 1 && dstPage <= maxPage {
				out = append(out, OutlineInfo{Title: title, Expanded: true, Page: dstPage, Children: children})
				continue
			}
			if len(children) > 0 {
				out = append(out, OutlineInfo{Title: title, Expanded: true, Page: 0, Children: children})
			}
			continue
		}
		if len(n.Children) == 0 || len(children) > 0 {
			out = append(out, OutlineInfo{Title: title, Expanded: true, Page: 0, Children: children})
		}
	}
	return out
}

// fontMetricsCoversPageNumbers 校验字体度量是否完整覆盖页码常用字符集"0123456789/ "
// 入参: metrics 字体度量接口
// 返回: bool 是否全部包含有效字形
func fontMetricsCoversPageNumbers(metrics FontMetrics) bool {
	if metrics == nil || metrics.UnitsPerEm() == 0 {
		return false
	}
	for _, r := range "0123456789/ " {
		if metrics.GlyphIndex(r) == 0 {
			return false
		}
	}
	return true
}

// resolveToolPageNumberFont 为合并连续页码选取覆盖"0123456789/ "全部字形的文档已有字体或跨平台安全回退字体
// 入参: ed 目标编辑器
// 返回: string 可用字体资源标识, error 字体解析错误
func resolveToolPageNumberFont(ed *Editor) (string, error) {
	seenIDs := make(map[string]bool)
	checkDocFont := func(id string) bool {
		key := editorResourceID(id)
		if id == "" || seenIDs[key] {
			return false
		}
		seenIDs[key] = true
		metrics, err := ed.editorFont(id)
		return err == nil && fontMetricsCoversPageNumbers(metrics)
	}
	for _, res := range ed.resources {
		if res.font != nil && checkDocFont(res.font.ID) {
			return res.font.ID, nil
		}
	}
	if ed.source != nil && ed.source.reader != nil {
		if fonts, err := ed.source.reader.DocumentFonts(); err == nil {
			for _, f := range fonts {
				if checkDocFont(f.ID) {
					return f.ID, nil
				}
			}
		}
	}
	candidates := []string{
		"SimSun", "Microsoft YaHei", "PingFang SC", "Noto Sans CJK SC",
		"Noto Sans", "DejaVu Sans", "Liberation Sans", "Helvetica",
		"Arial", "Times New Roman", "Segoe UI",
	}
	checkResolved := func(ren *Renderer, resolved ResolvedFont) bool {
		if resolved.lazyMetrics != nil {
			return fontMetricsCoversPageNumbers(resolved.lazyMetrics)
		}
		if len(resolved.Data) == 0 {
			return false
		}
		metrics, err := ren.preparedMetrics(&PreparedFont{ResolvedFont: resolved})
		return err == nil && fontMetricsCoversPageNumbers(metrics)
	}
	for _, name := range candidates {
		probeReader := &Reader{
			doc:               &Document{},
			fontResourcesRead: true,
			fontCache:         map[string]*Font{"1": {ID: "1", FontName: name, FamilyName: name}},
		}
		ren := ed.newRenderer(probeReader)
		resolved, err := ren.ResolveFont("1", true)
		ok := err == nil && checkResolved(ren, resolved)
		_ = ren.Close()
		if ok {
			return ed.AddExternalFont(name)
		}
	}
	probeReader := &Reader{
		doc:               &Document{},
		fontResourcesRead: true,
		fontCache:         map[string]*Font{"1": {ID: "1", FontName: "Sans", FamilyName: "Sans"}},
	}
	ren := ed.newRenderer(probeReader)
	resolved, err := ren.ResolveFont("1", false)
	ok := err == nil && len(resolved.Data) > 0 && checkResolved(ren, resolved)
	_ = ren.Close()
	if ok {
		fontName := strings.TrimSpace(resolved.Source)
		fontIndex := 0
		if resolved.Face != nil {
			if resolved.Face.Index >= 0 {
				fontIndex = resolved.Face.Index
			}
			if fontName == "" {
				fontName = strings.TrimSpace(resolved.Face.FullName)
			}
		}
		if fontName == "" {
			fontName = "fallback.ttf"
		}
		if id, addErr := ed.AddFont(FontFile{Name: fontName, Data: resolved.Data}, fontIndex); addErr == nil {
			return id, nil
		}
	}
	return ed.AddExternalFont("SimSun")
}

// applyMergeContinuousPageNumbers 为合并后文档的当前卷应用居中连续页脚页码，支持跨卷起始页与总页数
// 入参: ctx 取消上下文, ed 目标编辑器, pageStart 起始页码(1基), totalPages 全包总页数(<=0时按当前卷总页数)
// 返回: error 页码排版错误
func applyMergeContinuousPageNumbers(ctx context.Context, ed *Editor, pageStart, totalPages int) error {
	fontID, err := resolveToolPageNumberFont(ed)
	if err != nil {
		return err
	}
	if pageStart <= 0 {
		pageStart = 1
	}
	center := "{{page}} / {{pages}}"
	if totalPages > 0 {
		center = fmt.Sprintf("{{page}} / %d", totalPages)
	}
	rule := HeaderFooterRule{
		Name:      "合并页码",
		PageStart: pageStart,
		PageStyle: PageNumberArabic,
		Overlap:   HeaderFooterOverlapOverlay,
		Footer: HeaderFooterBand{
			Normal:     HeaderFooterSlots{Center: center},
			Font:       fontID,
			Size:       defaultHeaderFooterSize,
			Color:      defaultHeaderFooterColor,
			EdgeOffset: 10,
		},
	}
	_, err = ed.ApplyHeaderFooter(ctx, rule)
	return err
}

// mergeToMultiPageImage 将合并页面编排结果渲染并编码为标准多页TIFF、多页JPEG XR或多页JBIG2文件
// 入参: ctx 取消上下文, outFmt 目标多页图像格式, sources 来源列表, plan 逐页计划, sourceFirstPage 来源首输出页映射, sourcePageMap 来源页码映射, output 目标输出流, options 合并选项, emitProgress 进度回调
// 返回: MergeReport 合并报告, error 渲染或编码错误
func mergeToMultiPageImage(ctx context.Context, outFmt string, sources []*preparedMergeSource, plan []MergePageSpec, sourceFirstPage map[int]int, sourcePageMap map[int]map[int]int, output io.Writer, options MergeOptions, emitProgress func(string, int, int) error) (MergeReport, error) {
	if err := validateToolPaperOptions(options.Paper); err != nil {
		return MergeReport{}, err
	}
	dpi := options.Paper.DPI
	if dpi <= 0 {
		dpi = options.DPI
	}
	if dpi <= 0 {
		dpi = 150
	}
	pages := make([]image.Image, 0, len(plan))
	if options.ContinuousPageNumbers {
		ed, err := buildMergeDocEditor(ctx, sources, plan, sourceFirstPage, sourcePageMap, "", options, nil)
		if err != nil {
			return MergeReport{}, err
		}
		defer ed.Close()
		if err := applyMergeContinuousPageNumbers(ctx, ed, 1, 0); err != nil {
			return MergeReport{}, err
		}
		ofdData, err := writeEditorStoreOFD(ctx, ed, true)
		if err != nil {
			return MergeReport{}, err
		}
		in, err := toolBytesInput(ofdData)
		if err != nil {
			return MergeReport{}, err
		}
		defer in.Close()
		rd, err := NewReaderContext(ctx, in, WithRuntime(options.Runtime), WithCompatibility(options.Compatibility))
		if err != nil {
			return MergeReport{}, err
		}
		defer rd.Close()
		pageIndices := make([]int, ed.PageCount())
		for i := range pageIndices {
			pageIndices[i] = i
		}
		if err := renderOFDReaderPagesOrdered(ctx, rd, pageIndices, dpi, options.Backends, options.RendererOptions, func(pos, _ int, img image.Image) error {
			pages = append(pages, img)
			return emitProgress("pages", pos+1, len(plan))
		}); err != nil {
			return MergeReport{}, err
		}
	} else {
		lastW, lastH := 210.0, 297.0
		for i, sp := range plan {
			if err := ctx.Err(); err != nil {
				return MergeReport{}, err
			}
			if sp.Blank {
				bw, bh := sp.WidthMM, sp.HeightMM
				if bw <= 0 || bh <= 0 {
					bw, bh = lastW, lastH
				}
				bw, bh, _ = resolveToolPaperMM(options.Paper, bw, bh)
				wPx := max(1, int(math.Round(bw*dpi/25.4)))
				hPx := max(1, int(math.Round(bh*dpi/25.4)))
				blank := image.NewRGBA(image.Rect(0, 0, wPx, hPx))
				for p := 0; p < len(blank.Pix); p++ {
					blank.Pix[p] = 255
				}
				pages = append(pages, blank)
				lastW, lastH = bw, bh
			} else {
				src := sources[sp.ItemIndex]
				deg := normalizeRotationDegrees(sp.Rotate)
				var img image.Image
				var err error
				if src.isImage {
					img, err = rotateImagePixelsContext(ctx, src.frames[sp.PageIndex].image, deg)
					if err != nil {
						return MergeReport{}, err
					}
					lastW, lastH = toolImagePageSizeMM(src.frames[sp.PageIndex], dpi)
					if deg == 90 || deg == 270 {
						lastW, lastH = lastH, lastW
					}
				} else {
					ren, rErr := src.ensureOFDRenderer(ctx, options.Runtime, options.Compatibility, dpi, options.Backends, options.RendererOptions)
					if rErr != nil {
						return MergeReport{}, rErr
					}
					rendered, rErr := ren.RenderPageToImageContext(ctx, src.mapPageIndex(sp.PageIndex))
					if rErr != nil {
						return MergeReport{}, rErr
					}
					img, err = rotateImagePixelsContext(ctx, rendered, deg)
					if err != nil {
						return MergeReport{}, err
					}
					b := img.Bounds().Size()
					lastW, lastH = float64(b.X)*25.4/dpi, float64(b.Y)*25.4/dpi
				}
				if pw, ph, fixed := resolveToolPaperMM(options.Paper, lastW, lastH); fixed {
					wPx := max(1, int(math.Round(pw*dpi/25.4)))
					hPx := max(1, int(math.Round(ph*dpi/25.4)))
					marginPx := max(0, int(math.Round(max(0, options.Paper.Margin)*dpi/25.4)))
					availW := max(1, wPx-2*marginPx)
					availH := max(1, hPx-2*marginPx)
					srcSz := img.Bounds().Size()
					scale := min(float64(availW)/float64(max(1, srcSz.X)), float64(availH)/float64(max(1, srcSz.Y)))
					dstW := max(1, int(math.Round(float64(srcSz.X)*scale)))
					dstH := max(1, int(math.Round(float64(srcSz.Y)*scale)))
					scaledImg, sErr := gfxgo.ResizeImageContext(ctx, img, dstW, dstH, gfxgo.FilterBilinear)
					if sErr != nil {
						return MergeReport{}, sErr
					}
					canvas := image.NewRGBA(image.Rect(0, 0, wPx, hPx))
					fillRGBAColor(canvas, color.RGBA{R: 255, G: 255, B: 255, A: 255})
					ox, oy := (wPx-dstW)/2, (hPx-dstH)/2
					blitToRGBAOver(canvas, image.Rect(ox, oy, ox+dstW, oy+dstH), scaledImg, scaledImg.Bounds().Min)
					img = canvas
					lastW, lastH = pw, ph
				}
				pages = append(pages, img)
			}
			if err := emitProgress("pages", i+1, len(plan)); err != nil {
				return MergeReport{}, err
			}
		}
	}
	if err := emitProgress("write", 0, 1); err != nil {
		return MergeReport{}, err
	}
	var count int64
	cw := &convertWriter{ctx: ctx, writer: output, count: &count}
	encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, 0, "", dpi)
	if err := encodeToolMultiPageImageContext(ctx, cw, pages, encOpts); err != nil {
		return MergeReport{}, err
	}
	if err := emitProgress("write", 1, 1); err != nil {
		return MergeReport{}, err
	}
	return MergeReport{
		OutputFormat: outFmt,
		Pages:        len(pages),
		Documents:    1,
		Bytes:        count,
	}, nil
}

// PlanSplit 依据所选拆分模式预算目标分卷清单、页码范围与命名，供界面预览与执行前校验
// 入参: ctx 取消上下文, input 源输入, options 拆分配置
// 返回: []SplitPlan 分卷计划列表, error 探测或参数错误
func PlanSplit(ctx context.Context, input *Input, options SplitOptions) ([]SplitPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("missing input")
	}
	if len(options.Groups) > 0 && (len(options.Ranges) > 0 || strings.TrimSpace(options.RangeExpr) != "") {
		return nil, fmt.Errorf("conflicting split groups and page ranges")
	}
	if !finite(options.DPI) {
		return nil, fmt.Errorf("DPI must be finite")
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	effRuntime, effCompat, _, _, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return nil, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	info, err := ProbeSource(ctx, input, ProbeOptions{
		InputFormat:   options.InputFormat,
		Credentials:   options.Credentials,
		PasswordUTF8:  options.PasswordUTF8,
		DocumentIndex: options.DocumentIndex,
		Compatibility: options.Compatibility,
		Runtime:       options.Runtime,
		ReaderOptions: options.ReaderOptions,
		OOXImport:     options.OOXImport,
	})
	if err != nil {
		return nil, err
	}
	return planSplitFromInfo(info, options)
}

// resolveSplitOutputFormat 解析拆分目标输出格式，空值或same沿用源格式且将不支持编码的GIF/WebP/SVG回退为PNG
// 入参: info 源文件元信息, raw 原始输出格式配置
// 返回: string 规范化输出格式标识
func resolveSplitOutputFormat(info SourceInfo, raw string) string {
	outFmt := NormalizeFormat(raw)
	if outFmt == "" || outFmt == "same" {
		if info.IsImage && (info.Format == FormatGIF || info.Format == FormatWebP || info.Format == FormatSVG) {
			return FormatPNG
		}
		return info.Format
	}
	return outFmt
}

// validateSplitTilePreset 校验按幅面切分预设枚举是否合法
// 入参: preset 切分预设
// 返回: error 非法预设错误
func validateSplitTilePreset(preset SplitTilePreset) error {
	switch SplitTilePreset(strings.ToLower(strings.TrimSpace(string(preset)))) {
	case "", SplitTile2x1, SplitTile1x2, SplitTile2x2, SplitTile3x3, SplitTileA4, SplitTileA3, "spread", "double":
		return nil
	default:
		return fmt.Errorf("unsupported split tile preset %q", preset)
	}
}

// planSplitFromInfo 基于已探测源文件元信息生成分卷计划
// 入参: info 源文件元信息, options 拆分配置
// 返回: []SplitPlan 分卷计划, error 校验错误
func planSplitFromInfo(info SourceInfo, options SplitOptions) ([]SplitPlan, error) {
	mode := SplitMode(strings.ToLower(strings.TrimSpace(string(options.Mode))))
	if mode == "" {
		if len(options.Groups) > 0 || len(options.Ranges) > 0 || strings.TrimSpace(options.RangeExpr) != "" {
			mode = SplitModeRanges
		} else {
			mode = SplitModePages
		}
	}
	stem := sanitizeToolFileStem(options.Name, "document")
	pattern := strings.TrimSpace(options.NamingPattern)
	if pattern == "" {
		pattern = "{名称}_{序号}"
	}
	totalPages := info.Pages
	if totalPages <= 0 {
		return nil, fmt.Errorf("source contains no pages")
	}
	avgPageBytes := max(int64(1), info.Bytes/int64(totalPages))
	var plans []SplitPlan
	switch mode {
	case SplitModeDocs:
		if info.IsImage {
			return nil, fmt.Errorf("split mode docs is not supported for image input")
		}
		docCount := max(1, info.DocumentCount)
		for d := range docCount {
			title := fmt.Sprintf("文档%02d", d+1)
			plans = append(plans, SplitPlan{
				Index:          d,
				Title:          title,
				DocumentIndex:  d,
				RangeText:      fmt.Sprintf("Doc_%d", d),
				EstimatedBytes: max(int64(1), info.Bytes/int64(docCount)),
			})
		}
	case SplitModeTile:
		if err := validateSplitTilePreset(options.TilePreset); err != nil {
			return nil, err
		}
		outFmt := resolveSplitOutputFormat(info, options.OutputFormat)
		if !isToolImageFormat(outFmt) {
			totalTiles := 0
			allPages := make([]int, totalPages)
			for p := range totalPages {
				allPages[p] = p
				cols, rows := resolveSplitTileGridForPage(info, p, options)
				totalTiles += cols * rows
			}
			rangeText := "1"
			if totalTiles > 1 {
				rangeText = fmt.Sprintf("1-%d", totalTiles)
			}
			plans = append(plans, SplitPlan{
				Index:          0,
				Title:          "切页",
				Pages:          allPages,
				RangeText:      rangeText,
				EstimatedBytes: max(int64(1), info.Bytes),
			})
			break
		}
		seq := 0
		for p := range totalPages {
			cols, rows := resolveSplitTileGridForPage(info, p, options)
			for r := range rows {
				for c := range cols {
					title := fmt.Sprintf("切块%02d", seq+1)
					plans = append(plans, SplitPlan{
						Index:          seq,
						Title:          title,
						Pages:          []int{p},
						RangeText:      fmt.Sprintf("P%d(%d,%d)", p+1, r+1, c+1),
						EstimatedBytes: max(int64(1), avgPageBytes/int64(max(1, cols*rows))),
						TileRow:        r,
						TileCol:        c,
						TileRows:       rows,
						TileCols:       cols,
					})
					seq++
				}
			}
		}
	case SplitModeParity:
		var odd, even []int
		for p := range totalPages {
			if (p+1)%2 == 1 {
				odd = append(odd, p)
			} else {
				even = append(even, p)
			}
		}
		if len(odd) > 0 {
			plans = append(plans, SplitPlan{Index: len(plans), Title: "奇数页", Pages: odd, RangeText: formatZeroBasedPagesCompact(odd), EstimatedBytes: int64(len(odd)) * avgPageBytes})
		}
		if len(even) > 0 {
			plans = append(plans, SplitPlan{Index: len(plans), Title: "偶数页", Pages: even, RangeText: formatZeroBasedPagesCompact(even), EstimatedBytes: int64(len(even)) * avgPageBytes})
		}
	case SplitModePages:
		step := options.PageCount
		if step <= 0 {
			step = 1
		}
		for start := 0; start < totalPages; start += step {
			end := min(totalPages, start+step)
			pages := make([]int, end-start)
			for i := range pages {
				pages[i] = start + i
			}
			plans = append(plans, SplitPlan{Index: len(plans), Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: int64(len(pages)) * avgPageBytes})
		}
	case SplitModeParts:
		parts := options.PartCount
		if parts <= 0 {
			parts = 2
		}
		if parts > totalPages {
			parts = totalPages
		}
		base := totalPages / parts
		rem := totalPages % parts
		cur := 0
		for i := range parts {
			sz := base
			if i < rem {
				sz++
			}
			pages := make([]int, sz)
			for j := range sz {
				pages[j] = cur + j
			}
			cur += sz
			plans = append(plans, SplitPlan{Index: i, Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: int64(len(pages)) * avgPageBytes})
		}
	case SplitModeOutline:
		level := options.OutlineLevel
		if level <= 0 {
			level = 1
		}
		var anchors []splitOutlineAnchor
		collectSplitOutlineAnchors(info.Outlines, level, totalPages, &anchors)
		if len(anchors) == 0 {
			all := make([]int, totalPages)
			for i := range all {
				all[i] = i
			}
			plans = append(plans, SplitPlan{Index: 0, Title: stem, Pages: all, RangeText: formatZeroBasedPagesCompact(all), EstimatedBytes: info.Bytes})
		} else {
			if anchors[0].page > 0 {
				lead := make([]int, anchors[0].page)
				for i := range lead {
					lead[i] = i
				}
				plans = append(plans, SplitPlan{Index: len(plans), Title: "封面目录", Pages: lead, RangeText: formatZeroBasedPagesCompact(lead), EstimatedBytes: int64(len(lead)) * avgPageBytes})
			}
			for i, a := range anchors {
				end := totalPages
				if i+1 < len(anchors) {
					end = anchors[i+1].page
				}
				if end <= a.page {
					continue
				}
				pages := make([]int, end-a.page)
				for j := range pages {
					pages[j] = a.page + j
				}
				plans = append(plans, SplitPlan{Index: len(plans), Title: sanitizeToolFileStem(a.title, fmt.Sprintf("第%02d章", len(plans)+1)), Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: int64(len(pages)) * avgPageBytes})
			}
		}
	case SplitModeSize:
		limit := options.MaxBytes
		if limit <= 0 {
			limit = 10 << 20
		}
		outFmt := resolveSplitOutputFormat(info, options.OutputFormat)
		estPerPart := max(1, int(limit/max(int64(1), avgPageBytes)))
		if isToolImageFormat(outFmt) && !isMultiPageToolImageFormat(outFmt) {
			estPerPart = 1
		}
		for start := 0; start < totalPages; start += estPerPart {
			end := min(totalPages, start+estPerPart)
			pages := make([]int, end-start)
			for j := range pages {
				pages[j] = start + j
			}
			plans = append(plans, SplitPlan{Index: len(plans), Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: min(limit, int64(len(pages))*avgPageBytes)})
		}
	case SplitModeRanges:
		if len(options.Groups) > 0 {
			for i, g := range options.Groups {
				if len(g) == 0 {
					return nil, fmt.Errorf("split group %d is empty", i)
				}
				for _, idx := range g {
					if idx < 0 || idx >= totalPages {
						return nil, fmt.Errorf("split group %d page index %d out of range", i, idx)
					}
				}
				pages := slices.Clone(g)
				plans = append(plans, SplitPlan{Index: len(plans), Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: int64(len(pages)) * avgPageBytes})
			}
			break
		}
		exprs := slices.Clone(options.Ranges)
		if len(exprs) == 0 && strings.TrimSpace(options.RangeExpr) != "" {
			for _, seg := range strings.Split(options.RangeExpr, ";") {
				if trimmed := strings.TrimSpace(seg); trimmed != "" {
					exprs = append(exprs, trimmed)
				}
			}
		}
		if len(exprs) == 0 {
			all := make([]int, totalPages)
			for i := range all {
				all[i] = i
			}
			plans = append(plans, SplitPlan{Index: 0, Pages: all, RangeText: formatZeroBasedPagesCompact(all), EstimatedBytes: info.Bytes})
		} else {
			for _, expr := range exprs {
				pages, err := ParsePageRange(expr, totalPages)
				if err != nil {
					return nil, fmt.Errorf("invalid split range %q: %w", expr, err)
				}
				if len(pages) == 0 {
					continue
				}
				plans = append(plans, SplitPlan{Index: len(plans), Pages: pages, RangeText: formatZeroBasedPagesCompact(pages), EstimatedBytes: int64(len(pages)) * avgPageBytes})
			}
		}
	default:
		return nil, fmt.Errorf("unsupported split mode %q", options.Mode)
	}
	usedNames := make(map[string]bool, len(plans))
	for i := range plans {
		plans[i].Index = i
		name := formatSplitPartName(pattern, stem, i+1, plans[i].RangeText, plans[i].Title)
		plans[i].Name = dedupToolFileName(usedNames, name)
	}
	return plans, nil
}

// resolveSplitTileGridForPage 根据指定页物理尺寸与按幅面切分预设或自定义行列计算切分网格(cols, rows)
// 入参: info 源文件元信息, pageIdx 零基页码, options 拆分配置
// 返回: int 列数, int 行数
func resolveSplitTileGridForPage(info SourceInfo, pageIdx int, options SplitOptions) (int, int) {
	preset := SplitTilePreset(strings.ToLower(strings.TrimSpace(string(options.TilePreset))))
	switch preset {
	case SplitTile2x1, "spread", "double":
		return 2, 1
	case SplitTile1x2:
		return 1, 2
	case SplitTile2x2:
		return 2, 2
	case SplitTile3x3:
		return 3, 3
	case SplitTileA4, SplitTileA3:
		targetRatio := 297.0 / 210.0
		if preset == SplitTileA3 {
			targetRatio = 420.0 / 297.0
		}
		var sz PageSizeInfo
		if pageIdx >= 0 && pageIdx < len(info.PageSizes) {
			sz = info.PageSizes[pageIdx]
		} else if len(info.PageSizes) > 0 {
			sz = info.PageSizes[0]
		}
		if sz.WidthMM > 0 && sz.HeightMM > 0 {
			w, h := sz.WidthMM, sz.HeightMM
			if h >= w {
				rows := max(1, int(math.Ceil(h/(w*targetRatio))))
				return 1, rows
			}
			cols := max(1, int(math.Ceil(w/(h*targetRatio))))
			return cols, 1
		}
		return 1, 2
	default:
		cols := max(1, options.TileCols)
		rows := max(1, options.TileRows)
		if options.TileCols <= 0 && options.TileRows <= 0 {
			return 2, 1
		}
		return cols, rows
	}
}

// collectSplitOutlineAnchors 收集指定层级及以上的有效目录起始页（去重并按页序升序排列）
// 入参: nodes 目录树, maxLevel 目标层级, totalPages 总页数, dst 输出切片指针
func collectSplitOutlineAnchors(nodes []OutlineNode, maxLevel, totalPages int, dst *[]splitOutlineAnchor) {
	var walk func(list []OutlineNode)
	walk = func(list []OutlineNode) {
		for _, n := range list {
			if n.Level <= maxLevel && n.Page >= 1 && n.Page <= totalPages {
				*dst = append(*dst, splitOutlineAnchor{page: n.Page - 1, title: n.Title})
			}
			if n.Level < maxLevel && len(n.Children) > 0 {
				walk(n.Children)
			}
		}
	}
	walk(nodes)
	slices.SortStableFunc(*dst, func(a, b splitOutlineAnchor) int {
		if a.page < b.page {
			return -1
		}
		if a.page > b.page {
			return 1
		}
		return 0
	})
	dedup := (*dst)[:0]
	for _, item := range *dst {
		if len(dedup) == 0 || dedup[len(dedup)-1].page != item.page {
			dedup = append(dedup, item)
		}
	}
	*dst = dedup
}

// formatZeroBasedPagesCompact 将零基页码列表格式化为紧凑的一基范围文本（如1-3,5）
// 入参: pages 零基页码切片
// 返回: string 一基页码表达文本
func formatZeroBasedPagesCompact(pages []int) string {
	if len(pages) == 0 {
		return ""
	}
	var parts []string
	start, prev := pages[0]+1, pages[0]+1
	for _, p := range pages[1:] {
		cur := p + 1
		if cur == prev+1 {
			prev = cur
			continue
		}
		if start == prev {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
		start, prev = cur, cur
	}
	if start == prev {
		parts = append(parts, strconv.Itoa(start))
	} else {
		parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
	}
	return strings.Join(parts, ",")
}

// formatSplitPartName 根据命名模板替换{名称}、{序号}、{页段}与{标题}占位符生成安全文件名
// 入参: pattern 命名模板, stem 源文件名主干, seq 1基序号, rangeText 页段描述, title 章节或块标题
// 返回: string 生成的文件名主干（不含扩展名）
func formatSplitPartName(pattern, stem string, seq int, rangeText, title string) string {
	cleanTitle := sanitizeToolFileStem(title, "")
	titleToken := cleanTitle
	if titleToken == "" {
		titleToken = fmt.Sprintf("%02d", seq)
	}
	replacer := strings.NewReplacer(
		"{名称}", stem,
		"{序号}", fmt.Sprintf("%02d", seq),
		"{页段}", strings.ReplaceAll(rangeText, ",", "_"),
		"{标题}", titleToken,
	)
	name := replacer.Replace(pattern)
	if cleanTitle != "" && !strings.Contains(pattern, "{标题}") && !strings.HasPrefix(title, "切块") && cleanTitle != stem {
		name = name + "_" + cleanTitle
	}
	return sanitizeToolFileStem(name, fmt.Sprintf("%s_%02d", stem, seq))
}

// Split 执行文档或全格式图像的8模式拆分，通过PartOutput流式交付各分卷或自动打包输出至output
// 支持PDF原生对象级直通拆分、OFD矢量直通拆分、按体积上限二分收敛及按幅面无损裁剪
// 入参: ctx 取消上下文, input 源输入, output ZIP打包输出流（与PartOutput二选一）, options 拆分选项
// 返回: SplitReport 拆分报告, error 拆分、写出或取消错误
func Split(ctx context.Context, input *Input, output io.Writer, options SplitOptions) (SplitReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SplitReport{}, err
	}
	if input == nil {
		return SplitReport{}, fmt.Errorf("missing input")
	}
	if output != nil && options.PartOutput != nil {
		return SplitReport{}, fmt.Errorf("conflicting split output writer and part output callback")
	}
	if options.PartOutput == nil && output == nil {
		return SplitReport{}, fmt.Errorf("missing split output target")
	}
	if len(options.Groups) > 0 && (len(options.Ranges) > 0 || strings.TrimSpace(options.RangeExpr) != "") {
		return SplitReport{}, fmt.Errorf("conflicting split groups and page ranges")
	}
	if options.KeepPassword && options.AllowDecrypted {
		return SplitReport{}, fmt.Errorf("conflicting keep password and allow decrypted options")
	}
	if !finite(options.DPI) {
		return SplitReport{}, fmt.Errorf("DPI must be finite")
	}
	if err := options.Compression.Validate(); err != nil {
		return SplitReport{}, err
	}
	effRuntime, effCompat, password, decrypter, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return SplitReport{}, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	info, err := ProbeSource(ctx, input, ProbeOptions{
		InputFormat:   options.InputFormat,
		Credentials:   options.Credentials,
		PasswordUTF8:  options.PasswordUTF8,
		DocumentIndex: options.DocumentIndex,
		Compatibility: options.Compatibility,
		Runtime:       options.Runtime,
		ReaderOptions: options.ReaderOptions,
		OOXImport:     options.OOXImport,
	})
	if err != nil {
		return SplitReport{}, err
	}
	if info.Pages <= 0 {
		return SplitReport{}, fmt.Errorf("source contains no pages")
	}
	outFmt := resolveSplitOutputFormat(info, options.OutputFormat)
	if outFmt == FormatGIF || outFmt == FormatWebP || outFmt == FormatSVG {
		return SplitReport{}, fmt.Errorf("unsupported split output format %q", options.OutputFormat)
	}
	if len(options.OutputPassword) > 0 && !formatSupportsPasswordEncryption(outFmt) {
		return SplitReport{}, fmt.Errorf("output format %s does not support encryption: %w", outFmt, ErrEncryptionPolicyRequired)
	}
	keptOutPwd, err := resolveSplitEncryptionPolicy(ctx, input, info, outFmt, options, effRuntime, effCompat, password, decrypter)
	if err != nil {
		return SplitReport{}, err
	}
	defer clear(keptOutPwd)
	if len(keptOutPwd) > 0 {
		options.OutputPassword = keptOutPwd
	}
	mode := SplitMode(strings.ToLower(strings.TrimSpace(string(options.Mode))))
	if mode == "" {
		if len(options.Groups) > 0 || len(options.Ranges) > 0 || strings.TrimSpace(options.RangeExpr) != "" {
			mode = SplitModeRanges
		} else {
			mode = SplitModePages
		}
	}
	var zw *zip.Writer
	var zipCount int64
	emitPart := options.PartOutput
	if emitPart == nil {
		if err := sameOutputFile(input.info, output); err != nil {
			return SplitReport{}, err
		}
		cw := &convertWriter{ctx: ctx, writer: output, count: &zipCount}
		zw = zip.NewWriter(cw)
		emitPart = func(part SplitPartInfo, export func(io.Writer) error) error {
			entry, zErr := createToolZipEntry(zw, part.Name+"."+part.Extension)
			if zErr != nil {
				return zErr
			}
			return export(entry)
		}
	} else {
		rawEmit := emitPart
		emitPart = func(part SplitPartInfo, export func(io.Writer) error) error {
			return rawEmit(part, func(w io.Writer) error {
				if w == nil {
					return fmt.Errorf("missing output writer")
				}
				if err := sameOutputFile(input.info, w); err != nil {
					return err
				}
				return export(w)
			})
		}
	}
	emitProgress := func(stage string, done, total int) error {
		if options.OnProgress == nil {
			return ctx.Err()
		}
		if err := options.OnProgress(ConvertProgress{Stage: stage, Completed: done, Total: total}); err != nil {
			return err
		}
		return ctx.Err()
	}
	report := SplitReport{
		InputFormat:  info.Format,
		OutputFormat: outFmt,
	}
	var runErr error
	switch mode {
	case SplitModeDocs:
		runErr = executeSplitByDocument(ctx, input, info, outFmt, options, emitPart, emitProgress, &report)
	case SplitModeTile:
		runErr = executeSplitByTile(ctx, input, info, outFmt, options, emitPart, emitProgress, &report)
	case SplitModeSize:
		runErr = executeSplitByMaxBytes(ctx, input, info, outFmt, options, password, emitPart, emitProgress, &report)
	default:
		plans, pErr := planSplitFromInfo(info, options)
		if pErr != nil {
			runErr = pErr
		} else {
			runErr = executeSplitPlans(ctx, input, info, outFmt, plans, options, password, emitPart, emitProgress, &report)
		}
	}
	if zw != nil {
		closeErr := zw.Close()
		if runErr == nil {
			runErr = closeErr
		}
		if runErr == nil {
			report.TotalBytes = zipCount
		}
	}
	if runErr != nil {
		return SplitReport{}, runErr
	}
	return report, nil
}

// executeSplitByDocument 按多文档OFD或XPS包内子文档逐一提取为独立单文档输出
// 入参: ctx 取消上下文, input 源输入, info 元信息, outFmt 目标格式, options 配置, emitPart 写出回调, emitProgress 进度回调, report 输出报告指针
// 返回: error 执行错误
func executeSplitByDocument(ctx context.Context, input *Input, info SourceInfo, outFmt string, options SplitOptions, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	if info.IsImage {
		return fmt.Errorf("split mode docs is not supported for image input")
	}
	if isToolImageFormat(outFmt) {
		return fmt.Errorf("split mode docs requires document output format, got %q", outFmt)
	}
	docCount := max(1, info.DocumentCount)
	plans, err := planSplitFromInfo(info, options)
	if err != nil {
		return err
	}
	docPageCounts := make([]int, docCount)
	switch info.Format {
	case FormatOFD:
		rdOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
		if rd, rErr := NewReaderContext(ctx, input, rdOpts...); rErr == nil {
			for d := range docCount {
				if cnt, cErr := rd.DocumentPageCountContext(ctx, d); cErr == nil && cnt > 0 {
					docPageCounts[d] = cnt
				}
			}
			_ = rd.Close()
		}
	case FormatXPS, FormatOXPS:
		xpsOpts := xpsgo.DefaultReaderOptions()
		options.Runtime.applyXPSLimits(&xpsOpts.Limits)
		if pkg, pErr := xpsgo.NewReader(ctx, input, input.Size(), &xpsOpts); pErr == nil {
			for d := range docCount {
				if doc, dErr := pkg.Document(d); dErr == nil && len(doc.Pages) > 0 {
					docPageCounts[d] = len(doc.Pages)
				}
			}
			_ = pkg.Close()
		}
	default:
		if docCount == 1 && info.Pages > 0 {
			docPageCounts[0] = info.Pages
		}
	}
	renOpts := slices.Clone(options.RendererOptions)
	if options.DPI > 0 {
		renOpts = append(renOpts, WithDPI(options.DPI))
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	for i, pl := range plans {
		if err := emitProgress("pages", i, docCount); err != nil {
			return err
		}
		var partPages []int
		if pl.DocumentIndex >= 0 && pl.DocumentIndex < len(docPageCounts) && docPageCounts[pl.DocumentIndex] > 0 {
			partPages = make([]int, docPageCounts[pl.DocumentIndex])
			for p := range partPages {
				partPages[p] = p
			}
		}
		var partBytes int64
		var actualPages int
		partInfo := SplitPartInfo{
			Index:     i,
			Name:      pl.Name,
			Title:     pl.Title,
			Extension: ext,
			MIME:      mime,
			Pages:     partPages,
			RangeText: pl.RangeText,
		}
		err := emitPart(partInfo, func(w io.Writer) error {
			convOpts := ConvertOptions{
				Runtime:         options.Runtime,
				InputFormat:     info.Format,
				OutputFormat:    outFmt,
				DocumentIndex:   pl.DocumentIndex,
				ExtractDocument: true,
				Credentials:     options.Credentials,
				PasswordUTF8:    options.PasswordUTF8,
				OutputPassword:  options.OutputPassword,
				KeepPassword:    options.KeepPassword && !options.AllowDecrypted,
				Compression:     options.Compression,
				Compatibility:   options.Compatibility,
				OOXImport:       options.OOXImport,
				Backends:        options.Backends,
				ReaderOptions:   options.ReaderOptions,
				RendererOptions: renOpts,
			}
			if info.Format == FormatOFD && outFmt == FormatOFD && options.AllowDecrypted && len(options.OutputPassword) == 0 {
				rdOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
				if pl.DocumentIndex > 0 {
					rdOpts = append(rdOpts, WithDocumentIndex(pl.DocumentIndex))
				}
				rd, rErr := NewReaderContext(ctx, input, rdOpts...)
				if rErr != nil {
					return rErr
				}
				defer rd.Close()
				extracted, exErr := extractConvertDocument(ctx, rd, convOpts)
				if exErr != nil {
					return exErr
				}
				defer extracted.Close()
				ed, eErr := extracted.EditorContext(ctx)
				if eErr != nil {
					return eErr
				}
				defer ed.Close()
				if options.Compatibility != (CompatibilityOptions{}) {
					ed.SetCompatibility(options.Compatibility)
				}
				if options.Backends != nil {
					ed.SetRenderBackends(*options.Backends)
				}
				applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
				actualPages = ed.PageCount()
				n, wErr := ed.WriteToWithOptions(ctx, w, WriteOptions{
					Format:         FormatOFD,
					Compression:    options.Compression,
					AllowDecrypted: true,
				})
				if wErr != nil {
					return wErr
				}
				partBytes = n
				return nil
			}
			rep, cErr := Convert(ctx, input, w, convOpts)
			if cErr != nil {
				return cErr
			}
			partBytes = rep.Bytes
			actualPages = rep.Pages
			return nil
		})
		if err != nil {
			return err
		}
		if len(partInfo.Pages) == 0 && actualPages > 0 {
			partInfo.Pages = make([]int, actualPages)
			for p := range partInfo.Pages {
				partInfo.Pages[p] = p
			}
		}
		partInfo.Bytes = partBytes
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += partBytes
	}
	return emitProgress("pages", docCount, docCount)
}

// executeSplitPlans 按已规划的页码分组将文档或图像拆分为多个输出分卷
// 入参: ctx 取消上下文, input 源输入, info 元信息, outFmt 目标格式, plans 分卷计划, options 配置, password 汇总解密口令, emitPart 写出回调, emitProgress 进度回调, report 报告指针
// 返回: error 执行错误
func executeSplitPlans(ctx context.Context, input *Input, info SourceInfo, outFmt string, plans []SplitPlan, options SplitOptions, password []byte, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	if len(plans) == 0 {
		return fmt.Errorf("no split parts generated")
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	if info.IsImage {
		return executeSplitImagePlans(ctx, input, info, outFmt, plans, options, emitPart, emitProgress, report)
	}
	if info.Format == FormatPDF && outFmt == FormatPDF && isToolCompressionUnchanged(options.Compression) && (!info.Encrypted || len(options.OutputPassword) > 0) {
		return executeSplitPDFDirect(ctx, input, plans, options, password, emitPart, emitProgress, report)
	}
	baseRd, _, cleanup, err := openToolOFDReader(ctx, input, info.Format, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.ReaderOptions, options.OOXImport, options.Backends, options.RendererOptions, nil, false, false, true)
	if err != nil {
		return err
	}
	defer cleanup()
	usedNames := make(map[string]bool, len(plans))
	for i, pl := range plans {
		if err := emitProgress("pages", i, len(plans)); err != nil {
			return err
		}
		if isToolImageFormat(outFmt) && !isMultiPageToolImageFormat(outFmt) && len(pl.Pages) > 1 {
			for k, pi := range pl.Pages {
				var partBytes int64
				partInfo := SplitPartInfo{
					Index:     len(report.Parts),
					Name:      dedupToolFileName(usedNames, fmt.Sprintf("%s_%02d", pl.Name, k+1)),
					Title:     pl.Title,
					Extension: ext,
					MIME:      mime,
					Pages:     []int{pi},
					RangeText: strconv.Itoa(pi + 1),
				}
				err := emitPart(partInfo, func(w io.Writer) error {
					n, wErr := writeOFDSubsetFromReaderToFormat(ctx, baseRd, []int{pi}, outFmt, options, w)
					if wErr != nil {
						return wErr
					}
					partBytes = n
					return nil
				})
				if err != nil {
					return err
				}
				partInfo.Bytes = partBytes
				report.Parts = append(report.Parts, partInfo)
				report.TotalBytes += partBytes
			}
			continue
		}
		var partBytes int64
		partInfo := SplitPartInfo{
			Index:     len(report.Parts),
			Name:      dedupToolFileName(usedNames, pl.Name),
			Title:     pl.Title,
			Extension: ext,
			MIME:      mime,
			Pages:     slices.Clone(pl.Pages),
			RangeText: pl.RangeText,
		}
		err := emitPart(partInfo, func(w io.Writer) error {
			n, wErr := writeOFDSubsetFromReaderToFormat(ctx, baseRd, pl.Pages, outFmt, options, w)
			if wErr != nil {
				return wErr
			}
			partBytes = n
			return nil
		})
		if err != nil {
			return err
		}
		partInfo.Bytes = partBytes
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += partBytes
	}
	return emitProgress("pages", len(plans), len(plans))
}

// executeSplitPDFDirect 对同格式PDF拆分走pdfgo原生对象级选页重写快路径，避免中转损耗
// 入参: ctx 取消上下文, input 源PDF输入, plans 分卷计划, options 配置, password 汇总解密口令, emitPart 写出回调, emitProgress 进度回调, report 报告指针
// 返回: error 执行错误
func executeSplitPDFDirect(ctx context.Context, input *Input, plans []SplitPlan, options SplitOptions, password []byte, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: options.Runtime.pdfMaxStreamBytes()}
	if len(password) > 0 {
		pdfOpts.Password = slices.Clone(password)
		defer clear(pdfOpts.Password)
		pdfOpts.PasswordUTF8 = options.PasswordUTF8
	}
	rd, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfOpts)
	if err != nil {
		return wrapPDFOpenError(err, len(password) > 0)
	}
	defer rd.Close()
	usedNames := make(map[string]bool, len(plans))
	for i, pl := range plans {
		if err := emitProgress("pages", i, len(plans)); err != nil {
			return err
		}
		var partBytes int64
		partInfo := SplitPartInfo{
			Index:     i,
			Name:      dedupToolFileName(usedNames, pl.Name),
			Title:     pl.Title,
			Extension: "pdf",
			MIME:      "application/pdf",
			Pages:     slices.Clone(pl.Pages),
			RangeText: pl.RangeText,
		}
		err := emitPart(partInfo, func(w io.Writer) error {
			if err := sameOutputFile(input.info, w); err != nil {
				return err
			}
			var count int64
			cw := &convertWriter{ctx: ctx, writer: w, count: &count}
			rwOpts := pdfgo.RewriteOptions{Pages: pl.Pages}
			if len(options.OutputPassword) > 0 {
				rwOpts.Encryption = &pdfgo.EncryptionOptions{UserPassword: options.OutputPassword, OwnerPassword: options.OutputPassword}
			}
			if _, rErr := rd.RewriteTo(ctx, cw, rwOpts); rErr != nil {
				return rErr
			}
			partBytes = count
			return nil
		})
		if err != nil {
			return err
		}
		partInfo.Bytes = partBytes
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += partBytes
	}
	return emitProgress("pages", len(plans), len(plans))
}

// executeSplitImagePlans 将多页图像（如多页TIFF/JBIG2/JXR与多帧JXL）按分组计划拆分为图像或文档分卷
// 入参: ctx 取消上下文, input 源图像输入, info 元信息, outFmt 目标格式, plans 分卷计划, options 配置, emitPart 写出回调, emitProgress 进度回调, report 报告指针
// 返回: error 执行错误
func executeSplitImagePlans(ctx context.Context, input *Input, info SourceInfo, outFmt string, plans []SplitPlan, options SplitOptions, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	data, err := readInputBytesContext(ctx, input)
	if err != nil {
		return err
	}
	frames, err := decodeToolImagePagesContext(ctx, data, info.Format, options.DPI, options.Runtime)
	if err != nil {
		return err
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", options.DPI)
	usedNames := make(map[string]bool, len(plans))
	for i, pl := range plans {
		if err := emitProgress("pages", i, len(plans)); err != nil {
			return err
		}
		if isToolImageFormat(outFmt) && !isMultiPageToolImageFormat(outFmt) && len(pl.Pages) > 1 {
			for k, pi := range pl.Pages {
				var partBytes int64
				partInfo := SplitPartInfo{
					Index:     len(report.Parts),
					Name:      dedupToolFileName(usedNames, fmt.Sprintf("%s_%02d", pl.Name, k+1)),
					Title:     pl.Title,
					Extension: ext,
					MIME:      mime,
					Pages:     []int{pi},
					RangeText: strconv.Itoa(pi + 1),
				}
				err := emitPart(partInfo, func(w io.Writer) error {
					var count int64
					cw := &convertWriter{ctx: ctx, writer: w, count: &count}
					if eErr := encodeToolImageContext(ctx, cw, frames[pi].image, encOpts); eErr != nil {
						return eErr
					}
					partBytes = count
					return nil
				})
				if err != nil {
					return err
				}
				partInfo.Bytes = partBytes
				report.Parts = append(report.Parts, partInfo)
				report.TotalBytes += partBytes
			}
			continue
		}
		var partBytes int64
		partInfo := SplitPartInfo{
			Index:     len(report.Parts),
			Name:      dedupToolFileName(usedNames, pl.Name),
			Title:     pl.Title,
			Extension: ext,
			MIME:      mime,
			Pages:     slices.Clone(pl.Pages),
			RangeText: pl.RangeText,
		}
		err := emitPart(partInfo, func(w io.Writer) error {
			var count int64
			cw := &convertWriter{ctx: ctx, writer: w, count: &count}
			if isToolImageFormat(outFmt) {
				if isMultiPageToolImageFormat(outFmt) && len(pl.Pages) > 1 {
					imgs := make([]image.Image, len(pl.Pages))
					for k, pi := range pl.Pages {
						imgs[k] = frames[pi].image
					}
					if eErr := encodeToolMultiPageImageContext(ctx, cw, imgs, encOpts); eErr != nil {
						return eErr
					}
				} else {
					frame := frames[pl.Pages[0]]
					if frame.singlePage {
						if n, handled, tErr := tryToolLosslessTranscode(ctx, w, frame.rawData, frame.format, outFmt, encOpts); tErr != nil {
							return tErr
						} else if handled {
							partBytes = n
							return nil
						}
					}
					if eErr := encodeToolImageContext(ctx, cw, frame.image, encOpts); eErr != nil {
						return eErr
					}
				}
				partBytes = count
				return nil
			}
			ed := NewEditor()
			defer ed.Close()
			if options.Runtime != nil {
				ed.SetRuntime(options.Runtime)
			}
			if options.Compatibility != (CompatibilityOptions{}) {
				ed.SetCompatibility(options.Compatibility)
			}
			if options.Backends != nil {
				ed.SetRenderBackends(*options.Backends)
			}
			applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
			for _, pi := range pl.Pages {
				if _, _, aErr := appendMergeImagePage(ctx, ed, frames[pi], 0, PaperOptions{Preset: PaperKeep}, options.DPI); aErr != nil {
					return aErr
				}
			}
			n, wErr := ed.WriteToWithOptions(ctx, w, WriteOptions{Format: outFmt, Compression: options.Compression, OutputPassword: options.OutputPassword, AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0})
			if wErr != nil {
				return wErr
			}
			partBytes = n
			return nil
		})
		if err != nil {
			return err
		}
		partInfo.Bytes = partBytes
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += partBytes
	}
	return emitProgress("pages", len(plans), len(plans))
}

// executeSplitByTile 按单页幅面（双联中切、长图按纸张切页或宫格切图）无损裁剪拆分
// 入参: ctx 取消上下文, input 源输入, info 元信息, outFmt 目标格式, options 配置, emitPart 写出回调, emitProgress 进度回调, report 报告指针
// 返回: error 执行错误
func executeSplitByTile(ctx context.Context, input *Input, info SourceInfo, outFmt string, options SplitOptions, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	if err := validateSplitTilePreset(options.TilePreset); err != nil {
		return err
	}
	plans, err := planSplitFromInfo(info, options)
	if err != nil {
		return err
	}
	stem := sanitizeToolFileStem(options.Name, "document")
	pattern := strings.TrimSpace(options.NamingPattern)
	if pattern == "" {
		pattern = "{名称}_{序号}"
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	usedNames := make(map[string]bool)
	if info.IsImage {
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return err
		}
		frames, err := decodeToolImagePagesContext(ctx, data, info.Format, options.DPI, options.Runtime)
		if err != nil {
			return err
		}
		if isToolImageFormat(outFmt) {
			totalTiles := 0
			pageGrids := make([][2]int, len(frames))
			for p := range frames {
				cols, rows := resolveSplitTileGridForPage(info, p, options)
				pageGrids[p] = [2]int{cols, rows}
				totalTiles += cols * rows
			}
			tileIdx := 0
			for p, frame := range frames {
				if err := ctx.Err(); err != nil {
					return err
				}
				cols, rows := pageGrids[p][0], pageGrids[p][1]
				b := frame.image.Bounds()
				w, h := b.Dx(), b.Dy()
				tileDPI := options.DPI
				if tileDPI <= 0 && frame.xdpi > 0 && finite(frame.xdpi) {
					tileDPI = frame.xdpi
				}
				encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", tileDPI)
				for r := range rows {
					y0 := b.Min.Y + r*h/rows
					y1 := b.Min.Y + (r+1)*h/rows
					for c := range cols {
						if err := emitProgress("pages", tileIdx, totalTiles); err != nil {
							return err
						}
						x0 := b.Min.X + c*w/cols
						x1 := b.Min.X + (c+1)*w/cols
						sub := subImageZeroOrigin(frame.image, image.Rect(x0, y0, x1, y1))
						partName := formatSplitPartName(pattern, stem, tileIdx+1, fmt.Sprintf("%02d", tileIdx+1), fmt.Sprintf("切块%02d", tileIdx+1))
						partTitle := fmt.Sprintf("切块%02d", tileIdx+1)
						rangeText := fmt.Sprintf("%d", tileIdx+1)
						if tileIdx < len(plans) {
							partName = plans[tileIdx].Name
							partTitle = plans[tileIdx].Title
							rangeText = plans[tileIdx].RangeText
						}
						partInfo := SplitPartInfo{
							Index:     tileIdx,
							Name:      dedupToolFileName(usedNames, partName),
							Title:     partTitle,
							Extension: ext,
							MIME:      mime,
							Pages:     []int{p},
							RangeText: rangeText,
						}
						var written int64
						if err := emitPart(partInfo, func(w io.Writer) error {
							var count int64
							cw := &convertWriter{ctx: ctx, writer: w, count: &count}
							if eErr := encodeToolImageContext(ctx, cw, sub, encOpts); eErr != nil {
								return eErr
							}
							written = count
							return nil
						}); err != nil {
							return err
						}
						partInfo.Bytes = written
						report.Parts = append(report.Parts, partInfo)
						report.TotalBytes += written
						tileIdx++
					}
				}
			}
			return emitProgress("pages", totalTiles, totalTiles)
		}
		type splitTileFrame struct {
			img     image.Image
			xdpi    float64
			ydpi    float64
			pageIdx int
		}
		var tiles []splitTileFrame
		for p, frame := range frames {
			if err := ctx.Err(); err != nil {
				return err
			}
			cols, rows := resolveSplitTileGridForPage(info, p, options)
			b := frame.image.Bounds()
			w, h := b.Dx(), b.Dy()
			for r := range rows {
				y0 := b.Min.Y + r*h/rows
				y1 := b.Min.Y + (r+1)*h/rows
				for c := range cols {
					if err := ctx.Err(); err != nil {
						return err
					}
					x0 := b.Min.X + c*w/cols
					x1 := b.Min.X + (c+1)*w/cols
					sub := subImageZeroOrigin(frame.image, image.Rect(x0, y0, x1, y1))
					tiles = append(tiles, splitTileFrame{img: sub, xdpi: frame.xdpi, ydpi: frame.ydpi, pageIdx: p})
				}
			}
		}
		rangeText := "1"
		if len(tiles) > 1 {
			rangeText = fmt.Sprintf("1-%d", len(tiles))
		}
		partName := formatSplitPartName(pattern, stem, 1, rangeText, "切页")
		partPages := make([]int, len(frames))
		for p := range frames {
			partPages[p] = p
		}
		if len(plans) == 1 {
			partName = plans[0].Name
			partPages = slices.Clone(plans[0].Pages)
			rangeText = plans[0].RangeText
		}
		partInfo := SplitPartInfo{Index: 0, Name: dedupToolFileName(usedNames, partName), Title: "切页", Extension: ext, MIME: mime, Pages: partPages, RangeText: rangeText}
		var written int64
		err = emitPart(partInfo, func(w io.Writer) error {
			ed := NewEditor()
			defer ed.Close()
			if options.Runtime != nil {
				ed.SetRuntime(options.Runtime)
			}
			if options.Compatibility != (CompatibilityOptions{}) {
				ed.SetCompatibility(options.Compatibility)
			}
			if options.Backends != nil {
				ed.SetRenderBackends(*options.Backends)
			}
			applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
			for idx, tile := range tiles {
				if err := emitProgress("pages", idx, len(tiles)); err != nil {
					return err
				}
				tileDPI := max(96, options.DPI)
				xdpi, ydpi := tile.xdpi, tile.ydpi
				if xdpi <= 0 || ydpi <= 0 || !finite(xdpi) || !finite(ydpi) {
					xdpi, ydpi = tileDPI, tileDPI
				}
				if _, _, aErr := appendMergeImagePage(ctx, ed, decodedToolImage{image: tile.img, format: FormatPNG, xdpi: xdpi, ydpi: ydpi}, 0, PaperOptions{Preset: PaperKeep}, tileDPI); aErr != nil {
					return aErr
				}
			}
			n, wErr := ed.WriteToWithOptions(ctx, w, WriteOptions{Format: outFmt, Compression: options.Compression, OutputPassword: options.OutputPassword, AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0})
			written = n
			return wErr
		})
		if err != nil {
			return err
		}
		partInfo.Bytes = written
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += written
		return emitProgress("pages", len(tiles), len(tiles))
	}
	if isToolImageFormat(outFmt) {
		srcPages := info.Pages
		totalTiles := 0
		pageGrids := make([][2]int, srcPages)
		allPages := make([]int, srcPages)
		for p := range srcPages {
			cols, rows := resolveSplitTileGridForPage(info, p, options)
			pageGrids[p] = [2]int{cols, rows}
			allPages[p] = p
			totalTiles += cols * rows
		}
		renderDPI := max(96, options.DPI)
		encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", options.DPI)
		tileIdx := 0
		err := renderToolDocumentPagesContext(ctx, input, info.Format, allPages, renderDPI, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.Backends, options.ReaderOptions, options.RendererOptions, options.OOXImport, func(_, p int, pageImg image.Image) error {
			cols, rows := pageGrids[p][0], pageGrids[p][1]
			b := pageImg.Bounds()
			w, h := b.Dx(), b.Dy()
			for r := range rows {
				y0 := b.Min.Y + r*h/rows
				y1 := b.Min.Y + (r+1)*h/rows
				for c := range cols {
					if err := emitProgress("pages", tileIdx, totalTiles); err != nil {
						return err
					}
					x0 := b.Min.X + c*w/cols
					x1 := b.Min.X + (c+1)*w/cols
					sub := subImageZeroOrigin(pageImg, image.Rect(x0, y0, x1, y1))
					partName := formatSplitPartName(pattern, stem, tileIdx+1, strconv.Itoa(tileIdx+1), fmt.Sprintf("切块%02d", tileIdx+1))
					partTitle := fmt.Sprintf("切块%02d", tileIdx+1)
					rangeText := strconv.Itoa(tileIdx + 1)
					if tileIdx < len(plans) {
						partName = plans[tileIdx].Name
						partTitle = plans[tileIdx].Title
						rangeText = plans[tileIdx].RangeText
					}
					partInfo := SplitPartInfo{Index: tileIdx, Name: dedupToolFileName(usedNames, partName), Title: partTitle, Extension: ext, MIME: mime, Pages: []int{p}, RangeText: rangeText}
					var written int64
					if err := emitPart(partInfo, func(w io.Writer) error {
						var count int64
						cw := &convertWriter{ctx: ctx, writer: w, count: &count}
						if eErr := encodeToolImageContext(ctx, cw, sub, encOpts); eErr != nil {
							return eErr
						}
						written = count
						return nil
					}); err != nil {
						return err
					}
					partInfo.Bytes = written
					report.Parts = append(report.Parts, partInfo)
					report.TotalBytes += written
					tileIdx++
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return emitProgress("pages", totalTiles, totalTiles)
	}
	baseRd, _, cleanup, err := openToolOFDReader(ctx, input, info.Format, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.ReaderOptions, options.OOXImport, options.Backends, options.RendererOptions, nil, false, false, true)
	if err != nil {
		return err
	}
	defer cleanup()
	doc, err := baseRd.docStructureContext(ctx)
	if err != nil {
		return err
	}
	srcPages := len(doc.Pages.Page)
	pageBoxes := make([]Box, srcPages)
	areas, areaErr := baseRd.PageAreasContext(ctx, doc.Pages.Page)
	for p := range srcPages {
		boxStr := doc.CommonData.PageArea.PhysicalBox
		if areaErr == nil && p < len(areas) && areas[p].PhysicalBox != "" {
			boxStr = areas[p].PhysicalBox
		}
		if parsed, pErr := ParseBox(boxStr); pErr == nil && parsed.W > 0 && parsed.H > 0 {
			pageBoxes[p] = parsed
		} else {
			pageBoxes[p] = Box{W: 210, H: 297}
		}
	}
	outEd := NewEditor()
	defer outEd.Close()
	if options.Runtime != nil {
		outEd.SetRuntime(options.Runtime)
	}
	if options.Compatibility != (CompatibilityOptions{}) {
		outEd.SetCompatibility(options.Compatibility)
	}
	if options.Backends != nil {
		outEd.SetRenderBackends(*options.Backends)
	}
	applyToolEditorRendererOptions(outEd, options.Runtime, options.RendererOptions)
	if docInfo, infoErr := baseRd.DocInfoContext(ctx); infoErr == nil && docInfo != nil {
		outEd.SetInfo(*docInfo)
	}
	totalTiles := 0
	pageGrids := make([][2]int, srcPages)
	for p := range srcPages {
		cols, rows := resolveSplitTileGridForPage(info, p, options)
		pageGrids[p] = [2]int{cols, rows}
		totalTiles += cols * rows
	}
	done := 0
	for p := range srcPages {
		pBox := pageBoxes[p]
		cols, rows := pageGrids[p][0], pageGrids[p][1]
		cw, ch := pBox.W/float64(cols), pBox.H/float64(rows)
		for r := range rows {
			for c := range cols {
				if err := emitProgress("pages", done, totalTiles); err != nil {
					return err
				}
				newIdx := outEd.PageCount()
				if _, iErr := outEd.ImportPagesContext(ctx, baseRd, []int{p}, newIdx, PageImportOptions{AllowDecrypted: true}); iErr != nil {
					return iErr
				}
				cropBox := Box{X: pBox.X + float64(c)*cw, Y: pBox.Y + float64(r)*ch, W: cw, H: ch}
				if cErr := outEd.CropPagesContext(ctx, []int{newIdx}, cropBox); cErr != nil {
					return cErr
				}
				done++
			}
		}
	}
	rangeText := "1"
	if outEd.PageCount() > 1 {
		rangeText = fmt.Sprintf("1-%d", outEd.PageCount())
	}
	partName := formatSplitPartName(pattern, stem, 1, rangeText, "切页")
	partPages := make([]int, srcPages)
	for p := range srcPages {
		partPages[p] = p
	}
	if len(plans) == 1 {
		partName = plans[0].Name
		partPages = slices.Clone(plans[0].Pages)
		rangeText = plans[0].RangeText
	}
	partInfo := SplitPartInfo{Index: 0, Name: dedupToolFileName(usedNames, partName), Title: "切页", Extension: ext, MIME: mime, Pages: partPages, RangeText: rangeText}
	var written int64
	err = emitPart(partInfo, func(w io.Writer) error {
		n, wErr := outEd.WriteToWithOptions(ctx, w, WriteOptions{Format: outFmt, Compression: options.Compression, OutputPassword: options.OutputPassword, AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0})
		written = n
		return wErr
	})
	if err != nil {
		return err
	}
	partInfo.Bytes = written
	report.Parts = append(report.Parts, partInfo)
	report.TotalBytes += written
	return emitProgress("pages", totalTiles, totalTiles)
}

// executeSplitByMaxBytes 按单份体积上限采用倍增探测上界与限流早停二分切分文档或多页图像，单页自身超标时不阻塞并写入诊断提示
// 入参: ctx 取消上下文, input 源输入, info 元信息, outFmt 目标格式, options 配置, password 汇总解密口令, emitPart 写出回调, emitProgress 进度回调, report 报告指针
// 返回: error 执行错误
func executeSplitByMaxBytes(ctx context.Context, input *Input, info SourceInfo, outFmt string, options SplitOptions, password []byte, emitPart func(SplitPartInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error, report *SplitReport) error {
	limit := options.MaxBytes
	if limit <= 0 {
		limit = 10 << 20
	}
	stem := sanitizeToolFileStem(options.Name, "document")
	pattern := strings.TrimSpace(options.NamingPattern)
	if pattern == "" {
		pattern = "{名称}_{序号}"
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	singleFrameOut := isToolImageFormat(outFmt) && !isMultiPageToolImageFormat(outFmt)
	encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", options.DPI)
	var imageFrames []decodedToolImage
	var baseRd *Reader
	var pdfRd *pdfgo.Reader
	usePDFDirect := !info.IsImage && info.Format == FormatPDF && outFmt == FormatPDF && isToolCompressionUnchanged(options.Compression)
	if info.IsImage {
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return err
		}
		frames, err := decodeToolImagePagesContext(ctx, data, info.Format, options.DPI, options.Runtime)
		if err != nil {
			return err
		}
		imageFrames = frames
	} else if usePDFDirect {
		pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: options.Runtime.pdfMaxStreamBytes()}
		if len(password) > 0 {
			pdfOpts.Password = slices.Clone(password)
			defer clear(pdfOpts.Password)
			pdfOpts.PasswordUTF8 = options.PasswordUTF8
		}
		rd, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfOpts)
		if err != nil {
			return wrapPDFOpenError(err, len(password) > 0)
		}
		defer rd.Close()
		pdfRd = rd
	} else {
		rd, _, cleanup, err := openToolOFDReader(ctx, input, info.Format, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.ReaderOptions, options.OOXImport, options.Backends, options.RendererOptions, nil, false, false, true)
		if err != nil {
			return err
		}
		defer cleanup()
		baseRd = rd
	}
	renderSlice := func(pages []int, maxBytes int64) ([]byte, bool, error) {
		lw := &splitLimitWriter{limit: maxBytes}
		var err error
		if info.IsImage {
			if isToolImageFormat(outFmt) {
				if isMultiPageToolImageFormat(outFmt) && len(pages) > 1 {
					imgs := make([]image.Image, len(pages))
					for i, pi := range pages {
						imgs[i] = imageFrames[pi].image
					}
					err = encodeToolMultiPageImageContext(ctx, lw, imgs, encOpts)
				} else {
					frame := imageFrames[pages[0]]
					handled := false
					if frame.singlePage {
						_, handled, err = tryToolLosslessTranscode(ctx, lw, frame.rawData, frame.format, outFmt, encOpts)
					}
					if err == nil && !handled {
						err = encodeToolImageContext(ctx, lw, frame.image, encOpts)
					}
				}
			} else {
				ed := NewEditor()
				defer ed.Close()
				if options.Runtime != nil {
					ed.SetRuntime(options.Runtime)
				}
				if options.Compatibility != (CompatibilityOptions{}) {
					ed.SetCompatibility(options.Compatibility)
				}
				if options.Backends != nil {
					ed.SetRenderBackends(*options.Backends)
				}
				applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
				for _, pi := range pages {
					if _, _, err = appendMergeImagePage(ctx, ed, imageFrames[pi], 0, PaperOptions{Preset: PaperKeep}, options.DPI); err != nil {
						break
					}
				}
				if err == nil {
					_, err = ed.WriteToWithOptions(ctx, lw, WriteOptions{Format: outFmt, Compression: options.Compression, OutputPassword: options.OutputPassword, AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0})
				}
			}
		} else if usePDFDirect {
			rwOpts := pdfgo.RewriteOptions{Pages: pages}
			if len(options.OutputPassword) > 0 {
				rwOpts.Encryption = &pdfgo.EncryptionOptions{UserPassword: options.OutputPassword, OwnerPassword: options.OutputPassword}
			}
			_, err = pdfRd.RewriteTo(ctx, lw, rwOpts)
		} else {
			_, err = writeOFDSubsetFromReaderToFormat(ctx, baseRd, pages, outFmt, options, lw)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if maxBytes > 0 && (lw.exceeded || errors.Is(err, errSplitLimitExceeded)) {
				return nil, true, nil
			}
			return nil, false, err
		}
		return lw.buf.Bytes(), false, nil
	}
	totalPages := info.Pages
	if info.IsImage {
		totalPages = len(imageFrames)
	}
	avgBytes := max(int64(1), info.Bytes/int64(max(1, totalPages)))
	cursor := 0
	partIndex := 0
	usedNames := make(map[string]bool)
	for cursor < totalPages {
		if err := emitProgress("pages", cursor, totalPages); err != nil {
			return err
		}
		rem := totalPages - cursor
		makePages := func(cnt int) []int {
			arr := make([]int, cnt)
			for i := range cnt {
				arr[i] = cursor + i
			}
			return arr
		}
		var bestCnt int
		var bestData []byte
		if singleFrameOut {
			data, _, sErr := renderSlice(makePages(1), 0)
			if sErr != nil {
				return sErr
			}
			bestCnt, bestData = 1, data
			if int64(len(bestData)) > limit {
				report.Warnings = append(report.Warnings, Diagnostic{Page: cursor + 1, Message: fmt.Sprintf("第%d页单独体积超出设定上限，已独立成卷输出", cursor+1)})
			}
		} else {
			guess := min(rem, max(1, int(limit/avgBytes)))
			bestCnt = 1
			cand, over, err := renderSlice(makePages(guess), limit)
			if err != nil {
				return err
			}
			if !over {
				bestCnt, bestData = guess, cand
				low := guess
				high := rem
				step := max(1, guess)
				for low < rem {
					probe := min(rem, low+step)
					cData, cOver, cErr := renderSlice(makePages(probe), limit)
					if cErr != nil {
						return cErr
					}
					if !cOver {
						bestCnt, bestData = probe, cData
						low = probe
						step *= 2
						continue
					}
					high = probe - 1
					break
				}
				for low < high {
					mid := (low + high + 1) / 2
					cData, cOver, cErr := renderSlice(makePages(mid), limit)
					if cErr != nil {
						return cErr
					}
					if !cOver {
						bestCnt, bestData = mid, cData
						low = mid
					} else {
						high = mid - 1
					}
				}
			} else if guess > 1 {
				low, high := 1, guess-1
				found := false
				for low <= high {
					mid := (low + high) / 2
					cData, cOver, cErr := renderSlice(makePages(mid), limit)
					if cErr != nil {
						return cErr
					}
					if !cOver {
						bestCnt, bestData, found = mid, cData, true
						low = mid + 1
					} else {
						high = mid - 1
					}
				}
				if !found {
					single, _, sErr := renderSlice(makePages(1), 0)
					if sErr != nil {
						return sErr
					}
					bestCnt, bestData = 1, single
					report.Warnings = append(report.Warnings, Diagnostic{Page: cursor + 1, Message: fmt.Sprintf("第%d页单独体积超出设定上限，已独立成卷输出", cursor+1)})
				}
			} else {
				single, _, sErr := renderSlice(makePages(1), 0)
				if sErr != nil {
					return sErr
				}
				bestCnt, bestData = 1, single
				report.Warnings = append(report.Warnings, Diagnostic{Page: cursor + 1, Message: fmt.Sprintf("第%d页单独体积超出设定上限，已独立成卷输出", cursor+1)})
			}
		}
		pages := makePages(bestCnt)
		rangeText := formatZeroBasedPagesCompact(pages)
		partInfo := SplitPartInfo{
			Index:     partIndex,
			Name:      dedupToolFileName(usedNames, formatSplitPartName(pattern, stem, partIndex+1, rangeText, "")),
			Extension: ext,
			MIME:      mime,
			Pages:     pages,
			RangeText: rangeText,
			Bytes:     int64(len(bestData)),
		}
		if err := emitPart(partInfo, func(w io.Writer) error {
			_, wErr := w.Write(bestData)
			return wErr
		}); err != nil {
			return err
		}
		report.Parts = append(report.Parts, partInfo)
		report.TotalBytes += partInfo.Bytes
		avgBytes = max(int64(1), partInfo.Bytes/int64(bestCnt))
		cursor += bestCnt
		partIndex++
	}
	return emitProgress("pages", totalPages, totalPages)
}

// resolveToolExecutionOptions 统一汇总并校验工具入口的运行时、兼容项与凭据配置
// 入参: runtime 运行时, compat 兼容项, cred 显式凭据, readerOpts 阅读器选项切片
// 返回: *Runtime 有效运行时, CompatibilityOptions 有效兼容项, []byte 口令, crypto.Decrypter 解密器, func() 清理函数, error 校验错误
func resolveToolExecutionOptions(runtime *Runtime, compat CompatibilityOptions, cred *Credentials, readerOpts []ReaderOption) (*Runtime, CompatibilityOptions, []byte, crypto.Decrypter, func(), error) {
	if err := compat.Validate(); err != nil {
		return nil, CompatibilityOptions{}, nil, nil, func() {}, err
	}
	var parsed readerOptions
	for _, opt := range readerOpts {
		if opt != nil {
			opt(&parsed)
		}
	}
	cleanup := func() {
		for i := range parsed.credentials {
			clear(parsed.credentials[i].Password)
		}
	}
	if err := parsed.compatibility.Validate(); err != nil {
		cleanup()
		return nil, CompatibilityOptions{}, nil, nil, func() {}, err
	}
	effRuntime := runtime
	if effRuntime == nil {
		effRuntime = parsed.runtime
	}
	effCompat := parsed.compatibility
	if compat != (CompatibilityOptions{}) {
		effCompat = compat
	}
	var password []byte
	var decrypter crypto.Decrypter
	if cred != nil {
		if cred.Password != nil {
			password = cred.Password
		}
		if cred.Decrypter != nil {
			decrypter = cred.Decrypter
		}
	}
	if len(password) == 0 || decrypter == nil {
		for _, c := range parsed.credentials {
			if len(password) == 0 && len(c.Password) > 0 {
				password = c.Password
			} else if password == nil && c.Password != nil {
				password = c.Password
			}
			if decrypter == nil && c.Decrypter != nil {
				decrypter = c.Decrypter
			}
		}
	}
	return effRuntime, effCompat, password, decrypter, cleanup, nil
}

// resolveSplitEncryptionPolicy 检查加密源文档拆分的安全策略并返回需沿用的输出口令副本
// 入参: ctx 取消上下文, input 源输入, info 源元信息, outFmt 目标格式, options 拆分选项, effRuntime 运行时, effCompat 兼容项, password 解密口令, decrypter 解密器
// 返回: []byte 需沿用的输出口令副本, error 加密策略或读取错误
func resolveSplitEncryptionPolicy(ctx context.Context, input *Input, info SourceInfo, outFmt string, options SplitOptions, effRuntime *Runtime, effCompat CompatibilityOptions, password []byte, decrypter crypto.Decrypter) ([]byte, error) {
	if info.IsImage || len(options.OutputPassword) > 0 || options.AllowDecrypted {
		return nil, nil
	}
	switch info.Format {
	case FormatOFD:
		detectOpts := buildToolReaderOptions(effCompat, effRuntime, options.Credentials, options.ReaderOptions)
		if options.DocumentIndex > 0 {
			detectOpts = append(detectOpts, WithDocumentIndex(options.DocumentIndex))
		}
		rd, err := NewReaderContext(ctx, input, detectOpts...)
		if err != nil {
			return nil, err
		}
		defer rd.Close()
		if rd.encryption == nil {
			return nil, nil
		}
		if !formatSupportsPasswordEncryption(outFmt) {
			return nil, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		if rd.encryption.options != nil && len(rd.encryption.options.Password) > 0 {
			return slices.Clone(rd.encryption.options.Password), nil
		}
		if !ofdPasswordEncrypted(rd.Encryption()) || len(password) == 0 {
			return nil, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		unlocked, err := ofdPasswordUnlocked(ctx, input, password, effCompat, effRuntime)
		if err != nil {
			return nil, err
		}
		if !unlocked {
			return nil, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		return slices.Clone(password), nil
	case FormatPDF:
		pdfEnc, err := pdfInputEncrypted(input, input.Size(), effRuntime, password, options.PasswordUTF8)
		if err != nil {
			return nil, err
		}
		if !pdfEnc {
			return nil, nil
		}
		if !formatSupportsPasswordEncryption(outFmt) {
			return nil, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		if len(password) == 0 {
			return nil, fmt.Errorf("cannot preserve owner-only PDF encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		return slices.Clone(password), nil
	case FormatDOCX, FormatXLSX, FormatPPTX:
		ooxEncInfo, err := ooxgo.DetectEncryptionContext(ctx, input, input.Size())
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
		}
		if ooxEncInfo == nil {
			return nil, nil
		}
		if !formatSupportsPasswordEncryption(outFmt) {
			return nil, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		if !ooxEncInfo.PasswordProtected || len(password) == 0 {
			return nil, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
		}
		if ooxEncInfo.CertificateProtected {
			unlocked, checkErr := ooxPasswordUnlocked(ctx, input, input.Size(), ooxEncInfo, password, effRuntime)
			if checkErr != nil {
				return nil, checkErr
			}
			if !unlocked {
				return nil, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", outFmt, ErrEncryptionPolicyRequired)
			}
		}
		return slices.Clone(password), nil
	default:
		return nil, nil
	}
}

// convertToolExternalToEditor 将非OFD文档源按需仅转目标选页为内存Editor，并返回源页码到局部页码映射
// 入参: ctx 取消上下文, input 源输入, format 规范化源格式, docIdx 文档索引, cred 凭据, pwdUTF8 UTF-8口令, compat 兼容配置, runtime 运行时, readerOpts 阅读选项, ooxImport Office导入选项, backends 后端, rendererOpts 渲染选项, selectedPages 去重升序目标页码（为空表示全本）, strict 是否严格模式, skipHiddenSlides 是否跳过隐藏幻灯片
// 返回: *Editor 转换后的编辑器, map[int]int 源零基页码到局部零基页码映射（全本转换时为nil）, error 转换错误
func convertToolExternalToEditor(ctx context.Context, input *Input, format string, docIdx int, cred *Credentials, pwdUTF8 bool, compat CompatibilityOptions, runtime *Runtime, readerOpts []ReaderOption, ooxImport OOXImportOptions, backends *RenderBackends, rendererOpts []RendererOption, selectedPages []int, strict, skipHiddenSlides bool) (*Editor, map[int]int, error) {
	effRuntime, effCompat, password, decrypter, cleanupOpts, err := resolveToolExecutionOptions(runtime, compat, cred, readerOpts)
	if err != nil {
		return nil, nil, err
	}
	defer cleanupOpts()
	var mergedCred *Credentials
	if cred != nil || len(password) > 0 || decrypter != nil {
		c := Credentials{}
		if cred != nil {
			c = *cred
		}
		if len(c.Password) == 0 && len(password) > 0 {
			c.Password = slices.Clone(password)
			defer clear(c.Password)
		}
		if c.Decrypter == nil && decrypter != nil {
			c.Decrypter = decrypter
		}
		mergedCred = &c
	}
	renOpts := make([]RendererOption, 0, len(rendererOpts)+2)
	if effCompat != (CompatibilityOptions{}) {
		renOpts = append(renOpts, WithRenderCompatibility(effCompat))
	}
	renOpts = append(renOpts, rendererOpts...)
	if backends != nil {
		renOpts = append(renOpts, WithRenderBackends(*backends))
	}
	importOpts := ImportOptions{
		Runtime:          effRuntime,
		InputFormat:      format,
		DocumentIndex:    docIdx,
		ExtractDocument:  true,
		Password:         password,
		PasswordUTF8:     pwdUTF8,
		Credentials:      mergedCred,
		RendererOptions:  renOpts,
		Strict:           strict,
		SkipHiddenSlides: skipHiddenSlides,
		OOXImport:        cloneOOXImportOptions(ooxImport),
	}
	var ed *Editor
	var pushed bool
	switch format {
	case FormatPDF:
		ed, _, pushed, err = importPDFForConvert(ctx, input, importOpts, selectedPages, "")
	case FormatDOCX, FormatXLSX, FormatPPTX:
		ed, _, pushed, err = importOOXForConvert(ctx, input, importOpts, selectedPages, "")
	case FormatXPS, FormatOXPS:
		ed, _, pushed, err = importXPSForConvert(ctx, input, importOpts, selectedPages, "")
	default:
		return nil, nil, fmt.Errorf("unsupported external document format %q", format)
	}
	if err != nil {
		return nil, nil, err
	}
	if effRuntime != nil {
		ed.SetRuntime(effRuntime)
	}
	if effCompat != (CompatibilityOptions{}) {
		ed.SetCompatibility(effCompat)
	}
	if backends != nil {
		ed.SetRenderBackends(*backends)
	}
	applyToolEditorRendererOptions(ed, effRuntime, rendererOpts)
	var remap map[int]int
	if pushed && len(selectedPages) > 0 && ed.PageCount() == len(selectedPages) {
		remap = make(map[int]int, len(selectedPages))
		for localIdx, origIdx := range selectedPages {
			remap[origIdx] = localIdx
		}
	}
	return ed, remap, nil
}

// openToolOFDReader 打开任意文档源的只读OFD阅读器，OFD源直连原始ZIP消除全包重压，非OFD源按需仅转目标页并以zip.Store中转
// 入参: ctx 取消上下文, input 源输入, format 源格式, docIdx 文档索引, cred 凭据, pwdUTF8 UTF-8口令, compat 兼容项, runtime 运行时, readerOpts 阅读选项, ooxImport Office导入选项, backends 后端, rendererOpts 渲染选项, selectedPages 可选去重升序目标页码, strict 是否严格模式, skipHiddenSlides 是否跳过隐藏幻灯片, allowDecrypted 是否允许明文
// 返回: *Reader 只读OFD阅读器, map[int]int 源页码到局部页码映射（恒等时为nil）, func() 释放回调, error 错误
func openToolOFDReader(ctx context.Context, input *Input, format string, docIdx int, cred *Credentials, pwdUTF8 bool, compat CompatibilityOptions, runtime *Runtime, readerOpts []ReaderOption, ooxImport OOXImportOptions, backends *RenderBackends, rendererOpts []RendererOption, selectedPages []int, strict, skipHiddenSlides, allowDecrypted bool) (*Reader, map[int]int, func(), error) {
	if format == FormatOFD {
		if docIdx < 0 {
			return nil, nil, nil, fmt.Errorf("document index %d out of range", docIdx)
		}
		opts := buildToolReaderOptions(compat, runtime, cred, readerOpts)
		if docIdx > 0 {
			opts = append(opts, WithDocumentIndex(docIdx))
		}
		rd, err := NewReaderContext(ctx, input, opts...)
		if err != nil {
			return nil, nil, nil, err
		}
		return rd, nil, func() { _ = rd.Close() }, nil
	}
	ed, remap, err := convertToolExternalToEditor(ctx, input, format, docIdx, cred, pwdUTF8, compat, runtime, readerOpts, ooxImport, backends, rendererOpts, selectedPages, strict, skipHiddenSlides)
	if err != nil {
		return nil, nil, nil, err
	}
	ofdData, wErr := writeEditorStoreOFD(ctx, ed, allowDecrypted)
	_ = ed.Close()
	if wErr != nil {
		return nil, nil, nil, wErr
	}
	in, inErr := toolBytesInput(ofdData)
	if inErr != nil {
		return nil, nil, nil, inErr
	}
	rd, rErr := NewReaderContext(ctx, in, WithRuntime(runtime), WithCompatibility(compat))
	if rErr != nil {
		_ = in.Close()
		return nil, nil, nil, rErr
	}
	return rd, remap, func() {
		_ = rd.Close()
		_ = in.Close()
	}, nil
}

// writeOFDSubsetFromReaderToFormat 从已打开的OFD阅读器提取指定页码子集并写出为目标文档或图像格式
// 入参: ctx 取消上下文, rd 已打开的源OFD阅读器, pages 零基页码列表, outFmt 目标格式, options 拆分选项, w 输出流
// 返回: int64 写出字节数, error 写出错误
func writeOFDSubsetFromReaderToFormat(ctx context.Context, rd *Reader, pages []int, outFmt string, options SplitOptions, w io.Writer) (int64, error) {
	if len(pages) == 0 {
		return 0, fmt.Errorf("no pages selected for subset")
	}
	if isToolImageFormat(outFmt) {
		if !isMultiPageToolImageFormat(outFmt) && len(pages) > 1 {
			return 0, fmt.Errorf("single-frame image format %q cannot encode %d pages", outFmt, len(pages))
		}
		renOpts := make([]RendererOption, 0, len(options.RendererOptions)+2)
		renOpts = append(renOpts, options.RendererOptions...)
		if options.Backends != nil {
			renOpts = append(renOpts, WithRenderBackends(*options.Backends))
		}
		renOpts = append(renOpts, WithDPI(max(96, options.DPI)))
		ren := NewRenderer(rd, renOpts...)
		defer ren.Close()
		var count int64
		cw := &convertWriter{ctx: ctx, writer: w, count: &count}
		encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", options.DPI)
		if isMultiPageToolImageFormat(outFmt) && len(pages) > 1 {
			imgs := make([]image.Image, 0, len(pages))
			for _, pi := range pages {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				img, rErr := ren.RenderPageToImageContext(ctx, pi)
				if rErr != nil {
					return 0, rErr
				}
				imgs = append(imgs, img)
			}
			if eErr := encodeToolMultiPageImageContext(ctx, cw, imgs, encOpts); eErr != nil {
				return 0, eErr
			}
			return count, nil
		}
		img, rErr := ren.RenderPageToImageContext(ctx, pages[0])
		if rErr != nil {
			return 0, rErr
		}
		if eErr := encodeToolImageContext(ctx, cw, img, encOpts); eErr != nil {
			return 0, eErr
		}
		return count, nil
	}
	ed := NewEditor()
	defer ed.Close()
	if options.Runtime != nil {
		ed.SetRuntime(options.Runtime)
	}
	if options.Compatibility != (CompatibilityOptions{}) {
		ed.SetCompatibility(options.Compatibility)
	}
	if options.Backends != nil {
		ed.SetRenderBackends(*options.Backends)
	}
	applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
	if docInfo, infoErr := rd.DocInfoContext(ctx); infoErr == nil && docInfo != nil {
		ed.SetInfo(*docInfo)
	}
	if _, err := ed.ImportPagesContext(ctx, rd, pages, 0, PageImportOptions{AllowDecrypted: true}); err != nil {
		return 0, err
	}
	if srcOutlines, oErr := rd.OutlinesContext(ctx); oErr != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	} else if len(srcOutlines) > 0 {
		if doc, dErr := rd.docStructureContext(ctx); dErr == nil && doc != nil {
			dstPageByID := make(map[string]int, len(pages))
			for dstIdx, srcIdx := range pages {
				if srcIdx >= 0 && srcIdx < len(doc.Pages.Page) {
					if key := editorResourceID(doc.Pages.Page[srcIdx].ID); key != "" {
						if _, exists := dstPageByID[key]; !exists {
							dstPageByID[key] = dstIdx + 1
						}
					}
				}
			}
			if mapped := remapOFDOutlinesByPageID(srcOutlines, dstPageByID); len(mapped) > 0 {
				if err := ed.SetOutlines(mapped); err != nil {
					return 0, err
				}
			}
		}
	}
	return ed.WriteToWithOptions(ctx, w, WriteOptions{
		Format:         outFmt,
		Compression:    options.Compression,
		OutputPassword: options.OutputPassword,
		AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0,
	})
}

// Stitch 将多张全格式图像与文档页面拼合为长图、宫格图或标准打印文档（OFD/PDF）
// 输出多段长图且未指定PartOutput时自动打包ZIP，单张或文档输出在output为空时通过PartOutput交付
// 入参: ctx 取消上下文, items 输入素材列表, output 输出流, options 拼图与拼版选项
// 返回: StitchReport 输出报告, error 拼接、写出或取消错误
func Stitch(ctx context.Context, items []StitchItem, output io.Writer, options StitchOptions) (StitchReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return StitchReport{}, err
	}
	if len(items) == 0 {
		return StitchReport{}, fmt.Errorf("at least one stitch item is required")
	}
	if output != nil && options.PartOutput != nil {
		return StitchReport{}, fmt.Errorf("conflicting stitch output writer and part output callback")
	}
	if output == nil && options.PartOutput == nil {
		return StitchReport{}, fmt.Errorf("missing output target")
	}
	if !finite(options.DPI) {
		return StitchReport{}, fmt.Errorf("DPI must be finite")
	}
	if err := validateToolPaperOptions(options.Paper); err != nil {
		return StitchReport{}, err
	}
	if err := options.Compression.Validate(); err != nil {
		return StitchReport{}, err
	}
	layout := StitchLayout(strings.ToLower(strings.TrimSpace(string(options.Layout))))
	if layout == "" {
		layout = StitchLayoutVertical
	}
	if layout != StitchLayoutVertical && layout != StitchLayoutHorizontal && layout != StitchLayoutGrid {
		return StitchReport{}, fmt.Errorf("unsupported stitch layout %q", options.Layout)
	}
	switch StitchLongSizeMode(strings.ToLower(strings.TrimSpace(string(options.LongSizeMode)))) {
	case "", StitchSizeFirst, StitchSizeMax, StitchSizeMin, StitchSizeCustom:
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch long size mode %q", options.LongSizeMode)
	}
	switch StitchAlign(strings.ToLower(strings.TrimSpace(string(options.Align)))) {
	case "", StitchAlignCenter, StitchAlignStart, StitchAlignEnd:
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch align %q", options.Align)
	}
	switch StitchScaleMode(strings.ToLower(strings.TrimSpace(string(options.ScaleMode)))) {
	case "", StitchScaleContain, StitchScaleCover:
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch scale mode %q", options.ScaleMode)
	}
	switch StitchCutLine(strings.ToLower(strings.TrimSpace(string(options.CutLine)))) {
	case "", StitchCutNone, StitchCutDashed, StitchCutBorder:
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch cut line %q", options.CutLine)
	}
	switch StitchPaging(strings.ToLower(strings.TrimSpace(string(options.Paging)))) {
	case "", StitchPagingAuto, StitchPagingSingle:
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch paging %q", options.Paging)
	}
	effRuntime, effCompat, _, _, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, nil, options.ReaderOptions)
	if err != nil {
		return StitchReport{}, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	dpi := options.Paper.DPI
	if dpi <= 0 {
		dpi = options.DPI
	}
	if dpi <= 0 {
		dpi = 300
	}
	outFmt := NormalizeFormat(options.OutputFormat)
	if outFmt == "" {
		outFmt = FormatPNG
	}
	if outFmt != FormatOFD && outFmt != FormatPDF && (!isToolImageFormat(outFmt) || outFmt == FormatGIF || outFmt == FormatWebP || outFmt == FormatSVG) {
		return StitchReport{}, fmt.Errorf("unsupported stitch output format %q", options.OutputFormat)
	}
	if len(options.OutputPassword) > 0 && !formatSupportsPasswordEncryption(outFmt) {
		return StitchReport{}, fmt.Errorf("output format %s does not support encryption: %w", outFmt, ErrEncryptionPolicyRequired)
	}
	for idx, item := range items {
		if item.Input == nil {
			return StitchReport{}, fmt.Errorf("stitch item %d has nil input", idx)
		}
		if output != nil {
			if err := sameOutputFile(item.Input.info, output); err != nil {
				return StitchReport{}, err
			}
		}
	}
	checkOutputWriter := func(w io.Writer) error {
		for _, item := range items {
			if err := sameOutputFile(item.Input.info, w); err != nil {
				return err
			}
		}
		return nil
	}
	if options.PartOutput != nil {
		rawPartOut := options.PartOutput
		options.PartOutput = func(part StitchPartInfo, export func(io.Writer) error) error {
			return rawPartOut(part, func(w io.Writer) error {
				if w == nil {
					return fmt.Errorf("missing output writer")
				}
				if err := checkOutputWriter(w); err != nil {
					return err
				}
				return export(w)
			})
		}
	}
	emitProgress := func(stage string, done, total int) error {
		if options.OnProgress == nil {
			return ctx.Err()
		}
		if err := options.OnProgress(ConvertProgress{Stage: stage, Completed: done, Total: total}); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := emitProgress("open", 0, len(items)); err != nil {
		return StitchReport{}, err
	}
	sources := make([]stitchSourceMeta, len(items))
	var frames []stitchFrameRef
	for idx, item := range items {
		if err := ctx.Err(); err != nil {
			return StitchReport{}, err
		}
		meta, itemFrames, pErr := probeStitchItemMeta(ctx, idx, item, dpi, options)
		if pErr != nil {
			return StitchReport{}, fmt.Errorf("stitch item %d: %w", idx+1, pErr)
		}
		sources[idx] = meta
		frames = append(frames, itemFrames...)
		if err := emitProgress("open", idx+1, len(items)); err != nil {
			return StitchReport{}, err
		}
	}
	if len(frames) == 0 {
		return StitchReport{}, fmt.Errorf("no images resolved for stitch")
	}
	bgColor, transparentBg := parseToolBackground(options.Background)
	if outFmt == FormatJPG || outFmt == FormatBMP || outFmt == FormatJB2 {
		transparentBg = false
	}
	loader := newStitchFrameLoader(sources, frames, dpi, options)
	defer loader.close()
	if outFmt == FormatOFD || outFmt == FormatPDF {
		return stitchToDocument(ctx, loader, frames, layout, outFmt, dpi, bgColor, transparentBg, output, options, emitProgress)
	}
	if !isToolImageFormat(outFmt) || outFmt == FormatGIF || outFmt == FormatWebP || outFmt == FormatSVG {
		return StitchReport{}, fmt.Errorf("unsupported stitch output format %q", options.OutputFormat)
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	stem := sanitizeToolFileStem(options.Name, "stitch")
	encOpts := resolveToolImageEncodeOptions(outFmt, options.Compression, options.Quality, "", dpi)
	multiPageDirect := isMultiPageToolImageFormat(outFmt) && options.PartOutput == nil
	var multiCanvases []image.Image
	var zw *zip.Writer
	var zipCount int64
	var emitPart func(StitchPartInfo, func(io.Writer) error) error
	report := StitchReport{OutputFormat: outFmt}
	writeStarted := false
	onCanvas := func(canvasIdx, totalCanvases int, canvas *image.NRGBA) error {
		sz := canvas.Bounds().Size()
		if canvasIdx == 0 {
			report.Pages = totalCanvases
			report.Width, report.Height = sz.X, sz.Y
		}
		if multiPageDirect {
			if totalCanvases == 1 {
				if err := emitProgress("write", 0, 1); err != nil {
					return err
				}
				var count int64
				cw := &convertWriter{ctx: ctx, writer: output, count: &count}
				if err := encodeToolImageContext(ctx, cw, canvas, encOpts); err != nil {
					return err
				}
				report.Bytes = count
				return emitProgress("write", 1, 1)
			}
			multiCanvases = append(multiCanvases, canvas)
			return nil
		}
		if totalCanvases == 1 && options.PartOutput == nil {
			if err := emitProgress("write", 0, 1); err != nil {
				return err
			}
			var count int64
			cw := &convertWriter{ctx: ctx, writer: output, count: &count}
			if err := encodeToolImageContext(ctx, cw, canvas, encOpts); err != nil {
				return err
			}
			report.Bytes = count
			return emitProgress("write", 1, 1)
		}
		if !writeStarted {
			writeStarted = true
			if err := emitProgress("write", 0, totalCanvases); err != nil {
				return err
			}
			emitPart = options.PartOutput
			if emitPart == nil {
				cw := &convertWriter{ctx: ctx, writer: output, count: &zipCount}
				zw = zip.NewWriter(cw)
				emitPart = func(part StitchPartInfo, export func(io.Writer) error) error {
					entry, zErr := createToolZipEntry(zw, part.Name+"."+part.Extension)
					if zErr != nil {
						return zErr
					}
					return export(entry)
				}
			}
		}
		part := StitchPartInfo{
			Index:     canvasIdx,
			Name:      fmt.Sprintf("%s_%02d", stem, canvasIdx+1),
			Extension: ext,
			MIME:      mime,
			Width:     sz.X,
			Height:    sz.Y,
		}
		var written int64
		if err := emitPart(part, func(w io.Writer) error {
			var c int64
			cw := &convertWriter{ctx: ctx, writer: w, count: &c}
			if eErr := encodeToolImageContext(ctx, cw, canvas, encOpts); eErr != nil {
				return eErr
			}
			written = c
			return nil
		}); err != nil {
			return err
		}
		part.Bytes = written
		report.Parts = append(report.Parts, part)
		report.Bytes += written
		return emitProgress("write", canvasIdx+1, totalCanvases)
	}
	switch layout {
	case StitchLayoutVertical:
		err = renderLinearStitchCanvases(ctx, loader, frames, true, bgColor, transparentBg, options, emitProgress, onCanvas)
	case StitchLayoutHorizontal:
		err = renderLinearStitchCanvases(ctx, loader, frames, false, bgColor, transparentBg, options, emitProgress, onCanvas)
	case StitchLayoutGrid:
		err = renderGridStitchCanvases(ctx, loader, frames, dpi, bgColor, transparentBg, options, emitProgress, onCanvas)
	default:
		return StitchReport{}, fmt.Errorf("unsupported stitch layout %q", options.Layout)
	}
	if err != nil {
		if zw != nil {
			_ = zw.Close()
		}
		return StitchReport{}, err
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return StitchReport{}, err
		}
		report.Bytes = zipCount
	}
	if multiPageDirect && len(multiCanvases) > 1 {
		if err := emitProgress("write", 0, len(multiCanvases)); err != nil {
			return StitchReport{}, err
		}
		var count int64
		cw := &convertWriter{ctx: ctx, writer: output, count: &count}
		if err := encodeToolMultiPageImageContext(ctx, cw, multiCanvases, encOpts); err != nil {
			return StitchReport{}, err
		}
		if err := emitProgress("write", len(multiCanvases), len(multiCanvases)); err != nil {
			return StitchReport{}, err
		}
		report.Bytes = count
	}
	if report.Pages == 0 {
		return StitchReport{}, fmt.Errorf("empty stitch result")
	}
	return report, nil
}

// newStitchFrameLoader 创建按单活跃源滑窗管理的拼图帧加载器
// 入参: sources 探测源元数据列表, frames 帧引用列表, dpi 目标DPI, options 拼图全局选项
// 返回: *stitchFrameLoader 帧加载器
func newStitchFrameLoader(sources []stitchSourceMeta, frames []stitchFrameRef, dpi float64, options StitchOptions) *stitchFrameLoader {
	neededSets := make([]map[int]struct{}, len(sources))
	for _, f := range frames {
		if f.itemIdx < 0 || f.itemIdx >= len(sources) {
			continue
		}
		if neededSets[f.itemIdx] == nil {
			neededSets[f.itemIdx] = make(map[int]struct{})
		}
		neededSets[f.itemIdx][f.pageIdx] = struct{}{}
	}
	needed := make([][]int, len(sources))
	for i, s := range neededSets {
		if len(s) == 0 {
			continue
		}
		arr := make([]int, 0, len(s))
		for p := range s {
			arr = append(arr, p)
		}
		slices.Sort(arr)
		needed[i] = arr
	}
	return &stitchFrameLoader{
		sources:     sources,
		neededPages: needed,
		dpi:         dpi,
		options:     options,
		activeIdx:   -1,
	}
}

// probeStitchItemMeta 轻量探测拼图单项格式、页数与各入选页像素尺寸而不预解码像素
// 入参: ctx 取消上下文, itemIdx 源项下标, item 拼图输入项, dpi 渲染DPI, options 拼图全局选项
// 返回: stitchSourceMeta 源元数据, []stitchFrameRef 入选帧引用切片, error 探测、加密策略或选页错误
func probeStitchItemMeta(ctx context.Context, itemIdx int, item StitchItem, dpi float64, options StitchOptions) (stitchSourceMeta, []stitchFrameRef, error) {
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, item.Credentials, options.ReaderOptions)
	format, err := detectToolFormatContext(ctx, item.Input, item.InputFormat, readerOpts...)
	if err != nil {
		return stitchSourceMeta{}, nil, err
	}
	info, err := ProbeSource(ctx, item.Input, ProbeOptions{
		InputFormat:   format,
		Credentials:   item.Credentials,
		PasswordUTF8:  item.PasswordUTF8,
		DocumentIndex: item.DocumentIndex,
		Compatibility: options.Compatibility,
		Runtime:       options.Runtime,
		ReaderOptions: options.ReaderOptions,
		OOXImport:     options.OOXImport,
	})
	if err != nil {
		return stitchSourceMeta{}, nil, err
	}
	if !info.IsImage && info.Encrypted && !options.AllowDecrypted && len(options.OutputPassword) == 0 {
		return stitchSourceMeta{}, nil, ErrEncryptionPolicyRequired
	}
	indices, err := resolveItemPageIndices(item.Pages, item.PageRange, info.Pages)
	if err != nil {
		return stitchSourceMeta{}, nil, err
	}
	rot := normalizeRotationDegrees(item.Rotate)
	frames := make([]stitchFrameRef, 0, len(indices))
	svgDPI := max(dpi, 150)
	for _, pi := range indices {
		wPx, hPx := 0, 0
		if pi >= 0 && pi < len(info.PageSizes) {
			ps := info.PageSizes[pi]
			if info.IsImage && ps.PixelWidth > 0 && ps.PixelHeight > 0 {
				wPx, hPx = ps.PixelWidth, ps.PixelHeight
			} else {
				useDPI := dpi
				if format == FormatSVG {
					useDPI = svgDPI
				}
				wPx = max(1, int(math.Round(ps.WidthMM*useDPI/25.4)))
				hPx = max(1, int(math.Round(ps.HeightMM*useDPI/25.4)))
			}
		}
		if wPx <= 0 || hPx <= 0 {
			wPx, hPx = max(1, int(math.Round(210*dpi/25.4))), max(1, int(math.Round(297*dpi/25.4)))
		}
		if rot == 90 || rot == 270 {
			wPx, hPx = hPx, wPx
		}
		frames = append(frames, stitchFrameRef{
			itemIdx: itemIdx,
			pageIdx: pi,
			rotate:  rot,
			width:   wPx,
			height:  hPx,
		})
	}
	return stitchSourceMeta{item: item, format: format, isImage: info.IsImage, pages: info.Pages}, frames, nil
}

// resolveItemPageIndices 解析显式页码数组或一基范围字符串为有效的零基页码列表，冲突报错且显式非nil空切片返回空
// 入参: explicit 零基页码切片, rangeExpr 一基范围表达式, total 总页数
// 返回: []int 零基页码列表, error 校验错误
func resolveItemPageIndices(explicit []int, rangeExpr string, total int) ([]int, error) {
	trimmed := strings.TrimSpace(rangeExpr)
	hasRange := trimmed != "" && trimmed != "全部"
	if explicit != nil && hasRange {
		return nil, fmt.Errorf("conflicting page selections")
	}
	if total <= 0 {
		return nil, nil
	}
	if explicit != nil {
		if len(explicit) == 0 {
			return []int{}, nil
		}
		for _, p := range explicit {
			if p < 0 || p >= total {
				return nil, fmt.Errorf("page %d out of range (%d)", p+1, total)
			}
		}
		return explicit, nil
	}
	if hasRange {
		return ParsePageRange(trimmed, total)
	}
	all := make([]int, total)
	for i := range total {
		all[i] = i
	}
	return all, nil
}

// parseToolBackground 解析拼图背景色文本（支持transparent及#RGB/#RRGGBB十六进制色值）
// 入参: raw 原始背景色文本
// 返回: color.RGBA 实体底色, bool 是否透明底
func parseToolBackground(raw string) (color.RGBA, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "transparent" || s == "none" {
		return color.RGBA{}, true
	}
	if s == "" {
		return color.RGBA{R: 255, G: 255, B: 255, A: 255}, false
	}
	hex := strings.TrimPrefix(s, "#")
	if len(hex) == 3 {
		hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
	}
	if len(hex) == 6 {
		if val, err := strconv.ParseUint(hex, 16, 32); err == nil {
			return color.RGBA{R: uint8(val >> 16), G: uint8(val >> 8), B: uint8(val), A: 255}, false
		}
	}
	return color.RGBA{R: 255, G: 255, B: 255, A: 255}, false
}

// renderLinearStitchCanvases 以单输出画布和单源帧滑窗按需加载缩放并按行切片合成长图，消除三份全量像素驻留与draw.Draw慢路径
// 入参: ctx 取消上下文, loader 帧加载器, frames 轻量源帧描述符列表, vertical 是否竖向拼接, bgColor 背景色, transparentBg 是否透明背景, options 拼图选项, emitProgress 进度回调, onCanvas 单画布写出回调
// 返回: error 合成、写出或取消错误
func renderLinearStitchCanvases(ctx context.Context, loader *stitchFrameLoader, frames []stitchFrameRef, vertical bool, bgColor color.RGBA, transparentBg bool, options StitchOptions, emitProgress func(string, int, int) error, onCanvas func(canvasIdx, totalCanvases int, canvas *image.NRGBA) error) error {
	sizeMode := StitchLongSizeMode(strings.ToLower(strings.TrimSpace(string(options.LongSizeMode))))
	align := StitchAlign(strings.ToLower(strings.TrimSpace(string(options.Align))))
	hasExplicitScale := sizeMode != "" || options.LongTargetPx > 0
	targetCross := 0
	if hasExplicitScale {
		if sizeMode == "" && options.LongTargetPx > 0 {
			sizeMode = StitchSizeCustom
		}
		targetCross = resolveLinearCrossSizeRefs(frames, vertical, sizeMode, options.LongTargetPx)
	}
	type linearPlanItem struct {
		frameIdx int
		dw       int
		dh       int
	}
	planned := make([]linearPlanItem, len(frames))
	for i, f := range frames {
		dw, dh := max(1, f.width), max(1, f.height)
		if hasExplicitScale {
			curCross := dw
			if !vertical {
				curCross = dh
			}
			needScale := align == "" || curCross > targetCross
			if needScale {
				if vertical {
					dw = targetCross
					dh = max(1, int(math.Round(float64(f.height)*float64(targetCross)/float64(max(1, f.width)))))
				} else {
					dh = targetCross
					dw = max(1, int(math.Round(float64(f.width)*float64(targetCross)/float64(max(1, f.height)))))
				}
			}
		}
		planned[i] = linearPlanItem{frameIdx: i, dw: dw, dh: dh}
	}
	gap := max(0, options.Gap)
	margin := max(0, options.Margin)
	maxSeg := options.MaxSegmentPx
	if StitchPaging(strings.ToLower(strings.TrimSpace(string(options.Paging)))) == StitchPagingSingle {
		maxSeg = 0
	}
	var groups [][]linearPlanItem
	if maxSeg > 0 {
		var cur []linearPlanItem
		curLen := margin * 2
		for _, item := range planned {
			step := item.dh
			if !vertical {
				step = item.dw
			}
			add := step
			if len(cur) > 0 {
				add += gap
			}
			if len(cur) > 0 && curLen+add > maxSeg {
				groups = append(groups, cur)
				cur = []linearPlanItem{item}
				curLen = margin*2 + step
			} else {
				cur = append(cur, item)
				curLen += add
			}
		}
		if len(cur) > 0 {
			groups = append(groups, cur)
		}
	} else {
		groups = [][]linearPlanItem{planned}
	}
	doneFrames := 0
	for grpIdx, grp := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		totalMain := margin * 2
		maxCross := 0
		for i, item := range grp {
			if i > 0 {
				totalMain += gap
			}
			if vertical {
				totalMain += item.dh
				maxCross = max(maxCross, item.dw)
			} else {
				totalMain += item.dw
				maxCross = max(maxCross, item.dh)
			}
		}
		var cw, ch int
		if vertical {
			cw, ch = maxCross+margin*2, totalMain
		} else {
			cw, ch = totalMain, maxCross+margin*2
		}
		dst := image.NewNRGBA(image.Rect(0, 0, max(1, cw), max(1, ch)))
		if !transparentBg {
			fillNRGBAColor(dst, bgColor)
		}
		cursor := margin
		for _, item := range grp {
			if err := ctx.Err(); err != nil {
				return err
			}
			img, err := loader.loadFrame(ctx, frames[item.frameIdx])
			if err != nil {
				return err
			}
			sz := img.Bounds().Size()
			if sz.X != item.dw || sz.Y != item.dh {
				rs, rErr := gfxgo.ResizeImageContext(ctx, img, item.dw, item.dh, gfxgo.FilterBilinear)
				if rErr != nil {
					return rErr
				}
				img = rs
			}
			var x, y int
			if vertical {
				switch align {
				case StitchAlignStart:
					x = margin
				case StitchAlignEnd:
					x = cw - margin - item.dw
				default:
					x = (cw - item.dw) / 2
				}
				y = cursor
				cursor += item.dh + gap
			} else {
				switch align {
				case StitchAlignStart:
					y = margin
				case StitchAlignEnd:
					y = ch - margin - item.dh
				default:
					y = (ch - item.dh) / 2
				}
				x = cursor
				cursor += item.dw + gap
			}
			blitToNRGBAOver(dst, image.Rect(x, y, x+item.dw, y+item.dh), img, img.Bounds().Min, !transparentBg)
			doneFrames++
			if err := emitProgress("pages", doneFrames, len(frames)); err != nil {
				return err
			}
		}
		if err := onCanvas(grpIdx, len(groups), dst); err != nil {
			return err
		}
	}
	return nil
}

// resolveLinearCrossSizeRefs 根据首图、最大、最小或指定模式计算长图拼接的统一横截面像素
// 入参: frames 帧引用列表, vertical 是否竖向, mode 基准模式, customPx 自定义像素
// 返回: int 目标横截面像素
func resolveLinearCrossSizeRefs(frames []stitchFrameRef, vertical bool, mode StitchLongSizeMode, customPx int) int {
	crossOf := func(f stitchFrameRef) int {
		if vertical {
			return max(1, f.width)
		}
		return max(1, f.height)
	}
	switch StitchLongSizeMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case StitchSizeCustom:
		if customPx > 0 {
			return customPx
		}
		return crossOf(frames[0])
	case StitchSizeMax:
		best := crossOf(frames[0])
		for _, f := range frames[1:] {
			best = max(best, crossOf(f))
		}
		return best
	case StitchSizeMin:
		best := crossOf(frames[0])
		for _, f := range frames[1:] {
			best = min(best, crossOf(f))
		}
		return best
	default:
		return crossOf(frames[0])
	}
}

// renderGridStitchCanvases 以单页单源帧滑窗按M×N宫格合成光栅画布并流式写出，彻底替换draw.Draw慢路径
// 入参: ctx 取消上下文, loader 帧加载器, frames 轻量源帧描述符列表, dpi 输出DPI, bgColor 底色, transparentBg 是否透明, options 拼图选项, emitProgress 进度回调, onCanvas 单画布写出回调
// 返回: error 合成、写出或取消错误
func renderGridStitchCanvases(ctx context.Context, loader *stitchFrameLoader, frames []stitchFrameRef, dpi float64, bgColor color.RGBA, transparentBg bool, options StitchOptions, emitProgress func(string, int, int) error, onCanvas func(canvasIdx, totalCanvases int, canvas *image.NRGBA) error) error {
	cols := max(1, options.Columns)
	rows := max(1, options.Rows)
	gap := max(0, options.Gap)
	margin := max(0, options.Margin)
	perPage := cols * rows
	singlePage := StitchPaging(strings.ToLower(strings.TrimSpace(string(options.Paging)))) == StitchPagingSingle
	if singlePage && len(frames) > perPage {
		rows = (len(frames) + cols - 1) / cols
		perPage = cols * rows
	}
	maxCellW, maxCellH := 0, 0
	for _, f := range frames {
		maxCellW = max(maxCellW, f.width)
		maxCellH = max(maxCellH, f.height)
	}
	gridWMM, gridHMM := 210.0, 297.0
	if maxCellW > 0 && maxCellH > 0 {
		gridWMM = float64(cols*maxCellW+(cols-1)*gap) * 25.4 / dpi
		gridHMM = float64(rows*maxCellH+(rows-1)*gap) * 25.4 / dpi
	}
	var canvasW, canvasH int
	pwMM, phMM, fixedPaper := resolveToolPaperMM(options.Paper, gridWMM, gridHMM)
	if fixedPaper {
		canvasW = max(1, int(math.Round(pwMM*dpi/25.4)))
		canvasH = max(1, int(math.Round(phMM*dpi/25.4)))
		if options.Paper.Margin > 0 {
			margin += int(math.Round(options.Paper.Margin * dpi / 25.4))
		}
	} else {
		canvasW = margin*2 + cols*maxCellW + (cols-1)*gap
		canvasH = margin*2 + rows*maxCellH + (rows-1)*gap
	}
	cellW := max(1, (canvasW-margin*2-(cols-1)*gap)/cols)
	cellH := max(1, (canvasH-margin*2-(rows-1)*gap)/rows)
	pageCount := (len(frames) + perPage - 1) / perPage
	coverMode := StitchScaleMode(strings.ToLower(strings.TrimSpace(string(options.ScaleMode)))) == StitchScaleCover
	cutMode := StitchCutLine(strings.ToLower(strings.TrimSpace(string(options.CutLine))))
	for p := range pageCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		dst := image.NewNRGBA(image.Rect(0, 0, canvasW, canvasH))
		if !transparentBg {
			fillNRGBAColor(dst, bgColor)
		}
		start := p * perPage
		end := min(len(frames), start+perPage)
		for idx := start; idx < end; idx++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			img, err := loader.loadFrame(ctx, frames[idx])
			if err != nil {
				return err
			}
			local := idx - start
			r, c := local/cols, local%cols
			cx := margin + c*(cellW+gap)
			cy := margin + r*(cellH+gap)
			if err := drawImageInCell(ctx, dst, img, image.Rect(cx, cy, cx+cellW, cy+cellH), coverMode, !transparentBg); err != nil {
				return err
			}
			if cutMode == StitchCutBorder {
				drawRectBorderPixels(dst, image.Rect(cx, cy, cx+cellW, cy+cellH), color.NRGBA{R: 150, G: 160, B: 168, A: 255})
			}
		}
		if cutMode == StitchCutDashed {
			lineCol := color.NRGBA{R: 146, G: 156, B: 164, A: 255}
			for c := 1; c < cols; c++ {
				lx := margin + c*cellW + (c-1)*gap + gap/2
				drawDashedLinePixels(dst, lx, margin/2, lx, canvasH-margin/2, lineCol, 10, 6)
			}
			for r := 1; r < rows; r++ {
				ly := margin + r*cellH + (r-1)*gap + gap/2
				drawDashedLinePixels(dst, margin/2, ly, canvasW-margin/2, ly, lineCol, 10, 6)
			}
		}
		if err := emitProgress("pages", p+1, pageCount); err != nil {
			return err
		}
		if err := onCanvas(p, pageCount, dst); err != nil {
			return err
		}
	}
	return nil
}

// drawImageInCell 按适应(contain)或铺满(cover)策略将图像高质量快速绘制到目标像素单元格
// 入参: ctx 取消上下文, dst 目标画布, src 源图像, cell 目标矩形, cover 是否铺满裁边, dstOpaque 目标画布是否全不透明
// 返回: error 缩放或取消错误
func drawImageInCell(ctx context.Context, dst *image.NRGBA, src image.Image, cell image.Rectangle, cover, dstOpaque bool) error {
	sb := src.Bounds().Size()
	cw, ch := cell.Dx(), cell.Dy()
	if sb.X <= 0 || sb.Y <= 0 || cw <= 0 || ch <= 0 {
		return nil
	}
	scaleX := float64(cw) / float64(sb.X)
	scaleY := float64(ch) / float64(sb.Y)
	scale := min(scaleX, scaleY)
	if cover {
		scale = max(scaleX, scaleY)
	}
	rw := max(1, int(math.Round(float64(sb.X)*scale)))
	rh := max(1, int(math.Round(float64(sb.Y)*scale)))
	resized := src
	if rw != sb.X || rh != sb.Y {
		var err error
		resized, err = gfxgo.ResizeImageContext(ctx, src, rw, rh, gfxgo.FilterBilinear)
		if err != nil {
			return err
		}
	}
	if !cover {
		ox := cell.Min.X + (cw-rw)/2
		oy := cell.Min.Y + (ch-rh)/2
		blitToNRGBAOver(dst, image.Rect(ox, oy, ox+rw, oy+rh), resized, resized.Bounds().Min, dstOpaque)
		return nil
	}
	srcX := max(0, (rw-cw)/2)
	srcY := max(0, (rh-ch)/2)
	blitToNRGBAOver(dst, cell, resized, image.Pt(resized.Bounds().Min.X+srcX, resized.Bounds().Min.Y+srcY), dstOpaque)
	return nil
}

// drawDashedLinePixels 在画布上绘制水平或垂直虚线裁切参考线
// 入参: dst 目标画布, x0 起点X, y0 起点Y, x1 终点X, y1 终点Y, c 颜色, dash 实段长, gap 空段长
func drawDashedLinePixels(dst *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA, dash, gap int) {
	period := max(1, dash+gap)
	if x0 == x1 {
		for y := min(y0, y1); y <= max(y0, y1); y++ {
			if (y-min(y0, y1))%period < dash && image.Pt(x0, y).In(dst.Bounds()) {
				dst.SetNRGBA(x0, y, c)
			}
		}
		return
	}
	for x := min(x0, x1); x <= max(x0, x1); x++ {
		if (x-min(x0, x1))%period < dash && image.Pt(x, y0).In(dst.Bounds()) {
			dst.SetNRGBA(x, y0, c)
		}
	}
}

// drawRectBorderPixels 在像素画布上为单个宫格绘制1像素细灰边框
// 入参: dst 目标画布, rect 边框矩形, c 颜色
func drawRectBorderPixels(dst *image.NRGBA, rect image.Rectangle, c color.NRGBA) {
	b := dst.Bounds()
	for x := rect.Min.X; x < rect.Max.X; x++ {
		if image.Pt(x, rect.Min.Y).In(b) {
			dst.SetNRGBA(x, rect.Min.Y, c)
		}
		if image.Pt(x, rect.Max.Y-1).In(b) {
			dst.SetNRGBA(x, rect.Max.Y-1, c)
		}
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if image.Pt(rect.Min.X, y).In(b) {
			dst.SetNRGBA(rect.Min.X, y, c)
		}
		if image.Pt(rect.Max.X-1, y).In(b) {
			dst.SetNRGBA(rect.Max.X-1, y, c)
		}
	}
}

// cropImageCoverContext 按目标单元格宽高比对源图像执行无损居中裁剪以实现铺满(cover)排布
// 入参: ctx 取消上下文, src 源图像, cellW 目标单元格宽, cellH 目标单元格高
// 返回: image.Image 居中裁剪结果, error 取消错误
func cropImageCoverContext(ctx context.Context, src image.Image, cellW, cellH float64) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil || cellW <= 0 || cellH <= 0 {
		return src, nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src, nil
	}
	cellRatio := cellW / cellH
	imgRatio := float64(w) / float64(h)
	cropW, cropH := w, h
	if imgRatio > cellRatio {
		cropW = min(w, max(1, int(math.Round(float64(h)*cellRatio))))
	} else {
		cropH = min(h, max(1, int(math.Round(float64(w)/cellRatio))))
	}
	sx := b.Min.X + (w-cropW)/2
	sy := b.Min.Y + (h-cropH)/2
	return subImageZeroOrigin(src, image.Rect(sx, sy, sx+cropW, sy+cropH)), ctx.Err()
}

// stitchToDocument 将长图拼接或宫格拼版构建为OFD或PDF文档，未裁剪未旋转原图直接复用原编码
// 入参: ctx 取消上下文, loader 帧加载器, frames 轻量源帧列表, layout 布局模式, outFmt 目标文档格式(ofd/pdf), dpi 精度, bgColor 底色, transparentBg 是否透明, output 输出流, options 拼图选项, emitProgress 进度回调
// 返回: StitchReport 输出报告, error 构建或写出错误
func stitchToDocument(ctx context.Context, loader *stitchFrameLoader, frames []stitchFrameRef, layout StitchLayout, outFmt string, dpi float64, bgColor color.RGBA, transparentBg bool, output io.Writer, options StitchOptions, emitProgress func(string, int, int) error) (StitchReport, error) {
	ed := NewEditor()
	defer ed.Close()
	if options.Runtime != nil {
		ed.SetRuntime(options.Runtime)
	}
	if options.Compatibility != (CompatibilityOptions{}) {
		ed.SetCompatibility(options.Compatibility)
	}
	if options.Backends != nil {
		ed.SetRenderBackends(*options.Backends)
	}
	applyToolEditorRendererOptions(ed, options.Runtime, options.RendererOptions)
	deliverDoc := func(widthPx, heightPx int) (StitchReport, error) {
		if err := emitProgress("write", 0, 1); err != nil {
			return StitchReport{}, err
		}
		writeOpts := WriteOptions{
			Format:         outFmt,
			Compression:    options.Compression,
			OutputPassword: options.OutputPassword,
			AllowDecrypted: options.AllowDecrypted || len(options.OutputPassword) > 0,
		}
		if output == nil && options.PartOutput != nil {
			part := StitchPartInfo{
				Index:     0,
				Name:      sanitizeToolFileStem(options.Name, "stitch"),
				Extension: FormatExtension(outFmt),
				MIME:      FormatMIME(outFmt),
				Width:     widthPx,
				Height:    heightPx,
			}
			var written int64
			if err := options.PartOutput(part, func(w io.Writer) error {
				n, wErr := ed.WriteToWithOptions(ctx, w, writeOpts)
				if wErr != nil {
					return wErr
				}
				written = n
				return nil
			}); err != nil {
				return StitchReport{}, err
			}
			part.Bytes = written
			if err := emitProgress("write", 1, 1); err != nil {
				return StitchReport{}, err
			}
			return StitchReport{
				OutputFormat: outFmt,
				Pages:        ed.PageCount(),
				Width:        widthPx,
				Height:       heightPx,
				Bytes:        written,
				Parts:        []StitchPartInfo{part},
			}, nil
		}
		written, err := ed.WriteToWithOptions(ctx, output, writeOpts)
		if err != nil {
			return StitchReport{}, err
		}
		if err := emitProgress("write", 1, 1); err != nil {
			return StitchReport{}, err
		}
		return StitchReport{
			OutputFormat: outFmt,
			Pages:        ed.PageCount(),
			Width:        widthPx,
			Height:       heightPx,
			Bytes:        written,
		}, nil
	}
	if layout != StitchLayoutGrid {
		firstW, firstH := 0, 0
		if err := renderLinearStitchCanvases(ctx, loader, frames, layout == StitchLayoutVertical, bgColor, transparentBg, options, emitProgress, func(canvasIdx, _ int, canvas *image.NRGBA) error {
			if canvasIdx == 0 {
				sz := canvas.Bounds().Size()
				firstW, firstH = sz.X, sz.Y
			}
			_, _, err := appendMergeImagePage(ctx, ed, decodedToolImage{image: canvas, format: FormatPNG, xdpi: dpi, ydpi: dpi}, 0, PaperOptions{Preset: PaperKeep}, dpi)
			return err
		}); err != nil {
			return StitchReport{}, err
		}
		return deliverDoc(firstW, firstH)
	}
	cols := max(1, options.Columns)
	rows := max(1, options.Rows)
	perPage := cols * rows
	if StitchPaging(strings.ToLower(strings.TrimSpace(string(options.Paging)))) == StitchPagingSingle && len(frames) > perPage {
		rows = (len(frames) + cols - 1) / cols
		perPage = cols * rows
	}
	maxCellW, maxCellH := 0, 0
	for _, f := range frames {
		maxCellW = max(maxCellW, f.width)
		maxCellH = max(maxCellH, f.height)
	}
	marginPx := max(0, options.Margin)
	gapPx := max(0, options.Gap)
	marginMM := float64(marginPx)*25.4/dpi + max(0, options.Paper.Margin)
	gapMM := float64(gapPx) * 25.4 / dpi
	gridWMM, gridHMM := 210.0, 297.0
	if maxCellW > 0 && maxCellH > 0 {
		gridWMM = float64(cols*maxCellW+(cols-1)*gapPx) * 25.4 / dpi
		gridHMM = float64(rows*maxCellH+(rows-1)*gapPx) * 25.4 / dpi
	}
	pwMM, phMM, fixedPaper := resolveToolPaperMM(options.Paper, gridWMM, gridHMM)
	if !fixedPaper {
		pwMM = max(1.0, gridWMM+marginMM*2)
		phMM = max(1.0, gridHMM+marginMM*2)
	}
	cellW := max(1.0, (pwMM-marginMM*2-float64(cols-1)*gapMM)/float64(cols))
	cellH := max(1.0, (phMM-marginMM*2-float64(rows-1)*gapMM)/float64(rows))
	pageCount := (len(frames) + perPage - 1) / perPage
	coverMode := StitchScaleMode(strings.ToLower(strings.TrimSpace(string(options.ScaleMode)))) == StitchScaleCover
	cutMode := StitchCutLine(strings.ToLower(strings.TrimSpace(string(options.CutLine))))
	for p := range pageCount {
		if err := ctx.Err(); err != nil {
			return StitchReport{}, err
		}
		pageIdx, err := ed.AddPage(pwMM, phMM)
		if err != nil {
			return StitchReport{}, err
		}
		if !transparentBg && (bgColor.R != 255 || bgColor.G != 255 || bgColor.B != 255) {
			t, f := true, false
			if _, err := ed.AddObject(pageIdx, GraphicObject{
				Type: "PathObject",
				PathObject: &PathObject{
					Boundary:        fmt.Sprintf("0 0 %s %s", ofdNumber(pwMM), ofdNumber(phMM)),
					Fill:            &t,
					Stroke:          &f,
					FillColor:       &FillColor{Value: fmt.Sprintf("%d %d %d", bgColor.R, bgColor.G, bgColor.B)},
					AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(pwMM), ofdNumber(pwMM), ofdNumber(phMM), ofdNumber(phMM)),
				},
			}); err != nil {
				return StitchReport{}, err
			}
		}
		start := p * perPage
		end := min(len(frames), start+perPage)
		for idx := start; idx < end; idx++ {
			if err := ctx.Err(); err != nil {
				return StitchReport{}, err
			}
			local := idx - start
			r, c := local/cols, local%cols
			cx := marginMM + float64(c)*(cellW+gapMM)
			cy := marginMM + float64(r)*(cellH+gapMM)
			ref := frames[idx]
			var ox, oy, dw, dh float64
			var imgBytes []byte
			if !coverMode {
				ratio := float64(max(1, ref.width)) / float64(max(1, ref.height))
				dw, dh = cellW, cellW/ratio
				if dh > cellH {
					dh = cellH
					dw = cellH * ratio
				}
				ox = cx + (cellW-dw)/2
				oy = cy + (cellH-dh)/2
				if rawBytes, reusable, rErr := loader.tryLoadReusableRawBytes(ctx, ref); rErr != nil {
					return StitchReport{}, rErr
				} else if reusable {
					imgBytes = rawBytes
				}
			}
			if len(imgBytes) == 0 {
				cellImg, lErr := loader.loadFrame(ctx, ref)
				if lErr != nil {
					return StitchReport{}, lErr
				}
				if coverMode {
					cropped, cErr := cropImageCoverContext(ctx, cellImg, cellW, cellH)
					if cErr != nil {
						return StitchReport{}, cErr
					}
					cellImg = cropped
					ox, oy, dw, dh = cx, cy, cellW, cellH
				} else {
					sb := cellImg.Bounds().Size()
					ratio := float64(max(1, sb.X)) / float64(max(1, sb.Y))
					dw, dh = cellW, cellW/ratio
					if dh > cellH {
						dh = cellH
						dw = cellH * ratio
					}
					ox = cx + (cellW-dw)/2
					oy = cy + (cellH-dh)/2
				}
				var imgBuf bytes.Buffer
				if err := pdfgo.EncodePNG(ctx, &imgBuf, cellImg); err != nil {
					return StitchReport{}, err
				}
				imgBytes = imgBuf.Bytes()
			}
			resID, err := ed.AddImageContext(ctx, imgBytes)
			if err != nil {
				return StitchReport{}, err
			}
			ctm := MatrixFromValues([6]float64{dw, 0, 0, dh, 0, 0})
			if _, err := ed.AddObject(pageIdx, GraphicObject{
				Type: "ImageObject",
				ImageObject: &ImageObject{
					ResourceID: resID,
					Boundary:   fmt.Sprintf("%s %s %s %s", ofdNumber(ox), ofdNumber(oy), ofdNumber(dw), ofdNumber(dh)),
					CTM:        ctm.String(),
				},
			}); err != nil {
				return StitchReport{}, err
			}
			if cutMode == StitchCutBorder {
				t, f := true, false
				lw := 0.2
				pad := lw / 2
				if _, err := ed.AddObject(pageIdx, GraphicObject{
					Type: "PathObject",
					PathObject: &PathObject{
						Boundary:        fmt.Sprintf("%s %s %s %s", ofdNumber(max(0, cx-pad)), ofdNumber(max(0, cy-pad)), ofdNumber(cellW+lw), ofdNumber(cellH+lw)),
						Stroke:          &t,
						Fill:            &f,
						LineWidth:       lw,
						LineWidthSet:    true,
						StrokeColor:     &StrokeColor{Value: "150 160 168"},
						AbbreviatedData: fmt.Sprintf("M %s %s L %s %s L %s %s L %s %s C", ofdNumber(pad), ofdNumber(pad), ofdNumber(pad+cellW), ofdNumber(pad), ofdNumber(pad+cellW), ofdNumber(pad+cellH), ofdNumber(pad), ofdNumber(pad+cellH)),
					},
				}); err != nil {
					return StitchReport{}, err
				}
			}
		}
		if cutMode == StitchCutDashed {
			t, f := true, false
			lw := 0.25
			pad := lw / 2
			for c := 1; c < cols; c++ {
				lx := marginMM + float64(c)*cellW + float64(c-1)*gapMM + gapMM/2
				lineH := max(1, phMM-marginMM)
				if _, err := ed.AddObject(pageIdx, GraphicObject{
					Type: "PathObject",
					PathObject: &PathObject{
						Boundary:        fmt.Sprintf("%s %s %s %s", ofdNumber(max(0, lx-pad)), ofdNumber(marginMM/2), ofdNumber(max(1, lw)), ofdNumber(lineH)),
						Stroke:          &t,
						Fill:            &f,
						LineWidth:       lw,
						LineWidthSet:    true,
						DashPattern:     "2 1.5",
						DashPatternSet:  true,
						StrokeColor:     &StrokeColor{Value: "146 156 164"},
						AbbreviatedData: fmt.Sprintf("M %s 0 L %s %s", ofdNumber(pad), ofdNumber(pad), ofdNumber(lineH)),
					},
				}); err != nil {
					return StitchReport{}, err
				}
			}
			for r := 1; r < rows; r++ {
				ly := marginMM + float64(r)*cellH + float64(r-1)*gapMM + gapMM/2
				lineW := max(1, pwMM-marginMM)
				if _, err := ed.AddObject(pageIdx, GraphicObject{
					Type: "PathObject",
					PathObject: &PathObject{
						Boundary:        fmt.Sprintf("%s %s %s %s", ofdNumber(marginMM/2), ofdNumber(max(0, ly-pad)), ofdNumber(lineW), ofdNumber(max(1, lw))),
						Stroke:          &t,
						Fill:            &f,
						LineWidth:       lw,
						LineWidthSet:    true,
						DashPattern:     "2 1.5",
						DashPatternSet:  true,
						StrokeColor:     &StrokeColor{Value: "146 156 164"},
						AbbreviatedData: fmt.Sprintf("M 0 %s L %s %s", ofdNumber(pad), ofdNumber(lineW), ofdNumber(pad)),
					},
				}); err != nil {
					return StitchReport{}, err
				}
			}
		}
		if err := emitProgress("pages", p+1, pageCount); err != nil {
			return StitchReport{}, err
		}
	}
	return deliverDoc(int(math.Round(pwMM*dpi/25.4)), int(math.Round(phMM*dpi/25.4)))
}

// InspectImages 扫描OFD、PDF、Office(DOCX/XLSX/PPTX)或XPS/OXPS内嵌的全部原始图片资源
// 支持SHA256自动去重、最小像素过滤以及可选PNG缩略图生成
// 入参: ctx 取消上下文, input 源文档输入, options 扫描选项
// 返回: []EmbeddedImageInfo 内嵌图像清单, error 扫描或取消错误
func InspectImages(ctx context.Context, input *Input, options ImageInspectOptions) ([]EmbeddedImageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("missing input")
	}
	entries, _, err := collectEmbeddedImageEntries(ctx, input, options, true, false)
	if err != nil {
		return nil, err
	}
	out := make([]EmbeddedImageInfo, len(entries))
	for i := range entries {
		out[i] = entries[i].info
	}
	return out, nil
}

// ExtractImages 执行内嵌原图无损提取或页面出图/专业图像批量转码，支持流式回调或自动打包输出至output
// 入参: ctx 取消上下文, input 源文档或图像输入, output ZIP打包输出流（与ImageOutput二选一）, options 提取或出图选项
// 返回: ImageExtractReport 提取报告, error 执行或取消错误
func ExtractImages(ctx context.Context, input *Input, output io.Writer, options ImageExtractOptions) (ImageExtractReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ImageExtractReport{}, err
	}
	if input == nil {
		return ImageExtractReport{}, fmt.Errorf("missing input")
	}
	if output != nil && options.ImageOutput != nil {
		return ImageExtractReport{}, fmt.Errorf("conflicting extract output writer and image output callback")
	}
	if options.ImageOutput == nil && output == nil {
		return ImageExtractReport{}, fmt.Errorf("missing extract output target")
	}
	if !finite(options.DPI) {
		return ImageExtractReport{}, fmt.Errorf("DPI must be finite")
	}
	if err := validateToolColorMode(options.ColorMode); err != nil {
		return ImageExtractReport{}, err
	}
	mode := ImageExtractMode(strings.ToLower(strings.TrimSpace(string(options.Mode))))
	switch mode {
	case "", ImageExtractEmbedded:
		mode = ImageExtractEmbedded
	case ImageExtractPages:
	default:
		return ImageExtractReport{}, fmt.Errorf("unsupported extract image mode %q", options.Mode)
	}
	var zw *zip.Writer
	var zipCount int64
	emitImage := options.ImageOutput
	if emitImage == nil {
		if err := sameOutputFile(input.info, output); err != nil {
			return ImageExtractReport{}, err
		}
		cw := &convertWriter{ctx: ctx, writer: output, count: &zipCount}
		zw = zip.NewWriter(cw)
		emitImage = func(info ExtractedImageInfo, export func(io.Writer) error) error {
			entry, zErr := createToolZipEntry(zw, info.Name+"."+info.Extension)
			if zErr != nil {
				return zErr
			}
			return export(entry)
		}
	} else {
		rawEmit := emitImage
		emitImage = func(info ExtractedImageInfo, export func(io.Writer) error) error {
			return rawEmit(info, func(w io.Writer) error {
				if w == nil {
					return fmt.Errorf("missing output writer")
				}
				if err := sameOutputFile(input.info, w); err != nil {
					return err
				}
				return export(w)
			})
		}
	}
	emitProgress := func(stage string, done, total int) error {
		if options.OnProgress == nil {
			return ctx.Err()
		}
		if err := options.OnProgress(ConvertProgress{Stage: stage, Completed: done, Total: total}); err != nil {
			return err
		}
		return ctx.Err()
	}
	var report ImageExtractReport
	var err error
	if mode == ImageExtractEmbedded {
		report, err = runExtractEmbeddedImages(ctx, input, options, emitImage, emitProgress)
	} else {
		report, err = runExtractPageImages(ctx, input, options, emitImage, emitProgress)
	}
	if zw != nil {
		closeErr := zw.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			report.TotalBytes = zipCount
		}
	}
	if err != nil {
		return ImageExtractReport{}, err
	}
	return report, nil
}

// runExtractEmbeddedImages 从源文档提取选中的原始内嵌图像，按需保持原字节直出或转码为目标格式
// 入参: ctx 取消上下文, input 源输入, options 选项, emitImage 写出回调, emitProgress 进度回调
// 返回: ImageExtractReport 提取报告, error 错误
func runExtractEmbeddedImages(ctx context.Context, input *Input, options ImageExtractOptions, emitImage func(ExtractedImageInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error) (ImageExtractReport, error) {
	targetFmt := NormalizeFormat(options.OutputFormat)
	if targetFmt == "raw" || targetFmt == "same" {
		targetFmt = ""
	}
	if targetFmt != "" {
		switch targetFmt {
		case FormatPNG, FormatJPG, FormatBMP, FormatTIFF, FormatJB2, FormatJP2, FormatJXL, FormatJXR:
		default:
			return ImageExtractReport{}, fmt.Errorf("unsupported extract output format %q", options.OutputFormat)
		}
	}
	inspectOpts := ImageInspectOptions{
		InputFormat:   options.InputFormat,
		Credentials:   options.Credentials,
		PasswordUTF8:  options.PasswordUTF8,
		DocumentIndex: options.DocumentIndex,
		PageRange:     options.PageRange,
		Pages:         options.Pages,
		Deduplicate:   options.Deduplicate,
		MinWidth:      options.MinWidth,
		MinHeight:     options.MinHeight,
		Compatibility: options.Compatibility,
		Runtime:       options.Runtime,
		ReaderOptions: options.ReaderOptions,
	}
	entries, inFmt, err := collectEmbeddedImageEntries(ctx, input, inspectOpts, options.AllowDecrypted, true)
	if err != nil {
		return ImageExtractReport{}, err
	}
	var filtered []embeddedImageEntry
	if options.SelectedIDs != nil {
		selectedSet := make(map[string]bool, len(options.SelectedIDs))
		for _, id := range options.SelectedIDs {
			selectedSet[id] = true
		}
		for _, entry := range entries {
			if selectedSet[entry.info.ID] {
				filtered = append(filtered, entry)
			}
		}
	} else {
		filtered = entries
	}
	stem := sanitizeToolFileStem(options.Name, "image")
	pattern := strings.TrimSpace(options.NamingPattern)
	if pattern == "" {
		pattern = "{名称}_{序号}"
	}
	usedNames := make(map[string]bool, len(filtered))
	report := ImageExtractReport{Mode: ImageExtractEmbedded, InputFormat: inFmt, OutputFormat: targetFmt}
	colorMode := ImageColorMode(strings.ToLower(strings.TrimSpace(string(options.ColorMode))))
	for i, entry := range filtered {
		if err := emitProgress("pages", i, len(filtered)); err != nil {
			return ImageExtractReport{}, err
		}
		outFmt := targetFmt
		if outFmt == "" {
			outFmt = entry.info.Format
		}
		ext := FormatExtension(outFmt)
		mime := FormatMIME(outFmt)
		pageNo := i + 1
		if len(entry.info.Pages) > 0 && entry.info.Pages[0] > 0 {
			pageNo = entry.info.Pages[0]
		}
		name := dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, i+1, pageNo))
		info := ExtractedImageInfo{
			Index:     i,
			ID:        entry.info.ID,
			Name:      name,
			Format:    outFmt,
			Extension: ext,
			MIME:      mime,
			Width:     entry.info.Width,
			Height:    entry.info.Height,
		}
		var written int64
		err := emitImage(info, func(w io.Writer) error {
			sameLossyQuality := options.Quality > 0 && (targetFmt == FormatJPG || targetFmt == FormatJP2 || targetFmt == FormatJXL || targetFmt == FormatJXR)
			if targetFmt == "" || (targetFmt == entry.info.Format && !sameLossyQuality && (colorMode == "" || colorMode == ImageColorOriginal)) {
				n, wErr := w.Write(entry.data)
				written = int64(n)
				return wErr
			}
			encOpts := imageEncodeOptions{Format: targetFmt, Quality: options.Quality, ColorMode: colorMode, DPI: options.DPI}
			if n, handled, tErr := tryToolLosslessTranscode(ctx, w, entry.data, entry.info.Format, targetFmt, encOpts); tErr != nil {
				return tErr
			} else if handled {
				written = n
				return nil
			}
			frames, dErr := decodeToolImagePagesContext(ctx, entry.data, entry.info.Format, max(96, options.DPI), options.Runtime)
			if dErr != nil {
				return dErr
			}
			if len(frames) == 0 {
				return fmt.Errorf("decoded image %q has no frames", entry.info.ID)
			}
			var count int64
			cw := &convertWriter{ctx: ctx, writer: w, count: &count}
			if isMultiPageToolImageFormat(targetFmt) && len(frames) > 1 {
				imgs := make([]image.Image, len(frames))
				for fi, fr := range frames {
					imgs[fi] = fr.image
				}
				if eErr := encodeToolMultiPageImageContext(ctx, cw, imgs, encOpts); eErr != nil {
					return eErr
				}
			} else if eErr := encodeToolImageContext(ctx, cw, frames[0].image, encOpts); eErr != nil {
				return eErr
			}
			written = count
			return nil
		})
		if err != nil {
			return ImageExtractReport{}, err
		}
		info.Bytes = written
		report.Images = append(report.Images, info)
		report.TotalBytes += written
	}
	if err := emitProgress("pages", len(filtered), len(filtered)); err != nil {
		return ImageExtractReport{}, err
	}
	return report, nil
}

// runExtractPageImages 将文档页面、多页图像或单张专业图像批量渲染或转码为目标格式图像
// 入参: ctx 取消上下文, input 源输入, options 选项, emitImage 写出回调, emitProgress 进度回调
// 返回: ImageExtractReport 提取报告, error 错误
func runExtractPageImages(ctx context.Context, input *Input, options ImageExtractOptions, emitImage func(ExtractedImageInfo, func(io.Writer) error) error, emitProgress func(string, int, int) error) (ImageExtractReport, error) {
	outFmt := NormalizeFormat(options.OutputFormat)
	if outFmt == "" || outFmt == "raw" || outFmt == "same" {
		outFmt = FormatPNG
	}
	switch outFmt {
	case FormatPNG, FormatJPG, FormatBMP, FormatTIFF, FormatJB2, FormatJP2, FormatJXL, FormatJXR, FormatSVG:
	default:
		return ImageExtractReport{}, fmt.Errorf("unsupported extract output format %q", options.OutputFormat)
	}
	effRuntime, effCompat, _, _, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return ImageExtractReport{}, err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
	inFmt, err := detectToolFormatContext(ctx, input, options.InputFormat, readerOpts...)
	if err != nil {
		return ImageExtractReport{}, err
	}
	dpi := options.DPI
	if dpi <= 0 {
		dpi = 300
	}
	stem := sanitizeToolFileStem(options.Name, "page")
	pattern := strings.TrimSpace(options.NamingPattern)
	if pattern == "" {
		pattern = "{名称}_{页码}"
	}
	ext := FormatExtension(outFmt)
	mime := FormatMIME(outFmt)
	usedNames := make(map[string]bool)
	report := ImageExtractReport{Mode: ImageExtractPages, InputFormat: inFmt, OutputFormat: outFmt}
	if isToolImageFormat(inFmt) {
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return ImageExtractReport{}, err
		}
		if inFmt == FormatSVG && outFmt == FormatSVG {
			if err := emitProgress("pages", 0, 1); err != nil {
				return ImageExtractReport{}, err
			}
			wMM, hMM := measureSVGDimensionsMM(data)
			wPx := max(1, int(math.Round(wMM*dpi/25.4)))
			hPx := max(1, int(math.Round(hMM*dpi/25.4)))
			info := ExtractedImageInfo{Index: 0, Name: dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, 1, 1)), Format: FormatSVG, Extension: "svg", MIME: "image/svg+xml", Width: wPx, Height: hPx, Bytes: int64(len(data))}
			err := emitImage(info, func(w io.Writer) error {
				_, wErr := w.Write(data)
				return wErr
			})
			if err != nil {
				return ImageExtractReport{}, err
			}
			report.Images = append(report.Images, info)
			report.TotalBytes = info.Bytes
			if err := emitProgress("pages", 1, 1); err != nil {
				return ImageExtractReport{}, err
			}
			return report, nil
		}
		frames, err := decodeToolImagePagesContext(ctx, data, inFmt, dpi, options.Runtime)
		if err != nil {
			return ImageExtractReport{}, err
		}
		indices, err := resolveItemPageIndices(options.Pages, options.PageRange, len(frames))
		if err != nil {
			return ImageExtractReport{}, err
		}
		for i, pi := range indices {
			if err := emitProgress("pages", i, len(indices)); err != nil {
				return ImageExtractReport{}, err
			}
			sz := frames[pi].image.Bounds().Size()
			info := ExtractedImageInfo{Index: i, Name: dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, i+1, pi+1)), Format: outFmt, Extension: ext, MIME: mime, Width: sz.X, Height: sz.Y}
			var written int64
			err := emitImage(info, func(w io.Writer) error {
				encOpts := imageEncodeOptions{Format: outFmt, Quality: options.Quality, ColorMode: options.ColorMode, DPI: dpi}
				if frames[pi].singlePage {
					if n, handled, tErr := tryToolLosslessTranscode(ctx, w, frames[pi].rawData, frames[pi].format, outFmt, encOpts); tErr != nil {
						return tErr
					} else if handled {
						written = n
						return nil
					}
				}
				var c int64
				cw := &convertWriter{ctx: ctx, writer: w, count: &c}
				if eErr := encodeToolImageContext(ctx, cw, frames[pi].image, encOpts); eErr != nil {
					return eErr
				}
				written = c
				return nil
			})
			if err != nil {
				return ImageExtractReport{}, err
			}
			info.Bytes = written
			report.Images = append(report.Images, info)
			report.TotalBytes += written
		}
		if err := emitProgress("pages", len(indices), len(indices)); err != nil {
			return ImageExtractReport{}, err
		}
		return report, nil
	}
	if outFmt == FormatSVG {
		info, err := ProbeSource(ctx, input, ProbeOptions{
			InputFormat:   inFmt,
			Credentials:   options.Credentials,
			PasswordUTF8:  options.PasswordUTF8,
			DocumentIndex: options.DocumentIndex,
			Compatibility: options.Compatibility,
			Runtime:       options.Runtime,
			ReaderOptions: options.ReaderOptions,
			OOXImport:     options.OOXImport,
		})
		if err != nil {
			return ImageExtractReport{}, err
		}
		if info.Encrypted && !options.AllowDecrypted {
			return ImageExtractReport{}, ErrEncryptionPolicyRequired
		}
		indices, err := resolveItemPageIndices(options.Pages, options.PageRange, info.Pages)
		if err != nil {
			return ImageExtractReport{}, err
		}
		uniquePages := dedupSortedPages(indices)
		rd, remap, cleanup, err := openToolOFDReader(ctx, input, inFmt, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.ReaderOptions, options.OOXImport, options.Backends, options.RendererOptions, uniquePages, false, false, options.AllowDecrypted || !info.Encrypted)
		if err != nil {
			return ImageExtractReport{}, err
		}
		defer cleanup()
		renOpts := make([]RendererOption, 0, len(options.RendererOptions)+2)
		renOpts = append(renOpts, options.RendererOptions...)
		if options.Backends != nil {
			renOpts = append(renOpts, WithRenderBackends(*options.Backends))
		}
		renOpts = append(renOpts, WithDPI(dpi))
		ren := NewRenderer(rd, renOpts...)
		defer ren.Close()
		mapPage := func(pi int) int {
			if remap != nil {
				if local, ok := remap[pi]; ok {
					return local
				}
			}
			return pi
		}
		renderSVGPage := func(rCtx context.Context, r *Renderer, origIdx int) ([]byte, int, int, error) {
			localIdx := mapPage(origIdx)
			page, pErr := r.reader.PageContentByIndexContext(rCtx, localIdx)
			if pErr != nil {
				return nil, 0, 0, pErr
			}
			wPx, hPx := 0, 0
			if box, bErr := r.PageBoxContext(rCtx, page); bErr == nil && box.W > 0 && box.H > 0 {
				wPx = max(1, int(math.Round(box.W*dpi/25.4)))
				hPx = max(1, int(math.Round(box.H*dpi/25.4)))
			} else if origIdx >= 0 && origIdx < len(info.PageSizes) && info.PageSizes[origIdx].WidthMM > 0 && info.PageSizes[origIdx].HeightMM > 0 {
				wPx = max(1, int(math.Round(info.PageSizes[origIdx].WidthMM*dpi/25.4)))
				hPx = max(1, int(math.Round(info.PageSizes[origIdx].HeightMM*dpi/25.4)))
			}
			var buf bytes.Buffer
			if sErr := r.RenderToSVGContext(rCtx, page, &buf); sErr != nil {
				return nil, 0, 0, sErr
			}
			return buf.Bytes(), wPx, hPx, nil
		}
		workers := min(conversionWorkers(ctx), 8, len(indices))
		var forks []*Renderer
		if workers > 1 {
			for range workers {
				f, fErr := ren.Fork(ctx)
				if fErr != nil {
					for _, opened := range forks {
						_ = opened.Close()
					}
					forks = nil
					break
				}
				forks = append(forks, f)
			}
		}
		if len(forks) <= 1 {
			for _, opened := range forks {
				_ = opened.Close()
			}
			for i, pi := range indices {
				if err := emitProgress("pages", i, len(indices)); err != nil {
					return ImageExtractReport{}, err
				}
				svgBytes, wPx, hPx, sErr := renderSVGPage(ctx, ren, pi)
				if sErr != nil {
					return ImageExtractReport{}, sErr
				}
				imgInfo := ExtractedImageInfo{Index: i, Name: dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, i+1, pi+1)), Format: FormatSVG, Extension: "svg", MIME: "image/svg+xml", Width: wPx, Height: hPx}
				var written int64
				if err := emitImage(imgInfo, func(w io.Writer) error {
					n, wErr := w.Write(svgBytes)
					written = int64(n)
					return wErr
				}); err != nil {
					return ImageExtractReport{}, err
				}
				imgInfo.Bytes = written
				report.Images = append(report.Images, imgInfo)
				report.TotalBytes += written
			}
		} else {
			defer func() {
				for _, opened := range forks {
					_ = opened.Close()
				}
			}()
			type svgSlot struct {
				data []byte
				wPx  int
				hPx  int
				err  error
			}
			window := min(len(indices), len(forks)*2)
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			jobs := make(chan int, window)
			slots := make([]chan svgSlot, window)
			for i := range slots {
				slots[i] = make(chan svgSlot, 1)
			}
			var wg sync.WaitGroup
			for _, workerRen := range forks {
				wg.Add(1)
				go func(wRen *Renderer) {
					defer wg.Done()
					for pos := range jobs {
						if err := runCtx.Err(); err != nil {
							slots[pos%window] <- svgSlot{err: err}
							continue
						}
						data, wPx, hPx, sErr := renderSVGPage(runCtx, wRen, indices[pos])
						slots[pos%window] <- svgSlot{data: data, wPx: wPx, hPx: hPx, err: sErr}
					}
				}(workerRen)
			}
			submitted := 0
			for submitted < window {
				jobs <- submitted
				submitted++
			}
			var firstErr error
			for pos, pi := range indices {
				res := <-slots[pos%window]
				if firstErr == nil && res.err != nil {
					firstErr = res.err
					cancel()
				}
				if firstErr == nil {
					if err := emitProgress("pages", pos, len(indices)); err != nil {
						firstErr = err
						cancel()
					}
				}
				if firstErr == nil {
					imgInfo := ExtractedImageInfo{Index: pos, Name: dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, pos+1, pi+1)), Format: FormatSVG, Extension: "svg", MIME: "image/svg+xml", Width: res.wPx, Height: res.hPx}
					var written int64
					if err := emitImage(imgInfo, func(w io.Writer) error {
						n, wErr := w.Write(res.data)
						written = int64(n)
						return wErr
					}); err != nil {
						firstErr = err
						cancel()
					} else {
						imgInfo.Bytes = written
						report.Images = append(report.Images, imgInfo)
						report.TotalBytes += written
					}
				}
				if submitted < len(indices) {
					if firstErr != nil {
						break
					}
					jobs <- submitted
					submitted++
				}
			}
			close(jobs)
			wg.Wait()
			if firstErr != nil {
				return ImageExtractReport{}, firstErr
			}
		}
		if err := emitProgress("pages", len(indices), len(indices)); err != nil {
			return ImageExtractReport{}, err
		}
		return report, nil
	}
	probe, err := ProbeSource(ctx, input, ProbeOptions{
		InputFormat:   inFmt,
		Credentials:   options.Credentials,
		PasswordUTF8:  options.PasswordUTF8,
		DocumentIndex: options.DocumentIndex,
		Compatibility: options.Compatibility,
		Runtime:       options.Runtime,
		ReaderOptions: options.ReaderOptions,
		OOXImport:     options.OOXImport,
	})
	if err != nil {
		return ImageExtractReport{}, err
	}
	if probe.Encrypted && !options.AllowDecrypted {
		return ImageExtractReport{}, ErrEncryptionPolicyRequired
	}
	indices, err := resolveItemPageIndices(options.Pages, options.PageRange, probe.Pages)
	if err != nil {
		return ImageExtractReport{}, err
	}
	err = renderToolDocumentPagesContext(ctx, input, inFmt, indices, dpi, options.DocumentIndex, options.Credentials, options.PasswordUTF8, options.Compatibility, options.Runtime, options.Backends, options.ReaderOptions, options.RendererOptions, options.OOXImport, func(pos, pi int, rendered image.Image) error {
		if err := emitProgress("pages", pos, len(indices)); err != nil {
			return err
		}
		sz := rendered.Bounds().Size()
		imgInfo := ExtractedImageInfo{Index: pos, Name: dedupToolFileName(usedNames, formatExtractImageName(pattern, stem, pos+1, pi+1)), Format: outFmt, Extension: ext, MIME: mime, Width: sz.X, Height: sz.Y}
		var written int64
		if err := emitImage(imgInfo, func(w io.Writer) error {
			var c int64
			cw := &convertWriter{ctx: ctx, writer: w, count: &c}
			if eErr := encodeToolImageContext(ctx, cw, rendered, imageEncodeOptions{Format: outFmt, Quality: options.Quality, ColorMode: options.ColorMode, DPI: dpi}); eErr != nil {
				return eErr
			}
			written = c
			return nil
		}); err != nil {
			return err
		}
		imgInfo.Bytes = written
		report.Images = append(report.Images, imgInfo)
		report.TotalBytes += written
		return nil
	})
	if err != nil {
		return ImageExtractReport{}, err
	}
	if err := emitProgress("pages", len(indices), len(indices)); err != nil {
		return ImageExtractReport{}, err
	}
	return report, nil
}

// collectEmbeddedImageEntries 跨格式收集源文档内嵌的全部原始图片元信息与可选字节
// 入参: ctx 取消上下文, input 源输入, options 扫描选项, allowDecrypted 是否允许从加密源明文提取, needBytes 是否保留原始图像字节
// 返回: []embeddedImageEntry 原始图像条目列表, string 源格式, error 错误
func collectEmbeddedImageEntries(ctx context.Context, input *Input, options ImageInspectOptions, allowDecrypted, needBytes bool) ([]embeddedImageEntry, string, error) {
	effRuntime, effCompat, password, decrypter, cleanupOpts, err := resolveToolExecutionOptions(options.Runtime, options.Compatibility, options.Credentials, options.ReaderOptions)
	if err != nil {
		return nil, "", err
	}
	defer cleanupOpts()
	options.Runtime = effRuntime
	options.Compatibility = effCompat
	readerOpts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
	format, err := detectToolFormatContext(ctx, input, options.InputFormat, readerOpts...)
	if err != nil {
		return nil, "", err
	}
	keepBytes := needBytes || options.IncludeThumb
	if isToolImageFormat(format) {
		data, err := readInputBytesContext(ctx, input)
		if err != nil {
			return nil, format, err
		}
		sum := sha256.Sum256(data)
		w, h := probeImagePixelSize(ctx, data, format)
		if err := ctx.Err(); err != nil {
			return nil, format, err
		}
		var retained []byte
		if keepBytes {
			retained = data
		}
		entry := embeddedImageEntry{
			info: EmbeddedImageInfo{
				ID:          "img-1",
				Name:        "原图_01",
				Format:      format,
				MIME:        FormatMIME(format),
				Extension:   FormatExtension(format),
				Width:       w,
				Height:      h,
				Bytes:       int64(len(data)),
				SHA256:      hex.EncodeToString(sum[:]),
				Pages:       []int{1},
				Occurrences: 1,
			},
			data: retained,
		}
		finalized, fErr := finalizeEmbeddedImageEntries(ctx, []embeddedImageEntry{entry}, options, needBytes)
		return finalized, format, fErr
	}
	var raw []embeddedImageEntry
	switch format {
	case FormatOFD:
		raw, err = collectOFDEmbeddedImages(ctx, input, options, allowDecrypted, keepBytes)
	case FormatPDF:
		raw, err = collectPDFEmbeddedImages(ctx, input, options, password, allowDecrypted, keepBytes)
	case FormatDOCX, FormatXLSX, FormatPPTX, FormatXPS, FormatOXPS:
		raw, err = collectZipPackageEmbeddedImages(ctx, input, format, options, password, decrypter, allowDecrypted, keepBytes)
	default:
		return nil, format, fmt.Errorf("unsupported embedded image extraction format %q", format)
	}
	if err != nil {
		return nil, format, err
	}
	finalized, fErr := finalizeEmbeddedImageEntries(ctx, raw, options, needBytes)
	return finalized, format, fErr
}

// collectOFDPageImageRefs 扫描单个OFD页面、嵌套模板、复合图元、图案底纹、绘制参数、图像蒙版及批注外观中的全部图片引用
// 入参: ctx 取消上下文, rd OFD阅读器, doc 文档结构, pageIdx 零基页码, templatesByID 模板页索引, docResLoaded 是否已加载文档级资源指针, onRef 引用回调（含当前页级资源作用域）
// 返回: error 读取或取消错误
func collectOFDPageImageRefs(ctx context.Context, rd *Reader, doc *Document, pageIdx int, templatesByID map[string]TemplatePage, docResLoaded *bool, onRef func(pageResources []*parsedRes, resID string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pc, err := rd.ReadPageContentReadOnlyContext(ctx, pageIdx)
	if err != nil {
		return err
	}
	ensureDocRes := func() error {
		if *docResLoaded {
			return nil
		}
		*docResLoaded = true
		for _, rawName := range append(slices.Clone(doc.CommonData.PublicRes), doc.CommonData.DocumentRes...) {
			if err := rd.loadResContext(ctx, rawName, nil); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		return ctx.Err()
	}
	resolveDrawParam := func(pageResources []*parsedRes, id string) (*DrawParam, bool) {
		for i := len(pageResources) - 1; i >= 0; i-- {
			if dp, ok := pageResources[i].drawParams.get(id); ok && dp != nil {
				return dp, true
			}
		}
		if rd.docDrawParams != nil {
			if dp, ok := rd.docDrawParams.get(id); ok && dp != nil {
				return dp, true
			}
		}
		if dp, ok := resourceValue(rd.drawParamCache, id); ok && dp != nil {
			return dp, true
		}
		return nil, false
	}
	var walkComposite func(pageResources []*parsedRes, resID string, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error
	var walkPattern func(pageResources []*parsedRes, pat *Pattern, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error
	var walkDrawParam func(pageResources []*parsedRes, dpID string, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error
	var walkObjects func(pageResources []*parsedRes, objects []GraphicObject, texts []TextObject, paths []PathObject, images []ImageObject, composites []CompositeObject, blocks []PageBlock, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error
	walkColor := func(pageResources []*parsedRes, fc *FillColor, sc *StrokeColor, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error {
		if fc != nil && fc.Pattern != nil {
			if err := walkPattern(pageResources, fc.Pattern, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
		if sc != nil && sc.Pattern != nil {
			if err := walkPattern(pageResources, sc.Pattern, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
		return nil
	}
	walkPattern = func(pageResources []*parsedRes, pat *Pattern, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error {
		if pat == nil || visitedPat[pat] {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		visitedPat[pat] = true
		defer delete(visitedPat, pat)
		if pat.CellContent.Thumbnail != "" {
			onRef(pageResources, pat.CellContent.Thumbnail)
		}
		return walkObjects(pageResources, pat.CellContent.Objects, pat.CellContent.TextObject, pat.CellContent.PathObject, pat.CellContent.ImageObject, pat.CellContent.CompositeObject, pat.CellContent.PageBlock, visited, visitedPat, visitedDP)
	}
	walkDrawParam = func(pageResources []*parsedRes, dpID string, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := imageResourceKey(dpID)
		if key == "" || visitedDP[key] {
			return nil
		}
		visitedDP[key] = true
		defer delete(visitedDP, key)
		dp, ok := resolveDrawParam(pageResources, dpID)
		if !ok {
			if err := ensureDocRes(); err != nil {
				return err
			}
			dp, ok = resolveDrawParam(pageResources, dpID)
		}
		if !ok || dp == nil {
			return nil
		}
		if dp.Relative != "" {
			if err := walkDrawParam(pageResources, dp.Relative, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
		return walkColor(pageResources, dp.FillColor, dp.StrokeColor, visited, visitedPat, visitedDP)
	}
	walkComposite = func(pageResources []*parsedRes, resID string, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := imageResourceKey(resID)
		if key == "" || visited[key] {
			return nil
		}
		visited[key] = true
		defer delete(visited, key)
		unit, ok := rd.resolveCompositeScoped(pageResources, resID)
		if !ok {
			if err := ensureDocRes(); err != nil {
				return err
			}
			unit, ok = rd.resolveCompositeScoped(pageResources, resID)
		}
		if !ok || unit == nil {
			return nil
		}
		if unit.Thumbnail != "" {
			onRef(pageResources, unit.Thumbnail)
		}
		return walkObjects(pageResources, unit.Objects, unit.TextObject, unit.PathObject, unit.ImageObject, unit.CompositeObject, unit.PageBlock, visited, visitedPat, visitedDP)
	}
	walkObjects = func(pageResources []*parsedRes, objects []GraphicObject, texts []TextObject, paths []PathObject, images []ImageObject, composites []CompositeObject, blocks []PageBlock, visited map[string]bool, visitedPat map[*Pattern]bool, visitedDP map[string]bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(objects) > 0 {
			hasBlock := false
			for _, obj := range objects {
				if len(obj.pageBlocks) > 0 {
					hasBlock = true
				}
				if obj.ImageObject != nil {
					if obj.ImageObject.ResourceID != "" {
						onRef(pageResources, obj.ImageObject.ResourceID)
					}
					if obj.ImageObject.ImageMask != "" {
						onRef(pageResources, obj.ImageObject.ImageMask)
					}
				}
				if obj.PathObject != nil {
					if obj.PathObject.DrawParam != "" {
						if err := walkDrawParam(pageResources, obj.PathObject.DrawParam, visited, visitedPat, visitedDP); err != nil {
							return err
						}
					}
					if err := walkColor(pageResources, obj.PathObject.FillColor, obj.PathObject.StrokeColor, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
				if obj.TextObject != nil {
					if obj.TextObject.DrawParam != "" {
						if err := walkDrawParam(pageResources, obj.TextObject.DrawParam, visited, visitedPat, visitedDP); err != nil {
							return err
						}
					}
					if err := walkColor(pageResources, obj.TextObject.FillColor, obj.TextObject.StrokeColor, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
				if obj.CompositeObject != nil && obj.CompositeObject.ResourceID != "" {
					if err := walkComposite(pageResources, obj.CompositeObject.ResourceID, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
			}
			if hasBlock {
				return nil
			}
		} else {
			for _, img := range images {
				if img.ResourceID != "" {
					onRef(pageResources, img.ResourceID)
				}
				if img.ImageMask != "" {
					onRef(pageResources, img.ImageMask)
				}
			}
			for _, p := range paths {
				if p.DrawParam != "" {
					if err := walkDrawParam(pageResources, p.DrawParam, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
				if err := walkColor(pageResources, p.FillColor, p.StrokeColor, visited, visitedPat, visitedDP); err != nil {
					return err
				}
			}
			for _, t := range texts {
				if t.DrawParam != "" {
					if err := walkDrawParam(pageResources, t.DrawParam, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
				if err := walkColor(pageResources, t.FillColor, t.StrokeColor, visited, visitedPat, visitedDP); err != nil {
					return err
				}
			}
			for _, comp := range composites {
				if comp.ResourceID != "" {
					if err := walkComposite(pageResources, comp.ResourceID, visited, visitedPat, visitedDP); err != nil {
						return err
					}
				}
			}
		}
		for _, blk := range blocks {
			if err := walkObjects(pageResources, blk.Objects, blk.TextObject, blk.PathObject, blk.ImageObject, blk.CompositeObject, blk.PageBlock, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
		return nil
	}
	walkPageContent := func(content *PageContent) error {
		if content == nil {
			return nil
		}
		visited := make(map[string]bool)
		visitedPat := make(map[*Pattern]bool)
		visitedDP := make(map[string]bool)
		for _, layer := range content.Content.Layer {
			if layer.DrawParam != "" {
				if err := walkDrawParam(content.pageResources, layer.DrawParam, visited, visitedPat, visitedDP); err != nil {
					return err
				}
			}
			if err := walkObjects(content.pageResources, layer.Objects, layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject, layer.PageBlock, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walkPageContent(pc); err != nil {
		return err
	}
	visitedTemplates := make(map[string]bool)
	var walkTemplates func(refs []Template) error
	walkTemplates = func(refs []Template) error {
		for _, tplRef := range refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := imageResourceKey(tplRef.TemplateID)
			if key == "" || visitedTemplates[key] {
				continue
			}
			tpl, ok := templatesByID[key]
			if !ok || tpl.BaseLoc == "" {
				continue
			}
			visitedTemplates[key] = true
			tplContent, tErr := rd.readPageContentReadOnly(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}, false, true)
			if tErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			if err := walkPageContent(tplContent); err != nil {
				return err
			}
			if len(tplContent.Template) > 0 {
				if err := walkTemplates(tplContent.Template); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if len(pc.Template) > 0 {
		if err := walkTemplates(pc.Template); err != nil {
			return err
		}
	}
	if err := rd.ensureAnnotationIndexContext(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else if annots, aErr := rd.pageAnnotationsContext(ctx, pc.ID); aErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else if len(annots) > 0 {
		visited := make(map[string]bool)
		visitedPat := make(map[*Pattern]bool)
		visitedDP := make(map[string]bool)
		for _, annot := range annots {
			if annot.Appearance == nil {
				continue
			}
			app := annot.Appearance
			if err := walkObjects(pc.pageResources, app.Objects, app.TextObject, app.PathObject, app.ImageObject, app.CompositeObject, app.PageBlock, visited, visitedPat, visitedDP); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// collectOFDEmbeddedImages 收集OFD文档内声明的图片资源尺寸与引用映射，按需决定是否保留原图字节
// 入参: ctx 取消上下文, input OFD输入, options 扫描选项, allowDecrypted 是否允许从加密源明文提取, keepBytes 是否保留原图字节
// 返回: []embeddedImageEntry 原始条目列表, error 读取错误
func collectOFDEmbeddedImages(ctx context.Context, input *Input, options ImageInspectOptions, allowDecrypted, keepBytes bool) ([]embeddedImageEntry, error) {
	if options.DocumentIndex < 0 {
		return nil, fmt.Errorf("document index %d out of range", options.DocumentIndex)
	}
	opts := buildToolReaderOptions(options.Compatibility, options.Runtime, options.Credentials, options.ReaderOptions)
	if options.DocumentIndex > 0 {
		opts = append(opts, WithDocumentIndex(options.DocumentIndex))
	}
	rd, err := NewReaderContext(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	if rd.encryption != nil && !allowDecrypted {
		return nil, ErrEncryptionPolicyRequired
	}
	doc, err := rd.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	indices, err := resolveItemPageIndices(options.Pages, options.PageRange, len(doc.Pages.Page))
	if err != nil {
		return nil, err
	}
	hasPageFilter := options.Pages != nil || (strings.TrimSpace(options.PageRange) != "" && strings.TrimSpace(options.PageRange) != "全部")
	templatesByID := make(map[string]TemplatePage, len(doc.CommonData.TemplatePage))
	for _, tpl := range doc.CommonData.TemplatePage {
		if key := imageResourceKey(tpl.ID); key != "" {
			templatesByID[key] = tpl
		}
	}
	pagesByLoc := make(map[string][]int)
	occurrencesByLoc := make(map[string]int)
	pagesByID := make(map[string][]int)
	occurrencesByID := make(map[string]int)
	docResLoaded := false
	ensureDocRes := func() error {
		if docResLoaded {
			return nil
		}
		docResLoaded = true
		for _, rawName := range append(slices.Clone(doc.CommonData.PublicRes), doc.CommonData.DocumentRes...) {
			if rErr := rd.loadResContext(ctx, rawName, nil); rErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		return ctx.Err()
	}
	for _, pi := range indices {
		pageNo := pi + 1
		if err := collectOFDPageImageRefs(ctx, rd, doc, pi, templatesByID, &docResLoaded, func(pageResources []*parsedRes, resID string) {
			media, ok := rd.resolveMediaScoped(pageResources, resID)
			if !ok {
				if ensureDocRes() == nil {
					media, ok = rd.resolveMediaScoped(pageResources, resID)
				}
			}
			if ok && media.MediaFile != "" {
				loc := cleanPackagePath(rd.ResPath(media.MediaFile))
				if loc != "" {
					occurrencesByLoc[loc]++
					if !slices.Contains(pagesByLoc[loc], pageNo) {
						pagesByLoc[loc] = append(pagesByLoc[loc], pageNo)
					}
					return
				}
			}
			key := imageResourceKey(resID)
			if key == "" {
				return
			}
			occurrencesByID[key]++
			if !slices.Contains(pagesByID[key], pageNo) {
				pagesByID[key] = append(pagesByID[key], pageNo)
			}
		}); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	infos, err := rd.Images(ctx)
	if err != nil {
		return nil, err
	}
	var out []embeddedImageEntry
	for i, imgInfo := range infos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		loc := cleanPackagePath(imgInfo.Location)
		refPages := pagesByLoc[loc]
		occ := occurrencesByLoc[loc]
		if len(refPages) == 0 && occ == 0 {
			key := imageResourceKey(imgInfo.ID)
			refPages = pagesByID[key]
			occ = occurrencesByID[key]
		}
		if hasPageFilter && len(refPages) == 0 {
			continue
		}
		data, err := rd.readFileViewContext(ctx, imgInfo.Location)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		fmtName, ok := detectImageHeaderFormat(data)
		if !ok {
			fmtName = NormalizeFormat(imgInfo.Format)
			if fmtName == "" {
				fmtName = FormatPNG
			}
		}
		w, h := probeImagePixelSize(ctx, data, fmtName)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		name := sanitizeToolFileStem(path.Base(imgInfo.Location), fmt.Sprintf("图_%02d", i+1))
		var retained []byte
		if keepBytes {
			retained = bytes.Clone(data)
		}
		out = append(out, embeddedImageEntry{
			info: EmbeddedImageInfo{
				ID:          fmt.Sprintf("ofd-%s-%d", imgInfo.ID, i+1),
				Name:        name,
				Format:      fmtName,
				MIME:        FormatMIME(fmtName),
				Extension:   FormatExtension(fmtName),
				Width:       w,
				Height:      h,
				Bytes:       int64(len(data)),
				SHA256:      hex.EncodeToString(sum[:]),
				Pages:       slices.Clone(refPages),
				Occurrences: occ,
			},
			data: retained,
		})
	}
	return out, ctx.Err()
}

// collectPDFEmbeddedImages 遍历PDF各页面捕获全部绘制图像对象并优先以原编码抽出，按需决定是否保留原字节
// 入参: ctx 取消上下文, input PDF输入, options 扫描选项, password 汇总解密口令, allowDecrypted 是否允许从加密源明文提取, keepBytes 是否保留原图字节
// 返回: []embeddedImageEntry 原始条目列表, error 读取错误
func collectPDFEmbeddedImages(ctx context.Context, input *Input, options ImageInspectOptions, password []byte, allowDecrypted, keepBytes bool) ([]embeddedImageEntry, error) {
	pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: options.Runtime.pdfMaxStreamBytes()}
	if len(password) > 0 {
		pdfOpts.Password = slices.Clone(password)
		defer clear(pdfOpts.Password)
		pdfOpts.PasswordUTF8 = options.PasswordUTF8
	}
	rd, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfOpts)
	if err != nil {
		return nil, wrapPDFOpenError(err, len(password) > 0)
	}
	defer rd.Close()
	if rd.Encryption() != nil && !allowDecrypted {
		return nil, ErrEncryptionPolicyRequired
	}
	var pages []*pdfgo.Page
	if err := rd.WalkPages(ctx, func(_ int, pg *pdfgo.Page) error {
		pages = append(pages, pg)
		return nil
	}); err != nil {
		return nil, err
	}
	indices, err := resolveItemPageIndices(options.Pages, options.PageRange, len(pages))
	if err != nil {
		return nil, err
	}
	var out []embeddedImageEntry
	byKey := make(map[string]int)
	for _, pi := range indices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pg := pages[pi]
		if pg == nil {
			continue
		}
		pageSeq := 0
		walkErr := rd.WalkPage(ctx, pg, pdfgo.Visitor{
			Image: func(mark pdfgo.ImageMark) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if mark.Image == nil {
					return nil
				}
				pageSeq++
				key := mark.Image.ResourceKey()
				if key != "" {
					if existIdx, ok := byKey[key]; ok {
						out[existIdx].info.Occurrences++
						if !slices.Contains(out[existIdx].info.Pages, pi+1) {
							out[existIdx].info.Pages = append(out[existIdx].info.Pages, pi+1)
						}
						return nil
					}
				}
				rawData, rawFmt, extErr := extractPDFImageNativeBytes(ctx, mark.Image)
				if extErr != nil {
					return extErr
				}
				if len(rawData) == 0 {
					return nil
				}
				sum := sha256.Sum256(rawData)
				hashHex := hex.EncodeToString(sum[:])
				w, h := mark.Image.Width, mark.Image.Height
				if w <= 0 || h <= 0 {
					w, h = probeImagePixelSize(ctx, rawData, rawFmt)
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				seq := len(out) + 1
				var retained []byte
				if keepBytes {
					retained = rawData
				}
				entry := embeddedImageEntry{
					info: EmbeddedImageInfo{
						ID:          fmt.Sprintf("pdf-p%d-%d-%s", pi+1, pageSeq, hashHex[:8]),
						Name:        fmt.Sprintf("图像_%02d", seq),
						Format:      rawFmt,
						MIME:        FormatMIME(rawFmt),
						Extension:   FormatExtension(rawFmt),
						Width:       w,
						Height:      h,
						Bytes:       int64(len(rawData)),
						SHA256:      hashHex,
						Pages:       []int{pi + 1},
						Occurrences: 1,
					},
					data: retained,
				}
				if key != "" {
					byKey[key] = len(out)
				}
				out = append(out, entry)
				return nil
			},
		})
		if walkErr != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return out, ctx.Err()
}

// extractPDFImageNativeBytes 优先提取PDF图像对象的无损原始码流，无原生码流时回退无损PNG编码
// 入参: ctx 取消上下文, img PDF图像对象
// 返回: []byte 图像字节, string 规范化格式, error 取消错误
func extractPDFImageNativeBytes(ctx context.Context, img *pdfgo.Image) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	hasSoft, sErr := img.HasSoftMaskContext(ctx)
	if sErr != nil && ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if !hasSoft {
		if data, err := img.JPEGFileContext(ctx); err == nil && len(data) > 0 {
			return data, FormatJPG, nil
		} else if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if data, err := img.JPXFileContext(ctx); err == nil && len(data) > 0 {
			return data, FormatJP2, nil
		} else if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if data, err := img.JBIG2FileContext(ctx); err == nil && len(data) > 0 {
			return data, FormatJB2, nil
		} else if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if data, err := img.JXLFileContext(ctx); err == nil && len(data) > 0 {
			return data, FormatJXL, nil
		} else if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
	}
	var buf bytes.Buffer
	if err := img.EncodePNG(ctx, &buf); err == nil && buf.Len() > 0 {
		return buf.Bytes(), FormatPNG, nil
	} else if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	return nil, "", nil
}

// toolEntryByteLimit 返回运行时单条目读取字节上限，负值表示不限，未配置时采用defaultMaxEntryBytes
// 入参: rt 运行时策略，可为nil
// 返回: int64 字节上限
func toolEntryByteLimit(rt *Runtime) int64 {
	if rt == nil || rt.options.MaxEntryBytes == 0 {
		return defaultMaxEntryBytes
	}
	return rt.options.MaxEntryBytes
}

// readToolBoundedContext 按单条目字节上限分块读取流并响应上下文取消
// 入参: ctx 取消上下文, r 输入流, limit 字节上限（负值表示不限）
// 返回: []byte 完整内容, error 超限、读取或取消错误
func readToolBoundedContext(ctx context.Context, r io.Reader, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := r.Read(chunk)
		if n > 0 {
			total += int64(n)
			if limit > 0 && total > limit {
				return nil, fmt.Errorf("embedded image exceeds entry size limit (%d bytes): %w", limit, ErrEntryTooLarge)
			}
			buf.Write(chunk[:n])
		}
		if err == io.EOF {
			return buf.Bytes(), ctx.Err()
		}
		if err != nil {
			return nil, err
		}
	}
}

// isIgnoredZipEmbeddedImagePath 判断ZIP容器内的图像路径是否属于包属性缩略图等非正文资产
// 入参: rawName 容器内部件路径
// 返回: bool 是否应跳过
func isIgnoredZipEmbeddedImagePath(rawName string) bool {
	clean := strings.TrimPrefix(strings.ToLower(path.Clean(strings.ReplaceAll(strings.TrimSpace(rawName), "\\", "/"))), "/")
	if strings.HasPrefix(clean, "docprops/thumbnail.") || strings.HasPrefix(clean, "docprops/") {
		return true
	}
	if strings.HasPrefix(clean, "_rels/") || strings.HasPrefix(clean, "metadata/thumbnail.") {
		return true
	}
	return false
}

// collectZipPackageEmbeddedImages 从Office或XPS/OXPS包提取原始正文媒体图片，按需决定是否保留原字节
// 入参: ctx 取消上下文, input 包输入源, format 包格式, options 扫描选项, password 汇总解密口令, decrypter 汇总证书解密器, allowDecrypted 是否允许从加密源明文提取, keepBytes 是否保留原图字节
// 返回: []embeddedImageEntry 原始条目列表, error 读取错误
func collectZipPackageEmbeddedImages(ctx context.Context, input *Input, format string, options ImageInspectOptions, password []byte, decrypter crypto.Decrypter, allowDecrypted, keepBytes bool) ([]embeddedImageEntry, error) {
	limit := toolEntryByteLimit(options.Runtime)
	var out []embeddedImageEntry
	appendMedia := func(partName, fallbackExt string, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		detected, ok := detectImageHeaderFormat(data)
		if !ok {
			detected = fallbackExt
		}
		w, h := probeImagePixelSize(ctx, data, detected)
		if err := ctx.Err(); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		seq := len(out) + 1
		var retained []byte
		if keepBytes {
			retained = data
		}
		out = append(out, embeddedImageEntry{
			info: EmbeddedImageInfo{
				ID:          fmt.Sprintf("%s-%d", format, seq),
				Name:        sanitizeToolFileStem(path.Base(partName), fmt.Sprintf("图像_%02d", seq)),
				Format:      detected,
				MIME:        FormatMIME(detected),
				Extension:   FormatExtension(detected),
				Width:       w,
				Height:      h,
				Bytes:       int64(len(data)),
				SHA256:      hex.EncodeToString(sum[:]),
				Occurrences: 1,
			},
			data: retained,
		})
		return nil
	}
	isOOX := format == FormatDOCX || format == FormatXLSX || format == FormatPPTX
	zr, zipErr := zip.NewReader(input, input.Size())
	if zipErr != nil {
		if !isOOX {
			return nil, zipErr
		}
		var ooxOpts []ooxgo.ReaderOption
		if limits, ok := ooxContainerLimitsFromRuntime(options.Runtime); ok {
			ooxOpts = append(ooxOpts, ooxgo.WithContainerLimits(limits))
		}
		if len(password) > 0 {
			ooxOpts = append(ooxOpts, ooxgo.WithPassword(password))
		}
		if decrypter != nil {
			ooxOpts = append(ooxOpts, ooxgo.WithDecryptionKey(decrypter))
		}
		rd, err := ooxgo.OpenContext(ctx, input, input.Size(), ooxOpts...)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
		}
		defer rd.Close()
		if !allowDecrypted {
			return nil, ErrEncryptionPolicyRequired
		}
		parts, err := rd.ListParts()
		if err != nil {
			return nil, err
		}
		for _, partName := range parts {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if isIgnoredZipEmbeddedImagePath(partName) {
				continue
			}
			ext := NormalizeFormat(path.Ext(partName))
			if !isToolImageFormat(ext) {
				continue
			}
			rc, oErr := rd.OpenPart(partName)
			if oErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			data, rErr := readToolBoundedContext(ctx, rc, limit)
			_ = rc.Close()
			if rErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(rErr, ErrEntryTooLarge) {
					return nil, rErr
				}
				continue
			}
			if err := appendMedia(partName, ext, data); err != nil {
				return nil, err
			}
		}
		return out, ctx.Err()
	}
	if limits, ok := ooxContainerLimitsFromRuntime(options.Runtime); ok && limits.MaxEntries > 0 && len(zr.File) > limits.MaxEntries {
		return nil, fmt.Errorf("archive entry count %d exceeds limit %d: %w", len(zr.File), limits.MaxEntries, ErrEntryTooLarge)
	}
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.FileInfo().IsDir() || isIgnoredZipEmbeddedImagePath(f.Name) {
			continue
		}
		ext := NormalizeFormat(path.Ext(f.Name))
		if !isToolImageFormat(ext) {
			continue
		}
		if limit > 0 && f.UncompressedSize64 > uint64(limit) {
			return nil, fmt.Errorf("embedded image %q exceeds entry size limit (%d bytes): %w", f.Name, limit, ErrEntryTooLarge)
		}
		rc, err := f.Open()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		data, rErr := readToolBoundedContext(ctx, rc, limit)
		_ = rc.Close()
		if rErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(rErr, ErrEntryTooLarge) {
				return nil, rErr
			}
			continue
		}
		if err := appendMedia(f.Name, ext, data); err != nil {
			return nil, err
		}
	}
	return out, ctx.Err()
}

// probeImagePixelSize 快速读取图像显示像素宽高（含JPEG EXIF方向校正），解析失败时返回0x0
// 入参: ctx 取消上下文, data 图像字节, format 图像格式
// 返回: int 宽, int 高
func probeImagePixelSize(ctx context.Context, data []byte, format string) (int, int) {
	if ctx.Err() != nil {
		return 0, 0
	}
	if format == FormatSVG {
		wMM, hMM := measureSVGDimensionsMM(data)
		return int(wMM * 96 / 25.4), int(hMM * 96 / 25.4)
	}
	if format == FormatTIFF {
		if layouts, err := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data)); err == nil && len(layouts) > 0 {
			sz := layouts[0].DisplaySize()
			return sz.X, sz.Y
		}
	}
	if format == FormatJB2 {
		if pagesInfo, ok, err := probeJBIG2PagesInfo(ctx, data); err == nil && ok && len(pagesInfo) > 0 {
			return int(pagesInfo[0].Width), int(pagesInfo[0].Height)
		}
	}
	if cfg, actualFmt, err := baseimage.DecodeConfigDataContext(ctx, data); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		w, h := cfg.Width, cfg.Height
		if pInfo, mErr := baseimage.PageMetadataContext(ctx, data, actualFmt, 96); mErr == nil {
			if pInfo.Orientation >= 5 && pInfo.Orientation <= 8 {
				w, h = h, w
			}
		}
		return w, h
	}
	if ctx.Err() != nil {
		return 0, 0
	}
	if first, err := decodeToolImageFirstFrameContext(ctx, data, format, 96, nil); err == nil {
		sz := first.image.Bounds().Size()
		return sz.X, sz.Y
	}
	return 0, 0
}

// finalizeEmbeddedImageEntries 对扫描到的原图条目应用去重、最小像素过滤与有界并发缩略图生成
// 入参: ctx 取消上下文, raw 原始条目列表, options 扫描选项, needBytes 生成缩略图后是否继续保留原图字节
// 返回: []embeddedImageEntry 过滤整理后的条目列表, error 取消错误
func finalizeEmbeddedImageEntries(ctx context.Context, raw []embeddedImageEntry, options ImageInspectOptions, needBytes bool) ([]embeddedImageEntry, error) {
	var list []embeddedImageEntry
	seen := make(map[string]int, len(raw))
	for _, entry := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if options.MinWidth > 0 && entry.info.Width > 0 && entry.info.Width < options.MinWidth {
			continue
		}
		if options.MinHeight > 0 && entry.info.Height > 0 && entry.info.Height < options.MinHeight {
			continue
		}
		if options.Deduplicate && entry.info.SHA256 != "" {
			if idx, exists := seen[entry.info.SHA256]; exists {
				list[idx].info.Occurrences += max(1, entry.info.Occurrences)
				for _, p := range entry.info.Pages {
					if !slices.Contains(list[idx].info.Pages, p) {
						list[idx].info.Pages = append(list[idx].info.Pages, p)
					}
				}
				continue
			}
			seen[entry.info.SHA256] = len(list)
		}
		list = append(list, entry)
	}
	if !options.IncludeThumb || len(list) == 0 {
		if !needBytes {
			for i := range list {
				list[i].data = nil
			}
		}
		return list, ctx.Err()
	}
	maxSide := options.ThumbMaxSide
	if maxSide <= 0 {
		maxSide = 180
	}
	buildThumb := func(rCtx context.Context, idx int) error {
		entry := &list[idx]
		data := entry.data
		if !needBytes {
			entry.data = nil
		}
		if len(data) == 0 {
			return rCtx.Err()
		}
		first, dErr := decodeToolImageFirstFrameContext(rCtx, data, entry.info.Format, 96, options.Runtime)
		if dErr != nil {
			if rCtx.Err() != nil {
				return rCtx.Err()
			}
			return nil
		}
		scaled, sErr := resizeImageFitContext(rCtx, first.image, maxSide)
		if sErr != nil {
			if rCtx.Err() != nil {
				return rCtx.Err()
			}
			return nil
		}
		var buf bytes.Buffer
		if eErr := pdfgo.EncodePNG(rCtx, &buf, scaled); eErr != nil {
			if rCtx.Err() != nil {
				return rCtx.Err()
			}
			return nil
		}
		entry.info.ThumbnailPNG = buf.Bytes()
		return nil
	}
	workers := min(conversionWorkers(ctx), 8, len(list))
	if workers <= 1 {
		for i := range list {
			if err := buildThumb(ctx, i); err != nil {
				return nil, err
			}
		}
		return list, ctx.Err()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, min(len(list), workers*2))
	var errMu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := runCtx.Err(); err != nil {
					return
				}
				if err := buildThumb(runCtx, idx); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	for i := range list {
		if runCtx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return list, ctx.Err()
}

// formatExtractImageName 替换命名模板中的{名称}、{序号}与{页码}占位符生成输出文件名
// 入参: pattern 命名模板, stem 基础文件名, seq 1基输出序号, pageNo 1基页码
// 返回: string 生成文件名（不含扩展名）
func formatExtractImageName(pattern, stem string, seq, pageNo int) string {
	replacer := strings.NewReplacer(
		"{名称}", stem,
		"{序号}", fmt.Sprintf("%02d", seq),
		"{页码}", fmt.Sprintf("%02d", pageNo),
	)
	return sanitizeToolFileStem(replacer.Replace(pattern), fmt.Sprintf("%s_%02d", stem, seq))
}

// Write 校验字节上限并写入缓冲，超限时立刻返回errSplitLimitExceeded
// 入参: p 待写入切片
// 返回: int 已写字节数, error 超限或写入错误
func (w *splitLimitWriter) Write(p []byte) (int, error) {
	if w.limit > 0 && int64(w.buf.Len())+int64(len(p)) > w.limit {
		w.exceeded = true
		return 0, errSplitLimitExceeded
	}
	return w.buf.Write(p)
}

// releaseActive 释放当前活跃源持有的渲染器、阅读器与原始字节缓冲
func (l *stitchFrameLoader) releaseActive() {
	if l == nil {
		return
	}
	if l.ofdRenderer != nil {
		_ = l.ofdRenderer.Close()
		l.ofdRenderer = nil
	}
	if l.ofdCleanup != nil {
		l.ofdCleanup()
		l.ofdCleanup = nil
	}
	if l.pdfReader != nil {
		_ = l.pdfReader.Close()
		l.pdfReader = nil
	}
	l.pdfPages = nil
	l.ofdRemap = nil
	l.imgRaw = nil
	l.tiffLayouts = nil
	l.multiFrames = nil
	l.activeIdx = -1
}

// close 关闭帧加载器并释放全部底层资源
func (l *stitchFrameLoader) close() {
	l.releaseActive()
}

// ensureActive 切换并按需初始化目标源项的轻量上下文
// 入参: ctx 取消上下文, itemIdx 源项下标
// 返回: error 打开或取消错误
func (l *stitchFrameLoader) ensureActive(ctx context.Context, itemIdx int) error {
	if l.activeIdx == itemIdx {
		return nil
	}
	l.releaseActive()
	meta := l.sources[itemIdx]
	l.activeIdx = itemIdx
	if meta.isImage {
		data, err := readInputBytesContext(ctx, meta.item.Input)
		if err != nil {
			l.releaseActive()
			return err
		}
		l.imgRaw = data
		if meta.format == FormatTIFF {
			layouts, lErr := baseimage.ReadTIFFLayoutsContext(ctx, bytes.NewReader(data))
			if lErr != nil {
				l.releaseActive()
				return lErr
			}
			l.tiffLayouts = layouts
		}
		return nil
	}
	if meta.format == FormatPDF {
		effRuntime, _, password, _, cleanupOpts, err := resolveToolExecutionOptions(l.options.Runtime, l.options.Compatibility, meta.item.Credentials, l.options.ReaderOptions)
		if err != nil {
			l.releaseActive()
			return err
		}
		defer cleanupOpts()
		pdfOpts := pdfgo.ReaderOptions{MaxStreamBytes: effRuntime.pdfMaxStreamBytes()}
		if len(password) > 0 {
			pdfOpts.Password = slices.Clone(password)
			defer clear(pdfOpts.Password)
			pdfOpts.PasswordUTF8 = meta.item.PasswordUTF8
		}
		rd, err := pdfgo.NewReaderWithOptions(meta.item.Input, meta.item.Input.Size(), pdfOpts)
		if err != nil {
			l.releaseActive()
			return wrapPDFOpenError(err, len(password) > 0)
		}
		needed := l.neededPages[itemIdx]
		needSet := make(map[int]struct{}, len(needed))
		maxPage := -1
		for _, pi := range needed {
			needSet[pi] = struct{}{}
			if pi > maxPage {
				maxPage = pi
			}
		}
		pages := make(map[int]*pdfgo.Page, len(needed))
		if maxPage >= 0 {
			if err := rd.WalkPages(ctx, func(i int, pg *pdfgo.Page) error {
				if _, ok := needSet[i]; ok {
					pages[i] = pg
				}
				if i >= maxPage {
					return errStopToolPDFWalk
				}
				return nil
			}); err != nil && !errors.Is(err, errStopToolPDFWalk) {
				_ = rd.Close()
				l.releaseActive()
				return err
			}
		}
		l.pdfReader = rd
		l.pdfPages = pages
		return nil
	}
	rd, remap, cleanup, err := openToolOFDReader(ctx, meta.item.Input, meta.format, meta.item.DocumentIndex, meta.item.Credentials, meta.item.PasswordUTF8, l.options.Compatibility, l.options.Runtime, l.options.ReaderOptions, l.options.OOXImport, l.options.Backends, l.options.RendererOptions, l.neededPages[itemIdx], false, false, true)
	if err != nil {
		l.releaseActive()
		return err
	}
	renOpts := make([]RendererOption, 0, len(l.options.RendererOptions)+2)
	renOpts = append(renOpts, l.options.RendererOptions...)
	if l.options.Backends != nil {
		renOpts = append(renOpts, WithRenderBackends(*l.options.Backends))
	}
	renOpts = append(renOpts, WithDPI(l.dpi))
	l.ofdCleanup = cleanup
	l.ofdRemap = remap
	l.ofdRenderer = NewRenderer(rd, renOpts...)
	return nil
}

// loadFrame 按需加载并旋转拼图单帧图像，用毕由调用方即时丢弃避免多份像素驻留
// 入参: ctx 取消上下文, ref 帧引用
// 返回: image.Image 已按角度旋转的像素图像, error 解码、渲染或取消错误
func (l *stitchFrameLoader) loadFrame(ctx context.Context, ref stitchFrameRef) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := l.ensureActive(ctx, ref.itemIdx); err != nil {
		return nil, err
	}
	meta := l.sources[ref.itemIdx]
	var img image.Image
	if meta.isImage {
		switch meta.format {
		case FormatTIFF:
			if ref.pageIdx < 0 || ref.pageIdx >= len(l.tiffLayouts) {
				return nil, fmt.Errorf("TIFF page %d out of range", ref.pageIdx+1)
			}
			decoded, err := baseimage.DecodeTIFF(ctx, l.imgRaw, l.tiffLayouts[ref.pageIdx])
			if err != nil {
				return nil, err
			}
			pixels, err := baseimage.PixelDataContext(ctx, decoded)
			if err != nil {
				return nil, err
			}
			img = pixels
		case FormatJB2, FormatJXR, FormatJXL:
			if ref.pageIdx == 0 && len(l.neededPages[ref.itemIdx]) == 1 && l.multiFrames == nil {
				first, err := decodeToolImageFirstFrameContext(ctx, l.imgRaw, meta.format, l.dpi, l.options.Runtime)
				if err != nil {
					return nil, err
				}
				img = first.image
			} else {
				if l.multiFrames == nil {
					frames, err := decodeToolImagePagesContext(ctx, l.imgRaw, meta.format, l.dpi, l.options.Runtime)
					if err != nil {
						return nil, err
					}
					l.multiFrames = frames
				}
				if ref.pageIdx < 0 || ref.pageIdx >= len(l.multiFrames) {
					return nil, fmt.Errorf("image page %d out of range", ref.pageIdx+1)
				}
				img = l.multiFrames[ref.pageIdx].image
			}
		default:
			frames, err := decodeToolImagePagesContext(ctx, l.imgRaw, meta.format, l.dpi, l.options.Runtime)
			if err != nil {
				return nil, err
			}
			if ref.pageIdx < 0 || ref.pageIdx >= len(frames) {
				return nil, fmt.Errorf("image page %d out of range", ref.pageIdx+1)
			}
			img = frames[ref.pageIdx].image
		}
	} else if meta.format == FormatPDF {
		pg := l.pdfPages[ref.pageIdx]
		if pg == nil {
			return nil, fmt.Errorf("page index %d out of range", ref.pageIdx)
		}
		rendered, err := l.pdfReader.RenderPageImage(ctx, pg, pdfgo.RenderOptions{DPI: l.dpi})
		if err != nil {
			return nil, err
		}
		img = rendered
	} else {
		targetPage := ref.pageIdx
		if l.ofdRemap != nil {
			if local, ok := l.ofdRemap[ref.pageIdx]; ok {
				targetPage = local
			}
		}
		rendered, err := l.ofdRenderer.RenderPageToImageContext(ctx, targetPage)
		if err != nil {
			return nil, err
		}
		img = rendered
	}
	return rotateImagePixelsContext(ctx, img, ref.rotate)
}

// tryLoadReusableRawBytes 对未旋转未裁剪的单页原图尝试直接复用原编码字节以跳过解码与PNG重编码
// 入参: ctx 取消上下文, ref 帧引用
// 返回: []byte 可直接写入OFD的原编码字节, bool 是否可复用, error 取消错误
func (l *stitchFrameLoader) tryLoadReusableRawBytes(ctx context.Context, ref stitchFrameRef) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	meta := l.sources[ref.itemIdx]
	if !meta.isImage || ref.rotate != 0 || meta.pages != 1 {
		return nil, false, nil
	}
	switch meta.format {
	case FormatJPG, FormatPNG, FormatJB2, FormatJXL:
	default:
		return nil, false, nil
	}
	if err := l.ensureActive(ctx, ref.itemIdx); err != nil {
		return nil, false, err
	}
	raw := l.imgRaw
	if len(raw) == 0 {
		return nil, false, nil
	}
	switch meta.format {
	case FormatJPG:
		pInfo, mErr := baseimage.PageMetadataContext(ctx, raw, "jpeg", l.dpi)
		if mErr != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if mErr != nil || pInfo.Orientation > 1 {
			return nil, false, nil
		}
		if needNorm, _ := ooxJPEGNormalizeInfo(ctx, raw); !needNorm && validateImageStructure(ctx, raw, "jpeg") == nil {
			return raw, true, nil
		}
	case FormatPNG:
		if !pngHasCICP(raw) && validateImageStructure(ctx, raw, "png") == nil {
			return raw, true, nil
		}
	case FormatJB2:
		if validateImageStructure(ctx, raw, "jbig2") == nil {
			return raw, true, nil
		}
	case FormatJXL:
		jxlInfo, jErr := baseimage.DecodeJXLInfoContext(ctx, raw)
		if jErr != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, nil
		}
		if jxlInfo.HaveAnimation || jxlInfo.Orientation > jxlgo.OrientationIdentity {
			return nil, false, nil
		}
		var jpgBuf bytes.Buffer
		if rErr := baseimage.ReconstructJPEGFromJXLContext(ctx, &jpgBuf, raw); rErr == nil {
			cand := jpgBuf.Bytes()
			if needNorm, _ := ooxJPEGNormalizeInfo(ctx, cand); !needNorm && validateImageStructure(ctx, cand, "jpeg") == nil {
				return cand, true, nil
			}
		} else if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
	}
	return nil, false, ctx.Err()
}

// mapPageIndex 将源文档原始零基页码转换为中转OFD的局部零基页码
// 入参: orig 源文档原始零基页码
// 返回: int 中转OFD内的零基页码
func (s *preparedMergeSource) mapPageIndex(orig int) int {
	if s != nil && s.pageRemap != nil {
		if local, ok := s.pageRemap[orig]; ok {
			return local
		}
	}
	return orig
}

// close 释放合并来源持有的中间OFD渲染器、阅读器与只读输入句柄
func (s *preparedMergeSource) close() {
	if s == nil {
		return
	}
	if s.ofdRenderer != nil {
		_ = s.ofdRenderer.Close()
		s.ofdRenderer = nil
	}
	if s.ofdReader != nil {
		_ = s.ofdReader.Close()
		s.ofdReader = nil
	}
	if s.ofdInput != nil {
		_ = s.ofdInput.Close()
		s.ofdInput = nil
	}
}

// ensureOFDReader 惰性打开并复用合并来源的中间OFD阅读器
// 入参: ctx 取消上下文, runtime 运行时, compat 兼容选项
// 返回: *Reader 只读阅读器, error 打开或取消错误
func (s *preparedMergeSource) ensureOFDReader(ctx context.Context, runtime *Runtime, compat CompatibilityOptions) (*Reader, error) {
	if s.ofdReader != nil {
		return s.ofdReader, nil
	}
	in, err := toolBytesInput(s.ofdBytes)
	if err != nil {
		return nil, err
	}
	rd, err := NewReaderContext(ctx, in, WithRuntime(runtime), WithCompatibility(compat))
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	s.ofdInput = in
	s.ofdReader = rd
	return rd, nil
}

// ensureOFDRenderer 惰性创建并复用合并来源的中间OFD渲染器
// 入参: ctx 取消上下文, runtime 运行时, compat 兼容选项, dpi 渲染DPI, backends 可选渲染后端, rendererOpts 附加渲染器选项
// 返回: *Renderer 渲染器, error 打开或取消错误
func (s *preparedMergeSource) ensureOFDRenderer(ctx context.Context, runtime *Runtime, compat CompatibilityOptions, dpi float64, backends *RenderBackends, rendererOpts []RendererOption) (*Renderer, error) {
	if s.ofdRenderer != nil {
		return s.ofdRenderer, nil
	}
	rd, err := s.ensureOFDReader(ctx, runtime, compat)
	if err != nil {
		return nil, err
	}
	renOpts := make([]RendererOption, 0, len(rendererOpts)+2)
	renOpts = append(renOpts, rendererOpts...)
	if backends != nil {
		renOpts = append(renOpts, WithRenderBackends(*backends))
	}
	renOpts = append(renOpts, WithDPI(dpi))
	s.ofdRenderer = NewRenderer(rd, renOpts...)
	return s.ofdRenderer, nil
}
