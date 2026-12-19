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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"bytes"
	"errors"
	"fmt"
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
		return guigo.TitleBarColors{Background: "#20272b", Foreground: "#e0e7eb", InactiveBackground: "#242b30", InactiveForeground: "#9aa8b1"}
	}
	return guigo.TitleBarColors{Background: "#e8edee", Foreground: "#263238", InactiveBackground: "#eef1f3", InactiveForeground: "#728087"}
}

// themeBackgroundColor 返回应用对应外观的原生窗口底色
// 入参: dark 是否使用深色
// 返回: string CSS十六进制背景色
func themeBackgroundColor(dark bool) string {
	if dark {
		return "#1b2024"
	}
	return "#eef1f3"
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

// themeIndex 在页面首次绘制前移除浏览器WASM预加载并注入当前外观主题、材质属性与宿主深浅色初始标记
// 返回: []byte 页面内容, error 资源读取错误
func (h *host) themeIndex() ([]byte, error) {
	data, _, err := h.themeIndexWithETag()
	return data, err
}

// themeIndexWithETag 获取并按主题、材质与宿主深浅色状态缓存渲染后的首页字节与强ETag
// 返回: []byte 页面内容, string 强ETag, error 资源读取错误
func (h *host) themeIndexWithETag() ([]byte, string, error) {
	h.configMu.Lock()
	theme, material := h.config.Appearance.Theme, h.config.Appearance.Material
	hostDark, ready := h.systemDark, h.systemDarkReady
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
	cacheKey := theme + "|" + material + "|" + strconv.FormatBool(hostDark)
	h.configMu.Lock()
	if h.themeIndexKey == cacheKey && len(h.themeIndexData) > 0 {
		cachedData, cachedETag := h.themeIndexData, h.themeIndexETag
		h.configMu.Unlock()
		return cachedData, cachedETag, nil
	}
	h.configMu.Unlock()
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
	if windowMaterial(material) != guigo.WindowSolid {
		background = " data-window-material"
	}
	data = bytes.Replace(data, []byte(`<html lang="zh-CN">`), []byte(`<html lang="zh-CN" data-theme="`+effectiveTheme+`" data-theme-mode="`+theme+`" data-window-choice="`+material+`" data-window-materials="`+strings.Join(materials, ",")+`"`+background+`>`), 1)
	data = stripWASMPreload(data)
	themeScript := []byte(`<script src="./ofdgo_theme.js"></script>`)
	inject := []byte(`<script>window.__OFDGO_HOST_DARK__=` + strconv.FormatBool(hostDark) + `;</script>` + "\n\t" + `<script src="./ofdgo_theme.js"></script>`)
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
	window := h.waitWindow()
	if window == nil {
		return fmt.Errorf("窗口尚未就绪")
	}
	return h.applyThemeLocked(appearance, dark, window.SetWindowMaterial, window.SetTitleBarColors, window.SetBackgroundColor)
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
			err = errors.Join(err, setMaterial(windowMaterial(previous.Material)), setColors(themeColors(previousDark)), setBackground(themeBackgroundColor(previousDark)))
		}
	}()
	if err = setMaterial(windowMaterial(appearance.Material)); err != nil {
		return err
	}
	if err = setColors(themeColors(dark)); err != nil {
		return err
	}
	if err = setBackground(themeBackgroundColor(dark)); err != nil {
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
