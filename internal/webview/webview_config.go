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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo/internal/printer"
)

// applicationAppearance 保存持久化外观主题与窗口材质配置
type applicationAppearance struct {
	Theme    string `json:"theme"`
	Material string `json:"material"`
}

// applicationCompatibility 保存持久化非标准OFD文档兼容配置
type applicationCompatibility struct {
	PathCase        string `json:"pathCase"`
	ImageMask       string `json:"imageMask"`
	StampBackground string `json:"stampBackground"`
	StampOpacity    int    `json:"stampOpacity"`
}

// applicationVirtualPrinter 保存持久化本地与局域网IPP虚拟打印配置
type applicationVirtualPrinter struct {
	Enabled       bool   `json:"enabled"`
	SaveMode      string `json:"saveMode"`
	SaveDirectory string `json:"saveDirectory"`
	ListenAddress string `json:"listenAddress"`
}

// applicationConfig 汇总桌面端统一持久化配置，对应UserDataDir下的config.json
type applicationConfig struct {
	Appearance     applicationAppearance     `json:"appearance"`
	Compatibility  applicationCompatibility  `json:"compatibility"`
	VirtualPrinter applicationVirtualPrinter `json:"virtualPrinter"`
}

// defaultApplicationConfig 返回桌面端各项设置的初始默认值
// 返回: applicationConfig 默认配置
func defaultApplicationConfig() applicationConfig {
	return applicationConfig{
		Appearance: applicationAppearance{
			Theme:    "system",
			Material: string(guigo.WindowSolid),
		},
		Compatibility: applicationCompatibility{
			PathCase:        "strict",
			ImageMask:       "strict",
			StampBackground: "keep",
			StampOpacity:    100,
		},
		VirtualPrinter: applicationVirtualPrinter{
			Enabled:       false,
			SaveMode:      "prompt",
			ListenAddress: printer.DefaultListenAddr,
		},
	}
}

// validate 校验外观主题与窗口材质枚举值
// 返回: error 校验错误
func (a applicationAppearance) validate() error {
	if a.Theme != "system" && a.Theme != "light" && a.Theme != "dark" {
		return fmt.Errorf("主题无效")
	}
	if a.Material != string(guigo.WindowSolid) && a.Material != string(guigo.WindowAcrylic) && a.Material != string(guigo.WindowMicaAlt) {
		return fmt.Errorf("窗口材质无效")
	}
	return nil
}

// validate 校验非标兼容配置枚举值与取值范围
// 返回: error 校验错误
func (c applicationCompatibility) validate() error {
	if c.PathCase != "strict" && c.PathCase != "ignore" {
		return fmt.Errorf("包路径大小写配置无效")
	}
	if c.ImageMask != "strict" && c.ImageMask != "relaxed" {
		return fmt.Errorf("图像蒙版校验配置无效")
	}
	if c.StampBackground != "keep" && c.StampBackground != "transparent" {
		return fmt.Errorf("印章白色背景配置无效")
	}
	if c.StampOpacity < 1 || c.StampOpacity > 100 {
		return fmt.Errorf("印章不透明度需在1至100之间")
	}
	return nil
}

// normalize 校验并规范化虚拟打印配置，启用静默保存时要求保存目录已存在
// 返回: applicationVirtualPrinter 规范化后的配置, error 校验错误
func (v applicationVirtualPrinter) normalize() (applicationVirtualPrinter, error) {
	if strings.TrimSpace(v.ListenAddress) == "" {
		v.ListenAddress = printer.DefaultListenAddr
	}
	addr, err := printer.ValidateListenAddr(v.ListenAddress)
	if err != nil {
		return v, err
	}
	v.ListenAddress = addr
	v.SaveMode = strings.TrimSpace(v.SaveMode)
	if v.SaveMode == "" {
		v.SaveMode = "prompt"
	}
	if v.SaveMode != "prompt" && v.SaveMode != "silent" {
		return v, fmt.Errorf("保存方式无效")
	}
	if v.SaveMode == "prompt" {
		v.SaveDirectory = ""
		return v, nil
	}
	v.SaveDirectory = strings.TrimSpace(v.SaveDirectory)
	if strings.ContainsRune(v.SaveDirectory, 0) {
		return v, fmt.Errorf("保存目录无效")
	}
	if v.SaveDirectory == "" {
		return v, fmt.Errorf("静默保存需先选择保存目录")
	}
	absDir, err := filepath.Abs(v.SaveDirectory)
	if err != nil {
		return v, fmt.Errorf("保存目录无效: %w", err)
	}
	v.SaveDirectory = absDir
	if v.Enabled {
		info, err := os.Stat(v.SaveDirectory)
		if err != nil {
			return v, fmt.Errorf("保存目录不可用: %w", err)
		}
		if !info.IsDir() {
			return v, fmt.Errorf("保存路径不是目录")
		}
	}
	return v, nil
}

// loadConfig 在启动阶段读取config.json，文件不存在时使用默认值且不主动写入磁盘
// 返回: error 文件读取错误
func (h *host) loadConfig() error {
	defaults := defaultApplicationConfig()
	cfg := defaults
	data, err := os.ReadFile(h.configPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		var raw struct {
			Appearance     json.RawMessage `json:"appearance"`
			Compatibility  json.RawMessage `json:"compatibility"`
			VirtualPrinter json.RawMessage `json:"virtualPrinter"`
		}
		if json.Unmarshal(data, &raw) == nil {
			if len(raw.Appearance) > 0 {
				a := defaults.Appearance
				if json.Unmarshal(raw.Appearance, &a) == nil && a.validate() == nil {
					cfg.Appearance = a
				}
			}
			if len(raw.Compatibility) > 0 {
				c := defaults.Compatibility
				if json.Unmarshal(raw.Compatibility, &c) == nil && c.validate() == nil {
					cfg.Compatibility = c
				}
			}
			if len(raw.VirtualPrinter) > 0 {
				vp := defaults.VirtualPrinter
				if json.Unmarshal(raw.VirtualPrinter, &vp) == nil {
					if normalized, normErr := vp.normalize(); normErr == nil {
						cfg.VirtualPrinter = normalized
					} else if vp.SaveMode == "silent" {
						vp.SaveMode = "prompt"
						if fallback, fbErr := vp.normalize(); fbErr == nil {
							cfg.VirtualPrinter = fallback
						}
					}
				}
			}
		}
	}
	var sysDark bool
	sysReady := false
	if cfg.Appearance.Theme != "light" && cfg.Appearance.Theme != "dark" {
		sysDark = systemDark()
		sysReady = true
	}
	h.configMu.Lock()
	h.config = cfg
	h.systemDark = sysDark
	h.systemDarkReady = sysReady
	h.themeDark = resolveThemeDarkWithSystem(cfg.Appearance.Theme, sysDark)
	h.configMu.Unlock()
	return nil
}

// saveConfigLocked 将完整配置以2空格缩进格式原子写入config.json，调用方持有configMu
// 入参: cfg 待保存配置
// 返回: error 写入或重命名错误
func (h *host) saveConfigLocked(cfg applicationConfig) error {
	if h.configPath == "" {
		h.config = cfg
		return nil
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(h.configPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "config-*")
	if err != nil {
		return err
	}
	tmpPath := file.Name()
	defer os.Remove(tmpPath)
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmpPath, h.configPath); err != nil {
		return err
	}
	h.config = cfg
	return nil
}

// queryConfig 返回当前完整持久化配置快照
// 返回: applicationConfig 完整配置
func (h *host) queryConfig() applicationConfig {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	return h.config
}

// setCompatibility 校验并原子保存非标兼容配置
// 入参: value 非标兼容配置
// 返回: applicationCompatibility 已生效配置, error 校验或保存错误
func (h *host) setCompatibility(value applicationCompatibility) (applicationCompatibility, error) {
	if err := value.validate(); err != nil {
		return applicationCompatibility{}, err
	}
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.config.Compatibility == value {
		return value, nil
	}
	next := h.config
	next.Compatibility = value
	if err := h.saveConfigLocked(next); err != nil {
		return applicationCompatibility{}, err
	}
	return value, nil
}
