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

package ofdgo

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/cipher"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
)

// editorStagedFileThreshold 定义大图重压结果直写临时暂存文件以释放堆内存的字节门槛
const editorStagedFileThreshold = 1 << 20

// editorStagedPage 保存单次写出的预压缩页面或落盘大图暂存文件及校验值，不持有未压缩大缓冲
type editorStagedPage struct {
	data     []byte
	filePath string
	key      []byte
	nonce    [8]byte
	block    cipher.Block
	method   uint16
	size     uint64
	compSize uint64
	checksum uint32
}

// editorPageStager 复用单次保存的页面压缩器，不跨文档共享状态
type editorPageStager struct {
	compressor *gfxgo.FlateWriter
}

// editorPageEncoding 同步统计编码字节及CRC，保留实际写入错误
type editorPageEncoding struct {
	writer   io.Writer
	size     uint64
	checksum uint32
}

// stagedCTRFileReader 对SM4-CTR加密落盘的暂存文件提供流式解密读取并在关闭时释放文件描述符
type stagedCTRFileReader struct {
	file   *os.File
	block  cipher.Block
	nonce  [8]byte
	offset int64
}

// stagedFlateFileReader 包装落盘压缩文件的流式解压读取器并在关闭时释放底层流
type stagedFlateFileReader struct {
	base   io.Closer
	reader io.ReadCloser
}

// errReadCloser 将延迟打开错误显式传递给流式读取方，避免静默返回空EOF
type errReadCloser struct {
	err error
}

// newEditorStagedFile 将重压后的大媒体资源直写临时暂存文件以释放堆内存，敏感模式下以SM4-CTR密流落盘
// 入参: data 已编码资源字节, method ZIP存储方式, encrypt 是否加密落盘
// 返回: *editorStagedPage 暂存文件句柄, error 创建或写入错误
func newEditorStagedFile(data []byte, method uint16, encrypt bool) (*editorStagedPage, error) {
	return spillStagedBytes(data, method, uint64(len(data)), crc32.ChecksumIEEE(data), encrypt)
}

// cleanupStagedFiles 批量清理本次写出生成的落盘暂存文件
// 入参: generated 生成条目引用表
func cleanupStagedFiles(generated map[string]editorGeneratedReferences) {
	for _, entry := range generated {
		if entry.staged != nil {
			entry.staged.cleanup()
		}
	}
}

// protectedOutputPath 判断包内路径是否命中签章保护集合，兼容大小写条目名
// 入参: reader 原包阅读器, name 包内路径, protectedFiles 受保护文件路径集合
// 返回: bool 是否受签章保护
func protectedOutputPath(reader *Reader, name string, protectedFiles map[string]bool) bool {
	if len(protectedFiles) == 0 {
		return false
	}
	clean := cleanPackagePath(name)
	if protectedFiles[clean] {
		return true
	}
	if reader != nil {
		return protectedFiles[reader.resolvePackagePath(clean)]
	}
	return false
}

// hasOutputChange 判断压缩步骤是否新增、改写或移除了输出条目
// 入参: beforeParts 压缩前条目, beforeRemoved 压缩前删除集, parts 压缩后条目, removed 压缩后删除集
// 返回: bool 是否产生压缩差量
func hasOutputChange(beforeParts map[string][]byte, beforeRemoved map[string]bool, parts map[string][]byte, removed map[string]bool) bool {
	if len(parts) != len(beforeParts) || len(removed) != len(beforeRemoved) {
		return true
	}
	for name, data := range parts {
		prev, existed := beforeParts[name]
		if !existed || !sameByteSlice(prev, data) {
			return true
		}
	}
	for name := range removed {
		if !beforeRemoved[name] {
			return true
		}
	}
	return false
}

// compressedTouchesProtected 判断压缩及隔离增量是否新增修改或删除了压缩前未改动的受保护文件
// 入参: reader 原包阅读器, beforeParts 压缩前条目, beforeRemoved 压缩前删除集, afterParts 隔离后条目, afterRemoved 隔离后删除集, placeholders 自产页占位集, protectedFiles 受保护文件路径
// 返回: bool 是否触碰受签章保护文件
func compressedTouchesProtected(reader *Reader, beforeParts map[string][]byte, beforeRemoved map[string]bool, afterParts map[string][]byte, afterRemoved map[string]bool, placeholders map[string]bool, protectedFiles map[string]bool) bool {
	if len(protectedFiles) == 0 {
		return false
	}
	for name, data := range afterParts {
		if placeholders[name] && data == nil {
			continue
		}
		if _, existed := beforeParts[name]; existed {
			continue
		}
		if protectedOutputPath(reader, name, protectedFiles) {
			return true
		}
	}
	for name := range afterRemoved {
		if beforeRemoved[name] {
			continue
		}
		if protectedOutputPath(reader, name, protectedFiles) {
			return true
		}
	}
	return false
}

// Read 返回暂存文件打开阶段捕获的错误
// 入参: _ 忽略目标缓冲
// 返回: int 恒为0, error 原始打开错误
func (r *errReadCloser) Read([]byte) (int, error) {
	return 0, r.err
}

// Close 实现io.Closer接口且无需释放额外资源
// 返回: error 恒为nil
func (r *errReadCloser) Close() error {
	return nil
}

// disallowPlaintextSpill 判断当前编辑会话或写出任务是否禁止任何明文临时文件落盘
// 返回: bool 是否必须加密落盘
func (e *Editor) disallowPlaintextSpill() bool {
	if e == nil {
		return false
	}
	if e.encryption != nil {
		return true
	}
	if e.output != nil && e.output.noPlaintextSpill {
		return true
	}
	return e.source != nil && e.source.reader != nil && e.source.reader.encryption != nil
}

// sourceParts 准备编辑或归档条目，仅在最终归档或导出时同步普通文字排版标引
// 入参: ctx 取消上下文, progress 进度回调, generated 本次页面及引用, stage 是否压缩暂存, syncText 是否同步普通文字标引
// 返回: map[string][]byte 输出条目, map[string]bool 已淘汰的旧标引路径, error 编码错误
func (e *Editor) sourceParts(ctx context.Context, progress editorProgress, generated map[string]editorGeneratedReferences, stage, syncText bool) (map[string][]byte, map[string]bool, error) {
	parts, retired, _, err := e.sourcePartsWithRemaps(ctx, progress, generated, stage, syncText)
	return parts, retired, err
}

// sourcePartsWithRemaps 准备编辑或归档条目，同时返回多版本删页产生的签名路径替换映射
// 入参: ctx 取消上下文, progress 进度回调, generated 本次页面及引用, stage 是否压缩暂存, syncText 是否同步普通文字标引
// 返回: map[string][]byte 输出条目, map[string]bool 已淘汰路径, map[string]string 签名路径替换映射, error 编码错误
func (e *Editor) sourcePartsWithRemaps(ctx context.Context, progress editorProgress, generated map[string]editorGeneratedReferences, stage, syncText bool) (map[string][]byte, map[string]bool, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	progress = progress.withContext(ctx)
	parts := make(map[string][]byte)
	var stager editorPageStager
	defer stager.release()
	source := e.source
	reader := source.reader
	pageRefs := make([]Page, len(e.pages))
	keptSource := make(map[string]bool, len(e.pages))
	originalCount := 0
	var preStaged []*editorStagedPage
	var preScans []*editorReferenceScan
	if stage && generated != nil && conversionWorkers(ctx) > 1 {
		var batchIdx []int
		var batchNames []string
		var batchBounds []bool
		for i, page := range e.pages {
			if source.page(page.ID) == nil && !e.sourcePagePreserved(page) {
				batchIdx = append(batchIdx, i)
				batchNames = append(batchNames, e.packageName(packagePagePath("", page.ID)))
				batchBounds = append(batchBounds, len(source.structureObjects[editorResourceID(page.ID)]) != 0)
			}
		}
		if len(batchIdx) >= ofdParallelPageMinCount {
			preStaged = make([]*editorStagedPage, len(e.pages))
			preScans = make([]*editorReferenceScan, len(e.pages))
			workers := min(conversionWorkers(ctx), ofdParallelPageMaxWorkers, len(batchIdx))
			storeOnly := e.output != nil && e.output.storeOnly
			optimize := e.output != nil && e.output.options.Mode != CompressionUnchanged
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			jobs := make(chan int, workers*2)
			var stagedBytes atomic.Int64
			var errMu sync.Mutex
			var firstErr error
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var deflater *gfxgo.FlateWriter
					if !storeOnly {
						if optimize {
							deflater = acquireOutputDeflater(io.Discard)
							defer releaseOutputDeflater(deflater)
						} else {
							deflater = acquireDefaultDeflater(io.Discard)
							defer releaseDefaultDeflater(deflater)
						}
					}
					var xmlBuf, compBuf bytes.Buffer
					for pos := range jobs {
						if runCtx.Err() != nil {
							continue
						}
						pageIdx := batchIdx[pos]
						data, scan, encErr := encodeParallelPage(runCtx, e, e.pages[pageIdx], batchNames[pos], false, true, batchBounds[pos], storeOnly, deflater, &xmlBuf, &compBuf, &stagedBytes)
						if encErr != nil {
							errMu.Lock()
							if firstErr == nil {
								firstErr = encErr
								cancel()
							}
							errMu.Unlock()
							continue
						}
						preStaged[pageIdx] = data
						preScans[pageIdx] = scan
					}
				}()
			}
			for pos := range batchIdx {
				if runCtx.Err() != nil {
					break
				}
				jobs <- pos
			}
			close(jobs)
			wg.Wait()
			if firstErr != nil {
				for _, staged := range preStaged {
					staged.cleanup()
				}
				return nil, nil, nil, firstErr
			}
		}
	}
	for i, page := range e.pages {
		if err := progress.report("pages", i, len(e.pages)); err != nil {
			for j := i; j < len(preStaged); j++ {
				preStaged[j].cleanup()
			}
			return nil, nil, nil, err
		}
		original := source.page(page.ID)
		if original != nil {
			keptSource[page.ID] = true
			originalCount++
			pageRefs[i] = original.ref
			if original.original == nil {
				continue
			}
			data, err := e.sourcePageXML(i, original)
			if err != nil {
				for j := i; j < len(preStaged); j++ {
					preStaged[j].cleanup()
				}
				return nil, nil, nil, err
			}
			if original.repaired || !bytes.Equal(data, original.data) {
				parts[reader.ResPath(original.ref.BaseLoc)] = data
			}
		} else {
			name := e.packageName(packagePagePath("", page.ID))
			bound := len(source.structureObjects[editorResourceID(page.ID)]) != 0
			var scan *editorReferenceScan
			if generated != nil {
				if preScans != nil && preScans[i] != nil {
					scan = preScans[i]
				} else {
					scan = &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, name: name, safe: true}
					if bound {
						scan.graphicIDs = make(map[string]bool)
					}
				}
			}
			if stage && generated != nil && !e.sourcePagePreserved(page) {
				var data *editorStagedPage
				var err error
				if preStaged != nil && preStaged[i] != nil {
					data = preStaged[i]
					preStaged[i] = nil
				} else {
					data, err = stager.encode(e, page, scan)
					if err != nil {
						for j := i; j < len(preStaged); j++ {
							preStaged[j].cleanup()
						}
						return nil, nil, nil, err
					}
				}
				parts[name] = nil
				known := editorGeneratedReferences{staged: data}
				if scan != nil && scan.safe && scan.seen && len(scan.stack) == 0 {
					known.refs = scan.refs
					known.objects = scan.graphicIDs
				}
				generated[name] = known
				if (reader.DocumentCount() > 1 || reader.currentVersioned()) && !known.stagedLeaf(nil) || bound && known.objects == nil {
					input := imageInput{ReadCloser: data.open(), ctx: ctx}
					parts[name], err = io.ReadAll(input)
					input.Close()
					data.cleanup()
					if err != nil {
						for j := i + 1; j < len(preStaged); j++ {
							preStaged[j].cleanup()
						}
						return nil, nil, nil, err
					}
					generated[name] = editorGeneratedReferences{data: parts[name], refs: known.refs, objects: known.objects}
				}
			} else {
				data, err := e.sourcePageData(page, scan)
				if err != nil {
					for j := i; j < len(preStaged); j++ {
						preStaged[j].cleanup()
					}
					return nil, nil, nil, err
				}
				parts[name] = data
				if scan != nil && scan.safe && scan.seen && len(scan.stack) == 0 {
					generated[name] = editorGeneratedReferences{data: data, refs: scan.refs, objects: scan.graphicIDs}
				}
			}
			pageRefs[i] = Page{ID: page.ID, BaseLoc: "/" + name}
		}
	}
	if err := progress.report("pages", len(e.pages), len(e.pages)); err != nil {
		return nil, nil, nil, err
	}
	fonts, images, spaces, usedFiles, extraParts, err := e.usedResources(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, resource := range e.resources {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if resource.definition() != "" && usedFiles[resource.name] || resource.colorProfileUsed(spaces) || resource.mediaFileUsed(images) {
			parts[resource.name] = resource.data
		}
	}
	maps.Copy(parts, extraParts)
	commonData := source.document.CommonData
	for _, name := range append(slices.Clone(commonData.DocumentRes), commonData.PublicRes...) {
		delete(usedFiles, reader.ResPath(name))
	}
	resourceFiles := slices.Sorted(maps.Keys(usedFiles))
	var pendingFonts []editorResource
	hasContentChanges := e.hasPageOrContentChanges()
	isProtectedUpgrade := readerProtectedChecker(ctx, reader)
	for _, resource := range fonts {
		if resource.name == "" || !reader.hasPackageFile(resource.name) {
			pendingFonts = append(pendingFonts, resource)
		} else if !resource.upgradedSource && len(resource.data) != 0 && resource.drawSource == editorSessionNewFontMark {
			parts[resource.name] = resource.data
		}
	}
	if hasContentChanges {
		for _, resource := range e.resources {
			if !resource.upgradedSource || resource.font == nil || resource.font.FontFile == "" || len(resource.data) == 0 || !reader.hasPackageFile(resource.name) || parts[resource.name] != nil {
				continue
			}
			isProtected, protErr := isProtectedUpgrade(resource.name)
			if protErr != nil {
				return nil, nil, nil, protErr
			}
			if !isProtected {
				parts[resource.name] = resource.data
			}
		}
	}
	if len(pendingFonts)+len(images)+len(spaces) != 0 {
		data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) { x.resources(pendingFonts, images, spaces) })
		if err != nil {
			return nil, nil, nil, err
		}
		resourcePath, added, err := mergePackageResources(ctx, reader, parts, source.document, source.directory, data)
		if err != nil {
			return nil, nil, nil, err
		}
		if added {
			resourceFiles = append(resourceFiles, resourcePath)
		}
		for _, resource := range append(pendingFonts, images...) {
			if resource.name != "" {
				parts[resource.name] = resource.data
			}
		}
	}
	pagesChanged := !slices.Equal(pageRefs, source.document.Pages.Page)
	if pagesChanged || len(resourceFiles) != 0 || e.maxID != source.document.CommonData.MaxUnitID {
		name := reader.documentRoot
		data, err := reader.readFileViewContext(ctx, name)
		if err != nil {
			return nil, nil, nil, err
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, nil, nil, err
		}
		common := root.child("CommonData")
		if common == nil {
			return nil, nil, nil, fmt.Errorf("document has no CommonData")
		}
		var patches []editorXMLPatch
		if common.open == common.end {
			var inner []byte
			if e.maxID != source.document.CommonData.MaxUnitID {
				inner = append(inner, common.textXML("MaxUnitID", formatUnitID(e.maxID))...)
			}
			for _, name := range resourceFiles {
				inner = append(inner, common.textXML("DocumentRes", "/"+name)...)
			}
			if len(inner) != 0 {
				patches = append(patches, editorXMLContent(data, common, inner))
			}
		} else {
			if e.maxID != source.document.CommonData.MaxUnitID {
				value := common.textXML("MaxUnitID", formatUnitID(e.maxID))
				if maxID := common.child("MaxUnitID"); maxID != nil {
					value = maxID.textXML("MaxUnitID", formatUnitID(e.maxID))
					patches = append(patches, editorXMLPatch{maxID.start, maxID.end, value})
				} else {
					patches = append(patches, editorXMLPatch{common.open, common.open, value})
				}
			}
			if len(resourceFiles) != 0 {
				position := common.close
				for _, child := range common.children {
					if child.name.Local == "TemplatePage" || child.name.Local == "DefaultCS" {
						position = child.start
						break
					}
				}
				var references []byte
				for _, name := range resourceFiles {
					references = append(references, common.textXML("DocumentRes", "/"+name)...)
				}
				patches = append(patches, editorXMLPatch{position, position, references})
			}
		}
		if pagesChanged {
			pages := root.child("Pages")
			if pages == nil {
				return nil, nil, nil, fmt.Errorf("document has no Pages")
			}
			originals := make(map[string]*editorXML, len(pages.children))
			for _, child := range pages.children {
				if child.matchesOFD("Page") {
					id := child.attr("ID")
					if originals[id] == nil {
						originals[id] = child
					}
				}
			}
			entries := make([][]byte, 0, len(pageRefs))
			for _, page := range pageRefs {
				original := originals[page.ID]
				if original != nil {
					entries = append(entries, data[original.start:original.end])
				} else {
					item, err := pages.containerXML("Page", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: page.ID}, {Name: xml.Name{Local: "BaseLoc"}, Value: page.BaseLoc}}, nil)
					if err != nil {
						return nil, nil, nil, err
					}
					entries = append(entries, bytes.TrimPrefix(item, []byte(xml.Header)))
				}
			}
			position := 0
			for _, child := range pages.children {
				if !child.matchesOFD("Page") {
					continue
				}
				var entry []byte
				if position < len(entries) {
					entry = entries[position]
					position++
				}
				patches = append(patches, editorXMLPatch{child.start, child.end, entry})
			}
			if position < len(entries) {
				added := bytes.Join(entries[position:], nil)
				if pages.open == pages.end {
					patches = append(patches, editorXMLContent(data, pages, added))
				} else {
					patches = append(patches, editorXMLPatch{pages.close, pages.close, added})
				}
			}
		}
		updated := editorPatchXML(data, patches)
		if !bytes.Equal(data, updated) {
			parts[name] = updated
		}
	}
	if !docInfoEqual(e.Info, source.info) {
		data, err := e.sourceInfoXML()
		if err != nil {
			return nil, nil, nil, err
		}
		parts["OFD.xml"] = data
	}
	if e.outlines != nil {
		name := reader.documentRoot
		data, ok := parts[name]
		if !ok {
			var err error
			data, err = reader.readFileViewContext(ctx, name)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		updated, err := e.withOutlines(data)
		if err != nil {
			return nil, nil, nil, err
		}
		parts[name] = updated
	}
	var remaps map[string]string
	if originalCount != source.pageLen() || len(source.annotationPages) != 0 || len(e.removedPages) != 0 || len(source.removedAttachments) != 0 {
		remaps, err = e.pruneDocumentReferences(ctx, parts, generated)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	prunedTagFiles, err := e.pruneStructureReferences(ctx, parts, generated)
	if err != nil {
		return nil, nil, nil, err
	}
	var retired map[string]bool
	if syncText {
		retired, err = e.syncSourceTextMetadata(ctx, parts)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if len(prunedTagFiles) != 0 {
		if retired == nil {
			retired = make(map[string]bool, len(prunedTagFiles))
		}
		maps.Copy(retired, prunedTagFiles)
	}
	retired, err = e.collectRetiredPages(ctx, keptSource, retired)
	if err != nil {
		return nil, nil, nil, err
	}
	for name, data := range maps.Clone(parts) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if actual := reader.resolvePackagePath(name); actual != name && validPackagePath(actual) {
			delete(parts, name)
			parts[actual] = data
			if known, ok := generated[name]; ok {
				delete(generated, name)
				generated[actual] = known
			}
		}
	}
	for name := range maps.Clone(retired) {
		if actual := reader.resolvePackagePath(name); actual != name && validPackagePath(actual) {
			delete(retired, name)
			retired[actual] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	return parts, retired, remaps, nil
}

// collectRetiredPages 收集相对原包已删除页面、其页面资源及仅归属被删页的注解路径
// 入参: ctx 取消上下文, keptSource 保留的原页面标识, retired 已有淘汰路径集合
// 返回: map[string]bool 合并后的淘汰路径集合, error 读取或取消错误
func (e *Editor) collectRetiredPages(ctx context.Context, keptSource, retired map[string]bool) (map[string]bool, error) {
	source := e.source
	if source == nil || len(keptSource) == source.pageLen() {
		return retired, ctx.Err()
	}
	reader := source.reader
	addRetired := func(name string) {
		clean := cleanPackagePath(name)
		if clean == "" || clean == "." {
			return
		}
		if retired == nil {
			retired = make(map[string]bool)
		}
		retired[clean] = true
	}
	removedPageIDs := make(map[string]bool)
	var loopErr error
	source.forEachPage(func(id string, orig *editorSourcePage) bool {
		if err := ctx.Err(); err != nil {
			loopErr = err
			return false
		}
		if keptSource[id] {
			return true
		}
		if rid := editorResourceID(id); rid != "" {
			removedPageIDs[rid] = true
		}
		pagePath := cleanPackagePath(reader.ResPath(orig.ref.BaseLoc))
		if pagePath == "" || pagePath == "." {
			return true
		}
		addRetired(pagePath)
		data, err := reader.readFileViewContext(ctx, pagePath)
		if err != nil {
			if ctx.Err() != nil {
				loopErr = ctx.Err()
				return false
			}
			return true
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			if ctx.Err() != nil {
				loopErr = ctx.Err()
				return false
			}
			return true
		}
		for _, child := range root.children {
			if child.matchesOFD("PageRes") && len(child.children) == 0 {
				if loc := strings.TrimSpace(editorImportText(data, child)); loc != "" {
					addRetired(resolveResourcePath(pagePath, "", loc))
				}
			}
		}
		return true
	})
	if loopErr != nil {
		return nil, loopErr
	}
	if len(removedPageIDs) != 0 && source.document.Annotations != "" {
		annotsPath := cleanPackagePath(reader.ResPath(source.document.Annotations))
		if data, err := reader.readFileViewContext(ctx, annotsPath); err == nil {
			if root, parseErr := parseEditorXMLContext(ctx, data); parseErr == nil {
				removedAnnots := make(map[string]bool)
				keptAnnots := make(map[string]bool)
				for _, node := range root.children {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if !node.matchesOFD("Page") {
						continue
					}
					target := keptAnnots
					if removedPageIDs[editorResourceID(node.attr("PageID"))] {
						target = removedAnnots
					}
					if loc := strings.TrimSpace(node.attr("FileLoc")); loc != "" {
						target[cleanPackagePath(resolveResourcePath(annotsPath, "", loc))] = true
					}
					for _, child := range node.children {
						if child.matchesOFD("FileLoc") && len(child.children) == 0 {
							if loc := strings.TrimSpace(editorImportText(data, child)); loc != "" {
								target[cleanPackagePath(resolveResourcePath(annotsPath, "", loc))] = true
							}
						}
					}
				}
				for name := range removedAnnots {
					if !keptAnnots[name] {
						addRetired(name)
					}
				}
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return retired, ctx.Err()
}

// sourcePageXML 仅改写已修改的对象、页面尺寸、动作和新增图层，保留原页块层级
// 入参: index 页面索引, source 原页面
// 返回: []byte 页面XML, error 错误信息
func (e *Editor) sourcePageXML(index int, source *editorSourcePage) ([]byte, error) {
	page := e.pages[index]
	unchanged := sourcePageUntouched(page, source) || pageContentEqual(page, *source.original)
	if unchanged && len(e.origins) != 0 {
		for _, layer := range page.Content.Layer {
			for _, object := range layer.Objects {
				id := editorObjectID(object)
				if origin := e.origins[id]; origin != nil && origin.node != source.nodes[id] {
					unchanged = false
					break
				}
			}
			if !unchanged {
				break
			}
		}
	}
	if unchanged {
		if source.data != nil {
			return source.data, nil
		}
		return e.source.reader.readFileViewContext(context.Background(), e.source.reader.ResPath(source.ref.BaseLoc))
	}
	if source.root == nil {
		if err := e.ensureSourcePageXMLContext(context.Background(), index); err != nil {
			return nil, err
		}
		source = e.source.page(page.ID)
	}
	if source.root.open == source.root.end {
		copy := *source
		copy.data = editorPatchXML(source.data, []editorXMLPatch{editorXMLContent(source.data, source.root, nil)})
		var err error
		copy.root, err = parseEditorXML(copy.data)
		if err != nil {
			return nil, err
		}
		source = &copy
	}
	data := source.data
	var patches []editorXMLPatch
	if page.Area != source.original.Area {
		area := source.root.child("Area")
		if area != nil {
			areaData, err := editorXMLStandalone(data[area.start:area.end], area)
			if err != nil {
				return nil, err
			}
			areaRoot, err := parseEditorXML(areaData)
			if err != nil {
				return nil, err
			}
			var fields [][2]string
			for _, field := range [][3]string{
				{"PhysicalBox", page.Area.PhysicalBox, source.original.Area.PhysicalBox},
				{"ApplicationBox", page.Area.ApplicationBox, source.original.Area.ApplicationBox},
				{"ContentBox", page.Area.ContentBox, source.original.Area.ContentBox},
				{"BleedBox", page.Area.BleedBox, source.original.Area.BleedBox},
			} {
				if field[1] != field[2] {
					fields = append(fields, [2]string{field[0], field[1]})
				}
			}
			updated, err := editorXMLSetText(areaData, areaRoot, fields)
			if err != nil {
				return nil, err
			}
			patches = append(patches, editorXMLPatch{area.start, area.end, updated})
		} else {
			var fields []byte
			for _, field := range [][2]string{{"PhysicalBox", page.Area.PhysicalBox}, {"ApplicationBox", page.Area.ApplicationBox}, {"ContentBox", page.Area.ContentBox}, {"BleedBox", page.Area.BleedBox}} {
				if field[1] != "" {
					fields = append(fields, source.root.textXML(field[0], field[1])...)
				}
			}
			value, err := source.root.containerXML("Area", nil, fields)
			if err != nil {
				return nil, err
			}
			position := source.root.open
			for _, child := range source.root.children {
				if child.matchesOFD("Template") || child.matchesOFD("PageRes") {
					position = child.end
				}
			}
			patches = append(patches, editorXMLPatch{position, position, value})
		}
	}
	for layerIndex, original := range source.original.Content.Layer {
		current := page.Content.Layer[layerIndex]
		before := make(map[string]GraphicObject)
		for _, object := range original.Objects {
			before[editorObjectID(object)] = object
		}
		ordered := make(map[*editorXML][]GraphicObject)
		after := make(map[string]GraphicObject)
		for _, object := range current.Objects {
			id := editorObjectID(object)
			after[id] = object
			node := source.nodes[id]
			if node == nil {
				if origin := e.objectOrigin(id); origin != nil {
					node = origin.node
				}
			}
			if node != nil {
				ordered[node.parent] = append(ordered[node.parent], object)
			}
		}
		positions := make(map[*editorXML]int)
		orderable := make(map[*editorXML]bool)
		for parent := range ordered {
			orderable[parent] = editorContainerOrderable(parent)
		}
		for _, object := range original.Objects {
			id := editorObjectID(object)
			node := source.nodes[id]
			if node == nil {
				continue
			}
			next, exists := after[id]
			if orderable[node.parent] {
				position := positions[node.parent]
				members := ordered[node.parent]
				exists = position < len(members)
				if exists {
					next = members[position]
				}
				positions[node.parent]++
			}
			var encoded []byte
			if exists {
				nextID := editorObjectID(next)
				origin := source.nodes[nextID]
				current := e.objectOrigin(nextID)
				if origin != nil && current.node == origin && graphicObjectEqual(before[nextID], next) {
					encoded = data[origin.start:origin.end]
				} else {
					var err error
					encoded, err = editorXMLObject(current.data, current.node, current.object, next)
					if err != nil {
						return nil, err
					}
				}
			}
			if !bytes.Equal(encoded, data[node.start:node.end]) {
				patches = append(patches, editorXMLPatch{node.start, node.end, encoded})
			}
		}
		for parent, members := range ordered {
			if !orderable[parent] || positions[parent] >= len(members) {
				continue
			}
			var added []byte
			for _, object := range members[positions[parent]:] {
				origin := e.objectOrigin(editorObjectID(object))
				encoded, err := editorXMLObject(origin.data, origin.node, origin.object, object)
				if err != nil {
					return nil, err
				}
				added = append(added, encoded...)
			}
			patches = append(patches, editorXMLPatch{parent.close, parent.close, added})
		}
	}
	var added []byte
	ctx := source.root.child("Content")
	if ctx == nil {
		ctx = source.root
	}
	for _, layer := range page.Content.Layer[len(source.original.Content.Layer):] {
		if len(layer.Objects) == 0 {
			continue
		}
		encoded, err := e.sourceLayerXML(layer, ctx.name.Space)
		if err != nil {
			return nil, err
		}
		added = append(added, bytes.TrimPrefix(encoded, []byte(xml.Header))...)
	}
	if len(added) != 0 {
		content := source.root.child("Content")
		if content == nil {
			value, err := ctx.containerXML("Content", nil, added)
			if err != nil {
				return nil, err
			}
			position := source.root.close
			if actions := source.root.child("Actions"); actions != nil {
				position = actions.start
			}
			patches = append(patches, editorXMLPatch{position, position, value})
		} else if content.open == content.end {
			patches = append(patches, editorXMLContent(data, content, added))
		} else {
			patches = append(patches, editorXMLPatch{content.close, content.close, added})
		}
	}
	if !actionsEqual(page.Actions, source.original.Actions) {
		encoded, err := editorActionsXML(page.Actions)
		if err != nil {
			return nil, err
		}
		patch := editorXMLPatch{source.root.close, source.root.close, encoded}
		ctx := source.root
		if node := source.root.child("Actions"); node != nil {
			patch.start, patch.end = node.start, node.end
			ctx = node
		}
		patch.data, err = editorXMLGenerated(encoded, ctx.name.Space)
		if err != nil {
			return nil, err
		}
		patches = append(patches, patch)
	}
	return editorPatchXML(data, patches), nil
}

// sourceLayerXML 写出新增图层，对复制对象保留原始定位和显式默认值
// 入参: layer 图层, namespace 所在容器的命名空间
// 返回: []byte 图层XML, error 错误信息
func (e *Editor) sourceLayerXML(layer Layer, namespace string) ([]byte, error) {
	if !slices.ContainsFunc(layer.Objects, func(object GraphicObject) bool { return e.objectOrigin(editorObjectID(object)) != nil }) {
		data, err := e.encodeXML(func(x *ofdXML) {
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: layer.ID}, {Name: xml.Name{Local: "Type"}, Value: layer.Type}}
			attrs.add("DrawParam", layer.DrawParam)
			x.root("Layer", attrs)
			for _, object := range layer.Objects {
				if x.err != nil {
					return
				}
				x.object(object, false)
			}
			x.end("Layer")
		})
		if err != nil {
			return nil, err
		}
		return editorXMLGenerated(bytes.TrimPrefix(data, []byte(xml.Header)), namespace)
	}
	var content []byte
	for _, object := range layer.Objects {
		var data []byte
		var err error
		if origin := e.objectOrigin(editorObjectID(object)); origin != nil {
			data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
			if err == nil {
				data, err = editorXMLStandalone(data, origin.node)
			}
		} else {
			data, err = editorObjectXML(object)
			if err == nil {
				data, err = editorXMLGenerated(data, namespace)
			}
		}
		if err != nil {
			return nil, err
		}
		content = append(content, data...)
	}
	attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: layer.ID}, {Name: xml.Name{Local: "Type"}, Value: layer.Type}}
	attrs.add("DrawParam", layer.DrawParam)
	return (&editorXML{name: xml.Name{Space: namespace}}).containerXML("Layer", attrs, content)
}

// sourceNewPageXML 编码新增页面，同时保留复制对象的原文语义
// 入参: page 页面
// 返回: []byte 页面XML, error 错误信息
func (e *Editor) sourceNewPageXML(page PageContent) ([]byte, error) {
	return e.sourcePageData(page, nil)
}

// sourcePageData 编码新增页面，仅在未保留原文时收集编码引用
// 入参: page 页面内容, references 本次引用记录，可为nil
// 返回: []byte 页面XML, error 编码错误
func (e *Editor) sourcePageData(page PageContent, references *editorReferenceScan) ([]byte, error) {
	if !e.sourcePagePreserved(page) {
		var data bytes.Buffer
		x := newOFDXML(&data)
		if e.output != nil {
			x.ctx = e.output.ctx
		}
		x.references = references
		x.page(page)
		err := x.finish()
		return bytes.TrimPrefix(data.Bytes(), []byte(xml.Header)), err
	}
	header, err := e.encodeXML(func(x *ofdXML) { x.pageHeader(page) })
	if err != nil {
		return nil, err
	}
	data := bytes.Clone(bytes.TrimPrefix(header, []byte(xml.Header)))
	if len(page.Content.Layer) > 0 {
		var layers []byte
		for _, layer := range page.Content.Layer {
			encoded, err := e.sourceLayerXML(layer, ofdNamespace2016)
			if err != nil {
				return nil, err
			}
			layers = append(layers, encoded...)
		}
		content, err := editorXMLContainer("Content", nil, layers)
		if err != nil {
			return nil, err
		}
		data = append(data, content...)
	}
	if len(page.Actions) != 0 {
		actions, err := e.encodeXML(func(x *ofdXML) { x.actions(page.Actions) })
		if err != nil {
			return nil, err
		}
		data = append(data, bytes.TrimPrefix(actions, []byte(xml.Header))...)
	}
	return editorXMLContainer("Page", nil, data)
}

// sourcePagePreserved 判断新增页面是否仍有对象原文需要保留
// 入参: page 页面内容
// 返回: bool 是否包含原文对象
func (e *Editor) sourcePagePreserved(page PageContent) bool {
	for _, layer := range page.Content.Layer {
		if slices.ContainsFunc(layer.Objects, func(object GraphicObject) bool { return e.objectOrigin(editorObjectID(object)) != nil }) {
			return true
		}
	}
	return false
}

// outputProtection 惰性获取细粒度签章保护边界，仅在包内声明签章时构建并复用本次输出缓存
// 入参: ctx 取消上下文, reader 原包阅读器
// 返回: map[int]bool 受签名文档索引, map[string]bool 受保护文件路径, bool 是否整包受保护, error 取消错误
func (e *Editor) outputProtection(ctx context.Context, reader *Reader) (map[int]bool, map[string]bool, bool, error) {
	if reader == nil {
		return nil, nil, false, ctx.Err()
	}
	if e.output != nil && (e.output.protectionReady || e.output.protected || len(e.output.protectedDocs) != 0) {
		return e.output.protectedDocs, e.output.protectedFiles, e.output.protected, ctx.Err()
	}
	hasSig, err := reader.hasOutputSignatures(ctx)
	if err != nil || !hasSig {
		return nil, nil, false, err
	}
	protectedDocs, protectedFiles, protected, err := reader.outputSignatureProtection(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	if e.output != nil {
		e.output.protectedDocs = protectedDocs
		e.output.protectedFiles = protectedFiles
		e.output.protected = protected
	}
	return protectedDocs, protectedFiles, protected, ctx.Err()
}

// isolateCompressedChanges 将非版本多文档压缩对共享资源产生的改动与删除做写时复制隔离
// 入参: ctx 取消上下文, reader 原包阅读器, beforeParts 压缩前条目, beforeRemoved 压缩前删除集, parts 当前输出条目, removed 当前删除集, generated 自产页面引用
// 返回: bool 是否因触碰受签章保护文件而回退, error 读取、结构或取消错误
func (e *Editor) isolateCompressedChanges(ctx context.Context, reader *Reader, beforeParts map[string][]byte, beforeRemoved map[string]bool, parts map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences) (bool, error) {
	deltaParts := make(map[string][]byte)
	changedKeys := make(map[string]bool)
	for name, data := range parts {
		prev, existed := beforeParts[name]
		if !existed || !sameByteSlice(prev, data) {
			deltaParts[name] = data
			changedKeys[name] = true
		}
	}
	deltaRemoved := make(map[string]bool)
	for name := range removed {
		if !beforeRemoved[name] {
			deltaRemoved[name] = true
		}
	}
	if len(changedKeys) == 0 && len(deltaRemoved) == 0 {
		return false, ctx.Err()
	}
	stagedPlaceholders := make(map[string]bool)
	for name, data := range beforeParts {
		if data == nil && generated[name].staged != nil && !changedKeys[name] {
			deltaParts[name] = nil
			stagedPlaceholders[name] = true
		}
	}
	baseView := reader.detachedCopy()
	defer baseView.releaseZipScratch()
	baseView.files = maps.Clone(reader.files)
	if baseView.files == nil {
		baseView.files = make(map[string][]byte, len(beforeParts))
	}
	for name, data := range beforeParts {
		if data != nil {
			baseView.files[name] = data
		}
	}
	baseView.doc, baseView.documentRoot, baseView.versionInfo = nil, "", nil
	if err := baseView.initRootContext(ctx); err != nil {
		return false, err
	}
	originalDeltaRemoved := maps.Clone(deltaRemoved)
	isolatedGenerated := maps.Clone(generated)
	isolated, err := baseView.versionOutputChanges(ctx, deltaParts, deltaRemoved, isolatedGenerated)
	if err != nil {
		return false, err
	}
	if e.output != nil && compressedTouchesProtected(reader, beforeParts, beforeRemoved, isolated, deltaRemoved, stagedPlaceholders, e.output.protectedFiles) {
		clear(parts)
		maps.Copy(parts, beforeParts)
		clear(removed)
		maps.Copy(removed, beforeRemoved)
		return true, ctx.Err()
	}
	if generated != nil {
		clear(generated)
		maps.Copy(generated, isolatedGenerated)
	}
	for name := range changedKeys {
		if prev, existed := beforeParts[name]; existed {
			parts[name] = prev
		} else {
			delete(parts, name)
		}
	}
	for name, data := range isolated {
		if stagedPlaceholders[name] && data == nil {
			continue
		}
		parts[name] = data
	}
	for name := range originalDeltaRemoved {
		if !deltaRemoved[name] {
			delete(removed, name)
		}
	}
	return false, ctx.Err()
}

// applyRetiredRemovals 将当前文档未再引用且未受签章保护的淘汰条目加入删除集合
// 入参: ctx 取消上下文, reader 原包阅读器, parts 输出条目, generated 自产引用, retired 待淘汰路径, removed 输出删除集合, currentVersioned 当前文档是否版本化
// 返回: error 签章保护检查或取消错误
func (e *Editor) applyRetiredRemovals(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, retired, removed map[string]bool, currentVersioned bool) error {
	if len(retired) == 0 || e.output != nil && e.output.protected {
		return nil
	}
	protectedDocs, protectedFiles, protected, sigErr := e.outputProtection(ctx, reader)
	if sigErr != nil {
		return sigErr
	}
	if protected || protectedDocs[reader.documentIndex] {
		return nil
	}
	shared, shErr := reader.versionSharedFiles(ctx)
	docRoot, rootErr := reader.DocumentRootContext(ctx)
	if shErr != nil || rootErr != nil {
		return nil
	}
	currentUsed, _, depErr := reader.versionDependencies(ctx, docRoot, parts, generated)
	if depErr != nil {
		return nil
	}
	for itemPath := range retired {
		if !protectedFiles[itemPath] && !currentUsed[itemPath] && parts[itemPath] == nil && (currentVersioned || !shared[itemPath]) {
			removed[itemPath] = true
		}
	}
	return nil
}

// compactAndRetireResources 按指定裁剪模式整理资源引用并清理已淘汰条目
// 入参: ctx 取消上下文, reader 原包阅读器, parts 输出条目, progress 保存进度回调, generated 自产引用, retired 待淘汰路径, currentVersioned 当前文档是否版本化, prune 是否启用压缩期裁剪与配置合并
// 返回: map[string]bool 可移除条目集合, error 读取、保护检查或取消错误
func (e *Editor) compactAndRetireResources(ctx context.Context, reader *Reader, parts map[string][]byte, progress editorProgress, generated map[string]editorGeneratedReferences, retired map[string]bool, currentVersioned, prune bool) (map[string]bool, error) {
	removed, err := e.compactResourceReferencesWithPrune(parts, reader, progress, generated, retired, prune)
	if err != nil {
		return nil, err
	}
	if removed == nil {
		removed = make(map[string]bool)
	}
	if err := e.applyRetiredRemovals(ctx, reader, parts, generated, retired, removed, currentVersioned); err != nil {
		return nil, err
	}
	return removed, nil
}

// fallbackProtectedVersioned 在版本化压缩触碰受签章保护文件时回退至非压缩语义并完成版本隔离
// 入参: ctx 取消上下文, reader 原包阅读器, baseParts 压缩前条目, baseGenerated 压缩前自产引用, progress 保存进度回调, retired 待淘汰路径, sigRemaps 签名路径替换映射, generated 输出自产引用
// 返回: map[string][]byte 隔离后的输出条目, map[string]bool 同步后的删除集合, error 读取、保护检查或取消错误
func (e *Editor) fallbackProtectedVersioned(ctx context.Context, reader *Reader, baseParts map[string][]byte, baseGenerated map[string]editorGeneratedReferences, progress editorProgress, retired map[string]bool, sigRemaps map[string]string, generated map[string]editorGeneratedReferences) (map[string][]byte, map[string]bool, error) {
	parts := maps.Clone(baseParts)
	nextGenerated := maps.Clone(baseGenerated)
	removed, err := e.compactAndRetireResources(ctx, reader, parts, progress, nextGenerated, retired, true, false)
	if err != nil {
		return nil, nil, err
	}
	trialRemoved := maps.Clone(removed)
	trialGenerated := maps.Clone(nextGenerated)
	isoParts, err := reader.versionOutputChangesWithRemaps(ctx, parts, trialRemoved, trialGenerated, sigRemaps)
	if err != nil {
		return nil, nil, err
	}
	if compressedTouchesProtected(reader, baseParts, nil, isoParts, trialRemoved, nil, e.output.protectedFiles) && hasOutputChange(baseParts, nil, parts, removed) {
		parts = maps.Clone(baseParts)
		nextGenerated = maps.Clone(baseGenerated)
		removed = make(map[string]bool)
		if err := e.applyRetiredRemovals(ctx, reader, parts, nextGenerated, retired, removed, true); err != nil {
			return nil, nil, err
		}
		isoParts, err = reader.versionOutputChangesWithRemaps(ctx, parts, removed, nextGenerated, sigRemaps)
		if err != nil {
			return nil, nil, err
		}
		trialRemoved = removed
		trialGenerated = nextGenerated
	}
	clear(generated)
	maps.Copy(generated, trialGenerated)
	return isoParts, trialRemoved, nil
}

// fallbackProtectedMultiDoc 在非版本多文档压缩触碰受签章保护文件时回退至非压缩语义并维持隔离边界
// 入参: ctx 取消上下文, reader 原包阅读器, baseParts 压缩前条目, baseGenerated 压缩前自产引用, progress 保存进度回调, retired 待淘汰路径, generated 输出自产引用
// 返回: map[string][]byte 隔离后的输出条目, map[string]bool 同步后的删除集合, error 读取、保护检查或取消错误
func (e *Editor) fallbackProtectedMultiDoc(ctx context.Context, reader *Reader, baseParts map[string][]byte, baseGenerated map[string]editorGeneratedReferences, progress editorProgress, retired map[string]bool, generated map[string]editorGeneratedReferences) (map[string][]byte, map[string]bool, error) {
	parts := maps.Clone(baseParts)
	nextGenerated := maps.Clone(baseGenerated)
	removed, err := e.compactAndRetireResources(ctx, reader, parts, progress, nextGenerated, retired, false, false)
	if err != nil {
		return nil, nil, err
	}
	if hasOutputChange(baseParts, nil, parts, removed) {
		reverted, err := e.isolateCompressedChanges(ctx, reader, baseParts, nil, parts, removed, nextGenerated)
		if err != nil {
			return nil, nil, err
		}
		if reverted {
			parts = maps.Clone(baseParts)
			nextGenerated = maps.Clone(baseGenerated)
			removed = make(map[string]bool)
			if err := e.applyRetiredRemovals(ctx, reader, parts, nextGenerated, retired, removed, false); err != nil {
				return nil, nil, err
			}
		}
	}
	clear(generated)
	maps.Copy(generated, nextGenerated)
	return parts, removed, nil
}

// writeSource 将未修改ZIP条目直接复制到新包，逐项写入改动，不持有原资源解压副本
// 入参: writer 输出流, fonts 新增字体子集, progress 保存进度回调
// 返回: int64 写入字节数, error 错误信息
func (e *Editor) writeSource(writer io.Writer, fonts map[string][]byte, progress editorProgress) (int64, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	generated := make(map[string]editorGeneratedReferences)
	defer cleanupStagedFiles(generated)
	if e.output != nil {
		defer e.output.cleanupStaged()
	}
	parts, retiredParts, sigRemaps, err := e.sourcePartsWithRemaps(ctx, progress, generated, true, true)
	if err != nil {
		return 0, err
	}
	maps.Copy(parts, fonts)
	reader := e.source.reader
	retired := maps.Clone(e.source.retiredAttachments)
	if len(retiredParts) != 0 {
		if retired == nil {
			retired = make(map[string]bool, len(retiredParts))
		}
		maps.Copy(retired, retiredParts)
	}
	currentVersioned := reader.currentVersioned()
	if !currentVersioned && reader.DocumentCount() > 1 {
		parts, err = reader.versionOutputChanges(ctx, parts, retired, generated)
		if err != nil {
			return 0, err
		}
	}
	compressing := e.output != nil && e.output.options.Mode != CompressionUnchanged && !e.output.protected
	isolateCompressed := !currentVersioned && reader.DocumentCount() > 1 && compressing
	guardVersioned := currentVersioned && compressing && len(e.output.protectedFiles) != 0
	var baseParts map[string][]byte
	var baseGenerated map[string]editorGeneratedReferences
	if isolateCompressed || guardVersioned {
		baseParts = maps.Clone(parts)
		baseGenerated = maps.Clone(generated)
	}
	removed, err := e.compactAndRetireResources(ctx, reader, parts, progress, generated, retired, currentVersioned, compressing)
	if err != nil {
		return 0, err
	}
	var compressedFonts map[[32]byte]bool
	if compressing {
		compressedFonts = make(map[[32]byte]bool)
	}
	if err := e.compressResourceReferencesWithConverged(parts, reader, removed, generated, compressedFonts); err != nil {
		return 0, err
	}
	multiDocFallback := false
	if currentVersioned {
		if guardVersioned && hasOutputChange(baseParts, nil, parts, removed) {
			trialRemoved := maps.Clone(removed)
			trialGenerated := maps.Clone(generated)
			trialParts, err := reader.versionOutputChangesWithRemaps(ctx, parts, trialRemoved, trialGenerated, sigRemaps)
			if err != nil {
				return 0, err
			}
			if compressedTouchesProtected(reader, baseParts, nil, trialParts, trialRemoved, nil, e.output.protectedFiles) {
				parts, removed, err = e.fallbackProtectedVersioned(ctx, reader, baseParts, baseGenerated, progress, retired, sigRemaps, generated)
				if err != nil {
					return 0, err
				}
				compressedFonts = nil
			} else {
				parts = trialParts
				removed = trialRemoved
				clear(generated)
				maps.Copy(generated, trialGenerated)
			}
		} else {
			parts, err = reader.versionOutputChangesWithRemaps(ctx, parts, removed, generated, sigRemaps)
			if err != nil {
				return 0, err
			}
		}
	} else if isolateCompressed {
		reverted, err := e.isolateCompressedChanges(ctx, reader, baseParts, nil, parts, removed, generated)
		if err != nil {
			return 0, err
		}
		if reverted {
			parts, removed, err = e.fallbackProtectedMultiDoc(ctx, reader, baseParts, baseGenerated, progress, retired, generated)
			if err != nil {
				return 0, err
			}
			compressedFonts = nil
			multiDocFallback = true
		}
	}
	if err := e.compactPackageFontsWithConverged(ctx, parts, removed, generated, compressedFonts, multiDocFallback); err != nil {
		return 0, err
	}
	if len(parts) != 0 || len(removed) != 0 || e.output != nil && e.output.options.Mode != CompressionUnchanged && !e.output.protected {
		name := reader.resolvePackagePath("OFD.xml")
		_, protectedFiles, protected, sigErr := e.outputProtection(ctx, reader)
		if sigErr != nil {
			return 0, sigErr
		}
		if !protected && !protectedFiles[name] {
			data, ok := parts[name]
			if !ok {
				data, err = reader.readFileViewContext(ctx, name)
				if err != nil {
					return 0, err
				}
			}
			data, _, err = editorDocInfoXML(data, e.source.fallbackDocID, reader.documentIndex)
			if err != nil {
				return 0, err
			}
			parts[name] = data
		}
	}
	if len(reader.deleted) > 0 {
		if removed == nil {
			removed = make(map[string]bool, len(reader.deleted))
		}
		alive := make(map[string]bool, len(reader.files)+len(parts))
		for name := range reader.files {
			alive[cleanPackagePath(name)] = true
		}
		for name, data := range parts {
			if data != nil || generated[name].staged != nil {
				alive[cleanPackagePath(name)] = true
			}
		}
		for name, ok := range reader.deleted {
			if ok && !alive[cleanPackagePath(name)] {
				removed[name] = true
			}
		}
	}
	for name, data := range parts {
		if data != nil || generated[name].staged != nil {
			delete(removed, name)
			delete(removed, cleanPackagePath(name))
		}
	}
	remaining := maps.Clone(reader.files)
	if remaining == nil {
		remaining = make(map[string][]byte)
	}
	maps.Copy(remaining, parts)
	for name := range remaining {
		if removed[cleanPackagePath(name)] {
			delete(remaining, name)
		}
	}
	if err := progress.report("write", 0, 0); err != nil {
		return 0, err
	}
	output := &ofdCountingWriter{writer: writer}
	buffered, bw := wrapBufferedOutput(output)
	archive := zip.NewWriter(buffered)
	var compOpts CompressionOptions
	if e.output != nil {
		compOpts = e.output.options
	}
	configureArchive(archive, compOpts)
	pipeline := newZipParallelWriterAll(e, archive, ctx)
	defer pipeline.close()
	srcZip := reader.zip
	fastStreamed := false
	if srcZip == nil && reader.fastZip != nil && pipeline == nil && (e.output == nil || e.output.options.Mode == CompressionUnchanged) {
		fastStreamed = true
		_ = archive.SetComment(reader.fastZip.comment)
		buffer := make([]byte, 32*1024)
		for i := range reader.fastZip.fileCount() {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return output.count, err
				}
			}
			name := reader.fastZip.name(i)
			if removed[name] {
				continue
			}
			header, hdrErr := reader.fastZip.readFileHeader(i)
			if hdrErr != nil {
				return output.count, hdrErr
			}
			if data, ok := remaining[name]; ok {
				if staged := generated[name].staged; data == nil && staged != nil {
					if err := e.writeStagedPage(archive, header, staged); err != nil {
						return output.count, err
					}
				} else if err := e.writeOutputEntry(archive, header, data); err != nil {
					return output.count, err
				}
				delete(remaining, name)
			} else {
				input, err := reader.fastZip.openRaw(i)
				if err != nil {
					return output.count, err
				}
				header.Extra = outputZIPExtra(header.Extra)
				entry, err := archive.CreateRaw(&header)
				if err != nil {
					return output.count, err
				}
				if _, err := io.CopyBuffer(entry, input, buffer); err != nil {
					return output.count, err
				}
			}
		}
	} else if srcZip == nil && reader.fastZip != nil {
		var zipErr error
		srcZip, zipErr = reader.fastZip.stdZipReader()
		if zipErr != nil {
			return output.count, zipErr
		}
	}
	if srcZip != nil {
		_ = archive.SetComment(srcZip.Comment)
		var buffer []byte
		if pipeline == nil {
			buffer = make([]byte, 32*1024)
		}
		for _, file := range srcZip.File {
			if file.FileInfo().IsDir() {
				header := file.FileHeader
				header.Extra = outputZIPExtra(header.Extra)
				if pipeline != nil {
					if err := pipeline.submitDir(header); err != nil {
						return output.count, err
					}
				} else if _, err := archive.CreateHeader(&header); err != nil {
					return output.count, err
				}
				continue
			}
			name := cleanPackagePath(file.Name)
			if removed[name] {
				continue
			}
			if data, ok := remaining[name]; ok {
				header := file.FileHeader
				if staged := generated[name].staged; data == nil && staged != nil {
					if pipeline != nil {
						if err := pipeline.submitStaged(header, staged); err != nil {
							return output.count, err
						}
					} else if err := e.writeStagedPage(archive, header, staged); err != nil {
						return output.count, err
					}
				} else if pipeline != nil {
					if err := pipeline.submitEntry(header, data); err != nil {
						return output.count, err
					}
				} else if err := e.writeOutputEntry(archive, header, data); err != nil {
					return output.count, err
				}
				delete(remaining, name)
			} else if pipeline != nil {
				if err := pipeline.submitFile(file); err != nil {
					return output.count, err
				}
			} else if e.output != nil && e.output.options.Mode != CompressionUnchanged {
				if err := e.writeOutputFile(archive, file, buffer); err != nil {
					return output.count, err
				}
			} else {
				input, err := file.OpenRaw()
				if err != nil {
					return output.count, err
				}
				header := file.FileHeader
				header.Extra = outputZIPExtra(header.Extra)
				entry, err := archive.CreateRaw(&header)
				if err != nil {
					return output.count, err
				}
				if _, err := io.CopyBuffer(entry, input, buffer); err != nil {
					return output.count, err
				}
			}
		}
	}
	if srcZip == nil && !fastStreamed {
		if src := reader.encryptedSource(); src != nil {
			buffer := make([]byte, 32*1024)
			compress := e.output != nil && e.output.options.Mode != CompressionUnchanged
			for _, name := range src.names() {
				if err := ctx.Err(); err != nil {
					return output.count, err
				}
				if removed[name] {
					continue
				}
				if _, modified := remaining[name]; modified {
					continue
				}
				if compress {
					if size, ok := src.size(name); ok && size <= outputOptimizationBufferLimit {
						input, openErr := src.open(name)
						if openErr != nil {
							return output.count, openErr
						}
						data, readErr := io.ReadAll(imageInput{ReadCloser: input, ctx: ctx})
						closeErr := input.Close()
						if readErr != nil {
							return output.count, readErr
						}
						if closeErr != nil {
							return output.count, closeErr
						}
						header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, data)}
						if pipeline != nil {
							if err := pipeline.submitEntry(header, data); err != nil {
								return output.count, err
							}
						} else if err := e.writeOutputEntry(archive, header, data); err != nil {
							return output.count, err
						}
						continue
					}
				}
				if pipeline != nil {
					if err := pipeline.flush(); err != nil {
						return output.count, err
					}
				}
				method := uint16(zip.Store)
				if !(e.output != nil && e.output.storeOnly) && !isPrecompressedOutputExt(name) {
					method = zip.Deflate
				}
				header := zip.FileHeader{Name: name, Method: method}
				input, openErr := src.open(name)
				if openErr != nil {
					return output.count, openErr
				}
				entry, createErr := archive.CreateHeader(&header)
				if createErr != nil {
					_ = input.Close()
					return output.count, createErr
				}
				_, copyErr := io.CopyBuffer(entry, imageInput{ReadCloser: input, ctx: ctx}, buffer)
				closeErr := input.Close()
				if copyErr != nil {
					return output.count, copyErr
				}
				if closeErr != nil {
					return output.count, closeErr
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(remaining)) {
		header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, remaining[name])}
		if staged := generated[name].staged; remaining[name] == nil && staged != nil {
			if pipeline != nil {
				if err := pipeline.submitStaged(header, staged); err != nil {
					return output.count, err
				}
			} else if err := e.writeStagedPage(archive, header, staged); err != nil {
				return output.count, err
			}
		} else if pipeline != nil {
			if err := pipeline.submitEntry(header, remaining[name]); err != nil {
				return output.count, err
			}
		} else if err := e.writeOutputEntry(archive, header, remaining[name]); err != nil {
			return output.count, err
		}
	}
	if pipeline != nil {
		if err := pipeline.flush(); err != nil {
			return output.count, err
		}
		pipeline.close()
	}
	err = archive.Close()
	if err == nil && bw != nil {
		err = bw.Flush()
	}
	return output.count, err
}

// sourceReader 按预览或导出模式构建包快照，导出模式同步普通文字标引并返回淘汰路径
// 入参: ctx 取消上下文, progress 准备进度回调, syncText 是否同步普通文字标引
// 返回: *Reader 阅读器, map[string]bool 已淘汰的旧标引路径, error 错误信息
func (e *Editor) sourceReader(ctx context.Context, progress editorProgress, syncText bool) (*Reader, map[string]bool, error) {
	parts, retired, sigRemaps, err := e.sourcePartsWithRemaps(ctx, progress, nil, false, syncText)
	if err != nil {
		return nil, nil, err
	}
	parts, err = e.source.reader.versionOutputChangesWithRemaps(ctx, parts, retired, nil, sigRemaps)
	if err != nil {
		return nil, nil, err
	}
	otherParts := maps.Clone(parts)
	if len(parts) != 0 {
		e.source.forEachPage(func(_ string, page *editorSourcePage) bool {
			if page.original != nil {
				name := e.source.reader.resolvePackagePath(e.source.reader.ResPath(page.ref.BaseLoc))
				delete(otherParts, name)
			}
			return true
		})
	}
	if len(otherParts) == 0 && len(retired) == 0 && (!syncText || e.source.reader.encryptedSource() == nil) {
		reader := cloneEditorReader(e.source.reader)
		if reader.files == nil {
			reader.files = make(map[string][]byte)
		}
		maps.Copy(reader.files, parts)
		for name := range parts {
			reader.clearPackageFileDeleted(name)
		}
		if len(parts) != 0 {
			reader.resourceInfoCache = nil
			reader.sharedResourceList = nil
		}
		reader.encryption = e.encryption
		for name := range reader.pageHeaderCache {
			if _, changed := parts[name]; changed {
				delete(reader.pageHeaderCache, name)
			}
		}
		if _, err := reader.docContext(ctx); err != nil {
			return nil, nil, err
		}
		return reader, nil, nil
	}
	files := maps.Clone(e.source.reader.files)
	if files == nil {
		files = make(map[string][]byte)
	}
	maps.Copy(files, parts)
	zipArchive := e.source.reader.zip
	fastZipArchive := e.source.reader.fastZip
	var encSource *encryptedPackageSource
	if src := e.source.reader.encryptedSource(); src != nil {
		if syncText {
			zipArchive, err = src.materializeArchive(ctx, e.runtime.snapshotSpillLimit())
			if err != nil {
				return nil, nil, err
			}
			fastZipArchive = nil
		} else {
			encSource = src
		}
	}
	deleted := maps.Clone(e.source.reader.deleted)
	for name := range parts {
		delete(deleted, cleanPackagePath(name))
	}
	reader := &Reader{zip: zipArchive, fastZip: fastZipArchive, encrypted: encSource, sourceFile: e.source.reader.sourceFile, memoryID: e.ensureMemoryID(), files: files, deleted: deleted, encryption: e.encryption, documentIndex: e.source.reader.documentIndex, selectedVersion: e.source.reader.selectedVersion, pageContents: e.source.reader.pageContents, runtime: e.runtime, compatibility: e.compatibility}
	if err := reader.initRootContext(ctx); err != nil {
		reader.releaseZipScratch()
		return nil, nil, err
	}
	if _, err := reader.docContext(ctx); err != nil {
		reader.releaseZipScratch()
		return nil, nil, err
	}
	for name, header := range e.source.reader.pageHeaderCache {
		if _, changed := parts[name]; !changed {
			reader.pageHeaderCache[name] = header
		}
	}
	return reader, retired, nil
}

// writeStagedPage 将已预压缩页面或落盘暂存媒体按原始压缩流直写ZIP，避免二次缓冲与重复压缩
// 入参: archive 输出ZIP归档, header 条目头, page 暂存句柄
// 返回: error 写入或取消错误
func (e *Editor) writeStagedPage(archive *zip.Writer, header zip.FileHeader, page *editorStagedPage) error {
	if e.output != nil && e.output.options.Mode != CompressionUnchanged {
		if err := editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0); err != nil {
			return err
		}
	}
	method := page.method
	compSize := page.compSize
	if compSize == 0 {
		compSize = uint64(len(page.data))
	}
	prepareOutputHeader(&header, method, page.size, compSize, page.checksum)
	entry, err := archive.CreateRaw(&header)
	if err != nil {
		return err
	}
	if page.filePath != "" {
		raw, openErr := page.openRaw()
		if openErr != nil {
			return openErr
		}
		var ctx context.Context
		if e.output != nil {
			ctx = e.output.ctx
		}
		buf := make([]byte, 64<<10)
		_, copyErr := io.CopyBuffer(entry, imageInput{ReadCloser: raw, ctx: ctx}, buf)
		closeErr := raw.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	} else {
		for offset := 0; offset < len(page.data); {
			if e.output != nil {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
			}
			end := min(offset+64<<10, len(page.data))
			if n, err := entry.Write(page.data[offset:end]); err != nil {
				return err
			} else if n != end-offset {
				return io.ErrShortWrite
			}
			offset = end
		}
	}
	if e.output != nil && e.output.options.Mode != CompressionUnchanged {
		e.output.completed++
		return editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0)
	}
	return nil
}

// cleanup 释放落盘暂存的临时文件并清零一次性密流密钥，可安全重复调用
func (p *editorStagedPage) cleanup() {
	if p == nil {
		return
	}
	if len(p.key) > 0 {
		clear(p.key)
		p.key = nil
	}
	clear(p.nonce[:])
	p.block = nil
	if p.filePath == "" {
		return
	}
	_ = os.Remove(p.filePath)
	p.filePath = ""
}

// openRaw 按存储顺序打开落盘暂存文件的原始流，若为加密落盘则透明包装流式SM4-CTR解密读取器
// 返回: io.ReadCloser 原始字节流, error 打开错误
func (p *editorStagedPage) openRaw() (io.ReadCloser, error) {
	f, err := os.Open(p.filePath)
	if err != nil {
		return nil, err
	}
	if p.block != nil {
		return &stagedCTRFileReader{file: f, block: p.block, nonce: p.nonce}, nil
	}
	return f, nil
}

// open 流式读取暂存页面或落盘暂存文件，仅用于无法完整收集编码引用的分支
// 返回: io.ReadCloser 原始字节流
func (p *editorStagedPage) open() io.ReadCloser {
	if p.filePath != "" {
		raw, err := p.openRaw()
		if err != nil {
			return &errReadCloser{err: err}
		}
		if p.method == zip.Deflate {
			return &stagedFlateFileReader{base: raw, reader: &pooledGfxFlateReadCloser{reader: gfxgo.AcquireFlateReader(raw)}}
		}
		return raw
	}
	if p.method != zip.Deflate {
		return io.NopCloser(bytes.NewReader(p.data))
	}
	return &pooledGfxFlateReadCloser{reader: gfxgo.AcquireFlateReader(bytes.NewReader(p.data))}
}

// Read 从加密落盘暂存文件按偏移流式解密读取字节
// 入参: dst 目标缓冲
// 返回: int 读取字节数, error 读取错误
func (r *stagedCTRFileReader) Read(dst []byte) (int, error) {
	n, err := r.file.Read(dst)
	if n > 0 && r.block != nil {
		xorSnapshotCTR(r.block, r.nonce, r.offset, dst[:n], dst[:n])
		r.offset += int64(n)
	}
	return n, err
}

// Close 关闭底层暂存文件描述符
// 返回: error 关闭错误
func (r *stagedCTRFileReader) Close() error {
	return r.file.Close()
}

// Read 从压缩文件流中读取解压数据
// 入参: p 目标缓冲
// 返回: int 读取字节数, error 读取错误
func (r *stagedFlateFileReader) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

// Close 同步关闭解压器与底层文件句柄
// 返回: error 首个关闭错误
func (r *stagedFlateFileReader) Close() error {
	err1 := r.reader.Close()
	err2 := r.base.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// release 释放输出引用并归还压缩器至gfxgo全局强热池
func (s *editorPageStager) release() {
	if s.compressor == nil {
		return
	}
	gfxgo.ReleaseFlateWriter(s.compressor)
	s.compressor = nil
}

// encode 边编码边按写出模式压缩或直接存储自产页面，同步收集引用及用字
// 入参: editor 保存快照, page 页面内容, references 本次引用扫描
// 返回: *editorStagedPage 暂存页面, error 编码或取消错误
func (s *editorPageStager) encode(editor *Editor, page PageContent, references *editorReferenceScan) (*editorStagedPage, error) {
	var data bytes.Buffer
	storeOnly := editor.output != nil && editor.output.storeOnly
	var target io.Writer
	if storeOnly {
		target = &data
	} else {
		if s.compressor == nil {
			if editor.output != nil && editor.output.options.Mode != CompressionUnchanged {
				s.compressor = acquireOutputDeflater(&data)
			} else {
				s.compressor = acquireDefaultDeflater(&data)
			}
		} else {
			s.compressor.Reset(&data)
		}
		target = s.compressor
	}
	output := editorPageEncoding{writer: target}
	x := acquireOFDXML(&output, false)
	defer releaseOFDXML(x)
	x.references = references
	if editor.output != nil {
		x.ctx = editor.output.ctx
	}
	x.page(page)
	if err := x.finish(); err != nil {
		return nil, err
	}
	if !storeOnly {
		if err := s.compressor.Close(); err != nil {
			return nil, err
		}
	}
	if !x.checkContext() {
		return nil, x.err
	}
	method := uint16(zip.Deflate)
	if storeOnly {
		method = zip.Store
	}
	return &editorStagedPage{data: data.Bytes(), method: method, size: output.size, compSize: uint64(data.Len()), checksum: output.checksum}, nil
}

// Write 写入页面字节并统计实际接收的部分
// 入参: data 未压缩编码数据
// 返回: int 实际字节数, error 写入或短写错误
func (w *editorPageEncoding) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.size += uint64(n)
	w.checksum = crc32.Update(w.checksum, crc32.IEEETable, data[:n])
	if n != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}
