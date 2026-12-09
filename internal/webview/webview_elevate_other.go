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

//go:build linux && !android && (amd64 || arm64)

package webview

import "github.com/xiaoqidun/ofdgo/internal/printer"

// canElevate 返回当前平台是否支持按需拉起UAC提权进程
// 返回: bool 是否支持提权
func canElevate() bool {
	return false
}

// HandleElevated 在非Windows平台直接返回未拦截
// 入参: args 命令行参数列表
// 返回: int 退出码, bool 是否为内部提权任务
func HandleElevated(args []string) (int, bool) {
	return 0, false
}

// runElevated 在非Windows平台不支持UAC提权
// 入参: req 白名单任务请求
// 返回: error 权限错误
func runElevated(req elevatedRequest) error {
	return printer.ErrElevationRequired
}
