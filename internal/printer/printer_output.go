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

package printer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xiaoqidun/ofdgo"
)

// runWorker 串行消费已接收的打印作业，转换为OFD并交付给上层回调
func (s *Server) runWorker() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case job := <-s.queue:
			s.processJob(job)
		}
	}
}

// processJob 将单个接收完成的打印作业转换为OFD并触发输出交付，完成后立即清理临时文件
// 入参: job 待处理的打印作业
func (s *Server) processJob(job queuedJob) {
	defer os.Remove(job.sourcePath)
	if s.ctx.Err() != nil || s.isJobCanceled(job.id) {
		if job.prepare != nil {
			job.prepare.cancel()
		}
		return
	}
	jobCtx := s.ctx
	if job.prepare != nil {
		defer job.prepare.cancel()
		jobCtx = job.prepare.ctx
		if jobCtx.Err() != nil {
			s.waitPrepare(job.prepare)
			return
		}
	}
	ofdPath := filepath.Join(s.tempDir, fmt.Sprintf("job-%d.ofd", job.id))
	defer os.Remove(ofdPath)
	pages, inputFormat, err := s.convertJobToOFD(jobCtx, job.sourcePath, job.format, ofdPath)
	if err != nil {
		if job.prepare != nil {
			canceled := jobCtx.Err() != nil
			if !canceled {
				job.prepare.cancel()
			}
			s.waitPrepare(job.prepare)
			if canceled {
				return
			}
		}
		if s.ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			s.reportError(fmt.Errorf("虚拟打印转换失败: %w", err))
		}
		return
	}
	deliver := s.options.OnOutput
	if job.prepare != nil {
		if !s.waitPrepare(job.prepare) {
			return
		}
		deliver = job.prepare.deliver
	}
	if deliver == nil {
		return
	}
	out := Output{
		JobID:   job.id,
		JobName: job.name,
		Format:  inputFormat,
		Path:    ofdPath,
		Pages:   pages,
	}
	if err := deliver(s.ctx, out); err != nil && !errors.Is(err, context.Canceled) {
		s.reportError(err)
	}
}

// waitPrepare 等待并行目标准备完成并在出现非取消错误时上报
// 入参: prep 作业准备状态
// 返回: bool 是否可继续交付输出
func (s *Server) waitPrepare(prep *jobPrepare) bool {
	select {
	case <-prep.done:
	case <-s.ctx.Done():
		return false
	}
	if prep.err != nil {
		if s.ctx.Err() == nil && !errors.Is(prep.err, context.Canceled) {
			s.reportError(prep.err)
		}
		return false
	}
	return true
}

// convertJobToOFD 将接收到的OXPS/XPS/PDF/OFD打印流经ofdgo.Convert转换为OFD或校验后无损透传
// 入参: ctx 转换Context, srcPath 源临时路径, declaredFormat IPP声明格式, dstPath 目标OFD临时路径
// 返回: int 页数, string 实际源格式, error 转换错误
func (s *Server) convertJobToOFD(ctx context.Context, srcPath, declaredFormat, dstPath string) (int, string, error) {
	input, err := ofdgo.OpenFile(ctx, srcPath, ofdgo.InputOptions{})
	if err != nil {
		return 0, "", err
	}
	defer input.Close()
	format, err := resolveInputFormat(input, declaredFormat)
	if err != nil {
		return 0, "", err
	}
	fontMode := ofdgo.FontEmbed
	if format == ofdgo.FormatOFD {
		fontMode = ofdgo.FontKeep
	}
	outFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return 0, "", err
	}
	report, convertErr := ofdgo.Convert(ctx, input, outFile, ofdgo.ConvertOptions{
		Runtime:      s.options.Runtime,
		InputFormat:  format,
		OutputFormat: ofdgo.FormatOFD,
		FontMode:     fontMode,
	})
	closeErr := outFile.Close()
	if convertErr != nil {
		return 0, format, convertErr
	}
	if closeErr != nil {
		return 0, format, closeErr
	}
	return report.Pages, report.InputFormat, nil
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

// resolveInputFormat 依据IPP声明与文件内容解析ofdgo可识别的源文档格式
// 入参: input 已打开的输入源, declared IPP声明的MIME格式
// 返回: string ofdgo格式标识, error 不支持或读取错误
func resolveInputFormat(input *ofdgo.Input, declared string) (string, error) {
	if format, ok := declaredDocumentFormat(declared); ok && format != "" {
		return format, nil
	}
	detected, err := ofdgo.DetectFormat(input)
	if err != nil {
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
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

// SaveToDirectory 将临时OFD安全落盘到已存在的目标目录，同名文件自动递增编号防覆盖
// 入参: srcPath 源临时OFD路径, dir 已存在的目标目录, jobName 原始作业名
// 返回: string 最终写入的文件路径, error 校验或写入错误
func SaveToDirectory(srcPath, dir, jobName string) (string, error) {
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
	base := SanitizeFileName(jobName)
	for index := 0; ; index++ {
		name := base + ".ofd"
		if index > 0 {
			name = fmt.Sprintf("%s (%d).ofd", base, index)
		}
		candidate := filepath.Join(targetDir, name)
		dst, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		copyErr := copyFileContents(srcPath, dst)
		closeErr := dst.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(candidate)
			if copyErr != nil {
				return "", copyErr
			}
			return "", closeErr
		}
		return candidate, nil
	}
}

// SaveToFile 通过同目录临时文件将临时OFD原子写入用户选定的目标文件路径
// 入参: srcPath 源临时OFD路径, targetPath 目标文件路径
// 返回: error 写入错误
func SaveToFile(srcPath, targetPath string) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, "ofdgo-save-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	copyErr := copyFileContents(srcPath, tmp)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// copyFileContents 将源文件内容复制到已打开的目标文件
// 入参: srcPath 源文件路径, dst 已打开的目标文件
// 返回: error 复制错误
func copyFileContents(srcPath string, dst *os.File) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	_, err = io.Copy(dst, src)
	return err
}
