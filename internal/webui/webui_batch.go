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

//go:build !wasm || js

package webui

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/xiaoqidun/ofdgo"
)

// editorBatchOpsInfo 携带单事务复合对象批处理后的文档状态、脏对象与可选对象快照
type editorBatchOpsInfo struct {
	editorInfo
	PageIndex      int               `json:"pageIndex"`
	SelectedIDs    []string          `json:"selectedIDs,omitempty"`
	DirtyObjectIDs []string          `json:"dirtyObjectIds"`
	DirtyPages     []int             `json:"dirtyPages,omitempty"`
	AppliedOps     int               `json:"appliedOps"`
	IDMap          map[string]string `json:"idMap,omitempty"`
	Objects        []any             `json:"objects,omitempty"`
}

// objectOpScope 描述单条对象操作的目标作用域类型与复合父路径
type objectOpScope struct {
	mode  string
	scope string
}

// batchIDStep 描述单条结构变更操作在当前坐标系上施加的原子标识变换
type batchIDStep struct {
	remap       map[string]string
	exactOnly   map[string]string
	childPrefix map[string]string
	deleted     map[string]bool
}

// compositeDeleteGroup 记录混选删除前单个复合父容器的待删成员序号及删除前总成员数
type compositeDeleteGroup struct {
	parentKey   string
	path        ofdgo.ObjectPath
	indexes     []int
	beforeTotal int
}

// batchAppearanceGroup 记录跨容器外观应用时按父路径聚合的复合或模板成员索引
type batchAppearanceGroup struct {
	path    ofdgo.ObjectPath
	indexes []int
}

// batchOpTracker 维护单事务复合批处理过程中的选区追踪、ID映射与按页脏集合
type batchOpTracker struct {
	currentIDs     []string
	dirtyIDs       []string
	dirtySet       map[string]bool
	dirtyPages     []int
	pageSet        map[int]bool
	dirtyByPage    map[int][]string
	dirtyByPageSet map[int]map[string]bool
	idMap          map[string]string
	steps          []batchIDStep
	trackedOrig    map[string]bool
}

// resolveObjectOpScope 根据目标对象ID集合自动判定顶层、同容器复合或跨容器混选范围
// 入参: ids 目标对象ID切片, explicitScope 显式父容器路径
// 返回: objectOpScope 作用域描述
func resolveObjectOpScope(ids []string, explicitScope string) objectOpScope {
	if explicitScope != "" {
		return objectOpScope{mode: "composite", scope: explicitScope}
	}
	if len(ids) == 0 {
		return objectOpScope{mode: "top"}
	}
	allTop := true
	for _, id := range ids {
		if strings.Contains(id, "/") || strings.HasPrefix(id, "annotation:") || strings.HasPrefix(id, "signature:") || strings.HasPrefix(id, "template:") {
			allTop = false
			break
		}
	}
	if allTop {
		return objectOpScope{mode: "top"}
	}
	firstSlash := strings.LastIndex(ids[0], "/")
	if firstSlash > 0 {
		parent := ids[0][:firstSlash]
		sameParent := true
		for _, id := range ids[1:] {
			idx := strings.LastIndex(id, "/")
			if idx <= 0 || id[:idx] != parent {
				sameParent = false
				break
			}
		}
		if sameParent {
			return objectOpScope{mode: "composite", scope: parent}
		}
	}
	return objectOpScope{mode: "selection"}
}

// normalizeObjectOpOrder 将常见图层层级别名归一化为库层Order操作名
// 入参: raw 原始层级动作
// 返回: string 归一化后的层级名
func normalizeObjectOpOrder(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "top", "front":
		return "top"
	case "bottom", "back":
		return "bottom"
	case "up", "forward":
		return "up"
	case "down", "backward":
		return "down"
	default:
		return strings.TrimSpace(raw)
	}
}

// readJSONFieldText 读取字符串或对象字段的紧凑JSON文本表示
// 入参: v 平台参数值
// 返回: string JSON文本, bool 是否有值
func readJSONFieldText(v platformValue) (string, bool) {
	if isNilValue(v) {
		return "", false
	}
	if v.Type() == platformTypeString {
		return v.String(), true
	}
	if v.Type() == platformTypeObject {
		return platformJSON(v), true
	}
	return "", false
}

// readFiniteFloat 读取有限浮点字段，非法时返回错误
// 入参: v 平台参数值, name 字段名称
// 返回: float64 浮点值, bool 是否存在, error 数值错误
func readFiniteFloat(v platformValue, name string) (float64, bool, error) {
	if isNilValue(v) {
		return 0, false, nil
	}
	if v.Type() != platformTypeNumber {
		return 0, false, fmt.Errorf("invalid %s", name)
	}
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false, fmt.Errorf("%s must be finite", name)
	}
	return f, true, nil
}

// readBoxFromOp 从操作对象或嵌套box字段提取视口矩形边界
// 入参: op 操作对象, nestedKey 可选嵌套矩形键名
// 返回: ofdgo.Box 矩形范围, bool 是否提供完整四元边界, error 参数错误
func readBoxFromOp(op platformValue, nestedKey string) (ofdgo.Box, bool, error) {
	src := op
	if nestedKey != "" {
		if nested := op.Get(nestedKey); !isNilValue(nested) && nested.Type() == platformTypeObject {
			src = nested
		}
	}
	x, hasX, err := readFiniteFloat(src.Get("x"), "x")
	if err != nil {
		return ofdgo.Box{}, false, err
	}
	y, hasY, err := readFiniteFloat(src.Get("y"), "y")
	if err != nil {
		return ofdgo.Box{}, false, err
	}
	w, hasW, err := readFiniteFloat(src.Get("width"), "width")
	if err != nil {
		return ofdgo.Box{}, false, err
	}
	if !hasW {
		w, hasW, err = readFiniteFloat(src.Get("w"), "w")
		if err != nil {
			return ofdgo.Box{}, false, err
		}
	}
	h, hasH, err := readFiniteFloat(src.Get("height"), "height")
	if err != nil {
		return ofdgo.Box{}, false, err
	}
	if !hasH {
		h, hasH, err = readFiniteFloat(src.Get("h"), "h")
		if err != nil {
			return ofdgo.Box{}, false, err
		}
	}
	if !hasX && !hasY && !hasW && !hasH {
		return ofdgo.Box{}, false, nil
	}
	if !hasX || !hasY || !hasW || !hasH {
		return ofdgo.Box{}, false, fmt.Errorf("incomplete box coordinates")
	}
	return ofdgo.Box{X: x, Y: y, W: w, H: h}, true, nil
}

// setGraphicObjectVisible 就地修改图形对象的显隐标志指针
// 入参: object 图形对象指针, visible 目标可见状态
// 返回: error 不支持的类型错误
func setGraphicObjectVisible(object *ofdgo.GraphicObject, visible bool) error {
	v := visible
	switch object.Type {
	case "TextObject":
		if object.TextObject == nil {
			return fmt.Errorf("text object is nil")
		}
		object.TextObject.Visible = &v
	case "PathObject":
		if object.PathObject == nil {
			return fmt.Errorf("path object is nil")
		}
		object.PathObject.Visible = &v
	case "ImageObject":
		if object.ImageObject == nil {
			return fmt.Errorf("image object is nil")
		}
		object.ImageObject.Visible = &v
	case "CompositeObject":
		if object.CompositeObject == nil {
			return fmt.Errorf("composite object is nil")
		}
		object.CompositeObject.Visible = &v
	default:
		return fmt.Errorf("unsupported object type %q for visible", object.Type)
	}
	return nil
}

// applyBatchIDStepDetail 按单步结构变换映射对象标识并指示对象是否仍然存活
// 入参: step 单步结构变换规则, id 待变换对象标识
// 返回: string 变换后的对象标识, bool 是否未删除存活
func applyBatchIDStepDetail(step batchIDStep, id string) (string, bool) {
	if id == "" {
		return "", false
	}
	if next, ok := step.exactOnly[id]; ok && next != "" {
		return next, true
	}
	if next, ok := step.remap[id]; ok && next != "" {
		return next, true
	}
	if step.deleted[id] {
		return "", false
	}
	for cut := strings.LastIndex(id, "/"); cut > 0; cut = strings.LastIndex(id[:cut], "/") {
		prefix := id[:cut]
		if mapped, ok := step.childPrefix[prefix]; ok && mapped != "" {
			return mapped + id[cut:], true
		}
		if mapped, ok := step.remap[prefix]; ok && mapped != "" {
			return mapped + id[cut:], true
		}
		if step.deleted[prefix] {
			return "", false
		}
	}
	return id, true
}

// invertBatchIDStep 反推单步结构变换中可映射至目标标识的所有前驱标识
// 入参: step 单步结构变换规则, cur 变换后坐标系中的标识
// 返回: []string 满足单步变换等于cur的去重前驱标识列表
func invertBatchIDStep(step batchIDStep, cur string) []string {
	if cur == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	addIfValid := func(prev string) {
		if prev == "" || seen[prev] {
			return
		}
		if mapped, alive := applyBatchIDStepDetail(step, prev); alive && mapped == cur {
			seen[prev] = true
			out = append(out, prev)
		}
	}
	for k, v := range step.exactOnly {
		if v == cur {
			addIfValid(k)
		}
	}
	for k, v := range step.remap {
		if v == cur {
			addIfValid(k)
		}
	}
	if strings.Contains(cur, "/") {
		for k, v := range step.childPrefix {
			if strings.HasPrefix(cur, v+"/") {
				addIfValid(k + cur[len(v):])
			}
		}
		for k, v := range step.remap {
			if strings.HasPrefix(cur, v+"/") {
				addIfValid(k + cur[len(v):])
			}
		}
	}
	addIfValid(cur)
	return out
}

// buildCompositeDeleteStep 构造复合容器删除指定成员后被删条目及后续兄弟前移的单步变换
// 入参: scope 父复合容器路径, deletedIndexes 被删除的成员序号列表, beforeTotal 删除前的直接成员总数
// 返回: batchIDStep 单步删除与兄弟索引前移变换
func buildCompositeDeleteStep(scope string, deletedIndexes []int, beforeTotal int) batchIDStep {
	delSet := make(map[int]bool, len(deletedIndexes))
	deleted := make(map[string]bool, len(deletedIndexes))
	for _, idx := range deletedIndexes {
		if idx < 0 || delSet[idx] {
			continue
		}
		delSet[idx] = true
		deleted[scope+"/"+strconv.Itoa(idx)] = true
	}
	var remap map[string]string
	shift := 0
	for i := range beforeTotal {
		if delSet[i] {
			shift++
			continue
		}
		if shift > 0 {
			if remap == nil {
				remap = make(map[string]string)
			}
			remap[scope+"/"+strconv.Itoa(i)] = scope + "/" + strconv.Itoa(i-shift)
		}
	}
	return batchIDStep{remap: remap, deleted: deleted}
}

// empty 判断单步结构变换是否不包含任何映射或删除记录
// 返回: bool 是否为空变换
func (s batchIDStep) empty() bool {
	return len(s.remap) == 0 && len(s.exactOnly) == 0 && len(s.childPrefix) == 0 && len(s.deleted) == 0
}

// recordDirty 记录被批处理修改到的页码与对象标识，同时维护按页分组的脏对象列表
// 入参: page 零基页码, ids 脏对象标识列表
func (t *batchOpTracker) recordDirty(page int, ids []string) {
	if page >= 0 && !t.pageSet[page] {
		t.pageSet[page] = true
		t.dirtyPages = append(t.dirtyPages, page)
	}
	var pageSeen map[string]bool
	if page >= 0 {
		if t.dirtyByPage == nil {
			t.dirtyByPage = make(map[int][]string)
			t.dirtyByPageSet = make(map[int]map[string]bool)
		}
		pageSeen = t.dirtyByPageSet[page]
		if pageSeen == nil {
			pageSeen = make(map[string]bool)
			t.dirtyByPageSet[page] = pageSeen
		}
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if pageSeen != nil && !pageSeen[id] {
			pageSeen[id] = true
			t.dirtyByPage[page] = append(t.dirtyByPage[page], id)
		}
		if !t.dirtySet[id] {
			t.dirtySet[id] = true
			t.dirtyIDs = append(t.dirtyIDs, id)
		}
	}
}

// resolveIDState 按事务内单步变换序列依次解析对象标识并判断其是否仍然存活
// 入参: id 原始对象标识
// 返回: string 最新有效对象标识, bool 是否未在先序步骤中被删除
func (t *batchOpTracker) resolveIDState(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	cur := id
	for _, step := range t.steps {
		next, alive := applyBatchIDStepDetail(step, cur)
		if !alive {
			return "", false
		}
		cur = next
	}
	return cur, true
}

// resolveID 按事务内变换链或折叠后的无环ID映射表解析对象标识至最新有效标识
// 入参: id 原始或历史对象标识
// 返回: string 映射后的最新对象标识
func (t *batchOpTracker) resolveID(id string) string {
	if id == "" {
		return id
	}
	if len(t.steps) > 0 {
		resolved, alive := t.resolveIDState(id)
		if !alive {
			return ""
		}
		return resolved
	}
	if len(t.idMap) == 0 {
		return id
	}
	if next, ok := t.idMap[id]; ok && next != "" {
		return next
	}
	for cut := strings.LastIndex(id, "/"); cut > 0; cut = strings.LastIndex(id[:cut], "/") {
		if mapped, ok := t.idMap[id[:cut]]; ok && mapped != "" {
			resolved := mapped + id[cut:]
			if next, ok := t.idMap[resolved]; ok && next != "" {
				return next
			}
			return resolved
		}
	}
	return id
}

// resolveIDs 按事务内ID映射表批量解析并去重保序对象标识列表
// 入参: ids 原始对象标识列表
// 返回: []string 映射去重后的最新对象标识列表
func (t *batchOpTracker) resolveIDs(ids []string) []string {
	if len(ids) == 0 || (len(t.steps) == 0 && len(t.idMap) == 0) {
		return ids
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		resolved := t.resolveID(id)
		if resolved == "" || seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, resolved)
	}
	return out
}

// resolveTargetIDs 批量解析原始目标标识并校验所有目标仍存活，目标已删除时返回错误
// 入参: ids 原始对象标识列表
// 返回: []string 映射去重后的最新对象标识列表, error 已删除目标错误
func (t *batchOpTracker) resolveTargetIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	if len(t.steps) == 0 {
		return t.resolveIDs(ids), nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		resolved, alive := t.resolveIDState(id)
		if !alive || resolved == "" {
			return nil, fmt.Errorf("object %q no longer exists", id)
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, resolved)
	}
	return out, nil
}

// originIDs 沿已有变换链逆推当前坐标系标识对应的全部原始坐标系标识
// 入参: cur 当前坐标系对象标识
// 返回: []string 对应的原始坐标系标识列表
func (t *batchOpTracker) originIDs(cur string) []string {
	ids := []string{cur}
	for i := len(t.steps) - 1; i >= 0; i-- {
		step := t.steps[i]
		seen := make(map[string]bool, len(ids))
		next := make([]string, 0, len(ids))
		for _, id := range ids {
			for _, prev := range invertBatchIDStep(step, id) {
				if !seen[prev] {
					seen[prev] = true
					next = append(next, prev)
				}
			}
		}
		ids = next
		if len(ids) == 0 {
			break
		}
	}
	return ids
}

// remapDirtyStep 按单步结构变换迁移已记录的脏对象标识并过滤已删除条目
// 入参: page 零基页码, step 单步结构变换规则
func (t *batchOpTracker) remapDirtyStep(page int, step batchIDStep) {
	if step.empty() {
		return
	}
	if page >= 0 && len(t.dirtyByPage[page]) > 0 {
		nextPageDirty := make([]string, 0, len(t.dirtyByPage[page]))
		pageSeen := make(map[string]bool, len(t.dirtyByPage[page]))
		for _, id := range t.dirtyByPage[page] {
			mapped, alive := applyBatchIDStepDetail(step, id)
			if alive && mapped != "" && !pageSeen[mapped] {
				pageSeen[mapped] = true
				nextPageDirty = append(nextPageDirty, mapped)
			}
		}
		t.dirtyByPage[page] = nextPageDirty
		t.dirtyByPageSet[page] = pageSeen
	}
	if len(t.dirtyIDs) > 0 {
		nextDirty := make([]string, 0, len(t.dirtyIDs))
		seen := make(map[string]bool, len(t.dirtyIDs))
		for _, id := range t.dirtyIDs {
			mapped, alive := applyBatchIDStepDetail(step, id)
			if alive && mapped != "" && !seen[mapped] {
				seen[mapped] = true
				nextDirty = append(nextDirty, mapped)
			}
		}
		t.dirtyIDs = nextDirty
		t.dirtySet = seen
	}
}

// applyStep 应用单步完备结构变换并同步更新变换链、原始ID映射表、当前选区与脏集合
// 入参: page 零基页码, step 单步结构变换规则, nextIDs 新当前选区, dirtyIDs 本步需标记的脏对象列表, updateSelection 是否更新当前追踪选区
func (t *batchOpTracker) applyStep(page int, step batchIDStep, nextIDs, dirtyIDs []string, updateSelection bool) {
	if !step.empty() {
		if t.trackedOrig == nil {
			t.trackedOrig = make(map[string]bool)
		}
		for oldID := range step.remap {
			for _, orig := range t.originIDs(oldID) {
				t.trackedOrig[orig] = true
			}
		}
		for oldID := range step.exactOnly {
			for _, orig := range t.originIDs(oldID) {
				t.trackedOrig[orig] = true
			}
		}
		for oldID := range step.deleted {
			for _, orig := range t.originIDs(oldID) {
				t.trackedOrig[orig] = true
			}
		}
		t.steps = append(t.steps, step)
		nextMap := make(map[string]string, len(t.trackedOrig))
		for orig := range t.trackedOrig {
			if cur, alive := t.resolveIDState(orig); alive && cur != orig {
				nextMap[orig] = cur
			}
		}
		if len(nextMap) == 0 {
			t.idMap = nil
		} else {
			t.idMap = nextMap
		}
		t.remapDirtyStep(page, step)
	}
	if updateSelection {
		t.currentIDs = slices.Clone(nextIDs)
	}
	t.recordDirty(page, dirtyIDs)
}

// readOpBytes 读取操作中的二进制载荷，支持Uint8Array、[]byte及可选base64字符串
// 入参: v 平台参数值
// 返回: []byte 字节数据, error 解码错误
func (e *businessEngine) readOpBytes(v platformValue) ([]byte, error) {
	if isNilValue(v) {
		return nil, nil
	}
	if v.Type() == platformTypeString {
		raw := strings.TrimSpace(v.String())
		if raw == "" {
			return nil, nil
		}
		if comma := strings.IndexByte(raw, ','); comma >= 0 && strings.HasPrefix(raw[:comma], "data:") {
			raw = raw[comma+1:]
		}
		return base64.StdEncoding.DecodeString(raw)
	}
	return e.bytesFromJS(v)
}

// parseOpObjectIDs 从单条操作对象中解析去重保序的目标对象标识列表，缺省时沿用当前追踪选区
// 入参: op 操作对象, fallback 缺省追踪选区
// 返回: []string 目标对象标识列表
func (e *businessEngine) parseOpObjectIDs(op platformValue, fallback []string) []string {
	seen := make(map[string]bool)
	var ids []string
	if single := strings.TrimSpace(optionalString(op.Get("id"))); single != "" {
		seen[single] = true
		ids = append(ids, single)
	}
	if rawList := op.Get("ids"); !isNilValue(rawList) {
		for _, id := range e.parseTargetObjectIDs(rawList) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 && len(fallback) > 0 {
		return slices.Clone(fallback)
	}
	return ids
}

// parseBatchAppearance 从操作对象解析外观增量，支持嵌套style或扁平字段以及对象/JSON混合形式
// 入参: op 操作对象
// 返回: ofdgo.ObjectAppearance 外观增量, error 解析错误
func (e *businessEngine) parseBatchAppearance(op platformValue) (ofdgo.ObjectAppearance, error) {
	src := op
	if nested := op.Get("style"); !isNilValue(nested) && nested.Type() == platformTypeObject {
		src = nested
	}
	style := e.objectStyle(src)
	if style.Alpha == nil {
		if f, ok, err := readFiniteFloat(src.Get("opacity"), "opacity"); err != nil {
			return ofdgo.ObjectAppearance{}, err
		} else if ok {
			clamped := max(0.0, min(1.0, f))
			a := int(math.Round(clamped * 255))
			style.Alpha = &a
		}
	}
	linkField := src.Get("link")
	var link *ofdgo.AnnotationLink
	if text, ok := readJSONFieldText(linkField); ok {
		if err := json.Unmarshal([]byte(text), &link); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	var border *ofdgo.ImageBorderStyle
	if text, ok := readJSONFieldText(src.Get("borderStyle")); ok {
		if err := json.Unmarshal([]byte(text), &border); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	appearance := ofdgo.ObjectAppearance{SetLink: !linkField.IsUndefined(), Link: link, Border: border}
	for i, key := range []string{"fillPatternStyle", "strokePatternStyle"} {
		if text, ok := readJSONFieldText(src.Get(key)); ok {
			var pattern ofdgo.PatternStyle
			if err := json.Unmarshal([]byte(text), &pattern); err != nil {
				return ofdgo.ObjectAppearance{}, err
			}
			if i == 0 {
				appearance.FillPattern = &pattern
			} else {
				appearance.StrokePattern = &pattern
			}
		}
	}
	if text, ok := readJSONFieldText(src.Get("fillPaint")); ok {
		if err := json.Unmarshal([]byte(text), &style.FillColor); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	if text, ok := readJSONFieldText(src.Get("strokePaint")); ok {
		if err := json.Unmarshal([]byte(text), &style.StrokeColor); err != nil {
			return ofdgo.ObjectAppearance{}, err
		}
	}
	appearance.Style = style
	return appearance, nil
}

// parseBatchPaint 从操作对象解析图形填充、描边、线宽及渐变透明度增量
// 入参: op 操作对象
// 返回: ofdgo.PathStyle 图形基础样式, ofdgo.ObjectStyle 通用对象样式, pathExtraStyle 扩展渐变与透明度, bool 是否含扩展样式, error 解析错误
func (e *businessEngine) parseBatchPaint(op platformValue) (ofdgo.PathStyle, ofdgo.ObjectStyle, pathExtraStyle, bool, error) {
	var pStyle ofdgo.PathStyle
	var oStyle ofdgo.ObjectStyle
	if f := op.Get("fill"); !isNilValue(f) && f.Type() == platformTypeBoolean {
		v := f.Bool()
		pStyle.Fill = &v
		oStyle.Fill = &v
	}
	if c := op.Get("fillColor"); !isNilValue(c) && c.Type() == platformTypeString {
		var fc ofdgo.FillColor
		if err := e.setEditorColor(&fc, c.String()); err != nil {
			return pStyle, oStyle, pathExtraStyle{}, false, err
		}
		pStyle.FillColor = &fc
		oStyle.FillColor = &fc
	}
	if s := op.Get("stroke"); !isNilValue(s) && s.Type() == platformTypeBoolean {
		v := s.Bool()
		pStyle.Stroke = &v
		oStyle.Stroke = &v
	}
	if c := op.Get("strokeColor"); !isNilValue(c) && c.Type() == platformTypeString {
		var sc ofdgo.FillColor
		if err := e.setEditorColor(&sc, c.String()); err != nil {
			return pStyle, oStyle, pathExtraStyle{}, false, err
		}
		pStyle.StrokeColor = (*ofdgo.StrokeColor)(&sc)
		oStyle.StrokeColor = (*ofdgo.StrokeColor)(&sc)
	}
	if lw, ok, err := readFiniteFloat(op.Get("lineWidth"), "lineWidth"); err != nil {
		return pStyle, oStyle, pathExtraStyle{}, false, err
	} else if ok {
		pStyle.LineWidth = &lw
		oStyle.LineWidth = &lw
	}
	var extra pathExtraStyle
	hasExtra := false
	if rawExtra, ok := readJSONFieldText(op.Get("extra")); ok {
		if err := json.Unmarshal([]byte(rawExtra), &extra); err != nil {
			return pStyle, oStyle, pathExtraStyle{}, false, fmt.Errorf("invalid path extra style: %w", err)
		}
		hasExtra = extra.Opacity != nil || extra.Alpha != nil || extra.FillGradient != nil || extra.StrokeGradient != nil
	}
	if f, ok, err := readFiniteFloat(op.Get("opacity"), "opacity"); err != nil {
		return pStyle, oStyle, pathExtraStyle{}, false, err
	} else if ok {
		clamped := max(0.0, min(1.0, f))
		extra.Opacity = &clamped
		hasExtra = true
	}
	if aField := op.Get("alpha"); !isNilValue(aField) && aField.Type() == platformTypeNumber {
		a := max(0, min(255, aField.Int()))
		extra.Alpha = &a
		hasExtra = true
	}
	if text, ok := readJSONFieldText(op.Get("fillGradient")); ok {
		var g ofdgo.Gradient
		if err := json.Unmarshal([]byte(text), &g); err != nil {
			return pStyle, oStyle, pathExtraStyle{}, false, fmt.Errorf("invalid fillGradient: %w", err)
		}
		extra.FillGradient = &g
		hasExtra = true
	}
	if text, ok := readJSONFieldText(op.Get("strokeGradient")); ok {
		var g ofdgo.Gradient
		if err := json.Unmarshal([]byte(text), &g); err != nil {
			return pStyle, oStyle, pathExtraStyle{}, false, fmt.Errorf("invalid strokeGradient: %w", err)
		}
		extra.StrokeGradient = &g
		hasExtra = true
	}
	return pStyle, oStyle, extra, hasExtra, nil
}

// applyObjectOps 在单次编辑器事务中按序执行多项对象修改，仅触发1次历史记录与1次previewEditor刷新
// 入参: args (page, ops[, options])或单请求对象({page, ops, includeObjects, objectsLite})
// 返回: any editorBatchOpsInfo文档状态、脏对象ID列表及可选对象快照, error 校验或提交错误
func (e *businessEngine) applyObjectOps(args []platformValue) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if len(args) == 0 || isNilValue(args[0]) {
		return nil, fmt.Errorf("missing object batch arguments")
	}
	defaultPage := -1
	var opsVal platformValue
	var optsVal platformValue
	if args[0].Type() == platformTypeObject && !isArrayValue(args[0]) {
		req := args[0]
		if p := req.Get("page"); p.Type() == platformTypeNumber {
			defaultPage = p.Int()
		}
		opsVal = req.Get("ops")
		optsVal = req
	} else {
		if args[0].Type() != platformTypeNumber {
			return nil, fmt.Errorf("invalid page index")
		}
		defaultPage = args[0].Int()
		if len(args) > 1 {
			opsVal = args[1]
		}
		if len(args) > 2 && !isNilValue(args[2]) {
			optsVal = args[2]
		}
	}
	includeObjects := false
	objectsLite := false
	if !isNilValue(optsVal) {
		if optsVal.Type() == platformTypeObject {
			includeObjects = optionalBool(optsVal.Get("includeObjects"))
			objectsLite = optionalBool(optsVal.Get("objectsLite"))
		} else if optsVal.Type() == platformTypeString {
			var parsed struct {
				IncludeObjects bool `json:"includeObjects"`
				ObjectsLite    bool `json:"objectsLite"`
			}
			if err := json.Unmarshal([]byte(optsVal.String()), &parsed); err != nil {
				return nil, fmt.Errorf("invalid batch options: %w", err)
			}
			includeObjects = parsed.IncludeObjects
			objectsLite = parsed.ObjectsLite
		}
	}
	if opsVal.Type() == platformTypeString {
		parsed, err := platformValueFromJSON(opsVal.String())
		if err != nil {
			return nil, fmt.Errorf("invalid ops payload: %w", err)
		}
		opsVal = parsed
	}
	var opItems []platformValue
	if isArrayValue(opsVal) {
		n := opsVal.Length()
		opItems = make([]platformValue, n)
		for i := range n {
			opItems[i] = opsVal.Index(i)
		}
	}
	if len(opItems) == 0 {
		return nil, fmt.Errorf("ops list is empty")
	}
	tracker := &batchOpTracker{
		dirtySet:       make(map[string]bool),
		pageSet:        make(map[int]bool),
		dirtyByPage:    make(map[int][]string),
		dirtyByPageSet: make(map[int]map[string]bool),
	}
	revision := e.currentEditor.Revision()
	fontRevision := e.currentEditor.FontRevision()
	appliedOps := 0
	if err := e.currentEditor.Transaction(func(*ofdgo.Editor) error {
		for idx, opVal := range opItems {
			if isNilValue(opVal) || opVal.Type() != platformTypeObject {
				return fmt.Errorf("op[%d] must be an object", idx)
			}
			if err := e.executeSingleObjectOp(defaultPage, opVal, tracker); err != nil {
				return fmt.Errorf("op[%d]: %w", idx, err)
			}
			appliedOps++
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var info editorInfo
	if e.currentEditor.Revision() == revision && e.currentEditor.FontRevision() == fontRevision {
		info = e.editorSummary()
	} else {
		var err error
		info, err = e.previewEditor(e.currentEditor, e.currentSession.Renderer.RenderAnnotations())
		if err != nil {
			return nil, err
		}
	}
	respPage := defaultPage
	if respPage < 0 && len(tracker.dirtyPages) > 0 {
		respPage = tracker.dirtyPages[0]
	}
	dirtyIDs := tracker.dirtyIDs
	if dirtyIDs == nil {
		dirtyIDs = []string{}
	}
	resp := editorBatchOpsInfo{
		editorInfo:     info,
		PageIndex:      respPage,
		SelectedIDs:    tracker.currentIDs,
		DirtyObjectIDs: dirtyIDs,
		DirtyPages:     tracker.dirtyPages,
		AppliedOps:     appliedOps,
		IDMap:          tracker.idMap,
	}
	if includeObjects && len(tracker.dirtyPages) > 0 {
		collected := make([]any, 0, len(dirtyIDs))
		for _, pageIdx := range tracker.dirtyPages {
			if pageIdx < 0 {
				continue
			}
			pageDirty := tracker.dirtyByPage[pageIdx]
			if len(pageDirty) == 0 {
				continue
			}
			if objectsLite {
				allLite, _, err := e.editorObjectsLiteFiltered(pageIdx, pageObjectsFilter{})
				if err != nil {
					continue
				}
				want := make(map[string]bool, len(pageDirty))
				for _, id := range pageDirty {
					want[id] = true
				}
				for _, item := range allLite {
					if m, ok := item.(map[string]any); ok {
						if id, _ := m["id"].(string); want[id] {
							copied := make(map[string]any, len(m)+1)
							for k, v := range m {
								copied[k] = v
							}
							copied["pageIndex"] = pageIdx
							collected = append(collected, copied)
						}
					}
				}
			} else if details, err := e.objectDetailList(pageIdx, pageDirty); err == nil {
				for _, item := range details {
					if m, ok := item.(map[string]any); ok {
						m["pageIndex"] = pageIdx
					}
					collected = append(collected, item)
				}
			}
		}
		resp.Objects = collected
	}
	return resp, nil
}

// executeSingleObjectOp 在活跃事务内执行单条platformValue形式的对象修改操作
// 入参: defaultPage 默认页码, op 操作对象, tracker 选区与脏集合追踪器
// 返回: error 执行错误
func (e *businessEngine) executeSingleObjectOp(defaultPage int, op platformValue, tracker *batchOpTracker) error {
	opName := strings.TrimSpace(optionalString(op.Get("op")))
	if opName == "" {
		opName = strings.TrimSpace(optionalString(op.Get("type")))
	}
	if opName == "" {
		return fmt.Errorf("missing op name")
	}
	page := defaultPage
	if p := op.Get("page"); p.Type() == platformTypeNumber {
		page = p.Int()
	}
	if page < 0 {
		return fmt.Errorf("missing page index")
	}
	explicitIDs := e.parseOpObjectIDs(op, nil)
	var ids []string
	if len(explicitIDs) > 0 {
		var err error
		ids, err = tracker.resolveTargetIDs(explicitIDs)
		if err != nil {
			return err
		}
	} else {
		ids = slices.Clone(tracker.currentIDs)
	}
	if len(ids) == 0 {
		return fmt.Errorf("missing target object id")
	}
	rawScope := strings.TrimSpace(optionalString(op.Get("scope")))
	explicitScope := ""
	if rawScope != "" {
		if len(tracker.steps) == 0 {
			explicitScope = tracker.resolveID(rawScope)
		} else {
			var alive bool
			explicitScope, alive = tracker.resolveIDState(rawScope)
			if !alive || explicitScope == "" {
				return fmt.Errorf("scope %q no longer exists", rawScope)
			}
		}
	}
	scope := resolveObjectOpScope(ids, explicitScope)
	tracker.currentIDs = slices.Clone(ids)
	switch strings.ToLower(opName) {
	case "text", "updatetext":
		if err := e.applyBatchTextOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "styletext":
		if err := e.applyBatchStyleTextOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "formattext":
		if err := e.applyBatchFormatTextOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "styletextfonts":
		if err := e.applyBatchStyleTextFontsOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "layouttext", "layouttexts":
		if err := e.applyBatchLayoutTextOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "richtext", "saverichtext":
		newID, err := e.applyBatchRichTextOp(page, ids[0], op)
		if err != nil {
			return err
		}
		if newID != "" && newID != ids[0] {
			tracker.applyStep(page, batchIDStep{remap: map[string]string{ids[0]: newID}}, []string{newID}, []string{newID}, true)
		} else {
			tracker.recordDirty(page, ids[:1])
		}
		return nil
	case "commitparagraph":
		selected, step, err := e.applyBatchCommitParagraphOp(page, ids, op)
		if err != nil {
			return err
		}
		tracker.applyStep(page, step, selected, selected, true)
		return nil
	case "paint", "pathstyle", "updatepathstyle":
		if err := e.applyBatchPaintOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "style", "appearance", "styleobjects":
		if err := e.applyBatchStyleOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "visible", "setvisible":
		visField := op.Get("visible")
		if visField.Type() != platformTypeBoolean {
			return fmt.Errorf("missing visible boolean")
		}
		if err := e.applyBatchVisibleOp(page, ids, scope, visField.Bool()); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "actions", "changeactions":
		if err := e.applyBatchActionsOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "image", "replaceimage":
		newID, err := e.applyBatchReplaceImageOp(page, ids, scope, op)
		if err != nil {
			return err
		}
		if newID != "" && newID != ids[0] {
			tracker.applyStep(page, batchIDStep{remap: map[string]string{ids[0]: newID}}, []string{newID}, []string{newID}, true)
		} else {
			tracker.recordDirty(page, ids[:1])
		}
		return nil
	case "crop", "cropimage":
		if err := e.applyBatchCropImageOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids[:1])
		return nil
	case "resetcrop", "resetimagecrop":
		if err := e.applyBatchResetCropOp(page, ids, scope); err != nil {
			return err
		}
		tracker.recordDirty(page, ids[:1])
		return nil
	case "fit", "fitimage":
		if err := e.applyBatchFitImageOp(page, ids, scope, optionalString(op.Get("fit"))); err != nil {
			return err
		}
		tracker.recordDirty(page, ids[:1])
		return nil
	case "barcode", "updatebarcode":
		if err := e.applyBatchBarcodeOp(page, ids, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "reshape", "reshapeobject":
		if err := e.applyBatchReshapeOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids[:1])
		return nil
	case "line", "reshapeline":
		if err := e.applyBatchReshapeLineOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids[:1])
		return nil
	case "resize", "resizeobjects":
		if err := e.applyBatchResizeOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "transform", "move", "transformobjects", "transformobject":
		if err := e.applyBatchTransformOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "matrix", "transformmatrix":
		if err := e.applyBatchMatrixOp(page, ids, scope, op); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "rotate", "rotateobjects":
		angle, ok, err := readFiniteFloat(op.Get("angle"), "angle")
		if err != nil || !ok {
			if err != nil {
				return err
			}
			return fmt.Errorf("missing angle")
		}
		if err := e.applyBatchRotateOp(page, ids, scope, angle); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "flip", "flipobjects":
		axis := strings.TrimSpace(optionalString(op.Get("axis")))
		if axis == "" {
			axis = strings.TrimSpace(optionalString(op.Get("flip")))
		}
		if err := e.applyBatchFlipOp(page, ids, scope, axis); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "order", "orderobjects":
		rawOrder := optionalString(op.Get("order"))
		if rawOrder == "" {
			rawOrder = optionalString(op.Get("action"))
		}
		nextIDs, step, err := e.applyBatchOrderOp(page, ids, scope, normalizeObjectOpOrder(rawOrder))
		if err != nil {
			return err
		}
		if len(nextIDs) > 0 {
			tracker.applyStep(page, step, nextIDs, nextIDs, true)
		} else {
			tracker.recordDirty(page, ids)
		}
		return nil
	case "align", "alignobjects", "alignobject":
		dir := strings.TrimSpace(optionalString(op.Get("direction")))
		if dir == "" {
			dir = strings.TrimSpace(optionalString(op.Get("align")))
		}
		if dir == "" {
			dir = strings.TrimSpace(optionalString(op.Get("alignObjects")))
		}
		if err := e.applyBatchAlignOp(page, ids, scope, dir); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "distribute", "distributeobjects":
		axis := strings.TrimSpace(optionalString(op.Get("axis")))
		if axis == "" {
			axis = strings.TrimSpace(optionalString(op.Get("direction")))
		}
		if axis == "" {
			axis = strings.TrimSpace(optionalString(op.Get("distribute")))
		}
		if err := e.applyBatchDistributeOp(page, ids, scope, axis); err != nil {
			return err
		}
		tracker.recordDirty(page, ids)
		return nil
	case "group", "groupobjects":
		nextIDs, step, err := e.applyBatchGroupOp(page, ids, scope, optionalBool(op.Get("ungroup")))
		if err != nil {
			return err
		}
		tracker.applyStep(page, step, nextIDs, nextIDs, true)
		return nil
	case "delete", "deleteobjects", "deleteobject":
		steps, topDeleted, err := e.applyBatchDeleteOp(page, ids, scope)
		if err != nil {
			return err
		}
		for _, step := range steps {
			tracker.applyStep(page, step, nil, nil, false)
		}
		tracker.recordDirty(page, topDeleted)
		tracker.currentIDs = nil
		return nil
	default:
		return fmt.Errorf("unsupported object op %q", opName)
	}
}

// applyBatchTextOp 在事务中修改纯文本对象的内容、字体、字号、颜色与重排标记
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchTextOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	if len(ids) != 1 {
		return fmt.Errorf("text op requires single target id")
	}
	fontData, err := e.readOpBytes(op.Get("fontData"))
	if err != nil {
		return err
	}
	if len(fontData) == 0 {
		fontData, err = e.readOpBytes(op.Get("fontBytes"))
		if err != nil {
			return err
		}
	}
	textField := op.Get("text")
	hasText := !isNilValue(textField) && textField.Type() == platformTypeString
	size, hasSize, err := readFiniteFloat(op.Get("size"), "size")
	if err != nil {
		return err
	}
	if !hasSize {
		size, hasSize, err = readFiniteFloat(op.Get("fontSize"), "fontSize")
		if err != nil {
			return err
		}
	}
	colorField := op.Get("color")
	hasColor := !isNilValue(colorField) && colorField.Type() == platformTypeString && strings.TrimSpace(colorField.String()) != ""
	reflow := optionalBool(op.Get("reflow"))
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		style := ofdgo.TextStyle{Size: size, Reflow: reflow}
		var textPtr *string
		if hasText {
			v := textField.String()
			textPtr = &v
		}
		if len(fontData) > 0 {
			checkStr := ""
			if textPtr != nil {
				checkStr = *textPtr
			} else if obj, objErr := e.editorObjectAt(page, ids[0]); objErr == nil && obj.TextObject != nil {
				checkStr = obj.TextObject.Text()
			}
			if err := e.checkFontGlyphs(fontData, checkStr); err != nil {
				return err
			}
			style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
		}
		if hasColor {
			var fill ofdgo.FillColor
			if err := e.setEditorColor(&fill, colorField.String()); err != nil {
				return err
			}
			style.Color = fill.Value
		}
		if textPtr != nil {
			return e.currentEditor.UpdateCompositeText(page, path, indexes[0], *textPtr, style)
		}
		return e.currentEditor.StyleCompositeText(page, path, indexes, style)
	}
	textValue := ""
	if hasText {
		textValue = textField.String()
	}
	colorHex := ""
	if hasColor {
		colorHex = colorField.String()
	}
	return e.applyTopLevelTextUpdate(page, ids[0], hasText, textValue, fontData, hasSize && size > 0, size, hasColor, colorHex, reflow)
}

// applyBatchStyleTextOp 在事务中批量修改纯文本与富文本的字体、字号和颜色
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchStyleTextOp(page int, ids []string, op platformValue) error {
	size, _, err := readFiniteFloat(op.Get("size"), "size")
	if err != nil {
		return err
	}
	style := ofdgo.TextStyle{Size: size, Reflow: optionalBool(op.Get("reflow"))}
	fontData, err := e.readOpBytes(op.Get("fontData"))
	if err != nil {
		return err
	}
	if len(fontData) == 0 {
		fontData, err = e.readOpBytes(op.Get("fontBytes"))
		if err != nil {
			return err
		}
	}
	if len(fontData) > 0 {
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
		if err := e.checkFontGlyphs(fontData, value.String()); err != nil {
			return err
		}
		style.Font, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
		if err != nil {
			return err
		}
	}
	if c := op.Get("color"); !isNilValue(c) && c.Type() == platformTypeString && strings.TrimSpace(c.String()) != "" {
		var color ofdgo.FillColor
		if err := e.setEditorColor(&color, c.String()); err != nil {
			return err
		}
		style.Color = color.Value
	}
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	return e.currentEditor.StyleTargetsText(page, paths, style)
}

// applyBatchFormatTextOp 在事务中批量更新文字格式增量（粗斜体、下划线、删除线、字号、颜色、背景色）
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchFormatTextOp(page int, ids []string, op platformValue) error {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	var patch ofdgo.TextFormatPatch
	if text, ok := readJSONFieldText(op.Get("patch")); ok {
		if err := json.Unmarshal([]byte(text), &patch); err != nil {
			return err
		}
	} else {
		if size, ok, err := readFiniteFloat(op.Get("size"), "size"); err != nil {
			return err
		} else if ok {
			patch.Size = &size
		}
		if c := op.Get("color"); !isNilValue(c) && c.Type() == platformTypeString {
			v := c.String()
			patch.Color = &v
		}
		if bg := op.Get("background"); !isNilValue(bg) && bg.Type() == platformTypeString {
			v := bg.String()
			patch.Background = &v
		}
		if b := op.Get("bold"); b.Type() == platformTypeBoolean {
			v := b.Bool()
			patch.Bold = &v
		}
		if it := op.Get("italic"); it.Type() == platformTypeBoolean {
			v := it.Bool()
			patch.Italic = &v
		}
		if u := op.Get("underline"); u.Type() == platformTypeBoolean {
			v := u.Bool()
			patch.Underline = &v
		}
		if s := op.Get("strikeout"); s.Type() == platformTypeBoolean {
			v := s.Bool()
			patch.Strikeout = &v
		}
		if sh := op.Get("shadow"); sh.Type() == platformTypeBoolean {
			v := sh.Bool()
			patch.Shadow = &v
		}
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
	if optionalBool(op.Get("reflow")) {
		return e.currentEditor.ReflowTargetsText(page, paths, patch)
	}
	return e.currentEditor.FormatTargetsText(page, paths, patch)
}

// applyBatchStyleTextFontsOp 在事务中批量按款式替换文字字体及粗斜体
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchStyleTextFontsOp(page int, ids []string, op platformValue) error {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	changesText, ok := readJSONFieldText(op.Get("changes"))
	if !ok {
		return fmt.Errorf("missing styleTextFonts changes")
	}
	var changes []ofdgo.TextFontChange
	if err := json.Unmarshal([]byte(changesText), &changes); err != nil {
		return err
	}
	fonts := make(map[string]string)
	input := op.Get("fonts")
	if isArrayValue(input) {
		for i := range input.Length() {
			entry := input.Index(i)
			data, err := e.readOpBytes(entry.Get("data"))
			if err != nil {
				return err
			}
			if err := e.checkFontGlyphs(data, optionalString(entry.Get("text"))); err != nil {
				return err
			}
			fid, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: data}, 0)
			if err != nil {
				return err
			}
			fonts[optionalString(entry.Get("key"))] = fid
		}
	}
	for i := range changes {
		if fid, exists := fonts[changes[i].To.Font]; exists {
			changes[i].To.Font = fid
		}
	}
	return e.currentEditor.StyleTargetsFonts(page, paths, changes, optionalBool(op.Get("reflow")))
}

// applyBatchLayoutTextOp 在事务中批量调整段落排版属性或单对象段落框
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchLayoutTextOp(page int, ids []string, op platformValue) error {
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	var patch struct {
		ofdgo.RichTextParagraph
		Wrap *bool `json:"wrap"`
	}
	if text, ok := readJSONFieldText(op.Get("patch")); ok {
		if err := json.Unmarshal([]byte(text), &patch); err != nil {
			return err
		}
	} else {
		if a := op.Get("align"); a.Type() == platformTypeString {
			patch.Align = a.String()
		}
		if lh, ok, err := readFiniteFloat(op.Get("lineHeight"), "lineHeight"); err != nil {
			return err
		} else if ok {
			patch.LineHeight = &lh
		}
		if ls, ok, err := readFiniteFloat(op.Get("letterSpacing"), "letterSpacing"); err != nil {
			return err
		} else if ok {
			patch.LetterSpacing = &ls
		}
		if li, ok, err := readFiniteFloat(op.Get("leftIndent"), "leftIndent"); err != nil {
			return err
		} else if ok {
			patch.LeftIndent = &li
		}
		if ri, ok, err := readFiniteFloat(op.Get("rightIndent"), "rightIndent"); err != nil {
			return err
		} else if ok {
			patch.RightIndent = &ri
		}
		if fi, ok, err := readFiniteFloat(op.Get("firstLineIndent"), "firstLineIndent"); err != nil {
			return err
		} else if ok {
			patch.FirstLineIndent = &fi
		}
		if w := op.Get("wrap"); w.Type() == platformTypeBoolean {
			v := w.Bool()
			patch.Wrap = &v
		}
	}
	return e.currentEditor.LayoutTargetsText(page, paths, patch.RichTextParagraph, patch.Wrap)
}

// applyBatchRichTextOp 在事务中保存或重排富文本对象
// 入参: page 页码, id 对象ID, op 操作对象
// 返回: string 目标对象ID, error 执行错误
func (e *businessEngine) applyBatchRichTextOp(page int, id string, op platformValue) (string, error) {
	modelField := op.Get("model")
	if isNilValue(modelField) {
		modelField = op.Get("richText")
	}
	modelText, ok := readJSONFieldText(modelField)
	if !ok {
		return "", fmt.Errorf("missing richText model")
	}
	var value ofdgo.RichText
	if err := json.Unmarshal([]byte(modelText), &value); err != nil {
		return "", err
	}
	for i := range value.Runs {
		format := &value.Runs[i].Format
		for _, field := range []*string{&format.Color, &format.Background} {
			parsed, err := parseBrowserRGB(*field)
			if err != nil {
				return "", err
			}
			*field = parsed
		}
	}
	if fonts := op.Get("fonts"); !isNilValue(fonts) && isArrayValue(fonts) {
		data := make(map[string][]byte, fonts.Length())
		for i := range fonts.Length() {
			entry := fonts.Index(i)
			key := optionalString(entry.Get("key"))
			if key == "" || data[key] != nil {
				return "", fmt.Errorf("invalid rich text font key")
			}
			raw, err := e.readOpBytes(entry.Get("data"))
			if err != nil {
				return "", err
			}
			data[key] = raw
		}
		imported, err := e.currentEditor.ImportRichText(value, data)
		if err != nil {
			return "", err
		}
		value = imported
	}
	path, err := e.compositePath(id)
	if err != nil {
		return "", err
	}
	if optionalBool(op.Get("reflow")) {
		return id, e.currentEditor.ReflowRichText(page, path, value)
	}
	offset, _, err := readFiniteFloat(op.Get("frameOffset"), "frameOffset")
	if err != nil {
		return "", err
	}
	width, _, err := readFiniteFloat(op.Get("frameWidth"), "frameWidth")
	if err != nil {
		return "", err
	}
	if optionalBool(op.Get("shiftFollowing")) {
		return id, e.currentEditor.UpdateTargetRichTextFlow(page, path, value, offset, width)
	}
	return id, e.currentEditor.UpdateTargetRichText(page, path, value, offset, width)
}

// applyBatchCommitParagraphOp 在事务中提交聚合段落流式富文本并返回保留的对象选区与索引变换
// 入参: page 页码, ids 段落成员ID列表, op 操作对象
// 返回: []string 保留选区ID列表, batchIDStep 结构变换规则, error 执行错误
func (e *businessEngine) applyBatchCommitParagraphOp(page int, ids []string, op platformValue) ([]string, batchIDStep, error) {
	selection, err := e.readTextSelection(ids)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	modelField := op.Get("model")
	if isNilValue(modelField) {
		modelField = op.Get("richText")
	}
	modelText, ok := readJSONFieldText(modelField)
	if !ok {
		return nil, batchIDStep{}, fmt.Errorf("missing paragraph richText model")
	}
	var value ofdgo.RichText
	if err := json.Unmarshal([]byte(modelText), &value); err != nil {
		return nil, batchIDStep{}, err
	}
	for i := range value.Runs {
		format := &value.Runs[i].Format
		for _, field := range []*string{&format.Color, &format.Background} {
			parsed, err := parseBrowserRGB(*field)
			if err != nil {
				return nil, batchIDStep{}, err
			}
			*field = parsed
		}
	}
	if fonts := op.Get("fonts"); !isNilValue(fonts) && isArrayValue(fonts) {
		data := make(map[string][]byte, fonts.Length())
		for i := range fonts.Length() {
			entry := fonts.Index(i)
			key := optionalString(entry.Get("key"))
			if key == "" || data[key] != nil {
				return nil, batchIDStep{}, fmt.Errorf("invalid rich text font key")
			}
			raw, err := e.readOpBytes(entry.Get("data"))
			if err != nil {
				return nil, batchIDStep{}, err
			}
			data[key] = raw
		}
		imported, err := e.currentEditor.ImportRichText(value, data)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		value = imported
	}
	frameBox, hasFrame, err := readBoxFromOp(op, "frame")
	if err != nil {
		return nil, batchIDStep{}, err
	}
	if !hasFrame {
		return nil, batchIDStep{}, fmt.Errorf("missing paragraph frame")
	}
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	origin := ofdgo.Point{X: frameBox.X + pageBox.X, Y: frameBox.Y + pageBox.Y}
	analysis, err := e.currentEditor.AnalyzeTextSelection(page, selection)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	edit := ofdgo.TextSelectionEdit{Reflow: &value, Width: frameBox.W, Origin: &origin, ShiftFollowing: optionalBool(op.Get("shiftFollowing"))}
	if err := e.currentEditor.UpdateTextSelection(page, analysis.Selection, edit); err != nil {
		return nil, batchIDStep{}, err
	}
	first := analysis.Parts[0]
	if analysis.Selection.Root == nil {
		var exact map[string]string
		for _, id := range ids {
			if id != first.ID {
				if exact == nil {
					exact = make(map[string]string, len(ids))
				}
				exact[id] = first.ID
			}
		}
		return []string{first.ID}, batchIDStep{exactOnly: exact}, nil
	}
	key := ids[0][:strings.LastIndex(ids[0], "/")]
	keptIndex := first.Index
	removed := make(map[int]bool, len(analysis.Parts)-1)
	for _, part := range analysis.Parts[1:] {
		removed[part.Index] = true
		if part.Index < first.Index {
			keptIndex--
		}
	}
	keptID := fmt.Sprintf("%s/%d", key, keptIndex)
	if len(removed) == 0 {
		return []string{keptID}, batchIDStep{}, nil
	}
	parentPath, err := e.compositePath(key)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	afterCount, err := e.currentEditor.CompositeObjectCount(page, parentPath)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	beforeTotal := afterCount + len(removed)
	exact := make(map[string]string, len(removed))
	for idx := range removed {
		exact[key+"/"+strconv.Itoa(idx)] = keptID
	}
	var remap map[string]string
	shift := 0
	for i := range beforeTotal {
		if removed[i] {
			shift++
			continue
		}
		if shift > 0 {
			if remap == nil {
				remap = make(map[string]string)
			}
			remap[key+"/"+strconv.Itoa(i)] = key + "/" + strconv.Itoa(i-shift)
		}
	}
	return []string{keptID}, batchIDStep{remap: remap, exactOnly: exact}, nil
}

// objectLocalBoxAt 读取指定对象用于渐变坐标计算的局部边界，失败时回退默认100毫米方框
// 入参: page 零基页码, id 对象标识
// 返回: ofdgo.Box 局部边界范围
func (e *businessEngine) objectLocalBoxAt(page int, id string) ofdgo.Box {
	if obj, err := e.editorObjectAt(page, id); err == nil {
		return objectLocalPaintBox(obj, ofdgo.Box{})
	}
	return ofdgo.Box{W: 100, H: 100}
}

// applyBatchPaintOp 在事务中更新顶层、复合或跨容器选区的描边、填充、渐变与透明度
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchPaintOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	pStyle, oStyle, extra, hasExtra, err := e.parseBatchPaint(op)
	if err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		if hasExtra && (extra.FillGradient != nil || extra.StrokeGradient != nil) {
			for i, idx := range indexes {
				itemStyle := oStyle
				localBox := e.objectLocalBoxAt(page, ids[i])
				if err := e.applyObjectExtraStyle(e.currentEditor, &itemStyle, extra, localBox); err != nil {
					return err
				}
				if err := e.currentEditor.StyleCompositeObjects(page, path, []int{idx}, itemStyle); err != nil {
					return err
				}
			}
			return nil
		}
		if hasExtra {
			if err := e.applyObjectExtraStyle(e.currentEditor, &oStyle, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
				return err
			}
		}
		return e.currentEditor.StyleCompositeObjects(page, path, indexes, oStyle)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		if hasExtra && (extra.FillGradient != nil || extra.StrokeGradient != nil) {
			for i, p := range paths {
				itemStyle := oStyle
				localBox := e.objectLocalBoxAt(page, ids[i])
				if err := e.applyObjectExtraStyle(e.currentEditor, &itemStyle, extra, localBox); err != nil {
					return err
				}
				if err := e.currentEditor.StyleTargets(page, []ofdgo.ObjectPath{p}, itemStyle); err != nil {
					return err
				}
			}
			return nil
		}
		if hasExtra {
			if err := e.applyObjectExtraStyle(e.currentEditor, &oStyle, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
				return err
			}
		}
		return e.currentEditor.StyleTargets(page, paths, oStyle)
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
			if err := e.applyPathExtraStyle(e.currentEditor, &pStyle, extra, ofdgo.Box{W: 1, H: 1}); err != nil {
				return err
			}
		}
		return e.currentEditor.UpdatePathStyle(page, ids, pStyle)
	}
	for _, id := range ids {
		itemStyle := pStyle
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
			if err := e.applyPathExtraStyle(e.currentEditor, &itemStyle, itemExtra, localBox); err != nil {
				return err
			}
		}
		if isOpen {
			fill, stroke := false, true
			itemStyle.Fill, itemStyle.FillColor, itemStyle.Stroke = &fill, nil, &stroke
		}
		if err := e.currentEditor.UpdatePathStyle(page, []string{id}, itemStyle); err != nil {
			return err
		}
	}
	return nil
}

// applyBatchStyleOp 在事务中应用对象外观、透明度、虚线、图片边框与点击链接
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchStyleOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	appearance, err := e.parseBatchAppearance(op)
	if err != nil {
		return err
	}
	if err := e.prepareObjectAppearance(&appearance); err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.ApplyCompositeAppearance(page, path, indexes, appearance)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		if appearance.SetLink || appearance.Border != nil || appearance.FillPattern != nil || appearance.StrokePattern != nil {
			return e.applySelectionAppearance(page, paths, appearance)
		}
		return e.currentEditor.StyleTargets(page, paths, appearance.Style)
	}
	return e.currentEditor.ApplyAppearance(page, ids, appearance)
}

// applySelectionAppearance 在跨容器选区上原子应用含链接、图片边框或图案布局的完整外观增量
// 入参: page 零基页码, paths 目标对象路径切片, appearance 完整外观增量
// 返回: error 路径校验或外观应用错误
func (e *businessEngine) applySelectionAppearance(page int, paths []ofdgo.ObjectPath, appearance ofdgo.ObjectAppearance) error {
	var objects, annotations []string
	var groups []batchAppearanceGroup
	for i, path := range paths {
		kinds := 0
		if path.ID != "" {
			kinds++
		}
		if path.Template != "" {
			kinds++
		}
		if path.Annotation != "" {
			kinds++
		}
		if path.Signature != "" || kinds != 1 || path.Template != "" && len(path.Children) == 0 || slices.ContainsFunc(path.Children, func(index int) bool { return index < 0 }) {
			return fmt.Errorf("选区包含不支持设置外观的对象路径")
		}
		for _, other := range paths[:i] {
			length := min(len(path.Children), len(other.Children))
			if path.ID == other.ID && path.Template == other.Template && path.Annotation == other.Annotation && slices.Equal(path.Children[:length], other.Children[:length]) {
				return fmt.Errorf("选区对象路径存在重叠")
			}
		}
		if len(path.Children) == 0 {
			if path.Annotation != "" {
				annotations = append(annotations, path.Annotation)
			} else {
				objects = append(objects, path.ID)
			}
			continue
		}
		index := path.Children[len(path.Children)-1]
		parent := ofdgo.ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
		groupIdx := slices.IndexFunc(groups, func(group batchAppearanceGroup) bool {
			return parent.ID == group.path.ID && parent.Template == group.path.Template && parent.Annotation == group.path.Annotation && slices.Equal(parent.Children, group.path.Children)
		})
		if groupIdx < 0 {
			groups = append(groups, batchAppearanceGroup{path: parent, indexes: []int{index}})
		} else {
			groups[groupIdx].indexes = append(groups[groupIdx].indexes, index)
		}
	}
	return e.currentEditor.Transaction(func(editor *ofdgo.Editor) error {
		for _, group := range groups {
			if err := editor.ApplyCompositeAppearance(page, group.path, group.indexes, appearance); err != nil {
				return err
			}
		}
		if len(objects) != 0 {
			if err := editor.ApplyAppearance(page, objects, appearance); err != nil {
				return err
			}
		}
		for _, id := range annotations {
			path := ofdgo.ObjectPath{Annotation: id}
			count, err := editor.CompositeObjectCount(page, path)
			if err != nil {
				return err
			}
			if count == 0 {
				return fmt.Errorf("批注%q不包含可设置外观的成员", id)
			}
			indexes := make([]int, count)
			for i := range indexes {
				indexes[i] = i
			}
			if err := editor.ApplyCompositeAppearance(page, path, indexes, appearance); err != nil {
				return err
			}
		}
		return nil
	})
}

// applyBatchVisibleOp 在事务中修改顶层对象、复合子路径、模板及批注路径的显隐状态
// 入参: page 页码, ids 对象ID列表, scope 作用域, visible 目标可见状态
// 返回: error 执行错误
func (e *businessEngine) applyBatchVisibleOp(page int, ids []string, scope objectOpScope, visible bool) error {
	alpha := 0
	if visible {
		alpha = 255
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.StyleCompositeObjects(page, path, indexes, ofdgo.ObjectStyle{Alpha: &alpha})
	}
	if scope.mode == "selection" {
		var topIDs []string
		var scopedIDs []string
		for _, id := range ids {
			if strings.HasPrefix(id, "signature:") {
				return fmt.Errorf("signature %q does not support visible", id)
			}
			if strings.Contains(id, "/") || strings.HasPrefix(id, "annotation:") || strings.HasPrefix(id, "template:") {
				scopedIDs = append(scopedIDs, id)
			} else {
				topIDs = append(topIDs, id)
			}
		}
		for _, id := range topIDs {
			object, err := e.currentEditor.Object(page, id)
			if err != nil {
				return err
			}
			if err := setGraphicObjectVisible(&object, visible); err != nil {
				return err
			}
			if err := e.currentEditor.UpdateObject(page, id, object); err != nil {
				return err
			}
		}
		if len(scopedIDs) > 0 {
			paths, err := e.editorTargetPaths(scopedIDs)
			if err != nil {
				return err
			}
			if err := e.currentEditor.StyleTargets(page, paths, ofdgo.ObjectStyle{Alpha: &alpha}); err != nil {
				return err
			}
		}
		return nil
	}
	for _, id := range ids {
		object, err := e.currentEditor.Object(page, id)
		if err != nil {
			return err
		}
		if err := setGraphicObjectVisible(&object, visible); err != nil {
			return err
		}
		if err := e.currentEditor.UpdateObject(page, id, object); err != nil {
			return err
		}
	}
	return nil
}

// applyBatchActionsOp 在事务中替换指定对象列表的动作集合
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchActionsOp(page int, ids []string, op platformValue) error {
	actionsText, ok := readJSONFieldText(op.Get("actions"))
	if !ok {
		return fmt.Errorf("missing actions payload")
	}
	var actions []ofdgo.Action
	if err := json.Unmarshal([]byte(actionsText), &actions); err != nil {
		return err
	}
	for i := range actions {
		if actions[i].Goto != nil && actions[i].Goto.Dest != nil {
			*actions[i].Goto.Dest = e.pageDestFromViewport(*actions[i].Goto.Dest)
		}
	}
	if err := e.currentEditor.ValidateActionTargets(e.operationContext(), actions); err != nil {
		return err
	}
	for _, id := range ids {
		if strings.HasPrefix(id, "template:") || strings.Contains(id, "/") {
			path, pathErr := e.compositePath(id)
			if pathErr != nil {
				return pathErr
			}
			if len(path.Children) == 0 {
				return fmt.Errorf("composite action update requires a member index")
			}
			parent := ofdgo.ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
			if err := e.currentEditor.SetCompositeObjectActions(page, parent, []int{path.Children[len(path.Children)-1]}, actions); err != nil {
				return err
			}
			continue
		}
		if err := e.currentEditor.SetObjectActions(page, []string{id}, actions); err != nil {
			return err
		}
	}
	return nil
}

// applyBatchReplaceImageOp 在事务中替换图片或签章外观图片
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: string 替换后的对象标识, error 执行错误
func (e *businessEngine) applyBatchReplaceImageOp(page int, ids []string, scope objectOpScope, op platformValue) (string, error) {
	if len(ids) != 1 {
		return "", fmt.Errorf("replaceImage requires single target id")
	}
	data, err := e.readOpBytes(op.Get("data"))
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		data, err = e.readOpBytes(op.Get("bytes"))
		if err != nil {
			return "", err
		}
	}
	if len(data) == 0 {
		return "", fmt.Errorf("missing image bytes")
	}
	fit := optionalString(op.Get("fit"))
	id := ids[0]
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return "", err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return "", err
		}
		return id, e.currentEditor.ReplaceCompositeImage(page, path, indexes[0], data, fit)
	}
	if strings.HasPrefix(id, "signature:") {
		stampPath, err := parseSignatureStampPath(id)
		if err != nil {
			return "", err
		}
		return e.currentEditor.ReplaceSignatureStampWithImage(page, stampPath, data, fit)
	}
	return id, e.currentEditor.ReplaceImage(page, id, data, fit)
}

// applyBatchCropImageOp 在事务中裁剪图片或签章
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchCropImageOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	if len(ids) != 1 {
		return fmt.Errorf("crop requires single target id")
	}
	rawBox, hasBox, err := readBoxFromOp(op, "crop")
	if err != nil {
		return err
	}
	if !hasBox {
		rawBox, hasBox, err = readBoxFromOp(op, "box")
		if err != nil {
			return err
		}
	}
	if !hasBox {
		return fmt.Errorf("missing crop box")
	}
	box, err := e.pageBoxFromViewport(page, rawBox)
	if err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.CropCompositeImage(page, path, indexes[0], box)
	}
	id := ids[0]
	if strings.HasPrefix(id, "signature:") {
		stampPath, err := parseSignatureStampPath(id)
		if err != nil {
			return err
		}
		return e.currentEditor.CropSignatureStamp(page, stampPath, box)
	}
	return e.currentEditor.CropImage(page, id, box)
}

// applyBatchResetCropOp 在事务中还原图片或签章裁剪
// 入参: page 页码, ids 对象ID列表, scope 作用域
// 返回: error 执行错误
func (e *businessEngine) applyBatchResetCropOp(page int, ids []string, scope objectOpScope) error {
	if len(ids) != 1 {
		return fmt.Errorf("resetCrop requires single target id")
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.ResetCompositeImageCrop(page, path, indexes[0])
	}
	id := ids[0]
	if strings.HasPrefix(id, "signature:") {
		stampPath, err := parseSignatureStampPath(id)
		if err != nil {
			return err
		}
		return e.currentEditor.ResetSignatureStampCrop(page, stampPath)
	}
	return e.currentEditor.ResetImageCrop(page, id)
}

// applyBatchFitImageOp 在事务中调整图片框适应方式
// 入参: page 页码, ids 对象ID列表, scope 作用域, fit 适配方式
// 返回: error 执行错误
func (e *businessEngine) applyBatchFitImageOp(page int, ids []string, scope objectOpScope, fit string) error {
	if len(ids) != 1 {
		return fmt.Errorf("fit requires single target id")
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.FitCompositeImage(page, path, indexes[0], fit)
	}
	return e.currentEditor.FitImage(page, ids[0], fit)
}

// applyBatchBarcodeOp 在事务中更新条码选项及可选边界框
// 入参: page 页码, ids 对象ID列表, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchBarcodeOp(page int, ids []string, op platformValue) error {
	var opts ofdgo.BarcodeOptions
	if text, ok := readJSONFieldText(op.Get("options")); ok {
		if err := json.Unmarshal([]byte(text), &opts); err != nil {
			return err
		}
	} else {
		opts.Kind = ofdgo.BarcodeKind(optionalString(op.Get("kind")))
		if opts.Kind == "" {
			opts.Kind = ofdgo.BarcodeKind(optionalString(op.Get("barcodeKind")))
		}
		opts.Content = optionalString(op.Get("content"))
		if opts.Content == "" {
			opts.Content = optionalString(op.Get("barcodeContent"))
		}
		opts.ErrorLevel = optionalString(op.Get("errorLevel"))
		if st := op.Get("showText"); st.Type() == platformTypeBoolean {
			opts.ShowText = st.Bool()
		}
		opts.Foreground = optionalString(op.Get("foreground"))
		opts.Background = optionalString(op.Get("background"))
	}
	rawBox, hasBox, err := readBoxFromOp(op, "box")
	if err != nil {
		return err
	}
	var boxPtr *ofdgo.Box
	if hasBox && rawBox.W > 0 && rawBox.H > 0 {
		box, err := e.pageBoxFromViewport(page, rawBox)
		if err != nil {
			return err
		}
		boxPtr = &box
	}
	for _, id := range ids {
		if err := e.currentEditor.UpdateBarcode(page, id, boxPtr, opts); err != nil {
			return err
		}
	}
	return nil
}

// applyBatchReshapeOp 在事务中重塑基本图形或定向框架尺寸
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchReshapeOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	if len(ids) != 1 {
		return fmt.Errorf("reshape requires single target id")
	}
	rawBox, hasBox, err := readBoxFromOp(op, "box")
	if err != nil {
		return err
	}
	if !hasBox {
		return fmt.Errorf("missing reshape box")
	}
	localFrame := optionalBool(op.Get("frame"))
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		if localFrame {
			return e.currentEditor.ReshapeCompositeFrame(page, path, indexes[0], rawBox)
		}
		box, err := e.pageBoxFromViewport(page, rawBox)
		if err != nil {
			return err
		}
		return e.currentEditor.ReshapeCompositeObject(page, path, indexes[0], box)
	}
	object, err := e.currentEditor.Object(page, ids[0])
	if err != nil {
		return err
	}
	if object.Type != "PathObject" || object.PathObject == nil {
		return fmt.Errorf("object is not a path")
	}
	var reshaped ofdgo.PathObject
	if localFrame {
		reshaped, err = object.PathObject.ReshapeFrame(rawBox)
	} else {
		var box ofdgo.Box
		box, err = e.pageBoxFromViewport(page, rawBox)
		if err == nil {
			reshaped, err = object.PathObject.Reshape(box)
		}
	}
	if err != nil {
		return err
	}
	object.PathObject = &reshaped
	return e.currentEditor.UpdateObject(page, ids[0], object)
}

// applyBatchReshapeLineOp 在事务中重塑直线端点与箭头类型
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchReshapeLineOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	if len(ids) != 1 {
		return fmt.Errorf("line reshape requires single target id")
	}
	rawBox, hasBox, err := readBoxFromOp(op, "box")
	if err != nil {
		return err
	}
	if !hasBox {
		return fmt.Errorf("missing line box")
	}
	kind := optionalString(op.Get("shapeKind"))
	if kind == "" {
		kind = optionalString(op.Get("kind"))
	}
	box, err := e.pageBoxFromViewport(page, rawBox)
	if err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.ReshapeCompositeLine(page, path, indexes[0], ofdgo.ShapeKind(kind), box)
	}
	object, err := e.currentEditor.Object(page, ids[0])
	if err != nil {
		return err
	}
	if object.Type != "PathObject" || object.PathObject == nil {
		return fmt.Errorf("object is not a path")
	}
	reshaped, err := object.PathObject.ReshapeLine(ofdgo.ShapeKind(kind), box)
	if err != nil {
		return err
	}
	object.PathObject = &reshaped
	return e.currentEditor.UpdateObject(page, ids[0], object)
}

// applyBatchResizeOp 在事务中缩放对象或选区至目标边界框
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchResizeOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	rawBox, hasBox, err := readBoxFromOp(op, "box")
	if err != nil {
		return err
	}
	if !hasBox {
		return fmt.Errorf("missing resize box")
	}
	box, err := e.pageBoxFromViewport(page, rawBox)
	if err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.ResizeCompositeObjects(page, path, indexes, box)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.ResizeTargets(page, paths, box)
	}
	return e.currentEditor.ResizeObjects(page, ids, box)
}

// applyBatchTransformOp 在事务中平移并可选等比缩放对象或选区
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchTransformOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	dx, _, err := readFiniteFloat(op.Get("dx"), "dx")
	if err != nil {
		return err
	}
	dy, _, err := readFiniteFloat(op.Get("dy"), "dy")
	if err != nil {
		return err
	}
	scale, hasScale, err := readFiniteFloat(op.Get("scale"), "scale")
	if err != nil {
		return err
	}
	if !hasScale {
		scale = 1
	}
	if scale <= 0 {
		return fmt.Errorf("scale must be positive")
	}
	tdx, tdy, err := e.pageTransformFromViewport(page, dx, dy, scale)
	if err != nil {
		return err
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.TransformCompositeObjects(page, path, indexes, tdx, tdy, scale)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		matrix := ofdgo.NewMatrix(fmt.Sprintf("%g 0 0 %g %g %g", scale, scale, tdx, tdy))
		return e.currentEditor.TransformTargets(page, paths, matrix)
	}
	if len(ids) == 1 {
		return e.currentEditor.TransformObject(page, ids[0], tdx, tdy, scale)
	}
	return e.currentEditor.TransformObjects(page, ids, tdx, tdy, scale)
}

// applyBatchMatrixOp 在事务中施加6元仿射变换矩阵
// 入参: page 页码, ids 对象ID列表, scope 作用域, op 操作对象
// 返回: error 执行错误
func (e *businessEngine) applyBatchMatrixOp(page int, ids []string, scope objectOpScope, op platformValue) error {
	var vals [6]float64
	if mField := op.Get("matrix"); isArrayValue(mField) && mField.Length() >= 6 {
		for i := range 6 {
			f, ok, err := readFiniteFloat(mField.Index(i), "matrix")
			if err != nil || !ok {
				return fmt.Errorf("invalid matrix component")
			}
			vals[i] = f
		}
	} else {
		names := [6]string{"a", "b", "c", "d", "e", "f"}
		for i, name := range names {
			f, ok, err := readFiniteFloat(op.Get(name), name)
			if err != nil || !ok {
				return fmt.Errorf("missing matrix component %s", name)
			}
			vals[i] = f
		}
	}
	matrix := ofdgo.MatrixFromValues(vals)
	pageBox, err := e.editorPageBox(page)
	if err != nil {
		return err
	}
	if pageBox.X != 0 || pageBox.Y != 0 {
		matrix = ofdgo.TranslationMatrix(pageBox.X, pageBox.Y).Multiply(matrix).Multiply(ofdgo.TranslationMatrix(-pageBox.X, -pageBox.Y))
	}
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.TransformCompositeObjectsMatrix(page, path, indexes, matrix)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.TransformTargets(page, paths, matrix)
	}
	return e.currentEditor.TransformObjectsMatrix(page, ids, matrix)
}

// applyBatchRotateOp 在事务中按顺时针角度旋转对象或选区
// 入参: page 页码, ids 对象ID列表, scope 作用域, angle 顺时针角度
// 返回: error 执行错误
func (e *businessEngine) applyBatchRotateOp(page int, ids []string, scope objectOpScope, angle float64) error {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.RotateCompositeObjectsAngle(page, path, indexes, angle)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.RotateTargetsAngle(page, paths, angle)
	}
	return e.currentEditor.RotateObjectsAngle(page, ids, angle)
}

// applyBatchFlipOp 在事务中沿指定轴镜像翻转对象或选区
// 入参: page 页码, ids 对象ID列表, scope 作用域, axis 镜像轴
// 返回: error 执行错误
func (e *businessEngine) applyBatchFlipOp(page int, ids []string, scope objectOpScope, axis string) error {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.FlipCompositeObjects(page, path, indexes, axis)
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return err
		}
		return e.currentEditor.FlipTargets(page, paths, axis)
	}
	return e.currentEditor.FlipObjects(page, ids, axis)
}

// applyBatchOrderOp 在事务中调整绘制图层顺序并返回变化后的复合对象ID列表与同容器兄弟双射置换
// 入参: page 页码, ids 对象ID列表, scope 作用域, action 层级动作
// 返回: []string 变化后的对象ID列表, batchIDStep 同容器兄弟置换规则, error 执行错误
func (e *businessEngine) applyBatchOrderOp(page int, ids []string, scope objectOpScope, action string) ([]string, batchIDStep, error) {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		selected, remapped, err := e.currentEditor.OrderCompositeObjectsMap(page, path, indexes, action)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		nextIDs := make([]string, len(selected))
		for i, idx := range selected {
			nextIDs[i] = scope.scope + "/" + strconv.Itoa(idx)
		}
		var remap map[string]string
		if len(remapped) > 0 {
			remap = make(map[string]string, len(remapped))
			for oldIdx, newIdx := range remapped {
				remap[scope.scope+"/"+strconv.Itoa(oldIdx)] = scope.scope + "/" + strconv.Itoa(newIdx)
			}
		}
		return nextIDs, batchIDStep{remap: remap}, nil
	}
	if scope.mode == "selection" {
		return nil, batchIDStep{}, fmt.Errorf("mixed selection does not support order")
	}
	return nil, batchIDStep{}, e.currentEditor.OrderObjects(page, ids, action)
}

// applyBatchAlignOp 在事务中对齐单对象或选区
// 入参: page 页码, ids 对象ID列表, scope 作用域, direction 对齐方向
// 返回: error 执行错误
func (e *businessEngine) applyBatchAlignOp(page int, ids []string, scope objectOpScope, direction string) error {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.AlignCompositeObjects(page, path, indexes, direction)
	}
	if scope.mode == "top" && len(ids) == 1 && !isSpecialWebUIObjectID(ids[0]) {
		return e.currentEditor.AlignObject(page, ids[0], direction)
	}
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	return e.currentEditor.ArrangeTargets(page, paths, false, direction)
}

// applyBatchDistributeOp 在事务中按指定轴等距分布对象选区
// 入参: page 页码, ids 对象ID列表, scope 作用域, axis 分布轴
// 返回: error 执行错误
func (e *businessEngine) applyBatchDistributeOp(page int, ids []string, scope objectOpScope, axis string) error {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return err
		}
		return e.currentEditor.DistributeCompositeObjects(page, path, indexes, axis)
	}
	paths, err := e.editorTargetPaths(ids)
	if err != nil {
		return err
	}
	return e.currentEditor.ArrangeTargets(page, paths, true, axis)
}

// topObjectDrawOrder 按页面图层绘制顺序返回目标顶层对象标识列表
// 入参: page 零基页码, ids 目标顶层对象标识列表
// 返回: []string 按绘制顺序排列的目标标识列表
func (e *businessEngine) topObjectDrawOrder(page int, ids []string) []string {
	pageContent, err := e.currentEditor.Page(page)
	if err != nil {
		return slices.Clone(ids)
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	ordered := make([]string, 0, len(ids))
	for _, layer := range pageContent.Content.Layer {
		for _, obj := range layer.Objects {
			if id, ok := graphicObjectID(obj); ok && want[id] {
				ordered = append(ordered, id)
			}
		}
	}
	if len(ordered) != len(ids) {
		return slices.Clone(ids)
	}
	return ordered
}

// applyBatchGroupOp 在事务中执行组合或解组并返回新对象ID列表及兄弟索引重映射规则
// 入参: page 页码, ids 对象ID列表, scope 作用域, ungroup 是否解组
// 返回: []string 新对象ID列表, batchIDStep 结构变换规则, error 执行错误
func (e *businessEngine) applyBatchGroupOp(page int, ids []string, scope objectOpScope, ungroup bool) ([]string, batchIDStep, error) {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		if ungroup {
			if len(indexes) != 1 {
				return nil, batchIDStep{}, fmt.Errorf("ungrouping requires one member")
			}
			targetIdx := indexes[0]
			selected, err := e.currentEditor.UngroupCompositeObject(page, path, targetIdx)
			if err != nil {
				return nil, batchIDStep{}, err
			}
			afterCount, err := e.currentEditor.CompositeObjectCount(page, path)
			if err != nil {
				return nil, batchIDStep{}, err
			}
			beforeTotal := afterCount - len(selected) + 1
			delta := len(selected) - 1
			targetID := scope.scope + "/" + strconv.Itoa(targetIdx)
			remap := make(map[string]string, len(selected)+max(0, beforeTotal-targetIdx-1))
			nextIDs := make([]string, len(selected))
			for j, newIdx := range selected {
				newID := scope.scope + "/" + strconv.Itoa(newIdx)
				nextIDs[j] = newID
				remap[targetID+"/"+strconv.Itoa(j)] = newID
			}
			if delta != 0 {
				for i := targetIdx + 1; i < beforeTotal; i++ {
					remap[scope.scope+"/"+strconv.Itoa(i)] = scope.scope + "/" + strconv.Itoa(i+delta)
				}
			}
			return nextIDs, batchIDStep{remap: remap, deleted: map[string]bool{targetID: true}}, nil
		}
		groupIdx, err := e.currentEditor.GroupCompositeObjects(page, path, indexes)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		afterCount, err := e.currentEditor.CompositeObjectCount(page, path)
		if err != nil {
			return nil, batchIDStep{}, err
		}
		beforeTotal := afterCount + len(indexes) - 1
		sorted := slices.Clone(indexes)
		slices.Sort(sorted)
		groupID := scope.scope + "/" + strconv.Itoa(groupIdx)
		exact := make(map[string]string, len(sorted)-1)
		childPrefix := make(map[string]string, len(sorted))
		selectedSet := make(map[int]bool, len(sorted))
		removedSet := make(map[int]bool, len(sorted)-1)
		for k, oldIdx := range sorted {
			oldID := scope.scope + "/" + strconv.Itoa(oldIdx)
			selectedSet[oldIdx] = true
			childPrefix[oldID] = groupID + "/" + strconv.Itoa(k)
			if k > 0 {
				removedSet[oldIdx] = true
				exact[oldID] = groupID
			}
		}
		var remap map[string]string
		shift := 0
		for i := range beforeTotal {
			if removedSet[i] {
				shift++
				continue
			}
			if !selectedSet[i] && shift > 0 {
				if remap == nil {
					remap = make(map[string]string)
				}
				remap[scope.scope+"/"+strconv.Itoa(i)] = scope.scope + "/" + strconv.Itoa(i-shift)
			}
		}
		return []string{groupID}, batchIDStep{remap: remap, exactOnly: exact, childPrefix: childPrefix}, nil
	}
	if scope.mode == "selection" {
		return nil, batchIDStep{}, fmt.Errorf("mixed selection does not support group")
	}
	if ungroup {
		if len(ids) != 1 {
			return nil, batchIDStep{}, fmt.Errorf("ungrouping requires one object")
		}
		newIDs, err := e.currentEditor.UngroupObject(page, ids[0])
		if err != nil {
			return nil, batchIDStep{}, err
		}
		remap := make(map[string]string, len(newIDs))
		for j, childID := range newIDs {
			remap[ids[0]+"/"+strconv.Itoa(j)] = childID
		}
		return newIDs, batchIDStep{remap: remap, deleted: map[string]bool{ids[0]: true}}, nil
	}
	orderedIDs := e.topObjectDrawOrder(page, ids)
	id, err := e.currentEditor.GroupObjects(page, ids)
	if err != nil {
		return nil, batchIDStep{}, err
	}
	exact := make(map[string]string, len(ids))
	for _, oldID := range ids {
		if oldID != "" && oldID != id {
			exact[oldID] = id
		}
	}
	childPrefix := make(map[string]string, len(orderedIDs))
	for k, oldID := range orderedIDs {
		childPrefix[oldID] = id + "/" + strconv.Itoa(k)
	}
	return []string{id}, batchIDStep{exactOnly: exact, childPrefix: childPrefix}, nil
}

// applyBatchDeleteOp 在事务中删除对象或选区并返回按深度有序的结构变换步骤与顶层已删标识
// 入参: page 页码, ids 对象ID列表, scope 作用域
// 返回: []batchIDStep 有序单步变换列表, []string 顶层被删对象标识列表, error 执行错误
func (e *businessEngine) applyBatchDeleteOp(page int, ids []string, scope objectOpScope) ([]batchIDStep, []string, error) {
	if scope.mode == "composite" {
		path, err := e.compositePath(scope.scope)
		if err != nil {
			return nil, nil, err
		}
		indexes, err := e.compositeIndexes(scope.scope, ids)
		if err != nil {
			return nil, nil, err
		}
		if err := e.currentEditor.DeleteCompositeObjects(page, path, indexes); err != nil {
			return nil, nil, err
		}
		afterCount, err := e.currentEditor.CompositeObjectCount(page, path)
		if err != nil {
			return nil, nil, err
		}
		return []batchIDStep{buildCompositeDeleteStep(scope.scope, indexes, afterCount+len(indexes))}, nil, nil
	}
	if scope.mode == "selection" {
		paths, err := e.editorTargetPaths(ids)
		if err != nil {
			return nil, nil, err
		}
		var topDeleted []string
		groupIndex := make(map[string]int)
		var groups []compositeDeleteGroup
		for i, id := range ids {
			if len(paths[i].Children) == 0 {
				topDeleted = append(topDeleted, id)
				continue
			}
			sep := strings.LastIndex(id, "/")
			if sep <= 0 {
				return nil, nil, fmt.Errorf("invalid composite member")
			}
			parentKey := id[:sep]
			idx := paths[i].Children[len(paths[i].Children)-1]
			pos, exists := groupIndex[parentKey]
			if !exists {
				parentPath := ofdgo.ObjectPath{ID: paths[i].ID, Template: paths[i].Template, Annotation: paths[i].Annotation, Children: slices.Clone(paths[i].Children[:len(paths[i].Children)-1])}
				beforeTotal, countErr := e.currentEditor.CompositeObjectCount(page, parentPath)
				if countErr != nil {
					return nil, nil, countErr
				}
				pos = len(groups)
				groupIndex[parentKey] = pos
				groups = append(groups, compositeDeleteGroup{parentKey: parentKey, path: parentPath, beforeTotal: beforeTotal})
			}
			groups[pos].indexes = append(groups[pos].indexes, idx)
		}
		if err := e.currentEditor.DeleteTargets(page, paths); err != nil {
			return nil, nil, err
		}
		slices.SortFunc(groups, func(a, b compositeDeleteGroup) int {
			return len(b.path.Children) - len(a.path.Children)
		})
		steps := make([]batchIDStep, 0, len(groups)+1)
		for _, group := range groups {
			steps = append(steps, buildCompositeDeleteStep(group.parentKey, group.indexes, group.beforeTotal))
		}
		if len(topDeleted) > 0 {
			deleted := make(map[string]bool, len(topDeleted))
			for _, id := range topDeleted {
				deleted[id] = true
			}
			steps = append(steps, batchIDStep{deleted: deleted})
		}
		return steps, topDeleted, nil
	}
	if err := e.currentEditor.DeleteObjects(page, ids); err != nil {
		return nil, nil, err
	}
	deleted := make(map[string]bool, len(ids))
	for _, id := range ids {
		deleted[id] = true
	}
	return []batchIDStep{{deleted: deleted}}, ids, nil
}
