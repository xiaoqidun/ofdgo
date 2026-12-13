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

//go:build windows

package ofdgo

import (
	"errors"
	"os"
	"sync/atomic"

	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
)

const (
	// inputReadPoolSize 定义Windows本地只读大文件并发句柄池大小
	inputReadPoolSize = 4
	// inputReadPoolMinSize 定义启用Windows并发句柄池的最小文件字节阈值
	inputReadPoolMinSize = 128 << 10
)

// inputFileSlot 封装单个只读文件句柄及原子占用标记
type inputFileSlot struct {
	busy atomic.Bool
	file *os.File
}

// inputReadPool 为Windows只读本地文件提供多句柄并发ReadAt池，消除单句柄Seek串行锁
type inputReadPool struct {
	slots []inputFileSlot
	next  atomic.Uint64
}

// initReadPool 为本地只读大文件初始化小型只读句柄池，任一槽位打开失败时平滑降级
func (s *Input) initReadPool() {
	if s == nil || s.file == nil || s.path == "" || s.temp || s.size < inputReadPoolMinSize {
		return
	}
	slots := make([]inputFileSlot, 1, inputReadPoolSize)
	slots[0].file = s.file
	for i := 1; i < inputReadPoolSize; i++ {
		extra, err := basefile.Open(s.path)
		if err != nil {
			break
		}
		info, statErr := extra.Stat()
		if statErr != nil || s.info != nil && (!os.SameFile(s.info, info) || info.Size() != s.size) {
			_ = extra.Close()
			break
		}
		slots = slots[:len(slots)+1]
		slots[len(slots)-1].file = extra
	}
	if len(slots) > 1 {
		s.readPool = &inputReadPool{slots: slots}
	}
}

// readAtLocked 在持有Input读锁时优先分配空闲句柄执行并发随机读取
// 入参: data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取错误
func (s *Input) readAtLocked(data []byte, offset int64) (int, error) {
	if pool := s.readPool; pool != nil && len(pool.slots) > 1 {
		n := len(pool.slots)
		start := int(pool.next.Add(1) % uint64(n))
		for i := range n {
			slot := &pool.slots[(start+i)%n]
			if slot.busy.CompareAndSwap(false, true) {
				nRead, err := readBoundedAt(slot.file, s.size, data, offset)
				slot.busy.Store(false)
				return nRead, err
			}
		}
		return readBoundedAt(pool.slots[start].file, s.size, data, offset)
	}
	return readBoundedAt(s.reader, s.size, data, offset)
}

// closeReadPool 关闭除主句柄外的全部只读句柄池槽位
// 返回: error 合并后的关闭错误
func (s *Input) closeReadPool() error {
	pool := s.readPool
	s.readPool = nil
	if pool == nil {
		return nil
	}
	var err error
	for i := 1; i < len(pool.slots); i++ {
		if f := pool.slots[i].file; f != nil {
			err = errors.Join(err, f.Close())
			pool.slots[i].file = nil
		}
	}
	return err
}
