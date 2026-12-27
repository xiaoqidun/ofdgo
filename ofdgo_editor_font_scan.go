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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// editorFontDocument 保存一个文档的字体声明与完整内容引用，不进入附件和签名封装
type editorFontDocument struct {
	reader         *Reader
	index          int
	files          map[string]*editorFontXML
	fonts          map[string]*editorFontDeclaration
	duplicateIDs   map[string]bool
	texts          map[string][]editorFontText
	fontCache      editorBindingFontCache
	fontReader     *Reader
	unsafe         bool
	hasCustomTags  bool
	nonTagUnsafe   bool
	customTagsSafe bool
	customTagFiles map[string]bool
	protectedReady bool
	protectedFiles map[string]bool
	allProtected   bool
}

// editorFontXML 保存字体声明及文字引用所在的XML
type editorFontXML struct {
	name string
	data []byte
}

// editorFontText 关联文字节点及其原始文件，按字体标识归集
type editorFontText struct {
	file *editorFontXML
	node *editorXML
}

// editorFontDeclaration 关联字体声明、所属资源文件及嵌入数据路径
type editorFontDeclaration struct {
	font     Font
	file     *editorFontXML
	node     *editorXML
	location string
}

// editorStreamResult 保存只读流式页面扫描的无副作用单项结果，支持并行扫描后按序归并
type editorStreamResult struct {
	handled      bool
	unsafe       bool
	links        []string
	cleanName    string
	localPageRes []string
	localRefs    []rawResourceRef
}

// scanEditorFonts 按标准内容路径扫描正文、模板、注解、复合图元、图案及文字裁剪
// 入参: ctx 取消上下文, reader 包快照, index 文档索引
// 返回: *editorFontDocument 字体引用, error 读取或结构错误
func scanEditorFonts(ctx context.Context, reader *Reader, index int) (*editorFontDocument, error) {
	return scanEditorFontFiles(ctx, reader, index, nil)
}

// scanEditorFontFiles 扫描字体与内容引用，按需复用当前文件的XML树，不额外保留节点树
// 入参: ctx 取消上下文, reader 包快照, index 文档索引, inspect 可选的文件节点访问器
// 返回: *editorFontDocument 字体引用, error 读取、结构或访问错误
func scanEditorFontFiles(ctx context.Context, reader *Reader, index int, inspect func(*editorFontXML, *editorXML) error) (*editorFontDocument, error) {
	return scanEditorFontFilesMode(ctx, reader, index, inspect, true, nil, nil)
}

// scanEditorFontFilesMode 按需保留文字节点及原文，只读流式扫描在多核可用时并行提取页面引用并按原入队顺序确定性归并
// 入参: ctx 取消上下文, reader 包快照, index 文档索引, inspect 可选的文件节点访问器, retain 是否保留编辑数据, stream 可选的无副作用只读流式访问器, merge 流式结果单线程归并回调
// 返回: *editorFontDocument 扫描结果, error 读取、结构或访问错误
func scanEditorFontFilesMode(ctx context.Context, reader *Reader, index int, inspect func(*editorFontXML, *editorXML) error, retain bool, stream func(context.Context, *editorFontXML) (editorStreamResult, error), merge func(editorStreamResult)) (*editorFontDocument, error) {
	scan := &editorFontDocument{reader: reader, index: index, files: make(map[string]*editorFontXML), fonts: make(map[string]*editorFontDeclaration), duplicateIDs: make(map[string]bool), texts: make(map[string][]editorFontText)}
	entry, err := reader.documentEntryContext(ctx, index)
	if err != nil {
		return nil, err
	}
	type scanTarget struct {
		name     string
		optional bool
	}
	queue := []scanTarget{{name: entry}}
	var customTagsSafeChecked, customTagsSafe bool
	processDOM := func(name string, data []byte) error {
		file := &editorFontXML{name: name, data: data}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return err
		}
		scan.files[name] = file
		base := ""
		var fileFonts map[string]bool
		if root.matchesOFD("Res") {
			base = root.attr("BaseLoc")
			fileFonts = make(map[string]bool)
		}
		var visit func(*editorXML) error
		visit = func(node *editorXML) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if classifyOFDNamespace(node.name.Space) == ofdXMLUnknown {
				scan.unsafe = true
				scan.nonTagUnsafe = true
				return nil
			}
			if node.matchesOFD("Attachments") || node.matchesOFD("Signatures") {
				return nil
			}
			switch node.name.Local {
			case "CustomTags", "Extensions", "ExtendData", "Data":
				if node.matchesOFD("CustomTags") {
					scan.hasCustomTags = true
					if !customTagsSafeChecked {
						var tagFiles map[string]bool
						if stream == nil {
							customTagsSafe, tagFiles, err = richTextTagsFontSafeTracked(ctx, reader, index)
						} else {
							customTagsSafe, tagFiles, err = customTagsResourceSafeTracked(ctx, reader, index)
						}
						if err != nil {
							return err
						}
						scan.customTagsSafe = customTagsSafe
						scan.customTagFiles = tagFiles
						customTagsSafeChecked = true
					}
					if customTagsSafe {
						return nil
					}
					scan.unsafe = true
					return nil
				}
				scan.unsafe = true
				scan.nonTagUnsafe = true
				return nil
			}
			for _, attr := range node.attrs {
				if attr.Name.Space != "" && attr.Name.Space != "xmlns" && attr.Name.Space != XMLNamespace {
					scan.unsafe = true
					scan.nonTagUnsafe = true
				}
			}
			if node.matchesOFD("Font") && node.parent != nil && node.parent.matchesOFD("Fonts") && root.matchesOFD("Res") {
				if node.childAt("FontFile", 1) != nil {
					return fmt.Errorf("multiple font files for %s", node.attr("ID"))
				}
				var font Font
				if err := xml.Unmarshal(data[node.start:node.end], &font); err != nil {
					return err
				}
				id := editorResourceID(font.ID)
				if id == "" || fileFonts[id] {
					return fmt.Errorf("missing or duplicate font ID %q", font.ID)
				}
				fileFonts[id] = true
				location := ""
				if font.FontFile != "" {
					location = resolveResourcePath(name, base, font.FontFile)
				}
				if scan.fonts[id] != nil {
					scan.duplicateIDs[id] = true
				} else {
					scan.fonts[id] = &editorFontDeclaration{font: font, file: file, node: node, location: location}
				}
			}
			if node.matchesOFD("TextObject") || node.matchesOFD("Text") && node.parent != nil && node.parent.matchesOFD("Area") {
				id := editorResourceID(node.attr("Font"))
				if retain {
					scan.texts[id] = append(scan.texts[id], editorFontText{file: file, node: node})
				}
				if id == "" {
					scan.unsafe = true
					scan.nonTagUnsafe = true
				}
			}
			value, optional := "", false
			switch node.name.Local {
			case "PublicRes", "DocumentRes", "PageRes":
				value = strings.TrimSpace(editorImportText(data, node))
			case "Annotations":
				value, optional = strings.TrimSpace(editorImportText(data, node)), true
			case "Page":
				if root.matchesOFD("Annotations") {
					value, optional = strings.TrimSpace(node.attr("FileLoc")), true
				} else {
					value = node.attr("BaseLoc")
				}
			case "TemplatePage", "CompositeGraphicUnit":
				value = node.attr("BaseLoc")
			case "PageAnnot":
				value, optional = strings.TrimSpace(node.attr("FileLoc")), true
			case "DrawParam":
				value = node.attr("Link")
			case "FileLoc":
				if node.parent != nil && node.parent.matchesOFD("Page") && root.matchesOFD("Annotations") {
					value, optional = strings.TrimSpace(editorImportText(data, node)), true
				}
			}
			if value != "" {
				queue = append(queue, scanTarget{name: resolveResourcePath(name, base, value), optional: optional})
			}
			for _, child := range node.children {
				if err := visit(child); err != nil {
					return err
				}
			}
			return nil
		}
		if err := visit(root); err != nil {
			return err
		}
		if inspect != nil {
			if err := inspect(file, root); err != nil {
				return err
			}
		}
		if !retain && !root.matchesOFD("Res") {
			file.data = nil
		}
		return nil
	}
	var parallelWorkers []*Reader
	parallelDisabled := false
	defer func() {
		for _, w := range parallelWorkers {
			_ = w.Close()
		}
	}()
	maxWorkers := 1
	if !retain && stream != nil && reader.DocumentIndex() == index {
		runCtx := ctx
		if reader.runtime != nil {
			runCtx = reader.runtime.context(ctx)
		}
		maxWorkers = conversionWorkers(runCtx)
		if reader.runtime != nil && ctx.Value(conversionPoolKey{}) == nil {
			if limit := reader.runtime.parallelism(); limit > 0 && limit < maxWorkers {
				maxWorkers = limit
			}
		}
	}
	for len(queue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !retain && stream != nil && maxWorkers > 1 && !parallelDisabled && len(queue) >= 8 {
			batchCap := min(len(queue), 4096)
			batch := make([]scanTarget, 0, batchCap)
			inBatch := make(map[string]bool, batchCap)
			consumed := 0
			for consumed < len(queue) && len(batch) < batchCap {
				t := queue[consumed]
				if scan.files[t.name] != nil {
					consumed++
					continue
				}
				if prevOpt, dup := inBatch[t.name]; dup {
					if prevOpt && !t.optional {
						break
					}
					consumed++
					continue
				}
				inBatch[t.name] = t.optional
				batch = append(batch, t)
				consumed++
			}
			if len(batch) >= 8 {
				workers := min(maxWorkers, max(1, len(batch)/4))
				if workers > 1 && len(parallelWorkers) < workers {
					for len(parallelWorkers) < workers {
						w, forkErr := reader.Fork(ctx)
						if forkErr != nil {
							if ctx.Err() != nil {
								return nil, ctx.Err()
							}
							parallelDisabled = true
							break
						}
						parallelWorkers = append(parallelWorkers, w)
					}
				}
				if !parallelDisabled && len(parallelWorkers) >= 2 {
					queue = queue[consumed:]
					activeWorkers := min(workers, len(parallelWorkers))
					type batchOut struct {
						res    editorStreamResult
						data   []byte
						err    error
						notExt bool
					}
					outs := make([]batchOut, len(batch))
					chunkSize := max(1, min(16, len(batch)/(activeWorkers*4)))
					batchCtx, cancel := context.WithCancel(ctx)
					var next atomic.Int64
					var wg sync.WaitGroup
					for wi := 0; wi < activeWorkers; wi++ {
						wg.Add(1)
						go func(wr *Reader) {
							defer wg.Done()
							for {
								if batchCtx.Err() != nil {
									return
								}
								start := int(next.Add(int64(chunkSize))) - chunkSize
								if start >= len(batch) {
									return
								}
								end := min(start+chunkSize, len(batch))
								for pos := start; pos < end; pos++ {
									if batchCtx.Err() != nil {
										return
									}
									target := batch[pos]
									data, release, readErr := wr.readFileViewPooledContext(batchCtx, target.name)
									if readErr != nil {
										if target.optional && errors.Is(readErr, os.ErrNotExist) {
											outs[pos].notExt = true
											continue
										}
										outs[pos].err = readErr
										cancel()
										return
									}
									res, streamErr := stream(batchCtx, &editorFontXML{name: target.name, data: data})
									if streamErr != nil {
										release()
										outs[pos].err = streamErr
										cancel()
										return
									}
									if res.handled {
										release()
										outs[pos].res = res
										continue
									}
									outs[pos].data = slices.Clone(data)
									release()
								}
							}
						}(parallelWorkers[wi])
					}
					wg.Wait()
					cancel()
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					var canceledErr error
					for _, out := range outs {
						if out.err != nil {
							if errors.Is(out.err, context.Canceled) {
								if canceledErr == nil {
									canceledErr = out.err
								}
								continue
							}
							return nil, out.err
						}
					}
					if canceledErr != nil {
						return nil, canceledErr
					}
					for pos, target := range batch {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						out := outs[pos]
						if out.notExt {
							continue
						}
						if out.err != nil {
							return nil, out.err
						}
						if scan.files[target.name] != nil {
							continue
						}
						if out.res.handled {
							scan.files[target.name] = &editorFontXML{name: target.name}
							scan.unsafe = scan.unsafe || out.res.unsafe
							if merge != nil {
								merge(out.res)
							}
							for _, link := range out.res.links {
								queue = append(queue, scanTarget{name: link})
							}
							continue
						}
						if err := processDOM(target.name, out.data); err != nil {
							return nil, err
						}
					}
					continue
				}
			}
		}
		target := queue[0]
		queue = queue[1:]
		name := target.name
		if scan.files[name] != nil {
			continue
		}
		if !retain && stream != nil {
			data, release, readErr := reader.readFileViewPooledContext(ctx, name)
			if readErr != nil {
				if target.optional && errors.Is(readErr, os.ErrNotExist) {
					continue
				}
				return nil, readErr
			}
			res, streamErr := stream(ctx, &editorFontXML{name: name, data: data})
			if streamErr != nil {
				release()
				return nil, streamErr
			}
			if res.handled {
				release()
				scan.files[name] = &editorFontXML{name: name}
				scan.unsafe = scan.unsafe || res.unsafe
				if merge != nil {
					merge(res)
				}
				for _, link := range res.links {
					queue = append(queue, scanTarget{name: link})
				}
				continue
			}
			cloned := slices.Clone(data)
			release()
			if err := processDOM(name, cloned); err != nil {
				return nil, err
			}
			continue
		}
		data, err := reader.readFileViewContext(ctx, name)
		if err != nil {
			if target.optional && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if err := processDOM(name, data); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return scan, nil
}

// editorFontXMLText 编码资源路径文本，不改变包内名称
// 入参: value 原始文本
// 返回: []byte XML文本
func editorFontXMLText(value string) []byte {
	var data bytes.Buffer
	_ = xml.EscapeText(&data, []byte(value))
	return data.Bytes()
}

// editorDocumentViewContext 打开目标文档阅读视图，访问当前文档时继承所选版本
// 入参: ctx 取消上下文, reader 包阅读器, index 文档索引
// 返回: *Reader 文档视图, error 读取或取消错误
func editorDocumentViewContext(ctx context.Context, reader *Reader, index int) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if index != reader.DocumentIndex() {
		return reader.DocumentContext(ctx, index)
	}
	next := &Reader{
		path:            reader.path,
		zip:             reader.zip,
		fastZip:         reader.fastZip,
		encrypted:       reader.encryptedSource(),
		sourceFile:      reader.sourceFile,
		archiveID:       reader.archiveID,
		files:           reader.files,
		encryption:      reader.encryption,
		documentIndex:   index,
		selectedVersion: cloneEditorData(reader.selectedVersion),
		runtime:         reader.runtime,
		pageReady:       reader.pageReady,
		pdfDestinations: reader.pdfDestinations.clone(),
		compatibility:   reader.compatibility,
		archiveLower:    reader.archiveLower,
	}
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	if _, err := next.docContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	next.bindEncryptionHold()
	return next, nil
}

// customTagsResourceSafeTracked 零建树单遍流式校验自定义标引资源安全性并收集涉及的标引文件路径
// 入参: ctx 取消上下文, reader 包阅读器, index 文档索引
// 返回: bool 是否满足已知命名空间资源引用完整性, map[string]bool 涉及的标引包内路径集合, error 读取或取消错误
func customTagsResourceSafeTracked(ctx context.Context, reader *Reader, index int) (bool, map[string]bool, error) {
	view, err := editorDocumentViewContext(ctx, reader, index)
	if err != nil {
		return false, nil, err
	}
	defer view.Close()
	tags, err := view.CustomTagsContext(ctx)
	if err != nil {
		return false, nil, err
	}
	var tagFiles map[string]bool
	recordFile := func(loc string) {
		if strings.TrimSpace(loc) == "" {
			return
		}
		if tagFiles == nil {
			tagFiles = make(map[string]bool, len(tags)+1)
		}
		resolved := view.ResPath(loc)
		tagFiles[resolved] = true
		if actual := view.resolvePackagePath(resolved); actual != "" {
			tagFiles[actual] = true
		}
	}
	if doc, docErr := view.docContext(ctx); docErr == nil && doc != nil && strings.TrimSpace(doc.CustomTags.Path) != "" {
		recordFile(doc.CustomTags.Path)
	}
	for _, tag := range tags {
		if err := ctx.Err(); err != nil {
			return false, tagFiles, err
		}
		recordFile(tag.FileLoc)
		if tag.SchemaLoc != "" {
			recordFile(tag.SchemaLoc)
		}
		if strings.TrimSpace(tag.FileLoc) == "" || !isKnownResourceSafeTagMeta(tag) {
			return false, tagFiles, nil
		}
		if tag.SchemaLoc != "" {
			schemaFile, err := view.openFile(view.ResPath(tag.SchemaLoc))
			if err != nil {
				return false, tagFiles, nil
			}
			_ = schemaFile.Close()
		}
		data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
		if err != nil {
			return false, tagFiles, ctx.Err()
		}
		safe, err := verifyStructureStream(ctx, data, tag, structureVerifyKnownResource)
		if err != nil {
			return false, tagFiles, ctx.Err()
		}
		if !safe {
			return false, tagFiles, nil
		}
	}
	return true, tagFiles, ctx.Err()
}

// fontCleanupDirectory 检查SFNT表目录或字体集合索引，不读取字形数据
// 入参: input 文件流, size 文件长度
// 返回: bool 是否具有有效目录, error 读取错误
func fontCleanupDirectory(input io.Reader, size uint64) (bool, error) {
	var header [12]byte
	if _, err := io.ReadFull(input, header[:]); err != nil {
		return false, err
	}
	if size < uint64(len(header)) {
		return false, nil
	}
	if string(header[:4]) == "ttcf" {
		version := binary.BigEndian.Uint32(header[4:])
		count := uint64(binary.BigEndian.Uint32(header[8:]))
		if version != 0x00010000 && version != 0x00020000 || count == 0 || count > (size-12)/4 {
			return false, nil
		}
		end := 12 + count*4
		if version == 0x00020000 {
			end += 12
		}
		var entry [4]byte
		for range count {
			if _, err := io.ReadFull(input, entry[:]); err != nil {
				return false, err
			}
			offset := uint64(binary.BigEndian.Uint32(entry[:]))
			if offset < end || offset > size-12 {
				return false, nil
			}
		}
		return true, nil
	}
	switch string(header[:4]) {
	case "\x00\x01\x00\x00", "OTTO", "true":
	default:
		return false, nil
	}
	count := uint64(binary.BigEndian.Uint16(header[4:]))
	if count == 0 || count > (size-12)/16 {
		return false, nil
	}
	end := 12 + count*16
	seen := make(map[uint32]bool, count)
	var entry [16]byte
	for range count {
		if _, err := io.ReadFull(input, entry[:]); err != nil {
			return false, err
		}
		tag := binary.BigEndian.Uint32(entry[:])
		offset := uint64(binary.BigEndian.Uint32(entry[8:]))
		length := uint64(binary.BigEndian.Uint32(entry[12:]))
		if seen[tag] || offset < end || offset > size || length > size-offset {
			return false, nil
		}
		seen[tag] = true
	}
	return true, nil
}

// isNonFontCleanupExt 判断扩展名是否属于明显的XML或媒体非字体文件，免去无效开流探头
// 入参: name 包内路径
// 返回: bool 是否可跳过字体头探测
func isNonFontCleanupExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".xml", ".png", ".jpg", ".jpeg", ".gif", ".bmp", ".tif", ".tiff", ".jp2", ".j2k", ".jb2", ".jbig2", ".jxr", ".wdp", ".hdp", ".jxl", ".webp", ".icc", ".icm", ".esl", ".pdf", ".svg", ".txt", ".json":
		return true
	}
	return false
}

// apply 隔离其他文档及版本的共享文件，提交字体修改和路径引用
// 入参: ctx 取消上下文, changes 按原文件路径保存的修改
// 返回: error 引用扫描或XML修改错误
func (s *editorFontDocument) apply(ctx context.Context, changes map[string][]byte) error {
	view := s.reader.detachedCopy()
	defer view.releaseZipScratch()
	if s.index != view.documentIndex {
		view.selectedVersion = nil
	}
	view.documentIndex = s.index
	view.documentRoot, view.versionInfo = "", nil
	parts, err := view.versionChanges(ctx, changes)
	if err != nil {
		return err
	}
	next := s.reader.detachedCopy()
	next.files = maps.Clone(next.files)
	if next.files == nil {
		next.files = make(map[string][]byte)
	}
	for name, data := range parts {
		next.files[next.resolvePackagePath(name)] = data
	}
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return err
	}
	if err := ctx.Err(); err != nil {
		next.releaseZipScratch()
		return err
	}
	s.reader.releaseZipScratch()
	next.releaseZipScratch()
	*s.reader = *next
	return nil
}

// release 释放字体扫描文档持有的临时字体解析阅读器解压缓冲
func (s *editorFontDocument) release() {
	if s == nil || s.fontReader == nil {
		return
	}
	s.fontReader.releaseZipScratch()
	s.fontReader = nil
}

// compactPackageFonts 清理无引用字体，补齐多文档及历史版本的字体裁剪，不修改编辑器快照
// 入参: ctx 取消上下文, parts 输出修改, removed 待删除条目, generated 本次编码的页面引用
// 返回: error 读取、结构或取消错误
func (e *Editor) compactPackageFonts(ctx context.Context, parts map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences) error {
	return e.compactPackageFontsWithConverged(ctx, parts, removed, generated, nil, false)
}

// compactPackageFontsWithConverged 清理无引用字体并按已收敛哈希集补齐多文档及历史版本的字体裁剪
// 入参: ctx 取消上下文, parts 输出修改, removed 待删除条目, generated 本次编码的页面引用, compressedFonts 已在压缩阶段成功裁剪的字体哈希, forceMultiDoc 多文档压缩回退后是否强制执行字体裁剪
// 返回: error 读取、结构或取消错误
func (e *Editor) compactPackageFontsWithConverged(ctx context.Context, parts map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences, compressedFonts map[[32]byte]bool, forceMultiDoc bool) error {
	reader := e.source.reader
	versioned := reader.packageVersioned()
	if !versioned {
		if reader.DocumentCount() <= 1 || e.backends.FontResources == nil || !forceMultiDoc && e.output != nil && e.output.options.Mode != CompressionUnchanged {
			return nil
		}
	}
	protectedDocs, protectedFiles, protected, err := e.outputProtection(ctx, reader)
	if err != nil || protected {
		return err
	}
	if versioned {
		preserved, err := reader.versionPreservedFiles(ctx)
		if err != nil {
			return err
		}
		if len(preserved) != 0 {
			merged := maps.Clone(protectedFiles)
			if merged == nil {
				merged = make(map[string]bool, len(preserved))
			}
			for name := range preserved {
				merged[cleanPackagePath(name)] = true
			}
			protectedFiles = merged
		}
	}
	resources := e.runtime
	if resources == nil {
		resources = reader.runtime
	}
	view := &Reader{zip: reader.zip, fastZip: reader.fastZip, encrypted: reader.encryptedSource(), sourceFile: reader.sourceFile, files: maps.Clone(reader.files), deleted: maps.Clone(reader.currentDeleted()), documentIndex: reader.documentIndex, selectedVersion: cloneEditorData(reader.selectedVersion), runtime: resources, compatibility: reader.compatibility}
	defer view.releaseZipScratch()
	if view.files == nil {
		view.files = make(map[string][]byte)
	}
	if len(removed) != 0 {
		for name := range view.files {
			if removed[cleanPackagePath(name)] {
				delete(view.files, name)
			}
		}
		if view.fastZip != nil && view.zip == nil {
			view.markPackageFilesDeleted(removed)
		} else if view.zip != nil {
			pruneReaderZip(view, func(file *zip.File) bool { return !removed[cleanPackagePath(file.Name)] })
		}
		if src := view.encryptedSource(); src != nil {
			view.setEncryptedSource(src.omit(removed))
		}
	}
	var stagedRaw map[string][]byte
	stagedSkipped := make(map[string]*editorStagedPage)
	for name, data := range parts {
		if data != nil {
			view.files[name] = data
			continue
		}
		if staged := generated[name].staged; staged != nil {
			stagedSkipped[name] = staged
		}
	}
	if err := view.initRootContext(ctx); err != nil {
		return err
	}
	data, err := view.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	candidates, seen := make(map[string]bool), make(map[string]bool)
	docIndex := 0
	for _, body := range root.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !body.matchesOFD("DocBody") {
			continue
		}
		currentDoc := docIndex
		docIndex++
		if protectedDocs[currentDoc] {
			continue
		}
		versions, err := parseVersionEntries(ctx, body)
		if err != nil {
			return err
		}
		for _, entry := range versions {
			version, err := view.readDocumentVersionContext(ctx, entry.ID, entry.Location)
			if err != nil {
				return fmt.Errorf("version %s: %w", entry.ID, err)
			}
			for _, file := range version.Files {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := view.resolvePackagePath(file.Location)
				if seen[name] || removed[name] || protectedFiles[cleanPackagePath(name)] {
					continue
				}
				seen[name] = true
				if stagedSkipped[name] != nil {
					continue
				}
				candidate, err := view.fontCleanupCandidate(ctx, name)
				if err != nil {
					return err
				}
				if candidate {
					candidates[name] = true
				}
			}
		}
	}
	if len(candidates) > 0 {
		for name, staged := range stagedSkipped {
			ref := generated[name].refs
			needsLoad := ref == nil
			if !needsLoad {
				for cand := range candidates {
					if ref.files[cand] {
						needsLoad = true
						break
					}
				}
			}
			if !needsLoad {
				continue
			}
			input := imageInput{ReadCloser: staged.open(), ctx: ctx}
			raw, readErr := io.ReadAll(input)
			_ = input.Close()
			if readErr != nil {
				return readErr
			}
			view.files[name] = raw
			if stagedRaw == nil {
				stagedRaw = make(map[string][]byte)
			}
			stagedRaw[name] = raw
		}
		if err := pruneUnreferencedFiles(ctx, view, slices.Collect(maps.Keys(candidates))...); err != nil {
			return err
		}
	}
	if err := e.subsetPackageFonts(ctx, view, parts, removed, generated, protectedFiles, compressedFonts); err != nil {
		return err
	}
	for name, data := range view.files {
		if protectedFiles[cleanPackagePath(name)] {
			continue
		}
		if raw, wasStaged := stagedRaw[name]; wasStaged && bytes.Equal(raw, data) {
			continue
		}
		if original, ok := reader.files[name]; !ok || !bytes.Equal(original, data) {
			parts[name] = data
		}
	}
	for name := range candidates {
		if protectedFiles[cleanPackagePath(name)] {
			continue
		}
		if !view.hasPackageFile(name) {
			removed[name] = true
			delete(parts, name)
		}
	}
	return nil
}

// subsetPackageFonts 按文档作用域收集用字，复用引用缓存并跳过已裁剪收敛及受签章保护字体
// 入参: ctx 取消上下文, view 独立输出快照, parts 前序输出改动, removed 待删除条目, generated 本次编码的页面引用, protectedFiles 受签章保护的文件路径, compressedFonts 压缩阶段已裁剪收敛的字体哈希
// 返回: error 读取、裁剪或取消错误
func (e *Editor) subsetPackageFonts(ctx context.Context, view *Reader, parts map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences, protectedFiles map[string]bool, compressedFonts map[[32]byte]bool) error {
	if e.backends.FontResources == nil {
		return nil
	}
	names := maps.Clone(view.ensureFileNames())
	for name := range removed {
		delete(names, name)
	}
	progress := editorProgress(e.OnWriteProgress)
	var refs *editorResourceRefs
	var resources []string
	var references map[string]*editorResourceRefs
	var safe bool
	var err error
	if e.output != nil && (e.output.references != nil || e.output.scan != nil) {
		refs, resources, references, safe, err = e.scanOutputResourcesSnapshot(ctx, e.source.reader, view.files, generated, names, progress, true)
	} else {
		refs, resources, references, safe, err = scanEditorResources(ctx, view, view.files, generated, names, progress, true)
	}
	if err != nil || !safe || refs.fontUnsafe {
		return err
	}
	scoped, err := resourceReferenceScopes(ctx, refs.documents, resources, references, "")
	if err != nil || scoped == nil {
		return err
	}
	actual, lower, ok := buildOutputPathIndex(names, view.compatibility.IgnorePathCase)
	if !ok {
		return nil
	}
	read := func(name string) ([]byte, error) { return view.readFileViewContext(ctx, name) }
	usage, err := resourceFontUsageWithResolver(ctx, resources, scoped, read, func(p string) string { return resolveOutputPath(actual, lower, p) })
	if err != nil {
		return err
	}
	markUnsafe := func(name string) {
		if font := usage[resolveOutputPath(actual, lower, name)]; font != nil {
			font.unsafe = true
		}
		if font := usage[name]; font != nil {
			font.unsafe = true
		}
	}
	for _, source := range references {
		for name := range source.files {
			if !source.versions[name] {
				markUnsafe(name)
			}
		}
		for _, definition := range source.definitions {
			for name := range definition.files {
				markUnsafe(name)
			}
		}
	}
	convergedFast := make(map[[16]byte]bool)
	for _, resource := range e.resources {
		if resource.subset != nil && len(resource.subset.data) != 0 {
			convergedFast[pdfFastHash128(resource.subset.data)] = true
		}
	}
	var cache editorSourceFontCache
	orderedNames := slices.Sorted(maps.Keys(usage))
	type packageFontEntry struct {
		name  string
		key   editorSourceFontKey
		data  []byte
		usage *editorFontUsage
	}
	entries := make([]packageFontEntry, 0, len(orderedNames))
	tasks := make([]editorSourceFontTask, 0, len(orderedNames))
	seenKeys := make(map[editorSourceFontKey]bool, len(orderedNames))
	for index, name := range orderedNames {
		if err := progress.report("fonts", index, len(usage)); err != nil {
			return err
		}
		if usage[name].unsafe || protectedFiles[cleanPackagePath(name)] || len(usage[name].chars)+len(usage[name].glyphs) == 0 {
			continue
		}
		data, err := read(name)
		if err != nil {
			return err
		}
		key, characters, glyphs := buildEditorSourceFontKey(data, usage[name])
		if convergedFast[key.source] || (len(compressedFonts) != 0 && compressedFonts[sha256.Sum256(data)]) {
			continue
		}
		entries = append(entries, packageFontEntry{name: name, key: key, data: data, usage: usage[name]})
		if !seenKeys[key] {
			seenKeys[key] = true
			tasks = append(tasks, editorSourceFontTask{name: name, key: key, data: data, characters: characters, glyphs: glyphs})
		}
	}
	taskErrs, err := cache.prepareBatch(ctx, e.backends.FontResources, tasks)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if taskErr := taskErrs[entry.key]; taskErr != nil {
			return taskErr
		}
		subset, err := cache.subset(ctx, e.backends.FontResources, entry.data, entry.usage)
		if err != nil {
			return err
		}
		if subset != nil {
			view.files[entry.name] = subset
		}
	}
	if err := progress.report("fonts", len(usage), len(usage)); err != nil {
		return err
	}
	return ctx.Err()
}

// fontCleanupCandidate 检查字体目录与文件范围，按扩展名跳过明显非字体后仅将可识别字体交给引用清理流程
// 入参: ctx 取消上下文, name 包内文件路径
// 返回: bool 是否为候选字体, error 读取或取消错误
func (r *Reader) fontCleanupCandidate(ctx context.Context, name string) (bool, error) {
	if isNonFontCleanupExt(name) {
		return false, ctx.Err()
	}
	input, err := r.openFile(name)
	if err != nil {
		return false, err
	}
	defer input.Close()
	var size uint64
	actual := r.resolvePackagePath(name)
	if data, ok := r.files[actual]; ok {
		size = uint64(len(data))
	} else if entrySize, ok := r.archiveUncompressedSize(actual); ok {
		size = entrySize
	} else if src := r.encryptedSource(); src != nil {
		if entrySize, ok := src.size(actual); ok {
			size = entrySize
		}
	}
	candidate, err := fontCleanupDirectory(imageInput{ReadCloser: input, ctx: ctx}, size)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	if canceled := ctx.Err(); canceled != nil {
		return false, canceled
	}
	return candidate, err
}
