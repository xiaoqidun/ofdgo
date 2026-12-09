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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"errors"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo/internal/printer"
)

// errElevationCanceled 表示用户在系统授权弹窗中取消了提权操作
var errElevationCanceled = errors.New("已取消管理员授权")

// elevatedRequest 表示主进程通过命名管道向提权自身进程发送的白名单任务
type elevatedRequest struct {
	Action string `json:"action"`
	URL    string `json:"url,omitempty"`
}

// elevatedResponse 表示提权自身进程回传的执行结果
type elevatedResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// executeElevatedAction 在提权进程内仅分发编译期白名单中的内部Go函数
// 入参: req 白名单任务请求
// 返回: error 执行错误
func executeElevatedAction(req elevatedRequest) error {
	switch req.Action {
	case "printer.install":
		return printer.InstallSystemPrinter(req.URL)
	case "printer.uninstall":
		return printer.UninstallSystemPrinter()
	case "association.register":
		return associationError(applyAssociations(guigo.AssociationMachine, false))
	case "association.remove":
		return associationError(applyAssociations(guigo.AssociationMachine, true))
	default:
		return errors.New("不支持的特权任务")
	}
}
