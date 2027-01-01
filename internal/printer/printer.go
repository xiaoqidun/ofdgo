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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiaoqidun/ofdgo"
)

// 虚拟打印服务默认监听地址、名称、端点路径、运行模式与协议头上限
const (
	DefaultListenAddr   = "127.0.0.1:8631"
	DefaultName         = "OFDGo Virtual Printer"
	IPPPath             = "/ipp/print"
	ModeStandalone      = "standalone"
	ModeDesktop         = "desktop"
	headerPrinterMode   = "X-OFDGo-Printer"
	maxRetainedJobs     = 64
	maxConvertWorkers   = 16
	staleJobAgeSec      = 600
	maxIPPHeaderBytes   = 1 << 20
	spoolCopyBufSize    = 128 << 10
	maxSaveNameAttempts = 10000
)

// Options 配置纯Go无依赖IPP 2.0虚拟打印服务参数
type Options struct {
	ListenAddr     string
	Name           string
	Mode           string
	Runtime        *ofdgo.Runtime
	ConvertWorkers int
	MaxSpoolBytes  int64
	OnPrepare      func(context.Context, Job) (func(context.Context, Output) error, error)
	OnOutput       func(context.Context, Output) error
	OnError        func(error)
}

// Job 保存已通过格式校验待处理的虚拟打印作业基本信息
type Job struct {
	ID     int32
	Name   string
	Format string
}

// Output 保存单次虚拟打印转换完成后的临时OFD结果及作业信息
type Output struct {
	JobID   int32
	JobName string
	Format  string
	Path    string
	Pages   int
}

// jobPrepare 管理单个打印作业目标准备完成的同步状态
type jobPrepare struct {
	done    chan struct{}
	deliver func(context.Context, Output) error
	err     error
}

// jobState 保存单个IPP作业的生命周期状态与临时文件信息
type jobState struct {
	id           int32
	name         string
	user         string
	format       string
	state        int32
	createdAt    int32
	processingAt int32
	completed    int32
	pages        int
	sourcePath   string
	bytesCount   int64
	receiving    bool
	ctx          context.Context
	cancel       context.CancelCauseFunc
	prepare      *jobPrepare
}

// queuedJob 表示等待后台转换池转换并异步交付的打印作业
type queuedJob struct {
	id         int32
	name       string
	format     string
	sourcePath string
	ctx        context.Context
	prepare    *jobPrepare
}

// Server 提供基于标准库net/http的IPP 2.0虚拟打印服务与异步OFD转换队列
type Server struct {
	options            Options
	uuid               string
	startedAt          time.Time
	tempDir            string
	listener           net.Listener
	httpSrv            *http.Server
	ctx                context.Context
	cancel             context.CancelFunc
	queueMu            sync.Mutex
	queue              []queuedJob
	queueHead          int
	queueNotify        chan struct{}
	wg                 sync.WaitGroup
	reqWG              sync.WaitGroup
	mu                 sync.Mutex
	nextJobID          int32
	jobs               map[int32]*jobState
	jobOrder           []int32
	closed             bool
	printerAttrsMid    []byte
	printerAttrsSuffix []byte
}

// ValidateListenAddr 校验并规范化host:port监听地址，端口需在1至65535之间
// 入参: listenAddr 监听地址文本
// 返回: string 规范化后的监听地址, error 校验错误
func ValidateListenAddr(listenAddr string) (string, error) {
	return normalizeListenAddr(listenAddr, false)
}

// normalizeListenAddr 校验并规范化监听地址，可选允许端口0由系统分配随机端口
// 入参: raw 原始监听地址文本, allowZeroPort 是否允许端口0
// 返回: string 规范化后的监听地址, error 校验错误
func normalizeListenAddr(raw string, allowZeroPort bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("监听地址不能为空")
	}
	host, portText, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", errors.New("监听地址格式无效，需为主机:端口")
	}
	port, err := strconv.Atoi(portText)
	minPort := 1
	if allowZeroPort {
		minPort = 0
	}
	if err != nil || port < minPort || port > 65535 {
		return "", errors.New("监听端口需在1至65535之间")
	}
	if host != "" {
		if strings.EqualFold(host, "localhost") {
			host = "localhost"
		} else if ip := net.ParseIP(host); ip != nil {
			host = ip.String()
		} else {
			return "", errors.New("监听主机需为空、localhost或有效IP地址")
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// ServiceURLs 根据监听地址生成可用于客户端添加打印机的完整IPP地址列表
// 入参: listen 监听地址文本
// 返回: []string 可访问的IPP服务地址列表
func ServiceURLs(listen string) []string {
	return serviceURLs(listen, false)
}

// serviceURLs 按监听地址与协议栈能力生成可访问的IPP服务地址列表
// 入参: listen 监听地址文本, ipv4Only 是否仅列IPv4地址
// 返回: []string 可访问的IPP服务地址列表
func serviceURLs(listen string, ipv4Only bool) []string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil || port == "" {
		return nil
	}
	if host != "" && !strings.EqualFold(host, "localhost") {
		if ip := net.ParseIP(host); ip != nil {
			host = ip.String()
		}
	}
	if host == "0.0.0.0" {
		ipv4s, _ := localInterfaceIPs()
		urls := make([]string, 0, 1+len(ipv4s))
		urls = append(urls, "http://"+net.JoinHostPort("127.0.0.1", port)+IPPPath)
		for _, ip := range ipv4s {
			urls = append(urls, "http://"+net.JoinHostPort(ip, port)+IPPPath)
		}
		return urls
	}
	if host == "" || host == "::" {
		ipv4s, ipv6s := localInterfaceIPs()
		urls := make([]string, 0, 2+len(ipv4s)+len(ipv6s))
		urls = append(urls, "http://"+net.JoinHostPort("127.0.0.1", port)+IPPPath)
		for _, ip := range ipv4s {
			urls = append(urls, "http://"+net.JoinHostPort(ip, port)+IPPPath)
		}
		if !ipv4Only {
			urls = append(urls, "http://"+net.JoinHostPort("::1", port)+IPPPath)
			for _, ip := range ipv6s {
				urls = append(urls, "http://"+net.JoinHostPort(ip, port)+IPPPath)
			}
		}
		return urls
	}
	if strings.EqualFold(host, "localhost") {
		host = "localhost"
	}
	return []string{"http://" + net.JoinHostPort(host, port) + IPPPath}
}

// localInterfaceIPs 枚举本机活动网络接口的非回环IPv4与全局单播IPv6地址
// 返回: []string 排序后的IPv4地址列表, []string 排序后的IPv6地址列表
func localInterfaceIPs() ([]string, []string) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	seen4 := make(map[string]struct{})
	seen6 := make(map[string]struct{})
	var ipv4s, ipv6s []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			if v4 := ipNet.IP.To4(); v4 != nil {
				if v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsUnspecified() {
					continue
				}
				text := v4.String()
				if _, exists := seen4[text]; !exists {
					seen4[text] = struct{}{}
					ipv4s = append(ipv4s, text)
				}
				continue
			}
			ip := ipNet.IP.To16()
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || !ip.IsGlobalUnicast() {
				continue
			}
			text := ip.String()
			if _, exists := seen6[text]; !exists {
				seen6[text] = struct{}{}
				ipv6s = append(ipv6s, text)
			}
		}
	}
	sort.Strings(ipv4s)
	sort.Strings(ipv6s)
	return ipv4s, ipv6s
}

// Probe 探测指定监听地址上是否已有OFDGo虚拟打印服务运行并返回其模式标识
// 入参: listenAddr 监听地址文本
// 返回: string 运行模式标识，未命中时返回空字符串
func Probe(listenAddr string) string {
	trimmed := strings.TrimSpace(listenAddr)
	if trimmed == "" {
		trimmed = DefaultListenAddr
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil || port == "" || port == "0" {
		return ""
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	endpoint := "http://" + net.JoinHostPort(host, port) + IPPPath
	req, err := http.NewRequest(http.MethodHead, endpoint, nil)
	if err != nil {
		return ""
	}
	client := &http.Client{
		Timeout: 300 * time.Millisecond,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	_ = resp.Body.Close()
	mode := strings.TrimSpace(resp.Header.Get(headerPrinterMode))
	if mode == ModeStandalone || mode == ModeDesktop {
		return mode
	}
	return ""
}

// Start 创建并启动本地或局域网IPP 2.0虚拟打印服务
// 入参: parent 生命周期Context, options 服务配置
// 返回: *Server 已启动的服务实例, error 启动错误
func Start(parent context.Context, options Options) (*Server, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	listenAddr := strings.TrimSpace(options.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	normalizedAddr, err := normalizeListenAddr(listenAddr, true)
	if err != nil {
		return nil, err
	}
	options.ListenAddr = normalizedAddr
	if strings.TrimSpace(options.Name) == "" {
		options.Name = DefaultName
	}
	if options.Mode != ModeDesktop {
		options.Mode = ModeStandalone
	}
	listener, err := net.Listen("tcp", options.ListenAddr)
	if err != nil {
		return nil, err
	}
	tempDir, err := os.MkdirTemp("", "ofdgo-printer-*")
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	workers := options.ConvertWorkers
	if workers <= 0 {
		workers = min(max(runtime.GOMAXPROCS(0), 2), 4)
	}
	if workers > maxConvertWorkers {
		workers = maxConvertWorkers
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Server{
		options:     options,
		uuid:        stableUUID(options.Name),
		startedAt:   time.Now(),
		tempDir:     tempDir,
		listener:    listener,
		ctx:         ctx,
		cancel:      cancel,
		queueNotify: make(chan struct{}, 1),
		nextJobID:   1,
		jobs:        make(map[int32]*jobState),
	}
	s.initPrinterAttrCache()
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	s.wg.Add(1 + workers)
	go func() {
		defer s.wg.Done()
		if serveErr := s.httpSrv.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			s.reportError(serveErr)
		}
	}()
	for range workers {
		go func() {
			defer s.wg.Done()
			s.runConvertWorker()
		}()
	}
	return s, nil
}

// stableUUID 基于打印机名称生成符合RFC 4122格式的稳定URN UUID
// 入参: name 打印机名称
// 返回: string urn:uuid字符串
func stableUUID(name string) string {
	sum := sha256.Sum256([]byte("ofdgo-ipp-printer:" + name))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// Addr 返回服务实际监听的TCP网络地址
// 返回: string 实际监听地址
func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

// URLs 返回当前运行服务的可访问IPP地址列表
// 返回: []string 可访问地址列表
func (s *Server) URLs() []string {
	ipv4Only := false
	if tcpAddr, ok := s.listener.Addr().(*net.TCPAddr); ok && tcpAddr.IP != nil && tcpAddr.IP.To4() != nil {
		ipv4Only = true
	}
	listenHost, _, err := net.SplitHostPort(s.options.ListenAddr)
	if err != nil {
		return serviceURLs(s.Addr(), ipv4Only)
	}
	_, actualPort, err := net.SplitHostPort(s.Addr())
	if err != nil {
		return serviceURLs(s.options.ListenAddr, ipv4Only)
	}
	return serviceURLs(net.JoinHostPort(listenHost, actualPort), ipv4Only)
}

// Close 停止IPP服务、等待后台任务退出并彻底清理临时目录
// 返回: error 关闭错误
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	err := s.httpSrv.Close()
	s.reqWG.Wait()
	s.wg.Wait()
	s.queueMu.Lock()
	s.queue = nil
	s.queueHead = 0
	s.queueMu.Unlock()
	_ = os.RemoveAll(s.tempDir)
	return err
}

// reportError 安全分发服务异步错误
// 入参: err 错误对象
func (s *Server) reportError(err error) {
	if err != nil && s.options.OnError != nil {
		s.options.OnError(err)
	}
}

// queuedJobCount 返回当前尚未到达终态的活跃作业数量
// 返回: int32 活跃作业数
func (s *Server) queuedJobCount() int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int32
	for _, job := range s.jobs {
		if !isTerminalJobState(job.state) {
			count++
		}
	}
	return count
}

// uptimeSeconds 返回服务已运行时长秒数，最小为1
// 返回: int32 运行秒数
func (s *Server) uptimeSeconds() int32 {
	sec := int32(time.Since(s.startedAt).Seconds())
	if sec < 1 {
		return 1
	}
	return sec
}
