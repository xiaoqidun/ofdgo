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
	switch scheme {
	case "ipp":
		scheme = "http"
	case "ipps":
		scheme = "https"
	}
	path := parsed.Path
	if path == "" {
		path = "/"
	}
	return scheme + "://" + strings.ToLower(parsed.Host) + strings.TrimRight(path, "/")
}

// validateSystemIPPURL 校验即将注册到系统打印队列的IPP地址合法性
// 入参: raw 原始地址文本
// 返回: string 校验后的可用地址, error 校验错误
func validateSystemIPPURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", errors.New("虚拟打印服务地址无效")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "ipp", "ipps":
	default:
		return "", errors.New("虚拟打印服务地址无效")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("虚拟打印服务地址无效")
	}
	if parsed.Path != IPPPath {
		return "", errors.New("虚拟打印服务端点无效")
	}
	var host string
	if strings.Contains(parsed.Host, ":") && !(strings.HasPrefix(parsed.Host, "[") && strings.HasSuffix(parsed.Host, "]")) {
		var portText string
		host, portText, err = net.SplitHostPort(parsed.Host)
		if err != nil || portText == "" {
			return "", errors.New("虚拟打印服务地址无效")
		}
		port, portErr := strconv.Atoi(portText)
		if portErr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText {
			return "", errors.New("虚拟打印服务端口无效")
		}
	} else {
		host = parsed.Hostname()
		if strings.HasPrefix(parsed.Host, "[") && net.ParseIP(host) == nil {
			return "", errors.New("虚拟打印服务地址无效")
		}
	}
	if !isValidSystemIPPHost(host) {
		return "", errors.New("虚拟打印服务主机无效")
	}
	return trimmed, nil
}

// isSystemIPPURLPrefix 判断文本是否带有http、https、ipp或ipps协议前缀
// 入参: raw 原始文本
// 返回: bool 是否为IPP地址前缀
func isSystemIPPURLPrefix(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "ipp://") || strings.HasPrefix(lower, "ipps://")
}

// isValidSystemIPPHost 判断主机是否为合法的IPv4/IPv6地址、主机名或域名
// 入参: host 主机名或IP文本
// 返回: bool 是否为合法目标主机
func isValidSystemIPPHost(host string) bool {
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified()
	}
	if strings.ContainsAny(host, ":[] \t\r\n/\\") {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if len(trimmed) == 0 || len(trimmed) > 253 {
		return false
	}
	for label := range strings.SplitSeq(trimmed, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := range len(label) {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if isAlphaNum {
				continue
			}
			if c == '-' && i > 0 && i < len(label)-1 {
				continue
			}
			return false
		}
	}
	return true
}
