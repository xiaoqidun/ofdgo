// Copyright 2025-2027 肖其顿 (XIAO QI DUN)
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

//go:build !wasm

package printer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiaoqidun/ofdgo"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
	"github.com/xiaoqidun/xpsgo"
)

// isFixedZipOFDRootEntry 判断ZIP条目是否为标准OFD根入口文件（OFD.xml或Encryptions.xml），跳过目录及路径穿越项
// 入参: f ZIP条目头
// 返回: bool 是否命中OFD根入口
func isFixedZipOFDRootEntry(f *zip.File) bool {
	if f == nil || f.FileInfo().IsDir() {
		return false
	}
	name := f.Name
	if name == "" || strings.HasSuffix(name, "/") || strings.HasSuffix(name, "\\") {
		return false
	}
	if strings.IndexByte(name, '\\') >= 0 {
		name = strings.ReplaceAll(name, "\\", "/")
	}
	name = strings.TrimPrefix(name, "/")
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if strings.IndexByte(name, '/') >= 0 {
		return false
	}
	return name == "OFD.xml" || name == "Encryptions.xml"
}

// detectFixedDocumentFormat 仅识别虚拟打印机支持的固定版式文档（OFD、PDF、XPS与OpenXPS），避免链接Office转换链路
// 入参: ctx 取消Context, input 已打开的输入源
// 返回: string ofdgo格式标识, error 读取或不支持的格式错误
func detectFixedDocumentFormat(ctx context.Context, input *ofdgo.Input) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if input == nil || input.Size() <= 0 {
		return "", fmt.Errorf("empty document input")
	}
	size := input.Size()
	var header [1024]byte
	data := header[:min(size, int64(len(header)))]
	n, err := input.ReadAt(data, 0)
	if err != nil && err != io.EOF {
		return "", err
	}
	if n != len(data) {
		return "", io.ErrUnexpectedEOF
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return ofdgo.FormatPDF, nil
	}
	zr, err := zip.NewReader(input, size)
	if err == nil {
		for i, f := range zr.File {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return "", err
				}
			}
			if isFixedZipOFDRootEntry(f) {
				return ofdgo.FormatOFD, nil
			}
		}
		xpsFormat, xpsErr := xpsgo.DetectFormat(ctx, input, size)
		if xpsErr == nil {
			switch xpsFormat {
			case xpsgo.FormatXPS:
				return ofdgo.FormatXPS, nil
			case xpsgo.FormatOpenXPS:
				return ofdgo.FormatOXPS, nil
			}
		} else if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("unsupported input format")
	}
	if !errors.Is(err, zip.ErrFormat) {
		return "", err
	}
	if bytes.Contains(data, []byte("%PDF-")) {
		return ofdgo.FormatPDF, nil
	}
	return "", fmt.Errorf("unsupported input format")
}

// validateSpoolDocument 轻量校验已接收的临时文档非空且内容格式受支持并与IPP声明兼容
// 入参: ctx 取消Context, srcPath 源临时路径, declaredMIME IPP声明的MIME格式
// 返回: string 校验后的ofdgo格式标识, error 格式不支持或校验错误
func validateSpoolDocument(ctx context.Context, srcPath, declaredMIME string) (string, error) {
	declared, ok := declaredDocumentFormat(declaredMIME)
	if !ok {
		return "", fmt.Errorf("不支持的打印文档格式: %s", declaredMIME)
	}
	input, err := ofdgo.OpenFile(ctx, srcPath, ofdgo.InputOptions{})
	if err != nil {
		return "", err
	}
	defer input.Close()
	detected, err := detectFixedDocumentFormat(ctx, input)
	if err != nil {
		if ctx != nil && ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", fmt.Errorf("不支持的打印文档格式: %s", declaredMIME)
	}
	if declared != "" && !compatibleDocumentFormat(declared, detected) {
		return "", fmt.Errorf("打印文档格式不匹配: 声明%s，实际%s", declared, detected)
	}
	return detected, nil
}

// compatibleDocumentFormat 判断声明的源格式与探测到的实际文档格式是否兼容
// 入参: declared 声明的ofdgo格式, detected 探测到的ofdgo格式
// 返回: bool 是否兼容
func compatibleDocumentFormat(declared, detected string) bool {
	if declared == detected {
		return true
	}
	return (declared == ofdgo.FormatOXPS || declared == ofdgo.FormatXPS) && (detected == ofdgo.FormatOXPS || detected == ofdgo.FormatXPS)
}

// declaredDocumentFormat 按统一优先级将IPP声明的MIME格式映射为ofdgo格式标识，空串与通用二进制流待自动识别
// 入参: format IPP声明的MIME格式
// 返回: string ofdgo格式标识, bool 是否允许接收
func declaredDocumentFormat(format string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "application/oxps":
		return ofdgo.FormatOXPS, true
	case "application/vnd.ms-xpsdocument":
		return ofdgo.FormatXPS, true
	case "application/pdf", "application/pclm":
		return ofdgo.FormatPDF, true
	case "application/ofd", "application/vnd.ofd":
		return ofdgo.FormatOFD, true
	case "", "application/octet-stream":
		return "", true
	default:
		return "", false
	}
}

// resolveInputFormat 依据已识别格式、IPP声明与文件内容解析ofdgo可识别的源文档格式
// 入参: ctx 取消Context, input 已打开的输入源, declared 已识别格式或IPP声明的MIME格式
// 返回: string ofdgo格式标识, error 不支持或读取错误
func resolveInputFormat(ctx context.Context, input *ofdgo.Input, declared string) (string, error) {
	switch declared {
	case ofdgo.FormatOFD, ofdgo.FormatPDF, ofdgo.FormatXPS, ofdgo.FormatOXPS:
		return declared, nil
	}
	if format, ok := declaredDocumentFormat(declared); ok && format != "" {
		return format, nil
	}
	detected, err := detectFixedDocumentFormat(ctx, input)
	if err != nil {
		if ctx != nil && ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", fmt.Errorf("不支持的打印文档格式: %s", declared)
	}
	return detected, nil
}

// SanitizeFileName 清洗打印作业名为跨平台安全的无扩展名文档标题
// 入参: name 原始作业名称
// 返回: string 安全的基础文件名
func SanitizeFileName(name string) string {
	cleaned := strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	base := strings.Trim(strings.TrimSpace(b.String()), ".")
	if strings.EqualFold(filepath.Ext(base), ".ofd") {
		base = strings.Trim(strings.TrimSpace(strings.TrimSuffix(base, filepath.Ext(base))), ".")
	}
	runes := []rune(base)
	if len(runes) > 120 {
		base = strings.Trim(strings.TrimSpace(string(runes[:120])), ".")
	}
	if base == "" || isReservedWindowsName(base) {
		return "文档"
	}
	return base
}

// isReservedWindowsName 判断文件名是否命中Windows保留设备名
// 入参: name 待检查文件名
// 返回: bool 是否为保留名
func isReservedWindowsName(name string) bool {
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " .")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

// SaveToDirectory 将临时OFD安全落盘到已存在的目标目录，同名文件自动避重防覆盖
// 入参: srcPath 源临时OFD路径, dir 已存在的目标目录, jobName 原始作业名
// 返回: string 最终写入的文件路径, error 校验或写入错误
func SaveToDirectory(srcPath, dir, jobName string) (string, error) {
	return saveToDirectoryLimit(srcPath, dir, jobName, maxSaveNameAttempts)
}

// saveToDirectoryLimit 按指定顺序编号阈值将临时OFD安全落盘并同步刷新到目标目录，超过阈值后改用时间戳与随机后缀避重
// 入参: srcPath 源临时OFD路径, dir 已存在的目标目录, jobName 原始作业名, maxAttempts 顺序重名编号阈值
// 返回: string 最终写入的文件路径, error 校验或写入错误
func saveToDirectoryLimit(srcPath, dir, jobName string, maxAttempts int) (string, error) {
	targetDir := strings.TrimSpace(dir)
	if targetDir == "" {
		return "", errors.New("未设置保存目录")
	}
	info, err := os.Stat(targetDir)
	if err != nil {
		return "", fmt.Errorf("保存目录不可用: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("保存路径不是目录")
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(targetDir, ".ofdgo-save-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	bufPtr := acquireSpoolCopyBuf()
	_, copyErr := io.CopyBuffer(tmp, src, *bufPtr)
	releaseSpoolCopyBuf(bufPtr)
	var syncErr error
	if copyErr == nil {
		syncErr = tmp.Sync()
	}
	var chmodErr error
	if copyErr == nil && syncErr == nil {
		chmodErr = tmp.Chmod(0644)
	}
	closeErr := tmp.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if syncErr != nil {
		return "", syncErr
	}
	if chmodErr != nil {
		return "", chmodErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	base := SanitizeFileName(jobName)
	for index := 0; ; index++ {
		var name string
		if index == 0 {
			name = base + ".ofd"
		} else if index < maxAttempts {
			name = fmt.Sprintf("%s (%d).ofd", base, index)
		} else {
			name = fmt.Sprintf("%s (%d-%s).ofd", base, time.Now().UnixMilli(), rand.Text()[:8])
		}
		candidate := filepath.Join(targetDir, name)
		placeholder, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if closeErr := placeholder.Close(); closeErr != nil {
			_ = os.Remove(candidate)
			return "", closeErr
		}
		if err := basefile.Replace(tmpPath, candidate); err != nil {
			_ = os.Remove(candidate)
			return "", err
		}
		committed = true
		return candidate, nil
	}
}

// SaveToFile 通过同目录临时文件与跨平台安全替换将临时OFD原子写入目标路径
// 入参: srcPath 源临时OFD路径, targetPath 目标文件路径
// 返回: error 写入错误
func SaveToFile(srcPath, targetPath string) error {
	return SaveToFileContext(context.Background(), srcPath, targetPath)
}

// SaveToFileContext 通过同目录临时文件与跨平台安全替换将临时OFD原子写入目标路径，支持Context取消
// 入参: ctx 取消Context, srcPath 源临时OFD路径, targetPath 目标文件路径
// 返回: error 写入或取消错误
func SaveToFileContext(ctx context.Context, srcPath, targetPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	target, err := basefile.NewTarget(targetPath)
	if err != nil {
		return err
	}
	writer, err := target.Begin(ctx)
	if err != nil {
		return err
	}
	if _, err := io.Copy(writer, src); err != nil {
		_ = writer.Abort()
		return err
	}
	return writer.Commit()
}

// runConvertWorker 从动态转换队列并发消费打印作业并将源文档转为临时OFD
func (s *Server) runConvertWorker() {
	for {
		job, ok := s.dequeueJob()
		if !ok {
			return
		}
		s.convertJob(job)
	}
}

// convertJob 将单个作业转换为临时OFD后立即释放转换Worker，将交互准备等待与落盘交付解耦到独立阶段
// 入参: job 待转换作业
func (s *Server) convertJob(job queuedJob) {
	defer os.Remove(job.sourcePath)
	if s.ctx.Err() != nil || job.ctx.Err() != nil || s.isJobCanceled(job.id) {
		return
	}
	ofdPath := filepath.Join(s.tempDir, fmt.Sprintf("job-%d.ofd", job.id))
	pages, inputFormat, err := s.convertJobToOFD(job.ctx, job.sourcePath, job.format, ofdPath)
	if err != nil {
		_ = os.Remove(ofdPath)
		if errors.Is(err, context.Canceled) || job.ctx.Err() != nil || s.ctx.Err() != nil {
			s.finishJob(job.id, jobStateCanceled, 0)
			return
		}
		if s.finishJob(job.id, jobStateAborted, 0) && s.ctx.Err() == nil {
			s.reportError(fmt.Errorf("虚拟打印转换失败: %w", err))
		}
		return
	}
	out := Output{
		JobID:   job.id,
		JobName: job.name,
		Format:  inputFormat,
		Path:    ofdPath,
		Pages:   pages,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.deliverJob(job, out)
	}()
}

// deliverJob 等待可选目标准备完成并交付临时OFD，按最终落盘结果原子推进作业终态并清理临时文件
// 入参: job 作业元数据, out 已转换完成的临时OFD输出
func (s *Server) deliverJob(job queuedJob, out Output) {
	defer os.Remove(out.Path)
	deliver := s.options.OnOutput
	if job.prepare != nil {
		select {
		case <-job.prepare.done:
		case <-job.ctx.Done():
			s.finishJob(job.id, jobStateCanceled, 0)
			return
		}
		if job.prepare.err != nil || job.prepare.deliver == nil {
			return
		}
		deliver = job.prepare.deliver
	}
	if job.ctx.Err() != nil || s.ctx.Err() != nil {
		s.finishJob(job.id, jobStateCanceled, 0)
		return
	}
	if deliver != nil {
		if err := deliver(job.ctx, out); err != nil {
			if errors.Is(err, context.Canceled) || job.ctx.Err() != nil {
				s.finishJob(job.id, jobStateCanceled, 0)
				return
			}
			if s.finishJob(job.id, jobStateAborted, 0) && s.ctx.Err() == nil {
				s.reportError(err)
			}
			return
		}
	}
	s.finishJob(job.id, jobStateCompleted, out.Pages)
}

// convertJobToOFD 将接收到的OXPS/XPS/PDF/OFD打印流经固定版式窄路径转换为OFD或校验后无损透传
// 入参: ctx 转换Context, srcPath 源临时路径, declaredFormat IPP声明格式或已识别格式, dstPath 目标OFD临时路径
// 返回: int 页数, string 实际源格式, error 转换错误
func (s *Server) convertJobToOFD(ctx context.Context, srcPath, declaredFormat, dstPath string) (int, string, error) {
	input, err := ofdgo.OpenFile(ctx, srcPath, ofdgo.InputOptions{})
	if err != nil {
		return 0, "", err
	}
	inputOpen := true
	defer func() {
		if inputOpen {
			_ = input.Close()
		}
	}()
	format, err := resolveInputFormat(ctx, input, declaredFormat)
	if err != nil {
		return 0, "", err
	}
	if format == ofdgo.FormatOFD {
		var readerOpts []ofdgo.ReaderOption
		if s.options.Runtime != nil {
			readerOpts = append(readerOpts, ofdgo.WithRuntime(s.options.Runtime))
		}
		reader, openErr := ofdgo.NewReaderContext(ctx, input, readerOpts...)
		if openErr != nil {
			return 0, format, openErr
		}
		totalPages := 0
		for docIdx := range reader.DocumentCount() {
			docPages, pageErr := reader.DocumentPageCountContext(ctx, docIdx)
			if pageErr != nil {
				_ = reader.Close()
				return 0, format, pageErr
			}
			totalPages += docPages
		}
		if closeReaderErr := reader.Close(); closeReaderErr != nil {
			return 0, format, closeReaderErr
		}
		if totalPages == 0 {
			return 0, format, fmt.Errorf("no pages found")
		}
		inputOpen = false
		if closeErr := input.Close(); closeErr != nil {
			return 0, format, closeErr
		}
		if renameErr := basefile.Replace(srcPath, dstPath); renameErr != nil {
			return 0, format, renameErr
		}
		return totalPages, format, nil
	}
	importOpts := ofdgo.ImportOptions{Runtime: s.options.Runtime, InputFormat: format}
	var editor *ofdgo.Editor
	var report ofdgo.ImportReport
	switch format {
	case ofdgo.FormatPDF:
		editor, report, err = ofdgo.ImportPDF(ctx, input, importOpts)
	case ofdgo.FormatXPS, ofdgo.FormatOXPS:
		editor, report, err = ofdgo.ImportXPS(ctx, input, importOpts)
	default:
		return 0, format, fmt.Errorf("不支持的打印文档格式: %s", format)
	}
	if err != nil {
		return 0, format, err
	}
	defer editor.Close()
	if _, err := editor.ProcessFontsWithOptions(ctx, ofdgo.FontProcessOptions{Mode: ofdgo.FontEmbed}); err != nil {
		return 0, format, err
	}
	outFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return 0, format, err
	}
	_, writeErr := editor.WriteToWithOptions(ctx, outFile, ofdgo.WriteOptions{})
	closeErr := outFile.Close()
	if writeErr != nil {
		_ = os.Remove(dstPath)
		return 0, format, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return 0, format, closeErr
	}
	pages := report.Pages
	if count := editor.PageCount(); count > pages {
		pages = count
	}
	actualFormat := report.InputFormat
	if actualFormat == "" {
		actualFormat = format
	}
	return pages, actualFormat, nil
}
