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
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// ErrElevationRequired 表示当前操作需要管理员权限
var ErrElevationRequired = errors.New("需要管理员权限")

// SystemStatus 描述本机系统打印队列的支持能力与当前安装状态
type SystemStatus struct {
	Supported bool   `json:"supported"`
	Available bool   `json:"available"`
	Installed bool   `json:"installed"`
	Complete  bool   `json:"complete"`
	Error     string `json:"error,omitempty"`
}

// normalizeSystemIPPURL 规范化用于比对与注册的系统IPP地址
// 入参: raw 原始地址文本
// 返回: string 规范化后的地址文本
func normalizeSystemIPPURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return strings.TrimRight(strings.ToLower(trimmed), "/")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "ipp" {
		scheme = "http"
	}
	path := parsed.Path
	if path == "" {
		path = "/"
	}
	return scheme + "://" + strings.ToLower(parsed.Host) + strings.TrimRight(path, "/")
}

// validateSystemIPPURL 校验即将注册到系统打印队列的IPP地址合法性，仅允许指向本机监听端点
// 入参: raw 原始地址文本
// 返回: string 校验后的可用地址, error 校验错误
func validateSystemIPPURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "ipp") || parsed.Host == "" {
		return "", errors.New("虚拟打印服务地址无效")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("虚拟打印服务地址无效")
	}
	if parsed.Path != IPPPath {
		return "", errors.New("虚拟打印服务端点无效")
	}
	host, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		return "", errors.New("虚拟打印服务地址无效")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("虚拟打印服务端口无效")
	}
	if !isAllowedSystemIPPHost(host) {
		return "", errors.New("系统打印队列仅允许绑定本机地址")
	}
	return trimmed, nil
}

// isSystemIPPURLPrefix 判断文本是否带有http或ipp协议前缀
// 入参: raw 原始文本
// 返回: bool 是否为IPP地址前缀
func isSystemIPPURLPrefix(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "ipp://")
}

// isAllowedSystemIPPHost 判断主机是否为本机回环或本机有效网卡IP地址
// 入参: host 主机名或IP文本
// 返回: bool 是否为允许的本机地址
func isAllowedSystemIPPHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if ok && ipNet.IP.Equal(ip) {
			return true
		}
	}
	return false
}
