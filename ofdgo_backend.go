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
	"errors"
	"fmt"
	"image"
	"io"
	"reflect"
	"sync"
)

const (
	// SVGEmbedded 表示资源全部内嵌到SVG中
	SVGEmbedded SVGMode = iota
	// SVGExternalFonts 表示字体通过外部资源返回，其余内容内嵌
	SVGExternalFonts
	// SVGExternalResources 表示字体与图像通过外部资源返回
	SVGExternalResources
	// SVGObjects 表示保留稳定的对象分组结构并分离外部资源
	SVGObjects
)

// ErrBackendUnavailable 表示未配置所需后端，不会自动切换其他实现
var ErrBackendUnavailable = errors.New("render backend unavailable")

// backendRegistry 保存后端工厂，不共享有状态的后端实例
var backendRegistry = struct {
	sync.RWMutex
	factories map[string]func() RenderBackends
}{factories: make(map[string]func() RenderBackends)}

// defaultBackendOnce 确保内置默认渲染后端组合按需仅注册一次
var defaultBackendOnce sync.Once

// Backend 提供稳定的后端标识，不包含前端文案
type Backend interface {
	Name() string
}

// RasterBackend 消费只读页面，返回独立图像，不得静默跳过指令或切换其他后端
type RasterBackend interface {
	Backend
	Render(ctx context.Context, page *RasterPage) (image.Image, error)
}

// RasterBufferBackend 可选的目标缓冲绘制能力，不改变后端和采样精度
// 目标须为原点为零、尺寸与页面一致的紧密RGBA缓冲，不得与输入图像共享数据
// 绘制前清空目标像素，不保留目标引用；失败时目标可能包含部分结果
type RasterBufferBackend interface {
	RasterBackend
	RenderInto(ctx context.Context, page *RasterPage, dst *image.RGBA) error
}

// PageCompiler 统一页面编译、文字提取和对象度量，不得修改源数据
// 三项能力需采用相同的字体和几何语义，避免绘制、搜索与选区不一致
// renderer提供文档、字体配置和文字回调，实现中不得递归调用对应的Renderer方法
// CompilePage在配置OnPageText时需同步回报文字，PageText和MeasureObject不触发回调
type PageCompiler interface {
	Backend
	CompilePage(ctx context.Context, renderer *Renderer, page *PageContent) (*RasterPage, error)
	PageText(ctx context.Context, renderer *Renderer, page *PageContent) (*PageText, error)
	MeasureObject(ctx context.Context, renderer *Renderer, object GraphicObject, options MeasureOptions) (ObjectMeasurement, error)
}

// MeasureOptions 描述对象度量上下文，坐标以页面左上角为原点，单位为毫米
// Defaults为继承样式，Parent为父变换，BoundaryInCTM指定边界是否参与父变换
// Clip为页面坐标中的非零填充裁剪，nil表示不裁剪，空路径表示全部裁去
// Contours决定是否收集填充轮廓，关闭时文字采用逐字符范围
type MeasureOptions struct {
	Defaults      *DrawParam
	Parent        *Matrix
	BoundaryInCTM bool
	Clip          *GeometryPath
	Contours      bool
}

// ObjectMeasurement 保存对象在页面坐标中的范围与可选轮廓
type ObjectMeasurement struct {
	Bounds   Box
	Contours []ObjectContour
}

// SVGMode 指定SVG资源封装方式，Objects模式还需保留稳定的对象分组
type SVGMode uint8

// SVGBackend 输出SVG及资源，不得修改源页面或省略不支持的内容
// renderer提供文档和排版能力，输出时不得再次调用RenderToSVG系列方法
type SVGBackend interface {
	Backend
	RenderSVG(ctx context.Context, renderer *Renderer, page *PageContent, writer io.Writer, mode SVGMode) (SVGResources, error)
}

// RenderDocumentPage 保存输出页面及物理区域，Content非空时优先使用已解析内容
// Content为空时通过Source从当前阅读器按需读取，后端统一调用ReadContent且不得修改源页面
type RenderDocumentPage struct {
	Content *PageContent
	Source  Page
	Box     Box
}

// PDFBackend 输出完整PDF，保留文字、链接、目录和文档信息
// pages交由后端消费，通过ReadContent逐页读取，可清空Content释放引用，不得改变页面顺序
// progress返回错误时应停止输出，调用方在失败后丢弃输出
type PDFBackend interface {
	Backend
	RenderPDF(ctx context.Context, renderer *Renderer, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error
}

// XPSBackend 输出完整XPS 1.0或OpenXPS文档，保留文字、链接、目录和文档信息
// format为xps或oxps，pages交由后端逐页消费，可清空Content释放引用，不得改变页面顺序
// progress返回错误时应停止输出，调用方在失败后丢弃输出
type XPSBackend interface {
	Backend
	RenderXPS(ctx context.Context, renderer *Renderer, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error
}

// RenderBackends 按职责组合后端，nil表示明确禁用，不隐式回退
// 实例及其Renderer需串行使用，第三方实现无需引用任何内置绘图库
type RenderBackends struct {
	FontResources FontResourceBackend
	Fonts         FontBackend
	Geometry      GeometryBackend
	Compiler      PageCompiler
	Raster        RasterBackend
	SVG           SVGBackend
	PDF           PDFBackend
	XPS           XPSBackend
}

// BackendInfo 描述各项能力实际使用的后端，空标识表示未配置
type BackendInfo struct {
	FontResources string
	Fonts         string
	Geometry      string
	Compiler      string
	Raster        string
	SVG           string
	PDF           string
	XPS           string
}

// renderBackendState 保存渲染器与编辑器的按需默认后端状态，避免窄路径触发未用后端链接
type renderBackendState struct {
	backends       RenderBackends
	defaultMode    bool
	compilerCustom bool
	rasterCustom   bool
	rasterDisabled bool
}

// defaultRenderBackendState 创建按需解析的默认后端状态
// 返回: renderBackendState 默认后端状态
func defaultRenderBackendState() renderBackendState {
	return renderBackendState{defaultMode: true}
}

// customRenderBackendState 创建显式指定的后端状态，未配置项不隐式回退默认实现
// 入参: backends 显式后端组合
// 返回: renderBackendState 显式后端状态
func customRenderBackendState(backends RenderBackends) renderBackendState {
	return renderBackendState{backends: backends}
}

// isZeroSFNTBackendValue 判断任意后端值是否为零值SFNTBackend，避免触发非空接口方法集链接
// 入参: backend 待检查后端值
// 返回: bool 是否为零值SFNTBackend
func isZeroSFNTBackendValue(backend any) bool {
	_, ok := backend.(SFNTBackend)
	return ok
}

// isAnySFNTBackendValue 判断任意后端值是否为内置SFNTBackend或其非空指针
// 入参: backend 待检查后端值
// 返回: bool 是否为内置SFNTBackend
func isAnySFNTBackendValue(backend any) bool {
	switch v := backend.(type) {
	case SFNTBackend:
		return true
	case *SFNTBackend:
		return v != nil
	default:
		return false
	}
}

// isZeroDefaultBackendValue 判断任意后端值是否为零值DefaultBackend，避免触发非空接口方法集链接
// 入参: backend 待检查后端值
// 返回: bool 是否为零值DefaultBackend
func isZeroDefaultBackendValue(backend any) bool {
	v, ok := backend.(DefaultBackend)
	return ok && v == (DefaultBackend{})
}

// isAnyDefaultBackendValue 判断任意后端值是否为内置DefaultBackend或其非空指针
// 入参: backend 待检查后端值
// 返回: bool 是否为内置DefaultBackend
func isAnyDefaultBackendValue(backend any) bool {
	switch v := backend.(type) {
	case DefaultBackend:
		return true
	case *DefaultBackend:
		return v != nil
	default:
		return false
	}
}

// isAnyOFDCompilerValue 判断任意后端值是否为内置OFDCompiler或其非空指针
// 入参: backend 待检查后端值
// 返回: bool 是否为内置OFDCompiler
func isAnyOFDCompilerValue(backend any) bool {
	switch v := backend.(type) {
	case OFDCompiler:
		return true
	case *OFDCompiler:
		return v != nil
	default:
		return false
	}
}

// sameBackendSlot 在不物化默认后端组合的前提下比较单个后端槽位是否一致
// 入参: leftDefault 左侧是否隐式默认, left 左侧显式值, rightDefault 右侧是否隐式默认, right 右侧显式值, isZeroDefault 默认零值判断函数
// 返回: bool 是否为同一配置
func sameBackendSlot(leftDefault bool, left Backend, rightDefault bool, right Backend, isZeroDefault func(any) bool) bool {
	if leftDefault && rightDefault {
		return true
	}
	if leftDefault {
		return isZeroDefault(right)
	}
	if rightDefault {
		return isZeroDefault(left)
	}
	return sameBackend(left, right)
}

// withBackendState 将内部按需后端状态直接应用到渲染器而不物化未用默认后端
// 入参: state 后端状态
// 返回: RendererOption 渲染选项
func withBackendState(state renderBackendState) RendererOption {
	return func(r *Renderer) {
		fontsChanged := !r.backendState.sameFont(state) || !r.backendState.sameFontResource(state)
		if !r.backendState.same(state) {
			r.backendStates = make(map[any]any)
			r.sharedBackendMu.Lock()
			r.sharedBackendStates = make(map[any]any)
			r.sharedBackendMu.Unlock()
		}
		r.backendState = state
		if fontsChanged {
			r.resetFontBackendCache()
		}
	}
}

// ensureDefaultRenderBackend 按需延迟注册内置默认渲染后端组合，避免空白导入触发全量后端链接
func ensureDefaultRenderBackend() {
	defaultBackendOnce.Do(func() {
		backendRegistry.Lock()
		if _, exists := backendRegistry.factories["default"]; !exists {
			backendRegistry.factories["default"] = defaultRenderBackends
		}
		backendRegistry.Unlock()
	})
}

// NewRenderBackends 创建已注册后端组合，各项能力通过Info报告实际提供者
// 入参: name 已注册后端标识
// 返回: RenderBackends 后端组合, error 未知后端错误
func NewRenderBackends(name string) (RenderBackends, error) {
	ensureDefaultRenderBackend()
	backendRegistry.RLock()
	factory := backendRegistry.factories[name]
	backendRegistry.RUnlock()
	if factory == nil {
		return RenderBackends{}, fmt.Errorf("unknown render backend %q", name)
	}
	return factory(), nil
}

// WithRenderBackends 替换完整后端组合，未配置的能力不会沿用默认实现
// 入参: backends 后端组合
// 返回: RendererOption 渲染选项
func WithRenderBackends(backends RenderBackends) RendererOption {
	return withBackendState(customRenderBackendState(backends))
}

// WithRasterBackend 选择当前渲染器的图像、PNG和JPEG后端，不改变SVG、PDF或OFD保存
// 入参: backend 光栅后端，nil禁用图像输出
// 返回: RendererOption 渲染选项
func WithRasterBackend(backend RasterBackend) RendererOption {
	return func(r *Renderer) {
		next := r.backendState
		next.rasterDisabled = backend == nil && (r.backendState.hasRaster() || r.backendState.rasterDisabled)
		next.rasterCustom = true
		next.backends.Raster = backend
		if !r.backendState.sameRaster(next) {
			r.backendStates = make(map[any]any)
		}
		r.backendState = next
	}
}

// RegisterRenderBackend 注册后端组合，工厂应返回独立实例，重复标识不会覆盖已有实现
// 入参: name 后端标识, factory 后端工厂
// 返回: error 无效或重复注册错误
func RegisterRenderBackend(name string, factory func() RenderBackends) error {
	if name == "" || factory == nil {
		return fmt.Errorf("backend name and factory are required")
	}
	ensureDefaultRenderBackend()
	backendRegistry.Lock()
	defer backendRegistry.Unlock()
	if _, exists := backendRegistry.factories[name]; exists {
		return fmt.Errorf("render backend %q already registered", name)
	}
	backendRegistry.factories[name] = factory
	return nil
}

// RenderBackendInfos 列出已注册组合及其实际能力，供原生程序和WASM共用
// 返回: map[string]BackendInfo 后端能力
func RenderBackendInfos() map[string]BackendInfo {
	ensureDefaultRenderBackend()
	backendRegistry.RLock()
	factories := make(map[string]func() RenderBackends, len(backendRegistry.factories))
	for name, factory := range backendRegistry.factories {
		factories[name] = factory
	}
	backendRegistry.RUnlock()
	result := make(map[string]BackendInfo, len(factories))
	for name, factory := range factories {
		result[name] = factory().Info()
	}
	return result
}

// backendName 获取已配置的后端标识
// 入参: backend 后端实例
// 返回: string 后端标识，未配置时为空
func backendName(backend Backend) string {
	if backend == nil {
		return ""
	}
	return backend.Name()
}

// sameBackend 判断不可变值配置是否未变，包含指针的配置重新应用时刷新可变状态
// 入参: left 原后端, right 新后端
// 返回: bool 是否为同一配置
func sameBackend(left, right Backend) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	a, b := reflect.ValueOf(left), reflect.ValueOf(right)
	return a.Comparable() && b.Comparable() && left == right && immutableBackendValue(a)
}

// immutableBackendValue 检查嵌套配置是否仅包含不可变值，不绑定具体后端类型
// 入参: value 配置值
// 返回: bool 是否可按值比较复用
func immutableBackendValue(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Chan, reflect.Map, reflect.Slice, reflect.Func:
		return false
	case reflect.Interface:
		return value.IsNil() || immutableBackendValue(value.Elem())
	case reflect.Struct:
		for i := range value.NumField() {
			if !immutableBackendValue(value.Field(i)) {
				return false
			}
		}
	case reflect.Array:
		for i := range value.Len() {
			if !immutableBackendValue(value.Index(i)) {
				return false
			}
		}
	}
	return true
}

// ReadContent 返回已有页面或按文档引用读取，不在描述对象中保留新解析的内容
// 入参: ctx 取消Context，nil使用后台Context, reader 页面所属阅读器
// 返回: *PageContent 只读页面内容, error 读取或取消错误
func (p RenderDocumentPage) ReadContent(ctx context.Context, reader *Reader) (*PageContent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.Content != nil {
		return p.Content, nil
	}
	if reader == nil || p.Source.BaseLoc == "" {
		return nil, fmt.Errorf("missing document page source")
	}
	return reader.readPageContentUncached(ctx, p.Source, false)
}

// Info 返回配置中各能力的提供者，不依赖WebUI推断
// 返回: BackendInfo 后端能力
func (b RenderBackends) Info() BackendInfo {
	return BackendInfo{FontResources: backendName(b.FontResources), Fonts: backendName(b.Fonts), Geometry: backendName(b.Geometry), Compiler: backendName(b.Compiler), Raster: backendName(b.Raster), SVG: backendName(b.SVG), PDF: backendName(b.PDF), XPS: backendName(b.XPS)}
}

// isFontResourceDefault 判断字体资源槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isFontResourceDefault() bool {
	return s.defaultMode && s.backends.FontResources == nil
}

// isFontDefault 判断字体度量槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isFontDefault() bool {
	return s.defaultMode && s.backends.Fonts == nil
}

// isGeometryDefault 判断几何槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isGeometryDefault() bool {
	return s.defaultMode && s.backends.Geometry == nil
}

// isCompilerDefault 判断页面编译槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isCompilerDefault() bool {
	return s.defaultMode && !s.compilerCustom && s.backends.Compiler == nil
}

// isRasterDefault 判断光栅槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isRasterDefault() bool {
	return s.defaultMode && !s.rasterCustom && s.backends.Raster == nil
}

// isSVGDefault 判断SVG槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isSVGDefault() bool {
	return s.defaultMode && s.backends.SVG == nil
}

// isPDFDefault 判断PDF槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isPDFDefault() bool {
	return s.defaultMode && s.backends.PDF == nil
}

// isXPSDefault 判断XPS槽位是否使用隐式默认实现
// 返回: bool 是否为隐式默认
func (s renderBackendState) isXPSDefault() bool {
	return s.defaultMode && s.backends.XPS == nil
}

// hasFontResource 判断字体资源能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasFontResource() bool {
	return s.backends.FontResources != nil || s.defaultMode
}

// hasFont 判断字体度量能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasFont() bool {
	return s.backends.Fonts != nil || s.defaultMode
}

// hasGeometry 判断几何能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasGeometry() bool {
	return s.backends.Geometry != nil || s.defaultMode
}

// hasCompiler 判断页面编译能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasCompiler() bool {
	return s.backends.Compiler != nil || s.isCompilerDefault()
}

// hasRaster 判断光栅能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasRaster() bool {
	return s.backends.Raster != nil || s.isRasterDefault()
}

// hasSVG 判断SVG导出能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasSVG() bool {
	return s.backends.SVG != nil || s.defaultMode
}

// hasPDF 判断PDF导出能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasPDF() bool {
	return s.backends.PDF != nil || s.defaultMode
}

// hasXPS 判断XPS导出能力是否可用
// 返回: bool 是否已配置
func (s renderBackendState) hasXPS() bool {
	return s.backends.XPS != nil || s.defaultMode
}

// fontResource 按需返回字体资源后端
// 返回: FontResourceBackend 字体资源后端
func (s renderBackendState) fontResource() FontResourceBackend {
	if s.backends.FontResources != nil {
		return s.backends.FontResources
	}
	if s.defaultMode {
		return SFNTBackend{}
	}
	return nil
}

// font 按需返回字体度量后端
// 返回: FontBackend 字体度量后端
func (s renderBackendState) font() FontBackend {
	if s.backends.Fonts != nil {
		return s.backends.Fonts
	}
	if s.defaultMode {
		return SFNTBackend{}
	}
	return nil
}

// geometry 按需返回几何后端
// 返回: GeometryBackend 几何后端
func (s renderBackendState) geometry() GeometryBackend {
	if s.backends.Geometry != nil {
		return s.backends.Geometry
	}
	if s.defaultMode {
		return DefaultBackend{}
	}
	return nil
}

// compiler 按需返回页面编译后端
// 返回: PageCompiler 页面编译器
func (s renderBackendState) compiler() PageCompiler {
	if s.backends.Compiler != nil {
		return s.backends.Compiler
	}
	if s.isCompilerDefault() {
		return DefaultBackend{}
	}
	return nil
}

// raster 按需返回光栅后端
// 返回: RasterBackend 光栅后端
func (s renderBackendState) raster() RasterBackend {
	if s.backends.Raster != nil {
		return s.backends.Raster
	}
	if s.isRasterDefault() {
		return DefaultBackend{}
	}
	return nil
}

// svg 按需返回SVG导出后端
// 返回: SVGBackend SVG导出后端
func (s renderBackendState) svg() SVGBackend {
	if s.backends.SVG != nil {
		return s.backends.SVG
	}
	if s.defaultMode {
		return DefaultBackend{}
	}
	return nil
}

// pdf 按需返回PDF导出后端
// 返回: PDFBackend PDF导出后端
func (s renderBackendState) pdf() PDFBackend {
	if s.backends.PDF != nil {
		return s.backends.PDF
	}
	if s.defaultMode {
		return DefaultBackend{}
	}
	return nil
}

// xps 按需返回XPS导出后端
// 返回: XPSBackend XPS导出后端
func (s renderBackendState) xps() XPSBackend {
	if s.backends.XPS != nil {
		return s.backends.XPS
	}
	if s.defaultMode {
		return DefaultBackend{}
	}
	return nil
}

// materialize 构造完整RenderBackends副本，仅在公开查询Backends时物化默认项
// 返回: RenderBackends 后端组合副本
func (s renderBackendState) materialize() RenderBackends {
	if !s.defaultMode {
		return s.backends
	}
	b := s.backends
	if b.FontResources == nil {
		b.FontResources = SFNTBackend{}
	}
	if b.Fonts == nil {
		b.Fonts = SFNTBackend{}
	}
	if b.Geometry == nil {
		b.Geometry = DefaultBackend{}
	}
	if !s.compilerCustom && b.Compiler == nil {
		b.Compiler = DefaultBackend{}
	}
	if !s.rasterCustom && b.Raster == nil {
		b.Raster = DefaultBackend{}
	}
	if b.SVG == nil {
		b.SVG = DefaultBackend{}
	}
	if b.PDF == nil {
		b.PDF = DefaultBackend{}
	}
	if b.XPS == nil {
		b.XPS = DefaultBackend{}
	}
	return b
}

// sameFontResource 判断两个状态的字体资源后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameFontResource(other renderBackendState) bool {
	return sameBackendSlot(s.isFontResourceDefault(), s.backends.FontResources, other.isFontResourceDefault(), other.backends.FontResources, isZeroSFNTBackendValue)
}

// sameFont 判断两个状态的字体度量后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameFont(other renderBackendState) bool {
	return sameBackendSlot(s.isFontDefault(), s.backends.Fonts, other.isFontDefault(), other.backends.Fonts, isZeroSFNTBackendValue)
}

// sameGeometry 判断两个状态的几何后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameGeometry(other renderBackendState) bool {
	return sameBackendSlot(s.isGeometryDefault(), s.backends.Geometry, other.isGeometryDefault(), other.backends.Geometry, isZeroDefaultBackendValue)
}

// sameCompiler 判断两个状态的页面编译后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameCompiler(other renderBackendState) bool {
	return sameBackendSlot(s.isCompilerDefault(), s.backends.Compiler, other.isCompilerDefault(), other.backends.Compiler, isZeroDefaultBackendValue)
}

// sameRaster 判断两个状态的光栅后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameRaster(other renderBackendState) bool {
	return sameBackendSlot(s.isRasterDefault(), s.backends.Raster, other.isRasterDefault(), other.backends.Raster, isZeroDefaultBackendValue)
}

// sameSVG 判断两个状态的SVG后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameSVG(other renderBackendState) bool {
	return sameBackendSlot(s.isSVGDefault(), s.backends.SVG, other.isSVGDefault(), other.backends.SVG, isZeroDefaultBackendValue)
}

// samePDF 判断两个状态的PDF后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) samePDF(other renderBackendState) bool {
	return sameBackendSlot(s.isPDFDefault(), s.backends.PDF, other.isPDFDefault(), other.backends.PDF, isZeroDefaultBackendValue)
}

// sameXPS 判断两个状态的XPS后端配置是否一致
// 入参: other 另一后端状态
// 返回: bool 是否一致
func (s renderBackendState) sameXPS(other renderBackendState) bool {
	return sameBackendSlot(s.isXPSDefault(), s.backends.XPS, other.isXPSDefault(), other.backends.XPS, isZeroDefaultBackendValue)
}

// same 判断两个完整后端状态的配置是否完全一致
// 入参: other 另一后端状态
// 返回: bool 是否完全一致
func (s renderBackendState) same(other renderBackendState) bool {
	return s.sameFontResource(other) && s.sameFont(other) && s.sameGeometry(other) && s.sameCompiler(other) && s.sameRaster(other) && s.sameSVG(other) && s.samePDF(other) && s.sameXPS(other)
}

// usesDefaultBackends 判断所有非空后端是否均为内置线程安全零值默认实现
// 返回: bool 是否可安全用于Fork并发渲染
func (s renderBackendState) usesDefaultBackends() bool {
	return (s.isFontResourceDefault() || s.backends.FontResources == nil || isZeroSFNTBackendValue(s.backends.FontResources)) &&
		(s.isFontDefault() || s.backends.Fonts == nil || isZeroSFNTBackendValue(s.backends.Fonts)) &&
		(s.isGeometryDefault() || s.backends.Geometry == nil || isZeroDefaultBackendValue(s.backends.Geometry)) &&
		(s.isCompilerDefault() || s.backends.Compiler == nil || isZeroDefaultBackendValue(s.backends.Compiler)) &&
		(s.isRasterDefault() || s.backends.Raster == nil || isZeroDefaultBackendValue(s.backends.Raster)) &&
		(s.isSVGDefault() || s.backends.SVG == nil || isZeroDefaultBackendValue(s.backends.SVG)) &&
		(s.isPDFDefault() || s.backends.PDF == nil || isZeroDefaultBackendValue(s.backends.PDF)) &&
		(s.isXPSDefault() || s.backends.XPS == nil || isZeroDefaultBackendValue(s.backends.XPS))
}

// allDefault 判断全部八项后端是否均处于未禁用的内置零值默认状态
// 返回: bool 是否全部等同默认组合
func (s renderBackendState) allDefault() bool {
	if s.rasterDisabled {
		return false
	}
	return (s.isFontResourceDefault() || isZeroSFNTBackendValue(s.backends.FontResources)) &&
		(s.isFontDefault() || isZeroSFNTBackendValue(s.backends.Fonts)) &&
		(s.isGeometryDefault() || isZeroDefaultBackendValue(s.backends.Geometry)) &&
		(s.isCompilerDefault() || isZeroDefaultBackendValue(s.backends.Compiler)) &&
		(s.isRasterDefault() || isZeroDefaultBackendValue(s.backends.Raster)) &&
		(s.isSVGDefault() || isZeroDefaultBackendValue(s.backends.SVG)) &&
		(s.isPDFDefault() || isZeroDefaultBackendValue(s.backends.PDF)) &&
		(s.isXPSDefault() || isZeroDefaultBackendValue(s.backends.XPS))
}

// usesDefaultFonts 判断字体资源与字体度量后端是否均为内置零值SFNTBackend
// 返回: bool 是否允许并发字体导入
func (s renderBackendState) usesDefaultFonts() bool {
	return (s.isFontResourceDefault() || isZeroSFNTBackendValue(s.backends.FontResources)) &&
		(s.isFontDefault() || isZeroSFNTBackendValue(s.backends.Fonts))
}

// canShareImportedFont 判断当前字体后端是否支持跨工作Goroutine共享只读字体实例
// 返回: bool 是否允许共享
func (s renderBackendState) canShareImportedFont() bool {
	return (s.isFontResourceDefault() || isAnySFNTBackendValue(s.backends.FontResources)) &&
		(s.isFontDefault() || isAnySFNTBackendValue(s.backends.Fonts) || isAnyDefaultBackendValue(s.backends.Fonts))
}

// usesDefaultStamp 判断签章编译依赖的字体、几何、编译与光栅后端是否均为内置线程安全实现
// 返回: bool 是否可跨Fork共享签章缓存
func (s renderBackendState) usesDefaultStamp() bool {
	return (s.isFontDefault() || s.backends.Fonts == nil || isAnySFNTBackendValue(s.backends.Fonts) || isAnyDefaultBackendValue(s.backends.Fonts)) &&
		(s.isGeometryDefault() || s.backends.Geometry == nil || isAnyDefaultBackendValue(s.backends.Geometry)) &&
		(s.isCompilerDefault() || s.backends.Compiler == nil || isAnyDefaultBackendValue(s.backends.Compiler) || isAnyOFDCompilerValue(s.backends.Compiler)) &&
		(s.isRasterDefault() || s.backends.Raster == nil || isAnyDefaultBackendValue(s.backends.Raster))
}

// isBuiltinSFNT 判断字体度量后端是否为内置SFNTBackend
// 返回: bool 是否为内置SFNT字体后端
func (s renderBackendState) isBuiltinSFNT() bool {
	return s.isFontDefault() || isAnySFNTBackendValue(s.backends.Fonts)
}

// isDefaultGeometry 判断几何后端是否为内置DefaultBackend
// 返回: bool 是否为内置默认几何后端
func (s renderBackendState) isDefaultGeometry() bool {
	return s.isGeometryDefault() || isAnyDefaultBackendValue(s.backends.Geometry)
}

// isDefaultCompiler 判断页面编译后端是否为内置DefaultBackend或OFDCompiler
// 返回: bool 是否为内置默认编译后端
func (s renderBackendState) isDefaultCompiler() bool {
	return s.isCompilerDefault() || isAnyDefaultBackendValue(s.backends.Compiler) || isAnyOFDCompilerValue(s.backends.Compiler)
}

// isDefaultRaster 判断光栅后端是否为内置DefaultBackend并返回其值副本
// 返回: DefaultBackend 默认光栅后端值, bool 是否为内置默认光栅后端
func (s renderBackendState) isDefaultRaster() (DefaultBackend, bool) {
	if s.isRasterDefault() {
		return DefaultBackend{}, true
	}
	return defaultRasterBackend(s.backends.Raster)
}

// isDefaultPDF 判断PDF导出后端是否为内置DefaultBackend
// 返回: bool 是否为内置默认PDF后端
func (s renderBackendState) isDefaultPDF() bool {
	return s.isPDFDefault() || isAnyDefaultBackendValue(s.backends.PDF)
}

// isDefaultXPS 判断XPS导出后端是否为内置DefaultBackend
// 返回: bool 是否为内置默认XPS后端
func (s renderBackendState) isDefaultXPS() bool {
	return s.isXPSDefault() || isAnyDefaultBackendValue(s.backends.XPS)
}

// Backends 返回当前后端配置副本，可修改后通过WithRenderBackends应用
// 返回: RenderBackends 后端组合
func (r *Renderer) Backends() RenderBackends {
	if r == nil {
		return RenderBackends{}
	}
	return r.backendState.materialize()
}

// CompilePage 编译与后端无关的光栅页面，可交给任意RasterBackend绘制
// 字形、描边、裁剪和底纹沿用文档语义，不交由后端重新排版
// 入参: page 页面内容
// 返回: *RasterPage 只读绘制页面, error 编译错误
func (r *Renderer) CompilePage(page *PageContent) (*RasterPage, error) {
	return r.CompilePageContext(context.Background(), page)
}

// CompilePageContext 编译页面并在对象遍历间响应取消，不返回未完成场景
// 单次后端操作完成后检查取消，nil使用后台Context
// 入参: ctx 取消Context, page 页面内容
// 返回: *RasterPage 只读绘制页面, error 编译或取消错误
func (r *Renderer) CompilePageContext(ctx context.Context, page *PageContent) (*RasterPage, error) {
	if r == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if page == nil {
		return nil, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.compatibility.Validate(); err != nil {
		return nil, err
	}
	compiler := r.backendState.compiler()
	if compiler == nil {
		return nil, fmt.Errorf("page compiler: %w", ErrBackendUnavailable)
	}
	previous := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = previous }()
	result, err := compiler.CompilePage(ctx, r, page)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	return result, err
}
