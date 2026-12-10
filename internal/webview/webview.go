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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo"
	webuiassets "github.com/xiaoqidun/ofdgo/assets/webui"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	"github.com/xiaoqidun/ofdgo/internal/build"
	"github.com/xiaoqidun/ofdgo/internal/printer"
	"github.com/xiaoqidun/ofdgo/internal/webui"
)

// 应用版本检查、发布下载根地址、字体、原生内存资源缓存上限及关闭兜底窗口
const (
	applicationVersionURL   = "https://ofdgo.aite.me/"
	applicationDownloadURL  = "https://ofdgo.aite.me/releases/"
	fontCacheMaxEntries     = 16
	fontCacheMaxBytes       = 64 << 20
	docResourceMaxBytes     = 256 << 20
	inlineSVGMaxBytes       = 128 << 10
	svgStreamMaxBytes       = 256 << 20
	printStreamMaxBytes     = 256 << 20
	svgStreamTTL            = 60 * time.Second
	engineCacheMaxBytes     = 192 << 20
	closingForceMinInterval = 1500 * time.Millisecond
)

// host 连接桌面系统能力和共用文档业务
type host struct {
	configMu           sync.Mutex
	themeMu            sync.Mutex
	config             applicationConfig
	configPath         string
	themeDark          bool
	systemDark         bool
	systemDarkReady    bool
	printerOpMu        sync.Mutex
	printerMu          sync.Mutex
	printerServer      *printer.Server
	printerError       string
	printerClosed      bool
	printerDialogMu    sync.Mutex
	printerDialogSem   chan struct{}
	mu                 sync.Mutex
	window             *guigo.Window
	windowReady        chan struct{}
	files              *fileStore
	docResources       *docResourceStore
	svgStreams         *svgStreamStore
	engines            map[string]*webui.NativeEngine
	engineStops        map[string]func() bool
	closingEngines     map[string]*engineClose
	conversionPool     *ofdgo.ConversionPool
	runtime            *ofdgo.Runtime
	cancels            map[string]context.CancelFunc
	batchResults       map[string]any
	batchOutputs       map[string]batchOutput
	fontInitOnce       sync.Once
	fontReady          chan struct{}
	fontCtx            context.Context
	fontCancel         context.CancelFunc
	fonts              []map[string]any
	fontFiles          map[string]string
	fontCache          fontDataCache
	fontFlightMu       sync.Mutex
	fontFlights        map[string]*fontFlight
	pendingPaths       []string
	launchEmitMu       sync.Mutex
	launchMu           sync.Mutex
	launchActivate     bool
	launchClosed       bool
	launchPending      int
	frontendReady      bool
	closeAllowed       bool
	closingRequestedAt time.Time
	testHooks
}

// testHooks 聚合宿主测试注入钩子
type testHooks struct {
	now                 func() time.Time
	emitFn              func(string, any) error
	waitPrintFn         func(context.Context) error
	setTitleBarColorsFn func(guigo.TitleBarColors) error
	startPrinterFn      func(context.Context, string) (*printer.Server, error)
	onProcessFailed     func(error)
	fontReader          func(string) ([]byte, error)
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

// engineClose 保存并发关闭共享的完成通知及结果
type engineClose struct {
	done chan struct{}
	err  error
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

// docResourceItem 保存只读文档资源缓存中的单条数据及媒体类型
type docResourceItem struct {
	mime string
	data []byte
}

// docResourceEntry 保存全局LRU链表中的单个文档资源节点
type docResourceEntry struct {
	token string
	name  string
	item  docResourceItem
	prev  *docResourceEntry
	next  *docResourceEntry
}

// docResourceBucket 保存单个文档令牌隔离的只读资源集合
type docResourceBucket struct {
	engineID string
	items    map[string]*docResourceEntry
	bytes    int64
}

// docResourceStore 维护按文档令牌隔离的只读LRU内存资源池
type docResourceStore struct {
	mu           sync.Mutex
	maxBytes     int64
	totalBytes   int64
	engineTokens map[string]string
	buckets      map[string]*docResourceBucket
	lruHead      *docResourceEntry
	lruTail      *docResourceEntry
}

// svgStreamItem 保存大SVG内存流条目数据
type svgStreamItem struct {
	engineID      string
	data          []byte
	createdAt     time.Time
	readers       int
	removePending bool
}

// svgStreamStore 分别管理一次性阅读SVG流与非自毁打印纸面SVG流池
type svgStreamStore struct {
	mu             sync.Mutex
	maxBytes       int64
	totalBytes     int64
	items          map[string]*svgStreamItem
	order          []string
	printMaxBytes  int64
	printBytes     int64
	printItems     map[string]*svgStreamItem
	printOrder     []string
	printTokens    map[string]uint64
	nextPrintToken uint64
	timer          *time.Timer
	timerGen       uint64
	closed         bool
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

// Run 启动共用WebUI的原生入口
// 入参: ctx 运行Context, paths 初始文件路径, dataDir 浏览器数据目录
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
	bindings := make(map[string]guigo.HandlerFunc)
	for _, name := range []string{"engine.open", "engine.close", "engine.call", "engine.start", "engine.cancel", "engine.finish", "batch", "open", "save", "directory", "temp.directory", "temp.remove", "file", "release", "drop.release", "child", "remove", "write.begin", "write.data", "write.commit", "write.abort", "fonts", "ready", "launch.done", "title", "window.info", "window.drag", "window.close", "window.waitPrint", "closing.ack", "config.query", "appearance", "compatibility", "printer.query", "printer.update", "printer.install", "printer.uninstall", "printer.directory", "update.check", "update.open", "association.query", "association.register", "association.remove", "print.capabilities", "print.dialog", "print.printers", "print.query", "print.properties", "print"} {
		bindings["ofdgo.host."+name] = func(ctx context.Context, args any) (any, error) { return h.call(ctx, name, args) }
	}
	winOptions.Handler = h.httpHandler()
	winOptions.ResourceHandler = h.resource
	winOptions.Bindings = bindings
	winOptions.OnDrop = h.openPaths
	winOptions.OnTitleBarChanged = func(info guigo.TitleBarInfo) {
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
			_ = h.flushLaunch()
			h.startReadFonts()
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

// httpHandler 创建桌面端内置HTTP处理器
// 返回: http.Handler HTTP处理器
func (h *host) httpHandler() http.Handler {
	static := http.FileServerFS(webuiassets.NativeFS)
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
		if strings.HasSuffix(r.URL.Path, ".wasm") || strings.HasSuffix(r.URL.Path, "wasm_exec.js") || strings.HasSuffix(r.URL.Path, "ofdgo_work.js") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			data, err := h.themeIndex()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-OFDGo-Build-Version", build.Version)
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		static.ServeHTTP(w, r)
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

// newDocResourceStore 创建带总字节上限的文档只读资源内存池
// 入参: maxBytes 内存池最大字节数
// 返回: *docResourceStore 文档只读资源池
func newDocResourceStore(maxBytes int64) *docResourceStore {
	return &docResourceStore{
		maxBytes:     maxBytes,
		engineTokens: make(map[string]string),
		buckets:      make(map[string]*docResourceBucket),
	}
}

// newSVGStreamStore 创建分离式大SVG内存流存储，阅读流一次性自动回收，打印流独立非自毁只读
// 入参: maxBytes 单个流池最大保留字节数
// 返回: *svgStreamStore 大SVG内存流存储
func newSVGStreamStore(maxBytes int64) *svgStreamStore {
	printMax := maxBytes
	if printMax <= 0 {
		printMax = printStreamMaxBytes
	}
	return &svgStreamStore{
		maxBytes:      maxBytes,
		items:         make(map[string]*svgStreamItem),
		printMaxBytes: printMax,
		printItems:    make(map[string]*svgStreamItem),
		printTokens:   make(map[string]uint64),
	}
}

// rotatesDocResources 判断操作成功时是否切换或重建当前文档或版本会话
// 入参: name 操作名称
// 返回: bool 是否需要轮换文档资源令牌并清空旧内存池
func rotatesDocResources(name string) bool {
	switch name {
	case "ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument", "ofdgoImportImages", "ofdgoSelectDocument", "ofdgoSelectVersion", "ofdgoChangeDocument", "ofdgoChangeVersion":
		return true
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

// filterKnownResources 过滤已不在当前文档资源令牌桶中的已知资源名称，确保被淘汰资源自动重下发
// 入参: store 只读文档资源池, engineID 会话标识, docToken 文档资源令牌, value 前端声明的已知资源名列表
// 返回: any 过滤后的已知资源名列表
func filterKnownResources(store *docResourceStore, engineID, docToken string, value any) any {
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return value
	}
	kept := make([]any, 0, len(list))
	for _, item := range list {
		if name, ok := item.(string); ok && name != "" && store.has(engineID, docToken, name) {
			kept = append(kept, name)
		}
	}
	return kept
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

// shouldDeleteSVGStream 判断一次性大SVG流在本次HTTP请求结束后是否已读取至末尾可删除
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

// isNavigationRequest 判断请求是否为文档或框架导航
// 入参: r 资源请求
// 返回: bool 是否为导航请求
func isNavigationRequest(r *http.Request) bool {
	mode := r.Header.Get("Sec-Fetch-Mode")
	dest := r.Header.Get("Sec-Fetch-Dest")
	return mode == "navigate" || dest == "document" || dest == "iframe"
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

// rawJSONValue 将已编码的JSON字符串直接转为原始JSON片段，避免发往WebView时二次转义
// 入参: value 原始字段值, fallback 空值或非法JSON时的回退片段
// 返回: any 原始JSON片段或原对象
func rawJSONValue(value any, fallback string) any {
	text, ok := value.(string)
	if !ok {
		if value == nil {
			return json.RawMessage(fallback)
		}
		return value
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed == "null" || !json.Valid([]byte(trimmed)) {
		return json.RawMessage(fallback)
	}
	return json.RawMessage(trimmed)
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
			{ID: "OXPS", Name: "OpenXPS文档", Extensions: []string{".oxps"}},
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
// 入参: ctx 请求Context, version 当前版本, endpoint 官网地址
// 返回: bool 是否有更新, error 检查错误
func applicationUpdate(ctx context.Context, version, endpoint string) (bool, error) {
	return applicationUpdateWithTransport(ctx, nil, version, endpoint)
}

// applicationUpdateWithTransport 使用可选传输层检查远程更新，并禁止HTTPS重定向降级为HTTP
// 入参: ctx 请求Context, transport 可选HTTP传输层, version 当前版本, endpoint 官网地址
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

// dialogFilters 将共用界面的文件类型映射到系统对话框
// 入参: args 对话框参数
// 返回: []guigo.FileFilter 文件类型列表
func dialogFilters(args map[string]any) []guigo.FileFilter {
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
	if accept, ok := args["accept"].(string); ok {
		var extensions []string
		for _, value := range strings.Split(accept, ",") {
			value = strings.ToLower(strings.TrimSpace(value))
			if strings.HasPrefix(value, ".") {
				extensions = append(extensions, value)
				continue
			}
			switch value {
			case "image/*":
				extensions = append(extensions, ".png", ".jpg", ".jpeg", ".bmp", ".tif", ".tiff", ".gif", ".webp", ".jb2", ".jbig2", ".wdp", ".hdp", ".jxr", ".jxl")
			case "font/*":
				extensions = append(extensions, ".ttf", ".otf", ".ttc", ".otc")
			default:
				values, err := mime.ExtensionsByType(value)
				if err == nil {
					sort.Strings(values)
					extensions = append(extensions, values...)
				}
			}
		}
		if pattern := patterns(extensions); pattern != "" {
			filters = append(filters, guigo.FileFilter{Name: "支持的文件", Pattern: pattern})
		}
	}
	types, _ := args["types"].([]any)
	for _, item := range types {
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
			for _, extension := range list {
				if text, ok := extension.(string); ok {
					extensions = append(extensions, text)
				}
			}
		}
		if pattern := patterns(extensions); pattern != "" {
			name, _ := value["description"].(string)
			if name == "" {
				name = pattern
			}
			filters = append(filters, guigo.FileFilter{Name: name, Pattern: pattern})
		}
	}
	return append(filters, guigo.FileFilter{Name: "所有文件", Pattern: "*.*"})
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

// copyFileContext 按1MiB分块复制随机读取源到目标写入器，每块检查Context取消状态
// 入参: ctx 取消Context, dst 目标写入器, src 随机读取源, size 待复制字节数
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

// hostDirectCalls 返回跳过guigo重型并发槽直通执行的轻量控制、取消与释放类绑定名
// 返回: []string 完整绑定方法名列表
func hostDirectCalls() []string {
	return []string{
		"ofdgo.host.engine.cancel",
		"ofdgo.host.engine.finish",
		"ofdgo.host.engine.close",
		"ofdgo.host.batch",
		"ofdgo.host.release",
		"ofdgo.host.drop.release",
		"ofdgo.host.ready",
		"ofdgo.host.launch.done",
		"ofdgo.host.title",
		"ofdgo.host.window.info",
		"ofdgo.host.window.drag",
		"ofdgo.host.window.close",
		"ofdgo.host.window.waitPrint",
		"ofdgo.host.closing.ack",
		"ofdgo.host.config.query",
	}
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
		Title:              "OFDGo - OFD编辑器",
		TitleBar:           guigo.TitleBarContent,
		WindowMaterial:     guigo.WindowSolid,
		Width:              1440,
		Height:             900,
		MinWidth:           360,
		MinHeight:          240,
		Center:             true,
		Maximized:          true,
		MaxConcurrentCalls: max(32, runtime.GOMAXPROCS(0)*2),
		DirectCalls:        hostDirectCalls(),
	}
	return appOptions, winOptions, nil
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

// tokenFor 获取或初始化指定会话当前的文档资源隔离令牌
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

// rotate 切换指定会话的文档资源令牌并立即释放旧令牌占用的全部内存
// 入参: engineID 会话标识
// 返回: string 新文档资源令牌
func (s *docResourceStore) rotate(engineID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldToken := s.engineTokens[engineID]; oldToken != "" {
		s.removeBucketLocked(oldToken)
	}
	token := rand.Text()
	s.engineTokens[engineID] = token
	s.buckets[token] = &docResourceBucket{engineID: engineID, items: make(map[string]*docResourceEntry)}
	return token
}

// put 将只读资源写入指定令牌桶并返回原生零拷贝直读路径及令牌是否已过期
// 入参: engineID 会话标识, token 文档令牌, name 资源名称, mimeType 媒体类型, data 只读字节
// 返回: string 原生资源路径, bool 令牌是否已过期
func (s *docResourceStore) put(engineID, token, name, mimeType string, data []byte) (string, bool) {
	if name == "" || token == "" || len(data) == 0 {
		return "", false
	}
	resURL := "/__native/resource/" + token + "/" + url.PathEscape(name)
	size := int64(len(data))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engineTokens[engineID] != token {
		return "", true
	}
	bucket := s.buckets[token]
	if bucket == nil {
		return "", true
	}
	if s.maxBytes > 0 && size > s.maxBytes {
		return "", false
	}
	if existing := bucket.items[name]; existing != nil && len(existing.item.data) > 0 {
		if existing.item.mime == "" && mimeType != "" {
			existing.item.mime = mimeType
		}
		s.touchLocked(existing)
		return resURL, false
	}
	for s.maxBytes > 0 && s.totalBytes+size > s.maxBytes {
		if !s.evictOneLocked() {
			return "", false
		}
	}
	entry := &docResourceEntry{token: token, name: name, item: docResourceItem{mime: mimeType, data: data}}
	bucket.items[name] = entry
	s.linkTailLocked(entry)
	bucket.bytes += size
	s.totalBytes += size
	return resURL, false
}

// has 检查指定会话与令牌桶中是否仍持有指定名称的只读资源
// 入参: engineID 会话标识, token 文档令牌, name 资源名称
// 返回: bool 是否命中
func (s *docResourceStore) has(engineID, token, name string) bool {
	if name == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if token == "" {
		token = s.engineTokens[engineID]
	}
	if token == "" || s.engineTokens[engineID] != token {
		return false
	}
	bucket := s.buckets[token]
	if bucket == nil {
		return false
	}
	entry := bucket.items[name]
	return entry != nil && len(entry.item.data) > 0
}

// lookup 查询指定会话与令牌中已登记的资源路径及大小并刷新最近访问顺序
// 入参: engineID 会话标识, token 文档令牌, name 资源名称
// 返回: string 资源路径, int 资源字节数, bool 是否命中
func (s *docResourceStore) lookup(engineID, token, name string) (string, int, bool) {
	if name == "" {
		return "", 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	s.touchLocked(entry)
	return "/__native/resource/" + token + "/" + url.PathEscape(name), len(entry.item.data), true
}

// get 按令牌和资源名只读获取内存资源内容并刷新最近访问顺序
// 入参: token 文档令牌, name 资源名称
// 返回: docResourceItem 资源条目, bool 是否命中
func (s *docResourceStore) get(token, name string) (docResourceItem, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.buckets[token]
	if bucket == nil {
		return docResourceItem{}, false
	}
	entry := bucket.items[name]
	if entry == nil || len(entry.item.data) == 0 {
		return docResourceItem{}, false
	}
	s.touchLocked(entry)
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

// evictOneLocked 在持锁状态下淘汰全局最久未访问的一条只读资源
// 返回: bool 是否成功淘汰一条资源
func (s *docResourceStore) evictOneLocked() bool {
	evicted := s.lruHead
	if evicted == nil {
		return false
	}
	s.unlinkLocked(evicted)
	if bucket := s.buckets[evicted.token]; bucket != nil {
		if current := bucket.items[evicted.name]; current == evicted {
			delete(bucket.items, evicted.name)
			size := int64(len(evicted.item.data))
			bucket.bytes -= size
			s.totalBytes -= size
		}
	}
	evicted.item.data = nil
	return true
}

// put 登记一次性阅读大SVG字节流并返回直读路径
// 入参: engineID 会话标识, data SVG字节数据
// 返回: string 一次性SVG流路径
func (s *svgStreamStore) put(engineID string, data []byte) string {
	size := int64(len(data))
	if s.maxBytes > 0 && size > s.maxBytes {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ""
	}
	now := time.Now()
	s.pruneExpiredLocked(now)
	for s.maxBytes > 0 && len(s.order) > 0 && s.totalBytes+size > s.maxBytes {
		if !s.evictOldestLocked() {
			break
		}
	}
	if s.maxBytes > 0 && s.totalBytes+size > s.maxBytes {
		return ""
	}
	id := rand.Text()
	s.items[id] = &svgStreamItem{engineID: engineID, data: data, createdAt: now}
	s.order = append(s.order, id)
	s.totalBytes += size
	s.ensureTimerLocked(now)
	return "/__native/svg/" + id
}

// printTokenFor 获取或初始化指定会话的当前打印流令牌
// 入参: engineID 会话标识
// 返回: uint64 当前打印流令牌，存储已关闭时返回0
func (s *svgStreamStore) printTokenFor(engineID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0
	}
	if s.printTokens == nil {
		s.printTokens = make(map[string]uint64)
	}
	token := s.printTokens[engineID]
	if token == 0 {
		s.nextPrintToken++
		token = s.nextPrintToken
		s.printTokens[engineID] = token
	}
	return token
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

// putPrint 登记打印纸面非自毁只读大SVG字节流并返回直读路径，令牌不匹配或会话已关闭时拒绝入池
// 入参: engineID 会话标识, token 调用前快照的打印流令牌, data SVG字节数据
// 返回: string 打印SVG流路径
func (s *svgStreamStore) putPrint(engineID string, token uint64, data []byte) string {
	size := int64(len(data))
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
	for s.printMaxBytes > 0 && len(s.printOrder) > 0 && s.printBytes+size > s.printMaxBytes {
		if !s.evictOldestPrintLocked() {
			break
		}
	}
	if s.printMaxBytes > 0 && s.printBytes+size > s.printMaxBytes {
		return ""
	}
	id := rand.Text()
	s.printItems[id] = &svgStreamItem{engineID: engineID, data: data, createdAt: time.Now()}
	s.printOrder = append(s.printOrder, id)
	s.printBytes += size
	return "/__native/svg/" + id
}

// acquire 获取大SVG只读字节数据，阅读流返回对称释放闭包，打印流非自毁只读不跟踪删除
// 入参: id 流标识, track 阅读流是否计入活跃读取者引用计数
// 返回: []byte SVG字节, func(bool) 阅读流释放回调, bool 是否命中, bool 是否为打印流
func (s *svgStreamStore) acquire(id string, track bool) ([]byte, func(bool), bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item := s.printItems[id]; item != nil {
		return item.data, nil, true, true
	}
	item := s.items[id]
	if item == nil {
		return nil, nil, false, false
	}
	data := item.data
	if !track {
		return data, nil, true, false
	}
	item.readers++
	var once sync.Once
	return data, func(remove bool) {
		once.Do(func() { s.releaseItem(id, item, remove) })
	}, true, false
}

// releaseItem 对称减少大SVG流读取计数并在读完或超时后回收条目
// 入参: id 流标识, item 目标条目, remove 是否删除该条目
func (s *svgStreamStore) releaseItem(id string, item *svgStreamItem, remove bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.readers > 0 {
		item.readers--
	}
	if remove {
		item.removePending = true
	}
	now := time.Now()
	if s.items[id] == item && item.readers == 0 && (item.removePending || now.Sub(item.createdAt) > svgStreamTTL) {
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

// deleteByURL 按大SVG流路径立即释放指定内存流条目
// 入参: rawURL 大SVG流路径
func (s *svgStreamStore) deleteByURL(rawURL string) {
	id, ok := strings.CutPrefix(rawURL, "/__native/svg/")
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

// closeEngine 清理已关闭会话的全部阅读与打印纸面大SVG流并移除打印流令牌
// 入参: engineID 会话标识
func (s *svgStreamStore) closeEngine(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearViewEngineLocked(engineID)
	s.clearPrintEngineLocked(engineID)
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

// clearViewEngineLocked 在持锁状态下清理指定会话的一次性阅读大SVG流
// 入参: engineID 会话标识
func (s *svgStreamStore) clearViewEngineLocked(engineID string) {
	kept := s.order[:0]
	for _, id := range s.order {
		item := s.items[id]
		if item == nil {
			continue
		}
		if item.engineID == engineID {
			s.totalBytes -= int64(len(item.data))
			item.data = nil
			delete(s.items, id)
			continue
		}
		kept = append(kept, id)
	}
	for i := len(kept); i < len(s.order); i++ {
		s.order[i] = ""
	}
	s.order = kept
}

// clearPrintEngineLocked 在持锁状态下清理指定会话的独立打印纸面大SVG流
// 入参: engineID 会话标识
func (s *svgStreamStore) clearPrintEngineLocked(engineID string) {
	kept := s.printOrder[:0]
	for _, id := range s.printOrder {
		item := s.printItems[id]
		if item == nil {
			continue
		}
		if item.engineID == engineID {
			s.printBytes -= int64(len(item.data))
			item.data = nil
			delete(s.printItems, id)
			continue
		}
		kept = append(kept, id)
	}
	for i := len(kept); i < len(s.printOrder); i++ {
		s.printOrder[i] = ""
	}
	s.printOrder = kept
}

// close 停止后台定时清理器并清空全部阅读及打印大SVG内存流
func (s *svgStreamStore) close() {
	s.mu.Lock()
	s.closed = true
	s.stopTimerLocked()
	for id, item := range s.items {
		item.data = nil
		delete(s.items, id)
	}
	s.order = nil
	s.totalBytes = 0
	for id, item := range s.printItems {
		item.data = nil
		delete(s.printItems, id)
	}
	s.printOrder = nil
	s.printBytes = 0
	s.printTokens = nil
	s.mu.Unlock()
}

// pruneExpired 在后台定时器触发时清理过期且无活跃读取者的SVG流并重调度下次清理
// 入参: gen 定时器代数，用于忽略过期回调
func (s *svgStreamStore) pruneExpired(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.timerGen != gen {
		return
	}
	s.timer = nil
	now := time.Now()
	s.pruneExpiredLocked(now)
	s.ensureTimerLocked(now)
}

// ensureTimerLocked 在持锁状态下按最早未读条目的过期时刻按需启停后台清理定时器
// 入参: now 当前时间
func (s *svgStreamStore) ensureTimerLocked(now time.Time) {
	if s.closed {
		s.stopTimerLocked()
		return
	}
	var earliest *svgStreamItem
	for _, id := range s.order {
		item := s.items[id]
		if item == nil || item.readers > 0 {
			continue
		}
		if earliest == nil || item.createdAt.Before(earliest.createdAt) {
			earliest = item
		}
	}
	if earliest == nil {
		s.stopTimerLocked()
		return
	}
	if s.timer != nil {
		return
	}
	delay := max(time.Duration(0), earliest.createdAt.Add(svgStreamTTL).Sub(now))
	s.timerGen++
	gen := s.timerGen
	s.timer = time.AfterFunc(delay, func() { s.pruneExpired(gen) })
}

// stopTimerLocked 在持锁状态下停止并失效当前后台清理定时器
func (s *svgStreamStore) stopTimerLocked() {
	s.timerGen++
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// pruneExpiredLocked 清理超过生存时间且无活跃读取者的残留SVG流
// 入参: now 当前时间
func (s *svgStreamStore) pruneExpiredLocked(now time.Time) {
	kept := s.order[:0]
	for _, id := range s.order {
		item := s.items[id]
		if item == nil {
			continue
		}
		if item.readers == 0 && now.Sub(item.createdAt) > svgStreamTTL {
			s.totalBytes -= int64(len(item.data))
			item.data = nil
			delete(s.items, id)
			continue
		}
		kept = append(kept, id)
	}
	for i := len(kept); i < len(s.order); i++ {
		s.order[i] = ""
	}
	s.order = kept
}

// evictOldestLocked 淘汰最早登记且无活跃读取者的SVG流
// 返回: bool 是否成功淘汰
func (s *svgStreamStore) evictOldestLocked() bool {
	for i, id := range s.order {
		item := s.items[id]
		if item == nil {
			copy(s.order[i:], s.order[i+1:])
			s.order[len(s.order)-1] = ""
			s.order = s.order[:len(s.order)-1]
			return true
		}
		if item.readers > 0 {
			continue
		}
		s.totalBytes -= int64(len(item.data))
		item.data = nil
		delete(s.items, id)
		copy(s.order[i:], s.order[i+1:])
		s.order[len(s.order)-1] = ""
		s.order = s.order[:len(s.order)-1]
		return true
	}
	return false
}

// evictOldestPrintLocked 淘汰打印流池中最早登记的打印纸面流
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
	s.printBytes -= int64(len(item.data))
	item.data = nil
	delete(s.printItems, id)
	return true
}

// deleteLocked 在持锁状态下删除指定阅读或打印SVG流条目
// 入参: id 流标识
func (s *svgStreamStore) deleteLocked(id string) {
	if item := s.printItems[id]; item != nil {
		s.printBytes -= int64(len(item.data))
		item.data = nil
		delete(s.printItems, id)
		for i, entryID := range s.printOrder {
			if entryID == id {
				copy(s.printOrder[i:], s.printOrder[i+1:])
				s.printOrder[len(s.printOrder)-1] = ""
				s.printOrder = s.printOrder[:len(s.printOrder)-1]
				return
			}
		}
		return
	}
	item := s.items[id]
	if item == nil {
		return
	}
	s.totalBytes -= int64(len(item.data))
	item.data = nil
	delete(s.items, id)
	for i, entryID := range s.order {
		if entryID == id {
			copy(s.order[i:], s.order[i+1:])
			s.order[len(s.order)-1] = ""
			s.order = s.order[:len(s.order)-1]
			return
		}
	}
}

// Close 结束本次资源读取
// 返回: error 关闭错误
func (r *resourceReader) Close() error {
	if r.close != nil {
		return r.close()
	}
	return nil
}

// resource 将静态资源、只读内存文档资源、大SVG自动释放流及文件直接交给宿主资源流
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
	if !isImmutableResource {
		for _, name := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
			if r.Header.Get(name) != "" {
				return nil, nil
			}
		}
	}
	var reader io.ReaderAt
	var size int64
	var close func() error
	var contentType string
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
	if strings.HasPrefix(r.URL.Path, "/__native/resource/") {
		rest := strings.TrimPrefix(r.URL.Path, "/__native/resource/")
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
		reader, size = bytes.NewReader(item.data), int64(len(item.data))
		contentType = item.mime
		cacheControl = "private, max-age=31536000, immutable"
	} else if strings.HasPrefix(r.URL.Path, "/__native/svg/") {
		id := strings.TrimPrefix(r.URL.Path, "/__native/svg/")
		if id == "" || strings.Contains(id, "/") || h.svgStreams == nil {
			return nil, nil
		}
		data, releaseSVG, ok, isPrint := h.svgStreams.acquire(id, r.Method == http.MethodGet)
		if !ok {
			return nil, nil
		}
		reader, size = bytes.NewReader(data), int64(len(data))
		contentType = "image/svg+xml; charset=utf-8"
		if isPrint {
			cacheControl = "private, max-age=3600"
		} else {
			svgRelease = releaseSVG
		}
	} else if strings.HasPrefix(r.URL.Path, "/__native/data/") {
		if h.files == nil {
			return nil, nil
		}
		var err error
		reader, size, close, err = h.files.resource(strings.TrimPrefix(r.URL.Path, "/__native/data/"))
		if err != nil {
			return nil, nil
		}
		contentType = "application/octet-stream"
	} else {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			name = "index.html"
		}
		var data []byte
		var err error
		if name == "index.html" {
			data, err = h.themeIndex()
		} else {
			data, err = webuiassets.NativeFS.ReadFile(name)
		}
		if err != nil {
			return nil, nil
		}
		reader, size = bytes.NewReader(data), int64(len(data))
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
	headers := http.Header{"Content-Type": {contentType}, "Content-Length": {strconv.FormatInt(size, 10)}, "Cache-Control": {cacheControl}, "Accept-Ranges": {"bytes"}}
	headers.Set("X-OFDGo-Build-Version", build.Version)
	start, length, status := int64(0), size, http.StatusOK
	if value := r.Header.Get("Range"); value != "" && r.Method == http.MethodGet {
		rangeStart, rangeLength, ok := parseByteRange(value, size)
		if !ok {
			return nil, nil
		}
		start, length = rangeStart, rangeLength
		status = http.StatusPartialContent
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
		headers.Set("Content-Length", strconv.FormatInt(length, 10))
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
	return &guigo.Resource{Body: &resourceReader{SectionReader: io.NewSectionReader(reader, start, length), close: close}, StatusCode: status, Header: headers}, nil
}

// serveMemoryResource 通过HTTP回退通道直读文档只读内存资源或一次性大SVG流
// 入参: w 响应写入器, r HTTP请求
// 返回: bool 是否已由内存资源通道处理
func (h *host) serveMemoryResource(w http.ResponseWriter, r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/__native/resource/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		rest := strings.TrimPrefix(r.URL.Path, "/__native/resource/")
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
		contentType := item.mime
		if contentType == "" {
			contentType = http.DetectContentType(item.data[:min(len(item.data), 512)])
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(item.data))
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
		data, releaseSVG, ok, isPrint := h.svgStreams.acquire(id, r.Method == http.MethodGet)
		if !ok {
			http.NotFound(w, r)
			return true
		}
		if releaseSVG != nil {
			remove := shouldDeleteSVGStream(r, int64(len(data)))
			defer releaseSVG(remove)
		}
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		if isPrint {
			w.Header().Set("Cache-Control", "private, max-age=3600")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}
		w.Header().Set("X-OFDGo-Build-Version", build.Version)
		http.ServeContent(w, r, id+".svg", time.Time{}, bytes.NewReader(data))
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
// 入参: ctx 请求Context, data 文件路径消息
// 返回: error 接收错误
func (h *host) receiveLaunch(ctx context.Context, data []byte) error {
	var paths []string
	if err := json.Unmarshal(data, &paths); err != nil {
		return err
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return errors.New("file path must be absolute")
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

// call 执行宿主协议并保留业务结果结构
// 入参: ctx 调用Context, name 方法名称, value 已解码参数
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
		return h.queryConfig(), nil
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
			PathCase:        text("pathCase"),
			ImageMask:       text("imageMask"),
			StampBackground: text("stampBackground"),
			StampOpacity:    opacity,
		})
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
		parallelism, cacheBytes := min(8, max(2, runtime.GOMAXPROCS(0))), min(int64(engineCacheMaxBytes), max(int64(64<<20), conversionMemory()/16))
		engine.RenderParallelism = parallelism
		engine.ConversionPool = h.conversionPool
		engine.Runtime = h.runtime
		engine.OpenWriter = h.openWriter
		engine.ReserveOutput = h.reserveOutput
		engine.CleanupOutput = h.cleanupOutput
		engine.LoadFont = h.loadFont
		engine.SetFontDirs(systemFontDirs()...)
		if h.docResources != nil {
			h.docResources.tokenFor(id)
		}
		if h.svgStreams != nil {
			h.svgStreams.printTokenFor(id)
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
		key := text("engine") + "/" + fmt.Sprint(args["id"])
		h.mu.Lock()
		cancel := h.cancels[key]
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil, nil
	case "engine.start":
		operationName := text("name")
		if operationName != "ofdgoConvertFile" && operationName != "ofdgoPackFiles" {
			return nil, fmt.Errorf("unsupported batch operation")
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
			return nil, fmt.Errorf("invalid batch operation")
		}
		h.cancels[key] = cancel
		h.mu.Unlock()
		values, _ := args["args"].([]any)
		destID := ""
		if operationName == "ofdgoConvertFile" && len(values) > 3 {
			destID = handleID(values[3])
		}
		go func() {
			defer cancel()
			defer func() { h.mu.Lock(); delete(h.cancels, key); h.mu.Unlock() }()
			finishCall := h.files.beginHolderCall(id, operationName, values)
			defer finishCall(false)
			outputName := ""
			result := engine.Call(operation, operationName, values, func(event any) {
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
			finishCall(succeeded)
			encoded := h.encode(page, result)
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
				h.discard(encoded)
				return
			}
			if h.batchResults == nil {
				h.batchResults = make(map[string]any)
			}
			h.batchResults[key] = encoded
			if succeeded && !skipped && destID != "" && outputName != "" {
				if h.batchOutputs == nil {
					h.batchOutputs = make(map[string]batchOutput)
				}
				h.batchOutputs[key] = batchOutput{destination: destID, name: outputName}
			}
			h.mu.Unlock()
			if err := h.emitError("ofdgo.engine."+id, map[string]any{"id": args["id"], "type": "result", "result": encoded}); err != nil {
				h.mu.Lock()
				_, exists := h.batchResults[key]
				delete(h.batchResults, key)
				delete(h.batchOutputs, key)
				h.mu.Unlock()
				if exists {
					h.discard(encoded)
				}
			}
		}()
		return guigo.Result{Value: true, Discard: cancel}, nil
	case "engine.call":
		id := text("engine")
		key := id + "/" + fmt.Sprint(args["id"])
		operation, cancel := context.WithCancel(ctx)
		defer cancel()
		h.mu.Lock()
		engine := h.engines[id]
		if _, exists := h.cancels[key]; exists {
			h.mu.Unlock()
			return nil, fmt.Errorf("请求重复")
		}
		h.cancels[key] = cancel
		h.mu.Unlock()
		defer func() { h.mu.Lock(); delete(h.cancels, key); h.mu.Unlock() }()
		if engine == nil {
			return nil, fmt.Errorf("会话已关闭")
		}
		callName := text("name")
		values, _ := args["args"].([]any)
		docToken := ""
		if h.docResources != nil {
			docToken = h.docResources.tokenFor(id)
			if callName == "ofdgoSVGFontData" && len(values) > 0 {
				if fontName, ok := values[0].(string); ok && fontName != "" {
					if resURL, size, hit := h.docResources.lookup(id, docToken, fontName); hit {
						return guigo.Result{Value: map[string]any{"ok": true, "data": map[string]any{"url": resURL, "size": size}}}, nil
					}
				}
			}
			if callName == "ofdgoRenderPage" && len(values) > 4 {
				values = append([]any(nil), values...)
				values[4] = filterKnownResources(h.docResources, id, docToken, values[4])
				if len(values) > 5 {
					values[5] = filterKnownResources(h.docResources, id, docToken, values[5])
				}
			}
		}
		var printToken uint64
		if h.svgStreams != nil && callName == "ofdgoPrintSide" {
			printToken = h.svgStreams.currentPrintToken(id)
		}
		finishCall := h.files.beginHolderCall(id, callName, values)
		defer finishCall(false)
		result := engine.Call(operation, callName, values, func(event any) {
			if value, ok := event.(map[string]any); ok {
				value["id"] = args["id"]
				h.emit("ofdgo.engine."+id, value)
			}
		})
		succeeded := result != nil && result["ok"] == true
		finishCall(succeeded)
		if succeeded && rotatesDocResources(callName) {
			if h.docResources != nil {
				h.docResources.rotate(id)
			}
			if h.svgStreams != nil {
				h.svgStreams.clearEngine(id)
			}
		} else if succeeded && clearsPrintStreams(callName) && h.svgStreams != nil {
			h.svgStreams.clearEnginePrint(id)
		}
		pageCtx := guigo.PageContext(ctx)
		var encoded any
		if succeeded && callName == "ofdgoRenderPage" {
			encoded = h.encodeRenderPage(pageCtx, id, docToken, result)
		} else if succeeded && callName == "ofdgoPrintSide" {
			encoded = h.encodePrintSide(pageCtx, id, printToken, result)
		} else if succeeded && callName == "ofdgoSVGFontData" {
			encoded = h.encodeSVGFontData(pageCtx, id, docToken, values, result)
		} else {
			encoded = h.encode(pageCtx, result)
		}
		return guigo.Result{Value: encoded, Discard: func() { h.discard(encoded) }}, nil
	case "open", "save", "directory":
		window := h.waitWindow()
		if window == nil {
			return nil, fmt.Errorf("窗口尚未就绪")
		}
		options := guigo.DialogOptions{DefaultName: text("suggestedName"), Filters: dialogFilters(args)}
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
							if len(names) >= 10000 {
								return fmt.Errorf("目录文件数量超出单次选择上限")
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
			file, err := window.SaveFile(ctx, options)
			if err != nil {
				return nil, dialogError(err)
			}
			handle, err := h.files.save(file)
			if err != nil {
				return nil, err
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
		if svgURL := text("svgUrl"); svgURL != "" && h.svgStreams != nil {
			h.svgStreams.deleteByURL(svgURL)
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
		return h.fonts, nil
	case "title":
		window := h.waitWindow()
		h.mu.Lock()
		closing := h.closeAllowed
		h.mu.Unlock()
		if window == nil || closing {
			return nil, nil
		}
		if err := window.SetTitle(text("title")); err != nil && !errors.Is(err, guigo.ErrClosed) {
			return nil, err
		}
		return nil, nil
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

// encodeRenderPage 对页面渲染结果执行零拷贝编码，图片与字体直连只读内存池，大SVG转为一次性自动释放流
// 入参: ctx 页面Context, engineID 会话标识, docToken 文档资源令牌, result 原生渲染结果
// 返回: any 零拷贝编码后的渲染响应
func (h *host) encodeRenderPage(ctx context.Context, engineID, docToken string, result map[string]any) any {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return h.encode(ctx, result)
	}
	out := make(map[string]any, len(data)+2)
	for key, item := range data {
		switch key {
		case "images":
			out[key] = h.encodeRenderImages(ctx, engineID, docToken, item)
		case "fonts":
			out[key] = h.encodeRenderFonts(ctx, engineID, docToken, item)
		case "text":
			out[key] = rawJSONValue(item, "{}")
		case "annotations":
			out[key] = rawJSONValue(item, "[]")
		case "svg":
			if svgStr, isStr := item.(string); isStr && len(svgStr) > inlineSVGMaxBytes && h.svgStreams != nil {
				if svgURL := h.svgStreams.put(engineID, []byte(svgStr)); svgURL != "" {
					out["svgUrl"] = svgURL
					out["svgBytes"] = len(svgStr)
				} else {
					out[key] = item
				}
			} else {
				out[key] = item
			}
		default:
			out[key] = h.encode(ctx, item)
		}
	}
	encoded := make(map[string]any, len(result))
	for key, item := range result {
		if key == "data" {
			encoded[key] = out
		} else {
			encoded[key] = h.encode(ctx, item)
		}
	}
	return encoded
}

// encodePrintSide 对打印纸面SVG结果执行零拷贝编码，超过内联阈值时转为非自毁只读打印流
// 入参: ctx 页面Context, engineID 会话标识, printToken 打印流代数令牌, result 原生打印纸面结果
// 返回: any 零拷贝编码后的纸面响应
func (h *host) encodePrintSide(ctx context.Context, engineID string, printToken uint64, result map[string]any) any {
	data, ok := result["data"].(map[string]any)
	if !ok {
		return h.encode(ctx, result)
	}
	out := make(map[string]any, len(data)+2)
	for key, item := range data {
		if key == "svg" {
			if svgStr, isStr := item.(string); isStr && len(svgStr) > inlineSVGMaxBytes && h.svgStreams != nil {
				if svgURL := h.svgStreams.putPrint(engineID, printToken, []byte(svgStr)); svgURL != "" {
					out["svgUrl"] = svgURL
					out["svgBytes"] = len(svgStr)
					continue
				}
			}
			out[key] = item
			continue
		}
		out[key] = h.encode(ctx, item)
	}
	encoded := make(map[string]any, len(result))
	for key, item := range result {
		if key == "data" {
			encoded[key] = out
		} else {
			encoded[key] = h.encode(ctx, item)
		}
	}
	return encoded
}

// encodeRenderImages 将渲染结果中的图片字节登记到只读文档内存池并返回直读地址
// 入参: ctx 页面Context, engineID 会话标识, docToken 文档资源令牌, value 图片列表
// 返回: any 零拷贝图片描述列表
func (h *host) encodeRenderImages(ctx context.Context, engineID, docToken string, value any) any {
	items, ok := value.([]any)
	if !ok {
		return value
	}
	out := make([]any, len(items))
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
			if h.docResources != nil {
				resURL, expired := h.docResources.put(engineID, docToken, name, mimeType, raw)
				if resURL != "" {
					entry["url"] = resURL
					entry["size"] = len(raw)
					out[i] = entry
					continue
				}
				if expired {
					out[i] = entry
					continue
				}
			}
			entry["bytes"] = h.encode(ctx, raw)
		} else if h.docResources != nil {
			if resURL, size, hit := h.docResources.lookup(engineID, docToken, name); hit {
				entry["url"] = resURL
				entry["size"] = size
			}
		}
		out[i] = entry
	}
	return out
}

// encodeRenderFonts 将渲染结果中的字体字节登记到只读文档内存池并返回直读地址
// 入参: ctx 页面Context, engineID 会话标识, docToken 文档资源令牌, value 字体列表
// 返回: any 零拷贝字体描述列表
func (h *host) encodeRenderFonts(ctx context.Context, engineID, docToken string, value any) any {
	items, ok := value.([]any)
	if !ok {
		return value
	}
	out := make([]any, len(items))
	for i, item := range items {
		fontMap, ok := item.(map[string]any)
		if !ok {
			out[i] = item
			continue
		}
		name, _ := fontMap["name"].(string)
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
			if h.docResources != nil {
				resURL, expired := h.docResources.put(engineID, docToken, name, fontMIME(raw), raw)
				if resURL != "" {
					entry["url"] = resURL
					entry["size"] = len(raw)
					out[i] = entry
					continue
				}
				if expired {
					out[i] = entry
					continue
				}
			}
			entry["data"] = h.encode(ctx, raw)
		} else if h.docResources != nil {
			if resURL, size, hit := h.docResources.lookup(engineID, docToken, name); hit {
				entry["url"] = resURL
				entry["size"] = size
			}
		}
		out[i] = entry
	}
	return out
}

// encodeSVGFontData 将按需请求的字体字节登记到只读文档内存池并返回直读地址
// 入参: ctx 页面Context, engineID 会话标识, docToken 文档资源令牌, args 请求参数, result 原生响应
// 返回: any 编码后的字体响应
func (h *host) encodeSVGFontData(ctx context.Context, engineID, docToken string, args []any, result map[string]any) any {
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
		return map[string]any{"ok": true, "data": map[string]any{}}
	}
	if resURL == "" {
		return map[string]any{"ok": true, "data": map[string]any{"bytes": h.encode(ctx, raw)}}
	}
	return map[string]any{"ok": true, "data": map[string]any{"url": resURL, "size": len(raw)}}
}

// encode 将二进制输出登记为页面资源
// 入参: ctx 页面Context, value 原生调用结果
// 返回: any 包含资源描述的调用结果
func (h *host) encode(ctx context.Context, value any) any {
	switch v := value.(type) {
	case []byte:
		return h.files.bytes(ctx, v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = h.encode(ctx, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = h.encode(ctx, item)
		}
		return out
	default:
		return value
	}
}

// discard 释放页面未接收的临时结果及大SVG自动释放流
// 入参: value 包含资源描述的调用结果
func (h *host) discard(value any) {
	switch v := value.(type) {
	case map[string]any:
		if svgURL, ok := v["svgUrl"].(string); ok && h.svgStreams != nil {
			h.svgStreams.deleteByURL(svgURL)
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
// 入参: ctx 调用Context, value 目标句柄, name 输出文件名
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

// reserveOutput 为一次转换预留独立输出文件或目录
// 入参: ctx 调用Context, request 输出请求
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
// 入参: ctx 调用Context, target 预留目标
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
			defer close(h.fontReady)
			h.readFonts(bgCtx)
		}()
	})
}

// waitFonts 等待系统字体索引就绪并响应调用方Context取消
// 入参: ctx 调用Context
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

// readFonts 扫描当前系统字体文件并构建按需读取目录
// 入参: ctx 宿主生命周期Context
func (h *host) readFonts(ctx context.Context) {
	h.readFontsFrom(ctx, basefont.SystemFiles())
}

// readFontsFrom 使用有界并发工作池扫描字体文件列表并按输入顺序稳定汇总目录与别名索引
// 入参: ctx 宿主生命周期Context, files 待扫描字体路径列表
func (h *host) readFontsFrom(ctx context.Context, files []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	platform, language := basefont.SystemNameLanguage()
	type scannedFont struct {
		path    string
		size    int64
		modTime int64
		faces   []basefont.Face
		ok      bool
	}
	scanned := make([]scannedFont, len(files))
	workers := min(len(files), min(8, max(2, runtime.GOMAXPROCS(0))))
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
					f, err := os.Open(name)
					if err != nil {
						continue
					}
					info, err := f.Stat()
					if err != nil || !info.Mode().IsRegular() {
						_ = f.Close()
						continue
					}
					faces, err := basefont.ReadLocalizedFacesAt(f, info.Size(), platform, language)
					_ = f.Close()
					if err != nil {
						continue
					}
					scanned[idx] = scannedFont{path: name, size: info.Size(), modTime: info.ModTime().UnixMilli(), faces: faces, ok: true}
				}
			}()
		}
		wg.Wait()
	}
	fonts := make([]map[string]any, 0, len(scanned))
	fontFiles := make(map[string]string, len(scanned)*2)
	priorities := make(map[string]int, len(scanned)*2)
	for _, item := range scanned {
		if ctx.Err() != nil {
			return
		}
		if !item.ok {
			continue
		}
		file, err := h.files.addFont(item.path, item.size, item.modTime)
		if err != nil {
			continue
		}
		for _, face := range item.faces {
			fonts = append(fonts, map[string]any{"index": face.Index, "postscriptName": face.PostScriptName, "fullName": face.FullName, "family": face.Family, "style": face.Style, "names": face.Names, "menuFamily": face.MenuFamily, "menuStyle": face.MenuStyle, "familyKey": face.FamilyKey, "bold": face.Bold, "italic": face.Italic, "file": file})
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
	if ctx.Err() != nil {
		return
	}
	h.fonts = fonts
	h.fontFiles = fontFiles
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

// loadFont 按转换请求并发去重读取并缓存单个系统字体，支持单个等待者Context取消提前返回
// 入参: ctx 调用Context, name 字体别名对应的文件名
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
	var results []any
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
	if stop := h.engineStops[id]; stop != nil {
		stop()
		delete(h.engineStops, id)
	}
	for key, cancel := range h.cancels {
		if strings.HasPrefix(key, id+"/") {
			cancel()
		}
	}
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
		h.discard(result)
	}
	if h.docResources != nil {
		h.docResources.clearEngine(id)
	}
	if h.svgStreams != nil {
		h.svgStreams.closeEngine(id)
	}
	err := errors.Join(engine.Close(), h.files.closeHolder(id))
	h.mu.Lock()
	closing.err = err
	delete(h.closingEngines, id)
	close(closing.done)
	h.mu.Unlock()
	return err
}

// close 取消任务并释放当前窗口持有的会话
func (h *host) close() {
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
		h.discard(result)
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
