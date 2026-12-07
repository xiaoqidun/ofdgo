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

//go:build !js || !wasm

package printer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// errSpoolLimitExceeded 表示单作业文档载荷超出最大允许字节数
var errSpoolLimitExceeded = errors.New("print job payload exceeds size limit")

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
	br := bufio.NewReaderSize(r.Body, 32<<10)
	req, err := readIPPMessage(br)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var resp ippWriter
	if req.major != 1 && req.major != 2 {
		resp.writeBase(2, 0, statusServerVerNotSupp, req.reqID)
		s.writeIPPResponse(w, &resp)
		return
	}
	printerURI := s.resolvePrinterURI(r, basePath)
	switch req.op {
	case opGetPrinterAttributes:
		resp.writeBase(req.major, req.minor, statusOK, req.reqID)
		s.writePrinterAttributes(&resp, printerURI)
	case opValidateJob:
		status := uint16(statusOK)
		if !isAcceptedDocumentFormat(req.stringValue("document-format")) {
			status = statusClientFormatNotSupp
		}
		resp.writeBase(req.major, req.minor, status, req.reqID)
	case opPrintJob:
		s.handlePrintJob(&resp, req, br, printerURI)
	case opCreateJob:
		s.handleCreateJob(&resp, req, printerURI)
	case opSendDocument:
		s.handleSendDocument(&resp, req, br, printerURI, jobTail)
	case opGetJobAttributes:
		s.handleGetJobAttributes(&resp, req, printerURI, jobTail)
	case opGetJobs:
		s.handleGetJobs(&resp, req, printerURI)
	case opCancelJob:
		s.handleCancelJob(&resp, req, jobTail)
	default:
		resp.writeBase(req.major, req.minor, statusServerOpNotSupported, req.reqID)
	}
	s.writeIPPResponse(w, &resp)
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

// isAcceptedDocumentFormat 判断声明的打印文档格式是否被当前纯矢量管线支持
// 入参: format IPP声明的MIME格式
// 返回: bool 是否允许接收
func isAcceptedDocumentFormat(format string) bool {
	_, ok := declaredDocumentFormat(format)
	return ok
}

// resolveJobID 从IPP属性、URL尾部或job-uri提取作业编号
// 入参: req IPP请求, urlTail URL中的作业编号尾部
// 返回: int32 作业编号，未找到返回0
func resolveJobID(req *ippMessage, urlTail string) int32 {
	if id := req.intValue("job-id"); id > 0 {
		return id
	}
	if urlTail != "" {
		if id, err := strconv.Atoi(urlTail); err == nil && id > 0 {
			return int32(id)
		}
	}
	if jobURI := req.stringValue("job-uri"); jobURI != "" {
		if _, tail, ok := strings.Cut(jobURI, "/jobs/"); ok {
			if id, err := strconv.Atoi(tail); err == nil && id > 0 {
				return int32(id)
			}
		}
	}
	return 0
}

// handlePrintJob 处理单步Print-Job请求并流式保存载荷至临时文件
// 入参: resp 响应写入器, req IPP请求, payload 后续文档流, printerURI 动态打印机URI
func (s *Server) handlePrintJob(resp *ippWriter, req *ippMessage, payload io.Reader, printerURI string) {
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
	s.mu.Lock()
	if cur := s.jobs[job.id]; cur == nil || cur.state != jobStatePending {
		s.mu.Unlock()
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	} else {
		cur.sourcePath = srcPath
		cur.receiving = true
	}
	s.mu.Unlock()
	n, err := s.spoolPayload(srcPath, payload, false, maxSpoolBytes)
	if err != nil {
		_ = os.Remove(srcPath)
		s.markJobCanceled(job.id)
		status := uint16(statusClientBadRequest)
		if errors.Is(err, errSpoolLimitExceeded) {
			status = statusClientRequestTooBig
		}
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	if n == 0 {
		_ = os.Remove(srcPath)
		s.markJobCanceled(job.id)
		resp.writeBase(req.major, req.minor, statusClientBadRequest, req.reqID)
		return
	}
	snapshot, ok := s.completeJob(job.id, format, n)
	if !ok {
		_ = os.Remove(srcPath)
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, snapshot)
	s.enqueueJob(queuedJob{id: snapshot.id, name: snapshot.name, format: snapshot.format, sourcePath: srcPath, prepare: snapshot.prepare})
}

// handleCreateJob 处理两步式Create-Job请求并分配作业标识
// 入参: resp 响应写入器, req IPP请求, printerURI 动态打印机URI
func (s *Server) handleCreateJob(resp *ippWriter, req *ippMessage, printerURI string) {
	job := s.newJob(req.stringValue("job-name"), req.stringValue("requesting-user-name"), req.stringValue("document-format"), jobStatePendingHeld)
	if job == nil {
		resp.writeBase(req.major, req.minor, statusServerBusy, req.reqID)
		return
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, job)
}

// handleSendDocument 处理Send-Document请求，支持分片追加并在末段触发异步转换
// 入参: resp 响应写入器, req IPP请求, payload 后续文档流, printerURI 动态打印机URI, urlTail 作业尾部
func (s *Server) handleSendDocument(resp *ippWriter, req *ippMessage, payload io.Reader, printerURI, urlTail string) {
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
	srcPath := job.sourcePath
	appendMode := srcPath != ""
	if srcPath == "" {
		srcPath = filepath.Join(s.tempDir, fmt.Sprintf("job-%d.in", job.id))
		job.sourcePath = srcPath
	}
	job.receiving = true
	s.mu.Unlock()
	remaining := int64(maxSpoolBytes) - existing
	n, err := s.spoolPayload(srcPath, payload, appendMode, remaining)
	if err != nil {
		_ = os.Remove(srcPath)
		s.markJobCanceled(id)
		status := uint16(statusClientBadRequest)
		if errors.Is(err, errSpoolLimitExceeded) {
			status = statusClientRequestTooBig
		}
		resp.writeBase(req.major, req.minor, status, req.reqID)
		return
	}
	lastDoc := req.boolValue("last-document", true)
	if !lastDoc {
		s.mu.Lock()
		if cur := s.jobs[id]; cur != nil {
			cur.receiving = false
			if cur.state != jobStatePendingHeld {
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
		s.markJobCanceled(id)
		resp.writeBase(req.major, req.minor, statusClientBadRequest, req.reqID)
		return
	}
	snapshot, ok := s.completeJob(id, format, existing+n)
	if !ok {
		_ = os.Remove(srcPath)
		resp.writeBase(req.major, req.minor, statusClientNotPossible, req.reqID)
		return
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	s.writeJobAttributes(resp, printerURI, snapshot)
	s.enqueueJob(queuedJob{id: snapshot.id, name: snapshot.name, format: snapshot.format, sourcePath: srcPath, prepare: snapshot.prepare})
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

// handleGetJobs 按过滤条件返回保留的作业列表
// 入参: resp 响应写入器, req IPP请求, printerURI 动态打印机URI
func (s *Server) handleGetJobs(resp *ippWriter, req *ippMessage, printerURI string) {
	which := strings.ToLower(req.stringValue("which-jobs"))
	if which == "" {
		which = "not-completed"
	}
	s.mu.Lock()
	list := make([]jobState, 0, len(s.jobOrder))
	for _, id := range s.jobOrder {
		job := s.jobs[id]
		if job == nil {
			continue
		}
		completed := job.state == jobStateCompleted || job.state == jobStateCanceled
		if which == "completed" && !completed {
			continue
		}
		if which == "not-completed" && completed {
			continue
		}
		list = append(list, *job)
	}
	s.mu.Unlock()
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
	for i := range list {
		s.writeJobAttributes(resp, printerURI, &list[i])
	}
}

// handleCancelJob 取消指定作业并清理尚未消费的临时文件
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
	srcPath := ""
	var prep *jobPrepare
	if job.state != jobStateCompleted {
		job.state = jobStateCanceled
		if !job.receiving {
			srcPath = job.sourcePath
			job.sourcePath = ""
		}
		prep = job.prepare
		job.prepare = nil
	}
	s.mu.Unlock()
	if prep != nil {
		prep.cancel()
	}
	if srcPath != "" {
		_ = os.Remove(srcPath)
	}
	resp.writeBase(req.major, req.minor, statusOK, req.reqID)
}

// spoolPayload 将HTTP流中的文档载荷按字节配额流式写入临时文件
// 入参: path 临时文件路径, r 文档载荷流, appendMode 是否追加, limit 本次最大允许写入字节数
// 返回: int64 本次写入字节数, error 写入或超限错误
func (s *Server) spoolPayload(path string, r io.Reader, appendMode bool, limit int64) (int64, error) {
	if limit < 0 {
		return 0, errSpoolLimitExceeded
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
	limited := io.LimitReader(r, limit+1)
	n, copyErr := io.Copy(f, limited)
	closeErr := f.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	if n > limit {
		return n, errSpoolLimitExceeded
	}
	return n, nil
}

// newJob 分配新作业记录、清理滞留超期作业并限制活跃未完成作业并发数
// 入参: name 作业名, user 发起用户名, format 声明格式, state 初始状态
// 返回: *jobState 作业状态快照，活跃作业超限时返回nil
func (s *Server) newJob(name, user, format string, state int32) *jobState {
	var stalePaths []string
	var stalePreps []*jobPrepare
	defer func() {
		for _, prep := range stalePreps {
			prep.cancel()
		}
		for _, p := range stalePaths {
			_ = os.Remove(p)
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	stalePaths, stalePreps = s.pruneStaleJobsLocked()
	active := 0
	for _, existing := range s.jobs {
		if existing.state != jobStateCompleted && existing.state != jobStateCanceled {
			active++
		}
	}
	if active >= maxPendingJobs {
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
	job := &jobState{
		id:        id,
		name:      name,
		user:      user,
		format:    format,
		state:     state,
		createdAt: s.uptimeSeconds(),
	}
	if !s.closed && s.options.OnPrepare != nil {
		job.prepare = s.startJobPrepareLocked(job)
	}
	s.jobs[id] = job
	s.jobOrder = append(s.jobOrder, id)
	s.trimJobsLocked()
	snapshot := *job
	return &snapshot
}

// startJobPrepareLocked 为新打印作业启动并行目标准备Goroutine，调用方持有s.mu
// 入参: job 新建作业状态
// 返回: *jobPrepare 作业准备同步对象
func (s *Server) startJobPrepareLocked(job *jobState) *jobPrepare {
	ctx, cancel := context.WithCancel(s.ctx)
	prep := &jobPrepare{
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	info := Job{ID: job.id, Name: job.name, Format: job.format}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(prep.done)
		deliver, err := s.options.OnPrepare(ctx, info)
		prep.deliver = deliver
		prep.err = err
		if deliver == nil || err != nil {
			cancel()
		}
	}()
	return prep
}

// completeJob 校验作业仍处于可完成状态后更新为已完成并返回快照，防止并发取消或重复入队
// 入参: id 作业编号, format 文档格式, totalBytes 载荷总字节数
// 返回: *jobState 作业状态快照, bool 是否允许继续入队处理
func (s *Server) completeJob(id int32, format string, totalBytes int64) (*jobState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[id]
	if job == nil {
		return nil, false
	}
	job.receiving = false
	if job.state == jobStateCanceled || job.state == jobStateCompleted {
		job.sourcePath = ""
		return nil, false
	}
	if format != "" {
		job.format = format
	}
	job.sourcePath = ""
	job.bytesCount = totalBytes
	job.state = jobStateCompleted
	job.completed = s.uptimeSeconds()
	snapshot := *job
	job.prepare = nil
	return &snapshot, true
}

// markJobCanceled 将指定作业标记为已取消
// 入参: id 作业编号
func (s *Server) markJobCanceled(id int32) {
	var prep *jobPrepare
	s.mu.Lock()
	if job := s.jobs[id]; job != nil {
		job.state = jobStateCanceled
		job.receiving = false
		job.sourcePath = ""
		prep = job.prepare
		job.prepare = nil
	}
	s.mu.Unlock()
	if prep != nil {
		prep.cancel()
	}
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
// 返回: []string 待删临时文件路径, []*jobPrepare 待取消准备任务
func (s *Server) pruneStaleJobsLocked() ([]string, []*jobPrepare) {
	now := s.uptimeSeconds()
	var paths []string
	var preps []*jobPrepare
	for _, job := range s.jobs {
		if job.state == jobStatePendingHeld && !job.receiving && now-job.createdAt >= staleJobAgeSec {
			job.state = jobStateCanceled
			if job.sourcePath != "" {
				paths = append(paths, job.sourcePath)
				job.sourcePath = ""
			}
			if job.prepare != nil {
				preps = append(preps, job.prepare)
				job.prepare = nil
			}
		}
	}
	return paths, preps
}

// trimJobsLocked 淘汰超出保留上限的已完成或已取消旧作业记录，保留所有活跃未完成作业，调用方持有s.mu
func (s *Server) trimJobsLocked() {
	if len(s.jobOrder) <= maxRetainedJobs {
		return
	}
	excess := len(s.jobOrder) - maxRetainedJobs
	kept := s.jobOrder[:0]
	for _, id := range s.jobOrder {
		if excess > 0 {
			job := s.jobs[id]
			if job == nil || job.state == jobStateCompleted || job.state == jobStateCanceled {
				delete(s.jobs, id)
				excess--
				continue
			}
		}
		kept = append(kept, id)
	}
	s.jobOrder = kept
}

// enqueueJob 将已完成接收的打印作业放入后台转换队列
// 入参: job 待转换作业
func (s *Server) enqueueJob(job queuedJob) {
	select {
	case s.queue <- job:
	case <-s.ctx.Done():
		if job.prepare != nil {
			job.prepare.cancel()
		}
		_ = os.Remove(job.sourcePath)
	}
}
