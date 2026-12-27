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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// 字体处理模式常量
const (
	// FontKeep 保留原有嵌入方式
	FontKeep FontMode = iota
	// FontEmbed 嵌入可精确匹配的外部字体，并按全包实际用字裁剪内嵌字体
	FontEmbed
	// FontExternal 移除可安全恢复字符映射的内嵌字体
	FontExternal
)

// FontMode 指定字体资源的保存方式，不改变文字位置或压缩选项
type FontMode uint8

// FontChange 返回单个字体的处理结果，DocumentIndex为零基文档索引，Reason非空表示保持原样
type FontChange struct {
	DocumentIndex int    `json:"documentIndex"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Changed       bool   `json:"changed"`
	Reason        string `json:"reason,omitempty"`
}

// FontProcessOptions 设置全包字体处理方式及进度回调
// OnProgress按prepare、scan、fonts、commit阶段同步回报进度，total为0表示总量未知
// 回调返回错误时不提交修改，不可在回调中修改编辑器
type FontProcessOptions struct {
	Mode       FontMode
	OnProgress func(stage string, completed, total int) error
}

// editorFontChange 汇总同一文档的字体修改，XML偏移均基于修改前的文件
type editorFontChange struct {
	patches map[string][]editorXMLPatch
	files   map[string][]byte
	fonts   []string
}

// editorBindingFontCache 仅保留当前文档最近读取的字体文件及最近解析结果，操作结束后释放
type editorBindingFontCache struct {
	source   string
	data     []byte
	checksum [32]byte
	name     string
	index    int
	font     *FontResource
}

// originalBindingFont 提取包内原字体供字形映射核对，不使用外部同名字体代替
// 入参: ctx 取消上下文, scan 文档引用, declaration 字体声明
// 返回: FontFile 独立字体, error 读取、解析或取消错误
func originalBindingFont(ctx context.Context, scan *editorFontDocument, declaration *editorFontDeclaration) (FontFile, error) {
	data, err := scan.fontCache.read(ctx, scan.reader, declaration.location)
	if err != nil {
		return FontFile{}, err
	}
	index := 0
	if bytes.HasPrefix(data, []byte("ttcf")) {
		index = basefont.CollectionIndex(data, []string{declaration.font.FontName, declaration.font.FamilyName}, declaration.font.Bold, declaration.font.Italic)
	}
	data, err = (FontFile{Data: data}).Face(index)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return FontFile{}, cancelErr
	}
	return FontFile{Data: data}, err
}

// fontBindingFile 查找未占用的字体路径，同名内容一致时复用已有文件或本次待写资源
// 入参: ctx 取消上下文, reader 包快照, pending 待写资源, name 期望路径, data 字体内容
// 返回: string 包内路径, bool 是否复用, error 取消错误
func fontBindingFile(ctx context.Context, reader *Reader, pending map[string][]byte, name string, data []byte) (string, bool, error) {
	base, extension := strings.TrimSuffix(name, path.Ext(name)), path.Ext(name)
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		candidate := name
		if i != 0 {
			candidate = base + "_" + strconv.Itoa(i) + extension
		}
		existing, occupied := pending[candidate]
		if !occupied {
			existing, occupied = reader.files[candidate]
			if !occupied {
				occupied = reader.hasPackageFile(candidate)
				if occupied {
					var err error
					existing, err = reader.readFileViewContext(ctx, candidate)
					if err != nil {
						continue
					}
				}
			}
		}
		if !occupied || bytes.Equal(existing, data) {
			return candidate, occupied, ctx.Err()
		}
	}
}

// sameBindingFont 比较独立字体的全部数据表，忽略重新封装产生的校验和差异
// 入参: source 原字体, target 待嵌入字体
// 返回: bool 是否保留原字体内容及字形编号
func sameBindingFont(source, target []byte) bool {
	a, err := basefont.FileTables(source, 0)
	if err != nil {
		return false
	}
	b, err := basefont.FileTables(target, 0)
	if err != nil || len(a) != len(b) {
		return false
	}
	for tag, data := range a {
		other := b[tag]
		if tag == "head" && len(data) >= 12 && len(other) >= 12 {
			if !bytes.Equal(data[:8], other[:8]) || !bytes.Equal(data[12:], other[12:]) {
				return false
			}
		} else if !bytes.Equal(data, other) {
			return false
		}
	}
	return true
}

// checkFontBinding 核对字符覆盖及字形编号，外置仅允许等价的一对一字符映射
// 入参: ctx 取消上下文, object 文字对象, font 目标字体, mode 保存方式
// 返回: error 字符、字形或取消错误
func checkFontBinding(ctx context.Context, object TextObject, font *FontResource, mode FontMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var chars []rune
	for _, code := range object.TextCode {
		if code.Index != "" {
			return fmt.Errorf("font uses index-encoded text")
		}
		values, err := textCodeRunesContext(ctx, code.Value)
		if err != nil {
			return err
		}
		if len(chars) == 0 {
			chars = values
		} else {
			chars = append(chars, values...)
		}
	}
	transforms := slices.Clone(object.CGTransform)
	slices.SortFunc(transforms, func(a, b CGTransform) int { return cmp.Compare(a.CodePosition, b.CodePosition) })
	end := 0
	for _, transform := range transforms {
		if err := ctx.Err(); err != nil {
			return err
		}
		if transform.CodePosition < 0 || transform.CodeCount < 1 || transform.GlyphCount < 1 || transform.CodePosition > len(chars)-transform.CodeCount {
			return fmt.Errorf("invalid font glyph mapping")
		}
		if transform.CodePosition < end {
			return fmt.Errorf("overlapping font glyph mapping")
		}
		end = transform.CodePosition + transform.CodeCount
		if mode == FontExternal && transform.CodeCount != transform.GlyphCount {
			return fmt.Errorf("font uses non-character glyph mapping")
		}
		count := 0
		for value := range strings.FieldsSeq(transform.Glyphs) {
			if count&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if count >= transform.GlyphCount {
				return fmt.Errorf("invalid font glyph mapping")
			}
			glyph, err := strconv.ParseUint(value, 10, 16)
			if err != nil || glyph == 0 || glyph >= uint64(font.NumGlyphs()) {
				return fmt.Errorf("font glyph is unavailable")
			}
			if mode == FontExternal && uint16(glyph) != font.GlyphIndex(chars[transform.CodePosition+count]) {
				return fmt.Errorf("font uses non-character glyph mapping")
			}
			count++
		}
		if count != transform.GlyphCount {
			return fmt.Errorf("invalid font glyph mapping")
		}
	}
	covered := 0
	for i, char := range chars {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if mode == FontExternal && (char >= 0xe000 && char <= 0xf8ff || char >= 0xf0000 && char <= 0x10fffd) {
			return fmt.Errorf("font uses private character mapping")
		}
		for covered < len(transforms) && i >= transforms[covered].CodePosition+transforms[covered].CodeCount {
			covered++
		}
		if (covered == len(transforms) || i < transforms[covered].CodePosition) && font.GlyphIndex(char) == 0 {
			return fmt.Errorf("font has no glyph for U+%04X", char)
		}
	}
	return ctx.Err()
}

// signatureProtectedFontFiles 收集全包受电子签章保护的资源与正文路径，签章解析失败时保守保护整包
// 入参: ctx 取消上下文, reader 包快照
// 返回: map[string]bool 受保护文件路径集合, bool 是否保守保护整包, error 取消错误
func signatureProtectedFontFiles(ctx context.Context, reader *Reader) (map[string]bool, bool, error) {
	if reader == nil {
		return nil, false, ctx.Err()
	}
	protectedFiles, err := reader.signatureReferenceFiles(ctx, -1)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	}
	return protectedFiles, false, ctx.Err()
}

// isFontFileSignatureProtected 判断指定包内路径是否受现有电子签章保护
// 入参: reader 包快照, protectedFiles 受保护文件路径集合, allProtected 是否整包受保护, name 待改写文件路径
// 返回: bool 是否受电子签章保护
func isFontFileSignatureProtected(reader *Reader, protectedFiles map[string]bool, allProtected bool, name string) bool {
	if allProtected {
		return true
	}
	if len(protectedFiles) == 0 || name == "" {
		return false
	}
	if protectedFiles[name] || protectedFiles[cleanPackagePath(name)] {
		return true
	}
	if reader != nil {
		if resolved := reader.resolvePackagePath(name); resolved != "" && protectedFiles[resolved] {
			return true
		}
	}
	return false
}

// externalFontName 去除PDF字体子集前缀
// 入参: name 字体名称
// 返回: string 外部匹配名称
func externalFontName(name string) string {
	if len(name) > 7 && name[6] == '+' {
		for _, char := range name[:6] {
			if char < 'A' || char > 'Z' {
				return name
			}
		}
		return name[7:]
	}
	return name
}

// editableVersionLocation 确认当前编辑版本独占且未受签章保护的Version.xml路径
// 入参: ctx 取消上下文, reader 包快照, protectedFiles 受签章保护的文件路径
// 返回: string 允许同步更新的Version.xml路径，非独占、受保护或非版本入口时为空, error 读取或取消错误
func editableVersionLocation(ctx context.Context, reader *Reader, protectedFiles map[string]bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !reader.currentVersioned() {
		return "", nil
	}
	view := reader.detachedCopy()
	defer view.releaseZipScratch()
	if _, err := view.DocumentRootContext(ctx); err != nil {
		return "", err
	}
	if view.versionInfo == nil {
		return "", nil
	}
	target := reader.resolvePackagePath(view.versionInfo.Location)
	if target == "" || protectedFiles[target] || protectedFiles[cleanPackagePath(view.versionInfo.Location)] {
		return "", nil
	}
	data, err := reader.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return "", err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return "", err
	}
	refs := 0
	for _, body := range root.children {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !body.matchesOFD("DocBody") {
			continue
		}
		entries, err := parseVersionEntries(ctx, body)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if reader.resolvePackagePath(entry.Location) == target {
				refs++
				if refs > 1 {
					return "", nil
				}
			}
		}
	}
	if refs != 1 {
		return "", nil
	}
	return target, ctx.Err()
}

// pruneUnreferencedFiles 流式核对全包文件引用并仅同步当前编辑版本独占的Version.xml，尊重签章与历史版本保护
// 入参: ctx 取消上下文, reader 包快照, candidates 待清理的文件路径
// 返回: error 取消或读取错误
func pruneUnreferencedFiles(ctx context.Context, reader *Reader, candidates ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	removed := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if key := reader.resolvePackagePath(candidate); key != "" {
			removed[key] = true
		}
	}
	if len(removed) == 0 {
		return nil
	}
	hasSig, err := reader.hasOutputSignatures(ctx)
	if err != nil {
		return err
	}
	var protectedFiles map[string]bool
	if hasSig {
		var protected bool
		_, protectedFiles, protected, err = reader.outputSignatureProtection(ctx)
		if err != nil {
			return err
		}
		if protected {
			return ctx.Err()
		}
		for name := range protectedFiles {
			delete(removed, reader.resolvePackagePath(name))
			delete(removed, cleanPackagePath(name))
		}
		if len(removed) == 0 {
			return ctx.Err()
		}
	}
	editableVersionXML, err := editableVersionLocation(ctx, reader, protectedFiles)
	if err != nil {
		return err
	}
	indexes := make([]int, reader.DocumentCount())
	for index := range indexes {
		if err := ctx.Err(); err != nil {
			return err
		}
		indexes[index] = index
	}
	_, rawStructures, err := reader.documentDependencies(ctx, indexes...)
	if err != nil {
		return ctx.Err()
	}
	structures := make(map[string]bool, len(rawStructures)+1)
	for name := range rawStructures {
		structures[reader.resolvePackagePath(name)] = true
	}
	structures[reader.resolvePackagePath("OFD.xml")] = true
	files := make(map[string]bool)
	versions := make(map[string][]versionEditLink)
	names := slices.Sorted(maps.Keys(structures))
	for _, name := range slices.Sorted(maps.Keys(reader.ensureFileNames())) {
		if !structures[name] && strings.HasSuffix(strings.ToLower(name), ".xml") {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		actualName := reader.resolvePackagePath(name)
		if files[actualName] && !structures[actualName] {
			continue
		}
		editableVersion := editableVersionXML != "" && actualName == editableVersionXML
		root, uncertain := "", false
		inspect := func(node xml.StartElement) error {
			if root == "" {
				root = node.Name.Local
			}
			if classifyOFDNamespace(node.Name.Space) == ofdXMLUnknown || root == "CustomTags" || slices.Contains([]string{"Extensions", "ExtendData", "Data"}, node.Name.Local) {
				uncertain = true
				return fmt.Errorf("unknown file dependencies in %s", name)
			}
			for _, attr := range node.Attr {
				if attr.Name.Space != "" && attr.Name.Space != "xmlns" && attr.Name.Space != XMLNamespace {
					uncertain = true
					return fmt.Errorf("unknown file dependencies in %s", name)
				}
			}
			return nil
		}
		add := func(location string, kind int) {
			location = reader.resolvePackagePath(location)
			if root == "DocVersion" && kind == packageReferenceData && editableVersion {
				return
			}
			delete(removed, location)
			if kind == packageReferenceData {
				files[location] = true
			}
		}
		record := func(node *editorXML, attribute, target string) {
			cleanTarget := reader.resolvePackagePath(target)
			if root == "DocVersion" && editableVersion && node.name.Local == "File" && attribute == "" && removed[cleanTarget] {
				versions[actualName] = append(versions[actualName], versionEditLink{node: node, target: cleanTarget})
			}
		}
		err := reader.scanDocumentFileReferences(ctx, actualName, true, add, record, inspect)
		if uncertain && (root == "CustomTags" || root == "RichText" || root == "Text") {
			data, readErr := reader.readFileViewContext(ctx, actualName)
			if readErr != nil {
				return readErr
			}
			refs := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
			if _, safe := refs.scanContext(ctx, bytes.NewReader(data), actualName); safe {
				uncertain = false
				err = reader.scanDocumentFileReferences(ctx, actualName, true, add, record, nil)
			}
		}
		if err != nil {
			var syntax *xml.SyntaxError
			if uncertain || errors.As(err, &syntax) {
				return ctx.Err()
			}
			return err
		}
		if len(removed) == 0 {
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	updates := make(map[string][]byte)
	for name, links := range versions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if protectedFiles[name] || protectedFiles[cleanPackagePath(name)] {
			continue
		}
		var patches []editorXMLPatch
		for _, link := range links {
			if err := ctx.Err(); err != nil {
				return err
			}
			if removed[link.target] {
				patches = append(patches, editorXMLPatch{start: link.node.start, end: link.node.end})
			}
		}
		if len(patches) != 0 {
			data, err := reader.readFileViewContext(ctx, name)
			if err != nil {
				return err
			}
			updates[name] = editorPatchXML(data, patches)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	view := reader.detachedCopy()
	view.files = maps.Clone(reader.files)
	if view.files == nil {
		view.files = make(map[string][]byte)
	}
	maps.Copy(view.files, updates)
	for name := range view.files {
		if err := ctx.Err(); err != nil {
			view.releaseZipScratch()
			return err
		}
		if removed[reader.resolvePackagePath(name)] || removed[cleanPackagePath(name)] {
			delete(view.files, name)
		}
	}
	if len(removed) != 0 {
		if view.fastZip != nil && view.zip == nil {
			view.markPackageFilesDeleted(removed)
		} else if view.zip != nil {
			pruneReaderZip(view, func(file *zip.File) bool { return !removed[cleanPackagePath(file.Name)] })
		}
	}
	if src := view.encryptedSource(); src != nil {
		view.setEncryptedSource(src.omit(removed))
	}
	if err := view.initRootContext(ctx); err != nil {
		view.releaseZipScratch()
		return err
	}
	reader.releaseZipScratch()
	view.releaseZipScratch()
	*reader = *view
	return nil
}

// EmbedFont 嵌入当前文档指定字体，保留资源标识及全部使用位置，成功后可撤销
// file为空时从编辑器字体来源精确匹配；显式文件表示调用方确认替换，仍校验字符和字形
// 入参: ctx 取消上下文, id 字体标识, file 字体文件, index 集合索引
// 返回: error 字体、映射或包结构错误，失败时文档不变
func (e *Editor) EmbedFont(ctx context.Context, id string, file FontFile, index int) error {
	return e.changeFont(ctx, id, FontEmbed, file, index)
}

// ExternalizeFont 将当前文档指定字体改为外部引用，不保证其他设备具备该字体
// 仅移除可由原字体字符映射等价恢复的显式字形变换，无法确认的映射保持内嵌并返回错误
// 入参: ctx 取消上下文, id 字体标识
// 返回: error 字体、映射或包结构错误，失败时文档不变
func (e *Editor) ExternalizeFont(ctx context.Context, id string) error {
	return e.changeFont(ctx, id, FontExternal, FontFile{}, 0)
}

// ProcessFonts 处理包内各文档的字体，逐字体保留不能转换的资源，取消或包结构错误时整体不提交
// 返回成功与未处理明细，整个操作计入一条撤销记录
// 入参: ctx 取消上下文, mode 保存方式
// 返回: []FontChange 字体处理结果, error 取消或结构错误
func (e *Editor) ProcessFonts(ctx context.Context, mode FontMode) ([]FontChange, error) {
	return e.ProcessFontsWithOptions(ctx, FontProcessOptions{Mode: mode})
}

// ProcessFontsWithOptions 处理包内字体并回报已处理数量，失败或取消时不提交修改
// 入参: ctx 取消上下文, options 字体处理选项
// 返回: []FontChange 字体处理结果, error 取消、回调或结构错误
func (e *Editor) ProcessFontsWithOptions(ctx context.Context, options FontProcessOptions) ([]FontChange, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	mode := options.Mode
	if mode > FontExternal {
		return nil, fmt.Errorf("invalid font mode")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if mode == FontKeep {
		return nil, nil
	}
	if e.backends.FontResources == nil {
		return nil, ErrBackendUnavailable
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	progress := func(stage string, completed, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := editorProgress(options.OnProgress).report(stage, completed, total); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := progress("prepare", 0, 0); err != nil {
		return nil, err
	}
	reader, viewRetired, err := e.readerWithOptions(ctx, nil, false)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var retired map[string]bool
	if e.source != nil && len(e.source.retiredAttachments) != 0 {
		retired = maps.Clone(e.source.retiredAttachments)
	}
	if len(viewRetired) != 0 {
		if retired == nil {
			retired = make(map[string]bool, len(viewRetired))
		}
		maps.Copy(retired, viewRetired)
	}
	type fontDocKey struct {
		doc int
		id  string
	}
	protectedFiles, allProtected, err := signatureProtectedFontFiles(ctx, reader)
	if err != nil {
		return nil, err
	}
	var report []FontChange
	var externalFiles []string
	newlyEmbedded := make(map[fontDocKey]bool)
	changed := false
	for document := range reader.DocumentCount() {
		if err := progress("scan", document, reader.DocumentCount()); err != nil {
			return nil, err
		}
		scan, err := scanEditorFonts(ctx, reader, document)
		if err != nil {
			return nil, err
		}
		scan.protectedReady = true
		scan.protectedFiles = protectedFiles
		scan.allProtected = allProtected
		pending := &editorFontChange{patches: make(map[string][]editorXMLPatch), files: make(map[string][]byte)}
		ids := slices.Sorted(maps.Keys(scan.fonts))
		ids = slices.DeleteFunc(ids, func(id string) bool {
			return !scan.duplicateIDs[id] && (mode == FontEmbed) == (scan.fonts[id].location != "")
		})
		total := 0
		if document == reader.DocumentCount()-1 && mode != FontEmbed {
			total = len(report) + len(ids)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				scan.release()
				return nil, err
			}
			declaration := scan.fonts[id]
			if err := progress("fonts", len(report), total); err != nil {
				scan.release()
				return nil, err
			}
			item := FontChange{DocumentIndex: document, ID: id, Name: declaration.font.FontName}
			change, err := e.prepareFontBinding(ctx, scan, id, mode, FontFile{}, 0, pending.files)
			if err != nil {
				if ctx.Err() != nil {
					scan.release()
					return nil, ctx.Err()
				}
				item.Reason = err.Error()
			}
			item.Changed = change != nil
			if change != nil {
				for name, patches := range change.patches {
					pending.patches[name] = append(pending.patches[name], patches...)
				}
				maps.Copy(pending.files, change.files)
				pending.fonts = append(pending.fonts, change.fonts...)
			}
			report = append(report, item)
			if err := progress("fonts", len(report), total); err != nil {
				scan.release()
				return nil, err
			}
			if item.Changed {
				changed = true
				if mode == FontEmbed {
					newlyEmbedded[fontDocKey{doc: document, id: id}] = true
				} else if mode == FontExternal {
					externalFiles = append(externalFiles, declaration.location)
				}
			}
		}
		applyErr := pending.apply(ctx, scan)
		scan.release()
		if applyErr != nil {
			return nil, applyErr
		}
	}
	if mode == FontEmbed {
		subsetChanges, subsetChanged, err := e.subsetEmbeddedFontsInReader(ctx, reader, retired, func(doc int, id string) bool {
			return newlyEmbedded[fontDocKey{doc: doc, id: id}]
		}, progress, len(report))
		if err != nil {
			return nil, err
		}
		if len(subsetChanges) != 0 {
			report = append(report, subsetChanges...)
		}
		if subsetChanged {
			changed = true
		}
	}
	if err := progress("fonts", len(report), len(report)); err != nil {
		return nil, err
	}
	if changed {
		if err := progress("commit", 0, 1); err != nil {
			return nil, err
		}
		if err := pruneUnreferencedFiles(ctx, reader, externalFiles...); err != nil {
			return nil, err
		}
		err = e.commitResourceSnapshotWithCompaction(ctx, reader, true, true)
	}
	return report, err
}

// subsetEmbeddedFontsInReader 按全包实际用字裁剪快照中可安全裁剪的内嵌字体，跳过已汇报的新嵌入记录
// 入参: ctx 取消上下文, reader 包快照, retired 待淘汰路径集合, skipReport 是否跳过变更项汇报回调, progress 阶段进度回调, reported 已汇报总数
// 返回: []FontChange 新增裁剪记录, bool 是否有字体文件被缩小, error 取消或结构错误
func (e *Editor) subsetEmbeddedFontsInReader(ctx context.Context, reader *Reader, retired map[string]bool, skipReport func(doc int, id string) bool, progress func(stage string, completed, total int) error, reported int) ([]FontChange, bool, error) {
	protectedFiles, sigErr := reader.signatureReferenceFiles(ctx, -1)
	if sigErr != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, nil
	}
	var versionProtected map[string]bool
	if reader.packageVersioned() {
		var verErr error
		versionProtected, verErr = reader.packageVersionPreservedFiles(ctx)
		if verErr != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, nil
		}
	}
	read := func(name string) ([]byte, error) { return reader.readFileViewContext(ctx, name) }
	refs, resources, references, safe, err := scanEditorResourceFiles(ctx, reader, reader.files, nil, maps.Clone(reader.ensureFileNames()), retired, editorProgress(nil), true, nil)
	if err != nil {
		return nil, false, err
	}
	if !safe || refs.fontUnsafe {
		return nil, false, nil
	}
	scoped, scopeErr := resourceReferenceScopes(ctx, refs.documents, resources, references, "")
	if scopeErr != nil {
		return nil, false, scopeErr
	}
	if scoped == nil {
		return nil, false, nil
	}
	usage, err := resourceFontUsageWithResolver(ctx, resources, scoped, read, reader.resolvePackagePath)
	if err != nil {
		return nil, false, err
	}
	markReferenceFilesUnsafe(usage, references, reader.resolvePackagePath)
	type docFontDecl struct {
		id       string
		name     string
		location string
	}
	type docFontEntry struct {
		document     int
		fonts        map[string]docFontDecl
		duplicateIDs map[string]bool
	}
	resourceSet := make(map[string]bool, len(resources))
	for _, resPath := range resources {
		resourceSet[resPath] = true
	}
	docCount := reader.DocumentCount()
	docResources := make([][]string, docCount)
	if reader.ofd != nil && len(reader.ofd.DocBody) == docCount && references != nil {
		for docIdx := range docCount {
			docRoot := reader.ofd.DocBody[docIdx].DocRoot
			if reader.ofd.DocBody[docIdx].versioned || docIdx == reader.documentIndex && reader.selectedVersion != nil {
				view, viewErr := editorDocumentViewContext(ctx, reader, docIdx)
				if viewErr != nil {
					return nil, false, viewErr
				}
				resolvedRoot, rootErr := view.DocumentRootContext(ctx)
				view.Close()
				if rootErr != nil {
					return nil, false, rootErr
				}
				docRoot = resolvedRoot
			}
			rootPath := reader.resolvePackagePath(docRoot)
			if rootPath == "" || rootPath == "." {
				continue
			}
			visited := make(map[string]bool)
			queue := []string{rootPath}
			visited[rootPath] = true
			var foundRes []string
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				if resourceSet[cur] {
					foundRes = append(foundRes, cur)
				}
				nodeRefs := references[cur]
				if nodeRefs == nil {
					continue
				}
				for target, role := range nodeRefs.roles {
					if role&packageReferenceXML == 0 {
						continue
					}
					next := reader.resolvePackagePath(target)
					if next == "" || next == "." || visited[next] {
						continue
					}
					visited[next] = true
					queue = append(queue, next)
				}
			}
			slices.Sort(foundRes)
			docResources[docIdx] = foundRes
		}
	} else {
		sortedRes := slices.Clone(resources)
		slices.Sort(sortedRes)
		for docIdx := range docCount {
			docResources[docIdx] = sortedRes
		}
	}
	parsedResFonts := make(map[string][]docFontDecl, len(resources))
	for _, resPath := range resources {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		resData, readErr := read(resPath)
		if readErr != nil {
			return nil, false, readErr
		}
		root, parseErr := parseEditorXMLContext(ctx, resData)
		if parseErr != nil {
			return nil, false, parseErr
		}
		baseLoc := root.attr("BaseLoc")
		var decls []docFontDecl
		for fontNode := range editorResourceNodes(root, "Fonts", "Font") {
			if fontNode.childAt("FontFile", 1) != nil {
				return nil, false, fmt.Errorf("multiple font files for %s", fontNode.attr("ID"))
			}
			var font Font
			if err := xml.Unmarshal(resData[fontNode.start:fontNode.end], &font); err != nil {
				return nil, false, err
			}
			id := editorResourceID(font.ID)
			if id == "" {
				continue
			}
			loc := ""
			if font.FontFile != "" {
				loc = resolveResourcePath(resPath, baseLoc, font.FontFile)
			}
			decls = append(decls, docFontDecl{id: id, name: font.FontName, location: loc})
		}
		parsedResFonts[resPath] = decls
	}
	entries := make([]docFontEntry, 0, docCount)
	for docIdx := range docCount {
		entry := docFontEntry{document: docIdx, fonts: make(map[string]docFontDecl), duplicateIDs: make(map[string]bool)}
		for _, resPath := range docResources[docIdx] {
			fileSeen := make(map[string]bool)
			for _, decl := range parsedResFonts[resPath] {
				if fileSeen[decl.id] {
					return nil, false, fmt.Errorf("missing or duplicate font ID %q", decl.id)
				}
				fileSeen[decl.id] = true
				if _, exists := entry.fonts[decl.id]; exists {
					entry.duplicateIDs[decl.id] = true
				} else {
					entry.fonts[decl.id] = decl
				}
			}
		}
		entries = append(entries, entry)
	}
	type subsetFileOutcome struct {
		shrunk bool
		reason string
	}
	processed := make(map[string]subsetFileOutcome)
	type pendingSubsetFont struct {
		cleanLoc string
		rawLoc   string
		data     []byte
		key      editorSourceFontKey
		usage    *editorFontUsage
	}
	var pending []pendingSubsetFont
	var batchTasks []editorSourceFontTask
	seenLoc := make(map[string]bool)
	seenTaskKey := make(map[editorSourceFontKey]bool)
	for _, entry := range entries {
		for _, id := range slices.Sorted(maps.Keys(entry.fonts)) {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			decl := entry.fonts[id]
			if decl.location == "" || entry.duplicateIDs[id] {
				continue
			}
			cleanLoc := reader.resolvePackagePath(decl.location)
			if seenLoc[cleanLoc] {
				continue
			}
			seenLoc[cleanLoc] = true
			if protectedFiles[cleanLoc] || protectedFiles[cleanPackagePath(decl.location)] || versionProtected[cleanLoc] || versionProtected[cleanPackagePath(decl.location)] {
				processed[cleanLoc] = subsetFileOutcome{}
				continue
			}
			fontUsage := usage[cleanLoc]
			if fontUsage == nil {
				fontUsage = usage[cleanPackagePath(decl.location)]
			}
			if fontUsage == nil || fontUsage.unsafe || len(fontUsage.chars)+len(fontUsage.glyphs) == 0 {
				processed[cleanLoc] = subsetFileOutcome{}
				continue
			}
			data, readErr := read(cleanLoc)
			if readErr != nil {
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				processed[cleanLoc] = subsetFileOutcome{reason: readErr.Error()}
				continue
			}
			if bytes.HasPrefix(data, []byte("ttcf")) {
				processed[cleanLoc] = subsetFileOutcome{}
				continue
			}
			cacheKey, chars, glyphs := buildEditorSourceFontKey(data, fontUsage)
			pending = append(pending, pendingSubsetFont{cleanLoc: cleanLoc, rawLoc: decl.location, data: data, key: cacheKey, usage: fontUsage})
			if !seenTaskKey[cacheKey] {
				seenTaskKey[cacheKey] = true
				batchTasks = append(batchTasks, editorSourceFontTask{name: cleanLoc, key: cacheKey, data: data, characters: chars, glyphs: glyphs})
			}
		}
	}
	var fontCache editorSourceFontCache
	var batchErrs map[editorSourceFontKey]error
	if len(batchTasks) >= 2 {
		var batchErr error
		batchErrs, batchErr = fontCache.prepareBatch(ctx, e.backends.FontResources, batchTasks)
		if batchErr != nil {
			return nil, false, batchErr
		}
	}
	changed := false
	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		var outcome subsetFileOutcome
		if subErr := batchErrs[item.key]; subErr != nil {
			outcome.reason = subErr.Error()
		} else {
			candidate, subErr := fontCache.subset(ctx, e.backends.FontResources, item.data, item.usage)
			if subErr != nil {
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				outcome.reason = subErr.Error()
			} else if len(candidate) > 0 && len(candidate) < len(item.data) {
				if reader.files == nil {
					reader.files = make(map[string][]byte)
				}
				reader.files[item.cleanLoc] = candidate
				outcome.shrunk = true
				changed = true
			}
		}
		processed[item.cleanLoc] = outcome
	}
	var extra []FontChange
	for _, entry := range entries {
		ids := slices.Sorted(maps.Keys(entry.fonts))
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			decl := entry.fonts[id]
			if decl.location == "" || entry.duplicateIDs[id] {
				continue
			}
			cleanLoc := reader.resolvePackagePath(decl.location)
			outcome := processed[cleanLoc]
			if (outcome.shrunk || outcome.reason != "") && (skipReport == nil || !skipReport(entry.document, id)) {
				extra = append(extra, FontChange{DocumentIndex: entry.document, ID: id, Name: decl.name, Changed: outcome.shrunk, Reason: outcome.reason})
				if progress != nil {
					if err := progress("fonts", reported+len(extra), 0); err != nil {
						return nil, false, err
					}
				}
			}
		}
	}
	return extra, changed, nil
}

// changeFont 在独立包快照中修改单个字体，成功后一次提交
// 入参: ctx 取消上下文, id 字体标识, mode 保存方式, file 字体数据, index 集合索引
// 返回: error 检查或提交错误
func (e *Editor) changeFont(ctx context.Context, id string, mode FontMode, file FontFile, index int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	reader, err := e.Reader(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	scan, err := scanEditorFonts(ctx, reader, reader.DocumentIndex())
	if err != nil {
		return err
	}
	defer scan.release()
	protectedFiles, allProtected, err := signatureProtectedFontFiles(ctx, reader)
	if err != nil {
		return err
	}
	scan.protectedReady = true
	scan.protectedFiles = protectedFiles
	scan.allProtected = allProtected
	changed, err := e.changeFontSnapshot(ctx, scan, id, mode, file, index)
	if err != nil || !changed {
		return err
	}
	if location := scan.fonts[editorResourceID(id)].location; location != "" {
		if err := pruneUnreferencedFiles(ctx, reader, location); err != nil {
			return err
		}
	}
	return e.commitResourceSnapshotWithCompaction(ctx, reader, true, true)
}

// changeFontSnapshot 校验字体全部文字引用并修改独立阅读器，不改写正文定位
// 入参: ctx 取消上下文, scan 文档引用, id 字体标识, mode 保存方式, file 字体文件, index 集合索引
// 返回: bool 是否修改, error 字体或结构错误
func (e *Editor) changeFontSnapshot(ctx context.Context, scan *editorFontDocument, id string, mode FontMode, file FontFile, index int) (bool, error) {
	change, err := e.prepareFontBinding(ctx, scan, id, mode, file, index, nil)
	if err != nil || change == nil {
		return false, err
	}
	if err := change.apply(ctx, scan); err != nil {
		return false, err
	}
	return true, nil
}

// prepareFontBinding 校验单个字体并生成独立修改集，不改变文档及已准备的资源
// 入参: ctx 取消上下文, scan 文档引用, id 字体标识, mode 保存方式, file 字体文件, index 集合索引, pending 已准备的资源文件
// 返回: *editorFontChange 字体修改，无需处理时为nil, error 字体或结构错误
func (e *Editor) prepareFontBinding(ctx context.Context, scan *editorFontDocument, id string, mode FontMode, file FontFile, index int, pending map[string][]byte) (*editorFontChange, error) {
	key := editorResourceID(id)
	declaration := scan.fonts[key]
	if declaration == nil {
		return nil, fmt.Errorf("font not found: %s", id)
	}
	if scan.duplicateIDs[key] {
		return nil, fmt.Errorf("ambiguous font ID: %s", id)
	}
	explicit := mode == FontEmbed && len(file.Data) != 0
	if (mode == FontEmbed) == (declaration.location != "") && !explicit {
		return nil, nil
	}
	if !scan.protectedReady {
		protectedFiles, allProtected, protErr := signatureProtectedFontFiles(ctx, scan.reader)
		if protErr != nil {
			return nil, protErr
		}
		scan.protectedReady = true
		scan.protectedFiles = protectedFiles
		scan.allProtected = allProtected
	}
	if isFontFileSignatureProtected(scan.reader, scan.protectedFiles, scan.allProtected, declaration.file.name) {
		return nil, fmt.Errorf("font resource is protected by signature")
	}
	if scan.unsafe {
		return nil, fmt.Errorf("font references include unsupported content")
	}
	if e.backends.FontResources == nil {
		return nil, ErrBackendUnavailable
	}
	var data []byte
	var err error
	if mode == FontExternal {
		data, err = scan.fontCache.read(ctx, scan.reader, declaration.location)
		if err != nil {
			return nil, err
		}
		file = FontFile{Data: data}
		if bytes.HasPrefix(data, []byte("ttcf")) {
			index = basefont.CollectionIndex(data, []string{declaration.font.FontName, declaration.font.FamilyName}, declaration.font.Bold, declaration.font.Italic)
		}
	} else if len(file.Data) == 0 {
		file, err = e.resolveBindingFont(ctx, scan, declaration)
		if err != nil {
			return nil, err
		}
		index = 0
	}
	parsed, err := scan.fontCache.open(ctx, e.backends.FontResources, file, index)
	if err != nil {
		return nil, err
	}
	if mode == FontEmbed {
		if err := basefont.ValidateEmbedding(parsed.Data); err != nil {
			return nil, err
		}
	}
	var original FontFile
	var originalErr error
	sameEmbedded := false
	if explicit && declaration.location != "" {
		original, originalErr = originalBindingFont(ctx, scan, declaration)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sameEmbedded = originalErr == nil && sameBindingFont(original.Data, parsed.Data)
	}
	change := &editorFontChange{patches: make(map[string][]editorXMLPatch), files: make(map[string][]byte)}
	verifiedGlyphs := false
	for _, text := range scan.texts[editorResourceID(id)] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, node := text.file, text.node
		var object TextObject
		decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(file.data[node.start:node.end])), ctx: ctx})
		if err := decoder.Decode(&object); err != nil {
			return nil, err
		}
		if err := checkFontBinding(ctx, object, parsed, mode); err != nil {
			return nil, err
		}
		if explicit && len(object.CGTransform) != 0 && !verifiedGlyphs {
			source, err := original, originalErr
			if declaration.location == "" {
				source, err = e.resolveBindingFont(ctx, scan, declaration)
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if err != nil || !sameBindingFont(source.Data, parsed.Data) {
				return nil, fmt.Errorf("font glyph mapping requires the original font")
			}
			verifiedGlyphs = true
		}
		if mode == FontExternal {
			for _, child := range node.children {
				if child.matchesOFD("CGTransform") {
					if isFontFileSignatureProtected(scan.reader, scan.protectedFiles, scan.allProtected, file.name) {
						return nil, fmt.Errorf("font page is protected by signature")
					}
					change.patches[file.name] = append(change.patches[file.name], editorXMLPatch{start: child.start, end: child.end})
				}
			}
		}
	}
	if sameEmbedded {
		return nil, ctx.Err()
	}
	data = declaration.file.data
	node := declaration.node
	fontFile := node.child("FontFile")
	var fragment []byte
	if mode == FontEmbed {
		digest := sha256.Sum256(parsed.Data)
		name, reused, err := fontBindingFile(ctx, scan.reader, pending, fmt.Sprintf("Fonts/%x%s", digest, parsed.Extension), parsed.Data)
		if err != nil {
			return nil, err
		}
		if !reused {
			change.files[name] = bytes.Clone(parsed.Data)
		}
		content := node.textXML("FontFile", "/"+name)
		if fontFile != nil {
			fragment = editorPatchXML(data[node.start:node.end], []editorXMLPatch{{fontFile.start - node.start, fontFile.end - node.start, content}})
		} else if node.open == node.end {
			patch := editorXMLContent(data, node, content)
			patch.start -= node.start
			patch.end -= node.start
			fragment = editorPatchXML(data[node.start:node.end], []editorXMLPatch{patch})
		} else {
			fragment = editorPatchXML(data[node.start:node.end], []editorXMLPatch{{node.close - node.start, node.close - node.start, content}})
		}
	} else {
		if fontFile == nil {
			return nil, fmt.Errorf("font file declaration is missing")
		}
		fragment = editorPatchXML(data[node.start:node.end], []editorXMLPatch{{fontFile.start - node.start, fontFile.end - node.start, nil}})
		for _, field := range []string{"FontName", "FamilyName"} {
			root, err := parseEditorXMLContext(ctx, fragment)
			if err != nil {
				return nil, err
			}
			value := root.attr(field)
			if stripped := externalFontName(value); stripped != value {
				fragment, err = editorXMLAttribute(fragment, root, field, stripped)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if explicit {
		for _, field := range []struct{ name, value string }{{"FontName", parsed.Font.FontName}, {"FamilyName", parsed.Font.FamilyName}, {"Charset", "unicode"}} {
			root, err := parseEditorXMLContext(ctx, fragment)
			if err != nil {
				return nil, err
			}
			fragment, err = editorXMLAttribute(fragment, root, field.name, field.value)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	change.patches[declaration.file.name] = append(change.patches[declaration.file.name], editorXMLPatch{node.start, node.end, fragment})
	change.fonts = append(change.fonts, editorResourceID(id))
	return change, nil
}

// resolveBindingFont 精确匹配当前字体并提取独立字体数据，集合索引不传递到提取结果
// 同一文档复用入口和资源定义，字体解析结果不跨调用保留
// 入参: ctx 取消上下文, scan 文档引用, declaration 字体声明
// 返回: FontFile 独立字体, error 匹配或解析错误
func (e *Editor) resolveBindingFont(ctx context.Context, scan *editorFontDocument, declaration *editorFontDeclaration) (FontFile, error) {
	if err := ctx.Err(); err != nil {
		return FontFile{}, err
	}
	reader := scan.fontReader
	if reader == nil {
		resources := e.runtime
		if resources == nil {
			resources = scan.reader.runtime
		}
		reader = &Reader{zip: scan.reader.zip, fastZip: scan.reader.fastZip, encrypted: scan.reader.encryptedSource(), sourceFile: scan.reader.sourceFile, files: maps.Clone(scan.reader.files), deleted: maps.Clone(scan.reader.currentDeleted()), documentIndex: scan.index, runtime: resources, compatibility: e.compatibility}
		if scan.index == scan.reader.documentIndex {
			reader.selectedVersion = scan.reader.selectedVersion
		}
		if err := reader.initRootContext(ctx); err != nil {
			reader.releaseZipScratch()
			return FontFile{}, err
		}
		if _, err := reader.docContext(ctx); err != nil {
			reader.releaseZipScratch()
			return FontFile{}, err
		}
		scan.fontReader = reader
	}
	definition := declaration.font
	definition.FontFile = ""
	local := &parsedRes{}
	local.fonts.put(definition.ID, &definition)
	reader.fontCache[definition.ID] = &definition
	renderer := e.newRenderer(reader)
	defer renderer.bindParsedResources([]*parsedRes{local})()
	renderer.pageContext = ctx
	resolved, err := renderer.ResolveFont(definition.ID, true)
	if err != nil {
		return FontFile{}, err
	}
	if !resolved.Exact {
		return FontFile{}, fmt.Errorf("exact font is unavailable")
	}
	file := FontFile{Data: resolved.Data}
	index := 0
	if bytes.HasPrefix(file.Data, []byte("ttcf")) && resolved.Face != nil {
		index = resolved.Face.Index
	}
	data, err := file.Face(index)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return FontFile{}, cancelErr
	}
	return FontFile{Data: data}, err
}

// commitResourceSnapshot 重建资源缓存并记录包快照，避免旧缓存跨撤销或重做复用
// 入参: ctx 取消上下文, reader 修改后的独立快照
// 返回: error 重建错误
func (e *Editor) commitResourceSnapshot(ctx context.Context, reader *Reader) error {
	return e.commitResourceSnapshotWithCompaction(ctx, reader, false, false)
}

// commitResourceSnapshotWithCompaction 重建资源缓存并按需标记输出前资源整理与字体裁剪状态
// 入参: ctx 取消上下文, reader 修改后的独立快照, forceShrink 是否强制标记待裁剪, fontsChanged 是否明确变更字体声明
// 返回: error 重建错误
func (e *Editor) commitResourceSnapshotWithCompaction(ctx context.Context, reader *Reader, forceShrink, fontsChanged bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceFile := reader.sourceFile
	if sourceFile == nil {
		sourceFile = e.sourceFile
	}
	resources := e.runtime
	if resources == nil {
		resources = reader.runtime
	}
	pdfDest := e.pdfDestinations.clone()
	if pdfDest == nil {
		pdfDest = reader.pdfDestinations.clone()
	}
	files := maps.Clone(reader.currentFiles())
	if len(reader.currentMemPages()) != 0 {
		if files == nil {
			files = make(map[string][]byte, len(reader.currentMemPages()))
		}
		if err := reader.materializeMemPagesContext(ctx, files); err != nil {
			return err
		}
	}
	clean := &Reader{zip: reader.zip, fastZip: reader.fastZip, encrypted: reader.encryptedSource(), sourceFile: sourceFile, files: files, deleted: maps.Clone(reader.currentDeleted()), documentIndex: reader.DocumentIndex(), selectedVersion: reader.selectedVersion, runtime: resources, pdfDestinations: pdfDest, uncompactedFonts: reader.uncompactedFonts, compatibility: e.compatibility}
	defer clean.releaseZipScratch()
	if err := clean.initRootContext(ctx); err != nil {
		return err
	}
	next, err := clean.EditorContext(ctx)
	if err != nil {
		return err
	}
	nextHold := next.encHold
	defer func() {
		nextHold.release()
	}()
	if err := next.retainPendingResources(ctx, e); err != nil {
		return err
	}
	hasMaterializedFont, err := next.retainMaterializedFonts(ctx, e)
	if err != nil {
		return err
	}
	if err := next.retainLoadedStates(ctx, e); err != nil {
		return err
	}
	if next.source != nil && (forceShrink || e.source == nil || hasMaterializedFont || !e.canSkipResourceCompaction(e.source.reader)) {
		next.source.mayShrinkResources = true
	}
	if e.source != nil && next.source != nil {
		retired := maps.Clone(e.source.retiredAttachments)
		keptSource := make(map[string]bool, len(e.pages))
		for _, page := range e.pages {
			if e.source.pages[page.ID] != nil {
				keptSource[page.ID] = true
			}
		}
		retired, err = e.collectRetiredPages(ctx, keptSource, retired)
		if err != nil {
			return err
		}
		if len(retired) != 0 {
			if e.source.reader != nil {
				for name := range maps.Clone(retired) {
					if actual := e.source.reader.resolvePackagePath(name); actual != name && validPackagePath(actual) {
						delete(retired, name)
						retired[actual] = true
					}
				}
			}
			for name, data := range reader.files {
				cleanName := cleanPackagePath(name)
				if !retired[cleanName] {
					continue
				}
				if e.source.reader != nil {
					if prev, existed := e.source.reader.files[name]; existed && bytes.Equal(prev, data) {
						continue
					}
					if prev, existed := e.source.reader.files[cleanName]; existed && bytes.Equal(prev, data) {
						continue
					}
				}
				delete(retired, cleanName)
			}
			if len(retired) != 0 {
				next.source.retiredAttachments = retired
			}
		}
		next.source.removedAttachments = maps.Clone(e.source.removedAttachments)
		next.source.retiredTemplates = maps.Clone(e.source.retiredTemplates)
		next.source.structureObjects = cloneNestedMap(e.source.structureObjects)
		next.source.structureStarts = cloneNestedMap(e.source.structureStarts)
		next.source.fallbackDocID = e.source.fallbackDocID
		next.source.fromNew = e.source.fromNew
	} else if e.source == nil && next.source != nil && next.DocumentCount() == 1 {
		next.source.fromNew = true
	}
	next.identityCounter, next.docTokens, next.verTokens = e.identityCounter, e.docTokens, e.verTokens
	if err := ctx.Err(); err != nil {
		return err
	}
	before := e.transactionSnapshot()
	before.pdfDestinations = e.pdfDestinations.clone()
	if !fontsChanged {
		fontsChanged = hasMaterializedFont || !sameEditorSourceFonts(before.source, next.source) || !sameEditorFontResources(before.resources, next.resources)
	}
	e.restoreResourceSnapshot(*next)
	if change := e.recordChangeScope(EditorChanges{All: true, FontsChanged: fontsChanged, FontsOverwritten: fontsChanged}); change != nil {
		after := e.transactionSnapshot()
		after.pdfDestinations = e.pdfDestinations.clone()
		before.history, after.history = nil, nil
		before.encryption, before.encHold, after.encryption, after.encHold, before.xmlRefCache, after.xmlRefCache = nil, nil, nil, nil, nil, nil
		beforeState, afterState := &before, &after
		change.undo = func(e *Editor) {
			afterState.retainDocumentResources(e)
			e.restoreResourceSnapshot(*beforeState)
		}
		change.redo = func(e *Editor) {
			beforeState.retainDocumentResources(e)
			e.restoreResourceSnapshot(*afterState)
		}
		change.pruneResources = func(dead map[string]bool) {
			pruneEditorStateResources(beforeState, dead)
			pruneEditorStateResources(afterState, dead)
		}
	}
	return nil
}

// retainPendingResources 保留未写入包的会话资源及未变化的注册映射，不提前持久化资源
// 入参: ctx 取消上下文, source 修改前的编辑状态
// 返回: error 取消错误
func (e *Editor) retainPendingResources(ctx context.Context, source *Editor) error {
	e.maxID = max(e.maxID, source.maxID)
	if len(source.resources) == 0 && len(source.resourceID) == 0 && len(source.pendingFonts) == 0 {
		return ctx.Err()
	}
	used := make(map[string]bool)
	var files map[string]bool
	if len(source.resources) != 0 {
		var fonts, images []editorResource
		var spaces []ColorSpace
		var err error
		fonts, images, spaces, files, _, err = source.usedResources(ctx)
		if err != nil {
			return err
		}
		for _, resource := range fonts {
			used[resource.font.ID] = true
		}
		for _, resource := range images {
			used[resource.image.ID] = true
		}
		for _, space := range spaces {
			used[space.ID] = true
		}
	}
	retained := make(map[string]bool)
	registered := make(map[string]editorResource)
	for _, resource := range source.resources {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := resource.definition()
		switch {
		case resource.font != nil:
			id = resource.font.ID
		case resource.image != nil:
			id = resource.image.ID
		case resource.space != nil:
			id = resource.space.ID
		}
		registered[id] = resource
		if id == "" || used[id] || files[resource.name] {
			continue
		}
		_, exists, err := e.sourceResourceFileContext(ctx, id, "")
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		e.resources = append(e.resources, resource)
		retained[id] = true
		if font := source.fonts[id]; font != nil {
			e.fonts[id] = font
		}
		if resource.font != nil {
			if key := editorResourceID(id); key != "" && source.pendingFonts[key] {
				if e.pendingFonts == nil {
					e.pendingFonts = make(map[string]bool)
				}
				e.pendingFonts[key] = true
			}
		}
		if size, exists := source.images[id]; exists {
			e.images[id] = size
		}
	}
	checked := make(map[string]bool)
	for key, id := range source.resourceID {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !retained[id] && !checked[id] {
			checked[id] = true
			resource, local := registered[id]
			if !local {
				resource = source.registeredResource(id)
			}
			unchanged, err := e.matchesRegisteredResource(ctx, source, resource, id, local)
			if err != nil {
				return err
			}
			retained[id] = unchanged
		}
		if retained[id] {
			e.resourceID[key] = id
			if font := source.fonts[id]; font != nil {
				e.fonts[id] = font
			}
			if size, exists := source.images[id]; exists {
				e.images[id] = size
			}
		}
	}
	if retained[source.fontRegistration.id] {
		e.fontRegistration = source.fontRegistration
	}
	if source.pendingFonts[""] {
		if e.pendingFonts == nil {
			e.pendingFonts = make(map[string]bool)
		}
		e.pendingFonts[""] = true
	}
	return ctx.Err()
}

// retainLoadedStates 在重建资源快照后保留已加载页面及注解的内存会话状态
// 入参: ctx 取消上下文, source 修改前的编辑状态
// 返回: error 页面读取或取消错误
func (e *Editor) retainLoadedStates(ctx context.Context, source *Editor) error {
	if source.source != nil && e.source != nil {
		if len(source.source.annotationStates) != 0 {
			cloned := make(map[string]map[string]editorCompositeState, len(source.source.annotationStates))
			for key, states := range source.source.annotationStates {
				cloned[key] = maps.Clone(states)
			}
			e.source.annotationStates = cloned
		}
		if len(source.source.templateStates) != 0 {
			cloned := make(map[string]map[string]editorCompositeState, len(source.source.templateStates))
			for key, states := range source.source.templateStates {
				cloned[key] = maps.Clone(states)
			}
			e.source.templateStates = cloned
		}
	}
	pageMap := make(map[string]int, len(e.pages))
	for i, page := range e.pages {
		pageMap[page.ID] = i
	}
	for _, oldPage := range source.pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(oldPage.Content.Layer) == 0 {
			continue
		}
		nextIndex, ok := pageMap[oldPage.ID]
		if !ok {
			continue
		}
		saved := make(map[string]GraphicObject)
		for _, layer := range oldPage.Content.Layer {
			for _, obj := range layer.Objects {
				hasState := obj.state != nil && *obj.state != (editorCompositeState{})
				hasLayout := obj.Type == "TextObject" && obj.TextObject.layout != nil
				hasStates := obj.Type == "CompositeObject" && len(obj.CompositeObject.states) != 0
				if hasState || hasLayout || hasStates {
					saved[editorObjectID(obj)] = obj
				}
			}
		}
		if len(saved) == 0 {
			continue
		}
		page, err := e.pageContext(ctx, nextIndex)
		if err != nil {
			return err
		}
		for i := range page.Content.Layer {
			for j := range page.Content.Layer[i].Objects {
				target := &page.Content.Layer[i].Objects[j]
				prev, found := saved[editorObjectID(*target)]
				if !found {
					continue
				}
				target.setCompositeState(prev.compositeState())
				if target.Type == "TextObject" && prev.Type == "TextObject" && prev.TextObject.layout != nil && target.TextObject.textDigest() == prev.TextObject.textDigest() {
					target.TextObject.layout = prev.TextObject.layout
				}
				if target.Type == "CompositeObject" && prev.Type == "CompositeObject" && len(prev.CompositeObject.states) != 0 {
					target.CompositeObject.states = maps.Clone(prev.CompositeObject.states)
				}
			}
		}
	}
	return ctx.Err()
}

// registeredResource 获取已加载的资源定义及文件路径，不扫描页面或其他文档
// 入参: id 资源标识
// 返回: editorResource 资源定义，未找到时为空
func (e *Editor) registeredResource(id string) editorResource {
	if e.source == nil {
		return editorResource{}
	}
	reader := e.source.reader
	if font, ok := e.sourceFont(id); ok && font != nil {
		resource := editorResource{font: font}
		if font.FontFile != "" {
			resource.name = reader.ResPath(font.FontFile)
		}
		return resource
	}
	if media, ok := e.sourceMedia(id); ok && media != nil {
		return editorResource{image: media, name: reader.ResPath(media.MediaFile)}
	}
	if space, ok := e.sourceColorSpace(id); ok && space != nil && space.Profile != "" {
		return editorResource{space: space, name: reader.ResPath(space.Profile)}
	}
	return editorResource{}
}

// matchesRegisteredResource 核对同一注册标识的定义与内容，允许文件迁移但不复用已变化的资源
// 入参: ctx 取消上下文, source 原状态, before 原资源, id 资源标识, local 是否为会话资源
// 返回: bool 是否可保留注册映射, error 取消错误
func (e *Editor) matchesRegisteredResource(ctx context.Context, source *Editor, before editorResource, id string, local bool) (bool, error) {
	after := e.registeredResource(id)
	switch {
	case before.font != nil && after.font != nil:
		x, y := *before.font, *after.font
		if (x.FontFile == "") != (y.FontFile == "") {
			return false, ctx.Err()
		}
		x.ID, y.ID = editorResourceID(x.ID), editorResourceID(y.ID)
		x.FontFile, y.FontFile = "", ""
		if x != y {
			return false, ctx.Err()
		}
		if before.font.FontFile == "" {
			return true, ctx.Err()
		}
	case before.image != nil && after.image != nil:
		x, y := *before.image, *after.image
		x.ID, y.ID = editorResourceID(x.ID), editorResourceID(y.ID)
		x.MediaFile, y.MediaFile = "", ""
		if x != y {
			return false, ctx.Err()
		}
	case before.space != nil && after.space != nil:
		if before.space.Type != after.space.Type {
			return false, ctx.Err()
		}
	default:
		return false, ctx.Err()
	}
	data := before.data
	if !local {
		var err error
		data, err = source.source.reader.readFileViewContext(ctx, before.name)
		if err != nil {
			return false, ctx.Err()
		}
	}
	if len(data) == 0 || after.name == "" {
		return false, ctx.Err()
	}
	matched, err := packageDataEqual(ctx, e.source.reader, after.name, data)
	if err != nil {
		return false, ctx.Err()
	}
	return matched, ctx.Err()
}

// restoreResourceSnapshot 恢复资源修改前后的包状态，保留运行配置与撤销队列
// 入参: state 包快照
func (e *Editor) restoreResourceSnapshot(state Editor) {
	dest := state.pdfDestinations
	state = state.transactionSnapshot()
	state.retainDocumentResources(e)
	if dest != nil {
		state.pdfDestinations = dest.clone()
	} else {
		state.pdfDestinations = e.pdfDestinations.clone()
	}
	if state.identityCounter == nil {
		state.identityCounter = e.identityCounter
	}
	state.history, state.historyIndex, state.historyLimit, state.historyBaseRefs = e.history, e.historyIndex, e.historyLimit, e.historyBaseRefs
	state.serial, state.revision = e.serial, e.revision
	if !sameBackend(state.backends.FontResources, e.backends.FontResources) {
		state.clearFontResourceCache()
	}
	state.backends, state.fontDirs, state.fontFS = e.backends, e.fontDirs, e.fontFS
	state.SetRuntime(e.runtime)
	state.encryption, state.encHold, state.output, state.OnWriteProgress = e.encryption, e.encHold, e.output, e.OnWriteProgress
	state.saveTarget, state.sourceFile = e.saveTarget, e.sourceFile
	state.fontRenderer, state.fontSourcesCache = nil, nil
	state.fontMetrics = make(map[string]FontMetrics)
	e.cowFreezeAll()
	e.pageCOW.release()
	*e = state
	e.syncEncryptionHold()
}

// apply 合并同一文档的XML修改，再统一隔离其他文档及版本使用的文件
// 入参: ctx 取消上下文, scan 修改前的文档引用
// 返回: error 取消、引用或结构错误
func (c *editorFontChange) apply(ctx context.Context, scan *editorFontDocument) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(c.patches) == 0 && len(c.files) == 0 {
		return nil
	}
	changes := maps.Clone(c.files)
	for name, patches := range c.patches {
		if err := ctx.Err(); err != nil {
			return err
		}
		changes[name] = editorPatchXML(scan.files[name].data, patches)
	}
	if err := invalidateResourcePreviews(ctx, scan, changes, c.fonts...); err != nil {
		return err
	}
	for name := range changes {
		if _, explicit := c.patches[name]; explicit {
			continue
		}
		if _, added := c.files[name]; added {
			continue
		}
		if isFontFileSignatureProtected(scan.reader, scan.protectedFiles, scan.allProtected, name) {
			delete(changes, name)
		}
	}
	return scan.apply(ctx, changes)
}

// read 复用当前文档最近读取的字体，避免共享引用重复解压，不缓存错误或取消结果
// 入参: ctx 取消上下文, reader 包快照, name 字体路径
// 返回: []byte 只读字体数据, error 读取或取消错误
func (c *editorBindingFontCache) read(ctx context.Context, reader *Reader, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name = cleanPackagePath(name)
	if c.source == name && c.data != nil {
		return c.data, nil
	}
	c.source, c.data = "", nil
	data, err := reader.readFileViewContext(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.source, c.data = name, data
	return data, nil
}

// open 按字体内容、名称及集合索引复用最近的解析结果，不缓存错误或取消结果
// 入参: ctx 取消上下文, backend 字体资源后端, file 字体文件, index 集合索引
// 返回: *FontResource 只读字体资源, error 解析或取消错误
func (c *editorBindingFontCache) open(ctx context.Context, backend FontResourceBackend, file FontFile, index int) (*FontResource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checksum := sha256.Sum256(file.Data)
	if c.font != nil && c.checksum == checksum && c.name == file.Name && c.index == index {
		return c.font, ctx.Err()
	}
	c.font = nil
	font, err := backend.OpenFontResource(file, index)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.checksum, c.name, c.index, c.font = checksum, file.Name, index, font
	return font, nil
}
