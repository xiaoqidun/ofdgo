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

package webview

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// memoryStatusProc 查询系统物理内存和提交额度
var memoryStatusProc = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// instanceDirectory 解析数据目录的实际路径，使目录联接及大小写别名复用同一实例
// 入参: path 数据目录路径
// 返回: string 规范路径, error 路径解析错误
func instanceDirectory(path string) (string, error) {
	dir, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	buffer := make([]uint16, 256)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buffer)) {
			return strings.ToLower(windows.UTF16ToString(buffer[:n])), nil
		}
		buffer = make([]uint16, n+1)
	}
}

// systemFontDirs 返回Windows系统及当前用户字体目录列表
// 返回: []string 字体目录列表
func systemFontDirs() []string {
	var dirs []string
	if winDir := os.Getenv("WINDIR"); winDir != "" {
		dirs = append(dirs, filepath.Join(winDir, "Fonts"))
	} else {
		dirs = append(dirs, `C:\Windows\Fonts`)
	}
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		dirs = append(dirs, filepath.Join(localAppData, "Microsoft", "Windows", "Fonts"))
	}
	return dirs
}

// conversionMemory 预留系统内存后返回可用于新增转换的额度
// 返回: int64 可用字节数，查询失败时暂停扩容
func conversionMemory() int64 {
	status := struct {
		length           uint32
		load             uint32
		total            uint64
		available        uint64
		totalPage        uint64
		availablePage    uint64
		totalVirtual     uint64
		availableVirtual uint64
		extended         uint64
	}{}
	status.length = uint32(unsafe.Sizeof(status))
	ok, _, _ := memoryStatusProc.Call(uintptr(unsafe.Pointer(&status)))
	if ok == 0 {
		return 0
	}
	return max(0, int64(min(status.available, status.availablePage))-int64(status.total/8))
}

// lockTempDir 在临时目录内创建并持有进程级非阻塞独占锁，防止活跃目录被其他实例误删
// 入参: dir 临时目录路径
// 返回: *os.File 锁文件句柄, error 加锁错误
func lockTempDir(dir string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(dir, tempDirLockName), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	var ov windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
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
	var ov windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &ov)
	_ = file.Close()
}
