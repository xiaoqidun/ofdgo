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
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// registryFontCandidate 保存平台注册表字体条目路径及名称中解析的样式标记
type registryFontCandidate struct {
	path   string
	bold   bool
	italic bool
}

// SystemFiles 获取当前系统可访问的字体文件，支持有环检测的目录符号链接跟随与平台注册表补全
// 返回: []string 去重后的字体路径，不支持系统字体的环境返回空列表
func SystemFiles() []string {
	if !CanLoadSystemFonts() {
		return nil
	}
	return collectFontFiles(systemDirs(), systemRegistryFiles())
}

// systemFilesWithRegistry 同时收集系统字体目录与已读取的注册表字体路径
// 入参: regFiles 已读取的注册表字体路径列表
// 返回: []string 去重后的系统字体文件路径列表
func systemFilesWithRegistry(regFiles []string) []string {
	if !CanLoadSystemFonts() {
		return nil
	}
	return collectFontFiles(systemDirs(), regFiles)
}

// SystemNameLanguage 获取当前操作系统区域设置对应的OpenType名称表平台与语言标识
// 返回: uint16 名称表平台标识, uint16 语言标识，未识别时返回0xffff
func SystemNameLanguage() (uint16, uint16) {
	return systemNameLanguage()
}

// collectFontFiles 扫描字体目录列表并合并额外字体路径，跟随目录符号链接同时防止环路与重复文件
// 入参: dirs 待扫描目录列表, extraFiles 额外候选字体文件路径列表
// 返回: []string 去重后的字体文件路径列表
func collectFontFiles(dirs, extraFiles []string) []string {
	var files []string
	visitedDirs := make(map[string]bool)
	scannedDirs := make(map[string]string)
	seenFiles := make(map[string]bool)
	dirCacheKey := func(dir string) string {
		if runtime.GOOS == "windows" {
			return strings.ToLower(dir)
		}
		return dir
	}
	markDirVisited := func(clean string, info os.FileInfo) (string, bool) {
		key, realDir := dirIdentity(clean, info)
		scannedDirs[dirCacheKey(clean)] = realDir
		if visitedDirs[key] {
			return "", false
		}
		visitedDirs[key] = true
		return realDir, true
	}
	addFile := func(clean, key string) {
		if seenFiles[key] {
			return
		}
		seenFiles[key] = true
		files = append(files, clean)
	}
	var walk func(dir, realDir string)
	walk = func(dir, realDir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			fullPath := filepath.Join(dir, name)
			if entry.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				info, statErr := os.Stat(fullPath)
				if statErr != nil {
					continue
				}
				if info.IsDir() {
					if nextReal, ok := markDirVisited(fullPath, info); ok {
						walk(fullPath, nextReal)
					}
					continue
				}
				if info.Mode().IsRegular() && IsFontFileName(fullPath) {
					addFile(fullPath, fileIdentity(fullPath, info))
				}
				continue
			}
			if entry.IsDir() {
				info, statErr := os.Stat(fullPath)
				if statErr == nil && info.IsDir() {
					if nextReal, ok := markDirVisited(fullPath, info); ok {
						walk(fullPath, nextReal)
					}
				}
				continue
			}
			if IsFontFileName(fullPath) {
				addFile(fullPath, fastFileKey(realDir, name, entry))
			}
		}
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		clean := filepath.Clean(dir)
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			continue
		}
		realDir, ok := markDirVisited(clean, info)
		if !ok {
			continue
		}
		walk(clean, realDir)
	}
	for _, extra := range extraFiles {
		if extra == "" || !IsFontFileName(extra) {
			continue
		}
		clean := filepath.Clean(extra)
		if runtime.GOOS == "windows" {
			if seenFiles[strings.ToLower(clean)] {
				continue
			}
		} else if seenFiles[clean] {
			continue
		}
		if realDir, ok := scannedDirs[dirCacheKey(filepath.Dir(clean))]; ok {
			if runtime.GOOS == "windows" && seenFiles[strings.ToLower(filepath.Join(realDir, filepath.Base(clean)))] {
				continue
			}
			linfo, lerr := os.Lstat(clean)
			if lerr != nil {
				continue
			}
			if linfo.Mode().IsRegular() {
				addFile(clean, fastFileKey(realDir, filepath.Base(clean), fs.FileInfoToDirEntry(linfo)))
				continue
			}
		}
		info, err := os.Stat(clean)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		addFile(clean, fileIdentity(clean, info))
	}
	return files
}

// systemDirs 获取当前操作系统的系统字体目录列表
// 返回: []string 字体目录列表
func systemDirs() []string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "android":
		return []string{"/product/fonts", "/system/fonts"}
	case "darwin":
		return []string{"/System/Library/Fonts", "/Library/Fonts", filepath.Join(home, "Library", "Fonts")}
	case "linux":
		dirs := []string{"/usr/share/fonts", "/usr/local/share/fonts", filepath.Join(home, ".fonts")}
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(home, ".local", "share")
		}
		dirs = append(dirs, filepath.Join(data, "fonts"))
		for _, dir := range filepath.SplitList(os.Getenv("XDG_DATA_DIRS")) {
			if dir != "" {
				dirs = append(dirs, filepath.Join(dir, "fonts"))
			}
		}
		return dirs
	case "windows":
		windows := os.Getenv("WINDIR")
		if windows == "" {
			windows = `C:\Windows`
		}
		dirs := []string{filepath.Join(windows, "Fonts")}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			dirs = append(dirs, filepath.Join(local, "Microsoft", "Windows", "Fonts"))
		}
		return dirs
	}
	return nil
}

// resolveUnixNameLanguage 按LANGUAGE、LC_ALL、LC_MESSAGES、LANG优先级链解析Linux或Unix显示语言
// 入参: getenv 环境变量读取函数
// 返回: uint16 名称表平台标识, uint16 语言标识
func resolveUnixNameLanguage(getenv func(string) string) (uint16, uint16) {
	if languages := strings.TrimSpace(getenv("LANGUAGE")); languages != "" {
		for _, entry := range strings.Split(languages, ":") {
			if platform, lang, ok := parseLocaleNameLanguage(entry); ok {
				return platform, lang
			}
		}
	}
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if raw := strings.TrimSpace(getenv(name)); raw != "" {
			platform, lang, _ := parseLocaleNameLanguage(raw)
			return platform, lang
		}
	}
	return 0xffff, 0xffff
}

// parseLocaleNameLanguage 将POSIX区域设置字符串映射为OpenType Windows平台语言标识
// 入参: raw 原始区域设置文本
// 返回: uint16 名称表平台标识, uint16 语言标识, bool 是否识别成功
func parseLocaleNameLanguage(raw string) (uint16, uint16, bool) {
	locale := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_"))
	locale, _, _ = strings.Cut(locale, ".")
	locale, _, _ = strings.Cut(locale, "@")
	switch locale {
	case "zh", "zh_cn", "zh_hans", "zh_hans_cn":
		return 3, 0x0804, true
	case "zh_hk", "zh_hant_hk":
		return 3, 0x0c04, true
	case "zh_mo", "zh_hant_mo":
		return 3, 0x1404, true
	case "zh_tw", "zh_hant", "zh_hant_tw":
		return 3, 0x0404, true
	case "zh_sg", "zh_hans_sg":
		return 3, 0x1004, true
	case "ja", "ja_jp":
		return 3, 0x0411, true
	case "ko", "ko_kr":
		return 3, 0x0412, true
	case "c", "posix", "en", "en_us":
		return 3, 0x0409, true
	case "en_gb":
		return 3, 0x0809, true
	}
	if strings.HasPrefix(locale, "en_") {
		return 3, 0x0409, true
	}
	return 0xffff, 0xffff, false
}
