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

//go:build (!js || !wasm) && !windows

package printer

import "errors"

// QuerySystemPrinter 返回非Windows平台的系统打印队列状态（不支持自动安装）
// 入参: targetURL 期望绑定的IPP服务地址
// 返回: SystemStatus 系统打印队列状态
func QuerySystemPrinter(targetURL string) SystemStatus {
	return SystemStatus{}
}

// InstallSystemPrinter 在非Windows平台返回不支持错误
// 入参: targetURL 期望绑定的IPP服务地址
// 返回: error 不支持错误
func InstallSystemPrinter(targetURL string) error {
	return errors.New("当前系统不支持自动添加虚拟打印机")
}

// UninstallSystemPrinter 在非Windows平台返回不支持错误
// 返回: error 不支持错误
func UninstallSystemPrinter() error {
	return errors.New("当前系统不支持自动移除虚拟打印机")
}
