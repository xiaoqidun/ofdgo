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
	"crypto"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 签名写入模式常量
const (
	// SignatureAppend 追加签署，要求原活动签名有效且未保护签名列表
	SignatureAppend SignatureWriteMode = iota
	// SignatureReplace 重新签署，替换全部活动签名，保留原签名数据文件
	SignatureReplace
)

// ErrSignatureDependency 表示移除操作会改变保留签名或其他版本使用的入口和保护文件
var ErrSignatureDependency = errors.New("signature dependency conflict")

// ErrOFDEntryProtected 表示OFD.xml入口已被签名保护，修改入口将导致对应签名失效
var ErrOFDEntryProtected = fmt.Errorf("%w: OFD.xml protected", ErrSignatureDependency)

// SignatureWriteMode 签署方式
type SignatureWriteMode uint8

// SignatureWriteOptions 最终包签署选项，不修改Editor或调用方的原件
// Signer用于底层签名，SM2需支持默认用户标识签名，RSA/ECDSA接收预计算摘要
// SM2数字签名使用GB/T35275-2017 Detached SignedData，RSA/ECDSA使用RFC5652 Detached CMS SignedData
// 数字签名内嵌签署证书及中间证书链，验签无需额外提供签署证书
// Seal仅接受已有合法SES v4电子印章，使用SM2/SM3，不声明GM/T0031-2025兼容
// TrustRoots必须显式指定；证书吊销状态和外部业务授权由调用方在签署前检查
// Time为签署方声明的时间，不是可信时间戳，零值取当前时间；Lock保护签名列表，禁止后续追加签署
// ExistingVerifyOptions用于追加签署前和写出后的验证，可提供已有裸签名的验证证书
// ReaderOptions用于打开加密包；Encryption为空时继承阅读器的加密策略
// Compression在计算签名前优化图像，不改写已有签名保护的资源
// PrepareAllDocuments在多文档包且OFD.xml未受保护时，为包内其他尚无Signatures声明的文档预先声明空签名列表
// OnProgress接收签署与加密阶段进度回调，返回非nil错误时中止流程
type SignatureWriteOptions struct {
	Signer                crypto.Signer
	Certificate           []byte
	TrustRoots            [][]byte
	Intermediates         [][]byte
	Seal                  []byte
	Stamps                []SignatureStamp
	Mode                  SignatureWriteMode
	Time                  time.Time
	Provider              SignatureProvider
	Lock                  bool
	PrepareAllDocuments   bool
	ExistingVerifyOptions []SignatureVerifyOption
	ReaderOptions         []ReaderOption
	Encryption            *EncryptionOptions
	Compression           CompressionOptions
	OnProgress            func(stage string, completed, total int) error
	progress              editorProgress
}

// signatureWriteInfo 写出签名信息，省略数字签名中不存在的印章
type signatureWriteInfo struct {
	Provider          SignatureProvider   `xml:"Provider"`
	SignatureMethod   string              `xml:"SignatureMethod"`
	SignatureDateTime string              `xml:"SignatureDateTime"`
	References        SignatureReferences `xml:"References"`
	Stamps            []SignatureStamp    `xml:"StampAnnot,omitempty"`
	Seal              *SignatureSeal      `xml:"Seal,omitempty"`
}

// signatureWriteDocument 写出Signature.xml根节点结构
type signatureWriteDocument struct {
	Info  signatureWriteInfo `xml:"SignedInfo"`
	Value string             `xml:"SignedValue"`
}

// signatureIDSequence 签名及签章注释共用的编号上限，与文档图元编号相互独立
type signatureIDSequence uint64

// SignPackage 签署最终OFD包，失败时返回nil且不修改输入
// 入参: data 最终包字节, options 签署选项
// 返回: []byte 签署后的完整包, error 错误信息
func SignPackage(data []byte, options SignatureWriteOptions) ([]byte, error) {
	return SignPackageContext(context.Background(), data, options)
}

// SignPackageContext 签署独立包并响应取消，不修改输入
// 入参: ctx 取消上下文，nil使用后台上下文, data 包字节, options 签署选项
// 返回: []byte 签署后的完整包, error 签署或取消错误
func SignPackageContext(ctx context.Context, data []byte, options SignatureWriteOptions) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := NewReaderContext(ctx, &Input{reader: bytes.NewReader(data), size: int64(len(data))}, options.ReaderOptions...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var output bytes.Buffer
	if _, err := r.SignToContext(ctx, &output, options); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// prepareDocumentSignatureEntries 为OFD中缺少Signatures声明的DocBody补充空签名列表与声明
// 入参: ctx 取消上下文, r 阅读器, ofdData 原OFD.xml内容, overlay 输出覆盖层, customPaths 指定文档的预设路径，可为nil
// 返回: []byte 更新后的OFD.xml，未改动时为nil, error 读取或编码错误
func prepareDocumentSignatureEntries(ctx context.Context, r *Reader, ofdData []byte, overlay map[string][]byte, customPaths map[int]string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	emptyList, err := signatureWriteXML("Signatures", Signatures{})
	if err != nil {
		return nil, err
	}
	current := ofdData
	changed := false
	for index, body := range r.ofd.DocBody {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if body.Signatures != "" {
			continue
		}
		listPath := ""
		if customPaths != nil {
			listPath = customPaths[index]
		}
		if listPath == "" {
			docDir := signatureDocumentDirectory(ctx, r, index, body)
			listPath = signatureWriteAvailableInView(r, overlay, path.Join(docDir, "Signs", "Signatures.xml"))
			overlay[listPath] = bytes.Clone(emptyList)
		}
		root, err := parseEditorXMLContext(ctx, current)
		if err != nil {
			return nil, err
		}
		node := root.childAt("DocBody", index)
		if node == nil {
			return nil, fmt.Errorf("missing document body")
		}
		current, err = editorXMLSetText(current, node, [][2]string{{"Signatures", "/" + listPath}})
		if err != nil {
			return nil, err
		}
		changed = true
	}
	if !changed {
		return nil, nil
	}
	return current, nil
}

// signatureDocumentDirectory 推导指定DocBody的签名基础目录
// 入参: ctx 取消上下文, r 阅读器, index 文档索引, body 文档体
// 返回: string 文档目录路径
func signatureDocumentDirectory(ctx context.Context, r *Reader, index int, body DocBody) string {
	if body.DocRoot != "" {
		dir := path.Dir(cleanPackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot)))
		if dir != "" && dir != "." && validPackagePath(dir) {
			return dir
		}
	}
	if body.versioned {
		view := &Reader{zip: r.zip, fastZip: r.fastZip, encrypted: r.encryptedSource(), files: r.files, deleted: r.currentDeleted(), documentIndex: index, runtime: r.runtime, compatibility: r.compatibility}
		defer view.releaseZipScratch()
		if view.initRootContext(ctx) == nil {
			if root, err := view.DocumentRootContext(ctx); err == nil {
				dir := path.Dir(cleanPackagePath(root))
				if dir != "" && dir != "." && validPackagePath(dir) {
					return dir
				}
			}
		}
	}
	return "Doc_" + strconv.Itoa(index)
}

// signatureWriteOutput 签署后恢复加密策略，未修改资源走流式直通避免全包解压重压缩
// 入参: ctx 取消上下文, r 阅读器, writer 输出目标, options 签署选项
// 返回: int64 写出字节数, error 签署、输出或取消错误
func signatureWriteOutput(ctx context.Context, r *Reader, writer io.Writer, options SignatureWriteOptions) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return 0, fmt.Errorf("nil signature reader")
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	encryption := options.Encryption
	if encryption == nil && r.encryption != nil {
		encryption = r.encryption.options
		if encryption == nil {
			return 0, ErrEncryptionPolicyRequired
		}
	}
	if encryption != nil {
		if err := validateEncryptionOptions(*encryption); err != nil {
			return 0, err
		}
	}
	if r.ofd == nil {
		if err := r.initRootContext(ctx); err != nil {
			return 0, err
		}
	} else if r.fastZip == nil || r.zip != nil || len(r.files) > 0 || r.encryptedSource() != nil {
		if err := r.indexPackageContext(ctx); err != nil {
			return 0, err
		}
	}
	baseZip := r.zip
	if baseZip == nil && r.fastZip != nil {
		var err error
		baseZip, err = r.fastZip.stdZipReader()
		if err != nil {
			return 0, err
		}
	}
	encSource := r.encryptedSource()
	overlay := make(map[string][]byte, len(r.files)+8)
	for name, data := range r.files {
		overlay[name] = bytes.Clone(data)
	}
	if encryption != nil {
		defer func() {
			for _, data := range overlay {
				clear(data)
			}
		}()
	}
	if err := options.progress.report("sign", 0, 1); err != nil {
		return 0, err
	}
	removed := make(map[string]bool)
	if err := signatureWriteOverlayPackage(ctx, &baseZip, &encSource, overlay, removed, r.runtime, r.compatibility, options, r.DocumentIndex(), r.selectedVersion); err != nil {
		return 0, err
	}
	if err := options.progress.report("sign", 1, 1); err != nil {
		return 0, err
	}
	if encryption != nil {
		encReader := &Reader{zip: baseZip, encrypted: encSource, files: overlay, runtime: r.runtime, compatibility: r.compatibility}
		defer encReader.releaseZipScratch()
		if err := encReader.indexPackageContext(ctx); err != nil {
			return 0, err
		}
		staged := editorSnapshotBuffer{spillLimit: r.runtime.snapshotSpillLimit()}
		defer func() { _ = staged.Close() }()
		if _, err := encryptPackageToWriter(ctx, &staged, encReader, *encryption, options.progress); err != nil {
			return 0, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var count int64
		output := convertWriter{ctx: ctx, writer: writer, count: &count}
		buffered, bw := wrapBufferedOutput(output)
		copyBuf := acquireSM4Buf()
		_, err := io.CopyBuffer(buffered, io.NewSectionReader(&staged, 0, staged.size), *copyBuf)
		releaseSM4Buf(copyBuf)
		if err == nil && bw != nil {
			err = bw.Flush()
		}
		return count, err
	}
	var count int64
	output := convertWriter{ctx: ctx, writer: writer, count: &count}
	err := signatureWriteZIPOverlayTo(ctx, output, baseZip, encSource, overlay, removed, options.Compression, r.entryLimit())
	return count, err
}

// signatureWriteOverlayPackage 基于只读底包与增量覆盖层流式计算摘要、生成签名并完成回验
// 入参: ctx 取消上下文, baseZipPtr 只读底包指针, encSourcePtr 加密只读源指针, overlay 增量覆盖层, removed 已删除条目集合, runtime 共享运行时, compatibility 非标准兼容选项, options 签名写入选项, index 文档索引, selectedVersion 选中版本标识
// 返回: error 签名或回验错误
func signatureWriteOverlayPackage(ctx context.Context, baseZipPtr **zip.Reader, encSourcePtr **encryptedPackageSource, overlay map[string][]byte, removed map[string]bool, runtime *Runtime, compatibility CompatibilityOptions, options SignatureWriteOptions, index int, selectedVersion *string) error {
	baseZip := *baseZipPtr
	encSource := *encSourcePtr
	if err := options.Compression.Validate(); err != nil {
		return err
	}
	if options.Mode != SignatureAppend && options.Mode != SignatureReplace {
		return fmt.Errorf("unsupported signature write mode")
	}
	if len(options.Seal) == 0 && len(options.Stamps) != 0 {
		return fmt.Errorf("digital signature cannot contain stamp annotations")
	}
	r := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: selectedVersion, runtime: runtime, compatibility: compatibility}
	defer func() {
		if r != nil {
			r.releaseZipScratch()
		}
	}()
	if err := r.initRootContext(ctx); err != nil {
		return err
	}
	doc, err := r.docContext(ctx)
	if err != nil {
		return err
	}
	if options.Time.IsZero() {
		options.Time = time.Now()
	}
	options.Time = options.Time.UTC().Truncate(time.Second)
	identity, err := signatureWriteIdentity(options)
	if err != nil {
		return err
	}
	digestCache := make(map[[2]string][]byte, len(r.fileIndex)+len(r.files)+8)
	sigFileCache := make(map[string]*SignatureFile, 8)
	var parsedExisting signatureVerifyOptions
	for _, opt := range options.ExistingVerifyOptions {
		if opt != nil {
			opt(&parsedExisting)
		}
	}
	existingVerifyOptions := append([]SignatureVerifyOption{withSignatureDigestCache(digestCache), withSignatureFileCache(sigFileCache)}, options.ExistingVerifyOptions...)
	existingVerifyOptions = append(existingVerifyOptions, WithSignatureCert(identity.cert.Raw))
	verifyOptions := slices.Clone(existingVerifyOptions)
	if len(options.Intermediates) != 0 {
		verifyOptions = append(verifyOptions, WithSignatureCerts(options.Intermediates...))
	}
	if len(parsedExisting.TrustCerts) != 0 && len(options.TrustRoots) != 0 {
		verifyOptions = append(verifyOptions, WithSignatureTrustCerts(options.TrustRoots...))
	}
	protected, err := signatureWriteProtectedNames(ctx, r, baseZip, encSource, overlay, runtime, verifyOptions)
	if err != nil {
		return err
	}
	var optAdded map[string]bool
	var optRemovedFiles map[string]bool
	if options.Compression.Mode != CompressionUnchanged {
		compressProtected := maps.Clone(protected)
		if compressProtected == nil {
			compressProtected = make(map[string]bool)
		}
		for _, body := range r.ofd.DocBody {
			if body.Signatures != "" {
				if p := r.resolvePackagePath(resolveResourcePath("OFD.xml", "", body.Signatures)); validPackagePath(p) {
					compressProtected[p] = true
				}
			}
		}
		if options.Mode == SignatureAppend && doc.Signatures != "" {
			if currentRefs, refErr := r.signatureReferenceFiles(ctx, -1); refErr == nil {
				maps.Copy(compressProtected, currentRefs)
			} else {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				compressProtected = nil
			}
			if compressProtected != nil {
				docSigPath := r.resolvePackagePath(r.ResPath(doc.Signatures))
				if !validPackagePath(docSigPath) {
					compressProtected = nil
				} else {
					compressProtected[docSigPath] = true
					bodySigPath := ""
					if bodySig := r.ofd.DocBody[index].Signatures; bodySig != "" {
						bodySigPath = r.resolvePackagePath(resolveResourcePath("OFD.xml", "", bodySig))
					}
					if docSigPath != bodySigPath {
						if listErr := r.appendSignatureListProtectedFiles(ctx, docSigPath, compressProtected); listErr != nil {
							if ctx.Err() != nil {
								return ctx.Err()
							}
							compressProtected = nil
						}
					}
				}
			}
		}
		if compressProtected != nil && r.currentVersioned() {
			if r.versionInfo != nil {
				verLoc := r.resolvePackagePath(r.versionInfo.Location)
				if validPackagePath(verLoc) && (compressProtected[verLoc] || compressProtected[cleanPackagePath(r.versionInfo.Location)]) {
					for _, vf := range r.versionInfo.Files {
						if clean := r.resolvePackagePath(vf.Location); validPackagePath(clean) {
							compressProtected[clean] = true
						}
					}
				}
			}
			shared, sharedErr := r.versionSharedFiles(ctx)
			if sharedErr != nil {
				return sharedErr
			}
			maps.Copy(compressProtected, shared)
			if r.versionInfo != nil {
				if verLoc := r.resolvePackagePath(r.versionInfo.Location); validPackagePath(verLoc) {
					compressProtected[verLoc] = true
				}
			}
		}
		if compressProtected != nil {
			images, sizes, err := r.compressionImagePlanProtected(ctx, options.Compression, compressProtected)
			if err != nil {
				return err
			}
			optimizer := &Editor{backends: defaultRenderBackends(), runtime: runtime, compatibility: compatibility, source: &editorSource{reader: r}, output: &outputOptimization{ctx: ctx, options: options.Compression, sizes: sizes, images: images, protectedFiles: compressProtected, protectionReady: true, scan: &packageScanSnapshot{}}}
			defer optimizer.output.release()
			defer optimizer.output.cleanupStaged()
			optimizer.OnWriteProgress = func(stage string, completed, total int) error {
				return options.progress.report(stage, completed, total)
			}
			optParts := make(map[string][]byte)
			optRemoved, err := optimizer.compactResourceReferences(optParts, r, editorProgress(optimizer.OnWriteProgress), nil, nil)
			if err != nil {
				return err
			}
			if optRemoved == nil {
				optRemoved = make(map[string]bool)
			}
			if err := optimizer.compressResourceReferences(optParts, r, optRemoved, nil); err != nil {
				return err
			}
			if err := optimizer.compactPackageFonts(ctx, optParts, optRemoved, nil); err != nil {
				return err
			}
			for name := range optParts {
				if compressProtected[r.resolvePackagePath(name)] || compressProtected[cleanPackagePath(name)] {
					delete(optParts, name)
				}
			}
			for name := range optRemoved {
				if compressProtected[r.resolvePackagePath(name)] || compressProtected[cleanPackagePath(name)] {
					delete(optRemoved, name)
				}
			}
			if len(optParts) != 0 || len(optRemoved) != 0 {
				if r.versionInfo != nil {
					optAdded = make(map[string]bool)
					optRemovedFiles = make(map[string]bool)
				}
				for name, data := range optParts {
					clean := r.resolvePackagePath(name)
					if optAdded != nil && !strings.EqualFold(clean, "OFD.xml") && validPackagePath(clean) && !r.hasPackageFile(clean) {
						optAdded[clean] = true
					}
					overlay[clean] = data
					deleteSignatureDigestCachePath(digestCache, clean)
				}
				for name := range optRemoved {
					clean := r.resolvePackagePath(name)
					if optRemovedFiles != nil && validPackagePath(clean) {
						optRemovedFiles[clean] = true
						delete(optAdded, clean)
					}
					removed[clean] = true
					delete(overlay, clean)
					deleteSignatureDigestCachePath(digestCache, clean)
				}
				if len(removed) != 0 {
					if baseZip != nil {
						tmp := &Reader{zip: baseZip}
						pruneReaderZip(tmp, func(file *zip.File) bool {
							return !removed[cleanPackagePath(file.Name)]
						})
						baseZip = tmp.zip
						*baseZipPtr = baseZip
					}
					if encSource != nil {
						encSource = encSource.omit(removed)
						*encSourcePtr = encSource
					}
				}
				r.releaseZipScratch()
				r = &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: selectedVersion, runtime: runtime, compatibility: compatibility}
				if err := r.initRootContext(ctx); err != nil {
					return err
				}
				doc, err = r.docContext(ctx)
				if err != nil {
					return err
				}
			}
		}
	}
	stamps, err := signatureWriteStamps(r, options.Stamps)
	if err != nil {
		return err
	}
	bodySignatures := r.ofd.DocBody[index].Signatures
	bodySigPath := ""
	if bodySignatures != "" {
		bodySigPath = r.resolvePackagePath(resolveResourcePath("OFD.xml", "", bodySignatures))
		if !validPackagePath(bodySigPath) {
			return fmt.Errorf("invalid signature list path: %s", bodySignatures)
		}
	}
	var list Signatures
	listPath := ""
	if doc.Signatures != "" {
		listPath = r.resolvePackagePath(r.ResPath(doc.Signatures))
	} else if bodySigPath != "" {
		listPath = bodySigPath
	}
	isActiveList := listPath != "" && listPath == bodySigPath
	var originalListData []byte
	if listPath != "" {
		if !validPackagePath(listPath) {
			return fmt.Errorf("invalid signature list path: %s", listPath)
		}
		data, err := r.readFileViewContext(ctx, listPath)
		if err != nil {
			return fmt.Errorf("signature list not found: %s", listPath)
		}
		originalListData = bytes.Clone(data)
		if err := xml.Unmarshal(originalListData, &list); err != nil {
			return err
		}
	}
	origList := list
	listShared := false
	var docKeepKeys map[[2]string]bool
	sharedWithOtherDoc := false
	if listPath != "" {
		listShared, err = r.currentSignatureListShared(ctx, listPath)
		if err != nil {
			return err
		}
		if len(list.List) != 0 {
			docKeepKeys, sharedWithOtherDoc, err = r.currentDocumentSignatureKeys(ctx, listPath, list)
			if err != nil {
				return err
			}
		}
	}
	var currentEntries []Signature
	var otherEntries []Signature
	if len(list.List) != 0 {
		currentEntries, otherEntries, err = r.filterViewSignatures(ctx, listPath, list)
		if err != nil {
			return err
		}
	}
	if sharedWithOtherDoc {
		filterDocEntries := func(entries []Signature) []Signature {
			if len(entries) == 0 {
				return nil
			}
			filtered := make([]Signature, 0, len(entries))
			for _, entry := range entries {
				sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
				if validPackagePath(sigPath) && docKeepKeys[[2]string{entry.ID, sigPath}] {
					filtered = append(filtered, entry)
				}
			}
			return filtered
		}
		currentEntries = filterDocEntries(currentEntries)
		otherEntries = filterDocEntries(otherEntries)
	}
	var otherIDs map[string]bool
	if r.versionInfo == nil && len(otherEntries) != 0 {
		otherIDs = make(map[string]bool, len(otherEntries))
		for _, entry := range otherEntries {
			otherIDs[entry.ID] = true
		}
	}
	oldCount := len(currentEntries)
	currentProtected := make(map[string]bool)
	var preVerifiedOld map[[2]string]SignatureVerifyReport
	if options.Mode == SignatureAppend && oldCount > 0 {
		reports, err := r.VerifyDocumentSignaturesContext(ctx, index, existingVerifyOptions...)
		if err != nil {
			return err
		}
		preVerifiedOld = make(map[[2]string]SignatureVerifyReport, len(reports))
		ids := make(map[string]bool)
		for _, report := range reports {
			if report.ID == "" || ids[report.ID] {
				return fmt.Errorf("existing signature %s is invalid: empty or duplicate signature ID", report.ID)
			}
			if !report.Valid {
				return fmt.Errorf("existing signature %s is invalid: %s", report.ID, signatureVerifyReportReason(report))
			}
			ids[report.ID] = true
			preSigPath := cleanPackagePath(signatureRefPath(listPath, report.BaseLoc))
			if validPackagePath(preSigPath) {
				preVerifiedOld[[2]string{report.ID, preSigPath}] = report
			}
			for _, ref := range report.References {
				cleanRef := cleanPackagePath(ref.Path)
				actualRef := r.resolvePackagePath(cleanRef)
				currentProtected[cleanRef] = true
				currentProtected[actualRef] = true
				if strings.EqualFold(cleanRef, "OFD.xml") {
					currentProtected["OFD.xml"] = true
				}
				if actualRef == listPath {
					return fmt.Errorf("signature %s protects the signature list", report.ID)
				}
				if r.versionInfo != nil {
					isList, listErr := r.isSignatureListFile(ctx, actualRef)
					if listErr != nil {
						return listErr
					}
					if isList {
						return fmt.Errorf("signature %s protects the signature list", report.ID)
					}
				}
			}
		}
	}
	ofdPath := r.resolvePackagePath("OFD.xml")
	ofdProtected := protected["OFD.xml"] || protected[ofdPath]
	currentOFDProtected := currentProtected["OFD.xml"] || currentProtected[ofdPath]
	verLoc := ""
	verProtected := false
	sharesMainRoot := false
	var verFileSet map[string]bool
	if r.versionInfo != nil {
		verLoc = r.resolvePackagePath(r.versionInfo.Location)
		verProtected = validPackagePath(verLoc) && (protected[verLoc] || currentProtected[verLoc])
		if bodyDocRoot := strings.TrimSpace(r.ofd.DocBody[index].DocRoot); bodyDocRoot != "" {
			sharesMainRoot = r.resolvePackagePath(resolveResourcePath("OFD.xml", "", bodyDocRoot)) == r.resolvePackagePath(r.versionInfo.DocRoot)
		}
		if verProtected {
			verFileSet = make(map[string]bool, len(r.versionInfo.Files))
			for _, vf := range r.versionInfo.Files {
				if clean := r.resolvePackagePath(vf.Location); validPackagePath(clean) {
					verFileSet[clean] = true
				}
			}
		}
	}
	originalOFDData, err := r.readFileViewContext(ctx, ofdPath)
	if err != nil {
		return err
	}
	originalOFDData = bytes.Clone(originalOFDData)
	modifiedNames := make(map[string][]byte)
	replacedListFrom := ""
	originalListPath := listPath
	needUpdateOFD := false
	if listPath == "" {
		candidate := cleanPackagePath(path.Join(r.rootDir, "Signs", "Signatures.xml"))
		if !validPackagePath(candidate) {
			candidate = path.Join("Doc_"+strconv.Itoa(index), "Signs", "Signatures.xml")
		}
		listPath = signatureWriteAvailableInView(r, overlay, candidate)
		if options.PrepareAllDocuments && len(r.ofd.DocBody) > 1 && !ofdProtected {
			updatedOFD, err := prepareDocumentSignatureEntries(ctx, r, originalOFDData, overlay, map[int]string{index: listPath})
			if err != nil {
				return err
			}
			if updatedOFD != nil {
				modifiedNames[ofdPath] = originalOFDData
				overlay[ofdPath] = updatedOFD
				deleteSignatureDigestCachePath(digestCache, ofdPath)
			}
		} else {
			root, err := parseEditorXML(originalOFDData)
			if err != nil {
				return err
			}
			body := root.childAt("DocBody", index)
			if body == nil {
				return fmt.Errorf("missing document body")
			}
			updatedOFD, err := editorXMLSetText(originalOFDData, body, [][2]string{{"Signatures", "/" + listPath}})
			if err != nil {
				return err
			}
			modifiedNames[ofdPath] = originalOFDData
			overlay[ofdPath] = updatedOFD
			deleteSignatureDigestCachePath(digestCache, ofdPath)
		}
	} else {
		if listShared || protected[listPath] {
			if r.versionInfo != nil && options.Mode == SignatureReplace && verProtected && (oldCount > 0 || verFileSet[listPath] || !isActiveList || sharesMainRoot) {
				return fmt.Errorf("%w: cannot replace version signatures while version descriptor is protected", ErrSignatureDependency)
			}
			needUpdateOFD = isActiveList
			if !needUpdateOFD && verProtected {
				needUpdateOFD = true
			}
			if needUpdateOFD && (ofdProtected || currentOFDProtected) {
				return fmt.Errorf("%w: cannot isolate shared signature list while OFD.xml is protected", ErrOFDEntryProtected)
			}
			replacedListFrom = listPath
			listPath = signatureWriteAvailableInView(r, overlay, listPath)
			if needUpdateOFD {
				root, err := parseEditorXML(originalOFDData)
				if err != nil {
					return err
				}
				body := root.childAt("DocBody", index)
				if body == nil {
					return fmt.Errorf("missing document body")
				}
				updatedOFD, err := editorXMLSetText(originalOFDData, body, [][2]string{{"Signatures", "/" + listPath}})
				if err != nil {
					return err
				}
				modifiedNames[ofdPath] = originalOFDData
				overlay[ofdPath] = updatedOFD
				deleteSignatureDigestCachePath(digestCache, ofdPath)
			}
		}
		if options.PrepareAllDocuments && len(r.ofd.DocBody) > 1 && !ofdProtected && !currentOFDProtected {
			ofdSource := originalOFDData
			if updated, ok := overlay[ofdPath]; ok {
				ofdSource = updated
			}
			updatedOFD, err := prepareDocumentSignatureEntries(ctx, r, ofdSource, overlay, nil)
			if err != nil {
				return err
			}
			if updatedOFD != nil {
				modifiedNames[ofdPath] = originalOFDData
				overlay[ofdPath] = updatedOFD
				deleteSignatureDigestCachePath(digestCache, ofdPath)
			}
		}
	}
	var removedIDs map[string]bool
	var removedSigFiles map[string]bool
	var keptSharedSet map[string]bool
	if options.Mode == SignatureReplace {
		if r.versionInfo != nil && len(currentEntries) != 0 {
			sharedEntries, exclusiveEntries, err := r.matchSameDocOtherViewSignatures(ctx, originalListPath, origList, currentEntries)
			if err != nil {
				return err
			}
			removedIDs = make(map[string]bool, len(exclusiveEntries))
			for _, entry := range exclusiveEntries {
				removedIDs[entry.ID] = true
			}
			removedSigFiles = make(map[string]bool)
			for _, entry := range currentEntries {
				sigLoc := cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc))
				if !validPackagePath(sigLoc) {
					continue
				}
				if owned, _, sigErr := r.signatureRemovalFiles(ctx, sigLoc); sigErr == nil {
					maps.Copy(removedSigFiles, owned)
				}
			}
			kept := make([]Signature, 0, len(otherEntries)+len(sharedEntries))
			for _, entry := range origList.List {
				if !removedIDs[entry.ID] {
					kept = append(kept, entry)
				}
			}
			list.List = kept
			if len(sharedEntries) != 0 {
				keptSharedSet = make(map[string]bool, len(sharedEntries))
				for _, entry := range sharedEntries {
					keptSharedSet[entry.ID] = true
				}
				otherEntries = append(slices.Clone(otherEntries), sharedEntries...)
			}
		} else {
			removedIDs = make(map[string]bool, len(currentEntries))
			for _, entry := range currentEntries {
				removedIDs[entry.ID] = true
			}
			list.List = slices.Clone(otherEntries)
		}
		currentEntries = nil
		oldCount = 0
	}
	if r.versionInfo != nil && verProtected {
		if options.Mode == SignatureReplace {
			needsVerUpdate := sharesMainRoot && !verFileSet[listPath]
			if !needsVerUpdate {
				for file := range removedSigFiles {
					if verFileSet[file] {
						needsVerUpdate = true
						break
					}
				}
			}
			if !needsVerUpdate {
				if own := r.versionOwnSignatureListContext(ctx, *r.versionInfo, path.Dir(listPath)); own != "" && own != listPath {
					needsVerUpdate = true
				}
			}
			if needsVerUpdate {
				return fmt.Errorf("%w: cannot replace version signatures while version descriptor is protected", ErrSignatureDependency)
			}
		} else if options.Mode == SignatureAppend && sharesMainRoot && !verFileSet[listPath] {
			hasLockingExplicit := false
			for _, entry := range currentEntries {
				sigLoc := cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc))
				if !validPackagePath(sigLoc) || !verFileSet[sigLoc] {
					continue
				}
				if _, refs, refErr := r.signatureRemovalFiles(ctx, sigLoc); refErr == nil && refs[verLoc] {
					hasLockingExplicit = true
					break
				} else if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			if !hasLockingExplicit {
				return fmt.Errorf("%w: cannot append version signature while version descriptor is protected", ErrSignatureDependency)
			}
		}
	}
	if replacedListFrom != "" && sharedWithOtherDoc {
		filtered := make([]Signature, 0, len(list.List))
		for _, entry := range list.List {
			sigPath := cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc))
			if validPackagePath(sigPath) && docKeepKeys[[2]string{entry.ID, sigPath}] {
				filtered = append(filtered, entry)
			}
		}
		list.List = filtered
	}
	if r.versionInfo == nil && replacedListFrom != "" && len(otherEntries) != 0 {
		unbacked, err := r.unbackedVersionSignatures(ctx, originalListPath, otherEntries)
		if err != nil {
			return err
		}
		if options.Mode == SignatureReplace {
			list.List = unbacked
		} else {
			keep := make(map[[2]string]bool, len(currentEntries)+len(unbacked))
			for _, entry := range currentEntries {
				keep[[2]string{entry.ID, entry.BaseLoc}] = true
			}
			for _, entry := range unbacked {
				keep[[2]string{entry.ID, entry.BaseLoc}] = true
			}
			filtered := make([]Signature, 0, len(currentEntries)+len(unbacked))
			for _, entry := range list.List {
				if keep[[2]string{entry.ID, entry.BaseLoc}] {
					filtered = append(filtered, entry)
				}
			}
			list.List = filtered
		}
	}
	if r.versionInfo != nil && len(otherEntries) != 0 {
		sameDocOthers, _, err := r.matchSameDocOtherViewSignatures(ctx, originalListPath, origList, otherEntries)
		if err != nil {
			return err
		}
		if len(sameDocOthers) != 0 {
			otherIDs = make(map[string]bool, len(sameDocOthers))
			for _, entry := range sameDocOthers {
				otherIDs[entry.ID] = true
			}
		}
	}
	var mergedSet map[string]bool
	if needUpdateOFD && !isActiveList && bodySigPath != "" {
		mergedIDs, err := r.mergeActiveListUnscopedSignatures(ctx, bodySigPath, originalListPath, &list)
		if err != nil {
			return err
		}
		if len(mergedIDs) != 0 {
			if otherIDs == nil {
				otherIDs = make(map[string]bool, len(mergedIDs))
			}
			mergedSet = make(map[string]bool, len(mergedIDs))
			for _, mergedID := range mergedIDs {
				otherIDs[mergedID] = true
				mergedSet[mergedID] = true
			}
		}
	}
	idBaseListPath := listPath
	if replacedListFrom == "" && originalListPath != "" {
		idBaseListPath = originalListPath
	}
	id, stamps, err := signatureWriteIDsInView(ctx, &list, idBaseListPath, r, index, stamps)
	if err != nil {
		return err
	}
	ignoreCase := r.compatibility.IgnorePathCase
	listDir := cleanPackagePath(path.Dir(listPath))
	usedSignDirs := make(map[int]struct{})
	collectSignDir := func(name string) {
		if n, ok := parseOccupiedSignDirNumber(name, listDir, ignoreCase); ok {
			usedSignDirs[n] = struct{}{}
		}
	}
	for name := range r.ensureFileNames() {
		collectSignDir(name)
	}
	for name := range overlay {
		collectSignDir(name)
	}
	signDirNum := 1
	for {
		if _, exists := usedSignDirs[signDirNum]; !exists {
			break
		}
		signDirNum++
	}
	directory := cleanPackagePath(path.Join(path.Dir(listPath), "Sign_"+strconv.Itoa(signDirNum)))
	sigPath, valuePath, sealPath := path.Join(directory, "Signature.xml"), path.Join(directory, "SignedValue.dat"), path.Join(directory, "Seal.esl")
	kind := SignTypeSign
	if len(options.Seal) > 0 {
		kind = SignTypeSeal
		overlay[sealPath] = bytes.Clone(options.Seal)
	}
	addedEntry := Signature{ID: id, Type: kind, BaseLoc: "/" + sigPath}
	list.List = append(list.List, addedEntry)
	var updatedList []byte
	if len(originalListData) != 0 && replacedListFrom == "" {
		updatedList, err = signaturePatchListXML(originalListData, removedIDs, list.MaxSignID, addedEntry)
		if err != nil {
			return err
		}
		modifiedNames[listPath] = originalListData
	} else {
		updatedList, err = signatureWriteXML("Signatures", list)
		if err != nil {
			return err
		}
	}
	overlay[listPath] = updatedList
	deleteSignatureDigestCachePath(digestCache, listPath)
	if r.versionInfo != nil {
		verLoc := r.resolvePackagePath(r.versionInfo.Location)
		if !protected[verLoc] && !currentProtected[verLoc] {
			addFiles := []string{listPath, sigPath, valuePath}
			if kind == SignTypeSeal {
				addFiles = append(addFiles, sealPath)
			}
			if len(optAdded) != 0 {
				addFiles = append(addFiles, slices.Sorted(maps.Keys(optAdded))...)
			}
			removeManifestFiles := removedSigFiles
			if len(optRemovedFiles) != 0 {
				removeManifestFiles = maps.Clone(removedSigFiles)
				if removeManifestFiles == nil {
					removeManifestFiles = make(map[string]bool, len(optRemovedFiles))
				}
				maps.Copy(removeManifestFiles, optRemovedFiles)
			}
			origVer, updatedVer, err := signatureUpdateVersionManifest(ctx, r, verLoc, replacedListFrom, listPath, addFiles, removeManifestFiles)
			if err != nil {
				return err
			}
			if updatedVer != nil && !bytes.Equal(origVer, updatedVer) {
				modifiedNames[verLoc] = origVer
				overlay[verLoc] = updatedVer
				deleteSignatureDigestCachePath(digestCache, verLoc)
			}
		}
	}
	for name, before := range modifiedNames {
		if protected[name] && !bytes.Equal(before, overlay[name]) {
			return fmt.Errorf("another document signature protects %s", name)
		}
	}
	for _, created := range []string{listPath, sigPath, valuePath, sealPath} {
		if _, wasExisting := modifiedNames[created]; !wasExisting && protected[created] {
			return fmt.Errorf("another document signature protects %s", created)
		}
	}
	if replacedListFrom != "" && len(originalListData) != 0 {
		otherDocShared, shareErr := r.signatureListSharedWithOtherDoc(ctx, originalListPath)
		if shareErr != nil {
			return shareErr
		}
		if otherDocShared {
			var otherDocIndexes []int
			for docIdx := range r.ofd.DocBody {
				if docIdx != index {
					otherDocIndexes = append(otherDocIndexes, docIdx)
				}
			}
			_, otherDigestRefs, refErr := r.documentSignatureReferences(ctx, otherDocIndexes, false)
			if refErr != nil {
				return refErr
			}
			skipCurrentVersion := r.versionInfo != nil && (!verProtected || !verFileSet[originalListPath])
			keepSameDocKeys, keepErr := r.sameDocRetainedListKeys(ctx, originalListPath, origList, skipCurrentVersion, needUpdateOFD)
			if keepErr != nil {
				return keepErr
			}
			origProtected := otherDigestRefs[originalListPath] || currentProtected[originalListPath]
			checkedSigPaths := make(map[string]bool)
			checkSigLocksOrig := func(sigPath string) (bool, error) {
				if !validPackagePath(sigPath) || checkedSigPaths[sigPath] {
					return false, nil
				}
				checkedSigPaths[sigPath] = true
				if _, refs, sigErr := r.signatureRemovalFiles(ctx, sigPath); sigErr == nil {
					return refs[originalListPath], nil
				} else if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, nil
			}
			if !origProtected {
				for _, entry := range list.List {
					if entry.ID == addedEntry.ID {
						continue
					}
					locked, lockErr := checkSigLocksOrig(cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc)))
					if lockErr != nil {
						return lockErr
					}
					if locked {
						origProtected = true
						break
					}
				}
			}
			if !origProtected {
				for _, entry := range origList.List {
					entryPath := cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc))
					key := [2]string{entry.ID, entryPath}
					if sharedWithOtherDoc && !docKeepKeys[key] {
						continue
					}
					if removedIDs[entry.ID] && !keepSameDocKeys[key] {
						continue
					}
					locked, lockErr := checkSigLocksOrig(entryPath)
					if lockErr != nil {
						return lockErr
					}
					if locked {
						origProtected = true
						break
					}
				}
			}
			if !origProtected {
				otherListPaths := make(map[string]bool)
				if bodySigPath != "" && bodySigPath != originalListPath {
					otherListPaths[bodySigPath] = true
				}
				if r.ofd.DocBody[index].versioned {
					versions, verErr := r.DocumentVersionsContext(ctx)
					if verErr != nil {
						return verErr
					}
					for _, ver := range versions {
						for _, vf := range ver.Files {
							loc := cleanPackagePath(vf.Location)
							if validPackagePath(loc) && loc != originalListPath && loc != "OFD.xml" && strings.EqualFold(path.Ext(loc), ".xml") {
								otherListPaths[loc] = true
							}
						}
					}
				}
				for _, loc := range slices.Sorted(maps.Keys(otherListPaths)) {
					if origProtected {
						break
					}
					if okList, probeErr := r.isSignatureListFile(ctx, loc); probeErr != nil {
						return probeErr
					} else if !okList {
						continue
					}
					raw, readErr := r.readFileViewContext(ctx, loc)
					if readErr != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						continue
					}
					var probe struct {
						XMLName xml.Name `xml:"Signatures"`
						Signatures
					}
					if xml.Unmarshal(raw, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown || len(probe.List) == 0 {
						continue
					}
					locKeepKeys, locScoped, keyErr := r.currentDocumentSignatureKeys(ctx, loc, probe.Signatures)
					if keyErr != nil {
						return keyErr
					}
					for _, entry := range probe.List {
						entryPath := cleanPackagePath(signatureRefPath(loc, entry.BaseLoc))
						if locScoped && !locKeepKeys[[2]string{entry.ID, entryPath}] {
							continue
						}
						locked, lockErr := checkSigLocksOrig(entryPath)
						if lockErr != nil {
							return lockErr
						}
						if locked {
							origProtected = true
							break
						}
					}
				}
			}
			if !origProtected {
				prunedOrig, pruneErr := r.pruneDetachedSharedSignatureList(ctx, originalListPath, originalListData, index, keepSameDocKeys)
				if pruneErr != nil {
					return pruneErr
				}
				if prunedOrig != nil {
					overlay[originalListPath] = prunedOrig
					deleteSignatureDigestCachePath(digestCache, originalListPath)
				}
			}
		}
	}
	scoped := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: selectedVersion, runtime: runtime, compatibility: compatibility}
	defer scoped.releaseZipScratch()
	if err := scoped.initRootContext(ctx); err != nil {
		return err
	}
	names, err := signatureTargetFiles(ctx, scoped, index, listPath, currentEntries, kind, sealPath, sigPath, valuePath, options.Lock)
	if err != nil {
		return err
	}
	refs := SignatureReferences{CheckMethod: identity.digest}
	algKey, hasAlgKey := canonicalSignatureDigestKey(identity.digest)
	type sigRefTask struct {
		origIdx   int
		name      string
		cleanName string
		digest    []byte
	}
	tasks := make([]sigRefTask, 0, len(names))
	missing := make([]int, 0, len(names))
	for idx, name := range names {
		if name == listPath && !options.Lock {
			continue
		}
		cleanName := cleanPackagePath(name)
		var digest []byte
		if hasAlgKey {
			if cached, found := digestCache[[2]string{cleanName, algKey}]; found {
				digest = bytes.Clone(cached)
			}
		}
		pos := len(tasks)
		tasks = append(tasks, sigRefTask{origIdx: idx, name: name, cleanName: cleanName, digest: digest})
		if digest == nil {
			missing = append(missing, pos)
		}
	}
	digestWorkers := min(conversionWorkers(ctx), 8)
	if runtime != nil && runtime.options.Parallelism > 0 && runtime.options.Parallelism < digestWorkers {
		digestWorkers = runtime.options.Parallelism
	}
	if len(missing) >= 4 && digestWorkers > 1 {
		if digestWorkers > len(missing) {
			digestWorkers = len(missing)
		}
		if scoped.compatibility.IgnorePathCase {
			scoped.ensureArchiveLower()
		}
		workCtx, workCancel := context.WithCancel(ctx)
		var firstErr error
		var errOnce sync.Once
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(digestWorkers)
		for range digestWorkers {
			go func() {
				defer wg.Done()
				for {
					mPos := int(next.Add(1) - 1)
					if mPos >= len(missing) || workCtx.Err() != nil {
						return
					}
					tIdx := missing[mPos]
					cleanName := tasks[tIdx].cleanName
					var d []byte
					var dErr error
					if data, ok := overlay[cleanName]; ok {
						d, dErr = signatureDigest(identity.digest, data)
					} else {
						d, dErr = scoped.streamSignatureDigest(workCtx, identity.digest, cleanName)
					}
					if dErr != nil {
						errOnce.Do(func() {
							firstErr = dErr
							workCancel()
						})
						return
					}
					tasks[tIdx].digest = d
				}
			}()
		}
		wg.Wait()
		workCancel()
		if firstErr != nil {
			return firstErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, tIdx := range missing {
			if hasAlgKey {
				digestCache[[2]string{tasks[tIdx].cleanName, algKey}] = bytes.Clone(tasks[tIdx].digest)
			}
		}
		for _, task := range tasks {
			if err := options.progress.report("signature-references", task.origIdx, len(names)); err != nil {
				return err
			}
			refs.Reference = append(refs.Reference, SignatureReference{FileRef: "/" + task.name, CheckValue: base64.StdEncoding.EncodeToString(task.digest)})
		}
	} else {
		for i := range tasks {
			if err := options.progress.report("signature-references", tasks[i].origIdx, len(names)); err != nil {
				return err
			}
			digest := tasks[i].digest
			if digest == nil {
				cleanName := tasks[i].cleanName
				if data, ok := overlay[cleanName]; ok {
					digest, err = signatureDigest(identity.digest, data)
				} else {
					digest, err = scoped.streamSignatureDigest(ctx, identity.digest, cleanName)
				}
				if err != nil {
					return err
				}
				if hasAlgKey {
					digestCache[[2]string{cleanName, algKey}] = bytes.Clone(digest)
				}
			}
			refs.Reference = append(refs.Reference, SignatureReference{FileRef: "/" + tasks[i].name, CheckValue: base64.StdEncoding.EncodeToString(digest)})
		}
	}
	if err := options.progress.report("signature-references", len(names), len(names)); err != nil {
		return err
	}
	provider := options.Provider
	if provider.ProviderName == "" {
		provider.ProviderName = ofdCreator
	}
	info := signatureWriteInfo{Provider: provider, SignatureMethod: identity.method, SignatureDateTime: options.Time.UTC().Format("20060102150405Z"), References: refs, Stamps: stamps}
	if kind == SignTypeSeal {
		info.Seal = &SignatureSeal{BaseLoc: "/" + sealPath}
	}
	overlay[sigPath], err = signatureWriteXML("Signature", signatureWriteDocument{Info: info, Value: "/" + valuePath})
	if err != nil {
		return err
	}
	overlay[valuePath], err = identity.sign(overlay[sigPath], "/"+sigPath, options)
	if err != nil {
		return err
	}
	check := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: selectedVersion, runtime: runtime, compatibility: compatibility}
	defer check.releaseZipScratch()
	if err := check.initRootContext(ctx); err != nil {
		return err
	}
	if _, err := check.DocumentRootContext(ctx); err != nil {
		return err
	}
	mergedCurrent := 0
	keptSharedCurrent := 0
	if len(mergedSet) != 0 || len(keptSharedSet) != 0 {
		checkCurrent, _, err := check.filterViewSignatures(ctx, listPath, list)
		if err != nil {
			return err
		}
		for _, entry := range checkCurrent {
			if mergedSet[entry.ID] {
				mergedCurrent++
			} else if keptSharedSet[entry.ID] {
				keptSharedCurrent++
			}
		}
	}
	expectedCount := oldCount + mergedCurrent + keptSharedCurrent + 1
	needNewVerifyTime := parsedExisting.VerifyTime != nil || (len(parsedExisting.TrustCerts) != 0 && len(options.TrustRoots) != 0)
	var perIDOpts map[string][]SignatureVerifyOption
	if needNewVerifyTime {
		perIDOpts = map[string][]SignatureVerifyOption{id: {WithSignatureVerifyTime(options.Time)}}
	}
	var reuseOld map[[2]string]SignatureVerifyReport
	if options.Mode == SignatureAppend && len(preVerifiedOld) != 0 && replacedListFrom == "" &&
		len(removedSigFiles) == 0 && len(optAdded) == 0 && len(optRemovedFiles) == 0 &&
		parsedExisting.Timestamp == nil && parsedExisting.Revocation == nil &&
		(parsedExisting.Policy == nil || !parsedExisting.Policy.RequireDocumentCoverage) &&
		(!parsedExisting.hasCompatibility || parsedExisting.compatibility.IgnorePathCase == check.compatibility.IgnorePathCase) {
		reuseOld = make(map[[2]string]SignatureVerifyReport, len(preVerifiedOld))
		for key, prev := range preVerifiedOld {
			if key[0] == id || mergedSet[key[0]] || keptSharedSet[key[0]] {
				continue
			}
			if signatureReportUnaffectedByOverlay(check, key[1], prev, sigFileCache, overlay) {
				reuseOld[key] = prev
			}
		}
	}
	reports, err := check.verifyDocumentSignaturesWithOverrides(ctx, index, selectedVersion, reuseOld, perIDOpts, verifyOptions...)
	if err != nil {
		return err
	}
	if len(reports) != expectedCount {
		return fmt.Errorf("signature verification count mismatch")
	}
	foundNew := false
	for _, report := range reports {
		if report.ID == id {
			foundNew = true
		}
		if !report.Valid && !((mergedSet[report.ID] || keptSharedSet[report.ID]) && signatureImportedEvidenceValid(report)) {
			return fmt.Errorf("written signature %s failed verification: %s", report.ID, signatureVerifyReportReason(report))
		}
	}
	if !foundNew {
		return fmt.Errorf("%w: written signature %s not found after verification", ErrSignatureDependency, id)
	}
	if len(otherIDs) != 0 {
		versions, err := check.DocumentVersionsContext(ctx)
		if err != nil {
			return err
		}
		verifiedOther := make(map[string]bool, len(otherIDs))
		verifyPreserved := func(verLabel, verID string) error {
			verReports, err := check.VerifyDocumentVersionSignaturesContext(ctx, index, verID, verifyOptions...)
			if err != nil {
				return err
			}
			for _, verReport := range verReports {
				if !otherIDs[verReport.ID] {
					continue
				}
				if !verReport.Valid && !signatureImportedEvidenceValid(verReport) {
					return fmt.Errorf("preserved version %s signature %s failed verification: %s", verLabel, verReport.ID, signatureVerifyReportReason(verReport))
				}
				verifiedOther[verReport.ID] = true
			}
			return nil
		}
		if check.versionInfo != nil && strings.TrimSpace(check.ofd.DocBody[index].DocRoot) != "" {
			if err := verifyPreserved("primary", ""); err != nil {
				return err
			}
		}
		for _, ver := range versions {
			if check.versionInfo != nil && ver.ID == check.versionInfo.ID {
				continue
			}
			if err := verifyPreserved(ver.ID, ver.ID); err != nil {
				return err
			}
		}
		for otherID := range otherIDs {
			if !verifiedOther[otherID] {
				return fmt.Errorf("preserved version signature %s missing after sign", otherID)
			}
		}
	}
	return ctx.Err()
}

// signaturePatchListXML 保留原签名列表根壳、注释与扩展节点，按ID删除旧节点并更新上限与新条目
// 入参: original 原Signatures.xml字节, removedIDs 待删除旧签名ID集合, maxSignID 新最大签名编号, added 新增签名条目
// 返回: []byte 修补后的XML, error 解析或编码错误
func signaturePatchListXML(original []byte, removedIDs map[string]bool, maxSignID string, added Signature) ([]byte, error) {
	root, err := parseEditorXML(original)
	if err != nil {
		return nil, err
	}
	attrs := ofdAttrs{
		{Name: xml.Name{Local: "ID"}, Value: added.ID},
		{Name: xml.Name{Local: "BaseLoc"}, Value: added.BaseLoc},
	}
	if added.Type != "" {
		attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "Type"}, Value: string(added.Type)})
	}
	sigFragment, err := root.containerXML("Signature", attrs, nil)
	if err != nil {
		return nil, err
	}
	if root.open == root.end {
		inner := append(root.textXML("MaxSignId", maxSignID), sigFragment...)
		return editorPatchXML(original, []editorXMLPatch{editorXMLContent(original, root, inner)}), nil
	}
	var patches []editorXMLPatch
	var maxNode *editorXML
	var firstSig *editorXML
	for _, node := range root.children {
		if node.matchesOFD("MaxSignId") && maxNode == nil {
			maxNode = node
			continue
		}
		if node.matchesOFD("Signature") {
			if firstSig == nil {
				firstSig = node
			}
			if removedIDs[node.attr("ID")] {
				patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			}
		}
	}
	if maxNode != nil {
		updatedMax, err := editorXMLTextValue(original, maxNode, editorImportText(original, maxNode), maxSignID)
		if err != nil {
			return nil, err
		}
		patches = append(patches, editorXMLPatch{start: maxNode.start, end: maxNode.end, data: updatedMax})
		patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: sigFragment})
		return editorPatchXML(original, patches), nil
	}
	maxFragment := root.textXML("MaxSignId", maxSignID)
	if firstSig != nil {
		patches = append(patches, editorXMLPatch{start: firstSig.start, end: firstSig.start, data: maxFragment})
		patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: sigFragment})
	} else {
		patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: append(maxFragment, sigFragment...)})
	}
	return editorPatchXML(original, patches), nil
}

// signatureVerifyReportReason 聚合签名验证报告中的失败原因，避免返回空详情
// 入参: report 签名验证报告
// 返回: string 非空失败原因
func signatureVerifyReportReason(report SignatureVerifyReport) string {
	var reasons []string
	for _, item := range []string{report.Error, report.StampPositionError, report.PolicyError, report.CoverageError, report.CertTrustError} {
		if text := strings.TrimSpace(item); text != "" && !slices.Contains(reasons, text) {
			reasons = append(reasons, text)
		}
	}
	if len(reasons) != 0 {
		return strings.Join(reasons, "; ")
	}
	switch {
	case !report.DigestOK:
		return "reference digest mismatch"
	case report.CoverageChecked && !report.CoverageOK:
		return "incomplete document coverage"
	case report.DataHashChecked && !report.DataHashOK:
		return "signature data hash mismatch"
	case report.SignedValueChecked && !report.SignedValueOK:
		return "signed value verification failed"
	case report.SealChecked && !report.SealOK:
		return "seal verification failed"
	case report.SealMatchChecked && !report.SealMatchOK:
		return "external seal mismatch"
	case report.CertChecked && !report.CertOK:
		return "signer certificate mismatch"
	case report.SignatureTimeChecked && !report.SignatureTimeOK:
		return "certificate invalid at signature time"
	case report.SealTimeChecked && !report.SealTimeOK:
		return "seal invalid at signature time"
	case report.SealCertTimeChecked && !report.SealCertTimeOK:
		return "seal maker certificate invalid at seal creation time"
	case report.CertTimeChecked && !report.CertTimeOK:
		return "certificate invalid at verify time"
	case report.TimestampChecked && !report.TimestampOK:
		return "timestamp verification failed"
	case report.RevocationChecked && !report.RevocationOK:
		return "revocation check failed"
	default:
		return "signature verification failed"
	}
}

// signatureTargetFiles 按当前文档或版本的真实依赖闭包汇总本次签章应保护的包内文件
// 入参: ctx 取消上下文, scoped 覆盖层阅读视图, index 文档索引, listPath 签名列表路径, previousEntries 当前文档或版本既有签名, kind 签名类型, sealPath 外置印章路径, sigPath 新签名描述路径, valuePath 新签名值路径, lock 是否锁定签名列表
// 返回: []string 排序后的目标文件路径, error 依赖读取或取消错误
func signatureTargetFiles(ctx context.Context, scoped *Reader, index int, listPath string, previousEntries []Signature, kind SignType, sealPath, sigPath, valuePath string, lock bool) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	docRoot, err := scoped.DocumentRootContext(ctx)
	if err != nil {
		return nil, err
	}
	docRoot = scoped.resolvePackagePath(docRoot)
	scopedNames := scoped.ensureFileNames()
	if len(scoped.ofd.DocBody) == 1 && scoped.versionInfo == nil {
		names := make([]string, 0, len(scopedNames))
		for name := range scopedNames {
			if name == sigPath || name == valuePath || name == listPath && !lock {
				continue
			}
			names = append(names, name)
		}
		slices.Sort(names)
		return names, nil
	}
	allowed := map[string]bool{scoped.resolvePackagePath("OFD.xml"): true}
	body := scoped.ofd.DocBody[index]
	if cover := strings.TrimSpace(body.DocInfo.Cover); cover != "" {
		if coverPath := scoped.resolvePackagePath(resolveResourcePath("OFD.xml", "", cover)); validPackagePath(coverPath) {
			allowed[coverPath] = true
		}
	}
	if scoped.versionInfo != nil {
		if err := scoped.signatureCoverageReferences(ctx, docRoot, allowed); err != nil {
			return nil, err
		}
		verLoc := scoped.resolvePackagePath(scoped.versionInfo.Location)
		if validPackagePath(verLoc) {
			allowed[verLoc] = true
		}
		for _, vf := range scoped.versionInfo.Files {
			clean := scoped.resolvePackagePath(vf.Location)
			if validPackagePath(clean) {
				allowed[clean] = true
			}
		}
	} else {
		roots := []string{docRoot}
		if rawRoot := strings.TrimSpace(body.DocRoot); rawRoot != "" {
			if resolved := scoped.resolvePackagePath(resolveResourcePath("OFD.xml", "", rawRoot)); validPackagePath(resolved) && resolved != docRoot {
				allowed[resolved] = true
				if scoped.hasPackageFile(resolved) {
					roots = append(roots, resolved)
				}
			}
		}
		if body.Versions != nil {
			for _, ver := range body.Versions.Version {
				if loc := strings.TrimSpace(ver.BaseLoc); loc != "" {
					if resolved := scoped.resolvePackagePath(resolveResourcePath("OFD.xml", "", loc)); validPackagePath(resolved) {
						allowed[resolved] = true
						if scoped.hasPackageFile(resolved) {
							roots = append(roots, resolved)
						}
					}
				}
			}
		}
		if sigLoc := strings.TrimSpace(body.Signatures); sigLoc != "" {
			if resolved := scoped.resolvePackagePath(resolveResourcePath("OFD.xml", "", sigLoc)); validPackagePath(resolved) {
				allowed[resolved] = true
				if scoped.hasPackageFile(resolved) {
					roots = append(roots, resolved)
				}
			}
		}
		if err := scoped.signatureCoverageReferencesMulti(ctx, roots, allowed, true, true); err != nil {
			return nil, err
		}
		var otherIndexes []int
		for idx := range scoped.ofd.DocBody {
			if idx != index {
				otherIndexes = append(otherIndexes, idx)
			}
		}
		otherDeps, _, err := scoped.documentDependencies(ctx, otherIndexes...)
		if err != nil {
			return nil, err
		}
		docDir := path.Dir(docRoot)
		for name := range scopedNames {
			inDocDir := docDir == "." || strings.HasPrefix(name, docDir+"/")
			if !inDocDir && scoped.compatibility.IgnorePathCase && len(name) > len(docDir) && strings.EqualFold(name[:len(docDir)], docDir) && name[len(docDir)] == '/' {
				inDocDir = true
			}
			if inDocDir && !otherDeps[name] {
				allowed[name] = true
			}
		}
	}
	for _, entry := range previousEntries {
		entryPath := scoped.resolvePackagePath(signatureRefPath(listPath, entry.BaseLoc))
		if !validPackagePath(entryPath) {
			continue
		}
		allowed[entryPath] = true
		if entryData, readErr := scoped.readFileViewContext(ctx, entryPath); readErr == nil {
			if entryFile, parseErr := parseSignatureFile(entryData); parseErr == nil {
				if entryFile.SignedValue != "" {
					if p := scoped.resolvePackagePath(signatureRefPath(entryPath, entryFile.SignedValue)); validPackagePath(p) {
						allowed[p] = true
					}
				}
				if entryFile.SignedInfo.Seal.BaseLoc != "" {
					if p := scoped.resolvePackagePath(signatureRefPath(entryPath, entryFile.SignedInfo.Seal.BaseLoc)); validPackagePath(p) {
						allowed[p] = true
					}
				}
			}
		}
	}
	delete(allowed, sigPath)
	delete(allowed, valuePath)
	if kind == SignTypeSeal {
		allowed[sealPath] = true
	} else {
		delete(allowed, sealPath)
	}
	if lock {
		allowed[listPath] = true
	} else {
		delete(allowed, listPath)
	}
	if scoped.versionInfo != nil {
		verLoc := scoped.resolvePackagePath(scoped.versionInfo.Location)
		if validPackagePath(verLoc) {
			allowed[verLoc] = true
		}
	}
	names := make([]string, 0, len(allowed))
	for name := range scopedNames {
		if allowed[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, ctx.Err()
}

// signatureReportUnaffectedByOverlay 判断追加签章时旧签名自身及其全部保护引用是否与本次改写集合零交集
// 入参: r 校验视图阅读器, sigPath 旧签名文件路径, prev 预检通过的旧签名报告, sigFiles 预检解析的签名文件缓存, overlay 本次改写文件集
// 返回: bool 是否可安全复用预检结论
func signatureReportUnaffectedByOverlay(r *Reader, sigPath string, prev SignatureVerifyReport, sigFiles map[string]*SignatureFile, overlay map[string][]byte) bool {
	if !prev.Valid || !validPackagePath(sigPath) || len(prev.References) == 0 {
		return false
	}
	touched := func(p string) bool {
		clean := cleanPackagePath(p)
		if !validPackagePath(clean) {
			return true
		}
		if _, ok := overlay[clean]; ok {
			return true
		}
		actual := r.resolvePackagePath(clean)
		_, ok := overlay[actual]
		return ok
	}
	if touched(sigPath) {
		return false
	}
	sf := sigFiles[sigPath]
	if sf == nil {
		return false
	}
	if touched(signatureRefPath(sigPath, sf.SignedValue)) {
		return false
	}
	if strings.TrimSpace(sf.SignedInfo.Seal.BaseLoc) != "" && touched(signatureRefPath(sigPath, sf.SignedInfo.Seal.BaseLoc)) {
		return false
	}
	for _, ref := range prev.References {
		if touched(ref.Path) {
			return false
		}
	}
	return true
}

// signatureUpdateVersionManifest 更新当前版本描述文件FileList以登记或替换签章文件
// 入参: ctx 取消上下文, r 阅读器, verLoc 版本描述文件路径, replaceFrom 需替换的旧路径，可为空, replaceTo 替换目标路径, addFiles 新增文件路径, removeFiles 需移除文件路径
// 返回: []byte 原始字节, []byte 更新后字节，未改动时为nil, error 读取或编码错误
func signatureUpdateVersionManifest(ctx context.Context, r *Reader, verLoc, replaceFrom, replaceTo string, addFiles []string, removeFiles map[string]bool) ([]byte, []byte, error) {
	if r.fileIndex == nil && r.fastZip == nil && (r.zip != nil || r.encrypted != nil) {
		indexed := r.detachedCopy()
		defer indexed.releaseZipScratch()
		if err := indexed.indexPackageContext(ctx); err != nil {
			return nil, nil, err
		}
		r = indexed
	}
	data, err := r.readFileViewContext(ctx, verLoc)
	if err != nil {
		return nil, nil, err
	}
	original := bytes.Clone(data)
	root, err := parseEditorXMLContext(ctx, original)
	if err != nil {
		return nil, nil, err
	}
	list := root.child("FileList")
	if list == nil {
		return original, nil, nil
	}
	var patches []editorXMLPatch
	listed := make(map[string]bool)
	ids := map[string]bool{strings.TrimSpace(root.attr("ID")): true}
	cleanFrom := cleanPackagePath(replaceFrom)
	cleanTo := cleanPackagePath(replaceTo)
	replacingSigList := false
	if cleanTo != "" {
		replacingSigList, err = r.isSignatureListFile(ctx, cleanTo)
		if err != nil {
			return nil, nil, err
		}
		if !replacingSigList && cleanFrom != "" {
			replacingSigList, err = r.isSignatureListFile(ctx, cleanFrom)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	for _, node := range list.children {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !node.matchesOFD("File") {
			continue
		}
		ids[strings.TrimSpace(node.attr("ID"))] = true
		name, err := versionFileLocation(verLoc, editorImportText(original, node))
		if err != nil {
			return nil, nil, err
		}
		if removeFiles[name] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			continue
		}
		replace := replaceFrom != "" && name == cleanFrom && cleanTo != ""
		if !replace && replacingSigList && name != cleanTo {
			replace, err = r.isSignatureListFile(ctx, name)
			if err != nil {
				return nil, nil, err
			}
		}
		if replace {
			if listed[cleanTo] {
				patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
				continue
			}
			name = cleanTo
			patches = append(patches, editorXMLContent(original, node, editorFontXMLText("/"+cleanTo)))
		} else if replacingSigList && name == cleanTo && listed[cleanTo] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			continue
		}
		listed[name] = true
	}
	var added []byte
	serial := 0
	for _, raw := range addFiles {
		clean := cleanPackagePath(raw)
		if !validPackagePath(clean) || listed[clean] {
			continue
		}
		id := ""
		for id == "" || ids[id] {
			serial++
			id = "file" + strconv.Itoa(serial)
		}
		ids[id], listed[clean] = true, true
		item, err := list.containerXML("File", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}}, editorFontXMLText("/"+clean))
		if err != nil {
			return nil, nil, err
		}
		added = append(added, bytes.TrimPrefix(item, []byte(xml.Header))...)
	}
	if len(added) != 0 {
		patches = append(patches, editorXMLPatch{list.close, list.close, added})
	}
	if len(patches) == 0 {
		return original, nil, nil
	}
	updated := editorPatchXML(original, patches)
	if bytes.Equal(updated, original) {
		return original, nil, nil
	}
	return original, updated, ctx.Err()
}

// deleteSignatureDigestCachePath 移除被改写路径对应的全部缓存摘要
// 入参: cache 摘要缓存, name 包内路径
func deleteSignatureDigestCachePath(cache map[[2]string][]byte, name string) {
	clean := cleanPackagePath(name)
	for key := range cache {
		if key[0] == clean {
			delete(cache, key)
		}
	}
}

// signatureWriteProtectedNames 校验并收集其他文档及历史版本签名的全部受保护路径，不整块克隆大附件内容
// 入参: ctx 取消上下文, r 包阅读器, baseZip 底包归档, encSource 加密按需解密源, overlay 覆盖层, runtime 共享运行时, options 既有签名的验证选项
// 返回: map[string]bool 不可改写的包内路径集合, error 读取或验签错误
func signatureWriteProtectedNames(ctx context.Context, r *Reader, baseZip *zip.Reader, encSource *encryptedPackageSource, overlay map[string][]byte, runtime *Runtime, options []SignatureVerifyOption) (map[string]bool, error) {
	protected := make(map[string]bool)
	retain := func(view *Reader, name string) error {
		clean := cleanPackagePath(name)
		actual := view.resolvePackagePath(clean)
		if protected[clean] && protected[actual] {
			return nil
		}
		if !view.hasPackageFile(actual) {
			return fmt.Errorf("signature file not found: %s", name)
		}
		protected[clean] = true
		protected[actual] = true
		if strings.EqualFold(clean, "OFD.xml") {
			protected["OFD.xml"] = true
		}
		return nil
	}
	collectView := func(view *Reader, index int, protectList bool) error {
		defer view.releaseZipScratch()
		if err := view.initRootContext(ctx); err != nil {
			return err
		}
		doc, err := view.docStructureContext(ctx)
		if err != nil {
			return err
		}
		if doc.Signatures == "" {
			return nil
		}
		listPath := cleanPackagePath(view.ResPath(doc.Signatures))
		if !validPackagePath(listPath) {
			return fmt.Errorf("invalid signature list path: %s", doc.Signatures)
		}
		listData, err := view.readFileViewContext(ctx, listPath)
		if err != nil {
			return err
		}
		var list Signatures
		if err := xml.Unmarshal(listData, &list); err != nil {
			return err
		}
		entries, err := view.viewSignatureEntries(ctx, listPath, list)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		verifyOpts := signatureVerifyOptions{}
		for _, opt := range options {
			if opt != nil {
				opt(&verifyOpts)
			}
		}
		if verifyOpts.digestCache == nil {
			verifyOpts.digestCache = make(map[[2]string][]byte)
		}
		if verifyOpts.sigFileCache == nil {
			verifyOpts.sigFileCache = make(map[string]*SignatureFile)
		}
		verifyOpts.DocIndex, verifyOpts.DocRoot = index, view.documentRoot
		if view.versionInfo != nil {
			verifyOpts.VersionID = view.versionInfo.ID
		}
		reports := make([]SignatureVerifyReport, 0, len(entries))
		for _, sigRef := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			reports = append(reports, view.verifySignature(ctx, listPath, &list, sigRef, &verifyOpts))
		}
		if protectList {
			if err := retain(view, listPath); err != nil {
				return err
			}
		}
		for _, report := range reports {
			if !report.Valid && !signatureImportedEvidenceValid(report) {
				return fmt.Errorf("cannot preserve document %d signature %s: %s", index, report.ID, signatureVerifyReportReason(report))
			}
			sigPath := signatureRefPath(listPath, report.BaseLoc)
			if !validPackagePath(sigPath) {
				return fmt.Errorf("invalid signature path: %s", report.BaseLoc)
			}
			sigData, err := view.readFileViewContext(ctx, sigPath)
			if err != nil {
				return err
			}
			file, err := parseSignatureFile(sigData)
			if err != nil {
				return err
			}
			names := []string{sigPath}
			if valPath := signatureRefPath(sigPath, file.SignedValue); validPackagePath(valPath) {
				names = append(names, valPath)
			}
			if file.SignedInfo.Seal.BaseLoc != "" {
				if sPath := signatureRefPath(sigPath, file.SignedInfo.Seal.BaseLoc); validPackagePath(sPath) {
					names = append(names, sPath)
				}
			}
			for _, ref := range report.References {
				names = append(names, ref.Path)
			}
			for _, name := range names {
				if err := retain(view, name); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for index, body := range r.ofd.DocBody {
		if body.Signatures == "" {
			continue
		}
		if index == r.documentIndex {
			if !body.versioned {
				continue
			}
			if r.versionInfo != nil && body.DocRoot != "" {
				mainView := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: new(string), runtime: runtime, compatibility: r.compatibility}
				if err := collectView(mainView, index, false); err != nil {
					return nil, err
				}
			}
			versions, err := r.DocumentVersionsContext(ctx)
			if err != nil {
				return nil, err
			}
			for _, version := range versions {
				if r.versionInfo != nil && version.ID == r.versionInfo.ID {
					continue
				}
				versionID := version.ID
				verView := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: &versionID, runtime: runtime, compatibility: r.compatibility}
				if err := collectView(verView, index, false); err != nil {
					return nil, err
				}
			}
			continue
		}
		if body.DocRoot != "" {
			mainView := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: new(string), runtime: runtime, compatibility: r.compatibility}
			if err := collectView(mainView, index, true); err != nil {
				return nil, err
			}
		}
		if body.versioned {
			baseView := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, runtime: runtime, compatibility: r.compatibility}
			if err := baseView.initRootContext(ctx); err != nil {
				baseView.releaseZipScratch()
				return nil, err
			}
			versions, err := baseView.DocumentVersionsContext(ctx)
			baseView.releaseZipScratch()
			if err != nil {
				return nil, err
			}
			for _, version := range versions {
				versionID := version.ID
				verView := &Reader{zip: baseZip, encrypted: encSource, files: overlay, documentIndex: index, selectedVersion: &versionID, runtime: runtime, compatibility: r.compatibility}
				if err := collectView(verView, index, true); err != nil {
					return nil, err
				}
			}
		}
	}
	return protected, nil
}

// signatureWriteIDsInView 按各自XML文档作用域判重签章标识并递增全局编号，不修改文档图元编号
// 入参: ctx 取消上下文, list 签名列表, listPath 列表路径, view 包读取视图, docIndex 文档索引, stamps 外观
// 返回: string 签名标识, []SignatureStamp 外观, error 错误信息
func signatureWriteIDsInView(ctx context.Context, list *Signatures, listPath string, view *Reader, docIndex int, stamps []SignatureStamp) (string, []SignatureStamp, error) {
	var sequence signatureIDSequence
	sequence.observe(list.MaxSignID)
	addExisting := func(used map[string]bool, id string) error {
		if id == "" || used[id] {
			return fmt.Errorf("invalid or duplicate signature ID: %s", id)
		}
		used[id] = true
		sequence.observe(id)
		return nil
	}
	addNew := func(used map[string]bool, id string) error {
		if !ofdXMLIDValid(id) || used[id] {
			return fmt.Errorf("invalid or duplicate signature ID: %s", id)
		}
		used[id] = true
		sequence.observe(id)
		return nil
	}
	listUsed := make(map[string]bool, len(list.List))
	for _, ref := range list.List {
		if err := addExisting(listUsed, ref.ID); err != nil {
			return "", nil, err
		}
		sigLoc := signatureRefPath(listPath, ref.BaseLoc)
		if !validPackagePath(sigLoc) {
			return "", nil, fmt.Errorf("invalid signature path: %s", ref.BaseLoc)
		}
		sigData, err := view.readFileViewContext(ctx, sigLoc)
		if err != nil {
			return "", nil, err
		}
		file, err := parseSignatureFile(sigData)
		if err != nil {
			return "", nil, err
		}
		sigUsed := make(map[string]bool, len(file.SignedInfo.StampAnnot))
		for _, stamp := range file.SignedInfo.StampAnnot {
			if err := addExisting(sigUsed, stamp.ID); err != nil {
				return "", nil, err
			}
		}
	}
	if err := observeDocumentSignatureIDs(ctx, view, docIndex, listPath, &sequence); err != nil {
		return "", nil, err
	}
	newUsed := make(map[string]bool, len(stamps))
	for _, stamp := range stamps {
		if stamp.ID != "" {
			if err := addNew(newUsed, stamp.ID); err != nil {
				return "", nil, err
			}
		}
	}
	id, err := sequence.next()
	if err != nil {
		return "", nil, err
	}
	for i := range stamps {
		if stamps[i].ID == "" {
			stamps[i].ID, err = sequence.next()
			if err != nil {
				return "", nil, err
			}
		}
	}
	list.MaxSignID = "s" + strconv.FormatUint(uint64(sequence), 10)
	return id, stamps, nil
}

// observeDocumentSignatureIDs 观察同文档活动列表及其他版本独立签名列表中的标识上限，避免跨列表编号冲突
// 入参: ctx 取消上下文, r 阅读器, docIndex 文档索引, excludeList 需跳过的列表路径, seq 编号上限状态
// 返回: error 取消错误
func observeDocumentSignatureIDs(ctx context.Context, r *Reader, docIndex int, excludeList string, seq *signatureIDSequence) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.ofd == nil || docIndex < 0 || docIndex >= len(r.ofd.DocBody) {
		return nil
	}
	seen := make(map[string]bool)
	if clean := cleanPackagePath(excludeList); validPackagePath(clean) {
		seen[clean] = true
	}
	observeList := func(name string) error {
		clean := cleanPackagePath(name)
		if !validPackagePath(clean) || clean == "OFD.xml" || seen[clean] || !strings.EqualFold(path.Ext(clean), ".xml") {
			return nil
		}
		seen[clean] = true
		raw, err := r.readFileViewContext(ctx, clean)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		var cand struct {
			XMLName xml.Name `xml:"Signatures"`
			Signatures
		}
		if xml.Unmarshal(raw, &cand) != nil || cand.XMLName.Local != "Signatures" || classifyOFDNamespace(cand.XMLName.Space) == ofdXMLUnknown {
			return nil
		}
		seq.observe(cand.MaxSignID)
		for _, ref := range cand.List {
			if err := ctx.Err(); err != nil {
				return err
			}
			seq.observe(ref.ID)
			sigLoc := cleanPackagePath(signatureRefPath(clean, ref.BaseLoc))
			if !validPackagePath(sigLoc) {
				continue
			}
			sigData, sigErr := r.readFileViewContext(ctx, sigLoc)
			if sigErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			file, parseErr := parseSignatureFile(sigData)
			if parseErr != nil {
				continue
			}
			for _, stamp := range file.SignedInfo.StampAnnot {
				seq.observe(stamp.ID)
			}
		}
		return nil
	}
	body := r.ofd.DocBody[docIndex]
	if body.Signatures != "" {
		if err := observeList(resolveResourcePath("OFD.xml", "", body.Signatures)); err != nil {
			return err
		}
	}
	if body.versioned {
		var versions []DocumentVersionInfo
		var err error
		if docIndex == r.documentIndex {
			versions, err = r.DocumentVersionsContext(ctx)
		} else {
			view := r.deriveView(nil, docIndex, nil)
			view.fileIndex, view.fileNames, view.ofd = r.fileIndex, r.fileNames, r.ofd
			versions, err = view.DocumentVersionsContext(ctx)
			view.releaseZipScratch()
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		for _, ver := range versions {
			for _, file := range ver.Files {
				if err := observeList(file.Location); err != nil {
					return err
				}
			}
		}
	}
	return ctx.Err()
}

// pathInAnyDir 判断包内路径是否位于目录集合中的任一目录之下
// 入参: name 规范化包内路径, dirs 目录集合
// 返回: bool 是否命中目录集合
func pathInAnyDir(name string, dirs map[string]bool) bool {
	for dir := range dirs {
		if dir != "" && dir != "." && strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

// signatureEvidencePath 判断包内路径是否位于ImportPages生成的原始签名凭据目录
// 入参: name 包内路径
// 返回: bool 是否原始签名凭据路径
func signatureEvidencePath(name string) bool {
	clean := cleanPackagePath(name)
	return validPackagePath(clean) && (strings.HasPrefix(clean, "Signs/Signed/") || strings.Contains(clean, "/Signs/Signed/"))
}

// signatureImportedEvidenceValid 判断签名报告是否为原始凭据与密码学校验均有效的导入迁移签章
// 入参: report 签名验证报告
// 返回: bool 是否有效的导入迁移签章
func signatureImportedEvidenceValid(report SignatureVerifyReport) bool {
	if report.Error != "" || report.StampPositionError != "" || !report.DigestOK || len(report.References) == 0 || !referencesOK(report.References) ||
		report.CoverageChecked && !report.CoverageOK ||
		!report.DataHashChecked || report.DataHashOK ||
		!report.SignedValueChecked || !report.SignedValueOK ||
		!report.SealChecked || !report.SealOK || report.SealMatchChecked && !report.SealMatchOK ||
		!report.CertChecked || !report.CertOK || !report.certificatePolicyOK() {
		return false
	}
	for _, ref := range report.References {
		if !signatureEvidencePath(ref.Path) {
			return false
		}
	}
	return true
}

// signatureWriteXML 编码带OFD命名空间的签名文件
// 入参: name 根节点名称, value 内容
// 返回: []byte XML, error 错误信息
func signatureWriteXML(name string, value any) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(xml.Header)
	err := xml.NewEncoder(&out).EncodeElement(value, xml.StartElement{Name: xml.Name{Space: ofdNamespace2016, Local: name}})
	return out.Bytes(), err
}

// signatureWriteAvailableInView 在底包与覆盖层中分配不冲突的可用路径
// 入参: view 底包读取器, overlay 覆盖层, name 候选路径
// 返回: string 可用路径
func signatureWriteAvailableInView(view *Reader, overlay map[string][]byte, name string) string {
	original := name
	ignoreCase := view != nil && view.compatibility.IgnorePathCase
	for i := 1; ; i++ {
		clean := cleanPackagePath(name)
		_, inOverlay := overlay[clean]
		if !inOverlay && ignoreCase {
			for existing := range overlay {
				if strings.EqualFold(cleanPackagePath(existing), clean) {
					inOverlay = true
					break
				}
			}
		}
		occupied := inOverlay
		if !occupied && view != nil {
			occupied = view.hasPackageFile(clean)
		}
		if !occupied {
			return clean
		}
		name = path.Join(path.Dir(original), strconv.Itoa(i)+"_"+path.Base(original))
	}
}

// signatureWriteZIPOverlayTo 写出已回验包内容，对未修改ZIP源条目采用OpenRaw与CreateRaw原样直通
// 入参: ctx 取消上下文, writer 目标写入器, baseZip 只读底包, encSource 加密只读源, overlay 增量覆盖层, removed 已删除条目集合, compression 压缩选项, entryLimit 单条目解压字节上限
// 返回: error 写出或取消错误
func signatureWriteZIPOverlayTo(ctx context.Context, writer io.Writer, baseZip *zip.Reader, encSource *encryptedPackageSource, overlay map[string][]byte, removed map[string]bool, compression CompressionOptions, entryLimit int64) error {
	all := make(map[string]*zip.File)
	namesSet := make(map[string]bool, len(overlay))
	if baseZip != nil {
		for _, zf := range baseZip.File {
			if zf.FileInfo().IsDir() {
				continue
			}
			clean := cleanPackagePath(zf.Name)
			if removed[clean] {
				continue
			}
			all[clean] = zf
			namesSet[clean] = true
		}
	} else if encSource != nil {
		for _, name := range encSource.names() {
			if !removed[name] {
				namesSet[name] = true
			}
		}
	}
	for name := range overlay {
		clean := cleanPackagePath(name)
		if !removed[clean] {
			namesSet[clean] = true
		}
	}
	names := slices.Sorted(maps.Keys(namesSet))
	buffered, bw := wrapBufferedOutput(writer)
	w := zip.NewWriter(buffered)
	configureArchive(w, compression)
	var copyBuf []byte
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if data, changed := overlay[name]; changed {
			method := uint16(zip.Deflate)
			if isPrecompressedOutputData(name, data) {
				method = zip.Store
			}
			f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx}); err != nil {
				return err
			}
			continue
		}
		if zf, ok := all[name]; ok {
			if compression.Mode == CompressionUnchanged {
				rawReader, err := zf.OpenRaw()
				if err != nil {
					return err
				}
				fh := zf.FileHeader
				fh.Name = name
				fh.Comment = ""
				fh.Flags &^= 0x800
				fh.NonUTF8 = false
				prepareOutputHeader(&fh, zf.Method, zf.UncompressedSize64, zf.CompressedSize64, zf.CRC32)
				rawWriter, err := w.CreateRaw(&fh)
				if err != nil {
					return err
				}
				if copyBuf == nil {
					copyBuf = make([]byte, 64<<10)
				}
				if _, err := io.CopyBuffer(rawWriter, imageInput{ReadCloser: io.NopCloser(rawReader), ctx: ctx}, copyBuf); err != nil {
					return err
				}
				continue
			}
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			if entryLimit > 0 {
				rc = &limitedEntryReader{ReadCloser: rc, name: name, remaining: entryLimit, limit: entryLimit}
			}
			f, err := w.Create(name)
			if err != nil {
				_ = rc.Close()
				return err
			}
			if copyBuf == nil {
				copyBuf = make([]byte, 64<<10)
			}
			_, copyErr := io.CopyBuffer(f, imageInput{ReadCloser: rc, ctx: ctx}, copyBuf)
			closeErr := rc.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			continue
		}
		if encSource != nil && encSource.has(name) {
			rc, err := encSource.open(name)
			if err != nil {
				return err
			}
			method := uint16(zip.Deflate)
			if isPrecompressedOutputExt(name) {
				method = zip.Store
			}
			f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
			if err != nil {
				_ = rc.Close()
				return err
			}
			if copyBuf == nil {
				copyBuf = make([]byte, 64<<10)
			}
			_, copyErr := io.CopyBuffer(f, imageInput{ReadCloser: rc, ctx: ctx}, copyBuf)
			closeErr := rc.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			continue
		}
		return fmt.Errorf("missing package file: %s", name)
	}
	if err := w.Close(); err != nil {
		return err
	}
	if bw != nil {
		if err := bw.Flush(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// parseOccupiedSignDirNumber 从包内路径提取已占用的Sign_N目录正整数编号
// 入参: name 包内路径, listDir 签名列表所在目录, ignoreCase 是否忽略路径大小写
// 返回: int 目录正整数编号, bool 是否命中Sign_N目录
func parseOccupiedSignDirNumber(name, listDir string, ignoreCase bool) (int, bool) {
	rel := name
	if listDir != "" && listDir != "." {
		prefixLen := len(listDir)
		if len(rel) <= prefixLen || rel[prefixLen] != '/' {
			return 0, false
		}
		if ignoreCase {
			if !strings.EqualFold(rel[:prefixLen], listDir) {
				return 0, false
			}
		} else if rel[:prefixLen] != listDir {
			return 0, false
		}
		rel = rel[prefixLen+1:]
	}
	if slash := strings.IndexByte(rel, '/'); slash >= 0 {
		rel = rel[:slash]
	}
	if len(rel) <= 5 {
		return 0, false
	}
	if ignoreCase {
		if !strings.EqualFold(rel[:5], "Sign_") {
			return 0, false
		}
	} else if rel[:5] != "Sign_" {
		return 0, false
	}
	digits := rel[5:]
	if digits[0] < '1' || digits[0] > '9' {
		return 0, false
	}
	n := 0
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if n > (math.MaxInt-int(c-'0'))/10 {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// isSignatureListFile 流式探测首标签判断包内路径是否指向标准OFD签名列表XML文件
// 入参: ctx 取消上下文, name 包内路径
// 返回: bool 是否签名列表文件, error 取消错误
func (r *Reader) isSignatureListFile(ctx context.Context, name string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	clean := cleanPackagePath(name)
	if !validPackagePath(clean) || clean == "OFD.xml" || !strings.EqualFold(path.Ext(clean), ".xml") {
		return false, nil
	}
	rootName, ok, err := r.probeRootElementContext(ctx, clean)
	if err != nil {
		return false, err
	}
	if !ok || rootName.Local != "Signatures" || classifyOFDNamespace(rootName.Space) == ofdXMLUnknown {
		return false, ctx.Err()
	}
	raw, err := r.readFileViewContext(ctx, clean)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	var sigList struct {
		XMLName xml.Name `xml:"Signatures"`
	}
	if err := xml.Unmarshal(raw, &sigList); err != nil || sigList.XMLName.Local != "Signatures" || classifyOFDNamespace(sigList.XMLName.Space) == ofdXMLUnknown {
		return false, ctx.Err()
	}
	return true, ctx.Err()
}

// mergeActiveListUnscopedSignatures 在覆写OFD活动入口前并入原活动列表中仍由同文档其他版本或主入口依赖的保留签名
// 入参: ctx 取消上下文, activeListPath 原活动签名列表路径, currentListPath 当前隔离前列表路径, target 目标新签名列表
// 返回: []string 并入的签名标识列表, error 读取、冲突或取消错误
func (r *Reader) mergeActiveListUnscopedSignatures(ctx context.Context, activeListPath, currentListPath string, target *Signatures) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := r.readFileViewContext(ctx, activeListPath)
	if err != nil {
		return nil, err
	}
	var activeList Signatures
	if err := xml.Unmarshal(data, &activeList); err != nil {
		return nil, err
	}
	if len(activeList.List) == 0 {
		return nil, nil
	}
	excludeID := ""
	if r.versionInfo != nil {
		excludeID = r.versionInfo.ID
	}
	_, needed, err := r.versionSignatureListBackupSets(ctx, activeListPath, path.Dir(cleanPackagePath(currentListPath)), excludeID)
	if err != nil {
		return nil, err
	}
	primaryKeys, err := r.primaryActiveListSignatureKeys(ctx, activeListPath, activeList)
	if err != nil {
		return nil, err
	}
	if len(needed) == 0 && len(primaryKeys) == 0 {
		return nil, nil
	}
	existing := make(map[string]string, len(target.List))
	for _, entry := range target.List {
		existing[entry.ID] = cleanPackagePath(signatureRefPath(currentListPath, entry.BaseLoc))
	}
	var mergedIDs []string
	for _, entry := range activeList.List {
		sigPath := cleanPackagePath(signatureRefPath(activeListPath, entry.BaseLoc))
		key := [2]string{entry.ID, sigPath}
		if !validPackagePath(sigPath) || !needed[key] && !primaryKeys[key] {
			continue
		}
		if prevPath, exists := existing[entry.ID]; exists {
			if prevPath == sigPath {
				continue
			}
			return nil, fmt.Errorf("%w: signature ID %s conflicts with active list", ErrSignatureDependency, entry.ID)
		}
		entry.BaseLoc = "/" + sigPath
		target.List = append(target.List, entry)
		existing[entry.ID] = sigPath
		mergedIDs = append(mergedIDs, entry.ID)
	}
	return mergedIDs, ctx.Err()
}

// otherDocumentSignatureScope 收集多文档包中除当前文档外其他文档及其全部版本的根路径、文件与目录集合
// 入参: ctx 取消上下文, cleanList 规范化签名列表路径
// 返回: map[string]bool 他文档根路径, map[string]bool 他文档文件集合, map[string]bool 他文档目录集合, bool 列表是否被他文档共享, error 读取或取消错误
func (r *Reader) otherDocumentSignatureScope(ctx context.Context, cleanList string) (map[string]bool, map[string]bool, map[string]bool, bool, error) {
	otherRoots := make(map[string]bool)
	otherFiles := make(map[string]bool)
	otherDirs := make(map[string]bool)
	listSharedWithOtherDoc := false
	for docIdx, otherBody := range r.ofd.DocBody {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, false, err
		}
		if docIdx == r.documentIndex {
			continue
		}
		if otherBody.Signatures != "" && cleanPackagePath(resolveResourcePath("OFD.xml", "", otherBody.Signatures)) == cleanList {
			listSharedWithOtherDoc = true
		}
		if cover := strings.TrimSpace(otherBody.DocInfo.Cover); cover != "" {
			if coverPath := cleanPackagePath(resolveResourcePath("OFD.xml", "", cover)); validPackagePath(coverPath) {
				otherFiles[coverPath] = true
			}
		}
		var roots []string
		if strings.TrimSpace(otherBody.DocRoot) != "" {
			if root := cleanPackagePath(resolveResourcePath("OFD.xml", "", otherBody.DocRoot)); validPackagePath(root) {
				roots = append(roots, root)
				otherRoots[root] = true
				otherFiles[root] = true
			}
		}
		if otherBody.versioned {
			versions, verErr := r.documentVersionsForIndex(ctx, docIdx)
			if verErr != nil {
				if ctx.Err() != nil {
					return nil, nil, nil, false, ctx.Err()
				}
			} else {
				for _, ver := range versions {
					if loc := cleanPackagePath(ver.Location); validPackagePath(loc) {
						otherRoots[loc] = true
						otherFiles[loc] = true
					}
					if dr := cleanPackagePath(ver.DocRoot); validPackagePath(dr) {
						roots = append(roots, dr)
						otherRoots[dr] = true
						otherFiles[dr] = true
					}
					for _, vf := range ver.Files {
						if loc := cleanPackagePath(vf.Location); validPackagePath(loc) {
							if loc == cleanList {
								listSharedWithOtherDoc = true
							} else {
								otherFiles[loc] = true
							}
						}
					}
				}
			}
		}
		for _, root := range roots {
			if dir := path.Dir(root); dir != "" && dir != "." {
				otherDirs[dir] = true
			}
			deps, _, depErr := r.versionDependencies(ctx, root, nil, nil)
			if depErr != nil {
				if ctx.Err() != nil {
					return nil, nil, nil, false, ctx.Err()
				}
				continue
			}
			for dep := range deps {
				if clean := cleanPackagePath(dep); validPackagePath(clean) {
					otherFiles[clean] = true
				}
			}
		}
	}
	return otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc, ctx.Err()
}

// signatureListSharedWithOtherDoc 判断指定签名列表是否被当前文档之外的其他文档共享引用
// 入参: ctx 取消上下文, listPath 规范化签名列表路径
// 返回: bool 是否被他文档共享, error 读取或取消错误
func (r *Reader) signatureListSharedWithOtherDoc(ctx context.Context, listPath string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r == nil || r.ofd == nil || len(r.ofd.DocBody) <= 1 || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return false, nil
	}
	cleanList := cleanPackagePath(listPath)
	if !validPackagePath(cleanList) {
		return false, nil
	}
	var otherIndexes []int
	for docIdx, body := range r.ofd.DocBody {
		if docIdx == r.documentIndex {
			continue
		}
		if body.Signatures != "" && cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures)) == cleanList {
			return true, nil
		}
		otherIndexes = append(otherIndexes, docIdx)
	}
	if len(otherIndexes) != 0 {
		otherFiles, err := r.documentFiles(ctx, otherIndexes...)
		if err != nil {
			return false, err
		}
		if otherFiles[cleanList] {
			return true, nil
		}
	}
	return false, ctx.Err()
}

// currentDocumentSignatureKeys 筛选多文档共享或含他文档残留条目的签名列表中归属当前文档任一视图的签名键
// 入参: ctx 取消上下文, listPath 签名列表路径, list 签名列表
// 返回: map[[2]string]bool 归属当前文档的签名键集合, bool 是否需要按文档过滤, error 读取或取消错误
func (r *Reader) currentDocumentSignatureKeys(ctx context.Context, listPath string, list Signatures) (map[[2]string]bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r == nil || r.ofd == nil || len(r.ofd.DocBody) <= 1 || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return nil, false, nil
	}
	cleanList := cleanPackagePath(listPath)
	if !validPackagePath(cleanList) {
		return nil, false, nil
	}
	otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc, err := r.otherDocumentSignatureScope(ctx, cleanList)
	if err != nil {
		return nil, false, err
	}
	if len(list.List) == 0 {
		if !listSharedWithOtherDoc {
			return nil, false, nil
		}
		return make(map[[2]string]bool), true, nil
	}
	body := r.ofd.DocBody[r.documentIndex]
	docRoots := make(map[string]bool)
	docFiles := make(map[string]bool)
	docDirs := make(map[string]bool)
	explicitSigs := make(map[string]bool)
	if cover := strings.TrimSpace(body.DocInfo.Cover); cover != "" {
		if coverPath := cleanPackagePath(resolveResourcePath("OFD.xml", "", cover)); validPackagePath(coverPath) {
			docFiles[coverPath] = true
		}
	}
	var roots []string
	if strings.TrimSpace(body.DocRoot) != "" {
		if root := cleanPackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot)); validPackagePath(root) {
			roots = append(roots, root)
			docRoots[root] = true
			docFiles[root] = true
		}
	}
	if body.versioned {
		versions, verErr := r.DocumentVersionsContext(ctx)
		if verErr != nil {
			return nil, false, verErr
		}
		listSigPaths := make(map[string]bool, len(list.List))
		for _, entry := range list.List {
			if p := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc)); validPackagePath(p) {
				listSigPaths[p] = true
			}
		}
		for _, ver := range versions {
			if loc := cleanPackagePath(ver.Location); validPackagePath(loc) {
				docRoots[loc] = true
				docFiles[loc] = true
			}
			if dr := cleanPackagePath(ver.DocRoot); validPackagePath(dr) {
				roots = append(roots, dr)
				docRoots[dr] = true
				docFiles[dr] = true
			}
			for _, vf := range ver.Files {
				loc := cleanPackagePath(vf.Location)
				if !validPackagePath(loc) || loc == cleanList {
					continue
				}
				docFiles[loc] = true
				if listSigPaths[loc] {
					explicitSigs[loc] = true
				}
			}
		}
	}
	for _, root := range roots {
		if dir := path.Dir(root); dir != "" && dir != "." {
			docDirs[dir] = true
		}
		deps, _, depErr := r.versionDependencies(ctx, root, nil, nil)
		if depErr != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			continue
		}
		for dep := range deps {
			if clean := cleanPackagePath(dep); validPackagePath(clean) {
				docFiles[clean] = true
			}
		}
	}
	keys := make(map[[2]string]bool, len(list.List))
	excluded := false
	for _, entry := range list.List {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		if explicitSigs[sigPath] || r.activeEntryBelongsToScope(ctx, cleanList, sigPath, docRoots, docDirs, docFiles, otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc) {
			keys[[2]string{entry.ID, sigPath}] = true
		} else {
			excluded = true
		}
	}
	if !listSharedWithOtherDoc && !excluded {
		return nil, false, ctx.Err()
	}
	return keys, true, ctx.Err()
}

// documentUsesSignatureList 判断指定文档或其具名版本是否引用了指定签名列表
// 入参: ctx 取消上下文, docIdx 文档索引, cleanList 规范化签名列表路径
// 返回: bool 是否引用该签名列表, error 读取或取消错误
func (r *Reader) documentUsesSignatureList(ctx context.Context, docIdx int, cleanList string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r == nil || r.ofd == nil || docIdx < 0 || docIdx >= len(r.ofd.DocBody) || !validPackagePath(cleanList) {
		return false, nil
	}
	body := r.ofd.DocBody[docIdx]
	if body.Signatures != "" && cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures)) == cleanList {
		return true, nil
	}
	if body.versioned {
		versions, err := r.documentVersionsForIndex(ctx, docIdx)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		for _, ver := range versions {
			for _, vf := range ver.Files {
				if cleanPackagePath(vf.Location) == cleanList {
					return true, nil
				}
			}
		}
	}
	return false, ctx.Err()
}

// isSmallestDocSharingSignatureList 判断当前文档是否为共享指定签名列表的最小文档索引文档
// 入参: ctx 取消上下文, cleanList 规范化签名列表路径
// 返回: bool 是否为最小文档索引
func (r *Reader) isSmallestDocSharingSignatureList(ctx context.Context, cleanList string) bool {
	if r == nil || r.ofd == nil || r.documentIndex <= 0 {
		return true
	}
	for docIdx := range r.documentIndex {
		uses, err := r.documentUsesSignatureList(ctx, docIdx, cleanList)
		if err != nil || uses {
			return false
		}
	}
	return true
}

// documentSignatureReferences 收集指定文档集合（含具名版本独立签名列表）归属签名的保护文件集与摘要引用集
// 入参: ctx 取消上下文, docIndexes 待扫描文档索引列表, strict 是否严格校验活动签名列表及签名文件
// 返回: map[string]bool 受保护文件（含签名列表、owned与refs）, map[string]bool 签名摘要引用路径集合, error 读取或取消错误
func (r *Reader) documentSignatureReferences(ctx context.Context, docIndexes []int, strict bool) (map[string]bool, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	protected := make(map[string]bool)
	digestRefs := make(map[string]bool)
	if r == nil || r.ofd == nil || len(docIndexes) == 0 {
		return protected, digestRefs, nil
	}
	type seenKey struct {
		docIdx int
		path   string
	}
	seen := make(map[seenKey]bool)
	for _, docIdx := range docIndexes {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if docIdx < 0 || docIdx >= len(r.ofd.DocBody) {
			continue
		}
		if err := func() error {
			body := r.ofd.DocBody[docIdx]
			docView := r.deriveView(nil, docIdx, nil)
			defer docView.releaseZipScratch()
			docView.fileIndex, docView.fileNames, docView.ofd = r.fileIndex, r.fileNames, r.ofd
			scanList := func(rawPath string, strictList bool) error {
				clean := cleanPackagePath(rawPath)
				if !validPackagePath(clean) {
					if strictList {
						return fmt.Errorf("invalid signatures path: %s", rawPath)
					}
					return nil
				}
				key := seenKey{docIdx: docIdx, path: clean}
				if seen[key] {
					return nil
				}
				seen[key] = true
				data, err := r.readFileViewContext(ctx, clean)
				if err != nil {
					if strictList || ctx.Err() != nil {
						return err
					}
					return nil
				}
				var list Signatures
				if strictList {
					if err := xml.Unmarshal(data, &list); err != nil {
						return err
					}
				} else {
					var probe struct {
						XMLName xml.Name `xml:"Signatures"`
						Signatures
					}
					if xml.Unmarshal(data, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
						return nil
					}
					list = probe.Signatures
				}
				protected[clean] = true
				keepKeys, scoped, err := docView.currentDocumentSignatureKeys(ctx, clean, list)
				if err != nil {
					return err
				}
				for _, entry := range list.List {
					if err := ctx.Err(); err != nil {
						return err
					}
					sigLoc := cleanPackagePath(signatureRefPath(clean, entry.BaseLoc))
					if !validPackagePath(sigLoc) {
						if strictList {
							return fmt.Errorf("invalid signature path: %s", entry.BaseLoc)
						}
						continue
					}
					if scoped && !keepKeys[[2]string{entry.ID, sigLoc}] {
						continue
					}
					owned, refs, sigErr := r.signatureRemovalFiles(ctx, sigLoc)
					if sigErr != nil {
						if strictList || ctx.Err() != nil {
							return sigErr
						}
						continue
					}
					maps.Copy(protected, owned)
					maps.Copy(protected, refs)
					maps.Copy(digestRefs, refs)
				}
				return nil
			}
			if strings.TrimSpace(body.Signatures) != "" {
				if err := scanList(resolveResourcePath("OFD.xml", "", body.Signatures), strict); err != nil {
					return err
				}
			}
			if body.versioned {
				versions, err := r.documentVersionsForIndex(ctx, docIdx)
				if err != nil {
					if strict || ctx.Err() != nil {
						return err
					}
					return nil
				}
				for _, ver := range versions {
					for _, vf := range ver.Files {
						if err := ctx.Err(); err != nil {
							return err
						}
						loc := cleanPackagePath(vf.Location)
						if validPackagePath(loc) && loc != "OFD.xml" && strings.EqualFold(path.Ext(loc), ".xml") {
							if err := scanList(loc, false); err != nil {
								return err
							}
						}
					}
				}
			}
			return nil
		}(); err != nil {
			return nil, nil, err
		}
	}
	return protected, digestRefs, ctx.Err()
}

// sameDocRetainedListKeys 收集分叉脱钩后同文档中仍留在原共享列表上的其他视图签名键
// 入参: ctx 取消上下文, listPath 原签名列表路径, list 原签名列表, skipCurrentVersion 是否跳过当前具名版本, detachedOFD 当前文档OFD入口是否已迁离原列表
// 返回: map[[2]string]bool 仍需保留在原列表中的同文档签名键, error 读取或取消错误
func (r *Reader) sameDocRetainedListKeys(ctx context.Context, listPath string, list Signatures, skipCurrentVersion, detachedOFD bool) (map[[2]string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.ofd == nil || !r.currentVersioned() || len(list.List) == 0 {
		return nil, nil
	}
	cleanList := cleanPackagePath(listPath)
	keep := make(map[[2]string]bool)
	body := r.ofd.DocBody[r.documentIndex]
	bodySigPath := ""
	if strings.TrimSpace(body.Signatures) != "" {
		bodySigPath = cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures))
	}
	if !detachedOFD && strings.TrimSpace(body.DocRoot) != "" && bodySigPath == cleanList {
		if r.versionInfo != nil {
			primaryKeys, err := r.primaryActiveListSignatureKeys(ctx, cleanList, list)
			if err != nil {
				return nil, err
			}
			maps.Copy(keep, primaryKeys)
		} else {
			primaryEntries, err := r.viewSignatureEntries(ctx, cleanList, list)
			if err != nil {
				return nil, err
			}
			for _, entry := range primaryEntries {
				if sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc)); validPackagePath(sigPath) {
					keep[[2]string{entry.ID, sigPath}] = true
				}
			}
		}
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, err
	}
	for i := range versions {
		ver := versions[i]
		if skipCurrentVersion && r.versionInfo != nil && ver.ID == r.versionInfo.ID {
			continue
		}
		usesList := false
		for _, vf := range ver.Files {
			if cleanPackagePath(vf.Location) == cleanList {
				usesList = true
				break
			}
		}
		if !usesList {
			continue
		}
		verView := r.detachedCopy()
		verView.versionInfo = &ver
		verView.documentRoot = ver.DocRoot
		verView.doc = nil
		verEntries, verErr := verView.viewSignatureEntries(ctx, cleanList, list)
		verView.releaseZipScratch()
		if verErr != nil {
			return nil, verErr
		}
		for _, entry := range verEntries {
			if sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc)); validPackagePath(sigPath) {
				keep[[2]string{entry.ID, sigPath}] = true
			}
		}
	}
	if len(keep) == 0 {
		return nil, ctx.Err()
	}
	return keep, ctx.Err()
}

// pruneDetachedSharedSignatureList 在文档从共享签名列表脱钩后原地剔除仅归属该文档的专属签名条目
// 入参: ctx 取消上下文, listPath 原共享签名列表路径, listData 原列表XML字节, detachedDocIndex 脱钩文档索引, keepSameDocKeys 原列表仍需保留的同文档签名键，可为nil
// 返回: []byte 清理后的列表XML，无需改动时为nil, error 读取、解析或取消错误
func (r *Reader) pruneDetachedSharedSignatureList(ctx context.Context, listPath string, listData []byte, detachedDocIndex int, keepSameDocKeys map[[2]string]bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.ofd == nil || len(r.ofd.DocBody) <= 1 || detachedDocIndex < 0 || detachedDocIndex >= len(r.ofd.DocBody) {
		return nil, nil
	}
	cleanList := cleanPackagePath(listPath)
	if !validPackagePath(cleanList) {
		return nil, nil
	}
	var list Signatures
	if err := xml.Unmarshal(listData, &list); err != nil || len(list.List) == 0 {
		return nil, nil
	}
	otherDocKeepKeys := make(map[[2]string]bool)
	hasOtherUser := false
	for docIdx := range r.ofd.DocBody {
		if docIdx == detachedDocIndex {
			continue
		}
		uses, err := r.documentUsesSignatureList(ctx, docIdx, cleanList)
		if err != nil {
			return nil, err
		}
		if !uses {
			continue
		}
		hasOtherUser = true
		otherView := r.deriveView(nil, docIdx, nil)
		otherView.fileIndex, otherView.fileNames, otherView.ofd = r.fileIndex, r.fileNames, r.ofd
		keys, scoped, err := otherView.currentDocumentSignatureKeys(ctx, cleanList, list)
		otherView.releaseZipScratch()
		if err != nil {
			return nil, err
		}
		if !scoped {
			return nil, nil
		}
		maps.Copy(otherDocKeepKeys, keys)
	}
	if !hasOtherUser {
		return nil, nil
	}
	detachedView := r.deriveView(nil, detachedDocIndex, nil)
	defer detachedView.releaseZipScratch()
	detachedView.fileIndex, detachedView.fileNames, detachedView.ofd = r.fileIndex, r.fileNames, r.ofd
	detachedKeys, detachedScoped, err := detachedView.currentDocumentSignatureKeys(ctx, cleanList, list)
	if err != nil {
		return nil, err
	}
	if !detachedScoped {
		return nil, nil
	}
	root, err := parseEditorXMLContext(ctx, listData)
	if err != nil {
		return nil, err
	}
	var patches []editorXMLPatch
	for _, node := range root.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigPath := cleanPackagePath(signatureRefPath(cleanList, node.attr("BaseLoc")))
		key := [2]string{node.attr("ID"), sigPath}
		if validPackagePath(sigPath) && detachedKeys[key] && !otherDocKeepKeys[key] && !keepSameDocKeys[key] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
		}
	}
	if len(patches) == 0 {
		return nil, nil
	}
	return editorPatchXML(listData, patches), ctx.Err()
}

// filterSignatureListXMLForCurrentDocument 在多文档共享列表分叉时剔除仅归属其他文档的签名节点
// 入参: ctx 取消上下文, listPath 原签名列表路径, data 列表XML字节
// 返回: []byte 过滤后的列表XML字节, error 解析或取消错误
func (r *Reader) filterSignatureListXMLForCurrentDocument(ctx context.Context, listPath string, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var list Signatures
	if err := xml.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	if len(list.List) == 0 {
		return data, nil
	}
	keepKeys, sharedWithOtherDoc, err := r.currentDocumentSignatureKeys(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	if !sharedWithOtherDoc {
		return data, nil
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	var patches []editorXMLPatch
	for _, node := range root.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigPath := cleanPackagePath(signatureRefPath(listPath, node.attr("BaseLoc")))
		if !validPackagePath(sigPath) || !keepKeys[[2]string{node.attr("ID"), sigPath}] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
		}
	}
	if len(patches) == 0 {
		return data, nil
	}
	return editorPatchXML(data, patches), ctx.Err()
}

// primaryActiveListSignatureKeys 筛选原活动列表中归属当前文档主入口且非其他文档的签名键
// 入参: ctx 取消上下文, activeListPath 原活动签名列表路径, activeList 原活动签名列表
// 返回: map[[2]string]bool 主入口签名键集合, error 读取或取消错误
func (r *Reader) primaryActiveListSignatureKeys(ctx context.Context, activeListPath string, activeList Signatures) (map[[2]string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.versionInfo == nil || r.ofd == nil || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return nil, nil
	}
	body := r.ofd.DocBody[r.documentIndex]
	if strings.TrimSpace(body.DocRoot) == "" {
		return nil, nil
	}
	mainDocRoot := cleanPackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot))
	if !validPackagePath(mainDocRoot) {
		return nil, nil
	}
	primaryEntries, _, err := r.splitPrimaryVersionSignatures(ctx, activeListPath, activeList)
	if err != nil {
		return nil, err
	}
	if len(primaryEntries) == 0 {
		return nil, nil
	}
	cleanList := cleanPackagePath(activeListPath)
	keys := make(map[[2]string]bool, len(primaryEntries))
	if len(r.ofd.DocBody) == 1 {
		for _, entry := range primaryEntries {
			sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc))
			if validPackagePath(sigPath) {
				keys[[2]string{entry.ID, sigPath}] = true
			}
		}
		return keys, ctx.Err()
	}
	mainDeps, _, err := r.versionDependencies(ctx, mainDocRoot, nil, nil)
	if err != nil {
		return nil, err
	}
	mainFiles := make(map[string]bool, len(mainDeps)+2)
	mainFiles[mainDocRoot] = true
	for name := range mainDeps {
		if clean := cleanPackagePath(name); validPackagePath(clean) {
			mainFiles[clean] = true
		}
	}
	if cover := strings.TrimSpace(body.DocInfo.Cover); cover != "" {
		if coverPath := cleanPackagePath(resolveResourcePath("OFD.xml", "", cover)); validPackagePath(coverPath) {
			mainFiles[coverPath] = true
		}
	}
	mainDir := path.Dir(mainDocRoot)
	otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc, err := r.otherDocumentSignatureScope(ctx, cleanList)
	if err != nil {
		return nil, err
	}
	for _, entry := range primaryEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		if r.activeEntryBelongsToPrimary(ctx, cleanList, sigPath, mainDocRoot, mainDir, mainFiles, otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc) {
			keys[[2]string{entry.ID, sigPath}] = true
		}
	}
	return keys, ctx.Err()
}

// activeEntryBelongsToPrimary 判断多文档包原活动列表中的非版本签名是否归属当前文档主入口
// 入参: ctx 取消上下文, cleanList 原活动列表路径, sigPath 签名描述路径, mainDocRoot 主入口根路径, mainDir 主入口目录, mainFiles 主入口文件集合, otherRoots 其他文档根路径集合, otherFiles 其他文档文件集合, otherDirs 其他文档目录集合, listSharedWithOtherDoc 原活动列表是否被其他文档共享
// 返回: bool 是否归属当前文档主入口
func (r *Reader) activeEntryBelongsToPrimary(ctx context.Context, cleanList, sigPath, mainDocRoot, mainDir string, mainFiles, otherRoots, otherFiles, otherDirs map[string]bool, listSharedWithOtherDoc bool) bool {
	scopeRoots := map[string]bool{mainDocRoot: true}
	var scopeDirs map[string]bool
	if mainDir != "" && mainDir != "." {
		scopeDirs = map[string]bool{mainDir: true}
	}
	return r.activeEntryBelongsToScope(ctx, cleanList, sigPath, scopeRoots, scopeDirs, mainFiles, otherRoots, otherFiles, otherDirs, listSharedWithOtherDoc)
}

// activeEntryBelongsToScope 按根路径、独占依赖、他文档独占依赖与共享依赖优先级判定多文档签名归属
// 入参: ctx 取消上下文, cleanList 原活动列表路径, sigPath 签名描述路径, scopeRoots 目标范围根路径集合, scopeDirs 目标范围目录集合, scopeFiles 目标范围文件集合, otherRoots 其他文档根路径集合, otherFiles 其他文档文件集合, otherDirs 其他文档目录集合, listSharedWithOtherDoc 列表是否被其他文档共享
// 返回: bool 是否归属目标范围
func (r *Reader) activeEntryBelongsToScope(ctx context.Context, cleanList, sigPath string, scopeRoots, scopeDirs, scopeFiles, otherRoots, otherFiles, otherDirs map[string]bool, listSharedWithOtherDoc bool) bool {
	fallbackClaim := func() bool {
		inScopeDir := pathInAnyDir(sigPath, scopeDirs)
		inOtherDir := pathInAnyDir(sigPath, otherDirs)
		if inScopeDir && !inOtherDir {
			return true
		}
		if inOtherDir && !inScopeDir {
			return false
		}
		if !listSharedWithOtherDoc {
			return true
		}
		return r.isSmallestDocSharingSignatureList(ctx, cleanList)
	}
	data, err := r.readFileViewContext(ctx, sigPath)
	if err != nil {
		return fallbackClaim()
	}
	sigFile, err := parseSignatureFile(data)
	if err != nil {
		return fallbackClaim()
	}
	ownValue := ""
	if sigFile.SignedValue != "" {
		if p := cleanPackagePath(signatureRefPath(sigPath, sigFile.SignedValue)); validPackagePath(p) {
			ownValue = p
		}
	}
	ownSeal := ""
	if sigFile.SignedInfo.Seal.BaseLoc != "" {
		if p := cleanPackagePath(signatureRefPath(sigPath, sigFile.SignedInfo.Seal.BaseLoc)); validPackagePath(p) {
			ownSeal = p
		}
	}
	hitsScopeRoot := false
	hitsScopeOnly := false
	hitsOtherRoot := false
	hitsOtherOnly := false
	hitsSharedDep := false
	for _, ref := range sigFile.SignedInfo.References.Reference {
		refPath := cleanPackagePath(signatureRefPath(sigPath, ref.FileRef))
		if !validPackagePath(refPath) || refPath == "OFD.xml" || refPath == cleanList || refPath == sigPath || refPath == ownValue || refPath == ownSeal {
			continue
		}
		if scopeRoots[refPath] {
			hitsScopeRoot = true
		}
		if otherRoots[refPath] {
			hitsOtherRoot = true
		}
		inScope := scopeFiles[refPath]
		inOther := otherFiles[refPath]
		if inScope && !inOther {
			hitsScopeOnly = true
		} else if inOther && !inScope {
			hitsOtherOnly = true
		} else if inScope && inOther {
			hitsSharedDep = true
		}
		if signatureEvidencePath(refPath) {
			inScopeDir := pathInAnyDir(refPath, scopeDirs)
			inOtherDir := pathInAnyDir(refPath, otherDirs)
			if inScopeDir && !inOtherDir {
				hitsScopeOnly = true
			} else if inOtherDir && !inScopeDir {
				hitsOtherOnly = true
			} else if inScopeDir && inOtherDir {
				hitsSharedDep = true
			}
		}
	}
	if hitsScopeRoot {
		return true
	}
	if hitsOtherRoot {
		return false
	}
	if hitsScopeOnly {
		return true
	}
	if hitsOtherOnly {
		return false
	}
	if hitsSharedDep {
		return true
	}
	return fallbackClaim()
}

// appendSignatureListProtectedFiles 收集独立签名列表中当前视图归属签名的自有文件与摘要保护路径
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, dst 目标保护路径集合
// 返回: error 读取、解析或取消错误
func (r *Reader) appendSignatureListProtectedFiles(ctx context.Context, listPath string, dst map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validPackagePath(listPath) {
		return fmt.Errorf("invalid signatures path: %s", listPath)
	}
	data, err := r.readFileViewContext(ctx, listPath)
	if err != nil {
		return err
	}
	var list Signatures
	if err := xml.Unmarshal(data, &list); err != nil {
		return err
	}
	dst[listPath] = true
	currentEntries, _, err := r.filterViewSignatures(ctx, listPath, list)
	if err != nil {
		return err
	}
	for _, entry := range currentEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		sigLoc := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
		if !validPackagePath(sigLoc) {
			return fmt.Errorf("invalid signature path: %s", entry.BaseLoc)
		}
		owned, refs, err := r.signatureRemovalFiles(ctx, sigLoc)
		if err != nil {
			return err
		}
		maps.Copy(dst, owned)
		maps.Copy(dst, refs)
	}
	return ctx.Err()
}

// versionSignatureListBackupSets 统计具名版本独立签名列表对源列表的完整覆盖集合与未覆盖依赖集合
// 入参: ctx 取消上下文, sourceListPath 源签名列表路径, preferredDir 优先匹配目录, excludeVersionID 需排除的版本标识
// 返回: map[[2]string]bool 已由独立列表完整覆盖的签名键, map[[2]string]bool 存在未完整覆盖版本依赖的签名键, error 读取或取消错误
func (r *Reader) versionSignatureListBackupSets(ctx context.Context, sourceListPath, preferredDir, excludeVersionID string) (map[[2]string]bool, map[[2]string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	cleanSource := cleanPackagePath(sourceListPath)
	covered := make(map[[2]string]bool)
	needed := make(map[[2]string]bool)
	for i := range versions {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		ver := versions[i]
		if excludeVersionID != "" && ver.ID == excludeVersionID {
			continue
		}
		if err := func() error {
			verView := r.detachedCopy()
			defer verView.releaseZipScratch()
			verView.versionInfo = &ver
			verView.documentRoot = ver.DocRoot
			verView.doc = nil
			origKeys := verView.versionMatchedSignatureKeys(ctx, cleanSource)
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(origKeys) == 0 {
				return nil
			}
			own := verView.versionOwnSignatureListContext(ctx, ver, preferredDir)
			if err := ctx.Err(); err != nil {
				return err
			}
			full := own != ""
			if full && own != cleanSource {
				ownKeys := verView.versionMatchedSignatureKeys(ctx, own)
				if err := ctx.Err(); err != nil {
					return err
				}
				for key := range origKeys {
					if !ownKeys[key] {
						full = false
						break
					}
				}
			}
			if full {
				for key := range origKeys {
					covered[key] = true
				}
			} else {
				for key := range origKeys {
					needed[key] = true
				}
			}
			return nil
		}(); err != nil {
			return nil, nil, err
		}
	}
	return covered, needed, ctx.Err()
}

// unbackedVersionSignatures 过滤出任一匹配版本未由独立列表完整覆盖的签名条目
// 入参: ctx 取消上下文, originalListPath 原签名列表路径, entries 待检查签名条目
// 返回: []Signature 需在新活动列表中保留的签名条目, error 读取或取消错误
func (r *Reader) unbackedVersionSignatures(ctx context.Context, originalListPath string, entries []Signature) ([]Signature, error) {
	covered, needed, err := r.versionSignatureListBackupSets(ctx, originalListPath, path.Dir(cleanPackagePath(originalListPath)), "")
	if err != nil {
		return nil, err
	}
	unbacked := make([]Signature, 0, len(entries))
	for _, entry := range entries {
		sigPath := cleanPackagePath(signatureRefPath(originalListPath, entry.BaseLoc))
		key := [2]string{entry.ID, sigPath}
		if !validPackagePath(sigPath) || needed[key] || !covered[key] {
			unbacked = append(unbacked, entry)
		}
	}
	return unbacked, ctx.Err()
}

// hasVersionSignatureID 判断同文档任一具名版本的独立签名列表中是否存在指定标识的签名
// 入参: ctx 取消上下文, id 签名标识, excludeList 需跳过的列表路径
// 返回: bool 是否存在, error 读取或取消错误
func (r *Reader) hasVersionSignatureID(ctx context.Context, id, excludeList string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return false, err
	}
	cleanExclude := cleanPackagePath(excludeList)
	preferredDir := path.Dir(cleanExclude)
	for i := range versions {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ver := versions[i]
		verView := r.detachedCopy()
		verView.versionInfo = &ver
		verView.documentRoot = ver.DocRoot
		verView.doc = nil
		own := verView.versionOwnSignatureListContext(ctx, ver, preferredDir)
		if own == "" || own == cleanExclude {
			verView.releaseZipScratch()
			continue
		}
		matchedKeys := verView.versionMatchedSignatureKeys(ctx, own)
		verView.releaseZipScratch()
		for key := range matchedKeys {
			if key[0] == id {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}

// OFDEntrySignatureProtected 判断包内是否存在签名保护OFD.xml入口，不要求证书、私钥或重算摘要
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: bool 是否受签名保护, error 读取、结构或取消错误
func (r *Reader) OFDEntrySignatureProtected(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r == nil {
		return false, fmt.Errorf("nil signature reader")
	}
	if r.ofd == nil {
		if err := r.initRootContext(ctx); err != nil {
			return false, err
		}
	}
	protected, _, err := r.signatureRemovalProtected(ctx, "", nil, false)
	if err != nil {
		return false, err
	}
	return protected["OFD.xml"], nil
}

// SignTo 从阅读器包内容创建独立快照，完成签署和回验后写出
// 不采用可变的Doc/OFD模型；调用方应先将Editor写出为最终包
// 准备失败不写入writer；writer自身失败可能已写入部分输出，不保证目标原子替换
// 入参: writer 独立的输出目标，不得覆盖源文件, options 签署选项
// 返回: int64 写出字节数, error 错误信息
func (r *Reader) SignTo(writer io.Writer, options SignatureWriteOptions) (int64, error) {
	return r.SignToContext(context.Background(), writer, options)
}

// SignToContext 签署并回验独立包快照后写出，支持准备和输出阶段取消
// 入参: ctx 取消上下文，nil使用后台上下文, writer 独立输出目标, options 签署选项
// 返回: int64 写出字节数, error 签署、输出或取消错误
func (r *Reader) SignToContext(ctx context.Context, writer io.Writer, options SignatureWriteOptions) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return 0, fmt.Errorf("nil signature reader")
	}
	if writer == nil {
		return 0, fmt.Errorf("nil signature writer")
	}
	if err := sameOutputFile(r.sourceFile, writer); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if options.OnProgress != nil {
		options.progress = editorProgress(options.OnProgress)
	}
	options.progress = options.progress.withContext(ctx)
	return signatureWriteOutput(ctx, r, writer, options)
}

// SignToOutput 通过输出事务签署并原子提交文档，取消或失败时自动中止事务
// 入参: ctx 取消上下文，nil使用后台上下文, output 输出目标, options 签署选项
// 返回: int64 写出字节数, error 签署、输出事务或取消错误
func (r *Reader) SignToOutput(ctx context.Context, output Output, options SignatureWriteOptions) (n int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return 0, fmt.Errorf("nil signature reader")
	}
	if output == nil {
		return 0, ErrSaveTarget
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tx, err := output.Begin(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			abortErr := tx.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	n, err = r.SignToContext(ctx, tx, options)
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	err = tx.Commit()
	committed = true
	return n, err
}

// signatureRemovalFiles 区分签名自有文件和摘要保护内容，正文不作为删除候选
// 入参: ctx 取消上下文, name 签名描述路径
// 返回: map[string]bool 自有文件, map[string]bool 保护文件, error 读取或解析错误
func (r *Reader) signatureRemovalFiles(ctx context.Context, name string) (map[string]bool, map[string]bool, error) {
	data, err := r.readFileViewContext(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	var signature SignatureFile
	if err := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx}).Decode(&signature); err != nil {
		return nil, nil, err
	}
	owned := map[string]bool{r.resolvePackagePath(name): true}
	for _, location := range []string{signature.SignedValue, signature.SignedInfo.Seal.BaseLoc} {
		if location != "" {
			if target := r.resolvePackagePath(signatureRefPath(name, location)); validPackagePath(target) {
				owned[target] = true
			}
		}
	}
	protected := make(map[string]bool)
	for _, reference := range signature.SignedInfo.References.Reference {
		if target := cleanPackagePath(signatureRefPath(name, reference.FileRef)); validPackagePath(target) {
			protected[target] = true
			if actual := r.resolvePackagePath(target); validPackagePath(actual) {
				protected[actual] = true
			}
			if strings.EqualFold(target, "OFD.xml") {
				protected["OFD.xml"] = true
			}
		}
	}
	return owned, protected, ctx.Err()
}

// versionSignatureListShared 精确判断当前版本的签名列表是否实际被其他版本、主入口或其他文档共享
// 入参: ctx 取消上下文, name 签名列表包内路径
// 返回: bool 是否实际共享, error 读取或取消错误
func (r *Reader) versionSignatureListShared(ctx context.Context, name string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	clean := cleanPackagePath(name)
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return false, err
	}
	for _, version := range versions {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if r.versionInfo != nil && version.ID == r.versionInfo.ID {
			continue
		}
		for _, file := range version.Files {
			if cleanPackagePath(file.Location) == clean {
				return true, nil
			}
		}
	}
	var otherIndexes []int
	for index, body := range r.ofd.DocBody {
		if index == r.documentIndex {
			continue
		}
		if body.Signatures != "" && cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures)) == clean {
			return true, nil
		}
		otherIndexes = append(otherIndexes, index)
	}
	if len(otherIndexes) != 0 {
		otherFiles, err := r.documentFiles(ctx, otherIndexes...)
		if err != nil {
			return false, err
		}
		if otherFiles[clean] {
			return true, nil
		}
	}
	body := r.ofd.DocBody[r.documentIndex]
	bodySig := ""
	if body.Signatures != "" {
		bodySig = cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures))
	}
	if body.DocRoot != "" && bodySig != "" {
		if raw, readErr := r.readFileViewContext(ctx, bodySig); readErr == nil {
			var list Signatures
			if xml.Unmarshal(raw, &list) == nil && len(list.List) != 0 {
				primaryEntries, _, splitErr := r.splitPrimaryVersionSignatures(ctx, bodySig, list)
				if splitErr != nil {
					return false, splitErr
				}
				if bodySig == clean && len(primaryEntries) != 0 {
					return true, nil
				}
				for _, entry := range primaryEntries {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					sigPath := cleanPackagePath(signatureRefPath(bodySig, entry.BaseLoc))
					if !validPackagePath(sigPath) {
						continue
					}
					_, refs, refErr := r.signatureRemovalFiles(ctx, sigPath)
					if refErr != nil && ctx.Err() != nil {
						return false, ctx.Err()
					}
					if refErr == nil && refs[clean] {
						return true, nil
					}
				}
			}
		} else if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	if raw, readErr := r.readFileViewContext(ctx, clean); readErr == nil {
		var list Signatures
		if xml.Unmarshal(raw, &list) == nil && len(list.List) != 0 {
			_, otherEntries, filterErr := r.filterViewSignatures(ctx, clean, list)
			if filterErr != nil {
				return false, filterErr
			}
			for _, entry := range otherEntries {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				sigPath := cleanPackagePath(signatureRefPath(clean, entry.BaseLoc))
				if !validPackagePath(sigPath) {
					continue
				}
				_, refs, refErr := r.signatureRemovalFiles(ctx, sigPath)
				if refErr != nil && ctx.Err() != nil {
					return false, ctx.Err()
				}
				if refErr == nil && refs[clean] {
					return true, nil
				}
			}
		}
	} else if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return false, ctx.Err()
}

// primarySignatureListShared 精确判断主入口或非版本文档的签名列表是否被其他版本或其他文档共享
// 入参: ctx 取消上下文, name 签名列表包内路径
// 返回: bool 是否实际共享, error 读取或取消错误
func (r *Reader) primarySignatureListShared(ctx context.Context, name string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	clean := cleanPackagePath(name)
	if r.currentVersioned() {
		versions, err := r.DocumentVersionsContext(ctx)
		if err != nil {
			return false, err
		}
		for _, version := range versions {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			for _, file := range version.Files {
				if cleanPackagePath(file.Location) == clean {
					return true, nil
				}
			}
		}
	}
	var otherIndexes []int
	for docIdx, body := range r.ofd.DocBody {
		if docIdx == r.documentIndex {
			continue
		}
		if body.Signatures != "" && cleanPackagePath(resolveResourcePath("OFD.xml", "", body.Signatures)) == clean {
			return true, nil
		}
		otherIndexes = append(otherIndexes, docIdx)
	}
	if len(otherIndexes) != 0 {
		otherFiles, err := r.documentFiles(ctx, otherIndexes...)
		if err != nil {
			return false, err
		}
		if otherFiles[clean] {
			return true, nil
		}
	}
	if r.currentVersioned() {
		if raw, readErr := r.readFileViewContext(ctx, clean); readErr == nil {
			var list Signatures
			if xml.Unmarshal(raw, &list) == nil && len(list.List) != 0 {
				_, otherEntries, splitErr := r.splitPrimaryVersionSignatures(ctx, clean, list)
				if splitErr != nil {
					return false, splitErr
				}
				for _, entry := range otherEntries {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					sigPath := cleanPackagePath(signatureRefPath(clean, entry.BaseLoc))
					if !validPackagePath(sigPath) {
						continue
					}
					_, refs, refErr := r.signatureRemovalFiles(ctx, sigPath)
					if refErr == nil && refs[clean] {
						return true, nil
					}
				}
			}
		} else if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	return false, ctx.Err()
}

// currentSignatureListShared 按当前视图判断签名列表是否被其他版本、主入口或其他文档共享
// 入参: ctx 取消上下文, name 签名列表包内路径
// 返回: bool 是否实际共享, error 读取或取消错误
func (r *Reader) currentSignatureListShared(ctx context.Context, name string) (bool, error) {
	if r.versionInfo != nil {
		return r.versionSignatureListShared(ctx, name)
	}
	return r.primarySignatureListShared(ctx, name)
}

// filterViewSignatures 按当前文档或版本视图划分签名列表，返回归属当前视图与非当前视图的签名条目
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, list 签名列表
// 返回: []Signature 当前视图签名, []Signature 其他视图签名, error 读取或取消错误
func (r *Reader) filterViewSignatures(ctx context.Context, listPath string, list Signatures) ([]Signature, []Signature, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(list.List) == 0 {
		return nil, nil, nil
	}
	cleanList := cleanPackagePath(listPath)
	if r.versionInfo != nil {
		scope, err := r.buildVersionSignatureScope(ctx, cleanList, list)
		if err != nil {
			return nil, nil, err
		}
		var current, other []Signature
		for _, entry := range list.List {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if r.versionSignatureMatches(ctx, scope, entry) {
				current = append(current, entry)
			} else {
				other = append(other, entry)
			}
		}
		return current, other, nil
	}
	if r.currentVersioned() {
		return r.splitPrimaryVersionSignatures(ctx, cleanList, list)
	}
	return slices.Clone(list.List), nil, nil
}

// viewSignatureEntries 按当前文档和版本视图筛选签名列表中的归属条目
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, list 签名列表
// 返回: []Signature 当前视图归属签名条目, error 读取或取消错误
func (r *Reader) viewSignatureEntries(ctx context.Context, listPath string, list Signatures) ([]Signature, error) {
	entries, _, err := r.filterViewSignatures(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	keepKeys, sharedWithOtherDoc, err := r.currentDocumentSignatureKeys(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	if !sharedWithOtherDoc {
		return entries, nil
	}
	cleanList := cleanPackagePath(listPath)
	filtered := make([]Signature, 0, len(entries))
	for _, entry := range entries {
		sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc))
		if validPackagePath(sigPath) && keepKeys[[2]string{entry.ID, sigPath}] {
			filtered = append(filtered, entry)
		}
	}
	return filtered, nil
}

// findRetainedVersionSignatureList 在其他版本文件清单中查找精确包含全部保留签名的既有签名列表路径
// 入参: ctx 取消上下文, currentList 当前签名列表路径, retained 需保留的其他版本签名集合
// 返回: string 匹配的既有签名列表路径, error 取消错误
func (r *Reader) findRetainedVersionSignatureList(ctx context.Context, currentList string, retained map[[2]string]bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(retained) == 0 {
		return "", nil
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return "", err
	}
	excluded := -1
	if r.versionInfo != nil {
		for i, ver := range versions {
			if ver.ID == r.versionInfo.ID {
				excluded = i
				break
			}
		}
	}
	return r.findRetainedVersionSignatureListExcluding(ctx, versions, excluded, currentList, retained)
}

// splitPrimaryVersionSignatures 区分版本化文档主入口自有签名与归属具名版本的历史签名
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, list 签名列表
// 返回: []Signature 主入口签名, []Signature 具名版本签名, error 读取或取消错误
func (r *Reader) splitPrimaryVersionSignatures(ctx context.Context, listPath string, list Signatures) ([]Signature, []Signature, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	type versionScopeEntry struct {
		view  *Reader
		scope *versionSignatureScope
	}
	scopes := make([]versionScopeEntry, 0, len(versions))
	defer func() {
		for _, item := range scopes {
			item.view.releaseZipScratch()
		}
	}()
	for i := range versions {
		ver := versions[i]
		view := r.detachedCopy()
		view.versionInfo = &ver
		view.documentRoot = ver.DocRoot
		view.doc = nil
		scope, err := view.buildVersionSignatureScope(ctx, listPath, list)
		if err != nil {
			view.releaseZipScratch()
			return nil, nil, err
		}
		scopes = append(scopes, versionScopeEntry{view: view, scope: scope})
	}
	var currentEntries []Signature
	var otherEntries []Signature
	for _, entry := range list.List {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		matchedVersion := false
		for _, item := range scopes {
			if item.view.versionSignatureMatches(ctx, item.scope, entry) {
				matchedVersion = true
				break
			}
		}
		if matchedVersion {
			otherEntries = append(otherEntries, entry)
		} else {
			currentEntries = append(currentEntries, entry)
		}
	}
	return currentEntries, otherEntries, ctx.Err()
}

// matchSameDocOtherViewSignatures 从候选签名中区分仍被同文档其他保留版本或主入口引用的条目与其余条目
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, list 完整签名列表, candidates 待判定签名条目
// 返回: []Signature 仍被同文档其他视图引用的条目, []Signature 仅当前视图独占或非同文档条目, error 读取或取消错误
func (r *Reader) matchSameDocOtherViewSignatures(ctx context.Context, listPath string, list Signatures, candidates []Signature) ([]Signature, []Signature, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(candidates) == 0 || r.versionInfo == nil {
		return nil, slices.Clone(candidates), nil
	}
	cleanList := cleanPackagePath(listPath)
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	type versionScopeEntry struct {
		view  *Reader
		scope *versionSignatureScope
	}
	otherScopes := make([]versionScopeEntry, 0, len(versions))
	defer func() {
		for _, item := range otherScopes {
			item.view.releaseZipScratch()
		}
	}()
	for i := range versions {
		ver := versions[i]
		if ver.ID == r.versionInfo.ID {
			continue
		}
		view := r.detachedCopy()
		view.versionInfo = &ver
		view.documentRoot = ver.DocRoot
		view.doc = nil
		scope, scopeErr := view.buildVersionSignatureScope(ctx, cleanList, list)
		if scopeErr != nil {
			view.releaseZipScratch()
			return nil, nil, scopeErr
		}
		otherScopes = append(otherScopes, versionScopeEntry{view: view, scope: scope})
	}
	body := r.ofd.DocBody[r.documentIndex]
	hasMain := strings.TrimSpace(body.DocRoot) != ""
	mainDocRoot := ""
	var primaryKeys map[[2]string]bool
	if hasMain {
		mainDocRoot = r.resolvePackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot))
		if validPackagePath(mainDocRoot) {
			primaryKeys, err = r.primaryActiveListSignatureKeys(ctx, cleanList, list)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	currentVerLoc := r.resolvePackagePath(r.versionInfo.Location)
	currentDocRoot := r.resolvePackagePath(r.versionInfo.DocRoot)
	var matched []Signature
	var unmatched []Signature
	for _, entry := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		hitOther := false
		for _, item := range otherScopes {
			if item.view.versionSignatureMatches(ctx, item.scope, entry) {
				hitOther = true
				break
			}
		}
		if !hitOther && hasMain && validPackagePath(mainDocRoot) {
			sigPath := cleanPackagePath(signatureRefPath(cleanList, entry.BaseLoc))
			if validPackagePath(sigPath) {
				if primaryKeys[[2]string{entry.ID, sigPath}] {
					hitOther = true
				} else if _, refs, refErr := r.signatureRemovalFiles(ctx, sigPath); refErr == nil {
					if refs[mainDocRoot] && (currentDocRoot != mainDocRoot || !refs[currentVerLoc]) {
						hitOther = true
					}
				} else if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
			}
		}
		if hitOther {
			matched = append(matched, entry)
		} else {
			unmatched = append(unmatched, entry)
		}
	}
	return matched, unmatched, ctx.Err()
}

// findAnyRetainedVersionSignatureList 在同文档其他保留版本清单中查找任意有效的独立签名列表路径
// 入参: ctx 取消上下文, currentList 当前签名列表路径
// 返回: string 命中的保留版本签名列表路径, error 读取或取消错误
func (r *Reader) findAnyRetainedVersionSignatureList(ctx context.Context, currentList string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		return "", err
	}
	excluded := -1
	if r.versionInfo != nil {
		for i, ver := range versions {
			if ver.ID == r.versionInfo.ID {
				excluded = i
				break
			}
		}
	}
	return r.findAnyRetainedVersionSignatureListExcluding(ctx, versions, excluded, currentList)
}

// otherDocumentSignatureProtected 汇总除当前文档外其他文档及其所有版本签章保护的包内路径
// 入参: ctx 取消上下文
// 返回: map[string]bool 受其他文档签章保护的路径集合, error 读取或取消错误
func (r *Reader) otherDocumentSignatureProtected(ctx context.Context) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	protected := make(map[string]bool)
	if r == nil || r.ofd == nil {
		return protected, nil
	}
	seenLists := make(map[string]bool)
	collectList := func(name string) error {
		clean := cleanPackagePath(name)
		if !validPackagePath(clean) || seenLists[clean] {
			return nil
		}
		seenLists[clean] = true
		data, err := r.readFileViewContext(ctx, clean)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		var list struct {
			XMLName xml.Name `xml:"Signatures"`
			Signatures
		}
		if xml.Unmarshal(data, &list) != nil || list.XMLName.Local != "Signatures" || classifyOFDNamespace(list.XMLName.Space) == ofdXMLUnknown {
			return nil
		}
		protected[clean] = true
		for _, entry := range list.List {
			if err := ctx.Err(); err != nil {
				return err
			}
			sigLoc := cleanPackagePath(signatureRefPath(clean, entry.BaseLoc))
			if !validPackagePath(sigLoc) {
				continue
			}
			owned, refs, sigErr := r.signatureRemovalFiles(ctx, sigLoc)
			if sigErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			maps.Copy(protected, owned)
			maps.Copy(protected, refs)
		}
		return nil
	}
	for index, body := range r.ofd.DocBody {
		if index == r.documentIndex {
			continue
		}
		if body.Signatures != "" {
			if err := collectList(signatureRefPath("OFD.xml", body.Signatures)); err != nil {
				return nil, err
			}
		}
		if body.versioned {
			view := r.deriveView(nil, index, nil)
			view.fileIndex, view.fileNames, view.ofd = r.fileIndex, r.fileNames, r.ofd
			versions, err := view.DocumentVersionsContext(ctx)
			view.releaseZipScratch()
			if err != nil {
				return nil, err
			}
			for _, ver := range versions {
				for _, file := range ver.Files {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					loc := cleanPackagePath(file.Location)
					if validPackagePath(loc) && loc != "OFD.xml" && strings.EqualFold(path.Ext(loc), ".xml") {
						if err := collectList(loc); err != nil {
							return nil, err
						}
					}
				}
			}
		}
	}
	return protected, ctx.Err()
}

// signatureRemovalProtected 汇总保留签名的原文及其他文档的签名入口，不要求证书或私钥
// 入参: ctx 取消上下文, selected 当前签名列表, removed 待移除标识, allowCurrentVersion 是否允许修改当前版本独享的签名列表
// 返回: map[string]bool 保留路径, map[string]bool 非共享的摘要保护路径, error 读取、结构或取消错误
func (r *Reader) signatureRemovalProtected(ctx context.Context, selected string, removed map[string]bool, allowCurrentVersion bool) (map[string]bool, map[string]bool, error) {
	protected := make(map[string]bool)
	dependencies := make(map[string]bool)
	retained := make(map[string]bool)
	type seenListKey struct {
		index int
		verID string
		path  string
	}
	seenLists := make(map[seenListKey]uint8)
	cleanSelected := r.resolvePackagePath(selected)
	collectList := func(ownerView *Reader, ownerIndex int, verInfo *DocumentVersionInfo, name string, current, strict bool) error {
		clean := r.resolvePackagePath(name)
		verKey := ""
		if ownerIndex == r.documentIndex && verInfo != nil {
			verKey = verInfo.ID
		}
		key := seenListKey{index: ownerIndex, verID: verKey, path: clean}
		if !validPackagePath(clean) || seenLists[key]&2 != 0 || current && seenLists[key]&1 != 0 {
			return nil
		}
		data, err := r.readFileViewContext(ctx, clean)
		if err != nil {
			if strict || ctx.Err() != nil {
				return err
			}
			return nil
		}
		if !strict {
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
			}
			if xml.Unmarshal(data, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
				return nil
			}
		}
		if current {
			seenLists[key] |= 1
		} else {
			seenLists[key] |= 2
			protected[clean] = true
		}
		var allowedKeys map[[2]string]bool
		filterAllowed := false
		if !current && ownerView != nil {
			var list Signatures
			if err := xml.Unmarshal(data, &list); err != nil {
				return err
			}
			if len(list.List) != 0 {
				allowedKeys, filterAllowed, err = ownerView.currentDocumentSignatureKeys(ctx, clean, list)
				if err != nil {
					return err
				}
			}
		} else if !current && ownerIndex == r.documentIndex && verInfo != nil && clean == cleanSelected && len(removed) != 0 && allowCurrentVersion {
			var list Signatures
			if err := xml.Unmarshal(data, &list); err != nil {
				return err
			}
			if len(list.List) != 0 {
				verCopy := *verInfo
				verView := r.deriveView(nil, ownerIndex, &verCopy.ID)
				verView.fileIndex, verView.fileNames, verView.ofd = r.fileIndex, r.fileNames, r.ofd
				verView.versionInfo, verView.documentRoot = &verCopy, verCopy.DocRoot
				verEntries, _, verErr := verView.filterViewSignatures(ctx, clean, list)
				verView.releaseZipScratch()
				if verErr != nil {
					return verErr
				}
				allowedKeys = make(map[[2]string]bool, len(verEntries))
				for _, entry := range verEntries {
					if sigLoc := cleanPackagePath(signatureRefPath(clean, entry.BaseLoc)); validPackagePath(sigLoc) {
						allowedKeys[[2]string{entry.ID, sigLoc}] = true
					}
				}
				filterAllowed = true
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return err
		}
		for _, node := range root.children {
			if !node.matchesOFD("Signature") || current && clean == cleanSelected && removed[node.attr("ID")] {
				continue
			}
			sigLoc := cleanPackagePath(signatureRefPath(clean, node.attr("BaseLoc")))
			if !validPackagePath(sigLoc) {
				continue
			}
			if filterAllowed && !allowedKeys[[2]string{node.attr("ID"), sigLoc}] {
				continue
			}
			owned, refs, err := r.signatureRemovalFiles(ctx, sigLoc)
			if err != nil {
				return err
			}
			maps.Copy(protected, owned)
			maps.Copy(retained, owned)
			maps.Copy(protected, refs)
			maps.Copy(dependencies, refs)
		}
		return nil
	}
	for index, body := range r.ofd.DocBody {
		if err := func() error {
			var ownerView *Reader
			if index != r.documentIndex {
				ownerView = r.deriveView(nil, index, nil)
				defer ownerView.releaseZipScratch()
				ownerView.fileIndex, ownerView.fileNames, ownerView.ofd = r.fileIndex, r.fileNames, r.ofd
			}
			if body.Signatures != "" {
				name := signatureRefPath("OFD.xml", body.Signatures)
				if validPackagePath(name) {
					current := index == r.documentIndex && (r.versionInfo == nil || allowCurrentVersion && r.resolvePackagePath(name) == cleanSelected)
					if err := collectList(ownerView, index, nil, name, current, true); err != nil {
						return err
					}
				}
			}
			if body.versioned {
				var versions []DocumentVersionInfo
				var err error
				if index == r.documentIndex {
					versions, err = r.DocumentVersionsContext(ctx)
				} else {
					versions, err = ownerView.DocumentVersionsContext(ctx)
				}
				if err != nil {
					return err
				}
				for i := range versions {
					ver := versions[i]
					listCurrent := index == r.documentIndex && r.versionInfo != nil && ver.ID == r.versionInfo.ID && allowCurrentVersion
					for _, file := range ver.Files {
						if err := ctx.Err(); err != nil {
							return err
						}
						loc := r.resolvePackagePath(file.Location)
						if validPackagePath(loc) && !strings.EqualFold(loc, "OFD.xml") && strings.EqualFold(path.Ext(loc), ".xml") {
							if err := collectList(ownerView, index, &ver, loc, listCurrent, false); err != nil {
								return err
							}
						}
					}
				}
			}
			return nil
		}(); err != nil {
			return nil, nil, err
		}
	}
	for name := range retained {
		delete(dependencies, name)
	}
	return protected, dependencies, ctx.Err()
}

// PrepareDocumentSignatures 为包内尚无Signatures声明的各文档预先声明签名入口，便于多文档依次签署，支持撤销重做
// 返回: error 依赖冲突、读取或结构错误
func (e *Editor) PrepareDocumentSignatures() error {
	return e.PrepareDocumentSignaturesContext(context.Background())
}

// PrepareDocumentSignaturesContext 为包内各文档预先声明签名入口并响应取消，失败时不改变文档和历史
// 入参: ctx 取消上下文
// 返回: error 依赖冲突、读取、结构或取消错误
func (e *Editor) PrepareDocumentSignaturesContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := e.readerContext(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	if reader.ofd == nil || len(reader.ofd.DocBody) == 0 {
		return fmt.Errorf("no docbody found")
	}
	pending := false
	for _, body := range reader.ofd.DocBody {
		if body.Signatures == "" {
			pending = true
			break
		}
	}
	if !pending {
		return nil
	}
	protected, _, err := reader.signatureRemovalProtected(ctx, "", nil, false)
	if err != nil {
		return err
	}
	ofdPath := reader.resolvePackagePath("OFD.xml")
	if protected["OFD.xml"] || protected[ofdPath] {
		return fmt.Errorf("%w: protected file OFD.xml", ErrOFDEntryProtected)
	}
	ofdData, err := reader.readFileViewContext(ctx, ofdPath)
	if err != nil {
		return err
	}
	parts := make(map[string][]byte)
	updatedOFD, err := prepareDocumentSignatureEntries(ctx, reader, ofdData, parts, nil)
	if err != nil {
		return err
	}
	if updatedOFD == nil {
		return nil
	}
	parts[ofdPath] = updatedOFD
	for file, data := range reader.files {
		if _, changed := parts[file]; !changed {
			parts[file] = data
		}
	}
	reader.files = parts
	return e.commitResourceSnapshot(ctx, reader)
}

// RemoveSignature 移除当前文档版本的指定签名及外观，支持撤销重做
// 仅清理无其他引用的签名文件，依赖冲突时不修改文档
// 入参: id 签名标识
// 返回: error 标识、依赖或读取错误
func (e *Editor) RemoveSignature(id string) error {
	return e.RemoveSignatureContext(context.Background(), id)
}

// RemoveSignatureContext 移除指定签名，取消或失败时不改变文档和历史
// 入参: ctx 取消上下文, id 签名标识
// 返回: error 标识、依赖、读取或取消错误
func (e *Editor) RemoveSignatureContext(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("empty signature ID")
	}
	return e.removeSignatures(ctx, id)
}

// ClearSignatures 清空当前文档版本的签名及外观，保留其他文档和版本的引用
// 无签名时不产生历史记录，依赖冲突时不修改文档
// 返回: error 依赖或读取错误
func (e *Editor) ClearSignatures() error {
	return e.ClearSignaturesContext(context.Background())
}

// ClearSignaturesContext 清空当前签名，取消或失败时不改变文档和历史
// 入参: ctx 取消上下文
// 返回: error 依赖、读取或取消错误
func (e *Editor) ClearSignaturesContext(ctx context.Context) error {
	return e.removeSignatures(ctx, "")
}

// SignTo 将编辑器序列化为最终文件后签署，保留或显式覆盖加密策略
// 不修改编辑器状态；OnWriteProgress可在准备、签署和加密阶段取消，准备失败不写入目标
// 输出目标不得覆盖源文件；目标自身写入失败时调用方应丢弃部分输出
// 入参: writer 输出目标, options 签署选项
// 返回: int64 写出字节数, error 错误信息
func (e *Editor) SignTo(writer io.Writer, options SignatureWriteOptions) (int64, error) {
	return e.SignToContext(context.Background(), writer, options)
}

// SignToContext 序列化独立输出后签署，取消时保留编辑状态和历史
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出目标, options 签署选项
// 返回: int64 写出字节数, error 签署或取消错误
func (e *Editor) SignToContext(ctx context.Context, writer io.Writer, options SignatureWriteOptions) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if writer == nil || e == nil {
		return 0, fmt.Errorf("nil signature editor or writer")
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if options.Encryption == nil && e.encryption != nil && e.encryption.options == nil {
		return 0, ErrEncryptionPolicyRequired
	}
	snapshot, err := e.outputSnapshot(ctx, WriteOptions{})
	if err != nil {
		return 0, err
	}
	defer snapshot.output.release()
	encryptSpill := e.encryption != nil || options.Encryption != nil
	snapshot.output.noPlaintextSpill = encryptSpill
	plain := editorSnapshotBuffer{spillLimit: e.runtime.snapshotSpillLimit(), encryptSpill: encryptSpill}
	defer func() { _ = plain.Close() }()
	if _, err := snapshot.writePlaintext(&plain); err != nil {
		return 0, err
	}
	r, err := NewReaderContext(ctx, &Input{reader: &plain, size: plain.size}, WithRuntime(e.runtime), WithCompatibility(e.compatibility))
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if e.source != nil {
		docReader, docErr := r.DocumentContext(ctx, e.source.reader.DocumentIndex())
		if docErr != nil {
			return 0, docErr
		}
		defer docReader.Close()
		r = docReader
		if e.source.reader.selectedVersion != nil {
			verReader, verErr := r.DocumentVersionContext(ctx, *e.source.reader.selectedVersion)
			if verErr != nil {
				return 0, verErr
			}
			defer verReader.Close()
			r = verReader
		}
	}
	r.encryption = e.encryption
	r.bindEncryptionHold()
	if options.OnProgress == nil {
		options.progress = editorProgress(e.OnWriteProgress)
	}
	return r.SignToContext(ctx, writer, options)
}

// SignToOutput 通过输出事务签署编辑器文档并原子提交，取消或失败时自动中止事务
// 入参: ctx 取消上下文，nil使用后台上下文, output 输出目标, options 签署选项
// 返回: int64 写出字节数, error 签署、输出事务或取消错误
func (e *Editor) SignToOutput(ctx context.Context, output Output, options SignatureWriteOptions) (n int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e == nil {
		return 0, fmt.Errorf("nil signature editor")
	}
	if output == nil {
		return 0, ErrSaveTarget
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tx, err := output.Begin(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			abortErr := tx.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	n, err = e.SignToContext(ctx, tx, options)
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	err = tx.Commit()
	committed = true
	return n, err
}

// removeSignatures 在独立快照中移除签名入口，校验保留依赖后提交历史
// 入参: ctx 取消上下文, id 签名标识，空值清空
// 返回: error 标识、依赖、结构或取消错误
func (e *Editor) removeSignatures(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := e.readerContext(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	doc, err := reader.docContext(ctx)
	if err != nil {
		return err
	}
	if doc.Signatures == "" {
		if id != "" {
			return fmt.Errorf("signature not found: %s", id)
		}
		return nil
	}
	name := reader.resolvePackagePath(reader.ResPath(doc.Signatures))
	data, err := reader.readFileViewContext(ctx, name)
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	var sigList Signatures
	if err := xml.Unmarshal(data, &sigList); err != nil {
		return err
	}
	currentEntries, err := reader.viewSignatureEntries(ctx, name, sigList)
	if err != nil {
		return err
	}
	docKeepKeys, docScoped, err := reader.currentDocumentSignatureKeys(ctx, name, sigList)
	if err != nil {
		return err
	}
	allowed := make(map[[2]string]bool, len(currentEntries))
	for _, entry := range currentEntries {
		allowed[[2]string{entry.ID, entry.BaseLoc}] = true
	}
	removed := make(map[string]bool)
	candidates := make(map[string]bool)
	retainedOther := make(map[[2]string]bool)
	var patches []editorXMLPatch
	remainingCurrent := 0
	remainingOtherVersion := 0
	cleanName := name
	ofdPath := reader.resolvePackagePath("OFD.xml")
	for _, node := range root.children {
		if !node.matchesOFD("Signature") {
			continue
		}
		key := [2]string{node.attr("ID"), node.attr("BaseLoc")}
		sigPath := cleanPackagePath(signatureRefPath(cleanName, node.attr("BaseLoc")))
		if !allowed[key] {
			inCurrentDoc := !docScoped || (validPackagePath(sigPath) && docKeepKeys[[2]string{node.attr("ID"), sigPath}])
			if inCurrentDoc {
				if reader.versionInfo == nil && id != "" && node.attr("ID") == id {
					return fmt.Errorf("%w: signature %s belongs to a document version", ErrSignatureDependency, id)
				}
				remainingOtherVersion++
				retainedOther[[2]string{node.attr("ID"), sigPath}] = true
			}
			continue
		}
		if id != "" && node.attr("ID") != id {
			remainingCurrent++
			continue
		}
		location := signatureRefPath(name, node.attr("BaseLoc"))
		if !validPackagePath(location) {
			return fmt.Errorf("invalid signature path: %s", node.attr("BaseLoc"))
		}
		files, _, err := reader.signatureRemovalFiles(ctx, location)
		if err != nil {
			return err
		}
		maps.Copy(candidates, files)
		removed[node.attr("ID")] = true
		patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
	}
	if id != "" && !removed[id] {
		if reader.versionInfo == nil && reader.currentVersioned() {
			inVersion, verErr := reader.hasVersionSignatureID(ctx, id, name)
			if verErr != nil {
				return verErr
			}
			if inVersion {
				return fmt.Errorf("%w: signature %s belongs to a document version", ErrSignatureDependency, id)
			}
		}
		return fmt.Errorf("signature not found: %s", id)
	}
	if len(removed) == 0 {
		return nil
	}
	remainingSameDoc := remainingCurrent + remainingOtherVersion
	listShared := false
	if reader.versionInfo != nil {
		listShared, err = reader.versionSignatureListShared(ctx, name)
		if err != nil {
			return err
		}
	}
	protected, dependencies, err := reader.signatureRemovalProtected(ctx, name, removed, reader.versionInfo != nil && !listShared)
	if err != nil {
		return err
	}
	parts := make(map[string][]byte)
	detachedPrunedList := ""
	if reader.versionInfo != nil {
		if listShared {
			return fmt.Errorf("%w: version shares signature list %s", ErrSignatureDependency, name)
		}
		if dependencies[cleanName] {
			return fmt.Errorf("%w: retained signature protects %s", ErrSignatureDependency, name)
		}
		for file := range candidates {
			if dependencies[file] {
				return fmt.Errorf("%w: retained signature protects %s", ErrSignatureDependency, file)
			}
		}
		removeListFromManifest := false
		bodySigPath := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", reader.ofd.DocBody[reader.documentIndex].Signatures))
		isActiveList := cleanName == bodySigPath
		if remainingCurrent != 0 {
			parts[name] = editorPatchXML(data, patches)
		} else if !isActiveList {
			candidates[name] = true
			removeListFromManifest = true
		} else if remainingOtherVersion == 0 {
			fallbackList, err := reader.findAnyRetainedVersionSignatureList(ctx, name)
			if err != nil {
				return err
			}
			entry, err := reader.readFileViewContext(ctx, ofdPath)
			if err != nil {
				return err
			}
			ofd, err := parseEditorXMLContext(ctx, entry)
			if err != nil {
				return err
			}
			body := ofd.childAt("DocBody", reader.documentIndex)
			if body == nil {
				return fmt.Errorf("missing document body")
			}
			node := body.child("Signatures")
			if node == nil {
				return fmt.Errorf("missing document signatures entry")
			}
			if fallbackList != "" {
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{editorXMLContent(entry, node, editorFontXMLText("/"+fallbackList))})
			} else {
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{{start: node.start, end: node.end}})
			}
			candidates[name] = true
		} else {
			fallbackList := ""
			if !protected["OFD.xml"] && !protected[ofdPath] {
				fallbackList, err = reader.findRetainedVersionSignatureList(ctx, name, retainedOther)
				if err != nil {
					return err
				}
			}
			if fallbackList != "" {
				entry, err := reader.readFileViewContext(ctx, ofdPath)
				if err != nil {
					return err
				}
				ofd, err := parseEditorXMLContext(ctx, entry)
				if err != nil {
					return err
				}
				body := ofd.childAt("DocBody", reader.documentIndex)
				if body == nil {
					return fmt.Errorf("missing document body")
				}
				node := body.child("Signatures")
				if node == nil {
					return fmt.Errorf("missing document signatures entry")
				}
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{editorXMLContent(entry, node, editorFontXMLText("/"+fallbackList))})
				candidates[name] = true
			} else {
				parts[name] = editorPatchXML(data, patches)
				removeListFromManifest = true
			}
		}
		used, err := reader.versionFileDependencies(ctx, reader.documentRoot, nil, nil)
		if err != nil {
			return err
		}
		removedFiles := maps.Clone(candidates)
		for file := range used {
			delete(removedFiles, file)
		}
		if removeListFromManifest {
			removedFiles[cleanName] = true
		}
		shared, err := reader.versionSharedFiles(ctx)
		if err != nil {
			return err
		}
		verLoc := reader.resolvePackagePath(reader.versionInfo.Location)
		if shared[verLoc] && !protected[verLoc] {
			otherRef := false
			for docIdx := range reader.DocumentCount() {
				if !reader.ofd.DocBody[docIdx].versioned {
					continue
				}
				otherFiles, otherErr := reader.documentNonCurrentVersionFiles(ctx, docIdx)
				if otherErr != nil {
					return otherErr
				}
				if otherFiles[verLoc] {
					otherRef = true
					break
				}
			}
			if !otherRef {
				var otherDocs []int
				for docIdx := range reader.DocumentCount() {
					if docIdx != reader.documentIndex {
						otherDocs = append(otherDocs, docIdx)
					}
				}
				if len(otherDocs) != 0 {
					otherFiles, otherErr := reader.documentFiles(ctx, otherDocs...)
					if otherErr != nil {
						return otherErr
					}
					otherRef = otherFiles[verLoc]
				}
			}
			if !otherRef {
				delete(shared, verLoc)
			}
		}
		if err := reader.versionManifest(ctx, parts, nil, used, shared, removedFiles); err != nil {
			return err
		}
	} else {
		for file := range candidates {
			if dependencies[file] {
				return fmt.Errorf("%w: retained signature protects %s", ErrSignatureDependency, file)
			}
		}
		versions, err := reader.DocumentVersionsContext(ctx)
		if err != nil {
			return err
		}
		for _, version := range versions {
			for _, file := range version.Files {
				if cleanPackagePath(file.Location) == cleanName {
					return fmt.Errorf("%w: version %s uses %s", ErrSignatureDependency, version.ID, name)
				}
			}
		}
		sharedWithOtherDoc, shareErr := reader.signatureListSharedWithOtherDoc(ctx, cleanName)
		if shareErr != nil {
			return shareErr
		}
		entry, err := reader.readFileViewContext(ctx, ofdPath)
		if err != nil {
			return err
		}
		ofd, err := parseEditorXMLContext(ctx, entry)
		if err != nil {
			return err
		}
		body := ofd.childAt("DocBody", reader.documentIndex)
		if body == nil {
			return fmt.Errorf("missing document body")
		}
		node := body.child("Signatures")
		if node == nil {
			return fmt.Errorf("missing document signatures entry")
		}
		if remainingSameDoc == 0 {
			if !sharedWithOtherDoc && dependencies[cleanName] {
				return fmt.Errorf("%w: retained signature protects %s", ErrSignatureDependency, name)
			}
			fallbackList := ""
			if reader.currentVersioned() {
				fallbackList, err = reader.findAnyRetainedVersionSignatureList(ctx, name)
				if err != nil {
					return err
				}
			}
			if fallbackList != "" {
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{editorXMLContent(entry, node, editorFontXMLText("/"+fallbackList))})
			} else {
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{{start: node.start, end: node.end}})
			}
			if !sharedWithOtherDoc {
				candidates[name] = true
			} else if !dependencies[cleanName] {
				prunedOrig, pruneErr := reader.pruneDetachedSharedSignatureList(ctx, cleanName, data, reader.documentIndex, nil)
				if pruneErr != nil {
					return pruneErr
				}
				if prunedOrig != nil {
					parts[cleanName] = prunedOrig
					detachedPrunedList = cleanName
				}
			}
		} else {
			patched := editorPatchXML(data, patches)
			if sharedWithOtherDoc {
				filtered, filterErr := reader.filterSignatureListXMLForCurrentDocument(ctx, cleanName, patched)
				if filterErr != nil {
					return filterErr
				}
				target := packageAvailableName(reader, parts, cleanName)
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{editorXMLContent(entry, node, editorFontXMLText("/"+target))})
				parts[target] = filtered
				if !dependencies[cleanName] {
					prunedOrig, pruneErr := reader.pruneDetachedSharedSignatureList(ctx, cleanName, data, reader.documentIndex, nil)
					if pruneErr != nil {
						return pruneErr
					}
					if prunedOrig != nil {
						parts[cleanName] = prunedOrig
						detachedPrunedList = cleanName
					}
				}
			} else {
				if dependencies[cleanName] {
					return fmt.Errorf("%w: retained signature protects %s", ErrSignatureDependency, name)
				}
				parts[cleanName] = patched
			}
		}
	}
	for file, updated := range parts {
		clean := cleanPackagePath(file)
		if detachedPrunedList != "" && clean == detachedPrunedList && !dependencies[clean] {
			continue
		}
		if !protected[file] {
			continue
		}
		same, err := packageDataEqual(ctx, reader, file, updated)
		if err != nil {
			return err
		}
		if !same {
			if strings.EqualFold(file, "OFD.xml") {
				return fmt.Errorf("%w: protected file %s", ErrOFDEntryProtected, file)
			}
			return fmt.Errorf("%w: protected file %s", ErrSignatureDependency, file)
		}
	}
	for file, data := range reader.files {
		if _, changed := parts[file]; !changed {
			parts[file] = data
		}
	}
	reader.files = parts
	for file := range protected {
		delete(candidates, file)
	}
	if err := reader.retireVersionFiles(ctx, candidates); err != nil {
		return err
	}
	return e.commitResourceSnapshot(ctx, reader)
}

// observe 记录已有签章标识的编号上限，其他命名形式保持不变
// 入参: id 已有标识
func (s *signatureIDSequence) observe(id string) {
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "s"), 10, 64)
	if err == nil && n > uint64(*s) {
		*s = signatureIDSequence(n)
	}
}

// next 分配采用sNNN格式的签章标识
// 返回: string 新标识, error 编号耗尽错误
func (s *signatureIDSequence) next() (string, error) {
	if uint64(*s) == ^uint64(0) {
		return "", fmt.Errorf("signature ID exhausted")
	}
	*s++
	return "s" + strconv.FormatUint(uint64(*s), 10), nil
}
