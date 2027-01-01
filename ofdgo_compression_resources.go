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
	"sync"
	"unicode/utf8"
)

// fastRefScannerPool 复用零反射资源引用扫描器及其内部栈与属性缓冲
var fastRefScannerPool = sync.Pool{
	New: func() any {
		return &fastRefScanner{
			ns:    make([]fastXMLNSBinding, 0, 8),
			attrs: make([]fastRawAttr, 0, 16),
			stack: make([]fastRefFrame, 0, 16),
		}
	},
}

// prescanPatternCacheTag 区分sourceCache中记录单文件Pattern存在性的轻量缓存哨兵键
var prescanPatternCacheTag = [32]byte{'O', 'F', 'D', 'G', 'O', '_', 'P', 'R', 'E', 'S', 'C', 'A', 'N', '_', 'P', 'A', 'T', 'T', 'E', 'R', 'N', '_', 'V', '1'}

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

// fastRawAttr 保存零拷贝扫描出的属性原始切片信息
type fastRawAttr struct {
	full   []byte
	prefix []byte
	local  []byte
	val    []byte
	hasAmp bool
}

// fastRefFrame 保存零反射资源引用扫描器的元素栈帧
type fastRefFrame struct {
	fullName []byte
	local    string
	nsMark   int
	font     *editorFontUsage
	capture  bool
}

// fastRefScanner 在只读UTF-8字节切片上执行与editorReferenceScan语义等价的单遍零反射扫描
type fastRefScanner struct {
	ns    []fastXMLNSBinding
	attrs []fastRawAttr
	stack []fastRefFrame
	text  strings.Builder
}

// fastResFontEntry 保存快速资源索引扫描器提取的单条字体声明
type fastResFontEntry struct {
	id       string
	charset  string
	fontFile string
}

// fastResMediaEntry 保存快速资源索引扫描器提取的单条多媒体声明
type fastResMediaEntry struct {
	mediaType string
	mediaFile string
}

// fastResSummary 保存快速资源索引扫描器提取的Res摘要
type fastResSummary struct {
	baseLoc string
	fonts   []fastResFontEntry
	medias  []fastResMediaEntry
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
		if size, ok := reader.archiveUncompressedSize(actual); ok {
			return size, nil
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
// 入参: ctx 取消Context, reader 原包，可为空, parts 输出改动, name 资源路径, buffer 复用缓冲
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
// 入参: ctx 取消Context, resources 资源索引, scoped 各索引的用字范围, read 输出文件读取方法, resolve 路径归一化函数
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
		if summary, ok, fastErr := scanResFontAndMediaFast(ctx, data); fastErr != nil {
			return nil, fastErr
		} else if ok {
			for _, f := range summary.fonts {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				rawLoc := editorResourceLocation(name, summary.baseLoc, f.fontFile)
				rawAlt := cleanPackagePath(resolveResourcePath(name, summary.baseLoc, f.fontFile))
				location := mapPath(rawLoc)
				alternate := mapPath(rawAlt)
				id := editorResourceID(f.id)
				usage := refs.fonts[id]
				unsafe := refs.fontUnsafe || id == "" || f.charset != "" && !strings.EqualFold(f.charset, "unicode") || rawLoc != rawAlt || refs.ids[id] && usage == nil
				for i, p := range [2]string{location, alternate} {
					if i == 1 && p == location {
						continue
					}
					if result[p] == nil {
						result[p] = newEditorFontUsage()
					}
					result[p].merge(usage, unsafe)
				}
			}
			for _, m := range summary.medias {
				for _, location := range [2]string{mapPath(editorResourceLocation(name, summary.baseLoc, m.mediaFile)), mapPath(cleanPackagePath(resolveResourcePath(name, summary.baseLoc, m.mediaFile)))} {
					protected[location] = true
				}
			}
			continue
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
			value, err := decodeEditorXMLElementText(data, file)
			if err != nil {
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
			value, err := decodeEditorXMLElementText(data, file)
			if err != nil {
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
// 入参: ctx 取消Context, reader 原包，可为空, parts 输出改动, profiles 配置文件引用, protected 不可替换的文件, removed 待移除文件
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

// fastRefKnownLocal 将资源引用扫描关注的标准OFD元素名映射为编译期常量，减少热路径堆分配
// 入参: b 本地元素名字节
// 返回: string 规范本地元素名
func fastRefKnownLocal(b []byte) string {
	switch string(b) {
	case "TextObject":
		return "TextObject"
	case "TextCode":
		return "TextCode"
	case "PathObject":
		return "PathObject"
	case "AbbreviatedData":
		return "AbbreviatedData"
	case "FillColor":
		return "FillColor"
	case "StrokeColor":
		return "StrokeColor"
	case "ImageObject":
		return "ImageObject"
	case "CGTransform":
		return "CGTransform"
	case "Glyphs":
		return "Glyphs"
	case "Layer":
		return "Layer"
	case "PageBlock":
		return "PageBlock"
	case "Clips":
		return "Clips"
	case "Clip":
		return "Clip"
	case "Area":
		return "Area"
	case "Path":
		return "Path"
	case "Text":
		return "Text"
	case "Page":
		return "Page"
	case "Content":
		return "Content"
	case "Pattern":
		return "Pattern"
	case "CellContent":
		return "CellContent"
	case "CompositeObject":
		return "CompositeObject"
	case "Template":
		return "Template"
	case "PageRes":
		return "PageRes"
	case "OFD":
		return "OFD"
	case "DocBody":
		return "DocBody"
	case "DocInfo":
		return "DocInfo"
	case "DocRoot":
		return "DocRoot"
	case "Versions":
		return "Versions"
	case "Version":
		return "Version"
	case "DocVersion":
		return "DocVersion"
	case "FileList":
		return "FileList"
	case "File":
		return "File"
	case "Signatures":
		return "Signatures"
	case "Signature":
		return "Signature"
	case "SignedValue":
		return "SignedValue"
	case "Seal":
		return "Seal"
	case "Cover":
		return "Cover"
	case "Document":
		return "Document"
	case "CommonData":
		return "CommonData"
	case "PublicRes":
		return "PublicRes"
	case "DocumentRes":
		return "DocumentRes"
	case "TemplatePage":
		return "TemplatePage"
	case "Pages":
		return "Pages"
	case "DefaultCS":
		return "DefaultCS"
	case "Annotations":
		return "Annotations"
	case "Attachments":
		return "Attachments"
	case "Attachment":
		return "Attachment"
	case "CustomTags":
		return "CustomTags"
	case "CustomTag":
		return "CustomTag"
	case "Extensions":
		return "Extensions"
	case "Extension":
		return "Extension"
	case "ExtendData":
		return "ExtendData"
	case "Data":
		return "Data"
	case "RichText":
		return "RichText"
	case "Res":
		return "Res"
	case "Fonts":
		return "Fonts"
	case "Font":
		return "Font"
	case "FontFile":
		return "FontFile"
	case "MultiMedias":
		return "MultiMedias"
	case "MultiMedia":
		return "MultiMedia"
	case "MediaFile":
		return "MediaFile"
	case "ColorSpaces":
		return "ColorSpaces"
	case "ColorSpace":
		return "ColorSpace"
	case "DrawParams":
		return "DrawParams"
	case "DrawParam":
		return "DrawParam"
	case "CompositeGraphicUnits":
		return "CompositeGraphicUnits"
	case "CompositeGraphicUnit":
		return "CompositeGraphicUnit"
	case "FileLoc":
		return "FileLoc"
	case "FileRef":
		return "FileRef"
	case "Profile":
		return "Profile"
	case "SchemaLoc":
		return "SchemaLoc"
	case "BaseLoc":
		return "BaseLoc"
	case "Thumbnail":
		return "Thumbnail"
	case "Substitution":
		return "Substitution"
	case "Border":
		return "Border"
	case "BorderColor":
		return "BorderColor"
	case "AxialShd":
		return "AxialShd"
	case "RadialShd":
		return "RadialShd"
	case "Segment":
		return "Segment"
	case "Color":
		return "Color"
	case "GouraudShd":
		return "GouraudShd"
	case "LaGouraudShd":
		return "LaGouraudShd"
	case "Point":
		return "Point"
	case "BackColor":
		return "BackColor"
	case "Actions":
		return "Actions"
	case "Action":
		return "Action"
	case "Dest":
		return "Dest"
	case "Goto":
		return "Goto"
	case "Sound":
		return "Sound"
	case "Movie":
		return "Movie"
	case "Annot":
		return "Annot"
	case "Appearance":
		return "Appearance"
	case "Parameters":
		return "Parameters"
	case "Parameter":
		return "Parameter"
	case "Outlines":
		return "Outlines"
	case "OutlineElem":
		return "OutlineElem"
	case "Bookmarks":
		return "Bookmarks"
	case "Bookmark":
		return "Bookmark"
	case "PageAnnot":
		return "PageAnnot"
	case "Relative":
		return "Relative"
	case "ResourceID":
		return "ResourceID"
	case "ImageMask":
		return "ImageMask"
	case "TemplateID":
		return "TemplateID"
	case "PageID":
		return "PageID"
	case "PageRef":
		return "PageRef"
	case "RefId":
		return "RefId"
	default:
		return ""
	}
}

// fastRefKnownAttr 将资源引用扫描关注的标准属性名映射为编译期常量，其余高频坐标属性直接忽略
// 入参: b 属性本地名字节
// 返回: string 规范属性名，无需关注时返回空串
func fastRefKnownAttr(b []byte) string {
	switch string(b) {
	case "Font":
		return "Font"
	case "ResourceID":
		return "ResourceID"
	case "Substitution":
		return "Substitution"
	case "ImageMask":
		return "ImageMask"
	case "Relative":
		return "Relative"
	case "DrawParam":
		return "DrawParam"
	case "ColorSpace":
		return "ColorSpace"
	case "DefaultCS":
		return "DefaultCS"
	case "Thumbnail":
		return "Thumbnail"
	case "TemplateID":
		return "TemplateID"
	case "PageID":
		return "PageID"
	case "PageRef":
		return "PageRef"
	case "RefId":
		return "RefId"
	case "ID":
		return "ID"
	case "Index":
		return "Index"
	case "BaseLoc":
		return "BaseLoc"
	case "Link":
		return "Link"
	case "Profile":
		return "Profile"
	case "DocRoot":
		return "DocRoot"
	case "Signatures":
		return "Signatures"
	case "Cover":
		return "Cover"
	case "PublicRes":
		return "PublicRes"
	case "DocumentRes":
		return "DocumentRes"
	case "PageRes":
		return "PageRes"
	case "Annotations":
		return "Annotations"
	case "CustomTags":
		return "CustomTags"
	case "Attachments":
		return "Attachments"
	case "FileLoc":
		return "FileLoc"
	case "FileRef":
		return "FileRef"
	case "SignedValue":
		return "SignedValue"
	case "SchemaLoc":
		return "SchemaLoc"
	case "ExtendData":
		return "ExtendData"
	case "File":
		return "File"
	case "FontFile":
		return "FontFile"
	case "MediaFile":
		return "MediaFile"
	default:
		return ""
	}
}

// scanTextCodeCharsFast 在不含实体与转义的UTF-8 TextCode字节上零分配记录全部字符码点
// 入参: usage 字体用字集合, raw 原始文本字节
// 返回: bool 是否完成快速记录，遇特殊字符返回false交由标准路径处理
func scanTextCodeCharsFast(usage *editorFontUsage, raw []byte) bool {
	for _, b := range raw {
		if b == '&' || b == '\\' || b == '\r' || b == '\n' {
			return false
		}
	}
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < utf8.RuneSelf {
			usage.chars[rune(b)] = true
			i++
			continue
		}
		r, size := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		usage.chars[r] = true
		i += size
	}
	return true
}

// scanGlyphsFast 在纯ASCII字形列表字节上零分配解析字形编号并记录至字体用字集合
// 入参: usage 字体用字集合, raw 原始字形列表字节
// 返回: bool 是否完成快速解析，遇实体或非ASCII返回false交由标准路径处理
func scanGlyphsFast(usage *editorFontUsage, raw []byte) bool {
	i, n := 0, len(raw)
	for i < n {
		b := raw[i]
		if b == '&' || b >= utf8.RuneSelf {
			return false
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ',' {
			i++
			continue
		}
		start := i
		var val uint32
		for i < n {
			c := raw[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' {
				break
			}
			if c < '0' || c > '9' {
				if c == '&' || c >= utf8.RuneSelf {
					return false
				}
				usage.unsafe = true
				return true
			}
			val = val*10 + uint32(c-'0')
			if val > 65535 {
				usage.unsafe = true
				return true
			}
			i++
		}
		if i > start {
			usage.glyphs[uint16(val)] = true
		}
	}
	return true
}

// recordScanFileReference 按节点位置记录结构文件与原始数据依赖，与editorReferenceScan.fileReference语义一致
// 入参: refs 目标引用集合, fileName 当前XML路径, base 资源基准路径, root 根节点, parent 父节点, elem 当前节点, attr 属性名, value 引用值
func recordScanFileReference(refs *editorResourceRefs, fileName, base, root, parent, elem, attr, value string) {
	if root == "DocVersion" && parent == "FileList" && elem == "File" || root == "CustomTags" && parent == "CustomTag" && elem == "FileLoc" || strings.TrimSpace(value) == "" {
		return
	}
	kind := packageReference(root, parent, elem, attr)
	if kind == packageReferenceNone {
		return
	}
	if refs.roles == nil {
		refs.roles = make(map[string]int)
	}
	refs.roles[resolveResourcePath(fileName, base, value)] |= kind
}

// scanResourceRefsFast 对只读UTF-8字节切片执行单遍零反射资源引用扫描，与editorResourceRefs.scanContext语义100%等价
// 遇到非UTF-8、标引/扩展节点、未知命名空间或异常语法时返回handled=false，由标准scanContext接管
// 入参: ctx 取消Context, data 文件字节, name 包内路径, dst 输出引用集合
// 返回: bool 是否资源索引, bool 是否包含Pattern元素, bool 是否由快速扫描器完成, bool 是否安全
func scanResourceRefsFast(ctx context.Context, data []byte, name string, dst *editorResourceRefs) (bool, bool, bool, bool) {
	if ctx != nil && ctx.Err() != nil {
		return false, false, false, false
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if len(data) >= 2 && (data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0) {
		return false, false, false, false
	}
	n := len(data)
	for pos < n && isXMLSpace(data[pos]) {
		pos++
	}
	if pos >= n || data[pos] != '<' {
		return false, false, true, !strings.EqualFold(path.Ext(name), ".xml")
	}
	sc := fastRefScannerPool.Get().(*fastRefScanner)
	sc.ns = sc.ns[:0]
	sc.attrs = sc.attrs[:0]
	sc.stack = sc.stack[:0]
	sc.text.Reset()
	defer func() {
		clear(sc.ns[:cap(sc.ns)])
		sc.ns = sc.ns[:0]
		clear(sc.attrs[:cap(sc.attrs)])
		sc.attrs = sc.attrs[:0]
		clear(sc.stack[:cap(sc.stack)])
		sc.stack = sc.stack[:0]
		if sc.text.Cap() > 64<<10 {
			sc.text = strings.Builder{}
		} else {
			sc.text.Reset()
		}
		fastRefScannerPool.Put(sc)
	}()
	lookupNS := func(prefix []byte) (string, bool) {
		if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
			return XMLNamespace, true
		}
		for i := len(sc.ns) - 1; i >= 0; i-- {
			if len(sc.ns[i].prefix) == len(prefix) && (len(prefix) == 0 || sc.ns[i].prefix == string(prefix)) {
				return sc.ns[i].uri, true
			}
		}
		if len(prefix) == 0 {
			return "", true
		}
		return "", false
	}
	seen := false
	isResource := false
	hasPattern := false
	base := ""
	steps := 0
	var directText []byte
	hasDirectText := false
	for {
		steps++
		if steps&4095 == 0 && ctx != nil && ctx.Err() != nil {
			return false, false, false, false
		}
		if len(sc.stack) == 0 {
			for pos < n && isXMLSpace(data[pos]) {
				pos++
			}
			if pos >= n {
				return isResource, hasPattern, true, seen
			}
			if data[pos] != '<' {
				return false, false, false, false
			}
		} else {
			lt := bytes.IndexByte(data[pos:], '<')
			if lt < 0 {
				return false, false, false, false
			}
			if lt > 0 {
				chunk := data[pos : pos+lt]
				top := &sc.stack[len(sc.stack)-1]
				if top.capture {
					if sc.text.Len() == 0 && !hasDirectText && bytes.IndexByte(chunk, '&') < 0 && bytes.IndexByte(chunk, '\r') < 0 {
						directText = chunk
						hasDirectText = true
					} else {
						if hasDirectText {
							sc.text.Write(directText)
							directText = nil
							hasDirectText = false
						}
						decoded, ok := decodeXMLTextChunk(chunk)
						if !ok {
							return false, false, false, false
						}
						sc.text.WriteString(decoded)
					}
				} else if !validFastXMLCharData(chunk) {
					return false, false, false, false
				}
				pos += lt
			}
		}
		if pos+1 >= n {
			return false, false, false, false
		}
		next := data[pos+1]
		if next == '!' {
			if pos+4 <= n && data[pos+2] == '-' && data[pos+3] == '-' {
				idx := bytes.Index(data[pos+4:], []byte("-->"))
				if idx < 0 || bytes.Contains(data[pos+4:pos+4+idx], []byte("--")) {
					return false, false, false, false
				}
				pos += 4 + idx + 3
				continue
			}
			if len(sc.stack) > 0 && pos+9 <= n && bytes.Equal(data[pos:pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(data[pos+9:], []byte("]]>"))
				if idx < 0 {
					return false, false, false, false
				}
				if sc.stack[len(sc.stack)-1].capture {
					if hasDirectText {
						sc.text.Write(directText)
						directText = nil
						hasDirectText = false
					}
					cdata := data[pos+9 : pos+9+idx]
					if bytes.IndexByte(cdata, '\r') >= 0 {
						sc.text.WriteString(normalizeXMLNewlines(cdata))
					} else {
						sc.text.Write(cdata)
					}
				}
				pos += 9 + idx + 3
				continue
			}
			return false, false, false, false
		}
		if next == '?' {
			idx := bytes.Index(data[pos+2:], []byte("?>"))
			if idx < 0 {
				return false, false, false, false
			}
			body := data[pos+2 : pos+2+idx]
			pos += 2 + idx + 2
			if len(body) >= 3 && (body[0] == 'x' || body[0] == 'X') && (body[1] == 'm' || body[1] == 'M') && (body[2] == 'l' || body[2] == 'L') {
				if len(body) == 3 || isXMLSpace(body[3]) {
					if ei := bytes.Index(body, []byte("encoding")); ei >= 0 {
						rest := body[ei+8:]
						eq := bytes.IndexByte(rest, '=')
						if eq < 0 {
							return false, false, false, false
						}
						rest = bytes.TrimLeft(rest[eq+1:], " \t\r\n")
						if len(rest) < 2 || (rest[0] != '"' && rest[0] != '\'') {
							return false, false, false, false
						}
						end := bytes.IndexByte(rest[1:], rest[0])
						if end < 0 {
							return false, false, false, false
						}
						enc := strings.ToLower(strings.TrimSpace(string(rest[1 : 1+end])))
						if enc != "" && enc != "utf-8" && enc != "utf8" {
							return false, false, false, false
						}
					}
				}
			}
			continue
		}
		if next == '/' {
			if len(sc.stack) == 0 {
				return false, false, false, false
			}
			endStart := pos + 2
			gt := bytes.IndexByte(data[endStart:], '>')
			if gt < 0 {
				return false, false, false, false
			}
			endName := trimRightASCIIWhitespace(data[endStart : endStart+gt])
			top := sc.stack[len(sc.stack)-1]
			if !bytes.Equal(endName, top.fullName) {
				return false, false, false, false
			}
			pos = endStart + gt + 1
			if top.capture {
				fastDone := false
				if hasDirectText && top.font != nil && (top.local == "TextCode" || top.local == "Glyphs") {
					if top.local == "TextCode" {
						fastDone = scanTextCodeCharsFast(top.font, directText)
					} else {
						fastDone = scanGlyphsFast(top.font, directText)
					}
				}
				if !fastDone {
					var textVal string
					if hasDirectText {
						textVal = string(directText)
					} else {
						textVal = sc.text.String()
					}
					if textVal != "" {
						dst.reference(name, base, top.local, textVal, isResource)
						if len(sc.stack) >= 2 {
							recordScanFileReference(dst, name, base, sc.stack[0].local, sc.stack[len(sc.stack)-2].local, top.local, "", textVal)
						}
						if len(sc.stack) == 3 && sc.stack[0].local == "DocVersion" && sc.stack[1].local == "FileList" && top.local == "File" {
							if loc := editorResourceLocation(name, "", textVal); loc != "" {
								if dst.versions == nil {
									dst.versions = make(map[string]bool)
								}
								dst.versions[loc] = true
							}
						}
						if top.local == "Font" && strings.TrimSpace(textVal) != "" {
							dst.fontUsage(textVal).unsafe = true
						}
						if top.font != nil {
							if err := top.font.text(ctx, top.local, textVal); err != nil {
								return false, false, false, false
							}
						}
					}
				}
			}
			sc.ns = sc.ns[:top.nsMark]
			sc.stack = sc.stack[:len(sc.stack)-1]
			sc.text.Reset()
			directText = nil
			hasDirectText = false
			continue
		}
		p := pos + 1
		if p >= n || !validFastXMLNameStart(data[p]) {
			return false, false, false, false
		}
		nameStart := p
		colon := -1
		for p < n {
			c := data[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return false, false, false, false
				}
				colon = p
			} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
				return false, false, false, false
			}
			p++
		}
		if p == nameStart || p >= n {
			return false, false, false, false
		}
		fullName := data[nameStart:p]
		var prefix, localBytes []byte
		if colon >= 0 {
			prefix = data[nameStart:colon]
			localBytes = data[colon+1 : p]
			if len(prefix) == 0 || len(localBytes) == 0 || !validFastXMLNameStart(localBytes[0]) {
				return false, false, false, false
			}
		} else {
			localBytes = fullName
		}
		nsMark := len(sc.ns)
		sc.attrs = sc.attrs[:0]
		selfEnd := false
		needSpace := false
		for {
			wsStart := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n {
				return false, false, false, false
			}
			if data[p] == '>' {
				p++
				break
			}
			if data[p] == '/' {
				if p+1 >= n || data[p+1] != '>' {
					return false, false, false, false
				}
				selfEnd = true
				p += 2
				break
			}
			if needSpace && p == wsStart {
				return false, false, false, false
			}
			if !validFastXMLNameStart(data[p]) {
				return false, false, false, false
			}
			aStart := p
			aColon := -1
			for p < n {
				c := data[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					if aColon >= 0 {
						return false, false, false, false
					}
					aColon = p
				} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
					return false, false, false, false
				}
				p++
			}
			aEnd := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if aEnd == aStart || p >= n || data[p] != '=' {
				return false, false, false, false
			}
			p++
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n || (data[p] != '"' && data[p] != '\'') {
				return false, false, false, false
			}
			quote := data[p]
			p++
			vStart := p
			hasAmp := false
			for p < n && data[p] != quote {
				b := data[p]
				if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					return false, false, false, false
				}
				if b == '&' {
					hasAmp = true
				}
				p++
			}
			if p >= n {
				return false, false, false, false
			}
			val := data[vStart:p]
			p++
			needSpace = true
			fullAttr := data[aStart:aEnd]
			for i := range sc.attrs {
				if bytes.Equal(sc.attrs[i].full, fullAttr) {
					return false, false, false, false
				}
			}
			if aColon >= 0 {
				aPrefix := data[aStart:aColon]
				aLocal := data[aColon+1 : aEnd]
				if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
					return false, false, false, false
				}
				if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
					uri, ok := decodeXMLAttrValue(val)
					if !ok {
						return false, false, false, false
					}
					sc.ns = append(sc.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
					sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, prefix: aPrefix, local: aLocal})
					continue
				}
				if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
					return false, false, false, false
				}
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return false, false, false, false
					}
				}
				sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, prefix: aPrefix, local: aLocal})
				continue
			}
			aLocal := data[aStart:aEnd]
			if len(aLocal) == 5 && string(aLocal) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return false, false, false, false
				}
				sc.ns = append(sc.ns, fastXMLNSBinding{prefix: "", uri: uri})
				sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, local: aLocal})
				continue
			}
			sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, local: aLocal, val: val, hasAmp: hasAmp})
		}
		space, bound := lookupNS(prefix)
		if !bound || classifyOFDNamespace(space) == ofdXMLUnknown {
			return false, false, false, false
		}
		pos = p
		local := fastRefKnownLocal(localBytes)
		switch local {
		case "CustomTags", "CustomTag", "Extensions", "ExtendData", "Data", "RichText":
			return false, false, false, false
		case "Text":
			if len(sc.stack) == 0 {
				return false, false, false, false
			}
		case "Pattern":
			hasPattern = true
		}
		if len(sc.stack) == 0 {
			if seen {
				return false, false, false, false
			}
			seen = true
			if local == "Document" {
				if dst.documents == nil {
					dst.documents = make(map[string]bool)
				}
				dst.documents[name] = true
			}
			isResource = local == "Res"
			if isResource {
				for _, attr := range sc.attrs {
					if len(attr.prefix) == 0 && len(attr.local) == 7 && string(attr.local) == "BaseLoc" {
						v, ok := decodeXMLAttrValue(attr.val)
						if !ok {
							return false, false, false, false
						}
						base = v
					}
				}
			}
		}
		var usage *editorFontUsage
		if len(sc.stack) > 0 {
			usage = sc.stack[len(sc.stack)-1].font
			if usage != nil && (sc.stack[len(sc.stack)-1].local == "TextCode" || sc.stack[len(sc.stack)-1].local == "Glyphs") {
				usage.unsafe = true
			}
		}
		rootLocal, parentLocal := local, ""
		if len(sc.stack) > 0 {
			rootLocal = sc.stack[0].local
			parentLocal = sc.stack[len(sc.stack)-1].local
		}
		for _, attr := range sc.attrs {
			if len(attr.prefix) > 0 || (len(attr.local) == 5 && string(attr.local) == "xmlns") {
				continue
			}
			key := fastRefKnownAttr(attr.local)
			if key == "" {
				if attr.hasAmp {
					if _, ok := decodeXMLAttrValue(attr.val); !ok {
						return false, false, false, false
					}
				}
				continue
			}
			valStr, ok := decodeXMLAttrValue(attr.val)
			if !ok {
				return false, false, false, false
			}
			if key != "ID" {
				dst.reference(name, base, key, valStr, isResource)
			} else if isResource && len(sc.stack) == 2 && editorResourceElement(sc.stack[1].local) == local {
				if id := editorResourceID(valStr); id != "" {
					if dst.definedIDs == nil {
						dst.definedIDs = make(map[string]int)
					}
					dst.definedIDs[id]++
				}
			}
			recordScanFileReference(dst, name, base, rootLocal, parentLocal, local, key, valStr)
			if key == "Font" {
				usage = dst.fontUsage(valStr)
				if local != "TextObject" && local != "Text" {
					usage.unsafe = true
				}
			}
			if local == "TextCode" && key == "Index" && valStr != "" && usage != nil {
				if err := usage.index(ctx, valStr); err != nil {
					return false, false, false, false
				}
			}
		}
		sc.text.Reset()
		directText = nil
		hasDirectText = false
		if selfEnd {
			sc.ns = sc.ns[:nsMark]
			continue
		}
		capture := editorResourceReferenceKind(local, isResource) != editorReferenceNone || usage != nil && (local == "TextCode" || local == "Glyphs")
		if !capture && len(sc.stack) >= 1 && packageReference(rootLocal, parentLocal, local, "") != packageReferenceNone {
			capture = true
		}
		sc.stack = append(sc.stack, fastRefFrame{fullName: fullName, local: local, nsMark: nsMark, font: usage, capture: capture})
	}
}

// scanResFontAndMediaFast 零反射单遍扫描Res.xml中的BaseLoc、Fonts/Font与MultiMedias/MultiMedia条目，遇非标准结构返回ok=false回退
// 入参: ctx 取消Context, data Res.xml字节
// 返回: fastResSummary 摘要信息, bool 是否成功完成快速扫描, error 取消错误
func scanResFontAndMediaFast(ctx context.Context, data []byte) (fastResSummary, bool, error) {
	if err := ctx.Err(); err != nil {
		return fastResSummary{}, false, err
	}
	if len(data) < 7 {
		return fastResSummary{}, false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return fastResSummary{}, false, nil
	}
	sc := fastRefScannerPool.Get().(*fastRefScanner)
	sc.ns = sc.ns[:0]
	sc.attrs = sc.attrs[:0]
	sc.stack = sc.stack[:0]
	sc.text.Reset()
	defer func() {
		clear(sc.ns[:cap(sc.ns)])
		sc.ns = sc.ns[:0]
		clear(sc.attrs[:cap(sc.attrs)])
		sc.attrs = sc.attrs[:0]
		clear(sc.stack[:cap(sc.stack)])
		sc.stack = sc.stack[:0]
		if sc.text.Cap() > 64<<10 {
			sc.text = strings.Builder{}
		} else {
			sc.text.Reset()
		}
		fastRefScannerPool.Put(sc)
	}()
	lookupNS := func(prefix []byte) (string, bool) {
		if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
			return XMLNamespace, true
		}
		for i := len(sc.ns) - 1; i >= 0; i-- {
			if len(sc.ns[i].prefix) == len(prefix) && (len(prefix) == 0 || sc.ns[i].prefix == string(prefix)) {
				return sc.ns[i].uri, true
			}
		}
		if len(prefix) == 0 {
			return "", true
		}
		return "", false
	}
	var summary fastResSummary
	var curFont fastResFontEntry
	var curMedia fastResMediaEntry
	inFont, hasFontFile := false, false
	inMedia, hasMediaFile := false, false
	seen := false
	n := len(data)
	steps := 0
	for {
		steps++
		if steps&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return fastResSummary{}, false, err
			}
		}
		if len(sc.stack) == 0 {
			for pos < n && isXMLSpace(data[pos]) {
				pos++
			}
			if pos >= n {
				return summary, seen, nil
			}
			if data[pos] != '<' {
				return fastResSummary{}, false, nil
			}
		} else {
			lt := bytes.IndexByte(data[pos:], '<')
			if lt < 0 {
				return fastResSummary{}, false, nil
			}
			if lt > 0 {
				chunk := data[pos : pos+lt]
				if sc.stack[len(sc.stack)-1].capture {
					decoded, ok := decodeXMLTextChunk(chunk)
					if !ok {
						return fastResSummary{}, false, nil
					}
					sc.text.WriteString(decoded)
				} else if !validFastXMLCharData(chunk) {
					return fastResSummary{}, false, nil
				}
				pos += lt
			}
		}
		if pos+1 >= n {
			return fastResSummary{}, false, nil
		}
		next := data[pos+1]
		if next == '!' {
			if pos+4 <= n && data[pos+2] == '-' && data[pos+3] == '-' {
				idx := bytes.Index(data[pos+4:], []byte("-->"))
				if idx < 0 || bytes.Contains(data[pos+4:pos+4+idx], []byte("--")) {
					return fastResSummary{}, false, nil
				}
				pos += 4 + idx + 3
				continue
			}
			if len(sc.stack) > 0 && pos+9 <= n && bytes.Equal(data[pos:pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(data[pos+9:], []byte("]]>"))
				if idx < 0 {
					return fastResSummary{}, false, nil
				}
				if sc.stack[len(sc.stack)-1].capture {
					cdata := data[pos+9 : pos+9+idx]
					if bytes.IndexByte(cdata, '\r') >= 0 {
						sc.text.WriteString(normalizeXMLNewlines(cdata))
					} else {
						sc.text.Write(cdata)
					}
				}
				pos += 9 + idx + 3
				continue
			}
			return fastResSummary{}, false, nil
		}
		if next == '?' {
			idx := bytes.Index(data[pos+2:], []byte("?>"))
			if idx < 0 {
				return fastResSummary{}, false, nil
			}
			body := data[pos+2 : pos+2+idx]
			pos += 2 + idx + 2
			if len(body) >= 3 && (body[0] == 'x' || body[0] == 'X') && (body[1] == 'm' || body[1] == 'M') && (body[2] == 'l' || body[2] == 'L') {
				if len(body) == 3 || isXMLSpace(body[3]) {
					if ei := bytes.Index(body, []byte("encoding")); ei >= 0 {
						rest := body[ei+8:]
						eq := bytes.IndexByte(rest, '=')
						if eq < 0 {
							return fastResSummary{}, false, nil
						}
						rest = bytes.TrimLeft(rest[eq+1:], " \t\r\n")
						if len(rest) < 2 || (rest[0] != '"' && rest[0] != '\'') {
							return fastResSummary{}, false, nil
						}
						end := bytes.IndexByte(rest[1:], rest[0])
						if end < 0 {
							return fastResSummary{}, false, nil
						}
						enc := strings.ToLower(strings.TrimSpace(string(rest[1 : 1+end])))
						if enc != "" && enc != "utf-8" && enc != "utf8" {
							return fastResSummary{}, false, nil
						}
					}
				}
			}
			continue
		}
		if next == '/' {
			if len(sc.stack) == 0 {
				return fastResSummary{}, false, nil
			}
			endStart := pos + 2
			gt := bytes.IndexByte(data[endStart:], '>')
			if gt < 0 {
				return fastResSummary{}, false, nil
			}
			endName := trimRightASCIIWhitespace(data[endStart : endStart+gt])
			top := sc.stack[len(sc.stack)-1]
			if !bytes.Equal(endName, top.fullName) {
				return fastResSummary{}, false, nil
			}
			pos = endStart + gt + 1
			depth := len(sc.stack)
			if depth == 4 && top.capture {
				if inFont && top.local == "FontFile" && !hasFontFile {
					curFont.fontFile = sc.text.String()
					hasFontFile = true
				} else if inMedia && top.local == "MediaFile" && !hasMediaFile {
					curMedia.mediaFile = sc.text.String()
					hasMediaFile = true
				}
			} else if depth == 3 {
				if inFont {
					if hasFontFile {
						summary.fonts = append(summary.fonts, curFont)
					}
					inFont, hasFontFile = false, false
				} else if inMedia {
					if hasMediaFile {
						summary.medias = append(summary.medias, curMedia)
					}
					inMedia, hasMediaFile = false, false
				}
			}
			sc.ns = sc.ns[:top.nsMark]
			sc.stack = sc.stack[:depth-1]
			sc.text.Reset()
			continue
		}
		p := pos + 1
		if p >= n || !validFastXMLNameStart(data[p]) {
			return fastResSummary{}, false, nil
		}
		nameStart := p
		colon := -1
		for p < n {
			c := data[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return fastResSummary{}, false, nil
				}
				colon = p
			} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
				return fastResSummary{}, false, nil
			}
			p++
		}
		if p == nameStart || p >= n {
			return fastResSummary{}, false, nil
		}
		fullName := data[nameStart:p]
		var prefix, localBytes []byte
		if colon >= 0 {
			prefix = data[nameStart:colon]
			localBytes = data[colon+1 : p]
			if len(prefix) == 0 || len(localBytes) == 0 || !validFastXMLNameStart(localBytes[0]) {
				return fastResSummary{}, false, nil
			}
		} else {
			localBytes = fullName
		}
		nsMark := len(sc.ns)
		sc.attrs = sc.attrs[:0]
		selfEnd := false
		needSpace := false
		for {
			wsStart := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n {
				return fastResSummary{}, false, nil
			}
			if data[p] == '>' {
				p++
				break
			}
			if data[p] == '/' {
				if p+1 >= n || data[p+1] != '>' {
					return fastResSummary{}, false, nil
				}
				selfEnd = true
				p += 2
				break
			}
			if needSpace && p == wsStart {
				return fastResSummary{}, false, nil
			}
			if !validFastXMLNameStart(data[p]) {
				return fastResSummary{}, false, nil
			}
			aStart := p
			aColon := -1
			for p < n {
				c := data[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					if aColon >= 0 {
						return fastResSummary{}, false, nil
					}
					aColon = p
				} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
					return fastResSummary{}, false, nil
				}
				p++
			}
			aEnd := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if aEnd == aStart || p >= n || data[p] != '=' {
				return fastResSummary{}, false, nil
			}
			p++
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n || (data[p] != '"' && data[p] != '\'') {
				return fastResSummary{}, false, nil
			}
			quote := data[p]
			p++
			vStart := p
			hasAmp := false
			for p < n && data[p] != quote {
				b := data[p]
				if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					return fastResSummary{}, false, nil
				}
				if b == '&' {
					hasAmp = true
				}
				p++
			}
			if p >= n {
				return fastResSummary{}, false, nil
			}
			val := data[vStart:p]
			p++
			needSpace = true
			fullAttr := data[aStart:aEnd]
			for i := range sc.attrs {
				if bytes.Equal(sc.attrs[i].full, fullAttr) {
					return fastResSummary{}, false, nil
				}
			}
			if aColon >= 0 {
				aPrefix := data[aStart:aColon]
				aLocal := data[aColon+1 : aEnd]
				if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
					return fastResSummary{}, false, nil
				}
				if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
					uri, ok := decodeXMLAttrValue(val)
					if !ok {
						return fastResSummary{}, false, nil
					}
					sc.ns = append(sc.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
					sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, prefix: aPrefix, local: aLocal})
					continue
				}
				if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
					return fastResSummary{}, false, nil
				}
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return fastResSummary{}, false, nil
					}
				}
				sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, prefix: aPrefix, local: aLocal})
				continue
			}
			aLocal := data[aStart:aEnd]
			if len(aLocal) == 5 && string(aLocal) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return fastResSummary{}, false, nil
				}
				sc.ns = append(sc.ns, fastXMLNSBinding{prefix: "", uri: uri})
				sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, local: aLocal})
				continue
			}
			sc.attrs = append(sc.attrs, fastRawAttr{full: fullAttr, local: aLocal, val: val, hasAmp: hasAmp})
		}
		space, bound := lookupNS(prefix)
		if !bound || classifyOFDNamespace(space) == ofdXMLUnknown {
			return fastResSummary{}, false, nil
		}
		pos = p
		local := fastRefKnownLocal(localBytes)
		depth := len(sc.stack)
		if depth == 0 {
			if seen || local != "Res" {
				return fastResSummary{}, false, nil
			}
			seen = true
			for _, attr := range sc.attrs {
				if len(attr.prefix) == 0 && len(attr.local) == 7 && string(attr.local) == "BaseLoc" {
					v, ok := decodeXMLAttrValue(attr.val)
					if !ok {
						return fastResSummary{}, false, nil
					}
					summary.baseLoc = v
				} else if attr.hasAmp {
					if _, ok := decodeXMLAttrValue(attr.val); !ok {
						return fastResSummary{}, false, nil
					}
				}
			}
		} else if depth == 2 {
			parent := sc.stack[1].local
			if parent == "Fonts" && local == "Font" {
				curFont = fastResFontEntry{}
				for _, attr := range sc.attrs {
					if len(attr.prefix) > 0 {
						continue
					}
					switch string(attr.local) {
					case "ID":
						v, ok := decodeXMLAttrValue(attr.val)
						if !ok {
							return fastResSummary{}, false, nil
						}
						curFont.id = v
					case "Charset":
						v, ok := decodeXMLAttrValue(attr.val)
						if !ok {
							return fastResSummary{}, false, nil
						}
						curFont.charset = v
					default:
						if attr.hasAmp {
							if _, ok := decodeXMLAttrValue(attr.val); !ok {
								return fastResSummary{}, false, nil
							}
						}
					}
				}
				if !selfEnd {
					inFont, hasFontFile = true, false
				}
			} else if parent == "MultiMedias" && local == "MultiMedia" {
				curMedia = fastResMediaEntry{}
				for _, attr := range sc.attrs {
					if len(attr.prefix) > 0 {
						continue
					}
					if len(attr.local) == 4 && string(attr.local) == "Type" {
						v, ok := decodeXMLAttrValue(attr.val)
						if !ok {
							return fastResSummary{}, false, nil
						}
						curMedia.mediaType = v
					} else if attr.hasAmp {
						if _, ok := decodeXMLAttrValue(attr.val); !ok {
							return fastResSummary{}, false, nil
						}
					}
				}
				if !selfEnd {
					inMedia, hasMediaFile = true, false
				}
			}
		} else if depth == 3 && selfEnd {
			if inFont && local == "FontFile" && !hasFontFile {
				curFont.fontFile = ""
				hasFontFile = true
			} else if inMedia && local == "MediaFile" && !hasMediaFile {
				curMedia.mediaFile = ""
				hasMediaFile = true
			}
		} else if depth >= 4 && sc.stack[depth-1].capture {
			return fastResSummary{}, false, nil
		}
		if selfEnd {
			sc.ns = sc.ns[:nsMark]
			continue
		}
		capture := depth == 3 && (inFont && local == "FontFile" || inMedia && local == "MediaFile")
		sc.stack = append(sc.stack, fastRefFrame{fullName: fullName, local: local, nsMark: nsMark, capture: capture})
		sc.text.Reset()
	}
}

// decodeEditorXMLElementText 使用零反射轻量反转义提取叶子XML节点文本，含子元素或复杂结构时回退标准库
// 入参: data 原始XML字节, node 已解析位置节点
// 返回: string 反转义后的元素文本, error 解析错误
func decodeEditorXMLElementText(data []byte, node *editorXML) (string, error) {
	if node == nil {
		return "", nil
	}
	if node.close <= node.open {
		return "", nil
	}
	raw := data[node.open:node.close]
	if bytes.IndexByte(raw, '<') < 0 {
		if bytes.IndexByte(raw, '&') < 0 {
			return string(raw), nil
		}
		if decoded, ok := decodeXMLTextChunk(raw); ok {
			return decoded, nil
		}
	}
	var value string
	if err := xml.Unmarshal(data[node.start:node.end], &value); err != nil {
		return "", err
	}
	return value, nil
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

// scanOutputResourcesSnapshot 优先复用会话级不可变扫描快照，将压缩与多版本字体剪裁收敛为单趟全包扫描
// 入参: ctx 取消Context, reader 原包, parts 输出改动, generated 自产引用, names 扫描范围, progress 进度, collect 是否保留逐文件引用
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
		var data []byte
		release := nopZipRelease
		if partData, ok := parts[name]; ok {
			data = partData
		} else {
			data, release, err = reader.readFileViewPooledContext(e.output.ctx, name)
			if err != nil {
				return err
			}
		}
		preserved := refs.versions[cleanPackagePath(name)] || e.output.protectedFiles[cleanPackagePath(name)]
		if summary, ok, fastErr := scanResFontAndMediaFast(e.output.ctx, data); fastErr != nil {
			release()
			return fastErr
		} else if ok {
			release()
			for _, f := range summary.fonts {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				rawLoc := editorResourceLocation(name, summary.baseLoc, f.fontFile)
				rawAlt := cleanPackagePath(resolveResourcePath(name, summary.baseLoc, f.fontFile))
				key := resolve(rawLoc)
				if selected != nil && !selected[cleanPackagePath(name)] && selected[key] {
					continue
				}
				if preserved {
					refs.files[key] = true
					continue
				}
				if rawLoc != rawAlt {
					return nil
				}
				if actual[key] != "" && !refs.files[key] {
					files[resourceFile{key, "FontFile"}] = true
				}
			}
			for _, m := range summary.medias {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				rawLoc := editorResourceLocation(name, summary.baseLoc, m.mediaFile)
				rawAlt := cleanPackagePath(resolveResourcePath(name, summary.baseLoc, m.mediaFile))
				key := resolve(rawLoc)
				if selected != nil && !selected[cleanPackagePath(name)] && selected[key] {
					continue
				}
				if preserved || m.mediaType != "Image" {
					refs.files[key] = true
					continue
				}
				if rawLoc != rawAlt {
					return nil
				}
				if actual[key] != "" && !refs.files[key] {
					files[resourceFile{key, "MediaFile"}] = true
				}
			}
			continue
		}
		root, err := parseEditorXMLContext(e.output.ctx, data)
		if err != nil {
			release()
			return err
		}
		for _, group := range root.children {
			for _, node := range group.children {
				if err := e.output.ctx.Err(); err != nil {
					release()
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
				value, err := decodeEditorXMLElementText(data, file)
				if err != nil {
					release()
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
					release()
					return nil
				}
				if actual[key] != "" && !refs.files[key] {
					files[resourceFile{key, field}] = true
				}
			}
		}
		release()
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
		for name := range reader.ensureFileNames() {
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
	var hashBufPtr *[]byte
	var hashBuffer []byte
	defer func() {
		releaseZipCopyBuf(hashBufPtr)
	}()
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
						hashBufPtr, hashBuffer = acquireZipCopyBuf()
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
						if staged, stageErr := newEditorStagedFile(data, zip.Store, e.disallowPlaintextSpill()); stageErr == nil {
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
					value, err := decodeEditorXMLElementText(data, file)
					if err != nil {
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
// 入参: ctx 取消Context, documents 文档入口, resources 资源索引, references 各文件引用, read 输出文件读取方法, resolve 路径归一化函数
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

// editorMemoryHasPattern 判断编辑器内存或已加载页面中是否存在待提取的底纹颜色对象
// 返回: bool 是否存在可提取底纹对象
func (e *Editor) editorMemoryHasPattern() bool {
	for _, page := range e.pages {
		if len(page.pageResources) > 0 {
			continue
		}
		if e.source != nil {
			if srcPage := e.source.page(page.ID); srcPage != nil {
				if protectedOutputPath(e.source.reader, e.source.reader.ResPath(srcPage.ref.BaseLoc), e.output.protectedFiles) {
					continue
				}
				if srcPage.original != nil && len(srcPage.original.pageResources) > 0 {
					continue
				}
			}
		}
		for _, layer := range page.Content.Layer {
			if layer.DrawParam != "" {
				continue
			}
			for _, object := range layer.Objects {
				fill, stroke := compressionObjectPattern(object)
				if fill != nil || stroke != nil {
					return true
				}
			}
		}
	}
	return false
}

// prescanSourceOutputResources 单遍零反射预扫描不可变源包结构XML并填充本次输出引用缓存，同时判定是否可跳过Pattern全包重扫
// 入参: ctx 取消Context
// 返回: bool 是否可安全跳过compressPatternPaints, error 取消错误
func (e *Editor) prescanSourceOutputResources(ctx context.Context) (bool, error) {
	if e.source == nil || e.source.reader == nil || e.output == nil || e.output.protected {
		return false, nil
	}
	reader := e.source.reader
	if !reader.hasArchive() || reader.ofd == nil || len(reader.ofd.DocBody) == 0 {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cache := e.output.references
	if cache == nil {
		cache = newRenderCache[editorScanKey, editorScanValue](nil, 32<<20)
		e.output.references = cache
	}
	sourceCache := e.source.scanCache
	entryLimit := reader.entryLimit()
	workers := min(conversionWorkers(ctx), 4)
	queue := []string{reader.resolvePackagePath("OFD.xml")}
	if reader.documentIndex >= 0 && reader.documentIndex < len(reader.ofd.DocBody) && reader.ofd.DocBody[reader.documentIndex].versioned {
		if entry, err := reader.DocumentRootContext(ctx); err == nil {
			queue = append(queue, reader.resolvePackagePath(entry))
		}
	}
	seen := make(map[string]bool, reader.archiveEntryCount())
	scannedClean := make(map[string]bool, len(e.pages)+16)
	patternFound := false
	type prescanJob struct {
		name        string
		zf          *zip.File
		fastIdx     int
		cached      editorScanValue
		hasCached   bool
		patternOnly bool
	}
	type prescanResult struct {
		name       string
		refs       *editorResourceRefs
		extraXML   []string
		resource   bool
		hasPattern bool
		handled    bool
		safe       bool
		readOK     bool
		fromCache  bool
		immutable  bool
	}
	readEntry := func(name string, zf *zip.File, fastIdx int) ([]byte, func(), error) {
		if fastIdx >= 0 {
			m := reader.fastZip.entry(fastIdx).method
			if m == zip.Deflate || m == zip.Store {
				return readFastZipInternal(ctx, reader.fastZip, fastIdx, name, entryLimit, true)
			}
		} else if zf != nil && (zf.Method == zip.Deflate || zf.Method == zip.Store) {
			return readZipFilePooledContext(ctx, zf, name, entryLimit)
		}
		return reader.readFileViewPooledContext(ctx, name)
	}
	scanOne := func(job prescanJob) prescanResult {
		immutable := job.zf != nil || job.fastIdx >= 0
		if job.patternOnly {
			data, release, err := readEntry(job.name, job.zf, job.fastIdx)
			if err != nil {
				return prescanResult{name: job.name, refs: job.cached.refs, resource: job.cached.resource, handled: true, safe: true, fromCache: true, immutable: immutable}
			}
			hasPat := hasXMLPatternTag(data)
			release()
			return prescanResult{name: job.name, refs: job.cached.refs, resource: job.cached.resource, hasPattern: hasPat, handled: true, safe: true, readOK: true, fromCache: true, immutable: immutable}
		}
		data, release, err := readEntry(job.name, job.zf, job.fastIdx)
		if err != nil {
			return prescanResult{name: job.name}
		}
		local := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
		res, hasPat, handled, safe := scanResourceRefsFast(ctx, data, job.name, local)
		var extraXML []string
		if !handled {
			if !hasPat {
				hasPat = hasXMLPatternTag(data)
			}
			if depRefs, depOK, _ := scanDocumentFileReferencesFast(ctx, data, job.name, false); depOK {
				for _, ref := range depRefs {
					if ref.kind == packageReferenceXML {
						extraXML = append(extraXML, ref.target)
					}
				}
			}
		}
		release()
		return prescanResult{name: job.name, refs: local, extraXML: extraXML, resource: res, hasPattern: hasPat, handled: handled, safe: safe, readOK: true, immutable: immutable}
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		batch := make([]prescanJob, 0, len(queue))
		for _, rawName := range queue {
			name := reader.resolvePackagePath(rawName)
			if name == "" || seen[name] || strings.HasSuffix(name, "/") {
				continue
			}
			seen[name] = true
			if !reader.hasPackageFile(name) {
				continue
			}
			var zf *zip.File
			fastIdx := -1
			if reader.files[name] == nil {
				if reader.fastZip != nil && reader.zip == nil {
					if idx, ok := reader.fastZip.lookup(name); ok {
						fastIdx = idx
					}
				} else {
					zf, _ = reader.packageFile(name)
				}
			}
			batch = append(batch, prescanJob{name: name, zf: zf, fastIdx: fastIdx})
		}
		queue = queue[:0]
		if len(batch) == 0 {
			break
		}
		results := make([]prescanResult, len(batch))
		var parallelIdxs []int
		for i := range batch {
			job := &batch[i]
			if sourceCache != nil && (job.zf != nil || job.fastIdx >= 0) {
				if cached, ok := sourceCache.get(editorSourceScanKey{name: job.name}); ok {
					if patVal, patOK := sourceCache.get(editorSourceScanKey{name: job.name, customTagDigest: prescanPatternCacheTag}); patOK {
						results[i] = prescanResult{name: job.name, refs: cached.refs, resource: cached.resource, hasPattern: patVal.resource, handled: true, safe: true, readOK: true, fromCache: true, immutable: true}
						continue
					}
					job.cached = cached
					job.hasCached = true
					job.patternOnly = true
				}
			}
			if job.fastIdx >= 0 {
				m := reader.fastZip.entry(job.fastIdx).method
				if m == zip.Deflate || m == zip.Store {
					parallelIdxs = append(parallelIdxs, i)
					continue
				}
			} else if job.zf != nil && (job.zf.Method == zip.Deflate || job.zf.Method == zip.Store) {
				parallelIdxs = append(parallelIdxs, i)
				continue
			}
			results[i] = scanOne(*job)
		}
		if len(parallelIdxs) >= 4 && workers > 1 {
			wCount := min(workers, len(parallelIdxs))
			ch := make(chan int, len(parallelIdxs))
			for _, idx := range parallelIdxs {
				ch <- idx
			}
			close(ch)
			var wg sync.WaitGroup
			wg.Add(wCount)
			for range wCount {
				go func() {
					defer wg.Done()
					for idx := range ch {
						if ctx.Err() != nil {
							return
						}
						results[idx] = scanOne(batch[idx])
					}
				}()
			}
			wg.Wait()
		} else {
			for _, idx := range parallelIdxs {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				results[idx] = scanOne(batch[idx])
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for _, res := range results {
			if res.fromCache {
				if res.readOK {
					if res.hasPattern {
						patternFound = true
					} else {
						scannedClean[cleanPackagePath(res.name)] = true
					}
					if sourceCache != nil && res.immutable {
						sourceCache.put(editorSourceScanKey{name: res.name, customTagDigest: prescanPatternCacheTag}, editorScanValue{resource: res.hasPattern}, len(res.name)+16)
					}
				}
				value := editorScanValue{refs: res.refs, resource: res.resource}
				cache.put(editorScanKey{reader: reader, name: res.name}, value, value.memorySize()+len(res.name))
				for target, role := range res.refs.roles {
					if role&packageReferenceXML != 0 {
						queue = append(queue, target)
					}
				}
				continue
			}
			if !res.readOK {
				continue
			}
			if res.hasPattern {
				patternFound = true
			} else {
				scannedClean[cleanPackagePath(res.name)] = true
			}
			if sourceCache != nil && res.immutable {
				sourceCache.put(editorSourceScanKey{name: res.name, customTagDigest: prescanPatternCacheTag}, editorScanValue{resource: res.hasPattern}, len(res.name)+16)
			}
			if !res.handled || !res.safe {
				queue = append(queue, res.extraXML...)
				continue
			}
			value := editorScanValue{refs: res.refs, resource: res.resource}
			cache.put(editorScanKey{reader: reader, name: res.name}, value, value.memorySize()+len(res.name))
			if sourceCache != nil && res.immutable {
				sourceCache.put(editorSourceScanKey{name: res.name}, value, value.memorySize()+len(res.name))
			}
			for target, role := range res.refs.roles {
				if role&packageReferenceXML != 0 {
					queue = append(queue, target)
				}
			}
		}
	}
	if patternFound || e.editorMemoryHasPattern() {
		return false, ctx.Err()
	}
	for _, page := range e.pages {
		srcPage := e.source.page(page.ID)
		if srcPage == nil || srcPage.original != nil {
			continue
		}
		loc := cleanPackagePath(reader.ResPath(srcPage.ref.BaseLoc))
		if protectedOutputPath(reader, loc, e.output.protectedFiles) {
			continue
		}
		if !scannedClean[loc] {
			return false, ctx.Err()
		}
	}
	return true, ctx.Err()
}
