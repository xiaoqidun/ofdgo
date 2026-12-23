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
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// 系统字体探针查询缓存容量、小目录直扫上限与大目录文件名过滤上限
const (
	systemFontQueryCacheLimit     = 4096
	systemFontSmallDirLimit       = 32
	systemFontFilenameFilterLimit = 16
)

// defaultSystemFontProbe 保存进程级共享的系统字体多阶段探测实例
var defaultSystemFontProbe systemFontProbe

// wellKnownSystemFontFiles 维护Tier-00静态知名路径直探表，命中时零注册表枚举与零目录扫描
var wellKnownSystemFontFiles = buildWellKnownSystemFontFiles()

// wellKnownFontEntry 描述常见系统字体的常规、粗体、斜体与粗斜体静态知名文件名
type wellKnownFontEntry struct {
	regular    []string
	bold       []string
	italic     []string
	boldItalic []string
}

// systemFontQueryKey 按原始请求字体名序列与样式缓存查询命中与负命中结果
type systemFontQueryKey struct {
	names  string
	bold   bool
	italic bool
}

// systemFontProbe 维护系统字体注册表索引、目录文件名索引、孤立文件索引、按需探测与负命中缓存
type systemFontProbe struct {
	regOnce        sync.Once
	regFiles       []string
	regIndex       map[string][]registryFontCandidate
	listOnce       sync.Once
	files          []string
	nameIndex      *FileIndex
	unregOnce      sync.Once
	unregFiles     []string
	unregIndexOnce sync.Once
	unregIndex     *FileIndex
	probedMu       sync.RWMutex
	probed         map[string][][]string
	queryMu        sync.RWMutex
	queryCache     map[systemFontQueryKey][]FileMatch
	fullOnce       sync.Once
	fullIndex      *FileIndex
	fullReady      atomic.Bool
	wellKnownDirs  func() []string
	listFiles      func() []string
	readNames      func(string) [][]string
	readReg        func() ([]string, map[string][]registryFontCandidate)
}

// buildWellKnownSystemFontFiles 构造规范化名称到静态知名系统字体文件名的O(1)直探表
// 返回: map[string]wellKnownFontEntry 规范名到知名文件名映射
func buildWellKnownSystemFontFiles() map[string]wellKnownFontEntry {
	entries := []struct {
		keys  []string
		entry wellKnownFontEntry
	}{
		{
			keys:  []string{"宋体", "新宋体", "simsun", "nsimsun", "simsunextb", "stsonglight", "adobesongstd", "adobesongstdlight", "songti", "songtisc", "stsongtisc", "stsongtiscregular"},
			entry: wellKnownFontEntry{regular: []string{"simsun.ttc", "simsun.ttf"}},
		},
		{
			keys:  []string{"楷体", "kaiti", "simkai", "楷体_GB2312", "KaiTi_GB2312", "adobekaitistd", "adobekaitistdregular", "kaitisc", "stkaitisc"},
			entry: wellKnownFontEntry{regular: []string{"simkai.ttf", "kaiti.ttf"}},
		},
		{
			keys:  []string{"仿宋", "fangsong", "simfang", "仿宋_GB2312", "FangSong_GB2312", "adobefangsongstd", "adobefangsongstdregular", "fangsongsc"},
			entry: wellKnownFontEntry{regular: []string{"simfang.ttf", "fangsong.ttf"}},
		},
		{
			keys:  []string{"黑体", "simhei", "heiti", "stheiti", "adobeheitistd", "adobeheitistdregular", "heitisc", "stheitisc"},
			entry: wellKnownFontEntry{regular: []string{"simhei.ttf"}},
		},
		{
			keys:  []string{"微软雅黑", "microsoftyahei", "microsoftyaheiui", "yahei", "msyh", "pingfangsc"},
			entry: wellKnownFontEntry{regular: []string{"msyh.ttc", "msyh.ttf"}, bold: []string{"msyhbd.ttc", "msyhbd.ttf", "msyh.ttc"}},
		},
		{
			keys:  []string{"等线", "dengxian", "dengxianlight"},
			entry: wellKnownFontEntry{regular: []string{"Deng.ttf"}, bold: []string{"Dengb.ttf", "Deng.ttf"}},
		},
		{
			keys:  []string{"couriernew", "courier", "couriernewpsmt", "couriernewps", "courierstd", "courierbold", "courieroblique", "courierboldoblique", "couriernewpsboldmt", "couriernewpsitalicmt", "couriernewpsbolditalicmt"},
			entry: wellKnownFontEntry{regular: []string{"cour.ttf"}, bold: []string{"courbd.ttf", "cour.ttf"}, italic: []string{"couri.ttf", "cour.ttf"}, boldItalic: []string{"courbi.ttf", "cour.ttf"}},
		},
		{
			keys:  []string{"timesnewroman", "times", "timesroman", "timesnewromanpsmt", "timesnewromanps", "timesltstd", "timesbold", "timesitalic", "timesbolditalic", "timesnewromanpsboldmt", "timesnewromanpsitalicmt", "timesnewromanpsbolditalicmt"},
			entry: wellKnownFontEntry{regular: []string{"times.ttf"}, bold: []string{"timesbd.ttf", "times.ttf"}, italic: []string{"timesi.ttf", "times.ttf"}, boldItalic: []string{"timesbi.ttf", "times.ttf"}},
		},
		{
			keys:  []string{"arial", "helvetica", "arialmt", "arialboldmt", "arialitalicmt", "arialbolditalicmt", "helveticaneue", "helveticabold", "helveticaoblique", "helveticaboldoblique", "arialunicodems", "arialnarrow"},
			entry: wellKnownFontEntry{regular: []string{"arial.ttf"}, bold: []string{"arialbd.ttf", "arial.ttf"}, italic: []string{"ariali.ttf", "arial.ttf"}, boldItalic: []string{"arialbi.ttf", "arial.ttf"}},
		},
		{
			keys:  []string{"calibri", "calibrilight"},
			entry: wellKnownFontEntry{regular: []string{"calibri.ttf"}, bold: []string{"calibrib.ttf", "calibri.ttf"}, italic: []string{"calibrii.ttf", "calibri.ttf"}, boldItalic: []string{"calibriz.ttf", "calibri.ttf"}},
		},
		{
			keys:  []string{"cambria", "cambriamath"},
			entry: wellKnownFontEntry{regular: []string{"cambria.ttc"}, bold: []string{"cambriab.ttf", "cambria.ttc"}, italic: []string{"cambriai.ttf", "cambria.ttc"}, boldItalic: []string{"cambriaz.ttf", "cambria.ttc"}},
		},
		{
			keys:  []string{"consolas"},
			entry: wellKnownFontEntry{regular: []string{"consola.ttf"}, bold: []string{"consolab.ttf", "consola.ttf"}, italic: []string{"consolai.ttf", "consola.ttf"}, boldItalic: []string{"consolaz.ttf", "consola.ttf"}},
		},
		{
			keys:  []string{"segoeui"},
			entry: wellKnownFontEntry{regular: []string{"segoeui.ttf"}, bold: []string{"segoeuib.ttf", "segoeui.ttf"}, italic: []string{"segoeuii.ttf", "segoeui.ttf"}, boldItalic: []string{"segoeuiz.ttf", "segoeui.ttf"}},
		},
		{
			keys:  []string{"segoeuisymbol"},
			entry: wellKnownFontEntry{regular: []string{"seguisym.ttf"}},
		},
		{
			keys:  []string{"segoeuiemoji"},
			entry: wellKnownFontEntry{regular: []string{"seguiemj.ttf"}},
		},
		{
			keys:  []string{"tahoma"},
			entry: wellKnownFontEntry{regular: []string{"tahoma.ttf"}, bold: []string{"tahomabd.ttf", "tahoma.ttf"}},
		},
		{
			keys:  []string{"verdana"},
			entry: wellKnownFontEntry{regular: []string{"verdana.ttf"}, bold: []string{"verdanab.ttf", "verdana.ttf"}, italic: []string{"verdanai.ttf", "verdana.ttf"}, boldItalic: []string{"verdanaz.ttf", "verdana.ttf"}},
		},
		{
			keys:  []string{"georgia"},
			entry: wellKnownFontEntry{regular: []string{"georgia.ttf"}, bold: []string{"georgiab.ttf", "georgia.ttf"}, italic: []string{"georgiai.ttf", "georgia.ttf"}, boldItalic: []string{"georgiaz.ttf", "georgia.ttf"}},
		},
		{
			keys:  []string{"comicsansms"},
			entry: wellKnownFontEntry{regular: []string{"comic.ttf"}, bold: []string{"comicbd.ttf", "comic.ttf"}, italic: []string{"comici.ttf", "comic.ttf"}, boldItalic: []string{"comicz.ttf", "comic.ttf"}},
		},
		{
			keys:  []string{"trebuchetms"},
			entry: wellKnownFontEntry{regular: []string{"trebuc.ttf"}, bold: []string{"trebucbd.ttf", "trebuc.ttf"}, italic: []string{"trebucit.ttf", "trebuc.ttf"}, boldItalic: []string{"trebucbi.ttf", "trebuc.ttf"}},
		},
		{
			keys:  []string{"palatinolinotype", "palatino"},
			entry: wellKnownFontEntry{regular: []string{"pala.ttf"}, bold: []string{"palab.ttf", "pala.ttf"}, italic: []string{"palai.ttf", "pala.ttf"}, boldItalic: []string{"palabi.ttf", "pala.ttf"}},
		},
		{
			keys:  []string{"impact"},
			entry: wellKnownFontEntry{regular: []string{"impact.ttf"}},
		},
		{
			keys:  []string{"lucidaconsole"},
			entry: wellKnownFontEntry{regular: []string{"lucon.ttf"}},
		},
		{
			keys:  []string{"lucidasansunicode"},
			entry: wellKnownFontEntry{regular: []string{"l_10646.ttf"}},
		},
		{
			keys:  []string{"msmincho", "mspmincho"},
			entry: wellKnownFontEntry{regular: []string{"msmincho.ttc"}},
		},
		{
			keys:  []string{"msgothic", "mspgothic", "msuigothic"},
			entry: wellKnownFontEntry{regular: []string{"msgothic.ttc"}},
		},
		{
			keys:  []string{"meiryo", "meiryoui"},
			entry: wellKnownFontEntry{regular: []string{"meiryo.ttc"}, bold: []string{"meiryob.ttc", "meiryo.ttc"}},
		},
		{
			keys:  []string{"yugothic", "yugothicui"},
			entry: wellKnownFontEntry{regular: []string{"YuGothR.ttc", "YuGothM.ttc"}, bold: []string{"YuGothB.ttc", "YuGothR.ttc"}},
		},
		{
			keys:  []string{"malgungothic"},
			entry: wellKnownFontEntry{regular: []string{"malgun.ttf"}, bold: []string{"malgunbd.ttf", "malgun.ttf"}},
		},
		{
			keys:  []string{"华文中宋", "stzhongsong"},
			entry: wellKnownFontEntry{regular: []string{"STZHONGS.TTF"}},
		},
		{
			keys:  []string{"华文宋体", "stsong"},
			entry: wellKnownFontEntry{regular: []string{"STSONG.TTF"}},
		},
		{
			keys:  []string{"华文楷体", "stkaiti"},
			entry: wellKnownFontEntry{regular: []string{"STKAITI.TTF"}},
		},
		{
			keys:  []string{"华文仿宋", "stfangsong"},
			entry: wellKnownFontEntry{regular: []string{"STFANGSO.TTF"}},
		},
		{
			keys:  []string{"华文细黑", "stxihei"},
			entry: wellKnownFontEntry{regular: []string{"STXIHEI.TTF"}},
		},
		{
			keys:  []string{"隶书", "lisu", "simli"},
			entry: wellKnownFontEntry{regular: []string{"SIMLI.TTF"}},
		},
		{
			keys:  []string{"幼圆", "youyuan", "simyou"},
			entry: wellKnownFontEntry{regular: []string{"SIMYOU.TTF"}},
		},
		{
			keys:  []string{"symbol", "symbolmt"},
			entry: wellKnownFontEntry{regular: []string{"symbol.ttf"}},
		},
		{
			keys:  []string{"wingdings", "zapfdingbats"},
			entry: wellKnownFontEntry{regular: []string{"wingding.ttf", "seguisym.ttf"}},
		},
	}
	table := make(map[string]wellKnownFontEntry, 64)
	for _, item := range entries {
		for _, k := range item.keys {
			if norm := NormalizeName(k); norm != "" {
				table[norm] = item.entry
			}
		}
	}
	return table
}

// CanLoadSystemFonts 判断当前运行环境是否允许读取系统字体
// 返回: bool 是否允许读取
func CanLoadSystemFonts() bool { return true }

// MatchSystemFonts 执行多阶段按需系统字体探针，结合注册表、文件名预索引与负命中缓存避免全盘扫描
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

// makeSystemFontQueryKey 构造系统字体查询结果与负命中缓存键
// 入参: names 请求字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: systemFontQueryKey 查询缓存键
func makeSystemFontQueryKey(names []string, bold, italic bool) systemFontQueryKey {
	if len(names) == 0 {
		return systemFontQueryKey{bold: bold, italic: italic}
	}
	if len(names) == 1 {
		return systemFontQueryKey{names: names[0], bold: bold, italic: italic}
	}
	return systemFontQueryKey{names: strings.Join(names, "\x00"), bold: bold, italic: italic}
}

// primaryMatchPriorityBounds 计算首个非空查询名对应的精确原名优先级与主名精确优先级上限
// 入参: queryNames 查询字体名称列表
// 返回: int 原名精确优先级, int 主名精确优先级上限
func primaryMatchPriorityBounds(queryNames []string) (int, int) {
	for i, name := range queryNames {
		if name != "" {
			base := (i - len(queryNames)) * 4
			return base, base + 2
		}
	}
	return 0, 0
}

// isIdealPrimaryProbeMatch 判断探针结果首位是否命中理想样式与最优主名或规范中英文同义别名精确匹配
// 入参: matches 探针匹配列表, queryNames 查询字体名称, primaryCeiling 主名精确优先级上限
// 返回: bool 是否允许在Tier-00或Tier-0直接短路返回
func isIdealPrimaryProbeMatch(matches []FileMatch, queryNames []string, primaryCeiling int) bool {
	if len(matches) == 0 || matches[0].Rank != MatchExact || matches[0].styleRank != 0 {
		return false
	}
	pri := matches[0].Priority
	if pri <= primaryCeiling {
		return true
	}
	primary := ""
	for _, name := range queryNames {
		if strings.TrimSpace(name) != "" {
			primary = name
			break
		}
	}
	if primary == "" {
		return false
	}
	if pri < 0 {
		idx := len(queryNames) + (pri-3)/4
		if idx >= 0 && idx < len(queryNames) && isCanonicalExactAlias(primary, queryNames[idx]) {
			return true
		}
		return false
	}
	specLimit := primaryExactSpecLimit(queryNames)
	return specLimit > 0 && pri < specLimit
}

// mergeProbeMatches 合并并按匹配层级、优先级、样式与排序名去重排序两组探针匹配结果
// 入参: primary 首选匹配列表, extra 补充匹配列表
// 返回: []FileMatch 合并后的匹配列表
func mergeProbeMatches(primary, extra []FileMatch) []FileMatch {
	if len(extra) == 0 {
		return primary
	}
	if len(primary) == 0 {
		return extra
	}
	merged := make([]FileMatch, 0, len(primary)+len(extra))
	seen := make(map[fileKey]int, len(primary)+len(extra))
	add := func(m FileMatch) {
		key := fileKey{strings.ToLower(m.Name), m.Face}
		if idx, ok := seen[key]; ok {
			if fileMatchLess(m, merged[idx]) {
				merged[idx] = m
			}
			return
		}
		seen[key] = len(merged)
		merged = append(merged, m)
	}
	for _, m := range primary {
		add(m)
	}
	for _, m := range extra {
		add(m)
	}
	sortFileMatches(merged)
	return merged
}

// collectProbeFilterTokens 从请求字体名与规范别名提取用于内存前缀和子串过滤的词元集合
// 入参: queryNames 查询字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: []string 规范化词元列表, bool 是否期望粗体, bool 是否期望斜体
func collectProbeFilterTokens(queryNames []string, bold, italic bool) ([]string, bool, bool) {
	wantBold, wantItalic := bold, italic
	tokens := make([]string, 0, len(queryNames)*2)
	seenTok := make(map[string]bool, len(queryNames)*2)
	addTok := func(s string) {
		norm := NormalizeName(s)
		if len(norm) < 2 || seenTok[norm] {
			return
		}
		seenTok[norm] = true
		tokens = append(tokens, norm)
	}
	for _, name := range queryNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		base, nb, ni := SplitNameStyle(name)
		wantBold = wantBold || nb
		wantItalic = wantItalic || ni
		addTok(base)
		addTok(name)
		for _, alias := range qualifiedNames(name) {
			addTok(alias)
		}
	}
	for _, alias := range ExactCandidateNames(queryNames...) {
		base, _, _ := SplitNameStyle(alias)
		addTok(base)
	}
	return tokens, wantBold, wantItalic
}

// probeFilenameFilteredPaths 在候选文件路径基名集合中按规范化词元零IO筛选高相关候选路径
// 入参: files 候选字体文件路径列表, queryNames 查询字体名称, bold 是否粗体, italic 是否斜体, limit 最大候选路径数
// 返回: []string 过滤排序后的候选路径列表
func probeFilenameFilteredPaths(files, queryNames []string, bold, italic bool, limit int) []string {
	if len(files) == 0 || len(queryNames) == 0 {
		return nil
	}
	tokens, wantBold, wantItalic := collectProbeFilterTokens(queryNames, bold, italic)
	if len(tokens) == 0 {
		return nil
	}
	type scoredFile struct {
		path      string
		styleRank int
		stemLen   int
	}
	var scored []scoredFile
	seenPath := make(map[string]int, 8)
	for _, f := range files {
		base := filepath.Base(f)
		stem := NormalizeName(base)
		if len(stem) < 2 {
			continue
		}
		matched := false
		for _, tok := range tokens {
			if strings.Contains(stem, tok) || (len(stem) >= 3 && strings.Contains(tok, stem)) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		_, fb, fi := SplitNameStyle(strings.TrimSuffix(base, filepath.Ext(base)))
		sr := 0
		if fb != wantBold {
			sr += 2
		}
		if fi != wantItalic {
			sr += 2
		}
		lowerPath := strings.ToLower(f)
		if idx, ok := seenPath[lowerPath]; ok {
			if sr < scored[idx].styleRank || (sr == scored[idx].styleRank && len(stem) < scored[idx].stemLen) {
				scored[idx].styleRank = sr
				scored[idx].stemLen = len(stem)
			}
			continue
		}
		seenPath[lowerPath] = len(scored)
		scored = append(scored, scoredFile{path: f, styleRank: sr, stemLen: len(stem)})
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].styleRank != scored[j].styleRank {
			return scored[i].styleRank < scored[j].styleRank
		}
		if scored[i].stemLen != scored[j].stemLen {
			return scored[i].stemLen < scored[j].stemLen
		}
		return scored[i].path < scored[j].path
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	paths := make([]string, len(scored))
	for i, item := range scored {
		paths[i] = item.path
	}
	return paths
}

// filesForStyle 按请求的粗体与斜体标志返回优先顺序的静态知名文件名列表
// 入参: bold 是否粗体, italic 是否斜体
// 返回: []string 候选文件名列表
func (e wellKnownFontEntry) filesForStyle(bold, italic bool) []string {
	switch {
	case bold && italic && len(e.boldItalic) > 0:
		return e.boldItalic
	case bold && len(e.bold) > 0:
		return e.bold
	case italic && len(e.italic) > 0:
		return e.italic
	default:
		return e.regular
	}
}

// probeWellKnownPaths 按Tier-00静态知名路径表构造待直探的系统字体文件路径，零注册表与零目录扫描
// 入参: queryNames 查询字体名称, bold 是否粗体, italic 是否斜体, limit 最大候选路径数
// 返回: []string 去重后的知名候选路径列表
func (p *systemFontProbe) probeWellKnownPaths(queryNames []string, bold, italic bool, limit int) []string {
	if len(queryNames) == 0 {
		return nil
	}
	var dirs []string
	if p.wellKnownDirs != nil {
		dirs = p.wellKnownDirs()
	} else if p.listFiles != nil || p.readReg != nil || p.readNames != nil {
		return nil
	} else {
		dirs = systemDirs()
	}
	if len(dirs) == 0 {
		return nil
	}
	wantBold, wantItalic := bold, italic
	for _, name := range queryNames {
		if _, nb, ni := SplitNameStyle(name); nb || ni {
			wantBold = wantBold || nb
			wantItalic = wantItalic || ni
		}
	}
	var paths []string
	seen := make(map[string]bool, 8)
	addEntry := func(entry wellKnownFontEntry) bool {
		for _, file := range entry.filesForStyle(wantBold, wantItalic) {
			for _, dir := range dirs {
				if dir == "" {
					continue
				}
				full := filepath.Join(dir, file)
				key := strings.ToLower(full)
				if seen[key] {
					continue
				}
				seen[key] = true
				paths = append(paths, full)
				if limit > 0 && len(paths) >= limit {
					return true
				}
			}
		}
		return false
	}
	for _, name := range queryNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		base, _, _ := SplitNameStyle(name)
		entry, ok := wellKnownSystemFontFiles[NormalizeName(base)]
		if !ok {
			entry, ok = wellKnownSystemFontFiles[NormalizeName(name)]
		}
		if ok && addEntry(entry) {
			return paths
		}
	}
	for _, alias := range ExactCandidateNames(queryNames...) {
		base, _, _ := SplitNameStyle(alias)
		entry, ok := wellKnownSystemFontFiles[NormalizeName(base)]
		if !ok {
			entry, ok = wellKnownSystemFontFiles[NormalizeName(alias)]
		}
		if ok && addEntry(entry) {
			return paths
		}
	}
	return paths
}

// initRegistry 按需读取平台字体注册表并建立Tier-0规范化名称索引
func (p *systemFontProbe) initRegistry() {
	p.regOnce.Do(func() {
		if p.readReg != nil {
			p.regFiles, p.regIndex = p.readReg()
			return
		}
		if p.listFiles != nil {
			return
		}
		p.regFiles, p.regIndex = systemRegistryFonts()
	})
}

// initList 列出系统字体目录文件名并建立无触盘倒排索引
func (p *systemFontProbe) initList() {
	p.listOnce.Do(func() {
		if p.listFiles != nil {
			p.files = p.listFiles()
		} else {
			p.initRegistry()
			p.files = systemFilesWithRegistry(p.regFiles)
		}
		p.nameIndex = BuildFileIndex(FileCandidates(p.files, filepath.Base))
		p.probedMu.Lock()
		if p.probed == nil {
			p.probed = make(map[string][][]string, 16)
		}
		p.probedMu.Unlock()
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
	if p.probed == nil {
		p.probed = make(map[string][][]string, 16)
	}
	if existing, exists := p.probed[name]; exists {
		p.probedMu.Unlock()
		return existing
	}
	p.probed[name] = faces
	p.probedMu.Unlock()
	return faces
}

// lookupQueryCache 查询已缓存的系统字体匹配或负命中结果
// 入参: key 查询缓存键
// 返回: []FileMatch 匹配结果副本, bool 是否命中缓存
func (p *systemFontProbe) lookupQueryCache(key systemFontQueryKey) ([]FileMatch, bool) {
	p.queryMu.RLock()
	cached, ok := p.queryCache[key]
	p.queryMu.RUnlock()
	if !ok {
		return nil, false
	}
	if len(cached) == 0 {
		return nil, true
	}
	return slices.Clone(cached), true
}

// storeQueryCache 写入系统字体查询结果与负命中缓存并在超上限时重置防内存无限增长
// 入参: key 查询缓存键, matches 匹配结果
// 返回: []FileMatch 返回给调用方的匹配结果
func (p *systemFontProbe) storeQueryCache(key systemFontQueryKey, matches []FileMatch) []FileMatch {
	var stored []FileMatch
	if len(matches) > 0 {
		stored = slices.Clone(matches)
	}
	p.queryMu.Lock()
	if p.queryCache == nil {
		p.queryCache = make(map[systemFontQueryKey][]FileMatch, 64)
	} else if len(p.queryCache) >= systemFontQueryCacheLimit {
		clear(p.queryCache)
	}
	p.queryCache[key] = stored
	p.queryMu.Unlock()
	return matches
}

// probeRegistryPaths 按Tier-0注册表名称索引O(1)定位候选字体路径并按样式与层级排序
// 入参: queryNames 查询字体名称, bold 是否粗体, italic 是否斜体, limit 最大候选路径数
// 返回: []string 去重排序后的候选路径列表
func (p *systemFontProbe) probeRegistryPaths(queryNames []string, bold, italic bool, limit int) []string {
	p.initRegistry()
	if len(p.regIndex) == 0 || len(queryNames) == 0 {
		return nil
	}
	wantBold, wantItalic := bold, italic
	for _, name := range queryNames {
		if _, nb, ni := SplitNameStyle(name); nb || ni {
			wantBold = wantBold || nb
			wantItalic = wantItalic || ni
		}
	}
	type scoredRegPath struct {
		path      string
		tier      int
		styleRank int
		priority  int
	}
	var scored []scoredRegPath
	seen := make(map[string]int, 8)
	addKey := func(normKey string, tier, priority int) {
		if normKey == "" {
			return
		}
		list := p.regIndex[normKey]
		for _, cand := range list {
			sr := 0
			if cand.bold != wantBold {
				sr += 2
			}
			if cand.italic != wantItalic {
				sr += 2
			}
			lowerPath := strings.ToLower(cand.path)
			if existing, ok := seen[lowerPath]; ok {
				cur := &scored[existing]
				if tier < cur.tier || (tier == cur.tier && (sr < cur.styleRank || (sr == cur.styleRank && priority < cur.priority))) {
					cur.tier = tier
					cur.styleRank = sr
					cur.priority = priority
				}
				continue
			}
			seen[lowerPath] = len(scored)
			scored = append(scored, scoredRegPath{path: cand.path, tier: tier, styleRank: sr, priority: priority})
		}
	}
	for i, name := range queryNames {
		if name == "" {
			continue
		}
		basePriority := (i - len(queryNames)) * 4
		base, _, _ := SplitNameStyle(name)
		origNorm := NormalizeName(name)
		addKey(origNorm, 0, basePriority)
		for _, variant := range styleNameVariants(base, wantBold, wantItalic) {
			if variant != origNorm {
				addKey(variant, 0, basePriority+1)
			}
		}
		if baseNorm := NormalizeName(base); baseNorm != "" && baseNorm != origNorm {
			addKey(baseNorm, 0, basePriority+2)
		}
		for _, alias := range qualifiedNames(name) {
			addKey(NormalizeName(alias), 0, basePriority+3)
		}
	}
	for i, alias := range ExactCandidateNames(queryNames...) {
		addKey(NormalizeName(alias), 0, i)
		if base, _, _ := SplitNameStyle(alias); base != "" {
			addKey(NormalizeName(base), 0, i+1)
		}
	}
	for i, alias := range SystemNames(queryNames...) {
		addKey(NormalizeName(alias), 1, i)
		if base, _, _ := SplitNameStyle(alias); base != "" {
			addKey(NormalizeName(base), 1, i+1)
		}
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].tier != scored[j].tier {
			return scored[i].tier < scored[j].tier
		}
		if scored[i].styleRank != scored[j].styleRank {
			return scored[i].styleRank < scored[j].styleRank
		}
		return scored[i].priority < scored[j].priority
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	paths := make([]string, len(scored))
	for i, item := range scored {
		paths[i] = item.path
	}
	return paths
}

// verifyProbePaths 打开少量候选字体文件验证内部名称表并返回高置信匹配结果
// 入参: paths 候选路径列表, queryNames 查询字体名称, bold 是否粗体, italic 是否斜体, requireFaces 是否要求成功读取内部名称表
// 返回: []FileMatch 验证后的匹配列表
func (p *systemFontProbe) verifyProbePaths(paths, queryNames []string, bold, italic, requireFaces bool) []FileMatch {
	if len(paths) == 0 {
		return nil
	}
	exactBase, primaryCeiling := primaryMatchPriorityBounds(queryNames)
	hasCandidateMatch := false
	var probedCandidates []FileCandidate
	for _, candidatePath := range paths {
		faces := p.probeFile(candidatePath)
		if requireFaces && len(faces) == 0 {
			continue
		}
		single := FileCandidates([]string{candidatePath}, filepath.Base)
		if len(single) == 0 {
			continue
		}
		single = AppendFileNames(single, 0, faces)
		probedCandidates = append(probedCandidates, single...)
		matches := matchFileCandidatesWithFallback(single, nil, queryNames, bold, italic, true)
		if len(matches) > 0 && matches[0].Rank == MatchExact && matches[0].styleRank == 0 && (matches[0].Priority <= exactBase || isIdealPrimaryProbeMatch(matches, queryNames, primaryCeiling)) {
			return matches
		}
		for _, m := range matches {
			if m.Rank == MatchExact || m.Rank == MatchPartial {
				hasCandidateMatch = true
				break
			}
		}
	}
	if hasCandidateMatch {
		return matchFileCandidatesWithFallback(probedCandidates, BuildFileIndex(probedCandidates), queryNames, bold, italic, true)
	}
	return nil
}

// probeRegistryFilteredPaths 在内存注册表键集合中按家族名与PostScript名前缀/子串过滤候选路径，零磁盘扫描
// 入参: queryNames 查询字体名称, bold 是否粗体, italic 是否斜体, limit 最大候选路径数
// 返回: []string 过滤排序后的候选路径列表
func (p *systemFontProbe) probeRegistryFilteredPaths(queryNames []string, bold, italic bool, limit int) []string {
	p.initRegistry()
	if len(p.regIndex) == 0 || len(queryNames) == 0 {
		return nil
	}
	tokens, wantBold, wantItalic := collectProbeFilterTokens(queryNames, bold, italic)
	if len(tokens) == 0 {
		return nil
	}
	type scoredFiltered struct {
		path      string
		styleRank int
		keyLen    int
	}
	var scored []scoredFiltered
	seenPath := make(map[string]int, 8)
	for regKey, list := range p.regIndex {
		if len(regKey) < 2 {
			continue
		}
		matched := false
		for _, tok := range tokens {
			if strings.Contains(regKey, tok) || (len(regKey) >= 3 && strings.Contains(tok, regKey)) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		for _, cand := range list {
			sr := 0
			if cand.bold != wantBold {
				sr += 2
			}
			if cand.italic != wantItalic {
				sr += 2
			}
			lowerPath := strings.ToLower(cand.path)
			if idx, ok := seenPath[lowerPath]; ok {
				if sr < scored[idx].styleRank || (sr == scored[idx].styleRank && len(regKey) < scored[idx].keyLen) {
					scored[idx].styleRank = sr
					scored[idx].keyLen = len(regKey)
				}
				continue
			}
			seenPath[lowerPath] = len(scored)
			scored = append(scored, scoredFiltered{path: cand.path, styleRank: sr, keyLen: len(regKey)})
		}
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].styleRank != scored[j].styleRank {
			return scored[i].styleRank < scored[j].styleRank
		}
		if scored[i].keyLen != scored[j].keyLen {
			return scored[i].keyLen < scored[j].keyLen
		}
		return scored[i].path < scored[j].path
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	paths := make([]string, len(scored))
	for i, item := range scored {
		paths[i] = item.path
	}
	return paths
}

// unregisteredSystemFiles 懒计算并缓存系统目录中未登记在平台注册表中的孤立字体文件路径
// 返回: []string 未在注册表中登记的字体文件路径列表
func (p *systemFontProbe) unregisteredSystemFiles() []string {
	p.unregOnce.Do(func() {
		if len(p.files) == 0 {
			return
		}
		if len(p.regFiles) == 0 {
			p.unregFiles = p.files
			return
		}
		regSet := make(map[string]struct{}, len(p.regFiles))
		for _, rf := range p.regFiles {
			regSet[strings.ToLower(rf)] = struct{}{}
		}
		var extra []string
		for _, f := range p.files {
			if _, ok := regSet[strings.ToLower(f)]; !ok {
				extra = append(extra, f)
			}
		}
		p.unregFiles = extra
	})
	return p.unregFiles
}

// unregisteredSystemIndex 为少量未登记在注册表中的孤立系统字体建立复用倒排索引，不扫描已登记字体
// 返回: *FileIndex 孤立字体倒排索引
func (p *systemFontProbe) unregisteredSystemIndex() *FileIndex {
	p.unregIndexOnce.Do(func() {
		extra := p.unregisteredSystemFiles()
		candidates := FileCandidates(extra, filepath.Base)
		for i := range candidates {
			candidates = AppendFileNames(candidates, i, p.probeFile(candidates[i].Name))
		}
		p.unregIndex = BuildFileIndex(candidates)
	})
	return p.unregIndex
}

// match 执行多阶段按需探针并缓存命中与负命中结果，按注册表与文件名预索引快速排除未命中，避免触发全盘扫描
// 入参: names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 字体匹配结果
func (p *systemFontProbe) match(names []string, bold, italic bool) []FileMatch {
	queryKey := makeSystemFontQueryKey(names, bold, italic)
	if cached, hit := p.lookupQueryCache(queryKey); hit {
		return cached
	}
	if p.fullReady.Load() {
		return p.storeQueryCache(queryKey, p.fullIndex.Matches(names, bold, italic))
	}
	queryNames := names
	if len(queryNames) == 0 {
		queryNames = DefaultSystemNames()
	}
	_, primaryCeiling := primaryMatchPriorityBounds(queryNames)
	var wkMatches []FileMatch
	if wkPaths := p.probeWellKnownPaths(queryNames, bold, italic, 6); len(wkPaths) > 0 {
		wkMatches = p.verifyProbePaths(wkPaths, queryNames, bold, italic, true)
		if isIdealPrimaryProbeMatch(wkMatches, queryNames, primaryCeiling) {
			return p.storeQueryCache(queryKey, wkMatches)
		}
	}
	var regMatches []FileMatch
	if regPaths := p.probeRegistryPaths(queryNames, bold, italic, 6); len(regPaths) > 0 {
		regMatches = p.verifyProbePaths(regPaths, queryNames, bold, italic, true)
		regMatches = mergeProbeMatches(regMatches, wkMatches)
		if isIdealPrimaryProbeMatch(regMatches, queryNames, primaryCeiling) {
			return p.storeQueryCache(queryKey, regMatches)
		}
	} else {
		regMatches = wkMatches
	}
	if filteredRegPaths := p.probeRegistryFilteredPaths(queryNames, bold, italic, 8); len(filteredRegPaths) > 0 {
		if filteredMatches := p.verifyProbePaths(filteredRegPaths, queryNames, bold, italic, true); len(filteredMatches) > 0 {
			regMatches = mergeProbeMatches(filteredMatches, regMatches)
			if isIdealPrimaryProbeMatch(regMatches, queryNames, primaryCeiling) {
				return p.storeQueryCache(queryKey, regMatches)
			}
		}
	}
	p.initList()
	if len(p.files) == 0 {
		return p.storeQueryCache(queryKey, regMatches)
	}
	if paths := p.nameIndex.ProbePaths(queryNames, bold, italic, 8); len(paths) > 0 {
		if matches := p.verifyProbePaths(paths, queryNames, bold, italic, false); len(matches) > 0 {
			merged := mergeProbeMatches(matches, regMatches)
			if len(regMatches) == 0 || isIdealPrimaryProbeMatch(merged, queryNames, primaryCeiling) {
				return p.storeQueryCache(queryKey, merged)
			}
			regMatches = merged
		}
	}
	if len(p.regIndex) > 0 {
		extraFiles := p.unregisteredSystemFiles()
		if len(extraFiles) == 0 {
			return p.storeQueryCache(queryKey, regMatches)
		}
		if len(extraFiles) <= systemFontSmallDirLimit {
			if extraMatches := p.unregisteredSystemIndex().Matches(names, bold, italic); len(extraMatches) > 0 {
				regMatches = mergeProbeMatches(extraMatches, regMatches)
			}
			return p.storeQueryCache(queryKey, regMatches)
		}
		if filteredExtra := probeFilenameFilteredPaths(extraFiles, queryNames, bold, italic, systemFontFilenameFilterLimit); len(filteredExtra) > 0 {
			if extraMatches := p.verifyProbePaths(filteredExtra, queryNames, bold, italic, false); len(extraMatches) > 0 {
				regMatches = mergeProbeMatches(extraMatches, regMatches)
			}
		}
		return p.storeQueryCache(queryKey, regMatches)
	}
	if len(p.files) <= systemFontSmallDirLimit {
		return p.storeQueryCache(queryKey, mergeProbeMatches(p.full().Matches(names, bold, italic), regMatches))
	}
	if filteredPaths := probeFilenameFilteredPaths(p.files, queryNames, bold, italic, systemFontFilenameFilterLimit); len(filteredPaths) > 0 {
		if filteredMatches := p.verifyProbePaths(filteredPaths, queryNames, bold, italic, false); len(filteredMatches) > 0 {
			regMatches = mergeProbeMatches(filteredMatches, regMatches)
		}
	}
	return p.storeQueryCache(queryKey, regMatches)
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
