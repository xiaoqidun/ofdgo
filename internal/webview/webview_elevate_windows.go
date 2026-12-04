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

//go:build windows && amd64

package webview

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows内部提权参数、命名管道及ShellExecuteExW系统标志常量
const (
	elevateArgFlag            = "--elevate"
	elevatePipePrefix         = `\\.\pipe\ofdgo-`
	seeMaskNoCloseProcess     = 0x00000040
	seeMaskNoConsole          = 0x00008000
	swHide                    = 0
	pipeAccessDuplex          = 0x00000003
	fileFlagFirstPipeInstance = 0x00080000
	pipeTypeByte              = 0x00000000
	pipeReadModeByte          = 0x00000000
	pipeWait                  = 0x00000000
	pipeRejectRemoteClients   = 0x00000008
	securitySQOSPresent       = 0x00100000
	securityAnonymous         = 0x00000000
)

// Windows Shell系统动态库句柄与ShellExecuteExW函数入口
var (
	modShell32          = windows.NewLazySystemDLL("shell32.dll")
	procShellExecuteExW = modShell32.NewProc("ShellExecuteExW")
)

// shellExecuteInfo 对应Win32 SHELLEXECUTEINFOW结构体内存布局
type shellExecuteInfo struct {
	cbSize         uint32
	fMask          uint32
	hwnd           uintptr
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       uintptr
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      uintptr
	dwHotKey       uint32
	hIconOrMonitor uintptr
	hProcess       windows.Handle
}

// HandleElevated 拦截内部--elevate参数，连接纯内存管道执行白名单Go函数后静默退出
// 入参: args 命令行参数列表
// 返回: int 进程退出码, bool 是否已由提权处理器接管
func HandleElevated(args []string) (int, bool) {
	if len(args) != 2 || args[0] != elevateArgFlag || !isValidElevateToken(args[1]) {
		return 0, false
	}
	pipe, err := openElevatedPipe(elevatePipePrefix + args[1])
	if err != nil {
		return 1, true
	}
	defer pipe.Close()
	var req elevatedRequest
	if err := json.NewDecoder(pipe).Decode(&req); err != nil {
		writeElevatedPipeResponse(pipe, elevatedResponse{OK: false, Error: "任务参数无效"})
		return 1, true
	}
	if err := executeElevatedAction(req); err != nil {
		writeElevatedPipeResponse(pipe, elevatedResponse{OK: false, Error: err.Error()})
		return 1, true
	}
	writeElevatedPipeResponse(pipe, elevatedResponse{OK: true})
	return 0, true
}

// runElevated 通过一次性纯内存命名管道拉起自身特权进程执行白名单内部函数
// 入参: req 白名单任务请求
// 返回: error 提权取消或执行错误
func runElevated(req elevatedRequest) error {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(raw[:])
	pipeNamePtr, err := windows.UTF16PtrFromString(elevatePipePrefix + token)
	if err != nil {
		return err
	}
	pipe, err := windows.CreateNamedPipe(
		pipeNamePtr,
		pipeAccessDuplex|fileFlagFirstPipeInstance|windows.FILE_FLAG_OVERLAPPED,
		pipeTypeByte|pipeReadModeByte|pipeWait|pipeRejectRemoteClients,
		1,
		4096,
		4096,
		0,
		nil,
	)
	if err != nil {
		return fmt.Errorf("创建通信管道失败: %w", err)
	}
	defer windows.CloseHandle(pipe)
	connectEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(connectEvent)
	connectOv := windows.Overlapped{HEvent: connectEvent}
	connectErr := windows.ConnectNamedPipe(pipe, &connectOv)
	if connectErr != nil && !errors.Is(connectErr, windows.ERROR_IO_PENDING) && !errors.Is(connectErr, windows.ERROR_PIPE_CONNECTED) {
		return fmt.Errorf("监听通信管道失败: %w", connectErr)
	}
	procHandle, err := launchElevatedSelf(token)
	if err != nil {
		_ = windows.CancelIoEx(pipe, &connectOv)
		return err
	}
	defer windows.CloseHandle(procHandle)
	if errors.Is(connectErr, windows.ERROR_IO_PENDING) {
		if err := waitPipeEvent(pipe, &connectOv, connectEvent, procHandle); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writePipeOverlapped(pipe, payload); err != nil {
		return err
	}
	replyBytes, err := readPipeOverlapped(pipe)
	if err != nil {
		return err
	}
	_, _ = windows.WaitForSingleObject(procHandle, windows.INFINITE)
	var resp elevatedResponse
	if err := json.Unmarshal(bytes.TrimSpace(replyBytes), &resp); err != nil {
		return errors.New("读取特权任务结果失败")
	}
	if !resp.OK {
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		return errors.New("特权任务执行失败")
	}
	return nil
}

// launchElevatedSelf 通过ShellExecuteExW以管理员权限拉起当前程序自身
// 入参: token 32位随机十六进制管道标识
// 返回: windows.Handle 子进程句柄, error 启动或用户取消错误
func launchElevatedSelf(token string) (windows.Handle, error) {
	exePath, err := os.Executable()
	if err != nil {
		return 0, err
	}
	verbPtr, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return 0, err
	}
	filePtr, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		return 0, err
	}
	paramPtr, err := windows.UTF16PtrFromString(elevateArgFlag + " " + token)
	if err != nil {
		return 0, err
	}
	dirPtr, err := windows.UTF16PtrFromString(filepath.Dir(exePath))
	if err != nil {
		return 0, err
	}
	sei := shellExecuteInfo{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		fMask:        seeMaskNoCloseProcess | seeMaskNoConsole,
		lpVerb:       verbPtr,
		lpFile:       filePtr,
		lpParameters: paramPtr,
		lpDirectory:  dirPtr,
		nShow:        swHide,
	}
	ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if ok == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) {
			return 0, errElevationCanceled
		}
		return 0, fmt.Errorf("请求管理员权限失败: %w", callErr)
	}
	if sei.hProcess == 0 {
		return 0, errors.New("未能获取特权进程句柄")
	}
	return sei.hProcess, nil
}

// waitPipeEvent 等待异步命名管道操作完成，传入子进程句柄时同步监听其异常退出以防挂死
// 入参: pipe 管道句柄, ov 重叠结构, event 完成事件, proc 可选子进程句柄
// 返回: error 退出或等待错误
func waitPipeEvent(pipe windows.Handle, ov *windows.Overlapped, event, proc windows.Handle) error {
	if proc == 0 {
		res, err := windows.WaitForSingleObject(event, windows.INFINITE)
		if err != nil {
			_ = windows.CancelIoEx(pipe, ov)
			return err
		}
		if res == windows.WAIT_OBJECT_0 {
			return nil
		}
		_ = windows.CancelIoEx(pipe, ov)
		return errors.New("等待特权任务失败")
	}
	handles := []windows.Handle{event, proc}
	res, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
	if err != nil {
		_ = windows.CancelIoEx(pipe, ov)
		return err
	}
	if res == windows.WAIT_OBJECT_0 {
		return nil
	}
	_ = windows.CancelIoEx(pipe, ov)
	if res == windows.WAIT_OBJECT_0+1 {
		return errors.New("特权任务异常中止")
	}
	return errors.New("等待特权任务失败")
}

// writePipeOverlapped 向重叠模式命名管道完整写入字节载荷
// 入参: pipe 管道句柄, data 待写入字节
// 返回: error 写入错误
func writePipeOverlapped(pipe windows.Handle, data []byte) error {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	for len(data) > 0 {
		_ = windows.ResetEvent(event)
		ov := windows.Overlapped{HEvent: event}
		var n uint32
		err := windows.WriteFile(pipe, data, &n, &ov)
		if errors.Is(err, windows.ERROR_IO_PENDING) {
			if waitErr := waitPipeEvent(pipe, &ov, event, 0); waitErr != nil {
				return waitErr
			}
			err = windows.GetOverlappedResult(pipe, &ov, &n, false)
		}
		if err != nil {
			return fmt.Errorf("发送特权任务失败: %w", err)
		}
		data = data[n:]
	}
	return nil
}

// readPipeOverlapped 从重叠模式命名管道读取一行JSON响应
// 入参: pipe 管道句柄
// 返回: []byte 响应字节, error 读取错误
func readPipeOverlapped(pipe windows.Handle) ([]byte, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(event)
	var out bytes.Buffer
	buf := make([]byte, 1024)
	for {
		_ = windows.ResetEvent(event)
		ov := windows.Overlapped{HEvent: event}
		var n uint32
		err := windows.ReadFile(pipe, buf, &n, &ov)
		if errors.Is(err, windows.ERROR_IO_PENDING) {
			if waitErr := waitPipeEvent(pipe, &ov, event, 0); waitErr != nil {
				return nil, waitErr
			}
			err = windows.GetOverlappedResult(pipe, &ov, &n, false)
		}
		if n > 0 {
			out.Write(buf[:n])
			if bytes.ContainsRune(out.Bytes(), '\n') {
				return out.Bytes(), nil
			}
		}
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, syscall.ERROR_HANDLE_EOF) {
			if out.Len() > 0 {
				return out.Bytes(), nil
			}
			return nil, errors.New("未收到特权任务结果")
		}
		if err != nil {
			return nil, fmt.Errorf("读取特权任务结果失败: %w", err)
		}
	}
}

// openElevatedPipe 以匿名安全质量服务打开命名管道，防止服务端模拟提权进程令牌
// 入参: pipeName 命名管道完整路径
// 返回: *os.File 管道文件句柄, error 打开或类型校验错误
func openElevatedPipe(pipeName string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		securitySQOSPresent|securityAnonymous,
		0,
	)
	if err != nil {
		return nil, err
	}
	fileType, typeErr := windows.GetFileType(handle)
	if typeErr != nil || fileType != windows.FILE_TYPE_PIPE {
		_ = windows.CloseHandle(handle)
		return nil, errors.New("通信管道类型无效")
	}
	return os.NewFile(uintptr(handle), pipeName), nil
}

// writeElevatedPipeResponse 将JSON响应写入管道并换行结束
// 入参: pipe 已打开的管道文件, resp 响应结构
func writeElevatedPipeResponse(pipe *os.File, resp elevatedResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	_, _ = pipe.Write(append(data, '\n'))
}

// isValidElevateToken 校验管道标识是否为32位小写十六进制字符串
// 入参: token 管道标识
// 返回: bool 是否合法
func isValidElevateToken(token string) bool {
	if len(token) != 32 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
