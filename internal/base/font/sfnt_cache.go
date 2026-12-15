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

package font

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// 进程级只读SFNT解析缓存与OTF序列化字节缓存的条目数、总字节数与单条目字节上限
const (
	sfntCacheMaxEntries   = 128
	sfntCacheMaxBytes     = 96 << 20
	sfntCacheMaxItemBytes = 32 << 20
	otfCacheMaxEntries    = 128
	otfCacheMaxBytes      = 96 << 20
	otfCacheMaxItemBytes  = 32 << 20
)

// globalSFNTCache与globalOTFCache保存进程级有界只读字体解析和序列化缓存
var (
	globalSFNTCache = &sfntLRUCache{
		entries: make(map[sfntCacheKey]*list.Element, sfntCacheMaxEntries),
		order:   list.New(),
	}
	globalOTFCache = &otfLRUCache{
		entries: make(map[sfntCacheKey]*list.Element, otfCacheMaxEntries),
		order:   list.New(),
	}
)

// sfntCacheKey 按内容SHA-256摘要和字节数标识只读字体缓存条目
type sfntCacheKey struct {
	sum  [32]byte
	size int64
}

// sfntCacheEntry 保存有界LRU缓存中的只读SFNT实例、可选完整只读字节及估算字节占用
type sfntCacheEntry struct {
	key  sfntCacheKey
	sfnt *SFNT
	raw  []byte
	cost int
}

// sfntLRUCache 为只读SFNT解析结果提供并发安全的定容字节预算LRU缓存
type sfntLRUCache struct {
	mu      sync.Mutex
	entries map[sfntCacheKey]*list.Element
	order   *list.List
	bytes   int
}

// otfCacheEntry 保存有界LRU缓存中的只读OTF序列化字节快照
type otfCacheEntry struct {
	key  sfntCacheKey
	data []byte
}

// otfLRUCache 为序列化OTF只读字节提供并发安全的定容字节预算LRU缓存
type otfLRUCache struct {
	mu      sync.Mutex
	entries map[sfntCacheKey]*list.Element
	order   *list.List
	bytes   int
}

// ParseSFNTCached 按SHA-256摘要从进程级有界缓存获取或解析只读SFNT快照，调用方不得修改返回的表数据
// 入参: data 独立SFNT字体字节
// 返回: *SFNT 只读字体快照, error 格式错误
func ParseSFNTCached(data []byte) (*SFNT, error) {
	return ParseSFNTCachedByDigest([32]byte{}, data)
}

// ParseSFNTCachedByDigest 复用可选SHA-256摘要查询或填充进程级只读SFNT缓存，digest为零值时自动计算
// 入参: digest 可选的data内容SHA-256摘要, data 独立SFNT字体字节
// 返回: *SFNT 只读字体快照, error 格式错误
func ParseSFNTCachedByDigest(digest [32]byte, data []byte) (*SFNT, error) {
	return parseSFNTCachedByDigest(digest, data, true)
}

// ParseSFNTCachedImmutableByDigest 复用不可变只读字体字节与可选摘要查询或填充进程级SFNT缓存，免除大字体克隆
// 入参: digest 可选的data内容SHA-256摘要, data 调用方保证只读不可变的SFNT字节
// 返回: *SFNT 只读字体快照, error 格式错误
func ParseSFNTCachedImmutableByDigest(digest [32]byte, data []byte) (*SFNT, error) {
	return parseSFNTCachedByDigest(digest, data, false)
}

// LookupSFNTCachedVerified 按摘要查询进程级缓存并验证与缓存完整字节逐字节一致，防止外部伪造摘要
// 入参: digest 内容SHA-256摘要, data 待验证字体字节
// 返回: *SFNT 命中只读字体快照, []byte 缓存内部只读完整字节, bool 是否命中且字节一致
func LookupSFNTCachedVerified(digest [32]byte, data []byte) (*SFNT, []byte, bool) {
	if digest == ([32]byte{}) || len(data) < 12 || len(data) > sfntCacheMaxItemBytes {
		return nil, nil, false
	}
	sfnt, raw := globalSFNTCache.getWithRaw(sfntCacheKey{sum: digest, size: int64(len(data))})
	if sfnt == nil || len(raw) != len(data) || !bytes.Equal(raw, data) {
		return nil, nil, false
	}
	return sfnt, raw, true
}

// OpenSFNTFileLazy 按表级懒加载打开磁盘字体文件，以表目录域分离指纹命中进程缓存并即时关闭文件句柄
// 入参: ctx 取消Context, path 磁盘字体路径, faceIndex 集合字面索引
// 返回: *SFNT 支持按需读取单字形的只读字体快照, [32]byte 元数据表目录指纹, error 打开或格式错误
func OpenSFNTFileLazy(ctx context.Context, path string, faceIndex int) (*SFNT, [32]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, [32]byte{}, err
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, [32]byte{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, [32]byte{}, err
	}
	if !info.Mode().IsRegular() {
		return nil, [32]byte{}, fmt.Errorf("non-regular font file")
	}
	size := info.Size()
	records, rawDir, hasCFF, err := readFaceDirectoryRawAt(file, size, faceIndex)
	if err != nil {
		return nil, [32]byte{}, err
	}
	cleanPath := filepath.Clean(path)
	digest := faceDirectoryFingerprint(cleanPath, size, info.ModTime().UnixNano(), faceIndex, rawDir)
	key := sfntCacheKey{sum: digest, size: size}
	if cached := globalSFNTCache.get(key); cached != nil {
		return cached, digest, nil
	}
	parsed, err := parseSFNTFromDirectoryAt(file, size, faceIndex, records, hasCFF)
	if err != nil {
		return nil, [32]byte{}, err
	}
	if _, err := applySymbolCmapToSFNT(ctx, parsed); err != nil {
		return nil, [32]byte{}, err
	}
	if parsed.IsLazy() {
		parsed.lazy.diskPath = cleanPath
		parsed.lazy.reader = &diskLazyReaderAt{path: cleanPath, size: size}
	}
	cost := parsed.MemoryCost()
	if cost <= sfntCacheMaxItemBytes {
		parsed = globalSFNTCache.put(key, parsed, nil, cost)
	}
	return parsed, digest, nil
}

// parseSFNTCachedByDigest 按摘要查询或填充进程级SFNT缓存，按需决定是否克隆底层字节
// 入参: digest 可选内容SHA-256摘要, data 字体字节, cloneBytes 是否克隆底层字节
// 返回: *SFNT 只读字体快照, error 格式错误
func parseSFNTCachedByDigest(digest [32]byte, data []byte, cloneBytes bool) (*SFNT, error) {
	if len(data) < 12 || len(data) > sfntCacheMaxItemBytes {
		src := data
		if cloneBytes {
			src = bytes.Clone(data)
		}
		return ParseSFNT(src)
	}
	if digest == ([32]byte{}) {
		digest = sha256.Sum256(data)
	}
	key := sfntCacheKey{sum: digest, size: int64(len(data))}
	if cached := globalSFNTCache.get(key); cached != nil {
		return cached, nil
	}
	src := data
	if cloneBytes {
		src = bytes.Clone(data)
	}
	parsed, err := ParseSFNT(src)
	if err != nil {
		return nil, err
	}
	return globalSFNTCache.put(key, parsed, src, len(src)), nil
}

// SerializeOTFCached 按各字体表内容SHA-256摘要查询或填充进程级只读OTF字节缓存，调用方不得修改返回切片
// 入参: tables 字体表映射
// 返回: []byte 只读OTF字节快照, error 序列化错误
func SerializeOTFCached(tables map[string][]byte) ([]byte, error) {
	totalSize, err := serializedOTFSize(tables)
	if err != nil {
		return nil, err
	}
	if totalSize > otfCacheMaxItemBytes {
		return SerializeOTF(tables)
	}
	key := sfntCacheKey{sum: digestFontTables(tables), size: int64(totalSize)}
	if cached := globalOTFCache.get(key); cached != nil {
		return cached, nil
	}
	data, err := SerializeOTF(tables)
	if err != nil {
		return nil, err
	}
	return globalOTFCache.put(key, data), nil
}

// SerializedOTF 返回只读序列化OTF字节快照并在字体实例与进程缓存中复用，调用方不得修改返回切片
// 返回: []byte 只读OTF字节快照, error 序列化错误
func (f *SFNT) SerializedOTF() ([]byte, error) {
	if f.IsLazy() {
		return f.MaterializeOTF()
	}
	f.serializedOnce.Do(func() {
		f.serializedData, f.serializedErr = SerializeOTFCached(f.Tables)
	})
	return f.serializedData, f.serializedErr
}

// get 查询并将命中条目移至LRU队首
// 入参: key 缓存键
// 返回: *SFNT 命中的只读字体快照，未命中返回nil
func (c *sfntLRUCache) get(key sfntCacheKey) *SFNT {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*sfntCacheEntry).sfnt
	}
	return nil
}

// getWithRaw 查询并将命中条目移至LRU队首，同时返回关联的只读完整字节
// 入参: key 缓存键
// 返回: *SFNT 命中的只读字体快照, []byte 只读完整字节
func (c *sfntLRUCache) getWithRaw(key sfntCacheKey) (*SFNT, []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		entry := elem.Value.(*sfntCacheEntry)
		return entry.sfnt, entry.raw
	}
	return nil, nil
}

// put 写入只读SFNT条目并在超过条目或字节预算时按LRU淘汰旧项
// 入参: key 缓存键, sfnt 只读字体快照, raw 可选完整只读字节, cost 字节占用估算
// 返回: *SFNT 生效的缓存快照
func (c *sfntLRUCache) put(key sfntCacheKey, sfnt *SFNT, raw []byte, cost int) *SFNT {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		entry := elem.Value.(*sfntCacheEntry)
		if len(entry.raw) == 0 && len(raw) > 0 {
			entry.raw = raw
		}
		return entry.sfnt
	}
	for c.order.Len() >= sfntCacheMaxEntries || (c.order.Len() > 0 && c.bytes+cost > sfntCacheMaxBytes) {
		tail := c.order.Back()
		c.order.Remove(tail)
		evicted := tail.Value.(*sfntCacheEntry)
		delete(c.entries, evicted.key)
		c.bytes -= evicted.cost
	}
	elem := c.order.PushFront(&sfntCacheEntry{key: key, sfnt: sfnt, raw: raw, cost: cost})
	c.entries[key] = elem
	c.bytes += cost
	return sfnt
}

// get 查询并将命中OTF字节条目移至LRU队首
// 入参: key 缓存键
// 返回: []byte 命中的只读OTF字节，未命中返回nil
func (c *otfLRUCache) get(key sfntCacheKey) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*otfCacheEntry).data
	}
	return nil
}

// put 写入只读OTF字节并在超过条目或字节预算时按LRU淘汰旧项
// 入参: key 缓存键, data 只读OTF字节
// 返回: []byte 生效的只读快照
func (c *otfLRUCache) put(key sfntCacheKey, data []byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*otfCacheEntry).data
	}
	cost := len(data)
	for c.order.Len() >= otfCacheMaxEntries || (c.order.Len() > 0 && c.bytes+cost > otfCacheMaxBytes) {
		tail := c.order.Back()
		c.order.Remove(tail)
		evicted := tail.Value.(*otfCacheEntry)
		delete(c.entries, evicted.key)
		c.bytes -= len(evicted.data)
	}
	elem := c.order.PushFront(&otfCacheEntry{key: key, data: data})
	c.entries[key] = elem
	c.bytes += cost
	return data
}

// digestFontTables 按排序后的表标签、长度与表字节计算确定性SHA-256摘要
// 入参: tables 字体表映射
// 返回: [32]byte 表集合摘要
func digestFontTables(tables map[string][]byte) [32]byte {
	var tagBuf [32]string
	var tags []string
	if len(tables) <= len(tagBuf) {
		tags = tagBuf[:0]
	} else {
		tags = make([]string, 0, len(tables))
	}
	for tag := range tables {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(tags)))
	_, _ = h.Write(lenBuf[:])
	for _, tag := range tags {
		data := tables[tag]
		_, _ = h.Write([]byte(tag))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
		_, _ = h.Write(lenBuf[:])
		if len(data) > 0 {
			_, _ = h.Write(data)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}
