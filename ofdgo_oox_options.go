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

import (
	"context"
	"crypto/x509"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/xiaoqidun/ooxgo"
)

// Office导出时的版面重建策略枚举
const (
	// OOXLayoutAuto 按每页图文复杂度自动在流式重排与高保真版面之间切换
	OOXLayoutAuto OOXLayoutMode = iota
	// OOXLayoutFlow 优先构建连续可编辑的流式段落与表格
	OOXLayoutFlow
	// OOXLayoutExact 优先按原页坐标精确还原复杂版面
	OOXLayoutExact
)

// Excel工作表导入成页的布局模式枚举
const (
	// OOXSheetLayoutAuto 按当前调用路径默认策略决定工作表布局模式
	OOXSheetLayoutAuto OOXSheetLayout = iota
	// OOXSheetLayoutPaged 按工作表纸张设置、打印区域与分页符进行分页排版
	OOXSheetLayoutPaged
	// OOXSheetLayoutSheet 按工作表有效内容自然宽高成页并自动等宽纵向续页
	OOXSheetLayoutSheet
)

// OOX数字签名证书吊销状态标准错误
var (
	ErrOOXCertRevoked       = errors.New("certificate revoked")
	ErrOOXRevocationUnknown = errors.New("certificate revocation status unknown")
)

// OOXLayoutMode 选择Office导出时的版面重建策略
type OOXLayoutMode uint8

// OOXSheetLayout 选择Excel工作表导入成页的布局模式
type OOXSheetLayout uint8

// OOXRevocationRequest 封装Office数字签名吊销校验回调所需的证书链、内嵌证据与时间上下文
type OOXRevocationRequest struct {
	Cert          *x509.Certificate
	Chain         []*x509.Certificate
	EmbeddedCRLs  [][]byte
	EmbeddedOCSPs [][]byte
	SigningTime   *time.Time
	TimestampTime *time.Time
	XAdESLevel    string
}

// OOXRevocationCheckFunc 定义Office数字签名证书链CRL/OCSP吊销状态校验回调
type OOXRevocationCheckFunc func(ctx context.Context, req OOXRevocationRequest) error

// OOXImportOptions 配置DOCX、XLSX、PPTX导入的分页、工作表筛选、备注页与数字签名证书链及吊销校验策略
// SignatureVerifyOptions非nil时导入阶段将执行X.509证书链与TSA时间戳证书链校验（传入空结构体时使用系统信任根）
// SignatureRevocationVerifier非nil时导入阶段将执行数字签名证书链CRL/OCSP吊销状态校验
type OOXImportOptions struct {
	ExcelFitToWidth             int                    `json:"excelFitToWidth,omitempty"`
	ExcelAutoLandscape          bool                   `json:"excelAutoLandscape,omitempty"`
	ExcelShowGridLines          *bool                  `json:"excelShowGridLines,omitempty"`
	ExcelEvaluateAutoFilter     bool                   `json:"excelEvaluateAutoFilter,omitempty"`
	ExcelSheetLayout            OOXSheetLayout         `json:"excelSheetLayout,omitempty"`
	SourceFileName              string                 `json:"sourceFileName,omitempty"`
	SheetFilter                 []string               `json:"sheetFilter,omitempty"`
	IncludeNotesSlides          bool                   `json:"includeNotesSlides,omitempty"`
	RevisionMode                string                 `json:"revisionMode,omitempty"`
	ShowComments                *bool                  `json:"showComments,omitempty"`
	SignatureVerifyOptions      *x509.VerifyOptions    `json:"-"`
	SignatureRevocationVerifier OOXRevocationCheckFunc `json:"-"`
}

// ImportedSignature 描述外部文档导入时校验提取的数字签名摘要与证书链/时间戳状态
// Valid表示XML-DSig密码学签名与受覆盖部件摘要校验是否通过
// CertChainVerified表示是否依据OOXImportOptions.SignatureVerifyOptions执行了X.509证书链校验，为false时未执行信任根校验且CertChainValid不代表链无效
type ImportedSignature struct {
	PartPath          string `json:"partPath,omitempty"`
	Valid             bool   `json:"valid"`
	Signer            string `json:"signer,omitempty"`
	SignTime          string `json:"signTime,omitempty"`
	XAdESLevel        string `json:"xadesLevel,omitempty"`
	SetupID           string `json:"setupId,omitempty"`
	CertChainVerified bool   `json:"certChainVerified,omitempty"`
	CertChainValid    bool   `json:"certChainValid,omitempty"`
	CertVerifyError   string `json:"certVerifyError,omitempty"`
	RevocationChecked bool   `json:"revocationChecked,omitempty"`
	RevocationError   string `json:"revocationError,omitempty"`
	TimestampValid    bool   `json:"timestampValid,omitempty"`
	TimestampTime     string `json:"timestampTime,omitempty"`
	Comments          string `json:"comments,omitempty"`
	Purpose           string `json:"purpose,omitempty"`
	Error             string `json:"error,omitempty"`
}

// OOXExportOptions 配置DOCX、XLSX、PPTX导出的版面模式与资源策略
type OOXExportOptions struct {
	LayoutMode      OOXLayoutMode `json:"layoutMode,omitempty"`
	EmbedFonts      bool          `json:"embedFonts,omitempty"`
	PreserveVectors *bool         `json:"preserveVectors,omitempty"`
}

// cloneX509VerifyOptions 深拷贝X.509证书链校验选项以隔离证书池与用途切片引用
// 入参: opts 源证书链校验选项
// 返回: *x509.VerifyOptions 独立副本
func cloneX509VerifyOptions(opts *x509.VerifyOptions) *x509.VerifyOptions {
	if opts == nil {
		return nil
	}
	cp := *opts
	if opts.Roots != nil {
		cp.Roots = opts.Roots.Clone()
	}
	if opts.Intermediates != nil {
		cp.Intermediates = opts.Intermediates.Clone()
	}
	if len(opts.KeyUsages) > 0 {
		cp.KeyUsages = slices.Clone(opts.KeyUsages)
	}
	return &cp
}

// cloneOOXImportOptions 深拷贝Office导入选项以隔离指针与切片引用
// 入参: options 源Office导入选项
// 返回: OOXImportOptions 独立副本
func cloneOOXImportOptions(options OOXImportOptions) OOXImportOptions {
	if options.ExcelShowGridLines != nil {
		v := *options.ExcelShowGridLines
		options.ExcelShowGridLines = &v
	}
	if len(options.SheetFilter) > 0 {
		cp := make([]string, len(options.SheetFilter))
		copy(cp, options.SheetFilter)
		options.SheetFilter = cp
	}
	if options.ShowComments != nil {
		v := *options.ShowComments
		options.ShowComments = &v
	}
	if options.SignatureVerifyOptions != nil {
		options.SignatureVerifyOptions = cloneX509VerifyOptions(options.SignatureVerifyOptions)
	}
	return options
}

// ooxImportOptionsActive 判断Office导入选项是否包含非零干预配置
// 入参: options Office导入选项
// 返回: bool 是否配置了非默认选项
func ooxImportOptionsActive(options OOXImportOptions) bool {
	return options.ExcelFitToWidth > 0 || options.ExcelAutoLandscape || options.ExcelShowGridLines != nil || options.ExcelEvaluateAutoFilter || options.ExcelSheetLayout != OOXSheetLayoutAuto || strings.TrimSpace(options.SourceFileName) != "" || len(options.SheetFilter) > 0 || options.IncludeNotesSlides || strings.TrimSpace(options.RevisionMode) != "" || options.ShowComments != nil || options.SignatureVerifyOptions != nil || options.SignatureRevocationVerifier != nil
}

// ooxImportTransformsSameFormat 判断Office导入选项是否要求在同格式转换时重建内容（不含XLSX原生支持的SheetFilter、仅影响渲染成页的ExcelSheetLayout与纯验签回调）
// 入参: format 文档格式, options Office导入选项
// 返回: bool 是否必须退出同格式直通改走完整转换
func ooxImportTransformsSameFormat(format string, options OOXImportOptions) bool {
	if options.ExcelFitToWidth > 0 || options.ExcelAutoLandscape || options.ExcelShowGridLines != nil || options.ExcelEvaluateAutoFilter || strings.TrimSpace(options.SourceFileName) != "" || options.IncludeNotesSlides || strings.TrimSpace(options.RevisionMode) != "" || options.ShowComments != nil {
		return true
	}
	return format != FormatXLSX && len(options.SheetFilter) > 0
}

// ooxContainerLimitsFromRuntime 将运行时单条目解压上限配置转换为下游ooxgo容器限额
// 入参: rt 运行时策略，可为nil
// 返回: ooxgo.ContainerLimits 容器限额配置, bool 是否应透传至ooxgo
func ooxContainerLimitsFromRuntime(rt *Runtime) (ooxgo.ContainerLimits, bool) {
	if rt == nil {
		return ooxgo.ContainerLimits{}, false
	}
	maxEntry := rt.options.MaxEntryBytes
	if maxEntry < 0 {
		return ooxgo.ContainerLimits{
			MaxEntries:          -1,
			MaxPartBytes:        -1,
			MaxTotalBytes:       -1,
			MaxStreamPartBytes:  -1,
			MaxRelsBytes:        -1,
			MaxReaderTotalBytes: -1,
			MaxDepth:            -1,
		}, true
	}
	if maxEntry == 0 {
		return ooxgo.ContainerLimits{}, false
	}
	limits := ooxgo.ContainerLimits{
		MaxPartBytes:       maxEntry,
		MaxStreamPartBytes: maxEntry,
		MaxRelsBytes:       maxEntry,
	}
	if maxEntry > int64(2<<30) {
		limits.MaxTotalBytes = -1
		limits.MaxReaderTotalBytes = -1
	}
	return limits, true
}

// ooxExportOptionsActive 判断Office导出选项是否包含非零干预配置
// 入参: options Office导出选项
// 返回: bool 是否配置了非默认选项
func ooxExportOptionsActive(options OOXExportOptions) bool {
	return options.LayoutMode != OOXLayoutAuto || options.EmbedFonts || options.PreserveVectors != nil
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
