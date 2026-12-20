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
	"encoding/asn1"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	// signatureStampDefaultDPI 签章默认渲染分辨率
	signatureStampDefaultDPI = 300
	// signatureStampMaxDPI 签章单次渲染允许的最高分辨率
	signatureStampMaxDPI = 2400
	// signatureStampMaxRenderDim 签章渲染单边最大像素上限
	signatureStampMaxRenderDim = 16384
	// signatureStampMaxRenderPixels 签章单次渲染最大像素总数上限
	signatureStampMaxRenderPixels = 64 << 20
)

// SignatureStampCapability 描述页面中单个签章外观及其编辑能力
type SignatureStampCapability struct {
	Stamp        Stamp
	Path         ObjectPath
	Capabilities ObjectCapabilities
}

// SignatureStampDetail 描述页面中单个签章外观的详细元数据与几何边界
type SignatureStampDetail struct {
	ID          string     `json:"id"`
	SignatureID string     `json:"signatureID"`
	Path        ObjectPath `json:"path"`
	SealName    string     `json:"sealName,omitempty"`
	SealType    string     `json:"sealType,omitempty"`
	Bounds      Box        `json:"bounds"`
	Clip        Box        `json:"clip"`
	HasClip     bool       `json:"hasClip"`
	ImageBounds Box        `json:"imageBounds"`
}

// signatureStampEdit 保存同一签名描述中的外观修改，原签名值及扩展原样保留
type signatureStampEdit struct {
	data    []byte
	root    *editorXML
	patches []editorXMLPatch
}

// signatureStampCopyFile 保存同一签名描述文件在批量克隆过程中的状态与新增节点缓冲
type signatureStampCopyFile struct {
	data      []byte
	root      *editorXML
	insertPos int
	used      map[string]bool
	clones    bytes.Buffer
}

// signatureWriteStamps 复用Reader定位并检查外观几何参数
// 入参: r 阅读器, stamps 位置
// 返回: []SignatureStamp 独立位置列表, error 错误信息
func signatureWriteStamps(r *Reader, stamps []SignatureStamp) ([]SignatureStamp, error) {
	positions, err := r.SignatureStampPositions(stamps)
	if err != nil {
		return nil, err
	}
	doc, err := r.docInternal()
	if err != nil {
		return nil, err
	}
	result := append([]SignatureStamp(nil), stamps...)
	if len(result) != 0 {
		pages := make(map[string]bool)
		for _, page := range doc.Pages.Page {
			id := editorResourceID(page.ID)
			if id == "" || pages[id] {
				return nil, fmt.Errorf("ambiguous stamp page ID: %s", page.ID)
			}
			pages[id] = true
		}
	}
	ids := make(map[string]bool)
	for _, stamp := range stamps {
		if stamp.ID == "" {
			continue
		}
		if !ofdXMLIDValid(stamp.ID) || ids[stamp.ID] {
			return nil, fmt.Errorf("invalid or duplicate stamp ID: %s", stamp.ID)
		}
		ids[stamp.ID] = true
	}
	for i, position := range positions {
		result[i].PageRef = doc.Pages.Page[position.Page-1].ID
		box := position.Box
		if !signatureWriteBoxValid(box) {
			return nil, fmt.Errorf("invalid stamp boundary")
		}
		visible := box
		if clip := position.ClipBox; clip != nil {
			if !signatureWriteBoxValid(*clip) || clip.X < 0 || clip.Y < 0 || clip.X+clip.W > box.W+1e-9 || clip.Y+clip.H > box.H+1e-9 {
				return nil, fmt.Errorf("invalid stamp clip")
			}
			visible = Box{X: box.X + clip.X, Y: box.Y + clip.Y, W: clip.W, H: clip.H}
		}
		area, err := r.PageArea(doc.Pages.Page[position.Page-1])
		if err != nil {
			return nil, err
		}
		page, err := parsePageAreaBox(area)
		if err != nil {
			return nil, err
		}
		if visible.X < page.X-1e-9 || visible.Y < page.Y-1e-9 || visible.X+visible.W > page.X+page.W+1e-9 || visible.Y+visible.H > page.Y+page.H+1e-9 {
			return nil, fmt.Errorf("stamp is outside page %d", position.Page)
		}
	}
	return result, nil
}

// signatureWriteBoxValid 判断印章区域是否有限且尺寸为正
// 入参: box 区域
// 返回: bool 是否有效
func signatureWriteBoxValid(box Box) bool {
	for _, value := range []float64{box.X, box.Y, box.W, box.H} {
		if math.IsInf(value, 0) || math.IsNaN(value) {
			return false
		}
	}
	return box.W > 0 && box.H > 0
}

// signatureWriteBox 编码印章区域
// 入参: box 区域
// 返回: string 区域文本
func signatureWriteBox(box Box) string {
	return strconv.FormatFloat(box.X, 'f', -1, 64) + " " + strconv.FormatFloat(box.Y, 'f', -1, 64) + " " + strconv.FormatFloat(box.W, 'f', -1, 64) + " " + strconv.FormatFloat(box.H, 'f', -1, 64)
}

// validateSignatureStampPath 校验签章外观对象路径的合法性
// 入参: path 签章对象路径
// 返回: error 路径非法错误
func validateSignatureStampPath(path ObjectPath) error {
	if path.Signature == "" || path.ID == "" || path.Template != "" || path.Annotation != "" || len(path.Children) != 0 {
		return fmt.Errorf("invalid signature appearance path")
	}
	return nil
}

// validateSignatureStampDPI 校验签章导出渲染分辨率是否有限且在安全上限内
// 入参: dpi 渲染分辨率
// 返回: error 分辨率非法或超限错误
func validateSignatureStampDPI(dpi float64) error {
	if !finite(dpi) || dpi <= 0 || dpi > signatureStampMaxDPI {
		return fmt.Errorf("invalid DPI: %v", dpi)
	}
	return nil
}

// signatureStampFileToken 将签章标识清洗为安全的文件名片段
// 入参: value 原始标识文本
// 返回: string 安全文件名片段
func signatureStampFileToken(value string) string {
	var b strings.Builder
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	token := strings.Trim(b.String(), "._")
	if token == "" {
		return "stamp"
	}
	return token
}

// signatureStampDirectFormat 判断签章是否可直接导出未裁切的标准位图原图
// 入参: stamp 签章外观
// 返回: string 文件扩展名, bool 是否可直出原图
func signatureStampDirectFormat(stamp Stamp) (string, bool) {
	if stamp.Clip != nil || len(stamp.Data) == 0 {
		return "", false
	}
	format := strings.ToLower(strings.TrimSpace(stamp.Type))
	if format == "" {
		format, _ = probeSealMedia(stamp.Data)
	}
	switch format {
	case "png":
		return "png", true
	case "jpeg", "jpg":
		return "jpg", true
	case "gif":
		return "gif", true
	case "bmp":
		return "bmp", true
	case "webp":
		return "webp", true
	case "tiff", "tif":
		return "tif", true
	default:
		return "", false
	}
}

// signatureStampSealType 返回签章外观的规范媒体类型名称
// 入参: stamp 签章外观
// 返回: string 媒体类型名称
func signatureStampSealType(stamp Stamp) string {
	format := strings.ToLower(strings.TrimSpace(stamp.Type))
	if format == "" && len(stamp.Data) > 0 {
		format, _ = probeSealMedia(stamp.Data)
	}
	if format == "ofd" {
		return "OFD"
	}
	if format != "" {
		return format
	}
	if len(stamp.Data) > 0 {
		return "Image"
	}
	return ""
}

// buildSignatureStampDetail 根据签章外观与印章名称构造统一详情结构
// 入参: stamp 签章外观, sealName 电子印章名称
// 返回: SignatureStampDetail 签章详情
func buildSignatureStampDetail(stamp Stamp, sealName string) SignatureStampDetail {
	bounds := stamp.Bounds()
	detail := SignatureStampDetail{
		ID:          stamp.ID,
		SignatureID: stamp.SignatureID,
		Path:        ObjectPath{ID: stamp.ID, Signature: stamp.SignatureID},
		SealName:    sealName,
		SealType:    signatureStampSealType(stamp),
		Bounds:      bounds,
		HasClip:     stamp.Clip != nil,
		ImageBounds: stamp.Box,
	}
	if detail.HasClip {
		detail.Clip = bounds
	}
	return detail
}

// extractSESSealName 从外置SES印章或签章值DER中解析电子印章名称
// 入参: data 原始二进制数据
// 返回: string 印章名称，非SES结构时为空
func extractSESSealName(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	var raw asn1.RawValue
	if rest, err := asn1.Unmarshal(data, &raw); err == nil && len(rest) == 0 && raw.Tag == asn1.TagSequence && raw.Class == asn1.ClassUniversal {
		if seal, err := parseSESSeal(raw); err == nil && seal != nil && seal.Info.Name != "" {
			return seal.Info.Name
		}
	}
	if sig, err := parseSESSignature(data); err == nil && sig != nil && sig.Seal != nil {
		return sig.Seal.Info.Name
	}
	return ""
}

// cloneSignatureStampNode 克隆StampAnnot节点并更新标识、目标页引用与边界，保留原Clip和扩展结构
// 入参: data 原Signature.xml字节, target 源StampAnnot节点, newID 新标识, dstPageID 目标页标识, box 新边界
// 返回: []byte 克隆后的节点XML字节, error 编码错误
func cloneSignatureStampNode(data []byte, target *editorXML, newID, dstPageID string, box Box) ([]byte, error) {
	patch, err := editorXMLAttributePatch(data, target, "ID", newID)
	if err != nil {
		return nil, err
	}
	selfClosing := target.open == target.end
	header := *target
	header.start, header.open, header.end = 0, len(patch.data), -1
	if selfClosing {
		header.end = header.open
	}
	patch, err = editorXMLAttributePatch(patch.data, &header, "PageRef", dstPageID)
	if err != nil {
		return nil, err
	}
	header.open, header.end = len(patch.data), -1
	if selfClosing {
		header.end = header.open
	}
	patch, err = editorXMLAttributePatch(patch.data, &header, "Boundary", signatureWriteBox(box))
	if err != nil {
		return nil, err
	}
	if selfClosing {
		return patch.data, nil
	}
	cloned := make([]byte, 0, len(patch.data)+target.end-target.open)
	cloned = append(cloned, patch.data...)
	cloned = append(cloned, data[target.open:target.end]...)
	return cloned, nil
}

// SignatureStampCapabilities 返回签章外观的编辑能力，不以签名有效性限制编辑
// 共享历史签名无法独立改写时保留原入口，避免改变其他版本
// 入参: page 页面索引, path 签名及外观标识
// 返回: ObjectCapabilities 签章外观编辑能力, error 外观或读取错误
func (e *Editor) SignatureStampCapabilities(page int, path ObjectPath) (ObjectCapabilities, error) {
	if page < 0 || page >= len(e.pages) {
		return ObjectCapabilities{}, fmt.Errorf("page index %d out of range", page)
	}
	if err := validateSignatureStampPath(path); err != nil {
		return ObjectCapabilities{}, err
	}
	if e.source == nil || e.source.pages[e.pages[page].ID] == nil {
		return ObjectCapabilities{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	reader := e.source.reader
	doc, err := reader.Doc()
	if err != nil {
		return ObjectCapabilities{}, err
	}
	if doc.Signatures == "" {
		return ObjectCapabilities{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	stamps, err := reader.PageStamps(e.pages[page].ID)
	if err != nil {
		return ObjectCapabilities{}, err
	}
	var matched *Stamp
	for i := range stamps {
		if stamps[i].ID == path.ID && stamps[i].SignatureID == path.Signature {
			matched = &stamps[i]
			break
		}
	}
	if matched == nil {
		return ObjectCapabilities{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	capability, err := reader.signatureStampCapabilities(context.Background(), doc)
	if err != nil {
		return ObjectCapabilities{}, err
	}
	if capability.CropImage && matched.Clip != nil {
		capability.ResetCrop = true
	}
	return capability, nil
}

// PageSignatureStampCapabilities 批量返回指定页面全部签章外观及其编辑能力，复用单次只读快照
// 入参: page 零基页面索引
// 返回: []SignatureStampCapability 页面签章外观及能力清单, error 页面或读取错误
func (e *Editor) PageSignatureStampCapabilities(page int) ([]SignatureStampCapability, error) {
	if page < 0 || page >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", page)
	}
	if e.source == nil || e.source.pages[e.pages[page].ID] == nil {
		return []SignatureStampCapability{}, nil
	}
	reader := e.source.reader
	doc, err := reader.Doc()
	if err != nil {
		return nil, err
	}
	if doc.Signatures == "" {
		return []SignatureStampCapability{}, nil
	}
	stamps, err := reader.PageStamps(e.pages[page].ID)
	if err != nil {
		return nil, err
	}
	if len(stamps) == 0 {
		return []SignatureStampCapability{}, nil
	}
	capability, err := reader.signatureStampCapabilities(context.Background(), doc)
	if err != nil {
		return nil, err
	}
	result := make([]SignatureStampCapability, len(stamps))
	for i, stamp := range stamps {
		itemCap := capability
		if itemCap.CropImage && stamp.Clip != nil {
			itemCap.ResetCrop = true
		}
		result[i] = SignatureStampCapability{
			Stamp:        stamp,
			Path:         ObjectPath{ID: stamp.ID, Signature: stamp.SignatureID},
			Capabilities: itemCap,
		}
	}
	return result, nil
}

// SignatureStampDetail 获取页面指定签章外观的详细元数据与几何边界
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引, path 签章对象路径
// 返回: SignatureStampDetail 签章详情, error 查找、读取或取消错误
func (e *Editor) SignatureStampDetail(ctx context.Context, page int, path ObjectPath) (SignatureStampDetail, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SignatureStampDetail{}, err
	}
	if err := validateSignatureStampPath(path); err != nil {
		return SignatureStampDetail{}, err
	}
	stamp, err := e.signatureStampContext(ctx, page, path)
	if err != nil {
		return SignatureStampDetail{}, err
	}
	var sealName string
	if e.source != nil && e.source.reader != nil {
		doc, err := e.source.reader.docContext(ctx)
		if err != nil {
			return SignatureStampDetail{}, err
		}
		names, err := e.source.reader.signatureStampSealNames(ctx, doc, map[string]bool{stamp.SignatureID: true})
		if err != nil {
			return SignatureStampDetail{}, err
		}
		sealName = names[stamp.SignatureID]
	}
	return buildSignatureStampDetail(stamp, sealName), nil
}

// PageSignatureStampDetails 批量获取页面全部签章外观的详细元数据与几何边界，单次解析签名列表与印章名
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引
// 返回: []SignatureStampDetail 页面签章详情列表, error 页面、读取或取消错误
func (e *Editor) PageSignatureStampDetails(ctx context.Context, page int) ([]SignatureStampDetail, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if page < 0 || page >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", page)
	}
	if e.source == nil || e.source.pages[e.pages[page].ID] == nil {
		return []SignatureStampDetail{}, nil
	}
	reader := e.source.reader
	doc, err := reader.docContext(ctx)
	if err != nil {
		return nil, err
	}
	if doc.Signatures == "" {
		return []SignatureStampDetail{}, nil
	}
	stamps, err := reader.PageStampsContext(ctx, e.pages[page].ID)
	if err != nil {
		return nil, err
	}
	if len(stamps) == 0 {
		return []SignatureStampDetail{}, nil
	}
	sigIDs := make(map[string]bool, len(stamps))
	for _, stamp := range stamps {
		if stamp.SignatureID != "" {
			sigIDs[stamp.SignatureID] = true
		}
	}
	names, err := reader.signatureStampSealNames(ctx, doc, sigIDs)
	if err != nil {
		return nil, err
	}
	result := make([]SignatureStampDetail, len(stamps))
	for i, stamp := range stamps {
		result[i] = buildSignatureStampDetail(stamp, names[stamp.SignatureID])
	}
	return result, nil
}

// ExportSignatureStampImage 导出签章外观图片字节，未裁切标准位图直接原样导出，OFD矢量或已裁切签章渲染为高清透明PNG
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引, path 签章对象路径, dpi 渲染分辨率，为0时默认300
// 返回: []byte 图片字节, string 格式扩展名, string 建议文件名, error 导出或取消错误
func (e *Editor) ExportSignatureStampImage(ctx context.Context, page int, path ObjectPath, dpi float64) ([]byte, string, string, error) {
	return e.exportSignatureStampImage(ctx, page, path, dpi, false)
}

// ExportSignatureStampRawImage 只读导出签章完整未裁切原图，在内存副本上忽略Clip，零写事务且支持受保护与多版本共享文档
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引, path 签章对象路径, dpi 渲染分辨率，为0时默认300
// 返回: []byte 图片字节, string 格式扩展名, string 建议文件名, error 导出或取消错误
func (e *Editor) ExportSignatureStampRawImage(ctx context.Context, page int, path ObjectPath, dpi float64) ([]byte, string, string, error) {
	return e.exportSignatureStampImage(ctx, page, path, dpi, true)
}

// CropSignatureStamp 按页面绝对坐标裁剪框裁切签章外观并写入相对Clip，支持完整撤销与重做
// 入参: page 零基页面索引, path 签章对象路径, box 页面毫米绝对裁剪框
// 返回: error 参数、查找或提交错误
func (e *Editor) CropSignatureStamp(page int, path ObjectPath, box Box) error {
	if !signatureWriteBoxValid(box) {
		return fmt.Errorf("invalid signature stamp crop box")
	}
	if err := validateSignatureStampPath(path); err != nil {
		return err
	}
	return e.editSignatureStampCrop(context.Background(), page, path, &box)
}

// ResetSignatureStampCrop 清空签章外观的Clip属性以还原完整印章显示，支持完整撤销与重做
// 入参: page 零基页面索引, path 签章对象路径
// 返回: error 查找或提交错误
func (e *Editor) ResetSignatureStampCrop(page int, path ObjectPath) error {
	if err := validateSignatureStampPath(path); err != nil {
		return err
	}
	return e.editSignatureStampCrop(context.Background(), page, path, nil)
}

// ReplaceSignatureStampWithImage 在单次原子事务中用新图片替换指定签章外观并移除原StampAnnot，一次撤销恢复原签章
// 入参: page 零基页面索引, path 签章对象路径, data 图片数据, fit 为contain、cover或空
// 返回: string 新插入的ImageObject标识, error 参数、解码或编辑错误
func (e *Editor) ReplaceSignatureStampWithImage(page int, path ObjectPath, data []byte, fit string) (string, error) {
	if fit != "" && fit != "contain" && fit != "cover" {
		return "", fmt.Errorf("invalid image fit %q", fit)
	}
	if err := validateSignatureStampPath(path); err != nil {
		return "", err
	}
	stamp, err := e.signatureStamp(page, path)
	if err != nil {
		return "", err
	}
	visible := stamp.Bounds()
	if !signatureWriteBoxValid(visible) {
		return "", fmt.Errorf("signature appearance has no visible bounds")
	}
	var newID string
	err = e.Transaction(func(edit *Editor) error {
		resID, err := edit.AddImage(data)
		if err != nil {
			return err
		}
		imgObj := ImageObject{Boundary: editorBoxString(visible), ResourceID: resID}
		if fit != "" {
			if err := edit.fitImage(&imgObj, fit); err != nil {
				return err
			}
		}
		newID, err = edit.AddObject(page, GraphicObject{Type: "ImageObject", ImageObject: &imgObj})
		if err != nil {
			return err
		}
		return edit.changeSignatureStamps(context.Background(), page, []ObjectPath{path}, nil)
	})
	if err != nil {
		return "", err
	}
	return newID, nil
}

// CopySignatureStamps 在同页内克隆指定签章外观并按偏移量平移，支持完整撤销与重做
// 入参: page 零基页面索引, paths 签章对象路径列表, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: []ObjectPath 新签章对象路径列表, error 参数、查找或提交错误
func (e *Editor) CopySignatureStamps(page int, paths []ObjectPath, dx, dy float64) ([]ObjectPath, error) {
	return e.CopySignatureStampsToPage(page, paths, page, dx, dy)
}

// CopySignatureStampsToPage 将源页指定签章外观克隆到目标页并按偏移量平移，保留原Clip并支持完整撤销与重做
// 入参: srcPage 源页零基索引, paths 签章对象路径列表, dstPage 目标页零基索引, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: []ObjectPath 新签章对象路径列表, error 参数、查找或提交错误
func (e *Editor) CopySignatureStampsToPage(srcPage int, paths []ObjectPath, dstPage int, dx, dy float64) ([]ObjectPath, error) {
	if !finite(dx) || !finite(dy) {
		return nil, fmt.Errorf("invalid signature stamp copy offset")
	}
	if srcPage < 0 || srcPage >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", srcPage)
	}
	if dstPage < 0 || dstPage >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", dstPage)
	}
	if len(paths) == 0 {
		return []ObjectPath{}, nil
	}
	return e.copySignatureStampPaths(context.Background(), srcPage, paths, dstPage, dx, dy)
}

// SignaturePageStamps 生成所选页面相同毫米坐标的印章位置并检查页内范围
// 入参: pages 从0开始且不重复的页码, box 完整印章区域
// 返回: []SignatureStamp 可传入签署选项的位置, error 错误信息
func (r *Reader) SignaturePageStamps(pages []int, box Box) ([]SignatureStamp, error) {
	if r == nil || len(pages) == 0 || !signatureWriteBoxValid(box) {
		return nil, fmt.Errorf("invalid page stamp parameters")
	}
	doc, err := r.docInternal()
	if err != nil {
		return nil, err
	}
	seen := make(map[int]bool)
	stamps := make([]SignatureStamp, 0, len(pages))
	for _, page := range pages {
		if page < 0 || page >= len(doc.Pages.Page) || seen[page] {
			return nil, fmt.Errorf("invalid stamp page: %d", page)
		}
		seen[page] = true
		stamps = append(stamps, SignatureStamp{PageRef: doc.Pages.Page[page].ID, Boundary: signatureWriteBox(box)})
	}
	return signatureWriteStamps(r, stamps)
}

// SignatureSeamStamps 生成页面右侧的等宽骑缝印章位置
// 页码从0开始，按传入顺序分割同一印章；box.X为右侧内缩，Y为顶部偏移，W/H为完整印章尺寸
// 入参: pages 至少两页且不重复, box 印章参数，单位毫米
// 返回: []SignatureStamp 可传入签署选项的位置, error 错误信息
func (r *Reader) SignatureSeamStamps(pages []int, box Box) ([]SignatureStamp, error) {
	if r == nil || len(pages) < 2 || !signatureWriteBoxValid(box) || box.X < 0 || box.Y < 0 {
		return nil, fmt.Errorf("invalid seam stamp parameters")
	}
	doc, err := r.docInternal()
	if err != nil {
		return nil, err
	}
	seen := make(map[int]bool)
	stamps := make([]SignatureStamp, 0, len(pages))
	width := box.W / float64(len(pages))
	for i, page := range pages {
		if page < 0 || page >= len(doc.Pages.Page) || seen[page] {
			return nil, fmt.Errorf("invalid seam stamp page: %d", page)
		}
		seen[page] = true
		area, err := r.PageArea(doc.Pages.Page[page])
		if err != nil {
			return nil, err
		}
		physical, err := parsePageAreaBox(area)
		if err != nil {
			return nil, err
		}
		clip := Box{X: float64(i) * width, W: width, H: box.H}
		boundary := Box{X: physical.X + physical.W - box.X - width - clip.X, Y: physical.Y + box.Y, W: box.W, H: box.H}
		stamps = append(stamps, SignatureStamp{PageRef: doc.Pages.Page[page].ID, Boundary: signatureWriteBox(boundary), Clip: signatureWriteBox(clip)})
	}
	return signatureWriteStamps(r, stamps)
}

// signatureStampCapabilities 按文档签章版本依赖返回统一的签章外观编辑能力
// 入参: ctx 取消Context, doc 当前文档结构
// 返回: ObjectCapabilities 签章外观编辑能力, error 读取错误
func (r *Reader) signatureStampCapabilities(ctx context.Context, doc *Document) (ObjectCapabilities, error) {
	if err := r.signatureStampVersionDependency(ctx, r.resolvePackagePath(r.ResPath(doc.Signatures))); err != nil {
		if !errors.Is(err, ErrSignatureDependency) {
			return ObjectCapabilities{}, err
		}
		return ObjectCapabilities{Reason: err.Error(), ReasonCode: EditUnsupportedObject}, nil
	}
	return ObjectCapabilities{Transform: true, Arrange: true, Copy: true, Delete: true, CropImage: true, ReplaceImage: true, Stretch: true}, nil
}

// signatureStampVersionDependency 判断文档级签名是否被其他历史入口共用，不改写版本语义
// 入参: ctx 取消Context, name 签名列表路径
// 返回: error 历史依赖或读取错误
func (r *Reader) signatureStampVersionDependency(ctx context.Context, name string) error {
	if r.versionInfo != nil {
		shared, err := r.versionSignatureListShared(ctx, name)
		if err != nil {
			return err
		}
		if shared {
			return fmt.Errorf("%w: version shares signature appearances", ErrSignatureDependency)
		}
		return nil
	}
	if r.currentVersioned() {
		shared, err := r.primarySignatureListShared(ctx, name)
		if err != nil {
			return err
		}
		if shared {
			return fmt.Errorf("%w: version shares signature appearances", ErrSignatureDependency)
		}
	}
	return nil
}

// signatureStampSealNames 批量解析指定签名集合对应的SES电子印章名称，单次解析签名列表与去重签名文件
// 入参: ctx 取消Context, doc 当前文档结构, sigIDs 待解析的签名标识集合
// 返回: map[string]string 签名标识到印章名称的映射, error 取消错误
func (r *Reader) signatureStampSealNames(ctx context.Context, doc *Document, sigIDs map[string]bool) (map[string]string, error) {
	if r == nil || doc == nil || doc.Signatures == "" || len(sigIDs) == 0 {
		return nil, ctx.Err()
	}
	listName := r.resolvePackagePath(r.ResPath(doc.Signatures))
	if !validPackagePath(listName) {
		return nil, ctx.Err()
	}
	data, err := r.readFileViewContext(ctx, listName)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	var list Signatures
	if err := xml.Unmarshal(data, &list); err != nil {
		return nil, ctx.Err()
	}
	entries, err := r.viewSignatureEntries(ctx, listName, list)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	names := make(map[string]string, len(sigIDs))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !sigIDs[entry.ID] {
			continue
		}
		if _, exists := names[entry.ID]; exists {
			continue
		}
		sigPath := r.resolvePackagePath(signatureRefPath(listName, entry.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		sigData, readErr := r.readFileViewContext(ctx, sigPath)
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		var sigFile SignatureFile
		if xml.Unmarshal(sigData, &sigFile) != nil {
			continue
		}
		name := ""
		if sigFile.SignedInfo.Seal.BaseLoc != "" {
			if sealPath := r.resolvePackagePath(resolveResourcePath(sigPath, "", sigFile.SignedInfo.Seal.BaseLoc)); validPackagePath(sealPath) {
				if raw, sealErr := r.readFileViewContext(ctx, sealPath); sealErr == nil {
					name = extractSESSealName(raw)
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
		if name == "" && sigFile.SignedValue != "" {
			if valPath := r.resolvePackagePath(resolveResourcePath(sigPath, "", sigFile.SignedValue)); validPackagePath(valPath) {
				if raw, valErr := r.readFileViewContext(ctx, valPath); valErr == nil {
					name = extractSESSealName(raw)
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
		names[entry.ID] = name
		if len(names) == len(sigIDs) {
			break
		}
	}
	return names, ctx.Err()
}

// signatureStampChanges 隔离其他签名及文档共用的描述文件和列表，并按需同步MaxSignId，不移动签名值与印章数据
// 入参: ctx 取消Context, name 当前签名列表, changes 按签名标识保存的外观修改, maxSignID 需同步更新的MaxSignId，为空表示不修改
// 返回: map[string][]byte 当前入口的独立修改, error 引用或XML错误
func (r *Reader) signatureStampChanges(ctx context.Context, name string, changes map[string][]byte, maxSignID string) (map[string][]byte, error) {
	if err := r.signatureStampVersionDependency(ctx, name); err != nil {
		return nil, err
	}
	cleanName := r.resolvePackagePath(name)
	var indexes []int
	for index := range r.DocumentCount() {
		if index != r.documentIndex {
			indexes = append(indexes, index)
		}
	}
	shared, err := r.documentFilesScoped(ctx, indexes...)
	if err != nil {
		return nil, err
	}
	otherSigProtected, _, err := r.documentSignatureReferences(ctx, indexes, false)
	if err != nil {
		return nil, err
	}
	data, err := r.readFileViewContext(ctx, cleanName)
	if err != nil {
		return nil, err
	}
	var origList Signatures
	if err := xml.Unmarshal(data, &origList); err != nil {
		return nil, err
	}
	viewEntries, err := r.viewSignatureEntries(ctx, cleanName, origList)
	if err != nil {
		return nil, err
	}
	allowed := make(map[[2]string]bool, len(viewEntries))
	for _, entry := range viewEntries {
		allowed[[2]string{entry.ID, entry.BaseLoc}] = true
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	references := make(map[string]int)
	for _, node := range root.children {
		if node.matchesOFD("Signature") {
			references[r.resolvePackagePath(signatureRefPath(cleanName, node.attr("BaseLoc")))]++
		}
	}
	parts := make(map[string][]byte)
	var patches []editorXMLPatch
	for _, node := range root.children {
		if !node.matchesOFD("Signature") {
			continue
		}
		if !allowed[[2]string{node.attr("ID"), node.attr("BaseLoc")}] {
			continue
		}
		changed, ok := changes[node.attr("ID")]
		if !ok {
			continue
		}
		source := r.resolvePackagePath(signatureRefPath(cleanName, node.attr("BaseLoc")))
		target := source
		if shared[source] || otherSigProtected[source] || references[source] > 1 {
			target = packageAvailableName(r, parts, source)
		}
		parts[target] = changed
		if target == source {
			continue
		}
		patch, err := editorXMLAttributePatch(data, node, "BaseLoc", "/"+target)
		if err != nil {
			return nil, err
		}
		patches = append(patches, patch)
	}
	if maxSignID != "" {
		var maxNode *editorXML
		var firstSig *editorXML
		for _, node := range root.children {
			if node.matchesOFD("MaxSignId") && maxNode == nil {
				maxNode = node
			} else if node.matchesOFD("Signature") && firstSig == nil {
				firstSig = node
			}
		}
		if maxNode != nil {
			beforeMax := editorImportText(data, maxNode)
			if beforeMax != maxSignID {
				updatedMax, err := editorXMLTextValue(data, maxNode, beforeMax, maxSignID)
				if err != nil {
					return nil, err
				}
				patches = append(patches, editorXMLPatch{start: maxNode.start, end: maxNode.end, data: updatedMax})
			}
		} else {
			maxFragment := root.textXML("MaxSignId", maxSignID)
			if firstSig != nil {
				patches = append(patches, editorXMLPatch{start: firstSig.start, end: firstSig.start, data: maxFragment})
			} else {
				patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: maxFragment})
			}
		}
	}
	if len(patches) == 0 {
		return parts, nil
	}
	target := cleanName
	if shared[cleanName] {
		keepKeys, sharedWithOtherDoc, err := r.currentDocumentSignatureKeys(ctx, cleanName, origList)
		if err != nil {
			return nil, err
		}
		if sharedWithOtherDoc {
			for _, node := range root.children {
				if !node.matchesOFD("Signature") {
					continue
				}
				if allowed[[2]string{node.attr("ID"), node.attr("BaseLoc")}] {
					if _, ok := changes[node.attr("ID")]; ok {
						continue
					}
				}
				sigPath := r.resolvePackagePath(signatureRefPath(cleanName, node.attr("BaseLoc")))
				if !validPackagePath(sigPath) || !keepKeys[[2]string{node.attr("ID"), sigPath}] {
					patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
				}
			}
		}
		target = packageAvailableName(r, parts, cleanName)
		entry, err := r.readFileViewContext(ctx, "OFD.xml")
		if err != nil {
			return nil, err
		}
		ofd, err := parseEditorXMLContext(ctx, entry)
		if err != nil {
			return nil, err
		}
		body := ofd.childAt("DocBody", r.documentIndex)
		if body == nil {
			return nil, fmt.Errorf("missing document body")
		}
		updatedOFD, err := editorXMLSetText(entry, body, [][2]string{{"Signatures", "/" + target}})
		if err != nil {
			return nil, err
		}
		parts[r.resolvePackagePath("OFD.xml")] = updatedOFD
	}
	parts[target] = editorPatchXML(data, patches)
	return parts, nil
}

// signatureStamp 读取当前页的指定签章外观，不借用其他文档或版本的缓存
// 入参: page 页面索引, path 签名及外观标识
// 返回: Stamp 当前外观, error 页面、签名或读取错误
func (e *Editor) signatureStamp(page int, path ObjectPath) (Stamp, error) {
	return e.signatureStampContext(context.Background(), page, path)
}

// signatureStampContext 按取消Context读取当前页指定签章外观，不借用其他文档或版本的缓存
// 入参: ctx 取消Context, page 页面索引, path 签名及外观标识
// 返回: Stamp 当前外观, error 页面、签名、取消或读取错误
func (e *Editor) signatureStampContext(ctx context.Context, page int, path ObjectPath) (Stamp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Stamp{}, err
	}
	if page < 0 || page >= len(e.pages) {
		return Stamp{}, fmt.Errorf("page index %d out of range", page)
	}
	if err := validateSignatureStampPath(path); err != nil {
		return Stamp{}, err
	}
	if e.source == nil || e.source.pages[e.pages[page].ID] == nil {
		return Stamp{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	reader := e.source.reader
	doc, err := reader.docContext(ctx)
	if err != nil {
		return Stamp{}, err
	}
	if doc.Signatures == "" {
		return Stamp{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	stamps, err := reader.PageStampsContext(ctx, e.pages[page].ID)
	if err != nil {
		return Stamp{}, err
	}
	for _, stamp := range stamps {
		if stamp.ID == path.ID && stamp.SignatureID == path.Signature {
			return stamp, nil
		}
	}
	return Stamp{}, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
}

// exportSignatureStampImage 导出签章外观图片字节，支持在只读内存副本上忽略Clip以导出完整原图
// 入参: ctx 取消Context, page 零基页面索引, path 签章对象路径, dpi 渲染分辨率, ignoreClip 是否忽略Clip导出完整原图
// 返回: []byte 图片字节, string 格式扩展名, string 建议文件名, error 导出或取消错误
func (e *Editor) exportSignatureStampImage(ctx context.Context, page int, path ObjectPath, dpi float64, ignoreClip bool) ([]byte, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	if dpi == 0 {
		dpi = signatureStampDefaultDPI
	}
	if err := validateSignatureStampDPI(dpi); err != nil {
		return nil, "", "", err
	}
	if err := validateSignatureStampPath(path); err != nil {
		return nil, "", "", err
	}
	stamp, err := e.signatureStampContext(ctx, page, path)
	if err != nil {
		return nil, "", "", err
	}
	if ignoreClip {
		stamp.Clip = nil
	}
	base := "seal_" + signatureStampFileToken(stamp.SignatureID) + "_" + signatureStampFileToken(stamp.ID)
	if ext, ok := signatureStampDirectFormat(stamp); ok {
		return bytes.Clone(stamp.Data), ext, base + "." + ext, nil
	}
	data, err := e.renderStampPNG(ctx, stamp, dpi)
	if err != nil {
		return nil, "", "", err
	}
	return data, "png", base + ".png", nil
}

// renderStampPNG 复用编辑器字体与度量缓存构造透明背景单页视图，将签章按当前可见范围渲染为高清透明PNG
// 入参: ctx 取消Context, stamp 签章外观, dpi 渲染分辨率
// 返回: []byte 透明底PNG字节, error 渲染或取消错误
func (e *Editor) renderStampPNG(ctx context.Context, stamp Stamp, dpi float64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(stamp.Data) == 0 {
		return nil, fmt.Errorf("empty stamp data")
	}
	visible := stamp.Bounds()
	if !signatureWriteBoxValid(visible) {
		return nil, fmt.Errorf("invalid stamp visible bounds")
	}
	if dpi == 0 {
		dpi = signatureStampDefaultDPI
	}
	if err := validateSignatureStampDPI(dpi); err != nil {
		return nil, err
	}
	wPx, hPx := math.Ceil(visible.W*dpi/25.4), math.Ceil(visible.H*dpi/25.4)
	if !finite(wPx) || !finite(hPx) || wPx <= 0 || hPx <= 0 || wPx > signatureStampMaxRenderDim || hPx > signatureStampMaxRenderDim || wPx*hPx > signatureStampMaxRenderPixels {
		return nil, fmt.Errorf("stamp render dimensions %.0fx%.0f exceed limit", wPx, hPx)
	}
	preview := stamp
	preview.Type = strings.ToLower(strings.TrimSpace(stamp.Type))
	if preview.Type == "" {
		if mediaType, mediaData := probeSealMedia(stamp.Data); mediaType != "" {
			preview.Type = mediaType
			if len(mediaData) > 0 {
				preview.Data = mediaData
			}
		}
	}
	preview.Box = Box{X: stamp.Box.X - visible.X, Y: stamp.Box.Y - visible.Y, W: stamp.Box.W, H: stamp.Box.H}
	if stamp.Clip != nil {
		clip := *stamp.Clip
		preview.Clip = &clip
	}
	reader := &Reader{
		stamps:           map[string][]Stamp{"1": {preview}},
		sigIndexLoaded:   true,
		pageStampsLoaded: map[string]bool{"1": true},
		runtime:          e.runtime,
		compatibility:    e.compatibility,
	}
	page := &PageContent{
		ID:   "1",
		Area: PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(visible.W), ofdNumber(visible.H))},
	}
	renderer := e.newRenderer(reader)
	defer renderer.Close()
	if err := renderer.SetDPI(dpi); err != nil {
		return nil, err
	}
	renderer.SetTransparentBackground(true)
	var buf bytes.Buffer
	if err := renderer.RenderToPNGContext(ctx, page, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// loadSignatureStampContext 读取当前快照下的签名列表与活动签名条目
// 入参: ctx 取消Context, reader 独立快照阅读器, doc 当前文档结构
// 返回: string 签名列表路径, []byte 签名列表原文, Signatures 解析结果, []Signature 活动签名条目, error 读取或解析错误
func (e *Editor) loadSignatureStampContext(ctx context.Context, reader *Reader, doc *Document) (string, []byte, Signatures, []Signature, error) {
	if doc.Signatures == "" {
		return "", nil, Signatures{}, nil, fmt.Errorf("signature appearance not found")
	}
	listName := reader.resolvePackagePath(reader.ResPath(doc.Signatures))
	data, err := reader.readFileViewContext(ctx, listName)
	if err != nil {
		return "", nil, Signatures{}, nil, err
	}
	var list Signatures
	if err := xml.Unmarshal(data, &list); err != nil {
		return "", nil, Signatures{}, nil, err
	}
	entries, err := reader.viewSignatureEntries(ctx, listName, list)
	if err != nil {
		return "", nil, Signatures{}, nil, err
	}
	return listName, data, list, entries, nil
}

// changeSignatureStamps 原子修改或移除签章外观，保留签名值，由验签反映修改后的真实状态
// 入参: ctx 取消Context, page 页面索引, paths 签章外观路径列表, matrix 变换矩阵，nil表示移除
// 返回: error 修改或提交错误
func (e *Editor) changeSignatureStamps(ctx context.Context, page int, paths []ObjectPath, matrix *Matrix) error {
	if matrix == nil {
		return e.transformSignatureStamps(ctx, page, paths, nil)
	}
	matrices := make([]Matrix, len(paths))
	for i := range matrices {
		matrices[i] = *matrix
	}
	return e.transformSignatureStamps(ctx, page, paths, matrices)
}

// transformSignatureStamps 原子对多个签章外观分别施加平移缩放或批量移除，单次提交快照并记录撤销历史
// 入参: ctx 取消Context, page 页面索引, paths 签章外观路径列表, matrices 各路径对应矩阵，nil表示全部移除
// 返回: error 修改或提交错误
func (e *Editor) transformSignatureStamps(ctx context.Context, page int, paths []ObjectPath, matrices []Matrix) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if matrices != nil && len(matrices) != len(paths) {
		return fmt.Errorf("mismatched signature stamp transforms")
	}
	for _, matrix := range matrices {
		if matrix.b != 0 || matrix.c != 0 || matrix.a <= 0 || matrix.d <= 0 {
			return fmt.Errorf("signature appearances support translation and positive scaling")
		}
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
	if page < 0 || page >= len(doc.Pages.Page) {
		return fmt.Errorf("page index %d out of range", page)
	}
	listName, listData, _, entries, err := e.loadSignatureStampContext(ctx, reader, doc)
	if err != nil {
		return err
	}
	files := make(map[string]*signatureStampEdit)
	seen := make(map[[2]string]bool, len(paths))
	for i, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := [2]string{path.Signature, path.ID}
		if seen[key] {
			continue
		}
		seen[key] = true
		index := slices.IndexFunc(entries, func(signature Signature) bool { return signature.ID == path.Signature })
		if index < 0 {
			return fmt.Errorf("signature not found: %s", path.Signature)
		}
		name := reader.resolvePackagePath(signatureRefPath(listName, entries[index].BaseLoc))
		file := files[path.Signature]
		if file == nil {
			sigData, err := reader.readFileViewContext(ctx, name)
			if err != nil {
				return err
			}
			root, err := parseEditorXMLContext(ctx, sigData)
			if err != nil {
				return err
			}
			file = &signatureStampEdit{data: sigData, root: root}
			files[path.Signature] = file
		}
		info := file.root.child("SignedInfo")
		if info == nil {
			return fmt.Errorf("missing SignedInfo")
		}
		var target *editorXML
		for _, node := range info.children {
			if node.matchesOFD("StampAnnot") && node.attr("ID") == path.ID && sameResourceID(node.attr("PageRef"), doc.Pages.Page[page].ID) {
				target = node
				break
			}
		}
		if target == nil {
			return fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
		}
		if matrices == nil {
			file.patches = append(file.patches, editorXMLPatch{start: target.start, end: target.end})
			continue
		}
		matrix := matrices[i]
		box, err := parseSignatureStampBox(target.attr("Boundary"))
		if err != nil {
			return err
		}
		box = matrix.TransformBox(box)
		if !signatureWriteBoxValid(box) {
			return fmt.Errorf("invalid signature appearance boundary")
		}
		if matrix == IdentityMatrix() {
			continue
		}
		patch, err := editorXMLAttributePatch(file.data, target, "Boundary", signatureWriteBox(box))
		if err != nil {
			return err
		}
		if value := target.attr("Clip"); value != "" {
			clip, err := parseSignatureStampBox(value)
			if err != nil {
				return err
			}
			clip = Box{X: clip.X * matrix.a, Y: clip.Y * matrix.d, W: clip.W * matrix.a, H: clip.H * matrix.d}
			header := *target
			header.start, header.open, header.end = 0, len(patch.data), -1
			if target.open == target.end {
				header.end = header.open
			}
			clipPatch, err := editorXMLAttributePatch(patch.data, &header, "Clip", signatureWriteBox(clip))
			if err != nil {
				return err
			}
			patch.data = clipPatch.data
		}
		file.patches = append(file.patches, patch)
	}
	changes := make(map[string][]byte)
	for id, file := range files {
		if len(file.patches) != 0 {
			changes[id] = editorPatchXML(file.data, file.patches)
		}
	}
	return e.commitSignatureStampChanges(ctx, reader, listName, listData, changes, "")
}

// editSignatureStampCrop 更新或移除单个签章外观的Clip属性并提交快照
// 入参: ctx 取消Context, page 页面索引, path 签章路径, box 页面绝对裁剪框，nil表示清空Clip
// 返回: error 修改或提交错误
func (e *Editor) editSignatureStampCrop(ctx context.Context, page int, path ObjectPath, box *Box) error {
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
	if page < 0 || page >= len(doc.Pages.Page) {
		return fmt.Errorf("page index %d out of range", page)
	}
	listName, listData, _, entries, err := e.loadSignatureStampContext(ctx, reader, doc)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(entries, func(signature Signature) bool { return signature.ID == path.Signature })
	if index < 0 {
		return fmt.Errorf("signature not found: %s", path.Signature)
	}
	name := reader.resolvePackagePath(signatureRefPath(listName, entries[index].BaseLoc))
	sigData, err := reader.readFileViewContext(ctx, name)
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, sigData)
	if err != nil {
		return err
	}
	info := root.child("SignedInfo")
	if info == nil {
		return fmt.Errorf("missing SignedInfo")
	}
	var target *editorXML
	for _, node := range info.children {
		if node.matchesOFD("StampAnnot") && node.attr("ID") == path.ID && sameResourceID(node.attr("PageRef"), doc.Pages.Page[page].ID) {
			target = node
			break
		}
	}
	if target == nil {
		return fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
	}
	var clipVal *string
	if box != nil {
		boundary, err := parseSignatureStampBox(target.attr("Boundary"))
		if err != nil {
			return err
		}
		x0, y0 := max(boundary.X, box.X), max(boundary.Y, box.Y)
		x1, y1 := min(boundary.X+boundary.W, box.X+box.W), min(boundary.Y+boundary.H, box.Y+box.H)
		w, h := x1-x0, y1-y0
		if !finite(w) || !finite(h) || w <= 1e-9 || h <= 1e-9 {
			return fmt.Errorf("crop box does not intersect signature appearance")
		}
		rel := Box{X: x0 - boundary.X, Y: y0 - boundary.Y, W: w, H: h}
		if !(rel.X <= 1e-9 && rel.Y <= 1e-9 && math.Abs(rel.W-boundary.W) <= 1e-9 && math.Abs(rel.H-boundary.H) <= 1e-9) {
			encoded := signatureWriteBox(rel)
			clipVal = &encoded
		}
	}
	if clipVal == nil && !target.hasAttr("Clip") || clipVal != nil && target.hasAttr("Clip") && target.attr("Clip") == *clipVal {
		return nil
	}
	patch, err := editorXMLAttributeChange(sigData, target, "Clip", clipVal)
	if err != nil {
		return err
	}
	changes := map[string][]byte{path.Signature: editorPatchXML(sigData, []editorXMLPatch{patch})}
	return e.commitSignatureStampChanges(ctx, reader, listName, listData, changes, "")
}

// copySignatureStampPaths 扫描全部签名标识上限并在对应Signature.xml中批量克隆StampAnnot，同步更新Signatures.xml的MaxSignId
// 入参: ctx 取消Context, srcPage 源页索引, paths 源签章路径列表, dstPage 目标页索引, dx 横向位移, dy 纵向位移
// 返回: []ObjectPath 新签章路径列表, error 克隆或提交错误
func (e *Editor) copySignatureStampPaths(ctx context.Context, srcPage int, paths []ObjectPath, dstPage int, dx, dy float64) ([]ObjectPath, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !finite(dx) || !finite(dy) {
		return nil, fmt.Errorf("invalid signature stamp copy offset")
	}
	if len(paths) == 0 {
		return nil, nil
	}
	reader, err := e.readerContext(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	doc, err := reader.docContext(ctx)
	if err != nil {
		return nil, err
	}
	if srcPage < 0 || srcPage >= len(doc.Pages.Page) {
		return nil, fmt.Errorf("page index %d out of range", srcPage)
	}
	if dstPage < 0 || dstPage >= len(doc.Pages.Page) {
		return nil, fmt.Errorf("page index %d out of range", dstPage)
	}
	listName, listData, list, entries, err := e.loadSignatureStampContext(ctx, reader, doc)
	if err != nil {
		return nil, err
	}
	srcPageID, dstPageID := doc.Pages.Page[srcPage].ID, doc.Pages.Page[dstPage].ID
	var seq signatureIDSequence
	seq.observe(list.MaxSignID)
	allUsed := make(map[string]bool, len(list.List)*2)
	sigRawCache := make(map[string][]byte, len(list.List))
	for _, ref := range list.List {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ref.ID != "" {
			allUsed[ref.ID] = true
			seq.observe(ref.ID)
		}
		sigLoc := reader.resolvePackagePath(signatureRefPath(listName, ref.BaseLoc))
		if !validPackagePath(sigLoc) {
			continue
		}
		sigData, ok := sigRawCache[sigLoc]
		if !ok {
			var readErr error
			sigData, readErr = reader.readFileViewContext(ctx, sigLoc)
			if readErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			sigRawCache[sigLoc] = sigData
		}
		sigFile, parseErr := parseSignatureFile(sigData)
		if parseErr != nil {
			continue
		}
		for _, stamp := range sigFile.SignedInfo.StampAnnot {
			if stamp.ID != "" {
				allUsed[stamp.ID] = true
				seq.observe(stamp.ID)
			}
		}
	}
	if err := observeDocumentSignatureIDs(ctx, reader, reader.documentIndex, listName, &seq); err != nil {
		return nil, err
	}
	files := make(map[string]*signatureStampCopyFile)
	seen := make(map[[2]string]bool, len(paths))
	result := make([]ObjectPath, len(paths))
	for i, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validateSignatureStampPath(path); err != nil {
			return nil, err
		}
		key := [2]string{path.Signature, path.ID}
		if seen[key] {
			return nil, fmt.Errorf("invalid or duplicate signature appearance path")
		}
		seen[key] = true
		index := slices.IndexFunc(entries, func(signature Signature) bool { return signature.ID == path.Signature })
		if index < 0 {
			return nil, fmt.Errorf("signature not found: %s", path.Signature)
		}
		file := files[path.Signature]
		if file == nil {
			name := reader.resolvePackagePath(signatureRefPath(listName, entries[index].BaseLoc))
			sigData, ok := sigRawCache[name]
			if !ok {
				var readErr error
				sigData, readErr = reader.readFileViewContext(ctx, name)
				if readErr != nil {
					return nil, readErr
				}
			}
			root, err := parseEditorXMLContext(ctx, sigData)
			if err != nil {
				return nil, err
			}
			info := root.child("SignedInfo")
			if info == nil {
				return nil, fmt.Errorf("missing SignedInfo")
			}
			used := make(map[string]bool)
			insertPos := info.close
			for _, node := range info.children {
				if node.matchesOFD("StampAnnot") {
					if id := node.attr("ID"); id != "" {
						used[id] = true
						allUsed[id] = true
						seq.observe(id)
					}
					insertPos = node.end
				}
			}
			file = &signatureStampCopyFile{data: sigData, root: root, insertPos: insertPos, used: used}
			files[path.Signature] = file
		}
		info := file.root.child("SignedInfo")
		var target *editorXML
		for _, node := range info.children {
			if node.matchesOFD("StampAnnot") && node.attr("ID") == path.ID && sameResourceID(node.attr("PageRef"), srcPageID) {
				target = node
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("signature appearance not found: %s/%s", path.Signature, path.ID)
		}
		box, err := parseSignatureStampBox(target.attr("Boundary"))
		if err != nil {
			return nil, err
		}
		moved := Box{X: box.X + dx, Y: box.Y + dy, W: box.W, H: box.H}
		if !signatureWriteBoxValid(moved) {
			return nil, fmt.Errorf("invalid signature appearance boundary")
		}
		var newID string
		for {
			candidate, err := seq.next()
			if err != nil {
				return nil, err
			}
			if !allUsed[candidate] && !file.used[candidate] && ofdXMLIDValid(candidate) {
				newID = candidate
				allUsed[newID] = true
				file.used[newID] = true
				break
			}
		}
		cloned, err := cloneSignatureStampNode(file.data, target, newID, dstPageID, moved)
		if err != nil {
			return nil, err
		}
		file.clones.Write(cloned)
		result[i] = ObjectPath{ID: newID, Signature: path.Signature}
	}
	changes := make(map[string][]byte, len(files))
	for id, file := range files {
		if file.clones.Len() != 0 {
			changes[id] = editorPatchXML(file.data, []editorXMLPatch{{start: file.insertPos, end: file.insertPos, data: file.clones.Bytes()}})
		}
	}
	maxSignID := ""
	if len(changes) != 0 {
		maxSignID = "s" + strconv.FormatUint(uint64(seq), 10)
	}
	if err := e.commitSignatureStampChanges(ctx, reader, listName, listData, changes, maxSignID); err != nil {
		return nil, err
	}
	return result, nil
}

// commitSignatureStampChanges 隔离共享签名描述、校验受保护依赖并原子提交资源快照
// 入参: ctx 取消Context, reader 独立快照阅读器, listName 签名列表路径, listData 签名列表原文, changes 按签名标识保存的修改, maxSignID 需同步更新的MaxSignId
// 返回: error 依赖、版本或提交错误
func (e *Editor) commitSignatureStampChanges(ctx context.Context, reader *Reader, listName string, listData []byte, changes map[string][]byte, maxSignID string) error {
	if len(changes) == 0 {
		return nil
	}
	modified := make(map[string]bool, len(changes))
	for id := range changes {
		modified[id] = true
	}
	changes, err := reader.signatureStampChanges(ctx, listName, changes, maxSignID)
	if err != nil {
		return err
	}
	protected, dependencies, err := reader.signatureRemovalProtected(ctx, listName, modified, reader.versionInfo != nil)
	if err != nil {
		return err
	}
	ofdPath := reader.resolvePackagePath("OFD.xml")
	cleanList := reader.resolvePackagePath(listName)
	detachedPrunedList := ""
	if changes[ofdPath] != nil && !dependencies[cleanList] {
		prunedOrig, pruneErr := reader.pruneDetachedSharedSignatureList(ctx, cleanList, listData, reader.documentIndex, nil)
		if pruneErr != nil {
			return pruneErr
		}
		if prunedOrig != nil {
			changes[cleanList] = prunedOrig
			detachedPrunedList = cleanList
		}
	}
	if reader.versionInfo != nil {
		var addFiles []string
		for name := range changes {
			clean := reader.resolvePackagePath(name)
			if !strings.EqualFold(clean, "OFD.xml") && validPackagePath(clean) && !reader.hasPackageFile(clean) {
				addFiles = append(addFiles, clean)
			}
		}
		if len(addFiles) != 0 {
			slices.Sort(addFiles)
			verLoc := reader.resolvePackagePath(reader.versionInfo.Location)
			_, updatedVer, err := signatureUpdateVersionManifest(ctx, reader, verLoc, "", "", addFiles, nil)
			if err != nil {
				return err
			}
			if updatedVer != nil {
				changes[verLoc] = updatedVer
			}
		}
	}
	for _, file := range slices.Sorted(maps.Keys(changes)) {
		clean := reader.resolvePackagePath(file)
		if detachedPrunedList != "" && clean == detachedPrunedList && !dependencies[clean] {
			continue
		}
		if !protected[clean] {
			continue
		}
		same, err := packageDataEqual(ctx, reader, clean, changes[file])
		if err != nil {
			return err
		}
		if !same {
			if strings.EqualFold(clean, "OFD.xml") {
				return fmt.Errorf("%w: protected file %s", ErrOFDEntryProtected, clean)
			}
			return fmt.Errorf("%w: protected file %s", ErrSignatureDependency, clean)
		}
	}
	parts := maps.Clone(reader.files)
	if parts == nil {
		parts = make(map[string][]byte, len(changes))
	}
	maps.Copy(parts, changes)
	reader.files = parts
	return e.commitResourceSnapshot(ctx, reader)
}
