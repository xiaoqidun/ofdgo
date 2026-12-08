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

package image

import (
	"container/list"
	"crypto/sha256"
	"sync"

	"github.com/xiaoqidun/pdfgo"
)

// iccCacheCapacity与srgbEquivCacheMaxSize限制ICC解析缓存与sRGB等价缓存容量上限
const (
	iccCacheCapacity      = 64
	srgbEquivCacheMaxSize = 128
)

// iccCacheItem 保存按SHA-256索引的已解析ICC色彩空间
type iccCacheItem struct {
	key   [32]byte
	space *pdfgo.ColorSpace
}

// srgbEquivKey 按颜色空间指针与线性标志标识sRGB等价校验缓存项
type srgbEquivKey struct {
	space      *pdfgo.ColorSpace
	linearSRGB bool
}

// iccColorCache 为ICC配置文件提供并发安全的定容LRU解析缓存
type iccColorCache struct {
	mu      sync.Mutex
	entries map[[32]byte]*list.Element
	order   *list.List
}

// globalICCCache、srgbEquivMu与srgbEquivCache保存全局只读ICC解析与sRGB等价校验缓存
var (
	globalICCCache = &iccColorCache{
		entries: make(map[[32]byte]*list.Element, iccCacheCapacity),
		order:   list.New(),
	}
	srgbEquivMu    sync.RWMutex
	srgbEquivCache = make(map[srgbEquivKey]bool, srgbEquivCacheMaxSize)
)

// CachedICCColorSpace 按ICC原始字节SHA-256摘要缓存并复用只读pdfgo.ColorSpace
// 入参: data ICC原始字节
// 返回: *pdfgo.ColorSpace 颜色空间, error 解析错误
func CachedICCColorSpace(data []byte) (*pdfgo.ColorSpace, error) {
	if len(data) == 0 {
		return pdfgo.NewICCColorSpace(data)
	}
	digest := sha256.Sum256(data)
	globalICCCache.mu.Lock()
	if elem, ok := globalICCCache.entries[digest]; ok {
		globalICCCache.order.MoveToFront(elem)
		space := elem.Value.(*iccCacheItem).space
		globalICCCache.mu.Unlock()
		return space, nil
	}
	globalICCCache.mu.Unlock()
	space, err := pdfgo.NewICCColorSpace(data)
	if err != nil {
		return nil, err
	}
	globalICCCache.mu.Lock()
	if elem, ok := globalICCCache.entries[digest]; ok {
		globalICCCache.order.MoveToFront(elem)
		existing := elem.Value.(*iccCacheItem).space
		globalICCCache.mu.Unlock()
		return existing, nil
	}
	if globalICCCache.order.Len() >= iccCacheCapacity {
		if tail := globalICCCache.order.Back(); tail != nil {
			globalICCCache.order.Remove(tail)
			delete(globalICCCache.entries, tail.Value.(*iccCacheItem).key)
		}
	}
	elem := globalICCCache.order.PushFront(&iccCacheItem{key: digest, space: space})
	globalICCCache.entries[digest] = elem
	globalICCCache.mu.Unlock()
	return space, nil
}

// cachedEquivalentSRGB 查询或计算颜色空间在8位容差内是否等价于标准sRGB
// 入参: profile 颜色空间, linearSRGB 是否先解码sRGB传递函数
// 返回: bool 是否与标准sRGB等价
func cachedEquivalentSRGB(profile *pdfgo.ColorSpace, linearSRGB bool) bool {
	if profile == nil || profile.Components() != 3 {
		return false
	}
	key := srgbEquivKey{space: profile, linearSRGB: linearSRGB}
	srgbEquivMu.RLock()
	equiv, ok := srgbEquivCache[key]
	srgbEquivMu.RUnlock()
	if ok {
		return equiv
	}
	equiv = computeEquivalentSRGBSpace(profile, linearSRGB)
	srgbEquivMu.Lock()
	if len(srgbEquivCache) >= srgbEquivCacheMaxSize {
		clear(srgbEquivCache)
	}
	srgbEquivCache[key] = equiv
	srgbEquivMu.Unlock()
	return equiv
}
