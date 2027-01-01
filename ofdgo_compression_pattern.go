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
	"crypto/sha256"
	"maps"
	"reflect"
	"slices"
)

// 底纹去重的最小编码长度、候选数量及引用数量上限
const (
	compressionPatternMinimum = 4096
	compressionPatternLimit   = 4096
	compressionPatternUses    = 65536
)

// compressionPatternPaint 保存可共享的底纹颜色，不修改输入对象
type compressionPatternPaint struct {
	fill   *FillColor
	stroke *StrokeColor
	count  int
	id     string
}

// compressionPatternUse 记录输出快照内需要替换的直接对象
type compressionPatternUse struct {
	page, layer, object int
	paint               *compressionPatternPaint
}

// compressionObjectPattern 筛选没有原文及绘制参数继承的底纹对象
// 入参: object 图形对象
// 返回: *FillColor 填充颜色, *StrokeColor 描边颜色，不适用时均为空
func compressionObjectPattern(object GraphicObject) (*FillColor, *StrokeColor) {
	if object.origin != nil {
		return nil, nil
	}
	var fill *FillColor
	var stroke *StrokeColor
	switch object.Type {
	case "PathObject":
		if object.PathObject.DrawParam != "" {
			return nil, nil
		}
		fill, stroke = object.PathObject.FillColor, object.PathObject.StrokeColor
	case "TextObject":
		if object.TextObject.DrawParam != "" {
			return nil, nil
		}
		fill, stroke = object.TextObject.FillColor, object.TextObject.StrokeColor
	default:
		return nil, nil
	}
	if fill != nil && fill.Pattern != nil || stroke != nil && stroke.Pattern != nil {
		return fill, stroke
	}
	return nil, nil
}

// hasXMLPatternTag 精确判断XML字节中是否包含Pattern元素起始标签，避免误判正文英文或DashPattern属性
// 入参: raw 原始XML字节
// 返回: bool 是否包含Pattern起始标签
func hasXMLPatternTag(raw []byte) bool {
	needle := []byte("Pattern")
	for off := 0; off < len(raw); {
		idx := bytes.Index(raw[off:], needle)
		if idx < 0 {
			return false
		}
		pos := off + idx
		after := pos + len(needle)
		off = after
		if after < len(raw) {
			c := raw[after]
			if c != ' ' && c != '\t' && c != '\r' && c != '\n' && c != '>' && c != '/' {
				continue
			}
		}
		if pos > 0 && raw[pos-1] == '<' {
			return true
		}
		if pos > 1 && raw[pos-1] == ':' {
			i := pos - 2
			for i >= 0 && raw[i] != '<' && raw[i] != '>' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\r' && raw[i] != '\n' && raw[i] != '"' && raw[i] != '\'' && raw[i] != '=' {
				i--
			}
			if i >= 0 && raw[i] == '<' && i+1 < pos-1 {
				return true
			}
		}
	}
	return false
}

// patternCompressionProtected 判断提取底纹绘制参数是否会改写受签章保护的文档入口、版本清单或资源索引
// 返回: bool 是否跳过底纹提取, error 读取或取消错误
func (e *Editor) patternCompressionProtected() (bool, error) {
	if e.source == nil || e.source.reader == nil {
		return false, nil
	}
	reader := e.source.reader
	if e.output.protectedDocs[reader.documentIndex] {
		return true, nil
	}
	if len(e.output.protectedFiles) == 0 {
		return false, nil
	}
	ctx := e.output.ctx
	docRoot, err := reader.DocumentRootContext(ctx)
	if err != nil {
		return false, err
	}
	docRoot = reader.resolvePackagePath(docRoot)
	if protectedOutputPath(reader, docRoot, e.output.protectedFiles) {
		return true, nil
	}
	if e.source.document != nil && len(e.source.document.CommonData.DocumentRes) != 0 {
		docRes := reader.resolvePackagePath(reader.ResPath(e.source.document.CommonData.DocumentRes[0]))
		if protectedOutputPath(reader, docRes, e.output.protectedFiles) {
			return true, nil
		}
	}
	var verLoc string
	if reader.currentVersioned() && reader.versionInfo != nil {
		verLoc = reader.resolvePackagePath(reader.versionInfo.Location)
		if protectedOutputPath(reader, verLoc, e.output.protectedFiles) {
			return true, nil
		}
	}
	if protectedOutputPath(reader, "OFD.xml", e.output.protectedFiles) && (reader.DocumentCount() > 1 || reader.currentVersioned()) {
		shared, err := reader.versionSharedFiles(ctx)
		if err != nil {
			return false, err
		}
		if verLoc == "" && shared[docRoot] {
			return true, nil
		}
		if verLoc != "" && shared[verLoc] {
			return true, nil
		}
	}
	return false, nil
}

// compressPatternPaints 将重复的大底纹颜色提取为绘制参数，仅修改输出快照且跳过受签名保护内容
// 返回: error 编码或取消错误
func (e *Editor) compressPatternPaints() error {
	if e.output == nil || e.output.options.Mode == CompressionUnchanged || e.output.protected {
		return nil
	}
	if skip, err := e.patternCompressionProtected(); err != nil || skip {
		return err
	}
	if e.source != nil {
		source := *e.source
		source.pageOverrides, source.loadedPages, source.origins, source.objectPage = maps.Clone(source.pageOverrides), maps.Clone(source.loadedPages), maps.Clone(source.origins), maps.Clone(source.objectPage)
		e.source = &source
		e.pages = slices.Clone(e.pages)
		for index := range e.pages {
			if err := e.output.ctx.Err(); err != nil {
				return err
			}
			pageID := e.pages[index].ID
			if srcPage := e.source.page(pageID); srcPage != nil {
				loc := cleanPackagePath(e.source.reader.ResPath(srcPage.ref.BaseLoc))
				if protectedOutputPath(e.source.reader, loc, e.output.protectedFiles) {
					continue
				}
				if srcPage.original == nil {
					raw, err := e.source.reader.readFileViewContext(e.output.ctx, loc)
					if err != nil {
						return err
					}
					if !hasXMLPatternTag(raw) {
						continue
					}
				}
			}
			if err := e.loadSourcePageContext(e.output.ctx, index); err != nil {
				return err
			}
		}
	}
	paints := make(map[[32]byte]*compressionPatternPaint)
	var uses []compressionPatternUse
	hash := sha256.New()
	var sumBuf [32]byte
	for pi, page := range e.pages {
		if len(page.pageResources) > 0 {
			continue
		}
		if e.source != nil {
			if srcPage := e.source.page(page.ID); srcPage != nil {
				if protectedOutputPath(e.source.reader, e.source.reader.ResPath(srcPage.ref.BaseLoc), e.output.protectedFiles) {
					continue
				}
				if srcPage.original != nil && len(srcPage.original.pageResources) > 0 {
					continue
				}
			}
		}
		for li, layer := range page.Content.Layer {
			if layer.DrawParam != "" {
				continue
			}
			for oi, object := range layer.Objects {
				if err := e.output.ctx.Err(); err != nil {
					return err
				}
				if len(uses) == compressionPatternUses {
					break
				}
				if origin := e.objectOrigin(editorObjectID(object)); origin != nil {
					if origin.node == nil || !editorXMLTransformable(origin.node) || origin.reason != nil || origin.node.attr("DrawParam") != "" {
						continue
					}
				}
				fill, stroke := compressionObjectPattern(object)
				if fill == nil && stroke == nil {
					continue
				}
				hash.Reset()
				var size int64
				x := newOFDXML(convertWriter{writer: hash, count: &size, ctx: e.output.ctx})
				x.ctx = e.output.ctx
				x.color("FillColor", fill)
				x.color("StrokeColor", (*FillColor)(stroke))
				if err := x.finish(); err != nil {
					return err
				}
				if size < compressionPatternMinimum {
					continue
				}
				hash.Sum(sumBuf[:0])
				key := sumBuf
				paint := paints[key]
				if paint == nil {
					if len(paints) == compressionPatternLimit {
						continue
					}
					paint = &compressionPatternPaint{fill: fill, stroke: stroke}
					paints[key] = paint
				} else if !reflect.DeepEqual(paint.fill, fill) || !reflect.DeepEqual(paint.stroke, stroke) {
					continue
				}
				paint.count++
				uses = append(uses, compressionPatternUse{pi, li, oi, paint})
			}
		}
	}
	var copied bool
	lastPage, lastLayer := -1, -1
	for _, use := range uses {
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		if use.paint.count < 2 {
			continue
		}
		if !copied {
			if err := e.prepareSourceIDsContext(e.output.ctx); err != nil {
				return err
			}
			e.pages = slices.Clone(e.pages)
			e.resources = slices.Clone(e.resources)
			copied = true
		}
		if use.paint.id == "" {
			id, err := e.addEditorDrawParam(DrawParam{FillColor: use.paint.fill, StrokeColor: use.paint.stroke})
			if err != nil {
				return err
			}
			use.paint.id = id
		}
		if use.page != lastPage {
			e.pages[use.page].Content.Layer = slices.Clone(e.pages[use.page].Content.Layer)
			lastPage, lastLayer = use.page, -1
		}
		layer := &e.pages[use.page].Content.Layer[use.layer]
		if use.layer != lastLayer {
			layer.Objects = slices.Clone(layer.Objects)
			lastLayer = use.layer
		}
		object := &layer.Objects[use.object]
		if object.Type == "PathObject" {
			copiedPath := *object.PathObject
			copiedPath.DrawParam = use.paint.id
			copiedPath.FillColor, copiedPath.StrokeColor = nil, nil
			object.PathObject = &copiedPath
		} else {
			copiedText := *object.TextObject
			copiedText.DrawParam = use.paint.id
			copiedText.FillColor, copiedText.StrokeColor = nil, nil
			object.TextObject = &copiedText
		}
	}
	return nil
}
