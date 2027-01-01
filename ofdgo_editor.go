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
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io/fs"
	"maps"
	"math"
	"math/bits"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// editorPathValidationLimit 限制同次对象校验保留的路径数量
const editorPathValidationLimit = 1024

// maxUnitID 表示OFD标准ST_ID允许的最大无符号32位标识
const maxUnitID uint64 = 1<<32 - 1

// 对象不可编辑的原因常量
const (
	// EditUnsupportedObject 对象包含尚不支持编辑的特性
	EditUnsupportedObject EditReason = "unsupportedObject"
	// EditUnsupportedContainer 所在容器包含尚不支持编辑的特性
	EditUnsupportedContainer EditReason = "unsupportedContainer"
	// EditUnsupportedColor 颜色表达方式暂不支持编辑
	EditUnsupportedColor EditReason = "unsupportedColor"
	// EditUnsupportedStyle 绘制样式暂不支持编辑
	EditUnsupportedStyle EditReason = "unsupportedStyle"
	// EditFontUnavailable 对象所需字体不可用
	EditFontUnavailable EditReason = "fontUnavailable"
	// EditMissingGlyphs 字体缺少文字所需字形
	EditMissingGlyphs EditReason = "missingGlyphs"
	// EditLayoutRequired 内容变化需要显式选择段落排版
	EditLayoutRequired EditReason = "layoutRequired"
	// EditInvalidObject 对象数据未通过校验
	EditInvalidObject EditReason = "invalidObject"
)

// Editor 编辑OFD文档，长度单位为毫米，页面索引从0开始，实例需串行使用
// Info可修改文档元数据，通过方法管理页面、对象和资源，WriteTo输出副本，Save和SaveAs通过输出事务保存
// OnWriteProgress可选，按fonts、pages、references、resources、compress、write阶段同步回报进度，返回错误则停止保存
// completed和total为当前阶段已处理及总工作项，compress累计完成条目数且total为0，write阶段不计数
// 阶段可重复，准备完成不代表保存成功
// 回调不可重入修改编辑器，可返回context.Canceled等调用方停止原因
type Editor struct {
	OnWriteProgress          func(stage string, completed, total int) error
	Info                     DocInfo
	pages                    []PageContent
	pageCOW                  editorPageCOW
	resources                []editorResource
	runtime                  *Runtime
	pdfDestinations          *pdfDestinations
	fonts                    map[string]*FontResource
	fontRegistration         editorFontRegistration
	fontDirs                 []string
	fontFS                   []fs.FS
	fontRenderer             *Renderer
	fontSourcesCache         *fontSourceCache
	sharedFontMetrics        *renderCache[[32]byte, FontMetrics]
	sharedGlyphOutlines      *shardedGlyphOutlineCache
	sharedFontPreparations   *renderCache[preparedFontCacheKey, PreparedFont]
	fontMetrics              map[string]FontMetrics
	richGlyphBounds          *richGlyphBoundsCache
	richBidiFaces            *richBidiFaceCache
	backends                 RenderBackends
	backendsSet              bool
	images                   map[string]image.Point
	optimizedImages          map[[32]byte]CompressionOptions
	resourceID               map[editorResourceKey]string
	promoted                 map[string]string
	maxID                    uint64
	sharedIDAlloc            *atomic.Uint64
	tempIDPrefix             string
	history                  []editorChange
	historyIndex             int
	historyLimit             int
	historyBaseRefs          []string
	revision                 uint64
	fontRevision             uint64
	serial                   uint64
	source                   *editorSource
	sourceFile               os.FileInfo
	origins                  map[string]*editorObjectOrigin
	originsShared            bool
	originsVer               uint64
	pageStructureEpoch       uint64
	loadedPageEpoch          uint64
	removedPages             map[string]bool
	structureRemaps          map[string][]map[string]string
	outlines                 []byte
	encryption               *encryptionState
	encHold                  *encryptionHold
	output                   *outputOptimization
	writeGlyphRemaps         map[string]map[uint16]uint16
	saveTarget               Output
	snapshotArchive          *editorSnapshotArchive
	previewPages             map[string][]byte
	validatedPaths           *renderCache[string, bool]
	changes                  EditorChanges
	transactionChanges       *EditorChanges
	transactionConsumed      *[]string
	pendingFonts             map[string]bool
	objectIndices            map[string]*editorObjectIndex
	richIndex                *richTextIndex
	tableIndex               *tableIndex
	barcodeIndex             *barcodeIndex
	pageScope                []*parsedRes
	nameCache                *editorNameCache
	ownedReader              *Reader
	ownedOwner               *Editor
	ownedTx                  *EditorChanges
	identityCounter          *uint64
	memoryID                 uint64
	compatibility            CompatibilityOptions
	docTokens                map[string]uint64
	verTokens                map[string]uint64
	pruneComposites          bool
	sourceFontIndex          *editorSourceFontIndex
	sourceEpoch              uint64
	xmlRefCache              map[string]editorXMLRefEntry
	pendingImport            *editorPendingImport
	pendingState             *editorPendingState
	hasPendingSource         *atomic.Bool
	materializingPending     bool
	pendingMatSeq            uint64
	fontByID                 map[string]*Font
	fontByIDBase             *editorResource
	fontByIDLen              int
	fontByIDFirstID          string
	fontByIDLastID           string
	compositeByID            map[string]int
	compositeByIDBase        *editorResource
	compositeByIDLen         int
	compositeByIDFirstID     string
	compositeByIDLastID      string
	precollectedFontUsage    map[string]*editorFontUsage
	precollectedFontMapped   map[string]bool
	precollectedFontRevision uint64
	precollectedFontValid    bool
}

// editorPageFontUsage 收集单页受信任导入图元引用的字符与显式字形集合
type editorPageFontUsage struct {
	ascii  [2]uint64
	chars  map[rune]bool
	glyphs map[uint16]bool
	mapped bool
}

// editorPendingImport 管理编辑器接管的按页懒加载外部导入会话及源页标识映射
type editorPendingImport struct {
	session        importSession
	lazy           lazyEditImportSession
	sourcePageByID map[string]int
	baseRevision   uint64
}

// editorPendingState 跨撤销重做历史持久保存懒加载源页的首次物化序号与初始页面快照
type editorPendingState struct {
	seq          uint64
	readySeq     map[string]uint64
	initialPages map[string]PageContent
}

// editorXMLRefEntry 缓存包内静态XML文件的资源引用解析结果
type editorXMLRefEntry struct {
	ptr    *byte
	length int
	digest [32]byte
	refs   []string
}

// editorResource 文档内嵌资源
type editorResource struct {
	name             string
	data             []byte
	font             *Font
	image            *MultiMedia
	space            *ColorSpace
	composite        string
	vectorKey        [32]byte
	vectorStates     map[string]editorCompositeState
	objectIDs        map[string]string
	references       []string
	usage            *editorVectorUsage
	subset           *editorFontSubset
	states           map[string]editorCompositeState
	draw             *DrawParam
	drawSource       string
	upgradedSource   bool
	pinned           bool
	ownedValidated   bool
	ownedFontRev     uint64
	ownedSourceEpoch uint64
	ownedDocID       editorDocumentIdentity
}

// editorResourceKey 资源内容和字体集合索引
type editorResourceKey struct {
	checksum [32]byte
	index    int
	kind     string
}

// EditReason 编辑操作受限的原因，不依赖错误描述的语言或文案
type EditReason string

// EditError 编辑受限原因及原始错误，可通过errors.As取得Code和更具体的诊断
type EditError struct {
	Code EditReason
	Err  error
}

// NewEditor 创建空白文档，保存前至少添加一页
// 返回: *Editor 文档编辑器
func NewEditor() *Editor {
	runtime, _ := NewRuntime(RuntimeOptions{})
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return &Editor{
		runtime: runtime,
		Info: DocInfo{
			DocID:        hex.EncodeToString(id[:]),
			CreationDate: time.Now().Format("2006-01-02"),
			Creator:      ofdCreator,
		},
		fonts:            make(map[string]*FontResource),
		images:           make(map[string]image.Point),
		resourceID:       make(map[editorResourceKey]string),
		promoted:         make(map[string]string),
		fontMetrics:      make(map[string]FontMetrics),
		backends:         defaultRenderBackends(),
		backendsSet:      true,
		identityCounter:  new(uint64),
		hasPendingSource: new(atomic.Bool),
	}
}

// formatUnitID 格式化文档对象与资源标识
// 入参: id 无符号标识数值
// 返回: string 十进制标识文本
func formatUnitID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

// cloneEditorObject 复制对象全部已解析字段，保留不可变的段落信息
// 入参: object 对象内容
// 返回: GraphicObject 独立副本, error 错误信息
func cloneEditorObject(object GraphicObject) (GraphicObject, error) {
	var state *editorCompositeState
	if object.state != nil {
		copied := *object.state
		state = &copied
	}
	switch object.Type {
	case "TextObject":
		var obj TextObject
		if object.TextObject != nil {
			obj = cloneEditorData(*object.TextObject)
		}
		return GraphicObject{Type: object.Type, TextObject: &obj, state: state}, nil
	case "PathObject":
		var obj PathObject
		if object.PathObject != nil {
			obj = cloneEditorData(*object.PathObject)
		}
		return GraphicObject{Type: object.Type, PathObject: &obj, state: state}, nil
	case "ImageObject":
		var obj ImageObject
		if object.ImageObject != nil {
			obj = cloneEditorData(*object.ImageObject)
		}
		return GraphicObject{Type: object.Type, ImageObject: &obj, state: state}, nil
	case "CompositeObject":
		var obj CompositeObject
		if object.CompositeObject != nil {
			obj = cloneEditorData(*object.CompositeObject)
		}
		return GraphicObject{Type: "CompositeObject", CompositeObject: &obj, state: state}, nil
	}
	return GraphicObject{}, fmt.Errorf("unsupported object type %q", object.Type)
}

// transformEditorObject 变换独立对象副本，保留绘制属性和编辑中的段落信息
// 入参: object 对象副本, dx 横向位移, dy 纵向位移, scale 正缩放比例
// 返回: GraphicObject 变换后的对象, error 错误信息
func transformEditorObject(object GraphicObject, dx, dy, scale float64) (GraphicObject, error) {
	if object.Type == "CompositeObject" || object.Type == "TextObject" && len(object.TextObject.CGTransform) != 0 {
		return transformEditorMatrix(object, Matrix{a: scale, d: scale, e: dx, f: dy}), nil
	}
	var boundary, ctm *string
	switch object.Type {
	case "TextObject":
		obj := object.TextObject
		boundary, ctm = &obj.Boundary, &obj.CTM
		if scale != 1 {
			obj.Size *= scale
			if obj.layout != nil {
				layout := *obj.layout
				layout.options.LineHeight *= scale
				layout.options.LetterSpacing *= scale
				layout.options.WordSpacing *= scale
				layout.options.LeftIndent *= scale
				layout.options.RightIndent *= scale
				layout.options.FirstLineIndent *= scale
				obj.layout = &layout
			}
			if obj.LineWidth == 0 && !obj.LineWidthSet && obj.Stroke != nil && *obj.Stroke {
				obj.LineWidth = defaultPathLineWidth
			}
			obj.LineWidth *= scale
			var err error
			obj.DashPattern, err = scaleTextNumbers(obj.DashPattern, scale)
			if err != nil {
				return GraphicObject{}, err
			}
			if obj.DashOffset != nil {
				offset := *obj.DashOffset * scale
				obj.DashOffset = &offset
			}
			for i := range obj.TextCode {
				code := &obj.TextCode[i]
				for _, value := range []*string{&code.X, &code.Y, &code.DeltaX, &code.DeltaY} {
					*value, err = scaleTextNumbers(*value, scale)
					if err != nil {
						return GraphicObject{}, err
					}
				}
			}
		}
	case "PathObject":
		boundary, ctm = &object.PathObject.Boundary, &object.PathObject.CTM
	case "ImageObject":
		boundary, ctm = &object.ImageObject.Boundary, &object.ImageObject.CTM
	default:
		return GraphicObject{}, fmt.Errorf("unsupported object type %q", object.Type)
	}
	if clips := editorObjectClips(&object); scale != 1 && *clips != nil && (object.Type == "TextObject" || !(*clips).usesObjectMatrix()) {
		*clips = transformObjectClips(*clips, Matrix{a: scale, d: scale})
	}
	box, err := ParseBox(*boundary)
	if err != nil {
		return GraphicObject{}, err
	}
	if object.Type == "ImageObject" && *ctm == "" && scale != 1 {
		*ctm = Matrix{a: box.W, d: box.H}.String()
	}
	*boundary = fmt.Sprintf("%s %s %s %s", ofdNumber(box.X*scale+dx), ofdNumber(box.Y*scale+dy), ofdNumber(box.W*scale), ofdNumber(box.H*scale))
	if scale != 1 && (*ctm != "" || object.Type != "TextObject") {
		m := NewMatrix(*ctm)
		if object.Type != "TextObject" {
			m.a, m.b, m.c, m.d = m.a*scale, m.b*scale, m.c*scale, m.d*scale
		}
		*ctm = fmt.Sprintf("%s %s %s %s %s %s", ofdNumber(m.a), ofdNumber(m.b), ofdNumber(m.c), ofdNumber(m.d), ofdNumber(m.e*scale), ofdNumber(m.f*scale))
	}
	return object, nil
}

// scaleTextNumbers 校验并缩放文字定位数值，保留g重复编码
// 入参: value 定位数值, scale 缩放比例
// 返回: string 缩放后的数值, error 定位编码或结果错误
func scaleTextNumbers(value string, scale float64) (string, error) {
	fields := strings.Fields(value)
	for i := 0; i < len(fields); i++ {
		if fields[i] == "g" {
			if i+2 >= len(fields) {
				return "", fmt.Errorf("incomplete delta repetition")
			}
			repeat, err := strconv.Atoi(fields[i+1])
			if err != nil || repeat <= 0 {
				return "", fmt.Errorf("invalid delta repetition")
			}
			i += 2
		}
		number, err := strconv.ParseFloat(fields[i], 64)
		if err != nil || !finite(number*scale) {
			return "", fmt.Errorf("invalid scaled text position")
		}
		fields[i] = ofdNumber(number * scale)
	}
	return strings.Join(fields, " "), nil
}

// parseCreationFloat 校验并解析单个创建接口有限十进制浮点数
// 入参: field 单个数字词元
// 返回: float64 数值, error 格式或非有限错误
func parseCreationFloat(field string) (float64, error) {
	number, err := strconv.ParseFloat(field, 64)
	if err != nil || !finite(number) || strings.ContainsAny(field, "xX_") {
		return 0, fmt.Errorf("invalid number %q", field)
	}
	return number, nil
}

// validateCreationSingleNumber 零分配校验仅含单个有限十进制数的字符串
// 入参: value 待校验数值文本
// 返回: error 格式或数量错误
func validateCreationSingleNumber(value string) error {
	field, next := nextField(value, 0, false)
	if field == "" {
		return fmt.Errorf("expected 1 numbers")
	}
	if extra, _ := nextField(value, next, false); extra != "" {
		return fmt.Errorf("expected 1 numbers")
	}
	_, err := parseCreationFloat(field)
	return err
}

// validateCreationNumberCount 零分配校验含固定数量有限十进制数的字符串
// 入参: value 待校验数值文本, count 期望数值数量
// 返回: error 格式或数量错误
func validateCreationNumberCount(value string, count int) error {
	pos := 0
	for range count {
		field, next := nextField(value, pos, false)
		if field == "" {
			return fmt.Errorf("expected %d numbers", count)
		}
		if _, err := parseCreationFloat(field); err != nil {
			return err
		}
		pos = next
	}
	if extra, _ := nextField(value, pos, false); extra != "" {
		return fmt.Errorf("expected %d numbers", count)
	}
	return nil
}

// creationDeltas 零分配校验文字位移数组及g重复编码
// 入参: value 位移数组
// 返回: error 错误信息
func creationDeltas(value string) error {
	for pos := 0; pos < len(value); {
		field, next := nextField(value, pos, false)
		if field == "" {
			break
		}
		pos = next
		if field == "g" {
			cntField, next2 := nextField(value, pos, false)
			valField, next3 := nextField(value, next2, false)
			if cntField == "" || valField == "" {
				return fmt.Errorf("incomplete delta repetition")
			}
			repeat, err := strconv.Atoi(cntField)
			if err != nil || repeat <= 0 {
				return fmt.Errorf("invalid delta repetition")
			}
			field = valField
			pos = next3
		}
		if _, err := parseCreationFloat(field); err != nil {
			return err
		}
	}
	return nil
}

// creationPath 校验紧缩路径的命令及有限数值参数
// 入参: value 路径数据
// 返回: error 错误信息
func creationPath(value string) error {
	count, err := walkGeometryPath(value, nil)
	if err == nil && count == 0 {
		return fmt.Errorf("empty path")
	}
	return err
}

// creationNumbers 解析创建接口的有限十进制数值序列
// 入参: value 数值序列, count 数值数量
// 返回: []float64 数值, error 错误信息
func creationNumbers(value string, count int) ([]float64, error) {
	values := make([]float64, count)
	pos := 0
	for i := range count {
		field, next := nextField(value, pos, false)
		if field == "" {
			return nil, fmt.Errorf("expected %d numbers", count)
		}
		number, err := parseCreationFloat(field)
		if err != nil {
			return nil, err
		}
		values[i] = number
		pos = next
	}
	if extra, _ := nextField(value, pos, false); extra != "" {
		return nil, fmt.Errorf("expected %d numbers", count)
	}
	return values, nil
}

// parseCreationBoxNumbers 零分配解析四个有限十进制边界坐标
// 入参: value 边界文本
// 返回: Box 矩形坐标, error 数量或格式错误
func parseCreationBoxNumbers(value string) (Box, error) {
	var values [4]float64
	pos := 0
	for i := range 4 {
		field, next := nextField(value, pos, false)
		if field == "" {
			return Box{}, fmt.Errorf("expected 4 numbers")
		}
		number, err := parseCreationFloat(field)
		if err != nil {
			return Box{}, err
		}
		values[i] = number
		pos = next
	}
	if extra, _ := nextField(value, pos, false); extra != "" {
		return Box{}, fmt.Errorf("expected 4 numbers")
	}
	return Box{X: values[0], Y: values[1], W: values[2], H: values[3]}, nil
}

// creationBox 校验对象边界
// 入参: value 边界描述
// 返回: Box 矩形, error 错误信息
func creationBox(value string) (Box, error) {
	box, err := parseCreationBoxNumbers(value)
	if err != nil {
		return Box{}, err
	}
	if err := validateCreationBox(box); err != nil {
		return Box{}, err
	}
	return box, nil
}

// validateCreationBox 校验编辑范围的有限坐标、端点及正尺寸
// 入参: box 矩形范围
// 返回: error 非有限坐标或非正尺寸
func validateCreationBox(box Box) error {
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return fmt.Errorf("boundary coordinates must be finite")
	}
	if box.W <= 0 || box.H <= 0 {
		return fmt.Errorf("boundary dimensions must be positive")
	}
	return nil
}

// objectBox 校验已有对象边界的有限坐标及非负尺寸
// 入参: value 边界文本
// 返回: Box 范围, error 错误信息
func objectBox(value string) (Box, error) {
	box, err := parseCreationBoxNumbers(value)
	if err != nil {
		return Box{}, err
	}
	if err := validateObjectBox(box); err != nil {
		return Box{}, err
	}
	return box, nil
}

// validateObjectBox 校验对象边界的有限坐标、端点及非负尺寸
// 入参: box 矩形范围
// 返回: error 非有限坐标或负尺寸
func validateObjectBox(box Box) error {
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return fmt.Errorf("boundary coordinates must be finite")
	}
	if box.W < 0 || box.H < 0 {
		return fmt.Errorf("boundary dimensions must be non-negative")
	}
	return nil
}

// creationColor 校验默认RGB颜色空间中的基本颜色
// 入参: color 颜色
// 返回: error 错误信息
func creationColor(color *FillColor) error {
	if color == nil {
		return nil
	}
	if color.ColorSpace != "" || color.Index != nil || color.Pattern != nil || color.AxialShd != nil || color.RadialShd != nil || color.GouraudShd != nil || color.LaGouraudShd != nil || color.unsupported {
		return fmt.Errorf("only direct RGB colors are supported for creation")
	}
	values, err := creationNumbers(color.Value, 3)
	if err != nil {
		return err
	}
	for _, value := range values {
		if value < 0 || value > 255 || math.Trunc(value) != value {
			return fmt.Errorf("RGB channels must be integers between 0 and 255")
		}
	}
	if color.Alpha != nil && (*color.Alpha < 0 || *color.Alpha > 255) {
		return fmt.Errorf("color alpha must be between 0 and 255")
	}
	return nil
}

// finite 判断数值是否有限
// 入参: value 数值
// 返回: bool 是否有限
func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// ofdNumber 格式化OFD数值
// 入参: value 数值
// 返回: string 数值文本
func ofdNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// escapeOFDText 转义控制字符和反斜线，空格由XML写出层转义
// 入参: value 原文
// 返回: string OFD文字编码
func escapeOFDText(value string) string {
	var text strings.Builder
	for _, char := range value {
		if char < ' ' || char == '\\' || char == '\ufffe' || char == '\uffff' {
			fmt.Fprintf(&text, "\\%04X", char)
		} else {
			text.WriteRune(char)
		}
	}
	return text.String()
}

// sameFS 判断两个字体文件系统配置是否明确不可变且等价，避免可变文件系统跳过缓存刷新
// 入参: left 原文件系统, right 新文件系统
// 返回: bool 是否等价
func sameFS(left, right fs.FS) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	l, lok := left.(embed.FS)
	r, rok := right.(embed.FS)
	return lok && rok && l == r
}

// sameFontFS 判断字体文件系统切片配置是否完全一致
// 入参: left 原配置, right 新配置
// 返回: bool 是否一致
func sameFontFS(left, right []fs.FS) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !sameFS(left[i], right[i]) {
			return false
		}
	}
	return true
}

// sameRenderBackends 判断完整后端组合的不可变配置是否完全一致
// 入参: left 原后端组合, right 新后端组合
// 返回: bool 是否一致
func sameRenderBackends(left, right RenderBackends) bool {
	return sameBackend(left.FontResources, right.FontResources) &&
		sameBackend(left.Fonts, right.Fonts) &&
		sameBackend(left.Geometry, right.Geometry) &&
		sameBackend(left.Compiler, right.Compiler) &&
		sameBackend(left.Raster, right.Raster) &&
		sameBackend(left.SVG, right.SVG) &&
		sameBackend(left.PDF, right.PDF) &&
		sameBackend(left.XPS, right.XPS)
}

// cgTransformsSorted 判断字形映射列表是否已按CodePosition非递减排列
// 入参: transforms 字形映射切片
// 返回: bool 是否已有序
func cgTransformsSorted(transforms []CGTransform) bool {
	for i := 1; i < len(transforms); i++ {
		if transforms[i].CodePosition < transforms[i-1].CodePosition {
			return false
		}
	}
	return true
}

// isPlainEscapedOFDText 判断文本编码是否不含反斜线转义、换行及控制字符，可零分配直读与原样保留
// 入参: value 文本编码内容
// 返回: bool 是否可直接按UTF-8扫描且无需重新转义
func isPlainEscapedOFDText(value string) bool {
	for i := 0; i < len(value); {
		b := value[i]
		if b < utf8.RuneSelf {
			if b < ' ' || b == '\\' {
				return false
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(value[i:])
		if r == '\ufffe' || r == '\uffff' {
			return false
		}
		i += sz
	}
	return true
}

// editReason 提取编辑错误分类，未分类的校验错误作为对象数据异常
// 入参: err 校验错误
// 返回: EditReason 原因
func editReason(err error) EditReason {
	var missing *MissingGlyphError
	if errors.As(err, &missing) {
		return EditMissingGlyphs
	}
	var failure *EditError
	if errors.As(err, &failure) {
		return failure.Code
	}
	return EditInvalidObject
}

// Close 释放编辑器持有的临时快照缓存并清理敏感凭据状态，重复调用安全
// 返回: error 关闭错误
func (e *Editor) Close() error {
	if e == nil {
		return nil
	}
	var err error
	if e.pendingImport != nil {
		err = errors.Join(err, e.pendingImport.close())
		e.pendingImport = nil
	}
	if e.hasPendingSource != nil {
		e.hasPendingSource.Store(false)
	}
	if e.ownedReader != nil && e.ownedOwner == e {
		err = errors.Join(err, e.ownedReader.Close())
	}
	e.encHold.release()
	e.encHold = nil
	e.encryption = nil
	if e.snapshotArchive != nil {
		if e.snapshotArchive.retained != nil {
			e.snapshotArchive.retained.clear()
		}
		e.snapshotArchive.files = nil
		e.snapshotArchive.retained = nil
		e.snapshotArchive = nil
	}
	e.previewPages = nil
	e.objectIndices = nil
	e.fontRenderer = nil
	e.fontMetrics = nil
	e.resetRichTextCaches()
	e.fontSourcesCache = nil
	e.sharedFontMetrics = nil
	e.sharedGlyphOutlines = nil
	e.sharedFontPreparations = nil
	e.validatedPaths = nil
	e.nameCache = nil
	e.richIndex = nil
	e.tableIndex = nil
	e.barcodeIndex = nil
	e.history = nil
	e.historyIndex = 0
	e.source = nil
	e.ownedReader = nil
	e.ownedOwner = nil
	e.ownedTx = nil
	e.docTokens = nil
	e.verTokens = nil
	e.saveTarget = nil
	e.resetFontByID()
	e.resetCompositeByID()
	e.clearPrecollectedFontUsage()
	return err
}

// SetFontDirs 设置编辑与几何度量使用的外部字体目录，不嵌入或替换文档字体
// 入参: dirs 字体目录，空参数清除目录配置
func (e *Editor) SetFontDirs(dirs ...string) {
	if e == nil || slices.Equal(e.fontDirs, dirs) {
		return
	}
	e.fontDirs = slices.Clone(dirs)
	e.fontRenderer = nil
	e.fontSourcesCache = nil
	e.sharedFontPreparations = nil
	e.fontMetrics = make(map[string]FontMetrics)
	e.resetRichTextCaches()
}

// SetFontFS 设置编辑与几何度量使用的外部字体来源，不嵌入或替换文档字体
// 入参: fsys 字体文件系统，空参数清除文件系统配置
func (e *Editor) SetFontFS(fsys ...fs.FS) {
	if e == nil || sameFontFS(e.fontFS, fsys) {
		return
	}
	e.fontFS = slices.Clone(fsys)
	e.fontRenderer = nil
	e.fontSourcesCache = nil
	e.sharedFontPreparations = nil
	e.fontMetrics = make(map[string]FontMetrics)
	e.resetRichTextCaches()
}

// SetPageCompiler 设置编辑对象度量使用的页面编译器，不改变文档或撤销历史
// 与Renderer使用相同实例可统一显示、搜索和选区，nil禁用度量，不隐式回退
// 入参: compiler 页面编译器
func (e *Editor) SetPageCompiler(compiler PageCompiler) {
	if e == nil {
		return
	}
	e.backendsSet = true
	if sameBackend(e.backends.Compiler, compiler) {
		return
	}
	e.backends.Compiler = compiler
	e.fontRenderer = nil
}

// SetRenderBackends 设置完整后端组合，字体能力变化时更新度量，不改变文档或撤销历史
// 入参: backends 后端组合，未配置的能力不会沿用默认实现
func (e *Editor) SetRenderBackends(backends RenderBackends) {
	if e == nil {
		return
	}
	e.backendsSet = true
	if sameRenderBackends(e.backends, backends) {
		return
	}
	fontsChanged := !sameBackend(e.backends.Fonts, backends.Fonts)
	geomChanged := !sameBackend(e.backends.Geometry, backends.Geometry)
	if !sameBackend(e.backends.FontResources, backends.FontResources) {
		e.clearFontResourceCache()
	}
	e.backends = backends
	e.fontRenderer = nil
	if fontsChanged {
		e.fontMetrics = make(map[string]FontMetrics)
		e.resetRichTextCaches()
		e.sharedFontMetrics = nil
		e.sharedFontPreparations = nil
		e.sharedGlyphOutlines = nil
	} else if geomChanged {
		e.resetRichTextCaches()
		e.sharedGlyphOutlines = nil
	}
}

// Backends 返回编辑器后端配置副本
// 返回: RenderBackends 后端组合
func (e *Editor) Backends() RenderBackends {
	if e == nil {
		return RenderBackends{}
	}
	return e.backends
}

// SetRuntime 替换后续操作的运行时调度与缓存策略，需与编辑操作串行调用
// 已创建的阅读器和快照继续使用原策略，不修改文档或撤销记录
// 入参: runtime 共享运行时策略，nil使用默认策略
func (e *Editor) SetRuntime(runtime *Runtime) {
	if e == nil {
		return
	}
	if runtime == nil {
		runtime, _ = NewRuntime(RuntimeOptions{})
	}
	if runtime == e.runtime {
		return
	}
	e.runtime = runtime
	if e.snapshotArchive != nil {
		if e.snapshotArchive.retained != nil {
			e.snapshotArchive.retained.clear()
		}
		e.snapshotArchive.files = nil
		e.snapshotArchive.retained = nil
		e.snapshotArchive = nil
	}
	e.fontRenderer = nil
	e.resetRichTextCaches()
	e.fontSourcesCache = newFontSourceCache(runtime)
	e.sharedFontMetrics = nil
	e.sharedGlyphOutlines = nil
	e.sharedFontPreparations = nil
	e.validatedPaths = nil
	if e.source != nil {
		source := *e.source
		e.source = &source
		e.source.reader = cloneEditorReader(e.source.reader)
		e.source.reader.runtime = runtime
		e.source.reader.pageContents = newRenderCache[pageContentKey, PageContent](runtime, 16<<20)
		e.source.reader.stampSealCache = newStampSealCache(runtime)
	}
}

// InheritRendererCache 继承已有渲染器的线程安全字体度量、字形轮廓与字体来源索引缓存，消除进入编辑态时的字体冷启动重读
// 入参: src 源渲染器
func (e *Editor) InheritRendererCache(src *Renderer) {
	if e == nil || src == nil {
		return
	}
	sameFontsBackend := sameBackend(e.backends.Fonts, src.backends.Fonts)
	if sameFontsBackend {
		if src.fontMetrics != nil {
			e.sharedFontMetrics = src.fontMetrics
		}
		if sameBackend(e.backends.Geometry, src.backends.Geometry) && src.glyphOutlines != nil {
			e.sharedGlyphOutlines = src.glyphOutlines
		}
		if src.fontPreparations != nil {
			e.sharedFontPreparations = src.fontPreparations
		}
	}
	if src.fontSourcesCache != nil && src.fontSourcesCache.shared != nil && src.fontSourcesCache.data != nil && src.fontSourcesCache.collections != nil && slices.Equal(e.fontDirs, src.fontDirs) && sameInheritFontFS(e.fontFS, src.fontFS) {
		var resolved *renderCache[fontSourceKey, fontSourceResolved]
		if sameFontsBackend && src.fontSourcesCache.resolved != nil {
			resolved = src.fontSourcesCache.resolved
		} else {
			resolved = newRenderCache[fontSourceKey, fontSourceResolved](e.runtime, 64<<20)
		}
		e.fontSourcesCache = &fontSourceCache{
			shared:      src.fontSourcesCache.shared,
			data:        src.fontSourcesCache.data,
			collections: src.fontSourcesCache.collections,
			resolved:    resolved,
			embedded:    src.fontSourcesCache.embedded,
		}
	}
	if e.fontRenderer != nil {
		e.fontRenderer.InheritCache(src, true)
	}
}

// HasPendingSource 判断编辑器是否仍挂接有未完成的按页懒加载导入源
// 返回: bool 是否存在待转换页面或延迟文档结构
func (e *Editor) HasPendingSource() bool {
	return e != nil && e.hasPendingSource != nil && e.hasPendingSource.Load()
}

// StepPendingSource 按单步粒度推进后台待转换页面或延迟文档结构，全部完成后自动收尾并释放导入会话
// 入参: ctx 取消Context
// 返回: bool 全部待处理导入源是否已完成, error 转换或取消错误
func (e *Editor) StepPendingSource(ctx context.Context) (bool, error) {
	if e == nil || e.pendingImport == nil {
		return true, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	prevMat := e.materializingPending
	e.materializingPending = true
	done, err := e.pendingImport.lazy.stepPending(ctx)
	e.materializingPending = prevMat
	if err != nil {
		return false, err
	}
	e.syncPendingReadySeq()
	e.objectIndices = nil
	if !done {
		return false, nil
	}
	if err := e.EnsureComplete(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureComplete 补齐全部尚未转换的懒加载源页面与延迟文档结构并释放导入会话，已完成时幂等返回nil
// 入参: ctx 取消控制上下文
// 返回: error 转换或关闭错误
func (e *Editor) EnsureComplete(ctx context.Context) error {
	if e == nil || e.pendingImport == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := e.pendingImport
	mutated := e.revision != pending.baseRevision
	prevMat := e.materializingPending
	e.materializingPending = true
	err := pending.lazy.completePending(ctx, mutated)
	e.materializingPending = prevMat
	if err != nil {
		return err
	}
	e.syncPendingReadySeq()
	e.invalidatePreviewPages(EditorChanges{All: true})
	e.objectIndices = nil
	closeErr := pending.close()
	e.pendingImport = nil
	if e.hasPendingSource != nil {
		e.hasPendingSource.Store(false)
	}
	return closeErr
}

// PageCount 获取当前页数
// 返回: int 页数
func (e *Editor) PageCount() int {
	return len(e.pages)
}

// SetInfo 更新文档元数据，独立保存输入并计入修订和撤销记录
// 入参: info 完整元数据，未修改字段由调用方保留
func (e *Editor) SetInfo(info DocInfo) {
	if docInfoEqual(e.Info, info) {
		return
	}
	before, after := cloneEditorData(e.Info), cloneEditorData(info)
	e.Info = cloneEditorData(after)
	if change := e.recordChange(); change != nil {
		change.undo = func(e *Editor) { e.Info = cloneEditorData(before) }
		change.redo = func(e *Editor) { e.Info = cloneEditorData(after) }
	}
}

// Page 获取页面的独立副本，修改副本不影响文档
// 入参: index 页面索引
// 返回: *PageContent 页面内容, error 错误信息
func (e *Editor) Page(index int) (*PageContent, error) {
	return e.PageContext(context.Background(), index)
}

// PageContext 获取独立页面副本，读取、解析及整理对象时响应取消
// 入参: ctx 取消Context, index 页面索引
// 返回: *PageContent 页面内容, error 读取或取消错误
func (e *Editor) PageContext(ctx context.Context, index int) (*PageContent, error) {
	page, err := e.pageContext(ctx, index)
	if err != nil {
		return nil, err
	}
	result := cloneEditorData(*page)
	result.XMLName = xml.Name{Space: ofdNamespace2016, Local: "Page"}
	for i := range result.Content.Layer {
		layer := &result.Content.Layer[i]
		layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject = nil, nil, nil, nil
		for _, object := range layer.Objects {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			switch object.Type {
			case "TextObject":
				layer.TextObject = append(layer.TextObject, *object.TextObject)
			case "PathObject":
				layer.PathObject = append(layer.PathObject, *object.PathObject)
			case "ImageObject":
				layer.ImageObject = append(layer.ImageObject, *object.ImageObject)
			case "CompositeObject":
				layer.CompositeObject = append(layer.CompositeObject, *object.CompositeObject)
			}
		}
	}
	return &result, nil
}

// AddPage 添加页面及默认正文图层
// 入参: width 页面宽度, height 页面高度
// 返回: int 页面索引, error 错误信息
func (e *Editor) AddPage(width, height float64) (int, error) {
	if !finite(width) || !finite(height) || width <= 0 || height <= 0 {
		return 0, fmt.Errorf("page dimensions must be finite and positive")
	}
	if err := e.prepareSourceIDs(); err != nil {
		return 0, err
	}
	if e.currentMaxID() > maxUnitID-2 {
		return 0, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	pageID, err := e.nextID()
	if err != nil {
		return 0, err
	}
	layerID, err := e.nextID()
	if err != nil {
		return 0, err
	}
	e.cowPrepareAppend()
	e.pages = append(e.pages, PageContent{
		ID:      pageID,
		Area:    PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(width), ofdNumber(height))},
		Content: Content{Layer: []Layer{{ID: layerID, Type: "Body"}}},
	})
	e.cowFinishAppend()
	index := len(e.pages) - 1
	e.recordPageAddition(index)
	return index, nil
}

// CopyPage 复制页面并追加到文档末尾，分配新标识，复用字体和图片资源
// 副本可独立修改，位置通过MovePage调整
// 入参: index 原页面索引
// 返回: int 副本页面索引, error 错误信息
func (e *Editor) CopyPage(index int) (int, error) {
	indexes, err := e.CopyPages([]int{index})
	if err != nil {
		return 0, err
	}
	return indexes[0], nil
}

// CopyPages 按指定顺序复制页面并追加到文档末尾，一次操作计入一条撤销记录
// 入参: indexes 不重复的原页面索引
// 返回: []int 副本页面索引, error 错误信息
func (e *Editor) CopyPages(indexes []int) ([]int, error) {
	return e.CopyPagesContext(context.Background(), indexes)
}

// CopyPagesContext 复制页面并响应取消，准备期间不提交页面或撤销记录
// 入参: ctx 取消Context, indexes 不重复的原页面索引
// 返回: []int 副本页面索引, error 校验、复制或取消错误
func (e *Editor) CopyPagesContext(ctx context.Context, indexes []int) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return nil, err
	}
	if len(indexes) == 0 {
		return nil, nil
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	at := len(e.pages)
	source, err := e.readerContext(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	if _, err := e.importPages(ctx, source, indexes, at, true, PageImportOptions{}); err != nil {
		return nil, err
	}
	result := make([]int, len(indexes))
	for i := range result {
		result[i] = at + i
	}
	return result, nil
}

// DeletePage 删除页面，输出时清理相关目录、跳转、注释和签章位置，保留其他页面及原始签名凭据
// 入参: index 页面索引
// 返回: error 错误信息
func (e *Editor) DeletePage(index int) error {
	return e.DeletePages([]int{index})
}

// DeletePages 删除指定页面，输出时清理页面引用，一次操作计入一条撤销记录
// 入参: indexes 不重复的页面索引
// 返回: error 错误信息
func (e *Editor) DeletePages(indexes []int) error {
	return e.DeletePagesContext(context.Background(), indexes)
}

// DeletePagesContext 按取消上下文删除指定页面，输出时清理页面引用，一次操作计入一条撤销记录
// 入参: ctx 取消上下文，nil使用后台上下文, indexes 不重复的页面索引
// 返回: error 参数或取消错误
func (e *Editor) DeletePagesContext(ctx context.Context, indexes []int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return err
	}
	if len(indexes) == 0 {
		return nil
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.ensurePendingPagesContext(ctx, indexes); err != nil {
			return err
		}
	}
	indexes = slices.Clone(indexes)
	slices.Sort(indexes)
	hasBarcode := false
	if e.source != nil {
		if index := e.barcodeMetadataIndex(); index.err == nil && len(index.pageHas) > 0 {
			for _, indexPage := range indexes {
				if index.pageHas[editorResourceID(e.pages[indexPage].ID)] {
					hasBarcode = true
					break
				}
			}
		}
	}
	saved := make([]PageContent, len(indexes))
	remove := func(e *Editor) {
		for i, index := range indexes {
			saved[i] = copyEditorPage(e.pages[index])
		}
		e.removedPages = maps.Clone(e.removedPages)
		if e.removedPages == nil {
			e.removedPages = make(map[string]bool)
		}
		for _, page := range saved {
			e.removedPages[editorResourceID(page.ID)] = true
		}
		if hasBarcode {
			e.pruneComposites = true
		}
		e.cowFreezeFrom(indexes[0])
		kept, next := e.pages[:0], 0
		for index, page := range e.pages {
			if next < len(indexes) && index == indexes[next] {
				next++
			} else {
				kept = append(kept, page)
			}
		}
		clear(e.pages[len(kept):])
		e.pages = kept
		e.cowSyncFrom(indexes[0])
	}
	fontsChanged := false
	for _, index := range indexes {
		if !e.pageNoLocalRes(index) {
			fontsChanged = true
			break
		}
	}
	previousRemoved := e.removedPages
	previousPrune := e.pruneComposites
	remove(e)
	if change := e.recordChangeScope(EditorChanges{All: true, FontsChanged: fontsChanged, FontsOverwritten: fontsChanged}); change != nil {
		change.undo = func(e *Editor) {
			e.removedPages = previousRemoved
			e.pruneComposites = previousPrune
			e.cowFreezeFrom(indexes[0])
			pages := make([]PageContent, len(e.pages)+len(saved))
			kept, removed := 0, 0
			for index := range pages {
				if removed < len(indexes) && index == indexes[removed] {
					pages[index] = copyEditorPage(saved[removed])
					removed++
				} else {
					pages[index] = e.pages[kept]
					kept++
				}
			}
			e.pages = pages
			e.cowSyncFrom(indexes[0])
		}
		change.redo = remove
	}
	return nil
}

// MovePage 移动页面，保留页面及对象标识
// 入参: from 原页面索引, to 移动后的页面索引
// 返回: error 错误信息
func (e *Editor) MovePage(from, to int) error {
	if from < 0 || from >= len(e.pages) {
		return fmt.Errorf("page index %d out of range", from)
	}
	if to < 0 || to >= len(e.pages) {
		return fmt.Errorf("page index %d out of range", to)
	}
	if from == to {
		return nil
	}
	lo, hi := min(from, to), max(from, to)
	e.cowFreezeRange(lo, hi)
	moveEditorItem(e.pages, from, to)
	if change := e.recordChange(); change != nil {
		change.undo = func(e *Editor) {
			e.cowFreezeRange(lo, hi)
			moveEditorItem(e.pages, to, from)
		}
		change.redo = func(e *Editor) {
			e.cowFreezeRange(lo, hi)
			moveEditorItem(e.pages, from, to)
		}
	}
	return nil
}

// MovePages 按指定顺序将页面移动到移除这些页面后的目标位置，保留页面及对象标识
// 一次操作计入一条撤销记录，不解析或重写页面内容
// 入参: indexes 不重复的原页面索引, to 移动后的起始页面索引，最大值为总页数减去移动页数
// 返回: error 错误信息
func (e *Editor) MovePages(indexes []int, to int) error {
	return e.MovePagesContext(context.Background(), indexes, to)
}

// MovePagesContext 按取消上下文将指定页面移动到目标位置，一次操作计入一条撤销记录
// 入参: ctx 取消上下文，nil使用后台上下文, indexes 不重复的原页面索引, to 移动后的起始页面索引
// 返回: error 参数或取消错误
func (e *Editor) MovePagesContext(ctx context.Context, indexes []int, to int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return err
	}
	if to < 0 || to > len(e.pages)-len(indexes) {
		return fmt.Errorf("page index %d out of range", to)
	}
	if len(indexes) == 0 {
		return nil
	}
	selected := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		selected[index] = true
	}
	order := make([]int, 0, len(e.pages))
	for index := range e.pages {
		if !selected[index] {
			order = append(order, index)
		}
	}
	order = slices.Insert(order, to, indexes...)
	changed := false
	for index, previous := range order {
		changed = changed || index != previous
	}
	if !changed {
		return nil
	}
	e.reorderPages(order)
	if change := e.recordChange(); change != nil {
		inverse := make([]int, len(order))
		for index, previous := range order {
			inverse[previous] = index
		}
		change.undo = func(e *Editor) { e.reorderPages(inverse) }
		change.redo = func(e *Editor) { e.reorderPages(order) }
	}
	return nil
}

// ResizePage 调整页面尺寸，不缩放或移动页面内的对象
// 入参: index 页面索引, width 页面宽度, height 页面高度
// 返回: error 错误信息
func (e *Editor) ResizePage(index int, width, height float64) error {
	return e.ResizePages([]int{index}, width, height)
}

// ResizePages 统一调整指定页面尺寸，不缩放或移动对象，一次操作计入一条撤销记录
// 入参: indexes 不重复的页面索引, width 页面宽度, height 页面高度
// 返回: error 错误信息
func (e *Editor) ResizePages(indexes []int, width, height float64) error {
	return e.ResizePagesContext(context.Background(), indexes, width, height)
}

// ResizePagesContext 按取消上下文统一调整指定页面尺寸，不缩放或移动对象，一次操作计入一条撤销记录
// 入参: ctx 取消上下文，nil使用后台上下文, indexes 不重复的页面索引, width 页面宽度, height 页面高度
// 返回: error 参数或取消错误
func (e *Editor) ResizePagesContext(ctx context.Context, indexes []int, width, height float64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return err
	}
	if err := e.ensurePendingPagesContext(ctx, indexes); err != nil {
		return err
	}
	if !finite(width) || !finite(height) || width <= 0 || height <= 0 {
		return fmt.Errorf("page dimensions must be finite and positive")
	}
	before := make([]PageArea, len(indexes))
	after := make([]PageArea, len(indexes))
	changed := false
	for i, index := range indexes {
		box, err := e.pageAreaBox(index)
		if err != nil {
			return err
		}
		if err := validateCreationBox(Box{X: box.X, Y: box.Y, W: width, H: height}); err != nil {
			return err
		}
		page := &e.pages[index]
		before[i] = page.Area
		next := page.Area
		formatted := fmt.Sprintf("%s %s %s %s", ofdNumber(box.X), ofdNumber(box.Y), ofdNumber(width), ofdNumber(height))
		next.PhysicalBox = formatted
		if strings.TrimSpace(next.ApplicationBox) != "" {
			if appBox, appErr := ParseBox(next.ApplicationBox); appErr == nil && appBox == box {
				next.ApplicationBox = formatted
			}
		}
		if strings.TrimSpace(next.ContentBox) != "" {
			if contentBox, contentErr := ParseBox(next.ContentBox); contentErr == nil && contentBox == box {
				next.ContentBox = formatted
			}
		}
		after[i] = next
		changed = changed || before[i] != after[i]
	}
	if !changed {
		return nil
	}
	indexes = slices.Clone(indexes)
	resize := func(e *Editor) {
		for i, index := range indexes {
			e.cowPreparePage(index)
			e.pages[index].Area = after[i]
		}
	}
	if change := e.recordChange(); change != nil {
		change.undo = func(e *Editor) {
			for i, index := range indexes {
				e.cowPreparePage(index)
				e.pages[index].Area = before[i]
			}
		}
		change.redo = resize
	}
	resize(e)
	return nil
}

// AddImage 注册PNG、JPEG、BMP、单页TIFF、JBIG2、JPEG XL或JPEG XR图片，重复资源复用标识，引用后写入文档
// 不透明纯黑白PNG仅在不含附加信息且无损JBIG2编码更小时转换，JPEG XR与JPEG XL自动转为无损PNG或JBIG2，其他标准图片保留原始编码
// 入参: data 图片数据
// 返回: string 图片资源标识, error 错误信息
func (e *Editor) AddImage(data []byte) (string, error) {
	return e.AddImageContext(context.Background(), data)
}

// AddImageContext 注册图片资源，解析、标识扫描及黑白压缩期间响应取消
// 图片格式及编码保留规则与AddImage相同，取消时不注册新资源
// 入参: ctx 取消Context, data 图片数据
// 返回: string 图片资源标识, error 注册或取消错误
func (e *Editor) AddImageContext(ctx context.Context, data []byte) (string, error) {
	id, err := e.addDecodedImageContext(ctx, data, nil)
	if err == nil {
		e.pinResource(id)
	}
	return id, err
}

// ImageSize 获取图片资源的像素尺寸，优先复用注册结果，不解码像素
// 入参: id 图片资源标识
// 返回: image.Point 像素宽高, error 资源或格式错误
func (e *Editor) ImageSize(id string) (image.Point, error) {
	return e.editorImage(id)
}

// PageImageSize 在指定页面资源作用域下获取图片资源的像素尺寸，不解码像素
// 入参: page 零基页面索引, id 图片资源标识
// 返回: image.Point 像素宽高, error 索引、资源或格式错误
func (e *Editor) PageImageSize(page int, id string) (image.Point, error) {
	if e == nil {
		return image.Point{}, fmt.Errorf("editor is nil")
	}
	if _, err := e.page(page); err != nil {
		return image.Point{}, err
	}
	defer e.bindPageIndex(page)()
	return e.editorImage(id)
}

// ImageData 读取图片资源的原始编码字节及格式名称，兼容源文档资源与编辑态新增图片
// 入参: ctx 取消Context（可为nil）, id 图片资源标识
// 返回: []byte 原始图片字节副本, string 小写格式名称, error 资源、读取或取消错误
func (e *Editor) ImageData(ctx context.Context, id string) ([]byte, string, error) {
	if e == nil {
		return nil, "", fmt.Errorf("editor is nil")
	}
	return e.editorImageData(ctx, id)
}

// PageImageData 在指定页面资源作用域下读取图片资源原始编码字节及格式名称
// 入参: ctx 取消Context（可为nil）, page 零基页面索引, id 图片资源标识
// 返回: []byte 原始图片字节副本, string 小写格式名称, error 索引、资源、读取或取消错误
func (e *Editor) PageImageData(ctx context.Context, page int, id string) ([]byte, string, error) {
	if e == nil {
		return nil, "", fmt.Errorf("editor is nil")
	}
	if _, err := e.page(page); err != nil {
		return nil, "", err
	}
	defer e.bindPageIndex(page)()
	return e.editorImageData(ctx, id)
}

// AddObject 按添加顺序放入正文图层，支持文字、路径、图片和矢量资源实例，自动分配对象ID
// 支持已注册资源、颜色、渐变、裁剪和动作；原对象复制保留原文结构
// 入参: page 页面索引, object 对象内容，添加后不再引用调用方的可变数据
// 返回: string 对象标识, error 错误信息
func (e *Editor) AddObject(page int, object GraphicObject) (string, error) {
	ids, err := e.CopyObjects(page, []GraphicObject{object}, 0, 0)
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

// Object 获取对象的独立副本，修改副本不影响文档
// 可编辑的继承样式解析为直接属性；仅在对象修改或复制时写入独立样式
// 副本保留捕获时的原文来源，后续变换与撤销不改变其复制语义
// 入参: page 页面索引, id 对象标识
// 返回: GraphicObject 对象内容, error 错误信息
func (e *Editor) Object(page int, id string) (GraphicObject, error) {
	layer, index, err := e.findObject(page, id)
	if err != nil {
		return GraphicObject{}, err
	}
	object, err := cloneEditorObject(layer.Objects[index])
	object.origin = e.objectOrigin(id)
	if err := e.attachRichTextSnapshot(page, &object); err != nil {
		return GraphicObject{}, err
	}
	return object, err
}

// UpdateObject 替换对象内容，保留原对象标识和绘制顺序，校验规则与AddObject相同
// 入参: page 页面索引, id 对象标识, object 新内容，忽略其ID且不引用调用方的可变数据
// 返回: error 错误信息
func (e *Editor) UpdateObject(page int, id string, object GraphicObject) error {
	switch object.Type {
	case "TextObject":
		copied := *object.TextObject
		copied.ID = id
		object.TextObject = &copied
	case "PathObject":
		copied := *object.PathObject
		copied.ID = id
		object.PathObject = &copied
	case "ImageObject":
		copied := *object.ImageObject
		copied.ID = id
		object.ImageObject = &copied
	case "CompositeObject":
		copied := *object.CompositeObject
		copied.ID = id
		object.CompositeObject = &copied
	default:
		return fmt.Errorf("unsupported object type %q", object.Type)
	}
	return e.UpdateObjects(page, []GraphicObject{object})
}

// DeleteObject 删除对象，不回收资源或复用标识
// 入参: page 页面索引, id 对象标识
// 返回: error 错误信息
func (e *Editor) DeleteObject(page int, id string) error {
	return e.DeleteObjects(page, []string{id})
}

// MoveObject 调整同一图层或末级页块内的绘制顺序，保留对象标识和内容
// 入参: page 页面索引, id 对象标识, to 直接容器内的对象索引，0为最底层，末尾为最顶层
// 返回: error 错误信息
func (e *Editor) MoveObject(page int, id string, to int) error {
	layer, from, err := e.findObject(page, id)
	if err != nil {
		return err
	}
	_, siblings := e.objectOrderIndexes(page, layer, id)
	from = slices.Index(siblings, from)
	if to < 0 || to >= len(siblings) {
		return fmt.Errorf("object index %d out of range", to)
	}
	if from == to {
		return nil
	}
	capability, err := e.ObjectCapabilities(page, id)
	if err != nil {
		return err
	}
	if !capability.Order {
		return fmt.Errorf("object %q cannot be reordered", id)
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	for i := range layers {
		if layers[i].ID == layer.ID {
			objects := make([]GraphicObject, len(siblings))
			for j, index := range siblings {
				objects[j] = layer.Objects[index]
			}
			moveEditorItem(objects, from, to)
			for j, index := range siblings {
				layers[i].Objects[index] = objects[j]
			}
		}
	}
	e.replaceLayers(page, layers)
	return nil
}

// AddText 添加文字，按显式换行和嵌入字体度量定位，不自动折行或进行复杂文字塑形
// 入参: page 页面索引, box 文字边界, value 原文, fontID 字体资源标识, size 字号
// 返回: string 对象标识, error 错误信息
func (e *Editor) AddText(page int, box Box, value, fontID string, size float64) (string, error) {
	defer e.bindPageIndex(page)()
	object := GraphicObject{Type: "TextObject", TextObject: &TextObject{
		Boundary: fmt.Sprintf("%s %s %s %s", ofdNumber(box.X), ofdNumber(box.Y), ofdNumber(box.W), ofdNumber(box.H)),
		Font:     fontID, Size: size,
	}}
	if err := e.LayoutText(object.TextObject, value, TextLayout{}); err != nil {
		return "", err
	}
	return e.AddObject(page, object)
}

// UpdateText 按现有段落选项重排横向文字，保留对象标识、顺序、边界及绘制属性
// 自定义文字定位使用UpdateObject，字体塑形沿用既有段落选项
// 入参: page 页面索引, id 文字对象标识, value 原文, fontID 字体资源标识, size 字号
// 返回: error 错误信息
func (e *Editor) UpdateText(page int, id, value, fontID string, size float64) error {
	defer e.bindPageIndex(page)()
	layer, index, err := e.findObject(page, id)
	if err != nil {
		return err
	}
	if layer.Objects[index].Type != "TextObject" {
		return fmt.Errorf("object %q is not text", id)
	}
	object := copyEditorGraphicObject(layer.Objects[index])
	before := cloneEditorData(*object.TextObject)
	object.TextObject.Font, object.TextObject.Size = fontID, size
	_, layout := object.TextObject.TextLayout()
	if err := e.layoutTextPreservingOrigin(object.TextObject, value, layout, before); err != nil {
		return err
	}
	return e.UpdateObject(page, id, object)
}

// TransformObject 以页面原点等比缩放后平移对象，文字同步缩放字号和字距，保留原有排版
// 带边框图片缩放时转为保留原图片与边框的复合对象，标识不变
// 入参: page 页面索引, id 对象标识, dx 横向位移, dy 纵向位移, scale 正缩放比例
// 返回: error 错误信息
func (e *Editor) TransformObject(page int, id string, dx, dy, scale float64) error {
	return e.TransformObjects(page, []string{id}, dx, dy, scale)
}

// ReplaceImage 替换图片资源，保留对象标识和绘制顺序，一次撤销恢复资源及布局
// 更换主图资源时清除旧替换图引用，保留蒙版及其他绘制属性
// 完整校验图片像素，失败时不修改文档或注册新资源
// 入参: page 页面索引, id 图片对象标识, data AddImage支持的图片数据, fit 为contain、cover或空，空值保留原变换和裁剪
// 返回: error 错误信息
func (e *Editor) ReplaceImage(page int, id string, data []byte, fit string) error {
	restore := e.bindPageIndex(page)
	object, err := e.Object(page, id)
	if err != nil {
		restore()
		return err
	}
	if object.Type != "ImageObject" {
		restore()
		return fmt.Errorf("object %q is not an image", id)
	}
	var decoded image.Image
	var convertedEncoded []byte
	var convertedFormat string
	var convertedBounds image.Point
	var convertedChecksum [32]byte
	if baseimage.IsJXR(data) {
		convertedChecksum = sha256.Sum256(data)
		convertedEncoded, convertedFormat, decoded, convertedBounds, err = encodeJXRForOFD(context.Background(), data, nil)
		if err != nil {
			restore()
			return err
		}
	} else if baseimage.IsJXL(data) {
		convertedChecksum = sha256.Sum256(data)
		convertedEncoded, convertedFormat, decoded, convertedBounds, err = encodeJXLForOFD(context.Background(), data, nil)
		if err != nil {
			restore()
			return err
		}
	} else {
		decoded, _, err = baseimage.DecodePixelsContext(context.Background(), data)
		if err != nil {
			restore()
			return err
		}
	}
	if object.ImageObject.ImageMask != "" {
		if err := e.validateImageMask(object.ImageObject.ImageMask, decoded.Bounds().Size()); err != nil {
			restore()
			return err
		}
	}
	restore()
	return e.Transaction(func(e *Editor) error {
		defer e.bindPageIndex(page)()
		var resource string
		if len(convertedEncoded) > 0 {
			resource, err = e.addImage(context.Background(), convertedEncoded, convertedBounds, convertedFormat, decoded, convertedChecksum, false)
		} else {
			resource, err = e.addDecodedImage(data, decoded)
		}
		if err != nil {
			return err
		}
		if !sameResourceID(object.ImageObject.ResourceID, resource) {
			object.ImageObject.Substitution = ""
		}
		object.ImageObject.ResourceID = resource
		if fit != "" {
			if err := e.fitImage(object.ImageObject, fit); err != nil {
				return err
			}
			if object.state != nil {
				object.state.crop = nil
				if *object.state == (editorCompositeState{}) {
					object.state = nil
				}
			}
		}
		return e.UpdateObject(page, id, object)
	})
}

// AlignObject 将对象对齐页面，文字采用实际字形范围，路径和图片采用对象边界
// 入参: page 页面索引, id 对象标识, alignment 为left、center、right、top、middle或bottom
// 返回: error 错误信息
func (e *Editor) AlignObject(page int, id, alignment string) error {
	return e.AlignObjects(page, []string{id}, alignment)
}

// LayoutText 使用编辑器字体后端重排文字，不修改文档和历史
// 入参: obj 文字对象, value 原文, options 段落排版选项
// 返回: error 字体或排版错误
func (e *Editor) LayoutText(obj *TextObject, value string, options TextLayout) error {
	if obj == nil {
		return LayoutText(obj, value, options, nil)
	}
	metrics, err := e.editorFont(obj.Font)
	if err != nil {
		return err
	}
	synBold := false
	if options.SyntheticBoldAdvance && obj.Weight >= 600 {
		synBold, _ = e.richSynthetic(TextFormat{Font: obj.Font, Bold: true})
	}
	return layoutText(obj, value, options, metrics, synBold)
}

// addDecodedImage 注册图片并复用与编码数据一致的像素
// 入参: data 图片数据, decoded 已解码像素，为nil时按需解码
// 返回: string 资源标识, error 注册错误
func (e *Editor) addDecodedImage(data []byte, decoded image.Image) (string, error) {
	return e.addDecodedImageContext(context.Background(), data, decoded)
}

// addDecodedImageContext 注册图片并复用原编码摘要及像素，重复资源不再解析
// 入参: ctx 取消Context, data 图片数据, decoded 已解码像素，为nil时按需解码
// 返回: string 资源标识, error 注册或取消错误
func (e *Editor) addDecodedImageContext(ctx context.Context, data []byte, decoded image.Image) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	checksum := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if id := e.resourceID[editorResourceKey{checksum: checksum, index: -1}]; id != "" {
		return id, nil
	}
	if baseimage.IsJXR(data) {
		converted, convertedFormat, img, bounds, err := encodeJXRForOFD(ctx, data, decoded)
		if err != nil {
			return "", err
		}
		return e.addImage(ctx, converted, bounds, convertedFormat, img, checksum, false)
	}
	if baseimage.IsJXL(data) {
		converted, convertedFormat, img, bounds, err := encodeJXLForOFD(ctx, data, decoded)
		if err != nil {
			return "", err
		}
		return e.addImage(ctx, converted, bounds, convertedFormat, img, checksum, false)
	}
	config, format, err := baseimage.DecodeConfigDataContext(ctx, data)
	if err != nil {
		return "", err
	}
	return e.addImage(ctx, data, image.Pt(config.Width, config.Height), format, decoded, checksum, false)
}

// addImage 注册图片资源，复用调用方已完成解码的像素数据，prepared为true时跳过已完成的容器校验与二值化扫描
// 入参: ctx 取消Context, data 图片编码数据, size 像素尺寸, format 图片格式, decoded 已解码图像，可为nil, checksum 原编码摘要, prepared 是否已完成预处理
// 返回: string 资源标识, error 格式或资源错误
func (e *Editor) addImage(ctx context.Context, data []byte, size image.Point, format string, decoded image.Image, checksum [32]byte, prepared bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if (format != "png" && format != "jpeg" && format != "bmp" && format != "tiff" && format != "jbig2" && format != "jxl" && format != "jxr") || size.X <= 0 || size.Y <= 0 {
		return "", fmt.Errorf("only PNG, JPEG, BMP, single-page TIFF, JBIG2, JPEG XL and JPEG XR images are supported")
	}
	key := editorResourceKey{checksum: checksum, index: -1}
	if id, ok := e.resourceID[key]; ok {
		return id, nil
	}
	if !prepared && (format == "png" || format == "jpeg" || format == "jbig2") {
		if err := validateImageStructure(ctx, data, format); err != nil {
			return "", err
		}
	}
	if err := e.prepareSourceIDsContext(ctx); err != nil {
		return "", err
	}
	if format == "jxr" {
		converted, convertedFormat, img, bounds, err := encodeJXRForOFD(ctx, data, decoded)
		if err != nil {
			return "", err
		}
		data, format, decoded, size = converted, convertedFormat, img, bounds
	} else if format == "jxl" {
		converted, convertedFormat, img, bounds, err := encodeJXLForOFD(ctx, data, decoded)
		if err != nil {
			return "", err
		}
		data, format, decoded, size = converted, convertedFormat, img, bounds
	} else if !prepared && format == "png" && uint64(size.X)*uint64(size.Y) <= 64<<20 {
		compact, err := editorBinaryImage(ctx, data, decoded)
		if err != nil {
			return "", err
		}
		if compact != nil {
			data, format = compact, "jbig2"
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id, err := e.nextID()
	if err != nil {
		return "", err
	}
	extension := format
	if extension == "jpeg" {
		extension = "jpg"
	} else if extension == "jbig2" {
		extension = "jb2"
	}
	name := e.packageName("Res/Images/Image_" + id + "." + extension)
	e.resources = append(e.resources, editorResource{
		name:  name,
		data:  bytes.Clone(data),
		image: &MultiMedia{ID: id, Type: "Image", Format: strings.ToUpper(format), MediaFile: "/" + name},
	})
	e.images[id] = size
	e.resourceID[key] = id
	return id, nil
}

// markOptimizedImage 记录本会话已按指定策略优化的图像摘要，避免连续写出时重复有损压缩
// 入参: id 图像资源标识, options 压缩配置
func (e *Editor) markOptimizedImage(id string, options CompressionOptions) {
	if options.Mode != CompressionLossy {
		return
	}
	for i := len(e.resources) - 1; i >= 0; i-- {
		if e.resources[i].image != nil && e.resources[i].image.ID == id {
			if e.optimizedImages == nil {
				e.optimizedImages = make(map[[32]byte]CompressionOptions)
			}
			e.optimizedImages[sha256.Sum256(e.resources[i].data)] = options
			return
		}
	}
}

// imageAlreadyOptimized 判断图像是否已按等价压缩策略优化，防止重复有损量化
// 入参: hash 图像内容摘要, options 当前输出策略
// 返回: bool 是否跳过重复优化
func (e *Editor) imageAlreadyOptimized(hash [32]byte, options CompressionOptions) bool {
	if options.Mode != CompressionLossy || len(e.optimizedImages) == 0 {
		return false
	}
	recorded, ok := e.optimizedImages[hash]
	return ok && recorded.ImageQuality() == options.ImageQuality() && recorded.ImageDPI() == options.ImageDPI()
}

// ensureMemoryID 为编辑器派生的内存只读快照分配稳定递增标识
// 返回: uint64 内存快照标识
func (e *Editor) ensureMemoryID() uint64 {
	if e == nil {
		return 0
	}
	if e.memoryID == 0 {
		e.memoryID = nextReaderArchiveID.Add(1)
	}
	return e.memoryID
}

// newRenderer 使用编辑器字体来源和完整后端配置创建资源度量器
// 入参: reader 当前文档快照
// 返回: *Renderer 度量器
func (e *Editor) newRenderer(reader *Reader) *Renderer {
	if e.fontSourcesCache == nil {
		e.fontSourcesCache = newFontSourceCache(e.runtime)
	}
	renderer := NewRenderer(reader, WithFontDirs(e.fontDirs...), WithFontFS(e.fontFS...), WithRenderBackends(e.backends), WithRenderCompatibility(e.compatibility))
	renderer.fontSourcesCache = e.fontSourcesCache.child()
	if e.sharedFontMetrics != nil {
		renderer.fontMetrics = e.sharedFontMetrics
	}
	if e.sharedGlyphOutlines != nil {
		renderer.glyphOutlines = e.sharedGlyphOutlines
	}
	if e.sharedFontPreparations != nil {
		renderer.fontPreparations = e.sharedFontPreparations
	}
	return renderer
}

// attachPendingImport 挂接懒加载导入会话并原子标记待物化状态
// 入参: pending 待挂接的懒加载导入会话
func (e *Editor) attachPendingImport(pending *editorPendingImport) {
	if e == nil {
		return
	}
	if e.hasPendingSource == nil {
		e.hasPendingSource = new(atomic.Bool)
	}
	e.pendingImport = pending
	e.hasPendingSource.Store(pending != nil)
}

// isPendingPageReady 判断指定页面标识是否已完成懒加载物化或非导入页
// 入参: pageID 页面标识
// 返回: bool 是否已就绪
func (e *Editor) isPendingPageReady(pageID string) bool {
	if e == nil || e.pendingImport == nil {
		return true
	}
	srcIdx, ok := e.pendingImport.sourcePageByID[pageID]
	if !ok {
		return true
	}
	return e.pendingImport.session.Ready(srcIdx)
}

// ensurePendingPageContext 按需物化单个尚未转换的懒加载导入页面
// 入参: ctx 取消Context, index 当前编辑器零基页面索引
// 返回: error 转换或取消错误
func (e *Editor) ensurePendingPageContext(ctx context.Context, index int) error {
	if e == nil || e.pendingImport == nil || index < 0 || index >= len(e.pages) {
		return nil
	}
	srcIdx, ok := e.pendingImport.sourcePageByID[e.pages[index].ID]
	if !ok || e.pendingImport.session.Ready(srcIdx) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prevMat := e.materializingPending
	e.materializingPending = true
	err := e.pendingImport.lazy.materializePage(ctx, srcIdx)
	e.materializingPending = prevMat
	if err == nil {
		e.markPendingPageReady(index)
		e.invalidatePreviewPages(EditorChanges{Pages: []int{index}})
		e.objectIndices = nil
	}
	return err
}

// markPendingPageReady 为新完成懒加载物化的页面分配递增物化序号并记录初始干净页面
// 入参: index 页面索引
func (e *Editor) markPendingPageReady(index int) {
	if e == nil || e.pendingImport == nil || index < 0 || index >= len(e.pages) {
		return
	}
	page := e.pages[index]
	if page.ID == "" {
		return
	}
	if e.pendingState == nil {
		e.pendingState = &editorPendingState{
			readySeq:     make(map[string]uint64),
			initialPages: make(map[string]PageContent),
		}
	}
	if e.pendingState.readySeq[page.ID] != 0 {
		return
	}
	e.pendingState.seq++
	e.pendingState.readySeq[page.ID] = e.pendingState.seq
	e.pendingState.initialPages[page.ID] = copyEditorPage(page)
	e.pendingMatSeq = e.pendingState.seq
}

// syncPendingReadySeq 同步所有已在底层导入会话就绪的源页物化序号并失效预览缓存
func (e *Editor) syncPendingReadySeq() {
	if e == nil || e.pendingImport == nil {
		return
	}
	var dirty []int
	for i, page := range e.pages {
		srcIdx, ok := e.pendingImport.sourcePageByID[page.ID]
		if !ok || !e.pendingImport.session.Ready(srcIdx) {
			continue
		}
		if e.pendingState == nil || e.pendingState.readySeq[page.ID] == 0 {
			e.markPendingPageReady(i)
			dirty = append(dirty, i)
		}
	}
	if len(dirty) > 0 {
		e.invalidatePreviewPages(EditorChanges{Pages: dirty})
	}
}

// ensurePendingPagesContext 批量按需物化指定索引列表中尚未转换的懒加载导入页面
// 入参: ctx 取消Context, indexes 当前编辑器零基页面索引列表
// 返回: error 转换或取消错误
func (e *Editor) ensurePendingPagesContext(ctx context.Context, indexes []int) error {
	if e == nil || e.pendingImport == nil || len(indexes) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var srcIndices []int
	var dirty []int
	for _, index := range indexes {
		if index < 0 || index >= len(e.pages) {
			continue
		}
		srcIdx, ok := e.pendingImport.sourcePageByID[e.pages[index].ID]
		if !ok || e.pendingImport.session.Ready(srcIdx) {
			continue
		}
		srcIndices = append(srcIndices, srcIdx)
		dirty = append(dirty, index)
	}
	if len(srcIndices) == 0 {
		return nil
	}
	prevMat := e.materializingPending
	e.materializingPending = true
	err := e.pendingImport.lazy.materializePages(ctx, srcIndices)
	e.materializingPending = prevMat
	if err == nil {
		for _, idx := range dirty {
			e.markPendingPageReady(idx)
		}
		e.invalidatePreviewPages(EditorChanges{Pages: dirty})
		e.objectIndices = nil
	}
	return err
}

// ensurePendingNavigationContext 按需补齐懒加载导入源中延后解析的大纲、附件与文档动作
// 入参: ctx 取消Context
// 返回: error 解析或取消错误
func (e *Editor) ensurePendingNavigationContext(ctx context.Context) error {
	if e == nil || e.pendingImport == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prevMat := e.materializingPending
	e.materializingPending = true
	err := e.pendingImport.lazy.ensurePendingNavigation(ctx)
	e.materializingPending = prevMat
	return err
}

// page 按索引获取内部页面
// 入参: index 页面索引
// 返回: *PageContent 页面内容, error 错误信息
func (e *Editor) page(index int) (*PageContent, error) {
	return e.pageContext(context.Background(), index)
}

// pageContext 按索引加载内部页面并响应取消
// 入参: ctx 取消Context, index 页面索引
// 返回: *PageContent 页面内容, error 读取或取消错误
func (e *Editor) pageContext(ctx context.Context, index int) (*PageContent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if index < 0 || index >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", index)
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.ensurePendingPageContext(ctx, index); err != nil {
			return nil, err
		}
	}
	if e.source != nil {
		if err := e.loadSourcePageContext(ctx, index); err != nil {
			return nil, err
		}
	}
	e.cowPreparePage(index)
	return &e.pages[index], nil
}

// validatePageIndexes 校验页面索引范围和重复值
// 入参: indexes 页面索引
// 返回: error 错误信息
func (e *Editor) validatePageIndexes(indexes []int) error {
	seen := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if index < 0 || index >= len(e.pages) {
			return fmt.Errorf("page index %d out of range", index)
		}
		if seen[index] {
			return fmt.Errorf("duplicate page index %d", index)
		}
		seen[index] = true
	}
	return nil
}

// reorderPages 按原页面索引序列调整页面顺序
// 入参: order 页面索引序列
func (e *Editor) reorderPages(order []int) {
	lo, hi := len(e.pages), -1
	for index, previous := range order {
		if index != previous {
			lo = min(lo, index)
			hi = max(hi, index)
		}
	}
	if hi < lo {
		return
	}
	e.cowFreezeRange(lo, hi)
	pages := slices.Clone(e.pages[lo : hi+1])
	for index := lo; index <= hi; index++ {
		e.pages[index] = pages[order[index]-lo]
	}
}

// currentMaxID 返回当前文档已分配的最大单元标识，兼容共享原子分配器
// 返回: uint64 最大单元标识
func (e *Editor) currentMaxID() uint64 {
	if e.sharedIDAlloc != nil {
		return max(e.maxID, e.sharedIDAlloc.Load())
	}
	return e.maxID
}

// observeUnitID 同步记录外部预分配单元标识的高水位，防止后续分配撞号
// 入参: id 外部预分配标识文本
func (e *Editor) observeUnitID(id string) {
	num, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return
	}
	if num > e.maxID {
		e.maxID = num
	}
	if e.sharedIDAlloc != nil {
		for {
			cur := e.sharedIDAlloc.Load()
			if cur >= num || e.sharedIDAlloc.CompareAndSwap(cur, num) {
				break
			}
		}
	}
}

// allocIDRange 原子连续预留n个单元标识并返回起始基址，达到ST_ID上限时返回错误防止溢出
// 入参: n 需分配的标识数量
// 返回: uint64 分配前基址，有效区间为base+1至base+n, error 标识耗尽错误
func (e *Editor) allocIDRange(n uint64) (uint64, error) {
	if n == 0 {
		return e.currentMaxID(), nil
	}
	if e.sharedIDAlloc != nil {
		for {
			cur := e.sharedIDAlloc.Load()
			if n > maxUnitID || cur > maxUnitID-n {
				return 0, fmt.Errorf("MaxUnitID exceeds uint32 range")
			}
			next := cur + n
			if e.sharedIDAlloc.CompareAndSwap(cur, next) {
				if next > e.maxID {
					e.maxID = next
				}
				return cur, nil
			}
		}
	}
	if n > maxUnitID || e.maxID > maxUnitID-n {
		return 0, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	base := e.maxID
	e.maxID += n
	return base, nil
}

// nextID 分配文档内唯一标识，达到ST_ID上限时返回错误防止溢出
// 返回: string 对象标识, error 标识耗尽错误
func (e *Editor) nextID() (string, error) {
	base, err := e.allocIDRange(1)
	if err != nil {
		return "", err
	}
	id := formatUnitID(base + 1)
	if e.tempIDPrefix != "" {
		return e.tempIDPrefix + id, nil
	}
	return id, nil
}

// findObject 查找页面各图层中的对象
// 入参: page 页面索引, id 对象标识
// 返回: *Layer 所属图层, int 对象索引, error 错误信息
func (e *Editor) findObject(page int, id string) (*Layer, int, error) {
	return e.findObjectContext(context.Background(), page, id)
}

// findObjectContext 按取消上下文查找页面各图层中的对象，原始页按需物化XML来源与继承样式
// 入参: ctx 取消Context, page 页面索引, id 对象标识
// 返回: *Layer 所属图层, int 对象索引, error 查找或取消错误
func (e *Editor) findObjectContext(ctx context.Context, page int, id string) (*Layer, int, error) {
	content, err := e.pageContext(ctx, page)
	if err != nil {
		return nil, 0, err
	}
	if e.originalPage(page) {
		if err := e.ensureSourcePageXMLContext(ctx, page); err != nil {
			return nil, 0, err
		}
		content = &e.pages[page]
	}
	if position, ok := e.objectPositions(content)[id]; ok {
		return &content.Content.Layer[position.layer], position.index, nil
	}
	return nil, 0, fmt.Errorf("object %q not found on page %d", id, page)
}

// prepareObject 校验基本对象并生成独立副本
// 入参: id 对象标识, object 对象内容
// 返回: GraphicObject 对象内容, error 错误信息
func (e *Editor) prepareObject(id string, object GraphicObject) (GraphicObject, error) {
	return (&editorValidation{Editor: e}).prepareObjectCopy(id, object)
}

// validateObjectClips 校验对象的路径与文字裁剪，拒绝嵌套裁剪和无效资源
// 入参: clips 裁剪集合，nil表示无裁剪
// 返回: error 错误信息
func (e *Editor) validateObjectClips(clips *Clips) error {
	return (&editorValidation{Editor: e}).validateObjectClips(clips)
}

// resetFontByID 清空字体索引映射及其全部同步哨兵字段，防止快照隔离时共享底层映射
func (e *Editor) resetFontByID() {
	e.fontByID = nil
	e.fontByIDBase = nil
	e.fontByIDLen = 0
	e.fontByIDFirstID = ""
	e.fontByIDLastID = ""
}

// resetCompositeByID 清空复合资源索引映射及其同步哨兵字段
func (e *Editor) resetCompositeByID() {
	e.compositeByID = nil
	e.compositeByIDBase = nil
	e.compositeByIDLen = 0
	e.compositeByIDFirstID = ""
	e.compositeByIDLastID = ""
}

// lookupCompositeResourceEntry 按资源标识O(1)查询已注册复合矢量资源条目，底层切片变更时自动增量或全量同步
// 入参: id 复合资源标识
// 返回: *editorResource 复合资源指针, bool 是否命中
func (e *Editor) lookupCompositeResourceEntry(id string) (*editorResource, bool) {
	n := len(e.resources)
	if n == 0 {
		if len(e.compositeByID) != 0 {
			clear(e.compositeByID)
		}
		e.compositeByIDBase = nil
		e.compositeByIDLen = 0
		e.compositeByIDFirstID = ""
		e.compositeByIDLastID = ""
		return nil, false
	}
	base := &e.resources[0]
	firstID := e.resources[0].id()
	lastID := e.resources[n-1].id()
	if e.compositeByID == nil || e.compositeByIDBase != base || e.compositeByIDFirstID != firstID || e.compositeByIDLen > n {
		idxMap := make(map[string]int, n)
		for i := range e.resources {
			if cid := e.resources[i].composite; cid != "" {
				key := editorResourceID(cid)
				if key == "" {
					key = cid
				}
				if _, exists := idxMap[key]; !exists {
					idxMap[key] = i
				}
			}
		}
		e.compositeByID = idxMap
		e.compositeByIDBase = base
		e.compositeByIDLen = n
		e.compositeByIDFirstID = firstID
		e.compositeByIDLastID = lastID
	} else if e.compositeByIDLen < n || e.compositeByIDLastID != lastID {
		start := e.compositeByIDLen
		if start > 0 && e.resources[start-1].id() != e.compositeByIDLastID {
			clear(e.compositeByID)
			start = 0
		}
		for i := start; i < n; i++ {
			if cid := e.resources[i].composite; cid != "" {
				key := editorResourceID(cid)
				if key == "" {
					key = cid
				}
				if _, exists := e.compositeByID[key]; !exists {
					e.compositeByID[key] = i
				}
			}
		}
		e.compositeByIDLen = n
		e.compositeByIDLastID = lastID
	}
	key := editorResourceID(id)
	if key == "" {
		key = id
	}
	if idx, ok := e.compositeByID[key]; ok && idx >= 0 && idx < n && sameResourceID(e.resources[idx].composite, id) {
		return &e.resources[idx], true
	}
	return nil, false
}

// clearPrecollectedFontUsage 清空并失效字体用字预收集状态
func (e *Editor) clearPrecollectedFontUsage() {
	e.precollectedFontUsage = nil
	e.precollectedFontMapped = nil
	e.precollectedFontRevision = 0
	e.precollectedFontValid = false
}

// recordFontResource 在新增字体追加至e.resources后同步维护O(1)字体索引
// 入参: font 新注册的字体声明
func (e *Editor) recordFontResource(font *Font) {
	if font == nil || len(e.resources) == 0 {
		return
	}
	n := len(e.resources)
	base := &e.resources[0]
	firstID := e.resources[0].id()
	lastID := e.resources[n-1].id()
	if e.fontByID != nil && e.fontByIDBase == base && e.fontByIDLen == n-1 && (n == 1 || (e.fontByIDFirstID == firstID && e.resources[n-2].id() == e.fontByIDLastID)) {
		if _, exists := e.fontByID[font.ID]; !exists {
			e.fontByID[font.ID] = font
		}
		e.fontByIDLen = n
		e.fontByIDFirstID = firstID
		e.fontByIDLastID = lastID
		return
	}
	e.fontByIDBase = nil
	e.fontByIDLen = 0
	e.fontByIDFirstID = ""
	e.fontByIDLastID = ""
}

// lookupFontResource 按资源标识O(1)查询当前编辑器已注册的字体定义，底层切片变更时自动增量或全量同步
// 入参: id 字体资源标识
// 返回: *Font 字体定义，不存在时返回nil
func (e *Editor) lookupFontResource(id string) *Font {
	n := len(e.resources)
	if n == 0 {
		if len(e.fontByID) != 0 {
			clear(e.fontByID)
		}
		e.fontByIDBase = nil
		e.fontByIDLen = 0
		e.fontByIDFirstID = ""
		e.fontByIDLastID = ""
		return nil
	}
	base := &e.resources[0]
	firstID := e.resources[0].id()
	lastID := e.resources[n-1].id()
	if e.fontByID != nil && e.fontByIDBase == base && e.fontByIDLen == n && e.fontByIDFirstID == firstID && e.fontByIDLastID == lastID {
		return e.fontByID[id]
	}
	if e.fontByID != nil && e.fontByIDBase == base && e.fontByIDLen < n && e.fontByIDFirstID == firstID && (e.fontByIDLen == 0 || e.resources[e.fontByIDLen-1].id() == e.fontByIDLastID) {
		for i := e.fontByIDLen; i < n; i++ {
			if f := e.resources[i].font; f != nil {
				if _, exists := e.fontByID[f.ID]; !exists {
					e.fontByID[f.ID] = f
				}
			}
		}
		e.fontByIDLen = n
		e.fontByIDLastID = lastID
		return e.fontByID[id]
	}
	if e.fontByID == nil {
		e.fontByID = make(map[string]*Font, 16)
	} else {
		clear(e.fontByID)
	}
	for i := range e.resources {
		if f := e.resources[i].font; f != nil {
			if _, exists := e.fontByID[f.ID]; !exists {
				e.fontByID[f.ID] = f
			}
		}
	}
	e.fontByIDBase = base
	e.fontByIDLen = n
	e.fontByIDFirstID = firstID
	e.fontByIDLastID = lastID
	return e.fontByID[id]
}

// enablePrecollectedFontUsage 在空白新建文档导入开始前启用受信任字体用字预收集，写出时跳过全页二次扫描
func (e *Editor) enablePrecollectedFontUsage() {
	if e == nil || e.source != nil || len(e.origins) != 0 {
		return
	}
	e.precollectedFontValid = true
	e.precollectedFontRevision = e.revision
}

// mergePrecollectedFontUsage 将单页收集的字体字符与显式字形并入文档级预收集表
// 入参: pageUsage 单页按真实字体标识分组的用字记录
func (e *Editor) mergePrecollectedFontUsage(pageUsage map[string]*editorPageFontUsage) {
	if len(pageUsage) == 0 {
		return
	}
	if e.precollectedFontUsage == nil {
		e.precollectedFontUsage = make(map[string]*editorFontUsage, len(pageUsage))
	}
	for fontID, rec := range pageUsage {
		if rec == nil {
			continue
		}
		dst := e.precollectedFontUsage[fontID]
		if dst == nil {
			dst = newEditorFontUsage()
			e.precollectedFontUsage[fontID] = dst
		}
		for wordIdx := range 2 {
			mask := rec.ascii[wordIdx]
			base := rune(wordIdx * 64)
			for mask != 0 {
				tz := bits.TrailingZeros64(mask)
				dst.chars[base+rune(tz)] = true
				mask &= mask - 1
			}
		}
		for r := range rec.chars {
			dst.chars[r] = true
		}
		for gid := range rec.glyphs {
			dst.glyphs[gid] = true
		}
		if rec.mapped {
			if e.precollectedFontMapped == nil {
				e.precollectedFontMapped = make(map[string]bool)
			}
			e.precollectedFontMapped[fontID] = true
		}
	}
}

// collectPrecollectedObjects 增量收集拥有所有权的页面图元树中的字体字符与显式字形到预收集表，遇外部资源或复合引用返回false以回退全包扫描
// 入参: ctx 取消上下文, objects 待收集图元列表
// 返回: bool 是否完整覆盖无外部嵌套引用, error 取消错误
func (e *Editor) collectPrecollectedObjects(ctx context.Context, objects []GraphicObject) (bool, error) {
	if len(objects) == 0 {
		return true, nil
	}
	collectText := func(obj *TextObject) (bool, error) {
		if obj == nil {
			return true, nil
		}
		if obj.DrawParam != "" {
			return false, nil
		}
		fontID := editorResourceID(obj.Font)
		if fontID == "" {
			fontID = obj.Font
		}
		if fontID != "" {
			if e.precollectedFontUsage == nil {
				e.precollectedFontUsage = make(map[string]*editorFontUsage, 8)
			}
			usage := e.precollectedFontUsage[fontID]
			if usage == nil {
				usage = newEditorFontUsage()
				e.precollectedFontUsage[fontID] = usage
			}
			for i := range obj.TextCode {
				code := &obj.TextCode[i]
				if code.Index != "" {
					if e.precollectedFontMapped == nil {
						e.precollectedFontMapped = make(map[string]bool)
					}
					e.precollectedFontMapped[fontID] = true
					usage.hasIndex = true
					if err := usage.index(ctx, code.Index); err != nil {
						return false, err
					}
				}
				if err := usage.text(ctx, "TextCode", code.Value); err != nil {
					return false, err
				}
			}
			for i := range obj.CGTransform {
				if e.precollectedFontMapped == nil {
					e.precollectedFontMapped = make(map[string]bool)
				}
				e.precollectedFontMapped[fontID] = true
				if err := usage.text(ctx, "Glyphs", obj.CGTransform[i].Glyphs); err != nil {
					return false, err
				}
			}
		}
		return true, nil
	}
	var collectObject func(GraphicObject) (bool, error)
	var collectClips func(*Clips) (bool, error)
	var collectColor func(*FillColor) (bool, error)
	collectClips = func(clips *Clips) (bool, error) {
		if clips == nil {
			return true, nil
		}
		for i := range clips.Clip {
			for j := range clips.Clip[i].Area {
				area := &clips.Clip[i].Area[j]
				if area.DrawParam != "" {
					return false, nil
				}
				for k := range area.Path {
					p := &area.Path[k]
					if p.DrawParam != "" {
						return false, nil
					}
					ok, err := collectClips(p.Clips)
					if err != nil || !ok {
						return ok, err
					}
					ok, err = collectColor(p.FillColor)
					if err != nil || !ok {
						return ok, err
					}
					ok, err = collectColor((*FillColor)(p.StrokeColor))
					if err != nil || !ok {
						return ok, err
					}
				}
				for k := range area.Text {
					t := &area.Text[k]
					ok, err := collectText(t)
					if err != nil || !ok {
						return ok, err
					}
					ok, err = collectClips(t.Clips)
					if err != nil || !ok {
						return ok, err
					}
					ok, err = collectColor(t.FillColor)
					if err != nil || !ok {
						return ok, err
					}
					ok, err = collectColor((*FillColor)(t.StrokeColor))
					if err != nil || !ok {
						return ok, err
					}
				}
			}
		}
		return true, nil
	}
	collectColor = func(fill *FillColor) (bool, error) {
		if fill == nil || fill.Pattern == nil {
			return true, nil
		}
		for obj := range fill.Pattern.CellContent.objects() {
			ok, err := collectObject(obj)
			if err != nil || !ok {
				return ok, err
			}
		}
		return true, nil
	}
	collectObject = func(object GraphicObject) (bool, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		switch object.Type {
		case "TextObject", "Text":
			if object.TextObject == nil {
				return true, nil
			}
			ok, err := collectText(object.TextObject)
			if err != nil || !ok {
				return ok, err
			}
			ok, err = collectClips(object.TextObject.Clips)
			if err != nil || !ok {
				return ok, err
			}
			ok, err = collectColor(object.TextObject.FillColor)
			if err != nil || !ok {
				return ok, err
			}
			return collectColor((*FillColor)(object.TextObject.StrokeColor))
		case "PathObject", "Path":
			if object.PathObject == nil {
				return true, nil
			}
			if object.PathObject.DrawParam != "" {
				return false, nil
			}
			ok, err := collectClips(object.PathObject.Clips)
			if err != nil || !ok {
				return ok, err
			}
			ok, err = collectColor(object.PathObject.FillColor)
			if err != nil || !ok {
				return ok, err
			}
			return collectColor((*FillColor)(object.PathObject.StrokeColor))
		case "ImageObject":
			if object.ImageObject == nil {
				return true, nil
			}
			if object.ImageObject.DrawParam != "" {
				return false, nil
			}
			ok, err := collectClips(object.ImageObject.Clips)
			if err != nil || !ok {
				return ok, err
			}
			if object.ImageObject.Border != nil {
				return collectColor((*FillColor)(object.ImageObject.Border.BorderColor))
			}
			return true, nil
		case "CompositeObject", "CompositeGraphicUnit":
			return false, nil
		default:
			return false, nil
		}
	}
	for i := range objects {
		ok, err := collectObject(objects[i])
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

// prepareText 校验并补全标准文字定位，避免依赖阅读器的缺省字距补偿
// 入参: obj 文字对象
// 返回: error 错误信息
func (e *Editor) prepareText(obj *TextObject) error {
	if err := validateEditorStroke(obj.pathStyle()); err != nil {
		return err
	}
	if id := editorResourceID(obj.Font); id != "" {
		obj.Font = id
	}
	var sfnt FontMetrics
	external := false
	if fontRes := e.lookupFontResource(obj.Font); fontRes != nil {
		if fontRes.FontFile == "" {
			external = true
		} else {
			sfnt = e.fontMetrics[obj.Font]
		}
	}
	if !external && sfnt == nil {
		var err error
		sfnt, err = e.editorFont(obj.Font)
		if err != nil {
			return err
		}
	}
	if !finite(obj.Size) || obj.Size <= 0 {
		return fmt.Errorf("text requires a positive finite size")
	}
	if len(obj.TextCode) == 0 {
		return fmt.Errorf("text codes are empty")
	}
	glyphCount := 1 << 16
	if !external {
		glyphCount = int(sfnt.NumGlyphs())
	}
	if err := validateTextGlyphs(*obj, glyphCount); err != nil {
		return err
	}
	if !finite(obj.HScale) || obj.HScale < 0 {
		return fmt.Errorf("invalid text dimensions")
	}
	if obj.Weight < 0 || obj.Weight > 1000 || obj.Weight%100 != 0 {
		return fmt.Errorf("invalid text weight")
	}
	for _, direction := range []int{obj.ReadDirection, obj.CharDirection} {
		if direction != 0 && direction != 90 && direction != 180 && direction != 270 {
			return fmt.Errorf("invalid text direction %d", direction)
		}
	}
	obj.TextCode = append([]TextCode(nil), obj.TextCode...)
	var transforms []CGTransform
	if len(obj.CGTransform) != 0 {
		if cgTransformsSorted(obj.CGTransform) {
			transforms = obj.CGTransform
		} else {
			transforms = slices.Clone(obj.CGTransform)
			slices.SortStableFunc(transforms, func(a, b CGTransform) int { return cmp.Compare(a.CodePosition, b.CodePosition) })
		}
	}
	var missing []rune
	position, transform := 0, 0
	x, y := "", ""
	for i := range obj.TextCode {
		code := &obj.TextCode[i]
		if code.Index != "" || !utf8.ValidString(code.Value) {
			return fmt.Errorf("text requires Unicode character data")
		}
		if code.X != "" {
			x = code.X
		}
		if code.Y != "" {
			y = code.Y
		}
		if err := validateCreationSingleNumber(x); err != nil {
			return fmt.Errorf("invalid text origin: %w", err)
		}
		if err := validateCreationSingleNumber(y); err != nil {
			return fmt.Errorf("invalid text origin: %w", err)
		}
		code.X, code.Y = x, y
		plain := isPlainEscapedOFDText(code.Value)
		runeCount := 0
		if plain {
			for _, char := range code.Value {
				for transform < len(transforms) && position >= transforms[transform].CodePosition+transforms[transform].CodeCount {
					transform++
				}
				mapped := transform < len(transforms) && position >= transforms[transform].CodePosition
				if !external && !mapped && sfnt.GlyphIndex(char) == 0 {
					missing = append(missing, char)
				}
				position++
				runeCount++
			}
		} else {
			runes := textCodeRunes(code.Value)
			runeCount = len(runes)
			for _, char := range runes {
				for transform < len(transforms) && position >= transforms[transform].CodePosition+transforms[transform].CodeCount {
					transform++
				}
				mapped := transform < len(transforms) && position >= transforms[transform].CodePosition
				if !external && !mapped && sfnt.GlyphIndex(char) == 0 {
					missing = append(missing, char)
				}
				position++
			}
			code.Value = escapeOFDText(string(runes))
		}
		if code.DeltaX != "" {
			if err := creationDeltas(code.DeltaX); err != nil {
				return fmt.Errorf("invalid text delta: %w", err)
			}
		}
		if code.DeltaY != "" {
			if err := creationDeltas(code.DeltaY); err != nil {
				return fmt.Errorf("invalid text delta: %w", err)
			}
		}
		if runeCount > 1 && code.DeltaX == "" && code.DeltaY == "" {
			code.DeltaX = strings.TrimSpace(strings.Repeat("0 ", runeCount-1))
		}
	}
	if position == 0 {
		return fmt.Errorf("text codes are empty")
	}
	return missingGlyphError(obj.Font, missing)
}

// pathValidationCache 获取不依赖可变资源的路径语法缓存，按字节预算淘汰
// 返回: *renderCache[string, bool] 校验缓存
func (e *Editor) pathValidationCache() *renderCache[string, bool] {
	if e.validatedPaths == nil {
		e.validatedPaths = newRenderCache[string, bool](e.runtime, 8<<20)
	}
	return e.validatedPaths
}

// definition 获取独立定义资源的标识
// 返回: string 复合资源或绘制参数标识
func (r editorResource) definition() string {
	if r.draw != nil {
		return r.draw.ID
	}
	return r.composite
}

// id 获取编辑器注册资源的标识
// 返回: string 资源标识
func (r editorResource) id() string {
	switch {
	case r.font != nil:
		return r.font.ID
	case r.image != nil:
		return r.image.ID
	case r.space != nil:
		return r.space.ID
	default:
		return r.definition()
	}
}

// close 释放懒加载导入源持有的底层会话资源
// 返回: error 关闭错误
func (p *editorPendingImport) close() error {
	if p == nil || p.session == nil {
		return nil
	}
	session := p.session
	p.session = nil
	p.lazy = nil
	return session.Close()
}

// prepareObjectCopy 校验对象并隔离输入数据，同次校验共用几何缓存
// 入参: id 对象标识, object 对象内容
// 返回: GraphicObject 独立副本, error 错误信息
func (v *editorValidation) prepareObjectCopy(id string, object GraphicObject) (GraphicObject, error) {
	object, err := v.prepareObject(id, object)
	if err != nil {
		return GraphicObject{}, err
	}
	return cloneEditorObject(object)
}

// prepareObject 校验对象及嵌套颜色，不重复复制底纹单元
// 入参: id 对象标识, object 对象内容
// 返回: GraphicObject 对象内容, error 错误信息
func (v *editorValidation) prepareObject(id string, object GraphicObject) (GraphicObject, error) {
	e := v.Editor
	object = copyEditorGraphicObject(object)
	var boundary, ctm, drawParam, join string
	var alpha *int
	var clips *Clips
	var actions []Action
	var fill, stroke *FillColor
	switch object.Type {
	case "TextObject":
		if object.TextObject == nil {
			object.TextObject = new(TextObject)
		}
		obj := object.TextObject
		codes := obj.TextCode
		if err := e.prepareText(obj); err != nil {
			return GraphicObject{}, err
		}
		if origin := e.objectOrigin(id); origin != nil && origin.object.TextObject != nil && slices.Equal(codes, origin.object.TextObject.TextCode) {
			obj.TextCode = codes
		}
		obj.ID = id
		boundary, ctm, drawParam = obj.Boundary, obj.CTM, obj.DrawParam
		join = obj.Join
		alpha, clips, actions = obj.Alpha, obj.Clips, obj.Actions
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
	case "PathObject":
		if object.PathObject == nil {
			object.PathObject = new(PathObject)
		}
		obj := object.PathObject
		if err := v.creationPath(obj.AbbreviatedData); err != nil {
			return GraphicObject{}, err
		}
		if obj.Rule != "" && obj.Rule != "NonZero" && obj.Rule != "Even-Odd" {
			return GraphicObject{}, fmt.Errorf("invalid fill rule %q", obj.Rule)
		}
		if err := validateEditorStroke(*obj); err != nil {
			return GraphicObject{}, err
		}
		obj.ID = id
		boundary, ctm, drawParam = obj.Boundary, obj.CTM, obj.DrawParam
		join = obj.Join
		alpha, clips, actions = obj.Alpha, obj.Clips, obj.Actions
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
	case "ImageObject":
		if object.ImageObject == nil {
			object.ImageObject = new(ImageObject)
		}
		obj := object.ImageObject
		if err := validateEditorStroke(PathObject{LineWidth: obj.LineWidth, Cap: obj.Cap, Join: obj.Join, MiterLimit: obj.MiterLimit, DashOffset: obj.DashOffset, DashPattern: obj.DashPattern}); err != nil {
			return GraphicObject{}, err
		}
		size, err := e.editorImage(obj.ResourceID)
		if err != nil {
			return GraphicObject{}, err
		}
		if obj.Substitution != "" {
			if _, err := e.editorImage(obj.Substitution); err != nil {
				return GraphicObject{}, err
			}
		}
		if obj.ImageMask != "" {
			if err := e.validateImageMask(obj.ImageMask, size); err != nil {
				return GraphicObject{}, err
			}
		}
		if obj.Border != nil {
			if err := v.validateImageBorder(obj.Border); err != nil {
				return GraphicObject{}, err
			}
		}
		obj.ID = id
		boundary, ctm, drawParam = obj.Boundary, obj.CTM, obj.DrawParam
		join = obj.Join
		alpha, clips, actions = obj.Alpha, obj.Clips, obj.Actions
	case "CompositeObject":
		if object.CompositeObject == nil {
			object.CompositeObject = new(CompositeObject)
		}
		obj := object.CompositeObject
		if obj.ResourceID == "" {
			return GraphicObject{}, fmt.Errorf("composite requires a vector resource")
		}
		if err := v.validateVector(obj.ResourceID); err != nil {
			return GraphicObject{}, err
		}
		obj.ID = id
		boundary, ctm, drawParam = obj.Boundary, obj.CTM, obj.DrawParam
		alpha, clips, actions = obj.Alpha, obj.Clips, obj.Actions
	default:
		return GraphicObject{}, fmt.Errorf("unsupported object type %q", object.Type)
	}
	box, err := creationBox(boundary)
	if err != nil {
		return GraphicObject{}, err
	}
	if ctm != "" {
		if err := validateCreationNumberCount(ctm, 6); err != nil {
			return GraphicObject{}, fmt.Errorf("invalid CTM: %w", err)
		}
	} else if object.Type == "ImageObject" {
		object.ImageObject.CTM = fmt.Sprintf("%s 0 0 %s 0 0", ofdNumber(box.W), ofdNumber(box.H))
	}
	if drawParam != "" {
		defaults, err := e.editorDrawParam(drawParam, make(map[string]bool))
		if err != nil {
			return GraphicObject{}, err
		}
		if fill == nil {
			fill = defaults.FillColor
		}
		if stroke == nil {
			stroke = (*FillColor)(defaults.StrokeColor)
		}
	}
	if err := validateActionEvents(actions, "CLICK"); err != nil {
		return GraphicObject{}, err
	}
	if err := v.validateObjectClips(clips); err != nil {
		return GraphicObject{}, err
	}
	if alpha != nil && (*alpha < 0 || *alpha > 255) {
		return GraphicObject{}, fmt.Errorf("alpha must be between 0 and 255")
	}
	for _, color := range []*FillColor{fill, stroke} {
		if err := v.editorColor(color); err != nil {
			return GraphicObject{}, &EditError{Code: EditUnsupportedColor, Err: err}
		}
	}
	if join != "" && join != "Miter" && join != "Round" && join != "Bevel" {
		return GraphicObject{}, fmt.Errorf("invalid line join %q", join)
	}
	return object, nil
}

// validateObjectClips 沿当前颜色引用路径校验裁剪对象
// 入参: clips 裁剪集合
// 返回: error 错误信息
func (v *editorValidation) validateObjectClips(clips *Clips) error {
	if clips == nil {
		return nil
	}
	if len(clips.Clip) == 0 {
		return fmt.Errorf("clips must contain a clip")
	}
	for _, clip := range clips.Clip {
		if len(clip.Area) == 0 {
			return fmt.Errorf("clip must contain an area")
		}
		for _, area := range clip.Area {
			if len(area.Path)+len(area.Text) == 0 {
				return fmt.Errorf("clip area requires paths or text")
			}
			if area.DrawParam != "" {
				dp, err := v.editorDrawParam(area.DrawParam, make(map[string]bool))
				if err != nil {
					return err
				}
				if err := validateEditorStroke(PathObject{LineWidth: dp.LineWidth, Cap: dp.Cap, Join: dp.Join, MiterLimit: dp.MiterLimit, DashPattern: dp.DashPattern, DashOffset: dp.DashOffset}); err != nil {
					return err
				}
			}
			if area.CTM != "" {
				if _, err := creationNumbers(area.CTM, 6); err != nil {
					return err
				}
			}
			for _, path := range area.Path {
				if path.ID != "" || path.Clips != nil {
					return fmt.Errorf("clip paths must not have object IDs or nested clips")
				}
				copiedPath := path
				if _, err := v.prepareObject("", GraphicObject{Type: "PathObject", PathObject: &copiedPath}); err != nil {
					return err
				}
			}
			for _, text := range area.Text {
				if text.ID != "" || text.Clips != nil || text.Actions != nil {
					return fmt.Errorf("clip text must not have object IDs, actions or nested clips")
				}
				copiedText := text
				if _, err := v.prepareObject("", GraphicObject{Type: "TextObject", TextObject: &copiedText}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// validateTrustedColor 校验受信任内部导入器生成的填充或描边色，默认sRGB纯色跳过字符串重解析
// 入参: color 颜色对象
// 返回: error 颜色合法性错误
func (v *editorValidation) validateTrustedColor(color *FillColor) error {
	if color == nil {
		return nil
	}
	if color.ColorSpace == "" && color.Index == nil && color.Pattern == nil && color.AxialShd == nil && color.RadialShd == nil && color.GouraudShd == nil && color.LaGouraudShd == nil && !color.unsupported {
		if color.Value == "" {
			return fmt.Errorf("invalid RGB color")
		}
		if color.Alpha != nil && (*color.Alpha < 0 || *color.Alpha > 255) {
			return fmt.Errorf("color alpha must be between 0 and 255")
		}
		return nil
	}
	if err := v.editorColor(color); err != nil {
		return &EditError{Code: EditUnsupportedColor, Err: err}
	}
	return nil
}

// validateTrustedClips 校验受信任内部导入器生成的裁剪集合，纯路径裁剪跳过重复几何与边界重解析
// 入参: clips 裁剪集合
// 返回: error 裁剪合法性错误
func (v *editorValidation) validateTrustedClips(clips *Clips) error {
	if clips == nil {
		return nil
	}
	if len(clips.Clip) == 0 {
		return fmt.Errorf("clips must contain a clip")
	}
	for i := range clips.Clip {
		areas := clips.Clip[i].Area
		if len(areas) == 0 {
			return fmt.Errorf("clip must contain an area")
		}
		for j := range areas {
			area := &areas[j]
			if area.DrawParam != "" || area.CTM != "" || len(area.Text) != 0 {
				return v.validateObjectClips(clips)
			}
			if len(area.Path) == 0 {
				return fmt.Errorf("clip area requires paths or text")
			}
			for k := range area.Path {
				p := &area.Path[k]
				if p.ID != "" || p.Clips != nil {
					return fmt.Errorf("clip paths must not have object IDs or nested clips")
				}
				if p.Boundary == "" || p.AbbreviatedData == "" {
					return fmt.Errorf("empty clip path")
				}
				if p.Rule != "" && p.Rule != "NonZero" && p.Rule != "Even-Odd" {
					return fmt.Errorf("invalid fill rule %q", p.Rule)
				}
			}
		}
	}
	return nil
}

// validateTrustedTextObject 校验内部受信任导入器构造的文字对象，跳过坐标与转义字符串往返重解析
// 入参: obj 拥有所有权的文字对象
// 返回: error 合法性错误
func (v *editorValidation) validateTrustedTextObject(obj *TextObject) error {
	if obj == nil {
		return fmt.Errorf("nil text object")
	}
	if obj.ID != "" {
		return fmt.Errorf("owned objects must not have identifiers or original content")
	}
	if obj.Boundary == "" || len(obj.TextCode) == 0 {
		return fmt.Errorf("text codes are empty")
	}
	if !finite(obj.Size) || obj.Size <= 0 || !finite(obj.HScale) || obj.HScale < 0 {
		return fmt.Errorf("invalid text dimensions")
	}
	if obj.Weight < 0 || obj.Weight > 1000 || obj.Weight%100 != 0 {
		return fmt.Errorf("invalid text weight")
	}
	if (obj.ReadDirection != 0 && obj.ReadDirection != 90 && obj.ReadDirection != 180 && obj.ReadDirection != 270) || (obj.CharDirection != 0 && obj.CharDirection != 90 && obj.CharDirection != 180 && obj.CharDirection != 270) {
		return fmt.Errorf("invalid text direction")
	}
	if obj.Alpha != nil && (*obj.Alpha < 0 || *obj.Alpha > 255) {
		return fmt.Errorf("alpha must be between 0 and 255")
	}
	if obj.LineWidth != 0 || obj.Cap != "" || obj.Join != "" || obj.MiterLimit != 0 || obj.DashPattern != "" || obj.DashOffset != nil {
		if err := validateEditorStroke(obj.pathStyle()); err != nil {
			return err
		}
	}
	if id := editorResourceID(obj.Font); id != "" {
		obj.Font = id
	}
	e := v.Editor
	if e.fontMetrics[obj.Font] == nil && e.lookupFontResource(obj.Font) == nil {
		if _, err := e.editorFont(obj.Font); err != nil {
			return err
		}
	}
	if len(obj.Actions) != 0 {
		if err := validateActionEvents(obj.Actions, "CLICK"); err != nil {
			return err
		}
	}
	if err := v.validateTrustedClips(obj.Clips); err != nil {
		return err
	}
	if err := v.validateTrustedColor(obj.FillColor); err != nil {
		return err
	}
	return v.validateTrustedColor((*FillColor)(obj.StrokeColor))
}

// validateTrustedPathObject 校验内部受信任导入器构造的路径对象，跳过路径命令与边界往返重解析
// 入参: obj 拥有所有权的路径对象
// 返回: error 合法性错误
func (v *editorValidation) validateTrustedPathObject(obj *PathObject) error {
	if obj == nil {
		return fmt.Errorf("nil path object")
	}
	if obj.ID != "" {
		return fmt.Errorf("owned objects must not have identifiers or original content")
	}
	if obj.Boundary == "" || obj.AbbreviatedData == "" {
		return fmt.Errorf("empty path")
	}
	if obj.Rule != "" && obj.Rule != "NonZero" && obj.Rule != "Even-Odd" {
		return fmt.Errorf("invalid fill rule %q", obj.Rule)
	}
	if obj.Alpha != nil && (*obj.Alpha < 0 || *obj.Alpha > 255) {
		return fmt.Errorf("alpha must be between 0 and 255")
	}
	if obj.LineWidth != 0 || obj.Cap != "" || obj.Join != "" || obj.MiterLimit != 0 || obj.DashPattern != "" || obj.DashOffset != nil {
		if err := validateEditorStroke(*obj); err != nil {
			return err
		}
	}
	if len(obj.Actions) != 0 {
		if err := validateActionEvents(obj.Actions, "CLICK"); err != nil {
			return err
		}
	}
	if err := v.validateTrustedClips(obj.Clips); err != nil {
		return err
	}
	if err := v.validateTrustedColor(obj.FillColor); err != nil {
		return err
	}
	return v.validateTrustedColor((*FillColor)(obj.StrokeColor))
}

// validateTrustedImageObject 校验内部受信任导入器构造的图像对象，O(1)核验图像资源存在
// 入参: obj 拥有所有权的图像对象
// 返回: error 合法性错误
func (v *editorValidation) validateTrustedImageObject(obj *ImageObject) error {
	if obj == nil {
		return fmt.Errorf("nil image object")
	}
	if obj.ID != "" {
		return fmt.Errorf("owned objects must not have identifiers or original content")
	}
	if obj.Boundary == "" || obj.CTM == "" {
		return fmt.Errorf("invalid image geometry")
	}
	if obj.Alpha != nil && (*obj.Alpha < 0 || *obj.Alpha > 255) {
		return fmt.Errorf("alpha must be between 0 and 255")
	}
	e := v.Editor
	if _, ok := e.images[obj.ResourceID]; !ok {
		if _, err := e.editorImage(obj.ResourceID); err != nil {
			return err
		}
	}
	if obj.Substitution != "" {
		if _, err := e.editorImage(obj.Substitution); err != nil {
			return err
		}
	}
	if obj.ImageMask != "" {
		if err := e.validateImageMask(obj.ImageMask, e.images[obj.ResourceID]); err != nil {
			return err
		}
	}
	if obj.Border != nil {
		if err := v.validateImageBorder(obj.Border); err != nil {
			return err
		}
	}
	if len(obj.Actions) != 0 {
		if err := validateActionEvents(obj.Actions, "CLICK"); err != nil {
			return err
		}
	}
	return v.validateTrustedClips(obj.Clips)
}

// appendValidatedObjects 为内部受信任导入器零拷贝批量校验、赋ID并挂入页面图层，同步维护预收集字体用字
// 入参: ctx 取消Context, page 目标页面索引, objects 拥有所有权的图元列表, trackFontUsage 是否已完整收集本页字体用字, fontUsage 可选页级预收集字体用字
// 返回: error 校验或取消错误
func (v *editorValidation) appendValidatedObjects(ctx context.Context, page int, objects []GraphicObject, trackFontUsage bool, fontUsage map[string]*editorPageFontUsage) error {
	e := v.Editor
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := e.page(page); err != nil {
		return err
	}
	if len(objects) == 0 {
		return nil
	}
	if err := e.prepareSourceIDs(); err != nil {
		return err
	}
	defer e.bindPageIndex(page)()
	for i := range objects {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		object := &objects[i]
		if object.origin != nil {
			return fmt.Errorf("owned objects must not have identifiers or original content")
		}
		switch object.Type {
		case "TextObject":
			if err := v.validateTrustedTextObject(object.TextObject); err != nil {
				return err
			}
		case "PathObject":
			if err := v.validateTrustedPathObject(object.PathObject); err != nil {
				return err
			}
		case "ImageObject":
			if err := v.validateTrustedImageObject(object.ImageObject); err != nil {
				return err
			}
		default:
			if editorObjectID(*object) != "" {
				return fmt.Errorf("owned objects must not have identifiers or original content")
			}
			prepared, err := v.prepareObject("", *object)
			if err != nil {
				return err
			}
			*object = prepared
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prevRev := e.revision
	canKeepPrecollect := e.precollectedFontValid && e.precollectedFontRevision == prevRev && !e.materializingPending && e.source == nil && len(e.origins) == 0
	if e.historyLimit == 0 && !e.originalPage(page) {
		e.cowPreparePage(page)
		layers := e.pages[page].Content.Layer
		needLayer := len(layers) == 0 || layers[len(layers)-1].DrawParam != ""
		need := uint64(len(objects))
		if needLayer {
			need++
		}
		baseID, err := e.allocIDRange(need)
		if err != nil {
			return err
		}
		for i := range objects {
			id := formatUnitID(baseID + uint64(i) + 1)
			switch objects[i].Type {
			case "TextObject":
				objects[i].TextObject.ID = id
			case "PathObject":
				objects[i].PathObject.ID = id
			case "ImageObject":
				objects[i].ImageObject.ID = id
			case "CompositeObject":
				objects[i].CompositeObject.ID = id
			}
		}
		if needLayer {
			layerID := formatUnitID(baseID + uint64(len(objects)) + 1)
			if e.tempIDPrefix != "" {
				layerID = e.tempIDPrefix + layerID
			}
			layers = append(layers, Layer{ID: layerID, Type: "Body"})
			e.pages[page].Content.Layer = layers
		}
		target := &e.pages[page].Content.Layer[len(e.pages[page].Content.Layer)-1]
		if len(target.Objects) == 0 {
			target.Objects = objects[:len(objects):len(objects)]
		} else {
			target.Objects = append(target.Objects, objects...)
		}
		e.recordChange(page)
	} else {
		layers := copyEditorPage(e.pages[page]).Content.Layer
		target := 0
		if e.originalPage(page) {
			target = len(e.source.page(e.pages[page].ID).original.Content.Layer)
		}
		if target < len(layers) {
			target = len(layers) - 1
		}
		needLayer := target == len(layers) || layers[target].DrawParam != ""
		need := uint64(len(objects))
		if needLayer {
			need++
		}
		baseID, err := e.allocIDRange(need)
		if err != nil {
			return err
		}
		for i := range objects {
			id := formatUnitID(baseID + uint64(i) + 1)
			switch objects[i].Type {
			case "TextObject":
				objects[i].TextObject.ID = id
			case "PathObject":
				objects[i].PathObject.ID = id
			case "ImageObject":
				objects[i].ImageObject.ID = id
			case "CompositeObject":
				objects[i].CompositeObject.ID = id
			}
		}
		if needLayer {
			layerID := formatUnitID(baseID + uint64(len(objects)) + 1)
			if e.tempIDPrefix != "" {
				layerID = e.tempIDPrefix + layerID
			}
			layers = append(layers, Layer{ID: layerID, Type: "Body"})
			target = len(layers) - 1
		}
		if len(layers[target].Objects) == 0 {
			layers[target].Objects = objects[:len(objects):len(objects)]
		} else {
			layers[target].Objects = append(layers[target].Objects, objects...)
		}
		e.replacePreparedLayers(page, layers)
	}
	if canKeepPrecollect && trackFontUsage {
		e.mergePrecollectedFontUsage(fontUsage)
		e.precollectedFontRevision = e.revision
	} else {
		e.precollectedFontValid = false
	}
	return nil
}

// creationPath 复用相同路径的成功校验，不缓存错误或依赖可变资源
// 入参: value 路径数据
// 返回: error 错误信息
func (v *editorValidation) creationPath(value string) error {
	if v.paths[value] {
		return nil
	}
	var cache *renderCache[string, bool]
	valid := false
	if v.Editor != nil {
		cache = v.pathValidationCache()
		valid, _ = cache.get(value)
	}
	if !valid {
		if err := creationPath(value); err != nil {
			return err
		}
		if cache != nil {
			if cost := len(value) + 128; cost <= cache.limit {
				cache.put(strings.Clone(value), true, cost)
			}
		}
	}
	if v.paths == nil || len(v.paths) >= editorPathValidationLimit {
		v.paths = make(map[string]bool)
	}
	v.paths[value] = true
	return nil
}

// Error 保留原始错误描述
// 返回: string 错误描述
func (e *EditError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return string(e.Code)
	}
	return e.Err.Error()
}

// Unwrap 保留原始错误链
// 返回: error 原始错误
func (e *EditError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
