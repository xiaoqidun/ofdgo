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

package webui

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"math"
	"math/big"
	"net/url"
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

	"github.com/xiaoqidun/ofdgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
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
	webuiRichTextTagType   = "OFDGo.RichText"
	webuiRichTextNamespace = "https://ofdgo.aite.me/ns/rich-text/1"
	webuiTextTagType       = "OFDGo.Text"
	webuiTextNamespace     = "https://ofdgo.aite.me/ns/text/1"
	webuiTableTagType      = "OFDGo.Table"
	webuiTableNamespace    = "https://ofdgo.aite.me/ns/table/1"
)

// pageCapabilityValidBit 标记页面能力缓存条目已精确计算
const pageCapabilityValidBit uint = 1 << 31

// maxSafeJSInteger 表示JavaScript安全整数范围上限
const maxSafeJSInteger = 9007199254740991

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

// openOptions 打开OFD文档选项
type openOptions struct {
	Fonts             []ofdgo.FontFile
	RenderAnnotations bool
	ReaderOptions     []ofdgo.ReaderOption
	RendererOptions   []ofdgo.RendererOption
}

// session WebUI文档会话
type session struct {
	Reader              *ofdgo.Reader
	Renderer            *ofdgo.Renderer
	backendRenderers    map[string]*ofdgo.Renderer
	ctx                 context.Context
	source              *session
	input               *ofdgo.Input
	sourceInput         *ofdgo.Input
	sourceFormat        string
	sourceFontNames     []string
	fontFS              *ofdgo.FontFS
	sourceFontFS        *ofdgo.FontFS
	fontGen             uint64
	backend             string
	doc                 *ofdgo.Document
	pageCache           *sharedPageCache
	pageMetaMu          *sync.RWMutex
	boxCache            []pageBoxInfo
	pageCapCache        []uint
	openActionCache     []int8
	openTemplatesLoaded bool
	openTemplates       map[string]bool
	textCache           *ofdgo.PageTextCache
	svgFontMu           sync.Mutex
	svgFonts            map[string][]byte
	svgFontOrder        []string
	svgFontBytes        int64
	fontScan            *ofdgo.FontInfoScanner
	fontScanMu          *sync.Mutex
	fontScanStateMu     sync.Mutex
	fontScanWorker      *session
	fontScanGen         uint64
	fontInfos           []ofdgo.FontInfo
	fontsRead           bool
	fontAnnotations     bool
	signatures          []signatureInfo
	signatureError      error
	signaturesRead      bool
	ofdProtected        bool
	ofdProtectedRead    bool
	editing             bool
	editor              *ofdgo.Editor
	ownedEditor         *ofdgo.Editor
	editorSyncedMu      sync.Mutex
	editorSyncedPages   map[int]bool
	summaryChanges      *ofdgo.EditorChanges
	detailsUnchanged    bool
	revision            uint64
	baseRevision        uint64
	sourceSyncGen       atomic.Uint64
	renderEpoch         uint64
	imageURLPrefix      string
	knownResource       func(name string) bool
	readOnlyResources   bool
	editorObjCache      *editorObjectCache
	closeMu             sync.Mutex
	extraRefs           int
	closePending        bool
	closed              bool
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

// documentInfo 文档信息
type documentInfo struct {
	documentMeta
	DocumentIndex         int                 `json:"documentIndex"`
	DocumentVersion       string              `json:"documentVersion"`
	VersionCount          int                 `json:"versionCount"`
	Documents             []documentEntry     `json:"documents,omitempty"`
	Encryption            encryptionInfo      `json:"encryption"`
	Version               string              `json:"version"`
	DocType               string              `json:"docType"`
	PageCount             int                 `json:"pageCount"`
	FontCount             int                 `json:"fontCount"`
	SignatureCount        int                 `json:"signatureCount"`
	OFDSignatureProtected bool                `json:"ofdSignatureProtected"`
	SignatureError        string              `json:"signatureError,omitempty"`
	AttachmentError       string              `json:"attachmentError,omitempty"`
	Attachments           []attachmentInfo    `json:"attachments,omitempty"`
	Fonts                 []ofdgo.FontInfo    `json:"fonts"`
	Signatures            []signatureInfo     `json:"signatures"`
	Pages                 []pageInfo          `json:"pages"`
	PageIDs               []string            `json:"pageIds,omitempty"`
	PageIDRange           *pageIDRange        `json:"pageIdRange,omitempty"`
	HasOpenAction         bool                `json:"hasOpenAction"`
	HasInvoiceCandidates  bool                `json:"hasInvoiceCandidates"`
	HasAnnotations        bool                `json:"hasAnnotations"`
	DefaultPageSize       *pageSize           `json:"defaultPageSize,omitempty"`
	PageOverrides         []pageInfo          `json:"pageOverrides,omitempty"`
	Outlines              []ofdgo.OutlineInfo `json:"outlines,omitempty"`
	Structures            []ofdgo.Structure   `json:"structures,omitempty"`
	StructureError        string              `json:"structureError,omitempty"`
	Permissions           permissionsInfo     `json:"permissions"`
	VPreferences          *ofdgo.VPreferences `json:"vPreferences,omitempty"`
	DetailsPending        bool                `json:"detailsPending,omitempty"`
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
	Structures            []ofdgo.Structure   `json:"structures,omitempty"`
	StructureError        string              `json:"structureError,omitempty"`
	Permissions           permissionsInfo     `json:"permissions"`
	VPreferences          *ofdgo.VPreferences `json:"vPreferences,omitempty"`
	FontCount             int                 `json:"fontCount"`
	SignatureCount        int                 `json:"signatureCount"`
	OFDSignatureProtected bool                `json:"ofdSignatureProtected"`
	SignatureError        string              `json:"signatureError,omitempty"`
	AttachmentError       string              `json:"attachmentError,omitempty"`
	Attachments           []attachmentInfo    `json:"attachments,omitempty"`
	Fonts                 []ofdgo.FontInfo    `json:"fonts"`
	Signatures            []signatureInfo     `json:"signatures"`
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
	TrustedSVG    bool                `json:"trustedSvg,omitempty"`
	HasOpenAction *bool               `json:"hasOpenAction,omitempty"`
	Links         []ofdgo.PageLink    `json:"-"`
	Fonts         []ofdgo.SVGFont     `json:"-"`
	Images        []ofdgo.SVGImage    `json:"-"`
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
	TrustedSVG      bool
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
}

// renderPreviewHooks 封装原生直通的资源前缀、权威判存与只读零克隆选项
type renderPreviewHooks struct {
	imageURLPrefix    string
	knownResource     func(name string) bool
	readOnlyResources bool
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
	Encrypted      bool     `json:"encrypted"`
	Method         string   `json:"method,omitempty"`
	Methods        []string `json:"methods,omitempty"`
	Users          []string `json:"users,omitempty"`
	Layers         int      `json:"layers,omitempty"`
	PolicyRequired bool     `json:"policyRequired,omitempty"`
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

// exportOptions 保存单次导出解析出的扩展编码参数
type exportOptions struct {
	jpegQuality int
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

// editorInfo 编辑文档信息与操作状态
type editorInfo struct {
	documentInfo
	Revision         uint64              `json:"revision"`
	CanUndo          bool                `json:"canUndo"`
	CanRedo          bool                `json:"canRedo"`
	PendingSource    bool                `json:"pendingSource"`
	PageCapabilities []uint              `json:"pageCapabilities"`
	EditWarnings     []string            `json:"editWarnings,omitempty"`
	Changes          ofdgo.EditorChanges `json:"changes"`
	Incremental      bool                `json:"incremental,omitempty"`
	DetailsUnchanged bool                `json:"detailsUnchanged,omitempty"`
	BaseRevision     uint64              `json:"baseRevision,omitempty"`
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
	done    chan struct{}
	err     error
	waiters atomic.Int32
	cancel  context.CancelFunc
}

// pendingSource 保存当前标签外部文档的增量转换、输入及操作回调
type pendingSource struct {
	lockOnce          sync.Once
	lockCh            chan struct{}
	closed            atomic.Bool
	finished          atomic.Bool
	preempted         atomic.Bool
	foregroundWaiters atomic.Int32
	fgMu              sync.Mutex
	fgDone            chan struct{}
	closedCh          chan struct{}
	bgCancel          context.CancelFunc
	bgSeq             uint64
	pairMu            sync.Mutex
	pairs             map[int]*sourcePairFlight
	syncGen           uint64
	format            string
	importer          *ofdgo.Importer
	retry             atomic.Bool
	navLoaded         atomic.Bool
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

// businessEngine 独立文档、编辑、剪贴板及操作Context
type businessEngine struct {
	runtime           *ofdgo.Runtime
	currentSession    *session
	currentEditor     *ofdgo.Editor
	source            *pendingSource
	sourceFont        platformValue
	sourceWarnings    []byte
	saveMu            sync.Mutex
	saveSnapshot      *ofdgo.Editor
	printDocument     *ofdgo.PrintDocument
	pendingImport     *ofdgo.Reader
	copiedObjects     *editorClipboard
	portableObjects   *editorClipboard
	copiedStyle       *ofdgo.GraphicObject
	ctx               context.Context
	resolveInput      func(context.Context, any) (io.ReaderAt, int64, error)
	loadFont          func(string) ([]byte, error)
	conversionPool    *ofdgo.ConversionPool
	batchFontKey      string
	batchFontFS       *ofdgo.FontFS
	editorFontOwner   *ofdgo.Editor
	editorFontFS      *ofdgo.FontFS
	editorSourceFS    *ofdgo.FontFS
	editorFontDirs    []string
	editorFontSynced  bool
	editorLock        *sync.Mutex
	forkLock          *sync.Mutex
	compatibility     ofdgo.CompatibilityOptions
	fontDirs          []string
	historyLimit      int
	historyLimitSet   bool
	imageURLPrefix    string
	knownResource     func(name string) bool
	readOnlyResources bool
	keepRenderIdle    bool
}

// pageSearchMatch 保存批量搜索匹配及其零基页面索引
type pageSearchMatch struct {
	ofdgo.TextMatch
	Page int `json:"page"`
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

// sanitizeJSONFloats 将值内部非有限浮点规整为零，供JSON编码回退时避免NaN或Inf触发整对象失败
// 入参: value 任意Go值
// 返回: any 规整后的Go值
func sanitizeJSONFloats(value any) any {
	if value == nil {
		return nil
	}
	v, changed := sanitizeJSONFloatValue(reflect.ValueOf(value), make(map[uintptr]bool))
	if !changed || !v.IsValid() {
		return value
	}
	return v.Interface()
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

// finishPendingImport 完成外部文档全部页面转换并序列化警告信息
// 入参: ctx 操作Context, importer 渐进导入器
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
	return editor, warnings, nil
}

// availableExportFormats 获取导出格式
// 返回: []ofdgo.OutputFormat 导出格式列表
func availableExportFormats() []ofdgo.OutputFormat {
	return ofdgo.OutputFormats()[1:]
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
	return &session{
		Reader:          reader,
		Renderer:        renderer,
		fontFS:          fontFS,
		doc:             doc,
		pageCache:       newSharedPageCache(sessionPageCacheBytes),
		pageMetaMu:      &sync.RWMutex{},
		boxCache:        make([]pageBoxInfo, len(doc.Pages.Page)),
		openActionCache: make([]int8, len(doc.Pages.Page)),
		textCache:       ofdgo.NewPageTextCache(sessionTextCacheBytes),
		svgFonts:        make(map[string][]byte),
		fontScanMu:      &sync.Mutex{},
		fontAnnotations: renderer.RenderAnnotations(),
		editorObjCache:  newEditorObjectCache(),
	}, nil
}

// exportFormat 获取导出格式
// 入参: value 格式值
// 返回: ofdgo.OutputFormat 导出格式, bool 是否支持
func exportFormat(value string) (ofdgo.OutputFormat, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "jpeg" {
		value = "jpg"
	} else if value == "openxps" {
		value = "oxps"
	}
	for _, format := range availableExportFormats() {
		if format.Value == value {
			return format, true
		}
	}
	return ofdgo.OutputFormat{}, false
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
// 入参: ctx 取消Context, reader 阅读器, page 页面引用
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
		result.Code, result.Error = "ofdEntryProtected", "OFD.xml 入口受现有签名保护，无法直接修改入口或共享签名列表"
	case errors.Is(err, ofdgo.ErrSignatureDependency):
		result.Code, result.Error = "signatureDependency", "存在签名或版本依赖冲突，无法执行当前操作"
	case errors.Is(err, ofdgo.ErrIncompleteDocument):
		result.Code, result.Error = "documentPending", "文档尚未准备完成"
	case errors.Is(err, ofdgo.ErrPDFPassword):
		result.Code, result.Error = "pdfPassword", "PDF密码缺失或错误"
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
// 入参: ctx 取消Context, previous 原阅读器, current 新阅读器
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

// externalCustomTags 过滤掉编辑器内部普通文字、富文本与表格排版标引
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

// sourceSyncContext 返回不随单次视图取消中断的内存同步Context，避免已转换页面在注入瞬间被丢弃
// 入参: ctx 基础Context
// 返回: context.Context 不可由单次视图取消的同步Context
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

// parseKnownResourceArg 解析数组或换行分隔字符串形式的已知资源名称集合
// 入参: value 平台参数值, known 目标集合
func parseKnownResourceArg(value platformValue, known map[string]bool) {
	if isNilValue(value) {
		return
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
				known[item] = true
			}
		}
		return
	}
	for j := 0; j < value.Length(); j++ {
		if name := value.Index(j).String(); name != "" {
			known[name] = true
		}
	}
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
	if len(colorValue) == 7 && colorValue[0] == '#' {
		if rgb, err := hex.DecodeString(colorValue[1:]); err == nil && len(rgb) == 3 {
			return fmt.Sprintf("%d %d %d", rgb[0], rgb[1], rgb[2])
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
	if len(args) > 11 && !isNilValue(args[11]) {
		switch args[11].Type() {
		case platformTypeBoolean:
			if args[11].Bool() {
				return "lite"
			}
			return "none"
		case platformTypeString:
			switch strings.ToLower(strings.TrimSpace(args[11].String())) {
			case "none", "skip":
				return "none"
			case "lite", "light":
				return "lite"
			case "full":
				return "full"
			}
		}
	}
	if skipText {
		return "lite"
	}
	return "full"
}

// liteObjectCapabilities 为轻量拾取热区构造乐观基础编辑能力，精算能力在选中后按需加载
// 入参: kind 对象类型
// 返回: map[string]any 轻量能力映射
func liteObjectCapabilities(kind string) map[string]any {
	isText := kind == "TextObject"
	isImage := kind == "ImageObject"
	isComposite := kind == "CompositeObject"
	return map[string]any{
		"update":       true,
		"paint":        true,
		"replaceFont":  isText,
		"reflow":       false,
		"layoutKnown":  false,
		"transform":    true,
		"arrange":      true,
		"copy":         true,
		"delete":       true,
		"order":        true,
		"reason":       "",
		"reasonCode":   "",
		"replaceImage": isImage,
		"cropImage":    isImage,
		"fitImage":     isImage,
		"resetCrop":    false,
		"ungroup":      isComposite,
		"stretch":      true,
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

// previewPagesAnnotationsMatch 检查局部编辑脏页上的注解集合与当前预览阅读器是否完全一致
// 入参: ctx 取消Context, editor 编辑实例, sess 当前预览会话, pages 脏页零基索引列表
// 返回: bool 全部脏页注解一致返回true
func previewPagesAnnotationsMatch(ctx context.Context, editor *ofdgo.Editor, sess *session, pages []int) bool {
	if editor == nil || sess == nil || sess.Reader == nil || sess.doc == nil {
		return false
	}
	for _, idx := range pages {
		if idx < 0 || idx >= len(sess.doc.Pages.Page) {
			return false
		}
		edInfos, err := editor.Annotations(idx)
		if err != nil {
			return false
		}
		pageID := sess.doc.Pages.Page[idx].ID
		rdAnnots, rErr := sess.Reader.PageAnnotationsContext(ctx, pageID)
		if rErr != nil || len(edInfos) != len(rdAnnots) {
			return false
		}
		for i := range edInfos {
			edAnnot, aErr := editor.Annotation(idx, edInfos[i].ID)
			if aErr != nil || !reflect.DeepEqual(edAnnot, rdAnnots[i]) {
				return false
			}
		}
	}
	return true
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
	s.Reader = nil
	s.Renderer = nil
	s.backendRenderers = nil
	s.ctx = nil
	s.source = nil
	s.input = nil
	s.sourceInput = nil
	s.sourceFormat = ""
	s.sourceFontNames = nil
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
	if s.editor == nil {
		next.sourceInput = s.sourceInput
		next.sourceFormat = s.sourceFormat
		next.sourceFontNames = s.sourceFontNames
	}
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
	if sources := next.fontSources(); len(sources) > 0 {
		next.Renderer.SetFontFS(sources...)
	}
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
	changed := !reflect.DeepEqual(s.Renderer.Backends(), backends)
	if changed {
		ofdgo.WithRenderBackends(backends)(s.Renderer)
		s.clearBackendRenderers()
		s.editorObjCache = newEditorObjectCache()
	}
	s.backend = name
	return changed, nil
}

// setFonts 更新字体配置并保留文档、页面和验签结果
// 入参: fonts 字体文件列表, extra 额外字体文件系统
// 返回: error 错误信息
func (s *session) setFonts(fonts []ofdgo.FontFile, extra ...fs.FS) error {
	var sources []fs.FS
	if len(fonts) > 0 {
		fontFS := ofdgo.NewFontFS(fonts)
		if fontFS.Len() == 0 {
			return fmt.Errorf("invalid font file")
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
	s.fontGen++
	s.Renderer.SetFontFS(sources...)
	s.clearBackendRenderers()
	s.editorObjCache = newEditorObjectCache()
	s.textCache.Clear()
	s.clearSVGFonts()
	s.resetFontInfo()
	return nil
}

// pageText 获取指定页面文字，复用当前会话的文字索引并响应会话取消Context
// 入参: index 页面索引
// 返回: *ofdgo.PageText 页面文字, error 错误信息
func (s *session) pageText(index int) (*ofdgo.PageText, error) {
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

// pageTextStringContext 在指定Context中获取页面原文
// 入参: ctx 取消Context, index 页面索引
// 返回: string 页面原文, error 错误信息
func (s *session) pageTextStringContext(ctx context.Context, index int) (string, error) {
	text := s.cachedPageText(index)
	if text == nil {
		var err error
		text, err = s.readPageText(ctx, index)
		if err != nil {
			return "", err
		}
	}
	return text.String(), nil
}

// searchPageContext 搜索页面文字并限制累计结果，零上限返回全部，取消时不返回部分结果
// 入参: ctx 取消Context, index 页面索引, query 文字, limit 结果上限, options 搜索选项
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

// clearBackendRenderers 关闭并清空会话按后端名持久复用的渲染器缓存
func (s *session) clearBackendRenderers() {
	if s == nil {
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
	if reflect.DeepEqual(s.Renderer.Backends(), backends) {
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
// 入参: index 页面索引, value 导出格式, dpi 图片DPI, opts 扩展导出选项, writer 输出流
// 返回: ofdgo.OutputFormat 导出格式, error 错误信息
func (s *session) exportPage(index int, value string, dpi float64, opts exportOptions, writer io.Writer) (ofdgo.OutputFormat, error) {
	format, ok := exportFormat(value)
	if !ok {
		return ofdgo.OutputFormat{}, fmt.Errorf("unsupported export format %s", value)
	}
	page, err := s.pageContent(index)
	if err != nil {
		return ofdgo.OutputFormat{}, err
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
		return format, renderer.RenderToJPEGContext(s.outputContext(), page, writer, &jpeg.Options{Quality: opts.jpegQuality})
	}
	return format, renderer.RenderToContext(s.outputContext(), page, writer, format.Value)
}

// exportDocument 导出文档为PDF、TXT、逐页打包ZIP、XPS或OXPS，复用渲染器指针并恢复临时参数
// 入参: value 导出格式, dpi 图片DPI, opts 扩展导出选项, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: ofdgo.OutputFormat 导出格式, error 错误信息
func (s *session) exportDocument(value string, dpi float64, opts exportOptions, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) (ofdgo.OutputFormat, error) {
	format, ok := exportFormat(value)
	if !ok {
		return ofdgo.OutputFormat{}, fmt.Errorf("unsupported export format %s", value)
	}
	if format.Value == "pdf" {
		return format, s.exportPDF(runtime, writer, indices...)
	}
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return ofdgo.OutputFormat{}, fmt.Errorf("ofd document is not opened")
	}
	if format.Value == "txt" {
		return format, s.Renderer.RenderToMultiPageTextContext(s.outputContext(), writer, indices...)
	}
	if format.Value == "xps" || format.Value == "oxps" {
		return format, s.exportXPS(format.Value, runtime, writer, indices...)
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

// exportPDF 导出文档为PDF
// 入参: runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportPDF(runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	ctx := s.outputContext()
	if s.sourceInput != nil && s.sourceFormat == "pdf" && s.editor == nil && len(indices) == 0 && s.Renderer.RenderAnnotations() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.Renderer.OnExportProgress != nil {
			if err := s.Renderer.OnExportProgress(0, len(s.doc.Pages.Page)); err != nil {
				return err
			}
		}
		_, err := ofdgo.Convert(ctx, s.sourceInput, writer, ofdgo.ConvertOptions{
			Runtime:       runtime,
			InputFormat:   "pdf",
			OutputFormat:  "pdf",
			Compression:   s.Renderer.Compression(),
			Compatibility: s.Renderer.Compatibility(),
		})
		if err == nil && s.Renderer.OnExportProgress != nil {
			err = s.Renderer.OnExportProgress(len(s.doc.Pages.Page), len(s.doc.Pages.Page))
		}
		if err == nil {
			err = ctx.Err()
		}
		return err
	}
	return s.Renderer.RenderToMultiPagePDFContext(ctx, writer, indices...)
}

// exportXPS 导出文档为XPS或OpenXPS
// 入参: formatValue 目标格式（xps或oxps）, runtime 共享运行时, writer 输出流, indices 零基页面索引，省略则全部
// 返回: error 错误信息
func (s *session) exportXPS(formatValue string, runtime *ofdgo.Runtime, writer io.Writer, indices ...int) error {
	if s == nil || s.Reader == nil || s.Renderer == nil || s.doc == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	ctx := s.outputContext()
	if s.sourceInput != nil && (s.sourceFormat == "xps" || s.sourceFormat == "oxps") && s.editor == nil && len(indices) == 0 && s.Renderer.RenderAnnotations() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.Renderer.OnExportProgress != nil {
			if err := s.Renderer.OnExportProgress(0, len(s.doc.Pages.Page)); err != nil {
				return err
			}
		}
		convertOpts := ofdgo.ConvertOptions{
			Runtime:       runtime,
			InputFormat:   s.sourceFormat,
			OutputFormat:  formatValue,
			Compression:   s.Renderer.Compression(),
			Compatibility: s.Renderer.Compatibility(),
		}
		if s.Reader.DocumentCount() > 1 {
			convertOpts.DocumentIndex = s.Reader.DocumentIndex()
			convertOpts.ExtractDocument = true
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
	if formatValue == "oxps" {
		return s.Renderer.RenderToMultiPageOpenXPSContext(ctx, writer, indices...)
	}
	return s.Renderer.RenderToMultiPageXPSContext(ctx, writer, indices...)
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
		DocumentIndex:  s.Reader.DocumentIndex(),
		Encryption:     s.encryptionInfo(),
		Version:        s.Reader.Version(),
		DocType:        s.Reader.DocType(),
		PageCount:      pageCount,
		Outlines:       s.doc.OutlineInfos(),
		Permissions:    s.permissionsInfo(),
		VPreferences:   cloneWebUIVPreferences(s.doc.VPreferences),
		Fonts:          []ofdgo.FontInfo{},
		Signatures:     []signatureInfo{},
		Pages:          []pageInfo{},
		DetailsPending: true,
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

// pageAnnotationPreviews 提取指定页面的交互注解预览及边界几何，支持Context取消
// 入参: ctx 取消Context, index 页面索引, page 页面内容, box 页面物理区域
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

// previewHooks 返回会话级别绑定的原生直通预览钩子配置
// 返回: renderPreviewHooks 预览钩子配置
func (s *session) previewHooks() renderPreviewHooks {
	if s == nil {
		return renderPreviewHooks{}
	}
	return renderPreviewHooks{
		imageURLPrefix:    s.imageURLPrefix,
		knownResource:     s.knownResource,
		readOnlyResources: s.readOnlyResources,
	}
}

// renderPage 按需生成预览及交互数据，复用渲染器指针并省略调用方已持有的资源字节
// 入参: index 页面索引, backend 后端组合, dpi 光栅分辨率, raster 光栅显示, preview 仅预览, known 已持有资源, rasterFormat 光栅编码格式, jpegQuality JPEG编码质量
// 返回: pageSVG 页面结果, error 渲染错误
func (s *session) renderPage(index int, backend string, dpi float64, raster, preview bool, known map[string]bool, rasterFormat string, jpegQuality int) (pageSVG, error) {
	page, err := s.renderPageWithOptions(index, backend, dpi, raster, preview, false, known, rasterFormat, jpegQuality)
	if err != nil {
		return pageSVG{}, err
	}
	if page.SVG == "" && len(page.SVGBytes) > 0 {
		page.SVG = string(page.SVGBytes)
	}
	return page, nil
}

// renderPageWithOptions 按需生成预览及交互数据，支持首屏延迟文本提取、快速无损PNG档及单调光栅资源键
// 入参: index 页面索引, backend 后端组合, dpi 光栅分辨率, raster 光栅显示, preview 仅预览, skipText 是否延迟文本提取, known 已持有资源, rasterFormat 光栅编码格式, jpegQuality JPEG编码质量
// 返回: pageSVG 页面结果, error 渲染错误
func (s *session) renderPageWithOptions(index int, backend string, dpi float64, raster, preview, skipText bool, known map[string]bool, rasterFormat string, jpegQuality int) (pageSVG, error) {
	return s.renderPageWithHooks(index, backend, dpi, raster, preview, skipText, known, rasterFormat, jpegQuality, s.previewHooks())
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
	for i, font := range resources.Fonts {
		keep[font.Name] = true
		if len(font.Data) > 0 {
			fonts[font.Name] = font.Data
		}
		if known[font.Name] || (hooks.knownResource != nil && hooks.knownResource(font.Name)) {
			resources.Fonts[i].Data = nil
		}
	}
	s.retainPageSVGFonts(fonts, keep)
	trustedSVG := resources.TrustedSVG || (hooks.imageURLPrefix != "" && len(resources.Fonts) == 0)
	if preview {
		return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, SVGBytes: svgBytes, TrustedSVG: trustedSVG, Fonts: resources.Fonts, Images: resources.Images}, nil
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
	return pageSVG{Index: index, Number: index + 1, ID: pageID, Width: box.W, Height: box.H, SVGBytes: svgBytes, TrustedSVG: trustedSVG, HasOpenAction: hasOpenAction, Links: links, Fonts: resources.Fonts, Images: resources.Images, Annotations: annotations}, nil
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
	if s.svgFontBytes <= sessionSVGFontCacheBytes {
		return
	}
	kept := s.svgFontOrder[:0]
	for _, name := range s.svgFontOrder {
		data, exists := s.svgFonts[name]
		if !exists {
			continue
		}
		if s.svgFontBytes > sessionSVGFontCacheBytes && !keep[name] && len(fonts[name]) == 0 {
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

// lockFontScan 获取字体扫描状态互斥锁
func (s *session) lockFontScan() {
	if s != nil && s.fontScanMu != nil {
		s.fontScanMu.Lock()
	}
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
// 入参: ctx 取消Context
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

// scanFontInfoBatch 为大文档批量统计字体，限制每次处理的页数与耗时并支持Context取消
// 入参: ctx 取消Context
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

// scanFontInfoAll 一次性完成全部剩余与待重算页面的字体用量统计，多核可用时并行扫描并支持Context取消
// 入参: ctx 取消Context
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
// 入参: ctx 取消Context, index 页面索引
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
	return encryptionInfo{Encrypted: info.Encrypted, Method: info.Method, Methods: info.Methods, Users: info.Users, Layers: info.Layers, PolicyRequired: info.PolicyRequired}
}

// outputContext 返回当前会话绑定的可取消Context，未设置时返回背景Context
// 返回: context.Context 操作Context
func (s *session) outputContext() context.Context {
	if s != nil && s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// attachmentInfos 按当前编辑态过滤并读取文档附件摘要
// 入参: ctx 取消Context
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
// 入参: ctx 取消Context
// 返回: documentDetails 文档补充信息, error 取消错误
func (s *session) detailsContext(ctx context.Context) (documentDetails, error) {
	if err := ctx.Err(); err != nil {
		return documentDetails{}, err
	}
	info := documentDetails{
		Permissions:  s.permissionsInfo(),
		VPreferences: cloneWebUIVPreferences(s.doc.VPreferences),
		Fonts:        []ofdgo.FontInfo{},
		Signatures:   []signatureInfo{},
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
// 入参: ctx 取消Context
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

// signatureInfosContext 在可取消Context中执行当前文档验签，取消时不缓存未完成状态
// 入参: ctx 取消Context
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
	if c.budget > 0 && size > c.budget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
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

// lock 获取渐进导入器独占通道锁，支持Context取消瞬间退出
// 入参: ctx 取消Context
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

// registerBgCancel 登记当前正在执行的后台转换取消句柄，若已有前台等待者或已关闭则立即中断
// 入参: cancel 后台转换取消回调
// 返回: uint64 取消句柄序号
func (p *pendingSource) registerBgCancel(cancel context.CancelFunc) uint64 {
	p.fgMu.Lock()
	p.bgSeq++
	seq := p.bgSeq
	p.bgCancel = cancel
	p.preempted.Store(false)
	if (p.foregroundWaiters.Load() > 0 || p.closed.Load()) && cancel != nil {
		if p.foregroundWaiters.Load() > 0 {
			p.preempted.Store(true)
		}
		cancel()
	}
	p.fgMu.Unlock()
	return seq
}

// clearBgCancel 注销指定序号的后台转换取消句柄
// 入参: seq 登记时返回的序号
func (p *pendingSource) clearBgCancel(seq uint64) {
	p.fgMu.Lock()
	if p.bgSeq == seq {
		p.bgCancel = nil
	}
	p.fgMu.Unlock()
}

// markClosed 标记渐进外部文档任务已关闭、立即中断在途后台转换并唤醒等待前台让步的Goroutine
func (p *pendingSource) markClosed() {
	p.closed.Store(true)
	p.fgMu.Lock()
	if p.bgCancel != nil {
		p.bgCancel()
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

// beginForeground 登记前台按需同步页面请求，等待数由0转1时立即抢占取消后台转换
func (p *pendingSource) beginForeground() {
	p.fgMu.Lock()
	if p.foregroundWaiters.Add(1) == 1 {
		p.fgDone = make(chan struct{})
		if p.bgCancel != nil {
			p.preempted.Store(true)
			p.bgCancel()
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

// waitForeground 等待所有前台按需同步请求结束，响应Context取消及任务关闭
// 入参: ctx 取消Context
// 返回: error 取消错误
func (p *pendingSource) waitForeground(ctx context.Context) error {
	for p.foregroundWaiters.Load() > 0 {
		if p.closed.Load() {
			return context.Canceled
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
	e.saveMu.Lock()
	snapshot := e.saveSnapshot
	e.saveSnapshot = nil
	e.saveMu.Unlock()
	return snapshot
}

// setSaveSnapshot 原子替换保存快照并释放此前尚未写出的旧快照
// 入参: snapshot 新保存快照
func (e *businessEngine) setSaveSnapshot(snapshot *ofdgo.Editor) {
	e.saveMu.Lock()
	previous := e.saveSnapshot
	e.saveSnapshot = snapshot
	e.saveMu.Unlock()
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
	e.editorFontOwner = nil
	e.editorFontFS = nil
	e.editorSourceFS = nil
	e.editorFontDirs = nil
	e.editorFontSynced = false
	if e.currentSession != nil && e.currentSession.editor == editor {
		e.currentSession.editor = nil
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

// clearSource 释放当前标签的未完成外部文档转换和输入
func (e *businessEngine) clearSource() {
	e.sourceWarnings = nil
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
		_ = pending.importer.Close()
		pending.importer = nil
	}
	if pending.input != nil {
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

// openSource 建立PDF、XPS或OpenXPS渐进索引，当前页转换由阅读请求触发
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
	pending := &pendingSource{lockCh: make(chan struct{}, 1), input: input, page: -1, progress: progressArg, font: fontArg, loadedFonts: make(map[string][]byte)}
	keep := false
	var password []byte
	defer func() { clear(password) }()
	defer func() {
		if !keep {
			input.Close()
			if pending.importer != nil {
				pending.importer.Close()
			}
		}
	}()
	fonts, err := e.fontsFromJS(args[1])
	if err != nil {
		return nil, err
	}
	if !isNilValue(args[2]) {
		password, err = e.bytesFromJS(args[2])
		if err != nil {
			return nil, err
		}
	}
	cancelSource := e.bindSourceOperation(pending)
	defer cancelSource()
	format, err := ofdgo.DetectFormat(input, ofdgo.WithCompatibility(e.compatibility))
	if err != nil {
		return nil, err
	}
	sources := []fs.FS{ofdgo.NewFontFS(fonts)}
	var lazyFontFS *ofdgo.FontFS
	if names := e.stringsFromJS(args[4]); len(names) != 0 {
		pending.fontNames = names
		lazyFontFS = ofdgo.NewLazyFontFS(names, func(name string) ([]byte, error) {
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
		if v := optionsArg.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
			importOpts.FallbackRasterDPI = v.Float()
		}
		if v := optionsArg.Get("compression"); !isNilValue(v) {
			if err := e.compressionFromJS(v, &importOpts.Compression); err != nil {
				return nil, err
			}
		}
	}
	importer, importErr := ofdgo.NewImporter(pending.operation, input, importOpts)
	if importErr != nil {
		return nil, importErr
	}
	if format == "pdf" && len(password) != 0 {
		if encErr := importer.SetEncryption(&ofdgo.EncryptionOptions{Password: password}); encErr != nil {
			_ = importer.Close()
			return nil, encErr
		}
	}
	pending.format = importer.InputFormat()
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
		RenderAnnotations: args[3].Bool(),
		RendererOptions:   sessionRendererOpts,
	}
	nextSession, err := newSession(reader, sessionOptions)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	e.clearSource()
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	_ = e.closeCurrentEditor()
	_ = e.currentSession.close()
	pending.syncGen = 1
	pending.navLoaded.Store(!importOpts.LazyNavigation)
	nextSession.sourceSyncGen.Store(1)
	nextSession.sourceFormat = pending.format
	nextSession.sourceFontNames = pending.fontNames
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
	if pending == nil || pending.lazyFontFS == nil || e.currentSession == nil {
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
	next.sourceFormat = previous.sourceFormat
	next.sourceFontNames = previous.sourceFontNames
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
		if pending.input != nil {
			_ = pending.input.Close()
		}
	} else {
		e.currentSession.input = pending.input
		e.currentSession.sourceInput = pending.input
		e.currentSession.sourceFormat = pending.format
	}
	pending.input = nil
	completed = true
	pending.importer.Close()
	e.source = nil
	e.sourceWarnings = warnings
	return warnings, nil
}

// syncCompletedEditorSource 将已完成后台物化的懒加载编辑器全量同步至当前编辑预览会话
// 入参: ctx 取消Context
// 返回: error 同步错误
func (e *businessEngine) syncCompletedEditorSource(ctx context.Context) error {
	if e.syncCompletedEditorSourceFast(ctx) {
		return nil
	}
	return e.syncCompletedEditorSourceReplace(ctx)
}

// syncCompletedEditorSourceFast 尝试原地将已完成物化的懒加载编辑器增量同步至当前预览阅读器
// 入参: ctx 取消Context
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
// 入参: ctx 取消Context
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
	case "ofdgoFontFaces", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoFontFace", "ofdgoCheckTextFont", "ofdgoImagePreview", "ofdgoGenerateVisualSeal", "ofdgoRemoveImageBackground",
		"ofdgoVerifySignatureTimestamp", "ofdgoVerifySignatureRevocation", "ofdgoParseSignatureSeal", "ofdgoPlanPrint", "ofdgoMemoryStats":
		return nil
	case "ofdgoDiscardObjects", "ofdgoExportObjects", "ofdgoCheckDocument", "ofdgoSourceContext", "ofdgoOpenSource", "ofdgoOpen", "ofdgoLoadSource", "ofdgoEditDocument", "ofdgoPageObjects", "ofdgoObjectDetail", "ofdgoConfigure", "ofdgoSetCompatibility", "ofdgoDocumentInfo", "ofdgoPageInfos", "ofdgoSVGFontData", "ofdgoRenderBackends", "ofdgoOutputFormats", "ofdgoExportFormats", "ofdgoParsePageRange", "ofdgoMatchFontFiles", "ofdgoOutlineLinks", "ofdgoDestinationView", "ofdgoDocumentNavigation", "ofdgoInvoices", "ofdgoRenderPage", "ofdgoPageText", "ofdgoSearchPage", "ofdgoSearchPages", "ofdgoPagesText", "ofdgoOpenLinks", "ofdgoDiscardPrint", "ofdgoDiscardSave", "ofdgoSaveDocument", "ofdgoDetectFormat", "ofdgoSetBatchFonts", "ofdgoConvertFile", "ofdgoConvertBatch", "ofdgoPackFiles", "ofdgoLoadImport", "ofdgoClearImport", "ofdgoCreateDocument", "ofdgoImportImages", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPrintSideImage", "ofdgoPrintHTML", "ofdgoPrintPDF", "ofdgoOFDEntrySignatureProtected":
		return nil
	default:
		return ofdgo.ErrIncompleteDocument
	}
}

// bindSourceOperation 更新取消Context并保留转换阶段，时间片检查不重置进度
// 入参: pending 当前转换任务
// 返回: func() 退出时释放派生取消Context的清理函数
func (e *businessEngine) bindSourceOperation(pending *pendingSource) func() {
	return e.bindSourceContext(pending, e.operationContext())
}

// bindSourceContext 为渐进外部文档任务绑定指定取消Context与当次进度回调
// 入参: pending 当前转换任务, baseCtx 本次请求的取消Context
// 返回: func() 退出时释放派生取消Context的清理函数
func (e *businessEngine) bindSourceContext(pending *pendingSource, baseCtx context.Context) func() {
	if pending.operation != nil && pending.operation.cancel != nil {
		pending.operation.cancel()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)
	progress := e.editorOperationProgress(pending.progress)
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

// prepareSource 为页面读取、定位和后台加载绑定转换Context，不隐式补全文档
// 入参: name 命令名称, args 命令参数
// 返回: func() 退出时释放派生取消Context的清理函数, error 转换或取消错误
func (e *businessEngine) prepareSource(name string, args []platformValue) (func(), error) {
	if e.source == nil {
		return nil, nil
	}
	switch name {
	case "ofdgoLoadSource", "ofdgoRenderPage", "ofdgoPageText", "ofdgoSearchPage", "ofdgoSearchPages", "ofdgoPagesText", "ofdgoOpenLinks", "ofdgoOutlineLinks", "ofdgoDocumentNavigation", "ofdgoDestinationView":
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
	case "ofdgoRenderPage", "ofdgoPageText":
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
// 入参: ctx 取消Context, index 零基页面索引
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
	backendName := cmp.Or(optionalString(settings.Get("backend")), "default")
	backends, err := ofdgo.NewRenderBackends(backendName)
	if err != nil {
		return nil, err
	}
	fontFS, err := e.resolveBatchFonts(args[7])
	if err != nil {
		return nil, err
	}
	dpi := 150.0
	if value := settings.Get("dpi"); value.Type() == platformTypeNumber {
		dpi = value.Float()
	}
	convertCtx := e.newOutputContext(args[6])
	defer convertCtx.cancel()
	options := ofdgo.ConvertOptions{
		Runtime:         e.runtime,
		OutputFormat:    settings.Get("format").String(),
		PageRange:       optionalString(settings.Get("pages")),
		Pool:            e.conversionPool,
		SkipUnchanged:   true,
		Backends:        &backends,
		Compatibility:   e.compatibility,
		RendererOptions: []ofdgo.RendererOption{ofdgo.WithDPI(dpi)},
		OnProgress: func(progress ofdgo.ConvertProgress) error {
			return awaitExport(convertCtx, args[4], progress.Stage, progress.Completed, progress.Total)
		},
	}
	if value := settings.Get("compatibility"); !isNilValue(value) {
		compat, err := e.compatibilityFromJS(value)
		if err != nil {
			return nil, err
		}
		options.Compatibility = compat
	}
	if value := settings.Get("fontMode"); value.Type() == platformTypeNumber {
		mode := value.Int()
		if mode < 0 || mode > int(ofdgo.FontExternal) {
			return nil, fmt.Errorf("invalid font mode")
		}
		options.FontMode = ofdgo.FontMode(mode)
	}
	if value := settings.Get("compression"); !isNilValue(value) {
		if err := e.compressionFromJS(value, &options.Compression); err != nil {
			return nil, err
		}
	}
	if value := settings.Get("documentIndex"); value.Type() == platformTypeNumber {
		options.DocumentIndex = value.Int()
	}
	if value := settings.Get("versionId"); value.Type() == platformTypeString {
		options.VersionID = value.String()
	}
	if value := settings.Get("primaryVersion"); value.Type() == platformTypeBoolean {
		options.PrimaryVersion = value.Bool()
	}
	if value := settings.Get("extractDocument"); value.Type() == platformTypeBoolean {
		options.ExtractDocument = value.Bool()
	}
	if value := settings.Get("strict"); value.Type() == platformTypeBoolean {
		options.Strict = value.Bool()
	}
	if value := settings.Get("fallbackRasterDPI"); value.Type() == platformTypeNumber {
		options.FallbackRasterDPI = value.Float()
	}
	if value := settings.Get("skipUnchanged"); value.Type() == platformTypeBoolean {
		options.SkipUnchanged = value.Bool()
	}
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
	if value := settings.Get("credentials"); !isNilValue(value) {
		credentials, err := e.credentialsFromJS(value)
		if err != nil {
			return nil, err
		}
		defer clear(credentials.Password)
		options.Credentials = &credentials
		options.PasswordUTF8 = true
	}
	var format ofdgo.OutputFormat
	for _, item := range ofdgo.OutputFormats() {
		if item.Value == options.OutputFormat {
			format = item
		}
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
	reader := &browserReaderAt{read: args[0], checkpoint: args[6], size: int64(args[1].Float())}
	defer reader.Close()
	input, err := ofdgo.NewInput(reader, reader.size)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	report, err := ofdgo.Convert(convertCtx, input, writer, options)
	if err != nil {
		return nil, err
	}
	if report.Unchanged && report.Bytes == 0 {
		return report, nil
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
	if len(args) > 4 && !isNilValue(args[4]) {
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
	if len(args) > 3 && !isNilValue(args[3]) {
		credentials, err := e.credentialsFromJS(args[3])
		if err != nil {
			return nil, err
		}
		defer clear(credentials.Password)
		options.ReaderOptions = append(options.ReaderOptions, ofdgo.WithCredentials(credentials))
	}
	reader, err := ofdgo.NewReaderContext(e.operationContext(), input, options.ReaderOptions...)
	if err != nil {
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
	e.currentSession = nextSession
	nextSession.input = input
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
	if len(args) > 0 && !isNilValue(args[0]) {
		fonts, err := e.fontsFromJS(args[0])
		if err != nil {
			return nil, err
		}
		var extra []fs.FS
		if e.source != nil && e.source.lazyFontFS != nil {
			extra = append(extra, e.source.lazyFontFS)
		}
		if err := e.currentSession.setFonts(fonts, extra...); err != nil {
			return nil, err
		}
		if e.currentEditor != nil {
			e.syncEditorFontFS(e.currentEditor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
		}
	}
	if len(args) > 1 && args[1].Type() == platformTypeBoolean && e.currentSession.Renderer.RenderAnnotations() != args[1].Bool() {
		e.currentSession.Renderer.SetRenderAnnotations(args[1].Bool())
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
	return e.currentSession.summary(nil), nil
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
				e.currentSession = nextSession
				return map[string]any{"reloaded": true, "doc": nextSession.summary(nil)}, nil
			}
			_ = reader.Close()
		}
	}
	s.Reader.SetCompatibility(opts)
	s.Renderer.SetCompatibility(opts)
	s.Renderer.ClearCache()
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
		}
		if attachErr != "" {
			out["attachmentError"] = attachErr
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
		return map[string]any{"fonts": e.currentSession.fontInfos, "fontCount": len(e.currentSession.fontInfos), "detailsPending": false}, nil
	}
	return e.currentSession.detailsContext(e.operationContext())
}

// documentImages 读取当前文档的原始图片目录
// 入参: args 浏览器参数
// 返回: any 图片目录, error 读取错误
func (e *businessEngine) documentImages(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) != 0 {
		return e.currentSession.Reader.Image(e.operationContext(), args[0].String())
	}
	return e.currentSession.Reader.Images(e.operationContext())
}

// exportImages 分块保存单幅原始图片或图片归档
// 入参: args 图片标识和写出回调，空标识保存全部
// 返回: any 文件类型, error 读写错误
func (e *businessEngine) exportImages(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[1], ctx: e.operationContext()}, 1<<20)
	mime := "application/octet-stream"
	if id := args[0].String(); id != "" {
		input, err := e.currentSession.Reader.OpenImage(e.operationContext(), id)
		if err != nil {
			return nil, err
		}
		defer input.Close()
		if _, err := io.Copy(writer, input); err != nil {
			return nil, err
		}
	} else {
		mime = "application/zip"
		if err := e.currentSession.Reader.WriteImagesZIP(e.operationContext(), writer); err != nil {
			return nil, err
		}
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": mime}), nil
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
	if len(data) > 64<<20 {
		return request, fmt.Errorf("invoice request exceeds size limit")
	}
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
// 入参: ctx 取消Context, request 已核对当前文档状态的操作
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
// 入参: ctx 取消Context, editor 事务编辑器, request 发票请求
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
// 入参: ctx 取消Context, editor 事务编辑器, request 操作参数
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
// 入参: ctx 取消Context, editor 事务编辑器, request 批次及原始来源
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
	if len(request.Operations) == 0 || len(request.Operations) > 256 {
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
	hasSet, hasPatch := false, false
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
			models[operation.Index], hasSet = true, true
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
	if hasSet && hasPatch {
		return result, fmt.Errorf("invoice batch cannot mix model and raw field updates")
	}
	var changes []ofdgo.InvoiceFieldChange
	for _, operation := range request.Operations {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		switch operation.Operation {
		case "set":
			data, err = ofdgo.UpdateInvoiceXML(ctx, data, operation.Index, operation.Invoice)
		case "patch":
			changes = append(changes, operation.Changes...)
		}
		if err != nil {
			return result, err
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
// 入参: ctx 取消Context, index 零基页面索引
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
	objectsMode := parseRenderObjectsMode(args, skipText)
	known := make(map[string]bool)
	for i := 4; i < min(len(args), 6); i++ {
		parseKnownResourceArg(args[i], known)
	}
	if _, err := e.currentSession.setBackend(backend); err != nil {
		return DirectRenderPageResult{}, err
	}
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
	links, err := e.linkResults(page.Links)
	if err != nil {
		return DirectRenderPageResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DirectRenderPageResult{}, err
	}
	fonts := make([]DirectRenderFont, len(page.Fonts))
	for i, font := range page.Fonts {
		entry := DirectRenderFont{Name: font.Name, Weight: font.Weight, Style: font.Style}
		if len(args) > 4 && !known[font.Name] && (hooks.knownResource == nil || !hooks.knownResource(font.Name)) {
			entry.HasData = true
			if len(font.Data) > 0 {
				entry.Data = font.Data
			} else {
				entry.Data = e.currentSession.svgFontLookup(font.Name)
			}
		} else if len(args) <= 4 && len(font.Data) > 0 {
			entry.Data = font.Data
		}
		fonts[i] = entry
	}
	images := make([]DirectRenderImage, len(page.Images))
	for i, image := range page.Images {
		images[i] = DirectRenderImage{Name: image.Name, MIME: image.MIME, Bytes: image.Data}
	}
	return DirectRenderPageResult{
		OK:              true,
		Index:           page.Index,
		Number:          page.Number,
		ID:              page.ID,
		Width:           page.Width,
		Height:          page.Height,
		PreviewOnly:     preview,
		TrustedSVG:      page.TrustedSVG,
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
	}, nil
}

// renderPage 渲染OFD页面
// 入参: args 页面索引、后端组合、DPI、光栅开关、已持有字体和图片、仅预览开关、可选调度优先级、可选光栅格式、JPEG质量、延迟文本开关及对象模式
// 返回: any 页面SVG结果, error 错误信息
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
	result := map[string]any{
		"previewOnly": typed.PreviewOnly,
		"annotations": typed.AnnotationsJSON,
		"index":       typed.Index,
		"number":      typed.Number,
		"id":          typed.ID,
		"width":       typed.Width,
		"height":      typed.Height,
		"svg":         typed.SVGBytes,
		"links":       typed.Links,
		"fonts":       fonts,
		"images":      images,
		"text":        typed.TextJSON,
	}
	if typed.TrustedSVG {
		result["trustedSvg"] = true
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

// pageTextResult 按页并发只读提取页面文字与注解预览几何，支持Context取消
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

// pagesText 在单次Context中提取闭区间页面原文，支持取消
// 入参: args 起始页、结束页及可选取消检查回调
// 返回: any 合并后的页面原文, error 提取或取消错误
func (e *businessEngine) pagesText(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	count := len(e.currentSession.doc.Pages.Page)
	if count == 0 {
		return "", nil
	}
	start, end := 0, count-1
	if len(args) > 0 && !isNilValue(args[0]) {
		start = max(0, args[0].Int())
	}
	if len(args) > 1 && !isNilValue(args[1]) {
		end = min(count-1, args[1].Int())
	}
	ctx := e.currentSession.outputContext()
	if len(args) > 2 && args[2].Type() == platformTypeFunction {
		operation := e.newOutputContext(args[2])
		defer operation.cancel()
		ctx = operation
	}
	var parts []string
	for page := start; page <= end; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := e.prepareSourceText(ctx, page); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, err := e.currentSession.pageTextStringContext(ctx, page)
		if err != nil {
			return nil, err
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return strings.Join(parts, "\n"), nil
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
	var results []pageSearchMatch
	if e.source == nil {
		var pending []int
		flushPending := func() error {
			if len(pending) == 0 || len(results) >= limit {
				pending = pending[:0]
				return nil
			}
			err := e.currentSession.Renderer.SearchTextWithOptions(ctx, query, options, func(page int, match ofdgo.TextMatch) error {
				results = append(results, pageSearchMatch{TextMatch: match, Page: page})
				if len(results) >= limit {
					return io.EOF
				}
				return nil
			}, pending...)
			pending = pending[:0]
			if err != nil && err != io.EOF {
				return err
			}
			return nil
		}
		for page := start; page < start+count; page++ {
			if e.currentSession.cachedPageText(page) == nil && !e.currentSession.hasCachedPage(page) {
				pending = append(pending, page)
				continue
			}
			if err := flushPending(); err != nil {
				return nil, err
			}
			if len(results) >= limit {
				break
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
		if err := flushPending(); err != nil {
			return nil, err
		}
		return results, ctx.Err()
	}
	for page := start; page < start+count; page++ {
		if err := e.prepareSourceText(e.currentSession.outputContext(), page); err != nil {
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
	writer := bufio.NewWriterSize(exportWriter{write: args[writerIndex], ctx: exportSess.outputContext()}, 1<<20)
	format, err := exportSess.exportPage(args[0].Int(), args[1].String(), args[2].Float(), opts, writer)
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"label": format.Label,
		"mime":  format.MIME,
	}), nil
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
	writer := bufio.NewWriterSize(exportWriter{write: args[writerIndex], ctx: exportCtx}, 1<<20)
	format, err := exportSess.exportDocument(args[0].String(), args[1].Float(), opts, e.runtime, writer, indices...)
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"label": format.Label,
		"mime":  format.MIME,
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
	var compression ofdgo.CompressionOptions
	var transparent bool
	var hasTransparent bool
	var mergeOpts ofdgo.SVGPathMergeOptions
	var hasMerge bool
	if hasOptions {
		compression = current.Renderer.Compression()
		if err := e.compressionFromJS(optionsArg, &compression); err != nil {
			return nil, 0, -1, exportOptions{}, nil, err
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
		if v := optionsArg.Get("svgPathMerge"); !isNilValue(v) {
			var mergeErr error
			mergeOpts, mergeErr = svgPathMergeFromJS(v)
			if mergeErr != nil {
				return nil, 0, -1, exportOptions{}, nil, mergeErr
			}
			hasMerge = true
		}
	}
	renderer, _, err := current.rendererForBackend(backend)
	if err != nil {
		return nil, 0, -1, exportOptions{}, nil, err
	}
	prevCompression := renderer.Compression()
	prevTransparent := renderer.TransparentBackground()
	prevPathMerge := renderer.SVGPathMerge()
	if hasOptions {
		renderer.SetCompression(compression)
		if hasTransparent {
			renderer.SetTransparentBackground(transparent)
		}
		if hasMerge {
			renderer.SetSVGPathMerge(mergeOpts)
		}
	}
	restore := func() {
		renderer.SetCompression(prevCompression)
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
		Reader:       current.Reader,
		Renderer:     renderer,
		ctx:          ctx,
		sourceInput:  current.sourceInput,
		sourceFormat: current.sourceFormat,
		fontFS:       current.fontFS,
		doc:          current.doc,
		pageCache:    current.pageCache,
		editor:       current.editor,
	}
	cleanup := func() {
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

// editorSummary 获取当前编辑文档状态
// 返回: editorInfo 文档信息
func (e *businessEngine) editorSummary() editorInfo {
	return e.editorSummaryWithFocus(nil)
}

// editorSummaryWithFocus 获取当前编辑文档状态并仅精算指定可视页的能力位
// 入参: focusPages 需精确计算页面能力的可视页码列表
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryWithFocus(focusPages []int) editorInfo {
	e.currentSession.revision = e.currentEditor.Revision()
	return e.editorSummaryPagesWithFocus(nil, focusPages)
}

// editorState 获取编辑器完整状态，供增量摘要基准失配后重新同步
// 入参: args 浏览器参数
// 返回: any 完整文档与编辑状态, error 未进入编辑状态
func (e *businessEngine) editorState(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	return e.editorSummary(), nil
}

// editorSummaryPages 获取完整编辑状态或指定页面的增量状态
// 入参: indexes 增量页码，nil表示完整状态
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryPages(indexes []int) editorInfo {
	return e.editorSummaryPagesWithFocus(indexes, nil)
}

// editorSummaryPagesWithFocus 获取完整或增量编辑状态，全书摘要仅精算可视1至2页能力其余页乐观懒填充
// 入参: indexes 增量页码，nil表示完整状态, focusPages 当前可视页码列表
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryPagesWithFocus(indexes []int, focusPages []int) editorInfo {
	info := editorInfo{
		documentInfo:     e.currentSession.summary(indexes),
		Revision:         e.currentEditor.Revision(),
		CanUndo:          e.currentEditor.CanUndo(),
		CanRedo:          e.currentEditor.CanRedo(),
		PendingSource:    e.currentEditor != nil && e.currentEditor.HasPendingSource(),
		Changes:          e.currentEditor.Changes(),
		Incremental:      indexes != nil,
		DetailsUnchanged: indexes != nil && e.currentSession.detailsUnchanged,
		BaseRevision:     e.currentSession.baseRevision,
	}
	if !e.currentSession.doc.Permissions.Edit {
		info.EditWarnings = append(info.EditWarnings, "原文件声明不允许编辑")
	}
	if slices.ContainsFunc(e.currentSession.Reader.OFD().DocBody, func(body ofdgo.DocBody) bool { return body.Signatures != "" }) {
		info.EditWarnings = append(info.EditWarnings, "修改文档可能使原签名失效")
	}
	capCount := len(info.Pages)
	if indexes == nil {
		capCount = info.PageCount
	}
	info.PageCapabilities = make([]uint, capCount)
	if e.currentSession.doc.CommonData.DefaultCS == 0 {
		fullMask := e.pageCapabilityMask(ofdgo.PageCapabilities{Insert: true, Copy: true, Delete: true, Move: true, Resize: true})
		for i := range info.PageCapabilities {
			info.PageCapabilities[i] = fullMask
		}
	} else if capCount > 0 {
		ctx := e.operationContext()
		totalPages := info.PageCount
		if len(e.currentSession.pageCapCache) != totalPages {
			e.currentSession.pageCapCache = make([]uint, totalPages)
		}
		if indexes != nil {
			pageIndexes := make([]int, len(info.Pages))
			for i := range info.Pages {
				pageIndexes[i] = info.Pages[i].Index
			}
			if capabilities, err := e.currentEditor.PageCapabilitiesBatchContext(ctx, pageIndexes); err == nil {
				for i := 0; i < len(capabilities) && i < len(info.PageCapabilities); i++ {
					mask := e.pageCapabilityMask(capabilities[i])
					info.PageCapabilities[i] = mask
					if idx := pageIndexes[i]; idx >= 0 && idx < len(e.currentSession.pageCapCache) {
						e.currentSession.pageCapCache[idx] = mask | pageCapabilityValidBit
					}
				}
			}
		} else {
			defaultInsert := false
			if cs, err := e.currentSession.Reader.ColorSpace(ctx, strconv.FormatUint(e.currentSession.doc.CommonData.DefaultCS, 10)); err == nil && cs != nil {
				defaultInsert = cs.Type == "" || strings.EqualFold(cs.Type, "RGB")
			}
			defaultMask := e.pageCapabilityMask(ofdgo.PageCapabilities{Insert: defaultInsert, Copy: true, Delete: true, Move: true, Resize: true})
			for i := range capCount {
				if cached := e.currentSession.pageCapCache[i]; cached&pageCapabilityValidBit != 0 {
					info.PageCapabilities[i] = cached &^ pageCapabilityValidBit
					continue
				}
				info.PageCapabilities[i] = defaultMask
			}
			targets := focusPages
			if len(targets) == 0 {
				targets = []int{0}
			}
			seen := make(map[int]bool, len(targets))
			var pendingIndexes []int
			for _, idx := range targets {
				if idx < 0 || idx >= capCount || seen[idx] {
					continue
				}
				seen[idx] = true
				if e.currentSession.pageCapCache[idx]&pageCapabilityValidBit == 0 {
					pendingIndexes = append(pendingIndexes, idx)
				}
			}
			if len(pendingIndexes) > 0 {
				if capabilities, err := e.currentEditor.PageCapabilitiesBatchContext(ctx, pendingIndexes); err == nil {
					for i := 0; i < len(capabilities) && i < len(pendingIndexes); i++ {
						mask := e.pageCapabilityMask(capabilities[i])
						idx := pendingIndexes[i]
						info.PageCapabilities[idx] = mask
						e.currentSession.pageCapCache[idx] = mask | pageCapabilityValidBit
					}
				}
			}
		}
	}
	return info
}

// pageCapabilityMask 按插入、复制、删除、移动和尺寸的固定顺序编码页面能力，避免重复传输字段名
// 入参: capability 页面能力
// 返回: uint 能力位标记
func (e *businessEngine) pageCapabilityMask(capability ofdgo.PageCapabilities) uint {
	var mask uint
	for i, enabled := range [...]bool{capability.Insert, capability.Copy, capability.Delete, capability.Move, capability.Resize} {
		if enabled {
			mask |= 1 << i
		}
	}
	return mask
}

// restoreEditor 撤销或重做并更新预览
// 入参: redo 是否重做
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) restoreEditor(redo bool) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	apply := e.currentEditor.Undo
	if redo {
		apply = e.currentEditor.Redo
	}
	if !apply() {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// withEditor 在需要并发保护时短持编辑器只读锁执行回调
// 入参: fn 编辑器只读回调
func (e *businessEngine) withEditor(fn func()) {
	if e.editorLock != nil {
		e.editorLock.Lock()
		defer e.editorLock.Unlock()
	}
	fn()
}

// editorObjects 提供编辑画布的对象范围、文字排版及原始图片边界
// 入参: index 页面索引, text 页面文字
// 返回: []any 对象区域, error 错误信息
func (e *businessEngine) editorObjects(index int, text *ofdgo.PageText) ([]any, error) {
	objects := []any{}
	if e.currentEditor == nil || !e.currentSession.editing {
		return objects, nil
	}
	ctx := e.operationContext()
	var page *ofdgo.PageContent
	var info map[string]ofdgo.ObjectInfo
	var stamps []ofdgo.SignatureStampCapability
	var revision uint64
	var err error
	e.withEditor(func() {
		if !reflect.DeepEqual(e.currentEditor.Backends(), e.currentSession.Renderer.Backends()) {
			e.currentEditor.SetRenderBackends(e.currentSession.Renderer.Backends())
		}
		revision = e.currentEditor.Revision()
		page, err = e.currentEditor.PageContext(ctx, index)
		if err != nil {
			return
		}
		info, err = e.currentEditor.PageObjectInfo(index)
		if err != nil {
			return
		}
		stamps, err = e.currentEditor.PageSignatureStampCapabilities(index)
	})
	if err != nil {
		return nil, err
	}
	type editorTemplateMembers struct {
		id         string
		normID     string
		tplPage    ofdgo.Page
		members    []ofdgo.CompositeMember
		fontLookup func(string) string
	}
	var templateGroups []editorTemplateMembers
	if len(page.Template) > 0 && e.currentSession.doc != nil && len(e.currentSession.doc.CommonData.TemplatePage) > 0 {
		tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
		seenTemplates := make(map[string]bool, len(page.Template))
		for order := range 3 {
			for _, ref := range page.Template {
				normID := normalizeTemplateID(ref.TemplateID)
				if normID == "" || seenTemplates[normID] {
					continue
				}
				tpl, ok := tplDefs[normID]
				if !ok || templateLayerOrder(ref, tpl) != order {
					continue
				}
				seenTemplates[normID] = true
				templateGroups = append(templateGroups, editorTemplateMembers{id: ref.TemplateID, normID: normID, tplPage: ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}})
			}
		}
	}
	var missingTemplates []int
	for i := range templateGroups {
		if members, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, templateGroups[i].normID); ok {
			templateGroups[i].members = members
		} else {
			missingTemplates = append(missingTemplates, i)
		}
	}
	if len(missingTemplates) > 0 {
		e.withEditor(func() {
			for _, tplIdx := range missingTemplates {
				if err = ctx.Err(); err != nil {
					return
				}
				group := &templateGroups[tplIdx]
				if members, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, group.normID); ok {
					group.members = members
					continue
				}
				members, tplErr := e.currentEditor.CompositeObjectsContext(ctx, index, ofdgo.ObjectPath{Template: group.id})
				if tplErr != nil {
					if ctx.Err() != nil || errors.Is(tplErr, context.Canceled) || errors.Is(tplErr, context.DeadlineExceeded) {
						err = tplErr
						return
					}
					continue
				}
				e.currentSession.editorObjCache.setTemplateMembers(revision, group.normID, members)
				group.members = members
			}
		})
		if err != nil {
			return nil, err
		}
	}
	sessionPage, _ := e.currentSession.pageContent(index)
	if sessionPage == nil {
		sessionPage = page
	}
	defer e.currentSession.Renderer.BindPageResources(sessionPage)()
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	pageBasePath := ""
	if e.currentSession.doc != nil && index >= 0 && index < len(e.currentSession.doc.Pages.Page) {
		pageBasePath = e.currentSession.Reader.ResPath(e.currentSession.doc.Pages.Page[index].BaseLoc)
	}
	pageResDigest := resFilesDigestBase(e.currentSession.Reader, pageBasePath, sessionPage.PageRes)
	renderAnnots := e.currentSession.Renderer.RenderAnnotations()
	if cachedSnapshot, hit := e.currentSession.editorObjCache.getPageSnapshot(index, revision, renderAnnots, pageBox, pageResDigest); hit {
		return cachedSnapshot, nil
	}
	prevCache := e.currentSession.editorObjCache.get(index, pageBox, pageResDigest)
	nextCache := &editorPageObjectCache{pageBox: pageBox, pageResDigest: pageResDigest, entries: make(map[string]editorCachedGeometry)}
	var docResComputed bool
	var docResDigest [32]byte
	getDocResDigest := func() [32]byte {
		if !docResComputed {
			docResComputed = true
			if cachedDigest, hit := e.currentSession.editorObjCache.getDocResDigest(revision); hit {
				docResDigest = cachedDigest
				return docResDigest
			}
			if e.currentSession.doc != nil {
				paths := make([]string, 0, len(e.currentSession.doc.CommonData.PublicRes)+len(e.currentSession.doc.CommonData.DocumentRes))
				paths = append(paths, e.currentSession.doc.CommonData.PublicRes...)
				paths = append(paths, e.currentSession.doc.CommonData.DocumentRes...)
				docResDigest = resFilesDigest(e.currentSession.Reader, paths)
				e.currentSession.editorObjCache.setDocResDigest(revision, docResDigest)
			}
		}
		return docResDigest
	}
	type resolvedDrawParamEntry struct {
		param *ofdgo.DrawParam
		ok    bool
	}
	drawParams := make(map[string]resolvedDrawParamEntry)
	resolveDrawParam := func(id string) (*ofdgo.DrawParam, bool, error) {
		if id == "" {
			return nil, true, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if cached, exists := drawParams[id]; exists {
			return cached.param, cached.ok, nil
		}
		param, ok := e.currentSession.Renderer.ResolvedDrawParam(id)
		drawParams[id] = resolvedDrawParamEntry{param: param, ok: ok}
		return param, ok, nil
	}
	computeDrawDigest := func(layerDP, objDP string, clips *ofdgo.Clips) ([32]byte, bool, bool, error) {
		clipDPs, hasClipText := appendClipDrawParams(nil, clips)
		if layerDP == "" && objDP == "" && len(clipDPs) == 0 {
			return [32]byte{}, hasClipText, true, nil
		}
		if len(clipDPs) == 0 {
			if cached, hit := e.currentSession.editorObjCache.getDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}); hit {
				return cached.digest, hasClipText, cached.ok, nil
			}
		}
		lp, lpOK, dpErr := resolveDrawParam(layerDP)
		if dpErr != nil {
			return [32]byte{}, false, false, dpErr
		}
		if !lpOK {
			if len(clipDPs) == 0 {
				e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{ok: false})
			}
			return [32]byte{}, hasClipText, false, nil
		}
		op, opOK, dpErr := resolveDrawParam(objDP)
		if dpErr != nil {
			return [32]byte{}, false, false, dpErr
		}
		if !opOK {
			if len(clipDPs) == 0 {
				e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{ok: false})
			}
			return [32]byte{}, hasClipText, false, nil
		}
		h := sha256.New()
		_, _ = h.Write([]byte(layerDP))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(objDP))
		_, _ = h.Write([]byte{0})
		writeDrawParamHash(h, "L", lp)
		writeDrawParamHash(h, "O", op)
		for _, dp := range clipDPs {
			cp, cpOK, clipErr := resolveDrawParam(dp)
			if clipErr != nil {
				return [32]byte{}, false, false, clipErr
			}
			if !cpOK {
				return [32]byte{}, hasClipText, false, nil
			}
			_, _ = h.Write([]byte(dp))
			_, _ = h.Write([]byte{0})
			writeDrawParamHash(h, "C", cp)
		}
		var out [32]byte
		h.Sum(out[:0])
		if len(clipDPs) == 0 {
			e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{digest: out, ok: true})
		}
		return out, hasClipText, true, nil
	}
	textBoxes := make(map[string]ofdgo.Box)
	for _, run := range text.Runs {
		for _, box := range run.Boxes {
			if box.W <= 0 || box.H <= 0 {
				continue
			}
			prev, exists := textBoxes[run.ID]
			if !exists {
				textBoxes[run.ID] = box
				continue
			}
			x, y := math.Min(prev.X, box.X), math.Min(prev.Y, box.Y)
			textBoxes[run.ID] = ofdgo.Box{X: x, Y: y, W: math.Max(prev.X+prev.W, box.X+box.W) - x, H: math.Max(prev.Y+prev.H, box.Y+box.H) - y}
		}
	}
	type pendingTableSnapshot struct {
		table  ofdgo.Table
		frame  ofdgo.Box
		matrix ofdgo.Matrix
		layout ofdgo.TableLayout
	}
	var tableCandidates []string
	for _, layer := range page.Content.Layer {
		for _, object := range layer.Objects {
			if object.Type == "CompositeObject" && object.CompositeObject != nil && object.CompositeObject.Clips == nil {
				if id, ok := graphicObjectID(object); ok {
					tableCandidates = append(tableCandidates, id)
				}
			}
		}
	}
	var tableSnapshots map[string]pendingTableSnapshot
	if len(tableCandidates) > 0 {
		var tableSnapErr error
		e.withEditor(func() {
			for i, cid := range tableCandidates {
				if i&63 == 0 {
					if tableSnapErr = ctx.Err(); tableSnapErr != nil {
						return
					}
				}
				if table, local, matrix, layout, tableErr := e.currentEditor.TableSnapshot(index, cid); tableErr == nil {
					if _, richErr := e.currentEditor.RichText(index, cid); richErr != nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						if tableSnapshots == nil {
							tableSnapshots = make(map[string]pendingTableSnapshot)
						}
						tableSnapshots[cid] = pendingTableSnapshot{table: table, frame: local, matrix: matrix, layout: layout}
					}
				}
			}
		})
		if tableSnapErr != nil {
			return nil, tableSnapErr
		}
	}
	type pendingEditorItem struct {
		item   map[string]any
		object ofdgo.GraphicObject
		id     string
		paint  bool
		scale  float64
	}
	var pending []pendingEditorItem
	for _, layer := range page.Content.Layer {
		for order, object := range layer.Objects {
			if order&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			id, ok := graphicObjectID(object)
			if !ok {
				continue
			}
			capability := info[id].Capabilities
			var box ofdgo.Box
			var contours []ofdgo.ObjectContour
			objDrawParam := ""
			var objClips *ofdgo.Clips
			cacheable := false
			needDocRes := false
			tableSnap, isTable := tableSnapshots[id]
			if !isTable {
				switch object.Type {
				case "PathObject":
					objDrawParam = object.PathObject.DrawParam
					objClips = object.PathObject.Clips
					cacheable = true
				case "ImageObject":
					objDrawParam = object.ImageObject.DrawParam
					objClips = object.ImageObject.Clips
					cacheable = true
				case "CompositeObject":
					objDrawParam = object.CompositeObject.DrawParam
					objClips = object.CompositeObject.Clips
					cacheable = true
					needDocRes = true
				}
			}
			var drawDigest [32]byte
			var curDocRes [32]byte
			if cacheable {
				var drawNeedDoc, drawOK bool
				var dpErr error
				drawDigest, drawNeedDoc, drawOK, dpErr = computeDrawDigest(layer.DrawParam, objDrawParam, objClips)
				if dpErr != nil {
					return nil, dpErr
				}
				if !drawOK {
					cacheable = false
				} else {
					needDocRes = needDocRes || drawNeedDoc
					if needDocRes {
						curDocRes = getDocResDigest()
					}
				}
			}
			cachedEntry, cacheHit := editorCachedGeometry{}, false
			if cacheable && prevCache != nil {
				if entry, exists := prevCache.entries[id]; exists && entry.layerDrawParam == layer.DrawParam && entry.drawDigest == drawDigest && (!needDocRes || (entry.hasDocRes && entry.docResDigest == curDocRes)) && equalGraphicObjectGeometry(entry.object, object) {
					cachedEntry, cacheHit = entry, true
				}
			}
			var geomErr error
			if isTable {
				box = tableSnap.matrix.TransformBox(tableSnap.frame)
			} else {
				switch object.Type {
				case "TextObject":
					box = textBoxes[id]
				default:
					if cacheHit {
						box, contours = cachedEntry.box, cachedEntry.contours
					} else {
						box, contours, geomErr = e.currentSession.Renderer.ObjectGeometryContext(ctx, object, layer.DrawParam)
						if geomErr == nil && hasOffset {
							if box.W > 0 && box.H > 0 {
								box.X += offsetX
								box.Y += offsetY
							}
							contours = translateContours(contours, offsetX, offsetY)
						}
					}
				}
			}
			if geomErr != nil {
				if ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded) {
					return nil, geomErr
				}
				continue
			}
			if box.W > 0 && box.H > 0 {
				position := info[id].Position
				item := map[string]any{"id": id, "type": object.Type, "x": box.X, "y": box.Y, "width": box.W, "height": box.H, "order": order, "position": position.Index, "count": position.Count, "container": position.Container, "angle": objectAngle(object),
					"capabilities": e.editorCapabilities(capability, object.Type)}
				scale := 1.0
				if object.Type == "PathObject" {
					scale = e.editorPathScale(*object.PathObject)
				}
				outlineCached, hasOutlineCached := "", false
				var frameBoxCached ofdgo.Box
				var frameMatrixCached ofdgo.Matrix
				hasFrameCached, frameChecked := false, false
				if object.Type == "PathObject" {
					path := object.PathObject
					kind, geometry := path.Shape()
					if capability.Update && (kind == "" || kind == ofdgo.ShapeRectangle || kind == ofdgo.ShapeEllipse) {
						if frameKind, box, matrix := path.ShapeFrame(); frameKind != "" && (kind == "" || !shapeMatrixUpright(matrix)) {
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(box), "matrix": e.editorMatrix(matrix)}
							kind = ""
						}
					}
					if kind != "" && capability.Update {
						if hasOffset {
							geometry.X += offsetX
							geometry.Y += offsetY
						}
						item["shape"] = string(kind)
						item["geometry"] = map[string]any{"x": geometry.X, "y": geometry.Y, "width": geometry.W, "height": geometry.H}
					} else if item["oriented"] == nil {
						if cacheHit && cachedEntry.hasOutline {
							item["outline"] = cachedEntry.outline
							outlineCached, hasOutlineCached = cachedEntry.outline, true
						} else if outline, err := e.currentSession.Renderer.PathOutline(*path); err == nil {
							if hasOffset {
								outline = translateSVGPath(outline, offsetX, offsetY)
							}
							item["outline"] = outline
							outlineCached, hasOutlineCached = outline, true
						}
						if cacheHit && cachedEntry.frameCached {
							frameBoxCached, frameMatrixCached, hasFrameCached, frameChecked = cachedEntry.frameBox, cachedEntry.frameMatrix, cachedEntry.hasFrame, true
						} else if boundary, bErr := ofdgo.ParseBox(path.Boundary); bErr == nil {
							matrix := ofdgo.TranslationMatrix(boundary.X, boundary.Y).Multiply(ofdgo.NewMatrix(path.CTM))
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							if localBox, ok := pathContourFrame(matrix, contours); ok {
								frameBoxCached, frameMatrixCached, hasFrameCached = localBox, matrix, true
							}
							frameChecked = true
						}
						if hasFrameCached {
							item["frame"] = map[string]any{"box": e.editorBox(frameBoxCached), "matrix": e.editorMatrix(frameMatrixCached)}
						}
					}
				}
				if cacheable {
					nextCache.entries[id] = editorCachedGeometry{object: object, layerDrawParam: layer.DrawParam, drawDigest: drawDigest, hasDocRes: needDocRes, docResDigest: curDocRes, box: box, contours: contours, outline: outlineCached, hasOutline: hasOutlineCached, frameBox: frameBoxCached, frameMatrix: frameMatrixCached, hasFrame: hasFrameCached, frameCached: frameChecked}
				}
				if !isTable && (object.Type == "PathObject" || object.Type == "ImageObject" || object.Type == "CompositeObject") {
					paths := make([]any, len(contours))
					for i, contour := range contours {
						paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
					}
					item["contours"] = paths
				}
				if object.Type == "ImageObject" && capability.Update {
					full, err := object.ImageObject.ImageBounds()
					if err != nil {
						return nil, err
					}
					if hasOffset {
						full.X += offsetX
						full.Y += offsetY
					}
					item["imageBounds"] = e.editorBox(full)
				}
				if object.Type == "ImageObject" {
					item["imageResource"] = object.ImageObject.ResourceID
				}
				if object.Type == "TextObject" {
					item["bounds"] = e.editorBox(box)
					value, layout := object.TextObject.TextLayout()
					item["text"], item["font"], item["fontName"], item["size"] = value, object.TextObject.Font, e.pageFontName(index, object.TextObject.Font), object.TextObject.Size
					item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
					item["letterSpacing"] = layout.LetterSpacing
					item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
					if capability.Reflow {
						frame, err := object.TextObject.TextFrame()
						if err != nil {
							return nil, err
						}
						boundary, _ := ofdgo.ParseBox(object.TextObject.Boundary)
						matrix := ofdgo.TranslationMatrix(boundary.X+offsetX, boundary.Y+offsetY).Multiply(ofdgo.NewMatrix(object.TextObject.CTM))
						inverse, _ := matrix.Invert()
						local := inverse.TransformBox(box)
						width := math.Max(object.TextObject.Size, local.X+local.W)
						if capability.LayoutKnown {
							item["paragraphWidth"] = frame.W
							width = frame.W
						}
						frame = ofdgo.Box{W: width, H: math.Max(object.TextObject.Size, local.Y+local.H)}
						item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix)}
						if capability.LayoutKnown {
							bounds := matrix.TransformBox(frame)
							item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
						}
					}
					if codes := object.TextObject.TextCode; len(codes) > 1 {
						first, _ := strconv.ParseFloat(codes[0].Y, 64)
						second, _ := strconv.ParseFloat(codes[1].Y, 64)
						item["lineHeight"] = second - first
					}
				}
				pending = append(pending, pendingEditorItem{item: item, object: object, id: id, paint: capability.Paint, scale: scale})
				objects = append(objects, item)
			}
		}
	}
	if len(nextCache.entries) > 0 {
		e.currentSession.editorObjCache.set(index, nextCache)
	} else {
		e.currentSession.editorObjCache.delete(index)
	}
	type pendingTemplateItem struct {
		item       map[string]any
		member     ofdgo.CompositeMember
		templateID string
		fontLookup func(string) string
	}
	var pendingTemplates []pendingTemplateItem
	for i := range templateGroups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := &templateGroups[i]
		if len(group.members) == 0 {
			continue
		}
		group.fontLookup = e.templateFontLookup(ctx, revision, group.id, group.tplPage)
		key := "template:" + url.QueryEscape(group.id)
		for memberIdx, member := range group.members {
			item, buildErr := e.buildCompositeMemberBase(index, key, memberIdx, member, offsetX, offsetY, hasOffset, shift, group.id, group.id, group.fontLookup)
			if buildErr != nil {
				return nil, buildErr
			}
			if item != nil {
				pendingTemplates = append(pendingTemplates, pendingTemplateItem{item: item, member: member, templateID: group.id, fontLookup: group.fontLookup})
				objects = append(objects, item)
			}
		}
	}
	if len(pending) > 0 || len(pendingTemplates) > 0 {
		var appearErr error
		e.withEditor(func() {
			for i, entry := range pending {
				if i&63 == 0 {
					if appearErr = ctx.Err(); appearErr != nil {
						return
					}
				}
				e.editorAppearance(entry.item, entry.object, entry.paint, entry.scale)
				if entry.object.Type == "CompositeObject" {
					if tableSnap, isTable := tableSnapshots[entry.id]; isTable {
						e.editorTable(entry.item, entry.object, tableSnap.table, index, tableSnap.frame, tableSnap.matrix, tableSnap.layout)
					} else if value, richErr := e.currentEditor.RichText(index, entry.id); richErr == nil {
						if local, matrix, frameErr := e.currentEditor.RichTextFrame(index, entry.id); frameErr == nil {
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							e.editorRichText(entry.item, entry.object, value, index, local, matrix)
						}
					}
				}
			}
			for i, entry := range pendingTemplates {
				if i&63 == 0 {
					if appearErr = ctx.Err(); appearErr != nil {
						return
					}
				}
				e.editorAppearance(entry.item, entry.member.Object, entry.member.Capabilities.Paint, entry.member.StrokeScale)
				if entry.member.Object.Type == "CompositeObject" && entry.member.Object.CompositeObject != nil {
					if value, frame, matrix, richErr := e.currentEditor.CompositeRichText(index, entry.member); richErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichText(entry.item, entry.member.Object, value, index, frame, matrix)
					}
				}
			}
		})
		if appearErr != nil {
			return nil, appearErr
		}
	}
	for _, entry := range pendingTemplates {
		if entry.item["richText"] != nil {
			if fontID, ok := entry.item["font"].(string); ok {
				entry.item["fontName"] = e.resolveFontName(index, entry.templateID, fontID, entry.fontLookup)
			}
		}
	}
	annotations, err := e.currentSession.Reader.PageAnnotationsContext(ctx, page.ID)
	if err != nil {
		return nil, err
	}
	for _, annotation := range annotations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if annotation.Visible != nil && !*annotation.Visible {
			continue
		}
		var appearanceObjects []ofdgo.GraphicObject
		var appearanceBoundary string
		if annotation.Appearance != nil {
			appearanceObjects = annotation.Appearance.Objects
			appearanceBoundary = annotation.Appearance.Boundary
		}
		box, contours, err := e.currentSession.Renderer.AnnotationGeometryContext(ctx, annotation)
		if err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		}
		hasVisibleAppearance := annotationHasVisibleAppearance(appearanceObjects)
		capabilities := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasVisibleAppearance}
		if err != nil {
			capabilities["transform"], capabilities["arrange"], capabilities["children"] = false, false, false
			capabilities["reason"], capabilities["reasonCode"] = err.Error(), "invalidObject"
		}
		if box.W <= 0 || box.H <= 0 {
			box, _ = ofdgo.ParseBox(appearanceBoundary)
		}
		if hasOffset {
			if box.W > 0 && box.H > 0 {
				box.X += offsetX
				box.Y += offsetY
			}
			contours = translateContours(contours, offsetX, offsetY)
		}
		paths := make([]any, len(contours))
		for i, contour := range contours {
			paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
		}
		alpha, mixed := 255, false
		for i, object := range appearanceObjects {
			value := graphicObjectAlpha(object)
			current := 255
			if value != nil {
				current = *value
			}
			if i == 0 {
				alpha = current
			} else if current != alpha {
				mixed = true
			}
		}
		annotAngle := 0.0
		if len(appearanceObjects) > 0 {
			annotAngle = objectAngle(appearanceObjects[0])
			for _, obj := range appearanceObjects[1:] {
				if math.Abs(objectAngle(obj)-annotAngle) > 0.05 {
					annotAngle = 0
					break
				}
			}
		}
		item := map[string]any{"id": "annotation:" + annotation.ID, "type": "Annotation", "annotationType": annotation.Type,
			"x": box.X, "y": box.Y, "width": box.W, "height": box.H, "angle": annotAngle, "remark": annotation.Remark, "creator": annotation.Creator,
			"alpha": alpha, "alphaMixed": mixed, "capabilities": capabilities}
		if len(appearanceObjects) == 0 && strings.TrimSpace(annotation.Remark) != "" {
			item["note"] = true
		} else {
			item["contours"] = paths
			if !hasVisibleAppearance {
				item["passive"] = true
			}
		}
		objects = append(objects, item)
	}
	for _, item := range stamps {
		box := item.Stamp.Bounds()
		if item.Stamp.ID == "" || item.Stamp.SignatureID == "" || box.W <= 0 || box.H <= 0 {
			continue
		}
		if hasOffset {
			box.X += offsetX
			box.Y += offsetY
		}
		objects = append(objects, map[string]any{"id": item.Stamp.ObjectID(), "type": "Signature", "x": box.X, "y": box.Y, "width": box.W, "height": box.H,
			"capabilities": e.editorCapabilities(item.Capabilities, "Signature")})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.currentSession.editorObjCache.setPageSnapshot(index, revision, renderAnnots, pageBox, pageResDigest, objects)
	return objects, nil
}

// editorObjectsLite 基于PageHitObjectsContext零深拷贝构建编辑画布轻量拾取热区，不计算轮廓或全页能力
// 入参: index 零基页面索引
// 返回: []any 轻量对象列表, error 提取或取消错误
func (e *businessEngine) editorObjectsLite(index int) ([]any, error) {
	objects := []any{}
	if e.currentEditor == nil || e.currentSession == nil || !e.currentSession.editing {
		return objects, nil
	}
	ctx := e.operationContext()
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, err
	}
	var hits []ofdgo.PageHitObject
	var stamps []ofdgo.SignatureStampCapability
	var err error
	hasSig := e.currentSession.hasSignatureCandidates()
	e.withEditor(func() {
		hits, err = e.currentEditor.PageHitObjectsContext(ctx, index)
		if err != nil {
			return
		}
		if hasSig {
			stamps, err = e.currentEditor.PageSignatureStampCapabilities(index)
		}
	})
	if err != nil {
		return nil, err
	}
	sessionPage, pageErr := e.currentSession.pageContent(index)
	if pageErr != nil {
		return nil, pageErr
	}
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	objects = make([]any, 0, len(hits)+len(stamps))
	for i, hit := range hits {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !hit.Visible || hit.ID == "" || hit.Boundary.W <= 0 || hit.Boundary.H <= 0 {
			continue
		}
		x := hit.Boundary.X + offsetX
		y := hit.Boundary.Y + offsetY
		w := hit.Boundary.W
		h := hit.Boundary.H
		item := map[string]any{
			"id":           hit.ID,
			"type":         hit.Type,
			"x":            x,
			"y":            y,
			"width":        w,
			"height":       h,
			"box":          map[string]any{"x": x, "y": y, "width": w, "height": h},
			"layer":        hit.Layer,
			"order":        hit.Order,
			"angle":        hitObjectAngle(hit),
			"alpha":        hit.Alpha,
			"canEdit":      true,
			"canResize":    true,
			"canRotate":    true,
			"canDelete":    true,
			"capabilities": liteObjectCapabilities(hit.Type),
			"lite":         true,
		}
		if hit.Type == "TextObject" {
			item["text"] = hit.Text
			item["font"] = hit.Font
			item["size"] = hit.Size
		} else if hit.Type == "ImageObject" && hit.ResourceID != "" {
			item["imageResource"] = hit.ResourceID
		}
		objects = append(objects, item)
	}
	if sessionPage != nil && sessionPage.ID != "" {
		annotations, annotErr := e.currentSession.Reader.PageAnnotationsContext(ctx, sessionPage.ID)
		if annotErr != nil {
			return nil, annotErr
		}
		for _, annotation := range annotations {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if annotation.Visible != nil && !*annotation.Visible {
				continue
			}
			var box ofdgo.Box
			hasAppearance := false
			if annotation.Appearance != nil {
				box, _ = ofdgo.ParseBox(annotation.Appearance.Boundary)
				hasAppearance = len(annotation.Appearance.Objects) > 0
			}
			x, y := box.X, box.Y
			if box.W > 0 && box.H > 0 {
				x += offsetX
				y += offsetY
			}
			annotCaps := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasAppearance}
			item := map[string]any{
				"id":             "annotation:" + annotation.ID,
				"type":           "Annotation",
				"annotationType": annotation.Type,
				"x":              x,
				"y":              y,
				"width":          box.W,
				"height":         box.H,
				"box":            map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
				"angle":          0.0,
				"remark":         annotation.Remark,
				"creator":        annotation.Creator,
				"canEdit":        true,
				"canResize":      true,
				"canRotate":      true,
				"canDelete":      true,
				"capabilities":   annotCaps,
				"lite":           true,
			}
			if !hasAppearance && strings.TrimSpace(annotation.Remark) != "" {
				item["note"] = true
			}
			objects = append(objects, item)
		}
	}
	for _, stamp := range stamps {
		box := stamp.Stamp.Bounds()
		if stamp.Stamp.ID == "" || stamp.Stamp.SignatureID == "" || box.W <= 0 || box.H <= 0 {
			continue
		}
		x := box.X + offsetX
		y := box.Y + offsetY
		objects = append(objects, map[string]any{
			"id":           stamp.Stamp.ObjectID(),
			"type":         "Signature",
			"x":            x,
			"y":            y,
			"width":        box.W,
			"height":       box.H,
			"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
			"canEdit":      stamp.Capabilities.Update,
			"canResize":    stamp.Capabilities.Transform,
			"canRotate":    stamp.Capabilities.Transform,
			"canDelete":    stamp.Capabilities.Delete,
			"capabilities": e.editorCapabilities(stamp.Capabilities, "Signature"),
			"lite":         true,
		})
	}
	return objects, nil
}

// pageObjects 按需提取单页编辑对象列表，默认返回轻量拾取热区，lite=false时回退完整精算
// 入参: args 页面索引与可选lite布尔开关
// 返回: any 页面对象集合, error 提取或取消错误
func (e *businessEngine) pageObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 || args[0].Type() != platformTypeNumber {
		return nil, fmt.Errorf("missing page index")
	}
	index := args[0].Int()
	lite := true
	if len(args) > 1 && args[1].Type() == platformTypeBoolean {
		lite = args[1].Bool()
	}
	ctx := e.operationContext()
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, err
	}
	if lite {
		objects, err := e.editorObjectsLite(index)
		if err != nil {
			return nil, err
		}
		return map[string]any{"index": index, "lite": true, "objects": objects}, nil
	}
	text, err := e.currentSession.pageText(index)
	if err != nil {
		return nil, err
	}
	objects, err := e.editorObjects(index, text)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(objects))
	for i, raw := range objects {
		if m, ok := raw.(map[string]any); ok {
			copied := make(map[string]any, len(m)+1)
			for k, v := range m {
				copied[k] = v
			}
			copied["lite"] = false
			out[i] = copied
		} else {
			out[i] = raw
		}
	}
	return map[string]any{"index": index, "lite": false, "objects": out}, nil
}

// parseTargetObjectIDs 从单字符串或字符串数组参数中提取去重保序的目标对象标识列表
// 入参: value 平台参数值
// 返回: []string 目标对象标识列表
func (e *businessEngine) parseTargetObjectIDs(value platformValue) []string {
	if isNilValue(value) {
		return nil
	}
	var raw []string
	if value.Type() == platformTypeString {
		if id := value.String(); id != "" {
			raw = []string{id}
		}
	} else {
		raw = e.stringsFromJS(value)
	}
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// objectDetail 仅对指定的1至N个对象按需执行单对象精算，返回完整编辑能力、轮廓、样式与外观
// 入参: args 页面索引与目标对象ID或ID数组
// 返回: any 完整对象详情列表, error 提取或取消错误
func (e *businessEngine) objectDetail(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 || args[0].Type() != platformTypeNumber {
		return nil, fmt.Errorf("missing object detail arguments")
	}
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := args[0].Int()
	ids := e.parseTargetObjectIDs(args[1])
	if len(ids) == 0 {
		return map[string]any{"index": index, "objects": []any{}}, nil
	}
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, err
	}
	var page *ofdgo.PageContent
	var revision uint64
	var pageErr error
	e.withEditor(func() {
		if !reflect.DeepEqual(e.currentEditor.Backends(), e.currentSession.Renderer.Backends()) {
			e.currentEditor.SetRenderBackends(e.currentSession.Renderer.Backends())
		}
		revision = e.currentEditor.Revision()
		page, pageErr = e.currentEditor.PageContext(ctx, index)
	})
	if pageErr != nil {
		return nil, pageErr
	}
	sessionPage, _ := e.currentSession.pageContent(index)
	if sessionPage == nil {
		sessionPage = page
	}
	defer e.currentSession.Renderer.BindPageResources(sessionPage)()
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	type locatedPageObj struct {
		layer  ofdgo.Layer
		order  int
		object ofdgo.GraphicObject
	}
	var targetPlain map[string]locatedPageObj
	needPlain := false
	needAnnot := false
	needTemplate := false
	needSignature := false
	for _, id := range ids {
		switch {
		case strings.HasPrefix(id, "annotation:"):
			needAnnot = true
		case strings.HasPrefix(id, "template:"):
			needTemplate = true
		case strings.HasPrefix(id, "signature:"):
			needSignature = true
		default:
			needPlain = true
		}
	}
	if needPlain {
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			if !strings.HasPrefix(id, "annotation:") && !strings.HasPrefix(id, "template:") && !strings.HasPrefix(id, "signature:") {
				want[id] = true
			}
		}
		targetPlain = make(map[string]locatedPageObj, len(want))
		for _, layer := range page.Content.Layer {
			for order, object := range layer.Objects {
				if id, ok := graphicObjectID(object); ok && want[id] {
					targetPlain[id] = locatedPageObj{layer: layer, order: order, object: object}
				}
			}
		}
	}
	var textBoxes map[string]ofdgo.Box
	loadTextBoxes := func() error {
		if textBoxes != nil {
			return nil
		}
		text, err := e.currentSession.pageText(index)
		if err != nil {
			return err
		}
		textBoxes = make(map[string]ofdgo.Box)
		for _, run := range text.Runs {
			for _, box := range run.Boxes {
				if box.W <= 0 || box.H <= 0 {
					continue
				}
				prev, exists := textBoxes[run.ID]
				if !exists {
					textBoxes[run.ID] = box
					continue
				}
				x, y := math.Min(prev.X, box.X), math.Min(prev.Y, box.Y)
				textBoxes[run.ID] = ofdgo.Box{X: x, Y: y, W: math.Max(prev.X+prev.W, box.X+box.W) - x, H: math.Max(prev.Y+prev.H, box.Y+box.H) - y}
			}
		}
		return nil
	}
	var annotsByID map[string]ofdgo.Annotation
	if needAnnot {
		annots, err := e.currentSession.Reader.PageAnnotationsContext(ctx, page.ID)
		if err != nil {
			return nil, err
		}
		annotsByID = make(map[string]ofdgo.Annotation, len(annots))
		for _, a := range annots {
			annotsByID[a.ID] = a
		}
	}
	var stampsByID map[string]ofdgo.SignatureStampCapability
	if needSignature {
		var stamps []ofdgo.SignatureStampCapability
		var stampErr error
		e.withEditor(func() {
			stamps, stampErr = e.currentEditor.PageSignatureStampCapabilities(index)
		})
		if stampErr != nil {
			return nil, stampErr
		}
		stampsByID = make(map[string]ofdgo.SignatureStampCapability, len(stamps))
		for _, st := range stamps {
			if st.Stamp.ID != "" && st.Stamp.SignatureID != "" {
				stampsByID[st.Stamp.ObjectID()] = st
			}
		}
	}
	var tplDefs map[string]ofdgo.TemplatePage
	if needTemplate && e.currentSession.doc != nil {
		tplDefs = make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
	}
	details := make([]any, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(id, "annotation:") {
			annotID := strings.TrimPrefix(id, "annotation:")
			annotation, ok := annotsByID[annotID]
			if !ok || (annotation.Visible != nil && !*annotation.Visible) {
				continue
			}
			var appearanceObjects []ofdgo.GraphicObject
			var appearanceBoundary string
			if annotation.Appearance != nil {
				appearanceObjects = annotation.Appearance.Objects
				appearanceBoundary = annotation.Appearance.Boundary
			}
			box, contours, geomErr := e.currentSession.Renderer.AnnotationGeometryContext(ctx, annotation)
			if geomErr != nil && (ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded)) {
				return nil, geomErr
			}
			hasVisibleAppearance := annotationHasVisibleAppearance(appearanceObjects)
			capabilities := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasVisibleAppearance}
			if geomErr != nil {
				capabilities["transform"], capabilities["arrange"], capabilities["children"] = false, false, false
				capabilities["reason"], capabilities["reasonCode"] = geomErr.Error(), "invalidObject"
			}
			if box.W <= 0 || box.H <= 0 {
				box, _ = ofdgo.ParseBox(appearanceBoundary)
			}
			if hasOffset {
				if box.W > 0 && box.H > 0 {
					box.X += offsetX
					box.Y += offsetY
				}
				contours = translateContours(contours, offsetX, offsetY)
			}
			paths := make([]any, len(contours))
			for i, contour := range contours {
				paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
			}
			alpha, mixed := 255, false
			for i, obj := range appearanceObjects {
				value := graphicObjectAlpha(obj)
				current := 255
				if value != nil {
					current = *value
				}
				if i == 0 {
					alpha = current
				} else if current != alpha {
					mixed = true
				}
			}
			annotAngle := 0.0
			if len(appearanceObjects) > 0 {
				annotAngle = objectAngle(appearanceObjects[0])
				for _, obj := range appearanceObjects[1:] {
					if math.Abs(objectAngle(obj)-annotAngle) > 0.05 {
						annotAngle = 0
						break
					}
				}
			}
			item := map[string]any{
				"id":             id,
				"type":           "Annotation",
				"annotationType": annotation.Type,
				"x":              box.X,
				"y":              box.Y,
				"width":          box.W,
				"height":         box.H,
				"angle":          annotAngle,
				"remark":         annotation.Remark,
				"creator":        annotation.Creator,
				"alpha":          alpha,
				"alphaMixed":     mixed,
				"capabilities":   capabilities,
				"lite":           false,
			}
			if len(appearanceObjects) == 0 && strings.TrimSpace(annotation.Remark) != "" {
				item["note"] = true
			} else {
				item["contours"] = paths
				if !hasVisibleAppearance {
					item["passive"] = true
				}
			}
			details = append(details, item)
			continue
		}
		if strings.HasPrefix(id, "signature:") {
			st, ok := stampsByID[id]
			if !ok {
				continue
			}
			box := st.Stamp.Bounds()
			if box.W <= 0 || box.H <= 0 {
				continue
			}
			if hasOffset {
				box.X += offsetX
				box.Y += offsetY
			}
			details = append(details, map[string]any{
				"id":           id,
				"type":         "Signature",
				"x":            box.X,
				"y":            box.Y,
				"width":        box.W,
				"height":       box.H,
				"capabilities": e.editorCapabilities(st.Capabilities, "Signature"),
				"lite":         false,
			})
			continue
		}
		if strings.HasPrefix(id, "template:") {
			rest := strings.TrimPrefix(id, "template:")
			rawTpl, memberPart, found := strings.Cut(rest, "/")
			if !found {
				continue
			}
			tplID, unescErr := url.QueryUnescape(rawTpl)
			if unescErr != nil {
				continue
			}
			memberIdx, idxErr := strconv.Atoi(memberPart)
			if idxErr != nil || memberIdx < 0 {
				continue
			}
			normID := normalizeTemplateID(tplID)
			tpl, hasTpl := tplDefs[normID]
			if !hasTpl {
				continue
			}
			var members []ofdgo.CompositeMember
			var memErr error
			if cached, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, normID); ok {
				members = cached
			} else {
				e.withEditor(func() {
					members, memErr = e.currentEditor.CompositeObjectsContext(ctx, index, ofdgo.ObjectPath{Template: tplID})
					if memErr == nil {
						e.currentSession.editorObjCache.setTemplateMembers(revision, normID, members)
					}
				})
				if memErr != nil {
					if ctx.Err() != nil || errors.Is(memErr, context.Canceled) || errors.Is(memErr, context.DeadlineExceeded) {
						return nil, memErr
					}
					continue
				}
			}
			if memberIdx >= len(members) {
				continue
			}
			member := members[memberIdx]
			fontLookup := e.templateFontLookup(ctx, revision, tplID, ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			item, buildErr := e.buildCompositeMemberBase(index, "template:"+rawTpl, memberIdx, member, offsetX, offsetY, hasOffset, shift, tplID, tplID, fontLookup)
			if buildErr != nil {
				return nil, buildErr
			}
			if item == nil {
				continue
			}
			e.withEditor(func() {
				e.editorAppearance(item, member.Object, member.Capabilities.Paint, member.StrokeScale)
				if member.Object.Type == "CompositeObject" && member.Object.CompositeObject != nil {
					if value, frame, matrix, richErr := e.currentEditor.CompositeRichText(index, member); richErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichText(item, member.Object, value, index, frame, matrix)
					}
				}
			})
			if item["richText"] != nil {
				if fontID, ok := item["font"].(string); ok {
					item["fontName"] = e.resolveFontName(index, tplID, fontID, fontLookup)
				}
			}
			item["lite"] = false
			details = append(details, item)
			continue
		}
		loc, ok := targetPlain[id]
		if !ok {
			continue
		}
		var objInfo ofdgo.ObjectInfo
		var infoErr error
		var isTable bool
		var tableVal ofdgo.Table
		var tableFrame ofdgo.Box
		var tableMatrix ofdgo.Matrix
		var tableLayout ofdgo.TableLayout
		e.withEditor(func() {
			objInfo, infoErr = e.currentEditor.ObjectInfoContext(ctx, index, id)
			if infoErr != nil {
				return
			}
			if loc.object.Type == "CompositeObject" && loc.object.CompositeObject != nil && loc.object.CompositeObject.Clips == nil {
				if t, local, mat, lay, tErr := e.currentEditor.TableSnapshot(index, id); tErr == nil {
					if _, richErr := e.currentEditor.RichText(index, id); richErr != nil {
						if hasOffset {
							mat = shift.Multiply(mat)
						}
						isTable, tableVal, tableFrame, tableMatrix, tableLayout = true, t, local, mat, lay
					}
				}
			}
		})
		if infoErr != nil {
			if ctx.Err() != nil || errors.Is(infoErr, context.Canceled) || errors.Is(infoErr, context.DeadlineExceeded) {
				return nil, infoErr
			}
			continue
		}
		capability := objInfo.Capabilities
		position := objInfo.Position
		object := loc.object
		var box ofdgo.Box
		var contours []ofdgo.ObjectContour
		var geomErr error
		if isTable {
			box = tableMatrix.TransformBox(tableFrame)
		} else if object.Type == "TextObject" {
			if err := loadTextBoxes(); err != nil {
				return nil, err
			}
			box = textBoxes[id]
		} else {
			box, contours, geomErr = e.currentSession.Renderer.ObjectGeometryContext(ctx, object, loc.layer.DrawParam)
			if geomErr == nil && hasOffset {
				if box.W > 0 && box.H > 0 {
					box.X += offsetX
					box.Y += offsetY
				}
				contours = translateContours(contours, offsetX, offsetY)
			}
		}
		if geomErr != nil {
			if ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded) {
				return nil, geomErr
			}
			continue
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		item := map[string]any{
			"id":           id,
			"type":         object.Type,
			"x":            box.X,
			"y":            box.Y,
			"width":        box.W,
			"height":       box.H,
			"order":        loc.order,
			"position":     position.Index,
			"count":        position.Count,
			"container":    position.Container,
			"angle":        objectAngle(object),
			"capabilities": e.editorCapabilities(capability, object.Type),
			"lite":         false,
		}
		scale := 1.0
		if object.Type == "PathObject" {
			scale = e.editorPathScale(*object.PathObject)
			path := object.PathObject
			kind, geometry := path.Shape()
			if capability.Update && (kind == "" || kind == ofdgo.ShapeRectangle || kind == ofdgo.ShapeEllipse) {
				if frameKind, fBox, matrix := path.ShapeFrame(); frameKind != "" && (kind == "" || !shapeMatrixUpright(matrix)) {
					if hasOffset {
						matrix = shift.Multiply(matrix)
					}
					item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(fBox), "matrix": e.editorMatrix(matrix)}
					kind = ""
				}
			}
			if kind != "" && capability.Update {
				if hasOffset {
					geometry.X += offsetX
					geometry.Y += offsetY
				}
				item["shape"] = string(kind)
				item["geometry"] = map[string]any{"x": geometry.X, "y": geometry.Y, "width": geometry.W, "height": geometry.H}
			} else if item["oriented"] == nil {
				if outline, outErr := e.currentSession.Renderer.PathOutline(*path); outErr == nil {
					if hasOffset {
						outline = translateSVGPath(outline, offsetX, offsetY)
					}
					item["outline"] = outline
				}
				if boundary, bErr := ofdgo.ParseBox(path.Boundary); bErr == nil {
					matrix := ofdgo.TranslationMatrix(boundary.X, boundary.Y).Multiply(ofdgo.NewMatrix(path.CTM))
					if hasOffset {
						matrix = shift.Multiply(matrix)
					}
					if localBox, ok := pathContourFrame(matrix, contours); ok {
						item["frame"] = map[string]any{"box": e.editorBox(localBox), "matrix": e.editorMatrix(matrix)}
					}
				}
			}
		}
		if !isTable && (object.Type == "PathObject" || object.Type == "ImageObject" || object.Type == "CompositeObject") {
			paths := make([]any, len(contours))
			for i, contour := range contours {
				paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
			}
			item["contours"] = paths
		}
		if object.Type == "ImageObject" && capability.Update {
			full, imgErr := object.ImageObject.ImageBounds()
			if imgErr != nil {
				return nil, imgErr
			}
			if hasOffset {
				full.X += offsetX
				full.Y += offsetY
			}
			item["imageBounds"] = e.editorBox(full)
		}
		if object.Type == "ImageObject" {
			item["imageResource"] = object.ImageObject.ResourceID
		}
		if object.Type == "TextObject" {
			item["bounds"] = e.editorBox(box)
			value, layout := object.TextObject.TextLayout()
			item["text"], item["font"], item["fontName"], item["size"] = value, object.TextObject.Font, e.pageFontName(index, object.TextObject.Font), object.TextObject.Size
			item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
			item["letterSpacing"] = layout.LetterSpacing
			item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
			if capability.Reflow {
				frame, frameErr := object.TextObject.TextFrame()
				if frameErr != nil {
					return nil, frameErr
				}
				boundary, _ := ofdgo.ParseBox(object.TextObject.Boundary)
				matrix := ofdgo.TranslationMatrix(boundary.X+offsetX, boundary.Y+offsetY).Multiply(ofdgo.NewMatrix(object.TextObject.CTM))
				inverse, _ := matrix.Invert()
				local := inverse.TransformBox(box)
				width := math.Max(object.TextObject.Size, local.X+local.W)
				if capability.LayoutKnown {
					item["paragraphWidth"] = frame.W
					width = frame.W
				}
				frame = ofdgo.Box{W: width, H: math.Max(object.TextObject.Size, local.Y+local.H)}
				item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix)}
				if capability.LayoutKnown {
					bounds := matrix.TransformBox(frame)
					item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
				}
			}
			if codes := object.TextObject.TextCode; len(codes) > 1 {
				first, _ := strconv.ParseFloat(codes[0].Y, 64)
				second, _ := strconv.ParseFloat(codes[1].Y, 64)
				item["lineHeight"] = second - first
			}
		}
		e.withEditor(func() {
			e.editorAppearance(item, object, capability.Paint, scale)
			if object.Type == "CompositeObject" {
				if isTable {
					e.editorTable(item, object, tableVal, index, tableFrame, tableMatrix, tableLayout)
				} else if value, richErr := e.currentEditor.RichText(index, id); richErr == nil {
					if local, matrix, frameErr := e.currentEditor.RichTextFrame(index, id); frameErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichText(item, object, value, index, local, matrix)
					}
				}
			}
		})
		details = append(details, item)
	}
	return map[string]any{"index": index, "objects": details}, nil
}

// changeAnnotations 修改注解说明、平移或删除同页注解，复用会话历史与预览
// 入参: args 页面索引、注解标识数组、操作及参数
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) changeAnnotations(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		ids := e.stringsFromJS(args[1])
		for i := range ids {
			ids[i] = strings.TrimPrefix(ids[i], "annotation:")
		}
		switch args[2].String() {
		case "update":
			if len(ids) != 1 {
				return fmt.Errorf("select one annotation to update")
			}
			return e.currentEditor.UpdateAnnotation(args[0].Int(), ids[0], args[3].String(), args[4].String())
		case "move":
			return e.currentEditor.MoveAnnotations(args[0].Int(), ids, args[3].Float(), args[4].Float())
		case "delete":
			return e.currentEditor.DeleteAnnotations(args[0].Int(), ids)
		default:
			return fmt.Errorf("unsupported annotation action %q", args[2].String())
		}
	})
}

// readAnnotation 获取编辑面板所需的注解内容，不修改文件
// 入参: args 页面索引与注解标识
// 返回: any 面板数据, error 错误信息
func (e *businessEngine) readAnnotation(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("missing annotation arguments")
	}
	annotation, err := e.currentEditor.Annotation(args[0].Int(), strings.TrimPrefix(args[1].String(), "annotation:"))
	if err != nil {
		return nil, err
	}
	texts, err := e.currentEditor.AnnotationTexts(args[0].Int(), annotation.ID)
	if err != nil {
		return nil, err
	}
	info := map[string]any{"texts": texts, "remark": annotation.Remark, "creator": annotation.Creator}
	if annotation.Type == "Link" {
		info["linkKind"] = "keep"
		link, err := e.currentEditor.AnnotationLink(args[0].Int(), annotation.ID)
		if err == nil && link.URI != nil {
			info["linkKind"], info["linkURI"], info["linkBase"] = "uri", link.URI.URI, link.URI.Base
			info["linkTarget"] = link.URI.Target
		} else if err == nil && link.Goto != nil && link.Goto.Dest != nil {
			if index := e.currentSession.doc.PageIndex(link.Goto.Dest.PageID); index >= 0 {
				info["linkKind"], info["linkPage"] = "page", index+1
			}
		}
	}
	return info, nil
}

// writeAnnotation 原子创建多页注解或修改现有链接、重复文字
// 入参: args 当前页面、JSON选项、字体字节、图片字节
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) writeAnnotation(args []platformValue) (any, error) {
	var options annotationOptions
	if err := json.Unmarshal([]byte(args[1].String()), &options); err != nil {
		return nil, err
	}
	if options.Kind == "link" && options.ID != "" && options.Keep {
		return e.editorSummary(), nil
	}
	page := args[0].Int()
	var ids []string
	result, err := e.changeObjects(func() error {
		font, resource := "", ""
		if !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
			if err != nil {
				return err
			}
		}
		if !isNilValue(args[3]) {
			data, err := e.bytesFromJS(args[3])
			if err != nil {
				return err
			}
			resource, err = e.currentEditor.AddImage(data)
			if err != nil {
				return err
			}
			size, err := e.currentEditor.ImageSize(resource)
			if err != nil {
				return err
			}
			options.Height = options.Width * float64(size.Y) / float64(size.X)
		}
		if options.Kind == "replace" {
			style := ofdgo.TextStyle{Font: font}
			_, err := e.currentEditor.ReplaceAnnotationText(page, options.ID, options.Old, options.Text, style)
			return err
		}
		target := ofdgo.AnnotationLink{URI: &ofdgo.URI{URI: options.URI, Base: options.Base}}
		if options.Target > 0 {
			if options.Target > e.currentEditor.PageCount() {
				return fmt.Errorf("destination page is out of range")
			}
			page, err := e.currentEditor.PageContext(e.operationContext(), options.Target-1)
			if err != nil {
				return err
			}
			target = ofdgo.AnnotationLink{Dest: &ofdgo.Dest{Type: "Fit", PageID: page.ID}}
		}
		if options.Kind == "link" && options.ID != "" {
			if target.URI != nil {
				previous, err := e.currentEditor.AnnotationLink(page, options.ID)
				if err != nil {
					return err
				}
				if previous.URI != nil {
					target.URI.Target = previous.URI.Target
				}
			}
			return e.currentEditor.UpdateAnnotationLink(page, options.ID, target)
		}
		if options.Width <= 0 || options.Height <= 0 || options.Alpha < 0 || options.Alpha > 255 {
			return fmt.Errorf("invalid annotation dimensions or opacity")
		}
		pages, err := ofdgo.ParsePageRange(options.Pages, e.currentEditor.PageCount())
		if err != nil {
			return err
		}
		if options.Kind == "watermark" {
			boundary := fmt.Sprintf("0 0 %g %g", options.Width, options.Height)
			var object ofdgo.GraphicObject
			if resource != "" {
				object = ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &ofdgo.ImageObject{ResourceID: resource, Boundary: boundary, Alpha: &options.Alpha}}
			} else {
				text := ofdgo.TextObject{Font: font, Size: options.Size, Boundary: boundary, Alpha: &options.Alpha}
				if err := e.currentEditor.LayoutText(&text, options.Text, ofdgo.TextLayout{Align: "center"}); err != nil {
					return err
				}
				if err := e.setTextColor(&text, options.Color); err != nil {
					return err
				}
				object = ofdgo.GraphicObject{Type: "TextObject", TextObject: &text}
			}
			added, err := e.currentEditor.AddWatermarks(e.operationContext(), pages, object, ofdgo.WatermarkOptions{Creator: options.Creator, Angle: options.Angle, Tile: options.Tile, Gap: options.Gap, RelativeArea: options.Area})
			if err != nil {
				return err
			}
			for i, index := range pages {
				if index == page {
					ids = append(ids, "annotation:"+added[i])
				}
			}
			return nil
		}
		ctx := e.operationContext()
		var added []string
		if options.Kind == "link" {
			links := make([]ofdgo.LinkAnnotation, len(pages))
			for i, index := range pages {
				box, err := e.pageBoxFromViewport(index, ofdgo.Box{X: options.X, Y: options.Y, W: options.Width, H: options.Height})
				if err != nil {
					return err
				}
				links[i] = ofdgo.LinkAnnotation{Box: box, Target: target, Creator: options.Creator}
			}
			added, err = e.currentEditor.AddLinkAnnotationsContext(ctx, pages, links)
		} else {
			annotations := make([]ofdgo.Annotation, len(pages))
			for i, index := range pages {
				box, err := e.pageBoxFromViewport(index, ofdgo.Box{X: options.X, Y: options.Y, W: options.Width, H: options.Height})
				if err != nil {
					return err
				}
				switch options.Kind {
				case "note":
					annotations[i] = ofdgo.Annotation{Type: "Path", Creator: options.Creator, Remark: options.Text, Appearance: &ofdgo.Appearance{Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H)}}
				case "highlight":
					fill, stroke := true, false
					alpha := options.Alpha
					rgbColor := colorHexToRGB(options.Color)
					if rgbColor == "" {
						rgbColor = "255 235 59"
					}
					annotations[i] = ofdgo.Annotation{
						Type:    "Highlight",
						Creator: options.Creator,
						Remark:  options.Text,
						Appearance: &ofdgo.Appearance{
							Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H),
							Objects: []ofdgo.GraphicObject{{
								Type: "PathObject",
								PathObject: &ofdgo.PathObject{
									Boundary:        fmt.Sprintf("0 0 %g %g", box.W, box.H),
									Fill:            &fill,
									Stroke:          &stroke,
									FillColor:       &ofdgo.FillColor{Value: rgbColor},
									Alpha:           &alpha,
									AbbreviatedData: fmt.Sprintf("M 0 0 L %g 0 L %g %g L 0 %g C", box.W, box.W, box.H, box.H),
								},
							}},
						},
					}
				case "stamp":
					if resource == "" {
						return fmt.Errorf("stamp requires an image")
					}
					annotations[i], err = ofdgo.NewImageStampAnnotation(ofdgo.ImageStampOptions{ResourceID: resource, Box: box, Angle: options.Angle, Alpha: &options.Alpha, Creator: options.Creator})
					if err != nil {
						return err
					}
				default:
					return fmt.Errorf("unsupported annotation kind %q", options.Kind)
				}
			}
			added, err = e.currentEditor.AddAnnotationsContext(ctx, pages, annotations)
		}
		if err != nil {
			return err
		}
		for i, index := range pages {
			if index == page {
				ids = append(ids, "annotation:"+added[i])
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: ids}, nil
}

// parseRedactionOptions 解析前端传入的脱敏参数和可选覆盖字体
// 入参: raw JSON参数, fontArg 可选字体字节
// 返回: ofdgo.RedactionOptions 脱敏配置, error 解析错误
func (e *businessEngine) parseRedactionOptions(raw string, fontArg platformValue) (ofdgo.RedactionOptions, error) {
	var parsed redactOptionsJSON
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return ofdgo.RedactionOptions{}, err
		}
	}
	var fontData []byte
	if !isNilValue(fontArg) {
		var err error
		fontData, err = e.bytesFromJS(fontArg)
		if err != nil {
			return ofdgo.RedactionOptions{}, err
		}
	}
	return ofdgo.RedactionOptions{
		FillColor:       colorHexToRGB(parsed.FillColor),
		OverlayText:     parsed.OverlayText,
		OverlayColor:    colorHexToRGB(parsed.OverlayColor),
		OverlayFontData: fontData,
		OverlaySize:     parsed.OverlaySize,
		CleanRemarks:    parsed.CleanRemarks,
	}, nil
}

// redactRegions 对指定视口区域执行永久密文脱敏
// 入参: args 区域JSON数组、脱敏配置JSON、可选字体字节
// 返回: any 文档状态与脱敏统计, error 错误信息
func (e *businessEngine) redactRegions(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("invalid redaction arguments")
	}
	var rawRegions []ofdgo.RedactionRegion
	if err := json.Unmarshal([]byte(args[0].String()), &rawRegions); err != nil {
		return nil, err
	}
	var fontArg platformValue
	if len(args) > 2 {
		fontArg = args[2]
	}
	options, err := e.parseRedactionOptions(args[1].String(), fontArg)
	if err != nil {
		return nil, err
	}
	var report ofdgo.RedactionReport
	result, err := e.changeObjects(func() error {
		regions := make([]ofdgo.RedactionRegion, len(rawRegions))
		for i, r := range rawRegions {
			pb, pbErr := e.pageBoxFromViewport(r.Page, r.Box)
			if pbErr != nil {
				return pbErr
			}
			regions[i] = ofdgo.RedactionRegion{Page: r.Page, Box: pb}
		}
		var redactErr error
		report, redactErr = e.currentEditor.RedactRegions(regions, options)
		return redactErr
	})
	if err != nil {
		return nil, err
	}
	return editorRedactInfo{editorInfo: result.(editorInfo), Report: report}, nil
}

// redactSearch 按搜索条件批量执行永久密文脱敏
// 入参: args 页码数组、搜索词、搜索选项、脱敏配置JSON、可选字体字节
// 返回: any 文档状态与脱敏统计, error 错误信息
func (e *businessEngine) redactSearch(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 4 {
		return nil, fmt.Errorf("invalid search redaction arguments")
	}
	pages := e.indexesFromJS(args[0])
	query := args[1].String()
	searchOpts := readSearchOptions(args, 2)
	var fontArg platformValue
	if len(args) > 4 {
		fontArg = args[4]
	}
	options, err := e.parseRedactionOptions(args[3].String(), fontArg)
	if err != nil {
		return nil, err
	}
	var report ofdgo.RedactionReport
	result, err := e.changeObjects(func() error {
		var redactErr error
		report, redactErr = e.currentEditor.RedactSearch(pages, query, searchOpts, options)
		return redactErr
	})
	if err != nil {
		return nil, err
	}
	return editorRedactInfo{editorInfo: result.(editorInfo), Report: report}, nil
}

// generateVisualSeal 按样式参数生成高清透明PNG可视印章
// 入参: args 印章配置JSON、可选字体字节
// 返回: any PNG字节结果, error 生成错误
func (e *businessEngine) generateVisualSeal(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("invalid visual seal arguments")
	}
	var options ofdgo.VisualSealOptions
	if err := json.Unmarshal([]byte(args[0].String()), &options); err != nil {
		return nil, err
	}
	options.Color = colorHexToRGB(options.Color)
	if len(args) > 1 && !isNilValue(args[1]) {
		fontData, err := e.bytesFromJS(args[1])
		if err != nil {
			return nil, err
		}
		options.FontData = fontData
	}
	pngBytes, err := ofdgo.GenerateVisualSeal(options)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(pngBytes)}), nil
}

// removeImageBackground 自动去除手写签名图片白底并输出透明PNG
// 入参: args 图片字节、可选白色阈值
// 返回: any 透明PNG字节结果, error 图像处理错误
func (e *businessEngine) removeImageBackground(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("invalid image background arguments")
	}
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	threshold := uint8(225)
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		v := args[1].Int()
		if v > 0 && v <= 255 {
			threshold = uint8(v)
		}
	}
	pngBytes, err := ofdgo.RemoveWhiteBackground(data, threshold)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(pngBytes)}), nil
}

// insertInk 将一笔采样写为一个标准矢量对象，复用内部插入与撤销逻辑
// 入参: args 页面、JSON采样、线宽、压感开关、颜色及可选父路径
// 返回: any 文档和选区, error 错误信息
func (e *businessEngine) insertInk(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	var points []ofdgo.InkPoint
	if err := json.Unmarshal([]byte(args[1].String()), &points); err != nil {
		return nil, err
	}
	pageBox, err := e.editorPageBox(args[0].Int())
	if err != nil {
		return nil, err
	}
	if pageBox.X != 0 || pageBox.Y != 0 {
		for i := range points {
			points[i].X += pageBox.X
			points[i].Y += pageBox.Y
		}
	}
	path, err := ofdgo.NewInk(points, args[2].Float(), args[3].Bool())
	if err != nil {
		return nil, err
	}
	if path.Fill != nil && *path.Fill {
		err = e.setEditorColor(path.FillColor, args[4].String())
	} else {
		err = e.setEditorColor((*ofdgo.FillColor)(path.StrokeColor), args[4].String())
	}
	if err != nil {
		return nil, err
	}
	return e.insertEditorObject(args[0].Int(), ofdgo.GraphicObject{Type: "PathObject", PathObject: &path}, args[5:])
}

// changeSelection 原子处理正文、注解及内部对象混选，保持统一历史
// 入参: args 页面索引、标识列表、操作与参数
// 返回: any 文档与新选区, error 错误信息
func (e *businessEngine) changeSelection(args []platformValue) (any, error) {
	var selected []string
	result, err := e.changeAtomicObjects(func() error {
		page, operation := args[0].Int(), args[2].String()
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		switch operation {
		case "align", "distribute":
			return e.arrangeEditorSelection(page, e.stringsFromJS(args[1]), operation, args[3].String())
		case "delete":
			return e.currentEditor.DeleteTargets(page, paths)
		case "copy":
			clipboard, err := e.captureEditorSelection(page, e.stringsFromJS(args[1]))
			if err != nil {
				return err
			}
			selected, err = e.pasteEditorSelection(page, clipboard, args[3].Float(), args[4].Float())
			return err
		case "pasteStyle":
			if e.copiedStyle == nil {
				return fmt.Errorf("style clipboard is empty")
			}
			return e.currentEditor.CopyTargetsStyle(page, paths, *e.copiedStyle)
		case "paint", "textColor":
			style, err := e.editorPaintStyle(operation, args[3:])
			if err != nil {
				return err
			}
			return e.currentEditor.StyleTargets(page, paths, style)
		case "style":
			return e.currentEditor.StyleTargets(page, paths, e.objectStyle(args[3]))
		case "erase":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{
				X: args[3].Float(), Y: args[4].Float(), W: args[5].Float(), H: args[6].Float(),
			})
			if err != nil {
				return err
			}
			return e.currentEditor.EraseTargets(page, paths, box)
		case "erasePath":
			points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[3]))
			if err != nil {
				return err
			}
			return e.currentEditor.EraseTargetsPath(page, paths, points)
		case "rotate":
			return e.currentEditor.RotateTargetsAngle(page, paths, args[3].Float())
		case "flip":
			return e.currentEditor.FlipTargets(page, paths, args[3].String())
		case "resize":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{
				X: args[3].Float(), Y: args[4].Float(), W: args[5].Float(), H: args[6].Float(),
			})
			if err != nil {
				return err
			}
			return e.currentEditor.ResizeTargets(page, paths, box)
		case "transform":
			dx, dy, scale := args[3].Float(), args[4].Float(), args[5].Float()
			if scale <= 0 {
				return fmt.Errorf("scale must be positive")
			}
			dx, dy, err = e.pageTransformFromViewport(page, dx, dy, scale)
			if err != nil {
				return err
			}
			matrix := ofdgo.NewMatrix(fmt.Sprintf("%g 0 0 %g %g %g", scale, scale, dx, dy))
			return e.currentEditor.TransformTargets(page, paths, matrix)
		case "matrix":
			matrix, err := e.pageMatrixFromViewport(page, args[3:])
			if err != nil {
				return err
			}
			return e.currentEditor.TransformTargets(page, paths, matrix)
		default:
			return fmt.Errorf("unsupported mixed selection operation %q", operation)
		}
	})
	if err != nil || selected == nil {
		return result, err
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: selected}, nil
}

// arrangeEditorSelection 对跨容器选区统一对齐或分布，不改变各自绘制层级
// 入参: page 页面, ids 标识, operation 操作, direction 方向
// 返回: error 错误信息
func (e *businessEngine) arrangeEditorSelection(page int, ids []string, operation, direction string) error {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	return e.currentEditor.ArrangeTargets(page, paths, operation == "distribute", direction)
}

// editorTargetPaths 将画布标识解析为完整对象路径
// 入参: ids 画布标识
// 返回: []ofdgo.ObjectPath 对象路径, error 路径错误
func (e *businessEngine) editorTargetPaths(ids []string) ([]ofdgo.ObjectPath, error) {
	paths := make([]ofdgo.ObjectPath, len(ids))
	for i, id := range ids {
		path, err := e.compositePath(id)
		if err != nil {
			return nil, err
		}
		paths[i] = path
	}
	return paths, nil
}

// captureEditorSelection 捕获正文、注解及内部对象的独立副本
// 入参: page 页面索引, ids 画布标识
// 返回: *editorClipboard 快照, error 错误信息
func (e *businessEngine) captureEditorSelection(page int, ids []string) (*editorClipboard, error) {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return nil, err
	}
	box, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	selection, err := e.currentEditor.CaptureTargets(page, paths)
	return &editorClipboard{selection: selection, originX: box.X, originY: box.Y}, err
}

// pasteEditorSelection 原子粘贴正文和注解，共享字体与图片数据并对齐跨页原点
// 入参: page 目标页, clipboard 快照, dx 横向位移, dy 纵向位移
// 返回: []string 新画布标识, error 错误信息
func (e *businessEngine) pasteEditorSelection(page int, clipboard *editorClipboard, dx, dy float64) ([]string, error) {
	box, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	ids, annotations, err := e.currentEditor.PasteSelection(page, clipboard.selection, dx+box.X-clipboard.originX, dy+box.Y-clipboard.originY)
	for _, id := range annotations {
		ids = append(ids, "annotation:"+id)
	}
	return ids, err
}

// editorCapabilities 统一顶层与内部对象的操作能力和受限原因
// 入参: capability 库层能力, kind 对象类型
// 返回: map[string]any 前端能力
func (e *businessEngine) editorCapabilities(capability ofdgo.ObjectCapabilities, kind string) map[string]any {
	result := map[string]any{"update": capability.Update, "paint": capability.Paint, "replaceFont": capability.ReplaceFont, "reflow": capability.Reflow, "layoutKnown": capability.LayoutKnown, "transform": capability.Transform, "arrange": capability.Arrange, "copy": capability.Copy, "delete": capability.Delete, "order": capability.Order, "reason": capability.Reason, "reasonCode": string(capability.ReasonCode),
		"replaceImage": capability.ReplaceImage, "cropImage": capability.CropImage, "fitImage": capability.FitImage, "resetCrop": capability.ResetCrop, "ungroup": capability.Ungroup, "stretch": capability.Stretch, "children": capability.Transform && kind == "CompositeObject"}
	result["textContent"] = capability.TextContent
	result["rewriteText"] = capability.RewriteText
	if missing := capability.MissingGlyphs; missing != nil {
		result["missingGlyphs"] = map[string]any{"fontID": missing.FontID, "characters": missing.Characters}
	}
	return result
}

// editorAppearance 提供对象自身透明度及有效绘制外观，不混入父对象透明度
// 入参: item 前端对象, object 有效样式, paint 是否可改色, scale 描边页面倍率
func (e *businessEngine) editorAppearance(item map[string]any, object ofdgo.GraphicObject, paint bool, scale float64) {
	links := 0
	for _, action := range object.Actions() {
		if action.Event == "CLICK" && (action.URI != nil || action.Goto != nil) {
			links++
			if action.Goto != nil && action.Goto.Dest != nil {
				gotoAction, dest := *action.Goto, e.viewportDest(*action.Goto.Dest)
				gotoAction.Dest, action.Goto = &dest, &gotoAction
			}
			if data, err := json.Marshal(action); err == nil {
				item["link"] = string(data)
			}
		}
	}
	item["linkCount"] = links
	alpha := graphicObjectAlpha(object)
	var fill, stroke *ofdgo.FillColor
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			item["bold"], item["italic"] = object.TextObject.Weight >= 700, object.TextObject.Italic
			fill = object.TextObject.FillColor
			stroke = (*ofdgo.FillColor)(object.TextObject.StrokeColor)
			if paint {
				item["color"] = e.editorColorHex(object.TextObject.FillColor)
			}
		}
	case "ImageObject":
		if object.ImageObject != nil {
			item["imageBorder"] = object.ImageObject.Border != nil
			item["borderColor"] = "#000000"
			if border := object.ImageObject.Border; border != nil {
				item["borderColor"] = e.editorColorHex((*ofdgo.FillColor)(border.BorderColor))
			}
			if data, err := json.Marshal(object.ImageObject.Border); err == nil {
				item["borderStyle"] = string(data)
			}
		}
	case "PathObject":
		if path := object.PathObject; path != nil {
			fill = path.FillColor
			stroke = (*ofdgo.FillColor)(path.StrokeColor)
			if box, err := ofdgo.ParseBox(path.Boundary); err == nil {
				item["paintSize"] = []any{box.W, box.H}
			}
			item["dashPattern"], item["cap"], item["join"], item["dashOffset"] = path.DashPattern, path.Cap, path.Join, 0.0
			if path.DashOffset != nil {
				item["dashOffset"] = *path.DashOffset
			}
			if item["scoped"] == true {
				item["dashPattern"] = e.editorDashPattern(path.DashPattern, scale)
				if path.DashOffset != nil {
					item["dashOffset"] = *path.DashOffset * scale
				}
			}
			if paint {
				item["fill"], item["stroke"] = path.Fill != nil && *path.Fill, path.Stroke == nil || *path.Stroke
				item["fillColor"], item["strokeColor"] = e.editorColorHex(path.FillColor), e.editorColorHex((*ofdgo.FillColor)(path.StrokeColor))
				item["lineWidth"] = path.LineWidth * scale
			}
		}
	}
	item["alpha"] = 255
	if alpha != nil {
		item["alpha"] = *alpha
	}
	for key, paint := range map[string]*ofdgo.FillColor{"fill": fill, "stroke": stroke} {
		if paint == nil {
			continue
		}
		if p := paint.Pattern; p != nil {
			item[key+"Pattern"] = map[string]any{"width": p.Width, "height": p.Height, "xStep": p.XStep, "yStep": p.YStep, "ctm": p.CTM}
		}
		var segments []ofdgo.ShdSegment
		if paint.AxialShd != nil {
			segments = paint.AxialShd.Segment
		} else if paint.RadialShd != nil {
			segments = paint.RadialShd.Segment
		}
		if len(segments) == 0 {
			continue
		}
		stops, err := e.currentEditor.GradientStops(segments, nil)
		if err != nil {
			continue
		}
		values := make([]any, len(stops))
		for i, stop := range stops {
			c := segments[i].Color
			values[i] = map[string]any{"position": stop.Offset * 100, "color": e.editorColorHex(&ofdgo.FillColor{Value: c.Value, Index: c.Index, ColorSpace: c.ColorSpace}), "transparency": (1 - float64(stop.Color.A)/255) * 100}
		}
		if data, err := json.Marshal(paint); err == nil {
			item[key+"Gradient"] = map[string]any{"paint": string(data), "stops": values}
		}
	}
}

// compositePath 解析画布复合对象路径
// 入参: value 顶层标识与逐层序号
// 返回: ofdgo.ObjectPath 库层路径, error 错误信息
func (e *businessEngine) compositePath(value string) (ofdgo.ObjectPath, error) {
	if value, ok := strings.CutPrefix(value, "signature:"); ok {
		parts := strings.Split(value, ":")
		if len(parts) != 2 {
			return ofdgo.ObjectPath{}, fmt.Errorf("invalid signature appearance path")
		}
		signature, err := url.QueryUnescape(parts[0])
		if err != nil {
			return ofdgo.ObjectPath{}, err
		}
		id, err := url.QueryUnescape(parts[1])
		if err != nil || signature == "" || id == "" {
			return ofdgo.ObjectPath{}, fmt.Errorf("invalid signature appearance path")
		}
		return ofdgo.ObjectPath{ID: id, Signature: signature}, nil
	}
	parts := strings.Split(value, "/")
	path := ofdgo.ObjectPath{ID: parts[0]}
	if id, ok := strings.CutPrefix(path.ID, "annotation:"); ok {
		path.ID, path.Annotation = "", id
	} else if raw, ok := strings.CutPrefix(path.ID, "template:"); ok {
		id, err := url.QueryUnescape(raw)
		if err != nil || id == "" {
			return ofdgo.ObjectPath{}, fmt.Errorf("invalid template path")
		}
		path.ID, path.Template = "", id
	}
	for _, part := range parts[1:] {
		index, err := strconv.Atoi(part)
		if err != nil || index < 0 {
			return path, fmt.Errorf("invalid composite path")
		}
		path.Children = append(path.Children, index)
	}
	return path, nil
}

// compositeObjects 获取内部编辑范围，不重新渲染页面或传输图片
// 入参: args 页面索引与复合路径
// 返回: any 画布对象列表, error 错误信息
func (e *businessEngine) compositeObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	key := args[1].String()
	path, err := e.compositePath(key)
	if err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	ctx := e.operationContext()
	members, err := e.currentEditor.CompositeObjectsContext(ctx, pageIndex, path)
	if err != nil {
		return nil, err
	}
	templateAttr := ""
	if len(path.Children) == 0 && path.Template != "" {
		templateAttr = path.Template
	}
	fontLookup := e.templateFontLookup(ctx, e.currentEditor.Revision(), path.Template, ofdgo.Page{})
	objects := make([]any, 0, len(members))
	for i, member := range members {
		item, err := e.buildCompositeMemberItem(pageIndex, key, i, member, offsetX, offsetY, hasOffset, shift, templateAttr, path.Template, fontLookup)
		if err != nil {
			return nil, err
		}
		if item != nil {
			objects = append(objects, item)
		}
	}
	return objects, nil
}

// buildCompositeMemberItem 将复合或模板页图元快照转换为完整编辑画布对象描述
// 入参: pageIndex 页面索引, key 父容器标识, i 成员序号, member 图元快照, offsetX 视口横偏移, offsetY 视口纵偏移, hasOffset 是否存在视口偏移, shift 视口平移矩阵, templateAttr 非空表示模板页顶层图元, fontTemplateID 字体作用域所属模板标识, fontLookup 可选模板字体查询器
// 返回: map[string]any 画布对象，不可见或零尺寸返回nil, error 排版框架读取错误
func (e *businessEngine) buildCompositeMemberItem(pageIndex int, key string, i int, member ofdgo.CompositeMember, offsetX, offsetY float64, hasOffset bool, shift ofdgo.Matrix, templateAttr, fontTemplateID string, fontLookup func(string) string) (map[string]any, error) {
	item, err := e.buildCompositeMemberBase(pageIndex, key, i, member, offsetX, offsetY, hasOffset, shift, templateAttr, fontTemplateID, fontLookup)
	if err != nil || item == nil {
		return item, err
	}
	e.editorAppearance(item, member.Object, member.Capabilities.Paint, member.StrokeScale)
	if member.Object.Type == "CompositeObject" && member.Object.CompositeObject != nil {
		if value, frame, matrix, err := e.currentEditor.CompositeRichText(pageIndex, member); err == nil {
			if hasOffset {
				matrix = shift.Multiply(matrix)
			}
			e.editorRichTextScoped(item, member.Object, value, pageIndex, frame, matrix, fontTemplateID, fontLookup)
		}
	}
	return item, nil
}

// buildCompositeMemberBase 在编辑器锁外构造复合或模板页图元的几何、轮廓与文字基础属性
// 入参: pageIndex 页面索引, key 父容器标识, i 成员序号, member 图元快照, offsetX 视口横偏移, offsetY 视口纵偏移, hasOffset 是否存在视口偏移, shift 视口平移矩阵, templateAttr 非空表示模板页顶层图元, fontTemplateID 字体作用域所属模板标识, fontLookup 可选模板字体查询器
// 返回: map[string]any 基础画布对象，不可见或零尺寸返回nil, error 排版框架读取错误
func (e *businessEngine) buildCompositeMemberBase(pageIndex int, key string, i int, member ofdgo.CompositeMember, offsetX, offsetY float64, hasOffset bool, shift ofdgo.Matrix, templateAttr, fontTemplateID string, fontLookup func(string) string) (map[string]any, error) {
	box := member.Bounds
	if box.W <= 0 || box.H <= 0 {
		return nil, nil
	}
	box.X += offsetX
	box.Y += offsetY
	item := map[string]any{"id": fmt.Sprintf("%s/%d", key, i), "type": member.Object.Type, "x": box.X, "y": box.Y, "width": box.W, "height": box.H, "order": i, "position": member.Position.Index, "count": member.Position.Count, "container": key + ":" + member.Position.Container, "scoped": true, "angle": matrixAngle(member.Matrix),
		"capabilities": e.editorCapabilities(member.Capabilities, member.Object.Type)}
	if templateAttr != "" {
		item["template"] = templateAttr
	} else {
		item["parent"] = key
	}
	var memberContours []ofdgo.ObjectContour
	if member.Object.Type == "PathObject" || member.Object.Type == "ImageObject" || member.Object.Type == "CompositeObject" {
		memberContours = translateContours(member.Contours, offsetX, offsetY)
		paths := make([]any, len(memberContours))
		for j, contour := range memberContours {
			paths[j] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
		}
		item["contours"] = paths
	}
	if member.Object.Type == "ImageObject" && member.Object.ImageObject != nil {
		item["imageResource"] = member.Object.ImageObject.ResourceID
	}
	if kind, geometry := member.Shape(); kind != "" {
		if (kind == ofdgo.ShapeRectangle || kind == ofdgo.ShapeEllipse) && member.Object.PathObject != nil {
			if frameKind, shapeBox, matrix := member.ShapeFrame(); frameKind != "" && !shapeMatrixUpright(matrix) {
				if hasOffset {
					matrix = shift.Multiply(matrix)
				}
				item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(shapeBox), "matrix": e.editorMatrix(matrix)}
				kind = ""
			}
		}
		if kind != "" {
			geometry.X += offsetX
			geometry.Y += offsetY
			item["shape"], item["geometry"] = string(kind), e.editorBox(geometry)
		}
	} else if kind, shapeBox, matrix := member.ShapeFrame(); kind != "" {
		if hasOffset {
			matrix = shift.Multiply(matrix)
		}
		item["oriented"] = map[string]any{"kind": string(kind), "box": e.editorBox(shapeBox), "matrix": e.editorMatrix(matrix)}
	}
	if member.Object.Type == "PathObject" && member.Object.PathObject != nil && item["shape"] == nil && item["oriented"] == nil {
		matrix := member.Matrix
		if hasOffset {
			matrix = shift.Multiply(matrix)
		}
		if localBox, ok := pathContourFrame(matrix, memberContours); ok {
			item["frame"] = map[string]any{"box": e.editorBox(localBox), "matrix": e.editorMatrix(matrix)}
		}
	}
	if member.Object.Type == "TextObject" && member.Object.TextObject != nil {
		object := member.Object.TextObject
		value, layout := object.TextLayout()
		item["text"] = value
		item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
		item["letterSpacing"] = layout.LetterSpacing
		item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
		fontName := e.resolveFontName(pageIndex, fontTemplateID, object.Font, fontLookup)
		item["font"], item["fontName"], item["size"] = object.Font, fontName, object.Size
		item["bounds"] = e.editorBox(box)
		if member.Capabilities.Reflow {
			textMatrix := member.Matrix
			if hasOffset {
				textMatrix = shift.Multiply(textMatrix)
			}
			inverse, _ := textMatrix.Invert()
			local := inverse.TransformBox(box)
			width := math.Max(object.Size, local.X+local.W)
			if member.Capabilities.LayoutKnown {
				frame, err := object.TextFrame()
				if err != nil {
					return nil, err
				}
				item["paragraphWidth"] = frame.W
				width = frame.W
			}
			frame := ofdgo.Box{W: width, H: math.Max(object.Size, local.Y+local.H)}
			item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(textMatrix)}
			if member.Capabilities.LayoutKnown {
				bounds := textMatrix.TransformBox(frame)
				item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
			}
		}
	}
	if member.Capabilities.CropImage {
		item["imageBounds"] = e.editorBox(box)
		item["cropped"] = member.Cropped
	}
	return item, nil
}

// changeCompositeObjects 提交内部选区操作，结构变化后返回新的选区路径
// 入参: args 页面索引、父路径、成员路径列表、操作及参数
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeCompositeObjects(args []platformValue) (any, error) {
	var selected []int
	result, err := e.changeObjects(func() error {
		key := args[1].String()
		path, err := e.compositePath(key)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(key, e.stringsFromJS(args[2]))
		if err != nil {
			return err
		}
		page := args[0].Int()
		operation := args[3].String()
		switch operation {
		case "group":
			if args[4].Bool() {
				if len(indexes) != 1 {
					return fmt.Errorf("ungrouping requires one member")
				}
				selected, err = e.currentEditor.UngroupCompositeObject(page, path, indexes[0])
			} else {
				var index int
				index, err = e.currentEditor.GroupCompositeObjects(page, path, indexes)
				selected = []int{index}
			}
			return err
		case "pasteStyle":
			if e.copiedStyle == nil {
				return fmt.Errorf("style clipboard is empty")
			}
			return e.currentEditor.CopyCompositeStyle(page, path, indexes, *e.copiedStyle)
		case "reshape", "line":
			if len(indexes) != 1 {
				return fmt.Errorf("shape editing requires one member")
			}
			box := ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()}
			if operation == "reshape" && len(args) > 8 && args[8].Bool() {
				return e.currentEditor.ReshapeCompositeFrame(page, path, indexes[0], box)
			}
			box, err = e.pageBoxFromViewport(page, box)
			if err != nil {
				return err
			}
			if operation == "line" {
				return e.currentEditor.ReshapeCompositeLine(page, path, indexes[0], ofdgo.ShapeKind(args[8].String()), box)
			}
			return e.currentEditor.ReshapeCompositeObject(page, path, indexes[0], box)
		case "erase":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.EraseCompositeObjects(page, path, indexes, box)
		case "erasePath":
			points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[4]))
			if err != nil {
				return err
			}
			return e.currentEditor.EraseCompositeObjectsPath(page, path, indexes, points)
		case "delete":
			return e.currentEditor.DeleteCompositeObjects(page, path, indexes)
		case "copy":
			selected, err = e.currentEditor.CopyCompositeObjects(page, path, indexes, args[4].Float(), args[5].Float())
			return err
		case "order":
			selected, err = e.currentEditor.OrderCompositeObjects(page, path, indexes, args[4].String())
			return err
		case "text", "textStyle":
			return e.changeCompositeText(page, path, indexes, operation, args[4:])
		case "layout":
			if len(indexes) != 1 {
				return fmt.Errorf("text layout requires one member")
			}
			path.Children = append(slices.Clone(path.Children), indexes[0])
			return e.layoutEditorText(page, path, args[4:])
		case "fit", "resetCrop":
			if len(indexes) != 1 {
				return fmt.Errorf("image operation requires one member")
			}
			if operation == "fit" {
				return e.currentEditor.FitCompositeImage(page, path, indexes[0], args[4].String())
			}
			return e.currentEditor.ResetCompositeImageCrop(page, path, indexes[0])
		case "crop":
			if len(indexes) != 1 {
				return fmt.Errorf("image crop requires one member")
			}
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.CropCompositeImage(page, path, indexes[0], box)
		case "image":
			if len(indexes) != 1 {
				return fmt.Errorf("image replacement requires one member")
			}
			data, err := e.bytesFromJS(args[4])
			if err != nil {
				return err
			}
			return e.currentEditor.ReplaceCompositeImage(page, path, indexes[0], data)
		case "transform":
			dx, dy, err := e.pageTransformFromViewport(page, args[4].Float(), args[5].Float(), args[6].Float())
			if err != nil {
				return err
			}
			return e.currentEditor.TransformCompositeObjects(page, path, indexes, dx, dy, args[6].Float())
		case "matrix":
			matrix, err := e.pageMatrixFromViewport(page, args[4:])
			if err != nil {
				return err
			}
			return e.currentEditor.TransformCompositeObjectsMatrix(page, path, indexes, matrix)
		case "rotate":
			return e.currentEditor.RotateCompositeObjectsAngle(page, path, indexes, args[4].Float())
		case "flip":
			return e.currentEditor.FlipCompositeObjects(page, path, indexes, args[4].String())
		case "resize":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.ResizeCompositeObjects(page, path, indexes, box)
		case "align":
			return e.currentEditor.AlignCompositeObjects(page, path, indexes, args[4].String())
		case "distribute":
			return e.currentEditor.DistributeCompositeObjects(page, path, indexes, args[4].String())
		case "style":
			return e.currentEditor.StyleCompositeObjects(page, path, indexes, e.objectStyle(args[4]))
		case "paint", "textColor":
			style, err := e.editorPaintStyle(operation, args[4:])
			if err != nil {
				return err
			}
			return e.currentEditor.StyleCompositeObjects(page, path, indexes, style)
		default:
			return fmt.Errorf("unsupported composite operation")
		}
	})
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return result, nil
	}
	doc := editorSelectionInfo{editorInfo: result.(editorInfo)}
	for _, index := range selected {
		doc.SelectedIDs = append(doc.SelectedIDs, fmt.Sprintf("%s/%d", args[1].String(), index))
	}
	return doc, nil
}

// editorPaintStyle 解析绘制颜色与描边增量，供顶层和内部选区共用
// 入参: operation 操作, args 绘制参数
// 返回: ofdgo.ObjectStyle 样式增量, error 颜色错误
func (e *businessEngine) editorPaintStyle(operation string, args []platformValue) (ofdgo.ObjectStyle, error) {
	style := ofdgo.ObjectStyle{}
	if operation == "textColor" {
		style.FillColor = &ofdgo.FillColor{}
		if err := e.setEditorColor(style.FillColor, args[0].String()); err != nil {
			return style, err
		}
	} else {
		if !isNilValue(args[0]) {
			value := args[0].Bool()
			style.Fill = &value
		}
		if !isNilValue(args[2]) {
			value := args[2].Bool()
			style.Stroke = &value
		}
		var colors [2]*ofdgo.FillColor
		for i := range colors {
			if !isNilValue(args[1+i*2]) {
				colors[i] = &ofdgo.FillColor{}
				if err := e.setEditorColor(colors[i], args[1+i*2].String()); err != nil {
					return style, err
				}
			}
		}
		style.FillColor, style.StrokeColor = colors[0], (*ofdgo.StrokeColor)(colors[1])
		if !isNilValue(args[4]) {
			value := args[4].Float()
			style.LineWidth = &value
		}
	}
	return style, nil
}

// compositeIndexes 将画布成员路径转换为同一范围的序号
// 入参: key 父路径, ids 成员路径
// 返回: []int 成员序号, error 错误信息
func (e *businessEngine) compositeIndexes(key string, ids []string) ([]int, error) {
	indexes := make([]int, 0, len(ids))
	for _, id := range ids {
		part, found := strings.CutPrefix(id, key+"/")
		if !found {
			return nil, fmt.Errorf("selection is outside composite")
		}
		i, err := strconv.Atoi(part)
		if err != nil || i < 0 {
			return nil, fmt.Errorf("invalid composite member")
		}
		indexes = append(indexes, i)
	}
	return indexes, nil
}

// changeCompositeText 修改内部文字，嵌入字体前校验选区用字
// 入参: page 页面索引, path 父路径, indexes 成员序号, operation 操作, args 内容及样式
// 返回: error 错误信息
func (e *businessEngine) changeCompositeText(page int, path ofdgo.ObjectPath, indexes []int, operation string, args []platformValue) error {
	var value *string
	if operation == "text" {
		if len(indexes) != 1 {
			return fmt.Errorf("text editing requires one member")
		}
		if !isNilValue(args[0]) {
			text := args[0].String()
			value = &text
		}
		args = args[1:]
	}
	style := ofdgo.TextStyle{Size: args[1].Float()}
	if len(args) > 3 {
		style.Reflow = args[3].Bool()
	}
	if !isNilValue(args[0]) {
		data, err := e.bytesFromJS(args[0])
		if err != nil {
			return err
		}
		members, err := e.currentEditor.CompositeObjectsAt(page, path, indexes)
		if err != nil {
			return err
		}
		var text strings.Builder
		for _, member := range members {
			if !member.Capabilities.ReplaceFont {
				return fmt.Errorf("composite font replacement is not supported")
			}
			if value != nil {
				text.WriteString(*value)
			} else if member.Object.Type == "TextObject" {
				if member.Object.TextObject == nil {
					return fmt.Errorf("composite member is not text")
				}
				text.WriteString(member.Object.TextObject.Text())
			} else {
				rich, _, _, richErr := e.currentEditor.CompositeRichText(page, member)
				if richErr != nil {
					return richErr
				}
				text.WriteString(rich.Text())
			}
		}
		if err := e.checkFontGlyphs(data, text.String()); err != nil {
			return err
		}
		style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
	}
	if !isNilValue(args[2]) {
		var fill ofdgo.FillColor
		if err := e.setEditorColor(&fill, args[2].String()); err != nil {
			return err
		}
		style.Color = fill.Value
	}
	if value != nil {
		return e.currentEditor.UpdateCompositeText(page, path, indexes[0], *value, style)
	}
	return e.currentEditor.StyleCompositeText(page, path, indexes, style)
}

// editorFont 读取对象编辑使用的字体，匹配的外部字体不嵌入文档
// 入参: args 字体资源标识、可选的原字形映射标记、可选页面索引与对象路径
// 返回: any 字体数据, error 错误信息
func (e *businessEngine) editorFont(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	fontID := args[0].String()
	var data []byte
	var err error
	if len(args) > 2 && args[2].Type() == platformTypeNumber {
		pageIndex := args[2].Int()
		var targetPath ofdgo.ObjectPath
		if len(args) > 3 {
			if objectKey := optionalString(args[3]); objectKey != "" {
				targetPath, err = e.compositePath(objectKey)
				if err != nil {
					return nil, err
				}
			}
		}
		data, err = e.currentEditor.FontDataAt(pageIndex, targetPath, fontID)
	} else {
		data, err = e.currentEditor.FontData(fontID)
	}
	if err != nil {
		return nil, err
	}
	mapped := len(args) > 1 && args[1].Bool()
	_, data, _, _, err = basefont.FixDataAggressive(data, mapped, false)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(data)}), nil
}

// editorObjectAt 读取页面对象或复合对象成员的有效样式快照
// 入参: page 页面索引, key 界面对象路径
// 返回: ofdgo.GraphicObject 对象快照, error 错误信息
func (e *businessEngine) editorObjectAt(page int, key string) (ofdgo.GraphicObject, error) {
	if err := e.requireActiveEditor(); err != nil {
		return ofdgo.GraphicObject{}, err
	}
	if separator := strings.LastIndex(key, "/"); separator >= 0 {
		path, err := e.compositePath(key[:separator])
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		member, err := strconv.Atoi(key[separator+1:])
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		members, err := e.currentEditor.CompositeObjectsAt(page, path, []int{member})
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		return members[0].Object, nil
	}
	return e.currentEditor.Object(page, key)
}

// previewText 生成保留原定位的输入预览，不修改文档或历史
// 入参: args 页码、对象路径、新文字、可选字体数据、字号及重排标记
// 返回: any 定位段及字体样式, error 错误信息
func (e *businessEngine) previewText(args []platformValue) (any, error) {
	pageIndex := args[0].Int()
	key := args[1].String()
	object, err := e.editorObjectAt(pageIndex, key)
	if err != nil {
		return nil, err
	}
	if object.Type != "TextObject" || object.TextObject == nil {
		return nil, fmt.Errorf("object is not text")
	}
	targetPath, err := e.compositePath(key)
	if err != nil {
		return nil, err
	}
	text := object.TextObject
	editor := e.currentEditor
	customEditor := false
	fontID := ""
	if len(args) > 3 && !isNilValue(args[3]) {
		data, err := e.bytesFromJS(args[3])
		if err != nil {
			return nil, err
		}
		editor = ofdgo.NewEditor()
		defer func() { _ = editor.Close() }()
		editor.SetRuntime(e.runtime)
		fontID, err = editor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return nil, err
		}
		text.Font = ""
		customEditor = true
	}
	if len(args) > 4 && args[4].Float() != text.Size || len(args) > 5 && optionalBool(args[5]) {
		if fontID != "" {
			text.Font = fontID
		}
		var x, y float64
		if strings.Contains(key, "/") && len(text.TextCode) > 0 {
			x, _ = strconv.ParseFloat(text.TextCode[0].X, 64)
			y, _ = strconv.ParseFloat(text.TextCode[0].Y, 64)
		}
		text.Size = args[4].Float()
		_, layout := text.TextLayout()
		if customEditor {
			err = editor.LayoutText(text, args[2].String(), layout)
		} else {
			err = editor.LayoutTextAt(pageIndex, targetPath, text, args[2].String(), layout)
		}
		if err != nil {
			return nil, err
		}
		if strings.Contains(key, "/") && len(text.TextCode) > 0 {
			baseline, _ := strconv.ParseFloat(text.TextCode[0].Y, 64)
			for i := range text.TextCode {
				code := &text.TextCode[i]
				cx, _ := strconv.ParseFloat(code.X, 64)
				cy, _ := strconv.ParseFloat(code.Y, 64)
				code.X, code.Y = fmt.Sprint(cx+x), fmt.Sprint(cy+y-baseline)
			}
		}
	} else {
		if customEditor {
			err = editor.RewriteTextWithFont(text, args[2].String(), fontID)
		} else {
			err = editor.RewriteTextWithFontAt(pageIndex, targetPath, text, args[2].String(), fontID)
		}
		if err != nil {
			return nil, err
		}
	}
	glyphs := make(map[int]string)
	glyphCounts := make(map[int]int)
	if fontID == "" {
		for _, transform := range text.CGTransform {
			if transform.CodeCount != transform.GlyphCount && transform.GlyphCount != 1 {
				continue
			}
			for i, value := range strings.Fields(transform.Glyphs) {
				glyph, err := strconv.ParseUint(value, 10, 16)
				if err != nil {
					return nil, err
				}
				glyphs[transform.CodePosition+i] = string(rune(0xF0000 + glyph))
			}
			if transform.GlyphCount == 1 && transform.CodeCount > 1 {
				glyphCounts[transform.CodePosition] = transform.CodeCount
			}
		}
	}
	var runs []any
	var x, y float64
	value, offset, glyphOffset := []rune(text.Text()), 0, 0
	for _, code := range text.TextCode {
		if code.X != "" {
			x, _ = strconv.ParseFloat(code.X, 64)
		}
		if code.Y != "" {
			y, _ = strconv.ParseFloat(code.Y, 64)
		}
		line := offset < len(value) && value[offset] == '\n'
		if line {
			offset++
		}
		content := (ofdgo.TextObject{TextCode: []ofdgo.TextCode{code}}).Text()
		code.X, code.Y = fmt.Sprint(x), fmt.Sprint(y)
		positioner := ofdgo.NewTextPositioner(code, text.ReadDirection)
		positions := make([][2]float64, len([]rune(content)))
		var point ofdgo.Point
		remaining := 0
		for i := range positions {
			if remaining == 0 {
				point = positioner.Next()
				remaining = max(1, glyphCounts[glyphOffset+i])
			}
			positions[i] = [2]float64{point.X, point.Y}
			remaining--
		}
		glyphOffset += len(positions)
		runs = append(runs, map[string]any{"text": content, "x": x, "y": y, "positions": positions, "line": line})
		offset += len(positions)
	}
	scale := text.HScale
	if scale == 0 {
		scale = 1
	}
	return map[string]any{"runs": runs, "glyphs": glyphs, "glyphCounts": glyphCounts, "scale": scale, "rotation": text.CharDirection, "weight": text.Weight, "italic": text.Italic}, nil
}

// readTextSelection 将画布路径转换为同一容器的库层文字选区
// 入参: ids 图元路径列表
// 返回: ofdgo.TextSelection 文字选区, error 路径错误
func (e *businessEngine) readTextSelection(ids []string) (ofdgo.TextSelection, error) {
	selection := ofdgo.TextSelection{IDs: ids}
	if err := e.requireActiveEditor(); err != nil {
		return selection, err
	}
	if len(ids) == 0 {
		return selection, fmt.Errorf("text selection is empty")
	}
	if index := strings.LastIndex(ids[0], "/"); index >= 0 {
		key := ids[0][:index]
		path, err := e.compositePath(key)
		if err != nil {
			return selection, err
		}
		indexes, err := e.compositeIndexes(key, ids)
		return ofdgo.TextSelection{Root: &path, Indexes: indexes}, err
	}
	for _, id := range ids {
		if strings.Contains(id, "/") {
			return selection, fmt.Errorf("text selection crosses containers")
		}
	}
	return selection, nil
}

// detectParagraph 探测指定文字对象所属的逻辑段落并返回流式富文本模型与所需字体
// 仅当聚合出多个对象且可安全重排时返回整段信息，独立单行返回single=true
// 入参: args 页码和种子对象标识
// 返回: any 段落聚合结果, error 探测错误
func (e *businessEngine) detectParagraph(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	seedKey := args[1].String()
	path, err := e.compositePath(seedKey)
	if err != nil {
		return nil, err
	}
	paragraph, err := e.currentEditor.DetectTextParagraph(pageIndex, path)
	if err != nil {
		return successResult(map[string]any{"single": true}), nil
	}
	var ids []string
	if paragraph.Selection.Root != nil {
		prefix := seedKey[:strings.LastIndex(seedKey, "/")]
		for _, idx := range paragraph.Selection.Indexes {
			ids = append(ids, fmt.Sprintf("%s/%d", prefix, idx))
		}
	} else {
		ids = append(ids, paragraph.Selection.IDs...)
	}
	if len(ids) <= 1 || !paragraph.Reflow {
		return successResult(map[string]any{"single": true}), nil
	}
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	bounds := paragraph.Bounds
	bounds.X -= pageBox.X
	bounds.Y -= pageBox.Y
	frame := map[string]any{
		"width":  bounds.W,
		"height": bounds.H,
		"matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y)),
	}
	fonts := make(map[string][]byte)
	for _, run := range paragraph.RichText.Runs {
		if run.Text == "" || fonts[run.Format.Font] != nil {
			continue
		}
		raw, fontErr := e.currentEditor.FontDataAt(pageIndex, path, run.Format.Font)
		if fontErr != nil {
			return nil, fontErr
		}
		fonts[run.Format.Font] = raw
	}
	data, err := json.Marshal(map[string]any{
		"single":    false,
		"ids":       ids,
		"lineCount": paragraph.LineCount,
		"model":     e.browserRichText(paragraph.RichText),
		"frame":     frame,
		"bounds":    e.editorBox(bounds),
	})
	if err != nil {
		return nil, err
	}
	result := platformParseJSON(data)
	fontList := make([]any, 0, len(fonts))
	for key, raw := range fonts {
		_, fixed, _, _, fixErr := basefont.FixDataAggressive(raw, false, false)
		if fixErr != nil {
			return nil, fixErr
		}
		fontList = append(fontList, map[string]any{"key": key, "data": bytesToJS(fixed)})
	}
	result["fonts"] = fontList
	return successResult(result), nil
}

// detectParagraphs 批量探测当前页面全部顶层可编辑逻辑段落并返回视口坐标信息
// 入参: args 零基页面索引
// 返回: any 逻辑段落数组, error 探测错误
func (e *businessEngine) detectParagraphs(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing page index")
	}
	pageIndex := args[0].Int()
	paragraphs, err := e.currentEditor.DetectTextParagraphs(pageIndex)
	if err != nil {
		return nil, err
	}
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		bounds := paragraph.Bounds
		bounds.X -= pageBox.X
		bounds.Y -= pageBox.Y
		items = append(items, map[string]any{
			"ids":             slices.Clone(paragraph.Selection.IDs),
			"lineCount":       paragraph.LineCount,
			"lineHeight":      paragraph.LineHeight,
			"firstLineIndent": paragraph.FirstLineIndent,
			"align":           paragraph.Align,
			"reflow":          paragraph.Reflow,
			"model":           e.browserRichText(paragraph.RichText),
			"frame": map[string]any{
				"width":  bounds.W,
				"height": bounds.H,
				"matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y)),
			},
			"bounds": e.editorBox(bounds),
		})
	}
	return items, nil
}

// commitParagraph 原子提交智能聚合段落的流式富文本修改并按需防重叠顺延同栏下方内容
// 入参: args 页码、成员路径列表、富文本JSON、视口段落框、可选字体集合和顺延开关
// 返回: any 文档及新选区信息, error 提交错误
func (e *businessEngine) commitParagraph(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	ids := e.stringsFromJS(args[1])
	selection, err := e.readTextSelection(ids)
	if err != nil {
		return nil, err
	}
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	frame := args[3]
	origin := ofdgo.Point{X: frame.Get("x").Float() + pageBox.X, Y: frame.Get("y").Float() + pageBox.Y}
	width := frame.Get("width").Float()
	shiftFollowing := len(args) > 5 && optionalBool(args[5])
	var selected []string
	result, err := e.changeObjects(func() error {
		if len(args) > 4 {
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
		}
		analysis, err := e.currentEditor.AnalyzeTextSelection(page, selection)
		if err != nil {
			return err
		}
		edit := ofdgo.TextSelectionEdit{Reflow: &value, Width: width, Origin: &origin, ShiftFollowing: shiftFollowing}
		if err := e.currentEditor.UpdateTextSelection(page, analysis.Selection, edit); err != nil {
			return err
		}
		first := analysis.Parts[0]
		if analysis.Selection.Root == nil {
			selected = []string{first.ID}
		} else {
			keptIndex := first.Index
			for _, part := range analysis.Parts[1:] {
				if part.Index < first.Index {
					keptIndex--
				}
			}
			key := ids[0][:strings.LastIndex(ids[0], "/")]
			selected = []string{fmt.Sprintf("%s/%d", key, keptIndex)}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: selected}, nil
}

// textSelection 分析联合文字并加载预览所需字体，不改变文档资源
// 入参: args 页码和图元路径列表
// 返回: any 文字选区、定位预览和字体, error 分析错误
func (e *businessEngine) textSelection(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	selection, err := e.readTextSelection(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	analysis, err := e.currentEditor.AnalyzeTextSelection(pageIndex, selection)
	if err != nil {
		return nil, err
	}
	source, err := e.textSelectionSource(analysis.Parts, analysis.Bounds, analysis.Text, true)
	if err != nil {
		return nil, err
	}
	first := analysis.Parts[0].TextObject
	originX, originY := analysis.Parts[0].Matrix.Transform(0, 0)
	unitX, unitY := analysis.Parts[0].Matrix.Transform(0, 1)
	scaleY := math.Hypot(unitX-originX, unitY-originY)
	if scaleY == 0 {
		scaleY = 1
	}
	bounds := analysis.Bounds
	bounds.X -= pageBox.X
	bounds.Y -= pageBox.Y
	item := e.editorBox(bounds)
	item["text"], item["font"], item["size"] = analysis.Text, first.Font, first.Size*scaleY
	item["color"] = e.richTextColorHex(analysis.Parts[0].Color)
	item["alpha"] = 255
	if first.Alpha != nil {
		item["alpha"] = *first.Alpha
	}
	item["capabilities"] = map[string]any{"textContent": true, "rewriteText": analysis.Replace, "replaceFont": true, "paint": true, "reflow": analysis.Reflow, "layoutKnown": false}
	item["textFrame"] = map[string]any{"width": bounds.W, "height": bounds.H, "matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y))}
	templateID := ""
	var fontPath ofdgo.ObjectPath
	if selection.Root != nil {
		templateID = selection.Root.Template
		fontPath = *selection.Root
	}
	if fontName := e.resolveFontName(pageIndex, templateID, first.Font, nil); fontName != "" {
		item["fontName"] = fontName
	}
	data, err := json.Marshal(map[string]any{"item": item, "source": source})
	if err != nil {
		return nil, err
	}
	result := platformParseJSON(data)
	fonts := []any{}
	seen := make(map[string]bool)
	for _, part := range analysis.Parts {
		id := part.TextObject.Font
		if seen[id] {
			continue
		}
		seen[id] = true
		data, err := e.currentEditor.FontDataAt(pageIndex, fontPath, id)
		if err != nil {
			return nil, err
		}
		_, data, _, _, err = basefont.FixDataAggressive(data, true, false)
		if err != nil {
			return nil, err
		}
		font := map[string]any{}
		font["id"] = id
		font["bytes"] = bytesToJS(data)
		fonts = append(fonts, font)
	}
	result["fonts"] = fonts
	return successResult(result), nil
}

// textSelectionSource 将库层逐字定位转换为选区局部坐标及分段字体样式
// 入参: parts 预览文字图元, box 原始选区边界, value 完整原文, mapped 是否使用原字形映射
// 返回: map[string]any 定位预览, error 字形映射错误
func (e *businessEngine) textSelectionSource(parts []ofdgo.TextSelectionPart, box ofdgo.Box, value string, mapped bool) (map[string]any, error) {
	runs := make([]any, 0, len(parts))
	glyphs := make(map[int]string)
	offset := 0
	logical, cursor := []rune(value), 0
	for _, part := range parts {
		if part.Deleted {
			continue
		}
		text := part.TextObject
		originX, originY := part.Matrix.Transform(0, 0)
		x1, y1 := part.Matrix.Transform(1, 0)
		x2, y2 := part.Matrix.Transform(0, 1)
		sx, sy := math.Hypot(x1-originX, y1-originY), math.Hypot(x2-originX, y2-originY)
		if sy == 0 {
			sy = 1
		}
		if sx == 0 {
			sx = sy
		}
		scale := text.HScale
		if scale == 0 {
			scale = 1
		}
		for _, transform := range text.CGTransform {
			if !mapped {
				break
			}
			if transform.CodeCount != transform.GlyphCount {
				return nil, fmt.Errorf("text selection contains ambiguous glyph mapping")
			}
			for i, value := range strings.Fields(transform.Glyphs) {
				glyph, err := strconv.ParseUint(value, 10, 16)
				if err != nil {
					return nil, err
				}
				glyphs[offset+transform.CodePosition+i] = string(rune(0xF0000 + glyph))
			}
		}
		alpha := 255
		if text.Alpha != nil {
			alpha = int(*text.Alpha)
		}
		chars := []rune(strings.ReplaceAll(text.Text(), "\n", ""))
		if len(chars) != len(part.Points) {
			return nil, fmt.Errorf("text selection positions do not match characters")
		}
		for i, char := range chars {
			x, y := part.Matrix.Transform(part.Points[i].X, part.Points[i].Y)
			line := false
			for cursor < len(logical) && logical[cursor] == '\n' {
				if line || len(runs) == 0 {
					runs = append(runs, map[string]any{"text": "", "x": x - box.X, "y": y - box.Y - text.Size*sy,
						"positions": [][2]float64{}, "line": line, "font": text.Font, "size": text.Size * sy})
				}
				line = true
				cursor++
			}
			if cursor >= len(logical) || logical[cursor] != char {
				return nil, fmt.Errorf("text selection preview does not match content")
			}
			cursor++
			runs = append(runs, map[string]any{"text": string(char), "x": x - box.X, "y": y - box.Y,
				"positions": [][2]float64{{x - box.X, y - box.Y}}, "line": line, "font": text.Font,
				"size": text.Size * sy, "scale": scale * sx / sy, "rotation": 0,
				"weight": text.Weight, "italic": text.Italic, "alpha": alpha, "color": e.richTextColorHex(part.Color)})
		}
		offset += len(chars)
	}
	for cursor < len(logical) && logical[cursor] == '\n' && len(runs) > 0 {
		last := runs[len(runs)-1].(map[string]any)
		runs = append(runs, map[string]any{"text": "", "x": float64(0), "y": last["y"].(float64) + last["size"].(float64),
			"positions": [][2]float64{}, "line": true, "font": last["font"], "size": last["size"]})
		cursor++
	}
	if cursor != len(logical) {
		return nil, fmt.Errorf("text selection preview is incomplete")
	}
	return map[string]any{"runs": runs, "glyphs": glyphs}, nil
}

// readTextSelectionEdit 将完整草稿转为码点范围修改或显式富文本重排
// 入参: args 编辑参数, analysis 原始选区
// 返回: ofdgo.TextSelectionEdit 修改内容, error 参数错误
func (e *businessEngine) readTextSelectionEdit(args []platformValue, analysis ofdgo.TextSelectionAnalysis) (ofdgo.TextSelectionEdit, error) {
	old, next := []rune(analysis.Text), []rune(args[2].String())
	start, end, tail := 0, len(old), len(next)
	for start < end && start < tail && old[start] == next[start] {
		start++
	}
	for end > start && tail > start && old[end-1] == next[tail-1] {
		end--
		tail--
	}
	edit := ofdgo.TextSelectionEdit{Start: start, End: end, Text: string(next[start:tail])}
	if !isNilValue(args[3]) {
		var err error
		edit.FontData, err = e.bytesFromJS(args[3])
		if err != nil {
			return edit, err
		}
	}
	if !isNilValue(args[4]) {
		edit.Size = args[4].Float()
	}
	if !isNilValue(args[5]) {
		value := args[5].String()
		if len(value) != 7 || value[0] != '#' {
			return edit, fmt.Errorf("invalid RGB color %q", value)
		}
		rgb, err := hex.DecodeString(value[1:])
		if err != nil {
			return edit, err
		}
		edit.Color = fmt.Sprintf("%d %d %d", rgb[0], rgb[1], rgb[2])
	}
	if len(args) > 6 && optionalBool(args[6]) && len(next) > 0 {
		value := analysis.RichText
		var replacement []ofdgo.RichTextRun
		if tail > start {
			part, err := value.Slice(start, start)
			if tail-start == end-start {
				part, err = value.Slice(start, end)
			}
			if err != nil {
				return edit, err
			}
			if tail-start == end-start {
				offset := start
				for _, run := range part.Runs {
					count := len([]rune(run.Text))
					replacement = append(replacement, ofdgo.RichTextRun{Text: string(next[offset : offset+count]), Format: run.Format})
					offset += count
				}
			} else {
				replacement = []ofdgo.RichTextRun{{Text: edit.Text, Format: part.Runs[0].Format}}
			}
		}
		if err := value.Replace(start, end, replacement); err != nil {
			return edit, err
		}
		value.Layout.AutoBidi = true
		edit.Reflow = &value
	}
	return edit, nil
}

// previewTextSelection 预览联合修改，不改变文档资源及撤销记录
// 入参: args 页码、图元路径、内容、字体数据、字号、颜色和重排标记
// 返回: any 定位预览, error 编辑错误
func (e *businessEngine) previewTextSelection(args []platformValue) (any, error) {
	selection, err := e.readTextSelection(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	analysis, err := e.currentEditor.AnalyzeTextSelection(args[0].Int(), selection)
	if err != nil {
		return nil, err
	}
	edit, err := e.readTextSelectionEdit(args, analysis)
	if err != nil {
		return nil, err
	}
	preview, err := e.currentEditor.PreviewTextSelection(args[0].Int(), analysis.Selection, edit)
	if err != nil {
		return nil, err
	}
	return e.textSelectionSource(preview.Parts, analysis.Bounds, preview.Text, len(edit.FontData) == 0)
}

// updateTextSelection 原子提交联合修改并恢复删除或重排后的选区
// 入参: args 页码、图元路径、内容、字体数据、字号、颜色和重排标记
// 返回: any 文档及选区信息, error 编辑错误
func (e *businessEngine) updateTextSelection(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	ids := e.stringsFromJS(args[1])
	selection, err := e.readTextSelection(ids)
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	analysis, err := e.currentEditor.AnalyzeTextSelection(page, selection)
	if err != nil {
		return nil, err
	}
	edit, err := e.readTextSelectionEdit(args, analysis)
	if err != nil {
		return nil, err
	}
	var updated ofdgo.TextSelection
	result, err := e.changeAtomicObjects(func() error {
		var updateErr error
		updated, updateErr = e.currentEditor.UpdateTextSelectionWithResult(page, analysis.Selection, edit)
		return updateErr
	})
	if err != nil {
		return nil, err
	}
	selected := append([]string{}, updated.IDs...)
	for _, index := range updated.Indexes {
		key := ids[0][:strings.LastIndex(ids[0], "/")]
		selected = append(selected, fmt.Sprintf("%s/%d", key, index))
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: selected}, nil
}

// updateText 修改文字，null内容保留定位且允许替换字体，null字体数据和颜色沿用对象属性
// 入参: args 页码、对象标识、内容、字体数据、字号、颜色及可选重排标记
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) updateText(args []platformValue) (any, error) {
	return e.changeObjects(func() error { return e.applyTextUpdate(args) })
}

// applyTextUpdate 在当前事务中修改文字及字体，不刷新会话
// 入参: args 页码、对象标识、内容、字体数据、字号、颜色及可选重排标记
// 返回: error 字体、排版或提交错误
func (e *businessEngine) applyTextUpdate(args []platformValue) error {
	page, id := args[0].Int(), args[1].String()
	object, err := e.currentEditor.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "TextObject" || object.TextObject == nil {
		return fmt.Errorf("object %q is not text", id)
	}
	if !isNilValue(args[3]) {
		data, err := e.bytesFromJS(args[3])
		if err != nil {
			return err
		}
		value := object.TextObject.Text()
		if !isNilValue(args[2]) {
			value = args[2].String()
		}
		if err := e.checkFontGlyphs(data, value); err != nil {
			return err
		}
		object.TextObject.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
	}
	if !isNilValue(args[2]) {
		if args[4].Float() == object.TextObject.Size || len(args) > 6 && optionalBool(args[6]) {
			style := ofdgo.TextStyle{Reflow: len(args) > 6 && optionalBool(args[6])}
			if style.Reflow {
				style.Size = args[4].Float()
			}
			if !isNilValue(args[3]) {
				style.Font = object.TextObject.Font
			}
			if !isNilValue(args[5]) {
				var fill ofdgo.FillColor
				if err := e.setEditorColor(&fill, args[5].String()); err != nil {
					return err
				}
				style.Color = fill.Value
			}
			return e.currentEditor.UpdateTextContent(page, id, args[2].String(), style)
		}
		object.TextObject.Size = args[4].Float()
		_, layout := object.TextObject.TextLayout()
		if err := e.currentEditor.LayoutText(object.TextObject, args[2].String(), layout); err != nil {
			return err
		}
	} else if len(args) > 4 && !isNilValue(args[4]) && args[4].Type() == platformTypeNumber {
		if size := args[4].Float(); size > 0 {
			object.TextObject.Size = size
		}
	}
	if !isNilValue(args[5]) {
		if err := e.setTextColor(object.TextObject, args[5].String()); err != nil {
			return err
		}
	}
	return e.currentEditor.UpdateObject(page, id, object)
}

// checkFontGlyphs 只检查候选字体，不注册资源或改变文档
// 入参: data 字体数据, value 待替换文字
// 返回: error 缺字或字体格式错误
func (e *businessEngine) checkFontGlyphs(data []byte, value string) error {
	missing, err := (ofdgo.FontFile{Data: data}).MissingGlyphs(0, value)
	if err != nil {
		return err
	}
	if missing != "" {
		return &ofdgo.MissingGlyphError{Characters: missing}
	}
	return nil
}

// checkTextFont 为画布输入预检候选字体
// 入参: args 字体数据和输入文字
// 返回: any 空结果, error 缺字或字体格式错误
func (e *businessEngine) checkTextFont(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	return nil, e.checkFontGlyphs(data, args[1].String())
}

// styleText 批量修改文字样式，字体预检通过后交由库原子提交
// 入参: args 页码、对象标识、字体数据、字号和颜色，null字体与颜色保持原值
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) styleText(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page, ids := args[0].Int(), e.stringsFromJS(args[1])
		style := ofdgo.TextStyle{Size: args[3].Float()}
		if !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			var value strings.Builder
			for _, id := range ids {
				object, err := e.editorObjectAt(page, id)
				if err != nil {
					return err
				}
				if object.Type == "TextObject" {
					if object.TextObject == nil {
						return fmt.Errorf("object %q is not text", id)
					}
					value.WriteString(object.TextObject.Text())
				} else {
					path, err := e.compositePath(id)
					if err != nil {
						return err
					}
					text, err := e.currentEditor.TargetRichText(page, path)
					if err != nil {
						return err
					}
					value.WriteString(text.Text())
				}
			}
			if err := e.checkFontGlyphs(data, value.String()); err != nil {
				return err
			}
			style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
			if err != nil {
				return err
			}
		}
		if !isNilValue(args[4]) {
			var color ofdgo.FillColor
			if err := e.setEditorColor(&color, args[4].String()); err != nil {
				return err
			}
			style.Color = color.Value
		}
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.StyleTargetsText(page, paths, style)
	})
}

// formatText 批量修改选区格式，未指定的属性保持各自原值
// 入参: args 页面索引、完整路径数组、格式JSON及可选显式重排标志
// 返回: any 文档信息, error 校验或提交错误
func (e *businessEngine) formatText(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var patch ofdgo.TextFormatPatch
		if err := json.Unmarshal([]byte(args[2].String()), &patch); err != nil {
			return err
		}
		for _, value := range []*string{patch.Color, patch.Background} {
			if value == nil || *value == "" {
				continue
			}
			var color ofdgo.FillColor
			if err := e.setEditorColor(&color, *value); err != nil {
				return err
			}
			*value = color.Value
		}
		if len(args) > 3 && optionalBool(args[3]) {
			return e.currentEditor.ReflowTargetsText(args[0].Int(), paths, patch)
		}
		return e.currentEditor.FormatTargetsText(args[0].Int(), paths, patch)
	})
}

// styleTextFonts 预检并原子导入各款式字体，批量替换文字字体及粗斜体
// 入参: args 页面索引、完整路径、款式映射JSON、字体数据集合及重排标记
// 返回: any 文档信息, error 字体或编辑错误
func (e *businessEngine) styleTextFonts(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var changes []ofdgo.TextFontChange
		if err := json.Unmarshal([]byte(args[2].Get("changes").String()), &changes); err != nil {
			return err
		}
		fonts := make(map[string]string)
		input := args[2].Get("fonts")
		if isArrayValue(input) {
			for index := 0; index < input.Length(); index++ {
				entry := input.Index(index)
				data, err := e.bytesFromJS(entry.Get("data"))
				if err != nil {
					return err
				}
				if err := e.checkFontGlyphs(data, entry.Get("text").String()); err != nil {
					return err
				}
				id, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
				if err != nil {
					return err
				}
				fonts[entry.Get("key").String()] = id
			}
		}
		for index := range changes {
			if id, ok := fonts[changes[index].To.Font]; ok {
				changes[index].To.Font = id
			}
		}
		return e.currentEditor.StyleTargetsFonts(args[0].Int(), paths, changes, optionalBool(args[2].Get("reflow")))
	})
}

// layoutTexts 批量修改段落增量，未指定的选项沿用各对象原值
// 入参: args 页面索引、完整路径数组和段落JSON
// 返回: any 文档信息, error 校验或提交错误
func (e *businessEngine) layoutTexts(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var patch struct {
			ofdgo.RichTextParagraph
			Wrap *bool `json:"wrap"`
		}
		if err := json.Unmarshal([]byte(args[2].String()), &patch); err != nil {
			return err
		}
		return e.currentEditor.LayoutTargetsText(args[0].Int(), paths, patch.RichTextParagraph, patch.Wrap)
	})
}

// pageFontName 按当前页面局部资源优先查找字体名称，不触发全书页面扫描
// 入参: index 页面索引, id 字体资源标识
// 返回: string 字体名称
func (e *businessEngine) pageFontName(index int, id string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || id == "" {
		return ""
	}
	source, _ := e.currentSession.pageContent(index)
	if font, ok := e.currentSession.Reader.PageFont(source, id); ok {
		return font.FontName
	}
	return ""
}

// templateFontLookup 构造带缓存的模板局部字体名称查询器，单次作用域内最多读取一次模板页内容
// 入参: ctx 取消Context, revision 编辑器修订版, templateID 模板标识, tplPage 可选模板页定义
// 返回: func(string) string 字体标识到字体名称的查询闭包
func (e *businessEngine) templateFontLookup(ctx context.Context, revision uint64, templateID string, tplPage ofdgo.Page) func(string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || templateID == "" {
		return nil
	}
	normID := normalizeTemplateID(templateID)
	if normID == "" {
		return nil
	}
	loaded := false
	var tplContent *ofdgo.PageContent
	local := make(map[string]string)
	return func(fontID string) string {
		if fontID == "" {
			return ""
		}
		if name, ok := local[fontID]; ok {
			return name
		}
		if name, ok := e.currentSession.editorObjCache.getTemplateFontName(revision, normID, fontID); ok {
			local[fontID] = name
			return name
		}
		if !loaded {
			loaded = true
			if tplPage.BaseLoc == "" && e.currentSession.doc != nil {
				for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
					if normalizeTemplateID(tpl.ID) == normID {
						tplPage = ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}
						break
					}
				}
			}
			if tplPage.BaseLoc != "" {
				if content, err := e.currentSession.Reader.PageContentContext(ctx, tplPage); err == nil {
					tplContent = content
				}
			}
		}
		if tplContent == nil {
			return ""
		}
		name := ""
		if font, ok := e.currentSession.Reader.PageFont(tplContent, fontID); ok {
			name = font.FontName
		}
		local[fontID] = name
		e.currentSession.editorObjCache.setTemplateFontNames(revision, normID, map[string]string{fontID: name})
		return name
	}
}

// templateFontName 优先按模板页局部资源查找字体名称并复用模板字体缓存
// 入参: templateID 模板标识, id 字体资源标识
// 返回: string 字体名称
func (e *businessEngine) templateFontName(templateID, id string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || e.currentSession.doc == nil || id == "" {
		return ""
	}
	revision := e.currentSession.revision
	if e.currentEditor != nil {
		revision = e.currentEditor.Revision()
	}
	lookup := e.templateFontLookup(e.operationContext(), revision, templateID, ofdgo.Page{})
	if lookup == nil {
		return ""
	}
	return lookup(id)
}

// resolveFontName 按模板局部资源优先、页面局部与文档资源回退的顺序解析字体名称
// 入参: pageIndex 页面索引, templateID 模板标识, fontID 字体资源标识, tplLookup 可选的已预备模板字体查询器
// 返回: string 字体名称
func (e *businessEngine) resolveFontName(pageIndex int, templateID, fontID string, tplLookup func(string) string) string {
	if fontID == "" {
		return ""
	}
	if tplLookup != nil {
		if name := tplLookup(fontID); name != "" {
			return name
		}
	} else if templateID != "" {
		if name := e.templateFontName(templateID, fontID); name != "" {
			return name
		}
	}
	return e.pageFontName(pageIndex, fontID)
}

// editorRichText 将富文本复合图元作为一个文本框提供给编辑器
// 入参: item 浏览器对象, object 标准复合图元, value 富文本, index 页面索引, local 局部编辑框, matrix 页面变换
func (e *businessEngine) editorRichText(item map[string]any, object ofdgo.GraphicObject, value ofdgo.RichText, index int, local ofdgo.Box, matrix ofdgo.Matrix) {
	e.editorRichTextScoped(item, object, value, index, local, matrix, "", nil)
}

// editorRichTextScoped 按指定模板或页面字体作用域将富文本复合图元转换为文本框
// 入参: item 浏览器对象, object 标准复合图元, value 富文本, index 页面索引, local 局部编辑框, matrix 页面变换, templateID 模板标识, tplLookup 可选模板字体查询器
func (e *businessEngine) editorRichTextScoped(item map[string]any, object ofdgo.GraphicObject, value ofdgo.RichText, index int, local ofdgo.Box, matrix ofdgo.Matrix, templateID string, tplLookup func(string) string) {
	if len(value.Runs) == 0 || object.CompositeObject == nil || object.CompositeObject.Clips != nil {
		return
	}
	width := local.W
	_, contentBounds, err := e.currentEditor.LayoutRichText(value, width)
	if err != nil {
		return
	}
	height := contentBounds.Y + contentBounds.H
	format, layout := value.Runs[0].Format, value.Layout
	selection := contentBounds
	if !value.AutoWidth || layout.Wrap {
		selection = ofdgo.Box{W: width, H: height}
	}
	frame := matrix.TransformBox(selection)
	var content strings.Builder
	for _, run := range value.Runs {
		content.WriteString(run.Text)
	}
	item["actualType"], item["type"], item["richText"] = object.Type, "TextObject", e.browserRichText(value)
	item["text"], item["font"], item["fontName"], item["size"] = content.String(), format.Font, e.resolveFontName(index, templateID, format.Font, tplLookup), format.Size
	item["color"] = e.richTextColorHex(format.Color)
	item["bold"], item["italic"], item["underline"], item["strikeout"], item["shadow"] = format.Bold, format.Italic, format.Underline, format.Strikeout, format.Shadow
	item["background"] = ""
	if format.Background != "" {
		item["background"] = e.richTextColorHex(format.Background)
	}
	item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
	item["letterSpacing"], item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LetterSpacing, layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
	item["paragraphWidth"], item["bounds"] = width, e.editorBox(frame)
	item["x"], item["y"], item["width"], item["height"] = frame.X, frame.Y, frame.W, frame.H
	item["textFrame"] = map[string]any{"width": width, "height": height, "matrix": e.editorMatrix(matrix)}
	capabilities := item["capabilities"].(map[string]any)
	for _, key := range []string{"textContent", "rewriteText", "replaceFont", "reflow", "layoutKnown", "paint"} {
		capabilities[key] = true
	}
	capabilities["children"], capabilities["ungroup"] = false, false
	capabilities["stretch"] = false
	if capabilities["reasonCode"] == string(ofdgo.EditUnsupportedObject) && capabilities["transform"] == true && capabilities["copy"] == true {
		delete(capabilities, "reason")
		delete(capabilities, "reasonCode")
	}
}

// getRichText 读取文字分段与段落选项，颜色转换为浏览器RGB格式
// 入参: args 页码、对象标识和可选显式重排标记
// 返回: any 富文本快照及可选编辑框，无法提升时返回unsupported, error 读取或排版错误
func (e *businessEngine) getRichText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	path, err := e.compositePath(args[1].String())
	if err != nil {
		return nil, err
	}
	value, frame, matrix, err := e.currentEditor.PrepareRichText(args[0].Int(), path, len(args) > 2 && args[2].Bool())
	var editError *ofdgo.EditError
	if len(args) > 2 && (errors.Is(err, ofdgo.ErrNotRichText) || errors.As(err, &editError) && editError.Code == ofdgo.EditLayoutRequired) {
		return map[string]any{"unsupported": true}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(args) > 2 {
		pageBox, err := e.editorPageBox(args[0].Int())
		if err != nil {
			return nil, err
		}
		if pageBox.X != 0 || pageBox.Y != 0 {
			matrix = ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y).Multiply(matrix)
		}
		return map[string]any{"model": e.browserRichText(value), "frame": map[string]any{
			"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix),
		}}, nil
	}
	return e.browserRichText(value), nil
}

// richTextFonts 提供跨文档文字复制所需的独立字体数据
// 入参: args 富文本JSON
// 返回: any 字体集合, error 读取错误
func (e *businessEngine) richTextFonts(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	value, err := e.readRichText(args[0])
	if err != nil {
		return nil, err
	}
	fonts, err := e.currentEditor.RichTextFonts(value)
	if err != nil {
		return nil, err
	}
	result := make([]any, 0, len(fonts))
	for key, data := range fonts {
		_, data, _, _, err = basefont.FixDataAggressive(data, false, false)
		if err != nil {
			return nil, err
		}
		result = append(result, map[string]any{"key": key, "data": bytesToJS(data)})
	}
	return successResult(result), nil
}

// browserRichText 提供独立富文本快照和浏览器颜色，不改变库层样式
// 入参: value 库层富文本
// 返回: map[string]any 文字分段和段落选项
func (e *businessEngine) browserRichText(value ofdgo.RichText) map[string]any {
	runs := make([]any, len(value.Runs))
	for i, run := range value.Runs {
		format := run.Format
		background := ""
		if format.Background != "" {
			background = e.richTextColorHex(format.Background)
		}
		runs[i] = map[string]any{"text": run.Text, "format": map[string]any{
			"font": format.Font, "size": format.Size, "color": e.richTextColorHex(format.Color),
			"bold": format.Bold, "italic": format.Italic, "underline": format.Underline,
			"strikeout": format.Strikeout, "shadow": format.Shadow, "background": background,
		}}
	}
	paragraphs := make([]any, len(value.Paragraphs))
	for i, paragraph := range value.Paragraphs {
		entry := map[string]any{"align": paragraph.Align}
		for key, value := range map[string]*float64{"lineHeight": paragraph.LineHeight, "letterSpacing": paragraph.LetterSpacing, "leftIndent": paragraph.LeftIndent, "rightIndent": paragraph.RightIndent, "firstLineIndent": paragraph.FirstLineIndent} {
			if value != nil {
				entry[key] = *value
			}
		}
		paragraphs[i] = entry
	}
	layout := value.Layout
	return map[string]any{"autoWidth": value.AutoWidth, "runs": runs, "paragraphs": paragraphs, "layout": map[string]any{
		"autoBidi": layout.AutoBidi, "shape": layout.Shape,
		"shaping": map[string]any{
			"Bidi": layout.Shaping.Bidi, "Direction": layout.Shaping.Direction,
			"Script": layout.Shaping.Script, "Language": layout.Shaping.Language, "Features": layout.Shaping.Features,
		},
		"wrap": layout.Wrap, "align": layout.Align, "lineHeight": layout.LineHeight,
		"letterSpacing": layout.LetterSpacing, "leftIndent": layout.LeftIndent,
		"rightIndent": layout.RightIndent, "firstLineIndent": layout.FirstLineIndent,
	}}
}

// richTextColorHex 将富文本的RGB分量转换为浏览器颜色，不套用文档颜色空间
// 入参: value RGB分量
// 返回: string 十六进制颜色
func (e *businessEngine) richTextColorHex(value string) string {
	var r, g, b int
	fmt.Sscan(value, &r, &g, &b)
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

// readRichText 读取浏览器富文本并转换显式RGB颜色
// 入参: value 富文本JSON
// 返回: ofdgo.RichText 库层快照, error 数据错误
func (e *businessEngine) readRichText(value platformValue) (ofdgo.RichText, error) {
	var text ofdgo.RichText
	if err := json.Unmarshal([]byte(value.String()), &text); err != nil {
		return text, err
	}
	for i := range text.Runs {
		format := &text.Runs[i].Format
		for _, field := range []*string{&format.Color, &format.Background} {
			parsed, err := parseBrowserRGB(*field)
			if err != nil {
				return text, err
			}
			*field = parsed
		}
	}
	return text, nil
}

// saveRichText 原子保存文字、样式和新增字体，空标识创建文本框
// 入参: args 页码、标识、富文本JSON、边界及重排标记、可选字体集合和父路径
// 返回: any 文档信息及文字选区, error 错误信息
func (e *businessEngine) saveRichText(args []platformValue) (any, error) {
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	result, err := e.changeObjects(func() error {
		if len(args) > 4 {
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
		}
		box := args[3]
		if !isNilValue(box) && box.Get("reflow").Type() == platformTypeBoolean && box.Get("reflow").Bool() {
			path, err := e.compositePath(id)
			if err != nil {
				return err
			}
			return e.currentEditor.ReflowRichText(page, path, value)
		}
		if id != "" {
			path, err := e.compositePath(id)
			if err != nil {
				return err
			}
			offset, width := 0.0, 0.0
			if !isNilValue(box) && box.Get("frameWidth").Type() == platformTypeNumber {
				width = box.Get("frameWidth").Float()
				if box.Get("frameOffset").Type() == platformTypeNumber {
					offset = box.Get("frameOffset").Float()
				}
			}
			return e.currentEditor.UpdateTargetRichText(page, path, value, offset, width)
		}
		targetBox, err := e.pageBoxFromViewport(page, ofdgo.Box{X: box.Get("x").Float(), Y: box.Get("y").Float(), W: box.Get("width").Float(), H: box.Get("height").Float()})
		if err != nil {
			return err
		}
		if len(args) > 5 {
			if key := optionalString(args[5]); key != "" {
				path, err := e.compositePath(key)
				if err != nil {
					return err
				}
				index, err := e.currentEditor.AddCompositeRichText(page, path, targetBox, value)
				id = fmt.Sprintf("%s/%d", key, index)
				return err
			}
		}
		id, err = e.currentEditor.AddRichText(page, targetBox, value)
		return err
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{id}}, nil
}

// importRichTextFonts 在当前事务内注册实际使用的新字体并替换临时标识
// 入参: value 富文本快照, fonts 浏览器字体集合
// 返回: error 数据或字体错误
func (e *businessEngine) importRichTextFonts(value *ofdgo.RichText, fonts platformValue) error {
	if isNilValue(fonts) {
		return nil
	}
	data := make(map[string][]byte)
	for i := 0; i < fonts.Length(); i++ {
		entry := fonts.Index(i)
		key := entry.Get("key").String()
		if key == "" || data[key] != nil {
			return fmt.Errorf("invalid rich text font key")
		}
		bytes, err := e.bytesFromJS(entry.Get("data"))
		if err != nil {
			return err
		}
		data[key] = bytes
	}
	imported, err := e.currentEditor.ImportRichText(*value, data)
	if err != nil {
		return err
	}
	*value = imported
	return nil
}

// previewRichText 使用库层排版校验富文本并测量边界，临时资源及历史始终回滚
// 入参: args 页码、对象标识、富文本JSON、局部宽度和可选字体集合
// 返回: any 局部边界, error 排版错误
func (e *businessEngine) previewRichText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	var result map[string]any
	finished := errors.New("rich text preview complete")
	err = e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		if len(args) > 4 {
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
		}
		width := args[3].Float()
		_, bounds, err := editor.LayoutRichText(value, width)
		if err != nil {
			return err
		}
		result = map[string]any{"x": bounds.X, "y": bounds.Y, "width": bounds.W, "height": bounds.H}
		return finished
	})
	if !errors.Is(err, finished) {
		return nil, err
	}
	return result, nil
}

// setTextColor 将浏览器RGB色值写入文字对象，保留颜色透明度
// 入参: object 文字对象, value 十六进制色值
// 返回: error 错误信息
func (e *businessEngine) setTextColor(object *ofdgo.TextObject, value string) error {
	if object.FillColor == nil {
		object.FillColor = &ofdgo.FillColor{}
	}
	return e.setEditorColor(object.FillColor, value)
}

// insertText 使用选定字体创建文字对象
// 入参: args 页码、内容、字体数据、横纵坐标、字号、颜色、框宽、折行、对齐、行距、字距及左右和首行缩进
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[2])
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	content, err := e.currentSession.pageContent(page)
	if err != nil {
		return nil, err
	}
	box, err := e.currentSession.pageBox(page, content)
	if err != nil {
		return nil, err
	}
	x, y := args[3].Float(), args[4].Float()
	width := args[7].Float()
	if width == 0 {
		width = 80
	}
	box = ofdgo.Box{X: x + box.X, Y: y + box.Y, W: math.Min(width, box.W-x), H: box.H - y}
	var id string
	if err := e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		fontID, err := editor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
		object := ofdgo.GraphicObject{Type: "TextObject", TextObject: &ofdgo.TextObject{
			Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H),
			Font:     fontID, Size: args[5].Float(),
		}}
		if err := editor.LayoutText(object.TextObject, args[1].String(), ofdgo.TextLayout{AutoBidi: true, Wrap: args[8].Bool(), Align: args[9].String(), LineHeight: args[10].Float(), LetterSpacing: args[11].Float(), LeftIndent: args[12].Float(), RightIndent: args[13].Float(), FirstLineIndent: args[14].Float()}); err != nil {
			return err
		}
		if err := e.setTextColor(object.TextObject, args[6].String()); err != nil {
			return err
		}
		id, err = e.addEditorObject(page, object, args[15:])
		return err
	}); err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// layoutText 调整文字框和段落排版，保留软换行前的原文
// 入参: args 页码、对象标识、本地左侧偏移、宽度、折行、对齐、行距、字距及左右和首行缩进
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) layoutText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	return e.changeObjects(func() error {
		return e.layoutEditorText(args[0].Int(), ofdgo.ObjectPath{ID: args[1].String()}, args[2:])
	})
}

// layoutEditorText 将正文和组合内文字的段落调整交给库统一处理
// 入参: page 页面索引, path 完整对象路径, args 偏移、宽度及段落选项
// 返回: error 排版或提交错误
func (e *businessEngine) layoutEditorText(page int, path ofdgo.ObjectPath, args []platformValue) error {
	offset, width := 0.0, 0.0
	if !isNilValue(args[0]) {
		offset, width = args[0].Float(), args[1].Float()
	}
	layout := ofdgo.TextLayout{AutoBidi: true, Wrap: args[2].Bool(), Align: args[3].String(), LineHeight: args[4].Float(), LetterSpacing: args[5].Float(), LeftIndent: args[6].Float(), RightIndent: args[7].Float(), FirstLineIndent: args[8].Float()}
	return e.currentEditor.LayoutTextFrame(page, path, layout, offset, width)
}

// replaceImage 替换图片资源并更新预览
// 入参: args 页码、对象标识、图片数据和适应方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) replaceImage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[2])
	if err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.ReplaceImage(args[0].Int(), args[1].String(), data, args[3].String()); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// alignObject 将对象对齐页面并更新预览
// 入参: args 页码、对象标识和对齐方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) alignObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.AlignObject(args[0].Int(), args[1].String(), args[2].String()); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// transformObject 等比缩放后平移对象
// 入参: args 页码、对象标识、位移和缩放比例
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	dx, dy, err := e.pageTransformFromViewport(page, args[2].Float(), args[3].Float(), args[4].Float())
	if err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.TransformObject(page, id, dx, dy, args[4].Float()); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// reshapeObject 调整基本图形的尺寸或直线端点，保留绘制样式
// 入参: args 页码、对象标识和页面几何范围
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) reshapeObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	object, err := e.currentEditor.Object(page, id)
	if err != nil {
		return nil, err
	}
	if object.Type != "PathObject" || object.PathObject == nil {
		return nil, fmt.Errorf("object is not a path")
	}
	box := ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()}
	var reshaped ofdgo.PathObject
	if len(args) > 6 && args[6].Bool() {
		reshaped, err = object.PathObject.ReshapeFrame(box)
	} else {
		box, err = e.pageBoxFromViewport(page, box)
		if err == nil {
			reshaped, err = object.PathObject.Reshape(box)
		}
	}
	if err != nil {
		return nil, err
	}
	object.PathObject = &reshaped
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.UpdateObject(page, id, object); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// reshapeLine 修改直线端点与箭头类型，复用库层样式保留逻辑
// 入参: args 页码、对象标识、页面端点及箭头类型
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) reshapeLine(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page, id := args[0].Int(), args[1].String()
		object, err := e.currentEditor.Object(page, id)
		if err != nil {
			return err
		}
		if object.Type != "PathObject" || object.PathObject == nil {
			return fmt.Errorf("object is not a path")
		}
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		reshaped, err := object.PathObject.ReshapeLine(ofdgo.ShapeKind(args[6].String()), box)
		if err != nil {
			return err
		}
		object.PathObject = &reshaped
		return e.currentEditor.UpdateObject(page, id, object)
	})
}

// copyObjects 复制选区并返回新对象标识，复用字体和图片资源
// 入参: args 页码、对象标识列表和位移
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) copyObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	objects, err := e.currentEditor.Objects(args[0].Int(), e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	return e.copyEditorObjects(args[0].Int(), objects, args[2].Float(), args[3].Float())
}

// captureObjects 保存独立选区快照，不修改文档或历史
// 入参: args 页面索引、对象路径数组和剪贴板标识
// 返回: any 捕获结果, error 错误信息
func (e *businessEngine) captureObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	clipboard, err := e.captureEditorSelection(args[0].Int(), e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	clipboard.token = args[2].String()
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	packet, err := e.currentEditor.PrepareTargets(e.operationContext(), args[0].Int(), paths, true)
	if err != nil {
		return nil, err
	}
	e.clearPortableObjects()
	e.copiedObjects = clipboard
	e.portableObjects = &editorClipboard{token: clipboard.token, packet: packet}
	return successResult(nil), nil
}

// exportObjects 按需压缩已准备的独立选区，切换文档或版本不影响结果
// 入参: args 剪贴板标识
// 返回: any 可跨文档导入的选区包, error 标识或写入错误
func (e *businessEngine) exportObjects(args []platformValue) (any, error) {
	clipboard := e.portableObjects
	if clipboard == nil || clipboard.token != args[0].String() {
		return nil, fmt.Errorf("object clipboard is no longer available")
	}
	var output bytes.Buffer
	if _, err := clipboard.packet.WriteToWithOptions(e.operationContext(), &output, ofdgo.WriteOptions{}); err != nil {
		return nil, err
	}
	e.clearPortableObjects()
	return successResult(map[string]any{"bytes": bytesToJS(output.Bytes())}), nil
}

// discardObjects 释放被新剪贴板替代的选区，不影响后续捕获
// 入参: args 剪贴板标识
// 返回: any 清理结果, error 始终为nil
func (e *businessEngine) discardObjects(args []platformValue) (any, error) {
	token := args[0].String()
	if e.portableObjects != nil && e.portableObjects.token == token {
		e.clearPortableObjects()
	}
	if e.copiedObjects != nil && e.copiedObjects.token == token {
		e.copiedObjects = nil
	}
	return successResult(nil), nil
}

// exportSelection 将当前页选中的对象直接导出为独立单页OFD字节，不污染剪贴板或文档历史
// 入参: args 页面索引、对象路径数组及可选明文允许开关
// 返回: any 单页OFD字节数据, error 路径或写入错误
func (e *businessEngine) exportSelection(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	allowDecrypted := len(args) > 2 && optionalBool(args[2])
	var out bytes.Buffer
	if _, err := e.currentEditor.WriteTargetsTo(e.operationContext(), &out, page, paths, allowDecrypted); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(out.Bytes())}), nil
}

// pasteObjects 将当前文档的对象快照粘贴到目标页或指定复合容器内部
// 入参: args 目标页、剪贴板标识、横纵位移及可选父复合路径
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) pasteObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.copiedObjects == nil || e.copiedObjects.token != args[1].String() {
		return nil, fmt.Errorf("object clipboard is no longer available")
	}
	page := args[0].Int()
	dx, dy := args[2].Float(), args[3].Float()
	parentKey := ""
	if len(args) > 4 {
		parentKey = optionalString(args[4])
	}
	var ids []string
	var err error
	if parentKey != "" {
		var parent ofdgo.ObjectPath
		parent, err = e.compositePath(parentKey)
		if err != nil {
			return nil, err
		}
		box, boxErr := e.editorPageBox(page)
		if boxErr != nil {
			return nil, boxErr
		}
		var indexes []int
		indexes, err = e.currentEditor.PasteSelectionToComposite(page, parent, e.copiedObjects.selection, dx+box.X-e.copiedObjects.originX, dy+box.Y-e.copiedObjects.originY)
		for _, idx := range indexes {
			ids = append(ids, fmt.Sprintf("%s/%d", parentKey, idx))
		}
	} else {
		ids, err = e.pasteEditorSelection(page, e.copiedObjects, dx, dy)
	}
	if err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, ids}, err
}

// importObjects 将独立选区包导入当前文档，来源标签无需保持打开
// 入参: args 目标页、选区包和横纵位移
// 返回: any 文档信息及新选区, error 读取或导入错误
func (e *businessEngine) importObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[1])
	if err != nil {
		return nil, err
	}
	input, err := ofdgo.NewInput(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	defer input.Close()
	reader, err := ofdgo.NewReaderContext(e.operationContext(), input, ofdgo.WithCompatibility(e.compatibility))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	targetPage := args[0].Int()
	dstBox, err := e.editorPageBox(targetPage)
	if err != nil {
		return nil, err
	}
	dx, dy := args[2].Float(), args[3].Float()
	ctx := e.operationContext()
	if srcPage, srcErr := reader.PageContentByIndexContext(ctx, 0); srcErr == nil {
		if srcBox, boxErr := ofdgo.NewRenderer(reader).PageBoxContext(ctx, srcPage); boxErr == nil {
			dx += dstBox.X - srcBox.X
			dy += dstBox.Y - srcBox.Y
		}
	}
	objects, annotations, err := e.currentEditor.ImportSelectionContext(ctx, reader, targetPage, ofdgo.ObjectImportOptions{DX: dx, DY: dy, AllowDecrypted: true})
	if err != nil {
		return nil, err
	}
	for _, id := range annotations {
		objects = append(objects, "annotation:"+id)
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, objects}, err
}

// copyEditorObjects 复制快照并更新预览，返回新对象标识
// 入参: page 目标页, objects 对象快照, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) copyEditorObjects(page int, objects []ofdgo.GraphicObject, dx, dy float64) (any, error) {
	ids, err := e.currentEditor.CopyObjects(page, objects, dx, dy)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return e.editorSummary(), nil
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, ids}, err
}

// groupObjects 组合或解组并返回新的选区，复用单次历史提交
// 入参: args 页面索引、对象标识列表和是否解组
// 返回: any 文档及选区, error 错误信息
func (e *businessEngine) groupObjects(args []platformValue) (any, error) {
	var ids []string
	info, err := e.changeObjects(func() error {
		page, selected := args[0].Int(), e.stringsFromJS(args[1])
		var err error
		if args[2].Bool() {
			if len(selected) != 1 {
				return fmt.Errorf("ungrouping requires one object")
			}
			ids, err = e.currentEditor.UngroupObject(page, selected[0])
		} else {
			var id string
			id, err = e.currentEditor.GroupObjects(page, selected)
			ids = []string{id}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return editorSelectionInfo{info.(editorInfo), ids}, nil
}

// orderObjects 调整选区的绘制顺序
// 入参: args 页码、对象标识列表和层级动作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) orderObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.OrderObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// distributionAxes 获取画布选区可用的等间距分布方向
// 入参: args 页面索引和画布对象标识数组
// 返回: any 可用方向, error 路径或度量错误
func (e *businessEngine) distributionAxes(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	return e.currentEditor.DistributionAxes(args[0].Int(), paths)
}

// distributeObjects 按指定轴等距分布选区
// 入参: args 页面索引、对象标识数组和分布轴
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) distributeObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.DistributeObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// deleteObject 删除创作画布中选中的对象
// 入参: args 页码和对象标识
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) deleteObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if err := e.currentEditor.DeleteObject(args[0].Int(), args[1].String()); err != nil {
		return nil, err
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// changePage 管理创作文档的页面
// 入参: args 操作、页面索引及尺寸或目标索引
// 返回: any 文档信息和目标页面, error 错误信息
func (e *businessEngine) changePage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	index := args[1].Int()
	revision := e.currentEditor.Revision()
	var err error
	switch action := args[0].String(); action {
	case "add":
		index, err = e.currentEditor.AddPage(args[2].Float(), args[3].Float())
	case "copy":
		var copies []int
		copies, err = e.currentEditor.CopyPagesContext(e.operationContext(), []int{index})
		if err == nil && len(copies) > 0 {
			index = copies[0]
		}
	case "delete":
		if e.currentEditor.PageCount() == 1 {
			return nil, fmt.Errorf("the document must contain at least one page")
		}
		err = e.currentEditor.DeletePage(index)
		index = min(index, e.currentEditor.PageCount()-1)
	case "move":
		target := args[2].Int()
		err = e.currentEditor.MovePage(index, target)
		index = target
	case "resize":
		err = e.currentEditor.ResizePage(index, args[2].Float(), args[3].Float())
	case "rotate":
		err = e.currentEditor.RotatePage(index, args[2].Int())
	case "crop":
		err = e.currentEditor.CropPagesByMargins([]int{index}, args[2].Float(), args[3].Float(), args[4].Float(), args[5].Float())
	case "cropBox":
		var box ofdgo.Box
		box, err = cropBoxFromJS(args[2:])
		if err == nil {
			err = e.currentEditor.CropPages([]int{index}, box)
		}
	default:
		return nil, fmt.Errorf("unsupported page action %q", action)
	}
	if err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return editorPageInfo{e.editorSummary(), index}, nil
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	if err != nil {
		return nil, err
	}
	return editorPageInfo{info, index}, nil
}

// batchPages 按页码范围批量复制、删除、移动或调整页面尺寸
// 入参: args 操作、页码表达式及插入位置或宽高
// 返回: any 文档信息及目标页, error 错误信息
func (e *businessEngine) batchPages(args []platformValue) (any, error) {
	index := 0
	info, err := e.changeObjects(func() error {
		indexes, err := ofdgo.ParsePageRange(args[1].String(), e.currentEditor.PageCount())
		if err != nil {
			return err
		}
		switch args[0].String() {
		case "copy":
			copies, err := e.currentEditor.CopyPagesContext(e.operationContext(), indexes)
			if err == nil && len(copies) > 0 {
				index = copies[0]
			}
			return err
		case "delete":
			if len(indexes) == e.currentEditor.PageCount() {
				return fmt.Errorf("the document must contain at least one page")
			}
			if err := e.currentEditor.DeletePages(indexes); err != nil {
				return err
			}
			index = min(indexes[0], e.currentEditor.PageCount()-1)
			return nil
		case "move":
			at := args[2].Int()
			if at < 0 || at > e.currentEditor.PageCount() {
				return fmt.Errorf("page index %d out of range", at)
			}
			index = at
			for _, selected := range indexes {
				if selected < at {
					index--
				}
			}
			return e.currentEditor.MovePages(indexes, index)
		case "resize":
			index = indexes[0]
			return e.currentEditor.ResizePages(indexes, args[2].Float(), args[3].Float())
		case "rotate":
			index = indexes[0]
			return e.currentEditor.RotatePages(indexes, args[2].Int())
		case "crop":
			index = indexes[0]
			return e.currentEditor.CropPagesByMargins(indexes, args[2].Float(), args[3].Float(), args[4].Float(), args[5].Float())
		case "cropBox":
			box, boxErr := cropBoxFromJS(args[2:])
			if boxErr != nil {
				return boxErr
			}
			index = indexes[0]
			return e.currentEditor.CropPages(indexes, box)
		case "configure":
			if len(args) < 3 || isNilValue(args[2]) || args[2].Type() != platformTypeObject {
				return fmt.Errorf("missing page configure options")
			}
			cfg := args[2]
			index = indexes[0]
			wVal, hVal := cfg.Get("width"), cfg.Get("height")
			if !isNilValue(wVal) || !isNilValue(hVal) {
				if wVal.Type() != platformTypeNumber || hVal.Type() != platformTypeNumber {
					return fmt.Errorf("invalid page size")
				}
				if err := e.currentEditor.ResizePages(indexes, wVal.Float(), hVal.Float()); err != nil {
					return err
				}
			}
			if angleVal := cfg.Get("angle"); !isNilValue(angleVal) {
				if angleVal.Type() != platformTypeNumber {
					return fmt.Errorf("invalid page rotation angle")
				}
				if angle := angleVal.Int(); angle != 0 {
					if err := e.currentEditor.RotatePages(indexes, angle); err != nil {
						return err
					}
				}
			}
			if marginsVal := cfg.Get("margins"); !isNilValue(marginsVal) {
				if marginsVal.Type() != platformTypeObject {
					return fmt.Errorf("invalid page margins")
				}
				top, right, bottom, left := 0.0, 0.0, 0.0, 0.0
				if v := marginsVal.Get("top"); v.Type() == platformTypeNumber {
					top = v.Float()
				}
				if v := marginsVal.Get("right"); v.Type() == platformTypeNumber {
					right = v.Float()
				}
				if v := marginsVal.Get("bottom"); v.Type() == platformTypeNumber {
					bottom = v.Float()
				}
				if v := marginsVal.Get("left"); v.Type() == platformTypeNumber {
					left = v.Float()
				}
				if top != 0 || right != 0 || bottom != 0 || left != 0 {
					if err := e.currentEditor.CropPagesByMargins(indexes, top, right, bottom, left); err != nil {
						return err
					}
				}
			}
			if cropBoxVal := cfg.Get("cropBox"); !isNilValue(cropBoxVal) {
				box, boxErr := cropBoxFromJS([]platformValue{cropBoxVal})
				if boxErr != nil {
					return boxErr
				}
				if err := e.currentEditor.CropPages(indexes, box); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unsupported page action %q", args[0].String())
		}
	})
	if err != nil {
		return nil, err
	}
	return editorPageInfo{info.(editorInfo), index}, nil
}

// indexesFromJS 读取整数索引列表
// 入参: value JavaScript数组
// 返回: []int 索引列表
func (e *businessEngine) indexesFromJS(value platformValue) []int {
	if isNilValue(value) {
		return nil
	}
	indexes := make([]int, value.Length())
	for i := range indexes {
		indexes[i] = value.Index(i).Int()
	}
	return indexes
}

// moveOutline 调整目录顺序或层级
// 入参: args 源路径、目标父路径及插入索引
// 返回: any 文档及新路径, error 错误信息
func (e *businessEngine) moveOutline(args []platformValue) (any, error) {
	var path []int
	info, err := e.changeObjects(func() error {
		var err error
		path, err = e.currentEditor.MoveOutline(e.indexesFromJS(args[0]), e.indexesFromJS(args[1]), args[2].Int())
		return err
	})
	if err != nil {
		return nil, err
	}
	return editorOutlineInfo{info.(editorInfo), path}, nil
}

// captureStyle 保存单个对象样式来源，不改写文档
// 入参: args 页面索引、对象标识及可选内部范围
// 返回: any 空结果, error 错误信息
func (e *businessEngine) captureStyle(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) > 2 {
		if key := optionalString(args[2]); key != "" {
			path, err := e.compositePath(key)
			if err != nil {
				return nil, err
			}
			indexes, err := e.compositeIndexes(key, []string{args[1].String()})
			if err != nil {
				return nil, err
			}
			member, err := e.currentEditor.CompositeObject(args[0].Int(), path, indexes[0])
			if err != nil {
				return nil, err
			}
			object := member.Style()
			e.copiedStyle = &object
			return nil, nil
		}
	}
	object, err := e.currentEditor.Object(args[0].Int(), args[1].String())
	if err != nil {
		return nil, err
	}
	e.copiedStyle = &object
	return nil, nil
}

// pasteStyle 将保存的样式应用到同类型选区
// 入参: args 页面索引和对象标识列表
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) pasteStyle(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if e.copiedStyle == nil {
			return fmt.Errorf("style clipboard is empty")
		}
		return e.currentEditor.CopyStyle(args[0].Int(), e.stringsFromJS(args[1]), *e.copiedStyle)
	})
}

// resizeObjects 设置选区位置及尺寸
// 入参: args 页面索引、对象标识、横纵坐标及宽高
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) resizeObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		return e.currentEditor.ResizeObjects(page, e.stringsFromJS(args[1]), box)
	})
}

// changeOutline 新增、修改或删除层级目录
// 入参: args 操作、层级索引、标题及目标页面索引
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeOutline(args []platformValue) (any, error) {
	path := e.indexesFromJS(args[1])
	info, err := e.changeObjects(func() error {
		switch args[0].String() {
		case "add":
			var err error
			path, err = e.currentEditor.AddOutline(path, args[2].String(), args[3].Int())
			return err
		case "update":
			return e.currentEditor.UpdateOutline(path, args[2].String(), args[3].Int())
		case "delete":
			err := e.currentEditor.DeleteOutline(path)
			path = nil
			return err
		default:
			return fmt.Errorf("unsupported outline action %q", args[0].String())
		}
	})
	if err != nil {
		return nil, err
	}
	return editorOutlineInfo{info.(editorInfo), path}, nil
}

// styleObjects 原子更新对象外观和图案布局
// 入参: args 页面索引、对象标识数组及样式，省略字段保持原值
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) styleObjects(args []platformValue) (any, error) {
	style := e.objectStyle(args[2])
	linkField := args[2].Get("link")
	var link *ofdgo.AnnotationLink
	if !isNilValue(linkField) {
		if err := json.Unmarshal([]byte(linkField.String()), &link); err != nil {
			return nil, err
		}
	}
	var border *ofdgo.ImageBorderStyle
	if field := args[2].Get("borderStyle"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &border); err != nil {
			return nil, err
		}
	}
	appearance := ofdgo.ObjectAppearance{SetLink: !linkField.IsUndefined(), Link: link, Border: border}
	for i, key := range []string{"fillPatternStyle", "strokePatternStyle"} {
		if field := args[2].Get(key); !isNilValue(field) {
			var pattern ofdgo.PatternStyle
			if err := json.Unmarshal([]byte(field.String()), &pattern); err != nil {
				return nil, err
			}
			if i == 0 {
				appearance.FillPattern = &pattern
			} else {
				appearance.StrokePattern = &pattern
			}
		}
	}
	if field := args[2].Get("fillPaint"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &style.FillColor); err != nil {
			return nil, err
		}
	}
	if field := args[2].Get("strokePaint"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &style.StrokeColor); err != nil {
			return nil, err
		}
	}
	return e.changeObjects(func() error {
		if appearance.Link != nil && appearance.Link.Dest != nil {
			*appearance.Link.Dest = e.pageDestFromViewport(*appearance.Link.Dest)
		}
		if border != nil {
			if err := e.resolveStylePaint((*ofdgo.FillColor)(border.Color)); err != nil {
				return err
			}
		}
		for _, paint := range []*ofdgo.FillColor{style.FillColor, (*ofdgo.FillColor)(style.StrokeColor)} {
			if err := e.resolveStylePaint(paint); err != nil {
				return err
			}
		}
		appearance.Style = style
		return e.currentEditor.ApplyAppearance(args[0].Int(), e.stringsFromJS(args[1]), appearance)
	})
}

// resolveStylePaint 将渐变色标中的浏览器色值转换为文档颜色空间
// 入参: paint 颜色数据
// 返回: error 错误信息
func (e *businessEngine) resolveStylePaint(paint *ofdgo.FillColor) error {
	if paint == nil {
		return nil
	}
	if strings.HasPrefix(paint.Value, "#") {
		return e.setEditorColor(paint, paint.Value)
	}
	var segments []ofdgo.ShdSegment
	if paint.AxialShd != nil {
		segments = paint.AxialShd.Segment
	} else if paint.RadialShd != nil {
		segments = paint.RadialShd.Segment
	}
	for i := range segments {
		stop := &segments[i].Color
		if strings.HasPrefix(stop.Value, "#") {
			color := ofdgo.FillColor{Alpha: stop.Alpha}
			if err := e.setEditorColor(&color, stop.Value); err != nil {
				return err
			}
			*stop = ofdgo.ShdColor{Value: color.Value, ColorSpace: color.ColorSpace, Alpha: color.Alpha}
		}
	}
	return nil
}

// editorDashPattern 将内部对象的虚线长度格式化为页面毫米
// 入参: value 对象空间虚线长度, scale 页面描边倍率
// 返回: string 页面空间虚线长度，无法解析时保留原文
func (e *businessEngine) editorDashPattern(value string, scale float64) string {
	if scale == 1 || value == "" {
		return value
	}
	fields := strings.Fields(value)
	for i, field := range fields {
		number, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(number*scale) || math.IsInf(number*scale, 0) {
			return value
		}
		fields[i] = strconv.FormatFloat(number*scale, 'f', -1, 64)
	}
	return strings.Join(fields, " ")
}

// objectStyle 读取高级面板提交的外观字段，省略字段保持原值
// 入参: value 前端样式
// 返回: ofdgo.ObjectStyle 库层样式
func (e *businessEngine) objectStyle(value platformValue) ofdgo.ObjectStyle {
	style := ofdgo.ObjectStyle{}
	if field := value.Get("fill"); !isNilValue(field) {
		v := field.Bool()
		style.Fill = &v
	}
	if field := value.Get("stroke"); !isNilValue(field) {
		v := field.Bool()
		style.Stroke = &v
	}
	if field := value.Get("alpha"); !isNilValue(field) {
		v := field.Int()
		style.Alpha = &v
	}
	if field := value.Get("dashPattern"); !isNilValue(field) {
		v := field.String()
		style.DashPattern = &v
	}
	if field := value.Get("dashOffset"); !isNilValue(field) {
		v := field.Float()
		style.DashOffset = &v
	}
	if field := value.Get("cap"); !isNilValue(field) {
		v := field.String()
		style.Cap = &v
	}
	if field := value.Get("join"); !isNilValue(field) {
		v := field.String()
		style.Join = &v
	}
	return style
}

// clearImport 释放待导入文档及托管的跨格式临时资源
func (e *businessEngine) clearImport() {
	if e.pendingImport != nil {
		_ = e.pendingImport.Close()
		e.pendingImport = nil
	}
}

// loadImport 加载待导入文件的索引，支持OFD、PDF、XPS与OpenXPS，null参数清除待处理文件
// 入参: args 文档输入或null及可选凭据
// 返回: any 文档列表、页数及签名提示, error 错误信息
func (e *businessEngine) loadImport(args []platformValue) (any, error) {
	e.clearImport()
	if len(args) == 0 || isNilValue(args[0]) {
		return nil, nil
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
	var credentials ofdgo.Credentials
	hasCredentials := false
	if len(args) > 1 && !isNilValue(args[1]) {
		credentials, err = e.credentialsFromJS(args[1])
		if err != nil {
			return nil, err
		}
		hasCredentials = true
		defer clear(credentials.Password)
	}
	ctx := e.operationContext()
	rendererOpts := []ofdgo.RendererOption{ofdgo.WithRenderCompatibility(e.compatibility)}
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		dirs, sources := e.currentSession.Renderer.FontSources()
		if len(dirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
		}
		rendererOpts = append(rendererOpts, ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()))
	}
	importOpts := ofdgo.ExternalImportOptions{
		Compatibility:   e.compatibility,
		Runtime:         e.runtime,
		ReaderOptions:   []ofdgo.ReaderOption{ofdgo.WithCloser(input)},
		RendererOptions: rendererOpts,
	}
	if hasCredentials {
		importOpts.Credentials = &credentials
		importOpts.PasswordUTF8 = true
	}
	reader, err := ofdgo.OpenImportReader(ctx, input, importOpts)
	if err != nil {
		return nil, err
	}
	keep = true
	doc, err := reader.Doc()
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	if len(doc.Pages.Page) == 0 {
		_ = reader.Close()
		return nil, fmt.Errorf("document has no pages")
	}
	e.pendingImport = reader
	entries := make([]documentEntry, reader.DocumentCount())
	signed := doc.Signatures != ""
	for index, body := range reader.OFD().DocBody {
		entries[index] = documentEntry{Index: index, documentMeta: documentMeta{Title: body.DocInfo.Title}, Root: body.DocRoot, ID: body.DocInfo.DocID}
		signed = signed || body.Signatures != ""
	}
	return map[string]any{"pageCount": len(doc.Pages.Page), "signed": doc.Signatures != "", "documentsSigned": signed, "encrypted": reader.Encryption().Encrypted, "documents": entries, "documentCount": len(entries)}, nil
}

// importPages 插入指定来源页面并保持目标文档元数据
// 入参: args 页码表达式，空值为全部、目标零基插入位置、是否导入对应目录和可选进度回调
// 返回: any 文档信息及首个插入页, error 错误信息
func (e *businessEngine) importPages(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.pendingImport == nil {
		return nil, fmt.Errorf("no document is ready for page import")
	}
	doc, err := e.pendingImport.Doc()
	if err != nil {
		return nil, err
	}
	var indexes []int
	if value := strings.TrimSpace(args[0].String()); value != "" {
		indexes, err = ofdgo.ParsePageRange(value, len(doc.Pages.Page))
		if err != nil {
			return nil, err
		}
	} else {
		for i := range doc.Pages.Page {
			indexes = append(indexes, i)
		}
	}
	at := args[1].Int()
	options := ofdgo.PageImportOptions{Outlines: len(args) > 2 && optionalBool(args[2])}
	ctx := e.operationContext()
	progressIndex := 3
	if len(args) > 3 && args[3].Type() == platformTypeBoolean {
		options.AllowDecrypted = args[3].Bool()
		progressIndex = 4
	}
	if len(args) > progressIndex {
		operation, progress := e.newEditorOperationContext(args[progressIndex])
		defer operation.cancel()
		ctx, options.OnProgress = operation, progress
	}
	if _, err := e.currentEditor.ImportPagesContext(ctx, e.pendingImport, indexes, at, options); err != nil {
		return nil, err
	}
	e.clearImport()
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorPageInfo{info, at}, err
}

// importDocuments 导入指定文档及历史版本并选中首个导入文档
// 入参: args 文档序号表达式、插入位置、解密确认和可选进度回调
// 返回: any 文档信息及当前页, error 导入错误
func (e *businessEngine) importDocuments(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.pendingImport == nil {
		return nil, fmt.Errorf("no document is ready for document import")
	}
	if len(args) < 3 {
		return nil, fmt.Errorf("invalid document import arguments")
	}
	var indexes []int
	var err error
	if value := strings.TrimSpace(args[0].String()); value != "" {
		indexes, err = ofdgo.ParsePageRange(value, e.pendingImport.DocumentCount())
		if err != nil {
			return nil, err
		}
	}
	options := ofdgo.DocumentImportOptions{AllowDecrypted: optionalBool(args[2])}
	ctx := e.operationContext()
	if len(args) > 3 {
		operation, progress := e.newEditorOperationContext(args[3])
		defer operation.cancel()
		ctx, options.OnProgress = operation, progress
	}
	if _, err := e.currentEditor.ImportDocumentsContext(ctx, e.pendingImport, indexes, args[1].Int(), options); err != nil {
		return nil, err
	}
	e.clearImport()
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorPageInfo{info, 0}, err
}

// importImages 逐张读取图片并建页，负数位置表示新建文档
// 入参: args 文件名、选项、插入位置、标题、注解设置、读取与进度回调
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) importImages(args []platformValue) (any, error) {
	var options ofdgo.ImagePageOptions
	if err := json.Unmarshal([]byte(platformJSON(args[1])), &options); err != nil {
		return nil, err
	}
	at := args[2].Int()
	editor := e.currentEditor
	createdEditor := false
	keepEditor := false
	if at < 0 {
		editor = ofdgo.NewEditor()
		createdEditor = true
		defer func() {
			if createdEditor && !keepEditor {
				_ = editor.Close()
			}
		}()
		editor.SetRuntime(e.runtime)
		editor.SetCompatibility(e.compatibility)
		editor.Info.Title = args[3].String()
	} else if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if args[0].Length() == 0 {
		return nil, fmt.Errorf("请选择图片")
	}
	sources := make([]ofdgo.ImagePageSource, args[0].Length())
	for i := range sources {
		sources[i] = ofdgo.ImagePageSource{Name: args[0].Index(i).String(), Read: func(context.Context) ([]byte, error) {
			result, err := invokePlatform(args[5], i)
			if err != nil {
				return nil, err
			}
			if message := result.Get("error"); message.Type() == platformTypeString {
				return nil, fmt.Errorf("%s", message.String())
			}
			return e.bytesFromJS(result.Get("bytes"))
		}}
	}
	options.OnProgress = e.editorOperationProgress(args[6])
	position := max(at, 0)
	if err := editor.ImportImages(e.operationContext(), sources, position, options); err != nil {
		return nil, err
	}
	if at < 0 {
		editor.SetHistoryLimit(e.effectiveHistoryLimit())
		e.closeSaveSnapshot()
		_, _ = e.discardPrint(nil)
	}
	e.clearImport()
	info, err := e.previewEditor(editor, optionalBool(args[4]))
	if err == nil {
		keepEditor = true
		if at < 0 {
			e.clearSource()
		}
	}
	return editorPageInfo{info, position}, err
}

// imagePreview 读取图片一次并生成统一方向和密度的预览
// 入参: args 图片数据或授权文件及可选最长边像素
// 返回: any PNG预览及毫米尺寸, error 读取、解码或取消错误
func (e *businessEngine) imagePreview(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	size := 64
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		if v := args[1].Int(); v > 0 {
			size = min(v, 4096)
		}
	}
	var output bytes.Buffer
	info, err := ofdgo.RenderImagePreview(e.operationContext(), data, &output, size)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"width": info.Width, "height": info.Height, "bytes": bytesToJS(output.Bytes())}), nil
}

// createDocument 新建单页文档
// 入参: args 标题、纸张宽高和注解设置
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) createDocument(args []platformValue) (any, error) {
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	editor := ofdgo.NewEditor()
	keepEditor := false
	defer func() {
		if !keepEditor {
			_ = editor.Close()
		}
	}()
	editor.SetRuntime(e.runtime)
	editor.SetCompatibility(e.compatibility)
	editor.Info.Title = args[0].String()
	if _, err := editor.AddPage(args[1].Float(), args[2].Float()); err != nil {
		return nil, err
	}
	editor.SetHistoryLimit(e.effectiveHistoryLimit())
	info, err := e.previewEditor(editor, optionalBool(args[3]))
	if err == nil {
		keepEditor = true
		e.clearSource()
	}
	return info, err
}

// updateInfo 修改完整文档描述，按字段来源保留自定义内容的扩展属性
// 入参: args 文档描述JSON及文档索引，未提交字段保持原值
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) updateInfo(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) != 2 {
			return fmt.Errorf("invalid document info arguments")
		}
		index := args[1].Int()
		info, err := e.currentEditor.DocumentInfo(index)
		if err != nil {
			return err
		}
		var submitted struct {
			ofdgo.DocInfo
			CustomData []struct {
				ofdgo.CustomData
				Source *int
			}
		}
		submitted.DocInfo = info
		if err := json.Unmarshal([]byte(args[0].String()), &submitted); err != nil {
			return err
		}
		var previous []ofdgo.CustomData
		if info.CustomDatas != nil {
			previous = info.CustomDatas.CustomData
		}
		fields := make([]ofdgo.CustomData, len(submitted.CustomData))
		for i, field := range submitted.CustomData {
			if field.Source != nil {
				if *field.Source < 0 || *field.Source >= len(previous) {
					return fmt.Errorf("invalid custom data source")
				}
				fields[i] = previous[*field.Source]
			}
			fields[i].Name, fields[i].Value = field.Name, field.Value
		}
		submitted.CustomDatas = info.CustomDatas
		if submitted.CustomData != nil && !slices.Equal(previous, fields) {
			submitted.CustomDatas = &ofdgo.CustomDatas{CustomData: fields}
		}
		if slices.Equal(info.Keywords, submitted.Keywords) {
			submitted.Keywords = info.Keywords
		}
		return e.currentEditor.SetDocumentInfoContext(e.operationContext(), index, submitted.DocInfo)
	})
}

// updatePermissions 修改或清除当前文档的Permissions权限声明
// 入参: args 权限JSON字符串，空或null表示清除Permissions声明
// 返回: any 编辑状态, error 校验或更新错误
func (e *businessEngine) updatePermissions(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) > 1 {
			return fmt.Errorf("invalid document permissions arguments")
		}
		if len(args) == 0 || isNilValue(args[0]) {
			return e.currentEditor.SetPermissions(nil)
		}
		raw := strings.TrimSpace(args[0].String())
		if raw == "" || raw == "null" {
			return e.currentEditor.SetPermissions(nil)
		}
		submitted := ofdgo.DefaultPermissions()
		if err := json.Unmarshal([]byte(raw), &submitted); err != nil {
			return err
		}
		return e.currentEditor.SetPermissions(&submitted)
	})
}

// updateVPreferences 修改或清除当前文档的VPreferences视图首选项声明
// 入参: args 视图首选项JSON字符串，空或null表示清除VPreferences声明
// 返回: any 编辑状态, error 校验或更新错误
func (e *businessEngine) updateVPreferences(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) > 1 {
			return fmt.Errorf("invalid document view preferences arguments")
		}
		if len(args) == 0 || isNilValue(args[0]) {
			return e.currentEditor.SetVPreferences(nil)
		}
		raw := strings.TrimSpace(args[0].String())
		if raw == "" || raw == "null" {
			return e.currentEditor.SetVPreferences(nil)
		}
		var submitted ofdgo.VPreferences
		if err := json.Unmarshal([]byte(raw), &submitted); err != nil {
			return err
		}
		return e.currentEditor.SetVPreferences(&submitted)
	})
}

// packageDocuments 按需读取管理列表的元数据和页数，不切换当前文档或解析页面内容
// 入参: args 保留参数
// 返回: any 文档列表, error 编辑状态错误
func (e *businessEngine) packageDocuments(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	docBodies := e.currentSession.Reader.OFD().DocBody
	docCount := e.currentEditor.DocumentCount()
	curIdx := e.currentEditor.DocumentIndex()
	entries := make([]documentEntry, docCount)
	var other []int
	for i := range entries {
		info, err := e.currentEditor.DocumentInfo(i)
		if err != nil {
			return nil, err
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

// styleResource 读取当前文档中的颜色空间或共享绘制参数
// 入参: args 类型和资源标识
// 返回: any 资源定义, error 读取错误
func (e *businessEngine) styleResource(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 2 {
		return nil, fmt.Errorf("invalid style resource")
	}
	ctx := e.operationContext()
	switch args[0].String() {
	case "ColorSpace":
		return e.currentSession.Reader.ColorSpace(ctx, args[1].String())
	case "DrawParam":
		return e.currentSession.Reader.DrawParam(ctx, args[1].String(), false)
	default:
		return nil, fmt.Errorf("invalid style resource kind")
	}
}

// changeStyleResource 注册或替换共享样式资源，未重新选择ICC时保留既有配置
// 入参: args 类型、标识、定义JSON、可选ICC字节和RGB颜色增量JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeStyleResource(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid style resource arguments")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		kind, id := args[0].String(), args[1].String()
		if kind == "ColorSpace" {
			var space ofdgo.ColorSpace
			if err := json.Unmarshal([]byte(args[2].String()), &space); err != nil {
				return err
			}
			var profile []byte
			var err error
			if !isNilValue(args[3]) {
				profile, err = e.bytesFromJS(args[3])
			} else if id != "" {
				var original *ofdgo.ColorSpace
				original, err = e.currentEditor.ColorSpace(id)
				if err == nil && original.Profile != "" {
					var stream io.ReadCloser
					stream, err = e.currentSession.Reader.OpenResource(ctx, kind, id)
					if err == nil {
						defer stream.Close()
						profile, err = io.ReadAll(stream)
					}
				}
			}
			if err != nil {
				return err
			}
			if id == "" {
				_, err = e.currentEditor.ImportColorSpace(ctx, space, profile)
				return err
			}
			return e.currentEditor.ReplaceColorSpace(ctx, id, space, profile)
		}
		if kind != "DrawParam" {
			return fmt.Errorf("invalid style resource kind")
		}
		var draw ofdgo.DrawParam
		var colors map[string]string
		if err := json.Unmarshal([]byte(args[2].String()), &draw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(args[4].String()), &colors); err != nil {
			return err
		}
		for key, value := range colors {
			paint := &ofdgo.FillColor{}
			if key == "FillColor" && draw.FillColor != nil {
				paint.Alpha = draw.FillColor.Alpha
			} else if key == "StrokeColor" && draw.StrokeColor != nil {
				paint.Alpha = draw.StrokeColor.Alpha
			}
			if err := e.setEditorColor(paint, value); err != nil {
				return err
			}
			if key == "FillColor" {
				draw.FillColor = paint
			} else if key == "StrokeColor" {
				draw.StrokeColor = (*ofdgo.StrokeColor)(paint)
			} else {
				return fmt.Errorf("invalid paint target")
			}
		}
		if id == "" {
			_, err := e.currentEditor.ImportDrawParam(ctx, draw)
			return err
		}
		return e.currentEditor.ReplaceDrawParam(ctx, id, draw)
	})
}

// applyStyleResource 为指定图元设置共享绘制参数或颜色，库层负责颜色及对象校验
// 入参: args 类型、资源标识、页码、图元标识及颜色JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) applyStyleResource(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid style application")
	}
	return e.changeAtomicObjects(func() error {
		page, ids := args[2].Int(), []string{args[3].String()}
		if args[0].String() == "DrawParam" {
			return e.currentEditor.SetObjectDrawParam(page, ids, args[1].String())
		}
		if args[0].String() != "ColorSpace" || args[1].String() == "" {
			return fmt.Errorf("invalid color space")
		}
		var paint struct{ Target, Mode, Value string }
		if err := json.Unmarshal([]byte(args[4].String()), &paint); err != nil {
			return err
		}
		fill := &ofdgo.FillColor{ColorSpace: args[1].String()}
		if paint.Mode == "index" {
			index, err := strconv.Atoi(paint.Value)
			if err != nil {
				return err
			}
			fill.Index = &index
		} else if paint.Mode == "value" {
			fill.Value = paint.Value
		} else {
			return fmt.Errorf("invalid color mode")
		}
		style := ofdgo.ObjectStyle{}
		if paint.Target == "fill" {
			style.FillColor = fill
		} else if paint.Target == "stroke" {
			style.StrokeColor = (*ofdgo.StrokeColor)(fill)
		} else {
			return fmt.Errorf("invalid paint target")
		}
		return e.currentEditor.StyleObjects(page, ids, style)
	})
}

// pageSettings 获取当前页设置，图层视图跳过全部普通页模板引用查询，不修改文档
// 入参: args 页面索引及可选类型layers或templates，省略类型时返回全量数据
// 返回: any 页面设置, error 读取错误
func (e *businessEngine) pageSettings(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) < 1 || len(args) > 2 {
		return nil, fmt.Errorf("invalid page settings")
	}
	kind := "templates"
	if len(args) == 2 {
		kind = args[1].String()
		if kind != "layers" && kind != "templates" {
			return nil, fmt.Errorf("invalid page settings type %q", kind)
		}
	}
	reader := e.currentSession.Reader
	layers, err := reader.Layers(args[0].Int())
	if err != nil {
		return nil, err
	}
	templates, err := reader.Templates()
	if err != nil {
		return nil, err
	}
	page, err := reader.PageContentByIndexContext(e.operationContext(), args[0].Int())
	if err != nil {
		return nil, err
	}
	references := []ofdgo.TemplateReference{}
	if kind == "templates" {
		references, err = reader.TemplateReferences()
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"layers": layers, "templates": templates, "bindings": page.Template, "templateReferences": references}, nil
}

// changeLayer 调用图层管理接口，组合修改使用同一次事务
// 入参: args 操作、页码、图层标识、类型、绘制参数、顺序及图元标识
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeLayer(args []platformValue) (any, error) {
	if len(args) != 7 {
		return nil, fmt.Errorf("invalid layer arguments")
	}
	return e.changeAtomicObjects(func() error {
		page, id := args[1].Int(), args[2].String()
		switch args[0].String() {
		case "add":
			_, err := e.currentEditor.AddLayer(page, args[3].String(), args[4].String())
			return err
		case "update":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.SetLayerType(page, id, args[3].String()); err != nil {
					return err
				}
				return editor.SetLayerDrawParam(page, id, args[4].String())
			})
		case "delete":
			return e.currentEditor.DeleteLayer(page, id)
		case "move":
			return e.currentEditor.MoveLayer(page, id, args[5].Int())
		case "objects":
			return e.currentEditor.MoveObjectsToLayer(page, e.stringsFromJS(args[6]), id)
		default:
			return fmt.Errorf("invalid layer operation")
		}
	})
}

// changeTemplate 调用模板及页面绑定接口，组合修改使用同一次事务
// 入参: args 操作、页码、模板标识、名称、层次及顺序
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeTemplate(args []platformValue) (any, error) {
	if len(args) != 6 {
		return nil, fmt.Errorf("invalid template arguments")
	}
	return e.changeAtomicObjects(func() error {
		page, id, order := args[1].Int(), args[2].String(), args[4].String()
		switch args[0].String() {
		case "add":
			_, err := e.currentEditor.CreateTemplateFromPage(page, args[3].String(), order)
			return err
		case "update":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.RenameTemplate(id, args[3].String()); err != nil {
					return err
				}
				return editor.SetTemplateZOrder(id, order)
			})
		case "replace":
			return e.currentEditor.ReplaceTemplateFromPage(id, page)
		case "delete":
			return e.currentEditor.DeleteTemplate(id)
		case "bind":
			return e.currentEditor.BindTemplate(page, id, order)
		case "unbind":
			return e.currentEditor.UnbindTemplate(page, id)
		case "order":
			return e.currentEditor.SetPageTemplateZOrder(page, id, order)
		case "move":
			return e.currentEditor.MovePageTemplate(page, id, args[5].Int())
		default:
			return fmt.Errorf("invalid template operation")
		}
	})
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

// changeBookmark 调用库层书签操作，引用更新和版本隔离由编辑器完成
// 入参: args 操作、原名称及书签JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeBookmark(args []platformValue) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("invalid bookmark arguments")
	}
	var bookmark ofdgo.Bookmark
	if err := json.Unmarshal([]byte(args[2].String()), &bookmark); err != nil {
		return nil, err
	}
	return e.changeAtomicObjects(func() error {
		switch args[0].String() {
		case "add":
			return e.currentEditor.AddBookmark(bookmark.Name, e.pageDestFromViewport(bookmark.Dest))
		case "update":
			bookmark.Dest = e.pageDestFromViewport(bookmark.Dest)
			return e.currentEditor.UpdateBookmark(args[1].String(), bookmark)
		case "delete":
			return e.currentEditor.DeleteBookmark(args[1].String())
		default:
			return fmt.Errorf("invalid bookmark operation")
		}
	})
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
		actions, err = e.currentEditor.ObjectActions(args[1].Int(), args[2].String())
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

// changeActions 将动作列表交给库层校验和原子提交
// 入参: args 归属、页码、图元标识、目录路径及动作JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeActions(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid action arguments")
	}
	var actions []ofdgo.Action
	if err := json.Unmarshal([]byte(args[4].String()), &actions); err != nil {
		return nil, err
	}
	return e.changeAtomicObjects(func() error {
		for i := range actions {
			if actions[i].Goto != nil && actions[i].Goto.Dest != nil {
				*actions[i].Goto.Dest = e.pageDestFromViewport(*actions[i].Goto.Dest)
			}
		}
		if err := e.currentEditor.ValidateActionTargets(e.operationContext(), actions); err != nil {
			return err
		}
		switch args[0].String() {
		case "document":
			return e.currentEditor.SetDocumentActions(actions)
		case "page":
			return e.currentEditor.SetPageActions(args[1].Int(), actions)
		case "object":
			return e.currentEditor.SetObjectActions(args[1].Int(), []string{args[2].String()}, actions)
		case "outline":
			return e.currentEditor.SetOutlineActions(e.indexesFromJS(args[3]), actions)
		default:
			return fmt.Errorf("invalid action scope")
		}
	})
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

// changeDocumentVersion 调用库层版本操作，沿用编辑历史和预览更新流程
// 入参: args 操作、版本标识及可选名称
// 返回: any 文档信息, error 操作错误
func (e *businessEngine) changeDocumentVersion(args []platformValue) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("invalid version arguments")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		id, name := args[1].String(), args[2].String()
		switch args[0].String() {
		case "add":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.SelectVersionContext(ctx, id); err != nil {
					return err
				}
				_, err := editor.AddVersionContext(ctx, name)
				return err
			})
		case "rename":
			return e.currentEditor.RenameVersionContext(ctx, id, name)
		case "delete":
			return e.currentEditor.DeleteVersionContext(ctx, id)
		case "default":
			return e.currentEditor.SetDefaultVersionContext(ctx, id)
		case "select":
			return e.currentEditor.SelectVersionContext(ctx, id)
		default:
			return fmt.Errorf("invalid version operation")
		}
	})
}

// changeAttachment 编辑附件，逐个读取文件并复用库层事务和历史
// 入参: args 操作、附件标识、名称列表、文件读取回调
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) changeAttachment(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		ctx := e.operationContext()
		action, id := args[0].String(), args[1].String()
		switch action {
		case "rename":
			return e.currentEditor.RenameAttachmentContext(ctx, id, args[2].Index(0).String())
		case "delete":
			return e.currentEditor.DeleteAttachmentContext(ctx, id)
		case "add", "replace":
			count := args[2].Length()
			if count == 0 || action == "replace" && count != 1 {
				return fmt.Errorf("请选择附件")
			}
			for i := range count {
				result, err := invokePlatform(args[3], i)
				if err != nil {
					return err
				}
				if message := result.Get("error"); message.Type() == platformTypeString {
					return fmt.Errorf("%s", message.String())
				}
				data, err := e.bytesFromJS(result.Get("bytes"))
				if err != nil {
					return err
				}
				if action == "replace" {
					return e.currentEditor.ReplaceAttachmentContext(ctx, id, data)
				}
				if _, err := e.currentEditor.AddAttachmentContext(ctx, args[2].Index(i).String(), data); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unsupported attachment action %q", action)
		}
	})
}

// changeSignature 移除当前文档签名，使用库层依赖检查和撤销历史
// 入参: args 操作及签名标识
// 返回: any 编辑状态, error 移除错误
func (e *businessEngine) changeSignature(args []platformValue) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("签名参数无效")
	}
	return e.changeAtomicObjects(func() error {
		switch args[0].String() {
		case "remove":
			return e.currentEditor.RemoveSignatureContext(e.operationContext(), args[1].String())
		case "clear":
			return e.currentEditor.ClearSignaturesContext(e.operationContext())
		default:
			return fmt.Errorf("签名操作无效")
		}
	})
}

// prepareDocumentSignatures 为包内各文档预先声明签名入口，便于后续独立追加签章
// 入参: _ 忽略参数
// 返回: any 编辑状态, error 声明或取消错误
func (e *businessEngine) prepareDocumentSignatures(_ []platformValue) (any, error) {
	return e.changeAtomicObjects(func() error {
		return e.currentEditor.PrepareDocumentSignaturesContext(e.operationContext())
	})
}

// changeFontBinding 调用库层字体资源操作，统一更新预览与撤销状态
// 入参: args 字体标识、保存方式及可选字体数据
// 返回: any 编辑状态, error 字体处理错误
func (e *businessEngine) changeFontBinding(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("请选择字体")
	}
	return e.changeAtomicObjects(func() error {
		id, mode := args[0].String(), args[1].Int()
		if mode == int(ofdgo.FontExternal) {
			return e.currentEditor.ExternalizeFont(e.operationContext(), id)
		}
		if mode != int(ofdgo.FontEmbed) {
			return fmt.Errorf("字体方式无效")
		}
		var file ofdgo.FontFile
		if len(args) > 2 && !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			file.Data = data
		}
		return e.currentEditor.EmbedFont(e.operationContext(), id, file, 0)
	})
}

// addExternalFont 声明不含字体文件的外置字体资源并返回资源标识与最新编辑状态
// 入参: args 字体名称
// 返回: any 编辑状态及字体资源标识, error 参数或编辑错误
func (e *businessEngine) addExternalFont(args []platformValue) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeString || strings.TrimSpace(args[0].String()) == "" {
		return nil, fmt.Errorf("missing font name")
	}
	var fontID string
	info, err := e.changeAtomicObjects(func() error {
		var addErr error
		fontID, addErr = e.currentEditor.AddExternalFont(args[0].String())
		return addErr
	})
	if err != nil {
		return nil, err
	}
	return externalFontEditorInfo{editorInfo: info.(editorInfo), FontID: fontID}, nil
}

// processFonts 全包批量嵌入或外置字体并返回编辑状态及逐字体明细
// 入参: args 处理模式与可选进度回调
// 返回: any 编辑状态及字体变更明细, error 字体处理错误
func (e *businessEngine) processFonts(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("请选择字体处理方式")
	}
	var mode ofdgo.FontMode
	switch args[0].Int() {
	case int(ofdgo.FontEmbed):
		mode = ofdgo.FontEmbed
	case int(ofdgo.FontExternal):
		mode = ofdgo.FontExternal
	default:
		return nil, fmt.Errorf("字体方式无效")
	}
	ctx := e.operationContext()
	options := ofdgo.FontProcessOptions{Mode: mode}
	if len(args) > 1 && args[1].Type() == platformTypeFunction {
		operation, report := e.newEditorOperationContext(args[1])
		defer operation.cancel()
		ctx = operation
		options.OnProgress = func(stage string, completed, total int) error {
			return report("fonts", completed, total)
		}
	}
	revision := e.currentEditor.Revision()
	changes, err := e.currentEditor.ProcessFontsWithOptions(ctx, options)
	if err != nil {
		return nil, err
	}
	var info editorInfo
	if e.currentEditor.Revision() == revision {
		info = e.editorSummary()
	} else {
		info, err = e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		if err != nil {
			return nil, err
		}
	}
	return fontProcessEditorInfo{editorInfo: info, FontChanges: changes}, nil
}

// changePackageDocument 调用库层文档增删、改名或排序，不在浏览器内重写包结构
// 入参: args 操作及标题、页面尺寸、文档索引或移动位置
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changePackageDocument(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing document action")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		var err error
		switch args[0].String() {
		case "add":
			if len(args) != 5 {
				return fmt.Errorf("invalid document arguments")
			}
			_, err = e.currentEditor.AddDocumentContext(ctx, args[1].String(), args[2].Float(), args[3].Float(), args[4].Int())
		case "delete":
			if len(args) != 2 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.DeleteDocumentContext(ctx, args[1].Int())
		case "move":
			if len(args) != 3 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.MoveDocumentContext(ctx, args[1].Int(), args[2].Int())
		case "rename":
			if len(args) != 3 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.RenameDocumentContext(ctx, args[1].Int(), args[2].String())
		default:
			return fmt.Errorf("invalid document operation")
		}
		if err == nil {
			e.copiedObjects, e.copiedStyle = nil, nil
			e.clearImport()
		}
		return err
	})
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
// 入参: ctx 取消Context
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

// editorTargetMismatch 检查当前编辑器与会话视图的文档或版本是否不一致
// 返回: bool 是否失步, error 版本读取错误
func (e *businessEngine) editorTargetMismatch() (bool, error) {
	if e.currentEditor == nil || e.currentSession == nil {
		return false, nil
	}
	var editorDocIndex int
	var editorVer string
	var editorErr error
	e.withEditor(func() {
		editorDocIndex = e.currentEditor.DocumentIndex()
		editorVer, editorErr = e.currentEditor.DocumentVersionID()
	})
	if editorDocIndex != e.currentSession.Reader.DocumentIndex() {
		return true, nil
	}
	if editorErr != nil {
		return false, editorErr
	}
	verID, err := e.currentSession.Reader.DocumentVersionID()
	if err != nil {
		return false, err
	}
	return editorVer != verID, nil
}

// requireActiveEditor 校验当前存在活动编辑器、处于编辑态且目标文档和版本与会话视图一致
// 返回: error 未进入编辑态或编辑器目标失步错误
func (e *businessEngine) requireActiveEditor() error {
	if e.currentEditor == nil || e.currentSession == nil || !e.currentSession.editing {
		return fmt.Errorf("no document is being edited")
	}
	mismatch, err := e.editorTargetMismatch()
	if err != nil {
		return err
	}
	if mismatch {
		return fmt.Errorf("editor target does not match current document or version")
	}
	return nil
}

// alignEditorTarget 将指定编辑器原子对齐到当前会话视图的文档与版本
// 入参: ctx 取消Context, editor 目标编辑器
// 返回: bool 是否发生切换, error 对齐或取消错误
func (e *businessEngine) alignEditorTarget(ctx context.Context, editor *ofdgo.Editor) (bool, error) {
	if editor == nil || e.currentSession == nil {
		return false, nil
	}
	docIndex := e.currentSession.Reader.DocumentIndex()
	verID, err := e.currentSession.Reader.DocumentVersionID()
	if err != nil {
		return false, err
	}
	editorVer, err := editor.DocumentVersionID()
	if err != nil {
		return false, err
	}
	if editor.DocumentIndex() == docIndex && editorVer == verID {
		return false, nil
	}
	err = editor.Transaction(func(next *ofdgo.Editor) error {
		if next.DocumentIndex() != docIndex {
			if err := next.SelectDocumentContext(ctx, docIndex); err != nil {
				return err
			}
		}
		currentVer, err := next.DocumentVersionID()
		if err != nil {
			return err
		}
		if currentVer != verID {
			return next.SelectVersionContext(ctx, verID)
		}
		return nil
	})
	return err == nil, err
}

// syncEditorTarget 将当前编辑器原子对齐到当前会话视图的文档与版本
// 入参: ctx 取消Context
// 返回: error 对齐或取消错误
func (e *businessEngine) syncEditorTarget(ctx context.Context) error {
	_, err := e.alignEditorTarget(ctx, e.currentEditor)
	return err
}

// editDocument 将已打开文档或渐进导入文档即时接入编辑器，沿用缓存并按需预热可视页
// 入参: args 当前页索引及可选额外预热页数组
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) editDocument(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	page := 0
	if len(args) != 0 && args[0].Type() == platformTypeNumber {
		page = args[0].Int()
	}
	readyPages := []int{page}
	seenReady := map[int]bool{page: true}
	if len(args) > 1 && isArrayValue(args[1]) {
		for i := range args[1].Length() {
			item := args[1].Index(i)
			if item.Type() != platformTypeNumber {
				continue
			}
			p := item.Int()
			if p >= 0 && !seenReady[p] {
				seenReady[p] = true
				readyPages = append(readyPages, p)
			}
		}
	}
	if e.source != nil {
		pending := e.source
		cancelSource := e.bindSourceOperation(pending)
		defer cancelSource()
		if pending.retry.Load() {
			if err := pending.importer.Reset(pending.operation); err != nil {
				return nil, err
			}
			reader, err := pending.importer.Reader(pending.operation, -1)
			if err != nil {
				return nil, err
			}
			e.currentSession.textCache.Clear()
			e.currentSession.clearSVGFonts()
			if err := e.replaceSourceReader(reader); err != nil {
				if e.currentSession == nil || e.currentSession.Reader != reader {
					_ = reader.Close()
				}
				return nil, err
			}
			pending.page, pending.next = -1, 0
			pending.retry.Store(false)
			pending.navLoaded.Store(false)
			pending.syncGen++
			e.currentSession.sourceSyncGen.Store(pending.syncGen)
		}
		totalPages := pending.importer.PageCount()
		filteredReady := make([]int, 0, len(readyPages))
		for _, p := range readyPages {
			if p >= 0 && p < totalPages {
				filteredReady = append(filteredReady, p)
			}
		}
		if len(filteredReady) == 0 && totalPages > 0 {
			filteredReady = []int{0}
			page = 0
		}
		editor, err := pending.importer.Editor(pending.operation, filteredReady...)
		if err != nil {
			return nil, e.sourceError(err)
		}
		keepEditor := false
		defer func() {
			if !keepEditor {
				_ = editor.Close()
				if e.source == pending {
					e.source = nil
				}
				pending.markClosed()
				if pending.importer != nil {
					_ = pending.importer.Close()
					pending.importer = nil
				}
				if pending.input != nil {
					_ = pending.input.Close()
					pending.input = nil
				}
			}
		}()
		handoffCtx := context.WithoutCancel(ctx)
		e.retainSourceFonts(pending)
		editor.SetHistoryLimit(e.effectiveHistoryLimit())
		e.syncEditorFontFS(editor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
		e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
		editor.InheritRendererCache(e.currentSession.Renderer)
		syncErr := fmt.Errorf("session has active external refs")
		if !e.currentSession.hasExternalRefs() {
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			syncErr = editor.SyncPreviewReader(handoffCtx, e.currentSession.Reader, filteredReady)
			if syncErr == nil {
				e.currentSession.Renderer.RebindReaderIncremental(e.currentSession.Reader)
				e.currentSession.clearBackendRenderers()
				if nextDoc, docErr := e.currentSession.Reader.DocStructureContext(handoffCtx); docErr == nil && nextDoc != nil {
					e.currentSession.doc = nextDoc
				}
			}
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
		}
		if syncErr == nil {
			syncedMap := make(map[int]bool, len(filteredReady))
			for _, p := range filteredReady {
				e.currentSession.invalidatePageCache(p)
				syncedMap[p] = true
			}
			e.currentSession.editorSyncedMu.Lock()
			if editor.HasPendingSource() {
				e.currentSession.editorSyncedPages = syncedMap
			} else {
				e.currentSession.editorSyncedPages = nil
			}
			e.currentSession.editorSyncedMu.Unlock()
			e.currentSession.sourceSyncGen.Add(1)
		} else {
			reader, rErr := editor.Reader(handoffCtx)
			if rErr != nil {
				return nil, rErr
			}
			if repErr := e.replaceSourceReader(reader); repErr != nil {
				if e.currentSession == nil || e.currentSession.Reader != reader {
					_ = reader.Close()
				}
				return nil, repErr
			}
			if editor.HasPendingSource() {
				syncedMap := make(map[int]bool, len(filteredReady))
				for _, p := range filteredReady {
					syncedMap[p] = true
				}
				e.currentSession.editorSyncedMu.Lock()
				e.currentSession.editorSyncedPages = syncedMap
				e.currentSession.editorSyncedMu.Unlock()
			}
		}
		prevSessionCtx := e.currentSession.ctx
		e.currentSession.ctx = handoffCtx
		for _, p := range filteredReady {
			content, pageErr := editor.PageContext(handoffCtx, p)
			if pageErr != nil {
				e.currentSession.ctx = prevSessionCtx
				return nil, pageErr
			}
			if err := e.syncEditorPageIDs(p, content); err != nil {
				e.currentSession.ctx = prevSessionCtx
				return nil, err
			}
		}
		e.currentSession.ctx = prevSessionCtx
		e.currentSession.input = pending.input
		if !e.currentSession.Reader.Encryption().Encrypted {
			e.currentSession.sourceInput = pending.input
			e.currentSession.sourceFormat = pending.format
		}
		pending.input = nil
		if pending.importer != nil {
			_ = pending.importer.Close()
			pending.importer = nil
		}
		pending.finished.Store(true)
		pending.markClosed()
		e.source = nil
		keepEditor = true
		e.currentEditor = editor
		e.currentSession.editor = editor
		e.currentSession.editing = true
		e.copiedObjects = nil
		e.copiedStyle = nil
		return e.editorSummaryWithFocus(filteredReady), nil
	}
	if e.currentEditor != nil {
		switched, err := e.alignEditorTarget(ctx, e.currentEditor)
		if err != nil {
			return nil, err
		}
		if switched {
			e.currentSession.editing = true
			e.copiedObjects, e.copiedStyle = nil, nil
			return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		}
		for _, p := range readyPages {
			if p < 0 || p >= e.currentEditor.PageCount() {
				continue
			}
			if err := e.ensureEditorPreviewPage(ctx, p); err != nil {
				return nil, err
			}
			content, err := e.currentEditor.PageContext(ctx, p)
			if err != nil {
				return nil, err
			}
			if err := e.syncEditorPageIDs(p, content); err != nil {
				return nil, err
			}
		}
		e.currentSession.editing = true
		return e.editorSummaryWithFocus(readyPages), nil
	}
	editor, err := e.currentSession.Reader.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	keepEditor := false
	defer func() {
		if !keepEditor {
			_ = editor.Close()
		}
	}()
	editor.SetHistoryLimit(e.effectiveHistoryLimit())
	e.syncEditorFontFS(editor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
	e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
	editor.InheritRendererCache(e.currentSession.Renderer)
	content, err := editor.PageContext(ctx, page)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.syncEditorPageIDs(page, content); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keepEditor = true
	e.currentEditor = editor
	e.currentSession.editor = editor
	e.currentSession.editing = true
	e.copiedObjects = nil
	e.copiedStyle = nil
	return e.editorSummaryWithFocus(readyPages), nil
}

// setEditing 同步当前会话编辑态标志并刷新附件可见性
// 入参: args 布尔编辑态开关
// 返回: any 编辑态与最新附件列表, error 错误信息
func (e *businessEngine) setEditing(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	editing := args[0].Bool()
	if editing && e.currentEditor == nil {
		return nil, fmt.Errorf("no document is being edited")
	}
	if e.currentSession.editing != editing {
		e.currentSession.editing = editing
		e.currentSession.textCache.Clear()
	}
	attachments, attachErr, err := e.currentSession.attachmentInfos(e.operationContext())
	if err != nil {
		return nil, err
	}
	return map[string]any{"editing": editing, "attachments": attachments, "attachmentError": attachErr}, nil
}

// syncEditorPageIDs 写时拷贝同步编辑副本的对象编号，绝不原地修改共享页面缓存
// 入参: index 页面索引, content 编辑页面
// 返回: error 页面读取错误
func (e *businessEngine) syncEditorPageIDs(index int, content *ofdgo.PageContent) error {
	if e.currentSession == nil || content == nil {
		return nil
	}
	if mismatch, err := e.editorTargetMismatch(); err != nil || mismatch {
		return err
	}
	page, fromCache := e.currentSession.cachedPage(index)
	if !fromCache || page == nil {
		if e.currentSession.Reader == nil || e.currentSession.Renderer == nil || e.currentSession.doc == nil {
			return fmt.Errorf("ofd document is not opened")
		}
		var err error
		page, err = e.currentSession.Reader.PageContentByIndexContext(e.currentSession.outputContext(), index)
		if err != nil {
			return err
		}
	}
	if page == nil {
		return nil
	}
	needsRepair := false
	for i, layer := range content.Content.Layer {
		if i >= len(page.Content.Layer) {
			break
		}
		dstObjects := page.Content.Layer[i].Objects
		for j, object := range layer.Objects {
			if j >= len(dstObjects) {
				break
			}
			before := &dstObjects[j]
			if before.TextObject != nil && object.TextObject != nil && before.TextObject.ID != object.TextObject.ID ||
				before.PathObject != nil && object.PathObject != nil && before.PathObject.ID != object.PathObject.ID ||
				before.ImageObject != nil && object.ImageObject != nil && before.ImageObject.ID != object.ImageObject.ID ||
				before.CompositeObject != nil && object.CompositeObject != nil && before.CompositeObject.ID != object.CompositeObject.ID {
				needsRepair = true
				break
			}
		}
		if needsRepair {
			break
		}
	}
	if !needsRepair {
		if !fromCache {
			e.currentSession.cachePageContent(index, page)
		}
		return nil
	}
	cloned := *page
	cloned.Content.Layer = append([]ofdgo.Layer(nil), page.Content.Layer...)
	for i, layer := range content.Content.Layer {
		if i >= len(cloned.Content.Layer) {
			break
		}
		srcObjects := cloned.Content.Layer[i].Objects
		var copiedObjects []ofdgo.GraphicObject
		for j, object := range layer.Objects {
			if j >= len(srcObjects) {
				break
			}
			before := srcObjects[j]
			changed := false
			if before.TextObject != nil && object.TextObject != nil && before.TextObject.ID != object.TextObject.ID {
				objCopy := *before.TextObject
				objCopy.ID = object.TextObject.ID
				before.TextObject = &objCopy
				changed = true
			}
			if before.PathObject != nil && object.PathObject != nil && before.PathObject.ID != object.PathObject.ID {
				objCopy := *before.PathObject
				objCopy.ID = object.PathObject.ID
				before.PathObject = &objCopy
				changed = true
			}
			if before.ImageObject != nil && object.ImageObject != nil && before.ImageObject.ID != object.ImageObject.ID {
				objCopy := *before.ImageObject
				objCopy.ID = object.ImageObject.ID
				before.ImageObject = &objCopy
				changed = true
			}
			if before.CompositeObject != nil && object.CompositeObject != nil && before.CompositeObject.ID != object.CompositeObject.ID {
				objCopy := *before.CompositeObject
				objCopy.ID = object.CompositeObject.ID
				before.CompositeObject = &objCopy
				changed = true
			}
			if changed {
				if copiedObjects == nil {
					copiedObjects = append([]ofdgo.GraphicObject(nil), srcObjects...)
				}
				copiedObjects[j] = before
			}
		}
		if copiedObjects != nil {
			cloned.Content.Layer[i].Objects = copiedObjects
		}
	}
	e.currentSession.cachePageContent(index, &cloned)
	e.currentSession.textCache.Delete(index)
	return nil
}

// previewEditor 通过增量同步或内存快照更新预览，局部页修改优先原地SyncPreviewReader避免重建会话
// 入参: editor 编辑文档, annotations 是否显示注解
// 返回: editorInfo 文档信息, error 错误信息
func (e *businessEngine) previewEditor(editor *ofdgo.Editor, annotations bool) (editorInfo, error) {
	if e.runtime != nil {
		editor.SetRuntime(e.runtime)
	}
	ctx := e.operationContext()
	if e.currentSession != nil && editor == e.currentEditor && e.currentSession.Reader != nil && e.currentSession.doc != nil && e.currentSession.Renderer.RenderAnnotations() == annotations {
		changes := editor.Changes()
		if !changes.All && len(changes.Pages) > 0 && !changes.FontsChanged && editor.Revision() != e.currentSession.revision && !e.currentSession.hasExternalRefs() && previewPagesAnnotationsMatch(ctx, editor, e.currentSession, changes.Pages) {
			sess := e.currentSession
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			syncErr := editor.SyncPreviewReader(ctx, sess.Reader, changes.Pages)
			if syncErr == nil {
				sess.Renderer.RebindReaderIncremental(sess.Reader)
				sess.clearBackendRenderers()
				if nextDoc, docErr := sess.Reader.DocStructureContext(ctx); docErr == nil && nextDoc != nil {
					sess.doc = nextDoc
				}
			}
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
			if syncErr == nil {
				sess.sourceInput = nil
				sess.sourceFormat = ""
				sess.baseRevision = sess.revision
				sess.revision = editor.Revision()
				sess.summaryChanges = &changes
				sess.detailsUnchanged = true
				for _, pageIdx := range changes.Pages {
					sess.invalidatePageCache(pageIdx)
					if pageIdx >= 0 && pageIdx < len(sess.pageCapCache) {
						sess.pageCapCache[pageIdx] = 0
					}
					if sess.editorObjCache != nil {
						if content, pageErr := editor.PageContext(ctx, pageIdx); pageErr == nil && content != nil {
							hasCacheable := false
							for _, layer := range content.Content.Layer {
								for _, obj := range layer.Objects {
									if obj.Type == "PathObject" || obj.Type == "ImageObject" || obj.Type == "CompositeObject" {
										hasCacheable = true
										break
									}
								}
								if hasCacheable {
									break
								}
							}
							if !hasCacheable {
								sess.editorObjCache.delete(pageIdx)
							}
						}
					}
					sess.editorSyncedMu.Lock()
					if sess.editorSyncedPages != nil {
						sess.editorSyncedPages[pageIdx] = true
					}
					sess.editorSyncedMu.Unlock()
				}
				if sess.tryLockFontScan() {
					sess.fontScanStateMu.Lock()
					sess.fontScanGen++
					sess.fontsRead = false
					sess.fontInfos = nil
					oldFontWorker := sess.fontScanWorker
					sess.fontScanWorker = nil
					sourceScan := sess.fontScan
					if sourceScan == nil && oldFontWorker != nil {
						sourceScan = oldFontWorker.fontScan
					}
					sess.fontScan = nil
					sess.fontScanStateMu.Unlock()
					var refreshedScan *ofdgo.FontInfoScanner
					if sourceScan != nil {
						if e.forkLock != nil {
							e.forkLock.Lock()
						}
						refreshedScan, _ = sourceScan.Refresh(sess.Renderer, changes.Pages)
						if e.forkLock != nil {
							e.forkLock.Unlock()
						}
					}
					sess.fontScanStateMu.Lock()
					sess.fontScan = refreshedScan
					sess.fontAnnotations = sess.Renderer.RenderAnnotations()
					sess.fontScanStateMu.Unlock()
					sess.unlockFontScan()
					if oldFontWorker != nil {
						_ = oldFontWorker.close()
					}
				} else {
					sess.fontScanStateMu.Lock()
					sess.fontScanGen++
					sess.fontsRead = false
					sess.fontInfos = nil
					sess.fontScan = nil
					sess.fontScanWorker = nil
					sess.fontScanStateMu.Unlock()
				}
				sess.sourceSyncGen.Add(1)
				sess.editor = editor
				sess.editing = true
				e.keepRenderIdle = true
				e.syncEditorFontFS(editor, sess.fontFS, sess.sourceFontFS)
				e.syncEditorBackends(editor, sess.Renderer.Backends())
				return e.editorSummaryPages(append([]int{}, changes.Pages...)), nil
			}
		}
	}
	reader, err := editor.Reader(ctx)
	if err != nil {
		return editorInfo{}, err
	}
	opts := openOptions{
		RenderAnnotations: annotations,
		RendererOptions:   []ofdgo.RendererOption{ofdgo.WithRenderCompatibility(e.compatibility)},
	}
	if len(e.fontDirs) > 0 {
		opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontDirs(e.fontDirs...))
	}
	if e.currentSession != nil {
		opts.RendererOptions = append(opts.RendererOptions,
			ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()),
			ofdgo.WithTransparentBackground(e.currentSession.Renderer.TransparentBackground()),
			ofdgo.WithSVGPathMerge(e.currentSession.Renderer.SVGPathMerge()),
		)
		if sources := e.currentSession.fontSources(); len(sources) > 0 {
			opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontFS(sources...))
		}
	}
	nextSession, err := newSession(reader, opts)
	if err != nil {
		_ = reader.Close()
		return editorInfo{}, err
	}
	var targetFontFS, targetSourceFS *ofdgo.FontFS
	if e.currentSession != nil {
		ctx := e.operationContext()
		previous := e.currentSession.Reader
		oldBody, newBody := previous.OFD().DocBody[previous.DocumentIndex()], reader.OFD().DocBody[reader.DocumentIndex()]
		oldVersion, _ := previous.DocumentVersionID()
		newVersion, _ := reader.DocumentVersionID()
		sameDocument := oldBody.DocRoot == newBody.DocRoot && oldBody.DocInfo.DocID == newBody.DocInfo.DocID && oldVersion == newVersion
		if !sameDocument {
			e.copiedObjects, e.copiedStyle = nil, nil
			e.clearImport()
		}
		nextSession.backend = e.currentSession.backend
		if e.currentSession.fontFS != nil {
			nextSession.fontFS = e.currentSession.fontFS
			targetFontFS = nextSession.fontFS
		}
		if e.currentSession.sourceFontFS != nil {
			nextSession.sourceFontFS = e.currentSession.sourceFontFS
			targetSourceFS = nextSession.sourceFontFS
		}
		changes := editor.Changes()
		sameFonts := sameDocument && !changes.FontsChanged
		if sameDocument {
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			nextSession.Renderer.InheritCache(e.currentSession.Renderer, sameFonts)
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
		}
		e.currentSession.rlockPageMeta()
		sameBoxCount := len(nextSession.boxCache) == len(e.currentSession.boxCache)
		e.currentSession.runlockPageMeta()
		if editor == e.currentEditor && sameDocument && !changes.All && sameBoxCount && editor.Revision() != e.currentSession.revision {
			nextSession.summaryChanges = &changes
			nextSession.baseRevision = e.currentSession.revision
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			sameDetails := sameFonts && sameDocumentSignatures(previous, reader) && sameExternalCustomTags(ctx, previous, reader)
			sameTemplates := sameDocumentTemplates(previous, reader)
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
			nextSession.detailsUnchanged = sameDetails
			if sameFonts {
				if e.currentSession.tryLockFontScan() {
					e.currentSession.fontScanStateMu.Lock()
					sourceScan := e.currentSession.fontScan
					if sourceScan == nil && e.currentSession.fontScanWorker != nil {
						sourceScan = e.currentSession.fontScanWorker.fontScan
					}
					e.currentSession.fontScanStateMu.Unlock()
					if sourceScan != nil {
						nextSession.fontScan, _ = sourceScan.Refresh(nextSession.Renderer, changes.Pages)
						nextSession.fontAnnotations = nextSession.Renderer.RenderAnnotations()
					}
					e.currentSession.unlockFontScan()
				}
				e.currentSession.transferSVGFontsTo(nextSession)
			}
			changed := make(map[int]struct{}, len(changes.Pages))
			for _, page := range changes.Pages {
				changed[page] = struct{}{}
			}
			e.currentSession.pageCache.rangeEntries(func(index int, page *ofdgo.PageContent) {
				if _, dirty := changed[index]; !dirty {
					nextSession.cachePageContent(index, page)
				}
			})
			e.currentSession.textCache.Range(func(index int, text *ofdgo.PageText) bool {
				if _, dirty := changed[index]; !dirty {
					nextSession.cachePageText(index, text)
				}
				return true
			})
			e.currentSession.rlockPageMeta()
			for index, box := range e.currentSession.boxCache {
				if _, dirty := changed[index]; !dirty {
					nextSession.boxCache[index] = box
				}
			}
			e.currentSession.runlockPageMeta()
			if len(e.currentSession.pageCapCache) == len(nextSession.boxCache) {
				nextSession.pageCapCache = make([]uint, len(nextSession.boxCache))
				for index, capMask := range e.currentSession.pageCapCache {
					if _, dirty := changed[index]; !dirty {
						nextSession.pageCapCache[index] = capMask
					}
				}
			}
			if sameTemplates {
				e.currentSession.rlockPageMeta()
				for index, flag := range e.currentSession.openActionCache {
					if _, dirty := changed[index]; !dirty {
						nextSession.openActionCache[index] = flag
					}
				}
				e.currentSession.runlockPageMeta()
			}
			if e.currentSession.editorObjCache != nil && !e.currentSession.hasExternalRefs() {
				nextSession.editorObjCache = e.currentSession.editorObjCache
				for _, pageIdx := range changes.Pages {
					if content, pageErr := editor.PageContext(ctx, pageIdx); pageErr == nil && content != nil {
						hasCacheable := false
						for _, layer := range content.Content.Layer {
							for _, obj := range layer.Objects {
								if obj.Type == "PathObject" || obj.Type == "ImageObject" || obj.Type == "CompositeObject" {
									hasCacheable = true
									break
								}
							}
							if hasCacheable {
								break
							}
						}
						if !hasCacheable {
							nextSession.editorObjCache.delete(pageIdx)
						}
					}
				}
			}
		}
		if editor == e.currentEditor {
			nextSession.input, e.currentSession.input = e.currentSession.input, nil
			nextSession.ownedEditor, e.currentSession.ownedEditor = e.currentSession.ownedEditor, nil
		}
		_ = e.currentSession.close()
	}
	if e.currentEditor != editor {
		_ = e.closeCurrentEditor()
		e.copiedObjects = nil
		e.copiedStyle = nil
	}
	e.syncEditorFontFS(editor, targetFontFS, targetSourceFS)
	e.syncEditorBackends(editor, nextSession.Renderer.Backends())
	e.currentSession = nextSession
	nextSession.editor = editor
	nextSession.editing = true
	nextSession.revision = editor.Revision()
	e.currentEditor = editor
	if nextSession.summaryChanges != nil {
		return e.editorSummaryPages(append([]int{}, nextSession.summaryChanges.Pages...)), nil
	}
	return e.editorSummary(), nil
}

// syncEditorFontFS 仅在编辑器实例、外部字体文件系统或字体目录变化时更新配置，保留字体度量缓存
// 入参: editor 编辑实例, fontFS 目标外部字体文件系统, sourceFontFS 会话保留的源文档外置字体文件系统
func (e *businessEngine) syncEditorFontFS(editor *ofdgo.Editor, fontFS, sourceFontFS *ofdgo.FontFS) {
	if editor == nil {
		return
	}
	if e.editorFontSynced && e.editorFontOwner == editor && e.editorFontFS == fontFS && e.editorSourceFS == sourceFontFS && slices.Equal(e.editorFontDirs, e.fontDirs) {
		return
	}
	if len(e.fontDirs) > 0 {
		editor.SetFontDirs(e.fontDirs...)
	} else {
		editor.SetFontDirs()
	}
	var sources []fs.FS
	if fontFS != nil {
		sources = append(sources, fontFS)
	}
	if sourceFontFS != nil {
		sources = append(sources, sourceFontFS)
	}
	editor.SetFontFS(sources...)
	e.editorFontOwner = editor
	e.editorFontFS = fontFS
	e.editorSourceFS = sourceFontFS
	e.editorFontDirs = slices.Clone(e.fontDirs)
	e.editorFontSynced = true
}

// syncEditorBackends 仅在渲染后端实际变化时更新编辑器配置，避免无谓重建字体渲染器
// 入参: editor 编辑实例, backends 目标渲染后端
func (e *businessEngine) syncEditorBackends(editor *ofdgo.Editor, backends ofdgo.RenderBackends) {
	if editor == nil || reflect.DeepEqual(editor.Backends(), backends) {
		return
	}
	editor.SetRenderBackends(backends)
}

// setEditorColor 写入当前文档的RGB纯色，保留透明度并替换原颜色空间和索引
// 入参: fill 颜色, value 十六进制色值
// 返回: error 错误信息
func (e *businessEngine) setEditorColor(fill *ofdgo.FillColor, value string) error {
	if len(value) != 7 || value[0] != '#' {
		return fmt.Errorf("invalid RGB color %q", value)
	}
	rgb, err := hex.DecodeString(value[1:])
	if err != nil {
		return err
	}
	converted, err := e.currentEditor.RGBColor(color.NRGBA{R: rgb[0], G: rgb[1], B: rgb[2], A: 255})
	if err != nil {
		return err
	}
	converted.Alpha = fill.Alpha
	*fill = *converted
	return nil
}

// editorColorHex 将当前文档纯色转换为浏览器色值
// 入参: value 颜色
// 返回: string 十六进制色值
func (e *businessEngine) editorColorHex(value *ofdgo.FillColor) string {
	converted, err := e.currentEditor.Color(value)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("#%02x%02x%02x", converted.R, converted.G, converted.B)
}

// editorPathScale 获取路径线宽的页面缩放比例
// 入参: object 路径对象
// 返回: float64 缩放比例
func (e *businessEngine) editorPathScale(object ofdgo.PathObject) float64 {
	m := ofdgo.NewMatrix(object.CTM)
	x, y := m.Transform(0, 0)
	ax, ay := m.Transform(1, 0)
	bx, by := m.Transform(0, 1)
	return math.Sqrt(math.Abs((ax-x)*(by-y) - (ay-y)*(bx-x)))
}

// pathStyleFromJS 将浏览器图形样式参数转换为库层样式增量
// 入参: args 填充开关及色值、描边开关及色值、线宽，null保持原值
// 返回: ofdgo.PathStyle 路径样式增量, error 色值解析错误
func (e *businessEngine) pathStyleFromJS(args []platformValue) (ofdgo.PathStyle, error) {
	var style ofdgo.PathStyle
	if !isNilValue(args[0]) {
		fill := args[0].Bool()
		style.Fill = &fill
	}
	if !isNilValue(args[1]) {
		var fillColor ofdgo.FillColor
		if err := e.setEditorColor(&fillColor, args[1].String()); err != nil {
			return ofdgo.PathStyle{}, err
		}
		style.FillColor = &fillColor
	}
	if !isNilValue(args[2]) {
		stroke := args[2].Bool()
		style.Stroke = &stroke
	}
	if !isNilValue(args[3]) {
		var strokeColor ofdgo.StrokeColor
		if err := e.setEditorColor((*ofdgo.FillColor)(&strokeColor), args[3].String()); err != nil {
			return ofdgo.PathStyle{}, err
		}
		style.StrokeColor = &strokeColor
	}
	if !isNilValue(args[4]) {
		width := args[4].Float()
		style.LineWidth = &width
	}
	return style, nil
}

// setPathStyle 应用图形填充、描边和线宽
// 入参: object 路径对象, args 填充开关及色值、描边开关及色值、线宽，null保持原值
// 返回: error 错误信息
func (e *businessEngine) setPathStyle(object *ofdgo.PathObject, args []platformValue) error {
	style, err := e.pathStyleFromJS(args)
	if err != nil {
		return err
	}
	updated, err := ofdgo.StylePath(*object, style)
	if err != nil {
		return err
	}
	*object = updated
	return nil
}

// insertShape 创建标准路径图形
// 入参: args 页码、图形类型、范围和绘制样式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertShape(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
	if err != nil {
		return nil, err
	}
	path, err := ofdgo.NewShape(ofdgo.ShapeKind(args[1].String()), box)
	if err != nil {
		return nil, err
	}
	if err := e.setPathStyle(&path, args[6:]); err != nil {
		return nil, err
	}
	return e.insertEditorObject(page, ofdgo.GraphicObject{Type: "PathObject", PathObject: &path}, args[11:])
}

// updatePathStyle 原子更新选中路径的绘制样式，保留未修改属性
// 入参: args 页码、对象标识列表和绘制样式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) updatePathStyle(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		style, err := e.pathStyleFromJS(args[2:])
		if err != nil {
			return err
		}
		return e.currentEditor.UpdatePathStyle(args[0].Int(), e.stringsFromJS(args[1]), style)
	})
}

// editorBox 将库层毫米边界传递给画布交互层
// 入参: box 毫米坐标中的矩形范围
// 返回: map[string]any 可直接传递给JavaScript的横纵坐标和宽高
func (e *businessEngine) editorBox(box ofdgo.Box) map[string]any {
	return map[string]any{"x": box.X, "y": box.Y, "width": box.W, "height": box.H}
}

// editorMatrix 将标准CTM转换为浏览器仿射矩阵分量
// 入参: matrix 库层仿射矩阵
// 返回: []any 可直接传递给JavaScript的a、b、c、d、e、f分量，位移单位为毫米
func (e *businessEngine) editorMatrix(matrix ofdgo.Matrix) []any {
	x, y := matrix.Transform(0, 0)
	ax, ay := matrix.Transform(1, 0)
	bx, by := matrix.Transform(0, 1)
	return []any{ax - x, ay - y, bx - x, by - y, x, y}
}

// rotateObjects 按任意角度旋转同页选区，通用几何与历史记录由库负责
// 入参: args 页面索引、对象标识数组和顺时针角度
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) rotateObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.RotateObjectsAngle(args[0].Int(), e.stringsFromJS(args[1]), args[2].Float())
	})
}

// transformObjectsMatrix 对同页选区施加任意可逆仿射变换，生成一次撤销记录
// 入参: args 页面索引、对象标识数组及视口坐标中的6元仿射矩阵分量
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObjectsMatrix(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		matrix, err := e.pageMatrixFromViewport(page, args[2:])
		if err != nil {
			return err
		}
		return e.currentEditor.TransformObjectsMatrix(page, e.stringsFromJS(args[1]), matrix)
	})
}

// flipObjects 镜像同页选区
// 入参: args 页面索引、对象标识数组和镜像轴
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) flipObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.FlipObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// cropImage 设置图片裁剪范围，保留原始图片数据
// 入参: args 页面索引、对象标识及页面毫米坐标中的横纵坐标和宽高
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) cropImage(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		return e.currentEditor.CropImage(page, args[1].String(), box)
	})
}

// resetImageCrop 还原跨范围复制图片的会话裁剪，不移除原始及父级裁剪
// 入参: args 页面索引及对象标识
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) resetImageCrop(args []platformValue) (any, error) {
	return e.changeObjects(func() error { return e.currentEditor.ResetImageCrop(args[0].Int(), args[1].String()) })
}

// fitImage 按原始比例适应或填充图片框
// 入参: args 页面索引、对象标识和适应方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) fitImage(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.FitImage(args[0].Int(), args[1].String(), args[2].String())
	})
}

// previewImage 在页面副本中显示指定图片的完整内容，不改变正文、历史或缓存
// 入参: args 页面索引和图片对象标识
// 返回: any 页面SVG和分离的图片资源, error 错误信息
func (e *businessEngine) previewImage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, err := e.currentEditor.PageContext(e.operationContext(), args[0].Int())
	if err != nil {
		return nil, err
	}
	id := args[1].String()
	found := false
	for i := range page.Content.Layer {
		for j := range page.Content.Layer[i].Objects {
			object := &page.Content.Layer[i].Objects[j]
			if object.Type == "ImageObject" && object.ImageObject != nil && object.ImageObject.ID == id {
				object.ImageObject.Clips = nil
				if full, err := object.ImageObject.ImageBounds(); err == nil {
					before, beforeErr := ofdgo.ParseBox(object.ImageObject.Boundary)
					object.ImageObject.Boundary = signatureBoxText(full)
					if beforeErr == nil && (before.X != full.X || before.Y != full.Y) {
						values := ofdgo.NewMatrix(object.ImageObject.CTM).Values()
						if object.ImageObject.CTM == "" {
							values = [6]float64{before.W, 0, 0, before.H, 0, 0}
						}
						values[4] += before.X - full.X
						values[5] += before.Y - full.Y
						object.ImageObject.CTM = ofdgo.MatrixFromValues(values).String()
					}
				}
				found = true
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("image object %q not found", id)
	}
	var out bytes.Buffer
	resources, err := e.currentSession.Renderer.RenderToSVGWithResourcesContext(e.operationContext(), page, &out)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"svg": out.String(), "images": e.svgImagesToJS(resources.Images)}), nil
}

// svgImagesToJS 将图片资源以二进制数组传给前端，不使用base64
// 入参: images SVG引用的图片资源
// 返回: []any 图片标识、类型和数据
func (e *businessEngine) svgImagesToJS(images []ofdgo.SVGImage) []any {
	items := make([]any, len(images))
	for i, image := range images {
		items[i] = map[string]any{"name": image.Name, "mime": image.MIME, "bytes": bytesToJS(image.Data)}
	}
	return items
}

// transformObjects 统一移动或缩放选区，生成一次撤销记录
// 入参: args 页面索引、对象标识数组、横纵位移和正缩放比例
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		dx, dy, err := e.pageTransformFromViewport(page, args[2].Float(), args[3].Float(), args[4].Float())
		if err != nil {
			return err
		}
		return e.currentEditor.TransformObjects(page, e.stringsFromJS(args[1]), dx, dy, args[4].Float())
	})
}

// alignObjects 对齐选区中的对象
// 入参: args 页面索引、对象标识数组和对齐方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) alignObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.AlignObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// deleteObjects 一次删除选区中的对象
// 入参: args 页面索引和对象标识数组
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) deleteObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.DeleteObjects(args[0].Int(), e.stringsFromJS(args[1]))
	})
}

// eraseObjectsPath 按页面闭合折线范围擦除对象，保留局部裁剪之外的内容
// 入参: args 页面索引、对象标识数组和坐标点数组
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) eraseObjectsPath(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[2]))
		if err != nil {
			return err
		}
		return e.currentEditor.EraseObjectsPath(page, e.stringsFromJS(args[1]), points)
	})
}

// pointsFromJS 读取前端页面坐标点数组
// 入参: value 坐标点数组
// 返回: []ofdgo.Point 页面毫米坐标
func (e *businessEngine) pointsFromJS(value platformValue) []ofdgo.Point {
	points := make([]ofdgo.Point, value.Length())
	for i := range points {
		point := value.Index(i)
		points[i] = ofdgo.Point{X: point.Get("x").Float(), Y: point.Get("y").Float()}
	}
	return points
}

// eraseObjects 按页面矩形范围擦除对象，保留局部裁剪之外的内容
// 入参: args 页面索引、对象标识数组和毫米坐标范围
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) eraseObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{
			X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float(),
		})
		if err != nil {
			return err
		}
		return e.currentEditor.EraseObjects(page, e.stringsFromJS(args[1]), box)
	})
}

// changeObjects 提交库层批量操作，无修改时复用当前预览
// 入参: apply 待执行的编辑操作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeObjects(apply func() error) (any, error) {
	return e.changeAtomicObjects(func() error {
		return e.currentEditor.Transaction(func(*ofdgo.Editor) error { return apply() })
	})
}

// changeAtomicObjects 执行库层原子操作，按文档版本更新预览
// 入参: apply 已具备事务保证的编辑操作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeAtomicObjects(apply func() error) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	fontRevision := e.currentEditor.FontRevision()
	if err := apply(); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision && e.currentEditor.FontRevision() == fontRevision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// insertImage 按原始比例创建图片对象
// 入参: args 页码、图片数据、横纵坐标和宽度
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertImage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[1])
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	content, err := e.currentSession.pageContent(page)
	if err != nil {
		return nil, err
	}
	pageBox, err := e.currentSession.pageBox(page, content)
	if err != nil {
		return nil, err
	}
	var id string
	if err := e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		resourceID, err := editor.AddImage(data)
		if err != nil {
			return err
		}
		size, err := editor.ImageSize(resourceID)
		if err != nil {
			return err
		}
		width := args[4].Float()
		box := ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: width, H: width * float64(size.Y) / float64(size.X)}
		if box.Y < 0 {
			box.Y = 0
		}
		if box.Y >= pageBox.H {
			box.Y = math.Max(0, pageBox.H-math.Min(box.H, pageBox.H))
		}
		if height := pageBox.H - box.Y; box.H > height {
			box.W *= height / box.H
			box.H = height
		}
		box.X += pageBox.X
		box.Y += pageBox.Y
		object := ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &ofdgo.ImageObject{
			ResourceID: resourceID, Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H),
		}}
		id, err = e.addEditorObject(page, object, args[5:])
		return err
	}); err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// addEditorObject 向页面或指定复合范围写入对象并返回稳定选区标识
// 入参: page 页码, object 新对象, scope 可选父路径
// 返回: string 选区标识, error 错误信息
func (e *businessEngine) addEditorObject(page int, object ofdgo.GraphicObject, scope []platformValue) (string, error) {
	if len(scope) > 0 {
		if key := optionalString(scope[0]); key != "" {
			path, err := e.compositePath(key)
			if err != nil {
				return "", err
			}
			index, err := e.currentEditor.AddCompositeObject(page, path, object)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s/%d", key, index), nil
		}
	}
	return e.currentEditor.AddObject(page, object)
}

// insertEditorObject 复用顶层和内部范围插入流程，返回稳定选区
// 入参: page 页码, object 新对象, scope 可选父路径
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) insertEditorObject(page int, object ofdgo.GraphicObject, scope []platformValue) (any, error) {
	id, err := e.addEditorObject(page, object, scope)
	if err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// editorOperationProgress 节流长操作检查点并向浏览器让出执行，保证阶段开始和结束可取消
// 入参: callback 浏览器进度回调
// 返回: func(string, int, int) error 进度回调
func (e *businessEngine) editorOperationProgress(callback platformValue) func(string, int, int) error {
	var lastStage string
	var lastProgress time.Time
	return func(stage string, completed, total int) error {
		if stage == lastStage && (total == 0 || completed != total) && time.Since(lastProgress) < 32*time.Millisecond {
			return nil
		}
		lastStage, lastProgress = stage, time.Now()
		return awaitExport(e.operationContext(), callback, stage, completed, total)
	}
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
	var err error
	credentials.Password, err = e.bytesFromJS(value.Get("password"))
	return credentials, err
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
	return map[string]any{"signatures": infos, "signatureCount": len(infos), "signatureError": ""}, nil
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
		end := min(total, start+count)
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
	inserted, err := e.currentEditor.ImportPagesFromInput(ctx, input, pages, at, options)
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
	cleanup := func() { clear(password) }
	opts := base
	opts.RendererOptions = slices.Clone(base.RendererOptions)
	if isNilValue(settings) || settings.Type() != platformTypeObject {
		return opts, cleanup, nil
	}
	if v := optionalString(settings.Get("format")); v != "" {
		opts.OutputFormat = v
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
	if v := settings.Get("fallbackRasterDPI"); v.Type() == platformTypeNumber {
		opts.FallbackRasterDPI = v.Float()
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
	type batchItemOutput struct {
		format ofdgo.OutputFormat
		buf    bytes.Buffer
		pages  []any
		size   int64
	}
	count := itemsArg.Length()
	items := make([]ofdgo.BatchConvertItem, count)
	outputs := make([]*batchItemOutput, count)
	var cleanups []func()
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()
	findFormat := func(value string) (ofdgo.OutputFormat, error) {
		for _, f := range ofdgo.OutputFormats() {
			if f.Value == value {
				return f, nil
			}
		}
		return ofdgo.OutputFormat{}, fmt.Errorf("unsupported conversion format %q", value)
	}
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
			itemOpts.OutputFormat = fmtOverride
		}
		if pagesVal := entry.Get("pages"); pagesVal.Type() == platformTypeString {
			itemOpts.PageRange = strings.TrimSpace(pagesVal.String())
		}
		fmtInfo, err := findFormat(itemOpts.OutputFormat)
		if err != nil {
			return nil, err
		}
		out := &batchItemOutput{format: fmtInfo}
		outputs[i] = out
		item := ofdgo.BatchConvertItem{Name: name, Input: input, Options: &itemOpts}
		if fmtInfo.Paged {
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
	ctx := e.operationContext()
	if len(args) > 4 && args[4].Type() == platformTypeFunction {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	completed := 0
	if len(args) > 3 && args[3].Type() == platformTypeFunction {
		batchOpts.OnItemDone = func(res ofdgo.BatchConvertResult) error {
			completed++
			errText := ""
			if res.Err != nil {
				errText = res.Err.Error()
			}
			return awaitExport(ctx, args[3], completed, count, res.Index, res.Name, errText)
		}
	}
	results, batchErr := ofdgo.ConvertBatch(ctx, items, batchOpts)
	if batchErr != nil {
		return nil, batchErr
	}
	payload := make([]any, len(results))
	for i, res := range results {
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
			entry["error"] = res.Err.Error()
		} else {
			out := outputs[i]
			entry["mime"] = out.format.MIME
			if out.format.Paged {
				files := out.pages
				if files == nil {
					files = []any{}
				}
				entry["files"] = files
				entry["size"] = out.size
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
	return successResult(map[string]any{"results": payload}), nil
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
	snapshot := e.takeSaveSnapshot()
	if snapshot == nil {
		return nil, fmt.Errorf("save snapshot is not prepared")
	}
	defer func() { _ = snapshot.Close() }()
	return e.saveEditor(snapshot, args)
}

// discardSave 释放尚未写出的保存快照
// 入参: args 空参数
// 返回: any 操作结果, error 错误信息
func (e *businessEngine) discardSave(args []platformValue) (any, error) {
	e.closeSaveSnapshot()
	return successResult(nil), nil
}

// saveDocument 分块写出当前编辑文档或指定页面，未编辑的明文外部源文档在有损模式下直接流式转换输出
// 入参: args 数据写出回调、可选准备进度回调和可选页面索引
// 返回: any 保存结果, error 错误信息
func (e *businessEngine) saveDocument(args []platformValue) (any, error) {
	if e.currentEditor == nil {
		if e.currentSession == nil {
			return nil, fmt.Errorf("ofd document is not opened")
		}
		var options ofdgo.WriteOptions
		if len(args) > 3 {
			if err := e.compressionFromJS(args[3], &options.Compression); err != nil {
				return nil, err
			}
		}
		hasIndices := len(args) > 2 && !isNilValue(args[2])
		if !hasIndices && options.Compression.Mode == ofdgo.CompressionLossy && !e.currentSession.Reader.Encryption().Encrypted {
			sourceInput := e.currentSession.sourceInput
			sourceFormat := e.currentSession.sourceFormat
			if e.source != nil {
				sourceInput = e.source.input
				sourceFormat = e.source.format
			}
			if sourceInput != nil && sourceFormat != "" {
				return e.saveSourceCompressed(sourceInput, sourceFormat, args, options.Compression)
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
	return e.saveEditor(editor, args)
}

// saveSourceCompressed 将未编辑的明文外部源文档直接按有损压缩流式转为OFD，避免生成中间无损图像快照
// 入参: input 源文档输入, format 源文档格式, args 写出回调、进度回调、页码、压缩选项与取消检查, compression 压缩配置
// 返回: any 保存结果, error 转换或写出错误
func (e *businessEngine) saveSourceCompressed(input *ofdgo.Input, format string, args []platformValue, compression ofdgo.CompressionOptions) (any, error) {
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
	if e.source == nil && e.currentSession.sourceFontFS == nil && len(fontNames) != 0 && (e.loadFont != nil || fontCallback.Type() == platformTypeFunction) {
		sources = append(slices.Clone(sources), ofdgo.NewLazyFontFS(fontNames, func(name string) ([]byte, error) {
			if e.loadFont != nil {
				return e.loadFont(name)
			}
			return e.loadConversionFont(fontCallback, name)
		}))
	}
	rendererOpts := []ofdgo.RendererOption{ofdgo.WithFontDirs(dirs...), ofdgo.WithFontFS(sources...), ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends())}
	var onProgress func(ofdgo.ConvertProgress) error
	if len(args) > 1 {
		report := e.editorOperationProgress(args[1])
		onProgress = func(progress ofdgo.ConvertProgress) error {
			return report(progress.Stage, progress.Completed, progress.Total)
		}
	}
	_, err := ofdgo.Convert(ctx, input, writer, ofdgo.ConvertOptions{
		Runtime:         e.runtime,
		InputFormat:     format,
		OutputFormat:    "ofd",
		Compression:     compression,
		Compatibility:   e.compatibility,
		RendererOptions: rendererOpts,
		OnProgress:      onProgress,
	})
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD"}), nil
}

// saveEditor 统一分块写出及进度取消，加密策略由库层执行
// 入参: editor 待写出文档, args 写出回调、进度回调及可选页面索引、压缩配置、取消检查
// 返回: any 保存结果, error 错误信息
func (e *businessEngine) saveEditor(editor *ofdgo.Editor, args []platformValue) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("missing output callback")
	}
	if len(args) > 1 {
		editor.OnWriteProgress = e.editorOperationProgress(args[1])
		defer func() { editor.OnWriteProgress = nil }()
	}
	var err error
	var options ofdgo.WriteOptions
	ctx := e.operationContext()
	if len(args) > 3 {
		if err := e.compressionFromJS(args[3], &options.Compression); err != nil {
			return nil, err
		}
	}
	if len(args) > 4 {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	writer := bufio.NewWriterSize(exportWriter{write: args[0], ctx: ctx}, 1<<20)
	if len(args) > 2 && !isNilValue(args[2]) {
		_, err = editor.WritePagesTo(ctx, writer, e.indexesFromJS(args[2]), options)
	} else {
		_, err = editor.WriteToWithOptions(ctx, writer, options)
	}
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "application/ofd", "label": "OFD"}), nil
}

// compressionFromJS 读取压缩配置并交给库层校验
// 入参: value 浏览器配置, options 目标配置
// 返回: error 配置错误
func (e *businessEngine) compressionFromJS(value platformValue, options *ofdgo.CompressionOptions) error {
	if err := json.Unmarshal([]byte(platformJSON(value)), options); err != nil {
		return err
	}
	return options.Validate()
}

// newOutputContext 创建单次串行操作的取消Context，并复用或使用零分配取消检查器
// 入参: checkpoint 浏览器取消检查回调或共享取消标记
// 返回: *outputContext 操作Context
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
// 返回: *outputContext 操作Context, func(string, int, int) error 阶段进度回调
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
		"ofdgoOutputFormats":              func([]platformValue) (any, error) { return ofdgo.OutputFormats(), nil },
		"ofdgoMemoryStats":                func([]platformValue) (any, error) { return readMemoryStats(), nil },
		"ofdgoConfigure":                  e.configureDocument,
		"ofdgoSetCompatibility":           e.setCompatibility,
		"ofdgoDocumentInfo":               e.documentInfo,
		"ofdgoEditorInfo":                 e.editorState,
		"ofdgoVerifySignatures":           e.verifySignatures,
		"ofdgoVerifySignatureTimestamp":   e.verifySignatureTimestamp,
		"ofdgoVerifySignatureRevocation":  e.verifySignatureRevocation,
		"ofdgoParseSignatureSeal":         e.parseSignatureSeal,
		"ofdgoOFDEntrySignatureProtected": e.ofdEntrySignatureProtected,
		"ofdgoRenderPage":                 e.renderPage,
		"ofdgoPageInfos":                  e.pageInfos,
		"ofdgoPageText":                   e.pageTextResult,
		"ofdgoPageObjects":                e.pageObjects,
		"ofdgoObjectDetail":               e.objectDetail,
		"ofdgoOutlineLinks":               e.outlineLinks,
		"ofdgoStructureTargets":           e.structureTargets,
		"ofdgoStructureObjects":           e.structureObjects,
		"ofdgoStructureXML":               e.structureXML,
		"ofdgoChangeStructure":            e.changeStructure,
		"ofdgoOpenLinks":                  e.openLinks,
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
		"ofdgoTableCellRichText":          e.tableCellRichText,
		"ofdgoStyleTableCells":            e.styleTableCells,
		"ofdgoFormatTableCells":           e.formatTableCells,
		"ofdgoCheckTextFont":              e.checkTextFont,
		"ofdgoFontPreferenceOrder":        e.fontPreferenceOrder,
		"ofdgoInsertImage":                e.insertImage,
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

// operationContext 返回当前操作Context
// 返回: context.Context 操作Context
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
