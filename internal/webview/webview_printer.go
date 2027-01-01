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
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo/internal/printer"
)

// virtualPrinterStatus 返回给桌面前端的虚拟打印配置、运行状态与系统队列状态
type virtualPrinterStatus struct {
	Enabled       bool                 `json:"enabled"`
	SaveMode      string               `json:"saveMode"`
	SaveDirectory string               `json:"saveDirectory"`
	ListenAddress string               `json:"listenAddress"`
	Running       bool                 `json:"running"`
	External      bool                 `json:"external,omitempty"`
	URLs          []string             `json:"urls"`
	System        printer.SystemStatus `json:"system"`
	Error         string               `json:"error,omitempty"`
}

// sameListenPort 判断两个监听地址是否使用相同端口
// 入参: a 监听地址A, b 监听地址B
// 返回: bool 端口相同且非空时返回true
func sameListenPort(a, b string) bool {
	_, portA, errA := net.SplitHostPort(a)
	_, portB, errB := net.SplitHostPort(b)
	return errA == nil && errB == nil && portA != "" && portA == portB
}

// startVirtualPrinterOnBoot 在宿主启动阶段按配置拉起本地IPP虚拟打印服务，失败仅记录错误不阻断主界面
// 入参: ctx 运行Context
func (h *host) startVirtualPrinterOnBoot(ctx context.Context) {
	h.printerOpMu.Lock()
	defer h.printerOpMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	h.configMu.Lock()
	cfg := h.config.VirtualPrinter
	h.configMu.Unlock()
	if !cfg.Enabled {
		return
	}
	h.printerMu.Lock()
	if h.printerClosed || h.printerServer != nil {
		h.printerMu.Unlock()
		return
	}
	h.printerMu.Unlock()
	srv, err := h.newVirtualPrinterServer(ctx, cfg.ListenAddress)
	if err != nil {
		if printer.Probe(cfg.ListenAddress) == "" {
			h.printerMu.Lock()
			h.printerError = err.Error()
			h.printerMu.Unlock()
		}
		return
	}
	h.printerMu.Lock()
	h.printerServer = srv
	h.printerError = ""
	h.printerMu.Unlock()
}

// stopVirtualPrinter 关闭正在运行的本地IPP虚拟打印服务并清理临时目录
func (h *host) stopVirtualPrinter() {
	h.printerOpMu.Lock()
	defer h.printerOpMu.Unlock()
	h.printerMu.Lock()
	h.printerClosed = true
	srv := h.printerServer
	h.printerServer = nil
	h.printerError = ""
	h.printerMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// queryVirtualPrinter 返回当前虚拟打印配置、运行状态、可访问地址与系统队列状态
// 返回: virtualPrinterStatus 虚拟打印状态
func (h *host) queryVirtualPrinter() virtualPrinterStatus {
	h.configMu.Lock()
	cfg := h.config.VirtualPrinter
	h.configMu.Unlock()
	h.printerMu.Lock()
	srv := h.printerServer
	errText := h.printerError
	h.printerMu.Unlock()
	var urls []string
	running := srv != nil
	external := false
	if srv != nil {
		urls = srv.URLs()
	} else {
		urls = printer.ServiceURLs(cfg.ListenAddress)
		if printer.Probe(cfg.ListenAddress) != "" {
			running = true
			external = true
			errText = ""
		}
	}
	targetURL := ""
	if len(urls) > 0 {
		targetURL = urls[0]
	}
	return virtualPrinterStatus{
		Enabled:       cfg.Enabled,
		SaveMode:      cfg.SaveMode,
		SaveDirectory: cfg.SaveDirectory,
		ListenAddress: cfg.ListenAddress,
		Running:       running,
		External:      external,
		URLs:          urls,
		System:        printer.QuerySystemPrinter(targetURL),
		Error:         errText,
	}
}

// acquirePrinterDialog 获取虚拟打印保存对话框串行令牌并支持排队期间响应Context取消
// 入参: ctx 调用Context
// 返回: func() 令牌释放函数, error 取消错误
func (h *host) acquirePrinterDialog(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.printerDialogMu.Lock()
	if h.printerDialogSem == nil {
		h.printerDialogSem = make(chan struct{}, 1)
	}
	sem := h.printerDialogSem
	h.printerDialogMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// rollbackVirtualPrinter 在同端口切换或保存失败后尝试恢复原监听地址服务
// 入参: listenAddr 原监听地址
func (h *host) rollbackVirtualPrinter(listenAddr string) {
	srv, err := h.newVirtualPrinterServer(context.Background(), listenAddr)
	h.printerMu.Lock()
	if err == nil && !h.printerClosed {
		h.printerServer = srv
		h.printerError = ""
		h.printerMu.Unlock()
		return
	}
	if err != nil {
		h.printerError = fmt.Sprintf("回滚虚拟打印服务失败: %v", err)
	}
	h.printerMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// updateVirtualPrinter 校验、热应用并持久化虚拟打印配置，同端口切换先停旧再启新并在失败时自动回滚
// 入参: raw 前端传入配置
// 返回: virtualPrinterStatus 最新状态, error 校验、启动或保存错误
func (h *host) updateVirtualPrinter(raw applicationVirtualPrinter) (virtualPrinterStatus, error) {
	next, err := raw.normalize()
	if err != nil {
		return virtualPrinterStatus{}, err
	}
	h.printerOpMu.Lock()
	defer h.printerOpMu.Unlock()
	h.configMu.Lock()
	previous := h.config.VirtualPrinter
	h.configMu.Unlock()
	h.printerMu.Lock()
	if h.printerClosed {
		h.printerMu.Unlock()
		return virtualPrinterStatus{}, errors.New("宿主已关闭")
	}
	oldSrv := h.printerServer
	h.printerMu.Unlock()
	var startedSrv *printer.Server
	var closeOld bool
	var stoppedOld bool
	var clearError bool
	if !next.Enabled {
		closeOld = oldSrv != nil
		clearError = true
	} else if oldSrv == nil && printer.Probe(next.ListenAddress) != "" {
		if previous.ListenAddress != next.ListenAddress {
			return virtualPrinterStatus{}, errors.New("目标地址已有打印服务运行")
		}
		clearError = true
	} else if oldSrv == nil || previous.ListenAddress != next.ListenAddress {
		if oldSrv != nil && sameListenPort(previous.ListenAddress, next.ListenAddress) {
			h.printerMu.Lock()
			if h.printerServer == oldSrv {
				h.printerServer = nil
			}
			h.printerMu.Unlock()
			_ = oldSrv.Close()
			stoppedOld = true
		}
		srv, startErr := h.newVirtualPrinterServer(context.Background(), next.ListenAddress)
		if startErr != nil {
			occupied := printer.Probe(next.ListenAddress) != ""
			if stoppedOld {
				h.rollbackVirtualPrinter(previous.ListenAddress)
			}
			if occupied {
				return virtualPrinterStatus{}, errors.New("目标地址已有打印服务运行")
			}
			return virtualPrinterStatus{}, fmt.Errorf("启动虚拟打印服务失败: %w", startErr)
		}
		startedSrv = srv
		closeOld = oldSrv != nil && !stoppedOld
		clearError = true
	}
	h.configMu.Lock()
	var saveErr error
	if h.config.VirtualPrinter != next {
		updated := h.config
		updated.VirtualPrinter = next
		saveErr = h.saveConfigLocked(updated)
	}
	h.configMu.Unlock()
	if saveErr != nil {
		if startedSrv != nil {
			_ = startedSrv.Close()
		}
		if stoppedOld {
			h.rollbackVirtualPrinter(previous.ListenAddress)
		}
		return virtualPrinterStatus{}, saveErr
	}
	if startedSrv != nil || closeOld || clearError {
		h.printerMu.Lock()
		if startedSrv != nil {
			h.printerServer = startedSrv
		} else if closeOld {
			h.printerServer = nil
		}
		if clearError {
			h.printerError = ""
		}
		h.printerMu.Unlock()
	}
	if closeOld && oldSrv != nil {
		_ = oldSrv.Close()
	}
	return h.queryVirtualPrinter(), nil
}

// installSystemPrinter 向本机系统添加或更新虚拟打印机队列，权限不足时按需拉起自身特权执行
// 返回: virtualPrinterStatus 最新虚拟打印状态, error 安装错误
func (h *host) installSystemPrinter() (virtualPrinterStatus, error) {
	h.printerOpMu.Lock()
	defer h.printerOpMu.Unlock()
	h.printerMu.Lock()
	srv := h.printerServer
	h.printerMu.Unlock()
	var urls []string
	if srv != nil {
		urls = srv.URLs()
	} else {
		h.configMu.Lock()
		listenAddr := h.config.VirtualPrinter.ListenAddress
		h.configMu.Unlock()
		if printer.Probe(listenAddr) != "" {
			urls = printer.ServiceURLs(listenAddr)
		}
	}
	if len(urls) == 0 {
		return virtualPrinterStatus{}, errors.New("请先开启打印服务")
	}
	targetURL := urls[0]
	err := printer.InstallSystemPrinter(targetURL)
	if errors.Is(err, printer.ErrElevationRequired) {
		err = runElevated(elevatedRequest{Action: "printer.install", URL: targetURL})
	}
	if errors.Is(err, errElevationCanceled) {
		return h.queryVirtualPrinter(), nil
	}
	if err != nil {
		return virtualPrinterStatus{}, err
	}
	return h.queryVirtualPrinter(), nil
}

// uninstallSystemPrinter 从本机系统移除虚拟打印机队列，权限不足时按需拉起自身特权执行
// 返回: virtualPrinterStatus 最新虚拟打印状态, error 移除错误
func (h *host) uninstallSystemPrinter() (virtualPrinterStatus, error) {
	h.printerOpMu.Lock()
	defer h.printerOpMu.Unlock()
	err := printer.UninstallSystemPrinter()
	if errors.Is(err, printer.ErrElevationRequired) {
		err = runElevated(elevatedRequest{Action: "printer.uninstall"})
	}
	if errors.Is(err, errElevationCanceled) {
		return h.queryVirtualPrinter(), nil
	}
	if err != nil {
		return virtualPrinterStatus{}, err
	}
	return h.queryVirtualPrinter(), nil
}

// pickVirtualPrinterDirectory 调用系统原生目录对话框选取虚拟打印保存目录
// 入参: ctx 调用Context
// 返回: string 目录路径，取消时返回空字符串, error 对话框错误
func (h *host) pickVirtualPrinterDirectory(ctx context.Context) (string, error) {
	window := h.waitWindow()
	if window == nil {
		return "", fmt.Errorf("窗口尚未就绪")
	}
	h.configMu.Lock()
	defaultPath := h.config.VirtualPrinter.SaveDirectory
	h.configMu.Unlock()
	dir, err := window.OpenDirectory(ctx, guigo.DialogOptions{Title: "选择虚拟打印保存目录", DefaultPath: defaultPath})
	if errors.Is(err, guigo.ErrCanceled) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return dir, nil
}

// newVirtualPrinterServer 使用宿主共享运行时创建并启动本地IPP 2.0虚拟打印服务
// 入参: ctx 生命周期Context, listenAddr 监听地址
// 返回: *printer.Server 服务实例, error 启动错误
func (h *host) newVirtualPrinterServer(ctx context.Context, listenAddr string) (*printer.Server, error) {
	if h.startPrinterFn != nil {
		return h.startPrinterFn(ctx, listenAddr)
	}
	return printer.Start(ctx, printer.Options{
		ListenAddr:     listenAddr,
		Name:           printer.DefaultName,
		Mode:           printer.ModeDesktop,
		Runtime:        h.runtime,
		ConvertWorkers: min(4, max(2, runtime.GOMAXPROCS(0)/2)),
		OnPrepare:      h.prepareVirtualPrinterOutput,
		OnError: func(err error) {
			h.emit("ofdgo.error", err.Error())
		},
	})
}

// prepareVirtualPrinterOutput 在收到打印作业时立即确定保存目标，弹窗模式与后台OFD转换并行执行
// 入参: ctx 作业准备Context, job 打印作业信息
// 返回: func(context.Context, printer.Output) error 交付回调, error 准备错误
func (h *host) prepareVirtualPrinterOutput(ctx context.Context, job printer.Job) (func(context.Context, printer.Output) error, error) {
	h.configMu.Lock()
	cfg := h.config.VirtualPrinter
	h.configMu.Unlock()
	if cfg.SaveMode == "silent" && cfg.SaveDirectory != "" {
		dir := cfg.SaveDirectory
		return func(deliverCtx context.Context, out printer.Output) error {
			if err := deliverCtx.Err(); err != nil {
				return err
			}
			_, err := printer.SaveToDirectory(out.Path, dir, out.JobName)
			return err
		}, nil
	}
	releaseDialog, err := h.acquirePrinterDialog(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseDialog()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	window := h.waitWindow()
	if window == nil {
		return nil, guigo.ErrClosed
	}
	opts := guigo.DialogOptions{
		Title:       "保存OFD文档",
		DefaultName: printer.SanitizeFileName(job.Name) + ".ofd",
		Filters:     []guigo.FileFilter{{Name: "OFD文档", Pattern: "*.ofd"}},
	}
	targetPath, err := h.promptVirtualPrinterPath(ctx, opts, window.Activate, window.SaveFile)
	if errors.Is(err, guigo.ErrCanceled) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(filepath.Ext(targetPath), ".ofd") {
		targetPath += ".ofd"
	}
	return func(deliverCtx context.Context, out printer.Output) error {
		return printer.SaveToFileContext(deliverCtx, out.Path, targetPath)
	}, nil
}

// promptVirtualPrinterPath 唤起主窗口并等待保存对话框空闲后获取目标路径，繁忙时提示先关闭当前对话框
// 入参: ctx 作业准备Context, opts 保存对话框选项, activate 窗口激活回调, saveFile 保存对话框回调
// 返回: string 目标文件路径, error 取消或对话框错误
func (h *host) promptVirtualPrinterPath(ctx context.Context, opts guigo.DialogOptions, activate func() error, saveFile func(context.Context, guigo.DialogOptions) (guigo.SaveResult, error)) (string, error) {
	if activate != nil {
		_ = activate()
	}
	var retryTimer *time.Timer
	busyNotified := false
	for {
		result, err := saveFile(ctx, opts)
		if !errors.Is(err, guigo.ErrDialogBusy) {
			return result.Path, err
		}
		if !busyNotified {
			busyNotified = true
			h.emit("ofdgo.error", "当前已有打开的对话框，请先关闭后再保存虚拟打印文档")
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(250 * time.Millisecond)
			defer retryTimer.Stop()
		} else {
			retryTimer.Reset(250 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-retryTimer.C:
		}
	}
}
