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

//go:build unix

package font

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// systemRegistryFiles 在Unix平台上不读取注册表，返回空列表
// 返回: []string 空列表
func systemRegistryFiles() []string { return nil }

// systemRegistryFonts 在Unix平台上返回空的注册表路径与名称索引
// 返回: []string 空列表, map[string][]registryFontCandidate 空索引
func systemRegistryFonts() ([]string, map[string][]registryFontCandidate) { return nil, nil }

// dirIdentity 返回Unix下基于设备号与inode的精确物理目录标识及规范目录路径
// 入参: clean 清洗后的目录路径, info 文件信息
// 返回: string 物理目录标识键, string 规范目录路径
func dirIdentity(clean string, info os.FileInfo) (string, string) {
	realDir := clean
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		realDir = resolved
	}
	realDir = filepath.Clean(realDir)
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return strconv.FormatUint(uint64(st.Dev), 16) + ":" + strconv.FormatUint(uint64(st.Ino), 16), realDir
		}
	}
	return realDir, realDir
}

// fileIdentity 返回Unix下基于设备号与inode的精确物理文件标识，不可用时回退规范路径
// 入参: clean 清洗后的文件路径, info 文件信息
// 返回: string 文件去重键
func fileIdentity(clean string, info os.FileInfo) string {
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return strconv.FormatUint(uint64(st.Dev), 16) + ":" + strconv.FormatUint(uint64(st.Ino), 16)
		}
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = resolved
	}
	return filepath.Clean(clean)
}

// fastFileKey 返回Unix下基于设备号与inode的普通文件物理标识，不可用时拼接规范父目录
// 入参: realDir 已规范化的父目录路径, name 文件名, entry 目录项
// 返回: string 文件去重键
func fastFileKey(realDir, name string, entry fs.DirEntry) string {
	if entry != nil {
		if info, err := entry.Info(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				return strconv.FormatUint(uint64(st.Dev), 16) + ":" + strconv.FormatUint(uint64(st.Ino), 16)
			}
		}
	}
	return filepath.Clean(filepath.Join(realDir, name))
}

// systemNameLanguage 解析Unix或Linux区域环境变量对应的OpenType名称表平台与语言标识
// 返回: uint16 名称表平台标识, uint16 语言标识
func systemNameLanguage() (uint16, uint16) {
	return resolveUnixNameLanguage(os.Getenv)
}
