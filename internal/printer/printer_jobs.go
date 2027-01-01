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

//go:build !wasm

package printer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 单作业载荷超限及作业取消与中止原因错误
var (
	errSpoolLimitExceeded = errors.New("打印作业载荷超出大小限制")
	errJobCanceled        = errors.New("打印作业已取消")
	errJobAborted         = errors.New("打印作业已中止")
	ippReaderPool         = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, 32<<10)
		},
	}
	spoolCopyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, spoolCopyBufSize)
			return &b
		},
	}
)

// acquireIPPReader 从对象池获取带缓冲IPP请求读取器并绑定数据源
// 入参: r 原始HTTP请求体流
// 返回: *bufio.Reader 绑定的缓冲读取器
func acquireIPPReader(r io.Reader) *bufio.Reader {
	br := ippReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

// releaseIPPReader 解绑数据源并将缓冲读取器归还对象池
// 入参: br 待归还缓冲读取器
func releaseIPPReader(br *bufio.Reader) {
	br.Reset(nil)
	ippReaderPool.Put(br)
}

// acquireSpoolCopyBuf 从对象池获取128KiB打印载荷拷贝缓冲区
// 返回: *[]byte 缓冲区指针
func acquireSpoolCopyBuf() *[]byte {
	return spoolCopyBufPool.Get().(*[]byte)
}

// releaseSpoolCopyBuf 将打印载荷拷贝缓冲区归还对象池
// 入参: bufPtr 待归还缓冲区指针
func releaseSpoolCopyBuf(bufPtr *[]byte) {
	if bufPtr != nil && cap(*bufPtr) == spoolCopyBufSize {
		*bufPtr = (*bufPtr)[:spoolCopyBufSize]
		spoolCopyBufPool.Put(bufPtr)
	}
}

// parseEndpointPath 校验并提取IPP端点基础路径及可选作业编号尾部
// 入参: path HTTP请求路径
// 返回: string 基础路径, string 作业编号文本, bool 是否匹配受支持端点
func parseEndpointPath(path string) (string, string, bool) {
	base, tail, hasJobs := strings.Cut(path, "/jobs/")
	if hasJobs {
		if base == "" {
			base = "/"
		}
		if base != IPPPath && base != "/ipp" && base != "/" {
			return "", "", false
		}
		return base, tail, true
	}
	switch path {
	case IPPPath, "/ipp", "/":
		return path, "", true
	default:
		return "", "", false
	}
}

// isAcceptedDocumentFormat 判断声明的打印文档格式是否被当前纯矢量管线支持
// 入参: format IPP声明的MIME格式
// 返回: bool 是否允许接收
func isAcceptedDocumentFormat(format string) bool {
	_, ok := declaredDocumentFormat(format)
	return ok
}

// parsePositiveJobID 解析十进制正32位作业编号，拒绝溢出或非正整数
// 入参: raw 作业编号文本
// 返回: int32 有效作业编号，无效时返回0
func parsePositiveJobID(raw string) int32 {
	if raw == "" {
		return 0
	}
	id, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || id < 1 || id > math.MaxInt32 {
		return 0
	}
	return int32(id)
}

// resolveJobID 从IPP属性、URL尾部或job-uri提取作业编号
// 入参: req IPP请求, urlTail URL中的作业编号尾部
// 返回: int32 作业编号，未找到返回0
func resolveJobID(req *ippMessage, urlTail string) int32 {
	if id := req.intValue("job-id"); id > 0 {
		return id
	}
	if id := parsePositiveJobID(urlTail); id > 0 {
		return id
	}
	if jobURI := req.stringValue("job-uri"); jobURI != "" {
		if _, tail, ok := strings.Cut(jobURI, "/jobs/"); ok {
			if id := parsePositiveJobID(tail); id > 0 {
				return id
			}
		}
	}
	return 0
}

// isSupportedIPPVersion 校验IPP主版本号与次版本号是否符合支持的RFC 8011版本(1.0/1.1/2.0)
// 入参: major 主版本号, minor 次版本号
// 返回: bool 是否支持该版本
func isSupportedIPPVersion(major, minor byte) bool {
	return (major == 1 && (minor == 0 || minor == 1)) || (major == 2 && minor == 0)
}

// isSupportedCompression 校验客户端声明的compression操作属性是否受支持（当前仅支持缺省或none）
// 入参: compression 压缩类型关键字
// 返回: bool 是否受支持
func isSupportedCompression(compression string) bool {
	c := strings.ToLower(strings.TrimSpace(compression))
	return c == "" || c == "none"
}

// isTerminalJobState 判断IPP作业状态是否已到达不可变更的终态
// 入参: state IPP作业状态枚举值
// 返回: bool 是否为终态
func isTerminalJobState(state int32) bool {
	return state == jobStateCompleted || state == jobStateCanceled || state == jobStateAborted
}

// serveHTTP 处理IPP over HTTP请求并路由至核心IPP操作状态机
// 入参: w HTTP响应写入器, r HTTP请求
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	s.reqWG.Add(1)
	s.mu.Unlock()
	defer s.reqWG.Done()
	basePath, jobTail, ok := parseEndpointPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set(headerPrinterMode, s.options.Mode)
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprintf(w, "%s (IPP 2.0)\n", s.options.Name)
		}
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if contentType != "" && !strings.HasPrefix(contentType, "application/ipp") {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	br := acquireIPPReader(r.Body)
	defer releaseIPPReader(br)
	req, err := readIPPMessage(br)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp := acquireIPPWriter()
	defer releaseIPPWriter(resp)
	if !isSupportedIPPVersion(req.major, req.minor) {
		resp.writeBase(2, 0, statusServerVerNotSupp, req.reqID)
		s.writeIPPResponse(w, resp)
		return
	}
	printerURI := s.resolvePrinterURI(r, basePath)
	switch req.op {
	case opGetPrinterAttributes:
		resp.writeBase(req.major, req.minor, statusOK, req.reqID)
		s.writePrinterAttributes(resp, printerURI)
	case opValidateJob:
		status := uint16(statusOK)
		if !isSupportedCompression(req.stringValue("compression")) {
			status = statusClientCompressionNotSupp
		} else if !isAcceptedDocumentFormat(req.stringValue("document-format")) {
			status = statusClientFormatNotSupp
		}
		resp.writeBase(req.major, req.minor, status, req.reqID)
	case opPrintJob:
		s.handlePrintJob(w, r.Context(), resp, req, br, printerURI)
	case opCreateJob:
		s.handleCreateJob(resp, req, printerURI)
	case opSendDocument:
		s.handleSendDocument(w, r.Context(), resp, req, br, printerURI, jobTail)
	case opGetJobAttributes:
		s.handleGetJobAttributes(resp, req, printerURI, jobTail)
	case opGetJobs:
		s.handleGetJobs(resp, req, printerURI)
	case opCancelJob:
		s.handleCancelJob(resp, req, jobTail)
	default:
		resp.writeBase(req.major, req.minor, statusServerOpNotSupported, req.reqID)
	}
	s.writeIPPResponse(w, resp)
}

// writeIPPResponse 写入IPP结束标签并附带精确Content-Length发送HTTP响应
// 入参: w HTTP响应写入器, resp 已构造的IPP响应
func (s *Server) writeIPPResponse(w http.ResponseWriter, resp *ippWriter) {
	resp.writeTag(tagEndOfAttributes)
	data := resp.buf.Bytes()
	w.Header().Set("Content-Type", "application/ipp")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// resolvePrinterURI 依据请求Host与端点路径动态生成标准ipp协议打印机URI，兼容本机与局域网访问
// 入参: r HTTP请求, basePath 端点基础路径
// 返回: string 动态打印机URI
func (s *Server) resolvePrinterURI(r *http.Request, basePath string) string {
	host := r.Host
	if host == "" {
		host = s.Addr()
	}
	return "ipp://" + host + basePath
}

// handlePrintJob 处理单步Print-Job请求，流式保存并校验有效文档后再触发目标准备与后台转换
// 入参: w HTTP响应写入器, reqCtx 请求上下文, resp 响应写入器, req IPP请求, payload 后续文档流, printerURI 动态打印机URI
func (s *Server) handlePrintJob(w http.ResponseWriter, reqCtx context.Context, resp *ippWriter, req *ippMessage, payload io.Reader, printerURI string) {
	if !isSupportedCompression(req.stringValue("compression")) {
		resp.writeBase(req.major, req.minor, statusClientCompressionNotSupp, req.reqID)
		return
	}
	format := req.stringValue("document-format")
	if !isAcceptedDocumentFormat(format) {
		resp.writeBase(req.major, req.minor, statusClientFormatNotSupp, req.reqID)
		return
	}
	job := s.newJob(req.stringValue("job-name"), req.stringValue("requesting-user-name"), format, jobStatePending)
	if job == nil {
		resp.writeBase(req.major, req.minor, statusServerBusy, req.reqID)
		return
	}
	srcPath := filepath.Join(s.tempDir, fmt.Sprintf("job-%d.in", job.id))
	var jobCtx context.Context
	s.mu.Lock()
	if cur := s.jobs[job.id]; cur == nil || cur.state != jobStatePending {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	} else {
		cur.sourcePath = srcPath
		cur.receiving = true
		jobCtx = cur.ctx
	}
	s.mu.Unlock()
	spoolCtx, stopSpool := s.bindSpoolContext(w, reqCtx, jobCtx)
	hasLimit := s.options.MaxSpoolBytes > 0
	spoolLimit := s.options.MaxSpoolBytes
	if !hasLimit {
		spoolLimit = 0
	}
	n, err := s.spoolPayloadWithLimit(spoolCtx, srcPath, payload, false, spoolLimit, hasLimit)
	spoolCanceled := spoolCtx.Err() != nil
	stopSpool()
	if err != nil {
		if spoolCanceled {
			w.Header().Set("Connection", "close")
		}
		_ = os.Remove(srcPath)
		status := s.handleSpoolFailure(job.id, jobCtx, err)
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	if n == 0 {
		_ = os.Remove(srcPath)
		s.finishJob(job.id, jobStateCanceled, 0)
		resp.writeBase(req.major, req.minor, statusClientBadRequest, req.reqID)
		return
	}
	detectedFormat, err := validateSpoolDocument(jobCtx, srcPath, format)
	if err != nil {
		_ = os.Remove(srcPath)
		status := s.handleFormatFailure(job.id, jobCtx, format, err)
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	snapshot, queued, ok := s.startProcessingJob(job.id, detectedFormat, srcPath, n)
	if !ok {
		_ = os.Remove(srcPath)
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	s.enqueueJob(queued)
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, snapshot)
}

// handleCreateJob 处理两步式Create-Job请求并分配挂起作业标识，不提前触发目标准备
// 入参: resp 响应写入器, req IPP请求, printerURI 动态打印机URI
func (s *Server) handleCreateJob(resp *ippWriter, req *ippMessage, printerURI string) {
	format := req.stringValue("document-format")
	if !isAcceptedDocumentFormat(format) {
		resp.writeBase(req.major, req.minor, statusClientFormatNotSupp, req.reqID)
		return
	}
	job := s.newJob(req.stringValue("job-name"), req.stringValue("requesting-user-name"), format, jobStatePendingHeld)
	if job == nil {
		resp.writeBase(req.major, req.minor, statusServerBusy, req.reqID)
		return
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, job)
}

// handleSendDocument 处理Send-Document请求，支持分片追加并在末段校验通过后触发目标准备与后台转换
// 入参: w HTTP响应写入器, reqCtx 请求上下文, resp 响应写入器, req IPP请求, payload 后续文档流, printerURI 动态打印机URI, urlTail 作业尾部
func (s *Server) handleSendDocument(w http.ResponseWriter, reqCtx context.Context, resp *ippWriter, req *ippMessage, payload io.Reader, printerURI, urlTail string) {
	if !isSupportedCompression(req.stringValue("compression")) {
		resp.writeBase(req.major, req.minor, statusClientCompressionNotSupp, req.reqID)
		return
	}
	id := resolveJobID(req, urlTail)
	format := req.stringValue("document-format")
	if !isAcceptedDocumentFormat(format) {
		resp.writeBase(req.major, req.minor, statusClientFormatNotSupp, req.reqID)
		return
	}
	s.mu.Lock()
	job := s.jobs[id]
	if job == nil {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotFound, req.reqID)
		return
	}
	if job.state != jobStatePendingHeld || job.receiving {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	existing := job.bytesCount
	declaredFormat := job.format
	if format != "" {
		declaredFormat = format
	}
	srcPath := job.sourcePath
	appendMode := srcPath != ""
	if srcPath == "" {
		srcPath = filepath.Join(s.tempDir, fmt.Sprintf("job-%d.in", job.id))
		job.sourcePath = srcPath
	}
	job.receiving = true
	jobCtx := job.ctx
	s.mu.Unlock()
	spoolCtx, stopSpool := s.bindSpoolContext(w, reqCtx, jobCtx)
	hasLimit := s.options.MaxSpoolBytes > 0
	remaining := math.MaxInt64 - existing
	if hasLimit {
		remaining = s.options.MaxSpoolBytes - existing
	}
	n, err := s.spoolPayloadWithLimit(spoolCtx, srcPath, payload, appendMode, remaining, hasLimit)
	spoolCanceled := spoolCtx.Err() != nil
	stopSpool()
	if err != nil {
		if spoolCanceled {
			w.Header().Set("Connection", "close")
		}
		_ = os.Remove(srcPath)
		status := s.handleSpoolFailure(id, jobCtx, err)
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	lastDoc := req.boolValue("last-document", true)
	if !lastDoc {
		s.mu.Lock()
		if cur := s.jobs[id]; cur != nil {
			cur.receiving = false
			if cur.state != jobStatePendingHeld {
				cur.sourcePath = ""
				s.mu.Unlock()
				_ = os.Remove(srcPath)
				resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
				return
			}
			if format != "" {
				cur.format = format
			}
			cur.bytesCount += n
			snapshot := *cur
			s.mu.Unlock()
			resp.writeBase(req.major, req.minor, statusOK, req.reqID)
			s.writeJobAttributes(resp, printerURI, &snapshot)
			return
		}
		s.mu.Unlock()
		_ = os.Remove(srcPath)
		resp.writeBase(req.major, req.minor, statusClientNotFound, req.reqID)
		return
	}
	if existing+n == 0 {
		_ = os.Remove(srcPath)
		s.finishJob(id, jobStateCanceled, 0)
		resp.writeBase(req.major, req.minor, statusClientBadRequest, req.reqID)
		return
	}
	detectedFormat, err := validateSpoolDocument(jobCtx, srcPath, declaredFormat)
	if err != nil {
		_ = os.Remove(srcPath)
		status := s.handleFormatFailure(id, jobCtx, declaredFormat, err)
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	snapshot, queued, ok := s.startProcessingJob(id, detectedFormat, srcPath, existing+n)
	if !ok {
		_ = os.Remove(srcPath)
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	s.enqueueJob(queued)
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, snapshot)
}

// handleGetJobAttributes 返回指定作业的当前状态属性
// 入参: resp 响应写入器, req IPP请求, printerURI 动态打印机URI, urlTail 作业尾部
func (s *Server) handleGetJobAttributes(resp *ippWriter, req *ippMessage, printerURI, urlTail string) {
	id := resolveJobID(req, urlTail)
	s.mu.Lock()
	job := s.jobs[id]
	var snapshot jobState
	if job != nil {
		snapshot = *job
	}
	s.mu.Unlock()
	if job == nil {
		resp.writeBase(req.major, req.minor, statusClientNotFound, req.reqID)
		return
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, &snapshot)
}

// handleGetJobs 按过滤条件与limit参数返回保留的作业列表，拒绝非法which-jobs与非正limit
// 入参: resp 响应写入器, req IPP请求, printerURI 动态打印机URI
func (s *Server) handleGetJobs(resp *ippWriter, req *ippMessage, printerURI string) {
	which := strings.ToLower(strings.TrimSpace(req.stringValue("which-jobs")))
	if which == "" {
		which = "not-completed"
	}
	switch which {
	case "not-completed", "completed", "all":
	default:
		resp.writeBase(req.major, req.minor, statusClientAttrOrValNotSupp, req.reqID)
		return
	}
	limit, hasLimit := req.intAttr("limit")
	if hasLimit && limit <= 0 {
		resp.writeBase(req.major, req.minor, statusClientBadRequest, req.reqID)
		return
	}
	s.mu.Lock()
	list := make([]jobState, 0, len(s.jobOrder))
	for _, id := range s.jobOrder {
		job := s.jobs[id]
		if job == nil {
			continue
		}
		completed := isTerminalJobState(job.state)
		if which == "completed" && !completed {
			continue
		}
		if which == "not-completed" && completed {
			continue
		}
		list = append(list, *job)
		if hasLimit && len(list) >= int(limit) {
			break
		}
	}
	s.mu.Unlock()
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	for i := range list {
		s.writeJobAttributes(resp, printerURI, &list[i])
	}
}

// handleCancelJob 取消尚未到达终态的指定作业，中止接收、转换或准备并清理临时文件
// 入参: resp 响应写入器, req IPP请求, urlTail 作业尾部
func (s *Server) handleCancelJob(resp *ippWriter, req *ippMessage, urlTail string) {
	id := resolveJobID(req, urlTail)
	s.mu.Lock()
	job := s.jobs[id]
	if job == nil {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotFound, req.reqID)
		return
	}
	if isTerminalJobState(job.state) {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	srcPath := ""
	job.state = jobStateCanceled
	job.completed = s.uptimeSeconds()
	if !job.receiving && job.sourcePath != "" {
		srcPath = job.sourcePath
		job.sourcePath = ""
	}
	job.prepare = nil
	cancel := job.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel(errJobCanceled)
	}
	if srcPath != "" {
		_ = os.Remove(srcPath)
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
}

// bindSpoolContext 联动作业取消、请求断连与HTTP读超时打断以实时中止阻塞的载荷接收
// 入参: w HTTP响应写入器, reqCtx HTTP请求Context, jobCtx 作业级Context
// 返回: context.Context 接收阶段Context, func() 资源解绑函数
func (s *Server) bindSpoolContext(w http.ResponseWriter, reqCtx, jobCtx context.Context) (context.Context, func()) {
	spoolCtx, cancel := context.WithCancel(jobCtx)
	stopReq := context.AfterFunc(reqCtx, cancel)
	var mu sync.Mutex
	active := true
	var stopDeadline func() bool
	if w != nil {
		rc := http.NewResponseController(w)
		stopDeadline = context.AfterFunc(spoolCtx, func() {
			mu.Lock()
			if active {
				_ = rc.SetReadDeadline(time.Now())
			}
			mu.Unlock()
		})
	}
	return spoolCtx, func() {
		mu.Lock()
		active = false
		mu.Unlock()
		stopReq()
		if stopDeadline != nil {
			stopDeadline()
		}
		cancel()
	}
}

// handleSpoolFailure 根据载荷接收错误推进作业终态并返回对应IPP状态码
// 入参: id 作业编号, jobCtx 作业级Context, err 接收错误
// 返回: uint16 IPP状态码
func (s *Server) handleSpoolFailure(id int32, jobCtx context.Context, err error) uint16 {
	if errors.Is(err, errSpoolLimitExceeded) {
		s.finishJob(id, jobStateAborted, 0)
		return statusClientRequestTooBig
	}
	if errors.Is(err, context.Canceled) || jobCtx.Err() != nil || s.isJobCanceled(id) {
		s.finishJob(id, jobStateCanceled, 0)
		return statusClientNotPossible
	}
	s.finishJob(id, jobStateAborted, 0)
	return statusClientBadRequest
}

// handleFormatFailure 根据文档格式校验错误推进作业终态并返回对应IPP状态码
// 入参: id 作业编号, jobCtx 作业级Context, declaredFormat IPP声明MIME格式, err 校验错误
// 返回: uint16 IPP状态码
func (s *Server) handleFormatFailure(id int32, jobCtx context.Context, declaredFormat string, err error) uint16 {
	if errors.Is(err, context.Canceled) || jobCtx.Err() != nil || s.isJobCanceled(id) {
		s.finishJob(id, jobStateCanceled, 0)
		return statusClientNotPossible
	}
	s.finishJob(id, jobStateAborted, 0)
	if declared, ok := declaredDocumentFormat(declaredFormat); !ok || declared == "" {
		return statusClientFormatNotSupp
	}
	return statusClientDocumentFormatError
}

// spoolPayloadWithLimit 按显式限流开关将文档载荷流式写入临时文件，剩余配额为0时仍允许0字节EOF收尾
// 入参: ctx 取消上下文, path 临时文件路径, r 文档载荷流, appendMode 是否追加, limit 剩余允许写入字节数, hasLimit 是否启用配额上限
// 返回: int64 本次写入字节数, error 写入、取消或超限错误
func (s *Server) spoolPayloadWithLimit(ctx context.Context, path string, r io.Reader, appendMode bool, limit int64, hasLimit bool) (int64, error) {
	if err := ctx.Err(); err != nil {
		_ = os.Remove(path)
		return 0, err
	}
	if hasLimit && limit < 0 {
		_ = os.Remove(path)
		return 0, errSpoolLimitExceeded
	}
	if hasLimit && limit == 0 {
		var probe [1]byte
		for {
			if err := ctx.Err(); err != nil {
				_ = os.Remove(path)
				return 0, err
			}
			nr, readErr := r.Read(probe[:])
			if nr > 0 {
				_ = os.Remove(path)
				return 0, errSpoolLimitExceeded
			}
			if readErr == io.EOF {
				return 0, nil
			}
			if readErr != nil {
				_ = os.Remove(path)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return 0, ctxErr
				}
				return 0, readErr
			}
		}
	}
	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return 0, err
	}
	bufPtr := acquireSpoolCopyBuf()
	defer releaseSpoolCopyBuf(bufPtr)
	buf := *bufPtr
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return total, err
		}
		nr, readErr := r.Read(buf)
		if nr > 0 {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return total, err
			}
			if int64(nr) > math.MaxInt64-total || (hasLimit && total+int64(nr) > limit) {
				_ = f.Close()
				_ = os.Remove(path)
				return total, errSpoolLimitExceeded
			}
			nw, writeErr := f.Write(buf[:nr])
			total += int64(nw)
			if writeErr != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return total, writeErr
			}
			if nw != nr {
				_ = f.Close()
				_ = os.Remove(path)
				return total, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return total, ctxErr
			}
			return total, readErr
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return total, err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(path)
		return total, err
	}
	return total, nil
}

// newJob 分配新作业记录并清理滞留超期作业
// 入参: name 作业名, user 发起用户名, format 声明格式, state 初始状态
// 返回: *jobState 作业状态快照，服务已关闭时返回nil
func (s *Server) newJob(name, user, format string, state int32) *jobState {
	var stalePaths []string
	var staleCancels []context.CancelCauseFunc
	defer func() {
		for _, cancel := range staleCancels {
			cancel(errJobCanceled)
		}
		for _, p := range stalePaths {
			_ = os.Remove(p)
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	stalePaths, staleCancels = s.pruneStaleJobsLocked()
	if s.closed {
		return nil
	}
	id := s.nextJobID
	s.nextJobID++
	if strings.TrimSpace(name) == "" {
		name = fmt.Sprintf("job-%d", id)
	}
	if strings.TrimSpace(user) == "" {
		user = "anonymous"
	}
	jobCtx, jobCancel := context.WithCancelCause(s.ctx)
	job := &jobState{
		id:        id,
		name:      name,
		user:      user,
		format:    format,
		state:     state,
		createdAt: s.uptimeSeconds(),
		ctx:       jobCtx,
		cancel:    jobCancel,
	}
	s.jobs[id] = job
	s.jobOrder = append(s.jobOrder, id)
	s.trimJobsLocked()
	snapshot := *job
	return &snapshot
}

// startJobPrepareLocked 为已通过格式校验的作业启动目标准备Goroutine，调用方持有s.mu
// 入参: job 待处理作业状态
// 返回: *jobPrepare 作业准备同步对象
func (s *Server) startJobPrepareLocked(job *jobState) *jobPrepare {
	prep := &jobPrepare{
		done: make(chan struct{}),
	}
	ctx := job.ctx
	info := Job{ID: job.id, Name: job.name, Format: job.format}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		deliver, err := s.options.OnPrepare(ctx, info)
		prep.deliver = deliver
		prep.err = err
		close(prep.done)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				s.finishJob(info.ID, jobStateCanceled, 0)
			} else if s.finishJob(info.ID, jobStateAborted, 0) && s.ctx.Err() == nil {
				s.reportError(err)
			}
			return
		}
		if deliver == nil {
			s.finishJob(info.ID, jobStateCanceled, 0)
		}
	}()
	return prep
}

// startProcessingJob 将已完成接收且格式校验通过的作业推进为processing并延后触发目标准备
// 入参: id 作业编号, format 校验后的源文档格式, srcPath 临时源文件路径, totalBytes 载荷总字节数
// 返回: *jobState 作业状态快照, queuedJob 待入队作业, bool 是否允许进入后台处理
func (s *Server) startProcessingJob(id int32, format, srcPath string, totalBytes int64) (*jobState, queuedJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[id]
	if job == nil {
		return nil, queuedJob{}, false
	}
	job.receiving = false
	if s.closed || s.ctx.Err() != nil || isTerminalJobState(job.state) {
		job.sourcePath = ""
		return nil, queuedJob{}, false
	}
	if format != "" {
		job.format = format
	}
	job.sourcePath = ""
	job.bytesCount = totalBytes
	job.state = jobStateProcessing
	job.processingAt = s.uptimeSeconds()
	if s.options.OnPrepare != nil {
		job.prepare = s.startJobPrepareLocked(job)
	}
	snapshot := *job
	queued := queuedJob{
		id:         job.id,
		name:       job.name,
		format:     job.format,
		sourcePath: srcPath,
		ctx:        job.ctx,
		prepare:    job.prepare,
	}
	return &snapshot, queued, true
}

// finishJob 原子推进指定作业至终态并触发关联Context取消，仅首次终态切换返回true
// 入参: id 作业编号, state 目标终态, pages 完成页数
// 返回: bool 是否为首次成功推进终态
func (s *Server) finishJob(id int32, state int32, pages int) bool {
	var cancel context.CancelCauseFunc
	var srcPath string
	s.mu.Lock()
	job := s.jobs[id]
	if job == nil || isTerminalJobState(job.state) {
		s.mu.Unlock()
		return false
	}
	job.state = state
	job.completed = s.uptimeSeconds()
	job.pages = pages
	if !job.receiving && job.sourcePath != "" {
		srcPath = job.sourcePath
		job.sourcePath = ""
	}
	job.receiving = false
	job.prepare = nil
	cancel = job.cancel
	s.mu.Unlock()
	if cancel != nil {
		switch state {
		case jobStateCanceled:
			cancel(errJobCanceled)
		case jobStateAborted:
			cancel(errJobAborted)
		default:
			cancel(nil)
		}
	}
	if srcPath != "" {
		_ = os.Remove(srcPath)
	}
	return true
}

// isJobCanceled 查询指定作业是否已被标记为取消
// 入参: id 作业编号
// 返回: bool 是否已取消
func (s *Server) isJobCanceled(id int32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[id]
	return job != nil && job.state == jobStateCanceled
}

// pruneStaleJobsLocked 标记并收集长期滞留且未处于接收中的挂起作业，调用方持有s.mu
// 返回: []string 待删临时文件路径, []context.CancelCauseFunc 待取消作业取消函数
func (s *Server) pruneStaleJobsLocked() ([]string, []context.CancelCauseFunc) {
	now := s.uptimeSeconds()
	var paths []string
	var cancels []context.CancelCauseFunc
	for _, job := range s.jobs {
		if job.state == jobStatePendingHeld && !job.receiving && now-job.createdAt >= staleJobAgeSec {
			job.state = jobStateCanceled
			job.completed = now
			if job.sourcePath != "" {
				paths = append(paths, job.sourcePath)
				job.sourcePath = ""
			}
			job.prepare = nil
			if job.cancel != nil {
				cancels = append(cancels, job.cancel)
			}
		}
	}
	return paths, cancels
}

// trimJobsLocked 淘汰超出保留上限的终态旧作业记录，保留所有活跃未完成作业，调用方持有s.mu
func (s *Server) trimJobsLocked() {
	if len(s.jobOrder) <= maxRetainedJobs {
		return
	}
	excess := len(s.jobOrder) - maxRetainedJobs
	kept := s.jobOrder[:0]
	for _, id := range s.jobOrder {
		if excess > 0 {
			job := s.jobs[id]
			if job == nil || isTerminalJobState(job.state) {
				delete(s.jobs, id)
				excess--
				continue
			}
		}
		kept = append(kept, id)
	}
	s.jobOrder = kept
}

// enqueueJob 将已完成校验的打印作业放入动态转换队列并唤醒后台转换协程
// 入参: job 待转换作业
func (s *Server) enqueueJob(job queuedJob) {
	if job.ctx.Err() != nil || s.ctx.Err() != nil {
		_ = os.Remove(job.sourcePath)
		return
	}
	s.queueMu.Lock()
	if s.ctx.Err() != nil {
		s.queueMu.Unlock()
		_ = os.Remove(job.sourcePath)
		return
	}
	s.queue = append(s.queue, job)
	s.queueMu.Unlock()
	select {
	case s.queueNotify <- struct{}{}:
	default:
	}
}

// dequeueJob 从动态转换队列取出下一条待转换作业，服务关闭时返回false
// 返回: queuedJob 待转换作业, bool 是否成功取出
func (s *Server) dequeueJob() (queuedJob, bool) {
	for {
		if s.ctx.Err() != nil {
			return queuedJob{}, false
		}
		s.queueMu.Lock()
		if s.queueHead < len(s.queue) {
			job := s.queue[s.queueHead]
			s.queue[s.queueHead] = queuedJob{}
			s.queueHead++
			if s.queueHead == len(s.queue) {
				s.queue = nil
				s.queueHead = 0
			} else if s.queueHead >= 64 && s.queueHead*2 >= len(s.queue) {
				rem := len(s.queue) - s.queueHead
				copy(s.queue[:rem], s.queue[s.queueHead:])
				clear(s.queue[rem:])
				s.queue = s.queue[:rem]
				s.queueHead = 0
			}
			hasMore := s.queueHead < len(s.queue)
			s.queueMu.Unlock()
			if hasMore {
				select {
				case s.queueNotify <- struct{}{}:
				default:
				}
			}
			return job, true
		}
		s.queueMu.Unlock()
		select {
		case <-s.ctx.Done():
			return queuedJob{}, false
		case <-s.queueNotify:
		}
	}
}
