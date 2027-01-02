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
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	"io"
	"io/fs"
	"math"
	"net/url"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/ofdgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// 表格默认边框、预览解码上限与导出图像元数据常量
const (
	// defaultTableBorderWidthMM 表格默认边框线宽（毫米）
	defaultTableBorderWidthMM = 0.352778
	// defaultTableBorderRGB 表格默认边框OFD RGB分量
	defaultTableBorderRGB = "139 154 162"
	// defaultTableBorderHex 表格默认边框十六进制色值
	defaultTableBorderHex = "#8b9aa2"
	// maxInspectImageAddressableBytes 预览图像解码允许的最大可寻址字节数，防止整数乘法溢出
	maxInspectImageAddressableBytes = int64(int(^uint(0) >> 1))
	// webuiCreator 标识本程序导出的图像文件
	webuiCreator = "xiaoqidun/ofdgo"
	// webuiXMPNamespace 表示XMP元数据命名空间
	webuiXMPNamespace = "http://ns.adobe.com/xap/1.0/"
	// webuiCreatorXMP 记录导出图像文件的制作软件
	webuiCreatorXMP = `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description rdf:about="" xmlns:xmp="` + webuiXMPNamespace + `"><xmp:CreatorTool>` + webuiCreator + `</xmp:CreatorTool></rdf:Description></rdf:RDF>`
)

// inspectPNGEncoder、webuiPNGTextChunks与webuiJPEGExtraSegments为包级复用编码器与预计算元数据
var (
	inspectPNGEncoder      = gfxgo.NewPNGEncoder()
	webuiPNGTextChunks     = []gfxgo.PNGTextChunk{{Keyword: "Software", Text: webuiCreator}}
	webuiJPEGExtraSegments = [][]byte{buildWebUIJPEGXMPSegment()}
)

// rawTableBorderSide 表示浏览器传入的单边边框配置
type rawTableBorderSide struct {
	Style ofdgo.TableBorderStyle `json:"style"`
	Width float64                `json:"width"`
	Color string                 `json:"color"`
}

// headerFooterActionInfo 携带文档编辑状态与页眉页脚规则列表及应用结果
type headerFooterActionInfo struct {
	editorInfo
	RuleID         string                         `json:"ruleID,omitempty"`
	AppliedPages   int                            `json:"appliedPages,omitempty"`
	NextBates      int                            `json:"nextBates,omitempty"`
	Rules          []ofdgo.HeaderFooterRule       `json:"rules"`
	ManagedObjects map[string]map[string][]string `json:"managedObjects,omitempty"`
}

// flowContentActionInfo 携带文档编辑状态、流式排版统计结果、新增字体映射与新创建对象选区
type flowContentActionInfo struct {
	editorInfo
	Flow        ofdgo.FlowResult  `json:"flow"`
	AddedFonts  map[string]string `json:"addedFonts,omitempty"`
	SelectedIDs []string          `json:"selectedIDs,omitempty"`
}

// pathExtraStyle 描述图形插入与样式更新时的可选透明度及线性/径向渐变扩展参数
type pathExtraStyle struct {
	Opacity        *float64        `json:"opacity"`
	Alpha          *int            `json:"alpha"`
	FillGradient   *ofdgo.Gradient `json:"fillGradient"`
	StrokeGradient *ofdgo.Gradient `json:"strokeGradient"`
}

// liteTemplateObject 保存按模板绘制顺序递归展开后的图元及其容器位置元数据
type liteTemplateObject struct {
	object    ofdgo.GraphicObject
	position  int
	count     int
	container string
}

// pageObjectsFilter 描述ofdgoPageObjects的可选类别过滤、父容器展开与分页裁剪参数
type pageObjectsFilter struct {
	active   bool
	kinds    map[string]bool
	parentID string
	offset   int
	limit    int
}

// imageBudgetResult 保存按目标字节预算编码后的图像字节、实际尺寸、质量与压缩标记
type imageBudgetResult struct {
	Data       []byte
	MIME       string
	Label      string
	Width      int
	Height     int
	Quality    int
	Compressed bool
}

// readOnlyCompositeTag 保存只读态从自定义标引识别出的复合对象语义摘要
type readOnlyCompositeTag struct {
	kind    string
	rows    int
	cols    int
	bcKind  string
	content string
	text    string
	size    float64
}

// liteRichTextMeta 保存轻量对象列表中富文本复合对象的纯文本摘要与首个有效字号
type liteRichTextMeta struct {
	text string
	size float64
}

// readOnlyParentMember 保存只读态按父容器路径展开的直接成员及其累积变换矩阵
type readOnlyParentMember struct {
	object       ofdgo.GraphicObject
	parentMatrix ofdgo.Matrix
}

// webuiBoxString 将矩形格式化为无科学计数法的OFD边界字符串
// 入参: box 矩形范围
// 返回: string 边界文本
func webuiBoxString(box ofdgo.Box) string {
	format := func(v float64) string {
		if math.Abs(v) < 1e-9 {
			return "0"
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return format(box.X) + " " + format(box.Y) + " " + format(box.W) + " " + format(box.H)
}

// sameWebUIObjectID 按去前导零数字归一化比较对象标识是否等价
// 入参: a, b 待比较标识
// 返回: bool 是否等价
func sameWebUIObjectID(a, b string) bool {
	na, nb := strings.TrimSpace(a), strings.TrimSpace(b)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	ua, errA := strconv.ParseUint(na, 10, 64)
	ub, errB := strconv.ParseUint(nb, 10, 64)
	return errA == nil && errB == nil && ua == ub
}

// findPageImageResourceID 在图层对象列表中按归一化标识查找匹配图片对象的资源标识
// 入参: objects 图形对象列表, targetID 目标图片对象标识
// 返回: string 图片资源标识，未找到时为空
func findPageImageResourceID(objects []ofdgo.GraphicObject, targetID string) string {
	for _, obj := range objects {
		if obj.Type == "ImageObject" && obj.ImageObject != nil && sameWebUIObjectID(obj.ImageObject.ID, targetID) {
			return strings.TrimSpace(obj.ImageObject.ResourceID)
		}
	}
	return ""
}

// newTableBorderNoneMap 创建不可见单元格边框的独立摘要映射
// 返回: map[string]any 不可见边框摘要
func newTableBorderNoneMap() map[string]any {
	return map[string]any{"visible": false, "style": string(ofdgo.TableBorderNone), "width": 0.0, "color": ""}
}

// remapFlowBlockFonts 递归将流式块、段内混排片段、嵌套列表、分节眉脚及多栏子块中的临时字体键替换为文档字体标识
// 入参: blocks 流式块切片, fontMap 临时键到字体标识映射
func remapFlowBlockFonts(blocks []ofdgo.FlowBlock, fontMap map[string]string) {
	remapRuns := func(runs []ofdgo.FlowRun) {
		for i := range runs {
			if id, ok := fontMap[strings.TrimSpace(runs[i].Font)]; ok {
				runs[i].Font = id
			}
		}
	}
	var remapNodes func([]ofdgo.FlowListNode)
	remapNodes = func(nodes []ofdgo.FlowListNode) {
		for i := range nodes {
			remapRuns(nodes[i].Runs)
			if len(nodes[i].Children) > 0 {
				remapNodes(nodes[i].Children)
			}
		}
	}
	for i := range blocks {
		if id, ok := fontMap[strings.TrimSpace(blocks[i].Font)]; ok {
			blocks[i].Font = id
		}
		remapRuns(blocks[i].Runs)
		for j := range blocks[i].RichItems {
			remapRuns(blocks[i].RichItems[j])
		}
		if len(blocks[i].Nodes) > 0 {
			remapNodes(blocks[i].Nodes)
		}
		if blocks[i].Callout != nil {
			remapRuns(blocks[i].Callout.Runs)
		}
		if blocks[i].Table != nil {
			for j := range blocks[i].Table.RichHeaders {
				remapRuns(blocks[i].Table.RichHeaders[j])
			}
			for j := range blocks[i].Table.RichRows {
				for k := range blocks[i].Table.RichRows[j] {
					remapRuns(blocks[i].Table.RichRows[j][k])
				}
			}
		}
		if blocks[i].Section != nil && blocks[i].Section.HeaderFooter != nil {
			if id, ok := fontMap[strings.TrimSpace(blocks[i].Section.HeaderFooter.Header.Font)]; ok {
				blocks[i].Section.HeaderFooter.Header.Font = id
			}
			if id, ok := fontMap[strings.TrimSpace(blocks[i].Section.HeaderFooter.Footer.Font)]; ok {
				blocks[i].Section.HeaderFooter.Footer.Font = id
			}
		}
		for j := range blocks[i].Columns {
			remapFlowBlockFonts(blocks[i].Columns[j].Blocks, fontMap)
		}
	}
}

// remapFlowBlockImages 递归将流式配图块及多栏子块中的临时图片键替换为文档图片资源标识
// 入参: blocks 流式块切片, imageMap 临时键到图片资源标识映射
func remapFlowBlockImages(blocks []ofdgo.FlowBlock, imageMap map[string]string) {
	for i := range blocks {
		if blocks[i].Image != nil {
			if id, ok := imageMap[strings.TrimSpace(blocks[i].Image.ResourceID)]; ok {
				blocks[i].Image.ResourceID = id
			}
		}
		for j := range blocks[i].Columns {
			remapFlowBlockImages(blocks[i].Columns[j].Blocks, imageMap)
		}
	}
}

// parseBrowserRGB 将浏览器十六进制色值转换为OFD RGB分量字符串
// 入参: value 浏览器十六进制颜色
// 返回: string OFD RGB分量字符串, error 颜色格式错误
func parseBrowserRGB(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if len(value) == 0 || value[0] != '#' {
		return "", fmt.Errorf("invalid RGB color %q", value)
	}
	hexStr := value[1:]
	switch len(hexStr) {
	case 3:
		hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2]})
	case 4:
		hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2], hexStr[3], hexStr[3]})
	case 6, 8:
	default:
		return "", fmt.Errorf("invalid RGB color %q", value)
	}
	rgba, err := hex.DecodeString(hexStr)
	if err != nil {
		return "", err
	}
	if len(rgba) == 4 && rgba[3] < 255 {
		return fmt.Sprintf("%d %d %d %d", rgba[0], rgba[1], rgba[2], rgba[3]), nil
	}
	return fmt.Sprintf("%d %d %d", rgba[0], rgba[1], rgba[2]), nil
}

// parsePathExtraStyle 解析以JSON对象文本传入的路径扩展样式
// 入参: raw 浏览器传入的可选扩展样式JSON字符串
// 返回: pathExtraStyle 解析结果, bool 是否消费该JSON参数槽位, bool 是否包含有效样式字段, error 格式或取值错误
func parsePathExtraStyle(raw platformValue) (pathExtraStyle, bool, bool, error) {
	trimmed := strings.TrimSpace(optionalString(raw))
	if !strings.HasPrefix(trimmed, "{") {
		return pathExtraStyle{}, false, false, nil
	}
	var out pathExtraStyle
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return pathExtraStyle{}, false, false, fmt.Errorf("invalid path extra style: %w", err)
	}
	if out.Opacity == nil && out.Alpha == nil && out.FillGradient == nil && out.StrokeGradient == nil {
		return pathExtraStyle{}, true, false, nil
	}
	if out.Opacity != nil && (math.IsNaN(*out.Opacity) || math.IsInf(*out.Opacity, 0) || *out.Opacity < 0 || *out.Opacity > 1) {
		return pathExtraStyle{}, false, false, fmt.Errorf("path opacity must be between 0 and 1")
	}
	if out.Alpha != nil && (*out.Alpha < 0 || *out.Alpha > 255) {
		return pathExtraStyle{}, false, false, fmt.Errorf("path alpha must be between 0 and 255")
	}
	if out.FillGradient != nil {
		if err := out.FillGradient.Validate(); err != nil {
			return pathExtraStyle{}, false, false, err
		}
	}
	if out.StrokeGradient != nil {
		if err := out.StrokeGradient.Validate(); err != nil {
			return pathExtraStyle{}, false, false, err
		}
	}
	return out, true, true, nil
}

// parseRawTableBorderSide 将浏览器单边边框参数转换为核心引擎结构
// 入参: raw 浏览器单边边框配置
// 返回: *ofdgo.TableBorder 核心边框配置, error 颜色或参数错误
func parseRawTableBorderSide(raw *rawTableBorderSide) (*ofdgo.TableBorder, error) {
	if raw == nil {
		return nil, nil
	}
	if raw.Style == ofdgo.TableBorderNone {
		none := ofdgo.TableBorder{Style: ofdgo.TableBorderNone}
		return &none, nil
	}
	bc, err := parseBrowserRGB(raw.Color)
	if err != nil {
		return nil, err
	}
	return &ofdgo.TableBorder{Style: raw.Style, Width: raw.Width, Color: bc}, nil
}

// tableSelectionResult 将表格编辑结果包装为选中当前表格的响应对象
// 入参: result 编辑结果, err 编辑错误, id 表格对象标识
// 返回: any 带表格选区的文档信息, error 错误信息
func tableSelectionResult(result any, err error, id string) (any, error) {
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{id}}, nil
}

// resolveCellBorderSide 解析单元格单边生效边框样式、线宽与十六进制色值
// 入参: side 单边覆盖定义, def 表格默认边框, defHex 表格默认边框十六进制色值, defSide 预计算的默认单边映射, colorHex RGB分量转十六进制颜色回调
// 返回: map[string]any 单边生效边框摘要
func resolveCellBorderSide(side *ofdgo.TableBorder, def ofdgo.TableBorder, defHex string, defSide map[string]any, colorHex func(string) string) map[string]any {
	if side == nil {
		return defSide
	}
	b := *side
	if b.Style == ofdgo.TableBorderNone {
		return newTableBorderNoneMap()
	}
	if b.Style == "" {
		b.Style = ofdgo.TableBorderSolid
	}
	w := b.Width
	if w <= 0 {
		w = def.Width
	}
	if w <= 0 {
		w = defaultTableBorderWidthMM
	}
	hexColor := defHex
	if b.Color != "" && b.Color != def.Color {
		hexColor = colorHex(b.Color)
	}
	return map[string]any{"visible": true, "style": string(b.Style), "width": w, "color": hexColor}
}

// effectiveCellBorders 返回单元格四边各自生效的边框定义与首条可见边框摘要
// 入参: cell 表格单元格, def 表格默认边框, defHex 表格默认边框十六进制色值, defSide 预计算的默认单边映射, colorHex RGB分量转十六进制颜色回调
// 返回: map[string]any 首条可见边框摘要, map[string]any 四边完整边框映射
func effectiveCellBorders(cell ofdgo.TableCell, def ofdgo.TableBorder, defHex string, defSide map[string]any, colorHex func(string) string) (map[string]any, map[string]any) {
	top := resolveCellBorderSide(cell.Borders.Top, def, defHex, defSide, colorHex)
	right := resolveCellBorderSide(cell.Borders.Right, def, defHex, defSide, colorHex)
	bottom := resolveCellBorderSide(cell.Borders.Bottom, def, defHex, defSide, colorHex)
	left := resolveCellBorderSide(cell.Borders.Left, def, defHex, defSide, colorHex)
	borders := map[string]any{"top": top, "right": right, "bottom": bottom, "left": left}
	for _, side := range [4]map[string]any{top, right, bottom, left} {
		if side["visible"] == true {
			return side, borders
		}
	}
	return newTableBorderNoneMap(), borders
}

// objectLocalPaintBox 提取用于生成渐变坐标的对象局部宽高
// 入参: obj 图形对象, fallbackBounds 备选页面包围盒
// 返回: ofdgo.Box 局部尺寸盒
func objectLocalPaintBox(obj ofdgo.GraphicObject, fallbackBounds ofdgo.Box) ofdgo.Box {
	if obj.Type == "PathObject" && obj.PathObject != nil {
		if b, err := ofdgo.ParseBox(obj.PathObject.Boundary); err == nil && b.W > 0 && b.H > 0 {
			return ofdgo.Box{W: b.W, H: b.H}
		}
	}
	if fallbackBounds.W > 0 && fallbackBounds.H > 0 {
		return ofdgo.Box{W: fallbackBounds.W, H: fallbackBounds.H}
	}
	return ofdgo.Box{W: 100, H: 100}
}

// webuiLayerOrder 返回与核心遍历一致的OFD图层绘制序号
// 入参: kind 图层类型
// 返回: int 0背景、1正文、2前景
func webuiLayerOrder(kind string) int {
	switch kind {
	case "Background":
		return 0
	case "Foreground":
		return 2
	}
	return 1
}

// webuiBoxesOverlapTarget 判断搜索命中视口框集合是否与页面物理坐标目标框相交
// 入参: boxes 搜索命中视口坐标框, pageBox 页面物理边界, target 页面物理目标框
// 返回: bool 是否相交
func webuiBoxesOverlapTarget(boxes []ofdgo.Box, pageBox, target ofdgo.Box) bool {
	if len(boxes) == 0 || target.W <= 0 || target.H <= 0 {
		return true
	}
	x0, y0, x1, y1 := target.X-2, target.Y-2, target.X+target.W+2, target.Y+target.H+2
	for _, b := range boxes {
		bx0, by0 := b.X+pageBox.X, b.Y+pageBox.Y
		bx1, by1 := bx0+b.W, by0+b.H
		if bx0 <= x1 && bx1 >= x0 && by0 <= y1 && by1 >= y0 {
			return true
		}
	}
	return false
}

// isSpecialWebUIObjectID 判断画布对象标识是否为模板、复合、注解或签章路径
// 入参: id 画布对象标识
// 返回: bool 是否为非普通顶层路径
func isSpecialWebUIObjectID(id string) bool {
	return strings.Contains(id, "/") || strings.HasPrefix(id, "template:") || strings.HasPrefix(id, "annotation:") || strings.HasPrefix(id, "signature:")
}

// injectSVGOverlayImage 在页面SVG末尾叠加未裁剪预览图片元素，保留完整页面上下文
// 入参: svg 原始页面SVG文本, pageBox 页面物理边界, matrix 视口坐标系下的单位正方形变换矩阵, href 图片资源引用名, alpha 可选不透明度0至255, multiply 是否启用正片叠底混合
// 返回: string 合成后的SVG文本
func injectSVGOverlayImage(svg string, pageBox ofdgo.Box, matrix ofdgo.Matrix, href string, alpha *int, multiply bool) string {
	v := matrix.Values()
	opacityAttr := ""
	if alpha != nil && *alpha >= 0 && *alpha < 255 {
		opacityAttr = fmt.Sprintf(` opacity="%g"`, float64(*alpha)/255)
	}
	styleAttr := ""
	if multiply {
		styleAttr = ` style="mix-blend-mode:multiply"`
	}
	node := fmt.Sprintf(`<image transform="matrix(%g %g %g %g %g %g)" width="1" height="1" preserveAspectRatio="none" href="%s"%s%s/>`, v[0], v[1], v[2], v[3], v[4], v[5], href, opacityAttr, styleAttr)
	if pos := strings.LastIndex(svg, "</svg>"); pos >= 0 {
		return svg[:pos] + node + svg[pos:]
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%gmm" height="%gmm" viewBox="0 0 %g %g">%s</svg>`, pageBox.W, pageBox.H, pageBox.W, pageBox.H, node)
}

// parseSignatureStampPath 将画布签章对象标识解析为库层ObjectPath
// 入参: value 形如signature:<sig>:<id>的画布标识
// 返回: ofdgo.ObjectPath 签章对象路径, error 格式校验错误
func parseSignatureStampPath(value string) (ofdgo.ObjectPath, error) {
	trimmed, ok := strings.CutPrefix(value, "signature:")
	if !ok {
		return ofdgo.ObjectPath{}, fmt.Errorf("invalid signature appearance path")
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) != 2 {
		return ofdgo.ObjectPath{}, fmt.Errorf("invalid signature appearance path")
	}
	signature, err := url.QueryUnescape(parts[0])
	if err != nil {
		return ofdgo.ObjectPath{}, err
	}
	id, err := url.QueryUnescape(parts[1])
	if err != nil || signature == "" || id == "" {
		return ofdgo.ObjectPath{}, fmt.Errorf("invalid signature appearance path")
	}
	return ofdgo.ObjectPath{ID: id, Signature: signature}, nil
}

// formatSignatureStampID 将签章ObjectPath格式化为前端画布签章对象标识
// 入参: path 签章对象路径
// 返回: string 画布签章标识
func formatSignatureStampID(path ofdgo.ObjectPath) string {
	return ofdgo.Stamp{ID: path.ID, SignatureID: path.Signature}.ObjectID()
}

// formatCompositeGroupID 将ObjectPath规范化为SVG对象分组data-ofd-object或data-ofd-child的属性值
// 入参: path 库层对象路径
// 返回: string 规范化画布对象标识
func formatCompositeGroupID(path ofdgo.ObjectPath) string {
	if path.Signature != "" {
		return formatSignatureStampID(path)
	}
	var b strings.Builder
	switch {
	case path.Template != "":
		b.WriteString("template:")
		b.WriteString(url.QueryEscape(path.Template))
	case path.Annotation != "":
		b.WriteString("annotation:")
		b.WriteString(path.Annotation)
	default:
		b.WriteString(path.ID)
	}
	for _, idx := range path.Children {
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(idx))
	}
	return b.String()
}

// imageObjectCropped 轻量判定图像对象是否带有裁剪路径或外接框与完整图框不一致
// 入参: img 图像对象指针
// 返回: bool 是否处于裁剪状态
func imageObjectCropped(img *ofdgo.ImageObject) bool {
	if img == nil {
		return false
	}
	if img.Clips != nil && len(img.Clips.Clip) > 0 {
		return true
	}
	boundary, err := ofdgo.ParseBox(img.Boundary)
	if err != nil {
		return false
	}
	full, err := img.ImageBounds()
	if err != nil {
		return false
	}
	return math.Abs(full.X-boundary.X) > 1e-4 || math.Abs(full.Y-boundary.Y) > 1e-4 || math.Abs(full.W-boundary.W) > 1e-4 || math.Abs(full.H-boundary.H) > 1e-4
}

// sameFlatGraphicObject 比较两份独立拷贝的图形对象在类型、标识与核心几何属性上是否对应同一图元
// 入参: a 源图元, b 待比对图元
// 返回: bool 是否匹配
func sameFlatGraphicObject(a, b ofdgo.GraphicObject) bool {
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case "TextObject":
		return a.TextObject != nil && b.TextObject != nil && a.TextObject.ID == b.TextObject.ID && a.TextObject.Boundary == b.TextObject.Boundary && a.TextObject.CTM == b.TextObject.CTM && a.TextObject.Font == b.TextObject.Font && a.TextObject.Size == b.TextObject.Size && a.TextObject.Text() == b.TextObject.Text()
	case "PathObject":
		return a.PathObject != nil && b.PathObject != nil && a.PathObject.ID == b.PathObject.ID && a.PathObject.Boundary == b.PathObject.Boundary && a.PathObject.CTM == b.PathObject.CTM && a.PathObject.AbbreviatedData == b.PathObject.AbbreviatedData
	case "ImageObject":
		return a.ImageObject != nil && b.ImageObject != nil && a.ImageObject.ID == b.ImageObject.ID && a.ImageObject.Boundary == b.ImageObject.Boundary && a.ImageObject.CTM == b.ImageObject.CTM && a.ImageObject.ResourceID == b.ImageObject.ResourceID
	case "CompositeObject":
		return a.CompositeObject != nil && b.CompositeObject != nil && a.CompositeObject.ID == b.CompositeObject.ID && a.CompositeObject.Boundary == b.CompositeObject.Boundary && a.CompositeObject.CTM == b.CompositeObject.CTM && a.CompositeObject.ResourceID == b.CompositeObject.ResourceID
	default:
		return false
	}
}

// pageBlockFlatObjects 按绘制顺序提取页块内的全部扁平图元序列
// 入参: block 页块对象
// 返回: []ofdgo.GraphicObject 扁平图元列表
func pageBlockFlatObjects(block ofdgo.PageBlock) []ofdgo.GraphicObject {
	if len(block.Objects) > 0 {
		return block.Objects
	}
	var out []ofdgo.GraphicObject
	for i := range block.TextObject {
		out = append(out, ofdgo.GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i]})
	}
	for i := range block.PathObject {
		out = append(out, ofdgo.GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i]})
	}
	for i := range block.ImageObject {
		out = append(out, ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i]})
	}
	for i := range block.CompositeObject {
		out = append(out, ofdgo.GraphicObject{Type: "CompositeObject", CompositeObject: &block.CompositeObject[i]})
	}
	for _, child := range block.PageBlock {
		out = append(out, pageBlockFlatObjects(child)...)
	}
	return out
}

// assignLayerContainerKeys 为图层扁平图元标注直接所属容器键，0代表图层本身，正整数代表各嵌套页块
// 入参: objects 图层扁平图元序列, blocks 图层直接子页块列表
// 返回: []int 与objects等长的直接容器键数组
func assignLayerContainerKeys(objects []ofdgo.GraphicObject, blocks []ofdgo.PageBlock) []int {
	owners := make([]int, len(objects))
	if len(blocks) == 0 || len(objects) == 0 {
		return owners
	}
	nextID := 0
	var mark func([]ofdgo.GraphicObject, []int, []ofdgo.PageBlock)
	mark = func(objs []ofdgo.GraphicObject, subOwners []int, subBlocks []ofdgo.PageBlock) {
		if len(subBlocks) == 0 || len(objs) == 0 {
			return
		}
		flat := make([][]ofdgo.GraphicObject, len(subBlocks))
		for i, b := range subBlocks {
			flat[i] = pageBlockFlatObjects(b)
		}
		remain := make([]int, len(subBlocks))
		for i := len(subBlocks) - 2; i >= 0; i-- {
			remain[i] = remain[i+1] + len(flat[i+1])
		}
		cursor := 0
		for i, bObjs := range flat {
			n := len(bObjs)
			if n == 0 {
				continue
			}
			limit := len(objs) - n - remain[i]
			for pos := cursor; pos <= limit; pos++ {
				matched := true
				for j := range n {
					if !sameFlatGraphicObject(objs[pos+j], bObjs[j]) {
						matched = false
						break
					}
				}
				if matched {
					nextID++
					bid := nextID
					for j := range n {
						subOwners[pos+j] = bid
					}
					mark(objs[pos:pos+n], subOwners[pos:pos+n], subBlocks[i].PageBlock)
					cursor = pos + n
					break
				}
			}
		}
	}
	mark(objects, owners, blocks)
	return owners
}

// extractSVGDefs 提取SVG片段中可能内联的defs定义块，避免剥离绘制分组时破坏外部引用
// 入参: fragment SVG分组内部文本
// 返回: string 提取出的defs定义块拼接文本
func extractSVGDefs(fragment string) string {
	if !strings.Contains(fragment, "<defs") {
		return ""
	}
	var b strings.Builder
	pos := 0
	for pos < len(fragment) {
		rel := strings.Index(fragment[pos:], "<defs")
		if rel < 0 {
			break
		}
		start := pos + rel
		after := start + len("<defs")
		if after < len(fragment) {
			ch := fragment[after]
			if ch != '>' && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' && ch != '/' {
				pos = after
				continue
			}
		}
		endRel := strings.Index(fragment[after:], "</defs>")
		if endRel < 0 {
			break
		}
		end := after + endRel + len("</defs>")
		b.WriteString(fragment[start:end])
		pos = end
	}
	return b.String()
}

// stripSVGObjectGroup 从带对象分组标记的SVG中精准移除指定对象或子对象的绘制分组，保留可能内联的defs
// 入参: svg 完整页面SVG文本, id 目标画布对象标识
// 返回: string 剔除目标分组后的SVG文本
func stripSVGObjectGroup(svg, id string) string {
	if svg == "" || id == "" {
		return svg
	}
	escaped := html.EscapeString(id)
	tagObj := `<g data-ofd-object="` + escaped + `">`
	tagChild := `<g data-ofd-child="` + escaped + `">`
	var out strings.Builder
	pos := 0
	matchedAny := false
	for pos < len(svg) {
		idxObj := strings.Index(svg[pos:], tagObj)
		idxChild := strings.Index(svg[pos:], tagChild)
		rel, tagLen := -1, 0
		if idxObj >= 0 && (idxChild < 0 || idxObj <= idxChild) {
			rel, tagLen = idxObj, len(tagObj)
		} else if idxChild >= 0 {
			rel, tagLen = idxChild, len(tagChild)
		}
		if rel < 0 {
			break
		}
		start := pos + rel
		openEnd := start + tagLen
		depth := 1
		scan := openEnd
		closeStart := -1
		closeEnd := -1
		for scan < len(svg) {
			ltRel := strings.IndexByte(svg[scan:], '<')
			if ltRel < 0 {
				break
			}
			lt := scan + ltRel
			if strings.HasPrefix(svg[lt:], "</g>") {
				depth--
				if depth == 0 {
					closeStart = lt
					closeEnd = lt + 4
					break
				}
				scan = lt + 4
				continue
			}
			if strings.HasPrefix(svg[lt:], "<g") && lt+2 < len(svg) {
				nextCh := svg[lt+2]
				if nextCh == '>' || nextCh == ' ' || nextCh == '\t' || nextCh == '\n' || nextCh == '\r' || nextCh == '/' {
					gt := lt + 2
					quote := byte(0)
					for gt < len(svg) {
						c := svg[gt]
						if quote != 0 {
							if c == quote {
								quote = 0
							}
						} else if c == '"' || c == '\'' {
							quote = c
						} else if c == '>' {
							break
						}
						gt++
					}
					if gt < len(svg) {
						if svg[gt-1] != '/' {
							depth++
						}
						scan = gt + 1
						continue
					}
				}
			}
			scan = lt + 1
		}
		if closeEnd < 0 {
			break
		}
		if !matchedAny {
			out.Grow(len(svg))
			matchedAny = true
		}
		out.WriteString(svg[pos:start])
		out.WriteString(extractSVGDefs(svg[openEnd:closeStart]))
		pos = closeEnd
	}
	if !matchedAny {
		return svg
	}
	out.WriteString(svg[pos:])
	return out.String()
}

// barcodeMatrixHasTransform 判断条码对象变换矩阵是否为非单位矩阵
// 入参: matrix 对象变换矩阵
// 返回: bool 是否存在旋转、翻转、缩放、错切或平移变换
func barcodeMatrixHasTransform(matrix ofdgo.Matrix) bool {
	v := matrix.Values()
	return !(math.Abs(v[0]-1) <= 1e-6 && math.Abs(v[1]) <= 1e-6 && math.Abs(v[2]) <= 1e-6 && math.Abs(v[3]-1) <= 1e-6 && math.Abs(v[4]) <= 1e-6 && math.Abs(v[5]) <= 1e-6)
}

// compositeObjectHasTransform 判断复合对象是否带有非单位CTM变换矩阵
// 入参: object 图形对象
// 返回: bool 是否存在非单位变换
func compositeObjectHasTransform(object ofdgo.GraphicObject) bool {
	if object.CompositeObject == nil || object.CompositeObject.CTM == "" {
		return false
	}
	return barcodeMatrixHasTransform(ofdgo.NewMatrix(object.CompositeObject.CTM))
}

// pathObjectIsOpen 判断路径对象是否为非闭合开放基本图形（含旋转态）
// 入参: path 路径对象指针
// 返回: bool 是否为开放图形
func pathObjectIsOpen(path *ofdgo.PathObject) bool {
	if path == nil {
		return false
	}
	if kind, _ := path.Shape(); kind != "" {
		return kind.IsOpen()
	}
	if kind, _, _ := path.ShapeFrame(); kind != "" {
		return kind.IsOpen()
	}
	return false
}

// barcodeInfoMap 将条码信息结构转换为前端对象属性映射
// 入参: info 条码详情, hasTransform 条码复合对象是否带有非单位变换矩阵
// 返回: map[string]any 前端条码描述
func barcodeInfoMap(info ofdgo.BarcodeInfo, hasTransform bool) map[string]any {
	return map[string]any{
		"kind":         string(info.Kind),
		"content":      info.Content,
		"errorLevel":   info.ErrorLevel,
		"showText":     info.ShowText,
		"foreground":   info.Foreground,
		"background":   info.Background,
		"hasTransform": hasTransform,
	}
}

// indexBarcodes 将页面条码列表按对象标识建立快速查找表
// 入参: list 页面条码列表
// 返回: map[string]ofdgo.BarcodeInfo 按对象标识索引的条码映射
func indexBarcodes(list []ofdgo.BarcodeInfo) map[string]ofdgo.BarcodeInfo {
	if len(list) == 0 {
		return nil
	}
	out := make(map[string]ofdgo.BarcodeInfo, len(list))
	for _, item := range list {
		if item.ID != "" {
			out[item.ID] = item
		}
	}
	return out
}

// applyEditorBarcode 为条码复合对象附带条码属性并修正编辑能力，防止前端工具栏闪灰、手柄跳变或绕过只读保护
// 入参: item 画布对象映射, info 条码详情, hasTransform 条码复合对象是否带有非单位变换矩阵
func applyEditorBarcode(item map[string]any, info ofdgo.BarcodeInfo, hasTransform bool) {
	item["barcode"] = barcodeInfoMap(info, hasTransform)
	if caps, ok := item["capabilities"].(map[string]any); ok {
		if caps["transform"] == true {
			caps["update"] = true
			if caps["reasonCode"] == string(ofdgo.EditUnsupportedObject) && caps["copy"] == true {
				delete(caps, "reason")
				delete(caps, "reasonCode")
			}
		} else {
			caps["update"] = false
		}
		caps["stretch"] = false
		caps["paint"] = false
		caps["children"] = false
		caps["ungroup"] = false
	}
}

// readAllInspectImageContext 按上下文取消状态流式读取完整图像字节，防止可寻址空间溢出
// 入参: ctx 取消上下文, r 图像输入流
// 返回: []byte 完整图像字节, error 读取、溢出或取消错误
func readAllInspectImageContext(ctx context.Context, r io.Reader) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var out bytes.Buffer
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			if int64(n) > maxInspectImageAddressableBytes-int64(out.Len()) {
				return nil, fmt.Errorf("image exceeds address space")
			}
			out.Write(buf[:n])
		}
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// inspectTIFFLayoutWithinBudget 检查TIFF布局解码像素体积是否在安全内存预算内
// 入参: layout TIFF布局信息, limit 允许的最大字节数
// 返回: bool 是否满足内存预算
func inspectTIFFLayoutWithinBudget(layout baseimage.TIFFLayout, limit int64) bool {
	if layout.Width <= 0 || layout.Height <= 0 {
		return false
	}
	pixelSize := int64(layout.DecodedPixelBytes())
	if pixelSize <= 0 || int64(layout.Width) > limit/pixelSize/int64(layout.Height) {
		return false
	}
	if layout.TileWidth != 0 && (layout.TileHeight <= 0 || int64(layout.TileWidth) > limit/pixelSize/int64(layout.TileHeight)) {
		return false
	}
	display := layout.DisplaySize()
	if display.X <= 0 || display.Y <= 0 || int64(display.X) > limit/8/int64(display.Y) {
		return false
	}
	if mask := layout.Transparency; mask != nil {
		if mask.Width <= 0 || mask.Height <= 0 {
			return false
		}
		maskPixel := int64(mask.DecodedPixelBytes())
		if maskPixel <= 0 || int64(mask.Width) > limit/maskPixel/int64(mask.Height) {
			return false
		}
		if mask.TileWidth != 0 && (mask.TileHeight <= 0 || int64(mask.TileWidth) > limit/maskPixel/int64(mask.TileHeight)) {
			return false
		}
	}
	return true
}

// buildWebUIJPEGXMPSegment 预计算包含软件标识的只读JPEG APP1 XMP元数据段
// 返回: []byte 完整APP1段字节
func buildWebUIJPEGXMPSegment() []byte {
	metadata := []byte(webuiXMPNamespace + "\x00" + webuiCreatorXMP)
	segment := make([]byte, len(metadata)+4)
	segment[0], segment[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(segment[2:], uint16(len(metadata)+2))
	copy(segment[4:], metadata)
	return segment
}

// encodeImageWithinBudget 按目标格式、质量与可选字节上限编码图像，超限时自动降质或按比例缩边直至达标
// 入参: ctx 取消Context, target 源像素图像, outFormat 目标格式(png或jpg), jpegQuality 初始JPEG质量, minQuality 最低JPEG质量, maxBytes 目标字节上限(<=0不限制), allowJpegFallback PNG超限时是否允许回退JPEG
// 返回: imageBudgetResult 编码结果与实际元数据, error 编码或取消错误
func encodeImageWithinBudget(ctx context.Context, target image.Image, outFormat string, jpegQuality, minQuality, maxBytes int, allowJpegFallback bool) (imageBudgetResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return imageBudgetResult{}, err
	}
	if jpegQuality <= 0 {
		jpegQuality = 85
	}
	if jpegQuality > 100 {
		jpegQuality = 100
	}
	if minQuality <= 0 {
		minQuality = 45
	}
	if minQuality > jpegQuality {
		minQuality = jpegQuality
	}
	encodeOne := func(img image.Image, fmtName string, q int, pngLevel int) ([]byte, string, string, error) {
		var buf bytes.Buffer
		if fmtName == "jpg" {
			white := gfxgo.Color{R: 1, G: 1, B: 1, A: 1}
			if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: q, Background: &white, ExtraSegments: webuiJPEGExtraSegments}); err != nil {
				return nil, "", "", err
			}
			return buf.Bytes(), "image/jpeg", "JPEG", nil
		}
		if err := inspectPNGEncoder.EncodeContext(ctx, &buf, img, gfxgo.PNGEncodeOptions{CompressionLevel: pngLevel, TextChunks: webuiPNGTextChunks}); err != nil {
			return nil, "", "", err
		}
		return buf.Bytes(), "image/png", "PNG", nil
	}
	bounds := target.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	data, mime, label, err := encodeOne(target, outFormat, jpegQuality, 1)
	if err != nil {
		return imageBudgetResult{}, err
	}
	best := imageBudgetResult{Data: data, MIME: mime, Label: label, Width: w, Height: h}
	if outFormat == "jpg" {
		best.Quality = jpegQuality
	}
	if maxBytes <= 0 || len(data) <= maxBytes {
		return best, nil
	}
	updateBest := func(cand []byte, cMime, cLabel string, cw, ch, cq int) bool {
		if len(cand) > 0 && len(cand) < len(best.Data) {
			best = imageBudgetResult{Data: cand, MIME: cMime, Label: cLabel, Width: cw, Height: ch, Quality: cq, Compressed: true}
		}
		if len(cand) > 0 && len(cand) <= maxBytes {
			best = imageBudgetResult{Data: cand, MIME: cMime, Label: cLabel, Width: cw, Height: ch, Quality: cq, Compressed: true}
			return true
		}
		return false
	}
	curFmt := outFormat
	if curFmt == "png" {
		for _, level := range []int{6, 9} {
			if err := ctx.Err(); err != nil {
				return imageBudgetResult{}, err
			}
			cand, cMime, cLabel, encErr := encodeOne(target, "png", 0, level)
			if encErr != nil {
				return imageBudgetResult{}, encErr
			}
			if updateBest(cand, cMime, cLabel, w, h, 0) {
				return best, nil
			}
		}
		if allowJpegFallback {
			curFmt = "jpg"
			cand, cMime, cLabel, encErr := encodeOne(target, "jpg", jpegQuality, 0)
			if encErr != nil {
				return imageBudgetResult{}, encErr
			}
			if updateBest(cand, cMime, cLabel, w, h, jpegQuality) {
				return best, nil
			}
		}
	}
	if curFmt == "jpg" {
		qualities := []int{72, 60, 50, minQuality}
		lastQ := jpegQuality
		for _, q := range qualities {
			if q >= lastQ || q < minQuality {
				continue
			}
			lastQ = q
			if err := ctx.Err(); err != nil {
				return imageBudgetResult{}, err
			}
			cand, cMime, cLabel, encErr := encodeOne(target, "jpg", q, 0)
			if encErr != nil {
				return imageBudgetResult{}, encErr
			}
			if updateBest(cand, cMime, cLabel, w, h, q) {
				return best, nil
			}
		}
	}
	curImg := target
	curW, curH := w, h
	for range 4 {
		if err := ctx.Err(); err != nil {
			return imageBudgetResult{}, err
		}
		if max(curW, curH) <= 64 {
			break
		}
		ratio := math.Sqrt(float64(maxBytes)/float64(max(1, len(best.Data)))) * 0.92
		scale := max(0.45, min(0.85, ratio))
		nextW := max(1, int(math.Round(float64(curW)*scale)))
		nextH := max(1, int(math.Round(float64(curH)*scale)))
		if nextW == curW && nextH == curH {
			nextW = max(1, curW*4/5)
			nextH = max(1, curH*4/5)
		}
		resized, resizeErr := pdfgo.ResizeImage(ctx, curImg, image.Pt(nextW, nextH))
		if resizeErr != nil {
			return imageBudgetResult{}, resizeErr
		}
		curImg = resized
		curW, curH = nextW, nextH
		if curFmt == "jpg" {
			tryQ := min(jpegQuality, 76)
			if tryQ < minQuality {
				tryQ = minQuality
			}
			cand, cMime, cLabel, encErr := encodeOne(curImg, "jpg", tryQ, 0)
			if encErr != nil {
				return imageBudgetResult{}, encErr
			}
			if updateBest(cand, cMime, cLabel, curW, curH, tryQ) {
				return best, nil
			}
			if minQuality < tryQ {
				cand2, cMime2, cLabel2, encErr2 := encodeOne(curImg, "jpg", minQuality, 0)
				if encErr2 != nil {
					return imageBudgetResult{}, encErr2
				}
				if updateBest(cand2, cMime2, cLabel2, curW, curH, minQuality) {
					return best, nil
				}
			}
		} else {
			cand, cMime, cLabel, encErr := encodeOne(curImg, "png", 0, 9)
			if encErr != nil {
				return imageBudgetResult{}, encErr
			}
			if updateBest(cand, cMime, cLabel, curW, curH, 0) {
				return best, nil
			}
		}
	}
	return best, nil
}

// encodeInspectImage 仅解码一次原始图像像素并按需缩放与旋转后一步编码为目标PNG或JPEG，彻底消除PNG中间编解码开销
// 入参: ctx 取消Context, rawData 原始图片字节, maxDim 最长边像素上限, outFormat 目标格式(png或jpg), jpegQuality JPEG画质
// 返回: ofdgo.ImagePreviewInfo 物理与像素尺寸, []byte 编码结果字节, string 输出MIME类型, error 解码、编码或取消错误
func encodeInspectImage(ctx context.Context, rawData []byte, maxDim int, outFormat string, jpegQuality int) (ofdgo.ImagePreviewInfo, []byte, string, error) {
	info, res, err := encodeInspectImageWithBudget(ctx, rawData, maxDim, outFormat, jpegQuality, 45, 0, false)
	if err != nil {
		return ofdgo.ImagePreviewInfo{}, nil, "", err
	}
	return info, res.Data, res.MIME, nil
}

// encodeInspectImageWithBudget 解码原始图像并按尺寸上限与可选目标字节预算一步编码为合规PNG或JPEG
// 入参: ctx 取消Context, rawData 原始图片字节, maxDim 最长边像素上限, outFormat 目标格式(png或jpg), jpegQuality JPEG画质, minQuality 最低JPEG画质, maxBytes 目标字节上限, allowJpegFallback 是否允许PNG超限转JPEG
// 返回: ofdgo.ImagePreviewInfo 物理与原始像素尺寸, imageBudgetResult 输出字节与实际元数据, error 解码、编码或取消错误
func encodeInspectImageWithBudget(ctx context.Context, rawData []byte, maxDim int, outFormat string, jpegQuality, minQuality, maxBytes int, allowJpegFallback bool) (ofdgo.ImagePreviewInfo, imageBudgetResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxDim <= 0 {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, fmt.Errorf("invalid preview size")
	}
	config, detectedFormat, err := baseimage.DecodeConfigDataContext(ctx, rawData)
	if err != nil {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
	}
	if config.Width <= 0 || config.Height <= 0 {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, fmt.Errorf("invalid image dimensions")
	}
	if int64(config.Width) > maxInspectImageAddressableBytes/4/int64(config.Height) {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, fmt.Errorf("image dimensions exceed address space")
	}
	if detectedFormat == "tiff" {
		layout, layoutErr := baseimage.ReadTIFFLayoutContext(ctx, bytes.NewReader(rawData))
		if layoutErr != nil {
			return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, layoutErr
		}
		if !inspectTIFFLayoutWithinBudget(layout, maxInspectImageAddressableBytes) {
			return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, fmt.Errorf("TIFF image exceeds address space")
		}
	}
	metadata, err := baseimage.PageMetadataContext(ctx, rawData, detectedFormat, 96)
	if err != nil {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
	}
	info := ofdgo.ImagePreviewInfo{
		Width:       float64(config.Width) * 25.4 / metadata.XDPI,
		Height:      float64(config.Height) * 25.4 / metadata.YDPI,
		PixelWidth:  config.Width,
		PixelHeight: config.Height,
	}
	pixels, _, err := baseimage.DecodePixelsContext(ctx, rawData)
	if err != nil {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
	}
	if max(config.Width, config.Height) > maxDim {
		scale := float64(maxDim) / float64(max(config.Width, config.Height))
		pixels, err = pdfgo.ResizeImage(ctx, pixels, image.Pt(max(1, int(float64(config.Width)*scale)), max(1, int(float64(config.Height)*scale))))
		if err != nil {
			return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
		}
	}
	target := pixels
	if metadata.Orientation >= 2 && metadata.Orientation <= 8 {
		bounds := pixels.Bounds()
		w, h := bounds.Dx(), bounds.Dy()
		width, height := w, h
		if metadata.Orientation >= 5 {
			width, height = h, w
			info.Width, info.Height = info.Height, info.Width
			info.PixelWidth, info.PixelHeight = info.PixelHeight, info.PixelWidth
		}
		rotated := image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := range h {
			if err := ctx.Err(); err != nil {
				return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
			}
			for x := range w {
				dx, dy := x, y
				switch metadata.Orientation {
				case 2:
					dx = w - 1 - x
				case 3:
					dx, dy = w-1-x, h-1-y
				case 4:
					dy = h - 1 - y
				case 5:
					dx, dy = y, x
				case 6:
					dx, dy = h-1-y, x
				case 7:
					dx, dy = h-1-y, w-1-x
				case 8:
					dx, dy = y, w-1-x
				}
				rotated.Set(dx, dy, pixels.At(bounds.Min.X+x, bounds.Min.Y+y))
			}
		}
		target = rotated
	}
	res, err := encodeImageWithinBudget(ctx, target, outFormat, jpegQuality, minQuality, maxBytes, allowJpegFallback)
	if err != nil {
		return ofdgo.ImagePreviewInfo{}, imageBudgetResult{}, err
	}
	return info, res, nil
}

// normalizePageObjectKind 将对象类别或OFD原生图元名映射为标准过滤集合，返回nil表示不限类别
// 入参: raw 原始类别标识
// 返回: []string 规范化类别列表
func normalizePageObjectKind(raw string) []string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all", "*":
		return nil
	case "text", "textobject":
		return []string{"text", "richText"}
	case "richtext":
		return []string{"richText"}
	case "table":
		return []string{"table"}
	case "shape", "path", "pathobject":
		return []string{"path"}
	case "image", "imageobject":
		return []string{"image"}
	case "barcode":
		return []string{"barcode"}
	case "composite", "compositeobject":
		return []string{"composite"}
	case "annotation":
		return []string{"annotation"}
	case "signature":
		return []string{"signature"}
	case "video", "videoobject":
		return []string{"video"}
	default:
		return []string{strings.ToLower(strings.TrimSpace(raw))}
	}
}

// parsePageObjectsFilter 解析ofdgoPageObjects的可选过滤与分页选项对象
// 入参: opt 平台选项对象
// 返回: pageObjectsFilter 规范化后的过滤与分页参数
func parsePageObjectsFilter(opt platformValue) pageObjectsFilter {
	if isNilValue(opt) || opt.Type() != platformTypeObject {
		return pageObjectsFilter{}
	}
	filter := pageObjectsFilter{active: true}
	var rawKinds []string
	appendFromValue := func(v platformValue) {
		if isNilValue(v) {
			return
		}
		if v.Type() == platformTypeString {
			if s := strings.TrimSpace(v.String()); s != "" {
				rawKinds = append(rawKinds, s)
			}
			return
		}
		if isArrayValue(v) {
			for i := range v.Length() {
				elem := v.Index(i)
				if elem.Type() == platformTypeString {
					if s := strings.TrimSpace(elem.String()); s != "" {
						rawKinds = append(rawKinds, s)
					}
				}
			}
		}
	}
	appendFromValue(opt.Get("kind"))
	appendFromValue(opt.Get("type"))
	appendFromValue(opt.Get("kinds"))
	appendFromValue(opt.Get("types"))
	if len(rawKinds) > 0 {
		kinds := make(map[string]bool, len(rawKinds)*2)
		allSelected := false
		for _, raw := range rawKinds {
			mapped := normalizePageObjectKind(raw)
			if mapped == nil {
				allSelected = true
				break
			}
			for _, k := range mapped {
				kinds[k] = true
			}
		}
		if !allSelected && len(kinds) > 0 {
			filter.kinds = kinds
		}
	}
	if v := opt.Get("parentID"); v.Type() == platformTypeString {
		filter.parentID = strings.TrimSpace(v.String())
	} else if v := opt.Get("parentId"); v.Type() == platformTypeString {
		filter.parentID = strings.TrimSpace(v.String())
	}
	if v := opt.Get("offset"); v.Type() == platformTypeNumber {
		if offset := v.Int(); offset > 0 {
			filter.offset = offset
		}
	}
	if v := opt.Get("limit"); v.Type() == platformTypeNumber {
		if limit := v.Int(); limit > 0 {
			filter.limit = limit
		}
	}
	return filter
}

// classifyWebUIPageObject 按前端统一语义归类页面对象映射
// 入参: item 页面对象属性映射
// 返回: string 归类后的对象类别
func classifyWebUIPageObject(item map[string]any) string {
	if item["table"] != nil {
		return "table"
	}
	if item["richText"] != nil {
		return "richText"
	}
	if item["barcode"] != nil {
		return "barcode"
	}
	switch t, _ := item["type"].(string); t {
	case "Annotation":
		return "annotation"
	case "Signature":
		return "signature"
	case "TextObject":
		return "text"
	case "PathObject":
		return "path"
	case "ImageObject":
		return "image"
	case "CompositeObject":
		return "composite"
	case "VideoObject":
		return "video"
	default:
		return strings.ToLower(t)
	}
}

// pageObjectMatchesFilter 判断已构造的页面对象是否命中类别过滤集合
// 入参: item 页面对象映射, kinds 目标类别集合
// 返回: bool 是否命中
func pageObjectMatchesFilter(item map[string]any, kinds map[string]bool) bool {
	if len(kinds) == 0 {
		return true
	}
	return kinds[classifyWebUIPageObject(item)]
}

// rawOFDTypeMatchesFilter 在构造对象映射前基于OFD原始图元类型提前剪枝不相关对象
// 入参: objType OFD图元类型名, kinds 目标类别集合
// 返回: bool 是否可能命中目标类别
func rawOFDTypeMatchesFilter(objType string, kinds map[string]bool) bool {
	if len(kinds) == 0 {
		return true
	}
	switch objType {
	case "TextObject":
		return kinds["text"] || kinds["richText"] || kinds["table"]
	case "PathObject":
		return kinds["path"]
	case "ImageObject":
		return kinds["image"]
	case "CompositeObject":
		return kinds["composite"] || kinds["barcode"] || kinds["table"] || kinds["richText"]
	case "VideoObject":
		return kinds["video"]
	case "Annotation":
		return kinds["annotation"]
	case "Signature":
		return kinds["signature"]
	default:
		return kinds[strings.ToLower(objType)]
	}
}

// filterAndPageObjects 对页面对象列表就地应用类别过滤与分页切片
// 入参: objects 原始页面对象切片, filter 过滤与分页参数
// 返回: []any 分页后的对象切片, int 过滤后总条数
func filterAndPageObjects(objects []any, filter pageObjectsFilter) ([]any, int) {
	if len(filter.kinds) == 0 {
		total := len(objects)
		if filter.offset >= total {
			return []any{}, total
		}
		end := total
		if filter.limit > 0 && filter.offset+filter.limit < end {
			end = filter.offset + filter.limit
		}
		return objects[filter.offset:end], total
	}
	total := 0
	var out []any
	if filter.limit > 0 {
		out = make([]any, 0, min(filter.limit, len(objects)))
	} else {
		out = make([]any, 0, len(objects))
	}
	for _, raw := range objects {
		item, ok := raw.(map[string]any)
		if !ok || !pageObjectMatchesFilter(item, filter.kinds) {
			continue
		}
		if total >= filter.offset && (filter.limit <= 0 || len(out) < filter.limit) {
			out = append(out, raw)
		}
		total++
	}
	return out, total
}

// collectGraphicObjectsFallback 在Objects切片未填充时按分类字段与PageBlock提取图形对象列表
// 入参: objects 已保序的对象切片, texts 文字切片, paths 路径切片, images 图片切片, composites 复合切片, blocks 页块切片
// 返回: []ofdgo.GraphicObject 展平后的图形对象列表
func collectGraphicObjectsFallback(objects []ofdgo.GraphicObject, texts []ofdgo.TextObject, paths []ofdgo.PathObject, images []ofdgo.ImageObject, composites []ofdgo.CompositeObject, blocks []ofdgo.PageBlock) []ofdgo.GraphicObject {
	if len(objects) > 0 {
		return objects
	}
	out := make([]ofdgo.GraphicObject, 0, len(texts)+len(paths)+len(images)+len(composites))
	for i := range texts {
		t := texts[i]
		out = append(out, ofdgo.GraphicObject{Type: "TextObject", TextObject: &t})
	}
	for i := range paths {
		p := paths[i]
		out = append(out, ofdgo.GraphicObject{Type: "PathObject", PathObject: &p})
	}
	for i := range images {
		im := images[i]
		out = append(out, ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &im})
	}
	for i := range composites {
		c := composites[i]
		out = append(out, ofdgo.GraphicObject{Type: "CompositeObject", CompositeObject: &c})
	}
	for i := range blocks {
		b := blocks[i]
		out = append(out, collectGraphicObjectsFallback(b.Objects, b.TextObject, b.PathObject, b.ImageObject, b.CompositeObject, b.PageBlock)...)
	}
	return out
}

// readOnlyObjectID 提取只读图形对象自身标识
// 入参: obj 图形对象
// 返回: string 对象标识
func readOnlyObjectID(obj ofdgo.GraphicObject) string {
	switch obj.Type {
	case "TextObject":
		if obj.TextObject != nil {
			return obj.TextObject.ID
		}
	case "PathObject":
		if obj.PathObject != nil {
			return obj.PathObject.ID
		}
	case "ImageObject":
		if obj.ImageObject != nil {
			return obj.ImageObject.ID
		}
	case "CompositeObject":
		if obj.CompositeObject != nil {
			return obj.CompositeObject.ID
		}
	}
	return ""
}

// packEditorPageCapabilities 按页数阈值与稀疏度互斥填充稀疏协议字段或普通PageCapabilities数组
// 入参: info 待填充的编辑摘要指针, caps 完整能力位掩码切片
func packEditorPageCapabilities(info *editorInfo, caps []uint) {
	if len(caps) == 0 {
		info.PageCapabilities = nil
		info.PageCapabilityCount = 0
		info.PageCapabilityDefault = 0
		info.PageCapabilityOverrides = nil
		return
	}
	if len(caps) <= sparsePageCapabilityThreshold {
		info.PageCapabilities = caps
		info.PageCapabilityCount = 0
		info.PageCapabilityDefault = 0
		info.PageCapabilityOverrides = nil
		return
	}
	defaultMask := caps[0]
	var counts map[uint]int
	bestCount := 0
	for _, mask := range caps {
		if counts == nil {
			counts = make(map[uint]int, 4)
		}
		counts[mask]++
		if counts[mask] > bestCount {
			bestCount = counts[mask]
			defaultMask = mask
		}
	}
	diffCount := 0
	for _, mask := range caps {
		if mask != defaultMask {
			diffCount++
		}
	}
	if diffCount*4 < len(caps) {
		info.PageCapabilities = nil
		info.PageCapabilityCount = len(caps)
		info.PageCapabilityDefault = defaultMask
		if diffCount > 0 {
			overrides := make(map[int]uint, diffCount)
			for i, mask := range caps {
				if mask != defaultMask {
					overrides[i] = mask
				}
			}
			info.PageCapabilityOverrides = overrides
		} else {
			info.PageCapabilityOverrides = nil
		}
		return
	}
	info.PageCapabilities = caps
	info.PageCapabilityCount = 0
	info.PageCapabilityDefault = 0
	info.PageCapabilityOverrides = nil
}

// pageLayerTopObjects 提取单层全部顶层图形对象并拒绝含嵌套PageBlock的复杂图层
// 入参: layer 页面图层
// 返回: []ofdgo.GraphicObject 顶层对象切片, bool 是否可安全按顶层对象比对
func pageLayerTopObjects(layer ofdgo.Layer) ([]ofdgo.GraphicObject, bool) {
	if len(layer.PageBlock) > 0 {
		return nil, false
	}
	if len(layer.Objects) > 0 {
		return layer.Objects, true
	}
	total := len(layer.TextObject) + len(layer.PathObject) + len(layer.ImageObject) + len(layer.CompositeObject)
	if total == 0 {
		return nil, true
	}
	out := make([]ofdgo.GraphicObject, 0, total)
	for i := range layer.TextObject {
		out = append(out, ofdgo.GraphicObject{Type: "TextObject", TextObject: &layer.TextObject[i]})
	}
	for i := range layer.PathObject {
		out = append(out, ofdgo.GraphicObject{Type: "PathObject", PathObject: &layer.PathObject[i]})
	}
	for i := range layer.ImageObject {
		out = append(out, ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &layer.ImageObject[i]})
	}
	for i := range layer.CompositeObject {
		out = append(out, ofdgo.GraphicObject{Type: "CompositeObject", CompositeObject: &layer.CompositeObject[i]})
	}
	return out, true
}

// diffDirtyTopObjects 精确比对单页编辑前后的顶层对象差异，拒绝尺寸模板层结构变更、新增或重排
// 入参: beforePage 修改前页面内容, afterPage 修改后页面内容
// 返回: map[string]bool 修改对象集合, []string 修改对象顺序列表, []string 删除对象顺序列表, bool 是否满足安全局部补丁条件
func diffDirtyTopObjects(beforePage, afterPage *ofdgo.PageContent) (map[string]bool, []string, []string, bool) {
	if beforePage == nil || afterPage == nil {
		return nil, nil, nil, false
	}
	if beforePage.Area != afterPage.Area || !slices.Equal(beforePage.Template, afterPage.Template) || !slices.Equal(beforePage.PageRes, afterPage.PageRes) {
		return nil, nil, nil, false
	}
	if len(beforePage.Content.Layer) != len(afterPage.Content.Layer) {
		return nil, nil, nil, false
	}
	seenBefore := make(map[string]bool)
	var modifiedSet map[string]bool
	var modifiedOrder []string
	var removedOrder []string
	for i := range beforePage.Content.Layer {
		bLayer := beforePage.Content.Layer[i]
		aLayer := afterPage.Content.Layer[i]
		if bLayer.ID != aLayer.ID || bLayer.Type != aLayer.Type || bLayer.DrawParam != aLayer.DrawParam {
			return nil, nil, nil, false
		}
		bObjs, okB := pageLayerTopObjects(bLayer)
		aObjs, okA := pageLayerTopObjects(aLayer)
		if !okB || !okA {
			return nil, nil, nil, false
		}
		afterIDs := make(map[string]bool, len(aObjs))
		afterKeys := make([]string, len(aObjs))
		for k, obj := range aObjs {
			id, ok := graphicObjectID(obj)
			if !ok || id == "" || afterIDs[id] {
				return nil, nil, nil, false
			}
			afterIDs[id] = true
			afterKeys[k] = id
		}
		j := 0
		for _, bObj := range bObjs {
			bID, ok := graphicObjectID(bObj)
			if !ok || bID == "" || seenBefore[bID] {
				return nil, nil, nil, false
			}
			seenBefore[bID] = true
			if !afterIDs[bID] {
				removedOrder = append(removedOrder, bID)
				continue
			}
			if j >= len(aObjs) || afterKeys[j] != bID {
				return nil, nil, nil, false
			}
			if !reflect.DeepEqual(bObj, aObjs[j]) {
				if modifiedSet == nil {
					modifiedSet = make(map[string]bool, dirtyPatchMaxObjects)
				}
				modifiedSet[bID] = true
				modifiedOrder = append(modifiedOrder, bID)
			}
			j++
		}
		if j != len(aObjs) {
			return nil, nil, nil, false
		}
	}
	totalDirty := len(modifiedOrder) + len(removedOrder)
	if totalDirty == 0 || totalDirty > dirtyPatchMaxObjects {
		return nil, nil, nil, false
	}
	return modifiedSet, modifiedOrder, removedOrder, true
}

// extractDirtySVGFragments 从受控迷你SVG中严格解析顶层defs内容与各data-ofd-object分组片段
// 入参: svg 迷你页SVG字节, wantIDs 期望提取的对象标识顺序列表
// 返回: string 合并后的defs内部定义片段, map[string]string 按对象标识索引的完整g片段, bool 是否完整精确匹配
func extractDirtySVGFragments(svg []byte, wantIDs []string) (string, map[string]string, bool) {
	n := len(svg)
	if n == 0 || len(wantIDs) == 0 {
		return "", nil, false
	}
	pos := skipSVGSpaces(svg, 0)
	if pos >= n || !bytes.HasPrefix(svg[pos:], []byte("<svg")) {
		return "", nil, false
	}
	openEnd, selfClose, ok := findSVGTagEnd(svg, pos)
	if !ok || selfClose {
		return "", nil, false
	}
	pos = openEnd
	want := make(map[string]bool, len(wantIDs))
	for _, id := range wantIDs {
		want[id] = true
	}
	objects := make(map[string]string, len(wantIDs))
	var defsBuf bytes.Buffer
	for {
		pos = skipSVGSpaces(svg, pos)
		if pos >= n {
			return "", nil, false
		}
		if bytes.HasPrefix(svg[pos:], []byte("</svg>")) {
			pos = skipSVGSpaces(svg, pos+len("</svg>"))
			if pos != n {
				return "", nil, false
			}
			break
		}
		if bytes.HasPrefix(svg[pos:], []byte("<defs")) && isSVGTagBoundary(svg, pos+len("<defs")) {
			tagEnd, closed, valid := findSVGTagEnd(svg, pos)
			if !valid {
				return "", nil, false
			}
			if closed {
				pos = tagEnd
				continue
			}
			closeIdx := bytes.Index(svg[tagEnd:], []byte("</defs>"))
			if closeIdx < 0 {
				return "", nil, false
			}
			defsBuf.Write(svg[tagEnd : tagEnd+closeIdx])
			pos = tagEnd + closeIdx + len("</defs>")
			continue
		}
		if bytes.HasPrefix(svg[pos:], []byte("<g")) && isSVGTagBoundary(svg, pos+len("<g")) {
			start := pos
			tagEnd, closed, valid := findSVGTagEnd(svg, pos)
			if !valid {
				return "", nil, false
			}
			objID, hasObjID := extractSVGAttrValue(svg[start:tagEnd], "data-ofd-object")
			if !hasObjID || !want[objID] {
				return "", nil, false
			}
			if _, dup := objects[objID]; dup {
				return "", nil, false
			}
			end := tagEnd
			if !closed {
				var matched bool
				end, matched = findBalancedSVGGroupEnd(svg, tagEnd)
				if !matched {
					return "", nil, false
				}
			}
			objects[objID] = string(svg[start:end])
			pos = end
			continue
		}
		return "", nil, false
	}
	if len(objects) != len(wantIDs) {
		return "", nil, false
	}
	for _, id := range wantIDs {
		if objects[id] == "" {
			return "", nil, false
		}
	}
	return defsBuf.String(), objects, true
}

// skipSVGSpaces 跳过SVG字节切片当前位置的ASCII空白字符
// 入参: data SVG字节切片, pos 起始偏移
// 返回: int 首个非空白字节偏移
func skipSVGSpaces(data []byte, pos int) int {
	for pos < len(data) {
		switch data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

// isSVGTagBoundary 判断标签名后继字符是否为合法空白、斜杠或闭尖括号边界
// 入参: data SVG字节切片, pos 标签名后首个偏移
// 返回: bool 是否为标签名边界
func isSVGTagBoundary(data []byte, pos int) bool {
	if pos >= len(data) {
		return false
	}
	switch data[pos] {
	case ' ', '\t', '\r', '\n', '>', '/':
		return true
	}
	return false
}

// findSVGTagEnd 定位当前XML开始标签的结束位置并识别自闭合标记，正确跳过属性引号内容
// 入参: data SVG字节切片, start 左尖括号位置
// 返回: int 闭尖括号后继偏移, bool 是否自闭合标签, bool 是否语法完整
func findSVGTagEnd(data []byte, start int) (int, bool, bool) {
	if start >= len(data) || data[start] != '<' {
		return 0, false, false
	}
	var quote byte
	for i := start + 1; i < len(data); i++ {
		b := data[i]
		if quote != 0 {
			if b == quote {
				quote = 0
			}
			continue
		}
		if b == '"' || b == '\'' {
			quote = b
			continue
		}
		if b == '>' {
			return i + 1, i > start+1 && data[i-1] == '/', true
		}
	}
	return 0, false, false
}

// extractSVGAttrValue 从单个SVG开始标签字节中提取指定属性并执行HTML反转义
// 入参: tag 开始标签字节, attr 目标属性名
// 返回: string 反转义后的属性值, bool 是否存在该属性
func extractSVGAttrValue(tag []byte, attr string) (string, bool) {
	needle := []byte(attr + `="`)
	idx := bytes.Index(tag, needle)
	if idx < 0 {
		return "", false
	}
	valStart := idx + len(needle)
	valEnd := bytes.IndexByte(tag[valStart:], '"')
	if valEnd < 0 {
		return "", false
	}
	return html.UnescapeString(string(tag[valStart : valStart+valEnd])), true
}

// findBalancedSVGGroupEnd 从首个外层g开始标签之后扫描并返回与之配对的结束g标签后继偏移
// 入参: data SVG字节切片, pos 外层g开始标签之后的位置
// 返回: int 配对结束标签的后继偏移, bool 是否完整配对
func findBalancedSVGGroupEnd(data []byte, pos int) (int, bool) {
	depth := 1
	n := len(data)
	for pos < n {
		lt := bytes.IndexByte(data[pos:], '<')
		if lt < 0 {
			return 0, false
		}
		pos += lt
		if bytes.HasPrefix(data[pos:], []byte("</g>")) {
			pos += len("</g>")
			depth--
			if depth == 0 {
				return pos, true
			}
			continue
		}
		if bytes.HasPrefix(data[pos:], []byte("<g")) && isSVGTagBoundary(data, pos+len("<g")) {
			tagEnd, selfClose, ok := findSVGTagEnd(data, pos)
			if !ok {
				return 0, false
			}
			if !selfClose {
				depth++
			}
			pos = tagEnd
			continue
		}
		tagEnd, _, ok := findSVGTagEnd(data, pos)
		if !ok {
			return 0, false
		}
		pos = tagEnd
	}
	return 0, false
}

// matchCompositeTagByID 在标引映射中按对象ID匹配复合对象语义摘要
// 入参: tags 复合对象语义映射, objID 对象ID
// 返回: readOnlyCompositeTag 匹配的语义摘要, bool 是否命中
func matchCompositeTagByID(tags map[string]readOnlyCompositeTag, objID string) (readOnlyCompositeTag, bool) {
	if len(tags) == 0 || objID == "" {
		return readOnlyCompositeTag{}, false
	}
	if tag, hit := tags[objID]; hit {
		return tag, true
	}
	for tid, tag := range tags {
		if sameWebUIObjectID(tid, objID) {
			return tag, true
		}
	}
	return readOnlyCompositeTag{}, false
}

// applyReadOnlyCompositeTag 将只读复合对象语义摘要写入列表条目
// 入参: item 对象条目映射, tag 复合对象语义摘要
func applyReadOnlyCompositeTag(item map[string]any, tag readOnlyCompositeTag) {
	switch tag.kind {
	case "table":
		item["table"] = map[string]any{"rows": tag.rows, "cols": tag.cols}
	case "barcode":
		item["barcode"] = map[string]any{"kind": tag.bcKind, "content": tag.content}
	case "richText":
		item["richText"] = true
		if tag.text != "" {
			item["text"] = tag.text
		}
		if tag.size > 0 {
			item["size"] = tag.size
		}
	}
}

// resolveTableDimensions 根据单元格矩阵与行列定义计算表格有效行数与列数
// 入参: cellRows 单元格矩阵行数, cellCols 首行单元格列数, rowCount 行定义数量, colCount 列定义数量
// 返回: int 有效行数, int 有效列数
func resolveTableDimensions(cellRows, cellCols, rowCount, colCount int) (int, int) {
	rows := cellRows
	if rows == 0 {
		rows = rowCount
	}
	cols := cellCols
	if cols == 0 {
		cols = colCount
	}
	return rows, cols
}

// tableDimensions 从编辑器表格对象提取有效行数与列数
// 入参: tbl 表格对象
// 返回: int 有效行数, int 有效列数
func tableDimensions(tbl ofdgo.Table) (int, int) {
	cellCols := 0
	if len(tbl.Cells) > 0 {
		cellCols = len(tbl.Cells[0])
	}
	return resolveTableDimensions(len(tbl.Cells), cellCols, len(tbl.Rows), len(tbl.Columns))
}

// richTextSummary 拼接富文本片段纯文本并提取首个正数字号
// 入参: runs 富文本片段切片
// 返回: liteRichTextMeta 富文本纯文本摘要与首个有效字号
func richTextSummary(runs []ofdgo.RichTextRun) liteRichTextMeta {
	var sb strings.Builder
	var size float64
	for _, run := range runs {
		sb.WriteString(run.Text)
		if size == 0 && run.Format.Size > 0 {
			size = run.Format.Size
		}
	}
	return liteRichTextMeta{text: sb.String(), size: size}
}

// collectTemplateFlatObjectsForSession 在指定阅读会话中扁平展开模板页及嵌套子模板的绘制对象列表
// 入参: ctx 取消Context, session 阅读会话, tplDefs 模板定义映射, tplID 模板ID, seen 已访问模板集合
// 返回: []liteTemplateObject 展开后的模板对象切片, error 读取错误
func collectTemplateFlatObjectsForSession(ctx context.Context, session *session, tplDefs map[string]ofdgo.TemplatePage, tplID string, seen map[string]bool) ([]liteTemplateObject, error) {
	if session == nil || session.Reader == nil {
		return nil, nil
	}
	var out []liteTemplateObject
	var walk func(string) error
	walk = func(curID string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		normID := normalizeTemplateID(curID)
		if normID == "" || seen[normID] {
			return nil
		}
		tpl, ok := tplDefs[normID]
		if !ok {
			return nil
		}
		seen[normID] = true
		defer delete(seen, normID)
		tplContent, err := session.Reader.PageContentContext(ctx, ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return nil
		}
		for order := range 3 {
			for _, subRef := range tplContent.Template {
				subNorm := normalizeTemplateID(subRef.TemplateID)
				if subNorm == "" || seen[subNorm] {
					continue
				}
				subTpl, exists := tplDefs[subNorm]
				if !exists || templateLayerOrder(subRef, subTpl) != order {
					continue
				}
				if err := walk(subRef.TemplateID); err != nil {
					return err
				}
			}
			for _, layer := range tplContent.Content.Layer {
				if webuiLayerOrder(layer.Type) != order {
					continue
				}
				objs := layer.Objects
				if len(objs) == 0 {
					continue
				}
				baseIdx := len(out)
				if len(layer.PageBlock) == 0 {
					container := strconv.Itoa(baseIdx)
					count := len(objs)
					for pos, obj := range objs {
						out = append(out, liteTemplateObject{object: obj, position: pos, count: count, container: container})
					}
					continue
				}
				owners := assignLayerContainerKeys(objs, layer.PageBlock)
				containers := make(map[int]string)
				counts := make(map[int]int)
				for pos, obj := range objs {
					owner := owners[pos]
					container, exists := containers[owner]
					if !exists {
						container = strconv.Itoa(baseIdx + pos)
						containers[owner] = container
					}
					out = append(out, liteTemplateObject{object: obj, position: counts[owner], container: container})
					counts[owner]++
				}
				for pos := range objs {
					out[baseIdx+pos].count = counts[owners[pos]]
				}
			}
		}
		return nil
	}
	if err := walk(tplID); err != nil {
		return nil, err
	}
	return out, nil
}

// annotateSearchTemplateObjectIDsForSession 在指定阅读会话中为命中模板页内文字的搜索结果补充画布对象标识
// 入参: ctx 取消Context, session 阅读会话, editor 可选编辑器, withEditor 编辑器同步回调, results 搜索结果切片
func annotateSearchTemplateObjectIDsForSession(ctx context.Context, session *session, editor *ofdgo.Editor, withEditor func(func()), results []pageSearchMatch) {
	if len(results) == 0 || session == nil || session.Reader == nil || session.doc == nil || len(session.doc.CommonData.TemplatePage) == 0 {
		return
	}
	tplDefs := make(map[string]ofdgo.TemplatePage, len(session.doc.CommonData.TemplatePage))
	for _, tpl := range session.doc.CommonData.TemplatePage {
		if normID := normalizeTemplateID(tpl.ID); normID != "" {
			if _, exists := tplDefs[normID]; !exists {
				tplDefs[normID] = tpl
			}
		}
	}
	if len(tplDefs) == 0 {
		return
	}
	byPage := make(map[int][]int)
	pageOrder := make([]int, 0)
	for i := range results {
		p := results[i].Page
		if _, exists := byPage[p]; !exists {
			pageOrder = append(pageOrder, p)
		}
		byPage[p] = append(byPage[p], i)
	}
	type tplTextCandidate struct {
		canvasID string
		rawID    string
		box      ofdgo.Box
	}
	tplCandidatesCache := make(map[string][]tplTextCandidate)
	var revision uint64
	if editor != nil && withEditor != nil {
		withEditor(func() { revision = editor.Revision() })
	}
	loadTplCandidates := func(page int, tplID string) []tplTextCandidate {
		normID := normalizeTemplateID(tplID)
		if cached, ok := tplCandidatesCache[normID]; ok {
			return cached
		}
		keyPrefix := "template:" + url.QueryEscape(tplID) + "/"
		var list []tplTextCandidate
		if editor != nil && withEditor != nil {
			var members []ofdgo.CompositeMember
			var memErr error
			if cached, ok := session.editorObjCache.getTemplateMembers(revision, normID); ok {
				members = cached
			} else {
				withEditor(func() {
					members, memErr = editor.CompositeObjectsContext(ctx, page, ofdgo.ObjectPath{Template: tplID})
					if memErr == nil {
						session.editorObjCache.setTemplateMembers(revision, normID, members)
					}
				})
			}
			if memErr == nil {
				for idx, m := range members {
					cid := keyPrefix + strconv.Itoa(idx)
					if m.Object.Type == "TextObject" && m.Object.TextObject != nil && m.Object.TextObject.ID != "" {
						list = append(list, tplTextCandidate{canvasID: cid, rawID: m.Object.TextObject.ID, box: m.Bounds})
					} else if m.Object.Type == "CompositeObject" && m.Object.CompositeObject != nil {
						var subs []ofdgo.CompositeMember
						var subErr error
						withEditor(func() {
							subs, subErr = editor.CompositeObjectsContext(ctx, page, ofdgo.ObjectPath{Template: tplID, Children: []int{idx}})
						})
						if subErr == nil {
							for _, sub := range subs {
								if sub.Object.Type == "TextObject" && sub.Object.TextObject != nil && sub.Object.TextObject.ID != "" {
									list = append(list, tplTextCandidate{canvasID: cid, rawID: sub.Object.TextObject.ID, box: sub.Bounds})
								}
							}
						}
					}
				}
			}
		} else if _, ok := tplDefs[normID]; ok {
			if flatObjs, err := collectTemplateFlatObjectsForSession(ctx, session, tplDefs, tplID, map[string]bool{}); err == nil {
				for cursor, entry := range flatObjs {
					obj := entry.object
					if obj.Type == "TextObject" && obj.TextObject != nil && obj.TextObject.ID != "" {
						box, _ := ofdgo.ParseBox(obj.TextObject.Boundary)
						list = append(list, tplTextCandidate{canvasID: keyPrefix + strconv.Itoa(cursor), rawID: obj.TextObject.ID, box: box})
					}
				}
			}
		}
		tplCandidatesCache[normID] = list
		return list
	}
	for _, page := range pageOrder {
		if ctx.Err() != nil {
			return
		}
		content, err := session.pageContent(page)
		if err != nil || content == nil || len(content.Template) == 0 {
			continue
		}
		pageBox, err := session.pageBox(page, content)
		if err != nil {
			continue
		}
		bodyBoxes := make(map[string][]ofdgo.Box)
		for _, layer := range content.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type == "TextObject" && obj.TextObject != nil && obj.TextObject.ID != "" {
					box, _ := ofdgo.ParseBox(obj.TextObject.Boundary)
					bodyBoxes[obj.TextObject.ID] = append(bodyBoxes[obj.TextObject.ID], box)
				}
			}
		}
		var pageTplCandidates []tplTextCandidate
		seenTpl := make(map[string]bool, len(content.Template))
		for _, ref := range content.Template {
			normID := normalizeTemplateID(ref.TemplateID)
			if normID == "" || seenTpl[normID] {
				continue
			}
			seenTpl[normID] = true
			pageTplCandidates = append(pageTplCandidates, loadTplCandidates(page, ref.TemplateID)...)
		}
		if len(pageTplCandidates) == 0 {
			continue
		}
		matchBody := func(rawID string, boxes []ofdgo.Box) bool {
			for _, b := range bodyBoxes[rawID] {
				if webuiBoxesOverlapTarget(boxes, pageBox, b) {
					return true
				}
			}
			return false
		}
		resolvePart := func(rawID string, boxes []ofdgo.Box) string {
			if rawID == "" || matchBody(rawID, boxes) {
				return ""
			}
			for _, cand := range pageTplCandidates {
				if cand.rawID == rawID && webuiBoxesOverlapTarget(boxes, pageBox, cand.box) {
					return cand.canvasID
				}
			}
			return ""
		}
		for _, idx := range byPage[page] {
			r := &results[idx]
			if len(r.Parts) > 1 {
				mapped := make([]string, 0, len(r.Parts))
				seenMapped := make(map[string]bool, len(r.Parts))
				anyTpl := false
				for _, part := range r.Parts {
					id := resolvePart(part.ID, r.Boxes)
					if id != "" {
						anyTpl = true
					} else {
						id = part.ID
					}
					if id != "" && !seenMapped[id] {
						seenMapped[id] = true
						mapped = append(mapped, id)
					}
				}
				if anyTpl && len(mapped) > 0 {
					r.ObjectID = mapped[0]
					if len(mapped) > 1 {
						r.ObjectIDs = mapped
					}
				}
				continue
			}
			rawID := r.ID
			if rawID == "" && len(r.Parts) == 1 {
				rawID = r.Parts[0].ID
			}
			if mapped := resolvePart(rawID, r.Boxes); mapped != "" {
				r.ObjectID = mapped
			}
		}
	}
}

// editorSummary 获取当前编辑文档状态
// 返回: editorInfo 文档信息
func (e *businessEngine) editorSummary() editorInfo {
	return e.editorSummaryWithFocus(nil)
}

// editorSummaryWithFocus 获取当前编辑文档状态并仅精算指定可视页的能力位
// 入参: focusPages 需精确计算页面能力的可视页码列表
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryWithFocus(focusPages []int) editorInfo {
	if e.currentEditor != nil && e.currentSession != nil {
		rev := e.currentEditor.Revision()
		if rev != e.currentSession.revision {
			e.currentSession.revision = rev
			e.currentSession.bumpEditRevision()
		}
	}
	return e.editorSummaryPagesWithFocus(nil, focusPages)
}

// editorState 获取编辑器完整状态，供增量摘要基准失配后重新同步
// 入参: args 浏览器参数
// 返回: any 完整文档与编辑状态, error 未进入编辑状态
func (e *businessEngine) editorState(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	return e.editorSummary(), nil
}

// editorSummaryPages 获取完整编辑状态或指定页面的增量状态
// 入参: indexes 增量页码，nil表示完整状态
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryPages(indexes []int) editorInfo {
	return e.editorSummaryPagesWithFocus(indexes, nil)
}

// editorSummaryPagesWithFocus 获取完整或增量编辑状态，全书摘要仅精算可视1至2页能力其余页乐观懒填充
// 入参: indexes 增量页码，nil表示完整状态, focusPages 当前可视页码列表
// 返回: editorInfo 文档与编辑状态
func (e *businessEngine) editorSummaryPagesWithFocus(indexes []int, focusPages []int) editorInfo {
	if e.currentEditor != nil && e.currentSession != nil {
		rev := e.currentEditor.Revision()
		if rev != e.currentSession.revision {
			e.currentSession.revision = rev
			e.currentSession.bumpEditRevision()
		}
	}
	info := editorInfo{
		documentInfo:     e.currentSession.summary(indexes),
		Revision:         e.currentEditor.Revision(),
		CanUndo:          e.currentEditor.CanUndo(),
		CanRedo:          e.currentEditor.CanRedo(),
		PendingSource:    e.currentEditor != nil && e.currentEditor.HasPendingSource(),
		Changes:          e.currentEditor.Changes(),
		Incremental:      indexes != nil,
		DetailsUnchanged: indexes != nil && e.currentSession.detailsUnchanged,
		BaseRevision:     e.currentSession.baseRevision,
	}
	if !e.currentSession.doc.Permissions.Edit {
		info.EditWarnings = append(info.EditWarnings, "原文件声明不允许编辑")
	}
	if slices.ContainsFunc(e.currentSession.Reader.OFD().DocBody, func(body ofdgo.DocBody) bool { return body.Signatures != "" }) {
		info.EditWarnings = append(info.EditWarnings, "修改文档可能使原签名失效")
	}
	capCount := len(info.Pages)
	if indexes == nil {
		capCount = info.PageCount
	}
	if capCount > 0 {
		if e.currentSession.doc.CommonData.DefaultCS == 0 {
			fullMask := e.pageCapabilityMask(ofdgo.PageCapabilities{Insert: true, Copy: true, Delete: true, Move: true, Resize: true})
			if indexes == nil && capCount > sparsePageCapabilityThreshold {
				info.PageCapabilities = nil
				info.PageCapabilityCount = capCount
				info.PageCapabilityDefault = fullMask
				info.PageCapabilityOverrides = nil
			} else {
				caps := make([]uint, capCount)
				for i := range caps {
					caps[i] = fullMask
				}
				info.PageCapabilities = caps
				info.PageCapabilityCount = 0
				info.PageCapabilityDefault = 0
				info.PageCapabilityOverrides = nil
			}
		} else {
			ctx := e.operationContext()
			totalPages := info.PageCount
			if len(e.currentSession.pageCapCache) != totalPages {
				e.currentSession.pageCapCache = make([]uint, totalPages)
			}
			if indexes != nil {
				caps := make([]uint, capCount)
				pageIndexes := make([]int, len(info.Pages))
				for i := range info.Pages {
					pageIndexes[i] = info.Pages[i].Index
				}
				if capabilities, err := e.currentEditor.PageCapabilitiesBatchContext(ctx, pageIndexes); err == nil {
					for i := 0; i < len(capabilities) && i < len(caps); i++ {
						mask := e.pageCapabilityMask(capabilities[i])
						caps[i] = mask
						if idx := pageIndexes[i]; idx >= 0 && idx < len(e.currentSession.pageCapCache) {
							e.currentSession.pageCapCache[idx] = mask | pageCapabilityValidBit
						}
					}
				}
				info.PageCapabilities = caps
				info.PageCapabilityCount = 0
				info.PageCapabilityDefault = 0
				info.PageCapabilityOverrides = nil
			} else {
				defaultInsert := false
				if cs, err := e.currentSession.Reader.ColorSpace(ctx, strconv.FormatUint(e.currentSession.doc.CommonData.DefaultCS, 10)); err == nil && cs != nil {
					defaultInsert = cs.Type == "" || strings.EqualFold(cs.Type, "RGB")
				}
				defaultMask := e.pageCapabilityMask(ofdgo.PageCapabilities{Insert: defaultInsert, Copy: true, Delete: true, Move: true, Resize: true})
				targets := focusPages
				if len(targets) == 0 {
					targets = []int{0}
				}
				seen := make(map[int]bool, len(targets))
				var pendingIndexes []int
				for _, idx := range targets {
					if idx < 0 || idx >= capCount || seen[idx] {
						continue
					}
					seen[idx] = true
					if e.currentSession.pageCapCache[idx]&pageCapabilityValidBit == 0 {
						pendingIndexes = append(pendingIndexes, idx)
					}
				}
				if len(pendingIndexes) > 0 {
					if capabilities, err := e.currentEditor.PageCapabilitiesBatchContext(ctx, pendingIndexes); err == nil {
						for i := 0; i < len(capabilities) && i < len(pendingIndexes); i++ {
							mask := e.pageCapabilityMask(capabilities[i])
							idx := pendingIndexes[i]
							e.currentSession.pageCapCache[idx] = mask | pageCapabilityValidBit
						}
					}
				}
				if capCount <= sparsePageCapabilityThreshold {
					caps := make([]uint, capCount)
					for i := range capCount {
						if cached := e.currentSession.pageCapCache[i]; cached&pageCapabilityValidBit != 0 {
							caps[i] = cached &^ pageCapabilityValidBit
							continue
						}
						caps[i] = defaultMask
					}
					packEditorPageCapabilities(&info, caps)
				} else {
					diffCount := 0
					for i := range capCount {
						if cached := e.currentSession.pageCapCache[i]; cached&pageCapabilityValidBit != 0 {
							if (cached &^ pageCapabilityValidBit) != defaultMask {
								diffCount++
							}
						}
					}
					if diffCount*4 < capCount {
						info.PageCapabilities = nil
						info.PageCapabilityCount = capCount
						info.PageCapabilityDefault = defaultMask
						if diffCount > 0 {
							overrides := make(map[int]uint, diffCount)
							for i := range capCount {
								if cached := e.currentSession.pageCapCache[i]; cached&pageCapabilityValidBit != 0 {
									if mask := cached &^ pageCapabilityValidBit; mask != defaultMask {
										overrides[i] = mask
									}
								}
							}
							info.PageCapabilityOverrides = overrides
						} else {
							info.PageCapabilityOverrides = nil
						}
					} else {
						caps := make([]uint, capCount)
						for i := range capCount {
							if cached := e.currentSession.pageCapCache[i]; cached&pageCapabilityValidBit != 0 {
								caps[i] = cached &^ pageCapabilityValidBit
								continue
							}
							caps[i] = defaultMask
						}
						packEditorPageCapabilities(&info, caps)
					}
				}
			}
		}
	}
	return info
}

// pageCapabilityMask 按插入、复制、删除、移动和尺寸的固定顺序编码页面能力，避免重复传输字段名
// 入参: capability 页面能力
// 返回: uint 能力位标记
func (e *businessEngine) pageCapabilityMask(capability ofdgo.PageCapabilities) uint {
	var mask uint
	for i, enabled := range [...]bool{capability.Insert, capability.Copy, capability.Delete, capability.Move, capability.Resize} {
		if enabled {
			mask |= 1 << i
		}
	}
	return mask
}

// restoreEditor 撤销或重做并更新预览
// 入参: redo 是否重做
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) restoreEditor(redo bool) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	apply := e.currentEditor.Undo
	if redo {
		apply = e.currentEditor.Redo
	}
	if !apply() {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// withEditor 在需要并发保护时短持编辑器只读锁执行回调
// 入参: fn 编辑器只读回调
func (e *businessEngine) withEditor(fn func()) {
	if e.editorLock != nil {
		e.editorLock.Lock()
		defer e.editorLock.Unlock()
	}
	fn()
}

// editorObjects 提供编辑画布的对象范围、文字排版及原始图片边界
// 入参: index 页面索引, text 页面文字
// 返回: []any 对象区域, error 错误信息
func (e *businessEngine) editorObjects(index int, text *ofdgo.PageText) ([]any, error) {
	objects := []any{}
	if e.currentEditor == nil || !e.currentSession.editing {
		return objects, nil
	}
	ctx := e.operationContext()
	var page *ofdgo.PageContent
	var info map[string]ofdgo.ObjectInfo
	var stamps []ofdgo.SignatureStampCapability
	var barcodes []ofdgo.BarcodeInfo
	var revision uint64
	var err error
	e.withEditor(func() {
		if !sameRenderBackends(e.currentEditor.Backends(), e.currentSession.Renderer.Backends()) {
			e.currentEditor.SetRenderBackends(e.currentSession.Renderer.Backends())
		}
		revision = e.currentEditor.Revision()
		page, err = e.currentEditor.PageContext(ctx, index)
		if err != nil {
			return
		}
		info, err = e.currentEditor.PageObjectInfo(index)
		if err != nil {
			return
		}
		stamps, err = e.currentEditor.PageSignatureStampCapabilities(index)
		if err == nil {
			barcodes, _ = e.currentEditor.PageBarcodes(index)
		}
	})
	if err != nil {
		return nil, err
	}
	barcodesByID := indexBarcodes(barcodes)
	type editorTemplateMembers struct {
		id         string
		normID     string
		tplPage    ofdgo.Page
		members    []ofdgo.CompositeMember
		fontLookup func(string) string
	}
	var templateGroups []editorTemplateMembers
	if len(page.Template) > 0 && e.currentSession.doc != nil && len(e.currentSession.doc.CommonData.TemplatePage) > 0 {
		tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
		seenTemplates := make(map[string]bool, len(page.Template))
		for order := range 3 {
			for _, ref := range page.Template {
				normID := normalizeTemplateID(ref.TemplateID)
				if normID == "" || seenTemplates[normID] {
					continue
				}
				tpl, ok := tplDefs[normID]
				if !ok || templateLayerOrder(ref, tpl) != order {
					continue
				}
				seenTemplates[normID] = true
				templateGroups = append(templateGroups, editorTemplateMembers{id: ref.TemplateID, normID: normID, tplPage: ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}})
			}
		}
	}
	var missingTemplates []int
	for i := range templateGroups {
		if members, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, templateGroups[i].normID); ok {
			templateGroups[i].members = members
		} else {
			missingTemplates = append(missingTemplates, i)
		}
	}
	if len(missingTemplates) > 0 {
		e.withEditor(func() {
			for _, tplIdx := range missingTemplates {
				if err = ctx.Err(); err != nil {
					return
				}
				group := &templateGroups[tplIdx]
				if members, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, group.normID); ok {
					group.members = members
					continue
				}
				members, tplErr := e.currentEditor.CompositeObjectsContext(ctx, index, ofdgo.ObjectPath{Template: group.id})
				if tplErr != nil {
					if ctx.Err() != nil || errors.Is(tplErr, context.Canceled) || errors.Is(tplErr, context.DeadlineExceeded) {
						err = tplErr
						return
					}
					continue
				}
				e.currentSession.editorObjCache.setTemplateMembers(revision, group.normID, members)
				group.members = members
			}
		})
		if err != nil {
			return nil, err
		}
	}
	sessionPage, _ := e.currentSession.pageContent(index)
	if sessionPage == nil {
		sessionPage = page
	}
	defer e.currentSession.Renderer.BindPageResources(sessionPage)()
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	pageBasePath := ""
	if e.currentSession.doc != nil && index >= 0 && index < len(e.currentSession.doc.Pages.Page) {
		pageBasePath = e.currentSession.Reader.ResPath(e.currentSession.doc.Pages.Page[index].BaseLoc)
	}
	pageResDigest := resFilesDigestBase(e.currentSession.Reader, pageBasePath, sessionPage.PageRes)
	renderAnnots := e.currentSession.Renderer.RenderAnnotations()
	if cachedSnapshot, hit := e.currentSession.editorObjCache.getPageSnapshot(index, revision, renderAnnots, pageBox, pageResDigest); hit {
		return cachedSnapshot, nil
	}
	prevCache := e.currentSession.editorObjCache.get(index, pageBox, pageResDigest)
	nextCache := &editorPageObjectCache{pageBox: pageBox, pageResDigest: pageResDigest, entries: make(map[string]editorCachedGeometry)}
	var docResComputed bool
	var docResDigest [32]byte
	getDocResDigest := func() [32]byte {
		if !docResComputed {
			docResComputed = true
			if cachedDigest, hit := e.currentSession.editorObjCache.getDocResDigest(revision); hit {
				docResDigest = cachedDigest
				return docResDigest
			}
			if e.currentSession.doc != nil {
				paths := make([]string, 0, len(e.currentSession.doc.CommonData.PublicRes)+len(e.currentSession.doc.CommonData.DocumentRes))
				paths = append(paths, e.currentSession.doc.CommonData.PublicRes...)
				paths = append(paths, e.currentSession.doc.CommonData.DocumentRes...)
				docResDigest = resFilesDigest(e.currentSession.Reader, paths)
				e.currentSession.editorObjCache.setDocResDigest(revision, docResDigest)
			}
		}
		return docResDigest
	}
	type resolvedDrawParamEntry struct {
		param *ofdgo.DrawParam
		ok    bool
	}
	drawParams := make(map[string]resolvedDrawParamEntry)
	resolveDrawParam := func(id string) (*ofdgo.DrawParam, bool, error) {
		if id == "" {
			return nil, true, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if cached, exists := drawParams[id]; exists {
			return cached.param, cached.ok, nil
		}
		param, ok := e.currentSession.Renderer.ResolvedDrawParam(id)
		drawParams[id] = resolvedDrawParamEntry{param: param, ok: ok}
		return param, ok, nil
	}
	computeDrawDigest := func(layerDP, objDP string, clips *ofdgo.Clips) ([32]byte, bool, bool, error) {
		clipDPs, hasClipText := appendClipDrawParams(nil, clips)
		if layerDP == "" && objDP == "" && len(clipDPs) == 0 {
			return [32]byte{}, hasClipText, true, nil
		}
		if len(clipDPs) == 0 {
			if cached, hit := e.currentSession.editorObjCache.getDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}); hit {
				return cached.digest, hasClipText, cached.ok, nil
			}
		}
		lp, lpOK, dpErr := resolveDrawParam(layerDP)
		if dpErr != nil {
			return [32]byte{}, false, false, dpErr
		}
		if !lpOK {
			if len(clipDPs) == 0 {
				e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{ok: false})
			}
			return [32]byte{}, hasClipText, false, nil
		}
		op, opOK, dpErr := resolveDrawParam(objDP)
		if dpErr != nil {
			return [32]byte{}, false, false, dpErr
		}
		if !opOK {
			if len(clipDPs) == 0 {
				e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{ok: false})
			}
			return [32]byte{}, hasClipText, false, nil
		}
		h := sha256.New()
		_, _ = h.Write([]byte(layerDP))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(objDP))
		_, _ = h.Write([]byte{0})
		writeDrawParamHash(h, "L", lp)
		writeDrawParamHash(h, "O", op)
		for _, dp := range clipDPs {
			cp, cpOK, clipErr := resolveDrawParam(dp)
			if clipErr != nil {
				return [32]byte{}, false, false, clipErr
			}
			if !cpOK {
				return [32]byte{}, hasClipText, false, nil
			}
			_, _ = h.Write([]byte(dp))
			_, _ = h.Write([]byte{0})
			writeDrawParamHash(h, "C", cp)
		}
		var out [32]byte
		h.Sum(out[:0])
		if len(clipDPs) == 0 {
			e.currentSession.editorObjCache.setDrawDigest(revision, editorDrawDigestKey{layerDrawParam: layerDP, objDrawParam: objDP}, editorDrawDigestEntry{digest: out, ok: true})
		}
		return out, hasClipText, true, nil
	}
	textBoxes := make(map[string]ofdgo.Box)
	for _, run := range text.Runs {
		for _, box := range run.Boxes {
			if box.W <= 0 || box.H <= 0 {
				continue
			}
			prev, exists := textBoxes[run.ID]
			if !exists {
				textBoxes[run.ID] = box
				continue
			}
			x, y := math.Min(prev.X, box.X), math.Min(prev.Y, box.Y)
			textBoxes[run.ID] = ofdgo.Box{X: x, Y: y, W: math.Max(prev.X+prev.W, box.X+box.W) - x, H: math.Max(prev.Y+prev.H, box.Y+box.H) - y}
		}
	}
	type pendingTableSnapshot struct {
		table  ofdgo.Table
		frame  ofdgo.Box
		matrix ofdgo.Matrix
		layout ofdgo.TableLayout
	}
	var tableCandidates []string
	for _, layer := range page.Content.Layer {
		for _, object := range layer.Objects {
			if object.Type == "CompositeObject" && object.CompositeObject != nil && object.CompositeObject.Clips == nil {
				if id, ok := graphicObjectID(object); ok {
					if _, isBarcode := barcodesByID[id]; !isBarcode {
						tableCandidates = append(tableCandidates, id)
					}
				}
			}
		}
	}
	var tableSnapshots map[string]pendingTableSnapshot
	if len(tableCandidates) > 0 {
		var tableSnapErr error
		e.withEditor(func() {
			for i, cid := range tableCandidates {
				if i&63 == 0 {
					if tableSnapErr = ctx.Err(); tableSnapErr != nil {
						return
					}
				}
				if table, local, matrix, layout, tableErr := e.currentEditor.TableSnapshot(index, cid); tableErr == nil {
					if _, richErr := e.currentEditor.RichText(index, cid); richErr != nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						if tableSnapshots == nil {
							tableSnapshots = make(map[string]pendingTableSnapshot)
						}
						tableSnapshots[cid] = pendingTableSnapshot{table: table, frame: local, matrix: matrix, layout: layout}
					}
				}
			}
		})
		if tableSnapErr != nil {
			return nil, tableSnapErr
		}
	}
	type pendingEditorItem struct {
		item   map[string]any
		object ofdgo.GraphicObject
		id     string
		paint  bool
		scale  float64
	}
	var pending []pendingEditorItem
	for _, layer := range page.Content.Layer {
		for order, object := range layer.Objects {
			if order&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			id, ok := graphicObjectID(object)
			if !ok {
				continue
			}
			capability := info[id].Capabilities
			var box ofdgo.Box
			var contours []ofdgo.ObjectContour
			objDrawParam := ""
			var objClips *ofdgo.Clips
			cacheable := false
			needDocRes := false
			tableSnap, isTable := tableSnapshots[id]
			if !isTable {
				switch object.Type {
				case "PathObject":
					objDrawParam = object.PathObject.DrawParam
					objClips = object.PathObject.Clips
					cacheable = true
				case "ImageObject":
					objDrawParam = object.ImageObject.DrawParam
					objClips = object.ImageObject.Clips
					cacheable = true
				case "CompositeObject":
					objDrawParam = object.CompositeObject.DrawParam
					objClips = object.CompositeObject.Clips
					cacheable = true
					needDocRes = true
				}
			}
			var drawDigest [32]byte
			var curDocRes [32]byte
			if cacheable {
				var drawNeedDoc, drawOK bool
				var dpErr error
				drawDigest, drawNeedDoc, drawOK, dpErr = computeDrawDigest(layer.DrawParam, objDrawParam, objClips)
				if dpErr != nil {
					return nil, dpErr
				}
				if !drawOK {
					cacheable = false
				} else {
					needDocRes = needDocRes || drawNeedDoc
					if needDocRes {
						curDocRes = getDocResDigest()
					}
				}
			}
			cachedEntry, cacheHit := editorCachedGeometry{}, false
			if cacheable && prevCache != nil {
				if entry, exists := prevCache.entries[id]; exists && entry.layerDrawParam == layer.DrawParam && entry.drawDigest == drawDigest && (!needDocRes || (entry.hasDocRes && entry.docResDigest == curDocRes)) && equalGraphicObjectGeometry(entry.object, object) {
					cachedEntry, cacheHit = entry, true
				}
			}
			var geomErr error
			if isTable {
				box = tableSnap.matrix.TransformBox(tableSnap.frame)
			} else {
				switch object.Type {
				case "TextObject":
					box = textBoxes[id]
				default:
					if cacheHit {
						box, contours = cachedEntry.box, cachedEntry.contours
					} else {
						box, contours, geomErr = e.currentSession.Renderer.ObjectGeometryContext(ctx, object, layer.DrawParam)
						if geomErr == nil && hasOffset {
							if box.W > 0 && box.H > 0 {
								box.X += offsetX
								box.Y += offsetY
							}
							contours = translateContours(contours, offsetX, offsetY)
						}
					}
				}
			}
			if geomErr != nil {
				if ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded) {
					return nil, geomErr
				}
				continue
			}
			if box.W > 0 && box.H > 0 {
				position := info[id].Position
				item := map[string]any{"id": id, "type": object.Type, "x": box.X, "y": box.Y, "width": box.W, "height": box.H, "order": order, "position": position.Index, "count": position.Count, "container": position.Container, "angle": objectAngle(object),
					"capabilities": e.editorCapabilities(capability, object.Type)}
				scale := 1.0
				if object.Type == "PathObject" {
					scale = e.editorPathScale(*object.PathObject)
				}
				outlineCached, hasOutlineCached := "", false
				var frameBoxCached ofdgo.Box
				var frameMatrixCached ofdgo.Matrix
				hasFrameCached, frameChecked := false, false
				if object.Type == "PathObject" {
					path := object.PathObject
					kind, geometry := path.Shape()
					if capability.Update && (kind == "" || kind.IsFramed()) {
						if frameKind, box, matrix := path.ShapeFrame(); frameKind != "" && (kind == "" || !shapeMatrixUpright(matrix)) {
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(box), "matrix": e.editorMatrix(matrix)}
							kind = ""
						}
					}
					if kind != "" && capability.Update {
						if hasOffset {
							geometry.X += offsetX
							geometry.Y += offsetY
						}
						item["shape"] = string(kind)
						item["geometry"] = map[string]any{"x": geometry.X, "y": geometry.Y, "width": geometry.W, "height": geometry.H}
					} else if item["oriented"] == nil {
						if cacheHit && cachedEntry.hasOutline {
							item["outline"] = cachedEntry.outline
							outlineCached, hasOutlineCached = cachedEntry.outline, true
						} else if outline, err := e.currentSession.Renderer.PathOutline(*path); err == nil {
							if hasOffset {
								outline = translateSVGPath(outline, offsetX, offsetY)
							}
							item["outline"] = outline
							outlineCached, hasOutlineCached = outline, true
						}
						if cacheHit && cachedEntry.frameCached {
							frameBoxCached, frameMatrixCached, hasFrameCached, frameChecked = cachedEntry.frameBox, cachedEntry.frameMatrix, cachedEntry.hasFrame, true
						} else if boundary, bErr := ofdgo.ParseBox(path.Boundary); bErr == nil {
							matrix := ofdgo.TranslationMatrix(boundary.X, boundary.Y).Multiply(ofdgo.NewMatrix(path.CTM))
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							if localBox, ok := pathContourFrame(matrix, contours); ok {
								frameBoxCached, frameMatrixCached, hasFrameCached = localBox, matrix, true
							}
							frameChecked = true
						}
						if hasFrameCached {
							item["frame"] = map[string]any{"box": e.editorBox(frameBoxCached), "matrix": e.editorMatrix(frameMatrixCached)}
						}
					}
				}
				if cacheable {
					nextCache.entries[id] = editorCachedGeometry{object: object, layerDrawParam: layer.DrawParam, drawDigest: drawDigest, hasDocRes: needDocRes, docResDigest: curDocRes, box: box, contours: contours, outline: outlineCached, hasOutline: hasOutlineCached, frameBox: frameBoxCached, frameMatrix: frameMatrixCached, hasFrame: hasFrameCached, frameCached: frameChecked}
				}
				if !isTable && (object.Type == "PathObject" || object.Type == "ImageObject" || object.Type == "CompositeObject") {
					paths := make([]any, len(contours))
					for i, contour := range contours {
						paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
					}
					item["contours"] = paths
				}
				if object.Type == "ImageObject" && capability.Update {
					full, err := object.ImageObject.ImageBounds()
					if err != nil {
						return nil, err
					}
					if hasOffset {
						full.X += offsetX
						full.Y += offsetY
					}
					item["imageBounds"] = e.editorBox(full)
				}
				if object.Type == "ImageObject" {
					item["imageResource"] = object.ImageObject.ResourceID
				}
				if object.Type == "TextObject" {
					item["bounds"] = e.editorBox(box)
					value, layout := object.TextObject.TextLayout()
					item["text"], item["font"], item["fontName"], item["size"] = value, object.TextObject.Font, e.pageFontName(index, object.TextObject.Font), object.TextObject.Size
					item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
					item["letterSpacing"] = layout.LetterSpacing
					item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
					if capability.Reflow {
						frame, err := object.TextObject.TextFrame()
						if err != nil {
							return nil, err
						}
						boundary, _ := ofdgo.ParseBox(object.TextObject.Boundary)
						matrix := ofdgo.TranslationMatrix(boundary.X+offsetX, boundary.Y+offsetY).Multiply(ofdgo.NewMatrix(object.TextObject.CTM))
						inverse, _ := matrix.Invert()
						local := inverse.TransformBox(box)
						width := math.Max(object.TextObject.Size, local.X+local.W)
						if capability.LayoutKnown {
							item["paragraphWidth"] = frame.W
							width = frame.W
						}
						frame = ofdgo.Box{W: width, H: math.Max(object.TextObject.Size, local.Y+local.H)}
						item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix)}
						if capability.LayoutKnown {
							bounds := matrix.TransformBox(frame)
							item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
						}
					}
					if codes := object.TextObject.TextCode; len(codes) > 1 {
						first, _ := strconv.ParseFloat(codes[0].Y, 64)
						second, _ := strconv.ParseFloat(codes[1].Y, 64)
						item["lineHeight"] = second - first
					}
				}
				pending = append(pending, pendingEditorItem{item: item, object: object, id: id, paint: capability.Paint, scale: scale})
				objects = append(objects, item)
			}
		}
	}
	if len(nextCache.entries) > 0 {
		e.currentSession.editorObjCache.set(index, nextCache)
	} else {
		e.currentSession.editorObjCache.delete(index)
	}
	type pendingTemplateItem struct {
		item       map[string]any
		member     ofdgo.CompositeMember
		templateID string
		fontLookup func(string) string
	}
	var pendingTemplates []pendingTemplateItem
	for i := range templateGroups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := &templateGroups[i]
		if len(group.members) == 0 {
			continue
		}
		group.fontLookup = e.templateFontLookup(ctx, revision, group.id, group.tplPage)
		key := "template:" + url.QueryEscape(group.id)
		for memberIdx, member := range group.members {
			item, buildErr := e.buildCompositeMemberBase(index, revision, key, memberIdx, member, offsetX, offsetY, hasOffset, shift, group.id, group.id, group.fontLookup)
			if buildErr != nil {
				return nil, buildErr
			}
			if item != nil {
				pendingTemplates = append(pendingTemplates, pendingTemplateItem{item: item, member: member, templateID: group.id, fontLookup: group.fontLookup})
				objects = append(objects, item)
			}
		}
	}
	if len(pending) > 0 || len(pendingTemplates) > 0 {
		var appearErr error
		e.withEditor(func() {
			for i, entry := range pending {
				if i&63 == 0 {
					if appearErr = ctx.Err(); appearErr != nil {
						return
					}
				}
				e.editorAppearance(entry.item, entry.object, entry.paint, entry.scale)
				if entry.object.Type == "ImageObject" && entry.object.ImageObject != nil {
					if sz, imgErr := e.currentEditor.PageImageSize(index, entry.object.ImageObject.ResourceID); imgErr == nil && sz.X > 0 && sz.Y > 0 {
						entry.item["imageWidth"] = sz.X
						entry.item["imageHeight"] = sz.Y
					}
				}
				if entry.object.Type == "CompositeObject" {
					if tableSnap, isTable := tableSnapshots[entry.id]; isTable {
						e.editorTable(entry.item, entry.object, tableSnap.table, index, tableSnap.frame, tableSnap.matrix, tableSnap.layout)
					} else if bc, isBarcode := barcodesByID[entry.id]; isBarcode {
						applyEditorBarcode(entry.item, bc, compositeObjectHasTransform(entry.object))
					} else if value, richErr := e.currentEditor.RichText(index, entry.id); richErr == nil {
						if local, matrix, frameErr := e.currentEditor.RichTextFrame(index, entry.id); frameErr == nil {
							if hasOffset {
								matrix = shift.Multiply(matrix)
							}
							e.editorRichText(entry.item, entry.object, value, index, local, matrix)
						}
					}
				}
			}
			for i, entry := range pendingTemplates {
				if i&63 == 0 {
					if appearErr = ctx.Err(); appearErr != nil {
						return
					}
				}
				e.editorAppearance(entry.item, entry.member.Object, entry.member.Capabilities.Paint, entry.member.StrokeScale)
				if entry.member.Object.Type == "ImageObject" && entry.member.Object.ImageObject != nil {
					if sz, imgErr := e.currentEditor.ImageSizeAt(index, ofdgo.ObjectPath{Template: entry.templateID}, entry.member.Object.ImageObject.ResourceID); imgErr == nil && sz.X > 0 && sz.Y > 0 {
						entry.item["imageWidth"] = sz.X
						entry.item["imageHeight"] = sz.Y
					}
				}
				if entry.member.Object.Type == "CompositeObject" && entry.member.Object.CompositeObject != nil {
					if table, frame, matrix, layout, tableErr := e.currentEditor.CompositeTableSnapshot(index, entry.member); tableErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorTableScoped(entry.item, entry.member.Object, table, index, revision, frame, matrix, layout, entry.templateID, entry.fontLookup)
					} else if value, frame, matrix, richErr := e.currentEditor.CompositeRichText(index, entry.member); richErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichTextScoped(entry.item, entry.member.Object, value, index, revision, frame, matrix, entry.templateID, entry.fontLookup)
					}
				}
			}
		})
		if appearErr != nil {
			return nil, appearErr
		}
	}
	for _, entry := range pendingTemplates {
		if entry.item["richText"] != nil {
			if fontID, ok := entry.item["font"].(string); ok {
				entry.item["fontName"] = e.resolveFontName(index, revision, entry.templateID, fontID, entry.fontLookup)
			}
		}
	}
	annotations, err := e.currentSession.Reader.PageAnnotationsContext(ctx, page.ID)
	if err != nil {
		return nil, err
	}
	for _, annotation := range annotations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if annotation.Visible != nil && !*annotation.Visible {
			continue
		}
		var appearanceObjects []ofdgo.GraphicObject
		var appearanceBoundary string
		if annotation.Appearance != nil {
			appearanceObjects = annotation.Appearance.Objects
			appearanceBoundary = annotation.Appearance.Boundary
		}
		box, contours, err := e.currentSession.Renderer.AnnotationGeometryContext(ctx, annotation)
		if err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		}
		hasVisibleAppearance := annotationHasVisibleAppearance(appearanceObjects)
		capabilities := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasVisibleAppearance}
		if err != nil {
			capabilities["transform"], capabilities["arrange"], capabilities["children"] = false, false, false
			capabilities["reason"], capabilities["reasonCode"] = err.Error(), "invalidObject"
		}
		if box.W <= 0 || box.H <= 0 {
			box, _ = ofdgo.ParseBox(appearanceBoundary)
		}
		if hasOffset {
			if box.W > 0 && box.H > 0 {
				box.X += offsetX
				box.Y += offsetY
			}
			contours = translateContours(contours, offsetX, offsetY)
		}
		paths := make([]any, len(contours))
		for i, contour := range contours {
			paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
		}
		alpha, mixed := 255, false
		for i, object := range appearanceObjects {
			value := graphicObjectAlpha(object)
			current := 255
			if value != nil {
				current = *value
			}
			if i == 0 {
				alpha = current
			} else if current != alpha {
				mixed = true
			}
		}
		annotAngle := 0.0
		if len(appearanceObjects) > 0 {
			annotAngle = objectAngle(appearanceObjects[0])
			for _, obj := range appearanceObjects[1:] {
				if math.Abs(objectAngle(obj)-annotAngle) > 0.05 {
					annotAngle = 0
					break
				}
			}
		}
		item := map[string]any{"id": "annotation:" + annotation.ID, "type": "Annotation", "annotationType": annotation.Type,
			"x": box.X, "y": box.Y, "width": box.W, "height": box.H, "angle": annotAngle, "remark": annotation.Remark, "creator": annotation.Creator,
			"alpha": alpha, "alphaMixed": mixed, "capabilities": capabilities}
		if len(appearanceObjects) == 0 && strings.TrimSpace(annotation.Remark) != "" {
			item["note"] = true
		} else {
			item["contours"] = paths
			if !hasVisibleAppearance {
				item["passive"] = true
			}
		}
		objects = append(objects, item)
	}
	var stampDetails map[string]ofdgo.SignatureStampDetail
	if len(stamps) > 0 {
		var details []ofdgo.SignatureStampDetail
		var detailErr error
		e.withEditor(func() {
			details, detailErr = e.currentEditor.PageSignatureStampDetails(ctx, index)
		})
		if detailErr != nil && (ctx.Err() != nil || errors.Is(detailErr, context.Canceled) || errors.Is(detailErr, context.DeadlineExceeded)) {
			return nil, detailErr
		}
		if detailErr == nil && len(details) > 0 {
			stampDetails = make(map[string]ofdgo.SignatureStampDetail, len(details))
			for _, detail := range details {
				if detail.ID != "" && detail.SignatureID != "" {
					stampDetails[formatSignatureStampID(detail.Path)] = detail
				}
			}
		}
	}
	for _, item := range stamps {
		box := item.Stamp.Bounds()
		if item.Stamp.ID == "" || item.Stamp.SignatureID == "" || box.W <= 0 || box.H <= 0 {
			continue
		}
		if hasOffset {
			box.X += offsetX
			box.Y += offsetY
		}
		stampID := item.Stamp.ObjectID()
		entry := map[string]any{"id": stampID, "type": "Signature", "x": box.X, "y": box.Y, "width": box.W, "height": box.H,
			"capabilities": e.editorCapabilities(item.Capabilities, "Signature")}
		detail, hasDetail := stampDetails[stampID]
		e.applySignatureStampDetail(entry, detail, hasDetail, box, offsetX, offsetY, hasOffset)
		objects = append(objects, entry)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.currentSession.editorObjCache.setPageSnapshot(index, revision, renderAnnots, pageBox, pageResDigest, objects)
	return objects, nil
}

// editorObjectsLite 基于PageHitObjectsContext零深拷贝构建编辑画布轻量拾取热区，不计算轮廓或全页能力
// 入参: index 零基页面索引
// 返回: []any 轻量对象列表, error 提取或取消错误
func (e *businessEngine) editorObjectsLite(index int) ([]any, error) {
	objects, _, err := e.editorObjectsLiteFiltered(index, pageObjectsFilter{})
	return objects, err
}

// editorObjectsLiteFiltered 按可选类别过滤与分页参数就地构建编辑画布轻量拾取热区并跳过无关数据源
// 入参: index 零基页面索引, filter 过滤与分页参数
// 返回: []any 分页后的轻量对象列表, int 过滤后总条数, error 提取或取消错误
func (e *businessEngine) editorObjectsLiteFiltered(index int, filter pageObjectsFilter) ([]any, int, error) {
	objects := []any{}
	if e.currentEditor == nil || e.currentSession == nil || !e.currentSession.editing {
		return objects, 0, nil
	}
	ctx := e.operationContext()
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, 0, err
	}
	needContent := len(filter.kinds) == 0 || filter.kinds["text"] || filter.kinds["richText"] || filter.kinds["table"] || filter.kinds["path"] || filter.kinds["image"] || filter.kinds["composite"] || filter.kinds["barcode"] || filter.kinds["video"]
	needAnnot := len(filter.kinds) == 0 || filter.kinds["annotation"]
	needSig := len(filter.kinds) == 0 || filter.kinds["signature"]
	var hits []ofdgo.PageHitObject
	var stamps []ofdgo.SignatureStampCapability
	var rawStampDetails []ofdgo.SignatureStampDetail
	var barcodes []ofdgo.BarcodeInfo
	var tablesByID map[string][2]int
	var richTextsByID map[string]liteRichTextMeta
	var revision uint64
	var err error
	var detailErr error
	hasSig := needSig && e.currentSession.hasSignatureCandidates()
	e.withEditor(func() {
		revision = e.currentEditor.Revision()
		if needContent {
			hits, err = e.currentEditor.PageHitObjectsContext(ctx, index)
			if err != nil {
				return
			}
			if len(filter.kinds) == 0 || filter.kinds["composite"] || filter.kinds["barcode"] || filter.kinds["table"] || filter.kinds["richText"] {
				hasComposite := false
				for i := range hits {
					if hits[i].Type == "CompositeObject" {
						hasComposite = true
						break
					}
				}
				if hasComposite {
					barcodes, _ = e.currentEditor.PageBarcodes(index)
					bcSet := indexBarcodes(barcodes)
					for i := range hits {
						if hits[i].Type != "CompositeObject" || hits[i].ID == "" {
							continue
						}
						if _, isBC := bcSet[hits[i].ID]; isBC {
							continue
						}
						if tbl, tblErr := e.currentEditor.Table(index, hits[i].ID); tblErr == nil {
							rows, cols := tableDimensions(tbl)
							if tablesByID == nil {
								tablesByID = make(map[string][2]int)
							}
							tablesByID[hits[i].ID] = [2]int{rows, cols}
							continue
						}
						if rt, rtErr := e.currentEditor.RichText(index, hits[i].ID); rtErr == nil {
							if richTextsByID == nil {
								richTextsByID = make(map[string]liteRichTextMeta)
							}
							richTextsByID[hits[i].ID] = richTextSummary(rt.Runs)
						}
					}
				}
			}
		}
		if hasSig {
			stamps, err = e.currentEditor.PageSignatureStampCapabilities(index)
			if err == nil && len(stamps) > 0 {
				rawStampDetails, detailErr = e.currentEditor.PageSignatureStampDetails(ctx, index)
			}
		}
	})
	if err != nil {
		return nil, 0, err
	}
	barcodesByID := indexBarcodes(barcodes)
	if detailErr != nil && (ctx.Err() != nil || errors.Is(detailErr, context.Canceled) || errors.Is(detailErr, context.DeadlineExceeded)) {
		return nil, 0, detailErr
	}
	var stampDetails map[string]ofdgo.SignatureStampDetail
	if detailErr == nil && len(rawStampDetails) > 0 {
		stampDetails = make(map[string]ofdgo.SignatureStampDetail, len(rawStampDetails))
		for _, detail := range rawStampDetails {
			if detail.ID != "" && detail.SignatureID != "" {
				stampDetails[formatSignatureStampID(detail.Path)] = detail
			}
		}
	}
	sessionPage, pageErr := e.currentSession.pageContent(index)
	if pageErr != nil {
		return nil, 0, pageErr
	}
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, 0, err
	}
	var pageImageCropped map[string]bool
	if sessionPage != nil && rawOFDTypeMatchesFilter("ImageObject", filter.kinds) {
		for _, layer := range sessionPage.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type == "ImageObject" && obj.ImageObject != nil && obj.ImageObject.ID != "" && imageObjectCropped(obj.ImageObject) {
					if pageImageCropped == nil {
						pageImageCropped = make(map[string]bool)
					}
					pageImageCropped[obj.ImageObject.ID] = true
				}
			}
		}
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	total := 0
	inWindow := func() bool {
		return total >= filter.offset && (filter.limit <= 0 || len(objects) < filter.limit)
	}
	if filter.limit > 0 {
		objects = make([]any, 0, min(filter.limit, len(hits)+len(stamps)))
	} else {
		objects = make([]any, 0, len(hits)+len(stamps))
	}
	for i, hit := range hits {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		if !hit.Visible || hit.ID == "" || hit.Boundary.W <= 0 || hit.Boundary.H <= 0 {
			continue
		}
		if !rawOFDTypeMatchesFilter(hit.Type, filter.kinds) {
			continue
		}
		bc, isBarcode := barcodesByID[hit.ID]
		tblMeta, isTable := tablesByID[hit.ID]
		richMeta, isRichText := richTextsByID[hit.ID]
		if len(filter.kinds) > 0 {
			if hit.Type == "TextObject" {
				if !filter.kinds["text"] {
					continue
				}
			} else if hit.Type == "CompositeObject" {
				effKind := "composite"
				if isBarcode {
					effKind = "barcode"
				} else if isTable {
					effKind = "table"
				} else if isRichText {
					effKind = "richText"
				}
				if !filter.kinds[effKind] {
					continue
				}
			}
		}
		if inWindow() {
			x := hit.Boundary.X + offsetX
			y := hit.Boundary.Y + offsetY
			w := hit.Boundary.W
			h := hit.Boundary.H
			item := map[string]any{
				"id":           hit.ID,
				"type":         hit.Type,
				"x":            x,
				"y":            y,
				"width":        w,
				"height":       h,
				"box":          map[string]any{"x": x, "y": y, "width": w, "height": h},
				"layer":        hit.Layer,
				"order":        hit.Order,
				"angle":        hitObjectAngle(hit),
				"alpha":        hit.Alpha,
				"canEdit":      true,
				"canResize":    true,
				"canRotate":    true,
				"canDelete":    true,
				"capabilities": liteObjectCapabilities(hit.Type),
				"lite":         true,
			}
			if hit.Type == "TextObject" {
				item["text"] = hit.Text
				item["font"] = hit.Font
				item["size"] = hit.Size
			} else if hit.Type == "ImageObject" {
				item["cropped"] = pageImageCropped[hit.ID]
				item["canSaveImage"] = hit.ResourceID != ""
				if hit.ResourceID != "" {
					item["imageResource"] = hit.ResourceID
				}
			} else if hit.Type == "CompositeObject" {
				if isBarcode {
					applyEditorBarcode(item, bc, hit.HasCTM && barcodeMatrixHasTransform(hit.CTM))
				} else if isTable {
					item["table"] = map[string]any{"rows": tblMeta[0], "cols": tblMeta[1]}
				} else if isRichText {
					item["richText"] = true
					item["text"] = richMeta.text
					if richMeta.size > 0 {
						item["size"] = richMeta.size
					}
				}
			}
			objects = append(objects, item)
		}
		total++
	}
	if needContent && sessionPage != nil && len(sessionPage.Template) > 0 && e.currentSession.doc != nil && len(e.currentSession.doc.CommonData.TemplatePage) > 0 {
		tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
		seenTemplates := make(map[string]bool, len(sessionPage.Template))
		for order := range 3 {
			for _, ref := range sessionPage.Template {
				normID := normalizeTemplateID(ref.TemplateID)
				if normID == "" || seenTemplates[normID] {
					continue
				}
				tpl, ok := tplDefs[normID]
				if !ok || templateLayerOrder(ref, tpl) != order {
					continue
				}
				seenTemplates[normID] = true
				key := "template:" + url.QueryEscape(ref.TemplateID)
				if cached, hitCache := e.currentSession.editorObjCache.getTemplateMembers(revision, normID); hitCache {
					var tplTables map[int][2]int
					var tplRichTexts map[int]liteRichTextMeta
					var tplTags map[string]readOnlyCompositeTag
					tplTagsLoaded := false
					lookupTplTag := func(objID string) (readOnlyCompositeTag, bool) {
						if objID == "" {
							return readOnlyCompositeTag{}, false
						}
						if !tplTagsLoaded {
							tplTagsLoaded = true
							if tags, tagErr := e.readOnlyCompositeTags(ctx, tpl.ID); tagErr == nil {
								tplTags = tags
							}
						}
						return matchCompositeTagByID(tplTags, objID)
					}
					if len(filter.kinds) == 0 || filter.kinds["composite"] || filter.kinds["barcode"] || filter.kinds["table"] || filter.kinds["richText"] {
						hasTplComp := false
						for _, member := range cached {
							if member.Object.Type == "CompositeObject" && member.Object.CompositeObject != nil {
								hasTplComp = true
								break
							}
						}
						if hasTplComp {
							e.withEditor(func() {
								for mIdx, member := range cached {
									if member.Object.Type != "CompositeObject" || member.Object.CompositeObject == nil {
										continue
									}
									if tbl, _, _, _, tblErr := e.currentEditor.CompositeTableSnapshot(index, member); tblErr == nil {
										rows, cols := tableDimensions(tbl)
										if tplTables == nil {
											tplTables = make(map[int][2]int)
										}
										tplTables[mIdx] = [2]int{rows, cols}
										continue
									}
									if rt, _, _, rtErr := e.currentEditor.CompositeRichText(index, member); rtErr == nil {
										if tplRichTexts == nil {
											tplRichTexts = make(map[int]liteRichTextMeta)
										}
										tplRichTexts[mIdx] = richTextSummary(rt.Runs)
									}
								}
							})
						}
					}
					for memberIdx, member := range cached {
						box := member.Bounds
						if box.W <= 0 || box.H <= 0 || !rawOFDTypeMatchesFilter(member.Object.Type, filter.kinds) {
							continue
						}
						tplTbl, isTplTbl := tplTables[memberIdx]
						tplRich, isTplRich := tplRichTexts[memberIdx]
						var tplTag readOnlyCompositeTag
						hasTplTag := false
						if member.Object.Type == "CompositeObject" && !isTplTbl && !isTplRich && member.Object.CompositeObject != nil {
							tplTag, hasTplTag = lookupTplTag(member.Object.CompositeObject.ID)
						}
						if len(filter.kinds) > 0 {
							if member.Object.Type == "TextObject" {
								if !filter.kinds["text"] {
									continue
								}
							} else if member.Object.Type == "CompositeObject" {
								effKind := "composite"
								if isTplTbl {
									effKind = "table"
								} else if isTplRich {
									effKind = "richText"
								} else if hasTplTag {
									effKind = tplTag.kind
								}
								if !filter.kinds[effKind] {
									continue
								}
							}
						}
						if inWindow() {
							x := box.X + offsetX
							y := box.Y + offsetY
							item := map[string]any{
								"id":           fmt.Sprintf("%s/%d", key, memberIdx),
								"type":         member.Object.Type,
								"x":            x,
								"y":            y,
								"width":        box.W,
								"height":       box.H,
								"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
								"order":        memberIdx,
								"position":     member.Position.Index,
								"count":        member.Position.Count,
								"container":    key + ":" + member.Position.Container,
								"scoped":       true,
								"template":     ref.TemplateID,
								"angle":        matrixAngle(member.Matrix),
								"canEdit":      member.Capabilities.Update,
								"canResize":    member.Capabilities.Transform,
								"canRotate":    member.Capabilities.Transform,
								"canDelete":    member.Capabilities.Delete,
								"fitImage":     member.Capabilities.FitImage,
								"capabilities": e.editorCapabilities(member.Capabilities, member.Object.Type),
								"lite":         true,
							}
							if member.Object.Type == "TextObject" && member.Object.TextObject != nil {
								item["text"] = member.Object.TextObject.Text()
								item["font"] = member.Object.TextObject.Font
								item["size"] = member.Object.TextObject.Size
							} else if member.Object.Type == "ImageObject" && member.Object.ImageObject != nil {
								item["cropped"] = member.Cropped || imageObjectCropped(member.Object.ImageObject)
								item["canSaveImage"] = member.Object.ImageObject.ResourceID != ""
								if member.Object.ImageObject.ResourceID != "" {
									item["imageResource"] = member.Object.ImageObject.ResourceID
								}
							} else if member.Object.Type == "CompositeObject" {
								if isTplTbl {
									item["table"] = map[string]any{"rows": tplTbl[0], "cols": tplTbl[1]}
								} else if isTplRich {
									item["richText"] = true
									item["text"] = tplRich.text
									if tplRich.size > 0 {
										item["size"] = tplRich.size
									}
								} else if hasTplTag {
									applyReadOnlyCompositeTag(item, tplTag)
								}
							}
							objects = append(objects, item)
						}
						total++
					}
					continue
				}
				flatObjs, tplErr := e.collectTemplateFlatObjects(ctx, tplDefs, ref.TemplateID, map[string]bool{})
				if tplErr != nil {
					if ctx.Err() != nil || errors.Is(tplErr, context.Canceled) || errors.Is(tplErr, context.DeadlineExceeded) {
						return nil, 0, tplErr
					}
					continue
				}
				var tplTags map[string]readOnlyCompositeTag
				tplTagsLoaded := false
				lookupTplTag := func(objID string) (readOnlyCompositeTag, bool) {
					if objID == "" {
						return readOnlyCompositeTag{}, false
					}
					if !tplTagsLoaded {
						tplTagsLoaded = true
						if tags, tagErr := e.readOnlyCompositeTags(ctx, tpl.ID); tagErr == nil {
							tplTags = tags
						}
					}
					return matchCompositeTagByID(tplTags, objID)
				}
				for curIdx, entry := range flatObjs {
					if curIdx&255 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, 0, err
						}
					}
					obj := entry.object
					if !rawOFDTypeMatchesFilter(obj.Type, filter.kinds) {
						continue
					}
					var boundary string
					var visible *bool
					var alphaVal *int
					var objID, textStr, fontID, resID string
					var fontSize float64
					switch obj.Type {
					case "TextObject":
						if t := obj.TextObject; t != nil {
							objID, boundary, visible, alphaVal = t.ID, t.Boundary, t.Visible, t.Alpha
							textStr, fontID, fontSize = t.Text(), t.Font, t.Size
						}
					case "PathObject":
						if p := obj.PathObject; p != nil {
							objID, boundary, visible, alphaVal = p.ID, p.Boundary, p.Visible, p.Alpha
						}
					case "ImageObject":
						if im := obj.ImageObject; im != nil {
							objID, boundary, visible, alphaVal, resID = im.ID, im.Boundary, im.Visible, im.Alpha, im.ResourceID
						}
					case "CompositeObject":
						if c := obj.CompositeObject; c != nil {
							objID, boundary, visible, alphaVal, resID = c.ID, c.Boundary, c.Visible, c.Alpha, c.ResourceID
						}
					default:
						continue
					}
					if visible != nil && !*visible {
						continue
					}
					var tplTag readOnlyCompositeTag
					hasTplTag := false
					if obj.Type == "CompositeObject" {
						tplTag, hasTplTag = lookupTplTag(objID)
					}
					if len(filter.kinds) > 0 {
						if obj.Type == "TextObject" {
							if !filter.kinds["text"] {
								continue
							}
						} else if obj.Type == "CompositeObject" {
							effKind := "composite"
							if hasTplTag {
								effKind = tplTag.kind
							}
							if !filter.kinds[effKind] {
								continue
							}
						}
					}
					box, boxErr := ofdgo.ParseBox(boundary)
					if boxErr != nil || box.W <= 0 || box.H <= 0 {
						continue
					}
					if inWindow() {
						alpha := 255
						if alphaVal != nil {
							alpha = *alphaVal
						}
						x := box.X + offsetX
						y := box.Y + offsetY
						item := map[string]any{
							"id":           fmt.Sprintf("%s/%d", key, curIdx),
							"type":         obj.Type,
							"x":            x,
							"y":            y,
							"width":        box.W,
							"height":       box.H,
							"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
							"order":        curIdx,
							"position":     entry.position,
							"count":        entry.count,
							"container":    key + ":" + entry.container,
							"scoped":       true,
							"template":     ref.TemplateID,
							"angle":        objectAngle(obj),
							"alpha":        alpha,
							"canEdit":      true,
							"canResize":    true,
							"canRotate":    true,
							"canDelete":    true,
							"fitImage":     obj.Type == "ImageObject",
							"capabilities": liteObjectCapabilities(obj.Type),
							"lite":         true,
						}
						if obj.Type == "TextObject" {
							item["text"] = textStr
							item["font"] = fontID
							item["size"] = fontSize
						} else if obj.Type == "ImageObject" {
							item["cropped"] = imageObjectCropped(obj.ImageObject)
							item["canSaveImage"] = resID != ""
							if resID != "" {
								item["imageResource"] = resID
							}
						} else if obj.Type == "CompositeObject" && hasTplTag {
							applyReadOnlyCompositeTag(item, tplTag)
						}
						objects = append(objects, item)
					}
					total++
				}
			}
		}
	}
	if needAnnot && sessionPage != nil && sessionPage.ID != "" {
		annotations, annotErr := e.currentSession.Reader.PageAnnotationsContext(ctx, sessionPage.ID)
		if annotErr != nil {
			return nil, 0, annotErr
		}
		for _, annotation := range annotations {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			if annotation.Visible != nil && !*annotation.Visible {
				continue
			}
			if inWindow() {
				var box ofdgo.Box
				hasAppearance := false
				if annotation.Appearance != nil {
					box, _ = ofdgo.ParseBox(annotation.Appearance.Boundary)
					hasAppearance = len(annotation.Appearance.Objects) > 0
				}
				x, y := box.X, box.Y
				if box.W > 0 && box.H > 0 {
					x += offsetX
					y += offsetY
				}
				annotCaps := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasAppearance}
				item := map[string]any{
					"id":             "annotation:" + annotation.ID,
					"type":           "Annotation",
					"annotationType": annotation.Type,
					"x":              x,
					"y":              y,
					"width":          box.W,
					"height":         box.H,
					"box":            map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
					"angle":          0.0,
					"remark":         annotation.Remark,
					"creator":        annotation.Creator,
					"canEdit":        true,
					"canResize":      true,
					"canRotate":      true,
					"canDelete":      true,
					"capabilities":   annotCaps,
					"lite":           true,
				}
				if !hasAppearance && strings.TrimSpace(annotation.Remark) != "" {
					item["note"] = true
				}
				objects = append(objects, item)
			}
			total++
		}
	}
	if needSig {
		for _, stamp := range stamps {
			box := stamp.Stamp.Bounds()
			if stamp.Stamp.ID == "" || stamp.Stamp.SignatureID == "" || box.W <= 0 || box.H <= 0 {
				continue
			}
			if inWindow() {
				x := box.X + offsetX
				y := box.Y + offsetY
				stampID := stamp.Stamp.ObjectID()
				cropped := stamp.Stamp.Clip != nil
				if detail, ok := stampDetails[stampID]; ok {
					cropped = detail.HasClip
				}
				objects = append(objects, map[string]any{
					"id":           stampID,
					"type":         "Signature",
					"x":            x,
					"y":            y,
					"width":        box.W,
					"height":       box.H,
					"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
					"canEdit":      stamp.Capabilities.Update,
					"canResize":    stamp.Capabilities.Transform,
					"canRotate":    false,
					"canDelete":    stamp.Capabilities.Delete,
					"canSaveImage": true,
					"cropped":      cropped,
					"capabilities": e.editorCapabilities(stamp.Capabilities, "Signature"),
					"lite":         true,
				})
			}
			total++
		}
	}
	return objects, total, nil
}

// readOnlyCompositeTags 从只读文档标引中提取目标页复合对象的表格、条码与富文本语义摘要，无需初始化编辑器
// 入参: ctx 取消Context, pageID 目标页ID
// 返回: map[string]readOnlyCompositeTag 对象ID到语义摘要映射, error 读取错误
func (e *businessEngine) readOnlyCompositeTags(ctx context.Context, pageID string) (map[string]readOnlyCompositeTag, error) {
	if e.currentSession == nil || e.currentSession.Reader == nil || pageID == "" {
		return nil, nil
	}
	structures, err := e.currentSession.Reader.StructureContext(ctx)
	if err != nil {
		return nil, err
	}
	var out map[string]readOnlyCompositeTag
	var walkNode func(kind string, inherited readOnlyCompositeTag, node *ofdgo.StructureNode)
	walkNode = func(kind string, inherited readOnlyCompositeTag, node *ofdgo.StructureNode) {
		if node == nil {
			return
		}
		meta := inherited
		if meta.kind == "" {
			meta.kind = kind
		}
		if trimmed := strings.TrimSpace(node.Text); strings.HasPrefix(trimmed, "{") {
			if kind == "table" {
				var parsed struct {
					Value struct {
						Rows    []json.RawMessage `json:"rows"`
						Columns []json.RawMessage `json:"columns"`
						Cells   [][]any           `json:"cells"`
					} `json:"value"`
				}
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					cellCols := 0
					if len(parsed.Value.Cells) > 0 {
						cellCols = len(parsed.Value.Cells[0])
					}
					rows, cols := resolveTableDimensions(len(parsed.Value.Cells), cellCols, len(parsed.Value.Rows), len(parsed.Value.Columns))
					if rows > 0 || cols > 0 {
						meta.rows = rows
						meta.cols = cols
					}
				}
			} else if kind == "barcode" {
				var parsed struct {
					Kind    string `json:"kind"`
					Content string `json:"content"`
					Options struct {
						Kind    string `json:"kind"`
						Content string `json:"content"`
					} `json:"options"`
				}
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					if parsed.Kind != "" {
						meta.bcKind = parsed.Kind
					} else if parsed.Options.Kind != "" {
						meta.bcKind = parsed.Options.Kind
					}
					if parsed.Content != "" {
						meta.content = parsed.Content
					} else if parsed.Options.Content != "" {
						meta.content = parsed.Options.Content
					}
				}
			} else if kind == "richText" {
				var parsed struct {
					Value struct {
						Runs []ofdgo.RichTextRun `json:"runs"`
					} `json:"value"`
				}
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					summary := richTextSummary(parsed.Value.Runs)
					meta.text = summary.text
					if meta.size == 0 && summary.size > 0 {
						meta.size = summary.size
					}
				}
			}
		}
		for _, ref := range node.References {
			if !sameWebUIObjectID(ref.PageID, pageID) {
				continue
			}
			for _, oid := range ref.ObjectIDs {
				if oid == "" {
					continue
				}
				if out == nil {
					out = make(map[string]readOnlyCompositeTag)
				}
				out[oid] = meta
			}
		}
		for i := range node.Children {
			walkNode(kind, meta, &node.Children[i])
		}
	}
	for i := range structures {
		st := &structures[i]
		if st.Root == nil {
			continue
		}
		switch {
		case st.TypeID == webuiTableTagType && st.Namespace == webuiTableNamespace:
			walkNode("table", readOnlyCompositeTag{kind: "table"}, st.Root)
		case st.TypeID == webuiBarcodeTagType && st.Namespace == webuiBarcodeNamespace:
			walkNode("barcode", readOnlyCompositeTag{kind: "barcode"}, st.Root)
		case st.TypeID == webuiRichTextTagType && st.Namespace == webuiRichTextNamespace:
			walkNode("richText", readOnlyCompositeTag{kind: "richText"}, st.Root)
		}
	}
	return out, nil
}

// readOnlyParentObjects 在只读阅读态下按parentID精确展开模板、复合图元或批注外观子对象，路径非法或不存在时返回明确错误
// 入参: ctx 取消Context, page 页面内容, pageID 页面ID, filter 过滤与分页参数, offsetX 视口横偏移, offsetY 视口纵偏移
// 返回: []any 分页后的子对象列表, int 过滤后总条数, error 路径或读取错误
func (e *businessEngine) readOnlyParentObjects(ctx context.Context, page *ofdgo.PageContent, pageID string, filter pageObjectsFilter, offsetX, offsetY float64) ([]any, int, error) {
	path, err := e.compositePath(filter.parentID)
	if err != nil {
		return nil, 0, err
	}
	if path.Signature != "" {
		return nil, 0, fmt.Errorf("signature appearances have no editable children")
	}
	readOnlyCaps := func(objType string) map[string]any {
		return map[string]any{
			"update":    false,
			"transform": false,
			"arrange":   false,
			"copy":      false,
			"delete":    false,
			"paint":     false,
			"stretch":   false,
			"children":  objType == "CompositeObject",
			"ungroup":   false,
		}
	}
	total := 0
	capHint := 32
	if filter.limit > 0 {
		capHint = min(filter.limit, 128)
	}
	objects := make([]any, 0, capHint)
	inWindow := func() bool {
		return total >= filter.offset && (filter.limit <= 0 || len(objects) < filter.limit)
	}
	resCache := make(map[string]*ofdgo.Res)
	lookupCompositeUnit := func(resID string, extraRes []string) (*ofdgo.CompositeGraphicUnit, error) {
		var candidates []string
		candidates = append(candidates, extraRes...)
		if page != nil {
			candidates = append(candidates, page.PageRes...)
		}
		if e.currentSession != nil && e.currentSession.doc != nil {
			candidates = append(candidates, e.currentSession.doc.CommonData.DocumentRes...)
			candidates = append(candidates, e.currentSession.doc.CommonData.PublicRes...)
		}
		seenRes := make(map[string]bool, len(candidates))
		for _, resLink := range candidates {
			if resLink == "" || seenRes[resLink] {
				continue
			}
			seenRes[resLink] = true
			parsed, loaded := resCache[resLink]
			if !loaded {
				data, readErr := e.currentSession.Reader.ResData(resLink)
				if readErr != nil {
					resCache[resLink] = nil
					continue
				}
				var res ofdgo.Res
				if xml.Unmarshal(data, &res) != nil {
					resCache[resLink] = nil
					continue
				}
				parsed = &res
				resCache[resLink] = parsed
			}
			if parsed == nil {
				continue
			}
			for i := range parsed.CompositeGraphicUnits.CompositeGraphicUnit {
				unit := &parsed.CompositeGraphicUnits.CompositeGraphicUnit[i]
				if sameWebUIObjectID(unit.ID, resID) {
					return unit, nil
				}
			}
		}
		return nil, fmt.Errorf("composite resource %q not found", resID)
	}
	expandComposite := func(obj ofdgo.GraphicObject, parentMat ofdgo.Matrix, extraRes []string, visiting map[string]bool) ([]readOnlyParentMember, error) {
		if obj.Type != "CompositeObject" || obj.CompositeObject == nil {
			return nil, fmt.Errorf("object is not composite")
		}
		c := obj.CompositeObject
		box, _ := ofdgo.ParseBox(c.Boundary)
		boundaryMat := parentMat.Multiply(ofdgo.TranslationMatrix(box.X, box.Y))
		mat := boundaryMat.Multiply(ofdgo.NewMatrix(c.CTM))
		if c.ResourceID == "" {
			return nil, nil
		}
		key := normalizeTemplateID(c.ResourceID)
		if key == "" {
			key = c.ResourceID
		}
		if visiting[key] {
			return nil, fmt.Errorf("cyclic composite resource %q", c.ResourceID)
		}
		visiting[key] = true
		unit, unitErr := lookupCompositeUnit(c.ResourceID, extraRes)
		if unitErr != nil {
			return nil, unitErr
		}
		unitObjs := collectGraphicObjectsFallback(unit.Objects, unit.TextObject, unit.PathObject, unit.ImageObject, unit.CompositeObject, unit.PageBlock)
		out := make([]readOnlyParentMember, 0, len(unitObjs))
		for _, child := range unitObjs {
			out = append(out, readOnlyParentMember{object: child, parentMatrix: mat})
		}
		return out, nil
	}
	var extraRes []string
	var members []readOnlyParentMember
	if path.Template != "" {
		tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
		tplDef, exists := tplDefs[normalizeTemplateID(path.Template)]
		if !exists {
			return nil, 0, fmt.Errorf("template %q not found", path.Template)
		}
		flatObjs, tplErr := e.collectTemplateFlatObjects(ctx, tplDefs, path.Template, map[string]bool{})
		if tplErr != nil {
			return nil, 0, tplErr
		}
		if len(path.Children) == 0 {
			key := "template:" + url.QueryEscape(path.Template)
			for curIdx, entry := range flatObjs {
				if curIdx&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, 0, err
					}
				}
				obj := entry.object
				if !rawOFDTypeMatchesFilter(obj.Type, filter.kinds) {
					continue
				}
				if len(filter.kinds) > 0 {
					if obj.Type == "TextObject" && !filter.kinds["text"] {
						continue
					}
					if obj.Type == "CompositeObject" && !filter.kinds["composite"] {
						continue
					}
				}
				var boundary, textStr, fontID, resID string
				var visible *bool
				var alphaVal *int
				var fontSize float64
				switch obj.Type {
				case "TextObject":
					if t := obj.TextObject; t != nil {
						boundary, visible, alphaVal = t.Boundary, t.Visible, t.Alpha
						textStr, fontID, fontSize = t.Text(), t.Font, t.Size
					}
				case "PathObject":
					if p := obj.PathObject; p != nil {
						boundary, visible, alphaVal = p.Boundary, p.Visible, p.Alpha
					}
				case "ImageObject":
					if im := obj.ImageObject; im != nil {
						boundary, visible, alphaVal, resID = im.Boundary, im.Visible, im.Alpha, im.ResourceID
					}
				case "CompositeObject":
					if c := obj.CompositeObject; c != nil {
						boundary, visible, alphaVal, resID = c.Boundary, c.Visible, c.Alpha, c.ResourceID
					}
				default:
					continue
				}
				if visible != nil && !*visible {
					continue
				}
				box, boxErr := ofdgo.ParseBox(boundary)
				if boxErr != nil || box.W <= 0 || box.H <= 0 {
					continue
				}
				if inWindow() {
					alpha := 255
					if alphaVal != nil {
						alpha = *alphaVal
					}
					x := box.X + offsetX
					y := box.Y + offsetY
					item := map[string]any{
						"id":           fmt.Sprintf("%s/%d", key, curIdx),
						"type":         obj.Type,
						"x":            x,
						"y":            y,
						"width":        box.W,
						"height":       box.H,
						"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
						"order":        curIdx,
						"position":     entry.position,
						"count":        entry.count,
						"container":    key + ":" + entry.container,
						"scoped":       true,
						"template":     path.Template,
						"angle":        objectAngle(obj),
						"alpha":        alpha,
						"canEdit":      false,
						"canResize":    false,
						"canRotate":    false,
						"canDelete":    false,
						"readOnly":     true,
						"capabilities": readOnlyCaps(obj.Type),
						"lite":         true,
					}
					if obj.Type == "TextObject" {
						item["text"] = textStr
						item["font"] = fontID
						item["size"] = fontSize
					} else if obj.Type == "ImageObject" {
						item["cropped"] = imageObjectCropped(obj.ImageObject)
						item["canSaveImage"] = resID != ""
						if resID != "" {
							item["imageResource"] = resID
						}
					}
					objects = append(objects, item)
				}
				total++
			}
			return objects, total, nil
		}
		if tplContent, tcErr := e.currentSession.Reader.PageContentContext(ctx, ofdgo.Page{ID: tplDef.ID, BaseLoc: tplDef.BaseLoc}); tcErr == nil && tplContent != nil {
			extraRes = append(extraRes, tplContent.PageRes...)
		}
		firstIdx := path.Children[0]
		if firstIdx < 0 || firstIdx >= len(flatObjs) {
			return nil, 0, fmt.Errorf("composite member index %d out of range", firstIdx)
		}
		visiting := make(map[string]bool)
		curObj := flatObjs[firstIdx].object
		curMat := ofdgo.IdentityMatrix()
		members, err = expandComposite(curObj, curMat, extraRes, visiting)
		if err != nil {
			return nil, 0, err
		}
		for _, childIdx := range path.Children[1:] {
			if childIdx < 0 || childIdx >= len(members) {
				return nil, 0, fmt.Errorf("composite member index %d out of range", childIdx)
			}
			target := members[childIdx]
			members, err = expandComposite(target.object, target.parentMatrix, extraRes, visiting)
			if err != nil {
				return nil, 0, err
			}
		}
	} else if path.Annotation != "" {
		annotations, annotErr := e.currentSession.Reader.PageAnnotationsContext(ctx, pageID)
		if annotErr != nil {
			return nil, 0, annotErr
		}
		var targetAnnot *ofdgo.Annotation
		for i := range annotations {
			if sameWebUIObjectID(annotations[i].ID, path.Annotation) {
				targetAnnot = &annotations[i]
				break
			}
		}
		if targetAnnot == nil {
			return nil, 0, fmt.Errorf("annotation %q not found", path.Annotation)
		}
		if targetAnnot.Appearance == nil {
			return nil, 0, fmt.Errorf("annotation %q has no appearance", path.Annotation)
		}
		appBox, _ := ofdgo.ParseBox(targetAnnot.Appearance.Boundary)
		appMat := ofdgo.TranslationMatrix(appBox.X, appBox.Y)
		appObjs := collectGraphicObjectsFallback(targetAnnot.Appearance.Objects, targetAnnot.Appearance.TextObject, targetAnnot.Appearance.PathObject, targetAnnot.Appearance.ImageObject, targetAnnot.Appearance.CompositeObject, targetAnnot.Appearance.PageBlock)
		members = make([]readOnlyParentMember, 0, len(appObjs))
		for _, child := range appObjs {
			members = append(members, readOnlyParentMember{object: child, parentMatrix: appMat})
		}
		visiting := make(map[string]bool)
		for _, childIdx := range path.Children {
			if childIdx < 0 || childIdx >= len(members) {
				return nil, 0, fmt.Errorf("annotation member index %d out of range", childIdx)
			}
			target := members[childIdx]
			members, err = expandComposite(target.object, target.parentMatrix, extraRes, visiting)
			if err != nil {
				return nil, 0, err
			}
		}
	} else {
		var rootObj *ofdgo.GraphicObject
		if page != nil {
			for li := range page.Content.Layer {
				for oi := range page.Content.Layer[li].Objects {
					candidate := page.Content.Layer[li].Objects[oi]
					if sameWebUIObjectID(readOnlyObjectID(candidate), path.ID) {
						rootObj = &candidate
						break
					}
				}
				if rootObj != nil {
					break
				}
			}
		}
		if rootObj == nil {
			return nil, 0, fmt.Errorf("object %q not found", path.ID)
		}
		if rootObj.Type != "CompositeObject" || rootObj.CompositeObject == nil {
			return nil, 0, fmt.Errorf("object %q is not composite", path.ID)
		}
		visiting := make(map[string]bool)
		members, err = expandComposite(*rootObj, ofdgo.IdentityMatrix(), extraRes, visiting)
		if err != nil {
			return nil, 0, err
		}
		for _, childIdx := range path.Children {
			if childIdx < 0 || childIdx >= len(members) {
				return nil, 0, fmt.Errorf("composite member index %d out of range", childIdx)
			}
			target := members[childIdx]
			members, err = expandComposite(target.object, target.parentMatrix, extraRes, visiting)
			if err != nil {
				return nil, 0, err
			}
		}
	}
	for memberIdx, member := range members {
		if memberIdx&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		obj := member.object
		if !rawOFDTypeMatchesFilter(obj.Type, filter.kinds) {
			continue
		}
		if len(filter.kinds) > 0 {
			if obj.Type == "TextObject" && !filter.kinds["text"] {
				continue
			}
			if obj.Type == "CompositeObject" && !filter.kinds["composite"] {
				continue
			}
		}
		var boundary, textStr, fontID, resID string
		var visible *bool
		var alphaVal *int
		var fontSize float64
		switch obj.Type {
		case "TextObject":
			if t := obj.TextObject; t != nil {
				boundary, visible, alphaVal = t.Boundary, t.Visible, t.Alpha
				textStr, fontID, fontSize = t.Text(), t.Font, t.Size
			}
		case "PathObject":
			if p := obj.PathObject; p != nil {
				boundary, visible, alphaVal = p.Boundary, p.Visible, p.Alpha
			}
		case "ImageObject":
			if im := obj.ImageObject; im != nil {
				boundary, visible, alphaVal, resID = im.Boundary, im.Visible, im.Alpha, im.ResourceID
			}
		case "CompositeObject":
			if c := obj.CompositeObject; c != nil {
				boundary, visible, alphaVal, resID = c.Boundary, c.Visible, c.Alpha, c.ResourceID
			}
		default:
			continue
		}
		if visible != nil && !*visible {
			continue
		}
		localBox, boxErr := ofdgo.ParseBox(boundary)
		if boxErr != nil || localBox.W <= 0 || localBox.H <= 0 {
			continue
		}
		box := member.parentMatrix.TransformBox(localBox)
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		if inWindow() {
			alpha := 255
			if alphaVal != nil {
				alpha = *alphaVal
			}
			x := box.X + offsetX
			y := box.Y + offsetY
			item := map[string]any{
				"id":           fmt.Sprintf("%s/%d", filter.parentID, memberIdx),
				"type":         obj.Type,
				"x":            x,
				"y":            y,
				"width":        box.W,
				"height":       box.H,
				"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
				"order":        memberIdx,
				"position":     memberIdx,
				"count":        len(members),
				"parent":       filter.parentID,
				"scoped":       true,
				"angle":        objectAngle(obj),
				"alpha":        alpha,
				"canEdit":      false,
				"canResize":    false,
				"canRotate":    false,
				"canDelete":    false,
				"readOnly":     true,
				"capabilities": readOnlyCaps(obj.Type),
				"lite":         true,
			}
			if obj.Type == "TextObject" {
				item["text"] = textStr
				item["font"] = fontID
				item["size"] = fontSize
			} else if obj.Type == "ImageObject" {
				item["cropped"] = imageObjectCropped(obj.ImageObject)
				item["canSaveImage"] = resID != ""
				if resID != "" {
					item["imageResource"] = resID
				}
			}
			objects = append(objects, item)
		}
		total++
	}
	return objects, total, nil
}

// readOnlyPageObjects 在只读阅读态下免初始化Editor直接提取单页对象列表，并按过滤与分页参数就地裁剪
// 入参: ctx 取消Context, index 零基页面索引, filter 过滤与分页参数
// 返回: []any 分页后的只读对象列表, int 过滤后总条数, error 读取或取消错误
func (e *businessEngine) readOnlyPageObjects(ctx context.Context, index int, filter pageObjectsFilter) ([]any, int, error) {
	if e.currentSession == nil || e.currentSession.Reader == nil || e.currentSession.doc == nil {
		return nil, 0, fmt.Errorf("ofd document is not opened")
	}
	if index < 0 || index >= len(e.currentSession.doc.Pages.Page) {
		return nil, 0, fmt.Errorf("page index %d out of range", index)
	}
	page, ok := e.currentSession.cachedPage(index)
	if !ok {
		var err error
		page, err = e.currentSession.Reader.ReadPageContentReadOnlyContext(ctx, index)
		if err != nil {
			return nil, 0, err
		}
	}
	pageBox, err := e.currentSession.pageBox(index, page)
	if err != nil {
		return nil, 0, err
	}
	pageID := ""
	if page != nil && page.ID != "" {
		pageID = page.ID
	} else {
		pageID = e.currentSession.doc.Pages.Page[index].ID
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	if filter.parentID != "" {
		return e.readOnlyParentObjects(ctx, page, pageID, filter, offsetX, offsetY)
	}
	needContent := len(filter.kinds) == 0 || filter.kinds["text"] || filter.kinds["richText"] || filter.kinds["table"] || filter.kinds["path"] || filter.kinds["image"] || filter.kinds["composite"] || filter.kinds["barcode"] || filter.kinds["video"]
	needAnnot := len(filter.kinds) == 0 || filter.kinds["annotation"]
	needSig := len(filter.kinds) == 0 || filter.kinds["signature"]
	total := 0
	capHint := 32
	if filter.limit > 0 {
		capHint = min(filter.limit, 128)
	}
	objects := make([]any, 0, capHint)
	inWindow := func() bool {
		return total >= filter.offset && (filter.limit <= 0 || len(objects) < filter.limit)
	}
	readOnlyCaps := func(objType string) map[string]any {
		return map[string]any{
			"update":    false,
			"transform": false,
			"arrange":   false,
			"copy":      false,
			"delete":    false,
			"paint":     false,
			"stretch":   false,
			"children":  objType == "CompositeObject",
			"ungroup":   false,
		}
	}
	var compositeTags map[string]readOnlyCompositeTag
	compositeTagsLoaded := false
	lookupCompositeTag := func(objID string) (readOnlyCompositeTag, bool) {
		if !compositeTagsLoaded {
			compositeTagsLoaded = true
			if tags, tagErr := e.readOnlyCompositeTags(ctx, pageID); tagErr == nil {
				compositeTags = tags
			}
		}
		return matchCompositeTagByID(compositeTags, objID)
	}
	if needContent && page != nil {
		for _, layer := range page.Content.Layer {
			for order, obj := range layer.Objects {
				if order&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, 0, err
					}
				}
				if !rawOFDTypeMatchesFilter(obj.Type, filter.kinds) {
					continue
				}
				var id, boundary, textStr, fontID, resID string
				var visible *bool
				var alphaVal *int
				var fontSize float64
				switch obj.Type {
				case "TextObject":
					if t := obj.TextObject; t != nil {
						id, boundary, visible, alphaVal = t.ID, t.Boundary, t.Visible, t.Alpha
						textStr, fontID, fontSize = t.Text(), t.Font, t.Size
					}
				case "PathObject":
					if p := obj.PathObject; p != nil {
						id, boundary, visible, alphaVal = p.ID, p.Boundary, p.Visible, p.Alpha
					}
				case "ImageObject":
					if im := obj.ImageObject; im != nil {
						id, boundary, visible, alphaVal, resID = im.ID, im.Boundary, im.Visible, im.Alpha, im.ResourceID
					}
				case "CompositeObject":
					if c := obj.CompositeObject; c != nil {
						id, boundary, visible, alphaVal, resID = c.ID, c.Boundary, c.Visible, c.Alpha, c.ResourceID
					}
				default:
					continue
				}
				if id == "" || (visible != nil && !*visible) {
					continue
				}
				var compTag readOnlyCompositeTag
				hasCompTag := false
				if obj.Type == "CompositeObject" {
					compTag, hasCompTag = lookupCompositeTag(id)
					if len(filter.kinds) > 0 {
						effKind := "composite"
						if hasCompTag && compTag.kind != "" {
							effKind = compTag.kind
						}
						if !filter.kinds[effKind] {
							continue
						}
					}
				} else if obj.Type == "TextObject" && len(filter.kinds) > 0 && !filter.kinds["text"] {
					continue
				}
				box, boxErr := ofdgo.ParseBox(boundary)
				if boxErr != nil || box.W <= 0 || box.H <= 0 {
					continue
				}
				if inWindow() {
					alpha := 255
					if alphaVal != nil {
						alpha = *alphaVal
					}
					x := box.X + offsetX
					y := box.Y + offsetY
					item := map[string]any{
						"id":           id,
						"type":         obj.Type,
						"x":            x,
						"y":            y,
						"width":        box.W,
						"height":       box.H,
						"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
						"layer":        layer.ID,
						"order":        order,
						"angle":        objectAngle(obj),
						"alpha":        alpha,
						"canEdit":      false,
						"canResize":    false,
						"canRotate":    false,
						"canDelete":    false,
						"readOnly":     true,
						"capabilities": readOnlyCaps(obj.Type),
						"lite":         true,
					}
					if obj.Type == "TextObject" {
						item["text"] = textStr
						item["font"] = fontID
						item["size"] = fontSize
					} else if obj.Type == "ImageObject" {
						item["cropped"] = imageObjectCropped(obj.ImageObject)
						item["canSaveImage"] = resID != ""
						if resID != "" {
							item["imageResource"] = resID
						}
					} else if obj.Type == "CompositeObject" && hasCompTag {
						applyReadOnlyCompositeTag(item, compTag)
					}
					objects = append(objects, item)
				}
				total++
			}
		}
		if len(page.Template) > 0 && len(e.currentSession.doc.CommonData.TemplatePage) > 0 {
			tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
			for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
				if normID := normalizeTemplateID(tpl.ID); normID != "" {
					if _, exists := tplDefs[normID]; !exists {
						tplDefs[normID] = tpl
					}
				}
			}
			seenTemplates := make(map[string]bool, len(page.Template))
			for order := range 3 {
				for _, ref := range page.Template {
					normID := normalizeTemplateID(ref.TemplateID)
					if normID == "" || seenTemplates[normID] {
						continue
					}
					tpl, ok := tplDefs[normID]
					if !ok || templateLayerOrder(ref, tpl) != order {
						continue
					}
					seenTemplates[normID] = true
					key := "template:" + url.QueryEscape(ref.TemplateID)
					flatObjs, tplErr := e.collectTemplateFlatObjects(ctx, tplDefs, ref.TemplateID, map[string]bool{})
					if tplErr != nil {
						if ctx.Err() != nil || errors.Is(tplErr, context.Canceled) || errors.Is(tplErr, context.DeadlineExceeded) {
							return nil, 0, tplErr
						}
						continue
					}
					var tplTags map[string]readOnlyCompositeTag
					tplTagsLoaded := false
					lookupTplTag := func(objID string) (readOnlyCompositeTag, bool) {
						if objID == "" {
							return readOnlyCompositeTag{}, false
						}
						if !tplTagsLoaded {
							tplTagsLoaded = true
							if tags, tagErr := e.readOnlyCompositeTags(ctx, tpl.ID); tagErr == nil {
								tplTags = tags
							}
						}
						return matchCompositeTagByID(tplTags, objID)
					}
					for curIdx, entry := range flatObjs {
						if curIdx&255 == 0 {
							if err := ctx.Err(); err != nil {
								return nil, 0, err
							}
						}
						obj := entry.object
						if !rawOFDTypeMatchesFilter(obj.Type, filter.kinds) {
							continue
						}
						var objID, boundary, textStr, fontID, resID string
						var visible *bool
						var alphaVal *int
						var fontSize float64
						switch obj.Type {
						case "TextObject":
							if t := obj.TextObject; t != nil {
								objID, boundary, visible, alphaVal = t.ID, t.Boundary, t.Visible, t.Alpha
								textStr, fontID, fontSize = t.Text(), t.Font, t.Size
							}
						case "PathObject":
							if p := obj.PathObject; p != nil {
								objID, boundary, visible, alphaVal = p.ID, p.Boundary, p.Visible, p.Alpha
							}
						case "ImageObject":
							if im := obj.ImageObject; im != nil {
								objID, boundary, visible, alphaVal, resID = im.ID, im.Boundary, im.Visible, im.Alpha, im.ResourceID
							}
						case "CompositeObject":
							if c := obj.CompositeObject; c != nil {
								objID, boundary, visible, alphaVal, resID = c.ID, c.Boundary, c.Visible, c.Alpha, c.ResourceID
							}
						default:
							continue
						}
						if visible != nil && !*visible {
							continue
						}
						var tplTag readOnlyCompositeTag
						hasTplTag := false
						if obj.Type == "CompositeObject" {
							tplTag, hasTplTag = lookupTplTag(objID)
						}
						if len(filter.kinds) > 0 {
							if obj.Type == "TextObject" {
								if !filter.kinds["text"] {
									continue
								}
							} else if obj.Type == "CompositeObject" {
								effKind := "composite"
								if hasTplTag {
									effKind = tplTag.kind
								}
								if !filter.kinds[effKind] {
									continue
								}
							}
						}
						box, boxErr := ofdgo.ParseBox(boundary)
						if boxErr != nil || box.W <= 0 || box.H <= 0 {
							continue
						}
						if inWindow() {
							alpha := 255
							if alphaVal != nil {
								alpha = *alphaVal
							}
							x := box.X + offsetX
							y := box.Y + offsetY
							item := map[string]any{
								"id":           fmt.Sprintf("%s/%d", key, curIdx),
								"type":         obj.Type,
								"x":            x,
								"y":            y,
								"width":        box.W,
								"height":       box.H,
								"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
								"order":        curIdx,
								"position":     entry.position,
								"count":        entry.count,
								"container":    key + ":" + entry.container,
								"scoped":       true,
								"template":     ref.TemplateID,
								"angle":        objectAngle(obj),
								"alpha":        alpha,
								"canEdit":      false,
								"canResize":    false,
								"canRotate":    false,
								"canDelete":    false,
								"readOnly":     true,
								"capabilities": readOnlyCaps(obj.Type),
								"lite":         true,
							}
							if obj.Type == "TextObject" {
								item["text"] = textStr
								item["font"] = fontID
								item["size"] = fontSize
							} else if obj.Type == "ImageObject" {
								item["cropped"] = imageObjectCropped(obj.ImageObject)
								item["canSaveImage"] = resID != ""
								if resID != "" {
									item["imageResource"] = resID
								}
							} else if obj.Type == "CompositeObject" && hasTplTag {
								applyReadOnlyCompositeTag(item, tplTag)
							}
							objects = append(objects, item)
						}
						total++
					}
				}
			}
		}
	}
	if needAnnot && pageID != "" {
		annotations, annotErr := e.currentSession.Reader.PageAnnotationsContext(ctx, pageID)
		if annotErr != nil {
			return nil, 0, annotErr
		}
		for _, annotation := range annotations {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			if annotation.Visible != nil && !*annotation.Visible {
				continue
			}
			if inWindow() {
				var box ofdgo.Box
				hasAppearance := false
				if annotation.Appearance != nil {
					box, _ = ofdgo.ParseBox(annotation.Appearance.Boundary)
					hasAppearance = len(annotation.Appearance.Objects) > 0
				}
				x, y := box.X, box.Y
				if box.W > 0 && box.H > 0 {
					x += offsetX
					y += offsetY
				}
				annotCaps := readOnlyCaps("Annotation")
				annotCaps["children"] = hasAppearance
				item := map[string]any{
					"id":             "annotation:" + annotation.ID,
					"type":           "Annotation",
					"annotationType": annotation.Type,
					"x":              x,
					"y":              y,
					"width":          box.W,
					"height":         box.H,
					"box":            map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
					"angle":          0.0,
					"remark":         annotation.Remark,
					"creator":        annotation.Creator,
					"canEdit":        false,
					"canResize":      false,
					"canRotate":      false,
					"canDelete":      false,
					"readOnly":       true,
					"capabilities":   annotCaps,
					"lite":           true,
				}
				if !hasAppearance && strings.TrimSpace(annotation.Remark) != "" {
					item["note"] = true
				}
				objects = append(objects, item)
			}
			total++
		}
	}
	if needSig && pageID != "" && e.currentSession.hasSignatureCandidates() {
		stamps, stampErr := e.currentSession.Reader.PageStampsContext(ctx, pageID)
		if stampErr != nil {
			return nil, 0, stampErr
		}
		for _, stamp := range stamps {
			box := stamp.Bounds()
			if stamp.ID == "" || stamp.SignatureID == "" || box.W <= 0 || box.H <= 0 {
				continue
			}
			if inWindow() {
				x := box.X + offsetX
				y := box.Y + offsetY
				objects = append(objects, map[string]any{
					"id":           stamp.ObjectID(),
					"type":         "Signature",
					"x":            x,
					"y":            y,
					"width":        box.W,
					"height":       box.H,
					"box":          map[string]any{"x": x, "y": y, "width": box.W, "height": box.H},
					"canEdit":      false,
					"canResize":    false,
					"canRotate":    false,
					"canDelete":    false,
					"canSaveImage": true,
					"cropped":      stamp.Clip != nil,
					"readOnly":     true,
					"capabilities": readOnlyCaps("Signature"),
					"lite":         true,
				})
			}
			total++
		}
	}
	return objects, total, nil
}

// pageObjects 按需提取单页对象列表，支持只读态免初始化编辑器直出、按类别就地过滤及分页裁剪
// 入参: args 页面索引、可选lite布尔开关与可选过滤分页选项对象
// 返回: any 页面对象集合, error 提取或取消错误
func (e *businessEngine) pageObjects(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	if len(args) == 0 || args[0].Type() != platformTypeNumber {
		return nil, fmt.Errorf("missing page index")
	}
	index := args[0].Int()
	lite := true
	var filter pageObjectsFilter
	if len(args) > 1 {
		if args[1].Type() == platformTypeBoolean {
			lite = args[1].Bool()
		} else if args[1].Type() == platformTypeObject && !isNilValue(args[1]) {
			filter = parsePageObjectsFilter(args[1])
			if v := args[1].Get("lite"); v.Type() == platformTypeBoolean {
				lite = v.Bool()
			}
		}
	}
	if len(args) > 2 && args[2].Type() == platformTypeObject && !isNilValue(args[2]) {
		filter = parsePageObjectsFilter(args[2])
		if v := args[2].Get("lite"); v.Type() == platformTypeBoolean {
			lite = v.Bool()
		}
	}
	ctx := e.operationContext()
	formatResult := func(objects []any, total int, isLite bool) map[string]any {
		res := map[string]any{"index": index, "lite": isLite, "objects": objects, "editVersion": e.currentSession.currentEditRevision()}
		if filter.parentID != "" {
			res["parentID"] = filter.parentID
		}
		if filter.active {
			res["total"] = total
			res["offset"] = filter.offset
			res["count"] = len(objects)
			res["hasMore"] = filter.offset+len(objects) < total
		}
		return res
	}
	if e.currentEditor == nil || !e.currentSession.editing {
		objects, total, err := e.readOnlyPageObjects(ctx, index, filter)
		if err != nil {
			return nil, err
		}
		return formatResult(objects, total, true), nil
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, err
	}
	if filter.parentID != "" {
		path, err := e.compositePath(filter.parentID)
		if err != nil {
			return nil, err
		}
		pageBox, err := e.editorPageBox(index)
		if err != nil {
			return nil, err
		}
		offsetX, offsetY := -pageBox.X, -pageBox.Y
		hasOffset := offsetX != 0 || offsetY != 0
		shift := ofdgo.TranslationMatrix(offsetX, offsetY)
		members, err := e.currentEditor.CompositeObjectsContext(ctx, index, path)
		if err != nil {
			return nil, err
		}
		templateAttr := ""
		if len(path.Children) == 0 && path.Template != "" {
			templateAttr = path.Template
		}
		revision := e.currentEditor.Revision()
		fontLookup := e.templateFontLookup(ctx, revision, path.Template, ofdgo.Page{})
		all := make([]any, 0, len(members))
		for i, member := range members {
			item, buildErr := e.buildCompositeMemberItem(index, revision, filter.parentID, i, member, offsetX, offsetY, hasOffset, shift, templateAttr, path.Template, fontLookup)
			if buildErr != nil {
				return nil, buildErr
			}
			if item != nil {
				all = append(all, item)
			}
		}
		total := len(all)
		if filter.active {
			all, total = filterAndPageObjects(all, filter)
		}
		return formatResult(all, total, false), nil
	}
	if lite {
		objects, total, err := e.editorObjectsLiteFiltered(index, filter)
		if err != nil {
			return nil, err
		}
		return formatResult(objects, total, true), nil
	}
	text, err := e.currentSession.pageText(index)
	if err != nil {
		return nil, err
	}
	objects, err := e.editorObjects(index, text)
	if err != nil {
		return nil, err
	}
	total := len(objects)
	if filter.active {
		objects, total = filterAndPageObjects(objects, filter)
	}
	out := make([]any, len(objects))
	for i, raw := range objects {
		if m, ok := raw.(map[string]any); ok {
			copied := make(map[string]any, len(m)+1)
			for k, v := range m {
				copied[k] = v
			}
			copied["lite"] = false
			out[i] = copied
		} else {
			out[i] = raw
		}
	}
	return formatResult(out, total, false), nil
}

// parseTargetObjectIDs 从单字符串或字符串数组参数中提取去重保序的目标对象标识列表
// 入参: value 平台参数值
// 返回: []string 目标对象标识列表
func (e *businessEngine) parseTargetObjectIDs(value platformValue) []string {
	if isNilValue(value) {
		return nil
	}
	var raw []string
	if value.Type() == platformTypeString {
		if id := value.String(); id != "" {
			raw = []string{id}
		}
	} else {
		raw = e.stringsFromJS(value)
	}
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// objectDetail 仅对指定的1至N个对象按需执行单对象精算，支持编辑态与只读态查询
// 入参: args 页面索引与目标对象ID或ID数组
// 返回: any 完整对象详情列表, error 提取或取消错误
func (e *businessEngine) objectDetail(args []platformValue) (any, error) {
	if len(args) < 2 || args[0].Type() != platformTypeNumber {
		return nil, fmt.Errorf("missing object detail arguments")
	}
	index := args[0].Int()
	ids := e.parseTargetObjectIDs(args[1])
	var details []any
	err := e.withReadOnlyEditorEngine(e.operationContext(), func(ro *businessEngine) error {
		var detailErr error
		details, detailErr = ro.objectDetailListWithEditor(index, ids)
		return detailErr
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"index": index, "objects": details, "editVersion": e.currentSession.currentEditRevision()}, nil
}

// objectDetailList 对给定页面和对象ID列表按需执行单对象精算并返回完整详情切片
// 入参: index 零基页面索引, ids 去重保序的对象ID列表
// 返回: []any 完整对象详情列表, error 提取或取消错误
func (e *businessEngine) objectDetailList(index int, ids []string) ([]any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	return e.objectDetailListWithEditor(index, ids)
}

// objectDetailListWithEditor 基于当前引擎绑定的编辑器对给定页面和对象ID列表执行单对象精算
// 入参: index 零基页面索引, ids 去重保序的对象ID列表
// 返回: []any 完整对象详情列表, error 提取或取消错误
func (e *businessEngine) objectDetailListWithEditor(index int, ids []string) ([]any, error) {
	if e.currentEditor == nil || e.currentSession == nil {
		return nil, fmt.Errorf("no document is being edited")
	}
	ctx := e.operationContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []any{}, nil
	}
	if err := e.ensureEditorPreviewPage(ctx, index); err != nil {
		return nil, err
	}
	var page *ofdgo.PageContent
	var barcodes []ofdgo.BarcodeInfo
	var revision uint64
	var pageErr error
	e.withEditor(func() {
		if !sameRenderBackends(e.currentEditor.Backends(), e.currentSession.Renderer.Backends()) {
			e.currentEditor.SetRenderBackends(e.currentSession.Renderer.Backends())
		}
		revision = e.currentEditor.Revision()
		page, pageErr = e.currentEditor.PageContext(ctx, index)
		if pageErr == nil {
			barcodes, _ = e.currentEditor.PageBarcodes(index)
		}
	})
	if pageErr != nil {
		return nil, pageErr
	}
	barcodesByID := indexBarcodes(barcodes)
	sessionPage, _ := e.currentSession.pageContent(index)
	if sessionPage == nil {
		sessionPage = page
	}
	defer e.currentSession.Renderer.BindPageResources(sessionPage)()
	pageBox, err := e.currentSession.pageBox(index, sessionPage)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	type locatedPageObj struct {
		layer  ofdgo.Layer
		order  int
		object ofdgo.GraphicObject
	}
	var targetPlain map[string]locatedPageObj
	needPlain := false
	needAnnot := false
	needTemplate := false
	needSignature := false
	for _, id := range ids {
		switch {
		case strings.Contains(id, "/"):
			if strings.HasPrefix(id, "template:") {
				needTemplate = true
			}
		case strings.HasPrefix(id, "annotation:"):
			needAnnot = true
		case strings.HasPrefix(id, "signature:"):
			needSignature = true
		default:
			needPlain = true
		}
	}
	if needPlain {
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			if !strings.Contains(id, "/") && !strings.HasPrefix(id, "annotation:") && !strings.HasPrefix(id, "template:") && !strings.HasPrefix(id, "signature:") {
				want[id] = true
			}
		}
		targetPlain = make(map[string]locatedPageObj, len(want))
		for _, layer := range page.Content.Layer {
			for order, object := range layer.Objects {
				if id, ok := graphicObjectID(object); ok && want[id] {
					targetPlain[id] = locatedPageObj{layer: layer, order: order, object: object}
				}
			}
		}
	}
	var textBoxes map[string]ofdgo.Box
	loadTextBoxes := func() error {
		if textBoxes != nil {
			return nil
		}
		text, err := e.currentSession.pageText(index)
		if err != nil {
			return err
		}
		textBoxes = make(map[string]ofdgo.Box)
		for _, run := range text.Runs {
			for _, box := range run.Boxes {
				if box.W <= 0 || box.H <= 0 {
					continue
				}
				prev, exists := textBoxes[run.ID]
				if !exists {
					textBoxes[run.ID] = box
					continue
				}
				x, y := math.Min(prev.X, box.X), math.Min(prev.Y, box.Y)
				textBoxes[run.ID] = ofdgo.Box{X: x, Y: y, W: math.Max(prev.X+prev.W, box.X+box.W) - x, H: math.Max(prev.Y+prev.H, box.Y+box.H) - y}
			}
		}
		return nil
	}
	var annotsByID map[string]ofdgo.Annotation
	if needAnnot {
		annots, err := e.currentSession.Reader.PageAnnotationsContext(ctx, page.ID)
		if err != nil {
			return nil, err
		}
		annotsByID = make(map[string]ofdgo.Annotation, len(annots))
		for _, a := range annots {
			annotsByID[a.ID] = a
		}
	}
	var stampsByID map[string]ofdgo.SignatureStampCapability
	if needSignature {
		var stamps []ofdgo.SignatureStampCapability
		var stampErr error
		e.withEditor(func() {
			stamps, stampErr = e.currentEditor.PageSignatureStampCapabilities(index)
		})
		if stampErr != nil {
			return nil, stampErr
		}
		stampsByID = make(map[string]ofdgo.SignatureStampCapability, len(stamps))
		for _, st := range stamps {
			if st.Stamp.ID != "" && st.Stamp.SignatureID != "" {
				stampsByID[st.Stamp.ObjectID()] = st
			}
		}
	}
	var tplDefs map[string]ofdgo.TemplatePage
	if needTemplate && e.currentSession.doc != nil {
		tplDefs = make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
		for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
			if normID := normalizeTemplateID(tpl.ID); normID != "" {
				if _, exists := tplDefs[normID]; !exists {
					tplDefs[normID] = tpl
				}
			}
		}
	}
	details := make([]any, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(id, "annotation:") {
			annotID := strings.TrimPrefix(id, "annotation:")
			annotation, ok := annotsByID[annotID]
			if !ok || (annotation.Visible != nil && !*annotation.Visible) {
				continue
			}
			var appearanceObjects []ofdgo.GraphicObject
			var appearanceBoundary string
			if annotation.Appearance != nil {
				appearanceObjects = annotation.Appearance.Objects
				appearanceBoundary = annotation.Appearance.Boundary
			}
			box, contours, geomErr := e.currentSession.Renderer.AnnotationGeometryContext(ctx, annotation)
			if geomErr != nil && (ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded)) {
				return nil, geomErr
			}
			hasVisibleAppearance := annotationHasVisibleAppearance(appearanceObjects)
			capabilities := map[string]any{"update": true, "transform": true, "arrange": true, "copy": true, "delete": true, "children": hasVisibleAppearance}
			if geomErr != nil {
				capabilities["transform"], capabilities["arrange"], capabilities["children"] = false, false, false
				capabilities["reason"], capabilities["reasonCode"] = geomErr.Error(), "invalidObject"
			}
			if box.W <= 0 || box.H <= 0 {
				box, _ = ofdgo.ParseBox(appearanceBoundary)
			}
			if hasOffset {
				if box.W > 0 && box.H > 0 {
					box.X += offsetX
					box.Y += offsetY
				}
				contours = translateContours(contours, offsetX, offsetY)
			}
			paths := make([]any, len(contours))
			for i, contour := range contours {
				paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
			}
			alpha, mixed := 255, false
			for i, obj := range appearanceObjects {
				value := graphicObjectAlpha(obj)
				current := 255
				if value != nil {
					current = *value
				}
				if i == 0 {
					alpha = current
				} else if current != alpha {
					mixed = true
				}
			}
			annotAngle := 0.0
			if len(appearanceObjects) > 0 {
				annotAngle = objectAngle(appearanceObjects[0])
				for _, obj := range appearanceObjects[1:] {
					if math.Abs(objectAngle(obj)-annotAngle) > 0.05 {
						annotAngle = 0
						break
					}
				}
			}
			item := map[string]any{
				"id":             id,
				"type":           "Annotation",
				"annotationType": annotation.Type,
				"x":              box.X,
				"y":              box.Y,
				"width":          box.W,
				"height":         box.H,
				"angle":          annotAngle,
				"remark":         annotation.Remark,
				"creator":        annotation.Creator,
				"alpha":          alpha,
				"alphaMixed":     mixed,
				"capabilities":   capabilities,
				"lite":           false,
			}
			if len(appearanceObjects) == 0 && strings.TrimSpace(annotation.Remark) != "" {
				item["note"] = true
			} else {
				item["contours"] = paths
				if !hasVisibleAppearance {
					item["passive"] = true
				}
			}
			details = append(details, item)
			continue
		}
		if strings.HasPrefix(id, "signature:") {
			st, ok := stampsByID[id]
			if !ok {
				continue
			}
			box := st.Stamp.Bounds()
			if box.W <= 0 || box.H <= 0 {
				continue
			}
			if hasOffset {
				box.X += offsetX
				box.Y += offsetY
			}
			var detail ofdgo.SignatureStampDetail
			var detailErr error
			hasDetail := false
			stampPath := st.Path
			if stampPath.Signature == "" || stampPath.ID == "" {
				stampPath, detailErr = parseSignatureStampPath(id)
			}
			if detailErr == nil {
				e.withEditor(func() {
					detail, detailErr = e.currentEditor.SignatureStampDetail(ctx, index, stampPath)
				})
			}
			if detailErr != nil && (ctx.Err() != nil || errors.Is(detailErr, context.Canceled) || errors.Is(detailErr, context.DeadlineExceeded)) {
				return nil, detailErr
			}
			if detailErr == nil {
				hasDetail = true
			}
			entry := map[string]any{
				"id":           id,
				"type":         "Signature",
				"x":            box.X,
				"y":            box.Y,
				"width":        box.W,
				"height":       box.H,
				"capabilities": e.editorCapabilities(st.Capabilities, "Signature"),
				"lite":         false,
			}
			e.applySignatureStampDetail(entry, detail, hasDetail, box, offsetX, offsetY, hasOffset)
			details = append(details, entry)
			continue
		}
		if strings.Contains(id, "/") {
			sep := strings.LastIndex(id, "/")
			parentKey, memberPart := id[:sep], id[sep+1:]
			memberIdx, idxErr := strconv.Atoi(memberPart)
			if idxErr != nil || memberIdx < 0 {
				continue
			}
			var member ofdgo.CompositeMember
			var templateAttr, fontTemplateID string
			var fontLookup func(string) string
			var imgPath ofdgo.ObjectPath
			if strings.HasPrefix(parentKey, "template:") && !strings.Contains(parentKey, "/") {
				rawTpl := strings.TrimPrefix(parentKey, "template:")
				tplID, unescErr := url.QueryUnescape(rawTpl)
				if unescErr != nil {
					continue
				}
				normID := normalizeTemplateID(tplID)
				tpl, hasTpl := tplDefs[normID]
				if !hasTpl {
					continue
				}
				var members []ofdgo.CompositeMember
				var memErr error
				if cached, ok := e.currentSession.editorObjCache.getTemplateMembers(revision, normID); ok {
					members = cached
				} else {
					e.withEditor(func() {
						members, memErr = e.currentEditor.CompositeObjectsContext(ctx, index, ofdgo.ObjectPath{Template: tplID})
						if memErr == nil {
							e.currentSession.editorObjCache.setTemplateMembers(revision, normID, members)
						}
					})
					if memErr != nil {
						if ctx.Err() != nil || errors.Is(memErr, context.Canceled) || errors.Is(memErr, context.DeadlineExceeded) {
							return nil, memErr
						}
						continue
					}
				}
				if memberIdx >= len(members) {
					continue
				}
				member = members[memberIdx]
				templateAttr, fontTemplateID = tplID, tplID
				imgPath = ofdgo.ObjectPath{Template: tplID}
				fontLookup = e.templateFontLookup(ctx, revision, tplID, ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			} else {
				parentPath, pathErr := e.compositePath(parentKey)
				if pathErr != nil {
					continue
				}
				var members []ofdgo.CompositeMember
				var memErr error
				e.withEditor(func() {
					members, memErr = e.currentEditor.CompositeObjectsAt(index, parentPath, []int{memberIdx})
				})
				if memErr != nil {
					if ctx.Err() != nil || errors.Is(memErr, context.Canceled) || errors.Is(memErr, context.DeadlineExceeded) {
						return nil, memErr
					}
					continue
				}
				if len(members) == 0 {
					continue
				}
				member = members[0]
				fontTemplateID = parentPath.Template
				imgPath = parentPath
				if fontTemplateID != "" {
					tpl := tplDefs[normalizeTemplateID(fontTemplateID)]
					fontLookup = e.templateFontLookup(ctx, revision, fontTemplateID, ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
				}
			}
			item, buildErr := e.buildCompositeMemberBase(index, revision, parentKey, memberIdx, member, offsetX, offsetY, hasOffset, shift, templateAttr, fontTemplateID, fontLookup)
			if buildErr != nil {
				return nil, buildErr
			}
			if item == nil {
				continue
			}
			e.withEditor(func() {
				e.editorAppearance(item, member.Object, member.Capabilities.Paint, member.StrokeScale)
				if member.Object.Type == "ImageObject" && member.Object.ImageObject != nil {
					if sz, imgErr := e.currentEditor.ImageSizeAt(index, imgPath, member.Object.ImageObject.ResourceID); imgErr == nil && sz.X > 0 && sz.Y > 0 {
						item["imageWidth"] = sz.X
						item["imageHeight"] = sz.Y
					}
				}
				if member.Object.Type == "CompositeObject" && member.Object.CompositeObject != nil {
					if table, frame, matrix, layout, tableErr := e.currentEditor.CompositeTableSnapshot(index, member); tableErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorTableScoped(item, member.Object, table, index, revision, frame, matrix, layout, fontTemplateID, fontLookup)
					} else if value, frame, matrix, richErr := e.currentEditor.CompositeRichText(index, member); richErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichTextScoped(item, member.Object, value, index, revision, frame, matrix, fontTemplateID, fontLookup)
					}
				}
			})
			if item["richText"] != nil {
				if fontID, ok := item["font"].(string); ok {
					item["fontName"] = e.resolveFontName(index, revision, fontTemplateID, fontID, fontLookup)
				}
			}
			item["lite"] = false
			details = append(details, item)
			continue
		}
		loc, ok := targetPlain[id]
		if !ok {
			continue
		}
		var objInfo ofdgo.ObjectInfo
		var infoErr error
		var isTable bool
		var tableVal ofdgo.Table
		var tableFrame ofdgo.Box
		var tableMatrix ofdgo.Matrix
		var tableLayout ofdgo.TableLayout
		e.withEditor(func() {
			objInfo, infoErr = e.currentEditor.ObjectInfoContext(ctx, index, id)
			if infoErr != nil {
				return
			}
			if _, isBarcode := barcodesByID[id]; !isBarcode && loc.object.Type == "CompositeObject" && loc.object.CompositeObject != nil && loc.object.CompositeObject.Clips == nil {
				if t, local, mat, lay, tErr := e.currentEditor.TableSnapshot(index, id); tErr == nil {
					if _, richErr := e.currentEditor.RichText(index, id); richErr != nil {
						if hasOffset {
							mat = shift.Multiply(mat)
						}
						isTable, tableVal, tableFrame, tableMatrix, tableLayout = true, t, local, mat, lay
					}
				}
			}
		})
		if infoErr != nil {
			if ctx.Err() != nil || errors.Is(infoErr, context.Canceled) || errors.Is(infoErr, context.DeadlineExceeded) {
				return nil, infoErr
			}
			continue
		}
		capability := objInfo.Capabilities
		position := objInfo.Position
		object := loc.object
		var box ofdgo.Box
		var contours []ofdgo.ObjectContour
		var geomErr error
		if isTable {
			box = tableMatrix.TransformBox(tableFrame)
		} else if object.Type == "TextObject" {
			if err := loadTextBoxes(); err != nil {
				return nil, err
			}
			box = textBoxes[id]
		} else {
			box, contours, geomErr = e.currentSession.Renderer.ObjectGeometryContext(ctx, object, loc.layer.DrawParam)
			if geomErr == nil && hasOffset {
				if box.W > 0 && box.H > 0 {
					box.X += offsetX
					box.Y += offsetY
				}
				contours = translateContours(contours, offsetX, offsetY)
			}
		}
		if geomErr != nil {
			if ctx.Err() != nil || errors.Is(geomErr, context.Canceled) || errors.Is(geomErr, context.DeadlineExceeded) {
				return nil, geomErr
			}
			continue
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		item := map[string]any{
			"id":           id,
			"type":         object.Type,
			"x":            box.X,
			"y":            box.Y,
			"width":        box.W,
			"height":       box.H,
			"order":        loc.order,
			"position":     position.Index,
			"count":        position.Count,
			"container":    position.Container,
			"angle":        objectAngle(object),
			"capabilities": e.editorCapabilities(capability, object.Type),
			"lite":         false,
		}
		scale := 1.0
		if object.Type == "PathObject" {
			scale = e.editorPathScale(*object.PathObject)
			path := object.PathObject
			kind, geometry := path.Shape()
			if capability.Update && (kind == "" || kind.IsFramed()) {
				if frameKind, fBox, matrix := path.ShapeFrame(); frameKind != "" && (kind == "" || !shapeMatrixUpright(matrix)) {
					if hasOffset {
						matrix = shift.Multiply(matrix)
					}
					item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(fBox), "matrix": e.editorMatrix(matrix)}
					kind = ""
				}
			}
			if kind != "" && capability.Update {
				if hasOffset {
					geometry.X += offsetX
					geometry.Y += offsetY
				}
				item["shape"] = string(kind)
				item["geometry"] = map[string]any{"x": geometry.X, "y": geometry.Y, "width": geometry.W, "height": geometry.H}
			} else if item["oriented"] == nil {
				if outline, outErr := e.currentSession.Renderer.PathOutline(*path); outErr == nil {
					if hasOffset {
						outline = translateSVGPath(outline, offsetX, offsetY)
					}
					item["outline"] = outline
				}
				if boundary, bErr := ofdgo.ParseBox(path.Boundary); bErr == nil {
					matrix := ofdgo.TranslationMatrix(boundary.X, boundary.Y).Multiply(ofdgo.NewMatrix(path.CTM))
					if hasOffset {
						matrix = shift.Multiply(matrix)
					}
					if localBox, ok := pathContourFrame(matrix, contours); ok {
						item["frame"] = map[string]any{"box": e.editorBox(localBox), "matrix": e.editorMatrix(matrix)}
					}
				}
			}
		}
		if !isTable && (object.Type == "PathObject" || object.Type == "ImageObject" || object.Type == "CompositeObject") {
			paths := make([]any, len(contours))
			for i, contour := range contours {
				paths[i] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
			}
			item["contours"] = paths
		}
		if object.Type == "ImageObject" && capability.Update {
			full, imgErr := object.ImageObject.ImageBounds()
			if imgErr != nil {
				return nil, imgErr
			}
			if hasOffset {
				full.X += offsetX
				full.Y += offsetY
			}
			item["imageBounds"] = e.editorBox(full)
		}
		if object.Type == "ImageObject" {
			item["imageResource"] = object.ImageObject.ResourceID
		}
		if object.Type == "TextObject" {
			item["bounds"] = e.editorBox(box)
			value, layout := object.TextObject.TextLayout()
			item["text"], item["font"], item["fontName"], item["size"] = value, object.TextObject.Font, e.pageFontName(index, object.TextObject.Font), object.TextObject.Size
			item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
			item["letterSpacing"] = layout.LetterSpacing
			item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
			if capability.Reflow {
				frame, frameErr := object.TextObject.TextFrame()
				if frameErr != nil {
					return nil, frameErr
				}
				boundary, _ := ofdgo.ParseBox(object.TextObject.Boundary)
				matrix := ofdgo.TranslationMatrix(boundary.X+offsetX, boundary.Y+offsetY).Multiply(ofdgo.NewMatrix(object.TextObject.CTM))
				inverse, _ := matrix.Invert()
				local := inverse.TransformBox(box)
				width := math.Max(object.TextObject.Size, local.X+local.W)
				if capability.LayoutKnown {
					item["paragraphWidth"] = frame.W
					width = frame.W
				}
				frame = ofdgo.Box{W: width, H: math.Max(object.TextObject.Size, local.Y+local.H)}
				item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix)}
				if capability.LayoutKnown {
					bounds := matrix.TransformBox(frame)
					item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
				}
			}
			if codes := object.TextObject.TextCode; len(codes) > 1 {
				first, _ := strconv.ParseFloat(codes[0].Y, 64)
				second, _ := strconv.ParseFloat(codes[1].Y, 64)
				item["lineHeight"] = second - first
			}
		}
		e.withEditor(func() {
			e.editorAppearance(item, object, capability.Paint, scale)
			if object.Type == "ImageObject" && object.ImageObject != nil {
				if sz, imgErr := e.currentEditor.PageImageSize(index, object.ImageObject.ResourceID); imgErr == nil && sz.X > 0 && sz.Y > 0 {
					item["imageWidth"] = sz.X
					item["imageHeight"] = sz.Y
				}
			}
			if object.Type == "CompositeObject" {
				if isTable {
					e.editorTable(item, object, tableVal, index, tableFrame, tableMatrix, tableLayout)
				} else if bc, isBarcode := barcodesByID[id]; isBarcode {
					applyEditorBarcode(item, bc, compositeObjectHasTransform(object))
				} else if value, richErr := e.currentEditor.RichText(index, id); richErr == nil {
					if local, matrix, frameErr := e.currentEditor.RichTextFrame(index, id); frameErr == nil {
						if hasOffset {
							matrix = shift.Multiply(matrix)
						}
						e.editorRichText(item, object, value, index, local, matrix)
					}
				}
			}
		})
		details = append(details, item)
	}
	return details, nil
}

// changeAnnotations 修改注解说明、平移、删除同页注解或跨页原子批量删除注解，复用会话历史与预览
// 入参: args 页面索引、注解标识数组、操作及参数
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) changeAnnotations(args []platformValue) (any, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("missing annotation arguments")
	}
	action := args[2].String()
	switch action {
	case "update", "move":
		if len(args) < 5 {
			return nil, fmt.Errorf("missing annotation %s arguments", action)
		}
	case "deleteBatch":
		if len(args) < 4 {
			return nil, fmt.Errorf("missing annotation batch arguments")
		}
	case "delete":
	default:
		return nil, fmt.Errorf("unsupported annotation action %q", action)
	}
	return e.changeObjects(func() error {
		if action == "deleteBatch" {
			var groups []struct {
				Page int      `json:"page"`
				IDs  []string `json:"ids"`
			}
			if err := json.Unmarshal([]byte(args[3].String()), &groups); err != nil {
				return err
			}
			byPage := make(map[int][]string, len(groups))
			var pages []int
			for _, g := range groups {
				for _, id := range g.IDs {
					trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(id), "annotation:"))
					if trimmed == "" {
						continue
					}
					if _, exists := byPage[g.Page]; !exists {
						pages = append(pages, g.Page)
					}
					if !slices.Contains(byPage[g.Page], trimmed) {
						byPage[g.Page] = append(byPage[g.Page], trimmed)
					}
				}
			}
			for _, page := range pages {
				if err := e.currentEditor.DeleteAnnotations(page, byPage[page]); err != nil {
					return err
				}
			}
			return nil
		}
		ids := e.stringsFromJS(args[1])
		for i := range ids {
			ids[i] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ids[i]), "annotation:"))
		}
		switch action {
		case "update":
			if len(ids) != 1 {
				return fmt.Errorf("select one annotation to update")
			}
			return e.currentEditor.UpdateAnnotation(args[0].Int(), ids[0], args[3].String(), args[4].String())
		case "move":
			return e.currentEditor.MoveAnnotations(args[0].Int(), ids, args[3].Float(), args[4].Float())
		default:
			return e.currentEditor.DeleteAnnotations(args[0].Int(), ids)
		}
	})
}

// readAnnotation 获取编辑面板所需的注解内容，不修改文件
// 入参: args 页面索引与注解标识
// 返回: any 面板数据, error 错误信息
func (e *businessEngine) readAnnotation(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("missing annotation arguments")
	}
	annotation, err := e.currentEditor.Annotation(args[0].Int(), strings.TrimPrefix(args[1].String(), "annotation:"))
	if err != nil {
		return nil, err
	}
	texts, err := e.currentEditor.AnnotationTexts(args[0].Int(), annotation.ID)
	if err != nil {
		return nil, err
	}
	info := map[string]any{"texts": texts, "remark": annotation.Remark, "creator": annotation.Creator}
	if annotation.Type == "Link" {
		info["linkKind"] = "keep"
		link, err := e.currentEditor.AnnotationLink(args[0].Int(), annotation.ID)
		if err == nil && link.URI != nil {
			info["linkKind"], info["linkURI"], info["linkBase"] = "uri", link.URI.URI, link.URI.Base
			info["linkTarget"] = link.URI.Target
		} else if err == nil && link.Goto != nil && link.Goto.Dest != nil {
			if index := e.currentSession.doc.PageIndex(link.Goto.Dest.PageID); index >= 0 {
				info["linkKind"], info["linkPage"] = "page", index+1
			}
		}
	}
	return info, nil
}

// writeAnnotation 原子创建多页注解或修改现有链接、重复文字
// 入参: args 当前页面、JSON选项、字体字节、图片字节
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) writeAnnotation(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing annotation arguments")
	}
	var options annotationOptions
	if err := json.Unmarshal([]byte(args[1].String()), &options); err != nil {
		return nil, err
	}
	if options.Kind == "link" && options.ID != "" && options.Keep {
		if err := e.requireActiveEditor(); err != nil {
			return nil, err
		}
		return e.editorSummary(), nil
	}
	page := args[0].Int()
	var ids []string
	result, err := e.changeObjects(func() error {
		font, resource := "", ""
		if !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
			if err != nil {
				return err
			}
		}
		if !isNilValue(args[3]) {
			data, err := e.bytesFromJS(args[3])
			if err != nil {
				return err
			}
			resource, err = e.currentEditor.AddImage(data)
			if err != nil {
				return err
			}
			size, err := e.currentEditor.ImageSize(resource)
			if err != nil {
				return err
			}
			options.Height = options.Width * float64(size.Y) / float64(size.X)
		}
		if options.Kind == "replace" {
			style := ofdgo.TextStyle{Font: font}
			_, err := e.currentEditor.ReplaceAnnotationText(page, options.ID, options.Old, options.Text, style)
			return err
		}
		target := ofdgo.AnnotationLink{URI: &ofdgo.URI{URI: options.URI, Base: options.Base}}
		if options.Target > 0 {
			if options.Target > e.currentEditor.PageCount() {
				return fmt.Errorf("destination page is out of range")
			}
			page, err := e.currentEditor.PageContext(e.operationContext(), options.Target-1)
			if err != nil {
				return err
			}
			target = ofdgo.AnnotationLink{Dest: &ofdgo.Dest{Type: "Fit", PageID: page.ID}}
		}
		if options.Kind == "link" && options.ID != "" {
			if target.URI != nil {
				previous, err := e.currentEditor.AnnotationLink(page, options.ID)
				if err != nil {
					return err
				}
				if previous.URI != nil {
					target.URI.Target = previous.URI.Target
				}
			}
			return e.currentEditor.UpdateAnnotationLink(page, options.ID, target)
		}
		if math.IsNaN(options.Width) || math.IsInf(options.Width, 0) || math.IsNaN(options.Height) || math.IsInf(options.Height, 0) || options.Width <= 0 || options.Height <= 0 || options.Alpha < 0 || options.Alpha > 255 {
			return fmt.Errorf("invalid annotation dimensions or opacity")
		}
		pages, err := ofdgo.ParsePageRange(options.Pages, e.currentEditor.PageCount())
		if err != nil {
			return err
		}
		if options.Kind == "watermark" {
			boundary := fmt.Sprintf("0 0 %g %g", options.Width, options.Height)
			var object ofdgo.GraphicObject
			if resource != "" {
				object = ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &ofdgo.ImageObject{ResourceID: resource, Boundary: boundary, Alpha: &options.Alpha}}
			} else {
				text := ofdgo.TextObject{Font: font, Size: options.Size, Boundary: boundary, Alpha: &options.Alpha}
				if err := e.currentEditor.LayoutText(&text, options.Text, ofdgo.TextLayout{Align: "center"}); err != nil {
					return err
				}
				if err := e.setTextColor(&text, options.Color); err != nil {
					return err
				}
				object = ofdgo.GraphicObject{Type: "TextObject", TextObject: &text}
			}
			added, err := e.currentEditor.AddWatermarks(e.operationContext(), pages, object, ofdgo.WatermarkOptions{Creator: options.Creator, Angle: options.Angle, Tile: options.Tile, Gap: options.Gap, RelativeArea: options.Area})
			if err != nil {
				return err
			}
			for i, index := range pages {
				if index == page {
					ids = append(ids, "annotation:"+added[i])
				}
			}
			return nil
		}
		ctx := e.operationContext()
		var added []string
		if options.Kind == "link" {
			links := make([]ofdgo.LinkAnnotation, len(pages))
			for i, index := range pages {
				box, err := e.pageBoxFromViewport(index, ofdgo.Box{X: options.X, Y: options.Y, W: options.Width, H: options.Height})
				if err != nil {
					return err
				}
				links[i] = ofdgo.LinkAnnotation{Box: box, Target: target, Creator: options.Creator}
			}
			added, err = e.currentEditor.AddLinkAnnotationsContext(ctx, pages, links)
		} else {
			annotations := make([]ofdgo.Annotation, len(pages))
			for i, index := range pages {
				box, err := e.pageBoxFromViewport(index, ofdgo.Box{X: options.X, Y: options.Y, W: options.Width, H: options.Height})
				if err != nil {
					return err
				}
				switch options.Kind {
				case "note":
					annotations[i] = ofdgo.Annotation{Type: "Path", Creator: options.Creator, Remark: options.Text, Appearance: &ofdgo.Appearance{Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H)}}
				case "highlight":
					fill, stroke := true, false
					alpha := options.Alpha
					rgbColor := colorHexToRGB(options.Color)
					if rgbColor == "" {
						rgbColor = "255 235 59"
					}
					annotations[i] = ofdgo.Annotation{
						Type:    "Highlight",
						Creator: options.Creator,
						Remark:  options.Text,
						Appearance: &ofdgo.Appearance{
							Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H),
							Objects: []ofdgo.GraphicObject{{
								Type: "PathObject",
								PathObject: &ofdgo.PathObject{
									Boundary:        fmt.Sprintf("0 0 %g %g", box.W, box.H),
									Fill:            &fill,
									Stroke:          &stroke,
									FillColor:       &ofdgo.FillColor{Value: rgbColor},
									Alpha:           &alpha,
									AbbreviatedData: fmt.Sprintf("M 0 0 L %g 0 L %g %g L 0 %g C", box.W, box.W, box.H, box.H),
								},
							}},
						},
					}
				case "stamp":
					if resource == "" {
						return fmt.Errorf("stamp requires an image")
					}
					annotations[i], err = ofdgo.NewImageStampAnnotation(ofdgo.ImageStampOptions{ResourceID: resource, Box: box, Angle: options.Angle, Alpha: &options.Alpha, Creator: options.Creator})
					if err != nil {
						return err
					}
				default:
					return fmt.Errorf("unsupported annotation kind %q", options.Kind)
				}
			}
			added, err = e.currentEditor.AddAnnotationsContext(ctx, pages, annotations)
		}
		if err != nil {
			return err
		}
		for i, index := range pages {
			if index == page {
				ids = append(ids, "annotation:"+added[i])
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: ids}, nil
}

// parseRedactionOptions 解析前端传入的脱敏参数和可选覆盖字体
// 入参: raw JSON参数, fontArg 可选字体字节
// 返回: ofdgo.RedactionOptions 脱敏配置, error 解析错误
func (e *businessEngine) parseRedactionOptions(raw string, fontArg platformValue) (ofdgo.RedactionOptions, error) {
	var parsed redactOptionsJSON
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return ofdgo.RedactionOptions{}, err
		}
	}
	var fontData []byte
	if !isNilValue(fontArg) {
		var err error
		fontData, err = e.bytesFromJS(fontArg)
		if err != nil {
			return ofdgo.RedactionOptions{}, err
		}
	}
	return ofdgo.RedactionOptions{
		FillColor:       colorHexToRGB(parsed.FillColor),
		OverlayText:     parsed.OverlayText,
		OverlayColor:    colorHexToRGB(parsed.OverlayColor),
		OverlayFontData: fontData,
		OverlaySize:     parsed.OverlaySize,
		CleanRemarks:    parsed.CleanRemarks,
	}, nil
}

// redactRegions 对指定视口区域执行永久密文脱敏
// 入参: args 区域JSON数组、脱敏配置JSON、可选字体字节
// 返回: any 文档状态与脱敏统计, error 错误信息
func (e *businessEngine) redactRegions(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("invalid redaction arguments")
	}
	var rawRegions []ofdgo.RedactionRegion
	if err := json.Unmarshal([]byte(args[0].String()), &rawRegions); err != nil {
		return nil, err
	}
	var fontArg platformValue
	if len(args) > 2 {
		fontArg = args[2]
	}
	options, err := e.parseRedactionOptions(args[1].String(), fontArg)
	if err != nil {
		return nil, err
	}
	var report ofdgo.RedactionReport
	result, err := e.changeObjects(func() error {
		regions := make([]ofdgo.RedactionRegion, len(rawRegions))
		for i, r := range rawRegions {
			pb, pbErr := e.pageBoxFromViewport(r.Page, r.Box)
			if pbErr != nil {
				return pbErr
			}
			regions[i] = ofdgo.RedactionRegion{Page: r.Page, Box: pb}
		}
		var redactErr error
		report, redactErr = e.currentEditor.RedactRegions(regions, options)
		return redactErr
	})
	if err != nil {
		return nil, err
	}
	return editorRedactInfo{editorInfo: result.(editorInfo), Report: report}, nil
}

// redactSearch 按搜索条件批量执行永久密文脱敏
// 入参: args 页码数组、搜索词、搜索选项、脱敏配置JSON、可选字体字节
// 返回: any 文档状态与脱敏统计, error 错误信息
func (e *businessEngine) redactSearch(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 4 {
		return nil, fmt.Errorf("invalid search redaction arguments")
	}
	pages := e.indexesFromJS(args[0])
	query := args[1].String()
	searchOpts := readSearchOptions(args, 2)
	var fontArg platformValue
	if len(args) > 4 {
		fontArg = args[4]
	}
	options, err := e.parseRedactionOptions(args[3].String(), fontArg)
	if err != nil {
		return nil, err
	}
	var report ofdgo.RedactionReport
	result, err := e.changeObjects(func() error {
		var redactErr error
		report, redactErr = e.currentEditor.RedactSearch(pages, query, searchOpts, options)
		return redactErr
	})
	if err != nil {
		return nil, err
	}
	return editorRedactInfo{editorInfo: result.(editorInfo), Report: report}, nil
}

// generateVisualSeal 按样式参数生成高清透明PNG可视印章
// 入参: args 印章配置JSON、可选字体字节
// 返回: any PNG字节结果, error 生成错误
func (e *businessEngine) generateVisualSeal(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("invalid visual seal arguments")
	}
	var options ofdgo.VisualSealOptions
	if err := json.Unmarshal([]byte(args[0].String()), &options); err != nil {
		return nil, err
	}
	options.FontData = nil
	options.Color = colorHexToRGB(options.Color)
	if len(args) > 1 && !isNilValue(args[1]) {
		fontData, err := e.bytesFromJS(args[1])
		if err != nil {
			return nil, err
		}
		options.FontData = fontData
	}
	pngBytes, err := ofdgo.GenerateVisualSeal(options)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(pngBytes)}), nil
}

// removeImageBackground 自动去除手写签名图片白底并输出透明PNG
// 入参: args 图片字节、可选白色阈值
// 返回: any 透明PNG字节结果, error 图像处理错误
func (e *businessEngine) removeImageBackground(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("invalid image background arguments")
	}
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	threshold := uint8(225)
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		v := args[1].Int()
		if v > 0 && v <= 255 {
			threshold = uint8(v)
		}
	}
	pngBytes, err := ofdgo.RemoveWhiteBackground(data, threshold)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(pngBytes)}), nil
}

// insertInk 将一笔采样写为一个标准矢量对象，复用内部插入与撤销逻辑
// 入参: args 页面、JSON采样、线宽、压感开关、颜色及可选父路径
// 返回: any 文档和选区, error 错误信息
func (e *businessEngine) insertInk(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	var points []ofdgo.InkPoint
	if err := json.Unmarshal([]byte(args[1].String()), &points); err != nil {
		return nil, err
	}
	pageBox, err := e.editorPageBox(args[0].Int())
	if err != nil {
		return nil, err
	}
	if pageBox.X != 0 || pageBox.Y != 0 {
		for i := range points {
			points[i].X += pageBox.X
			points[i].Y += pageBox.Y
		}
	}
	path, err := ofdgo.NewInk(points, args[2].Float(), args[3].Bool())
	if err != nil {
		return nil, err
	}
	if path.Fill != nil && *path.Fill {
		err = e.setEditorColor(path.FillColor, args[4].String())
	} else {
		err = e.setEditorColor((*ofdgo.FillColor)(path.StrokeColor), args[4].String())
	}
	if err != nil {
		return nil, err
	}
	return e.insertEditorObject(args[0].Int(), ofdgo.GraphicObject{Type: "PathObject", PathObject: &path}, args[5:])
}

// changeSelection 原子处理正文、注解及内部对象混选，保持统一历史
// 入参: args 页面索引、标识列表、操作与参数
// 返回: any 文档与新选区, error 错误信息
func (e *businessEngine) changeSelection(args []platformValue) (any, error) {
	var selected []string
	result, err := e.changeAtomicObjects(func() error {
		page, operation := args[0].Int(), args[2].String()
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		switch operation {
		case "align", "distribute":
			return e.arrangeEditorSelection(page, e.stringsFromJS(args[1]), operation, args[3].String())
		case "delete":
			return e.currentEditor.DeleteTargets(page, paths)
		case "copy":
			selected, err = e.currentEditor.CopyTargets(page, paths, args[3].Float(), args[4].Float())
			return err
		case "pasteStyle":
			_, err := e.applyCopiedStyle(page, paths, nil)
			return err
		case "paint", "textColor":
			return e.applySelectionPaint(page, e.stringsFromJS(args[1]), paths, operation, args[3:])
		case "style":
			return e.currentEditor.StyleTargets(page, paths, e.objectStyle(args[3]))
		case "erase":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{
				X: args[3].Float(), Y: args[4].Float(), W: args[5].Float(), H: args[6].Float(),
			})
			if err != nil {
				return err
			}
			return e.currentEditor.EraseTargets(page, paths, box)
		case "erasePath":
			points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[3]))
			if err != nil {
				return err
			}
			return e.currentEditor.EraseTargetsPath(page, paths, points)
		case "rotate":
			return e.currentEditor.RotateTargetsAngle(page, paths, args[3].Float())
		case "flip":
			return e.currentEditor.FlipTargets(page, paths, args[3].String())
		case "resize":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{
				X: args[3].Float(), Y: args[4].Float(), W: args[5].Float(), H: args[6].Float(),
			})
			if err != nil {
				return err
			}
			return e.currentEditor.ResizeTargets(page, paths, box)
		case "transform":
			dx, dy, scale := args[3].Float(), args[4].Float(), args[5].Float()
			if scale <= 0 {
				return fmt.Errorf("scale must be positive")
			}
			dx, dy, err = e.pageTransformFromViewport(page, dx, dy, scale)
			if err != nil {
				return err
			}
			matrix := ofdgo.NewMatrix(fmt.Sprintf("%g 0 0 %g %g %g", scale, scale, dx, dy))
			return e.currentEditor.TransformTargets(page, paths, matrix)
		case "matrix":
			matrix, err := e.pageMatrixFromViewport(page, args[3:])
			if err != nil {
				return err
			}
			return e.currentEditor.TransformTargets(page, paths, matrix)
		default:
			return fmt.Errorf("unsupported mixed selection operation %q", operation)
		}
	})
	if err != nil || selected == nil {
		return result, err
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: selected}, nil
}

// arrangeEditorSelection 对跨容器选区统一对齐或分布，不改变各自绘制层级
// 入参: page 页面, ids 标识, operation 操作, direction 方向
// 返回: error 错误信息
func (e *businessEngine) arrangeEditorSelection(page int, ids []string, operation, direction string) error {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	return e.currentEditor.ArrangeTargets(page, paths, operation == "distribute", direction)
}

// editorTargetPaths 将画布标识解析为完整对象路径
// 入参: ids 画布标识
// 返回: []ofdgo.ObjectPath 对象路径, error 路径错误
func (e *businessEngine) editorTargetPaths(ids []string) ([]ofdgo.ObjectPath, error) {
	paths := make([]ofdgo.ObjectPath, len(ids))
	for i, id := range ids {
		path, err := e.compositePath(id)
		if err != nil {
			return nil, err
		}
		paths[i] = path
	}
	return paths, nil
}

// captureEditorSelection 捕获正文、注解及内部对象的独立副本
// 入参: page 页面索引, ids 画布标识
// 返回: *editorClipboard 快照, error 错误信息
func (e *businessEngine) captureEditorSelection(page int, ids []string) (*editorClipboard, error) {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return nil, err
	}
	box, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	selection, err := e.currentEditor.CaptureTargets(page, paths)
	return &editorClipboard{selection: selection, originX: box.X, originY: box.Y}, err
}

// pasteEditorSelection 原子粘贴正文和注解，共享字体与图片数据并对齐跨页原点
// 入参: page 目标页, clipboard 快照, dx 横向位移, dy 纵向位移
// 返回: []string 新画布标识, error 错误信息
func (e *businessEngine) pasteEditorSelection(page int, clipboard *editorClipboard, dx, dy float64) ([]string, error) {
	box, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	ids, annotations, err := e.currentEditor.PasteSelection(page, clipboard.selection, dx+box.X-clipboard.originX, dy+box.Y-clipboard.originY)
	for _, id := range annotations {
		ids = append(ids, "annotation:"+id)
	}
	return ids, err
}

// editorCapabilities 统一顶层与内部对象的操作能力和受限原因
// 入参: capability 库层能力, kind 对象类型
// 返回: map[string]any 前端能力
func (e *businessEngine) editorCapabilities(capability ofdgo.ObjectCapabilities, kind string) map[string]any {
	result := map[string]any{"update": capability.Update, "paint": capability.Paint, "replaceFont": capability.ReplaceFont, "reflow": capability.Reflow, "layoutKnown": capability.LayoutKnown, "transform": capability.Transform, "arrange": capability.Arrange, "copy": capability.Copy, "delete": capability.Delete, "order": capability.Order, "reason": capability.Reason, "reasonCode": string(capability.ReasonCode),
		"replaceImage": capability.ReplaceImage, "cropImage": capability.CropImage, "fitImage": capability.FitImage, "resetCrop": capability.ResetCrop, "ungroup": capability.Ungroup, "stretch": capability.Stretch, "children": capability.Transform && kind == "CompositeObject"}
	result["textContent"] = capability.TextContent
	result["rewriteText"] = capability.RewriteText
	if missing := capability.MissingGlyphs; missing != nil {
		result["missingGlyphs"] = map[string]any{"fontID": missing.FontID, "characters": missing.Characters}
	}
	return result
}

// editorAppearance 提供对象自身透明度及有效绘制外观，不混入父对象透明度
// 入参: item 前端对象, object 有效样式, paint 是否可改色, scale 描边页面倍率
func (e *businessEngine) editorAppearance(item map[string]any, object ofdgo.GraphicObject, paint bool, scale float64) {
	links := 0
	for _, action := range object.Actions() {
		if action.Event == "CLICK" && (action.URI != nil || action.Goto != nil) {
			links++
			if action.Goto != nil && action.Goto.Dest != nil {
				gotoAction, dest := *action.Goto, e.viewportDest(*action.Goto.Dest)
				gotoAction.Dest, action.Goto = &dest, &gotoAction
			}
			if data, err := MarshalJSON(action); err == nil {
				item["link"] = string(data)
			}
		}
	}
	item["linkCount"] = links
	alpha := graphicObjectAlpha(object)
	var fill, stroke *ofdgo.FillColor
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			item["bold"], item["italic"] = object.TextObject.Weight >= 700, object.TextObject.Italic
			fill = object.TextObject.FillColor
			stroke = (*ofdgo.FillColor)(object.TextObject.StrokeColor)
			if paint {
				item["color"] = e.editorColorHex(object.TextObject.FillColor)
			}
		}
	case "ImageObject":
		if object.ImageObject != nil {
			item["imageBorder"] = object.ImageObject.Border != nil
			item["borderColor"] = "#000000"
			if border := object.ImageObject.Border; border != nil {
				item["borderColor"] = e.editorColorHex((*ofdgo.FillColor)(border.BorderColor))
			}
			if data, err := MarshalJSON(object.ImageObject.Border); err == nil {
				item["borderStyle"] = string(data)
			}
		}
	case "PathObject":
		if path := object.PathObject; path != nil {
			fill = path.FillColor
			stroke = (*ofdgo.FillColor)(path.StrokeColor)
			if box, err := ofdgo.ParseBox(path.Boundary); err == nil {
				item["paintSize"] = []any{box.W, box.H}
			}
			item["dashPattern"], item["cap"], item["join"], item["dashOffset"] = path.DashPattern, path.Cap, path.Join, 0.0
			if path.DashOffset != nil {
				item["dashOffset"] = *path.DashOffset
			}
			if item["scoped"] == true {
				item["dashPattern"] = e.editorDashPattern(path.DashPattern, scale)
				if path.DashOffset != nil {
					item["dashOffset"] = *path.DashOffset * scale
				}
			}
			if paint {
				item["fill"], item["stroke"] = path.Fill != nil && *path.Fill, path.Stroke == nil || *path.Stroke
				item["fillColor"], item["strokeColor"] = e.editorColorHex(path.FillColor), e.editorColorHex((*ofdgo.FillColor)(path.StrokeColor))
				item["lineWidth"] = path.LineWidth * scale
			}
		}
	}
	item["alpha"] = 255
	if alpha != nil {
		item["alpha"] = *alpha
	}
	for key, paint := range map[string]*ofdgo.FillColor{"fill": fill, "stroke": stroke} {
		if paint == nil {
			continue
		}
		if p := paint.Pattern; p != nil {
			item[key+"Pattern"] = map[string]any{"width": p.Width, "height": p.Height, "xStep": p.XStep, "yStep": p.YStep, "ctm": p.CTM}
		}
		var segments []ofdgo.ShdSegment
		if paint.AxialShd != nil {
			segments = paint.AxialShd.Segment
		} else if paint.RadialShd != nil {
			segments = paint.RadialShd.Segment
		}
		if len(segments) == 0 {
			continue
		}
		stops, err := e.currentEditor.GradientStops(segments, nil)
		if err != nil {
			continue
		}
		values := make([]any, len(stops))
		for i, stop := range stops {
			c := segments[i].Color
			values[i] = map[string]any{"position": stop.Offset * 100, "color": e.editorColorHex(&ofdgo.FillColor{Value: c.Value, Index: c.Index, ColorSpace: c.ColorSpace}), "transparency": (1 - float64(stop.Color.A)/255) * 100}
		}
		if data, err := MarshalJSON(paint); err == nil {
			item[key+"Gradient"] = map[string]any{"paint": string(data), "stops": values}
		}
	}
}

// compositePath 解析画布复合对象路径
// 入参: value 顶层标识与逐层序号
// 返回: ofdgo.ObjectPath 库层路径, error 错误信息
func (e *businessEngine) compositePath(value string) (ofdgo.ObjectPath, error) {
	if strings.HasPrefix(value, "signature:") {
		return parseSignatureStampPath(value)
	}
	parts := strings.Split(value, "/")
	path := ofdgo.ObjectPath{ID: parts[0]}
	if id, ok := strings.CutPrefix(path.ID, "annotation:"); ok {
		path.ID, path.Annotation = "", id
	} else if raw, ok := strings.CutPrefix(path.ID, "template:"); ok {
		id, err := url.QueryUnescape(raw)
		if err != nil || id == "" {
			return ofdgo.ObjectPath{}, fmt.Errorf("invalid template path")
		}
		path.ID, path.Template = "", id
	}
	for _, part := range parts[1:] {
		index, err := strconv.Atoi(part)
		if err != nil || index < 0 {
			return path, fmt.Errorf("invalid composite path")
		}
		path.Children = append(path.Children, index)
	}
	return path, nil
}

// compositeObjects 获取内部编辑范围，不重新渲染页面或传输图片
// 入参: args 页面索引与复合路径
// 返回: any 画布对象列表, error 错误信息
func (e *businessEngine) compositeObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	key := args[1].String()
	path, err := e.compositePath(key)
	if err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	offsetX, offsetY := -pageBox.X, -pageBox.Y
	hasOffset := offsetX != 0 || offsetY != 0
	shift := ofdgo.TranslationMatrix(offsetX, offsetY)
	ctx := e.operationContext()
	members, err := e.currentEditor.CompositeObjectsContext(ctx, pageIndex, path)
	if err != nil {
		return nil, err
	}
	templateAttr := ""
	if len(path.Children) == 0 && path.Template != "" {
		templateAttr = path.Template
	}
	revision := e.currentEditor.Revision()
	fontLookup := e.templateFontLookup(ctx, revision, path.Template, ofdgo.Page{})
	objects := make([]any, 0, len(members))
	for i, member := range members {
		item, err := e.buildCompositeMemberItem(pageIndex, revision, key, i, member, offsetX, offsetY, hasOffset, shift, templateAttr, path.Template, fontLookup)
		if err != nil {
			return nil, err
		}
		if item != nil {
			objects = append(objects, item)
		}
	}
	return objects, nil
}

// buildCompositeMemberItem 将复合或模板页图元快照转换为完整编辑画布对象描述
// 入参: pageIndex 页面索引, revision 编辑器修订版本, key 父容器标识, i 成员序号, member 图元快照, offsetX 视口横偏移, offsetY 视口纵偏移, hasOffset 是否存在视口偏移, shift 视口平移矩阵, templateAttr 非空表示模板页顶层图元, fontTemplateID 字体作用域所属模板标识, fontLookup 可选模板字体查询器
// 返回: map[string]any 画布对象，不可见或零尺寸返回nil, error 排版框架读取错误
func (e *businessEngine) buildCompositeMemberItem(pageIndex int, revision uint64, key string, i int, member ofdgo.CompositeMember, offsetX, offsetY float64, hasOffset bool, shift ofdgo.Matrix, templateAttr, fontTemplateID string, fontLookup func(string) string) (map[string]any, error) {
	item, err := e.buildCompositeMemberBase(pageIndex, revision, key, i, member, offsetX, offsetY, hasOffset, shift, templateAttr, fontTemplateID, fontLookup)
	if err != nil || item == nil {
		return item, err
	}
	e.editorAppearance(item, member.Object, member.Capabilities.Paint, member.StrokeScale)
	if member.Object.Type == "ImageObject" && member.Object.ImageObject != nil {
		imgPath, pathErr := e.compositePath(key)
		if pathErr != nil && fontTemplateID != "" {
			imgPath = ofdgo.ObjectPath{Template: fontTemplateID}
		}
		if sz, imgErr := e.currentEditor.ImageSizeAt(pageIndex, imgPath, member.Object.ImageObject.ResourceID); imgErr == nil && sz.X > 0 && sz.Y > 0 {
			item["imageWidth"] = sz.X
			item["imageHeight"] = sz.Y
		}
	}
	if member.Object.Type == "CompositeObject" && member.Object.CompositeObject != nil {
		if table, frame, matrix, layout, err := e.currentEditor.CompositeTableSnapshot(pageIndex, member); err == nil {
			if hasOffset {
				matrix = shift.Multiply(matrix)
			}
			e.editorTableScoped(item, member.Object, table, pageIndex, revision, frame, matrix, layout, fontTemplateID, fontLookup)
		} else if value, frame, matrix, err := e.currentEditor.CompositeRichText(pageIndex, member); err == nil {
			if hasOffset {
				matrix = shift.Multiply(matrix)
			}
			e.editorRichTextScoped(item, member.Object, value, pageIndex, revision, frame, matrix, fontTemplateID, fontLookup)
		}
	}
	return item, nil
}

// buildCompositeMemberBase 在编辑器锁外构造复合或模板页图元的几何、轮廓与文字基础属性
// 入参: pageIndex 页面索引, revision 编辑器修订版本, key 父容器标识, i 成员序号, member 图元快照, offsetX 视口横偏移, offsetY 视口纵偏移, hasOffset 是否存在视口偏移, shift 视口平移矩阵, templateAttr 非空表示模板页顶层图元, fontTemplateID 字体作用域所属模板标识, fontLookup 可选模板字体查询器
// 返回: map[string]any 基础画布对象，不可见或零尺寸返回nil, error 排版框架读取错误
func (e *businessEngine) buildCompositeMemberBase(pageIndex int, revision uint64, key string, i int, member ofdgo.CompositeMember, offsetX, offsetY float64, hasOffset bool, shift ofdgo.Matrix, templateAttr, fontTemplateID string, fontLookup func(string) string) (map[string]any, error) {
	box := member.Bounds
	if box.W <= 0 || box.H <= 0 {
		return nil, nil
	}
	box.X += offsetX
	box.Y += offsetY
	item := map[string]any{"id": fmt.Sprintf("%s/%d", key, i), "type": member.Object.Type, "x": box.X, "y": box.Y, "width": box.W, "height": box.H, "order": i, "position": member.Position.Index, "count": member.Position.Count, "container": key + ":" + member.Position.Container, "scoped": true, "angle": matrixAngle(member.Matrix),
		"capabilities": e.editorCapabilities(member.Capabilities, member.Object.Type)}
	if templateAttr != "" {
		item["template"] = templateAttr
	} else {
		item["parent"] = key
	}
	var memberContours []ofdgo.ObjectContour
	if member.Object.Type == "PathObject" || member.Object.Type == "ImageObject" || member.Object.Type == "CompositeObject" {
		memberContours = translateContours(member.Contours, offsetX, offsetY)
		paths := make([]any, len(memberContours))
		for j, contour := range memberContours {
			paths[j] = map[string]any{"path": contour.Path, "evenOdd": contour.EvenOdd}
		}
		item["contours"] = paths
	}
	if member.Object.Type == "ImageObject" && member.Object.ImageObject != nil {
		item["imageResource"] = member.Object.ImageObject.ResourceID
	}
	if kind, geometry := member.Shape(); kind != "" {
		if kind.IsFramed() && member.Object.PathObject != nil {
			if frameKind, shapeBox, matrix := member.ShapeFrame(); frameKind != "" && !shapeMatrixUpright(matrix) {
				if hasOffset {
					matrix = shift.Multiply(matrix)
				}
				item["oriented"] = map[string]any{"kind": string(frameKind), "box": e.editorBox(shapeBox), "matrix": e.editorMatrix(matrix)}
				kind = ""
			}
		}
		if kind != "" {
			geometry.X += offsetX
			geometry.Y += offsetY
			item["shape"], item["geometry"] = string(kind), e.editorBox(geometry)
		}
	} else if kind, shapeBox, matrix := member.ShapeFrame(); kind != "" {
		if hasOffset {
			matrix = shift.Multiply(matrix)
		}
		item["oriented"] = map[string]any{"kind": string(kind), "box": e.editorBox(shapeBox), "matrix": e.editorMatrix(matrix)}
	}
	if member.Object.Type == "PathObject" && member.Object.PathObject != nil && item["shape"] == nil && item["oriented"] == nil {
		matrix := member.Matrix
		if hasOffset {
			matrix = shift.Multiply(matrix)
		}
		if localBox, ok := pathContourFrame(matrix, memberContours); ok {
			item["frame"] = map[string]any{"box": e.editorBox(localBox), "matrix": e.editorMatrix(matrix)}
		}
	}
	if member.Object.Type == "TextObject" && member.Object.TextObject != nil {
		object := member.Object.TextObject
		value, layout := object.TextLayout()
		item["text"] = value
		item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
		item["letterSpacing"] = layout.LetterSpacing
		item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
		fontName := e.resolveFontName(pageIndex, revision, fontTemplateID, object.Font, fontLookup)
		item["font"], item["fontName"], item["size"] = object.Font, fontName, object.Size
		item["bounds"] = e.editorBox(box)
		if member.Capabilities.Reflow {
			textMatrix := member.Matrix
			if hasOffset {
				textMatrix = shift.Multiply(textMatrix)
			}
			inverse, _ := textMatrix.Invert()
			local := inverse.TransformBox(box)
			width := math.Max(object.Size, local.X+local.W)
			if member.Capabilities.LayoutKnown {
				frame, err := object.TextFrame()
				if err != nil {
					return nil, err
				}
				item["paragraphWidth"] = frame.W
				width = frame.W
			}
			frame := ofdgo.Box{W: width, H: math.Max(object.Size, local.Y+local.H)}
			item["textFrame"] = map[string]any{"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(textMatrix)}
			if member.Capabilities.LayoutKnown {
				bounds := textMatrix.TransformBox(frame)
				item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
			}
		}
	}
	if member.Object.Type == "ImageObject" {
		full := box
		if member.ImageBounds.W > 0 && member.ImageBounds.H > 0 {
			full = member.ImageBounds
			full.X += offsetX
			full.Y += offsetY
		}
		if member.Capabilities.CropImage || (member.ImageBounds.W > 0 && member.ImageBounds.H > 0) {
			item["imageBounds"] = e.editorBox(full)
			item["cropped"] = member.Cropped
		}
	}
	return item, nil
}

// changeCompositeObjects 提交内部选区操作，结构变化后返回新的选区路径
// 入参: args 页面索引、父路径、成员路径列表、操作及参数
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeCompositeObjects(args []platformValue) (any, error) {
	var selected []int
	result, err := e.changeObjects(func() error {
		key := args[1].String()
		path, err := e.compositePath(key)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(key, e.stringsFromJS(args[2]))
		if err != nil {
			return err
		}
		page := args[0].Int()
		operation := args[3].String()
		switch operation {
		case "group":
			if args[4].Bool() {
				if len(indexes) != 1 {
					return fmt.Errorf("ungrouping requires one member")
				}
				selected, err = e.currentEditor.UngroupCompositeObject(page, path, indexes[0])
			} else {
				var index int
				index, err = e.currentEditor.GroupCompositeObjects(page, path, indexes)
				selected = []int{index}
			}
			return err
		case "pasteStyle":
			targets := make([]ofdgo.ObjectPath, len(indexes))
			for i, idx := range indexes {
				targets[i] = ofdgo.ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: append(slices.Clone(path.Children), idx)}
			}
			_, err := e.applyCopiedStyle(page, targets, nil)
			return err
		case "reshape", "line":
			if len(indexes) != 1 {
				return fmt.Errorf("shape editing requires one member")
			}
			box := ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()}
			if operation == "reshape" && len(args) > 8 && args[8].Bool() {
				return e.currentEditor.ReshapeCompositeFrame(page, path, indexes[0], box)
			}
			box, err = e.pageBoxFromViewport(page, box)
			if err != nil {
				return err
			}
			if operation == "line" {
				return e.currentEditor.ReshapeCompositeLine(page, path, indexes[0], ofdgo.ShapeKind(args[8].String()), box)
			}
			return e.currentEditor.ReshapeCompositeObject(page, path, indexes[0], box)
		case "erase":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.EraseCompositeObjects(page, path, indexes, box)
		case "erasePath":
			points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[4]))
			if err != nil {
				return err
			}
			return e.currentEditor.EraseCompositeObjectsPath(page, path, indexes, points)
		case "delete":
			return e.currentEditor.DeleteCompositeObjects(page, path, indexes)
		case "copy":
			selected, err = e.currentEditor.CopyCompositeObjects(page, path, indexes, args[4].Float(), args[5].Float())
			return err
		case "order":
			selected, err = e.currentEditor.OrderCompositeObjects(page, path, indexes, args[4].String())
			return err
		case "text", "textStyle":
			return e.changeCompositeText(page, path, indexes, operation, args[4:])
		case "layout":
			if len(indexes) != 1 {
				return fmt.Errorf("text layout requires one member")
			}
			path.Children = append(slices.Clone(path.Children), indexes[0])
			return e.layoutEditorText(page, path, args[4:])
		case "fit", "resetCrop":
			if len(indexes) != 1 {
				return fmt.Errorf("image operation requires one member")
			}
			if operation == "fit" {
				return e.currentEditor.FitCompositeImage(page, path, indexes[0], args[4].String())
			}
			return e.currentEditor.ResetCompositeImageCrop(page, path, indexes[0])
		case "crop":
			if len(indexes) != 1 {
				return fmt.Errorf("image crop requires one member")
			}
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.CropCompositeImage(page, path, indexes[0], box)
		case "image":
			if len(indexes) != 1 {
				return fmt.Errorf("image replacement requires one member")
			}
			data, err := e.bytesFromJS(args[4])
			if err != nil {
				return err
			}
			fit := ""
			if len(args) > 5 && !isNilValue(args[5]) {
				fit = args[5].String()
			}
			return e.currentEditor.ReplaceCompositeImage(page, path, indexes[0], data, fit)
		case "transform":
			dx, dy, err := e.pageTransformFromViewport(page, args[4].Float(), args[5].Float(), args[6].Float())
			if err != nil {
				return err
			}
			return e.currentEditor.TransformCompositeObjects(page, path, indexes, dx, dy, args[6].Float())
		case "matrix":
			matrix, err := e.pageMatrixFromViewport(page, args[4:])
			if err != nil {
				return err
			}
			return e.currentEditor.TransformCompositeObjectsMatrix(page, path, indexes, matrix)
		case "rotate":
			return e.currentEditor.RotateCompositeObjectsAngle(page, path, indexes, args[4].Float())
		case "flip":
			return e.currentEditor.FlipCompositeObjects(page, path, indexes, args[4].String())
		case "resize":
			box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[4].Float(), Y: args[5].Float(), W: args[6].Float(), H: args[7].Float()})
			if err != nil {
				return err
			}
			return e.currentEditor.ResizeCompositeObjects(page, path, indexes, box)
		case "align":
			return e.currentEditor.AlignCompositeObjects(page, path, indexes, args[4].String())
		case "distribute":
			return e.currentEditor.DistributeCompositeObjects(page, path, indexes, args[4].String())
		case "style":
			appearance, err := e.parseObjectAppearance(args[4])
			if err != nil {
				return err
			}
			if err := e.prepareObjectAppearance(&appearance); err != nil {
				return err
			}
			return e.currentEditor.ApplyCompositeAppearance(page, path, indexes, appearance)
		case "paint", "textColor":
			return e.applyCompositePaint(page, path, indexes, operation, args[4:])
		default:
			return fmt.Errorf("unsupported composite operation")
		}
	})
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return result, nil
	}
	doc := editorSelectionInfo{editorInfo: result.(editorInfo)}
	for _, index := range selected {
		doc.SelectedIDs = append(doc.SelectedIDs, fmt.Sprintf("%s/%d", args[1].String(), index))
	}
	return doc, nil
}

// editorPaintStyle 解析绘制颜色与描边增量，供顶层和内部选区共用
// 入参: operation 操作, args 绘制参数
// 返回: ofdgo.ObjectStyle 样式增量, error 颜色错误
func (e *businessEngine) editorPaintStyle(operation string, args []platformValue) (ofdgo.ObjectStyle, error) {
	style := ofdgo.ObjectStyle{}
	if operation == "textColor" {
		style.FillColor = &ofdgo.FillColor{}
		if err := e.setEditorColor(style.FillColor, args[0].String()); err != nil {
			return style, err
		}
	} else {
		if !isNilValue(args[0]) {
			value := args[0].Bool()
			style.Fill = &value
		}
		if !isNilValue(args[2]) {
			value := args[2].Bool()
			style.Stroke = &value
		}
		var colors [2]*ofdgo.FillColor
		for i := range colors {
			if !isNilValue(args[1+i*2]) {
				colors[i] = &ofdgo.FillColor{}
				if err := e.setEditorColor(colors[i], args[1+i*2].String()); err != nil {
					return style, err
				}
			}
		}
		style.FillColor, style.StrokeColor = colors[0], (*ofdgo.StrokeColor)(colors[1])
		if !isNilValue(args[4]) {
			value := args[4].Float()
			style.LineWidth = &value
		}
	}
	return style, nil
}

// applyObjectExtraStyle 将透明度与按局部边界生成的渐变填充/描边应用到ObjectStyle
// 入参: editor 编辑器, style 目标样式指针, extra 扩展样式, localBox 对象局部范围
// 返回: error 渐变构造错误
func (e *businessEngine) applyObjectExtraStyle(editor *ofdgo.Editor, style *ofdgo.ObjectStyle, extra pathExtraStyle, localBox ofdgo.Box) error {
	if extra.Alpha != nil {
		a := *extra.Alpha
		style.Alpha = &a
	} else if extra.Opacity != nil {
		a := int(math.Round(*extra.Opacity * 255))
		style.Alpha = &a
	}
	if extra.FillGradient != nil {
		fc, err := editor.GradientFillColor(localBox, *extra.FillGradient)
		if err != nil {
			return err
		}
		style.FillColor = fc
		if style.Fill == nil {
			t := true
			style.Fill = &t
		}
	}
	if extra.StrokeGradient != nil {
		fc, err := editor.GradientFillColor(localBox, *extra.StrokeGradient)
		if err != nil {
			return err
		}
		sc := ofdgo.StrokeColor(*fc)
		style.StrokeColor = &sc
		if style.Stroke == nil {
			t := true
			style.Stroke = &t
		}
	}
	return nil
}

// applyCompositePaint 为复合或模板内部成员应用填充、描边及可选渐变和透明度扩展样式
// 入参: page 页面索引, path 父容器路径, indexes 成员序号, operation 操作名, args 绘制参数及可选扩展JSON
// 返回: error 样式或编辑错误
func (e *businessEngine) applyCompositePaint(page int, path ofdgo.ObjectPath, indexes []int, operation string, args []platformValue) error {
	style, err := e.editorPaintStyle(operation, args)
	if err != nil {
		return err
	}
	if operation == "paint" && len(args) > 5 {
		extra, _, hasExtra, extraErr := parsePathExtraStyle(args[5])
		if extraErr != nil {
			return extraErr
		}
		if hasExtra {
			if extra.FillGradient == nil && extra.StrokeGradient == nil {
				if err := e.applyObjectExtraStyle(e.currentEditor, &style, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
					return err
				}
				return e.currentEditor.StyleCompositeObjects(page, path, indexes, style)
			}
			members, memErr := e.currentEditor.CompositeObjectsAt(page, path, indexes)
			if memErr != nil {
				return memErr
			}
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				for i, idx := range indexes {
					localBox := objectLocalPaintBox(members[i].Object, members[i].Bounds)
					itemStyle := style
					if err := e.applyObjectExtraStyle(editor, &itemStyle, extra, localBox); err != nil {
						return err
					}
					if err := editor.StyleCompositeObjects(page, path, []int{idx}, itemStyle); err != nil {
						return err
					}
				}
				return nil
			})
		}
	}
	return e.currentEditor.StyleCompositeObjects(page, path, indexes, style)
}

// applySelectionPaint 为跨容器混选目标应用填充、描边及可选渐变和透明度扩展样式
// 入参: page 页面索引, ids 画布标识, paths 对象路径, operation 操作名, args 绘制参数及可选扩展JSON
// 返回: error 样式或编辑错误
func (e *businessEngine) applySelectionPaint(page int, ids []string, paths []ofdgo.ObjectPath, operation string, args []platformValue) error {
	style, err := e.editorPaintStyle(operation, args)
	if err != nil {
		return err
	}
	if operation == "paint" && len(args) > 5 {
		extra, _, hasExtra, extraErr := parsePathExtraStyle(args[5])
		if extraErr != nil {
			return extraErr
		}
		if hasExtra {
			if extra.FillGradient == nil && extra.StrokeGradient == nil {
				if err := e.applyObjectExtraStyle(e.currentEditor, &style, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
					return err
				}
				return e.currentEditor.StyleTargets(page, paths, style)
			}
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				for i, targetPath := range paths {
					localBox := ofdgo.Box{W: 100, H: 100}
					if i < len(ids) {
						if obj, objErr := e.editorObjectAt(page, ids[i]); objErr == nil {
							localBox = objectLocalPaintBox(obj, ofdgo.Box{})
						}
					}
					itemStyle := style
					if err := e.applyObjectExtraStyle(editor, &itemStyle, extra, localBox); err != nil {
						return err
					}
					if err := editor.StyleTargets(page, []ofdgo.ObjectPath{targetPath}, itemStyle); err != nil {
						return err
					}
				}
				return nil
			})
		}
	}
	return e.currentEditor.StyleTargets(page, paths, style)
}

// compositeIndexes 将画布成员路径转换为同一范围的序号
// 入参: key 父路径, ids 成员路径
// 返回: []int 成员序号, error 错误信息
func (e *businessEngine) compositeIndexes(key string, ids []string) ([]int, error) {
	indexes := make([]int, 0, len(ids))
	for _, id := range ids {
		part, found := strings.CutPrefix(id, key+"/")
		if !found {
			return nil, fmt.Errorf("selection is outside composite")
		}
		i, err := strconv.Atoi(part)
		if err != nil || i < 0 {
			return nil, fmt.Errorf("invalid composite member")
		}
		indexes = append(indexes, i)
	}
	return indexes, nil
}

// changeCompositeText 修改内部文字，嵌入字体前校验选区用字
// 入参: page 页面索引, path 父路径, indexes 成员序号, operation 操作, args 内容及样式
// 返回: error 错误信息
func (e *businessEngine) changeCompositeText(page int, path ofdgo.ObjectPath, indexes []int, operation string, args []platformValue) error {
	var value *string
	if operation == "text" {
		if len(indexes) != 1 {
			return fmt.Errorf("text editing requires one member")
		}
		if !isNilValue(args[0]) {
			text := args[0].String()
			value = &text
		}
		args = args[1:]
	}
	style := ofdgo.TextStyle{Size: args[1].Float()}
	if len(args) > 3 {
		style.Reflow = args[3].Bool()
	}
	if !isNilValue(args[0]) {
		data, err := e.bytesFromJS(args[0])
		if err != nil {
			return err
		}
		members, err := e.currentEditor.CompositeObjectsAt(page, path, indexes)
		if err != nil {
			return err
		}
		var text strings.Builder
		for _, member := range members {
			if !member.Capabilities.ReplaceFont {
				return fmt.Errorf("composite font replacement is not supported")
			}
			if value != nil {
				text.WriteString(*value)
			} else if member.Object.Type == "TextObject" {
				if member.Object.TextObject == nil {
					return fmt.Errorf("composite member is not text")
				}
				text.WriteString(member.Object.TextObject.Text())
			} else {
				rich, _, _, richErr := e.currentEditor.CompositeRichText(page, member)
				if richErr != nil {
					return richErr
				}
				text.WriteString(rich.Text())
			}
		}
		if err := e.checkFontGlyphs(data, text.String()); err != nil {
			return err
		}
		style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
	}
	if !isNilValue(args[2]) {
		var fill ofdgo.FillColor
		if err := e.setEditorColor(&fill, args[2].String()); err != nil {
			return err
		}
		style.Color = fill.Value
	}
	if value != nil {
		return e.currentEditor.UpdateCompositeText(page, path, indexes[0], *value, style)
	}
	return e.currentEditor.StyleCompositeText(page, path, indexes, style)
}

// editorFont 读取对象编辑使用的字体，匹配的外部字体不嵌入文档
// 入参: args 字体资源标识、可选的原字形映射标记、可选页面索引与对象路径
// 返回: any 字体数据, error 错误信息
func (e *businessEngine) editorFont(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	fontID := args[0].String()
	var data []byte
	var err error
	if len(args) > 2 && args[2].Type() == platformTypeNumber {
		pageIndex := args[2].Int()
		var targetPath ofdgo.ObjectPath
		if len(args) > 3 {
			if objectKey := optionalString(args[3]); objectKey != "" {
				targetPath, err = e.compositePath(objectKey)
				if err != nil {
					return nil, err
				}
			}
		}
		e.withEditor(func() {
			data, err = e.currentEditor.FontDataAt(pageIndex, targetPath, fontID)
		})
	} else {
		e.withEditor(func() {
			data, err = e.currentEditor.FontData(fontID)
		})
	}
	if err != nil {
		return nil, err
	}
	mapped := len(args) > 1 && args[1].Bool()
	_, data, _, _, err = basefont.FixDataAggressive(data, mapped, false)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(data)}), nil
}

// editorObjectAt 读取页面对象或复合对象成员的有效样式快照
// 入参: page 页面索引, key 界面对象路径
// 返回: ofdgo.GraphicObject 对象快照, error 错误信息
func (e *businessEngine) editorObjectAt(page int, key string) (ofdgo.GraphicObject, error) {
	if err := e.requireActiveEditor(); err != nil {
		return ofdgo.GraphicObject{}, err
	}
	if separator := strings.LastIndex(key, "/"); separator >= 0 {
		path, err := e.compositePath(key[:separator])
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		member, err := strconv.Atoi(key[separator+1:])
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		var members []ofdgo.CompositeMember
		e.withEditor(func() {
			members, err = e.currentEditor.CompositeObjectsAt(page, path, []int{member})
		})
		if err != nil {
			return ofdgo.GraphicObject{}, err
		}
		return members[0].Object, nil
	}
	var obj ofdgo.GraphicObject
	var err error
	e.withEditor(func() {
		obj, err = e.currentEditor.Object(page, key)
	})
	return obj, err
}

// previewText 生成保留原定位的输入预览，不修改文档或历史
// 入参: args 页码、对象路径、新文字、可选字体数据、字号及重排标记
// 返回: any 定位段及字体样式, error 错误信息
func (e *businessEngine) previewText(args []platformValue) (any, error) {
	pageIndex := args[0].Int()
	key := args[1].String()
	object, err := e.editorObjectAt(pageIndex, key)
	if err != nil {
		return nil, err
	}
	if object.Type != "TextObject" || object.TextObject == nil {
		return nil, fmt.Errorf("object is not text")
	}
	targetPath, err := e.compositePath(key)
	if err != nil {
		return nil, err
	}
	text := object.TextObject
	before := *text
	before.TextCode = slices.Clone(text.TextCode)
	before.CGTransform = slices.Clone(text.CGTransform)
	editor := e.currentEditor
	customEditor := false
	fontID := ""
	if len(args) > 3 && !isNilValue(args[3]) {
		data, err := e.bytesFromJS(args[3])
		if err != nil {
			return nil, err
		}
		editor = ofdgo.NewEditor()
		defer func() { _ = editor.Close() }()
		editor.SetRuntime(e.runtime)
		fontID, err = editor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return nil, err
		}
		text.Font = ""
		customEditor = true
	}
	hasSize, size := false, text.Size
	if len(args) > 4 && !isNilValue(args[4]) && args[4].Type() == platformTypeNumber {
		if v := args[4].Float(); !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			size, hasSize = v, true
		}
	}
	reflow := len(args) > 5 && optionalBool(args[5])
	if (hasSize && size != text.Size) || reflow {
		if fontID != "" {
			text.Font = fontID
		}
		text.Size = size
		_, layout := text.TextLayout()
		if err = e.layoutTextPreservingOrigin(editor, pageIndex, targetPath, customEditor, strings.Contains(key, "/"), text, args[2].String(), layout, before); err != nil {
			return nil, err
		}
	} else {
		if customEditor {
			err = editor.RewriteTextWithFont(text, args[2].String(), fontID)
		} else {
			err = editor.RewriteTextWithFontAt(pageIndex, targetPath, text, args[2].String(), fontID)
		}
		if err != nil {
			return nil, err
		}
	}
	glyphs := make(map[int]string)
	glyphCounts := make(map[int]int)
	if fontID == "" {
		for _, transform := range text.CGTransform {
			if transform.CodeCount != transform.GlyphCount && transform.GlyphCount != 1 {
				continue
			}
			for i, value := range strings.Fields(transform.Glyphs) {
				glyph, err := strconv.ParseUint(value, 10, 16)
				if err != nil {
					return nil, err
				}
				glyphs[transform.CodePosition+i] = string(rune(0xF0000 + glyph))
			}
			if transform.GlyphCount == 1 && transform.CodeCount > 1 {
				glyphCounts[transform.CodePosition] = transform.CodeCount
			}
		}
	}
	var runs []any
	var x, y float64
	value, offset, glyphOffset := []rune(text.Text()), 0, 0
	for _, code := range text.TextCode {
		if code.X != "" {
			x, _ = strconv.ParseFloat(code.X, 64)
		}
		if code.Y != "" {
			y, _ = strconv.ParseFloat(code.Y, 64)
		}
		line := offset < len(value) && value[offset] == '\n'
		if line {
			offset++
		}
		content := (ofdgo.TextObject{TextCode: []ofdgo.TextCode{code}}).Text()
		code.X, code.Y = fmt.Sprint(x), fmt.Sprint(y)
		positioner := ofdgo.NewTextPositioner(code, text.ReadDirection)
		positions := make([][2]float64, len([]rune(content)))
		var point ofdgo.Point
		remaining := 0
		for i := range positions {
			if remaining == 0 {
				point = positioner.Next()
				remaining = max(1, glyphCounts[glyphOffset+i])
			}
			positions[i] = [2]float64{point.X, point.Y}
			remaining--
		}
		glyphOffset += len(positions)
		runs = append(runs, map[string]any{"text": content, "x": x, "y": y, "positions": positions, "line": line})
		offset += len(positions)
	}
	scale := text.HScale
	if scale == 0 {
		scale = 1
	}
	return map[string]any{"runs": runs, "glyphs": glyphs, "glyphCounts": glyphCounts, "scale": scale, "rotation": text.CharDirection, "weight": text.Weight, "italic": text.Italic}, nil
}

// readTextSelection 将画布路径转换为同一容器的库层文字选区
// 入参: ids 图元路径列表
// 返回: ofdgo.TextSelection 文字选区, error 路径错误
func (e *businessEngine) readTextSelection(ids []string) (ofdgo.TextSelection, error) {
	selection := ofdgo.TextSelection{IDs: ids}
	if err := e.requireActiveEditor(); err != nil {
		return selection, err
	}
	if len(ids) == 0 {
		return selection, fmt.Errorf("text selection is empty")
	}
	if index := strings.LastIndex(ids[0], "/"); index >= 0 {
		key := ids[0][:index]
		path, err := e.compositePath(key)
		if err != nil {
			return selection, err
		}
		indexes, err := e.compositeIndexes(key, ids)
		return ofdgo.TextSelection{Root: &path, Indexes: indexes}, err
	}
	for _, id := range ids {
		if strings.Contains(id, "/") {
			return selection, fmt.Errorf("text selection crosses containers")
		}
	}
	return selection, nil
}

// detectParagraph 探测指定文字对象所属的逻辑段落并返回流式富文本模型与所需字体
// 仅当聚合出多个对象且可安全重排时返回整段信息，独立单行返回single=true
// 入参: args 页码和种子对象标识
// 返回: any 段落聚合结果, error 探测错误
func (e *businessEngine) detectParagraph(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	seedKey := args[1].String()
	path, err := e.compositePath(seedKey)
	if err != nil {
		return nil, err
	}
	paragraph, err := e.currentEditor.DetectTextParagraph(pageIndex, path)
	if err != nil {
		return successResult(map[string]any{"single": true}), nil
	}
	var ids []string
	if paragraph.Selection.Root != nil {
		prefix := seedKey[:strings.LastIndex(seedKey, "/")]
		for _, idx := range paragraph.Selection.Indexes {
			ids = append(ids, fmt.Sprintf("%s/%d", prefix, idx))
		}
	} else {
		ids = append(ids, paragraph.Selection.IDs...)
	}
	if len(ids) <= 1 || !paragraph.Reflow {
		return successResult(map[string]any{"single": true}), nil
	}
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	bounds := paragraph.Bounds
	bounds.X -= pageBox.X
	bounds.Y -= pageBox.Y
	frame := map[string]any{
		"width":  bounds.W,
		"height": bounds.H,
		"matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y)),
	}
	fonts := make(map[string][]byte)
	for _, run := range paragraph.RichText.Runs {
		if run.Text == "" || fonts[run.Format.Font] != nil {
			continue
		}
		raw, fontErr := e.currentEditor.FontDataAt(pageIndex, path, run.Format.Font)
		if fontErr != nil {
			return nil, fontErr
		}
		fonts[run.Format.Font] = raw
	}
	data, err := MarshalJSON(map[string]any{
		"single":    false,
		"ids":       ids,
		"lineCount": paragraph.LineCount,
		"model":     e.browserRichText(paragraph.RichText),
		"frame":     frame,
		"bounds":    e.editorBox(bounds),
	})
	if err != nil {
		return nil, err
	}
	result := platformParseJSON(data)
	fontList := make([]any, 0, len(fonts))
	for key, raw := range fonts {
		_, fixed, _, _, fixErr := basefont.FixDataAggressive(raw, false, false)
		if fixErr != nil {
			return nil, fixErr
		}
		fontList = append(fontList, map[string]any{"key": key, "data": bytesToJS(fixed)})
	}
	result["fonts"] = fontList
	return successResult(result), nil
}

// detectParagraphs 批量探测当前页面全部顶层可编辑逻辑段落并返回视口坐标信息，支持编辑态与只读态查询
// 入参: args 零基页面索引
// 返回: any 逻辑段落数组, error 探测错误
func (e *businessEngine) detectParagraphs(args []platformValue) (any, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("missing page index")
	}
	pageIndex := args[0].Int()
	ctx := e.operationContext()
	var items []map[string]any
	err := e.withReadOnlyEditor(ctx, func(editor *ofdgo.Editor) error {
		paragraphs, err := editor.DetectTextParagraphsContext(ctx, pageIndex)
		if err != nil {
			return err
		}
		pageBox, err := e.editorPageBoxFor(editor, pageIndex)
		if err != nil {
			return err
		}
		items = make([]map[string]any, 0, len(paragraphs))
		for _, paragraph := range paragraphs {
			bounds := paragraph.Bounds
			bounds.X -= pageBox.X
			bounds.Y -= pageBox.Y
			ids := slices.Clone(paragraph.IDs)
			if len(ids) == 0 {
				ids = slices.Clone(paragraph.Selection.IDs)
			}
			items = append(items, map[string]any{
				"ids":             ids,
				"lineCount":       paragraph.LineCount,
				"lineHeight":      paragraph.LineHeight,
				"firstLineIndent": paragraph.FirstLineIndent,
				"align":           paragraph.Align,
				"reflow":          paragraph.Reflow,
				"model":           e.browserRichText(paragraph.RichText),
				"frame": map[string]any{
					"width":  bounds.W,
					"height": bounds.H,
					"matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y)),
				},
				"bounds": e.editorBox(bounds),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// commitParagraph 原子提交智能聚合段落的流式富文本修改并按需防重叠顺延同栏下方内容
// 入参: args 页码、成员路径列表、富文本JSON、视口段落框、可选字体集合和顺延开关
// 返回: any 文档及新选区信息, error 提交错误
func (e *businessEngine) commitParagraph(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	ids := e.stringsFromJS(args[1])
	selection, err := e.readTextSelection(ids)
	if err != nil {
		return nil, err
	}
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return nil, err
	}
	frame := args[3]
	origin := ofdgo.Point{X: frame.Get("x").Float() + pageBox.X, Y: frame.Get("y").Float() + pageBox.Y}
	width := frame.Get("width").Float()
	shiftFollowing := len(args) > 5 && optionalBool(args[5])
	var selected []string
	result, err := e.changeObjects(func() error {
		if len(args) > 4 {
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
		}
		analysis, err := e.currentEditor.AnalyzeTextSelection(page, selection)
		if err != nil {
			return err
		}
		edit := ofdgo.TextSelectionEdit{Reflow: &value, Width: width, Origin: &origin, ShiftFollowing: shiftFollowing}
		if err := e.currentEditor.UpdateTextSelection(page, analysis.Selection, edit); err != nil {
			return err
		}
		first := analysis.Parts[0]
		if analysis.Selection.Root == nil {
			selected = []string{first.ID}
		} else {
			keptIndex := first.Index
			for _, part := range analysis.Parts[1:] {
				if part.Index < first.Index {
					keptIndex--
				}
			}
			key := ids[0][:strings.LastIndex(ids[0], "/")]
			selected = []string{fmt.Sprintf("%s/%d", key, keptIndex)}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: selected}, nil
}

// textSelection 分析联合文字并加载预览所需字体，不改变文档资源
// 入参: args 页码和图元路径列表
// 返回: any 文字选区、定位预览和字体, error 分析错误
func (e *businessEngine) textSelection(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	selection, err := e.readTextSelection(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	pageIndex := args[0].Int()
	pageBox, err := e.editorPageBox(pageIndex)
	if err != nil {
		return nil, err
	}
	analysis, err := e.currentEditor.AnalyzeTextSelection(pageIndex, selection)
	if err != nil {
		return nil, err
	}
	source, err := e.textSelectionSource(analysis.Parts, analysis.Bounds, analysis.Text, true)
	if err != nil {
		return nil, err
	}
	first := analysis.Parts[0].TextObject
	originX, originY := analysis.Parts[0].Matrix.Transform(0, 0)
	unitX, unitY := analysis.Parts[0].Matrix.Transform(0, 1)
	scaleY := math.Hypot(unitX-originX, unitY-originY)
	if scaleY == 0 {
		scaleY = 1
	}
	bounds := analysis.Bounds
	bounds.X -= pageBox.X
	bounds.Y -= pageBox.Y
	item := e.editorBox(bounds)
	item["text"], item["font"], item["size"] = analysis.Text, first.Font, first.Size*scaleY
	item["color"] = e.richTextColorHex(analysis.Parts[0].Color)
	item["alpha"] = 255
	if first.Alpha != nil {
		item["alpha"] = *first.Alpha
	}
	item["capabilities"] = map[string]any{"textContent": true, "rewriteText": analysis.Replace, "replaceFont": true, "paint": true, "reflow": analysis.Reflow, "layoutKnown": false}
	item["textFrame"] = map[string]any{"width": bounds.W, "height": bounds.H, "matrix": e.editorMatrix(ofdgo.TranslationMatrix(bounds.X, bounds.Y))}
	templateID := ""
	var fontPath ofdgo.ObjectPath
	if selection.Root != nil {
		templateID = selection.Root.Template
		fontPath = *selection.Root
	}
	if fontName := e.resolveFontName(pageIndex, e.currentEditor.Revision(), templateID, first.Font, nil); fontName != "" {
		item["fontName"] = fontName
	}
	data, err := MarshalJSON(map[string]any{"item": item, "source": source})
	if err != nil {
		return nil, err
	}
	result := platformParseJSON(data)
	fonts := []any{}
	seen := make(map[string]bool)
	for _, part := range analysis.Parts {
		id := part.TextObject.Font
		if seen[id] {
			continue
		}
		seen[id] = true
		data, err := e.currentEditor.FontDataAt(pageIndex, fontPath, id)
		if err != nil {
			return nil, err
		}
		_, data, _, _, err = basefont.FixDataAggressive(data, true, false)
		if err != nil {
			return nil, err
		}
		font := map[string]any{}
		font["id"] = id
		font["bytes"] = bytesToJS(data)
		fonts = append(fonts, font)
	}
	result["fonts"] = fonts
	return successResult(result), nil
}

// textSelectionSource 将库层逐字定位转换为选区局部坐标及分段字体样式
// 入参: parts 预览文字图元, box 原始选区边界, value 完整原文, mapped 是否使用原字形映射
// 返回: map[string]any 定位预览, error 字形映射错误
func (e *businessEngine) textSelectionSource(parts []ofdgo.TextSelectionPart, box ofdgo.Box, value string, mapped bool) (map[string]any, error) {
	runs := make([]any, 0, len(parts))
	glyphs := make(map[int]string)
	offset := 0
	logical, cursor := []rune(value), 0
	for _, part := range parts {
		if part.Deleted {
			continue
		}
		text := part.TextObject
		originX, originY := part.Matrix.Transform(0, 0)
		x1, y1 := part.Matrix.Transform(1, 0)
		x2, y2 := part.Matrix.Transform(0, 1)
		sx, sy := math.Hypot(x1-originX, y1-originY), math.Hypot(x2-originX, y2-originY)
		if sy == 0 {
			sy = 1
		}
		if sx == 0 {
			sx = sy
		}
		scale := text.HScale
		if scale == 0 {
			scale = 1
		}
		for _, transform := range text.CGTransform {
			if !mapped {
				break
			}
			if transform.CodeCount != transform.GlyphCount {
				return nil, fmt.Errorf("text selection contains ambiguous glyph mapping")
			}
			for i, value := range strings.Fields(transform.Glyphs) {
				glyph, err := strconv.ParseUint(value, 10, 16)
				if err != nil {
					return nil, err
				}
				glyphs[offset+transform.CodePosition+i] = string(rune(0xF0000 + glyph))
			}
		}
		alpha := 255
		if text.Alpha != nil {
			alpha = int(*text.Alpha)
		}
		chars := []rune(strings.ReplaceAll(text.Text(), "\n", ""))
		if len(chars) != len(part.Points) {
			return nil, fmt.Errorf("text selection positions do not match characters")
		}
		for i, char := range chars {
			x, y := part.Matrix.Transform(part.Points[i].X, part.Points[i].Y)
			line := false
			for cursor < len(logical) && logical[cursor] == '\n' {
				if line || len(runs) == 0 {
					runs = append(runs, map[string]any{"text": "", "x": x - box.X, "y": y - box.Y - text.Size*sy,
						"positions": [][2]float64{}, "line": line, "font": text.Font, "size": text.Size * sy})
				}
				line = true
				cursor++
			}
			if cursor >= len(logical) || logical[cursor] != char {
				return nil, fmt.Errorf("text selection preview does not match content")
			}
			cursor++
			runs = append(runs, map[string]any{"text": string(char), "x": x - box.X, "y": y - box.Y,
				"positions": [][2]float64{{x - box.X, y - box.Y}}, "line": line, "font": text.Font,
				"size": text.Size * sy, "scale": scale * sx / sy, "rotation": 0,
				"weight": text.Weight, "italic": text.Italic, "alpha": alpha, "color": e.richTextColorHex(part.Color)})
		}
		offset += len(chars)
	}
	for cursor < len(logical) && logical[cursor] == '\n' && len(runs) > 0 {
		last := runs[len(runs)-1].(map[string]any)
		runs = append(runs, map[string]any{"text": "", "x": float64(0), "y": last["y"].(float64) + last["size"].(float64),
			"positions": [][2]float64{}, "line": true, "font": last["font"], "size": last["size"]})
		cursor++
	}
	if cursor != len(logical) {
		return nil, fmt.Errorf("text selection preview is incomplete")
	}
	return map[string]any{"runs": runs, "glyphs": glyphs}, nil
}

// readTextSelectionEdit 将完整草稿转为码点范围修改或显式富文本重排
// 入参: args 编辑参数, analysis 原始选区
// 返回: ofdgo.TextSelectionEdit 修改内容, error 参数错误
func (e *businessEngine) readTextSelectionEdit(args []platformValue, analysis ofdgo.TextSelectionAnalysis) (ofdgo.TextSelectionEdit, error) {
	old, next := []rune(analysis.Text), []rune(args[2].String())
	start, end, tail := 0, len(old), len(next)
	for start < end && start < tail && old[start] == next[start] {
		start++
	}
	for end > start && tail > start && old[end-1] == next[tail-1] {
		end--
		tail--
	}
	edit := ofdgo.TextSelectionEdit{Start: start, End: end, Text: string(next[start:tail])}
	if !isNilValue(args[3]) {
		var err error
		edit.FontData, err = e.bytesFromJS(args[3])
		if err != nil {
			return edit, err
		}
	}
	if !isNilValue(args[4]) {
		edit.Size = args[4].Float()
	}
	if !isNilValue(args[5]) {
		value := args[5].String()
		if len(value) != 7 || value[0] != '#' {
			return edit, fmt.Errorf("invalid RGB color %q", value)
		}
		rgb, err := hex.DecodeString(value[1:])
		if err != nil {
			return edit, err
		}
		edit.Color = fmt.Sprintf("%d %d %d", rgb[0], rgb[1], rgb[2])
	}
	if len(args) > 6 && optionalBool(args[6]) && len(next) > 0 {
		value := analysis.RichText
		var replacement []ofdgo.RichTextRun
		if tail > start {
			part, err := value.Slice(start, start)
			if tail-start == end-start {
				part, err = value.Slice(start, end)
			}
			if err != nil {
				return edit, err
			}
			if tail-start == end-start {
				offset := start
				for _, run := range part.Runs {
					count := len([]rune(run.Text))
					replacement = append(replacement, ofdgo.RichTextRun{Text: string(next[offset : offset+count]), Format: run.Format})
					offset += count
				}
			} else {
				replacement = []ofdgo.RichTextRun{{Text: edit.Text, Format: part.Runs[0].Format}}
			}
		}
		if err := value.Replace(start, end, replacement); err != nil {
			return edit, err
		}
		value.Layout.AutoBidi = true
		edit.Reflow = &value
	}
	return edit, nil
}

// previewTextSelection 预览联合修改，不改变文档资源及撤销记录
// 入参: args 页码、图元路径、内容、字体数据、字号、颜色和重排标记
// 返回: any 定位预览, error 编辑错误
func (e *businessEngine) previewTextSelection(args []platformValue) (any, error) {
	selection, err := e.readTextSelection(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	analysis, err := e.currentEditor.AnalyzeTextSelection(args[0].Int(), selection)
	if err != nil {
		return nil, err
	}
	edit, err := e.readTextSelectionEdit(args, analysis)
	if err != nil {
		return nil, err
	}
	preview, err := e.currentEditor.PreviewTextSelection(args[0].Int(), analysis.Selection, edit)
	if err != nil {
		return nil, err
	}
	return e.textSelectionSource(preview.Parts, analysis.Bounds, preview.Text, len(edit.FontData) == 0)
}

// updateTextSelection 原子提交联合修改并恢复删除或重排后的选区
// 入参: args 页码、图元路径、内容、字体数据、字号、颜色和重排标记
// 返回: any 文档及选区信息, error 编辑错误
func (e *businessEngine) updateTextSelection(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	ids := e.stringsFromJS(args[1])
	selection, err := e.readTextSelection(ids)
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	analysis, err := e.currentEditor.AnalyzeTextSelection(page, selection)
	if err != nil {
		return nil, err
	}
	edit, err := e.readTextSelectionEdit(args, analysis)
	if err != nil {
		return nil, err
	}
	var updated ofdgo.TextSelection
	result, err := e.changeAtomicObjects(func() error {
		var updateErr error
		updated, updateErr = e.currentEditor.UpdateTextSelectionWithResult(page, analysis.Selection, edit)
		return updateErr
	})
	if err != nil {
		return nil, err
	}
	selected := append([]string{}, updated.IDs...)
	for _, index := range updated.Indexes {
		key := ids[0][:strings.LastIndex(ids[0], "/")]
		selected = append(selected, fmt.Sprintf("%s/%d", key, index))
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: selected}, nil
}

// updateText 修改文字，null内容保留定位且允许替换字体，null字体数据和颜色沿用对象属性
// 入参: args 页码、对象标识、内容、字体数据、字号、颜色及可选重排标记
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) updateText(args []platformValue) (any, error) {
	return e.changeAtomicObjects(func() error { return e.applyTextUpdate(args) })
}

// applyTextUpdate 在事务中修改顶层文字对象内容、字体、字号与颜色，不刷新会话
// 入参: args 页码、对象标识、内容、字体数据、字号、颜色及可选重排标记
// 返回: error 字体、排版或提交错误
func (e *businessEngine) applyTextUpdate(args []platformValue) error {
	hasText, textValue := false, ""
	if len(args) > 2 && !isNilValue(args[2]) {
		hasText, textValue = true, args[2].String()
	}
	var fontData []byte
	if len(args) > 3 && !isNilValue(args[3]) {
		var err error
		fontData, err = e.bytesFromJS(args[3])
		if err != nil {
			return err
		}
	}
	hasSize, size := false, 0.0
	if len(args) > 4 && !isNilValue(args[4]) && args[4].Type() == platformTypeNumber {
		if v := args[4].Float(); !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			size, hasSize = v, true
		}
	}
	hasColor, colorHex := false, ""
	if len(args) > 5 && !isNilValue(args[5]) {
		hasColor, colorHex = true, args[5].String()
	}
	reflow := len(args) > 6 && optionalBool(args[6])
	return e.applyTopLevelTextUpdate(args[0].Int(), args[1].String(), hasText, textValue, fontData, hasSize, size, hasColor, colorHex, reflow)
}

// applyTopLevelTextUpdate 在同一事务中完成顶层文字对象的字体注册与内容样式更新
// 入参: page 页码, id 对象标识, hasText 是否更新文本, textValue 新文本内容, fontData 可选字体字节, hasSize 是否更新字号, size 新字号, hasColor 是否更新颜色, colorHex 新颜色值, reflow 是否显式重排
// 返回: error 字体、排版或提交错误
func (e *businessEngine) applyTopLevelTextUpdate(page int, id string, hasText bool, textValue string, fontData []byte, hasSize bool, size float64, hasColor bool, colorHex string, reflow bool) error {
	return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		object, err := editor.Object(page, id)
		if err != nil {
			return err
		}
		if object.Type != "TextObject" || object.TextObject == nil {
			return fmt.Errorf("object %q is not text", id)
		}
		addedFont := ""
		if len(fontData) > 0 {
			value := object.TextObject.Text()
			if hasText {
				value = textValue
			}
			if err := e.checkFontGlyphs(fontData, value); err != nil {
				return err
			}
			addedFont, err = editor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
			object.TextObject.Font = addedFont
		}
		if hasText {
			effSize := object.TextObject.Size
			if hasSize && size > 0 {
				effSize = size
			}
			style := ofdgo.TextStyle{Reflow: reflow}
			if hasSize && effSize != object.TextObject.Size {
				style.Size = effSize
				style.Reflow = true
			} else if style.Reflow && hasSize {
				style.Size = effSize
			}
			if addedFont != "" {
				style.Font = addedFont
			}
			if hasColor {
				var fill ofdgo.FillColor
				if err := e.setEditorColor(&fill, colorHex); err != nil {
					return err
				}
				style.Color = fill.Value
			}
			return editor.UpdateTextContent(page, id, textValue, style)
		}
		if hasSize && size > 0 {
			object.TextObject.Size = size
		}
		if hasColor {
			if err := e.setTextColor(object.TextObject, colorHex); err != nil {
				return err
			}
		}
		return editor.UpdateObject(page, id, object)
	})
}

// layoutTextPreservingOrigin 在WebUI重排已有文字对象时保留原始水平偏移与对应垂直锚点
// 入参: editor 目标编辑器, page 页面索引, path 对象路径, customEditor 是否使用临时字体编辑器, isComposite 是否为复合或模板子文字对象, text 目标文字对象, value 新文本, layout 目标排版选项, before 重排前文字快照
// 返回: error 排版错误
func (e *businessEngine) layoutTextPreservingOrigin(editor *ofdgo.Editor, page int, path ofdgo.ObjectPath, customEditor, isComposite bool, text *ofdgo.TextObject, value string, layout ofdgo.TextLayout, before ofdgo.TextObject) error {
	oldBaseline, hasOldBaseline := 0.0, false
	computeOldBaseline := func() float64 {
		if hasOldBaseline {
			return oldBaseline
		}
		oldBaseline = before.Size
		if e.currentEditor != nil && before.Font != "" {
			if raw, fErr := e.currentEditor.FontDataAt(page, path, before.Font); fErr == nil && len(raw) > 0 {
				if sfnt, pErr := basefont.ParseSFNTCached(raw); pErr == nil && sfnt.UnitsPerEm() > 0 {
					asc, _, _ := sfnt.VerticalMetrics()
					oldBaseline = float64(asc) * before.Size / float64(sfnt.UnitsPerEm())
				}
			}
		}
		hasOldBaseline = true
		return oldBaseline
	}
	var originX, originY float64
	hasOrigin := false
	if len(before.TextCode) > 0 {
		sx := strings.Fields(before.TextCode[0].X)
		sy := strings.Fields(before.TextCode[0].Y)
		var ox, oy float64
		var xErr, yErr error
		if len(sx) > 0 {
			ox, xErr = strconv.ParseFloat(sx[0], 64)
		}
		if len(sy) > 0 {
			oy, yErr = strconv.ParseFloat(sy[0], 64)
		} else {
			oy = computeOldBaseline()
		}
		if xErr == nil && yErr == nil && !math.IsNaN(ox) && !math.IsInf(ox, 0) && !math.IsNaN(oy) && !math.IsInf(oy, 0) {
			originX, originY, hasOrigin = ox, oy, true
		}
	}
	if isComposite {
		oldValue, oldLayout := before.TextLayout()
		compBaseX := oldLayout.LeftIndent + oldLayout.FirstLineIndent
		compZeroX := layout.Align == "center" || layout.Align == "right" || layout.Align == "justify" || layout.Align == "distributed"
		if hasOrigin && !compZeroX && e.currentEditor != nil {
			probe := before
			probe.TextCode = slices.Clone(before.TextCode)
			probe.CGTransform = slices.Clone(before.CGTransform)
			if pErr := e.currentEditor.LayoutTextAt(page, path, &probe, oldValue, oldLayout); pErr == nil && len(probe.TextCode) > 0 {
				if bx, xErr := strconv.ParseFloat(probe.TextCode[0].X, 64); xErr == nil && !math.IsNaN(bx) && !math.IsInf(bx, 0) {
					compBaseX = bx
				}
			}
		}
		var err error
		if customEditor {
			err = editor.LayoutText(text, value, layout)
		} else {
			err = editor.LayoutTextAt(page, path, text, value, layout)
		}
		if err != nil || !hasOrigin || len(text.TextCode) == 0 {
			return err
		}
		newBaseline, _ := strconv.ParseFloat(text.TextCode[0].Y, 64)
		dx, dy := originX-compBaseX, originY-newBaseline
		if compZeroX {
			dx = 0
		}
		if math.Abs(dx) <= 1e-6 && math.Abs(dy) <= 1e-6 {
			return nil
		}
		for i := range text.TextCode {
			code := &text.TextCode[i]
			cx, _ := strconv.ParseFloat(code.X, 64)
			cy, _ := strconv.ParseFloat(code.Y, 64)
			code.X = strconv.FormatFloat(cx+dx, 'f', -1, 64)
			code.Y = strconv.FormatFloat(cy+dy, 'f', -1, 64)
		}
		return nil
	}
	var baseX, baseY float64
	hasBase := false
	centerOrRight := layout.Align == "center" || layout.Align == "right"
	if hasOrigin && !centerOrRight && e.currentEditor != nil {
		probe := before
		probe.TextCode = slices.Clone(before.TextCode)
		probe.CGTransform = slices.Clone(before.CGTransform)
		oldValue, oldLayout := before.TextLayout()
		if pErr := e.currentEditor.LayoutTextAt(page, path, &probe, oldValue, oldLayout); pErr == nil && len(probe.TextCode) > 0 {
			bx, xErr := strconv.ParseFloat(probe.TextCode[0].X, 64)
			by, yErr := strconv.ParseFloat(probe.TextCode[0].Y, 64)
			if xErr == nil && yErr == nil && !math.IsNaN(bx) && !math.IsInf(bx, 0) && !math.IsNaN(by) && !math.IsInf(by, 0) {
				baseX, baseY, hasBase = bx, by, true
			}
		}
	}
	var err error
	if customEditor {
		err = editor.LayoutText(text, value, layout)
	} else {
		err = editor.LayoutTextAt(page, path, text, value, layout)
	}
	if err != nil || !hasOrigin || len(text.TextCode) == 0 {
		return err
	}
	if !hasBase {
		baseX, baseY = 0, computeOldBaseline()
	}
	dx, dy := originX-baseX, originY-baseY
	if centerOrRight {
		dx = 0
	}
	if math.Abs(dx) <= 1e-6 && math.Abs(dy) <= 1e-6 {
		return nil
	}
	for i := range text.TextCode {
		code := &text.TextCode[i]
		cx, _ := strconv.ParseFloat(code.X, 64)
		cy, _ := strconv.ParseFloat(code.Y, 64)
		code.X = strconv.FormatFloat(cx+dx, 'f', -1, 64)
		code.Y = strconv.FormatFloat(cy+dy, 'f', -1, 64)
	}
	return nil
}

// checkFontGlyphs 只检查候选字体，不注册资源或改变文档
// 入参: data 字体数据, value 待替换文字
// 返回: error 缺字或字体格式错误
func (e *businessEngine) checkFontGlyphs(data []byte, value string) error {
	missing, err := (ofdgo.FontFile{Data: data}).MissingGlyphs(0, value)
	if err != nil {
		return err
	}
	if missing != "" {
		return &ofdgo.MissingGlyphError{Characters: missing}
	}
	return nil
}

// checkTextFont 为画布输入预检候选字体
// 入参: args 字体数据和输入文字
// 返回: any 空结果, error 缺字或字体格式错误
func (e *businessEngine) checkTextFont(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	return nil, e.checkFontGlyphs(data, args[1].String())
}

// styleText 批量修改文字样式，字体预检通过后交由库原子提交
// 入参: args 页码、对象标识、字体数据、字号和颜色，null字体与颜色保持原值
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) styleText(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page, ids := args[0].Int(), e.stringsFromJS(args[1])
		style := ofdgo.TextStyle{Size: args[3].Float()}
		if !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			var value strings.Builder
			for _, id := range ids {
				object, err := e.editorObjectAt(page, id)
				if err != nil {
					return err
				}
				if object.Type == "TextObject" {
					if object.TextObject == nil {
						return fmt.Errorf("object %q is not text", id)
					}
					value.WriteString(object.TextObject.Text())
				} else {
					path, err := e.compositePath(id)
					if err != nil {
						return err
					}
					text, err := e.currentEditor.TargetRichText(page, path)
					if err != nil {
						return err
					}
					value.WriteString(text.Text())
				}
			}
			if err := e.checkFontGlyphs(data, value.String()); err != nil {
				return err
			}
			style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
			if err != nil {
				return err
			}
		}
		if !isNilValue(args[4]) {
			var color ofdgo.FillColor
			if err := e.setEditorColor(&color, args[4].String()); err != nil {
				return err
			}
			style.Color = color.Value
		}
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.StyleTargetsText(page, paths, style)
	})
}

// formatText 批量修改选区格式，未指定的属性保持各自原值
// 入参: args 页面索引、完整路径数组、格式JSON及可选显式重排标志
// 返回: any 文档信息, error 校验或提交错误
func (e *businessEngine) formatText(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var patch ofdgo.TextFormatPatch
		if err := json.Unmarshal([]byte(args[2].String()), &patch); err != nil {
			return err
		}
		for _, value := range []*string{patch.Color, patch.Background} {
			if value == nil || *value == "" {
				continue
			}
			var color ofdgo.FillColor
			if err := e.setEditorColor(&color, *value); err != nil {
				return err
			}
			*value = color.Value
		}
		if len(args) > 3 && optionalBool(args[3]) {
			return e.currentEditor.ReflowTargetsText(args[0].Int(), paths, patch)
		}
		return e.currentEditor.FormatTargetsText(args[0].Int(), paths, patch)
	})
}

// styleTextFonts 预检并原子导入各款式字体，批量替换文字字体及粗斜体
// 入参: args 页面索引、完整路径、款式映射JSON、字体数据集合及重排标记
// 返回: any 文档信息, error 字体或编辑错误
func (e *businessEngine) styleTextFonts(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var changes []ofdgo.TextFontChange
		if err := json.Unmarshal([]byte(args[2].Get("changes").String()), &changes); err != nil {
			return err
		}
		fonts := make(map[string]string)
		input := args[2].Get("fonts")
		if isArrayValue(input) {
			for index := 0; index < input.Length(); index++ {
				entry := input.Index(index)
				data, err := e.bytesFromJS(entry.Get("data"))
				if err != nil {
					return err
				}
				if err := e.checkFontGlyphs(data, entry.Get("text").String()); err != nil {
					return err
				}
				id, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
				if err != nil {
					return err
				}
				fonts[entry.Get("key").String()] = id
			}
		}
		for index := range changes {
			if id, ok := fonts[changes[index].To.Font]; ok {
				changes[index].To.Font = id
			}
		}
		return e.currentEditor.StyleTargetsFonts(args[0].Int(), paths, changes, optionalBool(args[2].Get("reflow")))
	})
}

// layoutTexts 批量修改段落增量，未指定的选项沿用各对象原值
// 入参: args 页面索引、完整路径数组和段落JSON
// 返回: any 文档信息, error 校验或提交错误
func (e *businessEngine) layoutTexts(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		var patch struct {
			ofdgo.RichTextParagraph
			Wrap *bool `json:"wrap"`
		}
		if err := json.Unmarshal([]byte(args[2].String()), &patch); err != nil {
			return err
		}
		return e.currentEditor.LayoutTargetsText(args[0].Int(), paths, patch.RichTextParagraph, patch.Wrap)
	})
}

// pageFontName 按当前页面局部资源优先查找字体名称，不触发全书页面扫描
// 入参: index 页面索引, id 字体资源标识
// 返回: string 字体名称
func (e *businessEngine) pageFontName(index int, id string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || id == "" {
		return ""
	}
	source, _ := e.currentSession.pageContent(index)
	if font, ok := e.currentSession.Reader.PageFont(source, id); ok {
		return font.FontName
	}
	return ""
}

// templateFontLookup 构造带缓存的模板局部字体名称查询器，单次作用域内最多读取一次模板页内容
// 入参: ctx 取消Context, revision 编辑器修订版, templateID 模板标识, tplPage 可选模板页定义
// 返回: func(string) string 字体标识到字体名称的查询闭包
func (e *businessEngine) templateFontLookup(ctx context.Context, revision uint64, templateID string, tplPage ofdgo.Page) func(string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || templateID == "" {
		return nil
	}
	normID := normalizeTemplateID(templateID)
	if normID == "" {
		return nil
	}
	loaded := false
	var tplContents []*ofdgo.PageContent
	local := make(map[string]string)
	return func(fontID string) string {
		if fontID == "" {
			return ""
		}
		if name, ok := local[fontID]; ok {
			return name
		}
		if name, ok := e.currentSession.editorObjCache.getTemplateFontName(revision, normID, fontID); ok {
			local[fontID] = name
			return name
		}
		if !loaded {
			loaded = true
			tplDefs := make(map[string]ofdgo.TemplatePage)
			if e.currentSession.doc != nil {
				for _, tpl := range e.currentSession.doc.CommonData.TemplatePage {
					if id := normalizeTemplateID(tpl.ID); id != "" {
						if _, exists := tplDefs[id]; !exists {
							tplDefs[id] = tpl
						}
					}
				}
			}
			seen := make(map[string]bool)
			var load func(string, ofdgo.Page)
			load = func(curID string, pageRef ofdgo.Page) {
				curNorm := normalizeTemplateID(curID)
				if curNorm == "" || seen[curNorm] {
					return
				}
				seen[curNorm] = true
				if pageRef.BaseLoc == "" {
					if tpl, ok := tplDefs[curNorm]; ok {
						pageRef = ofdgo.Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}
					}
				}
				if pageRef.BaseLoc == "" {
					return
				}
				content, err := e.currentSession.Reader.PageContentContext(ctx, pageRef)
				if err != nil || content == nil {
					return
				}
				tplContents = append(tplContents, content)
				for _, subRef := range content.Template {
					if subNorm := normalizeTemplateID(subRef.TemplateID); subNorm != "" && !seen[subNorm] {
						if subTpl, ok := tplDefs[subNorm]; ok {
							load(subRef.TemplateID, ofdgo.Page{ID: subTpl.ID, BaseLoc: subTpl.BaseLoc})
						}
					}
				}
			}
			load(templateID, tplPage)
		}
		if len(tplContents) == 0 {
			return ""
		}
		name := ""
		for _, content := range tplContents {
			if font, ok := e.currentSession.Reader.PageFont(content, fontID); ok {
				name = font.FontName
				break
			}
		}
		local[fontID] = name
		e.currentSession.editorObjCache.setTemplateFontNames(revision, normID, map[string]string{fontID: name})
		return name
	}
}

// collectTemplateFlatObjects 扁平展开指定模板页及嵌套子模板的绘制对象列表，附带容器分组信息
// 入参: ctx 取消Context, tplDefs 模板定义映射, tplID 模板ID, seen 已访问模板集合
// 返回: []liteTemplateObject 展开后的模板对象切片, error 读取错误
func (e *businessEngine) collectTemplateFlatObjects(ctx context.Context, tplDefs map[string]ofdgo.TemplatePage, tplID string, seen map[string]bool) ([]liteTemplateObject, error) {
	return collectTemplateFlatObjectsForSession(ctx, e.currentSession, tplDefs, tplID, seen)
}

// applySignatureStampDetail 将签章外观详情字段写入画布对象描述，并按需叠加视口坐标偏移
// 入参: entry 目标对象映射, detail 签章详情, hasDetail 是否获取到详情, fallbackBox 视口可见包围盒, offsetX 视口横偏移, offsetY 视口纵偏移, hasOffset 是否存在视口偏移
func (e *businessEngine) applySignatureStampDetail(entry map[string]any, detail ofdgo.SignatureStampDetail, hasDetail bool, fallbackBox ofdgo.Box, offsetX, offsetY float64, hasOffset bool) {
	entry["canSaveImage"] = true
	if !hasDetail {
		entry["imageBounds"] = e.editorBox(fallbackBox)
		entry["cropped"] = false
		return
	}
	if detail.SealName != "" {
		entry["sealName"] = detail.SealName
	}
	if detail.SealType != "" {
		entry["sealType"] = detail.SealType
	}
	imgBox := detail.ImageBounds
	if imgBox.W > 0 && imgBox.H > 0 {
		if hasOffset {
			imgBox.X += offsetX
			imgBox.Y += offsetY
		}
		entry["imageBounds"] = e.editorBox(imgBox)
	} else {
		entry["imageBounds"] = e.editorBox(fallbackBox)
	}
	entry["cropped"] = detail.HasClip
	if detail.HasClip {
		clipBox := detail.Clip
		if hasOffset {
			clipBox.X += offsetX
			clipBox.Y += offsetY
		}
		entry["clip"] = e.editorBox(clipBox)
	}
}

// templateFontName 优先按模板页局部资源查找字体名称并复用模板字体缓存
// 入参: revision 编辑器修订版本, templateID 模板标识, id 字体资源标识
// 返回: string 字体名称
func (e *businessEngine) templateFontName(revision uint64, templateID, id string) string {
	if e.currentSession == nil || e.currentSession.Reader == nil || e.currentSession.doc == nil || id == "" {
		return ""
	}
	lookup := e.templateFontLookup(e.operationContext(), revision, templateID, ofdgo.Page{})
	if lookup == nil {
		return ""
	}
	return lookup(id)
}

// resolveFontName 按模板局部资源优先、页面局部与文档资源回退的顺序解析字体名称
// 入参: pageIndex 页面索引, revision 编辑器修订版本, templateID 模板标识, fontID 字体资源标识, tplLookup 可选的已预备模板字体查询器
// 返回: string 字体名称
func (e *businessEngine) resolveFontName(pageIndex int, revision uint64, templateID, fontID string, tplLookup func(string) string) string {
	if fontID == "" {
		return ""
	}
	if tplLookup != nil {
		if name := tplLookup(fontID); name != "" {
			return name
		}
	} else if templateID != "" {
		if name := e.templateFontName(revision, templateID, fontID); name != "" {
			return name
		}
	}
	return e.pageFontName(pageIndex, fontID)
}

// editorRichText 将富文本复合图元作为一个文本框提供给编辑器
// 入参: item 浏览器对象, object 标准复合图元, value 富文本, index 页面索引, local 局部编辑框, matrix 页面变换
func (e *businessEngine) editorRichText(item map[string]any, object ofdgo.GraphicObject, value ofdgo.RichText, index int, local ofdgo.Box, matrix ofdgo.Matrix) {
	e.editorRichTextScoped(item, object, value, index, 0, local, matrix, "", nil)
}

// editorRichTextScoped 按指定模板或页面字体作用域将富文本复合图元转换为文本框
// 入参: item 浏览器对象, object 标准复合图元, value 富文本, index 页面索引, revision 编辑器修订版本, local 局部编辑框, matrix 页面变换, templateID 模板标识, tplLookup 可选模板字体查询器
func (e *businessEngine) editorRichTextScoped(item map[string]any, object ofdgo.GraphicObject, value ofdgo.RichText, index int, revision uint64, local ofdgo.Box, matrix ofdgo.Matrix, templateID string, tplLookup func(string) string) {
	if len(value.Runs) == 0 || object.CompositeObject == nil || object.CompositeObject.Clips != nil {
		return
	}
	width := local.W
	scopePath := ofdgo.ObjectPath{Template: templateID}
	if rawID, ok := item["id"].(string); ok && rawID != "" {
		if parsed, pathErr := e.compositePath(rawID); pathErr == nil && (parsed.Template != "" || len(parsed.Children) > 0 || parsed.Annotation != "") {
			scopePath = parsed
		}
	}
	_, contentBounds, err := e.currentEditor.LayoutRichTextAt(index, scopePath, value, width)
	if err != nil {
		return
	}
	height := contentBounds.Y + contentBounds.H
	format, layout := value.Runs[0].Format, value.Layout
	selection := contentBounds
	if !value.AutoWidth || layout.Wrap {
		selection = ofdgo.Box{W: width, H: height}
	}
	frame := matrix.TransformBox(selection)
	var content strings.Builder
	for _, run := range value.Runs {
		content.WriteString(run.Text)
	}
	item["actualType"], item["type"], item["richText"] = object.Type, "TextObject", e.browserRichText(value)
	item["text"], item["font"], item["fontName"], item["size"] = content.String(), format.Font, e.resolveFontName(index, revision, templateID, format.Font, tplLookup), format.Size
	item["color"] = e.richTextColorHex(format.Color)
	item["bold"], item["italic"], item["underline"], item["strikeout"], item["shadow"] = format.Bold, format.Italic, format.Underline, format.Strikeout, format.Shadow
	item["background"] = ""
	if format.Background != "" {
		item["background"] = e.richTextColorHex(format.Background)
	}
	item["wrap"], item["align"], item["paragraphHeight"] = layout.Wrap, layout.Align, layout.LineHeight
	item["letterSpacing"], item["leftIndent"], item["rightIndent"], item["firstLineIndent"] = layout.LetterSpacing, layout.LeftIndent, layout.RightIndent, layout.FirstLineIndent
	item["paragraphWidth"], item["bounds"] = width, e.editorBox(frame)
	item["x"], item["y"], item["width"], item["height"] = frame.X, frame.Y, frame.W, frame.H
	item["textFrame"] = map[string]any{"width": width, "height": height, "matrix": e.editorMatrix(matrix)}
	capabilities := item["capabilities"].(map[string]any)
	for _, key := range []string{"textContent", "rewriteText", "replaceFont", "reflow", "layoutKnown", "paint"} {
		capabilities[key] = true
	}
	capabilities["children"], capabilities["ungroup"] = false, false
	capabilities["stretch"] = false
	if capabilities["reasonCode"] == string(ofdgo.EditUnsupportedObject) && capabilities["transform"] == true && capabilities["copy"] == true {
		delete(capabilities, "reason")
		delete(capabilities, "reasonCode")
	}
}

// getRichText 读取文字分段与段落选项，支持编辑态与只读态查询且颜色转换为浏览器RGB格式
// 入参: args 页码、对象标识和可选显式重排标记
// 返回: any 富文本快照及可选编辑框，无法提升时返回unsupported, error 读取或排版错误
func (e *businessEngine) getRichText(args []platformValue) (any, error) {
	path, err := e.compositePath(args[1].String())
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	withFrame := len(args) > 2
	needReflow := withFrame && args[2].Bool()
	var result any
	err = e.withReadOnlyEditor(e.operationContext(), func(editor *ofdgo.Editor) error {
		value, frame, matrix, prepErr := editor.PrepareRichText(page, path, needReflow)
		var editError *ofdgo.EditError
		if withFrame && (errors.Is(prepErr, ofdgo.ErrNotRichText) || errors.As(prepErr, &editError) && editError.Code == ofdgo.EditLayoutRequired) {
			result = map[string]any{"unsupported": true}
			return nil
		}
		if prepErr != nil {
			return prepErr
		}
		if withFrame {
			pageBox, boxErr := e.editorPageBoxFor(editor, page)
			if boxErr != nil {
				return boxErr
			}
			if pageBox.X != 0 || pageBox.Y != 0 {
				matrix = ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y).Multiply(matrix)
			}
			result = map[string]any{"model": e.browserRichText(value), "frame": map[string]any{
				"width": frame.W, "height": frame.H, "matrix": e.editorMatrix(matrix),
			}}
			return nil
		}
		result = e.browserRichText(value)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// richTextFonts 提供跨文档文字复制所需的独立字体数据，支持按页面与对象路径读取局部作用域字体
// 入参: args 富文本JSON及可选零基页面索引和画布对象标识
// 返回: any 字体集合, error 读取错误
func (e *businessEngine) richTextFonts(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	value, err := e.readRichText(args[0])
	if err != nil {
		return nil, err
	}
	var fonts map[string][]byte
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		pageIndex := args[1].Int()
		var path ofdgo.ObjectPath
		if len(args) > 2 {
			if key := strings.TrimSpace(optionalString(args[2])); key != "" {
				path, err = e.compositePath(key)
				if err != nil {
					return nil, err
				}
			}
		}
		fonts, err = e.currentEditor.RichTextFontsAt(pageIndex, path, value)
	} else {
		fonts, err = e.currentEditor.RichTextFonts(value)
	}
	if err != nil {
		return nil, err
	}
	result := make([]any, 0, len(fonts))
	for key, data := range fonts {
		_, data, _, _, err = basefont.FixDataAggressive(data, false, false)
		if err != nil {
			return nil, err
		}
		result = append(result, map[string]any{"key": key, "data": bytesToJS(data)})
	}
	return successResult(result), nil
}

// browserRichText 提供独立富文本快照和浏览器颜色，不改变库层样式
// 入参: value 库层富文本
// 返回: map[string]any 文字分段和段落选项
func (e *businessEngine) browserRichText(value ofdgo.RichText) map[string]any {
	runs := make([]any, len(value.Runs))
	for i, run := range value.Runs {
		format := run.Format
		background := ""
		if format.Background != "" {
			background = e.richTextColorHex(format.Background)
		}
		runs[i] = map[string]any{"text": run.Text, "format": map[string]any{
			"font": format.Font, "size": format.Size, "color": e.richTextColorHex(format.Color),
			"bold": format.Bold, "italic": format.Italic, "underline": format.Underline,
			"strikeout": format.Strikeout, "shadow": format.Shadow, "background": background,
		}}
	}
	paragraphs := make([]any, len(value.Paragraphs))
	for i, paragraph := range value.Paragraphs {
		entry := map[string]any{"align": paragraph.Align}
		for key, value := range map[string]*float64{"lineHeight": paragraph.LineHeight, "letterSpacing": paragraph.LetterSpacing, "leftIndent": paragraph.LeftIndent, "rightIndent": paragraph.RightIndent, "firstLineIndent": paragraph.FirstLineIndent} {
			if value != nil {
				entry[key] = *value
			}
		}
		paragraphs[i] = entry
	}
	layout := value.Layout
	return map[string]any{"autoWidth": value.AutoWidth, "runs": runs, "paragraphs": paragraphs, "layout": map[string]any{
		"autoBidi": layout.AutoBidi, "autoSpace": layout.AutoSpace, "compressPunct": layout.CompressPunct, "syntheticBoldAdvance": layout.SyntheticBoldAdvance, "shape": layout.Shape,
		"shaping": map[string]any{
			"Bidi": layout.Shaping.Bidi, "Direction": layout.Shaping.Direction,
			"Script": layout.Shaping.Script, "Language": layout.Shaping.Language, "Features": layout.Shaping.Features,
		},
		"wrap": layout.Wrap, "align": layout.Align, "lineHeight": layout.LineHeight,
		"letterSpacing": layout.LetterSpacing, "wordSpacing": layout.WordSpacing, "leftIndent": layout.LeftIndent,
		"rightIndent": layout.RightIndent, "firstLineIndent": layout.FirstLineIndent,
	}}
}

// richTextColorHex 将富文本的RGB分量转换为浏览器颜色，不套用文档颜色空间
// 入参: value RGB分量
// 返回: string 十六进制颜色
func (e *businessEngine) richTextColorHex(value string) string {
	var r, g, b, a int
	if n, _ := fmt.Sscan(value, &r, &g, &b, &a); n == 4 && a >= 0 && a < 255 {
		return fmt.Sprintf("#%02x%02x%02x%02x", r, g, b, a)
	}
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

// readRichText 读取浏览器富文本并转换显式RGB颜色
// 入参: value 富文本JSON
// 返回: ofdgo.RichText 库层快照, error 数据错误
func (e *businessEngine) readRichText(value platformValue) (ofdgo.RichText, error) {
	var text ofdgo.RichText
	if err := json.Unmarshal([]byte(value.String()), &text); err != nil {
		return text, err
	}
	for i := range text.Runs {
		format := &text.Runs[i].Format
		for _, field := range []*string{&format.Color, &format.Background} {
			parsed, err := parseBrowserRGB(*field)
			if err != nil {
				return text, err
			}
			*field = parsed
		}
	}
	return text, nil
}

// saveRichText 原子保存文字、样式和新增字体，空标识创建文本框
// 入参: args 页码、标识、富文本JSON、边界及重排标记、可选字体集合和父路径
// 返回: any 文档信息及文字选区, error 错误信息
func (e *businessEngine) saveRichText(args []platformValue) (any, error) {
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	result, err := e.changeObjects(func() error {
		if len(args) > 4 {
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
		}
		box := args[3]
		if !isNilValue(box) && box.Get("reflow").Type() == platformTypeBoolean && box.Get("reflow").Bool() {
			path, err := e.compositePath(id)
			if err != nil {
				return err
			}
			return e.currentEditor.ReflowRichText(page, path, value)
		}
		if id != "" {
			path, err := e.compositePath(id)
			if err != nil {
				return err
			}
			offset, width := 0.0, 0.0
			shiftFollowing := false
			if !isNilValue(box) {
				if box.Get("frameWidth").Type() == platformTypeNumber {
					width = box.Get("frameWidth").Float()
					if box.Get("frameOffset").Type() == platformTypeNumber {
						offset = box.Get("frameOffset").Float()
					}
				}
				if box.Get("shiftFollowing").Type() == platformTypeBoolean {
					shiftFollowing = box.Get("shiftFollowing").Bool()
				}
			}
			if shiftFollowing {
				return e.currentEditor.UpdateTargetRichTextFlow(page, path, value, offset, width)
			}
			return e.currentEditor.UpdateTargetRichText(page, path, value, offset, width)
		}
		targetBox, err := e.pageBoxFromViewport(page, ofdgo.Box{X: box.Get("x").Float(), Y: box.Get("y").Float(), W: box.Get("width").Float(), H: box.Get("height").Float()})
		if err != nil {
			return err
		}
		if len(args) > 5 {
			if key := optionalString(args[5]); key != "" {
				path, err := e.compositePath(key)
				if err != nil {
					return err
				}
				index, err := e.currentEditor.AddCompositeRichText(page, path, targetBox, value)
				id = fmt.Sprintf("%s/%d", key, index)
				return err
			}
		}
		id, err = e.currentEditor.AddRichText(page, targetBox, value)
		return err
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{id}}, nil
}

// importRichTextFonts 在当前事务内注册实际使用的新字体并替换临时标识
// 入参: value 富文本快照, fonts 浏览器字体集合
// 返回: error 数据或字体错误
func (e *businessEngine) importRichTextFonts(value *ofdgo.RichText, fonts platformValue) error {
	if isNilValue(fonts) {
		return nil
	}
	data := make(map[string][]byte)
	for i := 0; i < fonts.Length(); i++ {
		entry := fonts.Index(i)
		key := entry.Get("key").String()
		if key == "" || data[key] != nil {
			return fmt.Errorf("invalid rich text font key")
		}
		bytes, err := e.bytesFromJS(entry.Get("data"))
		if err != nil {
			return err
		}
		data[key] = bytes
	}
	imported, err := e.currentEditor.ImportRichText(*value, data)
	if err != nil {
		return err
	}
	*value = imported
	return nil
}

// bindPreviewRichTextScopeFonts 在回滚事务内按页面与对象路径作用域导入富文本局部字体并记录原字体标识映射
// 入参: editor 事务编辑器, page 零基页面索引, path 目标对象路径, value 富文本指针, skip 需跳过的已导入字体集合, origByTemp 临时字体到原标识的映射
// 返回: error 字体读取或导入错误
func (e *businessEngine) bindPreviewRichTextScopeFonts(editor *ofdgo.Editor, page int, path ofdgo.ObjectPath, value *ofdgo.RichText, skip map[string]bool, origByTemp map[string]string) error {
	scoped := make(map[string][]byte)
	for _, run := range value.Runs {
		fid := run.Format.Font
		if fid == "" || skip[fid] || scoped[fid] != nil {
			continue
		}
		data, err := editor.FontDataAt(page, path, fid)
		if err != nil {
			return err
		}
		scoped[fid] = data
	}
	if len(scoped) == 0 {
		return nil
	}
	before := make([]string, len(value.Runs))
	for i, run := range value.Runs {
		before[i] = run.Format.Font
	}
	imported, err := editor.ImportRichText(*value, scoped)
	if err != nil {
		return err
	}
	for i, run := range imported.Runs {
		if before[i] != "" && run.Format.Font != before[i] && origByTemp != nil {
			origByTemp[run.Format.Font] = before[i]
		}
	}
	*value = imported
	return nil
}

// previewRichText 使用库层排版校验富文本并测量边界，支持绑定页面与模板复合作用域，临时资源及历史始终回滚
// 入参: args 页码、对象标识、富文本JSON、局部宽度和可选字体集合
// 返回: any 局部边界, error 排版错误
func (e *businessEngine) previewRichText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := -1
	if len(args) > 0 && args[0].Type() == platformTypeNumber {
		page = args[0].Int()
	}
	objectKey := ""
	if len(args) > 1 {
		objectKey = strings.TrimSpace(optionalString(args[1]))
	}
	var scopePath ofdgo.ObjectPath
	if objectKey != "" {
		parsed, err := e.compositePath(objectKey)
		if err != nil {
			return nil, err
		}
		scopePath = parsed
	}
	value, err := e.readRichText(args[2])
	if err != nil {
		return nil, err
	}
	useScope := page >= 0 && scopePath.Template != ""
	if !useScope && page >= 0 && e.currentSession != nil {
		if content, pErr := e.currentSession.pageContent(page); pErr == nil && content != nil && len(content.PageRes) > 0 {
			useScope = true
		}
	}
	var result map[string]any
	finished := errors.New("rich text preview complete")
	err = e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		imported := make(map[string]bool)
		if len(args) > 4 && !isNilValue(args[4]) {
			beforeIDs := make(map[string]bool, len(value.Runs))
			for _, run := range value.Runs {
				beforeIDs[run.Format.Font] = true
			}
			if err := e.importRichTextFonts(&value, args[4]); err != nil {
				return err
			}
			for _, run := range value.Runs {
				if !beforeIDs[run.Format.Font] {
					imported[run.Format.Font] = true
				}
			}
		}
		origByTemp := make(map[string]string)
		if useScope {
			if err := e.bindPreviewRichTextScopeFonts(editor, page, scopePath, &value, imported, origByTemp); err != nil {
				return err
			}
		}
		width := args[3].Float()
		_, bounds, err := editor.LayoutRichText(value, width)
		if err != nil && !useScope && page >= 0 {
			var missing *ofdgo.MissingGlyphError
			if !errors.As(err, &missing) {
				if scopeErr := e.bindPreviewRichTextScopeFonts(editor, page, scopePath, &value, imported, origByTemp); scopeErr == nil {
					_, bounds, err = editor.LayoutRichText(value, width)
				}
			}
		}
		if err != nil {
			var missing *ofdgo.MissingGlyphError
			if errors.As(err, &missing) {
				if orig := origByTemp[missing.FontID]; orig != "" {
					missing.FontID = orig
				}
			}
			return err
		}
		result = map[string]any{"x": bounds.X, "y": bounds.Y, "width": bounds.W, "height": bounds.H}
		return finished
	})
	if !errors.Is(err, finished) {
		return nil, err
	}
	return result, nil
}

// setTextColor 将浏览器RGB色值写入文字对象，保留颜色透明度
// 入参: object 文字对象, value 十六进制色值
// 返回: error 错误信息
func (e *businessEngine) setTextColor(object *ofdgo.TextObject, value string) error {
	if object.FillColor == nil {
		object.FillColor = &ofdgo.FillColor{}
	}
	return e.setEditorColor(object.FillColor, value)
}

// insertText 使用选定字体创建文字对象
// 入参: args 页码、内容、字体数据、横纵坐标、字号、颜色、框宽、折行、对齐、行距、字距及左右和首行缩进
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[2])
	if err != nil {
		return nil, err
	}
	page := args[0].Int()
	content, err := e.currentSession.pageContent(page)
	if err != nil {
		return nil, err
	}
	box, err := e.currentSession.pageBox(page, content)
	if err != nil {
		return nil, err
	}
	x, y := args[3].Float(), args[4].Float()
	width := args[7].Float()
	if width == 0 {
		width = 80
	}
	box = ofdgo.Box{X: x + box.X, Y: y + box.Y, W: math.Min(width, box.W-x), H: box.H - y}
	var id string
	if err := e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		fontID, err := editor.AddFont(ofdgo.FontFile{Data: data}, 0)
		if err != nil {
			return err
		}
		object := ofdgo.GraphicObject{Type: "TextObject", TextObject: &ofdgo.TextObject{
			Boundary: fmt.Sprintf("%g %g %g %g", box.X, box.Y, box.W, box.H),
			Font:     fontID, Size: args[5].Float(),
		}}
		if err := editor.LayoutText(object.TextObject, args[1].String(), ofdgo.TextLayout{AutoBidi: true, Wrap: args[8].Bool(), Align: args[9].String(), LineHeight: args[10].Float(), LetterSpacing: args[11].Float(), LeftIndent: args[12].Float(), RightIndent: args[13].Float(), FirstLineIndent: args[14].Float()}); err != nil {
			return err
		}
		if err := e.setTextColor(object.TextObject, args[6].String()); err != nil {
			return err
		}
		id, err = e.addEditorObject(page, object, args[15:])
		return err
	}); err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// layoutText 调整文字框和段落排版，保留软换行前的原文
// 入参: args 页码、对象标识、本地左侧偏移、宽度、折行、对齐、行距、字距及左右和首行缩进
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) layoutText(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	return e.changeObjects(func() error {
		return e.layoutEditorText(args[0].Int(), ofdgo.ObjectPath{ID: args[1].String()}, args[2:])
	})
}

// layoutEditorText 将正文和组合内文字的段落调整交给库统一处理
// 入参: page 页面索引, path 完整对象路径, args 偏移、宽度及段落选项
// 返回: error 排版或提交错误
func (e *businessEngine) layoutEditorText(page int, path ofdgo.ObjectPath, args []platformValue) error {
	offset, width := 0.0, 0.0
	if !isNilValue(args[0]) {
		offset, width = args[0].Float(), args[1].Float()
	}
	layout := ofdgo.TextLayout{AutoBidi: true, Wrap: args[2].Bool(), Align: args[3].String(), LineHeight: args[4].Float(), LetterSpacing: args[5].Float(), LeftIndent: args[6].Float(), RightIndent: args[7].Float(), FirstLineIndent: args[8].Float()}
	if prev, _, _, err := e.currentEditor.PrepareRichText(page, path, false); err == nil {
		layout.WordSpacing = prev.Layout.WordSpacing
		layout.AutoSpace = prev.Layout.AutoSpace
		layout.CompressPunct = prev.Layout.CompressPunct
		layout.SyntheticBoldAdvance = prev.Layout.SyntheticBoldAdvance
	}
	return e.currentEditor.LayoutTextFrame(page, path, layout, offset, width)
}

// replaceImage 替换图片资源并更新预览
// 入参: args 页码、对象标识、图片数据和适应方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) replaceImage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[2])
	if err != nil {
		return nil, err
	}
	page, id, fit := args[0].Int(), args[1].String(), ""
	if len(args) > 3 && !isNilValue(args[3]) {
		fit = args[3].String()
	}
	revision := e.currentEditor.Revision()
	if strings.HasPrefix(id, "signature:") {
		stampPath, err := parseSignatureStampPath(id)
		if err != nil {
			return nil, err
		}
		newID, err := e.currentEditor.ReplaceSignatureStampWithImage(page, stampPath, data, fit)
		if err != nil {
			return nil, err
		}
		if e.currentEditor.Revision() == revision {
			return editorSelectionInfo{editorInfo: e.editorSummary(), SelectedIDs: []string{newID}}, nil
		}
		info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		if err != nil {
			return nil, err
		}
		return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{newID}}, nil
	}
	if err := e.currentEditor.ReplaceImage(page, id, data, fit); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// alignObject 将对象对齐页面并更新预览
// 入参: args 页码、对象标识和对齐方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) alignObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, id, direction := args[0].Int(), args[1].String(), args[2].String()
	revision := e.currentEditor.Revision()
	if isSpecialWebUIObjectID(id) {
		path, err := e.compositePath(id)
		if err != nil {
			return nil, err
		}
		if err := e.currentEditor.ArrangeTargets(page, []ofdgo.ObjectPath{path}, false, direction); err != nil {
			return nil, err
		}
	} else if err := e.currentEditor.AlignObject(page, id, direction); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// transformObject 等比缩放后平移对象
// 入参: args 页码、对象标识、位移和缩放比例
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	dx, dy, err := e.pageTransformFromViewport(page, args[2].Float(), args[3].Float(), args[4].Float())
	if err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.TransformObject(page, id, dx, dy, args[4].Float()); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// reshapeObject 调整基本图形的尺寸或直线端点，保留绘制样式
// 入参: args 页码、对象标识和页面几何范围
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) reshapeObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page, id := args[0].Int(), args[1].String()
	object, err := e.currentEditor.Object(page, id)
	if err != nil {
		return nil, err
	}
	if object.Type != "PathObject" || object.PathObject == nil {
		return nil, fmt.Errorf("object is not a path")
	}
	box := ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()}
	var reshaped ofdgo.PathObject
	if len(args) > 6 && args[6].Bool() {
		reshaped, err = object.PathObject.ReshapeFrame(box)
	} else {
		box, err = e.pageBoxFromViewport(page, box)
		if err == nil {
			reshaped, err = object.PathObject.Reshape(box)
		}
	}
	if err != nil {
		return nil, err
	}
	object.PathObject = &reshaped
	revision := e.currentEditor.Revision()
	if err := e.currentEditor.UpdateObject(page, id, object); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// reshapeLine 修改直线端点与箭头类型，复用库层样式保留逻辑
// 入参: args 页码、对象标识、页面端点及箭头类型
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) reshapeLine(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page, id := args[0].Int(), args[1].String()
		object, err := e.currentEditor.Object(page, id)
		if err != nil {
			return err
		}
		if object.Type != "PathObject" || object.PathObject == nil {
			return fmt.Errorf("object is not a path")
		}
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		reshaped, err := object.PathObject.ReshapeLine(ofdgo.ShapeKind(args[6].String()), box)
		if err != nil {
			return err
		}
		object.PathObject = &reshaped
		return e.currentEditor.UpdateObject(page, id, object)
	})
}

// copyObjects 复制选区到同页、指定目标页或指定父容器并返回新对象标识，不修改用户剪贴板
// 入参: args 源页码、对象标识列表、横纵位移及可选目标页码与目标父容器路径
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) copyObjects(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing copy objects arguments")
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if args[0].Type() != platformTypeNumber {
		return nil, fmt.Errorf("invalid source page index")
	}
	srcFloat := args[0].Float()
	if math.IsNaN(srcFloat) || math.IsInf(srcFloat, 0) || math.Trunc(srcFloat) != srcFloat {
		return nil, fmt.Errorf("invalid source page index")
	}
	sourcePage := int(srcFloat)
	targetPage := sourcePage
	if len(args) > 4 && !isNilValue(args[4]) {
		if args[4].Type() != platformTypeNumber {
			return nil, fmt.Errorf("invalid target page index")
		}
		dstFloat := args[4].Float()
		if math.IsNaN(dstFloat) || math.IsInf(dstFloat, 0) || math.Trunc(dstFloat) != dstFloat {
			return nil, fmt.Errorf("invalid target page index")
		}
		targetPage = int(dstFloat)
	}
	if targetPage < 0 || targetPage >= e.currentEditor.PageCount() {
		return nil, fmt.Errorf("target page %d out of range", targetPage)
	}
	targetParent := ""
	if len(args) > 5 && !isNilValue(args[5]) {
		if args[5].Type() != platformTypeString {
			return nil, fmt.Errorf("invalid target parent path")
		}
		targetParent = strings.TrimSpace(args[5].String())
	}
	dx, dy := args[2].Float(), args[3].Float()
	if math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return nil, fmt.Errorf("invalid copy offset")
	}
	ids := e.stringsFromJS(args[1])
	if targetParent != "" {
		if sourcePage < 0 || sourcePage >= e.currentEditor.PageCount() {
			return nil, fmt.Errorf("source page %d out of range", sourcePage)
		}
		parent, err := e.compositePath(targetParent)
		if err != nil {
			return nil, err
		}
		var created []string
		result, err := e.changeAtomicObjects(func() error {
			if len(ids) == 0 {
				return nil
			}
			clipboard, err := e.captureEditorSelection(sourcePage, ids)
			if err != nil {
				return err
			}
			dstBox, err := e.editorPageBox(targetPage)
			if err != nil {
				return err
			}
			indexes, err := e.currentEditor.PasteSelectionToComposite(targetPage, parent, clipboard.selection, dx+dstBox.X-clipboard.originX, dy+dstBox.Y-clipboard.originY)
			if err != nil {
				return err
			}
			for _, idx := range indexes {
				created = append(created, fmt.Sprintf("%s/%d", targetParent, idx))
			}
			return nil
		})
		if err != nil || len(created) == 0 {
			return result, err
		}
		return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: created}, nil
	}
	hasSpecial := false
	for _, id := range ids {
		if strings.Contains(id, "/") || strings.HasPrefix(id, "template:") || strings.HasPrefix(id, "annotation:") || strings.HasPrefix(id, "signature:") {
			hasSpecial = true
			break
		}
	}
	if !hasSpecial {
		objects, err := e.currentEditor.Objects(sourcePage, ids)
		if err != nil {
			return nil, err
		}
		return e.copyEditorObjects(targetPage, objects, dx, dy)
	}
	if targetPage == sourcePage && len(ids) > 0 {
		sameScope := true
		scope := ""
		for i, id := range ids {
			sep := strings.LastIndex(id, "/")
			if sep <= 0 {
				sameScope = false
				break
			}
			parent := id[:sep]
			if i == 0 {
				scope = parent
			} else if parent != scope {
				sameScope = false
				break
			}
		}
		if sameScope && scope != "" {
			var selected []int
			result, err := e.changeObjects(func() error {
				path, err := e.compositePath(scope)
				if err != nil {
					return err
				}
				indexes, err := e.compositeIndexes(scope, ids)
				if err != nil {
					return err
				}
				selected, err = e.currentEditor.CopyCompositeObjects(sourcePage, path, indexes, dx, dy)
				return err
			})
			if err != nil {
				return nil, err
			}
			if len(selected) == 0 {
				return result, nil
			}
			doc := editorSelectionInfo{editorInfo: result.(editorInfo)}
			for _, idx := range selected {
				doc.SelectedIDs = append(doc.SelectedIDs, fmt.Sprintf("%s/%d", scope, idx))
			}
			return doc, nil
		}
	}
	if targetPage == sourcePage {
		allSig := len(ids) > 0
		for _, id := range ids {
			if !strings.HasPrefix(id, "signature:") {
				allSig = false
				break
			}
		}
		if allSig {
			sigPaths := make([]ofdgo.ObjectPath, len(ids))
			for i, id := range ids {
				p, err := parseSignatureStampPath(id)
				if err != nil {
					return nil, err
				}
				sigPaths[i] = p
			}
			var created []string
			result, err := e.changeAtomicObjects(func() error {
				copied, err := e.currentEditor.CopySignatureStamps(sourcePage, sigPaths, dx, dy)
				if err != nil {
					return err
				}
				for _, p := range copied {
					created = append(created, formatSignatureStampID(p))
				}
				return nil
			})
			if err != nil || len(created) == 0 {
				return result, err
			}
			return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: created}, nil
		}
		var created []string
		result, err := e.changeAtomicObjects(func() error {
			paths, err := e.editorTargetPaths(ids)
			if err != nil {
				return err
			}
			created, err = e.currentEditor.CopyTargets(sourcePage, paths, dx, dy)
			return err
		})
		if err != nil || len(created) == 0 {
			return result, err
		}
		return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: created}, nil
	}
	var regularIDs []string
	var signaturePaths []ofdgo.ObjectPath
	for _, id := range ids {
		if strings.HasPrefix(id, "signature:") {
			p, err := parseSignatureStampPath(id)
			if err != nil {
				return nil, err
			}
			signaturePaths = append(signaturePaths, p)
		} else {
			regularIDs = append(regularIDs, id)
		}
	}
	var created []string
	result, err := e.changeAtomicObjects(func() error {
		if len(regularIDs) > 0 {
			clipboard, err := e.captureEditorSelection(sourcePage, regularIDs)
			if err != nil {
				return err
			}
			pasted, err := e.pasteEditorSelection(targetPage, clipboard, dx, dy)
			if err != nil {
				return err
			}
			created = append(created, pasted...)
		}
		if len(signaturePaths) > 0 {
			srcBox, err := e.editorPageBox(sourcePage)
			if err != nil {
				return err
			}
			dstBox, err := e.editorPageBox(targetPage)
			if err != nil {
				return err
			}
			copied, err := e.currentEditor.CopySignatureStampsToPage(sourcePage, signaturePaths, targetPage, dx+dstBox.X-srcBox.X, dy+dstBox.Y-srcBox.Y)
			if err != nil {
				return err
			}
			for _, p := range copied {
				created = append(created, formatSignatureStampID(p))
			}
		}
		return nil
	})
	if err != nil || len(created) == 0 {
		return result, err
	}
	return editorSelectionInfo{editorInfo: result.(editorInfo), SelectedIDs: created}, nil
}

// captureObjects 保存独立选区快照，不修改文档或历史
// 入参: args 页面索引、对象路径数组和剪贴板标识
// 返回: any 捕获结果, error 错误信息
func (e *businessEngine) captureObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	clipboard, err := e.captureEditorSelection(args[0].Int(), e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	clipboard.token = args[2].String()
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	packet, err := e.currentEditor.PrepareTargets(e.operationContext(), args[0].Int(), paths, true)
	if err != nil {
		return nil, err
	}
	e.clearPortableObjects()
	e.copiedObjects = clipboard
	e.portableObjects = &editorClipboard{token: clipboard.token, packet: packet}
	return successResult(nil), nil
}

// exportObjects 按需压缩已准备的独立选区，切换文档或版本不影响结果
// 入参: args 剪贴板标识
// 返回: any 可跨文档导入的选区包, error 标识或写入错误
func (e *businessEngine) exportObjects(args []platformValue) (any, error) {
	clipboard := e.portableObjects
	if clipboard == nil || clipboard.token != args[0].String() {
		return nil, fmt.Errorf("object clipboard is no longer available")
	}
	var output bytes.Buffer
	if _, err := clipboard.packet.WriteToWithOptions(e.operationContext(), &output, ofdgo.WriteOptions{}); err != nil {
		return nil, err
	}
	e.clearPortableObjects()
	return successResult(map[string]any{"bytes": bytesToJS(output.Bytes())}), nil
}

// discardObjects 释放被新剪贴板替代的选区，不影响后续捕获
// 入参: args 剪贴板标识
// 返回: any 清理结果, error 始终为nil
func (e *businessEngine) discardObjects(args []platformValue) (any, error) {
	token := args[0].String()
	if e.portableObjects != nil && e.portableObjects.token == token {
		e.clearPortableObjects()
	}
	if e.copiedObjects != nil && e.copiedObjects.token == token {
		e.copiedObjects = nil
	}
	return successResult(nil), nil
}

// exportSelection 将当前页选中的对象直接导出为独立单页OFD字节，支持编辑态与只读态且不污染剪贴板或文档历史
// 入参: args 页面索引、对象路径数组及可选明文允许开关
// 返回: any 单页OFD字节数据, error 路径或写入错误
func (e *businessEngine) exportSelection(args []platformValue) (any, error) {
	page := args[0].Int()
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	allowDecrypted := len(args) > 2 && optionalBool(args[2])
	ctx := e.operationContext()
	var out bytes.Buffer
	err = e.withReadOnlyEditor(ctx, func(editor *ofdgo.Editor) error {
		_, writeErr := editor.WriteTargetsTo(ctx, &out, page, paths, allowDecrypted)
		return writeErr
	})
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"bytes": bytesToJS(out.Bytes())}), nil
}

// pasteObjects 将当前文档的对象快照粘贴到目标页或指定复合容器内部
// 入参: args 目标页、剪贴板标识、横纵位移及可选父复合路径
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) pasteObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.copiedObjects == nil || e.copiedObjects.token != args[1].String() {
		return nil, fmt.Errorf("object clipboard is no longer available")
	}
	page := args[0].Int()
	dx, dy := args[2].Float(), args[3].Float()
	parentKey := ""
	if len(args) > 4 {
		parentKey = optionalString(args[4])
	}
	var ids []string
	var err error
	if parentKey != "" {
		var parent ofdgo.ObjectPath
		parent, err = e.compositePath(parentKey)
		if err != nil {
			return nil, err
		}
		box, boxErr := e.editorPageBox(page)
		if boxErr != nil {
			return nil, boxErr
		}
		var indexes []int
		indexes, err = e.currentEditor.PasteSelectionToComposite(page, parent, e.copiedObjects.selection, dx+box.X-e.copiedObjects.originX, dy+box.Y-e.copiedObjects.originY)
		for _, idx := range indexes {
			ids = append(ids, fmt.Sprintf("%s/%d", parentKey, idx))
		}
	} else {
		ids, err = e.pasteEditorSelection(page, e.copiedObjects, dx, dy)
	}
	if err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, ids}, err
}

// importObjects 将独立选区包导入当前文档，来源标签无需保持打开
// 入参: args 目标页、选区包和横纵位移
// 返回: any 文档信息及新选区, error 读取或导入错误
func (e *businessEngine) importObjects(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	data, err := e.bytesFromJS(args[1])
	if err != nil {
		return nil, err
	}
	input, err := ofdgo.NewInput(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	defer input.Close()
	reader, err := ofdgo.NewReaderContext(e.operationContext(), input, ofdgo.WithCompatibility(e.compatibility))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	targetPage := args[0].Int()
	dstBox, err := e.editorPageBox(targetPage)
	if err != nil {
		return nil, err
	}
	dx, dy := args[2].Float(), args[3].Float()
	ctx := e.operationContext()
	if srcPage, srcErr := reader.PageContentByIndexContext(ctx, 0); srcErr == nil {
		if srcBox, boxErr := ofdgo.NewRenderer(reader).PageBoxContext(ctx, srcPage); boxErr == nil {
			dx += dstBox.X - srcBox.X
			dy += dstBox.Y - srcBox.Y
		}
	}
	objects, annotations, err := e.currentEditor.ImportSelectionContext(ctx, reader, targetPage, ofdgo.ObjectImportOptions{DX: dx, DY: dy, AllowDecrypted: true})
	if err != nil {
		return nil, err
	}
	for _, id := range annotations {
		objects = append(objects, "annotation:"+id)
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, objects}, err
}

// copyEditorObjects 复制快照并更新预览，返回新对象标识
// 入参: page 目标页, objects 对象快照, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) copyEditorObjects(page int, objects []ofdgo.GraphicObject, dx, dy float64) (any, error) {
	ids, err := e.currentEditor.CopyObjects(page, objects, dx, dy)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return e.editorSummary(), nil
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, ids}, err
}

// groupObjects 组合或解组并返回新的选区，复用单次历史提交
// 入参: args 页面索引、对象标识列表和是否解组
// 返回: any 文档及选区, error 错误信息
func (e *businessEngine) groupObjects(args []platformValue) (any, error) {
	var ids []string
	info, err := e.changeObjects(func() error {
		page, selected := args[0].Int(), e.stringsFromJS(args[1])
		var err error
		if args[2].Bool() {
			if len(selected) != 1 {
				return fmt.Errorf("ungrouping requires one object")
			}
			ids, err = e.currentEditor.UngroupObject(page, selected[0])
		} else {
			var id string
			id, err = e.currentEditor.GroupObjects(page, selected)
			ids = []string{id}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return editorSelectionInfo{info.(editorInfo), ids}, nil
}

// orderObjects 调整选区的绘制顺序
// 入参: args 页码、对象标识列表和层级动作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) orderObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.OrderObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// distributionAxes 获取画布选区可用的等间距分布方向
// 入参: args 页面索引和画布对象标识数组
// 返回: any 可用方向, error 路径或度量错误
func (e *businessEngine) distributionAxes(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
	if err != nil {
		return nil, err
	}
	return e.currentEditor.DistributionAxes(args[0].Int(), paths)
}

// distributeObjects 按指定轴等距分布选区
// 入参: args 页面索引、对象标识数组和分布轴
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) distributeObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		return e.currentEditor.ArrangeTargets(args[0].Int(), paths, true, args[2].String())
	})
}

// deleteObject 删除创作画布中选中的对象
// 入参: args 页码和对象标识
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) deleteObject(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if err := e.currentEditor.DeleteObject(args[0].Int(), args[1].String()); err != nil {
		return nil, err
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// changePage 管理创作文档的页面
// 入参: args 操作、页面索引及尺寸或目标索引
// 返回: any 文档信息和目标页面, error 错误信息
func (e *businessEngine) changePage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	index := args[1].Int()
	revision := e.currentEditor.Revision()
	action := args[0].String()
	runAction := func() error {
		switch action {
		case "add":
			var addErr error
			index, addErr = e.currentEditor.AddPage(args[2].Float(), args[3].Float())
			return addErr
		case "copy":
			copies, copyErr := e.currentEditor.CopyPagesContext(e.operationContext(), []int{index})
			if copyErr == nil && len(copies) > 0 {
				index = copies[0]
			}
			return copyErr
		case "delete":
			if e.currentEditor.PageCount() == 1 {
				return fmt.Errorf("the document must contain at least one page")
			}
			if delErr := e.currentEditor.DeletePage(index); delErr != nil {
				return delErr
			}
			index = min(index, e.currentEditor.PageCount()-1)
			return nil
		case "move":
			target := args[2].Int()
			if moveErr := e.currentEditor.MovePage(index, target); moveErr != nil {
				return moveErr
			}
			index = target
			return nil
		case "resize":
			return e.currentEditor.ResizePage(index, args[2].Float(), args[3].Float())
		case "rotate":
			return e.currentEditor.RotatePage(index, args[2].Int())
		case "crop":
			return e.currentEditor.CropPagesByMargins([]int{index}, args[2].Float(), args[3].Float(), args[4].Float(), args[5].Float())
		case "cropBox":
			box, boxErr := cropBoxFromJS(args[2:])
			if boxErr != nil {
				return boxErr
			}
			return e.currentEditor.CropPages([]int{index}, box)
		default:
			return fmt.Errorf("unsupported page action %q", action)
		}
	}
	err := e.runWithHeaderFooterRefresh(e.operationContext(), e.currentEditor, runAction)
	if err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision {
		return editorPageInfo{e.editorSummary(), index}, nil
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	if err != nil {
		return nil, err
	}
	return editorPageInfo{info, index}, nil
}

// batchPages 按页码范围批量复制、删除、移动或调整页面尺寸
// 入参: args 操作、页码表达式及插入位置或宽高
// 返回: any 文档信息及目标页, error 错误信息
func (e *businessEngine) batchPages(args []platformValue) (any, error) {
	index := 0
	info, err := e.changeObjects(func() error {
		indexes, err := ofdgo.ParsePageRange(args[1].String(), e.currentEditor.PageCount())
		if err != nil {
			return err
		}
		var opErr error
		switch args[0].String() {
		case "copy":
			copies, err := e.currentEditor.CopyPagesContext(e.operationContext(), indexes)
			if err == nil && len(copies) > 0 {
				index = copies[0]
			}
			opErr = err
		case "delete":
			if len(indexes) == e.currentEditor.PageCount() {
				return fmt.Errorf("the document must contain at least one page")
			}
			if err := e.currentEditor.DeletePages(indexes); err != nil {
				return err
			}
			index = min(indexes[0], e.currentEditor.PageCount()-1)
		case "move":
			at := args[2].Int()
			if at < 0 || at > e.currentEditor.PageCount() {
				return fmt.Errorf("page index %d out of range", at)
			}
			index = at
			for _, selected := range indexes {
				if selected < at {
					index--
				}
			}
			opErr = e.currentEditor.MovePages(indexes, index)
		case "resize":
			index = indexes[0]
			opErr = e.currentEditor.ResizePages(indexes, args[2].Float(), args[3].Float())
		case "rotate":
			index = indexes[0]
			opErr = e.currentEditor.RotatePages(indexes, args[2].Int())
		case "crop":
			index = indexes[0]
			opErr = e.currentEditor.CropPagesByMargins(indexes, args[2].Float(), args[3].Float(), args[4].Float(), args[5].Float())
		case "cropBox":
			box, boxErr := cropBoxFromJS(args[2:])
			if boxErr != nil {
				return boxErr
			}
			index = indexes[0]
			opErr = e.currentEditor.CropPages(indexes, box)
		case "configure":
			if len(args) < 3 || isNilValue(args[2]) || args[2].Type() != platformTypeObject {
				return fmt.Errorf("missing page configure options")
			}
			cfg := args[2]
			index = indexes[0]
			wVal, hVal := cfg.Get("width"), cfg.Get("height")
			if !isNilValue(wVal) || !isNilValue(hVal) {
				if wVal.Type() != platformTypeNumber || hVal.Type() != platformTypeNumber {
					return fmt.Errorf("invalid page size")
				}
				if err := e.currentEditor.ResizePages(indexes, wVal.Float(), hVal.Float()); err != nil {
					return err
				}
			}
			if angleVal := cfg.Get("angle"); !isNilValue(angleVal) {
				if angleVal.Type() != platformTypeNumber {
					return fmt.Errorf("invalid page rotation angle")
				}
				if angle := angleVal.Int(); angle != 0 {
					if err := e.currentEditor.RotatePages(indexes, angle); err != nil {
						return err
					}
				}
			}
			if marginsVal := cfg.Get("margins"); !isNilValue(marginsVal) {
				if marginsVal.Type() != platformTypeObject {
					return fmt.Errorf("invalid page margins")
				}
				top, right, bottom, left := 0.0, 0.0, 0.0, 0.0
				if v := marginsVal.Get("top"); v.Type() == platformTypeNumber {
					top = v.Float()
				}
				if v := marginsVal.Get("right"); v.Type() == platformTypeNumber {
					right = v.Float()
				}
				if v := marginsVal.Get("bottom"); v.Type() == platformTypeNumber {
					bottom = v.Float()
				}
				if v := marginsVal.Get("left"); v.Type() == platformTypeNumber {
					left = v.Float()
				}
				if top != 0 || right != 0 || bottom != 0 || left != 0 {
					if err := e.currentEditor.CropPagesByMargins(indexes, top, right, bottom, left); err != nil {
						return err
					}
				}
			}
			if cropBoxVal := cfg.Get("cropBox"); !isNilValue(cropBoxVal) {
				box, boxErr := cropBoxFromJS([]platformValue{cropBoxVal})
				if boxErr != nil {
					return boxErr
				}
				if err := e.currentEditor.CropPages(indexes, box); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("unsupported page action %q", args[0].String())
		}
		if opErr != nil {
			return opErr
		}
		return e.currentEditor.RefreshHeaderFooter(e.operationContext())
	})
	if err != nil {
		return nil, err
	}
	return editorPageInfo{info.(editorInfo), index}, nil
}

// indexesFromJS 读取整数索引列表
// 入参: value JavaScript数组
// 返回: []int 索引列表
func (e *businessEngine) indexesFromJS(value platformValue) []int {
	if isNilValue(value) {
		return nil
	}
	indexes := make([]int, value.Length())
	for i := range indexes {
		indexes[i] = value.Index(i).Int()
	}
	return indexes
}

// moveOutline 调整目录顺序或层级
// 入参: args 源路径、目标父路径及插入索引
// 返回: any 文档及新路径, error 错误信息
func (e *businessEngine) moveOutline(args []platformValue) (any, error) {
	var path []int
	info, err := e.changeObjects(func() error {
		var err error
		path, err = e.currentEditor.MoveOutline(e.indexesFromJS(args[0]), e.indexesFromJS(args[1]), args[2].Int())
		return err
	})
	if err != nil {
		return nil, err
	}
	return editorOutlineInfo{info.(editorInfo), path}, nil
}

// capturedStyleSummary 构造返回给前端的样式快照摘要
// 入参: snap 库层样式快照
// 返回: capturedStyleInfo 前端可用的样式摘要
func (e *businessEngine) capturedStyleSummary(snap ofdgo.StyleSnapshot) capturedStyleInfo {
	info := capturedStyleInfo{Kind: string(snap.Kind)}
	var ts *ofdgo.TextStyleSnapshot
	if snap.Text != nil {
		ts = snap.Text
	} else if snap.TableCell != nil {
		ts = &snap.TableCell.Text
	}
	if ts != nil && (ts.Format.Font != "" || ts.Format.Size > 0) {
		info.CharOnly = ts.CharOnly
		textInfo := &capturedTextInfo{
			Font:       ts.Format.Font,
			Size:       ts.Format.Size,
			Color:      e.richTextColorHex(ts.Format.Color),
			Bold:       ts.Format.Bold,
			Italic:     ts.Format.Italic,
			Underline:  ts.Format.Underline,
			Strikeout:  ts.Format.Strikeout,
			Shadow:     ts.Format.Shadow,
			Background: "",
		}
		if ts.Format.Background != "" {
			textInfo.Background = e.richTextColorHex(ts.Format.Background)
		}
		if ts.HasLayout && !ts.CharOnly {
			textInfo.HasLayout = true
			align := ts.Paragraph.Align
			if align == "" {
				align = ts.Layout.Align
			}
			textInfo.Align = align
			if ts.Paragraph.LineHeight != nil {
				textInfo.LineHeight = *ts.Paragraph.LineHeight
			} else {
				textInfo.LineHeight = ts.Layout.LineHeight
			}
			if ts.Paragraph.LetterSpacing != nil {
				textInfo.LetterSpacing = *ts.Paragraph.LetterSpacing
			} else {
				textInfo.LetterSpacing = ts.Layout.LetterSpacing
			}
			if ts.Paragraph.LeftIndent != nil {
				textInfo.LeftIndent = *ts.Paragraph.LeftIndent
			} else {
				textInfo.LeftIndent = ts.Layout.LeftIndent
			}
			if ts.Paragraph.RightIndent != nil {
				textInfo.RightIndent = *ts.Paragraph.RightIndent
			} else {
				textInfo.RightIndent = ts.Layout.RightIndent
			}
			if ts.Paragraph.FirstLineIndent != nil {
				textInfo.FirstLineIndent = *ts.Paragraph.FirstLineIndent
			} else {
				textInfo.FirstLineIndent = ts.Layout.FirstLineIndent
			}
			textInfo.Wrap = ts.Layout.Wrap
		}
		info.Text = textInfo
	}
	return info
}

// captureStyle 捕获页面对象或表格单元格的完整样式快照，不改写文档
// 入参: args 页面索引、对象标识、可选父容器范围及可选表格选区JSON
// 返回: any 前端可用的样式摘要, error 错误信息
func (e *businessEngine) captureStyle(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("missing style source arguments")
	}
	page := args[0].Int()
	id := args[1].String()
	var path ofdgo.ObjectPath
	var err error
	if len(args) > 2 {
		if key := optionalString(args[2]); key != "" {
			parent, err := e.compositePath(key)
			if err != nil {
				return nil, err
			}
			indexes, err := e.compositeIndexes(key, []string{id})
			if err != nil {
				return nil, err
			}
			path = ofdgo.ObjectPath{ID: parent.ID, Template: parent.Template, Annotation: parent.Annotation, Children: append(slices.Clone(parent.Children), indexes[0])}
		}
	}
	if path.ID == "" && path.Template == "" && path.Annotation == "" && path.Signature == "" {
		path, err = e.compositePath(id)
		if err != nil {
			return nil, err
		}
	}
	var cellRange *ofdgo.TableCellRange
	if len(args) > 3 {
		if raw := strings.TrimSpace(optionalString(args[3])); raw != "" {
			var parsed ofdgo.TableCellRange
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, err
			}
			cellRange = &parsed
		}
	}
	snap, err := e.currentEditor.CaptureStyle(page, path, cellRange)
	if err != nil {
		return nil, err
	}
	e.copiedStyle, e.copiedStyleFont = &snap, nil
	return e.capturedStyleSummary(snap), nil
}

// captureTextStyle 从内联文字编辑态的字符与段落格式捕获样式快照，临时字体延迟至实际应用事务中注册以保持只读无副作用
// 入参: args 页面索引、格式JSON、可选段落布局JSON、可选仅字符标记及可选临时字体字节
// 返回: any 前端可用的样式摘要, error 错误信息
func (e *businessEngine) captureTextStyle(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("missing text style arguments")
	}
	page := args[0].Int()
	var format ofdgo.TextFormat
	if err := json.Unmarshal([]byte(args[1].String()), &format); err != nil {
		return nil, err
	}
	colorVal, err := parseBrowserRGB(format.Color)
	if err != nil {
		return nil, err
	}
	format.Color = colorVal
	bgVal, err := parseBrowserRGB(format.Background)
	if err != nil {
		return nil, err
	}
	format.Background = bgVal
	var pendingFont []byte
	if len(args) > 4 && !isNilValue(args[4]) {
		fontData, err := e.bytesFromJS(args[4])
		if err != nil {
			return nil, err
		}
		if len(fontData) > 0 {
			pendingFont = bytes.Clone(fontData)
		}
	}
	var layout *ofdgo.TextLayout
	if len(args) > 2 {
		if raw := strings.TrimSpace(optionalString(args[2])); raw != "" {
			var parsed ofdgo.TextLayout
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, err
			}
			layout = &parsed
		}
	}
	charOnly := len(args) > 3 && args[3].Type() == platformTypeBoolean && args[3].Bool()
	deferredFont := len(pendingFont) > 0 && format.Font == ""
	if deferredFont {
		format.Font = "pending"
	}
	snap, err := e.currentEditor.CaptureTextStyle(page, format, layout, nil, charOnly)
	if err != nil {
		return nil, err
	}
	if deferredFont {
		if snap.Text != nil {
			snap.Text.Format.Font = ""
			if snap.Text.Graphic != nil && snap.Text.Graphic.TextObject != nil {
				snap.Text.Graphic.TextObject.Font = ""
			}
		}
		if snap.Graphic != nil && snap.Graphic.TextObject != nil {
			snap.Graphic.TextObject.Font = ""
		}
	}
	e.copiedStyle, e.copiedStyleFont = &snap, pendingFont
	return e.capturedStyleSummary(snap), nil
}

// applyCopiedStyle 在编辑事务内按需注册延迟字体并将已捕获样式快照应用到目标路径集合
// 入参: page 页面索引, paths 目标对象路径列表, cellRange 可选表格单元格选区
// 返回: int 实际应用对象数, error 样式应用或字体注册错误
func (e *businessEngine) applyCopiedStyle(page int, paths []ofdgo.ObjectPath, cellRange *ofdgo.TableCellRange) (int, error) {
	if e.copiedStyle == nil {
		return 0, fmt.Errorf("style clipboard is empty")
	}
	snap := *e.copiedStyle
	if len(e.copiedStyleFont) > 0 && snap.Text != nil {
		fontID, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: e.copiedStyleFont}, 0)
		if err != nil {
			return 0, err
		}
		textCopy := *snap.Text
		textCopy.Format.Font = fontID
		if textCopy.Graphic != nil && textCopy.Graphic.TextObject != nil {
			graphicCopy := *textCopy.Graphic
			textObjCopy := *textCopy.Graphic.TextObject
			textObjCopy.Font = fontID
			graphicCopy.TextObject = &textObjCopy
			textCopy.Graphic = &graphicCopy
			snap.Graphic = &graphicCopy
		}
		snap.Text = &textCopy
	}
	return e.currentEditor.ApplyStyle(page, paths, snap, cellRange)
}

// pasteStyle 将保存的样式快照应用到目标对象选区或表格单元格范围
// 入参: args 页面索引、对象标识或标识列表及可选表格选区JSON
// 返回: any 带应用计数的文档信息, error 错误信息
func (e *businessEngine) pasteStyle(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("missing style target arguments")
	}
	page := args[0].Int()
	var ids []string
	if args[1].Type() == platformTypeString {
		ids = []string{args[1].String()}
	} else {
		ids = e.stringsFromJS(args[1])
	}
	var cellRange *ofdgo.TableCellRange
	if len(args) > 2 {
		if raw := strings.TrimSpace(optionalString(args[2])); raw != "" {
			var parsed ofdgo.TableCellRange
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, err
			}
			cellRange = &parsed
		}
	}
	applied := 0
	result, err := e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		applied, err = e.applyCopiedStyle(page, paths, cellRange)
		return err
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorStyleInfo{editorInfo: info, Applied: applied}, nil
}

// resizeObjects 设置选区位置及尺寸
// 入参: args 页面索引、对象标识、横纵坐标及宽高
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) resizeObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		return e.currentEditor.ResizeObjects(page, e.stringsFromJS(args[1]), box)
	})
}

// changeOutline 新增、修改、删除、整树替换或清空层级目录
// 入参: args 操作（add/update/delete/replace/clear）、层级索引、标题或目录树JSON及目标页面索引
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeOutline(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("missing outline arguments")
	}
	action := strings.TrimSpace(optionalString(args[0]))
	path := e.indexesFromJS(args[1])
	info, err := e.changeObjects(func() error {
		switch action {
		case "add":
			if len(args) < 4 {
				return fmt.Errorf("missing outline add arguments")
			}
			var err error
			path, err = e.currentEditor.AddOutline(path, args[2].String(), args[3].Int())
			return err
		case "update":
			if len(args) < 4 {
				return fmt.Errorf("missing outline update arguments")
			}
			return e.currentEditor.UpdateOutline(path, args[2].String(), args[3].Int())
		case "delete":
			err := e.currentEditor.DeleteOutline(path)
			path = nil
			return err
		case "replace":
			if len(args) < 3 {
				return fmt.Errorf("missing outline tree payload")
			}
			var items []ofdgo.OutlineInfo
			if err := json.Unmarshal([]byte(optionalString(args[2])), &items); err != nil {
				return fmt.Errorf("invalid outline tree: %w", err)
			}
			path = nil
			return e.currentEditor.SetOutlines(items)
		case "clear":
			path = nil
			return e.currentEditor.SetOutlines(nil)
		default:
			return fmt.Errorf("unsupported outline action %q", action)
		}
	})
	if err != nil {
		return nil, err
	}
	return editorOutlineInfo{info.(editorInfo), path}, nil
}

// parseObjectAppearance 解析高级外观样式对象，支持渐变、图案、图片边框、点击链接与基础样式
// 入参: value 前端样式对象
// 返回: ofdgo.ObjectAppearance 外观增量, error 解析错误
func (e *businessEngine) parseObjectAppearance(value platformValue) (ofdgo.ObjectAppearance, error) {
	style := e.objectStyle(value)
	linkField := value.Get("link")
	var link *ofdgo.AnnotationLink
	if !isNilValue(linkField) {
		if err := json.Unmarshal([]byte(linkField.String()), &link); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	var border *ofdgo.ImageBorderStyle
	if field := value.Get("borderStyle"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &border); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	appearance := ofdgo.ObjectAppearance{SetLink: !linkField.IsUndefined(), Link: link, Border: border}
	for i, key := range []string{"fillPatternStyle", "strokePatternStyle"} {
		if field := value.Get(key); !isNilValue(field) {
			var pattern ofdgo.PatternStyle
			if err := json.Unmarshal([]byte(field.String()), &pattern); err != nil {
				return ofdgo.ObjectAppearance{}, err
			}
			if i == 0 {
				appearance.FillPattern = &pattern
			} else {
				appearance.StrokePattern = &pattern
			}
		}
	}
	if field := value.Get("fillPaint"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &style.FillColor); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	if field := value.Get("strokePaint"); !isNilValue(field) {
		if err := json.Unmarshal([]byte(field.String()), &style.StrokeColor); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	appearance.Style = style
	return appearance, nil
}

// prepareObjectAppearance 转换外观中的视口链接坐标与浏览器颜色值以适配当前文档
// 入参: appearance 外观增量指针
// 返回: error 颜色转换错误
func (e *businessEngine) prepareObjectAppearance(appearance *ofdgo.ObjectAppearance) error {
	if appearance.Link != nil && appearance.Link.Dest != nil {
		*appearance.Link.Dest = e.pageDestFromViewport(*appearance.Link.Dest)
	}
	if appearance.Border != nil {
		if err := e.resolveStylePaint((*ofdgo.FillColor)(appearance.Border.Color)); err != nil {
			return err
		}
	}
	for _, paint := range []*ofdgo.FillColor{appearance.Style.FillColor, (*ofdgo.FillColor)(appearance.Style.StrokeColor)} {
		if err := e.resolveStylePaint(paint); err != nil {
			return err
		}
	}
	return nil
}

// styleObjects 原子更新对象外观和图案布局
// 入参: args 页面索引、对象标识数组及样式，省略字段保持原值
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) styleObjects(args []platformValue) (any, error) {
	appearance, err := e.parseObjectAppearance(args[2])
	if err != nil {
		return nil, err
	}
	return e.changeObjects(func() error {
		if err := e.prepareObjectAppearance(&appearance); err != nil {
			return err
		}
		return e.currentEditor.ApplyAppearance(args[0].Int(), e.stringsFromJS(args[1]), appearance)
	})
}

// resolveStylePaint 将渐变色标中的浏览器色值转换为文档颜色空间
// 入参: paint 颜色数据
// 返回: error 错误信息
func (e *businessEngine) resolveStylePaint(paint *ofdgo.FillColor) error {
	if paint == nil {
		return nil
	}
	if strings.HasPrefix(paint.Value, "#") {
		return e.setEditorColor(paint, paint.Value)
	}
	var segments []ofdgo.ShdSegment
	if paint.AxialShd != nil {
		segments = paint.AxialShd.Segment
	} else if paint.RadialShd != nil {
		segments = paint.RadialShd.Segment
	}
	for i := range segments {
		stop := &segments[i].Color
		if strings.HasPrefix(stop.Value, "#") {
			color := ofdgo.FillColor{Alpha: stop.Alpha}
			if err := e.setEditorColor(&color, stop.Value); err != nil {
				return err
			}
			*stop = ofdgo.ShdColor{Value: color.Value, ColorSpace: color.ColorSpace, Alpha: color.Alpha}
		}
	}
	return nil
}

// editorDashPattern 将内部对象的虚线长度格式化为页面毫米
// 入参: value 对象空间虚线长度, scale 页面描边倍率
// 返回: string 页面空间虚线长度，无法解析时保留原文
func (e *businessEngine) editorDashPattern(value string, scale float64) string {
	if scale == 1 || value == "" {
		return value
	}
	fields := strings.Fields(value)
	for i, field := range fields {
		number, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(number*scale) || math.IsInf(number*scale, 0) {
			return value
		}
		fields[i] = strconv.FormatFloat(number*scale, 'f', -1, 64)
	}
	return strings.Join(fields, " ")
}

// objectStyle 读取高级面板提交的外观字段，省略字段保持原值
// 入参: value 前端样式
// 返回: ofdgo.ObjectStyle 库层样式
func (e *businessEngine) objectStyle(value platformValue) ofdgo.ObjectStyle {
	style := ofdgo.ObjectStyle{}
	if field := value.Get("fill"); !isNilValue(field) {
		v := field.Bool()
		style.Fill = &v
	}
	if field := value.Get("stroke"); !isNilValue(field) {
		v := field.Bool()
		style.Stroke = &v
	}
	if field := value.Get("alpha"); !isNilValue(field) {
		v := field.Int()
		style.Alpha = &v
	}
	if field := value.Get("dashPattern"); !isNilValue(field) {
		v := field.String()
		style.DashPattern = &v
	}
	if field := value.Get("dashOffset"); !isNilValue(field) {
		v := field.Float()
		style.DashOffset = &v
	}
	if field := value.Get("cap"); !isNilValue(field) {
		v := field.String()
		style.Cap = &v
	}
	if field := value.Get("join"); !isNilValue(field) {
		v := field.String()
		style.Join = &v
	}
	return style
}

// clearImport 释放待导入文档及托管的跨格式临时资源
func (e *businessEngine) clearImport() {
	if e.pendingImport != nil {
		_ = e.pendingImport.Close()
		e.pendingImport = nil
	}
}

// loadImport 加载待导入文件的索引，支持OFD、PDF、XPS与OpenXPS，null参数清除待处理文件
// 入参: args 文档输入或null及可选凭据
// 返回: any 文档列表、页数及签名提示, error 错误信息
func (e *businessEngine) loadImport(args []platformValue) (any, error) {
	e.clearImport()
	if len(args) == 0 || isNilValue(args[0]) {
		return nil, nil
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			input.Close()
		}
	}()
	var credentials ofdgo.Credentials
	hasCredentials := false
	if len(args) > 1 && !isNilValue(args[1]) {
		credentials, err = e.credentialsFromJS(args[1])
		if err != nil {
			return nil, err
		}
		hasCredentials = true
		defer clear(credentials.Password)
	}
	ctx := e.operationContext()
	rendererOpts := []ofdgo.RendererOption{ofdgo.WithRenderCompatibility(e.compatibility)}
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		dirs, sources := e.currentSession.Renderer.FontSources()
		if len(dirs) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			rendererOpts = append(rendererOpts, ofdgo.WithFontFS(sources...))
		}
		rendererOpts = append(rendererOpts, ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()))
	}
	importOpts := ofdgo.ExternalImportOptions{
		Compatibility:   e.compatibility,
		Runtime:         e.runtime,
		ReaderOptions:   []ofdgo.ReaderOption{ofdgo.WithCloser(input)},
		RendererOptions: rendererOpts,
	}
	if hasCredentials {
		importOpts.Credentials = &credentials
		importOpts.PasswordUTF8 = true
	}
	reader, err := ofdgo.OpenImportReader(ctx, input, importOpts)
	if err != nil {
		return nil, err
	}
	keep = true
	doc, err := reader.Doc()
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	if len(doc.Pages.Page) == 0 {
		_ = reader.Close()
		return nil, fmt.Errorf("document has no pages")
	}
	e.pendingImport = reader
	entries := make([]documentEntry, reader.DocumentCount())
	signed := doc.Signatures != ""
	for index, body := range reader.OFD().DocBody {
		entries[index] = documentEntry{Index: index, documentMeta: documentMeta{Title: body.DocInfo.Title}, Root: body.DocRoot, ID: body.DocInfo.DocID}
		signed = signed || body.Signatures != ""
	}
	return map[string]any{"pageCount": len(doc.Pages.Page), "signed": doc.Signatures != "", "documentsSigned": signed, "encrypted": reader.Encryption().Encrypted, "documents": entries, "documentCount": len(entries)}, nil
}

// importPages 插入指定来源页面并保持目标文档元数据
// 入参: args 页码表达式，空值为全部、目标零基插入位置、是否导入对应目录和可选进度回调
// 返回: any 文档信息及首个插入页, error 错误信息
func (e *businessEngine) importPages(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.pendingImport == nil {
		return nil, fmt.Errorf("no document is ready for page import")
	}
	doc, err := e.pendingImport.Doc()
	if err != nil {
		return nil, err
	}
	var indexes []int
	if value := strings.TrimSpace(args[0].String()); value != "" {
		indexes, err = ofdgo.ParsePageRange(value, len(doc.Pages.Page))
		if err != nil {
			return nil, err
		}
	} else {
		for i := range doc.Pages.Page {
			indexes = append(indexes, i)
		}
	}
	at := args[1].Int()
	options := ofdgo.PageImportOptions{Outlines: len(args) > 2 && optionalBool(args[2])}
	ctx := e.operationContext()
	progressIndex := 3
	if len(args) > 3 && args[3].Type() == platformTypeBoolean {
		options.AllowDecrypted = args[3].Bool()
		progressIndex = 4
	}
	if len(args) > progressIndex {
		operation, progress := e.newEditorOperationContext(args[progressIndex])
		defer operation.cancel()
		ctx, options.OnProgress = operation, progress
	}
	err = e.runWithHeaderFooterRefresh(ctx, e.currentEditor, func() error {
		_, opErr := e.currentEditor.ImportPagesContext(ctx, e.pendingImport, indexes, at, options)
		return opErr
	})
	if err != nil {
		return nil, err
	}
	e.clearImport()
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorPageInfo{info, at}, err
}

// importDocuments 导入指定文档及历史版本并选中首个导入文档
// 入参: args 文档序号表达式、插入位置、解密确认和可选进度回调
// 返回: any 文档信息及当前页, error 导入错误
func (e *businessEngine) importDocuments(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if e.pendingImport == nil {
		return nil, fmt.Errorf("no document is ready for document import")
	}
	if len(args) < 3 {
		return nil, fmt.Errorf("invalid document import arguments")
	}
	var indexes []int
	var err error
	if value := strings.TrimSpace(args[0].String()); value != "" {
		indexes, err = ofdgo.ParsePageRange(value, e.pendingImport.DocumentCount())
		if err != nil {
			return nil, err
		}
	}
	options := ofdgo.DocumentImportOptions{AllowDecrypted: optionalBool(args[2])}
	ctx := e.operationContext()
	if len(args) > 3 {
		operation, progress := e.newEditorOperationContext(args[3])
		defer operation.cancel()
		ctx, options.OnProgress = operation, progress
	}
	if _, err := e.currentEditor.ImportDocumentsContext(ctx, e.pendingImport, indexes, args[1].Int(), options); err != nil {
		return nil, err
	}
	e.clearImport()
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorPageInfo{info, 0}, err
}

// importImages 逐张读取图片并建页，负数位置表示新建文档
// 入参: args 文件名、选项、插入位置、标题、注解设置、读取与进度回调
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) importImages(args []platformValue) (any, error) {
	var options ofdgo.ImagePageOptions
	if err := json.Unmarshal([]byte(platformJSON(args[1])), &options); err != nil {
		return nil, err
	}
	at := args[2].Int()
	editor := e.currentEditor
	createdEditor := false
	keepEditor := false
	if at < 0 {
		editor = ofdgo.NewEditor()
		createdEditor = true
		defer func() {
			if createdEditor && !keepEditor {
				_ = editor.Close()
			}
		}()
		editor.SetRuntime(e.runtime)
		editor.SetCompatibility(e.compatibility)
		editor.Info.Title = args[3].String()
	} else if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if args[0].Length() == 0 {
		return nil, fmt.Errorf("请选择图片")
	}
	sources := make([]ofdgo.ImagePageSource, args[0].Length())
	for i := range sources {
		sources[i] = ofdgo.ImagePageSource{Name: args[0].Index(i).String(), Read: func(context.Context) ([]byte, error) {
			result, err := invokePlatform(args[5], i)
			if err != nil {
				return nil, err
			}
			if message := result.Get("error"); message.Type() == platformTypeString {
				return nil, fmt.Errorf("%s", message.String())
			}
			return e.bytesFromJS(result.Get("bytes"))
		}}
	}
	options.OnProgress = e.editorOperationProgress(args[6])
	position := max(at, 0)
	opCtx := e.operationContext()
	var err error
	if at >= 0 {
		err = e.runWithHeaderFooterRefresh(opCtx, editor, func() error {
			return editor.ImportImages(opCtx, sources, position, options)
		})
	} else {
		err = editor.ImportImages(opCtx, sources, position, options)
	}
	if err != nil {
		return nil, err
	}
	if at < 0 {
		editor.SetHistoryLimit(e.effectiveHistoryLimit())
		e.closeSaveSnapshot()
		_, _ = e.discardPrint(nil)
	}
	e.clearImport()
	info, err := e.previewEditor(editor, optionalBool(args[4]))
	if err == nil {
		keepEditor = true
		if at < 0 {
			e.clearSource()
		}
	}
	return editorPageInfo{info, position}, err
}

// imagePreview 读取图片一次并生成统一方向和密度的预览
// 入参: args 图片数据或授权文件及可选最长边像素
// 返回: any PNG预览及毫米尺寸, error 读取、解码或取消错误
func (e *businessEngine) imagePreview(args []platformValue) (any, error) {
	data, err := e.bytesFromJS(args[0])
	if err != nil {
		return nil, err
	}
	size := 64
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		if v := args[1].Int(); v > 0 {
			size = min(v, math.MaxInt32)
		}
	}
	info, outBytes, _, err := encodeInspectImage(e.operationContext(), data, size, "png", 0)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"width": info.Width, "height": info.Height, "pixelWidth": info.PixelWidth, "pixelHeight": info.PixelHeight, "bytes": bytesToJS(outBytes)}), nil
}

// inspectImage 按页面图片对象标识或文档图片资源标识一步编码目标PNG或JPEG预览及原始像素尺寸，支持阅读态与编辑态
// 入参: args 页码、对象标识、资源标识、可选最长边像素上限及可选目标格式配置
// 返回: any 图片元数据与目标格式字节, error 查找、解码、编码或取消错误
func (e *businessEngine) inspectImage(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	page := -1
	if len(args) > 0 && args[0].Type() == platformTypeNumber {
		page = args[0].Int()
	}
	objectID := ""
	if len(args) > 1 {
		objectID = strings.TrimSpace(optionalString(args[1]))
	}
	resourceID := ""
	if len(args) > 2 {
		resourceID = strings.TrimSpace(optionalString(args[2]))
	}
	maxDim := 1600
	if len(args) > 3 && args[3].Type() == platformTypeNumber {
		v := args[3].Int()
		if v == 0 {
			maxDim = math.MaxInt32
		} else if v > 0 {
			maxDim = min(v, math.MaxInt32)
		}
	}
	outFormat := "png"
	jpegQuality := 85
	minQuality := 45
	maxBytes := 0
	allowJpegFallback := false
	if len(args) > 4 && !isNilValue(args[4]) {
		switch args[4].Type() {
		case platformTypeString:
			outFormat = strings.ToLower(strings.TrimSpace(args[4].String()))
		case platformTypeObject:
			if v := args[4].Get("format"); v.Type() == platformTypeString {
				outFormat = strings.ToLower(strings.TrimSpace(v.String()))
			}
			if v := args[4].Get("jpegQuality"); v.Type() == platformTypeNumber {
				f := v.Float()
				if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > 100 {
					return nil, fmt.Errorf("invalid jpegQuality %v", f)
				}
				jpegQuality = int(f)
			}
			if v := args[4].Get("minQuality"); v.Type() == platformTypeNumber {
				f := v.Float()
				if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > 100 {
					return nil, fmt.Errorf("invalid minQuality %v", f)
				}
				minQuality = int(f)
			}
			if v := args[4].Get("maxSide"); v.Type() == platformTypeNumber {
				f := v.Float()
				if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > float64(math.MaxInt32) {
					return nil, fmt.Errorf("invalid maxSide %v", f)
				}
				if side := int(f); side < maxDim {
					maxDim = side
				}
			}
			if v := args[4].Get("maxBytes"); v.Type() == platformTypeNumber {
				f := v.Float()
				if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 1 || f > float64(math.MaxInt32) {
					return nil, fmt.Errorf("invalid maxBytes %v", f)
				}
				maxBytes = int(f)
			}
			if v := args[4].Get("allowJpegFallback"); v.Type() == platformTypeBoolean {
				allowJpegFallback = v.Bool()
			}
		}
	}
	if outFormat == "" || outFormat == "png" {
		outFormat = "png"
	} else if outFormat == "jpg" || outFormat == "jpeg" {
		outFormat = "jpg"
	} else {
		return nil, fmt.Errorf("unsupported inspect image format %s", outFormat)
	}
	var rawData []byte
	var format string
	if strings.HasPrefix(objectID, "signature:") {
		if page < 0 {
			return nil, fmt.Errorf("missing page index for signature image")
		}
		var err error
		rawData, format, _, err = e.exportSignatureImageData(ctx, page, objectID, 300)
		if err != nil {
			return nil, err
		}
		if resourceID == "" {
			resourceID = objectID
		}
	} else {
		var targetPath ofdgo.ObjectPath
		var hasTargetPath bool
		if objectID != "" {
			if strings.HasPrefix(objectID, "template:") || strings.Contains(objectID, "/") {
				parsed, pathErr := e.compositePath(objectID)
				if pathErr != nil {
					return nil, pathErr
				}
				targetPath, hasTargetPath = parsed, true
			} else if parsed, pathErr := e.compositePath(objectID); pathErr == nil {
				targetPath, hasTargetPath = parsed, true
			}
		}
		if resourceID == "" && objectID != "" {
			var err error
			resourceID, err = e.resolveObjectImageResourceID(ctx, page, objectID)
			if err != nil {
				return nil, err
			}
		}
		if resourceID == "" {
			return nil, fmt.Errorf("image resource not found")
		}
		if e.currentEditor != nil {
			var err error
			e.withEditor(func() {
				if hasTargetPath && page >= 0 && (targetPath.Template != "" || len(targetPath.Children) > 0 || targetPath.Annotation != "") {
					rawData, format, err = e.currentEditor.ImageDataAt(ctx, page, targetPath, resourceID)
				} else if page >= 0 {
					rawData, format, err = e.currentEditor.PageImageData(ctx, page, resourceID)
				} else {
					rawData, format, err = e.currentEditor.ImageData(ctx, resourceID)
				}
			})
			if err != nil {
				return nil, err
			}
		} else {
			var meta ofdgo.ImageInfo
			var stream io.ReadCloser
			var err error
			if hasTargetPath && (targetPath.Template != "" || len(targetPath.Children) > 0 || targetPath.Annotation != "") {
				meta, err = e.currentSession.Reader.ImageAt(ctx, page, targetPath, resourceID)
				if err != nil {
					return nil, err
				}
				stream, err = e.currentSession.Reader.OpenImageAt(ctx, page, targetPath, resourceID)
			} else if page >= 0 {
				meta, err = e.currentSession.Reader.ImageAt(ctx, page, ofdgo.ObjectPath{}, resourceID)
				if err != nil {
					return nil, err
				}
				stream, err = e.currentSession.Reader.OpenImageAt(ctx, page, ofdgo.ObjectPath{}, resourceID)
			} else {
				meta, err = e.currentSession.Reader.Image(ctx, resourceID)
				if err != nil {
					return nil, err
				}
				stream, err = e.currentSession.Reader.OpenImage(ctx, resourceID)
			}
			if err != nil {
				return nil, err
			}
			format = strings.ToLower(strings.TrimSpace(meta.Format))
			if format == "" {
				format = strings.TrimPrefix(strings.ToLower(path.Ext(meta.Location)), ".")
			}
			rawData, err = readAllInspectImageContext(ctx, stream)
			_ = stream.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	info, res, err := encodeInspectImageWithBudget(ctx, rawData, maxDim, outFormat, jpegQuality, minQuality, maxBytes, allowJpegFallback)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"resourceID":   resourceID,
		"format":       format,
		"mime":         res.MIME,
		"pixelWidth":   info.PixelWidth,
		"pixelHeight":  info.PixelHeight,
		"outputWidth":  res.Width,
		"outputHeight": res.Height,
		"byteLength":   len(res.Data),
		"width":        info.Width,
		"height":       info.Height,
		"bytes":        bytesToJS(res.Data),
	}
	if res.Quality > 0 {
		out["quality"] = res.Quality
	}
	if res.Compressed {
		out["compressed"] = true
	}
	return successResult(out), nil
}

// findReadOnlyTemplateImageResourceID 在只读会话中按画布模板对象路径查找对应图片资源标识
// 入参: ctx 取消Context, objectID 画布模板对象标识
// 返回: string 图片资源标识, error 解析或类型错误
func (e *businessEngine) findReadOnlyTemplateImageResourceID(ctx context.Context, objectID string) (string, error) {
	if e.currentSession == nil || e.currentSession.Reader == nil || e.currentSession.doc == nil {
		return "", fmt.Errorf("image resource not found")
	}
	targetPath, err := e.compositePath(objectID)
	if err != nil || targetPath.Template == "" || len(targetPath.Children) == 0 {
		return "", fmt.Errorf("invalid template path %q", objectID)
	}
	tplDefs := make(map[string]ofdgo.TemplatePage, len(e.currentSession.doc.CommonData.TemplatePage))
	for _, candidate := range e.currentSession.doc.CommonData.TemplatePage {
		if id := normalizeTemplateID(candidate.ID); id != "" {
			if _, exists := tplDefs[id]; !exists {
				tplDefs[id] = candidate
			}
		}
	}
	if _, ok := tplDefs[normalizeTemplateID(targetPath.Template)]; !ok {
		return "", fmt.Errorf("template %q not found", targetPath.Template)
	}
	if len(targetPath.Children) > 1 {
		editor, edErr := e.currentSession.Reader.EditorContext(ctx)
		if edErr != nil {
			return "", edErr
		}
		defer func() { _ = editor.Close() }()
		parent := ofdgo.ObjectPath{Template: targetPath.Template, Children: slices.Clone(targetPath.Children[:len(targetPath.Children)-1])}
		members, memErr := editor.CompositeObjectsAt(0, parent, []int{targetPath.Children[len(targetPath.Children)-1]})
		if memErr != nil {
			return "", memErr
		}
		if len(members) == 0 || members[0].Object.Type != "ImageObject" || members[0].Object.ImageObject == nil {
			return "", fmt.Errorf("object %q is not an image", objectID)
		}
		return strings.TrimSpace(members[0].Object.ImageObject.ResourceID), nil
	}
	flatObjs, err := e.collectTemplateFlatObjects(ctx, tplDefs, targetPath.Template, map[string]bool{})
	if err != nil {
		return "", err
	}
	memberIdx := targetPath.Children[0]
	if memberIdx < 0 || memberIdx >= len(flatObjs) {
		return "", fmt.Errorf("object %q not found", objectID)
	}
	obj := flatObjs[memberIdx].object
	if obj.Type != "ImageObject" || obj.ImageObject == nil {
		return "", fmt.Errorf("object %q is not an image", objectID)
	}
	return strings.TrimSpace(obj.ImageObject.ResourceID), nil
}

// annotateSearchTemplateObjectIDs 为命中模板页内文字的搜索结果补充可编辑画布对象标识，正文结果保持不变
// 入参: ctx 取消Context, results 搜索结果切片
func (e *businessEngine) annotateSearchTemplateObjectIDs(ctx context.Context, results []pageSearchMatch) {
	annotateSearchTemplateObjectIDsForSession(ctx, e.currentSession, e.currentEditor, e.withEditor, results)
}

// createDocument 新建单页文档
// 入参: args 标题、纸张宽高和注解设置
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) createDocument(args []platformValue) (any, error) {
	e.clearImport()
	e.closeSaveSnapshot()
	_, _ = e.discardPrint(nil)
	editor := ofdgo.NewEditor()
	keepEditor := false
	defer func() {
		if !keepEditor {
			_ = editor.Close()
		}
	}()
	editor.SetRuntime(e.runtime)
	editor.SetCompatibility(e.compatibility)
	editor.Info.Title = args[0].String()
	if _, err := editor.AddPage(args[1].Float(), args[2].Float()); err != nil {
		return nil, err
	}
	editor.SetHistoryLimit(e.effectiveHistoryLimit())
	info, err := e.previewEditor(editor, optionalBool(args[3]))
	if err == nil {
		keepEditor = true
		e.clearSource()
	}
	return info, err
}

// updateInfo 修改完整文档描述，按字段来源保留自定义内容的扩展属性
// 入参: args 文档描述JSON及文档索引，未提交字段保持原值
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) updateInfo(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) != 2 {
			return fmt.Errorf("invalid document info arguments")
		}
		index := args[1].Int()
		info, err := e.currentEditor.DocumentInfo(index)
		if err != nil {
			return err
		}
		var submitted struct {
			ofdgo.DocInfo
			CustomData []struct {
				ofdgo.CustomData
				Source *int
			}
		}
		submitted.DocInfo = info
		if err := json.Unmarshal([]byte(args[0].String()), &submitted); err != nil {
			return err
		}
		var previous []ofdgo.CustomData
		if info.CustomDatas != nil {
			previous = info.CustomDatas.CustomData
		}
		fields := make([]ofdgo.CustomData, len(submitted.CustomData))
		for i, field := range submitted.CustomData {
			if field.Source != nil {
				if *field.Source < 0 || *field.Source >= len(previous) {
					return fmt.Errorf("invalid custom data source")
				}
				fields[i] = previous[*field.Source]
			}
			fields[i].Name, fields[i].Value = field.Name, field.Value
		}
		submitted.CustomDatas = info.CustomDatas
		if submitted.CustomData != nil && !slices.Equal(previous, fields) {
			submitted.CustomDatas = &ofdgo.CustomDatas{CustomData: fields}
		}
		if slices.Equal(info.Keywords, submitted.Keywords) {
			submitted.Keywords = info.Keywords
		}
		return e.currentEditor.SetDocumentInfoContext(e.operationContext(), index, submitted.DocInfo)
	})
}

// updatePermissions 修改或清除当前文档的Permissions权限声明
// 入参: args 权限JSON字符串，空或null表示清除Permissions声明
// 返回: any 编辑状态, error 校验或更新错误
func (e *businessEngine) updatePermissions(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) > 1 {
			return fmt.Errorf("invalid document permissions arguments")
		}
		if len(args) == 0 || isNilValue(args[0]) {
			return e.currentEditor.SetPermissions(nil)
		}
		raw := strings.TrimSpace(args[0].String())
		if raw == "" || raw == "null" {
			return e.currentEditor.SetPermissions(nil)
		}
		submitted := ofdgo.DefaultPermissions()
		if err := json.Unmarshal([]byte(raw), &submitted); err != nil {
			return err
		}
		return e.currentEditor.SetPermissions(&submitted)
	})
}

// updateVPreferences 修改或清除当前文档的VPreferences视图首选项声明
// 入参: args 视图首选项JSON字符串，空或null表示清除VPreferences声明
// 返回: any 编辑状态, error 校验或更新错误
func (e *businessEngine) updateVPreferences(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		if len(args) > 1 {
			return fmt.Errorf("invalid document view preferences arguments")
		}
		if len(args) == 0 || isNilValue(args[0]) {
			return e.currentEditor.SetVPreferences(nil)
		}
		raw := strings.TrimSpace(args[0].String())
		if raw == "" || raw == "null" {
			return e.currentEditor.SetVPreferences(nil)
		}
		var submitted ofdgo.VPreferences
		if err := json.Unmarshal([]byte(raw), &submitted); err != nil {
			return err
		}
		return e.currentEditor.SetVPreferences(&submitted)
	})
}

// styleResource 读取当前文档中的颜色空间或共享绘制参数
// 入参: args 类型和资源标识
// 返回: any 资源定义, error 读取错误
func (e *businessEngine) styleResource(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) != 2 {
		return nil, fmt.Errorf("invalid style resource")
	}
	ctx := e.operationContext()
	switch args[0].String() {
	case "ColorSpace":
		return e.currentSession.Reader.ColorSpace(ctx, args[1].String())
	case "DrawParam":
		return e.currentSession.Reader.DrawParam(ctx, args[1].String(), false)
	default:
		return nil, fmt.Errorf("invalid style resource kind")
	}
}

// changeStyleResource 注册或替换共享样式资源，未重新选择ICC时保留既有配置
// 入参: args 类型、标识、定义JSON、可选ICC字节和RGB颜色增量JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeStyleResource(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid style resource arguments")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		kind, id := args[0].String(), args[1].String()
		if kind == "ColorSpace" {
			var space ofdgo.ColorSpace
			if err := json.Unmarshal([]byte(args[2].String()), &space); err != nil {
				return err
			}
			var profile []byte
			var err error
			if !isNilValue(args[3]) {
				profile, err = e.bytesFromJS(args[3])
			} else if id != "" {
				var original *ofdgo.ColorSpace
				original, err = e.currentEditor.ColorSpace(id)
				if err == nil && original.Profile != "" {
					var stream io.ReadCloser
					stream, err = e.currentSession.Reader.OpenResource(ctx, kind, id)
					if err == nil {
						defer stream.Close()
						profile, err = io.ReadAll(stream)
					}
				}
			}
			if err != nil {
				return err
			}
			if id == "" {
				_, err = e.currentEditor.ImportColorSpace(ctx, space, profile)
				return err
			}
			return e.currentEditor.ReplaceColorSpace(ctx, id, space, profile)
		}
		if kind != "DrawParam" {
			return fmt.Errorf("invalid style resource kind")
		}
		var draw ofdgo.DrawParam
		var colors map[string]string
		if err := json.Unmarshal([]byte(args[2].String()), &draw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(args[4].String()), &colors); err != nil {
			return err
		}
		for key, value := range colors {
			paint := &ofdgo.FillColor{}
			if key == "FillColor" && draw.FillColor != nil {
				paint.Alpha = draw.FillColor.Alpha
			} else if key == "StrokeColor" && draw.StrokeColor != nil {
				paint.Alpha = draw.StrokeColor.Alpha
			}
			if err := e.setEditorColor(paint, value); err != nil {
				return err
			}
			if key == "FillColor" {
				draw.FillColor = paint
			} else if key == "StrokeColor" {
				draw.StrokeColor = (*ofdgo.StrokeColor)(paint)
			} else {
				return fmt.Errorf("invalid paint target")
			}
		}
		if id == "" {
			_, err := e.currentEditor.ImportDrawParam(ctx, draw)
			return err
		}
		return e.currentEditor.ReplaceDrawParam(ctx, id, draw)
	})
}

// applyStyleResource 为指定图元设置共享绘制参数或颜色，库层负责颜色及对象校验
// 入参: args 类型、资源标识、页码、图元标识及颜色JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) applyStyleResource(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid style application")
	}
	return e.changeAtomicObjects(func() error {
		page, ids := args[2].Int(), []string{args[3].String()}
		if args[0].String() == "DrawParam" {
			return e.currentEditor.SetObjectDrawParam(page, ids, args[1].String())
		}
		if args[0].String() != "ColorSpace" || args[1].String() == "" {
			return fmt.Errorf("invalid color space")
		}
		var paint struct{ Target, Mode, Value string }
		if err := json.Unmarshal([]byte(args[4].String()), &paint); err != nil {
			return err
		}
		fill := &ofdgo.FillColor{ColorSpace: args[1].String()}
		if paint.Mode == "index" {
			index, err := strconv.Atoi(paint.Value)
			if err != nil {
				return err
			}
			fill.Index = &index
		} else if paint.Mode == "value" {
			fill.Value = paint.Value
		} else {
			return fmt.Errorf("invalid color mode")
		}
		style := ofdgo.ObjectStyle{}
		if paint.Target == "fill" {
			style.FillColor = fill
		} else if paint.Target == "stroke" {
			style.StrokeColor = (*ofdgo.StrokeColor)(fill)
		} else {
			return fmt.Errorf("invalid paint target")
		}
		return e.currentEditor.StyleObjects(page, ids, style)
	})
}

// pageSettings 获取当前页设置，图层视图跳过全部普通页模板引用查询，不修改文档
// 入参: args 页面索引及可选类型layers或templates，省略类型时返回全量数据
// 返回: any 页面设置, error 读取错误
func (e *businessEngine) pageSettings(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) < 1 || len(args) > 2 {
		return nil, fmt.Errorf("invalid page settings")
	}
	kind := "templates"
	if len(args) == 2 {
		kind = args[1].String()
		if kind != "layers" && kind != "templates" {
			return nil, fmt.Errorf("invalid page settings type %q", kind)
		}
	}
	reader := e.currentSession.Reader
	layers, err := reader.Layers(args[0].Int())
	if err != nil {
		return nil, err
	}
	templates, err := reader.Templates()
	if err != nil {
		return nil, err
	}
	page, err := reader.PageContentByIndexContext(e.operationContext(), args[0].Int())
	if err != nil {
		return nil, err
	}
	references := []ofdgo.TemplateReference{}
	if kind == "templates" {
		references, err = reader.TemplateReferences()
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"layers": layers, "templates": templates, "bindings": page.Template, "templateReferences": references}, nil
}

// changeLayer 调用图层管理接口，组合修改使用同一次事务
// 入参: args 操作、页码、图层标识、类型、绘制参数、顺序及图元标识
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeLayer(args []platformValue) (any, error) {
	if len(args) != 7 {
		return nil, fmt.Errorf("invalid layer arguments")
	}
	return e.changeAtomicObjects(func() error {
		page, id := args[1].Int(), args[2].String()
		switch args[0].String() {
		case "add":
			_, err := e.currentEditor.AddLayer(page, args[3].String(), args[4].String())
			return err
		case "update":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.SetLayerType(page, id, args[3].String()); err != nil {
					return err
				}
				return editor.SetLayerDrawParam(page, id, args[4].String())
			})
		case "delete":
			return e.currentEditor.DeleteLayer(page, id)
		case "move":
			return e.currentEditor.MoveLayer(page, id, args[5].Int())
		case "objects":
			return e.currentEditor.MoveObjectsToLayer(page, e.stringsFromJS(args[6]), id)
		default:
			return fmt.Errorf("invalid layer operation")
		}
	})
}

// changeTemplate 调用模板及页面绑定接口，组合修改使用同一次事务
// 入参: args 操作、页码、模板标识、名称、层次及顺序
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeTemplate(args []platformValue) (any, error) {
	if len(args) != 6 {
		return nil, fmt.Errorf("invalid template arguments")
	}
	return e.changeAtomicObjects(func() error {
		page, id, order := args[1].Int(), args[2].String(), args[4].String()
		switch args[0].String() {
		case "add":
			_, err := e.currentEditor.CreateTemplateFromPage(page, args[3].String(), order)
			return err
		case "update":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.RenameTemplate(id, args[3].String()); err != nil {
					return err
				}
				return editor.SetTemplateZOrder(id, order)
			})
		case "replace":
			return e.currentEditor.ReplaceTemplateFromPage(id, page)
		case "delete":
			return e.currentEditor.DeleteTemplate(id)
		case "bind":
			return e.currentEditor.BindTemplate(page, id, order)
		case "unbind":
			return e.currentEditor.UnbindTemplate(page, id)
		case "order":
			return e.currentEditor.SetPageTemplateZOrder(page, id, order)
		case "move":
			return e.currentEditor.MovePageTemplate(page, id, args[5].Int())
		default:
			return fmt.Errorf("invalid template operation")
		}
	})
}

// changeBookmark 调用库层书签操作，引用更新和版本隔离由编辑器完成
// 入参: args 操作、原名称及书签JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeBookmark(args []platformValue) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("invalid bookmark arguments")
	}
	var bookmark ofdgo.Bookmark
	if err := json.Unmarshal([]byte(args[2].String()), &bookmark); err != nil {
		return nil, err
	}
	return e.changeAtomicObjects(func() error {
		switch args[0].String() {
		case "add":
			return e.currentEditor.AddBookmark(bookmark.Name, e.pageDestFromViewport(bookmark.Dest))
		case "update":
			bookmark.Dest = e.pageDestFromViewport(bookmark.Dest)
			return e.currentEditor.UpdateBookmark(args[1].String(), bookmark)
		case "delete":
			return e.currentEditor.DeleteBookmark(args[1].String())
		default:
			return fmt.Errorf("invalid bookmark operation")
		}
	})
}

// changeActions 将动作列表交给库层校验和原子提交
// 入参: args 归属、页码、图元标识、目录路径及动作JSON
// 返回: any 编辑状态, error 校验或提交错误
func (e *businessEngine) changeActions(args []platformValue) (any, error) {
	if len(args) != 5 {
		return nil, fmt.Errorf("invalid action arguments")
	}
	var actions []ofdgo.Action
	if err := json.Unmarshal([]byte(args[4].String()), &actions); err != nil {
		return nil, err
	}
	return e.changeAtomicObjects(func() error {
		for i := range actions {
			if actions[i].Goto != nil && actions[i].Goto.Dest != nil {
				*actions[i].Goto.Dest = e.pageDestFromViewport(*actions[i].Goto.Dest)
			}
		}
		if err := e.currentEditor.ValidateActionTargets(e.operationContext(), actions); err != nil {
			return err
		}
		switch args[0].String() {
		case "document":
			return e.currentEditor.SetDocumentActions(actions)
		case "page":
			return e.currentEditor.SetPageActions(args[1].Int(), actions)
		case "object":
			objectID := args[2].String()
			if strings.HasPrefix(objectID, "template:") || strings.Contains(objectID, "/") {
				path, pathErr := e.compositePath(objectID)
				if pathErr != nil {
					return pathErr
				}
				if len(path.Children) == 0 {
					return fmt.Errorf("composite action update requires a member index")
				}
				parent := ofdgo.ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
				return e.currentEditor.SetCompositeObjectActions(args[1].Int(), parent, []int{path.Children[len(path.Children)-1]}, actions)
			}
			return e.currentEditor.SetObjectActions(args[1].Int(), []string{objectID}, actions)
		case "outline":
			return e.currentEditor.SetOutlineActions(e.indexesFromJS(args[3]), actions)
		default:
			return fmt.Errorf("invalid action scope")
		}
	})
}

// changeDocumentVersion 调用库层版本操作，沿用编辑历史和预览更新流程
// 入参: args 操作、版本标识及可选名称
// 返回: any 文档信息, error 操作错误
func (e *businessEngine) changeDocumentVersion(args []platformValue) (any, error) {
	if len(args) != 3 {
		return nil, fmt.Errorf("invalid version arguments")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		id, name := args[1].String(), args[2].String()
		switch args[0].String() {
		case "add":
			return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
				if err := editor.SelectVersionContext(ctx, id); err != nil {
					return err
				}
				_, err := editor.AddVersionContext(ctx, name)
				return err
			})
		case "rename":
			return e.currentEditor.RenameVersionContext(ctx, id, name)
		case "delete":
			return e.currentEditor.DeleteVersionContext(ctx, id)
		case "default":
			return e.currentEditor.SetDefaultVersionContext(ctx, id)
		case "select":
			return e.currentEditor.SelectVersionContext(ctx, id)
		default:
			return fmt.Errorf("invalid version operation")
		}
	})
}

// changeAttachment 编辑附件，逐个读取文件并复用库层事务和历史
// 入参: args 操作、附件标识、名称列表、文件读取回调
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) changeAttachment(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		ctx := e.operationContext()
		action, id := args[0].String(), args[1].String()
		switch action {
		case "rename":
			return e.currentEditor.RenameAttachmentContext(ctx, id, args[2].Index(0).String())
		case "delete":
			return e.currentEditor.DeleteAttachmentContext(ctx, id)
		case "add", "replace":
			count := args[2].Length()
			if count == 0 || action == "replace" && count != 1 {
				return fmt.Errorf("请选择附件")
			}
			for i := range count {
				result, err := invokePlatform(args[3], i)
				if err != nil {
					return err
				}
				if message := result.Get("error"); message.Type() == platformTypeString {
					return fmt.Errorf("%s", message.String())
				}
				data, err := e.bytesFromJS(result.Get("bytes"))
				if err != nil {
					return err
				}
				if action == "replace" {
					return e.currentEditor.ReplaceAttachmentContext(ctx, id, data)
				}
				if _, err := e.currentEditor.AddAttachmentContext(ctx, args[2].Index(i).String(), data); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unsupported attachment action %q", action)
		}
	})
}

// changeSignature 移除当前文档签名，使用库层依赖检查和撤销历史
// 入参: args 操作及签名标识
// 返回: any 编辑状态, error 移除错误
func (e *businessEngine) changeSignature(args []platformValue) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("签名参数无效")
	}
	return e.changeAtomicObjects(func() error {
		switch args[0].String() {
		case "remove":
			return e.currentEditor.RemoveSignatureContext(e.operationContext(), args[1].String())
		case "clear":
			return e.currentEditor.ClearSignaturesContext(e.operationContext())
		default:
			return fmt.Errorf("签名操作无效")
		}
	})
}

// prepareDocumentSignatures 为包内各文档预先声明签名入口，便于后续独立追加签章
// 入参: _ 忽略参数
// 返回: any 编辑状态, error 声明或取消错误
func (e *businessEngine) prepareDocumentSignatures(_ []platformValue) (any, error) {
	return e.changeAtomicObjects(func() error {
		return e.currentEditor.PrepareDocumentSignaturesContext(e.operationContext())
	})
}

// changeFontBinding 调用库层字体资源操作，统一更新预览与撤销状态
// 入参: args 字体标识、保存方式及可选字体数据
// 返回: any 编辑状态, error 字体处理错误
func (e *businessEngine) changeFontBinding(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("请选择字体")
	}
	return e.changeAtomicObjects(func() error {
		id, mode := args[0].String(), args[1].Int()
		if mode == int(ofdgo.FontExternal) {
			return e.currentEditor.ExternalizeFont(e.operationContext(), id)
		}
		if mode != int(ofdgo.FontEmbed) {
			return fmt.Errorf("字体方式无效")
		}
		var file ofdgo.FontFile
		if len(args) > 2 && !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return err
			}
			file.Data = data
		}
		return e.currentEditor.EmbedFont(e.operationContext(), id, file, 0)
	})
}

// addExternalFont 声明不含字体文件的外置字体资源并返回资源标识与最新编辑状态
// 入参: args 字体名称
// 返回: any 编辑状态及字体资源标识, error 参数或编辑错误
func (e *businessEngine) addExternalFont(args []platformValue) (any, error) {
	if len(args) == 0 || args[0].Type() != platformTypeString || strings.TrimSpace(args[0].String()) == "" {
		return nil, fmt.Errorf("missing font name")
	}
	var fontID string
	info, err := e.changeAtomicObjects(func() error {
		var addErr error
		fontID, addErr = e.currentEditor.AddExternalFont(args[0].String())
		return addErr
	})
	if err != nil {
		return nil, err
	}
	return externalFontEditorInfo{editorInfo: info.(editorInfo), FontID: fontID}, nil
}

// processFonts 全包批量嵌入或外置字体并返回编辑状态及逐字体明细
// 入参: args 处理模式与可选进度回调
// 返回: any 编辑状态及字体变更明细, error 字体处理错误
func (e *businessEngine) processFonts(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("请选择字体处理方式")
	}
	var mode ofdgo.FontMode
	switch args[0].Int() {
	case int(ofdgo.FontEmbed):
		mode = ofdgo.FontEmbed
	case int(ofdgo.FontExternal):
		mode = ofdgo.FontExternal
	default:
		return nil, fmt.Errorf("字体方式无效")
	}
	ctx := e.operationContext()
	options := ofdgo.FontProcessOptions{Mode: mode}
	if len(args) > 1 && args[1].Type() == platformTypeFunction {
		operation, report := e.newEditorOperationContext(args[1])
		defer operation.cancel()
		ctx = operation
		options.OnProgress = func(stage string, completed, total int) error {
			return report("fonts", completed, total)
		}
	}
	revision := e.currentEditor.Revision()
	changes, err := e.currentEditor.ProcessFontsWithOptions(ctx, options)
	if err != nil {
		return nil, err
	}
	var info editorInfo
	if e.currentEditor.Revision() == revision {
		info = e.editorSummary()
	} else {
		info, err = e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		if err != nil {
			return nil, err
		}
	}
	return fontProcessEditorInfo{editorInfo: info, FontChanges: changes}, nil
}

// changePackageDocument 调用库层文档增删、改名或排序，不在浏览器内重写包结构
// 入参: args 操作及标题、页面尺寸、文档索引或移动位置
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changePackageDocument(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("missing document action")
	}
	return e.changeAtomicObjects(func() error {
		ctx := e.operationContext()
		var err error
		switch args[0].String() {
		case "add":
			if len(args) != 5 {
				return fmt.Errorf("invalid document arguments")
			}
			_, err = e.currentEditor.AddDocumentContext(ctx, args[1].String(), args[2].Float(), args[3].Float(), args[4].Int())
		case "delete":
			if len(args) != 2 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.DeleteDocumentContext(ctx, args[1].Int())
		case "move":
			if len(args) != 3 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.MoveDocumentContext(ctx, args[1].Int(), args[2].Int())
		case "rename":
			if len(args) != 3 {
				return fmt.Errorf("invalid document arguments")
			}
			err = e.currentEditor.RenameDocumentContext(ctx, args[1].Int(), args[2].String())
		default:
			return fmt.Errorf("invalid document operation")
		}
		if err == nil {
			e.copiedObjects, e.copiedStyle, e.copiedStyleFont = nil, nil, nil
			e.clearImport()
		}
		return err
	})
}

// editorTargetMismatch 检查当前编辑器与会话视图的文档或版本是否不一致
// 返回: bool 是否失步, error 版本读取错误
func (e *businessEngine) editorTargetMismatch() (bool, error) {
	if e.currentEditor == nil || e.currentSession == nil {
		return false, nil
	}
	var editorDocIndex int
	var editorVer string
	var editorErr error
	e.withEditor(func() {
		editorDocIndex = e.currentEditor.DocumentIndex()
		editorVer, editorErr = e.currentEditor.DocumentVersionID()
	})
	if editorDocIndex != e.currentSession.Reader.DocumentIndex() {
		return true, nil
	}
	if editorErr != nil {
		return false, editorErr
	}
	verID, err := e.currentSession.Reader.DocumentVersionID()
	if err != nil {
		return false, err
	}
	return editorVer != verID, nil
}

// requireActiveEditor 校验当前存在活动编辑器、处于编辑态且目标文档和版本与会话视图一致
// 返回: error 未进入编辑态或编辑器目标失步错误
func (e *businessEngine) requireActiveEditor() error {
	if e.currentEditor == nil || e.currentSession == nil || !e.currentSession.editing {
		return fmt.Errorf("no document is being edited")
	}
	mismatch, err := e.editorTargetMismatch()
	if err != nil {
		return err
	}
	if mismatch {
		return fmt.Errorf("editor target does not match current document or version")
	}
	return nil
}

// withReadOnlyEditorEngine 在编辑态复用当前引擎或在只读态基于当前阅读器派生隔离只读引擎执行查询
// 入参: ctx 操作Context, fn 使用只读引擎的回调函数
// 返回: error 初始化或执行错误
func (e *businessEngine) withReadOnlyEditorEngine(ctx context.Context, fn func(*businessEngine) error) error {
	if e.currentSession == nil || e.currentSession.Reader == nil {
		return fmt.Errorf("ofd document is not opened")
	}
	if e.currentEditor != nil && e.currentSession.editing {
		if err := e.requireActiveEditor(); err != nil {
			return err
		}
		return fn(e)
	}
	editor, err := e.currentSession.Reader.EditorContext(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = editor.Close()
	}()
	src := e.currentSession
	roSession := &session{
		Reader:                 src.Reader,
		Renderer:               src.Renderer,
		backendRenderers:       src.backendRenderers,
		ctx:                    ctx,
		source:                 src.source,
		input:                  src.input,
		sourceInput:            src.sourceInput,
		sourceFormat:           src.sourceFormat,
		sourceFontNames:        src.sourceFontNames,
		sourceSkipHiddenSlides: src.sourceSkipHiddenSlides,
		sourceOOXImport:        src.sourceOOXImport,
		sourceEncryptedCert:    src.sourceEncryptedCert,
		sourceCertReencrypt:    src.sourceCertReencrypt,
		editorEncryptionSet:    src.editorEncryptionSet,
		importedSignatures:     src.importedSignatures,
		xlsxSheets:             src.xlsxSheets,
		ooxInspectCache:        src.ooxInspectCache,
		xlsxPagedPrint:         src.xlsxPagedPrint,
		fontFS:                 src.fontFS,
		sourceFontFS:           src.sourceFontFS,
		fontGen:                src.fontGen,
		backend:                src.backend,
		doc:                    src.doc,
		pageCache:              src.pageCache,
		pageMetaMu:             src.pageMetaMu,
		boxCache:               src.boxCache,
		pageCapCache:           src.pageCapCache,
		openActionCache:        src.openActionCache,
		openTemplatesLoaded:    src.openTemplatesLoaded,
		openTemplates:          src.openTemplates,
		textCache:              src.textCache,
		fontAnnotations:        src.fontAnnotations,
		signatures:             src.signatures,
		signatureError:         src.signatureError,
		signaturesRead:         src.signaturesRead,
		ofdProtected:           src.ofdProtected,
		ofdProtectedRead:       src.ofdProtectedRead,
		editing:                false,
		editor:                 editor,
		revision:               src.revision,
		baseRevision:           src.baseRevision,
		editSeq:                src.editSeq,
		renderEpoch:            src.renderEpoch,
		imageURLPrefix:         src.imageURLPrefix,
		knownResource:          src.knownResource,
		readOnlyResources:      src.readOnlyResources,
		editorObjCache:         newEditorObjectCache(),
	}
	roSession.editRevision.Store(src.editRevision.Load())
	roSession.sourceSyncGen.Store(src.sourceSyncGen.Load())
	fontDirs := e.fontDirs
	if len(fontDirs) == 0 && src.Renderer != nil {
		if dirs, _ := src.Renderer.FontSources(); len(dirs) > 0 {
			fontDirs = dirs
		}
	}
	temp := &businessEngine{
		runtime:        e.runtime,
		currentSession: roSession,
		currentEditor:  editor,
		ctx:            ctx,
		resolveInput:   e.resolveInput,
		conversionPool: e.conversionPool,
		compatibility:  e.compatibility,
		fontDirs:       fontDirs,
	}
	temp.syncEditorFontFS(editor, src.fontFS, src.sourceFontFS)
	if src.Renderer != nil {
		temp.syncEditorBackends(editor, src.Renderer.Backends())
	}
	return fn(temp)
}

// withReadOnlyEditor 在编辑态复用活动编辑器或在只读态基于当前阅读器派生临时只读编辑器执行查询，不修改会话状态
// 入参: ctx 操作Context, fn 使用只读编辑器的回调函数
// 返回: error 初始化或执行错误
func (e *businessEngine) withReadOnlyEditor(ctx context.Context, fn func(*ofdgo.Editor) error) error {
	return e.withReadOnlyEditorEngine(ctx, func(ro *businessEngine) error {
		return fn(ro.currentEditor)
	})
}

// alignEditorTarget 将指定编辑器原子对齐到当前会话视图的文档与版本
// 入参: ctx 取消Context, editor 目标编辑器
// 返回: bool 是否发生切换, error 对齐或取消错误
func (e *businessEngine) alignEditorTarget(ctx context.Context, editor *ofdgo.Editor) (bool, error) {
	if editor == nil || e.currentSession == nil {
		return false, nil
	}
	docIndex := e.currentSession.Reader.DocumentIndex()
	verID, err := e.currentSession.Reader.DocumentVersionID()
	if err != nil {
		return false, err
	}
	editorVer, err := editor.DocumentVersionID()
	if err != nil {
		return false, err
	}
	if editor.DocumentIndex() == docIndex && editorVer == verID {
		return false, nil
	}
	err = editor.Transaction(func(next *ofdgo.Editor) error {
		if next.DocumentIndex() != docIndex {
			if err := next.SelectDocumentContext(ctx, docIndex); err != nil {
				return err
			}
		}
		currentVer, err := next.DocumentVersionID()
		if err != nil {
			return err
		}
		if currentVer != verID {
			return next.SelectVersionContext(ctx, verID)
		}
		return nil
	})
	return err == nil, err
}

// syncEditorTarget 将当前编辑器原子对齐到当前会话视图的文档与版本
// 入参: ctx 取消Context
// 返回: error 对齐或取消错误
func (e *businessEngine) syncEditorTarget(ctx context.Context) error {
	_, err := e.alignEditorTarget(ctx, e.currentEditor)
	return err
}

// editDocument 将已打开文档或渐进导入文档即时接入编辑器，沿用缓存并按需预热可视页
// 入参: args 当前页索引及可选额外预热页数组
// 返回: any 编辑状态, error 错误信息
func (e *businessEngine) editDocument(args []platformValue) (any, error) {
	if e.currentSession == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	ctx := e.operationContext()
	page := 0
	if len(args) != 0 && args[0].Type() == platformTypeNumber {
		page = args[0].Int()
	}
	readyPages := []int{page}
	seenReady := map[int]bool{page: true}
	if len(args) > 1 && isArrayValue(args[1]) {
		for i := range args[1].Length() {
			item := args[1].Index(i)
			if item.Type() != platformTypeNumber {
				continue
			}
			p := item.Int()
			if p >= 0 && !seenReady[p] {
				seenReady[p] = true
				readyPages = append(readyPages, p)
			}
		}
	}
	if e.source != nil {
		pending := e.source
		cancelSource := e.bindSourceOperation(pending)
		defer cancelSource()
		if pending.retry.Load() {
			deletePendingImportSignatures(pending.importer)
			if err := pending.importer.Reset(pending.operation); err != nil {
				return nil, err
			}
			reader, err := pending.importer.Reader(pending.operation, -1)
			if err != nil {
				return nil, err
			}
			e.currentSession.textCache.Clear()
			e.currentSession.clearSVGFonts()
			if err := e.replaceSourceReader(reader); err != nil {
				if e.currentSession == nil || e.currentSession.Reader != reader {
					_ = reader.Close()
				}
				return nil, err
			}
			pending.page, pending.next = -1, 0
			pending.retry.Store(false)
			pending.navLoaded.Store(false)
			pending.syncGen++
			e.currentSession.sourceSyncGen.Store(pending.syncGen)
		}
		totalPages := pending.importer.PageCount()
		filteredReady := make([]int, 0, len(readyPages))
		for _, p := range readyPages {
			if p >= 0 && p < totalPages {
				filteredReady = append(filteredReady, p)
			}
		}
		if len(filteredReady) == 0 && totalPages > 0 {
			filteredReady = []int{0}
			page = 0
		}
		editor, err := pending.importer.Editor(pending.operation, filteredReady...)
		if err != nil {
			return nil, e.sourceError(err)
		}
		keepEditor := false
		defer func() {
			if !keepEditor {
				_ = editor.Close()
				if e.source == pending {
					e.source = nil
				}
				pending.markClosed()
				if pending.importer != nil {
					deletePendingImportSignatures(pending.importer)
					_ = pending.importer.Close()
					pending.importer = nil
				}
				if pending.input != nil {
					pending.inspectWg.Wait()
					_ = pending.input.Close()
					pending.input = nil
				}
			}
		}()
		handoffCtx := context.WithoutCancel(ctx)
		e.retainSourceFonts(pending)
		editor.SetHistoryLimit(e.effectiveHistoryLimit())
		e.syncEditorFontFS(editor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
		e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
		editor.InheritRendererCache(e.currentSession.Renderer)
		syncErr := fmt.Errorf("session has active external refs")
		if !e.currentSession.hasExternalRefs() {
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			syncErr = editor.SyncPreviewReader(handoffCtx, e.currentSession.Reader, filteredReady)
			if syncErr == nil {
				e.currentSession.Renderer.RebindReaderIncremental(e.currentSession.Reader)
				e.currentSession.clearBackendRenderers()
				if nextDoc, docErr := e.currentSession.Reader.DocStructureContext(handoffCtx); docErr == nil && nextDoc != nil {
					e.currentSession.doc = nextDoc
				}
			}
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
		}
		if syncErr == nil {
			syncedMap := make(map[int]bool, len(filteredReady))
			for _, p := range filteredReady {
				e.currentSession.invalidatePageCache(p)
				syncedMap[p] = true
			}
			e.currentSession.editorSyncedMu.Lock()
			if editor.HasPendingSource() {
				e.currentSession.editorSyncedPages = syncedMap
			} else {
				e.currentSession.editorSyncedPages = nil
			}
			e.currentSession.editorSyncedMu.Unlock()
			e.currentSession.sourceSyncGen.Add(1)
		} else {
			reader, rErr := editor.Reader(handoffCtx)
			if rErr != nil {
				return nil, rErr
			}
			if repErr := e.replaceSourceReader(reader); repErr != nil {
				if e.currentSession == nil || e.currentSession.Reader != reader {
					_ = reader.Close()
				}
				return nil, repErr
			}
			if editor.HasPendingSource() {
				syncedMap := make(map[int]bool, len(filteredReady))
				for _, p := range filteredReady {
					syncedMap[p] = true
				}
				e.currentSession.editorSyncedMu.Lock()
				e.currentSession.editorSyncedPages = syncedMap
				e.currentSession.editorSyncedMu.Unlock()
			}
		}
		prevSessionCtx := e.currentSession.ctx
		e.currentSession.ctx = handoffCtx
		for _, p := range filteredReady {
			content, pageErr := editor.PageContext(handoffCtx, p)
			if pageErr != nil {
				e.currentSession.ctx = prevSessionCtx
				return nil, pageErr
			}
			if err := e.syncEditorPageIDs(p, content); err != nil {
				e.currentSession.ctx = prevSessionCtx
				return nil, err
			}
		}
		e.currentSession.ctx = prevSessionCtx
		e.currentSession.input = pending.input
		if !e.currentSession.Reader.Encryption().Encrypted || isOOXFormat(pending.format) {
			e.currentSession.sourceInput = pending.input
			e.currentSession.sourceFormat = pending.format
		}
		pending.input = nil
		if pending.importer != nil {
			deletePendingImportSignatures(pending.importer)
			_ = pending.importer.Close()
			pending.importer = nil
		}
		pending.finished.Store(true)
		pending.markClosed()
		e.source = nil
		keepEditor = true
		e.currentEditor = editor
		e.currentSession.editor = editor
		e.currentSession.editing = true
		e.currentSession.bumpEditRevision()
		e.copiedObjects = nil
		e.copiedStyle, e.copiedStyleFont = nil, nil
		return e.editorSummaryWithFocus(filteredReady), nil
	}
	if e.currentEditor != nil {
		switched, err := e.alignEditorTarget(ctx, e.currentEditor)
		if err != nil {
			return nil, err
		}
		if switched {
			e.currentSession.editing = true
			e.copiedObjects, e.copiedStyle, e.copiedStyleFont = nil, nil, nil
			return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		}
		for _, p := range readyPages {
			if p < 0 || p >= e.currentEditor.PageCount() {
				continue
			}
			if err := e.ensureEditorPreviewPage(ctx, p); err != nil {
				return nil, err
			}
			content, err := e.currentEditor.PageContext(ctx, p)
			if err != nil {
				return nil, err
			}
			if err := e.syncEditorPageIDs(p, content); err != nil {
				return nil, err
			}
		}
		if !e.currentSession.editing {
			e.currentSession.editing = true
			e.currentSession.bumpEditRevision()
		}
		return e.editorSummaryWithFocus(readyPages), nil
	}
	editor, err := e.currentSession.Reader.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	keepEditor := false
	defer func() {
		if !keepEditor {
			_ = editor.Close()
		}
	}()
	editor.SetHistoryLimit(e.effectiveHistoryLimit())
	e.syncEditorFontFS(editor, e.currentSession.fontFS, e.currentSession.sourceFontFS)
	e.syncEditorBackends(editor, e.currentSession.Renderer.Backends())
	editor.InheritRendererCache(e.currentSession.Renderer)
	content, err := editor.PageContext(ctx, page)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.syncEditorPageIDs(page, content); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keepEditor = true
	e.currentEditor = editor
	e.currentSession.editor = editor
	e.currentSession.editing = true
	e.currentSession.bumpEditRevision()
	e.copiedObjects = nil
	e.copiedStyle = nil
	return e.editorSummaryWithFocus(readyPages), nil
}

// setEditing 同步当前会话编辑态标志并刷新附件可见性
// 入参: args 布尔编辑态开关
// 返回: any 编辑态与最新附件列表, error 错误信息
func (e *businessEngine) setEditing(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	editing := args[0].Bool()
	if editing && e.currentEditor == nil {
		return nil, fmt.Errorf("no document is being edited")
	}
	if e.currentSession.editing != editing {
		e.currentSession.editing = editing
		e.currentSession.bumpEditRevision()
	}
	attachments, attachErr, err := e.currentSession.attachmentInfos(e.operationContext())
	if err != nil {
		return nil, err
	}
	return map[string]any{"editing": editing, "attachments": attachments, "attachmentError": attachErr, "editVersion": e.currentSession.currentEditRevision()}, nil
}

// syncEditorPageIDs 写时拷贝同步编辑副本的对象编号，绝不原地修改共享页面缓存
// 入参: index 页面索引, content 编辑页面
// 返回: error 页面读取错误
func (e *businessEngine) syncEditorPageIDs(index int, content *ofdgo.PageContent) error {
	if e.currentSession == nil || content == nil {
		return nil
	}
	if mismatch, err := e.editorTargetMismatch(); err != nil || mismatch {
		return err
	}
	page, fromCache := e.currentSession.cachedPage(index)
	if !fromCache || page == nil {
		if e.currentSession.Reader == nil || e.currentSession.Renderer == nil || e.currentSession.doc == nil {
			return fmt.Errorf("ofd document is not opened")
		}
		var err error
		page, err = e.currentSession.Reader.PageContentByIndexContext(e.currentSession.outputContext(), index)
		if err != nil {
			return err
		}
	}
	if page == nil {
		return nil
	}
	needsRepair := false
	for i, layer := range content.Content.Layer {
		if i >= len(page.Content.Layer) {
			break
		}
		dstObjects := page.Content.Layer[i].Objects
		for j, object := range layer.Objects {
			if j >= len(dstObjects) {
				break
			}
			before := &dstObjects[j]
			if before.TextObject != nil && object.TextObject != nil && before.TextObject.ID != object.TextObject.ID ||
				before.PathObject != nil && object.PathObject != nil && before.PathObject.ID != object.PathObject.ID ||
				before.ImageObject != nil && object.ImageObject != nil && before.ImageObject.ID != object.ImageObject.ID ||
				before.CompositeObject != nil && object.CompositeObject != nil && before.CompositeObject.ID != object.CompositeObject.ID {
				needsRepair = true
				break
			}
		}
		if needsRepair {
			break
		}
	}
	if !needsRepair {
		if !fromCache {
			e.currentSession.cachePageContent(index, page)
		}
		return nil
	}
	cloned := *page
	cloned.Content.Layer = append([]ofdgo.Layer(nil), page.Content.Layer...)
	for i, layer := range content.Content.Layer {
		if i >= len(cloned.Content.Layer) {
			break
		}
		srcObjects := cloned.Content.Layer[i].Objects
		var copiedObjects []ofdgo.GraphicObject
		for j, object := range layer.Objects {
			if j >= len(srcObjects) {
				break
			}
			before := srcObjects[j]
			changed := false
			if before.TextObject != nil && object.TextObject != nil && before.TextObject.ID != object.TextObject.ID {
				objCopy := *before.TextObject
				objCopy.ID = object.TextObject.ID
				before.TextObject = &objCopy
				changed = true
			}
			if before.PathObject != nil && object.PathObject != nil && before.PathObject.ID != object.PathObject.ID {
				objCopy := *before.PathObject
				objCopy.ID = object.PathObject.ID
				before.PathObject = &objCopy
				changed = true
			}
			if before.ImageObject != nil && object.ImageObject != nil && before.ImageObject.ID != object.ImageObject.ID {
				objCopy := *before.ImageObject
				objCopy.ID = object.ImageObject.ID
				before.ImageObject = &objCopy
				changed = true
			}
			if before.CompositeObject != nil && object.CompositeObject != nil && before.CompositeObject.ID != object.CompositeObject.ID {
				objCopy := *before.CompositeObject
				objCopy.ID = object.CompositeObject.ID
				before.CompositeObject = &objCopy
				changed = true
			}
			if changed {
				if copiedObjects == nil {
					copiedObjects = append([]ofdgo.GraphicObject(nil), srcObjects...)
				}
				copiedObjects[j] = before
			}
		}
		if copiedObjects != nil {
			cloned.Content.Layer[i].Objects = copiedObjects
		}
	}
	e.currentSession.cachePageContent(index, &cloned)
	e.currentSession.textCache.Delete(index)
	return nil
}

// previewEditor 通过增量同步或内存快照更新预览，局部页修改优先原地SyncPreviewReader避免重建会话
// 入参: editor 编辑文档, annotations 是否显示注解
// 返回: editorInfo 文档信息, error 错误信息
func (e *businessEngine) previewEditor(editor *ofdgo.Editor, annotations bool) (editorInfo, error) {
	if e.runtime != nil {
		editor.SetRuntime(e.runtime)
	}
	ctx := e.operationContext()
	if e.currentSession != nil && editor == e.currentEditor && e.currentSession.Reader != nil && e.currentSession.doc != nil && e.currentSession.Renderer.RenderAnnotations() == annotations {
		changes := editor.Changes()
		if !changes.All && len(changes.Pages) > 0 && !changes.FontsOverwritten && editor.Revision() != e.currentSession.revision && !e.currentSession.hasExternalRefs() {
			sess := e.currentSession
			var beforePage *ofdgo.PageContent
			var beforeBox ofdgo.Box
			var beforeAnnots []ofdgo.Annotation
			var beforePageID string
			canDirtyPatch := len(changes.Pages) == 1 && !changes.FontsChanged && sess.editing && changes.Pages[0] >= 0 && changes.Pages[0] < len(sess.doc.Pages.Page)
			if canDirtyPatch {
				pageIdx := changes.Pages[0]
				beforePageID = sess.doc.Pages.Page[pageIdx].ID
				if cached, hit := sess.cachedPage(pageIdx); hit && cached != nil {
					beforePage = cached
				} else if loaded, loadErr := sess.Reader.PageContentByIndexContext(ctx, pageIdx); loadErr == nil && loaded != nil {
					beforePage = loaded
				}
				if beforePage != nil {
					if box, boxErr := sess.pageBox(pageIdx, beforePage); boxErr == nil {
						beforeBox = box
					} else {
						beforePage = nil
					}
				}
				if beforePage != nil && sess.Renderer.RenderAnnotations() && sess.doc.Annotations != "" {
					if annots, annotErr := sess.Reader.PageAnnotationsContext(ctx, beforePageID); annotErr == nil {
						beforeAnnots = annots
					} else {
						beforePage = nil
					}
				}
			}
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			syncErr := editor.SyncPreviewReader(ctx, sess.Reader, changes.Pages)
			if syncErr == nil {
				sess.Renderer.RebindReaderIncremental(sess.Reader)
				sess.bumpRenderEpoch()
				sess.clearBackendRenderers()
				if nextDoc, docErr := sess.Reader.DocStructureContext(ctx); docErr == nil && nextDoc != nil {
					sess.doc = nextDoc
				}
			}
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
			if syncErr == nil {
				sess.sourceInput = nil
				sess.sourceFormat = ""
				if sess.xlsxPagedPrint != nil {
					_ = sess.xlsxPagedPrint.reset()
				}
				sess.baseRevision = sess.revision
				sess.revision = editor.Revision()
				sess.bumpEditRevision()
				sess.summaryChanges = &changes
				sess.detailsUnchanged = !changes.FontsChanged
				for _, pageIdx := range changes.Pages {
					sess.invalidatePageCache(pageIdx)
					if pageIdx >= 0 && pageIdx < len(sess.pageCapCache) {
						sess.pageCapCache[pageIdx] = 0
					}
					if sess.editorObjCache != nil {
						if content, pageErr := editor.PageContext(ctx, pageIdx); pageErr == nil && content != nil {
							hasCacheable := false
							for _, layer := range content.Content.Layer {
								for _, obj := range layer.Objects {
									if obj.Type == "PathObject" || obj.Type == "ImageObject" || obj.Type == "CompositeObject" {
										hasCacheable = true
										break
									}
								}
								if hasCacheable {
									break
								}
							}
							if !hasCacheable {
								sess.editorObjCache.delete(pageIdx)
							}
						}
					}
					sess.editorSyncedMu.Lock()
					if sess.editorSyncedPages != nil {
						sess.editorSyncedPages[pageIdx] = true
					}
					sess.editorSyncedMu.Unlock()
				}
				if sess.tryLockFontScan() {
					sess.fontScanStateMu.Lock()
					sess.fontScanGen++
					sess.fontsRead = false
					sess.fontInfos = nil
					oldFontWorker := sess.fontScanWorker
					sess.fontScanWorker = nil
					sourceScan := sess.fontScan
					if sourceScan == nil && oldFontWorker != nil {
						sourceScan = oldFontWorker.fontScan
					}
					sess.fontScan = nil
					sess.fontScanStateMu.Unlock()
					var refreshedScan *ofdgo.FontInfoScanner
					if sourceScan != nil {
						if e.forkLock != nil {
							e.forkLock.Lock()
						}
						refreshedScan, _ = sourceScan.Refresh(sess.Renderer, changes.Pages)
						if e.forkLock != nil {
							e.forkLock.Unlock()
						}
					}
					sess.fontScanStateMu.Lock()
					sess.fontScan = refreshedScan
					sess.fontAnnotations = sess.Renderer.RenderAnnotations()
					sess.fontScanStateMu.Unlock()
					sess.unlockFontScan()
					if oldFontWorker != nil {
						_ = oldFontWorker.close()
					}
				} else {
					sess.fontScanStateMu.Lock()
					sess.fontScanGen++
					sess.fontsRead = false
					sess.fontInfos = nil
					sess.fontScan = nil
					sess.fontScanWorker = nil
					sess.fontScanStateMu.Unlock()
				}
				sess.sourceSyncGen.Add(1)
				sess.editor = editor
				sess.editing = true
				e.keepRenderIdle = true
				e.syncEditorFontFS(editor, sess.fontFS, sess.sourceFontFS)
				e.syncEditorBackends(editor, sess.Renderer.Backends())
				info := e.editorSummaryPages(append([]int{}, changes.Pages...))
				if canDirtyPatch && beforePage != nil {
					info.DirtyPatch = e.buildDirtyPagePatch(ctx, sess, editor, changes.Pages[0], beforePage, beforeBox, beforePageID, beforeAnnots)
				}
				return info, nil
			}
		}
	}
	reader, err := editor.Reader(ctx)
	if err != nil {
		return editorInfo{}, err
	}
	opts := openOptions{
		RenderAnnotations: annotations,
		RendererOptions:   []ofdgo.RendererOption{ofdgo.WithRenderCompatibility(e.compatibility)},
	}
	if len(e.fontDirs) > 0 {
		opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontDirs(e.fontDirs...))
	}
	if e.currentSession != nil {
		opts.RendererOptions = append(opts.RendererOptions,
			ofdgo.WithRenderBackends(e.currentSession.Renderer.Backends()),
			ofdgo.WithTransparentBackground(e.currentSession.Renderer.TransparentBackground()),
			ofdgo.WithSVGPathMerge(e.currentSession.Renderer.SVGPathMerge()),
		)
		if sources := e.currentSession.fontSources(); len(sources) > 0 {
			opts.RendererOptions = append(opts.RendererOptions, ofdgo.WithFontFS(sources...))
		}
	}
	nextSession, err := newSession(reader, opts)
	if err != nil {
		_ = reader.Close()
		return editorInfo{}, err
	}
	var targetFontFS, targetSourceFS *ofdgo.FontFS
	if e.currentSession != nil {
		ctx := e.operationContext()
		previous := e.currentSession.Reader
		oldBody, newBody := previous.OFD().DocBody[previous.DocumentIndex()], reader.OFD().DocBody[reader.DocumentIndex()]
		oldVersion, _ := previous.DocumentVersionID()
		newVersion, _ := reader.DocumentVersionID()
		sameDocument := oldBody.DocRoot == newBody.DocRoot && oldBody.DocInfo.DocID == newBody.DocInfo.DocID && oldVersion == newVersion
		if !sameDocument {
			e.copiedObjects, e.copiedStyle, e.copiedStyleFont = nil, nil, nil
			e.clearImport()
		}
		if sameDocument && len(e.currentSession.importedSignatures) > 0 {
			nextSession.importedSignatures = slices.Clone(e.currentSession.importedSignatures)
		}
		if sameDocument {
			nextSession.sourceEncryptedCert = e.currentSession.sourceEncryptedCert
			nextSession.sourceCertReencrypt = e.currentSession.sourceCertReencrypt
		}
		nextSession.backend = e.currentSession.backend
		if e.currentSession.fontFS != nil {
			nextSession.fontFS = e.currentSession.fontFS
			targetFontFS = nextSession.fontFS
		}
		nextSession.appliedFonts = e.currentSession.cloneAppliedFonts()
		if e.currentSession.sourceFontFS != nil {
			nextSession.sourceFontFS = e.currentSession.sourceFontFS
			targetSourceFS = nextSession.sourceFontFS
		}
		changes := editor.Changes()
		sameFonts := sameDocument && !changes.FontsChanged
		sameFontCache := sameDocument && !changes.FontsOverwritten
		if sameDocument {
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			nextSession.Renderer.InheritCache(e.currentSession.Renderer, sameFontCache)
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
		}
		e.currentSession.rlockPageMeta()
		sameBoxCount := len(nextSession.boxCache) == len(e.currentSession.boxCache)
		e.currentSession.runlockPageMeta()
		if editor == e.currentEditor && sameDocument && !changes.All && sameBoxCount && editor.Revision() != e.currentSession.revision {
			nextSession.summaryChanges = &changes
			nextSession.baseRevision = e.currentSession.revision
			if e.forkLock != nil {
				e.forkLock.Lock()
			}
			sameDetails := sameFonts && sameDocumentSignatures(previous, reader) && sameExternalCustomTags(ctx, previous, reader)
			sameTemplates := sameDocumentTemplates(previous, reader)
			if e.forkLock != nil {
				e.forkLock.Unlock()
			}
			nextSession.detailsUnchanged = sameDetails
			if sameFontCache {
				if e.currentSession.tryLockFontScan() {
					e.currentSession.fontScanStateMu.Lock()
					sourceScan := e.currentSession.fontScan
					if sourceScan == nil && e.currentSession.fontScanWorker != nil {
						sourceScan = e.currentSession.fontScanWorker.fontScan
					}
					e.currentSession.fontScanStateMu.Unlock()
					if sourceScan != nil {
						nextSession.fontScan, _ = sourceScan.Refresh(nextSession.Renderer, changes.Pages)
						nextSession.fontAnnotations = nextSession.Renderer.RenderAnnotations()
					}
					e.currentSession.unlockFontScan()
				}
				e.currentSession.transferSVGFontsTo(nextSession)
			}
			changed := make(map[int]struct{}, len(changes.Pages))
			for _, page := range changes.Pages {
				changed[page] = struct{}{}
			}
			e.currentSession.pageCache.rangeEntries(func(index int, page *ofdgo.PageContent) {
				if _, dirty := changed[index]; !dirty {
					nextSession.cachePageContent(index, page)
				}
			})
			e.currentSession.textCache.Range(func(index int, text *ofdgo.PageText) bool {
				if _, dirty := changed[index]; !dirty {
					nextSession.cachePageText(index, text)
				}
				return true
			})
			e.currentSession.rlockPageMeta()
			for index, box := range e.currentSession.boxCache {
				if _, dirty := changed[index]; !dirty {
					nextSession.boxCache[index] = box
				}
			}
			e.currentSession.runlockPageMeta()
			if len(e.currentSession.pageCapCache) == len(nextSession.boxCache) {
				nextSession.pageCapCache = make([]uint, len(nextSession.boxCache))
				for index, capMask := range e.currentSession.pageCapCache {
					if _, dirty := changed[index]; !dirty {
						nextSession.pageCapCache[index] = capMask
					}
				}
			}
			if sameTemplates {
				e.currentSession.rlockPageMeta()
				for index, flag := range e.currentSession.openActionCache {
					if _, dirty := changed[index]; !dirty {
						nextSession.openActionCache[index] = flag
					}
				}
				e.currentSession.runlockPageMeta()
			}
			if e.currentSession.editorObjCache != nil && !e.currentSession.hasExternalRefs() {
				nextSession.editorObjCache = e.currentSession.editorObjCache
				for _, pageIdx := range changes.Pages {
					if content, pageErr := editor.PageContext(ctx, pageIdx); pageErr == nil && content != nil {
						hasCacheable := false
						for _, layer := range content.Content.Layer {
							for _, obj := range layer.Objects {
								if obj.Type == "PathObject" || obj.Type == "ImageObject" || obj.Type == "CompositeObject" {
									hasCacheable = true
									break
								}
							}
							if hasCacheable {
								break
							}
						}
						if !hasCacheable {
							nextSession.editorObjCache.delete(pageIdx)
						}
					}
				}
			}
		}
		if editor == e.currentEditor {
			nextSession.input, e.currentSession.input = e.currentSession.input, nil
			nextSession.ownedEditor, e.currentSession.ownedEditor = e.currentSession.ownedEditor, nil
			nextSession.sourceEncryptedCert = e.currentSession.sourceEncryptedCert
			nextSession.sourceCertReencrypt = e.currentSession.sourceCertReencrypt
			nextSession.editorEncryptionSet = e.currentSession.editorEncryptionSet
		}
		_ = e.currentSession.close()
	}
	if e.currentEditor != editor {
		_ = e.closeCurrentEditor()
		e.copiedObjects = nil
		e.copiedStyle, e.copiedStyleFont = nil, nil
	}
	e.syncEditorFontFS(editor, targetFontFS, targetSourceFS)
	e.syncEditorBackends(editor, nextSession.Renderer.Backends())
	e.currentSession = nextSession
	e.attachSessionEditRevision(nextSession)
	nextSession.editor = editor
	nextSession.editing = true
	nextSession.revision = editor.Revision()
	e.currentEditor = editor
	if nextSession.summaryChanges != nil {
		return e.editorSummaryPages(append([]int{}, nextSession.summaryChanges.Pages...)), nil
	}
	return e.editorSummary(), nil
}

// syncEditorFontFS 仅在编辑器实例、外部字体文件系统或字体目录变化时更新配置，保留字体度量缓存
// 入参: editor 编辑实例, fontFS 目标外部字体文件系统, sourceFontFS 会话保留的源文档外置字体文件系统
func (e *businessEngine) syncEditorFontFS(editor *ofdgo.Editor, fontFS, sourceFontFS *ofdgo.FontFS) {
	if editor == nil {
		return
	}
	if e.editorFontSynced && e.editorFontOwner == editor && e.editorFontFS == fontFS && e.editorSourceFS == sourceFontFS && slices.Equal(e.editorFontDirs, e.fontDirs) {
		return
	}
	if len(e.fontDirs) > 0 {
		editor.SetFontDirs(e.fontDirs...)
	} else {
		editor.SetFontDirs()
	}
	var sources []fs.FS
	if fontFS != nil {
		sources = append(sources, fontFS)
	}
	if sourceFontFS != nil {
		sources = append(sources, sourceFontFS)
	}
	editor.SetFontFS(sources...)
	e.editorFontOwner = editor
	e.editorFontFS = fontFS
	e.editorSourceFS = sourceFontFS
	e.editorFontDirs = slices.Clone(e.fontDirs)
	e.editorFontSynced = true
}

// syncEditorBackends 仅在渲染后端实际变化时更新编辑器配置，避免无谓重建字体渲染器
// 入参: editor 编辑实例, backends 目标渲染后端
func (e *businessEngine) syncEditorBackends(editor *ofdgo.Editor, backends ofdgo.RenderBackends) {
	if editor == nil || sameRenderBackends(editor.Backends(), backends) {
		return
	}
	editor.SetRenderBackends(backends)
}

// setEditorColor 写入当前文档的RGB纯色，保留透明度并替换原颜色空间和索引
// 入参: fill 颜色, value 十六进制色值
// 返回: error 错误信息
func (e *businessEngine) setEditorColor(fill *ofdgo.FillColor, value string) error {
	if len(value) == 0 || value[0] != '#' {
		return fmt.Errorf("invalid RGB color %q", value)
	}
	hexStr := value[1:]
	switch len(hexStr) {
	case 3:
		hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2]})
	case 4:
		hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2], hexStr[3], hexStr[3]})
	case 6, 8:
	default:
		return fmt.Errorf("invalid RGB color %q", value)
	}
	rgba, err := hex.DecodeString(hexStr)
	if err != nil {
		return err
	}
	alphaVal := uint8(255)
	hasExplicitAlpha := len(rgba) == 4
	if hasExplicitAlpha {
		alphaVal = rgba[3]
	}
	converted, err := e.currentEditor.RGBColor(color.NRGBA{R: rgba[0], G: rgba[1], B: rgba[2], A: alphaVal})
	if err != nil {
		return err
	}
	if !hasExplicitAlpha {
		converted.Alpha = fill.Alpha
	}
	*fill = *converted
	return nil
}

// editorColorHex 将当前文档纯色转换为浏览器色值
// 入参: value 颜色
// 返回: string 十六进制色值
func (e *businessEngine) editorColorHex(value *ofdgo.FillColor) string {
	converted, err := e.currentEditor.Color(value)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("#%02x%02x%02x", converted.R, converted.G, converted.B)
}

// editorPathScale 获取路径线宽的页面缩放比例
// 入参: object 路径对象
// 返回: float64 缩放比例
func (e *businessEngine) editorPathScale(object ofdgo.PathObject) float64 {
	m := ofdgo.NewMatrix(object.CTM)
	x, y := m.Transform(0, 0)
	ax, ay := m.Transform(1, 0)
	bx, by := m.Transform(0, 1)
	return math.Sqrt(math.Abs((ax-x)*(by-y) - (ay-y)*(bx-x)))
}

// pathStyleFromJS 将浏览器图形样式参数转换为库层样式增量
// 入参: args 填充开关及色值、描边开关及色值、线宽，null保持原值
// 返回: ofdgo.PathStyle 路径样式增量, error 色值解析错误
func (e *businessEngine) pathStyleFromJS(args []platformValue) (ofdgo.PathStyle, error) {
	var style ofdgo.PathStyle
	if !isNilValue(args[0]) {
		fill := args[0].Bool()
		style.Fill = &fill
	}
	if !isNilValue(args[1]) {
		var fillColor ofdgo.FillColor
		if err := e.setEditorColor(&fillColor, args[1].String()); err != nil {
			return ofdgo.PathStyle{}, err
		}
		style.FillColor = &fillColor
	}
	if !isNilValue(args[2]) {
		stroke := args[2].Bool()
		style.Stroke = &stroke
	}
	if !isNilValue(args[3]) {
		var strokeColor ofdgo.StrokeColor
		if err := e.setEditorColor((*ofdgo.FillColor)(&strokeColor), args[3].String()); err != nil {
			return ofdgo.PathStyle{}, err
		}
		style.StrokeColor = &strokeColor
	}
	if !isNilValue(args[4]) {
		width := args[4].Float()
		style.LineWidth = &width
	}
	return style, nil
}

// applyPathExtraStyle 将可选透明度与局部盒渐变合入路径样式增量
// 入参: editor 目标编辑器, style 目标样式增量指针, extra 扩展样式, localBox 路径局部坐标盒
// 返回: error 渐变构造错误
func (e *businessEngine) applyPathExtraStyle(editor *ofdgo.Editor, style *ofdgo.PathStyle, extra pathExtraStyle, localBox ofdgo.Box) error {
	if extra.Alpha != nil {
		a := *extra.Alpha
		style.Alpha = &a
	} else if extra.Opacity != nil {
		a := int(math.Round(*extra.Opacity * 255))
		style.Alpha = &a
	}
	if extra.FillGradient != nil {
		fc, err := editor.GradientFillColor(localBox, *extra.FillGradient)
		if err != nil {
			return err
		}
		style.FillColor = fc
		if style.Fill == nil {
			t := true
			style.Fill = &t
		}
	}
	if extra.StrokeGradient != nil {
		fc, err := editor.GradientFillColor(localBox, *extra.StrokeGradient)
		if err != nil {
			return err
		}
		sc := ofdgo.StrokeColor(*fc)
		style.StrokeColor = &sc
		if style.Stroke == nil {
			t := true
			style.Stroke = &t
		}
	}
	return nil
}

// insertShape 创建标准路径图形，支持可选透明度与线性/径向渐变扩展样式
// 入参: args 页码、图形类型、范围、绘制样式及可选扩展样式与父容器路径
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertShape(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
	if err != nil {
		return nil, err
	}
	kind := ofdgo.ShapeKind(args[1].String())
	path, err := ofdgo.NewShape(kind, box)
	if err != nil {
		return nil, err
	}
	style, err := e.pathStyleFromJS(args[6:])
	if err != nil {
		return nil, err
	}
	scopeArgs := args[11:]
	if len(args) > 11 {
		extra, consumed, hasExtra, extraErr := parsePathExtraStyle(args[11])
		if extraErr != nil {
			return nil, extraErr
		}
		if consumed {
			scopeArgs = args[12:]
		}
		if hasExtra {
			if kind.IsOpen() {
				extra.FillGradient = nil
			}
			localBox := ofdgo.Box{W: max(0.01, math.Abs(box.W)), H: max(0.01, math.Abs(box.H))}
			if b, bErr := ofdgo.ParseBox(path.Boundary); bErr == nil && b.W > 0 && b.H > 0 {
				localBox = ofdgo.Box{W: b.W, H: b.H}
			}
			if err := e.applyPathExtraStyle(e.currentEditor, &style, extra, localBox); err != nil {
				return nil, err
			}
		}
	}
	if kind.IsOpen() {
		fill, stroke := false, true
		style.Fill, style.FillColor, style.Stroke = &fill, nil, &stroke
	}
	updated, err := ofdgo.StylePath(path, style)
	if err != nil {
		return nil, err
	}
	return e.insertEditorObject(page, ofdgo.GraphicObject{Type: "PathObject", PathObject: &updated}, scopeArgs)
}

// updatePathStyle 原子更新选中路径的绘制样式，支持可选透明度与按对象局部盒生成的渐变，自动拦截开放图形填充，保留未修改属性
// 入参: args 页码、对象标识列表、绘制样式及可选扩展样式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) updatePathStyle(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		ids := e.stringsFromJS(args[1])
		style, err := e.pathStyleFromJS(args[2:])
		if err != nil {
			return err
		}
		var extra pathExtraStyle
		hasExtra := false
		if len(args) > 7 {
			var extraErr error
			extra, _, hasExtra, extraErr = parsePathExtraStyle(args[7])
			if extraErr != nil {
				return extraErr
			}
		}
		if len(ids) == 0 {
			if hasExtra && extra.FillGradient == nil && extra.StrokeGradient == nil {
				if err := e.applyPathExtraStyle(e.currentEditor, &style, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
					return err
				}
			}
			return e.currentEditor.UpdatePathStyle(page, ids, style)
		}
		pageContent, pageErr := e.currentEditor.Page(page)
		if pageErr != nil {
			return pageErr
		}
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}
		boxByID := make(map[string]ofdgo.Box, len(ids))
		openByID := make(map[string]bool, len(ids))
		hasOpen := false
		for _, layer := range pageContent.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type == "PathObject" && obj.PathObject != nil && want[obj.PathObject.ID] {
					if b, bErr := ofdgo.ParseBox(obj.PathObject.Boundary); bErr == nil && b.W > 0 && b.H > 0 {
						boxByID[obj.PathObject.ID] = ofdgo.Box{W: b.W, H: b.H}
					}
					if pathObjectIsOpen(obj.PathObject) {
						openByID[obj.PathObject.ID] = true
						hasOpen = true
					}
				}
			}
		}
		needPerItem := hasOpen || (hasExtra && (extra.FillGradient != nil || extra.StrokeGradient != nil))
		if !needPerItem {
			if hasExtra {
				if err := e.applyPathExtraStyle(e.currentEditor, &style, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
					return err
				}
			}
			return e.currentEditor.UpdatePathStyle(page, ids, style)
		}
		return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
			for _, id := range ids {
				itemStyle := style
				itemExtra := extra
				isOpen := openByID[id]
				if isOpen {
					itemExtra.FillGradient = nil
				}
				if hasExtra {
					localBox, ok := boxByID[id]
					if !ok {
						localBox = ofdgo.Box{W: 100, H: 100}
					}
					if err := e.applyPathExtraStyle(editor, &itemStyle, itemExtra, localBox); err != nil {
						return err
					}
				}
				if isOpen {
					fill, stroke := false, true
					itemStyle.Fill, itemStyle.FillColor, itemStyle.Stroke = &fill, nil, &stroke
				}
				if err := editor.UpdatePathStyle(page, []string{id}, itemStyle); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// editorBox 将库层毫米边界传递给画布交互层
// 入参: box 毫米坐标中的矩形范围
// 返回: map[string]any 可直接传递给JavaScript的横纵坐标和宽高
func (e *businessEngine) editorBox(box ofdgo.Box) map[string]any {
	return map[string]any{"x": box.X, "y": box.Y, "width": box.W, "height": box.H}
}

// editorMatrix 将标准CTM转换为浏览器仿射矩阵分量
// 入参: matrix 库层仿射矩阵
// 返回: []any 可直接传递给JavaScript的a、b、c、d、e、f分量，位移单位为毫米
func (e *businessEngine) editorMatrix(matrix ofdgo.Matrix) []any {
	x, y := matrix.Transform(0, 0)
	ax, ay := matrix.Transform(1, 0)
	bx, by := matrix.Transform(0, 1)
	return []any{ax - x, ay - y, bx - x, by - y, x, y}
}

// rotateObjects 按任意角度旋转同页选区，通用几何与历史记录由库负责
// 入参: args 页面索引、对象标识数组和顺时针角度
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) rotateObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.RotateObjectsAngle(args[0].Int(), e.stringsFromJS(args[1]), args[2].Float())
	})
}

// transformObjectsMatrix 对同页选区施加任意可逆仿射变换，生成一次撤销记录
// 入参: args 页面索引、对象标识数组及视口坐标中的6元仿射矩阵分量
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObjectsMatrix(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		matrix, err := e.pageMatrixFromViewport(page, args[2:])
		if err != nil {
			return err
		}
		return e.currentEditor.TransformObjectsMatrix(page, e.stringsFromJS(args[1]), matrix)
	})
}

// flipObjects 镜像同页选区
// 入参: args 页面索引、对象标识数组和镜像轴
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) flipObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.FlipObjects(args[0].Int(), e.stringsFromJS(args[1]), args[2].String())
	})
}

// cropImage 设置图片裁剪范围，保留原始图片数据
// 入参: args 页面索引、对象标识及页面毫米坐标中的横纵坐标和宽高
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) cropImage(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		id := args[1].String()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float()})
		if err != nil {
			return err
		}
		if strings.HasPrefix(id, "signature:") {
			stampPath, err := parseSignatureStampPath(id)
			if err != nil {
				return err
			}
			return e.currentEditor.CropSignatureStamp(page, stampPath, box)
		}
		return e.currentEditor.CropImage(page, id, box)
	})
}

// resetImageCrop 还原跨范围复制图片的会话裁剪或签章外观裁剪，不移除原始及父级裁剪
// 入参: args 页面索引及对象标识
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) resetImageCrop(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page, id := args[0].Int(), args[1].String()
		if strings.HasPrefix(id, "signature:") {
			stampPath, err := parseSignatureStampPath(id)
			if err != nil {
				return err
			}
			return e.currentEditor.ResetSignatureStampCrop(page, stampPath)
		}
		return e.currentEditor.ResetImageCrop(page, id)
	})
}

// fitImage 按原始比例适应或填充图片框
// 入参: args 页面索引、对象标识和适应方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) fitImage(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.FitImage(args[0].Int(), args[1].String(), args[2].String())
	})
}

// preparePreviewOverlayImage 将原始图片字节规整为浏览器可直接显示的预览资源数据及MIME类型
// 入参: ctx 取消Context, rawData 原始图片字节, format 格式扩展名
// 返回: []byte 可显示图片字节, string MIME类型, error 解码或编码错误
func (e *businessEngine) preparePreviewOverlayImage(ctx context.Context, rawData []byte, format string) ([]byte, string, error) {
	if mime, ok := browserNativeImageMIME(format); ok {
		return rawData, mime, nil
	}
	var out bytes.Buffer
	if _, err := ofdgo.RenderImagePreview(ctx, rawData, &out, 4096); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/png", nil
}

// previewImage 在页面副本中显示指定图片或签章的完整未裁剪内容，不改变正文、历史或缓存
// 入参: args 页面索引和图片或签章对象标识
// 返回: any 页面SVG和分离的图片资源, error 错误信息
func (e *businessEngine) previewImage(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	pageIndex := args[0].Int()
	id := args[1].String()
	page, err := e.currentEditor.PageContext(ctx, pageIndex)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "signature:") {
		stampPath, err := parseSignatureStampPath(id)
		if err != nil {
			return nil, err
		}
		pageBox, err := e.editorPageBox(pageIndex)
		if err != nil {
			return nil, err
		}
		detail, err := e.currentEditor.SignatureStampDetail(ctx, pageIndex, stampPath)
		if err != nil {
			return nil, err
		}
		rawData, format, _, err := e.currentEditor.ExportSignatureStampRawImage(ctx, pageIndex, stampPath, 150)
		if err != nil {
			return nil, err
		}
		imgBytes, mime, err := e.preparePreviewOverlayImage(ctx, rawData, format)
		if err != nil {
			return nil, err
		}
		var out bytes.Buffer
		resources, err := e.currentSession.Renderer.RenderToSVGWithObjectsContext(ctx, page, &out)
		if err != nil {
			return nil, err
		}
		imgBox := detail.ImageBounds
		if imgBox.W <= 0 || imgBox.H <= 0 {
			imgBox = detail.Bounds
		}
		mat := ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y).Multiply(ofdgo.MatrixFromValues([6]float64{imgBox.W, 0, 0, imgBox.H, imgBox.X, imgBox.Y}))
		const overlayName = "ofdgo-image-rpreview-uncropped"
		resources.Images = append(resources.Images, ofdgo.SVGImage{Name: overlayName, MIME: mime, Data: imgBytes})
		var stampAlpha *int
		if opacity := e.compatibility.StampOpacity; opacity > 0 && opacity < 100 {
			a := int(math.Round(float64(opacity) * 255 / 100))
			stampAlpha = &a
		}
		baseSVG := stripSVGObjectGroup(out.String(), formatSignatureStampID(stampPath))
		return successResult(map[string]any{"svg": injectSVGOverlayImage(baseSVG, pageBox, mat, overlayName, stampAlpha, e.compatibility.StampBlend == ofdgo.StampBlendMultiply), "images": e.svgImagesToJS(resources.Images)}), nil
	}
	if strings.HasPrefix(id, "template:") || strings.Contains(id, "/") {
		targetPath, err := e.compositePath(id)
		if err != nil {
			return nil, err
		}
		if len(targetPath.Children) == 0 {
			return nil, fmt.Errorf("image object %q not found", id)
		}
		parent := ofdgo.ObjectPath{ID: targetPath.ID, Template: targetPath.Template, Annotation: targetPath.Annotation, Children: slices.Clone(targetPath.Children[:len(targetPath.Children)-1])}
		members, err := e.currentEditor.CompositeObjectsAt(pageIndex, parent, []int{targetPath.Children[len(targetPath.Children)-1]})
		if err != nil {
			return nil, err
		}
		if len(members) == 0 || members[0].Object.Type != "ImageObject" || members[0].Object.ImageObject == nil {
			return nil, fmt.Errorf("object %q is not an image", id)
		}
		member := members[0]
		rawData, format, err := e.currentEditor.ImageDataAt(ctx, pageIndex, parent, member.Object.ImageObject.ResourceID)
		if err != nil {
			return nil, err
		}
		imgBytes, mime, err := e.preparePreviewOverlayImage(ctx, rawData, format)
		if err != nil {
			return nil, err
		}
		pageBox, err := e.editorPageBox(pageIndex)
		if err != nil {
			return nil, err
		}
		var out bytes.Buffer
		resources, err := e.currentSession.Renderer.RenderToSVGWithObjectsContext(ctx, page, &out)
		if err != nil {
			return nil, err
		}
		mat := ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y).Multiply(member.Matrix)
		const overlayName = "ofdgo-image-rpreview-uncropped"
		resources.Images = append(resources.Images, ofdgo.SVGImage{Name: overlayName, MIME: mime, Data: imgBytes})
		baseSVG := stripSVGObjectGroup(out.String(), formatCompositeGroupID(targetPath))
		return successResult(map[string]any{"svg": injectSVGOverlayImage(baseSVG, pageBox, mat, overlayName, member.Object.ImageObject.Alpha, false), "images": e.svgImagesToJS(resources.Images)}), nil
	}
	found := false
	for i := range page.Content.Layer {
		for j := range page.Content.Layer[i].Objects {
			object := &page.Content.Layer[i].Objects[j]
			if object.Type == "ImageObject" && object.ImageObject != nil && object.ImageObject.ID == id {
				object.ImageObject.Clips = nil
				if full, err := object.ImageObject.ImageBounds(); err == nil {
					before, beforeErr := ofdgo.ParseBox(object.ImageObject.Boundary)
					object.ImageObject.Boundary = signatureBoxText(full)
					if beforeErr == nil && (before.X != full.X || before.Y != full.Y) {
						values := ofdgo.NewMatrix(object.ImageObject.CTM).Values()
						if object.ImageObject.CTM == "" {
							values = [6]float64{before.W, 0, 0, before.H, 0, 0}
						}
						values[4] += before.X - full.X
						values[5] += before.Y - full.Y
						object.ImageObject.CTM = ofdgo.MatrixFromValues(values).String()
					}
				}
				found = true
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("image object %q not found", id)
	}
	var out bytes.Buffer
	resources, err := e.currentSession.Renderer.RenderToSVGWithResourcesContext(ctx, page, &out)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"svg": out.String(), "images": e.svgImagesToJS(resources.Images)}), nil
}

// svgImagesToJS 将图片资源以二进制数组传给前端，不使用base64
// 入参: images SVG引用的图片资源
// 返回: []any 图片标识、类型和数据
func (e *businessEngine) svgImagesToJS(images []ofdgo.SVGImage) []any {
	items := make([]any, len(images))
	for i, image := range images {
		items[i] = map[string]any{"name": image.Name, "mime": image.MIME, "bytes": bytesToJS(image.Data)}
	}
	return items
}

// transformObjects 统一移动或缩放选区，生成一次撤销记录
// 入参: args 页面索引、对象标识数组、横纵位移和正缩放比例
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) transformObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		dx, dy, err := e.pageTransformFromViewport(page, args[2].Float(), args[3].Float(), args[4].Float())
		if err != nil {
			return err
		}
		return e.currentEditor.TransformObjects(page, e.stringsFromJS(args[1]), dx, dy, args[4].Float())
	})
}

// alignObjects 对齐选区中的对象
// 入参: args 页面索引、对象标识数组和对齐方式
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) alignObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		paths, err := e.editorTargetPaths(e.stringsFromJS(args[1]))
		if err != nil {
			return err
		}
		return e.currentEditor.ArrangeTargets(args[0].Int(), paths, false, args[2].String())
	})
}

// deleteObjects 一次删除选区中的对象
// 入参: args 页面索引和对象标识数组
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) deleteObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		return e.currentEditor.DeleteObjects(args[0].Int(), e.stringsFromJS(args[1]))
	})
}

// eraseObjectsPath 按页面闭合折线范围擦除对象，保留局部裁剪之外的内容
// 入参: args 页面索引、对象标识数组和坐标点数组
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) eraseObjectsPath(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		points, err := e.pagePointsFromViewport(page, e.pointsFromJS(args[2]))
		if err != nil {
			return err
		}
		return e.currentEditor.EraseObjectsPath(page, e.stringsFromJS(args[1]), points)
	})
}

// pointsFromJS 读取前端页面坐标点数组
// 入参: value 坐标点数组
// 返回: []ofdgo.Point 页面毫米坐标
func (e *businessEngine) pointsFromJS(value platformValue) []ofdgo.Point {
	points := make([]ofdgo.Point, value.Length())
	for i := range points {
		point := value.Index(i)
		points[i] = ofdgo.Point{X: point.Get("x").Float(), Y: point.Get("y").Float()}
	}
	return points
}

// eraseObjects 按页面矩形范围擦除对象，保留局部裁剪之外的内容
// 入参: args 页面索引、对象标识数组和毫米坐标范围
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) eraseObjects(args []platformValue) (any, error) {
	return e.changeObjects(func() error {
		page := args[0].Int()
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{
			X: args[2].Float(), Y: args[3].Float(), W: args[4].Float(), H: args[5].Float(),
		})
		if err != nil {
			return err
		}
		return e.currentEditor.EraseObjects(page, e.stringsFromJS(args[1]), box)
	})
}

// changeObjects 提交库层批量操作，无修改时复用当前预览
// 入参: apply 待执行的编辑操作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeObjects(apply func() error) (any, error) {
	return e.changeAtomicObjects(func() error {
		return e.currentEditor.Transaction(func(*ofdgo.Editor) error { return apply() })
	})
}

// changeAtomicObjects 执行库层原子操作，按文档版本更新预览
// 入参: apply 已具备事务保证的编辑操作
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) changeAtomicObjects(apply func() error) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	revision := e.currentEditor.Revision()
	fontRevision := e.currentEditor.FontRevision()
	if err := apply(); err != nil {
		return nil, err
	}
	if e.currentEditor.Revision() == revision && e.currentEditor.FontRevision() == fontRevision {
		return e.editorSummary(), nil
	}
	return e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
}

// insertSVG 将SVG源码解析为原生OFD矢量复合对象并插入指定页面
// 入参: args 页码、SVG源码文本、横纵坐标毫米、目标宽高毫米及可选字体标识与字体字节
// 返回: any 文档信息及选中对象, error 解析、超集特性、缺字或提交错误
func (e *businessEngine) insertSVG(args []platformValue) (any, error) {
	if len(args) < 5 {
		return nil, fmt.Errorf("missing insert svg arguments")
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	page := args[0].Int()
	svgText := optionalString(args[1])
	if strings.TrimSpace(svgText) == "" {
		return nil, fmt.Errorf("svg content is empty")
	}
	if args[2].Type() != platformTypeNumber || args[3].Type() != platformTypeNumber || args[4].Type() != platformTypeNumber {
		return nil, fmt.Errorf("invalid svg placement")
	}
	x, y, width := args[2].Float(), args[3].Float(), args[4].Float()
	height := 0.0
	if len(args) > 5 && args[5].Type() == platformTypeNumber {
		height = args[5].Float()
	}
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) || math.IsNaN(width) || math.IsInf(width, 0) || math.IsNaN(height) || math.IsInf(height, 0) || width < 0 || height < 0 {
		return nil, fmt.Errorf("invalid svg placement")
	}
	fontID := ""
	if len(args) > 6 {
		fontID = strings.TrimSpace(optionalString(args[6]))
	}
	var fontData []byte
	if len(args) > 7 && !isNilValue(args[7]) {
		data, err := e.bytesFromJS(args[7])
		if err != nil {
			return nil, err
		}
		fontData = data
	}
	content, err := e.currentSession.pageContent(page)
	if err != nil {
		return nil, err
	}
	pageBox, err := e.currentSession.pageBox(page, content)
	if err != nil {
		return nil, err
	}
	var id string
	result, err := e.changeObjects(func() error {
		ctx := e.operationContext()
		resolvedFont := fontID
		if len(fontData) > 0 {
			added, addErr := e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if addErr != nil {
				return addErr
			}
			resolvedFont = added
		}
		targetBox := ofdgo.Box{X: max(0, x) + pageBox.X, Y: max(0, y) + pageBox.Y, W: width, H: height}
		addedID, addErr := e.currentEditor.AddSVGContext(ctx, page, targetBox, []byte(svgText), ofdgo.SVGOptions{Font: resolvedFont})
		if addErr != nil {
			return addErr
		}
		id = addedID
		return nil
	})
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{id}}, nil
}

// insertImage 按原始比例创建图片对象，支持传入二进制图片数据或复用已有图片资源标识
// 入参: args 页码、图片数据或资源标识、横纵坐标和宽度
// 返回: any 文档信息, error 错误信息
func (e *businessEngine) insertImage(args []platformValue) (any, error) {
	if len(args) < 5 {
		return nil, fmt.Errorf("missing insert image arguments")
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if args[2].Type() != platformTypeNumber || args[3].Type() != platformTypeNumber || args[4].Type() != platformTypeNumber {
		return nil, fmt.Errorf("invalid svg placement")
	}
	x, y, width := args[2].Float(), args[3].Float(), args[4].Float()
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) || math.IsNaN(width) || math.IsInf(width, 0) || width <= 0 {
		return nil, fmt.Errorf("invalid image placement")
	}
	reuseResourceID := ""
	var data []byte
	if args[1].Type() == platformTypeString {
		reuseResourceID = strings.TrimSpace(args[1].String())
		if reuseResourceID == "" {
			return nil, fmt.Errorf("missing image resource id")
		}
	} else {
		var err error
		data, err = e.bytesFromJS(args[1])
		if err != nil {
			return nil, err
		}
	}
	page := args[0].Int()
	content, err := e.currentSession.pageContent(page)
	if err != nil {
		return nil, err
	}
	pageBox, err := e.currentSession.pageBox(page, content)
	if err != nil {
		return nil, err
	}
	var id string
	if err := e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		resourceID := reuseResourceID
		if resourceID == "" {
			var err error
			resourceID, err = editor.AddImage(data)
			if err != nil {
				return err
			}
		}
		size, err := editor.ImageSize(resourceID)
		if err != nil {
			return err
		}
		if size.X <= 0 || size.Y <= 0 {
			return fmt.Errorf("invalid image dimensions")
		}
		box := ofdgo.Box{X: x, Y: y, W: width, H: width * float64(size.Y) / float64(size.X)}
		if box.X < 0 {
			box.X = 0
		}
		if box.X >= pageBox.W {
			box.X = math.Max(0, pageBox.W-math.Min(box.W, pageBox.W))
		}
		if availW := pageBox.W - box.X; box.W > availW {
			box.H *= availW / box.W
			box.W = availW
		}
		if box.Y < 0 {
			box.Y = 0
		}
		if box.Y >= pageBox.H {
			box.Y = math.Max(0, pageBox.H-math.Min(box.H, pageBox.H))
		}
		if height := pageBox.H - box.Y; box.H > height {
			box.W *= height / box.H
			box.H = height
		}
		box.X += pageBox.X
		box.Y += pageBox.Y
		object := ofdgo.GraphicObject{Type: "ImageObject", ImageObject: &ofdgo.ImageObject{
			ResourceID: resourceID, Boundary: webuiBoxString(box),
		}}
		id, err = e.addEditorObject(page, object, args[5:])
		return err
	}); err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// addEditorObject 向页面或指定复合范围写入对象并返回稳定选区标识
// 入参: page 页码, object 新对象, scope 可选父路径
// 返回: string 选区标识, error 错误信息
func (e *businessEngine) addEditorObject(page int, object ofdgo.GraphicObject, scope []platformValue) (string, error) {
	if len(scope) > 0 {
		if key := optionalString(scope[0]); key != "" {
			path, err := e.compositePath(key)
			if err != nil {
				return "", err
			}
			index, err := e.currentEditor.AddCompositeObject(page, path, object)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s/%d", key, index), nil
		}
	}
	return e.currentEditor.AddObject(page, object)
}

// insertEditorObject 复用顶层和内部范围插入流程，返回稳定选区
// 入参: page 页码, object 新对象, scope 可选父路径
// 返回: any 文档信息及新选区, error 错误信息
func (e *businessEngine) insertEditorObject(page int, object ofdgo.GraphicObject, scope []platformValue) (any, error) {
	id, err := e.addEditorObject(page, object, scope)
	if err != nil {
		return nil, err
	}
	info, err := e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
	return editorSelectionInfo{info, []string{id}}, err
}

// editorOperationProgress 节流长操作检查点并向浏览器让出执行，保证阶段开始和结束可取消
// 入参: callback 浏览器进度回调
// 返回: func(string, int, int) error 进度回调
func (e *businessEngine) editorOperationProgress(callback platformValue) func(string, int, int) error {
	var lastStage string
	var lastProgress time.Time
	return func(stage string, completed, total int) error {
		if stage == lastStage && (total == 0 || completed != total) && time.Since(lastProgress) < 32*time.Millisecond {
			return nil
		}
		lastStage, lastProgress = stage, time.Now()
		return awaitExport(e.operationContext(), callback, stage, completed, total)
	}
}

// editorTable 将表格复合图元升格为浏览器可交互的表格对象描述
// 入参: item 浏览器对象, object 标准复合图元, table 表格模型, index 页面索引, frame 局部逻辑框, matrix 视口变换矩阵, layout 排版几何
func (e *businessEngine) editorTable(item map[string]any, object ofdgo.GraphicObject, table ofdgo.Table, index int, frame ofdgo.Box, matrix ofdgo.Matrix, layout ofdgo.TableLayout) {
	e.editorTableScoped(item, object, table, index, 0, frame, matrix, layout, "", nil)
}

// editorTableScoped 按指定模板或页面字体作用域将表格复合图元升格为浏览器可交互的表格对象描述
// 入参: item 浏览器对象, object 标准复合图元, table 表格模型, index 页面索引, revision 编辑器修订版本, frame 局部逻辑框, matrix 视口变换矩阵, layout 排版几何, templateID 模板标识, tplLookup 可选模板字体查询器
func (e *businessEngine) editorTableScoped(item map[string]any, object ofdgo.GraphicObject, table ofdgo.Table, index int, revision uint64, frame ofdgo.Box, matrix ofdgo.Matrix, layout ofdgo.TableLayout, templateID string, tplLookup func(string) string) {
	defBorder := table.Style.Border
	if defBorder.Style == "" {
		defBorder.Style = ofdgo.TableBorderSolid
	}
	if defBorder.Style != ofdgo.TableBorderNone {
		if defBorder.Width <= 0 {
			defBorder.Width = defaultTableBorderWidthMM
		}
		if defBorder.Color == "" {
			defBorder.Color = defaultTableBorderRGB
		}
	}
	defHex := defaultTableBorderHex
	if defBorder.Color != "" && defBorder.Color != defaultTableBorderRGB {
		defHex = e.richTextColorHex(defBorder.Color)
	}
	defSide := newTableBorderNoneMap()
	if defBorder.Style != ofdgo.TableBorderNone {
		defSide = map[string]any{"visible": true, "style": string(defBorder.Style), "width": defBorder.Width, "color": defHex}
	}
	bounds := matrix.TransformBox(frame)
	cells := make([]any, 0, len(layout.Cells))
	fontNames := make(map[string]string)
	for _, cl := range layout.Cells {
		cell := table.Cells[cl.Row][cl.Col]
		var format ofdgo.TextFormat
		if len(cell.Content.Runs) > 0 {
			format = cell.Content.Runs[0].Format
		}
		fontName, ok := fontNames[format.Font]
		if !ok {
			fontName = e.resolveFontName(index, revision, templateID, format.Font, tplLookup)
			fontNames[format.Font] = fontName
		}
		bg := ""
		if cell.Background != "" {
			bg = e.richTextColorHex(cell.Background)
		}
		textBG := ""
		if format.Background != "" {
			textBG = e.richTextColorHex(format.Background)
		}
		borderSummary, borderSides := effectiveCellBorders(cell, defBorder, defHex, defSide, e.richTextColorHex)
		cells = append(cells, map[string]any{
			"row":           cl.Row,
			"col":           cl.Col,
			"rowSpan":       cl.RowSpan,
			"colSpan":       cl.ColSpan,
			"x":             cl.Box.X,
			"y":             cl.Box.Y,
			"width":         cl.Box.W,
			"height":        cl.Box.H,
			"contentX":      cl.ContentBox.X,
			"contentY":      cl.ContentBox.Y,
			"contentWidth":  cl.ContentBox.W,
			"contentHeight": cl.ContentBox.H,
			"textHeight":    cl.ContentHeight,
			"background":    bg,
			"valign":        string(cell.VAlign),
			"border":        borderSummary,
			"borders":       borderSides,
			"text":          cell.Content.Text(),
			"richText":      e.browserRichText(cell.Content),
			"font":          format.Font,
			"fontName":      fontName,
			"size":          format.Size,
			"color":         e.richTextColorHex(format.Color),
			"bold":          format.Bold,
			"italic":        format.Italic,
			"underline":     format.Underline,
			"strikeout":     format.Strikeout,
			"shadow":        format.Shadow,
			"textBg":        textBG,
			"align":         cell.Content.Layout.Align,
			"lineHeight":    cell.Content.Layout.LineHeight,
			"letterSpacing": cell.Content.Layout.LetterSpacing,
		})
	}
	autoHeights := make([]bool, len(table.Rows))
	headers := make([]bool, len(table.Rows))
	for i, row := range table.Rows {
		autoHeights[i] = row.AutoHeight
		headers[i] = row.Header
	}
	pad := table.Style.Padding
	valign := string(table.Style.VAlign)
	if valign == "" {
		valign = string(ofdgo.TableVAlignMiddle)
	}
	preset := string(table.Style.Preset)
	if preset == "" {
		preset = string(ofdgo.TablePresetGrid)
	}
	delete(item, "contours")
	item["actualType"], item["type"] = object.Type, "TableObject"
	item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
	item["bounds"] = e.editorBox(bounds)
	item["table"] = map[string]any{
		"rows":        len(table.Rows),
		"cols":        len(table.Columns),
		"width":       layout.Width,
		"height":      layout.Height,
		"colOffsets":  layout.ColOffsets,
		"colWidths":   layout.ColWidths,
		"rowOffsets":  layout.RowOffsets,
		"rowHeights":  layout.RowHeights,
		"autoHeights": autoHeights,
		"headers":     headers,
		"matrix":      e.editorMatrix(matrix),
		"style": map[string]any{
			"border": map[string]any{
				"style": string(defBorder.Style),
				"width": defBorder.Width,
				"color": defHex,
			},
			"padding": map[string]any{
				"top":    pad.Top,
				"right":  pad.Right,
				"bottom": pad.Bottom,
				"left":   pad.Left,
			},
			"valign": valign,
			"preset": preset,
		},
		"cells": cells,
	}
	capabilities := item["capabilities"].(map[string]any)
	capabilities["children"], capabilities["ungroup"] = false, false
	capabilities["table"], capabilities["stretch"], capabilities["paint"] = true, true, true
	if capabilities["reasonCode"] == string(ofdgo.EditUnsupportedObject) && capabilities["transform"] == true && capabilities["copy"] == true {
		delete(capabilities, "reason")
		delete(capabilities, "reasonCode")
	}
}

// tableNoopResult 在空操作短路前校验编辑态与目标表格存在性并返回当前选区摘要
// 入参: page 页面索引, id 表格对象标识
// 返回: any 文档信息及表格选区, error 未处于编辑态或目标表格无效
func (e *businessEngine) tableNoopResult(page int, id string) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	path, err := e.compositePath(id)
	if err != nil {
		return nil, err
	}
	if _, err := e.currentEditor.TableAt(page, path); err != nil {
		return nil, err
	}
	return tableSelectionResult(e.editorSummary(), nil, id)
}

// insertTable 创建结构化表格并返回选中对象信息
// 入参: args 页码、横坐标、纵坐标、宽度、行数、列数、预设样式、表头开关、行高模式、纵距、横距、字体标识、字体数据、字号、字色
// 返回: any 文档信息及新表格选中标识, error 错误信息
func (e *businessEngine) insertTable(args []platformValue) (any, error) {
	if len(args) < 12 {
		return nil, fmt.Errorf("missing table insert arguments")
	}
	page := args[0].Int()
	x, y, width := args[1].Float(), args[2].Float(), args[3].Float()
	rows, cols := args[4].Int(), args[5].Int()
	if rows < 1 || cols < 1 {
		return nil, fmt.Errorf("table dimensions must be positive: %dx%d", rows, cols)
	}
	preset := ofdgo.TablePreset(optionalString(args[6]))
	if preset == "" {
		preset = ofdgo.TablePresetGrid
	}
	header := optionalBool(args[7])
	autoHeight := optionalString(args[8]) != "fixed"
	var padV, padH float64
	var hasPadV, hasPadH bool
	if args[9].Type() == platformTypeNumber {
		if v := args[9].Float(); !math.IsInf(v, 0) && v >= 0 {
			padV, hasPadV = v, true
		}
	}
	if args[10].Type() == platformTypeNumber {
		if v := args[10].Float(); !math.IsInf(v, 0) && v >= 0 {
			padH, hasPadH = v, true
		}
	}
	fontID := optionalString(args[11])
	var fontData []byte
	if len(args) > 12 && !isNilValue(args[12]) {
		var err error
		fontData, err = e.bytesFromJS(args[12])
		if err != nil {
			return nil, err
		}
	}
	if fontID == "" && len(fontData) == 0 {
		return nil, fmt.Errorf("table requires a font")
	}
	var size float64
	if len(args) > 13 && args[13].Type() == platformTypeNumber {
		if sizeVal := args[13].Float(); sizeVal > 0 && !math.IsInf(sizeVal, 0) {
			size = sizeVal
		}
	}
	var color string
	if len(args) > 14 {
		if hexColor := optionalString(args[14]); hexColor != "" {
			parsed, err := parseBrowserRGB(hexColor)
			if err != nil {
				return nil, err
			}
			color = parsed
		}
	}
	var id string
	result, err := e.changeObjects(func() error {
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: x, Y: y, W: width, H: 10})
		if err != nil {
			return err
		}
		if len(fontData) > 0 {
			fontID, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
		}
		table := ofdgo.NewTable(rows, cols, box.W, ofdgo.TextFormat{Font: fontID, Size: size, Color: color})
		for i := range table.Rows {
			table.Rows[i].AutoHeight = autoHeight
		}
		if hasPadV {
			table.Style.Padding.Top, table.Style.Padding.Bottom = padV, padV
		}
		if hasPadH {
			table.Style.Padding.Left, table.Style.Padding.Right = padH, padH
		}
		if err := table.ApplyPreset(preset, header); err != nil {
			return err
		}
		id, err = e.currentEditor.AddTable(page, ofdgo.Point{X: box.X, Y: box.Y}, table)
		return err
	})
	return tableSelectionResult(result, err, id)
}

// tableAction 执行表格结构、尺寸、清空、粘贴与设置操作
// 入参: args 页码、表格标识、动作名、负载JSON
// 返回: any 文档信息及选中对象, error 错误信息
func (e *businessEngine) tableAction(args []platformValue) (any, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("missing table action arguments")
	}
	page, id, action := args[0].Int(), args[1].String(), args[2].String()
	path, err := e.compositePath(id)
	if err != nil {
		return nil, err
	}
	if action == "deleteTable" {
		return e.changeObjects(func() error {
			return e.currentEditor.DeleteTableAt(page, path)
		})
	}
	raw := "{}"
	if len(args) > 3 {
		if value := optionalString(args[3]); value != "" {
			raw = value
		}
	}
	var payload struct {
		Row            int               `json:"row"`
		Col            int               `json:"col"`
		StartRow       int               `json:"startRow"`
		StartCol       int               `json:"startCol"`
		EndRow         int               `json:"endRow"`
		EndCol         int               `json:"endCol"`
		X              float64           `json:"x"`
		Y              float64           `json:"y"`
		Width          float64           `json:"width"`
		Height         float64           `json:"height"`
		KeepTotalWidth bool              `json:"keepTotalWidth"`
		Rows           int               `json:"rows"`
		Cols           int               `json:"cols"`
		AutoHeight     *bool             `json:"autoHeight"`
		PadV           *float64          `json:"padV"`
		PadH           *float64          `json:"padH"`
		Header         *bool             `json:"header"`
		Preset         ofdgo.TablePreset `json:"preset"`
		Grid           [][]string        `json:"grid"`
		Cells          []struct {
			Row  int    `json:"row"`
			Col  int    `json:"col"`
			Text string `json:"text"`
		} `json:"cells"`
		Range ofdgo.TableCellRange `json:"range"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	if action == "pasteCells" {
		if payload.StartRow < 0 || payload.StartCol < 0 {
			return nil, fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
		}
		hasPasteCell := false
		maxRowOffset, maxColOffset := -1, -1
		for dr, line := range payload.Grid {
			if len(line) == 0 {
				continue
			}
			hasPasteCell = true
			maxRowOffset = dr
			if len(line)-1 > maxColOffset {
				maxColOffset = len(line) - 1
			}
		}
		if !hasPasteCell {
			return e.tableNoopResult(page, id)
		}
		if err := e.requireActiveEditor(); err != nil {
			return nil, err
		}
		cur, err := e.currentEditor.TableAt(page, path)
		if err != nil {
			return nil, err
		}
		if payload.StartRow >= cur.RowCount() || payload.StartCol >= cur.ColCount() {
			return nil, fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
		}
		targetRows := max(cur.RowCount(), payload.StartRow+maxRowOffset+1)
		targetCols := max(cur.ColCount(), payload.StartCol+maxColOffset+1)
		if targetRows == cur.RowCount() && targetCols == cur.ColCount() {
			hasWritable := false
			for dr, line := range payload.Grid {
				if len(line) == 0 {
					continue
				}
				tr := payload.StartRow + dr
				for dc := range line {
					if !cur.Cells[tr][payload.StartCol+dc].Covered {
						hasWritable = true
						break
					}
				}
				if hasWritable {
					break
				}
			}
			if !hasWritable {
				return e.tableNoopResult(page, id)
			}
		}
	}
	if action == "settings" {
		if payload.Rows < 0 || payload.Cols < 0 {
			return nil, fmt.Errorf("invalid table dimensions: rows=%d cols=%d", payload.Rows, payload.Cols)
		}
		if payload.Rows == 0 && payload.Cols == 0 && payload.AutoHeight == nil && payload.PadV == nil && payload.PadH == nil && payload.Preset == "" && payload.Header == nil {
			return e.tableNoopResult(page, id)
		}
	}
	result, err := e.changeObjects(func() error {
		switch action {
		case "insertRow":
			return e.currentEditor.InsertTableRowAt(page, path, payload.Row)
		case "deleteRows":
			return e.currentEditor.DeleteTableRowsAt(page, path, payload.StartRow, payload.EndRow)
		case "insertCol":
			return e.currentEditor.InsertTableColumnAt(page, path, payload.Col, payload.Width)
		case "deleteCols":
			return e.currentEditor.DeleteTableColumnsAt(page, path, payload.StartCol, payload.EndCol)
		case "merge":
			return e.currentEditor.MergeTableCellsAt(page, path, payload.Range)
		case "split":
			return e.currentEditor.SplitTableCellAt(page, path, payload.Row, payload.Col)
		case "resizeCol":
			return e.currentEditor.ResizeTableColumnAt(page, path, payload.Col, payload.Width, payload.KeepTotalWidth)
		case "resizeRow":
			return e.currentEditor.ResizeTableRowAt(page, path, payload.Row, payload.Height)
		case "resizeTable":
			return e.currentEditor.ResizeTableFrameAt(page, path, ofdgo.Box{X: payload.X, Y: payload.Y, W: payload.Width, H: payload.Height})
		case "distributeCols":
			return e.currentEditor.DistributeTableColumnsAt(page, path)
		case "distributeRows":
			return e.currentEditor.DistributeTableRowsAt(page, path)
		case "preset":
			header := payload.Header != nil && *payload.Header
			return e.currentEditor.ApplyTablePresetAt(page, path, payload.Preset, header)
		case "clearCells":
			return e.currentEditor.MutateTableAt(page, path, func(t *ofdgo.Table) error {
				norm, err := t.ExpandRange(payload.Range)
				if err != nil {
					return err
				}
				for r := norm.StartRow; r <= norm.EndRow; r++ {
					for c := norm.StartCol; c <= norm.EndCol; c++ {
						if !t.Cells[r][c].Covered {
							if err := t.SetCellText(r, c, "", ofdgo.TextFormat{}); err != nil {
								return err
							}
						}
					}
				}
				return nil
			})
		case "updateCells":
			return e.currentEditor.MutateTableAt(page, path, func(t *ofdgo.Table) error {
				for _, item := range payload.Cells {
					if item.Row < 0 || item.Row >= t.RowCount() || item.Col < 0 || item.Col >= t.ColCount() {
						return fmt.Errorf("table cell (%d,%d) out of range", item.Row, item.Col)
					}
					if t.Cells[item.Row][item.Col].Covered {
						continue
					}
					if err := t.SetCellText(item.Row, item.Col, item.Text, ofdgo.TextFormat{}); err != nil {
						return err
					}
				}
				return nil
			})
		case "pasteCells":
			return e.currentEditor.MutateTableAt(page, path, func(t *ofdgo.Table) error {
				if payload.StartRow < 0 || payload.StartRow >= t.RowCount() || payload.StartCol < 0 || payload.StartCol >= t.ColCount() {
					return fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
				}
				for dr, line := range payload.Grid {
					if len(line) == 0 {
						continue
					}
					tr := payload.StartRow + dr
					for tr >= t.RowCount() {
						if err := t.InsertRow(t.RowCount(), -1); err != nil {
							return err
						}
					}
					for dc, text := range line {
						tc := payload.StartCol + dc
						for tc >= t.ColCount() {
							if err := t.InsertColumn(t.ColCount(), 0); err != nil {
								return err
							}
						}
						if t.Cells[tr][tc].Covered {
							continue
						}
						if err := t.SetCellText(tr, tc, text, ofdgo.TextFormat{}); err != nil {
							return err
						}
					}
				}
				return nil
			})
		case "settings":
			return e.currentEditor.MutateTableAt(page, path, func(t *ofdgo.Table) error {
				if payload.Rows > 0 {
					for t.RowCount() < payload.Rows {
						if err := t.InsertRow(t.RowCount(), -1); err != nil {
							return err
						}
					}
					if t.RowCount() > payload.Rows {
						if err := t.DeleteRows(payload.Rows, t.RowCount()-1); err != nil {
							return err
						}
					}
				}
				if payload.Cols > 0 {
					for t.ColCount() < payload.Cols {
						if err := t.InsertColumn(t.ColCount(), 0); err != nil {
							return err
						}
					}
					if t.ColCount() > payload.Cols {
						if err := t.DeleteColumns(payload.Cols, t.ColCount()-1); err != nil {
							return err
						}
					}
				}
				if payload.AutoHeight != nil {
					for i := range t.Rows {
						t.Rows[i].AutoHeight = *payload.AutoHeight
					}
				}
				if payload.PadV != nil || payload.PadH != nil {
					if payload.PadV != nil {
						t.Style.Padding.Top, t.Style.Padding.Bottom = *payload.PadV, *payload.PadV
					}
					if payload.PadH != nil {
						t.Style.Padding.Left, t.Style.Padding.Right = *payload.PadH, *payload.PadH
					}
					for r := range t.Cells {
						for c := range t.Cells[r] {
							t.Cells[r][c].Padding = nil
						}
					}
				}
				if payload.Preset != "" {
					header := len(t.Rows) > 0 && t.Rows[0].Header
					if payload.Header != nil {
						header = *payload.Header
					}
					if err := t.ApplyPreset(payload.Preset, header); err != nil {
						return err
					}
				} else if payload.Header != nil && len(t.Rows) > 0 {
					header := *payload.Header
					t.Rows[0].Header = header
					for c := range t.Cells[0] {
						cell := &t.Cells[0][c]
						if cell.Covered {
							continue
						}
						for i := range cell.Content.Runs {
							cell.Content.Runs[i].Format.Bold = header
						}
						if err := t.SetCellRichText(0, c, cell.Content); err != nil {
							return err
						}
					}
				}
				return nil
			})
		default:
			return fmt.Errorf("unsupported table action %q", action)
		}
	})
	return tableSelectionResult(result, err, id)
}

// tableCellRichText 更新单个表格单元格的富文本内容，支持导入新增字体
// 入参: args 页码、表格标识、行索引、列索引、富文本JSON、可选字体集合
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) tableCellRichText(args []platformValue) (any, error) {
	if len(args) < 5 {
		return nil, fmt.Errorf("missing table cell rich text arguments")
	}
	value, err := e.readRichText(args[4])
	if err != nil {
		return nil, err
	}
	page, id, row, col := args[0].Int(), args[1].String(), args[2].Int(), args[3].Int()
	path, err := e.compositePath(id)
	if err != nil {
		return nil, err
	}
	result, err := e.changeObjects(func() error {
		if len(args) > 5 {
			if err := e.importRichTextFonts(&value, args[5]); err != nil {
				return err
			}
		}
		return e.currentEditor.SetTableCellRichTextAt(page, path, row, col, value)
	})
	return tableSelectionResult(result, err, id)
}

// styleTableCells 批量修改表格选区单元格的底纹、边框、内边距与垂直对齐
// 入参: args 页码、表格标识、选区JSON、样式JSON
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) styleTableCells(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing table cell style arguments")
	}
	page, id := args[0].Int(), args[1].String()
	var cellRange ofdgo.TableCellRange
	if err := json.Unmarshal([]byte(args[2].String()), &cellRange); err != nil {
		return nil, err
	}
	var raw struct {
		Background  *string                   `json:"background"`
		VAlign      *ofdgo.TableVerticalAlign `json:"valign"`
		BorderScope ofdgo.TableBorderScope    `json:"borderScope"`
		BorderStyle ofdgo.TableBorderStyle    `json:"borderStyle"`
		BorderWidth float64                   `json:"borderWidth"`
		BorderColor string                    `json:"borderColor"`
		Borders     *struct {
			Top    *rawTableBorderSide `json:"top"`
			Right  *rawTableBorderSide `json:"right"`
			Bottom *rawTableBorderSide `json:"bottom"`
			Left   *rawTableBorderSide `json:"left"`
			InnerH *rawTableBorderSide `json:"innerH"`
			InnerV *rawTableBorderSide `json:"innerV"`
		} `json:"borders"`
		Padding *ofdgo.TablePadding `json:"padding"`
	}
	if err := json.Unmarshal([]byte(args[3].String()), &raw); err != nil {
		return nil, err
	}
	update := ofdgo.TableCellStyleUpdate{
		VAlign:      raw.VAlign,
		Padding:     raw.Padding,
		BorderScope: raw.BorderScope,
	}
	if raw.Background != nil {
		bg, err := parseBrowserRGB(*raw.Background)
		if err != nil {
			return nil, err
		}
		update.Background = &bg
	}
	if raw.BorderStyle == ofdgo.TableBorderNone || raw.BorderScope == ofdgo.TableBorderScopeNone {
		if raw.BorderStyle == ofdgo.TableBorderNone {
			update.Border = &ofdgo.TableBorder{Style: ofdgo.TableBorderNone}
		}
	} else if raw.BorderStyle != "" || raw.BorderWidth != 0 || raw.BorderColor != "" {
		bc, err := parseBrowserRGB(raw.BorderColor)
		if err != nil {
			return nil, err
		}
		update.Border = &ofdgo.TableBorder{
			Style: raw.BorderStyle,
			Width: raw.BorderWidth,
			Color: bc,
		}
	}
	if raw.Borders != nil {
		var sides ofdgo.TableBorderSides
		var err error
		if sides.Top, err = parseRawTableBorderSide(raw.Borders.Top); err != nil {
			return nil, err
		}
		if sides.Right, err = parseRawTableBorderSide(raw.Borders.Right); err != nil {
			return nil, err
		}
		if sides.Bottom, err = parseRawTableBorderSide(raw.Borders.Bottom); err != nil {
			return nil, err
		}
		if sides.Left, err = parseRawTableBorderSide(raw.Borders.Left); err != nil {
			return nil, err
		}
		if sides.InnerH, err = parseRawTableBorderSide(raw.Borders.InnerH); err != nil {
			return nil, err
		}
		if sides.InnerV, err = parseRawTableBorderSide(raw.Borders.InnerV); err != nil {
			return nil, err
		}
		if sides.Top != nil || sides.Right != nil || sides.Bottom != nil || sides.Left != nil || sides.InnerH != nil || sides.InnerV != nil {
			update.Borders = &sides
		}
	}
	if update.Background == nil && update.VAlign == nil && update.Padding == nil && update.BorderScope == "" && update.Border == nil && update.Borders == nil {
		return e.tableNoopResult(page, id)
	}
	path, err := e.compositePath(id)
	if err != nil {
		return nil, err
	}
	result, err := e.changeObjects(func() error {
		return e.currentEditor.StyleTableCellsAt(page, path, cellRange, update)
	})
	return tableSelectionResult(result, err, id)
}

// formatTableCells 批量修改表格选区单元格的文字和段落格式
// 入参: args 页码、表格标识、选区JSON、格式JSON、可选字体字节
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) formatTableCells(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing table cell format arguments")
	}
	page, id := args[0].Int(), args[1].String()
	var cellRange ofdgo.TableCellRange
	if err := json.Unmarshal([]byte(args[2].String()), &cellRange); err != nil {
		return nil, err
	}
	var raw struct {
		Font          *string  `json:"font"`
		Size          *float64 `json:"size"`
		Color         *string  `json:"color"`
		Bold          *bool    `json:"bold"`
		Italic        *bool    `json:"italic"`
		Underline     *bool    `json:"underline"`
		Strikeout     *bool    `json:"strikeout"`
		Shadow        *bool    `json:"shadow"`
		Background    *string  `json:"background"`
		Align         *string  `json:"align"`
		LineHeight    *float64 `json:"lineHeight"`
		LetterSpacing *float64 `json:"letterSpacing"`
	}
	if err := json.Unmarshal([]byte(args[3].String()), &raw); err != nil {
		return nil, err
	}
	var fontData []byte
	if len(args) > 4 && !isNilValue(args[4]) {
		var err error
		fontData, err = e.bytesFromJS(args[4])
		if err != nil {
			return nil, err
		}
	}
	if raw.Size != nil && *raw.Size <= 0 {
		return nil, fmt.Errorf("invalid table font size")
	}
	if len(fontData) == 0 && raw.Font != nil && strings.TrimSpace(*raw.Font) == "" {
		return nil, fmt.Errorf("invalid table font")
	}
	if raw.Color != nil && *raw.Color == "" {
		return nil, fmt.Errorf("invalid table text color")
	}
	hasChange := len(fontData) > 0 || raw.Font != nil || raw.Size != nil || raw.Color != nil || raw.Bold != nil || raw.Italic != nil || raw.Underline != nil || raw.Strikeout != nil || raw.Shadow != nil || raw.Background != nil || raw.Align != nil || raw.LineHeight != nil || raw.LetterSpacing != nil
	if !hasChange {
		return e.tableNoopResult(page, id)
	}
	var fontID string
	hasFont := false
	if raw.Font != nil {
		fontID, hasFont = strings.TrimSpace(*raw.Font), true
	}
	var colorValue string
	if raw.Color != nil {
		parsed, err := parseBrowserRGB(*raw.Color)
		if err != nil {
			return nil, err
		}
		colorValue = parsed
	}
	var bgValue string
	if raw.Background != nil {
		parsed, err := parseBrowserRGB(*raw.Background)
		if err != nil {
			return nil, err
		}
		bgValue = parsed
	}
	path, err := e.compositePath(id)
	if err != nil {
		return nil, err
	}
	result, err := e.changeObjects(func() error {
		if len(fontData) > 0 {
			added, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
			fontID, hasFont = added, true
		}
		return e.currentEditor.MutateTableAt(page, path, func(t *ofdgo.Table) error {
			norm, err := t.ExpandRange(cellRange)
			if err != nil {
				return err
			}
			for r := norm.StartRow; r <= norm.EndRow; r++ {
				for c := norm.StartCol; c <= norm.EndCol; c++ {
					cell := &t.Cells[r][c]
					if cell.Covered {
						continue
					}
					for i := range cell.Content.Runs {
						f := &cell.Content.Runs[i].Format
						if hasFont {
							f.Font = fontID
						}
						if raw.Size != nil {
							f.Size = *raw.Size
						}
						if raw.Color != nil {
							f.Color = colorValue
						}
						if raw.Bold != nil {
							f.Bold = *raw.Bold
						}
						if raw.Italic != nil {
							f.Italic = *raw.Italic
						}
						if raw.Underline != nil {
							f.Underline = *raw.Underline
						}
						if raw.Strikeout != nil {
							f.Strikeout = *raw.Strikeout
						}
						if raw.Shadow != nil {
							f.Shadow = *raw.Shadow
						}
						if raw.Background != nil {
							f.Background = bgValue
						}
					}
					if raw.Align != nil {
						cell.Content.Layout.Align = strings.TrimSpace(*raw.Align)
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].Align = ""
						}
					}
					if raw.LineHeight != nil {
						cell.Content.Layout.LineHeight = *raw.LineHeight
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].LineHeight = nil
						}
					}
					if raw.LetterSpacing != nil {
						cell.Content.Layout.LetterSpacing = *raw.LetterSpacing
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].LetterSpacing = nil
						}
					}
					if err := t.SetCellRichText(r, c, cell.Content); err != nil {
						return err
					}
				}
			}
			return nil
		})
	})
	return tableSelectionResult(result, err, id)
}

// serializeHeaderFooterRule 将规则内OFD RGB颜色转换为浏览器十六进制颜色供前端回显
// 入参: rule 核心规则模型
// 返回: ofdgo.HeaderFooterRule 颜色转换为十六进制的规则副本
func (e *businessEngine) serializeHeaderFooterRule(rule ofdgo.HeaderFooterRule) ofdgo.HeaderFooterRule {
	convertColor := func(value string) string {
		value = strings.TrimSpace(value)
		if value == "" || strings.HasPrefix(value, "#") {
			return value
		}
		return e.richTextColorHex(value)
	}
	rule.Header.Color = convertColor(rule.Header.Color)
	rule.Header.Line.Color = convertColor(rule.Header.Line.Color)
	rule.Footer.Color = convertColor(rule.Footer.Color)
	rule.Footer.Line.Color = convertColor(rule.Footer.Line.Color)
	return rule
}

// serializedHeaderFooterState 单次读取指定编辑器全部页眉页脚规则与受管对象映射并转换为浏览器颜色格式
// 入参: editor 目标编辑器实例
// 返回: []ofdgo.HeaderFooterRule 规则列表, map[string]map[string][]string 规则ID到页码再到对象ID列表映射, error 读取错误
func (e *businessEngine) serializedHeaderFooterState(editor *ofdgo.Editor) ([]ofdgo.HeaderFooterRule, map[string]map[string][]string, error) {
	rules, rawManaged, err := editor.HeaderFooterSnapshot()
	if err != nil {
		return nil, nil, err
	}
	outRules := make([]ofdgo.HeaderFooterRule, len(rules))
	for i, rule := range rules {
		outRules[i] = e.serializeHeaderFooterRule(rule)
	}
	managed := make(map[string]map[string][]string, len(rawManaged))
	for rid, refs := range rawManaged {
		byPage := make(map[string][]string, len(refs))
		for pageIdx, oids := range refs {
			byPage[fmt.Sprintf("%d", pageIdx)] = oids
		}
		managed[rid] = byPage
	}
	return outRules, managed, nil
}

// runWithHeaderFooterRefresh 当文档存在托管页眉页脚时将页面结构变更与自动刷新包入单步事务，无规则时零开销直接执行
// 入参: ctx 操作Context, editor 目标编辑器, fn 页面变更回调
// 返回: error 执行或刷新错误
func (e *businessEngine) runWithHeaderFooterRefresh(ctx context.Context, editor *ofdgo.Editor, fn func() error) error {
	hasHF, err := editor.HasHeaderFooterRules(ctx)
	if err != nil {
		return err
	}
	if !hasHF {
		return fn()
	}
	return editor.Transaction(func(*ofdgo.Editor) error {
		if opErr := fn(); opErr != nil {
			return opErr
		}
		return editor.RefreshHeaderFooter(ctx)
	})
}

// headerFooterActionResult 汇总页眉页脚写操作后的最新规则、受管对象映射与编辑摘要
// 入参: result 编辑结果摘要, applied 应用统计（移除场景为零值）
// 返回: any 页眉页脚动作响应, error 读取错误
func (e *businessEngine) headerFooterActionResult(result any, applied ofdgo.HeaderFooterResult) (any, error) {
	rules, managed, err := e.serializedHeaderFooterState(e.currentEditor)
	if err != nil {
		return nil, err
	}
	return headerFooterActionInfo{
		editorInfo:     result.(editorInfo),
		RuleID:         applied.RuleID,
		AppliedPages:   applied.AppliedPages,
		NextBates:      applied.NextBates,
		Rules:          rules,
		ManagedObjects: managed,
	}, nil
}

// listHeaderFooter 以只读方式返回当前文档托管的页眉页脚规则与对象映射，支持编辑态与只读态且不触发写屏障
// 入参: args 无必需参数
// 返回: any 规则列表与对象映射, error 读取错误
func (e *businessEngine) listHeaderFooter(args []platformValue) (any, error) {
	var result map[string]any
	err := e.withReadOnlyEditor(e.operationContext(), func(editor *ofdgo.Editor) error {
		rules, managed, err := e.serializedHeaderFooterState(editor)
		if err != nil {
			return err
		}
		result = map[string]any{
			"rules":          rules,
			"managedObjects": managed,
			"title":          strings.TrimSpace(editor.Info.Title),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// headerFooterAction 处理页眉页脚与贝茨编号的查询、应用与移除请求
// 入参: args 动作名（list/apply/remove）、JSON载荷、可选页眉字体字节、可选页脚字体字节
// 返回: any 规则列表或带编辑摘要的响应结构, error 参数或执行错误
func (e *businessEngine) headerFooterAction(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("missing header/footer action")
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	action := strings.TrimSpace(optionalString(args[0]))
	payload := ""
	if len(args) > 1 {
		payload = optionalString(args[1])
	}
	switch action {
	case "list":
		rules, managed, err := e.serializedHeaderFooterState(e.currentEditor)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"rules":          rules,
			"managedObjects": managed,
			"title":          strings.TrimSpace(e.currentEditor.Info.Title),
		}, nil
	case "apply":
		var rule ofdgo.HeaderFooterRule
		if err := json.Unmarshal([]byte(payload), &rule); err != nil {
			return nil, fmt.Errorf("invalid header/footer rule: %w", err)
		}
		var headerFontData, footerFontData []byte
		if len(args) > 2 && !isNilValue(args[2]) {
			data, err := e.bytesFromJS(args[2])
			if err != nil {
				return nil, err
			}
			headerFontData = data
		}
		if len(args) > 3 && !isNilValue(args[3]) {
			data, err := e.bytesFromJS(args[3])
			if err != nil {
				return nil, err
			}
			footerFontData = data
		}
		var applied ofdgo.HeaderFooterResult
		result, err := e.changeObjects(func() error {
			if len(headerFontData) > 0 {
				fontID, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: headerFontData}, 0)
				if err != nil {
					return err
				}
				rule.Header.Font = fontID
			}
			if rule.Footer.Font == "__same_as_header__" && rule.Header.Font != "" {
				rule.Footer.Font = rule.Header.Font
			} else if len(footerFontData) > 0 {
				if len(headerFontData) > 0 && bytes.Equal(headerFontData, footerFontData) {
					rule.Footer.Font = rule.Header.Font
				} else {
					fontID, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: footerFontData}, 0)
					if err != nil {
						return err
					}
					rule.Footer.Font = fontID
				}
			}
			res, err := e.currentEditor.ApplyHeaderFooter(e.operationContext(), rule)
			if err != nil {
				return err
			}
			applied = res
			return nil
		})
		if err != nil {
			return nil, err
		}
		return e.headerFooterActionResult(result, applied)
	case "remove":
		var req struct {
			RuleID string `json:"ruleID"`
		}
		if strings.TrimSpace(payload) != "" {
			if err := json.Unmarshal([]byte(payload), &req); err != nil {
				return nil, fmt.Errorf("invalid header/footer remove payload: %w", err)
			}
		}
		result, err := e.changeObjects(func() error {
			return e.currentEditor.RemoveHeaderFooter(e.operationContext(), req.RuleID)
		})
		if err != nil {
			return nil, err
		}
		return e.headerFooterActionResult(result, ofdgo.HeaderFooterResult{})
	default:
		return nil, fmt.Errorf("unsupported header/footer action %q", action)
	}
}

// appendFlowContent 按流式文档规范自动分页排布标题、正文、列表、提示框、分隔线、表格、配图、多栏与页眉页脚
// 入参: args 起始页码、起始纵坐标毫米、JSON流式文档规范、可选默认字体字节、可选多字体映射数组、可选多图片映射数组
// 返回: any 带流式排版统计信息的编辑摘要, error 参数或执行错误
func (e *businessEngine) appendFlowContent(args []platformValue) (any, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("missing flow content arguments")
	}
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	startPage := -1
	if args[0].Type() == platformTypeNumber {
		startPage = args[0].Int()
	}
	startY := 0.0
	if args[1].Type() == platformTypeNumber {
		startY = args[1].Float()
		if math.IsNaN(startY) || math.IsInf(startY, 0) {
			return nil, fmt.Errorf("invalid flow startY")
		}
	}
	payload := optionalString(args[2])
	var spec ofdgo.FlowDocument
	if err := json.Unmarshal([]byte(payload), &spec); err != nil {
		return nil, fmt.Errorf("invalid flow document: %w", err)
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	var fontData []byte
	if len(args) > 3 && !isNilValue(args[3]) {
		data, err := e.bytesFromJS(args[3])
		if err != nil {
			return nil, err
		}
		fontData = data
	}
	type keyedBlob struct {
		key  string
		data []byte
	}
	readKeyedBlobs := func(arg platformValue) ([]keyedBlob, error) {
		if !isArrayValue(arg) {
			return nil, nil
		}
		var out []keyedBlob
		seen := make(map[string]struct{}, arg.Length())
		for index := 0; index < arg.Length(); index++ {
			entry := arg.Index(index)
			if isNilValue(entry) || entry.Type() != platformTypeObject {
				continue
			}
			key := strings.TrimSpace(optionalString(entry.Get("key")))
			if key == "" {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			data, err := e.bytesFromJS(entry.Get("data"))
			if err != nil {
				return nil, err
			}
			if len(data) > 0 {
				seen[key] = struct{}{}
				out = append(out, keyedBlob{key: key, data: data})
			}
		}
		return out, nil
	}
	var extraFonts []keyedBlob
	if len(args) > 4 {
		var err error
		if extraFonts, err = readKeyedBlobs(args[4]); err != nil {
			return nil, err
		}
	}
	var extraImages []keyedBlob
	if len(args) > 5 {
		var err error
		if extraImages, err = readKeyedBlobs(args[5]); err != nil {
			return nil, err
		}
	}
	var flowRes ofdgo.FlowResult
	var addedFonts map[string]string
	result, err := e.changeObjects(func() error {
		ctx := e.operationContext()
		if len(extraFonts) > 0 {
			fontMap := make(map[string]string, len(extraFonts))
			for _, item := range extraFonts {
				if err := ctx.Err(); err != nil {
					return err
				}
				fontID, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: item.data}, 0)
				if err != nil {
					return err
				}
				fontMap[item.key] = fontID
			}
			addedFonts = fontMap
			if id, ok := fontMap[strings.TrimSpace(spec.Font)]; ok {
				spec.Font = id
			}
			remapFlowBlockFonts(spec.Blocks, fontMap)
			if spec.HeaderFooter != nil {
				if id, ok := fontMap[strings.TrimSpace(spec.HeaderFooter.Header.Font)]; ok {
					spec.HeaderFooter.Header.Font = id
				}
				if id, ok := fontMap[strings.TrimSpace(spec.HeaderFooter.Footer.Font)]; ok {
					spec.HeaderFooter.Footer.Font = id
				}
			}
		}
		if len(extraImages) > 0 {
			imageMap := make(map[string]string, len(extraImages))
			for _, item := range extraImages {
				if err := ctx.Err(); err != nil {
					return err
				}
				imgID, err := e.currentEditor.AddImageContext(ctx, item.data)
				if err != nil {
					return err
				}
				imageMap[item.key] = imgID
			}
			remapFlowBlockImages(spec.Blocks, imageMap)
		}
		if len(fontData) > 0 && strings.TrimSpace(spec.Font) == "" {
			if err := ctx.Err(); err != nil {
				return err
			}
			fontID, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
			spec.Font = fontID
			if addedFonts == nil {
				addedFonts = make(map[string]string, 1)
			}
			addedFonts["__base__"] = fontID
		}
		res, err := e.currentEditor.AppendFlowContent(ctx, startPage, startY, spec)
		if err != nil {
			return err
		}
		flowRes = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return flowContentActionInfo{
		editorInfo:  result.(editorInfo),
		Flow:        flowRes,
		AddedFonts:  addedFonts,
		SelectedIDs: flowRes.ObjectIDs,
	}, nil
}

// previewBarcode 零写事务即时生成纯矢量条码预览SVG
// 入参: args 条码选项JSON及可选宽高（毫米）
// 返回: any 包含svg字段的响应, error 参数解析或编码错误
func (e *businessEngine) previewBarcode(args []platformValue) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("missing barcode preview arguments")
	}
	var opts ofdgo.BarcodeOptions
	if err := json.Unmarshal([]byte(args[0].String()), &opts); err != nil {
		return nil, err
	}
	w, h := 50.0, 20.0
	if opts.Kind == ofdgo.BarcodeQR {
		w, h = 30.0, 30.0
	}
	if len(args) > 1 && args[1].Type() == platformTypeNumber {
		if v := args[1].Float(); v > 0 {
			w = v
		}
	}
	if len(args) > 2 && args[2].Type() == platformTypeNumber {
		if v := args[2].Float(); v > 0 {
			h = v
		}
	}
	svg, err := ofdgo.EncodeBarcodeSVG(opts, ofdgo.Box{W: w, H: h})
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{"svg": svg}), nil
}

// insertBarcode 在指定页面原子插入矢量条码复合对象并返回新选区
// 入参: args 页码、横纵坐标毫米、宽高毫米及条码选项JSON
// 返回: any 文档信息及新条码选中标识, error 校验、编码或提交错误
func (e *businessEngine) insertBarcode(args []platformValue) (any, error) {
	if len(args) < 6 {
		return nil, fmt.Errorf("missing barcode insert arguments")
	}
	var opts ofdgo.BarcodeOptions
	if err := json.Unmarshal([]byte(args[5].String()), &opts); err != nil {
		return nil, err
	}
	page := args[0].Int()
	rawBox := ofdgo.Box{X: args[1].Float(), Y: args[2].Float(), W: args[3].Float(), H: args[4].Float()}
	var id string
	result, err := e.changeObjects(func() error {
		box, err := e.pageBoxFromViewport(page, rawBox)
		if err != nil {
			return err
		}
		id, err = e.currentEditor.AddBarcode(page, box, opts)
		return err
	})
	return tableSelectionResult(result, err, id)
}

// updateBarcode 原位或按新位置尺寸更新页面条码并返回选中标识
// 入参: args 3参(页码、对象标识、选项JSON)或7参(页码、对象标识、横纵坐标毫米、宽高毫米、选项JSON)
// 返回: any 文档信息及当前条码选中标识, error 校验、编码或提交错误
func (e *businessEngine) updateBarcode(args []platformValue) (any, error) {
	if len(args) != 3 && len(args) < 7 {
		return nil, fmt.Errorf("missing barcode update arguments")
	}
	page := args[0].Int()
	id := strings.TrimSpace(args[1].String())
	if id == "" {
		return nil, fmt.Errorf("missing barcode object id")
	}
	var optionsJSON string
	var rawBox ofdgo.Box
	hasBox := false
	if len(args) >= 7 {
		optionsJSON = args[6].String()
		allNil := isNilValue(args[2]) && isNilValue(args[3]) && isNilValue(args[4]) && isNilValue(args[5])
		if !allNil {
			if args[2].Type() != platformTypeNumber || args[3].Type() != platformTypeNumber || args[4].Type() != platformTypeNumber || args[5].Type() != platformTypeNumber {
				return nil, fmt.Errorf("invalid barcode bounds arguments")
			}
			x, y, w, h := args[2].Float(), args[3].Float(), args[4].Float(), args[5].Float()
			if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) || math.IsNaN(w) || math.IsInf(w, 0) || math.IsNaN(h) || math.IsInf(h, 0) {
				return nil, fmt.Errorf("barcode bounds must be finite")
			}
			if w > 0 && h > 0 {
				rawBox = ofdgo.Box{X: x, Y: y, W: w, H: h}
				hasBox = true
			} else if !(w == 0 && h == 0) {
				return nil, fmt.Errorf("barcode width and height must be positive")
			}
		}
	} else {
		optionsJSON = args[2].String()
	}
	var opts ofdgo.BarcodeOptions
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return nil, err
	}
	result, err := e.changeObjects(func() error {
		var boxPtr *ofdgo.Box
		if hasBox {
			box, err := e.pageBoxFromViewport(page, rawBox)
			if err != nil {
				return err
			}
			boxPtr = &box
		}
		return e.currentEditor.UpdateBarcode(page, id, boxPtr, opts)
	})
	return tableSelectionResult(result, err, id)
}

// buildDirtyPagePatch 在严格满足单页少量顶层对象且无结构与资源冲突时构造脏对象增量SVG补丁
// 入参: ctx 操作上下文, sess 当前会话, editor 当前编辑器, pageIdx 零基页码, beforePage 修改前页面内容, beforeBox 修改前页面边界, beforePageID 修改前页面标识, beforeAnnots 修改前页面注解
// 返回: *DirtyPagePatch 安全可用的增量补丁，不满足条件时返回nil回退全页更新
func (e *businessEngine) buildDirtyPagePatch(ctx context.Context, sess *session, editor *ofdgo.Editor, pageIdx int, beforePage *ofdgo.PageContent, beforeBox ofdgo.Box, beforePageID string, beforeAnnots []ofdgo.Annotation) *DirtyPagePatch {
	if sess == nil || editor == nil || beforePage == nil || sess.doc == nil || pageIdx < 0 || pageIdx >= len(sess.doc.Pages.Page) {
		return nil
	}
	if sess.doc.Pages.Page[pageIdx].ID != beforePageID {
		return nil
	}
	afterPage, err := sess.pageContent(pageIdx)
	if err != nil || afterPage == nil {
		return nil
	}
	afterBox, err := sess.pageBox(pageIdx, afterPage)
	if err != nil || afterBox != beforeBox {
		return nil
	}
	if sess.Renderer.RenderAnnotations() {
		var afterAnnots []ofdgo.Annotation
		if sess.doc.Annotations != "" {
			var annotErr error
			afterAnnots, annotErr = sess.Reader.PageAnnotationsContext(ctx, beforePageID)
			if annotErr != nil {
				return nil
			}
		}
		if len(beforeAnnots) != len(afterAnnots) || (len(beforeAnnots) > 0 && !reflect.DeepEqual(beforeAnnots, afterAnnots)) {
			return nil
		}
	}
	modifiedSet, modifiedOrder, removedOrder, ok := diffDirtyTopObjects(beforePage, afterPage)
	if !ok {
		return nil
	}
	if len(modifiedOrder) == 0 {
		patches := make([]DirtyObjectPatch, len(removedOrder))
		for i, id := range removedOrder {
			patches[i] = DirtyObjectPatch{ID: id, Remove: true}
		}
		return &DirtyPagePatch{Page: pageIdx, Objects: patches}
	}
	miniPage := *afterPage
	miniPage.ID = ""
	miniPage.Template = nil
	miniLayers := make([]ofdgo.Layer, len(afterPage.Content.Layer))
	for i, layer := range afterPage.Content.Layer {
		objs, layerOK := pageLayerTopObjects(layer)
		if !layerOK {
			return nil
		}
		var kept []ofdgo.GraphicObject
		for _, obj := range objs {
			if id, hasID := graphicObjectID(obj); hasID && modifiedSet[id] {
				kept = append(kept, obj)
			}
		}
		miniLayers[i] = ofdgo.Layer{
			ID:        layer.ID,
			Type:      layer.Type,
			DrawParam: layer.DrawParam,
			Objects:   kept,
		}
	}
	miniPage.Content.Layer = miniLayers
	buf := svgBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		buf.Reset()
		if buf.Cap() <= maxPooledSVGBuffer {
			svgBufferPool.Put(buf)
		}
	}()
	previewOpts := ofdgo.PreviewOptions{
		Objects:                   true,
		KnownResource:             e.knownResource,
		ReadOnlyResources:         e.readOnlyResources,
		ImageURLPrefix:            e.imageURLPrefix,
		IDPrefix:                  fmt.Sprintf("p%d-r%d-", pageIdx, editor.Revision()),
		Precision:                 3,
		MergeGlyphPaths:           false,
		OmitMetadata:              true,
		OmitImageOrientationStyle: true,
	}
	prevTransparent := sess.Renderer.TransparentBackground()
	if !prevTransparent {
		sess.Renderer.SetTransparentBackground(true)
		defer sess.Renderer.SetTransparentBackground(false)
	}
	resources, err := sess.Renderer.RenderPreviewContext(ctx, &miniPage, buf, previewOpts)
	if err != nil || !resources.TrustedSVG {
		return nil
	}
	if len(resources.Images) > 0 {
		if e.imageURLPrefix == "" || e.knownResource == nil {
			return nil
		}
		for _, img := range resources.Images {
			if len(img.Data) > 0 || !e.knownResource(img.Name) {
				return nil
			}
		}
	}
	for _, font := range resources.Fonts {
		if len(font.Data) > 0 {
			if e.knownResource != nil {
				return nil
			}
			cached := sess.svgFontLookup(font.Name)
			if len(cached) == 0 || !bytes.Equal(cached, font.Data) {
				return nil
			}
			continue
		}
		if (e.knownResource == nil || !e.knownResource(font.Name)) && len(sess.svgFontLookup(font.Name)) == 0 {
			return nil
		}
	}
	defs, extracted, ok := extractDirtySVGFragments(buf.Bytes(), modifiedOrder)
	if !ok {
		return nil
	}
	patches := make([]DirtyObjectPatch, 0, len(modifiedOrder)+len(removedOrder))
	for _, id := range modifiedOrder {
		patches = append(patches, DirtyObjectPatch{ID: id, SVG: extracted[id]})
	}
	for _, id := range removedOrder {
		patches = append(patches, DirtyObjectPatch{ID: id, Remove: true})
	}
	return &DirtyPagePatch{Page: pageIdx, Defs: defs, Objects: patches}
}
