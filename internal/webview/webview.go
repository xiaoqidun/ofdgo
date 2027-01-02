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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo"
	webuiassets "github.com/xiaoqidun/ofdgo/assets/webui"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	"github.com/xiaoqidun/ofdgo/internal/build"
	"github.com/xiaoqidun/ofdgo/internal/printer"
	"github.com/xiaoqidun/ofdgo/internal/webui"
)

// 应用版本检查、发布下载根地址、字体、原生内存资源缓存上限及关闭兜底窗口
const (
	applicationVersionURL       = "https://ofdgo.aite.me/"
	applicationDownloadURL      = "https://ofdgo.aite.me/releases/"
	fontCacheMaxEntries         = 16
	fontCacheMaxBytes           = 64 << 20
	docResourceMaxBytes         = 0
	docResourceEvictBytes       = 256 << 20
	inlineSVGMaxBytes           = 128 << 10
	inlinePayloadMaxBytes       = 64 << 10
	svgStreamMaxBytes           = 0
	svgStreamEvictBytes         = 256 << 20
	svgStreamTTL                = 60 * time.Second
	closingForceMinInterval     = 1500 * time.Millisecond
	staticAssetCacheControl     = "no-cache"
	indexAssetCacheControl      = "no-store"
	nativePayloadURLKey         = "__nativePayloadUrl"
	fontIndexCacheVersion       = 1
	fastResourceMaxBytes        = 16 << 20
	maxPooledNoEscapeJSONBuffer = 4 << 20
	earlyCancelTombstoneLimit   = 256
	openDialogMaxAutoPatternLen = 80
)

// nativeStaticMetaCache 按文件名缓存嵌入静态资产的只读字节、强ETag与Content-Type，emptyResourceBytes用于零分配空内存响应，noEscapeJSONPool复用无HTML转义编码缓冲
var (
	nativeStaticMetaCache sync.Map
	emptyResourceBytes    = []byte{}
	noEscapeJSONPool      = sync.Pool{
		New: func() any {
			jb := &noEscapeJSONBuffer{}
			jb.buf.Grow(4096)
			return jb
		},
	}
)

// host 连接桌面系统能力和共用文档业务
type host struct {
	configMu            sync.Mutex
	themeMu             sync.Mutex
	config              applicationConfig
	configGen           uint64
	configPath          string
	themeDark           bool
	systemDark          bool
	systemDarkReady     bool
	titleBar            guigo.TitleBarInfo
	titleBarReady       bool
	themeIndexKey       string
	themeIndexData      []byte
	themeIndexETag      string
	printerOpMu         sync.Mutex
	printerMu           sync.Mutex
	printerServer       *printer.Server
	printerError        string
	printerClosed       bool
	printerDialogMu     sync.Mutex
	printerDialogSem    chan struct{}
	aiMu                sync.Mutex
	aiCancels           map[string]*aiStreamCancel
	aiClosed            bool
	mu                  sync.Mutex
	window              *guigo.Window
	windowReady         chan struct{}
	files               *fileStore
	tokenMu             sync.Mutex
	docResources        *docResourceStore
	svgStreams          *svgStreamStore
	engines             map[string]*webui.NativeEngine
	engineGates         map[string]*engineDocGate
	engineStops         map[string]func() bool
	closingEngines      map[string]*engineClose
	conversionPool      *ofdgo.ConversionPool
	runtime             *ofdgo.Runtime
	cancels             map[string]context.CancelFunc
	cancelTombstones    map[string]int
	cancelTombstoneRing []string
	cancelTombstoneNext int
	batchResults        map[string]batchPendingResult
	batchOutputs        map[string]batchOutput
	uiNotifyMu          sync.Mutex
	uiNotifyRunning     bool
	uiTitlePending      bool
	uiTitleValue        string
	uiDragPending       bool
	uiDragRegions       []guigo.Rect
	fontInitOnce        sync.Once
	fontReady           chan struct{}
	fontCtx             context.Context
	fontCancel          context.CancelFunc
	fontCatalogMu       sync.Mutex
	fonts               []map[string]any
	fontsJSON           []byte
	fontEntries         []nativeFontEntry
	fontFiles           map[string]string
	fontPrimaryNames    []string
	fontAliasKeys       []string
	fontAliasMap        map[string]int
	fontAliasCache      *nativeFontAliasView
	fontCache           fontDataCache
	fontFlightMu        sync.Mutex
	fontFlights         map[string]*fontFlight
	printFlightMu       sync.Mutex
	printFlights        map[string]*printRebuildFlight
	pendingPaths        []string
	launchEmitMu        sync.Mutex
	launchMu            sync.Mutex
	launchActivate      bool
	launchClosed        bool
	launchPending       int
	frontendReady       bool
	closeAllowed        bool
	closingRequestedAt  time.Time
	testHooks
}

// testHooks 聚合宿主测试注入钩子
type testHooks struct {
	now                  func() time.Time
	emitFn               func(string, any) error
	waitPrintFn          func(context.Context) error
	setWindowMaterialFn  func(guigo.WindowMaterial) error
	setTitleBarColorsFn  func(guigo.TitleBarColors) error
	setBackgroundColorFn func(string) error
	setTitleFn           func(string) error
	setDragRegionsFn     func([]guigo.Rect) error
	titleBarInfoFn       func() (guigo.TitleBarInfo, error)
	startPrinterFn       func(context.Context, string) (*printer.Server, error)
	onProcessFailed      func(error)
	fontReader           func(string) ([]byte, error)
	fontIndexPath        string
}

// parsedVersion 保存已解析的构建版本信息，支持语义版本号与时间戳构建号
type parsedVersion struct {
	semver     bool
	major      int64
	minor      int64
	patch      int64
	prerelease []string
	timestamp  int64
}

// associationState 保存单个范围的登记状态和查询错误
type associationState struct {
	guigo.AssociationStatus
	Error string `json:"error,omitempty"`
}

// engineDocGate 为单个会话提供支持上下文取消的写优先读写屏障，隔离文档切换与资源令牌快照
type engineDocGate struct {
	mu             sync.Mutex
	readers        int
	writing        bool
	writersWaiting int
	ch             chan struct{}
}

// engineClose 保存并发关闭共享的完成通知及结果
type engineClose struct {
	done chan struct{}
	err  error
}

// batchPendingResult 保存待确认批量结果的外层交付载荷与流化时的内层托管载荷
type batchPendingResult struct {
	delivered any
	encoded   any
}

// batchOutput 保存已提交的批量转换目标信息
type batchOutput struct {
	destination string
	name        string
}

// fontCacheEntry 保存单个系统字体的缓存条目
type fontCacheEntry struct {
	key  string
	data []byte
}

// fontDataCache 按条目数和字节上限缓存系统字体数据
type fontDataCache struct {
	mu      sync.Mutex
	entries map[string]*fontCacheEntry
	order   []*fontCacheEntry
	bytes   int64
}

// fontFlight 保存单个系统字体并发加载共享的完成通知及结果
type fontFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// printRebuildFlight 保存单个被淘汰打印纸面流并发重建共享的完成通知、取消控制与结果
type printRebuildFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	svgBytes []byte
	svgText  string
	ok       bool
}

// docResourcePutItem 描述批量写入或查询文档只读资源池的单条输入
type docResourcePutItem struct {
	name     string
	mimeType string
	data     []byte
}

// docResourceLookupResult 描述批量查询文档只读资源池的单条结果
type docResourceLookupResult struct {
	url  string
	size int
	hit  bool
}

// docResourceItem 保存只读文档资源缓存中的单条数据及媒体类型
type docResourceItem struct {
	mime string
	data []byte
}

// docResourceEntry 保存全局Clock-LRU链表中的单个文档资源节点
type docResourceEntry struct {
	token    string
	name     string
	version  uint64
	item     docResourceItem
	accessed atomic.Bool
	prev     *docResourceEntry
	next     *docResourceEntry
}

// docResourceBucket 保存单个文档令牌隔离的只读资源集合
type docResourceBucket struct {
	engineID string
	items    map[string]*docResourceEntry
	bytes    int64
}

// docResourceStore 维护按文档令牌隔离的读写分离Clock-LRU只读内存资源池
type docResourceStore struct {
	mu           sync.RWMutex
	maxBytes     int64
	evictBytes   int64
	totalBytes   int64
	engineTokens map[string]string
	buckets      map[string]*docResourceBucket
	lruHead      *docResourceEntry
	lruTail      *docResourceEntry
}

// printSideRef 记录被缓存淘汰的打印纸面流重建元信息
type printSideRef struct {
	engineID string
	token    uint64
	side     int
}

// svgStreamItem 保存大SVG或大JSON载荷内存流条目数据
type svgStreamItem struct {
	engineID      string
	docToken      string
	contentType   string
	data          []byte
	text          string
	size          int64
	createdAt     time.Time
	readers       int
	removePending bool
	printSide     int
	printToken    uint64
}

// svgStreamStore 分别管理一次性阅读SVG流、一次性JSON大载荷流及非自毁打印纸面SVG流池
type svgStreamStore struct {
	mu              sync.Mutex
	maxBytes        int64
	totalBytes      int64
	items           map[string]*svgStreamItem
	order           []string
	payloadMaxBytes int64
	payloadBytes    int64
	payloadItems    map[string]*svgStreamItem
	payloadOrder    []string
	docTokens       map[string]string
	printMaxBytes   int64
	evictBytes      int64
	printBytes      int64
	printItems      map[string]*svgStreamItem
	printOrder      []string
	printEvicted    map[string]printSideRef
	printTokens     map[string]uint64
	nextPrintToken  uint64
	timer           *time.Timer
	timerAt         time.Time
	timerGen        uint64
	closed          bool
}

// resourceReader 保存资源读取位置及关闭操作
type resourceReader struct {
	*io.SectionReader
	close func() error
}

// committedFileWriter 包装事务写入器并在提交完成后提供只读文件描述
type committedFileWriter struct {
	*fileWriter
	committed bool
}

// nopCloseReadSeeker 将只读内存定位流包装为无需关闭操作的io.ReadSeekCloser
type nopCloseReadSeeker struct {
	io.ReadSeeker
}

// callbackReadSeekCloser 包装只读定位流并在关闭时幂等执行释放回调
type callbackReadSeekCloser struct {
	io.ReadSeeker
	once    sync.Once
	closeFn func() error
}

// staticAssetMeta 保存嵌入静态文件的只读字节、强ETag与媒体类型缓存
type staticAssetMeta struct {
	data        []byte
	etag        string
	contentType string
}

// noEscapeJSONBuffer 绑定池化字节缓冲供无HTML转义JSON编码复用
type noEscapeJSONBuffer struct {
	buf bytes.Buffer
}

// fontIndexEntry 缓存单个系统字体文件大小、修改时间与解析后的字面列表
type fontIndexEntry struct {
	Size    int64           `json:"size"`
	ModTime int64           `json:"modTime"`
	Faces   []basefont.Face `json:"faces"`
}

// fontIndexCache 保存按平台与语言隔离的系统字体元数据持久化缓存
type fontIndexCache struct {
	Version  int                       `json:"version"`
	Platform uint16                    `json:"platform"`
	Language uint16                    `json:"language"`
	Entries  map[string]fontIndexEntry `json:"entries"`
}

// nativeFontEntry 保存宿主系统字体的强类型元数据及本地文件路径，供原生侧轻量选定默认字体
type nativeFontEntry struct {
	face basefont.Face
	path string
}

// nativeFontAliasView 缓存按最近一次禁用字体集合过滤后的别名索引视图
type nativeFontAliasView struct {
	key          string
	count        int
	primaryNames []string
	aliasKeys    []string
	aliasMap     map[string]int
}

// binPackEntry 描述callRaw多二进制合包帧中单个条目在尾部字节流中的目标位置、偏移与长度
type binPackEntry struct {
	List   string `json:"list"`
	Index  int    `json:"index"`
	Key    string `json:"key"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// directRawFont 描述强类型callRaw页面响应中的单个字体元数据
type directRawFont struct {
	Name   string `json:"name"`
	Weight int    `json:"weight"`
	Style  string `json:"style"`
	URL    string `json:"url,omitempty"`
	Size   int    `json:"size,omitempty"`
	Data   any    `json:"data,omitempty"`
}

// directRawImage 描述强类型callRaw页面响应中的单个图像元数据
type directRawImage struct {
	Name  string `json:"name"`
	MIME  string `json:"mime"`
	URL   string `json:"url,omitempty"`
	Size  int    `json:"size,omitempty"`
	Bytes any    `json:"bytes,omitempty"`
}

// directRawPageData 描述强类型callRaw页面响应的业务数据段
type directRawPageData struct {
	Index           int              `json:"index"`
	Number          int              `json:"number"`
	ID              string           `json:"id"`
	Width           float64          `json:"width"`
	Height          float64          `json:"height"`
	PreviewOnly     bool             `json:"previewOnly"`
	BitmapMode      bool             `json:"bitmapMode,omitempty"`
	BitmapMIME      string           `json:"bitmapMime,omitempty"`
	BitmapWidth     int              `json:"bitmapWidth,omitempty"`
	BitmapHeight    int              `json:"bitmapHeight,omitempty"`
	BitmapOpaque    bool             `json:"bitmapOpaque,omitempty"`
	BitmapLength    int              `json:"bitmapLength,omitempty"`
	SVG             string           `json:"svg"`
	TrustedSVG      bool             `json:"trustedSvg,omitempty"`
	SVGPrefixSafe   bool             `json:"svgPrefixSafe,omitempty"`
	TextDeferred    bool             `json:"textDeferred,omitempty"`
	ObjectsDeferred bool             `json:"objectsDeferred,omitempty"`
	HasOpenAction   *bool            `json:"hasOpenAction,omitempty"`
	Text            json.RawMessage  `json:"text,omitempty"`
	TextURL         string           `json:"textUrl,omitempty"`
	Annotations     json.RawMessage  `json:"annotations,omitempty"`
	AnnotationsURL  string           `json:"annotationsUrl,omitempty"`
	Links           []any            `json:"links"`
	Objects         json.RawMessage  `json:"objects,omitempty"`
	ObjectsURL      string           `json:"objectsUrl,omitempty"`
	Fonts           []directRawFont  `json:"fonts"`
	Images          []directRawImage `json:"images"`
	UsedFonts       []string         `json:"usedFonts"`
}

// directRawPageEnvelope 描述强类型callRaw页面响应的顶层帧元数据信封
type directRawPageEnvelope struct {
	OK            bool               `json:"ok"`
	Error         string             `json:"error,omitempty"`
	Code          string             `json:"code,omitempty"`
	ReasonCode    string             `json:"reasonCode,omitempty"`
	Canceled      bool               `json:"canceled,omitempty"`
	HasNativeFile bool               `json:"hasNativeFile"`
	Bin           string             `json:"__bin,omitempty"`
	Data          *directRawPageData `json:"data,omitempty"`
}

// richTextFontFrameEntry 描述富文本多字体二进制帧中单个字体块的相对偏移与长度
type richTextFontFrameEntry struct {
	Key    string `json:"key"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// Run 启动共用WebUI的原生入口
// 入参: ctx 运行上下文, paths 初始文件路径, dataDir 浏览器数据目录
// 返回: error 启动或运行错误
func Run(ctx context.Context, paths []string, dataDir string) error {
	appOptions, winOptions, err := hostOptions(dataDir)
	if err != nil {
		return err
	}
	paths = append([]string(nil), paths...)
	for index, path := range paths {
		paths[index], err = filepath.Abs(path)
		if err != nil {
			return err
		}
	}
	hostCtx, hostCancel := context.WithCancel(ctx)
	defer hostCancel()
	h := &host{pendingPaths: paths, configPath: filepath.Join(appOptions.UserDataDir, "config.json"), windowReady: make(chan struct{}), fontCtx: hostCtx, fontCancel: hostCancel}
	if err := h.loadConfig(); err != nil {
		return err
	}
	winOptions.TitleBarColors = themeColors(h.themeDark)
	winOptions.WindowMaterial = windowMaterial(h.config.Appearance.Material)
	winOptions.BackgroundColor = themeBackgroundColor(h.themeDark)
	data, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(appOptions.UserDataDir, 0700); err != nil {
		return err
	}
	key, err := instanceDirectory(appOptions.UserDataDir)
	if err != nil {
		return err
	}
	instance, err := guigo.OpenInstance(ctx, guigo.InstanceOptions{Key: "OFDGo:" + key, Payload: data, Window: true}, h.receiveLaunch)
	if err != nil || instance == nil {
		return err
	}
	defer instance.Close()
	appOptions.Instance = instance
	files, err := newFileStore()
	if err != nil {
		return err
	}
	h.files = files
	h.docResources = newDocResourceStore(docResourceMaxBytes)
	h.svgStreams = newSVGStreamStore(svgStreamMaxBytes)
	h.engines = make(map[string]*webui.NativeEngine)
	h.cancels = make(map[string]context.CancelFunc)
	cacheBytes := max(int64(32<<20), conversionMemory()/8)
	h.runtime, err = ofdgo.NewRuntime(ofdgo.RuntimeOptions{CacheBytes: cacheBytes, AvailableMemory: conversionMemory})
	if err != nil {
		files.close()
		return err
	}
	h.conversionPool = h.runtime.ConversionPool()
	defer h.close()
	h.startReadFonts()
	bindings := make(map[string]guigo.HandlerFunc)
	for _, name := range []string{"engine.open", "engine.close", "engine.call", "engine.callRaw", "engine.start", "engine.cancel", "engine.finish", "batch", "open", "save", "directory", "temp.directory", "temp.remove", "file", "release", "drop.release", "child", "remove", "write.begin", "write.data", "write.commit", "write.abort", "fonts", "fonts.default", "fonts.match", "ready", "launch.done", "title", "window.info", "window.drag", "window.close", "window.waitPrint", "closing.ack", "config.query", "appearance", "compatibility", "intelligence", "intelligence.fetch", "intelligence.stream", "intelligence.cancel", "printer.query", "printer.update", "printer.install", "printer.uninstall", "printer.directory", "update.check", "update.open", "association.query", "association.register", "association.remove", "print.capabilities", "print.dialog", "print.printers", "print.query", "print.properties", "print"} {
		bindings["ofdgo.host."+name] = func(ctx context.Context, args any) (any, error) { return h.call(ctx, name, args) }
	}
	winOptions.Handler = h.httpHandler()
	winOptions.FastResourceHandler = h.fastResource
	winOptions.ResourceHandler = h.resource
	winOptions.Bindings = bindings
	winOptions.OnNotify = h.notify
	winOptions.OnDrop = h.openPaths
	winOptions.OnTitleBarChanged = func(info guigo.TitleBarInfo) {
		h.updateTitleBarGeometry(info)
		h.emit("ofdgo.window", info)
	}
	winOptions.OnClosing = func(ctx context.Context) bool {
		return h.handleClosing()
	}
	winOptions.OnProcessFailed = h.handleProcessFailed
	winOptions.OnError = func(err error) {
		h.emit("ofdgo.error", err.Error())
	}
	var readyOnce sync.Once
	signalReady := func() { readyOnce.Do(func() { close(h.windowReady) }) }
	defer signalReady()
	markClosed := func() {
		h.launchMu.Lock()
		h.launchClosed = true
		h.mu.Lock()
		h.window = nil
		for _, cancel := range h.cancels {
			cancel()
		}
		h.mu.Unlock()
		signalReady()
		h.launchMu.Unlock()
		h.cancelAllAI()
	}
	var startErr atomic.Value
	appOptions.OnReady = func(app *guigo.App) {
		defer signalReady()
		winOptions.OnClose = func() {
			markClosed()
			_ = app.Quit()
		}
		window, err := app.NewWindow(ctx, winOptions)
		if err != nil {
			startErr.Store(err)
			signalReady()
			_ = app.Quit()
			return
		}
		h.launchMu.Lock()
		closed := h.launchClosed
		if !closed {
			h.mu.Lock()
			h.window = window
			h.mu.Unlock()
		}
		signalReady()
		h.launchMu.Unlock()
		if !closed {
			if info, infoErr := window.TitleBarInfo(); infoErr == nil {
				h.updateTitleBarGeometry(info)
			}
			_ = h.flushLaunch()
			go h.startVirtualPrinterOnBoot(hostCtx)
		}
	}
	appOptions.OnSystemThemeChanged = h.handleSystemThemeChanged
	appOptions.OnError = func(err error) {
		h.emit("ofdgo.error", err.Error())
	}
	appOptions.OnClose = markClosed
	if err := guigo.Run(ctx, appOptions); err != nil {
		return err
	}
	if v := startErr.Load(); v != nil {
		return v.(error)
	}
	return nil
}

// newDocResourceStore 创建带可选硬预算或软淘汰水位的文档只读资源内存池
// 入参: maxBytes 内存池硬预算字节数，非正值表示不设单条或总量硬上限仅按软水位淘汰旧项
// 返回: *docResourceStore 文档只读资源池
func newDocResourceStore(maxBytes int64) *docResourceStore {
	evictBytes := int64(0)
	if maxBytes <= 0 {
		maxBytes = 0
		evictBytes = docResourceEvictBytes
	}
	return &docResourceStore{
		maxBytes:     maxBytes,
		evictBytes:   evictBytes,
		engineTokens: make(map[string]string),
		buckets:      make(map[string]*docResourceBucket),
	}
}

// newSVGStreamStore 创建分离式大SVG与大JSON载荷内存流存储，阅读流一次性自动回收，打印流独立非自毁只读
// 入参: maxBytes 单个流池硬预算字节数，非正值表示不设单条或总量硬上限仅按软水位淘汰旧项
// 返回: *svgStreamStore 大SVG与大JSON载荷内存流存储
func newSVGStreamStore(maxBytes int64) *svgStreamStore {
	evictBytes := int64(0)
	if maxBytes <= 0 {
		maxBytes = 0
		evictBytes = svgStreamEvictBytes
	}
	return &svgStreamStore{
		maxBytes:        maxBytes,
		items:           make(map[string]*svgStreamItem),
		payloadMaxBytes: maxBytes,
		payloadItems:    make(map[string]*svgStreamItem),
		docTokens:       make(map[string]string),
		printMaxBytes:   maxBytes,
		evictBytes:      evictBytes,
		printItems:      make(map[string]*svgStreamItem),
		printTokens:     make(map[string]uint64),
	}
}

// rotatesDocResources 判断操作成功时是否切换或重建当前文档、版本或渲染配置会话
// 入参: name 操作名称, args 调用参数
// 返回: bool 是否需要轮换文档资源令牌并清空旧内存池
func rotatesDocResources(name string, args []any) bool {
	switch name {
	case "ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument", "ofdgoSelectDocument", "ofdgoSelectVersion", "ofdgoChangeDocument", "ofdgoChangeVersion", "ofdgoSetCompatibility", "ofdgoConfigure":
		return true
	case "ofdgoImportImages":
		return isNewImageDocument(args)
	}
	return false
}

// clearsPrintStreams 判断操作成功时是否应清理该会话的旧打印纸面SVG流
// 入参: name 操作名称
// 返回: bool 是否需要清理打印SVG流
func clearsPrintStreams(name string) bool {
	switch name {
	case "ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoDiscardPrint", "ofdgoSetCompatibility":
		return true
	}
	return false
}

// extractPrintSideIndex 从ofdgoPrintSide参数列表中提取零基纸面索引，无效时返回-1
// 入参: values 调用参数列表
// 返回: int 零基纸面索引
func extractPrintSideIndex(values []any) int {
	if len(values) == 0 {
		return -1
	}
	switch v := values[0].(type) {
	case int:
		if v >= 0 {
			return v
		}
	case int64:
		if v >= 0 {
			return int(v)
		}
	case float64:
		if v >= 0 && v == float64(int(v)) {
			return int(v)
		}
	}
	return -1
}

// isEmptyKnownResourceArg 判断前端传入的已知资源参数是否为空
// 入参: value 已知资源参数值
// 返回: bool 是否为空
func isEmptyKnownResourceArg(value any) bool {
	if value == nil {
		return true
	}
	switch list := value.(type) {
	case []any:
		return len(list) == 0
	case []string:
		return len(list) == 0
	case string:
		return list == ""
	default:
		return false
	}
}

// filterKnownResources 单锁批量过滤已不在当前文档资源令牌桶中的已知资源名称，确保被淘汰资源自动重下发
// 入参: store 只读文档资源池, engineID 会话标识, docToken 文档资源令牌, value 前端声明的已知资源名列表
// 返回: any 过滤后的已知资源名列表
func filterKnownResources(store *docResourceStore, engineID, docToken string, value any) any {
	if store == nil {
		return value
	}
	switch list := value.(type) {
	case []any:
		if len(list) == 0 {
			return value
		}
		return store.filterExisting(engineID, docToken, list)
	case []string:
		if len(list) == 0 {
			return value
		}
		return store.filterExistingStrings(engineID, docToken, list)
	case string:
		if list == "" {
			return value
		}
		return store.filterExistingStrings(engineID, docToken, strings.Split(list, "\n"))
	default:
		return value
	}
}

// parseByteRange 解析单段HTTP字节范围请求头并返回起始偏移与长度
// 入参: header Range请求头文本, size 资源总字节数
// 返回: int64 起始偏移, int64 读取长度, bool 是否合法
func parseByteRange(header string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(header, "bytes=") || strings.Contains(header, ",") {
		return 0, 0, false
	}
	first, last, ok := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	if !ok {
		return 0, 0, false
	}
	var start, length int64
	if first == "" {
		count, err := strconv.ParseInt(last, 10, 64)
		if err != nil || count <= 0 {
			return 0, 0, false
		}
		length = min(count, size)
		start = size - length
	} else {
		var err error
		start, err = strconv.ParseInt(first, 10, 64)
		if err != nil || start < 0 || start >= size {
			return 0, 0, false
		}
		end := size - 1
		if last != "" {
			end, err = strconv.ParseInt(last, 10, 64)
			if err != nil || end < start {
				return 0, 0, false
			}
		}
		length = min(end, size-1) - start + 1
	}
	if length == 0 {
		return 0, 0, false
	}
	return start, length, true
}

// shouldDeleteSVGStream 判断一次性大SVG流或大JSON载荷流在本次HTTP请求结束后是否已读取至末尾可删除
// 入参: r HTTP请求, size 资源总字节数
// 返回: bool 是否应删除条目
func shouldDeleteSVGStream(r *http.Request, size int64) bool {
	if r.Method != http.MethodGet {
		return false
	}
	header := r.Header.Get("Range")
	if header == "" {
		return true
	}
	start, length, ok := parseByteRange(header, size)
	return ok && start+length >= size
}

// isNavigationFetchHeaders 判断Fetch元数据请求头是否属于文档或嵌入式框架导航上下文
// 入参: mode Sec-Fetch-Mode请求头值, dest Sec-Fetch-Dest请求头值
// 返回: bool 是否为文档或框架导航上下文
func isNavigationFetchHeaders(mode, dest string) bool {
	if strings.EqualFold(strings.TrimSpace(mode), "navigate") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(dest)) {
	case "document", "iframe", "frame", "embed", "object", "fencedframe":
		return true
	}
	return false
}

// isNavigationRequest 判断请求是否为文档或框架导航
// 入参: r 资源请求
// 返回: bool 是否为导航请求
func isNavigationRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return isNavigationFetchHeaders(r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest"))
}

// docResourceURL 生成文档只读资源的原生直读路径，内容更新时附带版本查询串破除浏览器强缓存
// 入参: token 文档资源令牌, name 资源名称, version 内容版本号
// 返回: string 原生资源路径
func docResourceURL(token, name string, version uint64) string {
	base := "/__native/resource/" + token + "/" + url.PathEscape(name)
	if version == 0 {
		return base
	}
	return base + "?v=" + strconv.FormatUint(version, 10)
}

// safeResourceMIME 将文档只读资源媒体类型限制在安全光栅图片与字体白名单内，不匹配时降级为二进制流
// 入参: rawMIME 声明的媒体类型, data 资源字节数据
// 返回: string 安全的响应媒体类型
func safeResourceMIME(rawMIME string, data []byte) string {
	normalize := func(value string) string {
		if semi := strings.IndexByte(value, ';'); semi >= 0 {
			value = value[:semi]
		}
		return strings.ToLower(strings.TrimSpace(value))
	}
	allowed := func(mt string) bool {
		switch mt {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/tiff", "image/jp2", "image/jxl", "image/x-icon", "image/vnd.microsoft.icon", "image/avif",
			"font/ttf", "font/otf", "font/woff", "font/woff2", "font/collection",
			"application/font-woff", "application/font-woff2", "application/x-font-ttf", "application/x-font-opentype", "application/vnd.ms-fontobject", "application/font-sfnt":
			return true
		}
		return false
	}
	if mt := normalize(rawMIME); allowed(mt) {
		return mt
	}
	if len(data) > 0 {
		if mt := normalize(http.DetectContentType(data[:min(len(data), 512)])); allowed(mt) {
			return mt
		}
	}
	return "application/octet-stream"
}

// fontMIME 根据字体文件魔数推断响应媒体类型
// 入参: data 字体字节数据
// 返回: string 媒体类型
func fontMIME(data []byte) string {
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

// extractPayloadField 读取可信JSON字段的原始文本或字节，跳过二次json.Valid全量扫描
// 入参: value 原始字段值, fallback 空值回退JSON
// 返回: []byte 字节载荷, string 字符串载荷, int 载荷长度
func extractPayloadField(value any, fallback string) ([]byte, string, int) {
	switch raw := value.(type) {
	case nil:
		return nil, fallback, len(fallback)
	case json.RawMessage:
		if len(raw) == 0 {
			return nil, fallback, len(fallback)
		}
		return raw, "", len(raw)
	case []byte:
		if len(raw) == 0 {
			return nil, fallback, len(fallback)
		}
		return raw, "", len(raw)
	case string:
		if len(raw) == 0 || raw == "null" {
			return nil, fallback, len(fallback)
		}
		if (raw[0] == '{' && raw[len(raw)-1] == '}') || (raw[0] == '[' && raw[len(raw)-1] == ']') {
			return nil, raw, len(raw)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "null" || !json.Valid([]byte(trimmed)) {
			return nil, fallback, len(fallback)
		}
		return nil, trimmed, len(trimmed)
	default:
		encoded, err := webui.MarshalJSON(value)
		if err != nil || len(encoded) == 0 {
			return nil, fallback, len(fallback)
		}
		return encoded, "", len(encoded)
	}
}

// associationOptions 提供Windows文件关联的固定应用配置
// 返回: guigo.AssociationOptions 应用配置, error 路径错误
func associationOptions() (guigo.AssociationOptions, error) {
	executable, err := os.Executable()
	if err != nil {
		return guigo.AssociationOptions{}, err
	}
	return guigo.AssociationOptions{
		AppID: "OFDGo", Name: "OFDGo", Description: "OFD、PDF、XPS阅读与编辑工具",
		Executable: executable, Arguments: []string{"--"},
		Types: []guigo.FileAssociation{
			{ID: "OFD", Name: "OFD文档", Extensions: []string{".ofd"}},
			{ID: "PDF", Name: "PDF文档", Extensions: []string{".pdf"}},
			{ID: "XPS", Name: "XPS文档", Extensions: []string{".xps"}},
			{ID: "OXPS", Name: "OXPS文档", Extensions: []string{".oxps"}},
		},
	}, nil
}

// queryAssociations 分别查询两个范围，不因其中一个失败而隐藏另一个
// 返回: any 两个范围的状态, error 配置错误
func queryAssociations() (any, error) {
	options, err := associationOptions()
	if err != nil {
		return nil, err
	}
	result := make(map[string]associationState)
	for _, scope := range []guigo.AssociationScope{guigo.AssociationUser, guigo.AssociationMachine} {
		state, err := guigo.QueryFileAssociations(options, scope)
		if scope == guigo.AssociationMachine && err == nil && state.Supported && canElevate() {
			state.Writable = true
		}
		row := associationState{AssociationStatus: state}
		if err != nil {
			row.Error = associationError(err).Error()
		}
		result[string(scope)] = row
	}
	return result, nil
}

// applyAssociations 执行固定应用配置的单范围注册或撤销，不触发自动提权
// 入参: scope 作用范围, remove 是否撤销
// 返回: error 操作错误
func applyAssociations(scope guigo.AssociationScope, remove bool) error {
	options, err := associationOptions()
	if err != nil {
		return err
	}
	if remove {
		return guigo.UnregisterFileAssociations(options, scope)
	}
	return guigo.RegisterFileAssociations(options, scope)
}

// changeAssociations 执行固定应用配置的单范围注册或撤销，系统范围权限不足时按需提权
// 入参: scope 作用范围, remove 是否撤销
// 返回: error 操作错误
func changeAssociations(scope string, remove bool) error {
	if scope != string(guigo.AssociationUser) && scope != string(guigo.AssociationMachine) {
		return fmt.Errorf("关联范围无效")
	}
	target := guigo.AssociationScope(scope)
	err := applyAssociations(target, remove)
	if target == guigo.AssociationMachine && errors.Is(err, guigo.ErrAssociationElevationRequired) && canElevate() {
		action := "association.register"
		if remove {
			action = "association.remove"
		}
		err = runElevated(elevatedRequest{Action: action})
		if errors.Is(err, errElevationCanceled) {
			return nil
		}
	}
	return associationError(err)
}

// associationError 区分未提升权限和实际访问失败，提供简短提示
// 入参: err 操作错误
// 返回: error 用户提示或原始错误
func associationError(err error) error {
	if errors.Is(err, guigo.ErrAssociationElevationRequired) {
		return errors.New("需管理员权限")
	}
	if errors.Is(err, os.ErrPermission) {
		return errors.New("无权访问")
	}
	return err
}

// applicationUpdate 比较官网与当前构建版本，兼容语义版本号与时间戳格式，仅远程更新时返回true
// 入参: ctx 请求上下文, version 当前版本, endpoint 官网地址
// 返回: bool 是否有更新, error 检查错误
func applicationUpdate(ctx context.Context, version, endpoint string) (bool, error) {
	return applicationUpdateWithTransport(ctx, nil, version, endpoint)
}

// applicationUpdateWithTransport 使用可选传输层检查远程更新，并禁止HTTPS重定向降级为HTTP
// 入参: ctx 请求上下文, transport 可选HTTP传输层, version 当前版本, endpoint 官网地址
// 返回: bool 是否有更新, error 检查错误
func applicationUpdateWithTransport(ctx context.Context, transport http.RoundTripper, version, endpoint string) (bool, error) {
	current, ok := parseBuildVersion(version)
	if !ok {
		return false, nil
	}
	parsedEndpoint, err := url.Parse(endpoint)
	if err != nil || (parsedEndpoint.Scheme != "https" && parsedEndpoint.Scheme != "http") || parsedEndpoint.Host == "" {
		return false, errors.New("更新地址无效")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Cache-Control", "no-store")
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("重定向次数过多")
			}
			wasHTTPS := strings.EqualFold(parsedEndpoint.Scheme, "https")
			for _, prev := range via {
				if strings.EqualFold(prev.URL.Scheme, "https") {
					wasHTTPS = true
					break
				}
			}
			if wasHTTPS && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("禁止从HTTPS降级到HTTP")
			}
			return nil
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("检查更新失败: %s", response.Status)
	}
	latest := strings.TrimSpace(response.Header.Get("X-OFDGo-Build-Version"))
	if latest == "" {
		return false, errors.New("缺少构建版本")
	}
	if strings.EqualFold(latest, "develop") {
		return false, nil
	}
	remote, ok := parseBuildVersion(latest)
	if !ok {
		return false, errors.New("构建版本格式无效")
	}
	return isRemoteVersionNewer(current, remote), nil
}

// parseBuildVersion 解析语义版本号或时间戳构建版本，空值与develop视为非正式版本
// 入参: version 构建版本字符串
// 返回: parsedVersion 已解析版本, bool 是否解析成功
func parseBuildVersion(version string) (parsedVersion, bool) {
	version = strings.TrimSpace(version)
	if version == "" || strings.EqualFold(version, "develop") {
		return parsedVersion{}, false
	}
	if parsed, ok := parseSemver(version); ok {
		return parsed, true
	}
	if timestamp, ok := versionTimestamp(version); ok {
		return parsedVersion{timestamp: timestamp}, true
	}
	return parsedVersion{}, false
}

// parseSemver 解析可选v前缀的语义化版本号
// 入参: version 版本字符串
// 返回: parsedVersion 语义版本, bool 是否解析成功
func parseSemver(version string) (parsedVersion, bool) {
	trimmed := version
	if len(trimmed) > 0 && (trimmed[0] == 'v' || trimmed[0] == 'V') {
		trimmed = trimmed[1:]
	}
	core, buildPart, hasBuild := strings.Cut(trimmed, "+")
	if hasBuild {
		if buildPart == "" {
			return parsedVersion{}, false
		}
		for _, id := range strings.Split(buildPart, ".") {
			if !validBuildIdentifier(id) {
				return parsedVersion{}, false
			}
		}
	}
	mainPart, prePart, hasPre := strings.Cut(core, "-")
	if hasPre && prePart == "" {
		return parsedVersion{}, false
	}
	segments := strings.Split(mainPart, ".")
	if len(segments) < 2 || len(segments) > 3 {
		return parsedVersion{}, false
	}
	var nums [3]int64
	for i, seg := range segments {
		n, ok := parseSemverInt(seg)
		if !ok {
			return parsedVersion{}, false
		}
		nums[i] = n
	}
	var prerelease []string
	if hasPre {
		prerelease = strings.Split(prePart, ".")
		for _, id := range prerelease {
			if !validPrereleaseIdentifier(id) {
				return parsedVersion{}, false
			}
		}
	}
	return parsedVersion{semver: true, major: nums[0], minor: nums[1], patch: nums[2], prerelease: prerelease}, true
}

// parseSemverInt 解析无非法前导零的非负语义版本数值段
// 入参: text 数值段文本
// 返回: int64 非负整数, bool 是否有效
func parseSemverInt(text string) (int64, bool) {
	if text == "" || (len(text) > 1 && text[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// validPrereleaseIdentifier 校验语义版本预发布标识符格式
// 入参: text 标识符文本
// 返回: bool 是否合法
func validPrereleaseIdentifier(text string) bool {
	if text == "" {
		return false
	}
	allDigits := true
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c >= '0' && c <= '9' {
			continue
		}
		allDigits = false
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' {
			continue
		}
		return false
	}
	if allDigits && len(text) > 1 && text[0] == '0' {
		return false
	}
	return true
}

// validBuildIdentifier 校验语义版本构建元数据标识符格式
// 入参: text 标识符文本
// 返回: bool 是否合法
func validBuildIdentifier(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' {
			continue
		}
		return false
	}
	return true
}

// isRemoteVersionNewer 比较远程与本地已解析版本，远程更高时返回true
// 入参: current 当前本地版本, remote 远程版本
// 返回: bool 远程是否更新
func isRemoteVersionNewer(current, remote parsedVersion) bool {
	if current.semver && remote.semver {
		return compareSemver(remote, current) > 0
	}
	if !current.semver && !remote.semver {
		return remote.timestamp > current.timestamp
	}
	return remote.semver
}

// compareSemver 按SemVer 2.0.0优先级比较两个语义版本号
// 入参: a 左侧版本, b 右侧版本
// 返回: int 1表示a大于b，-1表示a小于b，0表示相等
func compareSemver(a, b parsedVersion) int {
	for _, pair := range [][2]int64{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}} {
		if pair[0] != pair[1] {
			if pair[0] > pair[1] {
				return 1
			}
			return -1
		}
	}
	if len(a.prerelease) == 0 && len(b.prerelease) == 0 {
		return 0
	}
	if len(a.prerelease) == 0 {
		return 1
	}
	if len(b.prerelease) == 0 {
		return -1
	}
	limit := min(len(a.prerelease), len(b.prerelease))
	for i := 0; i < limit; i++ {
		if a.prerelease[i] == b.prerelease[i] {
			continue
		}
		an, aNum := parseSemverInt(a.prerelease[i])
		bn, bNum := parseSemverInt(b.prerelease[i])
		if aNum && bNum {
			if an > bn {
				return 1
			}
			return -1
		}
		if aNum != bNum {
			if aNum {
				return -1
			}
			return 1
		}
		if a.prerelease[i] > b.prerelease[i] {
			return 1
		}
		return -1
	}
	if len(a.prerelease) > len(b.prerelease) {
		return 1
	}
	if len(a.prerelease) < len(b.prerelease) {
		return -1
	}
	return 0
}

// versionTimestamp 提取构建版本中的Unix时间戳前缀
// 入参: version 构建版本字符串
// 返回: int64 时间戳, bool 是否解析成功
func versionTimestamp(version string) (int64, bool) {
	version = strings.TrimSpace(version)
	if version == "" {
		return 0, false
	}
	prefix, _, _ := strings.Cut(version, "-")
	timestamp, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil || timestamp <= 0 {
		return 0, false
	}
	return timestamp, true
}

// handleID 从宿主句柄映射中提取文件或目录授权标识
// 入参: value 句柄参数
// 返回: string 授权标识
func handleID(value any) string {
	handle, _ := value.(map[string]any)
	id, _ := handle["nativeHandle"].(string)
	return id
}

// dialogMIMEExtensions 将常见文档、图片、字体及Office MIME类型映射为系统文件对话框扩展名列表
// 入参: mimeType 规范化后的小写MIME类型
// 返回: []string 带点号前缀的文件扩展名切片
func dialogMIMEExtensions(mimeType string) []string {
	switch mimeType {
	case "image/*":
		return []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tif", ".tiff", ".jb2", ".jbig2", ".jp2", ".j2k", ".jxl", ".jxr", ".wdp", ".hdp"}
	case "font/*":
		return []string{".ttf", ".otf", ".ttc", ".otc"}
	case "application/ofd":
		return []string{".ofd"}
	case "application/pdf":
		return []string{".pdf"}
	case "application/vnd.ms-xpsdocument":
		return []string{".xps"}
	case "application/oxps":
		return []string{".oxps"}
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return []string{".docx"}
	case "application/vnd.ms-word.document.macroenabled.12":
		return []string{".docm"}
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.template":
		return []string{".dotx"}
	case "application/vnd.ms-word.template.macroenabled.12":
		return []string{".dotm"}
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return []string{".xlsx"}
	case "application/vnd.ms-excel.sheet.macroenabled.12":
		return []string{".xlsm"}
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.template":
		return []string{".xltx"}
	case "application/vnd.ms-excel.template.macroenabled.12":
		return []string{".xltm"}
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return []string{".pptx"}
	case "application/vnd.ms-powerpoint.presentation.macroenabled.12":
		return []string{".pptm"}
	case "application/vnd.openxmlformats-officedocument.presentationml.template":
		return []string{".potx"}
	case "application/vnd.ms-powerpoint.template.macroenabled.12":
		return []string{".potm"}
	case "application/vnd.openxmlformats-officedocument.presentationml.slideshow":
		return []string{".ppsx"}
	case "application/vnd.ms-powerpoint.slideshow.macroenabled.12":
		return []string{".ppsm"}
	default:
		values, err := mime.ExtensionsByType(mimeType)
		if err != nil {
			return nil
		}
		sort.Strings(values)
		return values
	}
}

// hasDialogFilterPatternHint 判断过滤项名称是否已包含系统识别的扩展名模式括号
// 入参: name 过滤项显示名称
// 返回: bool 是否已包含扩展名模式括号
func hasDialogFilterPatternHint(name string) bool {
	idx := strings.Index(name, "(*.")
	return idx >= 0 && strings.IndexByte(name[idx:], ')') > 0
}

// compactOpenDialogPattern 生成精简的展示用扩展名模式，存在主格式时省略同类变体与别名
// 入参: items 规范化去重后的扩展名通配项切片
// 返回: string 展示用分号拼接模式
func compactOpenDialogPattern(items []string) string {
	secondary := map[string]string{
		"*.docm":  "*.docx",
		"*.dotx":  "*.docx",
		"*.dotm":  "*.docx",
		"*.xlsm":  "*.xlsx",
		"*.xltx":  "*.xlsx",
		"*.xltm":  "*.xlsx",
		"*.pptm":  "*.pptx",
		"*.potx":  "*.pptx",
		"*.potm":  "*.pptx",
		"*.ppsx":  "*.pptx",
		"*.ppsm":  "*.pptx",
		"*.jpeg":  "*.jpg",
		"*.tiff":  "*.tif",
		"*.jbig2": "*.jb2",
		"*.gbig2": "*.jb2",
		"*.j2k":   "*.jp2",
		"*.jpx":   "*.jp2",
		"*.j2c":   "*.jp2",
		"*.wdp":   "*.jxr",
		"*.hdp":   "*.jxr",
	}
	present := make(map[string]bool, len(items))
	for _, item := range items {
		present[item] = true
	}
	summary := make([]string, 0, len(items))
	for _, item := range items {
		if primary, ok := secondary[item]; ok && present[primary] {
			continue
		}
		summary = append(summary, item)
	}
	return strings.Join(summary, ";")
}

// expandOpenDialogFilters 在原生打开文件对话框中补齐Office变体并精简过长扩展名的展示括号以避免系统截断
// 入参: filters 原始文件过滤项切片
// 返回: []guigo.FileFilter 优化后的打开文件过滤项切片
func expandOpenDialogFilters(filters []guigo.FileFilter) []guigo.FileFilter {
	variants := map[string][]string{
		"*.docx": {"*.docm", "*.dotx", "*.dotm"},
		"*.xlsx": {"*.xlsm", "*.xltx", "*.xltm"},
		"*.pptx": {"*.pptm", "*.potx", "*.potm", "*.ppsx", "*.ppsm"},
	}
	out := make([]guigo.FileFilter, len(filters))
	for i, f := range filters {
		if f.Pattern == "*.*" || f.Pattern == "" {
			out[i] = f
			continue
		}
		parts := strings.Split(f.Pattern, ";")
		seen := make(map[string]bool, len(parts)+12)
		expanded := make([]string, 0, len(parts)+12)
		for _, p := range parts {
			item := strings.ToLower(strings.TrimSpace(p))
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			expanded = append(expanded, item)
			for _, extra := range variants[item] {
				if !seen[extra] {
					seen[extra] = true
					expanded = append(expanded, extra)
				}
			}
		}
		fullPattern := strings.Join(expanded, ";")
		name := f.Name
		if name != "" && !hasDialogFilterPatternHint(name) && len(fullPattern) > openDialogMaxAutoPatternLen {
			name = fmt.Sprintf("%s (%s)", name, compactOpenDialogPattern(expanded))
		}
		out[i] = guigo.FileFilter{Name: name, Pattern: fullPattern}
	}
	return out
}

// dialogFiltersWithMap 将共用界面的文件类型映射到系统对话框并记录每项对应的原始types下标
// 入参: args 对话框参数
// 返回: []guigo.FileFilter 文件类型列表, []int 各过滤项对应的原始types下标，非types来源为-1
func dialogFiltersWithMap(args map[string]any) ([]guigo.FileFilter, []int) {
	patterns := func(values []string) string {
		var result []string
		seen := make(map[string]bool)
		for _, value := range values {
			value = strings.ToLower(strings.TrimSpace(value))
			if !strings.HasPrefix(value, ".") || strings.ContainsAny(value, "/\\;*?\x00") || seen[value] {
				continue
			}
			seen[value] = true
			result = append(result, "*"+value)
		}
		return strings.Join(result, ";")
	}
	var filters []guigo.FileFilter
	var indexMap []int
	if accept, ok := args["accept"].(string); ok {
		var extensions []string
		for _, value := range strings.Split(accept, ",") {
			value = strings.ToLower(strings.TrimSpace(value))
			if strings.HasPrefix(value, ".") {
				extensions = append(extensions, value)
				continue
			}
			extensions = append(extensions, dialogMIMEExtensions(value)...)
		}
		if pattern := patterns(extensions); pattern != "" {
			filters = append(filters, guigo.FileFilter{Name: "支持的文件", Pattern: pattern})
			indexMap = append(indexMap, -1)
		}
	}
	types, _ := args["types"].([]any)
	for typeIndex, item := range types {
		value, _ := item.(map[string]any)
		accept, _ := value["accept"].(map[string]any)
		var extensions []string
		var names []string
		for name := range accept {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			values := accept[name]
			list, _ := values.([]any)
			added := false
			for _, extension := range list {
				if text, ok := extension.(string); ok {
					extensions = append(extensions, text)
					added = true
				}
			}
			if !added {
				extensions = append(extensions, dialogMIMEExtensions(strings.ToLower(strings.TrimSpace(name)))...)
			}
		}
		if pattern := patterns(extensions); pattern != "" {
			name, _ := value["description"].(string)
			if name == "" {
				name = pattern
			}
			filters = append(filters, guigo.FileFilter{Name: name, Pattern: pattern})
			indexMap = append(indexMap, typeIndex)
		}
	}
	filters = append(filters, guigo.FileFilter{Name: "所有文件", Pattern: "*.*"})
	indexMap = append(indexMap, -1)
	return filters, indexMap
}

// parseDragRegions 校验并解析前端传入的标题栏拖动区域列表
// 入参: args 参数映射
// 返回: []guigo.Rect 合法拖动区域列表, error 参数校验错误
func parseDragRegions(args map[string]any) ([]guigo.Rect, error) {
	values, ok := args["regions"].([]any)
	if !ok || len(values) > 256 {
		return nil, fmt.Errorf("拖动区域无效")
	}
	regions := make([]guigo.Rect, 0, len(values))
	for _, value := range values {
		item, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("拖动区域无效")
		}
		x, xOK := item["x"].(float64)
		y, yOK := item["y"].(float64)
		width, widthOK := item["width"].(float64)
		height, heightOK := item["height"].(float64)
		if !xOK || !yOK || !widthOK || !heightOK || math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) || math.IsNaN(width) || math.IsInf(width, 0) || math.IsNaN(height) || math.IsInf(height, 0) || width < 0 || height < 0 {
			return nil, fmt.Errorf("拖动区域无效")
		}
		regions = append(regions, guigo.Rect{X: x, Y: y, Width: width, Height: height})
	}
	return regions, nil
}

// dialogError 将用户取消与业务错误区分
// 入参: err 对话框错误
// 返回: error 页面可识别的错误
func dialogError(err error) error {
	if errors.Is(err, guigo.ErrCanceled) {
		return &guigo.BridgeError{Name: "AbortError", Message: "已取消"}
	}
	return err
}

// parsePrintOptions 将前端打印参数映射解码为guigo打印配置，保留paperId等完整字段
// 入参: args 前端参数映射
// 返回: guigo.PrintOptions 打印配置, error 解码错误
func parsePrintOptions(args map[string]any) (guigo.PrintOptions, error) {
	data, err := json.Marshal(args)
	if err != nil {
		return guigo.PrintOptions{}, err
	}
	var options guigo.PrintOptions
	if err := json.Unmarshal(data, &options); err != nil {
		return guigo.PrintOptions{}, err
	}
	return options, nil
}

// copyFileContext 按1MiB分块复制随机读取源到目标写入器，每块检查上下文取消状态
// 入参: ctx 取消上下文, dst 目标写入器, src 随机读取源, size 待复制字节数
// 返回: error 读取、写入或取消错误
func copyFileContext(ctx context.Context, dst io.Writer, src io.ReaderAt, size int64) error {
	const chunkSize = 1 << 20
	buf := make([]byte, min(int64(chunkSize), max(int64(1), size)))
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := int(min(int64(len(buf)), size-offset))
		n, readErr := src.ReadAt(buf[:want], offset)
		if n > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			offset += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && offset >= size {
				return nil
			}
			return readErr
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return ctx.Err()
}

// hostOptions 创建应用宿主及主窗口配置
// 入参: dataDir 自定义浏览器数据目录
// 返回: guigo.AppOptions 应用配置, guigo.WindowOptions 窗口配置, error 配置错误
func hostOptions(dataDir string) (guigo.AppOptions, guigo.WindowOptions, error) {
	appID := "ofdgo"
	cacheName := appID
	if runtime.GOOS == "windows" {
		appID = ""
		cacheName = "OFDGo"
	}
	if dataDir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return guigo.AppOptions{}, guigo.WindowOptions{}, err
		}
		dataDir = filepath.Join(cache, cacheName)
	}
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return guigo.AppOptions{}, guigo.WindowOptions{}, err
	}
	icon, err := webuiassets.NativeFS.ReadFile("ofdgo.png")
	if err != nil {
		return guigo.AppOptions{}, guigo.WindowOptions{}, err
	}
	appOptions := guigo.AppOptions{
		AppID:       appID,
		UserDataDir: dataDir,
		Icon:        icon,
	}
	winOptions := guigo.WindowOptions{
		Title:           "OFDGo - OFD编辑器",
		TitleBar:        guigo.TitleBarContent,
		WindowMaterial:  guigo.WindowSolid,
		BackgroundColor: themeBackgroundColor(false),
		Width:           1440,
		Height:          900,
		MinWidth:        360,
		MinHeight:       240,
		Center:          true,
		Maximized:       true,
	}
	return appOptions, winOptions, nil
}

// isContentAddressedImageKey 判断资源名是否为内容寻址的不可变SHA-256图像键
// 入参: name 资源名称
// 返回: bool 是否为不可变内容寻址图像键
func isContentAddressedImageKey(name string) bool {
	return strings.HasPrefix(name, "ofdgo-image-") && !strings.HasPrefix(name, "ofdgo-image-r")
}

// extractFastURLPath 快速提取请求URL中的原始路径段，去除协议主机、查询串与片段
// 入参: rawURL 完整URL或站内路径
// 返回: string 路径部分, bool 是否成功提取
func extractFastURLPath(rawURL string) (string, bool) {
	if rawURL == "" {
		return "", false
	}
	s := rawURL
	if s[0] != '/' {
		idx := strings.Index(s, "://")
		if idx < 0 {
			return "", false
		}
		s = s[idx+3:]
		slash := strings.IndexByte(s, '/')
		if slash < 0 {
			return "/", true
		}
		s = s[slash:]
	}
	if end := strings.IndexAny(s, "?#"); end >= 0 {
		s = s[:end]
	}
	if s == "" {
		return "/", true
	}
	return s, true
}

// buildMemoryResource 将只读内存字节按请求方法与范围头组装为guigo纯内存响应，范围非法时返回nil触发标准回退
// 入参: method 请求方法, data 只读字节切片, contentType 媒体类型, cacheControl 缓存策略, etag 可选强ETag, rangeHeader Range请求头
// 返回: *guigo.Resource 纯内存资源响应
func buildMemoryResource(method string, data []byte, contentType, cacheControl, etag, rangeHeader string) *guigo.Resource {
	size := int64(len(data))
	status := http.StatusOK
	body := data
	rawHeaders := "Accept-Ranges: bytes\r\nX-OFDGo-Build-Version: " + build.Version + "\r\n"
	if rangeHeader != "" && method == http.MethodGet {
		start, length, ok := parseByteRange(rangeHeader, size)
		if !ok {
			return nil
		}
		status = http.StatusPartialContent
		body = data[start : start+length]
		rawHeaders = fmt.Sprintf("Content-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: %s\r\n", start, start+length-1, size, length, build.Version)
	} else if method == http.MethodHead {
		rawHeaders = "Content-Length: " + strconv.FormatInt(size, 10) + "\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: " + build.Version + "\r\n"
	}
	if method == http.MethodHead || len(body) == 0 {
		body = emptyResourceBytes
	}
	return &guigo.Resource{
		StatusCode:   status,
		ContentType:  contentType,
		CacheControl: cacheControl,
		ETag:         etag,
		RawHeaders:   rawHeaders,
		Bytes:        body,
	}
}

// rawPayloadMessage 将页面文本、注解或对象字段归一化为可零拷贝内嵌的JSON原始字节
// 入参: value 原始字段值, fallback 空值回退JSON
// 返回: json.RawMessage 合法JSON原始字节
func rawPayloadMessage(value any, fallback string) json.RawMessage {
	rawBytes, rawText, _ := extractPayloadField(value, fallback)
	if len(rawBytes) > 0 {
		return json.RawMessage(rawBytes)
	}
	return json.RawMessage(rawText)
}

// putNoEscapeJSONBuffer 将未超过容量上限的无转义JSON编码缓冲重置并归还至对象池
// 入参: jb 待归还的编码缓冲
func putNoEscapeJSONBuffer(jb *noEscapeJSONBuffer) {
	if jb.buf.Cap() <= maxPooledNoEscapeJSONBuffer {
		jb.buf.Reset()
		noEscapeJSONPool.Put(jb)
	}
}

// marshalNoEscape 以不转义HTML字符的方式将值序列化为紧凑JSON字节切片并自动规整非有限浮点
// 入参: value 待编码值
// 返回: []byte JSON字节切片, error 编码错误
func marshalNoEscape(value any) ([]byte, error) {
	jb := noEscapeJSONPool.Get().(*noEscapeJSONBuffer)
	defer putNoEscapeJSONBuffer(jb)
	jb.buf.Reset()
	if err := webui.AppendNoEscapeJSON(&jb.buf, value); err != nil {
		return nil, err
	}
	raw := jb.buf.Bytes()
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, nil
}

// marshalNoEscapeFrameParts 以零拷贝多段切片拼装4字节小端长度前缀、无转义元数据JSON与尾部原始字节
// 入参: meta 元数据值, tail 尾部原始字节切片
// 返回: [][]byte 多段帧切片, func() 写完后归还缓冲池的释放回调, error 编码错误
func marshalNoEscapeFrameParts(meta any, tail []byte) ([][]byte, func(), error) {
	if len(tail) > 0 {
		return marshalNoEscapeFrameMultiParts(meta, [][]byte{tail})
	}
	return marshalNoEscapeFrameMultiParts(meta, nil)
}

// marshalNoEscapeFrameMultiParts 以零拷贝多段切片拼装4字节小端长度前缀、无转义元数据JSON与多块尾部原始字节
// 入参: meta 元数据值, tails 尾部多块原始字节切片列表
// 返回: [][]byte 多段帧切片, func() 写完后归还缓冲池的释放回调, error 编码错误
func marshalNoEscapeFrameMultiParts(meta any, tails [][]byte) ([][]byte, func(), error) {
	jb := noEscapeJSONPool.Get().(*noEscapeJSONBuffer)
	jb.buf.Reset()
	jb.buf.Write([]byte{0, 0, 0, 0})
	if err := webui.AppendNoEscapeJSON(&jb.buf, meta); err != nil {
		putNoEscapeJSONBuffer(jb)
		return nil, nil, err
	}
	raw := jb.buf.Bytes()
	metaLen := len(raw) - 4
	if metaLen > math.MaxUint32 {
		putNoEscapeJSONBuffer(jb)
		return nil, nil, fmt.Errorf("元数据体积超出帧上限")
	}
	binary.LittleEndian.PutUint32(raw[:4], uint32(metaLen))
	parts := make([][]byte, 1, 1+len(tails))
	parts[0] = raw
	for _, tail := range tails {
		if len(tail) > 0 {
			parts = append(parts, tail)
		}
	}
	var releaseOnce sync.Once
	discard := func() {
		releaseOnce.Do(func() {
			putNoEscapeJSONBuffer(jb)
		})
	}
	return parts, discard, nil
}

// marshalCallRawJSON 将响应值以无HTML转义与池化零拷贝方式封装为application/json直出Result
// 入参: value 响应值
// 返回: guigo.Result JSON原始直出结果, error 编码错误
func marshalCallRawJSON(value any) (guigo.Result, error) {
	jb := noEscapeJSONPool.Get().(*noEscapeJSONBuffer)
	jb.buf.Reset()
	if err := webui.AppendNoEscapeJSON(&jb.buf, value); err != nil {
		putNoEscapeJSONBuffer(jb)
		return guigo.Result{}, err
	}
	raw := jb.buf.Bytes()
	var releaseOnce sync.Once
	discard := func() {
		releaseOnce.Do(func() {
			putNoEscapeJSONBuffer(jb)
		})
	}
	return guigo.Result{RawBytes: raw, ContentType: "application/json", Discard: discard}, nil
}

// mayExceedInlinePayload 零假阴性快速判断结果序列化后是否有可能超过内联阈值
// 入参: value 已编码结果, limit 内联字节阈值
// 返回: bool 若可能超限需精确序列化则返回true
func mayExceedInlinePayload(value any, limit int) bool {
	rem := limit
	return estimateJSONUpperBound(value, &rem)
}

// estimateJSONUpperBound 保守扣减JSON序列化字节预算，预算耗尽或遇未展开结构体时返回true
// 入参: value 节点值, rem 剩余预算指针
// 返回: bool 是否可能超限
func estimateJSONUpperBound(value any, rem *int) bool {
	if *rem < 0 {
		return true
	}
	switch v := value.(type) {
	case nil:
		*rem -= 4
	case bool:
		*rem -= 5
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		*rem -= 24
	case json.Number:
		*rem -= len(v) + 2
	case json.RawMessage:
		*rem -= len(v)
	case string:
		*rem -= len(v)*6 + 2
	case []byte:
		*rem -= len(v)*2 + 2
	case webui.PureJSON:
		return estimateJSONUpperBound(v.Value, rem)
	case *webui.PureJSON:
		if v == nil {
			*rem -= 4
		} else {
			return estimateJSONUpperBound(v.Value, rem)
		}
	case []string:
		*rem -= 2 + len(v)
		if *rem < 0 {
			return true
		}
		for _, item := range v {
			*rem -= len(item)*6 + 2
			if *rem < 0 {
				return true
			}
		}
	case []int:
		*rem -= 2 + len(v)*25
	case []float64:
		*rem -= 2 + len(v)*25
	case []bool:
		*rem -= 2 + len(v)*6
	case map[string]string:
		*rem -= 2 + len(v)*4
		if *rem < 0 {
			return true
		}
		for k, item := range v {
			*rem -= (len(k)+len(item))*6 + 6
			if *rem < 0 {
				return true
			}
		}
	case map[string]int:
		*rem -= 2 + len(v)*4
		if *rem < 0 {
			return true
		}
		for k := range v {
			*rem -= len(k)*6 + 28
			if *rem < 0 {
				return true
			}
		}
	case map[string]bool:
		*rem -= 2 + len(v)*4
		if *rem < 0 {
			return true
		}
		for k := range v {
			*rem -= len(k)*6 + 10
			if *rem < 0 {
				return true
			}
		}
	case map[string]any:
		*rem -= 2 + len(v)*4
		if *rem < 0 {
			return true
		}
		for k, item := range v {
			*rem -= len(k)*6 + 4
			if estimateJSONUpperBound(item, rem) {
				return true
			}
		}
	case []any:
		*rem -= 2 + len(v)
		if *rem < 0 {
			return true
		}
		for _, item := range v {
			if estimateJSONUpperBound(item, rem) {
				return true
			}
		}
	default:
		return true
	}
	return *rem < 0
}

// defaultFontIndexCachePath 返回系统标准用户缓存目录下的字体元数据索引文件路径
// 返回: string 缓存文件路径，系统缓存目录不可用时返回空串
func defaultFontIndexCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "ofdgo", "font_index.json")
}

// loadFontIndexCache 从磁盘读取并校验版本、平台与语言匹配的系统字体元数据缓存
// 入参: cachePath 缓存文件路径, platform 平台标识, language 语言标识
// 返回: map[string]fontIndexEntry 规范路径到元数据的映射, bool 是否成功命中有效缓存
func loadFontIndexCache(cachePath string, platform, language uint16) (map[string]fontIndexEntry, bool) {
	data, err := os.ReadFile(cachePath)
	if err != nil || len(data) == 0 {
		return nil, false
	}
	var cache fontIndexCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, false
	}
	if cache.Version != fontIndexCacheVersion || cache.Platform != platform || cache.Language != language || cache.Entries == nil {
		return nil, false
	}
	return cache.Entries, true
}

// saveFontIndexCache 以同目录临时文件原子重命名的方式持久化系统字体元数据索引
// 入参: cachePath 缓存文件路径, cache 字体索引缓存内容
func saveFontIndexCache(cachePath string, cache fontIndexCache) {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	data, err := json.Marshal(cache)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "font_index_*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := basefile.Replace(tmpName, cachePath); err != nil {
		_ = os.Remove(tmpName)
	}
}

// newCallbackReadSeekCloser 创建带关闭回调的只读定位流包装器
// 入参: rs 底层只读定位流, closeFn 关闭时执行的释放回调
// 返回: *callbackReadSeekCloser 可关闭只读流
func newCallbackReadSeekCloser(rs io.ReadSeeker, closeFn func() error) *callbackReadSeekCloser {
	return &callbackReadSeekCloser{ReadSeeker: rs, closeFn: closeFn}
}

// isDevelopBuild 判断当前构建版本是否处于开发态
// 返回: bool 开发态返回true
func isDevelopBuild() bool {
	return build.DisplayVersion() == "develop"
}

// normalizeNativeStaticPath 归一化原生静态资产请求路径并拦截禁用资源与无效目录路径
// 入参: rawPath URL路径
// 返回: string 归一化资产相对名, bool 是否有效可访问
func normalizeNativeStaticPath(rawPath string) (string, bool) {
	if strings.Contains(rawPath, "\\") {
		return "", false
	}
	cleaned := path.Clean("/" + rawPath)
	if cleaned != "/" && strings.HasSuffix(rawPath, "/") {
		return "", false
	}
	if isBlockedStaticPath(cleaned) {
		return "", false
	}
	name := strings.TrimPrefix(cleaned, "/")
	if name == "" {
		return "index.html", true
	}
	if !fs.ValidPath(name) {
		return "", false
	}
	return name, true
}

// nativeAssetContentType 按标准扩展名推断静态资产媒体类型，避免受宿主机注册表污染
// 入参: name 资产文件名, data 文件原始字节
// 返回: string 媒体类型
func nativeAssetContentType(name string, data []byte) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".wasm":
		return "application/wasm"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".png":
		return "image/png"
	}
	if ctype := mime.TypeByExtension(filepath.Ext(name)); ctype != "" {
		return ctype
	}
	return http.DetectContentType(data[:min(len(data), 512)])
}

// isBlockedStaticPath 判断桌面端静态资源路径是否属于应屏蔽的浏览器WASM文件
// 入参: rawPath 请求URL路径
// 返回: bool 是否应拦截返回404
func isBlockedStaticPath(rawPath string) bool {
	base := strings.ToLower(path.Base(rawPath))
	switch base {
	case "ofdgo_wasm.js", "ofdgo_work.js", "wasm_exec.js":
		return true
	default:
		return strings.HasSuffix(base, ".wasm")
	}
}

// contentETag 计算字节内容的前16字节SHA-256强ETag
// 入参: data 响应字节内容
// 返回: string 带引号的强ETag值
func contentETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// nativeStaticAssetMeta 获取并缓存嵌入静态文件的强ETag与媒体类型
// 入参: name 嵌入静态文件相对路径
// 返回: staticAssetMeta 元信息, bool 是否存在
func nativeStaticAssetMeta(name string) (staticAssetMeta, bool) {
	if cached, ok := nativeStaticMetaCache.Load(name); ok {
		return cached.(staticAssetMeta), true
	}
	data, err := webuiassets.NativeFS.ReadFile(name)
	if err != nil {
		return staticAssetMeta{}, false
	}
	meta := staticAssetMeta{data: data, etag: contentETag(data), contentType: nativeAssetContentType(name, data)}
	actual, _ := nativeStaticMetaCache.LoadOrStore(name, meta)
	return actual.(staticAssetMeta), true
}

// matchETag 按RFC9110校验If-None-Match请求头是否命中目标强ETag
// 入参: header If-None-Match请求头值, target 目标强ETag
// 返回: bool 是否命中
func matchETag(header, target string) bool {
	if header == "" || target == "" {
		return false
	}
	header = strings.TrimSpace(header)
	if header == "*" {
		return true
	}
	for item := range strings.SplitSeq(header, ",") {
		candidate := strings.TrimSpace(item)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == target {
			return true
		}
	}
	return false
}

// hasConditionalHeaders 判断请求是否包含任意HTTP条件请求头
// 入参: r HTTP请求
// 返回: bool 是否含条件头
func hasConditionalHeaders(r *http.Request) bool {
	return r.Header.Get("If-None-Match") != "" || hasOtherConditionalHeaders(r)
}

// hasOtherConditionalHeaders 判断请求是否包含除If-None-Match外的其他HTTP条件头
// 入参: r HTTP请求
// 返回: bool 是否含其他条件头
func hasOtherConditionalHeaders(r *http.Request) bool {
	return r.Header.Get("If-Match") != "" ||
		r.Header.Get("If-Modified-Since") != "" ||
		r.Header.Get("If-Unmodified-Since") != "" ||
		r.Header.Get("If-Range") != ""
}

// hasFastOtherConditionalHeaders 通过FastResourceRequest定向查询除If-None-Match外的其他条件请求头
// 入参: req 同步快路径资源请求
// 返回: bool 是否含其他条件头
func hasFastOtherConditionalHeaders(req *guigo.FastResourceRequest) bool {
	return req.Header("If-Match") != "" ||
		req.Header("If-Modified-Since") != "" ||
		req.Header("If-Unmodified-Since") != "" ||
		req.Header("If-Range") != ""
}

// hasFastConditionalHeaders 通过FastResourceRequest定向查询全部HTTP条件请求头
// 入参: req 同步快路径资源请求
// 返回: bool 是否含条件头
func hasFastConditionalHeaders(req *guigo.FastResourceRequest) bool {
	return req.Header("If-None-Match") != "" || hasFastOtherConditionalHeaders(req)
}

// nativeLocalFontName 生成与前端fontManager.localName一致的系统字体主名称
// 入参: face 字体面信息
// 返回: string 带.ttf后缀的主名称
func nativeLocalFontName(face basefont.Face) string {
	name := face.FullName
	if name == "" {
		name = face.Family
	}
	if name == "" {
		name = face.PostScriptName
	}
	if name == "" {
		name = "local-font"
	}
	return name + ".ttf"
}

// buildNativeFontAliases 按与前端一致的样式优先级构建系统字体别名索引表
// 入参: entries 已扫描字体条目列表, disabled 可选禁用字体主名称集合
// 返回: []string 主名称平行切片, []string 去重后的别名键列表, map[string]int 别名到字体索引的映射
func buildNativeFontAliases(entries []nativeFontEntry, disabled map[string]bool) ([]string, []string, map[string]int) {
	type aliasChoice struct {
		name     string
		index    int
		priority int
	}
	primaryNames := make([]string, len(entries))
	byLower := make(map[string]aliasChoice, len(entries)*3)
	order := make([]string, 0, len(entries)*3)
	for i, entry := range entries {
		face := entry.face
		primary := nativeLocalFontName(face)
		primaryNames[i] = primary
		if disabled[primary] {
			continue
		}
		priority := 1
		if !face.Bold && !face.Italic {
			priority = 4
		} else if face.Bold && !face.Italic {
			priority = 3
		} else if !face.Bold {
			priority = 2
		}
		var names [4]string
		n := 0
		names[n] = primary
		n++
		if face.Family != "" {
			names[n] = face.Family + ".ttf"
			n++
		}
		if face.PostScriptName != "" {
			names[n] = face.PostScriptName + ".ttf"
			n++
		}
		if familyStyle := strings.TrimSpace(face.Family + " " + face.Style); familyStyle != "" {
			names[n] = familyStyle + ".ttf"
			n++
		}
		addAlias := func(alias string) {
			if alias == "" {
				return
			}
			lower := strings.ToLower(alias)
			prev, exists := byLower[lower]
			if !exists {
				byLower[lower] = aliasChoice{name: alias, index: i, priority: priority}
				order = append(order, lower)
				return
			}
			if priority > prev.priority {
				byLower[lower] = aliasChoice{name: alias, index: i, priority: priority}
			}
		}
		for _, alias := range names[:n] {
			addAlias(alias)
		}
		for _, alias := range face.Names {
			if alias != "" {
				addAlias(alias + ".ttf")
			}
		}
	}
	keys := make([]string, 0, len(order))
	aliasMap := make(map[string]int, len(order))
	for _, lower := range order {
		choice := byLower[lower]
		keys = append(keys, choice.name)
		aliasMap[choice.name] = choice.index
	}
	return primaryNames, keys, aliasMap
}

// parseDisabledFontSet 解析前端传入的禁用本地字体主名称集合
// 入参: value 禁用名称切片或空值
// 返回: map[string]bool 禁用字体主名称集合
func parseDisabledFontSet(value any) map[string]bool {
	switch list := value.(type) {
	case []any:
		if len(list) == 0 {
			return nil
		}
		out := make(map[string]bool, len(list))
		for _, item := range list {
			if name, ok := item.(string); ok && name != "" {
				out[name] = true
			}
		}
		return out
	case []string:
		if len(list) == 0 {
			return nil
		}
		out := make(map[string]bool, len(list))
		for _, name := range list {
			if name != "" {
				out[name] = true
			}
		}
		return out
	default:
		return nil
	}
}

// sfntCoversText 检查已解析SFNT字体是否完整覆盖样本文字中的所有非换行字符
// 入参: sfnt 字体实例, text 待检查样本文字
// 返回: bool 是否完整覆盖
func sfntCoversText(sfnt *basefont.SFNT, text string) bool {
	seen := make(map[rune]bool)
	for _, char := range text {
		if char == '\r' || char == '\n' || seen[char] {
			continue
		}
		seen[char] = true
		if sfnt.GlyphIndex(char) == 0 {
			return false
		}
	}
	return true
}

// disabledFontSetKey 将禁用字体主名称集合归一化为排序后的缓存键
// 入参: disabled 禁用字体集合
// 返回: string 规范化缓存键
func disabledFontSetKey(disabled map[string]bool) string {
	if len(disabled) == 0 {
		return ""
	}
	names := make([]string, 0, len(disabled))
	for name := range disabled {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, "\x00")
}

// extractOutputDirHandleID 从拼拆或批量转换选项中提取前端传入的托管目录句柄标识，非空非法值标记为拒绝
// 入参: callName 业务操作名, args 调用参数列表
// 返回: string 托管目录句柄标识, bool 是否显式传入outputDirHandle选项
func extractOutputDirHandleID(callName string, args []any) (string, bool) {
	switch callName {
	case "ofdgoToolSplit", "ofdgoToolStitch", "ofdgoToolExtract", "ofdgoToolMerge", "ofdgoConvertBatch":
	case "ofdgoConvertFile":
		if len(args) > 3 && args[3] != nil {
			return "", false
		}
	default:
		return "", false
	}
	if len(args) < 2 {
		return "", false
	}
	settings, ok := args[1].(map[string]any)
	if !ok {
		return "", false
	}
	raw, exists := settings["outputDirHandle"]
	if !exists || raw == nil {
		return "", false
	}
	if str, isStr := raw.(string); isStr {
		id := strings.TrimSpace(str)
		if id == "" {
			return "", false
		}
		return id, true
	}
	return handleID(raw), true
}

// get 查询缓存并在命中时刷新最近使用顺序
// 入参: key 字体缓存键
// 返回: []byte 字体数据, bool 是否命中
func (c *fontDataCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil {
		return nil, false
	}
	c.touch(entry)
	return entry.data, true
}

// put 写入字体缓存并按容量上限淘汰最久未使用的条目
// 入参: key 字体缓存键, data 字体数据
func (c *fontDataCache) put(key string, data []byte) {
	size := int64(len(data))
	if size > fontCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*fontCacheEntry)
	}
	if entry := c.entries[key]; entry != nil {
		c.bytes -= int64(len(entry.data))
		entry.data = data
		c.bytes += size
		c.touch(entry)
		for len(c.order) > 1 && c.bytes > fontCacheMaxBytes {
			c.evict()
		}
		return
	}
	for len(c.order) > 0 && (len(c.order) >= fontCacheMaxEntries || c.bytes+size > fontCacheMaxBytes) {
		c.evict()
	}
	entry := &fontCacheEntry{key: key, data: data}
	c.entries[key] = entry
	c.order = append(c.order, entry)
	c.bytes += size
}

// touch 将缓存条目移至最近使用队尾
// 入参: entry 缓存条目
func (c *fontDataCache) touch(entry *fontCacheEntry) {
	for i, item := range c.order {
		if item == entry {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = entry
			return
		}
	}
}

// evict 淘汰最久未使用的队头条目并清空引用
func (c *fontDataCache) evict() {
	evicted := c.order[0]
	c.order[0] = nil
	c.order = c.order[1:]
	delete(c.entries, evicted.key)
	c.bytes -= int64(len(evicted.data))
}

// clear 清空全部已缓存的系统字体数据
func (c *fontDataCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.order = nil
	c.bytes = 0
	c.mu.Unlock()
}

// tokenFor 获取或初始化指定会话当前的文档资源隔离令牌，仅在会话打开阶段创建新桶
// 入参: engineID 会话标识
// 返回: string 文档资源令牌
func (s *docResourceStore) tokenFor(engineID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token := s.engineTokens[engineID]; token != "" {
		return token
	}
	token := rand.Text()
	s.engineTokens[engineID] = token
	s.buckets[token] = &docResourceBucket{engineID: engineID, items: make(map[string]*docResourceEntry)}
	return token
}

// currentToken 只读查询指定会话当前有效的文档资源令牌，已关闭会话绝不重建孤儿桶
// 入参: engineID 会话标识
// 返回: string 文档资源令牌，未打开或已关闭时返回空字符串
func (s *docResourceStore) currentToken(engineID string) string {
	s.mu.RLock()
	token := s.engineTokens[engineID]
	s.mu.RUnlock()
	return token
}

// rotate 切换指定活跃会话的文档资源令牌并立即释放旧令牌占用的全部内存，已关闭会话不重建桶
// 入参: engineID 会话标识
// 返回: string 新文档资源令牌，已关闭时返回空字符串
func (s *docResourceStore) rotate(engineID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldToken := s.engineTokens[engineID]
	if oldToken == "" {
		return ""
	}
	s.removeBucketLocked(oldToken)
	token := rand.Text()
	s.engineTokens[engineID] = token
	s.buckets[token] = &docResourceBucket{engineID: engineID, items: make(map[string]*docResourceEntry)}
	return token
}

// has 在短读锁下高效判断指定会话与令牌桶中是否已缓存目标只读资源并置Clock访问位
// 入参: engineID 会话标识, token 文档令牌，空串时查询当前活跃令牌, name 资源名称
// 返回: bool 是否存在有效缓存
func (s *docResourceStore) has(engineID, token, name string) bool {
	if name == "" {
		return false
	}
	s.mu.RLock()
	if token == "" {
		token = s.engineTokens[engineID]
	}
	if token == "" || s.engineTokens[engineID] != token {
		s.mu.RUnlock()
		return false
	}
	bucket := s.buckets[token]
	if bucket == nil {
		s.mu.RUnlock()
		return false
	}
	entry := bucket.items[name]
	hit := entry != nil && len(entry.item.data) > 0
	if hit {
		entry.accessed.Store(true)
	}
	s.mu.RUnlock()
	return hit
}

// putLocked 在持写锁状态下将单条只读资源写入指定令牌桶并返回原生零拷贝直读路径
// 入参: bucket 目标文档令牌桶, token 文档令牌, name 资源名称, mimeType 媒体类型, data 只读字节, protected 本批禁止淘汰的资源名称集合
// 返回: string 原生资源路径，超出容量预算时返回空串
func (s *docResourceStore) putLocked(bucket *docResourceBucket, token, name, mimeType string, data []byte, protected map[string]struct{}) string {
	if name == "" || len(data) == 0 {
		return ""
	}
	size := int64(len(data))
	if s.maxBytes > 0 && size > s.maxBytes {
		return ""
	}
	var nextVersion uint64
	if existing := bucket.items[name]; existing != nil && len(existing.item.data) > 0 {
		same := isContentAddressedImageKey(name) || (len(existing.item.data) == len(data) && bytes.Equal(existing.item.data, data))
		if same {
			if existing.item.mime == "" && mimeType != "" {
				existing.item.mime = mimeType
			}
			existing.accessed.Store(true)
			s.touchLocked(existing)
			return docResourceURL(token, name, existing.version)
		}
		if mimeType == "" {
			mimeType = existing.item.mime
		}
		nextVersion = existing.version + 1
		s.unlinkLocked(existing)
		delete(bucket.items, name)
		oldSize := int64(len(existing.item.data))
		bucket.bytes -= oldSize
		s.totalBytes -= oldSize
		existing.item.data = nil
	}
	protectToken := ""
	if len(protected) > 0 {
		protectToken = token
	}
	evictLimit := s.maxBytes
	if evictLimit <= 0 {
		evictLimit = s.evictBytes
	}
	for evictLimit > 0 && s.totalBytes+size > evictLimit {
		if !s.evictOneLocked(protectToken, protected) {
			if s.maxBytes > 0 {
				return ""
			}
			break
		}
	}
	entry := &docResourceEntry{token: token, name: name, version: nextVersion, item: docResourceItem{mime: mimeType, data: data}}
	bucket.items[name] = entry
	s.linkTailLocked(entry)
	bucket.bytes += size
	s.totalBytes += size
	return docResourceURL(token, name, nextVersion)
}

// put 将只读资源写入指定令牌桶并返回原生零拷贝直读路径及令牌是否已过期
// 入参: engineID 会话标识, token 文档令牌, name 资源名称, mimeType 媒体类型, data 只读字节
// 返回: string 原生资源路径, bool 令牌是否已过期
func (s *docResourceStore) put(engineID, token, name, mimeType string, data []byte) (string, bool) {
	if name == "" || token == "" || len(data) == 0 {
		return "", token == ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engineTokens[engineID] != token {
		return "", true
	}
	bucket := s.buckets[token]
	if bucket == nil {
		return "", true
	}
	return s.putLocked(bucket, token, name, mimeType, data, nil), false
}

// syncBatch 在单次锁内同步整页资源的写入与只读查询，全查询走单次读锁，含写入走单次写锁并保护本批资源不被同批写入淘汰
// 入参: engineID 会话标识, token 文档令牌, items 整页资源项列表（非空data写入，空data查询）
// 返回: []docResourceLookupResult 各条目路径与命中状态, bool 令牌是否已过期
func (s *docResourceStore) syncBatch(engineID, token string, items []docResourcePutItem) ([]docResourceLookupResult, bool) {
	if len(items) == 0 {
		return nil, false
	}
	writeCount := 0
	for i := range items {
		if len(items[i].data) > 0 {
			writeCount++
		}
	}
	results := make([]docResourceLookupResult, len(items))
	if writeCount == 0 {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if token == "" {
			token = s.engineTokens[engineID]
		}
		if token == "" || s.engineTokens[engineID] != token {
			return results, true
		}
		bucket := s.buckets[token]
		if bucket == nil {
			return results, true
		}
		for i, item := range items {
			if item.name == "" {
				continue
			}
			entry := bucket.items[item.name]
			if entry == nil || len(entry.item.data) == 0 {
				continue
			}
			entry.accessed.Store(true)
			results[i] = docResourceLookupResult{url: docResourceURL(token, item.name, entry.version), size: len(entry.item.data), hit: true}
		}
		return results, false
	}
	if token == "" {
		return results, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engineTokens[engineID] != token {
		return results, true
	}
	bucket := s.buckets[token]
	if bucket == nil {
		return results, true
	}
	var protected map[string]struct{}
	if len(items) > 1 {
		protected = make(map[string]struct{}, len(items))
	}
	for i, item := range items {
		if len(item.data) > 0 || item.name == "" {
			continue
		}
		entry := bucket.items[item.name]
		if entry == nil || len(entry.item.data) == 0 {
			continue
		}
		entry.accessed.Store(true)
		s.touchLocked(entry)
		results[i] = docResourceLookupResult{url: docResourceURL(token, item.name, entry.version), size: len(entry.item.data), hit: true}
		if protected != nil {
			protected[item.name] = struct{}{}
		}
	}
	for i, item := range items {
		if len(item.data) == 0 {
			continue
		}
		if resURL := s.putLocked(bucket, token, item.name, item.mimeType, item.data, protected); resURL != "" {
			results[i] = docResourceLookupResult{url: resURL, size: len(item.data), hit: true}
			if protected != nil && item.name != "" {
				protected[item.name] = struct{}{}
			}
		}
	}
	return results, false
}

// filterExisting 在单次读锁内批量过滤仍存在于当前令牌桶中的已知资源名切片
// 入参: engineID 会话标识, token 文档令牌, list 已知资源名切片
// 返回: []any 过滤后保留的资源名切片
func (s *docResourceStore) filterExisting(engineID, token string, list []any) []any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if token == "" {
		token = s.engineTokens[engineID]
	}
	if token == "" || s.engineTokens[engineID] != token {
		return []any{}
	}
	bucket := s.buckets[token]
	if bucket == nil || len(bucket.items) == 0 {
		return []any{}
	}
	kept := make([]any, 0, min(len(list), len(bucket.items)))
	for _, item := range list {
		if name, ok := item.(string); ok && name != "" {
			if entry := bucket.items[name]; entry != nil && len(entry.item.data) > 0 {
				kept = append(kept, name)
			}
		}
	}
	return kept
}

// filterExistingStrings 在单次读锁内批量过滤仍存在于当前令牌桶中的字符串资源名切片
// 入参: engineID 会话标识, token 文档令牌, list 已知资源名字符串切片
// 返回: []string 过滤后保留的资源名切片
func (s *docResourceStore) filterExistingStrings(engineID, token string, list []string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if token == "" {
		token = s.engineTokens[engineID]
	}
	if token == "" || s.engineTokens[engineID] != token {
		return []string{}
	}
	bucket := s.buckets[token]
	if bucket == nil || len(bucket.items) == 0 {
		return []string{}
	}
	kept := make([]string, 0, min(len(list), len(bucket.items)))
	for _, name := range list {
		if name != "" {
			if entry := bucket.items[name]; entry != nil && len(entry.item.data) > 0 {
				kept = append(kept, name)
			}
		}
	}
	return kept
}

// lookup 在读锁下查询指定会话与令牌中已登记的资源路径及大小并置Clock访问位
// 入参: engineID 会话标识, token 文档令牌, name 资源名称
// 返回: string 资源路径, int 资源字节数, bool 是否命中
func (s *docResourceStore) lookup(engineID, token, name string) (string, int, bool) {
	if name == "" {
		return "", 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if token == "" {
		token = s.engineTokens[engineID]
	}
	if token == "" || s.engineTokens[engineID] != token {
		return "", 0, false
	}
	bucket := s.buckets[token]
	if bucket == nil {
		return "", 0, false
	}
	entry := bucket.items[name]
	if entry == nil || len(entry.item.data) == 0 {
		return "", 0, false
	}
	entry.accessed.Store(true)
	return docResourceURL(token, name, entry.version), len(entry.item.data), true
}

// get 在读锁下按令牌和资源名只读获取内存资源内容并置Clock访问位
// 入参: token 文档令牌, name 资源名称
// 返回: docResourceItem 资源条目, bool 是否命中
func (s *docResourceStore) get(token, name string) (docResourceItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	bucket := s.buckets[token]
	if bucket == nil {
		return docResourceItem{}, false
	}
	entry := bucket.items[name]
	if entry == nil || len(entry.item.data) == 0 {
		return docResourceItem{}, false
	}
	entry.accessed.Store(true)
	return entry.item, true
}

// clearEngine 释放指定会话持有的全部文档只读资源
// 入参: engineID 会话标识
func (s *docResourceStore) clearEngine(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token := s.engineTokens[engineID]; token != "" {
		s.removeBucketLocked(token)
		delete(s.engineTokens, engineID)
	}
}

// clearAll 清空整个窗口持有的全部文档只读资源
func (s *docResourceStore) clearAll() {
	s.mu.Lock()
	for _, bucket := range s.buckets {
		for _, entry := range bucket.items {
			entry.prev = nil
			entry.next = nil
			entry.item.data = nil
		}
	}
	s.engineTokens = make(map[string]string)
	s.buckets = make(map[string]*docResourceBucket)
	s.lruHead = nil
	s.lruTail = nil
	s.totalBytes = 0
	s.mu.Unlock()
}

// removeBucketLocked 在持锁状态下销毁指定令牌桶并从全局LRU链表摘除其全部条目
// 入参: token 文档资源令牌
func (s *docResourceStore) removeBucketLocked(token string) {
	bucket := s.buckets[token]
	if bucket == nil {
		return
	}
	for _, entry := range bucket.items {
		s.unlinkLocked(entry)
		entry.item.data = nil
	}
	s.totalBytes -= bucket.bytes
	delete(s.buckets, token)
}

// linkTailLocked 在持锁状态下将节点挂入全局LRU链表尾部
// 入参: entry 文档资源节点
func (s *docResourceStore) linkTailLocked(entry *docResourceEntry) {
	entry.prev = s.lruTail
	entry.next = nil
	if s.lruTail != nil {
		s.lruTail.next = entry
	} else {
		s.lruHead = entry
	}
	s.lruTail = entry
}

// unlinkLocked 在持锁状态下将节点从全局LRU链表摘除
// 入参: entry 文档资源节点
func (s *docResourceStore) unlinkLocked(entry *docResourceEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else if s.lruHead == entry {
		s.lruHead = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else if s.lruTail == entry {
		s.lruTail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

// touchLocked 在持锁状态下将命中节点移至全局LRU链表最近访问尾部
// 入参: entry 文档资源节点
func (s *docResourceStore) touchLocked(entry *docResourceEntry) {
	if entry == s.lruTail {
		return
	}
	s.unlinkLocked(entry)
	s.linkTailLocked(entry)
}

// evictOneLocked 在持锁状态下按Second-Chance Clock策略淘汰全局最久未访问的一条非保护只读资源
// 入参: protectToken 本批保护令牌, protected 本批禁止淘汰的资源名称集合
// 返回: bool 是否成功淘汰一条资源
func (s *docResourceStore) evictOneLocked(protectToken string, protected map[string]struct{}) bool {
	if s.lruHead == nil {
		return false
	}
	scanned := 0
	for pass := 0; pass < 2; pass++ {
		for cur := s.lruHead; cur != nil; {
			next := cur.next
			if protectToken != "" && cur.token == protectToken {
				if _, ok := protected[cur.name]; ok {
					cur = next
					continue
				}
			}
			if pass == 0 && scanned < 64 && cur.accessed.Swap(false) {
				s.touchLocked(cur)
				scanned++
				cur = next
				continue
			}
			s.unlinkLocked(cur)
			if bucket := s.buckets[cur.token]; bucket != nil {
				if current := bucket.items[cur.name]; current == cur {
					delete(bucket.items, cur.name)
					size := int64(len(cur.item.data))
					bucket.bytes -= size
					s.totalBytes -= size
				}
			}
			cur.item.data = nil
			return true
		}
	}
	return false
}

// readerAt 返回内存流条目的零拷贝随机读取器
// 返回: io.ReaderAt 随机读取器
func (item *svgStreamItem) readerAt() io.ReaderAt {
	if len(item.data) > 0 {
		return bytes.NewReader(item.data)
	}
	return strings.NewReader(item.text)
}

// readSeeker 返回内存流条目的零拷贝顺序定位读取器
// 返回: io.ReadSeeker 顺序定位读取器
func (item *svgStreamItem) readSeeker() io.ReadSeeker {
	if len(item.data) > 0 {
		return bytes.NewReader(item.data)
	}
	return strings.NewReader(item.text)
}

// openEngine 为新打开的会话登记初始文档令牌与打印流令牌
// 入参: engineID 会话标识, docToken 文档资源令牌
func (s *svgStreamStore) openEngine(engineID, docToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.docTokens == nil {
		s.docTokens = make(map[string]string)
	}
	if docToken != "" {
		s.docTokens[engineID] = docToken
	}
	if s.printTokens == nil {
		s.printTokens = make(map[string]uint64)
	}
	if s.printTokens[engineID] == 0 {
		s.nextPrintToken++
		s.printTokens[engineID] = s.nextPrintToken
	}
}

// rotateDocToken 切换文档时清理旧阅读及打印流并仅对活跃会话更新文档令牌，防已关闭引擎复活
// 入参: engineID 会话标识, newToken 新文档资源令牌
func (s *svgStreamStore) rotateDocToken(engineID, newToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearViewEngineLocked(engineID)
	s.clearPrintEngineLocked(engineID)
	if s.closed || newToken == "" || s.docTokens[engineID] == "" {
		delete(s.docTokens, engineID)
		delete(s.printTokens, engineID)
	} else {
		s.docTokens[engineID] = newToken
		if s.printTokens[engineID] != 0 {
			s.nextPrintToken++
			s.printTokens[engineID] = s.nextPrintToken
		}
	}
	s.ensureTimerLocked(time.Now())
}

// putSVGForDoc 校验活跃文档令牌后以零拷贝字符串登记一次性大SVG阅读流
// 入参: engineID 会话标识, docToken 文档资源令牌, svgText SVG文本
// 返回: string 一次性SVG流路径, bool 文档令牌是否已失效或会话已关闭
func (s *svgStreamStore) putSVGForDoc(engineID, docToken, svgText string) (string, bool) {
	return s.putStream(engineID, docToken, true, nil, svgText, "/__native/svg/", "image/svg+xml; charset=utf-8", false)
}

// putPayloadForDoc 校验活跃文档令牌后登记一次性JSON大载荷流，受独立硬上限隔离保护不挤占SVG流池
// 入参: engineID 会话标识, docToken 文档资源令牌, data 字节载荷, text 文本载荷
// 返回: string 一次性载荷流路径, bool 文档令牌是否已失效或会话已关闭
func (s *svgStreamStore) putPayloadForDoc(engineID, docToken string, data []byte, text string) (string, bool) {
	return s.putStream(engineID, docToken, true, data, text, "/__native/payload/", "application/json; charset=utf-8", true)
}

// putStream 统一将SVG或JSON载荷写入各自独立预算的一次性流池并维护TTL、文档代数校验与淘汰上限
// 入参: engineID 会话标识, docToken 文档资源令牌, checkToken 是否强制校验docToken, data 字节载荷, text 文本载荷, prefix 路由前缀, contentType 响应类型, isPayload 是否写入独立JSON载荷池
// 返回: string 一次性流路径, bool 文档令牌是否已失效或存储已关闭
func (s *svgStreamStore) putStream(engineID, docToken string, checkToken bool, data []byte, text, prefix, contentType string, isPayload bool) (string, bool) {
	size := int64(len(data))
	if size == 0 {
		size = int64(len(text))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", true
	}
	if checkToken {
		if docToken == "" || s.docTokens[engineID] != docToken {
			return "", true
		}
	} else if activeToken := s.docTokens[engineID]; activeToken != "" {
		docToken = activeToken
	}
	items := s.items
	order := &s.order
	total := &s.totalBytes
	limit := s.maxBytes
	if isPayload {
		if s.payloadItems == nil {
			s.payloadItems = make(map[string]*svgStreamItem)
		}
		items = s.payloadItems
		order = &s.payloadOrder
		total = &s.payloadBytes
		limit = s.payloadMaxBytes
	}
	if limit > 0 && size > limit {
		return "", false
	}
	now := time.Now()
	s.pruneExpiredLocked(now)
	evictLimit := limit
	if evictLimit <= 0 {
		evictLimit = s.evictBytes
	}
	for evictLimit > 0 && len(*order) > 0 && *total+size > evictLimit {
		if !s.evictOldestFromLocked(items, order, total) {
			break
		}
	}
	if limit > 0 && *total+size > limit {
		return "", false
	}
	id := rand.Text()
	items[id] = &svgStreamItem{engineID: engineID, docToken: docToken, contentType: contentType, data: data, text: text, size: size, createdAt: now}
	*order = append(*order, id)
	*total += size
	s.ensureTimerLocked(now)
	return prefix + id, false
}

// currentPrintToken 读取指定会话当前有效的打印流令牌，未登记或已关闭返回0
// 入参: engineID 会话标识
// 返回: uint64 当前打印流令牌
func (s *svgStreamStore) currentPrintToken(engineID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0
	}
	return s.printTokens[engineID]
}

// putPrintSide 登记绑定纸面索引的打印大SVG字节流，超限淘汰后支持按需重建兜底
// 入参: engineID 会话标识, token 打印流令牌, side 零基纸面索引, data SVG字节数据
// 返回: string 打印SVG流路径
func (s *svgStreamStore) putPrintSide(engineID string, token uint64, side int, data []byte) string {
	return s.putPrintStream(engineID, token, side, data, "")
}

// putPrintSideText 登记绑定纸面索引的打印大SVG文本流，超限淘汰后支持按需重建兜底
// 入参: engineID 会话标识, token 打印流令牌, side 零基纸面索引, svgText SVG文本
// 返回: string 打印SVG流路径
func (s *svgStreamStore) putPrintSideText(engineID string, token uint64, side int, svgText string) string {
	return s.putPrintStream(engineID, token, side, nil, svgText)
}

// putPrintStream 将字节或文本形式的打印纸面大SVG写入独立打印流池
// 入参: engineID 会话标识, token 调用前快照的打印流令牌, side 零基纸面索引，未知传-1, data 字节数据, text 文本数据
// 返回: string 打印SVG流路径
func (s *svgStreamStore) putPrintStream(engineID string, token uint64, side int, data []byte, text string) string {
	size := int64(len(data))
	if size == 0 {
		size = int64(len(text))
	}
	if s.printMaxBytes > 0 && size > s.printMaxBytes {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || token == 0 || s.printTokens[engineID] != token {
		return ""
	}
	if s.printItems == nil {
		s.printItems = make(map[string]*svgStreamItem)
	}
	evictLimit := s.printMaxBytes
	if evictLimit <= 0 {
		evictLimit = s.evictBytes
	}
	for evictLimit > 0 && len(s.printOrder) > 0 && s.printBytes+size > evictLimit {
		if !s.evictOldestPrintLocked() {
			break
		}
	}
	if s.printMaxBytes > 0 && s.printBytes+size > s.printMaxBytes {
		return ""
	}
	id := rand.Text()
	s.printItems[id] = &svgStreamItem{engineID: engineID, contentType: "image/svg+xml; charset=utf-8", data: data, text: text, size: size, createdAt: time.Now(), printSide: side, printToken: token}
	s.printOrder = append(s.printOrder, id)
	s.printBytes += size
	return "/__native/svg/" + id
}

// lookupEvictedPrint 查询被超限淘汰的打印纸面流重建元信息，令牌失效或已关闭时返回false
// 入参: id 流标识
// 返回: printSideRef 重建元信息, bool 是否可重建
func (s *svgStreamStore) lookupEvictedPrint(id string) (printSideRef, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.printEvicted == nil {
		return printSideRef{}, false
	}
	ref, ok := s.printEvicted[id]
	if !ok || ref.side < 0 || ref.token == 0 || s.printTokens[ref.engineID] != ref.token {
		if ok {
			delete(s.printEvicted, id)
		}
		return printSideRef{}, false
	}
	return ref, true
}

// restoreEvictedPrint 将按需重建后的打印纸面大SVG以原标识回填打印流池，并区分令牌有效性与缓存超限
// 入参: id 原流标识, ref 重建元信息, data 字节数据, text 文本数据
// 返回: bool 是否回填缓存成功, bool 打印令牌是否仍然有效
func (s *svgStreamStore) restoreEvictedPrint(id string, ref printSideRef, data []byte, text string) (bool, bool) {
	size := int64(len(data))
	if size == 0 {
		size = int64(len(text))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ref.token == 0 || s.printTokens[ref.engineID] != ref.token {
		delete(s.printEvicted, id)
		return false, false
	}
	if size == 0 || (s.printMaxBytes > 0 && size > s.printMaxBytes) {
		return false, true
	}
	if s.printItems == nil {
		s.printItems = make(map[string]*svgStreamItem)
	}
	if _, exists := s.printItems[id]; exists {
		delete(s.printEvicted, id)
		return true, true
	}
	evictLimit := s.printMaxBytes
	if evictLimit <= 0 {
		evictLimit = s.evictBytes
	}
	for evictLimit > 0 && len(s.printOrder) > 0 && s.printBytes+size > evictLimit {
		if !s.evictOldestPrintLocked() {
			break
		}
	}
	if s.printMaxBytes > 0 && s.printBytes+size > s.printMaxBytes {
		return false, true
	}
	delete(s.printEvicted, id)
	s.printItems[id] = &svgStreamItem{engineID: ref.engineID, contentType: "image/svg+xml; charset=utf-8", data: data, text: text, size: size, createdAt: time.Now(), printSide: ref.side, printToken: ref.token}
	s.printOrder = append(s.printOrder, id)
	s.printBytes += size
	return true, true
}

// acquireReader 获取一次性阅读流或打印流的零拷贝读取接口、大小与媒体类型
// 入参: id 流标识, track 阅读流是否计入活跃读取者引用计数, wantPayload 是否为JSON载荷流路由
// 返回: io.ReaderAt 随机读取器, io.ReadSeeker 顺序读取器, int64 字节大小, string 媒体类型, func(bool) 释放回调, bool 是否命中, bool 是否为打印流
func (s *svgStreamStore) acquireReader(id string, track, wantPayload bool) (io.ReaderAt, io.ReadSeeker, int64, string, func(bool), bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wantPayload {
		item := s.payloadItems[id]
		if item == nil {
			return nil, nil, 0, "", nil, false, false
		}
		ct := item.contentType
		if ct == "" {
			ct = "application/json; charset=utf-8"
		}
		ra, rs, size := item.readerAt(), item.readSeeker(), item.size
		if !track {
			return ra, rs, size, ct, nil, true, false
		}
		item.readers++
		var once sync.Once
		return ra, rs, size, ct, func(remove bool) {
			once.Do(func() { s.releaseItem(id, item, true, remove) })
		}, true, false
	}
	if item := s.printItems[id]; item != nil {
		ct := item.contentType
		if ct == "" {
			ct = "image/svg+xml; charset=utf-8"
		}
		return item.readerAt(), item.readSeeker(), item.size, ct, nil, true, true
	}
	item := s.items[id]
	if item == nil {
		return nil, nil, 0, "", nil, false, false
	}
	ct := item.contentType
	if ct == "" {
		ct = "image/svg+xml; charset=utf-8"
	}
	ra, rs, size := item.readerAt(), item.readSeeker(), item.size
	if !track {
		return ra, rs, size, ct, nil, true, false
	}
	item.readers++
	var once sync.Once
	return ra, rs, size, ct, func(remove bool) {
		once.Do(func() { s.releaseItem(id, item, false, remove) })
	}, true, false
}

// takeBytes 在单次加锁内按方法与范围头取出上限以内的只读字节切片，一次性流读至末尾时立即释放配额
// 入参: id 流标识, wantPayload 是否为JSON载荷流, isGet 是否为GET请求, rangeHeader Range请求头, maxBytes 允许直出的字节上限
// 返回: []byte 响应字节切片, int64 完整流字节数, int64 范围起始偏移, int64 范围长度, string 媒体类型, bool 是否打印流, bool 是否命中
func (s *svgStreamStore) takeBytes(id string, wantPayload, isGet bool, rangeHeader string, maxBytes int64) ([]byte, int64, int64, int64, string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var item *svgStreamItem
	var items map[string]*svgStreamItem
	var order *[]string
	var total *int64
	var defaultCT string
	isPrint := false
	if wantPayload {
		item = s.payloadItems[id]
		items, order, total = s.payloadItems, &s.payloadOrder, &s.payloadBytes
		defaultCT = "application/json; charset=utf-8"
	} else if p := s.printItems[id]; p != nil {
		item = p
		isPrint = true
		defaultCT = "image/svg+xml; charset=utf-8"
	} else {
		item = s.items[id]
		items, order, total = s.items, &s.order, &s.totalBytes
		defaultCT = "image/svg+xml; charset=utf-8"
	}
	if item == nil {
		return nil, 0, 0, 0, "", false, false
	}
	size := item.size
	start, length := int64(0), size
	if isGet && rangeHeader != "" {
		var ok bool
		start, length, ok = parseByteRange(rangeHeader, size)
		if !ok {
			return nil, 0, 0, 0, "", false, false
		}
	}
	if isGet && maxBytes > 0 && length > maxBytes {
		return nil, 0, 0, 0, "", false, false
	}
	ct := item.contentType
	if ct == "" {
		ct = defaultCT
	}
	var slice []byte
	if !isGet || length == 0 {
		slice = emptyResourceBytes
	} else if len(item.data) > 0 {
		raw := item.data
		slice = raw[start : start+length]
	} else {
		slice = []byte(item.text[start : start+length])
	}
	if !isPrint && isGet && start+length >= size {
		if item.readers == 0 {
			s.deleteFromLocked(id, items, order, total)
			s.ensureTimerLocked(time.Now())
		} else {
			item.removePending = true
		}
	}
	return slice, size, start, length, ct, isPrint, true
}

// releaseItem 对称减少一次性阅读或载荷流读取计数并在读完或超时后回收条目
// 入参: id 流标识, item 目标条目, isPayload 是否属于独立JSON载荷池, remove 是否删除该条目
func (s *svgStreamStore) releaseItem(id string, item *svgStreamItem, isPayload, remove bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.readers > 0 {
		item.readers--
	}
	if remove {
		item.removePending = true
	}
	now := time.Now()
	var current *svgStreamItem
	if isPayload {
		current = s.payloadItems[id]
	} else {
		current = s.items[id]
	}
	if current == item && item.readers == 0 && (item.removePending || now.Sub(item.createdAt) > svgStreamTTL) {
		s.deleteLocked(id)
	}
	s.ensureTimerLocked(now)
}

// delete 立即从内存释放指定大SVG流条目
// 入参: id 流标识
func (s *svgStreamStore) delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteLocked(id)
	s.ensureTimerLocked(time.Now())
}

// deleteByURL 按大SVG流或JSON大载荷流路径立即释放指定内存流条目
// 入参: rawURL 内存流路径
func (s *svgStreamStore) deleteByURL(rawURL string) {
	id, ok := strings.CutPrefix(rawURL, "/__native/svg/")
	if !ok {
		id, ok = strings.CutPrefix(rawURL, "/__native/payload/")
	}
	if !ok || id == "" || strings.Contains(id, "/") {
		return
	}
	s.delete(id)
}

// clearEngine 清理指定会话的全部阅读与打印纸面大SVG流并递增打印流令牌
// 入参: engineID 会话标识
func (s *svgStreamStore) clearEngine(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearViewEngineLocked(engineID)
	s.clearPrintEngineLocked(engineID)
	if s.printTokens[engineID] != 0 {
		s.nextPrintToken++
		s.printTokens[engineID] = s.nextPrintToken
	}
	s.ensureTimerLocked(time.Now())
}

// closeEngine 清理已关闭会话的全部阅读与打印纸面大SVG流并移除文档与打印流令牌
// 入参: engineID 会话标识
func (s *svgStreamStore) closeEngine(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearViewEngineLocked(engineID)
	s.clearPrintEngineLocked(engineID)
	delete(s.docTokens, engineID)
	delete(s.printTokens, engineID)
	s.ensureTimerLocked(time.Now())
}

// clearEnginePrint 仅清理指定会话的打印纸面大SVG流并递增打印流令牌
// 入参: engineID 会话标识
func (s *svgStreamStore) clearEnginePrint(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearPrintEngineLocked(engineID)
	if s.printTokens[engineID] != 0 {
		s.nextPrintToken++
		s.printTokens[engineID] = s.nextPrintToken
	}
}

// clearViewEngineLocked 在持锁状态下清理指定会话的一次性阅读大SVG流与JSON大载荷流
// 入参: engineID 会话标识
func (s *svgStreamStore) clearViewEngineLocked(engineID string) {
	s.clearEngineFromLocked(engineID, s.items, &s.order, &s.totalBytes)
	s.clearEngineFromLocked(engineID, s.payloadItems, &s.payloadOrder, &s.payloadBytes)
}

// clearPrintEngineLocked 在持锁状态下清理指定会话的独立打印纸面大SVG流及淘汰索引
// 入参: engineID 会话标识
func (s *svgStreamStore) clearPrintEngineLocked(engineID string) {
	s.clearEngineFromLocked(engineID, s.printItems, &s.printOrder, &s.printBytes)
	for id, ref := range s.printEvicted {
		if ref.engineID == engineID {
			delete(s.printEvicted, id)
		}
	}
}

// clearEngineFromLocked 在持锁状态下清理指定流池中归属目标会话的全部条目
// 入参: engineID 会话标识, items 流池映射, order 流池顺序切片指针, total 字节计数指针
func (s *svgStreamStore) clearEngineFromLocked(engineID string, items map[string]*svgStreamItem, order *[]string, total *int64) {
	kept := (*order)[:0]
	for _, id := range *order {
		item := items[id]
		if item == nil {
			continue
		}
		if item.engineID == engineID {
			*total -= item.size
			item.data = nil
			item.text = ""
			delete(items, id)
			continue
		}
		kept = append(kept, id)
	}
	for i := len(kept); i < len(*order); i++ {
		(*order)[i] = ""
	}
	*order = kept
}

// close 停止后台定时清理器并清空全部阅读、载荷及打印大SVG内存流
func (s *svgStreamStore) close() {
	s.mu.Lock()
	s.closed = true
	s.stopTimerLocked()
	for id, item := range s.items {
		item.data = nil
		item.text = ""
		delete(s.items, id)
	}
	s.order = nil
	s.totalBytes = 0
	for id, item := range s.payloadItems {
		item.data = nil
		item.text = ""
		delete(s.payloadItems, id)
	}
	s.payloadOrder = nil
	s.payloadBytes = 0
	s.docTokens = nil
	for id, item := range s.printItems {
		item.data = nil
		item.text = ""
		delete(s.printItems, id)
	}
	s.printOrder = nil
	s.printBytes = 0
	s.printEvicted = nil
	s.printTokens = nil
	s.mu.Unlock()
}

// pruneExpired 在后台定时器触发时清理过期且无活跃读取者的阅读流与载荷流并重调度下次清理
// 入参: gen 定时器代数，用于忽略过期回调
func (s *svgStreamStore) pruneExpired(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.timerGen != gen {
		return
	}
	s.timer = nil
	s.timerAt = time.Time{}
	now := time.Now()
	s.pruneExpiredLocked(now)
	s.ensureTimerLocked(now)
}

// ensureTimerLocked 在持锁状态下按最早未读条目的过期时刻按需启停或提前后台清理定时器
// 入参: now 当前时间
func (s *svgStreamStore) ensureTimerLocked(now time.Time) {
	if s.closed {
		s.stopTimerLocked()
		return
	}
	var earliest *svgStreamItem
	scan := func(items map[string]*svgStreamItem, order []string) {
		for _, id := range order {
			item := items[id]
			if item == nil || item.readers > 0 {
				continue
			}
			if earliest == nil || item.createdAt.Before(earliest.createdAt) {
				earliest = item
			}
		}
	}
	scan(s.items, s.order)
	scan(s.payloadItems, s.payloadOrder)
	if earliest == nil {
		s.stopTimerLocked()
		return
	}
	deadline := earliest.createdAt.Add(svgStreamTTL)
	if s.timer != nil && !deadline.Before(s.timerAt) {
		return
	}
	s.stopTimerLocked()
	delay := max(time.Duration(0), deadline.Sub(now))
	s.timerGen++
	gen := s.timerGen
	s.timerAt = deadline
	s.timer = time.AfterFunc(delay, func() { s.pruneExpired(gen) })
}

// stopTimerLocked 在持锁状态下停止并失效当前后台清理定时器
func (s *svgStreamStore) stopTimerLocked() {
	s.timerGen++
	s.timerAt = time.Time{}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// pruneExpiredLocked 清理超过生存时间且无活跃读取者的残留SVG与载荷流
// 入参: now 当前时间
func (s *svgStreamStore) pruneExpiredLocked(now time.Time) {
	s.pruneExpiredFromLocked(now, s.items, &s.order, &s.totalBytes)
	s.pruneExpiredFromLocked(now, s.payloadItems, &s.payloadOrder, &s.payloadBytes)
}

// pruneExpiredFromLocked 清理指定流池中超过生存时间且无活跃读取者的条目
// 入参: now 当前时间, items 流池映射, order 流池顺序切片指针, total 字节计数指针
func (s *svgStreamStore) pruneExpiredFromLocked(now time.Time, items map[string]*svgStreamItem, order *[]string, total *int64) {
	kept := (*order)[:0]
	for _, id := range *order {
		item := items[id]
		if item == nil {
			continue
		}
		if item.readers == 0 && now.Sub(item.createdAt) > svgStreamTTL {
			*total -= item.size
			item.data = nil
			item.text = ""
			delete(items, id)
			continue
		}
		kept = append(kept, id)
	}
	for i := len(kept); i < len(*order); i++ {
		(*order)[i] = ""
	}
	*order = kept
}

// evictOldestFromLocked 淘汰指定流池中最早登记且无活跃读取者的条目
// 入参: items 流池映射, order 流池顺序切片指针, total 字节计数指针
// 返回: bool 是否成功淘汰
func (s *svgStreamStore) evictOldestFromLocked(items map[string]*svgStreamItem, order *[]string, total *int64) bool {
	for i, id := range *order {
		item := items[id]
		if item == nil {
			copy((*order)[i:], (*order)[i+1:])
			(*order)[len(*order)-1] = ""
			*order = (*order)[:len(*order)-1]
			return true
		}
		if item.readers > 0 {
			continue
		}
		*total -= item.size
		item.data = nil
		item.text = ""
		delete(items, id)
		copy((*order)[i:], (*order)[i+1:])
		(*order)[len(*order)-1] = ""
		*order = (*order)[:len(*order)-1]
		return true
	}
	return false
}

// evictOldestPrintLocked 淘汰打印流池中最早登记的打印纸面流，保留绑定纸面索引的重建元信息
// 返回: bool 是否成功淘汰
func (s *svgStreamStore) evictOldestPrintLocked() bool {
	if len(s.printOrder) == 0 {
		return false
	}
	id := s.printOrder[0]
	copy(s.printOrder, s.printOrder[1:])
	s.printOrder[len(s.printOrder)-1] = ""
	s.printOrder = s.printOrder[:len(s.printOrder)-1]
	item := s.printItems[id]
	if item == nil {
		return true
	}
	if item.printSide >= 0 && item.printToken != 0 && s.printTokens[item.engineID] == item.printToken {
		if s.printEvicted == nil {
			s.printEvicted = make(map[string]printSideRef)
		}
		s.printEvicted[id] = printSideRef{engineID: item.engineID, token: item.printToken, side: item.printSide}
	}
	s.printBytes -= item.size
	item.data = nil
	item.text = ""
	delete(s.printItems, id)
	return true
}

// deleteLocked 在持锁状态下删除指定阅读、载荷或打印内存流条目
// 入参: id 流标识
func (s *svgStreamStore) deleteLocked(id string) {
	delete(s.printEvicted, id)
	if s.deleteFromLocked(id, s.printItems, &s.printOrder, &s.printBytes) {
		return
	}
	if s.deleteFromLocked(id, s.items, &s.order, &s.totalBytes) {
		return
	}
	s.deleteFromLocked(id, s.payloadItems, &s.payloadOrder, &s.payloadBytes)
}

// deleteFromLocked 在持锁状态下从指定流池移除目标条目并更新字节计数
// 入参: id 流标识, items 流池映射, order 流池顺序切片指针, total 字节计数指针
// 返回: bool 是否命中并删除
func (s *svgStreamStore) deleteFromLocked(id string, items map[string]*svgStreamItem, order *[]string, total *int64) bool {
	item := items[id]
	if item == nil {
		return false
	}
	*total -= item.size
	item.data = nil
	item.text = ""
	delete(items, id)
	for i, entryID := range *order {
		if entryID == id {
			copy((*order)[i:], (*order)[i+1:])
			(*order)[len(*order)-1] = ""
			*order = (*order)[:len(*order)-1]
			return true
		}
	}
	return true
}

// rlock 获取会话文档读锁并在有写者等待时让步，支持上下文取消
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (g *engineDocGate) rlock(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		g.mu.Lock()
		if !g.writing && g.writersWaiting == 0 {
			g.readers++
			g.mu.Unlock()
			return nil
		}
		if g.ch == nil {
			g.ch = make(chan struct{})
		}
		wait := g.ch
		g.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// runlock 释放会话文档读锁并在读计数归零时唤醒等待中的写者
func (g *engineDocGate) runlock() {
	g.mu.Lock()
	g.readers--
	if g.readers == 0 && g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
	g.mu.Unlock()
}

// lock 获取会话文档写锁并等待既有读任务结束，支持上下文取消
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (g *engineDocGate) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	g.writersWaiting++
	for g.writing || g.readers > 0 {
		if g.ch == nil {
			g.ch = make(chan struct{})
		}
		wait := g.ch
		g.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			g.mu.Lock()
			g.writersWaiting--
			if !g.writing && g.writersWaiting == 0 && g.ch != nil {
				close(g.ch)
				g.ch = nil
			}
			g.mu.Unlock()
			return ctx.Err()
		}
		g.mu.Lock()
		if err := ctx.Err(); err != nil {
			g.writersWaiting--
			if !g.writing && g.writersWaiting == 0 && g.ch != nil {
				close(g.ch)
				g.ch = nil
			}
			g.mu.Unlock()
			return err
		}
	}
	g.writersWaiting--
	g.writing = true
	g.mu.Unlock()
	return nil
}

// unlock 释放会话文档写锁并唤醒等待中的后续读者或写者
func (g *engineDocGate) unlock() {
	g.mu.Lock()
	g.writing = false
	if g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
	g.mu.Unlock()
}

// Close 结束本次资源读取
// 返回: error 关闭错误
func (r *resourceReader) Close() error {
	if r.close != nil {
		return r.close()
	}
	return nil
}

// Close 提交写入事务并记录已提交状态
// 返回: error 提交错误
func (w *committedFileWriter) Close() error {
	if err := w.fileWriter.Close(); err != nil {
		return err
	}
	w.committed = true
	return nil
}

// CommittedFile 为已提交的落地输出登记只读临时文件描述
// 返回: map[string]any 原生只读文件描述, error 登记错误
func (w *committedFileWriter) CommittedFile() (map[string]any, error) {
	if !w.committed {
		return nil, fmt.Errorf("输出尚未提交")
	}
	return w.store.committedFile(w.entryID)
}

// httpHandler 创建桌面端内置HTTP处理器，非开发态启用静态资产ETag协商缓存并走ServeStream零拷贝直通
// 返回: http.Handler HTTP处理器
func (h *host) httpHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/__native/") {
			if isNavigationRequest(r) {
				http.NotFound(w, r)
				return
			}
			if h.serveMemoryResource(w, r) {
				return
			}
			if h.files != nil {
				h.files.serve(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		name, valid := normalizeNativeStaticPath(r.URL.Path)
		if !valid {
			http.NotFound(w, r)
			return
		}
		develop := isDevelopBuild()
		if name == "index.html" {
			data, cachedETag, err := h.themeIndexWithETag()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			header := w.Header()
			header.Set("Content-Type", "text/html; charset=utf-8")
			header.Set("X-OFDGo-Build-Version", build.Version)
			header.Set("Accept-Ranges", "bytes")
			if develop {
				header.Set("Cache-Control", "no-store")
			} else {
				header.Set("Cache-Control", indexAssetCacheControl)
				header.Set("ETag", cachedETag)
				if matchETag(r.Header.Get("If-None-Match"), cachedETag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			if r.Header.Get("Range") != "" || hasOtherConditionalHeaders(r) {
				http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(data))
				return
			}
			header.Set("Content-Length", strconv.Itoa(len(data)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = guigo.ServeStream(w, http.StatusOK, nopCloseReadSeeker{bytes.NewReader(data)})
			return
		}
		file, err := webuiassets.NativeFS.Open(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		info, err := file.Stat()
		if err != nil || info.IsDir() {
			_ = file.Close()
			http.NotFound(w, r)
			return
		}
		meta, ok := nativeStaticAssetMeta(name)
		if !ok {
			_ = file.Close()
			http.NotFound(w, r)
			return
		}
		header := w.Header()
		header.Set("Content-Type", meta.contentType)
		header.Set("X-OFDGo-Build-Version", build.Version)
		header.Set("Accept-Ranges", "bytes")
		if develop {
			header.Set("Cache-Control", "no-store")
		} else {
			header.Set("Cache-Control", staticAssetCacheControl)
			header.Set("ETag", meta.etag)
			if matchETag(r.Header.Get("If-None-Match"), meta.etag) {
				_ = file.Close()
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		stream, seekable := file.(io.ReadSeekCloser)
		if !seekable || r.Header.Get("Range") != "" || hasOtherConditionalHeaders(r) {
			defer file.Close()
			if seekable {
				http.ServeContent(w, r, name, time.Time{}, stream)
				return
			}
			raw, readErr := io.ReadAll(file)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusInternalServerError)
				return
			}
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(raw))
			return
		}
		header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		if r.Method == http.MethodHead {
			_ = stream.Close()
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = guigo.ServeStream(w, http.StatusOK, stream)
	})
}

// currentTime 返回宿主当前时间，未注入时钟时使用系统当前时间
// 返回: time.Time 当前时间
func (h *host) currentTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// handleProcessFailed 响应WebView子进程崩溃通知，记录日志、取消在途任务并执行可选回调
// 入参: err 子进程崩溃错误
func (h *host) handleProcessFailed(err error) {
	h.launchMu.Lock()
	h.launchClosed = true
	h.mu.Lock()
	for _, cancel := range h.cancels {
		cancel()
	}
	h.cancelTombstones = nil
	h.cancelTombstoneRing = nil
	h.cancelTombstoneNext = 0
	h.mu.Unlock()
	h.launchMu.Unlock()
	if h.configPath != "" {
		logPath := filepath.Join(filepath.Dir(h.configPath), "crash.log")
		if f, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); openErr == nil {
			msg := "webview process failed"
			if err != nil {
				msg = err.Error()
			}
			_, _ = fmt.Fprintf(f, "%s %s\n", h.currentTime().Format(time.RFC3339), msg)
			_ = f.Close()
		}
	}
	if h.onProcessFailed != nil {
		h.onProcessFailed(err)
	}
}

// handleClosing 处理窗口关闭请求，向前端投递失败或前端未在去抖窗口后应答时立即强关放行
// 返回: bool 是否允许立即关闭窗口
func (h *host) handleClosing() bool {
	now := h.currentTime()
	h.launchMu.Lock()
	h.mu.Lock()
	if !h.frontendReady {
		h.launchClosed = true
		h.closingRequestedAt = time.Time{}
		h.mu.Unlock()
		h.launchMu.Unlock()
		return true
	}
	if h.closeAllowed {
		if h.launchPending != 0 || len(h.pendingPaths) != 0 {
			h.closeAllowed = false
			h.closingRequestedAt = time.Time{}
			h.mu.Unlock()
			h.launchMu.Unlock()
			h.emit("ofdgo.closing.aborted", nil)
			return false
		}
		h.launchClosed = true
		h.closingRequestedAt = time.Time{}
		h.mu.Unlock()
		h.launchMu.Unlock()
		return true
	}
	if !h.closingRequestedAt.IsZero() {
		if now.Sub(h.closingRequestedAt) >= closingForceMinInterval {
			h.launchClosed = true
			h.closeAllowed = true
			h.closingRequestedAt = time.Time{}
			h.mu.Unlock()
			h.launchMu.Unlock()
			return true
		}
	} else {
		h.closingRequestedAt = now
	}
	h.mu.Unlock()
	h.launchMu.Unlock()
	if err := h.emitError("ofdgo.closing", nil); err != nil {
		h.launchMu.Lock()
		h.mu.Lock()
		h.launchClosed = true
		h.closingRequestedAt = time.Time{}
		h.mu.Unlock()
		h.launchMu.Unlock()
		return true
	}
	return false
}

// engineGateLocked 在持有mu时获取或初始化指定会话的文档切换读写屏障
// 入参: id 会话标识
// 返回: *engineDocGate 会话文档读写屏障
func (h *host) engineGateLocked(id string) *engineDocGate {
	if h.engineGates == nil {
		h.engineGates = make(map[string]*engineDocGate)
	}
	gate := h.engineGates[id]
	if gate == nil {
		gate = &engineDocGate{}
		h.engineGates[id] = gate
	}
	return gate
}

// rebuildEvictedPrintStream 按需并发单飞重建因超过缓存上限被淘汰的打印纸面SVG并尝试回填缓存
// 入参: ctx 请求上下文, id 打印流标识
// 返回: io.ReaderAt 随机读取器, io.ReadSeeker 顺序读取器, int64 字节大小, string 媒体类型, bool 是否重建成功
func (h *host) rebuildEvictedPrintStream(ctx context.Context, id string) (io.ReaderAt, io.ReadSeeker, int64, string, bool) {
	if h.svgStreams == nil {
		return nil, nil, 0, "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, nil, 0, "", false
	}
	h.printFlightMu.Lock()
	if ra, rs, size, ct, _, hit, isPrint := h.svgStreams.acquireReader(id, false, false); hit && isPrint {
		h.printFlightMu.Unlock()
		return ra, rs, size, ct, true
	}
	flight := h.printFlights[id]
	if flight == nil {
		ref, ok := h.svgStreams.lookupEvictedPrint(id)
		if !ok {
			h.printFlightMu.Unlock()
			return nil, nil, 0, "", false
		}
		flightCtx, cancel := context.WithCancel(context.Background())
		flight = &printRebuildFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
		if h.printFlights == nil {
			h.printFlights = make(map[string]*printRebuildFlight)
		}
		h.printFlights[id] = flight
		h.printFlightMu.Unlock()
		go h.runPrintRebuildFlight(flightCtx, id, ref, flight)
	} else {
		flight.waiters++
		h.printFlightMu.Unlock()
	}
	select {
	case <-flight.done:
		if ctx.Err() != nil || !flight.ok {
			return nil, nil, 0, "", false
		}
		ct := "image/svg+xml; charset=utf-8"
		if len(flight.svgBytes) > 0 {
			br := bytes.NewReader(flight.svgBytes)
			return br, br, int64(len(flight.svgBytes)), ct, true
		}
		sr := strings.NewReader(flight.svgText)
		return sr, sr, int64(len(flight.svgText)), ct, true
	case <-ctx.Done():
		h.printFlightMu.Lock()
		flight.waiters--
		if flight.waiters == 0 && h.printFlights[id] == flight {
			delete(h.printFlights, id)
			flight.cancel()
		}
		h.printFlightMu.Unlock()
		return nil, nil, 0, "", false
	}
}

// runPrintRebuildFlight 在后台执行单个被淘汰打印纸面SVG的实时渲染与缓存回填，供并发请求共享结果
// 入参: ctx 重建任务上下文, id 打印流标识, ref 重建元信息, flight 共享等待状态
func (h *host) runPrintRebuildFlight(ctx context.Context, id string, ref printSideRef, flight *printRebuildFlight) {
	var svgBytes []byte
	var svgText string
	var ok bool
	defer func() {
		if recover() != nil {
			svgBytes, svgText, ok = nil, "", false
		}
		flight.cancel()
		flight.svgBytes = svgBytes
		flight.svgText = svgText
		flight.ok = ok
		h.printFlightMu.Lock()
		if h.printFlights[id] == flight {
			delete(h.printFlights, id)
		}
		h.printFlightMu.Unlock()
		close(flight.done)
	}()
	h.mu.Lock()
	engine := h.engines[ref.engineID]
	h.mu.Unlock()
	if engine == nil {
		return
	}
	res := engine.CallDirect(ctx, "ofdgoPrintSide", []any{ref.side}, nil)
	if res == nil || res["ok"] != true {
		return
	}
	data, dataOK := res["data"].(map[string]any)
	if !dataOK {
		return
	}
	switch v := data["svg"].(type) {
	case []byte:
		svgBytes = v
	case string:
		svgText = v
	default:
		return
	}
	if len(svgBytes) == 0 && len(svgText) == 0 {
		return
	}
	if _, tokenValid := h.svgStreams.restoreEvictedPrint(id, ref, svgBytes, svgText); !tokenValid {
		svgBytes, svgText = nil, ""
		return
	}
	ok = true
}

// fastStreamResource 以16MiB上限同步提取SVG或JSON载荷内存流直出响应
// 入参: method 请求方法, id 流标识, wantPayload 是否为JSON载荷流, rangeHeader Range请求头
// 返回: *guigo.Resource 纯内存资源响应, bool 是否命中
func (h *host) fastStreamResource(method, id string, wantPayload bool, rangeHeader string) (*guigo.Resource, bool) {
	if h.svgStreams == nil {
		return nil, false
	}
	isGet := method == http.MethodGet
	slice, size, start, length, contentType, isPrint, ok := h.svgStreams.takeBytes(id, wantPayload, isGet, rangeHeader, fastResourceMaxBytes)
	if !ok {
		return nil, false
	}
	cacheControl := "no-store"
	if isPrint {
		cacheControl = "private, max-age=3600"
	}
	status := http.StatusOK
	rawHeaders := "Accept-Ranges: bytes\r\nX-OFDGo-Build-Version: " + build.Version + "\r\n"
	if isGet && rangeHeader != "" {
		status = http.StatusPartialContent
		rawHeaders = fmt.Sprintf("Content-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: %s\r\n", start, start+length-1, size, length, build.Version)
	} else if !isGet {
		rawHeaders = "Content-Length: " + strconv.FormatInt(size, 10) + "\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: " + build.Version + "\r\n"
	}
	if slice == nil {
		slice = emptyResourceBytes
	}
	return &guigo.Resource{
		StatusCode:   status,
		ContentType:  contentType,
		CacheControl: cacheControl,
		RawHeaders:   rawHeaders,
		Bytes:        slice,
	}, true
}

// fastResource 在WebView原生线程通过O(1)定向查询请求头同步直出纯内存静态资产与/__native/*内部子资源
// 入参: req 原生同步快路径只读资源请求
// 返回: *guigo.Resource 纯内存资源响应, bool 是否同步命中
func (h *host) fastResource(req *guigo.FastResourceRequest) (*guigo.Resource, bool) {
	if req == nil {
		return nil, false
	}
	method := req.Method
	if method != http.MethodGet && method != http.MethodHead {
		return nil, false
	}
	urlPath, ok := extractFastURLPath(req.URL)
	if !ok || strings.Contains(urlPath, "..") {
		return nil, false
	}
	if strings.HasPrefix(urlPath, "/__native/") {
		if isNavigationFetchHeaders(req.Header("Sec-Fetch-Mode"), req.Header("Sec-Fetch-Dest")) {
			return nil, false
		}
		if strings.HasPrefix(urlPath, "/__native/resource/") {
			rest := strings.TrimPrefix(urlPath, "/__native/resource/")
			token, rawName, cutOK := strings.Cut(rest, "/")
			if !cutOK || token == "" || rawName == "" || h.docResources == nil {
				return nil, false
			}
			name, err := url.PathUnescape(rawName)
			if err != nil || name == "" {
				return nil, false
			}
			item, found := h.docResources.get(token, name)
			if !found {
				return nil, false
			}
			if method == http.MethodGet && len(item.data) > fastResourceMaxBytes {
				return nil, false
			}
			res := buildMemoryResource(method, item.data, safeResourceMIME(item.mime, item.data), "private, max-age=31536000, immutable", "", req.Header("Range"))
			return res, res != nil
		}
		if strings.HasPrefix(urlPath, "/__native/svg/") {
			if hasFastConditionalHeaders(req) {
				return nil, false
			}
			id := strings.TrimPrefix(urlPath, "/__native/svg/")
			if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
				return nil, false
			}
			return h.fastStreamResource(method, id, false, req.Header("Range"))
		}
		if strings.HasPrefix(urlPath, "/__native/payload/") {
			if hasFastConditionalHeaders(req) {
				return nil, false
			}
			id := strings.TrimPrefix(urlPath, "/__native/payload/")
			if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
				return nil, false
			}
			return h.fastStreamResource(method, id, true, req.Header("Range"))
		}
		if strings.HasPrefix(urlPath, "/__native/data/") {
			if hasFastConditionalHeaders(req) || h.files == nil {
				return nil, false
			}
			dataID := strings.TrimPrefix(urlPath, "/__native/data/")
			data, memOK := h.files.resourceBytes(dataID)
			if !memOK || (method == http.MethodGet && len(data) > fastResourceMaxBytes) {
				return nil, false
			}
			res := buildMemoryResource(method, data, "application/octet-stream", "no-store", "", req.Header("Range"))
			return res, res != nil
		}
		return nil, false
	}
	if hasFastOtherConditionalHeaders(req) {
		return nil, false
	}
	if strings.IndexByte(urlPath, '%') >= 0 {
		unescaped, err := url.PathUnescape(urlPath)
		if err != nil {
			return nil, false
		}
		urlPath = unescaped
	}
	name, valid := normalizeNativeStaticPath(urlPath)
	if !valid {
		return nil, false
	}
	var data []byte
	var contentType, etag string
	cacheControl := "no-store"
	if name == "index.html" {
		var cachedETag string
		var err error
		data, cachedETag, err = h.themeIndexWithETag()
		if err != nil {
			return nil, false
		}
		contentType = "text/html; charset=utf-8"
		if !isDevelopBuild() {
			cacheControl = indexAssetCacheControl
			etag = cachedETag
		}
	} else {
		meta, found := nativeStaticAssetMeta(name)
		if !found {
			return nil, false
		}
		data = meta.data
		contentType = meta.contentType
		if !isDevelopBuild() {
			cacheControl = staticAssetCacheControl
			etag = meta.etag
		}
	}
	if etag != "" && matchETag(req.Header("If-None-Match"), etag) {
		return &guigo.Resource{
			StatusCode:   http.StatusNotModified,
			ContentType:  contentType,
			CacheControl: cacheControl,
			ETag:         etag,
			RawHeaders:   "X-OFDGo-Build-Version: " + build.Version + "\r\n",
		}, true
	}
	if method == http.MethodGet && len(data) > fastResourceMaxBytes {
		return nil, false
	}
	res := buildMemoryResource(method, data, contentType, cacheControl, etag, req.Header("Range"))
	return res, res != nil
}

// resource 将静态资源、只读内存文档资源、大SVG流、大JSON载荷流及文件直接交给宿主资源流
// 入参: r 资源请求
// 返回: *guigo.Resource 资源响应, error 读取错误
func (h *host) resource(r *http.Request) (*guigo.Resource, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil, nil
	}
	if strings.HasPrefix(r.URL.Path, "/__native/") && isNavigationRequest(r) {
		return nil, nil
	}
	isImmutableResource := strings.HasPrefix(r.URL.Path, "/__native/resource/")
	isStaticAsset := !strings.HasPrefix(r.URL.Path, "/__native/")
	if !isImmutableResource {
		if hasOtherConditionalHeaders(r) || (!isStaticAsset && r.Header.Get("If-None-Match") != "") {
			return nil, nil
		}
	}
	rangeHeader := r.Header.Get("Range")
	var reader io.ReaderAt
	var size int64
	var close func() error
	var contentType string
	var etag string
	var svgRelease func(bool)
	cacheControl := "no-store"
	transferred := false
	defer func() {
		if !transferred {
			if close != nil {
				close()
			}
			if svgRelease != nil {
				svgRelease(false)
			}
		}
	}()
	if escapedPath := r.URL.EscapedPath(); strings.HasPrefix(escapedPath, "/__native/resource/") {
		rest := strings.TrimPrefix(escapedPath, "/__native/resource/")
		token, rawName, ok := strings.Cut(rest, "/")
		if !ok || token == "" || rawName == "" || h.docResources == nil {
			return nil, nil
		}
		name, err := url.PathUnescape(rawName)
		if err != nil || name == "" {
			return nil, nil
		}
		item, ok := h.docResources.get(token, name)
		if !ok {
			return nil, nil
		}
		res := buildMemoryResource(r.Method, item.data, safeResourceMIME(item.mime, item.data), "private, max-age=31536000, immutable", "", rangeHeader)
		return res, nil
	} else if strings.HasPrefix(r.URL.Path, "/__native/svg/") {
		id := strings.TrimPrefix(r.URL.Path, "/__native/svg/")
		if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
			return nil, nil
		}
		if res, hit := h.fastStreamResource(r.Method, id, false, rangeHeader); hit {
			return res, nil
		}
		ra, _, streamSize, streamCT, releaseSVG, ok, isPrint := h.svgStreams.acquireReader(id, r.Method == http.MethodGet, false)
		if !ok {
			if rebuiltRA, _, rebuiltSize, rebuiltCT, rebuilt := h.rebuildEvictedPrintStream(r.Context(), id); rebuilt {
				ra, streamSize, streamCT, releaseSVG, ok, isPrint = rebuiltRA, rebuiltSize, rebuiltCT, nil, true, true
			}
		}
		if !ok {
			return nil, nil
		}
		reader, size = ra, streamSize
		contentType = streamCT
		if isPrint {
			cacheControl = "private, max-age=3600"
		} else {
			svgRelease = releaseSVG
		}
	} else if strings.HasPrefix(r.URL.Path, "/__native/payload/") {
		id := strings.TrimPrefix(r.URL.Path, "/__native/payload/")
		if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
			return nil, nil
		}
		if res, hit := h.fastStreamResource(r.Method, id, true, rangeHeader); hit {
			return res, nil
		}
		ra, _, streamSize, streamCT, releasePayload, ok, _ := h.svgStreams.acquireReader(id, r.Method == http.MethodGet, true)
		if !ok {
			return nil, nil
		}
		reader, size = ra, streamSize
		contentType = streamCT
		svgRelease = releasePayload
	} else if strings.HasPrefix(r.URL.Path, "/__native/data/") {
		if h.files == nil {
			return nil, nil
		}
		dataID := strings.TrimPrefix(r.URL.Path, "/__native/data/")
		if data, memOK := h.files.resourceBytes(dataID); memOK {
			return buildMemoryResource(r.Method, data, "application/octet-stream", "no-store", "", rangeHeader), nil
		}
		var err error
		reader, size, close, err = h.files.resource(dataID)
		if err != nil {
			return nil, nil
		}
		contentType = "application/octet-stream"
	} else {
		name, valid := normalizeNativeStaticPath(r.URL.Path)
		if !valid {
			return nil, nil
		}
		var data []byte
		var err error
		if name == "index.html" {
			var cachedETag string
			data, cachedETag, err = h.themeIndexWithETag()
			if err != nil {
				return nil, nil
			}
			contentType = "text/html; charset=utf-8"
			if !isDevelopBuild() {
				cacheControl = indexAssetCacheControl
				etag = cachedETag
			}
		} else {
			meta, ok := nativeStaticAssetMeta(name)
			if !ok {
				return nil, nil
			}
			data = meta.data
			contentType = meta.contentType
			if !isDevelopBuild() {
				cacheControl = staticAssetCacheControl
				etag = meta.etag
			}
		}
		if etag != "" && matchETag(r.Header.Get("If-None-Match"), etag) {
			return &guigo.Resource{
				StatusCode:   http.StatusNotModified,
				ContentType:  contentType,
				CacheControl: cacheControl,
				ETag:         etag,
				RawHeaders:   "X-OFDGo-Build-Version: " + build.Version + "\r\n",
			}, nil
		}
		return buildMemoryResource(r.Method, data, contentType, cacheControl, etag, rangeHeader), nil
	}
	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(r.URL.Path))
	}
	if contentType == "" {
		header := make([]byte, min(size, 512))
		_, err := reader.ReadAt(header, 0)
		if err != nil && err != io.EOF {
			return nil, err
		}
		contentType = http.DetectContentType(header)
	}
	start, length, status := int64(0), size, http.StatusOK
	rawHeaders := "Content-Length: " + strconv.FormatInt(size, 10) + "\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: " + build.Version + "\r\n"
	if rangeHeader != "" && r.Method == http.MethodGet {
		rangeStart, rangeLength, ok := parseByteRange(rangeHeader, size)
		if !ok {
			return nil, nil
		}
		start, length = rangeStart, rangeLength
		status = http.StatusPartialContent
		rawHeaders = fmt.Sprintf("Content-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nX-OFDGo-Build-Version: %s\r\n", start, start+length-1, size, length, build.Version)
	}
	if svgRelease != nil {
		remove := r.Method == http.MethodGet && start+length >= size
		releaseSVG := svgRelease
		close = func() error {
			releaseSVG(remove)
			return nil
		}
		svgRelease = nil
	}
	if r.Method == http.MethodHead {
		length = 0
	}
	transferred = true
	return &guigo.Resource{
		Body:         &resourceReader{SectionReader: io.NewSectionReader(reader, start, length), close: close},
		StatusCode:   status,
		ContentType:  contentType,
		CacheControl: cacheControl,
		ETag:         etag,
		RawHeaders:   rawHeaders,
	}, nil
}

// serveMemoryResource 通过HTTP回退通道直读文档只读内存资源、一次性大SVG流与大JSON载荷流
// 入参: w 响应写入器, r HTTP请求
// 返回: bool 是否已由内存资源通道处理
func (h *host) serveMemoryResource(w http.ResponseWriter, r *http.Request) bool {
	if escapedPath := r.URL.EscapedPath(); strings.HasPrefix(escapedPath, "/__native/resource/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		rest := strings.TrimPrefix(escapedPath, "/__native/resource/")
		token, rawName, ok := strings.Cut(rest, "/")
		if !ok || token == "" || rawName == "" || h.docResources == nil {
			http.NotFound(w, r)
			return true
		}
		name, err := url.PathUnescape(rawName)
		if err != nil || name == "" {
			http.NotFound(w, r)
			return true
		}
		item, ok := h.docResources.get(token, name)
		if !ok {
			http.NotFound(w, r)
			return true
		}
		w.Header().Set("Content-Type", safeResourceMIME(item.mime, item.data))
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" || hasConditionalHeaders(r) {
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(item.data))
			return true
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(item.data)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return true
		}
		_ = guigo.ServeStream(w, http.StatusOK, nopCloseReadSeeker{bytes.NewReader(item.data)})
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/__native/svg/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		id := strings.TrimPrefix(r.URL.Path, "/__native/svg/")
		if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
			http.NotFound(w, r)
			return true
		}
		_, rs, streamSize, streamCT, releaseSVG, ok, isPrint := h.svgStreams.acquireReader(id, r.Method == http.MethodGet, false)
		if !ok {
			if _, rebuiltRS, rebuiltSize, rebuiltCT, rebuilt := h.rebuildEvictedPrintStream(r.Context(), id); rebuilt {
				rs, streamSize, streamCT, releaseSVG, ok, isPrint = rebuiltRS, rebuiltSize, rebuiltCT, nil, true, true
			}
		}
		if !ok {
			http.NotFound(w, r)
			return true
		}
		w.Header().Set("Content-Type", streamCT)
		if isPrint {
			w.Header().Set("Cache-Control", "private, max-age=3600")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" || hasConditionalHeaders(r) {
			if releaseSVG != nil {
				remove := shouldDeleteSVGStream(r, streamSize)
				defer releaseSVG(remove)
			}
			http.ServeContent(w, r, id+".svg", time.Time{}, rs)
			return true
		}
		w.Header().Set("Content-Length", strconv.FormatInt(streamSize, 10))
		if r.Method == http.MethodHead {
			if releaseSVG != nil {
				releaseSVG(false)
			}
			w.WriteHeader(http.StatusOK)
			return true
		}
		var stream io.ReadSeekCloser
		if releaseSVG != nil {
			stream = newCallbackReadSeekCloser(rs, func() error {
				releaseSVG(true)
				return nil
			})
		} else {
			stream = nopCloseReadSeeker{rs}
		}
		_ = guigo.ServeStream(w, http.StatusOK, stream)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/__native/payload/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		id := strings.TrimPrefix(r.URL.Path, "/__native/payload/")
		if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
			http.NotFound(w, r)
			return true
		}
		_, rs, streamSize, streamCT, releasePayload, ok, _ := h.svgStreams.acquireReader(id, r.Method == http.MethodGet, true)
		if !ok {
			http.NotFound(w, r)
			return true
		}
		w.Header().Set("Content-Type", streamCT)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" || hasConditionalHeaders(r) {
			if releasePayload != nil {
				remove := shouldDeleteSVGStream(r, streamSize)
				defer releasePayload(remove)
			}
			http.ServeContent(w, r, id+".json", time.Time{}, rs)
			return true
		}
		w.Header().Set("Content-Length", strconv.FormatInt(streamSize, 10))
		if r.Method == http.MethodHead {
			if releasePayload != nil {
				releasePayload(false)
			}
			w.WriteHeader(http.StatusOK)
			return true
		}
		var stream io.ReadSeekCloser
		if releasePayload != nil {
			stream = newCallbackReadSeekCloser(rs, func() error {
				releasePayload(true)
				return nil
			})
		} else {
			stream = nopCloseReadSeeker{rs}
		}
		_ = guigo.ServeStream(w, http.StatusOK, stream)
		return true
	}
	return false
}

// waitWindow 等待主窗口句柄就绪并返回当前窗口
// 返回: *guigo.Window 窗口句柄
func (h *host) waitWindow() *guigo.Window {
	if h.windowReady != nil {
		<-h.windowReady
	}
	h.mu.Lock()
	window := h.window
	h.mu.Unlock()
	return window
}

// emit 发送当前窗口事件
// 入参: name 事件名称, value 事件数据
func (h *host) emit(name string, value any) {
	_ = h.emitError(name, value)
}

// emitError 发送当前窗口事件并返回投递错误
// 入参: name 事件名称, value 事件数据
// 返回: error 投递错误
func (h *host) emitError(name string, value any) error {
	if h.emitFn != nil {
		return h.emitFn(name, value)
	}
	w := h.waitWindow()
	if w == nil {
		return guigo.ErrClosed
	}
	return w.Emit(name, value)
}

// emitContext 带上下文背压向当前窗口发送事件，队列满时阻塞等待UI线程排空
// 入参: ctx 等待上下文, name 事件名称, value 事件数据
// 返回: error 上下文取消或关闭错误
func (h *host) emitContext(ctx context.Context, name string, value any) error {
	if h.emitFn != nil {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return h.emitFn(name, value)
	}
	w := h.waitWindow()
	if w == nil {
		return guigo.ErrClosed
	}
	return w.EmitContext(ctx, name, value)
}

// openPaths 将操作系统提供的文件登记后交给界面
// 入参: names 文件路径列表
func (h *host) openPaths(names []string) {
	_, _ = h.sendPaths(names, "ofdgo.files")
}

// sendPaths 将文件登记后发送到指定界面入口
// 入参: names 文件路径列表, event 界面事件名称
// 返回: bool 是否实际发射事件, error 投递错误
func (h *host) sendPaths(names []string, event string) (bool, error) {
	files := make([]any, 0, len(names))
	for _, name := range names {
		file, err := h.files.addDrop(name)
		if err != nil {
			h.emit("ofdgo.error", err.Error())
			continue
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		return false, nil
	}
	err := h.emitError(event, files)
	if err == nil {
		return true, nil
	}
	for _, file := range files {
		h.files.discardDrop(file.(map[string]any)["nativeFile"].(string))
	}
	return false, err
}

// receiveLaunch 接收已有进程转交的文件及激活请求
// 入参: ctx 请求上下文, data 文件路径消息
// 返回: error 接收错误
func (h *host) receiveLaunch(ctx context.Context, data []byte) error {
	var paths []string
	if err := json.Unmarshal(data, &paths); err != nil {
		return err
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return errors.New("文件路径必须为绝对路径")
		}
	}
	h.launchMu.Lock()
	if h.launchClosed {
		h.launchMu.Unlock()
		return guigo.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		h.launchMu.Unlock()
		return err
	}
	h.pendingPaths = append(h.pendingPaths, paths...)
	h.launchActivate = true
	h.launchMu.Unlock()
	return h.flushLaunch()
}

// flushLaunch 在界面就绪后按接收顺序锁外投递外部打开请求，避免持launchMu执行磁盘与窗口调用
// 返回: error 投递错误
func (h *host) flushLaunch() error {
	h.launchEmitMu.Lock()
	defer h.launchEmitMu.Unlock()
	for {
		h.launchMu.Lock()
		if h.launchClosed {
			h.launchMu.Unlock()
			return nil
		}
		h.mu.Lock()
		ready, window := h.frontendReady, h.window
		h.mu.Unlock()
		if !ready || (window == nil && h.emitFn == nil) {
			h.launchMu.Unlock()
			return nil
		}
		activate := h.launchActivate
		h.launchActivate = false
		paths := h.pendingPaths
		h.pendingPaths = nil
		if len(paths) > 0 {
			h.launchPending++
		}
		h.launchMu.Unlock()
		if !activate && len(paths) == 0 {
			return nil
		}
		if activate && window != nil {
			if err := window.Activate(); err != nil {
				h.launchMu.Lock()
				h.launchActivate = true
				if len(paths) > 0 {
					h.pendingPaths = append(paths, h.pendingPaths...)
					if h.launchPending > 0 {
						h.launchPending--
					}
				}
				h.launchMu.Unlock()
				return err
			}
		}
		if len(paths) == 0 {
			continue
		}
		emitted, err := h.sendPaths(paths, "ofdgo.launch")
		if err != nil {
			h.launchMu.Lock()
			h.pendingPaths = append(paths, h.pendingPaths...)
			if h.launchPending > 0 {
				h.launchPending--
			}
			h.launchMu.Unlock()
			return err
		}
		if !emitted {
			h.launchMu.Lock()
			if h.launchPending > 0 {
				h.launchPending--
			}
			h.launchMu.Unlock()
		}
	}
}

// recordEarlyCancelLocked 在持有h.mu时向固定容量环形墓碑表登记先于业务请求到达的取消键
// 入参: key 引擎调用复合键
func (h *host) recordEarlyCancelLocked(key string) {
	if key == "" {
		return
	}
	if h.cancelTombstones == nil {
		h.cancelTombstones = make(map[string]int, earlyCancelTombstoneLimit)
	}
	if _, exists := h.cancelTombstones[key]; exists {
		return
	}
	var slot int
	if len(h.cancelTombstoneRing) < earlyCancelTombstoneLimit {
		slot = len(h.cancelTombstoneRing)
		h.cancelTombstoneRing = append(h.cancelTombstoneRing, key)
	} else {
		slot = h.cancelTombstoneNext
		if evicted := h.cancelTombstoneRing[slot]; evicted != "" && h.cancelTombstones[evicted] == slot {
			delete(h.cancelTombstones, evicted)
		}
		h.cancelTombstoneRing[slot] = key
		h.cancelTombstoneNext = (slot + 1) % earlyCancelTombstoneLimit
	}
	h.cancelTombstones[key] = slot
}

// consumeEarlyCancelLocked 在持有h.mu时核对并消费早到取消墓碑
// 入参: key 引擎调用复合键
// 返回: bool 是否命中早到取消墓碑
func (h *host) consumeEarlyCancelLocked(key string) bool {
	slot, exists := h.cancelTombstones[key]
	if !exists {
		return false
	}
	delete(h.cancelTombstones, key)
	if slot >= 0 && slot < len(h.cancelTombstoneRing) && h.cancelTombstoneRing[slot] == key {
		h.cancelTombstoneRing[slot] = ""
	}
	return true
}

// clearEarlyCancelsLocked 在持有h.mu时清除指定引擎前缀关联的全部早到取消墓碑
// 入参: prefix 引擎键前缀
func (h *host) clearEarlyCancelsLocked(prefix string) {
	for key, slot := range h.cancelTombstones {
		if strings.HasPrefix(key, prefix) {
			delete(h.cancelTombstones, key)
			if slot >= 0 && slot < len(h.cancelTombstoneRing) && h.cancelTombstoneRing[slot] == key {
				h.cancelTombstoneRing[slot] = ""
			}
		}
	}
}

// notifyTitle 合并最新窗口标题并异步派发，避免同步阻塞OnNotify循环
// 入参: value 通知参数
func (h *host) notifyTitle(value any) {
	args, ok := value.(map[string]any)
	if !ok {
		return
	}
	title, _ := args["title"].(string)
	h.uiNotifyMu.Lock()
	h.uiTitleValue = title
	h.uiTitlePending = true
	start := !h.uiNotifyRunning
	if start {
		h.uiNotifyRunning = true
	}
	h.uiNotifyMu.Unlock()
	if start {
		go h.runUINotifyLoop()
	}
}

// notifyDragRegions 合并最新标题栏拖动区域并异步派发，避免同步阻塞OnNotify循环
// 入参: value 通知参数
func (h *host) notifyDragRegions(value any) {
	args, ok := value.(map[string]any)
	if !ok {
		return
	}
	regions, err := parseDragRegions(args)
	if err != nil {
		return
	}
	h.uiNotifyMu.Lock()
	h.uiDragRegions = regions
	h.uiDragPending = true
	start := !h.uiNotifyRunning
	if start {
		h.uiNotifyRunning = true
	}
	h.uiNotifyMu.Unlock()
	if start {
		go h.runUINotifyLoop()
	}
}

// runUINotifyLoop 串行消费合并后的最新窗口标题与拖动区域更新并在队列清空后退出
func (h *host) runUINotifyLoop() {
	for {
		h.uiNotifyMu.Lock()
		hasTitle := h.uiTitlePending
		title := h.uiTitleValue
		h.uiTitlePending = false
		hasDrag := h.uiDragPending
		regions := h.uiDragRegions
		h.uiDragPending = false
		h.uiDragRegions = nil
		if !hasTitle && !hasDrag {
			h.uiNotifyRunning = false
			h.uiNotifyMu.Unlock()
			return
		}
		h.uiNotifyMu.Unlock()
		h.launchMu.Lock()
		closed := h.launchClosed
		h.launchMu.Unlock()
		h.mu.Lock()
		closing := h.closeAllowed
		h.mu.Unlock()
		if closed || closing {
			continue
		}
		if hasTitle {
			_ = h.applyWindowTitle(title)
		}
		if hasDrag {
			_ = h.applyWindowDragRegions(regions)
		}
	}
}

// applyWindowTitle 设置原生窗口标题并忽略已关闭错误
// 入参: title 目标窗口标题
// 返回: error 设置错误
func (h *host) applyWindowTitle(title string) error {
	if h.setTitleFn != nil {
		err := h.setTitleFn(title)
		if err != nil && !errors.Is(err, guigo.ErrClosed) {
			return err
		}
		return nil
	}
	window := h.waitWindow()
	h.mu.Lock()
	closing := h.closeAllowed
	h.mu.Unlock()
	if window == nil || closing {
		return nil
	}
	if err := window.SetTitle(title); err != nil && !errors.Is(err, guigo.ErrClosed) {
		return err
	}
	return nil
}

// applyWindowDragRegions 设置原生窗口标题栏拖动区域
// 入参: regions 合法拖动区域列表
// 返回: error 设置错误
func (h *host) applyWindowDragRegions(regions []guigo.Rect) error {
	if h.setDragRegionsFn != nil {
		return h.setDragRegionsFn(regions)
	}
	window := h.waitWindow()
	if window == nil {
		return fmt.Errorf("窗口尚未就绪")
	}
	return window.SetDragRegions(regions)
}

// notify 处理前端通过window.guigo.notify发出的单向无回包宿主通知，严格校验ofdgo.host.前缀并解耦UI阻塞调用
// 入参: ctx 页面上下文, name 通知名称, value 通知参数
func (h *host) notify(ctx context.Context, name string, value any) {
	if !strings.HasPrefix(name, "ofdgo.host.") {
		return
	}
	op := strings.TrimPrefix(name, "ofdgo.host.")
	switch op {
	case "release", "drop.release", "engine.cancel", "intelligence.cancel":
		_, _ = h.call(ctx, op, value)
	case "title":
		h.notifyTitle(value)
	case "window.drag":
		h.notifyDragRegions(value)
	}
}

// call 执行宿主协议并保留业务结果结构
// 入参: ctx 调用上下文, name 方法名称, value 已解码参数
// 返回: any 调用结果, error 执行错误
func (h *host) call(ctx context.Context, name string, value any) (any, error) {
	args, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("参数无效")
	}
	text := func(key string) string { value, _ := args[key].(string); return value }
	flag := func(key string) bool { value, _ := args[key].(bool); return value }
	switch name {
	case "config.query":
		return h.queryConfigSnapshot(), nil
	case "appearance":
		return nil, h.setTheme(text("theme"), flag("dark"), text("material"))
	case "compatibility":
		var opacity int
		switch v := args["stampOpacity"].(type) {
		case float64:
			opacity = int(v)
		case int:
			opacity = v
		}
		return h.setCompatibility(applicationCompatibility{
			PathCase:        ofdgo.PathCaseMode(text("pathCase")),
			ImageMask:       ofdgo.ImageMaskMode(text("imageMask")),
			StampBackground: ofdgo.StampBackgroundMode(text("stampBackground")),
			StampBlend:      ofdgo.StampBlendMode(text("stampBlend")),
			StampOpacity:    opacity,
		})
	case "intelligence":
		cfg, err := parseIntelligenceConfig(args)
		if err != nil {
			return nil, err
		}
		return h.setIntelligence(cfg)
	case "intelligence.fetch":
		res, err := h.aiFetch(ctx, args)
		if err != nil {
			return nil, err
		}
		delivered, wasStreamed := h.maybeStreamPayload("", "", res)
		if wasStreamed {
			return guigo.Result{Value: delivered, Discard: func() { h.discard(delivered) }}, nil
		}
		return delivered, nil
	case "intelligence.stream":
		return h.aiStream(args)
	case "intelligence.cancel":
		h.aiCancel(text("id"))
		return true, nil
	case "printer.query":
		return h.queryVirtualPrinter(), nil
	case "printer.update":
		return h.updateVirtualPrinter(applicationVirtualPrinter{
			Enabled:       flag("enabled"),
			SaveMode:      text("saveMode"),
			SaveDirectory: text("saveDirectory"),
			ListenAddress: text("listenAddress"),
		})
	case "printer.install":
		return h.installSystemPrinter()
	case "printer.uninstall":
		return h.uninstallSystemPrinter()
	case "printer.directory":
		return h.pickVirtualPrinterDirectory(ctx)
	case "print.capabilities", "print.dialog", "print.printers", "print.query", "print.properties", "print":
		if name == "print.printers" {
			return guigo.ListPrinters(ctx)
		}
		var window *guigo.Window
		if name != "print.query" {
			window = h.waitWindow()
			if window == nil {
				return nil, fmt.Errorf("窗口尚未就绪")
			}
		}
		if name == "print.capabilities" {
			return window.PrintCapabilities(ctx)
		}
		if name == "print.dialog" {
			kind := guigo.PrintDialogKind(text("kind"))
			if kind != guigo.PrintDialogSystem && kind != guigo.PrintDialogBrowser {
				return nil, fmt.Errorf("打印对话框类型无效")
			}
			return nil, dialogError(window.ShowPrintDialog(ctx, kind))
		}
		if name == "print.properties" {
			printerName := strings.TrimSpace(text("printer"))
			if printerName == "" || strings.ContainsRune(printerName, 0) {
				return nil, fmt.Errorf("打印机名称无效")
			}
			return nil, dialogError(window.ShowPrinterProperties(ctx, printerName))
		}
		options, err := parsePrintOptions(args)
		if err != nil {
			return nil, err
		}
		profile, err := guigo.QueryPrinter(ctx, options)
		if err != nil {
			return nil, err
		}
		if name == "print.query" {
			return profile, nil
		}
		if text("fingerprint") == "" || text("fingerprint") != profile.Fingerprint {
			return nil, fmt.Errorf("打印机设置已变化，请重新预览")
		}
		result, err := window.Print(ctx, options)
		return result, dialogError(err)
	case "engine.open":
		id := rand.Text()
		if err := h.files.openHolder(id); err != nil {
			return nil, err
		}
		engine := webui.NewNativeEngine(func(token string) (io.ReaderAt, int64, error) { return h.files.resolveHolder(id, token) })
		parallelism, cacheBytes := max(2, runtime.GOMAXPROCS(0)), max(int64(64<<20), conversionMemory()/16)
		engine.RenderParallelism = parallelism
		engine.ConversionPool = h.conversionPool
		engine.Runtime = h.runtime
		engine.OpenWriter = h.openWriter
		engine.ReserveOutput = h.reserveOutput
		engine.CleanupOutput = h.cleanupOutput
		engine.LoadFont = h.loadFont
		engine.ReadOnlyResources = true
		h.tokenMu.Lock()
		docToken := ""
		if h.docResources != nil {
			docToken = h.docResources.tokenFor(id)
		}
		if h.svgStreams != nil {
			h.svgStreams.openEngine(id, docToken)
		}
		h.tokenMu.Unlock()
		if h.docResources != nil && docToken != "" {
			engine.ImageURLPrefix = "/__native/resource/" + docToken + "/"
			engine.KnownResource = func(name string) bool {
				return h.docResources.has(id, "", name)
			}
		}
		h.mu.Lock()
		h.engines[id] = engine
		if h.engineStops == nil {
			h.engineStops = make(map[string]func() bool)
		}
		h.engineStops[id] = context.AfterFunc(guigo.PageContext(ctx), func() { _ = h.closeEngine(id) })
		h.mu.Unlock()
		return guigo.Result{Value: map[string]any{"engine": id, "parallelism": parallelism, "cacheBytes": cacheBytes}, Discard: func() { _ = h.closeEngine(id) }}, nil
	case "batch":
		return map[string]any{"parallelism": h.conversionPool.Parallelism()}, nil
	case "update.check":
		return applicationUpdate(ctx, build.Version, applicationVersionURL)
	case "update.open":
		return nil, guigo.OpenURL(applicationDownloadURL)
	case "association.query":
		return queryAssociations()
	case "association.register", "association.remove":
		return nil, changeAssociations(text("scope"), name == "association.remove")
	case "engine.close":
		return nil, h.closeEngine(text("engine"))
	case "engine.finish":
		key := text("engine") + "/" + fmt.Sprint(args["id"])
		h.mu.Lock()
		delete(h.batchResults, key)
		output, ok := h.batchOutputs[key]
		delete(h.batchOutputs, key)
		h.mu.Unlock()
		if ok {
			h.files.disown(output.destination, output.name)
		}
		return nil, nil
	case "engine.cancel":
		id := text("engine")
		key := id + "/" + fmt.Sprint(args["id"])
		h.mu.Lock()
		cancel := h.cancels[key]
		if cancel == nil && id != "" && args["id"] != nil && (h.engines == nil || h.engines[id] != nil) {
			h.recordEarlyCancelLocked(key)
		}
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil, nil
	case "engine.start":
		operationName := text("name")
		if operationName != "ofdgoConvertFile" && operationName != "ofdgoPackFiles" {
			return nil, fmt.Errorf("不支持的批量操作")
		}
		id := text("engine")
		key := id + "/" + fmt.Sprint(args["id"])
		page := guigo.PageContext(ctx)
		operation, cancel := context.WithCancel(page)
		h.mu.Lock()
		engine := h.engines[id]
		_, duplicate := h.cancels[key]
		if engine == nil || duplicate {
			h.mu.Unlock()
			cancel()
			return nil, fmt.Errorf("无效的批量操作")
		}
		if h.consumeEarlyCancelLocked(key) {
			h.mu.Unlock()
			cancel()
			return nil, context.Canceled
		}
		h.cancels[key] = cancel
		h.mu.Unlock()
		values, _ := args["args"].([]any)
		destID := ""
		if operationName == "ofdgoConvertFile" && len(values) > 3 {
			destID = handleID(values[3])
		}
		if dirID, hasDirOpt := extractOutputDirHandleID(operationName, values); hasDirOpt {
			dirWriter, dirErr := h.files.openDirStreamWriter(dirID)
			if dirErr != nil {
				h.mu.Lock()
				delete(h.cancels, key)
				h.mu.Unlock()
				cancel()
				return nil, dirErr
			}
			operation = webui.WithOutputDirWriter(operation, dirWriter)
		}
		go func() {
			defer cancel()
			defer func() { h.mu.Lock(); delete(h.cancels, key); h.mu.Unlock() }()
			finishCall := h.files.beginHolderCall(id, operationName, values)
			defer finishCall(false)
			outputName := ""
			result := engine.CallDirect(operation, operationName, values, func(event any) {
				if value, ok := event.(map[string]any); ok {
					if value["type"] == "output" {
						if out, ok := value["name"].(string); ok {
							outputName = out
						}
					}
					value["id"] = args["id"]
					h.emit("ofdgo.engine."+id, value)
				}
			})
			succeeded := result != nil && result["ok"] == true
			keepDetect := operationName == "ofdgoDetectFormat" && result != nil && result["code"] == "credentialsRequired"
			finishCall(succeeded || keepDetect)
			encoded, hasManaged := h.encode(page, result)
			delivered, wasStreamed := h.maybeStreamPayload(id, "", encoded)
			_, isRawJSON := delivered.(json.RawMessage)
			needEncodedDiscard := hasManaged && (wasStreamed || isRawJSON)
			discardBatch := func() {
				h.discard(delivered)
				if needEncodedDiscard {
					h.discard(encoded)
				}
			}
			skipped := false
			if succeeded {
				if data, ok := result["data"].(map[string]any); ok {
					unchanged, _ := data["unchanged"].(bool)
					var writtenBytes int64
					switch v := data["bytes"].(type) {
					case int64:
						writtenBytes = v
					case int:
						writtenBytes = int64(v)
					case float64:
						writtenBytes = int64(v)
					case json.Number:
						writtenBytes, _ = v.Int64()
					}
					skipped = unchanged && writtenBytes == 0
				}
			}
			h.mu.Lock()
			if page.Err() != nil || h.engines[id] != engine {
				h.mu.Unlock()
				discardBatch()
				return
			}
			if h.batchResults == nil {
				h.batchResults = make(map[string]batchPendingResult)
			}
			pending := batchPendingResult{delivered: delivered}
			if needEncodedDiscard {
				pending.encoded = encoded
			}
			h.batchResults[key] = pending
			if succeeded && !skipped && destID != "" && outputName != "" {
				if h.batchOutputs == nil {
					h.batchOutputs = make(map[string]batchOutput)
				}
				h.batchOutputs[key] = batchOutput{destination: destID, name: outputName}
			}
			h.mu.Unlock()
			if err := h.emitError("ofdgo.engine."+id, map[string]any{"id": args["id"], "type": "result", "result": delivered}); err != nil {
				h.mu.Lock()
				_, exists := h.batchResults[key]
				delete(h.batchResults, key)
				delete(h.batchOutputs, key)
				h.mu.Unlock()
				if exists {
					discardBatch()
				}
			}
		}()
		return guigo.Result{Value: true, Discard: cancel}, nil
	case "engine.call":
		return h.callEngine(ctx, args, false)
	case "engine.callRaw":
		return h.callEngine(ctx, args, true)
	case "open", "save", "directory":
		window := h.waitWindow()
		if window == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		filters, filterMap := dialogFiltersWithMap(args)
		if name == "open" {
			filters = expandOpenDialogFilters(filters)
		}
		options := guigo.DialogOptions{DefaultName: text("suggestedName"), Filters: filters}
		if name == "open" {
			var names []string
			var err error
			if flag("directory") {
				var directory string
				directory, err = window.OpenDirectory(ctx, options)
				if err == nil {
					allowed := make(map[string]bool)
					for _, filter := range options.Filters {
						if filter.Pattern == "*.*" {
							continue
						}
						for _, item := range strings.Split(filter.Pattern, ";") {
							if ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item)), "*"); strings.HasPrefix(ext, ".") {
								allowed[ext] = true
							}
						}
					}
					err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
						if walkErr != nil {
							if path != directory && errors.Is(walkErr, fs.ErrPermission) {
								if entry != nil && entry.IsDir() {
									return fs.SkipDir
								}
								return nil
							}
							return walkErr
						}
						if err := ctx.Err(); err != nil {
							return err
						}
						regular := entry.Type().IsRegular()
						if !regular && entry.Type()&fs.ModeSymlink != 0 {
							if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() {
								regular = true
							}
						}
						if regular {
							if len(allowed) != 0 && !allowed[strings.ToLower(filepath.Ext(entry.Name()))] {
								return nil
							}
							names = append(names, path)
						}
						return nil
					})
				}
			} else if flag("multiple") {
				names, err = window.OpenFiles(ctx, options)
			} else {
				var file string
				file, err = window.OpenFile(ctx, options)
				if err == nil {
					names = []string{file}
				}
			}
			if err != nil {
				return nil, dialogError(err)
			}
			result := make([]any, 0, len(names))
			registered := make([]string, 0, len(names)*2)
			writable := !flag("directory")
			for _, file := range names {
				handle, err := h.files.add(file, false, writable)
				if err != nil {
					h.files.discardEntries(registered)
					return nil, err
				}
				id := handle["nativeHandle"].(string)
				registered = append(registered, id)
				value, err := h.files.file(id)
				if err != nil {
					h.files.discardEntries(registered)
					return nil, err
				}
				if fileID, ok := value["nativeFile"].(string); ok && fileID != id {
					registered = append(registered, fileID)
				}
				result = append(result, value)
			}
			return guigo.Result{Value: result, Discard: func() { h.files.discardEntries(registered) }}, nil
		}
		if name == "save" {
			result, err := window.SaveFile(ctx, options)
			if err != nil {
				return nil, dialogError(err)
			}
			handle, err := h.files.save(result.Path)
			if err != nil {
				return nil, err
			}
			if result.FilterIndex >= 0 && result.FilterIndex < len(filterMap) && filterMap[result.FilterIndex] >= 0 {
				handle["filterIndex"] = filterMap[result.FilterIndex]
			}
			id := handleID(handle)
			return guigo.Result{Value: handle, Discard: func() { h.files.release(id) }}, nil
		}
		file, err := window.OpenDirectory(ctx, options)
		if err != nil {
			return nil, dialogError(err)
		}
		handle, err := h.files.add(file, true, false)
		if err != nil {
			return nil, err
		}
		id := handleID(handle)
		return guigo.Result{Value: handle, Discard: func() { h.files.release(id) }}, nil
	case "temp.directory":
		dir, err := h.files.tempDirectory()
		if err != nil {
			return nil, err
		}
		id := handleID(dir)
		return guigo.Result{Value: dir, Discard: func() { _ = h.files.removeTempDirectory(id) }}, nil
	case "temp.remove":
		return nil, h.files.removeTempDirectory(text("id"))
	case "file":
		handle := text("handle")
		value, err := h.files.file(handle)
		if err != nil {
			return nil, err
		}
		if fileID, ok := value["nativeFile"].(string); ok && fileID != "" && fileID != handle {
			return guigo.Result{Value: value, Discard: func() { h.files.release(fileID) }}, nil
		}
		return value, nil
	case "release":
		if h.svgStreams != nil {
			for _, key := range []string{"svgUrl", "payloadUrl", nativePayloadURLKey, "textUrl", "annotationsUrl", "objectsUrl"} {
				if streamURL := text(key); streamURL != "" {
					h.svgStreams.deleteByURL(streamURL)
				}
			}
		}
		id := text("file")
		if id == "" {
			id = text("handle")
		}
		if id != "" {
			h.files.release(id)
		}
		return nil, nil
	case "drop.release":
		h.files.discardDrop(text("file"))
		return nil, nil
	case "child":
		parentID, childName, isDir, allowCreate := text("handle"), text("name"), flag("directory"), flag("create")
		value, registered, created, err := h.files.child(parentID, childName, isDir, allowCreate)
		if errors.Is(err, os.ErrNotExist) {
			return nil, &guigo.BridgeError{Name: "NotFoundError", Message: err.Error()}
		}
		if err != nil {
			return nil, err
		}
		if !registered {
			return value, nil
		}
		childID := handleID(value)
		return guigo.Result{Value: value, Discard: func() {
			h.files.discardChild(childID, created)
		}}, nil
	case "remove":
		return nil, h.files.remove(text("handle"), text("name"), flag("recursive"))
	case "write.begin":
		writer, err := h.files.begin(guigo.PageContext(ctx), text("handle"))
		if err != nil {
			return nil, err
		}
		return guigo.Result{Value: map[string]any{"writer": writer.id}, Discard: func() { _ = writer.Abort() }}, nil
	case "write.data", "write.commit", "write.abort":
		id := text("writer")
		h.files.mu.Lock()
		writer := h.files.writers[id]
		h.files.mu.Unlock()
		if writer == nil {
			return nil, fmt.Errorf("写入已结束")
		}
		if name == "write.commit" {
			return nil, writer.Close()
		}
		if name == "write.abort" {
			return nil, writer.Abort()
		}
		if data, ok := args["data"].([]byte); ok {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			_, err := writer.Write(data)
			return nil, err
		}
		descriptor, _ := args["data"].(map[string]any)
		key, _ := descriptor["nativeFile"].(string)
		input, size, release, err := h.files.acquire(key)
		if err != nil {
			return nil, err
		}
		defer release()
		return nil, copyFileContext(ctx, writer, input, size)
	case "fonts":
		if err := h.waitFonts(ctx); err != nil {
			return nil, err
		}
		rawJSON, err := h.getFontsJSON()
		if err != nil {
			return nil, err
		}
		if flag("raw") {
			return guigo.Result{RawBytes: rawJSON, ContentType: "application/json"}, nil
		}
		delivered, wasStreamed := h.maybeStreamRawPayload("", "", rawJSON)
		var discard func()
		if wasStreamed {
			discard = func() { h.discard(delivered) }
		}
		return guigo.Result{Value: delivered, RawBytes: rawJSON, ContentType: "application/json", Discard: discard}, nil
	case "fonts.default":
		var families [][]string
		if rawFamilies, ok := args["families"].([]any); ok {
			families = make([][]string, 0, len(rawFamilies))
			for _, group := range rawFamilies {
				items, ok := group.([]any)
				if !ok {
					continue
				}
				names := make([]string, 0, len(items))
				for _, item := range items {
					if s, ok := item.(string); ok && s != "" {
						names = append(names, s)
					}
				}
				if len(names) > 0 {
					families = append(families, names)
				}
			}
		}
		idx, err := h.selectDefaultFont(ctx, families, text("text"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"index": idx}, nil
	case "fonts.match":
		return h.matchNativeLocalFontsByEngine(ctx, text("engine"), args["disabled"])
	case "title":
		return nil, h.applyWindowTitle(text("title"))
	case "window.info", "window.drag", "window.close", "window.waitPrint":
		if name == "window.waitPrint" {
			if h.waitPrintFn != nil {
				if err := h.waitPrintFn(ctx); err != nil {
					return false, err
				}
				return true, nil
			}
			window := h.waitWindow()
			if window == nil {
				return false, fmt.Errorf("窗口尚未就绪")
			}
			if err := window.WaitPrint(ctx); err != nil {
				return false, err
			}
			return true, nil
		}
		if name == "window.drag" && h.setDragRegionsFn != nil {
			regions, err := parseDragRegions(args)
			if err != nil {
				return nil, err
			}
			return nil, h.setDragRegionsFn(regions)
		}
		window := h.waitWindow()
		if window == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		if name == "window.info" {
			return window.TitleBarInfo()
		}
		if name == "window.close" {
			return h.requestWindowClose(window.Close)
		}
		regions, err := parseDragRegions(args)
		if err != nil {
			return nil, err
		}
		return nil, window.SetDragRegions(regions)
	case "closing.ack":
		h.mu.Lock()
		h.closingRequestedAt = time.Time{}
		h.mu.Unlock()
		return nil, nil
	case "launch.done":
		h.launchMu.Lock()
		if h.launchPending > 0 {
			h.launchPending--
		}
		h.launchMu.Unlock()
		return nil, nil
	case "ready":
		h.launchMu.Lock()
		h.mu.Lock()
		h.frontendReady = true
		h.mu.Unlock()
		h.launchMu.Unlock()
		return nil, h.flushLaunch()
	}
	return nil, fmt.Errorf("未知宿主操作")
}

// requestWindowClose 校验待处理启动文件并在锁外触发窗口关闭，失败时复位关闭状态且不提前锁死外部唤醒
// 入参: closeFn 执行原生窗口关闭的回调
// 返回: bool 是否已发出关闭请求, error 关闭调用错误
func (h *host) requestWindowClose(closeFn func() error) (bool, error) {
	h.launchMu.Lock()
	if h.launchPending != 0 || len(h.pendingPaths) != 0 {
		h.mu.Lock()
		h.closingRequestedAt = time.Time{}
		h.mu.Unlock()
		h.launchMu.Unlock()
		return false, nil
	}
	h.mu.Lock()
	h.closeAllowed = true
	h.closingRequestedAt = time.Time{}
	h.mu.Unlock()
	h.launchMu.Unlock()
	if err := closeFn(); err != nil {
		if !errors.Is(err, guigo.ErrClosed) {
			h.mu.Lock()
			h.closeAllowed = false
			h.mu.Unlock()
		}
		return false, err
	}
	return true, nil
}

// callEngine 执行原生引擎业务调用，按rawMode选择单次原始流直出或传统桥接载荷返回
// 入参: ctx 调用上下文, args 请求参数映射, rawMode 是否启用callRaw单次原始流直出
// 返回: any 调用结果或guigo.Result, error 执行错误
func (h *host) callEngine(ctx context.Context, args map[string]any, rawMode bool) (any, error) {
	id, _ := args["engine"].(string)
	key := id + "/" + fmt.Sprint(args["id"])
	operation, cancel := context.WithCancel(ctx)
	defer cancel()
	h.mu.Lock()
	engine := h.engines[id]
	if _, exists := h.cancels[key]; exists {
		h.mu.Unlock()
		return nil, fmt.Errorf("请求重复")
	}
	if engine == nil {
		h.mu.Unlock()
		return nil, fmt.Errorf("会话已关闭")
	}
	if h.consumeEarlyCancelLocked(key) {
		h.mu.Unlock()
		return nil, context.Canceled
	}
	h.cancels[key] = cancel
	gate := h.engineGateLocked(id)
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.cancels, key); h.mu.Unlock() }()
	callName, _ := args["name"].(string)
	values, _ := args["args"].([]any)
	rotates := rotatesDocResources(callName, values)
	clearsPrint := clearsPrintStreams(callName)
	if rotates || clearsPrint {
		if err := gate.lock(operation); err != nil {
			errMap := map[string]any{"ok": false, "error": err.Error(), "hasNativeFile": false}
			if rawMode {
				return marshalCallRawJSON(errMap)
			}
			return errMap, nil
		}
		defer gate.unlock()
	} else {
		if err := gate.rlock(operation); err != nil {
			errMap := map[string]any{"ok": false, "error": err.Error(), "hasNativeFile": false}
			if rawMode {
				return marshalCallRawJSON(errMap)
			}
			return errMap, nil
		}
		defer gate.runlock()
	}
	if callName == "ofdgoMatchNativeLocalFonts" {
		var disabledArg any
		if len(values) > 0 {
			disabledArg = values[0]
		}
		matched, matchErr := h.matchNativeLocalFonts(operation, engine, disabledArg)
		if matchErr != nil {
			errMap := map[string]any{"ok": false, "error": matchErr.Error(), "hasNativeFile": false}
			if rawMode {
				return marshalCallRawJSON(errMap)
			}
			return errMap, nil
		}
		okMap := map[string]any{"ok": true, "hasNativeFile": false, "data": matched}
		if rawMode {
			return marshalCallRawJSON(okMap)
		}
		return okMap, nil
	}
	if dirID, hasDirOpt := extractOutputDirHandleID(callName, values); hasDirOpt {
		dirWriter, dirErr := h.files.openDirStreamWriter(dirID)
		if dirErr != nil {
			errMap := map[string]any{"ok": false, "error": dirErr.Error(), "hasNativeFile": false}
			if rawMode {
				return marshalCallRawJSON(errMap)
			}
			return errMap, nil
		}
		operation = webui.WithOutputDirWriter(operation, dirWriter)
	}
	docToken := ""
	if h.docResources != nil {
		docToken = h.docResources.currentToken(id)
		if callName == "ofdgoSVGFontData" && len(values) > 0 {
			if fontName, ok := values[0].(string); ok && fontName != "" {
				if resURL, size, hit := h.docResources.lookup(id, docToken, fontName); hit {
					hitMap := map[string]any{"ok": true, "hasNativeFile": false, "data": map[string]any{"url": resURL, "size": size}}
					if rawMode {
						return marshalCallRawJSON(hitMap)
					}
					return hitMap, nil
				}
			}
		}
		if callName == "ofdgoRenderPage" && len(values) > 4 {
			hasKnown4 := !isEmptyKnownResourceArg(values[4])
			hasKnown5 := len(values) > 5 && !isEmptyKnownResourceArg(values[5])
			if hasKnown4 || hasKnown5 {
				values = append([]any(nil), values...)
				if engine.KnownResource != nil {
					values[4] = nil
					if len(values) > 5 {
						values[5] = nil
					}
				} else {
					values[4] = filterKnownResources(h.docResources, id, docToken, values[4])
					if len(values) > 5 {
						values[5] = filterKnownResources(h.docResources, id, docToken, values[5])
					}
				}
			}
		}
	}
	var printToken uint64
	if h.svgStreams != nil && callName == "ofdgoPrintSide" {
		printToken = h.svgStreams.currentPrintToken(id)
	}
	finishCall := h.files.beginHolderCall(id, callName, values)
	defer finishCall(false)
	var emitFn func(any)
	if !rawMode || (callName != "ofdgoRenderPage" && callName != "ofdgoPageText" && callName != "ofdgoPageInteractions") {
		emitFn = func(event any) {
			if value, ok := event.(map[string]any); ok {
				value["id"] = args["id"]
				h.emit("ofdgo.engine."+id, value)
			}
		}
	}
	if rawMode && callName == "ofdgoRenderPage" {
		directRes := engine.RenderPageDirect(operation, values, emitFn)
		pageCtx := guigo.PageContext(ctx)
		if err := operation.Err(); err != nil {
			finishCall(false)
			return guigo.Result{}, err
		}
		rawRes, retryNeeded, err := h.encodeRenderPageDirectRawMode(pageCtx, id, docToken, directRes, true)
		if err == nil && retryNeeded && operation.Err() == nil && pageCtx.Err() == nil {
			directRes = engine.RenderPageDirect(operation, values, emitFn)
			if err := operation.Err(); err != nil {
				finishCall(false)
				return guigo.Result{}, err
			}
			rawRes, _, err = h.encodeRenderPageDirectRawMode(pageCtx, id, docToken, directRes, false)
		}
		finishCall(directRes.OK)
		return rawRes, err
	}
	result := engine.CallDirect(operation, callName, values, emitFn)
	succeeded := result != nil && result["ok"] == true
	keepDetect := callName == "ofdgoDetectFormat" && result != nil && result["code"] == "credentialsRequired"
	finishCall(succeeded || keepDetect)
	if succeeded && rotates {
		h.tokenMu.Lock()
		if h.docResources != nil {
			newToken := h.docResources.rotate(id)
			docToken = newToken
			if newToken != "" {
				engine.ImageURLPrefix = "/__native/resource/" + newToken + "/"
			} else {
				engine.ImageURLPrefix = ""
			}
			if h.svgStreams != nil {
				h.svgStreams.rotateDocToken(id, newToken)
			}
		} else if h.svgStreams != nil {
			h.svgStreams.clearEngine(id)
		}
		h.tokenMu.Unlock()
	} else if succeeded && clearsPrint && h.svgStreams != nil {
		h.tokenMu.Lock()
		h.svgStreams.clearEnginePrint(id)
		h.tokenMu.Unlock()
	}
	if succeeded && callName == "ofdgoOpen" {
		h.attachOpenMatchedFonts(operation, id, engine, values, result)
	}
	pageCtx := guigo.PageContext(ctx)
	if rawMode {
		if err := operation.Err(); err != nil {
			return guigo.Result{}, err
		}
		return h.encodeCallRaw(pageCtx, id, docToken, printToken, callName, values, result)
	}
	var encoded any
	var hasManaged bool
	if succeeded && callName == "ofdgoRenderPage" {
		encoded, hasManaged = h.encodeRenderPage(pageCtx, id, docToken, result)
	} else if succeeded && (callName == "ofdgoPageText" || callName == "ofdgoPageInteractions") {
		encoded, hasManaged = h.encodePageText(pageCtx, id, docToken, result)
	} else if succeeded && callName == "ofdgoPrintSide" {
		encoded, hasManaged = h.encodePrintSideAt(pageCtx, id, printToken, extractPrintSideIndex(values), result)
	} else if succeeded && callName == "ofdgoSVGFontData" {
		encoded, hasManaged = h.encodeSVGFontData(pageCtx, id, docToken, values, result)
	} else {
		encoded, hasManaged = h.encode(pageCtx, result)
	}
	delivered, wasStreamed := h.maybeStreamPayload(id, docToken, encoded)
	if wasStreamed {
		return guigo.Result{Value: delivered, Discard: func() {
			h.discard(delivered)
			if hasManaged {
				h.discard(encoded)
			}
		}}, nil
	}
	if hasManaged {
		return guigo.Result{Value: delivered, Discard: func() { h.discard(encoded) }}, nil
	}
	return delivered, nil
}

// encodeRenderPageDirectRawMode 编码强类型页面直出帧并在允许重试时检测跨页淘汰导致的已知图像缺失
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, res 强类型页面渲染结果, allowRetry 是否允许检测缺失并触发重渲染
// 返回: guigo.Result 原始流或安全托管响应, bool 是否需要重渲染补齐缺失图像, error 编码错误
func (h *host) encodeRenderPageDirectRawMode(ctx context.Context, engineID, docToken string, res webui.DirectRenderPageResult, allowRetry bool) (guigo.Result, bool, error) {
	if err := ctx.Err(); err != nil {
		return guigo.Result{}, false, err
	}
	if !res.OK {
		envelope := directRawPageEnvelope{
			OK:            false,
			Error:         res.Error,
			Code:          res.Code,
			ReasonCode:    res.ReasonCode,
			Canceled:      res.Canceled,
			HasNativeFile: false,
		}
		rawRes, err := marshalCallRawJSON(envelope)
		return rawRes, false, err
	}
	usedFonts := res.UsedFonts
	if usedFonts == nil {
		usedFonts = []string{}
	}
	if res.BitmapMode {
		links := res.Links
		if links == nil {
			links = []any{}
		}
		pageData := &directRawPageData{
			Index:           res.Index,
			Number:          res.Number,
			ID:              res.ID,
			Width:           res.Width,
			Height:          res.Height,
			PreviewOnly:     res.PreviewOnly,
			BitmapMode:      true,
			BitmapMIME:      res.BitmapMIME,
			BitmapWidth:     res.BitmapWidth,
			BitmapHeight:    res.BitmapHeight,
			BitmapOpaque:    res.BitmapOpaque,
			BitmapLength:    len(res.BitmapBytes),
			TextDeferred:    res.TextDeferred,
			ObjectsDeferred: res.ObjectsDeferred,
			HasOpenAction:   res.HasOpenAction,
			Links:           links,
			Fonts:           []directRawFont{},
			Images:          []directRawImage{},
			UsedFonts:       usedFonts,
		}
		payloadURLs := h.fillDirectRawPayloads(engineID, docToken, pageData, res.TextJSON, res.AnnotationsJSON, res.Objects)
		envelope := directRawPageEnvelope{
			OK:            true,
			HasNativeFile: false,
			Bin:           "bitmap",
			Data:          pageData,
		}
		parts, discard, err := marshalNoEscapeFrameParts(envelope, res.BitmapBytes)
		if err != nil {
			h.deletePayloadURLs(payloadURLs)
			return guigo.Result{}, false, err
		}
		if err := ctx.Err(); err != nil {
			discard()
			h.deletePayloadURLs(payloadURLs)
			return guigo.Result{}, false, err
		}
		return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, false, nil
	}
	hasNative := false
	imagesFallback := false
	var managedFiles []string
	imgCount := len(res.Images)
	fontCount := len(res.Fonts)
	totalResources := imgCount + fontCount
	var batchResults []docResourceLookupResult
	batchExpired := false
	if h.docResources != nil && totalResources > 0 {
		var stackItems [16]docResourcePutItem
		var batchItems []docResourcePutItem
		if totalResources <= len(stackItems) {
			batchItems = stackItems[:totalResources]
		} else {
			batchItems = make([]docResourcePutItem, totalResources)
		}
		for i, img := range res.Images {
			batchItems[i] = docResourcePutItem{name: img.Name, mimeType: img.MIME, data: img.Bytes}
		}
		for i, font := range res.Fonts {
			mimeType := ""
			if len(font.Data) > 0 {
				mimeType = fontMIME(font.Data)
			}
			batchItems[imgCount+i] = docResourcePutItem{name: font.Name, mimeType: mimeType, data: font.Data}
		}
		batchResults, batchExpired = h.docResources.syncBatch(engineID, docToken, batchItems)
		if allowRetry && !batchExpired {
			for i, img := range res.Images {
				if len(img.Bytes) == 0 && img.Name != "" && (len(batchResults) <= i || !batchResults[i].hit) {
					return guigo.Result{}, true, nil
				}
			}
		}
	}
	images := make([]directRawImage, imgCount)
	for i, img := range res.Images {
		entry := directRawImage{Name: img.Name, MIME: img.MIME}
		if len(img.Bytes) > 0 {
			if len(batchResults) > i {
				if batchResults[i].hit {
					entry.URL = batchResults[i].url
					entry.Size = batchResults[i].size
					images[i] = entry
					continue
				}
				if batchExpired {
					images[i] = entry
					continue
				}
			}
			desc := h.files.bytes(ctx, img.Bytes)
			entry.Bytes = desc
			if fid, ok := desc["nativeFile"].(string); ok && fid != "" {
				managedFiles = append(managedFiles, fid)
			}
			hasNative = true
			imagesFallback = true
		} else if len(batchResults) > i && batchResults[i].hit {
			entry.URL = batchResults[i].url
			entry.Size = batchResults[i].size
		}
		images[i] = entry
	}
	fonts := make([]directRawFont, fontCount)
	for i, font := range res.Fonts {
		entry := directRawFont{Name: font.Name, Weight: font.Weight, Style: font.Style}
		pos := imgCount + i
		if len(font.Data) > 0 {
			if len(batchResults) > pos {
				if batchResults[pos].hit {
					entry.URL = batchResults[pos].url
					entry.Size = batchResults[pos].size
					fonts[i] = entry
					continue
				}
				if batchExpired {
					fonts[i] = entry
					continue
				}
			}
			desc := h.files.bytes(ctx, font.Data)
			entry.Data = desc
			if fid, ok := desc["nativeFile"].(string); ok && fid != "" {
				managedFiles = append(managedFiles, fid)
			}
			hasNative = true
		} else if len(batchResults) > pos && batchResults[pos].hit {
			entry.URL = batchResults[pos].url
			entry.Size = batchResults[pos].size
		}
		fonts[i] = entry
	}
	releaseManaged := func() {
		for _, fid := range managedFiles {
			h.files.release(fid)
		}
	}
	if err := ctx.Err(); err != nil {
		releaseManaged()
		return guigo.Result{}, false, err
	}
	links := res.Links
	if links == nil {
		links = []any{}
	}
	trustedSVG := res.TrustedSVG && !imagesFallback
	pageData := &directRawPageData{
		Index:           res.Index,
		Number:          res.Number,
		ID:              res.ID,
		Width:           res.Width,
		Height:          res.Height,
		PreviewOnly:     res.PreviewOnly,
		TrustedSVG:      trustedSVG,
		SVGPrefixSafe:   res.SVGPrefixSafe,
		TextDeferred:    res.TextDeferred,
		ObjectsDeferred: res.ObjectsDeferred,
		HasOpenAction:   res.HasOpenAction,
		Links:           links,
		Fonts:           fonts,
		Images:          images,
		UsedFonts:       usedFonts,
	}
	payloadURLs := h.fillDirectRawPayloads(engineID, docToken, pageData, res.TextJSON, res.AnnotationsJSON, res.Objects)
	releaseAll := func() {
		releaseManaged()
		h.deletePayloadURLs(payloadURLs)
	}
	envelope := directRawPageEnvelope{
		OK:            true,
		HasNativeFile: hasNative,
		Data:          pageData,
	}
	if len(managedFiles) > 0 {
		pageData.SVG = string(res.SVGBytes)
		raw, err := marshalNoEscape(envelope)
		if err != nil {
			releaseAll()
			return guigo.Result{}, false, err
		}
		if err := ctx.Err(); err != nil {
			releaseAll()
			return guigo.Result{}, false, err
		}
		return guigo.Result{Value: json.RawMessage(raw), Discard: releaseAll}, false, nil
	}
	parts, discard, err := marshalNoEscapeFrameParts(envelope, res.SVGBytes)
	if err != nil {
		h.deletePayloadURLs(payloadURLs)
		return guigo.Result{}, false, err
	}
	if err := ctx.Err(); err != nil {
		discard()
		h.deletePayloadURLs(payloadURLs)
		return guigo.Result{}, false, err
	}
	return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, false, nil
}

// deletePayloadURLs 批量删除本次调用中已创建但因编码失败或取消未交付的一次性载荷流
// 入参: urls 待清理的载荷流URL列表
func (h *host) deletePayloadURLs(urls []string) {
	if h.svgStreams == nil || len(urls) == 0 {
		return
	}
	for _, streamURL := range urls {
		if streamURL != "" {
			h.svgStreams.deleteByURL(streamURL)
		}
	}
}

// fillDirectRawPayloads 对强类型页面响应的大体积text、annotations与objects按64KiB阈值分流至一次性内存流
// 入参: engineID 会话标识, docToken 文档资源令牌, pageData 目标页面数据结构, textBytes 文本JSON字节, annBytes 注解JSON字节, objects 可选页面对象切片
// 返回: []string 本次写入svgStreams的载荷流URL列表
func (h *host) fillDirectRawPayloads(engineID, docToken string, pageData *directRawPageData, textBytes, annBytes []byte, objects []any) []string {
	if len(textBytes) == 0 {
		textBytes = []byte("{}")
	}
	if len(annBytes) == 0 {
		annBytes = []byte("[]")
	}
	var objBytes []byte
	hasObjects := objects != nil
	if hasObjects {
		if len(objects) == 0 {
			objBytes = []byte("[]")
		} else if encoded, err := marshalNoEscape(objects); err == nil {
			objBytes = encoded
		} else {
			objBytes = []byte("[]")
		}
	}
	totalSize := len(textBytes) + len(annBytes) + len(objBytes)
	if totalSize <= inlinePayloadMaxBytes || h.svgStreams == nil {
		pageData.Text = json.RawMessage(textBytes)
		pageData.Annotations = json.RawMessage(annBytes)
		if hasObjects {
			pageData.Objects = json.RawMessage(objBytes)
		}
		return nil
	}
	type directPayloadField struct {
		kind     int
		data     []byte
		fallback string
		streamed bool
	}
	fields := [3]directPayloadField{
		{kind: 0, data: textBytes, fallback: "{}"},
		{kind: 1, data: annBytes, fallback: "[]"},
	}
	count := 2
	if hasObjects {
		fields[2] = directPayloadField{kind: 2, data: objBytes, fallback: "[]"}
		count = 3
	}
	remaining := totalSize
	for i := 0; i < count; i++ {
		if len(fields[i].data) > inlinePayloadMaxBytes {
			fields[i].streamed = true
			remaining -= len(fields[i].data)
		}
	}
	for remaining > inlinePayloadMaxBytes {
		largest := -1
		for i := 0; i < count; i++ {
			if fields[i].streamed || len(fields[i].data) <= 2 {
				continue
			}
			if largest < 0 || len(fields[i].data) > len(fields[largest].data) {
				largest = i
			}
		}
		if largest < 0 {
			break
		}
		fields[largest].streamed = true
		remaining -= len(fields[largest].data)
	}
	var urls []string
	for i := 0; i < count; i++ {
		field := &fields[i]
		if !field.streamed {
			switch field.kind {
			case 0:
				pageData.Text = json.RawMessage(field.data)
			case 1:
				pageData.Annotations = json.RawMessage(field.data)
			case 2:
				pageData.Objects = json.RawMessage(field.data)
			}
			continue
		}
		var payloadURL string
		var expired bool
		if h.docResources != nil {
			payloadURL, expired = h.svgStreams.putPayloadForDoc(engineID, docToken, field.data, "")
		} else {
			payloadURL, expired = h.svgStreams.putStream(engineID, "", false, field.data, "", "/__native/payload/", "application/json; charset=utf-8", true)
		}
		if payloadURL != "" {
			urls = append(urls, payloadURL)
			switch field.kind {
			case 0:
				pageData.TextURL = payloadURL
			case 1:
				pageData.AnnotationsURL = payloadURL
			case 2:
				pageData.ObjectsURL = payloadURL
			}
		} else if expired {
			switch field.kind {
			case 0:
				pageData.Text = json.RawMessage(field.fallback)
			case 1:
				pageData.Annotations = json.RawMessage(field.fallback)
			case 2:
				pageData.Objects = json.RawMessage(field.fallback)
			}
		} else {
			switch field.kind {
			case 0:
				pageData.Text = json.RawMessage(field.data)
			case 1:
				pageData.Annotations = json.RawMessage(field.data)
			case 2:
				pageData.Objects = json.RawMessage(field.data)
			}
		}
	}
	return urls
}

// encodeCallRawSingleBinary 将响应data中的单个二进制[]byte字段移至RawParts尾部并写入顶层__bin字段名
// 入参: ctx 页面上下文, result 原生调用结果, keys 按优先级检查的二进制字段名列表
// 返回: guigo.Result 原始二进制帧结果, bool 是否命中单二进制直出, error 编码或取消错误
func (h *host) encodeCallRawSingleBinary(ctx context.Context, result map[string]any, keys ...string) (guigo.Result, bool, error) {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return guigo.Result{}, false, nil
	}
	matchedKey := ""
	var raw []byte
	for _, k := range keys {
		if b, isBytes := data[k].([]byte); isBytes {
			matchedKey = k
			raw = b
			break
		}
	}
	if matchedKey == "" {
		return guigo.Result{}, false, nil
	}
	out := make(map[string]any, len(data))
	hasNative := false
	hasManaged := false
	for key, item := range data {
		if key == matchedKey {
			continue
		}
		val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
		out[key] = val
		if itemNative {
			hasNative = true
		}
		if itemManaged {
			hasManaged = true
		}
	}
	meta := make(map[string]any, len(result)+2)
	for key, item := range result {
		if key == "data" {
			meta[key] = out
		} else {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			meta[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	meta["hasNativeFile"] = hasNative
	if err := ctx.Err(); err != nil {
		if hasManaged {
			h.discard(meta)
		}
		return guigo.Result{}, true, err
	}
	if hasManaged {
		h.discard(meta)
		return guigo.Result{}, false, nil
	}
	meta["__bin"] = matchedKey
	parts, discard, err := marshalNoEscapeFrameParts(meta, raw)
	if err != nil {
		return guigo.Result{}, true, err
	}
	return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, true, nil
}

// encodeCallRawPackedBinary 将响应data.images与data.files中的多块二进制[]byte零拷贝合包至RawParts并输出__binPack描述表
// 入参: ctx 页面上下文, result 原生调用结果
// 返回: guigo.Result 多段原始二进制帧结果, bool 是否命中合包直出, error 编码或取消错误
func (h *host) encodeCallRawPackedBinary(ctx context.Context, result map[string]any) (guigo.Result, bool, error) {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return guigo.Result{}, false, nil
	}
	specs := [2]struct {
		list string
		keys []string
	}{
		{list: "images", keys: []string{"thumb", "bytes"}},
		{list: "files", keys: []string{"bytes"}},
	}
	var pack []binPackEntry
	var tails [][]byte
	offset := 0
	replacedLists := make(map[string][]any, 2)
	for _, spec := range specs {
		rawList, exists := data[spec.list]
		if !exists || rawList == nil {
			continue
		}
		var listItems []any
		switch typed := rawList.(type) {
		case []any:
			listItems = typed
		case []map[string]any:
			listItems = make([]any, len(typed))
			for i, item := range typed {
				listItems[i] = item
			}
		default:
			continue
		}
		var copiedList []any
		for i, rawItem := range listItems {
			itemMap, isMap := rawItem.(map[string]any)
			if !isMap {
				continue
			}
			var copiedItem map[string]any
			for _, key := range spec.keys {
				b, isBytes := itemMap[key].([]byte)
				if !isBytes {
					continue
				}
				if copiedList == nil {
					copiedList = make([]any, len(listItems))
					copy(copiedList, listItems)
				}
				if copiedItem == nil {
					copiedItem = make(map[string]any, len(itemMap))
					for k, v := range itemMap {
						copiedItem[k] = v
					}
					copiedList[i] = copiedItem
				}
				delete(copiedItem, key)
				pack = append(pack, binPackEntry{
					List:   spec.list,
					Index:  i,
					Key:    key,
					Offset: offset,
					Length: len(b),
				})
				if len(b) > 0 {
					tails = append(tails, b)
					offset += len(b)
				}
			}
		}
		if copiedList != nil {
			replacedLists[spec.list] = copiedList
		}
	}
	if len(tails) == 0 {
		return guigo.Result{}, false, nil
	}
	out := make(map[string]any, len(data))
	hasNative := false
	hasManaged := false
	for key, item := range data {
		if list, replaced := replacedLists[key]; replaced {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, list)
			out[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
			continue
		}
		val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
		out[key] = val
		if itemNative {
			hasNative = true
		}
		if itemManaged {
			hasManaged = true
		}
	}
	meta := make(map[string]any, len(result)+2)
	for key, item := range result {
		if key == "data" {
			meta[key] = out
		} else {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			meta[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	meta["hasNativeFile"] = hasNative
	if err := ctx.Err(); err != nil {
		if hasManaged {
			h.discard(meta)
		}
		return guigo.Result{}, true, err
	}
	if hasManaged {
		h.discard(meta)
		return guigo.Result{}, false, nil
	}
	meta["__binPack"] = pack
	parts, discard, err := marshalNoEscapeFrameMultiParts(meta, tails)
	if err != nil {
		return guigo.Result{}, true, err
	}
	return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, true, nil
}

// encodeCallRaw 将引擎调用结果编码为callRaw单次原始字节帧或无转义JSON直出响应，含托管临时资源时回退支持失败释放的安全响应路径
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, printToken 打印流令牌, callName 业务方法名, args 请求参数, result 原生调用结果
// 返回: guigo.Result 原始流或安全托管响应, error 编码错误
func (h *host) encodeCallRaw(ctx context.Context, engineID, docToken string, printToken uint64, callName string, args []any, result map[string]any) (guigo.Result, error) {
	if err := ctx.Err(); err != nil {
		return guigo.Result{}, err
	}
	succeeded := result != nil && result["ok"] == true
	if succeeded && callName == "ofdgoRenderPage" {
		if data, ok := result["data"].(map[string]any); ok {
			out := make(map[string]any, len(data)+4)
			var svgBytes []byte
			var bitmapBytes []byte
			bitmapMode, _ := data["bitmapMode"].(bool)
			payloadStreamed := h.encodePayloadFields(engineID, docToken, data, out)
			hasNative := false
			hasManaged := false
			imagesFallback := false
			for key, item := range data {
				switch key {
				case "text", "annotations", "objects":
					continue
				case "bitmapBytes":
					if raw, isBytes := item.([]byte); isBytes {
						bitmapBytes = raw
					}
				case "svg":
					switch svgVal := item.(type) {
					case []byte:
						svgBytes = svgVal
					case string:
						svgBytes = []byte(svgVal)
					}
				case "images":
					val, itemNative := h.encodeRenderImagesTracked(ctx, engineID, docToken, item)
					out[key] = val
					if itemNative {
						hasNative = true
						hasManaged = true
						imagesFallback = true
					}
				case "fonts":
					val, itemNative := h.encodeRenderFontsTracked(ctx, engineID, docToken, item)
					out[key] = val
					if itemNative {
						hasNative = true
						hasManaged = true
					}
				case "usedFonts":
					if list, ok := item.([]string); ok && list != nil {
						out[key] = list
					} else if list, ok := item.([]any); ok && list != nil {
						out[key] = list
					} else {
						out[key] = []string{}
					}
				case "index", "number", "id", "width", "height", "previewOnly", "hasOpenAction", "textDeferred", "objectsDeferred", "links", "trustedSvg", "svgPrefixSafe", "bitmapMode", "bitmapMime", "bitmapWidth", "bitmapHeight", "bitmapOpaque", "bitmapLength":
					out[key] = item
				default:
					val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
					out[key] = val
					if itemNative {
						hasNative = true
					}
					if itemManaged {
						hasManaged = true
					}
				}
			}
			if imagesFallback {
				out["trustedSvg"] = false
			}
			meta := make(map[string]any, len(result)+2)
			for key, item := range result {
				if key == "data" {
					meta[key] = out
				} else {
					val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
					meta[key] = val
					if itemNative {
						hasNative = true
					}
					if itemManaged {
						hasManaged = true
					}
				}
			}
			meta["hasNativeFile"] = hasNative
			if err := ctx.Err(); err != nil {
				if hasManaged || payloadStreamed {
					h.discard(meta)
				}
				return guigo.Result{}, err
			}
			if bitmapMode && !hasManaged {
				meta["__bin"] = "bitmap"
				out["svg"] = ""
				out["bitmapLength"] = len(bitmapBytes)
				parts, discard, err := marshalNoEscapeFrameParts(meta, bitmapBytes)
				if err != nil {
					if payloadStreamed {
						h.discard(meta)
					}
					return guigo.Result{}, err
				}
				if err := ctx.Err(); err != nil {
					discard()
					if payloadStreamed {
						h.discard(meta)
					}
					return guigo.Result{}, err
				}
				return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
			}
			if hasManaged {
				out["svg"] = string(svgBytes)
				raw, err := marshalNoEscape(meta)
				if err != nil {
					h.discard(meta)
					return guigo.Result{}, err
				}
				if err := ctx.Err(); err != nil {
					h.discard(meta)
					return guigo.Result{}, err
				}
				return guigo.Result{Value: json.RawMessage(raw), Discard: func() { h.discard(meta) }}, nil
			}
			out["svg"] = ""
			parts, discard, err := marshalNoEscapeFrameParts(meta, svgBytes)
			if err != nil {
				if payloadStreamed {
					h.discard(meta)
				}
				return guigo.Result{}, err
			}
			if err := ctx.Err(); err != nil {
				discard()
				if payloadStreamed {
					h.discard(meta)
				}
				return guigo.Result{}, err
			}
			return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
		}
	}
	if succeeded && (callName == "ofdgoPageText" || callName == "ofdgoPageInteractions") {
		if data, ok := result["data"].(map[string]any); ok {
			out := make(map[string]any, len(data)+2)
			payloadStreamed := h.encodePayloadFields(engineID, docToken, data, out)
			hasNative := payloadStreamed
			hasManaged := payloadStreamed
			for key, item := range data {
				switch key {
				case "text", "annotations", "objects":
					continue
				case "index", "links":
					out[key] = item
				default:
					val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
					out[key] = val
					if itemNative {
						hasNative = true
					}
					if itemManaged {
						hasManaged = true
					}
				}
			}
			payload := make(map[string]any, len(result)+1)
			for key, item := range result {
				if key == "data" {
					payload[key] = out
				} else {
					val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
					payload[key] = val
					if itemNative {
						hasNative = true
					}
					if itemManaged {
						hasManaged = true
					}
				}
			}
			payload["hasNativeFile"] = hasNative
			if err := ctx.Err(); err != nil {
				if hasManaged {
					h.discard(payload)
				}
				return guigo.Result{}, err
			}
			if hasManaged {
				raw, err := marshalNoEscape(payload)
				if err != nil {
					h.discard(payload)
					return guigo.Result{}, err
				}
				if err := ctx.Err(); err != nil {
					h.discard(payload)
					return guigo.Result{}, err
				}
				return guigo.Result{Value: json.RawMessage(raw), Discard: func() { h.discard(payload) }}, nil
			}
			return marshalCallRawJSON(payload)
		}
	}
	if succeeded {
		switch callName {
		case "ofdgoToolThumb":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "bytes", "data", "thumb"); handled {
				return res, err
			}
		case "ofdgoInspectImage", "ofdgoPrintSideImage", "ofdgoImagePreview":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "bytes", "data", "png", "image"); handled {
				return res, err
			}
		case "ofdgoExportPage":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "blob", "bytes", "data"); handled {
				return res, err
			}
		case "ofdgoToolMerge":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "bytes"); handled {
				return res, err
			}
		case "ofdgoToolStitch":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "bytes"); handled {
				return res, err
			}
			if res, handled, err := h.encodeCallRawPackedBinary(ctx, result); handled {
				return res, err
			}
		case "ofdgoToolExtract", "ofdgoToolSplit":
			if res, handled, err := h.encodeCallRawSingleBinary(ctx, result, "bytes"); handled {
				return res, err
			}
			if res, handled, err := h.encodeCallRawPackedBinary(ctx, result); handled {
				return res, err
			}
		}
	}
	if succeeded && (callName == "ofdgoFontFace" || callName == "ofdgoEditorFont") {
		if data, ok := result["data"].(map[string]any); ok {
			if raw, ok := data["bytes"].([]byte); ok {
				meta := map[string]any{"ok": true, "hasNativeFile": false, "__bin": "bytes", "data": map[string]any{}}
				parts, discard, err := marshalNoEscapeFrameParts(meta, raw)
				if err != nil {
					return guigo.Result{}, err
				}
				return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
			}
		}
	}
	if succeeded && callName == "ofdgoSVGFontData" {
		if data, ok := result["data"].(map[string]any); ok {
			if raw, ok := data["bytes"].([]byte); ok {
				if h.docResources != nil && len(args) > 0 && len(raw) > 0 {
					if fontName, ok := args[0].(string); ok && fontName != "" {
						resURL, expired := h.docResources.put(engineID, docToken, fontName, fontMIME(raw), raw)
						if expired {
							return marshalCallRawJSON(map[string]any{"ok": true, "hasNativeFile": false, "data": map[string]any{}})
						}
						if resURL != "" {
							return marshalCallRawJSON(map[string]any{"ok": true, "hasNativeFile": false, "data": map[string]any{"url": resURL, "size": len(raw)}})
						}
					}
				}
				meta := map[string]any{"ok": true, "hasNativeFile": false, "__bin": "bytes", "data": map[string]any{}}
				parts, discard, err := marshalNoEscapeFrameParts(meta, raw)
				if err != nil {
					return guigo.Result{}, err
				}
				return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
			}
		}
	}
	if succeeded && callName == "ofdgoRichTextFonts" {
		if items, ok := result["data"].([]any); ok {
			entries := make([]richTextFontFrameEntry, 0, len(items))
			tails := make([][]byte, 0, len(items))
			offset := 0
			valid := true
			for _, item := range items {
				fontMap, ok := item.(map[string]any)
				if !ok {
					valid = false
					break
				}
				key, _ := fontMap["key"].(string)
				raw, _ := fontMap["data"].([]byte)
				entries = append(entries, richTextFontFrameEntry{Key: key, Offset: offset, Length: len(raw)})
				offset += len(raw)
				if len(raw) > 0 {
					tails = append(tails, raw)
				}
			}
			if valid {
				meta := map[string]any{"ok": true, "hasNativeFile": false, "__bin": "richTextFonts", "data": entries}
				parts, discard, err := marshalNoEscapeFrameMultiParts(meta, tails)
				if err != nil {
					return guigo.Result{}, err
				}
				return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
			}
		}
	}
	if succeeded && callName == "ofdgoPrintSide" {
		if data, ok := result["data"].(map[string]any); ok {
			out := make(map[string]any, len(data)+2)
			hasNative := false
			hasManaged := false
			var tailSVG []byte
			useStream := false
			for key, item := range data {
				if key == "svg" {
					var svgBytes []byte
					var svgText string
					var hasSVG bool
					switch svgVal := item.(type) {
					case []byte:
						svgBytes = svgVal
						hasSVG = true
					case string:
						svgText = svgVal
						hasSVG = true
					}
					if hasSVG {
						svgLen := len(svgBytes)
						if svgLen == 0 {
							svgLen = len(svgText)
						}
						if h.svgStreams != nil && svgLen > inlineSVGMaxBytes {
							var svgURL string
							sideIdx := extractPrintSideIndex(args)
							if len(svgBytes) > 0 {
								svgURL = h.svgStreams.putPrintSide(engineID, printToken, sideIdx, svgBytes)
							} else {
								svgURL = h.svgStreams.putPrintSideText(engineID, printToken, sideIdx, svgText)
							}
							if svgURL != "" {
								out["svgUrl"] = svgURL
								out["svgBytes"] = svgLen
								hasManaged = true
								useStream = true
								continue
							}
						}
						if svgLen > inlineSVGMaxBytes {
							if len(svgBytes) == 0 && len(svgText) > 0 {
								svgBytes = []byte(svgText)
							}
							tailSVG = svgBytes
							out["svg"] = ""
							continue
						}
						if len(svgText) > 0 {
							out["svg"] = svgText
						} else {
							out["svg"] = string(svgBytes)
						}
						continue
					}
				}
				val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
				out[key] = val
				if itemNative {
					hasNative = true
				}
				if itemManaged {
					hasManaged = true
				}
			}
			encoded := make(map[string]any, len(result)+1)
			for key, item := range result {
				if key == "data" {
					encoded[key] = out
				} else {
					val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
					encoded[key] = val
					if itemNative {
						hasNative = true
					}
					if itemManaged {
						hasManaged = true
					}
				}
			}
			encoded["hasNativeFile"] = hasNative
			if err := ctx.Err(); err != nil {
				if hasManaged {
					h.discard(encoded)
				}
				return guigo.Result{}, err
			}
			if hasManaged {
				if !useStream && len(tailSVG) > 0 {
					out["svg"] = string(tailSVG)
				}
				raw, err := marshalNoEscape(encoded)
				if err != nil {
					h.discard(encoded)
					return guigo.Result{}, err
				}
				if err := ctx.Err(); err != nil {
					h.discard(encoded)
					return guigo.Result{}, err
				}
				return guigo.Result{Value: json.RawMessage(raw), Discard: func() { h.discard(encoded) }}, nil
			}
			if len(tailSVG) > 0 {
				parts, discard, err := marshalNoEscapeFrameParts(encoded, tailSVG)
				if err != nil {
					return guigo.Result{}, err
				}
				return guigo.Result{RawParts: parts, ContentType: "application/octet-stream", Discard: discard}, nil
			}
			return marshalCallRawJSON(encoded)
		}
	}
	encoded, hasManaged := h.encode(ctx, result)
	if err := ctx.Err(); err != nil {
		if hasManaged {
			h.discard(encoded)
		}
		return guigo.Result{}, err
	}
	if hasManaged {
		raw, err := marshalNoEscape(encoded)
		if err != nil {
			h.discard(encoded)
			return guigo.Result{}, err
		}
		if err := ctx.Err(); err != nil {
			h.discard(encoded)
			return guigo.Result{}, err
		}
		return guigo.Result{Value: json.RawMessage(raw), Discard: func() { h.discard(encoded) }}, nil
	}
	return marshalCallRawJSON(encoded)
}

// encodePayloadFields 对大体积text、annotations与objects载荷按64KiB阈值分流至一次性内存流
// 入参: engineID 会话标识, docToken 文档资源令牌, data 原生页面数据映射, out 编码输出映射
// 返回: bool 是否至少写入了一个载荷流地址
func (h *host) encodePayloadFields(engineID, docToken string, data, out map[string]any) bool {
	type payloadCandidate struct {
		key      string
		urlKey   string
		fallback string
		data     []byte
		text     string
		size     int
		streamed bool
	}
	specs := [3]struct {
		key      string
		urlKey   string
		fallback string
	}{
		{key: "text", urlKey: "textUrl", fallback: "{}"},
		{key: "annotations", urlKey: "annotationsUrl", fallback: "[]"},
		{key: "objects", urlKey: "objectsUrl", fallback: "[]"},
	}
	var fields [3]payloadCandidate
	count := 0
	totalSize := 0
	for _, spec := range specs {
		item, exists := data[spec.key]
		if !exists {
			continue
		}
		if spec.key == "objects" {
			if item == nil {
				continue
			}
			if list, ok := item.([]any); ok && len(list) == 0 {
				fields[count] = payloadCandidate{key: spec.key, urlKey: spec.urlKey, fallback: spec.fallback, text: "[]", size: 2}
				totalSize += 2
				count++
				continue
			}
		}
		rawBytes, rawText, size := extractPayloadField(item, spec.fallback)
		fields[count] = payloadCandidate{key: spec.key, urlKey: spec.urlKey, fallback: spec.fallback, data: rawBytes, text: rawText, size: size}
		totalSize += size
		count++
	}
	if count == 0 {
		return false
	}
	if totalSize > inlinePayloadMaxBytes && h.svgStreams != nil {
		remaining := totalSize
		for i := 0; i < count; i++ {
			if fields[i].size > inlinePayloadMaxBytes {
				fields[i].streamed = true
				remaining -= fields[i].size
			}
		}
		for remaining > inlinePayloadMaxBytes {
			largest := -1
			for i := 0; i < count; i++ {
				if fields[i].streamed || fields[i].size <= 2 {
					continue
				}
				if largest < 0 || fields[i].size > fields[largest].size {
					largest = i
				}
			}
			if largest < 0 {
				break
			}
			fields[largest].streamed = true
			remaining -= fields[largest].size
		}
	}
	streamedAny := false
	for i := 0; i < count; i++ {
		field := &fields[i]
		if !field.streamed {
			if len(field.data) > 0 {
				out[field.key] = json.RawMessage(field.data)
			} else {
				out[field.key] = json.RawMessage(field.text)
			}
			continue
		}
		var payloadURL string
		var expired bool
		if h.docResources != nil {
			payloadURL, expired = h.svgStreams.putPayloadForDoc(engineID, docToken, field.data, field.text)
		} else {
			payloadURL, expired = h.svgStreams.putStream(engineID, "", false, field.data, field.text, "/__native/payload/", "application/json; charset=utf-8", true)
		}
		if payloadURL != "" {
			out[field.urlKey] = payloadURL
			streamedAny = true
		} else if expired {
			out[field.key] = json.RawMessage(field.fallback)
		} else if len(field.data) > 0 {
			out[field.key] = json.RawMessage(field.data)
		} else {
			out[field.key] = json.RawMessage(field.text)
		}
	}
	return streamedAny
}

// encodeRenderPage 对页面渲染结果执行零拷贝编码，图片与字体直连只读内存池，大SVG与大JSON载荷转为一次性自动释放流
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, result 原生渲染结果
// 返回: any 零拷贝编码后的渲染响应, bool 是否包含需要托管释放的临时流或文件句柄
func (h *host) encodeRenderPage(ctx context.Context, engineID, docToken string, result map[string]any) (any, bool) {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return h.encode(ctx, result)
	}
	out := make(map[string]any, len(data)+4)
	hasNative := h.encodePayloadFields(engineID, docToken, data, out)
	hasManaged := hasNative
	imagesFallback := false
	for key, item := range data {
		switch key {
		case "text", "annotations", "objects":
			continue
		case "images":
			val, itemNative := h.encodeRenderImagesTracked(ctx, engineID, docToken, item)
			out[key] = val
			if itemNative {
				hasNative = true
				hasManaged = true
				imagesFallback = true
			}
		case "fonts":
			val, itemNative := h.encodeRenderFontsTracked(ctx, engineID, docToken, item)
			out[key] = val
			if itemNative {
				hasNative = true
				hasManaged = true
			}
		case "svg":
			switch svgVal := item.(type) {
			case []byte:
				if len(svgVal) > inlineSVGMaxBytes && h.svgStreams != nil {
					var svgURL string
					var expired bool
					if h.docResources != nil {
						svgURL, expired = h.svgStreams.putStream(engineID, docToken, true, svgVal, "", "/__native/svg/", "image/svg+xml; charset=utf-8", false)
					} else {
						svgURL, expired = h.svgStreams.putStream(engineID, "", false, svgVal, "", "/__native/svg/", "image/svg+xml; charset=utf-8", false)
					}
					if svgURL != "" {
						out["svgUrl"] = svgURL
						out["svgBytes"] = len(svgVal)
						hasManaged = true
					} else if expired {
						out[key] = ""
					} else {
						out[key] = string(svgVal)
					}
				} else {
					out[key] = string(svgVal)
				}
			case string:
				if len(svgVal) > inlineSVGMaxBytes && h.svgStreams != nil {
					var svgURL string
					var expired bool
					if h.docResources != nil {
						svgURL, expired = h.svgStreams.putSVGForDoc(engineID, docToken, svgVal)
					} else {
						svgURL, expired = h.svgStreams.putStream(engineID, "", false, nil, svgVal, "/__native/svg/", "image/svg+xml; charset=utf-8", false)
					}
					if svgURL != "" {
						out["svgUrl"] = svgURL
						out["svgBytes"] = len(svgVal)
						hasManaged = true
					} else if expired {
						out[key] = ""
					} else {
						out[key] = svgVal
					}
				} else {
					out[key] = svgVal
				}
			default:
				out[key] = item
			}
		case "index", "number", "id", "width", "height", "previewOnly", "hasOpenAction", "textDeferred", "objectsDeferred", "links", "trustedSvg":
			out[key] = item
		default:
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			out[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	if imagesFallback {
		out["trustedSvg"] = false
	}
	encoded := make(map[string]any, len(result)+1)
	for key, item := range result {
		if key == "data" {
			encoded[key] = out
		} else {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			encoded[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	encoded["hasNativeFile"] = hasNative
	return encoded, hasManaged
}

// encodePageText 对并发按需提取的页面文字与注解结果执行零拷贝与64KiB大载荷流式编码
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, result 原生页面文本结果
// 返回: any 编码后的页面文本响应, bool 是否包含需要托管释放的临时流或文件句柄
func (h *host) encodePageText(ctx context.Context, engineID, docToken string, result map[string]any) (any, bool) {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return h.encode(ctx, result)
	}
	out := make(map[string]any, len(data)+2)
	hasNative := h.encodePayloadFields(engineID, docToken, data, out)
	hasManaged := hasNative
	for key, item := range data {
		switch key {
		case "text", "annotations", "objects":
			continue
		case "index":
			out[key] = item
		default:
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			out[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	encoded := make(map[string]any, len(result)+1)
	for key, item := range result {
		if key == "data" {
			encoded[key] = out
		} else {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			encoded[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	encoded["hasNativeFile"] = hasNative
	return encoded, hasManaged
}

// encodePrintSideAt 按指定纸面索引对打印纸面SVG结果执行零拷贝编码，支持超限淘汰后按需实时重建
// 入参: ctx 页面上下文, engineID 会话标识, printToken 打印流代数令牌, sideIdx 零基纸面索引, result 原生打印纸面结果
// 返回: any 零拷贝编码后的纸面响应, bool 是否包含需要托管释放的临时流或文件句柄
func (h *host) encodePrintSideAt(ctx context.Context, engineID string, printToken uint64, sideIdx int, result map[string]any) (any, bool) {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return h.encode(ctx, result)
	}
	out := make(map[string]any, len(data)+2)
	hasNative := false
	hasManaged := false
	for key, item := range data {
		if key == "svg" {
			switch svgVal := item.(type) {
			case []byte:
				if len(svgVal) > inlineSVGMaxBytes && h.svgStreams != nil {
					if svgURL := h.svgStreams.putPrintSide(engineID, printToken, sideIdx, svgVal); svgURL != "" {
						out["svgUrl"] = svgURL
						out["svgBytes"] = len(svgVal)
						hasManaged = true
						continue
					}
				}
				out[key] = string(svgVal)
			case string:
				if len(svgVal) > inlineSVGMaxBytes && h.svgStreams != nil {
					if svgURL := h.svgStreams.putPrintSideText(engineID, printToken, sideIdx, svgVal); svgURL != "" {
						out["svgUrl"] = svgURL
						out["svgBytes"] = len(svgVal)
						hasManaged = true
						continue
					}
				}
				out[key] = svgVal
			default:
				out[key] = item
			}
			continue
		}
		val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
		out[key] = val
		if itemNative {
			hasNative = true
		}
		if itemManaged {
			hasManaged = true
		}
	}
	encoded := make(map[string]any, len(result)+1)
	for key, item := range result {
		if key == "data" {
			encoded[key] = out
		} else {
			val, _, itemNative, itemManaged := h.encodeValueTracked(ctx, item)
			encoded[key] = val
			if itemNative {
				hasNative = true
			}
			if itemManaged {
				hasManaged = true
			}
		}
	}
	encoded["hasNativeFile"] = hasNative
	return encoded, hasManaged
}

// encodeRenderImagesTracked 将图片字节批量登记到只读文档内存池并报告是否回退写入了临时文件句柄
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, value 图片列表
// 返回: any 零拷贝图片描述列表, bool 是否写入了nativeFile回退句柄
func (h *host) encodeRenderImagesTracked(ctx context.Context, engineID, docToken string, value any) (any, bool) {
	items, ok := value.([]any)
	if !ok {
		return value, false
	}
	var batchResults []docResourceLookupResult
	batchExpired := false
	if h.docResources != nil && len(items) > 0 {
		batchItems := make([]docResourcePutItem, len(items))
		for i, item := range items {
			if imageMap, ok := item.(map[string]any); ok {
				name, _ := imageMap["name"].(string)
				mimeType, _ := imageMap["mime"].(string)
				raw, _ := imageMap["bytes"].([]byte)
				batchItems[i] = docResourcePutItem{name: name, mimeType: mimeType, data: raw}
			}
		}
		batchResults, batchExpired = h.docResources.syncBatch(engineID, docToken, batchItems)
	}
	out := make([]any, len(items))
	hasNative := false
	for i, item := range items {
		imageMap, ok := item.(map[string]any)
		if !ok {
			out[i] = item
			continue
		}
		name, _ := imageMap["name"].(string)
		mimeType, _ := imageMap["mime"].(string)
		entry := map[string]any{"name": name, "mime": mimeType}
		if raw, ok := imageMap["bytes"].([]byte); ok && len(raw) > 0 {
			if len(batchResults) > i {
				if batchResults[i].hit {
					entry["url"] = batchResults[i].url
					entry["size"] = batchResults[i].size
					out[i] = entry
					continue
				}
				if batchExpired {
					out[i] = entry
					continue
				}
			}
			entry["bytes"] = h.files.bytes(ctx, raw)
			hasNative = true
		} else if len(batchResults) > i && batchResults[i].hit {
			entry["url"] = batchResults[i].url
			entry["size"] = batchResults[i].size
		}
		out[i] = entry
	}
	return out, hasNative
}

// encodeRenderFontsTracked 将字体字节批量登记到只读文档内存池并报告是否回退写入了临时文件句柄
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, value 字体列表
// 返回: any 零拷贝字体描述列表, bool 是否写入了nativeFile回退句柄
func (h *host) encodeRenderFontsTracked(ctx context.Context, engineID, docToken string, value any) (any, bool) {
	items, ok := value.([]any)
	if !ok {
		return value, false
	}
	var batchResults []docResourceLookupResult
	batchExpired := false
	if h.docResources != nil && len(items) > 0 {
		batchItems := make([]docResourcePutItem, len(items))
		for i, item := range items {
			if fontMap, ok := item.(map[string]any); ok {
				name, _ := fontMap["name"].(string)
				raw, _ := fontMap["data"].([]byte)
				if len(raw) == 0 {
					raw, _ = fontMap["bytes"].([]byte)
				}
				mimeType := ""
				if len(raw) > 0 {
					mimeType = fontMIME(raw)
				}
				batchItems[i] = docResourcePutItem{name: name, mimeType: mimeType, data: raw}
			}
		}
		batchResults, batchExpired = h.docResources.syncBatch(engineID, docToken, batchItems)
	}
	out := make([]any, len(items))
	hasNative := false
	for i, item := range items {
		fontMap, ok := item.(map[string]any)
		if !ok {
			out[i] = item
			continue
		}
		entry := make(map[string]any, len(fontMap)+2)
		for k, v := range fontMap {
			if k == "data" || k == "bytes" {
				continue
			}
			entry[k] = v
		}
		raw, _ := fontMap["data"].([]byte)
		if len(raw) == 0 {
			raw, _ = fontMap["bytes"].([]byte)
		}
		if len(raw) > 0 {
			if len(batchResults) > i {
				if batchResults[i].hit {
					entry["url"] = batchResults[i].url
					entry["size"] = batchResults[i].size
					out[i] = entry
					continue
				}
				if batchExpired {
					out[i] = entry
					continue
				}
			}
			entry["data"] = h.files.bytes(ctx, raw)
			hasNative = true
		} else if len(batchResults) > i && batchResults[i].hit {
			entry["url"] = batchResults[i].url
			entry["size"] = batchResults[i].size
		}
		out[i] = entry
	}
	return out, hasNative
}

// encodeSVGFontData 将按需请求的字体字节登记到只读文档内存池并返回直读地址
// 入参: ctx 页面上下文, engineID 会话标识, docToken 文档资源令牌, args 请求参数, result 原生响应
// 返回: any 编码后的字体响应, bool 是否包含需要托管释放的临时文件句柄
func (h *host) encodeSVGFontData(ctx context.Context, engineID, docToken string, args []any, result map[string]any) (any, bool) {
	data, ok := result["data"].(map[string]any)
	if !ok || h.docResources == nil || len(args) == 0 {
		return h.encode(ctx, result)
	}
	fontName, _ := args[0].(string)
	raw, _ := data["bytes"].([]byte)
	if fontName == "" || len(raw) == 0 {
		return h.encode(ctx, result)
	}
	resURL, expired := h.docResources.put(engineID, docToken, fontName, fontMIME(raw), raw)
	if expired {
		return map[string]any{"ok": true, "hasNativeFile": false, "data": map[string]any{}}, false
	}
	if resURL == "" {
		return map[string]any{"ok": true, "hasNativeFile": true, "data": map[string]any{"bytes": h.files.bytes(ctx, raw)}}, true
	}
	return map[string]any{"ok": true, "hasNativeFile": false, "data": map[string]any{"url": resURL, "size": len(raw)}}, false
}

// encode 将二进制输出登记为页面资源并在顶层响应映射附加hasNativeFile短路标记，同时返回是否含托管临时资源
// 入参: ctx 页面上下文, value 原生调用结果
// 返回: any 包含资源描述的调用结果, bool 是否包含需要托管释放的临时流或文件句柄
func (h *host) encode(ctx context.Context, value any) (any, bool) {
	encoded, _, hasNative, hasManaged := h.encodeValueTracked(ctx, value)
	top, ok := encoded.(map[string]any)
	if !ok {
		return encoded, hasManaged
	}
	out := make(map[string]any, len(top)+1)
	for key, item := range top {
		out[key] = item
	}
	out["hasNativeFile"] = hasNative
	return out, hasManaged
}

// encodeValueTracked 以写时复制方式递归登记二进制句柄，同时精确跟踪nativeFile解码需求与临时资源托管需求
// 入参: ctx 页面上下文, value 任意结果节点
// 返回: any 编码后的结果节点, bool 是否发生字节替换, bool 是否需前端解码nativeFile/payload, bool 是否需宿主Discard托管清理
func (h *host) encodeValueTracked(ctx context.Context, value any) (any, bool, bool, bool) {
	switch v := value.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.RawMessage, json.Number, webui.PureJSON:
		return value, false, false, false
	case []byte:
		return h.files.bytes(ctx, v), true, true, true
	case map[string]any:
		hasNative := v["nativeFile"] != nil || v["payloadUrl"] != nil || v[nativePayloadURLKey] != nil || v["textUrl"] != nil || v["annotationsUrl"] != nil || v["objectsUrl"] != nil
		hasManaged := hasNative || v["svgUrl"] != nil
		changed := false
		var out map[string]any
		for key, item := range v {
			switch item.(type) {
			case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.RawMessage, json.Number, webui.PureJSON:
				if out != nil {
					out[key] = item
				}
				continue
			}
			child, childChanged, childNative, childManaged := h.encodeValueTracked(ctx, item)
			if childNative {
				hasNative = true
			}
			if childManaged {
				hasManaged = true
			}
			if childChanged {
				changed = true
				if out == nil {
					out = make(map[string]any, len(v))
					for copyKey, copyVal := range v {
						out[copyKey] = copyVal
					}
				}
			}
			if out != nil {
				out[key] = child
			}
		}
		if out != nil {
			return out, changed, hasNative, hasManaged
		}
		return v, changed, hasNative, hasManaged
	case []any:
		hasNative := false
		hasManaged := false
		changed := false
		var out []any
		for i, item := range v {
			switch item.(type) {
			case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.RawMessage, json.Number, webui.PureJSON:
				if out != nil {
					out[i] = item
				}
				continue
			}
			child, childChanged, childNative, childManaged := h.encodeValueTracked(ctx, item)
			if childNative {
				hasNative = true
			}
			if childManaged {
				hasManaged = true
			}
			if childChanged {
				changed = true
				if out == nil {
					out = make([]any, len(v))
					copy(out, v)
				}
			}
			if out != nil {
				out[i] = child
			}
		}
		if out != nil {
			return out, changed, hasNative, hasManaged
		}
		return v, changed, hasNative, hasManaged
	default:
		return value, false, false, false
	}
}

// maybeStreamRawPayload 当已序列化的JSON字节超过内联阈值时分流至一次性/__native/payload/内存流，避免重复编码
// 入参: engineID 会话标识, docToken 当前文档资源令牌, raw 已序列化的JSON字节
// 返回: any 替换后的载荷描述符或已序列化RawMessage, bool 是否已分流至一次性载荷流
func (h *host) maybeStreamRawPayload(engineID, docToken string, raw []byte) (any, bool) {
	if h.svgStreams == nil || len(raw) <= inlinePayloadMaxBytes {
		return json.RawMessage(raw), false
	}
	var payloadURL string
	if h.docResources != nil && docToken != "" {
		payloadURL, _ = h.svgStreams.putPayloadForDoc(engineID, docToken, raw, "")
	} else {
		payloadURL, _ = h.svgStreams.putStream(engineID, "", false, raw, "", "/__native/payload/", "application/json; charset=utf-8", true)
	}
	if payloadURL == "" {
		return json.RawMessage(raw), false
	}
	return map[string]any{nativePayloadURLKey: payloadURL}, true
}

// maybeStreamPayload 当任意调用JSON序列化结果超过64KiB阈值时统一分流至一次性/__native/payload/内存流，未超阈值直接返回已序列化RawMessage
// 入参: engineID 会话标识, docToken 当前文档资源令牌, encoded 已编码调用结果
// 返回: any 替换后的载荷描述符或已序列化RawMessage, bool 是否已分流至一次性载荷流
func (h *host) maybeStreamPayload(engineID, docToken string, encoded any) (any, bool) {
	if h.svgStreams == nil || encoded == nil || !mayExceedInlinePayload(encoded, inlinePayloadMaxBytes) {
		return encoded, false
	}
	raw, err := marshalNoEscape(encoded)
	if err != nil {
		return encoded, false
	}
	return h.maybeStreamRawPayload(engineID, docToken, raw)
}

// discard 释放页面未接收的临时结果、大SVG流及JSON大载荷流
// 入参: value 包含资源描述的调用结果
func (h *host) discard(value any) {
	switch v := value.(type) {
	case map[string]any:
		if h.svgStreams != nil {
			for _, key := range []string{"svgUrl", "payloadUrl", nativePayloadURLKey, "textUrl", "annotationsUrl", "objectsUrl"} {
				if streamURL, ok := v[key].(string); ok && streamURL != "" {
					h.svgStreams.deleteByURL(streamURL)
				}
			}
		}
		if id, ok := v["nativeFile"].(string); ok && v["temporary"] == true {
			h.files.release(id)
			return
		}
		for _, item := range v {
			h.discard(item)
		}
	case []any:
		for _, item := range v {
			h.discard(item)
		}
	}
}

// openWriter 将授权目标转换为原生事务写入器
// 入参: ctx 调用上下文, value 目标句柄, name 输出文件名
// 返回: io.WriteCloser 事务写入器, error 创建错误
func (h *host) openWriter(ctx context.Context, value any, name string) (io.WriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := handleID(value)
	h.files.mu.Lock()
	entry := h.files.entries[id]
	directory := entry != nil && entry.directory
	h.files.mu.Unlock()
	type createdChild struct {
		id      string
		created bool
	}
	var rollback []createdChild
	succeeded := false
	defer func() {
		if !succeeded {
			for i := len(rollback) - 1; i >= 0; i-- {
				h.files.discardChild(rollback[i].id, rollback[i].created)
			}
		}
	}()
	if directory {
		parts := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
		for i, part := range parts {
			child, registered, created, err := h.files.child(id, part, i < len(parts)-1, true)
			if err != nil {
				return nil, err
			}
			id = child["nativeHandle"].(string)
			if registered {
				rollback = append(rollback, createdChild{id: id, created: created})
			}
		}
		h.files.mu.Lock()
		owned := h.files.entries[id] != nil && h.files.entries[id].owned
		h.files.mu.Unlock()
		if !owned {
			return nil, fmt.Errorf("输出文件已存在")
		}
	}
	writer, err := h.files.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	succeeded = true
	return &committedFileWriter{fileWriter: writer}, nil
}

// reserveOutput 为一次转换预留独立输出文件或目录
// 入参: ctx 调用上下文, request 输出请求
// 返回: webui.NativeOutputTarget 预留目标, error 创建错误
func (h *host) reserveOutput(ctx context.Context, request webui.NativeOutputRequest) (webui.NativeOutputTarget, error) {
	if err := ctx.Err(); err != nil {
		return webui.NativeOutputTarget{}, err
	}
	id := handleID(request.Destination)
	base, name, err := h.files.reserve(id, request.Base, request.Extension, request.Paged)
	return webui.NativeOutputTarget{Destination: request.Destination, Base: base, Name: name}, err
}

// cleanupOutput 回滚本次转换创建的输出入口
// 入参: ctx 调用上下文, target 预留目标
// 返回: error 清理错误
func (h *host) cleanupOutput(ctx context.Context, target webui.NativeOutputTarget) error {
	return h.files.remove(handleID(target.Destination), target.Name, true)
}

// startReadFonts 异步启动系统字体后台预热扫描，多次调用仅触发一次
func (h *host) startReadFonts() {
	h.fontInitOnce.Do(func() {
		if h.fontReady != nil {
			return
		}
		h.fontReady = make(chan struct{})
		bgCtx := h.fontCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		go func() {
			var persist func()
			func() {
				defer close(h.fontReady)
				persist = h.readFonts(bgCtx)
			}()
			if persist != nil && bgCtx.Err() == nil {
				persist()
			}
		}()
	})
}

// waitFonts 等待系统字体索引就绪并响应调用方上下文取消
// 入参: ctx 调用上下文
// 返回: error 取消错误
func (h *host) waitFonts(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.startReadFonts()
	select {
	case <-h.fontReady:
		if err := ctx.Err(); err != nil {
			return err
		}
		if h.fontCtx != nil {
			if err := h.fontCtx.Err(); err != nil {
				return err
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// readFonts 扫描当前系统字体文件并借助标准缓存目录持久化元数据索引构建按需读取目录
// 入参: ctx 宿主生命周期上下文
// 返回: func() 可选的异步缓存落盘回调
func (h *host) readFonts(ctx context.Context) func() {
	cachePath := h.fontIndexPath
	if cachePath == "" {
		cachePath = defaultFontIndexCachePath()
	}
	return h.readFontsFromWithCache(ctx, basefont.SystemFiles(), cachePath)
}

// readFontsFromWithCache 借助持久化字体元数据缓存仅重解析新增或变更文件并按输入顺序稳定汇总目录
// 入参: ctx 宿主生命周期上下文, files 待扫描字体路径列表, cachePath 持久化缓存文件路径，空串禁用磁盘读写
// 返回: func() 缓存需要更新时返回的落盘函数
func (h *host) readFontsFromWithCache(ctx context.Context, files []string, cachePath string) func() {
	if ctx == nil {
		ctx = context.Background()
	}
	platform, language := basefont.SystemNameLanguage()
	var cachedEntries map[string]fontIndexEntry
	cacheLoaded := false
	if cachePath != "" {
		if loaded, ok := loadFontIndexCache(cachePath, platform, language); ok {
			cachedEntries = loaded
			cacheLoaded = true
		}
	}
	type scannedFont struct {
		path    string
		key     string
		size    int64
		modTime int64
		faces   []basefont.Face
		ok      bool
	}
	scanned := make([]scannedFont, len(files))
	var dirty atomic.Bool
	if !cacheLoaded {
		dirty.Store(true)
	}
	workers := min(len(files), max(2, runtime.GOMAXPROCS(0)))
	if workers > 0 {
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					idx := int(next.Add(1) - 1)
					if idx >= len(files) {
						return
					}
					name := files[idx]
					info, err := os.Stat(name)
					if err != nil || !info.Mode().IsRegular() {
						continue
					}
					size := info.Size()
					modTime := info.ModTime().UnixMilli()
					key := normalizePath(name)
					if entry, hit := cachedEntries[key]; hit && entry.Size == size && entry.ModTime == modTime && len(entry.Faces) > 0 {
						scanned[idx] = scannedFont{path: name, key: key, size: size, modTime: modTime, faces: entry.Faces, ok: true}
						continue
					}
					f, err := os.Open(name)
					if err != nil {
						continue
					}
					finfo, err := f.Stat()
					if err != nil || !finfo.Mode().IsRegular() {
						_ = f.Close()
						continue
					}
					size = finfo.Size()
					modTime = finfo.ModTime().UnixMilli()
					faces, err := basefont.ReadLocalizedFacesAt(f, size, platform, language)
					_ = f.Close()
					if err != nil {
						continue
					}
					dirty.Store(true)
					scanned[idx] = scannedFont{path: name, key: key, size: size, modTime: modTime, faces: faces, ok: true}
				}
			}()
		}
		wg.Wait()
	}
	fonts := make([]map[string]any, 0, len(scanned))
	fontEntries := make([]nativeFontEntry, 0, len(scanned))
	fontFiles := make(map[string]string, len(scanned)*2)
	priorities := make(map[string]int, len(scanned)*2)
	var nextEntries map[string]fontIndexEntry
	if cachePath != "" {
		nextEntries = make(map[string]fontIndexEntry, len(scanned))
	}
	validItems := make([]scannedFont, 0, len(scanned))
	batchInputs := make([]fontFileInput, 0, len(scanned))
	for _, item := range scanned {
		if ctx.Err() != nil {
			return nil
		}
		if !item.ok {
			continue
		}
		if nextEntries != nil && len(item.faces) > 0 {
			nextEntries[item.key] = fontIndexEntry{Size: item.size, ModTime: item.modTime, Faces: item.faces}
		}
		validItems = append(validItems, item)
		batchInputs = append(batchInputs, fontFileInput{path: item.path, size: item.size, modTime: item.modTime})
	}
	fileDescs, batchErr := h.files.addFontsBatch(batchInputs)
	if batchErr == nil {
		for idx, item := range validItems {
			if ctx.Err() != nil {
				return nil
			}
			file := fileDescs[idx]
			for _, face := range item.faces {
				fonts = append(fonts, map[string]any{"index": face.Index, "postscriptName": face.PostScriptName, "fullName": face.FullName, "family": face.Family, "style": face.Style, "names": face.Names, "menuFamily": face.MenuFamily, "menuStyle": face.MenuStyle, "familyKey": face.FamilyKey, "bold": face.Bold, "italic": face.Italic, "file": file})
				fontEntries = append(fontEntries, nativeFontEntry{face: face, path: item.path})
				priority := 1
				if !face.Bold && !face.Italic {
					priority = 3
				} else if !face.Bold {
					priority = 2
				}
				for _, alias := range append([]string{face.FullName, face.Family, face.PostScriptName, strings.TrimSpace(face.Family + " " + face.Style)}, face.Names...) {
					if alias == "" {
						continue
					}
					key := alias + ".ttf"
					if priority > priorities[key] {
						fontFiles[key] = item.path + "\x00" + strconv.Itoa(face.Index)
						priorities[key] = priority
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	primaryNames, aliasKeys, aliasMap := buildNativeFontAliases(fontEntries, nil)
	h.fontCatalogMu.Lock()
	h.fonts = fonts
	h.fontsJSON = nil
	h.fontEntries = fontEntries
	h.fontFiles = fontFiles
	h.fontPrimaryNames = primaryNames
	h.fontAliasKeys = aliasKeys
	h.fontAliasMap = aliasMap
	h.fontAliasCache = nil
	h.fontCatalogMu.Unlock()
	if cachePath != "" && (dirty.Load() || len(nextEntries) != len(cachedEntries)) {
		snapshot := fontIndexCache{
			Version:  fontIndexCacheVersion,
			Platform: platform,
			Language: language,
			Entries:  nextEntries,
		}
		return func() {
			saveFontIndexCache(cachePath, snapshot)
		}
	}
	return nil
}

// getFontsJSON 按需惰性序列化并缓存系统字体全量目录JSON，已预填或已缓存时直接复用
// 返回: []byte 序列化后的字体目录JSON字节, error 序列化错误
func (h *host) getFontsJSON() ([]byte, error) {
	h.fontCatalogMu.Lock()
	if len(h.fontsJSON) > 0 {
		cached := h.fontsJSON
		h.fontCatalogMu.Unlock()
		return cached, nil
	}
	fonts := h.fonts
	h.fontCatalogMu.Unlock()
	encoded, err := marshalNoEscape(fonts)
	if err != nil {
		return nil, err
	}
	h.fontCatalogMu.Lock()
	if len(h.fontsJSON) == 0 {
		h.fontsJSON = encoded
	}
	result := h.fontsJSON
	h.fontCatalogMu.Unlock()
	return result, nil
}

// fontsLoaded 非阻塞检查宿主系统字体索引是否已就绪且存在可用字体
// 返回: bool 字体索引是否已加载完毕
func (h *host) fontsLoaded() bool {
	if h.fontReady == nil {
		return false
	}
	select {
	case <-h.fontReady:
		h.fontCatalogMu.Lock()
		ready := len(h.fonts) > 0
		h.fontCatalogMu.Unlock()
		return ready
	default:
		return false
	}
}

// nativeFontAliases 返回按禁用集合过滤后的系统字体别名索引，命中最近一次禁用集合缓存时零重算
// 入参: disabled 禁用字体主名称集合
// 返回: []string 主名称切片, []string 别名键列表, map[string]int 别名到字体索引映射
func (h *host) nativeFontAliases(disabled map[string]bool) ([]string, []string, map[string]int) {
	h.fontCatalogMu.Lock()
	entries := h.fontEntries
	primaryNames := h.fontPrimaryNames
	aliasKeys := h.fontAliasKeys
	aliasMap := h.fontAliasMap
	cached := h.fontAliasCache
	h.fontCatalogMu.Unlock()
	if len(disabled) == 0 && len(primaryNames) == len(entries) {
		return primaryNames, aliasKeys, aliasMap
	}
	cacheKey := disabledFontSetKey(disabled)
	if cached != nil && cached.key == cacheKey && cached.count == len(entries) {
		return cached.primaryNames, cached.aliasKeys, cached.aliasMap
	}
	primaryNames, aliasKeys, aliasMap = buildNativeFontAliases(entries, disabled)
	h.fontCatalogMu.Lock()
	if len(h.fontEntries) == len(entries) {
		h.fontAliasCache = &nativeFontAliasView{
			key:          cacheKey,
			count:        len(entries),
			primaryNames: primaryNames,
			aliasKeys:    aliasKeys,
			aliasMap:     aliasMap,
		}
	}
	h.fontCatalogMu.Unlock()
	return primaryNames, aliasKeys, aliasMap
}

// attachOpenMatchedFonts 在ofdgoOpen成功返回且文档存在非内嵌字体、宿主字体索引已就绪时直接于Go侧应用匹配系统字体并内联返回applied标记
// 入参: ctx 调用上下文, engineID 原生会话标识, engine 原生引擎会话, openValues ofdgoOpen原始入参, result ofdgoOpen响应映射
func (h *host) attachOpenMatchedFonts(ctx context.Context, engineID string, engine *webui.NativeEngine, openValues []any, result map[string]any) {
	if result == nil || engine == nil || !h.fontsLoaded() {
		return
	}
	rawData := result["data"]
	pj, isPure := rawData.(webui.PureJSON)
	inner := rawData
	if isPure {
		inner = pj.Value
	}
	if !webui.DocumentInfoHasNonEmbeddedFonts(inner) {
		return
	}
	matched, err := h.matchNativeLocalFonts(ctx, engine, nil)
	if err != nil || matched == nil {
		return
	}
	if matchedFonts, ok := matched["fonts"].([]map[string]any); ok && len(matchedFonts) > 0 {
		merged := make([]any, 0, len(matchedFonts))
		seen := make(map[string]struct{}, len(matchedFonts))
		if len(openValues) > 1 {
			if existing, ok := openValues[1].([]any); ok {
				for _, item := range existing {
					merged = append(merged, item)
					if m, ok := item.(map[string]any); ok {
						if n, ok := m["name"].(string); ok && n != "" {
							seen[strings.ToLower(strings.TrimSpace(n))] = struct{}{}
						}
					}
				}
			}
		}
		added := 0
		for _, item := range matchedFonts {
			name, _ := item["name"].(string)
			fileDesc := item["file"]
			if name == "" || fileDesc == nil {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(name))
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, map[string]any{"name": name, "data": fileDesc})
			added++
		}
		if added == 0 {
			matched["applied"] = true
		} else {
			renderAnnotations := true
			if len(openValues) > 2 {
				if v, ok := openValues[2].(bool); ok {
					renderAnnotations = v
				}
			}
			cfgArgs := []any{merged, renderAnnotations}
			var finishCfg func(bool)
			if engineID != "" && h.files != nil {
				finishCfg = h.files.beginHolderCall(engineID, "ofdgoConfigure", cfgArgs)
				defer finishCfg(false)
			}
			cfgRes := engine.CallDirect(ctx, "ofdgoConfigure", cfgArgs, nil)
			if cfgRes != nil && cfgRes["ok"] == true {
				if finishCfg != nil {
					finishCfg(true)
				}
				matched["applied"] = true
				if cfgData, exists := cfgRes["data"]; exists && cfgData != nil {
					if cfgPure, ok := cfgData.(webui.PureJSON); ok {
						inner = cfgPure.Value
						isPure = true
					} else {
						inner = cfgData
						isPure = false
					}
				}
			}
		}
	}
	updated := webui.AttachMatchedNativeFonts(inner, matched)
	if isPure {
		result["data"] = webui.PureJSON{Value: updated}
	} else {
		result["data"] = updated
	}
}

// matchNativeLocalFontsByEngine 按会话标识在原生宿主内完成系统字体与当前文档缺失字体的闭环匹配
// 入参: ctx 调用上下文, engineID 会话标识, disabledArg 可选禁用字体主名称列表
// 返回: map[string]any 匹配到的少量字体元数据与可用总数, error 匹配错误
func (h *host) matchNativeLocalFontsByEngine(ctx context.Context, engineID string, disabledArg any) (map[string]any, error) {
	if engineID == "" {
		return nil, fmt.Errorf("缺少会话标识")
	}
	h.mu.Lock()
	engine := h.engines[engineID]
	gate := h.engineGateLocked(engineID)
	h.mu.Unlock()
	if engine == nil {
		return nil, fmt.Errorf("会话已关闭")
	}
	if err := gate.rlock(ctx); err != nil {
		return nil, err
	}
	defer gate.runlock()
	return h.matchNativeLocalFonts(ctx, engine, disabledArg)
}

// matchNativeLocalFonts 使用宿主已扫描的系统字体别名表在Go内闭环匹配当前文档所需字体，仅返回命中子集
// 入参: ctx 调用上下文, engine 原生引擎会话, disabledArg 可选禁用字体主名称列表
// 返回: map[string]any 包含availableCount和命中fonts子集的映射, error 匹配或取消错误
func (h *host) matchNativeLocalFonts(ctx context.Context, engine *webui.NativeEngine, disabledArg any) (map[string]any, error) {
	if err := h.waitFonts(ctx); err != nil {
		return nil, err
	}
	availableCount := len(h.fonts)
	if availableCount == 0 {
		return map[string]any{"availableCount": 0, "fonts": []map[string]any{}}, nil
	}
	disabled := parseDisabledFontSet(disabledArg)
	primaryNames, aliasKeys, aliasMap := h.nativeFontAliases(disabled)
	if len(aliasKeys) == 0 {
		return map[string]any{"availableCount": availableCount, "fonts": []map[string]any{}}, nil
	}
	res := engine.CallDirect(ctx, "ofdgoMatchFontFiles", []any{aliasKeys}, nil)
	if res == nil || res["ok"] != true {
		if errText, ok := res["error"].(string); ok && errText != "" {
			return nil, fmt.Errorf("%s", errText)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("匹配系统字体失败")
	}
	rawData := res["data"]
	if pj, ok := rawData.(webui.PureJSON); ok {
		rawData = pj.Value
	}
	var matchedAliases []string
	switch raw := rawData.(type) {
	case []string:
		matchedAliases = raw
	case []any:
		matchedAliases = make([]string, 0, len(raw))
		for _, item := range raw {
			if name, ok := item.(string); ok && name != "" {
				matchedAliases = append(matchedAliases, name)
			}
		}
	}
	matched := make([]map[string]any, 0, len(matchedAliases))
	seen := make(map[int]int, len(matchedAliases))
	for _, alias := range matchedAliases {
		fontIdx, ok := aliasMap[alias]
		if !ok || fontIdx < 0 || fontIdx >= len(h.fonts) {
			continue
		}
		if pos, exists := seen[fontIdx]; exists {
			prevNames, _ := matched[pos]["matchedNames"].([]string)
			matched[pos]["matchedNames"] = append(prevNames, alias)
			continue
		}
		src := h.fonts[fontIdx]
		item := make(map[string]any, len(src)+2)
		for k, v := range src {
			item[k] = v
		}
		item["name"] = primaryNames[fontIdx]
		item["matchedNames"] = []string{alias}
		seen[fontIdx] = len(matched)
		matched = append(matched, item)
	}
	updatedSeen := make(map[string]struct{}, len(matched)*2)
	updatedFonts := make([]string, 0, len(matched)*2)
	addUpdatedFont := func(raw any) {
		name, ok := raw.(string)
		if !ok {
			return
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, exists := updatedSeen[name]; exists {
			return
		}
		updatedSeen[name] = struct{}{}
		updatedFonts = append(updatedFonts, name)
	}
	for _, item := range matched {
		addUpdatedFont(item["family"])
		addUpdatedFont(item["menuFamily"])
		addUpdatedFont(item["fullName"])
	}
	sort.Strings(updatedFonts)
	return map[string]any{"availableCount": availableCount, "fonts": matched, "updatedFonts": updatedFonts}, nil
}

// readFontFile 读取单个系统字体文件字节
// 入参: path 字体文件路径
// 返回: []byte 字体文件数据, error 读取错误
func (h *host) readFontFile(path string) ([]byte, error) {
	if h.fontReader != nil {
		return h.fontReader(path)
	}
	return os.ReadFile(path)
}

// selectDefaultFont 在原生宿主侧按偏好顺序与按需表级字形覆盖检查选定默认编辑字体索引，避免整文件读盘与跨IPC传输
// 入参: ctx 调用上下文, families 偏好字体族别名组, text 需完整覆盖的样本文字
// 返回: int 命中字体在h.fonts中的零基索引，无可用时返回-1, error 取消或字体加载错误
func (h *host) selectDefaultFont(ctx context.Context, families [][]string, text string) (int, error) {
	if err := h.waitFonts(ctx); err != nil {
		return -1, err
	}
	entries := h.fontEntries
	if len(entries) == 0 || !utf8.ValidString(text) {
		return -1, nil
	}
	faces := make([]basefont.Face, len(entries))
	for i, entry := range entries {
		faces[i] = entry.face
	}
	order := basefont.PreferenceOrder(faces, families)
	fallback := -1
	var fileCache map[string][]byte
	for _, idx := range order {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		entry := entries[idx]
		cacheKey := entry.path + "\x00" + strconv.Itoa(entry.face.Index)
		if cached, hit := h.fontCache.get(cacheKey); hit && len(cached) > 0 {
			missing, err := (ofdgo.FontFile{Data: cached}).MissingGlyphs(0, text)
			if err == nil {
				if missing == "" {
					return idx, nil
				}
				if fallback < 0 || idx < fallback {
					fallback = idx
				}
			}
			continue
		}
		if h.fontReader == nil {
			sfnt, _, lazyErr := basefont.OpenSFNTFileLazy(ctx, entry.path, entry.face.Index)
			if lazyErr == nil {
				if sfntCoversText(sfnt, text) {
					return idx, nil
				}
				if fallback < 0 || idx < fallback {
					fallback = idx
				}
				continue
			}
			if errors.Is(lazyErr, context.Canceled) || errors.Is(lazyErr, context.DeadlineExceeded) {
				return -1, lazyErr
			}
		}
		if fileCache == nil {
			fileCache = make(map[string][]byte, 4)
		}
		raw, loaded := fileCache[entry.path]
		if !loaded {
			var err error
			raw, err = h.readFontFile(entry.path)
			if err != nil {
				fileCache[entry.path] = nil
				continue
			}
			fileCache[entry.path] = raw
		}
		if len(raw) == 0 {
			continue
		}
		if sfnt, parseErr := basefont.ParseSFNTAt(bytes.NewReader(raw), int64(len(raw)), entry.face.Index); parseErr == nil {
			if sfntCoversText(sfnt, text) {
				return idx, nil
			}
			if fallback < 0 || idx < fallback {
				fallback = idx
			}
			continue
		}
		missing, err := (ofdgo.FontFile{Data: raw}).MissingGlyphs(entry.face.Index, text)
		if err != nil {
			continue
		}
		if missing == "" {
			return idx, nil
		}
		if fallback < 0 || idx < fallback {
			fallback = idx
		}
	}
	return fallback, nil
}

// loadFont 按转换请求并发去重读取并缓存单个系统字体，支持单个等待者上下文取消提前返回
// 入参: ctx 调用上下文, name 字体别名对应的文件名
// 返回: []byte 字体数据, error 读取错误
func (h *host) loadFont(ctx context.Context, name string) ([]byte, error) {
	if err := h.waitFonts(ctx); err != nil {
		return nil, err
	}
	cacheKey := h.fontFiles[name]
	parts := strings.Split(cacheKey, "\x00")
	if len(parts) != 2 {
		return nil, fmt.Errorf("系统字体不可用")
	}
	if data, ok := h.fontCache.get(cacheKey); ok {
		return data, nil
	}
	h.fontFlightMu.Lock()
	if data, ok := h.fontCache.get(cacheKey); ok {
		h.fontFlightMu.Unlock()
		return data, nil
	}
	flight := h.fontFlights[cacheKey]
	if flight == nil {
		flight = &fontFlight{done: make(chan struct{})}
		if h.fontFlights == nil {
			h.fontFlights = make(map[string]*fontFlight)
		}
		h.fontFlights[cacheKey] = flight
		h.fontFlightMu.Unlock()
		go h.runFontFlight(cacheKey, parts[0], parts[1], flight)
	} else {
		h.fontFlightMu.Unlock()
	}
	select {
	case <-flight.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return flight.data, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runFontFlight 在后台执行单个字体的读盘、解包与缓存写入，供并发请求共享结果
// 入参: cacheKey 字体缓存键, path 字体文件路径, indexText 字面索引文本, flight 共享等待状态
func (h *host) runFontFlight(cacheKey, path, indexText string, flight *fontFlight) {
	var data []byte
	var err error
	defer func() {
		if failure := recover(); failure != nil {
			data = nil
			if failureErr, ok := failure.(error); ok {
				err = failureErr
			} else {
				err = fmt.Errorf("%v", failure)
			}
		}
		flight.data = data
		flight.err = err
		h.fontFlightMu.Lock()
		if err == nil && (h.fontCtx == nil || h.fontCtx.Err() == nil) {
			h.fontCache.put(cacheKey, data)
		}
		delete(h.fontFlights, cacheKey)
		h.fontFlightMu.Unlock()
		close(flight.done)
	}()
	index, _ := strconv.Atoi(indexText)
	if h.fontReader == nil {
		data, err = basefont.ExtractFaceFile(path, index)
		return
	}
	raw, readErr := h.readFontFile(path)
	if readErr != nil {
		err = readErr
		return
	}
	data, err = (ofdgo.FontFile{Data: raw}).Face(index)
}

// closeEngine 取消会话调用并释放文档及文件引用
// 入参: id 会话标识
// 返回: error 关闭错误
func (h *host) closeEngine(id string) error {
	var results []batchPendingResult
	h.mu.Lock()
	if closing := h.closingEngines[id]; closing != nil {
		h.mu.Unlock()
		<-closing.done
		return closing.err
	}
	engine := h.engines[id]
	if engine == nil {
		h.mu.Unlock()
		return nil
	}
	closing := &engineClose{done: make(chan struct{})}
	if h.closingEngines == nil {
		h.closingEngines = make(map[string]*engineClose)
	}
	h.closingEngines[id] = closing
	delete(h.engines, id)
	delete(h.engineGates, id)
	if stop := h.engineStops[id]; stop != nil {
		stop()
		delete(h.engineStops, id)
	}
	for key, cancel := range h.cancels {
		if strings.HasPrefix(key, id+"/") {
			cancel()
		}
	}
	h.clearEarlyCancelsLocked(id + "/")
	for key, result := range h.batchResults {
		if strings.HasPrefix(key, id+"/") {
			results = append(results, result)
			delete(h.batchResults, key)
		}
	}
	var outputs []batchOutput
	for key, output := range h.batchOutputs {
		if strings.HasPrefix(key, id+"/") {
			outputs = append(outputs, output)
			delete(h.batchOutputs, key)
		}
	}
	h.mu.Unlock()
	for _, output := range outputs {
		h.files.disown(output.destination, output.name)
	}
	for _, result := range results {
		h.discard(result.delivered)
		if result.encoded != nil {
			h.discard(result.encoded)
		}
	}
	h.tokenMu.Lock()
	if h.docResources != nil {
		h.docResources.clearEngine(id)
	}
	if h.svgStreams != nil {
		h.svgStreams.closeEngine(id)
	}
	h.tokenMu.Unlock()
	err := errors.Join(engine.Close(), h.files.closeHolder(id))
	h.tokenMu.Lock()
	if h.docResources != nil {
		h.docResources.clearEngine(id)
	}
	if h.svgStreams != nil {
		h.svgStreams.closeEngine(id)
	}
	h.tokenMu.Unlock()
	h.mu.Lock()
	closing.err = err
	delete(h.closingEngines, id)
	close(closing.done)
	h.mu.Unlock()
	return err
}

// close 取消任务并释放当前窗口持有的会话
func (h *host) close() {
	h.cancelAllAI()
	if h.fontCancel != nil {
		h.fontCancel()
	}
	h.stopVirtualPrinter()
	h.launchMu.Lock()
	h.launchClosed = true
	h.launchMu.Unlock()
	h.mu.Lock()
	for _, cancel := range h.cancels {
		cancel()
	}
	h.cancelTombstones = nil
	h.cancelTombstoneRing = nil
	h.cancelTombstoneNext = 0
	engines := make([]string, 0, len(h.engines)+len(h.closingEngines))
	for id := range h.engines {
		engines = append(engines, id)
	}
	for id := range h.closingEngines {
		engines = append(engines, id)
	}
	results := h.batchResults
	h.batchResults = nil
	h.batchOutputs = nil
	h.mu.Unlock()
	for _, id := range engines {
		_ = h.closeEngine(id)
	}
	for _, result := range results {
		h.discard(result.delivered)
		if result.encoded != nil {
			h.discard(result.encoded)
		}
	}
	h.fontFlightMu.Lock()
	h.fontCache.clear()
	h.fontFlightMu.Unlock()
	if h.docResources != nil {
		h.docResources.clearAll()
	}
	if h.svgStreams != nil {
		h.svgStreams.close()
	}
	if h.runtime != nil {
		h.runtime.Clear()
	}
	_ = h.files.close()
}

// Close 满足io.Closer接口且不执行额外操作
// 返回: error 恒为nil
func (nopCloseReadSeeker) Close() error {
	return nil
}

// Close 幂等触发底层资源释放回调
// 返回: error 关闭错误
func (r *callbackReadSeekCloser) Close() error {
	var err error
	r.once.Do(func() {
		if r.closeFn != nil {
			err = r.closeFn()
		}
	})
	return err
}
