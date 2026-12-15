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

//go:build js && wasm

package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"syscall/js"
	"time"

	"github.com/xiaoqidun/ofdgo"
)

// WASM单线程受限内存环境下收敛后的文档会话各类缓存预算上限，合计32MiB
const (
	sessionTextCacheBytes    = 4 << 20
	sessionSVGFontCacheBytes = 16 << 20
	sessionPageCacheBytes    = 8 << 20
	editorObjectCacheBytes   = 4 << 20
)

// wasmInlineSVGMaxBytes 定义WASM端内联SVG字符串的最大字节阈值，达到或超限时转为UTF-8字节数组零拷贝传输
const wasmInlineSVGMaxBytes = 16 << 10

// wasmCallbackReleaseGrace 定义取消后等待浏览器异步兜底回调的最大宽限时间
const wasmCallbackReleaseGrace = 5 * time.Second

// 浏览器JS参数类型常量
const (
	platformTypeNumber   = js.TypeNumber
	platformTypeString   = js.TypeString
	platformTypeBoolean  = js.TypeBoolean
	platformTypeObject   = js.TypeObject
	platformTypeFunction = js.TypeFunction
)

// platformValue 浏览器参数值
type platformValue = js.Value

// wasmEngines 管理共享运行时的独立浏览器业务会话
type wasmEngines struct {
	registry *wasmEngineRegistry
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

// rejectedPromise 构造携带异常信息的已拒绝Promise对象
// 入参: failure 捕获的异常值
// 返回: js.Value 已拒绝的Promise对象
func rejectedPromise(failure any) js.Value {
	message := fmt.Sprint(failure)
	if err, ok := failure.(error); ok {
		message = err.Error()
	}
	return js.Global().Get("Promise").Call("reject", js.Global().Get("Error").New(message))
}

// encodeWASMResult 编码WASM接口返回结果，超过32KiB时直接返回Uint8Array包装对象避免字符串与UTF-8二次拷贝
// 入参: result 返回结果
// 返回: any JSON字符串或携带__rawResultBytes的JS对象
func encodeWASMResult(result apiResult) any {
	data := encodeResultBytes(result)
	if len(data) > wasmRawResultMinBytes {
		out := js.Global().Get("Object").New()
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
		out := js.Global().Get("Object").New()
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
					reject.Invoke(js.Global().Get("Error").New(fmt.Sprint(failure)))
				}
			}()
			if err != nil {
				resolve.Invoke(encodeWASMResult(failureResult(err)))
				return nil
			}
			go func() {
				defer func() {
					if failure := recover(); failure != nil {
						reject.Invoke(js.Global().Get("Error").New(fmt.Sprint(failure)))
					}
				}()
				resolve.Invoke(callbackResult(func([]js.Value) (any, error) { return run() }, nil))
			}()
			return nil
		})
		defer executor.Release()
		return js.Global().Get("Promise").New(executor)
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
	result := js.Global().Get("Object").New()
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

// successPageResult 对页面渲染封装单块连续二进制__frame整页仅1次CopyBytesToJS，页面文本沿用批量JSON打包
// 入参: data 页面结果映射
// 返回: js.Value 打包后的浏览器响应对象
func successPageResult(data map[string]any) js.Value {
	if _, isRenderPage := data["svg"]; isRenderPage {
		if frame, err := encodeWASMPageFrame(data); err == nil {
			outData := js.Global().Get("Object").New()
			outData.Set("__frame", bytesToJS(frame))
			return successResult(outData)
		}
	}
	outData := js.Global().Get("Object").New()
	jsonBag := js.Global().Get("Object").New()
	hasJSON := false
	for key, item := range data {
		switch key {
		case "text", "annotations":
			switch raw := item.(type) {
			case string:
				jsonBag.Set(key, bytesToJS([]byte(raw)))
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
				if len(raw) >= wasmInlineSVGMaxBytes {
					outData.Set("__svgBytes", bytesToJS(raw))
				} else {
					outData.Set(key, string(raw))
				}
			case string:
				if len(raw) >= wasmInlineSVGMaxBytes {
					outData.Set("__svgBytes", bytesToJS([]byte(raw)))
				} else {
					outData.Set(key, raw)
				}
			default:
				outData.Set(key, item)
			}
		case "fonts":
			if list, ok := item.([]any); ok {
				for _, entry := range list {
					if font, ok := entry.(map[string]any); ok {
						if raw, ok := font["data"].([]byte); ok {
							font["data"] = bytesToJS(raw)
						}
					}
				}
			}
			outData.Set(key, item)
		case "images":
			if list, ok := item.([]any); ok {
				for _, entry := range list {
					if img, ok := entry.(map[string]any); ok {
						if raw, ok := img["bytes"].([]byte); ok {
							img["bytes"] = bytesToJS(raw)
						}
					}
				}
			}
			outData.Set(key, item)
		default:
			outData.Set(key, item)
		}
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

// newPlatformCheckpoint 为WASM构造Uint8Array/Int32Array/SharedArrayBuffer零分配取消检查或单次复用的js.FuncOf检查器
// 入参: checkpoint 浏览器取消检查回调、取消标记视图或含flag的对象
// 返回: func() error 检查函数, func() 释放回调资源的清理函数
func newPlatformCheckpoint(checkpoint js.Value) (func() error, func()) {
	if isNilValue(checkpoint) {
		return nil, nil
	}
	uint8Array := js.Global().Get("Uint8Array")
	int32Array := js.Global().Get("Int32Array")
	sabCtor := js.Global().Get("SharedArrayBuffer")
	atomics := js.Global().Get("Atomics")
	hasSAB := !isNilValue(sabCtor) && sabCtor.Type() == js.TypeFunction
	hasAtomics := !isNilValue(atomics) && atomics.Type() == js.TypeObject
	var flagVal js.Value
	var flagIsInt32 bool
	var flagUseAtomics bool
	var forceYield bool
	var fnVal js.Value
	bindFlag := func(candidate js.Value) bool {
		if isNilValue(candidate) || candidate.Type() != js.TypeObject {
			return false
		}
		if hasSAB && candidate.InstanceOf(sabCtor) {
			if candidate.Get("byteLength").Int() >= 4 {
				flagVal = int32Array.New(candidate)
				flagIsInt32 = true
			} else {
				flagVal = uint8Array.New(candidate)
			}
			flagUseAtomics = hasAtomics
			return true
		}
		if !isNilValue(int32Array) && candidate.InstanceOf(int32Array) {
			flagVal = candidate
			flagIsInt32 = true
			if hasSAB && hasAtomics {
				if buf := candidate.Get("buffer"); !isNilValue(buf) && buf.InstanceOf(sabCtor) {
					flagUseAtomics = true
				}
			}
			return true
		}
		if candidate.InstanceOf(uint8Array) {
			flagVal = candidate
			if hasSAB && hasAtomics {
				if buf := candidate.Get("buffer"); !isNilValue(buf) && buf.InstanceOf(sabCtor) {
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
	checkFlag := func() error {
		if !hasFlag {
			return nil
		}
		if flagUseAtomics {
			if flagVal.Length() > 0 && atomics.Call("load", flagVal, 0).Int() != 0 {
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
		var flagBuf [1]byte
		if js.CopyBytesToGo(flagBuf[:], flagVal) > 0 && flagBuf[0] != 0 {
			return context.Canceled
		}
		return nil
	}
	if (flagUseAtomics && !forceYield) || !hasFn {
		return checkFlag, nil
	}
	done := make(chan error, 1)
	stopCh := make(chan struct{})
	var callMu sync.Mutex
	var stateMu sync.Mutex
	var released bool
	var inFlight bool
	var cbReleased bool
	var graceTimer *time.Timer
	var callback js.Func
	releaseCallbackLocked := func() {
		if !cbReleased && released && !inFlight {
			cbReleased = true
			if graceTimer != nil {
				graceTimer.Stop()
				graceTimer = nil
			}
			callback.Release()
		}
	}
	callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		if cbReleased {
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
			releaseCallbackLocked()
			stateMu.Unlock()
			select {
			case done <- err:
			default:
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
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			stateMu.Lock()
			released = true
			close(stopCh)
			releaseCallbackLocked()
			if !cbReleased {
				graceTimer = time.AfterFunc(wasmCallbackReleaseGrace, func() {
					stateMu.Lock()
					if !cbReleased {
						cbReleased = true
						graceTimer = nil
						callback.Release()
					}
					stateMu.Unlock()
				})
			}
			stateMu.Unlock()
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
		stateMu.Lock()
		if released {
			stateMu.Unlock()
			return context.Canceled
		}
		select {
		case <-done:
		default:
		}
		inFlight = true
		stateMu.Unlock()
		_, invokeErr := invokePlatform(fnVal, callback)
		if invokeErr != nil {
			stateMu.Lock()
			inFlight = false
			releaseCallbackLocked()
			stateMu.Unlock()
			return invokeErr
		}
		select {
		case err := <-done:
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
	value := js.Global().Get("Uint8Array").New(len(data))
	js.CopyBytesToJS(value, data)
	return value
}

// platformValueOf 转换浏览器参数
// 入参: v Go值
// 返回: platformValue 浏览器参数值
func platformValueOf(v any) platformValue { return js.ValueOf(v) }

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
	return js.Global().Get("Array").Call("isArray", v).Bool()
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
	return js.Global().Get("JSON").Call("stringify", v).String()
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
	if name == "ofdgoRenderPage" && len(callArgs) > 12 {
		callArgs = callArgs[:12]
	}
	if name == "ofdgoSaveSnapshot" {
		snapshot, runtime, lifeCtx, snapErr := slot.takeSaveSnapshot()
		if snapErr != nil {
			return nil, snapErr
		}
		return func() (any, error) {
			defer func() { _ = snapshot.Close() }()
			output := &businessEngine{runtime: runtime, ctx: lifeCtx}
			if !isNilValue(checkpoint) {
				operation := output.newOutputContext(checkpoint)
				defer operation.cancel()
				output.ctx = operation
			}
			if err := output.ctx.Err(); err != nil {
				return nil, err
			}
			return output.saveEditor(snapshot, callArgs)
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
	uint8Array := js.Global().Get("Uint8Array")
	arrayBuffer := js.Global().Get("ArrayBuffer")
	if value.InstanceOf(arrayBuffer) {
		value = uint8Array.New(value)
	}
	if !value.InstanceOf(uint8Array) {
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
