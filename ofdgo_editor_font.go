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
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// editorSessionNewFontMark 标记当前会话新增的嵌入字体资源，供快照降级扫描识别
const editorSessionNewFontMark = "SessionNewFont"

// editorFontUsage 汇总原文档字体的字符、显式字形及无法确定的引用
type editorFontUsage struct {
	chars    map[rune]bool
	glyphs   map[uint16]bool
	hasIndex bool
	unsafe   bool
}

// editorFontSubset 保存单个新增字体及其快照最近一次裁剪结果，不保留历史字形集合
type editorFontSubset struct {
	source     [32]byte
	chars      [32]byte
	glyphs     []uint16
	data       []byte
	remap      map[uint16]uint16
	mapped     bool
	allowRemap bool
}

// editorFontRegistration 记录最近一次成功注册的输入与标识，不保留原始文件
type editorFontRegistration struct {
	checksum [32]byte
	name     string
	index    int
	id       string
}

// editorSourceFontKey 区分原字体内容及完整用字集合
type editorSourceFontKey struct {
	source [32]byte
	usage  [32]byte
}

// editorSourceFontCache 在单次资源处理中复用裁剪结果，空值表示无体积收益
type editorSourceFontCache map[editorSourceFontKey][]byte

// editorSourceFontTask 保存单次并发字体裁剪任务的输入和结果
type editorSourceFontTask struct {
	name       string
	key        editorSourceFontKey
	data       []byte
	characters []rune
	glyphs     []uint16
	result     []byte
	err        error
}

// editorSourceFontIndex 缓存源文档级字体声明索引与自定义标引安全脏标记，避免每次注册字体全量重扫
type editorSourceFontIndex struct {
	source                  *editorSource
	reader                  *Reader
	docIndex                int
	epoch                   uint64
	filesLen                int
	scan                    *editorFontDocument
	protectedFiles          map[string]bool
	versionProtected        map[string]bool
	otherDocFiles           map[string]bool
	docResFiles             map[string]bool
	locCount                map[string]int
	sortedIDs               []string
	registeredIDs           map[string]bool
	registeredCount         int
	hasCustomTags           bool
	nonTagUnsafe            bool
	customTagsDirty         bool
	customTagsFontSafeKnown bool
	customTagsFontSafe      bool
	customTagsResSafeKnown  bool
	customTagsResSafe       bool
	customTagFiles          map[string]bool
}

// editorMemoryFontCollector 无闭包递归遍历无外部原文的内存图元树并收集字体用字
type editorMemoryFontCollector struct {
	editor         *Editor
	ctx            context.Context
	used           map[string]*editorFontUsage
	mapped         map[string]bool
	hasResourceRef bool
}

// AddFont 注册OpenType字体，集合字体按索引提取，重复资源复用标识，引用后写入文档
// 入参: file 字体文件, index 集合内字体索引，单字体为0
// 返回: string 字体资源标识, error 错误信息
func (e *Editor) AddFont(file FontFile, index int) (string, error) {
	id, err := e.addFontFile(file, index)
	if err == nil {
		e.pinResource(id)
	}
	return id, err
}

// AddExternalFont 注册不含字体文件的名称引用，重复注册复用标识，由阅读环境匹配
// 入参: name 字体名称
// 返回: string 字体资源标识, error 错误信息
func (e *Editor) AddExternalFont(name string) (string, error) {
	id, err := e.addExternalFont(name, "", "", false, false)
	if err == nil {
		e.pinResource(id)
	}
	return id, err
}

// FontRevision 返回当前源字体原地升级版本计数
// 返回: uint64 字体升级修订号
func (e *Editor) FontRevision() uint64 {
	return e.fontRevision
}

// newEditorFontUsage 创建字体用字记录
// 返回: *editorFontUsage 用字记录
func newEditorFontUsage() *editorFontUsage {
	return &editorFontUsage{chars: make(map[rune]bool), glyphs: make(map[uint16]bool)}
}

// buildEditorSourceFontKey 生成原字体内容与排序用字的去重键
// 入参: data 原字体字节, usage 用字记录
// 返回: editorSourceFontKey 缓存键, []rune 排序字符, []uint16 排序显式字形
func buildEditorSourceFontKey(data []byte, usage *editorFontUsage) (editorSourceFontKey, []rune, []uint16) {
	characters, glyphs := slices.Sorted(maps.Keys(usage.chars)), slices.Sorted(maps.Keys(usage.glyphs))
	encoded := make([]byte, 0, 8+4*len(characters)+2*len(glyphs))
	encoded = binary.LittleEndian.AppendUint32(encoded, uint32(len(characters)))
	for _, char := range characters {
		encoded = binary.LittleEndian.AppendUint32(encoded, uint32(char))
	}
	encoded = binary.LittleEndian.AppendUint32(encoded, uint32(len(glyphs)))
	for _, glyph := range glyphs {
		encoded = binary.LittleEndian.AppendUint16(encoded, glyph)
	}
	return editorSourceFontKey{source: sha256.Sum256(data), usage: sha256.Sum256(encoded)}, characters, glyphs
}

// computeEditorFontSubset 无副作用计算字体子集结果，直接复用已解析字体与缓存摘要，安全时启用CGTransform紧凑GID重映射
// 入参: ctx 取消Context, backend 字体资源后端, data 字体原始字节, parsed 已解析字体资源, usage 用字记录, preserve 是否存在显式字形引用, allowRemap 是否允许同步重映射CGTransform字形编号, cached 既有缓存
// 返回: *editorFontSubset 新子集缓存, bool 是否需要替换既有缓存, error 裁剪或取消错误
func computeEditorFontSubset(ctx context.Context, backend FontResourceBackend, data []byte, parsed *FontResource, usage *editorFontUsage, preserve, allowRemap bool, cached *editorFontSubset) (*editorFontSubset, bool, error) {
	sfnt := fontResourceSFNT(parsed)
	glyphs, ok := expandEditorFontGlyphs(sfnt, data, usage.glyphs, parsed.NumGlyphs())
	if !ok {
		return nil, true, nil
	}
	var explicit []uint16
	if preserve {
		glyphs[0] = true
		explicit = slices.Sorted(maps.Keys(glyphs))
	}
	for char := range usage.chars {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		glyphs[parsed.GlyphIndex(char)] = true
	}
	glyphs[0] = true
	ids := slices.Sorted(maps.Keys(glyphs))
	chars := slices.Sorted(maps.Keys(usage.chars))
	charsDigest := editorFontCharsDigest(chars)
	checksum := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if cached != nil && cached.source == checksum && cached.chars == charsDigest && cached.mapped == preserve && cached.allowRemap == allowRemap && slices.Equal(cached.glyphs, ids) {
		return cached, false, nil
	}
	if allowRemap && preserve && sfnt != nil && isDefaultFontResourceBackend(backend) && !hasUnicodeVariationSelectors(chars) && len(ids) < int(sfnt.NumGlyphs()) {
		if compact, remap, err := basefont.SubsetSFNTCompactWithRemap(sfnt, ids); err == nil && len(compact) > 0 && len(compact) < len(data) {
			allMapped := true
			for gid := range usage.glyphs {
				if _, found := remap[gid]; !found {
					allMapped = false
					break
				}
			}
			if allMapped {
				return &editorFontSubset{source: checksum, chars: charsDigest, glyphs: ids, data: compact, remap: remap, mapped: preserve, allowRemap: true}, true, nil
			}
		}
	}
	subset, err := subsetEditorFontData(ctx, backend, sfnt, data, chars, explicit, ids, preserve)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(subset) >= len(data) {
		subset = nil
	}
	return &editorFontSubset{source: checksum, chars: charsDigest, glyphs: ids, data: subset, mapped: preserve, allowRemap: allowRemap}, true, nil
}

// editorObjectFontScan 判断对象是否需要扫描嵌套文字或复合资源
// 入参: object 图形对象
// 返回: bool 是否需要完整引用扫描
func editorObjectFontScan(object GraphicObject) bool {
	var clips *Clips
	var fill, stroke *FillColor
	switch object.Type {
	case "CompositeObject", "CompositeGraphicUnit":
		return true
	case "TextObject", "Text":
		clips = object.TextObject.Clips
		fill, stroke = object.TextObject.FillColor, (*FillColor)(object.TextObject.StrokeColor)
	case "PathObject", "Path":
		clips = object.PathObject.Clips
		fill, stroke = object.PathObject.FillColor, (*FillColor)(object.PathObject.StrokeColor)
	case "ImageObject":
		clips = object.ImageObject.Clips
		if object.ImageObject.Border != nil {
			stroke = (*FillColor)(object.ImageObject.Border.BorderColor)
		}
	}
	return clips != nil || fill != nil && fill.Pattern != nil || stroke != nil && stroke.Pattern != nil
}

// editorFontCharsDigest 计算排序后字符集合的内容摘要，用于缓存命中校验
// 入参: chars 已排序字符切片
// 返回: [32]byte SHA-256摘要
func editorFontCharsDigest(chars []rune) [32]byte {
	if len(chars) == 0 {
		return [32]byte{}
	}
	encoded := make([]byte, 0, len(chars)*4)
	for _, char := range chars {
		encoded = binary.LittleEndian.AppendUint32(encoded, uint32(char))
	}
	return sha256.Sum256(encoded)
}

// expandEditorFontGlyphs 展开显式字形编号并对CID编码CFF字体执行CID到GID反查，优先复用已解析缓存
// 入参: sfnt 已解析字体，可为空, data 字体原始字节, source 显式字形集合, numGlyphs 字体字形总数
// 返回: map[uint16]bool 展开后的字形集合, bool 编号是否全部有效
func expandEditorFontGlyphs(sfnt *basefont.SFNT, data []byte, source map[uint16]bool, numGlyphs uint16) (map[uint16]bool, bool) {
	glyphs := make(map[uint16]bool, len(source)+1)
	if len(source) == 0 {
		return glyphs, true
	}
	var cidToGID map[uint16]uint16
	if sfnt != nil {
		cidToGID = sfnt.CFFCIDToGID()
	} else {
		cidToGID = basefont.CFFCIDToGID(data)
	}
	for id := range source {
		valid := false
		if id < numGlyphs {
			glyphs[id] = true
			valid = true
		}
		if gid, ok := cidToGID[id]; ok && gid < numGlyphs {
			glyphs[gid] = true
			valid = true
		}
		if !valid {
			return nil, false
		}
	}
	return glyphs, true
}

// hasUnicodeVariationSelectors 判断字符集合是否包含Unicode变体选择符
// 入参: chars 待检查字符切片
// 返回: bool 是否含变体选择符
func hasUnicodeVariationSelectors(chars []rune) bool {
	for _, char := range chars {
		if char >= 0x180B && char <= 0x180D || char == 0x180F || char >= 0xFE00 && char <= 0xFE0F || char >= 0xE0100 && char <= 0xE01EF {
			return true
		}
	}
	return false
}

// subsetEditorFontData 在保留原编号或字符含变体选择符时优先传入字符集合裁剪，默认后端直接复用已解析字体
// 入参: ctx 取消Context, backend 字体资源后端, sfnt 已解析字体，可为空, data 字体字节, chars 排序后字符, explicit 显式字形, ids 全部字形, preserve 是否保留原编号
// 返回: []byte 字体子集, error 裁剪或取消错误
func subsetEditorFontData(ctx context.Context, backend FontResourceBackend, sfnt *basefont.SFNT, data []byte, chars []rune, explicit, ids []uint16, preserve bool) ([]byte, error) {
	hasVariations := false
	if len(chars) > 0 && hasUnicodeVariationSelectors(chars) {
		if sfnt != nil {
			hasVariations = sfnt.HasCmapVariations()
		} else {
			hasVariations = basefont.HasCmapVariations(data)
		}
	}
	useParsed := sfnt != nil && isDefaultFontResourceBackend(backend)
	if len(chars) > 0 && (preserve || hasVariations) {
		var subset []byte
		var err error
		if useParsed {
			u := &basefont.Usage{Characters: make(map[rune]bool, len(chars)), Glyphs: make(map[uint16]bool, len(explicit))}
			for _, char := range chars {
				u.Characters[char] = true
			}
			if preserve {
				for _, glyph := range explicit {
					u.Glyphs[glyph] = true
				}
			}
			subset = basefont.SubsetSourceSFNTParsed(sfnt, u, len(data))
		} else {
			usage := FontUsage{Characters: chars}
			if preserve {
				usage.Glyphs = explicit
			}
			subset, err = backend.SubsetSourceFont(data, usage)
		}
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(subset) > 0 && len(subset) < len(data) {
			return subset, nil
		}
		if hasVariations {
			return nil, nil
		}
	}
	if useParsed {
		return basefont.SubsetSFNTParsed(sfnt, data, ids, preserve)
	}
	return backend.SubsetFont(data, ids, preserve)
}

// isDefaultFontResourceBackend 判断字体资源后端是否为内置SFNT实现
// 入参: backend 字体资源后端
// 返回: bool 是否为内置SFNT后端
func isDefaultFontResourceBackend(backend FontResourceBackend) bool {
	switch backend.(type) {
	case SFNTBackend, *SFNTBackend:
		return true
	}
	return false
}

// fontResourceSFNT 从内置字体资源度量中提取已解析的SFNT对象
// 入参: parsed 已解析字体资源
// 返回: *basefont.SFNT 已解析字体，外部实现返回nil
func fontResourceSFNT(parsed *FontResource) *basefont.SFNT {
	if parsed == nil {
		return nil
	}
	switch metrics := parsed.FontMetrics.(type) {
	case sfntResourceMetrics:
		return metrics.SFNT
	case *sfntResourceMetrics:
		return metrics.SFNT
	case sfntFontMetrics:
		return metrics.SFNT
	case *sfntFontMetrics:
		return metrics.SFNT
	}
	return nil
}

// runFontSubsetTasks 在任务数不少于2且存在多核预算时使用有界worker池并发执行，按索引确定返回首个错误
// 入参: ctx 取消Context, count 任务数量, fn 单个任务执行回调
// 返回: error 取消或首个任务错误
func runFontSubsetTasks(ctx context.Context, count int, fn func(context.Context, int) error) error {
	if count == 0 {
		return ctx.Err()
	}
	workers := min(count, conversionWorkers(ctx))
	if workers <= 1 {
		for index := range count {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(ctx, index); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, count)
	var next atomic.Int64
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for {
				if runCtx.Err() != nil {
					return
				}
				index := int(next.Add(1) - 1)
				if index >= count {
					return
				}
				if err := fn(runCtx, index); err != nil {
					errs[index] = err
					cancel()
					return
				}
			}
		})
	}
	group.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// cleanEditorFontName 清理字体名称前后空白及PDF子集前缀
// 入参: name 原始字体名称
// 返回: string 清理后的名称
func cleanEditorFontName(name string) string {
	return strings.TrimSpace(externalFontName(strings.TrimSpace(name)))
}

// isRegularFontStyle 判断款式名称是否表示常规字重款式
// 入参: style 款式名称
// 返回: bool 是否为常规款式
func isRegularFontStyle(style string) bool {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", "regular", "normal", "roman", "book", "常规", "标准":
		return true
	}
	return false
}

// editorFontNameAliases 分别提取字体资源的字面名别名集合与家族名别名集合
// 入参: parsed 已解析的字体资源
// 返回: map[string]bool 字面名别名集合, map[string]bool 家族名别名集合
func editorFontNameAliases(parsed *FontResource) (map[string]bool, map[string]bool) {
	faceAliases := make(map[string]bool, 8)
	familyAliases := make(map[string]bool, 4)
	add := func(dst map[string]bool, name string) {
		if norm := basefont.NormalizeName(cleanEditorFontName(name)); norm != "" {
			dst[norm] = true
		}
	}
	add(faceAliases, parsed.Font.FontName)
	add(familyAliases, parsed.Font.FamilyName)
	var face basefont.Face
	hasFace := false
	if sfnt := fontResourceSFNT(parsed); sfnt != nil {
		face = basefont.TableFaceInfo(sfnt.Tables, 0, 3, 0x0804)
		hasFace = true
	} else if len(parsed.Data) != 0 {
		if faces, err := basefont.ReadLocalizedFaces(parsed.Data, 3, 0x0804); err == nil && len(faces) != 0 {
			face = faces[0]
			hasFace = true
		}
	}
	if hasFace {
		add(faceAliases, face.FullName)
		add(faceAliases, face.PostScriptName)
		for _, alias := range face.Names {
			add(faceAliases, alias)
		}
		add(familyAliases, face.Family)
		add(familyAliases, face.MenuFamily)
		if !parsed.Font.Bold && !parsed.Font.Italic && isRegularFontStyle(face.Style) && isRegularFontStyle(face.MenuStyle) {
			add(faceAliases, parsed.Font.FamilyName)
			add(faceAliases, face.Family)
			add(faceAliases, face.MenuFamily)
		}
	} else if !parsed.Font.Bold && !parsed.Font.Italic {
		add(faceAliases, parsed.Font.FamilyName)
	}
	for alias := range faceAliases {
		familyAliases[alias] = true
	}
	return faceAliases, familyAliases
}

// editorFontNameMatches 判断已清理字体名称是否与目标名称或其规范化别名匹配
// 入参: cleaned 已清理待校验名称, target 目标名称, aliases 惰性别名集合获取函数
// 返回: bool 是否匹配
func editorFontNameMatches(cleaned, target string, aliases func() map[string]bool) bool {
	if cleaned == "" {
		return false
	}
	if strings.EqualFold(cleaned, target) {
		return true
	}
	if norm := basefont.NormalizeName(cleaned); norm != "" {
		return aliases()[norm]
	}
	return false
}

// editorFontOS2Style 读取字体OS/2表的字重与字宽等级
// 入参: parsed 字体资源
// 返回: uint16 字重等级, uint16 字宽等级, bool 是否存在有效OS/2表
func editorFontOS2Style(parsed *FontResource) (uint16, uint16, bool) {
	sfnt := fontResourceSFNT(parsed)
	if sfnt == nil {
		return 0, 0, false
	}
	os2 := sfnt.Tables["OS/2"]
	if len(os2) < 8 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(os2[4:6]), binary.BigEndian.Uint16(os2[6:8]), true
}

// addFontFile 内部解析并注册OpenType字体，不标记为调用方持久持有资源
// 入参: file 字体文件, index 集合内字体索引，单字体为0
// 返回: string 字体资源标识, error 错误信息
func (e *Editor) addFontFile(file FontFile, index int) (string, error) {
	if e.backends.FontResources == nil {
		return "", fmt.Errorf("font resources: %w", ErrBackendUnavailable)
	}
	checksum := sha256.Sum256(file.Data)
	previous := e.fontRegistration
	if previous.id != "" && previous.checksum == checksum && previous.name == file.Name && previous.index == index {
		return previous.id, nil
	}
	e.fontRegistration = editorFontRegistration{}
	parsed, err := e.backends.FontResources.OpenFontResource(file, index)
	if err != nil {
		return "", err
	}
	id, err := e.addFontResource(parsed, sha256.Sum256(parsed.Data))
	if err == nil {
		e.fontRegistration = editorFontRegistration{checksum: checksum, name: file.Name, index: index, id: id}
	}
	return id, err
}

// addExternalFont 注册不含字体文件的名称引用并保留家族名、字符集与粗斜体属性，重复注册复用标识
// 入参: name 字体名称, family 字体家族名，空值沿用字体名称, charset 字符集，空值省略输出, bold 是否粗体, italic 是否斜体
// 返回: string 字体资源标识, error 错误信息
func (e *Editor) addExternalFont(name, family, charset string, bold, italic bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("empty external font name")
	}
	family = strings.TrimSpace(family)
	if family == "" {
		family = name
	}
	charset = strings.TrimSpace(charset)
	var keyBuf strings.Builder
	keyBuf.Grow(len(name) + len(family) + len(charset) + 5)
	keyBuf.WriteString(name)
	keyBuf.WriteByte(0)
	keyBuf.WriteString(family)
	keyBuf.WriteByte(0)
	keyBuf.WriteString(charset)
	keyBuf.WriteByte(0)
	if bold {
		keyBuf.WriteByte('1')
	} else {
		keyBuf.WriteByte('0')
	}
	if italic {
		keyBuf.WriteByte('1')
	} else {
		keyBuf.WriteByte('0')
	}
	key := editorResourceKey{checksum: sha256.Sum256([]byte(keyBuf.String())), kind: "Font/external"}
	if id := e.resourceID[key]; id != "" {
		return id, nil
	}
	for _, resource := range e.resources {
		if resource.font != nil && resource.font.FontFile == "" && resource.font.FontName == name && resource.font.FamilyName == family && resource.font.Charset == charset && resource.font.Bold == bold && resource.font.Italic == italic {
			e.resourceID[key] = resource.font.ID
			return resource.font.ID, nil
		}
	}
	if err := e.prepareSourceIDs(); err != nil {
		return "", err
	}
	id, err := e.nextID()
	if err != nil {
		return "", err
	}
	fontDef := &Font{ID: id, FontName: name, FamilyName: family, Charset: charset, Bold: bold, Italic: italic}
	e.resources = append(e.resources, editorResource{font: fontDef})
	e.recordFontResource(fontDef)
	e.resourceID[key] = id
	e.fontRenderer = nil
	e.markFontChange(id, false)
	return id, nil
}

// parseUint16Decimal 零分配解析无符号十进制16位整数
// 入参: s 十进制数字文本
// 返回: uint16 解析结果, bool 是否合法且不溢出
func parseUint16Decimal(s string) (uint16, bool) {
	if len(s) == 0 {
		return 0, false
	}
	var v uint32
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint32(c-'0')
		if v > 65535 {
			return 0, false
		}
	}
	return uint16(v), true
}

// text 收集TextCode字符和CGTransform显式字形，异常编号使该字体保持原样
// 入参: ctx 取消Context，可为nil, key 元素名称, value 元素文本
// 返回: error 取消错误
func (u *editorFontUsage) text(ctx context.Context, key, value string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	switch key {
	case "TextCode":
		if !strings.Contains(value, "\\") {
			if strings.ContainsAny(value, "\r\n") {
				value = strings.TrimSpace(value)
			}
			count := 0
			for _, char := range value {
				if ctx != nil && count&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				u.chars[char] = true
				count++
			}
			break
		}
		chars, err := textCodeRunesContext(ctx, value)
		if err != nil {
			return err
		}
		for index, char := range chars {
			if ctx != nil && index&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			u.chars[char] = true
		}
	case "Glyphs":
		count := 0
		for pos := 0; pos < len(value); {
			tok, next := nextField(value, pos, true)
			pos = next
			if tok == "" {
				break
			}
			if ctx != nil && count&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			id, ok := parseUint16Decimal(tok)
			if !ok {
				u.unsafe = true
				return nil
			}
			u.glyphs[id] = true
			count++
		}
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// index 解析TextCode的Index属性字形编号与区间，异常或超限时标记该字体不可裁剪
// 入参: ctx 取消Context(可为nil), value Index属性值
// 返回: error 取消错误
func (u *editorFontUsage) index(ctx context.Context, value string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	total := 0
	for part := range strings.FieldsSeq(value) {
		if ctx != nil && total&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if startText, endText, ok := strings.Cut(part, "-"); ok {
			if strings.Contains(endText, "-") {
				u.unsafe = true
				return nil
			}
			start, err1 := strconv.ParseUint(startText, 10, 16)
			end, err2 := strconv.ParseUint(endText, 10, 16)
			if err1 != nil || err2 != nil || start > end {
				u.unsafe = true
				return nil
			}
			total += int(end - start + 1)
			if total > maxIndexRunes {
				u.unsafe = true
				return nil
			}
			for k := start; k <= end; k++ {
				if ctx != nil && k&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				u.glyphs[uint16(k)] = true
			}
		} else {
			val, err := strconv.ParseUint(part, 10, 16)
			if err != nil {
				u.unsafe = true
				return nil
			}
			total++
			if total > maxIndexRunes {
				u.unsafe = true
				return nil
			}
			u.glyphs[uint16(val)] = true
		}
	}
	if total == 0 {
		u.unsafe = true
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// merge 合并指向同一字体文件的全部资源用字
// 入参: other 用字记录, unsafe 是否存在无法确定的引用
func (u *editorFontUsage) merge(other *editorFontUsage, unsafe bool) {
	u.unsafe = u.unsafe || unsafe
	if other != nil {
		u.unsafe = u.unsafe || other.unsafe
		maps.Copy(u.chars, other.chars)
		maps.Copy(u.glyphs, other.glyphs)
	}
}

// prepareBatch 有界并发预裁剪去重后的独立字体，并将成功结果按序写入缓存
// 入参: ctx 取消Context, backend 字体资源后端, tasks 去重后的独立字体任务
// 返回: map[editorSourceFontKey]error 裁剪错误映射, error 取消错误
func (c *editorSourceFontCache) prepareBatch(ctx context.Context, backend FontResourceBackend, tasks []editorSourceFontTask) (map[editorSourceFontKey]error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if backend == nil || len(tasks) < 2 || conversionWorkers(ctx) <= 1 {
		return nil, nil
	}
	runErr := runFontSubsetTasks(ctx, len(tasks), func(taskCtx context.Context, index int) error {
		if err := taskCtx.Err(); err != nil {
			return err
		}
		task := &tasks[index]
		result, err := backend.SubsetSourceFont(task.data, FontUsage{Characters: task.characters, Glyphs: task.glyphs})
		if err != nil {
			task.err = err
			return err
		}
		if err := taskCtx.Err(); err != nil {
			return err
		}
		if len(result) > 0 && len(result) < len(task.data) {
			task.result = result
		}
		return nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if *c == nil {
		*c = make(editorSourceFontCache, len(tasks))
	}
	var errs map[editorSourceFontKey]error
	for i := range tasks {
		if tasks[i].err != nil {
			if errs == nil {
				errs = make(map[editorSourceFontKey]error)
			}
			errs[tasks[i].key] = tasks[i].err
			continue
		}
		if runErr == nil || tasks[i].result != nil {
			(*c)[tasks[i].key] = tasks[i].result
		}
	}
	return errs, nil
}

// subset 按原字体和用字复用安全子集，不缓存错误、取消结果或原始字体
// 入参: ctx 取消Context, backend 字体资源后端, data 原字体, usage 用字记录
// 返回: []byte 更小的字体子集，无收益时为nil, error 裁剪或取消错误
func (c *editorSourceFontCache) subset(ctx context.Context, backend FontResourceBackend, data []byte, usage *editorFontUsage) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if usage == nil || usage.unsafe || backend == nil {
		return nil, nil
	}
	key, characters, glyphs := buildEditorSourceFontKey(data, usage)
	if result, ok := (*c)[key]; ok {
		return result, ctx.Err()
	}
	result, err := backend.SubsetSourceFont(data, FontUsage{Characters: characters, Glyphs: glyphs})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(result) == 0 || len(result) >= len(data) {
		result = nil
	}
	if *c == nil {
		*c = make(editorSourceFontCache)
	}
	(*c)[key] = result
	return result, nil
}

// clearFontResourceCache 清除字体后端生成的解析与裁剪缓存，保留原始资源
func (e *Editor) clearFontResourceCache() {
	e.fonts = make(map[string]*FontResource)
	e.fontRegistration = editorFontRegistration{}
	for i := range e.resources {
		e.resources[i].subset = nil
	}
}

// addFontResource 注册已解析的只读字体，优先安全复用同源旧内嵌字体，否则分配独立标识与路径
// 入参: parsed 字体资源, checksum 字体数据摘要
// 返回: string 字体标识, error 标识准备错误
func (e *Editor) addFontResource(parsed *FontResource, checksum [32]byte) (string, error) {
	key := editorResourceKey{checksum: checksum}
	if id, ok := e.resourceID[key]; ok {
		return id, nil
	}
	if id, loc, definition, ok := e.findMergeableSourceFont(parsed); ok {
		resource := editorResource{
			name:           loc,
			data:           parsed.Data,
			font:           &definition,
			drawSource:     editorSessionNewFontMark,
			upgradedSource: true,
		}
		e.resources = append(e.resources, resource)
		e.recordFontResource(resource.font)
		e.fonts[id] = parsed
		e.resourceID[key] = id
		delete(e.fontMetrics, id)
		e.fontRevision++
		e.markFontChange(id, true)
		return id, nil
	}
	if err := e.prepareSourceIDs(); err != nil {
		return "", err
	}
	id, err := e.nextID()
	if err != nil {
		return "", err
	}
	definition := parsed.Font
	definition.ID = id
	resource := editorResource{
		name:       e.packageName("Res/Fonts/Font_" + id + parsed.Extension),
		data:       parsed.Data,
		font:       &definition,
		drawSource: editorSessionNewFontMark,
	}
	resource.font.FontFile = "/" + resource.name
	e.resources = append(e.resources, resource)
	e.recordFontResource(resource.font)
	e.fonts[id] = parsed
	e.resourceID[key] = id
	e.markFontChange(id, false)
	return id, nil
}

// invalidateSourceFontCache 失效或局部标脏编辑器源字体声明与自定义标引安全缓存
// 入参: customTagsOnly 是否仅标脏自定义标引缓存而保留字体声明索引
func (e *Editor) invalidateSourceFontCache(customTagsOnly bool) {
	e.sourceEpoch++
	if customTagsOnly && e.sourceFontIndex != nil {
		e.sourceFontIndex.epoch = e.sourceEpoch
		e.sourceFontIndex.customTagsDirty = true
		e.sourceFontIndex.customTagsFontSafeKnown = false
		e.sourceFontIndex.customTagsResSafeKnown = false
		return
	}
	e.sourceFontIndex = nil
}

// syncSourceFontIndexPointer 在仅更新源快照元数据字段时保持缓存指针同步
// 入参: before 原源快照, after 新源快照
func (e *Editor) syncSourceFontIndexPointer(before, after *editorSource) {
	if e.sourceFontIndex != nil && e.sourceFontIndex.source == before {
		e.sourceFontIndex.source = after
	}
}

// syncSourceFontIndexAfterCommit 在增量快照提交后精准判定保留字体声明索引、仅标脏自定义标引或整表失效
// 入参: before 原源快照, after 新源快照, reader 新阅读器, updates 变更包路径集合, docChanged/annChanged/tagChanged/extChanged/versionChanged/docResDirty/dirtyRes/dirtyPages 各类变更标记
func (e *Editor) syncSourceFontIndexAfterCommit(before, after *editorSource, reader *Reader, updates map[string][]byte, docChanged, annChanged, tagChanged, extChanged, versionChanged, docResDirty, dirtyRes, dirtyPages bool) {
	idx := e.sourceFontIndex
	if idx == nil || idx.source != before || idx.scan == nil {
		e.invalidateSourceFontCache(false)
		return
	}
	if docChanged || annChanged || extChanged || versionChanged || docResDirty || dirtyRes || dirtyPages {
		e.invalidateSourceFontCache(false)
		return
	}
	touchedCustomTags := tagChanged
	for name := range updates {
		if idx.customTagFiles[name] {
			touchedCustomTags = true
			continue
		}
		if idx.scan.files[name] != nil {
			e.invalidateSourceFontCache(false)
			return
		}
	}
	idx.source = after
	idx.reader = reader
	idx.filesLen = len(reader.files)
	if touchedCustomTags {
		e.invalidateSourceFontCache(true)
	}
}

// customTagsFontSafeCached 返回当前源文档自定义标引的字体安全状态并按脏标记缓存结果
// 入参: ctx 取消Context
// 返回: bool 自定义标引是否可排除字体引用, error 读取或取消错误
func (e *Editor) customTagsFontSafeCached(ctx context.Context) (bool, error) {
	if e.source == nil || e.source.reader == nil {
		return true, ctx.Err()
	}
	idx := e.sourceFontIndex
	reader := e.source.reader
	if idx != nil && idx.source == e.source && idx.reader == reader && idx.docIndex == reader.DocumentIndex() && idx.epoch == e.sourceEpoch && idx.filesLen == len(reader.files) && !idx.customTagsDirty && idx.customTagsFontSafeKnown {
		return idx.customTagsFontSafe, ctx.Err()
	}
	safe, tagFiles, err := richTextTagsFontSafeTracked(ctx, reader, reader.DocumentIndex())
	if err != nil {
		return false, err
	}
	if idx != nil && idx.source == e.source && idx.reader == reader && idx.docIndex == reader.DocumentIndex() && idx.epoch == e.sourceEpoch && idx.filesLen == len(reader.files) {
		idx.customTagsFontSafe = safe
		idx.customTagsFontSafeKnown = true
		idx.customTagsDirty = false
		idx.customTagFiles = tagFiles
		if idx.scan != nil {
			idx.scan.customTagsSafe = safe
			idx.scan.customTagFiles = tagFiles
			idx.scan.unsafe = idx.nonTagUnsafe || (idx.hasCustomTags && !safe)
		}
	}
	return safe, nil
}

// customTagsResourceSafeCached 返回当前源文档自定义标引的资源安全状态并按脏标记缓存结果
// 入参: ctx 取消Context
// 返回: bool 自定义标引是否满足资源引用完整性, error 读取或取消错误
func (e *Editor) customTagsResourceSafeCached(ctx context.Context) (bool, error) {
	if e.source == nil || e.source.reader == nil {
		return true, ctx.Err()
	}
	idx := e.sourceFontIndex
	reader := e.source.reader
	if idx != nil && idx.source == e.source && idx.reader == reader && idx.docIndex == reader.DocumentIndex() && idx.epoch == e.sourceEpoch && idx.filesLen == len(reader.files) && !idx.customTagsDirty && idx.customTagsResSafeKnown {
		return idx.customTagsResSafe, ctx.Err()
	}
	safe, tagFiles, err := customTagsResourceSafeTracked(ctx, reader, reader.DocumentIndex())
	if err != nil {
		return false, err
	}
	if idx != nil && idx.source == e.source && idx.reader == reader && idx.docIndex == reader.DocumentIndex() && idx.epoch == e.sourceEpoch && idx.filesLen == len(reader.files) {
		idx.customTagsResSafe = safe
		idx.customTagsResSafeKnown = true
		if len(tagFiles) != 0 {
			if idx.customTagFiles == nil {
				idx.customTagFiles = tagFiles
			} else {
				maps.Copy(idx.customTagFiles, tagFiles)
			}
		}
	}
	return safe, nil
}

// sourceFontScanIndex 获取或增量刷新源文档字体声明索引，仅在标引脏时重验自定义标引
// 入参: ctx 取消Context
// 返回: *editorSourceFontIndex 源字体声明索引, bool 是否构建成功
func (e *Editor) sourceFontScanIndex(ctx context.Context) (*editorSourceFontIndex, bool) {
	reader := e.source.reader
	docIndex := reader.DocumentIndex()
	filesLen := len(reader.files)
	if idx := e.sourceFontIndex; idx != nil && idx.source == e.source && idx.reader == reader && idx.docIndex == docIndex && idx.epoch == e.sourceEpoch && idx.filesLen == filesLen && idx.scan != nil {
		if idx.customTagsDirty {
			if idx.hasCustomTags || e.source.document.CustomTags.Path != "" || len(e.source.document.CustomTags.CustomTag) != 0 {
				safe, tagFiles, err := richTextTagsFontSafeTracked(ctx, reader, docIndex)
				if err != nil {
					return nil, false
				}
				idx.hasCustomTags = e.source.document.CustomTags.Path != "" || len(e.source.document.CustomTags.CustomTag) != 0 || idx.hasCustomTags
				idx.customTagsFontSafe = safe
				idx.customTagsFontSafeKnown = true
				idx.customTagsResSafeKnown = false
				idx.customTagFiles = tagFiles
				idx.scan.customTagsSafe = safe
				idx.scan.customTagFiles = tagFiles
				idx.scan.unsafe = idx.nonTagUnsafe || (idx.hasCustomTags && !safe)
			}
			idx.customTagsDirty = false
		}
		return idx, true
	}
	protectedFiles, sigErr := reader.signatureReferenceFiles(ctx, -1)
	if sigErr != nil {
		return nil, false
	}
	var versionProtected map[string]bool
	if reader.packageVersioned() {
		var verErr error
		versionProtected, verErr = reader.versionPreservedFiles(ctx)
		if verErr != nil {
			return nil, false
		}
	}
	scan, err := scanEditorFonts(ctx, reader, docIndex)
	if err != nil {
		return nil, false
	}
	var otherDocFiles map[string]bool
	if reader.DocumentCount() > 1 {
		otherDocs := make([]int, 0, reader.DocumentCount()-1)
		for docIdx := range reader.DocumentCount() {
			if docIdx != docIndex {
				otherDocs = append(otherDocs, docIdx)
			}
		}
		var otherErr error
		otherDocFiles, otherErr = reader.documentFiles(ctx, otherDocs...)
		if otherErr != nil {
			return nil, false
		}
	}
	docResFiles := make(map[string]bool)
	common := e.source.document.CommonData
	for _, name := range append(slices.Clone(common.PublicRes), common.DocumentRes...) {
		resolved := reader.ResPath(name)
		if actual := reader.resolvePackagePath(resolved); actual != "" {
			docResFiles[actual] = true
		}
		docResFiles[cleanPackagePath(resolved)] = true
	}
	locCount := make(map[string]int, len(scan.fonts))
	for _, decl := range scan.fonts {
		if decl == nil || decl.location == "" {
			continue
		}
		locCount[reader.resolvePackagePath(decl.location)]++
	}
	sortedIDs := slices.Sorted(maps.Keys(scan.fonts))
	idx := &editorSourceFontIndex{
		source:                  e.source,
		reader:                  reader,
		docIndex:                docIndex,
		epoch:                   e.sourceEpoch,
		filesLen:                filesLen,
		scan:                    scan,
		protectedFiles:          protectedFiles,
		versionProtected:        versionProtected,
		otherDocFiles:           otherDocFiles,
		docResFiles:             docResFiles,
		locCount:                locCount,
		sortedIDs:               sortedIDs,
		registeredIDs:           make(map[string]bool, len(e.resources)),
		hasCustomTags:           scan.hasCustomTags,
		nonTagUnsafe:            scan.nonTagUnsafe,
		customTagsFontSafeKnown: scan.hasCustomTags,
		customTagsFontSafe:      scan.customTagsSafe,
		customTagFiles:          scan.customTagFiles,
	}
	for _, resource := range e.resources {
		if resource.font != nil {
			idx.registeredIDs[editorResourceID(resource.font.ID)] = true
		}
	}
	idx.registeredCount = len(e.resources)
	e.sourceFontIndex = idx
	return idx, true
}

// findMergeableSourceFont 在当前源文档级资源中查找可安全升级合并的同源旧内嵌字体
// 入参: parsed 待注册的完整源字体
// 返回: string 复用字体标识, string 包内字体路径, Font 原字体声明, bool 是否可安全合并
func (e *Editor) findMergeableSourceFont(parsed *FontResource) (string, string, Font, bool) {
	if e.source == nil || e.source.reader == nil || e.source.document == nil || e.backends.FontResources == nil || e.backends.Fonts == nil || parsed == nil || !parsed.CanSubset || len(parsed.Data) == 0 {
		return "", "", Font{}, false
	}
	common := e.source.document.CommonData
	if len(common.PublicRes) == 0 && len(common.DocumentRes) == 0 {
		return "", "", Font{}, false
	}
	if parsed.Font.Charset != "" && !strings.EqualFold(parsed.Font.Charset, "unicode") {
		return "", "", Font{}, false
	}
	if bytes.HasPrefix(parsed.Data, []byte("ttcf")) {
		return "", "", Font{}, false
	}
	ctx := context.Background()
	idx, ok := e.sourceFontScanIndex(ctx)
	if !ok || idx.scan.unsafe || len(idx.sortedIDs) == 0 {
		return "", "", Font{}, false
	}
	if len(e.resources) < idx.registeredCount {
		clear(idx.registeredIDs)
		idx.registeredCount = 0
	}
	for i := idx.registeredCount; i < len(e.resources); i++ {
		if e.resources[i].font != nil {
			idx.registeredIDs[editorResourceID(e.resources[i].font.ID)] = true
		}
	}
	idx.registeredCount = len(e.resources)
	newMetrics, err := e.backends.Fonts.OpenFont(parsed.Data)
	if err != nil || newMetrics == nil || newMetrics.UnitsPerEm() == 0 {
		return "", "", Font{}, false
	}
	newFontName := cleanEditorFontName(parsed.Font.FontName)
	newFamilyName := cleanEditorFontName(parsed.Font.FamilyName)
	if newFontName == "" {
		return "", "", Font{}, false
	}
	var cachedFaceAliases, cachedFamilyAliases map[string]bool
	ensureAliases := func() {
		if cachedFaceAliases == nil {
			cachedFaceAliases, cachedFamilyAliases = editorFontNameAliases(parsed)
		}
	}
	faceAliases := func() map[string]bool {
		ensureAliases()
		return cachedFaceAliases
	}
	familyAliases := func() map[string]bool {
		ensureAliases()
		return cachedFamilyAliases
	}
	newWeightClass, newWidthClass, hasNewOS2 := editorFontOS2Style(parsed)
	newAsc, newDesc, newGap := newMetrics.VerticalMetrics()
	reader := e.source.reader
	scan := idx.scan
	for _, id := range idx.sortedIDs {
		decl := scan.fonts[id]
		if decl == nil || decl.location == "" || scan.duplicateIDs[id] || idx.registeredIDs[id] {
			continue
		}
		if decl.file == nil || !idx.docResFiles[decl.file.name] && !idx.docResFiles[cleanPackagePath(decl.file.name)] {
			continue
		}
		if decl.font.Charset != "" && !strings.EqualFold(decl.font.Charset, "unicode") {
			continue
		}
		if decl.font.Bold != parsed.Font.Bold || decl.font.Italic != parsed.Font.Italic {
			continue
		}
		if !editorFontNameMatches(cleanEditorFontName(decl.font.FontName), newFontName, faceAliases) {
			continue
		}
		if declFamily := cleanEditorFontName(decl.font.FamilyName); declFamily != "" && newFamilyName != "" && !editorFontNameMatches(declFamily, newFamilyName, familyAliases) {
			continue
		}
		cleanLoc := reader.resolvePackagePath(decl.location)
		if idx.locCount[cleanLoc] > 1 || !reader.ensureFileNames()[cleanLoc] || idx.protectedFiles[cleanLoc] || idx.protectedFiles[cleanPackagePath(decl.location)] || idx.versionProtected[cleanLoc] || idx.versionProtected[cleanPackagePath(decl.location)] || idx.otherDocFiles[cleanLoc] || idx.otherDocFiles[cleanPackagePath(decl.location)] {
			continue
		}
		if !strings.EqualFold(path.Ext(cleanLoc), parsed.Extension) {
			continue
		}
		oldData, readErr := reader.readFileViewContext(ctx, cleanLoc)
		if readErr != nil || len(oldData) == 0 || bytes.HasPrefix(oldData, []byte("ttcf")) {
			continue
		}
		exactSame := bytes.Equal(oldData, parsed.Data)
		var oldMetrics FontMetrics
		if !exactSame {
			oldParsed, openResErr := e.backends.FontResources.OpenFontResource(FontFile{Data: oldData}, 0)
			if openResErr != nil || oldParsed == nil {
				continue
			}
			if !strings.EqualFold(oldParsed.Extension, parsed.Extension) || oldParsed.Font.Bold != parsed.Font.Bold || oldParsed.Font.Italic != parsed.Font.Italic {
				continue
			}
			if hasNewOS2 {
				if oldWeightClass, oldWidthClass, hasOldOS2 := editorFontOS2Style(oldParsed); hasOldOS2 && (oldWeightClass != newWeightClass || oldWidthClass != newWidthClass) {
					continue
				}
			}
			if !editorFontNameMatches(cleanEditorFontName(oldParsed.Font.FontName), newFontName, faceAliases) {
				continue
			}
			if oldFamily := cleanEditorFontName(oldParsed.Font.FamilyName); oldFamily != "" && newFamilyName != "" && !editorFontNameMatches(oldFamily, newFamilyName, familyAliases) {
				continue
			}
			var openMetricsErr error
			oldMetrics, openMetricsErr = e.backends.Fonts.OpenFont(oldData)
			if openMetricsErr != nil || oldMetrics == nil || oldMetrics.UnitsPerEm() != newMetrics.UnitsPerEm() {
				continue
			}
			oldAsc, oldDesc, oldGap := oldMetrics.VerticalMetrics()
			if oldAsc != newAsc || oldDesc != newDesc || oldGap != newGap {
				continue
			}
		}
		if !e.sourceFontUsageCompatible(ctx, id, scan.texts[id], oldMetrics, newMetrics, exactSame) {
			continue
		}
		definition := decl.font
		definition.ID = id
		definition.FontFile = "/" + cleanLoc
		return id, cleanLoc, definition, true
	}
	return "", "", Font{}, false
}

// sourceFontUsageCompatible 校验旧字体在原包、内存页面与未落盘复合资源中的全部文本引用是否可安全由完整源字体覆盖
// 入参: ctx 取消Context, id 规范化字体标识, sourceTexts 原包引用节点, oldMetrics 旧字体度量，字节相同时可为nil, newMetrics 完整源字体度量, exactSame 字节是否完全相同
// 返回: bool 是否完全等价且可安全合并
func (e *Editor) sourceFontUsageCompatible(ctx context.Context, id string, sourceTexts []editorFontText, oldMetrics, newMetrics FontMetrics, exactSame bool) bool {
	checkText := func(object TextObject) bool {
		if editorResourceID(object.Font) != id {
			return true
		}
		if len(object.CGTransform) != 0 {
			return false
		}
		for _, code := range object.TextCode {
			if strings.TrimSpace(code.Index) != "" {
				return false
			}
			if exactSame {
				continue
			}
			for _, r := range textCodeRunes(code.Value) {
				newGID := newMetrics.GlyphIndex(r)
				if newGID == 0 {
					return false
				}
				if oldGID := oldMetrics.GlyphIndex(r); oldGID != 0 && oldMetrics.GlyphAdvance(oldGID) != newMetrics.GlyphAdvance(newGID) {
					return false
				}
			}
		}
		return true
	}
	for _, ref := range sourceTexts {
		var object TextObject
		if err := xml.Unmarshal(ref.file.data[ref.node.start:ref.node.end], &object); err != nil {
			return false
		}
		if !checkText(object) {
			return false
		}
	}
	var walkClips func(*Clips) bool
	walkClips = func(clips *Clips) bool {
		if clips == nil {
			return true
		}
		for _, clip := range clips.Clip {
			for _, area := range clip.Area {
				for _, pathObj := range area.Path {
					if !walkClips(pathObj.Clips) {
						return false
					}
				}
				for _, textObj := range area.Text {
					if !walkClips(textObj.Clips) || !checkText(textObj) {
						return false
					}
				}
			}
		}
		return true
	}
	var walkObject func(GraphicObject) bool
	walkColor := func(c *FillColor) bool {
		if c == nil || c.Pattern == nil {
			return true
		}
		for sub := range c.Pattern.CellContent.objects() {
			if !walkObject(sub) {
				return false
			}
		}
		return true
	}
	walkObject = func(obj GraphicObject) bool {
		switch obj.Type {
		case "TextObject", "Text":
			return walkClips(obj.TextObject.Clips) && walkColor(obj.TextObject.FillColor) && walkColor((*FillColor)(obj.TextObject.StrokeColor)) && checkText(*obj.TextObject)
		case "PathObject", "Path":
			return walkClips(obj.PathObject.Clips) && walkColor(obj.PathObject.FillColor) && walkColor((*FillColor)(obj.PathObject.StrokeColor))
		case "ImageObject", "Image":
			if obj.ImageObject.Border != nil && !walkColor((*FillColor)(obj.ImageObject.Border.BorderColor)) {
				return false
			}
			return walkClips(obj.ImageObject.Clips)
		case "CompositeObject", "Composite":
			return walkClips(obj.CompositeObject.Clips)
		}
		return true
	}
	for _, page := range e.pages {
		for _, layer := range page.Content.Layer {
			for _, obj := range layer.Objects {
				if !walkObject(obj) {
					return false
				}
			}
		}
	}
	for _, resource := range e.resources {
		if resource.definition() == "" || len(resource.data) == 0 {
			continue
		}
		root, err := parseEditorXMLContext(ctx, resource.data)
		if err != nil {
			return false
		}
		var walkXML func(*editorXML) bool
		walkXML = func(node *editorXML) bool {
			if node.matchesOFD("TextObject") || node.matchesOFD("Text") && node.parent != nil && node.parent.matchesOFD("Area") {
				if editorResourceID(node.attr("Font")) == id {
					var object TextObject
					if err := xml.Unmarshal(resource.data[node.start:node.end], &object); err != nil {
						return false
					}
					if !checkText(object) {
						return false
					}
				}
			}
			for _, child := range node.children {
				if !walkXML(child) {
					return false
				}
			}
			return true
		}
		if !walkXML(root) {
			return false
		}
	}
	return true
}

// hasPageOrContentChanges 判断当前编辑状态是否包含页面增删、页面内容变更、增量覆盖层变更或新增复合模板定义
// 返回: bool 是否可能改变源文档字体用字
func (e *Editor) hasPageOrContentChanges() bool {
	if e.source == nil {
		return len(e.pages) != 0
	}
	if e.source.mayShrinkResources || len(e.removedPages) != 0 || len(e.pages) != len(e.source.pages) || len(e.source.appendOnlyFiles) != 0 {
		return true
	}
	if e.source.reader != nil {
		for name, data := range e.source.reader.files {
			clean := cleanPackagePath(name)
			if initial, ok := e.source.initialFiles[clean]; !ok || !sameByteSlice(initial, data) {
				return true
			}
		}
	}
	for _, page := range e.pages {
		orig := e.source.pages[page.ID]
		if orig == nil {
			return true
		}
		if orig.original != nil && (orig.repaired || !sourcePageUntouched(page, orig)) {
			return true
		}
	}
	for _, resource := range e.resources {
		if resource.definition() != "" || resource.font == nil && resource.image == nil && resource.space == nil && len(resource.data) != 0 {
			return true
		}
	}
	return false
}

// readerProtectedChecker 构造按需缓存的签名与历史版本保护路径判定器
// 入参: ctx 取消Context, reader 目标阅读器
// 返回: func(string) (bool, error) 路径是否受保护判定函数
func readerProtectedChecker(ctx context.Context, reader *Reader) func(string) (bool, error) {
	var protectedFiles map[string]bool
	var versionProtected map[string]bool
	checked := false
	safe := true
	return func(name string) (bool, error) {
		if !checked {
			checked = true
			var err error
			protectedFiles, err = reader.signatureReferenceFiles(ctx, -1)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				safe = false
				return true, nil
			}
			if reader.packageVersioned() {
				versionProtected, err = reader.versionPreservedFiles(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					safe = false
					return true, nil
				}
			}
		}
		if !safe {
			return true, nil
		}
		clean := cleanPackagePath(name)
		resolved := reader.resolvePackagePath(name)
		return protectedFiles[clean] || protectedFiles[resolved] || versionProtected[clean] || versionProtected[resolved], nil
	}
}

// retainMaterializedFonts 在重建快照后安全迁移已物化及升级字体，受保护或已被替换的升级字体不保留旧完整缓存
// 入参: ctx 取消Context, source 修改前的编辑状态
// 返回: bool 是否存在已物化内嵌字体, error 读取或取消错误
func (e *Editor) retainMaterializedFonts(ctx context.Context, source *Editor) (bool, error) {
	if e.source == nil || e.source.reader == nil || source == nil {
		return false, ctx.Err()
	}
	reader := e.source.reader
	readerFileNames := reader.ensureFileNames()
	var sourceFileNames map[string]bool
	if source.source != nil && source.source.reader != nil {
		sourceFileNames = source.source.reader.ensureFileNames()
	}
	checkProtected := readerProtectedChecker(ctx, reader)
	hasMaterialized := false
	for _, resource := range source.resources {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if resource.font == nil || resource.font.FontFile == "" || !readerFileNames[resource.name] {
			continue
		}
		resID := editorResourceID(resource.font.ID)
		if slices.ContainsFunc(e.resources, func(item editorResource) bool {
			return item.font != nil && editorResourceID(item.font.ID) == resID
		}) {
			continue
		}
		var data []byte
		upgraded := false
		materialized := false
		if resource.upgradedSource && len(resource.data) != 0 {
			def, defErr := reader.embeddedFontDefinition(resource.font.ID)
			if defErr != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				continue
			}
			if def == nil || def.FontFile == "" {
				continue
			}
			defPath := reader.resolvePackagePath(reader.ResPath(def.FontFile))
			resPath := reader.resolvePackagePath(resource.name)
			if defPath != resPath {
				continue
			}
			isProtected, protErr := checkProtected(resPath)
			if protErr != nil {
				return false, protErr
			}
			if isProtected {
				continue
			}
			curData, readErr := reader.readFileViewContext(ctx, resPath)
			if readErr != nil {
				return false, readErr
			}
			stillOriginal := false
			unchanged := bytes.Equal(curData, resource.data) || resource.subset != nil && len(resource.subset.data) != 0 && bytes.Equal(curData, resource.subset.data)
			if !unchanged && sourceFileNames[resource.name] {
				if origData, origErr := source.source.reader.readFileViewContext(ctx, resource.name); origErr == nil && bytes.Equal(curData, origData) {
					unchanged = true
					stillOriginal = true
				}
			}
			if !unchanged {
				continue
			}
			data = resource.data
			upgraded = true
			materialized = !stillOriginal
		} else {
			var readErr error
			data, readErr = reader.readFileViewContext(ctx, resource.name)
			if readErr != nil {
				return false, readErr
			}
			if len(resource.data) != 0 && !bytes.Equal(data, resource.data) {
				continue
			}
			materialized = true
		}
		if materialized {
			hasMaterialized = true
		}
		cloned := editorResource{name: resource.name, data: data, font: cloneEditorData(resource.font), subset: resource.subset, upgradedSource: upgraded}
		if source.source == nil || !sourceFileNames[resource.name] || resource.drawSource == editorSessionNewFontMark {
			cloned.drawSource = editorSessionNewFontMark
		}
		e.resources = append(e.resources, cloned)
		e.recordFontResource(cloned.font)
		if parsed := source.fonts[resource.font.ID]; parsed != nil && bytes.Equal(parsed.Data, data) {
			e.fonts[resource.font.ID] = parsed
		}
		if upgraded || len(resource.data) != 0 && bytes.Equal(data, resource.data) {
			for key, id := range source.resourceID {
				if id == resource.font.ID {
					if e.resourceID == nil {
						e.resourceID = make(map[editorResourceKey]string)
					}
					if _, exists := e.resourceID[key]; !exists {
						e.resourceID[key] = id
					}
				}
			}
			if source.fontRegistration.id == resource.font.ID {
				e.fontRegistration = source.fontRegistration
			}
		}
	}
	return hasMaterialized, ctx.Err()
}

// fontUsage 获取规范化资源标识对应的字体用字记录
// 入参: id 字体资源标识
// 返回: *editorFontUsage 用字记录
func (r *editorResourceRefs) fontUsage(id string) *editorFontUsage {
	if r.fonts == nil {
		r.fonts = make(map[string]*editorFontUsage)
	}
	id = editorResourceID(id)
	if r.fonts[id] == nil {
		r.fonts[id] = newEditorFontUsage()
	}
	return r.fonts[id]
}

// markReferenceFilesUnsafe 将扫描引用中以非版本或资源定义方式引用的字体文件路径标记为不安全
// 入参: usage 字体路径用字表, references 扫描引用集合, resolve 路径归一化函数
func markReferenceFilesUnsafe(usage map[string]*editorFontUsage, references map[string]*editorResourceRefs, resolve func(string) string) {
	markUnsafe := func(name string) {
		if resolve != nil {
			if font := usage[resolve(name)]; font != nil {
				font.unsafe = true
			}
		}
		if font := usage[name]; font != nil {
			font.unsafe = true
		}
	}
	for _, source := range references {
		for name := range source.files {
			if !source.versions[name] {
				markUnsafe(name)
			}
		}
		for _, definition := range source.definitions {
			for name := range definition.files {
				markUnsafe(name)
			}
		}
	}
}

// subsetFonts 仅解析实际引用的新增字体，合并用字后裁剪保存结果，保留完整编辑字体
// 入参: progress 保存进度回调
// 返回: map[string][]byte 包内字体子集, error 错误信息
func (e *Editor) subsetFonts(progress editorProgress) (map[string][]byte, error) {
	result, err := e.subsetNewFonts(progress)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	source, err := e.subsetSnapshotFonts(ctx, progress.withContext(ctx))
	if err != nil {
		return nil, err
	}
	if result == nil {
		return source, nil
	}
	maps.Copy(result, source)
	return result, nil
}

// subsetSnapshotFonts 在写出时扫描快照中新增及升级字体的完整包引用，不改动既有未升级字体
// 入参: ctx 取消Context, progress 写出进度
// 返回: map[string][]byte 新增及升级字体的安全子集, error 扫描或裁剪错误
func (e *Editor) subsetSnapshotFonts(ctx context.Context, progress editorProgress) (map[string][]byte, error) {
	if e.source == nil || e.backends.FontResources == nil {
		return nil, ctx.Err()
	}
	hasContentChanges := e.hasPageOrContentChanges()
	sourceFileNames := e.source.reader.ensureFileNames()
	candidates := make(map[string]int)
	for i, resource := range e.resources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if resource.font != nil && resource.font.FontFile != "" && sourceFileNames[resource.name] {
			if resource.upgradedSource && !hasContentChanges {
				continue
			}
			if resource.font.Charset != "" && !strings.EqualFold(resource.font.Charset, "unicode") {
				continue
			}
			candidates[resource.name] = i
		}
	}
	if len(candidates) == 0 {
		return nil, ctx.Err()
	}
	view, viewRetired, err := e.readerWithOptions(ctx, progress, false)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	isProtected := readerProtectedChecker(ctx, view)
	for name := range candidates {
		protected, protErr := isProtected(name)
		if protErr != nil {
			return nil, protErr
		}
		if protected {
			delete(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return nil, ctx.Err()
	}
	retired := maps.Clone(e.source.retiredAttachments)
	if len(viewRetired) != 0 {
		if retired == nil {
			retired = make(map[string]bool, len(viewRetired))
		}
		maps.Copy(retired, viewRetired)
	}
	read := func(name string) ([]byte, error) { return view.readFileViewContext(ctx, name) }
	refs, resources, references, safe, err := scanEditorResourceFiles(ctx, view, view.files, nil, maps.Clone(view.ensureFileNames()), retired, progress, true, nil)
	if err != nil {
		return nil, err
	}
	var usage map[string]*editorFontUsage
	if safe {
		scoped, err := resourceReferenceScopes(ctx, refs.documents, resources, references, "")
		if err != nil {
			return nil, err
		}
		if scoped != nil {
			usage, err = resourceFontUsageWithResolver(ctx, resources, scoped, read, view.resolvePackagePath)
			if err != nil {
				return nil, err
			}
			markReferenceFilesUnsafe(usage, references, view.resolvePackagePath)
		}
	}
	if usage == nil {
		for name, resIndex := range candidates {
			if e.resources[resIndex].drawSource != editorSessionNewFontMark || e.resources[resIndex].upgradedSource {
				delete(candidates, name)
			}
		}
		if len(candidates) == 0 {
			return nil, ctx.Err()
		}
		usage, err = e.sessionNewFontUsage(ctx, view, read)
		if err != nil || usage == nil {
			return nil, err
		}
	}
	type snapshotFontTask struct {
		name      string
		resIndex  int
		data      []byte
		parsed    *FontResource
		hasCached bool
		usage     *editorFontUsage
		preserve  bool
		prev      *editorFontSubset
		next      *editorFontSubset
		changed   bool
		openErr   error
		subsetErr error
	}
	orderedNames := slices.Sorted(maps.Keys(candidates))
	tasks := make([]snapshotFontTask, 0, len(orderedNames))
	for i, name := range orderedNames {
		if err := progress.report("fonts", i, len(candidates)); err != nil {
			return nil, err
		}
		font := usage[name]
		if font == nil {
			font = usage[view.resolvePackagePath(name)]
		}
		if font == nil || font.unsafe || len(font.chars)+len(font.glyphs) == 0 {
			continue
		}
		resIndex := candidates[name]
		resource := &e.resources[resIndex]
		var data []byte
		if len(resource.data) != 0 && resource.drawSource == editorSessionNewFontMark {
			data = resource.data
		} else {
			data, err = read(name)
			if err != nil {
				return nil, err
			}
		}
		if bytes.HasPrefix(data, []byte("ttcf")) {
			continue
		}
		cached := e.fonts[resource.font.ID]
		var parsed *FontResource
		if cached != nil && bytes.Equal(cached.Data, data) {
			parsed = cached
		}
		tasks = append(tasks, snapshotFontTask{
			name:      name,
			resIndex:  resIndex,
			data:      data,
			parsed:    parsed,
			hasCached: cached != nil,
			usage:     font,
			preserve:  len(font.glyphs) != 0,
			prev:      resource.subset,
		})
	}
	if len(tasks) > 0 {
		err := runFontSubsetTasks(ctx, len(tasks), func(taskCtx context.Context, index int) error {
			task := &tasks[index]
			if task.parsed == nil {
				parsed, openErr := e.backends.FontResources.OpenFontResource(FontFile{Data: task.data}, 0)
				if openErr != nil {
					if ctxErr := taskCtx.Err(); ctxErr != nil {
						return ctxErr
					}
					if task.hasCached {
						task.openErr = openErr
						return openErr
					}
					return nil
				}
				task.parsed = parsed
			}
			if !task.parsed.CanSubset {
				return nil
			}
			next, changed, subsetErr := computeEditorFontSubset(taskCtx, e.backends.FontResources, task.data, task.parsed, task.usage, task.preserve, false, task.prev)
			if subsetErr != nil {
				task.subsetErr = subsetErr
				return subsetErr
			}
			task.next, task.changed = next, changed
			return nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			for i := range tasks {
				if tasks[i].openErr != nil {
					return nil, tasks[i].openErr
				}
				if tasks[i].subsetErr != nil {
					return nil, tasks[i].subsetErr
				}
			}
			return nil, err
		}
	}
	result := make(map[string][]byte)
	for i := range tasks {
		task := &tasks[i]
		if task.parsed == nil || !task.parsed.CanSubset {
			continue
		}
		resource := &e.resources[task.resIndex]
		if task.changed {
			resource.subset = task.next
		}
		if resource.subset != nil && len(resource.subset.data) > 0 {
			result[task.name] = resource.subset.data
		}
	}
	return result, progress.report("fonts", len(candidates), len(candidates))
}

// sessionNewFontUsage 在原包扩展或未知标引阻碍全包扫描时按当前文档页面、模板、批注与资源收集会话新增字体用字
// 入参: ctx 取消Context, view 当前输出快照, read 文件读取回调
// 返回: map[string]*editorFontUsage 字体路径用字表，遇到未知页面结构时返回nil, error 读取或取消错误
func (e *Editor) sessionNewFontUsage(ctx context.Context, view *Reader, read func(string) ([]byte, error)) (map[string]*editorFontUsage, error) {
	doc, err := view.docContext(ctx)
	if err != nil {
		return nil, err
	}
	docRefs := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage), definedIDs: make(map[string]int)}
	collectActionReferences(doc.Actions, docRefs.ids)
	normalizeResourceReferences(docRefs.ids)
	var queue []string
	queued := make(map[string]bool)
	enqueue := func(target string) {
		clean := view.resolvePackagePath(target)
		if clean == "" || clean == "." || queued[clean] {
			return
		}
		queued[clean] = true
		queue = append(queue, clean)
	}
	for _, loc := range doc.CommonData.PublicRes {
		enqueue(view.ResPath(loc))
	}
	for _, loc := range doc.CommonData.DocumentRes {
		enqueue(view.ResPath(loc))
	}
	for _, tpl := range doc.CommonData.TemplatePage {
		enqueue(view.ResPath(tpl.BaseLoc))
	}
	for _, page := range doc.Pages.Page {
		enqueue(view.ResPath(page.BaseLoc))
	}
	if doc.Annotations != "" {
		annotsPath := cleanPackagePath(view.ResPath(doc.Annotations))
		if annotsPath != "" && annotsPath != "." {
			annotsData, err := read(annotsPath)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !errors.Is(err, os.ErrNotExist) {
					return nil, nil
				}
			} else {
				annotsRoot, err := parseEditorXMLContext(ctx, annotsData)
				if err != nil {
					return nil, ctx.Err()
				}
				enqueueAnnot := func(loc string) {
					if loc == "" {
						return
					}
					target := view.resolvePackagePath(resolveResourcePath(annotsPath, "", loc))
					if target != "" && target != "." && view.hasPackageFile(target) {
						enqueue(target)
					}
				}
				for _, node := range annotsRoot.children {
					if !node.matchesOFD("Page") {
						continue
					}
					enqueueAnnot(strings.TrimSpace(node.attr("FileLoc")))
					for _, child := range node.children {
						if child.matchesOFD("FileLoc") && len(child.children) == 0 {
							enqueueAnnot(strings.TrimSpace(editorImportText(annotsData, child)))
						}
					}
				}
			}
		}
	}
	var resources []string
	for position := 0; position < len(queue); position++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := queue[position]
		input, err := view.openFile(name)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, nil
		}
		local := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
		resource, safe := local.scanContext(ctx, input, name)
		_ = input.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !safe {
			return nil, nil
		}
		docRefs.merge(local)
		if resource {
			resources = append(resources, name)
		}
		for _, target := range slices.Sorted(maps.Keys(local.roles)) {
			if local.roles[target]&packageReferenceXML != 0 {
				enqueue(target)
			}
		}
	}
	for id, count := range docRefs.definedIDs {
		if count > 1 {
			docRefs.fontUsage(id).unsafe = true
		}
	}
	scoped := make(map[string]*editorResourceRefs, len(resources))
	for _, resPath := range resources {
		scoped[resPath] = docRefs
	}
	usage, err := resourceFontUsageWithResolver(ctx, resources, scoped, read, view.resolvePackagePath)
	if err != nil {
		return nil, err
	}
	for name := range docRefs.files {
		if !docRefs.versions[name] {
			if font := usage[view.resolvePackagePath(name)]; font != nil {
				font.unsafe = true
			}
			if font := usage[name]; font != nil {
				font.unsafe = true
			}
		}
	}
	return usage, ctx.Err()
}

// subsetNewFonts 解析尚未物化为源资源的新增字体，保持编辑字体完整
// 入参: progress 写出进度
// 返回: map[string][]byte 包内字体子集, error 读取或裁剪错误
func (e *Editor) subsetNewFonts(progress editorProgress) (map[string][]byte, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	progress = progress.withContext(ctx)
	if e.backends.FontResources == nil {
		return nil, nil
	}
	if err := progress.report("fonts", 0, 0); err != nil {
		return nil, err
	}
	var sourceFileNames map[string]bool
	if e.source != nil && e.source.reader != nil {
		sourceFileNames = e.source.reader.ensureFileNames()
	}
	if !slices.ContainsFunc(e.resources, func(resource editorResource) bool {
		return resource.font != nil && resource.font.FontFile != "" && resource.name != "" && len(resource.data) > 0 && !sourceFileNames[resource.name]
	}) {
		return nil, nil
	}
	fonts, _, _, files, _, err := e.usedResources(ctx)
	if err != nil {
		return nil, err
	}
	total := len(fonts) + len(e.pages) + 2*len(e.resources)
	used := make(map[string]*editorFontUsage)
	mapped := make(map[string]bool)
	e.writeGlyphRemaps = nil
	for i, resource := range fonts {
		if err := progress.report("fonts", i, total); err != nil {
			return nil, err
		}
		if resource.font.FontFile == "" || resource.name == "" || len(resource.data) == 0 || sourceFileNames[resource.name] {
			continue
		}
		if resource.font.Charset != "" && !strings.EqualFold(resource.font.Charset, "unicode") {
			continue
		}
		if bytes.HasPrefix(resource.data, []byte("ttcf")) {
			continue
		}
		resourceFont := e.fonts[resource.font.ID]
		if resourceFont == nil {
			var err error
			resourceFont, err = e.backends.FontResources.OpenFontResource(FontFile{Data: resource.data}, 0)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			e.fonts[resource.font.ID] = resourceFont
		}
		if resourceFont.CanSubset {
			used[resource.font.ID] = newEditorFontUsage()
		}
	}
	if len(used) == 0 {
		for i := range e.resources {
			if sourceFileNames[e.resources[i].name] {
				continue
			}
			e.resources[i].subset = nil
		}
		return nil, progress.report("fonts", total, total)
	}
	refs := editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool)}
	scan := func(data []byte, name string) (bool, error) {
		_, safe := refs.scanContext(ctx, bytes.NewReader(data), name)
		return safe, ctx.Err()
	}
	nested := false
	for _, resource := range e.resources {
		if resource.draw != nil {
			nested = true
			break
		}
	}
	if e.source != nil {
		for _, name := range e.annotationFiles() {
			if data, changed := e.source.reader.files[name]; changed {
				nested = true
				if safe, err := scan(data, name); err != nil || !safe {
					return nil, err
				}
			}
		}
	}
	usedPrecollect := false
	if !nested && e.source == nil && len(e.origins) == 0 && e.precollectedFontValid && e.precollectedFontRevision == e.revision {
		allCovered := true
		for fontID := range used {
			if e.precollectedFontUsage[fontID] == nil {
				allCovered = false
				break
			}
		}
		if allCovered {
			for fontID := range used {
				used[fontID] = e.precollectedFontUsage[fontID]
				if e.precollectedFontMapped[fontID] {
					mapped[fontID] = true
				}
			}
			usedPrecollect = true
		}
	}
	if !usedPrecollect {
		collector := editorMemoryFontCollector{editor: e, ctx: ctx, used: used, mapped: mapped}
		for i, page := range e.pages {
			if err := progress.report("fonts", len(fonts)+i, total); err != nil {
				return nil, err
			}
			for _, layer := range page.Content.Layer {
				for _, object := range layer.Objects {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if editorObjectFontScan(object) {
						origin := e.objectOrigin(editorObjectID(object))
						if origin == nil {
							collector.hasResourceRef = false
							if collectErr := collector.collectObject(object); collectErr != nil {
								return nil, collectErr
							}
							if collector.hasResourceRef {
								nested = true
							}
							continue
						}
						nested = true
						data, err := editorXMLObject(origin.data, origin.node, origin.object, object)
						if err == nil {
							data, err = editorXMLStandalone(data, origin.node)
						}
						if err != nil {
							return nil, err
						}
						if safe, err := scan(data, "Page.xml"); err != nil || !safe {
							return nil, err
						}
						continue
					}
					if object.Type != "TextObject" && object.Type != "Text" {
						continue
					}
					if err := e.collectTextFontUsagePtr(ctx, object.TextObject, used, mapped); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if nested {
		for i, resource := range e.resources {
			if resource.definition() == "" || !files[resource.name] {
				continue
			}
			if err := progress.report("fonts", len(fonts)+len(e.pages)+i, total); err != nil {
				return nil, err
			}
			if resource.usage.matches(resource.name, resource.data) {
				refs.merge(resource.usage.refs)
			} else if safe, err := scan(resource.data, resource.name); err != nil || !safe {
				return nil, err
			}
		}
		for id, usage := range refs.fonts {
			collected := used[id]
			if usage.unsafe {
				delete(used, id)
			} else if collected != nil {
				collected.merge(usage, false)
				if len(usage.glyphs) != 0 {
					mapped[id] = true
				}
			}
		}
	}
	type newFontTask struct {
		resIndex   int
		data       []byte
		parsed     *FontResource
		usage      *editorFontUsage
		preserve   bool
		allowRemap bool
		prev       *editorFontSubset
		next       *editorFontSubset
		changed    bool
		err        error
	}
	_, ownedTemplateFiles := e.usedOwnedTemplates()
	canRemapDoc := e.source == nil && len(e.origins) == 0 && !nested && len(ownedTemplateFiles) == 0
	tasks := make([]newFontTask, 0, len(used))
	for i := range e.resources {
		if err := progress.report("fonts", len(fonts)+len(e.pages)+len(e.resources)+i, total); err != nil {
			return nil, err
		}
		resource := &e.resources[i]
		if resource.font == nil || resource.name == "" || len(resource.data) == 0 || sourceFileNames[resource.name] {
			continue
		}
		usage := used[resource.font.ID]
		if usage == nil || len(usage.chars) == 0 && len(usage.glyphs) == 0 {
			resource.subset = nil
			continue
		}
		allowRemap := canRemapDoc && mapped[resource.font.ID] && !usage.hasIndex
		tasks = append(tasks, newFontTask{
			resIndex:   i,
			data:       resource.data,
			parsed:     e.fonts[resource.font.ID],
			usage:      usage,
			preserve:   mapped[resource.font.ID],
			allowRemap: allowRemap,
			prev:       resource.subset,
		})
	}
	if len(tasks) > 0 {
		err := runFontSubsetTasks(ctx, len(tasks), func(taskCtx context.Context, index int) error {
			task := &tasks[index]
			next, changed, subsetErr := computeEditorFontSubset(taskCtx, e.backends.FontResources, task.data, task.parsed, task.usage, task.preserve, task.allowRemap, task.prev)
			if subsetErr != nil {
				task.err = subsetErr
				return subsetErr
			}
			task.next, task.changed = next, changed
			return nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			for i := range tasks {
				if tasks[i].err != nil {
					return nil, fmt.Errorf("subset font %s: %w", e.resources[tasks[i].resIndex].font.FontName, tasks[i].err)
				}
			}
			return nil, err
		}
	}
	result := make(map[string][]byte)
	for i := range tasks {
		task := &tasks[i]
		resource := &e.resources[task.resIndex]
		if task.changed {
			resource.subset = task.next
		}
		if resource.subset != nil && len(resource.subset.data) > 0 {
			result[resource.name] = resource.subset.data
			if len(resource.subset.remap) > 0 {
				if e.writeGlyphRemaps == nil {
					e.writeGlyphRemaps = make(map[string]map[uint16]uint16)
				}
				e.writeGlyphRemaps[editorResourceID(resource.font.ID)] = resource.subset.remap
			}
		}
	}
	if err := progress.report("fonts", total, total); err != nil {
		return nil, err
	}
	return result, nil
}

// collectObject 遍历单个内存图形对象及其嵌套裁剪与图案
// 入参: object 图形对象
// 返回: error 取消错误
func (c *editorMemoryFontCollector) collectObject(object GraphicObject) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	switch object.Type {
	case "TextObject", "Text":
		if object.TextObject.DrawParam != "" {
			c.hasResourceRef = true
		}
		return c.collectText(object.TextObject)
	case "PathObject", "Path":
		if object.PathObject.DrawParam != "" {
			c.hasResourceRef = true
		}
		if err := c.collectClips(object.PathObject.Clips); err != nil {
			return err
		}
		if err := c.collectColor(object.PathObject.FillColor); err != nil {
			return err
		}
		return c.collectColor((*FillColor)(object.PathObject.StrokeColor))
	case "ImageObject":
		if object.ImageObject.DrawParam != "" {
			c.hasResourceRef = true
		}
		if err := c.collectClips(object.ImageObject.Clips); err != nil {
			return err
		}
		if object.ImageObject.Border != nil {
			return c.collectColor((*FillColor)(object.ImageObject.Border.BorderColor))
		}
	case "CompositeObject":
		if object.CompositeObject.ResourceID != "" || object.CompositeObject.DrawParam != "" {
			c.hasResourceRef = true
		}
		return c.collectClips(object.CompositeObject.Clips)
	}
	return nil
}

// collectText 遍历文字对象及其裁剪、填充色和字符字形映射
// 入参: obj 文字对象指针
// 返回: error 取消错误
func (c *editorMemoryFontCollector) collectText(obj *TextObject) error {
	if err := c.collectClips(obj.Clips); err != nil {
		return err
	}
	if err := c.collectColor(obj.FillColor); err != nil {
		return err
	}
	if err := c.collectColor((*FillColor)(obj.StrokeColor)); err != nil {
		return err
	}
	return c.editor.collectTextFontUsagePtr(c.ctx, obj, c.used, c.mapped)
}

// collectClips 遍历裁剪集合内的路径与文字裁剪区域
// 入参: clips 裁剪集合
// 返回: error 取消错误
func (c *editorMemoryFontCollector) collectClips(clips *Clips) error {
	if clips == nil {
		return nil
	}
	for i := range clips.Clip {
		areas := clips.Clip[i].Area
		for j := range areas {
			area := &areas[j]
			if area.DrawParam != "" {
				c.hasResourceRef = true
			}
			for k := range area.Path {
				p := &area.Path[k]
				if p.DrawParam != "" {
					c.hasResourceRef = true
				}
				if err := c.collectClips(p.Clips); err != nil {
					return err
				}
				if err := c.collectColor(p.FillColor); err != nil {
					return err
				}
				if err := c.collectColor((*FillColor)(p.StrokeColor)); err != nil {
					return err
				}
			}
			for k := range area.Text {
				t := &area.Text[k]
				if t.DrawParam != "" {
					c.hasResourceRef = true
				}
				if err := c.collectText(t); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// collectColor 遍历图案填充单元格内的子图形对象
// 入参: color 填充或描边色
// 返回: error 取消错误
func (c *editorMemoryFontCollector) collectColor(color *FillColor) error {
	if color == nil || color.Pattern == nil {
		return nil
	}
	for sub := range color.Pattern.CellContent.objects() {
		if err := c.collectObject(sub); err != nil {
			return err
		}
	}
	return nil
}

// collectMemoryObjectFontUsage 直接递归遍历无外部原文的自产图元树收集字体用字，消除逐图元XML序列化与解析
// 入参: ctx 取消Context, object 图形对象, used 新增字体用字表, mapped 显式字形映射标记
// 返回: bool 是否包含外部复合资源引用, error 取消错误
func (e *Editor) collectMemoryObjectFontUsage(ctx context.Context, object GraphicObject, used map[string]*editorFontUsage, mapped map[string]bool) (bool, error) {
	collector := editorMemoryFontCollector{editor: e, ctx: ctx, used: used, mapped: mapped}
	if err := collector.collectObject(object); err != nil {
		return false, err
	}
	return collector.hasResourceRef, nil
}

// collectTextFontUsage 收集文字图元的字符与显式字形编号，支持索引编码及逗号或空白分隔字形列表，异常时放弃该字体裁剪
// 入参: ctx 取消Context, obj 文字对象, used 新增字体用字表, mapped 显式字形映射标记
// 返回: error 取消错误
func (e *Editor) collectTextFontUsage(ctx context.Context, obj TextObject, used map[string]*editorFontUsage, mapped map[string]bool) error {
	return e.collectTextFontUsagePtr(ctx, &obj, used, mapped)
}

// collectTextFontUsagePtr 按指针零拷贝收集文字图元的字符与显式字形编号，异常时放弃该字体裁剪
// 入参: ctx 取消Context, obj 文字对象指针, used 新增字体用字表, mapped 显式字形映射标记
// 返回: error 取消错误
func (e *Editor) collectTextFontUsagePtr(ctx context.Context, obj *TextObject, used map[string]*editorFontUsage, mapped map[string]bool) error {
	fontID := editorResourceID(obj.Font)
	if fontID == "" {
		fontID = obj.Font
	}
	usage := used[fontID]
	if usage == nil {
		return nil
	}
	for i := range obj.TextCode {
		code := &obj.TextCode[i]
		if code.Index != "" {
			mapped[fontID] = true
			usage.hasIndex = true
			if err := usage.index(ctx, code.Index); err != nil {
				return err
			}
			if usage.unsafe {
				delete(used, fontID)
				return nil
			}
		}
		if err := usage.text(ctx, "TextCode", code.Value); err != nil {
			return err
		}
	}
	for i := range obj.CGTransform {
		mapped[fontID] = true
		if err := usage.text(ctx, "Glyphs", obj.CGTransform[i].Glyphs); err != nil {
			return err
		}
		if usage.unsafe {
			delete(used, fontID)
			return nil
		}
	}
	return nil
}

// remapCGTransformGlyphs 按紧凑子集GID重映射表替换CGTransform.Glyphs中的字形编号，保持数量与顺序不变
// 入参: raw 原始字形编号列表, remap 原GID到新GID映射表
// 返回: string 重映射后的空格分隔字形编号序列
func remapCGTransformGlyphs(raw string, remap map[uint16]uint16) string {
	if raw == "" || len(remap) == 0 {
		return raw
	}
	var out strings.Builder
	out.Grow(len(raw))
	first := true
	var numBuf [8]byte
	for pos := 0; pos < len(raw); {
		tok, next := nextField(raw, pos, true)
		pos = next
		if tok == "" {
			break
		}
		v, ok := parseUint16Decimal(tok)
		if !ok {
			return raw
		}
		mapped, ok := remap[v]
		if !ok {
			return raw
		}
		if !first {
			out.WriteByte(' ')
		}
		first = false
		out.Write(strconv.AppendUint(numBuf[:0], uint64(mapped), 10))
	}
	if first {
		return raw
	}
	return out.String()
}
