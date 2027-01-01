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

//go:build js && wasm

package webui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall/js"
	"time"
	"unsafe"

	"github.com/xiaoqidun/ofdgo"
)

// WASM单线程运行时的缓存预算、零拷贝阈值与JS类型常量
const (
	// WASM单线程受限内存环境下收敛后的文档会话各类缓存预算上限，合计32MiB
	sessionTextCacheBytes    = 4 << 20
	sessionSVGFontCacheBytes = 16 << 20
	sessionPageCacheBytes    = 8 << 20
	editorObjectCacheBytes   = 4 << 20
	// wasmInlineSVGMaxBytes 定义WASM端内联SVG字符串的最大字节阈值，达到或超限时转为UTF-8字节数组零拷贝传输
	wasmInlineSVGMaxBytes = 16 << 10
	// wasmMaxPooledJSONBuf 定义WASM帧JSON编码缓冲池允许归还的最大字节容量
	wasmMaxPooledJSONBuf = 512 << 10
	// wasmMaxPooledFrameBuf 定义WASM页面帧输出缓冲池允许归还的最大字节容量
	wasmMaxPooledFrameBuf = 2 << 20
	// wasmMaxPooledCheckpointCallbacks 定义WASM可复用取消检查点回调池的最大槽位数
	wasmMaxPooledCheckpointCallbacks = 4
	// wasmCallbackReleaseGrace 定义取消后等待浏览器异步兜底回调的最大宽限时间
	wasmCallbackReleaseGrace = 5 * time.Second
	// 浏览器JS参数类型常量
	platformTypeNumber   = js.TypeNumber
	platformTypeString   = js.TypeString
	platformTypeBoolean  = js.TypeBoolean
	platformTypeObject   = js.TypeObject
	platformTypeFunction = js.TypeFunction
)

// WASM端帧编码缓冲池、浏览器全局构造器缓存与取消检查点回调复用池状态
var (
	// wasmJSONBufPool 复用WASM页面帧JSON编码缓冲，减少中间切片分配与字节拷贝
	wasmJSONBufPool = sync.Pool{
		New: func() any { return new(bytes.Buffer) },
	}
	// wasmFrameBufPool 复用WASM连续二进制页面帧输出切片，避免连续翻页反复分配大块帧内存
	wasmFrameBufPool sync.Pool
	// wasmJSGlobalsOnce 保证不可变浏览器全局构造器引用仅跨界查询一次
	wasmJSGlobalsOnce sync.Once
	// wasmJSGlobals 缓存高频使用的不可变浏览器全局构造器与命名空间引用
	wasmJSGlobals wasmJSGlobalCache
	// wasmCheckpointPoolMu 保护可复用取消检查点回调池的并发借还
	wasmCheckpointPoolMu sync.Mutex
	// wasmCheckpointPool 保存空闲可复用的取消检查点js.Func槽位
	wasmCheckpointPool []*wasmCheckpointCallback
)

// platformValue 浏览器参数值
type platformValue = js.Value

// wasmJSGlobalCache 缓存不可变浏览器全局构造器与命名空间引用，避免高频跨界属性查找
type wasmJSGlobalCache struct {
	object        js.Value
	uint8Array    js.Value
	int32Array    js.Value
	arrayBuffer   js.Value
	sabCtor       js.Value
	atomics       js.Value
	promise       js.Value
	errCtor       js.Value
	array         js.Value
	json          js.Value
	hasInt32Array bool
	hasSAB        bool
	hasAtomics    bool
}

// wasmCheckpointCallback 封装可跨请求复用的浏览器取消检查点回调与完成Channel
type wasmCheckpointCallback struct {
	done       chan error
	mu         sync.Mutex
	active     bool
	inFlight   bool
	retired    bool
	graceTimer *time.Timer
	callback   js.Func
}

// wasmFrameSegment 保存可直接零拷贝写入连续帧尾部的字节或字符串片段
type wasmFrameSegment struct {
	data []byte
	str  string
}

// wasmEngines 管理共享运行时的独立浏览器业务会话
type wasmEngines struct {
	registry *wasmEngineRegistry
}

// wasmEngineRegistry 并发安全地管理按标识隔离的浏览器业务会话槽位
type wasmEngineRegistry struct {
	mu      sync.Mutex
	runtime *ofdgo.Runtime
	slots   map[string]*wasmEngineSlot
}

// wasmQueuedRequest 保存单个排队或执行中WASM请求的唯一取消句柄
type wasmQueuedRequest struct {
	cancel context.CancelFunc
}

// wasmEngineSlot 为单个浏览器业务会话提供串行门控与安全关闭保护
type wasmEngineSlot struct {
	engine     *businessEngine
	gate       chan struct{}
	done       chan struct{}
	mu         sync.Mutex
	closed     bool
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	cancelCtx  context.CancelFunc
	closeErr   error
	queuedMu   sync.Mutex
	queued     map[string]*wasmQueuedRequest
}

// wasmFrameBlob 记录单块二进制帧中单个尾部切片的相对偏移与目标元数据引用
type wasmFrameBlob struct {
	data   []byte
	relOff int
	target map[string]any
}

// init 在WASM构建下注册支持Promise背压等待与安全取消的拼拆单文件流式回调分派器
func init() {
	toolOnFileInvoker = invokeToolOnFileWASM
}

// RunWASM 注册浏览器WASM接口并阻塞运行
func RunWASM() {
	runtime, err := ofdgo.NewRuntime(ofdgo.RuntimeOptions{Parallelism: 1, MemoryLimit: 64 << 20, CacheBytes: 48 << 20, SnapshotBytes: 32 << 20})
	if err != nil {
		panic(err)
	}
	engines := &wasmEngines{registry: newWasmEngineRegistry(runtime)}
	registerCallback("ofdgoEngineOpen", engines.open)
	registerAsyncCallback("ofdgoEngineCall", engines.prepareCall)
	registerCallback("ofdgoEngineCancel", engines.cancel)
	registerCallback("ofdgoEngineClose", engines.close)
	registerMemoryCallback("ofdgoEngineMemory")
	select {}
}

// invokeToolOnFileWASM 在WASM下将单文件载荷交给JS的onFile回调，支持同步函数与Promise背压等待及上下文取消
// 入参: ctx 取消上下文, fn 浏览器onFile回调, name 文件名, ext 扩展名, mime 媒体类型, data 文件字节, index 零基序号, total 总数
// 返回: error 回调或取消错误
func invokeToolOnFileWASM(ctx context.Context, fn js.Value, name, ext, mime string, data []byte, index, total int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g := jsGlobals()
	obj := g.object.New()
	obj.Set("name", name)
	obj.Set("extension", ext)
	obj.Set("mime", mime)
	obj.Set("bytes", bytesToJS(data))
	obj.Set("size", len(data))
	obj.Set("index", index)
	obj.Set("total", total)
	res, err := invokePlatform(fn, obj)
	if err != nil {
		return err
	}
	if isNilValue(res) || (res.Type() != js.TypeObject && res.Type() != js.TypeFunction) {
		return nil
	}
	thenVal := res.Get("then")
	if isNilValue(thenVal) || thenVal.Type() != js.TypeFunction {
		return nil
	}
	done := make(chan error, 1)
	var stateMu sync.Mutex
	var inFlight bool
	var doneWaiting bool
	var released bool
	var graceTimer *time.Timer
	var onResolve js.Func
	var onReject js.Func
	releaseLocked := func() {
		if released || !doneWaiting || inFlight {
			return
		}
		released = true
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
		}
		onResolve.Release()
		onReject.Release()
	}
	var once sync.Once
	finish := func(cbErr error) {
		once.Do(func() { done <- cbErr })
	}
	onResolve = js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		if released {
			stateMu.Unlock()
			return nil
		}
		inFlight = false
		releaseLocked()
		stateMu.Unlock()
		finish(nil)
		return nil
	})
	onReject = js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		if released {
			stateMu.Unlock()
			return nil
		}
		stateMu.Unlock()
		var rejErr error
		if len(args) > 0 && !isNilValue(args[0]) {
			if args[0].Type() == js.TypeObject {
				name := ""
				if nameVal := args[0].Get("name"); nameVal.Type() == js.TypeString {
					name = nameVal.String()
				}
				msg := ""
				if msgVal := args[0].Get("message"); msgVal.Type() == js.TypeString {
					msg = msgVal.String()
				}
				if name == "AbortError" || msg == "canceled" {
					rejErr = context.Canceled
				} else if msg != "" {
					rejErr = fmt.Errorf("%s", msg)
				}
			} else if args[0].Type() == js.TypeString && args[0].String() != "" {
				if args[0].String() == "canceled" {
					rejErr = context.Canceled
				} else {
					rejErr = fmt.Errorf("%s", args[0].String())
				}
			}
		}
		if rejErr == nil {
			rejErr = fmt.Errorf("流式写入回调失败")
		}
		stateMu.Lock()
		inFlight = false
		releaseLocked()
		stateMu.Unlock()
		finish(rejErr)
		return nil
	})
	stateMu.Lock()
	inFlight = true
	stateMu.Unlock()
	if _, thenErr := invokePlatform(thenVal.Call("bind", res), onResolve, onReject); thenErr != nil {
		stateMu.Lock()
		inFlight = false
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return thenErr
	}
	select {
	case cbErr := <-done:
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return cbErr
	case <-ctx.Done():
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		if !released {
			graceTimer = time.AfterFunc(wasmCallbackReleaseGrace, func() {
				stateMu.Lock()
				if !released {
					released = true
					graceTimer = nil
					onResolve.Release()
					onReject.Release()
				}
				stateMu.Unlock()
			})
		}
		stateMu.Unlock()
		return ctx.Err()
	}
}

// awaitExport 等待浏览器处理导出检查点，支持Context取消与异常恢复并安全延迟释放js.Func
// 入参: ctx 取消Context, fn 浏览器回调, args 回调参数
// 返回: error 写入错误或取消原因
func awaitExport(ctx context.Context, fn js.Value, args ...any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	var stateMu sync.Mutex
	var inFlight bool
	var doneWaiting bool
	var released bool
	var graceTimer *time.Timer
	var callback js.Func
	releaseLocked := func() {
		if released || !doneWaiting || inFlight {
			return
		}
		released = true
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
		}
		callback.Release()
	}
	var once sync.Once
	finish := func(err error) {
		once.Do(func() { done <- err })
	}
	callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		if released {
			stateMu.Unlock()
			return nil
		}
		stateMu.Unlock()
		var err error
		defer func() {
			if failure := recover(); failure != nil {
				err = fmt.Errorf("%v", failure)
			}
			stateMu.Lock()
			inFlight = false
			releaseLocked()
			stateMu.Unlock()
			finish(err)
		}()
		if len(args) > 1 && args[1].Type() == js.TypeBoolean && args[1].Bool() {
			err = context.Canceled
		} else if len(args) > 0 && args[0].Type() == js.TypeString {
			if message := args[0].String(); message != "" {
				err = fmt.Errorf("%s", message)
			}
		}
		return nil
	})
	stateMu.Lock()
	inFlight = true
	stateMu.Unlock()
	_, invokeErr := invokePlatform(fn, append(args, callback)...)
	if invokeErr != nil {
		stateMu.Lock()
		inFlight = false
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return invokeErr
	}
	select {
	case err := <-done:
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return err
	case <-ctx.Done():
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		if !released {
			graceTimer = time.AfterFunc(wasmCallbackReleaseGrace, func() {
				stateMu.Lock()
				if !released {
					released = true
					graceTimer = nil
					callback.Release()
				}
				stateMu.Unlock()
			})
		}
		stateMu.Unlock()
		return ctx.Err()
	}
}

// jsGlobals 惰性初始化并返回缓存的不可变浏览器全局构造器与命名空间引用
// 返回: *wasmJSGlobalCache 缓存引用
func jsGlobals() *wasmJSGlobalCache {
	wasmJSGlobalsOnce.Do(func() {
		g := js.Global()
		wasmJSGlobals = wasmJSGlobalCache{
			object:      g.Get("Object"),
			uint8Array:  g.Get("Uint8Array"),
			int32Array:  g.Get("Int32Array"),
			arrayBuffer: g.Get("ArrayBuffer"),
			sabCtor:     g.Get("SharedArrayBuffer"),
			atomics:     g.Get("Atomics"),
			promise:     g.Get("Promise"),
			errCtor:     g.Get("Error"),
			array:       g.Get("Array"),
			json:        g.Get("JSON"),
		}
		wasmJSGlobals.hasInt32Array = !isNilValue(wasmJSGlobals.int32Array)
		wasmJSGlobals.hasSAB = !isNilValue(wasmJSGlobals.sabCtor) && wasmJSGlobals.sabCtor.Type() == js.TypeFunction
		wasmJSGlobals.hasAtomics = !isNilValue(wasmJSGlobals.atomics) && wasmJSGlobals.atomics.Type() == js.TypeObject
	})
	return &wasmJSGlobals
}

// acquireWASMFrameBuf 借用或按需分配至少可容纳size字节的页面帧输出切片
// 入参: size 所需帧字节数
// 返回: *[]byte 切片指针
func acquireWASMFrameBuf(size int) *[]byte {
	if raw := wasmFrameBufPool.Get(); raw != nil {
		buf := raw.(*[]byte)
		if cap(*buf) >= size {
			*buf = (*buf)[:size]
			return buf
		}
	}
	b := make([]byte, size)
	return &b
}

// releaseWASMFrameBuf 将容量在预算内的页面帧输出切片归还对象池
// 入参: buf 切片指针
func releaseWASMFrameBuf(buf *[]byte) {
	if buf == nil || cap(*buf) > wasmMaxPooledFrameBuf {
		return
	}
	*buf = (*buf)[:0]
	wasmFrameBufPool.Put(buf)
}

// acquireWASMCheckpointCallback 从复用池借用或创建单个取消检查点回调槽位
// 返回: *wasmCheckpointCallback 已激活的回调槽位
func acquireWASMCheckpointCallback() *wasmCheckpointCallback {
	for {
		wasmCheckpointPoolMu.Lock()
		n := len(wasmCheckpointPool)
		if n == 0 {
			wasmCheckpointPoolMu.Unlock()
			break
		}
		slot := wasmCheckpointPool[n-1]
		wasmCheckpointPool[n-1] = nil
		wasmCheckpointPool = wasmCheckpointPool[:n-1]
		wasmCheckpointPoolMu.Unlock()
		slot.mu.Lock()
		if slot.retired {
			slot.mu.Unlock()
			continue
		}
		slot.active = true
		slot.inFlight = false
		slot.mu.Unlock()
		select {
		case <-slot.done:
		default:
		}
		return slot
	}
	slot := &wasmCheckpointCallback{done: make(chan error, 1), active: true}
	slot.callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		slot.mu.Lock()
		if slot.retired || !slot.active {
			slot.inFlight = false
			if !slot.retired {
				slot.retired = true
				if slot.graceTimer != nil {
					slot.graceTimer.Stop()
					slot.graceTimer = nil
				}
				slot.callback.Release()
			}
			slot.mu.Unlock()
			return nil
		}
		slot.mu.Unlock()
		var err error
		defer func() {
			if failure := recover(); failure != nil {
				err = fmt.Errorf("%v", failure)
			}
			slot.mu.Lock()
			slot.inFlight = false
			active := slot.active
			if !slot.retired && !active {
				slot.retired = true
				if slot.graceTimer != nil {
					slot.graceTimer.Stop()
					slot.graceTimer = nil
				}
				slot.callback.Release()
			}
			slot.mu.Unlock()
			if active {
				select {
				case slot.done <- err:
				default:
				}
			}
		}()
		if len(args) > 1 && args[1].Type() == js.TypeBoolean && args[1].Bool() {
			err = context.Canceled
		} else if len(args) > 0 && args[0].Type() == js.TypeString {
			if message := args[0].String(); message != "" {
				err = fmt.Errorf("%s", message)
			}
		}
		return nil
	})
	return slot
}

// releaseWASMCheckpointCallback 归还空闲取消检查点回调槽位复用，存在在途异步回调时延迟释放防跨请求串扰
// 入参: slot 待释放或归还的回调槽位
func releaseWASMCheckpointCallback(slot *wasmCheckpointCallback) {
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.active = false
	if slot.retired {
		slot.mu.Unlock()
		return
	}
	if !slot.inFlight {
		slot.mu.Unlock()
		select {
		case <-slot.done:
		default:
		}
		wasmCheckpointPoolMu.Lock()
		if len(wasmCheckpointPool) < wasmMaxPooledCheckpointCallbacks {
			wasmCheckpointPool = append(wasmCheckpointPool, slot)
			wasmCheckpointPoolMu.Unlock()
			return
		}
		wasmCheckpointPoolMu.Unlock()
		slot.mu.Lock()
		if !slot.retired && !slot.active && !slot.inFlight {
			slot.retired = true
			slot.callback.Release()
		}
		slot.mu.Unlock()
		return
	}
	slot.graceTimer = time.AfterFunc(wasmCallbackReleaseGrace, func() {
		slot.mu.Lock()
		if !slot.retired && !slot.active {
			slot.retired = true
			slot.graceTimer = nil
			slot.callback.Release()
		}
		slot.mu.Unlock()
	})
	slot.mu.Unlock()
}

// rejectedPromise 构造携带异常信息的已拒绝Promise对象
// 入参: failure 捕获的异常值
// 返回: js.Value 已拒绝的Promise对象
func rejectedPromise(failure any) js.Value {
	message := fmt.Sprint(failure)
	if err, ok := failure.(error); ok {
		message = err.Error()
	}
	g := jsGlobals()
	return g.promise.Call("reject", g.errCtor.New(message))
}

// encodeWASMResult 编码WASM接口返回结果，超过32KiB时直接返回Uint8Array包装对象避免字符串与UTF-8二次拷贝
// 入参: result 返回结果
// 返回: any JSON字符串或携带__rawResultBytes的JS对象
func encodeWASMResult(result apiResult) any {
	data := encodeResultBytes(result)
	if len(data) > wasmRawResultMinBytes {
		out := jsGlobals().object.New()
		out.Set("__rawResultBytes", bytesToJS(data))
		return out
	}
	return string(data)
}

// registerMemoryCallback 注册同步内存统计回调，返回真实HeapInuse等运行时堆活跃指标
// 入参: name 全局回调名称
func registerMemoryCallback(name string) {
	cb := js.FuncOf(func(this js.Value, args []js.Value) (result any) {
		defer func() {
			if recover() != nil {
				result = js.Null()
			}
		}()
		stats := readMemoryStats()
		out := jsGlobals().object.New()
		out.Set("heapInuse", float64(stats.HeapInuse))
		out.Set("heapAlloc", float64(stats.HeapAlloc))
		out.Set("heapSys", float64(stats.HeapSys))
		out.Set("sys", float64(stats.Sys))
		return out
	})
	js.Global().Set(name, cb)
}

// registerCallback 注册浏览器回调函数
// 入参: name 回调名称, fn 回调函数
func registerCallback(name string, fn func([]js.Value) (any, error)) {
	cb := js.FuncOf(func(this js.Value, args []js.Value) (result any) {
		defer func() {
			if failure := recover(); failure != nil {
				result = encodeWASMResult(failureResult(fmt.Errorf("%v", failure)))
			}
		}()
		return callbackResult(fn, args)
	})
	js.Global().Set(name, cb)
}

// registerAsyncCallback 注册异步回调，先同步完成原子状态交接再让出事件循环执行业务
// 入参: name 回调名称, prepare 同步准备回调，返回异步执行函数或立即错误
func registerAsyncCallback(name string, prepare func([]js.Value) (func() (any, error), error)) {
	g := jsGlobals()
	cb := js.FuncOf(func(this js.Value, args []js.Value) (result any) {
		defer func() {
			if failure := recover(); failure != nil {
				result = rejectedPromise(failure)
			}
		}()
		run, err := prepare(args)
		executor := js.FuncOf(func(this js.Value, callbacks []js.Value) any {
			resolve, reject := callbacks[0], callbacks[1]
			defer func() {
				if failure := recover(); failure != nil {
					reject.Invoke(g.errCtor.New(fmt.Sprint(failure)))
				}
			}()
			if err != nil {
				resolve.Invoke(encodeWASMResult(failureResult(err)))
				return nil
			}
			go func() {
				defer func() {
					if failure := recover(); failure != nil {
						reject.Invoke(g.errCtor.New(fmt.Sprint(failure)))
					}
				}()
				resolve.Invoke(callbackResult(func([]js.Value) (any, error) { return run() }, nil))
			}()
			return nil
		})
		defer executor.Release()
		return g.promise.New(executor)
	})
	js.Global().Set(name, cb)
}

// callbackResult 转换浏览器接口结果
// 入参: fn 回调函数, args 回调参数
// 返回: any 浏览器结果
func callbackResult(fn func([]js.Value) (any, error), args []js.Value) any {
	data, err := (&businessEngine{}).safeCall(fn, args)
	if err != nil {
		result := failureResult(err)
		return encodeWASMResult(result)
	}
	if result, ok := data.(js.Value); ok {
		return result
	}
	return encodeWASMResult(apiResult{OK: true, Data: data})
}

// successResult 创建成功接口结果
// 入参: data 返回数据
// 返回: js.Value 接口结果
func successResult(data any) js.Value {
	result := jsGlobals().object.New()
	result.Set("ok", true)
	result.Set("data", data)
	return result
}

// marshalWASMJSON 序列化WASM页面JSON字段，遇非有限浮点自动规整后重试
// 入参: item 待序列化数据
// 返回: []byte JSON字节, error 序列化错误
func marshalWASMJSON(item any) ([]byte, error) {
	encoded, err := json.Marshal(item)
	if err == nil {
		return encoded, nil
	}
	return json.Marshal(sanitizeJSONFloats(item))
}

// wasmStringReadOnlyBytes 返回指向字符串底层内存的只读字节切片，严禁修改返回切片元素
// 入参: s 源字符串
// 返回: []byte 零拷贝只读字节视图
func wasmStringReadOnlyBytes(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// isWASMSVGSegmentSafe 判断WASM帧尾部SVG片段是否安全，支持零拷贝字节与字符串片段
// 入参: seg SVG片段
// 返回: bool 是否确认安全
func isWASMSVGSegmentSafe(seg wasmFrameSegment) bool {
	if len(seg.data) > 0 {
		return isWASMSVGBytesSafe(seg.data)
	}
	if len(seg.str) > 0 {
		return isWASMSVGBytesSafe(wasmStringReadOnlyBytes(seg.str))
	}
	return false
}

// successPageResult 对矢量页统一输出池化单块__frame零退化传输，仅位图直出走独立Uint8Array便于Transferable
// 入参: data 页面结果映射
// 返回: js.Value 打包后的浏览器响应对象
func successPageResult(data map[string]any) js.Value {
	g := jsGlobals()
	bitmapMode, _ := data["bitmapMode"].(bool)
	detachedBlobs, _ := data["__detachedBlobs"].(bool)
	if !bitmapMode {
		if _, isRenderPage := data["svg"]; isRenderPage {
			if frameBuf, err := encodeWASMPageFramePooled(data); err == nil {
				outData := g.object.New()
				outData.Set("__frame", bytesToJS(*frameBuf))
				releaseWASMFrameBuf(frameBuf)
				return successResult(outData)
			}
		}
	}
	outData := g.object.New()
	jsonBag := g.object.New()
	hasJSON := false
	svgSafe := false
	if trusted, _ := data["trustedSvg"].(bool); trusted {
		svgSafe = true
	}
	for key, item := range data {
		switch key {
		case "__detachedBlobs":
			continue
		case "bitmapBytes":
			if raw, ok := item.([]byte); ok {
				outData.Set("bitmapBytes", bytesToJS(raw))
			}
		case "text", "annotations":
			switch raw := item.(type) {
			case string:
				jsonBag.Set(key, bytesToJS(wasmStringReadOnlyBytes(raw)))
				hasJSON = true
			case []byte:
				jsonBag.Set(key, bytesToJS(raw))
				hasJSON = true
			default:
				encoded, err := marshalWASMJSON(item)
				if err != nil {
					if key == "text" {
						encoded = []byte("{}")
					} else {
						encoded = []byte("[]")
					}
				}
				jsonBag.Set(key, bytesToJS(encoded))
				hasJSON = true
			}
		case "objects", "links":
			if item != nil {
				encoded, err := marshalWASMJSON(item)
				if err != nil {
					encoded = []byte("[]")
				}
				jsonBag.Set(key, bytesToJS(encoded))
				hasJSON = true
			}
		case "svg":
			switch raw := item.(type) {
			case []byte:
				if !svgSafe && isWASMSVGBytesSafe(raw) {
					svgSafe = true
				}
				if detachedBlobs || len(raw) >= wasmInlineSVGMaxBytes {
					outData.Set("__svgBytes", bytesToJS(raw))
				} else {
					outData.Set(key, string(raw))
				}
			case string:
				rawView := wasmStringReadOnlyBytes(raw)
				if !svgSafe && isWASMSVGBytesSafe(rawView) {
					svgSafe = true
				}
				if detachedBlobs || len(raw) >= wasmInlineSVGMaxBytes {
					outData.Set("__svgBytes", bytesToJS(rawView))
				} else {
					outData.Set(key, raw)
				}
			default:
				outData.Set(key, item)
			}
		case "fonts":
			if list, ok := item.([]any); ok {
				jsList := g.array.New(len(list))
				for i, entry := range list {
					if font, ok := entry.(map[string]any); ok {
						obj := g.object.New()
						for fk, fv := range font {
							if fk == "data" {
								if raw, isBytes := fv.([]byte); isBytes {
									obj.Set("data", bytesToJS(raw))
									obj.Set("size", len(raw))
									continue
								}
							}
							obj.Set(fk, fv)
						}
						jsList.SetIndex(i, obj)
					} else {
						jsList.SetIndex(i, entry)
					}
				}
				outData.Set(key, jsList)
			} else {
				outData.Set(key, item)
			}
		case "images":
			if list, ok := item.([]any); ok {
				jsList := g.array.New(len(list))
				for i, entry := range list {
					if img, ok := entry.(map[string]any); ok {
						obj := g.object.New()
						for ik, iv := range img {
							if ik == "bytes" {
								if raw, isBytes := iv.([]byte); isBytes {
									obj.Set("bytes", bytesToJS(raw))
									obj.Set("size", len(raw))
									continue
								}
							}
							obj.Set(ik, iv)
						}
						jsList.SetIndex(i, obj)
					} else {
						jsList.SetIndex(i, entry)
					}
				}
				outData.Set(key, jsList)
			} else {
				outData.Set(key, item)
			}
		case "usedFonts":
			switch list := item.(type) {
			case []string:
				jsList := g.array.New(len(list))
				for i, name := range list {
					jsList.SetIndex(i, name)
				}
				outData.Set(key, jsList)
			case []any:
				jsList := g.array.New(len(list))
				for i, entry := range list {
					jsList.SetIndex(i, entry)
				}
				outData.Set(key, jsList)
			}
		default:
			outData.Set(key, item)
		}
	}
	if svgSafe {
		outData.Set("svgSafe", true)
	}
	if detachedBlobs {
		outData.Set("detachedBlobs", true)
	}
	if hasJSON {
		outData.Set("__json", jsonBag)
	}
	return successResult(outData)
}

// wasmCheckpointKey 提取可选的浏览器请求取消标识
// 入参: checkpoint 检查点函数或轻量取消对象
// 返回: string 请求标识，未提供时返回空字符串
func wasmCheckpointKey(checkpoint js.Value) string {
	if isNilValue(checkpoint) || checkpoint.Type() != js.TypeObject {
		return ""
	}
	idVal := checkpoint.Get("id")
	if isNilValue(idVal) {
		return ""
	}
	switch idVal.Type() {
	case js.TypeString:
		return idVal.String()
	case js.TypeNumber:
		return fmt.Sprintf("%.0f", idVal.Float())
	}
	return ""
}

// newPlatformCheckpoint 为WASM构造Uint8Array/Int32Array/SharedArrayBuffer零分配取消检查或池化复用的js.FuncOf检查器
// 入参: checkpoint 浏览器取消检查回调、取消标记视图或含flag的对象
// 返回: func() error 检查函数, func() 释放或归还回调资源的清理函数
func newPlatformCheckpoint(checkpoint js.Value) (func() error, func()) {
	if isNilValue(checkpoint) {
		return nil, nil
	}
	g := jsGlobals()
	var flagVal js.Value
	var flagIsInt32 bool
	var flagUseAtomics bool
	var forceYield bool
	var fnVal js.Value
	bindFlag := func(candidate js.Value) bool {
		if isNilValue(candidate) || candidate.Type() != js.TypeObject {
			return false
		}
		if g.hasSAB && candidate.InstanceOf(g.sabCtor) {
			if candidate.Get("byteLength").Int() >= 4 {
				flagVal = g.int32Array.New(candidate)
				flagIsInt32 = true
			} else {
				flagVal = g.uint8Array.New(candidate)
			}
			flagUseAtomics = g.hasAtomics
			return true
		}
		if g.hasInt32Array && candidate.InstanceOf(g.int32Array) {
			flagVal = candidate
			flagIsInt32 = true
			if g.hasSAB && g.hasAtomics {
				if buf := candidate.Get("buffer"); !isNilValue(buf) && buf.InstanceOf(g.sabCtor) {
					flagUseAtomics = true
				}
			}
			return true
		}
		if candidate.InstanceOf(g.uint8Array) {
			flagVal = candidate
			if g.hasSAB && g.hasAtomics {
				if buf := candidate.Get("buffer"); !isNilValue(buf) && buf.InstanceOf(g.sabCtor) {
					flagUseAtomics = true
				}
			}
			return true
		}
		return false
	}
	if checkpoint.Type() == js.TypeFunction {
		fnVal = checkpoint
	} else if checkpoint.Type() == js.TypeObject {
		if fy := checkpoint.Get("forceYield"); !isNilValue(fy) && fy.Type() == js.TypeBoolean {
			forceYield = fy.Bool()
		}
		if !bindFlag(checkpoint) {
			bindFlag(checkpoint.Get("flag"))
			if candidate := checkpoint.Get("yield"); !isNilValue(candidate) && candidate.Type() == js.TypeFunction {
				fnVal = candidate
			} else if candidate := checkpoint.Get("checkpoint"); !isNilValue(candidate) && candidate.Type() == js.TypeFunction {
				fnVal = candidate
			}
		}
	}
	hasFlag := !isNilValue(flagVal)
	hasFn := !isNilValue(fnVal)
	if !hasFlag && !hasFn {
		return nil, nil
	}
	var flagBuf [1]byte
	checkFlag := func() error {
		if !hasFlag {
			return nil
		}
		if flagUseAtomics {
			if flagVal.Length() > 0 && g.atomics.Call("load", flagVal, 0).Int() != 0 {
				return context.Canceled
			}
			return nil
		}
		if flagIsInt32 {
			if flagVal.Length() > 0 && flagVal.Index(0).Int() != 0 {
				return context.Canceled
			}
			return nil
		}
		if js.CopyBytesToGo(flagBuf[:], flagVal) > 0 && flagBuf[0] != 0 {
			return context.Canceled
		}
		return nil
	}
	if (flagUseAtomics && !forceYield) || !hasFn {
		return checkFlag, nil
	}
	slot := acquireWASMCheckpointCallback()
	stopCh := make(chan struct{})
	var callMu sync.Mutex
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(stopCh)
			releaseWASMCheckpointCallback(slot)
		})
	}
	check := func() error {
		if err := checkFlag(); err != nil {
			return err
		}
		callMu.Lock()
		defer callMu.Unlock()
		if err := checkFlag(); err != nil {
			return err
		}
		slot.mu.Lock()
		if !slot.active || slot.retired {
			slot.mu.Unlock()
			return context.Canceled
		}
		select {
		case <-slot.done:
		default:
		}
		slot.inFlight = true
		slot.mu.Unlock()
		_, invokeErr := invokePlatform(fnVal, slot.callback)
		if invokeErr != nil {
			slot.mu.Lock()
			slot.inFlight = false
			slot.mu.Unlock()
			return invokeErr
		}
		select {
		case err := <-slot.done:
			return err
		case <-stopCh:
			return context.Canceled
		}
	}
	return check, release
}

// bytesToJS 将字节数据转换为Uint8Array
// 入参: data 字节数据
// 返回: js.Value Uint8Array对象
func bytesToJS(data []byte) js.Value {
	value := jsGlobals().uint8Array.New(len(data))
	js.CopyBytesToJS(value, data)
	return value
}

// platformNull 返回空参数
// 返回: platformValue 空参数值
func platformNull() platformValue { return js.Null() }

// isArrayValue 判断浏览器参数是否为JS数组
// 入参: v 浏览器参数值
// 返回: bool 是否为数组
func isArrayValue(v platformValue) bool {
	if isNilValue(v) {
		return false
	}
	return jsGlobals().array.Call("isArray", v).Bool()
}

// platformCopyBytes 复制浏览器字节
// 入参: dst 目标切片, src 浏览器字节对象
// 返回: int 复制字节数
func platformCopyBytes(dst []byte, src platformValue) int { return js.CopyBytesToGo(dst, src) }

// invokePlatform 调用浏览器函数并捕获异常转为错误
// 入参: fn 浏览器函数值, args 调用参数
// 返回: platformValue 回调返回值, error 调用错误
func invokePlatform(fn platformValue, args ...any) (result platformValue, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			result = platformNull()
			if failureErr, ok := failure.(error); ok {
				err = failureErr
			} else {
				err = fmt.Errorf("%v", failure)
			}
		}
	}()
	return fn.Invoke(args...), nil
}

// platformJSON 编码小参数
// 入参: v 浏览器参数值
// 返回: string JSON字符串
func platformJSON(v platformValue) string {
	return jsGlobals().json.Call("stringify", v).String()
}

// platformParseJSON 解析结构参数
// 入参: data JSON字节
// 返回: map[string]any 解析后的键值结构
func platformParseJSON(data []byte) map[string]any {
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		panic(err)
	}
	return result
}

// platformValueFromJSON 将JSON文本解析为浏览器原生platformValue供统一批处理引擎消费
// 入参: raw JSON文本
// 返回: platformValue 解析后的JS值, error 解析错误
func platformValueFromJSON(raw string) (platformValue, error) {
	return invokePlatform(jsGlobals().json.Get("parse"), raw)
}

// newWasmEngineRegistry 创建浏览器业务会话注册表
// 入参: runtime 共享运行时实例
// 返回: *wasmEngineRegistry 会话注册表
func newWasmEngineRegistry(runtime *ofdgo.Runtime) *wasmEngineRegistry {
	return &wasmEngineRegistry{runtime: runtime, slots: make(map[string]*wasmEngineSlot)}
}

// acquireWASMJSONBuf 从对象池借用并重置临时JSON编码缓冲
// 返回: *bytes.Buffer 已清空的字节缓冲
func acquireWASMJSONBuf() *bytes.Buffer {
	buf := wasmJSONBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// releaseWASMJSONBuf 将容量在预算内的临时JSON编码缓冲归还对象池
// 入参: buf 待归还字节缓冲
func releaseWASMJSONBuf(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > wasmMaxPooledJSONBuf {
		return
	}
	buf.Reset()
	wasmJSONBufPool.Put(buf)
}

// encodeNoEscapeWASMJSONTo 以无HTML转义方式向目标缓冲编码JSON，遇非有限浮点自动规整后重试
// 入参: buf 目标字节缓冲, value 待编码对象
// 返回: []byte 指向buf底层内存的紧凑JSON切片, error 编码错误
func encodeNoEscapeWASMJSONTo(buf *bytes.Buffer, value any) ([]byte, error) {
	buf.Reset()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		buf.Reset()
		enc = json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		if retryErr := enc.Encode(sanitizeJSONFloats(value)); retryErr != nil {
			return nil, retryErr
		}
	}
	raw := buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	return raw, nil
}

// wasmSegmentLen 返回连续帧尾部片段的字节长度
// 入参: seg 片段对象
// 返回: int 字节长度
func wasmSegmentLen(seg wasmFrameSegment) int {
	if len(seg.data) > 0 {
		return len(seg.data)
	}
	return len(seg.str)
}

// copyWASMSegment 将字节或字符串片段零中间分配直拷至目标帧切片
// 入参: dst 目标帧位置切片, seg 待写入片段
// 返回: int 写入字节数
func copyWASMSegment(dst []byte, seg wasmFrameSegment) int {
	if len(seg.data) > 0 {
		return copy(dst, seg.data)
	}
	return copy(dst, seg.str)
}

// wasmJSONSegmentValue 将页面文本、注解、对象或链接字段转换为零中间拷贝的帧尾部段
// 入参: value 字段原始值, fallback 空值回退JSON字符串, ownedBufs 栈上池化缓冲归还数组指针, ownedCount 已借用缓冲数量指针
// 返回: wasmFrameSegment 尾部段引用, error 编码错误
func wasmJSONSegmentValue(value any, fallback string, ownedBufs *[4]*bytes.Buffer, ownedCount *int) (wasmFrameSegment, error) {
	switch raw := value.(type) {
	case nil:
		return wasmFrameSegment{str: fallback}, nil
	case json.RawMessage:
		if len(raw) == 0 {
			return wasmFrameSegment{str: fallback}, nil
		}
		return wasmFrameSegment{data: raw}, nil
	case []byte:
		if len(raw) == 0 {
			return wasmFrameSegment{str: fallback}, nil
		}
		return wasmFrameSegment{data: raw}, nil
	case string:
		if len(raw) == 0 {
			return wasmFrameSegment{str: fallback}, nil
		}
		return wasmFrameSegment{str: raw}, nil
	case []any:
		if len(raw) == 0 {
			return wasmFrameSegment{str: fallback}, nil
		}
	}
	buf := acquireWASMJSONBuf()
	raw, err := encodeNoEscapeWASMJSONTo(buf, value)
	if err != nil {
		releaseWASMJSONBuf(buf)
		return wasmFrameSegment{}, err
	}
	ownedBufs[*ownedCount] = buf
	*ownedCount++
	return wasmFrameSegment{data: raw}, nil
}

// encodeWASMPageFramePooled 使用池化输出切片将ofdgoRenderPage结果打包为单块连续二进制帧，供bytesToJS后立即归还
// 入参: data 页面渲染原始映射
// 返回: *[]byte 池化连续二进制帧切片指针, error 编码错误
func encodeWASMPageFramePooled(data map[string]any) (*[]byte, error) {
	return encodeWASMPageFrameCore(data, true)
}

// encodeWASMPageFrameCore 执行WASM页面帧零中间拷贝打包，按pooled决定从对象池借用或独立分配输出切片
// 入参: data 页面渲染原始映射, pooled 是否借用池化输出切片
// 返回: *[]byte 帧切片指针, error 编码错误
func encodeWASMPageFrameCore(data map[string]any, pooled bool) (*[]byte, error) {
	var pooledBufs [4]*bytes.Buffer
	pooledCount := 0
	defer func() {
		for i := range pooledCount {
			releaseWASMJSONBuf(pooledBufs[i])
		}
	}()
	var svgSeg wasmFrameSegment
	var textSeg wasmFrameSegment
	var annotationsSeg wasmFrameSegment
	var objectsSeg wasmFrameSegment
	var linksSeg wasmFrameSegment
	hasText := false
	hasAnnotations := false
	hasObjects := false
	hasLinks := false
	meta := make(map[string]any, len(data)+12)
	var fontBlobs []wasmFrameBlob
	var imageBlobs []wasmFrameBlob
	for key, item := range data {
		switch key {
		case "svg":
			switch v := item.(type) {
			case []byte:
				svgSeg = wasmFrameSegment{data: v}
			case string:
				svgSeg = wasmFrameSegment{str: v}
			}
		case "text":
			var err error
			textSeg, err = wasmJSONSegmentValue(item, "{}", &pooledBufs, &pooledCount)
			if err != nil {
				return nil, err
			}
			hasText = true
		case "annotations":
			var err error
			annotationsSeg, err = wasmJSONSegmentValue(item, "[]", &pooledBufs, &pooledCount)
			if err != nil {
				return nil, err
			}
			hasAnnotations = true
		case "objects":
			if item == nil {
				continue
			}
			var err error
			objectsSeg, err = wasmJSONSegmentValue(item, "[]", &pooledBufs, &pooledCount)
			if err != nil {
				return nil, err
			}
			hasObjects = true
		case "links":
			var err error
			linksSeg, err = wasmJSONSegmentValue(item, "[]", &pooledBufs, &pooledCount)
			if err != nil {
				return nil, err
			}
			hasLinks = true
		case "fonts":
			if list, ok := item.([]any); ok {
				fontEntries := make([]map[string]any, 0, len(list))
				for _, entry := range list {
					src, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					dst := make(map[string]any, len(src)+2)
					var rawData []byte
					for fk, fv := range src {
						if fk == "data" {
							if b, isBytes := fv.([]byte); isBytes {
								rawData = b
							}
							continue
						}
						dst[fk] = fv
					}
					if len(rawData) > 0 {
						fontBlobs = append(fontBlobs, wasmFrameBlob{data: rawData, target: dst})
					}
					fontEntries = append(fontEntries, dst)
				}
				meta[key] = fontEntries
			}
		case "images":
			if list, ok := item.([]any); ok {
				imageEntries := make([]map[string]any, 0, len(list))
				for _, entry := range list {
					src, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					dst := make(map[string]any, len(src)+2)
					var rawBytes []byte
					for ik, iv := range src {
						if ik == "bytes" {
							if b, isBytes := iv.([]byte); isBytes {
								rawBytes = b
							}
							continue
						}
						dst[ik] = iv
					}
					if len(rawBytes) > 0 {
						imageBlobs = append(imageBlobs, wasmFrameBlob{data: rawBytes, target: dst})
					}
					imageEntries = append(imageEntries, dst)
				}
				meta[key] = imageEntries
			}
		case "__detachedBlobs":
			continue
		default:
			meta[key] = item
		}
	}
	if trusted, _ := meta["trustedSvg"].(bool); trusted || isWASMSVGSegmentSafe(svgSeg) {
		meta["svgSafe"] = true
	}
	svgLen := wasmSegmentLen(svgSeg)
	cursor := svgLen
	meta["relativeOffsets"] = true
	meta["svgOffset"] = 0
	meta["svgLength"] = svgLen
	if hasText {
		textLen := wasmSegmentLen(textSeg)
		meta["textOffset"] = cursor
		meta["textLength"] = textLen
		cursor += textLen
	}
	if hasAnnotations {
		annLen := wasmSegmentLen(annotationsSeg)
		meta["annotationsOffset"] = cursor
		meta["annotationsLength"] = annLen
		cursor += annLen
	}
	if hasObjects {
		objLen := wasmSegmentLen(objectsSeg)
		meta["objectsOffset"] = cursor
		meta["objectsLength"] = objLen
		cursor += objLen
	}
	if hasLinks {
		linkLen := wasmSegmentLen(linksSeg)
		meta["linksOffset"] = cursor
		meta["linksLength"] = linkLen
		cursor += linkLen
	}
	for i := range fontBlobs {
		fontBlobs[i].relOff = cursor
		cursor += len(fontBlobs[i].data)
	}
	for i := range imageBlobs {
		imageBlobs[i].relOff = cursor
		cursor += len(imageBlobs[i].data)
	}
	tailTotal := cursor
	for i := range fontBlobs {
		fontBlobs[i].target["offset"] = fontBlobs[i].relOff
		fontBlobs[i].target["length"] = len(fontBlobs[i].data)
	}
	for i := range imageBlobs {
		imageBlobs[i].target["offset"] = imageBlobs[i].relOff
		imageBlobs[i].target["length"] = len(imageBlobs[i].data)
	}
	metaBuf := acquireWASMJSONBuf()
	defer releaseWASMJSONBuf(metaBuf)
	metaJSON, err := encodeNoEscapeWASMJSONTo(metaBuf, meta)
	if err != nil {
		return nil, err
	}
	if len(metaJSON) > math.MaxUint32 {
		return nil, fmt.Errorf("wasm frame metadata exceeds uint32 limit")
	}
	totalLen := 4 + len(metaJSON) + tailTotal
	var frameBuf *[]byte
	if pooled {
		frameBuf = acquireWASMFrameBuf(totalLen)
	} else {
		raw := make([]byte, totalLen)
		frameBuf = &raw
	}
	frame := *frameBuf
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metaJSON)))
	copy(frame[4:], metaJSON)
	pos := 4 + len(metaJSON)
	pos += copyWASMSegment(frame[pos:], svgSeg)
	if hasText {
		pos += copyWASMSegment(frame[pos:], textSeg)
	}
	if hasAnnotations {
		pos += copyWASMSegment(frame[pos:], annotationsSeg)
	}
	if hasObjects {
		pos += copyWASMSegment(frame[pos:], objectsSeg)
	}
	if hasLinks {
		pos += copyWASMSegment(frame[pos:], linksSeg)
	}
	for i := range fontBlobs {
		copy(frame[pos:], fontBlobs[i].data)
		pos += len(fontBlobs[i].data)
	}
	for i := range imageBlobs {
		copy(frame[pos:], imageBlobs[i].data)
		pos += len(imageBlobs[i].data)
	}
	return frameBuf, nil
}

// open 创建具有稳定标识的独立业务会话
// 入参: args 会话标识
// 返回: any 空结果, error 参数或会话错误
func (w *wasmEngines) open(args []js.Value) (any, error) {
	if len(args) != 1 || args[0].Type() != js.TypeString || args[0].String() == "" {
		return nil, fmt.Errorf("missing engine ID")
	}
	return nil, w.registry.open(args[0].String())
}

// prepareCall 在浏览器主线程同步校验会话并原子取出保存快照，再返回异步执行函数
// 入参: args 会话标识、命令、取消检查点及业务参数
// 返回: func() (any, error) 异步业务执行函数, error 同步校验错误
func (w *wasmEngines) prepareCall(args []js.Value) (func() (any, error), error) {
	if len(args) < 3 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeString {
		return nil, fmt.Errorf("missing engine ID or operation")
	}
	slot, err := w.registry.get(args[0].String())
	if err != nil {
		return nil, err
	}
	name := args[1].String()
	checkpoint := args[2]
	callArgs := append([]js.Value(nil), args[3:]...)
	if name == "ofdgoRenderPage" && len(callArgs) > 13 {
		callArgs = callArgs[:13]
	}
	if name == "ofdgoSaveSnapshot" {
		snapshot, runtime, _, sourceCert, sourcePwd, renderCfg, snapErr := slot.takeSaveSnapshot()
		if snapErr != nil {
			return nil, snapErr
		}
		reqCtx, cleanupReq := slot.registerRequest(wasmCheckpointKey(checkpoint))
		return func() (any, error) {
			defer cleanupReq()
			defer clear(sourcePwd)
			defer func() { _ = snapshot.Close() }()
			output := &businessEngine{
				runtime:                runtime,
				ctx:                    reqCtx,
				compatibility:          renderCfg.compatibility,
				saveSnapshotKeepPwd:    sourcePwd,
				saveSnapshotSourceCert: sourceCert,
				saveSnapshotRender:     renderCfg,
			}
			if !isNilValue(checkpoint) {
				operation := output.newOutputContext(checkpoint)
				defer operation.cancel()
				output.ctx = operation
			}
			if err := output.ctx.Err(); err != nil {
				return nil, err
			}
			return output.saveEditorWithOptions(snapshot, callArgs)
		}, nil
	}
	if slot.isClosed() {
		return nil, fmt.Errorf("engine is closed")
	}
	reqCtx, cleanupReq := slot.registerRequest(wasmCheckpointKey(checkpoint))
	return func() (any, error) {
		defer cleanupReq()
		return slot.runSerial(reqCtx, func(runCtx context.Context, e *businessEngine) (any, error) {
			return w.executeCall(runCtx, e, name, checkpoint, callArgs)
		})
	}, nil
}

// cancel 按会话标识与请求标识取消正在排队或执行中的WASM调用
// 入参: args 会话标识与请求标识
// 返回: any 是否命中取消, error 参数或会话错误
func (w *wasmEngines) cancel(args []js.Value) (any, error) {
	if len(args) < 2 || args[0].Type() != js.TypeString || args[0].String() == "" {
		return nil, fmt.Errorf("missing engine ID or request ID")
	}
	slot, err := w.registry.get(args[0].String())
	if err != nil {
		return false, nil
	}
	reqID := ""
	switch args[1].Type() {
	case js.TypeString:
		reqID = args[1].String()
	case js.TypeNumber:
		reqID = fmt.Sprintf("%.0f", args[1].Float())
	}
	return slot.cancelRequest(reqID), nil
}

// executeCall 按会话分派业务命令并统一绑定本次调用的取消Context
// 入参: runCtx 槽位活跃Context, e 业务引擎, name 命令名称, checkpoint 取消检查回调, callArgs 业务参数
// 返回: any 业务结果, error 调用错误
func (w *wasmEngines) executeCall(runCtx context.Context, e *businessEngine, name string, checkpoint js.Value, callArgs []js.Value) (any, error) {
	fn := e.businessCommands()[name]
	if fn == nil {
		return nil, fmt.Errorf("unknown operation: %s", name)
	}
	if err := e.checkDocument(name); err != nil {
		return nil, err
	}
	e.ctx = runCtx
	if !isNilValue(checkpoint) {
		operation := e.newOutputContext(checkpoint)
		defer operation.cancel()
		e.ctx = operation
	}
	ctx := e.ctx
	if e.currentSession != nil {
		e.currentSession.ctx = ctx
	}
	defer func() {
		if e.ctx == ctx {
			e.ctx = nil
		}
		if e.currentSession != nil {
			e.currentSession.ctx = nil
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cancelSource, err := e.prepareSource(name, callArgs)
	if err != nil {
		return nil, err
	}
	if cancelSource != nil {
		defer cancelSource()
	}
	return fn(callArgs)
}

// close 释放会话的文档、编辑器、导入、批量字体及剪贴板，不关闭共享运行时
// 入参: args 会话标识
// 返回: any 空结果, error 参数或关闭错误
func (w *wasmEngines) close(args []js.Value) (any, error) {
	if len(args) != 1 || args[0].Type() != js.TypeString || args[0].String() == "" {
		return nil, fmt.Errorf("missing engine ID")
	}
	return nil, w.registry.close(args[0].String())
}

// loadConversionFont 按需读取浏览器已授权字体，支持Context取消与异常恢复并安全延迟释放js.Func
// 入参: load 浏览器读取函数, name 字体文件名
// 返回: []byte 字体内容, error 读取错误或取消原因
func (e *businessEngine) loadConversionFont(load js.Value, name string) ([]byte, error) {
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type fontResult struct {
		data []byte
		err  error
	}
	done := make(chan fontResult, 1)
	var stateMu sync.Mutex
	var inFlight bool
	var doneWaiting bool
	var released bool
	var graceTimer *time.Timer
	var callback js.Func
	releaseLocked := func() {
		if released || !doneWaiting || inFlight {
			return
		}
		released = true
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
		}
		callback.Release()
	}
	var once sync.Once
	finish := func(data []byte, err error) {
		once.Do(func() { done <- fontResult{data: data, err: err} })
	}
	callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		if released {
			stateMu.Unlock()
			return nil
		}
		stateMu.Unlock()
		var data []byte
		var err error
		defer func() {
			if failure := recover(); failure != nil {
				data = nil
				err = fmt.Errorf("%v", failure)
			}
			stateMu.Lock()
			inFlight = false
			releaseLocked()
			stateMu.Unlock()
			finish(data, err)
		}()
		if len(args) > 2 && args[2].Type() == js.TypeBoolean && args[2].Bool() {
			err = context.Canceled
		} else if len(args) > 1 && args[1].Type() == js.TypeString && args[1].String() != "" {
			err = fmt.Errorf("%s", args[1].String())
		} else if len(args) > 0 {
			data, err = e.bytesFromJS(args[0])
		} else {
			err = fmt.Errorf("missing font data")
		}
		return nil
	})
	stateMu.Lock()
	inFlight = true
	stateMu.Unlock()
	_, invokeErr := invokePlatform(load, name, callback)
	if invokeErr != nil {
		stateMu.Lock()
		inFlight = false
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return nil, invokeErr
	}
	select {
	case res := <-done:
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		stateMu.Unlock()
		return res.data, res.err
	case <-ctx.Done():
		stateMu.Lock()
		doneWaiting = true
		releaseLocked()
		if !released {
			graceTimer = time.AfterFunc(wasmCallbackReleaseGrace, func() {
				stateMu.Lock()
				if !released {
					released = true
					graceTimer = nil
					callback.Release()
				}
				stateMu.Unlock()
			})
		}
		stateMu.Unlock()
		return nil, ctx.Err()
	}
}

// bytesFromJS 从浏览器值读取二进制数据
// 入参: value 浏览器值
// 返回: []byte 二进制数据, error 错误信息
func (e *businessEngine) bytesFromJS(value js.Value) ([]byte, error) {
	if isNilValue(value) {
		return nil, fmt.Errorf("missing binary data")
	}
	g := jsGlobals()
	if value.InstanceOf(g.arrayBuffer) {
		value = g.uint8Array.New(value)
	}
	if !value.InstanceOf(g.uint8Array) {
		return nil, fmt.Errorf("binary data must be Uint8Array or ArrayBuffer")
	}
	data := make([]byte, value.Get("byteLength").Int())
	if n := js.CopyBytesToGo(data, value); n != len(data) {
		return nil, fmt.Errorf("copied %d of %d bytes", n, len(data))
	}
	return data, nil
}

// inputFromValue 读取浏览器随机输入或二进制数据
// 入参: value 浏览器输入参数
// 返回: *ofdgo.Input 文档输入源, error 读取错误
func (e *businessEngine) inputFromValue(value platformValue) (*ofdgo.Input, error) {
	if value.Type() == platformTypeObject && !isNilValue(value) && value.Get("read").Type() == platformTypeFunction {
		sizeVal := value.Get("size")
		if sizeVal.Type() != platformTypeNumber {
			return nil, fmt.Errorf("invalid input size")
		}
		sizeF := sizeVal.Float()
		if math.IsNaN(sizeF) || math.IsInf(sizeF, 0) || sizeF < 0 || sizeF > float64(math.MaxInt64) {
			return nil, fmt.Errorf("invalid input size")
		}
		size := int64(sizeF)
		return ofdgo.NewInput(&browserReaderAt{read: value.Get("read"), size: size}, size)
	}
	data, err := e.bytesFromJS(value)
	if err != nil {
		return nil, err
	}
	return ofdgo.NewInput(bytes.NewReader(data), int64(len(data)))
}

// open 创建指定标识的独立业务会话槽位
// 入参: id 会话标识
// 返回: error 参数或重复创建错误
func (r *wasmEngineRegistry) open(id string) error {
	if id == "" {
		return fmt.Errorf("missing engine ID")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slots[id] != nil {
		return fmt.Errorf("engine already exists: %s", id)
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	r.slots[id] = &wasmEngineSlot{engine: &businessEngine{runtime: r.runtime}, gate: make(chan struct{}, 1), done: make(chan struct{}), lifeCtx: lifeCtx, lifeCancel: lifeCancel}
	return nil
}

// get 查询指定标识的业务会话槽位
// 入参: id 会话标识
// 返回: *wasmEngineSlot 会话槽位, error 未找到错误
func (r *wasmEngineRegistry) get(id string) (*wasmEngineSlot, error) {
	r.mu.Lock()
	slot := r.slots[id]
	r.mu.Unlock()
	if slot == nil {
		return nil, fmt.Errorf("unknown engine: %s", id)
	}
	return slot, nil
}

// close 移除并安全关闭指定标识的业务会话槽位
// 入参: id 会话标识
// 返回: error 关闭错误
func (r *wasmEngineRegistry) close(id string) error {
	if id == "" {
		return fmt.Errorf("missing engine ID")
	}
	r.mu.Lock()
	slot := r.slots[id]
	delete(r.slots, id)
	r.mu.Unlock()
	if slot == nil {
		return nil
	}
	return slot.close()
}

// isClosed 检查会话槽位是否已标记关闭
// 返回: bool 是否已关闭
func (s *wasmEngineSlot) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// takeSaveSnapshot 在不阻塞串行门控的前提下原子取出已准备的保存快照、加密状态、渲染配置与槽位生命周期上下文
// 返回: *ofdgo.Editor 保存快照, *ofdgo.Runtime 共享运行时, context.Context 槽位生命周期上下文, bool 是否为仅外部Office证书加密源, []byte 源口令副本, snapshotRenderConfig 渲染配置快照, error 状态或快照错误
func (s *wasmEngineSlot) takeSaveSnapshot() (*ofdgo.Editor, *ofdgo.Runtime, context.Context, bool, []byte, snapshotRenderConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.engine == nil {
		return nil, nil, nil, false, nil, snapshotRenderConfig{}, fmt.Errorf("engine is closed")
	}
	snapshot, sourceCert, sourcePwd, renderCfg := s.engine.takeSaveSnapshotWithMeta()
	if snapshot == nil {
		clear(sourcePwd)
		return nil, nil, nil, false, nil, snapshotRenderConfig{}, fmt.Errorf("save snapshot is not prepared")
	}
	lifeCtx := s.lifeCtx
	if lifeCtx == nil {
		lifeCtx = context.Background()
	}
	return snapshot, s.engine.runtime, lifeCtx, sourceCert, sourcePwd, renderCfg, nil
}

// runSerial 在串行门控保护下执行业务回调并绑定可随关闭立即取消的Context
// 入参: baseCtx 基础Context，nil使用后台Context, fn 业务执行回调
// 返回: any 执行结果, error 状态或业务错误
func (s *wasmEngineSlot) runSerial(baseCtx context.Context, fn func(context.Context, *businessEngine) (any, error)) (any, error) {
	if s.isClosed() {
		return nil, fmt.Errorf("engine is closed")
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err := baseCtx.Err(); err != nil {
		return nil, err
	}
	var lifeDone <-chan struct{}
	if s.lifeCtx != nil {
		lifeDone = s.lifeCtx.Done()
	}
	select {
	case s.gate <- struct{}{}:
	case <-lifeDone:
		return nil, fmt.Errorf("engine is closed")
	case <-baseCtx.Done():
		return nil, baseCtx.Err()
	}
	defer func() { <-s.gate }()
	s.mu.Lock()
	if s.closed || s.engine == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("engine is closed")
	}
	runCtx, cancel := context.WithCancel(baseCtx)
	s.cancelCtx = cancel
	engine := s.engine
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.cancelCtx = nil
		s.mu.Unlock()
		cancel()
	}()
	return fn(runCtx, engine)
}

// cancelActive 取消当前正在串行门控中执行的业务Context
func (s *wasmEngineSlot) cancelActive() {
	s.mu.Lock()
	cancel := s.cancelCtx
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// registerRequest 为单个排队或执行中的请求创建可按请求标识取消的Context
// 入参: requestID 请求标识
// 返回: context.Context 请求Context, func() 释放清理回调
func (s *wasmEngineSlot) registerRequest(requestID string) (context.Context, func()) {
	parent := s.lifeCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if requestID == "" {
		return ctx, cancel
	}
	entry := &wasmQueuedRequest{cancel: cancel}
	s.queuedMu.Lock()
	if s.queued == nil {
		s.queued = make(map[string]*wasmQueuedRequest)
	}
	prev := s.queued[requestID]
	s.queued[requestID] = entry
	s.queuedMu.Unlock()
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			s.queuedMu.Lock()
			if s.queued != nil && s.queued[requestID] == entry {
				delete(s.queued, requestID)
			}
			s.queuedMu.Unlock()
			cancel()
		})
	}
}

// cancelRequest 按请求标识立即取消排队中或执行中的业务请求
// 入参: requestID 请求标识
// 返回: bool 是否找到并取消对应请求
func (s *wasmEngineSlot) cancelRequest(requestID string) bool {
	if requestID == "" {
		return false
	}
	s.queuedMu.Lock()
	entry := s.queued[requestID]
	delete(s.queued, requestID)
	s.queuedMu.Unlock()
	if entry != nil && entry.cancel != nil {
		entry.cancel()
		return true
	}
	return false
}

// finishClose 在持有串行门控时释放底层业务资源并置空会话引擎引用
// 入参: engine 待清理的业务引擎
// 返回: error 资源关闭错误
func (s *wasmEngineSlot) finishClose(engine *businessEngine) error {
	defer func() {
		<-s.gate
		close(s.done)
	}()
	var err error
	if engine != nil {
		engine.releaseBatchFonts()
		_, _ = engine.discardPrint(nil)
		engine.closeSaveSnapshot()
		engine.clearPortableObjects()
		engine.clearSource()
		engine.clearImport()
		err = errors.Join(engine.closeCurrentEditor(), engine.currentSession.close())
		engine.currentSession = nil
		engine.pendingImport = nil
		engine.copiedObjects = nil
		engine.copiedStyle = nil
		engine.source = nil
		engine.sourceWarnings = nil
	}
	s.queuedMu.Lock()
	for key, entry := range s.queued {
		if entry != nil && entry.cancel != nil {
			entry.cancel()
		}
		delete(s.queued, key)
	}
	s.queuedMu.Unlock()
	s.mu.Lock()
	s.engine = nil
	s.closeErr = err
	s.mu.Unlock()
	return err
}

// close 标记关闭并取消当前活跃Context，空闲时同步释放，在途调用未结束时转后台异步回收
// 返回: error 同步释放错误，转后台清理时返回nil
func (s *wasmEngineSlot) close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	engine := s.engine
	lifeCancel := s.lifeCancel
	s.mu.Unlock()
	if lifeCancel != nil {
		lifeCancel()
	}
	s.cancelActive()
	select {
	case s.gate <- struct{}{}:
		return s.finishClose(engine)
	default:
		go func() {
			s.gate <- struct{}{}
			_ = s.finishClose(engine)
		}()
		return nil
	}
}
