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

package ofdgo

// Office导出时的版面重建策略枚举
const (
	// OOXLayoutAuto 按每页图文复杂度自动在流式重排与高保真版面之间切换
	OOXLayoutAuto OOXLayoutMode = iota
	// OOXLayoutFlow 优先构建连续可编辑的流式段落与表格
	OOXLayoutFlow
	// OOXLayoutExact 优先按原页坐标精确还原复杂版面
	OOXLayoutExact
)

// OOXLayoutMode 选择Office导出时的版面重建策略
type OOXLayoutMode uint8

// OOXExportOptions 配置DOCX、XLSX、PPTX导出的版面模式与资源策略
type OOXExportOptions struct {
	LayoutMode      OOXLayoutMode `json:"layoutMode,omitempty"`
	EmbedFonts      bool          `json:"embedFonts,omitempty"`
	PreserveVectors *bool         `json:"preserveVectors,omitempty"`
}

// cloneOOXExportOptions 深拷贝Office导出选项以隔离PreserveVectors指针引用
// 入参: options 源Office导出选项
// 返回: OOXExportOptions 独立副本
func cloneOOXExportOptions(options OOXExportOptions) OOXExportOptions {
	if options.PreserveVectors != nil {
		v := *options.PreserveVectors
		options.PreserveVectors = &v
	}
	return options
}
