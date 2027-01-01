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
	"crypto"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"path"
	"sort"
	"strings"
	"sync"
)

// SignaturePolicy 签名验签策略
// 空列表不限制已支持的算法或版本，RequiredFiles使用包内绝对路径
// RequireDocumentCoverage检查OFD.xml、文档目录、选中版本清单及已知OFD引用可达的跨目录文件
// 仅豁免签名列表以及当前与后续签名位于独立签名子目录或标准签名路径的描述、签名值和外置印章
// 此范围不覆盖其他多文档条目，自定义扩展隐含引用应使用RequiredFiles补充
type SignaturePolicy struct {
	OFDVersions             []string
	SESVersions             []int
	SignedDataVersions      []int
	DigestMethods           []string
	SignatureMethods        []string
	RejectWeakAlgorithms    bool
	RequiredFiles           []string
	RequireDocumentCoverage bool
	RequireTimestamp        bool
	RequireRevocation       bool
}

// signaturePolicyRejection 区分策略拒绝与解析失败
type signaturePolicyRejection struct{ message string }

// signatureCoverageNode 收集OFD结构中的包内路径引用
type signatureCoverageNode struct {
	XMLName  xml.Name
	Attrs    []xml.Attr              `xml:",any,attr"`
	Text     string                  `xml:",chardata"`
	Children []signatureCoverageNode `xml:",any"`
}

// signatureCoverageKey 标识单次验签会话内可共享文档覆盖率基线的文档视图键
type signatureCoverageKey struct {
	docIndex  int
	docRoot   string
	versionID string
	listPath  string
}

// signatureCoverageBase 保存单次文档视图共享的只读覆盖率集合与版本签名作用域
type signatureCoverageBase struct {
	contentRequired map[string]bool
	docRequired     map[string]bool
	otherOwned      map[string]bool
	versionScope    *versionSignatureScope
	coverageErr     string
}

// signatureCoverageCall 协调同文档视图多签名并发计算覆盖率基线的单飞状态
type signatureCoverageCall struct {
	done     chan struct{}
	base     *signatureCoverageBase
	canceled bool
}

// signatureCoverageSessionCache 在单次验签会话内按文档视图单飞共享覆盖率基线
type signatureCoverageSessionCache struct {
	mu      sync.Mutex
	entries map[signatureCoverageKey]*signatureCoverageCall
}

// newSignatureCoverageSessionCache 创建会话级签名覆盖率单飞缓存
// 返回: *signatureCoverageSessionCache 会话缓存实例
func newSignatureCoverageSessionCache() *signatureCoverageSessionCache {
	return &signatureCoverageSessionCache{entries: make(map[signatureCoverageKey]*signatureCoverageCall)}
}

// withSignatureCoverageCache 注入单次验签会话共享的覆盖率基线缓存
// 入参: cache 会话覆盖率缓存
// 返回: SignatureVerifyOption 内部验签选项
func withSignatureCoverageCache(cache *signatureCoverageSessionCache) SignatureVerifyOption {
	return func(o *signatureVerifyOptions) {
		if o.coverageCache == nil {
			o.coverageCache = cache
		}
	}
}

// WithSignaturePolicy 设置签名策略
// 入参: policy 签名策略
// 返回: SignatureVerifyOption 验签选项
func WithSignaturePolicy(policy SignaturePolicy) SignatureVerifyOption {
	policy.OFDVersions = append([]string(nil), policy.OFDVersions...)
	policy.SESVersions = append([]int(nil), policy.SESVersions...)
	policy.SignedDataVersions = append([]int(nil), policy.SignedDataVersions...)
	policy.DigestMethods = append([]string(nil), policy.DigestMethods...)
	policy.SignatureMethods = append([]string(nil), policy.SignatureMethods...)
	policy.RequiredFiles = append([]string(nil), policy.RequiredFiles...)
	return func(o *signatureVerifyOptions) { o.Policy = &policy }
}

// rejectSignaturePolicy 构造可识别的策略拒绝错误
// 入参: format 消息模板, values 模板参数
// 返回: error 策略错误
func rejectSignaturePolicy(format string, values ...any) error {
	return signaturePolicyRejection{message: fmt.Sprintf(format, values...)}
}

// signatureAlgorithmPolicy 检查实际签名和摘要算法
// 入参: p 策略, method 签名算法, digest 摘要算法
// 返回: error 策略拒绝原因
func signatureAlgorithmPolicy(p *SignaturePolicy, method, digest string) error {
	if p == nil {
		return nil
	}
	method = strings.TrimSpace(method)
	if len(p.DigestMethods) != 0 {
		allowed := false
		for _, v := range p.DigestMethods {
			allowed = allowed || signatureDigestEquivalent(v, digest)
		}
		if !allowed {
			return rejectSignaturePolicy("digest algorithm rejected: %s", digest)
		}
	}
	if method != "" && len(p.SignatureMethods) != 0 {
		allowed := false
		for _, v := range p.SignatureMethods {
			allowed = allowed || signatureAlgorithmEquivalent(v, method, digest)
		}
		if !allowed {
			return rejectSignaturePolicy("signature algorithm rejected: %s", method)
		}
	}
	if p.RejectWeakAlgorithms {
		h, ok := signatureDigestHash(digest)
		if ok && (h == crypto.MD5 || h == crypto.SHA1) {
			return rejectSignaturePolicy("weak digest algorithm: %s", digest)
		}
		if method != "" {
			h, err := signatureMethodHash(method, digest)
			if !isSM2SignatureMethod(method) && err == nil && (h == crypto.MD5 || h == crypto.SHA1) {
				return rejectSignaturePolicy("weak signature algorithm: %s", method)
			}
		}
	}
	return nil
}

// signatureStringAllowed 检查值是否在允许列表中
// 入参: value 待检查值, values 允许列表
// 返回: bool 是否允许
func signatureStringAllowed(value string, values []string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// signatureDigestEquivalent 比较摘要算法别名与OID
// 入参: a 第一算法, b 第二算法
// 返回: bool 是否为相同算法
func signatureDigestEquivalent(a, b string) bool {
	if isSM3DigestMethod(a) && isSM3DigestMethod(b) {
		return true
	}
	x, ok := signatureDigestHash(a)
	y, ok2 := signatureDigestHash(b)
	return ok && ok2 && x == y
}

// signatureAlgorithmEquivalent 比较策略允许的签名算法与实际签名算法是否匹配
// 入参: a 策略允许算法, b 实际签名算法, digest 实际摘要算法
// 返回: bool 是否匹配
func signatureAlgorithmEquivalent(a, b, digest string) bool {
	if isSM2SignatureMethod(a) && isSM2SignatureMethod(b) {
		return true
	}
	if !(isRSASignatureMethod(a) && isRSASignatureMethod(b) || isECDSASignatureMethod(a) && isECDSASignatureMethod(b)) {
		return false
	}
	x, errA := signatureMethodHash(a, "")
	y, errB := signatureMethodHash(b, "")
	if errA != nil {
		return true
	}
	if errB == nil {
		return x == y
	}
	d, ok := signatureDigestHash(digest)
	return ok && x == d
}

// signatureSignerDigest 验证SignerInfo中的摘要与签名算法一致
// 入参: method 签名算法, digest 摘要算法
// 返回: error 不一致时的错误
func signatureSignerDigest(method, digest string) error {
	if isSM2SignatureMethod(method) {
		if !isSM3DigestMethod(digest) {
			return fmt.Errorf("SM2 requires SM3 signer digest")
		}
		return nil
	}
	h, err := signatureMethodHash(method, digest)
	d, ok := signatureDigestHash(digest)
	if err != nil || !ok || h != d {
		return fmt.Errorf("signer digest and signature algorithm mismatch")
	}
	return nil
}

// canExcludeSubsequentSignature 判断后续签名描述文件是否允许从覆盖范围中豁免
// 入参: listPath 签名列表路径, sigPath 后续签名描述路径, docRootDir 文档根目录
// 返回: bool 是否允许豁免
func canExcludeSubsequentSignature(listPath, sigPath, docRootDir string) bool {
	if inDocumentContentSubdir(sigPath, docRootDir) {
		return false
	}
	if isSignatureSubdir(path.Dir(listPath), docRootDir) {
		return inSignatureSubdir(sigPath, listPath, sigPath, docRootDir, true)
	}
	return true
}

// canExcludeSignatureValue 判断签名值路径是否允许从文档覆盖扫描中豁免
// 入参: listPath 签名列表路径, sigPath 签名描述路径, valLoc 签名值引用路径, docRootDir 文档根目录, docRequired 文档必需结构与资源集合, after 是否为后续签名
// 返回: string 规范化签名值路径, bool 是否允许豁免
func canExcludeSignatureValue(listPath, sigPath, valLoc, docRootDir string, docRequired map[string]bool, after bool) (string, bool) {
	if strings.TrimSpace(valLoc) == "" {
		return "", false
	}
	valPath := cleanPackagePath(signatureRefPath(sigPath, valLoc))
	ext := strings.ToLower(path.Ext(valPath))
	if !validPackagePath(valPath) || valPath == "OFD.xml" || docRequired[valPath] || ext == ".xml" || ext == ".pdf" || ext == ".ofd" || inDocumentContentSubdir(valPath, docRootDir) {
		return "", false
	}
	if inSignatureSubdir(valPath, listPath, sigPath, docRootDir, after) {
		return valPath, true
	}
	if after && (isSignatureSubdir(path.Dir(listPath), docRootDir) || isSignatureSubdir(path.Dir(sigPath), docRootDir)) {
		return "", false
	}
	switch ext {
	case ".dat", ".sig", ".p7s", ".bin", ".ber", ".der":
		return valPath, true
	default:
		return "", false
	}
}

// canExcludeSignatureSeal 判断签名引用的外置印章路径是否允许从文档目录扫描中豁免
// 入参: listPath 签名列表路径, sigPath 签名描述路径, sealLoc 印章引用路径, docRootDir 文档根目录, docRequired 文档必需结构与资源集合, after 是否为后续签名
// 返回: string 规范化印章路径, bool 是否允许豁免
func canExcludeSignatureSeal(listPath, sigPath, sealLoc, docRootDir string, docRequired map[string]bool, after bool) (string, bool) {
	if strings.TrimSpace(sealLoc) == "" {
		return "", false
	}
	sealPath := cleanPackagePath(signatureRefPath(sigPath, sealLoc))
	ext := strings.ToLower(path.Ext(sealPath))
	if !validPackagePath(sealPath) || sealPath == "OFD.xml" || docRequired[sealPath] || ext == ".xml" || ext == ".pdf" || inDocumentContentSubdir(sealPath, docRootDir) {
		return "", false
	}
	if inSignatureSubdir(sealPath, listPath, sigPath, docRootDir, after) {
		return sealPath, true
	}
	if after && (isSignatureSubdir(path.Dir(listPath), docRootDir) || isSignatureSubdir(path.Dir(sigPath), docRootDir)) {
		return "", false
	}
	if ext == ".esl" || ext == ".dat" {
		return sealPath, true
	}
	return "", false
}

// inSignatureSubdir 判断目标路径是否位于独立于文档根目录的受控签名子目录内
// 入参: target 目标路径, listPath 签名列表路径, sigPath 签名描述路径, docRootDir 文档根目录, after 是否为后续签名
// 返回: bool 是否位于独立签名子目录
func inSignatureSubdir(target, listPath, sigPath, docRootDir string, after bool) bool {
	listDir := path.Dir(listPath)
	if isSignatureSubdir(listDir, docRootDir) && strings.HasPrefix(target, listDir+"/") {
		return true
	}
	sigDir := path.Dir(sigPath)
	if !isSignatureSubdir(sigDir, docRootDir) || !strings.HasPrefix(target, sigDir+"/") {
		return false
	}
	if !after {
		return true
	}
	if isSignatureSubdir(listDir, docRootDir) {
		return false
	}
	base := strings.ToLower(path.Base(sigDir))
	return base == "sign" || base == "signs" || base == "signatures" || strings.HasPrefix(base, "sign_") || strings.HasPrefix(base, "sig_") || strings.HasPrefix(base, "signature_")
}

// isSignatureSubdir 判断目录是否为独立于文档根及业务资源子树的目录
// 入参: dir 待判断目录, docRootDir 文档根目录
// 返回: bool 是否为独立签名子目录
func isSignatureSubdir(dir, docRootDir string) bool {
	if dir == "" || dir == "." || dir == docRootDir || strings.HasPrefix(docRootDir+"/", dir+"/") {
		return false
	}
	return !inDocumentContentSubdir(dir+"/x", docRootDir)
}

// inDocumentContentSubdir 判断路径是否位于文档标准正文、资源或版本子目录内
// 入参: target 包内路径, docRootDir 文档根目录
// 返回: bool 是否位于业务子目录
func inDocumentContentSubdir(target, docRootDir string) bool {
	rel := target
	if docRootDir != "." {
		if !strings.HasPrefix(target, docRootDir+"/") {
			return false
		}
		rel = strings.TrimPrefix(target, docRootDir+"/")
	}
	first, _, found := strings.Cut(rel, "/")
	if !found {
		return false
	}
	switch strings.ToLower(first) {
	case "pages", "res", "attachs", "annots", "annotations", "customtags", "extensions", "temps", "versions", "tpls", "tags", "exts":
		return true
	default:
		return false
	}
}

// isCoverageIDRefKey 判断属性名或元素名是否属于OFD资源ID引用键
// 入参: key 节点或属性本地名
// 返回: bool 是否为资源ID引用键
func isCoverageIDRefKey(key string) bool {
	switch key {
	case "Font", "ResourceID", "Substitution", "ImageMask", "Relative", "DrawParam", "ColorSpace", "DefaultCS", "Thumbnail", "TemplateID", "PageID", "PageRef", "RefId":
		return true
	default:
		return false
	}
}

// covKnownLocalName 将覆盖率扫描关心的OFD节点名映射为编译期常量字符串避免堆分配
// 入参: b 本地标签名字节
// 返回: string 本地标签名
func covKnownLocalName(b []byte) string {
	switch string(b) {
	case "Res":
		return "Res"
	case "Fonts":
		return "Fonts"
	case "Font":
		return "Font"
	case "MultiMedias":
		return "MultiMedias"
	case "MultiMedia":
		return "MultiMedia"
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
	case "Signatures":
		return "Signatures"
	case "Signature":
		return "Signature"
	case "SignedValue":
		return "SignedValue"
	case "Seal":
		return "Seal"
	case "BaseLoc":
		return "BaseLoc"
	case "Extension":
		return "Extension"
	case "Data":
		return "Data"
	case "Annotations":
		return "Annotations"
	case "Page":
		return "Page"
	case "PublicRes":
		return "PublicRes"
	case "DocumentRes":
		return "DocumentRes"
	case "PageRes":
		return "PageRes"
	case "Attachments":
		return "Attachments"
	case "CustomTags":
		return "CustomTags"
	case "Extensions":
		return "Extensions"
	case "DocVersion":
		return "DocVersion"
	case "DocRoot":
		return "DocRoot"
	case "FileList":
		return "FileList"
	case "File":
		return "File"
	case "FileLoc":
		return "FileLoc"
	case "SchemaLoc":
		return "SchemaLoc"
	case "ExtendData":
		return "ExtendData"
	case "FontFile":
		return "FontFile"
	case "MediaFile":
		return "MediaFile"
	case "Profile":
		return "Profile"
	case "ResourceID":
		return "ResourceID"
	case "Substitution":
		return "Substitution"
	case "ImageMask":
		return "ImageMask"
	case "Relative":
		return "Relative"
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
	default:
		return ""
	}
}

// covShouldCaptureText 判断当前元素闭合时是否需要收集直接字符数据
// 入参: rootLocal 根元素本地名, parent 父元素本地名, kind 当前元素本地名, includeAllRes 是否忽略ID追踪, followSignatures 是否追踪签名文件
// 返回: bool 是否需要收集文本
func covShouldCaptureText(rootLocal, parent, kind string, includeAllRes, followSignatures bool) bool {
	if kind == "" {
		return false
	}
	if !includeAllRes && isCoverageIDRefKey(kind) {
		return true
	}
	switch kind {
	case "PublicRes", "DocumentRes", "PageRes", "Attachments", "CustomTags", "Extensions", "Annotations", "FileLoc", "SchemaLoc", "ExtendData", "FontFile", "MediaFile", "Profile":
		return true
	case "DocRoot":
		return rootLocal == "DocVersion"
	case "File":
		return parent == "FileList" && rootLocal == "DocVersion"
	case "SignedValue":
		return followSignatures && rootLocal == "Signature" && parent == "Signature"
	case "BaseLoc":
		return followSignatures && rootLocal == "Signature" && parent == "Seal"
	}
	return false
}

// scanSignatureCoverageFast 使用零反射单遍UTF-8字节扫描提取覆盖率文件与资源ID依赖，遇异常语法返回handled=false回退标准库
// 入参: ctx 取消上下文, data 原始XML字节, includeAllRes 是否忽略ID追踪, followSignatures 是否追踪签名节点, recordID 资源ID回调, add 文件引用回调
// 返回: bool 是否完成快速扫描, error 取消错误
func scanSignatureCoverageFast(ctx context.Context, data []byte, includeAllRes, followSignatures bool, recordID func(ownerID, raw string), add func(loc, resBase, resItemID string, resource, structure, optional bool)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(data) < 3 {
		return false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return false, nil
	}
	type covElemFrame struct {
		fullName  []byte
		local     string
		resItemID string
		nsMark    int
		capture   bool
		text      string
	}
	type covRawAttr struct {
		local  []byte
		val    []byte
		hasAmp bool
	}
	s := fastDocScanner{ctx: ctx, data: data, pos: pos, ns: make([]fastXMLNSBinding, 0, 8)}
	stack := make([]covElemFrame, 0, 16)
	rootLocal, rootSpace, base := "", "", ""
	isRes := false
	hasRoot := false
	d := data
	n := len(d)
	for {
		s.steps++
		if s.steps&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if len(stack) == 0 {
			s.skipWS()
			if s.pos >= n {
				return hasRoot, nil
			}
			if d[s.pos] != '<' {
				return false, nil
			}
		} else {
			lt := bytes.IndexByte(d[s.pos:], '<')
			if lt < 0 {
				return false, nil
			}
			if lt > 0 {
				chunk := d[s.pos : s.pos+lt]
				top := &stack[len(stack)-1]
				if top.capture {
					decoded, ok := decodeXMLTextChunk(chunk)
					if !ok {
						return false, nil
					}
					if top.text == "" {
						top.text = decoded
					} else {
						top.text += decoded
					}
				} else if !validFastXMLCharData(chunk) {
					return false, nil
				}
				s.pos += lt
			}
		}
		if s.pos+1 >= n {
			return false, nil
		}
		next := d[s.pos+1]
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return false, nil
				}
				continue
			}
			if len(stack) > 0 && s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return false, nil
				}
				top := &stack[len(stack)-1]
				if top.capture {
					part := string(d[s.pos+9 : s.pos+9+idx])
					if top.text == "" {
						top.text = part
					} else {
						top.text += part
					}
				}
				s.pos += 9 + idx + 3
				continue
			}
			return false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false, nil
			}
			continue
		}
		if next == '/' {
			if len(stack) == 0 {
				return false, nil
			}
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				return false, nil
			}
			endName := trimRightASCIIWhitespace(d[endStart : endStart+gt])
			top := stack[len(stack)-1]
			if !bytes.Equal(endName, top.fullName) {
				return false, nil
			}
			s.pos = endStart + gt + 1
			if top.capture && top.text != "" {
				parent := ""
				if len(stack) >= 2 {
					parent = stack[len(stack)-2].local
				}
				if !includeAllRes && isCoverageIDRefKey(top.local) {
					recordID(top.resItemID, top.text)
				}
				switch top.local {
				case "PublicRes", "DocumentRes", "PageRes", "Attachments", "CustomTags", "Extensions":
					add(top.text, base, "", false, true, false)
				case "Annotations":
					add(top.text, base, "", false, true, true)
				case "DocRoot":
					if rootLocal == "DocVersion" {
						add(top.text, base, "", false, true, false)
					}
				case "File":
					if parent == "FileList" && rootLocal == "DocVersion" {
						add(top.text, base, "", false, false, false)
					}
				case "FileLoc":
					annotPage := parent == "Page" && rootLocal == "Annotations"
					add(top.text, base, "", false, annotPage, annotPage)
				case "SchemaLoc", "ExtendData":
					add(top.text, base, "", false, false, false)
				case "FontFile", "MediaFile", "Profile":
					add(top.text, base, top.resItemID, true, false, false)
				case "SignedValue":
					if followSignatures && rootLocal == "Signature" && parent == "Signature" {
						add(top.text, base, "", false, false, false)
					}
				case "BaseLoc":
					if followSignatures && rootLocal == "Signature" && parent == "Seal" {
						add(top.text, base, "", false, false, false)
					}
				}
			}
			s.popNS(top.nsMark)
			stack = stack[:len(stack)-1]
			continue
		}
		p := s.pos + 1
		if p >= n || !validFastXMLNameStart(d[p]) {
			return false, nil
		}
		nameStart := p
		colon := -1
		for p < n {
			c := d[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return false, nil
				}
				colon = p
			} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
				return false, nil
			}
			p++
		}
		if p == nameStart || p >= n {
			return false, nil
		}
		fullName := d[nameStart:p]
		var prefix, localBytes []byte
		if colon >= 0 {
			prefix = d[nameStart:colon]
			localBytes = d[colon+1 : p]
			if len(prefix) == 0 || len(localBytes) == 0 || !validFastXMLNameStart(localBytes[0]) {
				return false, nil
			}
		} else {
			localBytes = fullName
		}
		nsMark := len(s.ns)
		var seenAttrs [24][]byte
		seenCount := 0
		var rawAttrs [24]covRawAttr
		rawCount := 0
		var selfEnd bool
		needSpace := false
		for {
			wsStart := p
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if p >= n {
				return false, nil
			}
			if d[p] == '>' {
				p++
				break
			}
			if d[p] == '/' {
				if p+1 >= n || d[p+1] != '>' {
					return false, nil
				}
				selfEnd = true
				p += 2
				break
			}
			if needSpace && p == wsStart {
				return false, nil
			}
			if !validFastXMLNameStart(d[p]) {
				return false, nil
			}
			aStart := p
			aColon := -1
			for p < n {
				c := d[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					if aColon >= 0 {
						return false, nil
					}
					aColon = p
				} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
					return false, nil
				}
				p++
			}
			aEnd := p
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if aEnd == aStart || p >= n || d[p] != '=' {
				return false, nil
			}
			p++
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if p >= n || (d[p] != '"' && d[p] != '\'') {
				return false, nil
			}
			quote := d[p]
			p++
			vStart := p
			hasAmp := false
			for p < n && d[p] != quote {
				b := d[p]
				if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					return false, nil
				}
				if b == '&' {
					hasAmp = true
				}
				p++
			}
			if p >= n {
				return false, nil
			}
			val := d[vStart:p]
			p++
			needSpace = true
			fullAttr := d[aStart:aEnd]
			if seenCount >= len(seenAttrs) {
				return false, nil
			}
			for i := 0; i < seenCount; i++ {
				if bytes.Equal(seenAttrs[i], fullAttr) {
					return false, nil
				}
			}
			seenAttrs[seenCount] = fullAttr
			seenCount++
			if aColon >= 0 {
				aPrefix := d[aStart:aColon]
				aLocal := d[aColon+1 : aEnd]
				if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
					return false, nil
				}
				if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
					uri, ok := decodeXMLAttrValue(val)
					if !ok {
						return false, nil
					}
					s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
					continue
				}
				if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
					return false, nil
				}
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return false, nil
					}
				}
				continue
			}
			aLocal := d[aStart:aEnd]
			if len(aLocal) == 5 && string(aLocal) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return false, nil
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
				continue
			}
			rawAttrs[rawCount] = covRawAttr{local: aLocal, val: val, hasAmp: hasAmp}
			rawCount++
		}
		space, bound := s.lookupNS(prefix)
		if !bound {
			return false, nil
		}
		s.pos = p
		local := covKnownLocalName(localBytes)
		depth := len(stack)
		parent := ""
		resItemID := ""
		if depth == 0 {
			if hasRoot {
				return false, nil
			}
			hasRoot = true
			rootLocal = local
			if rootLocal == "" {
				rootLocal = string(localBytes)
			}
			rootSpace = space
			isRes = rootLocal == "Res"
			if isRes {
				for i := 0; i < rawCount; i++ {
					if string(rawAttrs[i].local) == "BaseLoc" {
						v, ok := decodeXMLAttrValue(rawAttrs[i].val)
						if !ok {
							return false, nil
						}
						base = v
					}
				}
			}
		} else {
			parent = stack[depth-1].local
			resItemID = stack[depth-1].resItemID
		}
		if classifyOFDNamespace(space) == ofdXMLUnknown && space != rootSpace || (!followSignatures && (local == "Signatures" || local == "Signature")) || local == "Data" && parent == "Extension" {
			if !selfEnd && !s.skipElement(fullName) {
				return false, nil
			}
			s.popNS(nsMark)
			continue
		}
		if !includeAllRes && isRes && depth == 2 && editorResourceElement(parent) == local {
			for i := 0; i < rawCount; i++ {
				if string(rawAttrs[i].local) == "ID" {
					v, ok := decodeXMLAttrValue(rawAttrs[i].val)
					if !ok {
						return false, nil
					}
					resItemID = editorResourceID(v)
				}
			}
		}
		for i := 0; i < rawCount; i++ {
			attr := rawAttrs[i]
			aName := string(attr.local)
			idRef := !includeAllRes && aName != "ID" && isCoverageIDRefKey(aName)
			isBaseLoc := aName == "BaseLoc" && local != "Res"
			isLink := aName == "Link" && local == "DrawParam"
			isAnnotFileLoc := aName == "FileLoc" && local == "Page" && rootLocal == "Annotations"
			isProfile := aName == "Profile" && local == "ColorSpace"
			if !idRef && !isBaseLoc && !isLink && !isAnnotFileLoc && !isProfile {
				if attr.hasAmp {
					if _, ok := decodeXMLAttrValue(attr.val); !ok {
						return false, nil
					}
				}
				continue
			}
			valStr, ok := decodeXMLAttrValue(attr.val)
			if !ok {
				return false, nil
			}
			if idRef {
				recordID(resItemID, valStr)
			}
			if isBaseLoc || isLink {
				add(valStr, base, resItemID, isRes, true, false)
			} else if isAnnotFileLoc {
				add(valStr, base, "", false, true, true)
			} else if isProfile {
				add(valStr, base, resItemID, true, false, false)
			}
		}
		if selfEnd {
			s.popNS(nsMark)
			continue
		}
		capture := covShouldCaptureText(rootLocal, parent, local, includeAllRes, followSignatures)
		stack = append(stack, covElemFrame{fullName: fullName, local: local, resItemID: resItemID, nsMark: nsMark, capture: capture})
	}
}

// Error 返回策略拒绝原因
// 返回: string 错误信息
func (e signaturePolicyRejection) Error() string { return e.message }

// appendSignaturePolicyError 追加签名策略错误并避免覆盖既有原因
// 入参: msg 策略错误文本
func (report *SignatureVerifyReport) appendSignaturePolicyError(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	report.PolicyChecked = true
	report.PolicyOK = false
	if report.PolicyError == "" {
		report.PolicyError = msg
		return
	}
	for _, part := range strings.Split(report.PolicyError, "; ") {
		if part == msg {
			return
		}
	}
	report.PolicyError += "; " + msg
}

// applySignaturePolicyError 将实际算法策略拒绝记入报告
// 入参: err 验签错误
func (report *SignatureVerifyReport) applySignaturePolicyError(err error) {
	var rejection signaturePolicyRejection
	if errors.As(err, &rejection) {
		report.appendSignaturePolicyError(rejection.Error())
	}
}

// applySignaturePolicy 应用版本和算法限制
// 入参: o 验签选项, ofdVersion OFD版本, sesVersion SES版本, method 签名算法, digest 摘要算法
func (report *SignatureVerifyReport) applySignaturePolicy(o *signatureVerifyOptions, ofdVersion string, sesVersion int, method, digest string) {
	if o.Policy == nil {
		return
	}
	if !report.PolicyChecked {
		report.PolicyChecked, report.PolicyOK = true, true
	}
	p := o.Policy
	if len(p.OFDVersions) != 0 && !signatureStringAllowed(ofdVersion, p.OFDVersions) {
		report.appendSignaturePolicyError(fmt.Sprintf("OFD version rejected: %s", ofdVersion))
	}
	if sesVersion != 0 && len(p.SESVersions) != 0 {
		allowed := false
		for _, v := range p.SESVersions {
			allowed = allowed || v == sesVersion
		}
		if !allowed {
			report.appendSignaturePolicyError(fmt.Sprintf("SES version rejected: %d", sesVersion))
		}
	}
	if err := signatureAlgorithmPolicy(p, method, digest); err != nil {
		report.appendSignaturePolicyError(err.Error())
	}
}

// applySignatureCoverage 区分引用摘要通过和文档覆盖完整
// 入参: ctx 取消上下文, report 验签报告, listPath 签名列表路径, sigList 已解析签名列表, sigFile 当前签名描述, o 验签选项
func (r *Reader) applySignatureCoverage(ctx context.Context, report *SignatureVerifyReport, listPath string, sigList *Signatures, sigFile *SignatureFile, o *signatureVerifyOptions) {
	if ctx == nil {
		ctx = context.Background()
	}
	covered := make(map[string]bool)
	failed := make(map[string]bool)
	for _, ref := range report.References {
		p := cleanPackagePath(ref.Path)
		actual := r.resolvePackagePath(p)
		if ref.Checked && ref.OK && ref.Error == "" {
			if !failed[p] && !failed[actual] {
				covered[p] = true
				covered[actual] = true
			}
		} else {
			failed[p] = true
			failed[actual] = true
			delete(covered, p)
			delete(covered, actual)
		}
	}
	for name := range covered {
		report.CoveredFiles = append(report.CoveredFiles, name)
	}
	sort.Strings(report.CoveredFiles)
	if o.Policy == nil || !o.Policy.RequireDocumentCoverage && len(o.Policy.RequiredFiles) == 0 {
		return
	}
	report.CoverageChecked, report.CoverageOK = true, true
	if err := ctx.Err(); err != nil {
		report.CoverageOK, report.CoverageError = false, err.Error()
		return
	}
	required := make(map[string]bool)
	for _, name := range o.Policy.RequiredFiles {
		required[r.resolvePackagePath(name)] = true
	}
	if o.Policy.RequireDocumentCoverage {
		root := path.Dir(cleanPackagePath(o.DocRoot))
		cleanList := r.resolvePackagePath(listPath)
		list := sigList
		if list == nil {
			if listData, err := r.readFileViewContext(ctx, cleanList); err == nil {
				var parsed Signatures
				if xml.Unmarshal(listData, &parsed) == nil {
					list = &parsed
				}
			}
		}
		base, baseErr := r.resolveSignatureCoverageBase(ctx, cleanList, list, o)
		if baseErr != nil {
			report.CoverageOK, report.CoverageError = false, baseErr.Error()
			return
		}
		if base.coverageErr != "" {
			report.CoverageOK, report.CoverageError = false, base.coverageErr
		}
		contentRequired := base.contentRequired
		docRequired := base.docRequired
		excluded := make(map[string]bool)
		if !contentRequired[cleanList] {
			excluded[cleanList] = true
		}
		loadSigFile := func(target string) (*SignatureFile, error) {
			if cached, ok := o.getSigFile(target); ok {
				return cached, nil
			}
			raw, err := r.readFileViewContext(ctx, target)
			if err != nil {
				return nil, err
			}
			parsed, err := parseSignatureFile(raw)
			if err != nil {
				return nil, err
			}
			o.putSigFile(target, parsed)
			return parsed, nil
		}
		name := r.resolvePackagePath(signatureRefPath(listPath, report.BaseLoc))
		file := sigFile
		if file == nil {
			var err error
			file, err = loadSigFile(name)
			if err != nil {
				report.CoverageOK = false
				report.CoverageError = err.Error()
				return
			}
		} else {
			o.putSigFile(name, file)
		}
		if !contentRequired[name] {
			excluded[name] = true
		}
		if valPath, ok := canExcludeSignatureValue(cleanList, name, file.SignedValue, root, contentRequired, false); ok {
			excluded[r.resolvePackagePath(valPath)] = true
		}
		if sealPath, ok := canExcludeSignatureSeal(cleanList, name, file.SignedInfo.Seal.BaseLoc, root, contentRequired, false); ok {
			excluded[r.resolvePackagePath(sealPath)] = true
		}
		if list != nil {
			versionScope := base.versionScope
			if versionScope == nil && r.versionInfo != nil {
				versionScope, _ = r.buildVersionSignatureScope(ctx, cleanList, *list)
			}
			after := false
			for _, entry := range list.List {
				if err := ctx.Err(); err != nil {
					report.CoverageOK, report.CoverageError = false, err.Error()
					return
				}
				entryPath := r.resolvePackagePath(signatureRefPath(listPath, entry.BaseLoc))
				if versionScope != nil && !r.versionSignatureMatches(ctx, versionScope, entry) {
					if validPackagePath(entryPath) && !contentRequired[entryPath] {
						excluded[entryPath] = true
						if entryFile, err := loadSigFile(entryPath); err == nil {
							if valPath := r.resolvePackagePath(signatureRefPath(entryPath, entryFile.SignedValue)); validPackagePath(valPath) && !contentRequired[valPath] {
								excluded[valPath] = true
							}
							if sealPath := r.resolvePackagePath(signatureRefPath(entryPath, entryFile.SignedInfo.Seal.BaseLoc)); validPackagePath(sealPath) && !contentRequired[sealPath] {
								excluded[sealPath] = true
							}
						}
					}
					continue
				}
				if !after {
					if entryPath == name && (report.ID == "" || entry.ID == report.ID) {
						after = true
					}
					continue
				}
				if !validPackagePath(entryPath) || entryPath == "OFD.xml" || contentRequired[entryPath] || !strings.EqualFold(path.Ext(entryPath), ".xml") {
					continue
				}
				if entryFile, err := loadSigFile(entryPath); err == nil && canExcludeSubsequentSignature(cleanList, entryPath, root) {
					if !docRequired[entryPath] || inSignatureSubdir(entryPath, cleanList, entryPath, root, true) {
						excluded[entryPath] = true
					}
					if valPath, ok := canExcludeSignatureValue(cleanList, entryPath, entryFile.SignedValue, root, contentRequired, true); ok {
						actualVal := r.resolvePackagePath(valPath)
						if !docRequired[actualVal] || inSignatureSubdir(valPath, cleanList, entryPath, root, true) {
							excluded[actualVal] = true
						}
					}
					if sealPath, ok := canExcludeSignatureSeal(cleanList, entryPath, entryFile.SignedInfo.Seal.BaseLoc, root, contentRequired, true); ok {
						actualSeal := r.resolvePackagePath(sealPath)
						if !docRequired[actualSeal] || inSignatureSubdir(sealPath, cleanList, entryPath, root, true) {
							excluded[actualSeal] = true
						}
					}
				}
			}
		}
		for item := range docRequired {
			if !excluded[item] || contentRequired[item] {
				required[item] = true
			}
		}
		if r.versionInfo == nil {
			otherOwned := base.otherOwned
			multiDoc := r.ofd != nil && len(r.ofd.DocBody) > 1
			include := func(item string) {
				clean := cleanPackagePath(item)
				if clean == "" || clean == "." || strings.HasSuffix(item, "/") || excluded[clean] || otherOwned[clean] {
					return
				}
				if !multiDoc || root == "." || strings.HasPrefix(clean, root+"/") {
					required[clean] = true
				}
			}
			if r.fastZip != nil && r.zip == nil {
				for i := range r.fastZip.fileCount() {
					include(r.fastZip.name(i))
				}
			} else {
				for item, idx := range r.fileIndex {
					if !r.zip.File[idx].FileInfo().IsDir() {
						include(item)
					}
				}
			}
			for item := range r.files {
				include(item)
			}
			if src := r.encryptedSource(); src != nil {
				for _, item := range src.names() {
					include(item)
				}
			}
		}
	}
	for name := range required {
		if !covered[name] {
			report.UncoveredFiles = append(report.UncoveredFiles, name)
		}
	}
	sort.Strings(report.UncoveredFiles)
	report.CoverageOK = report.CoverageOK && len(report.UncoveredFiles) == 0
}

// resolveSignatureCoverageBase 按文档视图单飞计算并复用只读覆盖率基线集合
// 入参: ctx 取消上下文, cleanList 规范化签名列表路径, list 已解析签名列表, o 验签选项
// 返回: *signatureCoverageBase 只读覆盖率基线, error 取消错误
func (r *Reader) resolveSignatureCoverageBase(ctx context.Context, cleanList string, list *Signatures, o *signatureVerifyOptions) (*signatureCoverageBase, error) {
	if o == nil || o.coverageCache == nil {
		return r.computeSignatureCoverageBase(ctx, cleanList, list, o), ctx.Err()
	}
	key := signatureCoverageKey{docIndex: o.DocIndex, docRoot: o.DocRoot, versionID: o.VersionID, listPath: cleanList}
	cache := o.coverageCache
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cache.mu.Lock()
		if call, exists := cache.entries[key]; exists {
			cache.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if call.canceled {
				continue
			}
			return call.base, nil
		}
		call := &signatureCoverageCall{done: make(chan struct{})}
		cache.entries[key] = call
		cache.mu.Unlock()
		base := r.computeSignatureCoverageBase(ctx, cleanList, list, o)
		canceled := ctx.Err() != nil
		cache.mu.Lock()
		call.base = base
		call.canceled = canceled
		if canceled {
			delete(cache.entries, key)
		}
		close(call.done)
		cache.mu.Unlock()
		if canceled {
			return nil, ctx.Err()
		}
		return base, nil
	}
}

// computeSignatureCoverageBase 计算当前文档视图的覆盖率必需集合、版本作用域与多文档异属集合
// 入参: ctx 取消上下文, cleanList 规范化签名列表路径, list 已解析签名列表, o 验签选项
// 返回: *signatureCoverageBase 只读覆盖率基线
func (r *Reader) computeSignatureCoverageBase(ctx context.Context, cleanList string, list *Signatures, o *signatureVerifyOptions) *signatureCoverageBase {
	base := &signatureCoverageBase{
		contentRequired: map[string]bool{r.resolvePackagePath("OFD.xml"): true},
	}
	if r.ofd != nil && o.DocIndex >= 0 && o.DocIndex < len(r.ofd.DocBody) {
		if cover := strings.TrimSpace(r.ofd.DocBody[o.DocIndex].DocInfo.Cover); cover != "" {
			coverPath := r.resolvePackagePath(resolveResourcePath("OFD.xml", "", cover))
			if validPackagePath(coverPath) {
				base.contentRequired[coverPath] = true
			}
		}
	}
	if err := r.signatureCoverageReferences(ctx, o.DocRoot, base.contentRequired); err != nil {
		base.coverageErr = err.Error()
	}
	base.docRequired = make(map[string]bool, len(base.contentRequired))
	maps.Copy(base.docRequired, base.contentRequired)
	if r.versionInfo != nil && strings.TrimSpace(r.versionInfo.Location) != "" {
		versionPath := r.resolvePackagePath(r.versionInfo.Location)
		if validPackagePath(versionPath) {
			base.contentRequired[versionPath] = true
			base.docRequired[versionPath] = true
			if err := r.signatureCoverageReferences(ctx, versionPath, base.docRequired); err != nil && base.coverageErr == "" {
				base.coverageErr = err.Error()
			}
		}
	} else if r.ofd != nil && o.DocIndex >= 0 && o.DocIndex < len(r.ofd.DocBody) && r.ofd.DocBody[o.DocIndex].versioned {
		versions, err := r.DocumentVersionsContext(ctx)
		if err != nil {
			if base.coverageErr == "" {
				base.coverageErr = err.Error()
			}
		} else {
			for _, ver := range versions {
				verPath := r.resolvePackagePath(ver.Location)
				if validPackagePath(verPath) {
					base.docRequired[verPath] = true
					if err := r.signatureCoverageReferences(ctx, verPath, base.docRequired); err != nil && base.coverageErr == "" {
						base.coverageErr = err.Error()
					}
				}
			}
		}
	}
	if r.versionInfo != nil && list != nil {
		base.versionScope, _ = r.buildVersionSignatureScope(ctx, cleanList, *list)
	}
	if r.versionInfo == nil && r.ofd != nil && len(r.ofd.DocBody) > 1 {
		var otherIndexes []int
		for idx := range r.ofd.DocBody {
			if idx != o.DocIndex {
				otherIndexes = append(otherIndexes, idx)
			}
		}
		if deps, _, err := r.documentDependencies(ctx, otherIndexes...); err == nil {
			base.otherOwned = deps
		}
	}
	return base
}

// signatureCoverageReferences 收集标准OFD引用的传递闭包且包含跨文档资源与版本清单
// 入参: ctx 取消上下文, root 文档或版本入口, required 待补充的必需文件集合
// 返回: error 引用文件无法读取、解析或取消时的错误
func (r *Reader) signatureCoverageReferences(ctx context.Context, root string, required map[string]bool) error {
	return r.signatureCoverageReferencesMulti(ctx, []string{root}, required, false, false)
}

// signatureCoverageReferencesMulti 从多入口收集OFD引用传递闭包，支持零反射字节扫描与O(V+E)资源闭包展开
// 入参: ctx 取消上下文, roots 入口路径列表, required 待补充必需文件集合, includeAllRes 是否无条件包含全部资源文件, followSignatures 是否沿签名列表追踪签名文件
// 返回: error 引用文件无法读取、解析或取消时的错误
func (r *Reader) signatureCoverageReferencesMulti(ctx context.Context, roots []string, required map[string]bool, includeAllRes, followSignatures bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	type pendingResFile struct {
		resolved  string
		structure bool
	}
	queue := make([]string, 0, len(roots)+8)
	for _, root := range roots {
		if resolved := r.resolvePackagePath(root); validPackagePath(resolved) {
			queue = append(queue, resolved)
		}
	}
	seen := make(map[string]bool, len(queue)*4)
	var usedIDs map[string]bool
	var resDeps map[string][]string
	var pendingByID map[string][]pendingResFile
	var idQueue []string
	if !includeAllRes {
		usedIDs = make(map[string]bool)
		resDeps = make(map[string][]string)
		pendingByID = make(map[string][]pendingResFile)
	}
	markUsedID := func(id string) {
		if !usedIDs[id] {
			usedIDs[id] = true
			idQueue = append(idQueue, id)
		}
	}
	recordID := func(ownerID, raw string) {
		if includeAllRes {
			return
		}
		id := editorResourceID(raw)
		if id == "" {
			return
		}
		if ownerID == "" || usedIDs[ownerID] {
			markUsedID(id)
			return
		}
		resDeps[ownerID] = append(resDeps[ownerID], id)
	}
	for {
		for head := 0; head < len(queue); head++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := queue[head]
			if seen[name] {
				continue
			}
			seen[name], required[name] = true, true
			data, release, err := r.readFileViewPooledContext(ctx, name)
			if err != nil {
				return err
			}
			trimmed := bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
			if !bytes.HasPrefix(bytes.TrimSpace(trimmed), []byte("<")) {
				release()
				continue
			}
			add := func(loc, resBase, resItemID string, resource, structure, optional bool) {
				if strings.TrimSpace(loc) == "" {
					return
				}
				baseLoc := ""
				if resource {
					baseLoc = resBase
				}
				resolved := r.resolvePackagePath(resolveResourcePath(name, baseLoc, loc))
				if !validPackagePath(resolved) || optional && !r.hasPackageFile(resolved) {
					return
				}
				if !includeAllRes && resource && resItemID != "" && !usedIDs[resItemID] {
					pendingByID[resItemID] = append(pendingByID[resItemID], pendingResFile{resolved: resolved, structure: structure})
					return
				}
				required[resolved] = true
				if structure && !seen[resolved] {
					if followSignatures && !r.hasPackageFile(resolved) {
						return
					}
					queue = append(queue, resolved)
				}
			}
			handled, fastErr := scanSignatureCoverageFast(ctx, data, includeAllRes, followSignatures, recordID, add)
			if fastErr != nil {
				release()
				return fastErr
			}
			if handled {
				release()
				continue
			}
			var node signatureCoverageNode
			unmarshalErr := xml.Unmarshal(trimmed, &node)
			release()
			if unmarshalErr != nil {
				return fmt.Errorf("coverage XML %s: %w", name, unmarshalErr)
			}
			isRes := node.XMLName.Local == "Res"
			base := ""
			if isRes {
				for _, attr := range node.Attrs {
					if attr.Name.Local == "BaseLoc" {
						base = attr.Value
					}
				}
			}
			var walk func(signatureCoverageNode, string, string, int)
			walk = func(current signatureCoverageNode, parent, resItemID string, depth int) {
				kind := current.XMLName.Local
				if !ofdXMLChild(node.XMLName, current.XMLName) || classifyOFDNamespace(current.XMLName.Space) == ofdXMLUnknown && current.XMLName.Space != node.XMLName.Space || (!followSignatures && (kind == "Signatures" || kind == "Signature")) || kind == "Data" && parent == "Extension" {
					return
				}
				if !includeAllRes && isRes && depth == 2 && editorResourceElement(parent) == kind {
					for _, attr := range current.Attrs {
						if attr.Name.Space == "" && attr.Name.Local == "ID" {
							resItemID = editorResourceID(attr.Value)
						}
					}
				}
				for _, attr := range current.Attrs {
					if attr.Name.Space != "" {
						continue
					}
					if !includeAllRes && attr.Name.Local != "ID" && isCoverageIDRefKey(attr.Name.Local) {
						recordID(resItemID, attr.Value)
					}
					if attr.Name.Local == "BaseLoc" && kind != "Res" || attr.Name.Local == "Link" && kind == "DrawParam" {
						add(attr.Value, base, resItemID, isRes, true, false)
					} else if attr.Name.Local == "FileLoc" && kind == "Page" && node.XMLName.Local == "Annotations" {
						add(attr.Value, base, "", false, true, true)
					} else if attr.Name.Local == "Profile" && kind == "ColorSpace" {
						add(attr.Value, base, resItemID, true, false, false)
					}
				}
				if !includeAllRes && isCoverageIDRefKey(kind) {
					recordID(resItemID, current.Text)
				}
				switch kind {
				case "PublicRes", "DocumentRes", "PageRes", "Attachments", "CustomTags", "Extensions":
					add(current.Text, base, "", false, true, false)
				case "Annotations":
					add(current.Text, base, "", false, true, true)
				case "DocRoot":
					if node.XMLName.Local == "DocVersion" {
						add(current.Text, base, "", false, true, false)
					}
				case "File":
					if parent == "FileList" && node.XMLName.Local == "DocVersion" {
						add(current.Text, base, "", false, false, false)
					}
				case "FileLoc":
					annotPage := parent == "Page" && node.XMLName.Local == "Annotations"
					add(current.Text, base, "", false, annotPage, annotPage)
				case "SchemaLoc", "ExtendData":
					add(current.Text, base, "", false, false, false)
				case "FontFile", "MediaFile", "Profile":
					add(current.Text, base, resItemID, true, false, false)
				case "SignedValue":
					if followSignatures && node.XMLName.Local == "Signature" && parent == "Signature" {
						add(current.Text, base, "", false, false, false)
					}
				case "BaseLoc":
					if followSignatures && node.XMLName.Local == "Signature" && parent == "Seal" {
						add(current.Text, base, "", false, false, false)
					}
				}
				for _, child := range current.Children {
					walk(child, kind, resItemID, depth+1)
				}
			}
			walk(node, "", "", 0)
		}
		queue = queue[:0]
		if includeAllRes {
			break
		}
		for i := 0; i < len(idQueue); i++ {
			id := idQueue[i]
			for _, dep := range resDeps[id] {
				if !usedIDs[dep] {
					usedIDs[dep] = true
					idQueue = append(idQueue, dep)
				}
			}
			if items, ok := pendingByID[id]; ok {
				for _, item := range items {
					required[item.resolved] = true
					if item.structure && !seen[item.resolved] {
						queue = append(queue, item.resolved)
					}
				}
				delete(pendingByID, id)
			}
		}
		idQueue = idQueue[:0]
		if len(queue) == 0 {
			break
		}
	}
	return nil
}
