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
	"context"
	"fmt"
	"image"
	"strings"
)

// CompatibilityOptions 配置非标准OFD文件的兼容选项，零值严格遵循GB/T 33190标准
// IgnorePathCase在精确路径未命中且忽略大小写匹配唯一时回退至实际包内路径
// RelaxImageMask放宽图像蒙版的尺寸一致性与格式限制
// TransparentStampBackground将印章的白色背景转换为透明
// StampOpacity设置印章整体不透明度百分比(1至100)，0或100保持原始不透明度
type CompatibilityOptions struct {
	IgnorePathCase             bool `json:"ignorePathCase,omitempty"`
	RelaxImageMask             bool `json:"relaxImageMask,omitempty"`
	TransparentStampBackground bool `json:"transparentStampBackground,omitempty"`
	StampOpacity               int  `json:"stampOpacity,omitempty"`
}

// Validate 检查非标准兼容选项的参数范围
// 返回: error 参数错误
func (o CompatibilityOptions) Validate() error {
	if o.StampOpacity < 0 || o.StampOpacity > 100 {
		return fmt.Errorf("compatibility stamp opacity must be between 0 and 100")
	}
	return nil
}

// normalized 归一化合法默认取值，将100%与零值统一便于比较和缓存隔离
// 返回: CompatibilityOptions 归一化后的非标准兼容选项
func (o CompatibilityOptions) normalized() CompatibilityOptions {
	if o.StampOpacity == 100 {
		o.StampOpacity = 0
	}
	return o
}

// mergeCompatibility 合并两组非标准兼容选项，布尔开关按逻辑或合并，非零印章不透明度以primary优先
// 入参: primary 主兼容选项, secondary 补充兼容选项
// 返回: CompatibilityOptions 合并后的兼容选项
func mergeCompatibility(primary, secondary CompatibilityOptions) CompatibilityOptions {
	merged := CompatibilityOptions{
		IgnorePathCase:             primary.IgnorePathCase || secondary.IgnorePathCase,
		RelaxImageMask:             primary.RelaxImageMask || secondary.RelaxImageMask,
		TransparentStampBackground: primary.TransparentStampBackground || secondary.TransparentStampBackground,
		StampOpacity:               primary.StampOpacity,
	}
	if merged.StampOpacity == 0 {
		merged.StampOpacity = secondary.StampOpacity
	}
	return merged
}

// stampAlphaByte 返回印章整体不透明度对应的单字节透明度因子
// 返回: uint8 不透明度字节(255表示保持原样)
func (o CompatibilityOptions) stampAlphaByte() uint8 {
	if o.StampOpacity <= 0 || o.StampOpacity >= 100 {
		return 255
	}
	return uint8((o.StampOpacity*255 + 50) / 100)
}

// WithCompatibility 设置阅读器及派生编辑器、渲染器与验签默认继承的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: ReaderOption 阅读选项
func WithCompatibility(options CompatibilityOptions) ReaderOption {
	return func(settings *readerOptions) { settings.compatibility = options }
}

// Compatibility 返回阅读器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (r *Reader) Compatibility() CompatibilityOptions {
	if r == nil {
		return CompatibilityOptions{}
	}
	return r.compatibility
}

// SetCompatibility 同步更新阅读器的非标准兼容选项并在路径规则变更时清理受影响的只读缓存
// 入参: options 非标准兼容选项
func (r *Reader) SetCompatibility(options CompatibilityOptions) {
	if r == nil {
		return
	}
	prev := r.compatibility
	r.compatibility = options
	if options.IgnorePathCase {
		r.ensureArchiveLower()
	}
	if prev.IgnorePathCase != options.IgnorePathCase && r.memPages == nil {
		r.pageContents = newRenderCache[pageContentKey, PageContent](r.runtime, 16<<20)
		clear(r.pageHeaderCache)
		if r.pageHeaders != nil {
			r.pageHeaders = &pageHeaderStore{items: make(map[string]pageHeaderEntry)}
		}
		if r.stampSealCache != nil {
			r.stampSealCache = newStampSealCache(r.runtime)
		}
		r.resFileCache = make(map[string]*parsedRes)
		r.resourcesRead = make(map[string]bool)
		r.fontResourcesRead = false
		r.imageCatalog = nil
		r.resourceInfoCache = nil
		r.annotIndexLoaded = false
		r.annots, r.annotationFiles, r.pageAnnotFiles, r.pageAnnotsLoaded = nil, nil, nil, nil
		r.pageAnnotCanon, r.annotCanon, r.annotCanonLen = nil, nil, 0
		r.sigIndexLoaded = false
		r.stamps, r.pendingStamps, r.pageStampsLoaded = nil, nil, nil
		r.pendingStampKeys, r.stampCanon, r.stampCanonLen = nil, nil, 0
		if r.doc != nil {
			if strings.TrimSpace(r.doc.Attachments.Path) != "" {
				r.doc.Attachments.Attachment = nil
			}
			r.relatedPending = true
			if r.ofd != nil && r.documentRoot != "" {
				_ = r.reloadDocumentResourcesContext(context.Background(), r.doc)
			}
		}
	}
}

// WithRenderCompatibility 覆盖渲染器使用的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: RendererOption 渲染选项
func WithRenderCompatibility(options CompatibilityOptions) RendererOption {
	return func(r *Renderer) { r.compatibility = options }
}

// Compatibility 返回渲染器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (r *Renderer) Compatibility() CompatibilityOptions {
	if r == nil {
		return CompatibilityOptions{}
	}
	return r.compatibility
}

// SetCompatibility 更新渲染器当前的非标准兼容选项并重置受影响的缓存
// 入参: options 非标准兼容选项
func (r *Renderer) SetCompatibility(options CompatibilityOptions) {
	if r == nil {
		return
	}
	prev := r.compatibility
	r.compatibility = options
	if prev.normalized() != options.normalized() {
		r.resetCompatibilityCaches(prev.IgnorePathCase != options.IgnorePathCase)
	}
}

// resetCompatibilityCaches 清理渲染器中依赖非标准兼容选项的局部状态与路径缓存
// 入参: pathCaseChanged 是否变更包路径大小写兼容模式
func (r *Renderer) resetCompatibilityCaches(pathCaseChanged bool) {
	if r.backendStates != nil {
		for _, state := range r.backendStates {
			if resetter, ok := state.(backendCompatibilityResetter); ok && resetter != nil {
				resetter.resetCompatibility()
			}
		}
		delete(r.backendStates, stampContentStateKey{})
	}
	if pathCaseChanged {
		if r.reader != nil {
			r.drawParams = r.reader.drawParamCache
			r.compositeGraphicUnits = r.reader.compositeGraphicUnitCache
			r.hasBaseScope = false
			r.scopedDrawParams = nil
			r.scopedComposites = nil
		}
		r.imageCache = newRenderCache[string, image.Image](r.runtime(), imageCacheLimit)
		r.templatePages = nil
		clear(r.templatePageCache)
		var nextShared map[any]any
		if r.sharedBackendStates != nil {
			nextShared = make(map[any]any, len(r.sharedBackendStates))
			for key, val := range r.sharedBackendStates {
				if _, ok := key.(sharedPathCacheKey); !ok {
					nextShared[key] = val
				}
			}
		}
		r.resetFontCache()
		if nextShared != nil {
			r.sharedBackendStates = nextShared
		}
	}
}

// Compatibility 返回编辑器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (e *Editor) Compatibility() CompatibilityOptions {
	if e == nil {
		return CompatibilityOptions{}
	}
	return e.compatibility
}

// SetCompatibility 更新编辑器及其源阅读器快照使用的非标准兼容选项
// 入参: options 非标准兼容选项
func (e *Editor) SetCompatibility(options CompatibilityOptions) {
	if e == nil {
		return
	}
	e.compatibility = options
	e.fontRenderer = nil
	if e.source != nil && e.source.reader != nil {
		e.source.reader.SetCompatibility(options)
	}
	if e.ownedReader != nil {
		e.ownedReader.SetCompatibility(options)
	}
}

// WithSignatureCompatibility 覆盖单次签名验证使用的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: SignatureVerifyOption 签名验证选项
func WithSignatureCompatibility(options CompatibilityOptions) SignatureVerifyOption {
	return func(o *signatureVerifyOptions) {
		o.compatibility = options
		o.hasCompatibility = true
	}
}
