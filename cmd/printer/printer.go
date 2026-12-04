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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xiaoqidun/ofdgo"
	"github.com/xiaoqidun/ofdgo/internal/build"
	"github.com/xiaoqidun/ofdgo/internal/printer"
)

func main() {
	listen := flag.String("listen", printer.DefaultListenAddr, "监听地址")
	output := flag.String("output", "./output", "输出目录")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *listen, *output, os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "运行失败：%v\n", err)
		os.Exit(1)
	}
}

// run 启动独立IPP打印服务器并阻塞至Context取消后优雅关闭
// 入参: ctx 生命周期Context, listenAddr 监听地址, outputDir 输出目录, stdout 标准输出, stderr 错误输出
// 返回: error 启动或关闭错误
func run(ctx context.Context, listenAddr, outputDir string, stdout, stderr io.Writer) error {
	srv, rt, err := startPrinter(ctx, listenAddr, outputDir, stdout, stderr)
	if err != nil {
		return err
	}
	defer rt.Clear()
	<-ctx.Done()
	return srv.Close()
}

// startPrinter 准备输出目录并启动复用共享运行时的IPP打印服务
// 入参: ctx 生命周期Context, listenAddr 监听地址, outputDir 输出目录, stdout 标准输出, stderr 错误输出
// 返回: *printer.Server 服务实例, *ofdgo.Runtime 共享运行时, error 启动错误
func startPrinter(ctx context.Context, listenAddr, outputDir string, stdout, stderr io.Writer) (*printer.Server, *ofdgo.Runtime, error) {
	absDir, err := prepareOutputDir(outputDir)
	if err != nil {
		return nil, nil, err
	}
	rt, err := ofdgo.NewRuntime(ofdgo.RuntimeOptions{})
	if err != nil {
		return nil, nil, err
	}
	srv, err := printer.Start(ctx, printer.Options{
		ListenAddr: listenAddr,
		Name:       printer.DefaultName,
		Mode:       printer.ModeStandalone,
		Runtime:    rt,
		OnOutput: func(_ context.Context, out printer.Output) error {
			saved, saveErr := printer.SaveToDirectory(out.Path, absDir, out.JobName)
			if saveErr != nil {
				return saveErr
			}
			_, _ = fmt.Fprintf(stdout, "打印完成：%s（作业%d，%d页）\n", saved, out.JobID, out.Pages)
			return nil
		},
		OnError: func(err error) {
			_, _ = fmt.Fprintf(stderr, "打印失败：%v\n", err)
		},
	})
	if err != nil {
		rt.Clear()
		if printer.Probe(listenAddr) != "" {
			return nil, nil, errors.New("打印机运行中")
		}
		return nil, nil, err
	}
	_, _ = fmt.Fprintf(stdout, "构建版本：%s\n打印服务：%s\n输出目录：%s\n", build.DisplayVersion(), printer.DefaultName, absDir)
	for _, url := range srv.URLs() {
		_, _ = fmt.Fprintf(stdout, "服务地址：%s\n", url)
	}
	return srv, rt, nil
}

// prepareOutputDir 规范化并校验输出目录，目录不存在时自动创建
// 入参: raw 原始输出目录路径
// 返回: string 绝对目录路径, error 校验或创建错误
func prepareOutputDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "./output"
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("解析目录失败：%w", err)
	}
	info, err := os.Stat(absDir)
	if err == nil {
		if !info.IsDir() {
			return "", errors.New("路径不是目录")
		}
		return absDir, nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("读取目录失败：%w", err)
	}
	if err := os.MkdirAll(absDir, 0755); err != nil {
		return "", fmt.Errorf("创建目录失败：%w", err)
	}
	return absDir, nil
}
