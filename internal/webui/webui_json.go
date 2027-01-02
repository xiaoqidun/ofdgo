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

//go:build !wasm || js

package webui

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// WebUI边界JSON编码配置常量
const (
	ofdgoJSONPkgPath        = "github.com/xiaoqidun/ofdgo"
	maxPooledWebUIJSONBytes = 4 << 20
	webuiJSONMaxCycleDepth  = 1000
	webuiJSONHexDigits      = "0123456789abcdef"
)

// WebUI边界JSON字段缓存、标准接口反射类型、缓冲池与ofdgo字段映射规则表
var (
	webuiJSONFieldCache sync.Map
	webuiRawMessageType = reflect.TypeFor[json.RawMessage]()
	webuiJSONMarshaler  = reflect.TypeFor[json.Marshaler]()
	webuiTextMarshaler  = reflect.TypeFor[encoding.TextMarshaler]()
	webuiJSONBufPool    = sync.Pool{
		New: func() any {
			buf := new(bytes.Buffer)
			buf.Grow(1024)
			return buf
		},
	}
	ofdgoCamelOmitEmpty = map[string]string{
		"AnnotationInfo":         "Subtype,Creator,LastModDate,Remark,NoZoom,NoRotate",
		"BackendInfo":            "",
		"BarcodeInfo":            "ErrorLevel,ShowText,Foreground,Background",
		"CompatibilityOptions":   "*",
		"CompressionOptions":     "Level,Quality,MaxDPI",
		"ConvertProgress":        "",
		"ConvertReport":          "Unchanged,Warnings,FontChanges,Signatures",
		"Diagnostic":             "Document,Page,Offset,Part,Element",
		"EditorChanges":          "Pages,FontsChanged,FontsOverwritten",
		"EmbeddedImageInfo":      "Pages,ThumbnailPNG",
		"ExtractedImageInfo":     "ID",
		"FlowBlock":              "Text,Runs,Items,RichItems,Nodes,Ordered,ListStyle,ListStart,Level,Font,FontSize,Bold,Italic,Underline,Strikeout,Color,Align,Indent,LineHeight,SpaceBefore,SpaceAfter,KeepWithNext,LineWidth,Height,Table,Image,SVG,Callout,Code,TOC,Section,Columns,ColumnGap",
		"FlowCallout":            "*",
		"FlowCode":               "Language,BorderColor,Background,Gradient,AccentWidth,Padding",
		"FlowColumn":             "Width,Background,Gradient,BorderColor,BorderWidth,Padding",
		"FlowDocument":           "PageWidth,PageHeight,MarginTop,MarginBottom,MarginLeft,MarginRight,Font,FontSize,Color,LineHeight,AutoOutline,HeaderFooter",
		"FlowHeading":            "Y",
		"FlowImage":              "*",
		"FlowLink":               "*",
		"FlowListNode":           "*",
		"FlowResult":             "Headings",
		"FlowRun":                "Font,FontSize,Color,Background,Bold,Italic,Underline,Strikeout,Link",
		"FlowSVG":                "Width,Height,Align,Caption,CaptionSize,CaptionColor",
		"FlowSection":            "*",
		"FlowTOC":                "*",
		"FlowTOCEntry":           "Level,Top",
		"FlowTable":              "*",
		"FlowTableMerge":         "",
		"FontChange":             "Reason",
		"FontFace":               "",
		"FontInfo":               "MatchedFace",
		"Gradient":               "Type,Angle",
		"GradientStop":           "",
		"HTMLOptions":            "*",
		"HeaderFooterResult":     "NextBates",
		"ImageExtractReport":     "Images",
		"ImageInfo":              "",
		"ImagePreviewInfo":       "PixelWidth,PixelHeight",
		"ImportReport":           "*",
		"ImportedSignature":      "PartPath,Signer,SignTime,XAdESLevel,SetupID,CertChainVerified,CertChainValid,CertVerifyError,RevocationChecked,RevocationError,TimestampValid,TimestampTime,Comments,Purpose,Error",
		"InkPoint":               "",
		"Invoice":                "Number,Code,Date,Currency,Status,Amount,TaxAmount,TotalAmount,Remarks,Items,Facts",
		"InvoiceBinding":         "",
		"InvoiceCapabilities":    "",
		"InvoiceContext":         "Instant,StartDate,EndDate",
		"InvoiceCreateOptions":   "*",
		"InvoiceDimension":       "Namespace",
		"InvoiceEncodingOptions": "HeaderXML,SellerAuthenticationXML,TaxSupervisionXML,TaxBureauSignatureXML",
		"InvoiceFact":            "Namespace,Context,Unit,Decimals,Precision,Nil,Dimensions,References",
		"InvoiceFieldChange":     "Font,FontData,Nil,Delete,Revision,ExpectedValue,ExpectedNil",
		"InvoiceFieldDescriptor": "Code",
		"InvoiceFormat":          "",
		"InvoiceIssue":           "Field",
		"InvoiceItem":            "*",
		"InvoiceParty":           "*",
		"InvoiceReport":          "Version,Invoices,UnassignedFacts,Issues",
		"InvoiceSource":          "ID,NodePath",
		"InvoiceUnit":            "",
		"InvoiceUpdateResult":    "Unbound,Issues",
		"MergeReport":            "Warnings,FontChanges",
		"MissingGlyphError":      "FontName,Location",
		"ObjectContour":          "EvenOdd",
		"ObjectPath":             "Template,Annotation,Signature,Children",
		"OutlineInfo":            "Page,ActionCount,Children",
		"OutlineNode":            "Children",
		"OutputFormat":           "Paged,Raster",
		"PDFDestinationView":     "",
		"PageHitObject":          "LayerID,LayerType,HasCTM,Font,Size,Text,ResourceID",
		"PageSizeInfo":           "PixelWidth,PixelHeight",
		"PageText":               "",
		"Permissions":            "ValidPeriod",
		"PrintLayout":            "",
		"PrintMargins":           "",
		"PrintOptions":           "Pages,PageRange,Mode,Scaling,PaperWidth,PaperHeight,PrintableArea,Duplex,BackRotate,Copies,Collate,SheetFrom,SheetTo,Scale,Rotate,Reverse,Parity,Sides,Rows,Columns,PageOrder,Gap,Overlap,BookletSheets,Binding,Contents,Raster,DPI,Grayscale,Borders,CropMarks,TileOnlyLarge,Labels",
		"PrintPlacement":         "",
		"PrintSide":              "TileRow,TileColumn,TileRows,TileColumns,Label,LabelX,LabelY",
		"RedactionRegion":        "",
		"RedactionReport":        "Pages",
		"ResourceInfo":           "",
		"ResourceLocation":       "",
		"ResourceReference":      "",
		"ResourceSummary":        "",
		"ResourceTarget":         "Text",
		"SearchOptions":          "*",
		"SignatureStampDetail":   "SealName,SealType",
		"SourceInfo":             "PageSizes,Outlines",
		"SplitPartInfo":          "Title,Pages,RangeText",
		"SplitPlan":              "Title,Pages,RangeText,DocumentIndex,TileRow,TileCol,TileRows,TileCols",
		"SplitReport":            "Parts,Warnings",
		"StitchPartInfo":         "",
		"StitchReport":           "Parts",
		"Structure":              "TypeID,Namespace,CanBind,Internal,Root,Error",
		"StructureAttribute":     "Namespace",
		"StructureNode":          "Namespace,Text,Attributes,Children,References",
		"StructureReference":     "",
		"StructureTarget":        "Text,Error",
		"TableBorderSides":       "*",
		"TableCellLayout":        "",
		"TableCellRange":         "",
		"TableCellStyleUpdate":   "*",
		"TableLayout":            "",
		"TablePlacement":         "",
		"TextFontChange":         "",
		"TextFontStyle":          "",
		"TextFormatPatch":        "*",
		"TextMatch":              "Parts",
		"TextMatchPart":          "",
		"TextReplaceResult":      "Pages",
		"TextRun":                "",
		"TextSpan":               "",
		"VPreferences":           "*",
		"ValidPeriod":            "*",
		"VisualSealOptions":      "",
	}
	ofdgoJSONFieldNames = map[string]string{
		"AnnotationInfo.PageID":        "pageId",
		"FontFace.PostScriptName":      "postscriptName",
		"ImportedSignature.SetupID":    "setupId",
		"ImportedSignature.XAdESLevel": "xadesLevel",
		"InvoiceBinding.ObjectID":      "objectId",
		"InvoiceParty.TaxID":           "taxId",
		"PageHitObject.HasCTM":         "hasCtm",
		"PageHitObject.LayerID":        "layerId",
		"PageHitObject.ResourceID":     "resourceId",
		"Structure.TypeID":             "typeId",
		"StructureReference.ObjectIDs": "objectIds",
		"StructureReference.PageID":    "pageId",
		"StructureTarget.PageID":       "pageId",
		"TableCellStyleUpdate.VAlign":  "valign",
	}
	ofdgoJSONSkippedFields = map[string]bool{
		"ImageInfo.Location":         true,
		"VisualSealOptions.FontData": true,
	}
)

// rawJSONTargetProvider 允许原生纯JSON包装值在边界编码时直接解包目标值，避免重复序列化
type rawJSONTargetProvider interface {
	rawJSONTarget() any
}

// webuiJSONField 缓存结构体字段的JSON名称、索引路径及编码选项
type webuiJSONField struct {
	name            string
	keyPrefix       string
	keyPrefixEscape string
	index           []int
	omitEmpty       bool
	quoted          bool
}

// webuiJSONMapEntry 保存排序后的映射键值条目
type webuiJSONMapEntry struct {
	key string
	val reflect.Value
}

// webuiJSONEncoder 执行单遍紧凑JSON编码并在编码阶段直接规整非有限浮点
type webuiJSONEncoder struct {
	dst        *bytes.Buffer
	escapeHTML bool
	ptrLevel   int
	ptrSeen    map[any]struct{}
	scratch    [64]byte
}

// MarshalJSON 以WebUI边界契约将任意Go值编码为紧凑JSON字节切片，自动将非有限浮点规整为零
// 入参: value 待编码值
// 返回: []byte JSON字节切片, error 编码错误
func MarshalJSON(value any) ([]byte, error) {
	buf := acquireWebUIJSONBuf()
	defer releaseWebUIJSONBuf(buf)
	enc := webuiJSONEncoder{dst: buf, escapeHTML: true}
	if err := enc.encodeInterface(value); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, nil
}

// AppendNoEscapeJSON 以无HTML转义方式向目标缓冲追加紧凑JSON，自动将非有限浮点规整为零
// 入参: dst 目标字节缓冲, value 待编码值
// 返回: error 编码错误
func AppendNoEscapeJSON(dst *bytes.Buffer, value any) error {
	if dst == nil {
		return fmt.Errorf("nil json destination buffer")
	}
	enc := webuiJSONEncoder{dst: dst, escapeHTML: false}
	return enc.encodeInterface(value)
}

// acquireWebUIJSONBuf 从对象池借用字节缓冲供单次JSON编码使用
// 返回: *bytes.Buffer 字节缓冲
func acquireWebUIJSONBuf() *bytes.Buffer {
	buf := webuiJSONBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// releaseWebUIJSONBuf 将未超限的字节缓冲重置后归还对象池
// 入参: buf 待归还缓冲
func releaseWebUIJSONBuf(buf *bytes.Buffer) {
	if buf.Cap() <= maxPooledWebUIJSONBytes {
		buf.Reset()
		webuiJSONBufPool.Put(buf)
	}
}

// webuiResolveStructField 按显式json标签优先、ofdgo白名单小驼峰兜底规则解析结构体字段映射
// 入参: t 所属结构体反射类型, sf 结构体字段元数据
// 返回: string JSON键名, bool 是否omitempty, bool 是否显式映射, bool 是否忽略字段
func webuiResolveStructField(t reflect.Type, sf reflect.StructField) (string, bool, bool, bool) {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "", false, false, true
	}
	if tag != "" {
		name, options, _ := strings.Cut(tag, ",")
		omitEmpty := webuiTagHasOption(options, "omitempty")
		return name, omitEmpty, name != "", false
	}
	if t.PkgPath() == ofdgoJSONPkgPath {
		typeName := t.Name()
		if rule, ok := ofdgoCamelOmitEmpty[typeName]; ok {
			if ofdgoJSONSkippedFields[typeName+"."+sf.Name] {
				return "", false, false, true
			}
			if sf.Anonymous || !sf.IsExported() {
				return "", false, false, false
			}
			name := ofdgoJSONFieldNames[typeName+"."+sf.Name]
			if name == "" {
				name = ofdgoLowerCamel(sf.Name)
			}
			return name, ofdgoFieldOmitEmpty(rule, sf.Name), true, false
		}
	}
	return "", false, false, false
}

// webuiTagHasOption 判断逗号分隔的json标签选项串是否包含指定选项名
// 入参: options 标签选项串, target 目标选项名
// 返回: bool 是否包含
func webuiTagHasOption(options, target string) bool {
	for options != "" {
		var opt string
		opt, options, _ = strings.Cut(options, ",")
		if opt == target {
			return true
		}
	}
	return false
}

// ofdgoFieldOmitEmpty 根据类型省略规则判断指定字段是否启用omitempty
// 入参: rule 省略规则串, fieldName 字段名
// 返回: bool 是否启用omitempty
func ofdgoFieldOmitEmpty(rule, fieldName string) bool {
	if rule == "" {
		return false
	}
	if rule == "*" {
		return true
	}
	for rule != "" {
		var item string
		item, rule, _ = strings.Cut(rule, ",")
		if item == fieldName {
			return true
		}
	}
	return false
}

// ofdgoLowerCamel 将Go导出的大驼峰或全大写缩写前缀字段名转换为标准小驼峰键名
// 入参: name Go字段名
// 返回: string 小驼峰JSON键名
func ofdgoLowerCamel(name string) string {
	if name == "" {
		return ""
	}
	runes := []rune(name)
	if !unicode.IsUpper(runes[0]) {
		return name
	}
	i := 0
	for i < len(runes) && unicode.IsUpper(runes[i]) {
		i++
	}
	if i == len(runes) {
		return strings.ToLower(name)
	}
	if i > 1 && unicode.IsLower(runes[i]) {
		i--
	}
	return strings.ToLower(string(runes[:i])) + string(runes[i:])
}

// webuiValidJSONFieldName 校验结构体json字段名字符是否符合encoding/json规范
// 入参: name 字段名
// 返回: bool 是否合法
func webuiValidJSONFieldName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", r):
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			return false
		}
	}
	return true
}

// webuiStructFields 获取并缓存结构体按encoding/json层级规则展开后的编码字段列表
// 入参: t 结构体反射类型
// 返回: []webuiJSONField 字段编码列表
func webuiStructFields(t reflect.Type) []webuiJSONField {
	if cached, ok := webuiJSONFieldCache.Load(t); ok {
		return cached.([]webuiJSONField)
	}
	fields := buildWebUIStructFields(t)
	stored, _ := webuiJSONFieldCache.LoadOrStore(t, fields)
	return stored.([]webuiJSONField)
}

// buildWebUIStructFields 按宽度优先与优先级消解规则展开结构体及匿名嵌入字段
// 入参: root 结构体反射类型
// 返回: []webuiJSONField 展开后的字段列表
func buildWebUIStructFields(root reflect.Type) []webuiJSONField {
	type scanType struct {
		typ   reflect.Type
		index []int
	}
	type candidate struct {
		field     webuiJSONField
		depth     int
		tagged    bool
		ambiguous bool
		order     int
	}
	candidates := make(map[string]*candidate)
	current := []scanType{{typ: root}}
	visited := make(map[reflect.Type]bool)
	seq := 0
	for depth := 0; len(current) > 0; depth++ {
		var next []scanType
		nextCount := make(map[reflect.Type]int)
		for _, item := range current {
			t := item.typ
			if visited[t] {
				continue
			}
			visited[t] = true
			for i := 0; i < t.NumField(); i++ {
				sf := t.Field(i)
				isUnexported := !sf.IsExported()
				if sf.Anonymous {
					ft := sf.Type
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if isUnexported && ft.Kind() != reflect.Struct {
						continue
					}
				} else if isUnexported {
					continue
				}
				name, omitEmpty, tagged, skip := webuiResolveStructField(t, sf)
				if skip {
					continue
				}
				tag := sf.Tag.Get("json")
				_, options, _ := strings.Cut(tag, ",")
				quoted := tag != "" && webuiTagHasOption(options, "string")
				if name != "" && !webuiValidJSONFieldName(name) {
					name = ""
					tagged = false
				}
				ft := sf.Type
				if ft.Name() == "" && ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if name == "" && sf.Anonymous && ft.Kind() == reflect.Struct {
					idx := make([]int, len(item.index)+1)
					copy(idx, item.index)
					idx[len(item.index)] = i
					nextCount[ft]++
					if nextCount[ft] == 1 {
						next = append(next, scanType{typ: ft, index: idx})
					}
					continue
				}
				if name == "" {
					name = sf.Name
				}
				idx := make([]int, len(item.index)+1)
				copy(idx, item.index)
				idx[len(item.index)] = i
				cand := &candidate{
					field: webuiJSONField{
						name:            name,
						keyPrefix:       formatWebUIJSONKey(name, false),
						keyPrefixEscape: formatWebUIJSONKey(name, true),
						index:           idx,
						omitEmpty:       omitEmpty,
						quoted:          quoted,
					},
					depth:  depth,
					tagged: tagged,
					order:  seq,
				}
				seq++
				prev, exists := candidates[name]
				if !exists {
					candidates[name] = cand
					continue
				}
				if depth > prev.depth {
					continue
				}
				if depth < prev.depth {
					candidates[name] = cand
					continue
				}
				if tagged && !prev.tagged {
					candidates[name] = cand
				} else if tagged == prev.tagged {
					prev.ambiguous = true
				}
			}
		}
		var filtered []scanType
		for _, item := range next {
			if nextCount[item.typ] == 1 {
				filtered = append(filtered, item)
			}
		}
		current = filtered
	}
	list := make([]*candidate, 0, len(candidates))
	for _, cand := range candidates {
		if !cand.ambiguous {
			list = append(list, cand)
		}
	}
	slices.SortFunc(list, func(a, b *candidate) int {
		return a.order - b.order
	})
	out := make([]webuiJSONField, len(list))
	for i, cand := range list {
		out[i] = cand.field
	}
	return out
}

// formatWebUIJSONKey 预先构造JSON对象键名及冒号前缀，减少序列化期间重复转义
// 入参: name 字段名, escapeHTML 是否转义HTML字符
// 返回: string 含引号和冒号的键前缀
func formatWebUIJSONKey(name string, escapeHTML bool) string {
	var buf bytes.Buffer
	enc := webuiJSONEncoder{dst: &buf, escapeHTML: escapeHTML}
	enc.writeString(name)
	buf.WriteByte(':')
	return buf.String()
}

// webuiFieldByIndex 按多级字段索引安全取值，遇到nil嵌入指针返回无效值
// 入参: v 结构体反射值, index 字段路径索引
// 返回: reflect.Value 字段反射值, bool 是否有效可达
func webuiFieldByIndex(v reflect.Value, index []int) (reflect.Value, bool) {
	for _, i := range index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v, true
}

// webuiIsEmptyValue 按encoding/json标准语义判定值是否为空，供omitempty过滤使用
// 入参: v 字段反射值
// 返回: bool 是否视为空值
func webuiIsEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		return f == 0 || math.IsNaN(f) || math.IsInf(f, 0)
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	}
	return false
}

// webuiFormatMapKey 将映射键反射值转换为JSON对象字符串键
// 入参: k 映射键反射值
// 返回: string 键文本, error 不支持的键类型错误
func webuiFormatMapKey(k reflect.Value) (string, error) {
	if k.Kind() == reflect.String {
		return k.String(), nil
	}
	if k.Type().Implements(webuiTextMarshaler) {
		if k.Kind() == reflect.Pointer && k.IsNil() {
			return "", nil
		}
		raw, err := k.Interface().(encoding.TextMarshaler).MarshalText()
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	switch k.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(k.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(k.Uint(), 10), nil
	default:
		return "", &json.UnsupportedTypeError{Type: k.Type()}
	}
}

// webuiSafeASCII 判断单字节ASCII字符在JSON字符串中是否可直接原样写出
// 入参: b 字节值, escapeHTML 是否转义HTML字符
// 返回: bool 是否安全直写
func webuiSafeASCII(b byte, escapeHTML bool) bool {
	if b < 0x20 || b == '"' || b == '\\' {
		return false
	}
	if escapeHTML && (b == '<' || b == '>' || b == '&') {
		return false
	}
	return true
}

// encodeInterface 快速分发常见动态类型并回退到反射编码器
// 入参: value 任意Go值
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeInterface(value any) error {
	switch v := value.(type) {
	case nil:
		e.dst.WriteString("null")
		return nil
	case rawJSONTargetProvider:
		return e.encodeInterface(v.rawJSONTarget())
	case string:
		e.writeString(v)
		return nil
	case bool:
		if v {
			e.dst.WriteString("true")
		} else {
			e.dst.WriteString("false")
		}
		return nil
	case int:
		e.dst.Write(strconv.AppendInt(e.scratch[:0], int64(v), 10))
		return nil
	case int64:
		e.dst.Write(strconv.AppendInt(e.scratch[:0], v, 10))
		return nil
	case float64:
		e.writeFloat(v, 64)
		return nil
	case float32:
		e.writeFloat(float64(v), 32)
		return nil
	case json.RawMessage:
		return e.writeRawMessage(v)
	case []byte:
		e.writeBytes(v)
		return nil
	case map[string]any:
		return e.encodeStringAnyMap(v)
	case []any:
		return e.encodeAnySlice(v)
	}
	return e.encodeValue(reflect.ValueOf(value), false)
}

// encodeStringAnyMap 快速编码map[string]any，按字典序输出键并保持零额外反射开销
// 入参: m 字符串键映射
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeStringAnyMap(m map[string]any) error {
	if m == nil {
		e.dst.WriteString("null")
		return nil
	}
	if len(m) == 0 {
		e.dst.WriteString("{}")
		return nil
	}
	if len(m) == 1 {
		e.dst.WriteByte('{')
		for k, val := range m {
			e.writeString(k)
			e.dst.WriteByte(':')
			if err := e.encodeInterface(val); err != nil {
				return err
			}
		}
		e.dst.WriteByte('}')
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.dst.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			e.dst.WriteByte(',')
		}
		e.writeString(k)
		e.dst.WriteByte(':')
		if err := e.encodeInterface(m[k]); err != nil {
			return err
		}
	}
	e.dst.WriteByte('}')
	return nil
}

// encodeAnySlice 快速编码[]any切片，避免对常见动态数组走反射分发
// 入参: list 动态值切片
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeAnySlice(list []any) error {
	if list == nil {
		e.dst.WriteString("null")
		return nil
	}
	e.dst.WriteByte('[')
	for i, item := range list {
		if i > 0 {
			e.dst.WriteByte(',')
		}
		if err := e.encodeInterface(item); err != nil {
			return err
		}
	}
	e.dst.WriteByte(']')
	return nil
}

// encodeValue 递归将反射值编码为JSON并自动规整非有限浮点数
// 入参: v 反射值, quoted 是否按json的string选项包裹为字符串
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeValue(v reflect.Value, quoted bool) error {
	if !v.IsValid() {
		e.dst.WriteString("null")
		return nil
	}
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			e.dst.WriteString("null")
			return nil
		}
		return e.encodeValue(v.Elem(), quoted)
	}
	t := v.Type()
	if t == webuiRawMessageType {
		return e.writeRawMessage(v.Bytes())
	}
	if v.CanInterface() {
		if p, ok := v.Interface().(rawJSONTargetProvider); ok {
			return e.encodeInterface(p.rawJSONTarget())
		}
	}
	if handled, err := e.tryMarshaler(v); handled {
		return err
	}
	switch v.Kind() {
	case reflect.Bool:
		if quoted {
			e.dst.WriteByte('"')
		}
		if v.Bool() {
			e.dst.WriteString("true")
		} else {
			e.dst.WriteString("false")
		}
		if quoted {
			e.dst.WriteByte('"')
		}
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if quoted {
			e.dst.WriteByte('"')
		}
		e.dst.Write(strconv.AppendInt(e.scratch[:0], v.Int(), 10))
		if quoted {
			e.dst.WriteByte('"')
		}
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if quoted {
			e.dst.WriteByte('"')
		}
		e.dst.Write(strconv.AppendUint(e.scratch[:0], v.Uint(), 10))
		if quoted {
			e.dst.WriteByte('"')
		}
		return nil
	case reflect.Float32:
		if quoted {
			e.dst.WriteByte('"')
		}
		e.writeFloat(v.Float(), 32)
		if quoted {
			e.dst.WriteByte('"')
		}
		return nil
	case reflect.Float64:
		if quoted {
			e.dst.WriteByte('"')
		}
		e.writeFloat(v.Float(), 64)
		if quoted {
			e.dst.WriteByte('"')
		}
		return nil
	case reflect.String:
		if quoted {
			var inner bytes.Buffer
			sub := webuiJSONEncoder{dst: &inner, escapeHTML: e.escapeHTML}
			sub.writeString(v.String())
			e.writeString(inner.String())
			return nil
		}
		e.writeString(v.String())
		return nil
	case reflect.Pointer:
		if v.IsNil() {
			e.dst.WriteString("null")
			return nil
		}
		if err := e.enterCycle(v.Interface()); err != nil {
			return err
		}
		defer e.leaveCycle(v.Interface())
		return e.encodeValue(v.Elem(), quoted)
	case reflect.Slice:
		if v.IsNil() {
			e.dst.WriteString("null")
			return nil
		}
		if t.Elem().Kind() == reflect.Uint8 && !reflect.PointerTo(t.Elem()).Implements(webuiJSONMarshaler) && !reflect.PointerTo(t.Elem()).Implements(webuiTextMarshaler) {
			e.writeBytes(v.Bytes())
			return nil
		}
		key := struct {
			ptr uintptr
			len int
		}{v.Pointer(), v.Len()}
		if err := e.enterCycle(key); err != nil {
			return err
		}
		defer e.leaveCycle(key)
		return e.encodeSequence(v)
	case reflect.Array:
		return e.encodeSequence(v)
	case reflect.Map:
		return e.encodeMap(v)
	case reflect.Struct:
		return e.encodeStruct(v)
	default:
		return &json.UnsupportedTypeError{Type: t}
	}
}

// tryMarshaler 检查并调用json.Marshaler或encoding.TextMarshaler自定义编码接口
// 入参: v 反射值
// 返回: bool 是否已由自定义编码器处理, error 编码错误
func (e *webuiJSONEncoder) tryMarshaler(v reflect.Value) (bool, error) {
	t := v.Type()
	if t.Implements(webuiJSONMarshaler) {
		if v.Kind() == reflect.Pointer && v.IsNil() {
			e.dst.WriteString("null")
			return true, nil
		}
		m, ok := v.Interface().(json.Marshaler)
		if ok {
			if m == nil {
				e.dst.WriteString("null")
				return true, nil
			}
			raw, err := m.MarshalJSON()
			if err != nil {
				return true, err
			}
			return true, e.writeCompactRaw(raw)
		}
	}
	if v.Kind() != reflect.Pointer && v.CanAddr() && reflect.PointerTo(t).Implements(webuiJSONMarshaler) {
		m, ok := v.Addr().Interface().(json.Marshaler)
		if ok {
			raw, err := m.MarshalJSON()
			if err != nil {
				return true, err
			}
			return true, e.writeCompactRaw(raw)
		}
	}
	if t.Implements(webuiTextMarshaler) {
		if v.Kind() == reflect.Pointer && v.IsNil() {
			e.dst.WriteString("null")
			return true, nil
		}
		m, ok := v.Interface().(encoding.TextMarshaler)
		if ok {
			if m == nil {
				e.dst.WriteString("null")
				return true, nil
			}
			text, err := m.MarshalText()
			if err != nil {
				return true, err
			}
			e.writeString(string(text))
			return true, nil
		}
	}
	if v.Kind() != reflect.Pointer && v.CanAddr() && reflect.PointerTo(t).Implements(webuiTextMarshaler) {
		m, ok := v.Addr().Interface().(encoding.TextMarshaler)
		if ok {
			text, err := m.MarshalText()
			if err != nil {
				return true, err
			}
			e.writeString(string(text))
			return true, nil
		}
	}
	return false, nil
}

// enterCycle 在深层嵌套时记录容器标识以阻止循环指针引发无限递归
// 入参: key 容器唯一键
// 返回: error 检测到循环引用时返回错误
func (e *webuiJSONEncoder) enterCycle(key any) error {
	e.ptrLevel++
	if e.ptrLevel <= webuiJSONMaxCycleDepth {
		return nil
	}
	if e.ptrSeen == nil {
		e.ptrSeen = make(map[any]struct{})
	}
	if _, exists := e.ptrSeen[key]; exists {
		return fmt.Errorf("json cyclic reference detected")
	}
	e.ptrSeen[key] = struct{}{}
	return nil
}

// leaveCycle 退出当前嵌套层级并清理循环引用标记
// 入参: key 容器唯一键
func (e *webuiJSONEncoder) leaveCycle(key any) {
	if e.ptrLevel > webuiJSONMaxCycleDepth && e.ptrSeen != nil {
		delete(e.ptrSeen, key)
	}
	e.ptrLevel--
}

// encodeSequence 编码切片或数组反射值
// 入参: v 切片或数组反射值
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeSequence(v reflect.Value) error {
	e.dst.WriteByte('[')
	n := v.Len()
	for i := 0; i < n; i++ {
		if i > 0 {
			e.dst.WriteByte(',')
		}
		if err := e.encodeValue(v.Index(i), false); err != nil {
			return err
		}
	}
	e.dst.WriteByte(']')
	return nil
}

// encodeMap 按字典序编码映射类型，支持字符串、整数与TextMarshaler键
// 入参: v 映射反射值
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeMap(v reflect.Value) error {
	if v.IsNil() {
		e.dst.WriteString("null")
		return nil
	}
	if v.Len() == 0 {
		e.dst.WriteString("{}")
		return nil
	}
	ptr := v.Pointer()
	if err := e.enterCycle(ptr); err != nil {
		return err
	}
	defer e.leaveCycle(ptr)
	entries := make([]webuiJSONMapEntry, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		keyStr, err := webuiFormatMapKey(iter.Key())
		if err != nil {
			return err
		}
		entries = append(entries, webuiJSONMapEntry{key: keyStr, val: iter.Value()})
	}
	slices.SortFunc(entries, func(a, b webuiJSONMapEntry) int {
		return strings.Compare(a.key, b.key)
	})
	e.dst.WriteByte('{')
	for i, item := range entries {
		if i > 0 {
			e.dst.WriteByte(',')
		}
		e.writeString(item.key)
		e.dst.WriteByte(':')
		if err := e.encodeValue(item.val, false); err != nil {
			return err
		}
	}
	e.dst.WriteByte('}')
	return nil
}

// encodeStruct 按缓存字段布局将结构体编码为JSON对象
// 入参: v 结构体反射值
// 返回: error 编码错误
func (e *webuiJSONEncoder) encodeStruct(v reflect.Value) error {
	fields := webuiStructFields(v.Type())
	e.dst.WriteByte('{')
	first := true
	for i := range fields {
		f := &fields[i]
		fv, ok := webuiFieldByIndex(v, f.index)
		if !ok {
			continue
		}
		if f.omitEmpty && webuiIsEmptyValue(fv) {
			continue
		}
		if !first {
			e.dst.WriteByte(',')
		}
		first = false
		if e.escapeHTML {
			e.dst.WriteString(f.keyPrefixEscape)
		} else {
			e.dst.WriteString(f.keyPrefix)
		}
		if err := e.encodeValue(fv, f.quoted); err != nil {
			return err
		}
	}
	e.dst.WriteByte('}')
	return nil
}

// writeRawMessage 写入json.RawMessage原始片段，空切片按null处理并校验合法性
// 入参: raw 原始JSON字节切片
// 返回: error 非法JSON错误
func (e *webuiJSONEncoder) writeRawMessage(raw []byte) error {
	if len(raw) == 0 {
		e.dst.WriteString("null")
		return nil
	}
	return e.writeCompactRaw(raw)
}

// writeCompactRaw 将合法JSON原始字节以紧凑形式追加到输出缓冲
// 入参: raw JSON原始字节
// 返回: error 语法错误
func (e *webuiJSONEncoder) writeCompactRaw(raw []byte) error {
	return json.Compact(e.dst, raw)
}

// writeBytes 将字节切片以标准Base64编码写入JSON字符串
// 入参: data 二进制字节切片
func (e *webuiJSONEncoder) writeBytes(data []byte) {
	if data == nil {
		e.dst.WriteString("null")
		return
	}
	e.dst.WriteByte('"')
	if len(data) > 0 {
		encodedLen := base64.StdEncoding.EncodedLen(len(data))
		e.dst.Grow(encodedLen + 1)
		dst := e.dst.AvailableBuffer()[:encodedLen]
		base64.StdEncoding.Encode(dst, data)
		e.dst.Write(dst)
	}
	e.dst.WriteByte('"')
}

// writeFloat 按encoding/json格式写入浮点数，遇到NaN或Inf时直接规整为0
// 入参: f 浮点数值, bitSize 浮点位宽（32或64）
func (e *webuiJSONEncoder) writeFloat(f float64, bitSize int) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		e.dst.WriteByte('0')
		return
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && ((bitSize == 64 && (abs < 1e-6 || abs >= 1e21)) || (bitSize == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21))) {
		fmtByte = 'e'
	}
	b := strconv.AppendFloat(e.scratch[:0], f, fmtByte, -1, bitSize)
	if fmtByte == 'e' {
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	e.dst.Write(b)
}

// writeString 按JSON与可选HTML转义规则将字符串写入输出缓冲
// 入参: s 原始字符串
func (e *webuiJSONEncoder) writeString(s string) {
	e.dst.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if webuiSafeASCII(b, e.escapeHTML) {
				i++
				continue
			}
			if start < i {
				e.dst.WriteString(s[start:i])
			}
			e.writeEscapedByte(b)
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				e.dst.WriteString(s[start:i])
			}
			e.dst.WriteString(`\ufffd`)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				e.dst.WriteString(s[start:i])
			}
			e.dst.WriteString(`\u202`)
			e.dst.WriteByte(webuiJSONHexDigits[c&0xf])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		e.dst.WriteString(s[start:])
	}
	e.dst.WriteByte('"')
}

// writeEscapedByte 将需转义的单字节ASCII字符编码写入输出缓冲
// 入参: b 待转义字节
func (e *webuiJSONEncoder) writeEscapedByte(b byte) {
	switch b {
	case '\\', '"':
		e.dst.WriteByte('\\')
		e.dst.WriteByte(b)
	case '\n':
		e.dst.WriteString(`\n`)
	case '\r':
		e.dst.WriteString(`\r`)
	case '\t':
		e.dst.WriteString(`\t`)
	default:
		e.dst.WriteString(`\u00`)
		e.dst.WriteByte(webuiJSONHexDigits[b>>4])
		e.dst.WriteByte(webuiJSONHexDigits[b&0xf])
	}
}
