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

package ofdgo

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// processFontCacheLimit与processFontCacheMaxItem限制进程级只读系统字体解包缓存总字节数与单条上限
const (
	processFontCacheLimit   = 96 << 20
	processFontCacheMaxItem = 48 << 20
)

// processFontDirCacheMaxEntries与processFontDirRacyWindow限制进程级字体目录索引缓存上限与同秒修改探测窗口
const (
	processFontDirCacheMaxEntries = 256
	processFontDirRacyWindow      = int64(2 * time.Second)
)

// 字体来源：文件、文件系统和系统字体
const (
	fontSourceFile fontSourceKind = iota
	fontSourceFS
	fontSourceSystem
)

// lightMetricsSentinel 标记纯文本提取时仅读取head与hhea探测得到的轻量垂直度量
var lightMetricsSentinel = []byte{0x00}

// processFontMu、processFontBytes、processFontMap与processFontOrder共同维护进程级只读磁盘字体LRU缓存
var (
	processFontMu    sync.Mutex
	processFontBytes int
	processFontMap   = make(map[processFontKey]*list.Element)
	processFontOrder = list.New()
)

// processFontDirMu、processFontDirMap与processFontDirCalls维护进程级字体目录索引缓存与并发去重，indexFontFilesFunc为可替换索引函数
var (
	processFontDirMu    sync.Mutex
	processFontDirMap   = make(map[string]*processFontDirEntry)
	processFontDirCalls = make(map[string]*processFontDirCall)
	indexFontFilesFunc  = indexFontFiles
)

// lightVerticalMetrics 保存纯文本提取所需的最小垂直行度量，避免整字体解析与读盘
type lightVerticalMetrics struct {
	units    uint16
	ascender uint16
	desc     uint16
	gap      uint16
}

// standard14FontMetrics 将PDF标准14字体内置度量适配为FontMetrics，支持无触盘回退
type standard14FontMetrics struct {
	*basefont.Standard14Metrics
}

// processFontKey 区分磁盘系统字体路径、大小、修改时间及集合面索引
type processFontKey struct {
	path    string
	size    int64
	modTime int64
	face    int
}

// processFontEntry 保存进程级只读磁盘字体缓存条目及其SHA-256摘要
type processFontEntry struct {
	key    processFontKey
	data   []byte
	digest [32]byte
}

// processFontDirEntry 保存进程级目录字体倒排索引及目录修改时间与文件名集合指纹
type processFontDirEntry struct {
	modTime   int64
	fileCount int
	namesHash uint64
	index     *basefont.FileIndex
}

// processFontDirCall 合并同一字体目录并发扫描请求，避免多文档与双页首屏重复读盘
type processFontDirCall struct {
	done      chan struct{}
	modTime   int64
	fileCount int
	namesHash uint64
	index     *basefont.FileIndex
}

// fontSourceKind 字体来源类型
type fontSourceKind uint8

// fontSource 字体来源
type fontSource struct {
	kind     fontSourceKind
	index    int
	face     int
	name     string
	exact    bool
	priority int
}

// fontSourceKey 字体来源去重键
type fontSourceKey struct {
	kind  fontSourceKind
	index int
	face  int
	name  string
}

// fontCandidateKey 按字体标识、名称与固有样式区分候选列表，避免页面局部同ID串台
type fontCandidateKey struct {
	id         string
	fontName   string
	familyName string
	bold       bool
	italic     bool
}

// fontSourceData 保存读取结果与只读内容摘要，避免重复打开同一字体文件
type fontSourceData struct {
	data   []byte
	digest [32]byte
	err    error
}

// fontSourceResolved 保存默认后端解析后的只读外部字体结果
type fontSourceResolved struct {
	data   []byte
	digest [32]byte
	face   FontFace
}

// fontSourceLazyResolved 保存默认后端表级懒加载解析后的外部字体度量、指纹与字面信息
type fontSourceLazyResolved struct {
	metrics *sfntFontMetrics
	digest  [32]byte
	face    FontFace
}

// fontFaceResolveError 标记已打开字体在解析字面信息时的错误，用于区分候选回退与直接失败
type fontFaceResolveError struct {
	err error
}

// sharedFontSourceIndex 为派生渲染器提供并发安全的文件系统与字体候选共享索引
type sharedFontSourceIndex struct {
	mu          sync.RWMutex
	candidates  map[fontCandidateKey][]fontSource
	filesystems map[int]*basefont.FileIndex
	names       map[int][]string
}

// embeddedFontKey 按归档标识与规范化包内路径跨页及跨Fork共享内嵌字体只读数据与摘要
type embeddedFontKey struct {
	archiveID uint64
	path      string
}

// embeddedFontData 保存内嵌字体原始字节、内容摘要、惰性字面信息及集合标记
type embeddedFontData struct {
	data         []byte
	digest       [32]byte
	isCollection bool
	facesOnce    sync.Once
	faces        []*FontFace
}

// fontSourceCache 保存字体候选及独立字体数据，按字节预算淘汰，不包含绘图库对象
type fontSourceCache struct {
	shared           *sharedFontSourceIndex
	data             *renderCache[fontSourceKey, fontSourceData]
	collections      *renderCache[fontSourceKey, []byte]
	resolved         *renderCache[fontSourceKey, fontSourceResolved]
	lazyResolved     *renderCache[fontSourceKey, fontSourceLazyResolved]
	embedded         *renderCache[embeddedFontKey, *embeddedFontData]
	fallback         ResolvedFont
	fallbackRead     bool
	lazyFallback     ResolvedFont
	lazyFallbackRead bool
	preparedLazy     map[string]*PreparedFont
	preparedLight    map[string]*PreparedFont
}

// Standard14FontMetrics 按字体名称与款式返回PDF标准14字体的轻量内置度量，免触盘查询字宽与行高
// 入参: names 字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: FontMetrics 标准字体度量, bool 是否命中
func Standard14FontMetrics(names []string, bold, italic bool) (FontMetrics, bool) {
	m, ok := basefont.LookupStandard14(names, bold, italic)
	if !ok {
		return nil, false
	}
	return standard14FontMetrics{Standard14Metrics: m}, true
}

// isLightMetricsSentinel 判断字体字节是否为纯文本轻量垂直度量哨兵占位数据
// 入参: data 字体字节切片
// 返回: bool 是否为轻量度量哨兵
func isLightMetricsSentinel(data []byte) bool {
	return len(data) == len(lightMetricsSentinel) && data[0] == lightMetricsSentinel[0]
}

// lightMetricsDigest 计算轻量垂直度量与标准14字体的隔离缓存摘要，避免不同字体或度量类型键冲突
// 入参: kind 度量类型标签, id 字体唯一标识, units 每em设计单位, asc 上升高度, desc 下降高度, gap 行间隙
// 返回: [32]byte 隔离缓存摘要
func lightMetricsDigest(kind, id string, units, asc, desc, gap uint16) [32]byte {
	h := sha256.New()
	var header [24]byte
	copy(header[:8], "ofdgo-lm")
	binary.BigEndian.PutUint16(header[8:10], units)
	binary.BigEndian.PutUint16(header[10:12], asc)
	binary.BigEndian.PutUint16(header[12:14], desc)
	binary.BigEndian.PutUint16(header[14:16], gap)
	binary.BigEndian.PutUint32(header[16:20], uint32(len(kind)))
	binary.BigEndian.PutUint32(header[20:24], uint32(len(id)))
	_, _ = h.Write(header[:])
	_, _ = io.WriteString(h, kind)
	_, _ = io.WriteString(h, id)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// getProcessFontCache 读取进程级只读磁盘字体LRU缓存并更新访问热度
// 入参: key 磁盘字体缓存键
// 返回: []byte 只读字体数据, [32]byte 内容摘要, bool 是否命中
func getProcessFontCache(key processFontKey) ([]byte, [32]byte, bool) {
	processFontMu.Lock()
	elem, ok := processFontMap[key]
	if ok {
		processFontOrder.MoveToFront(elem)
		entry := elem.Value.(*processFontEntry)
		processFontMu.Unlock()
		return entry.data, entry.digest, true
	}
	processFontMu.Unlock()
	return nil, [32]byte{}, false
}

// putProcessFontCache 写入进程级只读磁盘字体LRU缓存，超总字节预算时逐条淘汰最久未用项
// 入参: key 磁盘字体缓存键, data 只读字体数据, digest 内容摘要
func putProcessFontCache(key processFontKey, data []byte, digest [32]byte) {
	if len(data) == 0 || len(data) > processFontCacheMaxItem {
		return
	}
	processFontMu.Lock()
	if elem, exists := processFontMap[key]; exists {
		processFontOrder.MoveToFront(elem)
		processFontMu.Unlock()
		return
	}
	for processFontOrder.Len() > 0 && processFontBytes+len(data) > processFontCacheLimit {
		tail := processFontOrder.Back()
		processFontOrder.Remove(tail)
		evicted := tail.Value.(*processFontEntry)
		delete(processFontMap, evicted.key)
		processFontBytes -= len(evicted.data)
	}
	elem := processFontOrder.PushFront(&processFontEntry{key: key, data: data, digest: digest})
	processFontMap[key] = elem
	processFontBytes += len(data)
	processFontMu.Unlock()
}

// extractCollectionFontCached 提取TTC集合中的单个只读字体并命中进程级OTF序列化缓存
// 入参: data 集合字体数据, index 集合内字体索引
// 返回: []byte 只读单字体字节, error 提取或序列化错误
func extractCollectionFontCached(data []byte, index int) ([]byte, error) {
	tables, err := basefont.FileTables(data, index)
	if err != nil {
		return nil, err
	}
	if len(tables["head"]) < 12 {
		return nil, fmt.Errorf("invalid head font table")
	}
	return basefont.SerializeOTFCached(tables)
}

// newSharedFontSourceIndex 创建并发安全的共享字体来源索引
// 返回: *sharedFontSourceIndex 共享字体来源索引
func newSharedFontSourceIndex() *sharedFontSourceIndex {
	return &sharedFontSourceIndex{candidates: make(map[fontCandidateKey][]fontSource), filesystems: make(map[int]*basefont.FileIndex), names: make(map[int][]string)}
}

// newFontSourceCache 创建独立字体来源缓存
// 入参: runtime 共享运行时策略
// 返回: *fontSourceCache 字体来源缓存
func newFontSourceCache(runtime *Runtime) *fontSourceCache {
	return &fontSourceCache{
		shared:       newSharedFontSourceIndex(),
		data:         newRenderCache[fontSourceKey, fontSourceData](runtime, 64<<20),
		collections:  newRenderCache[fontSourceKey, []byte](runtime, 64<<20),
		resolved:     newRenderCache[fontSourceKey, fontSourceResolved](runtime, 64<<20),
		lazyResolved: newRenderCache[fontSourceKey, fontSourceLazyResolved](runtime, 64<<20),
		embedded:     newRenderCache[embeddedFontKey, *embeddedFontData](runtime, 64<<20),
	}
}

// sortFontSources 将完整名称匹配排在回退候选之前
// 入参: sources 字体来源列表
func sortFontSources(sources []fontSource) {
	sort.SliceStable(sources, func(i, j int) bool {
		return sources[i].priority < sources[j].priority
	})
}

// appendFontSource 追加字体来源
// 入参: sources 字体来源列表, seen 去重映射, source 字体来源
// 返回: []fontSource 字体来源列表
func appendFontSource(sources []fontSource, seen map[fontSourceKey]bool, source fontSource) []fontSource {
	if source.name == "" {
		return sources
	}
	key := fontSourceKey{kind: source.kind, index: source.index, name: source.name, face: source.face}
	if seen[key] {
		return sources
	}
	seen[key] = true
	return append(sources, source)
}

// indexFontFiles 并发读取磁盘字体文件表头名称并构建确定性倒排索引
// 入参: files 字体文件路径列表
// 返回: *basefont.FileIndex 字体文件倒排索引
func indexFontFiles(files []string) *basefont.FileIndex {
	candidates := basefont.FileCandidates(files, filepath.Base)
	n := len(candidates)
	if n == 0 {
		return basefont.BuildFileIndex(candidates)
	}
	workers := min(max(runtime.GOMAXPROCS(0)*2, 4), 16, n)
	if workers <= 1 {
		for i, candidate := range candidates {
			file, err := os.Open(candidate.Name)
			if err != nil {
				continue
			}
			candidates = basefont.AppendFileNames(candidates, i, basefont.FileNames(file))
			file.Close()
		}
		return basefont.BuildFileIndex(candidates)
	}
	allNames := make([][][]string, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				file, err := os.Open(candidates[i].Name)
				if err != nil {
					continue
				}
				allNames[i] = basefont.FileNames(file)
				file.Close()
			}
		}()
	}
	wg.Wait()
	for i := range n {
		if len(allNames[i]) != 0 {
			candidates = basefont.AppendFileNames(candidates, i, allNames[i])
		}
	}
	return basefont.BuildFileIndex(candidates)
}

// hashFontFileName 计算单个文件名的FNV-1a64位摘要
// 入参: name 文件名
// 返回: uint64 摘要值
func hashFontFileName(name string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := range len(name) {
		h ^= uint64(name[i])
		h *= prime64
	}
	return h
}

// listFontDirFiles 枚举目录内非隐藏字体文件路径并生成顺序无关的条目数与文件名指纹
// 入参: cleanDir 清洗后的目录路径
// 返回: []string 字体文件路径列表, int 字体文件数量, uint64 顺序无关指纹
func listFontDirFiles(cleanDir string) ([]string, int, uint64) {
	dir, err := os.Open(cleanDir)
	if err != nil {
		return nil, 0, 0
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return nil, 0, 0
	}
	files := make([]string, 0, len(names))
	var xorHash, sumHash uint64
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !basefont.IsFontFileName(name) {
			continue
		}
		h := hashFontFileName(name)
		xorHash ^= h
		sumHash += h
		files = append(files, filepath.Join(cleanDir, name))
	}
	return files, len(files), xorHash ^ (sumHash * 0x9e3779b97f4a7c15)
}

// loadProcessFontDirIndex 按清洗后目录路径与修改时间查询进程级字体索引，并发去重执行目录扫描
// 入参: dir 字体目录路径
// 返回: *basefont.FileIndex 字体文件倒排索引
func loadProcessFontDirIndex(dir string) *basefont.FileIndex {
	cleanDir := filepath.Clean(dir)
	for range 2 {
		info, err := os.Stat(cleanDir)
		if err != nil || !info.IsDir() {
			processFontDirMu.Lock()
			delete(processFontDirMap, cleanDir)
			processFontDirMu.Unlock()
			return basefont.BuildFileIndex(nil)
		}
		modTime := info.ModTime().UnixNano()
		delta := time.Now().UnixNano() - modTime
		racy := delta < processFontDirRacyWindow && delta > -processFontDirRacyWindow
		var curFiles []string
		var curCount int
		var curHash uint64
		hasSnapshot := false
		ensureSnapshot := func() {
			if hasSnapshot {
				return
			}
			curFiles, curCount, curHash = listFontDirFiles(cleanDir)
			hasSnapshot = true
		}
		processFontDirMu.Lock()
		entry := processFontDirMap[cleanDir]
		if entry != nil && entry.modTime == modTime {
			if !racy {
				processFontDirMu.Unlock()
				return entry.index
			}
			processFontDirMu.Unlock()
			ensureSnapshot()
			if curCount == entry.fileCount && curHash == entry.namesHash {
				return entry.index
			}
			processFontDirMu.Lock()
			entry = processFontDirMap[cleanDir]
			if entry != nil && entry.modTime == modTime && entry.fileCount == curCount && entry.namesHash == curHash {
				processFontDirMu.Unlock()
				return entry.index
			}
		}
		if call := processFontDirCalls[cleanDir]; call != nil {
			processFontDirMu.Unlock()
			<-call.done
			if call.index != nil && call.modTime == modTime && (!hasSnapshot || (call.fileCount == curCount && call.namesHash == curHash)) {
				return call.index
			}
			continue
		}
		call := &processFontDirCall{done: make(chan struct{}), modTime: modTime}
		processFontDirCalls[cleanDir] = call
		processFontDirMu.Unlock()
		idx := scanProcessFontDir(cleanDir, call, modTime, hasSnapshot, curFiles, curCount, curHash)
		return idx
	}
	files, _, _ := listFontDirFiles(cleanDir)
	sort.Strings(files)
	return indexFontFilesFunc(files)
}

// scanProcessFontDir 执行目录字体表头并发扫描并发布结果到进程级缓存，确保退出时唤醒等待者
// 入参: cleanDir 清洗后目录路径, call 当前去重句柄, modTime 目录修改时间, hasSnapshot 是否已有文件名快照, files 已有文件列表, count 文件数, hash 文件名指纹
// 返回: *basefont.FileIndex 字体文件倒排索引
func scanProcessFontDir(cleanDir string, call *processFontDirCall, modTime int64, hasSnapshot bool, files []string, count int, hash uint64) *basefont.FileIndex {
	var idx *basefont.FileIndex
	defer func() {
		processFontDirMu.Lock()
		if idx != nil {
			call.fileCount = count
			call.namesHash = hash
			call.index = idx
			if len(processFontDirMap) >= processFontDirCacheMaxEntries {
				clear(processFontDirMap)
			}
			processFontDirMap[cleanDir] = &processFontDirEntry{
				modTime:   modTime,
				fileCount: count,
				namesHash: hash,
				index:     idx,
			}
		}
		if processFontDirCalls[cleanDir] == call {
			delete(processFontDirCalls, cleanDir)
		}
		processFontDirMu.Unlock()
		close(call.done)
	}()
	if !hasSnapshot {
		files, count, hash = listFontDirFiles(cleanDir)
	}
	sort.Strings(files)
	idx = indexFontFilesFunc(files)
	return idx
}

// isFontCollectionPath 判断字体文件名是否带有集合字体扩展名
// 入参: name 字体文件路径
// 返回: bool 是否为TTC或OTC集合路径
func isFontCollectionPath(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".ttc" || ext == ".otc"
}

// fontSourceCacheKey 计算外部字体来源的规范缓存键
// 入参: source 字体来源, definition 字体定义
// 返回: fontSourceKey 规范键, bool 是否有效
func fontSourceCacheKey(source fontSource, definition *Font) (fontSourceKey, bool) {
	key := fontSourceKey{kind: source.kind, index: source.index, face: source.face, name: source.name}
	if source.kind == fontSourceSystem {
		matches := basefont.MatchSystemFonts([]string{source.name}, definition.Bold, definition.Italic)
		if len(matches) == 0 {
			return fontSourceKey{}, false
		}
		key = fontSourceKey{kind: fontSourceFile, name: matches[0].Name, face: matches[0].Face}
	}
	return key, true
}

// standardSymbolFallbackNames 返回标准符号字体缺失同名字体时的跨平台Unicode符号字体回退候选
// 入参: names 请求字体名称列表
// 返回: []string 符号字体回退名称列表
func standardSymbolFallbackNames(names ...string) []string {
	for _, name := range names {
		switch basefont.NormalizeName(name) {
		case "zapfdingbats", "zapfdingbatsregular", "itczapfdingbats", "zapfdingbatsitc", "dingbats", "d050000l":
			return []string{"Segoe UI Symbol", "DejaVu Sans", "FreeSerif", "Noto Sans Symbols 2", "Noto Sans Symbols", "Apple Symbols", "Symbola", "Cambria Math", "Segoe UI Emoji"}
		case "symbol", "symbolmt", "symbolregular", "standardsymbolsps", "standardsymbolsl":
			return []string{"Segoe UI Symbol", "Cambria Math", "DejaVu Sans", "FreeSerif", "Noto Sans Symbols", "Apple Symbols", "Symbola", "Times New Roman"}
		}
	}
	return nil
}

// UnitsPerEm 返回字体设计单位
// 返回: uint16 每em单位数
func (m lightVerticalMetrics) UnitsPerEm() uint16 { return m.units }

// NumGlyphs 返回占位字形数
// 返回: uint16 字形数
func (m lightVerticalMetrics) NumGlyphs() uint16 { return 0 }

// GlyphIndex 轻量垂直度量不提供字形映射，返回0
// 入参: rune 字符
// 返回: uint16 固定为0
func (m lightVerticalMetrics) GlyphIndex(rune) uint16 { return 0 }

// GlyphAdvance 轻量垂直度量不提供水平字宽，返回0
// 入参: uint16 字形编号
// 返回: uint16 固定为0
func (m lightVerticalMetrics) GlyphAdvance(uint16) uint16 { return 0 }

// VerticalMetrics 返回上升高度、下降高度和行间隙
// 返回: uint16 上升高度, uint16 下降高度, uint16 行间隙
func (m lightVerticalMetrics) VerticalMetrics() (uint16, uint16, uint16) {
	return m.ascender, m.desc, m.gap
}

// Write 轻量垂直度量不含完整字体字节，返回nil
// 返回: []byte 空切片
func (m lightVerticalMetrics) Write() []byte { return nil }

// Write 标准14内置度量不含实体字体字节，返回nil
// 返回: []byte 空切片
func (standard14FontMetrics) Write() []byte { return nil }

// Error 返回字面解析错误描述
// 返回: string 错误信息
func (e fontFaceResolveError) Error() string { return e.err.Error() }

// Unwrap 返回底层字面解析错误
// 返回: error 底层错误
func (e fontFaceResolveError) Unwrap() error { return e.err }

// probeFontSourceLightMetrics 在纯文本提取模式下仅读约90字节head与hhea表探测垂直行度量
// 入参: source 字体来源
// 返回: ResolvedFont 携带隔离摘要与占位数据的结果, bool 是否成功探测
func (r *Renderer) probeFontSourceLightMetrics(source fontSource) (ResolvedFont, bool) {
	if source.kind != fontSourceFile || r.fontMetrics == nil {
		return ResolvedFont{}, false
	}
	file, err := os.Open(source.name)
	if err != nil {
		return ResolvedFont{}, false
	}
	info, statErr := file.Stat()
	if statErr != nil || info.IsDir() {
		_ = file.Close()
		return ResolvedFont{}, false
	}
	units, asc, desc, gap, err := basefont.ReadFontVerticalMetricsAt(file, info.Size(), source.face)
	_ = file.Close()
	if err != nil {
		return ResolvedFont{}, false
	}
	digest := lightMetricsDigest("vmetrics", "", units, asc, desc, gap)
	r.fontMetrics.put(digest, lightVerticalMetrics{units: units, ascender: asc, desc: desc, gap: gap}, 128)
	return ResolvedFont{Data: lightMetricsSentinel, Source: source.name, Exact: source.exact, digest: digest}, true
}

// readRawFontSource 按字体来源键直接读取原始字体字节
// 入参: key 规范字体缓存键
// 返回: []byte 原始字节, error 读取错误
func (r *Renderer) readRawFontSource(key fontSourceKey) ([]byte, error) {
	if key.kind == fontSourceFS {
		return fs.ReadFile(r.fontFS[key.index], key.name)
	}
	return os.ReadFile(key.name)
}

// readFontSource 读取独立字体并规范符号映射，保留集合中的名称和样式选择
// 入参: source 字体来源, definition 字体定义
// 返回: []byte 字体数据, error 读取或集合错误
func (r *Renderer) readFontSource(source fontSource, definition *Font) ([]byte, error) {
	key, ok := fontSourceCacheKey(source, definition)
	if !ok {
		return nil, fmt.Errorf("font %q not found", source.name)
	}
	return r.readFontSourceKey(key)
}

// readFontSourceKey 按规范缓存键读取独立字体并规范符号映射
// 入参: key 规范字体缓存键
// 返回: []byte 字体数据, error 读取或集合错误
func (r *Renderer) readFontSourceKey(key fontSourceKey) ([]byte, error) {
	data, _, err := r.readFontSourceKeyWithDigest(key)
	return data, err
}

// readFontSourceKeyWithDigest 按规范缓存键并发去重读取独立字体、解包TTC并复用只读内容摘要
// 入参: key 规范字体缓存键
// 返回: []byte 字体数据, [32]byte 内容摘要, error 读取或集合错误
func (r *Renderer) readFontSourceKeyWithDigest(key fontSourceKey) ([]byte, [32]byte, error) {
	if cached, ok := r.fontSourcesCache.data.get(key); ok {
		return cached.data, cached.digest, cached.err
	}
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	loaded, err := r.fontSourcesCache.data.load(ctx, key, func() (fontSourceData, int, error) {
		var procKey processFontKey
		var dirDigest [32]byte
		useProcCache := false
		hasDirDigest := false
		if key.kind == fontSourceFile {
			if fp, fileSize, modTime, fpErr := basefont.FileFaceFingerprint(key.name, key.face); fpErr == nil {
				procKey = processFontKey{path: filepath.Clean(key.name), size: fileSize, modTime: modTime, face: key.face}
				dirDigest = fp
				useProcCache = true
				hasDirDigest = true
				if cached, digest, ok := getProcessFontCache(procKey); ok {
					return fontSourceData{data: cached, digest: digest}, len(cached) + 256, nil
				}
			} else if info, statErr := os.Stat(key.name); statErr == nil && info.Mode().IsRegular() {
				procKey = processFontKey{path: filepath.Clean(key.name), size: info.Size(), modTime: info.ModTime().UnixNano(), face: key.face}
				useProcCache = true
				if cached, digest, ok := getProcessFontCache(procKey); ok {
					return fontSourceData{data: cached, digest: digest}, len(cached) + 256, nil
				}
			}
		}
		var data []byte
		var readErr error
		if key.face > 0 || isFontCollectionPath(key.name) {
			if key.kind == fontSourceFile {
				data, readErr = basefont.ExtractFaceFile(key.name, key.face)
			} else if key.kind == fontSourceFS {
				extracted := false
				if file, openErr := r.fontFS[key.index].Open(key.name); openErr == nil {
					if ra, ok := file.(io.ReaderAt); ok {
						if info, statErr := file.Stat(); statErr == nil && info.Size() >= 12 {
							data, readErr = basefont.ExtractFaceAt(ra, info.Size(), key.face)
							extracted = true
						}
					}
					_ = file.Close()
				}
				if !extracted {
					fileKey := key
					fileKey.face = 0
					data, readErr = r.fontSourcesCache.collections.load(ctx, fileKey, func() ([]byte, int, error) {
						raw, rawErr := r.readRawFontSource(key)
						if rawErr != nil {
							return nil, 0, rawErr
						}
						return raw, len(raw) + 256, nil
					})
				}
			}
		} else {
			data, readErr = r.readRawFontSource(key)
			if readErr == nil && bytes.HasPrefix(data, []byte("ttcf")) {
				fileKey := key
				fileKey.face = 0
				r.fontSourcesCache.collections.put(fileKey, data, len(data)+256)
			}
		}
		if readErr == nil && bytes.HasPrefix(data, []byte("ttcf")) {
			data, readErr = extractCollectionFontCached(data, key.face)
		}
		symbolChanged := false
		if readErr == nil {
			orig := data
			data, _, readErr = basefont.SymbolProgram(ctx, data, "")
			if readErr == nil && (len(data) != len(orig) || (len(orig) > 0 && &data[0] != &orig[0])) {
				symbolChanged = true
			}
		}
		if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return fontSourceData{}, 0, readErr
		}
		var digest [32]byte
		if readErr == nil && len(data) > 0 {
			if hasDirDigest && !symbolChanged {
				digest = dirDigest
			} else {
				digest = sha256.Sum256(data)
			}
			if useProcCache {
				putProcessFontCache(procKey, data, digest)
			}
		}
		return fontSourceData{data: data, digest: digest, err: readErr}, len(data) + 256, nil
	})
	if err != nil {
		return nil, [32]byte{}, err
	}
	return loaded.data, loaded.digest, loaded.err
}

// loadFaces 按需惰性解析并缓存内嵌字体的全部字面元数据，并发安全且仅解析一次
// 返回: []*FontFace 字面元数据切片
func (e *embeddedFontData) loadFaces() []*FontFace {
	e.facesOnce.Do(func() {
		if decoded, decErr := decodeFontContainer(e.data); decErr == nil {
			if count, countErr := basefont.FileCount(decoded); countErr == nil {
				faces := make([]*FontFace, count)
				for index := range faces {
					if tables, tblErr := basefont.FileTables(decoded, index); tblErr == nil {
						info := FontFace(basefont.TableFaceInfo(tables, index, 0xffff, 0xffff))
						faces[index] = &info
					}
				}
				e.faces = faces
			}
		}
	})
	return e.faces
}

// resolveEmbeddedFontCached 按归档标识与规范化包内路径跨页及跨Fork共享内嵌字体字节与摘要，按需惰性解析字面元数据
// 入参: ctx 取消Context, definition 字体定义, needFace 是否需要解析字面元数据
// 返回: []byte 只读字体字节, [32]byte 内容摘要, *FontFace 独立字面副本, error 读取或集合错误
func (r *Renderer) resolveEmbeddedFontCached(ctx context.Context, definition *Font, needFace bool) ([]byte, [32]byte, *FontFace, error) {
	actualPath := r.reader.resolvePackagePath(r.reader.ResPath(definition.FontFile))
	archiveID := r.reader.effectiveArchiveID()
	_, inFiles := r.reader.currentFiles()[actualPath]
	if !inFiles && archiveID != 0 && r.fontSourcesCache != nil && r.fontSourcesCache.embedded != nil {
		entry, err := r.fontSourcesCache.embedded.load(ctx, embeddedFontKey{archiveID: archiveID, path: actualPath}, func() (*embeddedFontData, int, error) {
			raw, readErr := r.reader.readFileViewContext(ctx, actualPath)
			if readErr != nil {
				return nil, 0, readErr
			}
			isCollection := bytes.HasPrefix(raw, []byte("ttcf"))
			var digest [32]byte
			if !isCollection && len(raw) > 0 {
				digest = sha256.Sum256(raw)
			}
			return &embeddedFontData{data: raw, digest: digest, isCollection: isCollection}, len(raw) + 256, nil
		})
		if err != nil {
			return nil, [32]byte{}, nil, err
		}
		data := entry.data
		digest := entry.digest
		if entry.isCollection {
			index := basefont.CollectionIndex(data, []string{definition.FontName, definition.FamilyName}, definition.Bold, definition.Italic)
			extracted, extErr := extractCollectionFontCached(data, index)
			if extErr != nil {
				return nil, [32]byte{}, nil, extErr
			}
			data = extracted
			if len(data) > 0 {
				digest = sha256.Sum256(data)
			}
		}
		var face *FontFace
		if needFace {
			if faces := entry.loadFaces(); len(faces) > 0 {
				names := make([][]string, len(faces))
				for idx, f := range faces {
					if f != nil {
						names[idx] = f.Names
					}
				}
				idx := basefont.NameIndex(names, []string{definition.FontName, definition.FamilyName}, definition.Bold, definition.Italic)
				if faces[idx] != nil {
					copied := *faces[idx]
					copied.Names = slices.Clone(copied.Names)
					face = &copied
				}
			}
		}
		return data, digest, face, nil
	}
	data, err := r.reader.readFontData(definition, true)
	if err != nil {
		return nil, [32]byte{}, nil, err
	}
	var face *FontFace
	if needFace {
		face, err = r.reader.embeddedFontFace(*definition)
		if err != nil {
			return nil, [32]byte{}, nil, err
		}
	}
	var digest [32]byte
	if len(data) > 0 {
		digest = sha256.Sum256(data)
	}
	return data, digest, face, nil
}

// fontSourceMatch 匹配可被当前字体后端解析的来源，内置后端磁盘字体走表级懒加载免整文件读盘
// 入参: backend 字体后端, fontID 字体ID, definition 字体定义, exact 是否禁止无关回退
// 返回: fontSource 字体来源, FontMetrics 独立字体度量
func (r *Renderer) fontSourceMatch(backend FontBackend, fontID string, definition *Font, exact bool) (fontSource, FontMetrics) {
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	builtin := isBuiltinSFNTBackend(backend)
	for _, source := range r.fontSources(fontID, definition) {
		if exact && !source.exact {
			continue
		}
		key, ok := fontSourceCacheKey(source, definition)
		if !ok {
			continue
		}
		if builtin && key.kind == fontSourceFile {
			if sfnt, digest, err := basefont.OpenSFNTFileLazy(ctx, key.name, key.face); err == nil {
				return source, newLazySFNTFontMetrics(sfnt, digest)
			}
		}
		data, digest, err := r.readFontSourceKeyWithDigest(key)
		if err != nil {
			continue
		}
		metrics, err := openFontWithDigest(backend, data, digest, true)
		if err == nil {
			return source, metrics
		}
	}
	return fontSource{}, nil
}

// resolveFontSource 按公共匹配规则读取字体，由指定后端验证外部字体
// 入参: backend 字体后端, id 字体ID, exact 是否禁止无关回退
// 返回: ResolvedFont 字体及来源, error 解析错误
func (r *Renderer) resolveFontSource(backend FontBackend, id string, exact bool) (ResolvedFont, error) {
	return r.resolveFontSourceMode(backend, id, exact, false)
}

// resolveFontSourceMode 按公共匹配规则读取字体，lazy启用时磁盘系统字体走表级按需读取且不物化整字体字节
// 入参: backend 字体后端, id 字体ID, exact 是否禁止无关回退, lazy 是否启用磁盘系统字体表级懒加载
// 返回: ResolvedFont 字体及来源, error 解析错误
func (r *Renderer) resolveFontSourceMode(backend FontBackend, id string, exact, lazy bool) (ResolvedFont, error) {
	return r.resolveFontSourceOptions(backend, id, exact, lazy, true)
}

// resolveFontSourceOptions 按指定选项读取字体并按需跳过内嵌字体字面元数据解析
// 入参: backend 字体后端, id 字体ID, exact 是否禁止无关回退, lazy 是否启用表级懒加载, needFace 是否需要填充Face元数据
// 返回: ResolvedFont 字体及来源, error 解析错误
func (r *Renderer) resolveFontSourceOptions(backend FontBackend, id string, exact, lazy, needFace bool) (ResolvedFont, error) {
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	definition := r.fontDefinition(id)
	if definition == nil && r.reader != nil && !r.reader.fontResourcesRead && r.reader.ofd != nil {
		if _, err := r.reader.FontsContext(ctx); err != nil {
			return ResolvedFont{}, err
		}
		definition = r.fontDefinition(id)
	}
	if definition == nil {
		definition = &Font{ID: id}
	}
	if definition.FontFile != "" {
		data, digest, face, err := r.resolveEmbeddedFontCached(ctx, definition, needFace && !r.textContentOnly)
		if err != nil {
			return ResolvedFont{}, err
		}
		if r.textContentOnly && r.fontMetrics != nil {
			if units, asc, desc, gap, probeErr := basefont.ReadFontVerticalMetricsAt(bytes.NewReader(data), int64(len(data)), 0); probeErr == nil {
				lightDigest := lightMetricsDigest("vmetrics", "", units, asc, desc, gap)
				r.fontMetrics.put(lightDigest, lightVerticalMetrics{units: units, ascender: asc, desc: desc, gap: gap}, 128)
				return ResolvedFont{Data: lightMetricsSentinel, Source: path.Base(definition.FontFile), Exact: true, digest: lightDigest}, nil
			}
		}
		return ResolvedFont{Data: data, Source: path.Base(definition.FontFile), Face: face, Exact: true, digest: digest}, nil
	}
	if r.textContentOnly && !exact && r.fontMetrics != nil {
		if std, ok := basefont.LookupStandard14([]string{definition.FontName, definition.FamilyName}, definition.Bold, definition.Italic); ok {
			asc, desc, gap := std.VerticalMetrics()
			digest := lightMetricsDigest("std14", std.Name(), std.UnitsPerEm(), asc, desc, gap)
			r.fontMetrics.put(digest, standard14FontMetrics{Standard14Metrics: std}, 128)
			return ResolvedFont{Data: lightMetricsSentinel, Source: std.Name(), Exact: false, digest: digest}, nil
		}
	}
	if isBuiltinSFNTBackend(backend) {
		for _, source := range r.fontSources(id, definition) {
			if exact && !source.exact {
				continue
			}
			if r.textContentOnly {
				if light, ok := r.probeFontSourceLightMetrics(source); ok {
					return light, nil
				}
			}
			key, ok := fontSourceCacheKey(source, definition)
			if !ok {
				continue
			}
			if lazy && key.kind == fontSourceFile && r.fontSourcesCache != nil && r.fontSourcesCache.lazyResolved != nil {
				lazyEntry, err := r.fontSourcesCache.lazyResolved.load(ctx, key, func() (fontSourceLazyResolved, int, error) {
					sfnt, digest, openErr := basefont.OpenSFNTFileLazy(ctx, key.name, key.face)
					if openErr != nil {
						return fontSourceLazyResolved{}, 0, openErr
					}
					metrics := newLazySFNTFontMetrics(sfnt, digest)
					face, faceErr := metrics.resolvedFace()
					if faceErr != nil {
						return fontSourceLazyResolved{}, 0, fontFaceResolveError{err: faceErr}
					}
					cost := sfnt.MemoryCost() + 512
					if r.fontMetrics != nil {
						r.fontMetrics.put(digest, metrics, cost)
					}
					return fontSourceLazyResolved{metrics: metrics, digest: digest, face: face}, cost, nil
				})
				if err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return ResolvedFont{}, err
					}
					var faceErr fontFaceResolveError
					if errors.As(err, &faceErr) {
						return ResolvedFont{}, faceErr.err
					}
					continue
				}
				face := lazyEntry.face
				face.Index = source.face
				return ResolvedFont{Source: source.name, Face: &face, Exact: source.exact, digest: lazyEntry.digest, lazyMetrics: lazyEntry.metrics}, nil
			}
			resolved, err := r.fontSourcesCache.resolved.load(ctx, key, func() (fontSourceResolved, int, error) {
				data, digest, err := r.readFontSourceKeyWithDigest(key)
				if err != nil {
					return fontSourceResolved{}, 0, err
				}
				metrics, err := openSFNTFont(data, digest, true)
				if err != nil {
					return fontSourceResolved{}, 0, err
				}
				written, digest, face, err := metrics.(*sfntFontMetrics).resolvedWrite()
				if err != nil {
					return fontSourceResolved{}, 0, fontFaceResolveError{err: err}
				}
				cost := len(written) + 512
				if r.fontMetrics != nil {
					r.fontMetrics.put(digest, metrics, cost)
				}
				return fontSourceResolved{data: written, digest: digest, face: face}, cost, nil
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return ResolvedFont{}, err
				}
				var faceErr fontFaceResolveError
				if errors.As(err, &faceErr) {
					return ResolvedFont{}, faceErr.err
				}
				continue
			}
			face := resolved.face
			face.Index = source.face
			return ResolvedFont{Data: resolved.data, Source: source.name, Face: &face, Exact: source.exact, digest: resolved.digest}, nil
		}
	} else if source, metrics := r.fontSourceMatch(backend, id, definition, exact); metrics != nil {
		var data []byte
		var digest [32]byte
		var face FontFace
		var err error
		if typed, ok := metrics.(*sfntFontMetrics); ok {
			data, digest, face, err = typed.resolvedWrite()
		} else {
			data = metrics.Write()
			faces, faceErr := (FontFile{Data: data}).Faces()
			if faceErr != nil {
				err = faceErr
			} else {
				face = faces[0]
			}
		}
		if err != nil {
			return ResolvedFont{}, err
		}
		face.Index = source.face
		return ResolvedFont{Data: data, Source: source.name, Face: &face, Exact: source.exact, digest: digest}, nil
	}
	if err := ctx.Err(); err != nil {
		return ResolvedFont{}, err
	}
	if exact {
		return ResolvedFont{}, fmt.Errorf("font %q is unavailable", id)
	}
	if lazy && isBuiltinSFNTBackend(backend) {
		if !r.fontSourcesCache.lazyFallbackRead {
			if err := ctx.Err(); err != nil {
				return ResolvedFont{}, err
			}
			var loaded ResolvedFont
			if basefont.CanLoadSystemFonts() {
				for _, name := range basefont.DefaultSystemNames() {
					if err := ctx.Err(); err != nil {
						return ResolvedFont{}, err
					}
					key, ok := fontSourceCacheKey(fontSource{kind: fontSourceSystem, name: name}, &Font{})
					if !ok || key.kind != fontSourceFile {
						continue
					}
					sfnt, digest, openErr := basefont.OpenSFNTFileLazy(ctx, key.name, key.face)
					if openErr != nil {
						if errors.Is(openErr, context.Canceled) || errors.Is(openErr, context.DeadlineExceeded) {
							return ResolvedFont{}, openErr
						}
						if err := ctx.Err(); err != nil {
							return ResolvedFont{}, err
						}
						continue
					}
					metrics := newLazySFNTFontMetrics(sfnt, digest)
					if r.fontMetrics != nil {
						r.fontMetrics.put(digest, metrics, sfnt.MemoryCost()+512)
					}
					loaded = ResolvedFont{digest: digest, lazyMetrics: metrics}
					break
				}
			}
			if err := ctx.Err(); err != nil {
				return ResolvedFont{}, err
			}
			r.fontSourcesCache.lazyFallback = loaded
			r.fontSourcesCache.lazyFallbackRead = true
		}
		return r.fontSourcesCache.lazyFallback, nil
	}
	if !r.fontSourcesCache.fallbackRead {
		if err := ctx.Err(); err != nil {
			return ResolvedFont{}, err
		}
		var loaded ResolvedFont
		if basefont.CanLoadSystemFonts() {
			for _, name := range basefont.DefaultSystemNames() {
				if err := ctx.Err(); err != nil {
					return ResolvedFont{}, err
				}
				key, ok := fontSourceCacheKey(fontSource{kind: fontSourceSystem, name: name}, &Font{})
				if !ok {
					continue
				}
				data, digest, err := r.readFontSourceKeyWithDigest(key)
				if err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return ResolvedFont{}, err
					}
					if err := ctx.Err(); err != nil {
						return ResolvedFont{}, err
					}
					continue
				}
				metrics, err := openFontWithDigest(backend, data, digest, true)
				if err == nil {
					var written []byte
					var digest [32]byte
					if typed, ok := metrics.(*sfntFontMetrics); ok {
						written, digest = typed.cachedWrite()
						if r.fontMetrics != nil {
							r.fontMetrics.put(digest, metrics, len(written)+512)
						}
					} else {
						written = metrics.Write()
					}
					loaded = ResolvedFont{Data: written, digest: digest}
					break
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return ResolvedFont{}, err
		}
		r.fontSourcesCache.fallback = loaded
		r.fontSourcesCache.fallbackRead = true
	}
	return r.fontSourcesCache.fallback, nil
}

// fontSources 获取字体来源列表
// 入参: fontID 字体ID, font OFD字体定义
// 返回: []fontSource 字体来源列表
func (r *Renderer) fontSources(fontID string, font *Font) []fontSource {
	cacheKey := fontCandidateKey{id: fontID, fontName: font.FontName, familyName: font.FamilyName, bold: font.Bold, italic: font.Italic}
	if sources, ok := r.fontSourcesCache.shared.getCandidates(cacheKey); ok {
		return sources
	}
	bold, italic := font.Bold, font.Italic
	names := []string{font.FontName, font.FamilyName}
	sources := make([]fontSource, 0)
	seen := make(map[fontSourceKey]bool)
	for _, dir := range r.fontDirs {
		for _, match := range r.matchFontFiles(dir, names, bold, italic) {
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
		}
	}
	for index := range r.fontFS {
		for _, match := range r.matchFontFS(index, names, bold, italic) {
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFS, index: index, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
		}
	}
	sortFontSources(sources)
	systemStart := len(sources)
	if basefont.CanLoadSystemFonts() {
		hasExactSystem := false
		for _, match := range basefont.MatchSystemFonts(names, bold, italic) {
			if match.Rank == basefont.MatchExact {
				hasExactSystem = true
			}
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
		}
		if !hasExactSystem {
			for _, name := range basefont.SystemNames(names...) {
				source := fontSource{kind: fontSourceSystem, name: name, exact: true}
				for i, requested := range names {
					if basefont.NormalizeName(name) == basefont.NormalizeName(requested) {
						source.priority = (i - len(names)) * 2
						break
					}
				}
				sources = appendFontSource(sources, seen, source)
			}
		}
	}
	sortFontSources(sources[systemStart:])
	if basefont.CanLoadSystemFonts() {
		for _, fallbackName := range standardSymbolFallbackNames(names...) {
			for _, match := range basefont.MatchSystemFonts([]string{fallbackName}, bold, italic) {
				sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face, exact: false})
			}
		}
	}
	for _, dir := range r.fontDirs {
		for _, match := range r.matchFontFiles(dir, nil, bold, italic) {
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face})
		}
	}
	for index := range r.fontFS {
		for _, match := range r.matchFontFS(index, nil, bold, italic) {
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFS, index: index, name: match.Name, face: match.Face})
		}
	}
	for index := range r.fontFS {
		names, _ := r.fontFSNames(index)
		for _, name := range names {
			sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFS, index: index, name: name})
		}
	}
	r.fontSourcesCache.shared.setCandidates(cacheKey, sources)
	return sources
}

// matchFontFiles 查找字体文件，复用按目录修改时间校验的进程级倒排索引并并发去重扫描
// 入参: dir 字体目录, names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []basefont.FileMatch 字体匹配列表
func (r *Renderer) matchFontFiles(dir string, names []string, bold, italic bool) []basefont.FileMatch {
	return loadProcessFontDirIndex(dir).Matches(names, bold, italic)
}

// matchFontFS 匹配字体文件系统中的字体名称
// 入参: index 字体文件系统索引, names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []basefont.FileMatch 字体匹配列表
func (r *Renderer) matchFontFS(index int, names []string, bold, italic bool) []basefont.FileMatch {
	fsys := r.fontFS[index]
	if fonts, ok := fsys.(*FontFS); ok {
		return fonts.index.Matches(names, bold, italic)
	}
	fileIndex, ok := r.fontSourcesCache.shared.getFilesystem(index)
	if !ok {
		files, err := r.fontFSNames(index)
		if err != nil {
			return nil
		}
		candidates := basefont.FileCandidates(files, path.Base)
		for i, candidate := range candidates {
			file, err := fsys.Open(candidate.Name)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil
				}
				continue
			}
			reader, ok := file.(io.ReaderAt)
			if !ok {
				data, _ := io.ReadAll(file)
				reader = bytes.NewReader(data)
			}
			candidates = basefont.AppendFileNames(candidates, i, basefont.FileNames(reader))
			file.Close()
		}
		fileIndex = basefont.BuildFileIndex(candidates)
		r.fontSourcesCache.shared.setFilesystem(index, fileIndex)
	}
	return fileIndex.Matches(names, bold, italic)
}

// fontFSNames 复用当前字体来源的目录条目，保留无扩展名文件的回退，失败结果不缓存
// 入参: index 字体文件系统索引
// 返回: []string 只读文件名列表, error 目录读取错误
func (r *Renderer) fontFSNames(index int) ([]string, error) {
	if names, ok := r.fontSourcesCache.shared.getNames(index); ok {
		return names, nil
	}
	var names []string
	var err error
	if glob, ok := r.fontFS[index].(fs.GlobFS); ok {
		names, err = glob.Glob("*")
	} else {
		var entries []fs.DirEntry
		entries, err = fs.ReadDir(r.fontFS[index], ".")
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
	}
	if err == nil {
		r.fontSourcesCache.shared.setNames(index, names)
	}
	return names, err
}

// getCandidates 读取共享字体候选列表
// 入参: key 字体候选键
// 返回: []fontSource 候选来源, bool 是否命中
func (s *sharedFontSourceIndex) getCandidates(key fontCandidateKey) ([]fontSource, bool) {
	s.mu.RLock()
	sources, ok := s.candidates[key]
	s.mu.RUnlock()
	return sources, ok
}

// setCandidates 写入共享字体候选列表
// 入参: key 字体候选键, sources 候选来源
func (s *sharedFontSourceIndex) setCandidates(key fontCandidateKey, sources []fontSource) {
	s.mu.Lock()
	s.candidates[key] = sources
	s.mu.Unlock()
}

// getFilesystem 读取共享文件系统字体索引
// 入参: index 文件系统索引
// 返回: *basefont.FileIndex 倒排索引, bool 是否命中
func (s *sharedFontSourceIndex) getFilesystem(index int) (*basefont.FileIndex, bool) {
	s.mu.RLock()
	idx, ok := s.filesystems[index]
	s.mu.RUnlock()
	return idx, ok
}

// setFilesystem 写入共享文件系统字体索引
// 入参: index 文件系统索引, idx 倒排索引
func (s *sharedFontSourceIndex) setFilesystem(index int, idx *basefont.FileIndex) {
	s.mu.Lock()
	s.filesystems[index] = idx
	s.mu.Unlock()
}

// getNames 读取共享文件系统目录条目
// 入参: index 文件系统索引
// 返回: []string 文件名列表, bool 是否命中
func (s *sharedFontSourceIndex) getNames(index int) ([]string, bool) {
	s.mu.RLock()
	names, ok := s.names[index]
	s.mu.RUnlock()
	return names, ok
}

// setNames 写入共享文件系统目录条目
// 入参: index 文件系统索引, names 文件名列表
func (s *sharedFontSourceIndex) setNames(index int, names []string) {
	s.mu.Lock()
	s.names[index] = names
	s.mu.Unlock()
}

// child 复用相同来源的文件索引、候选与数据，回退状态保持独立
// 返回: *fontSourceCache 独立文档缓存
func (c *fontSourceCache) child() *fontSourceCache {
	return &fontSourceCache{shared: c.shared, data: c.data, collections: c.collections, resolved: c.resolved, lazyResolved: c.lazyResolved, embedded: c.embedded}
}
