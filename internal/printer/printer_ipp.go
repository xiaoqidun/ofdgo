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

//go:build !wasm

package printer

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
)

// IPP 2.0协议分组标签、值类型标签、操作码与状态码常量
const (
	tagOperationAttributes         = 0x01
	tagJobAttributes               = 0x02
	tagEndOfAttributes             = 0x03
	tagPrinterAttributes           = 0x04
	tagUnsupportedAttributes       = 0x05
	tagSubscriptionAttributes      = 0x06
	tagEventNotificationAttributes = 0x07
	tagResourceAttributes          = 0x08
	tagDocumentAttributes          = 0x09

	tagUnsupported     = 0x10
	tagUnknown         = 0x12
	tagNoValue         = 0x13
	tagNotSettable     = 0x15
	tagDeleteAttribute = 0x16
	tagAdminDefine     = 0x17
	tagInteger         = 0x21
	tagBoolean         = 0x22
	tagEnum            = 0x23
	tagOctetString     = 0x30
	tagDateTime        = 0x31
	tagResolution      = 0x32
	tagRangeOfInteger  = 0x33
	tagBegCollection   = 0x34
	tagTextWithLang    = 0x35
	tagNameWithLang    = 0x36
	tagEndCollection   = 0x37
	tagTextWithoutLang = 0x41
	tagNameWithoutLang = 0x42
	tagKeyword         = 0x44
	tagURI             = 0x45
	tagURIScheme       = 0x46
	tagCharset         = 0x47
	tagNaturalLanguage = 0x48
	tagMimeMediaType   = 0x49
	tagMemberAttrName  = 0x4A

	opPrintJob             = 0x0002
	opValidateJob          = 0x0004
	opCreateJob            = 0x0005
	opSendDocument         = 0x0006
	opCancelJob            = 0x0008
	opGetJobAttributes     = 0x0009
	opGetJobs              = 0x000A
	opGetPrinterAttributes = 0x000B

	statusOK                        = 0x0000
	statusClientBadRequest          = 0x0400
	statusClientNotPossible         = 0x0404
	statusClientNotFound            = 0x0406
	statusClientRequestTooBig       = 0x0408
	statusClientFormatNotSupp       = 0x040A
	statusClientAttrOrValNotSupp    = 0x040B
	statusClientCompressionNotSupp  = 0x040F
	statusClientDocumentFormatError = 0x0410
	statusServerOpNotSupported      = 0x0501
	statusServerVerNotSupp          = 0x0503
	statusServerBusy                = 0x0507

	jobStatePending     = 3
	jobStatePendingHeld = 4
	jobStateProcessing  = 5
	jobStateCanceled    = 7
	jobStateAborted     = 8
	jobStateCompleted   = 9
)

// standardMedia 定义支持的标准纸张关键词及百分之一毫米尺寸
var standardMedia = []struct {
	keyword string
	width   int32
	height  int32
}{
	{keyword: "iso_a4_210x297mm", width: 21000, height: 29700},
	{keyword: "iso_a3_297x420mm", width: 29700, height: 42000},
	{keyword: "iso_a5_148x210mm", width: 14800, height: 21000},
	{keyword: "iso_b4_250x353mm", width: 25000, height: 35300},
	{keyword: "iso_b5_176x250mm", width: 17600, height: 25000},
	{keyword: "na_letter_8.5x11in", width: 21590, height: 27940},
	{keyword: "na_legal_8.5x14in", width: 21590, height: 35560},
}

// ippWriterPool 池化IPP响应报文写入器以降低轮询分配
var ippWriterPool = sync.Pool{
	New: func() any {
		return &ippWriter{}
	},
}

// ippAttribute 保存解析后的单条IPP属性
type ippAttribute struct {
	group        byte
	tag          byte
	name         string
	raw          []byte
	inCollection bool
}

// ippMessage 保存解析后的IPP请求头与属性集合
type ippMessage struct {
	major byte
	minor byte
	op    uint16
	reqID int32
	attrs []ippAttribute
}

// ippWriter 构造符合RFC 8010的IPP二进制报文
type ippWriter struct {
	buf bytes.Buffer
}

// acquireIPPWriter 从对象池获取已重置的IPP报文写入器
// 返回: *ippWriter 报文写入器
func acquireIPPWriter() *ippWriter {
	w := ippWriterPool.Get().(*ippWriter)
	w.buf.Reset()
	return w
}

// releaseIPPWriter 归还不超过64KiB容量的IPP报文写入器
// 入参: w 待归还报文写入器
func releaseIPPWriter(w *ippWriter) {
	if w != nil && w.buf.Cap() <= 64<<10 {
		w.buf.Reset()
		ippWriterPool.Put(w)
	}
}

// isValidIPPDelimiterTag 校验字节是否为RFC 8010合法属性分组标签（拒绝保留字节0x00与未定义分组）
// 入参: tag 标签字节
// 返回: bool 是否合法分组标签
func isValidIPPDelimiterTag(tag byte) bool {
	return tag >= tagOperationAttributes && tag <= tagDocumentAttributes && tag != tagEndOfAttributes
}

// isValidIPPValueTag 校验字节是否为RFC 8010合法属性值类型标签
// 入参: tag 标签字节
// 返回: bool 是否合法值类型标签
func isValidIPPValueTag(tag byte) bool {
	switch tag {
	case tagUnsupported, tagUnknown, tagNoValue, tagNotSettable, tagDeleteAttribute, tagAdminDefine,
		tagInteger, tagBoolean, tagEnum,
		tagOctetString, tagDateTime, tagResolution, tagRangeOfInteger, tagBegCollection, tagTextWithLang, tagNameWithLang, tagEndCollection,
		tagTextWithoutLang, tagNameWithoutLang, tagKeyword, tagURI, tagURIScheme, tagCharset, tagNaturalLanguage, tagMimeMediaType, tagMemberAttrName:
		return true
	default:
		return false
	}
}

// isIPPStringTag 判断属性值标签是否属于文本、名称、关键词、URI、字符集或MIME等字符串类标签
// 入参: tag 值类型标签
// 返回: bool 是否为字符串类标签
func isIPPStringTag(tag byte) bool {
	switch tag {
	case tagOctetString, tagTextWithLang, tagNameWithLang, tagTextWithoutLang, tagNameWithoutLang, tagKeyword, tagURI, tagURIScheme, tagCharset, tagNaturalLanguage, tagMimeMediaType:
		return true
	default:
		return false
	}
}

// decodeIPPStringWithLang 解析textWithLanguage或nameWithLanguage二进制值并剥离语言前缀返回正文
// 入参: raw 原始值字节
// 返回: string 正文文本, bool 编码结构是否合法
func decodeIPPStringWithLang(raw []byte) (string, bool) {
	if len(raw) < 4 {
		return "", false
	}
	langLen := int(binary.BigEndian.Uint16(raw[0:2]))
	if 2+langLen+2 > len(raw) {
		return "", false
	}
	textLen := int(binary.BigEndian.Uint16(raw[2+langLen : 4+langLen]))
	if 4+langLen+textLen != len(raw) {
		return "", false
	}
	return string(raw[4+langLen : 4+langLen+textLen]), true
}

// validateIPPValuePayload 按RFC 8010校验定长、带语言与集合控制类属性值的载荷合法性
// 入参: tag 值类型标签, val 原始值字节
// 返回: error 载荷格式错误
func validateIPPValuePayload(tag byte, val []byte) error {
	switch tag {
	case tagUnsupported, tagUnknown, tagNoValue, tagNotSettable, tagDeleteAttribute, tagAdminDefine, tagBegCollection, tagEndCollection:
		if len(val) != 0 {
			return fmt.Errorf("IPP标签0x%02x值长度必须为0", tag)
		}
	case tagInteger, tagEnum:
		if len(val) != 4 {
			return fmt.Errorf("IPP标签0x%02x值长度必须为4", tag)
		}
	case tagBoolean:
		if len(val) != 1 || (val[0] != 0 && val[0] != 1) {
			return errors.New("IPP布尔属性值无效")
		}
	case tagDateTime:
		if len(val) != 11 {
			return errors.New("IPP日期时间属性值长度无效")
		}
	case tagResolution:
		if len(val) != 9 {
			return errors.New("IPP分辨率属性值长度无效")
		}
	case tagRangeOfInteger:
		if len(val) != 8 {
			return errors.New("IPP整数区间属性值长度无效")
		}
	case tagTextWithLang, tagNameWithLang:
		if _, ok := decodeIPPStringWithLang(val); !ok {
			return errors.New("IPP带语言字符串属性值编码无效")
		}
	case tagMemberAttrName:
		if len(val) == 0 {
			return errors.New("IPP集合成员属性名不能为空")
		}
	}
	return nil
}

// readIPPMessage 从带缓冲流解析IPP请求头与全部属性段，保留后续文档载荷待流式读取
// 入参: br 带缓冲的HTTP请求体读取器
// 返回: *ippMessage 解析结果, error 协议解析错误
func readIPPMessage(br *bufio.Reader) (*ippMessage, error) {
	var header [8]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		return nil, fmt.Errorf("读取IPP头部失败: %w", err)
	}
	msg := &ippMessage{
		major: header[0],
		minor: header[1],
		op:    binary.BigEndian.Uint16(header[2:4]),
		reqID: int32(binary.BigEndian.Uint32(header[4:8])),
	}
	var group byte
	var lastName string
	var memberStack []string
	total := 8
	for {
		tag, err := br.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("读取IPP标签失败: %w", err)
		}
		total++
		if total > maxIPPHeaderBytes {
			return nil, errors.New("IPP属性段超过长度上限")
		}
		if tag == 0x00 {
			return nil, errors.New("IPP报文包含非法保留标签0x00")
		}
		if tag == tagEndOfAttributes {
			if len(memberStack) != 0 {
				return nil, errors.New("IPP集合属性缺少结束标签")
			}
			return msg, nil
		}
		if tag < 0x10 {
			if !isValidIPPDelimiterTag(tag) {
				return nil, fmt.Errorf("不支持的IPP分组标签: 0x%02x", tag)
			}
			if len(memberStack) != 0 {
				return nil, errors.New("IPP集合属性未在分组切换前闭合")
			}
			group = tag
			lastName = ""
			continue
		}
		if !isValidIPPValueTag(tag) {
			return nil, fmt.Errorf("不支持的IPP值类型标签: 0x%02x", tag)
		}
		if group == 0 {
			return nil, errors.New("IPP属性值缺少前置分组标签")
		}
		var lenBuf [2]byte
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return nil, fmt.Errorf("读取IPP属性名长度失败: %w", err)
		}
		nameLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		total += 2 + nameLen
		if total > maxIPPHeaderBytes {
			return nil, errors.New("IPP属性段超过长度上限")
		}
		var name string
		if nameLen > 0 {
			nameBytes := make([]byte, nameLen)
			if _, err := io.ReadFull(br, nameBytes); err != nil {
				return nil, fmt.Errorf("读取IPP属性名失败: %w", err)
			}
			name = string(nameBytes)
		}
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return nil, fmt.Errorf("读取IPP属性值长度失败: %w", err)
		}
		valLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		total += 2 + valLen
		if total > maxIPPHeaderBytes {
			return nil, errors.New("IPP属性段超过长度上限")
		}
		var val []byte
		if valLen > 0 {
			val = make([]byte, valLen)
			if _, err := io.ReadFull(br, val); err != nil {
				return nil, fmt.Errorf("读取IPP属性值失败: %w", err)
			}
		}
		if err := validateIPPValuePayload(tag, val); err != nil {
			return nil, err
		}
		switch tag {
		case tagBegCollection:
			if len(memberStack) >= 64 {
				return nil, errors.New("IPP集合嵌套深度超出上限")
			}
			if len(memberStack) == 0 {
				if name != "" {
					lastName = name
				} else if lastName != "" {
					name = lastName
				} else {
					return nil, errors.New("IPP集合属性缺少属性名")
				}
				msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, name: name, raw: val})
			} else {
				memberName := memberStack[len(memberStack)-1]
				if name != "" || memberName == "" {
					return nil, errors.New("IPP嵌套集合缺少成员属性名")
				}
				msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, name: memberName, raw: val, inCollection: true})
			}
			memberStack = append(memberStack, "")
		case tagMemberAttrName:
			if len(memberStack) == 0 || name != "" {
				return nil, errors.New("IPP成员属性名位置无效")
			}
			memberStack[len(memberStack)-1] = string(val)
			msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, raw: val, inCollection: true})
		case tagEndCollection:
			if len(memberStack) == 0 || name != "" {
				return nil, errors.New("IPP集合结束标签不匹配")
			}
			memberStack = memberStack[:len(memberStack)-1]
			msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, raw: val, inCollection: len(memberStack) > 0})
		default:
			if len(memberStack) > 0 {
				memberName := memberStack[len(memberStack)-1]
				if name != "" || memberName == "" {
					return nil, errors.New("IPP集合成员值编码无效")
				}
				msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, name: memberName, raw: val, inCollection: true})
			} else {
				if name != "" {
					lastName = name
				} else if lastName != "" {
					name = lastName
				} else {
					return nil, errors.New("IPP顶层属性缺少属性名")
				}
				msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, name: name, raw: val})
			}
		}
	}
}

// writeStaticPrinterAttrsSuffix 写入完全静态不变的IPP 2.0与IPP Everywhere能力后缀属性
// 入参: w 报文写入器
func writeStaticPrinterAttrsSuffix(w *ippWriter) {
	w.writeStrings(tagKeyword, "ipp-versions-supported", "1.1", "2.0")
	w.writeString(tagKeyword, "ipp-features-supported", "ipp-everywhere")
	w.writeInts(tagEnum, "operations-supported", opPrintJob, opValidateJob, opCreateJob, opSendDocument, opCancelJob, opGetJobAttributes, opGetJobs, opGetPrinterAttributes)
	w.writeString(tagCharset, "charset-configured", "utf-8")
	w.writeString(tagCharset, "charset-supported", "utf-8")
	w.writeString(tagNaturalLanguage, "natural-language-configured", "en-us")
	w.writeString(tagNaturalLanguage, "generated-natural-language-supported", "en-us")
	w.writeString(tagMimeMediaType, "document-format-default", "application/oxps")
	w.writeStrings(tagMimeMediaType, "document-format-supported", "application/oxps", "application/pdf", "application/PCLm", "application/ofd", "application/octet-stream")
	w.writeString(tagKeyword, "pdl-override-supported", "attempted")
	w.writeString(tagKeyword, "compression-supported", "none")
	w.writeBool("color-supported", true)
	w.writeString(tagKeyword, "print-color-mode-default", "color")
	w.writeStrings(tagKeyword, "print-color-mode-supported", "color", "monochrome", "auto")
	w.writeString(tagKeyword, "sides-default", "one-sided")
	w.writeStrings(tagKeyword, "sides-supported", "one-sided", "two-sided-long-edge", "two-sided-short-edge")
	w.writeInt(tagInteger, "copies-default", 1)
	w.writeRange("copies-supported", 1, 999)
	w.writeInt(tagEnum, "orientation-requested-default", 3)
	w.writeInts(tagEnum, "orientation-requested-supported", 3, 4, 5, 6)
	w.writeInt(tagEnum, "print-quality-default", 4)
	w.writeInts(tagEnum, "print-quality-supported", 3, 4, 5)
	w.writeResolutions("printer-resolution-default", 300)
	w.writeResolutions("printer-resolution-supported", 300, 600)
	mediaKeywords := make([]string, len(standardMedia))
	for i, item := range standardMedia {
		mediaKeywords[i] = item.keyword
	}
	w.writeString(tagKeyword, "media-default", standardMedia[0].keyword)
	w.writeStrings(tagKeyword, "media-supported", mediaKeywords...)
	w.writeStrings(tagKeyword, "media-ready", mediaKeywords...)
	w.writeString(tagKeyword, "media-type-supported", "stationery")
	w.writeString(tagKeyword, "media-source-supported", "auto")
	w.writeInt(tagInteger, "media-bottom-margin-supported", 0)
	w.writeInt(tagInteger, "media-left-margin-supported", 0)
	w.writeInt(tagInteger, "media-right-margin-supported", 0)
	w.writeInt(tagInteger, "media-top-margin-supported", 0)
	w.writeStrings(tagKeyword, "media-col-supported", "media-bottom-margin", "media-left-margin", "media-right-margin", "media-size", "media-source", "media-top-margin", "media-type")
	for i, item := range standardMedia {
		k := "media-size-supported"
		if i > 0 {
			k = ""
		}
		w.writeMediaSize(k, item.width, item.height)
	}
	w.writeMediaCol("media-col-default", standardMedia[0].width, standardMedia[0].height)
	for i, item := range standardMedia {
		k := "media-col-ready"
		if i > 0 {
			k = ""
		}
		w.writeMediaCol(k, item.width, item.height)
	}
	for i, item := range standardMedia {
		k := "media-col-database"
		if i > 0 {
			k = ""
		}
		w.writeMediaCol(k, item.width, item.height)
	}
	w.writeInt(tagEnum, "finishings-default", 3)
	w.writeInt(tagEnum, "finishings-supported", 3)
	w.writeString(tagKeyword, "output-bin-default", "face-down")
	w.writeString(tagKeyword, "output-bin-supported", "face-down")
	w.writeInt(tagInteger, "pages-per-minute", 30)
	w.writeInt(tagInteger, "pages-per-minute-color", 30)
	w.writeBool("multiple-document-jobs-supported", false)
	w.writeStrings(tagKeyword, "job-creation-attributes-supported", "copies", "media", "media-col", "orientation-requested", "print-color-mode", "print-quality", "sides")
	w.writeStrings(tagKeyword, "pdf-versions-supported", "adobe-1.7", "iso-32000-1_2008")
	w.writeString(tagKeyword, "pclm-compression-method-preferred", "flate")
	w.writeString(tagKeyword, "pclm-raster-back-side", "normal")
	w.writeResolutions("pclm-source-resolution-default", 300)
	w.writeResolutions("pclm-source-resolution-supported", 300)
	w.writeInt(tagInteger, "pclm-strip-height-preferred", 16)
	w.writeInt(tagInteger, "pclm-strip-height-supported", 16)
	w.writeResolutions("pwg-raster-document-resolution-supported", 300)
	w.writeString(tagKeyword, "pwg-raster-document-sheet-back", "normal")
	w.writeStrings(tagKeyword, "pwg-raster-document-type-supported", "srgb_8", "sgray_8")
}

// stringValue 读取首个同名顶层字符串属性的正文值，自动剥离带语言字符串的语言前缀
// 入参: name 属性名
// 返回: string 属性正文值
func (m *ippMessage) stringValue(name string) string {
	for _, a := range m.attrs {
		if a.inCollection || a.name != name || !isIPPStringTag(a.tag) {
			continue
		}
		if a.tag == tagTextWithLang || a.tag == tagNameWithLang {
			if text, ok := decodeIPPStringWithLang(a.raw); ok {
				return text
			}
			continue
		}
		return string(a.raw)
	}
	return ""
}

// intAttr 读取首个同名顶层整型或枚举属性的值及其存在标记
// 入参: name 属性名
// 返回: int32 属性值, bool 是否存在有效整型或枚举属性
func (m *ippMessage) intAttr(name string) (int32, bool) {
	for _, a := range m.attrs {
		if a.inCollection || a.name != name || (a.tag != tagInteger && a.tag != tagEnum) || len(a.raw) != 4 {
			continue
		}
		return int32(binary.BigEndian.Uint32(a.raw)), true
	}
	return 0, false
}

// intValue 读取首个同名顶层整型或枚举属性的值
// 入参: name 属性名
// 返回: int32 属性值
func (m *ippMessage) intValue(name string) int32 {
	v, _ := m.intAttr(name)
	return v
}

// boolValue 读取首个同名顶层布尔属性的值，缺省时返回fallback
// 入参: name 属性名, fallback 缺省值
// 返回: bool 属性值
func (m *ippMessage) boolValue(name string, fallback bool) bool {
	for _, a := range m.attrs {
		if a.inCollection || a.name != name || a.tag != tagBoolean || len(a.raw) != 1 {
			continue
		}
		return a.raw[0] != 0
	}
	return fallback
}

// writeHeader 写入IPP版本号、状态码与请求标识
// 入参: major 主版本, minor 次版本, status 状态码, reqID 请求标识
func (w *ippWriter) writeHeader(major, minor byte, status uint16, reqID int32) {
	var b [8]byte
	b[0] = major
	b[1] = minor
	binary.BigEndian.PutUint16(b[2:4], status)
	binary.BigEndian.PutUint32(b[4:8], uint32(reqID))
	w.buf.Write(b[:])
}

// writeBase 写入标准响应头与必选操作属性组
// 入参: major 主版本, minor 次版本, status 状态码, reqID 请求标识
func (w *ippWriter) writeBase(major, minor byte, status uint16, reqID int32) {
	w.writeHeader(major, minor, status, reqID)
	w.buf.WriteByte(tagOperationAttributes)
	w.writeString(tagCharset, "attributes-charset", "utf-8")
	w.writeString(tagNaturalLanguage, "attributes-natural-language", "en-us")
}

// writeTag 写入属性分组或结束标签
// 入参: tag 标签字节
func (w *ippWriter) writeTag(tag byte) {
	w.buf.WriteByte(tag)
}

// writeRaw 写入单条原始值IPP属性
// 入参: tag 值类型标签, name 属性名, val 原始值字节
func (w *ippWriter) writeRaw(tag byte, name string, val []byte) {
	if len(name) > math.MaxUint16 {
		name = name[:math.MaxUint16]
	}
	if len(val) > math.MaxUint16 {
		val = val[:math.MaxUint16]
	}
	var head [3]byte
	head[0] = tag
	binary.BigEndian.PutUint16(head[1:3], uint16(len(name)))
	w.buf.Write(head[:])
	w.buf.WriteString(name)
	var vlen [2]byte
	binary.BigEndian.PutUint16(vlen[:], uint16(len(val)))
	w.buf.Write(vlen[:])
	w.buf.Write(val)
}

// writeString 写入单个字符串类属性
// 入参: tag 值类型标签, name 属性名, val 字符串值
func (w *ippWriter) writeString(tag byte, name, val string) {
	if len(name) > math.MaxUint16 {
		name = name[:math.MaxUint16]
	}
	if len(val) > math.MaxUint16 {
		val = val[:math.MaxUint16]
	}
	var head [3]byte
	head[0] = tag
	binary.BigEndian.PutUint16(head[1:3], uint16(len(name)))
	w.buf.Write(head[:])
	w.buf.WriteString(name)
	var vlen [2]byte
	binary.BigEndian.PutUint16(vlen[:], uint16(len(val)))
	w.buf.Write(vlen[:])
	w.buf.WriteString(val)
}

// writeStrings 写入多值字符串类属性
// 入参: tag 值类型标签, name 属性名, vals 值列表
func (w *ippWriter) writeStrings(tag byte, name string, vals ...string) {
	for i, v := range vals {
		k := name
		if i > 0 {
			k = ""
		}
		w.writeString(tag, k, v)
	}
}

// writeInt 写入单个32位整型或枚举属性
// 入参: tag 值类型标签, name 属性名, v 数值
func (w *ippWriter) writeInt(tag byte, name string, v int32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(v))
	w.writeRaw(tag, name, b[:])
}

// writeInts 写入多值32位整型或枚举属性
// 入参: tag 值类型标签, name 属性名, vals 数值列表
func (w *ippWriter) writeInts(tag byte, name string, vals ...int32) {
	for i, v := range vals {
		k := name
		if i > 0 {
			k = ""
		}
		w.writeInt(tag, k, v)
	}
}

// writeBool 写入布尔属性
// 入参: name 属性名, v 布尔值
func (w *ippWriter) writeBool(name string, v bool) {
	var b [1]byte
	if v {
		b[0] = 1
	}
	w.writeRaw(tagBoolean, name, b[:])
}

// writeRange 写入整数区间属性
// 入参: name 属性名, lo 下界, hi 上界
func (w *ippWriter) writeRange(name string, lo, hi int32) {
	var b [8]byte
	binary.BigEndian.PutUint32(b[0:4], uint32(lo))
	binary.BigEndian.PutUint32(b[4:8], uint32(hi))
	w.writeRaw(tagRangeOfInteger, name, b[:])
}

// writeResolutions 写入多值DPI分辨率属性
// 入参: name 属性名, dpis DPI值列表
func (w *ippWriter) writeResolutions(name string, dpis ...int32) {
	for i, dpi := range dpis {
		var b [9]byte
		binary.BigEndian.PutUint32(b[0:4], uint32(dpi))
		binary.BigEndian.PutUint32(b[4:8], uint32(dpi))
		b[8] = 3
		k := name
		if i > 0 {
			k = ""
		}
		w.writeRaw(tagResolution, k, b[:])
	}
}

// writeMediaSize 写入固定纸张尺寸集合属性
// 入参: name 属性名, width 宽度(1/100mm), height 高度(1/100mm)
func (w *ippWriter) writeMediaSize(name string, width, height int32) {
	w.writeRaw(tagBegCollection, name, nil)
	w.writeString(tagMemberAttrName, "", "x-dimension")
	w.writeInt(tagInteger, "", width)
	w.writeString(tagMemberAttrName, "", "y-dimension")
	w.writeInt(tagInteger, "", height)
	w.writeRaw(tagEndCollection, "", nil)
}

// writeMediaCol 写入零边距纸张配置集合属性
// 入参: name 属性名, width 宽度(1/100mm), height 高度(1/100mm)
func (w *ippWriter) writeMediaCol(name string, width, height int32) {
	w.writeRaw(tagBegCollection, name, nil)
	w.writeString(tagMemberAttrName, "", "media-size")
	w.writeMediaSize("", width, height)
	w.writeString(tagMemberAttrName, "", "media-bottom-margin")
	w.writeInt(tagInteger, "", 0)
	w.writeString(tagMemberAttrName, "", "media-left-margin")
	w.writeInt(tagInteger, "", 0)
	w.writeString(tagMemberAttrName, "", "media-right-margin")
	w.writeInt(tagInteger, "", 0)
	w.writeString(tagMemberAttrName, "", "media-top-margin")
	w.writeInt(tagInteger, "", 0)
	w.writeString(tagMemberAttrName, "", "media-source")
	w.writeString(tagKeyword, "", "auto")
	w.writeString(tagMemberAttrName, "", "media-type")
	w.writeString(tagKeyword, "", "stationery")
	w.writeRaw(tagEndCollection, "", nil)
}

// initPrinterAttrCache 预编码打印机静态属性段与静态后缀以加速高频IPP状态轮询
func (s *Server) initPrinterAttrCache() {
	var mid ippWriter
	s.writeStaticPrinterAttrsMid(&mid)
	s.printerAttrsMid = bytes.Clone(mid.buf.Bytes())
	var suffix ippWriter
	writeStaticPrinterAttrsSuffix(&suffix)
	s.printerAttrsSuffix = bytes.Clone(suffix.buf.Bytes())
}

// writeStaticPrinterAttrsMid 写入仅依赖服务实例静态配置的打印机属性中段
// 入参: w 报文写入器
func (s *Server) writeStaticPrinterAttrsMid(w *ippWriter) {
	w.writeString(tagKeyword, "uri-security-supported", "none")
	w.writeString(tagKeyword, "uri-authentication-supported", "none")
	w.writeString(tagNameWithoutLang, "printer-name", s.options.Name)
	w.writeString(tagTextWithoutLang, "printer-info", s.options.Name)
	w.writeString(tagTextWithoutLang, "printer-make-and-model", s.options.Name)
	w.writeString(tagURI, "printer-uuid", s.uuid)
	w.writeInt(tagEnum, "printer-state", 3)
	w.writeString(tagKeyword, "printer-state-reasons", "none")
	w.writeBool("printer-is-accepting-jobs", true)
}

// writePrinterAttributes 写入符合IPP 2.0与IPP Everywhere的打印机能力属性组
// 入参: w 报文写入器, printerURI 动态打印机URI
func (s *Server) writePrinterAttributes(w *ippWriter, printerURI string) {
	if len(s.printerAttrsMid) > 0 && len(s.printerAttrsSuffix) > 0 {
		w.buf.Grow(len(s.printerAttrsMid) + len(s.printerAttrsSuffix) + len(printerURI) + 96)
	}
	w.writeTag(tagPrinterAttributes)
	w.writeString(tagURI, "printer-uri-supported", printerURI)
	if len(s.printerAttrsMid) > 0 {
		w.buf.Write(s.printerAttrsMid)
	} else {
		s.writeStaticPrinterAttrsMid(w)
	}
	w.writeInt(tagInteger, "queued-job-count", s.queuedJobCount())
	w.writeInt(tagInteger, "printer-up-time", s.uptimeSeconds())
	if len(s.printerAttrsSuffix) > 0 {
		w.buf.Write(s.printerAttrsSuffix)
	} else {
		writeStaticPrinterAttrsSuffix(w)
	}
}

// writeJobAttributes 写入单个作业的标准IPP属性组
// 入参: w 报文写入器, printerURI 动态打印机URI, job 作业状态
func (s *Server) writeJobAttributes(w *ippWriter, printerURI string, job *jobState) {
	w.writeTag(tagJobAttributes)
	w.writeInt(tagInteger, "job-id", job.id)
	w.writeString(tagURI, "job-uri", fmt.Sprintf("%s/jobs/%d", strings.TrimRight(printerURI, "/"), job.id))
	w.writeString(tagURI, "job-printer-uri", printerURI)
	w.writeString(tagNameWithoutLang, "job-name", job.name)
	w.writeString(tagNameWithoutLang, "job-originating-user-name", job.user)
	w.writeInt(tagEnum, "job-state", job.state)
	switch job.state {
	case jobStateCompleted:
		w.writeString(tagKeyword, "job-state-reasons", "job-completed-successfully")
		w.writeInt(tagInteger, "time-at-completed", job.completed)
		impressions := int32(job.pages)
		if impressions < 1 {
			impressions = 1
		}
		w.writeInt(tagInteger, "job-impressions-completed", impressions)
	case jobStateCanceled:
		w.writeString(tagKeyword, "job-state-reasons", "job-canceled-by-user")
		if job.completed > 0 {
			w.writeInt(tagInteger, "time-at-completed", job.completed)
		}
	case jobStateAborted:
		w.writeString(tagKeyword, "job-state-reasons", "aborted-by-system")
		if job.completed > 0 {
			w.writeInt(tagInteger, "time-at-completed", job.completed)
		}
	case jobStateProcessing:
		w.writeString(tagKeyword, "job-state-reasons", "job-printing")
	default:
		w.writeString(tagKeyword, "job-state-reasons", "none")
	}
	w.writeInt(tagInteger, "time-at-creation", job.createdAt)
	if job.processingAt > 0 {
		w.writeInt(tagInteger, "time-at-processing", job.processingAt)
	}
	w.writeInt(tagInteger, "job-printer-up-time", s.uptimeSeconds())
}
