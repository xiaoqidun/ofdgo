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
	"image"
	"maps"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"weak"
)

// 分块Copy-On-Write页面持久化数组位宽与块大小常量，二级目录覆盖2048页/分支
const (
	editorPageLeafBits    = 5
	editorPageLeafSize    = 1 << editorPageLeafBits
	editorPageLeafMask    = editorPageLeafSize - 1
	editorPageBranchBits  = 6
	editorPageBranchSize  = 1 << editorPageBranchBits
	editorPageBranchMask  = editorPageBranchSize - 1
	editorPageSubtreeBits = editorPageLeafBits + editorPageBranchBits
)

// editorPageRefMu与editorPageRefTable维护各编辑器实例弱引用键到按页资源引用增量缓存的全局映射
var (
	editorPageRefMu    sync.Mutex
	editorPageRefTable = make(map[weak.Pointer[Editor]]*editorPageRefTracker)
)

// EditorChanges 描述最近一次修改或历史回放的刷新范围
// All表示文档结构或共享资源变化；否则Pages为受影响的零基页码
// FontsChanged表示文档级或页面局部字体声明发生变化
// FontsOverwritten表示已有字体声明、字体文件或局部字体资源被覆写、替换或移除，纯新增字体为false
// 返回值只覆盖最近一次操作，调用方应在每次操作后读取
type EditorChanges struct {
	All              bool  `json:"all"`
	Pages            []int `json:"pages,omitempty"`
	FontsChanged     bool  `json:"fontsChanged,omitempty"`
	FontsOverwritten bool  `json:"fontsOverwritten,omitempty"`
}

// editorChange 页面或对象操作及其修订标识
type editorChange struct {
	undo           func(*Editor)
	redo           func(*Editor)
	before         uint64
	after          uint64
	changes        EditorChanges
	consumedFonts  []string
	afterRefs      []string
	pruneResources func(map[string]bool)
	release        func()
}

// editorOriginChange 记录单次按页增量事务中发生变动的单个对象原文映射
type editorOriginChange struct {
	id      string
	existed bool
	value   *editorObjectOrigin
}

// editorTailResources 保存源快照切换期间尾部追加的会话资源及关联缓存
type editorTailResources struct {
	resources        []editorResource
	fonts            map[string]*FontResource
	images           map[string]image.Point
	resourceID       map[editorResourceKey]string
	promotedIDs      map[string]bool
	fontRegistration editorFontRegistration
	fontBackend      FontResourceBackend
	maxID            uint64
}

// editorPageLeaf 保存32页分块写时复制叶节点，data为nil表示与活跃pages共享尚未冻结
type editorPageLeaf struct {
	data []PageContent
	refs int32
}

// editorPageBranch 保存64个叶块指针的二级目录节点，单分支覆盖2048页
type editorPageBranch struct {
	leaves [editorPageBranchSize]*editorPageLeaf
	refs   int32
}

// editorPageCOW 是两级分块Copy-On-Write持久化页面数组，10万页快照仅拷贝49个分支指针
type editorPageCOW struct {
	branches []*editorPageBranch
	count    int
}

// editorPageRefTracker 维护单个编辑器的按页资源引用增量缓存与总计数表
type editorPageRefTracker struct {
	mu                 sync.Mutex
	valid              bool
	fullInvalid        bool
	lastRevision       uint64
	pageStructureEpoch uint64
	loadedPageEpoch    uint64
	pageIDs            []string
	pageUnloaded       []bool
	pageRefs           [][]string
	pageCounts         map[string]int
	dirtyPages         map[int]bool
}

// copyEditorPage 复制页面容器，共享经校验且按替换方式更新的对象数据
// 入参: page 页面
// 返回: PageContent 独立页面容器
func copyEditorPage(page PageContent) PageContent {
	page.Content.Layer = slices.Clone(page.Content.Layer)
	for i := range page.Content.Layer {
		page.Content.Layer[i].Objects = slices.Clone(page.Content.Layer[i].Objects)
	}
	return page
}

// moveEditorItem 按目标索引移动页面或对象
// 入参: items 页面或对象序列, from 原索引, to 目标索引
func moveEditorItem[T any](items []T, from, to int) {
	item := items[from]
	if from < to {
		copy(items[from:to], items[from+1:to+1])
	} else {
		copy(items[to+1:from+1], items[to:from])
	}
	items[to] = item
}

// isUnloadedSourcePage 判断页面是否为尚未惰性解析的原文档空壳占位
// 入参: page 页面内容
// 返回: bool 是否为未加载原始页面
func isUnloadedSourcePage(page PageContent) bool {
	return isUnloadedSourcePagePtr(&page)
}

// isUnloadedSourcePagePtr 按指针零拷贝判断页面是否为尚未惰性解析的原文档空壳占位
// 入参: page 页面内容指针
// 返回: bool 是否为未加载原始页面
func isUnloadedSourcePagePtr(page *PageContent) bool {
	return page.ID != "" && page.XMLName.Local == "" && page.Area == (PageArea{}) && len(page.Content.Layer) == 0 && len(page.Actions) == 0 && len(page.Template) == 0 && len(page.PageRes) == 0 && len(page.pageResources) == 0
}

// editorSourceInitialPage 根据已加载的原始页面记录构建未修改态页面内容
// 入参: source 已加载的原始页面记录
// 返回: PageContent 保留初始切片头的页面内容
func editorSourceInitialPage(source *editorSourcePage) PageContent {
	page := *source.original
	page.Content.Layer = source.initialLayers
	page.Actions = source.initialActions
	page.Template = source.initialTemplates
	page.PageRes = source.initialPageRes
	return page
}

// diffEditorOrigins 计算事务前后对象原文映射的最小差异集合
// 入参: before 修改前映射, after 修改后映射
// 返回: []editorOriginChange 撤销变更列表, []editorOriginChange 重做变更列表
func diffEditorOrigins(before, after map[string]*editorObjectOrigin) ([]editorOriginChange, []editorOriginChange) {
	var undo, redo []editorOriginChange
	for id, value := range after {
		if old, ok := before[id]; !ok || old != value {
			undo = append(undo, editorOriginChange{id: id, existed: ok, value: old})
			redo = append(redo, editorOriginChange{id: id, existed: true, value: value})
		}
	}
	for id, old := range before {
		if _, ok := after[id]; !ok {
			undo = append(undo, editorOriginChange{id: id, existed: true, value: old})
			redo = append(redo, editorOriginChange{id: id, existed: false})
		}
	}
	return undo, redo
}

// sameEditorSourceMeta 判断两个文档来源快照在包结构与元数据层面是否一致
// 入参: a 事务前来源, b 事务后来源
// 返回: bool 是否未发生包结构或文档级元数据变更
func sameEditorSourceMeta(a, b *editorSource) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.reader != b.reader || a.document != b.document || a.directory != b.directory || a.fromNew != b.fromNew || a.fallbackDocID != b.fallbackDocID {
		return false
	}
	if (a.basePages == nil && a.pageOverrides == nil) != (b.basePages == nil && b.pageOverrides == nil) || a.pageLen() != b.pageLen() {
		return false
	}
	if !docInfoEqual(a.info, b.info) || !maps.Equal(a.annotationPages, b.annotationPages) || !maps.Equal(a.retiredAttachments, b.retiredAttachments) || !maps.Equal(a.removedAttachments, b.removedAttachments) || !maps.Equal(a.retiredTemplates, b.retiredTemplates) {
		return false
	}
	if len(a.annotationStates) != len(b.annotationStates) || len(a.templateStates) != len(b.templateStates) || len(a.structureObjects) != len(b.structureObjects) || len(a.structureStarts) != len(b.structureStarts) {
		return false
	}
	for k, av := range a.annotationStates {
		if bv, ok := b.annotationStates[k]; !ok || !maps.Equal(av, bv) {
			return false
		}
	}
	for k, av := range a.templateStates {
		if bv, ok := b.templateStates[k]; !ok || !maps.Equal(av, bv) {
			return false
		}
	}
	for k, av := range a.structureObjects {
		if bv, ok := b.structureObjects[k]; !ok || !maps.Equal(av, bv) {
			return false
		}
	}
	for k, av := range a.structureStarts {
		if bv, ok := b.structureStarts[k]; !ok || !maps.Equal(av, bv) {
			return false
		}
	}
	return true
}

// sameStructureRemaps 比较两个标引重映射表是否一致
// 入参: a 事务前重映射表, b 事务后重映射表
// 返回: bool 是否一致
func sameStructureRemaps(a, b map[string][]map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !maps.Equal(av[i], bv[i]) {
				return false
			}
		}
	}
	return true
}

// cloneNestedMap 深复制两层键值映射，避免事务快照与历史记录共享内层容器
// 入参: src 源双层映射
// 返回: map[K1]map[K2]V 独立双层映射
func cloneNestedMap[K1 comparable, K2 comparable, V any](src map[K1]map[K2]V) map[K1]map[K2]V {
	if src == nil {
		return nil
	}
	dst := make(map[K1]map[K2]V, len(src))
	for k, v := range src {
		dst[k] = maps.Clone(v)
	}
	return dst
}

// cloneStructureRemaps 深复制标引重映射表，隔离切片及内层映射
// 入参: src 源标引重映射表
// 返回: map[string][]map[string]string 独立副本
func cloneStructureRemaps(src map[string][]map[string]string) map[string][]map[string]string {
	if src == nil {
		return nil
	}
	dst := make(map[string][]map[string]string, len(src))
	for k, list := range src {
		if list == nil {
			dst[k] = nil
			continue
		}
		cloned := make([]map[string]string, len(list))
		for i, m := range list {
			cloned[i] = maps.Clone(m)
		}
		dst[k] = cloned
	}
	return dst
}

// cloneEditorSourceFields 复制文档来源的共享可变字段，零拷贝共享写时复制元数据映射与不可变底表
// 入参: src 文档来源, clonePages 是否克隆稀疏覆盖表、已加载页面与对象缓存
// 返回: *editorSource 隔离后的来源副本
func cloneEditorSourceFields(src *editorSource, clonePages bool) *editorSource {
	if src == nil {
		return nil
	}
	source := *src
	source.info = cloneEditorData(src.info)
	if clonePages {
		source.pageOverrides = maps.Clone(src.pageOverrides)
		source.loadedPages = maps.Clone(src.loadedPages)
		source.origins = maps.Clone(src.origins)
		source.objectPage = maps.Clone(src.objectPage)
	}
	return &source
}

// samePDFDestinations 比较两份PDF跳转目标映射内容是否一致
// 入参: a 事务前目标映射, b 事务后目标映射
// 返回: bool 是否一致
func samePDFDestinations(a, b *pdfDestinations) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return maps.Equal(a.targets, b.targets)
}

// diffEditorFontResources 比较两份资源列表中的字体声明与数据，区分纯尾部新增字体与覆写已有字体
// 入参: a 事务前资源列表, b 事务后资源列表, beforeSource 事务前源快照
// 返回: changed 是否发生字体变化, overwritten 是否覆写、替换或移除已有字体
func diffEditorFontResources(a, b []editorResource, beforeSource *editorSource) (changed, overwritten bool) {
	ia, ib := 0, 0
	var seenBefore map[string]bool
	for {
		for ia < len(a) && a[ia].font == nil {
			ia++
		}
		for ib < len(b) && b[ib].font == nil {
			ib++
		}
		if ia == len(a) {
			break
		}
		if ib == len(b) {
			return true, true
		}
		fa, fb := a[ia], b[ib]
		if *fa.font != *fb.font || fa.upgradedSource != fb.upgradedSource || fa.name != fb.name || len(fa.data) != len(fb.data) || (len(fa.data) > 0 && &fa.data[0] != &fb.data[0] && !bytes.Equal(fa.data, fb.data)) {
			return true, true
		}
		if seenBefore == nil {
			seenBefore = make(map[string]bool, 8)
		}
		if key := editorResourceID(fa.font.ID); key != "" {
			seenBefore[key] = true
		} else {
			seenBefore[fa.font.ID] = true
		}
		ia++
		ib++
	}
	for ; ib < len(b); ib++ {
		fb := b[ib]
		if fb.font == nil {
			continue
		}
		changed = true
		if fb.upgradedSource {
			return true, true
		}
		key := editorResourceID(fb.font.ID)
		if key == "" {
			key = fb.font.ID
		}
		if seenBefore[key] {
			return true, true
		}
		if beforeSource != nil && beforeSource.reader != nil {
			if _, ok := beforeSource.reader.fontCache[fb.font.ID]; ok {
				return true, true
			}
			if key != fb.font.ID {
				if _, ok := beforeSource.reader.fontCache[key]; ok {
					return true, true
				}
			}
		}
	}
	return changed, false
}

// sameEditorFontResources 比较两份资源列表中的字体声明与数据是否完全一致
// 入参: a 事务前资源列表, b 事务后资源列表
// 返回: bool 是否一致
func sameEditorFontResources(a, b []editorResource) bool {
	ia, ib := 0, 0
	for {
		for ia < len(a) && a[ia].font == nil {
			ia++
		}
		for ib < len(b) && b[ib].font == nil {
			ib++
		}
		if ia == len(a) || ib == len(b) {
			return ia == len(a) && ib == len(b)
		}
		fa, fb := a[ia], b[ib]
		if *fa.font != *fb.font || fa.upgradedSource != fb.upgradedSource || fa.name != fb.name || len(fa.data) != len(fb.data) || (len(fa.data) > 0 && &fa.data[0] != &fb.data[0] && !bytes.Equal(fa.data, fb.data)) {
			return false
		}
		ia++
		ib++
	}
}

// sameEditorSourceFonts 判断两个文档来源快照的文档级字体声明、模板页及字体字节是否一致
// 入参: a 事务前来源, b 事务后来源
// 返回: bool 是否一致
func sameEditorSourceFonts(a, b *editorSource) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.reader == b.reader && a.document == b.document {
		return true
	}
	if a.reader == nil || b.reader == nil || a.document == nil || b.document == nil {
		return false
	}
	if !slices.Equal(a.document.CommonData.PublicRes, b.document.CommonData.PublicRes) || !slices.Equal(a.document.CommonData.DocumentRes, b.document.CommonData.DocumentRes) || !slices.Equal(a.document.CommonData.TemplatePage, b.document.CommonData.TemplatePage) {
		return false
	}
	if len(a.reader.fontCache) != len(b.reader.fontCache) {
		return false
	}
	for id, fa := range a.reader.fontCache {
		fb, ok := b.reader.fontCache[id]
		if !ok || (fa == nil) != (fb == nil) {
			return false
		}
		if fa == nil {
			continue
		}
		if *fa != *fb {
			return false
		}
		if fa.FontFile != "" {
			pa := a.reader.resolvePackagePath(a.reader.ResPath(fa.FontFile))
			pb := b.reader.resolvePackagePath(b.reader.ResPath(fb.FontFile))
			if pa != pb {
				return false
			}
			da, aInFiles := a.reader.files[pa]
			db, bInFiles := b.reader.files[pb]
			if aInFiles != bInFiles || (aInFiles && !bytes.Equal(da, db)) || (!aInFiles && (a.reader.zip != b.reader.zip || a.reader.fastZip != b.reader.fastZip || a.reader.encryptedSource() != b.reader.encryptedSource())) {
				return false
			}
		}
	}
	return true
}

// collectExistingResources 收集资源切片中已有的规范化标识及带数据资源的规范化包路径
// 入参: resources 资源切片
// 返回: map[string]bool 已有资源标识集合, map[string]bool 已有未落盘资源路径集合
func collectExistingResources(resources []editorResource) (map[string]bool, map[string]bool) {
	existing := make(map[string]bool, len(resources))
	existingFiles := make(map[string]bool)
	for _, resource := range resources {
		if key := editorResourceID(resource.id()); key != "" {
			existing[key] = true
		}
		recordExistingResourceFile(existingFiles, resource)
	}
	return existing, existingFiles
}

// recordExistingResourceFile 记录带实际数据的未落盘资源对应的规范化包内路径
// 入参: existingFiles 已有文件路径集合, resource 会话资源
func recordExistingResourceFile(existingFiles map[string]bool, resource editorResource) {
	if len(resource.data) == 0 || resource.name == "" {
		return
	}
	if name := cleanPackagePath(resource.name); name != "" && name != "." {
		existingFiles[name] = true
	}
}

// removeEditorPageRefTracker 在编辑器实例被垃圾回收时移除其按页资源引用增量缓存
// 入参: wp 目标编辑器弱引用键
func removeEditorPageRefTracker(wp weak.Pointer[Editor]) {
	editorPageRefMu.Lock()
	delete(editorPageRefTable, wp)
	editorPageRefMu.Unlock()
}

// pruneEditorStateResources 从文档或历史状态中彻底摘除已确认死亡的内部大二进制资源及关联缓存
// 入参: state 目标编辑状态指针, dead 规范化死亡资源标识集合
func pruneEditorStateResources(state *Editor, dead map[string]bool) {
	if len(dead) == 0 || len(state.resources) == 0 {
		return
	}
	kept := make([]editorResource, 0, len(state.resources))
	removedAny := false
	removedFont := false
	for _, res := range state.resources {
		key := editorResourceID(res.id())
		if key != "" && dead[key] {
			removedAny = true
			if res.font != nil {
				removedFont = true
			}
			rawID := res.id()
			delete(state.images, rawID)
			delete(state.fonts, rawID)
			delete(state.pendingFonts, rawID)
			delete(state.fontMetrics, rawID)
			if rawID != key {
				delete(state.images, key)
				delete(state.fonts, key)
				delete(state.pendingFonts, key)
				delete(state.fontMetrics, key)
			}
			continue
		}
		kept = append(kept, res)
	}
	if !removedAny {
		return
	}
	state.resources = kept
	if removedFont {
		state.fontRenderer = nil
		state.resetRichTextCaches()
	}
	for k, id := range state.resourceID {
		if dead[editorResourceID(id)] {
			delete(state.resourceID, k)
		}
	}
	if state.fontRegistration.id != "" && dead[editorResourceID(state.fontRegistration.id)] {
		state.fontRegistration = editorFontRegistration{}
	}
}

// clonePrecollectedFontUsage 深拷贝文档级预收集字体用字表，隔离事务与主编辑器的共享底层映射
// 入参: src 源预收集用字表
// 返回: map[string]*editorFontUsage 独立深拷贝副本
func clonePrecollectedFontUsage(src map[string]*editorFontUsage) map[string]*editorFontUsage {
	if src == nil {
		return nil
	}
	dst := make(map[string]*editorFontUsage, len(src))
	for id, u := range src {
		if u == nil {
			dst[id] = nil
			continue
		}
		copied := *u
		copied.chars = maps.Clone(u.chars)
		copied.glyphs = maps.Clone(u.glyphs)
		dst[id] = &copied
	}
	return dst
}

// ensureMutableOrigins 在写入e.origins前按写时复制策略按需克隆共享映射并推进版本号
func (e *Editor) ensureMutableOrigins() {
	if e.originsShared {
		e.origins = maps.Clone(e.origins)
		e.originsShared = false
		e.originsVer++
	}
	if e.origins == nil {
		e.origins = make(map[string]*editorObjectOrigin)
	}
}

// Changes 获取最近一次有效修改的独立刷新范围
// 返回: EditorChanges 变化范围；未发生修改时为空
func (e *Editor) Changes() EditorChanges {
	return EditorChanges{
		All:              e.changes.All,
		Pages:            slices.Clone(e.changes.Pages),
		FontsChanged:     e.changes.FontsChanged,
		FontsOverwritten: e.changes.FontsOverwritten,
	}
}

// Transaction 将多项修改作为一次原子操作提交，失败时保留原文档及历史
// 回调仅操作传入的编辑器，不可保留该实例供后续使用
// 后端、字体来源和撤销配置仅用于本次回调，不随事务提交
// 入参: edit 批量修改回调
// 返回: error 修改错误
func (e *Editor) Transaction(edit func(*Editor) error) error {
	e.ensurePageCOW()
	if len(e.origins) != 0 {
		e.originsShared = true
	}
	before := *e
	before.Info = cloneEditorData(e.Info)
	before.pages = nil
	before.pageCOW = e.pageCOW.clone()
	beforeHold := before.encHold
	next := e.transactionStateSharedSource()
	next.fontRenderer = e.fontRenderer
	next.pages = e.pages
	next.pageCOW = e.pageCOW
	next.encHold = beforeHold.clone()
	next.history, next.historyIndex, next.historyLimit = nil, 0, 0
	pending := &EditorChanges{}
	var pendingConsumed []string
	next.transactionChanges = pending
	next.transactionConsumed = &pendingConsumed
	*e = next
	committed := false
	defer func() {
		if !committed {
			txHold := e.encHold
			e.restorePagesFromCOW(before.pageCOW)
			livePages, liveCOW := e.pages, e.pageCOW
			before.pageCOW.release()
			before.pageCOW = editorPageCOW{}
			*e = before
			e.pages = livePages
			e.pageCOW = liveCOW
			e.rollbackLoadedSourcePages()
			if txHold != beforeHold {
				txHold.release()
			}
			return
		}
		if beforeHold != e.encHold {
			beforeHold.release()
		}
	}()
	if err := edit(e); err != nil {
		return err
	}
	changed := e.revision != before.revision
	changes := *pending
	if e.transactionChanges != pending {
		changes = EditorChanges{All: true, FontsChanged: true, FontsOverwritten: true}
	}
	e.transactionChanges = before.transactionChanges
	e.transactionConsumed = before.transactionConsumed
	if e.ownedTx == pending {
		e.ownedTx = before.transactionChanges
	}
	e.history, e.historyIndex, e.historyLimit, e.historyBaseRefs = before.history, before.historyIndex, before.historyLimit, before.historyBaseRefs
	if !sameBackend(e.backends.FontResources, before.backends.FontResources) {
		e.clearFontResourceCache()
	}
	sameFSConfig := len(e.fontFS) == len(before.fontFS) && (len(e.fontFS) == 0 || &e.fontFS[0] == &before.fontFS[0]) || sameFontFS(e.fontFS, before.fontFS)
	fontConfigChanged := !sameRenderBackends(e.backends, before.backends) || !slices.Equal(e.fontDirs, before.fontDirs) || !sameFSConfig || e.runtime != before.runtime
	e.backends, e.fontDirs, e.fontFS = before.backends, before.fontDirs, before.fontFS
	e.SetRuntime(before.runtime)
	e.fontSourcesCache = before.fontSourcesCache
	if changed && (!changes.FontsChanged || !changes.FontsOverwritten) {
		if fc, fo := e.transactionFontDiff(&before, changes); fc {
			changes.FontsChanged = true
			if fo {
				changes.FontsOverwritten = true
			}
		}
	}
	if !e.sameDocument(&before) || fontConfigChanged {
		e.fontRenderer, e.fontMetrics = nil, make(map[string]FontMetrics)
		e.resetRichTextCaches()
	} else if !e.sameFontCacheView(&before) {
		e.fontRenderer = nil
		if changes.FontsChanged || !sameEditorSourceFonts(before.source, e.source) || !sameEditorFontResources(before.resources, e.resources) || !maps.Equal(before.fonts, e.fonts) || e.fontMetrics == nil {
			e.fontMetrics = make(map[string]FontMetrics)
			e.resetRichTextCaches()
		}
	} else if e.fontMetrics == nil {
		e.fontMetrics = make(map[string]FontMetrics)
		e.resetRichTextCaches()
	}
	if e.xmlRefCache == nil {
		e.xmlRefCache = before.xmlRefCache
	}
	precollectValid := e.precollectedFontValid && e.precollectedFontRevision == e.revision && e.source == nil && len(e.origins) == 0
	if changed {
		e.serial = max(before.serial, e.serial)
		e.revision = before.revision
		e.recordTransactionConsumed(before, changes, pendingConsumed)
		if precollectValid {
			e.precollectedFontRevision = e.revision
		} else {
			e.clearPrecollectedFontUsage()
		}
	} else {
		if !precollectValid {
			e.clearPrecollectedFontUsage()
		}
		before.pageCOW.release()
		if changes.FontsChanged || changes.FontsOverwritten {
			if before.transactionChanges != nil {
				before.transactionChanges.FontsChanged = true
				if changes.FontsOverwritten {
					before.transactionChanges.FontsOverwritten = true
				}
			}
			e.changes.FontsChanged = true
			if changes.FontsOverwritten {
				e.changes.FontsOverwritten = true
			}
		}
	}
	committed = true
	return nil
}

// SetHistoryLimit 设置撤销和重做记录的总上限，默认关闭，非正数关闭并释放记录
// 缩减上限时优先保留最近的撤销记录，不影响当前文档及修订标识
// 记录文档、页面、对象及SetInfo操作，不包含Info的直接修改及字体、图片注册
// 入参: limit 最大记录数
func (e *Editor) SetHistoryLimit(limit int) {
	e.historyLimit = max(0, limit)
	if e.historyLimit == 0 {
		var dropped []string
		dropped = append(dropped, e.historyBaseRefs...)
		for i := range e.history {
			dropped = append(dropped, e.history[i].afterRefs...)
			if e.history[i].release != nil {
				e.history[i].release()
			}
		}
		e.history = nil
		e.historyIndex = 0
		e.historyBaseRefs = nil
		e.gcDroppedHistoryResources(dropped, nil, false)
		return
	}
	if len(e.history) == 0 {
		e.historyBaseRefs = e.referencedEditorResourcesTracked(EditorChanges{All: true}, e.revision, false)
		return
	}
	if len(e.history) > e.historyLimit {
		start := max(0, e.historyIndex-e.historyLimit)
		end := min(len(e.history), start+e.historyLimit)
		var dropped []string
		if start > 0 {
			dropped = append(dropped, e.historyBaseRefs...)
			for i := 0; i < start-1; i++ {
				dropped = append(dropped, e.history[i].afterRefs...)
			}
			e.historyBaseRefs = e.history[start-1].afterRefs
			for i := 0; i < start; i++ {
				if e.history[i].release != nil {
					e.history[i].release()
				}
			}
		}
		for i := end; i < len(e.history); i++ {
			dropped = append(dropped, e.history[i].afterRefs...)
			if e.history[i].release != nil {
				e.history[i].release()
			}
		}
		e.history = slices.Clone(e.history[start:end])
		e.historyIndex -= start
		e.gcDroppedHistoryResources(dropped, nil, false)
	}
}

// CanUndo 判断是否有可撤销的操作
// 返回: bool 是否可以撤销
func (e *Editor) CanUndo() bool {
	return e.historyIndex > 0
}

// CanRedo 判断是否有可重做的操作
// 返回: bool 是否可以重做
func (e *Editor) CanRedo() bool {
	return e.historyIndex < len(e.history)
}

// Undo 撤销最近一次操作，保留资源和已分配的标识
// 返回: bool 是否执行了撤销
func (e *Editor) Undo() bool {
	if !e.CanUndo() {
		return false
	}
	e.historyIndex--
	change := e.history[e.historyIndex]
	change.undo(e)
	if len(change.consumedFonts) != 0 {
		if e.pendingFonts == nil {
			e.pendingFonts = make(map[string]bool, len(change.consumedFonts))
		}
		for _, key := range change.consumedFonts {
			e.pendingFonts[key] = true
		}
	}
	e.changes, e.objectIndices = change.changes, nil
	e.invalidatePreviewPages(change.changes)
	e.revision = change.before
	e.clearPrecollectedFontUsage()
	e.invalidatePageRefCache(change.changes, e.revision)
	return true
}

// Redo 重做最近一次撤销的操作，新的有效修改会清除重做记录
// 返回: bool 是否执行了重做
func (e *Editor) Redo() bool {
	if !e.CanRedo() {
		return false
	}
	change := e.history[e.historyIndex]
	change.redo(e)
	for _, key := range change.consumedFonts {
		delete(e.pendingFonts, key)
	}
	e.changes, e.objectIndices = change.changes, nil
	e.invalidatePreviewPages(change.changes)
	e.historyIndex++
	e.revision = change.after
	e.clearPrecollectedFontUsage()
	e.invalidatePageRefCache(change.changes, e.revision)
	return true
}

// Revision 获取当前修订标识，撤销或重做时恢复对应标识
// Info的直接修改和资源注册不计入修订，标识仅在当前Editor实例内有效
// 返回: uint64 修订标识
func (e *Editor) Revision() uint64 {
	return e.revision
}

// transactionSnapshot 复制顶层容器，共享按替换方式更新的页面图层、图元和二进制资源
// 返回: Editor 独立事务状态
func (e *Editor) transactionSnapshot() Editor {
	next := e.transactionState()
	next.pages = slices.Clone(e.pages)
	return next
}

// transactionState 复制事务的文档和资源容器，页面表由调用方按作用范围保存
// 返回: Editor 独立文档状态
func (e *Editor) transactionState() Editor {
	next := *e
	next.pageCOW = editorPageCOW{}
	next.Info = cloneEditorData(e.Info)
	next.resources = slices.Clone(e.resources)
	next.fonts, next.images, next.resourceID, next.promoted = maps.Clone(e.fonts), maps.Clone(e.images), maps.Clone(e.resourceID), maps.Clone(e.promoted)
	next.optimizedImages = maps.Clone(e.optimizedImages)
	if len(e.origins) != 0 {
		e.originsShared = true
		next.originsShared = true
	}
	next.removedPages = maps.Clone(e.removedPages)
	next.structureRemaps = cloneStructureRemaps(e.structureRemaps)
	next.outlines = slices.Clone(e.outlines)
	next.pdfDestinations = e.pdfDestinations.clone()
	next.previewPages = nil
	next.pendingFonts = maps.Clone(e.pendingFonts)
	next.pageScope = slices.Clone(e.pageScope)
	next.fontMetrics = maps.Clone(e.fontMetrics)
	next.objectIndices = nil
	next.nameCache = nil
	next.richIndex = nil
	next.tableIndex = nil
	next.barcodeIndex = nil
	next.fontRenderer = nil
	next.xmlRefCache = nil
	next.resetFontByID()
	next.resetCompositeByID()
	next.clearPrecollectedFontUsage()
	next.source = cloneEditorSourceFields(e.source, true)
	return next
}

// transactionSnapshotSharedSource 复制顶层容器并共享只追加的原始页面解析缓存
// 返回: Editor 独立事务状态
func (e *Editor) transactionSnapshotSharedSource() Editor {
	next := e.transactionStateSharedSource()
	next.pages = slices.Clone(e.pages)
	return next
}

// transactionStateSharedSource 复制文档与资源容器，不克隆只追加的原始页面与对象缓存
// 返回: Editor 共享原始页面缓存的事务状态
func (e *Editor) transactionStateSharedSource() Editor {
	next := *e
	next.pageCOW = editorPageCOW{}
	next.Info = cloneEditorData(e.Info)
	next.resources = slices.Clone(e.resources)
	next.fonts, next.images, next.resourceID, next.promoted = maps.Clone(e.fonts), maps.Clone(e.images), maps.Clone(e.resourceID), maps.Clone(e.promoted)
	next.optimizedImages = maps.Clone(e.optimizedImages)
	if len(e.origins) != 0 {
		e.originsShared = true
		next.originsShared = true
	}
	next.removedPages = maps.Clone(e.removedPages)
	next.structureRemaps = cloneStructureRemaps(e.structureRemaps)
	next.outlines = slices.Clone(e.outlines)
	next.pdfDestinations = e.pdfDestinations.clone()
	next.previewPages = nil
	next.pendingFonts = maps.Clone(e.pendingFonts)
	next.pageScope = slices.Clone(e.pageScope)
	next.fontMetrics = maps.Clone(e.fontMetrics)
	next.objectIndices = nil
	next.nameCache = nil
	next.richIndex = nil
	next.tableIndex = nil
	next.barcodeIndex = nil
	next.fontRenderer = nil
	next.resetFontByID()
	next.resetCompositeByID()
	if e.precollectedFontValid && e.precollectedFontRevision == e.revision {
		next.precollectedFontUsage = clonePrecollectedFontUsage(e.precollectedFontUsage)
		next.precollectedFontMapped = maps.Clone(e.precollectedFontMapped)
	} else {
		next.clearPrecollectedFontUsage()
	}
	next.source = cloneEditorSourceFields(e.source, false)
	return next
}

// restoreTransaction 恢复文档状态，保留历史和配置，仅在同一资源视图内共享缓存
// 入参: state 文档状态
func (e *Editor) restoreTransaction(state Editor) {
	if state.pages == nil && (state.pageCOW.count > 0 || len(state.pageCOW.branches) > 0) {
		e.restorePagesFromCOW(state.pageCOW)
		livePages, liveCOW := e.pages, e.pageCOW
		next := state.transactionStateSharedSource()
		next.pages = livePages
		next.pageCOW = liveCOW
		e.restoreTransactionState(next)
		return
	}
	e.cowFreezeAll()
	state = state.transactionSnapshotSharedSource()
	e.restoreTransactionState(state)
}

// restoreTransactionState 应用已隔离的文档状态，保留当前编辑器配置和资源
// 入参: state 已准备的事务状态
func (e *Editor) restoreTransactionState(state Editor) {
	state.retainDocumentResources(e)
	if !e.sameFontCacheView(&state) {
		state.fontRenderer, state.fontMetrics = nil, make(map[string]FontMetrics)
		state.resetRichTextCaches()
	}
	if state.identityCounter == nil {
		state.identityCounter = e.identityCounter
	}
	state.previewPages = nil
	state.history, state.historyIndex, state.historyLimit, state.historyBaseRefs = e.history, e.historyIndex, e.historyLimit, e.historyBaseRefs
	state.serial = max(e.serial, state.serial)
	if !sameBackend(state.backends.FontResources, e.backends.FontResources) {
		state.clearFontResourceCache()
	}
	state.backends, state.fontDirs, state.fontFS = e.backends, e.fontDirs, e.fontFS
	state.SetRuntime(e.runtime)
	state.fontSourcesCache = e.fontSourcesCache
	state.xmlRefCache = e.xmlRefCache
	state.validatedPaths = e.validatedPaths
	state.encryption, state.encHold, state.output, state.OnWriteProgress = e.encryption, e.encHold, e.output, e.OnWriteProgress
	state.saveTarget, state.sourceFile = e.saveTarget, e.sourceFile
	state.memoryID = e.memoryID
	state.sharedFontMetrics, state.sharedGlyphOutlines, state.sharedFontPreparations = e.sharedFontMetrics, e.sharedGlyphOutlines, e.sharedFontPreparations
	state.pendingImport, state.pendingState, state.hasPendingSource = e.pendingImport, e.pendingState, e.hasPendingSource
	if ps := e.pendingState; ps != nil && ps.seq > state.pendingMatSeq {
		for i := range state.pages {
			id := state.pages[i].ID
			if ps.readySeq[id] > state.pendingMatSeq {
				if initPage, ok := ps.initialPages[id]; ok {
					state.cowPreparePage(i)
					state.pages[i] = copyEditorPage(initPage)
				}
			}
		}
		state.pendingMatSeq = ps.seq
	}
	state.clearPrecollectedFontUsage()
	*e = state
	e.syncLoadedSourcePages()
	e.invalidatePageRefCache(EditorChanges{All: true}, e.revision)
}

// sameResourceView 判断两个编辑状态是否属于同一逻辑文档与版本标识域
// 入参: other 编辑快照
// 返回: bool 是否允许跨快照保留后续注册资源与最大标识
func (e *Editor) sameResourceView(other *Editor) bool {
	return e.sameDocument(other)
}

// sameFontCacheView 判断两个编辑状态是否共享同一底层包快照，决定字体缓存能否复用
// 入参: other 编辑快照
// 返回: bool 是否可共享字体渲染器与度量缓存
func (e *Editor) sameFontCacheView(other *Editor) bool {
	if !e.sameDocument(other) {
		return false
	}
	if e.source == nil || other.source == nil {
		return e.source == nil && other.source == nil
	}
	return e.source.reader == other.source.reader
}

// hasSourceResource 判断当前包快照中是否已存在指定标识的已落盘资源定义
// 入参: id 资源标识
// 返回: bool 是否已存在
func (e *Editor) hasSourceResource(id string) bool {
	if e.source == nil || id == "" {
		return false
	}
	for _, parsed := range e.pageScope {
		if parsedHasResource(parsed, id, "") {
			return true
		}
	}
	if reader := e.source.reader; reader != nil {
		if _, ok := reader.resourceFileByKind("", id); ok {
			return true
		}
		if font, ok := reader.resolveFontScoped(nil, id); ok && font != nil {
			return true
		}
		if _, ok := reader.resolveMediaScoped(nil, id); ok {
			return true
		}
		if space, ok := reader.resolveColorSpaceScoped(nil, id); ok && space != nil {
			return true
		}
		if dp, ok := reader.docDrawParams.get(id); ok && dp != nil {
			return true
		}
		if dp, ok := resourceValue(reader.drawParamCache, id); ok && dp != nil {
			return true
		}
		if unit, ok := reader.resolveCompositeScoped(nil, id); ok && unit != nil {
			return true
		}
	}
	for _, parsed := range e.ensureSourcePageResources() {
		if parsedHasResource(parsed, id, "") {
			return true
		}
	}
	return false
}

// editorResourceFilePath 将资源引用路径规范化为包内路径，与Reader.ResPath保持一致
// 入参: loc 资源引用路径
// 返回: string 规范化包内路径，无效时返回空字符串
func (e *Editor) editorResourceFilePath(loc string) string {
	loc = strings.TrimSpace(strings.ReplaceAll(loc, "\\", "/"))
	if loc == "" {
		return ""
	}
	if strings.HasPrefix(loc, "/") {
		clean := cleanPackagePath(loc)
		if clean == "." {
			return ""
		}
		return clean
	}
	if e.source != nil && e.source.reader != nil {
		clean := cleanPackagePath(e.source.reader.ResPath(loc))
		if clean == "." {
			return ""
		}
		return clean
	}
	dir := strings.TrimPrefix(strings.ReplaceAll(e.packageDirectory(), "\\", "/"), "/")
	clean := cleanPackagePath(path.Join(dir, path.Clean(loc)))
	if clean == "." {
		return ""
	}
	return clean
}

// hasRetainedResourceFile 判断资源路径是否指向目标快照中已保留的未落盘文件或源包文件
// 入参: loc 资源引用路径, existingFiles 已保留的未落盘资源规范化路径集合
// 返回: bool 目标文件是否可达
func (e *Editor) hasRetainedResourceFile(loc string, existingFiles map[string]bool) bool {
	resolved := e.editorResourceFilePath(loc)
	if resolved == "" {
		return false
	}
	if existingFiles[resolved] {
		return true
	}
	if clean := cleanPackagePath(loc); clean != "" && clean != "." && existingFiles[clean] {
		return true
	}
	return e.source != nil && e.source.reader != nil && e.source.reader.hasPackageFile(resolved)
}

// canRetainResourceAcrossSnapshots 判断待注册会话资源能否脱离原包快照安全迁移到目标状态
// 入参: resource 待迁移资源, existing 目标状态中已有的规范化资源标识集合, existingFiles 目标状态中已有的未落盘资源路径集合
// 返回: bool 是否可安全保留
func (e *Editor) canRetainResourceAcrossSnapshots(resource editorResource, existing, existingFiles map[string]bool) bool {
	switch {
	case resource.font != nil:
		return !resource.upgradedSource && (resource.font.FontFile == "" || len(resource.data) != 0)
	case resource.image != nil:
		if len(resource.data) != 0 {
			return true
		}
		return e.hasRetainedResourceFile(resource.image.MediaFile, existingFiles)
	case resource.space != nil:
		if resource.space.Profile == "" || len(resource.data) != 0 {
			return true
		}
		return e.hasRetainedResourceFile(resource.space.Profile, existingFiles)
	case resource.draw != nil || resource.composite != "":
		if len(resource.data) == 0 || resource.drawSource != "" {
			return false
		}
		selfKey := editorResourceID(resource.id())
		for _, ref := range resource.references {
			refKey := editorResourceID(ref)
			if refKey == "" || refKey == selfKey {
				continue
			}
			if !existing[refKey] && !e.hasSourceResource(ref) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// captureTailResources 捕获基础前缀之后的尾部会话资源及关联缓存，合并历史提升标识
// 入参: baseLen 基础资源前缀长度, prev 既往捕获的尾部资源快照
// 返回: editorTailResources 合并后的尾部资源快照
func (e *Editor) captureTailResources(baseLen int, prev editorTailResources) editorTailResources {
	if baseLen < 0 {
		baseLen = 0
	}
	tail := editorTailResources{
		promotedIDs: maps.Clone(prev.promotedIDs),
		maxID:       max(prev.maxID, e.maxID),
	}
	if baseLen >= len(e.resources) {
		return tail
	}
	tail.resources = slices.Clone(e.resources[baseLen:])
	ids := make(map[string]bool, len(tail.resources))
	for _, resource := range tail.resources {
		if key := editorResourceID(resource.id()); key != "" {
			ids[key] = true
		}
	}
	for _, id := range e.promoted {
		if key := editorResourceID(id); key != "" && ids[key] {
			if tail.promotedIDs == nil {
				tail.promotedIDs = make(map[string]bool)
			}
			tail.promotedIDs[key] = true
		}
	}
	for id, font := range e.fonts {
		if ids[editorResourceID(id)] {
			if tail.fonts == nil {
				tail.fonts = make(map[string]*FontResource)
			}
			tail.fonts[id] = font
		}
	}
	for id, size := range e.images {
		if ids[editorResourceID(id)] {
			if tail.images == nil {
				tail.images = make(map[string]image.Point)
			}
			tail.images[id] = size
		}
	}
	for rk, id := range e.resourceID {
		if ids[editorResourceID(id)] {
			if tail.resourceID == nil {
				tail.resourceID = make(map[editorResourceKey]string)
			}
			tail.resourceID[rk] = id
		}
	}
	if key := editorResourceID(e.fontRegistration.id); key != "" && ids[key] {
		tail.fontRegistration = e.fontRegistration
		tail.fontBackend = e.backends.FontResources
	}
	return tail
}

// restoreTailResources 将目标快照先前捕获的尾部资源及关联缓存按标识合并回编辑器
// 入参: tail 目标快照的尾部资源快照
func (e *Editor) restoreTailResources(tail editorTailResources) {
	if tail.maxID > e.maxID {
		e.maxID = tail.maxID
	}
	if len(tail.resources) == 0 {
		return
	}
	existing, _ := collectExistingResources(e.resources)
	existingTemplates := make(map[string]bool)
	for _, resource := range e.resources {
		if tpl, ok := parseOwnedTemplateResource(resource); ok {
			existingTemplates[editorResourceID(tpl.ID)] = true
		}
	}
	restored := make(map[string]bool)
	for _, resource := range tail.resources {
		if id := resource.id(); id != "" {
			key := editorResourceID(id)
			if key == "" || existing[key] || e.hasSourceResource(id) {
				continue
			}
			e.resources = append(e.resources, resource)
			existing[key] = true
			restored[key] = true
			continue
		}
		if tpl, ok := parseOwnedTemplateResource(resource); ok {
			key := editorResourceID(tpl.ID)
			if key == "" || existingTemplates[key] {
				continue
			}
			e.resources = append(e.resources, resource)
			existingTemplates[key] = true
		}
	}
	if len(restored) == 0 {
		return
	}
	for id, font := range tail.fonts {
		if restored[editorResourceID(id)] {
			if e.fonts == nil {
				e.fonts = make(map[string]*FontResource)
			}
			if _, exists := e.fonts[id]; !exists {
				e.fonts[id] = font
			}
		}
	}
	for id, size := range tail.images {
		if restored[editorResourceID(id)] {
			if e.images == nil {
				e.images = make(map[string]image.Point)
			}
			if _, exists := e.images[id]; !exists {
				e.images[id] = size
			}
		}
	}
	for rk, id := range tail.resourceID {
		if restored[editorResourceID(id)] {
			if e.resourceID == nil {
				e.resourceID = make(map[editorResourceKey]string)
			}
			if _, exists := e.resourceID[rk]; !exists {
				e.resourceID[rk] = id
			}
		}
	}
	if key := editorResourceID(tail.fontRegistration.id); key != "" && restored[key] && e.fontRegistration.id == "" && sameBackend(e.backends.FontResources, tail.fontBackend) {
		e.fontRegistration = tail.fontRegistration
	}
}

// filterTailResourcesAcrossSnapshots 切换源快照后按目标快照可达性过滤尾部新增会话资源并清理失效缓存
// 入参: baseLen 基础资源前缀长度, extraPromoted 可选的附加提升资源规范化标识集合
func (e *Editor) filterTailResourcesAcrossSnapshots(baseLen int, extraPromoted ...map[string]bool) {
	if baseLen < 0 {
		baseLen = 0
	}
	prefixLen := min(baseLen, len(e.resources))
	existing, existingFiles := collectExistingResources(e.resources[:prefixLen])
	var promoted map[string]bool
	if len(e.promoted) != 0 {
		for cacheKey, id := range e.promoted {
			key := editorResourceID(id)
			if key != "" && existing[key] {
				continue
			}
			if key != "" {
				if promoted == nil {
					promoted = make(map[string]bool, len(e.promoted))
				}
				promoted[key] = true
			}
			delete(e.promoted, cacheKey)
		}
	}
	for _, extra := range extraPromoted {
		for key, ok := range extra {
			if ok && key != "" {
				if promoted == nil {
					promoted = make(map[string]bool, len(extra))
				}
				promoted[key] = true
			}
		}
	}
	if baseLen >= len(e.resources) {
		return
	}
	var kept []editorResource
	var dropped map[string]bool
	for i := baseLen; i < len(e.resources); i++ {
		resource := e.resources[i]
		id := resource.id()
		key := editorResourceID(id)
		if key != "" && !existing[key] && !promoted[key] && !e.hasSourceResource(id) && e.canRetainResourceAcrossSnapshots(resource, existing, existingFiles) {
			existing[key] = true
			recordExistingResourceFile(existingFiles, resource)
			if kept != nil {
				kept = append(kept, resource)
			}
			continue
		}
		if kept == nil {
			kept = make([]editorResource, 0, len(e.resources)-1)
			kept = append(kept, e.resources[:i]...)
		}
		if key != "" {
			if dropped == nil {
				dropped = make(map[string]bool)
			}
			dropped[key] = true
		}
	}
	if kept == nil {
		return
	}
	e.resources = kept
	for id := range e.fonts {
		if key := editorResourceID(id); dropped[key] && !existing[key] {
			delete(e.fonts, id)
		}
	}
	for id := range e.images {
		if key := editorResourceID(id); dropped[key] && !existing[key] {
			delete(e.images, id)
		}
	}
	for rk, id := range e.resourceID {
		if key := editorResourceID(id); dropped[key] && !existing[key] {
			delete(e.resourceID, rk)
		}
	}
	if key := editorResourceID(e.fontRegistration.id); key != "" && dropped[key] && !existing[key] {
		e.fontRegistration = editorFontRegistration{}
	}
}

// pinResource 标记调用方显式注册的资源，避免历史回收销毁调用方持有的资源标识
// 入参: id 资源标识
func (e *Editor) pinResource(id string) {
	if id == "" {
		return
	}
	for i := len(e.resources) - 1; i >= 0; i-- {
		if sameResourceID(e.resources[i].id(), id) {
			e.resources[i].pinned = true
			return
		}
	}
}

// retainDocumentResources 保留同一资源视图中后续注册的资源，仅在同一字体缓存视图内沿用字体缓存
// 入参: source 当前文档状态
func (e *Editor) retainDocumentResources(source *Editor) {
	if !e.sameResourceView(source) {
		return
	}
	if e.sameFontCacheView(source) {
		prevLen := len(e.resources)
		if len(source.resources) >= prevLen && (prevLen == 0 || sameResourceID(source.resources[prevLen-1].id(), e.resources[prevLen-1].id())) {
			if len(source.resources) > prevLen {
				added := source.resources[prevLen:]
				e.resources = append(e.resources, added...)
				if len(source.pendingFonts) != 0 {
					for _, resource := range added {
						if resource.font == nil {
							continue
						}
						if resource.upgradedSource && source.pendingFonts[""] {
							if e.pendingFonts == nil {
								e.pendingFonts = make(map[string]bool)
							}
							e.pendingFonts[""] = true
						}
						if key := editorResourceID(resource.font.ID); key != "" && source.pendingFonts[key] {
							if e.pendingFonts == nil {
								e.pendingFonts = make(map[string]bool)
							}
							e.pendingFonts[key] = true
						}
					}
				}
			}
		} else {
			existing := make(map[string]bool, len(e.resources))
			for _, res := range e.resources {
				if key := editorResourceID(res.id()); key != "" {
					existing[key] = true
				}
			}
			for _, resource := range source.resources {
				key := editorResourceID(resource.id())
				if key == "" || existing[key] {
					continue
				}
				e.resources = append(e.resources, resource)
				existing[key] = true
				if resource.font != nil && len(source.pendingFonts) != 0 {
					if resource.upgradedSource && source.pendingFonts[""] {
						if e.pendingFonts == nil {
							e.pendingFonts = make(map[string]bool)
						}
						e.pendingFonts[""] = true
					}
					if source.pendingFonts[key] {
						if e.pendingFonts == nil {
							e.pendingFonts = make(map[string]bool)
						}
						e.pendingFonts[key] = true
					}
				}
			}
		}
		maps.Copy(e.fonts, source.fonts)
		maps.Copy(e.images, source.images)
		maps.Copy(e.resourceID, source.resourceID)
		maps.Copy(e.promoted, source.promoted)
		if sameBackend(e.backends.FontResources, source.backends.FontResources) {
			e.fontRegistration = source.fontRegistration
		}
		e.maxID = max(e.maxID, source.maxID)
		e.fontRenderer = source.fontRenderer
		if source.fontMetrics == nil {
			e.fontMetrics = make(map[string]FontMetrics)
		} else {
			e.fontMetrics = maps.Clone(source.fontMetrics)
		}
		e.resetRichTextCaches()
		return
	}
	baseMaxID := e.maxID
	existing, existingFiles := collectExistingResources(e.resources)
	var promoted map[string]bool
	if len(source.promoted) != 0 {
		promoted = make(map[string]bool, len(source.promoted))
		for _, id := range source.promoted {
			if key := editorResourceID(id); key != "" {
				promoted[key] = true
			}
		}
	}
	added := make(map[string]bool)
	for _, resource := range source.resources {
		id := resource.id()
		key := editorResourceID(id)
		if key == "" || existing[key] || promoted[key] || e.hasSourceResource(id) {
			continue
		}
		num, err := strconv.ParseUint(key, 10, 64)
		if err != nil || num <= baseMaxID || !e.canRetainResourceAcrossSnapshots(resource, existing, existingFiles) {
			continue
		}
		e.resources = append(e.resources, resource)
		existing[key] = true
		recordExistingResourceFile(existingFiles, resource)
		added[id] = true
		if resource.font != nil && source.pendingFonts[key] {
			if e.pendingFonts == nil {
				e.pendingFonts = make(map[string]bool)
			}
			e.pendingFonts[key] = true
		}
	}
	for id, font := range source.fonts {
		if added[id] {
			if e.fonts == nil {
				e.fonts = make(map[string]*FontResource)
			}
			e.fonts[id] = font
		}
	}
	for id, size := range source.images {
		if added[id] {
			if e.images == nil {
				e.images = make(map[string]image.Point)
			}
			e.images[id] = size
		}
	}
	regConflicted := false
	for key, id := range source.resourceID {
		if added[id] {
			if e.resourceID == nil {
				e.resourceID = make(map[editorResourceKey]string)
			}
			if existingID, exists := e.resourceID[key]; !exists {
				e.resourceID[key] = id
			} else if existingID != id && id == source.fontRegistration.id {
				regConflicted = true
			}
		}
	}
	if !regConflicted && added[source.fontRegistration.id] && sameBackend(e.backends.FontResources, source.backends.FontResources) {
		e.fontRegistration = source.fontRegistration
	}
	e.maxID = max(e.maxID, source.maxID)
}

// recordTransaction 记录事务快照，单页对象事务仅存按页增量，结构级事务保留完整快照
// 入参: before 修改前的文档状态, changes 可选的事务变化范围
func (e *Editor) recordTransaction(before Editor, changes ...EditorChanges) {
	scope := EditorChanges{All: true, FontsChanged: true, FontsOverwritten: true}
	if len(changes) != 0 {
		scope = changes[0]
	}
	e.recordTransactionConsumed(before, scope, nil)
}

// recordTransactionConsumed 记录事务快照并补齐事务内消费的待消费字体列表
// 入参: before 修改前的文档状态, scope 事务变化范围, extraConsumed 事务内累积消费的字体规范键
func (e *Editor) recordTransactionConsumed(before Editor, scope EditorChanges, extraConsumed []string) {
	if e.historyLimit > 0 && len(e.history) == 0 && len(e.historyBaseRefs) == 0 && len(before.resources) != 0 {
		e.historyBaseRefs = before.referencedEditorResources()
	}
	change := e.recordChangeScope(scope)
	if e.sameDocument(&before) && (len(before.pendingFonts) != 0 || len(extraConsumed) != 0) {
		appendConsumed := func(key string) {
			if e.pendingFonts[key] {
				return
			}
			if e.transactionConsumed != nil && !slices.Contains(*e.transactionConsumed, key) {
				*e.transactionConsumed = append(*e.transactionConsumed, key)
			}
			if change != nil && !slices.Contains(change.consumedFonts, key) {
				change.consumedFonts = append(change.consumedFonts, key)
			}
		}
		for key := range before.pendingFonts {
			appendConsumed(key)
		}
		for _, key := range extraConsumed {
			appendConsumed(key)
		}
	}
	if change != nil {
		if e.canRecordPageDelta(&before, scope) {
			indexes := slices.Clone(scope.Pages)
			beforePages, afterPages := make([]PageContent, len(indexes)), make([]PageContent, len(indexes))
			for i, index := range indexes {
				page := before.cowPageAt(index, e.pages)
				if isUnloadedSourcePagePtr(&page) && e.source != nil {
					if src := e.source.page(page.ID); src != nil && src.original != nil {
						page = editorSourceInitialPage(src)
					}
				}
				beforePages[i], afterPages[i] = page, e.pages[index]
			}
			before.pageCOW.release()
			var beforeOrigins, afterOrigins []editorOriginChange
			if before.originsVer != e.originsVer || len(before.origins) != len(e.origins) {
				beforeOrigins, afterOrigins = diffEditorOrigins(before.origins, e.origins)
			}
			beforeMatSeq, afterMatSeq := before.pendingMatSeq, e.pendingMatSeq
			change.undo = func(e *Editor) {
				e.applyPageDelta(indexes, beforePages, beforeOrigins, beforeMatSeq)
			}
			change.redo = func(e *Editor) {
				e.applyPageDelta(indexes, afterPages, afterOrigins, afterMatSeq)
			}
			return
		}
		if !scope.All && len(scope.Pages) != 0 && before.cowLen() == len(e.pages) && e.sameDocument(&before) {
			indexes := slices.Clone(scope.Pages)
			beforePages, afterPages := make([]PageContent, len(indexes)), make([]PageContent, len(indexes))
			for i, index := range indexes {
				page := before.cowPageAt(index, e.pages)
				if isUnloadedSourcePagePtr(&page) && e.source != nil {
					if src := e.source.page(page.ID); src != nil && src.original != nil {
						page = editorSourceInitialPage(src)
					}
				}
				beforePages[i], afterPages[i] = page, e.pages[index]
			}
			before.pageCOW.release()
			before.pageCOW = editorPageCOW{}
			after := e.transactionStateSharedSource()
			before.pages, after.pages, before.history, after.history, before.previewPages, after.previewPages = nil, nil, nil, nil, nil, nil
			before.encryption, before.encHold, after.encryption, after.encHold, before.xmlRefCache, after.xmlRefCache = nil, nil, nil, nil, nil, nil
			before.objectIndices, before.nameCache, before.richIndex, before.tableIndex, before.barcodeIndex, before.fontRenderer = nil, nil, nil, nil, nil, nil
			after.objectIndices, after.nameCache, after.richIndex, after.tableIndex, after.barcodeIndex, after.fontRenderer = nil, nil, nil, nil, nil, nil
			before.resetFontByID()
			before.resetCompositeByID()
			before.clearPrecollectedFontUsage()
			after.clearPrecollectedFontUsage()
			beforeState, afterState := &before, &after
			change.undo = func(e *Editor) {
				afterState.retainDocumentResources(e)
				e.restorePageTransaction(*beforeState, indexes, beforePages)
			}
			change.redo = func(e *Editor) {
				beforeState.retainDocumentResources(e)
				e.restorePageTransaction(*afterState, indexes, afterPages)
			}
			change.pruneResources = func(dead map[string]bool) {
				pruneEditorStateResources(beforeState, dead)
				pruneEditorStateResources(afterState, dead)
			}
			return
		}
		e.ensurePageCOW()
		after := e.transactionStateSharedSource()
		after.pages = nil
		after.pageCOW = e.pageCOW.clone()
		before.history, after.history, before.previewPages, after.previewPages = nil, nil, nil, nil
		before.encryption, before.encHold, after.encryption, after.encHold, before.xmlRefCache, after.xmlRefCache = nil, nil, nil, nil, nil, nil
		before.objectIndices, before.nameCache, before.richIndex, before.tableIndex, before.barcodeIndex, before.fontRenderer = nil, nil, nil, nil, nil, nil
		after.objectIndices, after.nameCache, after.richIndex, after.tableIndex, after.barcodeIndex, after.fontRenderer = nil, nil, nil, nil, nil, nil
		before.resetFontByID()
		before.resetCompositeByID()
		before.clearPrecollectedFontUsage()
		after.clearPrecollectedFontUsage()
		beforeState, afterState := &before, &after
		change.undo = func(e *Editor) {
			afterState.retainDocumentResources(e)
			e.restoreTransaction(*beforeState)
		}
		change.redo = func(e *Editor) {
			beforeState.retainDocumentResources(e)
			e.restoreTransaction(*afterState)
		}
		change.pruneResources = func(dead map[string]bool) {
			pruneEditorStateResources(beforeState, dead)
			pruneEditorStateResources(afterState, dead)
		}
		change.release = func() {
			beforeState.pageCOW.release()
			beforeState.pageCOW = editorPageCOW{}
			afterState.pageCOW.release()
			afterState.pageCOW = editorPageCOW{}
		}
		return
	}
	before.pageCOW.release()
}

// restorePageTransaction 仅替换事务涉及的页面，复用当前独占页面表与共享原始页面缓存
// 入参: state 文档状态, indexes 受影响页码, pages 对应页面快照
func (e *Editor) restorePageTransaction(state Editor, indexes []int, pages []PageContent) {
	for i, index := range indexes {
		e.cowPreparePage(index)
		e.pages[index] = pages[i]
	}
	livePages, liveCOW := e.pages, e.pageCOW
	state = state.transactionStateSharedSource()
	state.pages = livePages
	state.pageCOW = liveCOW
	e.restoreTransactionState(state)
}

// canRecordPageDelta 判断事务是否仅影响局部页面及对象原文，可采用按页增量快照
// 入参: before 修改前的文档状态, scope 事务影响范围
// 返回: bool 是否允许记录按页增量快照
func (e *Editor) canRecordPageDelta(before *Editor, scope EditorChanges) bool {
	if scope.All || len(scope.Pages) == 0 || before.cowLen() != len(e.pages) || !e.sameFontCacheView(before) {
		return false
	}
	for _, index := range scope.Pages {
		if index < 0 || index >= len(e.pages) || before.cowPageAt(index, e.pages).ID != e.pages[index].ID {
			return false
		}
	}
	if !sameEditorSourceMeta(before.source, e.source) || !docInfoEqual(before.Info, e.Info) {
		return false
	}
	if !maps.Equal(before.removedPages, e.removedPages) || !sameStructureRemaps(before.structureRemaps, e.structureRemaps) {
		return false
	}
	if !bytes.Equal(before.outlines, e.outlines) || !samePDFDestinations(before.pdfDestinations, e.pdfDestinations) || len(before.optimizedImages) != len(e.optimizedImages) {
		return false
	}
	if !maps.Equal(before.docTokens, e.docTokens) || !maps.Equal(before.verTokens, e.verTokens) {
		return false
	}
	return len(before.resources) <= len(e.resources)
}

// applyPageDelta 应用按页增量快照，仅替换变动页面和变动的原文映射键
// 入参: indexes 变动页索引列表, pages 对应页面快照列表, origins 变动对象来源映射记录, snapSeq 快照序列号
func (e *Editor) applyPageDelta(indexes []int, pages []PageContent, origins []editorOriginChange, snapSeq uint64) {
	ps := e.pendingState
	for i, index := range indexes {
		page := pages[i]
		if ps != nil && ps.seq > snapSeq && ps.readySeq[page.ID] > snapSeq {
			if initPage, ok := ps.initialPages[page.ID]; ok {
				page = copyEditorPage(initPage)
			}
		}
		if isUnloadedSourcePagePtr(&page) && e.source != nil {
			if src := e.source.page(page.ID); src != nil && src.original != nil {
				page = editorSourceInitialPage(src)
			}
		}
		wasUnloaded := isUnloadedSourcePagePtr(&e.pages[index])
		e.cowPreparePage(index)
		e.pages[index] = page
		if wasUnloaded != isUnloadedSourcePagePtr(&e.pages[index]) {
			e.markPageLoadedDirty(index)
		}
	}
	if ps != nil {
		e.pendingMatSeq = ps.seq
	}
	if len(origins) != 0 {
		e.ensureMutableOrigins()
		for _, item := range origins {
			if item.existed {
				e.origins[item.id] = item.value
			} else {
				delete(e.origins, item.id)
			}
		}
	}
}

// rollbackLoadedSourcePages 回滚失败事务期间惰性加载进共享缓存的原始页面与对象映射
func (e *Editor) rollbackLoadedSourcePages() {
	if e.source == nil || len(e.source.loadedPages) == 0 {
		return
	}
	for pageID, hintIdx := range e.source.loadedPages {
		idx := -1
		if hintIdx >= 0 && hintIdx < len(e.pages) && e.pages[hintIdx].ID == pageID {
			idx = hintIdx
		} else {
			for i := range e.pages {
				if e.pages[i].ID == pageID {
					idx = i
					break
				}
			}
		}
		if idx < 0 || !isUnloadedSourcePagePtr(&e.pages[idx]) {
			continue
		}
		e.markPageLoadedDirty(idx)
		src := e.source.page(pageID)
		if src == nil || src.original == nil {
			delete(e.source.loadedPages, pageID)
			continue
		}
		if base := e.source.basePages[pageID]; base != nil && base.original == nil {
			e.source.setPage(pageID, base)
		} else {
			e.source.setPage(pageID, &editorSourcePage{ref: src.ref})
		}
		delete(e.source.loadedPages, pageID)
		for id := range src.nodes {
			if cur := e.source.origins[id]; cur != nil && cur.page == src {
				delete(e.source.origins, id)
			}
		}
		for id, mappedPageID := range e.source.objectPage {
			if mappedPageID == pageID {
				delete(e.source.objectPage, id)
			}
		}
	}
}

// syncLoadedSourcePages 将恢复快照中的未加载空壳页与已加载的共享原始页面缓存对齐
func (e *Editor) syncLoadedSourcePages() {
	if e.source == nil || len(e.source.loadedPages) == 0 {
		return
	}
	for pageID, hintIdx := range e.source.loadedPages {
		src := e.source.page(pageID)
		if src == nil || src.original == nil {
			continue
		}
		idx := -1
		if hintIdx >= 0 && hintIdx < len(e.pages) && e.pages[hintIdx].ID == pageID {
			idx = hintIdx
		} else {
			for i := range e.pages {
				if e.pages[i].ID == pageID {
					idx = i
					break
				}
			}
		}
		if idx >= 0 && isUnloadedSourcePagePtr(&e.pages[idx]) {
			e.cowPreparePage(idx)
			e.pages[idx] = editorSourceInitialPage(src)
			e.markPageLoadedDirty(idx)
		}
	}
}

// transactionFontDiff 核验事务前后是否发生文档级字体声明或变更页PageRes变化，并区分纯新增与覆写
// 入参: before 事务前编辑器快照, scope 事务变更范围
// 返回: changed 是否发生字体声明变化, overwritten 是否覆写、替换或移除已有字体
func (e *Editor) transactionFontDiff(before *Editor, scope EditorChanges) (changed, overwritten bool) {
	if !e.sameDocument(before) || !sameEditorSourceFonts(before.source, e.source) {
		return true, true
	}
	resChanged, resOverwritten := diffEditorFontResources(before.resources, e.resources, before.source)
	if resOverwritten {
		return true, true
	}
	if resChanged {
		changed = true
	}
	if !maps.Equal(before.fonts, e.fonts) {
		changed = true
		for id, bf := range before.fonts {
			if ef, ok := e.fonts[id]; !ok || ef != bf {
				return true, true
			}
		}
	}
	checkPageRes := func(bp, ep *PageContent) bool {
		if isUnloadedSourcePagePtr(bp) && e.source != nil {
			if src := e.source.page(bp.ID); src != nil && src.original != nil {
				v := editorSourceInitialPage(src)
				bp = &v
			}
		}
		if isUnloadedSourcePagePtr(ep) && before.source != nil {
			if src := before.source.page(ep.ID); src != nil && src.original != nil {
				v := editorSourceInitialPage(src)
				ep = &v
			}
		}
		return !slices.Equal(bp.PageRes, ep.PageRes) || !slices.Equal(bp.pageResources, ep.pageResources)
	}
	beforeLen := before.cowLen()
	if !scope.All {
		if beforeLen != len(e.pages) {
			return true, true
		}
		for _, index := range scope.Pages {
			if index < 0 || index >= len(e.pages) {
				return true, true
			}
			bp := before.cowPageAt(index, e.pages)
			if checkPageRes(&bp, &e.pages[index]) {
				return true, true
			}
		}
		return changed, false
	}
	if beforeLen == len(e.pages) {
		sameOrder := true
		for i := range e.pages {
			bp := before.cowPageAt(i, e.pages)
			if bp.ID != e.pages[i].ID {
				sameOrder = false
				break
			}
			if checkPageRes(&bp, &e.pages[i]) {
				return true, true
			}
		}
		if sameOrder {
			return changed, false
		}
	}
	afterByID := make(map[string]PageContent, len(e.pages))
	for _, p := range e.pages {
		afterByID[p.ID] = p
	}
	beforeByID := make(map[string]PageContent, beforeLen)
	for i := range beforeLen {
		p := before.cowPageAt(i, e.pages)
		beforeByID[p.ID] = p
		if np, ok := afterByID[p.ID]; !ok {
			if !before.pageContentNoLocalRes(p) {
				return true, true
			}
		} else if checkPageRes(&p, &np) {
			return true, true
		}
	}
	for i, p := range e.pages {
		if _, ok := beforeByID[p.ID]; !ok && !e.pageNoLocalRes(i) {
			return true, true
		}
	}
	return changed, false
}

// markFontChange 标记新增或升级字体声明，同步刷新最近变更、当前事务及待消费跟踪集合
// 入参: id 字体资源标识, upgraded 是否为升级同源旧字体
func (e *Editor) markFontChange(id string, upgraded bool) {
	if e.materializingPending {
		return
	}
	e.changes.FontsChanged = true
	if upgraded {
		e.changes.FontsOverwritten = true
	}
	if e.transactionChanges != nil {
		e.transactionChanges.FontsChanged = true
		if upgraded {
			e.transactionChanges.FontsOverwritten = true
		}
	}
	if e.pendingFonts == nil {
		e.pendingFonts = make(map[string]bool)
	}
	if upgraded {
		e.pendingFonts[""] = true
		return
	}
	if key := editorResourceID(id); key != "" {
		e.pendingFonts[key] = true
	}
}

// consumePendingFonts 检查受影响页面是否首次引用待消费字体，命中后移出集合并返回被消费键列表
// 入参: scope 变更范围
// 返回: []string 本次消费的字体规范键
func (e *Editor) consumePendingFonts(scope EditorChanges) []string {
	if len(e.pendingFonts) == 0 {
		return nil
	}
	var consumed []string
	if e.pendingFonts[""] {
		delete(e.pendingFonts, "")
		consumed = append(consumed, "")
	}
	if len(e.pendingFonts) == 0 {
		return consumed
	}
	mark := func(fontID string) {
		if fontID == "" {
			return
		}
		key := editorResourceID(fontID)
		if key == "" {
			key = fontID
		}
		if e.pendingFonts[key] {
			delete(e.pendingFonts, key)
			consumed = append(consumed, key)
		}
	}
	var scanObject func(obj GraphicObject)
	var scanClips func(clips *Clips)
	var scanPattern func(fill *FillColor)
	scanClips = func(clips *Clips) {
		if clips == nil || len(e.pendingFonts) == 0 {
			return
		}
		for _, clip := range clips.Clip {
			for _, area := range clip.Area {
				for _, text := range area.Text {
					mark(text.Font)
					scanClips(text.Clips)
				}
			}
		}
	}
	scanPattern = func(fill *FillColor) {
		if fill == nil || fill.Pattern == nil || len(e.pendingFonts) == 0 {
			return
		}
		for obj := range fill.Pattern.CellContent.objects() {
			scanObject(obj)
		}
	}
	scanObject = func(obj GraphicObject) {
		if len(e.pendingFonts) == 0 {
			return
		}
		switch obj.Type {
		case "TextObject":
			if obj.TextObject != nil {
				mark(obj.TextObject.Font)
				scanClips(obj.TextObject.Clips)
				scanPattern(obj.TextObject.FillColor)
				scanPattern((*FillColor)(obj.TextObject.StrokeColor))
			}
		case "PathObject":
			if obj.PathObject != nil {
				scanClips(obj.PathObject.Clips)
				scanPattern(obj.PathObject.FillColor)
				scanPattern((*FillColor)(obj.PathObject.StrokeColor))
			}
		case "ImageObject":
			if obj.ImageObject != nil {
				scanClips(obj.ImageObject.Clips)
				if obj.ImageObject.Border != nil {
					scanPattern((*FillColor)(obj.ImageObject.Border.BorderColor))
				}
			}
		case "CompositeObject":
			if obj.CompositeObject != nil {
				scanClips(obj.CompositeObject.Clips)
			}
		}
	}
	var scanBlocks func(blocks []PageBlock)
	scanBlocks = func(blocks []PageBlock) {
		for _, block := range blocks {
			if len(e.pendingFonts) == 0 {
				return
			}
			for _, obj := range block.Objects {
				scanObject(obj)
			}
			for i := range block.TextObject {
				scanObject(GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i]})
			}
			for i := range block.PathObject {
				scanObject(GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i]})
			}
			for i := range block.ImageObject {
				scanObject(GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i]})
			}
			for i := range block.CompositeObject {
				scanObject(GraphicObject{Type: "CompositeObject", CompositeObject: &block.CompositeObject[i]})
			}
			scanBlocks(block.PageBlock)
		}
	}
	scanPage := func(index int) {
		if index < 0 || index >= len(e.pages) || len(e.pendingFonts) == 0 {
			return
		}
		page := &e.pages[index]
		if isUnloadedSourcePagePtr(page) {
			return
		}
		for _, layer := range page.Content.Layer {
			for _, obj := range layer.Objects {
				scanObject(obj)
			}
			for i := range layer.TextObject {
				scanObject(GraphicObject{Type: "TextObject", TextObject: &layer.TextObject[i]})
			}
			for i := range layer.PathObject {
				scanObject(GraphicObject{Type: "PathObject", PathObject: &layer.PathObject[i]})
			}
			for i := range layer.ImageObject {
				scanObject(GraphicObject{Type: "ImageObject", ImageObject: &layer.ImageObject[i]})
			}
			for i := range layer.CompositeObject {
				scanObject(GraphicObject{Type: "CompositeObject", CompositeObject: &layer.CompositeObject[i]})
			}
			scanBlocks(layer.PageBlock)
		}
	}
	if scope.All {
		for index := range e.pages {
			scanPage(index)
		}
	} else {
		for _, index := range scope.Pages {
			scanPage(index)
		}
	}
	return consumed
}

// recordChange 分配修订标识并为已完成的有效修改预留记录
// 入参: pages 受影响页码，省略表示全局变化
// 返回: *editorChange 记录，未启用历史时为nil
func (e *Editor) recordChange(pages ...int) *editorChange {
	return e.recordChangeScope(EditorChanges{All: len(pages) == 0, Pages: slices.Clone(pages)})
}

// recordChangeScope 分配修订并记录变更范围，事务中同步合并
// 入参: scope 变更范围
// 返回: *editorChange 可补充回放操作的记录
func (e *Editor) recordChangeScope(scope EditorChanges) *editorChange {
	if e.materializingPending {
		e.invalidatePreviewPages(scope)
		e.objectIndices = nil
		return nil
	}
	if scope.FontsOverwritten {
		scope.FontsChanged = true
	}
	consumed := e.consumePendingFonts(scope)
	if len(consumed) != 0 {
		scope.FontsChanged = true
		if slices.Contains(consumed, "") {
			scope.FontsOverwritten = true
		}
		if e.transactionConsumed != nil {
			*e.transactionConsumed = append(*e.transactionConsumed, consumed...)
		}
	}
	e.invalidatePreviewPages(scope)
	e.objectIndices = nil
	e.changes = scope
	if e.transactionChanges != nil {
		e.transactionChanges.merge(scope)
	}
	e.serial++
	change := editorChange{before: e.revision, after: e.serial, changes: scope, consumedFonts: consumed}
	e.revision = e.serial
	if e.historyLimit == 0 {
		if e.transactionChanges == nil {
			e.invalidatePageRefCache(scope, e.revision)
		}
		return nil
	}
	var dropped []string
	if e.historyIndex < len(e.history) {
		for i := e.historyIndex; i < len(e.history); i++ {
			dropped = append(dropped, e.history[i].afterRefs...)
			if e.history[i].release != nil {
				e.history[i].release()
			}
		}
	}
	clear(e.history[e.historyIndex:])
	e.history = e.history[:e.historyIndex]
	if len(e.history) == e.historyLimit {
		dropped = append(dropped, e.historyBaseRefs...)
		e.historyBaseRefs = e.history[0].afterRefs
		if e.history[0].release != nil {
			e.history[0].release()
		}
		copy(e.history, e.history[1:])
		e.history[len(e.history)-1] = editorChange{}
		e.history = e.history[:len(e.history)-1]
	}
	change.afterRefs = e.referencedEditorResourcesTracked(scope, change.before, true)
	e.history = append(e.history, change)
	e.historyIndex = len(e.history)
	if len(dropped) != 0 {
		e.gcDroppedHistoryResources(dropped, change.afterRefs, true)
	}
	return &e.history[e.historyIndex-1]
}

// pageRefTracker 获取或按需创建当前编辑器的按页资源引用增量缓存
// 入参: create 未命中时是否创建并登记弱引用清理
// 返回: *editorPageRefTracker 按页资源追踪器
func (e *Editor) pageRefTracker(create bool) *editorPageRefTracker {
	if e == nil {
		return nil
	}
	wp := weak.Make(e)
	editorPageRefMu.Lock()
	tracker := editorPageRefTable[wp]
	if tracker == nil && create {
		tracker = &editorPageRefTracker{}
		editorPageRefTable[wp] = tracker
		runtime.AddCleanup(e, removeEditorPageRefTracker, wp)
	}
	editorPageRefMu.Unlock()
	return tracker
}

// invalidatePageRefCache 按变更范围标记增量资源追踪器的脏页或触发全量重建
// 入参: scope 本次变更范围, revision 变更后的修订标识
func (e *Editor) invalidatePageRefCache(scope EditorChanges, revision uint64) {
	tracker := e.pageRefTracker(false)
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if !tracker.valid {
		return
	}
	if scope.All || len(e.pages) != len(tracker.pageIDs) {
		tracker.fullInvalid = true
		tracker.dirtyPages = nil
		tracker.lastRevision = revision
		return
	}
	if tracker.dirtyPages == nil {
		tracker.dirtyPages = make(map[int]bool, len(scope.Pages))
	}
	for _, idx := range scope.Pages {
		if idx < 0 || idx >= len(e.pages) {
			tracker.fullInvalid = true
			tracker.dirtyPages = nil
			tracker.lastRevision = revision
			return
		}
		tracker.dirtyPages[idx] = true
	}
	tracker.lastRevision = revision
}

// markPageLoadedDirty 推进页面加载态纪元并在增量资源追踪器中精准登记受影响单页
// 入参: index 加载态发生变化的零基页码
func (e *Editor) markPageLoadedDirty(index int) {
	prevEpoch := e.loadedPageEpoch
	e.loadedPageEpoch++
	tracker := e.pageRefTracker(false)
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	if tracker.valid && !tracker.fullInvalid {
		if index >= 0 && index < len(tracker.pageIDs) {
			if tracker.dirtyPages == nil {
				tracker.dirtyPages = make(map[int]bool, 4)
			}
			tracker.dirtyPages[index] = true
			if tracker.loadedPageEpoch == prevEpoch {
				tracker.loadedPageEpoch = e.loadedPageEpoch
			}
		}
	}
	tracker.mu.Unlock()
}

// collectPageResourceRefs 扫描单页直接引用的资源规范化去重标识列表
// 入参: index 零基页码
// 返回: []string 规范化去重资源标识切片
func (e *Editor) collectPageResourceRefs(index int) []string {
	page := &e.pages[index]
	if isUnloadedSourcePagePtr(page) {
		return nil
	}
	used := make(map[string]bool)
	for _, layer := range page.Content.Layer {
		if dp := editorResourceID(layer.DrawParam); dp != "" {
			used[dp] = true
		}
		for _, obj := range layer.Objects {
			collectObjectReferences(obj, used)
			e.collectInlineCompositeReferences(obj, used)
		}
	}
	if len(used) == 0 {
		return nil
	}
	normalizeResourceReferences(used)
	if len(used) == 0 {
		return nil
	}
	refs := make([]string, 0, len(used))
	for k := range used {
		refs = append(refs, k)
	}
	return refs
}

// rebuildPageRefTracker 全量扫描文档各页并重建按页资源引用表与总计数表
// 入参: tracker 目标按页资源追踪器
func (e *Editor) rebuildPageRefTracker(tracker *editorPageRefTracker) {
	n := len(e.pages)
	pageIDs := make([]string, n)
	pageUnloaded := make([]bool, n)
	pageRefs := make([][]string, n)
	counts := make(map[string]int)
	for i := range n {
		pageIDs[i] = e.pages[i].ID
		pageUnloaded[i] = isUnloadedSourcePagePtr(&e.pages[i])
		if pageUnloaded[i] {
			continue
		}
		refs := e.collectPageResourceRefs(i)
		pageRefs[i] = refs
		for _, key := range refs {
			counts[key]++
		}
	}
	tracker.valid = true
	tracker.fullInvalid = false
	tracker.lastRevision = e.revision
	tracker.pageStructureEpoch = e.pageStructureEpoch
	tracker.loadedPageEpoch = e.loadedPageEpoch
	tracker.pageIDs = pageIDs
	tracker.pageUnloaded = pageUnloaded
	tracker.pageRefs = pageRefs
	tracker.pageCounts = counts
	tracker.dirtyPages = nil
}

// updatePageRefTracker 按脏页集合增量更新按页资源引用与总计数表，结构失配时自动回退全量重建
// 入参: tracker 目标追踪器, scope 本次变更范围, prevRev 变更前修订标识, incremental 是否允许基于prevRev走增量路径
func (e *Editor) updatePageRefTracker(tracker *editorPageRefTracker, scope EditorChanges, prevRev uint64, incremental bool) {
	if !incremental || !tracker.valid || tracker.fullInvalid || scope.All || len(e.pages) != len(tracker.pageIDs) || tracker.lastRevision != prevRev || tracker.pageStructureEpoch != e.pageStructureEpoch {
		e.rebuildPageRefTracker(tracker)
		return
	}
	dirty := make(map[int]bool, len(scope.Pages)+len(tracker.dirtyPages))
	for idx := range tracker.dirtyPages {
		if idx < 0 || idx >= len(e.pages) {
			e.rebuildPageRefTracker(tracker)
			return
		}
		dirty[idx] = true
	}
	for _, idx := range scope.Pages {
		if idx < 0 || idx >= len(e.pages) {
			e.rebuildPageRefTracker(tracker)
			return
		}
		dirty[idx] = true
	}
	if tracker.loadedPageEpoch != e.loadedPageEpoch {
		for i := range e.pages {
			if e.pages[i].ID != tracker.pageIDs[i] {
				e.rebuildPageRefTracker(tracker)
				return
			}
			if isUnloadedSourcePagePtr(&e.pages[i]) != tracker.pageUnloaded[i] {
				dirty[i] = true
			}
		}
		tracker.loadedPageEpoch = e.loadedPageEpoch
	}
	for idx := range dirty {
		if e.pages[idx].ID != tracker.pageIDs[idx] {
			e.rebuildPageRefTracker(tracker)
			return
		}
		for _, oldKey := range tracker.pageRefs[idx] {
			if c := tracker.pageCounts[oldKey] - 1; c <= 0 {
				delete(tracker.pageCounts, oldKey)
			} else {
				tracker.pageCounts[oldKey] = c
			}
		}
		unloaded := isUnloadedSourcePagePtr(&e.pages[idx])
		tracker.pageUnloaded[idx] = unloaded
		var newRefs []string
		if !unloaded {
			newRefs = e.collectPageResourceRefs(idx)
		}
		tracker.pageRefs[idx] = newRefs
		for _, newKey := range newRefs {
			tracker.pageCounts[newKey]++
		}
	}
	tracker.dirtyPages = nil
	tracker.lastRevision = e.revision
}

// referencedEditorResourcesTracked 基于按页增量资源缓存收集当前文档直接或传递引用的已注册资源规范化标识
// 入参: scope 本次变更范围, prevRev 变更前修订标识, incremental 是否启用按页增量更新
// 返回: []string 规范化资源标识切片
func (e *Editor) referencedEditorResourcesTracked(scope EditorChanges, prevRev uint64, incremental bool) []string {
	if len(e.resources) == 0 {
		if tracker := e.pageRefTracker(false); tracker != nil {
			e.invalidatePageRefCache(scope, e.revision)
		}
		return nil
	}
	registered := make(map[string]editorResource, len(e.resources))
	for _, res := range e.resources {
		if key := editorResourceID(res.id()); key != "" {
			registered[key] = res
		}
	}
	if len(registered) == 0 {
		e.invalidatePageRefCache(scope, e.revision)
		return nil
	}
	tracker := e.pageRefTracker(true)
	tracker.mu.Lock()
	e.updatePageRefTracker(tracker, scope, prevRev, incremental)
	used := make(map[string]bool, len(tracker.pageCounts)+16)
	for key := range tracker.pageCounts {
		used[key] = true
	}
	tracker.mu.Unlock()
	return e.finishReferencedEditorResources(registered, used)
}

// collectInlineCompositeReferences 收集无ResourceID的内联复合对象原文中引用的资源标识
// 入参: object 图形对象, used 目标引用集合
func (e *Editor) collectInlineCompositeReferences(object GraphicObject, used map[string]bool) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil || object.CompositeObject.ResourceID != "" {
		return
	}
	origin := e.objectOrigin(object.CompositeObject.ID)
	if origin == nil || len(origin.data) == 0 {
		return
	}
	if refs, err := editorResourceReferences(origin.data); err == nil {
		for _, ref := range refs {
			used[ref] = true
		}
	}
}

// referencedEditorResources 收集当前文档页面与增量XML包文件直接或传递引用的已注册资源规范化标识
// 返回: []string 规范化资源标识切片
func (e *Editor) referencedEditorResources() []string {
	if len(e.resources) == 0 {
		return nil
	}
	registered := make(map[string]editorResource, len(e.resources))
	for _, res := range e.resources {
		if key := editorResourceID(res.id()); key != "" {
			registered[key] = res
		}
	}
	if len(registered) == 0 {
		return nil
	}
	used := make(map[string]bool)
	for i := range e.pages {
		page := &e.pages[i]
		if isUnloadedSourcePagePtr(page) {
			continue
		}
		for _, layer := range page.Content.Layer {
			if dp := editorResourceID(layer.DrawParam); dp != "" {
				used[dp] = true
			}
			for _, obj := range layer.Objects {
				collectObjectReferences(obj, used)
				e.collectInlineCompositeReferences(obj, used)
			}
		}
	}
	return e.finishReferencedEditorResources(registered, used)
}

// finishReferencedEditorResources 合并增量XML包文件引用并计算已注册资源的传递闭包集合
// 入参: registered 已注册资源映射, used 页面直接引用集合
// 返回: []string 规范化资源标识切片
func (e *Editor) finishReferencedEditorResources(registered map[string]editorResource, used map[string]bool) []string {
	if e.source != nil && e.source.reader != nil && len(e.source.reader.files) != 0 {
		if e.xmlRefCache == nil {
			e.xmlRefCache = make(map[string]editorXMLRefEntry)
		}
		files := e.source.reader.files
		if len(e.xmlRefCache) > len(files)*2+64 {
			for name := range e.xmlRefCache {
				if _, exists := files[name]; !exists {
					delete(e.xmlRefCache, name)
				}
			}
		}
		for name, data := range files {
			if len(data) == 0 || !strings.EqualFold(path.Ext(name), ".xml") {
				continue
			}
			ptr := &data[0]
			entry, cached := e.xmlRefCache[name]
			if !cached || entry.ptr != ptr || entry.length != len(data) {
				digest := sha256.Sum256(data)
				if cached && entry.digest == digest {
					entry.ptr, entry.length = ptr, len(data)
					e.xmlRefCache[name] = entry
				} else {
					refs, err := editorResourceReferences(data)
					if err != nil {
						refs = nil
					}
					entry = editorXMLRefEntry{ptr: ptr, length: len(data), digest: digest, refs: refs}
					e.xmlRefCache[name] = entry
				}
			}
			for _, ref := range entry.refs {
				used[ref] = true
			}
		}
	}
	normalizeResourceReferences(used)
	active := make(map[string]bool)
	var queue []string
	for key := range used {
		if _, ok := registered[key]; ok && !active[key] {
			active[key] = true
			queue = append(queue, key)
		}
	}
	for len(queue) != 0 {
		cur := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, ref := range registered[cur].references {
			rk := editorResourceID(ref)
			if rk == "" {
				rk = ref
			}
			if _, ok := registered[rk]; ok && !active[rk] {
				active[rk] = true
				queue = append(queue, rk)
			}
		}
	}
	if len(active) == 0 {
		return nil
	}
	return slices.Collect(maps.Keys(active))
}

// gcDroppedHistoryResources 回收仅被已截断或超限淘汰历史引用的内部大二进制资源并瘦身存活历史快照，不销毁显式注册资源
// 入参: dropped 被丢弃历史状态曾引用的资源规范化标识列表, currentRefs 当前已计算的引用标识列表, hasCurrent 是否已提供currentRefs
func (e *Editor) gcDroppedHistoryResources(dropped, currentRefs []string, hasCurrent bool) {
	if len(dropped) == 0 || len(e.resources) == 0 {
		return
	}
	candidates := make(map[string]bool, len(dropped))
	for _, key := range dropped {
		if key != "" {
			candidates[key] = true
		}
	}
	if len(candidates) == 0 {
		return
	}
	live := make(map[string]bool)
	if !hasCurrent {
		currentRefs = e.referencedEditorResources()
	}
	for _, key := range currentRefs {
		live[key] = true
	}
	for _, key := range e.historyBaseRefs {
		live[key] = true
	}
	for i := range e.history {
		for _, key := range e.history[i].afterRefs {
			live[key] = true
		}
	}
	for _, id := range e.promoted {
		if key := editorResourceID(id); key != "" {
			live[key] = true
		}
	}
	registered := make(map[string]editorResource, len(e.resources))
	for _, res := range e.resources {
		if key := editorResourceID(res.id()); key != "" {
			registered[key] = res
			if res.pinned {
				live[key] = true
			}
		}
	}
	queue := slices.Collect(maps.Keys(live))
	for len(queue) != 0 {
		cur := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if res, ok := registered[cur]; ok {
			for _, ref := range res.references {
				rk := editorResourceID(ref)
				if rk == "" {
					rk = ref
				}
				if rk != "" && !live[rk] {
					live[rk] = true
					queue = append(queue, rk)
				}
			}
		}
	}
	dead := make(map[string]bool)
	for _, res := range e.resources {
		if res.pinned || res.upgradedSource || (res.image == nil && res.font == nil && res.composite == "") {
			continue
		}
		key := editorResourceID(res.id())
		if key != "" && candidates[key] && !live[key] {
			dead[key] = true
		}
	}
	if len(dead) == 0 {
		return
	}
	pruneEditorStateResources(e, dead)
	for i := range e.history {
		if e.history[i].pruneResources != nil {
			e.history[i].pruneResources(dead)
		}
	}
}

// recordPageAddition 记录新增或复制的页面
// 入参: index 页面索引
func (e *Editor) recordPageAddition(index int) {
	if change := e.recordChange(); change != nil {
		page := copyEditorPage(e.pages[index])
		change.undo = func(e *Editor) {
			e.cowFreezeFrom(index)
			e.pages = slices.Delete(e.pages, index, index+1)
			e.cowSyncFrom(index)
		}
		change.redo = func(e *Editor) {
			e.cowFreezeFrom(index)
			e.pages = slices.Insert(e.pages, index, copyEditorPage(page))
			e.cowSyncFrom(index)
		}
	}
}

// ensurePageCOW 按当前pages长度惰性初始化两级分块COW目录，所有叶块初始为未冻结独占态
func (e *Editor) ensurePageCOW() {
	n := len(e.pages)
	if n == 0 {
		if len(e.pageCOW.branches) != 0 {
			e.pageCOW.release()
			e.pageCOW = editorPageCOW{}
		}
		return
	}
	if e.pageCOW.count == n && len(e.pageCOW.branches) > 0 {
		return
	}
	if len(e.pageCOW.branches) > 0 {
		e.pageCOW.release()
	}
	numLeaves := (n + editorPageLeafMask) >> editorPageLeafBits
	numBranches := (numLeaves + editorPageBranchMask) >> editorPageBranchBits
	leafSlab := make([]editorPageLeaf, numLeaves)
	branchSlab := make([]editorPageBranch, numBranches)
	branches := make([]*editorPageBranch, numBranches)
	for bi := range numBranches {
		b := &branchSlab[bi]
		b.refs = 1
		base := bi << editorPageBranchBits
		limit := min(editorPageBranchSize, numLeaves-base)
		for li := range limit {
			l := &leafSlab[base+li]
			l.refs = 1
			b.leaves[li] = l
		}
		branches[bi] = b
	}
	e.pageCOW = editorPageCOW{branches: branches, count: n}
}

// cowLen 返回编辑器或COW快照记录的逻辑页面数量
// 返回: int 页面数量
func (e *Editor) cowLen() int {
	if e.pages != nil {
		return len(e.pages)
	}
	return e.pageCOW.count
}

// cowPageAt 按下标从快照或活跃页面数组中零拷贝读取指定页面
// 入参: idx 零基页码, live 活跃编辑器页面数组
// 返回: PageContent 页面内容
func (e *Editor) cowPageAt(idx int, live []PageContent) PageContent {
	if e.pages != nil {
		return e.pages[idx]
	}
	bi := idx >> editorPageSubtreeBits
	li := (idx >> editorPageLeafBits) & editorPageBranchMask
	leaf := e.pageCOW.branches[bi].leaves[li]
	if leaf.data != nil {
		return leaf.data[idx&editorPageLeafMask]
	}
	return live[idx]
}

// cowPreparePage 在原地修改单页前隔离共享分块并按需冻结旧32页叶块，未共享时O(1)零分配返回
// 入参: idx 待修改零基页码
func (e *Editor) cowPreparePage(idx int) {
	if idx < 0 || idx >= len(e.pages) || len(e.pageCOW.branches) == 0 || e.pageCOW.count != len(e.pages) {
		return
	}
	bi := idx >> editorPageSubtreeBits
	li := (idx >> editorPageLeafBits) & editorPageBranchMask
	b := e.pageCOW.branches[bi]
	if b.refs > 1 {
		nb := &editorPageBranch{leaves: b.leaves, refs: 1}
		for i := range editorPageBranchSize {
			if leaf := nb.leaves[i]; leaf != nil {
				leaf.refs++
			}
		}
		b.refs--
		e.pageCOW.branches[bi] = nb
		b = nb
	}
	leaf := b.leaves[li]
	if leaf.refs > 1 {
		if leaf.data == nil {
			start := (idx >> editorPageLeafBits) << editorPageLeafBits
			end := min(start+editorPageLeafSize, len(e.pages))
			leaf.data = slices.Clone(e.pages[start:end])
		}
		leaf.refs--
		b.leaves[li] = &editorPageLeaf{refs: 1}
	} else if leaf.data != nil {
		leaf.data = nil
	}
}

// cowPrepareAppend 在向pages末尾追加单页前按需冻结最后一个非满共享叶块
func (e *Editor) cowPrepareAppend() {
	n := len(e.pages)
	if n == 0 || len(e.pageCOW.branches) == 0 || e.pageCOW.count != n {
		return
	}
	if n&editorPageLeafMask != 0 {
		e.cowPreparePage(n - 1)
	}
}

// cowFinishAppend 在向pages末尾追加单页后增量扩展叶块与分支目录
func (e *Editor) cowFinishAppend() {
	e.pageStructureEpoch++
	if len(e.pageCOW.branches) == 0 {
		return
	}
	newIdx := len(e.pages) - 1
	if newIdx != e.pageCOW.count {
		e.pageCOW.release()
		e.pageCOW = editorPageCOW{}
		return
	}
	e.pageCOW.count = len(e.pages)
	if newIdx&editorPageLeafMask != 0 {
		return
	}
	bi := newIdx >> editorPageSubtreeBits
	li := (newIdx >> editorPageLeafBits) & editorPageBranchMask
	if bi >= len(e.pageCOW.branches) {
		nb := &editorPageBranch{refs: 1}
		nb.leaves[0] = &editorPageLeaf{refs: 1}
		e.pageCOW.branches = append(e.pageCOW.branches, nb)
		return
	}
	b := e.pageCOW.branches[bi]
	if b.refs > 1 {
		nb := &editorPageBranch{leaves: b.leaves, refs: 1}
		for i := range editorPageBranchSize {
			if leaf := nb.leaves[i]; leaf != nil {
				leaf.refs++
			}
		}
		b.refs--
		e.pageCOW.branches[bi] = nb
		b = nb
	}
	b.leaves[li] = &editorPageLeaf{refs: 1}
}

// cowFreezeRange 在[lo, hi]区间页面原地重排前隔离并冻结区间内所有共享叶块
// 入参: lo 起始页码, hi 结束页码(含)
func (e *Editor) cowFreezeRange(lo, hi int) {
	e.pageStructureEpoch++
	if len(e.pageCOW.branches) == 0 || e.pageCOW.count != len(e.pages) || lo > hi {
		return
	}
	if lo < 0 {
		lo = 0
	}
	if hi >= len(e.pages) {
		hi = len(e.pages) - 1
	}
	firstLeaf := lo >> editorPageLeafBits
	lastLeaf := hi >> editorPageLeafBits
	for leafIdx := firstLeaf; leafIdx <= lastLeaf; leafIdx++ {
		e.cowPreparePage(leafIdx << editorPageLeafBits)
	}
}

// cowFreezeFrom 在从start起发生结构增删位移前冻结受影响后缀内所有共享叶块
// 入参: start 受影响起始页码
func (e *Editor) cowFreezeFrom(start int) {
	e.pageStructureEpoch++
	if len(e.pageCOW.branches) == 0 || e.pageCOW.count != len(e.pages) {
		return
	}
	if start < 0 {
		start = 0
	}
	if start >= len(e.pages) {
		if len(e.pages) > 0 && len(e.pages)&editorPageLeafMask != 0 {
			e.cowPreparePage(len(e.pages) - 1)
		}
		return
	}
	firstLeaf := start >> editorPageLeafBits
	lastLeaf := (len(e.pages) - 1) >> editorPageLeafBits
	for leafIdx := firstLeaf; leafIdx <= lastLeaf; leafIdx++ {
		e.cowPreparePage(leafIdx << editorPageLeafBits)
	}
}

// cowFreezeAll 在整表替换pages前冻结所有仍被外部快照引用的未冻结叶块
func (e *Editor) cowFreezeAll() {
	e.pageStructureEpoch++
	if len(e.pageCOW.branches) == 0 || e.pageCOW.count != len(e.pages) {
		return
	}
	for bi, b := range e.pageCOW.branches {
		bShared := b.refs > 1
		base := bi << editorPageSubtreeBits
		for li, leaf := range b.leaves {
			if leaf == nil {
				break
			}
			if leaf.data == nil && (bShared || leaf.refs > 1) {
				start := base + (li << editorPageLeafBits)
				end := min(start+editorPageLeafSize, len(e.pages))
				if start < end {
					leaf.data = slices.Clone(e.pages[start:end])
				}
			}
		}
	}
}

// cowSyncFrom 在结构增删完成后将[start, len(e.pages))对应叶块重建为新独占状态，保留前缀共享块
// 入参: start 发生结构变化的起始页码
func (e *Editor) cowSyncFrom(start int) {
	if len(e.pageCOW.branches) == 0 {
		return
	}
	n := len(e.pages)
	if n == 0 {
		e.pageCOW.release()
		e.pageCOW = editorPageCOW{}
		return
	}
	if start < 0 {
		start = 0
	}
	firstLeaf := start >> editorPageLeafBits
	numLeaves := (n + editorPageLeafMask) >> editorPageLeafBits
	numBranches := (numLeaves + editorPageBranchMask) >> editorPageBranchBits
	for bi := numBranches; bi < len(e.pageCOW.branches); bi++ {
		b := e.pageCOW.branches[bi]
		b.refs--
		if b.refs == 0 {
			for i := range editorPageBranchSize {
				if leaf := b.leaves[i]; leaf != nil {
					leaf.refs--
				}
			}
		}
	}
	if numBranches < len(e.pageCOW.branches) {
		e.pageCOW.branches = e.pageCOW.branches[:numBranches]
	} else if numBranches > len(e.pageCOW.branches) {
		oldLen := len(e.pageCOW.branches)
		e.pageCOW.branches = slices.Grow(e.pageCOW.branches, numBranches-oldLen)[:numBranches]
		for bi := oldLen; bi < numBranches; bi++ {
			e.pageCOW.branches[bi] = &editorPageBranch{refs: 1}
		}
	}
	firstBranch := firstLeaf >> editorPageBranchBits
	for bi := firstBranch; bi < numBranches; bi++ {
		b := e.pageCOW.branches[bi]
		if b.refs > 1 {
			nb := &editorPageBranch{leaves: b.leaves, refs: 1}
			for i := range editorPageBranchSize {
				if leaf := nb.leaves[i]; leaf != nil {
					leaf.refs++
				}
			}
			b.refs--
			e.pageCOW.branches[bi] = nb
			b = nb
		}
		liStart := 0
		if bi == firstBranch {
			liStart = firstLeaf & editorPageBranchMask
		}
		liEnd := min(editorPageBranchSize, numLeaves-(bi<<editorPageBranchBits))
		for li := liStart; li < liEnd; li++ {
			if old := b.leaves[li]; old != nil {
				old.refs--
			}
			b.leaves[li] = &editorPageLeaf{refs: 1}
		}
		for li := liEnd; li < editorPageBranchSize; li++ {
			if old := b.leaves[li]; old != nil {
				old.refs--
				b.leaves[li] = nil
			}
		}
	}
	e.pageCOW.count = n
}

// restorePagesFromCOW 按目标分块COW快照最小化差异回写活跃pages数组，相同指针分支与叶块直接跳过
// 入参: target 目标分块COW快照
func (e *Editor) restorePagesFromCOW(target editorPageCOW) {
	if target.count == len(e.pages) && e.pageCOW.count == len(e.pages) && len(e.pageCOW.branches) == len(target.branches) {
		for bi, dstB := range target.branches {
			curB := e.pageCOW.branches[bi]
			if curB == dstB {
				continue
			}
			curShared := curB.refs > 1
			base := bi << editorPageSubtreeBits
			for li, dstLeaf := range dstB.leaves {
				if dstLeaf == nil {
					break
				}
				curLeaf := curB.leaves[li]
				if curLeaf == dstLeaf {
					continue
				}
				start := base + (li << editorPageLeafBits)
				end := min(start+editorPageLeafSize, len(e.pages))
				if curLeaf != nil && curLeaf.data == nil && (curShared || curLeaf.refs > 1) {
					curLeaf.data = slices.Clone(e.pages[start:end])
				}
				if dstLeaf.data != nil {
					copy(e.pages[start:end], dstLeaf.data)
				}
			}
		}
		e.pageCOW.release()
		e.pageCOW = target.clone()
		return
	}
	e.cowFreezeAll()
	oldPages := e.pages
	rebuilt := make([]PageContent, target.count)
	for bi, dstB := range target.branches {
		base := bi << editorPageSubtreeBits
		for li, dstLeaf := range dstB.leaves {
			if dstLeaf == nil {
				break
			}
			start := base + (li << editorPageLeafBits)
			end := min(start+editorPageLeafSize, target.count)
			if dstLeaf.data != nil {
				copy(rebuilt[start:end], dstLeaf.data)
			} else if end <= len(oldPages) {
				copy(rebuilt[start:end], oldPages[start:end])
			}
		}
	}
	e.pageCOW.release()
	e.pages = rebuilt
	e.pageCOW = target.clone()
}

// merge 合并同一事务中的变化范围
// 入参: change 待合并的变化
func (c *EditorChanges) merge(change EditorChanges) {
	if change.FontsChanged {
		c.FontsChanged = true
	}
	if change.FontsOverwritten {
		c.FontsChanged = true
		c.FontsOverwritten = true
	}
	if c.All {
		return
	}
	if change.All {
		c.All = true
		c.Pages = nil
		return
	}
	for _, page := range change.Pages {
		if !slices.Contains(c.Pages, page) {
			c.Pages = append(c.Pages, page)
		}
	}
}

// clone 浅拷贝分块COW一级分支指针目录并递增引用计数，10万页单次快照仅复制约392字节
// 返回: editorPageCOW 共享分块快照
func (c editorPageCOW) clone() editorPageCOW {
	if len(c.branches) == 0 {
		return editorPageCOW{count: c.count}
	}
	branches := slices.Clone(c.branches)
	for _, b := range branches {
		b.refs++
	}
	return editorPageCOW{branches: branches, count: c.count}
}

// release 递减分块COW快照持有的分支及归零分支下叶块的引用计数，促使未改块即时恢复独占态
func (c editorPageCOW) release() {
	for _, b := range c.branches {
		b.refs--
		if b.refs == 0 {
			for i := range editorPageBranchSize {
				if leaf := b.leaves[i]; leaf != nil {
					leaf.refs--
				}
			}
		}
	}
}
