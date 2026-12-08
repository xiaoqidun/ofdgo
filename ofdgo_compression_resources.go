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
	"fmt"
	"image"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
)

// outputImageKey 区分相同图像的压缩配置和像素需求，不跨写出保留状态
type outputImageKey struct {
	hash    [32]byte
	options CompressionOptions
	size    image.Point
}

// editorProfileReference 记录颜色配置文件所在的资源索引及颜色空间标识
type editorProfileReference struct {
	index string
	id    string
}

// outputResourceSize 获取资源的实际输出大小，优先使用本次改动及已加载数据
// 入参: reader 原包，可为空, parts 输出改动, name 资源路径
// 返回: uint64 未压缩字节数, error 文件不存在
func outputResourceSize(reader *Reader, parts map[string][]byte, name string) (uint64, error) {
	if data, ok := parts[name]; ok {
		return uint64(len(data)), nil
	}
	if reader != nil {
		actual := reader.resolvePackagePath(name)
		if data, ok := reader.files[actual]; ok {
			return uint64(len(data)), nil
		}
		if file, ok := reader.packageFile(actual); ok {
			return file.UncompressedSize64, nil
		}
		if src := reader.encryptedSource(); src != nil {
			if size, ok := src.size(actual); ok {
				return size, nil
			}
		}
	}
	return 0, fmt.Errorf("file not found: %s", name)
}

// outputResourceDigest 流式计算资源摘要，不将原包中的大文件加载到内存
// 入参: ctx 取消上下文, reader 原包，可为空, parts 输出改动, name 资源路径, buffer 复用缓冲
// 返回: [32]byte 内容摘要, error 读取或取消错误
func outputResourceDigest(ctx context.Context, reader *Reader, parts map[string][]byte, name string, buffer []byte) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	var input io.ReadCloser
	if data, ok := parts[name]; ok {
		input = io.NopCloser(bytes.NewReader(data))
	} else {
		if reader == nil {
			return [32]byte{}, fmt.Errorf("file not found: %s", name)
		}
		var err error
		input, err = reader.openFile(name)
		if err != nil {
			return [32]byte{}, err
		}
	}
	hash := sha256.New()
	_, err := io.CopyBuffer(hash, imageInput{ReadCloser: input, ctx: ctx}, buffer)
	closeErr := input.Close()
	if err != nil {
		return [32]byte{}, err
	}
	if closeErr != nil {
		return [32]byte{}, closeErr
	}
	return [32]byte(hash.Sum(nil)), ctx.Err()
}

// resourceFontUsageWithResolver 按已确认的文档作用域合并各字体文件的字符和字形引用，并按需映射至物理路径
// 入参: ctx 取消上下文, resources 资源索引, scoped 各索引的用字范围, read 输出文件读取方法, resolve 路径归一化函数
// 返回: map[string]*editorFontUsage 各字体文件的用字, error 读取或取消错误
func resourceFontUsageWithResolver(ctx context.Context, resources []string, scoped map[string]*editorResourceRefs, read func(string) ([]byte, error), resolve func(string) string) (map[string]*editorFontUsage, error) {
	result := make(map[string]*editorFontUsage)
	protected := make(map[string]bool)
	mapPath := func(p string) string {
		if resolve != nil {
			return resolve(p)
		}
		return p
	}
	for _, name := range resources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		refs := scoped[name]
		if refs == nil {
			continue
		}
		data, err := read(name)
		if err != nil {
			return nil, err
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, err
		}
		for font := range editorResourceNodes(root, "Fonts", "Font") {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			file := font.child("FontFile")
			if file == nil {
				continue
			}
			var value string
			if err := xml.Unmarshal(data[file.start:file.end], &value); err != nil {
				return nil, err
			}
			rawLoc := editorResourceLocation(name, root.attr("BaseLoc"), value)
			rawAlt := cleanPackagePath(resolveResourcePath(name, root.attr("BaseLoc"), value))
			location := mapPath(rawLoc)
			alternate := mapPath(rawAlt)
			id, charset := editorResourceID(font.attr("ID")), font.attr("Charset")
			usage := refs.fonts[id]
			unsafe := refs.fontUnsafe || id == "" || charset != "" && !strings.EqualFold(charset, "unicode") || rawLoc != rawAlt || refs.ids[id] && usage == nil
			for i, path := range [2]string{location, alternate} {
				if i == 1 && path == location {
					continue
				}
				if result[path] == nil {
					result[path] = newEditorFontUsage()
				}
				result[path].merge(usage, unsafe)
			}
		}
		for media := range editorResourceNodes(root, "MultiMedias", "MultiMedia") {
			file := media.child("MediaFile")
			if file == nil {
				continue
			}
			var value string
			if err := xml.Unmarshal(data[file.start:file.end], &value); err != nil {
				return nil, err
			}
			for _, location := range []string{mapPath(editorResourceLocation(name, root.attr("BaseLoc"), value)), mapPath(cleanPackagePath(resolveResourcePath(name, root.attr("BaseLoc"), value)))} {
				protected[location] = true
			}
		}
	}
	for location := range protected {
		if usage := result[location]; usage != nil {
			usage.unsafe = true
		}
	}
	return result, ctx.Err()
}

// compactResourceProfiles 合并相同颜色配置文件，保留颜色空间声明和独立文件引用
// 入参: ctx 取消上下文, reader 原包，可为空, parts 输出改动, profiles 配置文件引用, protected 不可替换的文件, removed 待移除文件
// 返回: error 读取、改写或取消错误
func compactResourceProfiles(ctx context.Context, reader *Reader, parts map[string][]byte, profiles map[string][]editorProfileReference, protected, removed map[string]bool) error {
	if len(profiles) < 2 {
		return ctx.Err()
	}
	seen := make(map[[32]byte]string)
	aliases := make(map[string]string)
	indexes := make(map[string]map[string]string)
	ordered := slices.Sorted(maps.Keys(profiles))
	sizes := make(map[string]uint64, len(profiles))
	counts := make(map[uint64]int)
	for _, name := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		if protected[name] {
			continue
		}
		size, err := outputResourceSize(reader, parts, name)
		if err != nil {
			return err
		}
		sizes[name] = size
		counts[size]++
	}
	var buffer []byte
	for _, name := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		if protected[name] || counts[sizes[name]] < 2 {
			continue
		}
		if buffer == nil {
			buffer = make([]byte, 32*1024)
		}
		key, err := outputResourceDigest(ctx, reader, parts, name, buffer)
		if err != nil {
			return err
		}
		first, found := seen[key]
		if !found {
			seen[key] = name
			continue
		}
		aliases[name] = first
		for _, reference := range profiles[name] {
			if indexes[reference.index] == nil {
				indexes[reference.index] = make(map[string]string)
			}
			indexes[reference.index][reference.id] = first
		}
	}
	updates := make(map[string][]byte, len(indexes))
	for _, name := range slices.Sorted(maps.Keys(indexes)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, ok := parts[name]
		if !ok {
			if reader == nil {
				return fmt.Errorf("file not found: %s", name)
			}
			var err error
			data, err = reader.readFileViewContext(ctx, name)
			if err != nil {
				return err
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return err
		}
		var patches []editorXMLPatch
		for _, group := range root.children {
			if !group.matchesOFD("ColorSpaces") {
				continue
			}
			for _, node := range group.children {
				if err := ctx.Err(); err != nil {
					return err
				}
				location := indexes[name][editorResourceID(node.attr("ID"))]
				if !node.matchesOFD("ColorSpace") || location == "" {
					continue
				}
				patch, err := editorXMLAttributePatch(data, node, "Profile", "/"+location)
				if err != nil {
					return err
				}
				patches = append(patches, patch)
			}
		}
		updates[name] = editorPatchXML(data, patches)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	maps.Copy(parts, updates)
	for name := range aliases {
		removed[name] = true
		delete(parts, name)
	}
	return nil
}

// compressResourceParts 优化输出图片并合并相同资源文件，保留资源标识及各自属性
// 入参: parts 输出改动, reader 原包，可为空, removed 已移除条目
// 返回: error 读取或取消错误
func (e *Editor) compressResourceParts(parts map[string][]byte, reader *Reader, removed map[string]bool) error {
	if reader == nil && e.output != nil && e.output.options.Mode != CompressionUnchanged && !e.output.protected {
		unused, err := e.compactResourceReferences(parts, nil, editorProgress(e.OnWriteProgress), nil, nil)
		if err != nil {
			return err
		}
		maps.Copy(removed, unused)
	}
	return e.compressResourceReferences(parts, reader, removed, nil)
}

// compressResourceReferences 优化资源，复用自产页面引用并流式读取暂存页面
// 版本文件隔离当前入口，其他文档仅优化未受版本保护的资源；结果仅在本次写出内复用
// 入参: parts 输出改动, reader 原包, removed 已移除条目, generated 本次自产页面及引用
// 返回: error 读取或取消错误
func (e *Editor) compressResourceReferences(parts map[string][]byte, reader *Reader, removed map[string]bool, generated map[string]editorGeneratedReferences) error {
	return e.compressResourceReferencesWithConverged(parts, reader, removed, generated, nil)
}

// cloneFontUsageMap 深拷贝资源引用的字体用字集合，避免复用快照时外部修改污染缓存
// 入参: src 源字体用字映射
// 返回: map[string]*editorFontUsage 独立拷贝
func cloneFontUsageMap(src map[string]*editorFontUsage) map[string]*editorFontUsage {
	if src == nil {
		return nil
	}
	dst := make(map[string]*editorFontUsage, len(src))
	for k, v := range src {
		if v == nil {
			dst[k] = nil
			continue
		}
		dst[k] = &editorFontUsage{
			chars:  maps.Clone(v.chars),
			glyphs: maps.Clone(v.glyphs),
			unsafe: v.unsafe,
		}
	}
	return dst
}

// cloneCustomTagFiles 深拷贝标引文件切片映射
// 入参: src 源标引文件映射
// 返回: map[string][]CustomTag 独立拷贝
func cloneCustomTagFiles(src map[string][]CustomTag) map[string][]CustomTag {
	if src == nil {
		return nil
	}
	dst := make(map[string][]CustomTag, len(src))
	for k, v := range src {
		dst[k] = slices.Clone(v)
	}
	return dst
}

// cloneEditorResourceRefs 克隆资源引用快照供调用方安全使用或持久化保存
// 入参: src 源资源引用集合
// 返回: *editorResourceRefs 独立拷贝
func cloneEditorResourceRefs(src *editorResourceRefs) *editorResourceRefs {
	if src == nil {
		return nil
	}
	return &editorResourceRefs{
		ids:            maps.Clone(src.ids),
		files:          maps.Clone(src.files),
		fonts:          cloneFontUsageMap(src.fonts),
		definedIDs:     maps.Clone(src.definedIDs),
		versions:       maps.Clone(src.versions),
		documents:      maps.Clone(src.documents),
		roles:          maps.Clone(src.roles),
		definitions:    clonePerFileRefs(src.definitions),
		customTagFiles: cloneCustomTagFiles(src.customTagFiles),
		fontUnsafe:     src.fontUnsafe,
	}
}

// clonePerFileRefs 克隆逐文件资源引用映射
// 入参: src 源逐文件引用映射
// 返回: map[string]*editorResourceRefs 独立拷贝
func clonePerFileRefs(src map[string]*editorResourceRefs) map[string]*editorResourceRefs {
	if src == nil {
		return nil
	}
	dst := make(map[string]*editorResourceRefs, len(src))
	for k, v := range src {
		dst[k] = cloneEditorResourceRefs(v)
	}
	return dst
}

// outputScanCacheKey 计算当前文件清单、变动XML与落盘暂存资源的指纹，支持会话级单趟扫描快照与超集复用
// 入参: names 扫描范围, parts 输出改动, generated 自产引用与暂存页映射
// 返回: [32]byte 会话快照指纹
func outputScanCacheKey(names map[string]bool, parts map[string][]byte, generated map[string]editorGeneratedReferences) [32]byte {
	h := sha256.New()
	var meta [12]byte
	for _, name := range slices.Sorted(maps.Keys(names)) {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write([]byte{0})
		if data, ok := parts[name]; ok {
			if data == nil {
				_, _ = h.Write([]byte{2})
				if gen, hasGen := generated[name]; hasGen && gen.staged != nil {
					binary.LittleEndian.PutUint64(meta[:8], gen.staged.size)
					binary.LittleEndian.PutUint32(meta[8:], gen.staged.checksum)
					_, _ = h.Write(meta[:])
					_, _ = h.Write([]byte(gen.staged.filePath))
					_, _ = h.Write([]byte{0})
				}
			} else {
				_, _ = h.Write([]byte{1})
				sum := sha256.Sum256(data)
				_, _ = h.Write(sum[:])
			}
		}
	}
	return [32]byte(h.Sum(nil))
}

// scanOutputResourcesSnapshot 优先复用会话级不可变扫描快照，将压缩与多版本字体剪裁收敛为单趟全包扫描
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 进度, collect 是否保留逐文件引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func (e *Editor) scanOutputResourcesSnapshot(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	if e.output != nil && e.output.scan != nil {
		snap := e.output.scan
		key := outputScanCacheKey(names, parts, generated)
		if snap.resScanReady && snap.resScanKey == key && (snap.resScanCollect || !collect) {
			var perFile map[string]*editorResourceRefs
			if collect {
				perFile = clonePerFileRefs(snap.resReferences)
			}
			return cloneEditorResourceRefs(snap.resRefs), slices.Clone(snap.resResources), perFile, snap.resSafe, nil
		}
		refs, resources, references, safe, err := e.scanOutputResources(ctx, reader, parts, generated, names, progress, collect)
		if err != nil {
			return nil, nil, nil, false, err
		}
		snap.resScanReady = true
		snap.resScanKey = key
		snap.resScanCollect = collect
		snap.resRefs = cloneEditorResourceRefs(refs)
		snap.resResources = slices.Clone(resources)
		if collect {
			snap.resReferences = clonePerFileRefs(references)
		} else {
			snap.resReferences = nil
		}
		snap.resSafe = safe
		return refs, resources, references, safe, nil
	}
	return e.scanOutputResources(ctx, reader, parts, generated, names, progress, collect)
}

// compressResourceReferencesWithConverged 优化资源并记录已成功裁剪收敛的字体哈希
// 入参: parts 输出改动, reader 原包, removed 已移除条目, generated 本次自产页面及引用, converged 已裁剪字体哈希输出集合，可为nil
// 返回: error 读取或取消错误
func (e *Editor) compressResourceReferencesWithConverged(parts map[string][]byte, reader *Reader, removed map[string]bool, generated map[string]editorGeneratedReferences, converged map[[32]byte]bool) error {
	if e.output == nil || e.output.options.Mode == CompressionUnchanged || e.output.protected {
		return nil
	}
	generated = e.generatedVectorReferences(parts, generated)
	selected, scope, err := reader.versionResourceFiles(e.output.ctx, parts, generated)
	if err != nil {
		return err
	}
	names := make(map[string]bool)
	if reader != nil {
		for name := range reader.fileIndex {
			names[name] = true
		}
		for name := range reader.files {
			names[name] = true
		}
		if src := reader.encryptedSource(); src != nil {
			for _, name := range src.names() {
				names[name] = true
			}
		}
	}
	for name := range parts {
		names[name] = true
	}
	read := func(name string) ([]byte, error) {
		if err := e.output.ctx.Err(); err != nil {
			return nil, err
		}
		if data, ok := parts[name]; ok {
			return data, nil
		}
		return reader.readFileViewContext(e.output.ctx, name)
	}
	actual := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		key := cleanPackagePath(name)
		if removed[key] || strings.HasSuffix(name, "/") {
			delete(names, name)
			continue
		}
		if prior, ok := actual[key]; ok && prior != name {
			return nil
		}
		actual[key] = name
		if scope != nil && !scope[key] {
			delete(names, name)
			continue
		}
	}
	var lower map[string]string
	if reader != nil && reader.compatibility.IgnorePathCase {
		lower = buildOutputLowerIndex(actual)
	}
	resolve := func(target string) string { return resolveOutputPath(actual, lower, target) }
	collect := reader != nil && reader.DocumentCount() > 1 && e.backends.FontResources != nil
	refs, resources, references, safe, err := e.scanOutputResourcesSnapshot(e.output.ctx, reader, parts, generated, names, nil, collect)
	if err != nil || !safe {
		return err
	}
	currentVersioned := reader != nil && reader.currentVersioned()
	packageVersioned := reader != nil && reader.packageVersioned()
	if packageVersioned {
		var preserved map[string]bool
		if e.output != nil && e.output.scan != nil && e.output.scan.preservedReady {
			preserved = e.output.scan.preservedFiles
		} else {
			preserved, err = reader.versionPreservedFiles(e.output.ctx)
			if err != nil {
				return err
			}
			if e.output != nil && e.output.scan != nil {
				e.output.scan.preservedReady = true
				e.output.scan.preservedFiles = preserved
			}
		}
		for name := range preserved {
			if !currentVersioned || !selected[name] {
				refs.files[name], refs.versions[name] = true, true
			}
		}
	}
	for name := range e.output.protectedFiles {
		refs.files[name] = true
	}
	type resourceFile struct{ key, role string }
	type resourceScope struct {
		role     string
		selected bool
	}
	type resourceSize struct {
		role string
		size uint64
	}
	files := make(map[resourceFile]bool)
	for _, name := range resources {
		data, err := read(name)
		if err != nil {
			return err
		}
		root, err := parseEditorXMLContext(e.output.ctx, data)
		if err != nil {
			return err
		}
		preserved := refs.versions[cleanPackagePath(name)] || e.output.protectedFiles[cleanPackagePath(name)]
		for _, group := range root.children {
			for _, node := range group.children {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				field := ""
				if group.name.Local == "Fonts" && node.name.Local == "Font" {
					field = "FontFile"
				}
				if group.name.Local == "MultiMedias" && node.name.Local == "MultiMedia" {
					field = "MediaFile"
				}
				if field == "" {
					continue
				}
				file := node.child(field)
				if file == nil {
					continue
				}
				var value string
				if err := xml.Unmarshal(data[file.start:file.end], &value); err != nil {
					return err
				}
				rawLoc := editorResourceLocation(name, root.attr("BaseLoc"), value)
				rawAlt := cleanPackagePath(resolveResourcePath(name, root.attr("BaseLoc"), value))
				key := resolve(rawLoc)
				if selected != nil && !selected[cleanPackagePath(name)] && selected[key] {
					continue
				}
				if preserved || field == "MediaFile" && node.attr("Type") != "Image" {
					refs.files[key] = true
					continue
				}
				if rawLoc != rawAlt {
					return nil
				}
				if actual[key] != "" && !refs.files[key] {
					files[resourceFile{key, field}] = true
				}
			}
		}
	}
	var fontUsage map[string]*editorFontUsage
	if references != nil {
		fontUsage, err = reader.compressionFontUsageWithResolver(e.output.ctx, refs.documents, resources, references, read, resolve)
		if err != nil {
			return err
		}
	}
	aliases := make(map[string]string)
	locations := maps.Clone(actual)
	reserved := make(map[string]bool, len(actual)+len(removed)+len(parts))
	for key := range actual {
		reserved[cleanPackagePath(key)] = true
	}
	for name := range removed {
		reserved[cleanPackagePath(name)] = true
	}
	if reader != nil {
		for name := range reader.fileNames {
			reserved[cleanPackagePath(name)] = true
		}
	}
	for name := range parts {
		reserved[cleanPackagePath(name)] = true
	}
	var reservedLower map[string]bool
	if lower != nil {
		reservedLower = make(map[string]bool, len(reserved))
		for name := range reserved {
			reservedLower[strings.ToLower(name)] = true
		}
	}
	formats := make(map[string]string)
	seen := make(map[resourceScope]map[[32]byte]string)
	imageResults := make(map[outputImageKey][]byte)
	imageDigests := make(map[outputImageKey][32]byte)
	imageSources := make(map[string]outputImageSource)
	ordered := slices.Sorted(maps.Keys(actual))
	sizes := make(map[string]uint64, len(files))
	largeCounts := make(map[resourceSize]int)
	var imageKeys []string
	var fontKeys []string
	for _, key := range ordered {
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		font, media := files[resourceFile{key, "FontFile"}], files[resourceFile{key, "MediaFile"}]
		if refs.files[key] || font == media {
			continue
		}
		size, err := outputResourceSize(reader, parts, actual[key])
		if err != nil {
			return err
		}
		sizes[key] = size
		if size > outputOptimizationBufferLimit {
			role := "MediaFile"
			if font {
				role = "FontFile"
			}
			largeCounts[resourceSize{role, size}]++
		} else if media {
			imageKeys = append(imageKeys, key)
		} else if font && e.backends.FontResources != nil {
			if usage := fontUsage[key]; usage != nil && !usage.unsafe && len(usage.chars)+len(usage.glyphs) > 0 {
				fontKeys = append(fontKeys, key)
			}
		}
	}
	load := func(key string) ([]byte, error) {
		if sizes[key] > outputOptimizationBufferLimit {
			return nil, nil
		}
		return read(actual[key])
	}
	if err := e.prepareOutputImages(imageKeys, load, imageResults, imageSources); err != nil {
		return err
	}
	var fontCache editorSourceFontCache
	fontErrors, err := e.prepareOutputFonts(fontKeys, fontUsage, load, &fontCache)
	if err != nil {
		return err
	}
	var hashBuffer []byte
	for _, key := range ordered {
		if refs.files[key] || files[resourceFile{key, "FontFile"}] && files[resourceFile{key, "MediaFile"}] {
			continue
		}
		for _, role := range []string{"FontFile", "MediaFile"} {
			if !files[resourceFile{key, role}] {
				continue
			}
			if err := editorProgress(e.OnWriteProgress).withContext(e.output.ctx).report("compress", e.output.completed, 0); err != nil {
				return err
			}
			if size := sizes[key]; size > outputOptimizationBufferLimit && largeCounts[resourceSize{role, size}] < 2 {
				continue
			}
			source, prefetched := imageSources[key]
			usage := fontUsage[key]
			subset := role == "FontFile" && usage != nil && !usage.unsafe && e.backends.FontResources != nil
			var data []byte
			optimizable := prefetched
			if !prefetched {
				var err error
				if role == "MediaFile" || subset {
					data, err = load(key)
					if err != nil {
						return err
					}
				}
				optimizable = data != nil
				if optimizable {
					source.key.hash = sha256.Sum256(data)
				} else {
					if hashBuffer == nil {
						hashBuffer = make([]byte, 32*1024)
					}
					source.key.hash, err = outputResourceDigest(e.output.ctx, reader, parts, actual[key], hashBuffer)
					if err != nil {
						return err
					}
				}
			}
			if optimizable && subset {
				if fontErr := fontErrors[key]; fontErr != nil {
					return fmt.Errorf("subset font %s: %w", key, fontErr)
				}
				candidate, err := fontCache.subset(e.output.ctx, e.backends.FontResources, data, usage)
				if err != nil {
					return fmt.Errorf("subset font %s: %w", key, err)
				}
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				if len(candidate) != 0 && len(candidate) < len(data) {
					data = candidate
					parts[actual[key]] = data
					source.key.hash = sha256.Sum256(data)
					if converged != nil {
						converged[source.key.hash] = true
					}
				}
			}
			if role == "MediaFile" && optimizable {
				options, demand := e.outputImageOptions(key)
				if !e.imageAlreadyOptimized(source.key.hash, e.output.options) {
					cacheKey := outputImageKey{hash: source.key.hash, options: options, size: demand}
					candidate, cached := imageResults[cacheKey]
					var err error
					if !cached {
						candidate, err = optimizeOutputImage(e.output.ctx, outputImageJob{data: data, key: outputImageKey{options: options, size: demand}})
						if err := e.output.ctx.Err(); err != nil {
							return err
						}
						imageResults[cacheKey] = nil
						if err == nil && len(candidate) < len(data) {
							imageResults[cacheKey] = candidate
						} else {
							candidate = nil
						}
					}
					if candidate != nil {
						data = candidate
						parts[actual[key]] = data
						digest, ok := imageDigests[cacheKey]
						if !ok {
							digest = sha256.Sum256(data)
							imageDigests[cacheKey] = digest
						}
						source.key.hash = digest
					}
					if data != nil {
						source.format = outputImageFormat(data)
					}
					if source.format != "" {
						formats[key] = source.format
						suffix := ".png"
						if source.format == "JPEG" {
							suffix = ".jpg"
						}
						ext := path.Ext(actual[key])
						if !strings.EqualFold(ext, suffix) && !(source.format == "JPEG" && strings.EqualFold(ext, ".jpeg")) {
							if data == nil {
								data, err = read(actual[key])
								if err != nil {
									return err
								}
							}
							stem := strings.TrimSuffix(actual[key], ext)
							name := stem + suffix
							for n := 1; reserved[cleanPackagePath(name)] || reservedLower != nil && reservedLower[strings.ToLower(cleanPackagePath(name))]; n++ {
								name = fmt.Sprintf("%s-%d%s", stem, n, suffix)
							}
							cleanName := cleanPackagePath(name)
							reserved[cleanName] = true
							if reservedLower != nil {
								reservedLower[strings.ToLower(cleanName)] = true
							}
							locations[key] = name
							parts[name] = data
							delete(parts, actual[key])
							removed[key] = true
						}
					}
					if candidate != nil && generated != nil && len(data) >= editorStagedFileThreshold && isPrecompressedOutputData(locations[key], data) {
						targetName := locations[key]
						if staged, stageErr := newEditorStagedFile(data, zip.Store); stageErr == nil {
							if e.output != nil && e.output.scan != nil {
								e.output.scan.trackStagedFile(staged.filePath)
							}
							parts[targetName] = nil
							entry := generated[targetName]
							if entry.staged != nil {
								entry.staged.cleanup()
							}
							entry.staged = staged
							generated[targetName] = entry
						}
					}
				}
			}
			scope := resourceScope{role, selected[key]}
			if seen[scope] == nil {
				seen[scope] = make(map[[32]byte]string)
			}
			hash := source.key.hash
			if first, ok := seen[scope][hash]; ok {
				aliases[key] = first
				removed[key] = true
				delete(parts, locations[key])
				if generated != nil {
					if entry, exists := generated[locations[key]]; exists && entry.staged != nil {
						entry.staged.cleanup()
						delete(generated, locations[key])
					}
				}
			} else {
				seen[scope][hash] = key
			}
		}
	}
	if len(aliases) == 0 && len(formats) == 0 {
		return e.output.ctx.Err()
	}
	for _, name := range resources {
		if refs.versions[cleanPackagePath(name)] || e.output.protectedFiles[cleanPackagePath(name)] {
			continue
		}
		data, err := read(name)
		if err != nil {
			return err
		}
		root, err := parseEditorXMLContext(e.output.ctx, data)
		if err != nil {
			return err
		}
		var patches []editorXMLPatch
		for _, group := range root.children {
			for _, node := range group.children {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				for _, field := range []string{"FontFile", "MediaFile"} {
					file := node.child(field)
					if file == nil {
						continue
					}
					var value string
					if err := xml.Unmarshal(data[file.start:file.end], &value); err != nil {
						return err
					}
					key := resolve(editorResourceLocation(name, root.attr("BaseLoc"), value))
					if selected != nil && !selected[cleanPackagePath(name)] && selected[key] {
						continue
					}
					location := locations[key]
					if first, ok := aliases[key]; ok {
						location = locations[first]
					}
					if location != "" && location != actual[key] {
						var escaped bytes.Buffer
						xml.EscapeText(&escaped, []byte("/"+location))
						patches = append(patches, editorXMLContent(data, file, escaped.Bytes()))
					}
					if field == "MediaFile" && formats[key] != "" && node.attr("Format") != formats[key] {
						patch, err := editorXMLAttributePatch(data, node, "Format", formats[key])
						if err != nil {
							return err
						}
						patches = append(patches, patch)
					}
				}
			}
		}
		if len(patches) > 0 {
			parts[name] = editorPatchXML(data, patches)
		}
	}
	return e.output.ctx.Err()
}

// prepareOutputFonts 有界并发预裁剪独立字体并填充缓存，读取与错误归属保持确定顺序
// 入参: keys 待裁剪字体路径, usages 用字表, load 串行读取方法, cache 字体裁剪缓存
// 返回: map[string]error 各字体路径对应的裁剪错误, error 读取或取消错误
func (e *Editor) prepareOutputFonts(keys []string, usages map[string]*editorFontUsage, load func(string) ([]byte, error), cache *editorSourceFontCache) (map[string]error, error) {
	ctx := e.output.ctx
	workers := conversionWorkers(ctx)
	if len(keys) < 2 || workers <= 1 || e.backends.FontResources == nil {
		return nil, ctx.Err()
	}
	batchLimit := int64(min(int64(workers)*(64<<20), int64(outputImageWorkingSetLimit)))
	var errs map[string]error
	seen := make(map[editorSourceFontKey]bool, len(keys))
	var batch []editorSourceFontTask
	batchOwners := make(map[editorSourceFontKey][]string)
	var batchBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if len(batch) >= 2 {
			taskErrs, err := cache.prepareBatch(ctx, e.backends.FontResources, batch)
			if err != nil {
				return err
			}
			for key, taskErr := range taskErrs {
				if errs == nil {
					errs = make(map[string]error)
				}
				for _, owner := range batchOwners[key] {
					errs[owner] = taskErr
				}
			}
		} else {
			task := batch[0]
			if _, err := cache.subset(ctx, e.backends.FontResources, task.data, usages[task.name]); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if errs == nil {
					errs = make(map[string]error)
				}
				for _, owner := range batchOwners[task.key] {
					errs[owner] = err
				}
			}
		}
		batch = batch[:0]
		clear(batchOwners)
		batchBytes = 0
		return nil
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := load(key)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			continue
		}
		usage := usages[key]
		cacheKey, characters, glyphs := buildEditorSourceFontKey(data, usage)
		if _, cached := (*cache)[cacheKey]; cached {
			continue
		}
		if seen[cacheKey] {
			batchOwners[cacheKey] = append(batchOwners[cacheKey], key)
			continue
		}
		if len(batch) > 0 && batchBytes+int64(len(data)) > batchLimit {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		seen[cacheKey] = true
		batch = append(batch, editorSourceFontTask{name: key, key: cacheKey, data: data, characters: characters, glyphs: glyphs})
		batchOwners[cacheKey] = append(batchOwners[cacheKey], key)
		batchBytes += int64(len(data))
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return errs, ctx.Err()
}

// compressionFontUsageWithResolver 按文档合并共享字体用字并支持将路径归一化为物理条目路径
// 入参: ctx 取消上下文, documents 文档入口, resources 资源索引, references 各文件引用, read 输出文件读取方法, resolve 路径归一化函数
// 返回: map[string]*editorFontUsage 各字体文件的用字，无法确定作用域时为空, error 读取或取消错误
func (r *Reader) compressionFontUsageWithResolver(ctx context.Context, documents map[string]bool, resources []string, references map[string]*editorResourceRefs, read func(string) ([]byte, error), resolve func(string) string) (map[string]*editorFontUsage, error) {
	selected := ""
	if r.currentVersioned() {
		var err error
		selected, err = r.DocumentRootContext(ctx)
		if err != nil {
			return nil, err
		}
		if resolve != nil {
			selected = resolve(selected)
		}
	}
	scoped, err := resourceReferenceScopes(ctx, documents, resources, references, selected)
	if err != nil || scoped == nil {
		return nil, err
	}
	return resourceFontUsageWithResolver(ctx, resources, scoped, read, resolve)
}
