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
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// PageImportOptions 页面导入选项，零值仅导入页面及其关联资源
// OnProgress按ids、pages、resources、commit阶段回报进度，total为0表示总量未知
// 回调返回错误则取消导入，commit检查点之后统一提交；回调不可重入修改编辑器
// AllowDecrypted显式允许将加密来源导入未加密目标，不影响原文件
type PageImportOptions struct {
	Outlines       bool
	AllowDecrypted bool
	OnProgress     func(stage string, completed, total int) error
}

// ObjectImportOptions 跨文档对象迁移选项，位移单位为毫米
// AllowDecrypted显式允许将加密来源导入未加密目标，进度回调返回错误时撤销整个操作
type ObjectImportOptions struct {
	DX, DY         float64
	AllowDecrypted bool
	OnProgress     func(stage string, completed, total int) error
}

// ExternalImportOptions 配置跨格式外部输入（OFD、PDF、XPS、OpenXPS或Office）的识别、解密与导入选项
// InputFormat为空时自动识别输入格式；DocumentIndex用于按页导入时指定目标文档，按文档导入时自动保留全包全部文档
// Credentials同时用于受保护OFD、PDF与Office解密，PasswordUTF8控制PDF口令的UTF-8标准编码
// SkipHiddenSlides为true时跳过PPTX隐藏幻灯片；OOXImport配置Office修订视图、批注显示、Excel分页与签名校验
// Compatibility同时作用于格式识别、OFD阅读与渲染兼容控制，零值严格遵循标准
type ExternalImportOptions struct {
	InputFormat       string
	Credentials       *Credentials
	PasswordUTF8      bool
	DocumentIndex     int
	Strict            bool
	SkipHiddenSlides  bool
	FallbackRasterDPI float64
	Compatibility     CompatibilityOptions
	Compression       CompressionOptions
	OOXImport         OOXImportOptions
	Runtime           *Runtime
	Backends          *RenderBackends
	ReaderOptions     []ReaderOption
	RendererOptions   []RendererOption
	ResolveFile       PDFFileResolver
	ResolveReference  PDFReferenceResolver
	PageOptions       PageImportOptions
	DocumentOptions   DocumentImportOptions
}

// externalImportCloser 合并释放跨格式导入产生的临时编辑器及外部关闭器
type externalImportCloser struct {
	closers []io.Closer
}

// editorImportEntry 资源或关联索引节点及其来源
type editorImportEntry struct {
	name, base, group string
	data              []byte
	node              *editorXML
	template          bool
	ids               map[string]string
	scope             []string
}

// editorPageImport 一次插页操作的独立资源图，提交前不修改目标文档
type editorPageImport struct {
	ctx                context.Context
	reader             *Reader
	doc                *Document
	directory          string
	target             *Reader
	xmlPaths           map[string]string
	dataPaths          map[string]string
	templatePaths      map[string]string
	evidence           map[string]string
	resourceXML        []byte
	pageParts          []byte
	structureXML       []byte
	documentXML        []byte
	documentRoot       *editorXML
	docRefs            map[string]map[string]*editorXML
	maximum            uint64
	ids                map[string]string
	resIDs             map[string]string
	pages              map[string]bool
	files              map[string][]byte
	resByFile          map[string]map[string]editorImportEntry
	resourceFiles      map[string]bool
	docRes             map[string]bool
	docScope           []string
	pageScopes         map[string][]string
	pageScopesByPath   map[string][]string
	used               map[string][]byte
	usedGroups         map[string]string
	templates          map[string]TemplatePage
	templateParts      map[string][]byte
	defaultCS          string
	attachments        map[string][]byte
	attachmentMap      map[string]editorImportEntry
	attachmentIDs      map[string]bool
	removedAttachments map[string]bool
	bookmarks          map[string]Dest
	signatureIDs       *signatureIDSequence
	copyPage           bool
	strictLinks        bool
	progress           editorProgress
}

// editorProgressReader 为输入流提供可取消的分块读取检查点
type editorProgressReader struct {
	io.Reader
	progress  editorProgress
	stage     string
	completed int
}

// collectXMLPageRes 提取Page节点下声明的PageRes文本列表
// 入参: data 页面XML数据, root 页面根节点
// 返回: []string PageRes声明列表
func collectXMLPageRes(data []byte, root *editorXML) []string {
	var values []string
	if root.name.Local == "Page" {
		for _, child := range root.children {
			if child.name.Local == "PageRes" {
				values = append(values, editorImportText(data, child))
			}
		}
	}
	return values
}

// editorImportKey 统一数值标识的映射键，保留导入过程中使用的内部名称
// 入参: value 标识或内部名称
// 返回: string 映射键
func editorImportKey(value string) string {
	if id := editorResourceID(value); id != "" {
		return id
	}
	return value
}

// editorImportText 获取节点直接文本，纯文本叶子零解码直取，含实体或子节点时解码XML实体
// 入参: data XML, node 节点
// 返回: string 文本
func editorImportText(data []byte, node *editorXML) string {
	if node.open < node.close && node.close <= len(data) && len(node.children) == 0 {
		raw := data[node.open:node.close]
		if bytes.IndexByte(raw, '&') < 0 && bytes.IndexByte(raw, '<') < 0 && bytes.IndexByte(raw, '\r') < 0 {
			return string(raw)
		}
	}
	var value struct {
		Text string `xml:",chardata"`
	}
	_ = xml.Unmarshal(data[node.start:node.end], &value)
	return value.Text
}

// mergeImportIndex 向原索引追加条目，不移动原条目的相对路径基准
// 入参: ctx 取消上下文, reader 目标输入包, files 新条目, loc 原索引, fallback 新索引路径, rootName 根节点名称, entries 新条目
// 返回: string 索引绝对路径, error 错误信息
func mergeImportIndex(ctx context.Context, reader *Reader, files map[string][]byte, loc, fallback, rootName string, entries []byte) (string, error) {
	name := fallback
	var data []byte
	var err error
	if loc == "" {
		name = packageAvailableName(reader, files, fallback)
		data, err = editorXMLContainer(rootName, nil, entries)
	} else {
		name, err = editorPageLocation(reader, files, "", "/"+reader.ResPath(loc))
		if err != nil {
			return "", err
		}
		var exists bool
		data, exists = files[name]
		if !exists {
			data, err = reader.readFileViewContext(ctx, name)
		}
		if err != nil {
			return "", err
		}
		root, parseErr := parseEditorXMLContext(ctx, data)
		if parseErr != nil {
			return "", parseErr
		}
		entries, err = editorXMLGenerated(entries, root.name.Space)
		if err != nil {
			return "", err
		}
		if root.open == root.end {
			data = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, root, entries)})
		} else {
			data = editorPatchXML(data, []editorXMLPatch{{root.close, root.close, entries}})
		}
	}
	if err != nil {
		return "", err
	}
	files[name] = data
	return "/" + name, nil
}

// collectImportedSignatureFiles 从导入的签名索引片段与新写入文件集合提取全部签章自有及原始凭据文件路径
// 入参: listPath 目标签名列表路径, entries 新增Signature片段, files 新写入文件表
// 返回: []string 规范化签章文件路径列表
func collectImportedSignatureFiles(listPath string, entries []byte, files map[string][]byte) []string {
	wrapped := append([]byte(`<Signatures xmlns="http://www.ofdspec.org/2016">`), entries...)
	wrapped = append(wrapped, []byte(`</Signatures>`)...)
	var list Signatures
	if err := xml.Unmarshal(wrapped, &list); err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		clean := cleanPackagePath(p)
		if validPackagePath(clean) && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	for _, entry := range list.List {
		sigPath := signatureRefPath(listPath, entry.BaseLoc)
		add(sigPath)
		if data, ok := files[cleanPackagePath(sigPath)]; ok {
			if sigFile, err := parseSignatureFile(data); err == nil {
				if sigFile.SignedValue != "" {
					add(signatureRefPath(sigPath, sigFile.SignedValue))
				}
				if sigFile.SignedInfo.Seal.BaseLoc != "" {
					add(signatureRefPath(sigPath, sigFile.SignedInfo.Seal.BaseLoc))
				}
				for _, ref := range sigFile.SignedInfo.References.Reference {
					if ref.FileRef == "" {
						continue
					}
					refPath := cleanPackagePath(signatureRefPath(sigPath, ref.FileRef))
					if _, exists := files[refPath]; exists {
						add(refPath)
					}
				}
			}
		}
	}
	return out
}

// syncVersionSignatureManifest 将导入的签章列表与签章文件同步登记到当前版本FileList
// 入参: ctx 取消上下文, baseReader 原阅读器, parts 版本隔离后的修改集, replaceFrom 需替换的旧签名列表路径, listPath 目标签名列表路径, sigFiles 导入的签章文件列表
// 返回: bool 版本清单是否实际更新, error 读取或编码错误
func syncVersionSignatureManifest(ctx context.Context, baseReader *Reader, parts map[string][]byte, replaceFrom, listPath string, sigFiles []string) (bool, error) {
	verLoc := baseReader.resolvePackagePath(baseReader.versionInfo.Location)
	ofdName := baseReader.resolvePackagePath("OFD.xml")
	if ofdData, ok := parts[ofdName]; ok {
		if ofdRoot, err := parseEditorXMLContext(ctx, ofdData); err == nil {
			if body := ofdRoot.childAt("DocBody", baseReader.documentIndex); body != nil {
				if versions := body.child("Versions"); versions != nil {
					for _, node := range versions.children {
						if node.matchesOFD("Version") && strings.TrimSpace(node.attr("ID")) == baseReader.versionInfo.ID {
							if loc, locErr := versionFileLocation("OFD.xml", node.attr("BaseLoc")); locErr == nil {
								verLoc = baseReader.resolvePackagePath(loc)
							}
							break
						}
					}
				}
			}
		}
	}
	merged := maps.Clone(baseReader.files)
	if merged == nil {
		merged = make(map[string][]byte, len(parts))
	}
	maps.Copy(merged, parts)
	view := baseReader.deriveView(merged, baseReader.documentIndex, baseReader.selectedVersion)
	defer view.releaseZipScratch()
	addFiles := append([]string{listPath}, sigFiles...)
	_, updated, err := signatureUpdateVersionManifest(ctx, view, verLoc, replaceFrom, listPath, addFiles, nil)
	if err != nil {
		return false, err
	}
	if updated != nil {
		parts[verLoc] = updated
		return true, nil
	}
	return false, nil
}

// OpenImportReader 自动识别并打开OFD、PDF、XPS或OpenXPS输入源为只读Reader供页面或文档导入
// 关闭返回的Reader时会自动释放中间编辑器与通过WithCloser托管的外部资源
// 入参: ctx 取消上下文, input 外部文档输入, options 外部导入选项
// 返回: *Reader 只读导入阅读器, error 格式识别、解密、解析或取消错误
func OpenImportReader(ctx context.Context, input *Input, options ExternalImportOptions) (*Reader, error) {
	return openImportSource(ctx, input, options, false)
}

// validateExternalImportOptions 校验外部导入选项及ReaderOptions并计算有效文档索引
// 入参: options 外部导入选项
// 返回: readerOptions 解析后的阅读选项, int 有效文档索引, error 校验错误
func validateExternalImportOptions(options ExternalImportOptions) (readerOptions, int, error) {
	if err := options.Compatibility.Validate(); err != nil {
		return readerOptions{}, 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return readerOptions{}, 0, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return readerOptions{}, 0, fmt.Errorf("invalid fallback raster DPI")
	}
	if options.DocumentIndex < 0 {
		return readerOptions{}, 0, fmt.Errorf("document index %d out of range", options.DocumentIndex)
	}
	var parsed readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsed)
		}
	}
	if err := parsed.compatibility.Validate(); err != nil {
		for i := range parsed.credentials {
			clear(parsed.credentials[i].Password)
		}
		return readerOptions{}, 0, err
	}
	docIndex := options.DocumentIndex
	if docIndex == 0 && parsed.hasDocumentIndex {
		docIndex = parsed.documentIndex
	}
	if docIndex < 0 {
		for i := range parsed.credentials {
			clear(parsed.credentials[i].Password)
		}
		return readerOptions{}, 0, fmt.Errorf("document index %d out of range", docIndex)
	}
	return parsed, docIndex, nil
}

// openImportSource 自动识别并打开外部输入源为只读Reader，extractSingle为true时对多文档XPS仅提取目标文档
// 入参: ctx 取消上下文, input 外部文档输入, options 外部导入选项, extractSingle 是否仅提取单个目标文档
// 返回: *Reader 只读导入阅读器, error 格式识别、解密、解析或取消错误
func openImportSource(ctx context.Context, input *Input, options ExternalImportOptions, extractSingle bool) (*Reader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("empty document input")
	}
	parsedReaderOpts, docIndex, err := validateExternalImportOptions(options)
	if err != nil {
		return nil, err
	}
	defer func() {
		for i := range parsedReaderOpts.credentials {
			clear(parsedReaderOpts.credentials[i].Password)
		}
	}()
	effectiveCompat := parsedReaderOpts.compatibility
	if options.Compatibility != (CompatibilityOptions{}) {
		effectiveCompat = options.Compatibility
	}
	effectiveRuntime := options.Runtime
	if effectiveRuntime == nil {
		effectiveRuntime = parsedReaderOpts.runtime
	}
	format := strings.ToLower(strings.TrimSpace(options.InputFormat))
	encryptedOOX := false
	if format == "" {
		probeInput := &Input{reader: convertReader{ctx: ctx, input: input}, size: input.Size()}
		var err error
		format, err = detectFormatContext(ctx, probeInput, effectiveCompat)
		if errors.Is(err, ErrOOXPassword) {
			encryptedOOX = true
			err = nil
		}
		if err != nil {
			return nil, err
		}
	}
	if format == "openxps" {
		format = FormatOXPS
	}
	isOOX := format == FormatDOCX || format == FormatXLSX || format == FormatPPTX || encryptedOOX
	switch {
	case format == FormatOFD:
		readerOpts := make([]ReaderOption, 0, len(options.ReaderOptions)+5)
		if options.Credentials != nil {
			readerOpts = append(readerOpts, WithCredentials(*options.Credentials))
		}
		readerOpts = append(readerOpts, options.ReaderOptions...)
		if options.Compatibility != (CompatibilityOptions{}) {
			readerOpts = append(readerOpts, WithCompatibility(options.Compatibility))
		}
		if options.Runtime != nil {
			readerOpts = append(readerOpts, WithRuntime(options.Runtime))
		}
		if options.DocumentIndex > 0 {
			readerOpts = append(readerOpts, WithDocumentIndex(options.DocumentIndex))
		}
		return NewReaderContext(ctx, input, readerOpts...)
	case format == FormatPDF || format == FormatXPS || format == FormatOXPS || isOOX:
		if parsedReaderOpts.versionID != nil {
			return nil, fmt.Errorf("version selection is only supported for OFD input")
		}
		if format == FormatPDF && docIndex != 0 {
			return nil, fmt.Errorf("PDF input does not support document index")
		}
		if isOOX && docIndex != 0 {
			return nil, fmt.Errorf("Office input does not support document index")
		}
		rendererOpts := make([]RendererOption, 0, len(options.RendererOptions)+2)
		if effectiveCompat != (CompatibilityOptions{}) {
			rendererOpts = append(rendererOpts, WithRenderCompatibility(effectiveCompat))
		}
		rendererOpts = append(rendererOpts, options.RendererOptions...)
		if options.Backends != nil {
			rendererOpts = append(rendererOpts, WithRenderBackends(*options.Backends))
		}
		checkRenderer := NewRenderer(&Reader{runtime: effectiveRuntime}, rendererOpts...)
		defer checkRenderer.Close()
		if err := checkRenderer.compatibility.Validate(); err != nil {
			return nil, err
		}
		var password []byte
		var merged Credentials
		hasCred := false
		if options.Credentials != nil {
			merged = *options.Credentials
			if options.Credentials.Password != nil {
				password = options.Credentials.Password
			}
			hasCred = true
		}
		for _, cred := range parsedReaderOpts.credentials {
			if len(merged.Password) == 0 && len(cred.Password) > 0 {
				merged.Password = cred.Password
				password = cred.Password
				hasCred = true
			} else if merged.Password == nil && cred.Password != nil {
				merged.Password = cred.Password
				password = cred.Password
				hasCred = true
			}
			if merged.Decrypter == nil && cred.Decrypter != nil {
				merged.Decrypter = cred.Decrypter
				hasCred = true
			}
			if len(merged.Certificate) == 0 && len(cred.Certificate) > 0 {
				merged.Certificate = cred.Certificate
				hasCred = true
			}
			if merged.UserName == "" && cred.UserName != "" {
				merged.UserName = cred.UserName
				hasCred = true
			}
		}
		var creds *Credentials
		if hasCred {
			cp := merged
			creds = &cp
		}
		importOpts := ImportOptions{
			Runtime:           effectiveRuntime,
			InputFormat:       format,
			DocumentIndex:     docIndex,
			ExtractDocument:   extractSingle || docIndex > 0,
			Password:          password,
			PasswordUTF8:      options.PasswordUTF8,
			Credentials:       creds,
			RendererOptions:   rendererOpts,
			Strict:            options.Strict,
			SkipHiddenSlides:  options.SkipHiddenSlides,
			FallbackRasterDPI: options.FallbackRasterDPI,
			Compression:       options.Compression,
			OOXImport:         cloneOOXImportOptions(options.OOXImport),
			ResolveFile:       options.ResolveFile,
			ResolveReference:  options.ResolveReference,
		}
		pending, err := NewImporter(ctx, input, importOpts)
		if err != nil {
			return nil, err
		}
		defer pending.Close()
		sourceEncrypted := false
		if pdfSession, ok := pending.session.(*pdfImport); ok && pdfSession.importer != nil && pdfSession.importer.reader != nil && pdfSession.importer.reader.Encryption() != nil {
			sourceEncrypted = true
		} else if ooxSession, ok := pending.session.(*ooxImportSession); ok && ooxSession.ooxReader != nil && ooxSession.ooxReader.IsEncrypted() {
			sourceEncrypted = true
		} else if encryptedOOX {
			sourceEncrypted = true
		}
		importEditor, _, err := pending.Finish(ctx)
		if err != nil {
			return nil, err
		}
		reader, err := importEditor.Reader(ctx)
		if err != nil {
			_ = importEditor.Close()
			return nil, err
		}
		if sourceEncrypted {
			reader.encryption = newEncryptionState(EncryptionInfo{Encrypted: true, PolicyRequired: true}, nil, nil)
		}
		closers := make([]io.Closer, 0, 3)
		if parsedReaderOpts.closer != nil {
			closers = append(closers, parsedReaderOpts.closer)
		}
		if reader.closer != nil {
			closers = append(closers, reader.closer)
		}
		closers = append(closers, importEditor)
		reader.closer = &externalImportCloser{closers: closers}
		return reader, nil
	default:
		return nil, fmt.Errorf("unsupported import format: %s", format)
	}
}

// writeImportEscapedXML 按XML 1.0规则将文本直接转义写入共享缓冲，无特殊字节时零拷贝直写
// 入参: buf 目标缓冲, value 原始文本
func writeImportEscapedXML(buf *bytes.Buffer, value string) {
	last := 0
	for i := 0; i < len(value); {
		b := value[i]
		if b < utf8.RuneSelf {
			var esc string
			switch b {
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			default:
				if b < 0x20 {
					esc = "\uFFFD"
				}
			}
			if esc != "" {
				if i > last {
					buf.WriteString(value[last:i])
				}
				buf.WriteString(esc)
				last = i + 1
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if (r == utf8.RuneError && width == 1) || r == 0xFFFE || r == 0xFFFF {
			if i > last {
				buf.WriteString(value[last:i])
			}
			buf.WriteString("\uFFFD")
			last = i + width
		}
		i += width
	}
	if last < len(value) {
		buf.WriteString(value[last:])
	}
}

// writeImportStartTag 将标准ofd起始标签与属性直写至共享缓冲，保留外部命名空间属性语义
// 入参: buf 目标缓冲, name 元素本地名, attrs 属性列表, withRootNS 是否声明xmlns:ofd
// 返回: error 编码错误
func writeImportStartTag(buf *bytes.Buffer, name string, attrs ofdAttrs, withRootNS bool) error {
	hasExternalSpace := false
	for _, attr := range attrs {
		if attr.Name.Space != "" && attr.Name.Space != XMLNamespace && attr.Name.Space != "xml" {
			hasExternalSpace = true
			break
		}
	}
	if hasExternalSpace {
		startAttrs := make([]xml.Attr, 0, len(attrs)+1)
		startAttrs = append(startAttrs, attrs...)
		if withRootNS {
			startAttrs = append(startAttrs, xml.Attr{Name: xml.Name{Local: "xmlns:ofd"}, Value: ofdNamespace2016})
		}
		var tmp bytes.Buffer
		enc := xml.NewEncoder(&tmp)
		if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "ofd:" + name}, Attr: startAttrs}); err != nil {
			return err
		}
		if err := enc.Flush(); err != nil {
			return err
		}
		buf.Write(tmp.Bytes())
		return nil
	}
	buf.WriteString("<ofd:")
	buf.WriteString(name)
	for _, attr := range attrs {
		buf.WriteByte(' ')
		if attr.Name.Space == XMLNamespace || attr.Name.Space == "xml" {
			buf.WriteString("xml:")
		}
		buf.WriteString(attr.Name.Local)
		buf.WriteString(`="`)
		writeImportEscapedXML(buf, attr.Value)
		buf.WriteByte('"')
	}
	if withRootNS {
		buf.WriteString(` xmlns:ofd="`)
		buf.WriteString(ofdNamespace2016)
		buf.WriteByte('"')
	}
	buf.WriteByte('>')
	return nil
}

// writeImportEndTag 将标准ofd结束标签直写至共享缓冲
// 入参: buf 目标缓冲, name 元素本地名
func writeImportEndTag(buf *bytes.Buffer, name string) {
	buf.WriteString("</ofd:")
	buf.WriteString(name)
	buf.WriteByte('>')
}

// writeImportTextTag 将标准ofd文本节点直写至共享缓冲
// 入参: buf 目标缓冲, name 元素本地名, value 文本内容, withRootNS 是否声明xmlns:ofd
func writeImportTextTag(buf *bytes.Buffer, name, value string, withRootNS bool) {
	buf.WriteString("<ofd:")
	buf.WriteString(name)
	if withRootNS {
		buf.WriteString(` xmlns:ofd="`)
		buf.WriteString(ofdNamespace2016)
		buf.WriteByte('"')
	}
	buf.WriteByte('>')
	writeImportEscapedXML(buf, value)
	writeImportEndTag(buf, name)
}

// ImportObjects 迁移选区及引用资源，不改变来源与目标页面结构，提交一次撤销记录
// 保留对象原文与图层继承，同页链接映射到目标页，无法迁移的跨页链接明确报错
// 返回后可关闭来源阅读器，后续修改来源不影响副本
// 入参: source 来源编辑器, sourcePage 来源页, ids 对象标识, page 目标页, options 迁移选项
// 返回: []string 新对象标识, error 错误信息
func (e *Editor) ImportObjects(source *Editor, sourcePage int, ids []string, page int, options ObjectImportOptions) ([]string, error) {
	return e.ImportObjectsContext(context.Background(), source, sourcePage, ids, page, options)
}

// ImportObjectsContext 迁移对象及资源，取消时不提交修改或撤销记录
// 入参: ctx 取消上下文, source 来源编辑器, sourcePage 来源页, ids 对象标识, page 目标页, options 迁移选项
// 返回: []string 新对象标识, error 校验、迁移或取消错误
func (e *Editor) ImportObjectsContext(ctx context.Context, source *Editor, sourcePage int, ids []string, page int, options ObjectImportOptions) ([]string, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if source == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	objects, _, err := e.importSelection(ctx, source, sourcePage, ids, nil, page, options, true)
	return objects, err
}

// ImportSelection 导入独立单页选区包，重映射对象和资源标识，一次撤销恢复全部
// 入参: source 单页选区阅读器, page 目标页, options 位移及导入配置
// 返回: []string 正文标识, []string 注解标识, error 校验或迁移错误
func (e *Editor) ImportSelection(source *Reader, page int, options ObjectImportOptions) ([]string, []string, error) {
	return e.ImportSelectionContext(context.Background(), source, page, options)
}

// ImportSelectionContext 带取消上下文导入独立单页选区包，重映射对象和资源标识，一次撤销恢复全部
// 入参: ctx 取消上下文, source 单页选区阅读器, page 目标页, options 位移及导入配置
// 返回: []string 正文标识, []string 注解标识, error 校验、迁移或取消错误
func (e *Editor) ImportSelectionContext(ctx context.Context, source *Reader, page int, options ObjectImportOptions) ([]string, []string, error) {
	if e == nil {
		return nil, nil, fmt.Errorf("editor is nil")
	}
	if source == nil {
		return nil, nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	doc, err := source.docStructureContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(doc.Pages.Page) != 1 {
		return nil, nil, fmt.Errorf("selection requires exactly one page")
	}
	origin, err := source.EditorContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer origin.Close()
	content, err := origin.page(0)
	if err != nil {
		return nil, nil, err
	}
	var objects, annotations []string
	for _, layer := range content.Content.Layer {
		for _, object := range layer.Objects {
			objects = append(objects, editorObjectID(object))
		}
	}
	notes, err := origin.Annotations(0)
	if err != nil {
		return nil, nil, err
	}
	for _, note := range notes {
		annotations = append(annotations, note.ID)
	}
	return e.importSelection(ctx, origin, 0, objects, annotations, page, options, true)
}

// ImportPages 将来源当前文档中的指定页面插入目标位置，保持输入顺序并作为一次撤销操作
// 页面索引从0开始，at可等于当前页数；复制关联模板、注释、签章外观和实际引用的资源
// 不导入来源元数据和目录，指向未选页面的跳转被移除；签名数据仅保留原始凭据，不代表合并后文档有效
// 目标文档含版本列表时隔离同步当前版本的签名索引与文件清单，不修改历史版本快照
// 返回后可关闭来源Reader，目标原Reader的生命周期要求不变
// 入参: source 来源阅读器, indexes 来源页面索引，不可重复, at 目标插入位置
// 返回: []string 新页面标识, error 错误信息
func (e *Editor) ImportPages(source *Reader, indexes []int, at int) ([]string, error) {
	return e.ImportPagesWithOptions(source, indexes, at, PageImportOptions{})
}

// ImportPagesWithOptions 按选项导入页面，页面与目录作为一次原子操作提交
// Outlines启用时追加指向所选页面的目录及其祖先，保留层级和跳转坐标，不导入无关目录
// 其他行为与ImportPages相同，不迁移来源元数据
// 入参: source 来源阅读器, indexes 来源页面索引, at 目标插入位置, options 导入选项
// 返回: []string 新页面标识, error 错误信息
func (e *Editor) ImportPagesWithOptions(source *Reader, indexes []int, at int, options PageImportOptions) ([]string, error) {
	return e.ImportPagesContext(context.Background(), source, indexes, at, options)
}

// ImportPagesContext 导入页面及关联资源，取消检查覆盖共享资源隔离和版本清单更新
// 取消时不提交页面、目录或撤销记录，其他行为与ImportPagesWithOptions相同
// 入参: ctx 取消上下文, source 来源阅读器, indexes 来源页索引, at 插入位置, options 导入选项
// 返回: []string 新页面标识, error 校验、导入或取消错误
func (e *Editor) ImportPagesContext(ctx context.Context, source *Reader, indexes []int, at int, options PageImportOptions) ([]string, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if source == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	if source.encryption != nil && e.encryption == nil && !options.AllowDecrypted {
		return nil, ErrEncryptionPolicyRequired
	}
	return e.importPages(ctx, source, indexes, at, false, options)
}

// mergeExternalImportOptions 将编辑器自身的兼容选项、运行时策略、渲染后端与字体源合并至外部导入选项
// 入参: options 调用方外部导入选项
// 返回: ExternalImportOptions 合并后的外部导入选项
func (e *Editor) mergeExternalImportOptions(options ExternalImportOptions) ExternalImportOptions {
	merged := options
	var parsed readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsed)
		}
	}
	for i := range parsed.credentials {
		clear(parsed.credentials[i].Password)
	}
	compat := options.Compatibility
	if compat == (CompatibilityOptions{}) {
		compat = parsed.compatibility
	}
	merged.Compatibility = mergeCompatibility(compat, e.compatibility)
	if merged.Runtime == nil && parsed.runtime == nil {
		merged.Runtime = e.runtime
	}
	var editorRenderOpts []RendererOption
	if merged.Backends == nil && e.backendsSet {
		editorRenderOpts = append(editorRenderOpts, WithRenderBackends(e.backends))
	}
	if len(e.fontDirs) > 0 {
		editorRenderOpts = append(editorRenderOpts, WithFontDirs(slices.Clone(e.fontDirs)...))
	}
	if len(e.fontFS) > 0 {
		editorRenderOpts = append(editorRenderOpts, WithFontFS(slices.Clone(e.fontFS)...))
	}
	if len(editorRenderOpts) > 0 {
		merged.RendererOptions = append(editorRenderOpts, merged.RendererOptions...)
	} else {
		merged.RendererOptions = slices.Clone(options.RendererOptions)
	}
	merged.ReaderOptions = slices.Clone(options.ReaderOptions)
	merged.OOXImport = cloneOOXImportOptions(options.OOXImport)
	return merged
}

// ImportPagesFromInput 自动识别外部OFD、PDF、XPS或OpenXPS输入并将指定页面导入当前编辑器
// pages为nil时导入源文档全部页面，空非nil切片不导入，不关闭调用方传入的input
// 入参: ctx 取消上下文, input 外部文档输入, pages 来源零基页索引，nil表示全部页面, at 目标插入位置, options 外部导入选项
// 返回: []string 新页面标识, error 识别、转换、导入或取消错误
func (e *Editor) ImportPagesFromInput(ctx context.Context, input *Input, pages []int, at int, options ExternalImportOptions) ([]string, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at < 0 || at > len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", at)
	}
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("empty document input")
	}
	parsed, _, err := validateExternalImportOptions(options)
	for i := range parsed.credentials {
		clear(parsed.credentials[i].Password)
	}
	if err != nil {
		return nil, err
	}
	if pages != nil && len(pages) == 0 {
		return []string{}, ctx.Err()
	}
	merged := e.mergeExternalImportOptions(options)
	sourceReader, err := openImportSource(ctx, input, merged, true)
	if err != nil {
		return nil, err
	}
	defer sourceReader.Close()
	selected := pages
	if selected == nil {
		count, countErr := sourceReader.PageCount()
		if countErr != nil {
			return nil, countErr
		}
		selected = make([]int, count)
		for i := range count {
			selected[i] = i
		}
	}
	return e.ImportPagesContext(ctx, sourceReader, selected, at, merged.PageOptions)
}

// importSelection 迁移正文与注解，共用资源映射并保持来源绘制顺序
// 入参: ctx 取消上下文, source 来源编辑器, sourcePage 来源页, ids 正文标识, annotations 注解标识, page 目标页, options 导入配置, strictLinks 拒绝跨页链接
// 返回: []string 正文标识, []string 注解标识, error 迁移或提交错误
func (e *Editor) importSelection(ctx context.Context, source *Editor, sourcePage int, ids, annotations []string, page int, options ObjectImportOptions, strictLinks bool) ([]string, []string, error) {
	progress := editorProgress(options.OnProgress).withContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !finite(options.DX) || !finite(options.DY) {
		return nil, nil, fmt.Errorf("import requires finite offsets")
	}
	if source.encryption != nil && e.encryption == nil && !options.AllowDecrypted {
		return nil, nil, ErrEncryptionPolicyRequired
	}
	objects, err := source.Objects(sourcePage, ids)
	if err != nil {
		return nil, nil, err
	}
	target, err := e.page(page)
	if err != nil || len(objects) == 0 && len(annotations) == 0 {
		return nil, nil, err
	}
	if source == e {
		if err := progress.report("commit", 0, 0); err != nil {
			return nil, nil, err
		}
		copied, err := e.CopyObjectsContext(ctx, page, objects, options.DX, options.DY)
		return copied, nil, err
	}
	reader, err := source.readerContext(ctx, progress)
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()
	doc, err := reader.docStructureContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	ref := doc.Pages.Page[sourcePage]
	base, migration, err := e.prepareImport(ctx, reader, doc, map[string]bool{ref.ID: true}, false, progress)
	if err != nil {
		return nil, nil, err
	}
	migration.ids[editorImportKey(ref.ID)], migration.strictLinks = target.ID, strictLinks
	pageName := reader.ResPath(ref.BaseLoc)
	content, err := reader.PageContentByIndex(sourcePage)
	if err != nil {
		return nil, nil, err
	}
	pageScope, err := migration.resolvePageScope(pageName, content.PageRes)
	if err != nil {
		return nil, nil, err
	}
	layers := make([][]byte, len(objects))
	for i, object := range objects {
		if err := progress.report("objects", i, len(objects)); err != nil {
			return nil, nil, err
		}
		var data []byte
		var attrs ofdAttrs
		if origin := object.origin; origin != nil {
			data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
			if err == nil {
				data, err = editorXMLStandalone(data, origin.node)
			}
			for parent := origin.node.parent; parent != nil; parent = parent.parent {
				if parent.name.Local == "Layer" {
					attrs.add("DrawParam", parent.attr("DrawParam"))
					break
				}
			}
		} else {
			data, err = editorObjectXML(object)
		}
		if err != nil {
			return nil, nil, err
		}
		data, err = editorXMLContainer("Layer", attrs, data)
		if err != nil {
			return nil, nil, err
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, nil, err
		}
		layers[i], err = migration.encode(editorImportEntry{name: pageName, data: data, scope: pageScope}, root)
		if err != nil {
			return nil, nil, err
		}
	}
	notes := &AnnotationSelection{editor: e, document: e.documentIdentity()}
	for _, id := range annotations {
		data, err := source.annotationXML(sourcePage, id)
		if err != nil {
			return nil, nil, err
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, nil, err
		}
		data, err = migration.encode(editorImportEntry{name: pageName, data: data, scope: pageScope}, root)
		if err != nil {
			return nil, nil, err
		}
		notes.data = append(notes.data, data)
	}
	if err := migration.encodeResources(); err != nil {
		return nil, nil, err
	}
	for _, resource := range e.resources {
		delete(migration.files, resource.name)
	}
	next, err := migration.merge(base, nil, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var copied, copiedNotes []string
	err = e.Transaction(func(editor *Editor) error {
		if err := progress.report("commit", 0, 0); err != nil {
			return err
		}
		editor.bindImportResources()
		editor.source, editor.maxID = next, migration.maximum
		editor.resetFontCache()
		next.idsReady = true
		imported := make([]GraphicObject, len(layers))
		for i, data := range layers {
			data, err := editorXMLContainer("Content", nil, data)
			if err != nil {
				return err
			}
			var content Content
			if err := xml.Unmarshal(data, &content); err != nil {
				return err
			}
			layer := content.Layer[0]
			root, err := parseEditorXMLContext(ctx, data)
			if err != nil {
				return err
			}
			object := layer.Objects[0]
			if object.Type == "TextObject" {
				object.TextObject.layout = objects[i].TextObject.layout
			}
			object.setCompositeState(objects[i].compositeState())
			if object.Type == "CompositeObject" {
				srcStates := source.collectCompositeStates(*objects[i].CompositeObject)
				object.CompositeObject.states = remapCompositeStates(srcStates, migration.ids)
			}
			imported[i], err = editor.copiedObjectStyle(object, layer.DrawParam)
			if err != nil {
				return err
			}
			imported[i].origin = &editorObjectOrigin{editor: editor, document: editor.documentIdentity(), data: data, node: root.child("Layer").children[0], object: object}
		}
		copied, err = editor.CopyObjectsContext(ctx, page, imported, options.DX, options.DY)
		if err != nil {
			return err
		}
		orderedIDs := make([]string, len(objects))
		for i, object := range objects {
			orderedIDs[i] = editorObjectID(object)
		}
		notes.document = editor.documentIdentity()
		copiedNotes, err = editor.PasteAnnotations(page, notes, options.DX, options.DY)
		if err != nil {
			return err
		}
		return editor.copyRichTextMetadata(ctx, source, sourcePage, orderedIDs, annotations, page, copied, copiedNotes)
	})
	if err != nil {
		return nil, nil, err
	}
	return copied, copiedNotes, err
}

// importPages 迁移页面，同文档复制时复用原资源并保留其他页面的跳转
// 入参: ctx 取消上下文, source 来源阅读器, indexes 来源页索引, at 插入位置, copyPage 是否同文档复制, options 导入选项
// 返回: []string 新页标识, error 错误信息
func (e *Editor) importPages(ctx context.Context, source *Reader, indexes []int, at int, copyPage bool, options PageImportOptions) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at < 0 || at > len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", at)
	}
	doc, err := source.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]bool)
	for _, index := range indexes {
		if index < 0 || index >= len(doc.Pages.Page) {
			return nil, fmt.Errorf("source page index %d out of range", index)
		}
		id := editorImportKey(doc.Pages.Page[index].ID)
		if selected[id] {
			return nil, fmt.Errorf("duplicate source page %q", id)
		}
		selected[id] = true
	}
	if len(indexes) == 0 {
		return nil, nil
	}
	origSource := e.source
	var origResources, boundResources []editorResource
	if origSource == nil {
		origResources = slices.Clone(e.resources)
	}
	progress := editorProgress(options.OnProgress).withContext(ctx)
	base, m, err := e.prepareImport(ctx, source, doc, selected, copyPage, progress)
	if err != nil {
		return nil, err
	}
	refs := make([]Page, len(indexes))
	ids := make([]string, len(indexes))
	for i, index := range indexes {
		if err := progress.report("pages", i, len(indexes)); err != nil {
			return nil, err
		}
		page := doc.Pages.Page[index]
		ids[i] = m.id(page.ID)
		pagePath := source.ResPath(page.BaseLoc)
		name, err := m.copyXML(pagePath, packagePagePath(m.directory, ids[i]), false, nil)
		if err != nil {
			return nil, err
		}
		if scope, ok := m.pageScopesByPath[cleanPackagePath(pagePath)]; ok {
			m.pageScopes[editorImportKey(page.ID)] = scope
		}
		refs[i] = Page{ID: ids[i], BaseLoc: name}
		entry, err := m.documentReference("Pages", "Page", page.ID, ids[i], name)
		if err != nil {
			return nil, err
		}
		m.pageParts = append(m.pageParts, entry...)
	}
	if err := progress.report("pages", len(indexes), len(indexes)); err != nil {
		return nil, err
	}
	annotations, err := m.annotations()
	if err != nil {
		return nil, err
	}
	signatures, err := m.signatures()
	if err != nil {
		return nil, err
	}
	beforeOutlines, outlines := e.outlines, e.outlines
	m.structureXML, err = m.structures()
	if err != nil {
		return nil, err
	}
	if options.Outlines {
		imported, err := m.outlines()
		if err != nil {
			return nil, err
		}
		outlines, err = e.appendImportedOutlines(ctx, imported)
		if err != nil {
			return nil, err
		}
	}
	if !copyPage {
		if err := m.encodeResources(); err != nil {
			return nil, err
		}
	}
	for _, resource := range e.resources {
		delete(m.files, resource.name)
	}
	next, err := m.merge(base, refs, annotations, signatures)
	if err != nil {
		return nil, err
	}
	added := make([]PageContent, len(refs))
	for i, ref := range refs {
		added[i] = PageContent{ID: ref.ID}
	}
	if copyPage {
		preview := *e
		preview.source, preview.pages = next, added
		for i, index := range indexes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			states := make(map[string]editorCompositeState)
			groups := make(map[string]map[string]editorCompositeState)
			for _, layer := range e.pages[index].Content.Layer {
				for _, object := range layer.Objects {
					id := m.ids[editorObjectID(object)]
					state := object.compositeState()
					if object.Type == "TextObject" && object.TextObject.layout != nil {
						state.layout = object.TextObject.layout
					}
					states[id] = state
					if object.Type == "CompositeObject" {
						groups[id] = remapCompositeStates(object.CompositeObject.states, m.ids)
					}
				}
			}
			if err := preview.loadSourcePage(i); err != nil {
				return nil, err
			}
			for j := range added[i].Content.Layer {
				for k := range added[i].Content.Layer[j].Objects {
					object := &added[i].Content.Layer[j].Objects[k]
					id := editorObjectID(*object)
					state := states[id]
					object.setCompositeState(state)
					if object.Type == "TextObject" {
						object.TextObject.layout = state.layout
					}
					if object.Type == "CompositeObject" {
						object.CompositeObject.states = groups[id]
					}
				}
			}
		}
	}
	if err := progress.report("commit", 0, 0); err != nil {
		return nil, err
	}
	baseResourcesLen := len(e.resources)
	e.bindImportResources()
	if origSource == nil {
		boundResources = slices.Clone(e.resources)
	}
	e.source, e.maxID = next, m.maximum
	e.resetFontCache()
	next.idsReady = true
	e.outlines = outlines
	fontsChanged := len(m.pageScopesByPath) != 0 || len(m.templateParts) != 0
	if !fontsChanged {
		for _, group := range m.usedGroups {
			if group == "Fonts" {
				fontsChanged = true
				break
			}
		}
	}
	if !fontsChanged && copyPage {
		for _, index := range indexes {
			if !e.pageNoLocalRes(index) {
				fontsChanged = true
				break
			}
		}
	}
	e.cowFreezeFrom(at)
	e.pages = slices.Insert(e.pages, at, added...)
	e.cowSyncFrom(at)
	if change := e.recordChangeScope(EditorChanges{All: true, FontsChanged: fontsChanged, FontsOverwritten: fontsChanged}); change != nil {
		var afterTail editorTailResources
		var origTail editorTailResources
		change.undo = func(e *Editor) {
			afterTail = e.captureTailResources(baseResourcesLen, afterTail)
			for i := range added {
				added[i] = copyEditorPage(e.pages[at+i])
			}
			e.cowFreezeFrom(at)
			e.pages = slices.Delete(e.pages, at, at+len(added))
			e.cowSyncFrom(at)
			e.source = origSource
			e.resetFontCache()
			e.alignSourceRuntime()
			if origSource == nil {
				e.resources = restoreBaseResources(e.resources, origResources)
			}
			e.filterTailResourcesAcrossSnapshots(baseResourcesLen, afterTail.promotedIDs)
			e.restoreTailResources(origTail)
			e.outlines = beforeOutlines
		}
		change.redo = func(e *Editor) {
			origTail = e.captureTailResources(baseResourcesLen, origTail)
			pages := make([]PageContent, len(added))
			for i := range added {
				pages[i] = copyEditorPage(added[i])
			}
			e.cowFreezeFrom(at)
			e.pages = slices.Insert(e.pages, at, pages...)
			e.cowSyncFrom(at)
			e.source = next
			e.resetFontCache()
			e.alignSourceRuntime()
			if origSource == nil {
				e.resources = restoreBaseResources(e.resources, boundResources)
			}
			e.filterTailResourcesAcrossSnapshots(baseResourcesLen, origTail.promotedIDs)
			e.restoreTailResources(afterTail)
			e.outlines = outlines
		}
	}
	return ids, nil
}

// bindImportResources 将新建文档资源路径绑定到包根，保持迁移前后的解析一致
func (e *Editor) bindImportResources() {
	if e.source != nil {
		return
	}
	for i := range e.resources {
		resource := &e.resources[i]
		if resource.font != nil {
			resource.font = cloneEditorData(resource.font)
			if resource.name != "" {
				resource.font.FontFile = "/" + resource.name
			}
		}
		if resource.image != nil {
			resource.image = cloneEditorData(resource.image)
			if resource.name != "" {
				resource.image.MediaFile = "/" + resource.name
			}
		}
	}
}

// prepareImport 建立页面和对象迁移共用的资源图，不修改目标编辑器
// 入参: ctx 取消上下文, source 来源, doc 来源文档, selected 页面映射范围, copyPage 是否同文档, progress 进度
// 返回: *editorSource 目标基础, *editorPageImport 资源图, error 错误信息
func (e *Editor) prepareImport(ctx context.Context, source *Reader, doc *Document, selected map[string]bool, copyPage bool, progress editorProgress) (*editorSource, *editorPageImport, error) {
	maximum, err := e.sourceMaxID(progress)
	if err != nil {
		return nil, nil, err
	}
	base := e.source
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	m := &editorPageImport{ctx: ctx, reader: source, doc: doc, directory: e.packageDirectory(), target: base.reader, maximum: maximum, copyPage: copyPage, progress: progress,
		xmlPaths: make(map[string]string), dataPaths: make(map[string]string), evidence: make(map[string]string), ids: make(map[string]string), resIDs: make(map[string]string), pages: make(map[string]bool, len(selected)),
		files: make(map[string][]byte), resByFile: make(map[string]map[string]editorImportEntry), docRes: make(map[string]bool), pageScopes: make(map[string][]string), pageScopesByPath: make(map[string][]string),
		used: make(map[string][]byte), usedGroups: make(map[string]string),
		templates: make(map[string]TemplatePage), templateParts: make(map[string][]byte), attachments: make(map[string][]byte), removedAttachments: base.removedAttachments, bookmarks: make(map[string]Dest, len(doc.Bookmarks.Bookmark))}
	for _, bookmark := range doc.Bookmarks.Bookmark {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		m.bookmarks[bookmark.Name] = bookmark.Dest
	}
	for id, value := range selected {
		m.pages[editorImportKey(id)] = value
	}
	for _, resource := range e.resources {
		m.files[resource.name] = nil
	}
	m.documentXML, err = m.readFile(source.documentRoot)
	if err != nil {
		return nil, nil, err
	}
	m.documentRoot, err = parseEditorXMLContext(ctx, m.documentXML)
	if err != nil {
		return nil, nil, err
	}
	if copyPage {
		for _, page := range doc.Pages.Page {
			if !m.pages[editorImportKey(page.ID)] {
				m.ids[editorImportKey(page.ID)] = page.ID
			}
		}
	}
	for _, list := range [][]string{doc.CommonData.DocumentRes, doc.CommonData.PublicRes} {
		for _, res := range slices.Backward(list) {
			loc := source.ResPath(res)
			if err := m.resourceIndex(loc); err != nil {
				return nil, nil, err
			}
			m.docRes[loc] = true
			m.docScope = appendUniquePath(m.docScope, loc)
		}
	}
	for _, template := range doc.CommonData.TemplatePage {
		m.templates[editorImportKey(template.ID)] = template
	}
	if doc.CommonData.DefaultCS != 0 {
		m.defaultCS, err = m.resource(m.docScope, formatUnitID(doc.CommonData.DefaultCS), "ColorSpace")
		if err != nil {
			return nil, nil, err
		}
	} else if !e.sourceRGB() {
		m.defaultCS = m.id("defaultRGB")
		m.used["defaultRGB"] = []byte(`<ofd:ColorSpace ID="` + m.defaultCS + `" Type="RGB" BitsPerComponent="8"/>`)
		m.usedGroups["defaultRGB"] = "ColorSpaces"
	}
	return base, m, nil
}

// appendImportedOutlines 将已迁移目录追加到目标根目录，规范计数且不修改当前编辑器
// 入参: ctx 取消上下文, imported 已迁移目录片段
// 返回: []byte 合并后的目录, error 错误信息
func (e *Editor) appendImportedOutlines(ctx context.Context, imported []byte) ([]byte, error) {
	if len(imported) == 0 {
		return e.outlines, nil
	}
	added, err := parseEditorXMLContext(ctx, imported)
	if err != nil {
		return nil, err
	}
	data, err := e.outlineXML()
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	var content []byte
	if root.open != root.end {
		content = bytes.Clone(data[root.open:root.close])
	}
	for _, child := range editorOutlineChildren(added) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := editorXMLStandalone(imported[child.start:child.end], child)
		if err != nil {
			return nil, err
		}
		value, err = editorXMLGenerated(value, root.name.Space)
		if err != nil {
			return nil, err
		}
		content = append(content, value...)
	}
	preview := *e
	preview.historyLimit = 0
	if err := preview.setOutlineXML(editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, root, content)})); err != nil {
		return nil, err
	}
	return preview.outlines, nil
}

// importBase 为新建文档提供空的保真包基底，不重复保存已创建的页面和资源
// 返回: *editorSource 包基底, error 错误信息
func (e *Editor) importBase() (*editorSource, error) {
	return e.importBaseContext(context.Background())
}

// importBaseContext 生成新建文档的独立包基底，初始化期间响应取消
// 入参: ctx 取消上下文
// 返回: *editorSource 包基底, error 编码、解析或取消错误
func (e *Editor) importBaseContext(ctx context.Context) (*editorSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seed := NewEditor()
	seed.Info = e.Info
	seed.pages = []PageContent{{Area: PageArea{PhysicalBox: "0 0 210 297"}}}
	files := make(map[string][]byte)
	if err := seed.writeParts(ctx, func(name string, data []byte, _ bool) error {
		if name == "OFD.xml" || name == "Doc_0/Document.xml" {
			files[name] = data
		}
		return nil
	}, editorProgress(nil).withContext(ctx)); err != nil {
		return nil, err
	}
	data := files["Doc_0/Document.xml"]
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	files["Doc_0/Document.xml"] = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, root.child("Pages"), nil)})
	reader := &Reader{files: files}
	if err := reader.initRootContext(ctx); err != nil {
		return nil, err
	}
	editor, err := reader.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	editor.source.idsReady = true
	editor.source.fromNew = true
	return editor.source, nil
}

// Close 按逆序释放跨格式导入持有的全部临时关闭资源并汇总错误
// 返回: error 关闭错误
func (c *externalImportCloser) Close() error {
	var err error
	for i := len(c.closers) - 1; i >= 0; i-- {
		if c.closers[i] != nil {
			err = errors.Join(err, c.closers[i].Close())
		}
	}
	c.closers = nil
	return err
}

// encodeResources 编码本次迁移实际引用的资源，不包含未使用的资源定义
// 返回: error 编码错误
func (m *editorPageImport) encodeResources() error {
	var content []byte
	ids := slices.Sorted(maps.Keys(m.used))
	for _, group := range []string{"ColorSpaces", "DrawParams", "Fonts", "MultiMedias", "CompositeGraphicUnits"} {
		var entries []byte
		for _, id := range ids {
			if err := m.ctx.Err(); err != nil {
				return err
			}
			if m.usedGroups[id] == group {
				entries = append(entries, m.used[id]...)
			}
		}
		if len(entries) == 0 {
			continue
		}
		encoded, err := editorXMLContainer(group, nil, entries)
		if err != nil {
			return err
		}
		content = append(content, encoded...)
	}
	if len(content) == 0 {
		return nil
	}
	var err error
	m.resourceXML, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, content)
	return err
}

// readFile 分块读取导入条目，允许资源解压过程中取消，不共享来源内存
// 入参: name 包内路径
// 返回: []byte 条目内容, error 错误信息
func (m *editorPageImport) readFile(name string) ([]byte, error) {
	input, err := m.reader.openFile(name)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	return io.ReadAll(&editorProgressReader{Reader: input, progress: m.progress, stage: "resources"})
}

// outlines 筛选指向导入页面的目录树并复用标准动作迁移
// 返回: []byte 目录片段, error 错误信息
func (m *editorPageImport) outlines() ([]byte, error) {
	name := m.reader.documentRoot
	data, err := m.readFile(name)
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, err
	}
	root = root.child("Outlines")
	if root == nil {
		return nil, nil
	}
	var patches []editorXMLPatch
	var keep func(*editorXML) (bool, error)
	keep = func(node *editorXML) (bool, error) {
		if err := m.ctx.Err(); err != nil {
			return false, err
		}
		start, selected := len(patches), false
		if actions := node.child("Actions"); actions != nil {
			var value struct {
				Action []Action `xml:"Action"`
			}
			if err := xml.Unmarshal(data[actions.start:actions.end], &value); err != nil {
				return false, err
			}
			for _, action := range value.Action {
				if action.Goto != nil {
					if dest := gotoDest(action.Goto, m.bookmarks); dest != nil && m.pages[editorImportKey(dest.PageID)] {
						selected = true
					}
				}
			}
		}
		for _, child := range editorOutlineChildren(node) {
			retained, err := keep(child)
			if err != nil {
				return false, err
			}
			selected = selected || retained
		}
		if !selected {
			patches = append(patches[:start], editorXMLPatch{node.start, node.end, nil})
		}
		return selected, nil
	}
	for _, node := range editorOutlineChildren(root) {
		if _, err := keep(node); err != nil {
			return nil, err
		}
	}
	data = editorPatchXML(data, patches)
	root, err = parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, err
	}
	root = root.child("Outlines")
	if len(editorOutlineChildren(root)) == 0 {
		return nil, nil
	}
	var validate func(*editorXML) error
	validate = func(node *editorXML) error {
		if err := m.ctx.Err(); err != nil {
			return err
		}
		for _, attr := range node.attrs {
			if attr.Name.Space == "" || attr.Name.Space == "xmlns" {
				continue
			}
			if attr.Name.Space == XMLSchemaInstanceNamespace && (attr.Name.Local == "schemaLocation" || attr.Name.Local == "noNamespaceSchemaLocation") {
				continue
			}
			return fmt.Errorf("cannot remap outline extension attribute %q", attr.Name.Local)
		}
		for _, child := range node.children {
			if err := validate(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := validate(root); err != nil {
		return nil, err
	}
	return m.encode(editorImportEntry{name: name, data: data}, root)
}

// id 为数值相等的来源标识分配同一新标识，保留原写法供编辑状态迁移
// 入参: value 来源标识
// 返回: string 新标识
func (m *editorPageImport) id(value string) string {
	key := editorImportKey(value)
	if id := m.ids[key]; id != "" {
		m.ids[value] = id
		return id
	}
	m.maximum++
	id := formatUnitID(m.maximum)
	m.ids[key], m.ids[value] = id, id
	return id
}

// resourceIndex 每个索引只登记一次，拒绝同一文件内的重复资源标识，按引用延迟复制资源内容
// 入参: name 资源索引路径
// 返回: error 错误信息
func (m *editorPageImport) resourceIndex(name string) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	name = cleanPackagePath(name)
	if m.resourceFiles[name] {
		return nil
	}
	data, err := m.readFile(name)
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return err
	}
	if root.name.Local != "Res" {
		return fmt.Errorf("invalid resource index %q", name)
	}
	entries := make(map[string]editorImportEntry)
	for _, group := range root.children {
		for _, node := range group.children {
			if err := m.ctx.Err(); err != nil {
				return err
			}
			id := editorImportKey(node.attr("ID"))
			if id == "" {
				return fmt.Errorf("missing resource ID in %s", name)
			}
			if _, exists := entries[id]; exists {
				return fmt.Errorf("duplicate resource ID %q in %s", id, name)
			}
			entries[id] = editorImportEntry{name: name, base: root.attr("BaseLoc"), group: group.name.Local, data: data, node: node}
		}
	}
	m.resByFile[name] = entries
	if m.resourceFiles == nil {
		m.resourceFiles = make(map[string]bool)
	}
	m.resourceFiles[name] = true
	return nil
}

// lookupResource 按可见资源作用域链查找资源声明
// 入参: scope 资源文件优先级列表, value 来源资源标识
// 返回: editorImportEntry 资源条目, bool 是否找到
func (m *editorPageImport) lookupResource(scope []string, value string) (editorImportEntry, bool) {
	if len(scope) == 0 {
		scope = m.docScope
	}
	key := editorImportKey(value)
	for _, resFile := range scope {
		if entry, ok := m.resByFile[resFile][key]; ok {
			return entry, true
		}
	}
	return editorImportEntry{}, false
}

// resourceTargetID 按资源所属文件与标识分配独立目标标识
// 入参: entry 来源资源条目, key 规范化标识
// 返回: string 目标资源标识
func (m *editorPageImport) resourceTargetID(entry editorImportEntry, key string) string {
	if m.copyPage {
		return entry.node.attr("ID")
	}
	resKey := entry.name + "\x00" + key
	if id := m.resIDs[resKey]; id != "" {
		return id
	}
	m.maximum++
	id := formatUnitID(m.maximum)
	m.resIDs[resKey] = id
	return id
}

// resolvePageScope 按页面自身局部资源声明登记索引并拼装完整页面作用域链
// 入参: pageName 页面路径, pageRes 页面PageRes声明列表
// 返回: []string 按优先级排列的资源文件列表, error 读取或解析错误
func (m *editorPageImport) resolvePageScope(pageName string, pageRes []string) ([]string, error) {
	var local []string
	for _, value := range pageRes {
		loc, err := m.resolve(pageName, "", strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		if err := m.resourceIndex(loc); err != nil {
			return nil, err
		}
		local = append(local, cleanPackagePath(loc))
	}
	var scope []string
	for _, res := range slices.Backward(local) {
		scope = appendUniquePath(scope, res)
	}
	for _, dRes := range m.docScope {
		scope = appendUniquePath(scope, dRes)
	}
	return scope, nil
}

// resource 按当前作用域与引用用途校验资源类型并迁移，避免生成悬空或类型不符的引用
// 入参: scope 当前可见资源作用域, value 来源资源标识, kind 资源类型或多媒体用途，空值仅检查资源是否存在
// 返回: string 新标识, error 资源缺失、类型或迁移错误
func (m *editorPageImport) resource(scope []string, value, kind string) (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	entry, exists := m.lookupResource(scope, value)
	if !exists {
		return "", fmt.Errorf("resource %q not found", value)
	}
	if kind != "" {
		expected, media := kind, ""
		if kind == "Image" || kind == "Audio" || kind == "Video" {
			kind, media = "MultiMedia", kind
		}
		if entry.group != kind+"s" || entry.node == nil || !entry.node.matchesOFD(kind) || media != "" && entry.node.attr("Type") != media {
			return "", fmt.Errorf("invalid resource type for %q: expected %s", value, expected)
		}
	}
	if m.copyPage {
		return entry.node.attr("ID"), nil
	}
	key := editorImportKey(value)
	resKey := entry.name + "\x00" + key
	targetID := m.resourceTargetID(entry, key)
	if data, seen := m.used[resKey]; seen && data == nil {
		return "", fmt.Errorf("cyclic resource reference %q", value)
	} else if !seen {
		m.used[resKey] = nil
		m.usedGroups[resKey] = entry.group
		resEntry := entry
		resEntry.ids = map[string]string{key: targetID}
		if m.docRes[entry.name] {
			resEntry.scope = m.docScope
		} else if len(scope) > 0 {
			resEntry.scope = scope
		} else {
			resEntry.scope = append([]string{entry.name}, m.docScope...)
		}
		data, err := m.encode(resEntry, entry.node)
		if err != nil {
			return "", err
		}
		m.used[resKey] = data
	}
	return targetID, nil
}

// reference 复制被引用的模板并映射页面或对象标识
// 入参: value 来源标识
// 返回: string 新标识, error 错误信息
func (m *editorPageImport) reference(value string) (string, error) {
	key := editorImportKey(value)
	if m.copyPage {
		if template, ok := m.templates[key]; ok {
			return template.ID, nil
		}
		return m.id(value), nil
	}
	if template, ok := m.templates[key]; ok {
		if _, seen := m.templateParts[key]; !seen {
			m.templateParts[key] = nil
			name, err := m.copyXML(m.reader.ResPath(template.BaseLoc), path.Join(m.directory, "Templates", "Template_"+m.id(value), "Content.xml"), true, nil)
			if err != nil {
				return "", err
			}
			data, err := m.documentReference("CommonData", "TemplatePage", value, m.id(value), name)
			if err != nil {
				return "", err
			}
			m.templateParts[key] = bytes.TrimPrefix(data, []byte(xml.Header))
		}
	}
	return m.id(value), nil
}

// documentReference 迁移页面或模板引用，只替换标识与路径并保留未知属性
// 入参: group 父节点名称, kind 引用节点名称, source 原标识, id 新标识, loc 新路径
// 返回: []byte 引用XML, error 错误信息
func (m *editorPageImport) documentReference(group, kind, source, id, loc string) ([]byte, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	nodes := m.docRefs[kind]
	if nodes == nil {
		nodes = make(map[string]*editorXML)
		if parent := m.documentRoot.child(group); parent != nil {
			for _, node := range parent.children {
				if err := m.ctx.Err(); err != nil {
					return nil, err
				}
				if !node.matchesOFD(kind) {
					continue
				}
				key := editorImportKey(node.attr("ID"))
				if nodes[key] != nil {
					return nil, fmt.Errorf("duplicate %s reference %q", kind, key)
				}
				nodes[key] = node
			}
		}
		if m.docRefs == nil {
			m.docRefs = make(map[string]map[string]*editorXML)
		}
		m.docRefs[kind] = nodes
	}
	node := nodes[editorImportKey(source)]
	if node == nil {
		return nil, fmt.Errorf("missing %s reference %q", kind, source)
	}
	data, err := editorXMLStandalone(m.documentXML[node.start:node.end], node)
	if err != nil {
		return nil, err
	}
	for _, attr := range [][2]string{{"ID", id}, {"BaseLoc", loc}} {
		root, err := parseEditorXMLContext(m.ctx, data)
		if err != nil {
			return nil, err
		}
		patch, err := editorXMLAttributePatch(data, root, attr[0], attr[1])
		if err != nil {
			return nil, err
		}
		data = editorPatchXML(data, []editorXMLPatch{patch})
	}
	return data, nil
}

// resolve 按所在XML和资源基准目录解析包内路径
// 入参: name 所在XML, base 资源目录, value 路径值
// 返回: string 包内路径, error 错误信息
func (m *editorPageImport) resolve(name, base, value string) (string, error) {
	candidate := m.reader.resolvePackagePath(resolveResourcePath(name, base, value))
	if m.reader.hasPackageFile(candidate) {
		return candidate, nil
	}
	return "", fmt.Errorf("import reference %q in %s not found", value, name)
}

// copyData 复制原始数据，资源内容、签名凭据与重写XML使用独立路径映射
// 入参: name 来源路径, relative 文档内候选路径, evidence 是否原始签名凭据
// 返回: string 新路径, error 错误信息
func (m *editorPageImport) copyData(name, relative string, evidence bool) (string, error) {
	paths := m.dataPaths
	if evidence {
		paths = m.evidence
		relative = path.Join("Signs", "Signed", path.Base(name))
	}
	key := cleanPackagePath(name)
	if target := paths[key]; target != "" {
		return "/" + target, nil
	}
	if m.copyPage && !evidence {
		return "/" + cleanPackagePath(name), nil
	}
	target := packageAvailableName(m.target, m.files, path.Join(m.directory, relative))
	data, err := m.readFile(name)
	if err != nil {
		return "", err
	}
	paths[key], m.files[target] = target, data
	return "/" + target, nil
}

// copyXML 复制页面或标准关联XML并重映射引用
// 入参: name 来源路径, candidate 目标候选路径, template 是否按模板页复制, parentScope 外部继承的资源作用域
// 返回: string 新路径, error 错误信息
func (m *editorPageImport) copyXML(name, candidate string, template bool, parentScope []string) (string, error) {
	paths := m.xmlPaths
	if template {
		if m.templatePaths == nil {
			m.templatePaths = make(map[string]string)
		}
		paths = m.templatePaths
	}
	key := cleanPackagePath(name)
	if target := paths[key]; target != "" {
		return "/" + target, nil
	}
	target := packageAvailableName(m.target, m.files, candidate)
	data, err := m.readFile(name)
	if err != nil {
		return "", err
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return "", err
	}
	paths[key], m.files[target] = target, nil
	scope := parentScope
	if root.name.Local == "Page" {
		scope, err = m.resolvePageScope(name, collectXMLPageRes(data, root))
		if err != nil {
			return "", err
		}
		if !template {
			m.pageScopesByPath[key] = scope
		}
	}
	entry := editorImportEntry{name: name, data: data, template: template, scope: scope}
	if template && slices.ContainsFunc(m.doc.Pages.Page, func(page Page) bool {
		return cleanPackagePath(m.reader.ResPath(page.BaseLoc)) == key
	}) {
		entry.ids = make(map[string]string)
		m.templateObjectIDs(root, entry.ids)
	}
	encoded, err := m.encode(entry, root)
	if err != nil {
		return "", err
	}
	m.files[target] = append([]byte(xml.Header), encoded...)
	return "/" + target, nil
}

// templateObjectIDs 为兼作普通页的模板内容分配独立对象标识
// 入参: node 当前节点, ids 模板副本的标识映射
func (m *editorPageImport) templateObjectIDs(node *editorXML, ids map[string]string) {
	if value := node.attr("ID"); value != "" {
		key := editorImportKey(value)
		if ids[key] == "" {
			m.maximum++
			ids[key] = formatUnitID(m.maximum)
		}
	}
	for _, child := range node.children {
		m.templateObjectIDs(child, ids)
	}
}

// encode 编码标准OFD节点，重映射引用并将旧式裁剪换算到标准坐标
// 入参: entry 来源条目, node 当前节点
// 返回: []byte 独立XML片段, error 错误信息
func (m *editorPageImport) encode(entry editorImportEntry, node *editorXML) ([]byte, error) {
	var buf bytes.Buffer
	if est := node.end - node.start; est > 0 {
		buf.Grow(est + 64)
	}
	if err := m.encodeTo(&buf, entry, node); err != nil {
		return nil, err
	}
	if buf.Len() == 0 {
		return nil, nil
	}
	return buf.Bytes(), nil
}

// encodeTo 将标准OFD节点流式编码至共享缓冲，消除逐节点新建xml.Encoder与中间字节拷贝
// 入参: buf 共享输出缓冲, entry 来源条目, node 当前节点
// 返回: error 错误信息
func (m *editorPageImport) encodeTo(buf *bytes.Buffer, entry editorImportEntry, node *editorXML) error {
	return m.encodeNode(buf, entry, node, true)
}

// encodeNode 递归流式编码OFD节点，仅在独立根节点声明xmlns:ofd命名空间
// 入参: buf 共享输出缓冲, entry 来源条目, node 当前节点, root 是否为独立片段根
// 返回: error 错误信息
func (m *editorPageImport) encodeNode(buf *bytes.Buffer, entry editorImportEntry, node *editorXML, root bool) error {
	if m.ctx != nil {
		if err := m.ctx.Err(); err != nil {
			return err
		}
	}
	if classifyOFDNamespace(node.name.Space) == ofdXMLUnknown {
		return fmt.Errorf("cannot remap extension namespace %q", node.name.Space)
	}
	name := node.name.Local
	if name == "PageRes" {
		if m.copyPage {
			loc, err := m.resolve(entry.name, "", strings.TrimSpace(editorImportText(entry.data, node)))
			if err != nil {
				return err
			}
			writeImportTextTag(buf, "PageRes", "/"+loc, root)
		}
		return nil
	}
	if name == "StampAnnot" && !m.pages[editorImportKey(node.attr("PageRef"))] {
		return nil
	}
	if name == "Action" {
		if gotoNode := node.child("Goto"); gotoNode != nil {
			var action Goto
			if err := xml.Unmarshal(entry.data[gotoNode.start:gotoNode.end], &action); err != nil {
				return err
			}
			dest := gotoDest(&action, m.bookmarks)
			if dest == nil || (!m.copyPage && !m.pages[editorImportKey(dest.PageID)]) {
				if !m.copyPage && m.strictLinks {
					return fmt.Errorf("object link targets a page outside the imported selection")
				}
				return nil
			}
		}
	}
	var attrsBuf [8]xml.Attr
	attrs := ofdAttrs(attrsBuf[:0])
	for _, attr := range node.attrs {
		if attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" {
			continue
		}
		if attr.Name.Space != "" {
			attrs = append(attrs, attr)
			continue
		}
		key, value := attr.Name.Local, attr.Value
		if name == "Clips" && key == "TransFlag" {
			continue
		}
		var err error
		switch key {
		case "ID":
			if id := entry.ids[editorImportKey(value)]; id != "" && (entry.node == nil || node == entry.node) {
				value = id
			} else if name == "Attachment" {
				value, err = m.attachmentID(value)
			} else if name == "Signature" || name == "StampAnnot" {
				value, err = m.signatureID(entry.name, name, value)
			} else {
				value = m.id(value)
			}
		case "PageID":
			if !m.copyPage || m.pages[editorImportKey(value)] {
				value, err = m.reference(value)
			} else if id := m.ids[editorImportKey(value)]; id != "" {
				value = id
			}
		case "Font", "DrawParam", "ColorSpace":
			value, err = m.resource(entry.scope, value, key)
		case "Relative":
			value, err = m.resource(entry.scope, value, "DrawParam")
		case "Substitution", "ImageMask", "Thumbnail":
			value, err = m.resource(entry.scope, value, "Image")
		case "ResourceID":
			kind := ""
			switch name {
			case "CompositeObject":
				kind = "CompositeGraphicUnit"
			case "ImageObject":
				kind = "Image"
			case "Sound":
				kind = "Audio"
			case "Movie":
				kind = "Video"
			}
			value, err = m.resource(entry.scope, value, kind)
		case "TemplateID":
			if _, exists := m.templates[editorImportKey(value)]; !exists {
				return fmt.Errorf("template %q not found", value)
			}
			value, err = m.reference(value)
		case "PageRef", "RefId":
			value, err = m.reference(value)
		case "BaseLoc", "FileRef":
			loc, resolveErr := m.resolve(entry.name, entry.base, value)
			if resolveErr != nil {
				return resolveErr
			}
			if key == "FileRef" {
				value, err = m.copyData(loc, "", true)
			} else {
				directory := "Res"
				if name == "Signature" {
					id, idErr := m.signatureID(entry.name, name, node.attr("ID"))
					if idErr != nil {
						return idErr
					}
					directory = path.Join("Signs", "Sign_"+id)
				}
				value, err = m.copyXML(loc, path.Join(m.directory, directory, path.Base(loc)), false, entry.scope)
			}
		case "AttachID":
			value, err = m.attachment(value)
		case "Profile":
			if name == "ColorSpace" {
				loc, resolveErr := m.resolve(entry.name, entry.base, strings.TrimSpace(value))
				if resolveErr != nil {
					return resolveErr
				}
				value, err = m.copyData(loc, path.Join("Res/ColorSpaces", path.Base(loc)), false)
			}
		}
		if err != nil {
			return err
		}
		attrs = append(attrs, xml.Attr{Name: xml.Name{Local: key}, Value: value})
	}
	if name == "Area" && node.parent != nil && node.parent.name.Local == "Clip" && node.parent.parent != nil && node.parent.parent.name.Local == "Clips" {
		clips := node.parent.parent
		transformed := classifyOFDNamespace(clips.name.Space) == ofdXMLLegacy
		if clips.hasAttr("TransFlag") {
			var err error
			transformed, err = strconv.ParseBool(clips.attr("TransFlag"))
			if err != nil {
				return err
			}
		}
		if transformed && clips.parent != nil {
			matrix := NewMatrix(clips.parent.attr("CTM")).Multiply(NewMatrix(node.attr("CTM")))
			attrs = slices.DeleteFunc(attrs, func(attr xml.Attr) bool { return attr.Name.Space == "" && attr.Name.Local == "CTM" })
			attrs.add("CTM", matrix.String())
		}
	}
	if m.defaultCS != "" && (name == "FillColor" || name == "StrokeColor" || name == "Color") && node.attr("ColorSpace") == "" {
		attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "ColorSpace"}, Value: m.defaultCS})
	}
	mark := buf.Len()
	if err := writeImportStartTag(buf, name, attrs, root); err != nil {
		return err
	}
	bodyStart := buf.Len()
	pageContent := name == "Page" && node.parent == nil
	if pageContent {
		for _, child := range node.children {
			if child.matchesOFD("PageRes") || !entry.template && child.matchesOFD("Template") {
				if err := m.encodeNode(buf, entry, child, false); err != nil {
					return err
				}
			}
		}
		local := node.child("Area")
		if local == nil {
			var templates []Template
			for _, child := range node.children {
				if !entry.template && child.matchesOFD("Template") {
					templates = append(templates, Template{TemplateID: child.attr("TemplateID")})
				}
			}
			area, err := m.reader.resolvePageArea(PageArea{}, templates)
			if err != nil {
				return err
			}
			buf.WriteString("<ofd:Area>")
			for _, field := range [][2]string{{"PhysicalBox", area.PhysicalBox}, {"ApplicationBox", area.ApplicationBox}, {"ContentBox", area.ContentBox}, {"BleedBox", area.BleedBox}} {
				if field[1] != "" {
					writeImportTextTag(buf, field[0], field[1], false)
				}
			}
			buf.WriteString("</ofd:Area>")
		} else {
			if err := m.encodeNode(buf, entry, local, false); err != nil {
				return err
			}
		}
	}
	for _, child := range node.children {
		if pageContent && (child.matchesOFD("Area") || child.matchesOFD("Template") || child.matchesOFD("PageRes")) {
			continue
		}
		if name == "Goto" && child.name.Local == "Bookmark" {
			if dest, ok := m.bookmarks[child.attr("Name")]; ok {
				encoded, err := xml.Marshal(dest)
				if err != nil {
					return err
				}
				destRoot, err := parseEditorXMLContext(m.ctx, encoded)
				if err != nil {
					return err
				}
				if err := m.encodeNode(buf, editorImportEntry{data: encoded}, destRoot, false); err != nil {
					return err
				}
			}
			continue
		}
		if err := m.encodeNode(buf, entry, child, false); err != nil {
			return err
		}
	}
	if name == "Actions" && buf.Len() == bodyStart {
		buf.Truncate(mark)
		return nil
	}
	if len(node.children) == 0 {
		value := editorImportText(entry.data, node)
		var err error
		switch name {
		case "FontFile", "MediaFile", "Profile", "SignedValue", "BaseLoc":
			loc, resolveErr := m.resolve(entry.name, entry.base, strings.TrimSpace(value))
			if resolveErr != nil {
				return resolveErr
			}
			directory := "Res"
			file := path.Base(loc)
			owner := ""
			if node.parent != nil {
				owner = node.parent.attr("ID")
			}
			ownerID := entry.ids[editorImportKey(owner)]
			if ownerID == "" && owner != "" {
				ownerID = m.id(owner)
			}
			switch name {
			case "FontFile":
				directory = "Res/Fonts"
				if ownerID != "" {
					file = "Font_" + ownerID + strings.ToLower(path.Ext(loc))
				}
			case "MediaFile":
				directory = "Res/Images"
				if node.parent == nil || node.parent.attr("Type") != "Image" {
					directory = "Res/Media"
				} else if ownerID != "" {
					file = "Image_" + ownerID + strings.ToLower(path.Ext(loc))
				}
			case "Profile":
				directory = "Res/ColorSpaces"
			case "SignedValue", "BaseLoc":
				directory = "Signs"
			}
			value, err = m.copyData(loc, path.Join(directory, file), false)
		case "FileLoc":
			loc, resolveErr := m.resolve(entry.name, "", strings.TrimSpace(value))
			if resolveErr != nil {
				return resolveErr
			}
			if node.parent != nil && node.parent.name.Local == "Attachment" {
				value, err = m.copyData(loc, path.Join("Attachments", path.Base(loc)), false)
			} else if node.parent != nil {
				pageID := node.parent.attr("PageID")
				candidate := path.Join(m.directory, "Annotations", "Page_"+m.id(pageID)+".xml")
				value, err = m.copyXML(loc, candidate, false, m.pageScopes[editorImportKey(pageID)])
			} else {
				return fmt.Errorf("missing parent node for FileLoc")
			}
		case "Substitution", "Thumbnail":
			value, err = m.resource(entry.scope, strings.TrimSpace(value), "Image")
		}
		if err != nil {
			return err
		}
		writeImportEscapedXML(buf, value)
	}
	writeImportEndTag(buf, name)
	return nil
}

// annotations 复制所选页面的注释索引
// 返回: []byte 索引条目, error 错误信息
func (m *editorPageImport) annotations() ([]byte, error) {
	if m.doc.Annotations == "" {
		return nil, nil
	}
	name := m.reader.ResPath(m.doc.Annotations)
	data, err := m.readFile(name)
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	entry := editorImportEntry{name: name, data: data}
	for _, node := range root.children {
		if !m.pages[editorImportKey(node.attr("PageID"))] {
			continue
		}
		if err := m.encodeTo(&buf, entry, node); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// attachment 复制页面动作引用的附件，不导入无关附件
// 入参: id 来源附件标识
// 返回: string 新标识, error 错误信息
func (m *editorPageImport) attachment(id string) (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if m.copyPage {
		return id, nil
	}
	if _, exists := m.attachments[id]; exists {
		return m.attachmentID(id)
	}
	if m.attachmentMap == nil {
		name, data := m.reader.documentRoot, m.documentXML
		root := m.documentRoot.child("Attachments")
		if location := strings.TrimSpace(m.doc.Attachments.Path); location != "" {
			name = m.reader.ResPath(location)
			var err error
			data, err = m.readFile(name)
			if err != nil {
				return "", err
			}
			root, err = parseEditorXMLContext(m.ctx, data)
			if err != nil {
				return "", err
			}
		}
		entries := make(map[string]editorImportEntry)
		if root != nil {
			for _, node := range root.children {
				if err := m.ctx.Err(); err != nil {
					return "", err
				}
				if !node.matchesOFD("Attachment") {
					continue
				}
				key := node.attr("ID")
				if _, exists := entries[key]; exists {
					return "", fmt.Errorf("duplicate attachment ID: %s", key)
				}
				entries[key] = editorImportEntry{name: name, data: data, node: node}
			}
		}
		m.attachmentMap = entries
	}
	entry, exists := m.attachmentMap[id]
	if !exists {
		return "", fmt.Errorf("attachment %q not found", id)
	}
	data, err := m.encode(entry, entry.node)
	if err != nil {
		return "", err
	}
	m.attachments[id] = data
	return m.attachmentID(id)
}

// attachmentID 为来源附件分配独立的文本标识，避免与数值型资源标识混淆
// 入参: id 来源附件标识
// 返回: string 目标附件标识, error 附件索引错误
func (m *editorPageImport) attachmentID(id string) (string, error) {
	key := "Attachment:" + id
	if mapped := m.ids[key]; mapped != "" {
		return mapped, nil
	}
	if m.attachmentIDs == nil {
		attachments, err := m.target.Attachments()
		if err != nil {
			return "", err
		}
		used := make(map[string]bool, len(attachments))
		for _, attachment := range attachments {
			if err := m.ctx.Err(); err != nil {
				return "", err
			}
			if used[attachment.ID] {
				return "", fmt.Errorf("duplicate attachment ID: %s", attachment.ID)
			}
			used[attachment.ID] = true
		}
		for removedID := range m.removedAttachments {
			used[removedID] = true
		}
		m.attachmentIDs = used
	}
	mapped, maximum := nextAttachmentID(m.attachmentIDs, m.maximum)
	m.maximum, m.ids[key] = maximum, mapped
	return mapped, nil
}

// signatureID 分配导入签章的文本标识，同名签章注释按来源文件区分
// 入参: source 来源文件, kind 节点类型, id 来源标识
// 返回: string 目标标识, error 签章索引或编号错误
func (m *editorPageImport) signatureID(source, kind, id string) (string, error) {
	key := kind + ":" + id
	if kind == "StampAnnot" {
		key = kind + ":" + source + ":" + id
	}
	if mapped := m.ids[key]; mapped != "" {
		return mapped, nil
	}
	if m.signatureIDs == nil {
		var sequence signatureIDSequence
		doc, err := m.target.docStructureContext(m.ctx)
		if err != nil {
			return "", err
		}
		sigLoc := doc.Signatures
		if sigLoc == "" && m.target.ofd != nil && m.target.documentIndex >= 0 && m.target.documentIndex < len(m.target.ofd.DocBody) {
			if bodySig := m.target.ofd.DocBody[m.target.documentIndex].Signatures; bodySig != "" {
				sigLoc = "/" + resolveResourcePath("OFD.xml", "", bodySig)
			}
		}
		excludeList := ""
		if sigLoc != "" {
			name := m.target.ResPath(sigLoc)
			excludeList = cleanPackagePath(name)
			data, err := m.target.readFileViewContext(m.ctx, name)
			if err != nil {
				return "", err
			}
			var list Signatures
			if err := xml.Unmarshal(data, &list); err != nil {
				return "", err
			}
			sequence.observe(list.MaxSignID)
			for _, ref := range list.List {
				sequence.observe(ref.ID)
				stamps, err := m.signatureStamps(m.target, signatureRefPath(name, ref.BaseLoc))
				if err != nil {
					return "", err
				}
				for _, stamp := range stamps {
					sequence.observe(stamp.ID)
				}
			}
		}
		if err := observeDocumentSignatureIDs(m.ctx, m.target, m.target.documentIndex, excludeList, &sequence); err != nil {
			return "", err
		}
		m.signatureIDs = &sequence
	}
	mapped, err := m.signatureIDs.next()
	if err != nil {
		return "", err
	}
	m.ids[key] = mapped
	return mapped, nil
}

// signatureStamps 流式读取签章位置，跳过本次迁移无需解析的摘要和提供者信息
// 入参: reader 来源或目标阅读器, name 签名文件路径
// 返回: []SignatureStamp 签章位置, error 读取、解析或取消错误
func (m *editorPageImport) signatureStamps(reader *Reader, name string) ([]SignatureStamp, error) {
	input, err := reader.openFile(name)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	var file struct {
		XMLName xml.Name         `xml:"Signature"`
		Stamps  []SignatureStamp `xml:"SignedInfo>StampAnnot"`
	}
	progress := m.progress.withContext(m.ctx)
	decoder := xml.NewDecoder(&editorProgressReader{Reader: input, progress: progress, stage: "resources"})
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	for {
		if err := m.ctx.Err(); err != nil {
			return nil, err
		}
		token, err := decoder.Token()
		if err == io.EOF {
			return file.Stamps, nil
		}
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.StartElement:
			return nil, fmt.Errorf("multiple XML roots in signature %s", name)
		case xml.CharData:
			if len(bytes.TrimSpace(value)) != 0 {
				return nil, fmt.Errorf("unexpected text after signature %s", name)
			}
		}
	}
}

// signatures 复制所选页面的签章及原始验证凭据，过滤其他页面的签章位置
// 返回: []byte 签名索引条目, error 错误信息
func (m *editorPageImport) signatures() ([]byte, error) {
	if m.doc.Signatures == "" {
		return nil, nil
	}
	name := m.reader.ResPath(m.doc.Signatures)
	data, err := m.readFile(name)
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, err
	}
	var allowed map[[2]string]bool
	if m.reader.versionInfo != nil || m.reader.currentVersioned() {
		var list Signatures
		if err := xml.Unmarshal(data, &list); err != nil {
			return nil, err
		}
		currentEntries, _, err := m.reader.filterViewSignatures(m.ctx, name, list)
		if err != nil {
			return nil, err
		}
		if len(currentEntries) == 0 {
			return nil, nil
		}
		allowed = make(map[[2]string]bool, len(currentEntries))
		for _, entry := range currentEntries {
			allowed[[2]string{entry.ID, entry.BaseLoc}] = true
		}
	}
	var sigBuf bytes.Buffer
	sigEntry := editorImportEntry{name: name, data: data}
	for _, node := range root.children {
		if node.name.Local != "Signature" {
			continue
		}
		if allowed != nil && !allowed[[2]string{node.attr("ID"), node.attr("BaseLoc")}] {
			continue
		}
		loc, err := m.resolve(name, "", node.attr("BaseLoc"))
		if err != nil {
			return nil, err
		}
		stamps, err := m.signatureStamps(m.reader, loc)
		if err != nil {
			return nil, err
		}
		matched := false
		for _, stamp := range stamps {
			matched = matched || m.pages[editorImportKey(stamp.PageRef)]
		}
		if !matched {
			continue
		}
		if err := m.encodeTo(&sigBuf, sigEntry, node); err != nil {
			return nil, err
		}
	}
	return sigBuf.Bytes(), nil
}

// merge 合并包索引及资源图，原有页面和元数据保持原文
// 入参: base 目标基底, refs 插入页面, annotations 注释索引, signatures 签名索引
// 返回: *editorSource 新基底, error 错误信息
func (m *editorPageImport) merge(base *editorSource, refs []Page, annotations, signatures []byte) (*editorSource, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	delta := maps.Clone(m.files)
	if delta == nil {
		delta = make(map[string][]byte)
	}
	name := base.reader.resolvePackagePath(base.reader.documentRoot)
	data, ok := delta[name]
	var err error
	if !ok {
		data, err = base.reader.readFileViewContext(m.ctx, name)
		if err != nil {
			return nil, err
		}
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, err
	}
	common := root.child("CommonData")
	if common == nil {
		return nil, fmt.Errorf("document has no CommonData")
	}
	position := common.close
	for _, node := range common.children {
		if node.name.Local == "TemplatePage" || node.name.Local == "DefaultCS" {
			position = node.start
			break
		}
	}
	var content []byte
	if len(m.resourceXML) != 0 {
		name, added, err := mergePackageResources(m.ctx, base.reader, delta, base.document, m.directory, m.resourceXML)
		if err != nil {
			return nil, err
		}
		if added {
			content = common.textXML("DocumentRes", "/"+strings.TrimPrefix(name, "/"))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.templateParts)) {
		entry, err := editorXMLGenerated(m.templateParts[id], common.name.Space)
		if err != nil {
			return nil, err
		}
		content = append(content, entry...)
	}
	if m.maximum > maxUnitID {
		return nil, fmt.Errorf("MaxUnitID %d exceeds uint32 range", m.maximum)
	}
	patches := []editorXMLPatch{{position, position, content}}
	patch := editorXMLPatch{common.open, common.open, common.textXML("MaxUnitID", formatUnitID(m.maximum))}
	if maximum := common.child("MaxUnitID"); maximum != nil {
		patch = editorXMLContent(data, maximum, []byte(formatUnitID(m.maximum)))
	}
	patches = append(patches, patch)
	pages := root.child("Pages")
	if pages == nil {
		return nil, fmt.Errorf("document has no Pages")
	}
	if len(m.pageParts) != 0 {
		entries, err := editorXMLGenerated(m.pageParts, pages.name.Space)
		if err != nil {
			return nil, err
		}
		if pages.open == pages.end {
			patches = append(patches, editorXMLContent(data, pages, entries))
		} else {
			patches = append(patches, editorXMLPatch{pages.close, pages.close, entries})
		}
	}
	data = editorPatchXML(data, patches)
	if len(annotations) != 0 {
		loc, err := mergeImportIndex(m.ctx, base.reader, delta, base.document.Annotations, path.Join(m.directory, "Annotations.xml"), "Annotations", annotations)
		if err != nil {
			return nil, err
		}
		if base.document.Annotations == "" {
			root, err = parseEditorXMLContext(m.ctx, data)
			if err != nil {
				return nil, err
			}
			data, err = editorXMLSetText(data, root, [][2]string{{"Annotations", loc}})
			if err != nil {
				return nil, err
			}
		}
	}
	if len(m.attachments) != 0 {
		var entries []byte
		for _, id := range slices.Sorted(maps.Keys(m.attachments)) {
			entries = append(entries, m.attachments[id]...)
		}
		root, err = parseEditorXMLContext(m.ctx, data)
		if err != nil {
			return nil, err
		}
		node := root.child("Attachments")
		if node != nil && len(node.children) != 0 {
			entries, err = editorXMLGenerated(entries, node.name.Space)
			if err != nil {
				return nil, err
			}
			content := append(bytes.Clone(data[node.open:node.close]), entries...)
			data = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, node, content)})
		} else {
			loc, err := mergeImportIndex(m.ctx, base.reader, delta, base.document.Attachments.Path, path.Join(m.directory, "Attachments.xml"), "Attachments", entries)
			if err != nil {
				return nil, err
			}
			if base.document.Attachments.Path == "" {
				data, err = editorXMLSetText(data, root, [][2]string{{"Attachments", loc}})
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if len(m.structureXML) != 0 {
		root, err = parseEditorXMLContext(m.ctx, data)
		if err != nil {
			return nil, err
		}
		if node := root.child("CustomTags"); node != nil && len(node.children) != 0 {
			entries, err := editorXMLGenerated(m.structureXML, node.name.Space)
			if err != nil {
				return nil, err
			}
			content := append(bytes.Clone(data[node.open:node.close]), entries...)
			data = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, node, content)})
		} else {
			loc, err := mergeImportIndex(m.ctx, base.reader, delta, base.document.CustomTags.Path, path.Join(m.directory, "CustomTags.xml"), "CustomTags", m.structureXML)
			if err != nil {
				return nil, err
			}
			if base.document.CustomTags.Path == "" {
				data, err = editorXMLSetText(data, root, [][2]string{{"CustomTags", loc}})
				if err != nil {
					return nil, err
				}
			}
		}
	}
	delta[name] = data
	importedListPath := ""
	replacedListFrom := ""
	var rawOrigListData []byte
	detachedOFD := false
	var importedSigFiles []string
	if len(signatures) != 0 {
		bodySigPath := ""
		if base.reader.ofd != nil && base.reader.documentIndex >= 0 && base.reader.documentIndex < len(base.reader.ofd.DocBody) {
			if bodySig := base.reader.ofd.DocBody[base.reader.documentIndex].Signatures; bodySig != "" {
				bodySigPath = cleanPackagePath(resolveResourcePath("OFD.xml", "", bodySig))
			}
		}
		targetListPath := ""
		if base.document.Signatures != "" {
			targetListPath = cleanPackagePath(base.reader.ResPath(base.document.Signatures))
		} else if bodySigPath != "" {
			targetListPath = bodySigPath
		}
		isActiveList := targetListPath != "" && targetListPath == bodySigPath
		needUpdateOFD := bodySigPath == ""
		var loc string
		var err error
		if targetListPath != "" {
			shared, shareErr := base.reader.currentSignatureListShared(m.ctx, targetListPath)
			if shareErr != nil {
				return nil, shareErr
			}
			if shared {
				newListPath := packageAvailableName(base.reader, delta, targetListPath)
				origData, ok := delta[targetListPath]
				if !ok {
					var readErr error
					origData, readErr = base.reader.readFileViewContext(m.ctx, targetListPath)
					if readErr != nil {
						return nil, readErr
					}
				}
				rawOrigListData = origData
				filteredOrig, filterErr := base.reader.filterSignatureListXMLForCurrentDocument(m.ctx, targetListPath, origData)
				if filterErr != nil {
					return nil, filterErr
				}
				origData = filteredOrig
				origRoot, parseErr := parseEditorXMLContext(m.ctx, origData)
				if parseErr != nil {
					return nil, parseErr
				}
				entries, genErr := editorXMLGenerated(signatures, origRoot.name.Space)
				if genErr != nil {
					return nil, genErr
				}
				var merged []byte
				if origRoot.open == origRoot.end {
					merged = editorPatchXML(origData, []editorXMLPatch{editorXMLContent(origData, origRoot, entries)})
				} else {
					merged = editorPatchXML(origData, []editorXMLPatch{{origRoot.close, origRoot.close, entries}})
				}
				delta[newListPath] = merged
				loc = "/" + newListPath
				replacedListFrom = targetListPath
				if isActiveList {
					needUpdateOFD = true
					detachedOFD = true
				}
			} else {
				loc, err = mergeImportIndex(m.ctx, base.reader, delta, "/"+targetListPath, path.Join(m.directory, "Signs", "Signatures.xml"), "Signatures", signatures)
			}
		} else {
			loc, err = mergeImportIndex(m.ctx, base.reader, delta, "", path.Join(m.directory, "Signs", "Signatures.xml"), "Signatures", signatures)
		}
		if err != nil {
			return nil, err
		}
		indexName := cleanPackagePath(loc)
		if base.reader.ofd != nil {
			otherProtected, protErr := base.reader.otherDocumentSignatureProtected(m.ctx)
			if protErr != nil {
				return nil, protErr
			}
			if otherProtected[indexName] {
				return nil, fmt.Errorf("%w: protected file %s", ErrSignatureDependency, indexName)
			}
		}
		importedListPath = indexName
		indexData, ok := delta[indexName]
		if !ok {
			indexData, err = base.reader.readFileViewContext(m.ctx, indexName)
			if err != nil {
				return nil, err
			}
		}
		indexRoot, err := parseEditorXMLContext(m.ctx, indexData)
		if err != nil {
			return nil, err
		}
		maximum := "s" + strconv.FormatUint(uint64(*m.signatureIDs), 10)
		value := indexRoot.textXML("MaxSignId", maximum)
		patch := editorXMLPatch{indexRoot.open, indexRoot.open, value}
		if node := indexRoot.child("MaxSignId"); node != nil {
			patch = editorXMLPatch{node.start, node.end, value}
		}
		delta[indexName] = editorPatchXML(indexData, []editorXMLPatch{patch})
		importedSigFiles = collectImportedSignatureFiles(indexName, signatures, delta)
		if needUpdateOFD {
			ofdName := base.reader.resolvePackagePath("OFD.xml")
			if base.reader.ofd != nil {
				protected, _, err := base.reader.signatureRemovalProtected(m.ctx, "", nil, false)
				if err != nil {
					return nil, err
				}
				if protected["OFD.xml"] || protected[ofdName] {
					return nil, fmt.Errorf("%w: protected file %s", ErrOFDEntryProtected, ofdName)
				}
			}
			ofd, ok := delta[ofdName]
			if !ok {
				ofd, err = base.reader.readFileViewContext(m.ctx, ofdName)
				if err != nil {
					return nil, err
				}
			}
			root, err := parseEditorXMLContext(m.ctx, ofd)
			if err != nil {
				return nil, err
			}
			delta[ofdName], err = editorXMLSetText(ofd, root.childAt("DocBody", base.reader.documentIndex), [][2]string{{"Signatures", loc}})
			if err != nil {
				return nil, err
			}
		}
	}
	parts, err := base.reader.versionChanges(m.ctx, delta)
	if err != nil {
		return nil, err
	}
	manifestUpdated := false
	if importedListPath != "" && base.reader.versionInfo != nil {
		var syncErr error
		manifestUpdated, syncErr = syncVersionSignatureManifest(m.ctx, base.reader, parts, replacedListFrom, importedListPath, importedSigFiles)
		if syncErr != nil {
			return nil, syncErr
		}
	}
	if replacedListFrom != "" && len(rawOrigListData) != 0 && base.reader.ofd != nil {
		otherDocShared, shareErr := base.reader.signatureListSharedWithOtherDoc(m.ctx, replacedListFrom)
		if shareErr != nil {
			return nil, shareErr
		}
		if otherDocShared {
			_, deps, depErr := base.reader.signatureRemovalProtected(m.ctx, "", nil, false)
			if depErr != nil {
				return nil, depErr
			}
			if !deps[replacedListFrom] {
				var origList Signatures
				if xml.Unmarshal(rawOrigListData, &origList) == nil {
					keepSameDocKeys, keepErr := base.reader.sameDocRetainedListKeys(m.ctx, replacedListFrom, origList, manifestUpdated, detachedOFD)
					if keepErr != nil {
						return nil, keepErr
					}
					prunedOrig, pruneErr := base.reader.pruneDetachedSharedSignatureList(m.ctx, replacedListFrom, rawOrigListData, base.reader.documentIndex, keepSameDocKeys)
					if pruneErr != nil {
						return nil, pruneErr
					}
					if prunedOrig != nil {
						parts[replacedListFrom] = prunedOrig
					}
				}
			}
		}
	}
	files := maps.Clone(base.reader.files)
	if files == nil {
		files = make(map[string][]byte)
	}
	maps.Copy(files, parts)
	reader := base.reader.deriveView(files, base.reader.documentIndex, base.reader.selectedVersion)
	defer reader.releaseZipScratch()
	if len(reader.deleted) > 0 {
		reader.deleted = maps.Clone(reader.deleted)
		for name := range parts {
			reader.clearPackageFileDeleted(name)
		}
	}
	if err := reader.initRoot(); err != nil {
		return nil, err
	}
	doc, err := reader.docStructureContext(m.ctx)
	if err != nil {
		return nil, err
	}
	if doc.Annotations != "" {
		if err := reader.ensureAnnotationIndexContext(m.ctx); err != nil {
			return nil, err
		}
	}
	next := *base
	next.reader, next.document = reader, doc
	next.pageOverrides, next.loadedPages, next.origins, next.objectPage = maps.Clone(base.pageOverrides), maps.Clone(base.loadedPages), maps.Clone(base.origins), maps.Clone(base.objectPage)
	if next.pageOverrides == nil {
		next.pageOverrides = make(map[string]*editorSourcePage)
	}
	next.customTagCount = 0
	next.customTagCountReady = false
	next.attachmentIDs = nil
	next.pageResLoaded = false
	next.pageResList = nil
	next.richTextTagKnown = false
	next.richTextTagPath = ""
	next.richTextTagIndex = -1
	next.tableTagKnown = false
	next.tableTagPath = ""
	next.tableTagIndex = -1
	for _, ref := range refs {
		next.setPage(ref.ID, &editorSourcePage{ref: ref})
	}
	for _, p := range doc.Pages.Page {
		if page := next.page(p.ID); page != nil {
			if page.ref != p {
				copied := *page
				copied.ref = p
				next.setPage(p.ID, &copied)
				if page.original != nil {
					for id, origin := range next.origins {
						if origin != nil && origin.page == page {
							cloned := *origin
							cloned.page = &copied
							next.origins[id] = &cloned
						}
					}
				}
			}
		} else {
			next.setPage(p.ID, &editorSourcePage{ref: p})
		}
	}
	next.idsReady = true
	return &next, nil
}

// Read 读取数据并在下一块开始前检查取消
// 入参: data 接收缓冲区
// 返回: int 读取字节数, error 错误信息
func (r *editorProgressReader) Read(data []byte) (int, error) {
	if err := r.progress.report(r.stage, r.completed, 0); err != nil {
		return 0, err
	}
	n, err := r.Reader.Read(data[:min(len(data), 1<<20)])
	r.completed += n
	return n, err
}
