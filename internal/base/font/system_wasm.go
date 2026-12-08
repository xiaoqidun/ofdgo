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

//go:build js && wasm

package font

// CanLoadSystemFonts 判断当前运行环境是否允许读取系统字体
// 返回: bool 是否允许读取
func CanLoadSystemFonts() bool { return false }

// MatchSystemFonts 在WASM环境中不读取本地系统字体，返回空列表
// 入参: names 请求字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 空匹配列表
func MatchSystemFonts(names []string, bold, italic bool) []FileMatch { return nil }

// SystemFontIndex 在WASM环境中返回空索引
// 返回: *FileIndex 空索引
func SystemFontIndex() *FileIndex { return nil }
