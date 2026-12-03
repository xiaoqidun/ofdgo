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
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
)

// BatchConvertItem 描述批量转换中的单个输入与独立输出目标
// Target与Writer二选一；使用PageOutput时两者均可为nil，同时提供时返回错误
// Options为非nil时覆盖BatchConvertOptions.Base中的对应项，未设置字段沿用批次共享配置
type BatchConvertItem struct {
	Name    string
	Input   *Input
	Target  Output
	Writer  io.Writer
	Options *ConvertOptions
}

// BatchConvertOptions 配置批量文档转换的共享资源、调度池、并发度、失败策略与完成回调
// Resources与Pool优先于Base中的对应配置，未指定时自动在批次内创建并共享，确保缓存与多核调度统一受控
// Concurrency为0时按共享调度池并行度自动确定；并发模式下共享的自定义后端与Base回调须支持并发调用
// ContinueOnError为false时遇首个失败立即取消其余未完成任务
// OnItemDone按任务完成顺序在主Goroutine串行触发，返回错误时立即终止批次
type BatchConvertOptions struct {
	Base            ConvertOptions
	Resources       *Resources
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

// ConvertBatch 并发执行多文件文档转换，在批次内自动共享Resources、ConversionPool与字体来源
// ContinueOnError为true时继续执行其余项并在对应结果的Err字段记录失败，仅在Context取消或回调出错时返回非空错误
// ContinueOnError为false时首个单项失败立即取消剩余任务并返回该错误，结果切片仍保留已结束任务明细
// 入参: ctx 取消Context, items 待转换任务列表, options 批量转换选项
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
	sharedResources := options.Resources
	if sharedResources == nil {
		sharedResources = options.Base.Resources
	}
	if sharedResources == nil {
		sharedResources = baseReaderOpts.resources
	}
	sharedPool := options.Pool
	if sharedPool == nil {
		sharedPool = options.Base.Pool
	}
	if sharedResources == nil {
		var err error
		sharedResources, err = NewResources(ResourceOptions{})
		if err != nil {
			return nil, err
		}
	}
	if sharedPool == nil {
		sharedPool = sharedResources.pool
	}
	concurrency := options.Concurrency
	if concurrency == 0 {
		concurrency = sharedPool.Parallelism()
	}
	workers := min(len(items), max(1, concurrency))
	runItem := func(runCtx context.Context, idx int, item BatchConvertItem) BatchConvertResult {
		res := BatchConvertResult{Index: idx, Name: item.Name}
		if item.Target != nil && item.Writer != nil {
			res.Err = fmt.Errorf("batch item %d specifies both Target and Writer", idx)
			return res
		}
		itemOpts := mergeBatchItemOptions(options.Base, item.Options, sharedResources, sharedPool, options.FontDirs, options.FontFS)
		defer func() {
			if itemOpts.Credentials != nil {
				clear(itemOpts.Credentials.Password)
			}
		}()
		if item.Target != nil {
			res.Report, res.Err = ConvertToOutput(runCtx, item.Input, item.Target, itemOpts)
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

// mergeBatchItemOptions 合并批次基准配置、单项覆盖配置与共享资源调度及字体源
// 入参: base 批次默认选项, override 单项覆盖选项，可为nil, resources 共享资源池, pool 共享调度器, fontDirs 共享字体目录, fontFS 共享字体文件系统
// 返回: ConvertOptions 独立无共享切片的单任务转换选项
func mergeBatchItemOptions(base ConvertOptions, override *ConvertOptions, resources *Resources, pool *ConversionPool, fontDirs []string, fontFS []fs.FS) ConvertOptions {
	opts := base
	opts.Resources = resources
	opts.Pool = pool
	opts.Pages = slices.Clone(base.Pages)
	opts.ReaderOptions = slices.Clone(base.ReaderOptions)
	opts.RendererOptions = slices.Clone(base.RendererOptions)
	if base.Credentials != nil {
		cred := *base.Credentials
		cred.Password = slices.Clone(cred.Password)
		cred.Certificate = slices.Clone(cred.Certificate)
		opts.Credentials = &cred
	}
	if override != nil {
		item := *override
		if item.Resources != nil {
			opts.Resources = item.Resources
		}
		if item.Input != "" {
			opts.Input = item.Input
		}
		if item.Format != "" {
			opts.Format = item.Format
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
		if item.RasterDPI != 0 {
			opts.RasterDPI = item.RasterDPI
		}
		if item.Credentials != nil {
			cred := *item.Credentials
			cred.Password = slices.Clone(cred.Password)
			cred.Certificate = slices.Clone(cred.Certificate)
			opts.Credentials = &cred
			opts.PasswordUTF8 = item.PasswordUTF8
		} else if item.PasswordUTF8 {
			opts.PasswordUTF8 = true
		}
		if item.Pool != nil {
			opts.Pool = item.Pool
		}
		if item.Compression != (CompressionOptions{}) {
			opts.Compression = item.Compression
		}
		if item.Compatibility != (CompatibilityOptions{}) {
			opts.Compatibility = item.Compatibility
		}
		if item.Fonts != FontKeep {
			opts.Fonts = item.Fonts
		} else if item.Format != "" && opts.Fonts != FontKeep {
			target := strings.ToLower(strings.TrimSpace(item.Format))
			if target == "openxps" {
				target = "oxps"
			}
			isXPS := target == "xps" || target == "oxps"
			if target != "ofd" && !(opts.Fonts == FontSubset && isXPS) {
				opts.Fonts = FontKeep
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
