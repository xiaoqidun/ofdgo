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

//go:build !wasm

package webui

import (
	"bytes"
	"context"
	"crypto"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoqidun/ofdgo"
)

// 平台值类型枚举
const (
	platformTypeUndefined = iota
	platformTypeNull
	platformTypeNumber
	platformTypeString
	platformTypeBoolean
	platformTypeObject
	platformTypeFunction
)

// 原生端文档会话各类缓存内存预算上限
const (
	sessionTextCacheBytes    = 32 << 20
	sessionSVGFontCacheBytes = 32 << 20
	sessionPageCacheBytes    = 64 << 20
	editorObjectCacheBytes   = 48 << 20
)

// 主画布与预览渲染的默认调度优先级及资源配额
const (
	renderPriorityMain    = 2
	renderPriorityPreview = 5
	renderQuotaMain       = 12 << 20
	renderQuotaPreview    = 4 << 20
	renderQuotaRasterMin  = 8 << 20
	renderQuotaRasterMax  = 96 << 20
	renderQuotaPreviewMax = 16 << 20
	renderBudgetDefault   = 256 << 20
	renderBudgetMin       = 128 << 20
	renderBudgetMax       = 512 << 20
	renderBudgetMaxSkips  = 4
)

// nativeFields 缓存可直接展开的JSON字段，空值使用标准编码
var nativeFields sync.Map

// pureJSONTypes 缓存已验证不含二进制字节与平台包装的强类型纯JSON反射类型
var pureJSONTypes sync.Map

// platformUndefinedValue 表示原生端键缺省或未定义参数的唯一哨兵值
var platformUndefinedValue = platformUndefinedType{}

// NativeResolver 将授权标识解析为随机读取源，生命周期由宿主管理
// 入参: token 资源授权标识
// 返回: io.ReaderAt 随机读取器, int64 资源大小, error 解析错误
type NativeResolver func(token string) (io.ReaderAt, int64, error)

// NativeOutputRequest 请求为整次批量转换预留唯一输出入口
type NativeOutputRequest struct {
	Destination           any
	Base, Extension, MIME string
	Paged                 bool
}

// NativeOutputTarget 保存预留目标，Name为根目录下可整体删除的入口名
// Destination交给OpenWriter，分页写入名为Base/页文件名，单文件写入名为Base.Extension
type NativeOutputTarget struct {
	Destination any
	Base, Name  string
}

// NativeCommittedOutput 表示提交完成后可导出只读文件描述的原生输出写入器
type NativeCommittedOutput interface {
	CommittedFile() (map[string]any, error)
}

// PureJSON 包装不含二进制字节与平台句柄的强类型纯JSON值，供宿主跳过深度反射与递归编码
type PureJSON struct {
	Value any
}

// NativeEngine 保存独立会话，页面渲染可并行，修改等待已开始的只读任务完成
// Runtime、RenderParallelism及各回调应在首次Call前配置，回调不可重入Call或Close
// Resolve返回的资源需保持有效直到相应会话关闭，RenderParallelism为零时使用可用处理器数
// OpenWriter须避免覆盖已有文件，成功时Close提交，失败时调用可选Abort，CleanupOutput须幂等
type NativeEngine struct {
	businessEngine
	Runtime           *ofdgo.Runtime
	ConversionPool    *ofdgo.ConversionPool
	RenderParallelism int
	Resolve           NativeResolver
	LoadFont          func(context.Context, string) ([]byte, error)
	OpenWriter        func(context.Context, any, string) (io.WriteCloser, error)
	ReserveOutput     func(context.Context, NativeOutputRequest) (NativeOutputTarget, error)
	CleanupOutput     func(context.Context, NativeOutputTarget) error
	ImageURLPrefix    string
	KnownResource     func(name string) bool
	ReadOnlyResources bool
	gate              chan struct{}
	stateMu           sync.RWMutex
	mutating          bool
	mutatingDone      chan struct{}
	forkMu            sync.Mutex
	once              sync.Once
	saves             sync.WaitGroup
	closedFlag        atomic.Bool
	pageCount         atomic.Int64
	activeRenders     atomic.Int32
	canceledCount     atomic.Int32
	configMu          sync.RWMutex
	initialized       bool
	detachedCompat    ofdgo.CompatibilityOptions
	detachedBatchKey  string
	detachedBatchFS   *ofdgo.FontFS
	detachedFontDirs  []string
	ctxMu             sync.Mutex
	sourceCtx         context.Context
	editorReadMu      sync.Mutex
	renderMu          sync.Mutex
	activeSession     *session
	renderCount       int
	bgCount           int
	renderSeq         uint64
	renderContexts    map[uint64]context.Context
	renderCtxStops    map[uint64]func()
	saveSeq           uint64
	saveContexts      map[uint64]context.Context
	renderDone        chan struct{}
	bgDone            chan struct{}
	renderSlots       *renderLimiter
	renderBudget      *renderMemoryBudget
	pageTextSlots     chan struct{}
	renderIdle        []*session
}

// renderBudgetWaiter 保存交互渲染内存预算队列中的单个等待请求
type renderBudgetWaiter struct {
	priority int
	seq      uint64
	skips    int
	need     int64
	ready    chan struct{}
	granted  bool
}

// renderMemoryBudget 为交互式页面渲染提供独立于后台批量转换与虚拟打印的内存配额隔离池
type renderMemoryBudget struct {
	mu      sync.Mutex
	limit   int64
	used    int64
	active  int
	nextSeq uint64
	waiters []*renderBudgetWaiter
}

// renderWaiter 保存优先级渲染队列中的单个等待请求
type renderWaiter struct {
	priority int
	seq      uint64
	ready    chan struct{}
	granted  bool
}

// renderLimiter 按优先级调度并行渲染槽位并为高优主画布预留保底槽位
type renderLimiter struct {
	mu        sync.Mutex
	limit     int
	lowLimit  int
	active    int
	activeLow int
	nextSeq   uint64
	waiters   []*renderWaiter
}

// nativeReader 在会话当前操作上下文或请求上下文中分块读取，不捕获已结束请求的上下文
type nativeReader struct {
	engine *NativeEngine
	ctx    context.Context
	input  io.ReaderAt
}

// nativeCall 保存单次worker适配状态
type nativeCall struct {
	engine      *NativeEngine
	ctx         context.Context
	emit        func(any)
	output      io.WriteCloser
	buffer      bytes.Buffer
	destination any
	files       []any
	currentName string
	mime        string
	size        int64
	exporting   bool
	batch       bool
	archive     bool
	base        string
	extension   string
	paged       bool
	reserved    *NativeOutputTarget
	committed   bool
}

// platformUndefinedType 区分原生端未定义参数与显式JSON空值
type platformUndefinedType struct{}

// platformValue 仅承载JSON参数、字节与宿主回调，不执行脚本
type platformValue struct{ value any }

// nativeCallback 同步宿主回调
type nativeCallback func(...any) (any, error)

// nativeField 保存字段名称、嵌套路径位置及空值省略规则
type nativeField struct {
	name      string
	index     []int
	omitEmpty bool
}

// NewNativeEngine 创建独立业务会话，resolver不接收未经授权的文件路径
// 入参: resolve 宿主资源解析回调
// 返回: *NativeEngine 独立原生业务引擎
func NewNativeEngine(resolve NativeResolver) *NativeEngine { return &NativeEngine{Resolve: resolve} }

// newRenderMemoryBudget 创建独立的交互式页面渲染内存配额池
// 入参: limit 内存配额上限字节数
// 返回: *renderMemoryBudget 内存预算调度器
func newRenderMemoryBudget(limit int64) *renderMemoryBudget {
	limit = max(int64(renderBudgetMin), min(int64(renderBudgetMax), limit))
	return &renderMemoryBudget{limit: limit}
}

// newRenderLimiter 创建支持优先级排序与高优保底槽位的渲染限流器
// 入参: limit 总并行度上限
// 返回: *renderLimiter 优先级渲染限流器
func newRenderLimiter(limit int) *renderLimiter {
	limit = max(2, limit)
	return &renderLimiter{limit: limit, lowLimit: max(1, limit/2)}
}

// renderPriority 从页面渲染参数中解析调度优先级及预览标记
// 入参: args 渲染调用参数
// 返回: int 优先级数值，越小越优先, bool 是否为仅预览模式
func renderPriority(args []any) (int, bool) {
	preview := len(args) > 6 && platformValueOf(args[6]).Type() == platformTypeBoolean && platformValueOf(args[6]).Bool()
	if len(args) > 7 && platformValueOf(args[7]).Type() == platformTypeNumber {
		priority := platformValueOf(args[7]).Int()
		if priority < 0 {
			return 0, preview
		}
		if priority > 6 {
			return 6, preview
		}
		return priority, preview
	}
	if preview {
		return renderPriorityPreview, true
	}
	return renderPriorityMain, false
}

// nativeReadOnly 判断不会改变文档、字体来源或渲染配置的查询
// 入参: name 操作名称
// 返回: bool 是否保留空闲渲染会话
func nativeReadOnly(name string) bool {
	switch name {
	case "ofdgoActionList", "ofdgoAnnotationInfos", "ofdgoCheckDocument", "ofdgoCheckTextFont", "ofdgoCompositeObjects", "ofdgoDeclaredResources", "ofdgoDestinationView",
		"ofdgoDetectParagraph", "ofdgoDetectParagraphs", "ofdgoDistributionAxes", "ofdgoDocumentInfo", "ofdgoDocumentNavigation", "ofdgoDocumentVersions", "ofdgoEditorFont",
		"ofdgoEditorInfo", "ofdgoExportAttachment", "ofdgoExportDocument", "ofdgoExportFormats", "ofdgoExportImages",
		"ofdgoExportInvoice", "ofdgoExportMedia", "ofdgoExportPage", "ofdgoExportResource", "ofdgoExportSelection", "ofdgoExportVersion",
		"ofdgoFontFace", "ofdgoFontFaces", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoFontPreview",
		"ofdgoGenerateVisualSeal", "ofdgoGetRichText", "ofdgoImagePreview", "ofdgoImages", "ofdgoInspectImage", "ofdgoInspectOfficeSource", "ofdgoInvoice", "ofdgoInvoices",
		"ofdgoListHeaderFooter", "ofdgoLoadSource", "ofdgoMatchFontFiles", "ofdgoMatchInvoiceBindings", "ofdgoMemoryStats", "ofdgoObjectDetail", "ofdgoOFDEntrySignatureProtected", "ofdgoOpenLinks", "ofdgoOutlineLinks", "ofdgoOutputFormats",
		"ofdgoPackageDocuments", "ofdgoPageInfos", "ofdgoPageInteractions", "ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoPageSettings", "ofdgoPageText", "ofdgoPagesText", "ofdgoParsePageRange", "ofdgoParseSignatureSeal", "ofdgoPlanPrint", "ofdgoPreviewBarcode", "ofdgoPreviewImage",
		"ofdgoPreviewRichText", "ofdgoPreviewSignatureSeal", "ofdgoPreviewText", "ofdgoPreviewTextSelection", "ofdgoPrintHTML", "ofdgoPrintPDF",
		"ofdgoPrintSide", "ofdgoPrintSideImage", "ofdgoReadAnnotation", "ofdgoRemoveImageBackground", "ofdgoRenderBackends", "ofdgoRenderPage", "ofdgoResourceLocations",
		"ofdgoResourceReferences", "ofdgoResourceTargets", "ofdgoResources", "ofdgoRichTextFonts", "ofdgoSVGFontData",
		"ofdgoSearchPage", "ofdgoSearchPages", "ofdgoShrinkSession", "ofdgoSignaturePlacement", "ofdgoStructureObjects", "ofdgoStructureTargets",
		"ofdgoStructureXML", "ofdgoStyleResource", "ofdgoTextSelection", "ofdgoValidateActionTargets", "ofdgoValidateInvoice",
		"ofdgoVerifySignatureRevocation", "ofdgoVerifySignatureTimestamp",
		"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract":
		return true
	}
	return false
}

// nativeDetachedCall 判断与当前文档会话无关、可直接绕开会话门控并发执行的操作
// 入参: name 操作名称
// 返回: bool 是否绕开会话门控
func nativeDetachedCall(name string) bool {
	switch name {
	case "ofdgoConvertFile", "ofdgoConvertBatch", "ofdgoPackFiles", "ofdgoDetectFormat", "ofdgoMemoryStats", "ofdgoVerifySignatureTimestamp", "ofdgoVerifySignatureRevocation", "ofdgoParseSignatureSeal",
		"ofdgoFontFaces", "ofdgoFontFace", "ofdgoFontMenu", "ofdgoFontPreferenceOrder", "ofdgoCheckTextFont", "ofdgoImagePreview", "ofdgoRemoveImageBackground", "ofdgoGenerateVisualSeal", "ofdgoPreviewBarcode",
		"ofdgoOutputFormats", "ofdgoExportFormats", "ofdgoRenderBackends",
		"ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolMerge", "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract":
		return true
	}
	return false
}

// nativeConcurrentPrint 判断可在释放全局引擎门控后并发访问当前打印文档快照的操作
// 入参: name 操作名称
// 返回: bool 是否走无全局门控打印路径
func nativeConcurrentPrint(name string) bool {
	switch name {
	case "ofdgoPrintPDF", "ofdgoPrintHTML", "ofdgoPrintSide", "ofdgoPrintSideImage":
		return true
	}
	return false
}

// nativeConcurrentExport 判断可短持门控派生独立只读工作会话后并发执行的只读导出操作
// 入参: name 操作名称
// 返回: bool 是否并发导出
func nativeConcurrentExport(name string) bool {
	switch name {
	case "ofdgoExportDocument", "ofdgoExportPage", "ofdgoExportImages", "ofdgoExportAttachment", "ofdgoExportMedia", "ofdgoExportResource", "ofdgoExportVersion":
		return true
	}
	return false
}

// nativeConcurrentRead 判断可在独立只读工作会话上与并行渲染池并发执行的查询
// 入参: name 操作名称, editing 是否存在活动编辑器实例
// 返回: bool 是否允许不排空渲染池并发执行
func nativeConcurrentRead(name string, editing bool) bool {
	switch name {
	case "ofdgoPagesText", "ofdgoPageInfos", "ofdgoPageInteractions", "ofdgoSearchPage", "ofdgoSearchPages",
		"ofdgoOutlineLinks", "ofdgoDestinationView",
		"ofdgoAnnotationInfos", "ofdgoDocumentNavigation",
		"ofdgoStructureTargets", "ofdgoStructureXML", "ofdgoDeclaredResources", "ofdgoResources", "ofdgoResourceReferences",
		"ofdgoResourceLocations", "ofdgoStyleResource", "ofdgoOFDEntrySignatureProtected",
		"ofdgoFontPreview", "ofdgoSignaturePlacement":
		return true
	case "ofdgoOpenLinks", "ofdgoDocumentVersions", "ofdgoInvoices", "ofdgoInvoice", "ofdgoMatchInvoiceBindings", "ofdgoPageSettings",
		"ofdgoInspectImage", "ofdgoInspectOfficeSource", "ofdgoImages", "ofdgoExportInvoice", "ofdgoValidateInvoice":
		return !editing
	}
	return false
}

// nativeConcurrentEditorQuery 判断可在不排空并行渲染池下走并发只读通道的编辑或双态只读查询
// 入参: name 操作名称
// 返回: bool 是否支持无排空并发查询
func nativeConcurrentEditorQuery(name string) bool {
	switch name {
	case "ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoObjectDetail", "ofdgoInspectImage", "ofdgoImages",
		"ofdgoCompositeObjects", "ofdgoActionList", "ofdgoListHeaderFooter", "ofdgoStructureObjects",
		"ofdgoResourceTargets", "ofdgoEditorInfo", "ofdgoPackageDocuments", "ofdgoGetRichText",
		"ofdgoRichTextFonts", "ofdgoReadAnnotation", "ofdgoDetectParagraph", "ofdgoDetectParagraphs",
		"ofdgoTextSelection", "ofdgoEditorFont", "ofdgoDistributionAxes", "ofdgoValidateActionTargets":
		return true
	}
	return false
}

// nativeEditorQueryUsesFineLock 判断并发只读查询内部是否已按细粒度withEditor加锁保护编辑器访问
// 入参: name 操作名称
// 返回: bool 是否使用细粒度编辑器锁
func nativeEditorQueryUsesFineLock(name string) bool {
	switch name {
	case "ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoObjectDetail", "ofdgoInspectImage", "ofdgoImages", "ofdgoEditorFont", "ofdgoPackageDocuments":
		return true
	}
	return false
}

// nativeEditorQueryPageIndex 解析并发只读查询关联的零基页码，不涉及单页同步时返回false
// 入参: name 操作名称, values 平台参数列表
// 返回: int 零基页码, bool 是否存在需同步页码
func nativeEditorQueryPageIndex(name string, values []platformValue) (int, bool) {
	switch name {
	case "ofdgoPageObjects", "ofdgoListPageObjects", "ofdgoObjectDetail", "ofdgoInspectImage", "ofdgoCompositeObjects",
		"ofdgoStructureObjects", "ofdgoResourceTargets", "ofdgoReadAnnotation",
		"ofdgoDetectParagraph", "ofdgoDetectParagraphs", "ofdgoTextSelection",
		"ofdgoGetRichText", "ofdgoRichTextFonts", "ofdgoDistributionAxes":
		if len(values) > 0 && values[0].Type() == platformTypeNumber {
			if idx := values[0].Int(); idx >= 0 {
				return idx, true
			}
		}
	case "ofdgoActionList", "ofdgoImages":
		if len(values) > 1 && values[1].Type() == platformTypeNumber {
			if idx := values[1].Int(); idx >= 0 {
				return idx, true
			}
		}
	}
	return 0, false
}

// nativeSourceConcurrentRead 判断在渐进打开外部文档阶段仍可不经过导入器并发执行的只读查询
// 入参: name 操作名称
// 返回: bool 是否可直接并发读取
func nativeSourceConcurrentRead(name string) bool {
	return name == "ofdgoDocumentVersions" || name == "ofdgoInspectOfficeSource"
}

// nativeSourceProgressiveText 判断在渐进打开外部文档阶段走独立可让步并发只读通道的搜索与取文本操作
// 入参: name 操作名称
// 返回: bool 是否走渐进可让步并发只读通道
func nativeSourceProgressiveText(name string) bool {
	return name == "ofdgoSearchPages" || name == "ofdgoPagesText"
}

// nativeReplacesSource 判断操作是否会替换或销毁当前渐进外部文档会话
// 入参: name 操作名称, args 调用参数
// 返回: bool 是否替换当前外部文档会话
func nativeReplacesSource(name string, args []any) bool {
	switch name {
	case "ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument":
		return true
	case "ofdgoImportImages":
		return len(args) > 2 && platformValueOf(args[2]).Type() == platformTypeNumber && platformValueOf(args[2]).Int() < 0
	}
	return false
}

// closeDetachedSource 在互斥锁保护下安全关闭已摘除的渐进外部文档会话
// 入参: pending 已摘除的渐进外部文档状态
func closeDetachedSource(pending *pendingSource) {
	if pending == nil {
		return
	}
	pending.markClosed()
	pending.lockUninterruptible()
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
	pending.unlock()
}

// nativeEncodeValue 按direct开关返回PureJSON直通值或兼容展开结构
// 入参: value 业务返回值, direct 是否启用零反射直通
// 返回: any 编码后的原生值
func nativeEncodeValue(value any, direct bool) any {
	if direct {
		return nativeDirect(value)
	}
	return nativePlain(value)
}

// nativeWrapResult 封装业务层返回的顶层结果，避免对已封装响应执行无谓反射拷贝
// 入参: data 业务层原始返回值, direct 是否启用零反射直通
// 返回: map[string]any 顶层响应映射
func nativeWrapResult(data any, direct bool) map[string]any {
	if wrapped, ok := data.(platformValue); ok {
		if direct {
			if m, isMap := nativeDirect(wrapped.value).(map[string]any); isMap {
				return m
			}
		}
		return nativePlain(wrapped).(map[string]any)
	}
	return map[string]any{"ok": true, "data": nativeEncodeValue(data, direct)}
}

// nativeDirect 对不含二进制字节与平台包装的强类型结构直接以PureJSON零反射透传
// 入参: value 待转换值
// 返回: any 直通或兼容原生值
func nativeDirect(value any) any {
	converted, _ := nativeDirectValue(value)
	return converted
}

// nativeDirectValue 执行零反射优先的PureJSON直通转换并返回是否发生替换，消除map/slice写时拷贝前的反射比对
// 入参: value 待转换值
// 返回: any 转换后值, bool 是否发生替换
func nativeDirectValue(value any) (any, bool) {
	switch v := value.(type) {
	case nil:
		return nil, false
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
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
	case []byte, PureJSON, json.RawMessage:
		return value, false
	case platformValue:
		out, _ := nativeDirectValue(v.value)
		return out, true
	case documentInfo:
		return PureJSON{Value: normalizeDocumentInfoDirect(v)}, true
	case *documentInfo:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: normalizeDocumentInfoDirect(*v)}, true
	case editorInfo:
		return PureJSON{Value: normalizeEditorInfoDirect(v)}, true
	case *editorInfo:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: normalizeEditorInfoDirect(*v)}, true
	case editorSelectionInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		if v.SelectedIDs == nil {
			v.SelectedIDs = []string{}
		}
		return PureJSON{Value: v}, true
	case *editorSelectionInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		if copied.SelectedIDs == nil {
			copied.SelectedIDs = []string{}
		}
		return PureJSON{Value: copied}, true
	case editorPageInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		return PureJSON{Value: v}, true
	case *editorPageInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		return PureJSON{Value: copied}, true
	case editorBatchOpsInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		if v.DirtyObjectIDs == nil {
			v.DirtyObjectIDs = []string{}
		}
		if len(v.Objects) == 0 {
			return PureJSON{Value: v}, true
		}
		objs, _ := nativeDirectValue(v.Objects)
		if slice, ok := objs.([]any); ok {
			v.Objects = slice
		}
		return PureJSON{Value: v}, true
	case *editorBatchOpsInfo:
		if v == nil {
			return nil, true
		}
		out, _ := nativeDirectValue(*v)
		return out, true
	case editorReplaceInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		return PureJSON{Value: v}, true
	case *editorReplaceInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		return PureJSON{Value: copied}, true
	case editorRedactInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		return PureJSON{Value: v}, true
	case *editorRedactInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		return PureJSON{Value: copied}, true
	case editorOutlineInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		if v.OutlinePath == nil {
			v.OutlinePath = []int{}
		}
		return PureJSON{Value: v}, true
	case *editorOutlineInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		if copied.OutlinePath == nil {
			copied.OutlinePath = []int{}
		}
		return PureJSON{Value: copied}, true
	case headerFooterActionInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		if v.Rules == nil {
			v.Rules = []ofdgo.HeaderFooterRule{}
		}
		return PureJSON{Value: v}, true
	case *headerFooterActionInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		if copied.Rules == nil {
			copied.Rules = []ofdgo.HeaderFooterRule{}
		}
		return PureJSON{Value: copied}, true
	case flowContentActionInfo:
		v.editorInfo = normalizeEditorInfoDirect(v.editorInfo)
		if v.Flow.ObjectIDs == nil {
			v.Flow.ObjectIDs = []string{}
		}
		return PureJSON{Value: v}, true
	case *flowContentActionInfo:
		if v == nil {
			return nil, true
		}
		copied := *v
		copied.editorInfo = normalizeEditorInfoDirect(copied.editorInfo)
		if copied.Flow.ObjectIDs == nil {
			copied.Flow.ObjectIDs = []string{}
		}
		return PureJSON{Value: copied}, true
	case documentDetails:
		return PureJSON{Value: normalizeDocumentDetailsDirect(v)}, true
	case *documentDetails:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: normalizeDocumentDetailsDirect(*v)}, true
	case memoryStats:
		return PureJSON{Value: v}, true
	case *memoryStats:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: *v}, true
	case pageSearchMatch:
		return PureJSON{Value: v}, true
	case []pageSearchMatch:
		if v == nil {
			return PureJSON{Value: []pageSearchMatch{}}, true
		}
		return PureJSON{Value: v}, true
	case ofdgo.TextMatch:
		return PureJSON{Value: v}, true
	case []ofdgo.TextMatch:
		if v == nil {
			return PureJSON{Value: []ofdgo.TextMatch{}}, true
		}
		return PureJSON{Value: v}, true
	case ofdgo.OutputFormat:
		return PureJSON{Value: v}, true
	case []ofdgo.OutputFormat:
		if v == nil {
			return PureJSON{Value: []ofdgo.OutputFormat{}}, true
		}
		return PureJSON{Value: v}, true
	case ofdgo.BackendInfo:
		return PureJSON{Value: v}, true
	case map[string]ofdgo.BackendInfo:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: v}, true
	case ofdgo.FontInfo:
		return PureJSON{Value: v}, true
	case []ofdgo.FontInfo:
		if v == nil {
			return PureJSON{Value: []ofdgo.FontInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case []ofdgo.OutlineInfo:
		if v == nil {
			return PureJSON{Value: []ofdgo.OutlineInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case []ofdgo.Structure:
		if v == nil {
			return PureJSON{Value: []ofdgo.Structure{}}, true
		}
		return PureJSON{Value: v}, true
	case []ofdgo.AnnotationInfo:
		if v == nil {
			return PureJSON{Value: []ofdgo.AnnotationInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case pageInfo:
		return PureJSON{Value: v}, true
	case []pageInfo:
		if v == nil {
			return PureJSON{Value: []pageInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case annotationPreview:
		return PureJSON{Value: v}, true
	case []annotationPreview:
		if v == nil {
			return PureJSON{Value: []annotationPreview{}}, true
		}
		return PureJSON{Value: v}, true
	case versionEntry:
		return PureJSON{Value: v}, true
	case []versionEntry:
		if v == nil {
			return PureJSON{Value: []versionEntry{}}, true
		}
		return PureJSON{Value: v}, true
	case documentEntry:
		return PureJSON{Value: v}, true
	case []documentEntry:
		if v == nil {
			return PureJSON{Value: []documentEntry{}}, true
		}
		return PureJSON{Value: v}, true
	case attachmentInfo:
		return PureJSON{Value: v}, true
	case []attachmentInfo:
		if v == nil {
			return PureJSON{Value: []attachmentInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case signatureInfo:
		return PureJSON{Value: v}, true
	case []signatureInfo:
		if v == nil {
			return PureJSON{Value: []signatureInfo{}}, true
		}
		return PureJSON{Value: v}, true
	case []int:
		if v == nil {
			return PureJSON{Value: []int{}}, true
		}
		return PureJSON{Value: v}, true
	case []string:
		if v == nil {
			return PureJSON{Value: []string{}}, true
		}
		return PureJSON{Value: v}, true
	case []float64:
		if v == nil {
			return PureJSON{Value: []float64{}}, true
		}
		return PureJSON{Value: v}, true
	case []bool:
		if v == nil {
			return PureJSON{Value: []bool{}}, true
		}
		return PureJSON{Value: v}, true
	case map[string]bool:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: v}, true
	case map[string]string:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: v}, true
	case map[string]int:
		if v == nil {
			return nil, true
		}
		return PureJSON{Value: v}, true
	case map[string]any:
		var out map[string]any
		for k, item := range v {
			converted, changed := nativeDirectValue(item)
			if changed {
				if out == nil {
					out = make(map[string]any, len(v))
					for ck, cv := range v {
						out[ck] = cv
					}
				}
				out[k] = converted
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	case []any:
		var out []any
		for i, item := range v {
			converted, changed := nativeDirectValue(item)
			if changed {
				if out == nil {
					out = make([]any, len(v))
					copy(out, v)
				}
				out[i] = converted
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	}
	rv := reflect.ValueOf(value)
	rt := rv.Type()
	if isPureJSONType(rt) {
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return nil, true
		}
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return PureJSON{Value: []any{}}, true
		}
		return PureJSON{Value: value}, true
	}
	return nativePlain(value), true
}

// isPureJSONType 按类型缓存判定强类型结构是否完全不含[]byte、platformValue与任意接口字段
// 入参: t 待检反射类型
// 返回: bool 是否可安全直通PureJSON
func isPureJSONType(t reflect.Type) bool {
	if cached, ok := pureJSONTypes.Load(t); ok {
		return cached.(bool)
	}
	ok := checkPureJSONType(t, make(map[reflect.Type]bool))
	stored, _ := pureJSONTypes.LoadOrStore(t, ok)
	return stored.(bool)
}

// checkPureJSONType 递归核查类型树是否仅由纯JSON基础类型、结构体、切片及字符串键映射组成
// 入参: t 待检反射类型, visiting 递归环防重集合
// 返回: bool 是否为纯JSON强类型
func checkPureJSONType(t reflect.Type, visiting map[reflect.Type]bool) bool {
	if t == nil {
		return false
	}
	if t == reflect.TypeFor[platformValue]() {
		return false
	}
	if t == reflect.TypeFor[json.RawMessage]() || t == reflect.TypeFor[PureJSON]() {
		return true
	}
	if visiting[t] {
		return true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.String:
		return true
	case reflect.Pointer:
		visiting[t] = true
		defer delete(visiting, t)
		return checkPureJSONType(t.Elem(), visiting)
	case reflect.Array:
		visiting[t] = true
		defer delete(visiting, t)
		return checkPureJSONType(t.Elem(), visiting)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return false
		}
		visiting[t] = true
		defer delete(visiting, t)
		return checkPureJSONType(t.Elem(), visiting)
	case reflect.Map:
		switch t.Key().Kind() {
		case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		default:
			return false
		}
		visiting[t] = true
		defer delete(visiting, t)
		return checkPureJSONType(t.Elem(), visiting)
	case reflect.Struct:
		visiting[t] = true
		defer delete(visiting, t)
		for i := range t.NumField() {
			field := t.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if !field.IsExported() {
				if !field.Anonymous {
					continue
				}
				ft := field.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() != reflect.Struct {
					continue
				}
				if !checkPureJSONType(ft, visiting) {
					return false
				}
				continue
			}
			if !checkPureJSONType(field.Type, visiting) {
				return false
			}
		}
		return true
	}
	return false
}

// normalizeDocumentInfoDirect 规整documentInfo中不带omitempty的空切片字段，保持直通与反射编码语义一致
// 入参: info 文档摘要副本
// 返回: documentInfo 规整后的文档摘要
func normalizeDocumentInfoDirect(info documentInfo) documentInfo {
	if info.Fonts == nil {
		info.Fonts = []ofdgo.FontInfo{}
	}
	if info.Signatures == nil {
		info.Signatures = []signatureInfo{}
	}
	if info.Pages == nil {
		info.Pages = []pageInfo{}
	}
	return info
}

// normalizeEditorInfoDirect 规整editorInfo中不带omitempty的空切片字段，稀疏模式下保留PageCapabilities为nil
// 入参: info 编辑摘要副本
// 返回: editorInfo 规整后的编辑摘要
func normalizeEditorInfoDirect(info editorInfo) editorInfo {
	info.documentInfo = normalizeDocumentInfoDirect(info.documentInfo)
	return info
}

// normalizeDocumentDetailsDirect 规整documentDetails中不带omitempty的空切片字段，保持直通与反射编码语义一致
// 入参: info 文档详情副本
// 返回: documentDetails 规整后的文档详情
func normalizeDocumentDetailsDirect(info documentDetails) documentDetails {
	if info.Fonts == nil {
		info.Fonts = []ofdgo.FontInfo{}
	}
	if info.Signatures == nil {
		info.Signatures = []signatureInfo{}
	}
	return info
}

// nativePlain 保留字节并转换JSON结构，支持匿名嵌入结构展开并安全处理NaN与Inf
// 入参: value 待转换值
// 返回: any 标准原生结构
func nativePlain(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0.0
		}
		return v
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return float32(0)
		}
		return v
	case platformValue:
		return nativePlain(v.value)
	case PureJSON:
		return nativePlain(v.Value)
	case []byte:
		return v
	case map[string]any:
		result := make(map[string]any, len(v))
		for k, item := range v {
			result[k] = nativePlain(item)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = nativePlain(item)
		}
		return result
	case []string:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = item
		}
		return result
	case []int:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = item
		}
		return result
	case []float64:
		result := make([]any, len(v))
		for i, item := range v {
			if math.IsNaN(item) || math.IsInf(item, 0) {
				result[i] = 0.0
			} else {
				result[i] = item
			}
		}
		return result
	case []bool:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = item
		}
		return result
	case map[string]string:
		if v == nil {
			return nil
		}
		result := make(map[string]any, len(v))
		for k, item := range v {
			result[k] = item
		}
		return result
	case map[string]int:
		if v == nil {
			return nil
		}
		result := make(map[string]any, len(v))
		for k, item := range v {
			result[k] = item
		}
		return result
	case map[string]bool:
		if v == nil {
			return nil
		}
		result := make(map[string]any, len(v))
		for k, item := range v {
			result[k] = item
		}
		return result
	case map[int]uint:
		if v == nil {
			return nil
		}
		result := make(map[string]any, len(v))
		for k, item := range v {
			result[strconv.Itoa(k)] = item
		}
		return result
	case memoryStats:
		return map[string]any{"heapInuse": v.HeapInuse, "heapAlloc": v.HeapAlloc, "heapSys": v.HeapSys, "sys": v.Sys}
	case pageInfo:
		item := map[string]any{"index": v.Index, "id": v.ID, "width": sanitizeFloat64(v.Width), "height": sanitizeFloat64(v.Height)}
		if v.HasOpenAction {
			item["hasOpenAction"] = true
		}
		return item
	case []pageInfo:
		result := make([]any, len(v))
		for i, item := range v {
			m := map[string]any{"index": item.Index, "id": item.ID, "width": sanitizeFloat64(item.Width), "height": sanitizeFloat64(item.Height)}
			if item.HasOpenAction {
				m["hasOpenAction"] = true
			}
			result[i] = m
		}
		return result
	case []ofdgo.OutputFormat:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = map[string]any{
				"value": item.Value, "label": item.Label, "extension": item.Extension,
				"mime": item.MIME, "paged": item.Paged, "raster": item.Raster,
			}
		}
		return result
	}
	v := reflect.ValueOf(value)
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		result := make([]any, v.Len())
		for i := range result {
			result[i] = nativePlain(v.Index(i).Interface())
		}
		return result
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		return nativePlain(v.Elem().Interface())
	}
	if v.Kind() == reflect.Map {
		if v.IsNil() {
			return nil
		}
		switch v.Type().Key().Kind() {
		case reflect.String:
			result := make(map[string]any, v.Len())
			iter := v.MapRange()
			for iter.Next() {
				result[iter.Key().String()] = nativePlain(iter.Value().Interface())
			}
			return result
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			result := make(map[string]any, v.Len())
			iter := v.MapRange()
			for iter.Next() {
				result[strconv.FormatInt(iter.Key().Int(), 10)] = nativePlain(iter.Value().Interface())
			}
			return result
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			result := make(map[string]any, v.Len())
			iter := v.MapRange()
			for iter.Next() {
				result[strconv.FormatUint(iter.Key().Uint(), 10)] = nativePlain(iter.Value().Interface())
			}
			return result
		}
	}
	if v.Kind() == reflect.Struct {
		if fields := nativeStructFields(v.Type()); fields != nil {
			result := make(map[string]any, len(fields))
			for _, field := range fields {
				var item reflect.Value
				if len(field.index) == 1 {
					item = v.Field(field.index[0])
				} else {
					item = v.FieldByIndex(field.index)
				}
				if field.omitEmpty {
					switch item.Kind() {
					case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
						if item.Len() == 0 {
							continue
						}
					default:
						if item.Kind() != reflect.Struct && item.IsZero() {
							continue
						}
					}
				}
				result[field.name] = nativePlain(item.Interface())
			}
			return result
		}
		data, err := json.Marshal(value)
		if err != nil {
			data, err = json.Marshal(sanitizeJSONFloats(value))
			if err != nil {
				return nil
			}
		}
		var result any
		if err := json.Unmarshal(data, &result); err != nil {
			return nil
		}
		if fields, ok := result.(map[string]any); ok {
			fillNativeStructFallback(v, fields)
		}
		return result
	}
	if v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64 {
		if number := v.Float(); math.IsNaN(number) || math.IsInf(number, 0) {
			return 0.0
		}
	}
	return value
}

// sanitizeFloat64 将非有限float64规整为零
// 入参: v 原始浮点值
// 返回: float64 有限浮点值
func sanitizeFloat64(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// fillNativeStructFallback 按先匿名嵌入后外层显式字段的顺序还原结构体字节与规整浮点字段
// 入参: v 结构体或其指针反射值, fields JSON解码后的字段映射
func fillNativeStructFallback(v reflect.Value, fields map[string]any) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.Anonymous {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "" {
			continue
		}
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct || (fv.Kind() == reflect.Pointer && fv.Type().Elem().Kind() == reflect.Struct) {
			fillNativeStructFallback(fv, fields)
		}
	}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" || (field.Anonymous && name == "") {
			continue
		}
		if strings.Contains(options, "string") {
			continue
		}
		if name == "" {
			name = field.Name
		}
		if _, exists := fields[name]; exists {
			fields[name] = nativePlain(v.Field(i).Interface())
		}
	}
}

// nativeStructFields 按类型复用含匿名嵌入展开的结构体字段，自定义编码交给JSON处理
// 入参: value 结构体类型
// 返回: []nativeField 字段列表，nil表示使用标准编码
func nativeStructFields(value reflect.Type) []nativeField {
	if fields, ok := nativeFields.Load(value); ok {
		return fields.([]nativeField)
	}
	fields := buildNativeStructFields(value, make(map[reflect.Type]bool))
	stored, _ := nativeFields.LoadOrStore(value, fields)
	return stored.([]nativeField)
}

// buildNativeStructFields 按encoding/json层级规则展开普通结构体与值类型匿名嵌入结构体
// 入参: value 结构体类型, visiting 当前类型递归路径
// 返回: []nativeField 展开后的字段列表，不可直接展开时返回nil
func buildNativeStructFields(value reflect.Type, visiting map[reflect.Type]bool) []nativeField {
	if visiting[value] || hasCustomMarshaler(value) {
		return nil
	}
	visiting[value] = true
	defer delete(visiting, value)
	type scanType struct {
		typ   reflect.Type
		index []int
	}
	type fieldCandidate struct {
		field     nativeField
		depth     int
		tagged    bool
		ambiguous bool
		order     int
	}
	candidates := make(map[string]*fieldCandidate)
	current := []scanType{{typ: value}}
	seenEmbedded := make(map[reflect.Type]bool)
	seq := 0
	for depth := 0; len(current) > 0; depth++ {
		var next []scanType
		for _, item := range current {
			t := item.typ
			for i := 0; i < t.NumField(); i++ {
				sf := t.Field(i)
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, options, _ := strings.Cut(tag, ",")
				if sf.Anonymous && name == "" {
					if sf.Type.Kind() != reflect.Struct || hasCustomMarshaler(sf.Type) {
						return nil
					}
					if visiting[sf.Type] || seenEmbedded[sf.Type] {
						return nil
					}
					seenEmbedded[sf.Type] = true
					idx := make([]int, len(item.index)+1)
					copy(idx, item.index)
					idx[len(item.index)] = i
					next = append(next, scanType{typ: sf.Type, index: idx})
					continue
				}
				if !sf.IsExported() {
					continue
				}
				tagged := name != ""
				if name == "" {
					name = sf.Name
				}
				if name == "-" || (options != "" && options != "omitempty") || !validNativeFieldName(name) || !nativePlainType(sf.Type, visiting) {
					return nil
				}
				idx := make([]int, len(item.index)+1)
				copy(idx, item.index)
				idx[len(item.index)] = i
				cand := &fieldCandidate{
					field:  nativeField{name: name, index: idx, omitEmpty: options == "omitempty"},
					depth:  depth,
					tagged: tagged,
					order:  seq,
				}
				seq++
				prev, exists := candidates[name]
				if !exists {
					candidates[name] = cand
					continue
				}
				if depth > prev.depth {
					continue
				}
				if tagged && !prev.tagged {
					candidates[name] = cand
					continue
				}
				if !tagged && prev.tagged {
					continue
				}
				prev.ambiguous = true
			}
		}
		current = next
	}
	ordered := make([]*fieldCandidate, 0, len(candidates))
	for _, cand := range candidates {
		if cand.ambiguous {
			continue
		}
		ordered = append(ordered, cand)
	}
	slices.SortFunc(ordered, func(a, b *fieldCandidate) int { return a.order - b.order })
	fields := make([]nativeField, len(ordered))
	for i, cand := range ordered {
		fields[i] = cand.field
	}
	return fields
}

// hasCustomMarshaler 判断类型或其指针类型是否实现自定义JSON或文本编码接口
// 入参: value 目标类型
// 返回: bool 是否含自定义编码器
func hasCustomMarshaler(value reflect.Type) bool {
	return value.Implements(reflect.TypeFor[json.Marshaler]()) || value.Implements(reflect.TypeFor[encoding.TextMarshaler]()) || reflect.PointerTo(value).Implements(reflect.TypeFor[json.Marshaler]()) || reflect.PointerTo(value).Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

// validNativeFieldName 校验结构体展开字段名仅含安全ASCII标识字符
// 入参: name 字段名
// 返回: bool 是否合法
func validNativeFieldName(name string) bool {
	for _, char := range name {
		if char != '_' && char != '-' && (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

// nativePlainType 检查类型是否可直接展开，支持值类型匿名嵌入结构体与字符串键映射
// 入参: value 字段类型, visiting 当前类型路径
// 返回: bool 是否可直接展开
func nativePlainType(value reflect.Type, visiting map[reflect.Type]bool) bool {
	if visiting[value] || hasCustomMarshaler(value) || value == reflect.TypeFor[json.Number]() {
		return false
	}
	switch value.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32, reflect.Float64, reflect.String:
		return true
	case reflect.Pointer, reflect.Array:
		return nativePlainType(value.Elem(), visiting)
	case reflect.Slice:
		if value.Elem().Kind() == reflect.Uint8 {
			return true
		}
		return nativePlainType(value.Elem(), visiting)
	case reflect.Map:
		return value.Key().Kind() == reflect.String && (value.Elem().Kind() == reflect.Interface || nativePlainType(value.Elem(), visiting))
	case reflect.Struct:
		return buildNativeStructFields(value, visiting) != nil
	}
	return false
}

// nativeFailure 零反射转换结构化业务错误
// 入参: err 业务错误
// 返回: map[string]any 错误描述映射
func nativeFailure(err error) map[string]any {
	res := failureResult(err)
	result := map[string]any{"ok": res.OK}
	if res.Code != "" {
		result["code"] = res.Code
	}
	if res.Error != "" {
		result["error"] = res.Error
	}
	if res.Data != nil {
		result["data"] = nativePlain(res.Data)
	}
	if res.MissingGlyphs != nil {
		result["missingGlyphs"] = nativePlain(res.MissingGlyphs)
	}
	if res.ReasonCode != "" {
		result["reasonCode"] = res.ReasonCode
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		result["canceled"] = true
	}
	return result
}

// nativeOutputBase 清理worker输出文件名，冲突后缀由宿主排他创建决定
// 入参: value 文件名参数
// 返回: string 清理后的基础文件名
func nativeOutputBase(value platformValue) string {
	base := "document"
	if value.Type() == platformTypeString {
		base = value.String()
	}
	base = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune("<>:\"/\\|?*", r) {
			return '_'
		}
		return r
	}, base)
	base = strings.TrimRight(base, ". ")
	if base == "" {
		return "document"
	}
	return base
}

// platformValueOf 包装参数
// 入参: v Go值
// 返回: platformValue 包装后的参数值
func platformValueOf(v any) platformValue {
	if p, ok := v.(platformValue); ok {
		return p
	}
	return platformValue{v}
}

// platformNull 返回空参数
// 返回: platformValue 空参数值
func platformNull() platformValue { return platformValue{} }

// platformUndefined 返回未定义参数
// 返回: platformValue 未定义参数值
func platformUndefined() platformValue { return platformValue{platformUndefinedValue} }

// isArrayValue 判断平台参数是否为非字节切片或数组，常用切片走免反射快路
// 入参: v 平台参数值
// 返回: bool 是否为数组或切片
func isArrayValue(v platformValue) bool {
	switch v.value.(type) {
	case nil, platformUndefinedType, []byte:
		return false
	case []any, []string, []int, []float64:
		return true
	}
	kind := reflect.TypeOf(v.value).Kind()
	return kind == reflect.Slice || kind == reflect.Array
}

// platformCopyBytes 复制读取块
// 入参: dst 目标切片, src 原生字节参数
// 返回: int 复制字节数
func platformCopyBytes(dst []byte, src platformValue) int {
	return copy(dst, src.value.([]byte))
}

// platformJSON 编码小参数
// 入参: v 参数值
// 返回: string JSON字符串
func platformJSON(v platformValue) string {
	if v.IsUndefined() {
		return "null"
	}
	data, err := json.Marshal(v.value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// platformParseJSON 解析小参数
// 入参: data JSON字节
// 返回: map[string]any 解析后的键值结构
func platformParseJSON(data []byte) map[string]any {
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		panic(err)
	}
	return v
}

// platformValueFromJSON 将JSON文本反序列化并包装为Native端platformValue供统一批处理引擎消费
// 入参: raw JSON文本
// 返回: platformValue 包装后的参数值, error 解析错误
func platformValueFromJSON(raw string) (platformValue, error) {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return platformNull(), err
	}
	return platformValueOf(v), nil
}

// bytesToJS 保留原生二进制数据
// 入参: data 二进制切片
// 返回: platformValue 包装后的参数值
func bytesToJS(data []byte) platformValue { return platformValueOf(data) }

// successResult 保留二进制返回结构
// 入参: data 业务返回数据
// 返回: platformValue 成功响应结构
func successResult(data any) platformValue {
	return platformValueOf(map[string]any{"ok": true, "data": data})
}

// successPageResult 保留页面渲染与文本提取的原生零拷贝结构，包装二进制字节以兼容平台值断言
// 入参: data 页面结果映射
// 返回: platformValue 成功响应结构
func successPageResult(data map[string]any) platformValue {
	for _, key := range []string{"svg", "text", "annotations"} {
		if raw, ok := data[key].([]byte); ok {
			data[key] = platformValueOf(raw)
		}
	}
	if images, ok := data["images"].([]any); ok {
		for _, item := range images {
			if img, ok := item.(map[string]any); ok {
				if raw, ok := img["bytes"].([]byte); ok {
					img["bytes"] = platformValueOf(raw)
				}
			}
		}
	}
	if fonts, ok := data["fonts"].([]any); ok {
		for _, item := range fonts {
			if font, ok := item.(map[string]any); ok {
				if raw, ok := font["data"].([]byte); ok {
					font["data"] = platformValueOf(raw)
				}
			}
		}
	}
	return successResult(data)
}

// newPlatformCheckpoint 为原生平台包装可取消检查点函数
// 入参: checkpoint 原生检查点回调
// 返回: func() error 检查函数, func() 释放清理回调
func newPlatformCheckpoint(checkpoint platformValue) (func() error, func()) {
	if checkpoint.Type() != platformTypeFunction {
		return nil, nil
	}
	return func() error { return awaitExport(context.Background(), checkpoint) }, nil
}

// awaitExport 执行可取消宿主回调
// 入参: ctx 取消上下文, fn 宿主回调函数, args 回调参数
// 返回: error 回调执行错误
func awaitExport(ctx context.Context, fn platformValue, args ...any) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, err := invokePlatform(fn, args...)
	return err
}

// scrubNativeSecretBytes 清除原始原生调用参数中的口令与私钥字节缓冲
// 入参: value 待清理参数值
func scrubNativeSecretBytes(value any) {
	switch v := value.(type) {
	case []byte:
		clear(v)
	case map[string]any:
		for _, field := range []string{"password", "key", "keyPassword", "outputPassword"} {
			if raw, ok := v[field].([]byte); ok {
				clear(raw)
			}
		}
		if nested, ok := v["credentials"]; ok {
			scrubNativeSecretBytes(nested)
		}
		if nested, ok := v["encryption"]; ok {
			scrubNativeSecretBytes(nested)
		}
	}
}

// scrubNativeCallSecrets 在敏感原生调用结束后清零原始参数承载的明文口令与私钥切片
// 入参: name 命令名, args 原始调用参数列表
func scrubNativeCallSecrets(name string, args []any) {
	switch name {
	case "ofdgoOpen":
		if len(args) > 3 {
			scrubNativeSecretBytes(args[3])
		}
	case "ofdgoOpenSource":
		if len(args) > 2 {
			scrubNativeSecretBytes(args[2])
		}
	case "ofdgoLoadImport", "ofdgoSaveSigned", "ofdgoConvertFile":
		if len(args) > 1 {
			scrubNativeSecretBytes(args[1])
		}
	case "ofdgoImportPagesFromInput", "ofdgoImportDocumentsFromInput":
		if len(args) > 3 {
			scrubNativeSecretBytes(args[3])
		}
	case "ofdgoConvertBatch":
		if len(args) > 1 {
			scrubNativeSecretBytes(args[1])
		}
		if len(args) > 0 {
			if items, ok := args[0].([]any); ok {
				for _, raw := range items {
					if m, ok := raw.(map[string]any); ok {
						scrubNativeSecretBytes(m)
						if opts, exists := m["options"]; exists {
							scrubNativeSecretBytes(opts)
						}
					}
				}
			}
		}
	case "ofdgoToolMerge", "ofdgoToolStitch":
		if len(args) > 1 {
			scrubNativeSecretBytes(args[1])
		}
		if len(args) > 0 {
			if items, ok := args[0].([]any); ok {
				for _, raw := range items {
					if m, ok := raw.(map[string]any); ok {
						scrubNativeSecretBytes(m)
					}
				}
			}
		}
	case "ofdgoToolProbe", "ofdgoToolThumb", "ofdgoToolSplit", "ofdgoToolExtract":
		for i := 1; i < len(args); i++ {
			scrubNativeSecretBytes(args[i])
		}
	case "ofdgoExportDocument", "ofdgoExportPage", "ofdgoSaveDocument", "ofdgoSaveSnapshot":
		for _, arg := range args {
			if m, ok := arg.(map[string]any); ok {
				scrubNativeSecretBytes(m)
			}
		}
	case "ofdgoSetEncryption":
		if len(args) > 0 {
			scrubNativeSecretBytes(args[0])
		}
	}
}

// nativeReplacesDocument 判断操作是否会替换文档会话、修改共享渲染配置或变更打印快照，需要排空后台长任务
// 入参: name 操作名称, args 调用参数
// 返回: bool 是否需要排空后台长任务
func nativeReplacesDocument(name string, args []any) bool {
	if nativeReplacesSource(name, args) {
		return true
	}
	switch name {
	case "ofdgoSelectDocument", "ofdgoSelectVersion", "ofdgoChangeDocument", "ofdgoChangeVersion",
		"ofdgoSetCompatibility", "ofdgoConfigure", "ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoDiscardPrint", "ofdgoVerifySignatures":
		return true
	}
	return false
}

// nativePreservesSessionState 判断完全不修改当前会话字段与共享缓存的辅助操作
// 入参: name 操作名称
// 返回: bool 是否不修改当前会话状态
func nativePreservesSessionState(name string) bool {
	switch name {
	case "ofdgoDiscardSave", "ofdgoDiscardObjects", "ofdgoClearImport", "ofdgoLoadImport",
		"ofdgoSetBatchFonts", "ofdgoCaptureObjects", "ofdgoCaptureStyle",
		"ofdgoExportObjects", "ofdgoSourceContext":
		return true
	}
	return false
}

// nativePreservesSessionReader 判断不改动当前会话阅读器快照的只读或辅助操作，避免冗余递增sourceSyncGen触发worker重绑
// 入参: name 操作名称
// 返回: bool 是否保持当前会话阅读器快照不变
func nativePreservesSessionReader(name string) bool {
	if nativeReadOnly(name) || nativePreservesSessionState(name) {
		return true
	}
	switch name {
	case "ofdgoEditDocument", "ofdgoSetEditing", "ofdgoPrepareSave", "ofdgoSaveDocument", "ofdgoSaveSigned":
		return true
	}
	return false
}

// invokePlatform 调用宿主函数并返回错误
// 入参: fn 宿主函数值, args 调用参数
// 返回: platformValue 回调返回值, error 调用错误
func invokePlatform(fn platformValue, args ...any) (platformValue, error) {
	callback, ok := fn.value.(nativeCallback)
	if !ok || callback == nil {
		return platformNull(), fmt.Errorf("expected native callback")
	}
	result, err := callback(args...)
	if err != nil {
		return platformNull(), err
	}
	return platformValueOf(result), nil
}

// closeSessions 关闭不再复用的只读工作会话，释放阅读器与凭据租约
// 入参: workers 待关闭的工作会话列表
func closeSessions(workers []*session) {
	for _, worker := range workers {
		if worker != nil {
			_ = worker.close()
		}
	}
}

// unwrapRenderPageResult 零深拷贝解包页面渲染或页面文字提取的原生返回映射，direct模式直出[]byte，兼容模式转为string
// 入参: data 业务返回包装值, direct 是否启用零拷贝字节直通
// 返回: map[string]any 解包后的响应映射
func unwrapRenderPageResult(data any, direct bool) map[string]any {
	if p, ok := data.(platformValue); ok {
		data = p.value
	}
	res, ok := data.(map[string]any)
	if !ok {
		return map[string]any{"ok": true, "data": nativePlain(data)}
	}
	page, ok := res["data"].(map[string]any)
	if !ok {
		return res
	}
	for _, key := range []string{"svg", "text", "annotations"} {
		val, exists := page[key]
		if !exists {
			continue
		}
		if wrapped, isWrapped := val.(platformValue); isWrapped {
			val = wrapped.value
		}
		if raw, isBytes := val.([]byte); isBytes {
			if direct {
				page[key] = raw
			} else {
				page[key] = string(raw)
			}
		} else {
			page[key] = val
		}
	}
	if images, ok := page["images"].([]any); ok {
		for _, item := range images {
			if img, ok := item.(map[string]any); ok {
				if wrapped, ok := img["bytes"].(platformValue); ok {
					img["bytes"] = wrapped.value
				}
			}
		}
	}
	if fonts, ok := page["fonts"].([]any); ok {
		for _, item := range fonts {
			if font, ok := item.(map[string]any); ok {
				if wrapped, ok := font["data"].(platformValue); ok {
					font["data"] = wrapped.value
				}
			}
		}
	}
	return res
}

// syncSourceMetaChanged 判断增量同步是否改变了工作会话Reader.doc或注解文件状态
// 入参: doc 当前文档结构, prevAnnots 同步前注解路径, prevAttach 同步前附件路径, prevTags 同步前标引路径, prevOutlines 同步前大纲数, prevActions 同步前动作数, prevTemplates 同步前模板数
// 返回: bool 是否需要递增sourceSyncGen以懒刷新空闲工作会话
func syncSourceMetaChanged(doc *ofdgo.Document, prevAnnots, prevAttach, prevTags string, prevOutlines, prevActions, prevTemplates int) bool {
	if doc == nil {
		return false
	}
	return doc.Annotations != "" || doc.Annotations != prevAnnots ||
		doc.Attachments.Path != prevAttach || doc.CustomTags.Path != prevTags ||
		len(doc.Outlines.OutlineElem) != prevOutlines || len(doc.Actions) != prevActions ||
		len(doc.CommonData.TemplatePage) != prevTemplates
}

// directRenderFailure 将错误包装为强类型页面渲染失败结果
// 入参: err 错误对象
// 返回: DirectRenderPageResult 强类型失败结果
func directRenderFailure(err error) DirectRenderPageResult {
	res := failureResult(err)
	return DirectRenderPageResult{
		OK:         false,
		Error:      res.Error,
		Code:       res.Code,
		ReasonCode: string(res.ReasonCode),
		Canceled:   errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded),
	}
}

// MarshalJSON 直接序列化内部强类型值，遇非有限浮点时自动回退规整副本
// 返回: []byte JSON字节, error 编码错误
func (p PureJSON) MarshalJSON() ([]byte, error) {
	if p.Value == nil {
		return []byte("null"), nil
	}
	data, err := json.Marshal(p.Value)
	if err == nil {
		return data, nil
	}
	return json.Marshal(sanitizeJSONFloats(p.Value))
}

// SetFontDirs 设置原生引擎的系统字体扫描目录并同步到当前会话与编辑器
// 入参: dirs 系统字体目录列表
func (e *NativeEngine) SetFontDirs(dirs ...string) {
	cleaned := make([]string, 0, len(dirs))
	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		cleaned = append(cleaned, dir)
	}
	e.configMu.Lock()
	e.detachedFontDirs = slices.Clone(cleaned)
	initialized := e.initialized
	e.configMu.Unlock()
	if !initialized {
		return
	}
	e.init()
	e.gate <- struct{}{}
	defer func() { <-e.gate }()
	if e.closedFlag.Load() {
		return
	}
	if slices.Equal(e.fontDirs, cleaned) {
		return
	}
	if err := e.enterMutation(context.Background(), true); err != nil {
		return
	}
	defer e.leaveMutation()
	e.clearRenderIdle()
	e.fontDirs = slices.Clone(cleaned)
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		e.currentSession.bumpRenderEpoch()
		e.currentSession.Renderer.SetFontDirs(e.fontDirs...)
		e.currentSession.clearBackendRenderers()
		e.currentSession.editorObjCache = newEditorObjectCache()
		e.currentSession.resetFontInfo()
	}
	if e.currentEditor != nil && e.currentSession != nil {
		e.syncEditorFontFS(e.currentEditor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
	}
	e.syncSessionState()
}

// Call 执行worker输入协议，返回ok/data/error，字节保持[]byte，emit不含请求id
// 入参: ctx 取消上下文, name 原操作名, args worker参数, emit 同步进度通知
// 返回: map[string]any 操作结果，宿主负责将二进制转换为资源句柄
// nativeFile只接受授权标识，size以Resolve结果为准，不接受路径字符串或nativeData输出标识
// 输出目标为nil时导出返回data.blob，批量返回data.files中的name、mime及file字节
// 批量输出到非nil目标时必须同时提供ReserveOutput和CleanupOutput，避免误清理既有文件
// 取消为协作式检查，不能抢占宿主阻塞的ReadAt、字体读取或加密库内部计算
func (e *NativeEngine) Call(ctx context.Context, name string, args []any, emit func(any)) map[string]any {
	return e.call(ctx, name, args, emit, false)
}

// CallDirect 执行业务命令并对不含二进制字节的强类型结果以PureJSON直通返回，消除热路径反射装箱
// 入参: ctx 调用上下文, name 命令名, args 参数列表, emit 进度事件回调
// 返回: map[string]any 命令执行结果
func (e *NativeEngine) CallDirect(ctx context.Context, name string, args []any, emit func(any)) map[string]any {
	return e.call(ctx, name, args, emit, true)
}

// RenderPageDirect 以强类型零装箱方式在并发渲染池中直接渲染页面，跳过中间map[string]any装箱与反射解包
// 入参: ctx 调用上下文, args 渲染参数列表, emit 进度事件回调
// 返回: DirectRenderPageResult 强类型页面渲染结果
func (e *NativeEngine) RenderPageDirect(ctx context.Context, args []any, emit func(any)) DirectRenderPageResult {
	e.init()
	if ctx == nil {
		ctx = context.Background()
	}
	return e.runConcurrentRenderDirect(ctx, args, emit)
}

// ShrinkSession 在非阻塞获取引擎门控与写锁且确认无活跃前台渲染和后台任务时释放空闲工作会话并收敛主会话缓存水位，不丢失编辑态
// 入参: ctx 取消上下文
// 返回: int 已释放的空闲工作会话数, error 关闭或取消错误
func (e *NativeEngine) ShrinkSession(ctx context.Context) (int, error) {
	e.init()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if e.closedFlag.Load() {
		return 0, fmt.Errorf("native engine is closed")
	}
	select {
	case e.gate <- struct{}{}:
		defer func() { <-e.gate }()
	default:
		return 0, nil
	}
	if e.closedFlag.Load() {
		return 0, fmt.Errorf("native engine is closed")
	}
	if !e.stateMu.TryLock() {
		return 0, nil
	}
	e.renderMu.Lock()
	if e.renderCount != 0 || e.bgCount != 0 || e.mutating {
		e.renderMu.Unlock()
		e.stateMu.Unlock()
		return 0, nil
	}
	idle := e.renderIdle
	e.renderIdle = nil
	sess := e.activeSession
	if sess != nil && e.currentSession != sess {
		sess = nil
	}
	e.renderMu.Unlock()
	if sess != nil {
		sess.shrinkCaches()
		sess.clearBackendRenderers()
	}
	e.stateMu.Unlock()
	released := len(idle)
	closeSessions(idle)
	return released, nil
}

// call 执行业务命令并按direct开关选择强类型PureJSON直通或兼容map/slice展开
// 入参: ctx 调用上下文, name 命令名, args 参数列表, emit 进度事件回调, direct 是否启用零反射直通
// 返回: map[string]any 命令执行结果
func (e *NativeEngine) call(ctx context.Context, name string, args []any, emit func(any), direct bool) (result map[string]any) {
	defer scrubNativeCallSecrets(name, args)
	e.init()
	if ctx == nil {
		ctx = context.Background()
	}
	if name == "ofdgoShrinkSession" {
		released, err := e.ShrinkSession(ctx)
		if err != nil {
			return nativeFailure(err)
		}
		return map[string]any{"ok": true, "data": map[string]any{"shrunk": true, "releasedIdle": released}}
	}
	if name == "ofdgoParsePageRange" {
		if err := ctx.Err(); err != nil {
			return nativeFailure(err)
		}
		if e.closedFlag.Load() {
			return nativeFailure(fmt.Errorf("native engine is closed"))
		}
		count := e.pageCount.Load()
		if count < 0 {
			return nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if len(args) == 0 {
			return nativeFailure(fmt.Errorf("missing page range"))
		}
		pages, err := ofdgo.ParsePageRange(platformValueOf(args[0]).String(), int(count))
		if err != nil {
			return nativeFailure(err)
		}
		return map[string]any{"ok": true, "data": nativeEncodeValue(pages, direct)}
	}
	if name == "ofdgoSVGFontData" {
		if err := ctx.Err(); err != nil {
			return nativeFailure(err)
		}
		if e.closedFlag.Load() {
			return nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if len(args) == 0 {
			return nativeFailure(fmt.Errorf("missing font name"))
		}
		fontName := platformValueOf(args[0]).String()
		e.renderMu.Lock()
		sess := e.activeSession
		e.renderMu.Unlock()
		var data []byte
		var err error
		if sess == nil {
			err = fmt.Errorf("ofd document is not opened")
		} else {
			data, err = sess.svgFontData(fontName)
		}
		if err != nil {
			return nativeFailure(err)
		}
		return map[string]any{"ok": true, "data": map[string]any{"bytes": data}}
	}
	if name == "ofdgoCheckDocument" {
		if err := ctx.Err(); err != nil {
			return nativeFailure(err)
		}
		if e.closedFlag.Load() {
			return nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if len(args) != 1 {
			return nativeFailure(fmt.Errorf("missing operation name"))
		}
		if err := e.acquireStateRLock(ctx); err != nil {
			return nativeFailure(err)
		}
		hasSource := e.source != nil
		e.stateMu.RUnlock()
		if !hasSource {
			return map[string]any{"ok": true, "data": nil}
		}
		probe := &businessEngine{source: &pendingSource{}}
		if err := probe.checkDocument(platformValueOf(args[0]).String()); err != nil {
			return nativeFailure(err)
		}
		return map[string]any{"ok": true, "data": nil}
	}
	if nativeDetachedCall(name) {
		return e.runDetachedCall(ctx, name, args, emit, direct)
	}
	if name == "ofdgoSaveSnapshot" {
		return e.runSaveSnapshot(ctx, args, emit, direct)
	}
	if name == "ofdgoRenderPage" {
		return e.runConcurrentRender(ctx, args, emit, direct)
	}
	if name == "ofdgoPageText" {
		return e.runConcurrentPageText(ctx, args, emit, direct)
	}
	if name == "ofdgoDocumentInfo" {
		return e.runDocumentInfo(ctx, args, direct)
	}
	if name == "ofdgoLoadSource" {
		return e.runLoadSource(ctx, emit, direct)
	}
	if name == "ofdgoMatchFontFiles" {
		if handled, out := e.tryDispatchMatchFontFiles(ctx, args, direct); handled {
			return out
		}
	}
	if nativeConcurrentPrint(name) {
		return e.dispatchConcurrentPrint(ctx, name, args, emit, direct)
	}
	if nativeConcurrentExport(name) {
		if handled, out := e.tryDispatchConcurrentExport(ctx, name, args, emit, direct); handled {
			return out
		}
	}
	if handled, out := e.tryDispatchConcurrentRead(ctx, name, args, emit, direct); handled {
		return out
	}
	if nativeConcurrentEditorQuery(name) {
		if handled, out := e.tryDispatchConcurrentEditorQuery(ctx, name, args, direct); handled {
			return out
		}
	}
	if nativeSourceProgressiveText(name) {
		if handled, out := e.tryDispatchProgressiveSourceText(ctx, name, args, emit, direct); handled {
			return out
		}
	}
	select {
	case e.gate <- struct{}{}:
	case <-ctx.Done():
		return nativeFailure(ctx.Err())
	}
	locked := true
	mutating := false
	defer func() {
		if mutating {
			e.syncSessionState()
			e.leaveMutation()
		} else if locked {
			e.syncSessionState()
		}
		if locked {
			<-e.gate
		}
	}()
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	if e.closedFlag.Load() {
		return nativeFailure(fmt.Errorf("native engine is closed"))
	}
	var lockedSource *pendingSource
	if e.source != nil {
		if nativeReplacesSource(name, args) {
			old := e.source
			e.stateMu.Lock()
			e.source = nil
			e.stateMu.Unlock()
			old.markClosed()
			<-e.gate
			locked = false
			closeDetachedSource(old)
			select {
			case e.gate <- struct{}{}:
				locked = true
			case <-ctx.Done():
				return nativeFailure(ctx.Err())
			}
			if err := ctx.Err(); err != nil {
				return nativeFailure(err)
			}
			if e.closedFlag.Load() {
				return nativeFailure(fmt.Errorf("native engine is closed"))
			}
		} else {
			var lockErr error
			lockedSource, locked, lockErr = e.acquireSourceGate(ctx, locked)
			if lockErr != nil {
				return nativeFailure(lockErr)
			}
			if lockedSource != nil {
				defer lockedSource.unlock()
			}
		}
	}
	if nativeReadOnly(name) && e.source == nil {
		return e.runSerialReadOnly(ctx, name, args, emit, direct)
	}
	replacesDoc := nativeReplacesDocument(name, args)
	if err := e.enterMutation(ctx, replacesDoc || !nativePreservesSessionState(name)); err != nil {
		return nativeFailure(err)
	}
	mutating = true
	prevSession := e.currentSession
	var prevSyncGen uint64
	var prevRevision uint64
	var prevRenderEpoch uint64
	if prevSession != nil {
		prevSyncGen = prevSession.sourceSyncGen.Load()
		prevRevision = prevSession.revision
		prevRenderEpoch = prevSession.renderEpoch
	}
	e.keepRenderIdle = !replacesDoc
	defer func() {
		keep := e.keepRenderIdle && e.currentSession != nil && e.currentSession == prevSession
		e.keepRenderIdle = false
		if !keep {
			e.clearRenderIdle()
			return
		}
		if !nativePreservesSessionReader(name) && e.currentSession.sourceSyncGen.Load() == prevSyncGen {
			if e.currentSession.revision != prevRevision || e.currentSession.renderEpoch != prevRenderEpoch || (result != nil && result["ok"] == true) {
				e.currentSession.sourceSyncGen.Add(1)
			}
		}
		e.renderMu.Lock()
		for _, worker := range e.renderIdle {
			if worker != nil && worker.source == e.currentSession {
				worker.editing = e.currentSession.editing
				worker.editor = e.currentSession.editor
				worker.revision = e.currentSession.revision
				worker.renderEpoch = e.currentSession.renderEpoch
			}
		}
		e.renderMu.Unlock()
	}()
	e.imageURLPrefix = e.ImageURLPrefix
	e.knownResource = e.KnownResource
	e.readOnlyResources = e.ReadOnlyResources
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.ctx = ctx
	e.ctxMu.Unlock()
	if e.currentSession != nil {
		e.currentSession.ctx = ctx
	}
	defer func() {
		if e.currentSession != nil {
			e.currentSession.ctx = nil
		}
		e.ctxMu.Lock()
		e.ctx = nil
		e.ctxMu.Unlock()
		stopTrack()
		if failure := recover(); failure != nil {
			if err, ok := failure.(error); ok {
				result = nativeFailure(err)
			} else {
				result = nativeFailure(fmt.Errorf("%v", failure))
			}
		}
	}()
	fn := e.businessCommands()[name]
	if fn == nil {
		return nativeFailure(fmt.Errorf("unknown operation: %s", name))
	}
	if err := e.checkDocument(name); err != nil {
		return nativeFailure(err)
	}
	call := &nativeCall{engine: e, ctx: ctx, emit: emit}
	if e.source != nil {
		e.source.progress = platformValueOf(call.progress("conversion", "", true))
		e.source.font = platformValueOf(nativeCallback(call.font))
		e.sourceFont = e.source.font
	} else if name == "ofdgoSaveDocument" && e.currentSession != nil && e.currentSession.sourceInput != nil {
		e.sourceFont = platformValueOf(nativeCallback(call.font))
	}
	defer func() {
		if err := call.abort(); err != nil {
			if result == nil || result["ok"] == true {
				result = nativeFailure(err)
			} else {
				result["error"] = fmt.Sprintf("%v; cleanup: %v", result["error"], err)
			}
		}
	}()
	prepared, err := call.prepare(name, append([]any(nil), args...))
	if err != nil {
		return nativeFailure(err)
	}
	values := make([]platformValue, len(prepared))
	for i, arg := range prepared {
		values[i] = platformValueOf(arg)
	}
	cancelSource, err := e.prepareSource(name, values)
	if err != nil {
		return nativeFailure(err)
	}
	if cancelSource != nil {
		defer cancelSource()
	}
	data, err := e.safeCall(fn, values)
	if err != nil {
		return nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	result = nativeWrapResult(data, direct && !call.exporting && !call.batch)
	if err := call.finish(name, result); err != nil {
		return nativeFailure(err)
	}
	return result
}

// Close 释放会话，不关闭宿主持有的ReaderAt资源
// 返回: error 关闭错误
func (e *NativeEngine) Close() error {
	e.init()
	e.gate <- struct{}{}
	e.configMu.Lock()
	e.closedFlag.Store(true)
	e.configMu.Unlock()
	e.pageCount.Store(-1)
	e.stateMu.Lock()
	oldSource := e.source
	e.source = nil
	e.stateMu.Unlock()
	if oldSource != nil {
		oldSource.markClosed()
	}
	<-e.gate
	if oldSource != nil {
		closeDetachedSource(oldSource)
	}
	e.gate <- struct{}{}
	defer func() { <-e.gate }()
	_ = e.enterMutation(context.Background(), true)
	defer e.leaveMutation()
	e.clearSource()
	_, _ = e.discardPrint(nil)
	e.clearRenderIdle()
	e.closeSaveSnapshot()
	e.saves.Wait()
	e.releaseBatchFonts()
	e.clearPortableObjects()
	err := e.closeCurrentEditor()
	e.renderMu.Lock()
	e.activeSession = nil
	e.renderMu.Unlock()
	if e.currentSession != nil {
		err = errors.Join(err, e.currentSession.close())
	}
	if e.pendingImport != nil {
		err = errors.Join(err, e.pendingImport.Close())
	}
	e.currentSession, e.pendingImport, e.copiedObjects, e.copiedStyle = nil, nil, nil, nil
	return err
}

// init 初始化原生引擎的并发调度器、输入解析与字体回调，避免多入口初始化分歧
func (e *NativeEngine) init() {
	e.once.Do(func() {
		e.gate = make(chan struct{}, 1)
		e.pageCount.Store(-1)
		e.renderSlots = newRenderLimiter(e.renderParallelism())
		e.renderBudget = newRenderMemoryBudget(renderBudgetDefault)
		e.pageTextSlots = make(chan struct{}, e.renderParallelism())
		e.renderContexts = make(map[uint64]context.Context)
		e.renderCtxStops = make(map[uint64]func())
		e.saveContexts = make(map[uint64]context.Context)
		e.resolveInput = func(ctx context.Context, value any) (io.ReaderAt, int64, error) {
			return e.resolveNativeInput(ctx, value, false)
		}
		e.loadFont = func(name string) ([]byte, error) {
			if err := e.readerContextErr(); err != nil {
				return nil, err
			}
			if e.LoadFont == nil {
				return nil, fmt.Errorf("native font resolver is not configured")
			}
			return e.LoadFont(e.activeContext(), name)
		}
		e.conversionPool = e.ConversionPool
		e.runtime = e.Runtime
		e.imageURLPrefix = e.ImageURLPrefix
		e.knownResource = e.KnownResource
		e.readOnlyResources = e.ReadOnlyResources
		e.editorLock = &e.editorReadMu
		e.forkLock = &e.forkMu
		e.configMu.Lock()
		e.fontDirs = slices.Clone(e.detachedFontDirs)
		e.initialized = true
		e.configMu.Unlock()
	})
}

// trackActiveContext 登记可取消活跃上下文，仅在真正取消时递增无锁慢路计数器
// 入参: ctx 活跃上下文
// 返回: func() 幂等清理回调
func (e *NativeEngine) trackActiveContext(ctx context.Context) func() {
	if ctx == nil || ctx.Done() == nil {
		return func() {}
	}
	var state atomic.Int32
	stop := context.AfterFunc(ctx, func() {
		if state.CompareAndSwap(0, 1) {
			e.canceledCount.Add(1)
		}
	})
	return func() {
		if stop() {
			return
		}
		if state.Swap(2) == 1 {
			e.canceledCount.Add(-1)
		}
	}
}

// acquireStateRLock 获取只读状态锁，若当前正处于短写修改临界区则让出等待并支持上下文取消
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (e *NativeEngine) acquireStateRLock(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.stateMu.RLock()
		if !e.mutating {
			return nil
		}
		done := e.mutatingDone
		e.stateMu.RUnlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// enterMutation 进入排他状态修改临界区，锁外等待长后台任务以消除全局队头阻塞，再排空短前台读
// 入参: ctx 取消上下文, waitBg 是否同时排空后台长只读快照任务
// 返回: error 取消错误
func (e *NativeEngine) enterMutation(ctx context.Context, waitBg bool) error {
	if waitBg {
		if err := e.waitBgTasks(ctx); err != nil {
			return err
		}
	}
	e.stateMu.Lock()
	e.mutating = true
	e.mutatingDone = make(chan struct{})
	e.stateMu.Unlock()
	if err := e.waitRenders(ctx); err != nil {
		e.leaveMutation()
		return err
	}
	if waitBg {
		if err := e.waitBgTasks(ctx); err != nil {
			e.leaveMutation()
			return err
		}
	}
	return nil
}

// leaveMutation 退出排他状态修改临界区并唤醒等待中的并发读任务
func (e *NativeEngine) leaveMutation() {
	e.stateMu.Lock()
	done := e.mutatingDone
	e.mutating = false
	e.mutatingDone = nil
	e.stateMu.Unlock()
	if done != nil {
		close(done)
	}
}

// canConcurrentRead 判断当前请求能否在不排空并行渲染池的情况下并发执行
// 入参: name 操作名称, args 调用参数
// 返回: bool 是否允许直接并发执行
func (e *NativeEngine) canConcurrentRead(name string, args []any) bool {
	if e.currentSession == nil || !nativeConcurrentRead(name, e.currentEditor != nil) {
		return false
	}
	if e.source == nil || nativeSourceConcurrentRead(name) {
		return true
	}
	if name == "ofdgoOpenLinks" && e.currentEditor == nil && !e.source.retry.Load() {
		if len(args) == 0 {
			return e.source.navLoaded.Load()
		}
		if len(args) == 1 && platformValueOf(args[0]).Type() == platformTypeNumber {
			return e.sourcePageSynced(e.source.importer, e.currentSession.Reader, platformValueOf(args[0]).Int())
		}
	}
	return false
}

// waitRenders 等待已开始的前台短只读任务结束，取消等待不修改当前会话
// 入参: ctx 等待上下文
// 返回: error 取消错误
func (e *NativeEngine) waitRenders(ctx context.Context) error {
	e.renderMu.Lock()
	done, count := e.renderDone, e.renderCount
	e.renderMu.Unlock()
	if count == 0 {
		return ctx.Err()
	}
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitBgTasks 等待已开始的后台长导出、打印与文档信息任务结束，支持上下文取消
// 入参: ctx 等待上下文
// 返回: error 取消错误
func (e *NativeEngine) waitBgTasks(ctx context.Context) error {
	e.renderMu.Lock()
	done, count := e.bgDone, e.bgCount
	e.renderMu.Unlock()
	if count == 0 {
		return ctx.Err()
	}
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// beginReadTask 登记前台并发只读或渲染任务并绑定取消上下文，调用时持有状态读锁
// 入参: ctx 任务取消上下文
// 返回: uint64 任务编号
func (e *NativeEngine) beginReadTask(ctx context.Context) uint64 {
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.renderSeq++
	id := e.renderSeq
	e.renderContexts[id] = ctx
	e.renderCtxStops[id] = stopTrack
	e.ctxMu.Unlock()
	e.renderMu.Lock()
	if e.renderCount == 0 {
		e.renderDone = make(chan struct{})
	}
	e.renderCount++
	e.renderMu.Unlock()
	return id
}

// beginBgTask 登记独立快照长只读任务并递增目标会话生命周期引用，会话已退役时拒绝登记
// 入参: ctx 任务取消上下文, target 关联主会话，可为nil
// 返回: uint64 任务编号, error 会话退役错误
func (e *NativeEngine) beginBgTask(ctx context.Context, target *session) (uint64, error) {
	if target != nil && !target.retain() {
		return 0, fmt.Errorf("ofd document is not opened")
	}
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.renderSeq++
	id := e.renderSeq
	e.renderContexts[id] = ctx
	e.renderCtxStops[id] = stopTrack
	e.ctxMu.Unlock()
	e.renderMu.Lock()
	if e.bgCount == 0 {
		e.bgDone = make(chan struct{})
	}
	e.bgCount++
	e.renderMu.Unlock()
	return id, nil
}

// clearRenderIdle 清空并关闭全部空闲只读工作会话
func (e *NativeEngine) clearRenderIdle() {
	e.renderMu.Lock()
	idle := e.renderIdle
	e.renderIdle = nil
	e.renderMu.Unlock()
	closeSessions(idle)
}

// renderIdleLimit 返回空闲只读工作会话池的最大保留数量
// 返回: int 最大空闲会话数量
func (e *NativeEngine) renderIdleLimit() int {
	return max(4, e.renderParallelism()*2)
}

// mergeWorkerSVGFonts 在renderMu锁外将工作会话字体缓存合并至主会话，避免锁内嵌套获取svgFontMu
// 入参: mainSession 关联主会话, worker 待归还工作会话, retain 是否允许归还复用
func (e *NativeEngine) mergeWorkerSVGFonts(mainSession, worker *session, retain bool) {
	if !retain || mainSession == nil || worker == nil || worker.source != mainSession {
		return
	}
	if fonts := worker.takeSVGFonts(); len(fonts) > 0 {
		mainSession.retainSVGFonts(fonts)
	}
}

// returnIdleWorkerLocked 在持有renderMu状态下按容量上限归还或淘汰工作会话
// 入参: mainSession 关联主会话, worker 待归还工作会话, retain 是否允许归还复用
// 返回: *session 需在锁外关闭释放的工作会话，保留复用时返回nil
func (e *NativeEngine) returnIdleWorkerLocked(mainSession, worker *session, retain bool) *session {
	if worker == nil {
		return nil
	}
	if retain && mainSession != nil && e.activeSession == mainSession && worker.source == mainSession && len(e.renderIdle) < e.renderIdleLimit() {
		e.renderIdle = append(e.renderIdle, worker)
		return nil
	}
	return worker
}

// endReadTask 注销前台并发只读或渲染任务，并按条件归还空闲只读会话
// 入参: id 任务编号, mainSession 关联主会话, worker 只读工作会话, retain 是否归还到空闲池
func (e *NativeEngine) endReadTask(id uint64, mainSession, worker *session, retain bool) {
	if worker != nil {
		worker.ctx = nil
	}
	e.ctxMu.Lock()
	delete(e.renderContexts, id)
	stopTrack := e.renderCtxStops[id]
	delete(e.renderCtxStops, id)
	e.ctxMu.Unlock()
	if stopTrack != nil {
		stopTrack()
	}
	e.mergeWorkerSVGFonts(mainSession, worker, retain)
	e.renderMu.Lock()
	discard := e.returnIdleWorkerLocked(mainSession, worker, retain)
	e.renderCount--
	if e.renderCount == 0 {
		close(e.renderDone)
	}
	e.renderMu.Unlock()
	if discard != nil {
		_ = discard.close()
	}
}

// endBgTask 注销后台独立快照只读任务，归还空闲工作会话并释放主会话引用计数
// 入参: id 任务编号, mainSession 关联主会话, worker 只读工作会话, retain 是否归还到空闲池, retainedRef 是否持有主会话引用
func (e *NativeEngine) endBgTask(id uint64, mainSession, worker *session, retain, retainedRef bool) {
	if worker != nil {
		worker.ctx = nil
	}
	e.ctxMu.Lock()
	delete(e.renderContexts, id)
	stopTrack := e.renderCtxStops[id]
	delete(e.renderCtxStops, id)
	e.ctxMu.Unlock()
	if stopTrack != nil {
		stopTrack()
	}
	e.mergeWorkerSVGFonts(mainSession, worker, retain)
	e.renderMu.Lock()
	discard := e.returnIdleWorkerLocked(mainSession, worker, retain)
	e.bgCount--
	if e.bgCount == 0 {
		close(e.bgDone)
	}
	e.renderMu.Unlock()
	if discard != nil {
		_ = discard.close()
	}
	if retainedRef && mainSession != nil {
		_ = mainSession.release()
	}
}

// renderParallelism 返回首次调用时采用的页面并行数，至少保留两个槽位
// 返回: int 同时运行的页面任务数
func (e *NativeEngine) renderParallelism() int {
	if e.RenderParallelism > 0 {
		return max(2, e.RenderParallelism)
	}
	return max(2, runtime.GOMAXPROCS(0))
}

// popIdleWorker 从空闲池弹出属于指定主会话的可复用工作会话，关闭其他过期工作会话
// 入参: source 目标主会话
// 返回: *session 弹出的工作会话，无可用时返回nil
func (e *NativeEngine) popIdleWorker(source *session) *session {
	var stale []*session
	var reused *session
	e.renderMu.Lock()
	for count := len(e.renderIdle); count > 0; count = len(e.renderIdle) {
		worker := e.renderIdle[count-1]
		e.renderIdle[count-1] = nil
		e.renderIdle = e.renderIdle[:count-1]
		if worker.source != source {
			stale = append(stale, worker)
			continue
		}
		reused = worker
		break
	}
	e.renderMu.Unlock()
	closeSessions(stale)
	return reused
}

// prepareWorker 在全局门控之外复用或派生独立只读工作会话，仅在Fork瞬间短持forkMu保证串行安全
// 入参: ctx 独立任务上下文, source 主会话, reused 预先弹出的空闲工作会话, syncGen 当前同步代数
// 返回: *session 就绪工作会话, error 派生或重绑错误
func (e *NativeEngine) prepareWorker(ctx context.Context, source, reused *session, syncGen uint64) (*session, error) {
	if reused != nil {
		needSync := reused.sourceSyncGen.Load() != syncGen
		var reader *ofdgo.Reader
		var sourceDoc *ofdgo.Document
		var sourcePageMetaMu *sync.RWMutex
		var sourceBoxCache []pageBoxInfo
		var sourceOpenActionCache []int8
		var sourcePageCache *sharedPageCache
		var sourceTextCache *ofdgo.PageTextCache
		var sourceEditorObjCache *editorObjectCache
		var err error
		e.forkMu.Lock()
		if needSync {
			reader, err = source.Reader.Fork(ctx)
			sourceDoc = source.doc
			sourcePageMetaMu = source.pageMetaMu
			sourceBoxCache = source.boxCache
			sourceOpenActionCache = source.openActionCache
			sourcePageCache = source.pageCache
			sourceTextCache = source.textCache
			sourceEditorObjCache = source.editorObjCache
		}
		sourceEditing := source.editing
		sourceEditor := source.editor
		sourceFontFS := source.fontFS
		sourceSourceFontFS := source.sourceFontFS
		sourceFontGen := source.fontGen
		sourceRevision := source.revision
		sourceRenderEpoch := source.renderEpoch
		e.forkMu.Unlock()
		if needSync {
			if err != nil {
				_ = reused.close()
				return nil, err
			}
			doc := sourceDoc
			if doc == nil {
				doc, err = reader.DocStructureContext(ctx)
				if err != nil {
					_ = reader.Close()
					_ = reused.close()
					return nil, err
				}
			}
			oldReader := reused.Reader
			reused.Reader = reader
			reused.Renderer.RebindReaderIncremental(reader)
			reused.clearBackendRenderers()
			if oldReader != nil && oldReader != reader {
				_ = oldReader.Close()
			}
			reused.doc = doc
			if sourcePageMetaMu != nil && len(sourceBoxCache) == len(doc.Pages.Page) && len(sourceOpenActionCache) == len(doc.Pages.Page) {
				reused.pageMetaMu = sourcePageMetaMu
				reused.boxCache = sourceBoxCache
				reused.openActionCache = sourceOpenActionCache
			} else {
				reused.pageMetaMu = &sync.RWMutex{}
				reused.boxCache = make([]pageBoxInfo, len(doc.Pages.Page))
				reused.openActionCache = make([]int8, len(doc.Pages.Page))
			}
			if sourcePageCache != nil {
				reused.pageCache = sourcePageCache
			}
			if sourceTextCache != nil {
				reused.textCache = sourceTextCache
			}
			if sourceEditorObjCache != nil {
				reused.editorObjCache = sourceEditorObjCache
			}
			reused.openTemplatesLoaded = false
			reused.openTemplates = nil
			reused.sourceSyncGen.Store(syncGen)
		}
		reused.editing = sourceEditing
		reused.editor = sourceEditor
		if reused.fontFS != sourceFontFS || reused.sourceFontFS != sourceSourceFontFS || reused.fontGen != sourceFontGen {
			reused.fontFS = sourceFontFS
			reused.sourceFontFS = sourceSourceFontFS
			reused.fontGen = sourceFontGen
			reused.Renderer.SetFontFS(reused.fontSources()...)
			reused.clearBackendRenderers()
			reused.clearSVGFonts()
		}
		reused.revision = sourceRevision
		reused.renderEpoch = sourceRenderEpoch
		reused.imageURLPrefix = e.ImageURLPrefix
		reused.knownResource = e.KnownResource
		reused.readOnlyResources = e.ReadOnlyResources
		reused.ctx = ctx
		return reused, nil
	}
	e.forkMu.Lock()
	worker, err := e.newReadWorker(ctx, source)
	e.forkMu.Unlock()
	return worker, err
}

// newReadWorker 从主会话派生独立只读工作会话，跨worker共享只读页面、尺寸、打开动作与文字缓存
// 入参: ctx 任务上下文, source 主会话
// 返回: *session 独立工作会话, error 派生错误
func (e *NativeEngine) newReadWorker(ctx context.Context, source *session) (*session, error) {
	renderer, err := source.Renderer.Fork(ctx)
	if err != nil {
		return nil, err
	}
	reader := renderer.Reader()
	doc := source.doc
	if doc == nil {
		doc, err = reader.DocStructureContext(ctx)
		if err != nil {
			_ = reader.Close()
			return nil, err
		}
	}
	textCache := source.textCache
	if textCache == nil {
		textCache = ofdgo.NewPageTextCache(sessionTextCacheBytes)
	}
	pageCache := source.pageCache
	if pageCache == nil {
		pageCache = newSharedPageCache(sessionPageCacheBytes)
	}
	metaMu := source.pageMetaMu
	boxCache := source.boxCache
	openActionCache := source.openActionCache
	if metaMu == nil || len(boxCache) != len(doc.Pages.Page) || len(openActionCache) != len(doc.Pages.Page) {
		metaMu = &sync.RWMutex{}
		boxCache = make([]pageBoxInfo, len(doc.Pages.Page))
		openActionCache = make([]int8, len(doc.Pages.Page))
	}
	worker := &session{
		Reader:            reader,
		Renderer:          renderer,
		ctx:               ctx,
		source:            source,
		doc:               doc,
		fontFS:            source.fontFS,
		sourceFontFS:      source.sourceFontFS,
		fontGen:           source.fontGen,
		backend:           source.backend,
		pageCache:         pageCache,
		pageMetaMu:        metaMu,
		boxCache:          boxCache,
		openActionCache:   openActionCache,
		textCache:         textCache,
		svgFonts:          make(map[string][]byte),
		fontAnnotations:   renderer.RenderAnnotations(),
		editing:           source.editing,
		editor:            source.editor,
		revision:          source.revision,
		renderEpoch:       source.renderEpoch,
		imageURLPrefix:    e.ImageURLPrefix,
		knownResource:     e.KnownResource,
		readOnlyResources: e.ReadOnlyResources,
		editorObjCache:    source.editorObjCache,
	}
	worker.sourceSyncGen.Store(source.sourceSyncGen.Load())
	return worker, nil
}

// acquireSourceGate 遵循pending.mu先于e.gate的单向锁序同时获取渐进外部文档锁和引擎门控
// 入参: ctx 取消上下文, locked 当前是否持有门控
// 返回: *pendingSource 已锁定的渐进外部文档状态, bool 返回时是否持有门控, error 取消或关闭错误
func (e *NativeEngine) acquireSourceGate(ctx context.Context, locked bool) (*pendingSource, bool, error) {
	for {
		pending := e.source
		if pending == nil {
			return nil, locked, nil
		}
		if locked {
			<-e.gate
			locked = false
		}
		if err := pending.lock(ctx); err != nil {
			return nil, false, err
		}
		select {
		case e.gate <- struct{}{}:
			locked = true
		case <-ctx.Done():
			pending.unlock()
			return nil, false, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			pending.unlock()
			return nil, locked, err
		}
		if e.closedFlag.Load() {
			pending.unlock()
			return nil, locked, fmt.Errorf("native engine is closed")
		}
		if e.source == pending && !pending.closed.Load() {
			return pending, locked, nil
		}
		pending.unlock()
	}
}

// resetSourceNative 在持有渐进外部文档互斥锁的前提下获取引擎门控并排空并发读者后重建导入器与阅读快照
// 入参: ctx 取消上下文, pending 渐进外部文档状态
// 返回: *session 重建后的当前会话, error 重建或取消错误
func (e *NativeEngine) resetSourceNative(ctx context.Context, pending *pendingSource) (*session, error) {
	gateHeld := false
	mutating := false
	defer func() {
		if mutating {
			e.syncSessionState()
			e.leaveMutation()
		}
		if gateHeld {
			<-e.gate
		}
	}()
	select {
	case e.gate <- struct{}{}:
		gateHeld = true
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if e.closedFlag.Load() || e.source != pending || e.currentSession == nil {
		if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
			return nil, nil
		}
		return nil, context.Canceled
	}
	if err := e.enterMutation(ctx, true); err != nil {
		return nil, err
	}
	mutating = true
	deletePendingImportSignatures(pending.importer)
	if err := pending.importer.Reset(ctx); err != nil {
		return nil, err
	}
	reader, err := pending.importer.Reader(ctx, -1)
	if err != nil {
		return nil, err
	}
	e.currentSession.textCache.Clear()
	e.currentSession.clearSVGFonts()
	err = e.replaceSourceReader(reader)
	closeReader := err != nil && (e.currentSession == nil || e.currentSession.Reader != reader)
	var next *session
	var idle []*session
	if err == nil {
		next = e.currentSession
		next.ctx = nil
		pending.page, pending.next = -1, 0
		pending.retry.Store(false)
		pending.navLoaded.Store(false)
		pending.syncGen++
		next.sourceSyncGen.Store(pending.syncGen)
		e.renderMu.Lock()
		idle = e.renderIdle
		e.renderIdle = nil
		e.renderMu.Unlock()
	}
	e.syncSessionState()
	e.leaveMutation()
	mutating = false
	<-e.gate
	gateHeld = false
	closeSessions(idle)
	if closeReader {
		_ = reader.Close()
	}
	return next, err
}

// ensureSourceNavigationNative 在不排空并行渲染池的前提下补齐渐进外部文档的大纲、附件与打开动作
// 入参: ctx 取消上下文, pending 渐进外部文档状态
// 返回: map[string]any 导航与附件摘要, bool 导入是否已完成并切换为完整会话, error 补齐或取消错误
func (e *NativeEngine) ensureSourceNavigationNative(ctx context.Context, pending *pendingSource) (map[string]any, bool, error) {
	pending.beginForeground()
	defer pending.endForeground()
	if err := pending.lock(ctx); err != nil {
		return nil, false, err
	}
	defer pending.unlock()
	if pending.finished.Load() {
		return nil, true, nil
	}
	if pending.closed.Load() {
		return nil, false, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.sourceCtx = ctx
	e.ctxMu.Unlock()
	defer func() {
		e.ctxMu.Lock()
		if e.sourceCtx == ctx {
			e.sourceCtx = nil
		}
		e.ctxMu.Unlock()
		stopTrack()
	}()
	call := &nativeCall{engine: e, ctx: ctx}
	pending.progress = platformValueOf(call.progress("conversion", "", true))
	pending.font = platformValueOf(nativeCallback(call.font))
	cancelSource := e.bindSourceContext(pending, ctx)
	defer cancelSource()
	if pending.retry.Load() {
		next, err := e.resetSourceNative(ctx, pending)
		if err != nil {
			return nil, false, err
		}
		if next == nil {
			return nil, true, nil
		}
	}
	needSync := !pending.navLoaded.Load()
	if needSync {
		if err := pending.importer.EnsureNavigation(ctx); err != nil {
			if pending.importer.NeedsReset() {
				pending.retry.Store(true)
			}
			return nil, false, err
		}
	}
	select {
	case e.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-e.gate }()
	if e.closedFlag.Load() || e.source != pending || e.currentSession == nil {
		if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
			return nil, true, nil
		}
		return nil, false, context.Canceled
	}
	target := e.currentSession
	syncCtx := sourceSyncContext(ctx)
	e.forkMu.Lock()
	if needSync {
		prevAnnots := target.doc.Annotations
		prevAttach := target.doc.Attachments.Path
		prevTags := target.doc.CustomTags.Path
		prevOutlines := len(target.doc.Outlines.OutlineElem)
		prevActions := len(target.doc.Actions)
		prevTemplates := len(target.doc.CommonData.TemplatePage)
		if err := pending.importer.SyncReader(syncCtx, target.Reader, -1); err != nil {
			if pending.importer.NeedsReset() {
				pending.retry.Store(true)
			}
			e.forkMu.Unlock()
			return nil, false, err
		}
		target.Renderer.RebindReaderIncremental(target.Reader)
		target.clearBackendRenderers()
		if nextDoc, docErr := target.Reader.DocStructureContext(syncCtx); docErr == nil && nextDoc != nil {
			target.doc = nextDoc
			if target.sourceFormat == ofdgo.FormatXLSX && len(target.xlsxSheets) > 0 {
				target.xlsxSheets = reconcileXLSXSheetSummaries(target.xlsxSheets, len(nextDoc.Pages.Page), nextDoc.OutlineInfos())
			}
			if syncSourceMetaChanged(nextDoc, prevAnnots, prevAttach, prevTags, prevOutlines, prevActions, prevTemplates) {
				pending.syncGen++
				target.sourceSyncGen.Store(pending.syncGen)
			}
		}
		pending.navLoaded.Store(true)
	}
	outlines := target.doc.OutlineInfos()
	hasOpenAction := target.hasDocumentOpenAction()
	hasInvoiceCandidates := target.Reader.HasInvoiceCandidates()
	importedSigs := slices.Clone(target.importedSignatures)
	var xlsxSheets []xlsxSheetSummary
	if len(target.xlsxSheets) > 0 && !target.editing && target.editor == nil {
		xlsxSheets = slices.Clone(target.xlsxSheets)
	}
	attachments, attachErr, attErr := target.attachmentInfos(syncCtx)
	e.forkMu.Unlock()
	if attErr != nil {
		return nil, false, attErr
	}
	out := map[string]any{
		"detailsPending":        true,
		"outlines":              outlines,
		"hasOpenAction":         hasOpenAction,
		"hasInvoiceCandidates":  hasInvoiceCandidates,
		"attachments":           attachments,
		"signatureCount":        0,
		"signatures":            []signatureInfo{},
		"ofdSignatureProtected": false,
	}
	if attachErr != "" {
		out["attachmentError"] = attachErr
	}
	if len(importedSigs) > 0 {
		out["importedSignatures"] = importedSigs
	}
	if len(xlsxSheets) > 0 {
		out["xlsxSheets"] = xlsxSheets
	}
	return out, false, nil
}

// sourcePageSynced 在forkMu保护下查询渐进页面是否已同步至主阅读器，避免与并发Fork初始化live存储产生竞态
// 入参: importer 渐进导入器, target 目标阅读器, index 零基页码
// 返回: bool 是否已同步
func (e *NativeEngine) sourcePageSynced(importer *ofdgo.Importer, target *ofdgo.Reader, index int) bool {
	if importer == nil || target == nil {
		return false
	}
	e.forkMu.Lock()
	synced := importer.PageSynced(target, index)
	e.forkMu.Unlock()
	return synced
}

// prepareSourcePairSingleflight 以页对(pageIndex/2)合并同页对并发转换与批量同步请求，支持主视口前台抢占与缩略图后台礼让
// 入参: ctx 取消上下文, pending 渐进外部文档状态, target 目标会话, pageIndex 页面索引, emit 进度回调, foreground 是否为主视口高优请求
// 返回: error 转换、同步或取消错误
func (e *NativeEngine) prepareSourcePairSingleflight(ctx context.Context, pending *pendingSource, target *session, pageIndex int, emit func(any), foreground bool) error {
	if pageIndex < 0 {
		return fmt.Errorf("page index %d out of range", pageIndex)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if pending.finished.Load() {
		return nil
	}
	if pending.closed.Load() {
		return context.Canceled
	}
	if foreground {
		pending.beginForeground()
		defer pending.endForeground()
	}
	pairKey := pageIndex / 2
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pending.finished.Load() {
			return nil
		}
		if pending.closed.Load() {
			return context.Canceled
		}
		if !foreground && pending.foregroundWaiters.Load() > 0 {
			if err := pending.waitForeground(ctx); err != nil {
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil
				}
				return err
			}
			continue
		}
		pending.pairMu.Lock()
		if pending.finished.Load() {
			pending.pairMu.Unlock()
			return nil
		}
		if pending.closed.Load() {
			pending.pairMu.Unlock()
			return context.Canceled
		}
		if pending.pairs == nil {
			pending.pairs = make(map[int]*sourcePairFlight)
		}
		flight := pending.pairs[pairKey]
		started := false
		if flight == nil {
			flightCtx, flightCancel := context.WithCancel(context.Background())
			flight = &sourcePairFlight{done: make(chan struct{}), cancel: flightCancel}
			flight.waiters.Store(1)
			if foreground {
				flight.fgWaiters.Store(1)
			}
			pending.pairs[pairKey] = flight
			started = true
			go func(f *sourcePairFlight, fCtx context.Context, pIndex int, fg bool) {
				defer func() {
					if failure := recover(); failure != nil {
						if err, ok := failure.(error); ok {
							f.err = err
						} else {
							f.err = fmt.Errorf("%v", failure)
						}
					}
					pending.pairMu.Lock()
					if pending.pairs[pairKey] == f {
						delete(pending.pairs, pairKey)
					}
					pending.pairMu.Unlock()
					f.cancel()
					close(f.done)
				}()
				f.err = e.prepareSourcePageNative(fCtx, pending, target, pIndex, emit, fg, f)
			}(flight, flightCtx, pageIndex, foreground)
		} else {
			flight.waiters.Add(1)
			if foreground {
				flight.addForegroundLocked()
			}
		}
		pending.pairMu.Unlock()
		select {
		case <-flight.done:
			if foreground {
				flight.fgWaiters.Add(-1)
			}
			flight.waiters.Add(-1)
			if err := ctx.Err(); err != nil {
				return err
			}
			if !e.closedFlag.Load() && pending.finished.Load() {
				return nil
			}
			if flight.err != nil {
				if !started && errors.Is(flight.err, context.Canceled) && !pending.closed.Load() {
					continue
				}
				return flight.err
			}
			if err := e.acquireStateRLock(ctx); err != nil {
				return err
			}
			synced := e.source != pending || e.currentSession == nil || pending.importer == nil || e.sourcePageSynced(pending.importer, e.currentSession.Reader, pageIndex)
			e.stateMu.RUnlock()
			if synced {
				return nil
			}
		case <-ctx.Done():
			if foreground {
				flight.fgWaiters.Add(-1)
			}
			if flight.waiters.Add(-1) == 0 {
				flight.cancel()
			}
			return ctx.Err()
		}
	}
}

// prepareSourcePageNative 在引擎门控外按主视口高优或缩略图礼让模式转换目标页，并单次调用SyncReaderPages原子批量同步
// 入参: ctx 取消上下文, pending 渐进外部文档状态, target 目标会话, pageIndex 页面索引, emit 进度回调, foreground 是否为主视口高优请求, flight 所属单飞任务
// 返回: error 转换、同步或取消错误
func (e *NativeEngine) prepareSourcePageNative(ctx context.Context, pending *pendingSource, target *session, pageIndex int, emit func(any), foreground bool, flight *sourcePairFlight) error {
	if pageIndex < 0 {
		return fmt.Errorf("page index %d out of range", pageIndex)
	}
	isHighPriority := func() bool {
		return foreground || (flight != nil && flight.fgWaiters.Load() > 0)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pending.finished.Load() {
			return nil
		}
		if pending.closed.Load() {
			return context.Canceled
		}
		if !isHighPriority() && pending.foregroundWaiters.Load() > 0 {
			if err := pending.waitForegroundWake(ctx, flight); err != nil {
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil
				}
				return err
			}
			continue
		}
		if err := pending.lock(ctx); err != nil {
			if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			pending.unlock()
			return err
		}
		if pending.finished.Load() {
			pending.unlock()
			return nil
		}
		if pending.closed.Load() {
			pending.unlock()
			return context.Canceled
		}
		if !isHighPriority() && pending.foregroundWaiters.Load() > 0 {
			pending.unlock()
			if err := pending.waitForegroundWake(ctx, flight); err != nil {
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil
				}
				return err
			}
			continue
		}
		runCtx := ctx
		var bgCancel context.CancelFunc
		var bgSeq uint64
		preemptible := !isHighPriority()
		if preemptible {
			runCtx, bgCancel = context.WithCancel(ctx)
			bgSeq = pending.registerBgCancel(bgCancel)
		}
		stopTrack := e.trackActiveContext(runCtx)
		e.ctxMu.Lock()
		e.sourceCtx = runCtx
		e.ctxMu.Unlock()
		call := &nativeCall{engine: e, ctx: runCtx, emit: emit}
		pending.progress = platformValueOf(call.progress("conversion", "", true))
		pending.font = platformValueOf(nativeCallback(call.font))
		cancelSource := e.bindSourceContext(pending, runCtx)
		releaseAttempt := func() {
			cancelSource()
			if preemptible {
				pending.clearBgCancel(bgSeq)
			}
			e.ctxMu.Lock()
			if e.sourceCtx == runCtx {
				e.sourceCtx = nil
			}
			e.ctxMu.Unlock()
			stopTrack()
			if bgCancel != nil {
				bgCancel()
			}
			pending.unlock()
		}
		if pending.retry.Load() {
			next, err := e.resetSourceNative(runCtx, pending)
			if err != nil {
				wasPreempted := preemptible && ctx.Err() == nil && pending.bgPreempted(bgSeq) && !pending.closed.Load() && (runCtx.Err() != nil || errors.Is(err, context.Canceled))
				releaseAttempt()
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil
				}
				if wasPreempted {
					if isHighPriority() {
						continue
					}
					if err := pending.waitForegroundWake(ctx, flight); err != nil {
						if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
							return nil
						}
						return err
					}
					continue
				}
				return err
			}
			if next == nil {
				releaseAttempt()
				return nil
			}
			target = next
		}
		totalPages := pending.importer.PageCount()
		if pageIndex < 0 || pageIndex >= totalPages {
			releaseAttempt()
			return fmt.Errorf("page index %d out of range", pageIndex)
		}
		mate := -1
		if isHighPriority() && totalPages > 1 {
			if pageIndex%2 == 1 {
				mate = pageIndex - 1
			} else if pageIndex+1 < totalPages {
				mate = pageIndex + 1
			}
		}
		needConvert := make([]int, 0, 2)
		if !pending.importer.Ready(pageIndex) {
			needConvert = append(needConvert, pageIndex)
		}
		if mate >= 0 && !pending.importer.Ready(mate) {
			needConvert = append(needConvert, mate)
		}
		if len(needConvert) > 0 {
			var err error
			if len(needConvert) == 1 {
				err = pending.importer.ConvertPage(runCtx, needConvert[0])
			} else {
				err = pending.importer.ConvertPages(runCtx, needConvert)
			}
			if err != nil {
				if pending.importer.NeedsReset() {
					pending.retry.Store(true)
				}
				wasPreempted := preemptible && ctx.Err() == nil && pending.bgPreempted(bgSeq) && !pending.closed.Load() && (runCtx.Err() != nil || errors.Is(err, context.Canceled))
				releaseAttempt()
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil
				}
				if wasPreempted {
					if isHighPriority() {
						continue
					}
					if err := pending.waitForegroundWake(ctx, flight); err != nil {
						if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
							return nil
						}
						return err
					}
					continue
				}
				return err
			}
		}
		batch := make([]int, 0, 6)
		batch = append(batch, pageIndex)
		if mate >= 0 && pending.importer.Ready(mate) {
			batch = append(batch, mate)
		}
		if isHighPriority() {
			winStart := max(0, pageIndex-2)
			winEnd := min(totalPages-1, pageIndex+3)
			for p := winStart; p <= winEnd; p++ {
				if p != pageIndex && p != mate && pending.importer.Ready(p) {
					batch = append(batch, p)
				}
			}
		}
		select {
		case e.gate <- struct{}{}:
		case <-runCtx.Done():
			err := runCtx.Err()
			wasPreempted := preemptible && ctx.Err() == nil && pending.bgPreempted(bgSeq) && !pending.closed.Load()
			releaseAttempt()
			if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
				return nil
			}
			if wasPreempted {
				if isHighPriority() {
					continue
				}
				if err := pending.waitForegroundWake(ctx, flight); err != nil {
					if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
						return nil
					}
					return err
				}
				continue
			}
			return err
		}
		if e.closedFlag.Load() || e.source != pending || e.currentSession == nil {
			<-e.gate
			finished := ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load()
			releaseAttempt()
			if finished {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		target = e.currentSession
		syncCtx := sourceSyncContext(ctx)
		e.forkMu.Lock()
		needSync := make([]int, 0, len(batch))
		for _, p := range batch {
			if !pending.importer.PageSynced(target.Reader, p) {
				needSync = append(needSync, p)
			}
		}
		if len(needSync) == 0 {
			e.forkMu.Unlock()
			<-e.gate
			releaseAttempt()
			return nil
		}
		prevAnnots := target.doc.Annotations
		prevAttach := target.doc.Attachments.Path
		prevTags := target.doc.CustomTags.Path
		prevOutlines := len(target.doc.Outlines.OutlineElem)
		prevActions := len(target.doc.Actions)
		prevTemplates := len(target.doc.CommonData.TemplatePage)
		if err := pending.importer.SyncReaderPages(syncCtx, target.Reader, needSync); err != nil {
			if pending.importer.NeedsReset() {
				pending.retry.Store(true)
			}
			e.forkMu.Unlock()
			<-e.gate
			releaseAttempt()
			if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
				return nil
			}
			return err
		}
		for _, p := range needSync {
			target.invalidatePageCache(p)
		}
		target.Renderer.RebindReaderIncremental(target.Reader)
		target.clearBackendRenderers()
		if isHighPriority() {
			pending.page = pageIndex
		}
		if nextDoc, docErr := target.Reader.DocStructureContext(syncCtx); docErr == nil && nextDoc != nil {
			if syncSourceMetaChanged(nextDoc, prevAnnots, prevAttach, prevTags, prevOutlines, prevActions, prevTemplates) {
				target.doc = nextDoc
				pending.syncGen++
				target.sourceSyncGen.Store(pending.syncGen)
			}
		}
		e.forkMu.Unlock()
		<-e.gate
		releaseAttempt()
		return nil
	}
}

// switchRenderBackend 在写门控与短写屏障保护下切换当前会话及编辑器的渲染后端组合
// 入参: ctx 取消上下文, backend 目标渲染后端名称
// 返回: error 切换或取消错误
func (e *NativeEngine) switchRenderBackend(ctx context.Context, backend string) error {
	select {
	case e.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-e.gate }()
	if e.closedFlag.Load() {
		return fmt.Errorf("native engine is closed")
	}
	if e.currentSession == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	if backend == "" || backend == e.currentSession.backend {
		return nil
	}
	backends, err := ofdgo.NewRenderBackends(backend)
	if err != nil {
		return err
	}
	if err := e.enterMutation(ctx, true); err != nil {
		return err
	}
	defer e.leaveMutation()
	if e.currentSession == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	if !sameRenderBackends(e.currentSession.Renderer.Backends(), backends) {
		e.clearRenderIdle()
		ofdgo.WithRenderBackends(backends)(e.currentSession.Renderer)
		e.currentSession.bumpRenderEpoch()
		e.currentSession.clearBackendRenderers()
		e.currentSession.editorObjCache = newEditorObjectCache()
		if e.currentEditor != nil {
			e.syncEditorBackends(e.currentEditor, backends)
		}
	}
	e.currentSession.backend = backend
	return nil
}

// estimateRenderQuota 按矢量/光栅模式、页面尺寸与DPI动态估算单页渲染工作集配额
// 入参: args 渲染参数, preview 是否为预览缩略图
// 返回: int64 估算工作集字节数
func (e *NativeEngine) estimateRenderQuota(args []any, preview bool) int64 {
	raster := len(args) > 3 && platformValueOf(args[3]).Type() == platformTypeBoolean && platformValueOf(args[3]).Bool()
	if !raster {
		if preview {
			return renderQuotaPreview
		}
		return renderQuotaMain
	}
	dpi := 150.0
	if len(args) > 2 && platformValueOf(args[2]).Type() == platformTypeNumber {
		if v := platformValueOf(args[2]).Float(); v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			dpi = v
		}
	}
	widthMM, heightMM := 210.0, 297.0
	if len(args) > 0 && platformValueOf(args[0]).Type() == platformTypeNumber {
		pageIndex := platformValueOf(args[0]).Int()
		e.renderMu.Lock()
		sess := e.activeSession
		e.renderMu.Unlock()
		if sess != nil {
			if cached := sess.loadBoxCache(pageIndex); cached.valid && cached.box.W > 0 && cached.box.H > 0 {
				widthMM, heightMM = cached.box.W, cached.box.H
			}
		}
	}
	pxW := max(1.0, widthMM/25.4*dpi)
	pxH := max(1.0, heightMM/25.4*dpi)
	estimated := int64(pxW * pxH * 8.0)
	if preview {
		return max(int64(renderQuotaPreview), min(int64(renderQuotaPreviewMax), estimated))
	}
	return max(int64(renderQuotaRasterMin), min(int64(renderQuotaRasterMax), estimated))
}

// editorHasPending 在编辑器只读锁保护下判断编辑器是否仍有待物化导入页面
// 入参: editor 目标编辑器
// 返回: bool 是否仍有待物化导入源
func (e *NativeEngine) editorHasPending(editor *ofdgo.Editor) bool {
	if editor == nil {
		return false
	}
	e.editorReadMu.Lock()
	pending := editor.HasPendingSource()
	e.editorReadMu.Unlock()
	return pending
}

// syncEditorPreviewPage 在已登记前置读任务护栏保护下执行主会话单页增量同步，并保证退出时注销任务
// 入参: ctx 取消上下文, sess 主会话, editor 目标编辑器, pageIndex 零基页面索引, taskID 已登记的只读任务编号
// 返回: error 同步或取消错误
func (e *NativeEngine) syncEditorPreviewPage(ctx context.Context, sess *session, editor *ofdgo.Editor, pageIndex int, taskID uint64) error {
	defer e.endReadTask(taskID, sess, nil, false)
	op := &businessEngine{currentSession: sess, currentEditor: editor, ctx: ctx, editorLock: &e.editorReadMu, forkLock: &e.forkMu}
	return op.ensureEditorPreviewPage(ctx, pageIndex)
}

// ensurePageSyncedBeforeSlotWithPriority 在不占用渲染或文字槽位的前提下按指定优先级完成渐进导入页对转换同步及懒编辑页物化
// 入参: ctx 取消上下文, pageIndex 零基页面索引, emit 进度回调, foreground 是否为主视口高优请求
// 返回: error 转换、同步或取消错误
func (e *NativeEngine) ensurePageSyncedBeforeSlotWithPriority(ctx context.Context, pageIndex int, emit func(any), foreground bool) error {
	for {
		if err := e.acquireStateRLock(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return err
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return fmt.Errorf("native engine is closed")
		}
		if e.currentSession == nil {
			e.stateMu.RUnlock()
			return fmt.Errorf("ofd document is not opened")
		}
		if e.source != nil {
			if pageIndex < 0 || pageIndex >= e.source.importer.PageCount() {
				e.stateMu.RUnlock()
				return fmt.Errorf("page index %d out of range", pageIndex)
			}
			if e.source.retry.Load() || !e.sourcePageSynced(e.source.importer, e.currentSession.Reader, pageIndex) {
				pending := e.source
				targetSession := e.currentSession
				e.stateMu.RUnlock()
				if err := e.prepareSourcePairSingleflight(ctx, pending, targetSession, pageIndex, emit, foreground); err != nil {
					return err
				}
				continue
			}
		} else if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			sess := e.currentSession
			editor := e.currentEditor
			sess.editorSyncedMu.Lock()
			synced := sess.editorSyncedPages != nil && sess.editorSyncedPages[pageIndex]
			sess.editorSyncedMu.Unlock()
			if !synced {
				taskID := e.beginReadTask(ctx)
				e.stateMu.RUnlock()
				if err := e.syncEditorPreviewPage(ctx, sess, editor, pageIndex, taskID); err != nil {
					return err
				}
				return nil
			}
			e.stateMu.RUnlock()
			return nil
		}
		e.stateMu.RUnlock()
		return nil
	}
}

// runConcurrentRenderDirect 在并行渲染池中强类型直通渲染页面，零map[string]any装箱与反射开销
// 入参: ctx 取消上下文, args 调用参数, emit 进度回调
// 返回: DirectRenderPageResult 强类型渲染结果
func (e *NativeEngine) runConcurrentRenderDirect(ctx context.Context, args []any, emit func(any)) (result DirectRenderPageResult) {
	defer func() {
		if failure := recover(); failure != nil {
			if err, ok := failure.(error); ok {
				result = directRenderFailure(err)
			} else {
				result = directRenderFailure(fmt.Errorf("%v", failure))
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return directRenderFailure(err)
	}
	priority, preview := renderPriority(args)
	values := make([]platformValue, len(args))
	for i, arg := range args {
		values[i] = platformValueOf(arg)
	}
	if len(values) == 0 || values[0].Type() != platformTypeNumber {
		return directRenderFailure(fmt.Errorf("missing page index"))
	}
	pageIndex := values[0].Int()
	foreground := !preview
	if err := e.ensurePageSyncedBeforeSlotWithPriority(ctx, pageIndex, emit, foreground); err != nil {
		return directRenderFailure(err)
	}
	var current, reused *session
	var editor *ofdgo.Editor
	var syncGen uint64
	var renderID uint64
	var releaseSlot func()
	var releaseBudget func()
	defer func() {
		if releaseBudget != nil {
			releaseBudget()
		}
		if releaseSlot != nil {
			releaseSlot()
		}
	}()
	for {
		if releaseSlot == nil {
			var err error
			releaseSlot, err = e.renderSlots.acquire(ctx, priority)
			if err != nil {
				return directRenderFailure(err)
			}
		}
		if releaseBudget == nil {
			quota := e.estimateRenderQuota(args, preview)
			var err error
			releaseBudget, err = e.renderBudget.acquire(ctx, priority, quota)
			if err != nil {
				return directRenderFailure(err)
			}
		}
		if err := e.acquireStateRLock(ctx); err != nil {
			return directRenderFailure(err)
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return directRenderFailure(err)
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return directRenderFailure(fmt.Errorf("native engine is closed"))
		}
		if e.currentSession == nil {
			e.stateMu.RUnlock()
			return directRenderFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source != nil {
			if pageIndex < 0 || pageIndex >= e.source.importer.PageCount() {
				e.stateMu.RUnlock()
				return directRenderFailure(fmt.Errorf("page index %d out of range", pageIndex))
			}
			if e.source.retry.Load() || !e.sourcePageSynced(e.source.importer, e.currentSession.Reader, pageIndex) {
				pending := e.source
				targetSession := e.currentSession
				e.stateMu.RUnlock()
				releaseBudget()
				releaseBudget = nil
				releaseSlot()
				releaseSlot = nil
				if err := e.prepareSourcePairSingleflight(ctx, pending, targetSession, pageIndex, emit, foreground); err != nil {
					return directRenderFailure(err)
				}
				continue
			}
		} else if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			sess := e.currentSession
			ed := e.currentEditor
			sess.editorSyncedMu.Lock()
			synced := sess.editorSyncedPages != nil && sess.editorSyncedPages[pageIndex]
			sess.editorSyncedMu.Unlock()
			if !synced {
				syncTaskID := e.beginReadTask(ctx)
				e.stateMu.RUnlock()
				releaseBudget()
				releaseBudget = nil
				releaseSlot()
				releaseSlot = nil
				if err := e.syncEditorPreviewPage(ctx, sess, ed, pageIndex, syncTaskID); err != nil {
					return directRenderFailure(err)
				}
				continue
			}
		}
		if len(values) > 1 && values[1].Type() == platformTypeString {
			if backend := values[1].String(); backend != "" && backend != e.currentSession.backend {
				e.stateMu.RUnlock()
				releaseBudget()
				releaseBudget = nil
				releaseSlot()
				releaseSlot = nil
				if err := e.switchRenderBackend(ctx, backend); err != nil {
					return directRenderFailure(err)
				}
				continue
			}
		}
		current = e.currentSession
		current.restoreCaches()
		editor = e.currentEditor
		syncGen = current.sourceSyncGen.Load()
		reused = e.popIdleWorker(current)
		renderID = e.beginReadTask(ctx)
		e.stateMu.RUnlock()
		break
	}
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		e.endReadTask(renderID, current, worker, retain)
	}()
	active := max(1, int(e.activeRenders.Add(1)))
	defer e.activeRenders.Add(-1)
	procs := max(1, runtime.GOMAXPROCS(0))
	tileWorkers := max(1, procs/active)
	encodeWorkers := max(1, min(4, procs/active))
	renderCtx := ofdgo.WithRenderWorkerQuota(workerCtx, tileWorkers, encodeWorkers)
	var err error
	worker, err = e.prepareWorker(renderCtx, current, reused, syncGen)
	if err != nil {
		return directRenderFailure(err)
	}
	baseBackends := worker.Renderer.Backends()
	if editor != nil && current.editing {
		prepOp := &businessEngine{currentSession: worker, currentEditor: editor, ctx: renderCtx}
		if pageErr := e.prepareRender(prepOp, pageIndex); pageErr != nil {
			return directRenderFailure(pageErr)
		}
	}
	operation := &businessEngine{
		currentSession:    worker,
		ctx:               renderCtx,
		imageURLPrefix:    e.ImageURLPrefix,
		knownResource:     e.KnownResource,
		readOnlyResources: e.ReadOnlyResources,
	}
	typed, err := operation.renderPageTyped(values)
	if err != nil {
		return directRenderFailure(err)
	}
	if len(typed.Fonts) > 0 {
		if len(args) <= 4 {
			for i := range typed.Fonts {
				if len(typed.Fonts[i].Data) == 0 {
					fontData := worker.svgFontLookup(typed.Fonts[i].Name)
					if len(fontData) == 0 && current != nil {
						fontData = current.svgFontLookup(typed.Fonts[i].Name)
					}
					typed.Fonts[i].Data = fontData
				}
				typed.Fonts[i].HasData = true
			}
		} else if current != nil {
			for i := range typed.Fonts {
				if typed.Fonts[i].HasData && len(typed.Fonts[i].Data) == 0 {
					typed.Fonts[i].Data = current.svgFontLookup(typed.Fonts[i].Name)
				}
			}
		}
	}
	if editor != nil && current.editing && !preview {
		skipText := len(values) > 10 && values[10].Type() == platformTypeBoolean && values[10].Bool()
		switch parseRenderObjectsMode(values, skipText) {
		case "none":
			typed.ObjectsDeferred = true
		case "lite":
			objects, objErr := e.renderObjectsLite(operation, editor, pageIndex)
			if objErr != nil {
				return directRenderFailure(objErr)
			}
			typed.Objects = objects
		default:
			objects, textErr := e.renderObjects(operation, editor, pageIndex)
			if textErr != nil {
				return directRenderFailure(textErr)
			}
			typed.Objects = objects
		}
	}
	if err := ctx.Err(); err != nil {
		return directRenderFailure(err)
	}
	retain = sameRenderBackends(worker.Renderer.Backends(), baseBackends)
	return typed
}

// runConcurrentRender 在并行渲染池中无全局写门控阻塞地渲染普通或渐进外部文档页面，未同步页先合并转换再占槽
// 入参: ctx 取消上下文, args 调用参数, emit 进度回调, direct 是否启用零拷贝字节直通
// 返回: map[string]any 渲染结果
func (e *NativeEngine) runConcurrentRender(ctx context.Context, args []any, emit func(any), direct bool) (result map[string]any) {
	typed := e.runConcurrentRenderDirect(ctx, args, emit)
	if !typed.OK {
		out := map[string]any{"ok": false}
		if typed.Code != "" {
			out["code"] = typed.Code
		}
		if typed.Error != "" {
			out["error"] = typed.Error
		}
		if typed.ReasonCode != "" {
			out["reasonCode"] = typed.ReasonCode
		}
		if typed.Canceled {
			out["canceled"] = true
		}
		return out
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
	page := map[string]any{
		"previewOnly": typed.PreviewOnly,
		"index":       typed.Index,
		"number":      typed.Number,
		"id":          typed.ID,
		"width":       typed.Width,
		"height":      typed.Height,
		"links":       typed.Links,
		"fonts":       fonts,
		"images":      images,
		"usedFonts":   usedFonts,
	}
	if typed.BitmapMode {
		page["bitmapMode"] = true
		page["bitmapMime"] = typed.BitmapMIME
		page["bitmapWidth"] = typed.BitmapWidth
		page["bitmapHeight"] = typed.BitmapHeight
		page["bitmapLength"] = len(typed.BitmapBytes)
		page["bitmapBytes"] = typed.BitmapBytes
	}
	if direct {
		if !typed.BitmapMode {
			page["svg"] = typed.SVGBytes
		}
		page["text"] = typed.TextJSON
		page["annotations"] = typed.AnnotationsJSON
	} else {
		if !typed.BitmapMode {
			page["svg"] = string(typed.SVGBytes)
		}
		page["text"] = string(typed.TextJSON)
		page["annotations"] = string(typed.AnnotationsJSON)
	}
	if typed.TrustedSVG {
		page["trustedSvg"] = true
	}
	if typed.SVGPrefixSafe {
		page["svgPrefixSafe"] = true
	}
	if typed.TextDeferred {
		page["textDeferred"] = true
	}
	if typed.ObjectsDeferred {
		page["objectsDeferred"] = true
	}
	if typed.Objects != nil {
		page["objects"] = typed.Objects
	}
	if typed.HasOpenAction != nil {
		page["hasOpenAction"] = *typed.HasOpenAction
	}
	return map[string]any{"ok": true, "data": page}
}

// runConcurrentPageText 在无全局写门控阻塞下并发提取单页文字与注解预览几何，未同步页先转换再占槽
// 入参: ctx 取消上下文, args 调用参数, emit 进度回调, direct 是否启用零拷贝字节直通
// 返回: map[string]any 页面文字与注解结果
func (e *NativeEngine) runConcurrentPageText(ctx context.Context, args []any, emit func(any), direct bool) (result map[string]any) {
	defer func() {
		if failure := recover(); failure != nil {
			result = nativeFailure(fmt.Errorf("%v", failure))
		}
	}()
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	values := make([]platformValue, len(args))
	for i, arg := range args {
		values[i] = platformValueOf(arg)
	}
	if len(values) == 0 || values[0].Type() != platformTypeNumber {
		return nativeFailure(fmt.Errorf("missing page index"))
	}
	pageIndex := values[0].Int()
	if err := e.ensurePageSyncedBeforeSlotWithPriority(ctx, pageIndex, emit, true); err != nil {
		return nativeFailure(err)
	}
	var current, reused *session
	var syncGen uint64
	var taskID uint64
	slotHeld := false
	defer func() {
		if slotHeld {
			<-e.pageTextSlots
		}
	}()
	for {
		if !slotHeld {
			select {
			case e.pageTextSlots <- struct{}{}:
				slotHeld = true
			case <-ctx.Done():
				return nativeFailure(ctx.Err())
			}
		}
		if err := e.acquireStateRLock(ctx); err != nil {
			return nativeFailure(err)
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return nativeFailure(err)
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if e.currentSession == nil {
			e.stateMu.RUnlock()
			return nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source != nil {
			if pageIndex < 0 || pageIndex >= e.source.importer.PageCount() {
				e.stateMu.RUnlock()
				return nativeFailure(fmt.Errorf("page index %d out of range", pageIndex))
			}
			if e.source.retry.Load() || !e.sourcePageSynced(e.source.importer, e.currentSession.Reader, pageIndex) {
				pending := e.source
				targetSession := e.currentSession
				e.stateMu.RUnlock()
				<-e.pageTextSlots
				slotHeld = false
				if err := e.prepareSourcePairSingleflight(ctx, pending, targetSession, pageIndex, emit, true); err != nil {
					return nativeFailure(err)
				}
				continue
			}
		} else if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			sess := e.currentSession
			ed := e.currentEditor
			sess.editorSyncedMu.Lock()
			synced := sess.editorSyncedPages != nil && sess.editorSyncedPages[pageIndex]
			sess.editorSyncedMu.Unlock()
			if !synced {
				syncTaskID := e.beginReadTask(ctx)
				e.stateMu.RUnlock()
				<-e.pageTextSlots
				slotHeld = false
				if err := e.syncEditorPreviewPage(ctx, sess, ed, pageIndex, syncTaskID); err != nil {
					return nativeFailure(err)
				}
				continue
			}
		}
		current = e.currentSession
		syncGen = current.sourceSyncGen.Load()
		reused = e.popIdleWorker(current)
		taskID = e.beginReadTask(ctx)
		e.stateMu.RUnlock()
		break
	}
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		e.endReadTask(taskID, current, worker, retain)
	}()
	var err error
	worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
	if err != nil {
		return nativeFailure(err)
	}
	operation := &businessEngine{currentSession: worker, ctx: workerCtx}
	data, err := operation.safeCall(operation.pageTextResult, values)
	if err != nil {
		return nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	retain = true
	return unwrapRenderPageResult(data, direct)
}

// tryDispatchConcurrentEditorQuery 在不排空并行渲染池下并发只读执行页对象、图像检视及编辑态只读查询
// 入参: ctx 取消上下文, name 操作名, args 调用参数, direct 是否启用零反射直通
// 返回: bool 是否已处理, map[string]any 查询结果
func (e *NativeEngine) tryDispatchConcurrentEditorQuery(ctx context.Context, name string, args []any, direct bool) (handled bool, result map[string]any) {
	defer func() {
		if failure := recover(); failure != nil {
			handled = true
			result = nativeFailure(fmt.Errorf("%v", failure))
		}
	}()
	if err := ctx.Err(); err != nil {
		return true, nativeFailure(err)
	}
	values := make([]platformValue, len(args))
	for i, arg := range args {
		values[i] = platformValueOf(arg)
	}
	pageIndex, hasPageIndex := nativeEditorQueryPageIndex(name, values)
	if hasPageIndex {
		if err := e.ensurePageSyncedBeforeSlotWithPriority(ctx, pageIndex, nil, true); err != nil {
			return true, nativeFailure(err)
		}
	}
	allowReadOnly := name == "ofdgoPageObjects" || name == "ofdgoListPageObjects" || name == "ofdgoInspectImage" || name == "ofdgoImages"
	var current, reused *session
	var editor *ofdgo.Editor
	var syncGen uint64
	var taskID uint64
	for {
		if err := e.acquireStateRLock(ctx); err != nil {
			return true, nativeFailure(err)
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return true, nativeFailure(err)
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return true, nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if e.currentSession == nil {
			e.stateMu.RUnlock()
			return true, nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source != nil {
			if name != "ofdgoPageObjects" && name != "ofdgoListPageObjects" && !(name == "ofdgoInspectImage" && hasPageIndex) {
				e.stateMu.RUnlock()
				return false, nil
			}
		}
		if e.currentEditor == nil && !allowReadOnly {
			e.stateMu.RUnlock()
			return true, nativeFailure(fmt.Errorf("no document is being edited"))
		}
		if hasPageIndex && e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			sess := e.currentSession
			ed := e.currentEditor
			sess.editorSyncedMu.Lock()
			synced := sess.editorSyncedPages != nil && sess.editorSyncedPages[pageIndex]
			sess.editorSyncedMu.Unlock()
			if !synced {
				syncTaskID := e.beginReadTask(ctx)
				e.stateMu.RUnlock()
				if err := e.syncEditorPreviewPage(ctx, sess, ed, pageIndex, syncTaskID); err != nil {
					return true, nativeFailure(err)
				}
				continue
			}
		}
		current = e.currentSession
		current.restoreCaches()
		editor = e.currentEditor
		syncGen = current.sourceSyncGen.Load()
		reused = e.popIdleWorker(current)
		taskID = e.beginReadTask(ctx)
		e.stateMu.RUnlock()
		break
	}
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		if worker != nil {
			worker.editor = nil
			worker.detailsUnchanged = false
			worker.baseRevision = 0
			worker.pageCapCache = nil
		}
		e.endReadTask(taskID, current, worker, retain)
	}()
	var err error
	worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
	if err != nil {
		return true, nativeFailure(err)
	}
	if editor != nil {
		worker.editor = editor
		worker.detailsUnchanged = current.detailsUnchanged
		worker.baseRevision = current.baseRevision
	}
	fineLock := nativeEditorQueryUsesFineLock(name)
	operation := &businessEngine{
		runtime:        e.runtime,
		currentSession: worker,
		currentEditor:  editor,
		ctx:            workerCtx,
		resolveInput:   e.resolveInput,
		conversionPool: e.conversionPool,
	}
	if fineLock {
		operation.editorLock = &e.editorReadMu
	}
	fn := operation.businessCommands()[name]
	if fn == nil {
		return true, nativeFailure(fmt.Errorf("unknown operation: %s", name))
	}
	var data any
	if editor != nil && !fineLock {
		e.editorReadMu.Lock()
		data, err = operation.safeCall(fn, values)
		e.editorReadMu.Unlock()
	} else {
		data, err = operation.safeCall(fn, values)
	}
	if err != nil {
		return true, nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return true, nativeFailure(err)
	}
	retain = true
	return true, nativeWrapResult(data, direct)
}

// runLoadSource 在不阻塞并行渲染池的前提下可抢占推进渐进导入或编辑态懒加载并在完成后平滑切换完整会话
// 入参: ctx 取消上下文, emit 进度回调, direct 是否启用零反射直通
// 返回: map[string]any 加载状态与文档摘要
func (e *NativeEngine) runLoadSource(ctx context.Context, emit func(any), direct bool) (result map[string]any) {
	defer func() {
		if failure := recover(); failure != nil {
			result = nativeFailure(fmt.Errorf("%v", failure))
		}
	}()
	if err := e.acquireStateRLock(ctx); err != nil {
		return nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		e.stateMu.RUnlock()
		return nativeFailure(err)
	}
	if e.closedFlag.Load() {
		e.stateMu.RUnlock()
		return nativeFailure(fmt.Errorf("native engine is closed"))
	}
	if e.currentSession == nil {
		e.stateMu.RUnlock()
		return nativeFailure(fmt.Errorf("ofd document is not opened"))
	}
	pending := e.source
	editorHasPending := pending == nil && e.currentEditor != nil && e.editorHasPending(e.currentEditor)
	e.stateMu.RUnlock()
	if editorHasPending {
		if e.activeRenders.Load() > 0 {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
		select {
		case e.gate <- struct{}{}:
		case <-ctx.Done():
			return nativeFailure(ctx.Err())
		}
		defer func() { <-e.gate }()
		if e.closedFlag.Load() || e.currentSession == nil {
			return nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source != nil {
			return nativeFailure(context.Canceled)
		}
		if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			deadline := time.Now().Add(24 * time.Millisecond)
			hasPending := true
			for {
				if e.activeRenders.Load() > 0 {
					return map[string]any{"ok": true, "data": map[string]any{"done": false}}
				}
				e.editorReadMu.Lock()
				if e.currentEditor == nil || !e.currentEditor.HasPendingSource() {
					e.editorReadMu.Unlock()
					hasPending = false
					break
				}
				done, stepErr := e.currentEditor.StepPendingSource(ctx)
				if stepErr == nil && !done {
					hasPending = e.currentEditor.HasPendingSource()
				} else {
					hasPending = false
				}
				e.editorReadMu.Unlock()
				if stepErr != nil {
					return nativeFailure(stepErr)
				}
				if done || !hasPending {
					break
				}
				if time.Now().After(deadline) {
					return map[string]any{"ok": true, "data": map[string]any{"done": false}}
				}
			}
			if hasPending {
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			mutating := false
			defer func() {
				if mutating {
					e.syncSessionState()
					e.leaveMutation()
				}
			}()
			if err := e.enterMutation(ctx, true); err != nil {
				return nativeFailure(err)
			}
			mutating = true
			if e.closedFlag.Load() || e.currentSession == nil || e.currentEditor == nil {
				return nativeFailure(context.Canceled)
			}
			if !e.syncCompletedEditorSourceFast(ctx) {
				prevSession := e.currentSession
				if syncErr := e.syncCompletedEditorSourceReplace(ctx); syncErr != nil {
					return nativeFailure(syncErr)
				}
				if e.currentSession != prevSession {
					e.clearRenderIdle()
				}
			}
			e.syncSessionState()
			e.leaveMutation()
			mutating = false
		}
		summary, warnings, sumErr := e.summaryWithContext(ctx)
		if sumErr != nil {
			return nativeFailure(sumErr)
		}
		return map[string]any{"ok": true, "data": map[string]any{"done": true, "doc": nativeEncodeValue(summary, direct), "warnings": warnings}}
	}
	if pending == nil {
		select {
		case e.gate <- struct{}{}:
		case <-ctx.Done():
			return nativeFailure(ctx.Err())
		}
		defer func() { <-e.gate }()
		if e.closedFlag.Load() || e.currentSession == nil {
			return nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source != nil {
			return nativeFailure(context.Canceled)
		}
		if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
		summary, warnings, sumErr := e.summaryWithContext(ctx)
		if sumErr != nil {
			return nativeFailure(sumErr)
		}
		return map[string]any{"ok": true, "data": map[string]any{"done": true, "doc": nativeEncodeValue(summary, direct), "warnings": warnings}}
	}
	if pending.foregroundWaiters.Load() > 0 {
		if err := pending.waitForeground(ctx); err != nil {
			if ctx.Err() != nil || e.closedFlag.Load() || !pending.finished.Load() {
				return nativeFailure(err)
			}
		}
	}
	if pending.finished.Load() {
		select {
		case e.gate <- struct{}{}:
		case <-ctx.Done():
			return nativeFailure(ctx.Err())
		}
		defer func() { <-e.gate }()
		if e.closedFlag.Load() || e.currentSession == nil {
			return nativeFailure(context.Canceled)
		}
		if e.source != nil {
			return nativeFailure(context.Canceled)
		}
		if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
		summary, doneWarnings, sumErr := e.summaryWithContext(ctx)
		if sumErr != nil {
			return nativeFailure(sumErr)
		}
		return map[string]any{"ok": true, "data": map[string]any{"done": true, "doc": nativeEncodeValue(summary, direct), "warnings": doneWarnings}}
	}
	if err := pending.lock(ctx); err != nil {
		return nativeFailure(err)
	}
	sourceLocked := true
	defer func() {
		if sourceLocked {
			pending.unlock()
		}
	}()
	if pending.finished.Load() {
		select {
		case e.gate <- struct{}{}:
		case <-ctx.Done():
			return nativeFailure(ctx.Err())
		}
		defer func() { <-e.gate }()
		if e.closedFlag.Load() || e.currentSession == nil {
			return nativeFailure(context.Canceled)
		}
		if e.source != nil {
			return nativeFailure(context.Canceled)
		}
		if e.currentEditor != nil && e.editorHasPending(e.currentEditor) {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
		summary, doneWarnings, sumErr := e.summaryWithContext(ctx)
		if sumErr != nil {
			return nativeFailure(sumErr)
		}
		return map[string]any{"ok": true, "data": map[string]any{"done": true, "doc": nativeEncodeValue(summary, direct), "warnings": doneWarnings}}
	}
	if pending.closed.Load() {
		return nativeFailure(context.Canceled)
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	stopTrack := e.trackActiveContext(ctx)
	defer stopTrack()
	call := &nativeCall{engine: e, ctx: ctx, emit: emit}
	if pending.retry.Load() {
		e.ctxMu.Lock()
		e.sourceCtx = ctx
		e.ctxMu.Unlock()
		pending.progress = platformValueOf(call.progress("conversion", "", true))
		pending.font = platformValueOf(nativeCallback(call.font))
		cancelReset := e.bindSourceContext(pending, ctx)
		next, err := e.resetSourceNative(ctx, pending)
		cancelReset()
		e.ctxMu.Lock()
		if e.sourceCtx == ctx {
			e.sourceCtx = nil
		}
		e.ctxMu.Unlock()
		if err != nil {
			return nativeFailure(err)
		}
		if next == nil {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
	}
	baseBatch := min(4, max(2, e.renderParallelism()/2))
	deadline := time.Now().Add(32 * time.Millisecond)
	preempted := false
	runPreemptible := func(step func(context.Context) error) (bool, error) {
		bgCtx, bgCancel := context.WithCancel(ctx)
		bgSeq := pending.registerBgCancel(bgCancel)
		e.ctxMu.Lock()
		e.sourceCtx = bgCtx
		e.ctxMu.Unlock()
		pending.progress = platformValueOf(call.progress("conversion", "", true))
		pending.font = platformValueOf(nativeCallback(call.font))
		cancelSource := e.bindSourceContext(pending, bgCtx)
		defer func() {
			cancelSource()
			pending.clearBgCancel(bgSeq)
			e.ctxMu.Lock()
			if e.sourceCtx == bgCtx {
				e.sourceCtx = nil
			}
			e.ctxMu.Unlock()
			bgCancel()
		}()
		err := step(bgCtx)
		if err != nil {
			if pending.importer.NeedsReset() {
				pending.retry.Store(true)
			}
			if ctx.Err() == nil && (pending.bgPreempted(bgSeq) || pending.closed.Load()) && (bgCtx.Err() != nil || errors.Is(err, context.Canceled)) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	}
	for {
		if pending.foregroundWaiters.Load() > 0 {
			preempted = true
			pending.unlock()
			sourceLocked = false
			if err := pending.waitForeground(ctx); err != nil {
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return map[string]any{"ok": true, "data": map[string]any{"done": false}}
				}
				return nativeFailure(err)
			}
			if err := pending.lock(ctx); err != nil {
				return nativeFailure(err)
			}
			sourceLocked = true
			if pending.finished.Load() {
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			if pending.closed.Load() {
				return nativeFailure(context.Canceled)
			}
			if err := ctx.Err(); err != nil {
				return nativeFailure(err)
			}
			if pending.retry.Load() || time.Now().After(deadline) {
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			continue
		}
		batchLimit := baseBatch
		if preempted || e.activeRenders.Load() > 0 {
			batchLimit = 1
		}
		batch := nextPendingPages(pending, batchLimit)
		if len(batch) > 0 {
			wasPreempted, err := runPreemptible(func(bgCtx context.Context) error {
				return pending.importer.ConvertPages(bgCtx, batch)
			})
			if err != nil {
				return nativeFailure(err)
			}
			if wasPreempted {
				if pending.closed.Load() && !pending.finished.Load() {
					return nativeFailure(context.Canceled)
				}
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			if time.Now().After(deadline) {
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			continue
		}
		if !pending.navLoaded.Load() {
			wasPreempted, err := runPreemptible(func(bgCtx context.Context) error {
				return pending.importer.EnsureNavigation(bgCtx)
			})
			if err != nil {
				return nativeFailure(err)
			}
			if wasPreempted {
				if pending.closed.Load() && !pending.finished.Load() {
					return nativeFailure(context.Canceled)
				}
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
			if time.Now().After(deadline) {
				return map[string]any{"ok": true, "data": map[string]any{"done": false}}
			}
		}
		var stepDone bool
		wasPreempted, err := runPreemptible(func(bgCtx context.Context) error {
			var stepErr error
			stepDone, stepErr = pending.importer.Step(bgCtx)
			return stepErr
		})
		if err != nil {
			return nativeFailure(err)
		}
		if wasPreempted {
			if pending.closed.Load() && !pending.finished.Load() {
				return nativeFailure(context.Canceled)
			}
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
		if stepDone {
			break
		}
		if time.Now().After(deadline) {
			return map[string]any{"ok": true, "data": map[string]any{"done": false}}
		}
	}
	if e.activeRenders.Load() > 0 || pending.foregroundWaiters.Load() > 0 {
		return map[string]any{"ok": true, "data": map[string]any{"done": false}}
	}
	e.ctxMu.Lock()
	e.sourceCtx = ctx
	e.ctxMu.Unlock()
	pending.progress = platformValueOf(call.progress("conversion", "", true))
	pending.font = platformValueOf(nativeCallback(call.font))
	cancelFinish := e.bindSourceContext(pending, ctx)
	editor, encodedWarnings, err := finishPendingImport(ctx, pending.importer)
	cancelFinish()
	e.ctxMu.Lock()
	if e.sourceCtx == ctx {
		e.sourceCtx = nil
	}
	e.ctxMu.Unlock()
	if err != nil {
		if pending.importer.NeedsReset() {
			pending.retry.Store(true)
		}
		return nativeFailure(err)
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
	reader, err := editor.Reader(ctx)
	if err != nil {
		return nativeFailure(err)
	}
	readerOwned := true
	defer func() {
		if readerOwned && reader != nil {
			_ = reader.Close()
		}
	}()
	select {
	case e.gate <- struct{}{}:
	case <-ctx.Done():
		return nativeFailure(ctx.Err())
	}
	gateHeld := true
	mutating := false
	defer func() {
		if mutating {
			e.syncSessionState()
			e.leaveMutation()
		}
		if gateHeld {
			<-e.gate
		}
	}()
	if e.closedFlag.Load() || e.source != pending || e.currentSession == nil {
		return nativeFailure(context.Canceled)
	}
	if err := e.enterMutation(ctx, true); err != nil {
		return nativeFailure(err)
	}
	mutating = true
	if err := e.replaceSourceReader(reader); err != nil {
		readerOwned = e.currentSession == nil || e.currentSession.Reader != reader
		return nativeFailure(err)
	}
	readerOwned = false
	e.currentSession.ctx = nil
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
	pending.finished.Store(true)
	pending.markClosed()
	e.source = nil
	e.sourceWarnings = encodedWarnings
	e.renderMu.Lock()
	idle := e.renderIdle
	e.renderIdle = nil
	e.renderMu.Unlock()
	e.currentSession.ctx = ctx
	summary := e.currentSession.summary(nil)
	e.currentSession.ctx = nil
	e.syncSessionState()
	e.leaveMutation()
	mutating = false
	<-e.gate
	gateHeld = false
	closeSessions(idle)
	if pending.importer != nil {
		deletePendingImportSignatures(pending.importer)
		_ = pending.importer.Close()
		pending.importer = nil
	}
	return map[string]any{"ok": true, "data": map[string]any{"done": true, "doc": nativeEncodeValue(summary, direct), "warnings": string(encodedWarnings)}}
}

// runDocumentInfo 在不抢占全局写门控也不排空并行渲染池的前提下执行文档详情验签或分批字体扫描
// 入参: ctx 取消上下文, args 调用参数, direct 是否启用零反射直通
// 返回: map[string]any 文档信息结果
func (e *NativeEngine) runDocumentInfo(ctx context.Context, args []any, direct bool) (result map[string]any) {
	defer func() {
		if failure := recover(); failure != nil {
			result = nativeFailure(fmt.Errorf("%v", failure))
		}
	}()
	scanFonts := false
	if len(args) > 0 {
		arg0 := platformValueOf(args[0])
		if !isNilValue(arg0) {
			if arg0.Type() != platformTypeBoolean {
				return nativeFailure(fmt.Errorf("expected boolean value"))
			}
			scanFonts = arg0.Bool()
		}
	}
	var sess *session
	for {
		if err := e.acquireStateRLock(ctx); err != nil {
			return nativeFailure(err)
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return nativeFailure(err)
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if e.source != nil {
			if scanFonts {
				e.stateMu.RUnlock()
				return map[string]any{"ok": true, "data": map[string]any{"detailsPending": true}}
			}
			pending := e.source
			e.stateMu.RUnlock()
			navInfo, finished, err := e.ensureSourceNavigationNative(ctx, pending)
			if err != nil {
				return nativeFailure(err)
			}
			if finished {
				continue
			}
			return map[string]any{"ok": true, "data": nativeEncodeValue(navInfo, direct)}
		}
		sess = e.currentSession
		if sess == nil {
			e.stateMu.RUnlock()
			return nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		break
	}
	if scanFonts {
		sess.fontScanStateMu.Lock()
		fontsRead := sess.fontsRead
		cachedFonts := sess.fontInfos
		if sess.fontScanMu == nil {
			sess.fontScanMu = &sync.Mutex{}
		}
		fontScanMu := sess.fontScanMu
		sess.fontScanStateMu.Unlock()
		if fontsRead {
			e.stateMu.RUnlock()
			return map[string]any{"ok": true, "data": map[string]any{"fonts": nativeEncodeValue(cachedFonts, direct), "fontCount": len(cachedFonts), "detailsPending": false}}
		}
		syncGen := sess.sourceSyncGen.Load()
		taskID, bgErr := e.beginBgTask(ctx, sess)
		if bgErr != nil {
			e.stateMu.RUnlock()
			return nativeFailure(bgErr)
		}
		e.stateMu.RUnlock()
		taskActive := true
		defer func() {
			if taskActive {
				e.endBgTask(taskID, sess, nil, false, true)
			}
		}()
		fontScanMu.Lock()
		scanLocked := true
		defer func() {
			if scanLocked {
				fontScanMu.Unlock()
			}
		}()
		sess.fontScanStateMu.Lock()
		if sess.fontsRead {
			cached := sess.fontInfos
			sess.fontScanStateMu.Unlock()
			return map[string]any{"ok": true, "data": map[string]any{"fonts": nativeEncodeValue(cached, direct), "fontCount": len(cached), "detailsPending": false}}
		}
		fontWorker := sess.fontScanWorker
		baseScan := sess.fontScan
		scanGen := sess.fontScanGen
		sess.fontScanStateMu.Unlock()
		if fontWorker == nil {
			worker, err := e.prepareWorker(ctx, sess, nil, syncGen)
			if err != nil {
				return nativeFailure(err)
			}
			if baseScan != nil {
				worker.fontScan, _ = baseScan.Refresh(worker.Renderer, nil)
			}
			var closeWorker *session
			sess.fontScanStateMu.Lock()
			if sess.fontsRead {
				cached := sess.fontInfos
				sess.fontScanStateMu.Unlock()
				_ = worker.close()
				return map[string]any{"ok": true, "data": map[string]any{"fonts": nativeEncodeValue(cached, direct), "fontCount": len(cached), "detailsPending": false}}
			}
			if sess.fontScanGen != scanGen {
				sess.fontScanStateMu.Unlock()
				_ = worker.close()
				return map[string]any{"ok": true, "data": map[string]any{"detailsPending": true}}
			}
			if sess.fontScanWorker == nil {
				sess.fontScanWorker = worker
				fontWorker = worker
			} else {
				fontWorker = sess.fontScanWorker
				closeWorker = worker
			}
			sess.fontScanStateMu.Unlock()
			if closeWorker != nil {
				_ = closeWorker.close()
			}
		}
		if err := ctx.Err(); err != nil {
			return nativeFailure(err)
		}
		workerCtx, workerCancel := context.WithCancel(ctx)
		fontWorker.ctx = workerCtx
		scanErr := func() error {
			defer func() {
				fontWorker.ctx = nil
				workerCancel()
			}()
			return fontWorker.scanFontInfoAll(workerCtx)
		}()
		if scanErr != nil {
			sess.fontScanStateMu.Lock()
			keepWorker := sess.fontScanGen == scanGen && sess.fontScanWorker == fontWorker
			if !keepWorker && sess.fontScanWorker == fontWorker {
				sess.fontScanWorker = nil
			}
			sess.fontScanStateMu.Unlock()
			if !keepWorker {
				_ = fontWorker.close()
			}
			return nativeFailure(scanErr)
		}
		if err := ctx.Err(); err != nil {
			sess.fontScanStateMu.Lock()
			keepWorker := sess.fontScanGen == scanGen && sess.fontScanWorker == fontWorker
			if !keepWorker && sess.fontScanWorker == fontWorker {
				sess.fontScanWorker = nil
			}
			sess.fontScanStateMu.Unlock()
			if !keepWorker {
				_ = fontWorker.close()
			}
			return nativeFailure(err)
		}
		sess.fontScanStateMu.Lock()
		stale := sess.fontScanGen != scanGen
		var fonts []ofdgo.FontInfo
		if !stale {
			sess.fontInfos = fontWorker.fontInfos
			sess.fontsRead = true
			fonts = sess.fontInfos
		}
		if sess.fontScanWorker == fontWorker {
			sess.fontScanWorker = nil
		}
		sess.fontScanStateMu.Unlock()
		ownedWorker := fontWorker
		defer func() {
			if ownedWorker != nil {
				_ = ownedWorker.close()
			}
		}()
		fontScanMu.Unlock()
		scanLocked = false
		e.endBgTask(taskID, sess, nil, false, true)
		taskActive = false
		if stale {
			_ = ownedWorker.close()
			ownedWorker = nil
			return map[string]any{"ok": true, "data": map[string]any{"detailsPending": true}}
		}
		if ownedWorker.fontScan != nil {
			if err := e.acquireStateRLock(ctx); err == nil {
				if !e.closedFlag.Load() && e.currentSession == sess {
					sess.fontScanStateMu.Lock()
					valid := sess.fontsRead && sess.fontScanGen == scanGen
					sess.fontScanStateMu.Unlock()
					if valid {
						e.forkMu.Lock()
						handoffScan, _ := ownedWorker.fontScan.Refresh(sess.Renderer, nil)
						e.forkMu.Unlock()
						if handoffScan != nil {
							sess.fontScanStateMu.Lock()
							if sess.fontsRead && sess.fontScanGen == scanGen {
								sess.fontScan = handoffScan
								sess.fontAnnotations = sess.Renderer.RenderAnnotations()
							}
							sess.fontScanStateMu.Unlock()
						}
					}
				}
				e.stateMu.RUnlock()
			}
		}
		_ = ownedWorker.close()
		ownedWorker = nil
		return map[string]any{"ok": true, "data": map[string]any{"fonts": nativeEncodeValue(fonts, direct), "fontCount": len(fonts), "detailsPending": false}}
	}
	reused := e.popIdleWorker(sess)
	syncGen := sess.sourceSyncGen.Load()
	e.renderMu.Lock()
	sigRead := sess.signaturesRead
	sigs := sess.signatures
	sigErr := sess.signatureError
	ofdProtRead := sess.ofdProtectedRead
	ofdProt := sess.ofdProtected
	importedSigs := slices.Clone(sess.importedSignatures)
	e.renderMu.Unlock()
	e.forkMu.Lock()
	xlsxSheets := slices.Clone(sess.xlsxSheets)
	e.forkMu.Unlock()
	taskID, bgErr := e.beginBgTask(ctx, sess)
	if bgErr != nil {
		e.stateMu.RUnlock()
		if reused != nil {
			_ = reused.close()
		}
		return nativeFailure(bgErr)
	}
	e.stateMu.RUnlock()
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		if worker != nil {
			worker.signaturesRead = false
			worker.signatures = nil
			worker.signatureError = nil
			worker.ofdProtectedRead = false
			worker.ofdProtected = false
			worker.importedSignatures = nil
			worker.xlsxSheets = nil
			worker.editor = nil
		}
		e.endBgTask(taskID, sess, worker, retain, true)
	}()
	var err error
	worker, err = e.prepareWorker(workerCtx, sess, reused, syncGen)
	if err != nil {
		return nativeFailure(err)
	}
	worker.signaturesRead = sigRead
	worker.signatures = sigs
	worker.signatureError = sigErr
	worker.ofdProtectedRead = ofdProtRead
	worker.ofdProtected = ofdProt
	worker.importedSignatures = importedSigs
	worker.xlsxSheets = xlsxSheets
	details, err := worker.detailsContext(workerCtx)
	if err != nil {
		return nativeFailure(err)
	}
	if (worker.signaturesRead || worker.ofdProtectedRead) && ctx.Err() == nil {
		e.renderMu.Lock()
		if e.activeSession == sess {
			if worker.signaturesRead && !sess.signaturesRead {
				sess.signaturesRead = true
				sess.signatures = worker.signatures
				sess.signatureError = worker.signatureError
			}
			if worker.ofdProtectedRead && !sess.ofdProtectedRead {
				sess.ofdProtectedRead = true
				sess.ofdProtected = worker.ofdProtected
			}
		}
		e.renderMu.Unlock()
	}
	retain = true
	return map[string]any{"ok": true, "data": nativeEncodeValue(details, direct)}
}

// summaryWithContext 在排空前台读并绑定取消上下文后读取当前会话文档摘要与外部警告
// 入参: ctx 取消上下文
// 返回: documentInfo 文档摘要, string 外部文档警告JSON, error 取消或状态错误
func (e *NativeEngine) summaryWithContext(ctx context.Context) (documentInfo, string, error) {
	if err := ctx.Err(); err != nil {
		return documentInfo{}, "", err
	}
	if err := e.enterMutation(ctx, true); err != nil {
		return documentInfo{}, "", err
	}
	defer e.leaveMutation()
	if e.closedFlag.Load() || e.currentSession == nil {
		return documentInfo{}, "", fmt.Errorf("ofd document is not opened")
	}
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.ctx = ctx
	e.ctxMu.Unlock()
	e.currentSession.ctx = ctx
	defer func() {
		if e.currentSession != nil {
			e.currentSession.ctx = nil
		}
		e.ctxMu.Lock()
		if e.ctx == ctx {
			e.ctx = nil
		}
		e.ctxMu.Unlock()
		stopTrack()
	}()
	summary := e.currentSession.summary(nil)
	warnings := string(e.sourceWarnings)
	if err := ctx.Err(); err != nil {
		return documentInfo{}, "", err
	}
	return summary, warnings, nil
}

// runSaveSnapshot 绕开全局写门控和状态排空，直接原子取出已准备保存快照并异步写出
// 入参: ctx 取消上下文, args 保存参数, emit 进度回调, direct 是否启用零反射直通
// 返回: map[string]any 保存结果
func (e *NativeEngine) runSaveSnapshot(ctx context.Context, args []any, emit func(any), direct bool) map[string]any {
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	e.configMu.RLock()
	if e.closedFlag.Load() {
		e.configMu.RUnlock()
		return nativeFailure(fmt.Errorf("native engine is closed"))
	}
	compat := e.detachedCompat
	e.saves.Add(1)
	e.configMu.RUnlock()
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.saveSeq++
	saveID := e.saveSeq
	e.saveContexts[saveID] = ctx
	e.ctxMu.Unlock()
	defer func() {
		e.ctxMu.Lock()
		delete(e.saveContexts, saveID)
		e.ctxMu.Unlock()
		stopTrack()
		e.saves.Done()
	}()
	snapshot, sourceCert, sourcePwd := e.takeSaveSnapshotWithMeta()
	if snapshot == nil {
		clear(sourcePwd)
		return nativeFailure(fmt.Errorf("save snapshot is not prepared"))
	}
	defer clear(sourcePwd)
	output := &NativeEngine{OpenWriter: e.OpenWriter, Runtime: e.Runtime, ConversionPool: e.ConversionPool}
	output.compatibility = compat
	output.currentEditor = snapshot
	output.saveSnapshotKeepPwd = sourcePwd
	output.saveSnapshotSourceCert = sourceCert
	defer output.Close()
	return output.call(ctx, "ofdgoSaveDocument", args, emit, direct)
}

// runSerialReadOnly 在持有引擎门控时派生独立只读工作会话执行串行只读命令，绝不无锁访问或覆写主会话字段
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: map[string]any 查询结果
func (e *NativeEngine) runSerialReadOnly(ctx context.Context, name string, args []any, emit func(any), direct bool) map[string]any {
	if e.currentEditor != nil {
		e.editorReadMu.Lock()
		defer e.editorReadMu.Unlock()
	}
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.ctx = ctx
	e.ctxMu.Unlock()
	defer func() {
		e.ctxMu.Lock()
		if e.ctx == ctx {
			e.ctx = nil
		}
		e.ctxMu.Unlock()
		stopTrack()
	}()
	current := e.currentSession
	var worker *session
	var baseBackends ofdgo.RenderBackends
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		if worker == nil {
			return
		}
		worker.editing = false
		worker.editor = nil
		worker.sourceInput = nil
		worker.sourceFormat = ""
		worker.sourceFontFS = nil
		worker.sourceFontNames = nil
		worker.sourceSkipHiddenSlides = false
		worker.sourceOOXImport = ofdgo.OOXImportOptions{}
		worker.sourceEncryptedCert = false
		worker.sourceCertReencrypt = false
		worker.editorEncryptionSet = false
		worker.importedSignatures = nil
		worker.xlsxSheets = nil
		worker.ooxInspectCache = nil
		worker.xlsxPagedPrint = nil
		worker.detailsUnchanged = false
		worker.baseRevision = 0
		worker.pageCapCache = nil
		worker.ctx = nil
		worker.ofdProtectedRead = false
		worker.ofdProtected = false
		keepWorker := retain && sameRenderBackends(worker.Renderer.Backends(), baseBackends)
		e.mergeWorkerSVGFonts(current, worker, keepWorker)
		e.renderMu.Lock()
		discard := e.returnIdleWorkerLocked(current, worker, keepWorker)
		e.renderMu.Unlock()
		if discard != nil {
			_ = discard.close()
		}
	}()
	if current != nil {
		reused := e.popIdleWorker(current)
		var err error
		worker, err = e.prepareWorker(workerCtx, current, reused, current.sourceSyncGen.Load())
		if err != nil {
			return nativeFailure(err)
		}
		baseBackends = worker.Renderer.Backends()
		worker.editing = current.editing
		worker.editor = current.editor
		worker.sourceInput = current.sourceInput
		worker.sourceFormat = current.sourceFormat
		worker.sourceFontFS = current.sourceFontFS
		worker.sourceFontNames = current.sourceFontNames
		worker.sourceSkipHiddenSlides = current.sourceSkipHiddenSlides
		worker.sourceOOXImport = cloneWebUIOOXImportOptions(current.sourceOOXImport)
		worker.sourceEncryptedCert = current.sourceEncryptedCert
		worker.sourceCertReencrypt = current.sourceCertReencrypt
		worker.editorEncryptionSet = current.editorEncryptionSet
		worker.importedSignatures = slices.Clone(current.importedSignatures)
		worker.xlsxSheets = slices.Clone(current.xlsxSheets)
		worker.ooxInspectCache = current.ooxInspectCache
		worker.xlsxPagedPrint = current.xlsxPagedPrint
		worker.detailsUnchanged = current.detailsUnchanged
		worker.baseRevision = current.baseRevision
	}
	sourcePassword := slices.Clone(e.sourcePassword)
	defer clear(sourcePassword)
	editorPassword := slices.Clone(e.editorPassword)
	defer clear(editorPassword)
	operation := &businessEngine{
		runtime:             e.runtime,
		currentSession:      worker,
		currentEditor:       e.currentEditor,
		sourcePassword:      sourcePassword,
		sourceDecrypter:     e.sourceDecrypter,
		sourceCertificate:   slices.Clone(e.sourceCertificate),
		editorPassword:      editorPassword,
		editorEncryptionSet: e.editorEncryptionSet,
		printDocument:       e.printDocument,
		pendingImport:       e.pendingImport,
		copiedObjects:       e.copiedObjects,
		portableObjects:     e.portableObjects,
		copiedStyle:         e.copiedStyle,
		ctx:                 workerCtx,
		resolveInput:        e.resolveInput,
		loadFont:            e.loadFont,
		conversionPool:      e.conversionPool,
		batchFontKey:        e.batchFontKey,
		batchFontFS:         e.batchFontFS,
		compatibility:       e.compatibility,
		fontDirs:            e.fontDirs,
		historyLimit:        e.historyLimit,
		historyLimitSet:     e.historyLimitSet,
	}
	fn := operation.businessCommands()[name]
	if fn == nil {
		return nativeFailure(fmt.Errorf("unknown operation: %s", name))
	}
	if err := operation.checkDocument(name); err != nil {
		return nativeFailure(err)
	}
	result, ok := e.execConcurrentOp(workerCtx, operation, name, fn, args, emit, true, direct)
	if ok && name == "ofdgoOFDEntrySignatureProtected" && current != nil && worker != nil && worker.ofdProtectedRead && workerCtx.Err() == nil {
		e.renderMu.Lock()
		if e.activeSession == current && !current.ofdProtectedRead {
			current.ofdProtectedRead = true
			current.ofdProtected = worker.ofdProtected
		}
		e.renderMu.Unlock()
	}
	retain = ok
	return result
}

// tryDispatchMatchFontFiles 在非渐进文档阶段无写门控阻塞地分派字体文件匹配，渐进阶段回退串行门控
// 入参: ctx 取消上下文, args 调用参数, direct 是否启用零反射直通
// 返回: bool 是否已处理, map[string]any 匹配结果
func (e *NativeEngine) tryDispatchMatchFontFiles(ctx context.Context, args []any, direct bool) (bool, map[string]any) {
	if err := e.acquireStateRLock(ctx); err != nil {
		return true, nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(err)
	}
	if e.closedFlag.Load() {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("native engine is closed"))
	}
	if e.source != nil {
		e.stateMu.RUnlock()
		return false, nil
	}
	if e.currentSession == nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("ofd document is not opened"))
	}
	if len(args) == 0 {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("missing font files"))
	}
	current := e.currentSession
	syncGen := current.sourceSyncGen.Load()
	reused := e.popIdleWorker(current)
	current.fontScanStateMu.Lock()
	fontInfos := slices.Clone(current.fontInfos)
	current.fontScanStateMu.Unlock()
	taskID, bgErr := e.beginBgTask(ctx, current)
	if bgErr != nil {
		e.stateMu.RUnlock()
		if reused != nil {
			_ = reused.close()
		}
		return true, nativeFailure(bgErr)
	}
	e.stateMu.RUnlock()
	return true, e.runMatchFontFiles(ctx, args[0], fontInfos, current, reused, syncGen, taskID, direct)
}

// dispatchConcurrentPrint 在无全局写门控阻塞下分派并发打印操作
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: map[string]any 打印结果
func (e *NativeEngine) dispatchConcurrentPrint(ctx context.Context, name string, args []any, emit func(any), direct bool) map[string]any {
	if err := e.acquireStateRLock(ctx); err != nil {
		return nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		e.stateMu.RUnlock()
		return nativeFailure(err)
	}
	if e.closedFlag.Load() {
		e.stateMu.RUnlock()
		return nativeFailure(fmt.Errorf("native engine is closed"))
	}
	if e.printDocument == nil {
		e.stateMu.RUnlock()
		return nativeFailure(fmt.Errorf("打印文档尚未准备就绪"))
	}
	doc := e.printDocument
	taskID, bgErr := e.beginBgTask(ctx, nil)
	if bgErr != nil {
		e.stateMu.RUnlock()
		return nativeFailure(bgErr)
	}
	e.stateMu.RUnlock()
	return e.runConcurrentPrintOp(ctx, name, args, emit, doc, taskID, direct)
}

// snapshotVersionReader 在状态锁之外读取文档版本目标并从当前编辑器创建独立只读快照
// 入参: ctx 取消上下文, current 主会话, editor 当前编辑器
// 返回: *ofdgo.Reader 独立只读快照, error 快照或定位错误
func (e *NativeEngine) snapshotVersionReader(ctx context.Context, current *session, editor *ofdgo.Editor) (*ofdgo.Reader, error) {
	e.forkMu.Lock()
	docIndex := current.Reader.DocumentIndex()
	verID, err := current.Reader.DocumentVersionID()
	e.forkMu.Unlock()
	if err != nil {
		return nil, err
	}
	e.editorReadMu.Lock()
	reader, err := editor.Reader(ctx)
	e.editorReadMu.Unlock()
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
		next, docErr := reader.DocumentContext(ctx, docIndex)
		if docErr != nil {
			return nil, docErr
		}
		_ = reader.Close()
		reader = next
	}
	currentVer, err := reader.DocumentVersionID()
	if err != nil {
		return nil, err
	}
	if currentVer != verID {
		next, verErr := reader.DocumentVersionContext(ctx, verID)
		if verErr != nil {
			return nil, verErr
		}
		_ = reader.Close()
		reader = next
	}
	keep = true
	return reader, nil
}

// tryDispatchConcurrentExport 在无全局写门控阻塞下分派并发只读导出任务，需要编辑器上下文时交回串行路径
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: bool 是否已处理, map[string]any 导出结果
func (e *NativeEngine) tryDispatchConcurrentExport(ctx context.Context, name string, args []any, emit func(any), direct bool) (bool, map[string]any) {
	if err := e.acquireStateRLock(ctx); err != nil {
		return true, nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(err)
	}
	if e.closedFlag.Load() {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("native engine is closed"))
	}
	if e.source != nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(ofdgo.ErrIncompleteDocument)
	}
	if e.currentSession == nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("ofd document is not opened"))
	}
	if name == "ofdgoExportImages" {
		hasSig := false
		for _, arg := range args {
			if s, ok := arg.(string); ok && strings.HasPrefix(strings.TrimSpace(s), "signature:") {
				hasSig = true
				break
			}
		}
		if e.currentEditor != nil || hasSig {
			e.stateMu.RUnlock()
			return false, nil
		}
	}
	current := e.currentSession
	editor := e.currentEditor
	compat := e.compatibility
	sourcePassword := slices.Clone(e.sourcePassword)
	sourceDecrypter := e.sourceDecrypter
	sourceCertificate := slices.Clone(e.sourceCertificate)
	editorPassword := slices.Clone(e.editorPassword)
	editorEncryptionSet := e.editorEncryptionSet
	syncGen := current.sourceSyncGen.Load()
	needEditorReader := name == "ofdgoExportVersion" && editor != nil
	var reused *session
	var readID uint64
	if needEditorReader {
		readID = e.beginReadTask(ctx)
	} else {
		reused = e.popIdleWorker(current)
	}
	taskID, bgErr := e.beginBgTask(ctx, current)
	e.stateMu.RUnlock()
	if bgErr != nil {
		clear(sourcePassword)
		clear(editorPassword)
		if needEditorReader {
			e.endReadTask(readID, current, nil, false)
		}
		if reused != nil {
			_ = reused.close()
		}
		return true, nativeFailure(bgErr)
	}
	var versionWorker *session
	canRetain := !needEditorReader
	if needEditorReader {
		reader, readErr := e.snapshotVersionReader(ctx, current, editor)
		e.endReadTask(readID, current, nil, false)
		if readErr != nil {
			clear(sourcePassword)
			clear(editorPassword)
			e.endBgTask(taskID, current, nil, false, true)
			return true, nativeFailure(readErr)
		}
		versionWorker = &session{Reader: reader, ctx: ctx}
	}
	return true, e.runConcurrentExport(ctx, name, args, emit, current, reused, versionWorker, syncGen, taskID, canRetain, compat, sourcePassword, sourceDecrypter, sourceCertificate, editorPassword, editorEncryptionSet, direct)
}

// tryDispatchConcurrentRead 尝试在无全局写门控下分派只读并发查询，不满足条件时交回串行路径
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: bool 是否已处理, map[string]any 处理结果
func (e *NativeEngine) tryDispatchConcurrentRead(ctx context.Context, name string, args []any, emit func(any), direct bool) (bool, map[string]any) {
	if !nativeConcurrentRead(name, false) {
		return false, nil
	}
	if err := e.acquireStateRLock(ctx); err != nil {
		return true, nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		e.stateMu.RUnlock()
		return true, nativeFailure(err)
	}
	if e.closedFlag.Load() {
		e.stateMu.RUnlock()
		return true, nativeFailure(fmt.Errorf("native engine is closed"))
	}
	if !e.canConcurrentRead(name, args) {
		e.stateMu.RUnlock()
		return false, nil
	}
	current := e.currentSession
	if name == "ofdgoInspectOfficeSource" {
		sourceInput := current.sourceInput
		sourceFormat := current.sourceFormat
		var pendingInspect *pendingSource
		if sourceInput == nil && e.source != nil {
			pendingInspect = e.source
			sourceInput = pendingInspect.input
			sourceFormat = pendingInspect.format
			pendingInspect.inspectWg.Add(1)
		}
		e.forkMu.Lock()
		doc := current.doc
		xlsxSheets := slices.Clone(current.xlsxSheets)
		e.forkMu.Unlock()
		importedSigs := slices.Clone(current.importedSignatures)
		ooxImport := cloneWebUIOOXImportOptions(current.sourceOOXImport)
		inspectCache := current.ooxInspectCache
		sourcePassword := slices.Clone(e.sourcePassword)
		sourceDecrypter := e.sourceDecrypter
		taskID := e.beginReadTask(ctx)
		e.stateMu.RUnlock()
		return true, e.runConcurrentInspectOffice(ctx, args, emit, current, pendingInspect, doc, sourceInput, sourceFormat, importedSigs, xlsxSheets, ooxImport, inspectCache, sourcePassword, sourceDecrypter, taskID, direct)
	}
	syncGen := current.sourceSyncGen.Load()
	reused := e.popIdleWorker(current)
	taskID := e.beginReadTask(ctx)
	e.stateMu.RUnlock()
	return true, e.runConcurrentRead(ctx, name, args, emit, current, reused, syncGen, taskID, direct)
}

// tryDispatchProgressiveSourceText 在渐进打开外部文档阶段通过独立可让步并发只读通道执行批量搜索与多页取文本，不占用全局写门控
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: bool 是否已处理, map[string]any 处理结果
func (e *NativeEngine) tryDispatchProgressiveSourceText(ctx context.Context, name string, args []any, emit func(any), direct bool) (bool, map[string]any) {
	if !nativeSourceProgressiveText(name) {
		return false, nil
	}
	for range 2 {
		if err := e.acquireStateRLock(ctx); err != nil {
			return true, nativeFailure(err)
		}
		if err := ctx.Err(); err != nil {
			e.stateMu.RUnlock()
			return true, nativeFailure(err)
		}
		if e.closedFlag.Load() {
			e.stateMu.RUnlock()
			return true, nativeFailure(fmt.Errorf("native engine is closed"))
		}
		if e.currentSession == nil {
			e.stateMu.RUnlock()
			return true, nativeFailure(fmt.Errorf("ofd document is not opened"))
		}
		if e.source == nil {
			if e.canConcurrentRead(name, args) {
				current := e.currentSession
				syncGen := current.sourceSyncGen.Load()
				reused := e.popIdleWorker(current)
				taskID := e.beginReadTask(ctx)
				e.stateMu.RUnlock()
				return true, e.runConcurrentRead(ctx, name, args, emit, current, reused, syncGen, taskID, direct)
			}
			e.stateMu.RUnlock()
			return false, nil
		}
		current := e.currentSession
		pending := e.source
		syncGen := current.sourceSyncGen.Load()
		reused := e.popIdleWorker(current)
		taskID, bgErr := e.beginBgTask(ctx, current)
		e.stateMu.RUnlock()
		if bgErr != nil {
			if reused != nil {
				_ = reused.close()
			}
			return true, nativeFailure(bgErr)
		}
		result, retryConcurrent := e.runProgressiveSourceTextOp(ctx, name, args, emit, current, pending, reused, syncGen, taskID, direct)
		if !retryConcurrent {
			return true, result
		}
	}
	return e.tryDispatchConcurrentRead(ctx, name, args, emit, direct)
}

// runProgressiveSourceTextOp 在无全局写门控阻塞下分批提取渐进外部文档文字并主动礼让主视口翻页
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, current 主会话, pending 渐进导入状态, reused 预弹出工作会话, syncGen 同步代数, taskID 后台任务编号, direct 是否启用零反射直通
// 返回: map[string]any 执行结果, bool 是否因导入已转正需切换至完整并发读
func (e *NativeEngine) runProgressiveSourceTextOp(ctx context.Context, name string, args []any, emit func(any), current *session, pending *pendingSource, reused *session, syncGen, taskID uint64, direct bool) (result map[string]any, retryConcurrent bool) {
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		if failure := recover(); failure != nil {
			retain = false
			retryConcurrent = false
			if err, ok := failure.(error); ok {
				result = nativeFailure(err)
			} else {
				result = nativeFailure(fmt.Errorf("%v", failure))
			}
		}
		workerCancel()
		e.endBgTask(taskID, current, worker, retain, true)
	}()
	var err error
	worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
	if err != nil {
		return nativeFailure(err), false
	}
	values := make([]platformValue, len(args))
	for i, arg := range args {
		values[i] = platformValueOf(arg)
	}
	ensureBatch := func(pages []int) (map[int]*ofdgo.PageText, bool, error) {
		batchTexts := make(map[int]*ofdgo.PageText, len(pages))
		remaining := make([]int, 0, len(pages))
		for _, p := range pages {
			if cached := current.cachedPageText(p); cached != nil {
				batchTexts[p] = cached
			} else {
				remaining = append(remaining, p)
			}
		}
		for len(remaining) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			nextRemaining := remaining[:0]
			for _, p := range remaining {
				if cached := current.cachedPageText(p); cached != nil {
					batchTexts[p] = cached
				} else {
					nextRemaining = append(nextRemaining, p)
				}
			}
			remaining = nextRemaining
			if len(remaining) == 0 {
				return batchTexts, false, nil
			}
			if pending.finished.Load() {
				return nil, true, nil
			}
			if pending.closed.Load() {
				return nil, false, context.Canceled
			}
			if pending.foregroundWaiters.Load() > 0 {
				if err := pending.waitForeground(ctx); err != nil {
					if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
						return nil, true, nil
					}
					return nil, false, err
				}
				continue
			}
			if err := pending.lock(ctx); err != nil {
				if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
					return nil, true, nil
				}
				return nil, false, err
			}
			if pending.finished.Load() {
				pending.unlock()
				return nil, true, nil
			}
			if pending.closed.Load() {
				pending.unlock()
				return nil, false, context.Canceled
			}
			if err := ctx.Err(); err != nil {
				pending.unlock()
				return nil, false, err
			}
			if pending.foregroundWaiters.Load() > 0 {
				pending.unlock()
				if err := pending.waitForeground(ctx); err != nil {
					if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
						return nil, true, nil
					}
					return nil, false, err
				}
				continue
			}
			bgCtx, bgCancel := context.WithCancel(ctx)
			bgSeq := pending.registerBgCancel(bgCancel)
			stopTrack := e.trackActiveContext(bgCtx)
			e.ctxMu.Lock()
			e.sourceCtx = bgCtx
			e.ctxMu.Unlock()
			call := &nativeCall{engine: e, ctx: bgCtx, emit: emit}
			pending.progress = platformValueOf(call.progress("conversion", "", true))
			pending.font = platformValueOf(nativeCallback(call.font))
			cancelSource := e.bindSourceContext(pending, bgCtx)
			releaseAttempt := func() {
				cancelSource()
				pending.clearBgCancel(bgSeq)
				e.ctxMu.Lock()
				if e.sourceCtx == bgCtx {
					e.sourceCtx = nil
				}
				e.ctxMu.Unlock()
				stopTrack()
				bgCancel()
				pending.unlock()
			}
			if pending.retry.Load() {
				next, resetErr := e.resetSourceNative(bgCtx, pending)
				if resetErr != nil {
					wasPreempted := ctx.Err() == nil && pending.bgPreempted(bgSeq) && !pending.closed.Load() && (bgCtx.Err() != nil || errors.Is(resetErr, context.Canceled))
					releaseAttempt()
					if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
						return nil, true, nil
					}
					if wasPreempted {
						if waitErr := pending.waitForeground(ctx); waitErr != nil {
							if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
								return nil, true, nil
							}
							return nil, false, waitErr
						}
						continue
					}
					return nil, false, resetErr
				}
				if next == nil {
					releaseAttempt()
					return nil, true, nil
				}
			}
			needConvert := make([]int, 0, len(remaining))
			for _, p := range remaining {
				if !pending.importer.Ready(p) {
					needConvert = append(needConvert, p)
				}
			}
			var stepErr error
			if len(needConvert) > 1 {
				stepErr = pending.importer.ConvertPages(bgCtx, needConvert)
			}
			preemptYield := false
			processed := 0
			if stepErr == nil {
				for _, p := range remaining {
					if cached := current.cachedPageText(p); cached != nil {
						batchTexts[p] = cached
						processed++
						continue
					}
					if pending.foregroundWaiters.Load() > 0 {
						preemptYield = true
						break
					}
					text, textErr := pending.importer.PageText(bgCtx, p, worker.Renderer)
					if textErr != nil {
						stepErr = textErr
						break
					}
					batchTexts[p] = text
					current.cachePageText(p, text)
					processed++
				}
			}
			if processed > 0 {
				remaining = remaining[processed:]
			}
			if stepErr != nil && pending.importer.NeedsReset() {
				pending.retry.Store(true)
			}
			wasPreempted := preemptYield || (stepErr != nil && ctx.Err() == nil && pending.bgPreempted(bgSeq) && !pending.closed.Load() && (bgCtx.Err() != nil || errors.Is(stepErr, context.Canceled)))
			releaseAttempt()
			if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
				return nil, true, nil
			}
			if wasPreempted {
				if waitErr := pending.waitForeground(ctx); waitErr != nil {
					if ctx.Err() == nil && !e.closedFlag.Load() && pending.finished.Load() {
						return nil, true, nil
					}
					return nil, false, waitErr
				}
				continue
			}
			if stepErr != nil {
				return nil, false, stepErr
			}
		}
		return batchTexts, false, nil
	}
	if name == "ofdgoSearchPages" {
		if len(values) < 4 {
			return nativeFailure(fmt.Errorf("missing search arguments")), false
		}
		start := values[0].Int()
		count := values[1].Int()
		query := values[2].String()
		limit := max(1, min(10001, values[3].Int()))
		options := readSearchOptions(values, 4)
		pageTotal := 0
		if worker.doc != nil {
			pageTotal = len(worker.doc.Pages.Page)
		}
		if start < 0 {
			count += start
			start = 0
		}
		if query == "" || count <= 0 || start >= pageTotal {
			retain = true
			return map[string]any{"ok": true, "data": nil}, false
		}
		if count > pageTotal-start {
			count = pageTotal - start
		}
		var results []pageSearchMatch
		batchSize := 4
		for offset := 0; offset < count && len(results) < limit; offset += batchSize {
			if err := ctx.Err(); err != nil {
				return nativeFailure(err), false
			}
			batchEnd := min(count, offset+batchSize)
			pages := make([]int, batchEnd-offset)
			for i := range pages {
				pages[i] = start + offset + i
			}
			batchTexts, finished, batchErr := ensureBatch(pages)
			if batchErr != nil {
				return nativeFailure(batchErr), false
			}
			if finished {
				return nil, true
			}
			for _, page := range pages {
				var matches []ofdgo.TextMatch
				var searchErr error
				if text, ok := batchTexts[page]; ok {
					matches, searchErr = worker.searchPageTextContext(workerCtx, page, text, query, limit-len(results), options)
				} else {
					matches, searchErr = worker.searchPageContext(workerCtx, page, query, limit-len(results), options)
				}
				if searchErr != nil {
					return nativeFailure(searchErr), false
				}
				for _, match := range matches {
					results = append(results, pageSearchMatch{TextMatch: match, Page: page})
				}
				if len(results) >= limit {
					break
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nativeFailure(err), false
		}
		retain = true
		return map[string]any{"ok": true, "data": nativeEncodeValue(results, direct)}, false
	}
	perPage := false
	if len(values) > 2 {
		if values[2].Type() == platformTypeBoolean {
			perPage = values[2].Bool()
		} else if values[2].Type() == platformTypeObject && !isNilValue(values[2]) {
			perPage = optionalBool(values[2].Get("perPage"))
		}
	}
	pageTotal := len(worker.doc.Pages.Page)
	if pageTotal == 0 {
		retain = true
		if perPage {
			return map[string]any{"ok": true, "data": nativeEncodeValue([]string{}, direct)}, false
		}
		return map[string]any{"ok": true, "data": ""}, false
	}
	start, end := 0, pageTotal-1
	if len(values) > 0 && !isNilValue(values[0]) {
		start = max(0, values[0].Int())
	}
	if len(values) > 1 && !isNilValue(values[1]) {
		end = min(pageTotal-1, values[1].Int())
	}
	if start > end {
		retain = true
		if perPage {
			return map[string]any{"ok": true, "data": nativeEncodeValue([]string{}, direct)}, false
		}
		return map[string]any{"ok": true, "data": ""}, false
	}
	total := end - start + 1
	texts := make([]string, total)
	batchSize := 4
	for offset := 0; offset < total; offset += batchSize {
		if err := ctx.Err(); err != nil {
			return nativeFailure(err), false
		}
		batchEnd := min(total, offset+batchSize)
		pages := make([]int, batchEnd-offset)
		for i := range pages {
			pages[i] = start + offset + i
		}
		batchTexts, finished, batchErr := ensureBatch(pages)
		if batchErr != nil {
			return nativeFailure(batchErr), false
		}
		if finished {
			return nil, true
		}
		for i, page := range pages {
			if pageText, ok := batchTexts[page]; ok {
				if pageText != nil {
					texts[offset+i] = pageText.String()
				}
				continue
			}
			text, textErr := worker.pageTextStringContext(workerCtx, page)
			if textErr != nil {
				return nativeFailure(textErr), false
			}
			texts[offset+i] = text
		}
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err), false
	}
	retain = true
	if perPage {
		return map[string]any{"ok": true, "data": nativeEncodeValue(texts, direct)}, false
	}
	parts := make([]string, 0, total)
	for _, text := range texts {
		if text != "" {
			parts = append(parts, text)
		}
	}
	return map[string]any{"ok": true, "data": strings.Join(parts, "\n")}, false
}

// execConcurrentOp 在指定隔离业务引擎上执行原生命令并统一处理参数准备、异常捕获与输出事务
// 入参: ctx 取消上下文, operation 隔离业务引擎, name 操作名称, fn 业务命令回调，nil时按name查表, args 调用参数, emit 进度回调, withOutput 是否启用输出提交与清理, direct 是否启用零反射直通
// 返回: map[string]any 执行结果, bool 是否成功完成
func (e *NativeEngine) execConcurrentOp(ctx context.Context, operation *businessEngine, name string, fn func([]platformValue) (any, error), args []any, emit func(any), withOutput, direct bool) (result map[string]any, ok bool) {
	defer func() {
		if failure := recover(); failure != nil {
			ok = false
			if err, isErr := failure.(error); isErr {
				result = nativeFailure(err)
			} else {
				result = nativeFailure(fmt.Errorf("%v", failure))
			}
		}
	}()
	if fn == nil {
		fn = operation.businessCommands()[name]
		if fn == nil {
			return nativeFailure(fmt.Errorf("unknown operation: %s", name)), false
		}
	}
	call := &nativeCall{engine: e, ctx: ctx, emit: emit}
	if withOutput {
		defer func() {
			if err := call.abort(); err != nil {
				ok = false
				if result == nil || result["ok"] == true {
					result = nativeFailure(err)
				} else {
					result["error"] = fmt.Sprintf("%v; cleanup: %v", result["error"], err)
				}
			}
		}()
	}
	prepared, err := call.prepare(name, append([]any(nil), args...))
	if err != nil {
		return nativeFailure(err), false
	}
	values := make([]platformValue, len(prepared))
	for i, arg := range prepared {
		values[i] = platformValueOf(arg)
	}
	data, err := operation.safeCall(fn, values)
	if err != nil {
		return nativeFailure(err), false
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err), false
	}
	result = nativeWrapResult(data, direct && !withOutput && !call.exporting && !call.batch)
	if withOutput {
		if err := call.finish(name, result); err != nil {
			return nativeFailure(err), false
		}
	}
	return result, true
}

// runConcurrentInspectOffice 在已登记的只读任务槽中直接检查未编辑外部Office源文档，不占用渲染空闲池且零副作用
// 入参: ctx 取消上下文, args 调用参数, emit 进度回调, current 主会话, pendingInspect 渐进导入引用计数对象，可为nil, doc 文档结构快照, sourceInput 原始Office随机输入源, sourceFormat 源格式, importedSigs 签名摘要副本, xlsxSheets 工作表分页摘要副本, ooxImport 导入选项副本, inspectCache 共享检视缓存, sourcePassword 源口令副本, sourceDecrypter 源证书私钥解密器, taskID 任务编号, direct 是否启用零反射直通
// 返回: map[string]any 检查结果
func (e *NativeEngine) runConcurrentInspectOffice(ctx context.Context, args []any, emit func(any), current *session, pendingInspect *pendingSource, doc *ofdgo.Document, sourceInput *ofdgo.Input, sourceFormat string, importedSigs []ofdgo.ImportedSignature, xlsxSheets []xlsxSheetSummary, ooxImport ofdgo.OOXImportOptions, inspectCache *ooxInspectCache, sourcePassword []byte, sourceDecrypter crypto.Decrypter, taskID uint64, direct bool) map[string]any {
	defer clear(sourcePassword)
	if pendingInspect != nil {
		defer pendingInspect.inspectWg.Done()
	}
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		e.endReadTask(taskID, current, nil, false)
	}()
	snap := &session{
		doc:                doc,
		sourceInput:        sourceInput,
		sourceFormat:       sourceFormat,
		sourceOOXImport:    ooxImport,
		importedSignatures: importedSigs,
		xlsxSheets:         xlsxSheets,
		ooxInspectCache:    inspectCache,
		ctx:                workerCtx,
	}
	operation := &businessEngine{
		runtime:         e.runtime,
		currentSession:  snap,
		sourcePassword:  sourcePassword,
		sourceDecrypter: sourceDecrypter,
		ctx:             workerCtx,
		resolveInput:    e.resolveInput,
		conversionPool:  e.conversionPool,
	}
	result, _ := e.execConcurrentOp(workerCtx, operation, "ofdgoInspectOfficeSource", nil, args, emit, false, direct)
	return result
}

// runConcurrentRead 在已登记的独立只读工作会话上并发执行查询，不排空并行渲染池
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, current 主会话, reused 预先弹出的空闲会话, syncGen 同步代数, taskID 任务编号, direct 是否启用零反射直通
// 返回: map[string]any 查询结果
func (e *NativeEngine) runConcurrentRead(ctx context.Context, name string, args []any, emit func(any), current, reused *session, syncGen, taskID uint64, direct bool) map[string]any {
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		if worker != nil {
			worker.ofdProtectedRead = false
			worker.ofdProtected = false
		}
		e.endReadTask(taskID, current, worker, retain)
	}()
	if name == "ofdgoOFDEntrySignatureProtected" && current != nil {
		e.renderMu.Lock()
		cachedRead := current.ofdProtectedRead
		cachedProt := current.ofdProtected
		e.renderMu.Unlock()
		if cachedRead {
			worker = reused
			retain = reused != nil
			return map[string]any{"ok": true, "data": map[string]any{"protected": cachedProt}}
		}
	}
	var err error
	worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
	if err != nil {
		return nativeFailure(err)
	}
	operation := &businessEngine{
		runtime:        e.runtime,
		currentSession: worker,
		ctx:            workerCtx,
		resolveInput:   e.resolveInput,
		conversionPool: e.conversionPool,
	}
	var result map[string]any
	result, retain = e.execConcurrentOp(workerCtx, operation, name, nil, args, emit, false, direct)
	if retain && name == "ofdgoOFDEntrySignatureProtected" && current != nil && worker.ofdProtectedRead && workerCtx.Err() == nil {
		e.renderMu.Lock()
		if e.activeSession == current && !current.ofdProtectedRead {
			current.ofdProtectedRead = true
			current.ofdProtected = worker.ofdProtected
		}
		e.renderMu.Unlock()
	}
	return result
}

// syncSessionState 在持有门控时同步原子页数、活跃会话指针与无会话并发操作使用的配置快照
func (e *NativeEngine) syncSessionState() {
	if e.currentSession != nil && e.currentSession.doc != nil {
		e.pageCount.Store(int64(len(e.currentSession.doc.Pages.Page)))
	} else {
		e.pageCount.Store(-1)
	}
	e.renderMu.Lock()
	e.activeSession = e.currentSession
	e.renderMu.Unlock()
	e.configMu.Lock()
	e.detachedCompat = e.compatibility
	e.detachedBatchKey = e.batchFontKey
	e.detachedBatchFS = e.batchFontFS
	e.detachedFontDirs = slices.Clone(e.fontDirs)
	e.configMu.Unlock()
}

// runDetachedCall 绕开会话门控并发执行与当前文档会话无关的转换、打包、字体、图像和格式探测操作
// 入参: ctx 取消上下文, name 命令名, args 调用参数, emit 进度回调, direct 是否启用零反射直通
// 返回: map[string]any 执行结果
func (e *NativeEngine) runDetachedCall(ctx context.Context, name string, args []any, emit func(any), direct bool) map[string]any {
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	e.configMu.RLock()
	if e.closedFlag.Load() {
		e.configMu.RUnlock()
		return nativeFailure(fmt.Errorf("native engine is closed"))
	}
	compat := e.detachedCompat
	batchKey := e.detachedBatchKey
	batchFS := e.detachedBatchFS
	fontDirs := slices.Clone(e.detachedFontDirs)
	e.saves.Add(1)
	e.configMu.RUnlock()
	stopTrack := e.trackActiveContext(ctx)
	e.ctxMu.Lock()
	e.saveSeq++
	saveID := e.saveSeq
	e.saveContexts[saveID] = ctx
	e.ctxMu.Unlock()
	defer func() {
		e.ctxMu.Lock()
		delete(e.saveContexts, saveID)
		e.ctxMu.Unlock()
		stopTrack()
		e.saves.Done()
	}()
	operation := &businessEngine{
		runtime:        e.runtime,
		ctx:            ctx,
		resolveInput:   e.resolveInput,
		conversionPool: e.conversionPool,
		compatibility:  compat,
		batchFontKey:   batchKey,
		batchFontFS:    batchFS,
		fontDirs:       fontDirs,
	}
	defer func() {
		if operation.batchFontKey != "" && operation.batchFontKey != batchKey {
			sharedBatchFonts.releaseOwner(operation, operation.batchFontKey)
		}
	}()
	withOutput := name == "ofdgoConvertFile" || name == "ofdgoPackFiles"
	result, _ := e.execConcurrentOp(ctx, operation, name, nil, args, emit, withOutput, direct)
	return result
}

// runMatchFontFiles 在独立只读工作会话上并发匹配文档所需字体文件
// 入参: ctx 取消上下文, filesArg 文件列表参数, fontInfos 字体诊断快照, current 主会话, reused 预先弹出的空闲会话, syncGen 同步代数, taskID 任务编号, direct 是否启用零反射直通
// 返回: map[string]any 匹配结果
func (e *NativeEngine) runMatchFontFiles(ctx context.Context, filesArg any, fontInfos []ofdgo.FontInfo, current, reused *session, syncGen, taskID uint64, direct bool) (result map[string]any) {
	defer func() {
		if failure := recover(); failure != nil {
			if err, ok := failure.(error); ok {
				result = nativeFailure(err)
			} else {
				result = nativeFailure(fmt.Errorf("%v", failure))
			}
		}
	}()
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		e.endBgTask(taskID, current, worker, retain, true)
	}()
	var err error
	worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
	if err != nil {
		return nativeFailure(err)
	}
	operation := &businessEngine{currentSession: worker, ctx: workerCtx}
	matched, err := operation.matchFontFilesWith(platformValueOf(filesArg), fontInfos)
	if err != nil {
		return nativeFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return nativeFailure(err)
	}
	retain = true
	return map[string]any{"ok": true, "data": nativeEncodeValue(matched, direct)}
}

// runConcurrentPrintOp 在引擎门控外并发访问已准备的打印文档快照，避免打印导出与纸面渲染互相锁死引擎
// 入参: ctx 取消上下文, name 打印操作名, args 调用参数, emit 进度回调, doc 打印文档快照, taskID 任务编号, direct 是否启用零反射直通
// 返回: map[string]any 打印结果
func (e *NativeEngine) runConcurrentPrintOp(ctx context.Context, name string, args []any, emit func(any), doc *ofdgo.PrintDocument, taskID uint64, direct bool) map[string]any {
	defer e.endBgTask(taskID, nil, nil, false, false)
	operation := &businessEngine{printDocument: doc, ctx: ctx}
	var fn func([]platformValue) (any, error)
	withOutput := false
	switch name {
	case "ofdgoPrintPDF":
		fn = operation.printPDF
		withOutput = true
	case "ofdgoPrintHTML":
		fn = operation.printHTML
		withOutput = true
	case "ofdgoPrintSide":
		fn = operation.printSide
	case "ofdgoPrintSideImage":
		fn = operation.printSideImage
	default:
		return nativeFailure(fmt.Errorf("unknown operation: %s", name))
	}
	result, _ := e.execConcurrentOp(ctx, operation, name, fn, args, emit, withOutput, direct)
	return result
}

// runConcurrentExport 在已登记的独立只读工作会话上并发执行导出，避免长耗时导出阻塞翻页
// 入参: ctx 取消上下文, name 操作名称, args 调用参数, emit 进度回调, current 主会话, reused 预先弹出的空闲会话, versionWorker 版本导出独立会话, syncGen 同步代数, taskID 任务编号, canRetain 结束后是否可归还空闲池, compat 兼容选项, sourcePassword 源口令副本, sourceDecrypter 源证书私钥解密器, sourceCertificate 源证书DER副本, editorPassword 编辑器保存口令副本, editorEncryptionSet 编辑器是否显式配置加密策略, direct 是否启用零反射直通
// 返回: map[string]any 导出结果
func (e *NativeEngine) runConcurrentExport(ctx context.Context, name string, args []any, emit func(any), current, reused, versionWorker *session, syncGen, taskID uint64, canRetain bool, compat ofdgo.CompatibilityOptions, sourcePassword []byte, sourceDecrypter crypto.Decrypter, sourceCertificate []byte, editorPassword []byte, editorEncryptionSet bool, direct bool) map[string]any {
	defer clear(sourcePassword)
	defer clear(editorPassword)
	var worker *session
	retain := false
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer func() {
		workerCancel()
		if worker != nil {
			worker.sourceInput = nil
			worker.sourceFormat = ""
			worker.sourceFontFS = nil
			worker.sourceFontNames = nil
			worker.sourceSkipHiddenSlides = false
			worker.sourceOOXImport = ofdgo.OOXImportOptions{}
			worker.sourceEncryptedCert = false
			worker.sourceCertReencrypt = false
			worker.editorEncryptionSet = false
			worker.xlsxSheets = nil
			worker.ooxInspectCache = nil
			worker.editing = false
			worker.editor = nil
		}
		e.endBgTask(taskID, current, worker, retain && canRetain, true)
	}()
	if versionWorker != nil {
		worker = versionWorker
		worker.ctx = workerCtx
	} else {
		var err error
		worker, err = e.prepareWorker(workerCtx, current, reused, syncGen)
		if err != nil {
			return nativeFailure(err)
		}
		e.forkMu.Lock()
		worker.sourceInput = current.sourceInput
		worker.sourceFormat = current.sourceFormat
		worker.sourceFontFS = current.sourceFontFS
		worker.sourceFontNames = current.sourceFontNames
		worker.sourceSkipHiddenSlides = current.sourceSkipHiddenSlides
		worker.sourceOOXImport = cloneWebUIOOXImportOptions(current.sourceOOXImport)
		worker.sourceEncryptedCert = current.sourceEncryptedCert
		worker.sourceCertReencrypt = current.sourceCertReencrypt
		worker.editorEncryptionSet = current.editorEncryptionSet
		worker.xlsxSheets = slices.Clone(current.xlsxSheets)
		worker.ooxInspectCache = current.ooxInspectCache
		worker.editing = current.editing
		worker.editor = current.editor
		e.forkMu.Unlock()
	}
	operation := &businessEngine{
		runtime:             e.runtime,
		currentSession:      worker,
		sourcePassword:      sourcePassword,
		sourceDecrypter:     sourceDecrypter,
		sourceCertificate:   sourceCertificate,
		editorPassword:      editorPassword,
		editorEncryptionSet: editorEncryptionSet,
		ctx:                 workerCtx,
		resolveInput:        e.resolveInput,
		loadFont:            e.loadFont,
		conversionPool:      e.conversionPool,
		compatibility:       compat,
		fontDirs:            e.fontDirs,
	}
	var result map[string]any
	result, retain = e.execConcurrentOp(workerCtx, operation, name, nil, args, emit, true, direct)
	return result
}

// prepareRender 同步当前编辑页面的图元标识，仅短持编辑器只读锁避免阻塞全局渲染状态
// 入参: operation 只读任务, index 页面索引
// 返回: error 页面或取消错误
func (e *NativeEngine) prepareRender(operation *businessEngine, index int) error {
	e.editorReadMu.Lock()
	defer e.editorReadMu.Unlock()
	page, err := operation.currentEditor.PageContext(operation.operationContext(), index)
	if err != nil {
		return err
	}
	return operation.syncEditorPageIDs(index, page)
}

// renderObjectsLite 读取编辑态轻量拾取热区，仅短持editorReadMu提取PageHitObjectsContext摘要
// 入参: operation 只读任务, editor 当前编辑器快照, index 页面索引
// 返回: []any 轻量图元信息, error 提取错误
func (e *NativeEngine) renderObjectsLite(operation *businessEngine, editor *ofdgo.Editor, index int) ([]any, error) {
	operation.currentEditor = editor
	operation.editorLock = &e.editorReadMu
	defer func() { operation.editorLock = nil }()
	return operation.editorObjectsLite(index)
}

// renderObjects 读取编辑图元信息，将耗时文本与几何计算移出全局锁，仅短持editorReadMu访问编辑器元数据
// 入参: operation 只读任务, editor 当前编辑器快照, index 页面索引
// 返回: []any 图元信息, error 提取错误
func (e *NativeEngine) renderObjects(operation *businessEngine, editor *ofdgo.Editor, index int) ([]any, error) {
	text, err := operation.currentSession.pageText(index)
	if err != nil {
		return nil, err
	}
	operation.currentEditor = editor
	operation.editorLock = &e.editorReadMu
	defer func() { operation.editorLock = nil }()
	return operation.editorObjects(index, text)
}

// activeContext 返回当前活跃且未取消的操作上下文，无活跃请求时返回后台上下文
// 返回: context.Context 活跃上下文
func (e *NativeEngine) activeContext() context.Context {
	e.ctxMu.Lock()
	defer e.ctxMu.Unlock()
	var fallback context.Context
	if e.ctx != nil {
		if e.ctx.Err() == nil {
			return e.ctx
		}
		fallback = e.ctx
	}
	if e.sourceCtx != nil {
		if e.sourceCtx.Err() == nil {
			return e.sourceCtx
		}
		if fallback == nil {
			fallback = e.sourceCtx
		}
	}
	for _, ctx := range e.renderContexts {
		if ctx != nil {
			if ctx.Err() == nil {
				return ctx
			}
			if fallback == nil {
				fallback = ctx
			}
		}
	}
	for _, ctx := range e.saveContexts {
		if ctx != nil {
			if ctx.Err() == nil {
				return ctx
			}
			if fallback == nil {
				fallback = ctx
			}
		}
	}
	if fallback != nil {
		return fallback
	}
	return context.Background()
}

// readerContextErr 采用原子无锁快路检查当前串行操作、并行页面渲染与后台保存的取消状态
// 返回: error 取消错误
func (e *NativeEngine) readerContextErr() error {
	if e.canceledCount.Load() == 0 {
		return nil
	}
	e.ctxMu.Lock()
	defer e.ctxMu.Unlock()
	var canceled error
	if e.ctx != nil {
		err := e.ctx.Err()
		if err == nil {
			return nil
		}
		canceled = err
	}
	if e.sourceCtx != nil {
		err := e.sourceCtx.Err()
		if err == nil {
			return nil
		}
		canceled = err
	}
	for _, ctx := range e.renderContexts {
		err := ctx.Err()
		if err == nil {
			return nil
		}
		canceled = err
	}
	for _, ctx := range e.saveContexts {
		err := ctx.Err()
		if err == nil {
			return nil
		}
		canceled = err
	}
	return canceled
}

// resolveNativeInput 解析原生二进制或授权句柄并包装分块取消读取器
// 入参: ctx 调用上下文, value 输入字节或授权描述, bindContext 是否绑定本次请求上下文
// 返回: io.ReaderAt 随机读取器, int64 数据大小, error 授权或读取错误
func (e *NativeEngine) resolveNativeInput(ctx context.Context, value any, bindContext bool) (io.ReaderAt, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if p, ok := value.(platformValue); ok {
		value = p.value
	}
	var bound context.Context
	if bindContext {
		bound = ctx
	}
	if data, ok := value.([]byte); ok {
		return nativeReader{engine: e, ctx: bound, input: bytes.NewReader(data)}, int64(len(data)), nil
	}
	descriptor, ok := value.(map[string]any)
	if !ok {
		return nil, 0, fmt.Errorf("expected bytes or nativeFile descriptor")
	}
	token, ok := descriptor["nativeFile"].(string)
	if !ok || token == "" || e.Resolve == nil {
		return nil, 0, fmt.Errorf("unauthorized native file")
	}
	input, size, err := e.Resolve(token)
	if err != nil {
		return nil, 0, err
	}
	if input == nil || size < 0 {
		return nil, 0, fmt.Errorf("invalid native file input")
	}
	return nativeReader{engine: e, ctx: bound, input: input}, size, nil
}

// readBytes 分块读取完整资源并检查取消状态
// 入参: ctx 调用上下文, value 资源参数
// 返回: []byte 资源数据, error 读取错误
func (e *NativeEngine) readBytes(ctx context.Context, value any) ([]byte, error) {
	input, size, err := e.resolveNativeInput(ctx, value, true)
	if err != nil {
		return nil, err
	}
	if size > int64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("resource exceeds address space")
	}
	output := make([]byte, int(size))
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := int(min(int64(256<<10), size-offset))
		got, err := input.ReadAt(output[int(offset):int(offset)+n], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if got != n {
			return nil, io.ErrUnexpectedEOF
		}
		offset += int64(got)
	}
	return output, nil
}

// acquire 按优先级与估算工作集字节申请交互式渲染内存额度，单页超限时允许在空闲态独占执行
// 入参: ctx 取消上下文, priority 调度优先级, need 估算字节数
// 返回: func() 幂等释放函数, error 取消错误
func (b *renderMemoryBudget) acquire(ctx context.Context, priority int, need int64) (func(), error) {
	if b == nil || need <= 0 {
		return func() {}, ctx.Err()
	}
	b.mu.Lock()
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	if b.canGrantDirectLocked(priority, need) {
		for _, w := range b.waiters {
			w.skips++
		}
		b.used += need
		b.active++
		b.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { b.release(need) }) }, nil
	}
	b.nextSeq++
	waiter := &renderBudgetWaiter{priority: priority, seq: b.nextSeq, need: need, ready: make(chan struct{})}
	b.insertWaiterLocked(waiter)
	b.dispatchLocked()
	if waiter.granted {
		b.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { b.release(need) }) }, nil
	}
	b.mu.Unlock()
	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			b.release(need)
			return nil, err
		}
		var once sync.Once
		return func() { once.Do(func() { b.release(need) }) }, nil
	case <-ctx.Done():
		b.mu.Lock()
		if waiter.granted {
			b.releaseLocked(need)
		} else {
			b.removeWaiterLocked(waiter)
			b.dispatchLocked()
		}
		b.mu.Unlock()
		return nil, ctx.Err()
	}
}

// canGrantDirectLocked 判断当前请求是否可直接跳过未饥饿的低优等待者立即获得内存预算
// 入参: priority 调度优先级, need 估算字节数
// 返回: bool 是否可直接准入
func (b *renderMemoryBudget) canGrantDirectLocked(priority int, need int64) bool {
	if b.active > 0 && b.used+need > b.limit {
		return false
	}
	for _, w := range b.waiters {
		if w.skips >= renderBudgetMaxSkips || w.priority <= priority {
			return false
		}
	}
	return true
}

// insertWaiterLocked 按优先级升序与序号升序插入内存预算等待节点
// 入参: waiter 等待节点
func (b *renderMemoryBudget) insertWaiterLocked(waiter *renderBudgetWaiter) {
	pos := len(b.waiters)
	for i, item := range b.waiters {
		if waiter.priority < item.priority || (waiter.priority == item.priority && waiter.seq < item.seq) {
			pos = i
			break
		}
	}
	b.waiters = append(b.waiters, nil)
	copy(b.waiters[pos+1:], b.waiters[pos:])
	b.waiters[pos] = waiter
}

// removeWaiterLocked 从等待队列移除指定内存预算等待节点
// 入参: waiter 等待节点
func (b *renderMemoryBudget) removeWaiterLocked(waiter *renderBudgetWaiter) {
	for i, item := range b.waiters {
		if item == waiter {
			copy(b.waiters[i:], b.waiters[i+1:])
			b.waiters[len(b.waiters)-1] = nil
			b.waiters = b.waiters[:len(b.waiters)-1]
			return
		}
	}
}

// grantWaiterAtLocked 在持锁状态下批准并唤醒指定下标的等待请求
// 入参: idx 等待队列下标
func (b *renderMemoryBudget) grantWaiterAtLocked(idx int) {
	next := b.waiters[idx]
	copy(b.waiters[idx:], b.waiters[idx+1:])
	b.waiters[len(b.waiters)-1] = nil
	b.waiters = b.waiters[:len(b.waiters)-1]
	next.granted = true
	b.used += next.need
	b.active++
	close(next.ready)
}

// release 归还交互式渲染内存额度并唤醒可执行的等待请求
// 入参: need 归还字节数
func (b *renderMemoryBudget) release(need int64) {
	b.mu.Lock()
	b.releaseLocked(need)
	b.mu.Unlock()
}

// releaseLocked 在持锁状态下归还内存额度并分发剩余额度
// 入参: need 归还字节数
func (b *renderMemoryBudget) releaseLocked(need int64) {
	b.used = max(0, b.used-need)
	if b.active > 0 {
		b.active--
	}
	b.dispatchLocked()
}

// dispatchLocked 在持锁状态下按优先级与防饥饿规则唤醒满足内存预算的等待者
func (b *renderMemoryBudget) dispatchLocked() {
	for len(b.waiters) > 0 {
		starvedIdx := -1
		for i, w := range b.waiters {
			if w.skips >= renderBudgetMaxSkips {
				if starvedIdx < 0 || w.seq < b.waiters[starvedIdx].seq {
					starvedIdx = i
				}
			}
		}
		if starvedIdx >= 0 {
			next := b.waiters[starvedIdx]
			if b.active > 0 && b.used+next.need > b.limit {
				return
			}
			b.grantWaiterAtLocked(starvedIdx)
			continue
		}
		granted := false
		headPriority := b.waiters[0].priority
		for i, next := range b.waiters {
			if next.priority > headPriority {
				break
			}
			if b.active == 0 || b.used+next.need <= b.limit {
				for j := 0; j < i; j++ {
					b.waiters[j].skips++
				}
				b.grantWaiterAtLocked(i)
				granted = true
				break
			}
		}
		if !granted {
			return
		}
	}
}

// acquire 按优先级申请并行渲染槽位，支持上下文取消
// 入参: ctx 取消上下文, priority 调度优先级
// 返回: func() 槽位释放函数, error 取消错误
func (l *renderLimiter) acquire(ctx context.Context, priority int) (func(), error) {
	isLow := priority >= renderPriorityPreview
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	if l.canGrantLocked(priority) {
		l.active++
		if isLow {
			l.activeLow++
		}
		l.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { l.release(isLow) }) }, nil
	}
	l.nextSeq++
	waiter := &renderWaiter{priority: priority, seq: l.nextSeq, ready: make(chan struct{})}
	l.insertWaiterLocked(waiter)
	l.mu.Unlock()
	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			l.release(isLow)
			return nil, err
		}
		var once sync.Once
		return func() { once.Do(func() { l.release(isLow) }) }, nil
	case <-ctx.Done():
		l.mu.Lock()
		if waiter.granted {
			l.releaseLocked(isLow)
		} else {
			l.removeWaiterLocked(waiter)
			l.dispatchLocked()
		}
		l.mu.Unlock()
		return nil, ctx.Err()
	}
}

// canGrantLocked 判断当前是否可直接为指定优先级分配槽位
// 入参: priority 调度优先级
// 返回: bool 是否可立即分配
func (l *renderLimiter) canGrantLocked(priority int) bool {
	if l.active >= l.limit {
		return false
	}
	if len(l.waiters) > 0 && l.waiters[0].priority < priority {
		return false
	}
	if priority >= renderPriorityPreview && l.activeLow >= l.lowLimit {
		return false
	}
	return true
}

// insertWaiterLocked 按优先级升序及同优先级先进先出顺序插入等待队列
// 入参: waiter 等待节点
func (l *renderLimiter) insertWaiterLocked(waiter *renderWaiter) {
	pos := len(l.waiters)
	for i, item := range l.waiters {
		if waiter.priority < item.priority || (waiter.priority == item.priority && waiter.seq < item.seq) {
			pos = i
			break
		}
	}
	l.waiters = append(l.waiters, nil)
	copy(l.waiters[pos+1:], l.waiters[pos:])
	l.waiters[pos] = waiter
}

// removeWaiterLocked 从等待队列中移除指定等待节点
// 入参: waiter 等待节点
func (l *renderLimiter) removeWaiterLocked(waiter *renderWaiter) {
	for i, item := range l.waiters {
		if item == waiter {
			copy(l.waiters[i:], l.waiters[i+1:])
			l.waiters[len(l.waiters)-1] = nil
			l.waiters = l.waiters[:len(l.waiters)-1]
			return
		}
	}
}

// release 归还渲染槽位并唤醒队列中优先级最高的等待者
// 入参: isLow 是否为低优槽位
func (l *renderLimiter) release(isLow bool) {
	l.mu.Lock()
	l.releaseLocked(isLow)
	l.mu.Unlock()
}

// releaseLocked 在持锁状态下归还渲染槽位并分发空闲槽位
// 入参: isLow 是否为低优槽位
func (l *renderLimiter) releaseLocked(isLow bool) {
	l.active--
	if isLow {
		l.activeLow--
	}
	l.dispatchLocked()
}

// dispatchLocked 在持锁状态下按优先级唤醒可执行的等待者
func (l *renderLimiter) dispatchLocked() {
	for len(l.waiters) > 0 && l.active < l.limit {
		next := l.waiters[0]
		isLow := next.priority >= renderPriorityPreview
		if isLow && l.activeLow >= l.lowLimit {
			break
		}
		copy(l.waiters, l.waiters[1:])
		l.waiters[len(l.waiters)-1] = nil
		l.waiters = l.waiters[:len(l.waiters)-1]
		next.granted = true
		l.active++
		if isLow {
			l.activeLow++
		}
		close(next.ready)
	}
}

// ReadAt 分块传递取消检查，宿主ReadAt自身阻塞时由宿主控制超时
// 入参: data 目标切片, offset 读取偏移
// 返回: int 读取字节数, error 读取或取消错误
func (r nativeReader) ReadAt(data []byte, offset int64) (int, error) {
	total := 0
	for len(data) > 0 {
		if err := r.contextErr(); err != nil {
			return total, err
		}
		n := min(len(data), 256<<10)
		got, err := r.input.ReadAt(data[:n], offset)
		total += got
		if err != nil {
			return total, err
		}
		if got != n {
			return total, io.ErrUnexpectedEOF
		}
		data, offset = data[n:], offset+int64(n)
	}
	return total, nil
}

// contextErr 返回当前读取应响应的取消状态
// 返回: error 取消错误
func (r nativeReader) contextErr() error {
	if r.ctx != nil {
		return r.ctx.Err()
	}
	return r.engine.readerContextErr()
}

// event 发送标准worker进度
// 入参: value 进度事件内容
func (c *nativeCall) event(value map[string]any) {
	if c.emit != nil {
		c.emit(value)
	}
}

// checkpoint 检查操作取消
// 入参: _ 回调参数（忽略）
// 返回: any 空结果, error 取消错误
func (c *nativeCall) checkpoint(_ ...any) (any, error) { return nil, c.ctx.Err() }

// progress 创建标准进度回调
// 入参: kind 事件类型, stage 阶段名, phased 是否包含子阶段
// 返回: nativeCallback 进度回调函数
func (c *nativeCall) progress(kind, stage string, phased bool) nativeCallback {
	return func(args ...any) (any, error) {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		event := map[string]any{"type": kind}
		if stage != "" {
			event["stage"] = stage
		}
		if phased {
			event["phase"], event["completed"], event["total"] = args[0], args[1], args[2]
		} else {
			event["completed"], event["total"] = args[0], args[1]
		}
		c.event(event)
		return nil, c.ctx.Err()
	}
}

// readCallback 创建有界随机读取回调
// 入参: value 输入源参数
// 返回: nativeCallback 读取回调, int64 数据大小, error 授权或读取错误
func (c *nativeCall) readCallback(value any) (nativeCallback, int64, error) {
	input, size, err := c.engine.resolveNativeInput(c.ctx, value, true)
	if err != nil {
		return nil, 0, err
	}
	return func(args ...any) (any, error) {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		offset, n := int64(platformValueOf(args[0]).Float()), platformValueOf(args[1]).Int()
		if offset < 0 || n < 0 || n > 256<<10 || offset > size || int64(n) > size-offset {
			return nil, fmt.Errorf("invalid native read range")
		}
		data := make([]byte, n)
		got, err := input.ReadAt(data, offset)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if got != n {
			return nil, io.ErrUnexpectedEOF
		}
		return data, nil
	}, size, nil
}

// write 写出数据块
// 入参: args 输出字节参数
// 返回: any 空结果, error 写入或取消错误
func (c *nativeCall) write(args ...any) (any, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	value := platformValueOf(args[0])
	data, ok := value.value.([]byte)
	if !ok {
		return nil, fmt.Errorf("expected output bytes")
	}
	var writer io.Writer = &c.buffer
	if c.output != nil {
		writer = c.output
	}
	n, err := writer.Write(data)
	c.size += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return nil, err
}

// open 创建宿主输出，目标只交给授权hook解释
// 入参: name 输出条目名
// 返回: error 打开错误
func (c *nativeCall) open(name string) error {
	c.currentName = name
	c.buffer.Reset()
	if c.destination == nil {
		return nil
	}
	if c.engine.OpenWriter == nil {
		return fmt.Errorf("native output resolver is not configured")
	}
	var err error
	c.output, err = c.engine.OpenWriter(c.ctx, c.destination, name)
	if err == nil && c.output == nil {
		return fmt.Errorf("native output resolver returned nil")
	}
	return err
}

// boundary 处理批量输出文件边界
// 入参: args 动作与文件名参数
// 返回: any 空结果, error 边界处理错误
func (c *nativeCall) boundary(args ...any) (any, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	action, name := args[0].(string), args[1].(string)
	if action == "open" {
		if c.paged {
			name = c.base + "/" + name
		} else {
			name = c.base + "." + c.extension
		}
		return nil, c.open(name)
	}
	file := map[string]any{"name": c.currentName, "mime": c.mime}
	if c.output != nil {
		output := c.output
		c.output = nil
		if err := output.Close(); err != nil {
			return nil, err
		}
		if c.archive {
			committed, ok := output.(NativeCommittedOutput)
			if !ok {
				return nil, fmt.Errorf("native output does not support archive reading")
			}
			descriptor, err := committed.CommittedFile()
			if err != nil {
				return nil, err
			}
			file["file"] = descriptor
		}
	} else {
		file["file"] = append([]byte(nil), c.buffer.Bytes()...)
	}
	c.files = append(c.files, file)
	c.buffer.Reset()
	return nil, nil
}

// font 按需请求授权字体
// 入参: args 字体名称参数
// 返回: any 字体字节数据, error 读取错误
func (c *nativeCall) font(args ...any) (any, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if c.engine.LoadFont == nil {
		return nil, fmt.Errorf("native font resolver is not configured")
	}
	return c.engine.LoadFont(c.ctx, args[0].(string))
}

// fileCallback 逐个读取图片或附件
// 入参: files 文件描述数组
// 返回: nativeCallback 文件读取回调
func (c *nativeCall) fileCallback(files platformValue) nativeCallback {
	return func(args ...any) (any, error) {
		data, err := c.engine.readBytes(c.ctx, files.Index(platformValueOf(args[0]).Int()).value)
		if err != nil {
			return nil, err
		}
		return map[string]any{"bytes": data}, nil
	}
}

// prepare 将worker输入转换为共用业务参数
// 入参: name 操作名, args 原始调用参数
// 返回: []any 转换后的业务参数, error 参数校验或准备错误
func (c *nativeCall) prepare(name string, args []any) ([]any, error) {
	checkpoint := nativeCallback(c.checkpoint)
	write := nativeCallback(c.write)
	switch name {
	case "ofdgoDetectFormat":
		if len(args) != 1 {
			return nil, fmt.Errorf("missing detection input")
		}
		read, size, err := c.readCallback(args[0])
		return []any{read, size, checkpoint}, err
	case "ofdgoConvertFile":
		if len(args) != 4 {
			return nil, fmt.Errorf("missing conversion input")
		}
		read, size, err := c.readCallback(args[0])
		if err != nil {
			return nil, err
		}
		c.destination, c.batch = args[3], true
		options := platformValueOf(args[1])
		archive := options.Get("archive")
		c.archive = archive.Type() == platformTypeBoolean && archive.Bool()
		c.base = nativeOutputBase(options.Get("base"))
		f, ok := lookupOutputFormat(options.Get("format").String())
		if !ok {
			return nil, fmt.Errorf("unsupported conversion format")
		}
		c.mime = f.MIME
		c.extension, c.paged = f.Extension, f.Paged
		if c.destination != nil {
			if c.engine.ReserveOutput == nil || c.engine.CleanupOutput == nil {
				return nil, fmt.Errorf("batch destination requires reservation and cleanup hooks")
			}
			target, err := c.engine.ReserveOutput(c.ctx, NativeOutputRequest{Destination: c.destination, Base: c.base, Extension: c.extension, MIME: c.mime, Paged: c.paged})
			if err != nil {
				return nil, err
			}
			c.reserved = &target
			if target.Destination == nil || target.Base == "" || target.Name == "" || nativeOutputBase(platformValueOf(target.Base)) != target.Base {
				return nil, fmt.Errorf("invalid reserved output target")
			}
			c.destination, c.base = target.Destination, target.Base
			c.event(map[string]any{"type": "output", "name": target.Name})
		}
		return []any{read, size, args[1], write, c.progress("conversion", "", true), nativeCallback(c.boundary), checkpoint, args[2], nativeCallback(c.font)}, nil
	case "ofdgoConvertBatch":
		if len(args) < 2 {
			return nil, fmt.Errorf("missing batch conversion arguments")
		}
		onDone := nativeCallback(func(values ...any) (any, error) {
			if err := c.ctx.Err(); err != nil {
				return nil, err
			}
			event := map[string]any{"type": "conversion", "phase": "batch", "completed": values[0], "total": values[1]}
			if len(values) > 2 {
				event["index"] = values[2]
			}
			if len(values) > 3 {
				event["name"] = values[3]
			}
			if len(values) > 4 && values[4] != "" {
				event["error"] = values[4]
			}
			c.event(event)
			return nil, c.ctx.Err()
		})
		var fontsArg any
		if len(args) > 2 {
			fontsArg = args[2]
		}
		return []any{args[0], args[1], fontsArg, onDone, checkpoint, nativeCallback(c.font)}, nil
	case "ofdgoPackFiles":
		if len(args) != 3 {
			return nil, fmt.Errorf("missing archive input")
		}
		entries := platformValueOf(args[0])
		metadata := make([]any, entries.Length())
		readers := make([]nativeCallback, entries.Length())
		for i := range readers {
			entry := entries.Index(i)
			read, size, err := c.readCallback(entry.Get("file").value)
			if err != nil {
				return nil, err
			}
			readers[i] = read
			metadata[i] = map[string]any{"name": entry.Get("name").String(), "size": size}
		}
		c.destination, c.exporting = args[1], true
		if err := c.open(""); err != nil {
			return nil, err
		}
		progress := nativeCallback(func(values ...any) (any, error) {
			c.event(map[string]any{"type": "conversion", "phase": "pack", "completed": values[0], "total": values[1]})
			return nil, c.ctx.Err()
		})
		return []any{metadata, nativeCallback(func(values ...any) (any, error) { return readers[platformValueOf(values[0]).Int()], nil }), write, progress, checkpoint, args[2]}, nil
	case "ofdgoChangeAttachment":
		if len(args) > 3 && (args[0] == "add" || args[0] == "replace") {
			args[3] = c.fileCallback(platformValueOf(args[3]))
		}
	case "ofdgoChangeResource":
		if len(args) > 4 && (args[0] == "add" || args[0] == "replace") {
			data, err := c.engine.readBytes(c.ctx, args[4])
			if err != nil {
				return nil, err
			}
			args[4] = data
		}
	case "ofdgoImportImages":
		if len(args) != 5 {
			return nil, fmt.Errorf("missing image import input")
		}
		files := platformValueOf(args[0])
		names := make([]any, files.Length())
		for i := range names {
			names[i] = files.Index(i).Get("name").String()
		}
		args[0] = names
		args = append(args, c.fileCallback(files))
	}
	switch name {
	case "ofdgoResources", "ofdgoPrepareSave", "ofdgoPagesText":
		return append(args, checkpoint), nil
	case "ofdgoImportPages", "ofdgoImportDocuments", "ofdgoImportPagesFromInput", "ofdgoImportDocumentsFromInput", "ofdgoImportImages":
		return append(args, c.progress("import", "", true)), nil
	case "ofdgoProcessFonts":
		return append(args, c.progress("fonts", "", true)), nil
	case "ofdgoOpenSource":
		return append(args, c.progress("conversion", "", true), nativeCallback(c.font)), nil
	case "ofdgoExportImages", "ofdgoExportPage", "ofdgoExportDocument", "ofdgoExportAttachment", "ofdgoExportResource", "ofdgoExportMedia", "ofdgoExportVersion", "ofdgoSaveDocument", "ofdgoSaveSigned", "ofdgoPrintPDF", "ofdgoPrintHTML":
		if len(args) == 0 {
			return nil, fmt.Errorf("missing output arguments")
		}
		c.destination, c.exporting = args[len(args)-1], true
		args = slices.Clone(args[:len(args)-1])
		if err := c.open(""); err != nil {
			return nil, err
		}
		saving := name == "ofdgoSaveDocument" || name == "ofdgoSaveSigned"
		var indices, compression any
		if (name == "ofdgoSaveDocument" && len(args) > 0) || (name == "ofdgoExportVersion" && len(args) > 1) {
			if m, ok := args[len(args)-1].(map[string]any); ok && (m["mode"] != nil || m["compression"] != nil || m["contentMode"] != nil || m["dpi"] != nil || m["keepPassword"] != nil || m["outputPassword"] != nil || hasOOXOpenOption(platformValueOf(m))) {
				compression = m
				args = args[:len(args)-1]
			}
		}
		if saving {
			if len(args) == 0 {
				return nil, fmt.Errorf("missing save page selection")
			}
			indices, args = args[0], args[1:]
		}
		args = append(args, write)
		if name == "ofdgoExportDocument" {
			args = append(args, c.progress("export", "pages", false))
		}
		if name == "ofdgoExportVersion" {
			if compression == nil {
				compression = map[string]any{"mode": 0}
			}
			args = append(args, c.progress("export", "prepare", true), compression, checkpoint)
		}
		if name == "ofdgoPrintPDF" || name == "ofdgoPrintHTML" {
			args = append(args, checkpoint)
		}
		if saving {
			args = append(args, c.progress("export", "prepare", true))
			if compression != nil {
				args = append(args, indices, compression, checkpoint)
			} else if indices != nil {
				args = append(args, indices)
			}
		} else if name == "ofdgoExportPage" || name == "ofdgoExportDocument" {
			args = append(args, checkpoint)
		} else if name != "ofdgoPrintPDF" && name != "ofdgoPrintHTML" && name != "ofdgoExportVersion" {
			for _, arg := range args {
				if m, ok := arg.(map[string]any); ok && m["mode"] != nil {
					args = append(args, checkpoint)
					break
				}
			}
		}
	}
	return args, nil
}

// finish 完成输出并保留原生字节
// 入参: name 操作名, result 操作响应映射
// 返回: error 提交或关闭错误
func (c *nativeCall) finish(name string, result map[string]any) error {
	if !c.exporting && !c.batch {
		return nil
	}
	data, ok := result["data"].(map[string]any)
	if !ok {
		return fmt.Errorf("invalid output result")
	}
	if c.batch {
		if data["unchanged"] == true && c.size == 0 {
			c.files = []any{}
			if err := c.abort(); err != nil {
				return err
			}
		}
		data["files"] = c.files
	} else if c.output != nil {
		if err := c.output.Close(); err != nil {
			return err
		}
		c.output = nil
	} else {
		data["blob"] = c.buffer.Bytes()
		c.buffer = bytes.Buffer{}
	}
	data["size"] = c.size
	c.committed = true
	if c.exporting && name != "ofdgoExportMedia" && name != "ofdgoPackFiles" && name != "ofdgoPrintPDF" && name != "ofdgoPrintHTML" {
		c.event(map[string]any{"type": "export", "stage": "save"})
	}
	return nil
}

// abort 失败时释放尚未提交的宿主输出，支持可选Abort回滚
// 返回: error 回滚或清理错误
func (c *nativeCall) abort() error {
	var err error
	if c.output != nil {
		if output, ok := c.output.(interface{ Abort() error }); ok {
			err = output.Abort()
		} else {
			err = c.output.Close()
		}
		c.output = nil
	}
	if c.reserved != nil && !c.committed {
		target := *c.reserved
		c.reserved = nil
		err = errors.Join(err, c.engine.CleanupOutput(context.WithoutCancel(c.ctx), target))
	}
	return err
}

// Type 返回协议参数类型
// 返回: int 参数类型标识
func (v platformValue) Type() int {
	switch v.value.(type) {
	case nil:
		return platformTypeNull
	case platformUndefinedType:
		return platformTypeUndefined
	case string:
		return platformTypeString
	case bool:
		return platformTypeBoolean
	case nativeCallback:
		return platformTypeFunction
	case float64, float32, int, int64, uint64, json.Number:
		return platformTypeNumber
	default:
		return platformTypeObject
	}
}

// IsNull 检查显式空参数
// 返回: bool 是否为null
func (v platformValue) IsNull() bool { return v.value == nil }

// IsUndefined 检查缺省或未定义参数
// 返回: bool 是否未定义
func (v platformValue) IsUndefined() bool {
	_, ok := v.value.(platformUndefinedType)
	return ok
}

// String 读取字符串
// 返回: string 字符串文本
func (v platformValue) String() string {
	switch v.value.(type) {
	case nil:
		return "<null>"
	case platformUndefinedType:
		return "<undefined>"
	}
	return fmt.Sprint(v.value)
}

// Bool 读取布尔参数
// 返回: bool 布尔值
func (v platformValue) Bool() bool {
	b, ok := v.value.(bool)
	if !ok {
		panic("expected boolean")
	}
	return b
}

// Float 读取数值参数
// 返回: float64 浮点数值
func (v platformValue) Float() float64 {
	switch n := v.value.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			panic(err)
		}
		return f
	default:
		panic("expected number")
	}
}

// Int 读取整数参数
// 返回: int 整数值
func (v platformValue) Int() int { return int(v.Float()) }

// Get 读取对象字段，键不存在时返回未定义参数
// 入参: key 字段名
// 返回: platformValue 字段值
func (v platformValue) Get(key string) platformValue {
	if m, ok := v.value.(map[string]any); ok {
		item, exists := m[key]
		if !exists {
			return platformUndefined()
		}
		return platformValueOf(item)
	}
	if key == "length" || key == "byteLength" {
		return platformValueOf(v.Length())
	}
	return platformUndefined()
}

// Length 读取数组或字符串长度，常用切片走免反射快路
// 返回: int 元素数量
func (v platformValue) Length() int {
	switch s := v.value.(type) {
	case nil, platformUndefinedType:
		return 0
	case []any:
		return len(s)
	case []string:
		return len(s)
	case []byte:
		return len(s)
	case string:
		return len(s)
	case []int:
		return len(s)
	case []float64:
		return len(s)
	}
	return reflect.ValueOf(v.value).Len()
}

// Index 读取数组元素，常用切片走免反射快路
// 入参: i 元素索引
// 返回: platformValue 数组元素值
func (v platformValue) Index(i int) platformValue {
	switch s := v.value.(type) {
	case []any:
		return platformValueOf(s[i])
	case []string:
		return platformValueOf(s[i])
	case []int:
		return platformValueOf(s[i])
	case []float64:
		return platformValueOf(s[i])
	}
	return platformValueOf(reflect.ValueOf(v.value).Index(i).Interface())
}

// Invoke 调用宿主函数
// 入参: args 调用参数
// 返回: platformValue 回调返回值
func (v platformValue) Invoke(args ...any) platformValue {
	result, err := invokePlatform(v, args...)
	if err != nil {
		panic(err)
	}
	return result
}

// inputFromValue 读取宿主授权的随机读取源
// 入参: value 输入源参数
// 返回: *ofdgo.Input 文档输入源, error 读取错误
func (e *businessEngine) inputFromValue(value platformValue) (*ofdgo.Input, error) {
	reader, size, err := e.resolveInput(e.operationContext(), value.value)
	if err != nil {
		return nil, err
	}
	return ofdgo.NewInput(reader, size)
}

// bytesFromJS 读取字节或授权资源
// 入参: v 二进制或资源描述参数
// 返回: []byte 字节数据, error 读取错误
func (e *businessEngine) bytesFromJS(v platformValue) ([]byte, error) {
	if data, ok := v.value.([]byte); ok {
		return append([]byte(nil), data...), nil
	}
	input, err := e.inputFromValue(v)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	return io.ReadAll(io.NewSectionReader(input, 0, input.Size()))
}

// loadConversionFont 读取宿主授权字体
// 入参: fn 字体加载回调, name 字体名称
// 返回: []byte 字体字节数据, error 读取错误
func (e *businessEngine) loadConversionFont(fn platformValue, name string) ([]byte, error) {
	result, err := fn.value.(nativeCallback)(name)
	if err != nil {
		return nil, err
	}
	return e.bytesFromJS(platformValueOf(result))
}
