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

package font

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows字体注册表子键路径与规范路径查询标志常量
const (
	windowsFontsRegistryPath = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Fonts`
	winFileNameNormalized    = 0
)

// procGetUserDefaultUILanguage 获取当前Windows用户界面默认语言标识
var procGetUserDefaultUILanguage = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage")

// systemRegistryFiles 读取Windows系统与用户字体注册表中登记的字体文件路径
// 返回: []string 规范化后的字体文件路径列表
func systemRegistryFiles() []string {
	files, _ := systemRegistryFonts()
	return files
}

// systemRegistryFonts 读取Windows系统与用户字体注册表中的字体路径与规范化名称索引
// 返回: []string 字体文件路径列表, map[string][]registryFontCandidate 规范化字体名到候选路径的索引
func systemRegistryFonts() ([]string, map[string][]registryFontCandidate) {
	winDir := os.Getenv("WINDIR")
	if winDir == "" {
		winDir = `C:\Windows`
	}
	sysDir := filepath.Join(winDir, "Fonts")
	userDir := ""
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		userDir = filepath.Join(local, "Microsoft", "Windows", "Fonts")
	}
	index := make(map[string][]registryFontCandidate, 512)
	files := readWindowsRegistryFonts(registry.LOCAL_MACHINE, sysDir, userDir, false, index)
	files = append(files, readWindowsRegistryFonts(registry.CURRENT_USER, sysDir, userDir, true, index)...)
	return files, index
}

// readWindowsRegistryFonts 枚举指定注册表根键下的字体条目并解析为磁盘文件路径与名称索引
// 入参: root 注册表根键, sysDir 系统字体目录, userDir 用户字体目录, isUser 是否为用户级字体键, index 可选规范化字体名索引
// 返回: []string 有效字体文件路径列表
func readWindowsRegistryFonts(root registry.Key, sysDir, userDir string, isUser bool, index map[string][]registryFontCandidate) []string {
	key, err := registry.OpenKey(root, windowsFontsRegistryPath, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer key.Close()
	names, err := key.ReadValueNames(0)
	if err != nil {
		return nil
	}
	files := make([]string, 0, len(names))
	for _, name := range names {
		val, valType, err := key.GetStringValue(name)
		if err != nil {
			continue
		}
		if valType == registry.EXPAND_SZ {
			if expanded, expErr := registry.ExpandString(val); expErr == nil {
				val = expanded
			}
		}
		resolved := resolveWindowsRegistryFontPath(val, sysDir, userDir, isUser)
		if resolved != "" && IsFontFileName(resolved) {
			files = append(files, resolved)
			if index != nil {
				indexWindowsRegistryFontName(index, name, resolved)
			}
		}
	}
	return files
}

// indexWindowsRegistryFontName 剥离注册表字体类型标记并按&拆分多面名、PostScript基名与文件词干登记到Tier-0索引
// 入参: index 规范化名称索引, rawName 注册表值名, path 规范化字体路径
func indexWindowsRegistryFontName(index map[string][]registryFontCandidate, rawName, path string) {
	parts := parseWindowsRegistryFontNames(rawName)
	var stemBold, stemItalic bool
	for _, part := range parts {
		base, bold, italic := SplitNameStyle(part)
		stemBold = stemBold || bold
		stemItalic = stemItalic || italic
		cand := registryFontCandidate{path: path, bold: bold, italic: italic}
		if norm := NormalizeName(part); norm != "" {
			appendRegistryCandidate(index, norm, cand)
		}
		if baseNorm := NormalizeName(base); baseNorm != "" {
			appendRegistryCandidate(index, baseNorm, cand)
			if trimmed := trimRegistryPostScriptSuffix(baseNorm); trimmed != "" && trimmed != baseNorm {
				appendRegistryCandidate(index, trimmed, cand)
			}
		}
	}
	baseName := filepath.Base(path)
	if dot := strings.LastIndexByte(baseName, '.'); dot > 0 {
		stem := baseName[:dot]
		stemBase, sb, si := SplitNameStyle(stem)
		cand := registryFontCandidate{path: path, bold: stemBold || sb, italic: stemItalic || si}
		if norm := NormalizeName(stem); len(norm) >= 3 {
			appendRegistryCandidate(index, norm, cand)
		}
		if baseNorm := NormalizeName(stemBase); len(baseNorm) >= 3 {
			appendRegistryCandidate(index, baseNorm, cand)
		}
	}
}

// trimRegistryPostScriptSuffix 剥离注册表规范名尾部的PostScript技术后缀
// 入参: norm 规范化字体名
// 返回: string 剥离后缀后的家族名
func trimRegistryPostScriptSuffix(norm string) string {
	for _, suffix := range []string{"psmt", "psstd", "std", "mt"} {
		if strings.HasSuffix(norm, suffix) && len(norm) > len(suffix)+2 {
			return norm[:len(norm)-len(suffix)]
		}
	}
	return norm
}

// parseWindowsRegistryFontNames 剥离尾部格式括号标签并拆分&连接的多面字体名称
// 入参: raw 注册表字体值名称
// 返回: []string 清洗后的字体面名称列表
func parseWindowsRegistryFontNames(raw string) []string {
	s := strings.TrimSpace(raw)
	for {
		trimmed := trimWindowsRegistryFormatSuffix(s)
		if trimmed == s {
			break
		}
		s = trimmed
	}
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "&")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// trimWindowsRegistryFormatSuffix 剥离Windows注册表字体名末尾的(TrueType)/(OpenType)等类型括号后缀
// 入参: s 原始名称
// 返回: string 剥离后的名称
func trimWindowsRegistryFormatSuffix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	var openIdx int
	if strings.HasSuffix(s, ")") {
		openIdx = strings.LastIndexByte(s, '(')
	} else if strings.HasSuffix(s, "）") {
		openIdx = strings.LastIndex(s, "（")
	} else {
		return s
	}
	if openIdx <= 0 {
		return s
	}
	var inner string
	if strings.HasSuffix(s, "）") {
		inner = strings.ToLower(strings.TrimSpace(s[openIdx+len("（") : len(s)-len("）")]))
	} else {
		inner = strings.ToLower(strings.TrimSpace(s[openIdx+1 : len(s)-1]))
	}
	switch inner {
	case "truetype", "opentype", "all res", "vga res", "8514a res", "ega res", "cga res", "plotter", "type 1":
		return strings.TrimSpace(s[:openIdx])
	}
	if strings.HasPrefix(inner, "truetype") || strings.HasPrefix(inner, "opentype") {
		return strings.TrimSpace(s[:openIdx])
	}
	return s
}

// appendRegistryCandidate 按规范化名称键登记去重后的注册表字体候选
// 入参: index 名称索引, key 规范化名称键, cand 候选条目
func appendRegistryCandidate(index map[string][]registryFontCandidate, key string, cand registryFontCandidate) {
	list := index[key]
	lowerPath := strings.ToLower(cand.path)
	for i := range list {
		if strings.ToLower(list[i].path) == lowerPath {
			if (cand.bold || cand.italic) && !list[i].bold && !list[i].italic {
				list[i] = cand
			}
			return
		}
	}
	index[key] = append(list, cand)
}

// resolveWindowsRegistryFontPath 将Windows注册表字体值解析为绝对文件路径
// 入参: raw 注册表原始值, sysDir 系统字体目录, userDir 用户字体目录, isUser 是否为用户级键
// 返回: string 规范化后的绝对路径，无效时返回空串
func resolveWindowsRegistryFontPath(raw, sysDir, userDir string, isUser bool) string {
	val := strings.Trim(strings.TrimSpace(raw), `"`)
	if val == "" {
		return ""
	}
	if filepath.IsAbs(val) {
		return filepath.Clean(val)
	}
	if isUser && userDir != "" {
		candidate := filepath.Join(userDir, val)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if sysDir != "" {
		return filepath.Join(sysDir, val)
	}
	return ""
}

// normalizeWindowsPath 剥离Windows扩展长路径前缀并清洗路径，消除与EvalSymlinks的前缀失配
// 入参: path 原始Windows路径
// 返回: string 规范化路径
func normalizeWindowsPath(path string) string {
	path = strings.ReplaceAll(path, "/", `\`)
	if len(path) >= 8 && strings.EqualFold(path[:8], `\\?\UNC\`) {
		if rest := strings.TrimLeft(path[8:], `\`); rest != "" {
			return filepath.Clean(`\\` + rest)
		}
		return filepath.Clean(path)
	}
	if strings.HasPrefix(path, `\\?\`) {
		rest := path[4:]
		if len(rest) >= 2 && rest[1] == ':' && (rest[0] >= 'a' && rest[0] <= 'z' || rest[0] >= 'A' && rest[0] <= 'Z') {
			return filepath.Clean(rest)
		}
	}
	return filepath.Clean(path)
}

// windowsHandleIdentity 查询Windows文件或目录句柄的规范物理路径，按需同时查询卷与文件索引标识
// 入参: path 目标路径, needID 是否查询卷与文件索引标识
// 返回: string 物理索引标识, string 规范物理路径
func windowsHandleIdentity(path string, needID bool) (string, string) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", ""
	}
	h, err := windows.CreateFile(ptr, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", ""
	}
	defer windows.CloseHandle(h)
	var id string
	if needID {
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err == nil {
			id = strconv.FormatUint(uint64(info.VolumeSerialNumber), 16) + ":" + strconv.FormatUint(uint64(info.FileIndexHigh), 16) + ":" + strconv.FormatUint(uint64(info.FileIndexLow), 16)
		}
	}
	var stackBuf [260]uint16
	buf := stackBuf[:]
	var finalPath string
	for {
		n, pathErr := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), winFileNameNormalized)
		if pathErr != nil || n == 0 {
			break
		}
		if int(n) < len(buf) {
			finalPath = normalizeWindowsPath(windows.UTF16ToString(buf[:n]))
			break
		}
		buf = make([]uint16, n+1)
	}
	return id, finalPath
}

// dirIdentity 返回Windows目录的内核物理索引键与展开联接点及短名后的规范目录路径
// 入参: clean 清洗后的目录路径, info 文件信息
// 返回: string 物理目录标识键, string 规范目录路径
func dirIdentity(clean string, _ os.FileInfo) (string, string) {
	id, finalPath := windowsHandleIdentity(clean, true)
	realDir := finalPath
	if realDir == "" {
		realDir = clean
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			realDir = resolved
		}
		realDir = normalizeWindowsPath(realDir)
	}
	if id == "" {
		id = strings.ToLower(realDir)
	}
	return id, realDir
}

// fileIdentity 返回Windows文件展开软链、联接点与短名后的规范小写去重键
// 入参: clean 清洗后的文件路径, info 文件信息
// 返回: string 文件去重键
func fileIdentity(clean string, _ os.FileInfo) string {
	_, finalPath := windowsHandleIdentity(clean, false)
	if finalPath != "" {
		return strings.ToLower(finalPath)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = resolved
	}
	return strings.ToLower(normalizeWindowsPath(clean))
}

// fastFileKey 基于已规范父目录路径构造Windows普通文件的大小写归一化去重键
// 入参: realDir 已规范化的父目录路径, name 文件名, entry 目录项
// 返回: string 文件去重键
func fastFileKey(realDir, name string, _ fs.DirEntry) string {
	return strings.ToLower(filepath.Join(realDir, name))
}

// systemNameLanguage 获取当前Windows用户界面语言对应的OpenType名称表平台与语言标识
// 返回: uint16 名称表平台标识, uint16 语言标识
func systemNameLanguage() (uint16, uint16) {
	lang, _, _ := procGetUserDefaultUILanguage.Call()
	return 3, uint16(lang)
}
