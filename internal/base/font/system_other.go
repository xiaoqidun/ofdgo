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

//go:build !unix && !windows

package font

import (
	"io/fs"
	"os"
	"path/filepath"
)

// systemRegistryFiles 在非Windows平台上返回空列表
// 返回: []string 空列表
func systemRegistryFiles() []string { return nil }

// systemRegistryFonts 在非Windows平台上返回空的注册表路径与名称索引
// 返回: []string 空列表, map[string][]registryFontCandidate 空索引
func systemRegistryFonts() ([]string, map[string][]registryFontCandidate) { return nil, nil }

// dirIdentity 返回通用平台下的规范目录去重键与目录路径
// 入参: clean 清洗后的目录路径, info 文件信息
// 返回: string 目录去重键, string 规范目录路径
func dirIdentity(clean string, _ os.FileInfo) (string, string) {
	realDir := clean
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		realDir = resolved
	}
	realDir = filepath.Clean(realDir)
	return realDir, realDir
}

// fileIdentity 返回通用平台下的规范文件路径去重键
// 入参: clean 清洗后的文件路径, info 文件信息
// 返回: string 文件去重键
func fileIdentity(clean string, _ os.FileInfo) string {
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = resolved
	}
	return filepath.Clean(clean)
}

// fastFileKey 返回通用平台下的普通文件规范路径键
// 入参: realDir 已规范化的父目录路径, name 文件名, entry 目录项
// 返回: string 文件去重键
func fastFileKey(realDir, name string, _ fs.DirEntry) string {
	return filepath.Clean(filepath.Join(realDir, name))
}

// systemNameLanguage 在WASM或其他无本地语言环境平台返回未知标识
// 返回: uint16 名称表平台标识, uint16 语言标识
func systemNameLanguage() (uint16, uint16) {
	return 0xffff, 0xffff
}
