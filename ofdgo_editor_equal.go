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
	"slices"
)

// equalPtr 零分配比较两个可比标量指针的值是否相等
// 入参: a 左指针, b 右指针
// 返回: bool 是否相等
func equalPtr[T comparable](a, b *T) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// equalSliceStrict 严格区分nil与空切片地比较两个可比元素切片
// 入参: a 左切片, b 右切片
// 返回: bool 是否严格相等
func equalSliceStrict[T comparable](a, b []T) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	return slices.Equal(a, b)
}

// equalBytesStrict 严格区分nil与空字节切片地比较两个字节切片
// 入参: a 左切片, b 右切片
// 返回: bool 是否严格相等
func equalBytesStrict(a, b []byte) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	return bytes.Equal(a, b)
}

// equalSliceFuncStrict 严格区分nil与空切片地按比较函数逐项比较切片
// 入参: a 左切片, b 右切片, eq 元素比较函数
// 返回: bool 是否严格相等
func equalSliceFuncStrict[T any](a, b []T, eq func(T, T) bool) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if !eq(a[i], b[i]) {
			return false
		}
	}
	return true
}

// docInfoEqual 零分配比较两份文档元数据DocInfo是否完全一致
// 入参: a 左元数据, b 右元数据
// 返回: bool 是否相等
func docInfoEqual(a, b DocInfo) bool {
	if a.DocID != b.DocID || a.Title != b.Title || a.Author != b.Author || a.Subject != b.Subject || a.Abstract != b.Abstract || a.CreationDate != b.CreationDate || a.ModDate != b.ModDate || a.DocUsage != b.DocUsage || a.Cover != b.Cover || a.Creator != b.Creator || a.CreatorVersion != b.CreatorVersion {
		return false
	}
	if !equalSliceStrict(a.Keywords, b.Keywords) {
		return false
	}
	return customDatasPtrEqual(a.CustomDatas, b.CustomDatas)
}

// customDatasPtrEqual 零分配比较两个自定义数据集合指针是否一致
// 入参: a 左集合, b 右集合
// 返回: bool 是否相等
func customDatasPtrEqual(a, b *CustomDatas) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return equalSliceStrict(a.CustomData, b.CustomData)
}

// permissionsPtrEqual 零分配比较两个权限声明指针是否一致
// 入参: a 左权限, b 右权限
// 返回: bool 是否相等
func permissionsPtrEqual(a, b *Permissions) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return permissionsEqual(*a, *b)
}

// permissionsEqual 零分配比较两个权限声明值是否一致
// 入参: a 左权限, b 右权限
// 返回: bool 是否相等
func permissionsEqual(a, b Permissions) bool {
	return a.Edit == b.Edit && a.Annot == b.Annot && a.Export == b.Export && a.Signature == b.Signature && a.Watermark == b.Watermark && a.PrintScreen == b.PrintScreen && a.Print == b.Print && a.Copies == b.Copies && equalPtr(a.ValidPeriod, b.ValidPeriod)
}

// vPreferencesPtrEqual 零分配比较两个视图首选项指针是否一致
// 入参: a 左首选项, b 右首选项
// 返回: bool 是否相等
func vPreferencesPtrEqual(a, b *VPreferences) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.PageMode == b.PageMode && a.PageLayout == b.PageLayout && a.TabDisplay == b.TabDisplay && a.ZoomMode == b.ZoomMode && equalPtr(a.HideToolbar, b.HideToolbar) && equalPtr(a.HideMenubar, b.HideMenubar) && equalPtr(a.HideWindowUI, b.HideWindowUI) && equalPtr(a.Zoom, b.Zoom)
}

// destPtrEqual 零分配比较两个跳转目标指针是否一致
// 入参: a 左目标, b 右目标
// 返回: bool 是否相等
func destPtrEqual(a, b *Dest) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return editorDestEqual(*a, *b)
}

// editorDestEqual 零分配比较两个跳转目标值是否一致
// 入参: a 左目标, b 右目标
// 返回: bool 是否相等
func editorDestEqual(a, b Dest) bool {
	return a.Type == b.Type && a.PageID == b.PageID && equalPtr(a.Left, b.Left) && equalPtr(a.Right, b.Right) && equalPtr(a.Top, b.Top) && equalPtr(a.Bottom, b.Bottom) && equalPtr(a.Zoom, b.Zoom)
}

// regionPtrEqual 零分配比较两个动作区域指针是否一致
// 入参: a 左区域, b 右区域
// 返回: bool 是否相等
func regionPtrEqual(a, b *Region) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return equalSliceFuncStrict(a.Area, b.Area, func(x, y RegionArea) bool {
		return x.Start == y.Start && equalSliceStrict(x.Command, y.Command)
	})
}

// gotoPtrEqual 零分配比较两个文档内跳转动作指针是否一致
// 入参: a 左跳转, b 右跳转
// 返回: bool 是否相等
func gotoPtrEqual(a, b *Goto) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return destPtrEqual(a.Dest, b.Dest) && equalPtr(a.Bookmark, b.Bookmark)
}

// gotoAPtrEqual 零分配比较两个附件动作指针是否一致
// 入参: a 左附件动作, b 右附件动作
// 返回: bool 是否相等
func gotoAPtrEqual(a, b *GotoA) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.AttachID == b.AttachID && equalPtr(a.NewWindow, b.NewWindow)
}

// soundPtrEqual 零分配比较两个音频动作指针是否一致
// 入参: a 左音频动作, b 右音频动作
// 返回: bool 是否相等
func soundPtrEqual(a, b *Sound) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ResourceID == b.ResourceID && a.Repeat == b.Repeat && a.Synchronous == b.Synchronous && equalPtr(a.Volume, b.Volume)
}

// actionEqual 零分配比较两个动作值是否一致
// 入参: a 左动作, b 右动作
// 返回: bool 是否相等
func actionEqual(a, b Action) bool {
	return a.Event == b.Event && regionPtrEqual(a.Region, b.Region) && gotoPtrEqual(a.Goto, b.Goto) && equalPtr(a.URI, b.URI) && gotoAPtrEqual(a.GotoA, b.GotoA) && soundPtrEqual(a.Sound, b.Sound) && equalPtr(a.Movie, b.Movie)
}

// actionsEqual 零分配严格比较两个动作列表是否一致
// 入参: a 左动作列表, b 右动作列表
// 返回: bool 是否相等
func actionsEqual(a, b []Action) bool {
	return equalSliceFuncStrict(a, b, actionEqual)
}

// shdColorEqual 零分配比较两个渐变颜色值是否一致
// 入参: a 左颜色, b 右颜色
// 返回: bool 是否相等
func shdColorEqual(a, b ShdColor) bool {
	return a.Value == b.Value && a.ColorSpace == b.ColorSpace && equalPtr(a.Index, b.Index) && equalPtr(a.Alpha, b.Alpha)
}

// shdColorPtrEqual 零分配比较两个渐变颜色指针是否一致
// 入参: a 左颜色指针, b 右颜色指针
// 返回: bool 是否相等
func shdColorPtrEqual(a, b *ShdColor) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return shdColorEqual(*a, *b)
}

// shdSegmentEqual 零分配比较两个渐变分段是否一致
// 入参: a 左分段, b 右分段
// 返回: bool 是否相等
func shdSegmentEqual(a, b ShdSegment) bool {
	return a.Position == b.Position && a.positionMissing == b.positionMissing && shdColorEqual(a.Color, b.Color)
}

// shdPointEqual 零分配比较两个网格控制点是否一致
// 入参: a 左控制点, b 右控制点
// 返回: bool 是否相等
func shdPointEqual(a, b ShdPoint) bool {
	return a.X == b.X && a.Y == b.Y && a.EdgeFlag == b.EdgeFlag && shdColorEqual(a.Color, b.Color)
}

// axialShdPtrEqual 零分配比较两个轴向渐变指针是否一致
// 入参: a 左渐变, b 右渐变
// 返回: bool 是否相等
func axialShdPtrEqual(a, b *AxialShd) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.MapType == b.MapType && a.MapUnit == b.MapUnit && a.Extend == b.Extend && a.StartPoint == b.StartPoint && a.EndPoint == b.EndPoint && equalSliceFuncStrict(a.Segment, b.Segment, shdSegmentEqual)
}

// radialShdPtrEqual 零分配比较两个径向渐变指针是否一致
// 入参: a 左渐变, b 右渐变
// 返回: bool 是否相等
func radialShdPtrEqual(a, b *RadialShd) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.MapType == b.MapType && a.MapUnit == b.MapUnit && a.Eccentricity == b.Eccentricity && a.Angle == b.Angle && a.Extend == b.Extend && a.StartPoint == b.StartPoint && a.StartRadius == b.StartRadius && a.EndPoint == b.EndPoint && a.EndRadius == b.EndRadius && equalSliceFuncStrict(a.Segment, b.Segment, shdSegmentEqual)
}

// gouraudShdPtrEqual 零分配比较两个高洛德渐变指针是否一致
// 入参: a 左渐变, b 右渐变
// 返回: bool 是否相等
func gouraudShdPtrEqual(a, b *GouraudShd) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Extend == b.Extend && shdColorPtrEqual(a.BackColor, b.BackColor) && equalSliceFuncStrict(a.Point, b.Point, shdPointEqual)
}

// laGouraudShdPtrEqual 零分配比较两个格构高洛德渐变指针是否一致
// 入参: a 左渐变, b 右渐变
// 返回: bool 是否相等
func laGouraudShdPtrEqual(a, b *LaGouraudShd) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.VerticesPerRow == b.VerticesPerRow && a.Extend == b.Extend && shdColorPtrEqual(a.BackColor, b.BackColor) && equalSliceFuncStrict(a.Point, b.Point, shdPointEqual)
}

// patternPtrEqual 零分配比较两个图案填充指针是否一致
// 入参: a 左图案, b 右图案
// 返回: bool 是否相等
func patternPtrEqual(a, b *Pattern) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Width == b.Width && a.Height == b.Height && a.XStep == b.XStep && a.YStep == b.YStep && a.ReflectMethod == b.ReflectMethod && a.RelativeTo == b.RelativeTo && a.CTM == b.CTM && patternContentEqual(a.CellContent, b.CellContent)
}

// patternContentEqual 零分配比较两个图案单元内容是否一致
// 入参: a 左内容, b 右内容
// 返回: bool 是否相等
func patternContentEqual(a, b PatternContent) bool {
	return a.Thumbnail == b.Thumbnail && graphicObjectsEqual(a.Objects, b.Objects) && equalSliceFuncStrict(a.TextObject, b.TextObject, textObjectEqual) && equalSliceFuncStrict(a.PathObject, b.PathObject, pathObjectEqual) && equalSliceFuncStrict(a.ImageObject, b.ImageObject, imageObjectEqual) && equalSliceFuncStrict(a.CompositeObject, b.CompositeObject, compositeObjectEqual) && equalSliceFuncStrict(a.PageBlock, b.PageBlock, pageBlockEqual)
}

// fillColorPtrEqual 零分配比较两个填充颜色指针是否一致
// 入参: a 左颜色, b 右颜色
// 返回: bool 是否相等
func fillColorPtrEqual(a, b *FillColor) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Value == b.Value && a.ColorSpace == b.ColorSpace && a.unsupported == b.unsupported && equalPtr(a.Index, b.Index) && equalPtr(a.Alpha, b.Alpha) && patternPtrEqual(a.Pattern, b.Pattern) && axialShdPtrEqual(a.AxialShd, b.AxialShd) && radialShdPtrEqual(a.RadialShd, b.RadialShd) && gouraudShdPtrEqual(a.GouraudShd, b.GouraudShd) && laGouraudShdPtrEqual(a.LaGouraudShd, b.LaGouraudShd)
}

// strokeColorPtrEqual 零分配比较两个勾边颜色指针是否一致
// 入参: a 左颜色, b 右颜色
// 返回: bool 是否相等
func strokeColorPtrEqual(a, b *StrokeColor) bool {
	return fillColorPtrEqual((*FillColor)(a), (*FillColor)(b))
}

// drawParamEqual 零分配比较两个绘制参数值是否一致
// 入参: a 左参数, b 右参数
// 返回: bool 是否相等
func drawParamEqual(a, b DrawParam) bool {
	return a.ID == b.ID && a.Relative == b.Relative && a.LineWidth == b.LineWidth && a.Join == b.Join && a.Cap == b.Cap && a.DashPattern == b.DashPattern && a.MiterLimit == b.MiterLimit && a.LineWidthSet == b.LineWidthSet && a.MiterLimitSet == b.MiterLimitSet && a.DashPatternSet == b.DashPatternSet && equalPtr(a.DashOffset, b.DashOffset) && fillColorPtrEqual(a.FillColor, b.FillColor) && strokeColorPtrEqual(a.StrokeColor, b.StrokeColor)
}

// imageBorderPtrEqual 零分配比较两个图像边框指针是否一致
// 入参: a 左边框, b 右边框
// 返回: bool 是否相等
func imageBorderPtrEqual(a, b *ImageBorder) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.HorizonalCornerRadius == b.HorizonalCornerRadius && a.VerticalCornerRadius == b.VerticalCornerRadius && a.DashOffset == b.DashOffset && a.DashPattern == b.DashPattern && equalPtr(a.LineWidth, b.LineWidth) && strokeColorPtrEqual(a.BorderColor, b.BorderColor)
}

// clipAreaEqual 零分配比较两个裁剪区域是否一致
// 入参: a 左区域, b 右区域
// 返回: bool 是否相等
func clipAreaEqual(a, b ClipArea) bool {
	return a.DrawParam == b.DrawParam && a.CTM == b.CTM && equalSliceFuncStrict(a.Path, b.Path, pathObjectEqual) && equalSliceFuncStrict(a.Text, b.Text, textObjectEqual)
}

// clipAreaEqualIgnoreCTM 忽略CTM字段零分配比较两个裁剪区域是否一致
// 入参: a 左区域, b 右区域
// 返回: bool 是否相等
func clipAreaEqualIgnoreCTM(a, b ClipArea) bool {
	return a.DrawParam == b.DrawParam && equalSliceFuncStrict(a.Path, b.Path, pathObjectEqual) && equalSliceFuncStrict(a.Text, b.Text, textObjectEqual)
}

// clipEqual 零分配比较两个裁剪节点是否一致
// 入参: a 左裁剪, b 右裁剪
// 返回: bool 是否相等
func clipEqual(a, b Clip) bool {
	return equalSliceFuncStrict(a.Area, b.Area, clipAreaEqual)
}

// clipsPtrEqual 零分配比较两个裁剪集合指针是否一致
// 入参: a 左裁剪集合, b 右裁剪集合
// 返回: bool 是否相等
func clipsPtrEqual(a, b *Clips) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return equalPtr(a.TransFlag, b.TransFlag) && equalSliceFuncStrict(a.Clip, b.Clip, clipEqual)
}

// clipsPreservedEqual 按editorPreservedObject语义零分配比较裁剪集合(允许新增尾部裁剪及修改同长Area的CTM)
// 入参: before 原裁剪集合, after 新裁剪集合
// 返回: bool 是否满足保留规则
func clipsPreservedEqual(before, after *Clips) bool {
	if before == nil {
		return true
	}
	if after == nil {
		return false
	}
	if !equalPtr(before.TransFlag, after.TransFlag) {
		return false
	}
	if len(before.Clip) > len(after.Clip) {
		return false
	}
	if (before.Clip == nil) != (after.Clip == nil) && len(after.Clip) == 0 {
		return false
	}
	for i := range before.Clip {
		aAreas, bAreas := before.Clip[i].Area, after.Clip[i].Area
		if (aAreas == nil) != (bAreas == nil) || len(aAreas) != len(bAreas) {
			return false
		}
		for j := range aAreas {
			if !clipAreaEqualIgnoreCTM(aAreas[j], bAreas[j]) {
				return false
			}
		}
	}
	return true
}

// textLayoutPtrEqual 零分配比较两个文字排版状态指针是否一致
// 入参: a 左排版状态, b 右排版状态
// 返回: bool 是否相等
func textLayoutPtrEqual(a, b *textLayout) bool {
	return equalPtr(a, b)
}

// compositeCropPtrEqual 零分配比较两个复合图元裁剪状态指针是否一致
// 入参: a 左裁剪状态, b 右裁剪状态
// 返回: bool 是否相等
func compositeCropPtrEqual(a, b *editorCompositeCrop) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.exists == b.exists && equalSliceStrict(a.indexes, b.indexes)
}

// compositeStateEqual 零分配比较两个复合图元成员编辑状态是否一致
// 入参: a 左状态, b 右状态
// 返回: bool 是否相等
func compositeStateEqual(a, b editorCompositeState) bool {
	return a.origin == b.origin && textLayoutPtrEqual(a.layout, b.layout) && compositeCropPtrEqual(a.crop, b.crop)
}

// compositeStatePtrEqual 零分配比较两个复合图元状态指针是否一致
// 入参: a 左状态指针, b 右状态指针
// 返回: bool 是否相等
func compositeStatePtrEqual(a, b *editorCompositeState) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return compositeStateEqual(*a, *b)
}

// compositeStatesMapEqual 零分配严格比较两个复合图元成员状态映射是否一致
// 入参: a 左映射, b 右映射
// 返回: bool 是否相等
func compositeStatesMapEqual(a, b map[string]editorCompositeState) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !compositeStateEqual(va, vb) {
			return false
		}
	}
	return true
}

// textObjectEqualCore 零分配比较两个文字对象，支持选择忽略layout或外观/几何可写回字段
// 入参: a 左文字对象, b 右文字对象, ignoreLayout 是否忽略layout, preservedMode 是否按保留模式忽略几何与外观字段
// 返回: bool 是否相等
func textObjectEqualCore(a, b *TextObject, ignoreLayout, preservedMode bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Name != b.Name || a.DrawParam != b.DrawParam || a.Font != b.Font || a.Size != b.Size || a.Weight != b.Weight || a.Italic != b.Italic || a.HScale != b.HScale || a.ReadDirection != b.ReadDirection || a.CharDirection != b.CharDirection || a.WeightSet != b.WeightSet || a.ItalicSet != b.ItalicSet {
		return false
	}
	if !equalPtr(a.Visible, b.Visible) {
		return false
	}
	if !preservedMode {
		if a.ID != b.ID || a.Boundary != b.Boundary || a.CTM != b.CTM || a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.DashPattern != b.DashPattern || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.DashPatternSet != b.DashPatternSet {
			return false
		}
		if !equalPtr(a.Alpha, b.Alpha) || !equalPtr(a.Fill, b.Fill) || !equalPtr(a.Stroke, b.Stroke) || !equalPtr(a.DashOffset, b.DashOffset) {
			return false
		}
		if !fillColorPtrEqual(a.FillColor, b.FillColor) || !strokeColorPtrEqual(a.StrokeColor, b.StrokeColor) {
			return false
		}
		if !clipsPtrEqual(a.Clips, b.Clips) {
			return false
		}
	} else if !clipsPreservedEqual(a.Clips, b.Clips) {
		return false
	}
	if !equalSliceStrict(a.TextCode, b.TextCode) || !equalSliceStrict(a.CGTransform, b.CGTransform) || !actionsEqual(a.Actions, b.Actions) {
		return false
	}
	if !ignoreLayout && !textLayoutPtrEqual(a.layout, b.layout) {
		return false
	}
	return true
}

// textObjectEqual 零分配比较两个文字对象值是否一致
// 入参: a 左文字对象, b 右文字对象
// 返回: bool 是否相等
func textObjectEqual(a, b TextObject) bool {
	return textObjectEqualCore(&a, &b, false, false)
}

// textObjectPtrEqual 零分配比较两个文字对象指针是否一致
// 入参: a 左文字对象指针, b 右文字对象指针
// 返回: bool 是否相等
func textObjectPtrEqual(a, b *TextObject) bool {
	return textObjectEqualCore(a, b, false, false)
}

// pathObjectEqualCore 零分配比较两个路径对象，支持保留模式忽略几何与外观字段
// 入参: a 左路径对象, b 右路径对象, preservedMode 是否按保留模式忽略几何与外观字段
// 返回: bool 是否相等
func pathObjectEqualCore(a, b *PathObject, preservedMode bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Name != b.Name || a.DrawParam != b.DrawParam || a.Rule != b.Rule || a.AbbreviatedData != b.AbbreviatedData || !equalPtr(a.Visible, b.Visible) {
		return false
	}
	if !preservedMode {
		if a.ID != b.ID || a.Boundary != b.Boundary || a.CTM != b.CTM || a.LineWidth != b.LineWidth || a.Join != b.Join || a.Cap != b.Cap || a.DashPattern != b.DashPattern || a.MiterLimit != b.MiterLimit || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.DashPatternSet != b.DashPatternSet {
			return false
		}
		if !equalPtr(a.Alpha, b.Alpha) || !equalPtr(a.Stroke, b.Stroke) || !equalPtr(a.Fill, b.Fill) || !equalPtr(a.DashOffset, b.DashOffset) {
			return false
		}
		if !fillColorPtrEqual(a.FillColor, b.FillColor) || !strokeColorPtrEqual(a.StrokeColor, b.StrokeColor) {
			return false
		}
		if !clipsPtrEqual(a.Clips, b.Clips) {
			return false
		}
	} else if !clipsPreservedEqual(a.Clips, b.Clips) {
		return false
	}
	return actionsEqual(a.Actions, b.Actions)
}

// pathObjectEqual 零分配比较两个路径对象值是否一致
// 入参: a 左路径对象, b 右路径对象
// 返回: bool 是否相等
func pathObjectEqual(a, b PathObject) bool {
	return pathObjectEqualCore(&a, &b, false)
}

// pathObjectPtrEqual 零分配比较两个路径对象指针是否一致
// 入参: a 左路径对象指针, b 右路径对象指针
// 返回: bool 是否相等
func pathObjectPtrEqual(a, b *PathObject) bool {
	return pathObjectEqualCore(a, b, false)
}

// imageObjectEqualCore 零分配比较两个图片对象，支持保留模式忽略ID/Boundary/CTM/Alpha及兼容裁剪
// 入参: a 左图片对象, b 右图片对象, preservedMode 是否按保留模式比较
// 返回: bool 是否相等
func imageObjectEqualCore(a, b *ImageObject, preservedMode bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Name != b.Name || a.DrawParam != b.DrawParam || a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.DashPattern != b.DashPattern || a.ResourceID != b.ResourceID || a.Substitution != b.Substitution || a.ImageMask != b.ImageMask || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.DashPatternSet != b.DashPatternSet {
		return false
	}
	if !equalPtr(a.DashOffset, b.DashOffset) || !equalPtr(a.Visible, b.Visible) || !equalPtr(a.interpolate, b.interpolate) || !imageBorderPtrEqual(a.Border, b.Border) {
		return false
	}
	if !preservedMode {
		if a.ID != b.ID || a.Boundary != b.Boundary || a.CTM != b.CTM || !equalPtr(a.Alpha, b.Alpha) || !clipsPtrEqual(a.Clips, b.Clips) {
			return false
		}
	} else if !clipsPreservedEqual(a.Clips, b.Clips) {
		return false
	}
	return actionsEqual(a.Actions, b.Actions)
}

// imageObjectEqual 零分配比较两个图片对象值是否一致
// 入参: a 左图片对象, b 右图片对象
// 返回: bool 是否相等
func imageObjectEqual(a, b ImageObject) bool {
	return imageObjectEqualCore(&a, &b, false)
}

// imageObjectPtrEqual 零分配比较两个图片对象指针是否一致
// 入参: a 左图片对象指针, b 右图片对象指针
// 返回: bool 是否相等
func imageObjectPtrEqual(a, b *ImageObject) bool {
	return imageObjectEqualCore(a, b, false)
}

// compositeObjectEqualCore 零分配比较两个复合对象，支持忽略states或按保留模式比较
// 入参: a 左复合对象, b 右复合对象, ignoreStates 是否忽略states, preservedMode 是否按保留模式比较
// 返回: bool 是否相等
func compositeObjectEqualCore(a, b *CompositeObject, ignoreStates, preservedMode bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Name != b.Name || a.ResourceID != b.ResourceID || a.DrawParam != b.DrawParam || a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.DashPattern != b.DashPattern || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.DashPatternSet != b.DashPatternSet {
		return false
	}
	if !equalPtr(a.DashOffset, b.DashOffset) || !equalPtr(a.Visible, b.Visible) {
		return false
	}
	if !preservedMode {
		if a.ID != b.ID || a.Boundary != b.Boundary || a.CTM != b.CTM || !equalPtr(a.Alpha, b.Alpha) || !clipsPtrEqual(a.Clips, b.Clips) {
			return false
		}
	} else if !clipsPreservedEqual(a.Clips, b.Clips) {
		return false
	}
	if !actionsEqual(a.Actions, b.Actions) {
		return false
	}
	if !ignoreStates && !compositeStatesMapEqual(a.states, b.states) {
		return false
	}
	return true
}

// compositeObjectEqual 零分配比较两个复合对象值是否一致
// 入参: a 左复合对象, b 右复合对象
// 返回: bool 是否相等
func compositeObjectEqual(a, b CompositeObject) bool {
	return compositeObjectEqualCore(&a, &b, false, false)
}

// pageBlockEqual 零分配比较两个页块对象是否一致
// 入参: a 左页块, b 右页块
// 返回: bool 是否相等
func pageBlockEqual(a, b PageBlock) bool {
	return a.ID == b.ID && graphicObjectsEqual(a.Objects, b.Objects) && equalSliceFuncStrict(a.TextObject, b.TextObject, textObjectEqual) && equalSliceFuncStrict(a.PathObject, b.PathObject, pathObjectEqual) && equalSliceFuncStrict(a.ImageObject, b.ImageObject, imageObjectEqual) && equalSliceFuncStrict(a.CompositeObject, b.CompositeObject, compositeObjectEqual) && equalSliceFuncStrict(a.PageBlock, b.PageBlock, pageBlockEqual)
}

// richTextParagraphEqual 零分配比较两个富文本段落选项是否一致
// 入参: a 左段落, b 右段落
// 返回: bool 是否相等
func richTextParagraphEqual(a, b RichTextParagraph) bool {
	return a.Align == b.Align && equalPtr(a.LineHeight, b.LineHeight) && equalPtr(a.LetterSpacing, b.LetterSpacing) && equalPtr(a.LeftIndent, b.LeftIndent) && equalPtr(a.RightIndent, b.RightIndent) && equalPtr(a.FirstLineIndent, b.FirstLineIndent)
}

// richTextEqual 零分配比较两份富文本内容是否一致
// 入参: a 左富文本, b 右富文本
// 返回: bool 是否相等
func richTextEqual(a, b RichText) bool {
	return a.AutoWidth == b.AutoWidth && a.Layout == b.Layout && equalSliceStrict(a.Runs, b.Runs) && equalSliceFuncStrict(a.Paragraphs, b.Paragraphs, richTextParagraphEqual)
}

// tableCellEqual 零分配比较两个表格单元格模型是否一致
// 入参: a 左单元格, b 右单元格
// 返回: bool 是否相等
func tableCellEqual(a, b TableCell) bool {
	return a.RowSpan == b.RowSpan && a.ColSpan == b.ColSpan && a.Covered == b.Covered && a.Background == b.Background && a.VAlign == b.VAlign && equalPtr(a.Padding, b.Padding) && equalPtr(a.Borders.Top, b.Borders.Top) && equalPtr(a.Borders.Right, b.Borders.Right) && equalPtr(a.Borders.Bottom, b.Borders.Bottom) && equalPtr(a.Borders.Left, b.Borders.Left) && richTextEqual(a.Content, b.Content)
}

// tableEqual 零分配比较两个表格模型是否一致
// 入参: a 左表格, b 右表格
// 返回: bool 是否相等
func tableEqual(a, b Table) bool {
	if a.Style != b.Style || !equalSliceStrict(a.Columns, b.Columns) || !equalSliceStrict(a.Rows, b.Rows) {
		return false
	}
	return equalSliceFuncStrict(a.Cells, b.Cells, func(x, y []TableCell) bool {
		return equalSliceFuncStrict(x, y, tableCellEqual)
	})
}

// richTextMetadataPtrEqual 零分配比较两个富文本元数据指针是否一致
// 入参: a 左元数据, b 右元数据
// 返回: bool 是否相等
func richTextMetadataPtrEqual(a, b *richTextMetadata) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Version == b.Version && a.Frame == b.Frame && a.Extent == b.Extent && a.Offset == b.Offset && a.Digest == b.Digest && equalSliceStrict(a.Anchors, b.Anchors) && richTextEqual(a.Value, b.Value)
}

// tableMetadataPtrEqual 零分配比较两个表格元数据指针是否一致
// 入参: a 左元数据, b 右元数据
// 返回: bool 是否相等
func tableMetadataPtrEqual(a, b *tableMetadata) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Version != b.Version || a.Frame != b.Frame || a.Extent != b.Extent || a.Offset != b.Offset || a.Digest != b.Digest {
		return false
	}
	if !equalSliceFuncStrict(a.Anchors, b.Anchors, func(x, y []int) bool { return equalSliceStrict(x, y) }) {
		return false
	}
	return tableEqual(a.Value, b.Value)
}

// barcodeMetadataPtrEqual 零分配比较两个条码元数据指针是否一致
// 入参: a 左元数据, b 右元数据
// 返回: bool 是否相等
func barcodeMetadataPtrEqual(a, b *barcodeMetadata) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Version == b.Version && a.Digest == b.Digest && a.Options.Kind == b.Options.Kind && a.Options.Content == b.Options.Content && a.Options.ErrorLevel == b.Options.ErrorLevel && a.Options.ShowText == b.Options.ShowText && a.Options.Foreground == b.Options.Foreground && a.Options.Background == b.Options.Background && equalPtr(a.Options.QuietZone, b.Options.QuietZone)
}

// richTextSnapshotPtrEqual 零分配比较两个富文本快照树指针是否一致
// 入参: a 左快照, b 右快照
// 返回: bool 是否相等
func richTextSnapshotPtrEqual(a, b *richTextSnapshot) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if !richTextMetadataPtrEqual(a.metadata, b.metadata) || !tableMetadataPtrEqual(a.table, b.table) || !barcodeMetadataPtrEqual(a.barcode, b.barcode) {
		return false
	}
	if (a.children == nil) != (b.children == nil) || len(a.children) != len(b.children) {
		return false
	}
	for k, va := range a.children {
		vb, ok := b.children[k]
		if !ok || !richTextSnapshotPtrEqual(va, vb) {
			return false
		}
	}
	return true
}

// editorObjectOriginPtrEqual 零分配比较两个对象原文来源指针是否一致
// 入参: a 左来源, b 右来源
// 返回: bool 是否相等
func editorObjectOriginPtrEqual(a, b *editorObjectOrigin) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.editor == b.editor && a.document == b.document && a.page == b.page && a.node == b.node && a.reason == b.reason && equalBytesStrict(a.data, b.data) && equalSliceStrict(a.pageScope, b.pageScope) && graphicObjectEqual(a.object, b.object)
}

// graphicObjectEqual 零分配比较两个图形对象是否一致
// 入参: a 左图形对象, b 右图形对象
// 返回: bool 是否相等
func graphicObjectEqual(a, b GraphicObject) bool {
	if a.Type != b.Type {
		return false
	}
	if !textObjectPtrEqual(a.TextObject, b.TextObject) || !pathObjectPtrEqual(a.PathObject, b.PathObject) || !imageObjectPtrEqual(a.ImageObject, b.ImageObject) || !compositeObjectEqualCore(a.CompositeObject, b.CompositeObject, false, false) {
		return false
	}
	return editorObjectOriginPtrEqual(a.origin, b.origin) && compositeStatePtrEqual(a.state, b.state) && richTextSnapshotPtrEqual(a.richText, b.richText) && equalSliceStrict(a.pageBlocks, b.pageBlocks)
}

// graphicObjectsEqual 零分配比较两个图形对象列表是否一致
// 入参: a 左对象列表, b 右对象列表
// 返回: bool 是否相等
func graphicObjectsEqual(a, b []GraphicObject) bool {
	return equalSliceFuncStrict(a, b, graphicObjectEqual)
}

// editorPreservedObjectEqual 零分配判断对象是否仅改变标识、几何和可独立写回的外观字段，免去深度克隆
// 入参: before 原始快照, after 新快照
// 返回: bool 是否保留原内容
func editorPreservedObjectEqual(before, after GraphicObject) bool {
	if before.Type != after.Type {
		return false
	}
	if !editorObjectOriginPtrEqual(before.origin, after.origin) || !equalSliceStrict(before.pageBlocks, after.pageBlocks) {
		return false
	}
	switch before.Type {
	case "TextObject":
		return textObjectEqualCore(before.TextObject, after.TextObject, false, true) && pathObjectPtrEqual(before.PathObject, after.PathObject) && imageObjectPtrEqual(before.ImageObject, after.ImageObject) && compositeObjectEqualCore(before.CompositeObject, after.CompositeObject, false, false)
	case "PathObject":
		return pathObjectEqualCore(before.PathObject, after.PathObject, true) && textObjectPtrEqual(before.TextObject, after.TextObject) && imageObjectPtrEqual(before.ImageObject, after.ImageObject) && compositeObjectEqualCore(before.CompositeObject, after.CompositeObject, false, false)
	case "ImageObject":
		return imageObjectEqualCore(before.ImageObject, after.ImageObject, true) && textObjectPtrEqual(before.TextObject, after.TextObject) && pathObjectPtrEqual(before.PathObject, after.PathObject) && compositeObjectEqualCore(before.CompositeObject, after.CompositeObject, false, false)
	case "CompositeObject":
		return compositeObjectEqualCore(before.CompositeObject, after.CompositeObject, false, true) && textObjectPtrEqual(before.TextObject, after.TextObject) && pathObjectPtrEqual(before.PathObject, after.PathObject) && imageObjectPtrEqual(before.ImageObject, after.ImageObject)
	default:
		return false
	}
}

// layerEqual 零分配比较两个图层是否一致
// 入参: a 左图层, b 右图层
// 返回: bool 是否相等
func layerEqual(a, b Layer) bool {
	return a.ID == b.ID && a.Type == b.Type && a.DrawParam == b.DrawParam && graphicObjectsEqual(a.Objects, b.Objects) && equalSliceFuncStrict(a.TextObject, b.TextObject, textObjectEqual) && equalSliceFuncStrict(a.PathObject, b.PathObject, pathObjectEqual) && equalSliceFuncStrict(a.ImageObject, b.ImageObject, imageObjectEqual) && equalSliceFuncStrict(a.CompositeObject, b.CompositeObject, compositeObjectEqual) && equalSliceFuncStrict(a.PageBlock, b.PageBlock, pageBlockEqual)
}

// layersEqual 零分配比较两个图层切片是否一致
// 入参: a 左图层列表, b 右图层列表
// 返回: bool 是否相等
func layersEqual(a, b []Layer) bool {
	return equalSliceFuncStrict(a, b, layerEqual)
}

// pageContentEqual 零分配比较两份页面内容是否一致
// 入参: a 左页面, b 右页面
// 返回: bool 是否相等
func pageContentEqual(a, b PageContent) bool {
	return a.XMLName == b.XMLName && a.ID == b.ID && a.Area == b.Area && equalSliceStrict(a.Template, b.Template) && equalSliceStrict(a.PageRes, b.PageRes) && layersEqual(a.Content.Layer, b.Content.Layer) && actionsEqual(a.Actions, b.Actions) && equalSliceStrict(a.pageResources, b.pageResources)
}

// xmlPatchesEqual 零分配严格比较两组XML补丁切片是否一致
// 入参: a 左补丁切片, b 右补丁切片
// 返回: bool 是否相等
func xmlPatchesEqual(a, b []editorXMLPatch) bool {
	return equalSliceFuncStrict(a, b, func(x, y editorXMLPatch) bool {
		return x.start == y.start && x.end == y.end && equalBytesStrict(x.data, y.data)
	})
}

// structureReferenceEqual 零分配比较两个标引图元引用是否一致
// 入参: a 左引用, b 右引用
// 返回: bool 是否相等
func structureReferenceEqual(a, b StructureReference) bool {
	return a.PageID == b.PageID && equalSliceStrict(a.ObjectIDs, b.ObjectIDs)
}

// invoiceFactEqual 零分配比较两条发票事实记录是否一致
// 入参: a 左事实, b 右事实
// 返回: bool 是否相等
func invoiceFactEqual(a, b InvoiceFact) bool {
	return a.Name == b.Name && a.Namespace == b.Namespace && a.Value == b.Value && a.Context == b.Context && a.Unit == b.Unit && a.Decimals == b.Decimals && a.Precision == b.Precision && a.Nil == b.Nil && a.Source == b.Source && equalSliceStrict(a.Dimensions, b.Dimensions) && equalSliceFuncStrict(a.References, b.References, structureReferenceEqual)
}

// invoiceFactsEqual 零分配比较两组发票事实切片是否一致
// 入参: a 左事实切片, b 右事实切片
// 返回: bool 是否相等
func invoiceFactsEqual(a, b []InvoiceFact) bool {
	return equalSliceFuncStrict(a, b, invoiceFactEqual)
}

// invoiceItemEqual 零分配比较两条发票明细项是否一致
// 入参: a 左明细项, b 右明细项
// 返回: bool 是否相等
func invoiceItemEqual(a, b InvoiceItem) bool {
	return a.Name == b.Name && a.Specification == b.Specification && a.Unit == b.Unit && a.Quantity == b.Quantity && a.UnitPrice == b.UnitPrice && a.Amount == b.Amount && a.TaxRate == b.TaxRate && a.TaxAmount == b.TaxAmount && invoiceFactsEqual(a.Fields, b.Fields)
}

// outlineElemEqual 零分配递归比较两个大纲节点是否一致
// 入参: a 左大纲节点, b 右大纲节点
// 返回: bool 是否相等
func outlineElemEqual(a, b OutlineElem) bool {
	return a.Title == b.Title && a.Count == b.Count && a.Expanded == b.Expanded && actionsEqual(a.Actions, b.Actions) && equalSliceFuncStrict(a.OutlineElem, b.OutlineElem, outlineElemEqual)
}

// documentStructureEqual 零分配比较两份清除了扩展明细与注释路径的Document结构是否一致
// 入参: a 左文档, b 右文档
// 返回: bool 是否相等
func documentStructureEqual(a, b Document) bool {
	if a.XMLName != b.XMLName || a.Annotations != b.Annotations || a.Signatures != b.Signatures || a.hasPermissions != b.hasPermissions {
		return false
	}
	if a.CommonData.MaxUnitID != b.CommonData.MaxUnitID || a.CommonData.PageArea != b.CommonData.PageArea || a.CommonData.DefaultCS != b.CommonData.DefaultCS || !equalSliceStrict(a.CommonData.PublicRes, b.CommonData.PublicRes) || !equalSliceStrict(a.CommonData.DocumentRes, b.CommonData.DocumentRes) || !equalSliceStrict(a.CommonData.TemplatePage, b.CommonData.TemplatePage) {
		return false
	}
	if !equalSliceStrict(a.Pages.Page, b.Pages.Page) || !equalSliceFuncStrict(a.Outlines.OutlineElem, b.Outlines.OutlineElem, outlineElemEqual) || !permissionsEqual(a.Permissions, b.Permissions) || !actionsEqual(a.Actions, b.Actions) || !vPreferencesPtrEqual(a.VPreferences, b.VPreferences) {
		return false
	}
	if !equalSliceFuncStrict(a.Bookmarks.Bookmark, b.Bookmarks.Bookmark, func(x, y Bookmark) bool { return x.Name == y.Name && editorDestEqual(x.Dest, y.Dest) }) {
		return false
	}
	return a.Attachments.XMLName == b.Attachments.XMLName && a.Attachments.Path == b.Attachments.Path && a.CustomTags.XMLName == b.CustomTags.XMLName && a.CustomTags.Path == b.CustomTags.Path && a.Extensions.XMLName == b.Extensions.XMLName && a.Extensions.Path == b.Extensions.Path
}
