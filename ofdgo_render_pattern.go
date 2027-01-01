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
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/xiaoqidun/gfxgo"
)

// stampContentKey 区分印章内容、物理尺寸、裁剪、字体光栅化精度、打印状态、色彩空间分支与非标准兼容选项，不含放置位置
type stampContentKey struct {
	data          [16]byte
	dataLen       int
	kind          string
	width, height float64
	dpi           float64
	clip          Box
	clipped       bool
	annotations   bool
	printing      bool
	printContents string
	nonSRGB       bool
	compat        CompatibilityOptions
}

// stampContentState 保存跨页及跨Fork共享的有界签章编译结果及配置
type stampContentState struct {
	runtime    *Runtime
	config     RenderBackends
	cache      *renderCache[stampContentKey, []RasterCommand]
	sceneCache *renderCache[stampContentKey, *gfxgo.Scene]
}

// stampContentStateKey 隔离渲染器共享的签章缓存数据
type stampContentStateKey struct{}

// gfxPatternSceneKey 标识直录模式下可跨对象复用的原生底纹单元场景
type gfxPatternSceneKey struct {
	pattern       *Pattern
	dpi           float64
	printing      bool
	printContents string
	pageScope     *pdfPageScopeNode
	reflect       string
	xstep, ystep  float64
	tileScale     float64
}

// patternCellKey 区分共享底纹、透明度、透明组归属、分辨率、页面资源作用域、打印状态、底纹页变换与影响单元语义的变换
type patternCellKey struct {
	pattern        *Pattern
	alpha          int
	grouped        bool
	matrix         [6]float64
	dpi            float64
	printing       bool
	printContents  string
	pageScope      *pdfPageScopeNode
	hasPatternPage bool
	patternPage    [6]float64
}

// patternCellTranslatable 检查无需按页面位置重新解释的叶子单元
// 入参: pattern 底纹画刷
// 返回: bool 是否可仅平移编译结果
func patternCellTranslatable(pattern *PatternPaint) bool {
	for object := range pattern.CellContent.objects() {
		var fill, stroke *FillColor
		switch object.Type {
		case "PathObject":
			if object.PathObject.DrawParam != "" {
				return false
			}
			fill, stroke = object.PathObject.FillColor, (*FillColor)(object.PathObject.StrokeColor)
		case "TextObject":
			if object.TextObject.DrawParam != "" {
				return false
			}
			fill, stroke = object.TextObject.FillColor, (*FillColor)(object.TextObject.StrokeColor)
		case "ImageObject":
			if object.ImageObject.DrawParam != "" {
				return false
			}
			if object.ImageObject.Border != nil {
				stroke = (*FillColor)(object.ImageObject.Border.BorderColor)
			}
		default:
			return false
		}
		if fill != nil && fill.Pattern != nil || stroke != nil && stroke.Pattern != nil {
			return false
		}
	}
	return true
}

// translatePatternCommands 平移单元实例，共享只读路径和画刷，独立处理页面裁剪
// 入参: commands 原点单元, x 横向平移, y 纵向平移
// 返回: []RasterCommand 放置后的指令
func translatePatternCommands(commands []RasterCommand, x, y float64) []RasterCommand {
	if x == 0 && y == 0 {
		return commands
	}
	result := slices.Clone(commands)
	for i := range result {
		command := &result[i]
		if command.Group == RasterGroupNone {
			command.Transform[4] += x
			command.Transform[5] += y
		}
		if command.Clip != nil {
			command.Clip = slices.Clone(command.Clip)
			matrix := RasterMatrix{1, 0, 0, 1, x, y}
			for j := range command.Clip {
				segment := &command.Clip[j]
				segment.End = matrix.Apply(segment.End)
				segment.Control1 = matrix.Apply(segment.Control1)
				segment.Control2 = matrix.Apply(segment.Control2)
			}
		}
	}
	return result
}

// geometryFromRaster 将只含贝塞尔曲线的光栅路径还原为库路径
// 入参: path 光栅路径
// 返回: GeometryPath 库路径
func geometryFromRaster(path []RasterSegment) GeometryPath {
	result := make(GeometryPath, 0, len(path))
	for _, s := range path {
		verb := GeometryVerb(s.Verb)
		if s.Verb == RasterClose {
			verb = GeometryClose
		}
		result = append(result, GeometrySegment{Verb: verb, End: Point{X: s.End.X, Y: s.End.Y}, Control1: Point{X: s.Control1.X, Y: s.Control1.Y}, Control2: Point{X: s.Control2.X, Y: s.Control2.Y}})
	}
	return result
}

// isDefaultStampBackends 判断签章编译依赖的字体、几何、编译与光栅后端是否均为线程安全的内置实现
// 入参: b 后端组合
// 返回: bool 是否可安全跨Fork共享签章缓存
func isDefaultStampBackends(b RenderBackends) bool {
	if b.Fonts != nil {
		switch b.Fonts.(type) {
		case SFNTBackend, *SFNTBackend, DefaultBackend, *DefaultBackend:
		default:
			return false
		}
	}
	if b.Geometry != nil {
		switch b.Geometry.(type) {
		case DefaultBackend, *DefaultBackend:
		default:
			return false
		}
	}
	if b.Compiler != nil {
		switch b.Compiler.(type) {
		case DefaultBackend, *DefaultBackend, OFDCompiler, *OFDCompiler:
		default:
			return false
		}
	}
	if b.Raster != nil {
		if _, ok := defaultRasterBackend(b.Raster); !ok {
			return false
		}
	}
	return true
}

// patternCellNativeSafe 检查底纹单元内容是否可无损交由原生gfxgo.PatternPaint光栅化
// 入参: r 渲染器, pattern 底纹画刷, matrix 底纹到页面变换矩阵
// 返回: bool 是否安全走原生PatternPaint
func patternCellNativeSafe(r *Renderer, pattern *PatternPaint, matrix Matrix) bool {
	det := math.Abs(matrix.a*matrix.d - matrix.b*matrix.c)
	nonUnitScale := math.Abs(det-1) > 1e-6
	nonSimilarity := !matrixIsSimilarity(matrix)
	checkColor := func(fc *FillColor) bool {
		return fc == nil || fc.Pattern == nil
	}
	for object := range pattern.CellContent.objects() {
		switch object.Type {
		case "PathObject":
			p := object.PathObject
			if !checkColor(p.FillColor) || !checkColor((*FillColor)(p.StrokeColor)) {
				return false
			}
			hasStroke := p.Stroke == nil || *p.Stroke
			if nonSimilarity && hasStroke {
				return false
			}
			if p.DrawParam != "" {
				if dp := r.drawParamDefaults(p.DrawParam, nil); dp != nil {
					if !checkColor(dp.FillColor) || !checkColor((*FillColor)(dp.StrokeColor)) {
						return false
					}
					if nonUnitScale && p.LineWidth == 0 && (!dp.LineWidthSet || dp.LineWidth == 0) && hasStroke {
						return false
					}
				}
			} else if nonUnitScale && p.LineWidth == 0 && hasStroke {
				return false
			}
		case "TextObject":
			t := object.TextObject
			if !checkColor(t.FillColor) || !checkColor((*FillColor)(t.StrokeColor)) {
				return false
			}
			if nonSimilarity && t.Stroke != nil && *t.Stroke {
				return false
			}
			if t.DrawParam != "" {
				if dp := r.drawParamDefaults(t.DrawParam, nil); dp != nil {
					if !checkColor(dp.FillColor) || !checkColor((*FillColor)(dp.StrokeColor)) {
						return false
					}
				}
			}
		case "ImageObject":
			img := object.ImageObject
			if img.Border != nil {
				if !checkColor((*FillColor)(img.Border.BorderColor)) || nonSimilarity {
					return false
				}
			}
			if img.DrawParam != "" {
				if dp := r.drawParamDefaults(img.DrawParam, nil); dp != nil {
					if !checkColor(dp.FillColor) || !checkColor((*FillColor)(dp.StrokeColor)) {
						return false
					}
				}
			}
		default:
			return false
		}
	}
	return true
}

// clearOnPathCaseChange 标记签章缓存随路径大小写兼容选项变更而失效
func (stampContentStateKey) clearOnPathCaseChange() {}

// clear 清空全部已缓存的签章指令与直录矢量场景
func (s *stampContentState) clear() {
	if s == nil {
		return
	}
	if s.cache != nil {
		s.cache.clear()
	}
	if s.sceneCache != nil {
		s.sceneCache.clear()
	}
}

// resetFonts 使包含文字的签章编译结果随字体配置失效
func (s *stampContentState) resetFonts() {
	s.clear()
}

// stampContentState 获取或初始化跨页与跨Fork共享的签章编译缓存状态
// 返回: *stampContentState 共享签章缓存状态
func (r *Renderer) stampContentState() *stampContentState {
	if r == nil {
		return nil
	}
	config := r.backends
	if isDefaultStampBackends(config) {
		r.sharedBackendMu.RLock()
		state, ok := r.sharedBackendStates[stampContentStateKey{}].(*stampContentState)
		r.sharedBackendMu.RUnlock()
		if ok && state != nil {
			return state
		}
		r.sharedBackendMu.Lock()
		if state, ok = r.sharedBackendStates[stampContentStateKey{}].(*stampContentState); ok && state != nil {
			r.sharedBackendMu.Unlock()
			return state
		}
		if r.sharedBackendStates == nil {
			r.sharedBackendStates = make(map[any]any)
		}
		rt := r.runtime()
		state = &stampContentState{
			runtime:    rt,
			config:     config,
			cache:      newRenderCache[stampContentKey, []RasterCommand](rt, 16<<20),
			sceneCache: newRenderCache[stampContentKey, *gfxgo.Scene](rt, 16<<20),
		}
		r.sharedBackendStates[stampContentStateKey{}] = state
		r.sharedBackendMu.Unlock()
		return state
	}
	if state, ok := r.backendStates[stampContentStateKey{}].(*stampContentState); ok && state != nil &&
		sameBackend(state.config.Fonts, config.Fonts) &&
		sameBackend(state.config.Geometry, config.Geometry) &&
		sameBackend(state.config.Compiler, config.Compiler) &&
		sameBackend(state.config.Raster, config.Raster) {
		return state
	}
	if r.backendStates == nil {
		r.backendStates = make(map[any]any)
	}
	rt := r.runtime()
	state := &stampContentState{
		runtime:    rt,
		config:     config,
		cache:      newRenderCache[stampContentKey, []RasterCommand](rt, 16<<20),
		sceneCache: newRenderCache[stampContentKey, *gfxgo.Scene](rt, 16<<20),
	}
	r.backendStates[stampContentStateKey{}] = state
	return state
}

// sharedStamp 复用相同签章的解码、嵌套文档编译及局部裁剪，不缓存放置位置
// 入参: stamp 签章, compile 未缓存的签章编译方法
// 返回: error 签章解析或编译错误
func (c *semanticCompiler) sharedStamp(stamp Stamp, compile func(*semanticCompiler, Stamp) error) error {
	if c.textOnly || c.measure || len(stamp.Data) == 0 {
		return nil
	}
	r := c.renderer
	ctx := r.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state := r.stampContentState()
	dpi := r.dpi
	if c.page != nil && c.page.DPI > 0 {
		dpi = c.page.DPI
	}
	key := stampContentKey{data: pdfFastHash128(stamp.Data), dataLen: len(stamp.Data), kind: stamp.Type, width: stamp.Box.W, height: stamp.Box.H, dpi: dpi, clipped: stamp.Clip != nil, annotations: r.renderAnnotations, printing: r.printing, printContents: r.printContents, nonSRGB: c.gfxNonSRGB, compat: r.compatibility.normalized()}
	if stamp.Clip != nil {
		key.clip = *stamp.Clip
	}
	if c.gfxRec != nil {
		return c.sharedStampGfx(ctx, state, key, stamp, compile)
	}
	buildCommands := func() ([]RasterCommand, int, error) {
		local := stamp
		local.Box.X, local.Box.Y = 0, 0
		page := &RasterPage{Width: c.page.Width, Height: c.page.Height, DPI: dpi}
		stack := c.cloneStampStack(key)
		child := &semanticCompiler{renderer: r, geometry: c.geometry, page: page, patterns: c.patterns, gfxStampStack: stack}
		if err := compile(child, local); err != nil {
			return nil, 0, err
		}
		if cancelErr := ctx.Err(); cancelErr != nil {
			return nil, 0, cancelErr
		}
		commands := page.Commands
		return commands, rasterCommandsCost(commands, state.cache.limit), nil
	}
	var commands []RasterCommand
	var err error
	if c.gfxStampStack[key] {
		commands, _, err = buildCommands()
	} else {
		commands, err = state.cache.load(ctx, key, buildCommands)
	}
	if err != nil {
		return err
	}
	c.page.Commands = append(c.page.Commands, translatePatternCommands(commands, stamp.Box.X, stamp.Box.Y)...)
	return nil
}

// cloneStampStack 复制当前印章调用栈并加入新键以防止自引用印章死锁
// 入参: key 当前印章键
// 返回: map[stampContentKey]bool 更新后的调用栈副本
func (c *semanticCompiler) cloneStampStack(key stampContentKey) map[stampContentKey]bool {
	next := make(map[stampContentKey]bool, len(c.gfxStampStack)+1)
	for k, v := range c.gfxStampStack {
		next[k] = v
	}
	next[key] = true
	return next
}

// sharedStampGfx 在直录模式下复用跨页共享的不可变签章gfxgo.Scene并以平移实例直接合成
// 入参: ctx 取消Context, state 共享签章状态, key 签章缓存键, stamp 签章定义, compile 签章编译方法
// 返回: error 解析、编译或取消错误
func (c *semanticCompiler) sharedStampGfx(ctx context.Context, state *stampContentState, key stampContentKey, stamp Stamp, compile func(*semanticCompiler, Stamp) error) error {
	r := c.renderer
	buildScene := func() (*gfxgo.Scene, int, error) {
		local := stamp
		local.Box.X, local.Box.Y = 0, 0
		subRec := gfxgo.NewRecorder()
		subState := &gfxRecordState{surfaceCache: r.gfxSurfaceCache(), transient: false}
		subPixelH := max(1, int(math.Floor(stamp.Box.H*c.gfxScale+0.5)))
		child := &semanticCompiler{
			renderer:      r,
			geometry:      c.geometry,
			patterns:      c.patterns,
			gfxRec:        subRec,
			gfxScale:      c.gfxScale,
			gfxPxScale:    gfxgo.Identity(),
			gfxPageW:      stamp.Box.W,
			gfxPageH:      stamp.Box.H,
			gfxPixelH:     subPixelH,
			gfxState:      subState,
			gfxNonSRGB:    c.gfxNonSRGB,
			gfxStampStack: c.cloneStampStack(key),
		}
		if err := compile(child, local); err != nil {
			return nil, 0, err
		}
		if cancelErr := ctx.Err(); cancelErr != nil {
			return nil, 0, cancelErr
		}
		scene := subRec.Finish()
		cost := max(512, scene.OpCount()*256)
		return scene, cost, nil
	}
	var subScene *gfxgo.Scene
	var err error
	if c.gfxStampStack[key] {
		subScene, _, err = buildScene()
	} else {
		subScene, err = state.sceneCache.load(ctx, key, buildScene)
	}
	if err != nil {
		return err
	}
	if subScene == nil || subScene.Empty() {
		return nil
	}
	c.gfxRec.SetMatrix(c.gfxPxScale)
	c.gfxRec.DrawScene(subScene, gfxgo.Translate(stamp.Box.X, stamp.Box.Y), 1)
	return nil
}

// buildNativePatternScene 将底纹单周期或无重叠反射超级周期录制为不可变gfxgo.Scene
// 入参: ctx 取消Context, pattern 底纹画刷, xstep 横向步长, ystep 纵向步长, cols 横向反射周期数, rows 纵向反射周期数, tileScale 瓷砖等效像素每毫米比例
// 返回: *gfxgo.Scene 瓷砖子场景, error 录制或取消错误
func (c *semanticCompiler) buildNativePatternScene(ctx context.Context, pattern *PatternPaint, xstep, ystep float64, cols, rows int, tileScale float64) (*gfxgo.Scene, error) {
	key := gfxPatternSceneKey{
		pattern:       pattern.Pattern,
		dpi:           c.renderer.dpi,
		printing:      c.renderer.printing,
		printContents: c.renderer.printContents,
		pageScope:     c.internPageScope(c.renderer.pageResources),
		reflect:       pattern.ReflectMethod,
		xstep:         xstep,
		ystep:         ystep,
		tileScale:     tileScale,
	}
	if cached, ok := c.gfxPatterns[key]; ok {
		return cached, nil
	}
	if c.patternReferences == nil {
		c.patternReferences = make(map[*Pattern]bool)
	}
	c.patternReferences[pattern.Pattern] = true
	defer delete(c.patternReferences, pattern.Pattern)
	subRec := gfxgo.NewRecorder()
	subState := &gfxRecordState{surfaceCache: c.renderer.gfxSurfaceCache(), transient: false}
	subW := pattern.Width
	subH := pattern.Height
	if cols > 1 {
		subW = float64(cols) * xstep
	}
	if rows > 1 {
		subH = float64(rows) * ystep
	}
	child := &semanticCompiler{
		renderer:          c.renderer,
		geometry:          c.geometry,
		patterns:          c.patterns,
		pattern:           true,
		patternReferences: c.patternReferences,
		pageScopes:        c.pageScopes,
		gfxRec:            subRec,
		gfxScale:          tileScale,
		gfxPxScale:        gfxgo.Identity(),
		gfxPageW:          subW,
		gfxPageH:          subH,
		gfxPixelH:         max(1, int(math.Floor(subH*tileScale+0.5))),
		gfxState:          subState,
		gfxPattern:        true,
		gfxPatterns:       c.gfxPatterns,
		gfxStampStack:     c.gfxStampStack,
	}
	defer func() {
		if c.pageScopes == nil && child.pageScopes != nil {
			c.pageScopes = child.pageScopes
		}
	}()
	cellClipPath := geometryRectangle(Box{W: pattern.Width, H: pattern.Height})
	for ry := range rows {
		for rx := range cols {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			tileMat := TranslationMatrix(float64(rx)*xstep, float64(ry)*ystep)
			if rx == 1 {
				tileMat = tileMat.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if ry == 1 {
				tileMat = tileMat.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			tileClip, err := c.geometry.Transform(cellClipPath, tileMat)
			if err != nil {
				return nil, err
			}
			for object := range pattern.CellContent.objects() {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := c.renderer.WalkObjectContext(ctx, &object, RenderState{Defaults: nil, Parent: &tileMat, BoundaryInCTM: true, Clip: &tileClip}, child); err != nil {
					return nil, err
				}
			}
		}
	}
	scene := subRec.Finish()
	if c.gfxPatterns == nil {
		c.gfxPatterns = make(map[gfxPatternSceneKey]*gfxgo.Scene)
	}
	c.gfxPatterns[key] = scene
	return scene, nil
}

// fillPatternGfx 在直录模式下优先使用原生gfxgo.PatternPaint填充底纹，超限或复杂嵌套时回退矢量直录展开
// 入参: path 页面路径, evenOdd 是否奇偶填充规则, clip 可选页面裁剪, pattern 底纹画刷, object 对象原点矩阵
// 返回: error 编译或取消错误
func (c *semanticCompiler) fillPatternGfx(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, object Matrix) error {
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	xstep, ystep := pattern.XStep, pattern.YStep
	if xstep <= 0 {
		xstep = pattern.Width
	}
	if ystep <= 0 {
		ystep = pattern.Height
	}
	if xstep <= 0 || ystep <= 0 {
		return fmt.Errorf("invalid pattern cell size")
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if c.patternPage != nil {
		matrix = c.patternPage.Multiply(matrix)
	}
	if _, ok := matrix.Invert(); !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	if pattern.Width <= 0 || pattern.Height <= 0 || pattern.CellContent.empty() {
		return nil
	}
	if c.patternReferences[pattern.Pattern] {
		return fmt.Errorf("cyclic pattern paint")
	}
	patternAlpha := fillAlphaByte(pattern.Alpha)
	if patternAlpha == 0 {
		return nil
	}
	cols, rows := 1, 1
	switch pattern.ReflectMethod {
	case "Column":
		cols = 2
	case "Row":
		rows = 2
	case "RowAndColumn":
		cols, rows = 2, 2
	}
	reflected := cols > 1 || rows > 1
	canNative := !c.gfxPattern && !c.gfxNonSRGB && patternCellNativeSafe(c.renderer, pattern, matrix)
	if canNative && reflected && (pattern.Width > xstep+1e-9 || pattern.Height > ystep+1e-9) {
		canNative = false
	}
	if canNative && !reflected && pattern.Width > xstep+1e-9 && pattern.Height > ystep+1e-9 {
		canNative = false
	}
	if canNative && !reflected && (pattern.Width > 7*xstep || pattern.Height > 7*ystep) {
		canNative = false
	}
	var tileW, tileH, stepX, stepY float64
	if canNative {
		if reflected {
			stepX, stepY = float64(cols)*xstep, float64(rows)*ystep
			tileW, tileH = stepX, stepY
		} else {
			stepX, stepY = xstep, ystep
			tileW, tileH = min(pattern.Width, xstep), min(pattern.Height, ystep)
		}
		devScaleX := max(math.Hypot(matrix.a, matrix.b)*c.gfxScale, 1)
		devScaleY := max(math.Hypot(matrix.c, matrix.d)*c.gfxScale, 1)
		if tileW*devScaleX > 2048 || tileH*devScaleY > 2048 {
			canNative = false
		}
	}
	if canNative {
		tileScale := max(c.gfxScale*math.Sqrt(math.Abs(matrix.a*matrix.d-matrix.b*matrix.c)), 1)
		tileScene, err := c.buildNativePatternScene(ctx, pattern, xstep, ystep, cols, rows, tileScale)
		if err != nil {
			return err
		}
		if tileScene == nil || tileScene.Empty() {
			return nil
		}
		areaPath, err := geometryPathToGfxPath(c.geometry, path)
		if err != nil {
			return err
		}
		if areaPath.Empty() {
			return nil
		}
		var clipPath gfxgo.Path
		if clip != nil && len(*clip) > 0 {
			clipPath, err = geometryPathToGfxPath(c.geometry, *clip)
			if err != nil {
				return err
			}
			if clipPath.Empty() {
				return nil
			}
		}
		boundsW, boundsH := pattern.Width, pattern.Height
		if reflected {
			boundsW, boundsH = stepX, stepY
		}
		patPaint := gfxgo.PatternPaint(gfxgo.PatternSpec{
			Scene:  tileScene,
			Bounds: gfxgo.RectXYWH(0, 0, boundsW, boundsH),
			XStep:  stepX,
			YStep:  stepY,
			Matrix: gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f),
			Filter: gfxgo.FilterAuto,
		})
		rule := gfxgo.FillNonZero
		if evenOdd {
			rule = gfxgo.FillEvenOdd
		}
		c.gfxRec.SetMatrix(c.gfxPxScale)
		if !clipPath.Empty() {
			c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		if patternAlpha < 255 {
			c.gfxRec.PushLayer(gfxgo.LayerSpec{Opacity: new(float32(patternAlpha) / 255.0), Isolated: true})
			c.gfxRec.Fill(areaPath, rule, patPaint)
			c.gfxRec.PopLayer()
		} else {
			c.gfxRec.Fill(areaPath, rule, patPaint)
		}
		if !clipPath.Empty() {
			c.gfxRec.PopClip()
		}
		return nil
	}
	return c.fillPatternGfxExpand(ctx, path, evenOdd, clip, pattern, matrix, xstep, ystep, patternAlpha)
}

// fillPatternGfxExpand 在直录模式下针对超大瓷砖或重叠反射等非常规底纹直接展开录制到gfxgo.Recorder
// 入参: ctx 取消Context, path 页面路径, evenOdd 奇偶规则, clip 页面裁剪, pattern 底纹画刷, matrix 底纹变换矩阵, xstep 横向步长, ystep 纵向步长, patternAlpha 底纹透明度
// 返回: error 编译或取消错误
func (c *semanticCompiler) fillPatternGfxExpand(ctx context.Context, path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, matrix Matrix, xstep, ystep float64, patternAlpha uint8) error {
	inverse, ok := matrix.Invert()
	if !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	areaPath, err := geometryPathToGfxPath(c.geometry, path)
	if err != nil {
		return err
	}
	if areaPath.Empty() {
		return nil
	}
	var clipPath gfxgo.Path
	if clip != nil && len(*clip) > 0 {
		clipPath, err = geometryPathToGfxPath(c.geometry, *clip)
		if err != nil {
			return err
		}
		if clipPath.Empty() {
			return nil
		}
	}
	box, err := c.geometry.Bounds(path)
	if err != nil {
		return err
	}
	if clip != nil && len(*clip) > 0 {
		if cbox, cerr := c.geometry.Bounds(*clip); cerr == nil {
			x0 := max(box.X, cbox.X)
			y0 := max(box.Y, cbox.Y)
			x1 := min(box.X+box.W, cbox.X+cbox.W)
			y1 := min(box.Y+box.H, cbox.Y+cbox.H)
			if x1 <= x0 || y1 <= y0 {
				return nil
			}
			box = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		}
	}
	box = inverse.TransformBox(box)
	startXF := math.Floor((box.X-pattern.Width)/xstep) - 1
	endXF := math.Ceil((box.X+box.W)/xstep) + 1
	startYF := math.Floor((box.Y-pattern.Height)/ystep) - 1
	endYF := math.Ceil((box.Y+box.H)/ystep) + 1
	if !patternTileBoundsValid(startXF, endXF, startYF, endYF) {
		return fmt.Errorf("invalid pattern bounds")
	}
	countX, countY := endXF-startXF+1, endYF-startYF+1
	if countX <= 0 || countY <= 0 {
		return nil
	}
	if !finite(countX * countY) {
		return fmt.Errorf("invalid pattern bounds")
	}
	if c.patternReferences == nil {
		c.patternReferences = make(map[*Pattern]bool)
	}
	c.patternReferences[pattern.Pattern] = true
	defer delete(c.patternReferences, pattern.Pattern)
	objectCount := 0
	for range pattern.CellContent.objects() {
		objectCount++
		if objectCount > 1 {
			break
		}
	}
	useGroup := patternAlpha < 255 && (objectCount > 1 || (countX > 1 && xstep < pattern.Width) || (countY > 1 && ystep < pattern.Height))
	rule := gfxgo.FillNonZero
	if evenOdd {
		rule = gfxgo.FillEvenOdd
	}
	c.gfxRec.SetMatrix(c.gfxPxScale)
	if !clipPath.Empty() {
		c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		defer c.gfxRec.PopClip()
	}
	if useGroup {
		c.gfxRec.PushLayer(gfxgo.LayerSpec{Opacity: new(float32(patternAlpha) / 255.0), Isolated: true, Clip: areaPath, ClipRule: rule})
		defer c.gfxRec.PopLayer()
	} else {
		c.gfxRec.PushClip(areaPath, rule)
		defer c.gfxRec.PopClip()
	}
	prevPatternPage := c.renderer.patternPage
	defer func() { c.renderer.patternPage = prevPatternPage }()
	reflectX := pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn"
	reflectY := pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn"
	if !c.gfxNonSRGB && patternCellTranslatable(pattern) {
		tileScale := max(c.gfxScale*math.Sqrt(math.Abs(matrix.a*matrix.d-matrix.b*matrix.c)), 1)
		cellClipPath := geometryRectangle(Box{W: pattern.Width, H: pattern.Height})
		var scenes [4]*gfxgo.Scene
		var built [4]bool
		getTileScene := func(variant int) (*gfxgo.Scene, error) {
			if built[variant] {
				return scenes[variant], nil
			}
			localMat := IdentityMatrix()
			if variant&1 != 0 {
				localMat = localMat.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if variant&2 != 0 {
				localMat = localMat.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			tileClip, clipErr := c.geometry.Transform(cellClipPath, localMat)
			if clipErr != nil {
				return nil, clipErr
			}
			subRec := gfxgo.NewRecorder()
			subState := &gfxRecordState{surfaceCache: c.renderer.gfxSurfaceCache(), transient: c.gfxState != nil && c.gfxState.transient, batchExport: c.gfxState != nil && c.gfxState.batchExport}
			tilePage := localMat
			child := &semanticCompiler{
				renderer:          c.renderer,
				geometry:          c.geometry,
				patterns:          c.patterns,
				pattern:           true,
				patternReferences: c.patternReferences,
				patternPage:       &tilePage,
				pageScopes:        c.pageScopes,
				gfxRec:            subRec,
				gfxScale:          tileScale,
				gfxPxScale:        gfxgo.Identity(),
				gfxPageW:          pattern.Width,
				gfxPageH:          pattern.Height,
				gfxPixelH:         max(1, int(math.Floor(pattern.Height*tileScale+0.5))),
				gfxState:          subState,
				gfxPattern:        true,
				gfxPatterns:       c.gfxPatterns,
				gfxStampStack:     c.gfxStampStack,
			}
			c.renderer.patternPage = &tilePage
			for object := range pattern.CellContent.objects() {
				if err := ctx.Err(); err != nil {
					if c.gfxState != nil && len(subState.pooledSurfaces) > 0 {
						c.gfxState.pooledSurfaces = append(c.gfxState.pooledSurfaces, subState.pooledSurfaces...)
					}
					return nil, err
				}
				if !useGroup && patternAlpha < 255 {
					object = mergeGraphicObjectAlpha(object, pattern.Alpha)
				}
				if err := c.renderer.WalkObjectContext(ctx, &object, RenderState{Defaults: nil, Parent: &localMat, BoundaryInCTM: true, Clip: &tileClip}, child); err != nil {
					if c.gfxState != nil && len(subState.pooledSurfaces) > 0 {
						c.gfxState.pooledSurfaces = append(c.gfxState.pooledSurfaces, subState.pooledSurfaces...)
					}
					return nil, err
				}
			}
			if c.gfxState != nil && len(subState.pooledSurfaces) > 0 {
				c.gfxState.pooledSurfaces = append(c.gfxState.pooledSurfaces, subState.pooledSurfaces...)
			}
			scene := subRec.Finish()
			scenes[variant] = scene
			built[variant] = true
			return scene, nil
		}
		for x, endX := int(startXF), int(endXF); x <= endX; x++ {
			for y, endY := int(startYF), int(endYF); y <= endY; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				variant := 0
				if reflectX && x%2 != 0 {
					variant |= 1
				}
				if reflectY && y%2 != 0 {
					variant |= 2
				}
				scene, sErr := getTileScene(variant)
				if sErr != nil {
					return sErr
				}
				if scene == nil || scene.Empty() {
					continue
				}
				tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
				c.gfxRec.SetMatrix(c.gfxPxScale)
				c.gfxRec.DrawScene(scene, gfxgo.Affine(tile.a, tile.b, tile.c, tile.d, tile.e, tile.f), 1)
			}
		}
		return nil
	}
	for x, endX := int(startXF), int(endXF); x <= endX; x++ {
		for y, endY := int(startYF), int(endYF); y <= endY; y++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
			if x%2 != 0 && reflectX {
				tile = tile.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if y%2 != 0 && reflectY {
				tile = tile.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			cellClip, err := c.renderer.geometryExtentClip(pattern.Width, pattern.Height, tile, nil)
			if err != nil {
				return err
			}
			tilePage := tile
			child := &semanticCompiler{
				renderer:          c.renderer,
				geometry:          c.geometry,
				patterns:          c.patterns,
				pattern:           true,
				patternReferences: c.patternReferences,
				patternPage:       &tilePage,
				pageScopes:        c.pageScopes,
				gfxRec:            c.gfxRec,
				gfxScale:          c.gfxScale,
				gfxPxScale:        c.gfxPxScale,
				gfxPageW:          c.gfxPageW,
				gfxPageH:          c.gfxPageH,
				gfxPixelH:         c.gfxPixelH,
				gfxState:          c.gfxState,
				gfxPattern:        c.gfxPattern,
				gfxNonSRGB:        c.gfxNonSRGB,
				gfxPatterns:       c.gfxPatterns,
				gfxStampStack:     c.gfxStampStack,
			}
			c.renderer.patternPage = &tilePage
			for object := range pattern.CellContent.objects() {
				if err := ctx.Err(); err != nil {
					return err
				}
				if !useGroup && patternAlpha < 255 {
					object = mergeGraphicObjectAlpha(object, pattern.Alpha)
				}
				if err := c.renderer.WalkObjectContext(ctx, &object, RenderState{Defaults: nil, Parent: &tile, BoundaryInCTM: true, Clip: cellClip}, child); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// internPageScope 驻留当前页面局部资源作用域序列以供底纹单元缓存隔离
// 入参: res 页面局部资源列表
// 返回: *pdfPageScopeNode 唯一作用域节点
func (c *semanticCompiler) internPageScope(res []*parsedRes) *pdfPageScopeNode {
	var cur *pdfPageScopeNode
	for _, item := range res {
		if item == nil {
			continue
		}
		if c.pageScopes == nil {
			c.pageScopes = make(map[pdfPageScopeNode]*pdfPageScopeNode)
		}
		k := pdfPageScopeNode{res: item, prev: cur}
		if existing, ok := c.pageScopes[k]; ok {
			cur = existing
			continue
		}
		node := &pdfPageScopeNode{res: item, prev: cur}
		c.pageScopes[k] = node
		cur = node
	}
	return cur
}

// patternCell 复用同次编译中相同底纹单元并施加单元宽高边界裁剪，不污染单元内部默认颜色
// 入参: pattern 底纹画刷, matrix 单元到页面矩阵, grouped 是否已由外层透明组承载不透明度
// 返回: []RasterCommand 只读单元指令, error 编译错误
func (c *semanticCompiler) patternCell(pattern *PatternPaint, matrix Matrix, grouped bool) ([]RasterCommand, error) {
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.patternReferences[pattern.Pattern] {
		return nil, fmt.Errorf("cyclic pattern paint")
	}
	if pattern.Width <= 0 || pattern.Height <= 0 {
		return nil, nil
	}
	tileMatrix := matrix
	x, y := 0.0, 0.0
	translatable := patternCellTranslatable(pattern)
	if translatable {
		x, y = matrix.e, matrix.f
		matrix.e, matrix.f = 0, 0
	}
	patternAlpha := 255
	if pattern.Alpha != nil {
		patternAlpha = max(0, min(255, *pattern.Alpha))
	}
	if patternAlpha == 0 {
		return nil, nil
	}
	keyAlpha := patternAlpha
	if grouped {
		keyAlpha = 255
	}
	key := patternCellKey{
		pattern:       pattern.Pattern,
		alpha:         keyAlpha,
		grouped:       grouped,
		matrix:        matrix.Values(),
		dpi:           c.page.DPI,
		printing:      c.renderer.printing,
		printContents: c.renderer.printContents,
		pageScope:     c.internPageScope(c.renderer.pageResources),
	}
	if !translatable && c.patternPage != nil {
		key.hasPatternPage = true
		key.patternPage = c.patternPage.Values()
	}
	patterns := c.patternCache()
	if commands, ok := patterns.get(key); ok {
		return translatePatternCommands(commands, x, y), nil
	}
	if c.patternReferences == nil {
		c.patternReferences = make(map[*Pattern]bool)
	}
	c.patternReferences[pattern.Pattern] = true
	defer delete(c.patternReferences, pattern.Pattern)
	cellClip, err := c.renderer.geometryExtentClip(pattern.Width, pattern.Height, matrix, nil)
	if err != nil {
		return nil, err
	}
	cellPatternPage := tileMatrix
	child := &semanticCompiler{renderer: c.renderer, geometry: c.geometry, page: &RasterPage{Width: c.page.Width, Height: c.page.Height, DPI: c.page.DPI}, pattern: true, patterns: patterns, patternReferences: c.patternReferences, patternPage: &cellPatternPage, pageScopes: c.pageScopes}
	prevPatternPage := c.renderer.patternPage
	c.renderer.patternPage = &cellPatternPage
	defer func() {
		c.renderer.patternPage = prevPatternPage
		if c.pageScopes == nil && child.pageScopes != nil {
			c.pageScopes = child.pageScopes
		}
	}()
	for object := range pattern.CellContent.objects() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !grouped {
			object = mergeGraphicObjectAlpha(object, pattern.Alpha)
		}
		if err := c.renderer.WalkObjectContext(ctx, &object, RenderState{Defaults: nil, Parent: &matrix, BoundaryInCTM: true, Clip: cellClip}, child); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cost := rasterCommandsCost(child.page.Commands, patterns.limit)
	patterns.put(key, child.page.Commands, cost)
	return translatePatternCommands(child.page.Commands, x, y), nil
}

// appendClippedCommands 合并页面裁剪后追加指令，不修改原始指令
// 入参: commands 绘制指令, clip 页面裁剪, segments 已转换裁剪
// 返回: error 裁剪合并错误
func (c *semanticCompiler) appendClippedCommands(commands []RasterCommand, clip GeometryPath, segments []RasterSegment) error {
	for _, command := range commands {
		if command.Group != RasterGroupNone {
			c.page.Commands = append(c.page.Commands, command)
			continue
		}
		commandClip := segments
		if command.Clip != nil {
			path := geometryFromRaster(command.Clip)
			combined, err := c.geometry.Combine(path, clip, GeometryIntersect)
			if err != nil {
				return err
			}
			commandClip, err = c.segments(combined)
			if err != nil {
				return err
			}
		}
		command.Clip = commandClip
		c.page.Commands = append(c.page.Commands, command)
	}
	return nil
}
