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
	"bytes"
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"math/big"
	"time"

	"github.com/emmansun/gmsm/smx509"
)

// CMS时间戳内容、签名属性及签署证书属性的对象标识
const (
	signTimestampContent = "1.2.840.113549.1.9.16.1.4"
	signTimestampAttr    = "1.2.840.113549.1.9.16.2.14"
	signContentCMS       = "1.2.840.113549.1.7.2"
	signAttrContentType  = "1.2.840.113549.1.9.3"
	signAttrESS          = "1.2.840.113549.1.9.16.2.12"
	signAttrESSV2        = "1.2.840.113549.1.9.16.2.47"
)

// SignatureTimestampRequest 外部时间戳证据请求
// Data为完整SignedValue文件字节, 回调返回的RFC3161令牌须绑定Data
type SignatureTimestampRequest struct {
	DocIndex    int
	SignatureID string
	Data        []byte
}

// SignatureTimestampOptions 离线RFC3161时间戳验证选项
// Tokens及Fetch返回的令牌绑定完整SignedValue, 内嵌令牌绑定所属签名值
// Fetch仅提供证据, 本库不主动联网, TrustCerts须由调用方显式提供
type SignatureTimestampOptions struct {
	Tokens       [][]byte
	TrustCerts   [][]byte
	Certificates [][]byte
	Fetch        func(context.Context, SignatureTimestampRequest) ([][]byte, error)
	Required     bool
	PolicyOID    string
	Nonce        *big.Int
	VerifyTime   *time.Time
}

// SignatureTimestampReport 时间戳验证报告
// Time只表示令牌声明时间, 仅Valid、CertTrustChecked与CertTrustOK均为true时可作为可信时间使用
type SignatureTimestampReport struct {
	tsaName            asn1.RawValue
	Time               time.Time
	PolicyOID          string
	SerialNumber       string
	Nonce              *big.Int
	Signer             SignatureCertInfo
	BindingChecked     bool
	BindingOK          bool
	SignedValueChecked bool
	SignedValueOK      bool
	CertTrustChecked   bool
	CertTrustOK        bool
	CertTimeChecked    bool
	CertTimeOK         bool
	Valid              bool
	Error              string
}

// signatureTimestampEvidence 保存时间戳令牌及其绑定数据
type signatureTimestampEvidence struct {
	Token   []byte
	Data    []byte
	AltData [][]byte
	ForSeal bool
}

// VerifySignatureTimestamp 验证RFC3161令牌与原始字节的绑定
// 入参: token DER编码TimeStampToken, data 被时间戳保护的原始字节, options 验证选项
// 返回: SignatureTimestampReport 验证报告
func VerifySignatureTimestamp(token, data []byte, options SignatureTimestampOptions) (report SignatureTimestampReport) {
	return VerifySignatureTimestampContext(context.Background(), token, data, options)
}

// VerifySignatureTimestampContext 按取消上下文验证RFC3161令牌与原始字节的绑定
// 入参: ctx 取消上下文，nil使用后台上下文, token DER编码TimeStampToken, data 被时间戳保护的原始字节, options 验证选项
// 返回: SignatureTimestampReport 验证报告
func VerifySignatureTimestampContext(ctx context.Context, token, data []byte, options SignatureTimestampOptions) (report SignatureTimestampReport) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		report.Error = err.Error()
		return report
	}
	report = verifyTimestampToken(token, data, nil, options, false, &SignaturePolicy{RejectWeakAlgorithms: true})
	if err := ctx.Err(); err != nil {
		report.Valid = false
		report.Error = err.Error()
	}
	return report
}

// WithSignatureTimestamp 设置离线时间戳验证
// 入参: options 时间戳选项
// 返回: SignatureVerifyOption 验签选项
func WithSignatureTimestamp(options SignatureTimestampOptions) SignatureVerifyOption {
	options.Tokens = cloneSignatureEvidence(options.Tokens)
	options.TrustCerts = appendSignatureCerts(nil, options.TrustCerts...)
	options.Certificates = appendSignatureCerts(nil, options.Certificates...)
	if options.Nonce != nil {
		options.Nonce = new(big.Int).Set(options.Nonce)
	}
	if options.VerifyTime != nil {
		t := *options.VerifyTime
		options.VerifyTime = &t
	}
	return func(o *signatureVerifyOptions) { o.Timestamp = &options }
}

// verifyTimestampToken 验证时间戳令牌并按场景控制未配置信任根时的策略
// 入参: token DER编码令牌, data 主保护字节, altData 备选保护字节, options 验证选项, allowUntrusted 是否允许未提供信任根时仅校验完整性, policy 算法策略
// 返回: SignatureTimestampReport 验证报告
func verifyTimestampToken(token, data []byte, altData [][]byte, options SignatureTimestampOptions, allowUntrusted bool, policy *SignaturePolicy) (report SignatureTimestampReport) {
	err := verifySignatureTimestamp(token, data, altData, options, allowUntrusted, policy, &report)
	if err != nil {
		report.Error = err.Error()
	}
	trustOK := report.CertTrustChecked && report.CertTrustOK || allowUntrusted && !report.CertTrustChecked
	report.Valid = err == nil && report.BindingChecked && report.BindingOK && report.SignedValueChecked && report.SignedValueOK && trustOK && report.CertTimeChecked && report.CertTimeOK
	return report
}

// cloneSignatureEvidence 深拷贝离线证据
// 入参: values 原证据列表
// 返回: [][]byte 独立证据列表
func cloneSignatureEvidence(values [][]byte) [][]byte {
	out := make([][]byte, len(values))
	for i := range values {
		out[i] = bytes.Clone(values[i])
	}
	return out
}

// verifySignatureTimestamp 检查令牌绑定、签名与TSA信任
// 入参: token 令牌DER, data 原始字节, altData 备选绑定字节, o 验证选项, allowUntrusted 未提供信任根时是否跳过信任链强制要求, policy 算法策略, report 结果
// 返回: error 验证错误
func verifySignatureTimestamp(token, data []byte, altData [][]byte, o SignatureTimestampOptions, allowUntrusted bool, policy *SignaturePolicy, report *SignatureTimestampReport) error {
	if hasBERIndefiniteOrConstructedOctet(token) {
		normalized, err := berToDefinite(token)
		if err != nil {
			return fmt.Errorf("invalid RFC3161 CMS token")
		}
		token = normalized
	}
	oid, content, present, err := parseGBTContentInfoBytes(token)
	if err != nil || !present || oid != signContentCMS && oid != signContentSignedData {
		return fmt.Errorf("invalid RFC3161 CMS token")
	}
	items, ok := asn1Children(content.Bytes)
	if !ok || len(items) < 4 {
		return fmt.Errorf("invalid timestamp signed data")
	}
	version, err := asn1Integer(items[0])
	if err != nil || version != 1 && version != 3 {
		return fmt.Errorf("unsupported timestamp CMS version")
	}
	oid, value, present, err := parseGBTContentInfo(items[2])
	if err != nil || !present || oid != signTimestampContent {
		return fmt.Errorf("invalid TSTInfo content type")
	}
	tst, err := asn1OctetString(value)
	if err != nil {
		return err
	}
	if err := verifyTimestampInfo(tst, data, altData, o, policy, report); err != nil {
		return err
	}
	certs := appendSignatureCerts(nil, o.Certificates...)
	idx := 3
	if items[idx].Class == asn1.ClassContextSpecific && items[idx].Tag == 0 {
		parsed, err := parseGBTCertificates(items[idx])
		if err != nil {
			return err
		}
		for _, cert := range parsed {
			certs = append(certs, cert.Raw)
		}
		idx++
	}
	if idx < len(items) && items[idx].Class == asn1.ClassContextSpecific && items[idx].Tag == 1 {
		idx++
	}
	if idx != len(items)-1 || items[idx].Tag != asn1.TagSet || items[idx].Class != asn1.ClassUniversal {
		return fmt.Errorf("invalid timestamp signer set")
	}
	signers, err := parseGBTSignerInfos(items[idx])
	if err != nil || len(signers) != 1 {
		return fmt.Errorf("timestamp requires one signer")
	}
	signer := signers[0]
	if err := signatureSignerDigest(signer.SignatureAlg, signer.DigestAlg); err != nil {
		return err
	}
	algorithms, ok := asn1Children(items[1].Bytes)
	if !ok || items[1].Tag != asn1.TagSet || len(algorithms) != 1 {
		return fmt.Errorf("invalid timestamp digest set")
	}
	digestAlg, err := parseGBTAlgorithm(algorithms[0])
	if err != nil || !signatureDigestEquivalent(digestAlg, signer.DigestAlg) {
		return fmt.Errorf("timestamp digest set mismatch")
	}
	if err := signatureAlgorithmPolicy(policy, signer.SignatureAlg, signer.DigestAlg); err != nil {
		return err
	}
	attrs, err := signatureAuthenticatedAttributes(signer.AuthAttrs)
	if err != nil {
		return err
	}
	ct, err := asn1OIDString(attrs[signAttrContentType])
	if err != nil || ct != signTimestampContent {
		return fmt.Errorf("timestamp content-type attribute mismatch")
	}
	digest, err := signatureDigest(signer.DigestAlg, tst)
	if err != nil || !bytes.Equal(digest, signer.AttrDigest) {
		return fmt.Errorf("timestamp content digest mismatch")
	}
	var cert []byte
	for _, raw := range certs {
		c, err := parseSignatureCertificate(raw)
		if err != nil {
			continue
		}
		var hit bool
		if signer.Version == 3 {
			hit = len(signer.SubjectKeyID) != 0 && bytes.Equal(c.SubjectKeyId, signer.SubjectKeyID)
		} else {
			hit = len(signer.Issuer) != 0 && c.SerialNumber != nil && signer.Serial != nil && bytes.Equal(c.RawIssuer, signer.Issuer) && c.SerialNumber.Cmp(signer.Serial) == 0
		}
		if hit {
			if cert != nil && !bytes.Equal(cert, raw) {
				return fmt.Errorf("ambiguous TSA certificate")
			}
			cert = raw
		}
	}
	if cert == nil {
		return fmt.Errorf("TSA certificate not found")
	}
	if err := verifyTimestampESS(attrs, cert, policy); err != nil {
		return err
	}
	c, err := parseSignatureCertificate(cert)
	if err != nil {
		return err
	}
	if len(report.tsaName.FullBytes) != 0 && (report.tsaName.Class != asn1.ClassContextSpecific || report.tsaName.Tag != 4 || !bytes.Equal(report.tsaName.Bytes, c.RawSubject)) {
		return fmt.Errorf("unsupported or mismatched TSTInfo TSA name")
	}
	critical := false
	for _, extension := range c.Extensions {
		if extension.Id.String() == "2.5.29.37" {
			critical = extension.Critical
		}
	}
	if !critical || len(c.UnknownExtKeyUsage) != 0 || len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != smx509.ExtKeyUsageTimeStamping {
		return fmt.Errorf("TSA certificate requires exclusive critical timestamping usage")
	}
	report.Signer = signatureCertInfo(cert)
	report.SignedValueChecked = true
	if isSM2SignatureMethod(signer.SignatureAlg) {
		pub, err := parseSM2PublicKeyFromCert(cert)
		if err != nil {
			return err
		}
		report.SignedValueOK = verifySM2Signature(pub, nil, signer.AuthAttrs, signer.Signature)
	} else if signatureMethodText(signer.SignatureAlg) == "1.2.840.113549.1.1.10" {
		report.SignedValueOK, err = verifyRSAPSSSignature(signer.SignatureAlgRaw, signer.DigestAlg, cert, signer.AuthAttrs, signer.Signature)
		if err != nil {
			return err
		}
	} else {
		report.SignedValueOK, err = verifyPublicKeySignature(signer.SignatureAlg, signer.DigestAlg, cert, signer.AuthAttrs, signer.Signature)
		if err != nil {
			return err
		}
	}
	if !report.SignedValueOK {
		return fmt.Errorf("invalid timestamp signature")
	}
	report.CertTimeChecked = true
	report.CertTimeOK = timeInRange(report.Time, c.NotBefore, c.NotAfter)
	if !report.CertTimeOK {
		return fmt.Errorf("TSA certificate not valid at timestamp time")
	}
	trusts := appendSignatureCerts(nil, o.TrustCerts...)
	if len(trusts) == 0 {
		if allowUntrusted {
			return nil
		}
		return fmt.Errorf("timestamp trust certificates not provided")
	}
	report.CertTrustChecked = true
	report.CertTrustOK = verifySignatureCertificateChain(c, certs, trusts, report.Time, smx509.ExtKeyUsageTimeStamping) == nil
	if !report.CertTrustOK {
		return fmt.Errorf("untrusted TSA certificate")
	}
	return nil
}

// verifyTimestampInfo 验证TSTInfo及可选nonce和策略
// 入参: data TSTInfo字节, bound 主被保护字节, altBounds 备选被保护字节, o 验证选项, policy 算法策略, report 结果
// 返回: error 验证错误
func verifyTimestampInfo(data, bound []byte, altBounds [][]byte, o SignatureTimestampOptions, policy *SignaturePolicy, report *SignatureTimestampReport) error {
	var raw asn1.RawValue
	rest, err := asn1.Unmarshal(data, &raw)
	if err != nil || len(rest) != 0 || raw.Tag != asn1.TagSequence {
		return fmt.Errorf("invalid TSTInfo")
	}
	items, ok := asn1Children(raw.Bytes)
	if !ok || len(items) < 5 {
		return fmt.Errorf("invalid TSTInfo fields")
	}
	v, err := asn1Integer(items[0])
	if err != nil || v != 1 {
		return fmt.Errorf("unsupported TSTInfo version")
	}
	report.PolicyOID, err = asn1OIDString(items[1])
	if err != nil {
		return err
	}
	if o.PolicyOID != "" && o.PolicyOID != report.PolicyOID {
		return fmt.Errorf("timestamp policy mismatch")
	}
	imprint, ok := asn1Children(items[2].Bytes)
	if !ok || len(imprint) != 2 {
		return fmt.Errorf("invalid timestamp imprint")
	}
	method, err := parseGBTAlgorithm(imprint[0])
	if err != nil {
		return err
	}
	if err := signatureAlgorithmPolicy(policy, "", method); err != nil {
		return err
	}
	want, err := asn1OctetString(imprint[1])
	if err != nil {
		return err
	}
	got, err := signatureDigest(method, bound)
	if err != nil {
		return err
	}
	matched := bytes.Equal(want, got)
	for _, alt := range altBounds {
		if matched {
			break
		}
		altGot, altErr := signatureDigest(method, alt)
		if altErr == nil && bytes.Equal(want, altGot) {
			matched = true
		}
	}
	report.BindingChecked, report.BindingOK = true, matched
	if !report.BindingOK {
		return fmt.Errorf("timestamp message imprint mismatch")
	}
	serial, err := asn1IntegerBig(items[3])
	if err != nil || serial.Sign() < 0 {
		return fmt.Errorf("invalid timestamp serial")
	}
	report.SerialNumber = serial.String()
	if items[4].Tag != asn1.TagGeneralizedTime {
		return fmt.Errorf("invalid timestamp generalized time")
	}
	report.Time, err = asn1Time(items[4])
	if err != nil {
		return err
	}
	var accuracyDur time.Duration
	previous := -1
	for _, item := range items[5:] {
		order := -1
		switch {
		case item.Class == asn1.ClassUniversal && item.Tag == asn1.TagSequence:
			order = 0
			var accuracy struct {
				Seconds int `asn1:"optional"`
				Millis  int `asn1:"optional,tag:0"`
				Micros  int `asn1:"optional,tag:1"`
			}
			rest, err := asn1.Unmarshal(item.FullBytes, &accuracy)
			if err != nil || len(rest) != 0 || accuracy.Seconds < 0 || accuracy.Seconds > 3600 || accuracy.Millis < 0 || accuracy.Millis > 999 || accuracy.Micros < 0 || accuracy.Micros > 999 {
				return fmt.Errorf("invalid timestamp accuracy")
			}
			accuracyDur = time.Duration(accuracy.Seconds)*time.Second + time.Duration(accuracy.Millis)*time.Millisecond + time.Duration(accuracy.Micros)*time.Microsecond
		case item.Class == asn1.ClassUniversal && item.Tag == asn1.TagBoolean:
			order = 1
			var ordering bool
			if _, err := asn1.Unmarshal(item.FullBytes, &ordering); err != nil {
				return err
			}
		case item.Class == asn1.ClassUniversal && item.Tag == asn1.TagInteger:
			order = 2
			report.Nonce, err = asn1IntegerBig(item)
			if err != nil || report.Nonce.Sign() < 0 {
				return fmt.Errorf("invalid timestamp nonce")
			}
		case item.Class == asn1.ClassContextSpecific && item.Tag == 0:
			order = 3
			report.tsaName, err = asn1Explicit(item)
			if err != nil {
				return err
			}
		case item.Class == asn1.ClassContextSpecific && item.Tag == 1:
			order = 4
			var exts []pkix.Extension
			rest, err := asn1.UnmarshalWithParams(item.FullBytes, &exts, "tag:1")
			if err != nil || len(rest) != 0 || !item.IsCompound {
				return fmt.Errorf("invalid timestamp extensions")
			}
			for _, ext := range exts {
				if ext.Critical {
					return fmt.Errorf("unsupported critical timestamp extension")
				}
			}
		default:
			return fmt.Errorf("invalid timestamp optional field")
		}
		if order <= previous {
			return fmt.Errorf("duplicate or unordered timestamp field")
		}
		previous = order
	}
	now := time.Now()
	tolerance := accuracyDur
	if o.VerifyTime != nil {
		now = *o.VerifyTime
	} else if tolerance < time.Second {
		tolerance = time.Second
	}
	if report.Time.After(now.Add(tolerance)) {
		return fmt.Errorf("timestamp is in the future")
	}
	if o.Nonce != nil && (report.Nonce == nil || report.Nonce.Cmp(o.Nonce) != 0) {
		return fmt.Errorf("timestamp nonce mismatch")
	}
	return nil
}

// signatureAuthenticatedAttributes 拒绝重复属性和非DER排序
// 入参: data 签名属性DER集合
// 返回: map[string]asn1.RawValue 属性映射, error 解析错误
func signatureAuthenticatedAttributes(data []byte) (map[string]asn1.RawValue, error) {
	var raw asn1.RawValue
	rest, err := asn1.Unmarshal(data, &raw)
	if err != nil || len(rest) != 0 || raw.Class != asn1.ClassUniversal || raw.Tag != asn1.TagSet {
		return nil, fmt.Errorf("invalid signed attributes")
	}
	attrs, ok := asn1Children(raw.Bytes)
	if !ok {
		return nil, fmt.Errorf("invalid signed attributes")
	}
	out := make(map[string]asn1.RawValue)
	var previous []byte
	for _, attr := range attrs {
		if bytes.Compare(previous, attr.FullBytes) > 0 {
			return nil, fmt.Errorf("non-DER signed attributes")
		}
		previous = attr.FullBytes
		items, ok := asn1Children(attr.Bytes)
		if !ok || len(items) != 2 || items[1].Tag != asn1.TagSet {
			return nil, fmt.Errorf("invalid signed attribute")
		}
		oid, err := asn1OIDString(items[0])
		if err != nil {
			return nil, err
		}
		if _, exists := out[oid]; exists {
			return nil, fmt.Errorf("duplicate signed attribute: %s", oid)
		}
		values, ok := asn1Children(items[1].Bytes)
		if !ok || len(values) != 1 {
			return nil, fmt.Errorf("signed attribute must have one value")
		}
		out[oid] = values[0]
	}
	return out, nil
}

// verifyTimestampESS 验证ESS证书摘要及颁发者序列号绑定
// 入参: attrs 签名属性, cert TSA证书DER, policy 算法策略
// 返回: error 绑定错误
func verifyTimestampESS(attrs map[string]asn1.RawValue, cert []byte, policy *SignaturePolicy) error {
	found := false
	for _, oid := range []string{signAttrESS, signAttrESSV2} {
		value, exists := attrs[oid]
		if !exists {
			continue
		}
		found = true
		outer, ok := asn1Children(value.Bytes)
		if !ok || len(outer) < 1 || len(outer) > 2 {
			return fmt.Errorf("invalid ESS signing certificate")
		}
		certs, ok := asn1Children(outer[0].Bytes)
		if !ok || len(certs) == 0 {
			return fmt.Errorf("empty ESS certificate list")
		}
		fields, ok := asn1Children(certs[0].Bytes)
		if !ok || len(fields) == 0 {
			return fmt.Errorf("invalid ESS certificate identifier")
		}
		method := "SHA1"
		idx := 0
		if oid == signAttrESSV2 {
			method = "SHA256"
			if fields[0].Tag == asn1.TagSequence {
				var err error
				method, err = parseGBTAlgorithm(fields[0])
				if err != nil {
					return err
				}
				idx++
			}
		}
		if err := signatureAlgorithmPolicy(policy, "", method); err != nil {
			return err
		}
		if len(fields) < idx+1 || len(fields) > idx+2 {
			return fmt.Errorf("invalid ESS certificate fields")
		}
		want, err := asn1OctetString(fields[idx])
		if err != nil {
			return err
		}
		got, err := signatureDigest(method, cert)
		if err != nil || !bytes.Equal(want, got) {
			return fmt.Errorf("ESS certificate hash mismatch")
		}
		if len(fields) == idx+2 {
			issuer, ok := asn1Children(fields[idx+1].Bytes)
			if !ok || len(issuer) != 2 {
				return fmt.Errorf("invalid ESS issuer serial")
			}
			serial, err := asn1IntegerBig(issuer[1])
			if err != nil {
				return err
			}
			c, err := parseSignatureCertificate(cert)
			if err != nil {
				return err
			}
			names, ok := asn1Children(issuer[0].Bytes)
			matched := false
			for _, name := range names {
				matched = matched || name.Class == asn1.ClassContextSpecific && name.Tag == 4 && bytes.Equal(name.Bytes, c.RawIssuer)
			}
			if !ok || !matched || c.SerialNumber == nil || serial.Cmp(c.SerialNumber) != 0 {
				return fmt.Errorf("ESS issuer serial mismatch")
			}
		}
	}
	if !found {
		return fmt.Errorf("timestamp ESS certificate binding missing")
	}
	return nil
}

// signatureTimestampAttributes 提取签名值中的RFC3161未认证属性
// 入参: raw 未认证属性ASN.1值
// 返回: [][]byte 时间戳令牌, error 解析错误
func signatureTimestampAttributes(raw asn1.RawValue) ([][]byte, error) {
	if len(raw.FullBytes) == 0 {
		return nil, nil
	}
	attrs, ok := asn1Children(raw.Bytes)
	if !ok {
		return nil, fmt.Errorf("invalid timestamp attributes")
	}
	var tokens [][]byte
	for _, attr := range attrs {
		items, ok := asn1Children(attr.Bytes)
		if !ok || len(items) != 2 {
			return nil, fmt.Errorf("invalid unsigned attribute")
		}
		oid, err := asn1OIDString(items[0])
		if err != nil {
			return nil, err
		}
		if oid != signTimestampAttr {
			continue
		}
		if len(tokens) != 0 {
			return nil, fmt.Errorf("duplicate timestamp attribute")
		}
		values, ok := asn1Children(items[1].Bytes)
		if !ok || items[1].Tag != asn1.TagSet || len(values) == 0 {
			return nil, fmt.Errorf("empty timestamp attribute")
		}
		for _, value := range values {
			tokens = append(tokens, bytes.Clone(value.FullBytes))
		}
	}
	return tokens, nil
}

// applySignatureTimestamps 验证内嵌及外部时间戳并返回经信任链验证的可信签署与制章时间戳时间
// 入参: ctx 取消上下文, o 验签选项, signedValue 签名文件字节, embedded 内嵌令牌
// 返回: *time.Time 已通过信任链验证的最早签署时间戳时间, *time.Time 已通过信任链验证的最早制章时间戳时间
func (report *SignatureVerifyReport) applySignatureTimestamps(ctx context.Context, o *signatureVerifyOptions, signedValue []byte, embedded []signatureTimestampEvidence) (*time.Time, *time.Time) {
	if ctx == nil {
		ctx = context.Background()
	}
	var options SignatureTimestampOptions
	if o.Timestamp != nil {
		options = *o.Timestamp
	}
	if o.Policy != nil {
		options.Required = options.Required || o.Policy.RequireTimestamp
	}
	if len(options.TrustCerts) == 0 && len(o.TrustCerts) != 0 {
		options.TrustCerts = appendSignatureCerts(nil, o.TrustCerts...)
	}
	if options.VerifyTime == nil && o.VerifyTime != nil {
		options.VerifyTime = o.VerifyTime
	}
	allowUntrusted := len(options.TrustCerts) == 0 && !options.Required && o.Timestamp == nil
	policy := &SignaturePolicy{RejectWeakAlgorithms: true}
	if o.Policy != nil {
		copied := *o.Policy
		copied.RejectWeakAlgorithms = true
		policy = &copied
	}
	evidence := append([]signatureTimestampEvidence(nil), embedded...)
	for _, token := range options.Tokens {
		evidence = append(evidence, signatureTimestampEvidence{Token: token, Data: signedValue})
	}
	if options.Fetch != nil {
		if err := ctx.Err(); err != nil {
			report.Timestamps = append(report.Timestamps, SignatureTimestampReport{Error: err.Error()})
		} else {
			tokens, err := options.Fetch(ctx, SignatureTimestampRequest{DocIndex: report.DocIndex, SignatureID: report.ID, Data: bytes.Clone(signedValue)})
			if err != nil {
				report.Timestamps = append(report.Timestamps, SignatureTimestampReport{Error: err.Error()})
			}
			for _, token := range tokens {
				evidence = append(evidence, signatureTimestampEvidence{Token: token, Data: signedValue})
			}
		}
	}
	var earliestSign time.Time
	var trustedSignTime, trustedSealTime *time.Time
	hasSignatureTimestamp := false
	for _, item := range evidence {
		if err := ctx.Err(); err != nil {
			report.Timestamps = append(report.Timestamps, SignatureTimestampReport{Error: err.Error()})
			break
		}
		if !item.ForSeal {
			hasSignatureTimestamp = true
		}
		result := verifyTimestampToken(item.Token, item.Data, item.AltData, options, allowUntrusted, policy)
		report.Timestamps = append(report.Timestamps, result)
		if result.Valid && !result.Time.IsZero() {
			if !item.ForSeal {
				if earliestSign.IsZero() || result.Time.Before(earliestSign) {
					earliestSign = result.Time
				}
				if result.CertTrustChecked && result.CertTrustOK && (trustedSignTime == nil || result.Time.Before(*trustedSignTime)) {
					t := result.Time
					trustedSignTime = &t
				}
			} else if result.CertTrustChecked && result.CertTrustOK && (trustedSealTime == nil || result.Time.Before(*trustedSealTime)) {
				t := result.Time
				trustedSealTime = &t
			}
		}
	}
	if len(report.Timestamps) != 0 {
		report.TimestampChecked, report.TimestampOK = true, true
		for _, result := range report.Timestamps {
			report.TimestampOK = report.TimestampOK && result.Valid
		}
		if !earliestSign.IsZero() {
			if report.SignatureTime.IsZero() {
				report.SignatureTime = earliestSign
			}
			if len(report.signerCerts) > 0 {
				if !report.SignatureTimeChecked {
					report.SignatureTimeChecked, report.SignatureTimeOK = true, true
				}
				report.SignatureTimeOK = report.SignatureTimeOK && signatureCertsValidAt(report.signerCerts, earliestSign)
			} else if !report.SignCert.NotBefore.IsZero() && !report.SignCert.NotAfter.IsZero() {
				if !report.SignatureTimeChecked {
					report.SignatureTimeChecked, report.SignatureTimeOK = true, true
				}
				report.SignatureTimeOK = report.SignatureTimeOK && timeInRange(earliestSign, report.SignCert.NotBefore, report.SignCert.NotAfter)
			}
			if !report.SealInfo.ValidStart.IsZero() || !report.SealInfo.ValidEnd.IsZero() {
				if !report.SealTimeChecked {
					report.SealTimeChecked, report.SealTimeOK = true, true
				}
				valid := !report.SealInfo.ValidStart.IsZero() && !report.SealInfo.ValidEnd.IsZero() && timeInRange(earliestSign, report.SealInfo.ValidStart, report.SealInfo.ValidEnd)
				if !report.SealInfo.CreateTime.IsZero() && earliestSign.Before(report.SealInfo.CreateTime) {
					valid = false
				}
				report.SealTimeOK = report.SealTimeOK && valid
			}
		}
		if !report.TimestampOK {
			trustedSignTime, trustedSealTime = nil, nil
		}
	}
	if options.Required && !hasSignatureTimestamp {
		report.appendSignaturePolicyError("required timestamp evidence missing")
	}
	return trustedSignTime, trustedSealTime
}
