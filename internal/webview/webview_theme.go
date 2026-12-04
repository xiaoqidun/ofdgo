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
	"strings"

	"github.com/xiaoqidun/guigo"
	webuiassets "github.com/xiaoqidun/ofdgo/assets/webui"
)

// themeColors 返回应用对应外观的原生标题栏配色
// 入参: dark 是否使用深色
// 返回: guigo.TitleBarColors 标题栏配色
func themeColors(dark bool) guigo.TitleBarColors {
	if dark {
		return guigo.TitleBarColors{Background: "#20272b", Foreground: "#e0e7eb", InactiveBackground: "#242b30", InactiveForeground: "#9aa8b1"}
	}
	return guigo.TitleBarColors{Background: "#e8edee", Foreground: "#263238", InactiveBackground: "#eef1f3", InactiveForeground: "#728087"}
}

// resolveThemeDark 根据主题设置与系统偏好计算当前深色状态
// 入参: theme 主题设置
// 返回: bool 是否使用深色
func resolveThemeDark(theme string) bool {
	switch theme {
	case "dark":
		return true
	case "light":
		return false
	default:
		return guigo.SystemDark()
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

// themeIndex 在页面首次绘制前注入当前外观主题与材质属性
// 返回: []byte 页面内容, error 资源读取错误
func (h *host) themeIndex() ([]byte, error) {
	data, err := webuiassets.NativeFS.ReadFile("index.html")
	if err != nil {
		return nil, err
	}
	h.configMu.Lock()
	theme, material := h.config.Appearance.Theme, h.config.Appearance.Material
	h.configMu.Unlock()
	if theme == "" {
		theme = "system"
	}
	if material == "" {
		material = string(guigo.WindowSolid)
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
	return bytes.Replace(data, []byte(`<html lang="zh-CN">`), []byte(`<html lang="zh-CN" data-theme-mode="`+theme+`" data-window-choice="`+material+`" data-window-materials="`+strings.Join(materials, ",")+`"`+background+`>`), 1), nil
}

// setTheme 串行更新窗口配色及材质，仅在持久化字段变化时原子写入config.json
// 入参: theme 主题设置, dark 当前深色标志, material 窗口材质
// 返回: error 校验、持久化或窗口更新错误
func (h *host) setTheme(theme string, dark bool, material string) (err error) {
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
	h.configMu.Lock()
	defer h.configMu.Unlock()
	window := h.waitWindow()
	if window == nil {
		return fmt.Errorf("窗口尚未就绪")
	}
	previous := h.config.Appearance
	previousDark := h.themeDark
	defer func() {
		if err != nil {
			err = errors.Join(err, window.SetWindowMaterial(windowMaterial(previous.Material)), window.SetTitleBarColors(themeColors(previousDark)))
		}
	}()
	if err = window.SetWindowMaterial(windowMaterial(appearance.Material)); err != nil {
		return err
	}
	if err = window.SetTitleBarColors(themeColors(dark)); err != nil {
		return err
	}
	if h.config.Appearance != appearance {
		next := h.config
		next.Appearance = appearance
		if err = h.saveConfigLocked(next); err != nil {
			return err
		}
	}
	h.themeDark = dark
	return nil
}
