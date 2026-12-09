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

//go:build !js || !wasm

package font

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
)

// defaultSystemFontProbe 保存进程级共享的系统字体两阶段探测实例
var defaultSystemFontProbe systemFontProbe

// systemFontProbe 维护系统字体目录文件名索引、按需单文件探测缓存与全量回退索引
type systemFontProbe struct {
	listOnce  sync.Once
	files     []string
	nameIndex *FileIndex
	probedMu  sync.RWMutex
	probed    map[string][][]string
	fullOnce  sync.Once
	fullIndex *FileIndex
	fullReady atomic.Bool
	listFiles func() []string
	readNames func(string) [][]string
}

// CanLoadSystemFonts 判断当前运行环境是否允许读取系统字体
// 返回: bool 是否允许读取
func CanLoadSystemFonts() bool { return true }

// MatchSystemFonts 执行两阶段按需系统字体探针，先按文件名映射精确打开1至3个候选，未命中再回退全量扫描
// 入参: names 请求字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 按优先级排列的匹配结果
func MatchSystemFonts(names []string, bold, italic bool) []FileMatch {
	return defaultSystemFontProbe.match(names, bold, italic)
}

// SystemFontIndex 获取全量系统字体倒排索引，复用已探测单文件的内部名称缓存
// 返回: *FileIndex 系统字体倒排索引
func SystemFontIndex() *FileIndex {
	return defaultSystemFontProbe.full()
}

// initList 列出系统字体目录文件名并建立无触盘倒排索引
func (p *systemFontProbe) initList() {
	p.listOnce.Do(func() {
		if p.listFiles != nil {
			p.files = p.listFiles()
		} else {
			p.files = SystemFiles()
		}
		p.nameIndex = BuildFileIndex(FileCandidates(p.files, filepath.Base))
		p.probed = make(map[string][][]string, 16)
	})
}

// probeFile 按需打开单个字体文件读取内部名称表并缓存，避免重复磁盘读取
// 入参: name 字体文件路径
// 返回: [][]string 各字面内部名称
func (p *systemFontProbe) probeFile(name string) [][]string {
	p.probedMu.RLock()
	cached, ok := p.probed[name]
	p.probedMu.RUnlock()
	if ok {
		return cached
	}
	var faces [][]string
	if p.readNames != nil {
		faces = p.readNames(name)
	} else {
		file, err := os.Open(name)
		if err == nil {
			faces = FileNames(file)
			_ = file.Close()
		}
	}
	p.probedMu.Lock()
	if existing, exists := p.probed[name]; exists {
		p.probedMu.Unlock()
		return existing
	}
	p.probed[name] = faces
	p.probedMu.Unlock()
	return faces
}

// match 执行两阶段按需探针，文件名高置信度命中即停，未命中时回退全目录索引
// 入参: names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 字体匹配结果
func (p *systemFontProbe) match(names []string, bold, italic bool) []FileMatch {
	if p.fullReady.Load() {
		return p.fullIndex.Matches(names, bold, italic)
	}
	p.initList()
	if len(p.files) == 0 {
		return nil
	}
	queryNames := names
	if len(queryNames) == 0 {
		queryNames = DefaultSystemNames()
	}
	paths := p.nameIndex.ProbePaths(queryNames, bold, italic, 6)
	if len(paths) > 0 {
		var exactMatches []FileMatch
		var partialMatches []FileMatch
		var probedCandidates []FileCandidate
		opened := 0
		for _, candidatePath := range paths {
			opened++
			faces := p.probeFile(candidatePath)
			single := FileCandidates([]string{candidatePath}, filepath.Base)
			if len(single) == 0 {
				continue
			}
			single = AppendFileNames(single, 0, faces)
			probedCandidates = append(probedCandidates, single...)
			matches := matchFileCandidatesWithFallback(single, nil, queryNames, bold, italic, true)
			if len(matches) > 0 && matches[0].Rank == MatchExact && matches[0].styleRank == 0 && (len(exactMatches) == 0 || matches[0].Priority <= exactMatches[0].Priority) {
				return matches
			}
			for _, m := range matches {
				if m.Rank == MatchExact {
					if len(exactMatches) == 0 || m.Priority < exactMatches[0].Priority {
						exactMatches = append([]FileMatch{m}, exactMatches...)
					} else {
						exactMatches = append(exactMatches, m)
					}
				} else if m.Rank == MatchPartial {
					partialMatches = append(partialMatches, m)
				}
			}
			if opened >= 3 && len(exactMatches) > 0 {
				break
			}
		}
		if len(exactMatches) > 0 || len(partialMatches) > 0 {
			return matchFileCandidatesWithFallback(probedCandidates, BuildFileIndex(probedCandidates), queryNames, bold, italic, true)
		}
	}
	return p.full().Matches(names, bold, italic)
}

// full 构建并缓存全量系统字体倒排索引，复用第一阶段已读取的字体名称
// 返回: *FileIndex 全量倒排索引
func (p *systemFontProbe) full() *FileIndex {
	p.fullOnce.Do(func() {
		p.initList()
		candidates := FileCandidates(p.files, filepath.Base)
		n := len(candidates)
		if n == 0 {
			p.fullIndex = BuildFileIndex(candidates)
			p.fullReady.Store(true)
			return
		}
		allNames := make([][][]string, n)
		pending := make([]int, 0, n)
		p.probedMu.RLock()
		for i, c := range candidates {
			if faces, ok := p.probed[c.Name]; ok {
				allNames[i] = faces
			} else {
				pending = append(pending, i)
			}
		}
		p.probedMu.RUnlock()
		readOne := func(path string) [][]string {
			if p.readNames != nil {
				return p.readNames(path)
			}
			file, err := os.Open(path)
			if err != nil {
				return nil
			}
			faces := FileNames(file)
			_ = file.Close()
			return faces
		}
		workers := min(max(runtime.GOMAXPROCS(0)*2, 4), 16, len(pending))
		if workers <= 1 {
			for _, idx := range pending {
				allNames[idx] = readOne(candidates[idx].Name)
			}
		} else {
			var next atomic.Int64
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						k := int(next.Add(1) - 1)
						if k >= len(pending) {
							return
						}
						idx := pending[k]
						allNames[idx] = readOne(candidates[idx].Name)
					}
				}()
			}
			wg.Wait()
		}
		for i := range n {
			candidates = AppendFileNames(candidates, i, allNames[i])
		}
		p.fullIndex = BuildFileIndex(candidates)
		p.fullReady.Store(true)
	})
	return p.fullIndex
}
