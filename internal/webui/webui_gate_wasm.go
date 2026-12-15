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
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/xiaoqidun/ofdgo"
)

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

// newWasmEngineRegistry 创建浏览器业务会话注册表
// 入参: runtime 共享运行时实例
// 返回: *wasmEngineRegistry 会话注册表
func newWasmEngineRegistry(runtime *ofdgo.Runtime) *wasmEngineRegistry {
	return &wasmEngineRegistry{runtime: runtime, slots: make(map[string]*wasmEngineSlot)}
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

// takeSaveSnapshot 在不阻塞串行门控的前提下原子取出已准备的保存快照与槽位生命周期Context
// 返回: *ofdgo.Editor 保存快照, *ofdgo.Runtime 共享运行时, context.Context 槽位生命周期Context, error 状态或快照错误
func (s *wasmEngineSlot) takeSaveSnapshot() (*ofdgo.Editor, *ofdgo.Runtime, context.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.engine == nil {
		return nil, nil, nil, fmt.Errorf("engine is closed")
	}
	snapshot := s.engine.takeSaveSnapshot()
	if snapshot == nil {
		return nil, nil, nil, fmt.Errorf("save snapshot is not prepared")
	}
	lifeCtx := s.lifeCtx
	if lifeCtx == nil {
		lifeCtx = context.Background()
	}
	return snapshot, s.engine.runtime, lifeCtx, nil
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
