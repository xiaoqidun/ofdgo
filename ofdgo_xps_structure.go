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
	"context"
	"errors"
	"net/url"
	"path"
	"strings"

	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// importMetadata 将XPS核心属性元数据映射并写入OFD DocInfo
// 入参: ctx 取消上下文
// 返回: error 读取错误
func (p *xpsImporter) importMetadata(ctx context.Context) error {
	if p.reader == nil {
		return nil
	}
	props, err := p.reader.CorePropertiesWithOptions(ctx, &xpsgo.CorePropertiesOptions{RelaxInvalidDates: !p.strict})
	if err != nil && !errors.Is(err, xpsgo.ErrNotFound) {
		if p.strict {
			return err
		}
		p.addWarning(XPSDiagnostic{Document: p.docIndex + 1, Message: err.Error()})
	}
	if props != nil {
		for _, diag := range props.Diagnostics {
			p.addWarning(XPSDiagnostic{Document: p.docIndex + 1, Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
	}
	applyXPSCoreProperties(&p.editor.Info, props)
	return nil
}

// applyXPSCoreProperties 将CoreProperties字段映射到OFD DocInfo，日期与PDF导入一致仅保留日精度，缺失时清空
// 入参: info 目标文档信息, props 源核心属性，nil表示无核心属性
func applyXPSCoreProperties(info *DocInfo, props *xpsgo.CoreProperties) {
	if props == nil {
		props = &xpsgo.CoreProperties{}
	}
	if props.Title != nil && *props.Title != "" {
		info.Title = *props.Title
	}
	if props.Creator != nil && *props.Creator != "" {
		info.Author = *props.Creator
	}
	if props.Subject != nil && *props.Subject != "" {
		info.Subject = *props.Subject
	}
	if props.Description != nil && *props.Description != "" {
		info.Abstract = *props.Description
	}
	if props.Category != nil && *props.Category != "" {
		info.DocUsage = *props.Category
	}
	info.CreationDate, info.ModDate = "", ""
	if props.Created != nil {
		info.CreationDate = xpsCoreDate(*props.Created)
	}
	if props.Modified != nil {
		info.ModDate = xpsCoreDate(*props.Modified)
	}
	var keywords []string
	if len(props.KeywordValues) > 0 {
		for _, kw := range props.KeywordValues {
			if v := strings.TrimSpace(kw.Value); v != "" {
				keywords = append(keywords, v)
			}
		}
	} else if props.Keywords != nil && *props.Keywords != "" {
		for _, part := range strings.FieldsFunc(*props.Keywords, func(r rune) bool { return r == ',' || r == ';' || r == '；' || r == '，' }) {
			if v := strings.TrimSpace(part); v != "" {
				keywords = append(keywords, v)
			}
		}
	}
	if len(keywords) > 0 {
		info.Keywords = keywords
	}
}

// xpsCoreDate 复用PDF元数据日期规则，将W3CDTF日期时间按声明时区转换为OFD日期，缺少日精度或格式无效时返回空
// 入参: value W3CDTF日期时间
// 返回: string OFD日期
func xpsCoreDate(value string) string {
	date, day, _, err := codecpdf.MetadataDate(strings.TrimSpace(value), true)
	if err != nil || !day {
		return ""
	}
	return date.Format("2006-01-02")
}

// importOutlines 将XPS DocumentStructure目录大纲树转换为OFD多级书签
// 入参: ctx 取消上下文
// 返回: error 读取或构建错误
func (p *xpsImporter) importOutlines(ctx context.Context) error {
	if p.reader == nil {
		return nil
	}
	ds, err := p.reader.DocumentStructure(ctx, p.docIndex)
	if err != nil {
		if errors.Is(err, xpsgo.ErrNotFound) {
			return nil
		}
		if p.strict {
			return err
		}
		p.addWarning(XPSDiagnostic{Document: p.docIndex + 1, Message: err.Error()})
		return nil
	}
	if ds == nil || ds.Outline == nil || len(ds.Outline.Entries) == 0 {
		return nil
	}
	return p.applyDocumentOutline(ctx, ds.Part, ds.Outline)
}

// applyDocumentOutline 按Level层级将DocumentOutline条目写入编辑器大纲树
// 入参: ctx 取消上下文, basePart 结构部件URI, outline 源目录树
// 返回: error 添加错误
func (p *xpsImporter) applyDocumentOutline(ctx context.Context, basePart string, outline *xpsgo.DocumentOutline) error {
	type stackFrame struct {
		level int32
		path  []int
	}
	var stack []stackFrame
	for _, entry := range outline.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		title := strings.TrimSpace(entry.Description)
		if title == "" {
			title = entry.Target
		}
		if title == "" {
			continue
		}
		targetPage := 0
		var actions []Action
		if entry.Target != "" {
			actions = p.resolveLinkAction(ctx, basePart, entry.Target)
			if len(actions) > 0 && actions[0].Goto != nil && actions[0].Goto.Dest != nil {
				for idx, pid := range p.pageIDs {
					if pid == actions[0].Goto.Dest.PageID {
						targetPage = idx
						break
					}
				}
			}
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= entry.Level {
			stack = stack[:len(stack)-1]
		}
		var parent []int
		if len(stack) > 0 {
			parent = stack[len(stack)-1].path
		}
		nodePath, err := p.editor.AddOutline(parent, title, targetPage)
		if err != nil {
			if p.strict {
				return err
			}
			continue
		}
		if len(actions) > 0 {
			_ = p.editor.SetOutlineActions(nodePath, actions)
		}
		stack = append(stack, stackFrame{level: entry.Level, path: nodePath})
	}
	return nil
}

// resolveLinkAction 将XPS内部或外部NavigateURI解析为OFD动作列表
// 入参: ctx 取消上下文, basePart 源部件URI, uri 目标URI
// 返回: []Action OFD动作列表
func (p *xpsImporter) resolveLinkAction(ctx context.Context, basePart, uri string) []Action {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return nil
	}
	if p.reader == nil {
		return p.resolveStreamLinkAction(basePart, uri)
	}
	target, bounds, hasBounds, err := p.reader.ResolveLinkBounds(ctx, basePart, uri)
	if err != nil {
		resolved, rErr := p.reader.ResolveLink(ctx, basePart, uri)
		if rErr != nil {
			if strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "mailto:") {
				return []Action{{Event: "CLICK", URI: &URI{URI: uri}}}
			}
			return nil
		}
		target = &resolved
		hasBounds = false
	}
	if target == nil {
		return nil
	}
	if target.External {
		if target.URI == "" {
			return nil
		}
		return []Action{{Event: "CLICK", URI: &URI{URI: target.URI}}}
	}
	localIdx, ok := p.pagePartIndex[target.Part]
	if !ok {
		if target.Page >= p.pageOffset && target.Page < p.pageOffset+len(p.pageIDs) {
			localIdx = target.Page - p.pageOffset
			ok = true
		}
	}
	if !ok || localIdx < 0 || localIdx >= len(p.pageIDs) {
		return nil
	}
	dest := &Dest{Type: "Fit", PageID: p.pageIDs[localIdx]}
	if hasBounds && target.Element != nil {
		left := bounds.X * codecxps.MMPerUnit
		top := bounds.Y * codecxps.MMPerUnit
		dest.Type = "XYZ"
		dest.Left = &left
		dest.Top = &top
	}
	return []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}}
}

// resolveStreamLinkAction 在流式导入模式下结合已登记锚点与页面部件表解析内部与外部跳转动作
// 入参: basePart 源部件URI, uri 目标URI
// 返回: []Action OFD动作列表
func (p *xpsImporter) resolveStreamLinkAction(basePart, uri string) []Action {
	if strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "mailto:") {
		return []Action{{Event: "CLICK", URI: &URI{URI: uri}}}
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "" {
		return nil
	}
	targetPageIdx := -1
	if parsed.Path != "" {
		targetPart := parsed.Path
		if !strings.HasPrefix(targetPart, "/") {
			targetPart = path.Join(path.Dir(basePart), targetPart)
		}
		targetPart = path.Clean(targetPart)
		if !strings.HasPrefix(targetPart, "/") {
			targetPart = "/" + targetPart
		}
		if idx, ok := p.pagePartIndex[targetPart]; ok {
			targetPageIdx = idx
		} else {
			for part, idx := range p.pagePartIndex {
				if strings.EqualFold(part, targetPart) {
					targetPageIdx = idx
					break
				}
			}
		}
	}
	if parsed.Fragment != "" {
		if anchor, ok := p.streamAnchors[parsed.Fragment]; ok && anchor.pageIdx >= 0 && anchor.pageIdx < len(p.pageIDs) {
			if targetPageIdx < 0 || anchor.pageIdx == targetPageIdx {
				dest := &Dest{Type: "Fit", PageID: p.pageIDs[anchor.pageIdx]}
				if anchor.hasPos {
					left := anchor.x
					top := anchor.y
					dest.Type = "XYZ"
					dest.Left = &left
					dest.Top = &top
				}
				return []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}}
			}
		}
	}
	if targetPageIdx >= 0 && targetPageIdx < len(p.pageIDs) {
		return []Action{{Event: "CLICK", Goto: &Goto{Dest: &Dest{Type: "Fit", PageID: p.pageIDs[targetPageIdx]}}}}
	}
	return nil
}
