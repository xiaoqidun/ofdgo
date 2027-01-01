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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"strings"
)

// pageReferenceNode 记录跳转引用扫描中的父节点及删除范围
type pageReferenceNode struct {
	name              string
	start, patch      int
	children, removed int
	standard, drop    bool
}

// pageTemplateTransformKey 标识同事务内可复用的已变换模板页副本
type pageTemplateTransformKey struct {
	id      string
	matrix  Matrix
	newPhys Box
	clamp   bool
}

// pruneCreatedPageReferences 清理创作文档中被明确删除页面的直接跳转，不检查其他目标是否可达
// 入参: ctx 取消上下文, data 创作XML, removed 已删除页面标识
// 返回: []byte 更新后的XML, error 解析或取消错误
func pruneCreatedPageReferences(ctx context.Context, data []byte, removed map[string]bool) ([]byte, error) {
	d := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	var stack []pageReferenceNode
	var patches []editorXMLPatch
	root := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start := int(d.InputOffset())
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			node := pageReferenceNode{name: token.Name.Local, start: start, patch: len(patches), standard: token.Name.Space == ofdNamespace2016}
			if len(stack) == 0 {
				if root {
					return nil, fmt.Errorf("multiple XML roots")
				}
				root = true
			} else {
				parent := &stack[len(stack)-1]
				parent.children++
				node.standard = node.standard && parent.standard
			}
			if node.standard && node.name == "Dest" && len(stack) >= 2 && stack[len(stack)-1].name == "Goto" && stack[len(stack)-2].name == "Action" {
				for _, attr := range token.Attr {
					if attr.Name.Space == "" && attr.Name.Local == "PageID" && removed[editorResourceID(attr.Value)] {
						stack[len(stack)-2].drop = true
					}
				}
			}
			stack = append(stack, node)
		case xml.EndElement:
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if node.drop || node.standard && node.name == "Actions" && node.removed > 0 && node.children == node.removed {
				patches = append(patches[:node.patch], editorXMLPatch{start: node.start, end: int(d.InputOffset())})
				if len(stack) > 0 {
					stack[len(stack)-1].removed++
				}
			}
		}
	}
	if !root {
		return nil, fmt.Errorf("empty XML document")
	}
	if len(patches) > 0 {
		data = editorPatchXML(data, patches)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// editorPageLocation 按所在XML解析引用，绝对路径以包根目录为基准
// 入参: reader 原包, parts 覆盖条目, name 所在XML, value 路径
// 返回: string 包内路径, error 路径不存在
func editorPageLocation(reader *Reader, parts map[string][]byte, name, value string) (string, error) {
	return editorPageResourceLocation(reader, parts, name, "", value)
}

// editorPageResourceLocation 按所在XML与可选资源基准目录解析引用
// 入参: reader 原包, parts 覆盖条目, name 所在XML, base 资源基准目录, value 路径
// 返回: string 包内路径, error 路径不存在
func editorPageResourceLocation(reader *Reader, parts map[string][]byte, name, base, value string) (string, error) {
	candidate := resolveResourcePath(name, base, value)
	if !validPackagePath(candidate) {
		return "", fmt.Errorf("page reference %q in %s not found", value, name)
	}
	if _, ok := parts[candidate]; ok {
		return candidate, nil
	}
	actual := reader.resolvePackagePath(candidate)
	if _, ok := parts[actual]; ok {
		return actual, nil
	}
	if reader.hasPackageFile(actual) {
		return actual, nil
	}
	return "", fmt.Errorf("page reference %q in %s not found: %w", value, name, os.ErrNotExist)
}

// clipObjectToBox 为基本对象追加页面坐标矩形交集裁剪，避免裁除区域内容越界显示
// 入参: object 待裁剪对象指针, box 页面坐标矩形区域
// 返回: error 变换或路径构造错误
func clipObjectToBox(object *GraphicObject, box Box) error {
	clips := editorObjectClips(object)
	if clips == nil {
		return nil
	}
	boundary, ctm := editorGeometry(*object)
	frame, err := ParseBox(boundary)
	if err != nil {
		return err
	}
	if *clips == nil {
		*clips = &Clips{}
	}
	matrix := IdentityMatrix()
	if (*clips).usesObjectMatrix() {
		if object.Type == "ImageObject" && ctm == "" {
			ctm = Matrix{a: frame.W, d: frame.H}.String()
		}
		var ok bool
		matrix, ok = NewMatrix(ctm).Invert()
		if !ok {
			return fmt.Errorf("object %q transform is not invertible", editorObjectID(*object))
		}
	}
	area := Box{X: box.X - frame.X, Y: box.Y - frame.Y, W: box.W, H: box.H}
	shape, err := NewShape(ShapeRectangle, area)
	if err != nil {
		return err
	}
	fill, stroke := true, false
	shape.Fill, shape.Stroke = &fill, &stroke
	clip := Clip{Area: []ClipArea{{CTM: matrix.String(), Path: []PathObject{shape}}}}
	if slices.ContainsFunc((*clips).Clip, func(previous Clip) bool { return clipEqual(previous, clip) }) {
		return nil
	}
	(*clips).Clip = append((*clips).Clip, clip)
	return nil
}

// transformPageArea 计算页面旋转或裁剪后的四框区域定义
// 入参: area 原页面区域, matrix 页面仿射矩阵, newPhys 新物理边界, clamp 是否裁交至新物理边界内
// 返回: PageArea 新页面区域
func transformPageArea(area PageArea, matrix Matrix, newPhys Box, clamp bool) PageArea {
	next := PageArea{PhysicalBox: editorBoxString(newPhys)}
	mapBox := func(raw string) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		b, err := ParseBox(raw)
		if err != nil || b.W <= 0 || b.H <= 0 {
			return ""
		}
		tb := matrix.TransformBox(b)
		if clamp {
			x1 := math.Max(newPhys.X, tb.X)
			y1 := math.Max(newPhys.Y, tb.Y)
			x2 := math.Min(newPhys.X+newPhys.W, tb.X+tb.W)
			y2 := math.Min(newPhys.Y+newPhys.H, tb.Y+tb.H)
			if x2 <= x1 || y2 <= y1 {
				return ""
			}
			tb = Box{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
		}
		return editorBoxString(tb)
	}
	next.ApplicationBox = mapBox(area.ApplicationBox)
	next.ContentBox = mapBox(area.ContentBox)
	next.BleedBox = mapBox(area.BleedBox)
	return next
}

// xmlMayContainDestTargets 轻量检测原始XML字节是否可能包含指向目标页的Goto或Dest节点
// 入参: data 原始XML字节, targets 目标页归一化标识集合
// 返回: bool 是否需要解析并改写
func xmlMayContainDestTargets(data []byte, targets map[string]Matrix) bool {
	if len(data) == 0 || len(targets) == 0 {
		return false
	}
	if !bytes.Contains(data, []byte("Dest")) && !bytes.Contains(data, []byte("Goto")) {
		return false
	}
	if !bytes.Contains(data, []byte("PageID")) {
		return false
	}
	if bytes.Contains(data, []byte("&#")) {
		return true
	}
	for targetID := range targets {
		if targetID != "" && bytes.Contains(data, []byte(targetID)) {
			return true
		}
	}
	return false
}

// transformDestCoords 按页面变换矩阵转换指向目标页的Dest跳转坐标
// 入参: dest 跳转目标指针, targetID 归一化目标页面标识, matrix 页面仿射矩阵
// 返回: bool 是否修改了目标属性
func transformDestCoords(dest *Dest, targetID string, matrix Matrix) bool {
	if editorResourceID(dest.PageID) != targetID {
		return false
	}
	swapped := math.Abs(matrix.a) < 1e-9 && math.Abs(matrix.d) < 1e-9 && math.Abs(matrix.b) > 1e-9 && math.Abs(matrix.c) > 1e-9
	switch dest.Type {
	case "XYZ":
		if dest.Left == nil && dest.Top == nil {
			return false
		}
		var x, y float64
		if dest.Left != nil {
			x = *dest.Left
		}
		if dest.Top != nil {
			y = *dest.Top
		}
		nx, ny := matrix.Transform(x, y)
		if !finite(nx) || !finite(ny) {
			return false
		}
		dest.Left, dest.Top = float64Ptr(nx), float64Ptr(ny)
		return true
	case "FitR":
		if dest.Left == nil && dest.Right == nil && dest.Top == nil && dest.Bottom == nil {
			return false
		}
		var x0, y0, x1, y1 float64
		if dest.Left != nil {
			x0 = *dest.Left
		}
		if dest.Right != nil {
			x1 = *dest.Right
		}
		if dest.Top != nil {
			y0 = *dest.Top
		}
		if dest.Bottom != nil {
			y1 = *dest.Bottom
		}
		tb := matrix.TransformBox(Box{X: math.Min(x0, x1), Y: math.Min(y0, y1), W: math.Abs(x1 - x0), H: math.Abs(y1 - y0)})
		if !finite(tb.X) || !finite(tb.Y) || !finite(tb.W) || !finite(tb.H) {
			return false
		}
		dest.Left, dest.Top = float64Ptr(tb.X), float64Ptr(tb.Y)
		dest.Right, dest.Bottom = float64Ptr(tb.X+tb.W), float64Ptr(tb.Y+tb.H)
		return true
	case "FitH":
		if dest.Top == nil {
			return false
		}
		nx, ny := matrix.Transform(0, *dest.Top)
		if swapped {
			if !finite(nx) {
				return false
			}
			dest.Type, dest.Left, dest.Top = "FitV", float64Ptr(nx), nil
			return true
		}
		if !finite(ny) {
			return false
		}
		dest.Top = float64Ptr(ny)
		return true
	case "FitV":
		if dest.Left == nil {
			return false
		}
		nx, ny := matrix.Transform(*dest.Left, 0)
		if swapped {
			if !finite(ny) {
				return false
			}
			dest.Type, dest.Top, dest.Left = "FitH", float64Ptr(ny), nil
			return true
		}
		if !finite(nx) {
			return false
		}
		dest.Left = float64Ptr(nx)
		return true
	}
	return false
}

// patchDestinationXMLMulti 修补XML文档内全部指向批量目标页的Dest节点坐标属性
// 入参: data XML字节, targets 归一化目标页面标识到仿射矩阵的映射
// 返回: []byte 修补后的XML, bool 是否有变更, error 解析或编码错误
func patchDestinationXMLMulti(data []byte, targets map[string]Matrix) ([]byte, bool, error) {
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, false, err
	}
	return patchDestinationXMLInNodeMulti(data, root, targets)
}

// patchDestinationXMLInNodeMulti 修补指定XML子树内所有指向批量目标页的Dest节点坐标属性
// 入参: data XML完整字节, root 子树根节点, targets 归一化目标页面标识到仿射矩阵的映射
// 返回: []byte 修补后的XML, bool 是否有变更, error 解析或编码错误
func patchDestinationXMLInNodeMulti(data []byte, root *editorXML, targets map[string]Matrix) ([]byte, bool, error) {
	var patches []editorXMLPatch
	var walk func(*editorXML) error
	walk = func(node *editorXML) error {
		if node.matchesOFD("Dest") {
			targetID := editorResourceID(node.attr("PageID"))
			if matrix, ok := targets[targetID]; ok {
				var dest Dest
				if err := xml.Unmarshal(data[node.start:node.end], &dest); err == nil && transformDestCoords(&dest, targetID, matrix) {
					fmtOpt := func(v *float64) string {
						if v == nil {
							return ""
						}
						return ofdNumber(*v)
					}
					attrs := [5]struct {
						name  string
						value string
					}{
						{"Type", dest.Type},
						{"Left", fmtOpt(dest.Left)},
						{"Top", fmtOpt(dest.Top)},
						{"Right", fmtOpt(dest.Right)},
						{"Bottom", fmtOpt(dest.Bottom)},
					}
					updated := data[node.start:node.end]
					for _, item := range attrs {
						curRoot, err := parseEditorXML(updated)
						if err != nil {
							return err
						}
						if item.value == "" && curRoot.attr(item.name) == "" {
							continue
						}
						updated, err = editorStructureAttribute(updated, curRoot, item.name, item.value)
						if err != nil {
							return err
						}
					}
					patches = append(patches, editorXMLPatch{start: node.start, end: node.end, data: updated})
				}
			}
			return nil
		}
		for _, child := range node.children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, false, err
	}
	if len(patches) == 0 {
		return data, false, nil
	}
	return editorPatchXML(data, patches), true, nil
}

// resolveTemplatePageRes 将克隆模板页的PageRes相对路径标准化为包内绝对路径
// 入参: r 文档阅读器, tplDir 原模板所在目录, pageRes 原PageRes路径列表
// 返回: []string 标准化后的PageRes路径列表
func resolveTemplatePageRes(r *Reader, tplDir string, pageRes []string) []string {
	if len(pageRes) == 0 {
		return pageRes
	}
	resolved := make([]string, len(pageRes))
	for i, loc := range pageRes {
		trimmed := strings.TrimSpace(loc)
		if trimmed == "" || strings.HasPrefix(trimmed, "/") {
			resolved[i] = trimmed
			continue
		}
		candidate := cleanPackagePath(path.Join(tplDir, trimmed))
		if r.hasPackageFile(candidate) {
			resolved[i] = "/" + candidate
		} else {
			resolved[i] = "/" + cleanPackagePath(r.ResPath(trimmed))
		}
	}
	return resolved
}

// marshalTransformedTemplateXML 将变换后的模板PageContent编码为标准OFD页面XML字节
// 入参: page 模板页面内容
// 返回: []byte XML字节, error 编码错误
func marshalTransformedTemplateXML(page *PageContent) ([]byte, error) {
	copyPage := cloneEditorData(*page)
	copyPage.XMLName = xml.Name{Space: ofdNamespace2016, Local: "Page"}
	for i := range copyPage.Content.Layer {
		layer := &copyPage.Content.Layer[i]
		layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject, layer.PageBlock = nil, nil, nil, nil, nil
		layer.Objects = slices.Clone(layer.Objects)
	}
	var buf bytes.Buffer
	out := acquireOFDXML(&buf, false)
	defer releaseOFDXML(out)
	out.page(copyPage)
	if err := out.finish(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// pruneDocumentReferences 在输出快照中清理已删除页面和附件的引用，不修改历史快照或其他文档
// 沿当前文档、页面、模板、资源、注释和签名索引检查，不进入附件、私有扩展和签名原始凭据
// 版本包及多文档共享签名列表通过独立副本隔离更新当前视图可见的签名列表与签名描述，保留历史版本及其他文档原始签名快照
// 入参: ctx 取消上下文, parts 输出覆盖条目, generated 本次自产页面及引用，可为nil
// 返回: map[string]string 版本签名路径替换映射, error 读取、解析或取消错误
func (e *Editor) pruneDocumentReferences(ctx context.Context, parts map[string][]byte, generated map[string]editorGeneratedReferences) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	removed := maps.Clone(e.removedPages)
	if removed == nil {
		removed = make(map[string]bool)
	}
	e.source.forEachPage(func(id string, _ *editorSourcePage) bool {
		removed[editorResourceID(id)] = true
		return true
	})
	for id := range e.source.annotationPages {
		removed[editorResourceID(id)] = true
	}
	for _, page := range e.pages {
		delete(removed, editorResourceID(page.ID))
	}
	delete(removed, "")
	if len(removed) == 0 && len(e.source.removedAttachments) == 0 {
		return nil, nil
	}
	reader := e.source.reader
	bookmarks := make(map[string]bool)
	for _, bookmark := range e.source.document.Bookmarks.Bookmark {
		if removed[editorResourceID(bookmark.Dest.PageID)] {
			bookmarks[bookmark.Name] = true
		}
	}
	queue := []string{reader.documentRoot}
	isolateSignatures := false
	if name := e.source.document.Signatures; len(removed) != 0 && name != "" {
		isolateSignatures = reader.ofd.DocBody[reader.documentIndex].versioned
		if !isolateSignatures {
			var err error
			isolateSignatures, err = reader.signatureListSharedWithOtherDoc(ctx, reader.ResPath(name))
			if err != nil {
				return nil, err
			}
		}
		if !isolateSignatures {
			queue = append(queue, reader.ResPath(name))
		}
	}
	seen := make(map[string]bool)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		data, ok := parts[name]
		if !ok {
			var err error
			data, err = reader.readFileViewContext(ctx, name)
			if err != nil {
				return nil, err
			}
		} else if known := generated[name]; data == nil && known.staged != nil {
			input := imageInput{ReadCloser: known.staged.open(), ctx: ctx}
			var err error
			data, err = io.ReadAll(input)
			input.Close()
			if err != nil {
				return nil, err
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, err
		}
		resBase := ""
		if root.name.Local == "Res" {
			resBase = root.attr("BaseLoc")
		}
		var patches []editorXMLPatch
		var walk func(*editorXML) error
		walk = func(node *editorXML) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if classifyOFDNamespace(node.name.Space) == ofdXMLUnknown {
				return nil
			}
			remove := false
			switch node.name.Local {
			case "Action":
				if target := node.child("Goto"); target != nil {
					if dest := target.child("Dest"); dest != nil {
						remove = removed[editorResourceID(dest.attr("PageID"))]
					} else if bookmark := target.child("Bookmark"); bookmark != nil {
						remove = bookmarks[bookmark.attr("Name")]
					}
				} else if attachment := node.child("GotoA"); attachment != nil {
					remove = e.source.removedAttachments[attachment.attr("AttachID")]
				}
			case "Bookmark":
				if node.parent != nil && node.parent.name.Local == "Bookmarks" {
					remove = bookmarks[node.attr("Name")]
				}
			case "Page":
				if root.name.Local == "Annotations" {
					remove = removed[editorResourceID(node.attr("PageID"))]
				}
			case "Dest":
				remove = removed[editorResourceID(node.attr("PageID"))]
			case "StampAnnot":
				remove = removed[editorResourceID(node.attr("PageRef"))]
			case "Extension":
				remove = removed[editorResourceID(node.attr("RefId"))]
			}
			if remove {
				patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
				return nil
			}
			var location, locBase string
			optional := false
			switch node.name.Local {
			case "Page":
				if node.parent != nil && node.parent.name.Local == "Pages" {
					location = node.attr("BaseLoc")
				} else if root.name.Local == "Annotations" {
					location, optional = strings.TrimSpace(node.attr("FileLoc")), true
				}
			case "TemplatePage", "Signature":
				if node.parent != nil && (node.parent.name.Local == "CommonData" || node.parent.name.Local == "Signatures") {
					location = node.attr("BaseLoc")
				}
			case "CompositeGraphicUnit":
				if root.name.Local == "Res" && node.parent != nil && node.parent.name.Local == "CompositeGraphicUnits" {
					location, locBase = strings.TrimSpace(node.attr("BaseLoc")), resBase
				}
			case "PublicRes", "DocumentRes", "PageRes", "Extensions":
				if len(node.children) == 0 {
					location = strings.TrimSpace(editorImportText(data, node))
				}
			case "Annotations":
				if len(node.children) == 0 {
					location, optional = strings.TrimSpace(editorImportText(data, node)), true
				}
			case "FileLoc":
				if root.name.Local == "Annotations" {
					location, optional = strings.TrimSpace(editorImportText(data, node)), true
				}
			case "CustomTags", "ExtendData", "Data":
				return nil
			}
			if location != "" {
				resolved, err := editorPageResourceLocation(reader, parts, name, locBase, location)
				if err != nil {
					if !optional || !errors.Is(err, os.ErrNotExist) {
						return err
					}
				} else {
					queue = append(queue, resolved)
				}
			}
			start := len(patches)
			for _, child := range node.children {
				if err := walk(child); err != nil {
					return err
				}
			}
			if (node.name.Local == "Actions" || node.name.Local == "Bookmarks") && len(node.children) > 0 && len(patches)-start == len(node.children) {
				empty := true
				for i, child := range node.children {
					empty = empty && patches[start+i].start == child.start && patches[start+i].end == child.end
				}
				if empty {
					patches = append(patches[:start], editorXMLPatch{start: node.start, end: node.end})
				}
			}
			return nil
		}
		if err := walk(root); err != nil {
			return nil, err
		}
		if len(patches) != 0 {
			parts[name] = editorPatchXML(data, patches)
			delete(generated, name)
		}
	}
	if isolateSignatures {
		remaps, err := e.pruneVersionSignatureReferences(ctx, parts, removed)
		if err != nil {
			return nil, err
		}
		return remaps, ctx.Err()
	}
	return nil, ctx.Err()
}

// pruneVersionSignatureReferences 在多版本或多文档共享签名列表删页时隔离更新当前视图可见签名中的悬空印章引用
// 入参: ctx 取消上下文, parts 输出覆盖条目, removed 已删除页面规范标识集合
// 返回: map[string]string 旧路径到新路径的替换映射, error 读取、解析或取消错误
func (e *Editor) pruneVersionSignatureReferences(ctx context.Context, parts map[string][]byte, removed map[string]bool) (map[string]string, error) {
	reader := e.source.reader
	listPath := cleanPackagePath(reader.ResPath(e.source.document.Signatures))
	if !validPackagePath(listPath) {
		return nil, nil
	}
	listData, ok := parts[listPath]
	if !ok {
		var err error
		listData, err = reader.readFileViewContext(ctx, listPath)
		if err != nil {
			return nil, err
		}
	}
	listRoot, err := parseEditorXMLContext(ctx, listData)
	if err != nil {
		return nil, err
	}
	var list Signatures
	if err := xml.Unmarshal(listData, &list); err != nil {
		return nil, err
	}
	currentEntries, err := reader.viewSignatureEntries(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	if len(currentEntries) == 0 {
		return nil, nil
	}
	allowed := make(map[[2]string]bool, len(currentEntries))
	for _, entry := range currentEntries {
		allowed[[2]string{entry.ID, entry.BaseLoc}] = true
	}
	staged := maps.Clone(parts)
	remaps := make(map[string]string)
	currentSigIDs := make(map[string]bool)
	var listPatches []editorXMLPatch
	for _, node := range listRoot.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigRef := Signature{ID: node.attr("ID"), BaseLoc: node.attr("BaseLoc"), Type: SignType(node.attr("Type"))}
		if !allowed[[2]string{sigRef.ID, sigRef.BaseLoc}] {
			continue
		}
		currentSigIDs[sigRef.ID] = true
		sigPath := cleanPackagePath(signatureRefPath(listPath, sigRef.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		if mapped := remaps[sigPath]; mapped != "" {
			patch, err := editorXMLAttributePatch(listData, node, "BaseLoc", "/"+mapped)
			if err != nil {
				return nil, err
			}
			listPatches = append(listPatches, patch)
			continue
		}
		sigData, exists := staged[sigPath]
		if !exists {
			sigData, err = reader.readFileViewContext(ctx, sigPath)
			if err != nil {
				return nil, err
			}
		}
		sigRoot, err := parseEditorXMLContext(ctx, sigData)
		if err != nil {
			return nil, err
		}
		var sigPatches []editorXMLPatch
		var walkSig func(*editorXML)
		walkSig = func(current *editorXML) {
			if classifyOFDNamespace(current.name.Space) == ofdXMLUnknown {
				return
			}
			if current.name.Local == "StampAnnot" && removed[editorResourceID(current.attr("PageRef"))] {
				sigPatches = append(sigPatches, editorXMLPatch{start: current.start, end: current.end})
				return
			}
			for _, child := range current.children {
				walkSig(child)
			}
		}
		walkSig(sigRoot)
		if len(sigPatches) == 0 {
			continue
		}
		newSigPath := packageAvailableName(reader, staged, sigPath)
		staged[newSigPath] = editorPatchXML(sigData, sigPatches)
		remaps[sigPath] = newSigPath
		patch, err := editorXMLAttributePatch(listData, node, "BaseLoc", "/"+newSigPath)
		if err != nil {
			return nil, err
		}
		listPatches = append(listPatches, patch)
	}
	if len(listPatches) == 0 {
		return nil, nil
	}
	appendOtherDocPrunes := func() ([]editorXMLPatch, error) {
		keepKeys, sharedWithOtherDoc, keyErr := reader.currentDocumentSignatureKeys(ctx, listPath, list)
		if keyErr != nil {
			return nil, keyErr
		}
		if !sharedWithOtherDoc {
			return listPatches, nil
		}
		pruned := slices.Clone(listPatches)
		for _, node := range listRoot.children {
			if !node.matchesOFD("Signature") {
				continue
			}
			if allowed[[2]string{node.attr("ID"), node.attr("BaseLoc")}] {
				continue
			}
			sigPath := cleanPackagePath(signatureRefPath(listPath, node.attr("BaseLoc")))
			if !validPackagePath(sigPath) || !keepKeys[[2]string{node.attr("ID"), sigPath}] {
				pruned = append(pruned, editorXMLPatch{start: node.start, end: node.end})
			}
		}
		return pruned, nil
	}
	pruneOriginalSharedList := func(skipCurrentVersion, detachedOFD bool) error {
		otherDocShared, shareErr := reader.signatureListSharedWithOtherDoc(ctx, listPath)
		if shareErr != nil || !otherDocShared {
			return shareErr
		}
		_, deps, depErr := reader.signatureRemovalProtected(ctx, "", nil, false)
		if depErr != nil {
			return depErr
		}
		if deps[listPath] {
			return nil
		}
		keepSameDocKeys, keepErr := reader.sameDocRetainedListKeys(ctx, listPath, list, skipCurrentVersion, detachedOFD)
		if keepErr != nil {
			return keepErr
		}
		prunedOrig, pruneErr := reader.pruneDetachedSharedSignatureList(ctx, listPath, listData, reader.documentIndex, keepSameDocKeys)
		if pruneErr != nil {
			return pruneErr
		}
		if prunedOrig != nil {
			parts[listPath] = prunedOrig
		}
		return nil
	}
	bodySigPath := ""
	if bodySig := reader.ofd.DocBody[reader.documentIndex].Signatures; bodySig != "" {
		bodySigPath = cleanPackagePath(resolveResourcePath("OFD.xml", "", bodySig))
	}
	isActiveList := listPath == bodySigPath
	if !isActiveList && reader.versionInfo != nil {
		forkPatches, pruneErr := appendOtherDocPrunes()
		if pruneErr != nil {
			return nil, pruneErr
		}
		newListPath := packageAvailableName(reader, staged, listPath)
		staged[newListPath] = editorPatchXML(listData, forkPatches)
		for _, newSigPath := range remaps {
			parts[newSigPath] = staged[newSigPath]
		}
		parts[newListPath] = staged[newListPath]
		if err := pruneOriginalSharedList(true, false); err != nil {
			return nil, err
		}
		remaps[listPath] = newListPath
		return remaps, nil
	}
	ofdName := reader.resolvePackagePath("OFD.xml")
	_, protectedFiles, protected, err := e.outputProtection(ctx, reader)
	if err != nil {
		return nil, err
	}
	ofdProtected := false
	listProtected := false
	if protected || protectedFiles[ofdName] {
		otherProtected, _, protErr := reader.signatureRemovalProtected(ctx, listPath, currentSigIDs, true)
		if protErr != nil {
			return nil, protErr
		}
		ofdProtected = otherProtected[ofdName] || otherProtected["OFD.xml"]
		listProtected = otherProtected[listPath]
	}
	if ofdProtected {
		listShared, shareErr := reader.currentSignatureListShared(ctx, listPath)
		if shareErr != nil {
			return nil, shareErr
		}
		if listProtected || listShared {
			return nil, nil
		}
		for _, newSigPath := range remaps {
			parts[newSigPath] = staged[newSigPath]
		}
		parts[listPath] = editorPatchXML(listData, listPatches)
		return remaps, nil
	}
	forkPatches, pruneErr := appendOtherDocPrunes()
	if pruneErr != nil {
		return nil, pruneErr
	}
	newListPath := packageAvailableName(reader, staged, listPath)
	staged[newListPath] = editorPatchXML(listData, forkPatches)
	ofdData, ok := parts[ofdName]
	if !ok {
		ofdData, err = reader.readFileViewContext(ctx, ofdName)
		if err != nil {
			return nil, err
		}
	}
	ofdRoot, err := parseEditorXMLContext(ctx, ofdData)
	if err != nil {
		return nil, err
	}
	body := ofdRoot.childAt("DocBody", reader.documentIndex)
	if body == nil {
		return nil, fmt.Errorf("missing document body")
	}
	updatedOFD, err := editorXMLSetText(ofdData, body, [][2]string{{"Signatures", "/" + newListPath}})
	if err != nil {
		return nil, err
	}
	for _, newSigPath := range remaps {
		parts[newSigPath] = staged[newSigPath]
	}
	parts[newListPath] = staged[newListPath]
	parts[ofdName] = updatedOFD
	if err := pruneOriginalSharedList(reader.versionInfo != nil, true); err != nil {
		return nil, err
	}
	remaps[listPath] = newListPath
	return remaps, nil
}

// RotatePage 永久顺时针旋转单页（支持90度整数倍），联动旋转页面尺寸、对象、模板与注解
// 入参: page 零基页码, degrees 顺时针旋转角度（90度整数倍）
// 返回: error 参数、签章保护或变换错误
func (e *Editor) RotatePage(page, degrees int) error {
	return e.RotatePages([]int{page}, degrees)
}

// RotatePages 永久顺时针旋转多页（支持90度整数倍），整批写入单次撤销事务
// 入参: pages 不重复的零基页码列表, degrees 顺时针旋转角度（90度整数倍）
// 返回: error 参数、签章保护或变换错误
func (e *Editor) RotatePages(pages []int, degrees int) error {
	return e.RotatePagesContext(context.Background(), pages, degrees)
}

// RotatePagesContext 按取消上下文永久顺时针旋转多页（支持90度整数倍），取消时自动回滚事务
// 入参: ctx 取消上下文，nil使用后台上下文, pages 不重复的零基页码列表, degrees 顺时针旋转角度（90度整数倍）
// 返回: error 参数、签章保护、变换或取消错误
func (e *Editor) RotatePagesContext(ctx context.Context, pages []int, degrees int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(pages); err != nil {
		return err
	}
	if degrees%90 != 0 {
		return fmt.Errorf("page rotation must be a multiple of 90 degrees")
	}
	if err := e.ensurePendingPagesContext(ctx, pages); err != nil {
		return err
	}
	turn := ((degrees % 360) + 360) % 360
	if turn == 0 {
		return nil
	}
	return e.Transaction(func(e *Editor) error {
		cache := make(map[pageTemplateTransformKey]string)
		destTargets := make(map[string]Matrix, len(pages))
		for _, page := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := e.rotateSinglePage(page, turn, cache, destTargets); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return e.transformPageDestinationsBatch(destTargets)
	})
}

// CropPage 永久裁剪单页至指定视口区域（相对原页面左上角），同步平移页面对象、模板与注解
// 入参: page 零基页码, box 相对原页面左上角的裁剪区域，单位为毫米
// 返回: error 参数、签章保护或裁剪错误
func (e *Editor) CropPage(page int, box Box) error {
	return e.CropPages([]int{page}, box)
}

// CropPages 永久裁剪多页至相同视口区域，整批写入单次撤销事务
// 入参: pages 不重复的零基页码列表, box 相对原页面左上角的裁剪区域，单位为毫米
// 返回: error 参数、签章保护或裁剪错误
func (e *Editor) CropPages(pages []int, box Box) error {
	return e.CropPagesContext(context.Background(), pages, box)
}

// CropPagesContext 按取消上下文永久裁剪多页至相同视口区域，取消时自动回滚事务
// 入参: ctx 取消上下文，nil使用后台上下文, pages 不重复的零基页码列表, box 相对原页面左上角的裁剪区域，单位为毫米
// 返回: error 参数、签章保护、裁剪或取消错误
func (e *Editor) CropPagesContext(ctx context.Context, pages []int, box Box) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(pages); err != nil {
		return err
	}
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W < 1 || box.H < 1 {
		return fmt.Errorf("crop box must be finite and at least 1mm")
	}
	if err := e.ensurePendingPagesContext(ctx, pages); err != nil {
		return err
	}
	return e.Transaction(func(e *Editor) error {
		cache := make(map[pageTemplateTransformKey]string)
		destTargets := make(map[string]Matrix, len(pages))
		for _, page := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := e.cropSinglePage(page, box, cache, destTargets); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return e.transformPageDestinationsBatch(destTargets)
	})
}

// CropPagesByMargins 按四边内缩边距批量永久裁剪多页，整批写入单次撤销事务
// 入参: pages 不重复的零基页码列表, top 上裁边距, right 右裁边距, bottom 下裁边距, left 左裁边距，单位为毫米
// 返回: error 参数、签章保护或裁剪错误
func (e *Editor) CropPagesByMargins(pages []int, top, right, bottom, left float64) error {
	return e.CropPagesByMarginsContext(context.Background(), pages, top, right, bottom, left)
}

// CropPagesByMarginsContext 按取消上下文与四边内缩边距批量永久裁剪多页，取消时自动回滚事务
// 入参: ctx 取消上下文，nil使用后台上下文, pages 不重复的零基页码列表, top 上裁边距, right 右裁边距, bottom 下裁边距, left 左裁边距，单位为毫米
// 返回: error 参数、签章保护、裁剪或取消错误
func (e *Editor) CropPagesByMarginsContext(ctx context.Context, pages []int, top, right, bottom, left float64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validatePageIndexes(pages); err != nil {
		return err
	}
	if !finite(top) || !finite(right) || !finite(bottom) || !finite(left) || top < 0 || right < 0 || bottom < 0 || left < 0 {
		return fmt.Errorf("crop margins must be finite and non-negative")
	}
	if top == 0 && right == 0 && bottom == 0 && left == 0 {
		return nil
	}
	if err := e.ensurePendingPagesContext(ctx, pages); err != nil {
		return err
	}
	return e.Transaction(func(e *Editor) error {
		cache := make(map[pageTemplateTransformKey]string)
		destTargets := make(map[string]Matrix, len(pages))
		for _, page := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			oldBox, err := e.pageAreaBox(page)
			if err != nil {
				return err
			}
			w := oldBox.W - left - right
			h := oldBox.H - top - bottom
			if w < 1 || h < 1 {
				return fmt.Errorf("crop margins exceed page %d dimensions", page+1)
			}
			if err := e.cropSinglePage(page, Box{X: left, Y: top, W: w, H: h}, cache, destTargets); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return e.transformPageDestinationsBatch(destTargets)
	})
}

// rotateSinglePage 在当前事务中完成单页的几何旋转、区域归一化及关联数据更新
// 入参: page 零基页码, turn 规整后的顺时针角度（90、180或270）, cache 同事务模板复用缓存, destTargets 批量跳转目标矩阵映射
// 返回: error 错误信息
func (e *Editor) rotateSinglePage(page, turn int, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix) error {
	defer e.bindPageIndex(page)()
	content, err := e.page(page)
	if err != nil {
		return err
	}
	effectiveArea, err := e.resolvedPageArea(page)
	if err != nil {
		return err
	}
	oldBox, err := parsePageAreaBox(effectiveArea)
	if err != nil {
		return err
	}
	var matrix Matrix
	var newW, newH float64
	switch turn {
	case 90:
		matrix = TranslationMatrix(oldBox.H, 0).Multiply(Matrix{b: 1, c: -1}).Multiply(TranslationMatrix(-oldBox.X, -oldBox.Y))
		newW, newH = oldBox.H, oldBox.W
	case 180:
		matrix = TranslationMatrix(oldBox.W, oldBox.H).Multiply(Matrix{a: -1, d: -1}).Multiply(TranslationMatrix(-oldBox.X, -oldBox.Y))
		newW, newH = oldBox.W, oldBox.H
	default:
		matrix = TranslationMatrix(0, oldBox.W).Multiply(Matrix{b: -1, c: 1}).Multiply(TranslationMatrix(-oldBox.X, -oldBox.Y))
		newW, newH = oldBox.H, oldBox.W
	}
	newPhys := Box{X: 0, Y: 0, W: newW, H: newH}
	nextArea := transformPageArea(effectiveArea, matrix, newPhys, false)
	return e.applyPageTransform(page, content, matrix, nextArea, newPhys, false, cache, destTargets)
}

// cropSinglePage 在当前事务中完成单页裁剪、原点归一化及关联数据平移
// 入参: page 零基页码, cropBox 相对原页面左上角的裁剪区域, cache 同事务模板复用缓存, destTargets 批量跳转目标矩阵映射
// 返回: error 错误信息
func (e *Editor) cropSinglePage(page int, cropBox Box, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix) error {
	defer e.bindPageIndex(page)()
	content, err := e.page(page)
	if err != nil {
		return err
	}
	effectiveArea, err := e.resolvedPageArea(page)
	if err != nil {
		return err
	}
	oldBox, err := parsePageAreaBox(effectiveArea)
	if err != nil {
		return err
	}
	if math.Abs(cropBox.X) <= 1e-6 && math.Abs(cropBox.Y) <= 1e-6 && math.Abs(cropBox.W-oldBox.W) <= 1e-6 && math.Abs(cropBox.H-oldBox.H) <= 1e-6 {
		return nil
	}
	absCrop := Box{X: oldBox.X + cropBox.X, Y: oldBox.Y + cropBox.Y, W: cropBox.W, H: cropBox.H}
	if !boxesIntersect(absCrop, oldBox) {
		return fmt.Errorf("crop box does not intersect page %d", page+1)
	}
	matrix := TranslationMatrix(-absCrop.X, -absCrop.Y)
	newPhys := Box{X: 0, Y: 0, W: cropBox.W, H: cropBox.H}
	nextArea := transformPageArea(effectiveArea, matrix, newPhys, true)
	return e.applyPageTransform(page, content, matrix, nextArea, newPhys, true, cache, destTargets)
}

// resolvedPageArea 返回合并文档公共区域及模板区域后的有效页面四框定义
// 入参: page 零基页码
// 返回: PageArea 有效页面区域, error 读取错误
func (e *Editor) resolvedPageArea(page int) (PageArea, error) {
	p, err := e.page(page)
	if err != nil {
		return PageArea{}, err
	}
	if e.source != nil {
		return e.source.reader.resolvePageAreaContext(context.Background(), p.Area, p.Template)
	}
	return p.Area, nil
}

// applyPageTransform 对单页的区域、图层对象、模板绑定及页面注解统一施加页面级仿射变换
// 入参: page 零基页码, content 已加载页面内容, matrix 页面仿射矩阵, nextArea 新页面区域, newPhys 新物理边界, clamp 是否裁除新页面外部内容, cache 同事务模板复用缓存, destTargets 批量跳转目标矩阵映射
// 返回: error 变换错误
func (e *Editor) applyPageTransform(page int, content *PageContent, matrix Matrix, nextArea PageArea, newPhys Box, clamp bool, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix) error {
	var objectIDs []string
	seenObjects := make(map[string]bool)
	for _, layer := range content.Content.Layer {
		for _, object := range layer.Objects {
			if id := editorObjectID(object); id != "" && !seenObjects[id] {
				seenObjects[id] = true
				objectIDs = append(objectIDs, id)
			}
		}
	}
	annots, err := e.Annotations(page)
	if err != nil {
		return err
	}
	var annotIDs []string
	for _, annot := range annots {
		if annot.ID != "" && (annot.Width > 0 || annot.Height > 0) {
			annotIDs = append(annotIDs, annot.ID)
		}
	}
	if err := e.transformPageTemplates(page, matrix, newPhys, clamp, cache, nil); err != nil {
		return err
	}
	e.setPageArea(page, nextArea)
	if len(objectIDs) > 0 {
		if err := e.TransformObjectsMatrix(page, objectIDs, matrix); err != nil {
			return err
		}
		if err := e.transformPageRelativePatterns(page, objectIDs, matrix); err != nil {
			return err
		}
	}
	if len(annotIDs) > 0 {
		if err := e.TransformAnnotations(page, annotIDs, matrix); err != nil {
			return err
		}
	}
	if clamp {
		if err := e.pruneCroppedPageContent(page, newPhys); err != nil {
			return err
		}
	}
	var clampBox *Box
	if clamp {
		clampBox = &newPhys
	}
	if err := e.transformPageSignatureStamps(context.Background(), page, matrix, clampBox); err != nil {
		return err
	}
	if targetID := editorResourceID(content.ID); targetID != "" && matrix != IdentityMatrix() {
		destTargets[targetID] = matrix
	}
	return nil
}

// transformPageSignatureStamps 同步按页面仿射矩阵变换关联签章外观的Boundary与Clip属性，裁剪模式下自动裁交或移除越界印章
// 入参: ctx 取消上下文, page 零基页码, matrix 页面仿射矩阵, clampBox 可选页面物理裁剪边界
// 返回: error 读取或提交错误
func (e *Editor) transformPageSignatureStamps(ctx context.Context, page int, matrix Matrix, clampBox *Box) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if matrix == IdentityMatrix() && clampBox == nil {
		return nil
	}
	if e.source == nil || e.source.document == nil || e.source.document.Signatures == "" {
		return nil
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
	if doc.Signatures == "" {
		return nil
	}
	listName, listData, _, entries, err := e.loadSignatureStampContext(ctx, reader, doc)
	if err != nil || len(entries) == 0 {
		return err
	}
	pageID := doc.Pages.Page[page].ID
	changes := make(map[string][]byte)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		sigPath := reader.resolvePackagePath(signatureRefPath(listName, entry.BaseLoc))
		sigData, rErr := reader.readFileViewContext(ctx, sigPath)
		if rErr != nil {
			return rErr
		}
		root, pErr := parseEditorXMLContext(ctx, sigData)
		if pErr != nil {
			return pErr
		}
		info := root.child("SignedInfo")
		if info == nil {
			continue
		}
		var patches []editorXMLPatch
		for _, node := range info.children {
			if !node.matchesOFD("StampAnnot") || !sameResourceID(node.attr("PageRef"), pageID) {
				continue
			}
			origBox, bErr := parseSignatureStampBox(node.attr("Boundary"))
			if bErr != nil {
				return bErr
			}
			newBox := matrix.TransformBox(origBox)
			var newAbsClip Box
			hasClip := false
			if clipAttr := node.attr("Clip"); clipAttr != "" {
				origClip, cErr := parseSignatureStampBox(clipAttr)
				if cErr != nil {
					return cErr
				}
				origAbsClip := Box{X: origBox.X + origClip.X, Y: origBox.Y + origClip.Y, W: origClip.W, H: origClip.H}
				newAbsClip = matrix.TransformBox(origAbsClip)
				hasClip = true
			}
			visible := newBox
			if hasClip {
				visible = newAbsClip
			}
			if clampBox != nil {
				if !boxesIntersect(visible, *clampBox) {
					patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
					continue
				}
				if !boxContainedInAny(visible, []Box{*clampBox}) {
					ix0 := math.Max(visible.X, clampBox.X)
					iy0 := math.Max(visible.Y, clampBox.Y)
					ix1 := math.Min(visible.X+visible.W, clampBox.X+clampBox.W)
					iy1 := math.Min(visible.Y+visible.H, clampBox.Y+clampBox.H)
					if ix1 <= ix0 || iy1 <= iy0 {
						patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
						continue
					}
					newAbsClip = Box{X: ix0, Y: iy0, W: ix1 - ix0, H: iy1 - iy0}
					hasClip = true
				}
			}
			if !signatureWriteBoxValid(newBox) {
				return fmt.Errorf("invalid signature appearance boundary")
			}
			patch, aErr := editorXMLAttributePatch(sigData, node, "Boundary", signatureWriteBox(newBox))
			if aErr != nil {
				return aErr
			}
			if hasClip {
				cx0 := math.Max(0, newAbsClip.X-newBox.X)
				cy0 := math.Max(0, newAbsClip.Y-newBox.Y)
				cx1 := math.Min(newBox.W, newAbsClip.X+newAbsClip.W-newBox.X)
				cy1 := math.Min(newBox.H, newAbsClip.Y+newAbsClip.H-newBox.Y)
				relClip := Box{X: cx0, Y: cy0, W: cx1 - cx0, H: cy1 - cy0}
				var clipVal *string
				if !(relClip.X <= 1e-9 && relClip.Y <= 1e-9 && math.Abs(relClip.W-newBox.W) <= 1e-9 && math.Abs(relClip.H-newBox.H) <= 1e-9) {
					encoded := signatureWriteBox(relClip)
					clipVal = &encoded
				}
				header := *node
				header.start, header.open, header.end = 0, len(patch.data), -1
				if node.open == node.end {
					header.end = header.open
				}
				clipPatch, cErr := editorXMLAttributeChange(patch.data, &header, "Clip", clipVal)
				if cErr != nil {
					return cErr
				}
				patch.data = clipPatch.data
			}
			patches = append(patches, patch)
		}
		if len(patches) > 0 {
			changes[entry.ID] = editorPatchXML(sigData, patches)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return e.commitSignatureStampChanges(ctx, reader, listName, listData, changes, "")
}

// pruneCroppedPageContent 物理移除完全落在新页面物理区域外的对象与注解，并对部分越界对象施加页面边界裁剪
// 入参: page 零基页码, newPhys 新页面物理边界
// 返回: error 清理或裁剪错误
func (e *Editor) pruneCroppedPageContent(page int, newPhys Box) error {
	content, err := e.page(page)
	if err != nil {
		return err
	}
	var objects []GraphicObject
	var ids []string
	var drawParams []string
	seen := make(map[string]bool)
	for _, layer := range content.Content.Layer {
		for _, object := range layer.Objects {
			if id := editorObjectID(object); id != "" && !seen[id] {
				seen[id] = true
				objects = append(objects, object)
				ids = append(ids, id)
				drawParams = append(drawParams, layer.DrawParam)
			}
		}
	}
	if len(objects) > 0 {
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
		pageContent, err := r.PageContentByIndex(page)
		if err != nil {
			return err
		}
		renderer := e.newRenderer(r)
		defer renderer.bindPageResources(pageContent)()
		var toDelete []string
		var toClip []GraphicObject
		for i, object := range objects {
			box, bErr := renderer.ObjectBounds(object, drawParams[i])
			if bErr != nil || box.W <= 0 || box.H <= 0 {
				boundary, _ := editorGeometry(object)
				rawBox, rawErr := objectBox(boundary)
				if rawErr != nil {
					continue
				}
				if rawBox.W == 0 || rawBox.H == 0 {
					if rawBox.X+rawBox.W < newPhys.X || rawBox.X > newPhys.X+newPhys.W || rawBox.Y+rawBox.H < newPhys.Y || rawBox.Y > newPhys.Y+newPhys.H {
						toDelete = append(toDelete, ids[i])
					}
					continue
				}
				box = rawBox
			}
			if !boxesIntersect(box, newPhys) {
				toDelete = append(toDelete, ids[i])
				continue
			}
			if !boxContainedInAny(box, []Box{newPhys}) {
				clipped, cloneErr := cloneEditorObject(object)
				if cloneErr != nil {
					return cloneErr
				}
				if err := clipObjectToBox(&clipped, newPhys); err != nil {
					return err
				}
				toClip = append(toClip, clipped)
			}
		}
		if len(toClip) > 0 {
			if err := e.updateObjects(page, toClip, true); err != nil {
				return err
			}
		}
		if len(toDelete) > 0 {
			if err := e.DeleteObjects(page, toDelete); err != nil {
				return err
			}
		}
	}
	annots, err := e.Annotations(page)
	if err != nil {
		return err
	}
	var delAnnots []string
	var clipAnnots []string
	for _, annot := range annots {
		if annot.ID == "" || (annot.Width <= 0 && annot.Height <= 0) {
			continue
		}
		ab := Box{X: annot.X, Y: annot.Y, W: annot.Width, H: annot.Height}
		if !boxesIntersect(ab, newPhys) {
			delAnnots = append(delAnnots, annot.ID)
			continue
		}
		if !boxContainedInAny(ab, []Box{newPhys}) {
			clipAnnots = append(clipAnnots, annot.ID)
		}
	}
	if len(delAnnots) > 0 {
		if err := e.DeleteAnnotations(page, delAnnots); err != nil {
			return err
		}
	}
	for _, id := range clipAnnots {
		if err := e.clipAnnotationToBox(page, id, newPhys); err != nil {
			return err
		}
	}
	return nil
}

// setPageArea 记录并更新页面级PageArea，支持撤销和重做
// 入参: page 零基页码, next 新页面区域
func (e *Editor) setPageArea(page int, next PageArea) {
	before := e.pages[page].Area
	if before == next {
		return
	}
	apply := func(ed *Editor) {
		ed.cowPreparePage(page)
		ed.pages[page].Area = next
	}
	if change := e.recordChange(page); change != nil {
		change.undo = func(ed *Editor) {
			ed.cowPreparePage(page)
			ed.pages[page].Area = before
		}
		change.redo = apply
	}
	apply(e)
}

// transformPageTemplates 为当前页绑定的模板页克隆独立副本并应用相同页面变换，避免污染其他页面共享模板
// 入参: page 零基页码, matrix 页面仿射矩阵, newPhys 新物理边界, clamp 是否裁除新边界外部内容, cache 同事务模板复用缓存, only 仅变换的归一化模板标识集合（nil表示全部）
// 返回: error 模板读写或变换错误
func (e *Editor) transformPageTemplates(page int, matrix Matrix, newPhys Box, clamp bool, cache map[pageTemplateTransformKey]string, only map[string]bool) error {
	templates, err := e.PageTemplates(page)
	if err != nil || len(templates) == 0 {
		return err
	}
	if only != nil {
		filtered := templates[:0]
		for _, ref := range templates {
			if only[editorResourceID(ref.TemplateID)] {
				filtered = append(filtered, ref)
			}
		}
		templates = filtered
		if len(templates) == 0 {
			return nil
		}
	}
	if cache != nil {
		allCached := true
		replacements := make(map[string]string, len(templates))
		for _, ref := range templates {
			normID := editorResourceID(ref.TemplateID)
			if normID == "" {
				normID = ref.TemplateID
			}
			key := pageTemplateTransformKey{id: normID, matrix: matrix, newPhys: newPhys, clamp: clamp}
			cachedID, ok := cache[key]
			if !ok {
				allCached = false
				break
			}
			replacements[ref.TemplateID] = cachedID
		}
		if allCached {
			return e.replacePageTemplates(page, replacements)
		}
	}
	if err := e.prepareSourceIDs(); err != nil {
		return err
	}
	r, err := e.reader(nil)
	if err != nil {
		return err
	}
	defer r.Close()
	pendingParts := make(map[string][]byte)
	type pendingTemplateDef struct {
		id       string
		location string
		zOrder   string
		name     string
	}
	var pendingDefs []pendingTemplateDef
	var cloneOne func(tplID string, visiting map[string]bool) (string, error)
	cloneOne = func(tplID string, visiting map[string]bool) (string, error) {
		normID := editorResourceID(tplID)
		if normID == "" {
			normID = tplID
		}
		key := pageTemplateTransformKey{id: normID, matrix: matrix, newPhys: newPhys, clamp: clamp}
		if cache != nil {
			if cachedID, ok := cache[key]; ok {
				return cachedID, nil
			}
		}
		if visiting[normID] {
			return "", fmt.Errorf("circular template reference %q", tplID)
		}
		visiting[normID] = true
		defer delete(visiting, normID)
		tplDef, err := editorTemplateDefinition(r, tplID)
		if err != nil {
			return "", err
		}
		tplContent, err := r.readPageContent(context.Background(), Page{ID: tplDef.ID, BaseLoc: tplDef.BaseLoc}, false, false)
		if err != nil {
			return "", err
		}
		cloned := cloneEditorData(*tplContent)
		if len(cloned.Template) > 0 {
			nextTemplates := make([]Template, 0, len(cloned.Template))
			for _, nested := range cloned.Template {
				nestedID, err := cloneOne(nested.TemplateID, visiting)
				if err != nil {
					return "", err
				}
				nextTemplates = append(nextTemplates, Template{TemplateID: nestedID, ZOrder: nested.ZOrder})
			}
			cloned.Template = nextTemplates
		}
		tplPath := r.ResPath(tplDef.BaseLoc)
		tplDir := path.Dir(tplPath)
		cloned.PageRes = resolveTemplatePageRes(r, tplDir, cloned.PageRes)
		cloned.Area = transformPageArea(cloned.Area, matrix, newPhys, clamp)
		restoreScope := e.bindParsedScope(tplContent.pageResources)
		for li := range cloned.Content.Layer {
			layer := &cloned.Content.Layer[li]
			kept := make([]GraphicObject, 0, len(layer.Objects))
			for oi := range layer.Objects {
				transformed, tfErr := e.transformMatrixWithOrigin(layer.Objects[oi], matrix, false, layer.DrawParam)
				if tfErr != nil {
					restoreScope()
					return "", tfErr
				}
				transformPagePatternShading(&transformed, matrix)
				if clamp {
					if objBox, ok := objectBoundaryBox(transformed); ok {
						if !boxesIntersect(objBox, newPhys) {
							continue
						}
						if !boxContainedInAny(objBox, []Box{newPhys}) {
							if clipErr := clipObjectToBox(&transformed, newPhys); clipErr != nil {
								restoreScope()
								return "", clipErr
							}
						}
					}
				}
				kept = append(kept, transformed)
			}
			layer.Objects = kept
		}
		restoreScope()
		xmlBytes, err := marshalTransformedTemplateXML(&cloned)
		if err != nil {
			return "", err
		}
		root, err := parseEditorXML(xmlBytes)
		if err != nil {
			return "", err
		}
		ids := make(map[string]string)
		if err := e.collectCompositeIDs(root, ids); err != nil {
			return "", err
		}
		xmlBytes, err = editorXMLRemapOnlyIDs(xmlBytes, root, ids)
		if err != nil {
			return "", err
		}
		newID, err := e.nextID()
		if err != nil {
			return "", err
		}
		location := packageAvailableName(r, pendingParts, path.Join(tplDir, "Template_"+newID+".xml"))
		pendingParts[location] = xmlBytes
		pendingDefs = append(pendingDefs, pendingTemplateDef{
			id:       newID,
			location: location,
			zOrder:   tplDef.ZOrder,
			name:     tplDef.Name,
		})
		if cache != nil {
			cache[key] = newID
		}
		return newID, nil
	}
	type rebind struct {
		oldID  string
		newID  string
		zOrder string
	}
	var rebinds []rebind
	visiting := make(map[string]bool)
	for _, ref := range templates {
		tplDef, err := editorTemplateDefinition(r, ref.TemplateID)
		if err != nil {
			return err
		}
		newID, err := cloneOne(ref.TemplateID, visiting)
		if err != nil {
			return err
		}
		zOrder := ref.ZOrder
		if zOrder == "" {
			zOrder = tplDef.ZOrder
		}
		rebinds = append(rebinds, rebind{oldID: ref.TemplateID, newID: newID, zOrder: zOrder})
	}
	if len(pendingDefs) > 0 {
		document, err := r.readFile(r.documentRoot)
		if err != nil {
			return err
		}
		entry, err := parseEditorXML(document)
		if err != nil {
			return err
		}
		common := entry.child("CommonData")
		if common == nil {
			return fmt.Errorf("document has no CommonData")
		}
		var fragments []byte
		for _, def := range pendingDefs {
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: def.id}, {Name: xml.Name{Local: "BaseLoc"}, Value: "/" + def.location}, {Name: xml.Name{Local: "ZOrder"}, Value: editorTemplateOrder(def.zOrder)}}
			if def.name != "" {
				attrs.add("Name", def.name)
			}
			fragment, err := common.containerXML("TemplatePage", attrs, nil)
			if err != nil {
				return err
			}
			fragments = append(fragments, fragment...)
		}
		at := common.close
		if node := common.child("DefaultCS"); node != nil {
			at = node.start
		}
		pendingParts[r.documentRoot] = editorPatchXML(document, []editorXMLPatch{{at, at, fragments}})
		if err := e.commitLayerTemplateParts(r, pendingParts); err != nil {
			return err
		}
	}
	replacements := make(map[string]string, len(rebinds))
	for _, item := range rebinds {
		replacements[item.oldID] = item.newID
	}
	return e.replacePageTemplates(page, replacements)
}

// transformPageRelativePatterns 对页面中携带页面坐标系底纹的对象同步施加页面仿射变换
// 入参: page 零基页码, ids 对象标识列表, matrix 页面仿射矩阵
// 返回: error 更新错误
func (e *Editor) transformPageRelativePatterns(page int, ids []string, matrix Matrix) error {
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	var updated []GraphicObject
	for _, obj := range objects {
		copied, cloneErr := cloneEditorObject(obj)
		if cloneErr != nil {
			return cloneErr
		}
		if transformPagePatternShading(&copied, matrix) {
			updated = append(updated, copied)
		}
	}
	if len(updated) == 0 {
		return nil
	}
	return e.updateObjects(page, updated, true)
}

// transformPageDestinationsBatch 单次扫描并同步更新指向批量变换页面的大纲、书签、文档动作、批注、模板页、复合图元及页面跳转坐标，避免击穿未加载源页
// 入参: targets 归一化目标页面标识到仿射矩阵的映射
// 返回: error 更新错误
func (e *Editor) transformPageDestinationsBatch(targets map[string]Matrix) error {
	if len(targets) == 0 {
		return nil
	}
	if data, err := e.outlineXML(); err == nil && len(data) > 0 && xmlMayContainDestTargets(data, targets) {
		if next, changed, patchErr := patchDestinationXMLMulti(data, targets); patchErr != nil {
			return patchErr
		} else if changed {
			if err := e.setOutlineXML(next); err != nil {
				return err
			}
		}
	}
	if e.source != nil && e.source.reader != nil {
		if docData, err := e.source.reader.readFile(e.source.reader.documentRoot); err == nil && len(docData) > 0 && xmlMayContainDestTargets(docData, targets) {
			if root, parseErr := parseEditorXML(docData); parseErr == nil {
				curData := docData
				docModified := false
				for _, tagName := range []string{"Bookmarks", "Actions"} {
					if child := root.child(tagName); child != nil {
						next, changed, patchErr := patchDestinationXMLInNodeMulti(curData, child, targets)
						if patchErr != nil {
							return patchErr
						}
						if changed {
							curData = next
							docModified = true
							root, parseErr = parseEditorXML(curData)
							if parseErr != nil {
								return parseErr
							}
						}
					}
				}
				if docModified {
					if err := e.commitAnnotationParts(e.source, map[string][]byte{e.source.reader.documentRoot: curData}); err != nil {
						return err
					}
				}
			}
		}
	}
	if e.source != nil && e.source.reader != nil && e.source.document.Annotations != "" {
		reader := e.source.reader
		annName := reader.resolvePackagePath(reader.ResPath(e.source.document.Annotations))
		if annData, err := reader.readFileView(annName); err == nil && len(annData) > 0 {
			if annRoot, parseErr := parseEditorXML(annData); parseErr == nil {
				annotParts := make(map[string][]byte)
				seenFiles := make(map[string]bool)
				for _, ref := range annRoot.children {
					if !ref.matchesOFD("Page") {
						continue
					}
					loc := ref.child("FileLoc")
					if loc == nil {
						continue
					}
					file, locErr := editorPageLocation(reader, nil, annName, strings.TrimSpace(editorImportText(annData, loc)))
					if locErr != nil || seenFiles[file] {
						continue
					}
					seenFiles[file] = true
					raw, readErr := reader.readFileView(file)
					if readErr != nil || len(raw) == 0 || !xmlMayContainDestTargets(raw, targets) {
						continue
					}
					next, changed, patchErr := patchDestinationXMLMulti(raw, targets)
					if patchErr != nil {
						return patchErr
					}
					if changed {
						annotParts[file] = next
					}
				}
				if len(annotParts) > 0 {
					if err := e.commitAnnotationParts(e.source, annotParts); err != nil {
						return err
					}
				}
			}
		}
	}
	for i := range e.resources {
		_, isOwnedTpl := parseOwnedTemplateResource(e.resources[i])
		if (e.resources[i].composite == "" && !isOwnedTpl) || len(e.resources[i].data) == 0 || !xmlMayContainDestTargets(e.resources[i].data, targets) {
			continue
		}
		next, changed, patchErr := patchDestinationXMLMulti(e.resources[i].data, targets)
		if patchErr != nil {
			return patchErr
		}
		if changed {
			e.resources[i].data = next
			e.resources[i].vectorKey = [32]byte{}
		}
	}
	var candidateResFiles []string
	seenResFiles := make(map[string]bool)
	addResFile := func(name string) {
		if name == "" || seenResFiles[name] {
			return
		}
		seenResFiles[name] = true
		candidateResFiles = append(candidateResFiles, name)
	}
	if e.source != nil && e.source.reader != nil && e.source.document != nil {
		reader := e.source.reader
		for _, res := range e.source.document.CommonData.PublicRes {
			addResFile(reader.resolvePackagePath(reader.ResPath(res)))
		}
		for _, res := range e.source.document.CommonData.DocumentRes {
			addResFile(reader.resolvePackagePath(reader.ResPath(res)))
		}
		tplParts := make(map[string][]byte)
		seenTplFiles := make(map[string]bool)
		for _, tpl := range e.source.document.CommonData.TemplatePage {
			tplPath := reader.resolvePackagePath(reader.ResPath(tpl.BaseLoc))
			if tplPath == "" || seenTplFiles[tplPath] {
				continue
			}
			seenTplFiles[tplPath] = true
			raw, readErr := reader.readFileView(tplPath)
			if readErr != nil || len(raw) == 0 {
				continue
			}
			if bytes.Contains(raw, []byte("PageRes")) {
				if hdr, hdrErr := reader.readPageHeader(Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}); hdrErr == nil {
					for _, res := range hdr.PageRes {
						addResFile(reader.resolvePackagePath(resolveResourcePath(tplPath, "", res)))
					}
				}
			}
			if !xmlMayContainDestTargets(raw, targets) {
				continue
			}
			next, changed, patchErr := patchDestinationXMLMulti(raw, targets)
			if patchErr != nil {
				return patchErr
			}
			if changed {
				tplParts[tplPath] = next
			}
		}
		if len(tplParts) > 0 {
			if err := e.commitAnnotationParts(e.source, tplParts); err != nil {
				return err
			}
		}
	}
	for pi := range e.pages {
		if e.source != nil && isUnloadedSourcePagePtr(&e.pages[pi]) {
			srcPage := e.source.page(e.pages[pi].ID)
			if srcPage == nil {
				continue
			}
			pagePath := e.source.reader.ResPath(srcPage.ref.BaseLoc)
			raw, readErr := e.source.reader.readFileView(pagePath)
			if readErr != nil || !xmlMayContainDestTargets(raw, targets) {
				if readErr == nil && bytes.Contains(raw, []byte("PageRes")) {
					if hdr, hdrErr := e.source.reader.readPageHeader(srcPage.ref); hdrErr == nil {
						for _, res := range hdr.PageRes {
							addResFile(e.source.reader.resolvePackagePath(resolveResourcePath(pagePath, "", res)))
						}
					}
				}
				continue
			}
		}
		p, err := e.page(pi)
		if err != nil {
			continue
		}
		if e.source != nil && e.source.reader != nil && len(p.PageRes) > 0 {
			pagePath := e.source.reader.documentRoot
			if srcPage := e.source.page(p.ID); srcPage != nil {
				pagePath = e.source.reader.ResPath(srcPage.ref.BaseLoc)
			}
			for _, res := range p.PageRes {
				addResFile(e.source.reader.resolvePackagePath(resolveResourcePath(pagePath, "", res)))
			}
		}
		if len(p.Actions) > 0 {
			pageActions := cloneEditorData(p.Actions)
			pageActionsChanged := false
			for ai := range pageActions {
				if pageActions[ai].Goto != nil && pageActions[ai].Goto.Dest != nil {
					destKey := editorResourceID(pageActions[ai].Goto.Dest.PageID)
					if mat, ok := targets[destKey]; ok && transformDestCoords(pageActions[ai].Goto.Dest, destKey, mat) {
						pageActionsChanged = true
					}
				}
			}
			if pageActionsChanged {
				beforeActions := cloneEditorData(p.Actions)
				afterActions := cloneEditorData(pageActions)
				p.Actions = cloneEditorData(afterActions)
				if change := e.recordChange(pi); change != nil {
					change.undo = func(ed *Editor) {
						ed.cowPreparePage(pi)
						ed.pages[pi].Actions = cloneEditorData(beforeActions)
					}
					change.redo = func(ed *Editor) {
						ed.cowPreparePage(pi)
						ed.pages[pi].Actions = cloneEditorData(afterActions)
					}
				}
			}
		}
		var updated []GraphicObject
		var inlineCompositeIDs []string
		for _, layer := range p.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type == "CompositeObject" && obj.CompositeObject != nil {
					if origin := e.objectOrigin(obj.CompositeObject.ID); origin != nil && origin.node != nil {
						for _, child := range origin.node.children {
							if child.matchesOFD("Actions") || child.matchesOFD("Clips") {
								continue
							}
							if xmlMayContainDestTargets(origin.data[child.start:child.end], targets) {
								inlineCompositeIDs = append(inlineCompositeIDs, obj.CompositeObject.ID)
								break
							}
						}
					}
				}
				actions := obj.Actions()
				if len(actions) == 0 {
					continue
				}
				changed := false
				for ai := range actions {
					if actions[ai].Goto != nil && actions[ai].Goto.Dest != nil {
						destKey := editorResourceID(actions[ai].Goto.Dest.PageID)
						if mat, ok := targets[destKey]; ok && transformDestCoords(actions[ai].Goto.Dest, destKey, mat) {
							changed = true
						}
					}
				}
				if !changed {
					continue
				}
				copied, cloneErr := cloneEditorObject(obj)
				if cloneErr != nil {
					return cloneErr
				}
				switch copied.Type {
				case "TextObject":
					copied.TextObject.Actions = actions
				case "PathObject":
					copied.PathObject.Actions = actions
				case "ImageObject":
					copied.ImageObject.Actions = actions
				case "CompositeObject":
					copied.CompositeObject.Actions = actions
				}
				updated = append(updated, copied)
			}
		}
		if len(updated) > 0 {
			if err := e.updateObjects(pi, updated, true); err != nil {
				return err
			}
		}
		for _, compID := range inlineCompositeIDs {
			if err := e.editCompositeScope(pi, ObjectPath{ID: compID}, func(_ *Renderer, root *editorCompositeNode, _ []*editorCompositeNode) error {
				for _, child := range root.children {
					if child == nil || child.node == nil || !xmlMayContainDestTargets(child.data, targets) {
						continue
					}
					next, changed, patchErr := patchDestinationXMLInNodeMulti(child.data, child.node, targets)
					if patchErr != nil {
						return patchErr
					}
					if changed {
						parsed, parseErr := newEditorCompositeNode(next)
						if parseErr != nil {
							return parseErr
						}
						child.data, child.node, child.object, child.unit, child.changed = next, parsed.node, parsed.object, parsed.unit, true
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if e.source != nil && e.source.reader != nil && len(candidateResFiles) > 0 {
		resParts := make(map[string][]byte)
		for _, resPath := range candidateResFiles {
			raw, readErr := e.source.reader.readFileView(resPath)
			if readErr != nil || len(raw) == 0 || !bytes.Contains(raw, []byte("CompositeGraphicUnit")) || !xmlMayContainDestTargets(raw, targets) {
				continue
			}
			next, changed, patchErr := patchDestinationXMLMulti(raw, targets)
			if patchErr != nil {
				return patchErr
			}
			if changed {
				resParts[resPath] = next
			}
		}
		if len(resParts) > 0 {
			if err := e.commitAnnotationParts(e.source, resParts); err != nil {
				return err
			}
		}
	}
	return nil
}
