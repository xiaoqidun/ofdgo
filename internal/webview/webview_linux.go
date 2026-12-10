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

//go:build !android && (amd64 || arm64)

package webview

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// instanceDirectory 解析数据目录的实际路径，使符号链接复用同一实例
// 入参: path 数据目录路径
// 返回: string 规范路径, error 路径解析错误
func instanceDirectory(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

// systemFontDirs 返回Linux系统及当前用户常用字体目录列表
// 返回: []string 字体目录列表
func systemFontDirs() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{"/usr/share/fonts", "/usr/local/share/fonts"}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".fonts"))
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" && home != "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if dataHome != "" {
		dirs = append(dirs, filepath.Join(dataHome, "fonts"))
	}
	for _, dir := range filepath.SplitList(os.Getenv("XDG_DATA_DIRS")) {
		if dir != "" {
			dirs = append(dirs, filepath.Join(dir, "fonts"))
		}
	}
	return dirs
}

// conversionMemory 预留系统内存后返回可用于新增转换的额度
// 返回: int64 可用字节数，查询失败时暂停扩容
func conversionMemory() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var total, available, free, buffers, cached int64
	var hasAvailable bool
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || value < 0 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = value << 10
		case "MemAvailable:":
			available = value << 10
			hasAvailable = true
		case "MemFree:":
			free = value << 10
		case "Buffers:":
			buffers = value << 10
		case "Cached:":
			cached = value << 10
		}
	}
	if total <= 0 {
		return 0
	}
	if !hasAvailable {
		available = free + buffers + cached
	}
	return max(0, available-total/8)
}

// lockTempDir 在临时目录内创建并持有进程级非阻塞独占锁，防止活跃目录被其他实例误删
// 入参: dir 临时目录路径
// 返回: *os.File 锁文件句柄, error 加锁错误
func lockTempDir(dir string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(dir, tempDirLockName), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// unlockTempDir 释放临时目录锁文件句柄
// 入参: file 锁文件句柄
func unlockTempDir(file *os.File) {
	if file == nil {
		return
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}
