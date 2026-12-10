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

//go:build !js || !wasm

package printer

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// IPP 2.0协议分组标签、值类型标签、操作码与状态码常量
const (
	tagOperationAttributes = 0x01
	tagJobAttributes       = 0x02
	tagEndOfAttributes     = 0x03
	tagPrinterAttributes   = 0x04
	tagInteger             = 0x21
	tagBoolean             = 0x22
	tagEnum                = 0x23
	tagResolution          = 0x32
	tagRangeOfInteger      = 0x33
	tagBegCollection       = 0x34
	tagEndCollection       = 0x37
	tagTextWithoutLang     = 0x41
	tagNameWithoutLang     = 0x42
	tagKeyword             = 0x44
	tagURI                 = 0x45
	tagCharset             = 0x47
	tagNaturalLanguage     = 0x48
	tagMimeMediaType       = 0x49
	tagMemberAttrName      = 0x4A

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

// ippAttribute 保存解析后的单条IPP属性
type ippAttribute struct {
	group byte
	tag   byte
	name  string
	raw   []byte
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
		if tag == tagEndOfAttributes {
			return msg, nil
		}
		if tag < 0x10 {
			group = tag
			lastName = ""
			continue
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
		if name != "" {
			lastName = name
		} else if tag != tagMemberAttrName && tag != tagEndCollection {
			name = lastName
		}
		msg.attrs = append(msg.attrs, ippAttribute{group: group, tag: tag, name: name, raw: val})
	}
}

// stringValue 读取首个同名字符串属性的值
// 入参: name 属性名
// 返回: string 属性值
func (m *ippMessage) stringValue(name string) string {
	for _, a := range m.attrs {
		if a.name == name {
			return string(a.raw)
		}
	}
	return ""
}

// intValue 读取首个同名整型或枚举属性的值
// 入参: name 属性名
// 返回: int32 属性值
func (m *ippMessage) intValue(name string) int32 {
	for _, a := range m.attrs {
		if a.name == name && len(a.raw) == 4 {
			return int32(binary.BigEndian.Uint32(a.raw))
		}
	}
	return 0
}

// boolValue 读取首个同名布尔属性的值，缺省时返回fallback
// 入参: name 属性名, fallback 缺省值
// 返回: bool 属性值
func (m *ippMessage) boolValue(name string, fallback bool) bool {
	for _, a := range m.attrs {
		if a.name == name && len(a.raw) == 1 {
			return a.raw[0] != 0
		}
	}
	return fallback
}

// writeHeader 写入IPP版本号、状态码与请求标识
// 入参: major 主版本, minor 次版本, status 状态码, reqID 请求标识
func (w *ippWriter) writeHeader(major, minor byte, status uint16, reqID int32) {
	w.buf.WriteByte(major)
	w.buf.WriteByte(minor)
	_ = binary.Write(&w.buf, binary.BigEndian, status)
	_ = binary.Write(&w.buf, binary.BigEndian, reqID)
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
	w.buf.WriteByte(tag)
	_ = binary.Write(&w.buf, binary.BigEndian, uint16(len(name)))
	w.buf.WriteString(name)
	_ = binary.Write(&w.buf, binary.BigEndian, uint16(len(val)))
	w.buf.Write(val)
}

// writeString 写入单个字符串类属性
// 入参: tag 值类型标签, name 属性名, val 字符串值
func (w *ippWriter) writeString(tag byte, name, val string) {
	w.writeRaw(tag, name, []byte(val))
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
	b := byte(0)
	if v {
		b = 1
	}
	w.writeRaw(tagBoolean, name, []byte{b})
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

// writePrinterAttributes 写入符合IPP 2.0与IPP Everywhere的打印机能力属性组
// 入参: w 报文写入器, printerURI 动态打印机URI
func (s *Server) writePrinterAttributes(w *ippWriter, printerURI string) {
	w.writeTag(tagPrinterAttributes)
	w.writeString(tagURI, "printer-uri-supported", printerURI)
	w.writeString(tagKeyword, "uri-security-supported", "none")
	w.writeString(tagKeyword, "uri-authentication-supported", "none")
	w.writeString(tagNameWithoutLang, "printer-name", s.options.Name)
	w.writeString(tagTextWithoutLang, "printer-info", s.options.Name)
	w.writeString(tagTextWithoutLang, "printer-make-and-model", s.options.Name)
	w.writeString(tagURI, "printer-uuid", s.uuid)
	w.writeInt(tagEnum, "printer-state", 3)
	w.writeString(tagKeyword, "printer-state-reasons", "none")
	w.writeBool("printer-is-accepting-jobs", true)
	w.writeInt(tagInteger, "queued-job-count", s.queuedJobCount())
	w.writeInt(tagInteger, "printer-up-time", s.uptimeSeconds())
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
	w.writeInt(tagInteger, "finishings-default", 3)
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

// writeJobAttributes 写入单个作业的标准IPP属性组
// 入参: w 报文写入器, printerURI 动态打印机URI, job 作业状态
func (s *Server) writeJobAttributes(w *ippWriter, printerURI string, job *jobState) {
	w.writeTag(tagJobAttributes)
	w.writeInt(tagInteger, "job-id", job.id)
	w.writeString(tagURI, "job-uri", fmt.Sprintf("%s/jobs/%d", printerURI, job.id))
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
