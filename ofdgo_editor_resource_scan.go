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
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"iter"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 资源引用类型，区分无引用、标识引用和文件引用
const (
	editorReferenceNone = iota
	editorReferenceID
	editorReferenceFile
)

// editorVectorUsageLimit 限制单个矢量引用快照的记录数，不限制资源内容
const editorVectorUsageLimit = 4096

// editorResourceRefs 记录资源标识、文件引用及声明依赖，不以页面是否加载判断资源存活
type editorResourceRefs struct {
	ids            map[string]bool
	files          map[string]bool
	fonts          map[string]*editorFontUsage
	definedIDs     map[string]int
	versions       map[string]bool
	documents      map[string]bool
	roles          map[string]int
	definitions    map[string]*editorResourceRefs
	customTagFiles map[string][]CustomTag
	fontUnsafe     bool
}

// editorGeneratedReferences 保存本次输出条目、资源引用及完整图元编号，不跨写出复用
type editorGeneratedReferences struct {
	data    []byte
	refs    *editorResourceRefs
	staged  *editorStagedPage
	objects map[string]bool
}

// editorVectorUsage 保存自产矢量资源的引用快照，内容和路径变化时失效
type editorVectorUsage struct {
	name   string
	digest [32]byte
	refs   *editorResourceRefs
}

// editorReferenceScan 按XML事件收集资源、字体用字和图元编号，未知内容保持完整扫描
type editorReferenceScan struct {
	ctx               context.Context
	refs              *editorResourceRefs
	objects           map[string]bool
	graphicIDs        map[string]bool
	name              string
	base              string
	stack             []string
	fonts             []*editorFontUsage
	text              strings.Builder
	richText          strings.Builder
	richEntry         strings.Builder
	currentCustomTag  CustomTag
	resource          bool
	capture           bool
	externalCustomTag bool
	richHasEntry      bool
	richHasDirectRef  bool
	safe              bool
	seen              bool
}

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

// editorResourceReferenceKind 区分标准标识和文件引用，其他文本不参与资源扫描
// 入参: key 字段名称, resource 是否资源索引
// 返回: int 引用类型
func editorResourceReferenceKind(key string, resource bool) int {
	switch key {
	case "Font", "ResourceID", "Substitution", "ImageMask", "Relative", "DrawParam", "ColorSpace", "DefaultCS", "Thumbnail", "TemplateID", "PageID", "PageRef", "RefId":
		return editorReferenceID
	case "DocRoot", "Signatures", "Cover", "PublicRes", "DocumentRes", "PageRes", "Annotations", "CustomTags", "Attachments", "FileLoc", "FileRef", "Profile", "SignedValue", "SchemaLoc", "ExtendData", "File":
		return editorReferenceFile
	case "BaseLoc":
	case "FontFile", "MediaFile":
	default:
		return editorReferenceNone
	}
	if resource {
		return editorReferenceNone
	}
	return editorReferenceFile
}

// editorResourceID 规范化ST_ID与ST_RefID的十进制表示
// 入参: value 标识文本
// 返回: string 标准十进制标识，无效时为空
func editorResourceID(value string) string {
	if n := len(value); n > 0 && n <= 10 && value[0] >= '1' && value[0] <= '9' {
		var id uint64
		fast := true
		for i := 0; i < n; i++ {
			c := value[i]
			if c < '0' || c > '9' {
				fast = false
				break
			}
			id = id*10 + uint64(c-'0')
		}
		if fast && id <= 0xFFFFFFFF {
			return value
		}
	}
	id, err := strconv.ParseUint(strings.Trim(value, " \t\r\n"), 10, 32)
	if err != nil || id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// normalizeResourceReferences 合并数值等价的资源引用，保留内部非数字标识
// 入参: references 待规范化的引用集合
func normalizeResourceReferences(references map[string]bool) {
	for id, used := range references {
		if key := editorResourceID(id); key != "" && key != id {
			references[key] = references[key] || used
			delete(references, id)
		}
	}
}

// editorResourceNode 按资源标识查找标准资源节点并检查别名冲突
// 入参: root 资源文件根节点, group 资源集合名称, kind 资源类型, id 资源标识
// 返回: *editorXML 资源节点，未找到时为nil
func editorResourceNode(root *editorXML, group, kind, id string) *editorXML {
	nodes := make(map[string]*editorXML)
	for node := range editorResourceNodes(root, group, kind) {
		nodes[node.attr("ID")] = node
	}
	node, _ := resourceValue(nodes, id)
	return node
}

// editorResourceNodes 按原顺序遍历同类资源，包含交错出现的重复集合
// 入参: root 资源文件根节点, group 集合名称, kind 资源类型
// 返回: iter.Seq[*editorXML] 资源节点序列
func editorResourceNodes(root *editorXML, group, kind string) iter.Seq[*editorXML] {
	return func(yield func(*editorXML) bool) {
		for _, collection := range root.children {
			if !collection.matchesOFD(group) {
				continue
			}
			for _, node := range collection.children {
				if node.matchesOFD(kind) && !yield(node) {
					return
				}
			}
		}
	}
}

// editorResourceLocation 按ST_Loc与Res.BaseLoc解析路径，保留路径大小写
// 入参: name 所在XML, base 资源目录, value 路径值
// 返回: string 包内路径
func editorResourceLocation(name, base, value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "/") {
		return cleanPackagePath(value)
	}
	base = strings.ReplaceAll(base, "\\", "/")
	dir := path.Dir(name)
	if strings.HasPrefix(base, "/") {
		dir = cleanPackagePath(base)
	} else {
		dir = path.Join(dir, base)
	}
	return cleanPackagePath(path.Join(dir, value))
}

// isKnownResourceSafeTagMeta 判断标引入口是否属于明确定义引用规则的已知命名空间白名单
// 入参: tag 标引入口描述
// 返回: bool 是否属于已知白名单
func isKnownResourceSafeTagMeta(tag CustomTag) bool {
	if tag.TypeID == structureTypeOfficial {
		return true
	}
	if tag.TypeID == structureTypeInvoice {
		ns := strings.TrimSpace(tag.NameSpace)
		return ns == "" || ns == structureNamespaceEInvoice2016 || ns == InvoiceStandardEDRM2019 || ns == ofdNamespace2016
	}
	switch tag.NameSpace {
	case textNamespace:
		return tag.TypeID == textTagType
	case richTextNamespace:
		return tag.TypeID == richTextTagType
	case tableNamespace:
		return tag.TypeID == tableTagType
	case barcodeNamespace:
		return tag.TypeID == barcodeTagType
	case headerFooterNamespace:
		return tag.TypeID == headerFooterTagType
	case invoiceNamespace:
		return tag.TypeID == invoiceTagType
	case pdfStructureNamespace:
		return tag.TypeID == pdfStructureTagType || tag.TypeID == pdfAuxiliaryTagType
	case pdfInformationNamespace:
		return tag.TypeID == pdfInformationTagType
	case structureNamespaceEGov2013, ofdNamespace2016:
		return true
	case pdfMetadataRDF, pdfMetadataXML:
		return tag.TypeID == pdfMetadataTagType
	default:
		return false
	}
}

// knownResourceSafeCustomTag 核验已解析标引的根节点命名空间符合已知白名单语义，拒绝对未知命名空间臆测引用规则
// 入参: tag 标引入口描述, root 已解析标引根节点
// 返回: bool 是否确认不含隐式直接资源标识引用
func knownResourceSafeCustomTag(tag CustomTag, root *StructureNode) bool {
	if root == nil || !isKnownResourceSafeTagMeta(tag) {
		return false
	}
	if tag.TypeID == pdfMetadataTagType && (tag.NameSpace == pdfMetadataRDF || tag.NameSpace == pdfMetadataXML) && (root.Namespace == pdfMetadataRDF || root.Namespace == pdfMetadataXML) {
		return true
	}
	if strings.TrimSpace(tag.NameSpace) != "" && root.Namespace != tag.NameSpace {
		return false
	}
	if tag.TypeID == structureTypeInvoice {
		if structureInvoiceReferences(root) {
			return true
		}
		return root.Name == "eInvoice" && len(root.Children) == 0 && strings.TrimSpace(root.Text) == "" && (root.Namespace == "" || root.Namespace == structureNamespaceEInvoice2016 || root.Namespace == InvoiceStandardEDRM2019)
	}
	if structureOfficial(tag, root.Namespace) {
		return true
	}
	if strings.TrimSpace(root.Namespace) == "" || root.Namespace != tag.NameSpace {
		return false
	}
	return structureInvoiceReferences(root) || tag.TypeID == pdfAuxiliaryTagType && root.Namespace == pdfStructureNamespace || tag.TypeID == pdfInformationTagType && root.Namespace == pdfInformationNamespace
}

// sourcePageMayShrink 判断已修改原页面是否可能减少原包资源引用或缩减原文文字内容
// 入参: page 当前页面内容, orig 原页面快照
// 返回: bool 是否可能缩减资源引用或文本用字
func sourcePageMayShrink(page PageContent, orig *editorSourcePage) bool {
	if orig == nil || orig.original == nil {
		return false
	}
	if len(orig.original.Actions) != 0 && !actionsEqual(page.Actions, orig.original.Actions) {
		beforeRefs := make(map[string]bool)
		collectActionReferences(orig.original.Actions, beforeRefs)
		normalizeResourceReferences(beforeRefs)
		if len(beforeRefs) != 0 {
			afterRefs := make(map[string]bool)
			collectActionReferences(page.Actions, afterRefs)
			normalizeResourceReferences(afterRefs)
			for id := range beforeRefs {
				if !afterRefs[id] {
					return true
				}
			}
		}
	}
	if len(page.Content.Layer) < len(orig.original.Content.Layer) {
		return true
	}
	for i, origLayer := range orig.original.Content.Layer {
		curLayer := page.Content.Layer[i]
		if curLayer.ID != origLayer.ID {
			return true
		}
		if origLayer.DrawParam != "" && curLayer.DrawParam != origLayer.DrawParam {
			return true
		}
		if len(origLayer.Objects) == 0 {
			continue
		}
		curObjects := make(map[string]GraphicObject, len(curLayer.Objects))
		for _, obj := range curLayer.Objects {
			curObjects[editorObjectID(obj)] = obj
		}
		for _, origObj := range origLayer.Objects {
			curObj, ok := curObjects[editorObjectID(origObj)]
			if !ok {
				return true
			}
			if graphicObjectEqual(origObj, curObj) {
				continue
			}
			if !objectPreservesRefsAndText(origObj, curObj) {
				return true
			}
		}
	}
	return false
}

// objectPreservesRefsAndText 判断对象修改是否保留原有文字内容及全部既有资源引用
// 入参: before 原对象, after 新对象
// 返回: bool 是否未缩减原有资源引用或文本用字
func objectPreservesRefsAndText(before, after GraphicObject) bool {
	if !editorPreservedObject(before, after) {
		return false
	}
	beforeRefs := make(map[string]bool)
	collectObjectReferences(before, beforeRefs)
	delete(beforeRefs, "")
	if len(beforeRefs) == 0 {
		return true
	}
	afterRefs := make(map[string]bool)
	collectObjectReferences(after, afterRefs)
	delete(afterRefs, "")
	normalizeResourceReferences(beforeRefs)
	normalizeResourceReferences(afterRefs)
	for id := range beforeRefs {
		if !afterRefs[id] {
			return false
		}
	}
	return true
}

// editorReferenceTextSafe 判断XML编码是否保持引用文本的Unicode值
// 入参: value 原始引用或字体用字
// 返回: bool 是否无需字符替换
func editorReferenceTextSafe(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, char := range value {
		if char != '\t' && char != '\n' && char != '\r' && (char < 0x20 || char == 0xfffe || char == 0xffff) {
			return false
		}
	}
	return true
}

// scanEditorResources 优先扫描结构依赖，原始数据不按XML解析，孤立文件仍保留引用检查
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 扫描进度, collect 是否保留各文件的资源引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可安全优化, error 读取或取消错误
func scanEditorResources(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	return scanEditorResourceFiles(ctx, reader, parts, generated, names, nil, progress, collect, nil)
}

// scanEditorResourceFiles 扫描文件依赖，可复用同次输出的独立文件结果
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用, cache 本次扫描缓存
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
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用, cache 本次扫描缓存, sourceReader 不可变原包阅读器, sourceCache 原包级只读扫描缓存
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func scanEditorResourceFilesWithSource(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names, retired map[string]bool, progress editorProgress, collect bool, cache *renderCache[editorScanKey, editorScanValue], sourceReader *Reader, sourceCache *renderCache[editorSourceScanKey, editorScanValue]) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	refs := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage), definedIDs: make(map[string]int), roles: make(map[string]int), documents: make(map[string]bool), versions: make(map[string]bool)}
	var resources []string
	var references map[string]*editorResourceRefs
	if collect {
		references = make(map[string]*editorResourceRefs)
	}
	if len(names) == 0 && reader != nil {
		names = reader.ensureFileNames()
	}
	ordered := slices.Sorted(maps.Keys(names))
	actual, lower, ok := buildOutputPathIndex(names, reader != nil && reader.compatibility.ignorePathCase())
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
			isImmutable := sourceCache != nil && !replaced && reader != nil && sourceReader != nil && reader.files[key] == nil && reader.zip == sourceReader.zip && reader.fastZip == sourceReader.fastZip && reader.encryptedSource() == sourceReader.encryptedSource()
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
				if isCustomTag {
					if replaced && data != nil {
						safe = local.scanCustomTagEntriesBytes(ctx, data, name, customTagMeta)
					} else if !replaced && reader != nil {
						view, viewErr := reader.readFileViewContext(ctx, name)
						if viewErr != nil {
							return nil, nil, nil, false, viewErr
						}
						safe = local.scanCustomTagEntriesBytes(ctx, view, name, customTagMeta)
					} else {
						var input io.ReadCloser
						if known.staged != nil {
							input = known.staged.open()
						} else {
							input = io.NopCloser(bytes.NewReader(data))
						}
						safe = local.scanCustomTagEntries(ctx, input, name, customTagMeta)
						input.Close()
					}
				} else {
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
					resource, safe = local.scanContext(ctx, input, name)
					input.Close()
				}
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
// 入参: ctx 取消Context, data 资源索引内容, name 文件路径, source 扫描结果, preserved 是否保留全部声明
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
// 入参: ctx 取消Context, documents 文档入口, resources 资源索引, references 文件引用, selected 限定的文档入口，空值统计全部文档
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

// addCustomTagFile 按路径去重追加标引入口描述
// 入参: target 包内路径, tag 标引入口描述
func (r *editorResourceRefs) addCustomTagFile(target string, tag CustomTag) {
	if target == "" {
		return
	}
	if r.customTagFiles == nil {
		r.customTagFiles = make(map[string][]CustomTag)
	}
	if !slices.Contains(r.customTagFiles[target], tag) {
		r.customTagFiles[target] = append(r.customTagFiles[target], tag)
	}
}

// scanContext 流式收集资源引用，在读取和字体用字处理期间检查取消
// 入参: ctx 取消Context，可为nil, input 文件流, name 包内路径
// 返回: bool 是否资源索引, bool 是否完整收集引用，取消时为false
func (r *editorResourceRefs) scanContext(ctx context.Context, input io.Reader, name string) (bool, bool) {
	if ctx != nil {
		if ctx.Err() != nil {
			return false, false
		}
		input = imageInput{ReadCloser: io.NopCloser(input), ctx: ctx}
	}
	buffer := bufio.NewReader(input)
	found, err := editorXMLPrefix(buffer)
	if err != nil {
		return false, false
	}
	if !found {
		return false, !strings.EqualFold(path.Ext(name), ".xml")
	}
	decoder := xml.NewDecoder(buffer)
	scan := editorReferenceScan{ctx: ctx, refs: r, name: name, safe: true}
	for {
		if ctx != nil && ctx.Err() != nil {
			return false, false
		}
		token, err := decoder.Token()
		if err == io.EOF {
			return scan.resource, scan.seen && len(scan.stack) == 0
		}
		if err != nil {
			return false, false
		}
		if !scan.accept(token) {
			return false, false
		}
	}
}

// scanCustomTagEntries 逐一校验同一标引文件关联的全部入口元数据与根节点语义
// 入参: ctx 取消Context, input 文件流, name 包内路径, tags 关联的标引入口列表
// 返回: bool 是否全部入口均满足安全引用条件
func (r *editorResourceRefs) scanCustomTagEntries(ctx context.Context, input io.Reader, name string, tags []CustomTag) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || len(tags) == 0 {
		return false
	}
	data, err := io.ReadAll(imageInput{ReadCloser: io.NopCloser(input), ctx: ctx})
	if err != nil {
		return false
	}
	return r.scanCustomTagEntriesBytes(ctx, data, name, tags)
}

// scanCustomTagEntriesBytes 直接基于只读内存字节切片校验自定义标引入口与内部资源引用，免除大文件ReadAll拷贝
// 入参: ctx 取消Context, data 标引文件只读字节, name 包内路径, tags 关联的标引入口列表
// 返回: bool 是否全部入口均满足安全引用条件
func (r *editorResourceRefs) scanCustomTagEntriesBytes(ctx context.Context, data []byte, name string, tags []CustomTag) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || len(tags) == 0 {
		return false
	}
	scannedInternal := false
	for _, tag := range tags {
		if ctx.Err() != nil {
			return false
		}
		isText := tag.TypeID == textTagType && tag.NameSpace == textNamespace
		isRich := tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace
		isTable := tag.TypeID == tableTagType && tag.NameSpace == tableNamespace
		isHeaderFooter := tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace
		isBarcode := tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace
		if isText || isRich || isTable || isHeaderFooter || isBarcode {
			if tag.SchemaLoc != "" {
				return false
			}
			matched, err := verifyStructureStream(ctx, data, tag, structureVerifyRootMatch)
			if err != nil || !matched {
				return false
			}
			if !scannedInternal {
				local := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
				if _, safe := local.scanContext(ctx, bytes.NewReader(data), name); !safe {
					return false
				}
				r.merge(local)
				scannedInternal = true
			}
			continue
		}
		safe, err := verifyStructureStream(ctx, data, tag, structureVerifyKnownResource)
		if err != nil || !safe {
			return false
		}
	}
	return ctx.Err() == nil
}

// reference 记录标准资源标识和路径引用，不将普通数字或资源自身ID视为引用
// 入参: name 当前文件, base 资源目录, key 字段, value 值, resource 是否资源索引
func (r *editorResourceRefs) reference(name, base, key, value string, resource bool) {
	kind := editorResourceReferenceKind(key, resource)
	if kind == editorReferenceNone {
		return
	}
	if kind == editorReferenceID {
		if id := editorResourceID(value); id != "" {
			r.ids[id] = true
		}
		return
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	r.files[editorResourceLocation(name, base, value)] = true
	r.files[cleanPackagePath(resolveResourcePath(name, base, value))] = true
}

// merge 合并本次编码已确认的引用，不共享字体用字的可变集合
// 入参: other 独立页面引用
func (r *editorResourceRefs) merge(other *editorResourceRefs) {
	maps.Copy(r.ids, other.ids)
	maps.Copy(r.files, other.files)
	if len(other.roles) != 0 {
		if r.roles == nil {
			r.roles = make(map[string]int)
		}
		for name, role := range other.roles {
			r.roles[name] |= role
		}
	}
	if len(other.documents) != 0 {
		if r.documents == nil {
			r.documents = make(map[string]bool)
		}
		maps.Copy(r.documents, other.documents)
	}
	if len(other.versions) != 0 {
		if r.versions == nil {
			r.versions = make(map[string]bool)
		}
		maps.Copy(r.versions, other.versions)
	}
	for id, usage := range other.fonts {
		r.fontUsage(id).merge(usage, false)
	}
	for target, tags := range other.customTagFiles {
		for _, tag := range tags {
			r.addCustomTagFile(target, tag)
		}
	}
	if len(other.definedIDs) != 0 {
		if r.definedIDs == nil {
			r.definedIDs = make(map[string]int, len(other.definedIDs))
		}
		for id, count := range other.definedIDs {
			r.definedIDs[id] += count
		}
	}
	r.fontUnsafe = r.fontUnsafe || other.fontUnsafe
}

// compactResourceReferences 按文档引用清理输出副本，兼顾新建文档与已有包
// 入参: parts 输出条目, reader 原包，可为空, progress 保存进度回调, generated 自产引用, retired 待移除附件
// 返回: map[string]bool 可移除条目, error 读取或取消错误
func (e *Editor) compactResourceReferences(parts map[string][]byte, reader *Reader, progress editorProgress, generated map[string]editorGeneratedReferences, retired map[string]bool) (map[string]bool, error) {
	prune := e.output != nil && e.output.options.Mode != CompressionUnchanged
	return e.compactResourceReferencesWithPrune(parts, reader, progress, generated, retired, prune)
}

// compactResourceReferencesWithPrune 按指定裁剪模式清理输出资源引用与重复配置文件
// 入参: parts 输出条目, reader 原包，可为空, progress 保存进度回调, generated 自产引用, retired 待移除附件, prune 是否启用压缩期资源裁剪与配置合并
// 返回: map[string]bool 可移除条目, error 读取或取消错误
func (e *Editor) compactResourceReferencesWithPrune(parts map[string][]byte, reader *Reader, progress editorProgress, generated map[string]editorGeneratedReferences, retired map[string]bool, prune bool) (map[string]bool, error) {
	multiple := reader != nil && reader.DocumentCount() > 1
	currentVersioned := reader != nil && reader.currentVersioned()
	packageVersioned := reader != nil && reader.packageVersioned()
	if e.output != nil && e.output.protected {
		return nil, nil
	}
	pruneComposites := prune || e.pruneComposites
	needsCompaction := e.source != nil && e.source.mayShrinkResources || pruneComposites || readerHasUncompactedFonts(reader)
	if !multiple && len(parts) == 0 && len(retired) == 0 && e.revision == 0 && !needsCompaction {
		return nil, nil
	}
	if !multiple && !currentVersioned && !pruneComposites && len(retired) == 0 && e.canSkipResourceCompaction(reader) {
		return nil, nil
	}
	generated = e.generatedVectorReferences(parts, generated)
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	var protectedFiles map[string]bool
	if reader != nil {
		var protected bool
		var err error
		_, protectedFiles, protected, err = e.outputProtection(ctx, reader)
		if err != nil || protected {
			return nil, err
		}
	}
	progress = progress.withContext(ctx)
	selectedVersionFiles, scope, err := reader.versionResourceFiles(ctx, parts, generated)
	if err != nil {
		if multiple && !prune {
			return nil, ctx.Err()
		}
		return nil, err
	}
	names := make(map[string]bool)
	if reader != nil {
		reader.forEachArchivePath(func(name string) bool {
			names[name] = true
			return true
		})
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
	if scope != nil {
		for name := range names {
			if !scope[cleanPackagePath(name)] {
				delete(names, name)
			}
		}
	}
	actual, lower, ok := buildOutputPathIndex(names, reader != nil && reader.compatibility.ignorePathCase())
	if !ok {
		return nil, nil
	}
	refs, resources, references, safe, err := e.scanOutputResourcesWithRetired(ctx, reader, parts, generated, names, retired, progress, multiple || pruneComposites)
	if err != nil {
		return nil, err
	}
	if !safe {
		return nil, nil
	}
	if packageVersioned {
		preserved, err := reader.versionPreservedFiles(ctx)
		if err != nil {
			return nil, err
		}
		for name := range preserved {
			if !currentVersioned || !selectedVersionFiles[name] {
				refs.files[name], refs.versions[name] = true, true
			}
		}
	}
	for name := range protectedFiles {
		refs.files[name] = true
	}
	var scoped map[string]*editorResourceRefs
	if pruneComposites {
		for _, name := range resources {
			data, ok := parts[name]
			if !ok {
				data, err = reader.readFileViewContext(ctx, name)
				if err != nil {
					return nil, err
				}
			}
			cleanName := cleanPackagePath(name)
			indexed, err := editorResourceDefinitions(ctx, data, name, references[name], refs.versions[cleanName] || protectedFiles[cleanName])
			if err != nil || indexed == nil {
				return nil, err
			}
			if lower != nil {
				indexed = normalizeEditorResourceRefs(indexed, actual, lower)
			}
			references[name] = indexed
		}
	}
	if multiple || pruneComposites {
		selected := ""
		if currentVersioned {
			selected, err = reader.DocumentRootContext(ctx)
			if err != nil {
				return nil, err
			}
			selected = resolveOutputPath(actual, lower, selected)
		}
		scoped, err = resourceReferenceScopes(ctx, refs.documents, resources, references, selected)
		if err != nil || scoped == nil {
			return nil, err
		}
	}
	if len(names) == 0 && reader != nil {
		names = reader.ensureFileNames()
	}
	ordered := slices.Sorted(maps.Keys(names))
	removed := maps.Clone(retired)
	if removed == nil {
		removed = make(map[string]bool)
	}
	var usedFiles map[string]bool
	var protectedProfiles map[string]bool
	var profiles map[string][]editorProfileReference
	if pruneComposites {
		usedFiles = make(map[string]bool)
		if prune {
			protectedProfiles = make(map[string]bool)
			profiles = make(map[string][]editorProfileReference)
		}
		for name, source := range references {
			if source.definitions == nil {
				maps.Copy(usedFiles, source.files)
				if prune {
					maps.Copy(protectedProfiles, source.files)
				}
				continue
			}
			cleanName := cleanPackagePath(name)
			usage := scoped[name]
			for id, definition := range source.definitions {
				if refs.versions[cleanName] || protectedFiles[cleanName] || usage == nil || usage.ids[id] {
					maps.Copy(usedFiles, definition.files)
					if prune && (refs.versions[cleanName] || protectedFiles[cleanName] || usage == nil) {
						maps.Copy(protectedProfiles, definition.files)
					}
				}
			}
		}
		for name := range protectedFiles {
			usedFiles[name] = true
			if prune {
				protectedProfiles[name] = true
			}
		}
	} else {
		usedFiles = maps.Clone(refs.files)
	}
	updates := make(map[string][]byte)
	fontFiles := make(map[string]*editorFontUsage)
	for i, name := range resources {
		if err := progress.report("resources", i, len(resources)); err != nil {
			return nil, err
		}
		data, ok := parts[name]
		if !ok {
			var err error
			data, err = reader.readFileViewContext(ctx, name)
			if err != nil {
				return nil, err
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, ctx.Err()
		}
		usageRefs := refs
		if multiple || pruneComposites {
			usageRefs = scoped[name]
		}
		cleanName := cleanPackagePath(name)
		preserved := refs.versions[cleanName] || protectedFiles[cleanName] || usageRefs == nil
		var patches []editorXMLPatch
		for _, group := range root.children {
			var members []editorXMLPatch
			for _, node := range group.children {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				field := ""
				if group.name.Local == "Fonts" && node.name.Local == "Font" {
					field = "FontFile"
				} else if group.name.Local == "MultiMedias" && node.name.Local == "MultiMedia" {
					field = "MediaFile"
				}
				if field == "" && (!prune || node.name.Local != editorResourceElement(group.name.Local)) && !(e.pruneComposites && group.name.Local == "CompositeGraphicUnits" && node.name.Local == "CompositeGraphicUnit") {
					continue
				}
				id := editorResourceID(node.attr("ID"))
				keep := preserved || id == "" || usageRefs.ids[id] || field == "MediaFile" && node.attr("Type") != "Image"
				profile := prune && group.name.Local == "ColorSpaces" && node.name.Local == "ColorSpace"
				if prune && keep && !profile {
					maps.Copy(protectedProfiles, references[name].definitions[id].files)
				}
				var value string
				if file := node.child(field); file != nil {
					if err := xml.Unmarshal(data[file.start:file.end], &value); err != nil {
						return nil, nil
					}
				} else if profile {
					value = node.attr("Profile")
				}
				if rawLoc := editorResourceLocation(name, root.attr("BaseLoc"), value); rawLoc != "" {
					rawAlt := cleanPackagePath(resolveResourcePath(name, root.attr("BaseLoc"), value))
					escaped := rawLoc != rawAlt
					location := resolveOutputPath(actual, lower, rawLoc)
					alternate := resolveOutputPath(actual, lower, rawAlt)
					if field == "FontFile" && !multiple && !currentVersioned && keep {
						var usage *editorFontUsage
						if usageRefs != nil {
							usage = usageRefs.fonts[id]
						}
						charset := node.attr("Charset")
						unsafe := preserved || refs.fontUnsafe || protectedFiles[location] || protectedFiles[alternate] || id == "" || charset != "" && !strings.EqualFold(charset, "unicode") || escaped || usageRefs.definedIDs[id] > 1
						for _, file := range []string{location, alternate} {
							if fontFiles[file] == nil {
								fontFiles[file] = newEditorFontUsage()
							}
							fontFiles[file].merge(usage, unsafe || keep && usage == nil)
						}
					}
					if keep {
						usedFiles[location] = true
						usedFiles[alternate] = true
						if prune {
							if profile && !preserved && !protectedFiles[location] && !escaped {
								profiles[location] = append(profiles[location], editorProfileReference{index: name, id: id})
							} else {
								protectedProfiles[location] = true
								protectedProfiles[alternate] = true
							}
						}
					} else {
						removed[location] = true
					}
				}
				if !keep {
					members = append(members, editorXMLPatch{start: node.start, end: node.end})
				}
			}
			if len(members) > 0 && len(members) == len(group.children) {
				patches = append(patches, editorXMLPatch{start: group.start, end: group.end})
			} else {
				patches = append(patches, members...)
			}
		}
		if len(patches) != 0 {
			updates[name] = editorPatchXML(data, patches)
		}
	}
	if err := progress.report("resources", len(resources), len(resources)); err != nil {
		return nil, err
	}
	for name := range usedFiles {
		delete(removed, name)
	}
	for name := range protectedFiles {
		delete(removed, name)
	}
	var fontCache editorSourceFontCache
	for i, name := range ordered {
		if err := progress.report("fonts", i, len(ordered)); err != nil {
			return nil, err
		}
		key := cleanPackagePath(name)
		usage := fontFiles[key]
		fontRes := e.backendState.fontResource()
		if fontRes == nil || refs.fontUnsafe || usage == nil || usage.unsafe || refs.files[key] || protectedFiles[key] || removed[key] || parts[name] != nil {
			continue
		}
		data, err := reader.readFileViewContext(ctx, name)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		subset, err := fontCache.subset(ctx, fontRes, data, usage)
		if err != nil {
			return nil, fmt.Errorf("subset font %s: %w", name, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if subset != nil {
			updates[name] = subset
		}
	}
	if err := progress.report("fonts", len(ordered), len(ordered)); err != nil {
		return nil, err
	}
	maps.Copy(parts, updates)
	for name := range parts {
		if removed[cleanPackagePath(name)] {
			delete(parts, name)
		}
	}
	if err := compactResourceProfiles(ctx, reader, parts, profiles, protectedProfiles, removed); err != nil {
		return nil, err
	}
	return removed, nil
}

// canSkipResourceCompaction 判断当前未压缩保存是否未发生删除、替换或文本缩减，可安全跳过全包重扫与原包字体重子集化
// 入参: reader 原包阅读器
// 返回: bool 是否允许短路跳过全包资源重扫
func (e *Editor) canSkipResourceCompaction(reader *Reader) bool {
	if e.source == nil || reader == nil || e.source.mayShrinkResources || readerHasUncompactedFonts(reader) {
		return false
	}
	if len(e.removedPages) != 0 || len(e.source.retiredAttachments) != 0 || len(e.source.removedAttachments) != 0 || len(e.source.retiredTemplates) != 0 {
		return false
	}
	if e.source.info.Cover != "" && e.Info.Cover != e.source.info.Cover {
		return false
	}
	if e.outlines != nil && len(e.source.document.Outlines.OutlineElem) != 0 {
		return false
	}
	if len(e.pages) < e.source.pageLen() {
		return false
	}
	for name, data := range reader.files {
		clean := cleanPackagePath(name)
		if initial, ok := e.source.initialFiles[clean]; ok && sameByteSlice(initial, data) {
			continue
		}
		if appended, ok := e.source.appendOnlyFiles[clean]; ok && sameByteSlice(appended, data) {
			continue
		}
		return false
	}
	keptSourceCount := 0
	for _, page := range e.pages {
		orig := e.source.page(page.ID)
		if orig == nil {
			continue
		}
		keptSourceCount++
		if orig.original == nil || sourcePageUntouched(page, orig) {
			continue
		}
		if sourcePageMayShrink(page, orig) {
			return false
		}
	}
	return keptSourceCount == e.source.pageLen()
}

// generatedVectorReferences 合并未改变的自产矢量引用，不修改调用方集合
// 入参: parts 输出条目, generated 本次已知引用
// 返回: map[string]editorGeneratedReferences 本次可复用引用
func (e *Editor) generatedVectorReferences(parts map[string][]byte, generated map[string]editorGeneratedReferences) map[string]editorGeneratedReferences {
	copied := false
	for _, resource := range e.resources {
		if e.output != nil && e.output.ctx.Err() != nil {
			return generated
		}
		data, ok := parts[resource.name]
		if !ok || !resource.usage.matches(resource.name, data) {
			continue
		}
		if !copied {
			generated = maps.Clone(generated)
			if generated == nil {
				generated = make(map[string]editorGeneratedReferences)
			}
			copied = true
		}
		generated[resource.name] = editorGeneratedReferences{data: data, refs: resource.usage.refs}
	}
	return generated
}

// scanOutputResources 在一次输出中复用未变化文件的引用，聚合与版本归属仍逐次计算
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 进度, collect 是否保留文件引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func (e *Editor) scanOutputResources(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	return e.scanOutputResourcesWithRetired(ctx, reader, parts, generated, names, nil, progress, collect)
}

// scanOutputResourcesWithRetired 扫描文件引用，对已标记淘汰且无人引用的孤立文件跳过解析
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, retired 待淘汰路径, progress 进度, collect 是否保留文件引用
// 返回: *editorResourceRefs 全部引用, []string 资源索引, map[string]*editorResourceRefs 文件引用, bool 是否可优化, error 读取或取消错误
func (e *Editor) scanOutputResourcesWithRetired(ctx context.Context, reader *Reader, parts map[string][]byte, generated map[string]editorGeneratedReferences, names, retired map[string]bool, progress editorProgress, collect bool) (*editorResourceRefs, []string, map[string]*editorResourceRefs, bool, error) {
	var cache *renderCache[editorScanKey, editorScanValue]
	if e.output != nil {
		if e.output.references == nil {
			e.output.references = newRenderCache[editorScanKey, editorScanValue](nil, 8<<20)
		}
		cache = e.output.references
	}
	var sourceReader *Reader
	var sourceCache *renderCache[editorSourceScanKey, editorScanValue]
	if e.source != nil && e.source.reader != nil && (e.source.reader.hasArchive() || e.source.reader.encryptedSource() != nil) {
		if e.source.scanCache == nil {
			e.source.scanCache = newRenderCache[editorSourceScanKey, editorScanValue](e.runtime, 32<<20)
		}
		sourceReader = e.source.reader
		sourceCache = e.source.scanCache
	}
	return scanEditorResourceFilesWithSource(ctx, reader, parts, generated, names, retired, progress, collect, cache, sourceReader, sourceCache)
}

// recordAppendOnlyFiles 记录通过纯追加路径写入内存覆盖层的条目，保持快照写时复制隔离
// 入参: files 本次纯追加写入的包内路径及字节切片
func (s *editorSource) recordAppendOnlyFiles(files map[string][]byte) {
	if s == nil || len(files) == 0 {
		return
	}
	next := maps.Clone(s.appendOnlyFiles)
	if next == nil {
		next = make(map[string][]byte, len(files))
	}
	for name, data := range files {
		next[cleanPackagePath(name)] = data
	}
	s.appendOnlyFiles = next
}

// matches 判断条目仍为本次编码结果，空条目与暂存占位不混用
// 入参: data 当前条目数据
// 返回: bool 是否可以复用本次引用
func (r editorGeneratedReferences) matches(data []byte) bool {
	if r.staged != nil {
		return data == nil
	}
	return bytes.Equal(data, r.data)
}

// stagedLeaf 判断暂存页面是否无需改写文件路径，资源标识仍由资源索引解析
// 入参: data 当前条目数据
// 返回: bool 是否为引用完整且不含文件路径的暂存页面
func (r editorGeneratedReferences) stagedLeaf(data []byte) bool {
	return r.staged != nil && data == nil && r.refs != nil && len(r.refs.files) == 0
}

// matches 核对资源路径和完整内容摘要，不以切片地址判断内容
// 入参: name 当前资源路径, data 当前资源内容
// 返回: bool 是否仍可使用编码时的引用
func (u *editorVectorUsage) matches(name string, data []byte) bool {
	return u != nil && u.name == name && u.digest == sha256.Sum256(data)
}

// vectorUsage 保留完整且限额内的自产矢量引用，超限时保存流程重新扫描
// 入参: data 本次编码内容
// 返回: *editorVectorUsage 引用快照，无法复用时为空
func (s *editorReferenceScan) vectorUsage(data []byte) *editorVectorUsage {
	if !s.safe || !s.seen || len(s.stack) != 0 {
		return nil
	}
	count := len(s.refs.ids) + len(s.refs.files) + len(s.refs.fonts)
	for _, usage := range s.refs.fonts {
		count += len(usage.chars) + len(usage.glyphs)
		if count > editorVectorUsageLimit {
			return nil
		}
	}
	if count > editorVectorUsageLimit {
		return nil
	}
	return &editorVectorUsage{name: s.name, digest: sha256.Sum256(data), refs: s.refs}
}

// customTagsDepth 返回栈内合法CustomTags容器的深度索引，不存在时返回-1
// 返回: int 栈内CustomTags索引
func (s *editorReferenceScan) customTagsDepth() int {
	if len(s.stack) > 0 && s.stack[0] == "CustomTags" {
		return 0
	}
	if len(s.stack) > 1 && s.stack[0] == "Document" && s.stack[1] == "CustomTags" {
		return 1
	}
	return -1
}

// accept 共用读取和自产页面的引用判断，不将对象自身标识视为引用
// 入参: token 已解析或已编码的XML事件
// 返回: bool 是否仍可完整判断引用
func (s *editorReferenceScan) accept(token xml.Token) bool {
	if s.ctx != nil && s.ctx.Err() != nil {
		s.safe = false
	}
	if !s.safe {
		return false
	}
	switch token := token.(type) {
	case xml.StartElement:
		plain := token.Name.Space == textNamespace
		rich := token.Name.Space == richTextNamespace
		tbl := token.Name.Space == tableNamespace
		hf := token.Name.Space == headerFooterNamespace
		bc := token.Name.Space == barcodeNamespace
		known := classifyOFDNamespace(token.Name.Space) != ofdXMLUnknown
		if plain {
			known = len(s.stack) == 0 && token.Name.Local == "Text" || len(s.stack) == 1 && s.stack[0] == "Text" && token.Name.Local == "ObjectRef"
		} else if rich {
			if len(s.stack) == 0 {
				known = token.Name.Local == "RichText"
			} else if len(s.stack) == 1 && s.stack[0] == "RichText" {
				if token.Name.Local == "Entry" {
					known = !s.richHasDirectRef && strings.TrimSpace(s.richText.String()) == ""
					if known {
						s.richHasEntry = true
						s.richEntry.Reset()
					}
				} else if token.Name.Local == "ObjectRef" {
					known = !s.richHasEntry
					if known {
						s.richHasDirectRef = true
					}
				} else {
					known = false
				}
			} else if len(s.stack) == 2 && s.stack[0] == "RichText" && s.stack[1] == "Entry" {
				known = token.Name.Local == "ObjectRef"
			} else {
				known = false
			}
		} else if tbl {
			if len(s.stack) == 0 {
				known = token.Name.Local == "Table"
			} else if len(s.stack) == 1 && s.stack[0] == "Table" {
				known = token.Name.Local == "Entry"
				if known {
					s.richEntry.Reset()
				}
			} else if len(s.stack) == 2 && s.stack[0] == "Table" && s.stack[1] == "Entry" {
				known = token.Name.Local == "ObjectRef"
			} else {
				known = false
			}
		} else if hf {
			if len(s.stack) == 0 {
				known = token.Name.Local == "HeaderFooter"
			} else if len(s.stack) == 1 && s.stack[0] == "HeaderFooter" {
				known = token.Name.Local == "Entry"
				if known {
					s.richEntry.Reset()
				}
			} else if len(s.stack) == 2 && s.stack[0] == "HeaderFooter" && s.stack[1] == "Entry" {
				known = token.Name.Local == "ObjectRef"
			} else {
				known = false
			}
		} else if bc {
			if len(s.stack) == 0 {
				known = token.Name.Local == "Barcode"
			} else if len(s.stack) == 1 && s.stack[0] == "Barcode" {
				known = token.Name.Local == "Entry"
				if known {
					s.richEntry.Reset()
				}
			} else if len(s.stack) == 2 && s.stack[0] == "Barcode" && s.stack[1] == "Entry" {
				known = token.Name.Local == "ObjectRef"
			} else {
				known = false
			}
		} else if len(s.stack) > 0 && (s.stack[0] == "RichText" || s.stack[0] == "Text" || s.stack[0] == "Table" || s.stack[0] == "HeaderFooter" || s.stack[0] == "Barcode") {
			known = false
		}
		if token.Name.Local == "CustomTags" {
			known = known && (len(s.stack) == 0 || len(s.stack) == 1 && s.stack[0] == "Document")
		}
		ctDepth := s.customTagsDepth()
		if ctDepth >= 0 {
			known = known && (len(s.stack) == ctDepth+1 && token.Name.Local == "CustomTag" || len(s.stack) == ctDepth+2 && s.stack[ctDepth+1] == "CustomTag" && (token.Name.Local == "FileLoc" || token.Name.Local == "SchemaLoc"))
		} else if token.Name.Local == "CustomTag" {
			known = false
		}
		if !known {
			s.safe = false
			return false
		}
		if token.Name.Local == "Extensions" || token.Name.Local == "ExtendData" || token.Name.Local == "Data" {
			s.safe = false
			return false
		}
		if token.Name.Local == "CustomTag" {
			var kind, namespace string
			for _, attr := range token.Attr {
				if attr.Name.Space == "" && attr.Name.Local == "TypeID" {
					kind = attr.Value
				}
				if attr.Name.Space == "" && attr.Name.Local == "NameSpace" {
					namespace = attr.Value
				}
			}
			tag := CustomTag{TypeID: kind, NameSpace: namespace}
			internalFontSafe := kind == textTagType && namespace == textNamespace || kind == richTextTagType && namespace == richTextNamespace || kind == tableTagType && namespace == tableNamespace || kind == headerFooterTagType && namespace == headerFooterNamespace || kind == barcodeTagType && namespace == barcodeNamespace
			if !internalFontSafe && !isKnownResourceSafeTagMeta(tag) {
				s.safe = false
				return false
			}
			s.currentCustomTag = tag
			s.externalCustomTag = !internalFontSafe
		}
		if len(s.stack) == 0 {
			if s.seen {
				s.safe = false
				return false
			}
			s.seen = true
			if token.Name.Local == "Document" {
				if s.refs.documents == nil {
					s.refs.documents = make(map[string]bool)
				}
				s.refs.documents[s.name] = true
			}
			s.resource = token.Name.Local == "Res"
			if s.resource {
				for _, attr := range token.Attr {
					if attr.Name.Local == "BaseLoc" {
						s.base = attr.Value
					}
				}
			}
		}
		var usage *editorFontUsage
		switch token.Name.Local {
		case "Template", "PageRes", "CompositeObject", "CompositeGraphicUnit", "PageBlock":
			s.graphicIDs = nil
		}
		if len(s.fonts) != 0 {
			usage = s.fonts[len(s.fonts)-1]
			if usage != nil && (s.stack[len(s.stack)-1] == "TextCode" || s.stack[len(s.stack)-1] == "Glyphs") {
				usage.unsafe = true
			}
		}
		for _, attr := range token.Attr {
			if attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" || attr.Name.Local == "xmlns:ofd" || attr.Name.Space == XMLNamespace {
				continue
			}
			custom := token.Name.Local == "CustomTags" || ctDepth >= 0
			if attr.Name.Space != "" || (rich || plain || tbl || hf || bc) && (token.Name.Local != "ObjectRef" || attr.Name.Local != "PageRef") || custom && (token.Name.Local != "CustomTag" || attr.Name.Local != "TypeID" && attr.Name.Local != "NameSpace") {
				s.safe = false
				return false
			}
			if attr.Name.Local != "ID" {
				s.refs.reference(s.name, s.base, attr.Name.Local, attr.Value, s.resource)
			} else if s.resource && len(s.stack) == 2 && editorResourceElement(s.stack[1]) == token.Name.Local {
				if id := editorResourceID(attr.Value); id != "" {
					if s.refs.definedIDs == nil {
						s.refs.definedIDs = make(map[string]int)
					}
					s.refs.definedIDs[id]++
				}
			} else if s.graphicIDs != nil {
				switch token.Name.Local {
				case "TextObject", "PathObject", "ImageObject":
					if id := editorResourceID(attr.Value); id != "" {
						s.graphicIDs[id] = true
					}
				}
			}
			root, parent := token.Name.Local, ""
			if len(s.stack) != 0 {
				root, parent = s.stack[0], s.stack[len(s.stack)-1]
			}
			s.fileReference(root, parent, token.Name.Local, attr.Name.Local, attr.Value)
			if s.objects != nil && editorObjectReference(attr.Name.Local) {
				id := attr.Value
				if key := editorResourceID(id); key != "" {
					id = key
				}
				s.objects[id] = true
			}
			if attr.Name.Local == "Font" {
				usage = s.refs.fontUsage(attr.Value)
				if token.Name.Local != "TextObject" && token.Name.Local != "Text" {
					usage.unsafe = true
				}
			}
			if token.Name.Local == "TextCode" && attr.Name.Local == "Index" && attr.Value != "" && usage != nil {
				if err := usage.index(s.ctx, attr.Value); err != nil {
					s.safe = false
					return false
				}
			}
		}
		s.stack = append(s.stack, token.Name.Local)
		s.fonts = append(s.fonts, usage)
		s.text.Reset()
		s.capture = editorResourceReferenceKind(token.Name.Local, s.resource) != editorReferenceNone || usage != nil && (token.Name.Local == "TextCode" || token.Name.Local == "Glyphs")
		if len(s.stack) >= 2 && packageReference(s.stack[0], s.stack[len(s.stack)-2], token.Name.Local, "") != packageReferenceNone {
			s.capture = true
		}
	case xml.CharData:
		if len(s.stack) == 1 && (s.stack[0] == "RichText" || s.stack[0] == "Text" || s.stack[0] == "Table" || s.stack[0] == "HeaderFooter" || s.stack[0] == "Barcode") {
			if (s.stack[0] == "RichText" && s.richHasEntry || s.stack[0] == "Table" || s.stack[0] == "HeaderFooter" || s.stack[0] == "Barcode") && len(bytes.Trim(token, " \t\r\n")) != 0 {
				s.safe = false
				return false
			}
			if s.stack[0] != "Table" && s.stack[0] != "HeaderFooter" && s.stack[0] != "Barcode" {
				s.richText.Write(token)
			}
		} else if len(s.stack) == 2 && (s.stack[0] == "RichText" || s.stack[0] == "Table" || s.stack[0] == "HeaderFooter" || s.stack[0] == "Barcode") && s.stack[1] == "Entry" {
			s.richEntry.Write(token)
		}
		if len(s.stack) == 0 && len(bytes.Trim(token, " \t\r\n")) != 0 {
			s.safe = false
			return false
		}
		if s.capture {
			s.text.Write(token)
		}
	case xml.EndElement:
		if len(s.stack) == 0 || s.stack[len(s.stack)-1] != token.Name.Local {
			s.safe = false
			return false
		}
		ctDepth := s.customTagsDepth()
		if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && token.Name.Local == "SchemaLoc" {
			schema := strings.TrimSpace(s.text.String())
			if schema != "" {
				if !s.externalCustomTag {
					s.safe = false
					return false
				}
				s.currentCustomTag.SchemaLoc = schema
			}
		}
		if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && token.Name.Local == "FileLoc" {
			if target := cleanPackagePath(resolveResourcePath(s.name, s.base, s.text.String())); target != "" {
				s.refs.addCustomTagFile(target, s.currentCustomTag)
			}
		}
		if ctDepth >= 0 && len(s.stack) == ctDepth+2 && token.Name.Local == "CustomTag" {
			s.currentCustomTag = CustomTag{}
			s.externalCustomTag = false
		}
		if len(s.stack) == 2 && s.stack[0] == "RichText" && s.stack[1] == "Entry" {
			if !richTextMetadataFontSafe(s.richEntry.String()) {
				s.safe = false
				return false
			}
			s.richEntry.Reset()
		}
		if len(s.stack) == 2 && s.stack[0] == "Table" && s.stack[1] == "Entry" {
			if !tableMetadataFontSafe(s.richEntry.String()) {
				s.safe = false
				return false
			}
			s.richEntry.Reset()
		}
		if len(s.stack) == 2 && s.stack[0] == "HeaderFooter" && s.stack[1] == "Entry" {
			if !headerFooterMetadataFontSafe(s.richEntry.String()) {
				s.safe = false
				return false
			}
			s.richEntry.Reset()
		}
		if len(s.stack) == 2 && s.stack[0] == "Barcode" && s.stack[1] == "Entry" {
			if !barcodeMetadataFontSafe(s.richEntry.String()) {
				s.safe = false
				return false
			}
			s.richEntry.Reset()
		}
		if len(s.stack) == 1 && s.stack[0] == "RichText" {
			if s.richHasEntry {
				if strings.TrimSpace(s.richText.String()) != "" {
					s.safe = false
					return false
				}
			} else if !richTextMetadataFontSafe(s.richText.String()) {
				s.safe = false
				return false
			}
		}
		if len(s.stack) == 1 && s.stack[0] == "Text" && !textMetadataFontSafe(s.richText.String()) {
			s.safe = false
			return false
		}
		s.refs.reference(s.name, s.base, token.Name.Local, s.text.String(), s.resource)
		if len(s.stack) >= 2 {
			root := s.stack[0]
			if ctDepth >= 0 && len(s.stack) == ctDepth+3 {
				root = "CustomTags"
			}
			s.fileReference(root, s.stack[len(s.stack)-2], token.Name.Local, "", s.text.String())
		}
		if len(s.stack) == 3 && s.stack[0] == "DocVersion" && s.stack[1] == "FileList" && token.Name.Local == "File" {
			if name := editorResourceLocation(s.name, "", s.text.String()); name != "" {
				if s.refs.versions == nil {
					s.refs.versions = make(map[string]bool)
				}
				s.refs.versions[name] = true
			}
		}
		if s.objects != nil && (token.Name.Local == "Thumbnail" || token.Name.Local == "Substitution") {
			if id := editorResourceID(s.text.String()); id != "" {
				s.objects[id] = true
			}
		}
		if token.Name.Local == "Font" && strings.TrimSpace(s.text.String()) != "" {
			s.refs.fontUsage(s.text.String()).unsafe = true
		}
		if usage := s.fonts[len(s.fonts)-1]; usage != nil {
			if err := usage.text(s.ctx, token.Name.Local, s.text.String()); err != nil {
				s.safe = false
				return false
			}
		}
		s.stack = s.stack[:len(s.stack)-1]
		s.fonts = s.fonts[:len(s.fonts)-1]
		s.text.Reset()
		s.capture = false
		if len(s.stack) != 0 {
			key, usage := s.stack[len(s.stack)-1], s.fonts[len(s.fonts)-1]
			s.capture = editorResourceReferenceKind(key, s.resource) != editorReferenceNone || usage != nil && (key == "TextCode" || key == "Glyphs")
		}
	case xml.Directive:
		s.safe = false
	}
	return s.safe
}

// fileReference 按节点位置记录结构文件与原始数据，版本清单不改变文件用途
// 入参: root 根节点, parent 父节点, name 节点名称, attribute 属性名称, value 引用路径
func (s *editorReferenceScan) fileReference(root, parent, name, attribute, value string) {
	if root == "DocVersion" && parent == "FileList" && name == "File" || root == "CustomTags" && parent == "CustomTag" && name == "FileLoc" || strings.TrimSpace(value) == "" {
		return
	}
	kind := packageReference(root, parent, name, attribute)
	if kind == packageReferenceNone {
		return
	}
	if s.refs.roles == nil {
		s.refs.roles = make(map[string]int)
	}
	s.refs.roles[resolveResourcePath(s.name, s.base, value)] |= kind
}

// referenceToken 记录自产OFD事件，编码会替换的字符使本页回到完整扫描
// 入参: token 已写入的XML事件
func (x *ofdXML) referenceToken(token xml.Token) {
	if x.references == nil || x.err != nil {
		return
	}
	s := x.references
	s.ctx = x.ctx
	switch value := token.(type) {
	case xml.StartElement:
		value.Name = xml.Name{Space: ofdNamespace2016, Local: strings.TrimPrefix(value.Name.Local, "ofd:")}
		for _, attr := range value.Attr {
			if editorResourceReferenceKind(attr.Name.Local, s.resource) != editorReferenceNone && !editorReferenceTextSafe(attr.Value) {
				s.safe = false
			}
		}
		token = value
	case xml.EndElement:
		value.Name = xml.Name{Space: ofdNamespace2016, Local: strings.TrimPrefix(value.Name.Local, "ofd:")}
		token = value
	case xml.CharData:
		if s.capture && !editorReferenceTextSafe(string(value)) {
			s.safe = false
		}
	}
	if !s.accept(token) {
		x.references = nil
		x.checkContext()
	}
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
