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

//go:build !windows

package ofdgo

// inputReadPool 在非Windows平台为空结构，由操作系统原生pread并发处理
type inputReadPool struct{}

// initReadPool 在非Windows平台为空操作
func (s *Input) initReadPool() {}

// readAtLocked 在非Windows平台直接转发至底层随机读取器
// 入参: data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取错误
func (s *Input) readAtLocked(data []byte, offset int64) (int, error) {
	return readBoundedAt(s.reader, s.size, data, offset)
}

// closeReadPool 在非Windows平台为空操作
// 返回: error 恒为nil
func (s *Input) closeReadPool() error { return nil }
