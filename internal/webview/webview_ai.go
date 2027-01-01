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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// 原生AI接口可寻址上限、错误体截断上限、空闲超时及批聚合常量
const (
	aiMaxAddressableBytes = int64(int(^uint(0) >> 1))
	aiMaxErrorBodyBytes   = 256 << 10
	aiDefaultFetchTimeout = 90 * time.Second
	aiStreamIdleTimeout   = 120 * time.Second
	aiStreamBatchInterval = 16 * time.Millisecond
	aiStreamBatchLimit    = 64
	aiStreamBatchBytes    = 64 << 10
)

// aiTransport 复用支持系统代理与长流式响应的原生HTTP传输层
var aiTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          16,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   15 * time.Second,
	ResponseHeaderTimeout: 300 * time.Second,
}

// aiClient 供原生端AI接口复用的无总超时HTTP客户端，禁止HTTPS降级并在跨域重定向时剥离敏感认证头
var aiClient = &http.Client{
	Transport: aiTransport,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("重定向次数过多")
		}
		if len(via) > 0 {
			prev := via[len(via)-1].URL
			if strings.EqualFold(prev.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("禁止HTTPS降级重定向")
			}
			if !strings.EqualFold(prev.Host, req.URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("x-api-key")
				req.Header.Del("x-goog-api-key")
			}
		}
		return nil
	},
}

// aiRequestArgs 解析前端发来的统一AI请求参数
type aiRequestArgs struct {
	ID      string
	URL     string
	Method  string
	Headers map[string]string
	Body    string
}

// aiStreamLine 表示异步读行Goroutine向批聚合主循环传递的单行结果
type aiStreamLine struct {
	line string
	err  error
}

// aiStreamCancel 标识单次在途AI流式请求的独立取消句柄及覆盖状态
type aiStreamCancel struct {
	cancel     context.CancelFunc
	superseded bool
}

// parseRetryAfterMS 解析HTTP Retry-After响应头并返回限流重试毫秒数（上限60秒）
// 入参: raw 响应头原文
// 返回: int 重试毫秒数，无效时为0
func parseRetryAfterMS(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return int(min(60000.0, secs*1000.0))
	}
	if ts, err := http.ParseTime(s); err == nil {
		if d := time.Until(ts); d > 0 {
			return int(min(int64(60000), d.Milliseconds()))
		}
	}
	return 0
}

// parseAIRequestArgs 校验并提取AI请求参数，仅允许http与https地址
// 入参: args 前端参数映射
// 返回: aiRequestArgs 规范化参数, error 参数校验错误
func parseAIRequestArgs(args map[string]any) (aiRequestArgs, error) {
	rawURL, _ := args["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil {
		return aiRequestArgs{}, fmt.Errorf("接口地址无效")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return aiRequestArgs{}, fmt.Errorf("接口地址无效")
	}
	method, _ := args["method"].(string)
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodPost
	}
	if method != http.MethodGet && method != http.MethodPost {
		return aiRequestArgs{}, fmt.Errorf("请求方法不支持")
	}
	var headers map[string]string
	if rawHeaders, ok := args["headers"].(map[string]any); ok && len(rawHeaders) > 0 {
		headers = make(map[string]string, len(rawHeaders))
		for k, v := range rawHeaders {
			if s, ok := v.(string); ok {
				headers[k] = s
			}
		}
	}
	id, _ := args["id"].(string)
	body, _ := args["body"].(string)
	return aiRequestArgs{
		ID:      strings.TrimSpace(id),
		URL:     rawURL,
		Method:  method,
		Headers: headers,
		Body:    body,
	}, nil
}

// newAIHTTPRequest 按校验后的参数构造带Context和请求头的HTTP请求
// 入参: ctx 调用Context, reqArgs 规范化请求参数
// 返回: *http.Request HTTP请求对象, error 构造错误
func newAIHTTPRequest(ctx context.Context, reqArgs aiRequestArgs) (*http.Request, error) {
	var bodyReader io.Reader
	if reqArgs.Method == http.MethodPost {
		bodyReader = strings.NewReader(reqArgs.Body)
	}
	req, err := http.NewRequestWithContext(ctx, reqArgs.Method, reqArgs.URL, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, v := range reqArgs.Headers {
		key := strings.TrimSpace(k)
		if key == "" || strings.EqualFold(key, "Host") {
			continue
		}
		req.Header.Set(key, v)
	}
	return req, nil
}

// readAllAIResponseBody 按上下文取消状态流式读取完整AI响应正文，防止可寻址空间溢出
// 入参: ctx 调用上下文, r HTTP响应体读取器
// 返回: string 完整响应正文, error 读取、溢出或取消错误
func readAllAIResponseBody(ctx context.Context, r io.Reader) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var out strings.Builder
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		if n > 0 {
			if int64(n) > aiMaxAddressableBytes-int64(out.Len()) {
				return "", fmt.Errorf("响应正文超过可寻址空间限制")
			}
			out.Write(buf[:n])
		}
		if err == io.EOF {
			return out.String(), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// readLimitedLine 按可选单行字节上限读取一行SSE数据，非正上限时不设人为截断仅防可寻址溢出，短行直接返回避免冗余拷贝
// 入参: reader 缓冲读取器, limit 单行最大字节数（<=0表示仅受可寻址空间限制）
// 返回: string 单行内容, error 读取或超限错误
func readLimitedLine(reader *bufio.Reader, limit int) (string, error) {
	maxBytes := aiMaxAddressableBytes
	if limit > 0 {
		maxBytes = int64(limit)
	}
	chunk, err := reader.ReadSlice('\n')
	if int64(len(chunk)) > maxBytes {
		return "", fmt.Errorf("响应单行超过大小限制")
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		return string(chunk), err
	}
	var buf strings.Builder
	buf.Write(chunk)
	for {
		chunk, err = reader.ReadSlice('\n')
		if int64(len(chunk)) > maxBytes-int64(buf.Len()) {
			return "", fmt.Errorf("响应单行超过大小限制")
		}
		buf.Write(chunk)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf.String(), err
		}
	}
}

// aiFetch 执行非流式AI接口请求（如拉取模型列表或连接测试）并返回状态码与响应文本
// 入参: ctx 调用上下文, args 前端请求参数
// 返回: map[string]any 状态与响应正文, error 网络或校验错误
func (h *host) aiFetch(ctx context.Context, args map[string]any) (map[string]any, error) {
	reqArgs, err := parseAIRequestArgs(args)
	if err != nil {
		return nil, err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, aiDefaultFetchTimeout)
		defer cancel()
	}
	req, err := newAIHTTPRequest(ctx, reqArgs)
	if err != nil {
		return nil, err
	}
	resp, err := aiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readAllAIResponseBody(ctx, resp.Body)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"status": resp.StatusCode,
		"ok":     resp.StatusCode >= 200 && resp.StatusCode < 300,
		"body":   body,
	}, nil
}

// aiStream 启动原生SSE流式请求并通过ofdgo.intelligence事件按背压批聚合推回前端
// 入参: args 前端请求参数（含唯一流id）
// 返回: any 启动结果, error 校验错误
func (h *host) aiStream(args map[string]any) (any, error) {
	reqArgs, err := parseAIRequestArgs(args)
	if err != nil {
		return nil, err
	}
	if reqArgs.ID == "" {
		return nil, fmt.Errorf("缺少流标识")
	}
	baseCtx := h.fontCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	streamCtx, cancel := context.WithCancel(baseCtx)
	entry := &aiStreamCancel{cancel: cancel}
	h.aiMu.Lock()
	if h.aiClosed {
		h.aiMu.Unlock()
		cancel()
		return nil, fmt.Errorf("窗口已关闭")
	}
	if h.aiCancels == nil {
		h.aiCancels = make(map[string]*aiStreamCancel)
	}
	old := h.aiCancels[reqArgs.ID]
	if old != nil {
		old.superseded = true
	}
	h.aiCancels[reqArgs.ID] = entry
	h.aiMu.Unlock()
	if old != nil {
		old.cancel()
	}
	isSuperseded := func() bool {
		h.aiMu.Lock()
		v := entry.superseded
		h.aiMu.Unlock()
		return v
	}
	emitTerminal := func(payload map[string]any) {
		if isSuperseded() {
			return
		}
		_ = h.emitContext(baseCtx, "ofdgo.intelligence", payload)
	}
	go func() {
		defer func() {
			cancel()
			h.aiMu.Lock()
			if h.aiCancels[reqArgs.ID] == entry {
				delete(h.aiCancels, reqArgs.ID)
			}
			h.aiMu.Unlock()
		}()
		req, reqErr := newAIHTTPRequest(streamCtx, reqArgs)
		if reqErr != nil {
			emitTerminal(map[string]any{"id": reqArgs.ID, "type": "error", "message": reqErr.Error()})
			return
		}
		resp, doErr := aiClient.Do(req)
		if doErr != nil {
			if isSuperseded() {
				return
			}
			if streamCtx.Err() != nil {
				emitTerminal(map[string]any{"id": reqArgs.ID, "type": "aborted"})
				return
			}
			emitTerminal(map[string]any{"id": reqArgs.ID, "type": "error", "message": doErr.Error()})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, aiMaxErrorBodyBytes))
			if isSuperseded() {
				return
			}
			if streamCtx.Err() != nil {
				emitTerminal(map[string]any{"id": reqArgs.ID, "type": "aborted"})
				return
			}
			ev := map[string]any{
				"id":      reqArgs.ID,
				"type":    "error",
				"status":  resp.StatusCode,
				"message": strings.TrimSpace(string(rawErr)),
			}
			if retryMS := parseRetryAfterMS(resp.Header.Get("Retry-After")); retryMS > 0 {
				ev["retryAfterMs"] = retryMS
			}
			emitTerminal(ev)
			return
		}
		var idleTimedOut atomic.Bool
		idleTimer := time.AfterFunc(aiStreamIdleTimeout, func() {
			idleTimedOut.Store(true)
			_ = resp.Body.Close()
			cancel()
		})
		defer idleTimer.Stop()
		reader := bufio.NewReaderSize(resp.Body, 32<<10)
		lineCh := make(chan aiStreamLine, aiStreamBatchLimit)
		go func() {
			defer close(lineCh)
			for {
				line, readErr := readLimitedLine(reader, 0)
				select {
				case lineCh <- aiStreamLine{line: line, err: readErr}:
				case <-streamCtx.Done():
					return
				}
				if readErr != nil {
					return
				}
			}
		}()
		pending := make([]string, 0, aiStreamBatchLimit)
		pendingBytes := 0
		flushTimer := time.NewTimer(aiStreamBatchInterval)
		if !flushTimer.Stop() {
			select {
			case <-flushTimer.C:
			default:
			}
		}
		defer flushTimer.Stop()
		timerArmed := false
		var timerCh <-chan time.Time
		disarmTimer := func() {
			if !timerArmed {
				return
			}
			if !flushTimer.Stop() {
				select {
				case <-flushTimer.C:
				default:
				}
			}
			timerArmed = false
			timerCh = nil
		}
		flushLines := func() bool {
			disarmTimer()
			if len(pending) == 0 {
				return true
			}
			batch := append([]string(nil), pending...)
			pending = pending[:0]
			pendingBytes = 0
			if err := h.emitContext(streamCtx, "ofdgo.intelligence", map[string]any{
				"id":    reqArgs.ID,
				"type":  "lines",
				"lines": batch,
			}); err != nil {
				return false
			}
			return true
		}
		emitStreamStop := func() {
			if isSuperseded() {
				return
			}
			if idleTimedOut.Load() {
				emitTerminal(map[string]any{"id": reqArgs.ID, "type": "error", "message": "流式响应读取超时"})
				return
			}
			if streamCtx.Err() != nil {
				emitTerminal(map[string]any{"id": reqArgs.ID, "type": "aborted"})
			}
		}
		for {
			select {
			case <-streamCtx.Done():
				emitStreamStop()
				return
			case <-timerCh:
				timerArmed = false
				timerCh = nil
				if isSuperseded() {
					return
				}
				if !flushLines() {
					emitStreamStop()
					return
				}
			case item, ok := <-lineCh:
				if isSuperseded() {
					return
				}
				if !ok {
					if streamCtx.Err() != nil {
						emitStreamStop()
						return
					}
					if !flushLines() {
						emitStreamStop()
						return
					}
					emitTerminal(map[string]any{"id": reqArgs.ID, "type": "done"})
					return
				}
				if item.err != nil && streamCtx.Err() != nil {
					emitStreamStop()
					return
				}
				if len(item.line) > 0 {
					idleTimer.Reset(aiStreamIdleTimeout)
					trimmed := strings.TrimRight(item.line, "\r\n")
					pending = append(pending, trimmed)
					pendingBytes += len(trimmed)
					if len(pending) >= aiStreamBatchLimit || pendingBytes >= aiStreamBatchBytes {
						if !flushLines() {
							emitStreamStop()
							return
						}
					} else if !timerArmed {
						flushTimer.Reset(aiStreamBatchInterval)
						timerArmed = true
						timerCh = flushTimer.C
					}
				}
				if item.err != nil {
					if !flushLines() {
						emitStreamStop()
						return
					}
					if errors.Is(item.err, io.EOF) {
						emitTerminal(map[string]any{"id": reqArgs.ID, "type": "done"})
					} else {
						emitTerminal(map[string]any{"id": reqArgs.ID, "type": "error", "message": item.err.Error()})
					}
					return
				}
			}
		}
	}()
	return nil, nil
}

// aiCancel 中止指定标识的在途AI流式HTTP请求
// 入参: id 流标识
func (h *host) aiCancel(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	h.aiMu.Lock()
	entry, ok := h.aiCancels[id]
	if ok {
		delete(h.aiCancels, id)
	}
	h.aiMu.Unlock()
	if ok {
		entry.cancel()
	}
}

// cancelAllAI 在宿主关闭时终止全部在途AI请求并阻止后续启动新流
func (h *host) cancelAllAI() {
	h.aiMu.Lock()
	h.aiClosed = true
	cancels := h.aiCancels
	h.aiCancels = nil
	h.aiMu.Unlock()
	for _, entry := range cancels {
		entry.cancel()
	}
}
