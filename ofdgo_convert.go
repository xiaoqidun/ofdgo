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
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
	"github.com/xiaoqidun/xpsgo"
)

// 文档格式标识常量
const (
	// FormatOFD 表示OFD文档格式
	FormatOFD = "ofd"
	// FormatPDF 表示PDF文档格式
	FormatPDF = "pdf"
	// FormatSVG 表示逐页SVG矢量格式
	FormatSVG = "svg"
	// FormatPNG 表示逐页PNG位图格式
	FormatPNG = "png"
	// FormatJPG 表示逐页JPEG位图格式
	FormatJPG = "jpg"
	// FormatTXT 表示纯文本格式
	FormatTXT = "txt"
	// FormatXPS 表示XPS 1.0文档格式
	FormatXPS = "xps"
	// FormatOXPS 表示OpenXPS文档格式
	FormatOXPS = "oxps"
	// FormatDOCX 表示Word DOCX文档格式
	FormatDOCX = "docx"
	// FormatXLSX 表示Excel XLSX工作簿格式
	FormatXLSX = "xlsx"
	// FormatPPTX 表示PowerPoint PPTX演示文稿格式
	FormatPPTX = "pptx"
	// FormatHTML 表示单文件HTML5文档格式
	FormatHTML = "html"
)

// convertBufioWriterPool 跨调用复用64KiB转换输出写缓冲，降低小文档冷启动分配
var convertBufioWriterPool sync.Pool

// OutputFormat 描述文档输出格式，Paged表示逐页文件，Raster表示受DPI控制的位图
type OutputFormat struct {
	Value     string `json:"value"`
	Label     string `json:"label"`
	Extension string `json:"extension"`
	MIME      string `json:"mime"`
	Paged     bool   `json:"paged,omitempty"`
	Raster    bool   `json:"raster,omitempty"`
}

// ConvertProgress 回报open、pages、convert、fonts、fonts.*、prepare、write、write.*及export阶段，Total为0表示总量未知
type ConvertProgress struct {
	Stage     string `json:"stage"`
	Completed int    `json:"completed"`
	Total     int    `json:"total"`
}

// ConvertOptions 设置文档转换格式、页码、阅读和渲染选项
// InputFormat为空时自动识别源格式，OutputFormat指定目标输出格式，Pages使用零基索引，nil表示全部页面
// PageRange使用一基页码表达式，与Pages互斥，空字符串表示全部页面
// SkipUnchanged仅在未压缩、源格式与目标相同、未选页且字体无变更时不写出数据
// Strict禁止日期兼容、恢复缺失资源或非无损语义回退，默认在报告中记录诊断警告
// SkipHiddenSlides为true时跳过PPTX隐藏幻灯片
// FallbackRasterDPI指定导入局部合成与复杂画刷回退精度，0沿用渲染器DPI默认300dpi
// Credentials用于受保护OFD、PDF及Office解密；PasswordUTF8启用PDF UTF-8口令标准准备
// OutputPassword非空时对支持加密的输出格式(OFD/PDF/DOCX/XLSX/PPTX)启用加密写出(OFD使用GM/T0099 SM4，PDF使用AES-256，Office使用Agile AES-256)
// KeepPassword为true且未显式指定OutputPassword时，跨格式或非OFD同格式输出沿用源口令加密，OFD转OFD保持原样直通与原有加密继承
// Pool可由多个独立转换共享，nil时不限制文件间并发
// Runtime提供共享计算与缓存策略，显式Pool优先控制计算调度
// 整份PDF同格式输出直接重写PDF对象，其余PDF先转换为OFD对象再输出
// RendererOptions同时用于PDF/XPS局部合成和输出；Backends优先于RendererOptions中的后端设置
// Compression统一配置输出及PDF/XPS图片导入，文本输出不优化图片；跨格式导出XPS默认延迟子集化，同家族XPS压缩启用字体子集化
// Compatibility配置OFD读取、转换与渲染的非标准兼容选项，零值严格遵循标准，非零值优先于ReaderOptions
// FontMode仅用于OFD输出（支持保持、内嵌、外置，处理结果通过报告FontChanges返回）；内嵌自动按全包实际用字裁剪
// ResolveFile与ResolveReference用于PDF外部文件及引用表单解析
// PageOutput用于逐页格式及FormatHTML，同步调用export写出一页并自行处理提交或回滚；此时writer可为nil
// 未提供PageOutput时，逐页格式打包ZIP；所有回调返回错误均会停止转换
// DocumentIndex指定多文档OFD或XPS/OpenXPS的目标文档索引，从0开始；VersionID指定OFD历史版本标识，空字符串按默认入口打开
// PrimaryVersion显式打开OFD目标文档主入口DocRoot，与VersionID互斥；多文档OFD整包导出XPS/OpenXPS时作用于全部文档
// ExtractDocument显式提取目标文档为独立单文档输出（支持OFD及XPS/OpenXPS），OFD保留附件、书签、标引与元数据
// 未设置ExtractDocument、DocumentIndex、VersionID、PrimaryVersion及选页时，同家族文档按整包写出
type ConvertOptions struct {
	Runtime           *Runtime
	InputFormat       string
	OutputFormat      string
	DocumentIndex     int
	VersionID         string
	PrimaryVersion    bool
	ExtractDocument   bool
	Pages             []int
	PageRange         string
	SkipUnchanged     bool
	Strict            bool
	SkipHiddenSlides  bool
	FallbackRasterDPI float64
	Credentials       *Credentials
	PasswordUTF8      bool
	OutputPassword    []byte
	KeepPassword      bool
	Pool              *ConversionPool
	Compression       CompressionOptions
	OOXImport         OOXImportOptions
	OOXExport         OOXExportOptions
	HTML              HTMLOptions
	Compatibility     CompatibilityOptions
	FontMode          FontMode
	Backends          *RenderBackends
	ReaderOptions     []ReaderOption
	RendererOptions   []RendererOption
	ResolveFile       PDFFileResolver
	ResolveReference  PDFReferenceResolver
	OnProgress        func(ConvertProgress) error
	PageOutput        func(index int, export func(io.Writer) error) error
}

// ConvertReport 汇总源格式、输出格式、页数、字节数、转换警告、字体变更及导入数字签名结果
// Unchanged表示无需转换或原样交付源文件，Bytes仅统计实际输出，不包含调用方额外封装
type ConvertReport struct {
	InputFormat  string              `json:"inputFormat"`
	OutputFormat OutputFormat        `json:"outputFormat"`
	Pages        int                 `json:"pages"`
	Bytes        int64               `json:"bytes"`
	Unchanged    bool                `json:"unchanged,omitempty"`
	Warnings     []Diagnostic        `json:"warnings,omitempty"`
	FontChanges  []FontChange        `json:"fontChanges,omitempty"`
	Signatures   []ImportedSignature `json:"signatures,omitempty"`
}

// ConversionPoolOptions 设置共享转换并行度及图像工作集预算
// Parallelism为0时使用GOMAXPROCS，MemoryLimit为0时不指定固定预算
// AvailableMemory返回可用于新增任务的字节数，nil表示不探测，回调须支持并发调用
// 内存预算用于调度，不限制解析器及运行时的实际分配
type ConversionPoolOptions struct {
	Parallelism     int
	MemoryLimit     int64
	AvailableMemory func() int64
}

// ConversionPool 协调独立转换和图像任务，配置在创建后不变，可跨会话复用
type ConversionPool struct {
	options ConversionPoolOptions
	mu      sync.Mutex
	changed chan struct{}
	active  int
	images  int
	memory  int64
}

// convertPageTask 保存单页并发渲染结果与可选预压缩输出
type convertPageTask struct {
	pos     int
	index   int
	buf     bytes.Buffer
	compBuf bytes.Buffer
	rawSize uint64
	crc     uint32
	err     error
}

// convertReader 将取消上下文传递到随机读取
type convertReader struct {
	ctx   context.Context
	input io.ReaderAt
}

// convertWriter 将取消上下文传递到写入并统计实际字节数
type convertWriter struct {
	ctx    context.Context
	writer io.Writer
	count  *int64
}

// conversionPoolKey 标识单次转换使用的共享预算
type conversionPoolKey struct{}

// BatchConvertItem 描述批量转换中的单个输入与独立输出目标
// Output与Writer二选一；使用PageOutput时两者均可为nil，同时提供时返回错误
// Options为非nil时覆盖BatchConvertOptions.Base中的对应项，未设置字段沿用批次共享配置
type BatchConvertItem struct {
	Name    string
	Input   *Input
	Output  Output
	Writer  io.Writer
	Options *ConvertOptions
}

// BatchConvertOptions 配置批量文档转换的共享运行时、调度池、并发度、失败策略与完成回调
// Runtime与Pool优先于Base中的对应配置，未指定时自动在批次内创建并共享，确保缓存与多核调度统一受控
// Concurrency为0时按共享调度池并行度自动确定；并发模式下共享的自定义后端与Base回调须支持并发调用
// ContinueOnError为false时遇首个失败立即取消其余未完成任务
// OnItemDone按任务完成顺序在主Goroutine串行触发，返回错误时立即终止批次
type BatchConvertOptions struct {
	Base            ConvertOptions
	Runtime         *Runtime
	Pool            *ConversionPool
	FontDirs        []string
	FontFS          []fs.FS
	Concurrency     int
	ContinueOnError bool
	OnItemDone      func(BatchConvertResult) error
}

// BatchConvertResult 记录批量转换中单个任务的索引、名称、转换报告与错误
type BatchConvertResult struct {
	Index  int
	Name   string
	Report ConvertReport
	Err    error
}

// MergeOptions 配置多输入文档合并的导入策略与输出配置
type MergeOptions struct {
	Import ExternalImportOptions
	Write  WriteOptions
}

// SplitOptions 配置文档按页拆分的读取选项、加密策略、分组规则与输出配置
// Groups使用零基页码分组，PageRanges使用一基页码表达式分组，两者互斥；同时为空时默认逐页拆分
// KeepPassword为true且未指定Write.OutputPassword时沿用源口令加密，AllowDecrypted为true时显式允许脱密输出，两者互斥
// PasswordUTF8控制PDF口令的UTF-8标准编码
type SplitOptions struct {
	Credentials    *Credentials
	PasswordUTF8   bool
	KeepPassword   bool
	AllowDecrypted bool
	Runtime        *Runtime
	Compatibility  CompatibilityOptions
	ReaderOptions  []ReaderOption
	Groups         [][]int
	PageRanges     []string
	Write          WriteOptions
}

// Convert 将OFD、PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)转换为指定格式，不关闭调用方的输入和输出
// 原始模式完整OFD另存保持源字节；选页和跨格式输出重新生成文档，压缩仅作用于输出副本
// 输入按需随机读取，输出分块写出；解析对象及后端可能缓存资源，不保证恒定内存
// 出错时报告保留已有诊断，调用方应丢弃未完成输出；只有返回nil才表示转换成功
// 入参: ctx 取消上下文, input 输入源, writer 输出流, options 转换选项
// 返回: ConvertReport 转换报告, error 错误信息
func Convert(ctx context.Context, input *Input, writer io.Writer, options ConvertOptions) (report ConvertReport, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if input != nil {
		if err = sameOutputFile(input.info, writer); err != nil {
			return report, err
		}
	}
	var parsedReaderOpts readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsedReaderOpts)
		}
	}
	defer func() {
		for i := range parsedReaderOpts.credentials {
			clear(parsedReaderOpts.credentials[i].Password)
		}
	}()
	effectiveRuntime := options.Runtime
	if effectiveRuntime == nil {
		effectiveRuntime = parsedReaderOpts.runtime
	}
	if effectiveRuntime != nil {
		if options.Pool == nil {
			options.Pool = effectiveRuntime.pool
		}
		if options.Runtime != nil {
			options.ReaderOptions = append(slices.Clone(options.ReaderOptions), WithRuntime(options.Runtime))
		}
	}
	if options.Pool != nil {
		if err = options.Pool.acquire(ctx, false, 0); err != nil {
			return report, err
		}
		defer options.Pool.release(false, 0)
		ctx = context.WithValue(ctx, conversionPoolKey{}, options.Pool)
	}
	if err = options.Compression.Validate(); err != nil {
		return report, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return report, fmt.Errorf("invalid fallback raster DPI")
	}
	if err = options.Compatibility.Validate(); err != nil {
		return report, err
	}
	if err = parsedReaderOpts.compatibility.Validate(); err != nil {
		return report, err
	}
	effectiveCompat := parsedReaderOpts.compatibility
	if options.Compatibility != (CompatibilityOptions{}) {
		effectiveCompat = options.Compatibility
		options.ReaderOptions = append(slices.Clone(options.ReaderOptions), WithCompatibility(options.Compatibility))
	}
	if effectiveCompat != (CompatibilityOptions{}) {
		options.RendererOptions = append([]RendererOption{WithRenderCompatibility(effectiveCompat)}, options.RendererOptions...)
	}
	if options.DocumentIndex == 0 && parsedReaderOpts.hasDocumentIndex {
		options.DocumentIndex = parsedReaderOpts.documentIndex
	}
	if options.VersionID == "" && !options.PrimaryVersion && parsedReaderOpts.versionID != nil {
		if *parsedReaderOpts.versionID == "" {
			options.PrimaryVersion = true
		} else {
			options.VersionID = *parsedReaderOpts.versionID
		}
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	format := normalizeOutputFormatAlias(options.OutputFormat)
	for _, candidate := range OutputFormats() {
		if candidate.Value == format {
			report.OutputFormat = candidate
			break
		}
	}
	if report.OutputFormat.Value == "" {
		return report, fmt.Errorf("unsupported output format %s", options.OutputFormat)
	}
	rendererOutPwd := extractRendererOutputPassword(options.RendererOptions)
	defer clear(rendererOutPwd)
	explicitOutPwd := options.OutputPassword
	if len(explicitOutPwd) == 0 && len(rendererOutPwd) > 0 {
		explicitOutPwd = rendererOutPwd
	}
	if len(explicitOutPwd) > 0 && !formatSupportsPasswordEncryption(format) {
		return report, fmt.Errorf("output format %s does not support encryption: %w", format, ErrEncryptionPolicyRequired)
	}
	isXPSOutput := format == FormatXPS || format == FormatOXPS
	if options.FontMode > FontExternal || options.FontMode != FontKeep && format != FormatOFD {
		return report, fmt.Errorf("font processing requires OFD output with a valid mode")
	}
	if options.PageOutput != nil && !report.OutputFormat.Paged && format != FormatHTML {
		return report, fmt.Errorf("page output requires a paged format")
	}
	if options.DocumentIndex < 0 {
		return report, fmt.Errorf("document index %d out of range", options.DocumentIndex)
	}
	if options.PrimaryVersion && options.VersionID != "" {
		return report, fmt.Errorf("conflicting version selections")
	}
	if options.Pages != nil && len(options.Pages) == 0 {
		return report, fmt.Errorf("no pages selected")
	}
	if options.Pages != nil && strings.TrimSpace(options.PageRange) != "" {
		return report, fmt.Errorf("conflicting page selections")
	}
	progress := func(stage string, completed, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if options.OnProgress != nil {
			if err := options.OnProgress(ConvertProgress{Stage: stage, Completed: completed, Total: total}); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	writeProgress := func(stage string, completed, total int) error {
		if stage == "write" {
			return progress(stage, completed, total)
		}
		return progress("write."+stage, completed, total)
	}
	if err = progress("open", 0, 0); err != nil {
		return report, err
	}
	if input == nil || input.Size() <= 0 {
		return report, fmt.Errorf("empty document input")
	}
	size := input.Size()
	operationInput := &Input{reader: convertReader{ctx: ctx, input: input}, size: size, path: input.path}
	report.InputFormat = strings.ToLower(strings.TrimSpace(options.InputFormat))
	encryptedOOX := false
	var zipHint *fastZipOpenHint
	if report.InputFormat == "" {
		report.InputFormat, zipHint, err = detectFormatWithHintContext(ctx, operationInput, effectiveCompat)
		if errors.Is(err, ErrOOXPassword) {
			encryptedOOX = true
			err = nil
		}
		if err != nil {
			return report, err
		}
	}
	var reader *Reader
	var editor *Editor
	var count int
	if report.InputFormat == "openxps" {
		report.InputFormat = FormatOXPS
	}
	isXPSInput := report.InputFormat == FormatXPS || report.InputFormat == FormatOXPS
	isOOXInput := report.InputFormat == FormatDOCX || report.InputFormat == FormatXLSX || report.InputFormat == FormatPPTX || encryptedOOX
	if report.InputFormat != FormatPDF && report.InputFormat != FormatOFD && !isXPSInput && !isOOXInput {
		return report, fmt.Errorf("unsupported input format")
	}
	if report.InputFormat == FormatPDF && (options.DocumentIndex != 0 || options.VersionID != "" || options.PrimaryVersion) {
		return report, fmt.Errorf("PDF input does not support document index or version selection")
	}
	if isXPSInput && (options.VersionID != "" || options.PrimaryVersion) {
		return report, fmt.Errorf("XPS input does not support version selection")
	}
	if isOOXInput && (options.DocumentIndex != 0 || options.VersionID != "" || options.PrimaryVersion) {
		return report, fmt.Errorf("Office input does not support document index or version selection")
	}
	var password []byte
	var decrypter crypto.Decrypter
	if options.Credentials != nil {
		if options.Credentials.Password != nil {
			password = options.Credentials.Password
		}
		if options.Credentials.Decrypter != nil {
			decrypter = options.Credentials.Decrypter
		}
	}
	if len(password) == 0 || decrypter == nil {
		for _, cred := range parsedReaderOpts.credentials {
			if len(password) == 0 && len(cred.Password) > 0 {
				password = cred.Password
			} else if password == nil && cred.Password != nil {
				password = cred.Password
			}
			if decrypter == nil && cred.Decrypter != nil {
				decrypter = cred.Decrypter
			}
		}
	}
	sameOFD := report.InputFormat == FormatOFD && format == FormatOFD
	var ooxEncInfo *ooxgo.EncryptionInfo
	if isOOXInput {
		var detErr error
		ooxEncInfo, detErr = ooxgo.DetectEncryptionContext(ctx, operationInput, size)
		if detErr != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, wrapOOXOpenError(detErr, len(password) > 0 || decrypter != nil)
		}
		encryptedOOX = ooxEncInfo != nil
	}
	var outPassword []byte
	if len(explicitOutPwd) > 0 {
		outPassword = slices.Clone(explicitOutPwd)
	} else if options.KeepPassword && isOOXInput && encryptedOOX {
		if !formatSupportsPasswordEncryption(format) {
			return report, fmt.Errorf("cannot keep encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
		}
		if !ooxEncInfo.PasswordProtected {
			return report, fmt.Errorf("cannot preserve certificate encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
		}
		if len(password) == 0 {
			return report, fmt.Errorf("cannot keep password encryption without a password when converting to %s: %w", format, ErrEncryptionPolicyRequired)
		}
		if ooxEncInfo.CertificateProtected {
			unlocked, checkErr := ooxPasswordUnlocked(ctx, operationInput, size, ooxEncInfo, password, effectiveRuntime)
			if checkErr != nil {
				return report, checkErr
			}
			if !unlocked {
				return report, fmt.Errorf("cannot preserve certificate encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
			}
		}
		outPassword = slices.Clone(password)
	}
	defer func() { clear(outPassword) }()
	extractDoc := (report.InputFormat == FormatOFD || isXPSInput) && (options.ExtractDocument || options.DocumentIndex > 0 || options.VersionID != "" || options.PrimaryVersion)
	skipUnchanged := options.SkipUnchanged && report.InputFormat != FormatPDF && !extractDoc && options.FontMode == FontKeep && options.Compression.Mode == CompressionUnchanged && !encryptedOOX && report.InputFormat == format && len(outPassword) == 0 && (!options.KeepPassword || sameOFD || isXPSInput || isOOXInput) && options.Pages == nil && strings.TrimSpace(options.PageRange) == "" && !(isOOXInput && (options.SkipHiddenSlides || ooxImportTransformsSameFormat(report.InputFormat, options.OOXImport) || len(options.OOXImport.SheetFilter) > 0 || ooxExportOptionsActive(options.OOXExport)))
	maySkipPDF := report.InputFormat == FormatPDF && format == FormatPDF && options.SkipUnchanged && options.Compression.Mode == CompressionUnchanged && len(outPassword) == 0 && options.Pages == nil && strings.TrimSpace(options.PageRange) == ""
	if !skipUnchanged && !maySkipPDF && writer == nil && options.PageOutput == nil {
		return report, fmt.Errorf("missing output writer")
	}
	if isOOXInput && skipUnchanged {
		cfg, cfgErr := ooxDirectResolveRenderConfig(effectiveRuntime, options)
		if cfgErr != nil {
			return report, cfgErr
		}
		defer cfg.release()
		warnings := newOOXWarningCollector()
		fontCache, fontOpts, hasCustomFonts, closeFontCache := ooxResolveFontCache(effectiveRuntime, cfg.renderer)
		if closeFontCache != nil {
			defer closeFontCache()
		}
		ooxOpenOpts := ooxBuildOpenOptions(effectiveRuntime, operationInput, password, decrypter, options.Strict, false, false, options.OOXImport, fontCache, fontOpts, hasCustomFonts, warnings)
		ooxOpenOpts = append(ooxOpenOpts, ooxOpenTuningOptions(ctx, effectiveRuntime, true)...)
		ooxDoc, openErr := ooxgo.OpenContext(ctx, operationInput, size, ooxOpenOpts...)
		if openErr != nil {
			return report, wrapOOXOpenError(openErr, len(password) > 0 || decrypter != nil)
		}
		actual := ooxFormatString(ooxDoc.Format())
		if actual != "" {
			report.InputFormat = actual
		}
		if !encryptedOOX && actual != "" && actual == format {
			pageCount, pageErr := ooxDoc.PageCount(ctx)
			if pageErr != nil {
				_ = ooxDoc.Close()
				return report, pageErr
			}
			ooxDirectFinalizeReport(ctx, &report, ooxDoc, warnings, options.OOXImport)
			_ = ooxDoc.Close()
			report.Pages = pageCount
			report.Unchanged = true
			return report, nil
		}
		_ = ooxDoc.Close()
		if closeFontCache != nil {
			closeFontCache()
			closeFontCache = nil
		}
		if writer == nil && options.PageOutput == nil {
			return report, fmt.Errorf("missing output writer")
		}
	}
	if isOOXInput && (options.Backends == nil || rendererUsesDefaultBackends(*options.Backends)) {
		handled, ooxReport, ooxErr := convertOOXDirect(ctx, operationInput, size, writer, format, options, effectiveRuntime, password, decrypter, outPassword, encryptedOOX, report, progress)
		if handled {
			return ooxReport, ooxErr
		}
	}
	if report.InputFormat == FormatPDF && format == FormatPDF {
		handled, pdfReport, pdfErr := convertPDFNative(ctx, operationInput, size, writer, options, effectiveRuntime, password, outPassword, report, writeProgress)
		if handled {
			return pdfReport, pdfErr
		}
	}
	if report.InputFormat == FormatPDF && (format == FormatDOCX || format == FormatXLSX || format == FormatPPTX) && (options.Backends == nil || ooxBackendsAreDefault(*options.Backends)) {
		if len(outPassword) == 0 && options.KeepPassword {
			keptPwd, encErr := resolvePDFKeepPassword(operationInput, size, format, effectiveRuntime, password, options.PasswordUTF8)
			if encErr != nil {
				return report, encErr
			}
			outPassword = keptPwd
		}
		return convertPDFDirectToOOX(ctx, operationInput, size, writer, format, options, password, outPassword, report, progress)
	}
	if isXPSInput && isXPSOutput {
		return convertXPSNative(ctx, operationInput, size, writer, format, options, effectiveRuntime, report, progress)
	}
	importedPages := 0
	pushedPages := false
	switch {
	case report.InputFormat == FormatOFD:
		readerOpts := make([]ReaderOption, 0, len(options.ReaderOptions)+4)
		if options.Credentials != nil {
			readerOpts = append(readerOpts, WithCredentials(*options.Credentials))
		}
		readerOpts = append(readerOpts, options.ReaderOptions...)
		if options.DocumentIndex != 0 {
			readerOpts = append(readerOpts, WithDocumentIndex(options.DocumentIndex))
		}
		if options.VersionID != "" {
			readerOpts = append(readerOpts, WithVersion(options.VersionID))
		} else if options.PrimaryVersion {
			readerOpts = append(readerOpts, WithVersion(""))
		}
		reader, err = newReaderWithZipHintContext(ctx, operationInput, zipHint, readerOpts...)
		if err != nil {
			return report, err
		}
		defer reader.Close()
		encInfo := reader.Encryption()
		if len(outPassword) == 0 && options.KeepPassword && !sameOFD && encInfo.Encrypted {
			if !formatSupportsPasswordEncryption(format) {
				return report, fmt.Errorf("cannot keep encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
			}
			if !ofdPasswordEncrypted(encInfo) {
				return report, fmt.Errorf("cannot preserve certificate encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
			}
			if reader.encryption != nil && reader.encryption.options != nil && len(reader.encryption.options.Password) > 0 {
				outPassword = slices.Clone(reader.encryption.options.Password)
			} else if len(password) > 0 {
				if decrypter != nil {
					unlocked, checkErr := ofdPasswordUnlocked(ctx, operationInput, password, options.Compatibility, effectiveRuntime)
					if checkErr != nil {
						return report, checkErr
					}
					if !unlocked {
						return report, fmt.Errorf("cannot preserve certificate encryption when converting to %s: %w", format, ErrEncryptionPolicyRequired)
					}
				}
				outPassword = slices.Clone(password)
			} else {
				return report, fmt.Errorf("cannot keep password encryption without a password when converting to %s: %w", format, ErrEncryptionPolicyRequired)
			}
		}
		ofdPassthrough := format == FormatOFD && !extractDoc && options.Pages == nil && strings.TrimSpace(options.PageRange) == "" && options.FontMode == FontKeep && options.Compression.Mode == CompressionUnchanged && len(outPassword) == 0
		if ofdPassthrough {
			count, err = reader.DocumentPageCountContext(ctx, reader.documentIndex)
		} else {
			var doc *Document
			doc, err = reader.docStructureContext(ctx)
			if err == nil {
				count = len(doc.Pages.Page)
			}
		}
		if err != nil {
			return report, err
		}
	case report.InputFormat == FormatPDF || isXPSInput || isOOXInput:
		importOpts := ImportOptions{
			Runtime:           effectiveRuntime,
			InputFormat:       report.InputFormat,
			DocumentIndex:     options.DocumentIndex,
			ExtractDocument:   options.ExtractDocument || options.DocumentIndex > 0,
			Password:          password,
			PasswordUTF8:      options.PasswordUTF8,
			Credentials:       options.Credentials,
			RendererOptions:   slices.Clone(options.RendererOptions),
			OnProgress:        progress,
			Strict:            options.Strict,
			SkipHiddenSlides:  options.SkipHiddenSlides,
			FallbackRasterDPI: options.FallbackRasterDPI,
			Compression:       options.Compression,
			OOXImport:         cloneOOXImportOptions(options.OOXImport),
			ResolveFile:       options.ResolveFile,
			ResolveReference:  options.ResolveReference,
		}
		if importOpts.Credentials == nil && decrypter != nil {
			importOpts.Credentials = &Credentials{Password: password, Decrypter: decrypter}
		}
		if format == FormatTXT {
			importOpts.Compression = CompressionOptions{}
		}
		if options.Backends != nil {
			importOpts.RendererOptions = append(importOpts.RendererOptions, WithRenderBackends(*options.Backends))
		}
		var importReport ImportReport
		if report.InputFormat == FormatPDF {
			if len(outPassword) == 0 && options.KeepPassword {
				keptPwd, encErr := resolvePDFKeepPassword(operationInput, size, format, effectiveRuntime, password, options.PasswordUTF8)
				if encErr != nil {
					return report, encErr
				}
				outPassword = keptPwd
			}
			editor, importReport, pushedPages, err = importPDFForConvert(ctx, operationInput, importOpts, options.Pages, options.PageRange)
		} else if isOOXInput {
			editor, importReport, pushedPages, err = importOOXForConvert(ctx, operationInput, importOpts, options.Pages, options.PageRange)
			if importReport.InputFormat != "" {
				report.InputFormat = importReport.InputFormat
			}
		} else {
			editor, importReport, pushedPages, err = importXPSForConvert(ctx, operationInput, importOpts, options.Pages, options.PageRange)
		}
		report.Warnings = importReport.Warnings
		if len(importReport.Signatures) > 0 {
			report.Signatures = slices.Clone(importReport.Signatures)
		}
		importedPages = importReport.Pages
		if err != nil {
			return report, err
		}
		defer editor.Close()
		if !pushedPages && isXPSInput && !importOpts.ExtractDocument && editor.DocumentCount() > 1 && format != FormatOFD {
			if err = mergeEditorDocumentsToFirst(ctx, editor); err != nil {
				return report, err
			}
		}
		count = editor.PageCount()
	}
	var indices []int
	if pushedPages {
		indices = make([]int, count)
		for i := range count {
			indices[i] = i
		}
	} else {
		indices, err = resolveConvertPageIndices(count, options.Pages, options.PageRange)
		if err != nil {
			return report, err
		}
		if strings.TrimSpace(options.PageRange) != "" {
			options.Pages = indices
		}
	}
	report.Pages = len(indices)
	if report.InputFormat == FormatOFD && format == FormatOFD && !extractDoc && options.Pages == nil && reader.DocumentCount() > 1 {
		totalPages := 0
		for docIdx := range reader.DocumentCount() {
			if docIdx == reader.documentIndex {
				totalPages += count
				continue
			}
			docPages, pErr := reader.DocumentPageCountContext(ctx, docIdx)
			if pErr != nil {
				return report, pErr
			}
			totalPages += docPages
		}
		report.Pages = totalPages
	}
	if isXPSInput && format == FormatOFD && !extractDoc && options.Pages == nil && editor.DocumentCount() > 1 && importedPages > report.Pages {
		report.Pages = importedPages
	}
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	if format == FormatOFD {
		if !extractDoc && options.Pages == nil && editor == nil && options.FontMode == FontKeep && options.Compression.Mode == CompressionUnchanged && len(outPassword) == 0 {
			if options.SkipUnchanged {
				report.Unchanged = true
				return report, nil
			}
			if err = progress("write", 0, 0); err != nil {
				return report, err
			}
			_, err = io.Copy(countingWriter, io.NewSectionReader(operationInput, 0, size))
			report.Unchanged = err == nil
			return report, err
		}
		if editor == nil {
			if extractDoc || options.Pages != nil {
				extracted, extractErr := extractConvertDocument(ctx, reader, options)
				if extractErr != nil {
					return report, extractErr
				}
				defer extracted.Close()
				editor, err = extracted.EditorContext(ctx)
			} else {
				editor, err = reader.EditorContext(ctx)
			}
			if err != nil {
				return report, err
			}
			defer editor.Close()
		}
		editor.OnWriteProgress = writeProgress
		if options.FontMode != FontKeep {
			if err = progress("fonts", 0, 0); err != nil {
				return report, err
			}
			fontRuntime := options.Runtime
			if fontRuntime == nil {
				fontRuntime = editor.runtime
			}
			configuration := NewRenderer(&Reader{runtime: fontRuntime}, options.RendererOptions...)
			defer configuration.Close()
			if options.Backends != nil {
				WithRenderBackends(*options.Backends)(configuration)
			}
			editor.SetRenderBackends(configuration.Backends())
			editor.SetFontDirs(configuration.fontDirs...)
			editor.SetFontFS(configuration.fontFS...)
			report.FontChanges, err = editor.ProcessFontsWithOptions(ctx, FontProcessOptions{Mode: options.FontMode, OnProgress: func(stage string, completed, total int) error {
				if stage == "fonts" {
					return progress(stage, completed, total)
				}
				return progress("fonts."+stage, completed, total)
			}})
			if err != nil {
				return report, err
			}
			if !extractDoc && report.InputFormat == FormatOFD && options.Pages == nil && options.Compression.Mode == CompressionUnchanged && len(outPassword) == 0 && !slices.ContainsFunc(report.FontChanges, func(change FontChange) bool { return change.Changed }) {
				if options.SkipUnchanged {
					report.Unchanged = true
					return report, nil
				}
				if err = progress("write", 0, 0); err != nil {
					return report, err
				}
				_, err = io.Copy(countingWriter, io.NewSectionReader(operationInput, 0, size))
				report.Unchanged = err == nil
				return report, err
			}
		}
		if len(outPassword) > 0 {
			if err = editor.SetEncryption(&EncryptionOptions{Password: outPassword}); err != nil {
				return report, err
			}
		}
		if options.Pages == nil || pushedPages {
			if report.InputFormat == FormatPDF && options.FontMode == FontKeep {
				_, err = editor.writeConvertedPDF(ctx, countingWriter, options.Compression)
			} else {
				_, err = editor.WriteToWithOptions(ctx, countingWriter, WriteOptions{Compression: options.Compression})
			}
		} else {
			_, err = editor.WritePagesTo(ctx, countingWriter, indices, WriteOptions{Compression: options.Compression})
		}
		return report, err
	}
	bufferedOut, flushOut, releaseOut := acquireConvertOutput(writer, countingWriter)
	defer releaseOut()
	if reader == nil {
		if err = progress("prepare", 0, count); err != nil {
			return report, err
		}
		reader, err = editor.readerContext(ctx, progress)
		if err != nil {
			return report, err
		}
		defer reader.Close()
	}
	if (format == FormatXPS || format == FormatOXPS) && report.InputFormat == FormatOFD && !options.ExtractDocument && options.VersionID == "" && options.DocumentIndex == 0 && options.Pages == nil && strings.TrimSpace(options.PageRange) == "" && reader.DocumentCount() > 1 {
		report.Pages, err = renderMultiDocOFDToXPS(ctx, reader, format, bufferedOut, options, progress)
		if err == nil && flushOut != nil {
			err = flushOut()
		}
		return report, err
	}
	renderer := NewRenderer(reader, options.RendererOptions...)
	defer renderer.Close()
	if err = renderer.compatibility.Validate(); err != nil {
		return report, err
	}
	renderer.SetCompression(options.Compression)
	if options.OOXExport != (OOXExportOptions{}) {
		renderer.SetOOXExport(options.OOXExport)
	}
	if htmlOptionsActive(options.HTML) {
		renderer.SetHTML(options.HTML)
	}
	if len(outPassword) > 0 {
		renderer.SetOutputPassword(outPassword)
		defer renderer.SetOutputPassword(nil)
	}
	if options.Backends != nil {
		WithRenderBackends(*options.Backends)(renderer)
	}
	renderer.OnExportProgress = func(completed, total int) error {
		return progress("export", completed, total)
	}
	switch format {
	case FormatPDF:
		err = renderer.RenderToMultiPagePDFContext(ctx, bufferedOut, indices...)
	case FormatTXT:
		err = renderer.RenderToMultiPageTextContext(ctx, bufferedOut, indices...)
	case FormatXPS:
		err = renderer.RenderToMultiPageXPSContext(ctx, bufferedOut, indices...)
	case FormatOXPS:
		err = renderer.RenderToMultiPageOpenXPSContext(ctx, bufferedOut, indices...)
	case FormatDOCX:
		err = renderer.RenderToMultiPageDOCXContext(ctx, bufferedOut, indices...)
	case FormatXLSX:
		err = renderer.RenderToMultiPageXLSXContext(ctx, bufferedOut, indices...)
	case FormatPPTX:
		err = renderer.RenderToMultiPagePPTXContext(ctx, bufferedOut, indices...)
	case FormatHTML:
		if options.PageOutput != nil {
			err = convertPagedOutput(ctx, renderer, indices, format, bufferedOut, &report, options.PageOutput, progress)
		} else {
			err = renderer.RenderToMultiPageHTMLContext(ctx, bufferedOut, indices...)
		}
	default:
		err = convertPagedOutput(ctx, renderer, indices, format, bufferedOut, &report, options.PageOutput, progress)
	}
	if err == nil && flushOut != nil {
		err = flushOut()
	}
	return report, err
}

// mergeEditorDocumentsToFirst 将多文档编辑器其余文档的全部页面与书签按序合并至首个文档
// 入参: ctx 取消上下文, editor 目标编辑器
// 返回: error 合并或取消错误
func mergeEditorDocumentsToFirst(ctx context.Context, editor *Editor) error {
	if editor.DocumentIndex() != 0 {
		if err := editor.SelectDocumentContext(ctx, 0); err != nil {
			return err
		}
	}
	srcReader, err := editor.Reader(ctx)
	if err != nil {
		return err
	}
	defer srcReader.Close()
	for docIdx := 1; docIdx < srcReader.DocumentCount(); docIdx++ {
		docReader, dErr := srcReader.DocumentContext(ctx, docIdx)
		if dErr != nil {
			return dErr
		}
		pageCount, cErr := docReader.PageCount()
		if cErr != nil {
			_ = docReader.Close()
			return cErr
		}
		if pageCount > 0 {
			indices := make([]int, pageCount)
			for i := range pageCount {
				indices[i] = i
			}
			_, importErr := editor.ImportPagesContext(ctx, docReader, indices, editor.PageCount(), PageImportOptions{Outlines: true})
			_ = docReader.Close()
			if importErr != nil {
				return importErr
			}
		} else {
			_ = docReader.Close()
		}
	}
	return nil
}

// convertXPSNative 执行XPS与OpenXPS同家族的原生直通优化、选页提取、单文档提取或方言互转
// 入参: ctx 取消上下文, input 随机读取输入, size 输入长度, output 输出流, targetFormat 目标格式, options 转换选项, rt 生效运行时策略, report 报告模板, progress 进度回调
// 返回: ConvertReport 转换报告, error 转换错误
func convertXPSNative(ctx context.Context, input *Input, size int64, output io.Writer, targetFormat string, options ConvertOptions, rt *Runtime, report ConvertReport, progress func(string, int, int) error) (result ConvertReport, err error) {
	result = report
	writer := convertWriter{ctx: ctx, writer: output, count: &result.Bytes}
	readerOpts := xpsgo.DefaultReaderOptions()
	rt.applyXPSLimits(&readerOpts.Limits)
	pkgOpts := xpsgo.DefaultPackageOptions()
	pkgOpts.MaxImagePixels = xpsMaxImagePixels
	rt.applyXPSLimits(&pkgOpts.Limits)
	var warnMu sync.Mutex
	var warnList []Diagnostic
	warnSeen := make(map[Diagnostic]bool)
	addWarning := func(entry Diagnostic) {
		if entry.Message == "" {
			return
		}
		warnMu.Lock()
		if !warnSeen[entry] {
			warnSeen[entry] = true
			warnList = append(warnList, entry)
		}
		warnMu.Unlock()
	}
	var xpsWarning func(xpsgo.Diagnostic)
	if !options.Strict {
		xpsWarning = func(diag xpsgo.Diagnostic) {
			addWarning(Diagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
		readerOpts.Warning = xpsWarning
		pkgOpts.Warning = xpsWarning
	}
	defer func() {
		warnMu.Lock()
		if len(warnList) > 0 {
			result.Warnings = slices.Clone(warnList)
		}
		warnMu.Unlock()
	}()
	extractSingle := options.ExtractDocument || options.DocumentIndex > 0
	hasPageSelect := options.Pages != nil || strings.TrimSpace(options.PageRange) != ""
	dstFormat, err := codecxps.OutputFormat(targetFormat)
	if err != nil {
		return result, err
	}
	xpsReader, err := xpsgo.NewReader(ctx, input, size, &readerOpts)
	if err != nil {
		return result, err
	}
	defer xpsReader.Close()
	if actual := xpsFormatString(xpsReader.Format()); actual != "" {
		result.InputFormat = actual
	}
	if options.DocumentIndex >= xpsReader.DocumentCount() {
		return result, fmt.Errorf("XPS document index %d out of range", options.DocumentIndex)
	}
	if !extractSingle && !hasPageSelect && xpsReader.Format() == dstFormat && options.Compression.Mode == CompressionUnchanged {
		result.Pages = xpsReader.PageCount()
		if options.SkipUnchanged {
			result.Unchanged = true
			return result, nil
		}
		if err := progress("write", 0, 0); err != nil {
			return result, err
		}
		_, err = io.Copy(writer, io.NewSectionReader(input, 0, size))
		result.Unchanged = err == nil
		return result, err
	}
	if output == nil {
		return result, fmt.Errorf("missing output writer")
	}
	composeOpts := xpsgo.DefaultComposeOptions()
	composeOpts.Format = dstFormat
	composeOpts.MaxImagePixels = xpsMaxImagePixels
	rt.applyXPSLimits(&composeOpts.Limits)
	composeOpts.Metadata = xpsReader
	composeOpts.DiscardSignatures = true
	composeOpts.DiscardSignatureLocations = true
	composeOpts.PruneUnselectedOutlines = true
	composeOpts.StripDanglingNavigateUri = true
	composeOpts.DeduplicateResources = true
	composeOpts.Warning = xpsWarning
	docPageOffset := func() (xpsgo.Document, int, error) {
		doc, dErr := xpsReader.Document(options.DocumentIndex)
		if dErr != nil {
			return xpsgo.Document{}, 0, dErr
		}
		offset := 0
		for i := range options.DocumentIndex {
			prev, pErr := xpsReader.Document(i)
			if pErr != nil {
				return xpsgo.Document{}, 0, pErr
			}
			offset += len(prev.Pages)
		}
		return doc, offset, nil
	}
	var pkg *xpsgo.Package
	composed := false
	if hasPageSelect {
		pageCount := xpsReader.PageCount()
		pageOffset := 0
		if extractSingle {
			doc, offset, dErr := docPageOffset()
			if dErr != nil {
				return result, dErr
			}
			pageCount = len(doc.Pages)
			pageOffset = offset
		}
		indices, iErr := resolveConvertPageIndices(pageCount, options.Pages, options.PageRange)
		if iErr != nil {
			return result, iErr
		}
		sels := make([]xpsgo.PageSelection, len(indices))
		for i, idx := range indices {
			sels[i] = xpsgo.PageSelection{Reader: xpsReader, Page: pageOffset + idx}
		}
		pkg, err = xpsgo.Compose(ctx, [][]xpsgo.PageSelection{sels}, &composeOpts)
		composed = true
	} else if extractSingle {
		if xpsReader.Format() == dstFormat {
			pkg, err = xpsReader.ExtractDocument(ctx, options.DocumentIndex, &pkgOpts)
		} else {
			doc, pageOffset, dErr := docPageOffset()
			if dErr != nil {
				return result, dErr
			}
			sels := make([]xpsgo.PageSelection, len(doc.Pages))
			for i := range doc.Pages {
				sels[i] = xpsgo.PageSelection{Reader: xpsReader, Page: pageOffset + i}
			}
			pkg, err = xpsgo.Compose(ctx, [][]xpsgo.PageSelection{sels}, &composeOpts)
			composed = true
		}
	} else if xpsReader.Format() != dstFormat {
		pkg, err = xpsgo.ConvertFormat(ctx, xpsReader, dstFormat, &composeOpts)
		composed = true
	} else {
		pkg, err = xpsReader.Edit(ctx, &pkgOpts)
	}
	if err != nil {
		return result, err
	}
	result.Pages = pkg.PageCount()
	writeOpts := xpsgo.DefaultWriteOptions()
	writeOpts.Compression = xpsgo.CompressionDeflate
	handleRestricted := func(stepErr error, part string) error {
		if !options.Strict && errors.Is(stepErr, xpsgo.ErrRestricted) {
			diag := Diagnostic{Part: part, Message: stepErr.Error()}
			var partErr *xpsgo.PartError
			if errors.As(stepErr, &partErr) && partErr.Part != "" {
				diag.Part = partErr.Part
			}
			addWarning(diag)
			return nil
		}
		return stepErr
	}
	if options.Compression.Mode != CompressionUnchanged {
		opt := xpsgo.DefaultOptimizationOptions()
		if options.Compression.Mode == CompressionLossy {
			opt.Lossy = true
			opt.Quality = options.Compression.ImageQuality()
			opt.MaxDPI = float64(options.Compression.ImageDPI())
		}
		if !composed {
			if _, err = pkg.PruneResources(ctx, &opt); err != nil {
				if err = handleRestricted(err, ""); err != nil {
					return result, err
				}
			}
		}
		recompResults, recompErr := pkg.RecompressImages(ctx, &opt)
		if recompErr != nil {
			if err = handleRestricted(recompErr, ""); err != nil {
				return result, err
			}
		}
		for _, item := range recompResults {
			if item.Err != nil && errors.Is(item.Err, xpsgo.ErrRestricted) {
				if err = handleRestricted(item.Err, item.Part); err != nil {
					return result, err
				}
			}
		}
		if _, err = pkg.DeduplicateResources(ctx, &opt); err != nil {
			if err = handleRestricted(err, ""); err != nil {
				return result, err
			}
		}
		writeOpts.SubsetFonts = true
		writeOpts.CompactFontGIDs = true
		writeOpts.Compression = xpsgo.CompressionOptimize
	}
	if err := progress("write", 0, result.Pages); err != nil {
		return result, err
	}
	_, err = pkg.Write(ctx, writer, &writeOpts)
	if err != nil && !options.Strict && writeOpts.SubsetFonts && errors.Is(err, xpsgo.ErrRestricted) {
		_ = handleRestricted(err, "")
		writeOpts.SubsetFonts = false
		writeOpts.CompactFontGIDs = false
		_, err = pkg.Write(ctx, writer, &writeOpts)
	}
	if err == nil {
		err = progress("write", result.Pages, result.Pages)
	}
	return result, err
}

// isDefaultXPSBackend 判断XPS后端是否为内置默认实现
// 入参: backend XPS后端
// 返回: bool 是否为内置默认后端
func isDefaultXPSBackend(backend XPSBackend) bool {
	switch backend.(type) {
	case DefaultBackend, *DefaultBackend:
		return true
	default:
		return false
	}
}

// renderMultiDocOFDToXPS 将多文档OFD的所有DocBody按序写出为包含多个FixedDocument的XPS或OpenXPS
// 入参: ctx 取消上下文, reader 源OFD阅读器, format 目标格式, writer 输出流, options 转换选项, progress 进度回调
// 返回: int 总页数, error 导出错误
func renderMultiDocOFDToXPS(ctx context.Context, reader *Reader, format string, writer io.Writer, options ConvertOptions, progress func(string, int, int) error) (int, error) {
	if progress == nil {
		progress = func(string, int, int) error { return nil }
	}
	xpsFormat, err := codecxps.OutputFormat(format)
	if err != nil {
		return 0, err
	}
	docCount := reader.DocumentCount()
	totalPages := 0
	docReaders := make([]*Reader, 0, docCount)
	renderers := make([]*Renderer, 0, docCount)
	docPages := make([][]RenderDocumentPage, 0, docCount)
	defer func() {
		for _, r := range renderers {
			_ = r.Close()
		}
		for _, dr := range docReaders {
			_ = dr.Close()
		}
	}()
	for docIdx := range docCount {
		dr, dErr := reader.DocumentContext(ctx, docIdx)
		if dErr != nil {
			return 0, dErr
		}
		if options.PrimaryVersion {
			primaryReader, pErr := dr.DocumentVersionContext(ctx, "")
			_ = dr.Close()
			if pErr != nil {
				return 0, pErr
			}
			dr = primaryReader
		}
		docReaders = append(docReaders, dr)
		r := NewRenderer(dr, options.RendererOptions...)
		renderers = append(renderers, r)
		if err := r.compatibility.Validate(); err != nil {
			return 0, err
		}
		r.SetCompression(options.Compression)
		if options.Backends != nil {
			WithRenderBackends(*options.Backends)(r)
		}
		if r.backends.XPS == nil {
			return 0, fmt.Errorf("xps: %w", ErrBackendUnavailable)
		}
		pages, pErr := r.collectExportPages(ctx, nil)
		if pErr != nil {
			return 0, pErr
		}
		docPages = append(docPages, pages)
		totalPages += len(pages)
	}
	if err := progress("export", 0, totalPages); err != nil {
		return 0, err
	}
	if !isDefaultXPSBackend(renderers[0].backends.XPS) {
		return renderMultiDocCustomXPS(ctx, xpsFormat, format, renderers, docPages, totalPages, writer, options, progress)
	}
	swOpts := xpsStreamWriteOptions(options.Compression, false)
	if reader != nil {
		reader.runtime.applyXPSLimits(&swOpts.Limits)
	}
	sw, err := xpsgo.NewStreamWriter(ctx, writer, xpsFormat, &swOpts)
	if err != nil {
		return 0, err
	}
	session := newXPSStreamSession(ctx, sw, nil, options.Compression)
	defer session.close()
	donePages := 0
	for docIdx, r := range renderers {
		session.renderer = r
		err := session.writeDocumentPages(ctx, r, docPages[docIdx], func(completed, _ int) error {
			return progress("export", donePages+completed, totalPages)
		})
		if err != nil {
			return 0, err
		}
		donePages += len(docPages[docIdx])
	}
	if !renderers[0].printing {
		if err := session.writeMetadata(ctx, renderers[0]); err != nil {
			return 0, err
		}
	}
	return totalPages, sw.Close(ctx)
}

// renderMultiDocCustomXPS 使用自定义XPSBackend逐文档渲染并通过xpsgo.Compose合成为多文档XPS包
// 入参: ctx 取消上下文, xpsFormat 目标方言, format 格式标识, renderers 各文档渲染器, docPages 各文档页面列表, totalPages 总页数, writer 输出流, options 转换选项, progress 进度回调
// 返回: int 总页数, error 导出或合成错误
func renderMultiDocCustomXPS(ctx context.Context, xpsFormat xpsgo.Format, format string, renderers []*Renderer, docPages [][]RenderDocumentPage, totalPages int, writer io.Writer, options ConvertOptions, progress func(string, int, int) error) (int, error) {
	buffers := make([]*editorSnapshotBuffer, 0, len(renderers))
	readers := make([]*xpsgo.Reader, 0, len(renderers))
	defer func() {
		for _, xr := range readers {
			_ = xr.Close()
		}
		for _, buf := range buffers {
			_ = buf.Close()
		}
	}()
	docs := make([][]xpsgo.PageSelection, 0, len(renderers))
	donePages := 0
	lastReported := 0
	for docIdx, r := range renderers {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		buf := &editorSnapshotBuffer{spillLimit: r.runtime().snapshotSpillLimit(), encryptSpill: r.reader != nil && r.reader.encryption != nil}
		buffers = append(buffers, buf)
		err := r.renderXPSPagesContext(ctx, format, docPages[docIdx], buf, func(completed, _ int) error {
			if completed <= 0 {
				return nil
			}
			next := min(donePages+completed, totalPages)
			if next <= lastReported {
				return nil
			}
			lastReported = next
			return progress("export", next, totalPages)
		})
		if err != nil {
			return 0, err
		}
		xpsRdOpts := xpsgo.DefaultReaderOptions()
		r.runtime().applyXPSLimits(&xpsRdOpts.Limits)
		xr, err := xpsgo.NewReader(ctx, buf, buf.size, &xpsRdOpts)
		if err != nil {
			return 0, err
		}
		readers = append(readers, xr)
		if xr.PageCount() == 0 {
			return 0, fmt.Errorf("custom XPS backend produced no pages")
		}
		sels := make([]xpsgo.PageSelection, xr.PageCount())
		for i := range sels {
			sels[i] = xpsgo.PageSelection{Reader: xr, Page: i}
		}
		docs = append(docs, sels)
		donePages += len(docPages[docIdx])
	}
	composeOpts := xpsgo.DefaultComposeOptions()
	composeOpts.Format = xpsFormat
	composeOpts.MaxImagePixels = xpsMaxImagePixels
	if len(renderers) > 0 {
		renderers[0].runtime().applyXPSLimits(&composeOpts.Limits)
	}
	composeOpts.DeduplicateResources = options.Compression.Mode != CompressionUnchanged
	composeOpts.Metadata = readers[0]
	pkg, err := xpsgo.Compose(ctx, docs, &composeOpts)
	if err != nil {
		return 0, err
	}
	writeOpts := xpsgo.DefaultWriteOptions()
	if options.Compression.Mode != CompressionUnchanged {
		writeOpts.SubsetFonts = true
		writeOpts.CompactFontGIDs = true
		writeOpts.Compression = xpsgo.CompressionOptimize
	} else {
		writeOpts.Compression = xpsgo.CompressionDeflate
	}
	_, err = pkg.Write(ctx, writer, &writeOpts)
	if err != nil && !options.Strict && writeOpts.SubsetFonts && errors.Is(err, xpsgo.ErrRestricted) {
		writeOpts.SubsetFonts = false
		writeOpts.CompactFontGIDs = false
		_, err = pkg.Write(ctx, writer, &writeOpts)
	}
	return totalPages, err
}

// ConvertToOutput 通过输出事务将输入文档原子转换写出至目标，失败、取消或跳过无改动输出时自动回滚事务
// 入参: ctx 取消上下文, input 输入源, output 输出事务目标, options 转换选项
// 返回: ConvertReport 转换报告, error 转换或提交错误
func ConvertToOutput(ctx context.Context, input *Input, output Output, options ConvertOptions) (report ConvertReport, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if output != nil && options.PageOutput != nil {
		return report, fmt.Errorf("conflicting output and page output")
	}
	if options.PageOutput != nil {
		return Convert(ctx, input, io.Discard, options)
	}
	if output == nil {
		return report, ErrSaveTarget
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	tx, err := output.Begin(ctx)
	if err != nil {
		return report, err
	}
	done := false
	defer func() {
		if !done {
			abortErr := tx.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	report, err = Convert(ctx, input, tx, options)
	if err != nil {
		return report, err
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	if report.Unchanged && report.Bytes == 0 {
		err = tx.Abort()
		done = true
		return report, err
	}
	err = tx.Commit()
	done = true
	return report, err
}

// NewConversionPool 创建共享转换调度器，不启动后台任务
// 入参: options 并行及内存选项
// 返回: *ConversionPool 调度器, error 配置错误
func NewConversionPool(options ConversionPoolOptions) (*ConversionPool, error) {
	if options.Parallelism < 0 || options.MemoryLimit < 0 {
		return nil, fmt.Errorf("invalid conversion pool options")
	}
	if options.Parallelism == 0 {
		options.Parallelism = runtime.GOMAXPROCS(0)
	}
	return &ConversionPool{options: options, changed: make(chan struct{})}, nil
}

// OutputFormats 返回独立的输出格式列表，不依赖WebUI或具体渲染后端
// 返回: []OutputFormat 输出格式列表
func OutputFormats() []OutputFormat {
	return []OutputFormat{
		{Value: FormatOFD, Label: "OFD", Extension: FormatOFD, MIME: "application/ofd"},
		{Value: FormatPDF, Label: "PDF", Extension: FormatPDF, MIME: "application/pdf"},
		{Value: FormatSVG, Label: "SVG", Extension: FormatSVG, MIME: "image/svg+xml", Paged: true},
		{Value: FormatPNG, Label: "PNG", Extension: FormatPNG, MIME: "image/png", Paged: true, Raster: true},
		{Value: FormatJPG, Label: "JPG", Extension: FormatJPG, MIME: "image/jpeg", Paged: true, Raster: true},
		{Value: FormatTXT, Label: "TXT", Extension: FormatTXT, MIME: "text/plain"},
		{Value: FormatXPS, Label: "XPS", Extension: FormatXPS, MIME: "application/vnd.ms-xpsdocument"},
		{Value: FormatOXPS, Label: "OXPS", Extension: FormatOXPS, MIME: "application/oxps"},
		{Value: FormatDOCX, Label: "DOCX", Extension: FormatDOCX, MIME: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{Value: FormatXLSX, Label: "XLSX", Extension: FormatXLSX, MIME: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{Value: FormatPPTX, Label: "PPTX", Extension: FormatPPTX, MIME: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{Value: FormatHTML, Label: "HTML", Extension: FormatHTML, MIME: "text/html"},
	}
}

// DocumentFormats 返回支持直接另存的文档格式列表
// 返回: []OutputFormat 文档格式列表
func DocumentFormats() []OutputFormat {
	return []OutputFormat{
		{Value: FormatOFD, Label: "OFD", Extension: FormatOFD, MIME: "application/ofd"},
		{Value: FormatPDF, Label: "PDF", Extension: FormatPDF, MIME: "application/pdf"},
		{Value: FormatXPS, Label: "XPS", Extension: FormatXPS, MIME: "application/vnd.ms-xpsdocument"},
		{Value: FormatOXPS, Label: "OXPS", Extension: FormatOXPS, MIME: "application/oxps"},
		{Value: FormatDOCX, Label: "DOCX", Extension: FormatDOCX, MIME: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{Value: FormatXLSX, Label: "XLSX", Extension: FormatXLSX, MIME: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{Value: FormatPPTX, Label: "PPTX", Extension: FormatPPTX, MIME: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{Value: FormatHTML, Label: "HTML", Extension: FormatHTML, MIME: "text/html"},
	}
}

// outputFormatInfo 按格式标识查找标准输出格式描述
// 入参: value 格式标识
// 返回: OutputFormat 输出格式描述
func outputFormatInfo(value string) OutputFormat {
	for _, candidate := range OutputFormats() {
		if candidate.Value == value {
			return candidate
		}
	}
	return OutputFormat{Value: value}
}

// normalizeOutputFormatAlias 规范化输出格式别名并返回小写标识
// 入参: value 原始格式标识
// 返回: string 规范化后的格式标识
func normalizeOutputFormatAlias(value string) string {
	switch format := strings.ToLower(strings.TrimSpace(value)); format {
	case "jpeg":
		return FormatJPG
	case "openxps":
		return FormatOXPS
	case "htm":
		return FormatHTML
	default:
		return format
	}
}

// normalizeDocumentFormat 校验并规范化文档另存输出格式，空值默认OFD
// 入参: value 目标格式标识
// 返回: string 规范化格式标识, error 格式不受支持错误
func normalizeDocumentFormat(value string) (string, error) {
	format := normalizeOutputFormatAlias(value)
	switch format {
	case "", FormatOFD:
		return FormatOFD, nil
	case FormatPDF, FormatXPS, FormatOXPS, FormatDOCX, FormatXLSX, FormatPPTX, FormatHTML:
		return format, nil
	default:
		return "", fmt.Errorf("unsupported document format %q", value)
	}
}

// DetectFormat 按文件内容识别OFD、PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)，不关闭输入
// 遇到未提供口令的加密Office容器时返回ErrOOXPassword，提供口令后返回实际docx、xlsx或pptx格式
// 识别结果不代表文档完整有效，仍需通过对应阅读器解析
// 入参: input 输入源, options 可选阅读配置
// 返回: string 格式标识ofd、pdf、xps、oxps、docx、xlsx或pptx, error 读取错误、加密口令错误或不支持的格式
func DetectFormat(input *Input, options ...ReaderOption) (string, error) {
	return DetectFormatContext(context.Background(), input, options...)
}

// DetectFormatContext 按取消上下文与文件内容识别OFD、PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)，不关闭输入
// 遇到未提供口令的加密Office容器时返回ErrOOXPassword，提供口令后返回实际docx、xlsx或pptx格式
// 入参: ctx 取消上下文，nil使用后台上下文, input 输入源, options 可选阅读配置
// 返回: string 格式标识ofd、pdf、xps、oxps、docx、xlsx或pptx, error 读取、取消、加密口令或不支持的格式错误
func DetectFormatContext(ctx context.Context, input *Input, options ...ReaderOption) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var settings readerOptions
	for _, option := range options {
		if option != nil {
			option(&settings)
		}
	}
	defer func() {
		for i := range settings.credentials {
			clear(settings.credentials[i].Password)
		}
	}()
	if err := settings.compatibility.Validate(); err != nil {
		return "", err
	}
	format, err := detectFormatContext(ctx, input, settings.compatibility)
	if errors.Is(err, ErrOOXPassword) {
		var lastErr error
		for _, cred := range settings.credentials {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if len(cred.Password) == 0 && cred.Decrypter == nil {
				continue
			}
			var ooxOpts []ooxgo.ReaderOption
			if limits, ok := ooxContainerLimitsFromRuntime(settings.runtime); ok {
				ooxOpts = append(ooxOpts, ooxgo.WithContainerLimits(limits))
			}
			if len(cred.Password) > 0 {
				ooxOpts = append(ooxOpts, ooxgo.WithPassword(cred.Password))
			}
			if cred.Decrypter != nil {
				ooxOpts = append(ooxOpts, ooxgo.WithDecryptionKey(cred.Decrypter))
			}
			ooxReader, openErr := ooxgo.OpenContext(ctx, input, input.Size(), ooxOpts...)
			if openErr != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				lastErr = wrapOOXOpenError(openErr, true)
				continue
			}
			actual := ooxFormatString(ooxReader.Format())
			_ = ooxReader.Close()
			if actual != "" {
				return actual, nil
			}
			return "", fmt.Errorf("unsupported input format")
		}
		if lastErr != nil {
			return "", lastErr
		}
	}
	return format, err
}

// MergeInputs 将多个文档输入（OFD/PDF/XPS/OpenXPS/DOCX/XLSX/PPTX）按序合并为单个文档输出，不关闭输入与输出流
// 入参: ctx 取消上下文，nil使用后台上下文, inputs 待合并输入源列表, writer 目标输出流, options 合并与写出选项
// 返回: int64 写出字节数, error 合并、写出或取消错误
func MergeInputs(ctx context.Context, inputs []*Input, writer io.Writer, options MergeOptions) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(inputs) == 0 {
		return 0, fmt.Errorf("at least one input is required")
	}
	if writer == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	format, err := normalizeDocumentFormat(options.Write.Format)
	if err != nil {
		return 0, err
	}
	if len(options.Write.OutputPassword) > 0 && !formatSupportsPasswordEncryption(format) {
		return 0, fmt.Errorf("output format %s does not support encryption: %w", format, ErrEncryptionPolicyRequired)
	}
	for i, input := range inputs {
		if input == nil {
			return 0, fmt.Errorf("input %d is nil", i)
		}
		if err := sameOutputFile(input.info, writer); err != nil {
			return 0, err
		}
	}
	parsedImportOpts, _, err := validateExternalImportOptions(options.Import)
	if err != nil {
		return 0, err
	}
	defer func() {
		for i := range parsedImportOpts.credentials {
			clear(parsedImportOpts.credentials[i].Password)
		}
	}()
	effectiveRuntime := options.Import.Runtime
	if effectiveRuntime == nil {
		effectiveRuntime = parsedImportOpts.runtime
	}
	effectiveCompat := parsedImportOpts.compatibility
	if options.Import.Compatibility != (CompatibilityOptions{}) {
		effectiveCompat = options.Import.Compatibility
	}
	editor := NewEditor()
	defer editor.Close()
	if effectiveRuntime != nil {
		editor.SetRuntime(effectiveRuntime)
	}
	if effectiveCompat != (CompatibilityOptions{}) {
		editor.SetCompatibility(effectiveCompat)
	}
	if options.Import.Backends != nil {
		editor.SetRenderBackends(*options.Import.Backends)
	}
	importOpts := options.Import
	importOpts.Runtime = effectiveRuntime
	if effectiveCompat != (CompatibilityOptions{}) {
		importOpts.Compatibility = effectiveCompat
	}
	if len(options.Write.OutputPassword) > 0 || options.Write.AllowDecrypted {
		importOpts.PageOptions.AllowDecrypted = true
	}
	for i, input := range inputs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if _, err := editor.ImportPagesFromInput(ctx, input, nil, editor.PageCount(), importOpts); err != nil {
			return 0, fmt.Errorf("merge input %d: %w", i+1, err)
		}
	}
	return editor.WriteToWithOptions(ctx, writer, options.Write)
}

// SplitPages 将输入文档按指定页码分组或逐页拆分为多个独立文档并通过回调流式写出，不关闭输入
// 入参: ctx 取消上下文，nil使用后台上下文, input 源文档输入, options 拆分与输出配置, emit 分组写出回调
// 返回: int 拆分份数, error 拆分、写出或取消错误
func SplitPages(ctx context.Context, input *Input, options SplitOptions, emit func(index int, export func(io.Writer) error) error) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if input == nil {
		return 0, fmt.Errorf("missing input")
	}
	if emit == nil {
		return 0, fmt.Errorf("missing split output callback")
	}
	if len(options.Groups) > 0 && len(options.PageRanges) > 0 {
		return 0, fmt.Errorf("conflicting split groups and page ranges")
	}
	allowDecrypted := options.AllowDecrypted || options.Write.AllowDecrypted
	if options.KeepPassword && allowDecrypted {
		return 0, fmt.Errorf("conflicting keep password and allow decrypted options")
	}
	format, err := normalizeDocumentFormat(options.Write.Format)
	if err != nil {
		return 0, err
	}
	if len(options.Write.OutputPassword) > 0 && !formatSupportsPasswordEncryption(format) {
		return 0, fmt.Errorf("output format %s does not support encryption: %w", format, ErrEncryptionPolicyRequired)
	}
	if err := options.Compatibility.Validate(); err != nil {
		return 0, err
	}
	var parsedReaderOpts readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsedReaderOpts)
		}
	}
	defer func() {
		for i := range parsedReaderOpts.credentials {
			clear(parsedReaderOpts.credentials[i].Password)
		}
	}()
	if err := parsedReaderOpts.compatibility.Validate(); err != nil {
		return 0, err
	}
	effectiveRuntime := options.Runtime
	if effectiveRuntime == nil {
		effectiveRuntime = parsedReaderOpts.runtime
	}
	effectiveCompat := parsedReaderOpts.compatibility
	if options.Compatibility != (CompatibilityOptions{}) {
		effectiveCompat = options.Compatibility
	}
	var password []byte
	var decrypter crypto.Decrypter
	if options.Credentials != nil {
		if options.Credentials.Password != nil {
			password = options.Credentials.Password
		}
		if options.Credentials.Decrypter != nil {
			decrypter = options.Credentials.Decrypter
		}
	}
	if len(password) == 0 || decrypter == nil {
		for _, cred := range parsedReaderOpts.credentials {
			if len(password) == 0 && len(cred.Password) > 0 {
				password = cred.Password
			} else if password == nil && cred.Password != nil {
				password = cred.Password
			}
			if decrypter == nil && cred.Decrypter != nil {
				decrypter = cred.Decrypter
			}
		}
	}
	detectOpts := make([]ReaderOption, 0, len(options.ReaderOptions)+3)
	if options.Credentials != nil {
		detectOpts = append(detectOpts, WithCredentials(*options.Credentials))
	}
	detectOpts = append(detectOpts, options.ReaderOptions...)
	if effectiveCompat != (CompatibilityOptions{}) {
		detectOpts = append(detectOpts, WithCompatibility(effectiveCompat))
	}
	if effectiveRuntime != nil {
		detectOpts = append(detectOpts, WithRuntime(effectiveRuntime))
	}
	inFormat, err := DetectFormatContext(ctx, input, detectOpts...)
	if err != nil {
		return 0, err
	}
	writeOpts := options.Write
	writeOpts.AllowDecrypted = allowDecrypted
	var keptOutPwd []byte
	defer func() { clear(keptOutPwd) }()
	var editor *Editor
	if inFormat == FormatOFD {
		rd, rErr := NewReaderContext(ctx, input, detectOpts...)
		if rErr != nil {
			return 0, rErr
		}
		defer rd.Close()
		if len(writeOpts.OutputPassword) == 0 && !allowDecrypted && rd.encryption != nil {
			if format != FormatOFD && !formatSupportsPasswordEncryption(format) {
				return 0, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
			}
			if rd.encryption.options == nil {
				if !ofdPasswordEncrypted(rd.Encryption()) || len(password) == 0 {
					return 0, ErrEncryptionPolicyRequired
				}
				unlocked, checkErr := ofdPasswordUnlocked(ctx, input, password, effectiveCompat, effectiveRuntime)
				if checkErr != nil {
					return 0, checkErr
				}
				if !unlocked {
					return 0, ErrEncryptionPolicyRequired
				}
				keptOutPwd = slices.Clone(password)
				writeOpts.OutputPassword = keptOutPwd
			}
		}
		ed, eErr := rd.EditorContext(ctx)
		if eErr != nil {
			return 0, eErr
		}
		editor = ed
	} else {
		ed := NewEditor()
		if effectiveRuntime != nil {
			ed.SetRuntime(effectiveRuntime)
		}
		if effectiveCompat != (CompatibilityOptions{}) {
			ed.SetCompatibility(effectiveCompat)
		}
		extOpts := ExternalImportOptions{
			InputFormat:   inFormat,
			Credentials:   options.Credentials,
			PasswordUTF8:  options.PasswordUTF8,
			Runtime:       effectiveRuntime,
			Compatibility: effectiveCompat,
			ReaderOptions: options.ReaderOptions,
		}
		if len(writeOpts.OutputPassword) > 0 || allowDecrypted {
			extOpts.PageOptions.AllowDecrypted = true
		} else if inFormat == FormatPDF {
			pdfEnc, encErr := pdfInputEncrypted(input, input.Size(), effectiveRuntime, password, options.PasswordUTF8)
			if encErr != nil {
				_ = ed.Close()
				return 0, encErr
			}
			if pdfEnc {
				if !formatSupportsPasswordEncryption(format) {
					_ = ed.Close()
					return 0, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
				}
				if len(password) == 0 {
					_ = ed.Close()
					return 0, fmt.Errorf("cannot preserve owner-only PDF encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
				}
				keptOutPwd = slices.Clone(password)
				if setErr := ed.SetEncryption(&EncryptionOptions{Password: keptOutPwd, Runtime: effectiveRuntime}); setErr != nil {
					_ = ed.Close()
					return 0, setErr
				}
			}
		} else if inFormat == FormatDOCX || inFormat == FormatXLSX || inFormat == FormatPPTX {
			ooxEncInfo, detErr := ooxgo.DetectEncryptionContext(ctx, input, input.Size())
			if detErr != nil {
				_ = ed.Close()
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				return 0, wrapOOXOpenError(detErr, len(password) > 0 || decrypter != nil)
			}
			if ooxEncInfo != nil {
				if !formatSupportsPasswordEncryption(format) {
					_ = ed.Close()
					return 0, fmt.Errorf("cannot preserve encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
				}
				if !ooxEncInfo.PasswordProtected || len(password) == 0 {
					_ = ed.Close()
					return 0, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
				}
				if ooxEncInfo.CertificateProtected {
					unlocked, checkErr := ooxPasswordUnlocked(ctx, input, input.Size(), ooxEncInfo, password, effectiveRuntime)
					if checkErr != nil {
						_ = ed.Close()
						return 0, checkErr
					}
					if !unlocked {
						_ = ed.Close()
						return 0, fmt.Errorf("cannot preserve certificate encryption when splitting to %s: %w", format, ErrEncryptionPolicyRequired)
					}
				}
				keptOutPwd = slices.Clone(password)
				if setErr := ed.SetEncryption(&EncryptionOptions{Password: keptOutPwd, Runtime: effectiveRuntime}); setErr != nil {
					_ = ed.Close()
					return 0, setErr
				}
			}
		}
		if _, iErr := ed.ImportPagesFromInput(ctx, input, nil, 0, extOpts); iErr != nil {
			_ = ed.Close()
			return 0, iErr
		}
		editor = ed
	}
	defer editor.Close()
	totalPages := editor.PageCount()
	if totalPages == 0 {
		return 0, fmt.Errorf("no pages found")
	}
	var groups [][]int
	switch {
	case len(options.Groups) > 0:
		groups = make([][]int, len(options.Groups))
		for i, g := range options.Groups {
			if len(g) == 0 {
				return 0, fmt.Errorf("split group %d is empty", i)
			}
			if err := editor.validatePageIndexes(g); err != nil {
				return 0, fmt.Errorf("split group %d: %w", i, err)
			}
			groups[i] = slices.Clone(g)
		}
	case len(options.PageRanges) > 0:
		groups = make([][]int, len(options.PageRanges))
		for i, expr := range options.PageRanges {
			indices, pErr := ParsePageRange(expr, totalPages)
			if pErr != nil {
				return 0, fmt.Errorf("split range %d: %w", i, pErr)
			}
			groups[i] = indices
		}
	default:
		groups = make([][]int, totalPages)
		for i := range totalPages {
			groups[i] = []int{i}
		}
	}
	for i, group := range groups {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		indices := group
		if err := emit(i, func(w io.Writer) error {
			if w == nil {
				return fmt.Errorf("missing output writer")
			}
			if err := sameOutputFile(input.info, w); err != nil {
				return err
			}
			_, wErr := editor.WritePagesTo(ctx, w, indices, writeOpts)
			return wErr
		}); err != nil {
			return i, err
		}
	}
	return len(groups), ctx.Err()
}

// detectFormatContext 按取消上下文与兼容选项识别OFD、PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)
// 遇到未解密的MS-OFFCRYPTO加密Office容器时返回ErrOOXPassword与ErrCredentialsRequired
// 入参: ctx 取消上下文, input 输入源, compatibility 非标准兼容选项
// 返回: string 格式标识ofd、pdf、xps、oxps、docx、xlsx或pptx, error 读取、取消、加密口令或不支持的格式错误
func detectFormatContext(ctx context.Context, input *Input, compatibility CompatibilityOptions) (string, error) {
	format, _, err := detectFormatWithHintContext(ctx, input, compatibility)
	return format, err
}

// detectFormatWithHintContext 识别输入格式并在命中OFD时透传已解析ZIP目录提示以消除重复读取
// 入参: ctx 取消上下文, input 输入源, compatibility 非标准兼容选项
// 返回: string 格式标识, *fastZipOpenHint 可复用ZIP目录提示, error 读取、取消、加密口令或不支持的格式错误
func detectFormatWithHintContext(ctx context.Context, input *Input, compatibility CompatibilityOptions) (string, *fastZipOpenHint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if input == nil || input.Size() <= 0 {
		return "", nil, fmt.Errorf("empty document input")
	}
	size := input.Size()
	var header [1024]byte
	data := header[:min(size, int64(len(header)))]
	n, err := input.ReadAt(data, 0)
	if err != nil && err != io.EOF {
		return "", nil, err
	}
	if n != len(data) {
		return "", nil, io.ErrUnexpectedEOF
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return FormatPDF, nil, nil
	}
	probe, hint, err := probeZipFormatWithHintContext(ctx, input, size, compatibility.IgnorePathCase)
	if err == nil {
		if probe.hasOFD {
			return FormatOFD, hint, nil
		}
		if xpsFormat, xpsErr := xpsgo.DetectFormat(ctx, input, size); xpsErr == nil {
			if name := xpsFormatString(xpsFormat); name != "" {
				return name, nil, nil
			}
		} else if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		if ooxFormat, encrypted, ooxErr := ooxgo.DetectFormat(input, size); ooxErr == nil && !encrypted {
			if name := ooxFormatString(ooxFormat); name != "" && probe.hasOOXMainPart(name) {
				return name, nil, nil
			}
		} else if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
	} else {
		if !errors.Is(err, zip.ErrFormat) {
			return "", nil, err
		}
		if bytes.Contains(data, []byte("%PDF-")) {
			return FormatPDF, nil, nil
		}
		if len(data) >= len(ooxCFBMagic) && bytes.Equal(data[:len(ooxCFBMagic)], ooxCFBMagic[:]) {
			if encInfo, ooxErr := ooxgo.DetectEncryptionContext(ctx, input, size); ooxErr == nil && encInfo != nil {
				return "", nil, fmt.Errorf("%w: %w", ErrOOXPassword, ErrCredentialsRequired)
			} else if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
		}
	}
	return "", nil, fmt.Errorf("unsupported input format")
}

// convertPagedOutput 按页序执行逐页图像或矢量导出，多页时使用ConversionPool与Reader.Fork多核并发渲染
// 入参: ctx 取消上下文, renderer 渲染器, indices 导出页索引, format 输出格式, writer ZIP输出流, report 转换报告, pageOutput 逐页回调, progress 进度回调
// 返回: error 导出或取消错误
func convertPagedOutput(ctx context.Context, renderer *Renderer, indices []int, format string, writer io.Writer, report *ConvertReport, pageOutput func(int, func(io.Writer) error) error, progress func(string, int, int) error) error {
	if pageOutput == nil {
		report.OutputFormat = OutputFormat{Value: "zip", Label: "ZIP", Extension: "zip", MIME: "application/zip"}
		return renderer.RenderToZIPContext(ctx, writer, format, indices...)
	}
	totalWorkers := conversionWorkers(ctx)
	if len(indices) <= 1 || totalWorkers <= 1 || renderer.OnPageText != nil || !rendererUsesDefaultBackends(renderer.backends) {
		for i, index := range indices {
			if err := progress("export", i, len(indices)); err != nil {
				return err
			}
			page, readErr := renderer.reader.readPageContentByIndexReadOnly(ctx, index, format == FormatTXT)
			if readErr != nil {
				return readErr
			}
			if err := pageOutput(index, func(output io.Writer) error {
				return renderer.RenderToContext(ctx, page, convertWriter{ctx: ctx, writer: output, count: &report.Bytes}, format)
			}); err != nil {
				return fmt.Errorf("export page %d: %w", index+1, err)
			}
		}
		return progress("export", len(indices), len(indices))
	}
	if err := renderer.renderPagesParallel(ctx, indices, format, false, report.OutputFormat.Raster, totalWorkers, func(i, index int, data []byte) error {
		if err := progress("export", i, len(indices)); err != nil {
			return err
		}
		if err := pageOutput(index, func(output io.Writer) error {
			_, copyErr := io.Copy(convertWriter{ctx: ctx, writer: output, count: &report.Bytes}, bytes.NewReader(data))
			return copyErr
		}); err != nil {
			return fmt.Errorf("export page %d: %w", index+1, err)
		}
		return nil
	}); err != nil {
		return err
	}
	return progress("export", len(indices), len(indices))
}

// conversionWorkers 按当前文件数量分配内部计算任务
// 入参: ctx 转换上下文
// 返回: int 内部并行数
func conversionWorkers(ctx context.Context) int {
	p, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool)
	if p == nil {
		return runtime.GOMAXPROCS(0)
	}
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	return max(1, p.parallelism()/max(1, active))
}

// estimateRasterPageBytes 按页面物理区域与渲染DPI估算单页RGBA光栅缓冲字节数
// 入参: r 渲染器, page 页面内容
// 返回: int64 估算字节数
func estimateRasterPageBytes(r *Renderer, page *PageContent) int64 {
	if r == nil || page == nil {
		return 0
	}
	box, err := r.PageBox(page)
	if err != nil {
		return 0
	}
	w, h, err := (&RasterPage{Width: box.W, Height: box.H, DPI: r.dpi}).PixelSize()
	if err != nil {
		return 0
	}
	return int64(w) * int64(h) * 4
}

// extractConvertDocument 按转换选项抽取目标文档及指定版本为独立单文档阅读器
// 保留附件、书签、标引、元数据及封面，移除其余文档与版本列表
// 入参: ctx 取消上下文, reader 源包阅读器, options 转换选项
// 返回: *Reader 独立单文档阅读器, error 读取、提取或取消错误
func extractConvertDocument(ctx context.Context, reader *Reader, options ConvertOptions) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.VersionID != "" {
		return reader.ExtractVersionContext(ctx, options.VersionID)
	}
	entry, err := reader.DocumentRootContext(ctx)
	if err != nil {
		return nil, err
	}
	if reader.versionInfo != nil {
		return reader.ExtractVersionContext(ctx, reader.versionInfo.ID)
	}
	files, err := reader.versionFileDependencies(ctx, entry, nil, nil)
	if err != nil {
		return nil, err
	}
	ofdData, err := reader.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, err
	}
	ofdRoot, err := parseEditorXMLContext(ctx, ofdData)
	if err != nil {
		return nil, err
	}
	body := ofdRoot.childAt("DocBody", reader.documentIndex)
	if body == nil {
		return nil, fmt.Errorf("document entry not found: %d", reader.documentIndex)
	}
	if info := body.child("DocInfo"); info != nil {
		if cover := info.child("Cover"); cover != nil {
			coverPath := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", editorImportText(ofdData, cover)))
			if validPackagePath(coverPath) && reader.hasPackageFile(coverPath) {
				files[coverPath] = true
			}
		}
	}
	var overrideFiles map[string][]byte
	if sigNode := body.child("Signatures"); sigNode != nil {
		sigPath := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", editorImportText(ofdData, sigNode)))
		if validPackagePath(sigPath) && reader.hasPackageFile(sigPath) {
			if reader.currentVersioned() {
				filteredList, keptSigFiles, filterErr := filterPrimarySignatureFiles(ctx, reader, entry, sigPath)
				if filterErr != nil {
					return nil, filterErr
				}
				if len(keptSigFiles) != 0 {
					files[sigPath] = true
					maps.Copy(files, keptSigFiles)
					if filteredList != nil {
						overrideFiles = map[string][]byte{sigPath: filteredList}
					}
				}
			} else if sigDeps, sigErr := reader.versionFileDependencies(ctx, sigPath, nil, nil); sigErr == nil {
				maps.Copy(files, sigDeps)
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	root, err := reader.extractedVersionRoot(ctx, DocumentVersionInfo{DocRoot: entry}, files)
	if err != nil {
		return nil, err
	}
	next := &Reader{path: reader.path, sourceFile: reader.sourceFile, files: map[string][]byte{"OFD.xml": root}, encryption: reader.encryption, runtime: reader.runtime, compatibility: reader.compatibility}
	for name := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.EqualFold(name, "OFD.xml") {
			if data, ok := reader.files[name]; ok {
				next.files[name] = data
			}
		}
	}
	maps.Copy(next.files, overrideFiles)
	srcZip := reader.zip
	if srcZip == nil && reader.fastZip != nil {
		var err error
		srcZip, err = reader.fastZip.stdZipReader()
		if err != nil {
			return nil, err
		}
	}
	if srcZip != nil {
		var kept []*zip.File
		for _, file := range srcZip.File {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := cleanPackagePath(file.Name)
			if !strings.EqualFold(name, "OFD.xml") && files[name] && !file.FileInfo().IsDir() {
				kept = append(kept, file)
			}
		}
		next.zip = &zip.Reader{Comment: srcZip.Comment, File: kept}
		registerFastZipDecompressor(next.zip)
		next.archiveID = nextReaderArchiveID.Add(1)
		next.maxIDCache = &archiveMaxIDCache{}
	}
	if src := reader.encryptedSource(); src != nil {
		keep := make(map[string]bool, len(files))
		for name := range files {
			if !strings.EqualFold(name, "OFD.xml") {
				keep[name] = true
			}
		}
		next.setEncryptedSource(src.filter(keep))
	}
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	if _, err := next.docStructureContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	next.bindEncryptionHold()
	return next, nil
}

// filterPrimarySignatureFiles 过滤多版本文档主入口中仅归属历史版本的签章条目与文件
// 入参: ctx 取消上下文, reader 源阅读器, entry 主入口文档路径, listPath 签名列表路径
// 返回: []byte 过滤后的签名列表XML，未改动时为nil, map[string]bool 保留的签章文件集, error 读取或取消错误
func filterPrimarySignatureFiles(ctx context.Context, reader *Reader, entry, listPath string) ([]byte, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cleanEntry := reader.resolvePackagePath(entry)
	cleanList := reader.resolvePackagePath(listPath)
	listData, err := reader.readFileViewContext(ctx, cleanList)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, nil
	}
	listRoot, err := parseEditorXMLContext(ctx, listData)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, nil
	}
	versionRoots := make(map[string]bool)
	versionDeclaredFiles := make(map[string]bool)
	if versions, verErr := reader.DocumentVersionsContext(ctx); verErr == nil {
		for _, v := range versions {
			if loc := reader.resolvePackagePath(v.Location); validPackagePath(loc) {
				versionRoots[loc] = true
			}
			vDocRoot := reader.resolvePackagePath(v.DocRoot)
			if validPackagePath(vDocRoot) && vDocRoot != cleanEntry {
				versionRoots[vDocRoot] = true
			}
			for _, vf := range v.Files {
				if clean := reader.resolvePackagePath(vf.Location); validPackagePath(clean) {
					versionDeclaredFiles[clean] = true
				}
			}
		}
	} else if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	primaryPages := make(map[string]bool)
	if docData, docErr := reader.readFileViewContext(ctx, cleanEntry); docErr == nil {
		var doc documentPageList
		if xml.Unmarshal(docData, &doc) == nil {
			for _, page := range doc.Pages.Page {
				if id := editorResourceID(page.ID); id != "" {
					primaryPages[id] = true
				}
			}
		}
	} else if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	keptFiles := make(map[string]bool)
	var dropPatches []editorXMLPatch
	keptCount := 0
	for _, node := range listRoot.children {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigFilePath := reader.resolvePackagePath(signatureRefPath(cleanList, node.attr("BaseLoc")))
		if !validPackagePath(sigFilePath) || versionDeclaredFiles[sigFilePath] {
			dropPatches = append(dropPatches, editorXMLPatch{start: node.start, end: node.end})
			continue
		}
		sigData, readErr := reader.readFileViewContext(ctx, sigFilePath)
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			keptCount++
			if reader.hasPackageFile(sigFilePath) {
				keptFiles[sigFilePath] = true
			}
			continue
		}
		sigFile, parseErr := parseSignatureFile(sigData)
		if parseErr != nil {
			keptCount++
			keptFiles[sigFilePath] = true
			continue
		}
		ownValue := ""
		if sigFile.SignedValue != "" {
			if p := reader.resolvePackagePath(signatureRefPath(sigFilePath, sigFile.SignedValue)); validPackagePath(p) {
				ownValue = p
			}
		}
		ownSeal := ""
		if sigFile.SignedInfo.Seal.BaseLoc != "" {
			if p := reader.resolvePackagePath(signatureRefPath(sigFilePath, sigFile.SignedInfo.Seal.BaseLoc)); validPackagePath(p) {
				ownSeal = p
			}
		}
		hitsPrimaryRoot := false
		hitsVersionRoot := false
		for _, ref := range sigFile.SignedInfo.References.Reference {
			refPath := reader.resolvePackagePath(signatureRefPath(sigFilePath, ref.FileRef))
			if !validPackagePath(refPath) || strings.EqualFold(refPath, "OFD.xml") || refPath == cleanList || refPath == sigFilePath || refPath == ownValue || refPath == ownSeal {
				continue
			}
			if refPath == cleanEntry {
				hitsPrimaryRoot = true
			}
			if versionRoots[refPath] {
				hitsVersionRoot = true
			}
		}
		drop := false
		if hitsVersionRoot && !hitsPrimaryRoot {
			drop = true
		} else if !hitsPrimaryRoot && len(sigFile.SignedInfo.StampAnnot) > 0 && len(primaryPages) > 0 {
			matchedPage := false
			for _, stamp := range sigFile.SignedInfo.StampAnnot {
				if primaryPages[editorResourceID(stamp.PageRef)] {
					matchedPage = true
					break
				}
			}
			if !matchedPage {
				drop = true
			}
		}
		if drop {
			dropPatches = append(dropPatches, editorXMLPatch{start: node.start, end: node.end})
			continue
		}
		keptCount++
		keptFiles[sigFilePath] = true
		if ownValue != "" && reader.hasPackageFile(ownValue) {
			keptFiles[ownValue] = true
		}
		if ownSeal != "" && reader.hasPackageFile(ownSeal) {
			keptFiles[ownSeal] = true
		}
	}
	if keptCount == 0 {
		return nil, nil, ctx.Err()
	}
	if len(dropPatches) == 0 {
		return nil, keptFiles, ctx.Err()
	}
	return editorPatchXML(listData, dropPatches), keptFiles, ctx.Err()
}

// acquireConvertBufioWriter 从对象池借用64KiB转换写缓冲并绑定目标流
// 入参: w 目标输出流
// 返回: *bufio.Writer 绑定后的写缓冲
func acquireConvertBufioWriter(w io.Writer) *bufio.Writer {
	if v := convertBufioWriterPool.Get(); v != nil {
		bw := v.(*bufio.Writer)
		bw.Reset(w)
		return bw
	}
	return bufio.NewWriterSize(w, 64<<10)
}

// releaseConvertBufioWriter 解除目标流引用并将写缓冲归还对象池
// 入参: bw 待归还写缓冲
func releaseConvertBufioWriter(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(io.Discard)
	convertBufioWriterPool.Put(bw)
}

// acquireConvertOutput 为非缓冲输出流按需包装对象池写缓冲并返回刷写与归还回调
// 入参: raw 原始输出流, dst 实际写入目标流
// 返回: io.Writer 缓冲后输出流, func() error 刷写回调, func() 归还缓冲回调
func acquireConvertOutput(raw, dst io.Writer) (io.Writer, func() error, func()) {
	if raw != nil {
		switch raw.(type) {
		case *bufio.Writer, *bytes.Buffer:
		default:
			bw := acquireConvertBufioWriter(dst)
			return bw, bw.Flush, func() { releaseConvertBufioWriter(bw) }
		}
	}
	return dst, nil, func() {}
}

// resolveConvertPageIndices 结合页码表达式或零基索引解析并校验最终导出页索引
// 入参: totalPages 文档总页数, pages 零基页面索引, pageRange 一基页码表达式
// 返回: []int 升序去重的零基页面索引, error 范围或校验错误
func resolveConvertPageIndices(totalPages int, pages []int, pageRange string) ([]int, error) {
	selected := pages
	if strings.TrimSpace(pageRange) != "" {
		var err error
		selected, err = ParsePageRange(pageRange, totalPages)
		if err != nil {
			return nil, err
		}
	}
	return exportPageIndices(totalPages, selected)
}

// ConvertBatch 并发执行多文件文档转换，在批次内自动共享Runtime、ConversionPool与字体来源
// ContinueOnError为true时继续执行其余项并在对应结果的Err字段记录失败，仅在上下文取消或回调出错时返回非空错误
// ContinueOnError为false时首个单项失败立即取消剩余任务并返回该错误，结果切片仍保留已结束任务明细
// 入参: ctx 取消上下文, items 待转换任务列表, options 批量转换选项
// 返回: []BatchConvertResult 按输入下标对齐的结果列表, error 批次级或首个失败错误
func ConvertBatch(ctx context.Context, items []BatchConvertItem, options BatchConvertOptions) ([]BatchConvertResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Concurrency < 0 {
		return nil, fmt.Errorf("invalid batch concurrency %d", options.Concurrency)
	}
	results := make([]BatchConvertResult, len(items))
	for i := range items {
		results[i] = BatchConvertResult{Index: i, Name: items[i].Name}
	}
	if len(items) == 0 {
		return results, nil
	}
	var baseReaderOpts readerOptions
	for _, opt := range options.Base.ReaderOptions {
		if opt != nil {
			opt(&baseReaderOpts)
		}
	}
	for i := range baseReaderOpts.credentials {
		clear(baseReaderOpts.credentials[i].Password)
	}
	sharedRuntime := options.Runtime
	if sharedRuntime == nil {
		sharedRuntime = options.Base.Runtime
	}
	if sharedRuntime == nil {
		sharedRuntime = baseReaderOpts.runtime
	}
	sharedPool := options.Pool
	if sharedPool == nil {
		sharedPool = options.Base.Pool
	}
	if sharedRuntime == nil {
		var err error
		sharedRuntime, err = NewRuntime(RuntimeOptions{})
		if err != nil {
			return nil, err
		}
	}
	if sharedPool == nil {
		sharedPool = sharedRuntime.pool
	}
	concurrency := options.Concurrency
	if concurrency == 0 {
		concurrency = sharedPool.Parallelism()
	}
	workers := min(len(items), max(1, concurrency))
	runItem := func(runCtx context.Context, idx int, item BatchConvertItem) BatchConvertResult {
		res := BatchConvertResult{Index: idx, Name: item.Name}
		if item.Output != nil && item.Writer != nil {
			res.Err = fmt.Errorf("batch item %d specifies both Output and Writer", idx)
			return res
		}
		itemOpts := mergeBatchItemOptions(options.Base, item.Options, sharedRuntime, sharedPool, options.FontDirs, options.FontFS)
		defer func() {
			if itemOpts.Credentials != nil {
				clear(itemOpts.Credentials.Password)
			}
			clear(itemOpts.OutputPassword)
		}()
		if item.Output != nil {
			res.Report, res.Err = ConvertToOutput(runCtx, item.Input, item.Output, itemOpts)
		} else {
			res.Report, res.Err = Convert(runCtx, item.Input, item.Writer, itemOpts)
		}
		return res
	}
	if workers <= 1 {
		for idx, item := range items {
			if err := ctx.Err(); err != nil {
				return results, err
			}
			res := runItem(ctx, idx, item)
			results[idx] = res
			if options.OnItemDone != nil {
				if cbErr := options.OnItemDone(res); cbErr != nil {
					return results, cbErr
				}
			}
			if res.Err != nil && !options.ContinueOnError {
				return results, res.Err
			}
		}
		return results, ctx.Err()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, len(items))
	done := make(chan BatchConvertResult, len(items))
	for i := range items {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				done <- runItem(runCtx, idx, items[idx])
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	var firstErr error
	for res := range done {
		results[res.Index] = res
		if firstErr == nil && options.OnItemDone != nil {
			if cbErr := options.OnItemDone(res); cbErr != nil {
				firstErr = cbErr
				cancel()
			}
		}
		if firstErr == nil && res.Err != nil && !options.ContinueOnError {
			firstErr = res.Err
			cancel()
		}
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return results, firstErr
}

// mergeBatchItemOptions 合并批次基准配置、单项覆盖配置与共享运行时调度及字体源
// 入参: base 批次默认选项, override 单项覆盖选项，可为nil, runtime 共享运行时, pool 共享调度器, fontDirs 共享字体目录, fontFS 共享字体文件系统
// 返回: ConvertOptions 独立无共享切片的单任务转换选项
func mergeBatchItemOptions(base ConvertOptions, override *ConvertOptions, runtime *Runtime, pool *ConversionPool, fontDirs []string, fontFS []fs.FS) ConvertOptions {
	opts := base
	opts.Runtime = runtime
	opts.Pool = pool
	opts.Pages = slices.Clone(base.Pages)
	opts.OutputPassword = slices.Clone(base.OutputPassword)
	opts.ReaderOptions = slices.Clone(base.ReaderOptions)
	opts.RendererOptions = slices.Clone(base.RendererOptions)
	opts.OOXImport = cloneOOXImportOptions(base.OOXImport)
	opts.OOXExport = cloneOOXExportOptions(base.OOXExport)
	opts.HTML = cloneHTMLOptions(base.HTML)
	if base.Credentials != nil {
		cred := *base.Credentials
		cred.Password = slices.Clone(cred.Password)
		cred.Certificate = slices.Clone(cred.Certificate)
		opts.Credentials = &cred
	}
	if override != nil {
		item := *override
		if item.Runtime != nil {
			opts.Runtime = item.Runtime
		}
		if item.InputFormat != "" {
			opts.InputFormat = item.InputFormat
		}
		if item.OutputFormat != "" {
			opts.OutputFormat = item.OutputFormat
		}
		if item.DocumentIndex != 0 {
			opts.DocumentIndex = item.DocumentIndex
		}
		if item.VersionID != "" && item.PrimaryVersion {
			opts.VersionID = item.VersionID
			opts.PrimaryVersion = true
		} else if item.VersionID != "" {
			opts.VersionID = item.VersionID
			opts.PrimaryVersion = false
		} else if item.PrimaryVersion {
			opts.PrimaryVersion = true
			opts.VersionID = ""
		}
		if item.ExtractDocument {
			opts.ExtractDocument = true
		}
		trimmedPageRange := strings.TrimSpace(item.PageRange)
		if item.Pages != nil && trimmedPageRange != "" {
			opts.Pages = slices.Clone(item.Pages)
			opts.PageRange = item.PageRange
		} else if item.Pages != nil {
			opts.Pages = slices.Clone(item.Pages)
			opts.PageRange = ""
		} else if trimmedPageRange != "" {
			opts.PageRange = item.PageRange
			opts.Pages = nil
		}
		if item.SkipUnchanged {
			opts.SkipUnchanged = true
		}
		if item.Strict {
			opts.Strict = true
		}
		if item.SkipHiddenSlides {
			opts.SkipHiddenSlides = true
		}
		if item.FallbackRasterDPI != 0 {
			opts.FallbackRasterDPI = item.FallbackRasterDPI
		}
		if item.Credentials != nil {
			if opts.Credentials != nil {
				clear(opts.Credentials.Password)
			}
			cred := *item.Credentials
			cred.Password = slices.Clone(cred.Password)
			cred.Certificate = slices.Clone(cred.Certificate)
			opts.Credentials = &cred
			opts.PasswordUTF8 = item.PasswordUTF8
		} else if item.PasswordUTF8 {
			opts.PasswordUTF8 = true
		}
		if item.OutputPassword != nil {
			clear(opts.OutputPassword)
			opts.OutputPassword = slices.Clone(item.OutputPassword)
		}
		if item.KeepPassword {
			opts.KeepPassword = true
		}
		if item.Pool != nil {
			opts.Pool = item.Pool
		}
		if item.Compression != (CompressionOptions{}) {
			opts.Compression = item.Compression
		}
		if item.OOXImport.ExcelFitToWidth != 0 {
			opts.OOXImport.ExcelFitToWidth = item.OOXImport.ExcelFitToWidth
		}
		if item.OOXImport.ExcelAutoLandscape {
			opts.OOXImport.ExcelAutoLandscape = true
		}
		if item.OOXImport.ExcelShowGridLines != nil {
			v := *item.OOXImport.ExcelShowGridLines
			opts.OOXImport.ExcelShowGridLines = &v
		}
		if item.OOXImport.ExcelEvaluateAutoFilter {
			opts.OOXImport.ExcelEvaluateAutoFilter = true
		}
		if item.OOXImport.ExcelEvaluateFormulasOnOpen {
			opts.OOXImport.ExcelEvaluateFormulasOnOpen = true
		}
		if item.OOXImport.ExcelSheetLayout != OOXSheetLayoutAuto {
			opts.OOXImport.ExcelSheetLayout = item.OOXImport.ExcelSheetLayout
		}
		if strings.TrimSpace(item.OOXImport.SourceFileName) != "" {
			opts.OOXImport.SourceFileName = item.OOXImport.SourceFileName
		}
		if len(item.OOXImport.SheetFilter) > 0 {
			opts.OOXImport.SheetFilter = slices.Clone(item.OOXImport.SheetFilter)
		}
		if item.OOXImport.IncludeNotesSlides {
			opts.OOXImport.IncludeNotesSlides = true
		}
		if strings.TrimSpace(item.OOXImport.RevisionMode) != "" {
			opts.OOXImport.RevisionMode = item.OOXImport.RevisionMode
		}
		if item.OOXImport.ShowComments != nil {
			v := *item.OOXImport.ShowComments
			opts.OOXImport.ShowComments = &v
		}
		if item.OOXImport.SignatureVerifyOptions != nil {
			opts.OOXImport.SignatureVerifyOptions = cloneX509VerifyOptions(item.OOXImport.SignatureVerifyOptions)
		}
		if item.OOXImport.SignatureRevocationVerifier != nil {
			opts.OOXImport.SignatureRevocationVerifier = item.OOXImport.SignatureRevocationVerifier
		}
		if item.OOXExport.LayoutMode != OOXLayoutAuto {
			opts.OOXExport.LayoutMode = item.OOXExport.LayoutMode
		}
		if item.OOXExport.EmbedFonts {
			opts.OOXExport.EmbedFonts = true
		}
		if item.OOXExport.PreserveVectors != nil {
			v := *item.OOXExport.PreserveVectors
			opts.OOXExport.PreserveVectors = &v
		}
		if strings.TrimSpace(item.HTML.Title) != "" {
			opts.HTML.Title = item.HTML.Title
		}
		if strings.TrimSpace(item.HTML.Lang) != "" {
			opts.HTML.Lang = item.HTML.Lang
		}
		if item.HTML.Mode != HTMLModeAuto {
			opts.HTML.Mode = item.HTML.Mode
		}
		if item.HTML.IncludeOutline != nil {
			v := *item.HTML.IncludeOutline
			opts.HTML.IncludeOutline = &v
		}
		if item.HTML.IncludeNotes {
			opts.HTML.IncludeNotes = true
		}
		if item.HTML.InteractiveAnimations != nil {
			v := *item.HTML.InteractiveAnimations
			opts.HTML.InteractiveAnimations = &v
		}
		if item.HTML.AutoPlayMs > 0 {
			opts.HTML.AutoPlayMs = item.HTML.AutoPlayMs
		}
		if item.HTML.TextAsPath {
			opts.HTML.TextAsPath = true
		}
		if item.HTML.Embed {
			opts.HTML.Embed = true
		}
		if item.Compatibility != (CompatibilityOptions{}) {
			opts.Compatibility = item.Compatibility
		}
		if item.FontMode != FontKeep {
			opts.FontMode = item.FontMode
		} else if item.OutputFormat != "" && opts.FontMode != FontKeep {
			target := strings.ToLower(strings.TrimSpace(item.OutputFormat))
			if target != FormatOFD {
				opts.FontMode = FontKeep
			}
		}
		if item.Backends != nil {
			opts.Backends = item.Backends
		}
		if len(item.ReaderOptions) > 0 {
			opts.ReaderOptions = append(opts.ReaderOptions, item.ReaderOptions...)
		}
		if len(item.RendererOptions) > 0 {
			opts.RendererOptions = append(opts.RendererOptions, item.RendererOptions...)
		}
		if item.ResolveFile != nil {
			opts.ResolveFile = item.ResolveFile
		}
		if item.ResolveReference != nil {
			opts.ResolveReference = item.ResolveReference
		}
		if item.OnProgress != nil {
			opts.OnProgress = item.OnProgress
		}
		if item.PageOutput != nil {
			opts.PageOutput = item.PageOutput
		}
	}
	var sharedRenderOpts []RendererOption
	if len(fontDirs) > 0 {
		sharedRenderOpts = append(sharedRenderOpts, WithFontDirs(slices.Clone(fontDirs)...))
	}
	if len(fontFS) > 0 {
		sharedRenderOpts = append(sharedRenderOpts, WithFontFS(slices.Clone(fontFS)...))
	}
	if len(sharedRenderOpts) > 0 {
		opts.RendererOptions = append(sharedRenderOpts, opts.RendererOptions...)
	}
	return opts
}

// formatSupportsPasswordEncryption 判断输出格式是否支持口令加密写出
// 入参: format 规范化输出格式标识
// 返回: bool 是否支持口令加密
func formatSupportsPasswordEncryption(format string) bool {
	switch format {
	case FormatOFD, FormatPDF, FormatDOCX, FormatXLSX, FormatPPTX:
		return true
	default:
		return false
	}
}

// ooxPasswordUnlocked 判断混合加密Office文档能否由给定口令单独解锁
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节长度, encInfo 已探测加密元数据, password 候选口令, rt 生效运行时策略
// 返回: bool 口令是否有效, error 取消或非口令探测错误
func ooxPasswordUnlocked(ctx context.Context, input *Input, size int64, encInfo *ooxgo.EncryptionInfo, password []byte, rt *Runtime) (bool, error) {
	if encInfo == nil || !encInfo.PasswordProtected || len(password) == 0 {
		return false, nil
	}
	ooxOpts := make([]ooxgo.ReaderOption, 0, 2)
	if limits, ok := ooxContainerLimitsFromRuntime(rt); ok {
		ooxOpts = append(ooxOpts, ooxgo.WithContainerLimits(limits))
	}
	ooxOpts = append(ooxOpts, ooxgo.WithPassword(password))
	rd, err := ooxgo.OpenContext(ctx, input, size, ooxOpts...)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, ooxgo.ErrInvalidPassword) || errors.Is(err, ooxgo.ErrEncrypted) || errors.Is(err, ooxgo.ErrInvalidKey) {
			return false, nil
		}
		return false, wrapOOXOpenError(err, true)
	}
	_ = rd.Close()
	return true, nil
}

// ofdPasswordUnlocked 判断多用户或混合加密OFD能否由给定口令单独解锁
// 入参: ctx 取消上下文, input 随机输入源, password 候选口令, compat 非标准兼容选项, rt 生效运行时策略
// 返回: bool 口令是否有效, error 取消或非凭据读取错误
func ofdPasswordUnlocked(ctx context.Context, input *Input, password []byte, compat CompatibilityOptions, rt *Runtime) (bool, error) {
	if len(password) == 0 {
		return false, nil
	}
	opts := []ReaderOption{WithCredentials(Credentials{Password: password}), WithCompatibility(compat)}
	if rt != nil {
		opts = append(opts, WithRuntime(rt))
	}
	rd, err := NewReaderContext(ctx, input, opts...)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrCredentialsRequired) {
			return false, nil
		}
		return false, err
	}
	_ = rd.Close()
	return true, nil
}

// extractRendererOutputPassword 从RendererOptions中提取并克隆经WithOutputPassword设置的输出口令并清零探测缓冲
// 入参: opts 渲染器选项切片
// 返回: []byte 克隆后的输出口令，未设置时返回nil
func extractRendererOutputPassword(opts []RendererOption) []byte {
	if len(opts) == 0 {
		return nil
	}
	var probe Renderer
	for _, opt := range opts {
		if opt != nil {
			opt(&probe)
		}
	}
	if len(probe.outputPassword) == 0 {
		return nil
	}
	pwd := slices.Clone(probe.outputPassword)
	clear(probe.outputPassword)
	probe.outputPassword = nil
	return pwd
}

// resolvePDFKeepPassword 在KeepPassword启用时按PDF真实加密态解析输出口令或拦截不可保留的加密转换
// 入参: input 随机输入源, size 输入长度, targetFormat 目标输出格式, rt 生效运行时策略, password 源解密口令, passwordUTF8 是否按UTF-8编码
// 返回: []byte 应沿用的输出口令, error 打开错误或加密策略拒绝错误
func resolvePDFKeepPassword(input *Input, size int64, targetFormat string, rt *Runtime, password []byte, passwordUTF8 bool) ([]byte, error) {
	pdfEnc, encErr := pdfInputEncrypted(input, size, rt, password, passwordUTF8)
	if encErr != nil {
		return nil, encErr
	}
	if !pdfEnc {
		return nil, nil
	}
	if !formatSupportsPasswordEncryption(targetFormat) {
		return nil, fmt.Errorf("cannot keep encryption when converting to %s: %w", targetFormat, ErrEncryptionPolicyRequired)
	}
	if len(password) == 0 {
		return nil, fmt.Errorf("cannot preserve owner-only PDF encryption when converting to %s: %w", targetFormat, ErrEncryptionPolicyRequired)
	}
	return slices.Clone(password), nil
}

// convertPDFNative 处理PDF同格式原生重写、选页与保留加密，遇到显式脱密请求时返回handled=false交由通用明文管道写出
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节长度, writer 输出流, options 转换选项, rt 生效运行时策略, password 源解密口令, outPassword 显式输出口令, report 转换报告模板, writeProgress 写出进度回调
// 返回: bool 是否已由原生通道完成处理, ConvertReport 转换报告, error 错误信息
func convertPDFNative(ctx context.Context, input *Input, size int64, writer io.Writer, options ConvertOptions, rt *Runtime, password, outPassword []byte, report ConvertReport, writeProgress func(string, int, int) error) (bool, ConvertReport, error) {
	var warnMu sync.Mutex
	var warnList []Diagnostic
	warnSeen := make(map[Diagnostic]bool)
	flushWarnings := func() {
		warnMu.Lock()
		if len(warnList) > 0 {
			report.Warnings = slices.Clone(warnList)
		}
		warnMu.Unlock()
	}
	pdfOpts := pdfgo.ReaderOptions{Password: password, PasswordUTF8: options.PasswordUTF8, Workers: conversionWorkers(ctx), MaxStreamBytes: rt.pdfMaxStreamBytes()}
	if !options.Strict {
		pdfOpts.Warning = func(w pdfgo.Diagnostic) {
			if w.Message == "" {
				return
			}
			entry := Diagnostic{Page: w.Page, Offset: w.Offset, Message: w.Message}
			warnMu.Lock()
			if !warnSeen[entry] {
				warnSeen[entry] = true
				warnList = append(warnList, entry)
			}
			warnMu.Unlock()
		}
	}
	pdfReader, openErr := pdfgo.NewReaderWithOptions(input, size, pdfOpts)
	if openErr != nil {
		flushWarnings()
		return true, report, wrapPDFOpenError(openErr, len(password) > 0)
	}
	defer pdfReader.Close()
	var renOutPwd []byte
	if len(outPassword) == 0 {
		renOutPwd = extractRendererOutputPassword(options.RendererOptions)
		defer clear(renOutPwd)
		if len(renOutPwd) > 0 {
			outPassword = renOutPwd
		}
	}
	pdfEncrypted := pdfReader.Encryption() != nil
	if pdfEncrypted && !options.KeepPassword && len(outPassword) == 0 {
		if writer == nil {
			flushWarnings()
			return true, report, fmt.Errorf("missing output writer")
		}
		return false, report, nil
	}
	var effectiveOutPwd []byte
	if len(outPassword) > 0 {
		effectiveOutPwd = slices.Clone(outPassword)
	} else if options.KeepPassword && len(password) > 0 && pdfEncrypted {
		effectiveOutPwd = slices.Clone(password)
	}
	defer clear(effectiveOutPwd)
	totalPages := 0
	if pageErr := pdfReader.WalkPages(ctx, func(_ int, _ *pdfgo.Page) error { totalPages++; return nil }); pageErr != nil {
		flushWarnings()
		return true, report, pageErr
	}
	hasPageSelect := options.Pages != nil || strings.TrimSpace(options.PageRange) != ""
	var selectedPages []int
	if hasPageSelect {
		var idxErr error
		selectedPages, idxErr = resolveConvertPageIndices(totalPages, options.Pages, options.PageRange)
		if idxErr != nil {
			flushWarnings()
			return true, report, idxErr
		}
		report.Pages = len(selectedPages)
	} else {
		report.Pages = totalPages
	}
	if options.SkipUnchanged && options.Compression.Mode == CompressionUnchanged && !hasPageSelect && len(outPassword) == 0 && (!pdfEncrypted || options.KeepPassword) {
		flushWarnings()
		report.Unchanged = true
		return true, report, nil
	}
	if writer == nil {
		flushWarnings()
		return true, report, fmt.Errorf("missing output writer")
	}
	outWriter, outFlush, releaseOut := acquireConvertOutput(writer, writer)
	defer releaseOut()
	optOpts := pdfgo.OptimizeOptions{
		Compression:         options.Compression.pdfOptions(),
		Creator:             ofdCreator,
		OnProgress:          writeProgress,
		AllowVersionUpgrade: options.Compression.Mode != CompressionUnchanged,
	}
	var result pdfgo.OptimizeReport
	var optimizeErr error
	if hasPageSelect || len(effectiveOutPwd) > 0 {
		rewriteOpts := pdfgo.RewriteOptions{Pages: selectedPages, Optimization: optOpts}
		if len(effectiveOutPwd) > 0 {
			encPwd := slices.Clone(effectiveOutPwd)
			defer clear(encPwd)
			rewriteOpts.Encryption = &pdfgo.EncryptionOptions{UserPassword: encPwd, OwnerPassword: encPwd}
		}
		result, optimizeErr = pdfReader.RewriteTo(ctx, outWriter, rewriteOpts)
	} else {
		result, optimizeErr = pdfReader.OptimizeTo(ctx, outWriter, optOpts)
	}
	if optimizeErr == nil && outFlush != nil {
		optimizeErr = outFlush()
	}
	flushWarnings()
	report.Bytes, report.Unchanged = result.Bytes, result.Preserved
	return true, report, optimizeErr
}

// pdfInputEncrypted 检测PDF输入源是否实际处于加密状态，避免KeepPassword误加密明文文档
// 入参: input 随机输入源, size 输入字节数, rt 生效运行时策略, password 可选解密口令, passwordUTF8 口令是否按UTF-8编码
// 返回: bool 源PDF是否实际加密, error 打开或口令错误
func pdfInputEncrypted(input *Input, size int64, rt *Runtime, password []byte, passwordUTF8 bool) (bool, error) {
	pdfReader, err := pdfgo.NewReaderWithOptions(input, size, pdfgo.ReaderOptions{Password: password, PasswordUTF8: passwordUTF8, Workers: 1, CachePolicy: pdfgo.CacheStreaming, MaxStreamBytes: rt.pdfMaxStreamBytes()})
	if err != nil {
		return false, wrapPDFOpenError(err, len(password) > 0)
	}
	encrypted := pdfReader.Encryption() != nil
	_ = pdfReader.Close()
	return encrypted, nil
}

// ofdPasswordEncrypted 判断OFD加密状态是否包含口令保护，避免无口令或纯证书OFD误沿用备用口令
// 入参: info OFD加密摘要信息
// 返回: bool 是否含口令加密保护
func ofdPasswordEncrypted(info EncryptionInfo) bool {
	if !info.Encrypted {
		return false
	}
	if len(info.Methods) == 0 && info.Method == "" {
		return true
	}
	return info.Method == "1.1.1" || slices.Contains(info.Methods, "1.1.1")
}

// parallelism 返回有效的并发上限，零值配置回退到GOMAXPROCS
// 返回: int 有效并发上限
func (p *ConversionPool) parallelism() int {
	if p != nil && p.options.Parallelism > 0 {
		return p.options.Parallelism
	}
	return max(1, runtime.GOMAXPROCS(0))
}

// Parallelism 返回同时运行的转换数量上限
// 返回: int 并行上限
func (p *ConversionPool) Parallelism() int { return p.parallelism() }

// memoryLimit 读取当前可分配的图像工作量预算
// 返回: int64 可用字节数，负值表示未设置预算
func (p *ConversionPool) memoryLimit() int64 {
	limit := int64(-1)
	if p.options.MemoryLimit > 0 {
		limit = p.options.MemoryLimit
	}
	if p.options.AvailableMemory != nil {
		available := max(0, p.options.AvailableMemory())
		if limit < 0 || available < limit {
			limit = available
		}
	}
	return limit
}

// acquire 等待转换或图像预算，超预算图像可独占运行
// 入参: ctx 取消上下文, image 是否为图像任务, size 图像工作量
// 返回: error 取消错误
func (p *ConversionPool) acquire(ctx context.Context, image bool, size int64) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := p.memoryLimit()
		parallelism := p.parallelism()
		p.mu.Lock()
		allowed := p.active < parallelism && (p.active == 0 || limit != 0)
		if image {
			allowed = p.images < parallelism && (p.images == 0 || limit < 0 || size <= limit-p.memory)
		}
		if allowed {
			if image {
				p.images++
				p.memory += size
			} else {
				p.active++
			}
			p.mu.Unlock()
			return nil
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		changed := p.changed
		p.mu.Unlock()
		var tick <-chan time.Time
		if p.options.AvailableMemory != nil {
			if timer == nil {
				timer = time.NewTimer(250 * time.Millisecond)
			} else {
				timer.Reset(250 * time.Millisecond)
			}
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// release 归还任务预算并唤醒等待者
// 入参: image 是否为图像任务, size 图像工作量
func (p *ConversionPool) release(image bool, size int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if image {
		p.images--
		p.memory -= size
	} else {
		p.active--
	}
	if p.changed != nil {
		close(p.changed)
	}
	p.changed = make(chan struct{})
}

// ReadAt 读取前后响应取消，保留读取字节数和源错误
// 入参: data 目标缓冲, offset 源偏移
// 返回: int 读取字节数, error 读取错误
func (r convertReader) ReadAt(data []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.input.ReadAt(data, offset)
	if err == nil {
		err = r.ctx.Err()
	}
	return n, err
}

// Write 写入前后响应取消，保留写入及短写错误
// 入参: data 待写数据
// 返回: int 写入字节数, error 写入错误
func (w convertWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.writer.Write(data)
	*w.count += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = w.ctx.Err()
	}
	return n, err
}

// WriteString 写入字符串并保留底层原生写入能力，前后响应取消
// 入参: data 待写文本
// 返回: int 写入字节数, error 写入、短写或取消错误
func (w convertWriter) WriteString(data string) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := io.WriteString(w.writer, data)
	*w.count += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = w.ctx.Err()
	}
	return n, err
}
