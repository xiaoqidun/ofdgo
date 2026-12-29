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
	"weak"

	"github.com/xiaoqidun/pdfgo"
)

// iccCacheCapacity与srgbEquivCacheMaxSize限制ICC解析缓存与非池化sRGB等价缓存容量上限
const (
	iccCacheCapacity      = 64
	srgbEquivCacheMaxSize = 128
)

// globalICCCache、srgbEquivMu与srgbEquivCache保存全局只读ICC解析与弱引用sRGB等价校验缓存
var (
	globalICCCache = &iccColorCache{
		entries: make(map[[32]byte]*list.Element, iccCacheCapacity),
		bySpace: make(map[*pdfgo.ColorSpace]*iccCacheItem, iccCacheCapacity),
		order:   list.New(),
	}
	srgbEquivMu    sync.RWMutex
	srgbEquivCache = make(map[srgbEquivKey]bool, srgbEquivCacheMaxSize)
)

// iccCacheItem 保存按SHA-256索引的已解析ICC色彩空间及其sRGB等价缓存标记
type iccCacheItem struct {
	key   [32]byte
	space *pdfgo.ColorSpace
	equiv [2]uint8
}

// srgbEquivKey 按弱引用颜色空间指针与线性标志标识非池化sRGB等价校验缓存项
type srgbEquivKey struct {
	space      weak.Pointer[pdfgo.ColorSpace]
	linearSRGB bool
}

// iccColorCache 为ICC配置文件提供并发安全的定容LRU解析缓存
type iccColorCache struct {
	mu      sync.Mutex
	entries map[[32]byte]*list.Element
	bySpace map[*pdfgo.ColorSpace]*iccCacheItem
	order   *list.List
}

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
			tailItem := tail.Value.(*iccCacheItem)
			delete(globalICCCache.entries, tailItem.key)
			delete(globalICCCache.bySpace, tailItem.space)
		}
	}
	item := &iccCacheItem{key: digest, space: space}
	elem := globalICCCache.order.PushFront(item)
	globalICCCache.entries[digest] = elem
	globalICCCache.bySpace[space] = item
	globalICCCache.mu.Unlock()
	return space, nil
}

// cachedEquivalentSRGB 查询或计算颜色空间在8位容差内是否等价于标准sRGB，不持有已淘汰空间的强引用
// 入参: profile 颜色空间, linearSRGB 是否先解码sRGB传递函数
// 返回: bool 是否与标准sRGB等价
func cachedEquivalentSRGB(profile *pdfgo.ColorSpace, linearSRGB bool) bool {
	if profile == nil || profile.Components() != 3 {
		return false
	}
	slot := 0
	if linearSRGB {
		slot = 1
	}
	globalICCCache.mu.Lock()
	item, inPool := globalICCCache.bySpace[profile]
	if inPool && item.equiv[slot] != 0 {
		equiv := item.equiv[slot] == 2
		globalICCCache.mu.Unlock()
		return equiv
	}
	globalICCCache.mu.Unlock()
	if inPool {
		equiv := computeEquivalentSRGBSpace(profile, linearSRGB)
		mark := uint8(1)
		if equiv {
			mark = 2
		}
		globalICCCache.mu.Lock()
		if cur, ok := globalICCCache.bySpace[profile]; ok {
			cur.equiv[slot] = mark
		}
		globalICCCache.mu.Unlock()
		return equiv
	}
	key := srgbEquivKey{space: weak.Make(profile), linearSRGB: linearSRGB}
	srgbEquivMu.RLock()
	equiv, ok := srgbEquivCache[key]
	srgbEquivMu.RUnlock()
	if ok {
		return equiv
	}
	equiv = computeEquivalentSRGBSpace(profile, linearSRGB)
	srgbEquivMu.Lock()
	if len(srgbEquivCache) >= srgbEquivCacheMaxSize {
		for k := range srgbEquivCache {
			if k.space.Value() == nil {
				delete(srgbEquivCache, k)
			}
		}
		if len(srgbEquivCache) >= srgbEquivCacheMaxSize {
			clear(srgbEquivCache)
		}
	}
	srgbEquivCache[key] = equiv
	srgbEquivMu.Unlock()
	return equiv
}
