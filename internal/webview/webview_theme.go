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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"

	"github.com/xiaoqidun/guigo"
	webuiassets "github.com/xiaoqidun/ofdgo/assets/webui"
)

// systemDark 查询操作系统当前是否偏好深色外观
var systemDark = guigo.SystemDark

// themeColors 返回应用对应外观的原生标题栏配色
// 入参: dark 是否使用深色
// 返回: guigo.TitleBarColors 标题栏配色
func themeColors(dark bool) guigo.TitleBarColors {
	if dark {
		return guigo.TitleBarColors{Background: "#1a1c1f", Foreground: "#e6e9ec", InactiveBackground: "#1e2023", InactiveForeground: "#8e969e"}
	}
	return guigo.TitleBarColors{Background: "#eaedf0", Foreground: "#1f262a", InactiveBackground: "#eeeff1", InactiveForeground: "#757e85"}
}

// themeBackgroundColor 返回应用对应外观的原生窗口底色
// 入参: dark 是否使用深色
// 返回: string CSS十六进制背景色
func themeBackgroundColor(dark bool) string {
	if dark {
		return "#16181a"
	}
	return "#eeeff1"
}

// resolveThemeDarkWithSystem 根据主题设置与指定系统深色偏好计算当前深色状态
// 入参: theme 主题设置, sysDark 系统当前是否深色
// 返回: bool 是否使用深色
func resolveThemeDarkWithSystem(theme string, sysDark bool) bool {
	switch theme {
	case "dark":
		return true
	case "light":
		return false
	default:
		return sysDark
	}
}

// windowMaterial 将应用材质配置转换为当前平台支持的原生材质
// 入参: value 材质偏好
// 返回: guigo.WindowMaterial 可用的窗口材质
func windowMaterial(value string) guigo.WindowMaterial {
	material := guigo.WindowSolid
	switch value {
	case string(guigo.WindowMicaAlt):
		material = guigo.WindowMicaAlt
	case string(guigo.WindowAcrylic):
		material = guigo.WindowAcrylic
	}
	if !guigo.SupportsWindowMaterial(material) {
		return guigo.WindowSolid
	}
	return material
}

// stripWASMPreload 从桌面端HTML中移除浏览器WASM预加载标签，兼容LF、CRLF与缩进差异
// 入参: data 原始HTML字节内容
// 返回: []byte 移除WASM预加载标签后的HTML字节
func stripWASMPreload(data []byte) []byte {
	target := []byte(`<link rel="preload" href="./ofdgo.wasm" as="fetch" crossorigin>`)
	idx := bytes.Index(data, target)
	if idx < 0 {
		return data
	}
	start := idx
	for start > 0 && (data[start-1] == ' ' || data[start-1] == '\t') {
		start--
	}
	end := idx + len(target)
	for end < len(data) && (data[end] == ' ' || data[end] == '\t') {
		end++
	}
	atLineStart := start == 0 || data[start-1] == '\n'
	atLineEnd := end == len(data) || data[end] == '\n' || (data[end] == '\r' && end+1 < len(data) && data[end+1] == '\n')
	if atLineStart && atLineEnd {
		if end < len(data) && data[end] == '\r' && end+1 < len(data) && data[end+1] == '\n' {
			end += 2
		} else if end < len(data) && data[end] == '\n' {
			end++
		} else if start >= 2 && data[start-2] == '\r' && data[start-1] == '\n' {
			start -= 2
		} else if start >= 1 && data[start-1] == '\n' {
			start--
		}
	} else {
		start, end = idx, idx+len(target)
	}
	out := make([]byte, 0, len(data)-(end-start))
	out = append(out, data[:start]...)
	out = append(out, data[end:]...)
	return out
}

// defaultTitleBarGeometry 返回当前桌面平台内容标题栏的冷启动逻辑像素默认几何，消除首屏布局跳动
// 返回: guigo.TitleBarInfo 平台默认标题栏几何信息
func defaultTitleBarGeometry() guigo.TitleBarInfo {
	if runtime.GOOS == "windows" {
		return guigo.TitleBarInfo{Height: 32, Left: 0, Right: 138, Active: true, Maximized: true}
	}
	return guigo.TitleBarInfo{Height: 36, Left: 0, Right: 108, Active: true, Maximized: true}
}

// sanitizeNonNegFinite 将非有限或非正的浮点像素值归零
// 入参: value 原始逻辑像素值
// 返回: float64 规整后的非负有限浮点值
func sanitizeNonNegFinite(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	return value
}

// sanitizeTitleBarInfo 校验标题栏高度并规整左右留白为非负有限值
// 入参: info 原始原生标题栏几何信息
// 返回: guigo.TitleBarInfo 规整后的标题栏几何信息, bool 高度是否合法有效
func sanitizeTitleBarInfo(info guigo.TitleBarInfo) (guigo.TitleBarInfo, bool) {
	if math.IsNaN(info.Height) || math.IsInf(info.Height, 0) || info.Height <= 0 {
		return guigo.TitleBarInfo{}, false
	}
	info.Left = sanitizeNonNegFinite(info.Left)
	info.Right = sanitizeNonNegFinite(info.Right)
	return info, true
}

// formatCSSPixels 将逻辑像素浮点值规范格式化为紧凑CSS像素文本，非有限或负值归零
// 入参: value 逻辑像素值
// 返回: string 带px后缀的紧凑CSS数值文本
func formatCSSPixels(value float64) string {
	clean := sanitizeNonNegFinite(value)
	if clean == 0 {
		return "0px"
	}
	rounded := math.Round(clean*100) / 100
	return strconv.FormatFloat(rounded, 'f', -1, 64) + "px"
}

// buildTitleBarStyleVars 构造同时覆盖现有CSS与规范别名的初始标题栏几何内联变量文本
// 入参: info 初始标题栏几何信息
// 返回: string 内联CSS变量声明文本
func buildTitleBarStyleVars(info guigo.TitleBarInfo) string {
	h := formatCSSPixels(info.Height)
	l := formatCSSPixels(info.Left)
	r := formatCSSPixels(info.Right)
	return "--titlebar-height:" + h + ";--titlebar-left:" + l + ";--titlebar-right:" + r +
		";--ofdgo-titlebar-height:" + h + ";--ofdgo-titlebar-left-inset:" + l + ";--ofdgo-titlebar-right-inset:" + r + ";"
}

// updateTitleBarGeometry 缓存最新原生标题栏几何状态供首页HTML注入与重载复用
// 入参: info 原生标题栏几何信息
func (h *host) updateTitleBarGeometry(info guigo.TitleBarInfo) {
	clean, ok := sanitizeTitleBarInfo(info)
	if !ok {
		return
	}
	h.configMu.Lock()
	h.titleBar = clean
	h.titleBarReady = true
	h.configMu.Unlock()
}

// initialTitleBarGeometry 无STA阻塞地读取首页注入所需的初始标题栏几何信息
// 返回: guigo.TitleBarInfo 有效标题栏几何信息
func (h *host) initialTitleBarGeometry() guigo.TitleBarInfo {
	h.configMu.Lock()
	if h.titleBarReady {
		info := h.titleBar
		h.configMu.Unlock()
		if clean, ok := sanitizeTitleBarInfo(info); ok {
			return clean
		}
	} else {
		h.configMu.Unlock()
	}
	if h.titleBarInfoFn != nil {
		if info, err := h.titleBarInfoFn(); err == nil {
			if clean, ok := sanitizeTitleBarInfo(info); ok {
				h.updateTitleBarGeometry(clean)
				return clean
			}
		}
	}
	return defaultTitleBarGeometry()
}

// themeIndexWithETag 获取并按主题、材质、配置快照、宿主深浅色与初始标题栏几何缓存渲染后的首页字节与强ETag
// 返回: []byte 页面内容, string 强ETag, error 资源读取错误
func (h *host) themeIndexWithETag() ([]byte, string, error) {
	h.configMu.Lock()
	theme, material := h.config.Appearance.Theme, h.config.Appearance.Material
	hostDark, ready := h.systemDark, h.systemDarkReady
	cfgGen := h.configGen
	h.configMu.Unlock()
	if !ready {
		hostDark = systemDark()
		h.configMu.Lock()
		if !h.systemDarkReady {
			h.systemDark = hostDark
			h.systemDarkReady = true
			if h.config.Appearance.Theme == "" || h.config.Appearance.Theme == "system" {
				h.themeDark = hostDark
			}
		} else {
			hostDark = h.systemDark
		}
		h.configMu.Unlock()
	}
	switch theme {
	case "system", "light", "dark":
	default:
		theme = "system"
	}
	switch material {
	case string(guigo.WindowSolid), string(guigo.WindowAcrylic), string(guigo.WindowMicaAlt):
	default:
		material = string(guigo.WindowSolid)
	}
	tb := h.initialTitleBarGeometry()
	tbStyle := buildTitleBarStyleVars(tb)
	buildInitConfig := func() []byte {
		snapshot := h.initConfigSnapshot()
		snapshot.Appearance.Theme = theme
		snapshot.Appearance.Material = material
		if encoded, err := json.Marshal(snapshot); err == nil && len(encoded) > 0 {
			return encoded
		}
		return []byte("{}")
	}
	var cfgJSON []byte
	cacheKey := theme + "|" + material + "|" + strconv.FormatBool(hostDark) + "|" + tbStyle + "|" + strconv.FormatBool(tb.Active) + "|" + strconv.FormatBool(tb.Maximized) + "|" + strconv.FormatUint(cfgGen, 10)
	if cfgGen == 0 {
		cfgJSON = buildInitConfig()
		cacheKey += "|" + string(cfgJSON)
	}
	h.configMu.Lock()
	if h.themeIndexKey == cacheKey && len(h.themeIndexData) > 0 {
		cachedData, cachedETag := h.themeIndexData, h.themeIndexETag
		h.configMu.Unlock()
		return cachedData, cachedETag, nil
	}
	h.configMu.Unlock()
	if len(cfgJSON) == 0 {
		cfgJSON = buildInitConfig()
	}
	data, err := webuiassets.NativeFS.ReadFile("index.html")
	if err != nil {
		return nil, "", err
	}
	effectiveTheme := "light"
	if resolveThemeDarkWithSystem(theme, hostDark) {
		effectiveTheme = "dark"
	}
	materials := []string{string(guigo.WindowSolid)}
	for _, choice := range []string{string(guigo.WindowAcrylic), string(guigo.WindowMicaAlt)} {
		if windowMaterial(choice) != guigo.WindowSolid {
			materials = append(materials, choice)
		}
	}
	background := ""
	if activeMaterial := windowMaterial(material); activeMaterial != guigo.WindowSolid {
		background = ` data-window-material="` + string(activeMaterial) + `"`
	}
	data = bytes.Replace(data, []byte(`<html lang="zh-CN">`), []byte(`<html lang="zh-CN" data-theme="`+effectiveTheme+`" data-theme-mode="`+theme+`" data-window-choice="`+material+`" data-window-materials="`+strings.Join(materials, ",")+`"`+background+` style="`+tbStyle+`">`), 1)
	data = bytes.Replace(data, []byte(`<div id="documentTitleBar" class="document-titlebar">`), []byte(`<div id="documentTitleBar" class="document-titlebar" data-active="`+strconv.FormatBool(tb.Active)+`" data-maximized="`+strconv.FormatBool(tb.Maximized)+`">`), 1)
	data = stripWASMPreload(data)
	tbJSON, marshalErr := json.Marshal(struct {
		Height    float64 `json:"height"`
		Left      float64 `json:"left"`
		Right     float64 `json:"right"`
		Active    bool    `json:"active"`
		Maximized bool    `json:"maximized"`
	}{
		Height:    math.Round(sanitizeNonNegFinite(tb.Height)*100) / 100,
		Left:      math.Round(sanitizeNonNegFinite(tb.Left)*100) / 100,
		Right:     math.Round(sanitizeNonNegFinite(tb.Right)*100) / 100,
		Active:    tb.Active,
		Maximized: tb.Maximized,
	})
	if marshalErr != nil || len(tbJSON) == 0 {
		tbJSON = []byte("{}")
	}
	themeScript := []byte(`<script src="./ofdgo_theme.js"></script>`)
	inject := []byte(`<script>window.__OFDGO_HOST_DARK__=` + strconv.FormatBool(hostDark) + `;window.__OFDGO_TITLEBAR_INFO__=` + string(tbJSON) + `;window.__OFDGO_INIT_CONFIG__=` + string(cfgJSON) + `;</script>` + "\n\t" + `<script src="./ofdgo_theme.js"></script>`)
	rendered := bytes.Replace(data, themeScript, inject, 1)
	etag := contentETag(rendered)
	h.configMu.Lock()
	h.themeIndexKey = cacheKey
	h.themeIndexData = rendered
	h.themeIndexETag = etag
	h.configMu.Unlock()
	return rendered, etag, nil
}

// handleSystemThemeChanged 响应操作系统深浅色变化，同步更新宿主标题栏配色与背景色并推送事件至前端
// 入参: dark 操作系统当前是否为深色模式
func (h *host) handleSystemThemeChanged(dark bool) {
	h.themeMu.Lock()
	h.configMu.Lock()
	h.systemDark = dark
	h.systemDarkReady = true
	theme := h.config.Appearance.Theme
	followSystem := theme == "" || theme == "system"
	prevDark := h.themeDark
	if followSystem {
		h.themeDark = dark
	}
	h.configMu.Unlock()
	if followSystem && dark != prevDark {
		var window *guigo.Window
		if h.setTitleBarColorsFn == nil || h.setBackgroundColorFn == nil {
			h.mu.Lock()
			window = h.window
			h.mu.Unlock()
		}
		if h.setTitleBarColorsFn != nil {
			_ = h.setTitleBarColorsFn(themeColors(dark))
		} else if window != nil {
			_ = window.SetTitleBarColors(themeColors(dark))
		}
		if h.setBackgroundColorFn != nil {
			_ = h.setBackgroundColorFn(themeBackgroundColor(dark))
		} else if window != nil {
			_ = window.SetBackgroundColor(themeBackgroundColor(dark))
		}
	}
	h.themeMu.Unlock()
	h.emit("ofdgo.systemTheme", map[string]any{"dark": dark})
}

// setTheme 串行更新窗口配色及材质，仅在持久化字段变化时原子写入config.json
// 入参: theme 主题设置, dark 当前深色标志, material 窗口材质
// 返回: error 校验、持久化或窗口更新错误
func (h *host) setTheme(theme string, dark bool, material string) error {
	appearance := applicationAppearance{Theme: theme, Material: material}
	if err := appearance.validate(); err != nil {
		return err
	}
	switch theme {
	case "light":
		dark = false
	case "dark":
		dark = true
	}
	h.themeMu.Lock()
	defer h.themeMu.Unlock()
	setMaterial := h.setWindowMaterialFn
	setColors := h.setTitleBarColorsFn
	setBackground := h.setBackgroundColorFn
	if setMaterial == nil || setColors == nil || setBackground == nil {
		window := h.waitWindow()
		if window == nil {
			return fmt.Errorf("窗口尚未就绪")
		}
		if setMaterial == nil {
			setMaterial = window.SetWindowMaterial
		}
		if setColors == nil {
			setColors = window.SetTitleBarColors
		}
		if setBackground == nil {
			setBackground = window.SetBackgroundColor
		}
	}
	if theme == "system" {
		h.configMu.Lock()
		if !h.systemDarkReady {
			h.systemDark = systemDark()
			h.systemDarkReady = true
		}
		dark = h.systemDark
		h.configMu.Unlock()
	}
	return h.applyThemeLocked(appearance, dark, setMaterial, setColors, setBackground)
}

// applyThemeLocked 在themeMu保护下执行窗口跨线程外观更新，仅读写配置时短持configMu
// 入参: appearance 目标外观配置, dark 目标深色状态, setMaterial 窗口材质更新回调, setColors 标题栏配色更新回调, setBackground 窗口背景色更新回调
// 返回: error 更新或持久化错误
func (h *host) applyThemeLocked(appearance applicationAppearance, dark bool, setMaterial func(guigo.WindowMaterial) error, setColors func(guigo.TitleBarColors) error, setBackground func(string) error) (err error) {
	h.configMu.Lock()
	previous := h.config.Appearance
	previousDark := h.themeDark
	h.configMu.Unlock()
	defer func() {
		if err != nil {
			bgErr := setBackground(themeBackgroundColor(previousDark))
			colorErr := setColors(themeColors(previousDark))
			matErr := setMaterial(windowMaterial(previous.Material))
			err = errors.Join(err, bgErr, colorErr, matErr)
		}
	}()
	if err = setBackground(themeBackgroundColor(dark)); err != nil {
		return err
	}
	if err = setColors(themeColors(dark)); err != nil {
		return err
	}
	if err = setMaterial(windowMaterial(appearance.Material)); err != nil {
		return err
	}
	h.configMu.Lock()
	if h.config.Appearance != appearance {
		next := h.config
		next.Appearance = appearance
		err = h.saveConfigLocked(next)
	}
	if err == nil {
		h.themeDark = dark
	}
	h.configMu.Unlock()
	return err
}
