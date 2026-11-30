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
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// editorResourceScope 记录资源索引的文档归属链，引用集合只读
type editorResourceScope struct {
	parent int
	refs   *editorResourceRefs
}

// editorScanKey 按来源、文件路径及本次覆盖内容区分引用扫描结果
type editorScanKey struct {
	reader          *Reader
	name            string
	digest          [32]byte
	customTagDigest [32]byte
	staged          *editorStagedPage
	replaced        bool
	customTag       bool
}

// editorSourceScanKey 按不可变原包路径及标引摘要区分只读引用扫描结果
type editorSourceScanKey struct {
	name            string
	customTagDigest [32]byte
	customTag       bool
}

// editorScanValue 保存只读文件引用及资源索引标识
type editorScanValue struct {
	refs     *editorResourceRefs
	resource bool
}

// scanEditorResources 优先扫描结构依赖，原始数据不按XML解析，孤立文件仍保留引用检查
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 扫描进度, collect 是否保留各文件的资源引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可安全优化, error 读取或取消错误
func scanEditorResources(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	return scanEditorResourceFiles(ctx, reader, parts, generated, names, nil, progress, collect, nil)
}

// scanEditorResourceFiles 扫描文件依赖，可复用同次输出的独立文件结果
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用, cache 本次扫描缓存
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func scanEditorResourceFiles(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names, retired map[string]bool, progress editorProgress, collect bool, cache *renderCache[editorScanKey, editorScanValue]) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	return scanEditorResourceFilesWithSource(ctx, reader, parts, generated, names, retired, progress, collect, cache, nil, nil)
}

// buildOutputLowerIndex 为已构建的物理路径索引生成唯一小写映射，存在冲突的小写键标记为歧义
// 入参: actual 规范化物理路径映射
// 返回: map[string]string 小写路径到物理路径的映射
func buildOutputLowerIndex(actual map[string]string) map[string]string {
	lower := make(map[string]string, len(actual))
	for key := range actual {
		lk := strings.ToLower(key)
		if prev, exists := lower[lk]; exists && prev != key {
			lower[lk] = ambiguousLowerPath
			continue
		}
		lower[lk] = key
	}
	return lower
}

// buildOutputPathIndex 从条目集合构建物理路径索引及可选忽略大小写索引
// 入参: names 包内条目路径集合, ignoreCase 是否构建忽略大小写索引
// 返回: map[string]string 规范化物理路径映射, map[string]string 小写路径映射, bool 是否无重复冲突
func buildOutputPathIndex(names map[string]bool, ignoreCase bool) (map[string]string, map[string]string, bool) {
	actual := make(map[string]string, len(names))
	for _, name := range slices.Sorted(maps.Keys(names)) {
		key := cleanPackagePath(name)
		if prior, ok := actual[key]; ok && prior != name {
			return nil, nil, false
		}
		actual[key] = name
	}
	if !ignoreCase {
		return actual, nil, true
	}
	return actual, buildOutputLowerIndex(actual), true
}

// resolveOutputPath 在忽略大小写非标准兼容模式下将逻辑路径唯一映射至输出物理路径键
// 入参: actual 规范化物理路径映射, lower 小写路径映射, target 待解析路径
// 返回: string 归一化后的路径键
func resolveOutputPath(actual, lower map[string]string, target string) string {
	clean := cleanPackagePath(target)
	if clean == "" || clean == "." {
		return clean
	}
	if _, ok := actual[clean]; ok {
		return clean
	}
	if lower != nil {
		if mapped := lower[strings.ToLower(clean)]; mapped != "" && mapped != ambiguousLowerPath {
			return mapped
		}
	}
	return clean
}

// normalizeEditorResourceRefs 复制扫描引用并将其中的包内路径键统一归一化为输出物理路径键
// 入参: src 原扫描引用, actual 规范化物理路径映射, lower 小写路径映射
// 返回: *editorResourceRefs 归一化后的引用副本
func normalizeEditorResourceRefs(src *editorResourceRefs, actual, lower map[string]string) *editorResourceRefs {
	if src == nil || lower == nil {
		return src
	}
	out := *src
	if len(src.files) != 0 {
		out.files = make(map[string]bool, len(src.files))
		for k, v := range src.files {
			out.files[resolveOutputPath(actual, lower, k)] = v
		}
	}
	if len(src.versions) != 0 {
		out.versions = make(map[string]bool, len(src.versions))
		for k, v := range src.versions {
			out.versions[resolveOutputPath(actual, lower, k)] = v
		}
	}
	if len(src.documents) != 0 {
		out.documents = make(map[string]bool, len(src.documents))
		for k, v := range src.documents {
			out.documents[resolveOutputPath(actual, lower, k)] = v
		}
	}
	if len(src.roles) != 0 {
		out.roles = make(map[string]int, len(src.roles))
		for k, v := range src.roles {
			out.roles[resolveOutputPath(actual, lower, k)] |= v
		}
	}
	if len(src.customTagFiles) != 0 {
		out.customTagFiles = make(map[string][]CustomTag, len(src.customTagFiles))
		for k, tags := range src.customTagFiles {
			target := resolveOutputPath(actual, lower, k)
			for _, tag := range tags {
				out.addCustomTagFile(target, tag)
			}
		}
	}
	if len(src.definitions) != 0 {
		out.definitions = make(map[string]*editorResourceRefs, len(src.definitions))
		for id, def := range src.definitions {
			out.definitions[id] = normalizeEditorResourceRefs(def, actual, lower)
		}
	}
	return &out
}

// scanEditorResourceFilesWithSource 扫描文件依赖，优先复用不可变原包级只读缓存与同次输出缓存
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用, cache 本次扫描缓存, sourceReader 不可变原包阅读器, sourceCache 原包级只读扫描缓存
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func scanEditorResourceFilesWithSource(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names, retired map[string]bool, progress editorProgress, collect bool, cache *renderCache[editorScanKey, editorScanValue], sourceReader *Reader, sourceCache *renderCache[editorSourceScanKey, editorScanValue]) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	refs := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage), definedIDs: make(map[string]int), roles: make(map[string]int), documents: make(map[string]bool), versions: make(map[string]bool)}
	var resources []string
	var references map[string]*editorResourceRefs
	if collect {
		references = make(map[string]*editorResourceRefs)
	}
	ordered := slices.Sorted(maps.Keys(names))
	actual, lower, ok := buildOutputPathIndex(names, reader != nil && reader.compatibility.IgnorePathCase)
	if !ok {
		return nil, nil, nil, false, nil
	}
	queue := []string{"OFD.xml"}
	if reader != nil && reader.ofd.DocBody[reader.documentIndex].versioned {
		entry, err := reader.DocumentRootContext(ctx)
		if err != nil {
			return nil, nil, nil, false, err
		}
		queue = append(queue, entry)
	}
	seen := make(map[string]bool)
	scannedCustomTags := make(map[string][]CustomTag)
	var deferredRetired []string
	sharedRefs := *refs
	position, pending, completed := 0, 0, 0
	for pending < len(queue) || position < len(ordered) || len(deferredRetired) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, false, err
		}
		var key string
		if pending < len(queue) {
			key = resolveOutputPath(actual, lower, queue[pending])
			pending++
		} else if position < len(ordered) {
			key = cleanPackagePath(ordered[position])
			position++
			if !seen[key] && retired[key] {
				if _, hasPart := parts[actual[key]]; !hasPart && !refs.files[key] && refs.roles[key] == 0 && len(refs.customTagFiles[key]) == 0 {
					deferredRetired = append(deferredRetired, key)
					continue
				}
			}
		} else {
			key = deferredRetired[0]
			deferredRetired = deferredRetired[1:]
			if !refs.files[key] && refs.roles[key] == 0 && len(refs.customTagFiles[key]) == 0 {
				continue
			}
		}
		name, included := actual[key]
		if !included {
			if !strings.EqualFold(key, "OFD.xml") || reader == nil {
				continue
			}
			name = reader.resolvePackagePath("OFD.xml")
			key = cleanPackagePath(name)
		}
		if seen[key] || strings.HasSuffix(name, "/") || refs.roles[key] == packageReferenceData && len(refs.customTagFiles[key]) == 0 {
			continue
		}
		seen[key] = true
		if included {
			if err := progress.report("references", completed, len(ordered)); err != nil {
				return nil, nil, nil, false, err
			}
			completed++
		}
		data, replaced := parts[name]
		known := generated[name]
		local := known.refs
		customTagMeta := slices.Clone(refs.customTagFiles[key])
		isCustomTag := len(customTagMeta) != 0
		if isCustomTag {
			scannedCustomTags[key] = customTagMeta
		}
		resource, safe, shared := false, true, false
		if isCustomTag || !replaced || local == nil || !known.matches(data) {
			var customTagDigest [32]byte
			if isCustomTag {
				customTagDigest = customTagsScanDigest(customTagMeta)
			}
			isImmutable := sourceCache != nil && !replaced && reader != nil && sourceReader != nil && reader.files[key] == nil && reader.zip == sourceReader.zip && reader.encryptedSource() == sourceReader.encryptedSource()
			var sourceKey editorSourceScanKey
			var scanKey editorScanKey
			var cached editorScanValue
			var found bool
			if isImmutable {
				sourceKey = editorSourceScanKey{name: key, customTagDigest: customTagDigest, customTag: isCustomTag}
				cached, found = sourceCache.get(sourceKey)
			}
			if !found && cache != nil {
				scanKey = editorScanKey{reader: reader, name: name, replaced: replaced, staged: known.staged, customTag: isCustomTag, customTagDigest: customTagDigest}
				if replaced {
					scanKey.digest = sha256.Sum256(data)
				}
				cached, found = cache.get(scanKey)
			}
			if found {
				local, resource = cached.refs, cached.resource
			} else {
				shared = lower == nil && cache == nil && !isImmutable && included && !collect
				if shared {
					sharedRefs.roles = nil
					sharedRefs.customTagFiles = nil
					sharedRefs.fontUnsafe = false
					local = &sharedRefs
				} else {
					local = &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
				}
				var input io.ReadCloser
				if replaced {
					if data == nil && known.staged != nil {
						input = known.staged.open()
					} else {
						input = io.NopCloser(bytes.NewReader(data))
					}
				} else {
					var err error
					input, err = reader.openFile(name)
					if err != nil {
						return nil, nil, nil, false, err
					}
				}
				if isCustomTag {
					safe = local.scanCustomTagEntries(ctx, input, name, customTagMeta)
				} else {
					resource, safe = local.scanContext(ctx, input, name)
				}
				input.Close()
				if safe && ctx.Err() == nil {
					value := editorScanValue{refs: local, resource: resource}
					if isImmutable {
						sourceCache.put(sourceKey, value, value.memorySize()+len(key))
					} else if cache != nil {
						cache.put(scanKey, value, value.memorySize()+len(name))
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, false, err
		}
		if !safe {
			return nil, nil, nil, false, nil
		}
		if lower != nil {
			local = normalizeEditorResourceRefs(local, actual, lower)
		}
		for _, target := range slices.Sorted(maps.Keys(local.roles)) {
			role := local.roles[target]
			refs.roles[target] |= role
			if role&packageReferenceXML != 0 {
				queue = append(queue, target)
			}
		}
		for _, target := range slices.Sorted(maps.Keys(local.customTagFiles)) {
			for _, tag := range local.customTagFiles[target] {
				refs.addCustomTagFile(target, tag)
			}
			queue = append(queue, target)
		}
		if !included {
			continue
		}
		if !shared {
			refs.merge(local)
		} else if local.fontUnsafe {
			refs.fontUnsafe = true
		}
		if resource {
			resources = append(resources, name)
		}
		if collect {
			references[name] = local
		}
	}
	for target, tags := range refs.customTagFiles {
		if seen[target] && !slices.Equal(scannedCustomTags[target], tags) {
			return nil, nil, nil, false, nil
		}
	}
	for name, role := range refs.roles {
		if role&packageReferenceData != 0 && seen[name] && actual[name] != "" {
			return nil, nil, nil, false, nil
		}
	}
	if refs.fontUnsafe {
		for _, usage := range refs.fonts {
			usage.unsafe = true
		}
		for name, item := range references {
			cloned := *item
			cloned.fontUnsafe = true
			if len(item.fonts) != 0 {
				cloned.fonts = make(map[string]*editorFontUsage, len(item.fonts))
				for id, usage := range item.fonts {
					if usage != nil {
						copied := *usage
						copied.unsafe = true
						cloned.fonts[id] = &copied
					}
				}
			}
			references[name] = &cloned
		}
	}
	if err := progress.report("references", len(ordered), len(ordered)); err != nil {
		return nil, nil, nil, false, err
	}
	return refs, resources, references, true, ctx.Err()
}

// editorResourceElement 返回标准资源集合中的声明元素名称
// 入参: group 资源集合名称
// 返回: string 声明元素名称，未知集合返回空值
func editorResourceElement(group string) string {
	switch group {
	case "Fonts":
		return "Font"
	case "MultiMedias":
		return "MultiMedia"
	case "ColorSpaces":
		return "ColorSpace"
	case "DrawParams":
		return "DrawParam"
	case "CompositeGraphicUnits":
		return "CompositeGraphicUnit"
	}
	return ""
}

// editorResourceDefinitions 单次流式读取资源声明依赖，保留历史索引和非图像媒体
// 入参: ctx 取消上下文, data 资源索引内容, name 文件路径, source 扫描结果, preserved 是否保留全部声明
// 返回: *editorResourceRefs 含声明依赖的引用，无法安全分析时为空, error 解析或取消错误
func editorResourceDefinitions(ctx context.Context, data []byte, name string, source *editorResourceRefs, preserved bool) (*editorResourceRefs, error) {
	result := *source
	result.ids, result.fonts = make(map[string]bool), nil
	result.definitions = make(map[string]*editorResourceRefs)
	outer := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
	scan := editorReferenceScan{ctx: ctx, refs: outer, name: name, safe: true}
	input := bufio.NewReader(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if found, err := editorXMLPrefix(input); err != nil || !found {
		return nil, err
	}
	decoder := xml.NewDecoder(input)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := decoder.Token()
		if err == io.EOF {
			if !scan.seen || len(scan.stack) != 0 {
				return nil, nil
			}
			return &result, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		depth := len(scan.stack)
		if node, ok := token.(xml.StartElement); ok {
			if depth == 0 && node.Name.Local != "Res" || depth == 1 && editorResourceElement(node.Name.Local) == "" {
				return nil, nil
			}
			if depth == 2 {
				kind := editorResourceElement(scan.stack[1])
				var id, mediaType string
				for _, attr := range node.Attr {
					if attr.Name.Space == "" {
						switch attr.Name.Local {
						case "ID":
							id = editorResourceID(attr.Value)
						case "Type":
							mediaType = attr.Value
						}
					}
				}
				if node.Name.Local != kind || id == "" || result.definitions[id] != nil {
					return nil, nil
				}
				refs := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
				result.definitions[id] = refs
				scan.refs = refs
				if preserved || kind == "MultiMedia" && mediaType != "Image" {
					result.ids[id] = true
				}
			}
		}
		if !scan.accept(token) {
			return nil, ctx.Err()
		}
		if _, end := token.(xml.EndElement); end && depth == 3 {
			scan.refs = outer
		}
	}
}

// resourceReferenceScopes 按文档归集引用，归属相同的资源索引复用只读结果
// 入参: ctx 取消上下文, documents 文档入口, resources 资源索引, references 文件引用, selected 限定的文档入口，空值统计全部文档
// 返回: map[string]*editorResourceRefs 各资源索引的引用，依赖不完整或引用无法归属时为空, error 取消错误
func resourceReferenceScopes(ctx context.Context, documents map[string]bool, resources []string, references map[string]*editorResourceRefs, selected string) (map[string]*editorResourceRefs, error) {
	indexes := make(map[string]bool, len(resources))
	for _, name := range resources {
		indexes[name] = true
	}
	used := make(map[string]bool)
	owners := make(map[string]int)
	groups := []editorResourceScope{{}}
	groupIDs := make(map[editorResourceScope]int)
	for _, entry := range slices.Sorted(maps.Keys(documents)) {
		scope := map[string]bool{entry: true}
		queue := []string{entry}
		refs := &editorResourceRefs{ids: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
		definitions := make(map[string]*editorResourceRefs)
		definedCounts := make(map[string]int)
		conflictIDs := make(map[string]bool)
		for position := 0; position < len(queue); position++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := queue[position]
			source := references[name]
			if source == nil {
				return nil, ctx.Err()
			}
			used[name] = true
			if selected == "" || selected == entry {
				refs.merge(&editorResourceRefs{ids: source.ids, fonts: source.fonts})
				for id, count := range source.definedIDs {
					definedCounts[id] += count
					if definedCounts[id] > 1 {
						conflictIDs[id] = true
					}
				}
				for id, definition := range source.definitions {
					if definitions[id] != nil {
						conflictIDs[id] = true
						merged := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
						merged.merge(definitions[id])
						merged.merge(definition)
						definitions[id] = merged
					} else {
						definitions[id] = definition
					}
				}
			}
			for target, role := range source.roles {
				if role&packageReferenceXML != 0 && !scope[target] {
					scope[target] = true
					queue = append(queue, target)
				}
			}
			for target := range source.customTagFiles {
				if references[target] != nil && !scope[target] {
					scope[target] = true
					queue = append(queue, target)
				}
			}
		}
		if selected != "" && selected != entry {
			continue
		}
		for id := range conflictIDs {
			refs.fontUsage(id).unsafe = true
			if len(definitions) != 0 {
				refs.ids[id] = true
			}
		}
		var pending []string
		if len(definitions) != 0 {
			pending = slices.Collect(maps.Keys(refs.ids))
		}
		for position := 0; position < len(pending); position++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if definition := definitions[pending[position]]; definition != nil {
				for id := range definition.ids {
					if !refs.ids[id] {
						pending = append(pending, id)
					}
				}
				refs.merge(&editorResourceRefs{ids: definition.ids, fonts: definition.fonts})
			}
		}
		for name := range scope {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !indexes[name] {
				continue
			}
			key := editorResourceScope{parent: owners[name], refs: refs}
			id := groupIDs[key]
			if id == 0 {
				id = len(groups)
				groups = append(groups, key)
				groupIDs[key] = id
			}
			owners[name] = id
		}
	}
	for name, refs := range references {
		if !used[name] && (len(refs.ids) != 0 || len(refs.fonts) != 0 || indexes[name]) {
			return nil, nil
		}
	}
	result := make(map[string]*editorResourceRefs, len(owners))
	merged := make(map[int]*editorResourceRefs)
	for name, id := range owners {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		refs := merged[id]
		if refs == nil {
			refs = groups[id].refs
			if groups[id].parent != 0 {
				refs = &editorResourceRefs{ids: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
				for next := id; next != 0; next = groups[next].parent {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					refs.merge(groups[next].refs)
				}
			}
			merged[id] = refs
		}
		result[name] = refs
	}
	return result, ctx.Err()
}

// customTagsScanDigest 计算标引入口元数据的无歧义摘要，防止缓存跨不同标引声明混用
// 入参: tags 关联的标引入口列表
// 返回: [32]byte 元数据摘要
func customTagsScanDigest(tags []CustomTag) [32]byte {
	hash := sha256.New()
	for _, tag := range tags {
		for _, field := range []string{tag.TypeID, tag.NameSpace, tag.SchemaLoc} {
			hash.Write([]byte(strconv.Itoa(len(field)) + ":" + field + ";"))
		}
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum
}

// memorySize 估算文件引用的键与字体用字集合，不保留XML原文
// 返回: int 内存成本
func (v editorScanValue) memorySize() int {
	cost := 256
	for _, values := range []map[string]bool{v.refs.ids, v.refs.files, v.refs.versions, v.refs.documents} {
		for key := range values {
			cost += 64 + len(key)
		}
	}
	for key := range v.refs.roles {
		cost += 64 + len(key)
	}
	for key := range v.refs.definedIDs {
		cost += 64 + len(key)
	}
	for key, tags := range v.refs.customTagFiles {
		cost += 64 + len(key) + 64*len(tags)
	}
	for key, font := range v.refs.fonts {
		cost += 256 + len(key) + 32*(len(font.chars)+len(font.glyphs))
	}
	return cost
}

// scanOutputResources 在一次输出中复用未变化文件的引用，聚合与版本归属仍逐次计算
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 进度, collect 是否保留文件引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func (e *Editor) scanOutputResources(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	return e.scanOutputResourcesWithRetired(ctx, reader, parts, generated, names, nil, progress, collect)
}

// scanOutputResourcesWithRetired 扫描文件引用，对已标记淘汰且无人引用的孤立文件跳过解析
// 入参: ctx 取消上下文, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func (e *Editor) scanOutputResourcesWithRetired(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names, retired map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	var cache *renderCache[editorScanKey, editorScanValue]
	if e.output != nil {
		if e.output.references == nil {
			e.output.references = resourceCache[editorScanKey, editorScanValue](nil, 8<<20)
		}
		cache = e.output.references
	}
	var sourceReader *Reader
	var sourceCache *renderCache[editorSourceScanKey, editorScanValue]
	if e.source != nil && e.source.reader != nil && (e.source.reader.zip != nil || e.source.reader.encryptedSource() != nil) {
		if e.source.scanCache == nil {
			e.source.scanCache = resourceCache[editorSourceScanKey, editorScanValue](e.runtimeResources, 32<<20)
		}
		sourceReader = e.source.reader
		sourceCache = e.source.scanCache
	}
	return scanEditorResourceFilesWithSource(ctx, reader, parts, generated, names, retired, progress, collect, cache, sourceReader, sourceCache)
}
