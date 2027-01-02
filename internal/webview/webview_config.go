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
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
	"github.com/xiaoqidun/ofdgo/internal/printer"
)

// applicationAppearance 保存持久化外观主题与窗口材质配置
type applicationAppearance struct {
	Theme    string `json:"theme"`
	Material string `json:"material"`
}

// applicationCompatibility 保存持久化非标准OFD文档兼容配置
type applicationCompatibility struct {
	PathCase        ofdgo.PathCaseMode        `json:"pathCase"`
	ImageMask       ofdgo.ImageMaskMode       `json:"imageMask"`
	StampBackground ofdgo.StampBackgroundMode `json:"stampBackground"`
	StampBlend      ofdgo.StampBlendMode      `json:"stampBlend"`
	StampOpacity    int                       `json:"stampOpacity"`
}

// applicationIntelligenceProfile 保存单条智能引擎接口配置的协议、地址、密钥与模型
type applicationIntelligenceProfile struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Endpoint string `json:"endpoint"`
	Key      string `json:"key"`
	HasKey   bool   `json:"hasKey,omitempty"`
	Model    string `json:"model"`
}

// applicationIntelligence 保存持久化智能引擎开关与多套独立接口配置
type applicationIntelligence struct {
	Enabled  bool                             `json:"enabled"`
	Current  string                           `json:"current"`
	Profiles []applicationIntelligenceProfile `json:"profiles"`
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
	Intelligence   applicationIntelligence   `json:"intelligence"`
	VirtualPrinter applicationVirtualPrinter `json:"virtualPrinter"`
}

// applicationConfigSnapshot 在持久化配置基础上附带当前平台的静态宿主能力
type applicationConfigSnapshot struct {
	applicationConfig
	AssociationSupported bool `json:"associationSupported"`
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
			PathCase:        ofdgo.PathCaseStrict,
			ImageMask:       ofdgo.ImageMaskStrict,
			StampBackground: ofdgo.StampBackgroundKeep,
			StampBlend:      ofdgo.StampBlendNormal,
			StampOpacity:    100,
		},
		Intelligence: applicationIntelligence{
			Enabled: false,
			Current: "Google Gemini",
			Profiles: []applicationIntelligenceProfile{
				{
					Name:     "Google Gemini",
					Protocol: "gemini",
					Endpoint: "https://generativelanguage.googleapis.com/v1",
				},
			},
		},
		VirtualPrinter: applicationVirtualPrinter{
			Enabled:       false,
			SaveMode:      "prompt",
			ListenAddress: printer.DefaultListenAddr,
		},
	}
}

// parseIntelligenceConfig 将前端对象映射解码为强类型智能引擎配置
// 入参: args 前端参数映射
// 返回: applicationIntelligence 配置结构, error 解码错误
func parseIntelligenceConfig(args map[string]any) (applicationIntelligence, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return applicationIntelligence{}, fmt.Errorf("智能引擎配置无效")
	}
	var cfg applicationIntelligence
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return applicationIntelligence{}, fmt.Errorf("智能引擎配置无效")
	}
	return cfg, nil
}

// sameEndpointHost 判断两个HTTP或HTTPS接口地址的主机名与有效端口是否一致，空值或无效地址返回false
// 入参: a 既有接口地址, b 目标接口地址
// 返回: bool 主机与有效端口是否一致
func sameEndpointHost(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua == nil || ub == nil {
		return false
	}
	sa := strings.ToLower(ua.Scheme)
	sb := strings.ToLower(ub.Scheme)
	if (sa != "http" && sa != "https") || (sb != "http" && sb != "https") {
		return false
	}
	ha := strings.ToLower(ua.Hostname())
	hb := strings.ToLower(ub.Hostname())
	if ha == "" || hb == "" || ha != hb {
		return false
	}
	pa := ua.Port()
	if pa == "" {
		if sa == "https" {
			pa = "443"
		} else {
			pa = "80"
		}
	}
	pb := ub.Port()
	if pb == "" {
		if sb == "https" {
			pb = "443"
		} else {
			pb = "80"
		}
	}
	return pa == pb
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
	if c.PathCase != ofdgo.PathCaseStrict && c.PathCase != ofdgo.PathCaseIgnore {
		return fmt.Errorf("包路径大小写配置无效")
	}
	if c.ImageMask != ofdgo.ImageMaskStrict && c.ImageMask != ofdgo.ImageMaskRelaxed {
		return fmt.Errorf("图像蒙版校验配置无效")
	}
	if c.StampBackground != ofdgo.StampBackgroundKeep && c.StampBackground != ofdgo.StampBackgroundTransparent {
		return fmt.Errorf("印章白色背景配置无效")
	}
	if c.StampBlend != ofdgo.StampBlendNormal && c.StampBlend != ofdgo.StampBlendMultiply {
		return fmt.Errorf("印章混合模式配置无效")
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

// normalize 校验并规范化智能引擎多配置项
// 返回: applicationIntelligence 规范化后的配置, error 校验错误
func (i applicationIntelligence) normalize() (applicationIntelligence, error) {
	return i.normalizeWithExisting(applicationIntelligence{})
}

// normalizeWithExisting 校验并规范化智能引擎配置，对脱敏回传项按既有持久化配置自动回填密钥
// 入参: existing 当前已持久化的智能引擎配置
// 返回: applicationIntelligence 规范化后的配置, error 校验错误
func (i applicationIntelligence) normalizeWithExisting(existing applicationIntelligence) (applicationIntelligence, error) {
	out := applicationIntelligence{
		Enabled:  i.Enabled,
		Profiles: make([]applicationIntelligenceProfile, 0, len(i.Profiles)),
	}
	if len(i.Profiles) == 0 {
		return out, nil
	}
	prevByName := make(map[string]int, len(existing.Profiles))
	for idx, prev := range existing.Profiles {
		if keyName := strings.TrimSpace(prev.Name); keyName != "" {
			prevByName[keyName] = idx
		}
	}
	claimed := make([]bool, len(existing.Profiles))
	pendingRestore := make([]int, 0)
	seen := make(map[string]struct{}, len(i.Profiles))
	for idx, src := range i.Profiles {
		name := strings.TrimSpace(src.Name)
		if name == "" {
			return applicationIntelligence{}, fmt.Errorf("配置名不能为空")
		}
		if _, dup := seen[name]; dup {
			return applicationIntelligence{}, fmt.Errorf("配置名已存在")
		}
		seen[name] = struct{}{}
		proto := strings.ToLower(strings.TrimSpace(src.Protocol))
		if proto == "" {
			proto = "gemini"
		}
		if proto != "gemini" && proto != "openai" && proto != "anthropic" {
			return applicationIntelligence{}, fmt.Errorf("接口协议无效")
		}
		ep := strings.TrimRight(strings.TrimSpace(src.Endpoint), "/")
		if ep != "" {
			parsed, err := url.Parse(ep)
			if err != nil || parsed == nil {
				return applicationIntelligence{}, fmt.Errorf("接口地址无效")
			}
			scheme := strings.ToLower(parsed.Scheme)
			if (scheme != "http" && scheme != "https") || parsed.Host == "" {
				return applicationIntelligence{}, fmt.Errorf("接口地址无效")
			}
		}
		key := strings.TrimSpace(src.Key)
		if prevIdx, ok := prevByName[name]; ok {
			claimed[prevIdx] = true
			existingEP := strings.TrimRight(strings.TrimSpace(existing.Profiles[prevIdx].Endpoint), "/")
			if key == "" && src.HasKey && ((existingEP == "" && ep == "") || sameEndpointHost(existingEP, ep)) {
				key = existing.Profiles[prevIdx].Key
			}
		} else if key == "" && src.HasKey {
			pendingRestore = append(pendingRestore, idx)
		}
		out.Profiles = append(out.Profiles, applicationIntelligenceProfile{
			Name:     name,
			Protocol: proto,
			Endpoint: ep,
			Key:      key,
			Model:    strings.TrimSpace(src.Model),
		})
	}
	for _, idx := range pendingRestore {
		cur := &out.Profiles[idx]
		if idx < len(existing.Profiles) && !claimed[idx] && existing.Profiles[idx].Key != "" && existing.Profiles[idx].Protocol == cur.Protocol && existing.Profiles[idx].Endpoint == cur.Endpoint {
			cur.Key = existing.Profiles[idx].Key
			claimed[idx] = true
			continue
		}
		matchIdx := -1
		matchCount := 0
		for prevIdx, prev := range existing.Profiles {
			if claimed[prevIdx] || prev.Key == "" {
				continue
			}
			if prev.Protocol == cur.Protocol && prev.Endpoint == cur.Endpoint {
				matchIdx = prevIdx
				matchCount++
			}
		}
		if matchCount == 1 {
			cur.Key = existing.Profiles[matchIdx].Key
			claimed[matchIdx] = true
			continue
		}
		if idx < len(existing.Profiles) && !claimed[idx] && existing.Profiles[idx].Key != "" {
			existingEP := strings.TrimRight(strings.TrimSpace(existing.Profiles[idx].Endpoint), "/")
			if (existingEP == "" && cur.Endpoint == "") || sameEndpointHost(existingEP, cur.Endpoint) {
				cur.Key = existing.Profiles[idx].Key
				claimed[idx] = true
			}
		}
	}
	current := strings.TrimSpace(i.Current)
	if _, ok := seen[current]; !ok {
		current = out.Profiles[0].Name
	}
	out.Current = current
	return out, nil
}

// clone 返回智能引擎配置的独立深拷贝
// 返回: applicationIntelligence 独立副本
func (i applicationIntelligence) clone() applicationIntelligence {
	out := i
	out.Profiles = make([]applicationIntelligenceProfile, len(i.Profiles))
	copy(out.Profiles, i.Profiles)
	return out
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
			Intelligence   json.RawMessage `json:"intelligence"`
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
			if len(raw.Intelligence) > 0 {
				intel := defaults.Intelligence.clone()
				if json.Unmarshal(raw.Intelligence, &intel) == nil {
					if normalized, normErr := intel.normalize(); normErr == nil {
						cfg.Intelligence = normalized
					}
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
	h.configGen++
	h.themeIndexKey = ""
	h.themeIndexData = nil
	h.themeIndexETag = ""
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
		h.configGen++
		h.themeIndexKey = ""
		h.themeIndexData = nil
		h.themeIndexETag = ""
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
	_ = file.Chmod(0600)
	_, writeErr := file.Write(data)
	var syncErr error
	if writeErr == nil {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := basefile.Replace(tmpPath, h.configPath); err != nil {
		return err
	}
	h.config = cfg
	h.configGen++
	h.themeIndexKey = ""
	h.themeIndexData = nil
	h.themeIndexETag = ""
	return nil
}

// queryConfig 返回当前完整持久化配置快照
// 返回: applicationConfig 完整配置
func (h *host) queryConfig() applicationConfig {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	out := h.config
	out.Intelligence = h.config.Intelligence.clone()
	return out
}

// queryConfigSnapshot 返回面向前端的配置快照与平台静态文件关联支持状态
// 返回: applicationConfigSnapshot 前端初始化配置快照
func (h *host) queryConfigSnapshot() applicationConfigSnapshot {
	return applicationConfigSnapshot{
		applicationConfig:    h.queryConfig(),
		AssociationSupported: guigo.FileAssociationSupported(),
	}
}

// initConfigSnapshot 返回用于桌面首页内联注入的脱敏配置快照，剥离全部智能引擎明文API密钥并保留hasKey标记
// 返回: applicationConfigSnapshot 脱敏后的首页初始化配置快照
func (h *host) initConfigSnapshot() applicationConfigSnapshot {
	snapshot := h.queryConfigSnapshot()
	for i := range snapshot.Intelligence.Profiles {
		snapshot.Intelligence.Profiles[i].HasKey = snapshot.Intelligence.Profiles[i].Key != ""
		snapshot.Intelligence.Profiles[i].Key = ""
	}
	return snapshot
}

// setIntelligence 校验并原子保存智能引擎配置
// 入参: value 智能引擎配置
// 返回: applicationIntelligence 已生效配置, error 校验或保存错误
func (h *host) setIntelligence(value applicationIntelligence) (applicationIntelligence, error) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	normalized, err := value.normalizeWithExisting(h.config.Intelligence)
	if err != nil {
		return applicationIntelligence{}, err
	}
	if h.config.Intelligence.Enabled == normalized.Enabled && h.config.Intelligence.Current == normalized.Current && slices.Equal(h.config.Intelligence.Profiles, normalized.Profiles) {
		return normalized, nil
	}
	next := h.config
	next.Intelligence = normalized.clone()
	if err := h.saveConfigLocked(next); err != nil {
		return applicationIntelligence{}, err
	}
	return normalized, nil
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
