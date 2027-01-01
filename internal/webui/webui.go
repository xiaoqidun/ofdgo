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

//go:build !wasm || js

package webui

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"os"
	"path"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/xiaoqidun/ofdgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
)

// batchFontCacheLimit 限制跨会话共享只读批量字体文件系统的缓存上限
const batchFontCacheLimit = 4

// maxPooledSVGBuffer 限制放回对象池的SVG输出缓冲容量上限，防止单页巨图常驻内存
const maxPooledSVGBuffer = 4 << 20

// largeDocLazyPageThreshold 定义触发首屏稀疏摘要与按需打开动作探测的页数门槛
const largeDocLazyPageThreshold = 64

// largeDocLazyPageSizeThreshold 定义大文档首屏跳过全量页头尺寸读取的页数门槛
const largeDocLazyPageSizeThreshold = 128

// largeDocEagerPageCount 定义超大文档首屏摘要精确预读尺寸的首页数量
const largeDocEagerPageCount = 64

// largeDocCompactPageIDThreshold 定义超大页数摘要启用紧凑页ID编码的页数门槛
const largeDocCompactPageIDThreshold = 2000

// largeDocMaxPageIDExceptions 定义省略全量PageIDs时允许并入PageOverrides的例外页上限
const largeDocMaxPageIDExceptions = 64

// 浏览器分块随机读取的LRU缓存块大小与槽位数量
const (
	browserReaderChunkSize = 256 << 10
	browserReaderSlotCount = 16
)

// wasmRawResultMinBytes 定义WASM接口结果转为Uint8Array零拷贝传输的最小字节阈值
const wasmRawResultMinBytes = 32 << 10

// 编辑器内部排版标引标识，用于区分文档外部自定义标引
const (
	webuiRichTextTagType       = "OFDGo.RichText"
	webuiRichTextNamespace     = "https://ofdgo.aite.me/ns/rich-text/1"
	webuiTextTagType           = "OFDGo.Text"
	webuiTextNamespace         = "https://ofdgo.aite.me/ns/text/1"
	webuiTableTagType          = "OFDGo.Table"
	webuiTableNamespace        = "https://ofdgo.aite.me/ns/table/1"
	webuiHeaderFooterTagType   = "OFDGo.HeaderFooter"
	webuiHeaderFooterNamespace = "https://ofdgo.aite.me/ns/header-footer/1"
	webuiBarcodeTagType        = "OFDGo.Barcode"
	webuiBarcodeNamespace      = "https://ofdgo.aite.me/ns/barcode/1"
)

// pageCapabilityValidBit 标记页面能力缓存条目已精确计算
const pageCapabilityValidBit uint = 1 << 31

// sparsePageCapabilityThreshold 定义启用稀疏PageCapabilities协议的页数阈值
const sparsePageCapabilityThreshold = 256

// dirtyPatchMaxObjects 定义局部编辑允许输出脏对象SVG补丁的顶层对象数上限
const dirtyPatchMaxObjects = 8

// maxSafeJSInteger 表示JavaScript安全整数范围上限
const maxSafeJSInteger = 9007199254740991

// ooxInspectCacheMaxWorkbookBytes 限制会话内复用已解析XLSX工作簿缓存的源文件体积上限
const ooxInspectCacheMaxWorkbookBytes = 8 << 20

// Office离线吊销单条证据评估结论枚举
const (
	ooxRevocationNotApplicable ooxRevocationOutcome = iota
	ooxRevocationGood
	ooxRevocationRevoked
	ooxRevocationError
)

// emptyBatchFontFS 表示无自定义字体时复用的空只读字体文件系统
var emptyBatchFontFS = ofdgo.NewFontFS(nil)

// sharedBatchFonts 跨会话共享只读批量字体文件系统，按内容摘要和批次键索引
var sharedBatchFonts = &batchFontCache{
	byHash: make(map[[32]byte]*ofdgo.FontFS),
	byKey:  make(map[string]*ofdgo.FontFS),
	keys:   make(map[string][32]byte),
	refs:   make(map[[32]byte]int),
	owners: make(map[string]map[*businessEngine]struct{}),
}

// svgBufferPool 复用页面矢量渲染输出缓冲，减少大页SVG渲染期间的反复堆扩容
var svgBufferPool = sync.Pool{
	New: func() any {
		buf := new(bytes.Buffer)
		buf.Grow(32 << 10)
		return buf
	},
}

// typeHasFloatCache 缓存反射类型树是否包含浮点字段，供sanitizeJSONFloats零反射跳过纯整型与字符串结构
var typeHasFloatCache sync.Map

// pendingImportSigMu与pendingImportSigs暂存已完成导入器的外部数字签名摘要，供会话接管后立即释放
var (
	pendingImportSigMu sync.Mutex
	pendingImportSigs  = make(map[*ofdgo.Importer][]ofdgo.ImportedSignature)
)

// toolOnFileInvoker 保存拼拆工具流式单文件回调分派器，WASM构建自动注入Promise背压实现
var toolOnFileInvoker = invokeToolOnFileDefault

// ooxRevocationOutcome 表示单条Office离线吊销证据的评估结果分类
type ooxRevocationOutcome uint8

// openOptions 打开OFD文档选项
type openOptions struct {
	Fonts             []ofdgo.FontFile
	RenderAnnotations bool
	ReaderOptions     []ofdgo.ReaderOption
	RendererOptions   []ofdgo.RendererOption
}

// appliedFontEntry 保存单份已注入外部字体的内容摘要与字体家族名称列表
type appliedFontEntry struct {
	digest   [32]byte
	families []string
}

// session WebUI文档会话
type session struct {
	Reader                 *ofdgo.Reader
	Renderer               *ofdgo.Renderer
	backendRenderers       map[string]*ofdgo.Renderer
	ctx                    context.Context
	source                 *session
	input                  *ofdgo.Input
	sourceInput            *ofdgo.Input
	sourceFormat           string
	sourceFontNames        []string
	sourceSkipHiddenSlides bool
	sourceOOXImport        ofdgo.OOXImportOptions
	sourceEncryptedCert    bool
	sourceCertReencrypt    bool
	editorEncryptionSet    bool
	importedSignatures     []ofdgo.ImportedSignature
	xlsxSheets             []xlsxSheetSummary
	ooxInspectCache        *ooxInspectCache
	xlsxPagedPrint         *xlsxPagedPrintCache
	fontFS                 *ofdgo.FontFS
	sourceFontFS           *ofdgo.FontFS
	fontGen                uint64
	appliedFontMu          sync.Mutex
	appliedFonts           map[string]appliedFontEntry
	backend                string
	doc                    *ofdgo.Document
	pageCache              *sharedPageCache
	pageMetaMu             *sync.RWMutex
	boxCache               []pageBoxInfo
	pageCapCache           []uint
	openActionCache        []int8
	openTemplatesLoaded    bool
	openTemplates          map[string]bool
	textCache              *ofdgo.PageTextCache
	svgFontMu              sync.Mutex
	svgFonts               map[string][]byte
	svgFontOrder           []string
	svgFontBytes           int64
	svgFontBudget          int64
	cacheShrunk            atomic.Bool
	fontScan               *ofdgo.FontInfoScanner
	fontScanMu             *sync.Mutex
	fontScanStateMu        sync.Mutex
	fontScanWorker         *session
	fontScanGen            uint64
	fontInfos              []ofdgo.FontInfo
	fontsRead              bool
	fontAnnotations        bool
	signatures             []signatureInfo
	signatureError         error
	signaturesRead         bool
	ofdProtected           bool
	ofdProtectedRead       bool
	editing                bool
	editor                 *ofdgo.Editor
	ownedEditor            *ofdgo.Editor
	editorSyncedMu         sync.Mutex
	editorSyncedPages      map[int]bool
	summaryChanges         *ofdgo.EditorChanges
	detailsUnchanged       bool
	revision               uint64
	baseRevision           uint64
	editSeq                *atomic.Uint64
	editRevision           atomic.Uint64
	sourceSyncGen          atomic.Uint64
	renderEpoch            uint64
	imageURLPrefix         string
	knownResource          func(name string) bool
	readOnlyResources      bool
	editorObjCache         *editorObjectCache
	closeMu                sync.Mutex
	extraRefs              int
	closePending           bool
	closed                 bool
}

// editorDrawDigestKey 按图层与对象绘制参数标识定位同一修订版内的参数摘要缓存
type editorDrawDigestKey struct {
	layerDrawParam string
	objDrawParam   string
}

// editorDrawDigestEntry 保存同一修订版内已计算的绘制参数摘要及有效标志
type editorDrawDigestEntry struct {
	digest [32]byte
	ok     bool
}

// editorPageObjectsSnapshot 保存单页编辑态在指定修订版与注解开关下的完整对象快照
type editorPageObjectsSnapshot struct {
	revision          uint64
	renderAnnotations bool
	pageBox           ofdgo.Box
	pageResDigest     [32]byte
	objects           []any
	bytes             int64
}

// editorObjectCache 并发安全地按字节预算LRU策略缓存编辑态近期渲染页的几何快照、摘要与模板图元
type editorObjectCache struct {
	mu             sync.Mutex
	maxBytes       int64
	totalBytes     int64
	pages          map[int]*editorPageObjectCache
	snapshots      map[int]*editorPageObjectsSnapshot
	order          []int
	tplRevision    uint64
	tplRevisionSet bool
	docResComputed bool
	docResDigest   [32]byte
	drawDigests    map[editorDrawDigestKey]editorDrawDigestEntry
	templates      map[string][]ofdgo.CompositeMember
	tplFonts       map[string]map[string]string
}

// editorPageObjectCache 缓存单页编辑态中未变图形、图片和复合对象的几何与轮廓计算结果
type editorPageObjectCache struct {
	pageBox       ofdgo.Box
	pageResDigest [32]byte
	entries       map[string]editorCachedGeometry
	bytes         int64
}

// editorCachedGeometry 保存单个图形、图片或复合对象的几何快照及生效绘制参数摘要
type editorCachedGeometry struct {
	object         ofdgo.GraphicObject
	layerDrawParam string
	drawDigest     [32]byte
	hasDocRes      bool
	docResDigest   [32]byte
	box            ofdgo.Box
	contours       []ofdgo.ObjectContour
	outline        string
	hasOutline     bool
	frameBox       ofdgo.Box
	frameMatrix    ofdgo.Matrix
	hasFrame       bool
	frameCached    bool
}

// documentMeta 文档描述，供信息展示与包内文档管理共用
type documentMeta struct {
	DocID          string             `json:"docId"`
	Title          string             `json:"title"`
	Author         string             `json:"author"`
	Subject        string             `json:"subject"`
	Abstract       string             `json:"abstract"`
	CreationDate   string             `json:"creationDate"`
	ModDate        string             `json:"modDate"`
	DocUsage       string             `json:"docUsage"`
	Cover          string             `json:"cover"`
	Keywords       []string           `json:"keywords,omitempty"`
	Creator        string             `json:"creator"`
	CreatorVersion string             `json:"creatorVersion"`
	CustomData     []ofdgo.CustomData `json:"customData,omitempty"`
}

// xlsxSheetSummary 描述XLSX工作簿中单个工作表的零基索引、页码映射与可见状态，供前端快捷跳转与AI工具使用
type xlsxSheetSummary struct {
	Name          string `json:"name"`
	Index         int    `json:"index"`
	StartPage     int    `json:"startPage"`
	PageCount     int    `json:"pageCount"`
	Hidden        bool   `json:"hidden,omitempty"`
	authoritative bool
}

// ooxInspectCache 缓存当前未编辑Office源文档的只读检查静态元数据，避免重复解压解析OPC包
type ooxInspectCache struct {
	mu           sync.Mutex
	baseLoaded   bool
	baseInfo     map[string]any
	xlsxSheets   []map[string]any
	xlsxWorkbook *ooxgo.Workbook
	docxLoaded   bool
	docxData     map[string]any
	pptxLoaded   bool
	pptxData     map[string]any
	pptxSlides   []map[string]any
}

// documentInfo 文档信息
type documentInfo struct {
	documentMeta
	DocumentIndex         int                       `json:"documentIndex"`
	DocumentVersion       string                    `json:"documentVersion"`
	VersionCount          int                       `json:"versionCount"`
	Documents             []documentEntry           `json:"documents,omitempty"`
	Encryption            encryptionInfo            `json:"encryption"`
	Format                string                    `json:"format,omitempty"`
	Version               string                    `json:"version"`
	DocType               string                    `json:"docType"`
	PageCount             int                       `json:"pageCount"`
	FontCount             int                       `json:"fontCount"`
	SignatureCount        int                       `json:"signatureCount"`
	OFDSignatureProtected bool                      `json:"ofdSignatureProtected"`
	SignatureError        string                    `json:"signatureError,omitempty"`
	AttachmentError       string                    `json:"attachmentError,omitempty"`
	Attachments           []attachmentInfo          `json:"attachments,omitempty"`
	Fonts                 []ofdgo.FontInfo          `json:"fonts"`
	Signatures            []signatureInfo           `json:"signatures"`
	ImportedSignatures    []ofdgo.ImportedSignature `json:"importedSignatures,omitempty"`
	XLSXSheets            []xlsxSheetSummary        `json:"xlsxSheets,omitempty"`
	Pages                 []pageInfo                `json:"pages"`
	PageIDs               []string                  `json:"pageIds,omitempty"`
	PageIDRange           *pageIDRange              `json:"pageIdRange,omitempty"`
	HasOpenAction         bool                      `json:"hasOpenAction"`
	HasInvoiceCandidates  bool                      `json:"hasInvoiceCandidates"`
	HasAnnotations        bool                      `json:"hasAnnotations"`
	DefaultPageSize       *pageSize                 `json:"defaultPageSize,omitempty"`
	PageOverrides         []pageInfo                `json:"pageOverrides,omitempty"`
	Outlines              []ofdgo.OutlineInfo       `json:"outlines,omitempty"`
	Structures            []ofdgo.Structure         `json:"structures,omitempty"`
	StructureError        string                    `json:"structureError,omitempty"`
	Permissions           permissionsInfo           `json:"permissions"`
	VPreferences          *ofdgo.VPreferences       `json:"vPreferences,omitempty"`
	DetailsPending        bool                      `json:"detailsPending,omitempty"`
	UpdatedFonts          []string                  `json:"updatedFonts,omitempty"`
	EditVersion           uint64                    `json:"editVersion,omitempty"`
	MatchedNativeFonts    any                       `json:"matchedNativeFonts,omitempty"`
}

// permissionsInfo 文档权限声明及是否显式存在Permissions节点
type permissionsInfo struct {
	Declared    bool               `json:"declared"`
	Edit        bool               `json:"edit"`
	Annot       bool               `json:"annot"`
	Export      bool               `json:"export"`
	Signature   bool               `json:"signature"`
	Watermark   bool               `json:"watermark"`
	PrintScreen bool               `json:"printScreen"`
	Print       bool               `json:"print"`
	Copies      int                `json:"copies"`
	ValidPeriod *ofdgo.ValidPeriod `json:"validPeriod,omitempty"`
}

// versionEntry 版本管理列表中的入口，空ID表示主文档
type versionEntry struct {
	ID      string `json:"id"`
	Index   int32  `json:"index"`
	Name    string `json:"name"`
	Default bool   `json:"default"`
}

// documentEntry 包内文档入口，管理列表按需补充元数据和页数
type documentEntry struct {
	documentMeta
	Index     int    `json:"index"`
	Root      string `json:"root"`
	ID        string `json:"id"`
	PageCount *int   `json:"pageCount,omitempty"`
}

// documentDetails 不含页面数组的文档补充信息
type documentDetails struct {
	Structures            []ofdgo.Structure         `json:"structures,omitempty"`
	StructureError        string                    `json:"structureError,omitempty"`
	Permissions           permissionsInfo           `json:"permissions"`
	VPreferences          *ofdgo.VPreferences       `json:"vPreferences,omitempty"`
	FontCount             int                       `json:"fontCount"`
	SignatureCount        int                       `json:"signatureCount"`
	OFDSignatureProtected bool                      `json:"ofdSignatureProtected"`
	SignatureError        string                    `json:"signatureError,omitempty"`
	AttachmentError       string                    `json:"attachmentError,omitempty"`
	Attachments           []attachmentInfo          `json:"attachments,omitempty"`
	Fonts                 []ofdgo.FontInfo          `json:"fonts"`
	Signatures            []signatureInfo           `json:"signatures"`
	ImportedSignatures    []ofdgo.ImportedSignature `json:"importedSignatures,omitempty"`
	XLSXSheets            []xlsxSheetSummary        `json:"xlsxSheets,omitempty"`
	EditVersion           uint64                    `json:"editVersion,omitempty"`
}

// attachmentInfo 附件信息，Size单位为KB
type attachmentInfo struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Format   string   `json:"format,omitempty"`
	Size     *float64 `json:"size,omitempty"`
	FileName string   `json:"fileName"`
	Visible  bool     `json:"visible"`
}

// pageSize 页面默认尺寸
type pageSize struct {
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// pageIDRange 表示等差递增页面ID序列的紧凑描述，第i页ID为Start+i*Step的十进制字符串
type pageIDRange struct {
	Start int64 `json:"start"`
	Step  int64 `json:"step"`
}

// pageInfo 页面信息
type pageInfo struct {
	Index         int     `json:"index"`
	ID            string  `json:"id"`
	Width         float64 `json:"width"`
	Height        float64 `json:"height"`
	HasOpenAction bool    `json:"hasOpenAction,omitempty"`
}

// pageSVG 页面SVG结果
type pageSVG struct {
	Index         int                 `json:"index"`
	Number        int                 `json:"number"`
	ID            string              `json:"id"`
	Width         float64             `json:"width"`
	Height        float64             `json:"height"`
	SVG           string              `json:"svg"`
	SVGBytes      []byte              `json:"-"`
	BitmapMode    bool                `json:"bitmapMode,omitempty"`
	BitmapMIME    string              `json:"bitmapMime,omitempty"`
	BitmapWidth   int                 `json:"bitmapWidth,omitempty"`
	BitmapHeight  int                 `json:"bitmapHeight,omitempty"`
	BitmapBytes   []byte              `json:"-"`
	TrustedSVG    bool                `json:"trustedSvg,omitempty"`
	SVGPrefixSafe bool                `json:"svgPrefixSafe,omitempty"`
	HasOpenAction *bool               `json:"hasOpenAction,omitempty"`
	Links         []ofdgo.PageLink    `json:"-"`
	Fonts         []ofdgo.SVGFont     `json:"-"`
	Images        []ofdgo.SVGImage    `json:"-"`
	UsedFonts     []string            `json:"usedFonts"`
	Annotations   []annotationPreview `json:"annotations,omitempty"`
}

// DirectRenderFont 描述强类型直通页面渲染结果中的字体资源
type DirectRenderFont struct {
	Name    string
	Weight  int
	Style   string
	Data    []byte
	HasData bool
}

// DirectRenderImage 描述强类型直通页面渲染结果中的图像资源
type DirectRenderImage struct {
	Name  string
	MIME  string
	Bytes []byte
}

// DirectRenderPageResult 描述NativeEngine.RenderPageDirect返回的强类型页面渲染结果
type DirectRenderPageResult struct {
	OK              bool
	Error           string
	Code            string
	ReasonCode      string
	Canceled        bool
	Index           int
	Number          int
	ID              string
	Width           float64
	Height          float64
	PreviewOnly     bool
	BitmapMode      bool
	BitmapMIME      string
	BitmapWidth     int
	BitmapHeight    int
	BitmapBytes     []byte
	DetachedBlobs   bool
	TrustedSVG      bool
	SVGPrefixSafe   bool
	TextDeferred    bool
	ObjectsDeferred bool
	HasOpenAction   *bool
	SVGBytes        []byte
	TextJSON        []byte
	AnnotationsJSON []byte
	Links           []any
	Objects         []any
	Fonts           []DirectRenderFont
	Images          []DirectRenderImage
	UsedFonts       []string `json:"usedFonts"`
}

// renderPreviewHooks 封装原生直通的资源前缀、权威判存、位图直出与只读零克隆选项
type renderPreviewHooks struct {
	imageURLPrefix    string
	knownResource     func(name string) bool
	readOnlyResources bool
	rawBitmap         bool
}

// memoryStats 保存Go运行时堆活跃与系统内存指标
type memoryStats struct {
	HeapInuse uint64 `json:"heapInuse"`
	HeapAlloc uint64 `json:"heapAlloc"`
	HeapSys   uint64 `json:"heapSys"`
	Sys       uint64 `json:"sys"`
}

// annotationPreview 注解预览信息及页面坐标中的交互范围
type annotationPreview struct {
	ofdgo.AnnotationInfo
	Bounds   ofdgo.Box             `json:"bounds"`
	Contours []ofdgo.ObjectContour `json:"contours,omitempty"`
}

// signatureInfo 签名验证信息
type signatureInfo struct {
	DocIndex             int                         `json:"docIndex"`
	VersionID            string                      `json:"versionId,omitempty"`
	DocRoot              string                      `json:"docRoot,omitempty"`
	ID                   string                      `json:"id"`
	Type                 string                      `json:"type"`
	Status               string                      `json:"status"`
	IntegrityValid       bool                        `json:"integrityValid"`
	TrustedValid         bool                        `json:"trustedValid"`
	Error                string                      `json:"error,omitempty"`
	Signer               string                      `json:"signer,omitempty"`
	SignatureDateTime    string                      `json:"signatureDateTime,omitempty"`
	SealName             string                      `json:"sealName,omitempty"`
	Provider             string                      `json:"provider,omitempty"`
	Company              string                      `json:"company,omitempty"`
	SealType             string                      `json:"sealType,omitempty"`
	SealID               string                      `json:"sealId,omitempty"`
	SealVendor           string                      `json:"sealVendor,omitempty"`
	SealVersion          int                         `json:"sealVersion,omitempty"`
	SealCreateTime       string                      `json:"sealCreateTime,omitempty"`
	SealValidStart       string                      `json:"sealValidStart,omitempty"`
	SealValidEnd         string                      `json:"sealValidEnd,omitempty"`
	Version              string                      `json:"version,omitempty"`
	SignSubject          string                      `json:"signSubject,omitempty"`
	SignIssuer           string                      `json:"signIssuer,omitempty"`
	SignSerial           string                      `json:"signSerial,omitempty"`
	SignNotBefore        string                      `json:"signNotBefore,omitempty"`
	SignNotAfter         string                      `json:"signNotAfter,omitempty"`
	SealSubject          string                      `json:"sealSubject,omitempty"`
	SealNotBefore        string                      `json:"sealNotBefore,omitempty"`
	SealNotAfter         string                      `json:"sealNotAfter,omitempty"`
	SignatureMethod      string                      `json:"signatureMethod,omitempty"`
	DigestMethod         string                      `json:"digestMethod,omitempty"`
	DigestOK             bool                        `json:"digestOK"`
	ReferenceCount       int                         `json:"referenceCount"`
	ReferenceChecked     int                         `json:"referenceChecked"`
	ReferencePassed      int                         `json:"referencePassed"`
	FailedReferences     []signatureReferenceFailure `json:"failedReferences,omitempty"`
	Stamps               []signatureStampInfo        `json:"stamps,omitempty"`
	DataHashChecked      bool                        `json:"dataHashChecked"`
	DataHashOK           bool                        `json:"dataHashOK"`
	SignedValueChecked   bool                        `json:"signedValueChecked"`
	SignedValueOK        bool                        `json:"signedValueOK"`
	CertChecked          bool                        `json:"certChecked"`
	CertOK               bool                        `json:"certOK"`
	CertTimeChecked      bool                        `json:"certTimeChecked,omitempty"`
	CertTimeOK           bool                        `json:"certTimeOK,omitempty"`
	CertTrustChecked     bool                        `json:"certTrustChecked,omitempty"`
	CertTrustOK          bool                        `json:"certTrustOK,omitempty"`
	CertTrustError       string                      `json:"certTrustError,omitempty"`
	SignatureTimeChecked bool                        `json:"signatureTimeChecked,omitempty"`
	SignatureTimeOK      bool                        `json:"signatureTimeOK,omitempty"`
	SealChecked          bool                        `json:"sealChecked"`
	SealOK               bool                        `json:"sealOK"`
	SealMatchChecked     bool                        `json:"sealMatchChecked"`
	SealMatchOK          bool                        `json:"sealMatchOK"`
	SealTimeChecked      bool                        `json:"sealTimeChecked,omitempty"`
	SealTimeOK           bool                        `json:"sealTimeOK,omitempty"`
	SealCertTimeChecked  bool                        `json:"sealCertTimeChecked,omitempty"`
	SealCertTimeOK       bool                        `json:"sealCertTimeOK,omitempty"`
	CoverageChecked      bool                        `json:"coverageChecked"`
	CoverageOK           bool                        `json:"coverageOK"`
	CoverageError        string                      `json:"coverageError,omitempty"`
	CoveredFiles         []string                    `json:"coveredFiles,omitempty"`
	UncoveredFiles       []string                    `json:"uncoveredFiles,omitempty"`
	PolicyChecked        bool                        `json:"policyChecked"`
	PolicyOK             bool                        `json:"policyOK"`
	PolicyError          string                      `json:"policyError,omitempty"`
	TimestampChecked     bool                        `json:"timestampChecked"`
	TimestampOK          bool                        `json:"timestampOK"`
	Timestamps           []timestampInfo             `json:"timestamps,omitempty"`
	RevocationChecked    bool                        `json:"revocationChecked"`
	RevocationOK         bool                        `json:"revocationOK"`
	Revocations          []revocationInfo            `json:"revocations,omitempty"`
}

// signatureReferenceFailure 签名保护文件异常明细
type signatureReferenceFailure struct {
	Path  string `json:"path"`
	Error string `json:"error,omitempty"`
}

// timestampInfo 独立展示时间戳绑定、签名、信任和证书时效
type timestampInfo struct {
	Time               string `json:"time,omitempty"`
	Signer             string `json:"signer,omitempty"`
	PolicyOID          string `json:"policyOID,omitempty"`
	SerialNumber       string `json:"serialNumber,omitempty"`
	Valid              bool   `json:"valid"`
	BindingChecked     bool   `json:"bindingChecked"`
	BindingOK          bool   `json:"bindingOK"`
	SignedValueChecked bool   `json:"signedValueChecked"`
	SignedValueOK      bool   `json:"signedValueOK"`
	CertTrustChecked   bool   `json:"certTrustChecked"`
	CertTrustOK        bool   `json:"certTrustOK"`
	CertTimeChecked    bool   `json:"certTimeChecked"`
	CertTimeOK         bool   `json:"certTimeOK"`
	Error              string `json:"error,omitempty"`
}

// revocationInfo 仅表示签者或制章证书的离线撤销状态
type revocationInfo struct {
	Subject    string `json:"subject,omitempty"`
	Source     string `json:"source,omitempty"`
	Status     string `json:"status"`
	Checked    bool   `json:"checked"`
	OK         bool   `json:"ok"`
	ThisUpdate string `json:"thisUpdate,omitempty"`
	NextUpdate string `json:"nextUpdate,omitempty"`
	RevokedAt  string `json:"revokedAt,omitempty"`
	Error      string `json:"error,omitempty"`
}

// signatureStampInfo 签名外观信息
type signatureStampInfo struct {
	ID       string  `json:"id,omitempty"`
	Page     int     `json:"page,omitempty"`
	PageID   string  `json:"pageId,omitempty"`
	Boundary string  `json:"boundary,omitempty"`
	X        float64 `json:"x,omitempty"`
	Y        float64 `json:"y,omitempty"`
	Width    float64 `json:"width,omitempty"`
	Height   float64 `json:"height,omitempty"`
}

// encryptionInfo 仅向界面传递非敏感加密状态
type encryptionInfo struct {
	Encrypted           bool     `json:"encrypted"`
	Method              string   `json:"method,omitempty"`
	Methods             []string `json:"methods,omitempty"`
	Users               []string `json:"users,omitempty"`
	Layers              int      `json:"layers,omitempty"`
	PolicyRequired      bool     `json:"policyRequired,omitempty"`
	SourceCertOnly      bool     `json:"sourceCertOnly,omitempty"`
	SourceCertReencrypt bool     `json:"sourceCertReencrypt,omitempty"`
}

// pageTextPayload 精简后的页面文字传输载荷，省略前端不消费的逐字区域
type pageTextPayload struct {
	Runs []pageTextRun `json:"runs"`
}

// pageTextRun 精简后的文本行传输载荷
type pageTextRun struct {
	ID    string           `json:"id"`
	Text  string           `json:"text"`
	Spans []ofdgo.TextSpan `json:"spans"`
}

// exportOptions 保存单次导出解析出的扩展编码参数与输出口令配置
type exportOptions struct {
	jpegQuality         int
	minQuality          int
	maxSide             int
	maxBytes            int
	allowJpegFallback   bool
	fallbackRasterDPI   float64
	skipHiddenSlides    bool
	hasSkipHiddenSlides bool
	ooxImport           ofdgo.OOXImportOptions
	hasOOXImport        bool
	ooxExport           ofdgo.OOXExportOptions
	hasOOXExport        bool
	htmlOpts            ofdgo.HTMLOptions
	contentMode         ofdgo.ContentMode
	dpi                 float64
	outputPassword      []byte
	sourcePassword      []byte
	sourceDecrypter     crypto.Decrypter
	sourceCertificate   []byte
	keepPassword        bool
	hasKeepPassword     bool
}

// snapshotRenderConfig 保存快照创建瞬间的只读渲染配置，供异步纯图快照保存复用字体、后端与批注选项
type snapshotRenderConfig struct {
	fontDirs          []string
	fontFS            []fs.FS
	backends          ofdgo.RenderBackends
	compatibility     ofdgo.CompatibilityOptions
	renderAnnotations bool
	hasConfig         bool
}

// zipPageTextSplitter 流式拆分RenderToZIPContext产出的多页TXT条目，复用单解压器与单输出缓冲避免整包常驻内存
type zipPageTextSplitter struct {
	start       int
	texts       []string
	buf         bytes.Buffer
	outBuf      bytes.Buffer
	flateReader io.ReadCloser
	fallback    bool
	done        bool
}

// pageBoxInfo 按页索引缓存真实区域，valid区分未读取与零值区域
type pageBoxInfo struct {
	box   ofdgo.Box
	valid bool
}

// pageCacheEntry 保存共享页面缓存中的单个页面节点及估算字节
type pageCacheEntry struct {
	index int
	page  *ofdgo.PageContent
	bytes int64
}

// sharedPageCache 跨工作会话共享的并发安全有界页面内容LRU缓存
type sharedPageCache struct {
	mu      sync.Mutex
	budget  int64
	bytes   int64
	entries map[int]*pageCacheEntry
	order   []*pageCacheEntry
}

// exportWriter 分块传递导出数据
type exportWriter struct {
	write platformValue
	ctx   context.Context
}

// browserReaderSlot 保存浏览器随机读取缓存中的单个数据块
type browserReaderSlot struct {
	offset int64
	data   []byte
	used   uint64
}

// browserReaderAt 分块读取浏览器文件并按16槽LRU缓存复用数据块
type browserReaderAt struct {
	mu         sync.Mutex
	read       platformValue
	checkpoint platformValue
	checkFn    func() error
	checkStop  func()
	checkReady bool
	closed     bool
	size       int64
	slots      []browserReaderSlot
	clock      uint64
	checked    time.Time
}

// apiResult 浏览器接口返回结果
type apiResult struct {
	OK            bool                     `json:"ok"`
	Code          string                   `json:"code,omitempty"`
	Error         string                   `json:"error,omitempty"`
	Data          any                      `json:"data,omitempty"`
	MissingGlyphs *ofdgo.MissingGlyphError `json:"missingGlyphs,omitempty"`
	ReasonCode    ofdgo.EditReason         `json:"reasonCode,omitempty"`
}

// editorClipboard 保存选区标识及同文档快照或跨文档副本
type editorClipboard struct {
	token     string
	selection *ofdgo.ObjectSelection
	packet    *ofdgo.Editor
	originX   float64
	originY   float64
}

// DirtyObjectPatch 描述单页局部编辑后单个脏顶层对象的SVG替换或删除补丁
type DirtyObjectPatch struct {
	ID     string `json:"id"`
	SVG    string `json:"svg,omitempty"`
	Remove bool   `json:"remove,omitempty"`
}

// DirtyPagePatch 描述单页少量顶层对象局部编辑的增量SVG补丁
type DirtyPagePatch struct {
	Page    int                `json:"page"`
	Defs    string             `json:"defs,omitempty"`
	Objects []DirtyObjectPatch `json:"objects"`
}

// editorInfo 编辑文档信息与操作状态
type editorInfo struct {
	documentInfo
	Revision                uint64              `json:"revision"`
	CanUndo                 bool                `json:"canUndo"`
	CanRedo                 bool                `json:"canRedo"`
	PendingSource           bool                `json:"pendingSource"`
	PageCapabilities        []uint              `json:"pageCapabilities,omitempty"`
	PageCapabilityDefault   uint                `json:"pageCapabilityDefault,omitempty"`
	PageCapabilityCount     int                 `json:"pageCapabilityCount,omitempty"`
	PageCapabilityOverrides map[int]uint        `json:"pageCapabilityOverrides,omitempty"`
	EditWarnings            []string            `json:"editWarnings,omitempty"`
	Changes                 ofdgo.EditorChanges `json:"changes"`
	Incremental             bool                `json:"incremental,omitempty"`
	DetailsUnchanged        bool                `json:"detailsUnchanged,omitempty"`
	BaseRevision            uint64              `json:"baseRevision,omitempty"`
	DirtyPatch              *DirtyPagePatch     `json:"dirtyPatch,omitempty"`
}

// editorPageInfo 页面操作结果与目标页面
type editorPageInfo struct {
	editorInfo
	PageIndex int `json:"pageIndex"`
}

// editorSelectionInfo 对象复制结果及新选区
type editorSelectionInfo struct {
	editorInfo
	SelectedIDs []string `json:"selectedIDs"`
}

// editorReplaceInfo 批量正文替换后的文档状态与替换统计
type editorReplaceInfo struct {
	editorInfo
	ReplaceResult ofdgo.TextReplaceResult `json:"replaceResult"`
}

// editorRedactInfo 永久密文脱敏后的文档状态与脱敏统计
type editorRedactInfo struct {
	editorInfo
	Report ofdgo.RedactionReport `json:"report"`
}

// redactOptionsJSON 前端传入的脱敏配置参数
type redactOptionsJSON struct {
	FillColor    string  `json:"fillColor"`
	OverlayText  string  `json:"overlayText"`
	OverlayColor string  `json:"overlayColor"`
	OverlaySize  float64 `json:"overlaySize"`
	CleanRemarks bool    `json:"cleanRemarks"`
}

// editorOutlineInfo 目录操作后的位置
type editorOutlineInfo struct {
	editorInfo
	OutlinePath []int `json:"outlinePath"`
}

// invoiceRequest 发票操作参数
type invoiceRequest struct {
	Operation     string                     `json:"operation"`
	Operations    []invoiceRequest           `json:"operations"`
	Source        ofdgo.InvoiceSource        `json:"source"`
	Index         int                        `json:"index"`
	Digest        string                     `json:"digest"`
	Invoice       ofdgo.Invoice              `json:"invoice"`
	Changes       []ofdgo.InvoiceFieldChange `json:"changes"`
	Bindings      []ofdgo.InvoiceBinding     `json:"bindings"`
	XML           string                     `json:"xml"`
	Options       ofdgo.InvoiceCreateOptions `json:"options"`
	Layout        ofdgo.InvoiceLayout        `json:"layout"`
	FontData      []byte                     `json:"fontData"`
	Synchronize   bool                       `json:"synchronize"`
	DocumentIndex *int                       `json:"documentIndex"`
	Version       *string                    `json:"version"`
	Revision      *uint64                    `json:"revision"`
	indexProvided bool
}

// invoiceEditorInfo 发票操作结果与编辑状态
type invoiceEditorInfo struct {
	editorInfo
	InvoiceResult ofdgo.InvoiceUpdateResult `json:"invoiceResult"`
}

// fontProcessEditorInfo 全包字体批量处理后的编辑状态与明细
type fontProcessEditorInfo struct {
	editorInfo
	FontChanges []ofdgo.FontChange `json:"fontChanges"`
}

// externalFontEditorInfo 声明外置字体后的编辑状态与资源标识
type externalFontEditorInfo struct {
	editorInfo
	FontID string `json:"fontId"`
}

// annotationOptions 保存注解面板的输入，资源字节单独传输
type annotationOptions struct {
	Kind, ID, Text, Old, Creator, Pages, URI, Color string
	Base                                            string
	X, Y, Width, Height, Size, Angle, Gap           float64
	Alpha                                           int
	Tile                                            bool
	Keep                                            bool
	Target                                          int
	Area                                            *ofdgo.Box
}

// outputContext 定期让出浏览器线程，将取消请求传入库层长操作
type outputContext struct {
	context.Context
	mu         sync.Mutex
	cancel     context.CancelFunc
	checkpoint func() error
	checked    time.Time
	checks     atomic.Uint32
	interval   uint8
}

// sourcePairFlight 合并同页对并发按需转换与批量同步请求，所有等待者取消后才取消底层任务
type sourcePairFlight struct {
	done      chan struct{}
	err       error
	waiters   atomic.Int32
	fgWaiters atomic.Int32
	promoteCh chan struct{}
	cancel    context.CancelFunc
}

// pendingBgCancel 记录单次后台转换句柄的取消回调与独立抢占标记
type pendingBgCancel struct {
	cancel    context.CancelFunc
	preempted atomic.Bool
}

// pendingSource 保存当前标签外部文档的增量转换、输入及操作回调
type pendingSource struct {
	lockOnce          sync.Once
	lockCh            chan struct{}
	closed            atomic.Bool
	finished          atomic.Bool
	foregroundWaiters atomic.Int32
	fgMu              sync.Mutex
	fgDone            chan struct{}
	closedCh          chan struct{}
	bgCancels         map[uint64]*pendingBgCancel
	bgSeq             uint64
	pairMu            sync.Mutex
	pairs             map[int]*sourcePairFlight
	syncGen           uint64
	format            string
	importer          *ofdgo.Importer
	retry             atomic.Bool
	navLoaded         atomic.Bool
	inspectWg         sync.WaitGroup
	input             *ofdgo.Input
	fontNames         []string
	lazyFontFS        *ofdgo.FontFS
	loadedMu          sync.Mutex
	loadedFonts       map[string][]byte
	page              int
	next              int
	progress          platformValue
	font              platformValue
	operation         *outputContext
	report            func(string, int, int) error
	stage             string
	completed         int
	total             int
}

// batchFontCache 缓存只读字体文件系统，避免批量转换跨引擎重复拷贝和解析字体
type batchFontCache struct {
	mu     sync.Mutex
	order  [][32]byte
	byHash map[[32]byte]*ofdgo.FontFS
	byKey  map[string]*ofdgo.FontFS
	keys   map[string][32]byte
	refs   map[[32]byte]int
	owners map[string]map[*businessEngine]struct{}
}

// businessEngine 独立文档、编辑、剪贴板及操作上下文
type businessEngine struct {
	runtime                *ofdgo.Runtime
	currentSession         *session
	currentEditor          *ofdgo.Editor
	source                 *pendingSource
	sourceFont             platformValue
	sourceWarnings         []byte
	sourceSignatures       []ofdgo.ImportedSignature
	sourcePassword         []byte
	sourceDecrypter        crypto.Decrypter
	sourceCertificate      []byte
	editorPassword         []byte
	editorEncryptionSet    bool
	saveMu                 sync.Mutex
	saveSnapshot           *ofdgo.Editor
	saveSnapshotSourceCert bool
	saveSnapshotSourcePwd  []byte
	saveSnapshotKeepPwd    []byte
	saveSnapshotRender     snapshotRenderConfig
	printDocument          *ofdgo.PrintDocument
	printExcelOpts         xlsxPrintOptions
	pendingImport          *ofdgo.Reader
	copiedObjects          *editorClipboard
	portableObjects        *editorClipboard
	copiedStyle            *ofdgo.GraphicObject
	ctx                    context.Context
	resolveInput           func(context.Context, any) (io.ReaderAt, int64, error)
	loadFont               func(string) ([]byte, error)
	conversionPool         *ofdgo.ConversionPool
	batchFontKey           string
	batchFontFS            *ofdgo.FontFS
	editorFontOwner        *ofdgo.Editor
	editorFontFS           *ofdgo.FontFS
	editorSourceFS         *ofdgo.FontFS
	editorFontDirs         []string
	editorFontSynced       bool
	editorLock             *sync.Mutex
	forkLock               *sync.Mutex
	compatibility          ofdgo.CompatibilityOptions
	fontDirs               []string
	historyLimit           int
	historyLimitSet        bool
	imageURLPrefix         string
	knownResource          func(name string) bool
	readOnlyResources      bool
	keepRenderIdle         bool
	editRevisionSeq        atomic.Uint64
}

// pageSearchMatch 保存批量搜索匹配及其零基页面索引
type pageSearchMatch struct {
	ofdgo.TextMatch
	Page      int      `json:"page"`
	ObjectID  string   `json:"objectID,omitempty"`
	ObjectIDs []string `json:"objectIDs,omitempty"`
}

// outputDirWriterContextKey 标识上下文中挂载的受控目录流式写入器
type outputDirWriterContextKey struct{}

// OutputDirWriter 定义宿主基于已授权目录句柄提供的线程安全流式写盘能力
type OutputDirWriter interface {
	WriteFile(relName string, data []byte) (finalName string, size int64, err error)
	OpenWriter(relName string) (finalName string, wc io.WriteCloser, err error)
}

// countingWriter 统计流式写入底层写入器的累计字节数
type countingWriter struct {
	w io.Writer
	n int64
}

// lazyDirFileWriter 仅在首次写入非空字节时向授权目录创建文件，跳过不变或失败任务不留空壳
type lazyDirFileWriter struct {
	dir       OutputDirWriter
	relName   string
	finalName string
	wc        io.WriteCloser
	size      int64
	closed    bool
}

// WithOutputDirWriter 将宿主授权的目录流式写入器注入上下文，供拼拆与批量转换边产边写盘
// 入参: ctx 基础上下文, writer 受控目录流式写入器
// 返回: context.Context 绑定流式写入器的派生上下文
func WithOutputDirWriter(ctx context.Context, writer OutputDirWriter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if writer == nil {
		return ctx
	}
	return context.WithValue(ctx, outputDirWriterContextKey{}, writer)
}

// DocumentInfoHasNonEmbeddedFonts 判断文档摘要是否包含非内嵌字体，供桌面端打开文档一步合并匹配系统字体
// 入参: value 文档摘要结构或映射
// 返回: bool 是否存在非内嵌字体
func DocumentInfoHasNonEmbeddedFonts(value any) bool {
	hasNonEmbedded := func(fonts []ofdgo.FontInfo) bool {
		for _, font := range fonts {
			if !font.Embedded {
				return true
			}
		}
		return false
	}
	switch v := value.(type) {
	case documentInfo:
		return hasNonEmbedded(v.Fonts)
	case *documentInfo:
		return v != nil && hasNonEmbedded(v.Fonts)
	case editorInfo:
		return hasNonEmbedded(v.Fonts)
	case *editorInfo:
		return v != nil && hasNonEmbedded(v.Fonts)
	case map[string]any:
		switch list := v["fonts"].(type) {
		case []ofdgo.FontInfo:
			return hasNonEmbedded(list)
		case []any:
			for _, item := range list {
				if fontMap, ok := item.(map[string]any); ok {
					if embedded, _ := fontMap["embedded"].(bool); !embedded {
						return true
					}
				}
			}
		}
	}
	return false
}

// AttachMatchedNativeFonts 将原生自动匹配的系统字体结果无重序列化附加到文档摘要中
// 入参: value 文档摘要结构或映射, matched 匹配结果映射
// 返回: any 附加后的文档摘要
func AttachMatchedNativeFonts(value any, matched any) any {
	if matched == nil {
		return value
	}
	switch v := value.(type) {
	case documentInfo:
		v.MatchedNativeFonts = matched
		return v
	case *documentInfo:
		if v == nil {
			return value
		}
		copied := *v
		copied.MatchedNativeFonts = matched
		return copied
	case editorInfo:
		v.MatchedNativeFonts = matched
		return v
	case *editorInfo:
		if v == nil {
			return value
		}
		copied := *v
		copied.MatchedNativeFonts = matched
		return copied
	case map[string]any:
		out := make(map[string]any, len(v)+1)
		for k, item := range v {
			out[k] = item
		}
		out["matchedNativeFonts"] = matched
		return out
	}
	return value
}

// outputDirWriterFromContext 从上下文读取宿主授权的目录流式写入器
// 入参: ctx 操作上下文
// 返回: OutputDirWriter 流式目录写入器，未注入时为nil
func outputDirWriterFromContext(ctx context.Context) OutputDirWriter {
	if ctx == nil {
		return nil
	}
	writer, _ := ctx.Value(outputDirWriterContextKey{}).(OutputDirWriter)
	return writer
}

// writeStreamToDir 将导出回调流式写入授权目录并原子提交，失败时自动中止清理
// 入参: writer 受控目录写入器, relName 期望文件名, export 流式导出回调
// 返回: string 最终落盘文件名, int64 写入字节数, error 写入或提交错误
func writeStreamToDir(writer OutputDirWriter, relName string, export func(io.Writer) error) (string, int64, error) {
	finalName, wc, err := writer.OpenWriter(relName)
	if err != nil {
		return "", 0, err
	}
	cw := &countingWriter{w: wc}
	if err := export(cw); err != nil {
		if aborter, ok := wc.(interface{ Abort() error }); ok {
			_ = aborter.Abort()
		} else {
			_ = wc.Close()
		}
		return "", 0, err
	}
	if err := wc.Close(); err != nil {
		return "", 0, err
	}
	return finalName, cw.n, nil
}

// outputFileNameWithExt 为输出文件名补齐缺失扩展名
// 入参: name 原始名称, ext 目标扩展名（不含点）
// 返回: string 带扩展名的文件名
func outputFileNameWithExt(name, ext string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = "output"
	}
	if ext == "" {
		return trimmed
	}
	suffix := "." + strings.TrimPrefix(ext, ".")
	if strings.HasSuffix(strings.ToLower(trimmed), strings.ToLower(suffix)) {
		return trimmed
	}
	return trimmed + suffix
}

// SanitizeJSONFloats 将值内部非有限浮点规整为零，供JSON编码回退时避免NaN或Inf触发整对象失败
// 入参: value 任意Go值
// 返回: any 规整后的Go值
func SanitizeJSONFloats(value any) any {
	return sanitizeJSONFloats(value)
}

// isNilValue 判断平台参数是否为null或undefined
// 入参: v 平台参数值
// 返回: bool 是否为空或未定义
func isNilValue(v platformValue) bool {
	return v.IsNull() || v.IsUndefined()
}

// fnv64aString 计算字符串轻量64位FNV-1a哈希，用于构造稳定无特殊字符的资源键
// 入参: s 输入字符串
// 返回: uint64 64位哈希值
func fnv64aString(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// sameBackendInstance 零反射优先比较两个渲染后端实例是否一致，仅在极罕见不可比较自定义值类型时回退DeepEqual
// 入参: a 左后端, b 右后端
// 返回: bool 是否一致
func sameBackendInstance(a, b ofdgo.Backend) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if _, okA := a.(ofdgo.DefaultBackend); okA {
		_, okB := b.(ofdgo.DefaultBackend)
		return okB
	}
	if pA, okA := a.(*ofdgo.DefaultBackend); okA {
		pB, okB := b.(*ofdgo.DefaultBackend)
		return okB && (pA == pB || (pA != nil && pB != nil && *pA == *pB))
	}
	if a.Name() != b.Name() {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// sameRenderBackends 按显式字段零反射比较两组渲染后端配置是否一致
// 入参: a 左后端组合, b 右后端组合
// 返回: bool 是否一致
func sameRenderBackends(a, b ofdgo.RenderBackends) bool {
	return sameBackendInstance(a.FontResources, b.FontResources) &&
		sameBackendInstance(a.Fonts, b.Fonts) &&
		sameBackendInstance(a.Geometry, b.Geometry) &&
		sameBackendInstance(a.Compiler, b.Compiler) &&
		sameBackendInstance(a.Raster, b.Raster) &&
		sameBackendInstance(a.SVG, b.SVG) &&
		sameBackendInstance(a.PDF, b.PDF) &&
		sameBackendInstance(a.XPS, b.XPS)
}

// equalInvoiceFact 零反射显式字段比对两条发票业务事实是否一致
// 入参: a 左事实, b 右事实
// 返回: bool 是否一致
func equalInvoiceFact(a, b ofdgo.InvoiceFact) bool {
	if a.Name != b.Name || a.Namespace != b.Namespace || a.Value != b.Value || a.Context != b.Context ||
		a.Unit != b.Unit || a.Decimals != b.Decimals || a.Precision != b.Precision || a.Nil != b.Nil ||
		a.Source != b.Source || !slices.Equal(a.Dimensions, b.Dimensions) || len(a.References) != len(b.References) {
		return false
	}
	for i := range a.References {
		if a.References[i].PageID != b.References[i].PageID || !slices.Equal(a.References[i].ObjectIDs, b.References[i].ObjectIDs) {
			return false
		}
	}
	return true
}

// equalInvoiceItems 零反射显式字段比对两组发票明细列表是否一致
// 入参: a 左明细切片, b 右明细切片
// 返回: bool 是否一致
func equalInvoiceItems(a, b []ofdgo.InvoiceItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Specification != b[i].Specification || a[i].Unit != b[i].Unit ||
			a[i].Quantity != b[i].Quantity || a[i].UnitPrice != b[i].UnitPrice || a[i].Amount != b[i].Amount ||
			a[i].TaxRate != b[i].TaxRate || a[i].TaxAmount != b[i].TaxAmount || len(a[i].Fields) != len(b[i].Fields) {
			return false
		}
		for j := range a[i].Fields {
			if !equalInvoiceFact(a[i].Fields[j], b[i].Fields[j]) {
				return false
			}
		}
	}
	return true
}

// probeEncodedImageDimensions 零解码读取PNG IHDR或JPEG SOF头提取位图像素宽高
// 入参: data 已编码图像字节, mime 图像MIME类型
// 返回: int 像素宽度, int 像素高度
func probeEncodedImageDimensions(data []byte, mime string) (int, int) {
	if mime == "image/png" && len(data) >= 24 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24]))
	}
	if mime == "image/jpeg" && len(data) >= 4 && data[0] == 0xff && data[1] == 0xd8 {
		for i := 2; i+1 < len(data); {
			if data[i] != 0xff {
				i++
				continue
			}
			for i < len(data) && data[i] == 0xff {
				i++
			}
			if i >= len(data) {
				break
			}
			marker := data[i]
			i++
			if marker == 0xd9 || marker == 0xda {
				break
			}
			if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
				continue
			}
			if i+2 > len(data) {
				break
			}
			segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
			if segLen < 2 || i+segLen > len(data) {
				break
			}
			if (marker >= 0xc0 && marker <= 0xc3) || (marker >= 0xc5 && marker <= 0xc7) || (marker >= 0xc9 && marker <= 0xcb) || (marker >= 0xcd && marker <= 0xcf) {
				if segLen >= 7 {
					h := int(binary.BigEndian.Uint16(data[i+3 : i+5]))
					w := int(binary.BigEndian.Uint16(data[i+5 : i+7]))
					return w, h
				}
				break
			}
			i += segLen
		}
	}
	return 0, 0
}

// typeMayContainFloat 按类型缓存判定强类型树是否可能包含浮点或动态接口字段
// 入参: t 待检反射类型
// 返回: bool 是否需要递归检查浮点
func typeMayContainFloat(t reflect.Type) bool {
	if cached, ok := typeHasFloatCache.Load(t); ok {
		return cached.(bool)
	}
	res := checkTypeMayContainFloat(t, make(map[reflect.Type]bool))
	stored, _ := typeHasFloatCache.LoadOrStore(t, res)
	return stored.(bool)
}

// checkTypeMayContainFloat 递归核查类型树是否包含Float32、Float64或接口字段
// 入参: t 待检反射类型, visiting 递归防重集合
// 返回: bool 是否可能含浮点
func checkTypeMayContainFloat(t reflect.Type, visiting map[reflect.Type]bool) bool {
	if t == nil || visiting[t] {
		return false
	}
	switch t.Kind() {
	case reflect.Float32, reflect.Float64, reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return false
		}
		visiting[t] = true
		defer delete(visiting, t)
		return checkTypeMayContainFloat(t.Elem(), visiting)
	case reflect.Map:
		visiting[t] = true
		defer delete(visiting, t)
		return checkTypeMayContainFloat(t.Key(), visiting) || checkTypeMayContainFloat(t.Elem(), visiting)
	case reflect.Struct:
		visiting[t] = true
		defer delete(visiting, t)
		for i := range t.NumField() {
			if checkTypeMayContainFloat(t.Field(i).Type, visiting) {
				return true
			}
		}
	}
	return false
}

// sanitizeJSONFloats 将值内部非有限浮点规整为零，对基础标量、无浮点容器及强类型结构提供零反射快速通道
// 入参: value 任意Go值
// 返回: any 规整后的Go值
func sanitizeJSONFloats(value any) any {
	switch v := value.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr,
		[]byte, json.RawMessage, []string, []int, []bool, map[string]string, map[string]int, map[string]bool:
		return value
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0.0
		}
		return value
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return float32(0)
		}
		return value
	case []float64:
		var out []float64
		for i, f := range v {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = 0
			}
		}
		if out != nil {
			return out
		}
		return value
	case map[string]any:
		var out map[string]any
		for k, item := range v {
			sanitized, changed := sanitizeJSONFloatFast(item)
			if changed {
				if out == nil {
					out = make(map[string]any, len(v))
					for ck, cv := range v {
						out[ck] = cv
					}
				}
				out[k] = sanitized
			}
		}
		if out != nil {
			return out
		}
		return value
	case []any:
		var out []any
		for i, item := range v {
			sanitized, changed := sanitizeJSONFloatFast(item)
			if changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = sanitized
			}
		}
		if out != nil {
			return out
		}
		return value
	}
	rv := reflect.ValueOf(value)
	if !typeMayContainFloat(rv.Type()) {
		return value
	}
	v, changed := sanitizeJSONFloatValue(rv, make(map[uintptr]bool))
	if !changed || !v.IsValid() {
		return value
	}
	return v.Interface()
}

// sanitizeJSONFloatFast 零反射优先递归规整常见动态容器中的非有限浮点并返回是否变更
// 入参: value 节点值
// 返回: any 规整后值, bool 是否发生替换
func sanitizeJSONFloatFast(value any) (any, bool) {
	switch v := value.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr,
		[]byte, json.RawMessage, []string, []int, []bool, map[string]string, map[string]int, map[string]bool:
		return value, false
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0.0, true
		}
		return value, false
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return float32(0), true
		}
		return value, false
	case []float64:
		var out []float64
		for i, f := range v {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = 0
			}
		}
		if out != nil {
			return out, true
		}
		return value, false
	case map[string]any:
		var out map[string]any
		for k, item := range v {
			sanitized, changed := sanitizeJSONFloatFast(item)
			if changed {
				if out == nil {
					out = make(map[string]any, len(v))
					for ck, cv := range v {
						out[ck] = cv
					}
				}
				out[k] = sanitized
			}
		}
		if out != nil {
			return out, true
		}
		return value, false
	case []any:
		var out []any
		for i, item := range v {
			sanitized, changed := sanitizeJSONFloatFast(item)
			if changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = sanitized
			}
		}
		if out != nil {
			return out, true
		}
		return value, false
	}
	rv := reflect.ValueOf(value)
	if !typeMayContainFloat(rv.Type()) {
		return value, false
	}
	out, changed := sanitizeJSONFloatValue(rv, make(map[uintptr]bool))
	if !changed || !out.IsValid() {
		return value, false
	}
	return out.Interface(), true
}

// sanitizeJSONFloatValue 递归检查并替换反射值中的非有限浮点数
// 入参: v 反射值, seen 已访问指针集合
// 返回: reflect.Value 规整后的值, bool 是否发生替换
func sanitizeJSONFloatValue(v reflect.Value, seen map[uintptr]bool) (reflect.Value, bool) {
	if !v.IsValid() {
		return v, false
	}
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return reflect.Zero(v.Type()), true
		}
		return v, false
	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		elem, changed := sanitizeJSONFloatValue(v.Elem(), seen)
		if !changed {
			return v, false
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(elem)
		return out, true
	case reflect.Pointer:
		if v.IsNil() {
			return v, false
		}
		ptr := v.Pointer()
		if seen[ptr] {
			return v, false
		}
		seen[ptr] = true
		defer delete(seen, ptr)
		elem, changed := sanitizeJSONFloatValue(v.Elem(), seen)
		if !changed {
			return v, false
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(elem)
		return out, true
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		if sanitizeStructInPlace(out, seen) {
			return out, true
		}
		return v, false
	case reflect.Slice:
		if v.IsNil() || v.Type().Elem().Kind() == reflect.Uint8 {
			return v, false
		}
		var out reflect.Value
		changed := false
		for i := 0; i < v.Len(); i++ {
			elem, elemChanged := sanitizeJSONFloatValue(v.Index(i), seen)
			if elemChanged {
				if !changed {
					out = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
					reflect.Copy(out, v)
					changed = true
				}
				out.Index(i).Set(elem)
			}
		}
		if !changed {
			return v, false
		}
		return out, true
	case reflect.Array:
		var out reflect.Value
		changed := false
		for i := 0; i < v.Len(); i++ {
			elem, elemChanged := sanitizeJSONFloatValue(v.Index(i), seen)
			if elemChanged {
				if !changed {
					out = reflect.New(v.Type()).Elem()
					out.Set(v)
					changed = true
				}
				out.Index(i).Set(elem)
			}
		}
		if !changed {
			return v, false
		}
		return out, true
	case reflect.Map:
		if v.IsNil() {
			return v, false
		}
		var out reflect.Value
		changed := false
		iter := v.MapRange()
		for iter.Next() {
			elem, elemChanged := sanitizeJSONFloatValue(iter.Value(), seen)
			if elemChanged {
				if !changed {
					out = reflect.MakeMapWithSize(v.Type(), v.Len())
					copyIter := v.MapRange()
					for copyIter.Next() {
						out.SetMapIndex(copyIter.Key(), copyIter.Value())
					}
					changed = true
				}
				out.SetMapIndex(iter.Key(), elem)
			}
		}
		if !changed {
			return v, false
		}
		return out, true
	default:
		return v, false
	}
}

// sanitizeStructInPlace 原地清洗可寻址结构体中全部导出字段与匿名嵌入结构体内的非有限浮点数
// 入参: dst 可寻址结构体反射值, seen 已访问指针集合
// 返回: bool 是否发生替换
func sanitizeStructInPlace(dst reflect.Value, seen map[uintptr]bool) bool {
	changed := false
	t := dst.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		field := dst.Field(i)
		if !sf.IsExported() {
			if sf.Anonymous && field.Kind() == reflect.Struct {
				if sanitizeStructInPlace(field, seen) {
					changed = true
				}
			}
			continue
		}
		elem, elemChanged := sanitizeJSONFloatValue(field, seen)
		if elemChanged && field.CanSet() {
			field.Set(elem)
			changed = true
		}
	}
	return changed
}

// storePendingImportSignatures 暂存外部导入报告中的数字签名摘要
// 入参: importer 已完成的渐进导入器, sigs 导入签名摘要切片
func storePendingImportSignatures(importer *ofdgo.Importer, sigs []ofdgo.ImportedSignature) {
	if importer == nil || len(sigs) == 0 {
		return
	}
	pendingImportSigMu.Lock()
	pendingImportSigs[importer] = slices.Clone(sigs)
	pendingImportSigMu.Unlock()
}

// takePendingImportSignatures 取出并删除外部导入器暂存的数字签名摘要
// 入参: importer 渐进导入器
// 返回: []ofdgo.ImportedSignature 导入签名摘要切片
func takePendingImportSignatures(importer *ofdgo.Importer) []ofdgo.ImportedSignature {
	if importer == nil {
		return nil
	}
	pendingImportSigMu.Lock()
	sigs := pendingImportSigs[importer]
	delete(pendingImportSigs, importer)
	pendingImportSigMu.Unlock()
	return sigs
}

// deletePendingImportSignatures 清理外部导入器未消费的暂存签名摘要
// 入参: importer 渐进导入器
func deletePendingImportSignatures(importer *ofdgo.Importer) {
	if importer == nil {
		return
	}
	pendingImportSigMu.Lock()
	delete(pendingImportSigs, importer)
	pendingImportSigMu.Unlock()
}

// finishPendingImport 完成外部文档全部页面转换并序列化警告信息
// 入参: ctx 操作上下文, importer 渐进导入器
// 返回: *ofdgo.Editor 完整编辑器, []byte 警告JSON, error 转换错误
func finishPendingImport(ctx context.Context, importer *ofdgo.Importer) (*ofdgo.Editor, []byte, error) {
	editor, report, err := importer.Finish(ctx)
	if err != nil {
		return nil, nil, err
	}
	warnings, err := json.Marshal(report.Warnings)
	if err != nil {
		_ = editor.Close()
		return nil, nil, err
	}
	if len(report.Signatures) > 0 {
		storePendingImportSignatures(importer, report.Signatures)
	}
	return editor, warnings, nil
}

// lookupOutputFormat 按格式标识或常见别名查找标准输出格式描述
// 入参: value 格式标识或别名
// 返回: ofdgo.OutputFormat 输出格式描述, bool 是否支持
func lookupOutputFormat(value string) (ofdgo.OutputFormat, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.HasPrefix(trimmed, ".") {
		return ofdgo.OutputFormat{}, false
	}
	normalized := ofdgo.NormalizeFormat(trimmed)
	for _, format := range ofdgo.OutputFormats() {
		if format.Value == normalized {
			return format, true
		}
	}
	return ofdgo.OutputFormat{}, false
}

// availableExportFormats 获取导出格式
// 返回: []ofdgo.OutputFormat 导出格式列表
func availableExportFormats() []ofdgo.OutputFormat {
	formats := ofdgo.OutputFormats()
	if len(formats) <= 1 {
		return nil
	}
	return formats[1:]
}

// newSharedPageCache 创建指定内存预算的共享页面内容LRU缓存
// 入参: budget 内存预算字节数
// 返回: *sharedPageCache 共享页面缓存实例
func newSharedPageCache(budget int64) *sharedPageCache {
	return &sharedPageCache{budget: budget, entries: make(map[int]*pageCacheEntry)}
}

// newEditorObjectCache 创建按字节预算淘汰的编辑态页面几何与快照缓存容器
// 返回: *editorObjectCache 缓存实例
func newEditorObjectCache() *editorObjectCache {
	return &editorObjectCache{
		maxBytes:  editorObjectCacheBytes,
		pages:     make(map[int]*editorPageObjectCache),
		snapshots: make(map[int]*editorPageObjectsSnapshot),
	}
}

// documentMetadata 复制文档描述，集合字段与读取器及编辑器互不影响
// 入参: info 文档描述
// 返回: documentMeta 界面元数据
func documentMetadata(info ofdgo.DocInfo) documentMeta {
	metadata := documentMeta{
		DocID: info.DocID, Title: info.Title, Author: info.Author, Subject: info.Subject, Abstract: info.Abstract,
		CreationDate: info.CreationDate, ModDate: info.ModDate, DocUsage: info.DocUsage, Cover: info.Cover,
		Keywords: slices.Clone(info.Keywords), Creator: info.Creator, CreatorVersion: info.CreatorVersion,
	}
	if info.CustomDatas != nil {
		metadata.CustomData = slices.Clone(info.CustomDatas.CustomData)
	}
	return metadata
}

// newSession 从文档快照创建阅读会话，批注与印章按需惰性加载
// 入参: reader 文档读取器, opts 打开选项
// 返回: *session 文档会话, error 错误信息
func newSession(reader *ofdgo.Reader, opts openOptions) (*session, error) {
	doc, err := reader.DocStructure()
	if err != nil {
		reader.Close()
		return nil, err
	}
	var rendererOptions []ofdgo.RendererOption
	var fontFS *ofdgo.FontFS
	if len(opts.Fonts) > 0 {
		fontFS = ofdgo.NewFontFS(opts.Fonts)
		if fontFS.Len() == 0 {
			reader.Close()
			return nil, fmt.Errorf("invalid font file")
		}
		rendererOptions = append(rendererOptions, ofdgo.WithFontFS(fontFS))
	}
	rendererOptions = append(rendererOptions, ofdgo.WithAnnotations(opts.RenderAnnotations))
	rendererOptions = append(rendererOptions, opts.RendererOptions...)
	renderer := ofdgo.NewRenderer(reader, rendererOptions...)
	sess := &session{
		Reader:          reader,
		Renderer:        renderer,
		fontFS:          fontFS,
		appliedFonts:    describeAppliedFonts(opts.Fonts),
		doc:             doc,
		pageCache:       newSharedPageCache(sessionPageCacheBytes),
		pageMetaMu:      &sync.RWMutex{},
		boxCache:        make([]pageBoxInfo, len(doc.Pages.Page)),
		openActionCache: make([]int8, len(doc.Pages.Page)),
		textCache:       ofdgo.NewPageTextCache(sessionTextCacheBytes),
		svgFonts:        make(map[string][]byte),
		svgFontBudget:   sessionSVGFontCacheBytes,
		fontScanMu:      &sync.Mutex{},
		fontAnnotations: renderer.RenderAnnotations(),
		editorObjCache:  newEditorObjectCache(),
	}
	sess.editRevision.Store(1)
	return sess, nil
}

// exportFormat 获取导出格式
// 入参: value 格式值
// 返回: ofdgo.OutputFormat 导出格式, bool 是否支持
func exportFormat(value string) (ofdgo.OutputFormat, bool) {
	format, ok := lookupOutputFormat(value)
	if !ok || format.Value == ofdgo.FormatOFD {
		return ofdgo.OutputFormat{}, false
	}
	return format, true
}

// isOOXFormat 判断格式标识是否为OOXML文档格式
// 入参: format 文档格式标识
// 返回: bool 是否为Office格式
func isOOXFormat(format string) bool {
	return format == ofdgo.FormatDOCX || format == ofdgo.FormatXLSX || format == ofdgo.FormatPPTX
}

// securityTime 格式化已提供的安全证据时间，零值不展示
// 入参: value 时间
// 返回: string 标准时间文本
func securityTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339Nano)
}

// signatureSigner 获取签名人名称
// 入参: report 签名验证报告
// 返回: string 签名人名称
func signatureSigner(report ofdgo.SignatureVerifyReport) string {
	if report.Signer != "" {
		return report.Signer
	}
	if report.SignCert.CommonName != "" {
		return report.SignCert.CommonName
	}
	if report.SignCert.Organization != "" {
		return report.SignCert.Organization
	}
	return report.SignCert.Subject
}

// signatureReferenceCounts 获取保护文件检查数量
// 入参: refs 保护文件验证结果
// 返回: int 已检查数量, int 已通过数量
func signatureReferenceCounts(refs []ofdgo.SignatureReferenceVerify) (int, int) {
	checked, passed := 0, 0
	for _, ref := range refs {
		if ref.Checked {
			checked++
		}
		if ref.OK {
			passed++
		}
	}
	return checked, passed
}

// signatureReportError 获取签名错误信息
// 入参: report 签名验证报告
// 返回: string 错误信息
func signatureReportError(report ofdgo.SignatureVerifyReport) string {
	if report.Error != "" && report.StampPositionError != "" {
		return report.Error + "; " + report.StampPositionError
	}
	if report.Error != "" {
		return report.Error
	}
	return report.StampPositionError
}

// signatureFailedReferences 收集未通过、未检完或出错的保护文件明细
// 入参: refs 保护文件验证结果
// 返回: []signatureReferenceFailure 异常明细列表
func signatureFailedReferences(refs []ofdgo.SignatureReferenceVerify) []signatureReferenceFailure {
	const limit = 50
	var failed []signatureReferenceFailure
	for _, ref := range refs {
		if ref.OK && ref.Checked && ref.Error == "" {
			continue
		}
		failed = append(failed, signatureReferenceFailure{
			Path:  cmp.Or(ref.Path, ref.FileRef),
			Error: ref.Error,
		})
		if len(failed) >= limit {
			break
		}
	}
	return failed
}

// signatureReportNonCertFailure 判断除缺少裸签名外部证书外的实质性验证失败
// 入参: report 签名验证报告
// 返回: bool 是否存在实质性失败
func signatureReportNonCertFailure(report ofdgo.SignatureVerifyReport) bool {
	if report.StampPositionError != "" || !report.DigestOK || len(report.References) == 0 {
		return true
	}
	for _, ref := range report.References {
		if !ref.OK || !ref.Checked || ref.Error != "" {
			return true
		}
	}
	return report.DataHashChecked && !report.DataHashOK ||
		report.SignedValueChecked && !report.SignedValueOK ||
		report.SealChecked && !report.SealOK ||
		report.SealMatchChecked && !report.SealMatchOK ||
		report.CertChecked && !report.CertOK ||
		report.CertTimeChecked && !report.CertTimeOK ||
		report.CertTrustChecked && !report.CertTrustOK ||
		report.SignatureTimeChecked && !report.SignatureTimeOK ||
		report.SealTimeChecked && !report.SealTimeOK ||
		report.SealCertTimeChecked && !report.SealCertTimeOK ||
		report.CoverageChecked && !report.CoverageOK ||
		report.PolicyChecked && !report.PolicyOK ||
		report.TimestampChecked && !report.TimestampOK ||
		report.RevocationChecked && !report.RevocationOK
}

// signatureReportStatus 判定界面展示的签名状态
// 入参: report 签名验证报告
// 返回: string 签名状态（valid、invalid、unchecked）
func signatureReportStatus(report ofdgo.SignatureVerifyReport) string {
	if report.Valid {
		return "valid"
	}
	if report.Error == "signature certificate not found" && !signatureReportNonCertFailure(report) {
		return "unchecked"
	}
	if report.HasFailure() || !report.DigestOK {
		return "invalid"
	}
	return "unchecked"
}

// signatureIdentityError 将签署身份解析错误转换为清晰提示，未知错误保留原始信息
// 入参: err 原始解析错误
// 返回: error 面向界面的错误
func signatureIdentityError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "do not match"):
		return fmt.Errorf("证书与私钥不匹配")
	case strings.Contains(msg, "at least 2048 bits"):
		return fmt.Errorf("RSA私钥长度不足2048位或公钥指数无效")
	case strings.Contains(msg, "unsupported ECDSA signature curve"):
		return fmt.Errorf("不支持的椭圆曲线，仅支持SM2或P-256/P-384/P-521")
	case strings.Contains(msg, "private key password required"):
		return fmt.Errorf("私钥已加密，请输入私钥口令")
	case strings.Contains(msg, "invalid private key or incorrect password"):
		return fmt.Errorf("私钥无效或私钥口令错误")
	case strings.Contains(msg, "legacy encrypted PEM"):
		return fmt.Errorf("不支持传统加密PEM或多私钥文件，请使用加密PKCS#8格式")
	case strings.Contains(msg, "unsupported private key PEM type"):
		return fmt.Errorf("不支持的私钥PEM类型")
	case strings.Contains(msg, "invalid private key encoding"):
		return fmt.Errorf("私钥编码格式无效")
	case strings.Contains(msg, "unsupported signature private key"), strings.Contains(msg, "unsupported signature public key"):
		return fmt.Errorf("不支持的签名密钥算法")
	case strings.Contains(msg, "expected one certificate"):
		return fmt.Errorf("证书文件须仅包含单张证书")
	default:
		return fmt.Errorf("签署身份解析失败：%w", err)
	}
}

// signaturePageAreaBox 按库层页面区域回退规则解析物理边界框
// 入参: ctx 取消上下文, reader 阅读器, page 页面引用
// 返回: ofdgo.Box 物理边界框, error 错误信息
func signaturePageAreaBox(ctx context.Context, reader *ofdgo.Reader, page ofdgo.Page) (ofdgo.Box, error) {
	area, err := reader.PageAreaContext(ctx, page)
	if err != nil {
		return ofdgo.Box{}, err
	}
	raw := cmp.Or(strings.TrimSpace(area.PhysicalBox), strings.TrimSpace(area.ApplicationBox), strings.TrimSpace(area.ContentBox), "0 0 210 297")
	box, err := ofdgo.ParseBox(raw)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return ofdgo.Box{}, fmt.Errorf("invalid page box: %s", raw)
	}
	return box, nil
}

// signatureBoxText 编码印章毫米区域字符串
// 入参: box 毫米区域
// 返回: string 区域文本
func signatureBoxText(box ofdgo.Box) string {
	return strconv.FormatFloat(box.X, 'f', -1, 64) + " " + strconv.FormatFloat(box.Y, 'f', -1, 64) + " " + strconv.FormatFloat(box.W, 'f', -1, 64) + " " + strconv.FormatFloat(box.H, 'f', -1, 64)
}

// failureResult 统一原生及浏览器业务错误协议
// 入参: err 业务错误
// 返回: apiResult 错误响应结构
func failureResult(err error) apiResult {
	result := apiResult{Error: err.Error()}
	switch {
	case errors.Is(err, ofdgo.ErrOFDEntryProtected):
		result.Code, result.Error = "ofdEntryProtected", "OFD.xml入口受现有签名保护，无法直接修改入口或共享签名列表"
	case errors.Is(err, ofdgo.ErrSignatureDependency):
		result.Code, result.Error = "signatureDependency", "存在签名或版本依赖冲突，无法执行当前操作"
	case errors.Is(err, ofdgo.ErrIncompleteDocument):
		result.Code, result.Error = "documentPending", "文档尚未准备完成"
	case errors.Is(err, ofdgo.ErrPDFPassword):
		result.Code, result.Error = "pdfPassword", "PDF密码缺失或错误"
	case errors.Is(err, ofdgo.ErrOOXPassword):
		if errors.Is(err, ofdgo.ErrInvalidCredentials) {
			result.Code, result.Error = "invalidCredentials", "Office凭据错误"
		} else {
			result.Code, result.Error = "credentialsRequired", "Office文档已加密"
		}
	case errors.Is(err, ofdgo.ErrCredentialsRequired):
		result.Code, result.Error = "credentialsRequired", "文档已加密"
	case errors.Is(err, ofdgo.ErrInvalidCredentials):
		result.Code, result.Error = "invalidCredentials", "凭据无效或文件损坏"
	case errors.Is(err, ofdgo.ErrUnsupportedEncryption):
		result.Code, result.Error = "unsupportedEncryption", "不支持此加密方式"
	case errors.Is(err, ofdgo.ErrEncryptionPolicyRequired):
		result.Code, result.Error = "encryptionPolicyRequired", "请设置加密方式"
	}
	var failure *ofdgo.EditError
	if errors.As(err, &failure) {
		result.ReasonCode = failure.Code
	}
	if errors.As(err, &result.MissingGlyphs) {
		result.ReasonCode = ofdgo.EditMissingGlyphs
	}
	if errors.Is(err, ofdgo.ErrUnsupportedSVGFeature) && result.Code == "" {
		result.Code = "unsupportedSVG"
	}
	return result
}

// estimatePageContentBytes 估算页面内容在共享LRU缓存中的内存占用字节数
// 入参: page 页面内容
// 返回: int64 估算字节数
func estimatePageContentBytes(page *ofdgo.PageContent) int64 {
	if page == nil {
		return 0
	}
	total := int64(4096) + int64(len(page.Template))*128 + int64(len(page.Actions))*256
	for _, layer := range page.Content.Layer {
		total += 256
		objects := max(len(layer.Objects), len(layer.TextObject)+len(layer.PathObject)+len(layer.ImageObject)+len(layer.CompositeObject))
		total += int64(objects) * 512
		for _, text := range layer.TextObject {
			for _, code := range text.TextCode {
				total += int64(len(code.Value) + len(code.DeltaX) + len(code.DeltaY))
			}
		}
		for _, path := range layer.PathObject {
			total += int64(len(path.AbbreviatedData))
		}
		for _, obj := range layer.Objects {
			if obj.TextObject != nil {
				for _, code := range obj.TextObject.TextCode {
					total += int64(len(code.Value) + len(code.DeltaX) + len(code.DeltaY))
				}
			}
			if obj.PathObject != nil {
				total += int64(len(obj.PathObject.AbbreviatedData))
			}
		}
	}
	return total
}

// translateContours 将对象轮廓中的SVG路径按给定偏移平移至视口坐标
// 入参: contours 原始轮廓列表, dx 横向偏移, dy 纵向偏移
// 返回: []ofdgo.ObjectContour 平移后的轮廓列表
func translateContours(contours []ofdgo.ObjectContour, dx, dy float64) []ofdgo.ObjectContour {
	if len(contours) == 0 || (dx == 0 && dy == 0) {
		return contours
	}
	result := make([]ofdgo.ObjectContour, len(contours))
	for i, contour := range contours {
		result[i] = ofdgo.ObjectContour{Path: translateSVGPath(contour.Path, dx, dy), EvenOdd: contour.EvenOdd}
	}
	return result
}

// translateSVGPath 解析并平移SVG路径字符串，不依赖外部绘图后端
// 入参: path 原始SVG路径, dx 横向偏移, dy 纵向偏移
// 返回: string 平移后的SVG路径
func translateSVGPath(path string, dx, dy float64) string {
	if path == "" || (dx == 0 && dy == 0) {
		return path
	}
	var out strings.Builder
	out.Grow(len(path) + 32)
	var cmd byte
	argIdx := 0
	firstMove := true
	for i := 0; i < len(path); {
		ch := path[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ',' {
			i++
			continue
		}
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			cmd = ch
			argIdx = 0
			if out.Len() > 0 {
				out.WriteByte(' ')
			}
			out.WriteByte(cmd)
			if cmd == 'Z' || cmd == 'z' {
				cmd = 0
			}
			i++
			continue
		}
		if (cmd == 'A' || cmd == 'a') && (argIdx%7 == 3 || argIdx%7 == 4) && (ch == '0' || ch == '1') {
			out.WriteByte(' ')
			out.WriteByte(ch)
			argIdx++
			i++
			continue
		}
		start := i
		if path[i] == '+' || path[i] == '-' {
			i++
		}
		hasDot := false
		hasExp := false
		for i < len(path) {
			c := path[i]
			if c >= '0' && c <= '9' {
				i++
			} else if c == '.' && !hasDot && !hasExp {
				hasDot = true
				i++
			} else if (c == 'e' || c == 'E') && !hasExp && i+1 < len(path) {
				next := i + 1
				if path[next] == '+' || path[next] == '-' {
					next++
				}
				if next < len(path) && path[next] >= '0' && path[next] <= '9' {
					hasExp = true
					i = next + 1
				} else {
					break
				}
			} else {
				break
			}
		}
		if i == start {
			return path
		}
		val, err := strconv.ParseFloat(path[start:i], 64)
		if err != nil {
			return path
		}
		switch cmd {
		case 'M', 'L', 'T':
			if argIdx%2 == 0 {
				val += dx
			} else {
				val += dy
			}
			if cmd == 'M' && argIdx == 1 {
				firstMove = false
				cmd = 'L'
				argIdx = -1
			}
		case 'm':
			if firstMove && argIdx < 2 {
				if argIdx == 0 {
					val += dx
				} else {
					val += dy
				}
			}
			if argIdx == 1 {
				firstMove = false
				cmd = 'l'
				argIdx = -1
			}
		case 'H':
			val += dx
		case 'V':
			val += dy
		case 'C':
			if argIdx%2 == 0 {
				val += dx
			} else {
				val += dy
			}
		case 'S', 'Q':
			if argIdx%2 == 0 {
				val += dx
			} else {
				val += dy
			}
		case 'A':
			pos := argIdx % 7
			if pos == 5 {
				val += dx
			} else if pos == 6 {
				val += dy
			}
		}
		argIdx++
		out.WriteByte(' ')
		out.WriteString(strconv.FormatFloat(val, 'g', -1, 64))
	}
	return out.String()
}

// parseSVGGeometryPath 将绝对SVG轮廓路径解析为几何路径，供局部有向选框度量复用
// 入参: data SVG路径字符串
// 返回: ofdgo.GeometryPath 几何路径, bool 是否解析成功
func parseSVGGeometryPath(data string) (ofdgo.GeometryPath, bool) {
	if data == "" {
		return nil, false
	}
	skipSep := func(pos int) int {
		for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n' || data[pos] == ',') {
			pos++
		}
		return pos
	}
	readFlag := func(pos int) (bool, int, bool) {
		pos = skipSep(pos)
		if pos >= len(data) || (data[pos] != '0' && data[pos] != '1') {
			return false, pos, false
		}
		return data[pos] == '1', pos + 1, true
	}
	readFloat := func(pos int) (float64, int, bool) {
		pos = skipSep(pos)
		start := pos
		if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
			pos++
		}
		hasDot, hasExp := false, false
		for pos < len(data) {
			c := data[pos]
			if c >= '0' && c <= '9' {
				pos++
			} else if c == '.' && !hasDot && !hasExp {
				hasDot = true
				pos++
			} else if (c == 'e' || c == 'E') && !hasExp && pos+1 < len(data) {
				next := pos + 1
				if data[next] == '+' || data[next] == '-' {
					next++
				}
				if next < len(data) && data[next] >= '0' && data[next] <= '9' {
					hasExp = true
					pos = next + 1
				} else {
					break
				}
			} else {
				break
			}
		}
		if pos == start {
			return 0, pos, false
		}
		v, err := strconv.ParseFloat(data[start:pos], 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, pos, false
		}
		return v, pos, true
	}
	readFloats := func(pos int, dst []float64) (int, bool) {
		for j := range dst {
			v, next, ok := readFloat(pos)
			if !ok {
				return pos, false
			}
			dst[j], pos = v, next
		}
		return pos, true
	}
	var path ofdgo.GeometryPath
	var cmd byte
	var start ofdgo.Point
	var vals [6]float64
	started := false
	for i := 0; i < len(data); {
		i = skipSep(i)
		if i >= len(data) {
			break
		}
		ch := data[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			cmd = ch
			i++
			if cmd == 'Z' || cmd == 'z' {
				if !started {
					return nil, false
				}
				path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryClose, End: start})
				cmd = 0
			}
			continue
		}
		switch cmd {
		case 'M', 'L':
			next, ok := readFloats(i, vals[:2])
			if !ok {
				return nil, false
			}
			pt := ofdgo.Point{X: vals[0], Y: vals[1]}
			if cmd == 'M' {
				start, started = pt, true
				path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryMove, End: pt})
				cmd = 'L'
			} else {
				if !started {
					return nil, false
				}
				path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryLine, End: pt})
			}
			i = next
		case 'Q':
			next, ok := readFloats(i, vals[:4])
			if !started || !ok {
				return nil, false
			}
			path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryQuad, Control1: ofdgo.Point{X: vals[0], Y: vals[1]}, End: ofdgo.Point{X: vals[2], Y: vals[3]}})
			i = next
		case 'C':
			next, ok := readFloats(i, vals[:6])
			if !started || !ok {
				return nil, false
			}
			path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryCubic, Control1: ofdgo.Point{X: vals[0], Y: vals[1]}, Control2: ofdgo.Point{X: vals[2], Y: vals[3]}, End: ofdgo.Point{X: vals[4], Y: vals[5]}})
			i = next
		case 'A':
			next, ok := readFloats(i, vals[:3])
			if !started || !ok {
				return nil, false
			}
			large, next, ok := readFlag(next)
			if !ok {
				return nil, false
			}
			sweep, next, ok := readFlag(next)
			if !ok {
				return nil, false
			}
			next, ok = readFloats(next, vals[3:5])
			if !ok {
				return nil, false
			}
			path = append(path, ofdgo.GeometrySegment{Verb: ofdgo.GeometryArc, RadiusX: math.Abs(vals[0]), RadiusY: math.Abs(vals[1]), Rotation: vals[2], Large: large, Sweep: sweep, End: ofdgo.Point{X: vals[3], Y: vals[4]}})
			i = next
		default:
			return nil, false
		}
	}
	if len(path) == 0 {
		return nil, false
	}
	return path, true
}

// pathContourFrame 将页面可见轮廓逆变换回对象局部空间，计算自由路径旋转不变的紧致选框
// 入参: matrix 对象局部到视口坐标系的仿射矩阵, contours 视口坐标下的可见轮廓列表
// 返回: ofdgo.Box 局部紧致选框, bool 是否计算成功
func pathContourFrame(matrix ofdgo.Matrix, contours []ofdgo.ObjectContour) (ofdgo.Box, bool) {
	if len(contours) == 0 {
		return ofdgo.Box{}, false
	}
	inv, ok := matrix.Invert()
	if !ok {
		return ofdgo.Box{}, false
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	found := false
	for _, contour := range contours {
		gp, parsed := parseSVGGeometryPath(contour.Path)
		if !parsed {
			return ofdgo.Box{}, false
		}
		local, err := gp.Transform(inv)
		if err != nil {
			return ofdgo.Box{}, false
		}
		if len(local) == 0 {
			continue
		}
		bounds, err := local.Bounds()
		if err != nil {
			return ofdgo.Box{}, false
		}
		minX = math.Min(minX, bounds.X)
		minY = math.Min(minY, bounds.Y)
		maxX = math.Max(maxX, bounds.X+bounds.W)
		maxY = math.Max(maxY, bounds.Y+bounds.H)
		found = true
	}
	if !found || math.IsNaN(minX) || math.IsNaN(minY) || math.IsNaN(maxX) || math.IsNaN(maxY) || math.IsInf(minX, 0) || math.IsInf(minY, 0) || math.IsInf(maxX, 0) || math.IsInf(maxY, 0) {
		return ofdgo.Box{}, false
	}
	w, h := maxX-minX, maxY-minY
	if w <= 0 || h <= 0 {
		return ofdgo.Box{}, false
	}
	return ofdgo.Box{X: minX, Y: minY, W: w, H: h}, true
}

// optionalString 读取可选字符串参数，非字符串值返回空字符串
// 入参: v 平台参数值
// 返回: string 字符串内容
func optionalString(v platformValue) string {
	if v.Type() == platformTypeString {
		return v.String()
	}
	return ""
}

// cloneWebUIVPreferences 复制视图首选项结构，避免外部修改影响会话文档缓存
// 入参: v 原始视图首选项指针
// 返回: *ofdgo.VPreferences 独立副本
func cloneWebUIVPreferences(v *ofdgo.VPreferences) *ofdgo.VPreferences {
	if v == nil {
		return nil
	}
	copied := *v
	if v.HideToolbar != nil {
		value := *v.HideToolbar
		copied.HideToolbar = &value
	}
	if v.HideMenubar != nil {
		value := *v.HideMenubar
		copied.HideMenubar = &value
	}
	if v.HideWindowUI != nil {
		value := *v.HideWindowUI
		copied.HideWindowUI = &value
	}
	if v.Zoom != nil {
		value := *v.Zoom
		copied.Zoom = &value
	}
	return &copied
}

// sameDocumentSignatures 判断前后文档是否均无签章，已签章文档单页编辑可能影响验签状态需重检
// 入参: previous 原阅读器, current 新阅读器
// 返回: bool 是否均无签章可跳过签名重检
func sameDocumentSignatures(previous, current *ofdgo.Reader) bool {
	if previous == nil || current == nil {
		return false
	}
	prevBodies := previous.OFD().DocBody
	currBodies := current.OFD().DocBody
	if len(prevBodies) == 0 || len(prevBodies) != len(currBodies) {
		return false
	}
	for i := range prevBodies {
		if prevBodies[i].Signatures != "" || currBodies[i].Signatures != "" {
			return false
		}
	}
	return true
}

// sameExternalCustomTags 比较前后文档的外部自定义标引，排除编辑器内部排版标引
// 入参: ctx 取消上下文, previous 原阅读器, current 新阅读器
// 返回: bool 外部自定义标引是否未变化
func sameExternalCustomTags(ctx context.Context, previous, current *ofdgo.Reader) bool {
	prevDoc, prevErr := previous.DocStructureContext(ctx)
	currDoc, currErr := current.DocStructureContext(ctx)
	if prevErr != nil || currErr != nil {
		return false
	}
	prevEmpty := prevDoc.CustomTags.Path == "" && len(prevDoc.CustomTags.CustomTag) == 0
	currEmpty := currDoc.CustomTags.Path == "" && len(currDoc.CustomTags.CustomTag) == 0
	if prevEmpty && currEmpty {
		return true
	}
	prevTags, prevTagErr := previous.CustomTagsContext(ctx)
	currTags, currTagErr := current.CustomTagsContext(ctx)
	if prevTagErr != nil || currTagErr != nil {
		return false
	}
	return slices.Equal(externalCustomTags(prevTags), externalCustomTags(currTags))
}

// externalCustomTags 过滤掉编辑器内部普通文字、富文本、表格、页眉页脚与条码排版标引
// 入参: tags 完整自定义标引列表
// 返回: []ofdgo.CustomTag 外部自定义标引列表
func externalCustomTags(tags []ofdgo.CustomTag) []ofdgo.CustomTag {
	var result []ofdgo.CustomTag
	for _, tag := range tags {
		if tag.TypeID == webuiRichTextTagType && tag.NameSpace == webuiRichTextNamespace {
			continue
		}
		if tag.TypeID == webuiTextTagType && tag.NameSpace == webuiTextNamespace {
			continue
		}
		if tag.TypeID == webuiTableTagType && tag.NameSpace == webuiTableNamespace {
			continue
		}
		if tag.TypeID == webuiHeaderFooterTagType && tag.NameSpace == webuiHeaderFooterNamespace {
			continue
		}
		if tag.TypeID == webuiBarcodeTagType && tag.NameSpace == webuiBarcodeNamespace {
			continue
		}
		result = append(result, tag)
	}
	return result
}

// sameDocumentTemplates 比较前后文档的模板页声明及模板文件内容是否一致
// 入参: previous 原阅读器, current 新阅读器
// 返回: bool 模板页是否未变化
func sameDocumentTemplates(previous, current *ofdgo.Reader) bool {
	prevDoc, prevErr := previous.DocStructure()
	currDoc, currErr := current.DocStructure()
	if prevErr != nil || currErr != nil {
		return false
	}
	prevTemplates := prevDoc.CommonData.TemplatePage
	currTemplates := currDoc.CommonData.TemplatePage
	if len(prevTemplates) != len(currTemplates) {
		return false
	}
	for i := range prevTemplates {
		if prevTemplates[i].ID != currTemplates[i].ID || prevTemplates[i].BaseLoc != currTemplates[i].BaseLoc {
			return false
		}
		prevData, prevReadErr := previous.ResData(prevTemplates[i].BaseLoc)
		currData, currReadErr := current.ResData(currTemplates[i].BaseLoc)
		if prevReadErr != nil || currReadErr != nil || !bytes.Equal(prevData, currData) {
			return false
		}
	}
	return true
}

// hasUTF16BOM 判断字节切片是否以UTF-16字节序标记开头
// 入参: data 原始字节数据
// 返回: bool 是否包含UTF-16 BOM
func hasUTF16BOM(data []byte) bool {
	return len(data) >= 2 && ((data[0] == 0xFF && data[1] == 0xFE) || (data[0] == 0xFE && data[1] == 0xFF))
}

// containsFoldASCII 不区分ASCII大小写判断目标字节串是否存在
// 入参: data 源字节切片, token 待匹配的ASCII字节串
// 返回: bool 是否包含匹配片段
func containsFoldASCII(data, token []byte) bool {
	n := len(token)
	if n == 0 || len(data) < n {
		return false
	}
	limit := len(data) - n
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < n; j++ {
			a, b := data[i+j], token[j]
			if a == b {
				continue
			}
			lowerB := b | 0x20
			if lowerB < 'a' || lowerB > 'z' || (a|0x20) != lowerB {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// marshalPageTextPayload 序列化精简后的页面文字载荷，省略前端不使用的逐字区域且不修改原始PageText
// 入参: text 页面文字
// 返回: []byte JSON字节, error 编码错误
func marshalPageTextPayload(text *ofdgo.PageText) ([]byte, error) {
	payload := pageTextPayload{}
	if text != nil && len(text.Runs) > 0 {
		payload.Runs = make([]pageTextRun, len(text.Runs))
		for i, run := range text.Runs {
			payload.Runs[i] = pageTextRun{ID: run.ID, Text: run.Text, Spans: run.Spans}
		}
	}
	return json.Marshal(payload)
}

// svgPathMergeModeFromValue 将布尔、数字或字符串转换为SVG路径合并模式
// 入参: value 平台参数值
// 返回: ofdgo.SVGPathMergeMode 合并模式, error 参数错误
func svgPathMergeModeFromValue(value platformValue) (ofdgo.SVGPathMergeMode, error) {
	switch value.Type() {
	case platformTypeBoolean:
		if value.Bool() {
			return ofdgo.SVGPathMergeAuto, nil
		}
		return ofdgo.SVGPathMergeOff, nil
	case platformTypeNumber:
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < float64(ofdgo.SVGPathMergeAuto) || f > float64(ofdgo.SVGPathMergeFull) {
			return ofdgo.SVGPathMergeAuto, fmt.Errorf("invalid svgPathMerge mode %v", f)
		}
		return ofdgo.SVGPathMergeMode(int(f)), nil
	case platformTypeString:
		switch strings.ToLower(strings.TrimSpace(value.String())) {
		case "", "auto", "true":
			return ofdgo.SVGPathMergeAuto, nil
		case "off", "none", "false":
			return ofdgo.SVGPathMergeOff, nil
		case "full":
			return ofdgo.SVGPathMergeFull, nil
		default:
			return ofdgo.SVGPathMergeAuto, fmt.Errorf("invalid svgPathMerge mode %q", value.String())
		}
	default:
		return ofdgo.SVGPathMergeAuto, fmt.Errorf("invalid svgPathMerge option")
	}
}

// svgPathMergeFromJS 解析SVG路径合并配置，支持布尔、模式字符串/数字或对象
// 入参: value 平台参数值
// 返回: ofdgo.SVGPathMergeOptions 路径合并选项, error 参数错误
func svgPathMergeFromJS(value platformValue) (ofdgo.SVGPathMergeOptions, error) {
	if value.Type() != platformTypeObject {
		mode, err := svgPathMergeModeFromValue(value)
		if err != nil {
			return ofdgo.SVGPathMergeOptions{}, err
		}
		return ofdgo.SVGPathMergeOptions{Mode: mode}, nil
	}
	var opts ofdgo.SVGPathMergeOptions
	if modeVal := value.Get("mode"); !isNilValue(modeVal) {
		mode, err := svgPathMergeModeFromValue(modeVal)
		if err != nil {
			return ofdgo.SVGPathMergeOptions{}, err
		}
		opts.Mode = mode
	}
	if v := value.Get("maxExtent"); v.Type() == platformTypeNumber {
		opts.MaxExtent = v.Float()
	}
	if v := value.Get("maxOps"); v.Type() == platformTypeNumber {
		opts.MaxOps = v.Int()
	}
	if v := value.Get("maxBytes"); v.Type() == platformTypeNumber {
		opts.MaxBytes = v.Int()
	}
	return opts, nil
}

// isSVGASCIIControlOrSpace 判断字节是否为ASCII空白或控制字符
// 入参: b 待检测字节
// 返回: bool 是否为空白或控制字符
func isSVGASCIIControlOrSpace(b byte) bool {
	return b <= 0x20 || b == 0x7f
}

// isSVGIdentChar 判断字节是否为SVG标签或属性标识符字符
// 入参: b 待检测字节
// 返回: bool 是否为标识符字符
func isSVGIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// isSVGSafeLocalIDChar 判断字节是否为本地片段引用允许的安全字符
// 入参: b 待检测字节
// 返回: bool 是否安全
func isSVGSafeLocalIDChar(b byte) bool {
	return isSVGIdentChar(b) || b == '.' || b == ':'
}

// isSVGSafePlaceholderChar 判断字节是否为内部图片占位符允许的安全字符
// 入参: b 待检测字节
// 返回: bool 是否安全
func isSVGSafePlaceholderChar(b byte) bool {
	return isSVGIdentChar(b) || b == '.'
}

// matchSVGFoldIgnoreWS 从指定下标起忽略空白与控制符进行不区分大小写的子串匹配
// 入参: data 字节切片, start 起始下标, pattern 小写模式串
// 返回: bool 是否命中
func matchSVGFoldIgnoreWS(data []byte, start int, pattern string) bool {
	if len(pattern) == 0 || start >= len(data) {
		return false
	}
	c0 := data[start]
	if c0 >= 'A' && c0 <= 'Z' {
		c0 += 'a' - 'A'
	}
	if c0 != pattern[0] {
		return false
	}
	pos := start + 1
	for pi := 1; pi < len(pattern); pi++ {
		for pos < len(data) && isSVGASCIIControlOrSpace(data[pos]) {
			pos++
		}
		if pos >= len(data) {
			return false
		}
		c := data[pos]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != pattern[pi] {
			return false
		}
		pos++
	}
	return true
}

// matchSVGAttrEquals 判断指定下标是否匹配目标属性名后接可选空白控制符与等号
// 入参: data 字节切片, start 属性起始下标, name 小写属性名
// 返回: int 等号后的下标，未命中返回-1
func matchSVGAttrEquals(data []byte, start int, name string) int {
	if start+len(name) >= len(data) {
		return -1
	}
	if start > 0 && isSVGIdentChar(data[start-1]) {
		return -1
	}
	for k := range len(name) {
		c := data[start+k]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != name[k] {
			return -1
		}
	}
	pos := start + len(name)
	for pos < len(data) && isSVGASCIIControlOrSpace(data[pos]) {
		pos++
	}
	if pos < len(data) && data[pos] == '=' {
		return pos + 1
	}
	return -1
}

// svgHexByte 解析两位十六进制ASCII字符为对应字节
// 入参: hi 高位字符, lo 低位字符
// 返回: byte 解码字节, bool 是否为合法十六进制
func svgHexByte(hi, lo byte) (byte, bool) {
	decode := func(b byte) (byte, bool) {
		switch {
		case b >= '0' && b <= '9':
			return b - '0', true
		case b >= 'a' && b <= 'f':
			return b - 'a' + 10, true
		case b >= 'A' && b <= 'F':
			return b - 'A' + 10, true
		default:
			return 0, false
		}
	}
	h, ok1 := decode(hi)
	l, ok2 := decode(lo)
	if !ok1 || !ok2 {
		return 0, false
	}
	return (h << 4) | l, true
}

// isSVGSafeNativeResourceURL 严格校验/__native/resource/路径不含穿越、编码变体、反斜杠与协议头
// 入参: val 待校验属性字节切片
// 返回: bool 是否为安全的原生资源路径
func isSVGSafeNativeResourceURL(val []byte) bool {
	const prefix = "/__native/resource/"
	if len(val) <= len(prefix) || !bytes.HasPrefix(val, []byte(prefix)) {
		return false
	}
	rest := val[len(prefix):]
	cut := bytes.IndexAny(rest, "?#")
	pathPart := rest
	var suffix []byte
	if cut >= 0 {
		pathPart = rest[:cut]
		suffix = rest[cut:]
	}
	if len(pathPart) == 0 || pathPart[0] == '/' || pathPart[len(pathPart)-1] == '/' {
		return false
	}
	for i := 0; i < len(pathPart); i++ {
		b := pathPart[i]
		if b == ':' || b == '\\' || isSVGASCIIControlOrSpace(b) {
			return false
		}
		if b == '%' {
			if i+2 >= len(pathPart) {
				return false
			}
			decoded, ok := svgHexByte(pathPart[i+1], pathPart[i+2])
			if !ok || decoded <= 0x1f || decoded == 0x7f || decoded == '.' || decoded == '/' || decoded == '\\' || decoded == '%' || decoded == ':' {
				return false
			}
			i += 2
		}
	}
	segStart := 0
	for i := 0; i <= len(pathPart); i++ {
		if i < len(pathPart) && pathPart[i] != '/' {
			continue
		}
		seg := pathPart[segStart:i]
		if len(seg) == 0 || bytes.Equal(seg, []byte(".")) || bytes.Equal(seg, []byte("..")) || bytes.Contains(seg, []byte("..")) {
			return false
		}
		segStart = i + 1
	}
	if len(suffix) > 0 {
		if bytes.Contains(suffix, []byte("..")) {
			return false
		}
		for i := 0; i < len(suffix); i++ {
			b := suffix[i]
			if b == '\\' || isSVGASCIIControlOrSpace(b) {
				return false
			}
			if b == '%' {
				if i+2 >= len(suffix) {
					return false
				}
				decoded, ok := svgHexByte(suffix[i+1], suffix[i+2])
				if !ok || decoded <= 0x1f || decoded == 0x7f || decoded == '.' || decoded == '/' || decoded == '\\' {
					return false
				}
				i += 2
			}
		}
	}
	return true
}

// isSVGSafeImagePlaceholder 严格校验ofdgo-image-*占位符仅匹配64位十六进制摘要或r前缀安全光栅键
// 入参: val 待校验属性字节切片
// 返回: bool 是否为合法内部图片占位符
func isSVGSafeImagePlaceholder(val []byte) bool {
	const prefix = "ofdgo-image-"
	if len(val) <= len(prefix) || !bytes.HasPrefix(val, []byte(prefix)) {
		return false
	}
	rest := val[len(prefix):]
	if len(rest) == 64 {
		allHex := true
		for i := range rest {
			b := rest[i]
			if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
				allHex = false
				break
			}
		}
		if allHex {
			return true
		}
	}
	if len(rest) < 2 || rest[0] != 'r' || bytes.Contains(rest, []byte("..")) {
		return false
	}
	for i := 1; i < len(rest); i++ {
		if !isSVGSafePlaceholderChar(rest[i]) {
			return false
		}
	}
	return true
}

// isSVGSafeHrefValue 严格校验href或xlink:href属性值是否属于绝对安全白名单
// 入参: val 属性原始字节切片
// 返回: bool 是否确认安全
func isSVGSafeHrefValue(val []byte) bool {
	if len(val) == 0 {
		return false
	}
	for i := range val {
		b := val[i]
		if b == '&' || b == '\\' || isSVGASCIIControlOrSpace(b) {
			return false
		}
	}
	if val[0] == '#' {
		return len(val) > 1
	}
	if bytes.HasPrefix(val, []byte("/__native/resource/")) {
		return isSVGSafeNativeResourceURL(val)
	}
	if bytes.HasPrefix(val, []byte("ofdgo-image-")) {
		return isSVGSafeImagePlaceholder(val)
	}
	if len(val) > 5 && bytes.EqualFold(val[:5], []byte("blob:")) {
		return true
	}
	if len(val) > 11 && bytes.EqualFold(val[:11], []byte("data:image/")) {
		rest := val[11:]
		semi := bytes.IndexByte(rest, ';')
		if semi <= 0 {
			return false
		}
		subtype := rest[:semi]
		return bytes.EqualFold(subtype, []byte("png")) ||
			bytes.EqualFold(subtype, []byte("jpeg")) ||
			bytes.EqualFold(subtype, []byte("jpg")) ||
			bytes.EqualFold(subtype, []byte("webp")) ||
			bytes.EqualFold(subtype, []byte("gif")) ||
			bytes.EqualFold(subtype, []byte("bmp"))
	}
	return false
}

// isSVGSafeLocalURLFunc 判断url(调用是否严格为本地片段引用且无外部地址或逃逸语法
// 入参: data 字节切片, openParen 左括号所在下标
// 返回: bool 是否为严格本地锚点引用
func isSVGSafeLocalURLFunc(data []byte, openParen int) bool {
	pos := openParen + 1
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t') {
		pos++
	}
	if pos >= len(data) {
		return false
	}
	var quote byte
	if data[pos] == '"' || data[pos] == '\'' {
		quote = data[pos]
		pos++
	}
	if pos >= len(data) || data[pos] != '#' {
		return false
	}
	pos++
	idStart := pos
	for pos < len(data) && isSVGSafeLocalIDChar(data[pos]) {
		pos++
	}
	if pos == idStart {
		return false
	}
	if quote != 0 {
		if pos >= len(data) || data[pos] != quote {
			return false
		}
		pos++
	}
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t') {
		pos++
	}
	return pos < len(data) && data[pos] == ')'
}

// isWASMSVGBytesSafe 零分配快速校验SVG字节流是否安全，安全边界不弱于前端sanitizeSVG
// 入参: data SVG原始字节切片
// 返回: bool 是否确认绝对安全，存在任何复杂或可疑语法均返回false交由前端完整净化
func isWASMSVGBytesSafe(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	inTag := false
	var tagQuote byte
	for i := range data {
		b := data[i]
		if b == 0 {
			return false
		}
		if inTag {
			if b == '&' {
				return false
			}
			if tagQuote != 0 {
				if b == tagQuote {
					tagQuote = 0
				}
			} else {
				if b == '"' || b == '\'' {
					tagQuote = b
				} else if b == '>' {
					inTag = false
				}
			}
		}
		if b == '<' {
			if i+1 >= len(data) || data[i+1] == '!' || data[i+1] == '?' {
				return false
			}
			inTag = true
			tagQuote = 0
			j := i + 1
			if j < len(data) && data[j] == '/' {
				j++
			}
			nameStart := j
			for j < len(data) && !isSVGASCIIControlOrSpace(data[j]) && data[j] != '>' && data[j] != '/' {
				c := data[j]
				if !isSVGIdentChar(c) && c != ':' {
					return false
				}
				j++
			}
			tag := data[nameStart:j]
			if len(tag) == 0 || len(tag) > 32 {
				return false
			}
			if colon := bytes.LastIndexByte(tag, ':'); colon >= 0 {
				tag = tag[colon+1:]
			}
			if len(tag) >= 3 && len(tag) <= 16 {
				var lower [16]byte
				for k := range tag {
					c := tag[k]
					if c >= 'A' && c <= 'Z' {
						c += 'a' - 'A'
					}
					lower[k] = c
				}
				switch string(lower[:len(tag)]) {
				case "script", "style", "foreignobject", "iframe", "object", "embed", "applet", "frame", "frameset", "meta", "link", "base", "animate", "set", "animatemotion", "animatetransform", "handler", "listener", "title", "desc":
					return false
				}
			}
			continue
		}
		switch b {
		case 'o', 'O':
			if (i == 0 || !isSVGIdentChar(data[i-1])) && i+2 < len(data) && (data[i+1] == 'n' || data[i+1] == 'N') {
				k := i + 2
				for k < len(data) && isSVGIdentChar(data[k]) {
					k++
				}
				for k < len(data) && isSVGASCIIControlOrSpace(data[k]) {
					k++
				}
				if k < len(data) && data[k] == '=' {
					return false
				}
			}
		case 's', 'S':
			if matchSVGAttrEquals(data, i, "style") >= 0 || matchSVGAttrEquals(data, i, "src") >= 0 {
				return false
			}
		case 'a', 'A':
			if matchSVGAttrEquals(data, i, "action") >= 0 {
				return false
			}
		case 'f', 'F':
			if matchSVGAttrEquals(data, i, "formaction") >= 0 {
				return false
			}
		case 'p', 'P':
			if matchSVGAttrEquals(data, i, "poster") >= 0 {
				return false
			}
		case 'c', 'C':
			if matchSVGAttrEquals(data, i, "codebase") >= 0 {
				return false
			}
		case 'd', 'D':
			if matchSVGAttrEquals(data, i, "data") >= 0 {
				return false
			}
			if matchSVGFoldIgnoreWS(data, i, "data:text/html") || matchSVGFoldIgnoreWS(data, i, "data:image/svg") {
				return false
			}
		case 'j', 'J':
			if matchSVGFoldIgnoreWS(data, i, "javascript:") {
				return false
			}
		case 'v', 'V':
			if matchSVGFoldIgnoreWS(data, i, "vbscript:") {
				return false
			}
		case 'e', 'E':
			if matchSVGFoldIgnoreWS(data, i, "expression(") {
				return false
			}
		case 'b', 'B':
			if matchSVGFoldIgnoreWS(data, i, "behavior:") {
				return false
			}
		case '-':
			if matchSVGFoldIgnoreWS(data, i, "-moz-binding") {
				return false
			}
		case '@':
			if matchSVGFoldIgnoreWS(data, i, "@import") {
				return false
			}
		case 'u', 'U':
			if (i == 0 || !isSVGIdentChar(data[i-1])) && i+3 < len(data) && (data[i+1] == 'r' || data[i+1] == 'R') && (data[i+2] == 'l' || data[i+2] == 'L') {
				k := i + 3
				for k < len(data) && isSVGASCIIControlOrSpace(data[k]) {
					k++
				}
				if k < len(data) && data[k] == '(' && !isSVGSafeLocalURLFunc(data, k) {
					return false
				}
			}
		case 'h', 'H':
			if afterEq := matchSVGAttrEquals(data, i, "href"); afterEq >= 0 {
				k := afterEq
				for k < len(data) && isSVGASCIIControlOrSpace(data[k]) {
					k++
				}
				if k >= len(data) || (data[k] != '"' && data[k] != '\'') {
					return false
				}
				q := data[k]
				k++
				end := bytes.IndexByte(data[k:], q)
				if end < 0 {
					return false
				}
				if !isSVGSafeHrefValue(data[k : k+end]) {
					return false
				}
			}
		}
	}
	return !inTag && tagQuote == 0
}

// ooxLayoutModeFromJS 解析Office导出版式模式字符串或枚举值
// 入参: value 平台参数值
// 返回: ofdgo.OOXLayoutMode 版式模式, error 参数错误
func ooxLayoutModeFromJS(value platformValue) (ofdgo.OOXLayoutMode, error) {
	switch value.Type() {
	case platformTypeString:
		switch strings.ToLower(strings.TrimSpace(value.String())) {
		case "", "auto":
			return ofdgo.OOXLayoutAuto, nil
		case "flow":
			return ofdgo.OOXLayoutFlow, nil
		case "exact":
			return ofdgo.OOXLayoutExact, nil
		default:
			return ofdgo.OOXLayoutAuto, fmt.Errorf("invalid ooxLayout %q", value.String())
		}
	case platformTypeNumber:
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < float64(ofdgo.OOXLayoutAuto) || f > float64(ofdgo.OOXLayoutExact) {
			return ofdgo.OOXLayoutAuto, fmt.Errorf("invalid ooxLayout %v", f)
		}
		return ofdgo.OOXLayoutMode(int(f)), nil
	default:
		return ofdgo.OOXLayoutAuto, fmt.Errorf("invalid ooxLayout option")
	}
}

// applyOOXExportFromJS 从扁平选项或ooxExport对象中解析Office导出选项并增量覆写目标配置
// 入参: dst 目标Office导出选项指针, value 平台参数对象
// 返回: bool 是否包含显式配置, error 参数错误
func applyOOXExportFromJS(dst *ofdgo.OOXExportOptions, value platformValue) (bool, error) {
	if dst == nil || isNilValue(value) || value.Type() != platformTypeObject {
		return false, nil
	}
	has := false
	parseObj := func(obj platformValue) error {
		if v := obj.Get("layoutMode"); !isNilValue(v) {
			mode, err := ooxLayoutModeFromJS(v)
			if err != nil {
				return err
			}
			dst.LayoutMode = mode
			has = true
		}
		if v := obj.Get("ooxLayout"); !isNilValue(v) {
			mode, err := ooxLayoutModeFromJS(v)
			if err != nil {
				return err
			}
			dst.LayoutMode = mode
			has = true
		}
		if v := obj.Get("embedFonts"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxEmbedFonts option")
			}
			dst.EmbedFonts = v.Bool()
			has = true
		}
		if v := obj.Get("ooxEmbedFonts"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxEmbedFonts option")
			}
			dst.EmbedFonts = v.Bool()
			has = true
		}
		if v := obj.Get("preserveVectors"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxPreserveVectors option")
			}
			b := v.Bool()
			dst.PreserveVectors = &b
			has = true
		}
		if v := obj.Get("ooxPreserveVectors"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxPreserveVectors option")
			}
			b := v.Bool()
			dst.PreserveVectors = &b
			has = true
		}
		return nil
	}
	if nested := value.Get("ooxExport"); !isNilValue(nested) {
		if nested.Type() != platformTypeObject {
			return false, fmt.Errorf("invalid ooxExport option")
		}
		if err := parseObj(nested); err != nil {
			return false, err
		}
	}
	if err := parseObj(value); err != nil {
		return false, err
	}
	return has, nil
}

// ooxExportFromJS 从扁平选项或ooxExport对象中解析Office导出选项
// 入参: value 平台参数对象
// 返回: ofdgo.OOXExportOptions Office导出选项, bool 是否包含显式配置, error 参数错误
func ooxExportFromJS(value platformValue) (ofdgo.OOXExportOptions, bool, error) {
	var opts ofdgo.OOXExportOptions
	has, err := applyOOXExportFromJS(&opts, value)
	if err != nil {
		return ofdgo.OOXExportOptions{}, false, err
	}
	if has && opts.PreserveVectors == nil {
		v := true
		opts.PreserveVectors = &v
	}
	return opts, has, nil
}

// cloneWebUIOOXExportOptions 深拷贝Office导出选项以隔离PreserveVectors指针
// 入参: options 源Office导出选项
// 返回: ofdgo.OOXExportOptions 独立副本
func cloneWebUIOOXExportOptions(options ofdgo.OOXExportOptions) ofdgo.OOXExportOptions {
	if options.PreserveVectors != nil {
		v := *options.PreserveVectors
		options.PreserveVectors = &v
	}
	return options
}

// cloneWebUIHTMLOptions 深拷贝HTML导出选项以隔离可选布尔指针
// 入参: options 源HTML导出选项
// 返回: ofdgo.HTMLOptions 独立副本
func cloneWebUIHTMLOptions(options ofdgo.HTMLOptions) ofdgo.HTMLOptions {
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

// contentModeFromJS 将前端字符串解析为固定版式文档导出的内容形态
// 入参: value 平台参数值
// 返回: ofdgo.ContentMode 内容形态, error 参数错误
func contentModeFromJS(value platformValue) (ofdgo.ContentMode, error) {
	if value.Type() != platformTypeString {
		return ofdgo.ContentModeVector, fmt.Errorf("内容形态选项无效")
	}
	switch strings.ToLower(strings.TrimSpace(value.String())) {
	case "", "vector":
		return ofdgo.ContentModeVector, nil
	case "image":
		return ofdgo.ContentModeImage, nil
	case "gray":
		return ofdgo.ContentModeGray, nil
	case "mono":
		return ofdgo.ContentModeMono, nil
	default:
		return ofdgo.ContentModeVector, fmt.Errorf("不支持的内容形态%q", value.String())
	}
}

// htmlModeFromJS 将前端字符串或枚举值解析为HTML导出模式
// 入参: value 平台参数值
// 返回: ofdgo.HTMLMode HTML导出模式, error 参数错误
func htmlModeFromJS(value platformValue) (ofdgo.HTMLMode, error) {
	switch value.Type() {
	case platformTypeString:
		switch strings.ToLower(strings.TrimSpace(value.String())) {
		case "", "auto":
			return ofdgo.HTMLModeAuto, nil
		case "fixed", "exact":
			return ofdgo.HTMLModeFixed, nil
		case "flow":
			return ofdgo.HTMLModeFlow, nil
		case "slides", "slide":
			return ofdgo.HTMLModeSlides, nil
		default:
			return ofdgo.HTMLModeAuto, fmt.Errorf("invalid htmlMode %q", value.String())
		}
	case platformTypeNumber:
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f > float64(ofdgo.HTMLModeSlides) {
			return ofdgo.HTMLModeAuto, fmt.Errorf("invalid htmlMode %v", f)
		}
		return ofdgo.HTMLMode(int(f)), nil
	default:
		return ofdgo.HTMLModeAuto, fmt.Errorf("invalid htmlMode option")
	}
}

// applyHTMLOptionsFromJS 从扁平选项或html对象中解析HTML导出选项并增量覆写目标配置
// 入参: dst 目标HTML导出选项指针, value 平台参数对象
// 返回: bool 是否包含显式配置, error 参数错误
func applyHTMLOptionsFromJS(dst *ofdgo.HTMLOptions, value platformValue) (bool, error) {
	if dst == nil || isNilValue(value) || value.Type() != platformTypeObject {
		return false, nil
	}
	has := false
	parseObj := func(obj platformValue, allowShort bool) error {
		parseMode := func(key string) error {
			if v := obj.Get(key); !isNilValue(v) {
				mode, err := htmlModeFromJS(v)
				if err != nil {
					return err
				}
				dst.Mode = mode
				has = true
			}
			return nil
		}
		parseBool := func(shortKey, longKey string, allowAuto bool, apply func(*bool)) error {
			parseOne := func(v platformValue) error {
				if isNilValue(v) {
					return nil
				}
				if v.Type() == platformTypeBoolean {
					b := v.Bool()
					apply(&b)
					has = true
					return nil
				}
				if allowAuto && v.Type() == platformTypeString {
					s := strings.ToLower(strings.TrimSpace(v.String()))
					if s == "" || s == "auto" {
						apply(nil)
						has = true
						return nil
					}
				}
				return fmt.Errorf("invalid %s option", longKey)
			}
			if allowShort {
				if err := parseOne(obj.Get(shortKey)); err != nil {
					return err
				}
			}
			return parseOne(obj.Get(longKey))
		}
		parseString := func(shortKey, longKey string, apply func(string)) error {
			parseOne := func(v platformValue) error {
				if isNilValue(v) {
					return nil
				}
				if v.Type() != platformTypeString {
					return fmt.Errorf("invalid %s option", longKey)
				}
				apply(strings.TrimSpace(v.String()))
				has = true
				return nil
			}
			if allowShort {
				if err := parseOne(obj.Get(shortKey)); err != nil {
					return err
				}
			}
			return parseOne(obj.Get(longKey))
		}
		parseInt := func(shortKey, longKey string, apply func(int)) error {
			parseOne := func(v platformValue) error {
				if isNilValue(v) {
					return nil
				}
				if v.Type() != platformTypeNumber {
					return fmt.Errorf("invalid %s option", longKey)
				}
				f := v.Float()
				if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f > float64(math.MaxInt32) {
					return fmt.Errorf("invalid %s option", longKey)
				}
				apply(int(f))
				has = true
				return nil
			}
			if allowShort {
				if err := parseOne(obj.Get(shortKey)); err != nil {
					return err
				}
			}
			return parseOne(obj.Get(longKey))
		}
		if allowShort {
			if err := parseMode("mode"); err != nil {
				return err
			}
		}
		if err := parseMode("htmlMode"); err != nil {
			return err
		}
		if err := parseString("title", "htmlTitle", func(s string) {
			dst.Title = s
		}); err != nil {
			return err
		}
		if err := parseString("lang", "htmlLang", func(s string) {
			dst.Lang = s
		}); err != nil {
			return err
		}
		if err := parseBool("includeOutline", "htmlIncludeOutline", true, func(b *bool) {
			if b == nil {
				dst.IncludeOutline = nil
				return
			}
			v := *b
			dst.IncludeOutline = &v
		}); err != nil {
			return err
		}
		if err := parseBool("includeNotes", "htmlIncludeNotes", false, func(b *bool) {
			if b != nil {
				dst.IncludeNotes = *b
			}
		}); err != nil {
			return err
		}
		if err := parseBool("embed", "htmlEmbed", false, func(b *bool) {
			if b != nil {
				dst.Embed = *b
			}
		}); err != nil {
			return err
		}
		if err := parseInt("autoPlayMs", "htmlAutoPlayMs", func(ms int) {
			dst.AutoPlayMs = ms
		}); err != nil {
			return err
		}
		if err := parseBool("textAsPath", "htmlTextAsPath", false, func(b *bool) {
			if b != nil {
				dst.TextAsPath = *b
			}
		}); err != nil {
			return err
		}
		return parseBool("interactiveAnimations", "htmlInteractiveAnimations", true, func(b *bool) {
			if b == nil {
				dst.InteractiveAnimations = nil
				return
			}
			v := *b
			dst.InteractiveAnimations = &v
		})
	}
	if nested := value.Get("html"); !isNilValue(nested) {
		if nested.Type() != platformTypeObject {
			return false, fmt.Errorf("invalid html option")
		}
		if err := parseObj(nested, true); err != nil {
			return false, err
		}
	}
	if err := parseObj(value, false); err != nil {
		return false, err
	}
	return has, nil
}

// htmlOptionsFromJS 从扁平选项或html对象中解析HTML导出选项
// 入参: value 平台参数对象
// 返回: ofdgo.HTMLOptions HTML导出选项, bool 是否包含显式配置, error 参数错误
func htmlOptionsFromJS(value platformValue) (ofdgo.HTMLOptions, bool, error) {
	var opts ofdgo.HTMLOptions
	has, err := applyHTMLOptionsFromJS(&opts, value)
	if err != nil {
		return ofdgo.HTMLOptions{}, false, err
	}
	return opts, has, nil
}

// cloneWebUIOOXImportOptions 深拷贝Office导入选项以隔离指针与工作表切片
// 入参: options 源Office导入选项
// 返回: ofdgo.OOXImportOptions 独立副本
func cloneWebUIOOXImportOptions(options ofdgo.OOXImportOptions) ofdgo.OOXImportOptions {
	if options.ExcelShowGridLines != nil {
		v := *options.ExcelShowGridLines
		options.ExcelShowGridLines = &v
	}
	if options.ShowComments != nil {
		v := *options.ShowComments
		options.ShowComments = &v
	}
	if len(options.SheetFilter) > 0 {
		options.SheetFilter = slices.Clone(options.SheetFilter)
	}
	return options
}

// normalizeOOXRevisionMode 校验并规范化Word修订视图模式取值
// 入参: raw 原始修订视图模式字符串
// 返回: string 规范化模式名称, error 非法模式错误
func normalizeOOXRevisionMode(raw string) (string, error) {
	mode, ok := ooxgo.NormalizeRevisionMode(raw)
	if !ok {
		return "", fmt.Errorf("invalid revisionMode %q", raw)
	}
	return mode, nil
}

// parseOOXSheetLayoutFromJS 解析并校验Excel工作表布局模式选项
// 入参: value 平台参数值
// 返回: ofdgo.OOXSheetLayout 工作表布局模式, error 参数错误
func parseOOXSheetLayoutFromJS(value platformValue) (ofdgo.OOXSheetLayout, error) {
	if value.Type() == platformTypeString {
		switch strings.ToLower(strings.TrimSpace(value.String())) {
		case "", "auto":
			return ofdgo.OOXSheetLayoutAuto, nil
		case "paged":
			return ofdgo.OOXSheetLayoutPaged, nil
		case "sheet":
			return ofdgo.OOXSheetLayoutSheet, nil
		default:
			return ofdgo.OOXSheetLayoutAuto, fmt.Errorf("invalid ooxExcelSheetLayout %q", value.String())
		}
	}
	if value.Type() == platformTypeNumber {
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return ofdgo.OOXSheetLayoutAuto, fmt.Errorf("invalid ooxExcelSheetLayout %v", f)
		}
		switch int(f) {
		case int(ofdgo.OOXSheetLayoutAuto):
			return ofdgo.OOXSheetLayoutAuto, nil
		case int(ofdgo.OOXSheetLayoutPaged):
			return ofdgo.OOXSheetLayoutPaged, nil
		case int(ofdgo.OOXSheetLayoutSheet):
			return ofdgo.OOXSheetLayoutSheet, nil
		default:
			return ofdgo.OOXSheetLayoutAuto, fmt.Errorf("invalid ooxExcelSheetLayout %v", f)
		}
	}
	return ofdgo.OOXSheetLayoutAuto, fmt.Errorf("invalid ooxExcelSheetLayout option")
}

// parseSkipHiddenSlidesFromJS 解析并校验skipHiddenSlides布尔选项
// 入参: value 平台参数对象
// 返回: bool 是否跳过隐藏幻灯片, bool 是否显式提供, error 参数错误
func parseSkipHiddenSlidesFromJS(value platformValue) (bool, bool, error) {
	if isNilValue(value) || value.Type() != platformTypeObject {
		return false, false, nil
	}
	v := value.Get("skipHiddenSlides")
	if isNilValue(v) {
		return false, false, nil
	}
	if v.Type() != platformTypeBoolean {
		return false, false, fmt.Errorf("invalid skipHiddenSlides option")
	}
	return v.Bool(), true, nil
}

// parseSheetFilterFromJS 解析逗号分隔字符串或字符串数组形式的Excel工作表筛选列表
// 入参: value 平台参数值
// 返回: []string 规范化的工作表名称切片, error 参数错误
func parseSheetFilterFromJS(value platformValue) ([]string, error) {
	if value.Type() == platformTypeString {
		raw := strings.ReplaceAll(value.String(), "，", ",")
		parts := strings.Split(raw, ",")
		var out []string
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	}
	if isArrayValue(value) {
		n := value.Length()
		var out []string
		for i := range n {
			item := value.Index(i)
			if item.Type() != platformTypeString {
				return nil, fmt.Errorf("invalid ooxSheetFilter option")
			}
			if trimmed := strings.TrimSpace(item.String()); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("invalid ooxSheetFilter option")
}

// applyOOXImportFromJS 从扁平选项或ooxImport对象中解析Office导入选项并增量覆写目标配置
// 入参: dst 目标Office导入选项指针, value 平台参数对象
// 返回: bool 是否包含显式配置, error 参数错误
func applyOOXImportFromJS(dst *ofdgo.OOXImportOptions, value platformValue) (bool, error) {
	if dst == nil || isNilValue(value) || value.Type() != platformTypeObject {
		return false, nil
	}
	has := false
	explicitSheetLayout := false
	pagedOverride := false
	parseFit := func(v platformValue) error {
		if v.Type() != platformTypeNumber {
			return fmt.Errorf("invalid ooxExcelFitToWidth option")
		}
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f > float64(math.MaxInt32) {
			return fmt.Errorf("invalid ooxExcelFitToWidth %v", f)
		}
		dst.ExcelFitToWidth = int(f)
		if dst.ExcelFitToWidth > 0 {
			pagedOverride = true
		}
		has = true
		return nil
	}
	parseObj := func(obj platformValue, allowShort bool) error {
		if allowShort {
			if v := obj.Get("excelFitToWidth"); !isNilValue(v) {
				if err := parseFit(v); err != nil {
					return err
				}
			}
			if v := obj.Get("excelAutoLandscape"); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("invalid ooxExcelAutoLandscape option")
				}
				dst.ExcelAutoLandscape = v.Bool()
				if dst.ExcelAutoLandscape {
					pagedOverride = true
				}
				has = true
			}
			if v := obj.Get("excelShowGridLines"); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("invalid ooxExcelShowGridLines option")
				}
				b := v.Bool()
				dst.ExcelShowGridLines = &b
				has = true
			}
			if v := obj.Get("excelEvaluateAutoFilter"); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("invalid ooxExcelEvaluateAutoFilter option")
				}
				dst.ExcelEvaluateAutoFilter = v.Bool()
				has = true
			}
			if v := obj.Get("excelEvaluateFormulasOnOpen"); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("Excel公式重算选项无效")
				}
				dst.ExcelEvaluateFormulasOnOpen = v.Bool()
				has = true
			}
			if v := obj.Get("excelSheetLayout"); !isNilValue(v) {
				mode, err := parseOOXSheetLayoutFromJS(v)
				if err != nil {
					return err
				}
				dst.ExcelSheetLayout = mode
				explicitSheetLayout = true
				has = true
			}
			if v := obj.Get("sourceFileName"); !isNilValue(v) {
				if v.Type() != platformTypeString {
					return fmt.Errorf("invalid ooxSourceFileName option")
				}
				dst.SourceFileName = strings.TrimSpace(v.String())
				has = true
			}
			if v := obj.Get("sheetFilter"); !isNilValue(v) {
				sheets, err := parseSheetFilterFromJS(v)
				if err != nil {
					return err
				}
				dst.SheetFilter = sheets
				has = true
			}
			if v := obj.Get("includeNotesSlides"); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("invalid ooxIncludeNotesSlides option")
				}
				dst.IncludeNotesSlides = v.Bool()
				has = true
			}
		}
		if v := obj.Get("ooxExcelFitToWidth"); !isNilValue(v) {
			if err := parseFit(v); err != nil {
				return err
			}
		}
		if v := obj.Get("ooxExcelAutoLandscape"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxExcelAutoLandscape option")
			}
			dst.ExcelAutoLandscape = v.Bool()
			if dst.ExcelAutoLandscape {
				pagedOverride = true
			}
			has = true
		}
		if v := obj.Get("ooxExcelShowGridLines"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxExcelShowGridLines option")
			}
			b := v.Bool()
			dst.ExcelShowGridLines = &b
			has = true
		}
		if v := obj.Get("ooxExcelEvaluateAutoFilter"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxExcelEvaluateAutoFilter option")
			}
			dst.ExcelEvaluateAutoFilter = v.Bool()
			has = true
		}
		if v := obj.Get("ooxExcelEvaluateFormulasOnOpen"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("Excel公式重算选项无效")
			}
			dst.ExcelEvaluateFormulasOnOpen = v.Bool()
			has = true
		}
		if v := obj.Get("ooxExcelSheetLayout"); !isNilValue(v) {
			mode, err := parseOOXSheetLayoutFromJS(v)
			if err != nil {
				return err
			}
			dst.ExcelSheetLayout = mode
			explicitSheetLayout = true
			has = true
		}
		if v := obj.Get("ooxSourceFileName"); !isNilValue(v) {
			if v.Type() != platformTypeString {
				return fmt.Errorf("invalid ooxSourceFileName option")
			}
			dst.SourceFileName = strings.TrimSpace(v.String())
			has = true
		}
		if v := obj.Get("ooxSheetFilter"); !isNilValue(v) {
			sheets, err := parseSheetFilterFromJS(v)
			if err != nil {
				return err
			}
			dst.SheetFilter = sheets
			has = true
		}
		if v := obj.Get("ooxIncludeNotesSlides"); !isNilValue(v) {
			if v.Type() != platformTypeBoolean {
				return fmt.Errorf("invalid ooxIncludeNotesSlides option")
			}
			dst.IncludeNotesSlides = v.Bool()
			has = true
		}
		for _, key := range []string{"revisionMode", "ooxRevisionMode"} {
			if v := obj.Get(key); !isNilValue(v) {
				if v.Type() != platformTypeString {
					return fmt.Errorf("invalid revisionMode option")
				}
				mode, err := normalizeOOXRevisionMode(v.String())
				if err != nil {
					return err
				}
				dst.RevisionMode = mode
				has = true
			}
		}
		for _, key := range []string{"showComments", "ooxShowComments"} {
			if v := obj.Get(key); !isNilValue(v) {
				if v.Type() != platformTypeBoolean {
					return fmt.Errorf("invalid showComments option")
				}
				b := v.Bool()
				dst.ShowComments = &b
				has = true
			}
		}
		return nil
	}
	if nested := value.Get("ooxImport"); !isNilValue(nested) {
		if nested.Type() != platformTypeObject {
			return false, fmt.Errorf("invalid ooxImport option")
		}
		if err := parseObj(nested, true); err != nil {
			return false, err
		}
	}
	if err := parseObj(value, true); err != nil {
		return false, err
	}
	if !explicitSheetLayout && pagedOverride && dst.ExcelSheetLayout == ofdgo.OOXSheetLayoutSheet {
		dst.ExcelSheetLayout = ofdgo.OOXSheetLayoutPaged
	}
	return has, nil
}

// ooxImportFromJS 从扁平选项或ooxImport对象中解析Office导入选项
// 入参: value 平台参数对象
// 返回: ofdgo.OOXImportOptions Office导入选项, bool 是否包含显式配置, error 参数错误
func ooxImportFromJS(value platformValue) (ofdgo.OOXImportOptions, bool, error) {
	var opts ofdgo.OOXImportOptions
	has, err := applyOOXImportFromJS(&opts, value)
	if err != nil {
		return ofdgo.OOXImportOptions{}, false, err
	}
	return opts, has, nil
}

// hasOOXOpenOption 判断参数对象是否包含Office打开或导入选项键
// 入参: value 平台参数对象
// 返回: bool 是否含相关选项键
func hasOOXOpenOption(value platformValue) bool {
	if isNilValue(value) || value.Type() != platformTypeObject {
		return false
	}
	for _, key := range []string{"ooxImport", "ooxExcelFitToWidth", "ooxExcelAutoLandscape", "ooxExcelShowGridLines", "ooxExcelEvaluateAutoFilter", "ooxExcelEvaluateFormulasOnOpen", "ooxExcelSheetLayout", "ooxSourceFileName", "ooxSheetFilter", "ooxIncludeNotesSlides", "excelFitToWidth", "excelAutoLandscape", "excelShowGridLines", "excelEvaluateAutoFilter", "excelEvaluateFormulasOnOpen", "excelSheetLayout", "sourceFileName", "sheetFilter", "includeNotesSlides", "revisionMode", "ooxRevisionMode", "showComments", "ooxShowComments", "skipHiddenSlides", "fallbackRasterDPI"} {
		if !isNilValue(value.Get(key)) {
			return true
		}
	}
	return false
}

// hasCompatibilityOption 判断参数对象是否显式包含非标准兼容性配置键
// 入参: value 平台参数对象
// 返回: bool 是否含兼容性配置键
func hasCompatibilityOption(value platformValue) bool {
	if isNilValue(value) || value.Type() != platformTypeObject {
		return false
	}
	for _, key := range []string{"ignorePathCase", "relaxImageMask", "transparentStampBackground", "stampOpacity"} {
		if !isNilValue(value.Get(key)) {
			return true
		}
	}
	return false
}

// mapOOXDigitalSignature 将ooxgo数字签名验签结构映射为ofdgo统一导入签名摘要
// 入参: ds 源数字签名信息, certChainVerified 是否已执行X.509证书链信任校验
// 返回: ofdgo.ImportedSignature 导入签名摘要
func mapOOXDigitalSignature(ds ooxgo.DigitalSignatureInfo, certChainVerified bool) ofdgo.ImportedSignature {
	signer := strings.TrimSpace(ds.Signer)
	if signer == "" {
		signer = strings.TrimSpace(ds.Subject)
	}
	revErrStr := ""
	if ds.RevocationErr != nil && !errors.Is(ds.RevocationErr, ooxgo.ErrRevocationNotChecked) {
		revErrStr = ds.RevocationErr.Error()
	}
	return ofdgo.ImportedSignature{
		PartPath:          ds.PartPath,
		Valid:             ds.Valid,
		Signer:            signer,
		SignTime:          ds.SignedAt,
		XAdESLevel:        ds.XAdESLevel,
		SetupID:           ds.SetupID,
		CertChainVerified: certChainVerified,
		CertChainValid:    certChainVerified && ds.CertChainValid,
		CertVerifyError:   ds.CertVerifyError,
		RevocationChecked: ds.RevocationChecked,
		RevocationError:   revErrStr,
		TimestampValid:    ds.TimestampValid,
		TimestampTime:     ds.TimestampTime,
		Comments:          ds.SignatureComments,
		Purpose:           ds.SignaturePurpose,
		Error:             ds.Error,
	}
}

// parseWebUIX509Certs 从PEM或DER字节列表解析全部X.509证书
// 入参: blobs 原始证书字节切片列表
// 返回: []*x509.Certificate 证书列表, error 证书格式错误
func parseWebUIX509Certs(blobs [][]byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for _, raw := range blobs {
		if len(raw) == 0 {
			continue
		}
		if bytes.Contains(raw, []byte("-----BEGIN")) {
			rest := bytes.TrimSpace(raw)
			found := false
			for len(rest) > 0 {
				var block *pem.Block
				block, rest = pem.Decode(rest)
				if block == nil {
					break
				}
				if !strings.Contains(block.Type, "CERTIFICATE") {
					continue
				}
				parsed, err := x509.ParseCertificates(block.Bytes)
				if err != nil {
					return nil, err
				}
				out = append(out, parsed...)
				found = true
			}
			if found {
				continue
			}
			if parsed, err := x509.ParseCertificates(raw); err == nil {
				out = append(out, parsed...)
				continue
			}
			return nil, fmt.Errorf("invalid PEM certificate")
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		parsed, err := x509.ParseCertificates(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed...)
	}
	return out, nil
}

// parseWebUIX509CRLDER 从PEM或DER字节提取单个X.509撤销列表DER载荷
// 入参: raw 原始CRL字节
// 返回: []byte DER编码CRL, error 格式错误
func parseWebUIX509CRLDER(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("empty CRL")
	}
	if bytes.Contains(raw, []byte("-----BEGIN")) {
		if block, _ := pem.Decode(bytes.TrimSpace(raw)); block != nil {
			return block.Bytes, nil
		}
		if raw[0] == 0x30 {
			return raw, nil
		}
		return nil, fmt.Errorf("invalid PEM CRL")
	}
	return raw, nil
}

// parseWebUIOCSPDER 从PEM或DER字节提取单个OCSP响应原始DER载荷
// 入参: raw 原始OCSP响应字节
// 返回: []byte DER编码OCSP响应, error 格式错误
func parseWebUIOCSPDER(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("empty OCSP response")
	}
	if bytes.Contains(raw, []byte("-----BEGIN")) {
		if block, _ := pem.Decode(bytes.TrimSpace(raw)); block != nil {
			return block.Bytes, nil
		}
		if raw[0] == 0x30 {
			return raw, nil
		}
		return nil, fmt.Errorf("invalid PEM OCSP response")
	}
	return raw, nil
}

// validateOOXCRLIssuer 校验直接CRL颁发者证书的CA身份、密钥用途与验证时刻有效性
// 入参: issuer 颁发者证书, at 验证时刻
// 返回: error 颁发者不合格错误
func validateOOXCRLIssuer(issuer *x509.Certificate, at time.Time) error {
	if issuer == nil {
		return fmt.Errorf("missing CRL issuer certificate")
	}
	if !issuer.BasicConstraintsValid || !issuer.IsCA {
		return fmt.Errorf("CRL issuer is not a CA")
	}
	if issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCertSign == 0 {
		return fmt.Errorf("CRL issuer lacks CertSign usage")
	}
	if issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCRLSign == 0 {
		return fmt.Errorf("CRL issuer lacks CRLSign usage")
	}
	if at.Before(issuer.NotBefore) || at.After(issuer.NotAfter) {
		return fmt.Errorf("CRL issuer certificate not valid at verification time")
	}
	if len(issuer.UnhandledCriticalExtensions) != 0 {
		return fmt.Errorf("CRL issuer has unhandled critical extensions")
	}
	return nil
}

// classifyOOXStaleCRLError 将ooxgo离线校验返回的陈旧或未来CRL错误细分为精确的WebUI诊断消息
// 入参: rl 解析后的撤销列表, at 验证时刻, maxAge 最大证据年龄
// 返回: error 细分后的时间窗口错误
func classifyOOXStaleCRLError(rl *x509.RevocationList, at time.Time, maxAge time.Duration) error {
	if rl.ThisUpdate.IsZero() {
		return fmt.Errorf("CRL missing thisUpdate")
	}
	if at.Before(rl.ThisUpdate) {
		return fmt.Errorf("CRL not yet valid")
	}
	if maxAge > 0 && at.Sub(rl.ThisUpdate) > maxAge {
		return fmt.Errorf("CRL expired")
	}
	if rl.NextUpdate.IsZero() {
		if maxAge == 0 {
			return fmt.Errorf("CRL missing nextUpdate")
		}
		return fmt.Errorf("CRL expired")
	}
	if !rl.NextUpdate.After(rl.ThisUpdate) {
		return fmt.Errorf("invalid CRL time window")
	}
	return fmt.Errorf("CRL expired")
}

// countOOXOCSPCertMatches 统计语法合法的BasicOCSPResponse中与目标证书序列号匹配的单条响应数
// 入参: raw DER编码OCSP响应, cert 目标证书
// 返回: int 匹配序列号条数, bool OCSP响应结构是否有效
func countOOXOCSPCertMatches(raw []byte, cert *x509.Certificate) (int, bool) {
	if cert == nil || cert.SerialNumber == nil {
		return 0, false
	}
	var outer struct {
		Status asn1.Enumerated
		Bytes  struct {
			Type     asn1.ObjectIdentifier
			Response []byte
		} `asn1:"optional,explicit,tag:0"`
	}
	if rest, err := asn1.Unmarshal(raw, &outer); err != nil || len(rest) != 0 || outer.Status != 0 || outer.Bytes.Type.String() != "1.3.6.1.5.5.7.48.1.1" || len(outer.Bytes.Response) == 0 {
		return 0, false
	}
	var basic struct {
		TBSResponseData    asn1.RawValue
		SignatureAlgorithm asn1.RawValue
		Signature          asn1.BitString
		Certs              []asn1.RawValue `asn1:"optional,explicit,tag:0"`
	}
	if rest, err := asn1.Unmarshal(outer.Bytes.Response, &basic); err != nil || len(rest) != 0 {
		return 0, false
	}
	var data struct {
		Version    int `asn1:"optional,explicit,tag:0"`
		Responder  asn1.RawValue
		ProducedAt time.Time `asn1:"generalized"`
		Responses  []asn1.RawValue
		Extensions []asn1.RawValue `asn1:"optional,explicit,tag:1"`
	}
	if rest, err := asn1.Unmarshal(basic.TBSResponseData.FullBytes, &data); err != nil || len(rest) != 0 || data.Version != 0 || len(data.Responses) == 0 {
		return 0, false
	}
	matches := 0
	for _, item := range data.Responses {
		if item.Class != asn1.ClassUniversal || item.Tag != asn1.TagSequence || !item.IsCompound {
			return 0, false
		}
		var certID struct {
			Alg      asn1.RawValue
			NameHash []byte
			KeyHash  []byte
			Serial   *big.Int
		}
		if _, err := asn1.Unmarshal(item.Bytes, &certID); err != nil || certID.Serial == nil {
			return 0, false
		}
		if certID.Serial.Cmp(cert.SerialNumber) == 0 {
			matches++
		}
	}
	return matches, true
}

// isOOXStaleRevocationError 判断内嵌吊销错误是否仅由旧证据过期引起
// 入参: err 评估错误
// 返回: bool 是否为陈旧过期错误
func isOOXStaleRevocationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return msg == "CRL expired" || msg == "stale or future OCSP response"
}

// evaluateOOXCRL 复用ooxgo.NewOfflineRevocationVerifier评估单条CRL证据对目标证书的离线吊销结论
// 入参: ctx 取消上下文, raw 原始CRL字节, cert 目标证书, issuers 候选直接颁发者列表, at 验证时刻, maxAge 最大证据年龄
// 返回: ooxRevocationOutcome 分类结论, error 具体错误或吊销详情
func evaluateOOXCRL(ctx context.Context, raw []byte, cert *x509.Certificate, issuers []*x509.Certificate, at time.Time, maxAge time.Duration) (ooxRevocationOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ooxRevocationError, err
	}
	crlDER, err := parseWebUIX509CRLDER(raw)
	if err != nil {
		return ooxRevocationError, err
	}
	rl, err := x509.ParseRevocationList(crlDER)
	if err != nil {
		return ooxRevocationError, err
	}
	if len(issuers) == 0 {
		return ooxRevocationNotApplicable, fmt.Errorf("revocation issuer not found")
	}
	var subjectIssuers []*x509.Certificate
	var issuerErr error
	for _, issuer := range issuers {
		if err := ctx.Err(); err != nil {
			return ooxRevocationError, err
		}
		if !bytes.Equal(rl.RawIssuer, issuer.RawSubject) {
			continue
		}
		if vErr := validateOOXCRLIssuer(issuer, at); vErr != nil {
			if issuerErr == nil {
				issuerErr = vErr
			}
			continue
		}
		subjectIssuers = append(subjectIssuers, issuer)
	}
	if len(subjectIssuers) == 0 {
		if issuerErr != nil {
			return ooxRevocationError, issuerErr
		}
		return ooxRevocationNotApplicable, fmt.Errorf("CRL issuer mismatch")
	}
	for idx := range rl.RevokedCertificateEntries {
		for _, ext := range rl.RevokedCertificateEntries[idx].Extensions {
			if ext.Id.String() == "2.5.29.29" {
				return ooxRevocationError, fmt.Errorf("indirect CRL entry not supported")
			}
		}
	}
	verifier := ooxgo.NewOfflineRevocationVerifier(ooxgo.OfflineRevocationOptions{
		CRLs:       [][]byte{crlDER},
		ExtraCerts: subjectIssuers,
		VerifyTime: &at,
		MaxAge:     maxAge,
		Required:   false,
	})
	err = verifier(ctx, ooxgo.RevocationCheckRequest{Cert: cert, Chain: subjectIssuers})
	if err == nil {
		return ooxRevocationGood, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ooxRevocationError, err
	}
	if errors.Is(err, ooxgo.ErrRevocationNotChecked) {
		return ooxRevocationNotApplicable, err
	}
	if errors.Is(err, ooxgo.ErrCertRevoked) {
		return ooxRevocationRevoked, err
	}
	msg := strings.TrimPrefix(err.Error(), ooxgo.ErrRevocationUnknown.Error()+": ")
	switch msg {
	case "certificate revoked by CRL":
		return ooxRevocationRevoked, err
	case "stale or future CRL":
		return ooxRevocationError, classifyOOXStaleCRLError(rl, at, maxAge)
	default:
		return ooxRevocationError, err
	}
}

// evaluateOOXOCSP 复用ooxgo.NewOfflineRevocationVerifier评估单条OCSP响应证据对目标证书的离线吊销结论并透传上下文取消错误
// 入参: ctx 取消上下文, raw 原始OCSP响应字节, cert 目标证书, issuers 候选直接颁发者列表, at 验证时刻, maxAge 最大证据年龄
// 返回: ooxRevocationOutcome 分类结论, error 具体错误或吊销详情
func evaluateOOXOCSP(ctx context.Context, raw []byte, cert *x509.Certificate, issuers []*x509.Certificate, at time.Time, maxAge time.Duration) (ooxRevocationOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ooxRevocationError, err
	}
	ocspDER, err := parseWebUIOCSPDER(raw)
	if err != nil {
		return ooxRevocationError, err
	}
	if len(issuers) == 0 {
		return ooxRevocationNotApplicable, fmt.Errorf("revocation issuer not found")
	}
	verifier := ooxgo.NewOfflineRevocationVerifier(ooxgo.OfflineRevocationOptions{
		OCSPResponses: [][]byte{ocspDER},
		ExtraCerts:    issuers,
		VerifyTime:    &at,
		MaxAge:        maxAge,
		Required:      false,
	})
	err = verifier(ctx, ooxgo.RevocationCheckRequest{Cert: cert, Chain: issuers})
	if err == nil {
		return ooxRevocationGood, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ooxRevocationError, err
	}
	if errors.Is(err, ooxgo.ErrRevocationNotChecked) {
		return ooxRevocationNotApplicable, err
	}
	if errors.Is(err, ooxgo.ErrCertRevoked) {
		return ooxRevocationRevoked, err
	}
	msg := strings.TrimPrefix(err.Error(), ooxgo.ErrRevocationUnknown.Error()+": ")
	switch msg {
	case "certificate revoked by OCSP":
		return ooxRevocationRevoked, err
	case "OCSP issuer hash mismatch", "OCSP responder is not issued by certificate issuer", "OCSP responder certificate not found":
		return ooxRevocationNotApplicable, err
	case "OCSP certificate status not found or ambiguous":
		if matches, ok := countOOXOCSPCertMatches(ocspDER, cert); ok && matches == 0 {
			return ooxRevocationNotApplicable, err
		}
		return ooxRevocationError, err
	default:
		return ooxRevocationError, err
	}
}

// buildOOXRevocationVerifier 构造基于标准X.509撤销列表与OCSP响应的Office数字签名离线吊销检查回调
// 入参: extraCRLs 用户传入CRL字节列表, extraOCSPs 用户传入OCSP响应字节列表, extraCerts 辅助与根证书列表, verifyTime 可选验证时间, maxAge 可选证据最大年龄, required 是否强制要求有效吊销证据, onChecked 取得有效吊销结论时的记录回调
// 返回: 吊销验证回调函数
func buildOOXRevocationVerifier(extraCRLs, extraOCSPs [][]byte, extraCerts []*x509.Certificate, verifyTime *time.Time, maxAge time.Duration, required bool, onChecked func(*x509.Certificate)) ooxgo.RevocationCheckFunc {
	return func(ctx context.Context, req ooxgo.RevocationCheckRequest) error {
		cert, chain, embeddedCRLs, embeddedOCSPs := req.Cert, req.Chain, req.EmbeddedCRLs, req.EmbeddedOCSPs
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if cert == nil {
			return fmt.Errorf("missing certificate for revocation check")
		}
		hasExplicit := len(extraCRLs) > 0 || len(extraOCSPs) > 0
		hasEmbedded := len(embeddedCRLs) > 0 || len(embeddedOCSPs) > 0
		if !required && !hasExplicit && !hasEmbedded {
			return nil
		}
		if maxAge < 0 {
			return fmt.Errorf("invalid revocation maxAge")
		}
		at := time.Now()
		if verifyTime != nil {
			at = *verifyTime
		}
		candidates := make([]*x509.Certificate, 0, len(chain)+len(extraCerts)+1)
		candidates = append(candidates, chain...)
		candidates = append(candidates, extraCerts...)
		var issuers []*x509.Certificate
		var constrainedIssuers []*x509.Certificate
		seenIssuer := make(map[string]struct{}, len(candidates))
		for _, cand := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			if cand == nil || !bytes.Equal(cert.RawIssuer, cand.RawSubject) {
				continue
			}
			key := string(cand.Raw)
			if _, exists := seenIssuer[key]; exists {
				continue
			}
			if err := cert.CheckSignatureFrom(cand); err == nil {
				seenIssuer[key] = struct{}{}
				issuers = append(issuers, cand)
				continue
			} else {
				var constraintErr x509.ConstraintViolationError
				if errors.As(err, &constraintErr) && (len(cert.AuthorityKeyId) == 0 || len(cand.SubjectKeyId) == 0 || bytes.Equal(cert.AuthorityKeyId, cand.SubjectKeyId)) && cand.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil {
					seenIssuer[key] = struct{}{}
					constrainedIssuers = append(constrainedIssuers, cand)
				}
			}
		}
		crlIssuers := issuers
		if len(constrainedIssuers) > 0 {
			crlIssuers = make([]*x509.Certificate, 0, len(issuers)+len(constrainedIssuers))
			crlIssuers = append(crlIssuers, issuers...)
			crlIssuers = append(crlIssuers, constrainedIssuers...)
		}
		var explicitGood, embeddedGood bool
		var explicitErr, explicitNotAppErr error
		var embeddedHardErr, embeddedStaleErr, embeddedNotAppErr error
		record := func(explicit bool, outcome ooxRevocationOutcome, err error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if outcome == ooxRevocationRevoked {
				if onChecked != nil {
					onChecked(cert)
				}
				return err
			}
			if explicit {
				switch outcome {
				case ooxRevocationGood:
					explicitGood = true
				case ooxRevocationError:
					if explicitErr == nil {
						explicitErr = err
					}
				case ooxRevocationNotApplicable:
					if explicitNotAppErr == nil {
						explicitNotAppErr = err
					}
				}
				return nil
			}
			switch outcome {
			case ooxRevocationGood:
				embeddedGood = true
			case ooxRevocationError:
				if isOOXStaleRevocationError(err) {
					if embeddedStaleErr == nil {
						embeddedStaleErr = err
					}
				} else if embeddedHardErr == nil {
					embeddedHardErr = err
				}
			case ooxRevocationNotApplicable:
				if embeddedNotAppErr == nil {
					embeddedNotAppErr = err
				}
			}
			return nil
		}
		for _, raw := range extraCRLs {
			if err := ctx.Err(); err != nil {
				return err
			}
			outcome, err := evaluateOOXCRL(ctx, raw, cert, crlIssuers, at, maxAge)
			if stopErr := record(true, outcome, err); stopErr != nil {
				return stopErr
			}
		}
		for _, raw := range extraOCSPs {
			if err := ctx.Err(); err != nil {
				return err
			}
			outcome, err := evaluateOOXOCSP(ctx, raw, cert, issuers, at, maxAge)
			if stopErr := record(true, outcome, err); stopErr != nil {
				return stopErr
			}
		}
		for _, raw := range embeddedCRLs {
			if err := ctx.Err(); err != nil {
				return err
			}
			outcome, err := evaluateOOXCRL(ctx, raw, cert, crlIssuers, at, maxAge)
			if stopErr := record(false, outcome, err); stopErr != nil {
				return stopErr
			}
		}
		for _, raw := range embeddedOCSPs {
			if err := ctx.Err(); err != nil {
				return err
			}
			outcome, err := evaluateOOXOCSP(ctx, raw, cert, issuers, at, maxAge)
			if stopErr := record(false, outcome, err); stopErr != nil {
				return stopErr
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if hasExplicit {
			if explicitErr != nil {
				return explicitErr
			}
			if explicitGood {
				if onChecked != nil {
					onChecked(cert)
				}
				return nil
			}
			if explicitNotAppErr != nil {
				return explicitNotAppErr
			}
			return fmt.Errorf("no valid revocation evidence found")
		}
		if embeddedHardErr != nil {
			return embeddedHardErr
		}
		if embeddedGood {
			if onChecked != nil {
				onChecked(cert)
			}
			return nil
		}
		if required || embeddedStaleErr != nil || embeddedNotAppErr != nil {
			if embeddedStaleErr != nil {
				return embeddedStaleErr
			}
			if embeddedNotAppErr != nil {
				return embeddedNotAppErr
			}
			return fmt.Errorf("no valid revocation evidence found")
		}
		return nil
	}
}

// exportedFormatEncrypted 判断非OFD格式导出结果是否实际进行了加密输出
// 入参: formatValue 目标导出格式, sess 导出会话, opts 导出选项
// 返回: bool 输出文件是否加密
func exportedFormatEncrypted(formatValue string, sess *session, opts exportOptions) bool {
	if formatValue == ofdgo.FormatPDF {
		return len(opts.outputPassword) > 0
	}
	if isOOXFormat(formatValue) {
		if len(opts.outputPassword) > 0 {
			return true
		}
		return opts.keepPassword && sess != nil && sess.encryptionInfo().SourceCertOnly && isOOXFormat(sess.sourceFormat) && len(opts.sourceCertificate) > 0 && isOOXReencryptRSACert(opts.sourceCertificate)
	}
	return false
}

// isOOXReencryptRSACert 判断DER证书是否为MS-OFFCRYPTO支持的RSA公钥证书
// 入参: certDER DER编码公钥证书
// 返回: bool 是否为RSA公钥证书
func isOOXReencryptRSACert(certDER []byte) bool {
	if len(certDER) == 0 {
		return false
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return false
	}
	_, ok := cert.PublicKey.(*rsa.PublicKey)
	return ok
}

// formatSupportsPasswordEncryption 判断输出格式是否支持口令加密写出
// 入参: formatValue 规范化输出格式标识
// 返回: bool 是否支持口令加密
func formatSupportsPasswordEncryption(formatValue string) bool {
	return formatValue == ofdgo.FormatOFD || formatValue == ofdgo.FormatPDF || isOOXFormat(formatValue)
}

// ofdInfoPasswordEncrypted 判断OFD加密摘要是否包含口令保护
// 入参: info OFD加密摘要
// 返回: bool 是否含口令保护
func ofdInfoPasswordEncrypted(info ofdgo.EncryptionInfo) bool {
	if !info.Encrypted {
		return false
	}
	if len(info.Methods) == 0 && info.Method == "" {
		return true
	}
	return info.Method == "1.1.1" || slices.Contains(info.Methods, "1.1.1")
}

// ooxPasswordUnlocks 判断混合加密Office文档能否由给定口令单独解锁
// 入参: ctx 取消上下文, input 随机输入源, password 候选口令
// 返回: bool 口令是否有效, error 取消或非口令打开错误
func ooxPasswordUnlocks(ctx context.Context, input *ofdgo.Input, password []byte) (bool, error) {
	if input == nil || input.Size() <= 0 || len(password) == 0 {
		return false, nil
	}
	rd, err := ooxgo.OpenContext(ctx, input, input.Size(), ooxgo.WithPassword(password))
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, ooxgo.ErrInvalidPassword) || errors.Is(err, ooxgo.ErrEncrypted) || errors.Is(err, ooxgo.ErrInvalidKey) {
			return false, nil
		}
		return false, err
	}
	_ = rd.Close()
	return true, nil
}

// pdfSourceEncrypted 轻量流式检测PDF输入是否处于加密状态
// 入参: input 随机输入源, password 可选解密口令
// 返回: bool 是否实际加密, error 打开错误
func pdfSourceEncrypted(input *ofdgo.Input, password []byte) (bool, error) {
	if input == nil || input.Size() <= 0 {
		return false, nil
	}
	pdfReader, err := pdfgo.NewReaderWithOptions(input, input.Size(), pdfgo.ReaderOptions{Password: password, PasswordUTF8: true, Workers: 1, CachePolicy: pdfgo.CacheStreaming})
	if err != nil {
		return false, err
	}
	encrypted := pdfReader.Encryption() != nil
	_ = pdfReader.Close()
	return encrypted, nil
}

// planOOXCertReencrypt 借助ooxgo.DetectEncryptionContext精准判定Office输入在KeepPassword下是否需要RSA证书重加密
// 入参: ctx 取消上下文, input 源输入, opts 转换选项, format 目标输出格式描述
// 返回: bool 是否应执行证书重加密, []byte 重加密用RSA证书DER副本, error 策略拒绝或探测错误
func planOOXCertReencrypt(ctx context.Context, input *ofdgo.Input, opts ofdgo.ConvertOptions, format ofdgo.OutputFormat) (bool, []byte, error) {
	if input == nil || input.Size() <= 0 || !opts.KeepPassword || len(opts.OutputPassword) > 0 {
		return false, nil, nil
	}
	isOOXSource := isOOXFormat(opts.InputFormat)
	if !isOOXSource && opts.InputFormat == "" {
		detected, detectErr := ofdgo.DetectFormat(input, ofdgo.WithCompatibility(opts.Compatibility))
		if errors.Is(detectErr, ofdgo.ErrOOXPassword) || (detectErr == nil && isOOXFormat(detected)) {
			isOOXSource = true
		}
	}
	if !isOOXSource {
		return false, nil, nil
	}
	encInfo, detErr := ooxgo.DetectEncryptionContext(ctx, input, input.Size())
	if detErr != nil {
		if ctx != nil && ctx.Err() != nil {
			return false, nil, ctx.Err()
		}
		return false, nil, nil
	}
	if encInfo == nil || !encInfo.CertificateProtected {
		return false, nil, nil
	}
	useCertPath := !encInfo.PasswordProtected
	if !useCertPath {
		if opts.Credentials == nil || len(opts.Credentials.Password) == 0 {
			useCertPath = true
		} else if opts.Credentials.Decrypter != nil {
			unlocked, checkErr := ooxPasswordUnlocks(ctx, input, opts.Credentials.Password)
			if checkErr != nil {
				return false, nil, checkErr
			}
			useCertPath = !unlocked
		}
	}
	if !useCertPath {
		return false, nil, nil
	}
	if format.Paged || !isOOXFormat(opts.OutputFormat) {
		targetLabel := format.Label
		if targetLabel == "" {
			targetLabel = strings.ToUpper(opts.OutputFormat)
		}
		return false, nil, fmt.Errorf("cannot preserve Office X.509 certificate encryption when converting to %s", targetLabel)
	}
	if opts.Credentials == nil || len(opts.Credentials.Certificate) == 0 || !isOOXReencryptRSACert(opts.Credentials.Certificate) {
		return false, nil, fmt.Errorf("cannot preserve Office X.509 certificate encryption without an RSA X.509 certificate")
	}
	return true, slices.Clone(opts.Credentials.Certificate), nil
}

// reencryptOOXWithCert 使用原X.509 RSA公钥证书对明文OOXML字节流执行无DOM往返Agile流式加密写出
// 入参: ctx 取消上下文, formatValue 目标格式（docx/xlsx/pptx）, plain 明文OOXML字节, certDER DER编码公钥证书, writer 目标输出流
// 返回: error 证书校验或流式加密写出错误
func reencryptOOXWithCert(ctx context.Context, formatValue string, plain, certDER []byte, writer io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !isOOXFormat(formatValue) {
		return fmt.Errorf("certificate re-encryption unsupported for %s", formatValue)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return fmt.Errorf("parse re-encryption certificate: %w", err)
	}
	if _, ok := cert.PublicKey.(*rsa.PublicKey); !ok {
		return fmt.Errorf("certificate re-encryption requires an RSA X.509 certificate")
	}
	return ooxgo.EncryptStreamContext(ctx, writer, bytes.NewReader(plain), int64(len(plain)), ooxgo.EncryptionOptions{Certificates: []*x509.Certificate{cert}})
}

// buildWebUIOOXOpenOptions 组装WebUI层打开ooxgo.Reader的共用选项切片
// 入参: password 可选解密口令, decrypter 可选证书私钥解密器, strict 是否严格模式, xlsxImport 可选XLSX导入选项, extra 附加阅读器选项
// 返回: []ooxgo.ReaderOption 阅读器选项切片
func buildWebUIOOXOpenOptions(password []byte, decrypter crypto.Decrypter, strict bool, xlsxImport *ofdgo.OOXImportOptions, extra ...ooxgo.ReaderOption) []ooxgo.ReaderOption {
	openOpts := make([]ooxgo.ReaderOption, 0, len(extra)+9)
	openOpts = append(openOpts, ooxgo.WithZeroCopyReadOnly(true))
	openOpts = append(openOpts, extra...)
	if strict {
		openOpts = append(openOpts, ooxgo.WithStrictValidation(true))
	}
	if len(password) > 0 {
		openOpts = append(openOpts, ooxgo.WithPassword(password))
	}
	if decrypter != nil {
		openOpts = append(openOpts, ooxgo.WithDecryptionKey(decrypter))
	}
	if xlsxImport != nil {
		if xlsxImport.ExcelFitToWidth > 0 {
			openOpts = append(openOpts, ooxgo.WithSheetFitToWidth(xlsxImport.ExcelFitToWidth))
		}
		if xlsxImport.ExcelAutoLandscape {
			openOpts = append(openOpts, ooxgo.WithSheetAutoLandscape(true))
		}
		if xlsxImport.ExcelShowGridLines != nil {
			openOpts = append(openOpts, ooxgo.WithSheetShowGridLines(*xlsxImport.ExcelShowGridLines))
		}
		if xlsxImport.ExcelEvaluateAutoFilter {
			openOpts = append(openOpts, ooxgo.WithSheetEvaluateAutoFilter(true))
		}
		if xlsxImport.ExcelEvaluateFormulasOnOpen {
			openOpts = append(openOpts, ooxgo.WithSheetEvaluateFormulasOnOpen(true))
		}
		switch xlsxImport.ExcelSheetLayout {
		case ofdgo.OOXSheetLayoutPaged:
			openOpts = append(openOpts, ooxgo.WithSheetLayoutMode(ooxgo.SheetLayoutPaged))
		case ofdgo.OOXSheetLayoutSheet:
			openOpts = append(openOpts, ooxgo.WithSheetLayoutMode(ooxgo.SheetLayoutSheet))
		}
		if name := strings.TrimSpace(xlsxImport.SourceFileName); name != "" {
			openOpts = append(openOpts, ooxgo.WithSourceFileName(name))
		}
		if len(xlsxImport.SheetFilter) > 0 {
			openOpts = append(openOpts, ooxgo.WithSheetFilter(xlsxImport.SheetFilter...))
		}
	}
	return openOpts
}

// readOOXDigitalSignatures 按需先用InspectOverview探测并在存在签名时读取映射为ImportedSignature列表
// 入参: ctx 取消上下文, ooxReader 已打开的ooxgo阅读器, requireOverviewHit 为true时仅在InspectOverview成功且HasSignatures为true时读取
// 返回: []ofdgo.ImportedSignature 导入签名摘要切片
func readOOXDigitalSignatures(ctx context.Context, ooxReader *ooxgo.Reader, requireOverviewHit bool) []ofdgo.ImportedSignature {
	if ooxReader == nil {
		return nil
	}
	if ov, ovErr := ooxReader.InspectOverview(ctx); ovErr == nil {
		if !ov.HasSignatures {
			return nil
		}
	} else if requireOverviewHit {
		return nil
	}
	sigs, err := ooxReader.DigitalSignatures()
	if err != nil || len(sigs) == 0 {
		return nil
	}
	out := make([]ofdgo.ImportedSignature, 0, len(sigs))
	for _, ds := range sigs {
		out = append(out, mapOOXDigitalSignature(ds, false))
	}
	return out
}

// extractOOXImportedSignatures 在外部Office文档首阶段打开时通过InspectOverview快速判断并提取XML-DSig数字签名摘要
// 入参: ctx 取消上下文, input 源文档输入, password 可选解密口令, decrypter 可选证书私钥解密器, strict 是否严格模式
// 返回: []ofdgo.ImportedSignature 导入签名摘要切片
func extractOOXImportedSignatures(ctx context.Context, input *ofdgo.Input, password []byte, decrypter crypto.Decrypter, strict bool) []ofdgo.ImportedSignature {
	if input == nil || input.Size() <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ooxReader, err := ooxgo.OpenContext(ctx, input, input.Size(), buildWebUIOOXOpenOptions(password, decrypter, strict, nil)...)
	if err != nil {
		return nil
	}
	defer ooxReader.Close()
	return readOOXDigitalSignatures(ctx, ooxReader, false)
}

// ooxWordBlocksText 提取Word文档块切片中的纯文本摘要
// 入参: blocks Word块列表
// 返回: string 拼接纯文本
func ooxWordBlocksText(blocks []ooxgo.WordBlock) string {
	var sb strings.Builder
	for _, blk := range blocks {
		if blk.Paragraph != nil {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			for _, run := range blk.Paragraph.Runs {
				sb.WriteString(run.Text)
			}
		} else if blk.Table != nil {
			for _, row := range blk.Table.Rows {
				for _, cell := range row.Cells {
					if txt := strings.TrimSpace(ooxWordBlocksText(cell.Blocks)); txt != "" {
						if sb.Len() > 0 {
							sb.WriteByte('\n')
						}
						sb.WriteString(txt)
					}
				}
			}
		} else if blk.SDT != nil {
			if txt := strings.TrimSpace(ooxWordBlocksText(blk.SDT.Blocks)); txt != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(txt)
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

// collectWordBlockRevisions 递归提取Word正文与表格块中的全部修订痕迹列表
// 入参: blocks Word块列表, location 所在位置标识, out 修订结果切片指针
func collectWordBlockRevisions(blocks []ooxgo.WordBlock, location string, out *[]map[string]any) {
	addRev := func(rev *ooxgo.WordRevision, text, loc string) {
		if rev == nil {
			return
		}
		entry := map[string]any{
			"id":       rev.ID,
			"type":     rev.Type,
			"author":   rev.Author,
			"date":     rev.Date,
			"location": loc,
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			entry["text"] = trimmed
		}
		*out = append(*out, entry)
	}
	for _, blk := range blocks {
		if blk.Paragraph != nil {
			p := blk.Paragraph
			if p.Revision != nil {
				var pText strings.Builder
				for _, r := range p.Runs {
					pText.WriteString(r.Text)
				}
				addRev(p.Revision, pText.String(), location)
			}
			for _, r := range p.Runs {
				if r.Revision != nil {
					addRev(r.Revision, r.Text, location)
				}
				if r.FormatRevision != nil {
					addRev(r.FormatRevision, r.Text, location)
				}
			}
		} else if blk.Table != nil {
			if blk.Table.Revision != nil {
				addRev(blk.Table.Revision, "", "table")
			}
			for _, row := range blk.Table.Rows {
				if row.Revision != nil {
					addRev(row.Revision, "", "table")
				}
				for _, cell := range row.Cells {
					if cell.Revision != nil {
						addRev(cell.Revision, ooxWordBlocksText(cell.Blocks), "table")
					}
					if cell.CellRevision != nil {
						addRev(cell.CellRevision, ooxWordBlocksText(cell.Blocks), "table")
					}
					collectWordBlockRevisions(cell.Blocks, "table", out)
				}
			}
			if blk.Table.GridRevision != nil {
				addRev(blk.Table.GridRevision, "", "table")
			}
		} else if blk.SDT != nil {
			for _, r := range blk.SDT.Runs {
				if r.Revision != nil {
					addRev(r.Revision, r.Text, location)
				}
				if r.FormatRevision != nil {
					addRev(r.FormatRevision, r.Text, location)
				}
			}
			collectWordBlockRevisions(blk.SDT.Blocks, location, out)
		}
	}
}

// buildWordCommentsTree 将Word扁平批注列表按ParentParaID归类为主批注与嵌套回复树并自动打断任意长度环引用
// 入参: comments 原始Word批注列表
// 返回: []map[string]any 层级化批注列表
func buildWordCommentsTree(comments []ooxgo.WordComment) []map[string]any {
	if len(comments) == 0 {
		return []map[string]any{}
	}
	byParaID := make(map[string]int, len(comments))
	nodes := make([]map[string]any, len(comments))
	for i, c := range comments {
		node := map[string]any{
			"id":     c.ID,
			"author": c.Author,
			"date":   cmp.Or(c.DateUTC, c.Date),
			"text":   ooxWordBlocksText(c.Blocks),
		}
		if c.Initials != "" {
			node["initials"] = c.Initials
		}
		if c.Done {
			node["done"] = true
		}
		if paraKey := strings.ToUpper(strings.TrimSpace(c.ParaID)); paraKey != "" {
			byParaID[paraKey] = i
		}
		nodes[i] = node
	}
	parent := make([]int, len(comments))
	for i, c := range comments {
		parent[i] = -1
		parentKey := strings.ToUpper(strings.TrimSpace(c.ParentParaID))
		if parentKey == "" {
			continue
		}
		if parentIdx, ok := byParaID[parentKey]; ok && parentIdx != i {
			parent[i] = parentIdx
		}
	}
	state := make([]uint8, len(comments))
	path := make([]int, 0, len(comments))
	for i := range comments {
		if state[i] != 0 {
			continue
		}
		path = path[:0]
		cur := i
		for cur >= 0 && state[cur] == 0 {
			state[cur] = 1
			path = append(path, cur)
			cur = parent[cur]
		}
		if cur >= 0 && state[cur] == 1 {
			parent[cur] = -1
		}
		for _, idx := range path {
			state[idx] = 2
		}
	}
	for i := range comments {
		if p := parent[i]; p >= 0 {
			replies, _ := nodes[p]["replies"].([]map[string]any)
			nodes[p]["replies"] = append(replies, nodes[i])
		}
	}
	roots := make([]map[string]any, 0, len(comments))
	for i, node := range nodes {
		if parent[i] < 0 {
			roots = append(roots, node)
		}
	}
	return roots
}

// mapSlideComment 递归转换PPTX幻灯片批注及其嵌套回复为轻量只读摘要
// 入参: c 幻灯片批注
// 返回: map[string]any 批注摘要映射
func mapSlideComment(c ooxgo.SlideComment) map[string]any {
	text := strings.TrimSpace(c.Text)
	if text == "" && len(c.Paragraphs) > 0 {
		var sb strings.Builder
		for _, p := range c.Paragraphs {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			for _, r := range p.Runs {
				sb.WriteString(r.Text)
			}
		}
		text = strings.TrimSpace(sb.String())
	}
	out := map[string]any{
		"id":     c.ID,
		"author": c.Author,
		"date":   c.Date,
		"text":   text,
	}
	if c.Status != "" {
		out["status"] = c.Status
	}
	if c.Threaded {
		out["threaded"] = true
	}
	if len(c.Replies) > 0 {
		replies := make([]map[string]any, 0, len(c.Replies))
		for _, rep := range c.Replies {
			replies = append(replies, mapSlideComment(rep))
		}
		out["replies"] = replies
	}
	return out
}

// pptxSlideNotesText 提取幻灯片完整演讲者备注纯文本
// 入参: sl 幻灯片指针
// 返回: string 备注纯文本
func pptxSlideNotesText(sl *ooxgo.Slide) string {
	if sl == nil {
		return ""
	}
	if trimmed := strings.TrimSpace(sl.Notes); trimmed != "" {
		return trimmed
	}
	var sb strings.Builder
	for _, p := range sl.NotesParagraphs {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		for _, r := range p.Runs {
			sb.WriteString(r.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

// parseXLSXInspectRange 解析A1区域或单格引用为零基起止行列坐标
// 入参: raw 区域表达式（如A1:F20或B3）
// 返回: int 起始行, int 起始列, int 结束行, int 结束列, error 区域语法错误
func parseXLSXInspectRange(raw string) (int, int, int, int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, 0, -1, -1, nil
	}
	if bang := strings.LastIndexByte(trimmed, '!'); bang >= 0 {
		trimmed = strings.TrimSpace(trimmed[bang+1:])
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) > 2 {
		return 0, 0, 0, 0, fmt.Errorf("invalid range %q", raw)
	}
	r1, c1, err := ooxgo.CellNameToCoordinates(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("invalid range %q: %w", raw, err)
	}
	r2, c2 := r1, c1
	if len(parts) == 2 {
		r2, c2, err = ooxgo.CellNameToCoordinates(strings.TrimSpace(parts[1]))
		if err != nil {
			return 0, 0, 0, 0, fmt.Errorf("invalid range %q: %w", raw, err)
		}
	}
	if r1 > r2 {
		r1, r2 = r2, r1
	}
	if c1 > c2 {
		c1, c2 = c2, c1
	}
	return r1, c1, r2, c2, nil
}

// ooxCellTypeName 返回单元格值类型的可读名称
// 入参: t 单元格值类型枚举
// 返回: string 类型名称
func ooxCellTypeName(t ooxgo.CellValueType) string {
	switch t {
	case ooxgo.CellEmpty:
		return "empty"
	case ooxgo.CellString:
		return "string"
	case ooxgo.CellNumber:
		return "number"
	case ooxgo.CellBool:
		return "bool"
	case ooxgo.CellError:
		return "error"
	case ooxgo.CellDate:
		return "date"
	default:
		return "unknown"
	}
}

// applyXLSXOutlinePageRanges 根据OFD一基大纲或ooxgo零基大纲原地回填可见工作表的零基起始页与页数
// 入参: sheets 待回填的工作表摘要切片, totalPages 文档总页数, docOutlines OFD一基大纲列表, ooxOutlines 可选ooxgo零基大纲列表, sheetFilter 可选工作表白名单, fallbackSequential 无大纲时是否按可见序号兜底分配单页
func applyXLSXOutlinePageRanges(sheets []xlsxSheetSummary, totalPages int, docOutlines []ofdgo.OutlineInfo, ooxOutlines []ooxgo.OutlineItem, sheetFilter []string, fallbackSequential bool) {
	type outlineAnchor struct {
		title string
		page  int
	}
	anchors := make([]outlineAnchor, 0, max(len(docOutlines), len(ooxOutlines)))
	if len(docOutlines) > 0 {
		for _, item := range docOutlines {
			if item.Page > 0 {
				anchors = append(anchors, outlineAnchor{title: strings.TrimSpace(item.Title), page: item.Page - 1})
			}
		}
	} else if len(ooxOutlines) > 0 {
		for _, item := range ooxOutlines {
			if item.Page >= 0 {
				anchors = append(anchors, outlineAnchor{title: strings.TrimSpace(item.Title), page: item.Page})
			}
		}
	}
	if len(anchors) == 0 && (!fallbackSequential || totalPages <= 0) {
		return
	}
	used := make([]bool, len(anchors))
	visIdx := 0
	for i := range sheets {
		if sheets[i].Hidden {
			continue
		}
		if len(sheetFilter) > 0 {
			matchedFilter := false
			for _, want := range sheetFilter {
				if ooxgo.MatchSheetName(sheets[i].Name, want) {
					matchedFilter = true
					break
				}
			}
			if !matchedFilter {
				continue
			}
		}
		matched := -1
		if visIdx < len(anchors) && !used[visIdx] && ooxgo.MatchSheetName(sheets[i].Name, anchors[visIdx].title) {
			matched = visIdx
		} else {
			for cand := range anchors {
				if !used[cand] && ooxgo.MatchSheetName(sheets[i].Name, anchors[cand].title) {
					matched = cand
					break
				}
			}
		}
		if matched >= 0 {
			used[matched] = true
			startP := anchors[matched].page
			if totalPages > 0 && startP >= totalPages {
				startP = totalPages - 1
			}
			if startP >= 0 {
				endP := totalPages
				for next := matched + 1; next < len(anchors); next++ {
					if anchors[next].page > startP {
						endP = anchors[next].page
						break
					}
				}
				if totalPages > 0 && endP > totalPages {
					endP = totalPages
				}
				sheets[i].StartPage = startP
				if endP > startP {
					sheets[i].PageCount = endP - startP
				} else if totalPages > 0 {
					sheets[i].PageCount = 1
				}
			}
		} else if len(anchors) == 0 && fallbackSequential && totalPages > 0 {
			sheets[i].StartPage = min(visIdx, totalPages-1)
			sheets[i].PageCount = 1
		}
		visIdx++
	}
}

// buildXLSXSheetSummaries 优先依据ooxgo权威工作表分页区间构建导航摘要，缺失时回退工作簿与大纲计算
// 入参: sheetRanges ooxgo权威工作表分页区间, wb 工作簿模型, totalPages 文档总页数, docOutlines 已生成的OFD一基大纲列表, ooxOutlines 可选ooxgo零基大纲列表, sheetFilter 可选工作表白名单
// 返回: []xlsxSheetSummary 工作表快捷导航摘要切片
func buildXLSXSheetSummaries(sheetRanges []ooxgo.SheetPageRange, wb *ooxgo.Workbook, totalPages int, docOutlines []ofdgo.OutlineInfo, ooxOutlines []ooxgo.OutlineItem, sheetFilter []string) []xlsxSheetSummary {
	if len(sheetRanges) > 0 {
		out := make([]xlsxSheetSummary, 0, len(sheetRanges))
		for _, rg := range sheetRanges {
			startPage := rg.StartPage
			pageCount := rg.PageCount
			if startPage < 0 || pageCount <= 0 {
				startPage = -1
				pageCount = 0
			}
			out = append(out, xlsxSheetSummary{
				Name:          rg.SheetName,
				Index:         rg.SheetIndex,
				StartPage:     startPage,
				PageCount:     pageCount,
				Hidden:        rg.Hidden || rg.VeryHidden,
				authoritative: true,
			})
		}
		return out
	}
	if wb == nil || len(wb.Sheets) == 0 {
		return nil
	}
	out := make([]xlsxSheetSummary, 0, len(wb.Sheets))
	for idx, sh := range wb.Sheets {
		if sh == nil {
			continue
		}
		out = append(out, xlsxSheetSummary{
			Name:      sh.Name,
			Index:     idx,
			StartPage: -1,
			PageCount: 0,
			Hidden:    sh.Hidden || sh.VeryHidden,
		})
	}
	applyXLSXOutlinePageRanges(out, totalPages, docOutlines, ooxOutlines, sheetFilter, true)
	return out
}

// reconcileXLSXSheetSummaries 在渐进导入导航物化后按最终OFD大纲精校非权威XLSX工作表起始页与页数
// 入参: sheets 既有工作表摘要, totalPages 文档最终总页数, docOutlines OFD一基大纲列表
// 返回: []xlsxSheetSummary 精校后的工作表摘要副本
func reconcileXLSXSheetSummaries(sheets []xlsxSheetSummary, totalPages int, docOutlines []ofdgo.OutlineInfo) []xlsxSheetSummary {
	if len(sheets) == 0 {
		return nil
	}
	out := slices.Clone(sheets)
	if totalPages <= 0 {
		return out
	}
	hasAuthoritative := false
	allInRange := true
	for _, sh := range out {
		if sh.authoritative {
			hasAuthoritative = true
		}
		if sh.StartPage >= 0 && (sh.StartPage >= totalPages || sh.StartPage+sh.PageCount > totalPages) {
			allInRange = false
		}
	}
	if hasAuthoritative && allInRange {
		return out
	}
	if len(docOutlines) == 0 {
		return out
	}
	applyXLSXOutlinePageRanges(out, totalPages, docOutlines, nil, nil, false)
	return out
}

// buildXLSXInspectSheets 构建XLSX工作表统计列表并合入零基起始页与页数信息
// 入参: wb 工作簿模型, summaries 可选工作表分页摘要
// 返回: []map[string]any 工作表检视列表
func buildXLSXInspectSheets(wb *ooxgo.Workbook, summaries []xlsxSheetSummary) []map[string]any {
	if wb == nil {
		return []map[string]any{}
	}
	sheets := make([]map[string]any, 0, len(wb.Sheets))
	for idx, sh := range wb.Sheets {
		if sh == nil {
			continue
		}
		dim := ""
		nonEmpty := 0
		formulaCount := 0
		minR, minC, maxR, maxC := -1, -1, -1, -1
		for rIdx, rowMap := range sh.Rows {
			for cIdx, cell := range rowMap {
				if cell.Type == ooxgo.CellEmpty && cell.Raw == "" && cell.Text == "" && cell.Formula == "" {
					continue
				}
				nonEmpty++
				if cell.Formula != "" {
					formulaCount++
				}
				if minR < 0 || rIdx < minR {
					minR = rIdx
				}
				if minC < 0 || cIdx < minC {
					minC = cIdx
				}
				if rIdx > maxR {
					maxR = rIdx
				}
				if cIdx > maxC {
					maxC = cIdx
				}
			}
		}
		if minR >= 0 && minC >= 0 {
			startRef, _ := ooxgo.CoordinatesToCellName(minR, minC)
			endRef, _ := ooxgo.CoordinatesToCellName(maxR, maxC)
			if startRef != "" && endRef != "" {
				dim = startRef + ":" + endRef
			}
		}
		sheets = append(sheets, map[string]any{
			"index":         idx,
			"name":          sh.Name,
			"hidden":        sh.Hidden,
			"veryHidden":    sh.VeryHidden,
			"maxRow":        sh.MaxRow,
			"maxCol":        sh.MaxCol,
			"dimension":     dim,
			"nonEmptyCells": nonEmpty,
			"formulaCount":  formulaCount,
			"commentCount":  len(sh.Comments),
			"tableCount":    len(sh.Tables),
			"chartCount":    len(sh.Charts),
		})
	}
	return mergeXLSXSheetPagesIntoInspect(sheets, summaries)
}

// buildOOXBaseInspectInfo 提取Office文档通用变体、敏感度标签与导入签名元数据
// 入参: ctx 取消上下文, ooxReader 已打开的ooxgo读取器, cachedSigs 会话已有导入签名
// 返回: map[string]any 通用元数据映射
func buildOOXBaseInspectInfo(ctx context.Context, ooxReader *ooxgo.Reader, cachedSigs []ofdgo.ImportedSignature) map[string]any {
	info := map[string]any{
		"format":         ooxReader.Format(),
		"variant":        ooxReader.Variant(),
		"isTemplate":     ooxReader.IsTemplate(),
		"isMacroEnabled": ooxReader.HasMacros(),
		"hasMacros":      ooxReader.HasMacros(),
		"isStrictOOXML":  ooxReader.IsStrictOOXML(),
		"encrypted":      ooxReader.IsEncrypted(),
	}
	if labels, labelErr := ooxReader.SensitivityLabels(); labelErr == nil && len(labels) > 0 {
		info["sensitivityLabels"] = labels
	}
	if len(cachedSigs) > 0 {
		info["importedSignatures"] = slices.Clone(cachedSigs)
	} else if sigs := readOOXDigitalSignatures(ctx, ooxReader, true); len(sigs) > 0 {
		info["importedSignatures"] = sigs
	}
	return info
}

// extractOOXOpenMeta 在打开外部Office文档首阶段单次读取签名，对XLSX同步提取工作表页码导航摘要并预热检视缓存
// 入参: ctx 取消上下文, input 源文档输入, format 源格式, totalPages 文档总页数, docOutlines 已有OFD大纲, ooxImport Office导入选项, password 解密口令, decrypter 证书解密器, strict 是否严格模式, cache 可选检视缓存
// 返回: []ofdgo.ImportedSignature 导入签名摘要, []xlsxSheetSummary XLSX工作表导航摘要
func extractOOXOpenMeta(ctx context.Context, input *ofdgo.Input, format string, totalPages int, docOutlines []ofdgo.OutlineInfo, ooxImport ofdgo.OOXImportOptions, password []byte, decrypter crypto.Decrypter, strict bool, cache *ooxInspectCache) ([]ofdgo.ImportedSignature, []xlsxSheetSummary) {
	if format != ofdgo.FormatXLSX {
		return extractOOXImportedSignatures(ctx, input, password, decrypter, strict), nil
	}
	if input == nil || input.Size() <= 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ooxReader, err := ooxgo.OpenContext(ctx, input, input.Size(), buildWebUIOOXOpenOptions(password, decrypter, strict, &ooxImport)...)
	if err != nil {
		return nil, nil
	}
	defer ooxReader.Close()
	sigs := readOOXDigitalSignatures(ctx, ooxReader, false)
	wb, wbErr := ooxReader.WorkbookContext(ctx)
	if wbErr != nil || wb == nil {
		return sigs, nil
	}
	sheetRanges, _ := ooxReader.SheetPageRanges(ctx)
	var ooxOutlines []ooxgo.OutlineItem
	if len(sheetRanges) == 0 && len(docOutlines) == 0 {
		ooxOutlines, _ = ooxReader.Outlines(ctx)
	}
	summaries := buildXLSXSheetSummaries(sheetRanges, wb, totalPages, docOutlines, ooxOutlines, ooxImport.SheetFilter)
	if cache != nil {
		var cachedWB *ooxgo.Workbook
		if input.Size() <= ooxInspectCacheMaxWorkbookBytes {
			cachedWB = wb
		}
		cache.storeXLSX(buildOOXBaseInspectInfo(ctx, ooxReader, sigs), buildXLSXInspectSheets(wb, summaries), cachedWB)
	}
	return sigs, summaries
}

// mapPPTXTransition 将PPTX幻灯片切换定义映射为结构化前端及AI摘要（含类型、时长与Morph标识）
// 入参: tr 切换效果指针
// 返回: map[string]any 切换效果摘要，nil表示无切换效果
func mapPPTXTransition(tr *ooxgo.SlideTransition) map[string]any {
	if tr == nil {
		return nil
	}
	tType := strings.TrimSpace(tr.Type)
	preset := strings.TrimSpace(tr.Preset)
	morphOpt := strings.TrimSpace(tr.MorphOption)
	if tType == "" {
		tType = preset
	}
	isMorph := strings.EqualFold(tType, "morph") || strings.EqualFold(preset, "morph") || morphOpt != ""
	if isMorph && tType == "" {
		tType = "morph"
	}
	out := map[string]any{
		"type":    tType,
		"isMorph": isMorph,
	}
	if preset != "" {
		out["preset"] = preset
	}
	if tr.Speed != "" {
		out["speed"] = tr.Speed
	}
	if tr.DurationMs > 0 {
		out["durationMs"] = tr.DurationMs
	}
	if tr.Direction != "" {
		out["direction"] = tr.Direction
	}
	if morphOpt != "" {
		out["morphOption"] = morphOpt
	}
	if tr.AdvanceClick != nil {
		out["advanceClick"] = *tr.AdvanceClick
	}
	if tr.HasAdvanceAfter {
		out["advanceAfterMs"] = tr.AdvanceAfterMs
	}
	if tr.SoundName != "" {
		out["soundName"] = tr.SoundName
	}
	return out
}

// mapPPTXAnimations 消费ooxgo.CompileSlideTimeline统计单页幻灯片动画数量、点击步进与触发器摘要
// 入参: sl 幻灯片模型指针
// 返回: map[string]any 动画统计摘要，无动画时返回nil, int 编译后的动画轨道数量
func mapPPTXAnimations(sl *ooxgo.Slide) (map[string]any, int) {
	if sl == nil {
		return nil, 0
	}
	tl := ooxgo.CompileSlideTimeline(sl)
	if tl == nil || (len(tl.Tracks) == 0 && tl.TotalSteps == 0 && len(tl.Triggers) == 0) {
		return nil, 0
	}
	out := map[string]any{
		"animationCount": len(tl.Tracks),
		"clickSteps":     tl.TotalSteps,
		"triggerCount":   len(tl.Triggers),
	}
	if len(tl.InitialHiddenIDs) > 0 {
		out["initialHiddenCount"] = len(tl.InitialHiddenIDs)
	}
	return out, len(tl.Tracks)
}

// appendPPTXElementMedia 递归收集幻灯片元素及其组合子元素中的音视频媒体元数据
// 入参: elem 幻灯片元素指针, out 目标媒体列表指针
func appendPPTXElementMedia(elem *ooxgo.SlideElement, out *[]map[string]any) {
	if elem == nil {
		return
	}
	if elem.Media != nil {
		m := elem.Media
		entry := map[string]any{
			"kind":     m.Kind,
			"embedded": len(m.Data) > 0,
		}
		if elem.Name != "" {
			entry["name"] = elem.Name
		}
		if m.Format != "" {
			entry["format"] = m.Format
		}
		if len(m.Data) > 0 {
			entry["size"] = len(m.Data)
		}
		if m.ExternalURI != "" {
			entry["externalUri"] = m.ExternalURI
		}
		if m.AutoPlay {
			entry["autoPlay"] = true
		}
		if m.Loop {
			entry["loop"] = true
		}
		if m.FullScreen {
			entry["fullScreen"] = true
		}
		if m.PlayAcrossSlides {
			entry["playAcrossSlides"] = true
		}
		if m.HideDuringShow {
			entry["hideDuringShow"] = true
		}
		if m.TrimStartMs > 0 {
			entry["trimStartMs"] = m.TrimStartMs
		}
		if m.TrimEndMs > 0 {
			entry["trimEndMs"] = m.TrimEndMs
		}
		if len(m.Bookmarks) > 0 {
			entry["bookmarkCount"] = len(m.Bookmarks)
		}
		if len(m.Captions) > 0 {
			entry["captionCount"] = len(m.Captions)
		}
		*out = append(*out, entry)
	}
	for i := range elem.Children {
		appendPPTXElementMedia(&elem.Children[i], out)
	}
}

// collectPPTXSlideMedia 收集单张幻灯片中全部音视频媒体元数据列表
// 入参: sl 幻灯片模型指针
// 返回: []map[string]any 媒体元数据列表
func collectPPTXSlideMedia(sl *ooxgo.Slide) []map[string]any {
	if sl == nil || len(sl.Elements) == 0 {
		return nil
	}
	var out []map[string]any
	for _, elem := range sl.Elements {
		appendPPTXElementMedia(elem, &out)
	}
	return out
}

// mapPPTXSlideGroup 将PPTX分节或自定义放映的幻灯片索引列表映射为一基检视条目
// 入参: id 分节或放映标识, name 名称, slideIndices 零基幻灯片索引切片, slideCount 总幻灯片数
// 返回: map[string]any 结构化条目
func mapPPTXSlideGroup(id any, name string, slideIndices []int, slideCount int) map[string]any {
	slides := make([]int, 0, len(slideIndices))
	for _, sIdx := range slideIndices {
		if sIdx >= 0 && sIdx < slideCount {
			slides = append(slides, sIdx+1)
		}
	}
	return map[string]any{
		"id":     id,
		"name":   name,
		"slides": slides,
	}
}

// cloneInspectSlice 复制检视条目切片及其直接映射容器，避免调用方修改影响会话缓存
// 入参: src 源映射切片
// 返回: []map[string]any 独立映射切片副本
func cloneInspectSlice(src []map[string]any) []map[string]any {
	if src == nil {
		return nil
	}
	out := make([]map[string]any, len(src))
	for i, item := range src {
		out[i] = maps.Clone(item)
	}
	return out
}

// mergeXLSXSheetPagesIntoInspect 将最新工作表零基起始页与页数同步到XLSX检视条目副本
// 入参: sheets 检视工作表列表, summaries 会话工作表分页摘要
// 返回: []map[string]any 合并分页字段后的独立切片副本
func mergeXLSXSheetPagesIntoInspect(sheets []map[string]any, summaries []xlsxSheetSummary) []map[string]any {
	out := cloneInspectSlice(sheets)
	if len(out) == 0 || len(summaries) == 0 {
		return out
	}
	byIndex := make(map[int]xlsxSheetSummary, len(summaries))
	for _, item := range summaries {
		byIndex[item.Index] = item
	}
	applyPageInfo := func(entry map[string]any, info xlsxSheetSummary) {
		if info.StartPage >= 0 {
			entry["startPage"] = info.StartPage
			entry["pageCount"] = info.PageCount
		} else {
			delete(entry, "startPage")
			delete(entry, "pageCount")
		}
	}
	for _, entry := range out {
		if entry == nil {
			continue
		}
		if idx, ok := entry["index"].(int); ok {
			if info, hit := byIndex[idx]; hit {
				applyPageInfo(entry, info)
				continue
			}
		}
		if name, ok := entry["name"].(string); ok {
			for _, item := range summaries {
				if ooxgo.MatchSheetName(name, item.Name) {
					applyPageInfo(entry, item)
					break
				}
			}
		}
	}
	return out
}

// isAllPagesSelection 判断零基页码切片是否恰好按序覆盖旧视图全部页面
// 入参: indices 零基页码切片, total 旧视图总页数
// 返回: bool 是否为全页选择
func isAllPagesSelection(indices []int, total int) bool {
	if total <= 0 || len(indices) != total {
		return false
	}
	for i, idx := range indices {
		if idx != i {
			return false
		}
	}
	return true
}

// pptxSourceHasSlidesEffects 检测PPTX目标幻灯片是否应触发HTMLModeAuto解析为演示幻灯片模式
// 入参: ctx 取消上下文, input 源文档输入, password 解密口令, decrypter 证书解密器, oldSkipHidden 旧跳过隐藏标记, oldIncludeNotes 旧含备注页标记, newSkipHidden 新跳过隐藏标记, indices 旧视图零基选页索引
// 返回: bool 是否应解析为动态演示幻灯片模式
func pptxSourceHasSlidesEffects(ctx context.Context, input *ofdgo.Input, password []byte, decrypter crypto.Decrypter, oldSkipHidden, oldIncludeNotes, newSkipHidden bool, indices []int) bool {
	if input == nil || input.Size() <= 0 {
		return false
	}
	openSkip := oldSkipHidden
	openNotes := oldIncludeNotes
	if len(indices) == 0 {
		openSkip = newSkipHidden
		openNotes = false
	}
	ooxReader, err := ooxgo.OpenContext(ctx, input, input.Size(), buildWebUIOOXOpenOptions(password, decrypter, false, nil, ooxgo.WithSkipHiddenSlides(openSkip), ooxgo.WithIncludeNotesPages(openNotes))...)
	if err != nil {
		return false
	}
	defer ooxReader.Close()
	infos, err := ooxReader.PagesInfo(ctx)
	if err != nil || len(infos) == 0 {
		return false
	}
	targetSlides := make([]int, 0, len(infos))
	seen := make(map[int]bool, len(infos))
	addSlide := func(info ooxgo.PageInfo) {
		if info.IsNotes || info.SlideIndex < 0 {
			return
		}
		if newSkipHidden && info.Hidden {
			return
		}
		if !seen[info.SlideIndex] {
			seen[info.SlideIndex] = true
			targetSlides = append(targetSlides, info.SlideIndex)
		}
	}
	if len(indices) == 0 {
		for _, info := range infos {
			addSlide(info)
		}
	} else {
		for _, idx := range indices {
			if idx >= 0 && idx < len(infos) {
				addSlide(infos[idx])
			}
		}
	}
	if len(targetSlides) == 0 {
		return false
	}
	if len(targetSlides) > 1 {
		return true
	}
	for _, slIdx := range targetSlides {
		if ctx.Err() != nil {
			return false
		}
		if tl, tlErr := ooxReader.SlideTimeline(ctx, slIdx); tlErr == nil && tl != nil {
			if len(tl.Tracks) > 0 || len(tl.ClickSteps) > 0 || tl.Transition != nil {
				return true
			}
		}
	}
	return false
}

// remapPPTXPageIndices 依据ooxgo权威PagesInfo槽位映射将PPTX旧视图零基索引安全重映射到新导入选项对应的页码
// 入参: ctx 取消上下文, input 源文档输入, password 解密口令, decrypter 证书解密器, oldSkipHidden 旧跳过隐藏标记, oldIncludeNotes 旧含备注标记, newSkipHidden 新跳过隐藏标记, newIncludeNotes 新含备注标记, oldTotal 旧总页数, newTotal 新总页数, indices 旧视图零基索引, singlePage 是否单页导出
// 返回: []int 新视图有效零基页码列表, error 越界或空页错误
func remapPPTXPageIndices(ctx context.Context, input *ofdgo.Input, password []byte, decrypter crypto.Decrypter, oldSkipHidden, oldIncludeNotes, newSkipHidden, newIncludeNotes bool, oldTotal, newTotal int, indices []int, singlePage bool) ([]int, error) {
	validateBounds := func(list []int) ([]int, error) {
		for _, idx := range list {
			if idx < 0 || idx >= newTotal {
				return nil, fmt.Errorf("page index %d out of range after applying Office import options (total %d)", idx+1, newTotal)
			}
		}
		return slices.Clone(list), nil
	}
	type slideEntry struct {
		slideIdx int
		isNotes  bool
	}
	loadEntries := func(skipHidden, includeNotes bool) ([]slideEntry, bool) {
		ooxReader, err := ooxgo.OpenContext(ctx, input, input.Size(), buildWebUIOOXOpenOptions(password, decrypter, false, nil, ooxgo.WithSkipHiddenSlides(skipHidden), ooxgo.WithIncludeNotesPages(includeNotes))...)
		if err != nil {
			return nil, false
		}
		defer ooxReader.Close()
		infos, err := ooxReader.PagesInfo(ctx)
		if err != nil || len(infos) == 0 {
			return nil, false
		}
		entries := make([]slideEntry, len(infos))
		for i, info := range infos {
			if info.SlideIndex < 0 {
				return nil, false
			}
			entries[i] = slideEntry{slideIdx: info.SlideIndex, isNotes: info.IsNotes}
		}
		return entries, true
	}
	oldEntries, okOld := loadEntries(oldSkipHidden, oldIncludeNotes)
	if !okOld {
		return validateBounds(indices)
	}
	var newEntries []slideEntry
	if oldSkipHidden == newSkipHidden && oldIncludeNotes == newIncludeNotes {
		newEntries = oldEntries
	} else {
		var okNew bool
		newEntries, okNew = loadEntries(newSkipHidden, newIncludeNotes)
		if !okNew {
			return validateBounds(indices)
		}
	}
	if len(oldEntries) != oldTotal || len(newEntries) != newTotal {
		return validateBounds(indices)
	}
	newIndexByEntry := make(map[slideEntry]int, len(newEntries))
	for i, ent := range newEntries {
		newIndexByEntry[ent] = i
	}
	out := make([]int, 0, len(indices))
	for _, oldIdx := range indices {
		if oldIdx < 0 || oldIdx >= len(oldEntries) {
			return nil, fmt.Errorf("page index %d out of range", oldIdx+1)
		}
		ent := oldEntries[oldIdx]
		if newIdx, ok := newIndexByEntry[ent]; ok {
			out = append(out, newIdx)
			if !singlePage && !oldIncludeNotes && newIncludeNotes && !ent.isNotes {
				if notesIdx, hasNotes := newIndexByEntry[slideEntry{slideIdx: ent.slideIdx, isNotes: true}]; hasNotes {
					out = append(out, notesIdx)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("所选页面已被PPTX导入选项过滤")
	}
	return validateBounds(out)
}

// graphicObjectID 提取图形对象标识，载荷为空时返回false
// 入参: object 图形对象
// 返回: string 对象标识, bool 是否有效
func graphicObjectID(object ofdgo.GraphicObject) (string, bool) {
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			return object.TextObject.ID, true
		}
	case "ImageObject":
		if object.ImageObject != nil {
			return object.ImageObject.ID, true
		}
	case "PathObject":
		if object.PathObject != nil {
			return object.PathObject.ID, true
		}
	case "CompositeObject":
		if object.CompositeObject != nil {
			return object.CompositeObject.ID, true
		}
	}
	return "", false
}

// graphicObjectAlpha 提取图形对象透明度指针，载荷为空时返回nil
// 入参: object 图形对象
// 返回: *int 透明度指针
func graphicObjectAlpha(object ofdgo.GraphicObject) *int {
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			return object.TextObject.Alpha
		}
	case "PathObject":
		if object.PathObject != nil {
			return object.PathObject.Alpha
		}
	case "ImageObject":
		if object.ImageObject != nil {
			return object.ImageObject.Alpha
		}
	case "CompositeObject":
		if object.CompositeObject != nil {
			return object.CompositeObject.Alpha
		}
	}
	return nil
}

// annotationHasVisibleAppearance 判断注解外观是否包含任意可见绘制对象
// 入参: objects 注解外观图元列表
// 返回: bool 是否存在可见绘制内容
func annotationHasVisibleAppearance(objects []ofdgo.GraphicObject) bool {
	for _, object := range objects {
		switch object.Type {
		case "TextObject":
			if object.TextObject != nil && (object.TextObject.Visible == nil || *object.TextObject.Visible) {
				return true
			}
		case "PathObject":
			if p := object.PathObject; p != nil && (p.Visible == nil || *p.Visible) && (p.Fill != nil && *p.Fill || p.Stroke == nil || *p.Stroke) {
				return true
			}
		case "ImageObject":
			if object.ImageObject != nil && (object.ImageObject.Visible == nil || *object.ImageObject.Visible) {
				return true
			}
		case "CompositeObject":
			if object.CompositeObject != nil && (object.CompositeObject.Visible == nil || *object.CompositeObject.Visible) {
				return true
			}
		}
	}
	return false
}

// graphicObjectCTM 提取图形对象变换矩阵文本，载荷为空时返回空字符串
// 入参: object 图形对象
// 返回: string 变换矩阵文本
func graphicObjectCTM(object ofdgo.GraphicObject) string {
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			return object.TextObject.CTM
		}
	case "PathObject":
		if object.PathObject != nil {
			return object.PathObject.CTM
		}
	case "ImageObject":
		if object.ImageObject != nil {
			return object.ImageObject.CTM
		}
	case "CompositeObject":
		if object.CompositeObject != nil {
			return object.CompositeObject.CTM
		}
	}
	return ""
}

// equalBoolPtr 比较两个可选布尔指针的值是否相等
// 入参: a 首个指针, b 第二个指针
// 返回: bool 是否相等
func equalBoolPtr(a, b *bool) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// equalFloatPtr 比较两个可选浮点指针的值是否相等
// 入参: a 首个指针, b 第二个指针
// 返回: bool 是否相等
func equalFloatPtr(a, b *float64) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// equalImageBorderGeometry 比较两幅图像边框的几何属性是否一致
// 入参: a 首个边框, b 第二个边框
// 返回: bool 是否一致
func equalImageBorderGeometry(a, b *ofdgo.ImageBorder) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return equalFloatPtr(a.LineWidth, b.LineWidth) &&
		a.HorizonalCornerRadius == b.HorizonalCornerRadius &&
		a.VerticalCornerRadius == b.VerticalCornerRadius &&
		a.DashOffset == b.DashOffset &&
		a.DashPattern == b.DashPattern
}

// equalTextGeometry 比较两个裁剪内文本对象的几何属性是否一致
// 入参: a 首个文本对象, b 第二个文本对象
// 返回: bool 是否一致
func equalTextGeometry(a, b *ofdgo.TextObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Boundary == b.Boundary &&
		a.DrawParam == b.DrawParam &&
		a.LineWidth == b.LineWidth &&
		a.LineWidthSet == b.LineWidthSet &&
		a.Cap == b.Cap &&
		a.DashPattern == b.DashPattern &&
		a.DashPatternSet == b.DashPatternSet &&
		equalFloatPtr(a.DashOffset, b.DashOffset) &&
		a.Join == b.Join &&
		a.MiterLimit == b.MiterLimit &&
		a.MiterLimitSet == b.MiterLimitSet &&
		a.Font == b.Font &&
		a.Size == b.Size &&
		a.Weight == b.Weight &&
		a.WeightSet == b.WeightSet &&
		a.Italic == b.Italic &&
		a.ItalicSet == b.ItalicSet &&
		a.HScale == b.HScale &&
		a.ReadDirection == b.ReadDirection &&
		a.CharDirection == b.CharDirection &&
		a.CTM == b.CTM &&
		equalBoolPtr(a.Visible, b.Visible) &&
		equalBoolPtr(a.Fill, b.Fill) &&
		equalBoolPtr(a.Stroke, b.Stroke) &&
		slices.Equal(a.CGTransform, b.CGTransform) &&
		slices.Equal(a.TextCode, b.TextCode) &&
		equalClipsGeometry(a.Clips, b.Clips)
}

// equalPathGeometry 比较两个路径对象的几何属性是否一致
// 入参: a 首个路径对象, b 第二个路径对象
// 返回: bool 是否一致
func equalPathGeometry(a, b *ofdgo.PathObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID &&
		a.Boundary == b.Boundary &&
		a.DrawParam == b.DrawParam &&
		a.LineWidth == b.LineWidth &&
		a.LineWidthSet == b.LineWidthSet &&
		a.Join == b.Join &&
		a.Cap == b.Cap &&
		equalFloatPtr(a.DashOffset, b.DashOffset) &&
		a.DashPattern == b.DashPattern &&
		a.DashPatternSet == b.DashPatternSet &&
		a.MiterLimit == b.MiterLimit &&
		a.MiterLimitSet == b.MiterLimitSet &&
		a.CTM == b.CTM &&
		equalBoolPtr(a.Visible, b.Visible) &&
		equalBoolPtr(a.Stroke, b.Stroke) &&
		equalBoolPtr(a.Fill, b.Fill) &&
		a.Rule == b.Rule &&
		a.AbbreviatedData == b.AbbreviatedData &&
		equalClipsGeometry(a.Clips, b.Clips)
}

// equalImageGeometry 比较两个图片对象的几何属性是否一致
// 入参: a 首个图片对象, b 第二个图片对象
// 返回: bool 是否一致
func equalImageGeometry(a, b *ofdgo.ImageObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID &&
		a.Boundary == b.Boundary &&
		a.DrawParam == b.DrawParam &&
		a.LineWidth == b.LineWidth &&
		a.LineWidthSet == b.LineWidthSet &&
		a.Cap == b.Cap &&
		a.Join == b.Join &&
		a.MiterLimit == b.MiterLimit &&
		a.MiterLimitSet == b.MiterLimitSet &&
		equalFloatPtr(a.DashOffset, b.DashOffset) &&
		a.DashPattern == b.DashPattern &&
		a.DashPatternSet == b.DashPatternSet &&
		a.ResourceID == b.ResourceID &&
		a.Substitution == b.Substitution &&
		a.ImageMask == b.ImageMask &&
		a.CTM == b.CTM &&
		equalBoolPtr(a.Visible, b.Visible) &&
		equalImageBorderGeometry(a.Border, b.Border) &&
		equalClipsGeometry(a.Clips, b.Clips)
}

// equalCompositeGeometry 比较两个复合对象的几何属性是否一致
// 入参: a 首个复合对象, b 第二个复合对象
// 返回: bool 是否一致
func equalCompositeGeometry(a, b *ofdgo.CompositeObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID &&
		a.Boundary == b.Boundary &&
		a.CTM == b.CTM &&
		a.ResourceID == b.ResourceID &&
		a.DrawParam == b.DrawParam &&
		a.LineWidth == b.LineWidth &&
		a.LineWidthSet == b.LineWidthSet &&
		a.Cap == b.Cap &&
		a.Join == b.Join &&
		a.MiterLimit == b.MiterLimit &&
		a.MiterLimitSet == b.MiterLimitSet &&
		equalFloatPtr(a.DashOffset, b.DashOffset) &&
		a.DashPattern == b.DashPattern &&
		a.DashPatternSet == b.DashPatternSet &&
		equalBoolPtr(a.Visible, b.Visible) &&
		equalClipsGeometry(a.Clips, b.Clips)
}

// equalClipsGeometry 比较两个裁剪集合的几何属性是否一致
// 入参: a 首个裁剪集合, b 第二个裁剪集合
// 返回: bool 是否一致
func equalClipsGeometry(a, b *ofdgo.Clips) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || !equalBoolPtr(a.TransFlag, b.TransFlag) || len(a.Clip) != len(b.Clip) {
		return false
	}
	for i := range a.Clip {
		areasA, areasB := a.Clip[i].Area, b.Clip[i].Area
		if len(areasA) != len(areasB) {
			return false
		}
		for j := range areasA {
			aa, bb := areasA[j], areasB[j]
			if aa.DrawParam != bb.DrawParam || aa.CTM != bb.CTM || len(aa.Path) != len(bb.Path) || len(aa.Text) != len(bb.Text) {
				return false
			}
			for k := range aa.Path {
				if !equalPathGeometry(&aa.Path[k], &bb.Path[k]) {
					return false
				}
			}
			for k := range aa.Text {
				if !equalTextGeometry(&aa.Text[k], &bb.Text[k]) {
					return false
				}
			}
		}
	}
	return true
}

// equalGraphicObjectGeometry 以零反射方式直连比较两个图形对象的几何属性
// 入参: a 首个图形对象, b 第二个图形对象
// 返回: bool 几何属性是否一致
func equalGraphicObjectGeometry(a, b ofdgo.GraphicObject) bool {
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case "PathObject":
		return equalPathGeometry(a.PathObject, b.PathObject)
	case "ImageObject":
		return equalImageGeometry(a.ImageObject, b.ImageObject)
	case "CompositeObject":
		return equalCompositeGeometry(a.CompositeObject, b.CompositeObject)
	default:
		return false
	}
}

// appendClipDrawParams 递归收集裁剪区域及其子对象引用的绘制参数标识，并标记是否包含文字裁剪
// 入参: dst 目标切片, clips 裁剪集合
// 返回: []string 绘制参数标识切片, bool 是否包含文字裁剪
func appendClipDrawParams(dst []string, clips *ofdgo.Clips) ([]string, bool) {
	if clips == nil {
		return dst, false
	}
	hasText := false
	for i := range clips.Clip {
		for j := range clips.Clip[i].Area {
			area := &clips.Clip[i].Area[j]
			if area.DrawParam != "" {
				dst = append(dst, area.DrawParam)
			}
			for k := range area.Path {
				if area.Path[k].DrawParam != "" {
					dst = append(dst, area.Path[k].DrawParam)
				}
				var nestedText bool
				dst, nestedText = appendClipDrawParams(dst, area.Path[k].Clips)
				hasText = hasText || nestedText
			}
			if len(area.Text) > 0 {
				hasText = true
			}
			for k := range area.Text {
				if area.Text[k].DrawParam != "" {
					dst = append(dst, area.Text[k].DrawParam)
				}
				var nestedText bool
				dst, nestedText = appendClipDrawParams(dst, area.Text[k].Clips)
				hasText = hasText || nestedText
			}
		}
	}
	return dst, hasText
}

// writeDrawParamHash 将影响几何计算的绘制参数字段写入摘要计算器
// 入参: h 摘要写入器, tag 槽位标签, param 已解析绘制参数
func writeDrawParamHash(h io.Writer, tag string, param *ofdgo.DrawParam) {
	var buf [32]byte
	_, _ = h.Write([]byte(tag))
	if param == nil {
		buf[0] = 0
		_, _ = h.Write(buf[:1])
		return
	}
	buf[0] = 1
	if param.LineWidthSet {
		buf[1] = 1
	}
	if param.MiterLimitSet {
		buf[2] = 1
	}
	if param.DashPatternSet {
		buf[3] = 1
	}
	binary.LittleEndian.PutUint64(buf[4:12], math.Float64bits(param.LineWidth))
	binary.LittleEndian.PutUint64(buf[12:20], math.Float64bits(param.MiterLimit))
	if param.DashOffset != nil {
		buf[20] = 1
		binary.LittleEndian.PutUint64(buf[21:29], math.Float64bits(*param.DashOffset))
	}
	_, _ = h.Write(buf[:29])
	_, _ = h.Write([]byte(param.Join))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(param.Cap))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(param.DashPattern))
	_, _ = h.Write([]byte{0})
}

// resFilesDigest 计算一组文档级资源路径对应原始内容的摘要，路径为空时返回零值
// 入参: reader 文档阅读器, paths 资源路径列表
// 返回: [32]byte 资源内容摘要
func resFilesDigest(reader *ofdgo.Reader, paths []string) [32]byte {
	return resFilesDigestBase(reader, "", paths)
}

// resFilesDigestBase 按基准包内路径计算一组资源文件原始内容的摘要，支持相对路径PageRes
// 入参: reader 文档阅读器, basePath 页面文件在包内的完整路径，空字符串表示文档根目录基准, paths 资源路径列表
// 返回: [32]byte 资源内容摘要
func resFilesDigestBase(reader *ofdgo.Reader, basePath string, paths []string) [32]byte {
	if reader == nil || len(paths) == 0 {
		return [32]byte{}
	}
	baseDir := ""
	if basePath != "" {
		baseDir = path.Dir(strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(basePath), "\\", "/"), "/"))
	}
	hash := sha256.New()
	var length [8]byte
	for _, resLink := range paths {
		lookup := resLink
		trimmed := strings.ReplaceAll(strings.TrimSpace(resLink), "\\", "/")
		if baseDir != "" && trimmed != "" && !strings.HasPrefix(trimmed, "/") {
			clean := path.Clean(path.Join(baseDir, trimmed))
			lookup = "/" + strings.TrimPrefix(clean, "/")
		}
		data, err := reader.ResData(lookup)
		binary.LittleEndian.PutUint64(length[:], uint64(len(resLink)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(resLink))
		if err != nil {
			_, _ = hash.Write([]byte{0})
			continue
		}
		_, _ = hash.Write([]byte{1})
		binary.LittleEndian.PutUint64(length[:], uint64(len(data)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write(data)
	}
	var digest [32]byte
	hash.Sum(digest[:0])
	return digest
}

// cropBoxFromJS 解析画布裁剪矩形，支持{x,y,w,h}/{x,y,width,height}对象或4个数值参数
// 入参: args 矩形参数切片
// 返回: ofdgo.Box 裁剪区域, error 参数错误
func cropBoxFromJS(args []platformValue) (ofdgo.Box, error) {
	if len(args) == 0 {
		return ofdgo.Box{}, fmt.Errorf("missing crop box")
	}
	if args[0].Type() == platformTypeObject && !isNilValue(args[0]) {
		rect := args[0]
		xVal, yVal := rect.Get("x"), rect.Get("y")
		wVal := rect.Get("w")
		if isNilValue(wVal) {
			wVal = rect.Get("width")
		}
		hVal := rect.Get("h")
		if isNilValue(hVal) {
			hVal = rect.Get("height")
		}
		if xVal.Type() != platformTypeNumber || yVal.Type() != platformTypeNumber || wVal.Type() != platformTypeNumber || hVal.Type() != platformTypeNumber {
			return ofdgo.Box{}, fmt.Errorf("invalid crop box")
		}
		return ofdgo.Box{X: xVal.Float(), Y: yVal.Float(), W: wVal.Float(), H: hVal.Float()}, nil
	}
	if len(args) >= 4 && args[0].Type() == platformTypeNumber && args[1].Type() == platformTypeNumber && args[2].Type() == platformTypeNumber && args[3].Type() == platformTypeNumber {
		return ofdgo.Box{X: args[0].Float(), Y: args[1].Float(), W: args[2].Float(), H: args[3].Float()}, nil
	}
	return ofdgo.Box{}, fmt.Errorf("invalid crop box")
}

// estimateEditorPageCacheBytes 估算单页编辑态几何缓存条目占用的内存字节数
// 入参: entry 页面几何缓存条目
// 返回: int64 估算字节数
func estimateEditorPageCacheBytes(entry *editorPageObjectCache) int64 {
	if entry == nil {
		return 0
	}
	var total int64 = 256
	for id, item := range entry.entries {
		total += 512 + int64(len(id)) + int64(len(item.layerDrawParam)) + int64(len(item.outline))
		for _, contour := range item.contours {
			total += 64 + int64(len(contour.Path))
		}
	}
	return total
}

// estimateEditorObjectsBytes 估算单页编辑态对象快照占用的内存字节数
// 入参: objects 对象列表
// 返回: int64 估算字节数
func estimateEditorObjectsBytes(objects []any) int64 {
	var total int64 = 256
	for _, raw := range objects {
		item, ok := raw.(map[string]any)
		if !ok {
			total += 64
			continue
		}
		total += 512 + int64(len(item))*48
		if outline, ok := item["outline"].(string); ok {
			total += int64(len(outline))
		}
		if text, ok := item["text"].(string); ok {
			total += int64(len(text))
		}
		if contours, ok := item["contours"].([]any); ok {
			for _, c := range contours {
				if cm, ok := c.(map[string]any); ok {
					if p, ok := cm["path"].(string); ok {
						total += 48 + int64(len(p))
					}
				}
			}
		}
		if rt, ok := item["richText"]; ok {
			total += estimateEditorRichTextBytes(rt)
		}
		if tb, ok := item["table"]; ok {
			total += estimateEditorTableBytes(tb)
		}
		if bc, ok := item["barcode"].(map[string]any); ok {
			total += 256
			if content, ok := bc["content"].(string); ok {
				total += int64(len(content))
			}
		}
	}
	return total
}

// estimateEditorRichTextBytes 估算编辑态富文本映射占用的内存字节数
// 入参: raw 富文本映射对象
// 返回: int64 估算字节数
func estimateEditorRichTextBytes(raw any) int64 {
	rt, ok := raw.(map[string]any)
	if !ok {
		return 0
	}
	var total int64 = 512
	if runs, ok := rt["runs"].([]any); ok {
		for _, runRaw := range runs {
			total += 384
			if run, ok := runRaw.(map[string]any); ok {
				if text, ok := run["text"].(string); ok {
					total += int64(len(text))
				}
			}
		}
	}
	if paragraphs, ok := rt["paragraphs"].([]any); ok {
		total += int64(len(paragraphs)) * 128
	}
	return total
}

// estimateEditorTableBytes 估算编辑态表格映射占用的内存字节数
// 入参: raw 表格映射对象
// 返回: int64 估算字节数
func estimateEditorTableBytes(raw any) int64 {
	tb, ok := raw.(map[string]any)
	if !ok {
		return 0
	}
	var total int64 = 1024
	for _, key := range [4]string{"colOffsets", "colWidths", "rowOffsets", "rowHeights"} {
		if vals, ok := tb[key].([]float64); ok {
			total += int64(len(vals)) * 8
		}
	}
	for _, key := range [2]string{"autoHeights", "headers"} {
		if vals, ok := tb[key].([]bool); ok {
			total += int64(len(vals))
		}
	}
	if cells, ok := tb["cells"].([]any); ok {
		for _, rawCell := range cells {
			cell, ok := rawCell.(map[string]any)
			if !ok {
				total += 64
				continue
			}
			total += 512 + int64(len(cell))*48
			if text, ok := cell["text"].(string); ok {
				total += int64(len(text))
			}
			if rt, ok := cell["richText"]; ok {
				total += estimateEditorRichTextBytes(rt)
			}
			if _, ok := cell["border"].(map[string]any); ok {
				total += 192
			}
			if borders, ok := cell["borders"].(map[string]any); ok {
				total += 192
				for _, sideRaw := range borders {
					if side, ok := sideRaw.(map[string]any); ok {
						total += 192
						if color, ok := side["color"].(string); ok {
							total += int64(len(color))
						}
					}
				}
			}
		}
	}
	return total
}

// cloneEditorValue 深拷贝编辑态纯映射与切片对象，防止调用方原地修改污染只读快照
// 入参: value 原始对象值
// 返回: any 独立副本
func cloneEditorValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = cloneEditorValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneEditorValue(item)
		}
		return out
	case []string:
		return slices.Clone(v)
	case []float64:
		return slices.Clone(v)
	case []bool:
		return slices.Clone(v)
	default:
		return value
	}
}

// normalizeTemplateID 归一化模板标识，正十进制整数与库层editorResourceID保持一致，非数字仅裁剪空白
// 入参: id 原始模板标识
// 返回: string 归一化模板标识，空或纯空白返回空字符串
func normalizeTemplateID(id string) string {
	trimmed := strings.Trim(id, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	if v, err := strconv.ParseUint(trimmed, 10, 32); err == nil && v > 0 {
		return strconv.FormatUint(v, 10)
	}
	return trimmed
}

// templateLayerOrder 计算页面模板引用的绘制层顺序，与渲染器templateOrder保持一致
// 入参: ref 页面模板引用, tpl 文档模板页声明
// 返回: int 绘制层顺序（0背景、1正文、2前景）
func templateLayerOrder(ref ofdgo.Template, tpl ofdgo.TemplatePage) int {
	kind := ref.ZOrder
	if kind == "" {
		kind = tpl.ZOrder
	}
	switch kind {
	case "", "Background":
		return 0
	case "Foreground":
		return 2
	default:
		return 1
	}
}

// sourceSyncContext 返回不随单次视图取消中断的内存同步上下文，避免已转换页面在注入瞬间被丢弃
// 入参: ctx 基础上下文
// 返回: context.Context 不可由单次视图取消的同步上下文
func sourceSyncContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

// nextPendingPages 从上次游标位置环绕收集最多limit个未就绪零基页码并推进游标
// 入参: pending 渐进外部文档状态, limit 最大收集页数
// 返回: []int 未就绪零基页码列表
func nextPendingPages(pending *pendingSource, limit int) []int {
	if pending == nil || pending.importer == nil || limit <= 0 {
		return nil
	}
	total := pending.importer.PageCount()
	if total <= 0 {
		return nil
	}
	start := pending.next
	if start < 0 || start >= total {
		start = 0
	}
	batch := make([]int, 0, min(limit, total))
	for offset := 0; offset < total && len(batch) < limit; offset++ {
		idx := (start + offset) % total
		if !pending.importer.Ready(idx) {
			batch = append(batch, idx)
		}
	}
	if len(batch) > 0 {
		pending.next = (batch[len(batch)-1] + 1) % total
	}
	return batch
}

// sameCompatibility 比较两组非标准兼容选项在语义上是否等价
// 入参: a 第一组非标准兼容选项, b 第二组非标准兼容选项
// 返回: bool 语义是否相同
func sameCompatibility(a, b ofdgo.CompatibilityOptions) bool {
	if a.StampOpacity == 100 {
		a.StampOpacity = 0
	}
	if b.StampOpacity == 100 {
		b.StampOpacity = 0
	}
	return a == b
}

// parseKnownResourceArg 延迟分配并解析数组或换行分隔字符串形式的已知资源名称集合
// 入参: value 平台参数值, known 目标集合
// 返回: map[string]bool 更新后的已知资源集合
func parseKnownResourceArg(value platformValue, known map[string]bool) map[string]bool {
	if isNilValue(value) {
		return known
	}
	if value.Type() == platformTypeString {
		raw := value.String()
		for len(raw) > 0 {
			var item string
			if idx := strings.IndexByte(raw, '\n'); idx >= 0 {
				item, raw = raw[:idx], raw[idx+1:]
			} else {
				item, raw = raw, ""
			}
			if item != "" {
				if known == nil {
					known = make(map[string]bool)
				}
				known[item] = true
			}
		}
		return known
	}
	n := value.Length()
	for j := 0; j < n; j++ {
		if name := value.Index(j).String(); name != "" {
			if known == nil {
				known = make(map[string]bool, n-j)
			}
			known[name] = true
		}
	}
	return known
}

// jsFloatPtr 将可选浮点指针转换为浏览器可直接接收的数值或nil
// 入参: value 可选浮点指针
// 返回: any 浮点数值或nil
func jsFloatPtr(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

// optionalBool 读取可选布尔参数，非布尔值返回false
// 入参: v 平台参数值
// 返回: bool 布尔值
func optionalBool(v platformValue) bool {
	return v.Type() == platformTypeBoolean && v.Bool()
}

// readSearchOptions 解析可选的搜索选项对象
// 入参: args 参数切片, index 选项参数位置
// 返回: ofdgo.SearchOptions 搜索选项
func readSearchOptions(args []platformValue, index int) ofdgo.SearchOptions {
	if len(args) <= index || isNilValue(args[index]) {
		return ofdgo.SearchOptions{}
	}
	value := args[index]
	return ofdgo.SearchOptions{
		CaseSensitive: optionalBool(value.Get("caseSensitive")),
		WholeWord:     optionalBool(value.Get("wholeWord")),
		Regex:         optionalBool(value.Get("regex")),
		CrossLine:     optionalBool(value.Get("crossLine")),
	}
}

// readMemoryStats 通过无STW的runtime/metrics原子指标读取当前Go运行时堆活跃及系统内存统计，供WASM按真实堆活跃量调度并发
// 返回: memoryStats 内存统计指标
func readMemoryStats() memoryStats {
	samples := [...]metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/memory/classes/total:bytes"},
	}
	metrics.Read(samples[:])
	readU64 := func(idx int) uint64 {
		if samples[idx].Value.Kind() == metrics.KindUint64 {
			return samples[idx].Value.Uint64()
		}
		return 0
	}
	heapObjects := readU64(0)
	heapUnused := readU64(1)
	heapFree := readU64(2)
	heapReleased := readU64(3)
	heapInuse := heapObjects + heapUnused
	return memoryStats{
		HeapInuse: heapInuse,
		HeapAlloc: heapObjects,
		HeapSys:   heapInuse + heapFree + heapReleased,
		Sys:       readU64(4),
	}
}

// encodeResultBytes 将接口结果序列化为UTF-8 JSON字节切片，避免热路径提前转为字符串
// 入参: result 返回结果
// 返回: []byte JSON字节
func encodeResultBytes(result apiResult) []byte {
	data, err := json.Marshal(result)
	if err != nil {
		fallback, _ := json.Marshal(apiResult{OK: false, Error: err.Error()})
		return fallback
	}
	return data
}

// colorHexToRGB 将十六进制颜色转换为OFD空格分隔的RGB字符串
// 入参: raw 原始颜色字符串
// 返回: string 标准化RGB字符串
func colorHexToRGB(raw string) string {
	colorValue := strings.TrimSpace(raw)
	if len(colorValue) > 0 && colorValue[0] == '#' {
		hexStr := colorValue[1:]
		if len(hexStr) == 3 || len(hexStr) == 4 {
			hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2]})
		}
		if len(hexStr) == 6 || len(hexStr) == 8 {
			if rgba, err := hex.DecodeString(hexStr); err == nil && len(rgba) >= 3 {
				return fmt.Sprintf("%d %d %d", rgba[0], rgba[1], rgba[2])
			}
		}
	}
	return colorValue
}

// objectAngle 提取图形对象当前主轴的顺时针旋转角度
// 入参: object 图形对象
// 返回: float64 顺时针角度，单位为度
func objectAngle(object ofdgo.GraphicObject) float64 {
	ctm := graphicObjectCTM(object)
	if ctm == "" {
		return 0
	}
	return matrixAngle(ofdgo.NewMatrix(ctm))
}

// shapeMatrixUpright 判断基本图形矩阵是否保持正向轴对齐
// 入参: matrix 变换矩阵
// 返回: bool 是否正向轴对齐
func shapeMatrixUpright(matrix ofdgo.Matrix) bool {
	v := matrix.Values()
	return v[0] > 0 && v[3] > 0 && math.Abs(v[1]) <= 1e-9 && math.Abs(v[2]) <= 1e-9
}

// matrixAngle 从仿射变换矩阵提取主轴顺时针角度并规整到(-180,180]
// 入参: matrix 变换矩阵
// 返回: float64 顺时针角度，单位为度
func matrixAngle(matrix ofdgo.Matrix) float64 {
	v := matrix.Values()
	if math.Hypot(v[0], v[1]) == 0 {
		return 0
	}
	deg := math.Atan2(v[1], v[0]) * 180 / math.Pi
	if math.Abs(deg) <= 1e-6 || math.Abs(math.Abs(deg)-360) <= 1e-6 {
		return 0
	}
	if math.Abs(deg+180) <= 1e-6 {
		return 180
	}
	return math.Round(deg*100) / 100
}

// parseOptionalVerifyTime 解析可选RFC3339Nano时间戳字符串
// 入参: value 时间字符串参数
// 返回: *time.Time 解析结果，空值返回nil, error 格式错误
func parseOptionalVerifyTime(value platformValue) (*time.Time, error) {
	raw := strings.TrimSpace(optionalString(value))
	if raw == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid verifyTime %q", raw)
	}
	return &parsed, nil
}

// parseOptionalBigInt 解析十进制或0x十六进制大整数Nonce
// 入参: value 平台参数值
// 返回: *big.Int 解析结果，空值返回nil, error 格式错误
func parseOptionalBigInt(value platformValue) (*big.Int, error) {
	if isNilValue(value) {
		return nil, nil
	}
	switch value.Type() {
	case platformTypeNumber:
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) > maxSafeJSInteger {
			return nil, fmt.Errorf("invalid nonce number")
		}
		return big.NewInt(int64(f)), nil
	case platformTypeString:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return nil, nil
		}
		parsed, ok := new(big.Int).SetString(raw, 0)
		if !ok {
			return nil, fmt.Errorf("invalid nonce %q", raw)
		}
		return parsed, nil
	default:
		return nil, fmt.Errorf("invalid nonce")
	}
}

// parseOptionalDuration 解析可选时长（数字按秒或Go标准时长字符串）
// 入参: value 平台参数值
// 返回: time.Duration 解析时长, error 格式错误
func parseOptionalDuration(value platformValue) (time.Duration, error) {
	if isNilValue(value) {
		return 0, nil
	}
	switch value.Type() {
	case platformTypeNumber:
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > float64(math.MaxInt64)/float64(time.Second) {
			return 0, fmt.Errorf("invalid duration")
		}
		ns := f * float64(time.Second)
		if ns >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("invalid duration")
		}
		return time.Duration(ns), nil
	case platformTypeString:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return 0, nil
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return d, nil
	default:
		return 0, fmt.Errorf("invalid duration")
	}
}

// parseExternalImportIndexes 解析跨格式外部导入的页码或文档索引，支持null/空串全部、零基数组或明确1基范围串
// 入参: value 平台参数值
// 返回: []int 零基索引切片（nil表示全部）, error 格式错误
func parseExternalImportIndexes(value platformValue) ([]int, error) {
	if isNilValue(value) {
		return nil, nil
	}
	if value.Type() == platformTypeString {
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return nil, nil
		}
		var indexes []int
		seen := make(map[int]bool)
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("invalid index range %q", raw)
			}
			if left, right, hasDash := strings.Cut(part, "-"); hasDash {
				start, err1 := strconv.Atoi(strings.TrimSpace(left))
				end, err2 := strconv.Atoi(strings.TrimSpace(right))
				if err1 != nil || err2 != nil || start <= 0 || end < start || end-start > 100000 {
					return nil, fmt.Errorf("invalid index range %q", raw)
				}
				for p := start; p <= end; p++ {
					if !seen[p-1] {
						seen[p-1] = true
						indexes = append(indexes, p-1)
					}
				}
				continue
			}
			num, err := strconv.Atoi(part)
			if err != nil || num <= 0 {
				return nil, fmt.Errorf("invalid index %q", part)
			}
			if !seen[num-1] {
				seen[num-1] = true
				indexes = append(indexes, num-1)
			}
		}
		return indexes, nil
	}
	if !isArrayValue(value) {
		return nil, fmt.Errorf("invalid index list")
	}
	n := value.Length()
	indexes := make([]int, n)
	for i := range n {
		item := value.Index(i)
		if item.Type() != platformTypeNumber {
			return nil, fmt.Errorf("invalid index item")
		}
		indexes[i] = item.Int()
	}
	return indexes, nil
}

// allSequentialPageIDs 检查全部页面ID是否严格等于从1开始的连续十进制序号
// 入参: pages 文档页面列表
// 返回: bool 是否严格连续1..N
func allSequentialPageIDs(pages []ofdgo.Page) bool {
	for i := range pages {
		if !matchesDecimalInt64(pages[i].ID, int64(i+1)) {
			return false
		}
	}
	return true
}

// compactPageIDEncoding 尝试将超大文档页面ID压缩为默认1..N或等差序列并提取少量例外索引
// 入参: pages 文档页面列表
// 返回: []int 例外页索引, *pageIDRange 非默认等差描述，默认1..N时为nil, bool 是否成功紧凑编码
func compactPageIDEncoding(pages []ofdgo.Page) ([]int, *pageIDRange, bool) {
	if len(pages) == 0 {
		return nil, nil, true
	}
	var exceptions []int
	seqMatched := true
	for i := range pages {
		if !matchesDecimalInt64(pages[i].ID, int64(i+1)) {
			if len(exceptions) >= largeDocMaxPageIDExceptions {
				seqMatched = false
				break
			}
			exceptions = append(exceptions, i)
		}
	}
	if seqMatched {
		return exceptions, nil, true
	}
	if len(pages) < 2 {
		return nil, nil, false
	}
	type candidate struct {
		start int64
		step  int64
	}
	var candidates []candidate
	sampleLimit := min(len(pages)-1, 8)
	lastIndex := int64(len(pages) - 1)
	for i := range sampleLimit {
		a, okA := parseStrictNonNegInt64(pages[i].ID)
		b, okB := parseStrictNonNegInt64(pages[i+1].ID)
		if !okA || !okB || b <= a || a > maxSafeJSInteger || b > maxSafeJSInteger {
			continue
		}
		step := b - a
		if int64(i) > 0 && step > a/int64(i) {
			continue
		}
		start := a - int64(i)*step
		if start < 0 || start > maxSafeJSInteger || step > (maxSafeJSInteger-start)/lastIndex {
			continue
		}
		dup := false
		for _, c := range candidates {
			if c.start == start && c.step == step {
				dup = true
				break
			}
		}
		if !dup {
			candidates = append(candidates, candidate{start: start, step: step})
		}
	}
	for _, cand := range candidates {
		var rangeExceptions []int
		matched := true
		for i := range pages {
			expected := cand.start + int64(i)*cand.step
			if !matchesDecimalInt64(pages[i].ID, expected) {
				if len(rangeExceptions) >= largeDocMaxPageIDExceptions {
					matched = false
					break
				}
				rangeExceptions = append(rangeExceptions, i)
			}
		}
		if matched {
			if cand.start == 1 && cand.step == 1 {
				return rangeExceptions, nil, true
			}
			return rangeExceptions, &pageIDRange{Start: cand.start, Step: cand.step}, true
		}
	}
	return nil, nil, false
}

// matchesDecimalInt64 零分配判断字符串是否与非负十进制整数的标准规范表示完全相等
// 入参: s 字符串, value 非负目标整数
// 返回: bool 是否完全相等
func matchesDecimalInt64(s string, value int64) bool {
	if value < 0 || len(s) == 0 {
		return false
	}
	if value == 0 {
		return s == "0"
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	var parsed int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return false
		}
		if parsed > (value-int64(c-'0'))/10 {
			return false
		}
		parsed = parsed*10 + int64(c-'0')
	}
	return parsed == value
}

// parseStrictNonNegInt64 解析无前导零的非负十进制整数字符串
// 入参: s 字符串
// 返回: int64 整数值, bool 是否为规范非负整数
func parseStrictNonNegInt64(s string) (int64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	if s == "0" {
		return 0, true
	}
	if s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	var parsed int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if parsed > (math.MaxInt64-int64(c-'0'))/10 {
			return 0, false
		}
		parsed = parsed*10 + int64(c-'0')
	}
	return parsed, true
}

// parseRenderObjectsMode 解析ofdgoRenderPage可选对象输出模式，编辑态开启skipText默认走轻量热区
// 入参: args 渲染参数列表, skipText 是否延迟文本提取
// 返回: string 对象模式("none"、"lite"或"full")
func parseRenderObjectsMode(args []platformValue, skipText bool) string {
	mode, _, _ := parseRenderPageExtras(args, skipText)
	return mode
}

// parseRenderPageExtras 解析ofdgoRenderPage可选对象模式、位图直出二进制帧开关及独立Transferable分块开关
// 入参: args 渲染参数列表, skipText 是否延迟文本提取
// 返回: string 对象模式("none"、"lite"或"full"), bool 是否启用位图直出帧, bool 是否分离独立Uint8Array块
func parseRenderPageExtras(args []platformValue, skipText bool) (string, bool, bool) {
	mode := "full"
	if skipText {
		mode = "lite"
	}
	rawBitmap := false
	detachedBlobs := false
	parseModeStr := func(raw string) {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "none", "skip":
			mode = "none"
		case "lite", "light":
			mode = "lite"
		case "full":
			mode = "full"
		}
	}
	if len(args) > 11 && !isNilValue(args[11]) {
		switch args[11].Type() {
		case platformTypeBoolean:
			if args[11].Bool() {
				mode = "lite"
			} else {
				mode = "none"
			}
		case platformTypeString:
			parseModeStr(args[11].String())
		case platformTypeObject:
			if om := args[11].Get("objectsMode"); !isNilValue(om) {
				if om.Type() == platformTypeBoolean {
					if om.Bool() {
						mode = "lite"
					} else {
						mode = "none"
					}
				} else if om.Type() == platformTypeString {
					parseModeStr(om.String())
				}
			}
			if rb := args[11].Get("rawBitmap"); rb.Type() == platformTypeBoolean {
				rawBitmap = rb.Bool()
			}
			if db := args[11].Get("detachedBlobs"); db.Type() == platformTypeBoolean {
				detachedBlobs = db.Bool()
			} else if sb := args[11].Get("splitBlobs"); sb.Type() == platformTypeBoolean {
				detachedBlobs = sb.Bool()
			}
		}
	}
	if len(args) > 12 && !isNilValue(args[12]) {
		switch args[12].Type() {
		case platformTypeBoolean:
			rawBitmap = args[12].Bool()
		case platformTypeObject:
			if rb := args[12].Get("rawBitmap"); rb.Type() == platformTypeBoolean {
				rawBitmap = rb.Bool()
			}
			if db := args[12].Get("detachedBlobs"); db.Type() == platformTypeBoolean {
				detachedBlobs = db.Bool()
			} else if sb := args[12].Get("splitBlobs"); sb.Type() == platformTypeBoolean {
				detachedBlobs = sb.Bool()
			}
		}
	}
	return mode, rawBitmap, detachedBlobs
}

// liteObjectCapabilities 为轻量拾取热区构造乐观基础编辑能力，精算能力在选中后按需加载
// 入参: kind 对象类型
// 返回: map[string]any 轻量能力映射
func liteObjectCapabilities(kind string) map[string]any {
	isText := kind == "TextObject"
	isImage := kind == "ImageObject"
	isComposite := kind == "CompositeObject"
	isSignature := kind == "Signature"
	return map[string]any{
		"update":       !isSignature,
		"paint":        !isSignature,
		"replaceFont":  isText,
		"reflow":       isText,
		"layoutKnown":  false,
		"transform":    true,
		"arrange":      true,
		"copy":         true,
		"delete":       true,
		"order":        !isSignature,
		"reason":       "",
		"reasonCode":   "",
		"replaceImage": isImage || isSignature,
		"cropImage":    isImage || isSignature,
		"fitImage":     isImage,
		"resetCrop":    false,
		"ungroup":      isComposite,
		"stretch":      !isText && !isImage && !isSignature,
		"children":     isComposite,
		"textContent":  isText,
		"rewriteText":  isText,
	}
}

// hitObjectAngle 从轻量拾取对象的CTM矩阵快速计算旋转角度
// 入参: hit 轻量拾取对象
// 返回: float64 旋转角度
func hitObjectAngle(hit ofdgo.PageHitObject) float64 {
	if !hit.HasCTM {
		return 0
	}
	vals := hit.CTM.Values()
	angle := math.Atan2(vals[1], vals[0]) * 180 / math.Pi
	if math.IsNaN(angle) || math.IsInf(angle, 0) {
		return 0
	}
	return angle
}

// mergeInvoiceModelChanges 将基本与明细层的实际改动合入已应用原始字段补丁的发票模型
// 入参: before 原发票, edited 基本与明细草稿, patched 已应用补丁的发票
// 返回: ofdgo.Invoice 合并后的发票模型
func mergeInvoiceModelChanges(before, edited, patched ofdgo.Invoice) ofdgo.Invoice {
	mergeParty := func(orig, next, dst *ofdgo.InvoiceParty) {
		if next.Name != orig.Name {
			dst.Name = next.Name
		}
		if next.TaxID != orig.TaxID {
			dst.TaxID = next.TaxID
		}
		if next.Address != orig.Address {
			dst.Address = next.Address
		}
		if next.Phone != orig.Phone {
			dst.Phone = next.Phone
		}
		if next.Bank != orig.Bank {
			dst.Bank = next.Bank
		}
		if next.Account != orig.Account {
			dst.Account = next.Account
		}
	}
	if edited.Number != before.Number {
		patched.Number = edited.Number
	}
	if edited.Code != before.Code {
		patched.Code = edited.Code
	}
	if edited.Date != before.Date {
		patched.Date = edited.Date
	}
	if edited.Currency != before.Currency {
		patched.Currency = edited.Currency
	}
	if edited.Status != before.Status {
		patched.Status = edited.Status
	}
	if edited.Amount != before.Amount {
		patched.Amount = edited.Amount
	}
	if edited.TaxAmount != before.TaxAmount {
		patched.TaxAmount = edited.TaxAmount
	}
	if edited.TotalAmount != before.TotalAmount {
		patched.TotalAmount = edited.TotalAmount
	}
	if edited.Remarks != before.Remarks {
		patched.Remarks = edited.Remarks
	}
	mergeParty(&before.Buyer, &edited.Buyer, &patched.Buyer)
	mergeParty(&before.Seller, &edited.Seller, &patched.Seller)
	if !equalInvoiceItems(edited.Items, before.Items) {
		if len(edited.Items) == len(before.Items) && len(patched.Items) == len(before.Items) {
			items := append([]ofdgo.InvoiceItem(nil), patched.Items...)
			for i := range items {
				orig, next := before.Items[i], edited.Items[i]
				if next.Name != orig.Name {
					items[i].Name = next.Name
				}
				if next.Specification != orig.Specification {
					items[i].Specification = next.Specification
				}
				if next.Unit != orig.Unit {
					items[i].Unit = next.Unit
				}
				if next.Quantity != orig.Quantity {
					items[i].Quantity = next.Quantity
				}
				if next.UnitPrice != orig.UnitPrice {
					items[i].UnitPrice = next.UnitPrice
				}
				if next.Amount != orig.Amount {
					items[i].Amount = next.Amount
				}
				if next.TaxRate != orig.TaxRate {
					items[i].TaxRate = next.TaxRate
				}
				if next.TaxAmount != orig.TaxAmount {
					items[i].TaxAmount = next.TaxAmount
				}
			}
			patched.Items = items
		} else {
			patched.Items = edited.Items
		}
	}
	return patched
}

// imageFormatMIME 返回图片格式扩展名对应的MIME类型
// 入参: format 图片格式名称
// 返回: string MIME类型
func imageFormatMIME(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "webp":
		return "image/webp"
	case "tif", "tiff":
		return "image/tiff"
	case "svg":
		return "image/svg+xml"
	case "jp2", "j2k", "jpc":
		return "image/jp2"
	case "jxl":
		return "image/jxl"
	case "jxr", "wdp", "hdp":
		return "image/jxr"
	default:
		return "application/octet-stream"
	}
}

// imageFormatExt 返回规范化的图片文件扩展名
// 入参: format 图片格式名称
// 返回: string 小写扩展名
func imageFormatExt(format string) string {
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	switch ext {
	case "":
		return "bin"
	case "jpeg":
		return "jpg"
	case "tiff":
		return "tif"
	default:
		return ext
	}
}

// browserNativeImageMIME 判断图片格式是否可由浏览器直接解码并返回其MIME类型
// 入参: format 图片格式名称
// 返回: string MIME类型, bool 是否浏览器原生支持
func browserNativeImageMIME(format string) (string, bool) {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "png":
		return "image/png", true
	case "jpg", "jpeg":
		return "image/jpeg", true
	case "gif":
		return "image/gif", true
	case "webp":
		return "image/webp", true
	default:
		return "", false
	}
}

// parseExportImagesArgs 解析图片导出参数，统一以末尾回调接收写出函数
// 入参: args 导出参数列表
// 返回: string 图片资源标识, platformValue 分块写出回调, int 零基页面索引, string 画布对象标识, error 参数错误
func parseExportImagesArgs(args []platformValue) (string, platformValue, int, string, error) {
	if len(args) < 2 {
		return "", platformValue{}, -1, "", fmt.Errorf("missing export image arguments")
	}
	id := strings.TrimSpace(optionalString(args[0]))
	writeFn := args[len(args)-1]
	if writeFn.Type() != platformTypeFunction {
		return "", platformValue{}, -1, "", fmt.Errorf("missing export image writer")
	}
	pageIndex := -1
	objectID := ""
	extra := args[1 : len(args)-1]
	if len(extra) > 0 && extra[0].Type() == platformTypeNumber {
		pageIndex = extra[0].Int()
	}
	if len(extra) > 1 {
		objectID = strings.TrimSpace(optionalString(extra[1]))
	}
	return id, writeFn, pageIndex, objectID, nil
}

// clampSliceWindow 计算无32位加法溢出的安全分页切片闭开区间
// 入参: total 总条数, offset 起始偏移, limit 最大返回条数（小于等于0表示不限）
// 返回: int 夹紧后的起始索引, int 夹紧后的结束索引
func clampSliceWindow(total, offset, limit int) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	start := min(max(offset, 0), total)
	end := total
	if limit > 0 && limit < end-start {
		end = start + limit
	}
	return start, end
}

// describeAppliedFonts 计算注入字体文件的唯一键、内容摘要与字体家族名称集合
// 入参: fonts 外部字体文件列表
// 返回: map[string]appliedFontEntry 字体键到摘要与家族名的映射
func describeAppliedFonts(fonts []ofdgo.FontFile) map[string]appliedFontEntry {
	if len(fonts) == 0 {
		return nil
	}
	out := make(map[string]appliedFontEntry, len(fonts))
	for _, font := range fonts {
		if len(font.Data) == 0 {
			continue
		}
		sum := sha256.Sum256(font.Data)
		key := strings.ToLower(strings.TrimSpace(font.Name))
		if key == "" {
			key = hex.EncodeToString(sum[:8])
		}
		out[key] = appliedFontEntry{
			digest:   sum,
			families: extractFontFileFamilies(font),
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// extractFontFileFamilies 从字体文件头与文件名提取去重后的字体家族名称列表
// 入参: font 外部字体文件
// 返回: []string 字体家族名称列表
func extractFontFileFamilies(font ofdgo.FontFile) []string {
	seen := make(map[string]struct{}, 4)
	var names []string
	add := func(raw string) {
		name := strings.TrimSpace(raw)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if faces, err := font.LocalizedFaces(3, 0x0804); err == nil && len(faces) > 0 {
		for _, face := range faces {
			add(face.Family)
			add(face.MenuFamily)
			add(face.FullName)
		}
	}
	if len(names) == 0 {
		base := strings.TrimSpace(path.Base(strings.ReplaceAll(font.Name, "\\", "/")))
		if ext := path.Ext(base); ext != "" {
			base = strings.TrimSuffix(base, ext)
		}
		add(base)
	}
	slices.Sort(names)
	return names
}

// diffAppliedFonts 比较新旧注入字体集合，返回是否有实质变更及受影响的去重排序字体家族列表
// 入参: prev 变更前注入字体映射, next 变更后注入字体映射
// 返回: []string 受影响的字体家族名称列表, bool 是否发生实质变更
func diffAppliedFonts(prev, next map[string]appliedFontEntry) ([]string, bool) {
	if len(prev) == len(next) {
		same := true
		for key, item := range next {
			old, ok := prev[key]
			if !ok || old.digest != item.digest {
				same = false
				break
			}
		}
		if same {
			return nil, false
		}
	}
	seen := make(map[string]struct{}, 8)
	var changed []string
	addList := func(items []string) {
		for _, name := range items {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			changed = append(changed, name)
		}
	}
	for key, item := range next {
		old, ok := prev[key]
		if !ok || old.digest != item.digest {
			addList(item.families)
			if ok {
				addList(old.families)
			}
		}
	}
	for key, old := range prev {
		if _, ok := next[key]; !ok {
			addList(old.families)
		}
	}
	slices.Sort(changed)
	return changed, true
}

// loadXLSX 线程安全读取缓存的XLSX基础检视元数据、工作表摘要与可选工作簿引用
// 返回: map[string]any 基础信息副本, []map[string]any 工作表列表, *ooxgo.Workbook 缓存工作簿指针
func (c *ooxInspectCache) loadXLSX() (map[string]any, []map[string]any, *ooxgo.Workbook) {
	if c == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.baseLoaded || c.xlsxSheets == nil {
		return nil, nil, nil
	}
	return maps.Clone(c.baseInfo), c.xlsxSheets, c.xlsxWorkbook
}

// storeXLSX 线程安全写入XLSX基础检视元数据、工作表列表与可选工作簿缓存
// 入参: baseInfo 基础元数据, sheets 工作表检视列表, wb 可选缓存工作簿指针
func (c *ooxInspectCache) storeXLSX(baseInfo map[string]any, sheets []map[string]any, wb *ooxgo.Workbook) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.baseLoaded = true
	c.baseInfo = maps.Clone(baseInfo)
	c.xlsxSheets = sheets
	if wb != nil {
		c.xlsxWorkbook = wb
	}
	c.mu.Unlock()
}

// loadDOCX 线程安全读取缓存的DOCX基础信息与修订批注检视副本
// 返回: map[string]any 基础信息副本, map[string]any DOCX检视数据副本
func (c *ooxInspectCache) loadDOCX() (map[string]any, map[string]any) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.baseLoaded || !c.docxLoaded {
		return nil, nil
	}
	return maps.Clone(c.baseInfo), maps.Clone(c.docxData)
}

// storeDOCX 线程安全写入DOCX基础信息与修订批注检视缓存
// 入参: baseInfo 基础元数据, docxData DOCX检视数据
func (c *ooxInspectCache) storeDOCX(baseInfo, docxData map[string]any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.baseLoaded = true
	c.baseInfo = maps.Clone(baseInfo)
	c.docxLoaded = true
	c.docxData = maps.Clone(docxData)
	c.mu.Unlock()
}

// loadPPTX 线程安全读取缓存的PPTX基础信息、汇总数据副本与逐页幻灯片检视列表
// 返回: map[string]any 基础信息副本, map[string]any PPTX汇总副本, []map[string]any 幻灯片检视列表
func (c *ooxInspectCache) loadPPTX() (map[string]any, map[string]any, []map[string]any) {
	if c == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.baseLoaded || !c.pptxLoaded {
		return nil, nil, nil
	}
	return maps.Clone(c.baseInfo), maps.Clone(c.pptxData), c.pptxSlides
}

// storePPTX 线程安全写入PPTX基础信息、汇总数据与逐页幻灯片检视缓存
// 入参: baseInfo 基础元数据, pptxData PPTX汇总数据, slides 幻灯片检视列表
func (c *ooxInspectCache) storePPTX(baseInfo, pptxData map[string]any, slides []map[string]any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.baseLoaded = true
	c.baseInfo = maps.Clone(baseInfo)
	c.pptxLoaded = true
	c.pptxData = maps.Clone(pptxData)
	c.pptxSlides = slides
	c.mu.Unlock()
}

// hasExternalRefs 判断会话是否存在尚未归还的外部只读快照引用
// 返回: bool 是否存在外部只读引用
func (s *session) hasExternalRefs() bool {
	if s == nil {
		return false
	}
	s.closeMu.Lock()
	refs := s.extraRefs
	s.closeMu.Unlock()
	return refs > 0
}

// retain 增加会话外部只读快照引用计数，防止后台长任务读取期间会话被提前关闭
// 返回: bool 是否成功获取有效引用
func (s *session) retain() bool {
	if s == nil {
		return false
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed || s.closePending {
		return false
	}
	s.extraRefs++
	return true
}

// release 归还会话外部只读快照引用计数，引用归零且已请求关闭时立即执行底层释放
// 返回: error 关闭错误
func (s *session) release() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.extraRefs > 0 {
		s.extraRefs--
	}
	shouldClose := s.closePending && s.extraRefs == 0 && !s.closed
	if shouldClose {
		s.closed = true
	}
	s.closeMu.Unlock()
	if shouldClose {
		return s.closeNow()
	}
	return nil
}

// close 关闭文档会话并在无外部快照引用时立即释放底层资源
// 返回: error 错误信息
func (s *session) close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closePending = true
	if s.extraRefs > 0 {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()
	return s.closeNow()
}

// closeNow 实际释放会话拥有的底层输入、缓存渲染器与临时编辑器
// 返回: error 错误信息
func (s *session) closeNow() error {
	if s == nil {
		return nil
	}
	reader := s.Reader
	mainRenderer := s.Renderer
	backendRenderers := s.backendRenderers
	input := s.input
	ownedEditor := s.ownedEditor
	fontScanWorker := s.fontScanWorker
	isRootSession := s.source == nil
	xlsxPagedPrint := s.xlsxPagedPrint
	s.Reader = nil
	s.Renderer = nil
	s.backendRenderers = nil
	s.ctx = nil
	s.source = nil
	s.input = nil
	s.sourceInput = nil
	s.sourceFormat = ""
	s.sourceFontNames = nil
	s.xlsxSheets = nil
	s.ooxInspectCache = nil
	s.xlsxPagedPrint = nil
	s.fontFS = nil
	s.sourceFontFS = nil
	s.backend = ""
	s.doc = nil
	s.pageCache = nil
	s.boxCache = nil
	s.pageCapCache = nil
	s.openActionCache = nil
	s.openTemplatesLoaded = false
	s.openTemplates = nil
	s.textCache = nil
	s.svgFontMu.Lock()
	s.svgFonts = nil
	s.svgFontOrder = nil
	s.svgFontBytes = 0
	s.svgFontMu.Unlock()
	s.fontScan = nil
	s.fontScanWorker = nil
	s.fontInfos = nil
	s.fontsRead = false
	s.signatures = nil
	s.signatureError = nil
	s.signaturesRead = false
	s.editing = false
	s.editor = nil
	s.ownedEditor = nil
	s.summaryChanges = nil
	s.editorObjCache = nil
	var err error
	for _, r := range backendRenderers {
		if r != nil && r != mainRenderer {
			_ = r.Close()
		}
	}
	if fontScanWorker != nil {
		err = fontScanWorker.close()
	}
	if isRootSession && xlsxPagedPrint != nil {
		err = errors.Join(err, xlsxPagedPrint.closePermanent())
	}
	if reader != nil {
		err = errors.Join(err, reader.Close())
	}
	if ownedEditor != nil {
		err = errors.Join(err, ownedEditor.Close())
	}
	if input != nil {
		err = errors.Join(err, input.Close())
	}
	return err
}

// document 创建指定文档的会话，保留编辑内容和字体配置，不复用页面缓存
// 不关闭原会话，输入文件的生命周期由原会话管理
// 入参: index 文档索引，从0开始
// 返回: *session 文档会话, error 错误信息
func (s *session) document(index int) (*session, error) {
	ctx := s.outputContext()
	var reader *ofdgo.Reader
	var err error
	if s.editor != nil && s.editing {
		if err = s.editor.SelectDocumentContext(ctx, index); err != nil {
			return nil, err
		}
		reader, err = s.editor.Reader(ctx)
	} else {
		base := s.Reader
		baseOwned := false
		if s.editor != nil {
			base, err = s.editor.Reader(ctx)
			if err != nil {
				return nil, err
			}
			baseOwned = true
		}
		reader, err = base.DocumentContext(ctx, index)
		if baseOwned {
			_ = base.Close()
		}
	}
	if err != nil {
		return nil, err
	}
	next, err := newSession(reader, openOptions{RenderAnnotations: s.Renderer.RenderAnnotations()})
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	ofdgo.WithRenderBackends(s.Renderer.Backends())(next.Renderer)
	next.backend = s.backend
	next.Renderer.SetCompatibility(s.Renderer.Compatibility())
	next.Renderer.SetTransparentBackground(s.Renderer.TransparentBackground())
	next.Renderer.SetSVGPathMerge(s.Renderer.SVGPathMerge())
	if dirs, _ := s.Renderer.FontSources(); len(dirs) > 0 {
		next.Renderer.SetFontDirs(dirs...)
	}
	next.fontFS = s.fontFS
	next.sourceFontFS = s.sourceFontFS
	next.appliedFonts = s.cloneAppliedFonts()
	if sources := next.fontSources(); len(sources) > 0 {
		next.Renderer.SetFontFS(sources...)
		if s.editor != nil && s.editing {
			s.editor.SetFontFS(sources...)
		}
	}
	if s.editor != nil && s.editing {
		s.editor.SetRenderBackends(next.Renderer.Backends())
		next.editing = true
	}
	next.editor = s.editor
	if len(s.importedSignatures) > 0 {
		next.importedSignatures = slices.Clone(s.importedSignatures)
	}
	if s.editor == nil {
		next.sourceInput = s.sourceInput
		next.sourceFormat = s.sourceFormat
		next.sourceFontNames = s.sourceFontNames
		next.sourceSkipHiddenSlides = s.sourceSkipHiddenSlides
		next.sourceOOXImport = cloneWebUIOOXImportOptions(s.sourceOOXImport)
		next.sourceEncryptedCert = s.sourceEncryptedCert
		next.sourceCertReencrypt = s.sourceCertReencrypt
		next.xlsxSheets = slices.Clone(s.xlsxSheets)
		next.ooxInspectCache = s.ooxInspectCache
	}
	next.editorEncryptionSet = s.editorEncryptionSet
	next.editSeq = s.editSeq
	next.bumpEditRevision()
	return next, nil
}

// documentVersion 创建版本阅读会话，保留未保存内容和字体配置，不修改默认版本
// 入参: id 版本标识，空字符串选择主入口
// 返回: *session 阅读会话, error 版本读取错误
func (s *session) documentVersion(id string) (*session, error) {
	ctx := s.outputContext()
	reader := s.Reader
	owned := false
	if s.editor != nil {
		var err error
		reader, err = s.editor.Reader(ctx)
		if err != nil {
			return nil, err
		}
		owned = true
		if reader.DocumentIndex() != s.Reader.DocumentIndex() {
			nextReader, err := reader.DocumentContext(ctx, s.Reader.DocumentIndex())
			_ = reader.Close()
			if err != nil {
				return nil, err
			}
			reader = nextReader
		}
	}
	versionReader, err := reader.DocumentVersionContext(ctx, id)
	if owned {
		_ = reader.Close()
	}
	if err != nil {
		return nil, err
	}
	next, err := newSession(versionReader, openOptions{RenderAnnotations: s.Renderer.RenderAnnotations()})
	if err != nil {
		_ = versionReader.Close()
		return nil, err
	}
	ofdgo.WithRenderBackends(s.Renderer.Backends())(next.Renderer)
	next.backend = s.backend
	next.Renderer.SetCompatibility(s.Renderer.Compatibility())
	next.Renderer.SetTransparentBackground(s.Renderer.TransparentBackground())
	next.Renderer.SetSVGPathMerge(s.Renderer.SVGPathMerge())
	if dirs, _ := s.Renderer.FontSources(); len(dirs) > 0 {
		next.Renderer.SetFontDirs(dirs...)
	}
	next.fontFS = s.fontFS
	next.sourceFontFS = s.sourceFontFS
	next.appliedFonts = s.cloneAppliedFonts()
	if sources := next.fontSources(); len(sources) > 0 {
		next.Renderer.SetFontFS(sources...)
	}
	if len(s.importedSignatures) > 0 {
		next.importedSignatures = slices.Clone(s.importedSignatures)
	}
	next.sourceEncryptedCert = s.sourceEncryptedCert
	next.sourceCertReencrypt = s.sourceCertReencrypt
	next.editorEncryptionSet = s.editorEncryptionSet
	next.editSeq = s.editSeq
	next.bumpEditRevision()
	return next, nil
}

// fontSources 汇总当前会话的用户字体文件系统与保留的源文档外置字体文件系统
// 返回: []fs.FS 非空字体文件系统列表
func (s *session) fontSources() []fs.FS {
	var sources []fs.FS
	if s == nil {
		return nil
	}
	if s.fontFS != nil {
		sources = append(sources, s.fontFS)
	}
	if s.sourceFontFS != nil {
		sources = append(sources, s.sourceFontFS)
	}
	return sources
}

// setBackend 将主会话渲染器同步到指定后端名称并记录当前选中后端
// 入参: name 目标后端名称
// 返回: bool 是否实际切换了渲染后端, error 后端名称无效错误
func (s *session) setBackend(name string) (bool, error) {
	if s == nil || name == "" {
		return false, nil
	}
	if s.backend == name {
		return false, nil
	}
	backends, err := ofdgo.NewRenderBackends(name)
	if err != nil {
		return false, err
	}
	changed := !sameRenderBackends(s.Renderer.Backends(), backends)
	if changed {
		ofdgo.WithRenderBackends(backends)(s.Renderer)
		s.bumpRenderEpoch()
		s.clearBackendRenderers()
		s.editorObjCache = newEditorObjectCache()
	}
	s.backend = name
	return changed, nil
}

// cloneAppliedFonts 复制当前会话已注入字体的摘要映射副本
// 返回: map[string]appliedFontEntry 注入字体映射副本
func (s *session) cloneAppliedFonts() map[string]appliedFontEntry {
	if s == nil {
		return nil
	}
	s.appliedFontMu.Lock()
	defer s.appliedFontMu.Unlock()
	if len(s.appliedFonts) == 0 {
		return nil
	}
	out := make(map[string]appliedFontEntry, len(s.appliedFonts))
	for k, v := range s.appliedFonts {
		out[k] = appliedFontEntry{digest: v.digest, families: slices.Clone(v.families)}
	}
	return out
}

// setFonts 更新字体配置并保留文档、页面和验签结果
// 入参: fonts 字体文件列表, extra 额外字体文件系统
// 返回: error 错误信息
func (s *session) setFonts(fonts []ofdgo.FontFile, extra ...fs.FS) error {
	_, _, err := s.setFontsDiff(fonts, extra...)
	return err
}

// setFontsDiff 按内容摘要增量更新字体配置，仅在实质变化时失效派生缓存并上报受影响的字体家族列表
// 入参: fonts 字体文件列表, extra 额外字体文件系统
// 返回: []string 新增或变更的字体家族名称列表, bool 是否发生实质变更, error 错误信息
func (s *session) setFontsDiff(fonts []ofdgo.FontFile, extra ...fs.FS) ([]string, bool, error) {
	nextApplied := describeAppliedFonts(fonts)
	s.appliedFontMu.Lock()
	prevApplied := s.appliedFonts
	s.appliedFontMu.Unlock()
	updatedFonts, changed := diffAppliedFonts(prevApplied, nextApplied)
	if !changed && len(extra) == 0 && (len(fonts) == 0) == (s.fontFS == nil) {
		return nil, false, nil
	}
	s.fontScanStateMu.Lock()
	prevDocFonts := slices.Clone(s.fontInfos)
	s.fontScanStateMu.Unlock()
	var sources []fs.FS
	if len(fonts) > 0 {
		fontFS := ofdgo.NewFontFS(fonts)
		if fontFS.Len() == 0 {
			return nil, false, fmt.Errorf("invalid font file")
		}
		sources = append(sources, fontFS)
		s.fontFS = fontFS
	} else {
		s.fontFS = nil
	}
	if s.sourceFontFS != nil {
		sources = append(sources, s.sourceFontFS)
	}
	for _, fsys := range extra {
		if fsys != nil && fsys != s.sourceFontFS {
			sources = append(sources, fsys)
		}
	}
	s.appliedFontMu.Lock()
	s.appliedFonts = nextApplied
	s.appliedFontMu.Unlock()
	s.fontGen++
	s.bumpRenderEpoch()
	s.Renderer.SetFontFS(sources...)
	s.clearBackendRenderers()
	s.editorObjCache = newEditorObjectCache()
	s.textCache.Clear()
	s.clearSVGFonts()
	s.resetFontInfo()
	if len(prevDocFonts) > 0 {
		if declared, err := s.Renderer.DeclaredFontInfos(); err == nil && len(declared) > 0 {
			prevByID := make(map[string]ofdgo.FontInfo, len(prevDocFonts))
			for _, f := range prevDocFonts {
				prevByID[f.ID] = f
			}
			seen := make(map[string]struct{}, len(updatedFonts)+len(declared))
			for _, name := range updatedFonts {
				seen[name] = struct{}{}
			}
			addName := func(raw string) {
				name := strings.TrimSpace(raw)
				if name == "" {
					return
				}
				if _, ok := seen[name]; ok {
					return
				}
				seen[name] = struct{}{}
				updatedFonts = append(updatedFonts, name)
			}
			for _, cur := range declared {
				if old, ok := prevByID[cur.ID]; ok && (old.Status != cur.Status || old.Matched != cur.Matched) {
					addName(cur.FamilyName)
					addName(cur.FontName)
					addName(cur.Matched)
					addName(old.Matched)
				}
			}
			slices.Sort(updatedFonts)
		}
	}
	return updatedFonts, true, nil
}

// pageText 获取指定页面文字，复用当前会话的文字索引并响应会话取消上下文
// 入参: index 页面索引
// 返回: *ofdgo.PageText 页面文字, error 错误信息
func (s *session) pageText(index int) (*ofdgo.PageText, error) {
	s.restoreCaches()
	text := s.cachedPageText(index)
	if text == nil {
		var err error
		text, err = s.readPageText(s.outputContext(), index)
		if err != nil {
			return nil, err
		}
		s.cachePageText(index, text)
	}
	return text, nil
}

// streamPageTextInto 优先复用已缓存页文本，否则调用核心零DOM流式纯文本提取写入目标缓冲
// 入参: ctx 取消上下文, index 页面索引, buf 目标文本缓冲
// 返回: error 提取或取消错误
func (s *session) streamPageTextInto(ctx context.Context, index int, buf *bytes.Buffer) error {
	buf.Reset()
	if cached := s.cachedPageText(index); cached != nil {
		_, err := cached.WriteTo(buf)
		return err
	}
	if s.Renderer == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	prevOnPageText := s.Renderer.OnPageText
	prevOnProgress := s.Renderer.OnExportProgress
	s.Renderer.OnPageText = nil
	s.Renderer.OnExportProgress = nil
	defer func() {
		s.Renderer.OnPageText = prevOnPageText
		s.Renderer.OnExportProgress = prevOnProgress
	}()
	return s.Renderer.RenderToMultiPageTextContext(ctx, buf, index)
}

// pageTextStringContext 在指定上下文中零DOM流式获取页面原文
// 入参: ctx 取消上下文, index 页面索引
// 返回: string 页面原文, error 错误信息
func (s *session) pageTextStringContext(ctx context.Context, index int) (string, error) {
	if cached := s.cachedPageText(index); cached != nil {
		return cached.String(), nil
	}
	var buf bytes.Buffer
	if err := s.streamPageTextInto(ctx, index, &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// searchPageContext 搜索页面文字并限制累计结果，零上限返回全部，取消时不返回部分结果
// 入参: ctx 取消上下文, index 页面索引, query 文字, limit 结果上限, options 搜索选项
// 返回: []ofdgo.TextMatch 匹配结果, error 取消或读取错误
func (s *session) searchPageContext(ctx context.Context, index int, query string, limit int, options ofdgo.SearchOptions) ([]ofdgo.TextMatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if query == "" {
		return nil, nil
	}
	var matches []ofdgo.TextMatch
	visit := func(match ofdgo.TextMatch) error {
		matches = append(matches, match)
		if limit > 0 && len(matches) >= limit {
			return io.EOF
		}
		return nil
	}
	text := s.cachedPageText(index)
	if text == nil && !s.hasCachedPage(index) {
		err := s.Renderer.SearchTextWithOptions(ctx, query, options, func(_ int, match ofdgo.TextMatch) error { return visit(match) }, index)
		if err != nil && err != io.EOF {
			return nil, err
		}
		return matches, nil
	}
	if text == nil {
		var err error
		text, err = s.readPageText(ctx, index)
		if err != nil {
			return nil, err
		}
		s.cachePageText(index, text)
	}
	cached, err := s.textCache.SearchEachWithOptions(ctx, index, query, options, visit)
	if !cached && err == nil {
		err = text.SearchEachWithOptions(ctx, query, options, visit)
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return matches, nil
}

// searchPageTextContext 使用本地已提取的页面文字执行搜索，优先复用会话文本索引且不因共享LRU淘汰漏搜
// 入参: ctx 取消上下文, index 页面索引, text 本地页面文字, query 查询文本, limit 结果上限, options 搜索选项
// 返回: []ofdgo.TextMatch 匹配结果, error 取消或搜索错误
func (s *session) searchPageTextContext(ctx context.Context, index int, text *ofdgo.PageText, query string, limit int, options ofdgo.SearchOptions) ([]ofdgo.TextMatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if query == "" || text == nil {
		return nil, nil
	}
	var matches []ofdgo.TextMatch
	visit := func(match ofdgo.TextMatch) error {
		matches = append(matches, match)
		if limit > 0 && len(matches) >= limit {
			return io.EOF
		}
		return nil
	}
	cached := false
	var err error
	if s.textCache != nil {
		cached, err = s.textCache.SearchEachWithOptions(ctx, index, query, options, visit)
	}
	if !cached && err == nil {
		err = text.SearchEachWithOptions(ctx, query, options, visit)
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return matches, nil
}

// Write 向底层写入器写入字节并累加字节计数
// 入参: p 待写入字节切片
// 返回: int 写入字节数, error 写入错误
func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += int64(n)
	return n, err
}

// Write 惰性打开授权目录文件并写入字节流
// 入参: p 待写入字节切片
// 返回: int 写入字节数, error 打开或写入错误
func (w *lazyDirFileWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.wc == nil {
		name, wc, err := w.dir.OpenWriter(w.relName)
		if err != nil {
			return 0, err
		}
		w.finalName = name
		w.wc = wc
	}
	n, err := w.wc.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 提交已写入的惰性文件，未写入过字节时不创建磁盘文件
// 返回: error 提交错误
func (w *lazyDirFileWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.wc == nil {
		return nil
	}
	wc := w.wc
	w.wc = nil
	return wc.Close()
}

// Abort 中止未提交的惰性文件并清理临时产物
// 返回: error 清理错误
func (w *lazyDirFileWriter) Abort() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.wc == nil {
		return nil
	}
	wc := w.wc
	w.wc = nil
	if aborter, ok := wc.(interface{ Abort() error }); ok {
		return aborter.Abort()
	}
	return wc.Close()
}

// bumpRenderEpoch 递增会话渲染代数以使跨Worker光栅缓存键与渲染状态立即失效
func (s *session) bumpRenderEpoch() {
	if s == nil {
		return
	}
	s.renderEpoch++
}

// bumpEditRevision 单调递增当前会话的轻量编辑版本号
// 返回: uint64 更新后的编辑版本号
func (s *session) bumpEditRevision() uint64 {
	if s == nil {
		return 0
	}
	target := s
	if s.source != nil {
		target = s.source
	}
	if target.editSeq != nil {
		next := target.editSeq.Add(1)
		target.editRevision.Store(next)
		return next
	}
	return target.editRevision.Add(1)
}

// currentEditRevision 线程安全地读取当前会话最新的轻量编辑版本号
// 返回: uint64 当前编辑版本号
func (s *session) currentEditRevision() uint64 {
	if s == nil {
		return 0
	}
	if s.source != nil {
		return s.source.editRevision.Load()
	}
	return s.editRevision.Load()
}

// clearBackendRenderers 关闭并清空会话按后端名持久复用的渲染器缓存，仅实际清理非空缓存时递增renderEpoch
func (s *session) clearBackendRenderers() {
	if s == nil || len(s.backendRenderers) == 0 {
		return
	}
	s.renderEpoch++
	for _, r := range s.backendRenderers {
		if r != nil && r != s.Renderer {
			_ = r.Close()
		}
	}
	s.backendRenderers = nil
}

// rendererForBackend 返回复用指定后端组合的渲染器指针，避免值拷贝并继承安全缓存
// 入参: name 后端名称
// 返回: *ofdgo.Renderer 渲染器指针, bool 是否切换了后端组合, error 错误信息
func (s *session) rendererForBackend(name string) (*ofdgo.Renderer, bool, error) {
	if name == "" {
		return s.Renderer, false, nil
	}
	if s.backendRenderers != nil {
		if cached := s.backendRenderers[name]; cached != nil {
			return cached, true, nil
		}
	}
	backends, err := ofdgo.NewRenderBackends(name)
	if err != nil {
		return nil, false, err
	}
	if sameRenderBackends(s.Renderer.Backends(), backends) {
		return s.Renderer, false, nil
	}
	dirs, sources := s.Renderer.FontSources()
	renderer := ofdgo.NewRenderer(
		s.Reader,
		ofdgo.WithDPI(s.Renderer.DPI()),
		ofdgo.WithAnnotations(s.Renderer.RenderAnnotations()),
		ofdgo.WithCompression(s.Renderer.Compression()),
		ofdgo.WithTransparentBackground(s.Renderer.TransparentBackground()),
		ofdgo.WithSVGPathMerge(s.Renderer.SVGPathMerge()),
		ofdgo.WithRenderBackends(backends),
		ofdgo.WithRenderCompatibility(s.Renderer.Compatibility()),
		ofdgo.WithFontDirs(dirs...),
		ofdgo.WithFontFS(sources...),
	)
	renderer.InheritCache(s.Renderer, true)
	if s.backendRenderers == nil {
		s.backendRenderers = make(map[string]*ofdgo.Renderer)
	}
	s.backendRenderers[name] = renderer
	return renderer, true, nil
}

// svgFontData 并发安全地获取缓存页面引用的字体数据并刷新LRU访问顺序
// 入参: name 字体资源标识
// 返回: []byte 字体数据, error 错误信息
func (s *session) svgFontData(name string) ([]byte, error) {
	s.svgFontMu.Lock()
	data, ok := s.svgFonts[name]
	if !ok {
		s.svgFontMu.Unlock()
		return nil, fmt.Errorf("svg font not found: %s", name)
	}
	s.touchSVGFont(name)
	s.svgFontMu.Unlock()
	return data, nil
}

// svgFontLookup 并发安全地查询已缓存的SVG字体字节并刷新LRU访问顺序
// 入参: name 字体资源标识
// 返回: []byte 字体数据，未命中返回nil
func (s *session) svgFontLookup(name string) []byte {
	s.svgFontMu.Lock()
	data, ok := s.svgFonts[name]
	if ok {
		s.touchSVGFont(name)
	}
	s.svgFontMu.Unlock()
	return data
}

// exportPage 导出单页，复用渲染器指针并在结束后恢复临时DPI
// 入参: index 页面索引, value 导出格式, dpi 图片DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流
// 返回: ofdgo.OutputFormat 导出格式, error 错误信息
func (s *session) exportPage(index int, value string, dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer) (ofdgo.OutputFormat, error) {
	format, _, err := s.exportPageWithMeta(index, value, dpi, opts, runtime, writer)
	return format, err
}

// isCertOnlyEncrypted 判断当前会话文档是否为无法导出为口令加密的纯证书加密状态（含原生SM2、编辑态纯SM2与外部纯证书Office）
// 返回: bool 是否为纯证书加密
func (s *session) isCertOnlyEncrypted() bool {
	if s == nil {
		return false
	}
	info := s.encryptionInfo()
	if !info.Encrypted {
		return false
	}
	if info.SourceCertOnly {
		return true
	}
	methods := info.Methods
	if len(methods) == 0 && info.Method != "" {
		methods = []string{info.Method}
	}
	return len(methods) > 0 && !slices.Contains(methods, "1.1.1")
}

// checkExportEncryption 校验目标导出格式的加密支持与纯证书加密保留策略，拦截静默输出明文
// 入参: format 目标输出格式, opts 导出选项
// 返回: error 策略拒绝错误
func (s *session) checkExportEncryption(format ofdgo.OutputFormat, opts exportOptions) error {
	if len(opts.outputPassword) > 0 && !formatSupportsPasswordEncryption(format.Value) {
		return fmt.Errorf("output format %s does not support encryption", format.Label)
	}
	if s == nil || !opts.keepPassword || len(opts.outputPassword) > 0 {
		return nil
	}
	info := s.encryptionInfo()
	if !info.Encrypted {
		return nil
	}
	if !formatSupportsPasswordEncryption(format.Value) {
		if info.SourceCertOnly {
			return fmt.Errorf("cannot preserve Office X.509 certificate encryption when exporting to %s", format.Label)
		}
		return fmt.Errorf("cannot preserve encryption when exporting to %s", format.Label)
	}
	if s.isCertOnlyEncrypted() {
		if info.SourceCertOnly && isOOXFormat(s.sourceFormat) && isOOXFormat(format.Value) {
			return nil
		}
		if info.SourceCertOnly {
			return fmt.Errorf("cannot preserve Office X.509 certificate encryption when exporting to %s", format.Label)
		}
		return fmt.Errorf("cannot preserve certificate encryption when exporting to %s", format.Label)
	}
	if format.Value == ofdgo.FormatOFD {
		return nil
	}
	if format.Value == ofdgo.FormatPDF && s.sourceInput != nil && s.sourceFormat == ofdgo.FormatPDF && s.editor == nil && !s.editing {
		return nil
	}
	return fmt.Errorf("cannot preserve encryption without a password when exporting to %s", format.Label)
}

// exportPageWithMeta 导出单页并在启用maxBytes时一步按预算直出合规PNG/JPEG字节与输出尺寸元数据
// 入参: index 页面索引, value 导出格式, dpi 图片DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流
// 返回: ofdgo.OutputFormat 实际输出格式, *imageBudgetResult 可选字节预算输出元数据, error 错误信息
func (s *session) exportPageWithMeta(index int, value string, dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer) (ofdgo.OutputFormat, *imageBudgetResult, error) {
	format, ok := exportFormat(value)
	if !ok {
		return ofdgo.OutputFormat{}, nil, fmt.Errorf("unsupported export format %s", value)
	}
	if opts.contentMode != ofdgo.ContentModeVector && format.Value != ofdgo.FormatPDF && format.Value != ofdgo.FormatXPS && format.Value != ofdgo.FormatOXPS {
		return ofdgo.OutputFormat{}, nil, fmt.Errorf("content mode requires OFD, PDF, XPS or OXPS output")
	}
	if err := s.checkExportEncryption(format, opts); err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	if format.Value == ofdgo.FormatHTML {
		return format, nil, s.exportHTML(opts, runtime, writer, true, index)
	}
	if isOOXFormat(format.Value) {
		return format, nil, s.exportOOX(format.Value, opts, runtime, writer, index)
	}
	if err := s.validateOOXImportForExport(opts); err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	if s.canConvertOOXSource() && s.ooxImportOptionsChanged(opts) {
		return s.exportOOXSource(format, dpi, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, true, index)
	}
	page, err := s.pageContent(index)
	if err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	renderer := s.Renderer
	targetDPI := dpi
	if format.Value == "png" || format.Value == "jpg" {
		if targetDPI <= 0 {
			targetDPI = renderer.DPI()
		}
		if opts.maxSide > 0 {
			if box, boxErr := s.pageBox(index, page); boxErr == nil {
				maxSideMM := max(box.W, box.H)
				if maxSideMM > 0 {
					curMaxPx := int(math.Max(1, math.Floor(maxSideMM*(targetDPI/25.4)+0.5)))
					if curMaxPx > opts.maxSide {
						capped := (float64(opts.maxSide) - 0.5) * 25.4 / maxSideMM
						if opts.maxSide == 1 || capped <= 0 {
							capped = float64(opts.maxSide) * 25.4 / maxSideMM
						}
						for capped > 0 && int(math.Max(1, math.Floor(maxSideMM*(capped/25.4)+0.5))) > opts.maxSide {
							capped = math.Nextafter(capped, 0)
						}
						if capped > 0 {
							targetDPI = capped
						}
					}
				}
			}
		}
	}
	if opts.contentMode != ofdgo.ContentModeVector && (format.Value == "pdf" || format.Value == "xps" || format.Value == "oxps") && targetDPI <= 0 {
		targetDPI = 300
	}
	if targetDPI > 0 && (format.Value == "png" || format.Value == "jpg" || (opts.contentMode != ofdgo.ContentModeVector && (format.Value == "pdf" || format.Value == "xps" || format.Value == "oxps"))) && targetDPI != renderer.DPI() {
		prevDPI := renderer.DPI()
		if err := renderer.SetDPI(targetDPI); err != nil {
			return ofdgo.OutputFormat{}, nil, err
		}
		defer func() { _ = renderer.SetDPI(prevDPI) }()
	}
	if format.Value == "pdf" && len(opts.outputPassword) > 0 {
		renderer.SetOutputPassword(opts.outputPassword)
		defer renderer.SetOutputPassword(nil)
	}
	if opts.maxBytes > 0 && (format.Value == "png" || format.Value == "jpg") {
		ctx := s.outputContext()
		img, imgErr := renderer.RenderToImageContext(ctx, page)
		if imgErr != nil {
			return ofdgo.OutputFormat{}, nil, imgErr
		}
		quality := opts.jpegQuality
		if quality <= 0 {
			quality = 85
		}
		res, encErr := encodeImageWithinBudget(ctx, img, format.Value, quality, opts.minQuality, opts.maxBytes, opts.allowJpegFallback)
		if encErr != nil {
			return ofdgo.OutputFormat{}, nil, encErr
		}
		if _, writeErr := writer.Write(res.Data); writeErr != nil {
			return ofdgo.OutputFormat{}, nil, writeErr
		}
		format.MIME = res.MIME
		format.Label = res.Label
		return format, &res, nil
	}
	if format.Value == "jpg" && opts.jpegQuality > 0 {
		return format, nil, renderer.RenderToJPEGContext(s.outputContext(), page, writer, &jpeg.Options{Quality: opts.jpegQuality})
	}
	return format, nil, renderer.RenderToContext(s.outputContext(), page, writer, format.Value)
}

// exportDocument 导出文档为PDF、TXT、逐页打包ZIP、XPS、OXPS、DOCX、XLSX或PPTX，复用渲染器指针并恢复临时参数
// 入参: value 导出格式, dpi 图片DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: ofdgo.OutputFormat 导出格式, error 错误信息
func (s *session) exportDocument(value string, dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) (ofdgo.OutputFormat, error) {
	format, ok := exportFormat(value)
	if !ok {
		return ofdgo.OutputFormat{}, fmt.Errorf("unsupported export format %s", value)
	}
	if opts.contentMode != ofdgo.ContentModeVector && format.Value != ofdgo.FormatPDF && format.Value != ofdgo.FormatXPS && format.Value != ofdgo.FormatOXPS {
		return ofdgo.OutputFormat{}, fmt.Errorf("content mode requires OFD, PDF, XPS or OXPS output")
	}
	if err := s.checkExportEncryption(format, opts); err != nil {
		return ofdgo.OutputFormat{}, err
	}
	if format.Value == "pdf" {
		return format, s.exportPDF(dpi, opts, runtime, writer, indices...)
	}
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return ofdgo.OutputFormat{}, fmt.Errorf("ofd document is not opened")
	}
	if format.Value == "txt" {
		if err := s.validateOOXImportForExport(opts); err != nil {
			return ofdgo.OutputFormat{}, err
		}
		if s.canConvertOOXSource() && s.ooxImportOptionsChanged(opts) {
			outFmt, _, err := s.exportOOXSource(format, 0, opts, ofdgo.OOXExportOptions{}, ofdgo.CompressionOptions{}, runtime, writer, false, indices...)
			return outFmt, err
		}
		return format, s.Renderer.RenderToMultiPageTextContext(s.outputContext(), writer, indices...)
	}
	if format.Value == "xps" || format.Value == "oxps" {
		return format, s.exportXPS(format.Value, dpi, opts, runtime, writer, indices...)
	}
	if format.Value == ofdgo.FormatHTML {
		return format, s.exportHTML(opts, runtime, writer, false, indices...)
	}
	if isOOXFormat(format.Value) {
		return format, s.exportOOX(format.Value, opts, runtime, writer, indices...)
	}
	if err := s.validateOOXImportForExport(opts); err != nil {
		return ofdgo.OutputFormat{}, err
	}
	if s.canConvertOOXSource() && s.ooxImportOptionsChanged(opts) {
		outFmt, _, err := s.exportOOXSource(format, dpi, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, false, indices...)
		return outFmt, err
	}
	renderer := s.Renderer
	if dpi > 0 && (format.Value == "png" || format.Value == "jpg") && dpi != renderer.DPI() {
		prevDPI := renderer.DPI()
		if err := renderer.SetDPI(dpi); err != nil {
			return ofdgo.OutputFormat{}, err
		}
		defer func() { _ = renderer.SetDPI(prevDPI) }()
	}
	if format.Value == "jpg" && opts.jpegQuality > 0 {
		prevComp := renderer.Compression()
		comp := prevComp
		if comp.Mode != ofdgo.CompressionLossy {
			comp = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossy, Quality: opts.jpegQuality}
		} else {
			comp.Quality = opts.jpegQuality
		}
		renderer.SetCompression(comp)
		defer renderer.SetCompression(prevComp)
	}
	err := renderer.RenderToZIPContext(s.outputContext(), writer, format.Value, indices...)
	return ofdgo.OutputFormat{Value: "zip", Label: "ZIP", Extension: "zip", MIME: "application/zip"}, err
}

// resolveExportOOXSourceOptions 合并会话打开时与单次导出显式传入的Office源导入选项
// 入参: opts 扩展导出选项
// 返回: bool 是否跳过隐藏幻灯片, ofdgo.OOXImportOptions 合并后的Office导入选项
func (s *session) resolveExportOOXSourceOptions(opts exportOptions) (bool, ofdgo.OOXImportOptions) {
	skipHidden := s.sourceSkipHiddenSlides
	if opts.hasSkipHiddenSlides {
		skipHidden = opts.skipHiddenSlides
	}
	if opts.hasOOXImport {
		return skipHidden, cloneWebUIOOXImportOptions(opts.ooxImport)
	}
	return skipHidden, cloneWebUIOOXImportOptions(s.sourceOOXImport)
}

// canConvertOOXSource 判断当前会话是否持有未编辑的原始Office输入源可用于重导
// 返回: bool 是否支持Office源直连重导
func (s *session) canConvertOOXSource() bool {
	return s != nil && s.sourceInput != nil && isOOXFormat(s.sourceFormat) && s.editor == nil && !s.editing
}

// ooxImportOptionsChanged 判断单次导出请求的Office导入选项是否与当前已加载会话不一致
// 入参: opts 扩展导出选项
// 返回: bool 是否存在需重导生效的导入选项变化
func (s *session) ooxImportOptionsChanged(opts exportOptions) bool {
	if s == nil || !isOOXFormat(s.sourceFormat) {
		return false
	}
	skipHidden, ooxImport := s.resolveExportOOXSourceOptions(opts)
	switch s.sourceFormat {
	case ofdgo.FormatDOCX:
		curMode, _ := ooxgo.NormalizeRevisionMode(ooxImport.RevisionMode)
		srcMode, _ := ooxgo.NormalizeRevisionMode(s.sourceOOXImport.RevisionMode)
		if curMode != srcMode {
			return true
		}
		if (ooxImport.ShowComments == nil) != (s.sourceOOXImport.ShowComments == nil) {
			return true
		}
		if ooxImport.ShowComments != nil && *ooxImport.ShowComments != *s.sourceOOXImport.ShowComments {
			return true
		}
		return false
	case ofdgo.FormatPPTX:
		return skipHidden != s.sourceSkipHiddenSlides || ooxImport.IncludeNotesSlides != s.sourceOOXImport.IncludeNotesSlides
	case ofdgo.FormatXLSX:
		if ooxImport.ExcelFitToWidth != s.sourceOOXImport.ExcelFitToWidth || ooxImport.ExcelAutoLandscape != s.sourceOOXImport.ExcelAutoLandscape || ooxImport.ExcelEvaluateAutoFilter != s.sourceOOXImport.ExcelEvaluateAutoFilter || ooxImport.ExcelEvaluateFormulasOnOpen != s.sourceOOXImport.ExcelEvaluateFormulasOnOpen || ooxImport.ExcelSheetLayout != s.sourceOOXImport.ExcelSheetLayout {
			return true
		}
		if strings.TrimSpace(ooxImport.SourceFileName) != strings.TrimSpace(s.sourceOOXImport.SourceFileName) {
			return true
		}
		if (ooxImport.ExcelShowGridLines == nil) != (s.sourceOOXImport.ExcelShowGridLines == nil) {
			return true
		}
		if ooxImport.ExcelShowGridLines != nil && *ooxImport.ExcelShowGridLines != *s.sourceOOXImport.ExcelShowGridLines {
			return true
		}
		return !slices.Equal(ooxImport.SheetFilter, s.sourceOOXImport.SheetFilter)
	default:
		return false
	}
}

// ooxImportMayRepaginate 判断单次导出请求的Office导入选项变化是否可能改变重排后的总页数或页序
// 入参: opts 扩展导出选项
// 返回: bool 是否可能重排分页
func (s *session) ooxImportMayRepaginate(opts exportOptions) bool {
	if s == nil || !isOOXFormat(s.sourceFormat) {
		return false
	}
	skipHidden, ooxImport := s.resolveExportOOXSourceOptions(opts)
	switch s.sourceFormat {
	case ofdgo.FormatDOCX:
		return s.ooxImportOptionsChanged(opts)
	case ofdgo.FormatPPTX:
		return skipHidden != s.sourceSkipHiddenSlides || ooxImport.IncludeNotesSlides != s.sourceOOXImport.IncludeNotesSlides
	case ofdgo.FormatXLSX:
		return ooxImport.ExcelFitToWidth != s.sourceOOXImport.ExcelFitToWidth || ooxImport.ExcelAutoLandscape != s.sourceOOXImport.ExcelAutoLandscape || ooxImport.ExcelEvaluateAutoFilter != s.sourceOOXImport.ExcelEvaluateAutoFilter || ooxImport.ExcelEvaluateFormulasOnOpen != s.sourceOOXImport.ExcelEvaluateFormulasOnOpen || ooxImport.ExcelSheetLayout != s.sourceOOXImport.ExcelSheetLayout || !slices.Equal(ooxImport.SheetFilter, s.sourceOOXImport.SheetFilter)
	default:
		return false
	}
}

// validateOOXImportForExport 校验需要重导的Office导入选项在当前会话状态下是否可执行，杜绝静默忽略
// 入参: opts 扩展导出选项
// 返回: error 无法应用导入选项时的明确错误
func (s *session) validateOOXImportForExport(opts exportOptions) error {
	if s == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	if (s.editing || s.editor != nil) && (opts.hasSkipHiddenSlides || opts.hasOOXImport) {
		return fmt.Errorf("编辑模式下无法应用Office导入选项")
	}
	if s.sourceFormat != ofdgo.FormatDOCX && opts.hasOOXImport && (strings.TrimSpace(opts.ooxImport.RevisionMode) != "" || opts.ooxImport.ShowComments != nil) {
		return fmt.Errorf("DOCX导入选项仅适用于未编辑的DOCX源文档")
	}
	if s.sourceFormat != ofdgo.FormatPPTX && ((opts.hasSkipHiddenSlides && opts.skipHiddenSlides) || (opts.hasOOXImport && opts.ooxImport.IncludeNotesSlides)) {
		return fmt.Errorf("PPTX导入选项仅适用于未编辑的PPTX源文档")
	}
	if s.sourceFormat != ofdgo.FormatXLSX && opts.hasOOXImport && (opts.ooxImport.ExcelFitToWidth > 0 || opts.ooxImport.ExcelAutoLandscape || opts.ooxImport.ExcelShowGridLines != nil || opts.ooxImport.ExcelEvaluateAutoFilter || opts.ooxImport.ExcelEvaluateFormulasOnOpen || opts.ooxImport.ExcelSheetLayout != ofdgo.OOXSheetLayoutAuto || len(opts.ooxImport.SheetFilter) > 0) {
		return fmt.Errorf("XLSX导入选项仅适用于未编辑的XLSX源文档")
	}
	if s.ooxImportOptionsChanged(opts) && !s.canConvertOOXSource() {
		return fmt.Errorf("缺少原始未编辑源文档，无法应用变更后的Office导入选项")
	}
	return nil
}

// resolveRepaginatedIndices 根据重排后的真实总页数安全校验或重映射旧视图零基索引
// 入参: ctx 取消上下文, opts 扩展导出选项, newTotal 重排后总页数, singlePage 是否单页导出, indices 旧视图零基页码
// 返回: []int 目标零基页码列表, bool 是否按全页导出, error 越界或过滤为空错误
func (s *session) resolveRepaginatedIndices(ctx context.Context, opts exportOptions, newTotal int, singlePage bool, indices []int) ([]int, bool, error) {
	if len(indices) == 0 {
		return nil, true, nil
	}
	if newTotal <= 0 {
		return nil, false, fmt.Errorf("Office document contains no pages after applying import options")
	}
	oldTotal := 0
	if s != nil && s.doc != nil {
		oldTotal = len(s.doc.Pages.Page)
	}
	skipHidden, ooxImport := s.resolveExportOOXSourceOptions(opts)
	if !singlePage && s.ooxImportMayRepaginate(opts) && isAllPagesSelection(indices, oldTotal) {
		return nil, true, nil
	}
	if s.sourceFormat == ofdgo.FormatPPTX && (skipHidden != s.sourceSkipHiddenSlides || ooxImport.IncludeNotesSlides != s.sourceOOXImport.IncludeNotesSlides) {
		mapped, err := remapPPTXPageIndices(ctx, s.sourceInput, opts.sourcePassword, opts.sourceDecrypter, s.sourceSkipHiddenSlides, s.sourceOOXImport.IncludeNotesSlides, skipHidden, ooxImport.IncludeNotesSlides, oldTotal, newTotal, indices, singlePage)
		if err != nil {
			return nil, false, err
		}
		return mapped, false, nil
	}
	for _, idx := range indices {
		if idx < 0 || idx >= newTotal {
			return nil, false, fmt.Errorf("page index %d out of range after applying Office import options (total %d)", idx+1, newTotal)
		}
	}
	return slices.Clone(indices), false, nil
}

// exportOOXSource 按最新Office导入选项重导未编辑外部Office源并安全处理重排后页码与全格式输出
// 入参: format 目标格式, dpi 图片DPI, opts 扩展导出选项, ooxExport Office导出选项, compression 压缩选项, runtime 共享运行时, writer 输出流, singlePage 是否单页导出, indices 旧视图零基索引
// 返回: ofdgo.OutputFormat 实际输出格式, *imageBudgetResult 可选单页预算元数据, error 错误信息
func (s *session) exportOOXSource(format ofdgo.OutputFormat, dpi float64, opts exportOptions, ooxExport ofdgo.OOXExportOptions, compression ofdgo.CompressionOptions, runtime *ofdgo.Runtime, writer io.Writer, singlePage bool, indices ...int) (ofdgo.OutputFormat, *imageBudgetResult, error) {
	ctx := s.outputContext()
	if err := ctx.Err(); err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	skipHidden, ooxImport := s.resolveExportOOXSourceOptions(opts)
	effectiveOpts := opts
	if format.Value == ofdgo.FormatHTML && s.Renderer.RenderAnnotations() && s.sourceFormat == ofdgo.FormatPPTX && ooxImport.IncludeNotesSlides {
		wantsNotes := effectiveOpts.htmlOpts.IncludeNotes || (opts.hasOOXImport && opts.ooxImport.IncludeNotesSlides)
		if wantsNotes {
			isSlidesHTML := effectiveOpts.htmlOpts.Mode == ofdgo.HTMLModeSlides || (effectiveOpts.htmlOpts.Mode == ofdgo.HTMLModeAuto && pptxSourceHasSlidesEffects(ctx, s.sourceInput, effectiveOpts.sourcePassword, effectiveOpts.sourceDecrypter, s.sourceSkipHiddenSlides, s.sourceOOXImport.IncludeNotesSlides, skipHidden, indices))
			if isSlidesHTML {
				effectiveOpts.htmlOpts.IncludeNotes = true
				ooxImport.IncludeNotesSlides = false
				effectiveOpts.hasOOXImport = true
				effectiveOpts.ooxImport = ooxImport
			}
		}
	}
	needImporter := singlePage || format.Value == ofdgo.FormatOFD || (len(indices) > 0 && (s.ooxImportMayRepaginate(effectiveOpts) || ooxImport.IncludeNotesSlides)) || !s.Renderer.RenderAnnotations()
	if !needImporter {
		err := s.exportSourceViaConvert(format.Value, dpi, effectiveOpts, ooxExport, compression, runtime, writer, indices...)
		if format.Value == "png" || format.Value == "jpg" || format.Value == "svg" {
			return ofdgo.OutputFormat{Value: "zip", Label: "ZIP", Extension: "zip", MIME: "application/zip"}, nil, err
		}
		return format, nil, err
	}
	dirs, sources := s.Renderer.FontSources()
	rendererOpts := make([]ofdgo.RendererOption, 0, 8)
	if len(dirs) > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
	}
	if len(sources) > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
	}
	rendererOpts = append(rendererOpts,
		ofdgo.WithRenderCompatibility(s.Renderer.Compatibility()),
		ofdgo.WithAnnotations(s.Renderer.RenderAnnotations()),
		ofdgo.WithTransparentBackground(s.Renderer.TransparentBackground()),
	)
	backends := s.Renderer.Backends()
	rendererOpts = append(rendererOpts, ofdgo.WithRenderBackends(backends))
	var srcPwd []byte
	if len(effectiveOpts.sourcePassword) > 0 {
		srcPwd = slices.Clone(effectiveOpts.sourcePassword)
		defer clear(srcPwd)
	}
	importComp := compression
	if format.Value == ofdgo.FormatTXT {
		importComp = ofdgo.CompressionOptions{}
	}
	importOpts := ofdgo.ImportOptions{
		Runtime:           runtime,
		InputFormat:       s.sourceFormat,
		Password:          srcPwd,
		PasswordUTF8:      true,
		SkipHiddenSlides:  skipHidden,
		FallbackRasterDPI: effectiveOpts.fallbackRasterDPI,
		Compression:       importComp,
		OOXImport:         ooxImport,
		RendererOptions:   rendererOpts,
	}
	if effectiveOpts.sourceDecrypter != nil || len(srcPwd) > 0 {
		importOpts.Credentials = &ofdgo.Credentials{Password: srcPwd, Decrypter: effectiveOpts.sourceDecrypter}
	}
	imp, err := ofdgo.NewImporter(ctx, s.sourceInput, importOpts)
	if err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	defer imp.Close()
	targetIndices, allPages, err := s.resolveRepaginatedIndices(ctx, effectiveOpts, imp.PageCount(), singlePage, indices)
	if err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	if singlePage && len(targetIndices) != 1 {
		return ofdgo.OutputFormat{}, nil, fmt.Errorf("selected page is unavailable after applying Office import options")
	}
	if format.Value == ofdgo.FormatHTML && s.Renderer.RenderAnnotations() {
		if allPages {
			return format, nil, s.exportSourceViaConvert(ofdgo.FormatHTML, 0, effectiveOpts, ooxExport, compression, runtime, writer)
		}
		return format, nil, s.exportSourceViaConvert(ofdgo.FormatHTML, 0, effectiveOpts, ooxExport, compression, runtime, writer, targetIndices...)
	}
	if format.Value == ofdgo.FormatOFD {
		ed, _, finishErr := imp.Finish(ctx)
		if finishErr != nil {
			return ofdgo.OutputFormat{}, nil, finishErr
		}
		defer ed.Close()
		var outPwd []byte
		if len(opts.outputPassword) > 0 {
			outPwd = slices.Clone(opts.outputPassword)
		} else if opts.keepPassword && len(srcPwd) > 0 {
			outPwd = slices.Clone(srcPwd)
		}
		defer clear(outPwd)
		if opts.contentMode != ofdgo.ContentModeVector {
			edReader, rErr := ed.Reader(ctx)
			if rErr != nil {
				return ofdgo.OutputFormat{}, nil, rErr
			}
			defer edReader.Close()
			outR := ofdgo.NewRenderer(edReader, rendererOpts...)
			defer outR.Close()
			if dpi > 0 {
				if err := outR.SetDPI(dpi); err != nil {
					return ofdgo.OutputFormat{}, nil, err
				}
			}
			outR.SetCompression(compression)
			outR.SetContentMode(opts.contentMode)
			if len(outPwd) > 0 {
				outR.SetOutputPassword(outPwd)
				defer outR.SetOutputPassword(nil)
			}
			outR.OnExportProgress = s.Renderer.OnExportProgress
			if allPages {
				err = outR.RenderToMultiPageOFDContext(ctx, writer)
			} else {
				err = outR.RenderToMultiPageOFDContext(ctx, writer, targetIndices...)
			}
			return format, nil, err
		}
		if len(outPwd) > 0 {
			if encErr := ed.SetEncryption(&ofdgo.EncryptionOptions{Password: outPwd}); encErr != nil {
				return ofdgo.OutputFormat{}, nil, encErr
			}
		}
		writeOpts := ofdgo.WriteOptions{Compression: compression}
		if allPages {
			_, err = ed.WriteToWithOptions(ctx, writer, writeOpts)
		} else {
			_, err = ed.WritePagesTo(ctx, writer, targetIndices, writeOpts)
		}
		return format, nil, err
	}
	var reader *ofdgo.Reader
	if allPages {
		ed, _, finishErr := imp.Finish(ctx)
		if finishErr != nil {
			return ofdgo.OutputFormat{}, nil, finishErr
		}
		defer ed.Close()
		reader, err = ed.Reader(ctx)
	} else if len(targetIndices) == 1 {
		reader, err = imp.Reader(ctx, targetIndices[0])
	} else {
		reader, err = imp.Reader(ctx, -1)
		if err == nil {
			err = imp.SyncReaderPages(ctx, reader, targetIndices)
			if err != nil {
				_ = reader.Close()
				reader = nil
			}
		}
	}
	if err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	tempSess, err := newSession(reader, openOptions{RenderAnnotations: s.Renderer.RenderAnnotations()})
	if err != nil {
		return ofdgo.OutputFormat{}, nil, err
	}
	defer tempSess.close()
	tempSess.ctx = ctx
	tempSess.sourceFormat = s.sourceFormat
	tempSess.sourceEncryptedCert = s.sourceEncryptedCert
	tempSess.sourceCertReencrypt = s.sourceCertReencrypt
	tempSess.editorEncryptionSet = s.editorEncryptionSet
	if len(dirs) > 0 {
		tempSess.Renderer.SetFontDirs(dirs...)
	}
	if len(sources) > 0 {
		tempSess.Renderer.SetFontFS(sources...)
	}
	ofdgo.WithRenderBackends(backends)(tempSess.Renderer)
	tempSess.Renderer.SetCompatibility(s.Renderer.Compatibility())
	tempSess.Renderer.SetTransparentBackground(s.Renderer.TransparentBackground())
	tempSess.Renderer.SetSVGPathMerge(s.Renderer.SVGPathMerge())
	tempSess.Renderer.SetCompression(compression)
	if opts.contentMode != ofdgo.ContentModeVector {
		tempSess.Renderer.SetContentMode(opts.contentMode)
	}
	if opts.hasOOXExport {
		tempSess.Renderer.SetOOXExport(ooxExport)
	} else {
		tempSess.Renderer.SetOOXExport(s.Renderer.OOXExport())
	}
	if s.Renderer.DPI() > 0 {
		_ = tempSess.Renderer.SetDPI(s.Renderer.DPI())
	}
	tempSess.Renderer.OnExportProgress = s.Renderer.OnExportProgress
	tempOpts := opts
	tempOpts.hasSkipHiddenSlides = false
	tempOpts.hasOOXImport = false
	if singlePage {
		return tempSess.exportPageWithMeta(targetIndices[0], format.Value, dpi, tempOpts, runtime, writer)
	}
	if allPages {
		outFmt, outErr := tempSess.exportDocument(format.Value, dpi, tempOpts, runtime, writer)
		return outFmt, nil, outErr
	}
	outFmt, outErr := tempSess.exportDocument(format.Value, dpi, tempOpts, runtime, writer, targetIndices...)
	return outFmt, nil, outErr
}

// exportSourceViaConvert 通过未编辑外部源直连转换通道输出目标格式并透传Office导入导出选项
// 入参: formatValue 目标格式, dpi 图片DPI, opts 扩展导出选项, ooxExport Office导出选项, compression 压缩选项, runtime 共享运行时, writer 输出流, indices 零基页面索引
// 返回: error 转换错误
func (s *session) exportSourceViaConvert(formatValue string, dpi float64, opts exportOptions, ooxExport ofdgo.OOXExportOptions, compression ofdgo.CompressionOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	ctx := s.outputContext()
	if err := ctx.Err(); err != nil {
		return err
	}
	totalPages := len(s.doc.Pages.Page)
	if len(indices) > 0 {
		totalPages = len(indices)
	}
	if s.Renderer.OnExportProgress != nil {
		if err := s.Renderer.OnExportProgress(0, totalPages); err != nil {
			return err
		}
	}
	dirs, sources := s.Renderer.FontSources()
	rendererOpts := make([]ofdgo.RendererOption, 0, 7)
	if len(dirs) > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
	}
	if len(sources) > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
	}
	if !s.Renderer.RenderAnnotations() {
		rendererOpts = append(rendererOpts, ofdgo.WithAnnotations(false))
	}
	if isOOXFormat(formatValue) {
		rendererOpts = append(rendererOpts, ofdgo.WithOOXExport(ooxExport))
	}
	if s.Renderer.TransparentBackground() {
		rendererOpts = append(rendererOpts, ofdgo.WithTransparentBackground(true))
	}
	if dpi > 0 && (formatValue == "png" || formatValue == "jpg" || (opts.contentMode != ofdgo.ContentModeVector && (formatValue == ofdgo.FormatOFD || formatValue == ofdgo.FormatPDF || formatValue == ofdgo.FormatXPS || formatValue == ofdgo.FormatOXPS))) {
		rendererOpts = append(rendererOpts, ofdgo.WithDPI(dpi))
	}
	effectiveComp := compression
	if formatValue == "jpg" && opts.jpegQuality > 0 {
		if effectiveComp.Mode != ofdgo.CompressionLossy {
			effectiveComp = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossy, Quality: opts.jpegQuality}
		} else {
			effectiveComp.Quality = opts.jpegQuality
		}
	}
	skipHidden, ooxImport := s.resolveExportOOXSourceOptions(opts)
	backends := s.Renderer.Backends()
	convertOpts := ofdgo.ConvertOptions{
		Runtime:           runtime,
		InputFormat:       s.sourceFormat,
		OutputFormat:      formatValue,
		SkipHiddenSlides:  skipHidden,
		Compression:       effectiveComp,
		ContentMode:       opts.contentMode,
		OOXImport:         ooxImport,
		OOXExport:         ooxExport,
		HTML:              cloneWebUIHTMLOptions(opts.htmlOpts),
		Compatibility:     s.Renderer.Compatibility(),
		FallbackRasterDPI: opts.fallbackRasterDPI,
		OutputPassword:    opts.outputPassword,
		KeepPassword:      opts.keepPassword,
		Backends:          &backends,
		RendererOptions:   rendererOpts,
	}
	if len(indices) > 0 {
		convertOpts.Pages = slices.Clone(indices)
	}
	if (s.sourceFormat == ofdgo.FormatXPS || s.sourceFormat == ofdgo.FormatOXPS) && s.Reader.DocumentCount() > 1 {
		convertOpts.DocumentIndex = s.Reader.DocumentIndex()
		convertOpts.ExtractDocument = true
	}
	if len(opts.sourcePassword) > 0 || opts.sourceDecrypter != nil {
		var srcPwd []byte
		if len(opts.sourcePassword) > 0 {
			srcPwd = slices.Clone(opts.sourcePassword)
			defer clear(srcPwd)
		}
		convertOpts.Credentials = &ofdgo.Credentials{Password: srcPwd, Decrypter: opts.sourceDecrypter}
		convertOpts.PasswordUTF8 = true
	}
	if s.Renderer.OnExportProgress != nil {
		onProgress := s.Renderer.OnExportProgress
		convertOpts.OnProgress = func(progress ofdgo.ConvertProgress) error {
			if progress.Stage == "export" && progress.Total > 0 {
				return onProgress(progress.Completed, progress.Total)
			}
			return ctx.Err()
		}
	}
	_, err := ofdgo.Convert(ctx, s.sourceInput, writer, convertOpts)
	if err == nil && s.Renderer.OnExportProgress != nil {
		err = s.Renderer.OnExportProgress(totalPages, totalPages)
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// exportPDF 导出文档或选定页面为PDF，未编辑PDF源直通原生重写通道并支持输出加密口令与源口令透传
// 入参: dpi 纯图导出DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportPDF(dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	ctx := s.outputContext()
	if err := s.validateOOXImportForExport(opts); err != nil {
		return err
	}
	if s.canConvertOOXSource() && s.ooxImportOptionsChanged(opts) {
		_, _, err := s.exportOOXSource(ofdgo.OutputFormat{Value: ofdgo.FormatPDF, Label: "PDF", Extension: "pdf", MIME: "application/pdf"}, dpi, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, false, indices...)
		return err
	}
	if s.sourceInput != nil && s.sourceFormat == "pdf" && s.editor == nil && !s.editing && s.Renderer.RenderAnnotations() {
		if err := ctx.Err(); err != nil {
			return err
		}
		totalPages := len(s.doc.Pages.Page)
		if len(indices) > 0 {
			totalPages = len(indices)
		}
		if s.Renderer.OnExportProgress != nil {
			if err := s.Renderer.OnExportProgress(0, totalPages); err != nil {
				return err
			}
		}
		dirs, sources := s.Renderer.FontSources()
		var rendererOpts []ofdgo.RendererOption
		if len(dirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
		}
		if opts.contentMode != ofdgo.ContentModeVector && dpi > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithDPI(dpi))
		}
		backends := s.Renderer.Backends()
		convertOpts := ofdgo.ConvertOptions{
			Runtime:         runtime,
			InputFormat:     "pdf",
			OutputFormat:    "pdf",
			Compression:     s.Renderer.Compression(),
			ContentMode:     opts.contentMode,
			Compatibility:   s.Renderer.Compatibility(),
			OutputPassword:  opts.outputPassword,
			KeepPassword:    opts.keepPassword,
			Backends:        &backends,
			RendererOptions: rendererOpts,
		}
		if len(indices) > 0 {
			convertOpts.Pages = slices.Clone(indices)
		}
		if len(opts.sourcePassword) > 0 {
			srcPwd := slices.Clone(opts.sourcePassword)
			defer clear(srcPwd)
			convertOpts.Credentials = &ofdgo.Credentials{Password: srcPwd}
			convertOpts.PasswordUTF8 = true
		}
		if s.Renderer.OnExportProgress != nil {
			onProgress := s.Renderer.OnExportProgress
			convertOpts.OnProgress = func(progress ofdgo.ConvertProgress) error {
				if progress.Stage == "export" && progress.Total > 0 {
					return onProgress(progress.Completed, progress.Total)
				}
				return ctx.Err()
			}
		}
		_, err := ofdgo.Convert(ctx, s.sourceInput, writer, convertOpts)
		if err == nil && s.Renderer.OnExportProgress != nil {
			err = s.Renderer.OnExportProgress(totalPages, totalPages)
		}
		if err == nil {
			err = ctx.Err()
		}
		return err
	}
	if opts.contentMode != ofdgo.ContentModeVector {
		targetDPI := dpi
		if targetDPI <= 0 {
			targetDPI = 300
		}
		if targetDPI != s.Renderer.DPI() {
			prevDPI := s.Renderer.DPI()
			if err := s.Renderer.SetDPI(targetDPI); err != nil {
				return err
			}
			defer func() { _ = s.Renderer.SetDPI(prevDPI) }()
		}
	}
	if len(opts.outputPassword) > 0 {
		s.Renderer.SetOutputPassword(opts.outputPassword)
		defer s.Renderer.SetOutputPassword(nil)
	}
	return s.Renderer.RenderToMultiPagePDFContext(ctx, writer, indices...)
}

// exportXPS 导出文档为XPS或OpenXPS
// 入参: formatValue 目标格式（xps或oxps）, dpi 纯图导出DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportXPS(formatValue string, dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	ctx := s.outputContext()
	if err := s.validateOOXImportForExport(opts); err != nil {
		return err
	}
	if s.canConvertOOXSource() && s.ooxImportOptionsChanged(opts) {
		fmtInfo, _ := exportFormat(formatValue)
		_, _, err := s.exportOOXSource(fmtInfo, dpi, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, false, indices...)
		return err
	}
	if s.sourceInput != nil && (s.sourceFormat == "xps" || s.sourceFormat == "oxps") && s.editor == nil && len(indices) == 0 && s.Renderer.RenderAnnotations() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.Renderer.OnExportProgress != nil {
			if err := s.Renderer.OnExportProgress(0, len(s.doc.Pages.Page)); err != nil {
				return err
			}
		}
		dirs, sources := s.Renderer.FontSources()
		var rendererOpts []ofdgo.RendererOption
		if len(dirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
		}
		if opts.contentMode != ofdgo.ContentModeVector && dpi > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithDPI(dpi))
		}
		backends := s.Renderer.Backends()
		convertOpts := ofdgo.ConvertOptions{
			Runtime:         runtime,
			InputFormat:     s.sourceFormat,
			OutputFormat:    formatValue,
			Compression:     s.Renderer.Compression(),
			ContentMode:     opts.contentMode,
			Compatibility:   s.Renderer.Compatibility(),
			Backends:        &backends,
			RendererOptions: rendererOpts,
		}
		if s.Reader.DocumentCount() > 1 {
			convertOpts.DocumentIndex = s.Reader.DocumentIndex()
			convertOpts.ExtractDocument = true
		}
		if s.Renderer.OnExportProgress != nil {
			onProgress := s.Renderer.OnExportProgress
			convertOpts.OnProgress = func(progress ofdgo.ConvertProgress) error {
				if progress.Stage == "export" && progress.Total > 0 {
					return onProgress(progress.Completed, progress.Total)
				}
				return ctx.Err()
			}
		}
		_, err := ofdgo.Convert(ctx, s.sourceInput, writer, convertOpts)
		if err == nil && s.Renderer.OnExportProgress != nil {
			err = s.Renderer.OnExportProgress(len(s.doc.Pages.Page), len(s.doc.Pages.Page))
		}
		if err == nil {
			err = ctx.Err()
		}
		return err
	}
	if opts.contentMode != ofdgo.ContentModeVector {
		targetDPI := dpi
		if targetDPI <= 0 {
			targetDPI = 300
		}
		if targetDPI != s.Renderer.DPI() {
			prevDPI := s.Renderer.DPI()
			if err := s.Renderer.SetDPI(targetDPI); err != nil {
				return err
			}
			defer func() { _ = s.Renderer.SetDPI(prevDPI) }()
		}
	}
	if formatValue == "oxps" {
		return s.Renderer.RenderToMultiPageOpenXPSContext(ctx, writer, indices...)
	}
	return s.Renderer.RenderToMultiPageXPSContext(ctx, writer, indices...)
}

// exportHTML 导出文档或指定页面为单文件HTML，未编辑外部源直连转换通道以保留PPTX动态演示与语义流式版式
// 入参: opts 扩展导出选项, runtime 共享运行时, writer 输出流, singlePage 是否单页导出, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportHTML(opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, singlePage bool, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	fmtInfo, _ := lookupOutputFormat(ofdgo.FormatHTML)
	if err := s.checkExportEncryption(fmtInfo, opts); err != nil {
		return err
	}
	if err := s.validateOOXImportForExport(opts); err != nil {
		return err
	}
	ctx := s.outputContext()
	if s.canConvertOOXSource() && (s.Renderer.RenderAnnotations() || s.ooxImportOptionsChanged(opts)) {
		_, _, err := s.exportOOXSource(fmtInfo, 0, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, singlePage, indices...)
		return err
	}
	if s.sourceInput != nil && s.sourceFormat != "" && s.sourceFormat != ofdgo.FormatOFD && s.editor == nil && !s.editing && s.Renderer.RenderAnnotations() {
		return s.exportSourceViaConvert(ofdgo.FormatHTML, 0, opts, ofdgo.OOXExportOptions{}, s.Renderer.Compression(), runtime, writer, indices...)
	}
	prevHTML := s.Renderer.HTML()
	s.Renderer.SetHTML(opts.htmlOpts)
	defer s.Renderer.SetHTML(prevHTML)
	return s.Renderer.RenderToMultiPageHTMLContext(ctx, writer, indices...)
}

// exportOOX 导出文档或指定页面为DOCX、XLSX或PPTX，未编辑外部源直连转换通道以启用全链路压缩与Office导出选项
// 入参: formatValue 目标格式（docx、xlsx或pptx）, opts 扩展导出选项, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportOOX(formatValue string, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	fmtInfo, ok := exportFormat(formatValue)
	if !ok || !isOOXFormat(fmtInfo.Value) {
		return fmt.Errorf("unsupported export format %s", formatValue)
	}
	if err := s.checkExportEncryption(fmtInfo, opts); err != nil {
		return err
	}
	if err := s.validateOOXImportForExport(opts); err != nil {
		return err
	}
	ctx := s.outputContext()
	if opts.keepPassword && len(opts.outputPassword) == 0 && s.encryptionInfo().SourceCertOnly {
		if !isOOXFormat(s.sourceFormat) || !isOOXFormat(formatValue) {
			return fmt.Errorf("cannot preserve Office X.509 certificate encryption when exporting to %s", strings.ToUpper(formatValue))
		}
		if len(opts.sourceCertificate) == 0 || !isOOXReencryptRSACert(opts.sourceCertificate) {
			return fmt.Errorf("cannot preserve Office X.509 certificate encryption without an RSA X.509 certificate")
		}
		var plainBuf bytes.Buffer
		defer func() {
			clear(plainBuf.Bytes())
			plainBuf.Reset()
		}()
		innerOpts := opts
		innerOpts.keepPassword = false
		innerOpts.sourceCertificate = nil
		if err := s.exportOOX(formatValue, innerOpts, runtime, &plainBuf, indices...); err != nil {
			return err
		}
		return reencryptOOXWithCert(ctx, formatValue, plainBuf.Bytes(), opts.sourceCertificate, writer)
	}
	prevCompression := s.Renderer.Compression()
	prevOOX := s.Renderer.OOXExport()
	defer func() {
		s.Renderer.SetCompression(prevCompression)
		s.Renderer.SetOOXExport(prevOOX)
	}()
	ooxExport := prevOOX
	if opts.hasOOXExport {
		ooxExport = opts.ooxExport
	}
	compression := prevCompression
	if s.canConvertOOXSource() && (s.Renderer.RenderAnnotations() || s.ooxImportOptionsChanged(opts)) {
		fmtInfo, _ := exportFormat(formatValue)
		_, _, err := s.exportOOXSource(fmtInfo, 0, opts, ooxExport, compression, runtime, writer, false, indices...)
		return err
	}
	if s.sourceInput != nil && s.sourceFormat != "" && s.sourceFormat != ofdgo.FormatOFD && s.editor == nil && !s.editing && s.Renderer.RenderAnnotations() {
		return s.exportSourceViaConvert(formatValue, 0, opts, ooxExport, compression, runtime, writer, indices...)
	}
	s.Renderer.SetCompression(compression)
	if opts.hasOOXExport {
		s.Renderer.SetOOXExport(ooxExport)
	}
	if len(opts.outputPassword) > 0 {
		s.Renderer.SetOutputPassword(opts.outputPassword)
		defer s.Renderer.SetOutputPassword(nil)
	}
	switch formatValue {
	case ofdgo.FormatDOCX:
		return s.Renderer.RenderToMultiPageDOCXContext(ctx, writer, indices...)
	case ofdgo.FormatXLSX:
		return s.Renderer.RenderToMultiPageXLSXContext(ctx, writer, indices...)
	case ofdgo.FormatPPTX:
		return s.Renderer.RenderToMultiPagePPTXContext(ctx, writer, indices...)
	default:
		return fmt.Errorf("unsupported export format %s", formatValue)
	}
}

// signatureSeamStamps 按视口页面边界与物理区域差值换算骑缝印章位置
// 入参: indices 零基页码列表, box 视口基准下的右侧内缩、顶部偏移和完整印章尺寸
// 返回: []ofdgo.SignatureStamp 骑缝印章位置列表, error 校验或读取错误
func (s *session) signatureSeamStamps(indices []int, box ofdgo.Box) ([]ofdgo.SignatureStamp, error) {
	if s == nil || s.Reader == nil || s.doc == nil {
		return nil, fmt.Errorf("invalid seam stamp parameters")
	}
	if len(indices) < 2 || math.IsNaN(box.X) || math.IsInf(box.X, 0) || math.IsNaN(box.Y) || math.IsInf(box.Y, 0) || math.IsNaN(box.W) || math.IsInf(box.W, 0) || math.IsNaN(box.H) || math.IsInf(box.H, 0) || box.X < 0 || box.Y < 0 || box.W <= 0 || box.H <= 0 {
		return s.Reader.SignatureSeamStamps(indices, box)
	}
	pageBoxes := make([]ofdgo.Box, len(indices))
	physicalBoxes := make([]ofdgo.Box, len(indices))
	seen := make(map[int]bool, len(indices))
	uniform := true
	var baseDX, baseDY float64
	for i, index := range indices {
		if index < 0 || index >= len(s.doc.Pages.Page) || seen[index] {
			return s.Reader.SignatureSeamStamps(indices, box)
		}
		seen[index] = true
		pageBox, err := s.pageBox(index, nil)
		if err != nil {
			return nil, err
		}
		physical, err := signaturePageAreaBox(s.outputContext(), s.Reader, s.doc.Pages.Page[index])
		if err != nil {
			return nil, err
		}
		pageBoxes[i], physicalBoxes[i] = pageBox, physical
		dx := (physical.X + physical.W) - (pageBox.X + pageBox.W)
		dy := pageBox.Y - physical.Y
		if i == 0 {
			baseDX, baseDY = dx, dy
		} else if math.Abs(dx-baseDX) > 1e-9 || math.Abs(dy-baseDY) > 1e-9 {
			uniform = false
		}
	}
	if uniform && box.X+baseDX >= 0 && box.Y+baseDY >= 0 {
		return s.Reader.SignatureSeamStamps(indices, ofdgo.Box{X: box.X + baseDX, Y: box.Y + baseDY, W: box.W, H: box.H})
	}
	pageIDs := make(map[string]bool, len(s.doc.Pages.Page))
	for _, page := range s.doc.Pages.Page {
		id := strings.TrimSpace(page.ID)
		if id == "" || pageIDs[id] {
			return nil, fmt.Errorf("ambiguous stamp page ID: %s", page.ID)
		}
		pageIDs[id] = true
	}
	sliceW := box.W / float64(len(indices))
	stamps := make([]ofdgo.SignatureStamp, 0, len(indices))
	for i, index := range indices {
		pageBox, physical := pageBoxes[i], physicalBoxes[i]
		clip := ofdgo.Box{X: float64(i) * sliceW, W: sliceW, H: box.H}
		boundary := ofdgo.Box{X: pageBox.X + pageBox.W - box.X - sliceW - clip.X, Y: pageBox.Y + box.Y, W: box.W, H: box.H}
		visX, visY := boundary.X+clip.X, boundary.Y
		if visX < physical.X-1e-9 || visY < physical.Y-1e-9 || visX+sliceW > physical.X+physical.W+1e-9 || visY+box.H > physical.Y+physical.H+1e-9 {
			return nil, fmt.Errorf("stamp is outside page %d", index+1)
		}
		stamps = append(stamps, ofdgo.SignatureStamp{
			PageRef:  s.doc.Pages.Page[index].ID,
			Boundary: signatureBoxText(boundary),
			Clip:     signatureBoxText(clip),
		})
	}
	if _, err := s.Reader.SignatureStampPositions(stamps); err != nil {
		return nil, err
	}
	return stamps, nil
}

// cachedPageText 获取缓存索引并更新最近访问顺序
// 入参: index 页面索引
// 返回: *ofdgo.PageText 文字索引，未缓存时为nil
func (s *session) cachedPageText(index int) *ofdgo.PageText {
	return s.textCache.Get(index)
}

// cachePageText 按内存预算保留页面文字索引，复用阅读与搜索结果
// 入参: index 页面索引, text 文字索引
func (s *session) cachePageText(index int, text *ofdgo.PageText) {
	s.textCache.Put(index, text)
}

// summary 获取完整摘要或指定页面的增量摘要
// 入参: indexes 增量页码，nil表示全部页面
// 返回: documentInfo 文档摘要
func (s *session) summary(indexes []int) documentInfo {
	pageCount := len(s.doc.Pages.Page)
	docHasOpen := s.hasDocumentOpenAction()
	info := documentInfo{
		DocumentIndex:      s.Reader.DocumentIndex(),
		Encryption:         s.encryptionInfo(),
		Format:             cmp.Or(s.sourceFormat, ofdgo.FormatOFD),
		Version:            s.Reader.Version(),
		DocType:            s.Reader.DocType(),
		PageCount:          pageCount,
		Outlines:           s.doc.OutlineInfos(),
		Permissions:        s.permissionsInfo(),
		VPreferences:       cloneWebUIVPreferences(s.doc.VPreferences),
		Fonts:              []ofdgo.FontInfo{},
		Signatures:         []signatureInfo{},
		ImportedSignatures: slices.Clone(s.importedSignatures),
		Pages:              []pageInfo{},
		DetailsPending:     true,
		EditVersion:        s.currentEditRevision(),
	}
	if len(s.xlsxSheets) > 0 && !s.editing && s.editor == nil {
		info.XLSXSheets = slices.Clone(s.xlsxSheets)
	}
	firstPageHasOpen := false
	if indexes == nil && pageCount > largeDocLazyPageSizeThreshold {
		if defaultSize, overrides, pageIDs, idRange, firstOpen, ok := s.sparsePageSummary(); ok {
			firstPageHasOpen = firstOpen
			info.DefaultPageSize = &defaultSize
			info.PageOverrides = overrides
			info.PageIDs = pageIDs
			info.PageIDRange = idRange
		} else {
			pages := s.pageInfosAt(nil)
			if len(pages) > 0 {
				firstPageHasOpen = pages[0].HasOpenAction
				s.fillCompactSummaryPages(&info, pages)
			}
		}
	} else {
		pages := s.pageInfosAt(indexes)
		if pageCount > 0 {
			if indexes == nil && len(pages) > 0 {
				firstPageHasOpen = pages[0].HasOpenAction
			} else {
				firstPageHasOpen = s.pageHasOpenAction(0)
			}
		}
		if indexes == nil && pageCount > largeDocLazyPageThreshold && len(pages) > 0 {
			s.fillCompactSummaryPages(&info, pages)
		} else {
			info.Pages = pages
		}
	}
	info.HasOpenAction = docHasOpen || firstPageHasOpen
	info.HasInvoiceCandidates = s.Reader.HasInvoiceCandidates()
	info.HasAnnotations = s.Reader.HasAnnotations()
	info.DocumentVersion, _ = s.Reader.DocumentVersionID()
	info.VersionCount, _ = s.Reader.DocumentVersionCount()
	if s.ofdProtectedRead {
		info.OFDSignatureProtected = s.ofdProtected
	} else if !s.hasSignatureCandidates() {
		s.ofdProtected = false
		s.ofdProtectedRead = true
		info.OFDSignatureProtected = false
	} else {
		info.OFDSignatureProtected = s.hasDeclaredSignatures()
	}
	for index, body := range s.Reader.OFD().DocBody {
		info.Documents = append(info.Documents, documentEntry{Index: index, documentMeta: documentMeta{Title: body.DocInfo.Title}, Root: body.DocRoot, ID: body.DocInfo.DocID})
	}
	if docInfo, err := s.Reader.DocInfo(); err == nil && docInfo != nil {
		info.documentMeta = documentMetadata(*docInfo)
	}
	var fonts []ofdgo.Font
	var fontErr error
	if indexes == nil {
		fonts, fontErr = s.Reader.DocumentFonts()
	} else {
		fonts, fontErr = s.Reader.FontsContext(s.outputContext())
	}
	if fontErr == nil {
		for _, font := range fonts {
			info.Fonts = append(info.Fonts, ofdgo.FontInfo{
				ID:         font.ID,
				FontName:   font.FontName,
				FamilyName: font.FamilyName,
				Charset:    font.Charset,
				FontFile:   font.FontFile,
				Embedded:   font.FontFile != "",
				Status:     "pending",
			})
		}
	}
	info.FontCount = len(info.Fonts)
	return info
}

// fillCompactSummaryPages 将中等大页数摘要压缩为默认尺寸、覆盖页及按需省略的PageIDs
// 入参: info 目标文档摘要, pages 已解析的完整页面信息切片
func (s *session) fillCompactSummaryPages(info *documentInfo, pages []pageInfo) {
	counts := make(map[pageSize]int)
	var defaultSize pageSize
	bestCount := 0
	allSequential := true
	for i, page := range pages {
		if allSequential && !matchesDecimalInt64(page.ID, int64(i+1)) {
			allSequential = false
		}
		size := pageSize{Width: page.Width, Height: page.Height}
		counts[size]++
		if counts[size] > bestCount {
			bestCount = counts[size]
			defaultSize = size
		}
	}
	var overrides []pageInfo
	for _, page := range pages {
		if page.Width != defaultSize.Width || page.Height != defaultSize.Height || page.HasOpenAction {
			overrides = append(overrides, page)
		}
	}
	info.DefaultPageSize = &defaultSize
	info.PageOverrides = overrides
	if !allSequential {
		pageIDs := make([]string, len(pages))
		for i, page := range pages {
			pageIDs[i] = page.ID
		}
		info.PageIDs = pageIDs
	}
	info.Pages = nil
}

// sparsePageSummary 为超大页数文档构建稀疏页面摘要，不分配全量pageInfo切片并优先省略或区间化PageIDs
// 返回: pageSize 默认页面尺寸, []pageInfo 覆盖页列表, []string 兜底页面ID数组, *pageIDRange 紧凑等差页ID描述, bool 首页是否含打开动作, bool 是否成功走稀疏路径
func (s *session) sparsePageSummary() (pageSize, []pageInfo, []string, *pageIDRange, bool, bool) {
	ctx := s.outputContext()
	rawPages := s.doc.Pages.Page
	count := len(rawPages)
	defaultBox, err := s.Renderer.PageBoxContext(ctx, &ofdgo.PageContent{Area: s.doc.CommonData.PageArea})
	if err != nil || defaultBox.W <= 0 || defaultBox.H <= 0 {
		return pageSize{}, nil, nil, nil, false, false
	}
	eager := min(largeDocEagerPageCount, count)
	var pendingPages []ofdgo.Page
	var pendingIndexes []int
	for index := range eager {
		if !s.loadBoxCache(index).valid {
			pendingPages = append(pendingPages, rawPages[index])
			pendingIndexes = append(pendingIndexes, index)
		}
	}
	if len(pendingPages) > 0 {
		if areas, areaErr := s.Reader.PageAreasContext(ctx, pendingPages); areaErr == nil {
			for i, area := range areas {
				_, _ = s.pageBox(pendingIndexes[i], &ofdgo.PageContent{Area: area})
			}
		}
	}
	fallbackBox := defaultBox
	counts := make(map[pageSize]int, eager)
	bestCount := 0
	for index := range eager {
		if cached := s.loadBoxCache(index); cached.valid && cached.box.W > 0 && cached.box.H > 0 {
			key := pageSize{Width: cached.box.W, Height: cached.box.H}
			counts[key]++
			if counts[key] > bestCount {
				bestCount = counts[key]
				fallbackBox = cached.box
			}
		}
	}
	defaultSize := pageSize{Width: fallbackBox.W, Height: fallbackBox.H}
	firstPageHasOpen := false
	if count > 0 {
		firstPageHasOpen = s.pageHasOpenAction(0)
	}
	var overrideIndices []int
	overrideSet := make(map[int]struct{})
	addOverrideIndex := func(idx int) {
		if _, exists := overrideSet[idx]; !exists {
			overrideSet[idx] = struct{}{}
			overrideIndices = append(overrideIndices, idx)
		}
	}
	s.rlockPageMeta()
	for i := 0; i < len(s.boxCache) && i < count; i++ {
		if cached := s.boxCache[i]; cached.valid && (cached.box.W != defaultSize.Width || cached.box.H != defaultSize.Height) {
			addOverrideIndex(i)
		}
	}
	for i := 0; i < len(s.openActionCache) && i < count; i++ {
		if s.openActionCache[i] == 2 {
			addOverrideIndex(i)
		}
	}
	s.runlockPageMeta()
	if firstPageHasOpen {
		addOverrideIndex(0)
	}
	var pageIDs []string
	var idRange *pageIDRange
	if count <= largeDocCompactPageIDThreshold {
		if !allSequentialPageIDs(rawPages) {
			pageIDs = make([]string, count)
			for i := range rawPages {
				pageIDs[i] = rawPages[i].ID
			}
		}
	} else {
		exceptions, matchedRange, compactOK := compactPageIDEncoding(rawPages)
		if compactOK {
			idRange = matchedRange
			for _, idx := range exceptions {
				addOverrideIndex(idx)
			}
		} else {
			pageIDs = make([]string, count)
			for i := range rawPages {
				pageIDs[i] = rawPages[i].ID
			}
		}
	}
	var overrides []pageInfo
	if len(overrideIndices) > 0 {
		slices.Sort(overrideIndices)
		overrides = make([]pageInfo, len(overrideIndices))
		s.rlockPageMeta()
		for pos, idx := range overrideIndices {
			box := fallbackBox
			if idx < len(s.boxCache) && s.boxCache[idx].valid {
				box = s.boxCache[idx].box
			}
			hasOpen := idx == 0 && firstPageHasOpen
			if !hasOpen && idx < len(s.openActionCache) && s.openActionCache[idx] == 2 {
				hasOpen = true
			}
			overrides[pos] = pageInfo{Index: idx, ID: rawPages[idx].ID, Width: box.W, Height: box.H, HasOpenAction: hasOpen}
		}
		s.runlockPageMeta()
	}
	return defaultSize, overrides, pageIDs, idRange, firstPageHasOpen, true
}

// permissionsInfo 构造文档权限声明的结构化摘要，保留是否显式声明标记
// 返回: permissionsInfo 权限信息副本
func (s *session) permissionsInfo() permissionsInfo {
	p := s.doc.Permissions
	info := permissionsInfo{
		Declared:    s.doc.HasPermissions(),
		Edit:        p.Edit,
		Annot:       p.Annot,
		Export:      p.Export,
		Signature:   p.Signature,
		Watermark:   p.Watermark,
		PrintScreen: p.PrintScreen,
		Print:       p.Print,
		Copies:      p.Copies,
	}
	if p.ValidPeriod != nil {
		period := *p.ValidPeriod
		info.ValidPeriod = &period
	}
	return info
}

// pageAnnotationPreviews 提取指定页面的交互注解预览及边界几何，支持上下文取消
// 入参: ctx 取消上下文, index 页面索引, page 页面内容, box 页面物理区域
// 返回: []annotationPreview 注解预览列表, error 提取或取消错误
func (s *session) pageAnnotationPreviews(ctx context.Context, index int, page *ofdgo.PageContent, box ofdgo.Box) ([]annotationPreview, error) {
	renderer := s.Renderer
	var infos []ofdgo.AnnotationInfo
	err := s.Reader.WalkAnnotationInfos(ctx, func(info ofdgo.AnnotationInfo) error {
		infos = append(infos, info)
		return nil
	}, index)
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return []annotationPreview{}, nil
	}
	pageID := ""
	if page != nil {
		pageID = page.ID
	} else if s.doc != nil && index >= 0 && index < len(s.doc.Pages.Page) {
		pageID = s.doc.Pages.Page[index].ID
	}
	pageAnnotations, err := s.Reader.PageAnnotationsContext(ctx, pageID)
	if err != nil {
		return nil, err
	}
	var unbind func()
	defer func() {
		if unbind != nil {
			unbind()
		}
	}()
	annotations := make([]annotationPreview, len(infos))
	for i, info := range infos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if box.X != 0 || box.Y != 0 {
			info.X -= box.X
			info.Y -= box.Y
		}
		annotations[i].AnnotationInfo = info
		if i >= len(pageAnnotations) || !renderer.RenderAnnotations() || !info.Visible || strings.TrimSpace(info.Remark) == "" || info.Type == "Link" || info.Type == "Path" && info.Subtype == "Link" {
			continue
		}
		if unbind == nil {
			if page == nil {
				page, err = s.pageContent(index)
				if err != nil {
					return nil, err
				}
			}
			unbind = renderer.BindPageResources(page)
		}
		bounds, contours, err := renderer.AnnotationGeometryContext(ctx, pageAnnotations[i])
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			continue
		}
		if box.X != 0 || box.Y != 0 {
			if bounds.W > 0 || bounds.H > 0 {
				bounds.X -= box.X
				bounds.Y -= box.Y
			}
			contours = translateContours(contours, -box.X, -box.Y)
		}
		annotations[i].Bounds, annotations[i].Contours = bounds, contours
	}
	return annotations, nil
}

// renderPageWithHooks 按需生成单次只读复用、纯矢量无use预览及原生直通零拷贝SVG页面结果
// 入参: index 页面索引, backend 后端组合, dpi 光栅分辨率, raster 光栅显示, preview 仅预览, skipText 是否延迟文本提取, known 已持有资源, rasterFormat 光栅编码格式, jpegQuality JPEG编码质量, hooks 原生直通预览钩子
// 返回: pageSVG 页面结果, error 渲染错误
func (s *session) renderPageWithHooks(index int, backend string, dpi float64, raster, preview, skipText bool, known map[string]bool, rasterFormat string, jpegQuality int, hooks renderPreviewHooks) (pageSVG, error) {
	renderer, _, err := s.rendererForBackend(backend)
	if err != nil {
		return pageSVG{}, err
	}
	ctx := s.outputContext()
	if err := ctx.Err(); err != nil {
		return pageSVG{}, err
	}
	page, hasCached := s.cachedPage(index)
	if !hasCached && (preview || (!s.editing && skipText)) {
		page, err = s.Reader.ReadPageContentReadOnlyContext(ctx, index)
		if err != nil {
			return pageSVG{}, err
		}
	} else if !hasCached {
		page, err = s.pageContent(index)
		if err != nil {
			return pageSVG{}, err
		}
	}
	box, err := s.pageBox(index, page)
	if err != nil {
		return pageSVG{}, err
	}
	pageID := ""
	if page != nil && page.ID != "" {
		pageID = page.ID
	} else if s.doc != nil && index >= 0 && index < len(s.doc.Pages.Page) {
		pageID = s.doc.Pages.Page[index].ID
	}
	buf := svgBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledSVGBuffer {
			buf.Reset()
			svgBufferPool.Put(buf)
		}
	}()
	prevOnPageText := renderer.OnPageText
	defer func() { renderer.OnPageText = prevOnPageText }()
	if !preview && !skipText && s.cachedPageText(index) == nil {
		renderer.OnPageText = func(_ *ofdgo.PageContent, text *ofdgo.PageText) {
			s.cachePageText(index, text)
		}
	} else {
		renderer.OnPageText = nil
	}
	if raster && dpi != 0 && dpi != renderer.DPI() {
		prevDPI := renderer.DPI()
		if err := renderer.SetDPI(dpi); err != nil {
			return pageSVG{}, err
		}
		defer func() { _ = renderer.SetDPI(prevDPI) }()
	}
	if raster && hooks.rawBitmap {
		mime := "image/png"
		normFmt := strings.ToLower(strings.TrimSpace(rasterFormat))
		switch normFmt {
		case "", "png":
			mime = "image/png"
		case "jpeg", "jpg":
			mime = "image/jpeg"
		default:
			return pageSVG{}, fmt.Errorf("unsupported raster preview format: %q", rasterFormat)
		}
		if mime == "image/jpeg" {
			quality := jpegQuality
			if quality <= 0 {
				quality = 85
			}
			if err := renderer.RenderToJPEGContext(ctx, page, buf, &jpeg.Options{Quality: quality}); err != nil {
				return pageSVG{}, err
			}
		} else {
			pngCtx := ofdgo.WithPNGCompressionLevel(ctx, 1)
			if err := renderer.RenderToPNGContext(pngCtx, page, buf); err != nil {
				return pageSVG{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			return pageSVG{}, err
		}
		bitmapBytes := make([]byte, buf.Len())
		copy(bitmapBytes, buf.Bytes())
		bmpW, bmpH := probeEncodedImageDimensions(bitmapBytes, mime)
		if bmpW <= 0 || bmpH <= 0 {
			effDPI := dpi
			if effDPI <= 0 {
				effDPI = renderer.DPI()
			}
			bmpW = max(1, int(math.Floor(box.W*(effDPI/25.4)+0.5)))
			bmpH = max(1, int(math.Floor(box.H*(effDPI/25.4)+0.5)))
		}
		usedFonts := s.collectPageUsedFonts(ctx, page)
		if preview {
			return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, BitmapMode: true, BitmapMIME: mime, BitmapWidth: bmpW, BitmapHeight: bmpH, BitmapBytes: bitmapBytes, UsedFonts: usedFonts}, nil
		}
		links, err := renderer.PageLinksContext(ctx, page)
		if err != nil {
			return pageSVG{}, err
		}
		var annotations []annotationPreview
		if !skipText {
			annotations, err = s.pageAnnotationPreviews(ctx, index, page, box)
			if err != nil {
				return pageSVG{}, err
			}
		}
		var hasOpenAction *bool
		if len(s.doc.Pages.Page) > largeDocLazyPageThreshold && index >= 1 {
			openLinks, openErr := renderer.PageOpenLinksContext(ctx, page)
			hasOpen := openErr == nil && len(openLinks) > 0
			hasOpenAction = &hasOpen
			s.storeOpenActionCache(index, hasOpen)
		}
		return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, BitmapMode: true, BitmapMIME: mime, BitmapWidth: bmpW, BitmapHeight: bmpH, BitmapBytes: bitmapBytes, HasOpenAction: hasOpenAction, Links: links, UsedFonts: usedFonts, Annotations: annotations}, nil
	}
	idPrefix, precision := fmt.Sprintf("p%d-", index), 3
	var pathMerge *ofdgo.SVGPathMergeOptions
	if preview {
		idPrefix, precision = fmt.Sprintf("t%d-", index), 2
		pathMerge = &ofdgo.SVGPathMergeOptions{Mode: ofdgo.SVGPathMergeFull}
	}
	pngLevel := 1
	rasterKey := ""
	if raster {
		normFmt := strings.ToLower(strings.TrimSpace(rasterFormat))
		if normFmt == "" || normFmt == "png" {
			normFmt = "png"
			pngLevel = 1
		}
		var flags uint32
		if preview {
			flags |= 1 << 0
		}
		if renderer.RenderAnnotations() {
			flags |= 1 << 1
		}
		if renderer.TransparentBackground() {
			flags |= 1 << 2
		}
		compat := renderer.Compatibility()
		if compat.IgnorePathCase {
			flags |= 1 << 3
		}
		if compat.RelaxImageMask {
			flags |= 1 << 4
		}
		if compat.TransparentStampBackground {
			flags |= 1 << 5
		}
		opacity := compat.StampOpacity
		if opacity == 100 {
			opacity = 0
		}
		effectiveDPI := dpi
		if effectiveDPI == 0 {
			effectiveDPI = renderer.DPI()
		}
		rasterKey = fmt.Sprintf("ofdgo-image-r%d-%d-%d-%d-%s-%s-%d-%d-%d-%x", s.revision, s.sourceSyncGen.Load(), s.renderEpoch, index, strconv.FormatFloat(effectiveDPI, 'g', -1, 64), normFmt, jpegQuality, opacity, flags, fnv64aString(backend))
	}
	previewOpts := ofdgo.PreviewOptions{
		Raster:                    raster,
		RasterFormat:              rasterFormat,
		JPEGQuality:               jpegQuality,
		PNGCompressionLevel:       pngLevel,
		RasterResourceKey:         rasterKey,
		Objects:                   !raster && s.editing && !preview,
		KnownResources:            known,
		KnownResource:             hooks.knownResource,
		ReadOnlyResources:         hooks.readOnlyResources,
		ImageURLPrefix:            hooks.imageURLPrefix,
		IDPrefix:                  idPrefix,
		Precision:                 precision,
		PathMerge:                 pathMerge,
		MergeGlyphPaths:           !raster && (!s.editing || preview),
		OmitMetadata:              true,
		OmitImageOrientationStyle: true,
	}
	resources, err := renderer.RenderPreviewContext(ctx, page, buf, previewOpts)
	if err != nil {
		return pageSVG{}, err
	}
	svgBytes := make([]byte, buf.Len())
	copy(svgBytes, buf.Bytes())
	fonts := make(map[string][]byte, len(resources.Fonts))
	keep := make(map[string]bool, len(resources.Fonts))
	for _, font := range resources.Fonts {
		keep[font.Name] = true
		if len(font.Data) > 0 {
			fonts[font.Name] = font.Data
		}
	}
	s.retainPageSVGFonts(fonts, keep)
	trustedSVG := resources.TrustedSVG
	svgPrefixSafe := resources.TrustedSVG
	usedFonts := s.collectPageUsedFonts(ctx, page)
	if preview {
		return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, SVGBytes: svgBytes, TrustedSVG: trustedSVG, SVGPrefixSafe: svgPrefixSafe, Fonts: resources.Fonts, Images: resources.Images, UsedFonts: usedFonts}, nil
	}
	if err := ctx.Err(); err != nil {
		return pageSVG{}, err
	}
	links, err := renderer.PageLinksContext(ctx, page)
	if err != nil {
		return pageSVG{}, err
	}
	var annotations []annotationPreview
	if !skipText {
		annotations, err = s.pageAnnotationPreviews(ctx, index, page, box)
		if err != nil {
			return pageSVG{}, err
		}
	}
	var hasOpenAction *bool
	if len(s.doc.Pages.Page) > largeDocLazyPageThreshold && index >= 1 {
		openLinks, openErr := renderer.PageOpenLinksContext(ctx, page)
		hasOpen := openErr == nil && len(openLinks) > 0
		hasOpenAction = &hasOpen
		s.storeOpenActionCache(index, hasOpen)
	}
	return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, SVGBytes: svgBytes, TrustedSVG: trustedSVG, SVGPrefixSafe: svgPrefixSafe, HasOpenAction: hasOpenAction, Links: links, Fonts: resources.Fonts, Images: resources.Images, UsedFonts: usedFonts, Annotations: annotations}, nil
}

// collectPageUsedFonts 快速收集页面及其引用模板页、图层图元和复合对象声明使用的字体标识与字体名称去重集合
// 入参: ctx 取消上下文, page 页面内容
// 返回: []string 去重排序后的字体标识与名称非nil切片
func (s *session) collectPageUsedFonts(ctx context.Context, page *ofdgo.PageContent) []string {
	used := make([]string, 0)
	if s == nil || page == nil {
		return used
	}
	seenTokens := make(map[string]struct{}, 8)
	addToken := func(raw string) {
		token := strings.TrimSpace(raw)
		if token == "" {
			return
		}
		if _, exists := seenTokens[token]; exists {
			return
		}
		seenTokens[token] = struct{}{}
		used = append(used, token)
	}
	var resCache map[string]*ofdgo.Res
	loadRes := func(resLink string) *ofdgo.Res {
		if resLink == "" || s.Reader == nil {
			return nil
		}
		if resCache == nil {
			resCache = make(map[string]*ofdgo.Res, 4)
		}
		if parsed, loaded := resCache[resLink]; loaded {
			return parsed
		}
		data, err := s.Reader.ResData(resLink)
		if err != nil {
			resCache[resLink] = nil
			return nil
		}
		var parsed ofdgo.Res
		if xml.Unmarshal(data, &parsed) != nil {
			resCache[resLink] = nil
			return nil
		}
		resCache[resLink] = &parsed
		return &parsed
	}
	var tplDefs map[string]ofdgo.TemplatePage
	lookupTemplate := func(id string) (ofdgo.TemplatePage, bool) {
		if s.doc == nil || len(s.doc.CommonData.TemplatePage) == 0 {
			return ofdgo.TemplatePage{}, false
		}
		if tplDefs == nil {
			tplDefs = make(map[string]ofdgo.TemplatePage, len(s.doc.CommonData.TemplatePage))
			for _, tpl := range s.doc.CommonData.TemplatePage {
				if normID := normalizeTemplateID(tpl.ID); normID != "" {
					if _, exists := tplDefs[normID]; !exists {
						tplDefs[normID] = tpl
					}
				}
			}
		}
		normID := normalizeTemplateID(id)
		if normID == "" {
			return ofdgo.TemplatePage{}, false
		}
		tpl, ok := tplDefs[normID]
		return tpl, ok
	}
	recordFont := func(scopePage *ofdgo.PageContent, fontID string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}) {
		id := strings.TrimSpace(fontID)
		if id == "" {
			return
		}
		if _, done := scopeSeen[id]; done {
			return
		}
		scopeSeen[id] = struct{}{}
		addToken(id)
		for _, res := range extraRes {
			if res == nil {
				continue
			}
			for i := range res.Fonts.Font {
				f := &res.Fonts.Font[i]
				if sameWebUIObjectID(f.ID, id) {
					addToken(f.ID)
					addToken(f.FontName)
					addToken(f.FamilyName)
					return
				}
			}
		}
		if s.Reader != nil {
			if font, ok := s.Reader.PageFont(scopePage, id); ok {
				addToken(font.ID)
				addToken(font.FontName)
				addToken(font.FamilyName)
				return
			}
		}
		if scopePage != nil {
			for _, resLink := range scopePage.PageRes {
				res := loadRes(resLink)
				if res == nil {
					continue
				}
				for i := range res.Fonts.Font {
					f := &res.Fonts.Font[i]
					if sameWebUIObjectID(f.ID, id) {
						addToken(f.ID)
						addToken(f.FontName)
						addToken(f.FamilyName)
						return
					}
				}
			}
		}
	}
	lookupComposite := func(scopePage *ofdgo.PageContent, resID string, extraResLinks []string) (*ofdgo.CompositeGraphicUnit, *ofdgo.Res) {
		var candidates []string
		candidates = append(candidates, extraResLinks...)
		if scopePage != nil {
			candidates = append(candidates, scopePage.PageRes...)
		}
		if s.doc != nil {
			candidates = append(candidates, s.doc.CommonData.DocumentRes...)
			candidates = append(candidates, s.doc.CommonData.PublicRes...)
		}
		var seenRes map[string]struct{}
		for _, resLink := range candidates {
			if resLink == "" {
				continue
			}
			if seenRes == nil {
				seenRes = make(map[string]struct{}, len(candidates))
			}
			if _, done := seenRes[resLink]; done {
				continue
			}
			seenRes[resLink] = struct{}{}
			res := loadRes(resLink)
			if res == nil {
				continue
			}
			for i := range res.CompositeGraphicUnits.CompositeGraphicUnit {
				unit := &res.CompositeGraphicUnits.CompositeGraphicUnit[i]
				if sameWebUIObjectID(unit.ID, resID) {
					return unit, res
				}
			}
		}
		return nil, nil
	}
	var walkObjects func(scopePage *ofdgo.PageContent, objects []ofdgo.GraphicObject, texts []ofdgo.TextObject, paths []ofdgo.PathObject, images []ofdgo.ImageObject, composites []ofdgo.CompositeObject, blocks []ofdgo.PageBlock, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int)
	var walkText func(scopePage *ofdgo.PageContent, text *ofdgo.TextObject, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int)
	walkClips := func(scopePage *ofdgo.PageContent, clips *ofdgo.Clips, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if clips == nil || depth > 16 {
			return
		}
		for i := range clips.Clip {
			for j := range clips.Clip[i].Area {
				area := &clips.Clip[i].Area[j]
				for k := range area.Text {
					walkText(scopePage, &area.Text[k], extraResLinks, extraRes, scopeSeen, visitedComp, depth+1)
				}
			}
		}
	}
	walkPattern := func(scopePage *ofdgo.PageContent, pattern *ofdgo.Pattern, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if pattern == nil || depth > 16 {
			return
		}
		cell := &pattern.CellContent
		walkObjects(scopePage, cell.Objects, cell.TextObject, cell.PathObject, cell.ImageObject, cell.CompositeObject, cell.PageBlock, extraResLinks, extraRes, scopeSeen, visitedComp, depth+1)
	}
	walkText = func(scopePage *ofdgo.PageContent, text *ofdgo.TextObject, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if text == nil {
			return
		}
		recordFont(scopePage, text.Font, extraRes, scopeSeen)
		walkClips(scopePage, text.Clips, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		if text.FillColor != nil && text.FillColor.Pattern != nil {
			walkPattern(scopePage, text.FillColor.Pattern, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		if text.StrokeColor != nil && text.StrokeColor.Pattern != nil {
			walkPattern(scopePage, text.StrokeColor.Pattern, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
	}
	walkPath := func(scopePage *ofdgo.PageContent, pathObj *ofdgo.PathObject, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if pathObj == nil {
			return
		}
		walkClips(scopePage, pathObj.Clips, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		if pathObj.FillColor != nil && pathObj.FillColor.Pattern != nil {
			walkPattern(scopePage, pathObj.FillColor.Pattern, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		if pathObj.StrokeColor != nil && pathObj.StrokeColor.Pattern != nil {
			walkPattern(scopePage, pathObj.StrokeColor.Pattern, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
	}
	walkComposite := func(scopePage *ofdgo.PageContent, compObj *ofdgo.CompositeObject, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if compObj == nil {
			return
		}
		walkClips(scopePage, compObj.Clips, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		if compObj.ResourceID == "" || depth > 16 {
			return
		}
		if ctx != nil && ctx.Err() != nil {
			return
		}
		key := normalizeTemplateID(compObj.ResourceID)
		if key == "" {
			key = compObj.ResourceID
		}
		if _, done := visitedComp[key]; done {
			return
		}
		visitedComp[key] = struct{}{}
		unit, unitRes := lookupComposite(scopePage, compObj.ResourceID, extraResLinks)
		if unit == nil {
			return
		}
		nextExtraRes := extraRes
		nextScopeSeen := scopeSeen
		if unitRes != nil {
			nextExtraRes = append([]*ofdgo.Res{unitRes}, extraRes...)
			nextScopeSeen = make(map[string]struct{}, 4)
		}
		walkObjects(scopePage, unit.Objects, unit.TextObject, unit.PathObject, unit.ImageObject, unit.CompositeObject, unit.PageBlock, extraResLinks, nextExtraRes, nextScopeSeen, visitedComp, depth+1)
	}
	walkObjects = func(scopePage *ofdgo.PageContent, objects []ofdgo.GraphicObject, texts []ofdgo.TextObject, paths []ofdgo.PathObject, images []ofdgo.ImageObject, composites []ofdgo.CompositeObject, blocks []ofdgo.PageBlock, extraResLinks []string, extraRes []*ofdgo.Res, scopeSeen map[string]struct{}, visitedComp map[string]struct{}, depth int) {
		if depth > 24 {
			return
		}
		if len(objects) > 0 {
			for i := range objects {
				obj := &objects[i]
				switch obj.Type {
				case "TextObject":
					walkText(scopePage, obj.TextObject, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
				case "PathObject":
					walkPath(scopePage, obj.PathObject, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
				case "ImageObject":
					if obj.ImageObject != nil {
						walkClips(scopePage, obj.ImageObject.Clips, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
					}
				case "CompositeObject":
					walkComposite(scopePage, obj.CompositeObject, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
				}
			}
			return
		}
		for i := range texts {
			walkText(scopePage, &texts[i], extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		for i := range paths {
			walkPath(scopePage, &paths[i], extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		for i := range images {
			walkClips(scopePage, images[i].Clips, extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		for i := range composites {
			walkComposite(scopePage, &composites[i], extraResLinks, extraRes, scopeSeen, visitedComp, depth)
		}
		for i := range blocks {
			block := &blocks[i]
			walkObjects(scopePage, block.Objects, block.TextObject, block.PathObject, block.ImageObject, block.CompositeObject, block.PageBlock, extraResLinks, extraRes, scopeSeen, visitedComp, depth+1)
		}
	}
	visitedTpl := make(map[string]struct{}, 4)
	var walkPage func(curPage *ofdgo.PageContent, depth int)
	walkPage = func(curPage *ofdgo.PageContent, depth int) {
		if curPage == nil || depth > 16 {
			return
		}
		if ctx != nil && ctx.Err() != nil {
			return
		}
		for _, ref := range curPage.Template {
			normID := normalizeTemplateID(ref.TemplateID)
			if normID == "" {
				continue
			}
			if _, done := visitedTpl[normID]; done {
				continue
			}
			visitedTpl[normID] = struct{}{}
			tpl, ok := lookupTemplate(ref.TemplateID)
			if !ok || s.Reader == nil {
				continue
			}
			tplPage, err := s.Reader.PageContentContext(ctx, ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			if err != nil || tplPage == nil {
				continue
			}
			walkPage(tplPage, depth+1)
		}
		scopeSeen := make(map[string]struct{}, 8)
		visitedComp := make(map[string]struct{}, 4)
		for i := range curPage.Content.Layer {
			layer := &curPage.Content.Layer[i]
			walkObjects(curPage, layer.Objects, layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject, layer.PageBlock, curPage.PageRes, nil, scopeSeen, visitedComp, depth)
		}
	}
	walkPage(page, 0)
	slices.Sort(used)
	return used
}

// clearSVGFonts 清空当前会话缓存的页面字体数据及LRU顺序
func (s *session) clearSVGFonts() {
	if s == nil {
		return
	}
	s.svgFontMu.Lock()
	clear(s.svgFonts)
	s.svgFontOrder = nil
	s.svgFontBytes = 0
	s.svgFontMu.Unlock()
}

// takeSVGFonts 原子取出并清空当前会话缓存的页面字体数据
// 返回: map[string][]byte 取出的字体映射，为空时返回nil
func (s *session) takeSVGFonts() map[string][]byte {
	if s == nil {
		return nil
	}
	s.svgFontMu.Lock()
	if len(s.svgFonts) == 0 {
		s.svgFontMu.Unlock()
		return nil
	}
	fonts := s.svgFonts
	s.svgFonts = nil
	s.svgFontOrder = nil
	s.svgFontBytes = 0
	s.svgFontMu.Unlock()
	return fonts
}

// transferSVGFontsTo 将当前会话缓存的页面字体及LRU元数据转移至目标会话
// 入参: next 目标会话
func (s *session) transferSVGFontsTo(next *session) {
	if s == nil || next == nil || s == next {
		return
	}
	s.svgFontMu.Lock()
	fonts := s.svgFonts
	order := s.svgFontOrder
	total := s.svgFontBytes
	s.svgFonts = nil
	s.svgFontOrder = nil
	s.svgFontBytes = 0
	s.svgFontMu.Unlock()
	if len(fonts) == 0 {
		return
	}
	next.svgFontMu.Lock()
	next.svgFonts = fonts
	next.svgFontOrder = order
	next.svgFontBytes = total
	next.svgFontMu.Unlock()
}

// touchSVGFont 将指定字体名称移至LRU队尾，标记为最近使用
// 入参: name 字体名称
func (s *session) touchSVGFont(name string) {
	n := len(s.svgFontOrder)
	if n > 0 && s.svgFontOrder[n-1] == name {
		return
	}
	for i, item := range s.svgFontOrder {
		if item == name {
			copy(s.svgFontOrder[i:], s.svgFontOrder[i+1:])
			s.svgFontOrder[n-1] = name
			return
		}
	}
	s.svgFontOrder = append(s.svgFontOrder, name)
}

// retainSVGFonts 合并页面字体，在预算内按真LRU保留其他页面的数据，当前页面字体不被淘汰
// 入参: fonts 当前页面字体
func (s *session) retainSVGFonts(fonts map[string][]byte) {
	s.retainPageSVGFonts(fonts, nil)
}

// retainPageSVGFonts 合并非空页面字体并在预算内按真LRU顺序淘汰最久未用条目，保护当前页字体不被淘汰
// 入参: fonts 新增页面字体数据, keep 当前页面使用的字体名称集合
func (s *session) retainPageSVGFonts(fonts map[string][]byte, keep map[string]bool) {
	s.svgFontMu.Lock()
	defer s.svgFontMu.Unlock()
	if s.svgFonts == nil {
		s.svgFonts = make(map[string][]byte)
	}
	if len(s.svgFontOrder) != len(s.svgFonts) {
		s.svgFontOrder = s.svgFontOrder[:0]
		s.svgFontBytes = 0
		for name, data := range s.svgFonts {
			s.svgFontOrder = append(s.svgFontOrder, name)
			s.svgFontBytes += int64(len(data))
		}
	}
	for name := range keep {
		if _, exists := s.svgFonts[name]; exists {
			s.touchSVGFont(name)
		}
	}
	for name, data := range fonts {
		if len(data) == 0 {
			continue
		}
		if prev, exists := s.svgFonts[name]; exists {
			s.svgFontBytes -= int64(len(prev))
		}
		s.svgFonts[name] = data
		s.svgFontBytes += int64(len(data))
		s.touchSVGFont(name)
	}
	budget := s.svgFontBudget
	if budget <= 0 {
		budget = sessionSVGFontCacheBytes
	}
	if s.svgFontBytes <= budget {
		return
	}
	kept := s.svgFontOrder[:0]
	for _, name := range s.svgFontOrder {
		data, exists := s.svgFonts[name]
		if !exists {
			continue
		}
		if s.svgFontBytes > budget && !keep[name] && len(fonts[name]) == 0 {
			delete(s.svgFonts, name)
			s.svgFontBytes -= int64(len(data))
			continue
		}
		kept = append(kept, name)
	}
	for i := len(kept); i < len(s.svgFontOrder); i++ {
		s.svgFontOrder[i] = ""
	}
	s.svgFontOrder = kept
}

// shrinkSVGFonts 将页面SVG字体缓存水位收敛至指定上限并按LRU淘汰旧条目
// 入参: budget 目标字节上限
func (s *session) shrinkSVGFonts(budget int64) {
	if s == nil {
		return
	}
	if budget < 1 {
		budget = 1
	}
	s.svgFontMu.Lock()
	defer s.svgFontMu.Unlock()
	s.svgFontBudget = budget
	if s.svgFontBytes <= budget {
		return
	}
	kept := s.svgFontOrder[:0]
	for _, name := range s.svgFontOrder {
		data, exists := s.svgFonts[name]
		if !exists {
			continue
		}
		if s.svgFontBytes > budget {
			delete(s.svgFonts, name)
			s.svgFontBytes -= int64(len(data))
			continue
		}
		kept = append(kept, name)
	}
	for i := len(kept); i < len(s.svgFontOrder); i++ {
		s.svgFontOrder[i] = ""
	}
	s.svgFontOrder = kept
}

// restoreSVGFontBudget 恢复页面SVG字体缓存的默认字节水位
func (s *session) restoreSVGFontBudget() {
	if s == nil {
		return
	}
	s.svgFontMu.Lock()
	s.svgFontBudget = sessionSVGFontCacheBytes
	s.svgFontMu.Unlock()
}

// shrinkTextCache 按最久未使用顺序淘汰页面文字缓存直至降至目标字节水位
// 入参: budget 目标字节上限
func (s *session) shrinkTextCache(budget int64) {
	if s == nil || s.textCache == nil {
		return
	}
	if budget < 1 {
		budget = 1
	}
	type textEntry struct {
		index int
		size  int64
	}
	var entries []textEntry
	var total int64
	s.textCache.Range(func(index int, text *ofdgo.PageText) bool {
		if text == nil {
			return true
		}
		sz := text.MemorySize() + 128
		total += sz
		entries = append(entries, textEntry{index: index, size: sz})
		return true
	})
	if total <= budget {
		return
	}
	for _, item := range entries {
		if total <= budget {
			break
		}
		s.textCache.Delete(item.index)
		total -= item.size
	}
}

// shrinkCaches 将会话各类派生缓存水位安全收敛至默认上限的四分之一，不丢失文档或编辑状态
func (s *session) shrinkCaches() {
	if s == nil {
		return
	}
	if s.pageCache != nil {
		s.pageCache.shrinkTo(max(int64(1), sessionPageCacheBytes/4))
	}
	if s.editorObjCache != nil {
		s.editorObjCache.shrinkTo(max(int64(1), editorObjectCacheBytes/4))
	}
	s.shrinkSVGFonts(max(int64(1), sessionSVGFontCacheBytes/4))
	s.shrinkTextCache(max(int64(1), sessionTextCacheBytes/4))
	s.cacheShrunk.Store(true)
}

// restoreCaches 在会话重新活跃或开始渲染时将缓存水位无感恢复至默认上限
func (s *session) restoreCaches() {
	if s == nil || !s.cacheShrunk.Load() {
		return
	}
	if !s.cacheShrunk.CompareAndSwap(true, false) {
		return
	}
	if s.pageCache != nil {
		s.pageCache.restoreBudget(sessionPageCacheBytes)
	}
	if s.editorObjCache != nil {
		s.editorObjCache.restoreBudget(editorObjectCacheBytes)
	}
	s.restoreSVGFontBudget()
}

// tryLockFontScan 非阻塞尝试获取字体扫描状态互斥锁，未配置互斥锁时直接返回true
// 返回: bool 是否成功获取锁
func (s *session) tryLockFontScan() bool {
	if s == nil || s.fontScanMu == nil {
		return true
	}
	return s.fontScanMu.TryLock()
}

// unlockFontScan 释放字体扫描状态互斥锁
func (s *session) unlockFontScan() {
	if s != nil && s.fontScanMu != nil {
		s.fontScanMu.Unlock()
	}
}

// resetFontInfo 清除字体统计及扫描状态，供字体或注解配置变更后重算，不阻塞等待在途全书字体扫描
func (s *session) resetFontInfo() {
	if s == nil {
		return
	}
	if s.tryLockFontScan() {
		s.fontScanStateMu.Lock()
		worker := s.fontScanWorker
		s.fontScan = nil
		s.fontScanWorker = nil
		s.fontScanGen++
		s.fontInfos = nil
		s.fontsRead = false
		s.fontScanStateMu.Unlock()
		s.unlockFontScan()
		if worker != nil {
			_ = worker.close()
		}
		return
	}
	s.fontScanStateMu.Lock()
	s.fontScan = nil
	s.fontScanWorker = nil
	s.fontScanGen++
	s.fontInfos = nil
	s.fontsRead = false
	s.fontScanStateMu.Unlock()
}

// scanFontInfo 分步统计字体，每次最多处理一页，遇取消错误保留游标不标为完成
// 入参: ctx 取消上下文
// 返回: bool 是否全部完成, error 取消或超时错误
func (s *session) scanFontInfo(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = s.outputContext()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.fontAnnotations != s.Renderer.RenderAnnotations() {
		s.resetFontInfo()
		s.fontAnnotations = s.Renderer.RenderAnnotations()
	}
	if s.fontsRead {
		return true, nil
	}
	if s.fontScan == nil {
		var err error
		s.fontScan, err = s.Renderer.ScanFontInfos()
		if err != nil {
			s.fontsRead = true
			return true, nil
		}
	}
	more, err := s.fontScan.NextContext(ctx)
	if err != nil {
		return false, err
	}
	if more {
		return false, nil
	}
	s.fontInfos, _ = s.fontScan.Infos()
	s.localizeFontInfos(s.fontInfos)
	s.fontsRead = true
	return true, nil
}

// localizeFontInfos 统一内嵌字体在概要和完整统计中的中文名称
// 入参: fonts 当前文档的字体诊断信息
func (s *session) localizeFontInfos(fonts []ofdgo.FontInfo) {
	s.Renderer.LocalizeFontInfos(fonts, 3, 0x0804)
}

// scanFontInfoBatch 为大文档批量统计字体，限制每次处理的页数与耗时并支持上下文取消
// 入参: ctx 取消上下文
// 返回: bool 是否全部完成, error 取消或超时错误
func (s *session) scanFontInfoBatch(ctx context.Context) (bool, error) {
	limit := 32
	if len(s.doc.Pages.Page) > 256 {
		limit = 256
	}
	start := time.Now()
	for range limit {
		done, err := s.scanFontInfo(ctx)
		if err != nil {
			return false, err
		}
		if done {
			return true, nil
		}
		if time.Since(start) >= 24*time.Millisecond {
			break
		}
	}
	return false, nil
}

// scanFontInfoAll 一次性完成全部剩余与待重算页面的字体用量统计，多核可用时并行扫描并支持上下文取消
// 入参: ctx 取消上下文
// 返回: error 取消或超时错误
func (s *session) scanFontInfoAll(ctx context.Context) error {
	if ctx == nil {
		ctx = s.outputContext()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.fontAnnotations != s.Renderer.RenderAnnotations() {
		s.resetFontInfo()
		s.fontAnnotations = s.Renderer.RenderAnnotations()
	}
	if s.fontsRead {
		return nil
	}
	if s.fontScan == nil {
		var err error
		s.fontScan, err = s.Renderer.ScanFontInfos()
		if err != nil {
			s.fontsRead = true
			return nil
		}
	}
	if err := s.fontScan.ScanAllContext(ctx); err != nil {
		return err
	}
	s.fontInfos, _ = s.fontScan.Infos()
	s.localizeFontInfos(s.fontInfos)
	s.fontsRead = true
	return nil
}

// readPageText 复用已加载页面，否则只解析文字所需图元
// 入参: ctx 取消上下文, index 页面索引
// 返回: *ofdgo.PageText 页面文字, error 错误信息
func (s *session) readPageText(ctx context.Context, index int) (*ofdgo.PageText, error) {
	if page, ok := s.cachedPage(index); ok {
		return s.Renderer.PageTextContext(ctx, page)
	}
	return s.Renderer.PageTextByIndexContext(ctx, index)
}

// hasDocumentOpenAction 检测文档根节点是否存在有效的打开动作
// 返回: bool 是否存在文档打开动作
func (s *session) hasDocumentOpenAction() bool {
	if s == nil || s.doc == nil || len(s.doc.Actions) == 0 {
		return false
	}
	links, err := s.Renderer.DocumentOpenLinksContext(s.outputContext())
	return err == nil && len(links) > 0
}

// lockPageMeta 获取页面尺寸与打开动作共享缓存写锁
func (s *session) lockPageMeta() {
	if s.pageMetaMu != nil {
		s.pageMetaMu.Lock()
	}
}

// unlockPageMeta 释放页面尺寸与打开动作共享缓存写锁
func (s *session) unlockPageMeta() {
	if s.pageMetaMu != nil {
		s.pageMetaMu.Unlock()
	}
}

// rlockPageMeta 获取页面尺寸与打开动作共享缓存读锁
func (s *session) rlockPageMeta() {
	if s.pageMetaMu != nil {
		s.pageMetaMu.RLock()
	}
}

// runlockPageMeta 释放页面尺寸与打开动作共享缓存读锁
func (s *session) runlockPageMeta() {
	if s.pageMetaMu != nil {
		s.pageMetaMu.RUnlock()
	}
}

// resetPageMetaCache 重置页面尺寸、打开动作及模板动作缓存
func (s *session) resetPageMetaCache() {
	s.lockPageMeta()
	if s.doc != nil {
		if len(s.boxCache) == len(s.doc.Pages.Page) {
			clear(s.boxCache)
		} else {
			s.boxCache = make([]pageBoxInfo, len(s.doc.Pages.Page))
		}
		if len(s.openActionCache) == len(s.doc.Pages.Page) {
			clear(s.openActionCache)
		} else {
			s.openActionCache = make([]int8, len(s.doc.Pages.Page))
		}
	}
	s.openTemplatesLoaded = false
	s.openTemplates = nil
	s.unlockPageMeta()
}

// loadOpenActionCache 并发安全地读取指定页面的打开动作缓存标记
// 入参: index 页面索引
// 返回: int8 缓存状态，0未检测，1无动作，2有动作
func (s *session) loadOpenActionCache(index int) int8 {
	s.rlockPageMeta()
	var flag int8
	if index >= 0 && index < len(s.openActionCache) {
		flag = s.openActionCache[index]
	}
	s.runlockPageMeta()
	return flag
}

// storeOpenActionCache 并发安全地写入指定页面的打开动作缓存标记
// 入参: index 页面索引, has 是否存在打开动作
func (s *session) storeOpenActionCache(index int, has bool) {
	s.lockPageMeta()
	if index >= 0 && index < len(s.openActionCache) {
		if has {
			s.openActionCache[index] = 2
		} else {
			s.openActionCache[index] = 1
		}
	}
	s.unlockPageMeta()
}

// loadBoxCache 并发安全地读取指定页面的物理尺寸缓存
// 入参: index 页面索引
// 返回: pageBoxInfo 页面尺寸缓存项
func (s *session) loadBoxCache(index int) pageBoxInfo {
	s.rlockPageMeta()
	var item pageBoxInfo
	if index >= 0 && index < len(s.boxCache) {
		item = s.boxCache[index]
	}
	s.runlockPageMeta()
	return item
}

// openActionTemplateIDs 返回包含页面打开动作的模板标识集合
// 返回: map[string]bool 存在页面打开动作的模板集合
func (s *session) openActionTemplateIDs() map[string]bool {
	s.rlockPageMeta()
	if s.openTemplatesLoaded {
		res := s.openTemplates
		s.runlockPageMeta()
		return res
	}
	s.runlockPageMeta()
	if s.doc == nil || len(s.doc.CommonData.TemplatePage) == 0 {
		s.lockPageMeta()
		s.openTemplatesLoaded = true
		s.unlockPageMeta()
		return nil
	}
	var found map[string]bool
	for _, tpl := range s.doc.CommonData.TemplatePage {
		data, err := s.Reader.ResData(tpl.BaseLoc)
		if err != nil {
			continue
		}
		var actions []ofdgo.Action
		if hasUTF16BOM(data) {
			content, readErr := s.Reader.PageContentContext(s.outputContext(), ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			if readErr != nil {
				continue
			}
			actions = content.Actions
		} else {
			if !bytes.Contains(data, []byte("Actions")) || !containsFoldASCII(data, []byte("PO")) {
				continue
			}
			var parsed struct {
				Actions []ofdgo.Action `xml:"Actions>Action"`
			}
			if err := xml.Unmarshal(data, &parsed); err != nil {
				content, readErr := s.Reader.PageContentContext(s.outputContext(), ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
				if readErr != nil {
					continue
				}
				actions = content.Actions
			} else {
				actions = parsed.Actions
			}
		}
		for _, action := range actions {
			if strings.EqualFold(action.Event, "PO") {
				if found == nil {
					found = make(map[string]bool)
				}
				found[tpl.ID] = true
				break
			}
		}
	}
	s.lockPageMeta()
	if !s.openTemplatesLoaded {
		s.openTemplates = found
		s.openTemplatesLoaded = true
	}
	res := s.openTemplates
	s.unlockPageMeta()
	return res
}

// pageHasOpenAction 轻量检测指定页面及其模板是否存在打开动作并缓存结果
// 入参: index 页面索引
// 返回: bool 是否存在页面打开动作
func (s *session) pageHasOpenAction(index int) bool {
	if s == nil || s.doc == nil || index < 0 || index >= len(s.doc.Pages.Page) {
		return false
	}
	if flag := s.loadOpenActionCache(index); flag != 0 {
		return flag == 2
	}
	record := func(has bool) bool {
		s.storeOpenActionCache(index, has)
		return has
	}
	ctx := s.outputContext()
	if cached, ok := s.cachedPage(index); ok {
		links, err := s.Renderer.PageOpenLinksContext(ctx, cached)
		return record(err == nil && len(links) > 0)
	}
	data, err := s.Reader.ResData(s.doc.Pages.Page[index].BaseLoc)
	if err != nil || len(data) == 0 {
		return false
	}
	if !hasUTF16BOM(data) {
		openTemplates := s.openActionTemplateIDs()
		maybeAction := bytes.Contains(data, []byte("Actions")) && containsFoldASCII(data, []byte("PO"))
		maybeTemplate := len(openTemplates) > 0 && bytes.Contains(data, []byte("Template"))
		if !maybeAction && !maybeTemplate {
			return record(false)
		}
	}
	page, err := s.Reader.PageContentByIndexContext(ctx, index)
	if err != nil {
		return false
	}
	links, err := s.Renderer.PageOpenLinksContext(ctx, page)
	return record(err == nil && len(links) > 0)
}

// pageInfosAt 获取指定页面的真实尺寸，超大文档先精确预读首页尺寸并以众数作为未探测页占位，大页数首屏按需探测打开动作
// 入参: indexes 页面索引，nil表示完整列表
// 返回: []pageInfo 独立页面信息列表
func (s *session) pageInfosAt(indexes []int) []pageInfo {
	ctx := s.outputContext()
	count := len(s.doc.Pages.Page)
	if indexes != nil {
		count = len(indexes)
	}
	if indexes == nil && count > largeDocLazyPageSizeThreshold {
		if defaultBox, err := s.Renderer.PageBoxContext(ctx, &ofdgo.PageContent{Area: s.doc.CommonData.PageArea}); err == nil && defaultBox.W > 0 && defaultBox.H > 0 {
			eager := min(largeDocEagerPageCount, count)
			var pendingPages []ofdgo.Page
			var pendingIndexes []int
			for index := range eager {
				if !s.loadBoxCache(index).valid {
					pendingPages = append(pendingPages, s.doc.Pages.Page[index])
					pendingIndexes = append(pendingIndexes, index)
				}
			}
			if len(pendingPages) > 0 {
				if areas, err := s.Reader.PageAreasContext(ctx, pendingPages); err == nil {
					for i, area := range areas {
						_, _ = s.pageBox(pendingIndexes[i], &ofdgo.PageContent{Area: area})
					}
				}
			}
			fallbackBox := defaultBox
			counts := make(map[pageSize]int, eager)
			bestCount := 0
			for index := range eager {
				if cached := s.loadBoxCache(index); cached.valid && cached.box.W > 0 && cached.box.H > 0 {
					key := pageSize{Width: cached.box.W, Height: cached.box.H}
					counts[key]++
					if counts[key] > bestCount {
						bestCount = counts[key]
						fallbackBox = cached.box
					}
				}
			}
			pages := make([]pageInfo, count)
			for index := range count {
				page := s.doc.Pages.Page[index]
				box := fallbackBox
				if cached := s.loadBoxCache(index); cached.valid {
					box = cached.box
				}
				hasOpen := false
				if index == 0 || s.loadOpenActionCache(index) != 0 || s.hasCachedPage(index) {
					hasOpen = s.pageHasOpenAction(index)
				}
				pages[index] = pageInfo{Index: index, ID: page.ID, Width: box.W, Height: box.H, HasOpenAction: hasOpen}
			}
			return pages
		}
	}
	var pendingPages []ofdgo.Page
	var pendingIndexes []int
	var seenPending map[int]bool
	for position := range count {
		index := position
		if indexes != nil {
			index = indexes[position]
		}
		if !s.loadBoxCache(index).valid {
			if indexes != nil {
				if seenPending[index] {
					continue
				}
				if seenPending == nil {
					seenPending = make(map[int]bool, count)
				}
				seenPending[index] = true
			}
			pendingPages = append(pendingPages, s.doc.Pages.Page[index])
			pendingIndexes = append(pendingIndexes, index)
		}
	}
	if len(pendingPages) > 1 {
		if areas, err := s.Reader.PageAreasContext(ctx, pendingPages); err == nil {
			for i, area := range areas {
				_, _ = s.pageBox(pendingIndexes[i], &ofdgo.PageContent{Area: area})
			}
		}
	}
	pages := make([]pageInfo, count)
	for position := range pages {
		index := position
		if indexes != nil {
			index = indexes[position]
		}
		page := s.doc.Pages.Page[index]
		cached := s.loadBoxCache(index)
		box := cached.box
		if !cached.valid {
			if area, err := s.Reader.PageAreaContext(ctx, page); err == nil {
				box, _ = s.pageBox(index, &ofdgo.PageContent{Area: area})
			}
		}
		hasOpen := false
		if indexes != nil || count <= largeDocLazyPageThreshold || index == 0 || s.loadOpenActionCache(index) != 0 || s.hasCachedPage(index) {
			hasOpen = s.pageHasOpenAction(index)
		}
		pages[position] = pageInfo{Index: index, ID: page.ID, Width: box.W, Height: box.H, HasOpenAction: hasOpen}
	}
	return pages
}

// cachedPage 从共享LRU缓存读取指定页面内容
// 入参: index 页面索引
// 返回: *ofdgo.PageContent 页面内容, bool 是否命中
func (s *session) cachedPage(index int) (*ofdgo.PageContent, bool) {
	if s == nil || s.pageCache == nil {
		return nil, false
	}
	return s.pageCache.get(index)
}

// hasCachedPage 检查指定页面是否位于共享LRU缓存中
// 入参: index 页面索引
// 返回: bool 是否已缓存
func (s *session) hasCachedPage(index int) bool {
	if s == nil || s.pageCache == nil {
		return false
	}
	return s.pageCache.has(index)
}

// invalidatePageCache 失效指定页面的共享内容、文字、尺寸缓存及打开动作标记
// 入参: index 页面索引
func (s *session) invalidatePageCache(index int) {
	if s == nil {
		return
	}
	if s.pageCache != nil {
		s.pageCache.delete(index)
	}
	if s.textCache != nil {
		s.textCache.Delete(index)
	}
	s.lockPageMeta()
	if index >= 0 && index < len(s.boxCache) {
		s.boxCache[index] = pageBoxInfo{}
	}
	if index >= 0 && index < len(s.openActionCache) {
		s.openActionCache[index] = 0
	}
	s.unlockPageMeta()
}

// pageContent 读取页面并在共享有界LRU缓存中保留最近解析结果
// 入参: index 页面索引
// 返回: *ofdgo.PageContent 页面内容, error 错误信息
func (s *session) pageContent(index int) (*ofdgo.PageContent, error) {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	s.restoreCaches()
	if page, ok := s.cachedPage(index); ok {
		return page, nil
	}
	page, err := s.Reader.PageContentByIndexContext(s.outputContext(), index)
	if err != nil {
		return nil, err
	}
	s.cachePageContent(index, page)
	return page, nil
}

// cachePageContent 将页面内容写入跨工作会话共享的有界LRU缓存
// 入参: index 页面索引, page 页面内容
func (s *session) cachePageContent(index int, page *ofdgo.PageContent) {
	if s == nil || page == nil {
		return
	}
	if s.pageCache == nil {
		s.pageCache = newSharedPageCache(sessionPageCacheBytes)
	}
	s.pageCache.put(index, page)
}

// pageBox 获取页面物理区域并写入跨工作会话共享缓存
// 入参: index 页面索引, page 页面内容
// 返回: ofdgo.Box 页面物理区域, error 错误信息
func (s *session) pageBox(index int, page *ofdgo.PageContent) (ofdgo.Box, error) {
	if s == nil || s.doc == nil || index < 0 || index >= len(s.doc.Pages.Page) {
		return ofdgo.Box{}, fmt.Errorf("page index %d out of range", index)
	}
	s.rlockPageMeta()
	if len(s.boxCache) == len(s.doc.Pages.Page) && s.boxCache[index].valid {
		box := s.boxCache[index].box
		s.runlockPageMeta()
		return box, nil
	}
	s.runlockPageMeta()
	if page == nil {
		area, err := s.Reader.PageAreaContext(s.outputContext(), s.doc.Pages.Page[index])
		if err != nil {
			return ofdgo.Box{}, err
		}
		page = &ofdgo.PageContent{Area: area}
	}
	box, err := s.Renderer.PageBoxContext(s.outputContext(), page)
	if err != nil {
		return ofdgo.Box{}, err
	}
	s.lockPageMeta()
	if len(s.boxCache) != len(s.doc.Pages.Page) {
		s.boxCache = make([]pageBoxInfo, len(s.doc.Pages.Page))
	}
	s.boxCache[index] = pageBoxInfo{box: box, valid: true}
	s.unlockPageMeta()
	return box, nil
}

// encryptionInfo 获取当前文档的保存策略，不包含凭据
// 返回: encryptionInfo 加密状态
func (s *session) encryptionInfo() encryptionInfo {
	info := s.Reader.Encryption()
	if s.editor != nil {
		info = s.editor.Encryption()
	}
	if !info.Encrypted && s.sourceEncryptedCert && !s.editorEncryptionSet {
		return encryptionInfo{Encrypted: true, Method: "1.1.2", Methods: []string{"1.1.2"}, Layers: 1, SourceCertOnly: true, SourceCertReencrypt: s.sourceCertReencrypt}
	}
	return encryptionInfo{Encrypted: info.Encrypted, Method: info.Method, Methods: info.Methods, Users: info.Users, Layers: info.Layers, PolicyRequired: info.PolicyRequired}
}

// outputContext 返回当前会话绑定的可取消上下文，未设置时返回背景上下文
// 返回: context.Context 操作上下文
func (s *session) outputContext() context.Context {
	if s != nil && s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// attachmentInfos 按当前编辑态过滤并读取文档附件摘要
// 入参: ctx 取消上下文
// 返回: []attachmentInfo 附件列表, string 非取消读取错误文本, error 取消错误
func (s *session) attachmentInfos(ctx context.Context) ([]attachmentInfo, string, error) {
	attachments, err := s.Reader.AttachmentsContext(ctx)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, "", err
		}
		return nil, err.Error(), nil
	}
	infos := make([]attachmentInfo, 0, len(attachments))
	for _, attachment := range attachments {
		if attachment.Visible || s.editing {
			infos = append(infos, attachmentInfo{
				ID:       attachment.ID,
				Name:     attachment.Name,
				Format:   attachment.Format,
				Size:     attachment.Size,
				FileName: attachment.FileName(),
				Visible:  attachment.Visible,
			})
		}
	}
	return infos, "", nil
}

// detailsContext 获取文档标引、附件、可取消验签及声明字体信息
// 入参: ctx 取消上下文
// 返回: documentDetails 文档补充信息, error 取消错误
func (s *session) detailsContext(ctx context.Context) (documentDetails, error) {
	if err := ctx.Err(); err != nil {
		return documentDetails{}, err
	}
	info := documentDetails{
		Permissions:        s.permissionsInfo(),
		VPreferences:       cloneWebUIVPreferences(s.doc.VPreferences),
		Fonts:              []ofdgo.FontInfo{},
		Signatures:         []signatureInfo{},
		ImportedSignatures: slices.Clone(s.importedSignatures),
		EditVersion:        s.currentEditRevision(),
	}
	if len(s.xlsxSheets) > 0 && !s.editing && s.editor == nil {
		info.XLSXSheets = slices.Clone(s.xlsxSheets)
	}
	if structures, err := s.Reader.StructureContext(ctx); err == nil {
		info.Structures = structures
	} else if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return documentDetails{}, err
	} else {
		info.StructureError = err.Error()
	}
	if err := ctx.Err(); err != nil {
		return documentDetails{}, err
	}
	attachments, attachErr, err := s.attachmentInfos(ctx)
	if err != nil {
		return documentDetails{}, err
	}
	info.Attachments = attachments
	info.AttachmentError = attachErr
	if err := ctx.Err(); err != nil {
		return documentDetails{}, err
	}
	if signatures, err := s.signatureInfosContext(ctx); err == nil {
		if signatures != nil {
			info.Signatures = signatures
		}
	} else if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return documentDetails{}, err
	} else {
		info.SignatureError = err.Error()
	}
	info.SignatureCount = len(info.Signatures)
	info.OFDSignatureProtected = s.ofdSignatureProtectedContext(ctx)
	if err := ctx.Err(); err != nil {
		return documentDetails{}, err
	}
	if fonts, err := s.Renderer.DeclaredFontInfos(); err == nil {
		s.localizeFontInfos(fonts)
		if fonts != nil {
			info.Fonts = fonts
		}
		info.FontCount = len(fonts)
	}
	return info, ctx.Err()
}

// hasSignatureCandidates 零额外I/O判断包内存元数据中是否声明了签名入口或历史版本
// 返回: bool 是否可能存在签名
func (s *session) hasSignatureCandidates() bool {
	if s == nil || s.Reader == nil {
		return false
	}
	for _, body := range s.Reader.OFD().DocBody {
		if strings.TrimSpace(body.Signatures) != "" {
			return true
		}
		if body.Versions != nil && len(body.Versions.Version) > 0 {
			return true
		}
	}
	return false
}

// hasDeclaredSignatures 零额外I/O判断包内存元数据中是否显式声明了签名列表入口
// 返回: bool 是否声明了签名入口
func (s *session) hasDeclaredSignatures() bool {
	if s == nil || s.Reader == nil {
		return false
	}
	for _, body := range s.Reader.OFD().DocBody {
		if strings.TrimSpace(body.Signatures) != "" {
			return true
		}
	}
	return false
}

// ofdSignatureProtectedContext 探测并缓存当前会话的OFD.xml入口是否受签名保护
// 入参: ctx 取消上下文
// 返回: bool 是否受签名保护
func (s *session) ofdSignatureProtectedContext(ctx context.Context) bool {
	if s.ofdProtectedRead {
		return s.ofdProtected
	}
	if !s.hasSignatureCandidates() {
		s.ofdProtected = false
		s.ofdProtectedRead = true
		return false
	}
	protected, err := s.Reader.OFDEntrySignatureProtected(ctx)
	if err == nil || ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		s.ofdProtected = protected
		s.ofdProtectedRead = true
	}
	return s.ofdProtected
}

// signatureInfosContext 在可取消上下文中执行当前文档验签，取消时不缓存未完成状态
// 入参: ctx 取消上下文
// 返回: []signatureInfo 签名验证信息, error 验证或取消错误
func (s *session) signatureInfosContext(ctx context.Context) ([]signatureInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.signaturesRead {
		return s.signatures, s.signatureError
	}
	if !s.hasSignatureCandidates() {
		s.signaturesRead = true
		s.signatures = []signatureInfo{}
		return s.signatures, nil
	}
	reports, err := s.Reader.VerifyDocumentSignaturesContext(ctx, s.Reader.DocumentIndex(), ofdgo.WithSignatureCompatibility(s.Renderer.Compatibility()))
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		s.signaturesRead = true
		s.signatureError = err
		return nil, err
	}
	infos := make([]signatureInfo, 0, len(reports))
	for _, report := range reports {
		infos = append(infos, s.signatureInfo(report))
	}
	s.signaturesRead = true
	s.signatures = infos
	return infos, nil
}

// signatureInfo 转换签名验证信息
// 入参: report 签名验证报告
// 返回: signatureInfo 签名验证信息
func (s *session) signatureInfo(report ofdgo.SignatureVerifyReport) signatureInfo {
	status := signatureReportStatus(report)
	dateTime := report.SignatureDateTime
	if !report.SignatureTime.IsZero() {
		dateTime = report.SignatureTime.Format(time.RFC3339Nano)
	}
	checked, passed := signatureReferenceCounts(report.References)
	info := signatureInfo{
		DocIndex:             report.DocIndex,
		VersionID:            report.VersionID,
		DocRoot:              report.DocRoot,
		ID:                   report.ID,
		Type:                 string(report.Type),
		Status:               status,
		IntegrityValid:       report.IntegrityValid(),
		TrustedValid:         report.TrustedValid(),
		Error:                signatureReportError(report),
		Signer:               signatureSigner(report),
		SignatureDateTime:    dateTime,
		SealName:             report.SealInfo.Name,
		Provider:             report.Provider.ProviderName,
		Company:              report.Provider.Company,
		SealType:             report.SealType,
		SealID:               report.SealInfo.ID,
		SealVendor:           report.SealInfo.VendorID,
		SealVersion:          report.SealInfo.Version,
		SealCreateTime:       securityTime(report.SealInfo.CreateTime),
		SealValidStart:       securityTime(report.SealInfo.ValidStart),
		SealValidEnd:         securityTime(report.SealInfo.ValidEnd),
		Version:              report.Provider.Version,
		SignSubject:          report.SignCert.Subject,
		SignIssuer:           report.SignCert.Issuer,
		SignSerial:           report.SignCert.SerialNumber,
		SignNotBefore:        securityTime(report.SignCert.NotBefore),
		SignNotAfter:         securityTime(report.SignCert.NotAfter),
		SealSubject:          report.SealCert.Subject,
		SealNotBefore:        securityTime(report.SealCert.NotBefore),
		SealNotAfter:         securityTime(report.SealCert.NotAfter),
		SignatureMethod:      report.SignatureMethod,
		DigestMethod:         report.DigestMethod,
		DigestOK:             report.DigestOK,
		ReferenceCount:       len(report.References),
		ReferenceChecked:     checked,
		ReferencePassed:      passed,
		FailedReferences:     signatureFailedReferences(report.References),
		Stamps:               s.signatureStampInfos(report.StampPositions),
		DataHashChecked:      report.DataHashChecked,
		DataHashOK:           report.DataHashOK,
		SignedValueChecked:   report.SignedValueChecked,
		SignedValueOK:        report.SignedValueOK,
		CertChecked:          report.CertChecked,
		CertOK:               report.CertOK,
		CertTimeChecked:      report.CertTimeChecked,
		CertTimeOK:           report.CertTimeOK,
		CertTrustChecked:     report.CertTrustChecked,
		CertTrustOK:          report.CertTrustOK,
		CertTrustError:       report.CertTrustError,
		SignatureTimeChecked: report.SignatureTimeChecked,
		SignatureTimeOK:      report.SignatureTimeOK,
		SealChecked:          report.SealChecked,
		SealOK:               report.SealOK,
		SealMatchChecked:     report.SealMatchChecked,
		SealMatchOK:          report.SealMatchOK,
		SealTimeChecked:      report.SealTimeChecked,
		SealTimeOK:           report.SealTimeOK,
		SealCertTimeChecked:  report.SealCertTimeChecked,
		SealCertTimeOK:       report.SealCertTimeOK,
		CoverageChecked:      report.CoverageChecked,
		CoverageOK:           report.CoverageOK,
		CoverageError:        report.CoverageError,
		CoveredFiles:         report.CoveredFiles,
		UncoveredFiles:       report.UncoveredFiles,
		PolicyChecked:        report.PolicyChecked,
		PolicyOK:             report.PolicyOK,
		PolicyError:          report.PolicyError,
		TimestampChecked:     report.TimestampChecked,
		TimestampOK:          report.TimestampOK,
		RevocationChecked:    report.RevocationChecked,
		RevocationOK:         report.RevocationOK,
	}
	for _, stamp := range report.Timestamps {
		info.Timestamps = append(info.Timestamps, timestampInfo{
			Time: securityTime(stamp.Time), Signer: cmp.Or(stamp.Signer.CommonName, stamp.Signer.Subject),
			PolicyOID: stamp.PolicyOID, SerialNumber: stamp.SerialNumber, Valid: stamp.Valid,
			BindingChecked: stamp.BindingChecked, BindingOK: stamp.BindingOK,
			SignedValueChecked: stamp.SignedValueChecked, SignedValueOK: stamp.SignedValueOK,
			CertTrustChecked: stamp.CertTrustChecked, CertTrustOK: stamp.CertTrustOK,
			CertTimeChecked: stamp.CertTimeChecked, CertTimeOK: stamp.CertTimeOK, Error: stamp.Error,
		})
	}
	for _, revocation := range report.Revocations {
		info.Revocations = append(info.Revocations, revocationInfo{
			Subject: revocation.Certificate.Subject, Source: revocation.Source, Status: revocation.Status,
			Checked: revocation.Checked, OK: revocation.OK, ThisUpdate: securityTime(revocation.ThisUpdate),
			NextUpdate: securityTime(revocation.NextUpdate), RevokedAt: securityTime(revocation.RevokedAt), Error: revocation.Error,
		})
	}
	return info
}

// signatureStampInfos 转换签名外观位置并对齐视口原点
// 入参: positions 签名外观位置
// 返回: []signatureStampInfo 签名外观信息
func (s *session) signatureStampInfos(positions []ofdgo.SignatureStampPosition) []signatureStampInfo {
	infos := make([]signatureStampInfo, 0, len(positions))
	for _, position := range positions {
		x, y := position.Box.X, position.Box.Y
		if position.Page > 0 {
			if box, err := s.pageBox(position.Page-1, nil); err == nil {
				x -= box.X
				y -= box.Y
			}
		}
		infos = append(infos, signatureStampInfo{
			ID:       position.ID,
			Page:     position.Page,
			PageID:   position.PageID,
			Boundary: position.Boundary,
			X:        x,
			Y:        y,
			Width:    position.Box.W,
			Height:   position.Box.H,
		})
	}
	return infos
}

// get 获取指定页且页面边框与局部资源摘要一致的只读几何缓存快照并刷新访问顺序
// 入参: index 页面索引, pageBox 页面物理边界框, pageResDigest 页面局部资源摘要
// 返回: *editorPageObjectCache 命中快照，未命中返回nil
func (c *editorObjectCache) get(index int, pageBox ofdgo.Box, pageResDigest [32]byte) *editorPageObjectCache {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.pages[index]
	if entry == nil || entry.pageBox != pageBox || entry.pageResDigest != pageResDigest {
		return nil
	}
	c.touchLocked(index)
	return entry
}

// set 更新指定页几何快照并按字节预算LRU策略淘汰最久未访问页
// 入参: index 页面索引, entry 新的不可变几何快照
func (c *editorObjectCache) set(index int, entry *editorPageObjectCache) {
	if c == nil || entry == nil || len(entry.entries) == 0 {
		return
	}
	entry.bytes = estimateEditorPageCacheBytes(entry)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxBytes <= 0 {
		c.maxBytes = editorObjectCacheBytes
	}
	if prev := c.pages[index]; prev != nil {
		c.totalBytes -= prev.bytes
		c.pages[index] = entry
		c.totalBytes += entry.bytes
		c.touchLocked(index)
	} else {
		c.pages[index] = entry
		c.totalBytes += entry.bytes
		if c.snapshots[index] == nil {
			c.order = append(c.order, index)
		} else {
			c.touchLocked(index)
		}
	}
	c.evictLocked(index)
}

// getPageSnapshot 按修订版、注解开关与页面资源摘要读取整页编辑对象快照副本
// 入参: index 页面索引, revision 编辑器修订版, renderAnnotations 是否渲染注解, pageBox 页面边界, pageResDigest 页面资源摘要
// 返回: []any 对象快照副本, bool 是否命中
func (c *editorObjectCache) getPageSnapshot(index int, revision uint64, renderAnnotations bool, pageBox ofdgo.Box, pageResDigest [32]byte) ([]any, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	if !c.tplRevisionSet || c.tplRevision != revision {
		c.mu.Unlock()
		return nil, false
	}
	snap := c.snapshots[index]
	if snap == nil || snap.revision != revision || snap.renderAnnotations != renderAnnotations || snap.pageBox != pageBox || snap.pageResDigest != pageResDigest {
		c.mu.Unlock()
		return nil, false
	}
	c.touchLocked(index)
	objects := snap.objects
	c.mu.Unlock()
	cloned := make([]any, len(objects))
	for i, item := range objects {
		cloned[i] = cloneEditorValue(item)
	}
	return cloned, true
}

// setPageSnapshot 写入指定修订版与页面索引的完整编辑对象快照并按字节预算淘汰旧页
// 入参: index 页面索引, revision 编辑器修订版, renderAnnotations 是否渲染注解, pageBox 页面边界, pageResDigest 页面资源摘要, objects 对象切片
func (c *editorObjectCache) setPageSnapshot(index int, revision uint64, renderAnnotations bool, pageBox ofdgo.Box, pageResDigest [32]byte, objects []any) {
	if c == nil {
		return
	}
	cloned := make([]any, len(objects))
	for i, item := range objects {
		cloned[i] = cloneEditorValue(item)
	}
	cost := estimateEditorObjectsBytes(cloned)
	snap := &editorPageObjectsSnapshot{
		revision:          revision,
		renderAnnotations: renderAnnotations,
		pageBox:           pageBox,
		pageResDigest:     pageResDigest,
		objects:           cloned,
		bytes:             cost,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxBytes <= 0 {
		c.maxBytes = editorObjectCacheBytes
	}
	c.syncTemplateRevisionLocked(revision)
	if c.snapshots == nil {
		c.snapshots = make(map[int]*editorPageObjectsSnapshot)
	}
	if prev := c.snapshots[index]; prev != nil {
		c.totalBytes -= prev.bytes
		c.snapshots[index] = snap
		c.totalBytes += cost
		c.touchLocked(index)
	} else {
		c.snapshots[index] = snap
		c.totalBytes += cost
		if c.pages[index] == nil {
			c.order = append(c.order, index)
		} else {
			c.touchLocked(index)
		}
	}
	c.evictLocked(index)
}

// getDocResDigest 查询指定修订版已缓存的文档级公共资源摘要
// 入参: revision 编辑器修订版
// 返回: [32]byte 资源摘要, bool 是否命中
func (c *editorObjectCache) getDocResDigest(revision uint64) ([32]byte, bool) {
	if c == nil {
		return [32]byte{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.tplRevisionSet || c.tplRevision != revision || !c.docResComputed {
		return [32]byte{}, false
	}
	return c.docResDigest, true
}

// setDocResDigest 缓存指定修订版的文档级公共资源摘要
// 入参: revision 编辑器修订版, digest 资源摘要
func (c *editorObjectCache) setDocResDigest(revision uint64, digest [32]byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncTemplateRevisionLocked(revision)
	c.docResDigest = digest
	c.docResComputed = true
}

// getDrawDigest 查询指定修订版内图层与对象绘制参数组合摘要
// 入参: revision 编辑器修订版, key 绘制参数组合键
// 返回: editorDrawDigestEntry 摘要结果, bool 是否命中
func (c *editorObjectCache) getDrawDigest(revision uint64, key editorDrawDigestKey) (editorDrawDigestEntry, bool) {
	if c == nil {
		return editorDrawDigestEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.tplRevisionSet || c.tplRevision != revision || c.drawDigests == nil {
		return editorDrawDigestEntry{}, false
	}
	entry, ok := c.drawDigests[key]
	return entry, ok
}

// setDrawDigest 缓存指定修订版内图层与对象绘制参数组合摘要
// 入参: revision 编辑器修订版, key 绘制参数组合键, entry 摘要结果
func (c *editorObjectCache) setDrawDigest(revision uint64, key editorDrawDigestKey, entry editorDrawDigestEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncTemplateRevisionLocked(revision)
	if c.drawDigests == nil {
		c.drawDigests = make(map[editorDrawDigestKey]editorDrawDigestEntry)
	}
	c.drawDigests[key] = entry
}

// evictLocked 在持锁状态下按LRU顺序淘汰超出字节预算的旧页缓存，保留当前写入页
// 入参: protectIndex 需保留的当前页索引
func (c *editorObjectCache) evictLocked(protectIndex int) {
	for c.totalBytes > c.maxBytes && len(c.order) > 1 {
		victimPos := -1
		for i, pageIdx := range c.order {
			if pageIdx != protectIndex {
				victimPos = i
				break
			}
		}
		if victimPos < 0 {
			return
		}
		victim := c.order[victimPos]
		copy(c.order[victimPos:], c.order[victimPos+1:])
		c.order = c.order[:len(c.order)-1]
		if entry := c.pages[victim]; entry != nil {
			c.totalBytes -= entry.bytes
			delete(c.pages, victim)
		}
		if snap := c.snapshots[victim]; snap != nil {
			c.totalBytes -= snap.bytes
			delete(c.snapshots, victim)
		}
	}
}

// shrinkTo 将编辑态对象缓存字节上限收敛至目标水位并按LRU淘汰旧页条目
// 入参: budget 目标字节上限
func (c *editorObjectCache) shrinkTo(budget int64) {
	if c == nil {
		return
	}
	if budget < 1 {
		budget = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxBytes = budget
	for c.totalBytes > c.maxBytes && len(c.order) > 0 {
		victim := c.order[0]
		copy(c.order[0:], c.order[1:])
		c.order = c.order[:len(c.order)-1]
		if entry := c.pages[victim]; entry != nil {
			c.totalBytes -= entry.bytes
			delete(c.pages, victim)
		}
		if snap := c.snapshots[victim]; snap != nil {
			c.totalBytes -= snap.bytes
			delete(c.snapshots, victim)
		}
	}
}

// restoreBudget 恢复编辑态对象缓存的字节预算上限
// 入参: budget 恢复后的字节预算
func (c *editorObjectCache) restoreBudget(budget int64) {
	if c == nil {
		return
	}
	if budget <= 0 {
		budget = editorObjectCacheBytes
	}
	c.mu.Lock()
	c.maxBytes = budget
	c.mu.Unlock()
}

// delete 移除指定页面的编辑态几何与整页快照缓存条目，避免删空页后旧条目滞留
// 入参: index 页面索引
func (c *editorObjectCache) delete(index int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, hasPage := c.pages[index]
	_, hasSnap := c.snapshots[index]
	if !hasPage && !hasSnap {
		return
	}
	if entry := c.pages[index]; entry != nil {
		c.totalBytes -= entry.bytes
		delete(c.pages, index)
	}
	if snap := c.snapshots[index]; snap != nil {
		c.totalBytes -= snap.bytes
		delete(c.snapshots, index)
	}
	for i, item := range c.order {
		if item == index {
			copy(c.order[i:], c.order[i+1:])
			c.order = c.order[:len(c.order)-1]
			return
		}
	}
}

// touchLocked 在持锁状态下将指定页面索引移至LRU队列尾部
// 入参: index 页面索引
func (c *editorObjectCache) touchLocked(index int) {
	n := len(c.order)
	if n == 0 || c.order[n-1] == index {
		return
	}
	for i, item := range c.order {
		if item == index {
			copy(c.order[i:], c.order[i+1:])
			c.order[n-1] = index
			return
		}
	}
	c.order = append(c.order, index)
}

// syncTemplateRevisionLocked 在持锁状态下同步修订版缓存，修订版变化时清空旧模板、摘要与整页快照缓存
// 入参: revision 当前编辑器修订版
func (c *editorObjectCache) syncTemplateRevisionLocked(revision uint64) {
	if c.tplRevisionSet && c.tplRevision == revision {
		return
	}
	c.tplRevision = revision
	c.tplRevisionSet = true
	c.docResComputed = false
	c.docResDigest = [32]byte{}
	c.drawDigests = make(map[editorDrawDigestKey]editorDrawDigestEntry)
	c.templates = make(map[string][]ofdgo.CompositeMember)
	c.tplFonts = make(map[string]map[string]string)
	for idx, snap := range c.snapshots {
		c.totalBytes -= snap.bytes
		delete(c.snapshots, idx)
		if c.pages[idx] == nil {
			for i, item := range c.order {
				if item == idx {
					copy(c.order[i:], c.order[i+1:])
					c.order = c.order[:len(c.order)-1]
					break
				}
			}
		}
	}
}

// getTemplateMembers 按编辑器修订版与归一化模板标识查询缓存的模板图元切片
// 入参: revision 编辑器修订版, normID 归一化模板标识
// 返回: []ofdgo.CompositeMember 只读模板图元切片, bool 是否命中
func (c *editorObjectCache) getTemplateMembers(revision uint64, normID string) ([]ofdgo.CompositeMember, bool) {
	if c == nil || normID == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.tplRevisionSet || c.tplRevision != revision || c.templates == nil {
		return nil, false
	}
	members, ok := c.templates[normID]
	return members, ok
}

// setTemplateMembers 按编辑器修订版写入模板图元只读副本缓存
// 入参: revision 编辑器修订版, normID 归一化模板标识, members 模板图元切片
func (c *editorObjectCache) setTemplateMembers(revision uint64, normID string, members []ofdgo.CompositeMember) {
	if c == nil || normID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncTemplateRevisionLocked(revision)
	c.templates[normID] = slices.Clone(members)
}

// getTemplateFontName 按编辑器修订版、归一化模板标识与字体标识查询缓存的模板字体名称
// 入参: revision 编辑器修订版, normID 归一化模板标识, fontID 字体资源标识
// 返回: string 字体名称, bool 是否命中
func (c *editorObjectCache) getTemplateFontName(revision uint64, normID, fontID string) (string, bool) {
	if c == nil || normID == "" || fontID == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.tplRevisionSet || c.tplRevision != revision || c.tplFonts == nil {
		return "", false
	}
	fonts := c.tplFonts[normID]
	if fonts == nil {
		return "", false
	}
	name, ok := fonts[fontID]
	return name, ok
}

// setTemplateFontNames 按编辑器修订版增量写入模板字体名称缓存
// 入参: revision 编辑器修订版, normID 归一化模板标识, fonts 字体标识到名称映射
func (c *editorObjectCache) setTemplateFontNames(revision uint64, normID string, fonts map[string]string) {
	if c == nil || normID == "" || len(fonts) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncTemplateRevisionLocked(revision)
	entry := c.tplFonts[normID]
	if entry == nil {
		entry = make(map[string]string, len(fonts))
		c.tplFonts[normID] = entry
	}
	for k, v := range fonts {
		entry[k] = v
	}
}

// get 查询页面并在命中时更新最近访问顺序
// 入参: index 页面索引
// 返回: *ofdgo.PageContent 页面内容, bool 是否命中
func (c *sharedPageCache) get(index int) (*ofdgo.PageContent, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[index]
	if entry == nil {
		return nil, false
	}
	c.touchLocked(entry)
	return entry.page, true
}

// has 检查指定页面是否位于缓存中
// 入参: index 页面索引
// 返回: bool 是否存在
func (c *sharedPageCache) has(index int) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	_, ok := c.entries[index]
	c.mu.Unlock()
	return ok
}

// put 写入页面内容并按内存预算淘汰最久未使用的页面
// 入参: index 页面索引, page 页面内容
func (c *sharedPageCache) put(index int, page *ofdgo.PageContent) {
	if c == nil || page == nil {
		return
	}
	size := estimatePageContentBytes(page)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.budget > 0 && size > c.budget {
		return
	}
	if c.entries == nil {
		c.entries = make(map[int]*pageCacheEntry)
	}
	if entry := c.entries[index]; entry != nil {
		c.bytes -= entry.bytes
		entry.page = page
		entry.bytes = size
		c.bytes += size
		c.touchLocked(entry)
		for len(c.order) > 1 && c.budget > 0 && c.bytes > c.budget {
			c.evictLocked()
		}
		return
	}
	for len(c.order) > 0 && c.budget > 0 && c.bytes+size > c.budget {
		c.evictLocked()
	}
	entry := &pageCacheEntry{index: index, page: page, bytes: size}
	c.entries[index] = entry
	c.order = append(c.order, entry)
	c.bytes += size
}

// delete 移除指定页面的缓存条目
// 入参: index 页面索引
func (c *sharedPageCache) delete(index int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[index]
	if entry == nil {
		return
	}
	delete(c.entries, index)
	c.bytes -= entry.bytes
	for i, item := range c.order {
		if item == entry {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = nil
			c.order = c.order[:len(c.order)-1]
			return
		}
	}
}

// rangeEntries 遍历当前缓存中的所有页面快照
// 入参: fn 遍历回调
func (c *sharedPageCache) rangeEntries(fn func(index int, page *ofdgo.PageContent)) {
	if c == nil || fn == nil {
		return
	}
	c.mu.Lock()
	snapshot := make([]pageCacheEntry, len(c.order))
	for i, entry := range c.order {
		snapshot[i] = *entry
	}
	c.mu.Unlock()
	for _, entry := range snapshot {
		fn(entry.index, entry.page)
	}
}

// touchLocked 在持锁状态下将节点移至最近使用队尾
// 入参: entry 缓存条目
func (c *sharedPageCache) touchLocked(entry *pageCacheEntry) {
	for i, item := range c.order {
		if item == entry {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = entry
			return
		}
	}
}

// shrinkTo 将共享页面缓存预算收敛至目标水位并按LRU淘汰旧页
// 入参: budget 目标字节预算
func (c *sharedPageCache) shrinkTo(budget int64) {
	if c == nil {
		return
	}
	if budget < 1 {
		budget = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.budget = budget
	for c.bytes > c.budget && len(c.order) > 0 {
		c.evictLocked()
	}
}

// restoreBudget 恢复共享页面缓存的字节预算上限
// 入参: budget 恢复后的字节预算
func (c *sharedPageCache) restoreBudget(budget int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.budget = budget
	c.mu.Unlock()
}

// evictLocked 在持锁状态下淘汰最久未使用的队头条目
func (c *sharedPageCache) evictLocked() {
	evicted := c.order[0]
	c.order[0] = nil
	c.order = c.order[1:]
	delete(c.entries, evicted.index)
	c.bytes -= evicted.bytes
}

// Write 将数据块交给浏览器保存
// 入参: data 导出数据
// 返回: int 写入长度, error 错误信息
func (w exportWriter) Write(data []byte) (int, error) {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	size := len(data)
	for len(data) > 0 {
		n := min(len(data), 1<<20)
		if err := awaitExport(ctx, w.write, bytesToJS(data[:n])); err != nil {
			return size - len(data), err
		}
		data = data[n:]
	}
	return size, nil
}

// Close 释放随机读取器持有的平台取消检查资源
// 返回: error 关闭错误
func (r *browserReaderAt) Close() error {
	r.mu.Lock()
	r.closed = true
	r.checkpoint = platformNull()
	stop := r.checkStop
	r.checkStop = nil
	r.checkFn = nil
	r.checkReady = false
	r.slots = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	return nil
}

// ReadAt 按需读取文件片段并定期交付取消检查点
// 入参: data 目标缓冲, offset 文件偏移
// 返回: int 读取字节数, error 读取错误
func (r *browserReaderAt) ReadAt(data []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("negative file offset")
	}
	n := 0
	for len(data) > 0 {
		var checkFn func() error
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return n, os.ErrClosed
		}
		if offset >= r.size {
			r.mu.Unlock()
			return n, io.EOF
		}
		if !r.checkReady && !isNilValue(r.checkpoint) {
			r.checkFn, r.checkStop = newPlatformCheckpoint(r.checkpoint)
			r.checkReady = true
		}
		if r.checkFn != nil && time.Since(r.checked) >= 50*time.Millisecond {
			r.checked = time.Now()
			checkFn = r.checkFn
		}
		r.mu.Unlock()
		if checkFn != nil {
			if err := checkFn(); err != nil {
				return n, err
			}
		}
		copied, err := r.readChunk(data, offset)
		if err != nil {
			return n, err
		}
		n += copied
		offset += int64(copied)
		data = data[copied:]
	}
	return n, nil
}

// readChunk 串行读取并按16槽LRU策略复用256KiB缓存块，仅保留完整读取的内容
// 入参: data 目标缓冲, offset 文件内偏移
// 返回: int 复制字节数, error 读取错误
func (r *browserReaderAt) readChunk(data []byte, offset int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	start := offset / browserReaderChunkSize * browserReaderChunkSize
	for i := range r.slots {
		if r.slots[i].offset == start && len(r.slots[i].data) > 0 {
			r.clock++
			r.slots[i].used = r.clock
			return copy(data, r.slots[i].data[offset-start:]), nil
		}
	}
	size := int(min(int64(browserReaderChunkSize), r.size-start))
	slotIdx := -1
	for i := range r.slots {
		if len(r.slots[i].data) == 0 {
			slotIdx = i
			break
		}
	}
	if slotIdx < 0 {
		if len(r.slots) < browserReaderSlotCount {
			r.slots = append(r.slots, browserReaderSlot{})
			slotIdx = len(r.slots) - 1
		} else {
			slotIdx = 0
			for i := 1; i < len(r.slots); i++ {
				if r.slots[i].used < r.slots[slotIdx].used {
					slotIdx = i
				}
			}
		}
	}
	buffer := r.slots[slotIdx].data
	r.slots[slotIdx].data = nil
	if cap(buffer) < size {
		buffer = make([]byte, size)
	} else {
		buffer = buffer[:size]
	}
	value, err := invokePlatform(r.read, float64(start), size)
	if err != nil {
		return 0, err
	}
	if platformCopyBytes(buffer, value) != size {
		return 0, io.ErrUnexpectedEOF
	}
	r.clock++
	r.slots[slotIdx].offset = start
	r.slots[slotIdx].data = buffer
	r.slots[slotIdx].used = r.clock
	return copy(data, buffer[offset-start:]), nil
}

// Err 按操作间隔检查时间并处理浏览器消息，每次调用均检查已有取消状态
// 返回: error 取消错误
func (c *outputContext) Err() error {
	if c == nil || c.Context == nil {
		return nil
	}
	if err := c.Context.Err(); err != nil {
		return err
	}
	interval := uint32(c.interval) + 1
	if c.interval == 0 {
		interval = 8
	}
	if (c.checks.Add(1)-1)%interval != 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.checked) >= 16*time.Millisecond {
		c.checked = time.Now()
		if c.checkpoint != nil {
			if err := c.checkpoint(); err != nil && c.cancel != nil {
				c.cancel()
			}
		}
	}
	return c.Context.Err()
}

// ensureLock 惰性初始化可取消单槽通道锁，兼容零值构造的渐进导入状态
// 返回: chan struct{} 容量为1的互斥通道
func (p *pendingSource) ensureLock() chan struct{} {
	p.lockOnce.Do(func() {
		if p.lockCh == nil {
			p.lockCh = make(chan struct{}, 1)
		}
	})
	return p.lockCh
}

// lock 获取渐进导入器独占通道锁，支持上下文取消瞬间退出
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (p *pendingSource) lock(ctx context.Context) error {
	ch := p.ensureLock()
	if ctx == nil {
		ch <- struct{}{}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// lockUninterruptible 无取消阻塞获取渐进导入器通道锁，供资源关闭安全清理使用
func (p *pendingSource) lockUninterruptible() {
	p.ensureLock() <- struct{}{}
}

// unlock 释放渐进导入器独占通道锁
func (p *pendingSource) unlock() {
	<-p.ensureLock()
}

// registerBgCancel 登记当前正在执行的后台转换取消句柄并分配独立抢占标记，若已有前台等待者或已关闭则立即中断
// 入参: cancel 后台转换取消回调
// 返回: uint64 取消句柄序号
func (p *pendingSource) registerBgCancel(cancel context.CancelFunc) uint64 {
	p.fgMu.Lock()
	p.bgSeq++
	seq := p.bgSeq
	entry := &pendingBgCancel{cancel: cancel}
	if p.bgCancels == nil {
		p.bgCancels = make(map[uint64]*pendingBgCancel, 2)
	}
	p.bgCancels[seq] = entry
	if p.foregroundWaiters.Load() > 0 || p.closed.Load() {
		if p.foregroundWaiters.Load() > 0 {
			entry.preempted.Store(true)
		}
		if cancel != nil {
			cancel()
		}
	}
	p.fgMu.Unlock()
	return seq
}

// bgPreempted 查询指定序号的后台转换句柄是否曾被前台请求抢占
// 入参: seq 登记时返回的序号
// 返回: bool 是否被前台抢占
func (p *pendingSource) bgPreempted(seq uint64) bool {
	p.fgMu.Lock()
	entry := p.bgCancels[seq]
	preempted := entry != nil && entry.preempted.Load()
	p.fgMu.Unlock()
	return preempted
}

// clearBgCancel 注销指定序号的后台转换取消句柄
// 入参: seq 登记时返回的序号
func (p *pendingSource) clearBgCancel(seq uint64) {
	p.fgMu.Lock()
	delete(p.bgCancels, seq)
	p.fgMu.Unlock()
}

// markClosed 标记渐进外部文档任务已关闭、立即中断在途后台转换并唤醒等待前台让步的Goroutine
func (p *pendingSource) markClosed() {
	p.closed.Store(true)
	p.fgMu.Lock()
	for _, entry := range p.bgCancels {
		if entry != nil && entry.cancel != nil {
			entry.cancel()
		}
	}
	if p.closedCh == nil {
		p.closedCh = make(chan struct{})
	}
	select {
	case <-p.closedCh:
	default:
		close(p.closedCh)
	}
	p.fgMu.Unlock()
	p.pairMu.Lock()
	for _, flight := range p.pairs {
		if flight != nil && flight.cancel != nil {
			flight.cancel()
		}
	}
	p.pairMu.Unlock()
}

// beginForeground 登记前台按需同步页面请求，并立即抢占取消所有在途后台转换句柄
func (p *pendingSource) beginForeground() {
	p.fgMu.Lock()
	if p.foregroundWaiters.Add(1) == 1 {
		p.fgDone = make(chan struct{})
	}
	for _, entry := range p.bgCancels {
		if entry != nil {
			entry.preempted.Store(true)
			if entry.cancel != nil {
				entry.cancel()
			}
		}
	}
	p.fgMu.Unlock()
}

// endForeground 注销前台按需同步请求并在全部完成时唤醒后台转换
func (p *pendingSource) endForeground() {
	p.fgMu.Lock()
	if p.foregroundWaiters.Add(-1) == 0 && p.fgDone != nil {
		close(p.fgDone)
		p.fgDone = nil
	}
	p.fgMu.Unlock()
}

// waitForeground 等待所有前台按需同步请求结束，响应上下文取消及任务关闭
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (p *pendingSource) waitForeground(ctx context.Context) error {
	return p.waitForegroundWake(ctx, nil)
}

// waitForegroundWake 等待前台按需同步请求结束，或在所属单飞任务升级为前台高优时立即唤醒返回
// 入参: ctx 取消上下文, flight 所属单飞任务
// 返回: error 取消错误
func (p *pendingSource) waitForegroundWake(ctx context.Context, flight *sourcePairFlight) error {
	for p.foregroundWaiters.Load() > 0 {
		if p.closed.Load() {
			return context.Canceled
		}
		var wake <-chan struct{}
		if flight != nil {
			var promoted bool
			wake, promoted = flight.wakeChan(&p.pairMu)
			if promoted {
				return ctx.Err()
			}
		}
		p.fgMu.Lock()
		if p.closed.Load() {
			p.fgMu.Unlock()
			return context.Canceled
		}
		done := p.fgDone
		if p.closedCh == nil {
			p.closedCh = make(chan struct{})
		}
		closedCh := p.closedCh
		p.fgMu.Unlock()
		if done == nil {
			return ctx.Err()
		}
		select {
		case <-done:
		case <-wake:
			return ctx.Err()
		case <-closedCh:
			return context.Canceled
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if p.closed.Load() {
		return context.Canceled
	}
	return ctx.Err()
}

// wakeChan 返回等待单飞任务升级为前台高优的通知Channel，已为高优时直接返回true
// 入参: mu 保护单飞表与通知Channel的互斥锁
// 返回: <-chan struct{} 升级唤醒Channel, bool 当前是否已升级为前台高优
func (f *sourcePairFlight) wakeChan(mu *sync.Mutex) (<-chan struct{}, bool) {
	if f == nil {
		return nil, false
	}
	mu.Lock()
	defer mu.Unlock()
	if f.fgWaiters.Load() > 0 {
		return nil, true
	}
	if f.promoteCh == nil {
		f.promoteCh = make(chan struct{})
	}
	return f.promoteCh, false
}

// addForegroundLocked 在持有pairMu时登记前台等待者并立即唤醒正在礼让等待的后台单飞任务
func (f *sourcePairFlight) addForegroundLocked() {
	f.fgWaiters.Add(1)
	if f.promoteCh != nil {
		close(f.promoteCh)
		f.promoteCh = nil
	}
}

// getFor 按批次键查询已缓存的只读字体文件系统并登记调用方引擎引用
// 入参: owner 业务引擎, key 批次字体缓存键
// 返回: *ofdgo.FontFS 命中的只读字体文件系统，未命中为nil
func (c *batchFontCache) getFor(owner *businessEngine, key string) *ofdgo.FontFS {
	if key == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fsys := c.byKey[key]
	if fsys != nil && owner != nil {
		c.addOwnerLocked(owner, key)
	}
	return fsys
}

// getOrBuild 按内容摘要复用或构建只读字体文件系统，并可选绑定批次键与调用方引擎
// 入参: owner 业务引擎, key 批次字体缓存键，可为空, fonts 字体文件列表
// 返回: *ofdgo.FontFS 只读字体文件系统
func (c *batchFontCache) getOrBuild(owner *businessEngine, key string, fonts []ofdgo.FontFile) *ofdgo.FontFS {
	if len(fonts) == 0 {
		return emptyBatchFontFS
	}
	hash := sha256.New()
	var length [8]byte
	for _, font := range fonts {
		binary.LittleEndian.PutUint64(length[:], uint64(len(font.Name)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(font.Name))
		binary.LittleEndian.PutUint64(length[:], uint64(len(font.Data)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write(font.Data)
	}
	var digest [32]byte
	hash.Sum(digest[:0])
	c.mu.Lock()
	if existing, ok := c.byHash[digest]; ok {
		c.bindKeyLocked(owner, key, digest, existing)
		c.mu.Unlock()
		return existing
	}
	c.mu.Unlock()
	built := ofdgo.NewFontFS(fonts)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.byHash[digest]; ok {
		c.bindKeyLocked(owner, key, digest, existing)
		return existing
	}
	c.evictLocked(batchFontCacheLimit - 1)
	c.order = append(c.order, digest)
	c.byHash[digest] = built
	c.bindKeyLocked(owner, key, digest, built)
	return built
}

// release 显式释放批次键绑定，无其他引用时同步回收对应摘要缓存
// 入参: key 批次字体缓存键
func (c *batchFontCache) release(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseLocked(key)
}

// releaseOwner 注销单个引擎对批次键的持有，全部关联引擎退出时兜底清理缓存
// 入参: owner 业务引擎, key 批次字体缓存键
func (c *batchFontCache) releaseOwner(owner *businessEngine, key string) {
	if owner == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set := c.owners[key]
	if set == nil {
		return
	}
	delete(set, owner)
	if len(set) == 0 {
		c.releaseLocked(key)
	}
}

// addOwnerLocked 在持锁状态下为批次键登记引擎持有者
// 入参: owner 业务引擎, key 批次字体缓存键
func (c *batchFontCache) addOwnerLocked(owner *businessEngine, key string) {
	if owner == nil || key == "" {
		return
	}
	if c.owners == nil {
		c.owners = make(map[string]map[*businessEngine]struct{})
	}
	set := c.owners[key]
	if set == nil {
		set = make(map[*businessEngine]struct{})
		c.owners[key] = set
	}
	set[owner] = struct{}{}
}

// releaseLocked 在持锁状态下移除批次键并在无引用时回收摘要缓存
// 入参: key 批次字体缓存键
func (c *batchFontCache) releaseLocked(key string) {
	delete(c.owners, key)
	digest, ok := c.keys[key]
	delete(c.keys, key)
	delete(c.byKey, key)
	if !ok {
		return
	}
	if count := c.refs[digest] - 1; count > 0 {
		c.refs[digest] = count
		return
	}
	delete(c.refs, digest)
	delete(c.byHash, digest)
	for i, item := range c.order {
		if item == digest {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.evictLocked(batchFontCacheLimit)
}

// bindKeyLocked 在持锁状态下绑定批次键并维护摘要引用计数与持有者集合
// 入参: owner 业务引擎, key 批次字体缓存键, digest 内容摘要, fsys 只读字体文件系统
func (c *batchFontCache) bindKeyLocked(owner *businessEngine, key string, digest [32]byte, fsys *ofdgo.FontFS) {
	if key == "" {
		return
	}
	if old, exists := c.keys[key]; exists {
		if old == digest {
			c.byKey[key] = fsys
			c.addOwnerLocked(owner, key)
			return
		}
		if count := c.refs[old] - 1; count > 0 {
			c.refs[old] = count
		} else {
			delete(c.refs, old)
		}
	}
	c.byKey[key] = fsys
	c.keys[key] = digest
	c.refs[digest]++
	c.addOwnerLocked(owner, key)
}

// evictLocked 在持锁状态下按FIFO淘汰无活跃批次绑定的摘要缓存直至不超过上限
// 入参: limit 目标保留条目上限
func (c *batchFontCache) evictLocked(limit int) {
	for len(c.order) > limit {
		evicted := false
		for i, digest := range c.order {
			if c.refs[digest] > 0 {
				continue
			}
			c.order = append(c.order[:i], c.order[i+1:]...)
			delete(c.byHash, digest)
			evicted = true
			break
		}
		if !evicted {
			return
		}
	}
}

// effectiveHistoryLimit 返回当前生效的撤销历史上限，显式设为0时禁用历史记录
// 返回: int 撤销历史上限
func (e *businessEngine) effectiveHistoryLimit() int {
	if e.historyLimitSet {
		return e.historyLimit
	}
	return 100
}

// takeSaveSnapshot 原子取出并置空已准备的保存快照，防止并发重复读取
// 返回: *ofdgo.Editor 保存快照，未准备时为nil
func (e *businessEngine) takeSaveSnapshot() *ofdgo.Editor {
	snapshot, _, sourcePwd, _ := e.takeSaveSnapshotWithMeta()
	clear(sourcePwd)
	return snapshot
}

// takeSaveSnapshotWithMeta 原子取出并置空已准备保存快照、源证书加密标记、源口令副本与渲染配置快照
// 返回: *ofdgo.Editor 保存快照, bool 是否为仅外部Office证书加密源, []byte 源口令副本, snapshotRenderConfig 渲染配置快照
func (e *businessEngine) takeSaveSnapshotWithMeta() (*ofdgo.Editor, bool, []byte, snapshotRenderConfig) {
	e.saveMu.Lock()
	snapshot := e.saveSnapshot
	sourceCert := e.saveSnapshotSourceCert
	sourcePwd := e.saveSnapshotSourcePwd
	renderCfg := e.saveSnapshotRender
	e.saveSnapshot = nil
	e.saveSnapshotSourceCert = false
	e.saveSnapshotSourcePwd = nil
	e.saveSnapshotRender = snapshotRenderConfig{}
	e.saveMu.Unlock()
	return snapshot, sourceCert, sourcePwd, renderCfg
}

// setSaveSnapshot 原子替换保存快照并释放此前尚未写出的旧快照
// 入参: snapshot 新保存快照
func (e *businessEngine) setSaveSnapshot(snapshot *ofdgo.Editor) {
	sourceCert := e.currentSession != nil && e.currentSession.sourceEncryptedCert && !e.editorEncryptionSet && !e.currentSession.editorEncryptionSet && len(e.sourcePassword) == 0 && (snapshot == nil || !snapshot.Encryption().Encrypted)
	sourcePwd := slices.Clone(e.effectiveKeepPassword())
	var renderCfg snapshotRenderConfig
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		dirs, sources := e.currentSession.Renderer.FontSources()
		renderCfg = snapshotRenderConfig{
			fontDirs:          slices.Clone(dirs),
			fontFS:            slices.Clone(sources),
			backends:          e.currentSession.Renderer.Backends(),
			compatibility:     e.currentSession.Renderer.Compatibility(),
			renderAnnotations: e.currentSession.Renderer.RenderAnnotations(),
			hasConfig:         true,
		}
	}
	e.saveMu.Lock()
	previous := e.saveSnapshot
	prevPwd := e.saveSnapshotSourcePwd
	e.saveSnapshot = snapshot
	e.saveSnapshotSourceCert = sourceCert
	e.saveSnapshotSourcePwd = sourcePwd
	e.saveSnapshotRender = renderCfg
	e.saveMu.Unlock()
	clear(prevPwd)
	if previous != nil && previous != snapshot {
		_ = previous.Close()
	}
}

// closeSaveSnapshot 原子清理并关闭尚未写出的保存快照
func (e *businessEngine) closeSaveSnapshot() {
	if snapshot := e.takeSaveSnapshot(); snapshot != nil {
		_ = snapshot.Close()
	}
}

// closeCurrentEditor 关闭并清空当前文档编辑器及其字体缓存引用
// 返回: error 关闭错误
func (e *businessEngine) closeCurrentEditor() error {
	editor := e.currentEditor
	e.currentEditor = nil
	e.setEditorPassword(nil)
	e.editorEncryptionSet = false
	e.editorFontOwner = nil
	e.editorFontFS = nil
	e.editorSourceFS = nil
	e.editorFontDirs = nil
	e.editorFontSynced = false
	if e.currentSession != nil && e.currentSession.editor == editor {
		e.currentSession.editor = nil
		e.currentSession.editorEncryptionSet = false
	}
	if editor != nil {
		return editor.Close()
	}
	return nil
}

// clearPortableObjects 关闭并清理跨文档剪贴板持有的临时选区编辑器
func (e *businessEngine) clearPortableObjects() {
	if e.portableObjects != nil && e.portableObjects.packet != nil {
		_ = e.portableObjects.packet.Close()
		e.portableObjects.packet = nil
	}
	e.portableObjects = nil
}

// releaseBatchFonts 注销当前引擎对批量字体缓存的持有，全部关联引擎关闭时兜底回收内存
func (e *businessEngine) releaseBatchFonts() {
	key := e.batchFontKey
	e.batchFontKey = ""
	e.batchFontFS = nil
	if key != "" {
		sharedBatchFonts.releaseOwner(e, key)
	}
}

// renderBackends 返回库提供的内置后端能力
// 入参: args 浏览器参数
// 返回: any 后端能力, error 错误信息
func (e *businessEngine) renderBackends(args []platformValue) (any, error) {
	return ofdgo.RenderBackendInfos(), nil
}

// safeCall 调用浏览器回调并转换异常
// 入参: fn 回调函数, args 回调参数
// 返回: any 回调结果, error 错误信息
func (e *businessEngine) safeCall(fn func([]platformValue) (any, error), args []platformValue) (data any, err error) {
	defer func() {
		if r := recover(); r != nil {
			if failure, ok := r.(error); ok {
				err = failure
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	return fn(args)
}

// detectDocumentFormat 通过库按需识别输入，不加载或替换文档会话
// 入参: args 随机读取回调、文件大小及检查点
// 返回: any 格式标识, error 读取或识别错误
func (e *businessEngine) detectDocumentFormat(args []platformValue) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("missing detection arguments")
	}
	reader := &browserReaderAt{read: args[0], size: int64(args[1].Float()), checkpoint: args[2]}
	defer reader.Close()
	input, err := ofdgo.NewInput(reader, reader.size)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	return ofdgo.DetectFormat(input, ofdgo.WithCompatibility(e.compatibility))
}

// setSourcePassword 更新当前会话缓存的源文档解密口令并清零旧缓冲
// 入参: password 新口令切片，空切片清除缓存
func (e *businessEngine) setSourcePassword(password []byte) {
	clear(e.sourcePassword)
	if len(password) > 0 {
		e.sourcePassword = slices.Clone(password)
	} else {
		e.sourcePassword = nil
	}
}

// setEditorPassword 更新当前编辑器保存策略口令副本并清零旧缓冲
// 入参: password 新口令切片，空切片清除缓存
func (e *businessEngine) setEditorPassword(password []byte) {
	clear(e.editorPassword)
	if len(password) > 0 {
		e.editorPassword = slices.Clone(password)
	} else {
		e.editorPassword = nil
	}
}

// effectiveKeepPassword 返回当前文档用于keepPassword导出的有效口令，编辑态显式策略与外部源打开凭据严格隔离
// 返回: []byte 有效口令引用，不适用时返回nil
func (e *businessEngine) effectiveKeepPassword() []byte {
	if e.editorEncryptionSet {
		if len(e.editorPassword) > 0 {
			return e.editorPassword
		}
		return nil
	}
	if e.currentSession != nil && e.currentSession.isCertOnlyEncrypted() {
		return nil
	}
	return e.sourcePassword
}

// clearSource 释放当前标签的未完成外部文档转换和输入
func (e *businessEngine) clearSource() {
	e.setSourcePassword(nil)
	e.sourceDecrypter = nil
	e.sourceCertificate = nil
	e.sourceWarnings = nil
	e.sourceSignatures = nil
	e.sourceFont = platformValue{}
	if e.source == nil {
		return
	}
	pending := e.source
	e.source = nil
	pending.markClosed()
	if pending.operation != nil && pending.operation.cancel != nil {
		pending.operation.cancel()
		pending.operation = nil
	}
	if pending.importer != nil {
		deletePendingImportSignatures(pending.importer)
		_ = pending.importer.Close()
		pending.importer = nil
	}
	if pending.input != nil {
		pending.inspectWg.Wait()
		_ = pending.input.Close()
		pending.input = nil
	}
}

// sourceContext 更新当前外部文档转换操作的取消、进度和按需字体读取回调
// 入参: args 进度及字体回调
// 返回: any 是否仍有待转换内容, error 参数错误
func (e *businessEngine) sourceContext(args []platformValue) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("missing source callbacks")
	}
	e.sourceFont = args[1]
	if e.source != nil {
		e.source.progress, e.source.font = args[0], args[1]
	}
	hasPending := e.source != nil
	if !hasPending && e.currentEditor != nil {
		e.withEditor(func() {
			hasPending = e.currentEditor.HasPendingSource()
		})
	}
	return hasPending, nil
}

// openSource 建立PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)渐进索引，当前页转换由阅读请求触发
// 入参: args 输入、字体、密码、注解设置、字体目录、可选导入选项、进度及字体回调
// 返回: any 文档索引, error 打开错误
func (e *businessEngine) openSource(args []platformValue) (any, error) {
	if len(args) != 7 && len(args) != 8 {
		return nil, fmt.Errorf("missing source input")
	}
	progressArg, fontArg, optionsArg := args[5], args[6], platformNull()
	if len(args) == 8 {
		if args[5].Type() != platformTypeFunction {
			optionsArg, progressArg, fontArg = args[5], args[6], args[7]
		} else {
			progressArg, fontArg, optionsArg = args[5], args[6], args[7]
		}
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			input.Close()
		}
	}()
	fonts, err := e.fontsFromJS(args[1])
	if err != nil {
		return nil, err
	}
	var password []byte
	var decrypter crypto.Decrypter
	var certificate []byte
	if !isNilValue(args[2]) && args[2].Type() == platformTypeObject && !isNilValue(args[2].Get("key")) {
		credentials, credErr := e.credentialsFromJS(args[2])
		if credErr != nil {
			return nil, credErr
		}
		password = credentials.Password
		decrypter = credentials.Decrypter
		certificate = credentials.Certificate
	} else {
		password, err = e.passwordBytesFromJS(args[2])
		if err != nil {
			return nil, err
		}
	}
	defer func() { clear(password) }()
	format, err := ofdgo.DetectFormat(input, ofdgo.WithCompatibility(e.compatibility))
	if err != nil && !errors.Is(err, ofdgo.ErrOOXPassword) {
		return nil, err
	}
	summary, err := e.openExternalSource(input, format, fonts, password, decrypter, certificate, args[3].Bool(), e.stringsFromJS(args[4]), optionsArg, progressArg, fontArg)
	if err != nil {
		return nil, err
	}
	keep = true
	return summary, nil
}

// openExternalSource 使用已识别输入建立外部文档渐进导入会话与初始阅读快照，成功时接管input生命周期
// 入参: input 调用方输入源, format 已识别源格式, fonts 附加字体列表, password 解密口令, decrypter 可选证书私钥解密器, certificate 可选DER公钥证书, renderAnnotations 是否渲染注解, fontNames 按需字体目录, optionsArg 可选导入配置, progressArg 进度回调, fontArg 字体加载回调
// 返回: any 文档摘要, error 打开或导入错误
func (e *businessEngine) openExternalSource(input *ofdgo.Input, format string, fonts []ofdgo.FontFile, password []byte, decrypter crypto.Decrypter, certificate []byte, renderAnnotations bool, fontNames []string, optionsArg, progressArg, fontArg platformValue) (any, error) {
	pending := &pendingSource{lockCh: make(chan struct{}, 1), input: input, page: -1, progress: progressArg, font: fontArg, loadedFonts: make(map[string][]byte)}
	keep := false
	defer func() {
		if !keep && pending.importer != nil {
			deletePendingImportSignatures(pending.importer)
			pending.importer.Close()
		}
	}()
	cancelSource := e.bindSourceOperation(pending)
	defer cancelSource()
	sources := []fs.FS{ofdgo.NewFontFS(fonts)}
	var lazyFontFS *ofdgo.FontFS
	if len(fontNames) != 0 {
		pending.fontNames = fontNames
		lazyFontFS = ofdgo.NewLazyFontFS(fontNames, func(name string) ([]byte, error) {
			pending.loadedMu.Lock()
			if cached, ok := pending.loadedFonts[name]; ok {
				pending.loadedMu.Unlock()
				return cached, nil
			}
			pending.loadedMu.Unlock()
			var data []byte
			var loadErr error
			if e.loadFont != nil {
				data, loadErr = e.loadFont(name)
			} else {
				data, loadErr = e.loadConversionFont(pending.font, name)
			}
			if loadErr == nil && len(data) > 0 {
				pending.loadedMu.Lock()
				if pending.loadedFonts != nil {
					pending.loadedFonts[name] = data
				}
				pending.loadedMu.Unlock()
				return data, nil
			}
			return data, loadErr
		})
		pending.lazyFontFS = lazyFontFS
		sources = append(sources, lazyFontFS)
	}
	rendererOpts := []ofdgo.RendererOption{ofdgo.WithFontFS(sources...), ofdgo.WithRenderCompatibility(e.compatibility)}
	if len(e.fontDirs) > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(e.fontDirs...))
	}
	onProgress := func(stage string, completed, total int) error {
		return pending.report(stage, completed, total)
	}
	importOpts := ofdgo.ImportOptions{
		Runtime:         e.runtime,
		InputFormat:     format,
		PasswordUTF8:    true,
		Password:        password,
		RendererOptions: rendererOpts,
		OnProgress:      onProgress,
		LazyNavigation:  true,
		FastPreview:     true,
	}
	if decrypter != nil {
		importOpts.Credentials = &ofdgo.Credentials{Password: password, Decrypter: decrypter}
	}
	if !isNilValue(optionsArg) && optionsArg.Type() == platformTypeObject {
		if v := optionsArg.Get("documentIndex"); v.Type() == platformTypeNumber {
			importOpts.DocumentIndex = v.Int()
		}
		if v := optionsArg.Get("extractDocument"); v.Type() == platformTypeBoolean {
			importOpts.ExtractDocument = v.Bool()
		}
		if v := optionsArg.Get("strict"); v.Type() == platformTypeBoolean {
			importOpts.Strict = v.Bool()
		}
		if v := optionsArg.Get("lazyNavigation"); v.Type() == platformTypeBoolean {
			importOpts.LazyNavigation = v.Bool()
		}
		if v := optionsArg.Get("fastPreview"); v.Type() == platformTypeBoolean {
			importOpts.FastPreview = v.Bool()
		}
		if skip, hasSkip, skipErr := parseSkipHiddenSlidesFromJS(optionsArg); skipErr != nil {
			return nil, skipErr
		} else if hasSkip {
			importOpts.SkipHiddenSlides = skip
		}
		if ooxImport, hasImport, impErr := ooxImportFromJS(optionsArg); impErr != nil {
			return nil, impErr
		} else if hasImport {
			importOpts.OOXImport = ooxImport
		}
		if v := optionsArg.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
			importOpts.FallbackRasterDPI = v.Float()
		}
		if v := optionsArg.Get("compression"); !isNilValue(v) {
			if err := e.compressionFromJS(v, &importOpts.Compression); err != nil {
				return nil, err
			}
		}
	}
	tentativeSheetLayout := false
	if (format == ofdgo.FormatXLSX || format == "") && importOpts.OOXImport.ExcelSheetLayout == ofdgo.OOXSheetLayoutAuto && importOpts.OOXImport.ExcelFitToWidth <= 0 && !importOpts.OOXImport.ExcelAutoLandscape {
		importOpts.OOXImport.ExcelSheetLayout = ofdgo.OOXSheetLayoutSheet
		tentativeSheetLayout = format == ""
	}
	importer, importErr := ofdgo.NewImporter(pending.operation, input, importOpts)
	if importErr != nil {
		return nil, importErr
	}
	actualFormat := importer.InputFormat()
	if tentativeSheetLayout && actualFormat != ofdgo.FormatXLSX {
		importOpts.OOXImport.ExcelSheetLayout = ofdgo.OOXSheetLayoutAuto
	}
	sourcePwdEncrypted := false
	sourceCertEncrypted := false
	sourceOOXEncrypted := false
	if actualFormat == ofdgo.FormatPDF && len(password) != 0 {
		if pdfEnc, encErr := pdfSourceEncrypted(input, password); encErr == nil && pdfEnc {
			sourcePwdEncrypted = true
		}
	} else if isOOXFormat(actualFormat) && input != nil && input.Size() > 0 {
		if encInfo, detErr := ooxgo.DetectEncryptionContext(pending.operation, input, input.Size()); detErr == nil && encInfo != nil {
			sourceOOXEncrypted = true
			if encInfo.PasswordProtected && len(password) != 0 {
				if !encInfo.CertificateProtected || decrypter == nil {
					sourcePwdEncrypted = true
				} else if unlocked, checkErr := ooxPasswordUnlocks(pending.operation, input, password); checkErr == nil && unlocked {
					sourcePwdEncrypted = true
				}
			}
			if !sourcePwdEncrypted && encInfo.CertificateProtected {
				sourceCertEncrypted = true
			}
		}
	}
	if sourcePwdEncrypted {
		if encErr := importer.SetEncryption(&ofdgo.EncryptionOptions{Password: password}); encErr != nil {
			_ = importer.Close()
			return nil, encErr
		}
	}
	pending.format = actualFormat
	pending.importer = importer
	reader, err := pending.importer.Reader(pending.operation, -1)
	if err != nil {
		return nil, err
	}
	sessionRendererOpts := []ofdgo.RendererOption{ofdgo.WithRenderCompatibility(e.compatibility)}
	if len(e.fontDirs) > 0 {
		sessionRendererOpts = append(sessionRendererOpts, ofdgo.WithFontDirs(e.fontDirs...))
	}
	if lazyFontFS != nil {
		sessionRendererOpts = append(sessionRendererOpts, ofdgo.WithFontFS(lazyFontFS))
	}
	sessionOptions := openOptions{
		Fonts:             fonts,
		RenderAnnotations: renderAnnotations,
		RendererOptions:   sessionRendererOpts,
	}
	nextSession, err := newSession(reader, sessionOptions)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	e.resetSessionEditRevision(nextSession)
	var importedSigs []ofdgo.ImportedSignature
	var xlsxSheets []xlsxSheetSummary
	var inspectCache *ooxInspectCache
	if isOOXFormat(actualFormat) {
		inspectCache = &ooxInspectCache{}
		var sigPwd []byte
		var sigDec crypto.Decrypter
		if sourcePwdEncrypted {
			sigPwd = password
		}
		if sourceOOXEncrypted {
			sigDec = decrypter
		}
		importedSigs, xlsxSheets = extractOOXOpenMeta(pending.operation, input, actualFormat, len(nextSession.doc.Pages.Page), nextSession.doc.OutlineInfos(), importOpts.OOXImport, sigPwd, sigDec, importOpts.Strict, inspectCache)
	}
	e.clearSource()
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	_ = e.closeCurrentEditor()
	_ = e.currentSession.close()
	if sourcePwdEncrypted {
		e.setSourcePassword(password)
	}
	if sourceOOXEncrypted && decrypter != nil {
		e.sourceDecrypter = decrypter
		if len(certificate) > 0 && isOOXReencryptRSACert(certificate) {
			e.sourceCertificate = slices.Clone(certificate)
		}
		if sourceCertEncrypted {
			nextSession.sourceEncryptedCert = true
			nextSession.sourceCertReencrypt = len(e.sourceCertificate) > 0
		}
	}
	if len(importedSigs) > 0 {
		e.sourceSignatures = slices.Clone(importedSigs)
		nextSession.importedSignatures = slices.Clone(importedSigs)
	}
	if len(xlsxSheets) > 0 {
		nextSession.xlsxSheets = slices.Clone(xlsxSheets)
	}
	nextSession.ooxInspectCache = inspectCache
	if actualFormat == ofdgo.FormatXLSX && importOpts.OOXImport.ExcelSheetLayout == ofdgo.OOXSheetLayoutSheet {
		nextSession.xlsxPagedPrint = &xlsxPagedPrintCache{}
	}
	pending.syncGen = 1
	pending.navLoaded.Store(!importOpts.LazyNavigation)
	nextSession.sourceSyncGen.Store(1)
	nextSession.sourceFormat = pending.format
	nextSession.sourceFontNames = pending.fontNames
	nextSession.sourceSkipHiddenSlides = importOpts.SkipHiddenSlides
	nextSession.sourceOOXImport = cloneWebUIOOXImportOptions(importOpts.OOXImport)
	nextSession.imageURLPrefix = e.imageURLPrefix
	nextSession.knownResource = e.knownResource
	nextSession.readOnlyResources = e.readOnlyResources
	e.currentSession = nextSession
	e.copiedObjects, e.copiedStyle = nil, nil
	e.source, e.sourceFont = pending, fontArg
	keep = true
	return nextSession.summary(nil), nil
}

// retainSourceFonts 在渐进外部文档完成转换后剥离临时任务引用并保留已命中及会话级外置字体源
// 入参: pending 已完成的渐进外部文档任务
func (e *businessEngine) retainSourceFonts(pending *pendingSource) {
	if pending == nil || e.currentSession == nil {
		return
	}
	if sigs := takePendingImportSignatures(pending.importer); len(sigs) > 0 {
		e.sourceSignatures = slices.Clone(sigs)
		e.currentSession.importedSignatures = slices.Clone(sigs)
	} else if len(e.currentSession.importedSignatures) == 0 && len(e.sourceSignatures) > 0 {
		e.currentSession.importedSignatures = slices.Clone(e.sourceSignatures)
	}
	if pending.lazyFontFS == nil {
		return
	}
	pending.loadedMu.Lock()
	snapshot := pending.loadedFonts
	pending.loadedFonts = nil
	pending.loadedMu.Unlock()
	pending.lazyFontFS = nil
	var retained *ofdgo.FontFS
	if e.loadFont != nil && len(pending.fontNames) > 0 {
		var mu sync.Mutex
		loadFont := e.loadFont
		retained = ofdgo.NewLazyFontFS(pending.fontNames, func(name string) ([]byte, error) {
			mu.Lock()
			cached, ok := snapshot[name]
			if ok {
				delete(snapshot, name)
			}
			mu.Unlock()
			if ok {
				return cached, nil
			}
			return loadFont(name)
		})
	} else if len(snapshot) > 0 {
		files := make([]ofdgo.FontFile, 0, len(snapshot))
		for name, data := range snapshot {
			files = append(files, ofdgo.FontFile{Name: name, Data: data})
		}
		if fsys := ofdgo.NewFontFS(files); fsys.Len() > 0 {
			retained = fsys
		}
	}
	if e.forkLock != nil {
		e.forkLock.Lock()
	}
	e.currentSession.sourceFontFS = retained
	e.currentSession.fontGen++
	if sources := e.currentSession.fontSources(); len(sources) > 0 {
		e.currentSession.Renderer.SetFontFS(sources...)
	} else {
		e.currentSession.Renderer.SetFontFS()
	}
	e.currentSession.bumpRenderEpoch()
	e.currentSession.clearBackendRenderers()
	if retained == nil {
		e.currentSession.clearSVGFonts()
	}
	if e.forkLock != nil {
		e.forkLock.Unlock()
	}
	e.currentSession.sourceSyncGen.Add(1)
}

// sourceError 仅在底层导入器明确需要重建时标记重试状态，避免正常取消触发整书Reset雪崩
// 入参: err 转换错误
// 返回: error 原错误
func (e *businessEngine) sourceError(err error) error {
	if e.source != nil && e.source.importer != nil && e.source.importer.NeedsReset() {
		e.source.retry.Store(true)
	}
	return err
}

// ensureSourceNavigation 按需补齐延迟解析的大纲、附件与文档打开动作并同步至常驻阅读器
// 返回: error 解析或同步错误
func (e *businessEngine) ensureSourceNavigation() error {
	if e.source == nil || e.source.importer == nil || e.currentSession == nil || e.source.navLoaded.Load() {
		return nil
	}
	opCtx := e.source.operation
	if opCtx == nil {
		cancelSource := e.bindSourceOperation(e.source)
		defer cancelSource()
		opCtx = e.source.operation
	}
	if err := e.source.importer.EnsureNavigation(opCtx); err != nil {
		return e.sourceError(err)
	}
	syncCtx := sourceSyncContext(opCtx)
	if e.forkLock != nil {
		e.forkLock.Lock()
	}
	err := e.source.importer.SyncReader(syncCtx, e.currentSession.Reader, -1)
	if err == nil {
		if nextDoc, docErr := e.currentSession.Reader.DocStructureContext(syncCtx); docErr == nil && nextDoc != nil {
			e.currentSession.doc = nextDoc
			if e.currentSession.sourceFormat == ofdgo.FormatXLSX && len(e.currentSession.xlsxSheets) > 0 {
				e.currentSession.xlsxSheets = reconcileXLSXSheetSummaries(e.currentSession.xlsxSheets, len(nextDoc.Pages.Page), nextDoc.OutlineInfos())
			}
		}
		e.currentSession.Renderer.RebindReaderIncremental(e.currentSession.Reader)
		e.currentSession.clearBackendRenderers()
	}
	if e.forkLock != nil {
		e.forkLock.Unlock()
	}
	if err != nil {
		return e.sourceError(err)
	}
	e.source.syncGen++
	e.currentSession.sourceSyncGen.Store(e.source.syncGen)
	e.source.navLoaded.Store(true)
	return nil
}

// replaceSourceReader 切换独立阅读快照，保留字体、文字和页面尺寸缓存及注解设置
// 入参: reader 已生成的阅读器
// 返回: error 会话创建错误
func (e *businessEngine) replaceSourceReader(reader *ofdgo.Reader) error {
	previous := e.currentSession
	if previous == nil {
		_ = reader.Close()
		return fmt.Errorf("ofd document is not opened")
	}
	next, err := newSession(reader, openOptions{RenderAnnotations: previous.Renderer.RenderAnnotations()})
	if err != nil {
		return err
	}
	e.attachSessionEditRevision(next)
	dirs, sources := previous.Renderer.FontSources()
	ofdgo.WithFontDirs(dirs...)(next.Renderer)
	ofdgo.WithFontFS(sources...)(next.Renderer)
	ofdgo.WithRenderBackends(previous.Renderer.Backends())(next.Renderer)
	next.backend = previous.backend
	next.Renderer.SetCompatibility(previous.Renderer.Compatibility())
	next.Renderer.SetTransparentBackground(previous.Renderer.TransparentBackground())
	next.Renderer.SetSVGPathMerge(previous.Renderer.SVGPathMerge())
	if e.forkLock != nil {
		e.forkLock.Lock()
	}
	next.Renderer.InheritCache(previous.Renderer, true)
	sameTemplates := sameDocumentTemplates(previous.Reader, reader)
	if e.forkLock != nil {
		e.forkLock.Unlock()
	}
	if e.source != nil && e.source.operation != nil {
		next.ctx = e.source.operation
	} else {
		next.ctx = e.operationContext()
	}
	next.fontFS = previous.fontFS
	next.sourceFontFS = previous.sourceFontFS
	next.appliedFonts = previous.cloneAppliedFonts()
	next.sourceFormat = previous.sourceFormat
	next.sourceFontNames = previous.sourceFontNames
	next.sourceSkipHiddenSlides = previous.sourceSkipHiddenSlides
	next.sourceOOXImport = cloneWebUIOOXImportOptions(previous.sourceOOXImport)
	next.sourceEncryptedCert = previous.sourceEncryptedCert
	next.sourceCertReencrypt = previous.sourceCertReencrypt
	next.editorEncryptionSet = previous.editorEncryptionSet
	next.importedSignatures = slices.Clone(previous.importedSignatures)
	if len(previous.xlsxSheets) > 0 {
		next.xlsxSheets = reconcileXLSXSheetSummaries(previous.xlsxSheets, len(next.doc.Pages.Page), next.doc.OutlineInfos())
	}
	next.ooxInspectCache = previous.ooxInspectCache
	next.xlsxPagedPrint, previous.xlsxPagedPrint = previous.xlsxPagedPrint, nil
	next.imageURLPrefix = previous.imageURLPrefix
	next.knownResource = previous.knownResource
	next.readOnlyResources = previous.readOnlyResources
	previous.transferSVGFontsTo(next)
	samePages := previous.doc != nil && next.doc != nil && len(previous.doc.Pages.Page) == len(next.doc.Pages.Page)
	if samePages {
		previous.rlockPageMeta()
		if len(next.boxCache) == len(previous.boxCache) {
			copy(next.boxCache, previous.boxCache)
		}
		previous.runlockPageMeta()
		if sameTemplates {
			next.textCache = previous.textCache
		}
	}
	e.currentSession = next
	return previous.close()
}

// finishSource 补全外部文档转换后直接创建阅读快照，不生成中间压缩包
// 返回: []byte 转换警告JSON, error 转换错误
func (e *businessEngine) finishSource() ([]byte, error) {
	if e.source == nil {
		return e.sourceWarnings, nil
	}
	pending := e.source
	editor, warnings, err := finishPendingImport(pending.operation, pending.importer)
	if err != nil {
		return nil, e.sourceError(err)
	}
	completed := false
	keepEditor := false
	defer func() {
		if !keepEditor {
			_ = editor.Close()
		}
		if !completed {
			deletePendingImportSignatures(pending.importer)
			pending.retry.Store(true)
		}
	}()
	reader, err := editor.Reader(pending.operation)
	if err != nil {
		return nil, err
	}
	if err := e.replaceSourceReader(reader); err != nil {
		if e.currentSession == nil || e.currentSession.Reader != reader {
			_ = reader.Close()
		}
		return nil, err
	}
	e.retainSourceFonts(pending)
	if e.currentSession.Reader.Encryption().Encrypted {
		e.currentSession.ownedEditor = editor
		keepEditor = true
		if isOOXFormat(pending.format) && pending.input != nil {
			e.currentSession.input = pending.input
			e.currentSession.sourceInput = pending.input
			e.currentSession.sourceFormat = pending.format
		} else if pending.input != nil {
			pending.inspectWg.Wait()
			_ = pending.input.Close()
		}
	} else {
		e.currentSession.input = pending.input
		e.currentSession.sourceInput = pending.input
		e.currentSession.sourceFormat = pending.format
	}
	pending.input = nil
	completed = true
	deletePendingImportSignatures(pending.importer)
	pending.importer.Close()
	e.source = nil
	e.sourceWarnings = warnings
	return warnings, nil
}

// syncCompletedEditorSource 将已完成后台物化的懒加载编辑器全量同步至当前编辑预览会话
// 入参: ctx 取消上下文
// 返回: error 同步错误
func (e *businessEngine) syncCompletedEditorSource(ctx context.Context) error {
	if e.syncCompletedEditorSourceFast(ctx) {
		return nil
	}
	return e.syncCompletedEditorSourceReplace(ctx)
}

// syncCompletedEditorSourceFast 尝试原地将已完成物化的懒加载编辑器增量同步至当前预览阅读器
// 入参: ctx 取消上下文
// 返回: bool 是否已完成原地同步而无需重建会话
func (e *businessEngine) syncCompletedEditorSourceFast(ctx context.Context) bool {
	if e.currentSession == nil || e.currentEditor == nil {
		return true
	}
	sess := e.currentSession
	editor := e.currentEditor
	var pageCount int
	e.withEditor(func() {
		pageCount = editor.PageCount()
	})
	sess.editorSyncedMu.Lock()
	synced := sess.editorSyncedPages
	sess.editorSyncedMu.Unlock()
	if sess.hasExternalRefs() || sess.Reader == nil || sess.doc == nil || len(sess.doc.Pages.Page) != pageCount {
		return false
	}
	var dirty []int
	for i := range pageCount {
		if synced == nil || !synced[i] {
			dirty = append(dirty, i)
		}
	}
	var syncErr error
	e.withEditor(func() {
		if e.forkLock != nil {
			e.forkLock.Lock()
		}
		if len(dirty) > 0 {
			syncErr = editor.SyncPreviewReader(ctx, sess.Reader, dirty)
		}
		if syncErr == nil {
			sess.Renderer.RebindReaderIncremental(sess.Reader)
			sess.clearBackendRenderers()
			if nextDoc, err := sess.Reader.DocStructureContext(ctx); err == nil && nextDoc != nil {
				sess.doc = nextDoc
			}
		}
		if e.forkLock != nil {
			e.forkLock.Unlock()
		}
	})
	if syncErr != nil {
		return false
	}
	for _, idx := range dirty {
		sess.invalidatePageCache(idx)
	}
	sess.editorSyncedMu.Lock()
	sess.editorSyncedPages = nil
	sess.editorSyncedMu.Unlock()
	sess.sourceSyncGen.Add(1)
	return true
}

// syncCompletedEditorSourceReplace 当原地同步不可用时以完整编辑器快照替换当前预览会话
// 入参: ctx 取消上下文
// 返回: error 替换错误
func (e *businessEngine) syncCompletedEditorSourceReplace(ctx context.Context) error {
	if e.currentSession == nil || e.currentEditor == nil {
		return nil
	}
	sess := e.currentSession
	editor := e.currentEditor
	var reader *ofdgo.Reader
	var err error
	e.withEditor(func() {
		reader, err = editor.Reader(ctx)
	})
	if err != nil {
		return err
	}
	prevInput := sess.input
	prevSourceInput := sess.sourceInput
	prevSourceFormat := sess.sourceFormat
	prevEditing := sess.editing
	prevRevision := sess.revision
	sess.input = nil
	sess.sourceInput = nil
	if err := e.replaceSourceReader(reader); err != nil {
		sess.input = prevInput
		sess.sourceInput = prevSourceInput
		if e.currentSession == nil || e.currentSession.Reader != reader {
			_ = reader.Close()
		}
		return err
	}
	e.currentSession.input = prevInput
	e.currentSession.sourceInput = prevSourceInput
	e.currentSession.sourceFormat = prevSourceFormat
	e.currentSession.editor = editor
	e.currentSession.editing = prevEditing
	e.currentSession.revision = prevRevision
	return nil
}

// loadSource 按时间片补全未转换页面，兼容只读渐进导入与编辑态懒加载并在全部完成后同步完整会话
// 入参: args 空参数
// 返回: any 完成标识、文档信息及警告, error 转换错误
func (e *businessEngine) loadSource(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if e.source == nil && e.currentEditor != nil && e.currentEditor.HasPendingSource() {
		ctx := e.operationContext()
		deadline := time.Now().Add(24 * time.Millisecond)
		for e.currentEditor.HasPendingSource() {
			done, err := e.currentEditor.StepPendingSource(ctx)
			if err != nil {
				return nil, err
			}
			if done || !e.currentEditor.HasPendingSource() {
				break
			}
			if time.Now().After(deadline) {
				return map[string]any{"done": false}, nil
			}
		}
		if e.currentEditor.HasPendingSource() {
			return map[string]any{"done": false}, nil
		}
		if err := e.syncCompletedEditorSource(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"done": true, "doc": e.currentSession.summary(nil), "warnings": string(e.sourceWarnings)}, nil
	}
	if e.source != nil {
		deadline := time.Now().Add(32 * time.Millisecond)
		for {
			batch := nextPendingPages(e.source, 2)
			if len(batch) > 0 {
				if err := e.source.importer.ConvertPages(e.source.operation, batch); err != nil {
					return nil, e.sourceError(err)
				}
				if time.Now().After(deadline) {
					return map[string]any{"done": false}, nil
				}
				continue
			}
			if !e.source.navLoaded.Load() {
				if err := e.ensureSourceNavigation(); err != nil {
					return nil, err
				}
				if time.Now().After(deadline) {
					return map[string]any{"done": false}, nil
				}
			}
			done, err := e.source.importer.Step(e.source.operation)
			if err != nil {
				return nil, e.sourceError(err)
			}
			if done {
				break
			}
			if time.Now().After(deadline) {
				return map[string]any{"done": false}, nil
			}
		}
	}
	warnings, err := e.finishSource()
	if err != nil {
		return nil, err
	}
	return map[string]any{"done": true, "doc": e.currentSession.summary(nil), "warnings": string(warnings)}, nil
}

// checkDocument 检查命令所需内容，不隐式转换或产生输出
// 入参: name 命令名称
// 返回: error 文档尚未完整时返回ErrIncompleteDocument
func (e *businessEngine) checkDocument(name string) error {
	if e.source == nil {
		return nil
	}
	switch name {
	case "ofdgoFontFaces", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoFontFace", "ofdgoCheckTextFont", "ofdgoImagePreview", "ofdgoInspectImage", "ofdgoGenerateVisualSeal", "ofdgoRemoveImageBackground", "ofdgoPreviewBarcode",
		"ofdgoVerifySignatureTimestamp", "ofdgoVerifySignatureRevocation", "ofdgoParseSignatureSeal", "ofdgoPlanPrint", "ofdgoMemoryStats", "ofdgoShrinkSession",
		"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract":
		return nil
	case "ofdgoDiscardObjects", "ofdgoExportObjects", "ofdgoCheckDocument", "ofdgoSourceContext", "ofdgoOpenSource", "ofdgoOpen", "ofdgoLoadSource", "ofdgoEditDocument", "ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoObjectDetail", "ofdgoConfigure", "ofdgoSetCompatibility", "ofdgoDocumentInfo", "ofdgoPageInfos", "ofdgoSVGFontData", "ofdgoRenderBackends", "ofdgoOutputFormats", "ofdgoExportFormats", "ofdgoParsePageRange", "ofdgoMatchFontFiles", "ofdgoOutlineLinks", "ofdgoDestinationView", "ofdgoDocumentNavigation", "ofdgoInvoices", "ofdgoRenderPage", "ofdgoPageText", "ofdgoPageInteractions", "ofdgoSearchPage", "ofdgoSearchPages", "ofdgoPagesText", "ofdgoOpenLinks", "ofdgoDiscardPrint", "ofdgoDiscardSave", "ofdgoSaveDocument", "ofdgoDetectFormat", "ofdgoSetBatchFonts", "ofdgoConvertFile", "ofdgoConvertBatch", "ofdgoPackFiles", "ofdgoLoadImport", "ofdgoClearImport", "ofdgoCreateDocument", "ofdgoImportImages", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPrintSideImage", "ofdgoPrintHTML", "ofdgoPrintPDF", "ofdgoOFDEntrySignatureProtected", "ofdgoInspectOfficeSource":
		return nil
	default:
		return ofdgo.ErrIncompleteDocument
	}
}

// bindSourceOperation 更新取消上下文并保留转换阶段，时间片检查不重置进度
// 入参: pending 当前转换任务
// 返回: func() 退出时释放派生取消上下文的清理函数
func (e *businessEngine) bindSourceOperation(pending *pendingSource) func() {
	return e.bindSourceContext(pending, e.operationContext())
}

// bindSourceContext 为渐进外部文档任务绑定指定取消上下文与当次进度回调
// 入参: pending 当前转换任务, baseCtx 本次请求的取消上下文
// 返回: func() 退出时释放派生取消上下文的清理函数
func (e *businessEngine) bindSourceContext(pending *pendingSource, baseCtx context.Context) func() {
	if pending.operation != nil && pending.operation.cancel != nil {
		pending.operation.cancel()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)
	var progress func(string, int, int) error
	if pending.progress.Type() == platformTypeFunction {
		progress = e.editorOperationProgress(pending.progress)
	} else {
		progress = func(string, int, int) error { return ctx.Err() }
	}
	operation := &outputContext{Context: ctx, cancel: cancel, checkpoint: func() error {
		return progress(pending.stage, pending.completed, pending.total)
	}}
	pending.operation = operation
	pending.report = func(stage string, completed, total int) error {
		pending.stage, pending.completed, pending.total = stage, completed, total
		return progress(stage, completed, total)
	}
	return func() {
		cancel()
		if pending.operation == operation {
			pending.operation = nil
		}
	}
}

// prepareSource 为页面读取、定位和后台加载绑定转换上下文，不隐式补全文档
// 入参: name 命令名称, args 命令参数
// 返回: func() 退出时释放派生取消上下文的清理函数, error 转换或取消错误
func (e *businessEngine) prepareSource(name string, args []platformValue) (func(), error) {
	if e.source == nil {
		return nil, nil
	}
	switch name {
	case "ofdgoLoadSource", "ofdgoRenderPage", "ofdgoPageText", "ofdgoPageInteractions", "ofdgoSearchPage", "ofdgoSearchPages", "ofdgoPagesText", "ofdgoOpenLinks", "ofdgoOutlineLinks", "ofdgoDocumentNavigation", "ofdgoDestinationView":
	default:
		return nil, nil
	}
	cancelSource := e.bindSourceOperation(e.source)
	e.source.operation.checked = time.Now()
	e.source.operation.interval = 255
	e.currentSession.ctx = e.source.operation
	if e.source.retry.Load() {
		if err := e.source.importer.Reset(e.source.operation); err != nil {
			cancelSource()
			return nil, err
		}
		reader, err := e.source.importer.Reader(e.source.operation, -1)
		if err != nil {
			cancelSource()
			return nil, err
		}
		e.currentSession.textCache.Clear()
		e.currentSession.clearSVGFonts()
		if err := e.replaceSourceReader(reader); err != nil {
			if e.currentSession == nil || e.currentSession.Reader != reader {
				_ = reader.Close()
			}
			cancelSource()
			return nil, err
		}
		e.source.page, e.source.next = -1, 0
		e.source.retry.Store(false)
		e.source.navLoaded.Store(false)
		e.source.syncGen++
		e.currentSession.sourceSyncGen.Store(e.source.syncGen)
	}
	switch name {
	case "ofdgoLoadSource", "ofdgoSearchPage", "ofdgoSearchPages", "ofdgoPagesText":
		return cancelSource, nil
	case "ofdgoOutlineLinks", "ofdgoDocumentNavigation", "ofdgoDestinationView":
		if err := e.ensureSourceNavigation(); err != nil {
			cancelSource()
			return nil, err
		}
		return cancelSource, nil
	case "ofdgoOpenLinks":
		if len(args) == 0 {
			if err := e.ensureSourceNavigation(); err != nil {
				cancelSource()
				return nil, err
			}
			return cancelSource, nil
		}
		fallthrough
	case "ofdgoRenderPage", "ofdgoPageText", "ofdgoPageInteractions":
		if len(args) == 0 {
			cancelSource()
			return nil, fmt.Errorf("missing page index")
		}
		if err := e.prepareSourcePage(args[0].Int()); err != nil {
			cancelSource()
			return nil, err
		}
		return cancelSource, nil
	default:
		return cancelSource, nil
	}
}

// prepareSourcePage 按页增量同步渐进文档到常驻阅读器，保留渲染器已有字体和图片缓存
// 入参: index 零基页面索引
// 返回: error 转换或同步错误
func (e *businessEngine) prepareSourcePage(index int) error {
	if e.source.importer.PageSynced(e.currentSession.Reader, index) {
		e.source.page = index
		return nil
	}
	if !e.source.importer.Ready(index) {
		if err := e.source.importer.ConvertPage(e.source.operation, index); err != nil {
			return e.sourceError(err)
		}
	}
	if err := e.source.importer.SyncReader(sourceSyncContext(e.source.operation), e.currentSession.Reader, index); err != nil {
		return e.sourceError(err)
	}
	e.currentSession.Renderer.RebindReaderIncremental(e.currentSession.Reader)
	e.currentSession.clearBackendRenderers()
	e.currentSession.invalidatePageCache(index)
	e.source.page = index
	e.source.syncGen++
	e.currentSession.sourceSyncGen.Store(e.source.syncGen)
	return nil
}

// prepareSourceText 按页提取渐进文档文字，保留当前阅读快照和有界搜索缓存
// 入参: ctx 取消上下文, index 零基页面索引
// 返回: error 转换、提取或取消错误
func (e *businessEngine) prepareSourceText(ctx context.Context, index int) error {
	if e.source == nil || e.currentSession.cachedPageText(index) != nil {
		return nil
	}
	if ctx == nil {
		if e.source.operation != nil {
			ctx = e.source.operation
		} else {
			ctx = e.operationContext()
		}
	}
	text, err := e.source.importer.PageText(ctx, index, e.currentSession.Renderer)
	if err != nil {
		return e.sourceError(err)
	}
	e.currentSession.cachePageText(index, text)
	return nil
}

// setBatchFonts 预置或清理当前批次共享的只读字体文件系统，避免批量转换逐文件重复拷贝和解析
// 入参: args 字体列表或空值，及可选批次缓存键
// 返回: any 已缓存字体数或空值, error 参数或字体读取错误
func (e *businessEngine) setBatchFonts(args []platformValue) (any, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("missing batch font arguments")
	}
	key := ""
	if len(args) > 1 && args[1].Type() == platformTypeString {
		key = args[1].String()
	}
	if isNilValue(args[0]) {
		if key == "" {
			key = e.batchFontKey
		}
		if e.batchFontKey == key {
			e.batchFontKey = ""
			e.batchFontFS = nil
		}
		sharedBatchFonts.release(key)
		return nil, nil
	}
	fonts, err := e.fontsFromJS(args[0])
	if err != nil {
		return nil, err
	}
	if e.batchFontKey != "" && e.batchFontKey != key {
		sharedBatchFonts.releaseOwner(e, e.batchFontKey)
	}
	fsys := sharedBatchFonts.getOrBuild(e, key, fonts)
	e.batchFontKey, e.batchFontFS = key, fsys
	return map[string]any{"count": fsys.Len()}, nil
}

// resolveBatchFonts 解析批量转换使用的只读字体文件系统，优先复用已预置或跨引擎共享缓存
// 入参: value 缓存键字符串、空值或字体文件列表
// 返回: *ofdgo.FontFS 只读字体文件系统, error 读取错误
func (e *businessEngine) resolveBatchFonts(value platformValue) (*ofdgo.FontFS, error) {
	if value.Type() == platformTypeString {
		key := value.String()
		if key == "" {
			return emptyBatchFontFS, nil
		}
		if e.batchFontKey == key && e.batchFontFS != nil {
			return e.batchFontFS, nil
		}
		if cached := sharedBatchFonts.getFor(e, key); cached != nil {
			if e.batchFontKey != "" && e.batchFontKey != key {
				sharedBatchFonts.releaseOwner(e, e.batchFontKey)
			}
			e.batchFontKey, e.batchFontFS = key, cached
			return cached, nil
		}
		return nil, fmt.Errorf("missing batch font cache")
	}
	if isNilValue(value) {
		if e.batchFontFS != nil {
			return e.batchFontFS, nil
		}
		return emptyBatchFontFS, nil
	}
	fonts, err := e.fontsFromJS(value)
	if err != nil {
		return nil, err
	}
	return sharedBatchFonts.getOrBuild(nil, "", fonts), nil
}

// convertFile 使用库转换独立文件，不读取或修改当前阅读和编辑会话
// 入参: args 随机读取、文件大小、转换选项、写出、进度、文件边界、取消检查、字体及按需字体读取
// 返回: any 转换报告, error 转换错误
func (e *businessEngine) convertFile(args []platformValue) (any, error) {
	if len(args) != 9 {
		return nil, fmt.Errorf("missing conversion arguments")
	}
	settings := args[2]
	defaultBackends, err := ofdgo.NewRenderBackends("default")
	if err != nil {
		return nil, err
	}
	fontFS, err := e.resolveBatchFonts(args[7])
	if err != nil {
		return nil, err
	}
	convertCtx := e.newOutputContext(args[6])
	defer convertCtx.cancel()
	base := ofdgo.ConvertOptions{
		Runtime:         e.runtime,
		Pool:            e.conversionPool,
		SkipUnchanged:   true,
		Backends:        &defaultBackends,
		Compatibility:   e.compatibility,
		RendererOptions: []ofdgo.RendererOption{ofdgo.WithDPI(150.0)},
		OnProgress: func(progress ofdgo.ConvertProgress) error {
			return awaitExport(convertCtx, args[4], progress.Stage, progress.Completed, progress.Total)
		},
	}
	options, cleanup, err := e.convertOptionsFromJS(base, settings)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if len(e.fontDirs) > 0 {
		options.RendererOptions = append(options.RendererOptions, ofdgo.WithFontDirs(e.fontDirs...))
	}
	fontSources := []fs.FS{fontFS}
	if names := settings.Get("fontNames"); isArrayValue(names) && names.Length() > 0 {
		fontSources = append(fontSources, ofdgo.NewLazyFontFS(e.stringsFromJS(names), func(name string) ([]byte, error) {
			return e.loadConversionFont(args[8], name)
		}))
	}
	options.RendererOptions = append(options.RendererOptions, ofdgo.WithFontFS(fontSources...))
	var format ofdgo.OutputFormat
	if item, ok := lookupOutputFormat(options.OutputFormat); ok {
		format = item
		options.OutputFormat = item.Value
	}
	reader := &browserReaderAt{read: args[0], checkpoint: args[6], size: int64(args[1].Float())}
	defer reader.Close()
	input, err := ofdgo.NewInput(reader, reader.size)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	reencryptCert, reencryptCertDER, planErr := planOOXCertReencrypt(convertCtx, input, options, format)
	if planErr != nil {
		return nil, planErr
	}
	dirWriter := outputDirWriterFromContext(convertCtx)
	if dirWriter != nil && !optionalBool(settings.Get("archive")) {
		baseName := strings.TrimSpace(optionalString(settings.Get("base")))
		if baseName == "" {
			baseName = "document"
		}
		var writtenFiles []any
		var totalWritten int64
		if format.Paged {
			options.PageOutput = func(index int, export func(io.Writer) error) error {
				pageName := fmt.Sprintf("%s_%06d.%s", baseName, index+1, format.Extension)
				finalName, n, wErr := writeStreamToDir(dirWriter, pageName, export)
				if wErr != nil {
					return wErr
				}
				totalWritten += n
				writtenFiles = append(writtenFiles, map[string]any{"name": finalName, "mime": format.MIME, "size": n, "written": true})
				return nil
			}
		}
		var report ofdgo.ConvertReport
		if reencryptCert {
			var plainBuf bytes.Buffer
			defer func() {
				clear(plainBuf.Bytes())
				plainBuf.Reset()
			}()
			innerOpts := options
			innerOpts.KeepPassword = false
			innerOpts.SkipUnchanged = false
			report, err = ofdgo.Convert(convertCtx, input, &plainBuf, innerOpts)
			if err != nil {
				return nil, err
			}
			targetName := outputFileNameWithExt(baseName, format.Extension)
			finalName, n, wErr := writeStreamToDir(dirWriter, targetName, func(dst io.Writer) error {
				return reencryptOOXWithCert(convertCtx, options.OutputFormat, plainBuf.Bytes(), reencryptCertDER, dst)
			})
			if wErr != nil {
				return nil, wErr
			}
			report.Bytes = n
			report.Unchanged = false
			totalWritten = n
			writtenFiles = []any{map[string]any{"name": finalName, "mime": format.MIME, "size": n, "written": true}}
		} else if format.Paged {
			report, err = ofdgo.Convert(convertCtx, input, nil, options)
			if err != nil {
				return nil, err
			}
			if writtenFiles == nil {
				writtenFiles = []any{}
			}
		} else {
			lazy := &lazyDirFileWriter{dir: dirWriter, relName: outputFileNameWithExt(baseName, format.Extension)}
			report, err = ofdgo.Convert(convertCtx, input, lazy, options)
			if err != nil {
				_ = lazy.Abort()
				return nil, err
			}
			if report.Unchanged && report.Bytes == 0 {
				_ = lazy.Abort()
				writtenFiles = []any{}
			} else {
				if closeErr := lazy.Close(); closeErr != nil {
					return nil, closeErr
				}
				totalWritten = lazy.size
				if lazy.finalName != "" {
					writtenFiles = []any{map[string]any{"name": lazy.finalName, "mime": format.MIME, "size": lazy.size, "written": true}}
				} else {
					writtenFiles = []any{}
				}
			}
		}
		reportData, mErr := json.Marshal(report)
		if mErr != nil {
			return nil, mErr
		}
		out := platformParseJSON(reportData)
		out["files"] = writtenFiles
		out["size"] = totalWritten
		out["streamedToDisk"] = true
		return out, nil
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[3], ctx: convertCtx}, 1<<20)
	if format.Paged {
		options.PageOutput = func(index int, export func(io.Writer) error) error {
			name := fmt.Sprintf("%06d.%s", index+1, format.Extension)
			if err := awaitExport(convertCtx, args[5], "open", name); err != nil {
				return err
			}
			if err := export(writer); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
			return awaitExport(convertCtx, args[5], "close", name)
		}
	} else if err := awaitExport(convertCtx, args[5], "open", "document."+format.Extension); err != nil {
		return nil, err
	}
	var report ofdgo.ConvertReport
	if reencryptCert {
		var plainBuf bytes.Buffer
		defer func() {
			clear(plainBuf.Bytes())
			plainBuf.Reset()
		}()
		innerOpts := options
		innerOpts.KeepPassword = false
		innerOpts.SkipUnchanged = false
		report, err = ofdgo.Convert(convertCtx, input, &plainBuf, innerOpts)
		if err != nil {
			return nil, err
		}
		var encBuf bytes.Buffer
		if err := reencryptOOXWithCert(convertCtx, options.OutputFormat, plainBuf.Bytes(), reencryptCertDER, &encBuf); err != nil {
			return nil, err
		}
		if _, err := writer.Write(encBuf.Bytes()); err != nil {
			return nil, err
		}
		report.Bytes = int64(encBuf.Len())
		report.Unchanged = false
	} else {
		report, err = ofdgo.Convert(convertCtx, input, writer, options)
		if err != nil {
			return nil, err
		}
		if report.Unchanged && report.Bytes == 0 {
			return report, nil
		}
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	if !format.Paged {
		if err := awaitExport(convertCtx, args[5], "close", "document."+format.Extension); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// packFiles 将已经成功转换的文件逐个打包，不重复转换或读取整个文件
// 入参: args 文件列表、分块读取、分块写出、进度及取消检查
// 返回: any 输出格式, error 打包错误
func (e *businessEngine) packFiles(args []platformValue) (any, error) {
	if len(args) < 5 {
		return nil, fmt.Errorf("missing archive arguments")
	}
	packCtx := e.newOutputContext(args[4])
	defer packCtx.cancel()
	writer := bufio.NewWriterSize(exportWriter{write: args[2], ctx: packCtx}, 1<<20)
	files := args[0]
	entries := make([]ofdgo.ArchiveFile, files.Length())
	inputs := make([]*browserReaderAt, files.Length())
	defer func() {
		for _, reader := range inputs {
			if reader != nil {
				_ = reader.Close()
			}
		}
		for _, entry := range entries {
			if entry.Input != nil {
				entry.Input.Close()
			}
		}
	}()
	for i := 0; i < files.Length(); i++ {
		file := files.Index(i)
		name := file.Get("name").String()
		read, err := invokePlatform(args[1], i)
		if err != nil {
			return nil, err
		}
		reader := &browserReaderAt{read: read, checkpoint: args[4], size: int64(file.Get("size").Float())}
		input, err := ofdgo.NewInput(reader, reader.size)
		if err != nil {
			return nil, err
		}
		inputs[i] = reader
		entries[i] = ofdgo.ArchiveFile{Name: name, Input: input}
	}
	options := ofdgo.ArchiveOptions{OnProgress: func(completed, total int) error {
		if completed > 0 {
			_ = inputs[completed-1].Close()
		}
		return awaitExport(packCtx, args[3], completed, total)
	}}
	if len(args) > 5 && !isNilValue(args[5]) {
		if err := e.compressionFromJS(args[5], &options.Compression); err != nil {
			return nil, err
		}
	}
	if _, err := ofdgo.WriteArchive(packCtx, writer, entries, options); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return map[string]any{"mime": "application/zip"}, nil
}

// openDocument 打开OFD文档
// 入参: args 浏览器参数
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) openDocument(args []platformValue) (any, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("missing open arguments")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			input.Close()
		}
	}()
	fonts, err := e.fontsFromJS(args[1])
	if err != nil {
		return nil, err
	}
	renderAnnotations := args[2].Bool()
	compat := e.compatibility
	if len(args) > 4 && !isNilValue(args[4]) && hasCompatibilityOption(args[4]) {
		compat, err = e.compatibilityFromJS(args[4])
		if err != nil {
			return nil, err
		}
		e.compatibility = compat
	}
	options := openOptions{
		Fonts:             fonts,
		RenderAnnotations: renderAnnotations,
		ReaderOptions:     []ofdgo.ReaderOption{ofdgo.WithRuntime(e.runtime), ofdgo.WithCompatibility(compat)},
	}
	if len(e.fontDirs) > 0 {
		options.RendererOptions = append(options.RendererOptions, ofdgo.WithFontDirs(e.fontDirs...))
	}
	var credPassword []byte
	var credDecrypter crypto.Decrypter
	var credCertificate []byte
	if len(args) > 3 && !isNilValue(args[3]) && (!hasOOXOpenOption(args[3]) || !isNilValue(args[3].Get("key")) || !isNilValue(args[3].Get("password"))) {
		credentials, err := e.credentialsFromJS(args[3])
		if err != nil {
			return nil, err
		}
		credPassword = credentials.Password
		credDecrypter = credentials.Decrypter
		credCertificate = credentials.Certificate
		defer clear(credPassword)
		options.ReaderOptions = append(options.ReaderOptions, ofdgo.WithCredentials(credentials))
	}
	reader, err := ofdgo.NewReaderContext(e.operationContext(), input, options.ReaderOptions...)
	if err != nil {
		if !errors.Is(err, ofdgo.ErrCredentialsRequired) && !errors.Is(err, ofdgo.ErrInvalidCredentials) {
			if format, detectErr := ofdgo.DetectFormat(input, ofdgo.WithCompatibility(compat)); (detectErr == nil && isOOXFormat(format)) || errors.Is(detectErr, ofdgo.ErrOOXPassword) {
				openOptsArg := platformNull()
				if len(args) > 5 && !isNilValue(args[5]) && args[5].Type() == platformTypeObject {
					openOptsArg = args[5]
				} else if len(args) > 4 && hasOOXOpenOption(args[4]) {
					openOptsArg = args[4]
				} else if len(args) > 3 && hasOOXOpenOption(args[3]) {
					openOptsArg = args[3]
				}
				summary, openErr := e.openExternalSource(input, format, fonts, credPassword, credDecrypter, credCertificate, renderAnnotations, nil, openOptsArg, platformNull(), platformNull())
				if openErr != nil {
					return nil, openErr
				}
				keep = true
				return summary, nil
			}
		}
		return nil, err
	}
	nextSession, err := newSession(reader, options)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	e.clearSource()
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	_ = e.closeCurrentEditor()
	e.copiedObjects = nil
	e.copiedStyle = nil
	if e.currentSession != nil {
		_ = e.currentSession.close()
		e.currentSession = nil
	}
	if nextSession.Reader.Encryption().Encrypted && ofdInfoPasswordEncrypted(nextSession.Reader.Encryption()) && len(credPassword) > 0 {
		e.setSourcePassword(credPassword)
	}
	e.currentSession = nextSession
	nextSession.input = input
	e.resetSessionEditRevision(nextSession)
	keep = true
	return e.currentSession.summary(nil), nil
}

// configureDocument 更新当前会话的字体、注解、画布背景、SVG路径合并、撤销上限及后端设置
// 入参: args 字体列表、注解开关及可选扩展配置对象
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) configureDocument(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var updatedFonts []string
	if len(args) > 0 && !isNilValue(args[0]) {
		fonts, err := e.fontsFromJS(args[0])
		if err != nil {
			return nil, err
		}
		var extra []fs.FS
		if e.source != nil && e.source.lazyFontFS != nil {
			extra = append(extra, e.source.lazyFontFS)
		}
		var changed bool
		updatedFonts, changed, err = e.currentSession.setFontsDiff(fonts, extra...)
		if err != nil {
			return nil, err
		}
		if changed && e.currentEditor != nil {
			e.syncEditorFontFS(e.currentEditor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
		}
	}
	if len(args) > 1 && args[1].Type() == platformTypeBoolean && e.currentSession.Renderer.RenderAnnotations() != args[1].Bool() {
		e.currentSession.Renderer.SetRenderAnnotations(args[1].Bool())
		e.currentSession.bumpRenderEpoch()
		e.currentSession.clearBackendRenderers()
		e.currentSession.fontScanStateMu.Lock()
		e.currentSession.fontAnnotations = args[1].Bool()
		e.currentSession.fontScanStateMu.Unlock()
		e.currentSession.resetFontInfo()
		e.currentSession.textCache.Clear()
	}
	if len(args) > 2 && !isNilValue(args[2]) && args[2].Type() == platformTypeObject {
		opts := args[2]
		if v := opts.Get("transparentBackground"); v.Type() == platformTypeBoolean {
			if e.currentSession.Renderer.TransparentBackground() != v.Bool() {
				e.currentSession.Renderer.SetTransparentBackground(v.Bool())
				e.currentSession.bumpRenderEpoch()
				e.currentSession.clearBackendRenderers()
			}
		}
		if v := opts.Get("svgPathMerge"); !isNilValue(v) {
			mergeOpts, err := svgPathMergeFromJS(v)
			if err != nil {
				return nil, err
			}
			if e.currentSession.Renderer.SVGPathMerge() != mergeOpts {
				e.currentSession.Renderer.SetSVGPathMerge(mergeOpts)
				e.currentSession.bumpRenderEpoch()
				e.currentSession.clearBackendRenderers()
			}
		}
		if v := opts.Get("historyLimit"); v.Type() == platformTypeNumber {
			limit := v.Int()
			if limit < 0 {
				return nil, fmt.Errorf("invalid historyLimit %d", limit)
			}
			e.historyLimit = limit
			e.historyLimitSet = true
			if e.currentEditor != nil {
				e.currentEditor.SetHistoryLimit(limit)
			}
		}
		if v := opts.Get("backend"); v.Type() == platformTypeString {
			if name := strings.TrimSpace(v.String()); name != "" {
				if _, err := e.currentSession.setBackend(name); err != nil {
					return nil, err
				}
				if e.currentEditor != nil {
					e.syncEditorBackends(e.currentEditor, e.currentSession.Renderer.Backends())
				}
			}
		}
	}
	summary := e.currentSession.summary(nil)
	if len(updatedFonts) > 0 {
		summary.UpdatedFonts = updatedFonts
	}
	return summary, nil
}

// shrinkSession 收敛当前后台标签页会话的派生缓存水位至四分之一，不丢失文档或编辑状态
// 入参: args 忽略参数
// 返回: any 收缩状态摘要, error 错误信息
func (e *businessEngine) shrinkSession(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return map[string]any{"shrunk": false}, nil
	}
	e.currentSession.clearBackendRenderers()
	e.currentSession.shrinkCaches()
	return map[string]any{"shrunk": true}, nil
}

// compatibilityFromJS 解析并校验来自前端的非标准兼容选项
// 入参: value 前端兼容配置对象
// 返回: ofdgo.CompatibilityOptions 非标准兼容选项, error 参数错误
func (e *businessEngine) compatibilityFromJS(value platformValue) (ofdgo.CompatibilityOptions, error) {
	var opts ofdgo.CompatibilityOptions
	if isNilValue(value) {
		return opts, nil
	}
	if v := value.Get("ignorePathCase"); v.Type() == platformTypeBoolean {
		opts.IgnorePathCase = v.Bool()
	}
	if v := value.Get("relaxImageMask"); v.Type() == platformTypeBoolean {
		opts.RelaxImageMask = v.Bool()
	}
	if v := value.Get("transparentStampBackground"); v.Type() == platformTypeBoolean {
		opts.TransparentStampBackground = v.Bool()
	}
	if v := value.Get("stampOpacity"); v.Type() == platformTypeNumber {
		opts.StampOpacity = v.Int()
	}
	if err := opts.Validate(); err != nil {
		return ofdgo.CompatibilityOptions{}, err
	}
	return opts, nil
}

// setCompatibility 更新引擎当前的非标准兼容选项并按需重开会话或清理渲染缓存
// 入参: args 浏览器参数
// 返回: any 是否重载及更新后的文档摘要, error 参数错误
func (e *businessEngine) setCompatibility(args []platformValue) (any, error) {
	var opts ofdgo.CompatibilityOptions
	if len(args) > 0 {
		var err error
		opts, err = e.compatibilityFromJS(args[0])
		if err != nil {
			return nil, err
		}
	}
	prev := e.compatibility
	e.compatibility = opts
	if sameCompatibility(prev, opts) {
		return map[string]any{"reloaded": false}, nil
	}
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	pathCaseChanged := prev.IgnorePathCase != opts.IgnorePathCase
	if pathCaseChanged && e.pendingImport != nil {
		e.clearImport()
	}
	s := e.currentSession
	if s == nil {
		return map[string]any{"reloaded": false}, nil
	}
	if e.source != nil {
		s.Reader.SetCompatibility(opts)
		s.Renderer.SetCompatibility(opts)
		s.Renderer.ClearCache()
		s.bumpRenderEpoch()
		s.clearBackendRenderers()
		s.pageCache = newSharedPageCache(sessionPageCacheBytes)
		if s.textCache != nil {
			s.textCache.Clear()
		}
		s.clearSVGFonts()
		s.editorObjCache = newEditorObjectCache()
		if pathCaseChanged {
			s.resetPageMetaCache()
			s.signaturesRead = false
			s.signatures = nil
			s.signatureError = nil
			s.ofdProtectedRead = false
			s.ofdProtected = false
			s.resetFontInfo()
		}
		return map[string]any{"reloaded": false}, nil
	}
	if pathCaseChanged && s.input != nil && s.sourceInput == nil && !s.editing && e.currentEditor == nil && s.editor == nil && !s.Reader.Encryption().Encrypted {
		docIndex := s.Reader.DocumentIndex()
		versionID, _ := s.Reader.DocumentVersionID()
		backends := s.Renderer.Backends()
		backendName := s.backend
		compression := s.Renderer.Compression()
		renderAnnotations := s.Renderer.RenderAnnotations()
		transparentBg := s.Renderer.TransparentBackground()
		svgPathMerge := s.Renderer.SVGPathMerge()
		fontDirs, fontSources := s.Renderer.FontSources()
		fontFS := s.fontFS
		sourceFontFS := s.sourceFontFS
		ctx := e.operationContext()
		reader, err := ofdgo.NewReaderContext(ctx, s.input, ofdgo.WithRuntime(e.runtime), ofdgo.WithCompatibility(opts))
		if err == nil {
			if docIndex > 0 && docIndex < reader.DocumentCount() {
				if nextReader, docErr := reader.DocumentContext(ctx, docIndex); docErr == nil {
					_ = reader.Close()
					reader = nextReader
				}
			}
			if versionID != "" {
				if verReader, verErr := reader.DocumentVersionContext(ctx, versionID); verErr == nil {
					_ = reader.Close()
					reader = verReader
				}
			}
			nextSession, sessErr := newSession(reader, openOptions{RenderAnnotations: renderAnnotations})
			if sessErr == nil {
				ofdgo.WithRenderBackends(backends)(nextSession.Renderer)
				nextSession.backend = backendName
				nextSession.Renderer.SetCompression(compression)
				nextSession.Renderer.SetCompatibility(opts)
				nextSession.Renderer.SetTransparentBackground(transparentBg)
				nextSession.Renderer.SetSVGPathMerge(svgPathMerge)
				nextSession.fontFS = fontFS
				nextSession.sourceFontFS = sourceFontFS
				nextSession.appliedFonts = s.cloneAppliedFonts()
				nextSession.sourceEncryptedCert = s.sourceEncryptedCert
				nextSession.sourceCertReencrypt = s.sourceCertReencrypt
				nextSession.editorEncryptionSet = s.editorEncryptionSet
				nextSession.importedSignatures = slices.Clone(s.importedSignatures)
				if len(fontDirs) > 0 {
					nextSession.Renderer.SetFontDirs(fontDirs...)
				}
				if len(fontSources) > 0 {
					nextSession.Renderer.SetFontFS(fontSources...)
				} else if sources := nextSession.fontSources(); len(sources) > 0 {
					nextSession.Renderer.SetFontFS(sources...)
				}
				input := s.input
				s.input = nil
				_ = s.close()
				nextSession.input = input
				e.attachSessionEditRevision(nextSession)
				e.currentSession = nextSession
				return map[string]any{"reloaded": true, "doc": nextSession.summary(nil)}, nil
			}
			_ = reader.Close()
		}
	}
	s.Reader.SetCompatibility(opts)
	s.Renderer.SetCompatibility(opts)
	s.Renderer.ClearCache()
	s.bumpRenderEpoch()
	s.clearBackendRenderers()
	s.pageCache = newSharedPageCache(sessionPageCacheBytes)
	if s.textCache != nil {
		s.textCache.Clear()
	}
	s.clearSVGFonts()
	s.editorObjCache = newEditorObjectCache()
	if e.currentEditor != nil {
		e.currentEditor.SetCompatibility(opts)
	}
	if s.editor != nil && s.editor != e.currentEditor {
		s.editor.SetCompatibility(opts)
	}
	if pathCaseChanged {
		s.resetPageMetaCache()
		s.signaturesRead = false
		s.signatures = nil
		s.signatureError = nil
		s.ofdProtectedRead = false
		s.ofdProtected = false
		s.resetFontInfo()
	}
	return map[string]any{"reloaded": false}, nil
}

// documentInfo 获取字体统计和验签结果，首个参数为true时分批扫描
// 入参: args 浏览器参数
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) documentInfo(args []platformValue) (any, error) {
	if e.source != nil {
		if len(args) > 0 && args[0].Bool() {
			return map[string]any{"detailsPending": true}, nil
		}
		if e.currentSession == nil {
			return nil, fmt.Errorf("ofd document is not opened")
		}
		if !e.source.navLoaded.Load() {
			if err := e.ensureSourceNavigation(); err != nil {
				return nil, err
			}
		}
		ctx := e.operationContext()
		attachments, attachErr, err := e.currentSession.attachmentInfos(ctx)
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"detailsPending":        true,
			"outlines":              e.currentSession.doc.OutlineInfos(),
			"hasOpenAction":         e.currentSession.hasDocumentOpenAction(),
			"hasInvoiceCandidates":  e.currentSession.Reader.HasInvoiceCandidates(),
			"attachments":           attachments,
			"signatureCount":        0,
			"signatures":            []signatureInfo{},
			"ofdSignatureProtected": false,
			"editVersion":           e.currentSession.currentEditRevision(),
		}
		if attachErr != "" {
			out["attachmentError"] = attachErr
		}
		if len(e.currentSession.importedSignatures) > 0 {
			out["importedSignatures"] = slices.Clone(e.currentSession.importedSignatures)
		}
		if len(e.currentSession.xlsxSheets) > 0 && !e.currentSession.editing && e.currentSession.editor == nil {
			out["xlsxSheets"] = slices.Clone(e.currentSession.xlsxSheets)
		}
		return out, nil
	}
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) > 0 && args[0].Bool() {
		done, err := e.currentSession.scanFontInfoBatch(e.operationContext())
		if err != nil {
			return nil, err
		}
		if !done {
			return map[string]bool{"detailsPending": true}, nil
		}
		return map[string]any{"fonts": e.currentSession.fontInfos, "fontCount": len(e.currentSession.fontInfos), "detailsPending": false, "editVersion": e.currentSession.currentEditRevision()}, nil
	}
	return e.currentSession.detailsContext(e.operationContext())
}

// documentImages 读取当前文档原始图片目录，支持按页面、模板复合路径或签章查询单图信息
// 入参: args 可选图片资源标识、零基页面索引及画布对象标识
// 返回: any 图片目录或单图元数据, error 读取错误
func (e *businessEngine) documentImages(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	if len(args) == 0 {
		return e.currentSession.Reader.Images(ctx)
	}
	id := strings.TrimSpace(optionalString(args[0]))
	pageIndex := -1
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		pageIndex = args[1].Int()
	}
	objectID := ""
	if len(args) > 2 {
		objectID = strings.TrimSpace(optionalString(args[2]))
	}
	if objectID == "" && strings.HasPrefix(id, "signature:") {
		objectID = id
	}
	if strings.HasPrefix(objectID, "signature:") {
		if pageIndex < 0 {
			return nil, fmt.Errorf("missing page index for signature image")
		}
		data, format, fileName, err := e.exportSignatureImageData(ctx, pageIndex, objectID, 300)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": objectID, "name": fileName, "format": format, "mime": imageFormatMIME(format), "size": len(data)}, nil
	}
	if pageIndex >= 0 && objectID != "" {
		targetPath, err := e.compositePath(objectID)
		if err != nil {
			return nil, err
		}
		if id == "" {
			id, err = e.resolveObjectImageResourceID(ctx, pageIndex, objectID)
			if err != nil {
				return nil, err
			}
		}
		if e.currentEditor != nil {
			var data []byte
			var format string
			var imgErr error
			e.withEditor(func() {
				data, format, imgErr = e.currentEditor.ImageDataAt(ctx, pageIndex, targetPath, id)
			})
			if imgErr != nil {
				return nil, imgErr
			}
			name := fmt.Sprintf("image_%s.%s", id, imageFormatExt(format))
			if info, infoErr := e.currentSession.Reader.ImageAt(ctx, pageIndex, targetPath, id); infoErr == nil && info.Name != "" {
				name = info.Name
			}
			return map[string]any{"id": id, "name": name, "format": format, "mime": imageFormatMIME(format), "size": len(data)}, nil
		}
		return e.currentSession.Reader.ImageAt(ctx, pageIndex, targetPath, id)
	}
	if pageIndex >= 0 && id != "" {
		if e.currentEditor != nil {
			var data []byte
			var format string
			var imgErr error
			e.withEditor(func() {
				data, format, imgErr = e.currentEditor.PageImageData(ctx, pageIndex, id)
			})
			if imgErr != nil {
				return nil, imgErr
			}
			name := fmt.Sprintf("image_%s.%s", id, imageFormatExt(format))
			if info, infoErr := e.currentSession.Reader.ImageAt(ctx, pageIndex, ofdgo.ObjectPath{}, id); infoErr == nil && info.Name != "" {
				name = info.Name
			}
			return map[string]any{"id": id, "name": name, "format": format, "mime": imageFormatMIME(format), "size": len(data)}, nil
		}
		return e.currentSession.Reader.ImageAt(ctx, pageIndex, ofdgo.ObjectPath{}, id)
	}
	return e.currentSession.Reader.Image(ctx, id)
}

// exportSignatureImageData 提取签章外观导出图片字节、格式与建议文件名，兼容编辑态与只读态
// 入参: ctx 取消上下文, pageIndex 零基页面索引, objectID 签章画布标识, dpi 渲染分辨率
// 返回: []byte 图片字节, string 格式名称, string 建议文件名, error 导出错误
func (e *businessEngine) exportSignatureImageData(ctx context.Context, pageIndex int, objectID string, dpi float64) ([]byte, string, string, error) {
	stampPath, err := parseSignatureStampPath(objectID)
	if err != nil {
		return nil, "", "", err
	}
	if e.currentEditor != nil {
		var data []byte
		var format string
		var fileName string
		var expErr error
		e.withEditor(func() {
			data, format, fileName, expErr = e.currentEditor.ExportSignatureStampImage(ctx, pageIndex, stampPath, dpi)
		})
		return data, format, fileName, expErr
	}
	if e.currentSession == nil || e.currentSession.Reader == nil {
		return nil, "", "", fmt.Errorf("ofd document is not opened")
	}
	editor, err := e.currentSession.Reader.EditorContext(ctx)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = editor.Close() }()
	e.syncEditorFontFS(editor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
	e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
	return editor.ExportSignatureStampImage(ctx, pageIndex, stampPath, dpi)
}

// resolveObjectImageResourceID 按页面及对象标识解析对应图片对象的资源标识，兼容编辑态与只读态
// 入参: ctx 取消上下文, pageIndex 零基页面索引, objectID 画布对象标识
// 返回: string 图片资源标识, error 查找或类型错误
func (e *businessEngine) resolveObjectImageResourceID(ctx context.Context, pageIndex int, objectID string) (string, error) {
	if pageIndex < 0 {
		return "", fmt.Errorf("missing page index for image object")
	}
	if e.currentEditor != nil {
		obj, err := e.editorObjectAt(pageIndex, objectID)
		if err != nil {
			return "", err
		}
		if obj.Type != "ImageObject" || obj.ImageObject == nil {
			return "", fmt.Errorf("object %q is not an image", objectID)
		}
		resID := strings.TrimSpace(obj.ImageObject.ResourceID)
		if resID == "" {
			return "", fmt.Errorf("image resource not found")
		}
		return resID, nil
	}
	if strings.HasPrefix(objectID, "template:") || strings.Contains(objectID, "/") || strings.HasPrefix(objectID, "annotation:") {
		targetPath, err := e.compositePath(objectID)
		if err != nil {
			return "", err
		}
		if len(targetPath.Children) == 0 {
			return "", fmt.Errorf("object %q is not an image", objectID)
		}
		if targetPath.Template != "" && len(targetPath.Children) == 1 {
			return e.findReadOnlyTemplateImageResourceID(ctx, objectID)
		}
		editor, err := e.currentSession.Reader.EditorContext(ctx)
		if err != nil {
			return "", err
		}
		defer func() { _ = editor.Close() }()
		parent := ofdgo.ObjectPath{ID: targetPath.ID, Template: targetPath.Template, Annotation: targetPath.Annotation, Children: slices.Clone(targetPath.Children[:len(targetPath.Children)-1])}
		members, err := editor.CompositeObjectsAt(pageIndex, parent, []int{targetPath.Children[len(targetPath.Children)-1]})
		if err != nil {
			return "", err
		}
		if len(members) == 0 || members[0].Object.Type != "ImageObject" || members[0].Object.ImageObject == nil {
			return "", fmt.Errorf("object %q is not an image", objectID)
		}
		resID := strings.TrimSpace(members[0].Object.ImageObject.ResourceID)
		if resID == "" {
			return "", fmt.Errorf("image resource not found")
		}
		return resID, nil
	}
	content, err := e.currentSession.pageContent(pageIndex)
	if err != nil {
		return "", err
	}
	for _, layer := range content.Content.Layer {
		if found := findPageImageResourceID(layer.Objects, objectID); found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("image resource not found")
}

// exportImages 分块保存单幅原始图片、作用域图片、签章图片或全部图片归档
// 入参: args 图片标识、可选零基页面索引与画布对象标识及末尾写出回调，空标识保存全部
// 返回: any 文件类型及元数据, error 读写错误
func (e *businessEngine) exportImages(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	id, writeFn, pageIndex, objectID, err := parseExportImagesArgs(args)
	if err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	writer := bufio.NewWriterSize(exportWriter{write: writeFn, ctx: ctx}, 1<<20)
	mime := "application/octet-stream"
	out := map[string]any{}
	if objectID == "" && strings.HasPrefix(id, "signature:") {
		objectID = id
	}
	if strings.HasPrefix(objectID, "signature:") {
		if pageIndex < 0 {
			return nil, fmt.Errorf("missing page index for signature image")
		}
		data, format, fileName, err := e.exportSignatureImageData(ctx, pageIndex, objectID, 300)
		if err != nil {
			return nil, err
		}
		if _, err := writer.Write(data); err != nil {
			return nil, err
		}
		mime = imageFormatMIME(format)
		out["name"], out["format"], out["size"] = fileName, format, len(data)
	} else if pageIndex >= 0 && objectID != "" {
		targetPath, err := e.compositePath(objectID)
		if err != nil {
			return nil, err
		}
		if id == "" {
			id, err = e.resolveObjectImageResourceID(ctx, pageIndex, objectID)
			if err != nil {
				return nil, err
			}
		}
		if e.currentEditor != nil {
			data, format, err := e.currentEditor.ImageDataAt(ctx, pageIndex, targetPath, id)
			if err != nil {
				return nil, err
			}
			if _, err := writer.Write(data); err != nil {
				return nil, err
			}
			name := fmt.Sprintf("image_%s.%s", id, imageFormatExt(format))
			if info, infoErr := e.currentSession.Reader.ImageAt(ctx, pageIndex, targetPath, id); infoErr == nil && info.Name != "" {
				name = info.Name
			}
			mime = imageFormatMIME(format)
			out["name"], out["format"], out["size"] = name, format, len(data)
		} else {
			meta, err := e.currentSession.Reader.ImageAt(ctx, pageIndex, targetPath, id)
			if err != nil {
				return nil, err
			}
			input, err := e.currentSession.Reader.OpenImageAt(ctx, pageIndex, targetPath, id)
			if err != nil {
				return nil, err
			}
			defer input.Close()
			if _, err := io.Copy(writer, input); err != nil {
				return nil, err
			}
			if meta.Format != "" {
				mime = imageFormatMIME(meta.Format)
				out["format"] = meta.Format
			}
			if meta.Name != "" {
				out["name"] = meta.Name
			}
		}
	} else if id != "" {
		if pageIndex >= 0 {
			if e.currentEditor != nil {
				data, format, err := e.currentEditor.PageImageData(ctx, pageIndex, id)
				if err != nil {
					return nil, err
				}
				if _, err := writer.Write(data); err != nil {
					return nil, err
				}
				name := fmt.Sprintf("image_%s.%s", id, imageFormatExt(format))
				if info, infoErr := e.currentSession.Reader.ImageAt(ctx, pageIndex, ofdgo.ObjectPath{}, id); infoErr == nil && info.Name != "" {
					name = info.Name
				}
				mime = imageFormatMIME(format)
				out["name"], out["format"], out["size"] = name, format, len(data)
			} else {
				input, err := e.currentSession.Reader.OpenImageAt(ctx, pageIndex, ofdgo.ObjectPath{}, id)
				if err != nil {
					return nil, err
				}
				defer input.Close()
				if _, err := io.Copy(writer, input); err != nil {
					return nil, err
				}
			}
		} else if e.currentEditor != nil {
			data, format, err := e.currentEditor.ImageData(ctx, id)
			if err != nil {
				return nil, err
			}
			if _, err := writer.Write(data); err != nil {
				return nil, err
			}
			name := fmt.Sprintf("image_%s.%s", id, imageFormatExt(format))
			if info, infoErr := e.currentSession.Reader.Image(ctx, id); infoErr == nil && info.Name != "" {
				name = info.Name
			}
			mime = imageFormatMIME(format)
			out["name"], out["format"], out["size"] = name, format, len(data)
		} else {
			input, err := e.currentSession.Reader.OpenImage(ctx, id)
			if err != nil {
				return nil, err
			}
			defer input.Close()
			if _, err := io.Copy(writer, input); err != nil {
				return nil, err
			}
		}
	} else {
		mime = "application/zip"
		if err := e.currentSession.Reader.WriteImagesZIP(ctx, writer); err != nil {
			return nil, err
		}
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	out["mime"] = mime
	return successResult(out), nil
}

// exportAttachment 分块导出附件
// 入参: args 浏览器参数
// 返回: any 附件数据, error 错误信息
func (e *businessEngine) exportAttachment(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	stream, err := e.currentSession.Reader.OpenAttachmentContext(e.operationContext(), args[0].String())
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	writer := bufio.NewWriterSize(exportWriter{write: args[1], ctx: e.operationContext()}, 1<<20)
	if _, err := io.Copy(writer, stream); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"mime": "application/octet-stream",
	}), nil
}

// exportMedia 分块读取文档音视频，播放由浏览器负责
// 入参: args 资源标识和分块接收函数
// 返回: any 媒体格式, error 资源或读取错误
func (e *businessEngine) exportMedia(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	media, err := e.currentSession.Reader.Media(args[0].String())
	if err != nil {
		return nil, err
	}
	stream, err := e.currentSession.Reader.OpenMedia(media.ID)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	writer := bufio.NewWriterSize(exportWriter{write: args[1], ctx: e.operationContext()}, 1<<20)
	if _, err := io.Copy(writer, stream); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"format": media.Format, "kind": media.Type}), nil
}

// documentResources 读取当前文档和版本的资源摘要及引用总数，不执行媒体动作
// 入参: args 可选的取消检查回调
// 返回: any 资源摘要, error 读取错误
func (e *businessEngine) documentResources(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	if len(args) == 1 {
		operation := e.newOutputContext(args[0])
		defer operation.cancel()
		operation.interval = 255
		ctx = operation
	}
	return e.currentSession.Reader.ResourceSummaries(ctx)
}

// documentDeclaredResources 读取当前文档级声明资源与附件摘要，不扫描全书页面引用
// 入参: args 保留参数
// 返回: any 文档级资源摘要, error 读取错误
func (e *businessEngine) documentDeclaredResources(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	return e.currentSession.Reader.DeclaredResourceSummaries(e.operationContext())
}

// documentResourceReferences 分页读取选中资源的引用位置
// 入参: args 资源类型、标识、零基起始位置和最大数量
// 返回: any 引用列表, error 参数或读取错误
func (e *businessEngine) documentResourceReferences(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 4 {
		return nil, fmt.Errorf("invalid resource reference request")
	}
	return e.currentSession.Reader.ResourceReferences(e.operationContext(), args[0].String(), args[1].String(), args[2].Int(), args[3].Int())
}

// resourceTargets 列出当前页可绑定指定资源的图元及已有绑定状态
// 入参: args 零基页码、资源类型和标识
// 返回: any 图元列表, error 页面读取错误
func (e *businessEngine) resourceTargets(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) != 3 {
		return nil, fmt.Errorf("invalid resource target arguments")
	}
	return e.currentEditor.ResourceTargets(e.operationContext(), args[1].String(), args[2].String(), args[0].Int())
}

// documentInvoices 获取发票列表与格式能力
// 入参: args 空参数
// 返回: any 发票提取结果与格式列表, error 读取错误
func (e *businessEngine) documentInvoices(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 0 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	r, close, err := e.currentInvoiceReader()
	if err != nil {
		return nil, err
	}
	defer close()
	report, err := r.InvoicesContext(e.operationContext())
	if err != nil {
		return nil, err
	}
	return map[string]any{"report": report, "formats": ofdgo.InvoiceFormats()}, nil
}

// currentInvoiceReader 获取当前发票读取器
// 返回: *ofdgo.Reader 当前读取器, func() 快照释放函数, error 快照错误
func (e *businessEngine) currentInvoiceReader() (*ofdgo.Reader, func(), error) {
	r, err := e.activeReader(e.operationContext())
	if err != nil {
		return nil, nil, err
	}
	if e.currentSession != nil && r == e.currentSession.Reader {
		return r, func() {}, nil
	}
	return r, func() { _ = r.Close() }, nil
}

// decodeInvoiceRequest 解析发票参数并校验文档状态
// 入参: args 单个JSON操作对象
// 返回: invoiceRequest 操作参数, error 参数或过期状态错误
func (e *businessEngine) decodeInvoiceRequest(args []platformValue) (invoiceRequest, error) {
	var request invoiceRequest
	if e.currentSession == nil || len(args) != 1 || args[0].Type() != platformTypeString {
		return request, fmt.Errorf("invalid invoice arguments")
	}
	data := args[0].String()
	if err := json.Unmarshal([]byte(data), &request); err != nil {
		return request, err
	}
	var presence struct {
		Operations []struct {
			Index *int `json:"index"`
		} `json:"operations"`
	}
	if err := json.Unmarshal([]byte(data), &presence); err != nil {
		return request, err
	}
	for i := range presence.Operations {
		request.Operations[i].indexProvided = presence.Operations[i].Index != nil
	}
	index := e.currentSession.Reader.DocumentIndex()
	if request.DocumentIndex != nil && *request.DocumentIndex != index {
		return request, fmt.Errorf("invoice document has changed")
	}
	if request.Version != nil {
		version, err := e.currentSession.Reader.DocumentVersionID()
		if err != nil {
			return request, err
		}
		if *request.Version != version {
			return request, fmt.Errorf("invoice document version has changed")
		}
	}
	if request.Revision != nil && (e.currentEditor == nil || *request.Revision != e.currentEditor.Revision()) {
		return request, fmt.Errorf("invoice editing revision has changed")
	}
	return request, nil
}

// documentInvoice 获取发票详情与票面关联
// 入参: args 来源及来源内发票索引，新建时提供发票模型
// 返回: any 发票详情, error 来源、索引或读取错误
func (e *businessEngine) documentInvoice(args []platformValue) (any, error) {
	request, err := e.decodeInvoiceRequest(args)
	if err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	if request.Source.Kind == "" {
		return map[string]any{"invoice": request.Invoice, "fields": ofdgo.InvoiceFields(request.Invoice)}, nil
	}
	r, close, err := e.currentInvoiceReader()
	if err != nil {
		return nil, err
	}
	defer close()
	data, err := r.ExportInvoice(ctx, request.Source)
	if err != nil {
		return nil, err
	}
	report, err := ofdgo.DecodeInvoices(ctx, data)
	if request.Source.Kind == "tag" && len(report.Invoices) == 0 {
		report, err = r.ReadInvoice(ctx, request.Source)
	}
	if err != nil {
		return nil, err
	}
	if request.Index < 0 || request.Index >= len(report.Invoices) {
		return nil, fmt.Errorf("invoice index out of range")
	}
	value := report.Invoices[request.Index]
	standardLabel := value.Standard
	switch value.Standard {
	case ofdgo.InvoiceStandardEDRM2019:
		standardLabel = "电子发票/2019"
	case ofdgo.InvoiceStandardObjectReference:
		standardLabel = "发票标引"
	}
	capabilities, err := r.InvoiceCapabilities(ctx, request.Source, request.Index)
	if err != nil {
		return nil, err
	}
	bindings, bindingErr := r.InvoiceBindings(ctx, request.Source, request.Index)
	if bindingErr != nil {
		report.Issues = append(report.Issues, ofdgo.InvoiceIssue{Code: "binding-error", Message: bindingErr.Error(), Source: request.Source})
	}
	return map[string]any{"invoice": value, "standardLabel": standardLabel, "fields": ofdgo.InvoiceFields(value), "capabilities": capabilities, "bindings": bindings, "digest": ofdgo.InvoiceDigest(data), "xml": string(data), "issues": report.Issues}, nil
}

// matchDocumentInvoiceBindings 按双向唯一原则自动匹配发票字段与页面文字图元
// 入参: args 来源与发票索引
// 返回: any 建议绑定列表, error 来源、索引或匹配错误
func (e *businessEngine) matchDocumentInvoiceBindings(args []platformValue) (any, error) {
	request, err := e.decodeInvoiceRequest(args)
	if err != nil {
		return nil, err
	}
	r, close, err := e.currentInvoiceReader()
	if err != nil {
		return nil, err
	}
	defer close()
	bindings, err := r.MatchInvoiceBindings(e.operationContext(), request.Source, request.Index)
	if err != nil {
		return nil, err
	}
	return map[string]any{"bindings": bindings}, nil
}

// exportDocumentInvoice 导出发票原文
// 入参: args 发票来源
// 返回: any 原始字节, error 来源或读取错误
func (e *businessEngine) exportDocumentInvoice(args []platformValue) (any, error) {
	request, err := e.decodeInvoiceRequest(args)
	if err != nil {
		return nil, err
	}
	r, close, err := e.currentInvoiceReader()
	if err != nil {
		return nil, err
	}
	defer close()
	data, err := r.ExportInvoice(e.operationContext(), request.Source)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(data)}), nil
}

// validateDocumentInvoice 校验发票草稿
// 入参: args 发票模型或来源、草稿操作与原始摘要
// 返回: any 字段与票面诊断, error 校验或读取错误
func (e *businessEngine) validateDocumentInvoice(args []platformValue) (any, error) {
	request, err := e.decodeInvoiceRequest(args)
	if err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	if request.Operation == "" {
		switch {
		case len(request.Operations) != 0:
			request.Operation = "batch"
		case len(request.Changes) != 0:
			request.Operation = "patch"
		case request.XML != "":
			request.Operation = "replace"
			if request.Source.Kind == "" {
				request.Operation = "import"
			}
		}
	}
	if request.Operation != "" {
		return e.validateInvoiceDraft(ctx, request)
	}
	issues, err := ofdgo.ValidateInvoice(ctx, request.Invoice)
	if err != nil {
		return nil, err
	}
	var appearance []ofdgo.InvoiceIssue
	if request.Source.Kind != "" {
		r, close, err := e.currentInvoiceReader()
		if err != nil {
			return nil, err
		}
		defer close()
		appearance, err = r.CheckInvoiceAppearance(ctx, request.Source, request.Index)
		if err != nil {
			appearance = append(appearance, ofdgo.InvoiceIssue{Code: "appearance-error", Message: err.Error(), Source: request.Source})
		}
	}
	return map[string]any{"issues": issues, "appearance": appearance}, nil
}

// validateInvoiceDraft 在独立快照中校验发票修改
// 入参: ctx 取消上下文, request 已核对当前文档状态的操作
// 返回: any 草稿发票及诊断, error 演练或读取错误
func (e *businessEngine) validateInvoiceDraft(ctx context.Context, request invoiceRequest) (any, error) {
	r, close, err := e.currentInvoiceReader()
	if err != nil {
		return nil, err
	}
	defer close()
	editor, err := r.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = editor.Close() }()
	request.Operations = append([]invoiceRequest(nil), request.Operations...)
	for i := range request.Operations {
		operation := &request.Operations[i]
		if operation.Revision != nil && (e.currentEditor == nil || *operation.Revision != e.currentEditor.Revision()) {
			return nil, fmt.Errorf("invoice editing revision has changed")
		}
		operation.Revision = nil
	}
	var result ofdgo.InvoiceUpdateResult
	if err := editor.Transaction(func(next *ofdgo.Editor) error {
		var err error
		result, err = e.applyInvoiceRequest(ctx, next, request)
		return err
	}); err != nil {
		return nil, err
	}
	issues := append([]ofdgo.InvoiceIssue(nil), result.Issues...)
	var appearance []ofdgo.InvoiceIssue
	if request.Operation == "delete" {
		return map[string]any{"issues": issues, "appearance": appearance}, nil
	}
	source := result.Source
	if source.Kind == "" {
		source = request.Source
	}
	view, err := editor.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	data, err := view.ExportInvoice(ctx, source)
	if err != nil {
		return nil, err
	}
	report, err := ofdgo.DecodeInvoices(ctx, data)
	if source.Kind == "tag" && len(report.Invoices) == 0 {
		report, err = view.ReadInvoice(ctx, source)
	}
	if err != nil {
		return nil, err
	}
	issues = append(issues, report.Issues...)
	for index, invoice := range report.Invoices {
		validation, err := ofdgo.ValidateInvoice(ctx, invoice)
		if err != nil {
			return nil, err
		}
		for i := range validation {
			validation[i].Source = source
		}
		issues = append(issues, validation...)
		checks, err := view.CheckInvoiceAppearance(ctx, source, index)
		if err != nil {
			appearance = append(appearance, ofdgo.InvoiceIssue{Code: "appearance-error", Message: err.Error(), Source: source})
		} else {
			appearance = append(appearance, checks...)
		}
	}
	return map[string]any{"issues": issues, "appearance": appearance, "invoices": report.Invoices}, nil
}

// changeDocumentInvoice 提交发票修改
// 入参: args 操作及业务参数
// 返回: any 编辑状态与签名诊断, error 校验或提交错误
func (e *businessEngine) changeDocumentInvoice(args []platformValue) (any, error) {
	request, err := e.decodeInvoiceRequest(args)
	if err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	var result ofdgo.InvoiceUpdateResult
	info, err := e.changeAtomicObjects(func() error {
		if err := e.syncEditorTarget(ctx); err != nil {
			return err
		}
		return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
			var err error
			result, err = e.applyInvoiceRequest(ctx, editor, request)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	return invoiceEditorInfo{editorInfo: info.(editorInfo), InvoiceResult: result}, nil
}

// prepareInvoiceLayout 在发票创建事务内导入票面字体，不修改调用方布局
// 入参: ctx 取消上下文, editor 事务编辑器, request 发票请求
// 返回: error 字体处理错误
func (e *businessEngine) prepareInvoiceLayout(ctx context.Context, editor *ofdgo.Editor, request *invoiceRequest) error {
	if request.Options.Layout == nil || len(request.FontData) == 0 {
		return nil
	}
	layout := *request.Options.Layout
	request.Options.Layout = &layout
	file := ofdgo.FontFile{Data: request.FontData}
	if layout.Font != "" {
		return editor.EmbedFont(ctx, layout.Font, file, 0)
	}
	id, err := editor.AddFont(file, 0)
	if err != nil {
		return err
	}
	layout.Font = id
	return nil
}

// applyInvoiceRequest 校验来源摘要并执行发票操作
// 入参: ctx 取消上下文, editor 事务编辑器, request 操作参数
// 返回: ofdgo.InvoiceUpdateResult 提交结果, error 校验或写入错误
func (e *businessEngine) applyInvoiceRequest(ctx context.Context, editor *ofdgo.Editor, request invoiceRequest) (ofdgo.InvoiceUpdateResult, error) {
	var result ofdgo.InvoiceUpdateResult
	if request.Operation == "batch" {
		return e.applyInvoiceBatch(ctx, editor, request)
	}
	if len(request.Operations) != 0 {
		return result, fmt.Errorf("invoice operations require batch action")
	}
	err := func() error {
		if request.Operation != "create" && request.Operation != "import" {
			data, err := editor.ExportInvoice(ctx, request.Source)
			if err != nil {
				return err
			}
			if request.Digest == "" || ofdgo.InvoiceDigest(data) != request.Digest {
				return fmt.Errorf("invoice source has changed")
			}
		}
		switch request.Operation {
		case "create", "import":
			var source ofdgo.InvoiceSource
			var err error
			if err = e.prepareInvoiceLayout(ctx, editor, &request); err != nil {
				return err
			}
			if request.Operation == "create" {
				source, err = editor.CreateInvoice(ctx, request.Invoice, request.Options)
			} else {
				source, err = editor.ImportInvoice(ctx, []byte(request.XML), request.Options)
			}
			result.Source = source
			return err
		case "set":
			var err error
			result, err = editor.SetInvoice(ctx, request.Source, request.Digest, request.Index, request.Invoice, request.Synchronize)
			return err
		case "patch":
			for i := range request.Changes {
				request.Changes[i].Source.Kind = request.Source.Kind
				request.Changes[i].Source.ID = request.Source.ID
				request.Changes[i].Source.FileLoc = request.Source.FileLoc
				if request.Source.NodePath != "" {
					request.Changes[i].Source.NodePath = request.Source.NodePath + request.Changes[i].Source.NodePath
				}
			}
			var err error
			result, err = editor.EditInvoice(ctx, request.Source, request.Digest, request.Changes, request.Synchronize)
			return err
		case "replace":
			var err error
			result, err = editor.UpdateInvoice(ctx, request.Source, request.Digest, []byte(request.XML), request.Synchronize)
			return err
		case "delete":
			return editor.DeleteInvoice(ctx, request.Source, request.Digest)
		case "bindings":
			return editor.SetInvoiceBindings(ctx, request.Source, request.Index, request.Bindings)
		case "generate":
			if len(request.FontData) != 0 {
				file := ofdgo.FontFile{Data: request.FontData}
				if request.Layout.Font == "" {
					id, err := editor.AddFont(file, 0)
					if err != nil {
						return err
					}
					request.Layout.Font = id
				} else if err := editor.EmbedFont(ctx, request.Layout.Font, file, 0); err != nil {
					return err
				}
			}
			return editor.GenerateInvoicePages(ctx, request.Source, request.Index, request.Layout)
		case "sync":
			data, err := editor.ExportInvoice(ctx, request.Source)
			if err != nil {
				return err
			}
			result, err = editor.UpdateInvoice(ctx, request.Source, request.Digest, data, true)
			return err
		default:
			return fmt.Errorf("unsupported invoice action")
		}
	}()
	if err != nil {
		return ofdgo.InvoiceUpdateResult{}, err
	}
	return result, nil
}

// applyInvoiceBatch 合并发票修改并同步票面
// 入参: ctx 取消上下文, editor 事务编辑器, request 批次及原始来源
// 返回: ofdgo.InvoiceUpdateResult 提交结果, error 冲突或写入错误
func (e *businessEngine) applyInvoiceBatch(ctx context.Context, editor *ofdgo.Editor, request invoiceRequest) (ofdgo.InvoiceUpdateResult, error) {
	var result ofdgo.InvoiceUpdateResult
	data, err := editor.ExportInvoice(ctx, request.Source)
	if err != nil {
		return result, err
	}
	if request.Digest == "" || ofdgo.InvoiceDigest(data) != request.Digest {
		return result, fmt.Errorf("invoice source has changed")
	}
	if len(request.Operations) == 0 {
		return result, fmt.Errorf("invalid invoice batch size")
	}
	report, err := ofdgo.DecodeInvoices(ctx, data)
	if request.Source.Kind == "tag" && len(report.Invoices) == 0 {
		view, viewErr := editor.Reader(ctx)
		if viewErr != nil {
			return result, viewErr
		}
		defer view.Close()
		report, err = view.ReadInvoice(ctx, request.Source)
	}
	if err != nil {
		return result, err
	}
	if request.Index < 0 || request.Index >= len(report.Invoices) {
		return result, fmt.Errorf("invoice index out of range")
	}
	paths := make(map[string]bool)
	for _, fact := range report.Invoices[request.Index].Facts {
		paths[fact.Source.NodePath] = true
	}
	for _, item := range report.Invoices[request.Index].Items {
		for _, fact := range item.Fields {
			paths[fact.Source.NodePath] = true
		}
	}
	request.Operations = append([]invoiceRequest(nil), request.Operations...)
	for i := range request.Operations {
		operation := &request.Operations[i]
		if (operation.indexProvided || operation.Index != 0) && operation.Index != request.Index {
			return result, fmt.Errorf("invoice batch cannot span candidates")
		}
		operation.Index = request.Index
	}
	document := editor.DocumentIndex()
	version, err := editor.DocumentVersionID()
	if err != nil {
		return result, err
	}
	revision := editor.Revision()
	models, bindings := make(map[int]bool), make(map[int]bool)
	patched := make(map[string]bool)
	hasPatch := false
	for _, operation := range request.Operations {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if len(operation.Operations) != 0 || operation.Operation == "batch" || operation.Synchronize {
			return result, fmt.Errorf("nested invoice batch or synchronization is not supported")
		}
		if operation.Source != (ofdgo.InvoiceSource{}) && operation.Source != request.Source {
			return result, fmt.Errorf("invoice batch cannot span sources")
		}
		if operation.Digest != "" && operation.Digest != request.Digest {
			return result, fmt.Errorf("invoice batch requires one original digest")
		}
		if operation.DocumentIndex != nil && *operation.DocumentIndex != document || operation.Version != nil && *operation.Version != version || operation.Revision != nil && *operation.Revision != revision {
			return result, fmt.Errorf("invoice batch scope has changed")
		}
		switch operation.Operation {
		case "set":
			if models[operation.Index] {
				return result, fmt.Errorf("duplicate invoice model update")
			}
			models[operation.Index] = true
		case "patch":
			if len(operation.Changes) == 0 {
				return result, fmt.Errorf("empty invoice field update")
			}
			hasPatch = true
			for _, change := range operation.Changes {
				if change.Source.Kind != "" && change.Source.Kind != request.Source.Kind || change.Source.ID != "" && change.Source.ID != request.Source.ID || change.Source.FileLoc != "" && change.Source.FileLoc != request.Source.FileLoc {
					return result, fmt.Errorf("invoice patch cannot span sources")
				}
				if change.Source.NodePath == "" || patched[change.Source.NodePath] {
					return result, fmt.Errorf("duplicate or missing invoice field path")
				}
				if !paths[change.Source.NodePath] {
					return result, fmt.Errorf("invoice patch cannot span candidates")
				}
				if change.Revision != "" && change.Revision != request.Digest {
					return result, fmt.Errorf("invoice field revision has changed")
				}
				patched[change.Source.NodePath] = true
			}
		case "bindings":
			if bindings[operation.Index] {
				return result, fmt.Errorf("duplicate invoice binding update")
			}
			bindings[operation.Index] = true
		default:
			return result, fmt.Errorf("unsupported invoice batch action")
		}
	}
	var changes []ofdgo.InvoiceFieldChange
	var setOp *invoiceRequest
	for i := range request.Operations {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		operation := &request.Operations[i]
		switch operation.Operation {
		case "set":
			setOp = operation
		case "patch":
			changes = append(changes, operation.Changes...)
		}
	}
	if len(changes) != 0 {
		for i := range changes {
			changes[i].Revision = request.Digest
			changes[i].Source.Kind = ""
			changes[i].Source.ID = ""
			changes[i].Source.FileLoc = ""
		}
		data, err = ofdgo.PatchInvoice(ctx, data, changes)
		if err != nil {
			return result, err
		}
	}
	if setOp != nil {
		targetInvoice := setOp.Invoice
		if hasPatch {
			patchedReport, parseErr := ofdgo.DecodeInvoices(ctx, data)
			if parseErr != nil {
				return result, parseErr
			}
			if setOp.Index < 0 || setOp.Index >= len(patchedReport.Invoices) {
				return result, fmt.Errorf("invoice index out of range")
			}
			targetInvoice = mergeInvoiceModelChanges(report.Invoices[setOp.Index], setOp.Invoice, patchedReport.Invoices[setOp.Index])
		}
		data, err = ofdgo.UpdateInvoiceXML(ctx, data, setOp.Index, targetInvoice)
		if err != nil {
			return result, err
		}
	}
	for _, operation := range request.Operations {
		if operation.Operation == "bindings" {
			if err := editor.SetInvoiceBindings(ctx, request.Source, operation.Index, operation.Bindings); err != nil {
				return result, err
			}
		}
	}
	return editor.UpdateInvoice(ctx, request.Source, request.Digest, data, request.Synchronize)
}

// resourceLocations 定位当前文档与版本中的资源引用实例
// 入参: args 资源类型、标识和引用索引
// 返回: any 页面图元范围, error 引用或度量错误
func (e *businessEngine) resourceLocations(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 3 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	return e.currentSession.Renderer.ResourceLocations(e.operationContext(), args[0].String(), args[1].String(), args[2].Int())
}

// fontPreview 使用当前文档和版本的字形轮廓生成独立预览
// 入参: args 字体资源标识及可选字形映射标记
// 返回: any SVG数据, error 字体或绘制错误
func (e *businessEngine) fontPreview(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 1 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var output bytes.Buffer
	if err := e.currentSession.Renderer.RenderFontPreview(e.operationContext(), args[0].String(), &output); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(output.Bytes())}), nil
}

// changeResource 调用库层资源编辑，浏览器不改写资源声明和包路径
// 入参: args 操作、类型、标识、格式、数据、页码和图元标识
// 返回: any 编辑状态, error 资源操作错误
func (e *businessEngine) changeResource(args []platformValue) (any, error) {
	if len(args) != 7 {
		return nil, fmt.Errorf("invalid resource arguments")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		action, kind, id := args[0].String(), args[1].String(), args[2].String()
		switch action {
		case "delete":
			return e.currentEditor.DeleteResource(ctx, kind, id)
		case "bind", "unbind":
			if kind == "Attachment" {
				return e.currentEditor.BindAttachment(ctx, id, args[5].Int(), args[6].String(), action == "bind")
			}
			if kind != "Audio" && kind != "Video" {
				return fmt.Errorf("resource does not support actions")
			}
			return e.currentEditor.BindMedia(ctx, id, args[5].Int(), args[6].String(), action == "bind")
		case "add", "replace":
			data, err := e.bytesFromJS(args[4])
			if err != nil {
				return err
			}
			if action == "add" {
				_, err = e.currentEditor.ImportMedia(ctx, kind, args[3].String(), data)
				return err
			}
			return e.currentEditor.ReplaceResource(ctx, kind, id, args[3].String(), data)
		default:
			return fmt.Errorf("unsupported resource action")
		}
	})
}

// exportResource 分块导出当前资源的原始文件，不接收任意包路径
// 入参: args 类型及标识的JSON数组、分块接收函数
// 返回: any 输出格式, error 读取或写入错误
func (e *businessEngine) exportResource(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 2 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var key [2]string
	if err := json.Unmarshal([]byte(args[0].String()), &key); err != nil {
		return nil, err
	}
	stream, err := e.currentSession.Reader.OpenResource(e.operationContext(), key[0], key[1])
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	writer := bufio.NewWriterSize(exportWriter{write: args[1], ctx: e.operationContext()}, 1<<20)
	if _, err := io.Copy(writer, stream); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/octet-stream"}), nil
}

// svgFontData 读取SVG字体资源
// 入参: args 浏览器参数
// 返回: any 字体数据, error 错误信息
func (e *businessEngine) svgFontData(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	data, err := e.currentSession.svgFontData(args[0].String())
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(data)}), nil
}

// previewHooks 合并业务引擎与当前会话上的原生直通预览钩子配置
// 返回: renderPreviewHooks 生效预览钩子
func (e *businessEngine) previewHooks() renderPreviewHooks {
	hooks := renderPreviewHooks{
		imageURLPrefix:    e.imageURLPrefix,
		knownResource:     e.knownResource,
		readOnlyResources: e.readOnlyResources,
	}
	if e.currentSession != nil {
		if hooks.imageURLPrefix == "" {
			hooks.imageURLPrefix = e.currentSession.imageURLPrefix
		}
		if hooks.knownResource == nil {
			hooks.knownResource = e.currentSession.knownResource
		}
		if !hooks.readOnlyResources {
			hooks.readOnlyResources = e.currentSession.readOnlyResources
		}
	}
	return hooks
}

// ensureEditorPreviewPage 在懒加载编辑态按需将指定页面物化并增量同步至当前主预览阅读器，严禁操作派生工作会话
// 入参: ctx 取消上下文, index 零基页面索引
// 返回: error 同步或取消错误
func (e *businessEngine) ensureEditorPreviewPage(ctx context.Context, index int) error {
	if e.currentEditor == nil || e.currentSession == nil || e.currentSession.Reader == nil || e.currentSession.source != nil {
		return nil
	}
	sess := e.currentSession
	sess.editorSyncedMu.Lock()
	already := sess.editorSyncedPages != nil && sess.editorSyncedPages[index]
	sess.editorSyncedMu.Unlock()
	if already {
		return nil
	}
	var syncErr error
	e.withEditor(func() {
		if !e.currentEditor.HasPendingSource() {
			return
		}
		sess.editorSyncedMu.Lock()
		synced := sess.editorSyncedPages != nil && sess.editorSyncedPages[index]
		sess.editorSyncedMu.Unlock()
		if synced {
			return
		}
		if e.forkLock != nil {
			e.forkLock.Lock()
		}
		syncErr = e.currentEditor.SyncPreviewReader(ctx, sess.Reader, []int{index})
		if syncErr == nil {
			sess.Renderer.RebindReaderIncremental(sess.Reader)
			sess.clearBackendRenderers()
		}
		if e.forkLock != nil {
			e.forkLock.Unlock()
		}
		if syncErr != nil {
			return
		}
		sess.invalidatePageCache(index)
		sess.editorSyncedMu.Lock()
		if sess.editorSyncedPages == nil {
			sess.editorSyncedPages = make(map[int]bool)
		}
		sess.editorSyncedPages[index] = true
		sess.editorSyncedMu.Unlock()
		sess.sourceSyncGen.Add(1)
	})
	return syncErr
}

// renderPageTyped 以强类型零装箱方式渲染OFD页面，供renderPage与NativeEngine.RenderPageDirect复用
// 入参: args 页面索引、后端组合、DPI、光栅开关、已持有字体和图片、仅预览开关、可选调度优先级、可选光栅格式、JPEG质量、延迟文本开关及对象模式
// 返回: DirectRenderPageResult 强类型页面渲染结果, error 错误信息
func (e *businessEngine) renderPageTyped(args []platformValue) (DirectRenderPageResult, error) {
	if e.currentSession == nil {
		return DirectRenderPageResult{}, fmt.Errorf("ofd document is not opened")
	}
	if len(args) == 0 || args[0].Type() != platformTypeNumber {
		return DirectRenderPageResult{}, fmt.Errorf("missing page index")
	}
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return DirectRenderPageResult{}, err
	}
	pageIndex := args[0].Int()
	backend, dpi := "default", 150.0
	if len(args) > 1 && args[1].Type() == platformTypeString {
		backend = args[1].String()
	}
	if len(args) > 2 && args[2].Type() == platformTypeNumber {
		dpi = args[2].Float()
	}
	raster := len(args) > 3 && args[3].Type() == platformTypeBoolean && args[3].Bool()
	preview := len(args) > 6 && args[6].Type() == platformTypeBoolean && args[6].Bool()
	rasterFormat := ""
	if len(args) > 8 && args[8].Type() == platformTypeString {
		rasterFormat = args[8].String()
	}
	jpegQuality := 0
	if len(args) > 9 && args[9].Type() == platformTypeNumber {
		jpegQuality = args[9].Int()
	}
	skipText := len(args) > 10 && args[10].Type() == platformTypeBoolean && args[10].Bool()
	textDeferred := skipText && !preview
	objectsMode, rawBitmap, detachedBlobs := parseRenderPageExtras(args, skipText)
	var known map[string]bool
	for i := 4; i < min(len(args), 6); i++ {
		known = parseKnownResourceArg(args[i], known)
	}
	if _, err := e.currentSession.setBackend(backend); err != nil {
		return DirectRenderPageResult{}, err
	}
	e.currentSession.restoreCaches()
	if e.currentEditor != nil && e.currentSession.editing {
		if err := e.ensureEditorPreviewPage(ctx, pageIndex); err != nil {
			return DirectRenderPageResult{}, err
		}
		page, err := e.currentEditor.PageContext(ctx, pageIndex)
		if err != nil {
			return DirectRenderPageResult{}, err
		}
		if err := e.syncEditorPageIDs(pageIndex, page); err != nil {
			return DirectRenderPageResult{}, err
		}
	}
	hooks := e.previewHooks()
	hooks.rawBitmap = rawBitmap && raster
	page, err := e.currentSession.renderPageWithHooks(pageIndex, backend, dpi, raster, preview, textDeferred, known, rasterFormat, jpegQuality, hooks)
	if err != nil {
		return DirectRenderPageResult{}, err
	}
	if e.currentEditor != nil {
		e.syncEditorBackends(e.currentEditor, e.currentSession.Renderer.Backends())
	}
	if err := ctx.Err(); err != nil {
		return DirectRenderPageResult{}, err
	}
	var textData []byte
	var annotations []byte
	var objects []any
	objectsDeferred := false
	if preview || textDeferred {
		textData = []byte("{}")
	} else {
		text, textErr := e.currentSession.pageText(pageIndex)
		if textErr != nil {
			return DirectRenderPageResult{}, textErr
		}
		if err := ctx.Err(); err != nil {
			return DirectRenderPageResult{}, err
		}
		textData, err = marshalPageTextPayload(text)
		if err != nil {
			return DirectRenderPageResult{}, err
		}
		if e.currentEditor != nil && e.currentSession.editing {
			switch objectsMode {
			case "none":
				objectsDeferred = true
			case "lite":
				objects, err = e.editorObjectsLite(pageIndex)
			default:
				objects, err = e.editorObjects(pageIndex, text)
			}
			if err != nil {
				return DirectRenderPageResult{}, err
			}
		}
	}
	if !preview && textDeferred && e.currentEditor != nil && e.currentSession.editing {
		switch objectsMode {
		case "none":
			objectsDeferred = true
		case "lite":
			objects, err = e.editorObjectsLite(pageIndex)
			if err != nil {
				return DirectRenderPageResult{}, err
			}
		default:
			text, textErr := e.currentSession.pageText(pageIndex)
			if textErr != nil {
				return DirectRenderPageResult{}, textErr
			}
			objects, err = e.editorObjects(pageIndex, text)
			if err != nil {
				return DirectRenderPageResult{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return DirectRenderPageResult{}, err
	}
	var links []any
	if preview {
		annotations = []byte("[]")
	} else {
		if page.Annotations == nil {
			annotations = []byte("[]")
		} else {
			annotations, err = json.Marshal(page.Annotations)
			if err != nil {
				return DirectRenderPageResult{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			return DirectRenderPageResult{}, err
		}
		links, err = e.linkResults(page.Links)
		if err != nil {
			return DirectRenderPageResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return DirectRenderPageResult{}, err
	}
	fonts := make([]DirectRenderFont, len(page.Fonts))
	for i, font := range page.Fonts {
		entry := DirectRenderFont{Name: font.Name, Weight: font.Weight, Style: font.Style}
		if len(font.Data) > 0 {
			entry.Data = font.Data
			if len(args) > 4 {
				entry.HasData = true
			}
		} else if len(args) > 4 && !known[font.Name] && (hooks.knownResource == nil || !hooks.knownResource(font.Name)) {
			entry.HasData = true
			entry.Data = e.currentSession.svgFontLookup(font.Name)
		}
		fonts[i] = entry
	}
	images := make([]DirectRenderImage, len(page.Images))
	for i, image := range page.Images {
		images[i] = DirectRenderImage{Name: image.Name, MIME: image.MIME, Bytes: image.Data}
	}
	usedFonts := page.UsedFonts
	if usedFonts == nil {
		usedFonts = []string{}
	}
	return DirectRenderPageResult{
		OK:              true,
		Index:           page.Index,
		Number:          page.Number,
		ID:              page.ID,
		Width:           page.Width,
		Height:          page.Height,
		PreviewOnly:     preview,
		BitmapMode:      page.BitmapMode,
		BitmapMIME:      page.BitmapMIME,
		BitmapWidth:     page.BitmapWidth,
		BitmapHeight:    page.BitmapHeight,
		BitmapBytes:     page.BitmapBytes,
		DetachedBlobs:   detachedBlobs,
		TrustedSVG:      page.TrustedSVG,
		SVGPrefixSafe:   page.SVGPrefixSafe,
		TextDeferred:    textDeferred,
		ObjectsDeferred: objectsDeferred,
		HasOpenAction:   page.HasOpenAction,
		SVGBytes:        page.SVGBytes,
		TextJSON:        textData,
		AnnotationsJSON: annotations,
		Links:           links,
		Objects:         objects,
		Fonts:           fonts,
		Images:          images,
		UsedFonts:       usedFonts,
	}, nil
}

// renderPage 渲染OFD页面
// 入参: args 页面索引、后端组合、DPI、光栅开关、已持有字体和图片、仅预览开关、可选调度优先级、可选光栅格式、JPEG质量、延迟文本开关、对象模式及可选位图直出参数
// 返回: any 页面SVG或位图直出结果, error 错误信息
func (e *businessEngine) renderPage(args []platformValue) (any, error) {
	typed, err := e.renderPageTyped(args)
	if err != nil {
		return nil, err
	}
	fonts := make([]any, len(typed.Fonts))
	for i, font := range typed.Fonts {
		entry := map[string]any{"name": font.Name, "weight": font.Weight, "style": font.Style}
		if font.HasData {
			entry["data"] = font.Data
		}
		fonts[i] = entry
	}
	images := make([]any, len(typed.Images))
	for i, image := range typed.Images {
		images[i] = map[string]any{"name": image.Name, "mime": image.MIME, "bytes": image.Bytes}
	}
	usedFonts := make([]any, len(typed.UsedFonts))
	for i, name := range typed.UsedFonts {
		usedFonts[i] = name
	}
	result := map[string]any{
		"previewOnly": typed.PreviewOnly,
		"annotations": typed.AnnotationsJSON,
		"index":       typed.Index,
		"number":      typed.Number,
		"id":          typed.ID,
		"width":       typed.Width,
		"height":      typed.Height,
		"links":       typed.Links,
		"fonts":       fonts,
		"images":      images,
		"usedFonts":   usedFonts,
		"text":        typed.TextJSON,
	}
	if typed.BitmapMode {
		result["bitmapMode"] = true
		result["bitmapMime"] = typed.BitmapMIME
		result["bitmapWidth"] = typed.BitmapWidth
		result["bitmapHeight"] = typed.BitmapHeight
		result["bitmapLength"] = len(typed.BitmapBytes)
		result["bitmapBytes"] = typed.BitmapBytes
	} else {
		result["svg"] = typed.SVGBytes
	}
	if typed.DetachedBlobs {
		result["__detachedBlobs"] = true
	}
	if typed.TrustedSVG {
		result["trustedSvg"] = true
	}
	if typed.SVGPrefixSafe {
		result["svgPrefixSafe"] = true
	}
	if typed.TextDeferred {
		result["textDeferred"] = true
	}
	if typed.ObjectsDeferred {
		result["objectsDeferred"] = true
	}
	if typed.Objects != nil {
		result["objects"] = typed.Objects
	}
	if typed.HasOpenAction != nil {
		result["hasOpenAction"] = *typed.HasOpenAction
	}
	return successPageResult(result), nil
}

// pageTextResult 按页并发只读提取页面文字与注解预览几何，支持上下文取消
// 入参: args 页面索引
// 返回: any 页面文字与注解载荷, error 提取或取消错误
func (e *businessEngine) pageTextResult(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing page index")
	}
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := args[0].Int()
	page, err := e.currentSession.pageContent(index)
	if err != nil {
		return nil, err
	}
	box, err := e.currentSession.pageBox(index, page)
	if err != nil {
		return nil, err
	}
	text, err := e.currentSession.pageText(index)
	if err != nil {
		return nil, err
	}
	textData, err := marshalPageTextPayload(text)
	if err != nil {
		return nil, err
	}
	annotations, err := e.currentSession.pageAnnotationPreviews(ctx, index, page, box)
	if err != nil {
		return nil, err
	}
	if annotations == nil {
		annotations = []annotationPreview{}
	}
	annotData, err := json.Marshal(annotations)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return successPageResult(map[string]any{
		"index":       index,
		"text":        textData,
		"annotations": annotData,
	}), nil
}

// pageInteractions 仅按需提取指定页面的链接与交互注解载荷，跳过SVG渲染与文本提取
// 入参: args 页面索引及可选链接开关与注解开关
// 返回: any 页面链接与注解JSON, error 提取或取消错误
func (e *businessEngine) pageInteractions(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing page index")
	}
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := args[0].Int()
	wantLinks := len(args) < 2 || isNilValue(args[1]) || args[1].Type() != platformTypeBoolean || args[1].Bool()
	wantAnnotations := len(args) < 3 || isNilValue(args[2]) || args[2].Type() != platformTypeBoolean || args[2].Bool()
	page, err := e.currentSession.pageContent(index)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"index": index}
	if wantLinks {
		rawLinks, linkErr := e.currentSession.Renderer.PageLinksContext(ctx, page)
		if linkErr != nil {
			return nil, linkErr
		}
		links, convErr := e.linkResults(rawLinks)
		if convErr != nil {
			return nil, convErr
		}
		result["links"] = links
	}
	if wantAnnotations {
		box, boxErr := e.currentSession.pageBox(index, page)
		if boxErr != nil {
			return nil, boxErr
		}
		annotations, annErr := e.currentSession.pageAnnotationPreviews(ctx, index, page, box)
		if annErr != nil {
			return nil, annErr
		}
		if annotations == nil {
			annotations = []annotationPreview{}
		}
		annotData, marshalErr := json.Marshal(annotations)
		if marshalErr != nil {
			return nil, marshalErr
		}
		result["annotations"] = annotData
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return successPageResult(result), nil
}

// openLinks 获取文档或页面打开动作，不执行动作
// 入参: args 可选页面索引，省略时读取文档打开动作
// 返回: any 动作目标, error 文档或页码错误
func (e *businessEngine) openLinks(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var links []ofdgo.PageLink
	var err error
	ctx := e.operationContext()
	if len(args) == 0 {
		links, err = e.currentSession.Renderer.DocumentOpenLinksContext(ctx)
	} else if len(args) == 1 {
		page, readErr := e.currentSession.pageContent(args[0].Int())
		if readErr != nil {
			return nil, readErr
		}
		links, err = e.currentSession.Renderer.PageOpenLinksContext(ctx, page)
	} else {
		return nil, fmt.Errorf("unexpected open action arguments")
	}
	if err != nil {
		return nil, err
	}
	return e.linkResults(links)
}

// destinationView 统一计算PDF目标视图及定位语义
// 入参: args 目标、页面变换及当前视口的JSON
// 返回: any PDF定位坐标、缩放率及视图模式，普通OFD返回nil, error 参数或计算错误
func (e *businessEngine) destinationView(args []platformValue) (any, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("invalid destination view arguments")
	}
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	type destinationRect struct {
		XMin float64 `json:"xMin"`
		YMin float64 `json:"yMin"`
		XMax float64 `json:"xMax"`
		YMax float64 `json:"yMax"`
	}
	var request struct {
		SourcePage int
		Dest       ofdgo.Dest
		Matrix     [6]float64
		Viewport   struct {
			Width         float64                  `json:"width"`
			Height        float64                  `json:"height"`
			Current       ofdgo.PDFDestinationView `json:"current"`
			PageBounds    destinationRect          `json:"pageBounds"`
			ContentBounds *destinationRect         `json:"contentBounds"`
		}
	}
	if err := json.Unmarshal([]byte(args[0].String()), &request); err != nil {
		return nil, err
	}
	target, ok := e.currentSession.Reader.PDFDestination(request.Dest)
	if !ok && e.source != nil {
		var err error
		target, ok, err = e.source.importer.PDFDestination(e.source.operation, request.SourcePage, request.Dest)
		if err != nil {
			return nil, e.sourceError(err)
		}
	}
	if !ok {
		return nil, nil
	}
	target, err := target.Transform(request.Matrix)
	if err != nil {
		return nil, err
	}
	viewport := ofdgo.PDFDestinationViewport{
		Width:      request.Viewport.Width,
		Height:     request.Viewport.Height,
		Current:    request.Viewport.Current,
		PageBounds: ofdgo.Box{X: request.Viewport.PageBounds.XMin, Y: request.Viewport.PageBounds.YMin, W: request.Viewport.PageBounds.XMax - request.Viewport.PageBounds.XMin, H: request.Viewport.PageBounds.YMax - request.Viewport.PageBounds.YMin},
	}
	if bounds := request.Viewport.ContentBounds; bounds != nil {
		box := ofdgo.Box{X: bounds.XMin, Y: bounds.YMin, W: bounds.XMax - bounds.XMin, H: bounds.YMax - bounds.YMin}
		viewport.ContentBounds = &box
	}
	view, err := target.View(viewport)
	if err != nil {
		return nil, err
	}
	fitMode := "free"
	switch target.Mode {
	case "XYZ":
		if target.KeepZoom {
			fitMode = ""
		}
	case "Fit", "FitB":
		fitMode = "height"
	case "FitH", "FitBH":
		fitMode = "width"
	}
	if fitMode == "free" {
		zoom := math.Max(0.2, math.Min(4, view.Zoom))
		if target.Mode == "FitR" {
			view.Left += request.Viewport.Width * (1/view.Zoom - 1/zoom) / 2
			view.Top += request.Viewport.Height * (1/view.Zoom - 1/zoom) / 2
		}
		view.Zoom = zoom
	}
	keepLeft := target.Mode == "FitH" || target.Mode == "FitBH" || target.Mode == "XYZ" && target.KeepLeft
	keepPosition := target.Mode == "XYZ" && target.KeepLeft && target.KeepTop && target.KeepZoom
	return map[string]any{
		"left":         view.Left,
		"top":          view.Top,
		"zoom":         view.Zoom,
		"fitMode":      fitMode,
		"keepLeft":     keepLeft,
		"keepPosition": keepPosition,
	}, nil
}

// outlineLinks 获取目录节点的有序动作目标
// 入参: args 各级目录索引
// 返回: any 动作目标, error 目录或文档错误
func (e *businessEngine) outlineLinks(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("missing outline path")
	}
	links, err := e.currentSession.Renderer.OutlineLinksContext(e.operationContext(), e.indexesFromJS(args[0]))
	if err != nil {
		return nil, err
	}
	return e.linkResults(links)
}

// changeStructure 提交标引操作，XML、目标校验及历史维护均由库完成
// 入参: args JSON操作参数
// 返回: any 编辑状态, error 参数、校验或提交错误
func (e *businessEngine) changeStructure(args []platformValue) (any, error) {
	if len(args) != 1 || args[0].Type() != platformTypeString {
		return nil, fmt.Errorf("invalid structure arguments")
	}
	var request struct {
		Action     string                     `json:"action"`
		Index      int                        `json:"index"`
		Path       []int                      `json:"path"`
		TypeID     string                     `json:"typeId"`
		Namespace  string                     `json:"namespace"`
		XML        string                     `json:"xml"`
		Node       ofdgo.StructureNode        `json:"node"`
		References []ofdgo.StructureReference `json:"references"`
	}
	if err := json.Unmarshal([]byte(args[0].String()), &request); err != nil {
		return nil, err
	}
	return e.changeObjects(func() error {
		if request.Action != "create" && request.Action != "importXML" {
			structures, err := e.currentEditor.Structure()
			if err != nil {
				return err
			}
			if request.Index >= 0 && request.Index < len(structures) && structures[request.Index].Internal {
				return fmt.Errorf("internal text metadata must be edited through the text editor")
			}
		}
		switch request.Action {
		case "create":
			_, err := e.currentEditor.AddStructure(ofdgo.CustomTag{TypeID: request.TypeID, NameSpace: request.Node.Namespace}, request.Node)
			return err
		case "importXML":
			_, err := e.currentEditor.AddStructureXMLContext(e.operationContext(), ofdgo.CustomTag{TypeID: strings.TrimSpace(request.TypeID), NameSpace: strings.TrimSpace(request.Namespace)}, []byte(request.XML))
			return err
		case "updateXML":
			return e.currentEditor.UpdateStructureXMLContext(e.operationContext(), request.Index, []byte(request.XML))
		case "add":
			_, err := e.currentEditor.AddStructureNode(request.Index, request.Path, request.Node)
			return err
		case "update":
			return e.currentEditor.UpdateStructureNode(request.Index, request.Path, request.Node)
		case "delete":
			if len(request.Path) == 0 {
				return e.currentEditor.DeleteStructure(request.Index)
			}
			return e.currentEditor.DeleteStructureNode(request.Index, request.Path)
		case "bind":
			return e.currentEditor.SetStructureReferences(request.Index, request.Path, request.References)
		default:
			return fmt.Errorf("unsupported structure action %q", request.Action)
		}
	})
}

// structureXML 读取当前文档指定标引的原始XML文本
// 入参: args 从0开始的标引索引
// 返回: any 原始XML文本, error 参数或读取错误
func (e *businessEngine) structureXML(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("missing structure index")
	}
	tags, err := e.currentSession.Reader.CustomTagsContext(e.operationContext())
	if err != nil {
		return nil, err
	}
	index := args[0].Int()
	if index < 0 || index >= len(tags) {
		return nil, fmt.Errorf("custom tag structure not found: %d", index)
	}
	data, err := e.currentSession.Reader.ResData(tags[index].FileLoc)
	if err != nil {
		return nil, err
	}
	return string(data), nil
}

// structureObjects 获取当前编辑文档的绑定候选，不允许阅读模式调用编辑入口
// 入参: args 从0开始的页面索引
// 返回: any 图元标识和原文, error 参数或读取错误
func (e *businessEngine) structureObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("invalid structure object arguments")
	}
	return e.currentSession.Renderer.StructureObjectsContext(e.operationContext(), args[0].Int())
}

// structureTargets 查询当前文档标引节点的原文与定位范围
// 入参: args 标引清单索引和节点路径
// 返回: any 标引目标, error 参数或解析错误
func (e *businessEngine) structureTargets(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) != 2 {
		return nil, fmt.Errorf("missing structure path")
	}
	return e.currentSession.Renderer.StructureTargetsContext(e.operationContext(), args[0].Int(), e.indexesFromJS(args[1]))
}

// linkResults 将库层动作目标转换为浏览器数据
// 入参: source 动作目标
// 返回: []any 浏览器动作数据, error 附件读取错误
func (e *businessEngine) linkResults(source []ofdgo.PageLink) ([]any, error) {
	links := make([]any, len(source))
	attachmentNames := make(map[string]string)
	for _, link := range source {
		if link.Attachment == "" {
			continue
		}
		attachments, err := e.currentSession.Reader.Attachments()
		if err != nil {
			return nil, err
		}
		for _, attachment := range attachments {
			attachmentNames[attachment.ID] = attachment.FileName()
		}
		break
	}
	for i, link := range source {
		item := map[string]any{
			"uri":    link.URI,
			"target": link.Target,
			"path":   link.Path,
			"group":  link.Group,
			"x":      link.Box.X,
			"y":      link.Box.Y,
			"width":  link.Box.W,
			"height": link.Box.H,
		}
		if link.Attachment != "" {
			item["attachment"] = link.Attachment
			item["fileName"] = attachmentNames[link.Attachment]
		}
		if sound := link.Sound; sound != nil {
			volume := 100
			if sound.Volume != nil {
				volume = *sound.Volume
			}
			item["sound"] = map[string]any{"resourceID": sound.ResourceID, "volume": volume, "repeat": sound.Repeat, "synchronous": sound.Synchronous}
		}
		if movie := link.Movie; movie != nil {
			item["movie"] = map[string]any{"resourceID": movie.ResourceID, "operator": movie.Operator}
			if box := link.PlaybackBox; box != nil {
				item["playbackBox"] = map[string]any{"x": box.X, "y": box.Y, "width": box.W, "height": box.H}
			}
		}
		if dest := link.Dest; dest != nil {
			view := e.viewportLinkDest(*dest)
			item["dest"] = map[string]any{"type": view.Type, "pageID": view.PageID, "left": jsFloatPtr(view.Left), "top": jsFloatPtr(view.Top),
				"right": jsFloatPtr(view.Right), "bottom": jsFloatPtr(view.Bottom), "zoom": jsFloatPtr(view.Zoom)}
		}
		links[i] = item
	}
	return links, nil
}

// resolvedPageID 将跳转目标转换为界面页面列表中的标识，未找到时保留原值
// 入参: id 目标页面标识
// 返回: string 页面列表标识或原值
func (e *businessEngine) resolvedPageID(id string) string {
	if e.currentSession != nil {
		if index := e.currentSession.doc.PageIndex(id); index >= 0 {
			return e.currentSession.doc.Pages.Page[index].ID
		}
	}
	return id
}

// pagesText 在单次上下文中提取闭区间页面原文，支持并发提取、按页数组返回、单步字符预算与取消
// 入参: args 起始页、结束页、可选按页返回开关或选项对象及可选取消检查回调
// 返回: any 合并后的页面原文或按页原文数组, error 提取或取消错误
func (e *businessEngine) pagesText(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	perPage := false
	collectLimit := 0
	checkpointIndex := -1
	if len(args) > 2 {
		if args[len(args)-1].Type() == platformTypeFunction {
			checkpointIndex = len(args) - 1
		}
		if checkpointIndex != 2 {
			if args[2].Type() == platformTypeBoolean {
				perPage = args[2].Bool()
			} else if args[2].Type() == platformTypeObject && !isNilValue(args[2]) {
				perPage = optionalBool(args[2].Get("perPage"))
				if v := args[2].Get("collectLimit"); v.Type() == platformTypeNumber {
					f := v.Float()
					if !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
						if f >= float64(math.MaxInt32) {
							collectLimit = math.MaxInt32
						} else {
							collectLimit = int(f)
						}
					}
				}
			}
		}
	}
	count := len(e.currentSession.doc.Pages.Page)
	if count == 0 {
		if perPage {
			return []string{}, nil
		}
		return "", nil
	}
	start, end := 0, count-1
	if len(args) > 0 && !isNilValue(args[0]) {
		start = max(0, args[0].Int())
	}
	if len(args) > 1 && !isNilValue(args[1]) {
		end = min(count-1, args[1].Int())
	}
	if start > end {
		if perPage {
			return []string{}, nil
		}
		return "", nil
	}
	ctx := e.currentSession.outputContext()
	if checkpointIndex >= 0 {
		operation := e.newOutputContext(args[checkpointIndex])
		defer operation.cancel()
		ctx = operation
	}
	total := end - start + 1
	if collectLimit > 0 {
		collected := make([]string, 0, min(total, 16))
		usedRunes := 0
		var pageBuf bytes.Buffer
		for page := start; page <= end; page++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if len(collected) > 0 && usedRunes >= collectLimit {
				break
			}
			var pageText string
			if e.source != nil {
				if err := e.prepareSourceText(ctx, page); err != nil {
					return nil, err
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if cached := e.currentSession.cachedPageText(page); cached != nil {
				pageText = cached.String()
			} else {
				if err := e.currentSession.streamPageTextInto(ctx, page, &pageBuf); err != nil {
					return nil, err
				}
				pageText = pageBuf.String()
			}
			pageRunes := utf8.RuneCountInString(pageText)
			sepRunes := 0
			if len(collected) > 0 {
				sepRunes = 1
				if usedRunes+sepRunes+pageRunes > collectLimit {
					break
				}
			}
			collected = append(collected, pageText)
			usedRunes += sepRunes + pageRunes
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if perPage {
			return collected, nil
		}
		parts := make([]string, 0, len(collected))
		for _, text := range collected {
			if text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n"), nil
	}
	if e.source == nil {
		if !perPage {
			allUncached := true
			for page := start; page <= end; page++ {
				if e.currentSession.cachedPageText(page) != nil {
					allUncached = false
					break
				}
			}
			if allUncached {
				indices := make([]int, total)
				for i := range total {
					indices[i] = start + i
				}
				var buf bytes.Buffer
				prevOnPageText := e.currentSession.Renderer.OnPageText
				prevOnProgress := e.currentSession.Renderer.OnExportProgress
				e.currentSession.Renderer.OnPageText = nil
				e.currentSession.Renderer.OnExportProgress = nil
				err := e.currentSession.Renderer.RenderToMultiPageTextContext(ctx, &buf, indices...)
				e.currentSession.Renderer.OnPageText = prevOnPageText
				e.currentSession.Renderer.OnExportProgress = prevOnProgress
				if err != nil {
					return nil, err
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return buf.String(), nil
			}
		}
		texts := make([]string, total)
		var uncached []int
		for page := start; page <= end; page++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if cached := e.currentSession.cachedPageText(page); cached != nil {
				texts[page-start] = cached.String()
			} else {
				uncached = append(uncached, page)
			}
		}
		if len(uncached) >= 2 && runtime.GOMAXPROCS(0) >= 2 {
			if err := e.extractPagesTextParallel(ctx, start, uncached, texts); err != nil {
				return nil, err
			}
		} else {
			var pageBuf bytes.Buffer
			for _, page := range uncached {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := e.currentSession.streamPageTextInto(ctx, page, &pageBuf); err != nil {
					return nil, err
				}
				texts[page-start] = pageBuf.String()
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if perPage {
			return texts, nil
		}
		parts := make([]string, 0, total)
		for _, text := range texts {
			if text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n"), nil
	}
	texts := make([]string, total)
	batchSize := max(4, min(16, runtime.GOMAXPROCS(0)*2))
	var pageBuf bytes.Buffer
	for offset := 0; offset < total; offset += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batchEnd := min(total, offset+batchSize)
		var needConvert []int
		for i := offset; i < batchEnd; i++ {
			page := start + i
			if e.currentSession.cachedPageText(page) == nil && !e.source.importer.Ready(page) {
				needConvert = append(needConvert, page)
			}
		}
		if len(needConvert) > 1 {
			if err := e.source.importer.ConvertPages(ctx, needConvert); err != nil {
				return nil, e.sourceError(err)
			}
		}
		for i := offset; i < batchEnd; i++ {
			page := start + i
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := e.prepareSourceText(ctx, page); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := e.currentSession.streamPageTextInto(ctx, page, &pageBuf); err != nil {
				return nil, err
			}
			texts[i] = pageBuf.String()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if perPage {
		return texts, nil
	}
	parts := make([]string, 0, total)
	for _, text := range texts {
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n"), nil
}

// Write 接收RenderToZIPContext写入的字节流，按ZIP本地文件头就地流式解码并填入每页文本，遇中央目录即丢弃
// 入参: p 输入字节切片
// 返回: int 消费字节数, error 解压或格式错误
func (s *zipPageTextSplitter) Write(p []byte) (int, error) {
	if s.done {
		return len(p), nil
	}
	s.buf.Write(p)
	if s.fallback {
		return len(p), nil
	}
	for !s.done {
		raw := s.buf.Bytes()
		if len(raw) < 4 {
			return len(p), nil
		}
		sig := binary.LittleEndian.Uint32(raw[:4])
		if sig == 0x02014b50 || sig == 0x06054b50 || sig == 0x06064b50 {
			s.done = true
			s.buf.Reset()
			return len(p), nil
		}
		if sig != 0x04034b50 {
			s.fallback = true
			return len(p), nil
		}
		if len(raw) < 30 {
			return len(p), nil
		}
		flags := binary.LittleEndian.Uint16(raw[6:8])
		method := binary.LittleEndian.Uint16(raw[8:10])
		compSize := binary.LittleEndian.Uint32(raw[18:22])
		uncompSize := binary.LittleEndian.Uint32(raw[22:26])
		nameLen := int(binary.LittleEndian.Uint16(raw[26:28]))
		extraLen := int(binary.LittleEndian.Uint16(raw[28:30]))
		if flags&0x08 != 0 || compSize == math.MaxUint32 || uncompSize == math.MaxUint32 {
			s.fallback = true
			return len(p), nil
		}
		headerLen := 30 + nameLen + extraLen
		if uint64(compSize) > uint64(math.MaxInt-headerLen) {
			s.fallback = true
			return len(p), nil
		}
		totalLen := headerLen + int(compSize)
		if len(raw) < totalLen {
			return len(p), nil
		}
		name := string(raw[30 : 30+nameLen])
		payload := raw[headerLen:totalLen]
		if err := s.decodeEntry(name, method, payload, int(uncompSize)); err != nil {
			return 0, err
		}
		s.buf.Next(totalLen)
	}
	return len(p), nil
}

// decodeEntry 按条目文件名解析页索引并复用单解压器与单输出缓冲写入对应页文本
// 入参: name 条目文件名, method ZIP压缩方式, payload 条目压缩载荷, uncompHint 未压缩长度提示
// 返回: error 解压错误
func (s *zipPageTextSplitter) decodeEntry(name string, method uint16, payload []byte, uncompHint int) error {
	trimmed := strings.TrimSuffix(name, ".txt")
	pageNum, err := strconv.Atoi(trimmed)
	if err != nil {
		return nil
	}
	pos := pageNum - 1 - s.start
	if pos < 0 || pos >= len(s.texts) {
		return nil
	}
	if len(payload) == 0 || uncompHint == 0 {
		s.texts[pos] = ""
		return nil
	}
	if method == zip.Store {
		s.texts[pos] = string(payload)
		return nil
	}
	if method != zip.Deflate {
		return fmt.Errorf("unsupported zip method %d", method)
	}
	s.outBuf.Reset()
	if uncompHint > 0 && s.outBuf.Cap() < uncompHint {
		s.outBuf.Grow(uncompHint)
	}
	src := bytes.NewReader(payload)
	if s.flateReader == nil {
		s.flateReader = flate.NewReader(src)
	} else if err := s.flateReader.(flate.Resetter).Reset(src, nil); err != nil {
		return err
	}
	if _, err := io.Copy(&s.outBuf, s.flateReader); err != nil {
		return err
	}
	s.texts[pos] = s.outBuf.String()
	return nil
}

// finish 在回退整包缓冲模式时使用标准zip.Reader一次性提取每页文本并关闭复用的解压器
// 返回: error 解压错误
func (s *zipPageTextSplitter) finish() error {
	defer func() {
		if s.flateReader != nil {
			_ = s.flateReader.Close()
			s.flateReader = nil
		}
	}()
	if !s.fallback {
		return nil
	}
	raw := s.buf.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		trimmed := strings.TrimSuffix(f.Name, ".txt")
		pageNum, parseErr := strconv.Atoi(trimmed)
		if parseErr != nil {
			continue
		}
		pos := pageNum - 1 - s.start
		if pos < 0 || pos >= len(s.texts) {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return openErr
		}
		s.outBuf.Reset()
		_, copyErr := io.Copy(&s.outBuf, rc)
		_ = rc.Close()
		if copyErr != nil {
			return copyErr
		}
		s.texts[pos] = s.outBuf.String()
	}
	return nil
}

// extractPagesTextParallel 通过单次派生独立只读渲染器复用底层跨页sharedStreamTemplateCache与单缓冲流式拆分，消除每页64KiB缓冲与模板重复提取
// 入参: ctx 取消上下文, start 区间起始页码, pages 未缓存页码列表, texts 目标结果切片
// 返回: error 提取或取消错误
func (e *businessEngine) extractPagesTextParallel(ctx context.Context, start int, pages []int, texts []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.forkLock != nil {
		e.forkLock.Lock()
	}
	baseRenderer, err := e.currentSession.Renderer.Fork(ctx)
	if e.forkLock != nil {
		e.forkLock.Unlock()
	}
	if err != nil {
		return err
	}
	defer func() {
		reader := baseRenderer.Reader()
		_ = baseRenderer.Close()
		if reader != nil {
			_ = reader.Close()
		}
	}()
	baseRenderer.OnPageText = nil
	baseRenderer.OnExportProgress = nil
	baseRenderer.SetCompression(ofdgo.CompressionOptions{Mode: ofdgo.CompressionUnchanged})
	splitter := zipPageTextSplitter{start: start, texts: texts}
	if err := baseRenderer.RenderToZIPContext(ctx, &splitter, "txt", pages...); err != nil {
		if splitter.flateReader != nil {
			_ = splitter.flateReader.Close()
		}
		return err
	}
	if err := splitter.finish(); err != nil {
		return err
	}
	return ctx.Err()
}

// searchPage 搜索OFD页面文字
// 入参: args 浏览器参数
// 返回: any 搜索结果, error 错误信息
func (e *businessEngine) searchPage(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if err := e.prepareSourceText(e.currentSession.outputContext(), args[0].Int()); err != nil {
		return nil, err
	}
	limit := 10001
	if len(args) > 2 {
		limit = max(1, min(limit, args[2].Int()))
	}
	options := readSearchOptions(args, 3)
	return e.currentSession.searchPageContext(e.operationContext(), args[0].Int(), args[1].String(), limit, options)
}

// searchPages 有界读取连续页面并复用会话文字缓存，取消时丢弃本批结果
// 入参: args 起始页、页数、查询、匹配上限和可选搜索选项
// 返回: any 带页码的匹配, error 读取或取消错误
func (e *businessEngine) searchPages(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	start := args[0].Int()
	count := args[1].Int()
	query := args[2].String()
	limit := max(1, min(10001, args[3].Int()))
	options := readSearchOptions(args, 4)
	if query == "" || count <= 0 {
		return nil, ctx.Err()
	}
	if start < 0 {
		rem := count + start
		if rem <= 0 {
			return nil, ctx.Err()
		}
		start, count = 0, rem
	}
	end := 0
	if e.currentSession.doc != nil {
		total := len(e.currentSession.doc.Pages.Page)
		if start >= total {
			return nil, ctx.Err()
		}
		start, end = clampSliceWindow(total, start, count)
		count = end - start
	} else {
		if count > math.MaxInt-start {
			count = math.MaxInt - start
		}
		end = start + count
	}
	var results []pageSearchMatch
	if e.source == nil {
		var cachedPages []int
		var uncachedPages []int
		for page := start; page < end; page++ {
			if e.currentSession.cachedPageText(page) == nil && !e.currentSession.hasCachedPage(page) {
				uncachedPages = append(uncachedPages, page)
			} else {
				cachedPages = append(cachedPages, page)
			}
		}
		if len(cachedPages) == 0 {
			err := e.currentSession.Renderer.SearchTextWithOptions(ctx, query, options, func(page int, match ofdgo.TextMatch) error {
				results = append(results, pageSearchMatch{TextMatch: match, Page: page})
				if len(results) >= limit {
					return io.EOF
				}
				return nil
			}, uncachedPages...)
			if err != nil && err != io.EOF {
				return nil, err
			}
			e.annotateSearchTemplateObjectIDs(ctx, results)
			return results, ctx.Err()
		}
		if len(uncachedPages) == 0 {
			for _, page := range cachedPages {
				matches, err := e.currentSession.searchPageContext(ctx, page, query, limit-len(results), options)
				if err != nil {
					return nil, err
				}
				for _, match := range matches {
					results = append(results, pageSearchMatch{TextMatch: match, Page: page})
				}
				if len(results) >= limit {
					break
				}
			}
			e.annotateSearchTemplateObjectIDs(ctx, results)
			return results, ctx.Err()
		}
		type cachedPageGroup struct {
			page    int
			matches []ofdgo.TextMatch
		}
		cachedGroups := make([]cachedPageGroup, 0, len(cachedPages))
		cachedTotal := 0
		cutoffPage := math.MaxInt
		for _, page := range cachedPages {
			matches, err := e.currentSession.searchPageContext(ctx, page, query, limit-cachedTotal, options)
			if err != nil {
				return nil, err
			}
			if len(matches) > 0 {
				cachedGroups = append(cachedGroups, cachedPageGroup{page: page, matches: matches})
				cachedTotal += len(matches)
				if cachedTotal >= limit {
					cutoffPage = page
					break
				}
			}
		}
		if cutoffPage != math.MaxInt {
			kept := uncachedPages[:0]
			for _, page := range uncachedPages {
				if page < cutoffPage {
					kept = append(kept, page)
				}
			}
			uncachedPages = kept
		}
		ci := 0
		flushCachedBefore := func(page int) error {
			for ci < len(cachedGroups) && cachedGroups[ci].page < page {
				group := cachedGroups[ci]
				for _, match := range group.matches {
					results = append(results, pageSearchMatch{TextMatch: match, Page: group.page})
					if len(results) >= limit {
						return io.EOF
					}
				}
				ci++
			}
			return nil
		}
		if len(uncachedPages) > 0 {
			err := e.currentSession.Renderer.SearchTextWithOptions(ctx, query, options, func(page int, match ofdgo.TextMatch) error {
				if flushErr := flushCachedBefore(page); flushErr != nil {
					return flushErr
				}
				results = append(results, pageSearchMatch{TextMatch: match, Page: page})
				if len(results) >= limit {
					return io.EOF
				}
				return nil
			}, uncachedPages...)
			if err != nil && err != io.EOF {
				return nil, err
			}
		}
		if len(results) < limit {
			_ = flushCachedBefore(math.MaxInt)
		}
		e.annotateSearchTemplateObjectIDs(ctx, results)
		return results, ctx.Err()
	}
	sourceCtx := e.currentSession.outputContext()
	batchSize := max(4, min(16, runtime.GOMAXPROCS(0)*2))
	for offset := 0; offset < count && len(results) < limit; offset += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batchEnd := count
		if batchSize < count-offset {
			batchEnd = offset + batchSize
		}
		var needConvert []int
		for i := offset; i < batchEnd; i++ {
			page := start + i
			if e.currentSession.cachedPageText(page) == nil && !e.source.importer.Ready(page) {
				needConvert = append(needConvert, page)
			}
		}
		if len(needConvert) > 1 {
			if err := e.source.importer.ConvertPages(sourceCtx, needConvert); err != nil {
				return nil, e.sourceError(err)
			}
		}
		for i := offset; i < batchEnd; i++ {
			page := start + i
			if err := e.prepareSourceText(sourceCtx, page); err != nil {
				return nil, err
			}
			matches, err := e.currentSession.searchPageContext(ctx, page, query, limit-len(results), options)
			if err != nil {
				return nil, err
			}
			for _, match := range matches {
				results = append(results, pageSearchMatch{TextMatch: match, Page: page})
			}
			if len(results) >= limit {
				break
			}
		}
	}
	e.annotateSearchTemplateObjectIDs(ctx, results)
	return results, ctx.Err()
}

// replaceTextMatch 替换当前页面上单处搜索命中的正文
// 入参: args 页面索引、匹配JSON、搜索词、替换文本、可选搜索选项及可选补全字体集合
// 返回: any 文档信息, error 替换错误
func (e *businessEngine) replaceTextMatch(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	var match ofdgo.TextMatch
	if err := json.Unmarshal([]byte(args[1].String()), &match); err != nil {
		return nil, err
	}
	query := args[2].String()
	replacement := args[3].String()
	searchOpts := readSearchOptions(args, 4)
	reflow := len(args) > 4 && !isNilValue(args[4]) && optionalBool(args[4].Get("reflow"))
	return e.changeObjects(func() error {
		opts := ofdgo.TextReplaceOptions{Search: searchOpts, Reflow: reflow}
		if err := e.applyReplacementFonts(args, 5, &opts, true); err != nil {
			return err
		}
		return e.currentEditor.ReplaceTextMatch(page, match, query, replacement, opts)
	})
}

// replaceText 按搜索条件批量替换指定页或全文档中的匹配正文
// 入参: args 页码数组、搜索词、替换文本、可选搜索选项及可选补全字体集合
// 返回: any 文档信息与替换统计, error 替换错误
func (e *businessEngine) replaceText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	pages := e.indexesFromJS(args[0])
	query := args[1].String()
	replacement := args[2].String()
	searchOpts := readSearchOptions(args, 3)
	reflow := len(args) > 3 && !isNilValue(args[3]) && optionalBool(args[3].Get("reflow"))
	var stats ofdgo.TextReplaceResult
	noReplace := errors.New("no text replaced")
	result, err := e.changeObjects(func() error {
		opts := ofdgo.TextReplaceOptions{Search: searchOpts, Reflow: reflow}
		if err := e.applyReplacementFonts(args, 4, &opts, false); err != nil {
			return err
		}
		var repErr error
		stats, repErr = e.currentEditor.ReplaceText(pages, query, replacement, opts)
		if repErr == nil && stats.Replaced == 0 {
			return noReplace
		}
		return repErr
	})
	if errors.Is(err, noReplace) {
		return editorReplaceInfo{editorInfo: e.editorSummary(), ReplaceResult: stats}, nil
	}
	if err != nil {
		return nil, err
	}
	return editorReplaceInfo{editorInfo: result.(editorInfo), ReplaceResult: stats}, nil
}

// applyReplacementFonts 注册查找替换附带的补全字体，原地升级旧子集并在单处替换新分配时绑定目标字体
// 入参: args 调用参数, index 字体集合参数位置, opts 替换选项指针, allowFallbackFont 是否允许在无法原地升级时绑定新字体
// 返回: error 字体读取或注册错误
func (e *businessEngine) applyReplacementFonts(args []platformValue, index int, opts *ofdgo.TextReplaceOptions, allowFallbackFont bool) error {
	if len(args) <= index || !isArrayValue(args[index]) {
		return nil
	}
	input := args[index]
	length := input.Length()
	for i := 0; i < length; i++ {
		entry := input.Index(i)
		key := optionalString(entry.Get("key"))
		data, err := e.bytesFromJS(entry.Get("data"))
		if err != nil {
			return err
		}
		id, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
		if allowFallbackFont && length == 1 && id != "" && normalizeTemplateID(id) != normalizeTemplateID(key) {
			opts.Font = id
		}
	}
	return nil
}

// exportFormats 获取导出格式
// 入参: args 浏览器参数
// 返回: any 导出格式, error 错误信息
func (e *businessEngine) exportFormats(args []platformValue) (any, error) {
	return availableExportFormats(), nil
}

// parsePageRange 解析当前文档的导出页码
// 入参: args 浏览器参数
// 返回: any 页面索引, error 错误信息
func (e *businessEngine) parsePageRange(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	count, err := e.currentSession.Reader.PageCount()
	if err != nil {
		return nil, err
	}
	return ofdgo.ParsePageRange(args[0].String(), count)
}

// exportPage 导出OFD单页
// 入参: args 页面索引、格式、DPI、可选后端、可选导出选项、写出回调及可选取消检查回调
// 返回: any 导出结果, error 错误信息
func (e *businessEngine) exportPage(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) < 4 {
		return nil, fmt.Errorf("missing export page arguments")
	}
	exportSess, writerIndex, _, opts, cleanup, err := e.exportSession(args, false)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	dpi := args[2].Float()
	if math.IsNaN(dpi) || math.IsInf(dpi, 0) || dpi < 0 {
		return nil, fmt.Errorf("invalid dpi %v", dpi)
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[writerIndex], ctx: exportSess.outputContext()}, 1<<20)
	format, meta, err := exportSess.exportPageWithMeta(args[0].Int(), args[1].String(), dpi, opts, e.runtime, writer)
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	res := map[string]any{
		"label":     format.Label,
		"mime":      format.MIME,
		"encrypted": exportedFormatEncrypted(format.Value, exportSess, opts),
	}
	if meta != nil {
		res["outputWidth"] = meta.Width
		res["outputHeight"] = meta.Height
		res["byteLength"] = len(meta.Data)
		if meta.Quality > 0 {
			res["quality"] = meta.Quality
		}
		if meta.Compressed {
			res["compressed"] = true
		}
	}
	return successResult(res), nil
}

// exportDocument 导出OFD文档
// 入参: args 格式、DPI、页码数组、可选后端、可选导出选项、写出回调、进度回调及可选取消检查回调
// 返回: any 导出结果, error 错误信息
func (e *businessEngine) exportDocument(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) < 4 {
		return nil, fmt.Errorf("missing export document arguments")
	}
	exportSess, writerIndex, progressIndex, opts, cleanup, err := e.exportSession(args, true)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	renderer := exportSess.Renderer
	prevProgress := renderer.OnExportProgress
	exportCtx := exportSess.outputContext()
	if progressIndex >= 0 {
		renderer.OnExportProgress = func(completed, total int) error {
			return awaitExport(exportCtx, args[progressIndex], completed, total)
		}
	} else {
		renderer.OnExportProgress = nil
	}
	defer func() { renderer.OnExportProgress = prevProgress }()
	var indices []int
	if !isNilValue(args[2]) {
		indices = make([]int, args[2].Length())
		for i := range indices {
			indices[i] = args[2].Index(i).Int()
		}
	}
	dpi := args[1].Float()
	if math.IsNaN(dpi) || math.IsInf(dpi, 0) || dpi < 0 {
		return nil, fmt.Errorf("invalid dpi %v", dpi)
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[writerIndex], ctx: exportCtx}, 1<<20)
	format, err := exportSess.exportDocument(args[0].String(), dpi, opts, e.runtime, writer, indices...)
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"label":     format.Label,
		"mime":      format.MIME,
		"encrypted": exportedFormatEncrypted(format.Value, exportSess, opts),
	}), nil
}

// exportSession 解析导出槽位并复用渲染器指针，返回参数位置及临时状态恢复函数
// 入参: args 浏览器参数, hasProgress 写入回调后是否保留进度回调槽位
// 返回: *session 导出会话, int 写入回调位置, int 进度回调位置, exportOptions 扩展导出选项, func() 恢复与取消函数, error 错误信息
func (e *businessEngine) exportSession(args []platformValue, hasProgress bool) (*session, int, int, exportOptions, func(), error) {
	current := e.currentSession
	pos := 3
	if len(args) <= pos {
		return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("missing export output callback")
	}
	backend := ""
	if args[pos].Type() == platformTypeString {
		backend = args[pos].String()
		pos++
	} else if isNilValue(args[pos]) {
		pos++
	}
	if len(args) <= pos {
		return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("missing export output callback")
	}
	var optionsArg platformValue
	hasOptions := false
	if args[pos].Type() == platformTypeObject && !isNilValue(args[pos]) {
		optionsArg = args[pos]
		hasOptions = true
		pos++
	} else if isNilValue(args[pos]) {
		pos++
	}
	if len(args) <= pos || args[pos].Type() != platformTypeFunction {
		return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("missing export output callback")
	}
	writerIndex := pos
	progressIndex := -1
	checkpointIndex := writerIndex + 1
	if hasProgress {
		if writerIndex+1 < len(args) && args[writerIndex+1].Type() == platformTypeFunction {
			progressIndex = writerIndex + 1
		}
		checkpointIndex = writerIndex + 2
	}
	var opts exportOptions
	keepOutPassword := false
	defer func() {
		if !keepOutPassword {
			clear(opts.outputPassword)
			clear(opts.sourcePassword)
		}
	}()
	var compression ofdgo.CompressionOptions
	var transparent bool
	var hasTransparent bool
	var mergeOpts ofdgo.SVGPathMergeOptions
	var hasMerge bool
	if hasOptions {
		compression = current.Renderer.Compression()
		compArg := optionsArg
		hasExplicitComp := false
		if nested := optionsArg.Get("compression"); !isNilValue(nested) {
			compArg = nested
			hasExplicitComp = true
		} else if !isNilValue(optionsArg.Get("mode")) {
			hasExplicitComp = true
		}
		if hasExplicitComp {
			compression = ofdgo.CompressionOptions{}
		}
		if err := e.compressionFromJS(compArg, &compression); err != nil {
			return nil, 0, -1, exportOptions{}, nil, err
		}
		ooxExport, hasOOX, ooxErr := ooxExportFromJS(optionsArg)
		if ooxErr != nil {
			return nil, 0, -1, exportOptions{}, nil, ooxErr
		}
		opts.ooxExport = ooxExport
		opts.hasOOXExport = hasOOX
		htmlOpts, _, htmlErr := htmlOptionsFromJS(optionsArg)
		if htmlErr != nil {
			return nil, 0, -1, exportOptions{}, nil, htmlErr
		}
		opts.htmlOpts = htmlOpts
		skipHidden, hasSkip, skipErr := parseSkipHiddenSlidesFromJS(optionsArg)
		if skipErr != nil {
			return nil, 0, -1, exportOptions{}, nil, skipErr
		}
		opts.skipHiddenSlides = skipHidden
		opts.hasSkipHiddenSlides = hasSkip
		opts.ooxImport = cloneWebUIOOXImportOptions(current.sourceOOXImport)
		hasImport, impErr := applyOOXImportFromJS(&opts.ooxImport, optionsArg)
		if impErr != nil {
			return nil, 0, -1, exportOptions{}, nil, impErr
		}
		opts.hasOOXImport = hasImport
		if v := optionsArg.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("invalid fallbackRasterDPI %v", f)
			}
			opts.fallbackRasterDPI = f
		}
		if v := optionsArg.Get("transparentBackground"); v.Type() == platformTypeBoolean {
			transparent = v.Bool()
			hasTransparent = true
		}
		if v := optionsArg.Get("jpegQuality"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > 100 {
				return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("invalid jpegQuality %v", f)
			}
			opts.jpegQuality = int(f)
		}
		if v := optionsArg.Get("minQuality"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > 100 {
				return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("invalid minQuality %v", f)
			}
			opts.minQuality = int(f)
		}
		if v := optionsArg.Get("maxSide"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > float64(math.MaxInt32) {
				return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("invalid maxSide %v", f)
			}
			opts.maxSide = int(f)
		}
		if v := optionsArg.Get("maxBytes"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > float64(math.MaxInt32) {
				return nil, 0, -1, exportOptions{}, nil, fmt.Errorf("invalid maxBytes %v", f)
			}
			opts.maxBytes = int(f)
		}
		if v := optionsArg.Get("allowJpegFallback"); v.Type() == platformTypeBoolean {
			opts.allowJpegFallback = v.Bool()
		}
		if v := optionsArg.Get("svgPathMerge"); !isNilValue(v) {
			var mergeErr error
			mergeOpts, mergeErr = svgPathMergeFromJS(v)
			if mergeErr != nil {
				return nil, 0, -1, exportOptions{}, nil, mergeErr
			}
			hasMerge = true
		}
		if v := optionsArg.Get("contentMode"); !isNilValue(v) {
			mode, modeErr := contentModeFromJS(v)
			if modeErr != nil {
				return nil, 0, -1, exportOptions{}, nil, modeErr
			}
			opts.contentMode = mode
		}
		if v := optionsArg.Get("keepPassword"); v.Type() == platformTypeBoolean {
			opts.keepPassword = v.Bool()
		}
		if v := optionsArg.Get("outputPassword"); !isNilValue(v) {
			outPwd, pwdErr := e.passwordBytesFromJS(v)
			if pwdErr != nil {
				return nil, 0, -1, exportOptions{}, nil, pwdErr
			}
			opts.outputPassword = outPwd
		}
	}
	if len(e.sourcePassword) > 0 {
		opts.sourcePassword = slices.Clone(e.sourcePassword)
	}
	if len(opts.outputPassword) == 0 && opts.keepPassword {
		if keepPwd := e.effectiveKeepPassword(); len(keepPwd) > 0 {
			opts.outputPassword = slices.Clone(keepPwd)
		}
	}
	opts.sourceDecrypter = e.sourceDecrypter
	if len(e.sourceCertificate) > 0 {
		opts.sourceCertificate = slices.Clone(e.sourceCertificate)
	}
	renderer, _, err := current.rendererForBackend(backend)
	if err != nil {
		return nil, 0, -1, exportOptions{}, nil, err
	}
	prevCompression := renderer.Compression()
	prevContentMode := renderer.ContentMode()
	prevOOXExport := renderer.OOXExport()
	prevTransparent := renderer.TransparentBackground()
	prevPathMerge := renderer.SVGPathMerge()
	if hasOptions {
		renderer.SetCompression(compression)
		if opts.contentMode != ofdgo.ContentModeVector {
			renderer.SetContentMode(opts.contentMode)
		}
		if opts.hasOOXExport {
			renderer.SetOOXExport(opts.ooxExport)
		}
		if hasTransparent {
			renderer.SetTransparentBackground(transparent)
		}
		if hasMerge {
			renderer.SetSVGPathMerge(mergeOpts)
		}
	}
	restore := func() {
		renderer.SetCompression(prevCompression)
		renderer.SetContentMode(prevContentMode)
		renderer.SetOOXExport(prevOOXExport)
		renderer.SetTransparentBackground(prevTransparent)
		renderer.SetSVGPathMerge(prevPathMerge)
	}
	ctx := current.ctx
	var cancelOp func()
	if checkpointIndex < len(args) && args[checkpointIndex].Type() == platformTypeFunction {
		operation := e.newOutputContext(args[checkpointIndex])
		ctx = operation
		cancelOp = operation.cancel
	}
	copied := &session{
		Reader:                 current.Reader,
		Renderer:               renderer,
		ctx:                    ctx,
		sourceInput:            current.sourceInput,
		sourceFormat:           current.sourceFormat,
		sourceFontNames:        current.sourceFontNames,
		sourceSkipHiddenSlides: current.sourceSkipHiddenSlides,
		sourceOOXImport:        cloneWebUIOOXImportOptions(current.sourceOOXImport),
		sourceEncryptedCert:    current.sourceEncryptedCert,
		sourceCertReencrypt:    current.sourceCertReencrypt,
		editorEncryptionSet:    current.editorEncryptionSet,
		importedSignatures:     slices.Clone(current.importedSignatures),
		xlsxSheets:             slices.Clone(current.xlsxSheets),
		ooxInspectCache:        current.ooxInspectCache,
		fontFS:                 current.fontFS,
		sourceFontFS:           current.sourceFontFS,
		doc:                    current.doc,
		pageCache:              current.pageCache,
		pageMetaMu:             current.pageMetaMu,
		boxCache:               current.boxCache,
		editing:                current.editing,
		editor:                 current.editor,
	}
	outPwd := opts.outputPassword
	srcPwd := opts.sourcePassword
	keepOutPassword = true
	cleanup := func() {
		clear(outPwd)
		clear(srcPwd)
		restore()
		if cancelOp != nil {
			cancelOp()
		}
	}
	return copied, writerIndex, progressIndex, opts, cleanup, nil
}

// matchFontFiles 匹配文档所需的字体文件
// 入参: args 浏览器参数
// 返回: any 匹配的字体文件名称, error 错误信息
func (e *businessEngine) matchFontFiles(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing font files")
	}
	return e.matchFontFilesWith(args[0], e.currentSession.fontInfos)
}

// matchFontFilesWith 按给定的字体诊断快照匹配文档所需的字体文件
// 入参: files 可用字体文件名列表, fontInfos 文档字体诊断快照
// 返回: []string 匹配的字体文件名称, error 错误信息
func (e *businessEngine) matchFontFilesWith(files platformValue, fontInfos []ofdgo.FontInfo) ([]string, error) {
	ids := make([]string, 0, len(fontInfos))
	for _, info := range fontInfos {
		if info.Used > 0 {
			ids = append(ids, info.ID)
		}
	}
	return e.currentSession.Reader.MatchFontFiles(e.stringsFromJS(files), ids...)
}

// fontFaces 读取上传字体的名称和集合索引
// 入参: args 字体数据
// 返回: any 字体列表, error 错误信息
func (e *businessEngine) fontFaces(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	return (ofdgo.FontFile{Data: data}).LocalizedFaces(3, 0x0804)
}

// fontMenu 返回按来源隔离的字体族索引及所需款式候选
// 入参: args 字体信息、来源及可选目标款式的JSON
// 返回: any 分组和款式索引, error 参数错误
func (e *businessEngine) fontMenu(args []platformValue) (any, error) {
	var request struct {
		Faces   []ofdgo.FontFace `json:"faces"`
		Sources []string         `json:"sources"`
		Bold    bool             `json:"bold"`
		Italic  bool             `json:"italic"`
	}
	if err := json.Unmarshal([]byte(args[0].String()), &request); err != nil {
		return nil, err
	}
	faces := make([]basefont.Face, len(request.Faces))
	for i, face := range request.Faces {
		faces[i] = basefont.Face(face)
	}
	return map[string]any{"groups": basefont.FamilyIndexes(faces, request.Sources), "index": basefont.StyleIndex(faces, request.Bold, request.Italic)}, nil
}

// fontPreferenceOrder 按字体族偏好排列编辑字体候选索引
// 入参: args 候选字体和字体族别名组的JSON数据
// 返回: any 候选索引列表, error 错误信息
func (e *businessEngine) fontPreferenceOrder(args []platformValue) (any, error) {
	var request struct {
		Faces    []ofdgo.FontFace `json:"faces"`
		Families [][]string       `json:"families"`
	}
	if err := json.Unmarshal([]byte(args[0].String()), &request); err != nil {
		return nil, err
	}
	faces := make([]basefont.Face, len(request.Faces))
	for i, face := range request.Faces {
		faces[i] = basefont.Face(face)
	}
	return basefont.PreferenceOrder(faces, request.Families), nil
}

// fontFace 提取编辑时选定的字体，供输入预览和保存共用
// 入参: args 字体数据和零起始索引
// 返回: any 独立字体数据, error 错误信息
func (e *businessEngine) fontFace(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	data, err = (ofdgo.FontFile{Data: data}).Face(args[1].Int())
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(data)}), nil
}

// fontsFromJS 从浏览器值读取字体文件
// 入参: value 浏览器值
// 返回: []ofdgo.FontFile 字体文件, error 错误信息
func (e *businessEngine) fontsFromJS(value platformValue) ([]ofdgo.FontFile, error) {
	if isNilValue(value) {
		return nil, nil
	}
	length := value.Get("length").Int()
	fonts := make([]ofdgo.FontFile, 0, length)
	for i := 0; i < length; i++ {
		item := value.Index(i)
		data, err := e.bytesFromJS(item.Get("data"))
		if err != nil {
			return nil, err
		}
		fonts = append(fonts, ofdgo.FontFile{Name: item.Get("name").String(), Data: data})
	}
	return fonts, nil
}

// stringsFromJS 从浏览器值读取字符串列表
// 入参: value 浏览器值
// 返回: []string 字符串列表
func (e *businessEngine) stringsFromJS(value platformValue) []string {
	items := make([]string, value.Length())
	for i := range items {
		items[i] = value.Index(i).String()
	}
	return items
}

// packageDocuments 按需读取管理列表的元数据和页数，不切换当前文档或解析页面内容
// 入参: args 保留参数
// 返回: any 文档列表, error 编辑状态错误
func (e *businessEngine) packageDocuments(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	docBodies := e.currentSession.Reader.OFD().DocBody
	var entries []documentEntry
	var other []int
	var readErr error
	e.withEditor(func() {
		docCount := e.currentEditor.DocumentCount()
		curIdx := e.currentEditor.DocumentIndex()
		entries = make([]documentEntry, docCount)
		for i := range entries {
			info, err := e.currentEditor.DocumentInfo(i)
			if err != nil {
				readErr = err
				return
			}
			entry := &entries[i]
			body := docBodies[i]
			entry.Index, entry.Root, entry.ID = i, body.DocRoot, info.DocID
			entry.documentMeta = documentMetadata(info)
			if i == curIdx {
				count := e.currentEditor.PageCount()
				entry.PageCount = &count
			} else {
				other = append(other, i)
			}
		}
	})
	if readErr != nil {
		return nil, readErr
	}
	ctx := e.operationContext()
	if len(other) >= 2 && runtime.GOMAXPROCS(0) > 1 {
		workers := min(len(other), min(runtime.GOMAXPROCS(0), 8))
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					pos := int(next.Add(1) - 1)
					if pos >= len(other) || ctx.Err() != nil {
						return
					}
					idx := other[pos]
					if count, err := e.currentSession.Reader.DocumentPageCountContext(ctx, idx); err == nil {
						c := count
						entries[idx].PageCount = &c
					}
				}
			}()
		}
		wg.Wait()
	} else {
		for _, idx := range other {
			if count, err := e.currentSession.Reader.DocumentPageCountContext(ctx, idx); err == nil {
				c := count
				entries[idx].PageCount = &c
			}
		}
	}
	return entries, ctx.Err()
}

// documentVersions 读取当前文档的版本列表，包含尚未保存的编辑内容
// 入参: args 保留参数
// 返回: any 版本列表, error 读取错误
func (e *businessEngine) documentVersions(args []platformValue) (any, error) {
	ctx := e.operationContext()
	reader, err := e.activeReader(ctx)
	if err != nil {
		return nil, err
	}
	if e.currentSession == nil || reader != e.currentSession.Reader {
		defer func() { _ = reader.Close() }()
	}
	versions, err := reader.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]versionEntry, 0, len(versions)+1)
	hasMain := reader.OFD().DocBody[reader.DocumentIndex()].DocRoot != ""
	if hasMain {
		entries = append(entries, versionEntry{Default: true})
	}
	for _, version := range versions {
		entries = append(entries, versionEntry{ID: version.ID, Index: version.Index, Name: version.Name, Default: version.Current})
		if version.Current && hasMain {
			entries[0].Default = false
		}
	}
	return entries, nil
}

// documentNavigation 按需读取命名书签或通用扩展，不解释业务数据
// 入参: args 设置类型
// 返回: any 文档导航和扩展信息, error 读取错误
func (e *businessEngine) documentNavigation(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 1 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	switch args[0].String() {
	case "bookmarks", "actions":
		bookmarks, err := e.currentSession.Reader.Bookmarks()
		if err == nil {
			bookmarks = slices.Clone(bookmarks)
			for i := range bookmarks {
				bookmarks[i].Dest = e.viewportLinkDest(bookmarks[i].Dest)
			}
		}
		return map[string]any{"bookmarks": bookmarks}, err
	case "extensions":
		extensions, err := e.currentSession.Reader.ExtensionsContext(e.operationContext())
		return map[string]any{"extensions": extensions}, err
	default:
		return nil, fmt.Errorf("invalid navigation kind")
	}
}

// actionList 获取编辑对象的动作序列，返回独立数据，不触发动作
// 入参: args 归属、页码、图元标识和目录路径
// 返回: any 动作列表, error 归属或读取错误
func (e *businessEngine) actionList(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) != 4 {
		return nil, fmt.Errorf("invalid action selection")
	}
	var actions []ofdgo.Action
	var err error
	switch args[0].String() {
	case "document":
		actions = e.currentEditor.DocumentActions()
	case "page":
		actions, err = e.currentEditor.PageActions(args[1].Int())
	case "object":
		objectID := args[2].String()
		if strings.HasPrefix(objectID, "template:") || strings.Contains(objectID, "/") {
			path, pathErr := e.compositePath(objectID)
			if pathErr != nil {
				return nil, pathErr
			}
			actions, err = e.currentEditor.CompositeObjectActions(args[1].Int(), path)
		} else {
			actions, err = e.currentEditor.ObjectActions(args[1].Int(), objectID)
		}
	case "outline":
		actions, err = e.currentEditor.OutlineActions(e.indexesFromJS(args[3]))
	default:
		return nil, fmt.Errorf("invalid action scope")
	}
	if err != nil {
		return nil, err
	}
	for i := range actions {
		if actions[i].Goto != nil && actions[i].Goto.Dest != nil {
			*actions[i].Goto.Dest = e.viewportDest(*actions[i].Goto.Dest)
		}
	}
	return actions, nil
}

// annotationInfos 读取当前文档及版本的注释摘要，不解析页面图元
// 入参: args 可选起始页面和页数
// 返回: any 注释摘要, error 读取错误
func (e *businessEngine) annotationInfos(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var indexes []int
	if len(args) != 0 {
		for index := args[0].Int(); index < args[0].Int()+args[1].Int(); index++ {
			indexes = append(indexes, index)
		}
	}
	var infos []ofdgo.AnnotationInfo
	lastPage := -1
	var lastBox ofdgo.Box
	lastBoxOK := false
	err := e.currentSession.Reader.WalkAnnotationInfos(e.operationContext(), func(info ofdgo.AnnotationInfo) error {
		if info.Page > 0 {
			pageIdx := info.Page - 1
			if pageIdx != lastPage {
				lastPage = pageIdx
				box, boxErr := e.currentSession.pageBox(pageIdx, nil)
				lastBox = box
				lastBoxOK = boxErr == nil
			}
			if lastBoxOK {
				info.X -= lastBox.X
				info.Y -= lastBox.Y
			}
		}
		infos = append(infos, info)
		return nil
	}, indexes...)
	return infos, err
}

// exportVersion 提取指定历史版本并另存，不切换当前视图或修改编辑历史
// 入参: args 版本标识、写出回调、进度回调、压缩选项及取消检查
// 返回: any 保存结果, error 提取或写入错误
func (e *businessEngine) exportVersion(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 5 || args[0].Type() != platformTypeString || args[0].String() == "" {
		return nil, fmt.Errorf("invalid version export")
	}
	compression, checkpoint := args[3], args[4]
	if !isNilValue(compression) && compression.Type() == platformTypeObject {
		if v := compression.Get("contentMode"); !isNilValue(v) {
			mode, modeErr := contentModeFromJS(v)
			if modeErr != nil {
				return nil, modeErr
			}
			if mode != ofdgo.ContentModeVector {
				return nil, fmt.Errorf("导出历史版本不支持纯图、灰度或黑白模式")
			}
		}
	}
	ctx := e.newOutputContext(checkpoint)
	defer ctx.cancel()
	reader, err := e.activeReader(ctx)
	if err != nil {
		return nil, err
	}
	if e.currentSession == nil || reader != e.currentSession.Reader {
		defer func() { _ = reader.Close() }()
	}
	version, err := reader.ExtractVersionContext(ctx, args[0].String())
	if err != nil {
		return nil, err
	}
	defer version.Close()
	editor, err := version.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = editor.Close() }()
	return e.saveEditor(editor, []platformValue{args[1], args[2], platformNull(), compression, checkpoint})
}

// selectDocumentVersion 切换阅读版本，保留未保存修改与编辑实例，不写入编辑撤销历史
// 入参: args 版本标识
// 返回: any 文档信息, error 切换错误
func (e *businessEngine) selectDocumentVersion(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 1 || args[0].Type() != platformTypeString {
		return nil, fmt.Errorf("invalid version selection")
	}
	nextSession, err := e.currentSession.documentVersion(args[0].String())
	if err != nil {
		return nil, err
	}
	nextSession.editor = e.currentEditor
	nextSession.input, e.currentSession.input = e.currentSession.input, nil
	nextSession.ownedEditor, e.currentSession.ownedEditor = e.currentSession.ownedEditor, nil
	_ = e.currentSession.close()
	e.currentSession = nextSession
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	e.copiedObjects, e.copiedStyle = nil, nil
	return nextSession.summary(nil), nil
}

// selectDocument 切换包内文档，保留编辑快照与撤销历史并清除跨文档剪贴板
// 入参: args 文档索引及可选编辑态标志
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) selectDocument(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	previousEditing := e.currentSession.editing
	if len(args) > 1 && args[1].Type() == platformTypeBoolean && !args[1].Bool() {
		e.currentSession.editing = false
	}
	nextSession, err := e.currentSession.document(args[0].Int())
	if err != nil {
		e.currentSession.editing = previousEditing
		return nil, err
	}
	nextSession.input, e.currentSession.input = e.currentSession.input, nil
	nextSession.ownedEditor, e.currentSession.ownedEditor = e.currentSession.ownedEditor, nil
	_ = e.currentSession.close()
	e.currentSession, e.currentEditor = nextSession, nextSession.editor
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	e.copiedObjects, e.copiedStyle = nil, nil
	if !e.currentSession.editing {
		return e.currentSession.summary(nil), nil
	}
	return e.editorSummary(), nil
}

// activeReader 获取与当前视图文档及版本对齐的只读快照，保留未保存修改
// 入参: ctx 取消上下文
// 返回: *ofdgo.Reader 当前视图读取器, error 快照或定位错误
func (e *businessEngine) activeReader(ctx context.Context) (*ofdgo.Reader, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if e.currentEditor == nil {
		return e.currentSession.Reader, nil
	}
	docIndex := e.currentSession.Reader.DocumentIndex()
	verID, err := e.currentSession.Reader.DocumentVersionID()
	if err != nil {
		return nil, err
	}
	reader, err := e.currentEditor.Reader(ctx)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep && reader != nil {
			_ = reader.Close()
		}
	}()
	if reader.DocumentIndex() != docIndex {
		next, err := reader.DocumentContext(ctx, docIndex)
		if err != nil {
			return nil, err
		}
		_ = reader.Close()
		reader = next
	}
	currentVer, err := reader.DocumentVersionID()
	if err != nil {
		return nil, err
	}
	if currentVer != verID {
		next, err := reader.DocumentVersionContext(ctx, verID)
		if err != nil {
			return nil, err
		}
		_ = reader.Close()
		reader = next
	}
	keep = true
	return reader, nil
}

// credentialsFromJS 解析本次打开的口令或本机证书私钥
// 入参: value 解锁表单数据
// 返回: ofdgo.Credentials 会话凭据, error 错误信息
func (e *businessEngine) credentialsFromJS(value platformValue) (ofdgo.Credentials, error) {
	credentials := ofdgo.Credentials{UserName: optionalString(value.Get("userName"))}
	if keyValue := value.Get("key"); !isNilValue(keyValue) {
		key, err := e.bytesFromJS(keyValue)
		if err != nil {
			return credentials, err
		}
		defer clear(key)
		certificate, err := e.bytesFromJS(value.Get("certificate"))
		if err != nil {
			return credentials, err
		}
		var password []byte
		if field := value.Get("keyPassword"); !isNilValue(field) {
			password, err = e.bytesFromJS(field)
			if err != nil {
				return credentials, err
			}
			defer clear(password)
		}
		signer, certificate, err := ofdgo.ParseSignatureIdentity(certificate, key, password)
		if err != nil {
			return credentials, ofdgo.ErrInvalidCredentials
		}
		decrypter, ok := signer.(crypto.Decrypter)
		if !ok {
			return credentials, ofdgo.ErrInvalidCredentials
		}
		credentials.Certificate, credentials.Decrypter = certificate, decrypter
		return credentials, nil
	}
	field := value.Get("password")
	if field.Type() == platformTypeString {
		credentials.Password = []byte(field.String())
		return credentials, nil
	}
	var err error
	credentials.Password, err = e.bytesFromJS(field)
	return credentials, err
}

// passwordBytesFromJS 解析字节切片或UTF-8字符串形式的口令，空值返回nil
// 入参: value 口令参数值
// 返回: []byte 口令字节切片, error 参数错误
func (e *businessEngine) passwordBytesFromJS(value platformValue) ([]byte, error) {
	if isNilValue(value) {
		return nil, nil
	}
	if value.Type() == platformTypeString {
		s := value.String()
		if s == "" {
			return nil, nil
		}
		return []byte(s), nil
	}
	return e.bytesFromJS(value)
}

// securityFilesFromJS 读取会话内的本机证据文件
// 入参: value 二进制数组列表
// 返回: [][]byte 文件内容, error 错误信息
func (e *businessEngine) securityFilesFromJS(value platformValue) ([][]byte, error) {
	if isNilValue(value) {
		return nil, nil
	}
	files := make([][]byte, value.Length())
	for i := range files {
		var err error
		files[i], err = e.bytesFromJS(value.Index(i))
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// certFilesFromJS 读取PEM、Base64或原始二进制证书列表
// 入参: value 证书数组
// 返回: [][]byte 证书字节列表, error 解析错误
func (e *businessEngine) certFilesFromJS(value platformValue) ([][]byte, error) {
	if isNilValue(value) {
		return nil, nil
	}
	certs := make([][]byte, 0, value.Length())
	for i := 0; i < value.Length(); i++ {
		item := value.Index(i)
		if item.Type() == platformTypeString {
			raw := strings.TrimSpace(item.String())
			if raw == "" {
				continue
			}
			if strings.Contains(raw, "-----BEGIN") {
				certs = append(certs, []byte(raw))
			} else if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil {
				certs = append(certs, decoded)
			} else {
				return nil, fmt.Errorf("invalid certificate encoding")
			}
			continue
		}
		data, err := e.bytesFromJS(item)
		if err != nil {
			return nil, err
		}
		certs = append(certs, data)
	}
	return certs, nil
}

// optionalStringsFromJS 读取可选字符串数组
// 入参: value 平台参数值
// 返回: []string 字符串列表
func (e *businessEngine) optionalStringsFromJS(value platformValue) []string {
	if !isArrayValue(value) || value.Length() == 0 {
		return nil
	}
	return e.stringsFromJS(value)
}

// signatureTimestampOptionsFromJS 解析离线RFC3161时间戳验证选项
// 入参: input 参数对象, defaultCerts 默认辅助证书, defaultTime 默认验证时间
// 返回: ofdgo.SignatureTimestampOptions 时间戳选项, bool 是否包含显式时间戳配置, error 解析错误
func (e *businessEngine) signatureTimestampOptionsFromJS(input platformValue, defaultCerts [][]byte, defaultTime *time.Time) (ofdgo.SignatureTimestampOptions, bool, error) {
	var opts ofdgo.SignatureTimestampOptions
	if isNilValue(input) || input.Type() != platformTypeObject {
		return opts, false, nil
	}
	trustCerts, err := e.securityFilesFromJS(input.Get("trustCerts"))
	if err != nil {
		return opts, false, err
	}
	if len(trustCerts) == 0 {
		trustCerts, err = e.securityFilesFromJS(input.Get("roots"))
		if err != nil {
			return opts, false, err
		}
	}
	if len(trustCerts) == 0 {
		trustCerts, err = e.securityFilesFromJS(input.Get("timestampRoots"))
		if err != nil {
			return opts, false, err
		}
	}
	certs, err := e.securityFilesFromJS(input.Get("certificates"))
	if err != nil {
		return opts, false, err
	}
	if len(certs) == 0 {
		certs = defaultCerts
	}
	tokens, err := e.securityFilesFromJS(input.Get("tokens"))
	if err != nil {
		return opts, false, err
	}
	verifyTime, err := parseOptionalVerifyTime(input.Get("verifyTime"))
	if err != nil {
		return opts, false, err
	}
	if verifyTime == nil {
		verifyTime = defaultTime
	}
	policyOID := cmp.Or(strings.TrimSpace(optionalString(input.Get("policyOID"))), strings.TrimSpace(optionalString(input.Get("timestampPolicyOID"))))
	nonceVal := input.Get("nonce")
	if isNilValue(nonceVal) {
		nonceVal = input.Get("timestampNonce")
	}
	nonce, err := parseOptionalBigInt(nonceVal)
	if err != nil {
		return opts, false, err
	}
	required := optionalBool(input.Get("required")) || optionalBool(input.Get("requireTimestamp"))
	opts = ofdgo.SignatureTimestampOptions{
		Tokens:       tokens,
		TrustCerts:   trustCerts,
		Certificates: certs,
		Required:     required,
		PolicyOID:    policyOID,
		Nonce:        nonce,
		VerifyTime:   verifyTime,
	}
	configured := required || len(trustCerts) > 0 || len(tokens) > 0 || policyOID != "" || nonce != nil
	return opts, configured, nil
}

// signatureRevocationOptionsFromJS 解析离线吊销检查选项
// 入参: input 参数对象, defaultCerts 默认辅助证书, defaultTime 默认验证时间
// 返回: ofdgo.SignatureRevocationOptions 吊销检查选项, bool 是否包含显式吊销配置, error 解析错误
func (e *businessEngine) signatureRevocationOptionsFromJS(input platformValue, defaultCerts [][]byte, defaultTime *time.Time) (ofdgo.SignatureRevocationOptions, bool, error) {
	var opts ofdgo.SignatureRevocationOptions
	if isNilValue(input) || input.Type() != platformTypeObject {
		return opts, false, nil
	}
	crls, err := e.securityFilesFromJS(input.Get("crls"))
	if err != nil {
		return opts, false, err
	}
	ocsp, err := e.securityFilesFromJS(input.Get("ocsp"))
	if err != nil {
		return opts, false, err
	}
	if len(ocsp) == 0 {
		ocsp, err = e.securityFilesFromJS(input.Get("ocspResponses"))
		if err != nil {
			return opts, false, err
		}
	}
	certs, err := e.securityFilesFromJS(input.Get("certificates"))
	if err != nil {
		return opts, false, err
	}
	if len(certs) == 0 {
		certs = defaultCerts
	}
	verifyTime, err := parseOptionalVerifyTime(input.Get("verifyTime"))
	if err != nil {
		return opts, false, err
	}
	if verifyTime == nil {
		verifyTime = defaultTime
	}
	maxAgeVal := input.Get("maxAge")
	if isNilValue(maxAgeVal) {
		maxAgeVal = input.Get("revocationMaxAge")
	}
	maxAge, err := parseOptionalDuration(maxAgeVal)
	if err != nil {
		return opts, false, err
	}
	required := optionalBool(input.Get("required")) || optionalBool(input.Get("requireRevocation"))
	opts = ofdgo.SignatureRevocationOptions{
		SignatureRevocationEvidence: ofdgo.SignatureRevocationEvidence{CRLs: crls, OCSPResponses: ocsp},
		Certificates:                certs,
		Required:                    required,
		VerifyTime:                  verifyTime,
		MaxAge:                      maxAge,
	}
	configured := required || len(crls) > 0 || len(ocsp) > 0 || maxAge > 0
	return opts, configured, nil
}

// signatureVerifyOptionsFromJS 解析验签策略、信任锚、时间、时间戳与吊销完整选项
// 入参: input 前端验签参数对象
// 返回: []ofdgo.SignatureVerifyOption 验签选项列表, bool 是否包含自定义策略或证据, error 解析错误
func (e *businessEngine) signatureVerifyOptionsFromJS(input platformValue) ([]ofdgo.SignatureVerifyOption, bool, error) {
	if isNilValue(input) || input.Type() != platformTypeObject {
		return []ofdgo.SignatureVerifyOption{ofdgo.WithSignatureCompatibility(e.compatibility)}, false, nil
	}
	roots, err := e.securityFilesFromJS(input.Get("roots"))
	if err != nil {
		return nil, false, err
	}
	certs, err := e.securityFilesFromJS(input.Get("certificates"))
	if err != nil {
		return nil, false, err
	}
	verifyTime, err := parseOptionalVerifyTime(input.Get("verifyTime"))
	if err != nil {
		return nil, false, err
	}
	rejectWeak := false
	if v := input.Get("rejectWeakAlgorithms"); v.Type() == platformTypeBoolean {
		rejectWeak = v.Bool()
	}
	requireCoverage := false
	if v := input.Get("requireDocumentCoverage"); v.Type() == platformTypeBoolean {
		requireCoverage = v.Bool()
	}
	policy := ofdgo.SignaturePolicy{
		OFDVersions:             e.optionalStringsFromJS(input.Get("ofdVersions")),
		SESVersions:             e.indexesFromJS(input.Get("sesVersions")),
		SignedDataVersions:      e.indexesFromJS(input.Get("signedDataVersions")),
		DigestMethods:           e.optionalStringsFromJS(input.Get("digestMethods")),
		SignatureMethods:        e.optionalStringsFromJS(input.Get("signatureMethods")),
		RequiredFiles:           e.optionalStringsFromJS(input.Get("requiredFiles")),
		RejectWeakAlgorithms:    rejectWeak,
		RequireDocumentCoverage: requireCoverage,
		RequireTimestamp:        optionalBool(input.Get("requireTimestamp")),
		RequireRevocation:       optionalBool(input.Get("requireRevocation")),
	}
	hasPolicy := len(policy.OFDVersions) > 0 || len(policy.SESVersions) > 0 || len(policy.SignedDataVersions) > 0 ||
		len(policy.DigestMethods) > 0 || len(policy.SignatureMethods) > 0 || len(policy.RequiredFiles) > 0 ||
		policy.RejectWeakAlgorithms || policy.RequireDocumentCoverage || policy.RequireTimestamp || policy.RequireRevocation
	var options []ofdgo.SignatureVerifyOption
	if hasPolicy {
		options = append(options, ofdgo.WithSignaturePolicy(policy))
	}
	if len(roots) > 0 {
		options = append(options, ofdgo.WithSignatureTrustCerts(roots...))
	}
	if len(certs) > 0 {
		options = append(options, ofdgo.WithSignatureCerts(certs...))
	}
	if verifyTime != nil {
		options = append(options, ofdgo.WithSignatureVerifyTime(*verifyTime))
	}
	tsInput := input.Get("timestamp")
	if isNilValue(tsInput) || tsInput.Type() != platformTypeObject {
		tsInput = input
	}
	tsOpts, tsConfigured, err := e.signatureTimestampOptionsFromJS(tsInput, certs, verifyTime)
	if err != nil {
		return nil, false, err
	}
	if tsConfigured || policy.RequireTimestamp {
		if policy.RequireTimestamp {
			tsOpts.Required = true
		}
		options = append(options, ofdgo.WithSignatureTimestamp(tsOpts))
	}
	revInput := input.Get("revocation")
	if isNilValue(revInput) || revInput.Type() != platformTypeObject {
		revInput = input
	}
	revOpts, revConfigured, err := e.signatureRevocationOptionsFromJS(revInput, slices.Concat(certs, roots), verifyTime)
	if err != nil {
		return nil, false, err
	}
	if revConfigured || policy.RequireRevocation {
		if policy.RequireRevocation {
			revOpts.Required = true
		}
		options = append(options, ofdgo.WithSignatureRevocation(revOpts))
	}
	options = append(options, ofdgo.WithSignatureCompatibility(e.compatibility))
	customPolicy := len(roots) > 0 || len(certs) > 0 || verifyTime != nil || tsConfigured || revConfigured || hasPolicy
	return options, customPolicy, nil
}

// verifyOOXImportedSignatures 按前端验签参数对外部Office源文档执行X.509信任链、时间戳与离线吊销复验
// 入参: ctx 取消上下文, sourceInput 原始Office随机输入源, input 前端验签参数对象
// 返回: []ofdgo.ImportedSignature 复验后的导入签名摘要列表, error 参数或读取错误
func (e *businessEngine) verifyOOXImportedSignatures(ctx context.Context, sourceInput *ofdgo.Input, input platformValue) ([]ofdgo.ImportedSignature, error) {
	if sourceInput == nil || sourceInput.Size() <= 0 {
		return nil, nil
	}
	rootsRaw, err := e.securityFilesFromJS(input.Get("roots"))
	if err != nil {
		return nil, err
	}
	certsRaw, err := e.securityFilesFromJS(input.Get("certificates"))
	if err != nil {
		return nil, err
	}
	verifyTime, err := parseOptionalVerifyTime(input.Get("verifyTime"))
	if err != nil {
		return nil, err
	}
	revInput := input.Get("revocation")
	if isNilValue(revInput) || revInput.Type() != platformTypeObject {
		revInput = input
	}
	crlsRaw, err := e.securityFilesFromJS(revInput.Get("crls"))
	if err != nil {
		return nil, err
	}
	ocspRaw, err := e.securityFilesFromJS(revInput.Get("ocsp"))
	if err != nil {
		return nil, err
	}
	if len(ocspRaw) == 0 {
		ocspRaw, err = e.securityFilesFromJS(revInput.Get("ocspResponses"))
		if err != nil {
			return nil, err
		}
	}
	requireRevocation := optionalBool(input.Get("requireRevocation")) || optionalBool(revInput.Get("required")) || optionalBool(revInput.Get("requireRevocation"))
	maxAgeVal := revInput.Get("maxAge")
	if isNilValue(maxAgeVal) {
		maxAgeVal = revInput.Get("revocationMaxAge")
	}
	maxAge, err := parseOptionalDuration(maxAgeVal)
	if err != nil {
		return nil, err
	}
	requireTimestamp := optionalBool(input.Get("requireTimestamp"))
	if tsInput := input.Get("timestamp"); !isNilValue(tsInput) && tsInput.Type() == platformTypeObject {
		requireTimestamp = requireTimestamp || optionalBool(tsInput.Get("required")) || optionalBool(tsInput.Get("requireTimestamp"))
	}
	rootCerts, err := parseWebUIX509Certs(rootsRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid trust root certificate: %w", err)
	}
	interCerts, err := parseWebUIX509Certs(certsRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid intermediate certificate: %w", err)
	}
	x509Opts := &x509.VerifyOptions{
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	if len(rootCerts) > 0 {
		pool := x509.NewCertPool()
		for _, c := range rootCerts {
			pool.AddCert(c)
		}
		x509Opts.Roots = pool
	}
	if len(interCerts) > 0 {
		pool := x509.NewCertPool()
		for _, c := range interCerts {
			pool.AddCert(c)
		}
		x509Opts.Intermediates = pool
	}
	if verifyTime != nil {
		x509Opts.CurrentTime = *verifyTime
	}
	var checkedMu sync.Mutex
	checkedCerts := make(map[string]bool)
	markChecked := func(c *x509.Certificate) {
		if c == nil || len(c.Raw) == 0 {
			return
		}
		checkedMu.Lock()
		checkedCerts[string(c.Raw)] = true
		checkedMu.Unlock()
	}
	extraCerts := slices.Concat(interCerts, rootCerts)
	ooxVerifyOpts := ooxgo.DigitalSignatureVerifyOptions{
		X509:             x509Opts,
		VerifyRevocation: buildOOXRevocationVerifier(crlsRaw, ocspRaw, extraCerts, verifyTime, maxAge, requireRevocation, markChecked),
	}
	ooxReader, err := ooxgo.OpenContext(ctx, sourceInput, sourceInput.Size(), buildWebUIOOXOpenOptions(e.sourcePassword, e.sourceDecrypter, false, nil)...)
	if err != nil {
		return nil, err
	}
	defer ooxReader.Close()
	if ov, ovErr := ooxReader.InspectOverview(ctx); ovErr == nil && !ov.HasSignatures {
		return nil, nil
	}
	sigs, err := ooxReader.VerifyDigitalSignaturesWithOptionsContext(ctx, ooxVerifyOpts)
	if err != nil {
		return nil, err
	}
	out := make([]ofdgo.ImportedSignature, 0, len(sigs))
	for _, ds := range sigs {
		item := mapOOXDigitalSignature(ds, true)
		if item.RevocationChecked && item.RevocationError == "" {
			if ds.Certificate == nil || !checkedCerts[string(ds.Certificate.Raw)] {
				item.RevocationChecked = false
			}
		}
		if requireTimestamp && !item.TimestampValid && item.Error == "" {
			item.Error = "missing or invalid timestamp"
		}
		out = append(out, item)
	}
	return out, nil
}

// inspectOfficeSource 只读检查当前未编辑外部Office源文档的变体、敏感度标签、签名与原生结构，优先复用会话检视缓存避免重复开销
// 入参: args 可选查询参数对象（工作表/区域/上限或幻灯片序号）
// 返回: any 结构化只读检查摘要, error 会话或参数错误
func (e *businessEngine) inspectOfficeSource(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if e.currentSession.editing || e.currentEditor != nil || e.currentSession.editor != nil {
		return nil, fmt.Errorf("cannot inspect Office source in edit mode")
	}
	sourceInput := e.currentSession.sourceInput
	sourceFormat := e.currentSession.sourceFormat
	if sourceInput == nil && e.source != nil {
		sourceInput = e.source.input
		sourceFormat = e.source.format
	}
	if sourceInput == nil || !isOOXFormat(sourceFormat) {
		return nil, fmt.Errorf("current document is not an unedited Office source")
	}
	var req platformValue
	if len(args) > 0 && !isNilValue(args[0]) {
		if args[0].Type() != platformTypeObject {
			return nil, fmt.Errorf("invalid inspect options")
		}
		req = args[0]
	}
	ctx := e.operationContext()
	cache := e.currentSession.ooxInspectCache
	openReader := func() (*ooxgo.Reader, error) {
		var xlsxImp *ofdgo.OOXImportOptions
		if sourceFormat == ofdgo.FormatXLSX {
			imp := e.currentSession.sourceOOXImport
			xlsxImp = &imp
		}
		openOpts := buildWebUIOOXOpenOptions(e.sourcePassword, e.sourceDecrypter, false, xlsxImp, ooxgo.WithRevisionMode("all"), ooxgo.WithShowComments(true))
		return ooxgo.OpenContext(ctx, sourceInput, sourceInput.Size(), openOpts...)
	}
	switch sourceFormat {
	case ofdgo.FormatXLSX:
		sheetName := strings.TrimSpace(optionalString(req.Get("sheet")))
		rangeExpr := strings.TrimSpace(optionalString(req.Get("range")))
		includeCells := optionalBool(req.Get("includeCells"))
		hasSheetIndex := !isNilValue(req.Get("sheetIndex")) && req.Get("sheetIndex").Type() == platformTypeNumber
		sheetIdx := -1
		if hasSheetIndex {
			sheetIdx = req.Get("sheetIndex").Int()
		}
		maxCells := 200
		if v := req.Get("maxCells"); !isNilValue(v) && v.Type() == platformTypeNumber {
			n := v.Int()
			if n < 1 || n > 1000 {
				return nil, fmt.Errorf("invalid maxCells %d", n)
			}
			maxCells = n
		}
		needCells := sheetName != "" || hasSheetIndex || rangeExpr != "" || includeCells
		baseInfo, cachedSheets, wb := cache.loadXLSX()
		if baseInfo == nil || cachedSheets == nil || (needCells && wb == nil) {
			ooxReader, err := openReader()
			if err != nil {
				return nil, err
			}
			defer ooxReader.Close()
			if baseInfo == nil {
				baseInfo = buildOOXBaseInspectInfo(ctx, ooxReader, e.currentSession.importedSignatures)
			}
			parsedWB, wbErr := ooxReader.WorkbookContext(ctx)
			if wbErr != nil {
				return nil, wbErr
			}
			wb = parsedWB
			summaries := e.currentSession.xlsxSheets
			if len(summaries) == 0 {
				sheetRanges, _ := ooxReader.SheetPageRanges(ctx)
				var ooxOutlines []ooxgo.OutlineItem
				if len(sheetRanges) == 0 {
					ooxOutlines, _ = ooxReader.Outlines(ctx)
				}
				totalPages := 0
				if e.currentSession.doc != nil {
					totalPages = len(e.currentSession.doc.Pages.Page)
				}
				summaries = buildXLSXSheetSummaries(sheetRanges, wb, totalPages, nil, ooxOutlines, e.currentSession.sourceOOXImport.SheetFilter)
			}
			cachedSheets = buildXLSXInspectSheets(wb, summaries)
			var cachedWB *ooxgo.Workbook
			if sourceInput.Size() <= ooxInspectCacheMaxWorkbookBytes {
				cachedWB = wb
			}
			cache.storeXLSX(baseInfo, cachedSheets, cachedWB)
		}
		result := maps.Clone(baseInfo)
		sheets := mergeXLSXSheetPagesIntoInspect(cachedSheets, e.currentSession.xlsxSheets)
		result["sheetCount"] = len(sheets)
		result["sheets"] = sheets
		if needCells && wb != nil {
			var target *ooxgo.Sheet
			if sheetName != "" {
				target = wb.FindSheet(sheetName)
				if target == nil {
					return nil, fmt.Errorf("sheet %q not found", sheetName)
				}
			} else if hasSheetIndex {
				if sheetIdx < 0 || sheetIdx >= len(wb.Sheets) || wb.Sheets[sheetIdx] == nil {
					return nil, fmt.Errorf("sheet index %d out of range", sheetIdx)
				}
				target = wb.Sheets[sheetIdx]
			} else if len(wb.Sheets) > 0 {
				target = wb.Sheets[0]
			}
			if target != nil {
				r1, c1, r2, c2, rangeErr := parseXLSXInspectRange(rangeExpr)
				if rangeErr != nil {
					return nil, rangeErr
				}
				rowKeys := make([]int, 0, len(target.Rows))
				for rIdx := range target.Rows {
					if r2 >= 0 && (rIdx < r1 || rIdx > r2) {
						continue
					}
					rowKeys = append(rowKeys, rIdx)
				}
				slices.Sort(rowKeys)
				cells := make([]map[string]any, 0, min(maxCells, 64))
				truncated := false
				for _, rIdx := range rowKeys {
					rowMap := target.Rows[rIdx]
					colKeys := make([]int, 0, len(rowMap))
					for cIdx := range rowMap {
						if c2 >= 0 && (cIdx < c1 || cIdx > c2) {
							continue
						}
						colKeys = append(colKeys, cIdx)
					}
					slices.Sort(colKeys)
					for _, cIdx := range colKeys {
						cell := rowMap[cIdx]
						if cell.Type == ooxgo.CellEmpty && cell.Raw == "" && cell.Text == "" && cell.Formula == "" {
							continue
						}
						if len(cells) >= maxCells {
							truncated = true
							break
						}
						ref, _ := ooxgo.CoordinatesToCellName(rIdx, cIdx)
						item := map[string]any{
							"ref":  ref,
							"row":  rIdx + 1,
							"col":  cIdx + 1,
							"type": ooxCellTypeName(cell.Type),
						}
						if cell.Formula != "" {
							item["formula"] = cell.Formula
						}
						if cell.Raw != "" {
							item["raw"] = cell.Raw
						}
						if cell.Text != "" {
							item["text"] = cell.Text
						}
						cells = append(cells, item)
					}
					if truncated {
						break
					}
				}
				result["selectedSheet"] = target.Name
				if rangeExpr != "" {
					result["range"] = rangeExpr
				}
				result["cells"] = cells
				result["truncated"] = truncated
			}
		}
		return result, nil
	case ofdgo.FormatDOCX:
		baseInfo, docxData := cache.loadDOCX()
		if baseInfo == nil || docxData == nil {
			ooxReader, err := openReader()
			if err != nil {
				return nil, err
			}
			defer ooxReader.Close()
			baseInfo = buildOOXBaseInspectInfo(ctx, ooxReader, e.currentSession.importedSignatures)
			wdoc, docErr := ooxReader.WordContext(ctx)
			if docErr != nil {
				return nil, docErr
			}
			revisions := make([]map[string]any, 0)
			for _, sec := range wdoc.Sections {
				if sec == nil {
					continue
				}
				if sec.Revision != nil {
					revisions = append(revisions, map[string]any{
						"id":       sec.Revision.ID,
						"type":     sec.Revision.Type,
						"author":   sec.Revision.Author,
						"date":     sec.Revision.Date,
						"location": "section",
					})
				}
				collectWordBlockRevisions(sec.Blocks, "body", &revisions)
				for _, hf := range []*ooxgo.WordHeaderFooter{sec.Header, sec.FirstHeader, sec.EvenHeader} {
					if hf != nil {
						collectWordBlockRevisions(hf.Blocks, "header", &revisions)
					}
				}
				for _, hf := range []*ooxgo.WordHeaderFooter{sec.Footer, sec.FirstFooter, sec.EvenFooter} {
					if hf != nil {
						collectWordBlockRevisions(hf.Blocks, "footer", &revisions)
					}
				}
			}
			for _, fn := range wdoc.Footnotes {
				collectWordBlockRevisions(fn.Blocks, "footnote", &revisions)
			}
			for _, en := range wdoc.Endnotes {
				collectWordBlockRevisions(en.Blocks, "endnote", &revisions)
			}
			comments := buildWordCommentsTree(wdoc.Comments)
			docxData = map[string]any{
				"trackRevisions": wdoc.TrackRevisions,
				"revisionCount":  len(revisions),
				"revisions":      revisions,
				"commentCount":   len(wdoc.Comments),
				"comments":       comments,
			}
			cache.storeDOCX(baseInfo, docxData)
		}
		result := maps.Clone(baseInfo)
		maps.Copy(result, docxData)
		if allRevs, ok := docxData["revisions"].([]map[string]any); ok {
			revOffset := 0
			if v := req.Get("revisionOffset"); !isNilValue(v) && v.Type() == platformTypeNumber {
				n := v.Int()
				if n < 0 {
					return nil, fmt.Errorf("invalid revisionOffset %d", n)
				}
				revOffset = n
			}
			revLimit := 0
			if v := req.Get("revisionLimit"); !isNilValue(v) && v.Type() == platformTypeNumber {
				n := v.Int()
				if n < 0 {
					return nil, fmt.Errorf("invalid revisionLimit %d", n)
				}
				revLimit = n
			}
			if revOffset > 0 || revLimit > 0 {
				start, end := clampSliceWindow(len(allRevs), revOffset, revLimit)
				result["revisions"] = cloneInspectSlice(allRevs[start:end])
				result["revisionOffset"] = start
				if end < len(allRevs) {
					result["revisionsTruncated"] = true
				}
			} else {
				result["revisions"] = cloneInspectSlice(allRevs)
			}
		}
		return result, nil
	case ofdgo.FormatPPTX:
		baseInfo, pptxData, allSlides := cache.loadPPTX()
		if baseInfo == nil || pptxData == nil {
			ooxReader, err := openReader()
			if err != nil {
				return nil, err
			}
			defer ooxReader.Close()
			baseInfo = buildOOXBaseInspectInfo(ctx, ooxReader, e.currentSession.importedSignatures)
			pres, presErr := ooxReader.PresentationContext(ctx)
			if presErr != nil {
				return nil, presErr
			}
			hiddenSlides := make([]int, 0)
			allSlides = make([]map[string]any, 0, len(pres.Slides))
			animationCount := 0
			for idx, sl := range pres.Slides {
				num := idx + 1
				if sl != nil && sl.Hidden {
					hiddenSlides = append(hiddenSlides, num)
				}
				entry := map[string]any{
					"slide":  num,
					"hidden": sl != nil && sl.Hidden,
				}
				if sl != nil {
					if sl.Name != "" {
						entry["name"] = sl.Name
					}
					if sl.LayoutName != "" {
						entry["layoutName"] = sl.LayoutName
					}
					if notes := pptxSlideNotesText(sl); notes != "" {
						entry["notes"] = notes
					}
					if len(sl.Comments) > 0 {
						cList := make([]map[string]any, 0, len(sl.Comments))
						for _, c := range sl.Comments {
							cList = append(cList, mapSlideComment(c))
						}
						entry["comments"] = cList
					}
					if tr := mapPPTXTransition(sl.Transition); tr != nil {
						entry["transition"] = tr
					}
					if anims, animCount := mapPPTXAnimations(sl); anims != nil {
						entry["animations"] = anims
						animationCount += animCount
					}
					if media := collectPPTXSlideMedia(sl); len(media) > 0 {
						entry["media"] = media
					}
				}
				allSlides = append(allSlides, entry)
			}
			sections := make([]map[string]any, 0, len(pres.Sections))
			for _, sec := range pres.Sections {
				sections = append(sections, mapPPTXSlideGroup(sec.ID, sec.Name, sec.SlideIndices, len(pres.Slides)))
			}
			customShows := make([]map[string]any, 0, len(pres.CustomShows))
			for _, cs := range pres.CustomShows {
				customShows = append(customShows, mapPPTXSlideGroup(cs.ID, cs.Name, cs.SlideIndices, len(pres.Slides)))
			}
			pptxData = map[string]any{
				"slideCount":     len(pres.Slides),
				"hiddenSlides":   hiddenSlides,
				"slideWidth":     pres.Width,
				"slideHeight":    pres.Height,
				"sections":       sections,
				"customShows":    customShows,
				"hasAnimations":  animationCount > 0,
				"animationCount": animationCount,
			}
			if pres.SlideSizeType != "" {
				pptxData["slideSizeType"] = pres.SlideSizeType
			}
			if pres.ShowSpecialPlaceholdersOnTitleSlide != nil {
				pptxData["showSpecialPlsOnTitleSlide"] = *pres.ShowSpecialPlaceholdersOnTitleSlide
			}
			if pres.RTL {
				pptxData["rtl"] = true
			}
			if pres.PresentationProperties != nil {
				if pres.PresentationProperties.PrintColorMode != "" {
					pptxData["printColorMode"] = pres.PresentationProperties.PrintColorMode
				}
				if pres.PresentationProperties.FrameSlides != nil {
					pptxData["frameSlides"] = *pres.PresentationProperties.FrameSlides
				}
			}
			cache.storePPTX(baseInfo, pptxData, allSlides)
		}
		slideCount := len(allSlides)
		filterSlide := 0
		if v := req.Get("slide"); !isNilValue(v) && v.Type() == platformTypeNumber {
			filterSlide = v.Int()
			if filterSlide < 1 || filterSlide > slideCount {
				return nil, fmt.Errorf("slide %d out of range (1-%d)", filterSlide, slideCount)
			}
		}
		result := maps.Clone(baseInfo)
		maps.Copy(result, pptxData)
		if filterSlide > 0 {
			result["slides"] = []map[string]any{maps.Clone(allSlides[filterSlide-1])}
		} else {
			result["slides"] = cloneInspectSlice(allSlides)
		}
		return result, nil
	default:
		ooxReader, err := openReader()
		if err != nil {
			return nil, err
		}
		defer ooxReader.Close()
		return buildOOXBaseInspectInfo(ctx, ooxReader, e.currentSession.importedSignatures), nil
	}
}

// verifySignatures 按本机信任锚、策略范围和离线证据重新验签，自定义严格策略不覆写常规会话缓存
// 入参: args 信任根、辅助证书、策略范围、时间戳及撤销证据
// 返回: any 分项报告, error 错误信息
func (e *businessEngine) verifySignatures(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("missing signature verification arguments")
	}
	input := args[0]
	options, customPolicy, err := e.signatureVerifyOptionsFromJS(input)
	if err != nil {
		return nil, err
	}
	scope := strings.ToLower(strings.TrimSpace(optionalString(input.Get("scope"))))
	versionID := optionalString(input.Get("versionId"))
	ctx := e.operationContext()
	var reports []ofdgo.SignatureVerifyReport
	cacheCurrent := false
	switch scope {
	case "", "document":
		if versionID != "" {
			reports, err = e.currentSession.Reader.VerifyDocumentVersionSignaturesContext(ctx, e.currentSession.Reader.DocumentIndex(), versionID, options...)
		} else {
			reports, err = e.currentSession.Reader.VerifyDocumentSignaturesContext(ctx, e.currentSession.Reader.DocumentIndex(), options...)
			cacheCurrent = !customPolicy
		}
	case "package":
		reports, err = e.currentSession.Reader.VerifySignaturesContext(ctx, options...)
	case "version":
		reports, err = e.currentSession.Reader.VerifyDocumentVersionSignaturesContext(ctx, e.currentSession.Reader.DocumentIndex(), versionID, options...)
	default:
		return nil, fmt.Errorf("invalid signature verification scope %q", scope)
	}
	if err != nil {
		return nil, err
	}
	infos := make([]signatureInfo, len(reports))
	for i, report := range reports {
		infos[i] = e.currentSession.signatureInfo(report)
	}
	if cacheCurrent {
		e.currentSession.signatures, e.currentSession.signatureError, e.currentSession.signaturesRead = infos, nil, true
	}
	result := map[string]any{"signatures": infos, "signatureCount": len(infos), "signatureError": ""}
	sourceInput := e.currentSession.sourceInput
	sourceFormat := e.currentSession.sourceFormat
	if sourceInput == nil && e.source != nil {
		sourceInput = e.source.input
		sourceFormat = e.source.format
	}
	if sourceInput != nil && isOOXFormat(sourceFormat) {
		importedInfos, ooxErr := e.verifyOOXImportedSignatures(ctx, sourceInput, input)
		if ooxErr != nil {
			return nil, ooxErr
		}
		if len(importedInfos) > 0 || len(e.currentSession.importedSignatures) > 0 {
			if cacheCurrent {
				e.currentSession.importedSignatures = slices.Clone(importedInfos)
				e.sourceSignatures = slices.Clone(importedInfos)
			}
			result["importedSignatures"] = importedInfos
		}
	} else if len(e.currentSession.importedSignatures) > 0 {
		result["importedSignatures"] = slices.Clone(e.currentSession.importedSignatures)
	}
	return result, nil
}

// verifySignatureTimestamp 独立验证RFC3161时间戳令牌与原始字节的绑定及信任链
// 入参: args 时间戳令牌DER、原始字节及可选验证选项
// 返回: any 时间戳验证报告, error 参数错误
func (e *businessEngine) verifySignatureTimestamp(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("missing timestamp verification arguments")
	}
	token, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[1])
	if err != nil {
		return nil, err
	}
	var options ofdgo.SignatureTimestampOptions
	if len(args) > 2 && !isNilValue(args[2]) {
		options, _, err = e.signatureTimestampOptionsFromJS(args[2], nil, nil)
		if err != nil {
			return nil, err
		}
	}
	report := ofdgo.VerifySignatureTimestamp(token, data, options)
	result := map[string]any{
		"time":               securityTime(report.Time),
		"signer":             cmp.Or(report.Signer.CommonName, report.Signer.Subject),
		"policyOID":          report.PolicyOID,
		"serialNumber":       report.SerialNumber,
		"valid":              report.Valid,
		"bindingChecked":     report.BindingChecked,
		"bindingOK":          report.BindingOK,
		"signedValueChecked": report.SignedValueChecked,
		"signedValueOK":      report.SignedValueOK,
		"certTrustChecked":   report.CertTrustChecked,
		"certTrustOK":        report.CertTrustOK,
		"certTimeChecked":    report.CertTimeChecked,
		"certTimeOK":         report.CertTimeOK,
		"error":              report.Error,
	}
	if report.Nonce != nil {
		result["nonce"] = report.Nonce.String()
	}
	return result, nil
}

// verifySignatureRevocation 独立验证单张证书相对于直接颁发者的离线吊销证据
// 入参: args 证书DER、颁发者证书DER及可选吊销检查选项
// 返回: any 吊销检查报告, error 参数错误
func (e *businessEngine) verifySignatureRevocation(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("missing revocation verification arguments")
	}
	cert, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	issuer, err := e.bytesFromJS(args[1])
	if err != nil {
		return nil, err
	}
	var options ofdgo.SignatureRevocationOptions
	if len(args) > 2 && !isNilValue(args[2]) {
		options, _, err = e.signatureRevocationOptionsFromJS(args[2], nil, nil)
		if err != nil {
			return nil, err
		}
	}
	report := ofdgo.VerifySignatureRevocationContext(e.operationContext(), cert, issuer, options)
	return revocationInfo{
		Subject:    report.Certificate.Subject,
		Source:     report.Source,
		Status:     report.Status,
		Checked:    report.Checked,
		OK:         report.OK,
		ThisUpdate: securityTime(report.ThisUpdate),
		NextUpdate: securityTime(report.NextUpdate),
		RevokedAt:  securityTime(report.RevokedAt),
		Error:      report.Error,
	}, nil
}

// parseSignatureSeal 解析独立SES电子印章并返回印章元数据、图像字节与毫米尺寸
// 入参: args DER编码印章字节
// 返回: any 印章解析结果, error 读取或解析错误
func (e *businessEngine) parseSignatureSeal(args []platformValue) (any, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("missing seal data")
	}
	raw, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	parsed, err := ofdgo.ParseSignatureSeal(raw)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"info": map[string]any{
			"id":         parsed.Info.ID,
			"version":    parsed.Info.Version,
			"vendorId":   parsed.Info.VendorID,
			"type":       parsed.Info.Type,
			"name":       parsed.Info.Name,
			"createTime": securityTime(parsed.Info.CreateTime),
			"validStart": securityTime(parsed.Info.ValidStart),
			"validEnd":   securityTime(parsed.Info.ValidEnd),
		},
		"type":   parsed.Type,
		"data":   bytesToJS(parsed.Data),
		"width":  parsed.Width,
		"height": parsed.Height,
	}), nil
}

// ofdEntrySignatureProtected 探测当前文档的OFD.xml入口是否受任意数字签名保护
// 入参: _ 忽略参数
// 返回: any 受保护状态, error 会话或读取错误
func (e *businessEngine) ofdEntrySignatureProtected(_ []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if e.currentSession.ofdProtectedRead {
		return map[string]any{"protected": e.currentSession.ofdProtected}, nil
	}
	if !e.currentSession.hasSignatureCandidates() {
		e.currentSession.ofdProtected = false
		e.currentSession.ofdProtectedRead = true
		return map[string]any{"protected": false}, nil
	}
	protected, err := e.currentSession.Reader.OFDEntrySignatureProtected(e.operationContext())
	if err != nil {
		return nil, err
	}
	e.currentSession.ofdProtected = protected
	e.currentSession.ofdProtectedRead = true
	return map[string]any{"protected": protected}, nil
}

// pageInfos 按页码区间或显式索引列表分片查询页面真实尺寸与ID元数据
// 入参: args [start, count]区间参数或[indexes]索引数组
// 返回: any 页面元数据切片, error 参数或状态错误
func (e *businessEngine) pageInfos(args []platformValue) (any, error) {
	if e.currentSession == nil || e.currentSession.doc == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	total := len(e.currentSession.doc.Pages.Page)
	if total == 0 {
		return []pageInfo{}, nil
	}
	if len(args) == 0 {
		return []pageInfo{}, nil
	}
	var indexes []int
	if args[0].Type() == platformTypeObject {
		length := args[0].Length()
		indexes = make([]int, 0, length)
		for i := range length {
			idx := args[0].Index(i).Int()
			if idx >= 0 && idx < total {
				indexes = append(indexes, idx)
			}
		}
	} else if args[0].Type() == platformTypeNumber {
		start := max(0, args[0].Int())
		count := 64
		if len(args) > 1 && args[1].Type() == platformTypeNumber {
			count = args[1].Int()
		}
		if count <= 0 || start >= total {
			return []pageInfo{}, nil
		}
		start, end := clampSliceWindow(total, start, count)
		indexes = make([]int, end-start)
		for i := start; i < end; i++ {
			indexes[i-start] = i
		}
	} else {
		return nil, fmt.Errorf("invalid page info arguments")
	}
	if len(indexes) == 0 {
		return []pageInfo{}, nil
	}
	return e.currentSession.pageInfosAt(indexes), nil
}

// validateActionTargets 校验动作目标在当前编辑文档中的有效性，不修改文档或历史
// 入参: args 动作数组或JSON字符串及可选坐标保留开关
// 返回: any 校验结果, error 状态、参数或取消错误
func (e *businessEngine) validateActionTargets(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 || isNilValue(args[0]) {
		return nil, fmt.Errorf("missing actions")
	}
	rawJSON := ""
	if args[0].Type() == platformTypeString {
		rawJSON = args[0].String()
	} else {
		rawJSON = platformJSON(args[0])
	}
	var actions []ofdgo.Action
	if err := json.Unmarshal([]byte(rawJSON), &actions); err != nil {
		return nil, err
	}
	skipViewport := len(args) > 1 && optionalBool(args[1])
	if !skipViewport {
		for i := range actions {
			if actions[i].Goto != nil && actions[i].Goto.Dest != nil {
				*actions[i].Goto.Dest = e.pageDestFromViewport(*actions[i].Goto.Dest)
			}
		}
	}
	ctx := e.operationContext()
	if err := e.currentEditor.ValidateActionTargets(ctx, actions); err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return map[string]any{"valid": false, "error": err.Error()}, nil
	}
	return map[string]any{"valid": true}, nil
}

// externalImportOptionsFromJS 解析跨格式外部文档导入选项，返回敏感凭据清理闭包
// 入参: value 选项对象参数
// 返回: ofdgo.ExternalImportOptions 外部导入选项, func() 凭据清理函数, error 解析错误
func (e *businessEngine) externalImportOptionsFromJS(value platformValue) (ofdgo.ExternalImportOptions, func(), error) {
	opts := ofdgo.ExternalImportOptions{
		Compatibility: e.compatibility,
		Runtime:       e.runtime,
	}
	var password []byte
	cleanup := func() { clear(password) }
	if len(e.fontDirs) > 0 {
		opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontDirs(e.fontDirs...))
	}
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		if sources := e.currentSession.fontSources(); len(sources) > 0 {
			opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontFS(sources...))
		}
	}
	if isNilValue(value) || value.Type() != platformTypeObject {
		return opts, cleanup, nil
	}
	if v := value.Get("inputFormat"); v.Type() == platformTypeString {
		opts.InputFormat = strings.TrimSpace(v.String())
	}
	if v := value.Get("credentials"); !isNilValue(v) {
		credentials, err := e.credentialsFromJS(v)
		if err != nil {
			return opts, cleanup, err
		}
		password = credentials.Password
		opts.Credentials = &credentials
		opts.PasswordUTF8 = true
	}
	if v := value.Get("documentIndex"); v.Type() == platformTypeNumber {
		opts.DocumentIndex = v.Int()
	}
	if v := value.Get("strict"); v.Type() == platformTypeBoolean {
		opts.Strict = v.Bool()
	}
	if skip, hasSkip, skipErr := parseSkipHiddenSlidesFromJS(value); skipErr != nil {
		cleanup()
		return opts, func() {}, skipErr
	} else if hasSkip {
		opts.SkipHiddenSlides = skip
	}
	if ooxImport, hasImport, impErr := ooxImportFromJS(value); impErr != nil {
		cleanup()
		return opts, func() {}, impErr
	} else if hasImport {
		opts.OOXImport = ooxImport
	}
	if v := value.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
		opts.FallbackRasterDPI = v.Float()
	}
	if v := value.Get("compatibility"); !isNilValue(v) {
		compat, err := e.compatibilityFromJS(v)
		if err != nil {
			cleanup()
			return opts, func() {}, err
		}
		opts.Compatibility = compat
	}
	if v := value.Get("compression"); !isNilValue(v) {
		if err := e.compressionFromJS(v, &opts.Compression); err != nil {
			cleanup()
			return opts, func() {}, err
		}
	}
	if v := value.Get("backend"); v.Type() == platformTypeString {
		if name := strings.TrimSpace(v.String()); name != "" {
			backends, err := ofdgo.NewRenderBackends(name)
			if err != nil {
				cleanup()
				return opts, func() {}, err
			}
			opts.Backends = &backends
		}
	}
	opts.PageOptions.Outlines = optionalBool(value.Get("outlines"))
	opts.PageOptions.AllowDecrypted = optionalBool(value.Get("allowDecrypted"))
	opts.DocumentOptions.AllowDecrypted = optionalBool(value.Get("allowDecrypted"))
	return opts, cleanup, nil
}

// importPagesFromInput 自动识别外部OFD、PDF、XPS或OpenXPS输入并将指定页面直导入当前编辑器
// 入参: args 外部输入、页码范围或索引数组、插入位置、可选选项对象及进度回调
// 返回: any 文档信息及首个插入页, error 识别、转换或导入错误
func (e *businessEngine) importPagesFromInput(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 3 {
		return nil, fmt.Errorf("missing external page import arguments")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	pages, err := parseExternalImportIndexes(args[1])
	if err != nil {
		return nil, err
	}
	at := args[2].Int()
	var optArg, progressArg platformValue
	if len(args) > 3 {
		if args[3].Type() == platformTypeFunction {
			progressArg = args[3]
		} else {
			optArg = args[3]
			if len(args) > 4 && args[4].Type() == platformTypeFunction {
				progressArg = args[4]
			}
		}
	}
	options, cleanup, err := e.externalImportOptionsFromJS(optArg)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	ctx := e.operationContext()
	if progressArg.Type() == platformTypeFunction {
		operation, progress := e.newEditorOperationContext(progressArg)
		defer operation.cancel()
		ctx, options.PageOptions.OnProgress = operation, progress
	}
	var inserted []string
	err = e.runWithHeaderFooterRefresh(ctx, e.currentEditor, func() error {
		var opErr error
		inserted, opErr = e.currentEditor.ImportPagesFromInput(ctx, input, pages, at, options)
		return opErr
	})
	if err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	page := at
	if len(inserted) == 0 && page >= info.PageCount {
		page = max(0, info.PageCount-1)
	}
	return editorPageInfo{info, page}, err
}

// importDocumentsFromInput 自动识别外部OFD、PDF、XPS或OpenXPS输入并将指定文档直导入当前编辑器
// 入参: args 外部输入、文档范围或索引数组、插入位置、可选选项对象及进度回调
// 返回: any 文档信息及当前页, error 识别、转换或导入错误
func (e *businessEngine) importDocumentsFromInput(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 3 {
		return nil, fmt.Errorf("missing external document import arguments")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	documents, err := parseExternalImportIndexes(args[1])
	if err != nil {
		return nil, err
	}
	at := args[2].Int()
	var optArg, progressArg platformValue
	if len(args) > 3 {
		if args[3].Type() == platformTypeFunction {
			progressArg = args[3]
		} else {
			optArg = args[3]
			if len(args) > 4 && args[4].Type() == platformTypeFunction {
				progressArg = args[4]
			}
		}
	}
	options, cleanup, err := e.externalImportOptionsFromJS(optArg)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	ctx := e.operationContext()
	if progressArg.Type() == platformTypeFunction {
		operation, progress := e.newEditorOperationContext(progressArg)
		defer operation.cancel()
		ctx, options.DocumentOptions.OnProgress = operation, progress
	}
	if _, err := e.currentEditor.ImportDocumentsFromInput(ctx, input, documents, at, options); err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorPageInfo{info, 0}, err
}

// convertOptionsFromJS 以给定基线合并单文件或批次转换配置，返回敏感凭据清理函数
// 入参: base 基准转换配置, settings 配置对象
// 返回: ofdgo.ConvertOptions 转换配置, func() 凭据清理函数, error 参数错误
func (e *businessEngine) convertOptionsFromJS(base ofdgo.ConvertOptions, settings platformValue) (ofdgo.ConvertOptions, func(), error) {
	var password []byte
	var outputPassword []byte
	cleanup := func() {
		clear(password)
		clear(outputPassword)
	}
	keepSecrets := false
	defer func() {
		if !keepSecrets {
			cleanup()
		}
	}()
	opts := base
	opts.RendererOptions = slices.Clone(base.RendererOptions)
	opts.OOXImport = cloneWebUIOOXImportOptions(base.OOXImport)
	opts.OOXExport = cloneWebUIOOXExportOptions(base.OOXExport)
	opts.HTML = cloneWebUIHTMLOptions(base.HTML)
	if len(base.OutputPassword) > 0 {
		outputPassword = slices.Clone(base.OutputPassword)
		opts.OutputPassword = outputPassword
	}
	if isNilValue(settings) || settings.Type() != platformTypeObject {
		keepSecrets = true
		return opts, cleanup, nil
	}
	if v := optionalString(settings.Get("format")); v != "" {
		opts.OutputFormat = strings.ToLower(strings.TrimSpace(v))
	}
	if v := optionalString(settings.Get("inputFormat")); v != "" {
		opts.InputFormat = v
	}
	if v := settings.Get("pages"); v.Type() == platformTypeString {
		opts.PageRange = strings.TrimSpace(v.String())
	}
	if v := settings.Get("skipUnchanged"); v.Type() == platformTypeBoolean {
		opts.SkipUnchanged = v.Bool()
	}
	if v := settings.Get("dpi"); v.Type() == platformTypeNumber {
		opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithDPI(v.Float()))
	}
	if name := optionalString(settings.Get("backend")); name != "" {
		backends, err := ofdgo.NewRenderBackends(name)
		if err != nil {
			return opts, cleanup, err
		}
		opts.Backends = &backends
	}
	if v := settings.Get("compatibility"); !isNilValue(v) {
		compat, err := e.compatibilityFromJS(v)
		if err != nil {
			return opts, cleanup, err
		}
		opts.Compatibility = compat
	}
	if v := settings.Get("fontMode"); v.Type() == platformTypeNumber {
		mode := v.Int()
		if mode < 0 || mode > int(ofdgo.FontExternal) {
			return opts, cleanup, fmt.Errorf("invalid font mode")
		}
		opts.FontMode = ofdgo.FontMode(mode)
	}
	if v := settings.Get("compression"); !isNilValue(v) {
		if err := e.compressionFromJS(v, &opts.Compression); err != nil {
			return opts, cleanup, err
		}
	}
	if v := settings.Get("contentMode"); !isNilValue(v) {
		mode, err := contentModeFromJS(v)
		if err != nil {
			return opts, cleanup, err
		}
		opts.ContentMode = mode
		if mode != ofdgo.ContentModeVector {
			opts.FontMode = ofdgo.FontKeep
		}
	}
	if v := settings.Get("documentIndex"); v.Type() == platformTypeNumber {
		opts.DocumentIndex = v.Int()
	}
	if v := settings.Get("versionId"); v.Type() == platformTypeString {
		opts.VersionID = v.String()
	}
	if v := settings.Get("primaryVersion"); v.Type() == platformTypeBoolean {
		opts.PrimaryVersion = v.Bool()
	}
	if v := settings.Get("extractDocument"); v.Type() == platformTypeBoolean {
		opts.ExtractDocument = v.Bool()
	}
	if v := settings.Get("strict"); v.Type() == platformTypeBoolean {
		opts.Strict = v.Bool()
	}
	if skip, hasSkip, skipErr := parseSkipHiddenSlidesFromJS(settings); skipErr != nil {
		return opts, cleanup, skipErr
	} else if hasSkip {
		opts.SkipHiddenSlides = skip
	}
	if _, impErr := applyOOXImportFromJS(&opts.OOXImport, settings); impErr != nil {
		return opts, cleanup, impErr
	}
	if v := settings.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
		opts.FallbackRasterDPI = v.Float()
	}
	if hasOOX, err := applyOOXExportFromJS(&opts.OOXExport, settings); err != nil {
		return opts, cleanup, err
	} else if hasOOX {
		if opts.OOXExport.PreserveVectors == nil {
			v := true
			opts.OOXExport.PreserveVectors = &v
		}
		opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithOOXExport(opts.OOXExport))
	}
	if _, err := applyHTMLOptionsFromJS(&opts.HTML, settings); err != nil {
		return opts, cleanup, err
	}
	if v := settings.Get("credentials"); !isNilValue(v) {
		credentials, err := e.credentialsFromJS(v)
		if err != nil {
			return opts, cleanup, err
		}
		password = credentials.Password
		opts.Credentials = &credentials
		opts.PasswordUTF8 = true
	}
	if v := settings.Get("keepPassword"); v.Type() == platformTypeBoolean {
		opts.KeepPassword = v.Bool()
	}
	if v := settings.Get("outputPassword"); !isNilValue(v) {
		outPwd, err := e.passwordBytesFromJS(v)
		if err != nil {
			return opts, cleanup, err
		}
		clear(outputPassword)
		outputPassword = outPwd
		opts.OutputPassword = outputPassword
	}
	keepSecrets = true
	return opts, cleanup, nil
}

// convertBatch 并发执行多文件批量转换，支持单项覆盖选项、共享运行时与完成回调
// 入参: args 任务数组、公共选项、可选字体列表、完成回调、取消检查及按需字体读取回调
// 返回: any 批量转换结果列表, error 批次或取消错误
func (e *businessEngine) convertBatch(args []platformValue) (any, error) {
	if len(args) < 2 || isNilValue(args[0]) {
		return nil, fmt.Errorf("missing batch conversion arguments")
	}
	itemsArg := args[0]
	if !isArrayValue(itemsArg) {
		return nil, fmt.Errorf("invalid batch items")
	}
	settings := args[1]
	defaultOpts := ofdgo.ConvertOptions{
		Runtime:       e.runtime,
		OutputFormat:  "ofd",
		Pool:          e.conversionPool,
		SkipUnchanged: true,
		Compatibility: e.compatibility,
	}
	baseOpts, baseCleanup, err := e.convertOptionsFromJS(defaultOpts, settings)
	if err != nil {
		return nil, err
	}
	defer baseCleanup()
	var fontFS *ofdgo.FontFS
	if len(args) > 2 {
		fontFS, err = e.resolveBatchFonts(args[2])
		if err != nil {
			return nil, err
		}
	} else {
		fontFS = emptyBatchFontFS
	}
	var fontSources []fs.FS
	if fontFS != nil {
		fontSources = append(fontSources, fontFS)
	}
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		if names := settings.Get("fontNames"); isArrayValue(names) && names.Length() > 0 && len(args) > 5 && args[5].Type() == platformTypeFunction {
			fontSources = append(fontSources, ofdgo.NewLazyFontFS(e.stringsFromJS(names), func(name string) ([]byte, error) {
				return e.loadConversionFont(args[5], name)
			}))
		}
	}
	ctx := e.operationContext()
	if len(args) > 4 && args[4].Type() == platformTypeFunction {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	dirWriter := outputDirWriterFromContext(ctx)
	if dirWriter != nil && !isNilValue(settings) && settings.Type() == platformTypeObject && optionalBool(settings.Get("archive")) {
		dirWriter = nil
	}
	type batchItemOutput struct {
		format        ofdgo.OutputFormat
		baseName      string
		buf           bytes.Buffer
		plainBuf      bytes.Buffer
		lazyFile      *lazyDirFileWriter
		writtenName   string
		written       bool
		reencryptCert []byte
		reencBytes    int64
		reencErr      error
		pages         []any
		size          int64
	}
	count := itemsArg.Length()
	items := make([]ofdgo.BatchConvertItem, count)
	outputs := make([]*batchItemOutput, count)
	var cleanups []func()
	defer func() {
		for _, out := range outputs {
			if out != nil {
				if out.lazyFile != nil {
					_ = out.lazyFile.Abort()
				}
				clear(out.plainBuf.Bytes())
				out.plainBuf.Reset()
			}
		}
		for _, fn := range cleanups {
			fn()
		}
	}()
	for i := range count {
		entry := itemsArg.Index(i)
		if isNilValue(entry) || entry.Type() != platformTypeObject {
			return nil, fmt.Errorf("invalid batch item")
		}
		name := optionalString(entry.Get("name"))
		input, err := e.inputFromValue(entry.Get("input"))
		if err != nil {
			return nil, err
		}
		cleanups = append(cleanups, func() { _ = input.Close() })
		itemOpts := baseOpts
		itemOpts.RendererOptions = slices.Clone(baseOpts.RendererOptions)
		itemOpts.OOXImport = cloneWebUIOOXImportOptions(baseOpts.OOXImport)
		itemOpts.OOXExport = cloneWebUIOOXExportOptions(baseOpts.OOXExport)
		itemOptsVal := entry.Get("options")
		if !isNilValue(itemOptsVal) && itemOptsVal.Type() == platformTypeObject {
			parsed, clean, err := e.convertOptionsFromJS(itemOpts, itemOptsVal)
			if err != nil {
				return nil, err
			}
			cleanups = append(cleanups, clean)
			itemOpts = parsed
		}
		if fmtOverride := optionalString(entry.Get("format")); fmtOverride != "" {
			itemOpts.OutputFormat = strings.ToLower(strings.TrimSpace(fmtOverride))
		}
		if pagesVal := entry.Get("pages"); pagesVal.Type() == platformTypeString {
			itemOpts.PageRange = strings.TrimSpace(pagesVal.String())
		}
		fmtInfo, ok := lookupOutputFormat(itemOpts.OutputFormat)
		if !ok {
			return nil, fmt.Errorf("unsupported conversion format %q", itemOpts.OutputFormat)
		}
		itemOpts.OutputFormat = fmtInfo.Value
		baseName := strings.TrimSpace(strings.TrimSuffix(name, path.Ext(name)))
		if baseName == "" {
			baseName = fmt.Sprintf("document_%d", i+1)
		}
		out := &batchItemOutput{format: fmtInfo, baseName: baseName}
		outputs[i] = out
		reencryptCert, certDER, planErr := planOOXCertReencrypt(ctx, input, itemOpts, fmtInfo)
		if planErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out.reencErr = planErr
		}
		if reencryptCert {
			out.reencryptCert = certDER
			itemOpts.KeepPassword = false
			itemOpts.SkipUnchanged = false
		}
		item := ofdgo.BatchConvertItem{Name: name, Input: input, Options: &itemOpts}
		if fmtInfo.Paged {
			if dirWriter != nil {
				item.Options.PageOutput = func(pageIdx int, export func(io.Writer) error) error {
					pageName := fmt.Sprintf("%s_%06d.%s", out.baseName, pageIdx+1, fmtInfo.Extension)
					finalName, n, wErr := writeStreamToDir(dirWriter, pageName, export)
					if wErr != nil {
						return wErr
					}
					out.size += n
					out.written = true
					out.pages = append(out.pages, map[string]any{
						"name":    finalName,
						"mime":    fmtInfo.MIME,
						"size":    n,
						"written": true,
					})
					return nil
				}
			} else {
				item.Options.PageOutput = func(pageIdx int, export func(io.Writer) error) error {
					var pageBuf bytes.Buffer
					if err := export(&pageBuf); err != nil {
						return err
					}
					raw := pageBuf.Bytes()
					out.size += int64(len(raw))
					out.pages = append(out.pages, map[string]any{
						"name": fmt.Sprintf("%06d.%s", pageIdx+1, fmtInfo.Extension),
						"mime": fmtInfo.MIME,
						"file": bytesToJS(raw),
					})
					return nil
				}
			}
		} else if len(out.reencryptCert) > 0 {
			item.Writer = &out.plainBuf
		} else if dirWriter != nil {
			out.lazyFile = &lazyDirFileWriter{dir: dirWriter, relName: outputFileNameWithExt(out.baseName, fmtInfo.Extension)}
			item.Writer = out.lazyFile
		} else {
			item.Writer = &out.buf
		}
		items[i] = item
	}
	batchOpts := ofdgo.BatchConvertOptions{
		Runtime:  e.runtime,
		Pool:     e.conversionPool,
		FontDirs: slices.Clone(e.fontDirs),
		FontFS:   fontSources,
	}
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		if v := settings.Get("concurrency"); v.Type() == platformTypeNumber {
			batchOpts.Concurrency = v.Int()
		}
		if v := settings.Get("continueOnError"); v.Type() == platformTypeBoolean {
			batchOpts.ContinueOnError = v.Bool()
		}
	}
	completed := 0
	hasDoneCallback := len(args) > 3 && args[3].Type() == platformTypeFunction
	batchOpts.OnItemDone = func(res ofdgo.BatchConvertResult) error {
		out := outputs[res.Index]
		itemErr := res.Err
		if out != nil && out.reencErr != nil && (itemErr == nil || errors.Is(itemErr, ofdgo.ErrEncryptionPolicyRequired)) {
			itemErr = out.reencErr
		}
		if itemErr == nil && out != nil && len(out.reencryptCert) > 0 {
			if dirWriter != nil {
				targetName := outputFileNameWithExt(out.baseName, out.format.Extension)
				finalName, n, reencErr := writeStreamToDir(dirWriter, targetName, func(dst io.Writer) error {
					return reencryptOOXWithCert(ctx, out.format.Value, out.plainBuf.Bytes(), out.reencryptCert, dst)
				})
				clear(out.plainBuf.Bytes())
				out.plainBuf.Reset()
				if reencErr != nil {
					out.reencErr = reencErr
					itemErr = reencErr
				} else {
					out.reencBytes = n
					out.writtenName = finalName
					out.written = true
					out.size = n
				}
			} else {
				reencErr := reencryptOOXWithCert(ctx, out.format.Value, out.plainBuf.Bytes(), out.reencryptCert, &out.buf)
				clear(out.plainBuf.Bytes())
				out.plainBuf.Reset()
				if reencErr != nil {
					out.reencErr = reencErr
					itemErr = reencErr
				} else {
					out.reencBytes = int64(out.buf.Len())
				}
			}
		} else if out != nil && out.plainBuf.Len() > 0 {
			clear(out.plainBuf.Bytes())
			out.plainBuf.Reset()
		}
		if out != nil && out.lazyFile != nil {
			if itemErr != nil || (res.Report.Unchanged && res.Report.Bytes == 0) {
				_ = out.lazyFile.Abort()
			} else if closeErr := out.lazyFile.Close(); closeErr != nil {
				out.reencErr = closeErr
				itemErr = closeErr
			} else if out.lazyFile.finalName != "" {
				out.writtenName = out.lazyFile.finalName
				out.size = out.lazyFile.size
				out.written = true
			}
		}
		completed++
		if hasDoneCallback {
			errText := ""
			if itemErr != nil {
				errText = itemErr.Error()
			}
			if cbErr := awaitExport(ctx, args[3], completed, count, res.Index, res.Name, errText); cbErr != nil {
				return cbErr
			}
		}
		if out != nil && out.reencErr != nil && !batchOpts.ContinueOnError {
			return out.reencErr
		}
		return nil
	}
	results, batchErr := ofdgo.ConvertBatch(ctx, items, batchOpts)
	if batchErr != nil {
		return nil, batchErr
	}
	payload := make([]any, len(results))
	for i, res := range results {
		out := outputs[i]
		if out != nil && out.reencErr != nil && (res.Err == nil || errors.Is(res.Err, ofdgo.ErrEncryptionPolicyRequired)) {
			res.Err = out.reencErr
		}
		if res.Err == nil && out != nil && len(out.reencryptCert) > 0 {
			res.Report.Bytes = out.reencBytes
			res.Report.Unchanged = false
		}
		reportData, err := json.Marshal(res.Report)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{
			"index":  res.Index,
			"name":   res.Name,
			"report": platformParseJSON(reportData),
		}
		if res.Err != nil {
			failure := failureResult(res.Err)
			entry["error"] = failure.Error
			if failure.Code != "" {
				entry["code"] = failure.Code
			}
		} else {
			entry["mime"] = out.format.MIME
			if out.format.Paged {
				files := out.pages
				if files == nil {
					files = []any{}
				}
				entry["files"] = files
				entry["size"] = out.size
				if dirWriter != nil && out.written {
					entry["written"] = true
				}
			} else if dirWriter != nil {
				if out.written {
					entry["name"] = out.writtenName
					entry["written"] = true
					entry["size"] = out.size
					entry["files"] = []any{map[string]any{"name": out.writtenName, "size": out.size, "written": true}}
				} else {
					entry["size"] = int64(0)
				}
			} else if !(res.Report.Unchanged && res.Report.Bytes == 0) {
				raw := out.buf.Bytes()
				entry["blob"] = bytesToJS(raw)
				entry["size"] = int64(len(raw))
			} else {
				entry["size"] = int64(0)
			}
		}
		payload[i] = entry
	}
	resMap := map[string]any{"results": payload}
	if dirWriter != nil {
		resMap["streamedToDisk"] = true
	}
	return successResult(resMap), nil
}

// setEncryption 设置当前文档的保存策略，不修改页面或撤销历史
// 入参: args 加密选项，null选择明文保存
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) setEncryption(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 1 {
		return nil, fmt.Errorf("missing encryption arguments")
	}
	options, err := e.encryptionOptionsFromJS(args[0])
	if err != nil {
		return nil, err
	}
	if options != nil {
		defer clear(options.Password)
	}
	if e.currentEditor == nil {
		if _, err := e.editDocument(nil); err != nil {
			return nil, err
		}
	} else if err := e.syncEditorTarget(e.operationContext()); err != nil {
		return nil, err
	}
	if err := e.currentEditor.SetEncryption(options); err != nil {
		return nil, err
	}
	e.editorEncryptionSet = true
	if options != nil && len(options.Password) > 0 {
		e.setEditorPassword(options.Password)
	} else {
		e.setEditorPassword(nil)
	}
	if e.currentSession != nil {
		e.currentSession.editorEncryptionSet = true
		e.currentSession.bumpEditRevision()
		if e.currentSession.xlsxPagedPrint != nil {
			_ = e.currentSession.xlsxPagedPrint.reset()
		}
	}
	return e.editorSummary(), nil
}

// encryptionOptionsFromJS 读取加密选项并校验接收者证书
// 入参: value 加密选项，null选择明文保存
// 返回: *ofdgo.EncryptionOptions 加密选项, error 错误信息
func (e *businessEngine) encryptionOptionsFromJS(value platformValue) (*ofdgo.EncryptionOptions, error) {
	if isNilValue(value) {
		return nil, nil
	}
	if value.Type() != platformTypeObject {
		return nil, ofdgo.ErrEncryptionPolicyRequired
	}
	var password []byte
	if field := value.Get("password"); !isNilValue(field) {
		var err error
		password, err = e.bytesFromJS(field)
		if err != nil {
			return nil, err
		}
	}
	options := &ofdgo.EncryptionOptions{Password: password, Compatibility: e.compatibility}
	success := false
	defer func() {
		if !success {
			clear(password)
		}
	}()
	options.UserName = optionalString(value.Get("userName"))
	options.UserType = optionalString(value.Get("userType"))
	if recipients := value.Get("recipients"); !isNilValue(recipients) {
		for i := 0; i < recipients.Length(); i++ {
			item := recipients.Index(i)
			data, err := e.bytesFromJS(item.Get("certificate"))
			if err != nil {
				return nil, err
			}
			certificate, err := ofdgo.ParseEncryptionCertificate(data)
			if err != nil {
				return nil, fmt.Errorf("接收者证书无效或不支持SM2加密")
			}
			options.Recipients = append(options.Recipients, ofdgo.EncryptionRecipient{UserName: optionalString(item.Get("userName")), UserType: optionalString(item.Get("userType")), Certificate: certificate})
		}
	}
	if len(password) == 0 && len(options.Recipients) == 0 {
		return nil, ofdgo.ErrEncryptionPolicyRequired
	}
	success = true
	return options, nil
}

// previewSignatureSeal 渲染独立印章预览并读取所选页面区域，不接触私钥或修改文档
// 入参: args 印章数据和页码范围
// 返回: any 印章图像、声明尺寸和页面区域, error 错误信息
func (e *businessEngine) previewSignatureSeal(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) < 2 {
		return nil, fmt.Errorf("missing seal preview arguments")
	}
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	seal, err := ofdgo.ParseSignatureSeal(data)
	if err != nil {
		return nil, err
	}
	indices, err := ofdgo.ParsePageRange(args[1].String(), len(e.currentSession.doc.Pages.Page))
	if err != nil {
		return nil, err
	}
	pages := make([]map[string]any, 0, len(indices))
	for _, index := range indices {
		box, err := e.currentSession.pageBox(index, nil)
		if err != nil {
			return nil, err
		}
		pages = append(pages, map[string]any{"index": index, "width": box.W, "height": box.H})
	}
	rendererOpts := []ofdgo.RendererOption{
		ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()),
		ofdgo.WithRenderCompatibility(e.currentSession.Renderer.Compatibility()),
	}
	if e.currentSession.fontFS != nil {
		rendererOpts = append(rendererOpts, ofdgo.WithFontFS(e.currentSession.fontFS))
	}
	var svg bytes.Buffer
	if err := ofdgo.RenderStampToSVG(e.operationContext(), ofdgo.Stamp{Box: ofdgo.Box{W: seal.Width, H: seal.Height}, Type: seal.Type, Data: seal.Data}, &svg, rendererOpts...); err != nil {
		return nil, err
	}
	return map[string]any{"svg": svg.String(), "width": seal.Width, "height": seal.Height, "pages": pages}, nil
}

// signatureStampsFromJS 复用库层坐标校验生成页面或骑缝印章位置
// 入参: input 页面和毫米坐标参数
// 返回: []ofdgo.SignatureStamp 印章位置, error 校验错误
func (e *businessEngine) signatureStampsFromJS(input platformValue) ([]ofdgo.SignatureStamp, error) {
	count, err := e.currentSession.Reader.PageCount()
	if err != nil {
		return nil, err
	}
	indices, err := ofdgo.ParsePageRange(input.Get("pages").String(), count)
	if err != nil {
		return nil, err
	}
	box := ofdgo.Box{X: input.Get("x").Float(), Y: input.Get("y").Float(), W: input.Get("width").Float(), H: input.Get("height").Float()}
	switch input.Get("placement").String() {
	case "normal":
		stamps := make([]ofdgo.SignatureStamp, 0, len(indices))
		for _, index := range indices {
			pageBox, err := e.currentSession.pageBox(index, nil)
			if err != nil {
				return nil, err
			}
			pageStamps, err := e.currentSession.Reader.SignaturePageStamps([]int{index}, ofdgo.Box{X: pageBox.X + box.X, Y: pageBox.Y + box.Y, W: box.W, H: box.H})
			if err != nil {
				return nil, err
			}
			stamps = append(stamps, pageStamps...)
		}
		return stamps, nil
	case "seam":
		return e.currentSession.signatureSeamStamps(indices, box)
	default:
		return nil, fmt.Errorf("invalid stamp placement")
	}
}

// signaturePlacement 校验预览确认的印章范围，不生成签名
// 入参: args 页面和毫米坐标参数
// 返回: any 校验结果, error 错误信息
func (e *businessEngine) signaturePlacement(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("missing stamp placement arguments")
	}
	_, err := e.signatureStampsFromJS(args[0])
	return successResult(nil), err
}

// saveSigned 调用库层最终包签署并在回验成功后交付浏览器
// 入参: args 本机证书私钥、信任根、印章位置、写出回调及进度回调
// 返回: any 保存结果, error 错误信息
func (e *businessEngine) saveSigned(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) < 3 {
		return nil, fmt.Errorf("missing signature arguments")
	}
	input := args[0]
	key, err := e.bytesFromJS(input.Get("key"))
	if err != nil {
		return nil, err
	}
	defer clear(key)
	certificate, err := e.bytesFromJS(input.Get("certificate"))
	if err != nil {
		return nil, err
	}
	var password []byte
	if field := input.Get("keyPassword"); !isNilValue(field) {
		password, err = e.bytesFromJS(field)
		if err != nil {
			return nil, err
		}
		defer clear(password)
	}
	signer, certificate, err := ofdgo.ParseSignatureIdentity(certificate, key, password)
	if err != nil {
		return nil, signatureIdentityError(err)
	}
	roots, err := e.securityFilesFromJS(input.Get("roots"))
	if err != nil {
		return nil, err
	}
	intermediates, err := e.securityFilesFromJS(input.Get("intermediates"))
	if err != nil {
		return nil, err
	}
	prepareAllDocuments := e.currentSession.Reader.DocumentCount() > 1
	if field := input.Get("prepareAllDocuments"); field.Type() == platformTypeBoolean {
		prepareAllDocuments = field.Bool()
	}
	options := ofdgo.SignatureWriteOptions{Signer: signer, Certificate: certificate, TrustRoots: roots,
		Intermediates: intermediates, Lock: optionalBool(input.Get("lock")), PrepareAllDocuments: prepareAllDocuments}
	if provider := input.Get("provider"); provider.Type() == platformTypeObject && !isNilValue(provider) {
		options.Provider = ofdgo.SignatureProvider{
			ProviderName: cmp.Or(optionalString(provider.Get("name")), optionalString(provider.Get("providerName"))),
			Version:      optionalString(provider.Get("version")),
			Company:      optionalString(provider.Get("company")),
		}
	}
	if rawTime := strings.TrimSpace(optionalString(input.Get("signTime"))); rawTime != "" {
		parsed, parseErr := time.Parse(time.RFC3339Nano, rawTime)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid signTime %q", rawTime)
		}
		options.Time = parsed
	}
	if existingCerts, certErr := e.certFilesFromJS(input.Get("existingCerts")); certErr != nil {
		return nil, certErr
	} else if len(existingCerts) > 0 {
		options.ExistingVerifyOptions = append(options.ExistingVerifyOptions, ofdgo.WithSignatureCerts(existingCerts...))
	}
	if existingVerify := input.Get("existingVerify"); !isNilValue(existingVerify) && existingVerify.Type() == platformTypeObject {
		verifyOpts, _, verifyErr := e.signatureVerifyOptionsFromJS(existingVerify)
		if verifyErr != nil {
			return nil, verifyErr
		}
		options.ExistingVerifyOptions = append(options.ExistingVerifyOptions, verifyOpts...)
	}
	if compression := input.Get("compression"); !isNilValue(compression) {
		if err := e.compressionFromJS(compression, &options.Compression); err != nil {
			return nil, err
		}
	}
	plainOutput := false
	if mode := input.Get("encryptionMode"); !isNilValue(mode) {
		plainOutput = mode.String() == "none"
	}
	if encryption := input.Get("encryption"); !isNilValue(encryption) {
		encOptions, err := e.encryptionOptionsFromJS(encryption)
		if err != nil {
			return nil, err
		}
		if encOptions != nil {
			defer clear(encOptions.Password)
		}
		options.Encryption = encOptions
	}
	switch input.Get("mode").String() {
	case "append":
		options.Mode = ofdgo.SignatureAppend
	case "replace":
		options.Mode = ofdgo.SignatureReplace
	default:
		return nil, fmt.Errorf("invalid signature mode")
	}
	if seal := input.Get("seal"); !isNilValue(seal) {
		options.Seal, err = e.bytesFromJS(seal)
		if err != nil {
			return nil, err
		}
		options.Stamps, err = e.signatureStampsFromJS(input)
		if err != nil {
			return nil, err
		}
	}
	progress := e.editorOperationProgress(args[2])
	if err := progress("sign", 0, 1); err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	writer := bufio.NewWriterSize(exportWriter{write: args[1], ctx: ctx}, 1<<20)
	if plainOutput {
		var editor *ofdgo.Editor
		if e.currentEditor != nil {
			editor, err = e.currentEditor.Snapshot(ctx)
			if err == nil {
				_, err = e.alignEditorTarget(ctx, editor)
			}
		} else {
			editor, err = e.currentSession.Reader.EditorContext(ctx)
		}
		if editor != nil {
			defer func() { _ = editor.Close() }()
		}
		if err != nil {
			return nil, err
		}
		if err := editor.SetEncryption(nil); err != nil {
			return nil, err
		}
		editor.OnWriteProgress = progress
		defer func() { editor.OnWriteProgress = nil }()
		_, err = editor.SignToContext(ctx, writer, options)
	} else if e.currentEditor != nil {
		editor := e.currentEditor
		var mismatch bool
		mismatch, err = e.editorTargetMismatch()
		if err == nil && mismatch {
			var snapshot *ofdgo.Editor
			snapshot, err = e.currentEditor.Snapshot(ctx)
			if snapshot != nil {
				defer func() { _ = snapshot.Close() }()
			}
			if err == nil {
				_, err = e.alignEditorTarget(ctx, snapshot)
				editor = snapshot
			}
		}
		if err == nil {
			editor.OnWriteProgress = progress
			defer func() { editor.OnWriteProgress = nil }()
			_, err = editor.SignToContext(ctx, writer, options)
		}
	} else {
		options.OnProgress = progress
		_, err = e.currentSession.Reader.SignToContext(ctx, writer, options)
	}
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	if err := progress("sign", 1, 1); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD"}), nil
}

// prepareSave 创建独立保存快照，后续写出不占用当前编辑文档
// 入参: args 取消检查回调
// 返回: any 快照修订, error 准备错误
func (e *businessEngine) prepareSave(args []platformValue) (any, error) {
	e.closeSaveSnapshot()
	ctx := e.operationContext()
	if len(args) > 0 {
		operation := e.newOutputContext(args[0])
		defer operation.cancel()
		ctx = operation
	}
	editor := e.currentEditor
	if editor == nil {
		if e.currentSession == nil {
			return nil, fmt.Errorf("ofd document is not opened")
		}
		var err error
		editor, err = e.currentSession.Reader.EditorContext(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = editor.Close() }()
		e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
	}
	snapshot, err := editor.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := e.alignEditorTarget(ctx, snapshot); err != nil {
		_ = snapshot.Close()
		return nil, err
	}
	e.setSaveSnapshot(snapshot)
	return successResult(map[string]any{"revision": editor.Revision()}), nil
}

// savePrepared 写出并释放已准备的快照，不修改当前编辑状态
// 入参: args 写出回调、进度回调及输出配置
// 返回: any 保存结果, error 保存错误
func (e *businessEngine) savePrepared(args []platformValue) (any, error) {
	snapshot, sourceCert, sourcePwd, renderCfg := e.takeSaveSnapshotWithMeta()
	if snapshot == nil {
		clear(sourcePwd)
		return nil, fmt.Errorf("save snapshot is not prepared")
	}
	defer clear(sourcePwd)
	defer func() { _ = snapshot.Close() }()
	if sourceCert {
		e.saveSnapshotSourceCert = true
		defer func() { e.saveSnapshotSourceCert = false }()
	}
	if len(sourcePwd) > 0 {
		e.saveSnapshotKeepPwd = sourcePwd
		defer func() { e.saveSnapshotKeepPwd = nil }()
	}
	if renderCfg.hasConfig {
		prevRender := e.saveSnapshotRender
		e.saveSnapshotRender = renderCfg
		defer func() { e.saveSnapshotRender = prevRender }()
	}
	return e.saveEditorWithOptions(snapshot, args)
}

// saveEditorWithOptions 统一分派编辑器保存，按选项中contentMode决定走纯图光栅重封还是矢量直出
// 入参: editor 目标编辑器, args 写出回调、进度回调、页码、保存选项及取消检查
// 返回: any 保存结果, error 保存错误
func (e *businessEngine) saveEditorWithOptions(editor *ofdgo.Editor, args []platformValue) (any, error) {
	if len(args) > 3 && !isNilValue(args[3]) && args[3].Type() == platformTypeObject {
		if v := args[3].Get("contentMode"); !isNilValue(v) {
			mode, modeErr := contentModeFromJS(v)
			if modeErr != nil {
				return nil, modeErr
			}
			if mode != ofdgo.ContentModeVector {
				var comp ofdgo.CompressionOptions
				compArg := args[3]
				if nested := args[3].Get("compression"); !isNilValue(nested) {
					compArg = nested
				}
				if err := e.compressionFromJS(compArg, &comp); err != nil {
					return nil, err
				}
				saveOpts := exportOptions{contentMode: mode}
				if dv := args[3].Get("dpi"); dv.Type() == platformTypeNumber {
					f := dv.Float()
					if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
						return nil, fmt.Errorf("invalid dpi %v", f)
					}
					saveOpts.dpi = f
				}
				return e.saveRasterOFD(editor, args, comp, saveOpts)
			}
		}
	}
	return e.saveEditor(editor, args)
}

// discardSave 释放尚未写出的保存快照
// 入参: args 空参数
// 返回: any 操作结果, error 错误信息
func (e *businessEngine) discardSave(args []platformValue) (any, error) {
	e.closeSaveSnapshot()
	return successResult(nil), nil
}

// savePasswordFromJS 从保存选项对象解析可选输出加密口令与沿用原密码开关
// 入参: value 保存选项对象
// 返回: []byte 显式输出口令, bool 是否沿用原密码, bool 是否显式指定keepPassword, error 参数错误
func (e *businessEngine) savePasswordFromJS(value platformValue) ([]byte, bool, bool, error) {
	if isNilValue(value) || value.Type() != platformTypeObject {
		return nil, false, false, nil
	}
	keepPassword := false
	hasKeepPassword := false
	if v := value.Get("keepPassword"); v.Type() == platformTypeBoolean {
		keepPassword = v.Bool()
		hasKeepPassword = true
	}
	var outPwd []byte
	if v := value.Get("outputPassword"); !isNilValue(v) {
		parsed, err := e.passwordBytesFromJS(v)
		if err != nil {
			return nil, false, false, err
		}
		outPwd = parsed
	}
	return outPwd, keepPassword, hasKeepPassword, nil
}

// saveDocument 分块写出当前编辑文档或指定页面，未编辑的外部源文档支持流式有损压缩、Office导入选项重导与加密输出
// 入参: args 数据写出回调、可选准备进度回调、可选页面索引、可选保存选项及取消检查
// 返回: any 保存结果, error 错误信息
func (e *businessEngine) saveDocument(args []platformValue) (any, error) {
	if e.currentSession == nil && e.currentEditor == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var options ofdgo.WriteOptions
	var saveOpts exportOptions
	if len(args) > 3 && !isNilValue(args[3]) {
		compArg := args[3]
		if nested := args[3].Get("compression"); !isNilValue(nested) {
			compArg = nested
		}
		if err := e.compressionFromJS(compArg, &options.Compression); err != nil {
			return nil, err
		}
		outPwd, keepPassword, hasKeepPassword, pwdErr := e.savePasswordFromJS(args[3])
		if pwdErr != nil {
			return nil, pwdErr
		}
		saveOpts.outputPassword = outPwd
		saveOpts.keepPassword = keepPassword
		saveOpts.hasKeepPassword = hasKeepPassword
		defer clear(saveOpts.outputPassword)
		skipHidden, hasSkip, skipErr := parseSkipHiddenSlidesFromJS(args[3])
		if skipErr != nil {
			return nil, skipErr
		}
		saveOpts.skipHiddenSlides = skipHidden
		saveOpts.hasSkipHiddenSlides = hasSkip
		if e.currentSession != nil {
			saveOpts.ooxImport = cloneWebUIOOXImportOptions(e.currentSession.sourceOOXImport)
		}
		hasImport, impErr := applyOOXImportFromJS(&saveOpts.ooxImport, args[3])
		if impErr != nil {
			return nil, impErr
		}
		saveOpts.hasOOXImport = hasImport
		if v := args[3].Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				return nil, fmt.Errorf("invalid fallbackRasterDPI %v", f)
			}
			saveOpts.fallbackRasterDPI = f
		}
		if v := args[3].Get("contentMode"); !isNilValue(v) {
			mode, modeErr := contentModeFromJS(v)
			if modeErr != nil {
				return nil, modeErr
			}
			saveOpts.contentMode = mode
		}
		if v := args[3].Get("dpi"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				return nil, fmt.Errorf("invalid dpi %v", f)
			}
			saveOpts.dpi = f
		}
	}
	if len(e.sourcePassword) > 0 {
		saveOpts.sourcePassword = slices.Clone(e.sourcePassword)
		defer clear(saveOpts.sourcePassword)
	}
	saveOpts.sourceDecrypter = e.sourceDecrypter
	ofdEncrypted := e.currentSession != nil && e.currentSession.Reader.Encryption().Encrypted
	if e.currentEditor != nil {
		ofdEncrypted = e.currentEditor.Encryption().Encrypted
	}
	sourceCertOnly := e.saveSnapshotSourceCert || (e.currentSession != nil && e.currentSession.sourceEncryptedCert && !e.editorEncryptionSet && !e.currentSession.editorEncryptionSet)
	keepPwd := e.saveSnapshotKeepPwd
	if len(keepPwd) == 0 {
		keepPwd = e.effectiveKeepPassword()
	}
	if len(saveOpts.outputPassword) == 0 && saveOpts.keepPassword && !ofdEncrypted && len(keepPwd) == 0 && sourceCertOnly {
		return nil, fmt.Errorf("另存为OFD时无法保留Office证书加密")
	}
	if e.currentEditor == nil {
		if e.currentSession == nil {
			return nil, fmt.Errorf("文档尚未打开")
		}
		sourceInput := e.currentSession.sourceInput
		sourceFormat := e.currentSession.sourceFormat
		if e.source != nil {
			sourceInput = e.source.input
			sourceFormat = e.source.format
		}
		if sourceFormat != ofdgo.FormatDOCX && saveOpts.hasOOXImport && (strings.TrimSpace(saveOpts.ooxImport.RevisionMode) != "" || saveOpts.ooxImport.ShowComments != nil) {
			return nil, fmt.Errorf("DOCX导入选项仅适用于未编辑的DOCX源文档")
		}
		if sourceFormat != ofdgo.FormatPPTX && ((saveOpts.hasSkipHiddenSlides && saveOpts.skipHiddenSlides) || (saveOpts.hasOOXImport && saveOpts.ooxImport.IncludeNotesSlides)) {
			return nil, fmt.Errorf("PPTX导入选项仅适用于未编辑的PPTX源文档")
		}
		if sourceFormat != ofdgo.FormatXLSX && saveOpts.hasOOXImport && (saveOpts.ooxImport.ExcelFitToWidth > 0 || saveOpts.ooxImport.ExcelAutoLandscape || saveOpts.ooxImport.ExcelShowGridLines != nil || saveOpts.ooxImport.ExcelEvaluateAutoFilter || saveOpts.ooxImport.ExcelEvaluateFormulasOnOpen || saveOpts.ooxImport.ExcelSheetLayout != ofdgo.OOXSheetLayoutAuto || len(saveOpts.ooxImport.SheetFilter) > 0) {
			return nil, fmt.Errorf("XLSX导入选项仅适用于未编辑的XLSX源文档")
		}
		importChanged := e.currentSession.ooxImportOptionsChanged(saveOpts)
		if importChanged {
			if sourceInput == nil || !isOOXFormat(sourceFormat) {
				return nil, fmt.Errorf("缺少原始Office源文档，无法应用变更后的Office导入选项")
			}
			return e.saveSourceCompressed(sourceInput, sourceFormat, args, options.Compression, saveOpts)
		}
		if saveOpts.contentMode != ofdgo.ContentModeVector {
			if e.source != nil && sourceInput != nil && sourceFormat != "" {
				return e.saveSourceCompressed(sourceInput, sourceFormat, args, options.Compression, saveOpts)
			}
			if e.source != nil {
				return nil, ofdgo.ErrIncompleteDocument
			}
			return e.saveRasterOFD(nil, args, options.Compression, saveOpts)
		}
		hasIndices := len(args) > 2 && !isNilValue(args[2])
		if !hasIndices && options.Compression.Mode == ofdgo.CompressionLossy && !e.currentSession.Reader.Encryption().Encrypted && len(e.sourcePassword) == 0 {
			if sourceInput != nil && sourceFormat != "" {
				return e.saveSourceCompressed(sourceInput, sourceFormat, args, options.Compression, saveOpts)
			}
		}
		if e.source != nil {
			return nil, ofdgo.ErrIncompleteDocument
		}
		editor, err := e.currentSession.Reader.EditorContext(e.operationContext())
		if err != nil {
			return nil, err
		}
		defer func() { _ = editor.Close() }()
		e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
		return e.saveEditor(editor, args)
	}
	if saveOpts.hasSkipHiddenSlides || saveOpts.hasOOXImport || (e.currentSession != nil && e.currentSession.ooxImportOptionsChanged(saveOpts)) {
		return nil, fmt.Errorf("编辑模式下无法应用Office导入选项")
	}
	editor := e.currentEditor
	mismatch, err := e.editorTargetMismatch()
	if err != nil {
		return nil, err
	}
	if mismatch {
		ctx := e.operationContext()
		if len(args) > 4 {
			operation := e.newOutputContext(args[4])
			defer operation.cancel()
			ctx = operation
		}
		snapshot, err := editor.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = snapshot.Close() }()
		if _, err := e.alignEditorTarget(ctx, snapshot); err != nil {
			return nil, err
		}
		editor = snapshot
	}
	if saveOpts.contentMode != ofdgo.ContentModeVector {
		return e.saveRasterOFD(editor, args, options.Compression, saveOpts)
	}
	return e.saveEditor(editor, args)
}

// saveRasterOFD 将当前阅读会话或编辑器内容按纯图、灰度或黑白模式逐页光栅化重封为OFD并写出
// 入参: editor 编辑态文档编辑器（阅读态为nil）, args 写出回调、进度回调、可选页码、保存选项与取消检查, compression 压缩配置, saveOpts 扩展内容形态与加密选项
// 返回: any 保存结果, error 光栅化或写出错误
func (e *businessEngine) saveRasterOFD(editor *ofdgo.Editor, args []platformValue, compression ofdgo.CompressionOptions, saveOpts exportOptions) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("missing output callback")
	}
	ctx := e.operationContext()
	if len(args) > 4 {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	var outPwd []byte
	var keepPassword bool
	var hasKeepPassword bool
	if len(args) > 3 && !isNilValue(args[3]) {
		var err error
		outPwd, keepPassword, hasKeepPassword, err = e.savePasswordFromJS(args[3])
		if err != nil {
			return nil, err
		}
		defer clear(outPwd)
	}
	sourceCertOnly := e.saveSnapshotSourceCert || (e.currentSession != nil && e.currentSession.sourceEncryptedCert && !e.editorEncryptionSet && !e.currentSession.editorEncryptionSet)
	keepPwd := e.saveSnapshotKeepPwd
	if len(keepPwd) == 0 {
		keepPwd = e.effectiveKeepPassword()
	}
	var ofdEnc ofdgo.EncryptionInfo
	if editor != nil {
		ofdEnc = editor.Encryption()
	} else if e.currentSession != nil && e.currentSession.Reader != nil {
		ofdEnc = e.currentSession.Reader.Encryption()
	}
	if ofdEnc.Encrypted && len(outPwd) == 0 && (!hasKeepPassword || keepPassword) {
		if len(keepPwd) > 0 {
			outPwd = slices.Clone(keepPwd)
			defer clear(outPwd)
		} else {
			methods := ofdEnc.Methods
			if len(methods) == 0 && ofdEnc.Method != "" {
				methods = []string{ofdEnc.Method}
			}
			if len(methods) > 0 && !slices.Contains(methods, "1.1.1") {
				return nil, fmt.Errorf("纯图模式保存OFD时无法保留证书加密")
			}
			return nil, fmt.Errorf("缺少口令，纯图模式保存OFD时无法保留加密")
		}
	} else if !ofdEnc.Encrypted && len(outPwd) == 0 && keepPassword {
		if len(keepPwd) == 0 && sourceCertOnly {
			return nil, fmt.Errorf("另存为OFD时无法保留Office证书加密")
		}
		if len(keepPwd) > 0 {
			outPwd = slices.Clone(keepPwd)
			defer clear(outPwd)
		}
	}
	var reader *ofdgo.Reader
	var closeReader bool
	if editor != nil {
		var err error
		reader, err = editor.Reader(ctx)
		if err != nil {
			return nil, err
		}
		closeReader = true
	} else if e.currentSession != nil && e.currentSession.Reader != nil {
		reader = e.currentSession.Reader
	} else {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if closeReader {
		defer reader.Close()
	}
	var rendererOpts []ofdgo.RendererOption
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		dirs, sources := e.currentSession.Renderer.FontSources()
		if len(dirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
		}
		rendererOpts = append(rendererOpts,
			ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()),
			ofdgo.WithRenderCompatibility(e.currentSession.Renderer.Compatibility()),
			ofdgo.WithAnnotations(e.currentSession.Renderer.RenderAnnotations()),
		)
	} else if e.saveSnapshotRender.hasConfig {
		if len(e.saveSnapshotRender.fontDirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(e.saveSnapshotRender.fontDirs...))
		}
		if len(e.saveSnapshotRender.fontFS) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(e.saveSnapshotRender.fontFS...))
		}
		rendererOpts = append(rendererOpts,
			ofdgo.WithRenderBackends(e.saveSnapshotRender.backends),
			ofdgo.WithRenderCompatibility(e.saveSnapshotRender.compatibility),
			ofdgo.WithAnnotations(e.saveSnapshotRender.renderAnnotations),
		)
	} else {
		rendererOpts = append(rendererOpts, ofdgo.WithRenderCompatibility(e.compatibility))
	}
	dpi := saveOpts.dpi
	if dpi <= 0 {
		dpi = 300
	}
	rendererOpts = append(rendererOpts, ofdgo.WithDPI(dpi))
	renderer := ofdgo.NewRenderer(reader, rendererOpts...)
	defer renderer.Close()
	renderer.SetCompression(compression)
	renderer.SetContentMode(saveOpts.contentMode)
	if len(outPwd) > 0 {
		renderer.SetOutputPassword(outPwd)
		defer renderer.SetOutputPassword(nil)
	}
	if len(args) > 1 {
		report := e.editorOperationProgress(args[1])
		renderer.OnExportProgress = func(completed, total int) error {
			return report("export", completed, total)
		}
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[0], ctx: ctx}, 1<<20)
	var err error
	if len(args) > 2 && !isNilValue(args[2]) {
		err = renderer.RenderToMultiPageOFDContext(ctx, writer, e.indexesFromJS(args[2])...)
	} else {
		err = renderer.RenderToMultiPageOFDContext(ctx, writer)
	}
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD", "encrypted": len(outPwd) > 0}), nil
}

// saveSourceCompressed 将未编辑外部源文档按压缩与Office导入选项流式转为OFD，支持选页重算与显式加密口令
// 入参: input 源文档输入, format 源文档格式, args 写出回调、进度回调、页码、保存选项与取消检查, compression 压缩配置, saveOpts 扩展导入与加密选项
// 返回: any 保存结果, error 转换或写出错误
func (e *businessEngine) saveSourceCompressed(input *ofdgo.Input, format string, args []platformValue, compression ofdgo.CompressionOptions, saveOpts exportOptions) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("missing output callback")
	}
	ctx := e.operationContext()
	if len(args) > 4 {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[0], ctx: ctx}, 1<<20)
	dirs, sources := e.currentSession.Renderer.FontSources()
	fontNames, fontCallback := e.currentSession.sourceFontNames, e.sourceFont
	hasLazyFontFS := false
	if e.source == nil && e.currentSession.sourceFontFS == nil && len(fontNames) != 0 && (e.loadFont != nil || fontCallback.Type() == platformTypeFunction) {
		sources = append(slices.Clone(sources), ofdgo.NewLazyFontFS(fontNames, func(name string) ([]byte, error) {
			if e.loadFont != nil {
				return e.loadFont(name)
			}
			return e.loadConversionFont(fontCallback, name)
		}))
		hasLazyFontFS = true
	}
	sourcePwdEncrypted := func() bool {
		if len(saveOpts.sourcePassword) == 0 {
			return false
		}
		if isOOXFormat(format) {
			encInfo, detErr := ooxgo.DetectEncryptionContext(ctx, input, input.Size())
			return detErr == nil && encInfo != nil && encInfo.PasswordProtected
		}
		if format == ofdgo.FormatPDF {
			pdfEnc, detErr := pdfSourceEncrypted(input, saveOpts.sourcePassword)
			return detErr == nil && pdfEnc
		}
		return e.currentSession != nil && e.currentSession.Reader.Encryption().Encrypted
	}
	hasIndices := len(args) > 2 && !isNilValue(args[2])
	if hasIndices && isOOXFormat(format) {
		indices := e.indexesFromJS(args[2])
		tempRenderer := e.currentSession.Renderer
		if hasLazyFontFS {
			baseRenderer := e.currentSession.Renderer
			cloned := ofdgo.NewRenderer(e.currentSession.Reader,
				ofdgo.WithFontDirs(dirs...),
				ofdgo.WithFontFS(sources...),
				ofdgo.WithRenderBackends(baseRenderer.Backends()),
				ofdgo.WithRenderCompatibility(baseRenderer.Compatibility()),
				ofdgo.WithAnnotations(baseRenderer.RenderAnnotations()),
				ofdgo.WithTransparentBackground(baseRenderer.TransparentBackground()),
				ofdgo.WithSVGPathMerge(baseRenderer.SVGPathMerge()),
			)
			defer cloned.Close()
			cloned.SetCompression(baseRenderer.Compression())
			cloned.SetOOXExport(baseRenderer.OOXExport())
			if baseRenderer.DPI() > 0 {
				_ = cloned.SetDPI(baseRenderer.DPI())
			}
			cloned.OnExportProgress = baseRenderer.OnExportProgress
			tempRenderer = cloned
		}
		if len(args) > 1 && !isNilValue(args[1]) {
			prevProg := tempRenderer.OnExportProgress
			report := e.editorOperationProgress(args[1])
			tempRenderer.OnExportProgress = func(completed, total int) error {
				return report("export", completed, total)
			}
			defer func() { tempRenderer.OnExportProgress = prevProg }()
		}
		tempSess := &session{
			Reader:                 e.currentSession.Reader,
			Renderer:               tempRenderer,
			ctx:                    ctx,
			sourceInput:            input,
			sourceFormat:           format,
			sourceSkipHiddenSlides: e.currentSession.sourceSkipHiddenSlides,
			sourceOOXImport:        cloneWebUIOOXImportOptions(e.currentSession.sourceOOXImport),
			sourceEncryptedCert:    e.currentSession.sourceEncryptedCert,
			sourceCertReencrypt:    e.currentSession.sourceCertReencrypt,
			editorEncryptionSet:    e.currentSession.editorEncryptionSet,
			doc:                    e.currentSession.doc,
		}
		ofdFmt := ofdgo.OutputFormat{Value: ofdgo.FormatOFD, Label: "OFD", Extension: "ofd", MIME: "application/ofd"}
		if _, _, err := tempSess.exportOOXSource(ofdFmt, saveOpts.dpi, saveOpts, ofdgo.OOXExportOptions{}, compression, e.runtime, writer, false, indices...); err != nil {
			return nil, err
		}
		if err := writer.Flush(); err != nil {
			return nil, err
		}
		encryptedOut := len(saveOpts.outputPassword) > 0 || (saveOpts.keepPassword && sourcePwdEncrypted())
		return successResult(map[string]any{"mime": "application/ofd", "label": "OFD", "encrypted": encryptedOut}), nil
	}
	rendererOpts := []ofdgo.RendererOption{
		ofdgo.WithFontDirs(dirs...),
		ofdgo.WithFontFS(sources...),
		ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()),
		ofdgo.WithRenderCompatibility(e.compatibility),
		ofdgo.WithAnnotations(e.currentSession.Renderer.RenderAnnotations()),
	}
	if saveOpts.contentMode != ofdgo.ContentModeVector && saveOpts.dpi > 0 {
		rendererOpts = append(rendererOpts, ofdgo.WithDPI(saveOpts.dpi))
	}
	var onProgress func(ofdgo.ConvertProgress) error
	if len(args) > 1 {
		report := e.editorOperationProgress(args[1])
		onProgress = func(progress ofdgo.ConvertProgress) error {
			return report(progress.Stage, progress.Completed, progress.Total)
		}
	}
	skipHidden, ooxImport := e.currentSession.resolveExportOOXSourceOptions(saveOpts)
	keepPwdFlag := saveOpts.keepPassword
	if !saveOpts.hasKeepPassword && format == ofdgo.FormatOFD && saveOpts.contentMode != ofdgo.ContentModeVector && len(saveOpts.outputPassword) == 0 {
		keepPwdFlag = true
	}
	convertOpts := ofdgo.ConvertOptions{
		Runtime:           e.runtime,
		InputFormat:       format,
		OutputFormat:      "ofd",
		SkipHiddenSlides:  skipHidden,
		OOXImport:         ooxImport,
		FallbackRasterDPI: saveOpts.fallbackRasterDPI,
		Compression:       compression,
		ContentMode:       saveOpts.contentMode,
		Compatibility:     e.compatibility,
		OutputPassword:    saveOpts.outputPassword,
		KeepPassword:      keepPwdFlag,
		RendererOptions:   rendererOpts,
		OnProgress:        onProgress,
	}
	if hasIndices {
		convertOpts.Pages = e.indexesFromJS(args[2])
	}
	if len(saveOpts.sourcePassword) > 0 || saveOpts.sourceDecrypter != nil {
		var srcPwd []byte
		if len(saveOpts.sourcePassword) > 0 {
			srcPwd = slices.Clone(saveOpts.sourcePassword)
			defer clear(srcPwd)
		}
		convertOpts.Credentials = &ofdgo.Credentials{Password: srcPwd, Decrypter: saveOpts.sourceDecrypter}
		convertOpts.PasswordUTF8 = true
	}
	_, err := ofdgo.Convert(ctx, input, writer, convertOpts)
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	encryptedOut := len(saveOpts.outputPassword) > 0 || (saveOpts.keepPassword && sourcePwdEncrypted())
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD", "encrypted": encryptedOut}), nil
}

// saveEditor 统一分块写出及进度取消，支持按保存选项临时沿用原密码、指定输出密码或显式清密且不污染常驻编辑器策略
// 入参: editor 待写出文档, args 写出回调、进度回调及可选页面索引、保存选项、取消检查
// 返回: any 保存结果, error 错误信息
func (e *businessEngine) saveEditor(editor *ofdgo.Editor, args []platformValue) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("missing output callback")
	}
	var err error
	var options ofdgo.WriteOptions
	var outPwd []byte
	var keepPassword bool
	var hasKeepPassword bool
	ctx := e.operationContext()
	if len(args) > 3 && !isNilValue(args[3]) {
		compArg := args[3]
		if nested := args[3].Get("compression"); !isNilValue(nested) {
			compArg = nested
		}
		if err := e.compressionFromJS(compArg, &options.Compression); err != nil {
			return nil, err
		}
		outPwd, keepPassword, hasKeepPassword, err = e.savePasswordFromJS(args[3])
		if err != nil {
			return nil, err
		}
		defer clear(outPwd)
	}
	if len(args) > 4 {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	sourceCertOnly := e.saveSnapshotSourceCert || (e.currentSession != nil && e.currentSession.sourceEncryptedCert && !e.editorEncryptionSet && !e.currentSession.editorEncryptionSet)
	keepPwd := e.saveSnapshotKeepPwd
	if len(keepPwd) == 0 {
		keepPwd = e.effectiveKeepPassword()
	}
	if len(outPwd) == 0 && keepPassword && !editor.Encryption().Encrypted && len(keepPwd) == 0 && sourceCertOnly {
		return nil, fmt.Errorf("另存为OFD时无法保留Office证书加密")
	}
	if len(outPwd) == 0 && keepPassword && !editor.Encryption().Encrypted && len(keepPwd) > 0 {
		outPwd = slices.Clone(keepPwd)
		defer clear(outPwd)
	}
	target := editor
	if len(outPwd) > 0 {
		if target == e.currentEditor {
			snapshot, snapErr := target.Snapshot(ctx)
			if snapErr != nil {
				return nil, snapErr
			}
			defer func() { _ = snapshot.Close() }()
			target = snapshot
		}
		if encErr := target.SetEncryption(&ofdgo.EncryptionOptions{Password: outPwd}); encErr != nil {
			return nil, encErr
		}
	} else if hasKeepPassword && !keepPassword && target.Encryption().Encrypted {
		if target == e.currentEditor {
			snapshot, snapErr := target.Snapshot(ctx)
			if snapErr != nil {
				return nil, snapErr
			}
			defer func() { _ = snapshot.Close() }()
			target = snapshot
		}
		if encErr := target.SetEncryption(nil); encErr != nil {
			return nil, encErr
		}
	}
	if len(args) > 1 {
		target.OnWriteProgress = e.editorOperationProgress(args[1])
		defer func() { target.OnWriteProgress = nil }()
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[0], ctx: ctx}, 1<<20)
	if len(args) > 2 && !isNilValue(args[2]) {
		_, err = target.WritePagesTo(ctx, writer, e.indexesFromJS(args[2]), options)
	} else {
		_, err = target.WriteToWithOptions(ctx, writer, options)
	}
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD", "encrypted": target.Encryption().Encrypted}), nil
}

// compressionFromJS 读取压缩配置（支持对象或预设名称字符串）并交给库层校验
// 入参: value 浏览器配置, options 目标配置
// 返回: error 配置错误
func (e *businessEngine) compressionFromJS(value platformValue, options *ofdgo.CompressionOptions) error {
	if value.Type() == platformTypeString {
		switch strings.ToLower(strings.TrimSpace(value.String())) {
		case "", "unchanged":
			*options = ofdgo.CompressionOptions{Mode: ofdgo.CompressionUnchanged}
		case "lossless":
			*options = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossless}
		case "light":
			*options = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossy, Level: ofdgo.CompressionLight}
		case "medium":
			*options = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossy, Level: ofdgo.CompressionMedium}
		case "strong":
			*options = ofdgo.CompressionOptions{Mode: ofdgo.CompressionLossy, Level: ofdgo.CompressionStrong}
		default:
			return fmt.Errorf("invalid compression preset %q", value.String())
		}
		return options.Validate()
	}
	if err := json.Unmarshal([]byte(platformJSON(value)), options); err != nil {
		return err
	}
	return options.Validate()
}

// newOutputContext 创建单次串行操作的取消上下文，并复用或使用零分配取消检查器
// 入参: checkpoint 浏览器取消检查回调或共享取消标记
// 返回: *outputContext 操作上下文
func (e *businessEngine) newOutputContext(checkpoint platformValue) *outputContext {
	ctx, baseCancel := context.WithCancel(e.operationContext())
	checkFn, release := newPlatformCheckpoint(checkpoint)
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			baseCancel()
			if release != nil {
				release()
			}
		})
	}
	return &outputContext{Context: ctx, cancel: cancel, checkpoint: checkFn}
}

// newEditorOperationContext 在底层取消检查时保持最近的进度，避免版本处理期间界面无响应
// 入参: callback 浏览器进度及取消回调
// 返回: *outputContext 操作上下文, func(string, int, int) error 阶段进度回调
func (e *businessEngine) newEditorOperationContext(callback platformValue) (*outputContext, func(string, int, int) error) {
	ctx, cancel := context.WithCancel(e.operationContext())
	stage, completed, total := "ids", 0, 0
	progress := e.editorOperationProgress(callback)
	operation := &outputContext{Context: ctx, cancel: cancel, checkpoint: func() error { return progress(stage, completed, total) }}
	return operation, func(next string, done, count int) error {
		stage, completed, total = next, done, count
		return progress(stage, completed, total)
	}
}

// businessCommands 共用业务命令表
// 返回: map[string]func([]platformValue) (any, error) 命令映射表
func (e *businessEngine) businessCommands() map[string]func([]platformValue) (any, error) {
	return map[string]func([]platformValue) (any, error){
		"ofdgoCheckDocument": func(args []platformValue) (any, error) {
			if len(args) != 1 {
				return nil, fmt.Errorf("missing operation name")
			}
			return nil, e.checkDocument(args[0].String())
		},
		"ofdgoPlanPrint":                  e.planPrint,
		"ofdgoPreparePrint":               e.preparePrint,
		"ofdgoLayoutPrint":                e.layoutPrint,
		"ofdgoPrintSide":                  e.printSide,
		"ofdgoPrintSideImage":             e.printSideImage,
		"ofdgoPrintHTML":                  e.printHTML,
		"ofdgoPrintPDF":                   e.printPDF,
		"ofdgoDiscardPrint":               e.discardPrint,
		"ofdgoDetectFormat":               e.detectDocumentFormat,
		"ofdgoOpen":                       e.openDocument,
		"ofdgoOpenSource":                 e.openSource,
		"ofdgoLoadSource":                 e.loadSource,
		"ofdgoSourceContext":              e.sourceContext,
		"ofdgoSelectDocument":             e.selectDocument,
		"ofdgoDocumentVersions":           e.documentVersions,
		"ofdgoExportVersion":              e.exportVersion,
		"ofdgoAnnotationInfos":            e.annotationInfos,
		"ofdgoDocumentNavigation":         e.documentNavigation,
		"ofdgoInvoices":                   e.documentInvoices,
		"ofdgoInvoice":                    e.documentInvoice,
		"ofdgoMatchInvoiceBindings":       e.matchDocumentInvoiceBindings,
		"ofdgoExportInvoice":              e.exportDocumentInvoice,
		"ofdgoValidateInvoice":            e.validateDocumentInvoice,
		"ofdgoChangeInvoice":              e.changeDocumentInvoice,
		"ofdgoChangeBookmark":             e.changeBookmark,
		"ofdgoActionList":                 e.actionList,
		"ofdgoChangeActions":              e.changeActions,
		"ofdgoValidateActionTargets":      e.validateActionTargets,
		"ofdgoStyleResource":              e.styleResource,
		"ofdgoChangeStyleResource":        e.changeStyleResource,
		"ofdgoApplyStyleResource":         e.applyStyleResource,
		"ofdgoPageSettings":               e.pageSettings,
		"ofdgoChangeLayer":                e.changeLayer,
		"ofdgoChangeTemplate":             e.changeTemplate,
		"ofdgoSelectVersion":              e.selectDocumentVersion,
		"ofdgoChangeVersion":              e.changeDocumentVersion,
		"ofdgoChangeDocument":             e.changePackageDocument,
		"ofdgoPackageDocuments":           e.packageDocuments,
		"ofdgoSetBatchFonts":              e.setBatchFonts,
		"ofdgoConvertFile":                e.convertFile,
		"ofdgoConvertBatch":               e.convertBatch,
		"ofdgoPackFiles":                  e.packFiles,
		"ofdgoToolProbe":                  e.toolProbe,
		"ofdgoToolThumb":                  e.toolThumb,
		"ofdgoToolMerge":                  e.toolMerge,
		"ofdgoToolSplit":                  e.toolSplit,
		"ofdgoToolStitch":                 e.toolStitch,
		"ofdgoToolExtract":                e.toolExtract,
		"ofdgoOutputFormats":              func([]platformValue) (any, error) { return ofdgo.OutputFormats(), nil },
		"ofdgoMemoryStats":                func([]platformValue) (any, error) { return readMemoryStats(), nil },
		"ofdgoShrinkSession":              e.shrinkSession,
		"ofdgoConfigure":                  e.configureDocument,
		"ofdgoSetCompatibility":           e.setCompatibility,
		"ofdgoDocumentInfo":               e.documentInfo,
		"ofdgoEditorInfo":                 e.editorState,
		"ofdgoVerifySignatures":           e.verifySignatures,
		"ofdgoVerifySignatureTimestamp":   e.verifySignatureTimestamp,
		"ofdgoVerifySignatureRevocation":  e.verifySignatureRevocation,
		"ofdgoParseSignatureSeal":         e.parseSignatureSeal,
		"ofdgoOFDEntrySignatureProtected": e.ofdEntrySignatureProtected,
		"ofdgoInspectOfficeSource":        e.inspectOfficeSource,
		"ofdgoRenderPage":                 e.renderPage,
		"ofdgoPageInfos":                  e.pageInfos,
		"ofdgoPageText":                   e.pageTextResult,
		"ofdgoPageObjects":                e.pageObjects,
		"ofdgoListPageObjects":            e.pageObjects,
		"ofdgoApplyObjectOps":             e.applyObjectOps,
		"ofdgoObjectDetail":               e.objectDetail,
		"ofdgoOutlineLinks":               e.outlineLinks,
		"ofdgoStructureTargets":           e.structureTargets,
		"ofdgoStructureObjects":           e.structureObjects,
		"ofdgoStructureXML":               e.structureXML,
		"ofdgoChangeStructure":            e.changeStructure,
		"ofdgoOpenLinks":                  e.openLinks,
		"ofdgoPageInteractions":           e.pageInteractions,
		"ofdgoDestinationView":            e.destinationView,
		"ofdgoRenderBackends":             e.renderBackends,
		"ofdgoSVGFontData":                e.svgFontData,
		"ofdgoSearchPage":                 e.searchPage,
		"ofdgoSearchPages":                e.searchPages,
		"ofdgoReplaceTextMatch":           e.replaceTextMatch,
		"ofdgoReplaceText":                e.replaceText,
		"ofdgoPagesText":                  e.pagesText,
		"ofdgoExportFormats":              e.exportFormats,
		"ofdgoParsePageRange":             e.parsePageRange,
		"ofdgoExportPage":                 e.exportPage,
		"ofdgoExportDocument":             e.exportDocument,
		"ofdgoExportAttachment":           e.exportAttachment,
		"ofdgoExportMedia":                e.exportMedia,
		"ofdgoResources":                  e.documentResources,
		"ofdgoDeclaredResources":          e.documentDeclaredResources,
		"ofdgoResourceReferences":         e.documentResourceReferences,
		"ofdgoResourceTargets":            e.resourceTargets,
		"ofdgoResourceLocations":          e.resourceLocations,
		"ofdgoFontPreview":                e.fontPreview,
		"ofdgoChangeResource":             e.changeResource,
		"ofdgoExportResource":             e.exportResource,
		"ofdgoImages":                     e.documentImages,
		"ofdgoExportImages":               e.exportImages,
		"ofdgoMatchFontFiles":             e.matchFontFiles,
		"ofdgoChangeFontBinding":          e.changeFontBinding,
		"ofdgoAddExternalFont":            e.addExternalFont,
		"ofdgoProcessFonts":               e.processFonts,
		"ofdgoFontFaces":                  e.fontFaces,
		"ofdgoFontMenu":                   e.fontMenu,
		"ofdgoFontFace":                   e.fontFace,
		"ofdgoCreateDocument":             e.createDocument,
		"ofdgoImportImages":               e.importImages,
		"ofdgoImagePreview":               e.imagePreview,
		"ofdgoInspectImage":               e.inspectImage,
		"ofdgoEditDocument":               e.editDocument,
		"ofdgoSetEditing":                 e.setEditing,
		"ofdgoUpdateInfo":                 e.updateInfo,
		"ofdgoUpdatePermissions":          e.updatePermissions,
		"ofdgoUpdateVPreferences":         e.updateVPreferences,
		"ofdgoChangeAttachment":           e.changeAttachment,
		"ofdgoChangeSignature":            e.changeSignature,
		"ofdgoPrepareDocumentSignatures":  e.prepareDocumentSignatures,
		"ofdgoChangePage":                 e.changePage,
		"ofdgoBatchPages":                 e.batchPages,
		"ofdgoChangeOutline":              e.changeOutline,
		"ofdgoChangeAnnotations":          e.changeAnnotations,
		"ofdgoChangeSelection":            e.changeSelection,
		"ofdgoWriteAnnotation":            e.writeAnnotation,
		"ofdgoReadAnnotation":             e.readAnnotation,
		"ofdgoRedactRegions":              e.redactRegions,
		"ofdgoRedactSearch":               e.redactSearch,
		"ofdgoGenerateVisualSeal":         e.generateVisualSeal,
		"ofdgoRemoveImageBackground":      e.removeImageBackground,
		"ofdgoInsertInk":                  e.insertInk,
		"ofdgoStyleObjects":               e.styleObjects,
		"ofdgoMoveOutline":                e.moveOutline,
		"ofdgoCaptureStyle":               e.captureStyle,
		"ofdgoGroupObjects":               e.groupObjects,
		"ofdgoPasteStyle":                 e.pasteStyle,
		"ofdgoResizeObjects":              e.resizeObjects,
		"ofdgoLoadImport":                 e.loadImport,
		"ofdgoClearImport":                func([]platformValue) (any, error) { e.clearImport(); return nil, nil },
		"ofdgoImportPages":                e.importPages,
		"ofdgoImportDocuments":            e.importDocuments,
		"ofdgoImportPagesFromInput":       e.importPagesFromInput,
		"ofdgoImportDocumentsFromInput":   e.importDocumentsFromInput,
		"ofdgoInsertText":                 e.insertText,
		"ofdgoUpdateText":                 e.updateText,
		"ofdgoPreviewText":                e.previewText,
		"ofdgoTextSelection":              e.textSelection,
		"ofdgoDetectParagraph":            e.detectParagraph,
		"ofdgoDetectParagraphs":           e.detectParagraphs,
		"ofdgoCommitParagraph":            e.commitParagraph,
		"ofdgoPreviewTextSelection":       e.previewTextSelection,
		"ofdgoUpdateTextSelection":        e.updateTextSelection,
		"ofdgoStyleText":                  e.styleText,
		"ofdgoFormatText":                 e.formatText,
		"ofdgoStyleTextFonts":             e.styleTextFonts,
		"ofdgoGetRichText":                e.getRichText,
		"ofdgoRichTextFonts":              e.richTextFonts,
		"ofdgoSaveRichText":               e.saveRichText,
		"ofdgoPreviewRichText":            e.previewRichText,
		"ofdgoInsertTable":                e.insertTable,
		"ofdgoTableAction":                e.tableAction,
		"ofdgoHeaderFooterAction":         e.headerFooterAction,
		"ofdgoListHeaderFooter":           e.listHeaderFooter,
		"ofdgoAppendFlowContent":          e.appendFlowContent,
		"ofdgoTableCellRichText":          e.tableCellRichText,
		"ofdgoStyleTableCells":            e.styleTableCells,
		"ofdgoFormatTableCells":           e.formatTableCells,
		"ofdgoCheckTextFont":              e.checkTextFont,
		"ofdgoFontPreferenceOrder":        e.fontPreferenceOrder,
		"ofdgoInsertImage":                e.insertImage,
		"ofdgoInsertSVG":                  e.insertSVG,
		"ofdgoPreviewBarcode":             e.previewBarcode,
		"ofdgoInsertBarcode":              e.insertBarcode,
		"ofdgoUpdateBarcode":              e.updateBarcode,
		"ofdgoInsertShape":                e.insertShape,
		"ofdgoUpdatePathStyle":            e.updatePathStyle,
		"ofdgoReplaceImage":               e.replaceImage,
		"ofdgoEditorFont":                 e.editorFont,
		"ofdgoAlignObject":                e.alignObject,
		"ofdgoTransformObject":            e.transformObject,
		"ofdgoReshapeObject":              e.reshapeObject,
		"ofdgoReshapeLine":                e.reshapeLine,
		"ofdgoResetImageCrop":             e.resetImageCrop,
		"ofdgoLayoutText":                 e.layoutText,
		"ofdgoLayoutTexts":                e.layoutTexts,
		"ofdgoTransformObjects":           e.transformObjects,
		"ofdgoTransformMatrix":            e.transformObjectsMatrix,
		"ofdgoCompositeObjects":           e.compositeObjects,
		"ofdgoChangeCompositeObjects":     e.changeCompositeObjects,
		"ofdgoAlignObjects":               e.alignObjects,
		"ofdgoDeleteObjects":              e.deleteObjects,
		"ofdgoEraseObjects":               e.eraseObjects,
		"ofdgoEraseObjectsPath":           e.eraseObjectsPath,
		"ofdgoCopyObjects":                e.copyObjects,
		"ofdgoCaptureObjects":             e.captureObjects,
		"ofdgoExportObjects":              e.exportObjects,
		"ofdgoExportSelection":            e.exportSelection,
		"ofdgoDiscardObjects":             e.discardObjects,
		"ofdgoPasteObjects":               e.pasteObjects,
		"ofdgoImportObjects":              e.importObjects,
		"ofdgoOrderObjects":               e.orderObjects,
		"ofdgoDistributeObjects":          e.distributeObjects,
		"ofdgoDistributionAxes":           e.distributionAxes,
		"ofdgoRotateObjects":              e.rotateObjects,
		"ofdgoFlipObjects":                e.flipObjects,
		"ofdgoCropImage":                  e.cropImage,
		"ofdgoFitImage":                   e.fitImage,
		"ofdgoPreviewImage":               e.previewImage,
		"ofdgoDeleteObject":               e.deleteObject,
		"ofdgoUndo":                       func([]platformValue) (any, error) { return e.restoreEditor(false) },
		"ofdgoRedo":                       func([]platformValue) (any, error) { return e.restoreEditor(true) },
		"ofdgoSaveDocument":               e.saveDocument,
		"ofdgoPrepareSave":                e.prepareSave,
		"ofdgoSaveSnapshot":               e.savePrepared,
		"ofdgoDiscardSave":                e.discardSave,
		"ofdgoSetEncryption":              e.setEncryption,
		"ofdgoSaveSigned":                 e.saveSigned,
		"ofdgoPreviewSignatureSeal":       e.previewSignatureSeal,
		"ofdgoSignaturePlacement":         e.signaturePlacement,
	}
}

// resetSessionEditRevision 在新文档打开时将当前引擎与会话的编辑版本号复位至初始版本1
// 入参: sess 新打开文档会话
func (e *businessEngine) resetSessionEditRevision(sess *session) {
	if e == nil || sess == nil {
		return
	}
	e.editRevisionSeq.Store(1)
	sess.editSeq = &e.editRevisionSeq
	sess.editRevision.Store(1)
}

// attachSessionEditRevision 将新会话绑定到当前引擎的编辑版本序列并单调递增版本号
// 入参: sess 待绑定会话
func (e *businessEngine) attachSessionEditRevision(sess *session) {
	if e == nil || sess == nil {
		return
	}
	sess.editSeq = &e.editRevisionSeq
	sess.bumpEditRevision()
}

// operationContext 返回当前操作上下文
// 返回: context.Context 操作上下文
func (e *businessEngine) operationContext() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}

// editorPageBox 获取编辑页面的物理区域以执行视口与页面坐标转换
// 入参: page 页面索引
// 返回: ofdgo.Box 页面物理区域, error 错误信息
func (e *businessEngine) editorPageBox(page int) (ofdgo.Box, error) {
	if e.currentSession != nil && page >= 0 {
		e.currentSession.rlockPageMeta()
		inBoxCache := page < len(e.currentSession.boxCache)
		e.currentSession.runlockPageMeta()
		if inBoxCache {
			return e.currentSession.pageBox(page, nil)
		}
	}
	if e.currentEditor != nil && e.currentSession != nil {
		content, err := e.currentEditor.PageContext(e.operationContext(), page)
		if err != nil {
			return ofdgo.Box{}, err
		}
		return e.currentSession.Renderer.PageBoxContext(e.operationContext(), content)
	}
	return ofdgo.Box{}, fmt.Errorf("page index %d out of range", page)
}

// pageBoxFromViewport 将视口毫米坐标范围还原为页面坐标系范围
// 入参: page 页面索引, box 视口矩形范围
// 返回: ofdgo.Box 页面矩形范围, error 错误信息
func (e *businessEngine) pageBoxFromViewport(page int, box ofdgo.Box) (ofdgo.Box, error) {
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return ofdgo.Box{}, err
	}
	box.X += pageBox.X
	box.Y += pageBox.Y
	return box, nil
}

// pagePointsFromViewport 将视口毫米坐标点序列还原为页面坐标系点序列
// 入参: page 页面索引, points 视口坐标点列表
// 返回: []ofdgo.Point 页面坐标点列表, error 错误信息
func (e *businessEngine) pagePointsFromViewport(page int, points []ofdgo.Point) ([]ofdgo.Point, error) {
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	if pageBox.X != 0 || pageBox.Y != 0 {
		for i := range points {
			points[i].X += pageBox.X
			points[i].Y += pageBox.Y
		}
	}
	return points, nil
}

// pageTransformFromViewport 将视口下的等比缩放与平移分量换算为页面坐标系位移分量
// 入参: page 页面索引, dx 视口横向位移, dy 视口纵向位移, scale 缩放比例
// 返回: float64 页面横向位移, float64 页面纵向位移, error 错误信息
func (e *businessEngine) pageTransformFromViewport(page int, dx, dy, scale float64) (float64, float64, error) {
	if scale == 1 {
		return dx, dy, nil
	}
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return 0, 0, err
	}
	return dx + (1-scale)*pageBox.X, dy + (1-scale)*pageBox.Y, nil
}

// pageMatrixFromViewport 将视口坐标中的6元仿射矩阵换算为页面物理坐标系矩阵
// 入参: page 页面索引, args 至少6个浮点参数(a,b,c,d,e,f)
// 返回: ofdgo.Matrix 页面坐标矩阵, error 参数或页码错误
func (e *businessEngine) pageMatrixFromViewport(page int, args []platformValue) (ofdgo.Matrix, error) {
	if len(args) < 6 {
		return ofdgo.Matrix{}, fmt.Errorf("matrix transform requires six components")
	}
	var values [6]float64
	for i := range values {
		values[i] = args[i].Float()
	}
	matrix := ofdgo.MatrixFromValues(values)
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return ofdgo.Matrix{}, err
	}
	if pageBox.X != 0 || pageBox.Y != 0 {
		matrix = ofdgo.TranslationMatrix(pageBox.X, pageBox.Y).Multiply(matrix).Multiply(ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y))
	}
	return matrix, nil
}

// viewportLinkDest 将链接或书签目标换算为视口坐标，PDF导入目标保留原坐标语义
// 入参: dest 库层跳转目标
// 返回: ofdgo.Dest 视口跳转目标
func (e *businessEngine) viewportLinkDest(dest ofdgo.Dest) ofdgo.Dest {
	if _, ok := e.currentSession.Reader.PDFDestination(dest); (e.source != nil && e.source.format == "pdf") || ok {
		dest.PageID = e.resolvedPageID(dest.PageID)
		return dest
	}
	return e.viewportDest(dest)
}

// viewportDest 将页面物理坐标下的跳转目标换算为视口相对坐标
// 入参: dest 页面坐标跳转目标
// 返回: ofdgo.Dest 视口坐标跳转目标
func (e *businessEngine) viewportDest(dest ofdgo.Dest) ofdgo.Dest {
	return e.translateDest(dest, true)
}

// pageDestFromViewport 将视口相对坐标下的跳转目标还原为页面物理坐标
// 入参: dest 视口坐标跳转目标
// 返回: ofdgo.Dest 页面坐标跳转目标
func (e *businessEngine) pageDestFromViewport(dest ofdgo.Dest) ofdgo.Dest {
	return e.translateDest(dest, false)
}

// translateDest 在页面物理坐标与视口相对坐标之间双向换算跳转目标
// 入参: dest 跳转目标, toViewport 是否换算为视口坐标
// 返回: ofdgo.Dest 换算后的跳转目标
func (e *businessEngine) translateDest(dest ofdgo.Dest, toViewport bool) ofdgo.Dest {
	targetIdx := e.currentSession.doc.PageIndex(dest.PageID)
	if targetIdx < 0 {
		return dest
	}
	var targetBox ofdgo.Box
	var err error
	if toViewport {
		dest.PageID = e.currentSession.doc.Pages.Page[targetIdx].ID
		targetBox, err = e.currentSession.pageBox(targetIdx, nil)
	} else {
		targetBox, err = e.editorPageBox(targetIdx)
	}
	if err != nil {
		return dest
	}
	sign := 1.0
	if toViewport {
		sign = -1.0
	}
	shift := func(value *float64, delta float64) *float64 {
		if value == nil {
			return nil
		}
		next := *value + delta
		return &next
	}
	shiftOrZero := func(value *float64, delta float64) *float64 {
		if value == nil && delta == 0 {
			return nil
		}
		next := delta
		if value != nil {
			next += *value
		}
		return &next
	}
	if dest.Type == "FitR" {
		dest.Left = shiftOrZero(dest.Left, sign*targetBox.X)
		dest.Top = shiftOrZero(dest.Top, sign*targetBox.Y)
		dest.Right = shift(dest.Right, sign*targetBox.X)
		dest.Bottom = shift(dest.Bottom, sign*targetBox.Y)
		return dest
	}
	dest.Left = shift(dest.Left, sign*targetBox.X)
	dest.Top = shift(dest.Top, sign*targetBox.Y)
	return dest
}
