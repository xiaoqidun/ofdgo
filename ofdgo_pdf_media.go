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
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"mime"
	"path"
	"strings"
	"sync"
	"unsafe"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	basethreed "github.com/xiaoqidun/ofdgo/internal/base/threed"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfModelAttachmentLimit 限制单次转换保留的共享模型索引数量
const pdfModelAttachmentLimit = 1024

// errPDFMediaRead 标识媒体读取失败，避免作为可恢复的导航问题忽略
var errPDFMediaRead = errors.New("PDF media read failed")

// pdfMediaFileKey 区分媒体文件及注册用途，避免重复解码或调用文件解析器
type pdfMediaFileKey struct {
	Stream        *pdfgo.Stream
	Name          string
	System        pdfgo.Name
	Specification uintptr
	Attachment    bool
	Kind          string
	Format        string
}

// pdfMediaResource 保留资源标识和外部文件说明，避免缓存期间字典地址被复用
type pdfMediaResource struct {
	ID         string
	Dictionary pdfgo.Dictionary
}

// pdfMediaInstanceKey 区分播放目标与资源文件，避免不同注解共用控制状态
type pdfMediaInstanceKey struct {
	Page       int
	Reference  pdfgo.Reference
	Dictionary uintptr
	Resource   string
}

// pdfAttachmentKey 按显示名与原始数据复用PDF附件，不合并名称不同的附件
type pdfAttachmentKey struct {
	name   string
	digest [32]byte
}

// pdfRenditionImport 保存可转换事件中的屏幕关联，首次遇到呈现动作时建立
type pdfRenditionImport struct {
	actions map[pdfgo.Reference][]pdfgo.Dictionary
	media   map[pdfgo.Reference][]pdfRenditionResource
	err     error
}

// pdfRenditionResource 保存屏幕候选媒体及其独立控制标识
type pdfRenditionResource struct {
	ID   string
	Kind string
}

// pdfRenditionAssignment 区分同一屏幕的呈现定义，重复触发不重复登记
type pdfRenditionAssignment struct {
	Screen    pdfgo.Reference
	Rendition uintptr
}

// pdfThreeDKey 按流对象引用或流指针唯一标识三维模型源
type pdfThreeDKey struct {
	ref    pdfgo.Reference
	stream *pdfgo.Stream
}

// pdfSharedThreeDEntry 保存单次解码后的只读U3D模型结果
type pdfSharedThreeDEntry struct {
	done  chan struct{}
	model *basethreed.U3DModel
	err   error
}

// pdfSharedThreeDCache 在PDF转写会话及并行Worker间缓存已解码的只读U3D模型
type pdfSharedThreeDCache struct {
	mu      sync.Mutex
	entries map[pdfThreeDKey]*pdfSharedThreeDEntry
}

// pdfThreeDMarkupState 复用同页批注的宿主解析及模型校验，不保留模型解码缓冲
type pdfThreeDMarkupState struct {
	sources map[pdfgo.Reference]pdfgo.ThreeD
	sums    map[*pdfgo.Stream][16]byte
}

// pdfDictPointer 零反射获取PDF字典底层哈希表地址用于同实例身份去重
// 入参: dict PDF字典
// 返回: uintptr 字典底层指针，nil返回0
func pdfDictPointer(dict pdfgo.Dictionary) uintptr {
	if dict == nil {
		return 0
	}
	return *(*uintptr)(unsafe.Pointer(&dict))
}

// pdfMoviePlaybackSupported 判断OFD视频动作能否保持播放内容、声音及控制方式
// 入参: movie 视频信息, parameters 播放参数
// 返回: bool 是否可直接转换，不含播放窗口差异
func pdfMoviePlaybackSupported(movie pdfgo.Movie, parameters pdfgo.MovieActivation) bool {
	return (parameters.Start == nil || parameters.Start.Value == 0) && parameters.Duration == nil && parameters.Rate == 1 && parameters.Volume == 1 && !parameters.ShowControls && !parameters.Synchronous && parameters.Mode == "Once" && movie.Rotate == 0
}

// newPDFSharedThreeDCache 创建会话级U3D模型解码缓存
// 返回: *pdfSharedThreeDCache 并发安全缓存
func newPDFSharedThreeDCache() *pdfSharedThreeDCache {
	return &pdfSharedThreeDCache{entries: make(map[pdfThreeDKey]*pdfSharedThreeDEntry)}
}

// mediaInstance 为播放目标分配独立标识，同一目标的动作继续共用控制状态
// 入参: id 已注册的媒体资源, target 目标注解, page 所属页面索引
// 返回: string 独立资源标识, error 资源复制或取消错误
func (p *pdfImporter) mediaInstance(id string, target pdfgo.Annotation, page int) (string, error) {
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	key := pdfMediaInstanceKey{Page: page, Reference: target.Reference, Resource: id}
	if key.Reference == (pdfgo.Reference{}) {
		key.Dictionary = pdfDictPointer(target.Dictionary)
	}
	if resource, exists := p.mediaInstances[key]; exists {
		return resource.ID, nil
	}
	copy, err := p.editor.CopyMedia(id)
	if err != nil {
		return "", err
	}
	if p.mediaInstances == nil {
		p.mediaInstances = make(map[pdfMediaInstanceKey]pdfMediaResource)
	}
	p.recordUndoMediaInstance(key)
	p.mediaInstances[key] = pdfMediaResource{ID: copy, Dictionary: target.Dictionary}
	return copy, nil
}

// mediaResource 复用媒体文件的注册结果，区分格式、类别及附件用途
// 入参: ctx 取消上下文, file 文件说明, kind 媒体类别, format 文件格式, attachment 是否作为附件保存
// 返回: string 资源标识，外部资源不可用时为空, error 读取、注册或取消错误
func (p *pdfImporter) mediaResource(ctx context.Context, file pdfgo.FileSpecification, kind, format string, attachment bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key := pdfMediaFileKey{Stream: file.Embedded, Name: file.Name, System: file.FileSystem, Attachment: attachment, Kind: kind, Format: format}
	if file.Embedded == nil && file.Dictionary != nil {
		key.Specification = pdfDictPointer(file.Dictionary)
	}
	if resource, exists := p.mediaResources[key]; exists {
		return resource.ID, nil
	}
	data, available, err := p.mediaData(ctx, file)
	if err != nil {
		return "", err
	}
	var id string
	if available {
		if attachment {
			id, err = p.attachmentFile(file.Name, data)
		} else {
			id, err = p.editor.AddMedia(kind, format, data)
		}
		if err != nil {
			return "", err
		}
	}
	if p.mediaResources == nil {
		p.mediaResources = make(map[pdfMediaFileKey]pdfMediaResource)
	}
	p.recordUndoMediaResource(key)
	p.mediaResources[key] = pdfMediaResource{ID: id, Dictionary: file.Dictionary}
	return id, ctx.Err()
}

// soundResource 注册采样音频或调用方提供的外部音频，不自动访问文件
// 入参: ctx 取消上下文, sound 音频对象
// 返回: string 资源标识，不可用时为空, error 读取或封装错误
func (p *pdfImporter) soundResource(ctx context.Context, sound pdfgo.Sound) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var data []byte
	var err error
	format := "WAV"
	if sound.File != nil {
		var available bool
		data, available, err = p.mediaData(ctx, *sound.File)
		if err != nil || !available {
			return "", err
		}
		format = codecpdf.MediaFormat(*sound.File)
	} else {
		data, err = codecpdf.SoundWAV(ctx, sound)
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return p.editor.AddMedia("Audio", format, data)
}

// soundLinkAction 保留音频点击动作，混音、交互限制及音量损失按策略报告
// 入参: object 音频动作, strict 是否禁止播放参数损失
// 返回: *Action 音频动作, error 结构、参数或资源错误
func (p *pdfImporter) soundLinkAction(object pdfgo.Object, strict bool) (*Action, error) {
	source, err := p.reader.ReadSoundAction(p.ctx, object)
	if err != nil {
		return nil, err
	}
	if source.Volume < 0 {
		return nil, &pdfgo.UnsupportedError{Feature: "negative sound action volume conversion"}
	}
	if strict {
		return nil, &pdfgo.UnsupportedError{Feature: "sound action playback policy conversion"}
	}
	volume := int(math.Round(source.Volume * 100))
	if source.Mix {
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF sound action mixing policy not transferred to OFD"})
	} else {
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF sound action exclusive playback policy not transferred to OFD"})
	}
	if source.Synchronous {
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF sound action interaction restriction not transferred to OFD; action waiting retained"})
	}
	if float64(volume)/100 != source.Volume {
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF sound action volume rounded to OFD integer volume"})
	}
	id, err := p.soundResource(p.ctx, source.Sound)
	if err != nil || id == "" {
		return nil, err
	}
	return &Action{Event: "CLICK", Sound: &Sound{ResourceID: id, Volume: &volume, Repeat: source.Repeat, Synchronous: source.Synchronous}}, nil
}

// interactiveAnnotation 保留3D或富媒体的静态外观和原始资源，不执行脚本
// 入参: ctx 取消上下文, page PDF页面, annotation 交互注解, strict 严格检查开关
// 返回: error 外观、资源或不可等价转换错误
func (p *pdfImporter) interactiveAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, strict bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strict {
		return &pdfgo.UnsupportedError{Feature: "interactive " + string(annotation.Subtype) + " conversion"}
	}
	var actions []Action
	if annotation.Subtype == "3D" {
		return p.threeDAnnotation(ctx, page, annotation)
	} else {
		media, err := p.reader.ReadRichMedia(ctx, annotation)
		if err != nil {
			return p.interactiveAppearanceFallback(ctx, page, annotation, "metadata", err)
		}
		config := media.Configurations[media.ActiveConfiguration]
		var playing *pdfgo.FileSpecification
		if (config.Subtype == "Sound" || config.Subtype == "Video") && len(config.Instances) == 1 && config.Instances[0].Subtype == config.Subtype {
			condition, err := p.reader.Resolve(media.Activation["Condition"])
			if err != nil {
				return err
			}
			style, err := p.reader.Resolve(media.Presentation["Style"])
			if err != nil {
				return err
			}
			if (condition == nil || condition == pdfgo.Name("XA")) && (style == nil || style == pdfgo.Name("Embedded")) && media.Activation["Scripts"] == nil {
				file := config.Instances[0].Asset
				data, available, err := p.mediaData(ctx, file)
				if err != nil {
					return err
				}
				if available {
					kind := "Video"
					if config.Subtype == "Sound" {
						kind = "Audio"
					}
					id, err := p.editor.AddMedia(kind, codecpdf.MediaFormat(file), data)
					if err != nil {
						return err
					}
					if kind == "Audio" {
						actions = append(actions, Action{Event: "CLICK", Sound: &Sound{ResourceID: id}})
					} else {
						actions = append(actions, Action{Event: "CLICK", Movie: &Movie{ResourceID: id, Operator: "Play"}})
					}
				}
				playing = &file
			}
		}
		files := append([]pdfgo.MediaAsset(nil), media.Assets...)
		seen := make(map[*pdfgo.Stream]bool)
		external := make(map[string]bool)
		if playing != nil {
			if playing.Embedded != nil {
				seen[playing.Embedded] = true
			} else {
				external[string(playing.FileSystem)+"\x00"+playing.Name] = true
			}
		}
		for _, config := range media.Configurations {
			for _, instance := range config.Instances {
				files = append(files, pdfgo.MediaAsset{File: instance.Asset})
			}
		}
		for index, asset := range files {
			key := string(asset.File.FileSystem) + "\x00" + asset.File.Name
			if asset.File.Embedded != nil && seen[asset.File.Embedded] || asset.File.Embedded == nil && external[key] {
				continue
			}
			data, available, err := p.mediaData(ctx, asset.File)
			if err != nil {
				return err
			}
			if available {
				name := path.Base(strings.ReplaceAll(asset.File.Name, "\\", "/"))
				if name == "" || name == "." || name == "/" {
					name = fmt.Sprintf("Media_%d_%d", p.page+1, index+1)
				}
				_, err = p.editor.AddAttachment(name, data)
				if err != nil {
					return err
				}
			}
			if asset.File.Embedded != nil {
				seen[asset.File.Embedded] = true
			} else {
				external[key] = true
			}
		}
	}
	if err := p.appearanceAnnotation(ctx, page, annotation, actions...); err != nil {
		return err
	}
	p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF " + string(annotation.Subtype) + " appearance and available primary assets retained; advanced interaction not transferred to OFD"})
	return nil
}

// interactiveAppearanceFallback 保留交互注解的有效正常外观，取消时不继续转换
// 入参: ctx 取消上下文, page PDF页面, annotation 交互注解, kind 失败资源类型, cause 原始错误
// 返回: error 取消或外观转换错误
func (p *pdfImporter) interactiveAppearanceFallback(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, kind string, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	if err := p.appearanceAnnotation(ctx, page, annotation); err != nil {
		return err
	}
	p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: fmt.Sprintf("PDF %s %s unavailable; normal appearance retained: %v", annotation.Subtype, kind, cause)})
	return nil
}

// mediaData 读取媒体或附件，宽松模式缺少外部读取器时报告资源不可用
// 入参: ctx 取消上下文, file PDF文件说明
// 返回: []byte 原始文件, bool 是否可用, error 解码、外部读取或严格模式错误
func (p *pdfImporter) mediaData(ctx context.Context, file pdfgo.FileSpecification) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if file.Embedded == nil && p.resolveFile == nil && p.warning != nil {
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF external file unavailable: " + file.Name + "; appearance retained"})
		return nil, false, nil
	}
	data, err := p.reader.ReadFileData(ctx, file, p.resolveFile)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		if file.Embedded == nil && p.warning != nil && errors.Is(err, fs.ErrNotExist) {
			p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF external file unavailable: " + file.Name + "; appearance retained"})
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %w", errPDFMediaRead, err)
	}
	return data, true, nil
}

// movieResource 保存视频原始内容，按用途复用媒体或附件资源
// 入参: ctx 取消上下文, file 文件说明, attachment 是否作为附件保存
// 返回: string 媒体或附件标识，缺少外部资源时为空, error 读取、注册或取消错误
func (p *pdfImporter) movieResource(ctx context.Context, file pdfgo.FileSpecification, attachment bool) (string, error) {
	return p.mediaResource(ctx, file, "Video", codecpdf.MediaFormat(file), attachment)
}

// movieAnnotation 保留视频外观及可表示的播放动作，无法等价转换时按策略处理
// 入参: ctx 取消上下文, page PDF页面, annotation 视频注解, strict 是否禁止语义损失
// 返回: error 媒体、外观、播放参数或取消错误
func (p *pdfImporter) movieAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, strict bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	movie, err := p.reader.ReadMovie(annotation.Dictionary["Movie"])
	if err != nil && p.warning != nil && pdfAuxiliaryError(err) {
		value, resolveErr := p.reader.Resolve(annotation.Dictionary["Movie"])
		if resolveErr != nil {
			return resolveErr
		}
		if dict, ok := value.(pdfgo.Dictionary); ok && dict["Aspect"] != nil {
			corrected := maps.Clone(dict)
			delete(corrected, "Aspect")
			retry, readErr := p.reader.ReadMovie(corrected)
			if readErr == nil {
				if err := p.recoverPDFObject(ctx, "Annotation.Movie", annotation.Dictionary["Movie"], err); err != nil {
					return err
				}
				annotation.Dictionary = maps.Clone(annotation.Dictionary)
				annotation.Dictionary["Movie"] = corrected
				movie, err = retry, nil
			} else if !pdfAuxiliaryError(readErr) {
				return readErr
			}
		}
	}
	if err != nil {
		if err := p.recoverAnnotationAuxiliary(ctx, annotation, "Annotation.Movie", annotation.Dictionary["Movie"], err); err != nil {
			return err
		}
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	activation, err := p.reader.Resolve(annotation.Dictionary["A"])
	if err != nil {
		if err := p.recoverAnnotationAuxiliary(ctx, annotation, "Annotation.Movie.A", annotation.Dictionary["A"], err); err != nil {
			return err
		}
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	if activation == pdfgo.Boolean(false) {
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	if activation == pdfgo.Boolean(true) {
		activation = nil
	}
	parameters, err := p.reader.ReadMovieActivation(ctx, activation)
	if err != nil {
		if err := p.recoverAnnotationAuxiliary(ctx, annotation, "Annotation.Movie.A", annotation.Dictionary["A"], err); err != nil {
			return err
		}
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	if !pdfMoviePlaybackSupported(movie, parameters) {
		if err := p.moviePlaybackLoss(ctx, movie.File, strict); err != nil {
			return err
		}
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	if parameters.FloatingScale != nil {
		if err := p.movieActionLoss("movie playback window", strict, true); err != nil {
			return err
		}
	}
	id, err := p.movieResource(ctx, movie.File, false)
	if err != nil {
		return err
	}
	if id == "" {
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	id, err = p.mediaInstance(id, annotation, p.page)
	if err != nil {
		return err
	}
	return p.appearanceAnnotation(ctx, page, annotation, Action{Event: "CLICK", Movie: &Movie{ResourceID: id, Operator: "Play"}})
}

// movieLinkAction 转换当前页视频操作，不将指定播放区间或速度改为完整默认播放
// 入参: object PDF视频动作, source 触发注解, strict 是否禁止语义损失, currentPage 动作链当前页
// 返回: *Action OFD视频动作，不能安全转换时为空, error 参数、资源或严格模式错误
func (p *pdfImporter) movieLinkAction(object pdfgo.Object, source pdfgo.Annotation, strict bool, currentPage int) (*Action, error) {
	if currentPage < 0 || currentPage >= len(p.pageOrder) {
		if _, err := p.reader.ReadMovieAction(p.ctx, object); err != nil {
			return nil, err
		}
		return nil, p.movieActionLoss("movie target without a fixed current page", strict, false)
	}
	playback, err := p.reader.ReadMoviePlayback(p.ctx, p.pageOrder[currentPage], object)
	if err != nil {
		if !strict && errors.Is(err, pdfgo.ErrInvalidAction) {
			p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("invalid PDF movie action ignored: %v", err)})
			return nil, nil
		}
		return nil, err
	}
	if playback.Operation == "Play" {
		parameters := playback.Activation
		if !pdfMoviePlaybackSupported(playback.Movie, parameters) {
			return nil, p.moviePlaybackLoss(p.ctx, playback.Movie.File, strict)
		}
		if parameters.FloatingScale != nil {
			if err := p.movieActionLoss("movie playback window", strict, true); err != nil {
				return nil, err
			}
		}
	}
	id, err := p.movieResource(p.ctx, playback.Movie.File, false)
	if err != nil || id == "" {
		return nil, err
	}
	id, err = p.mediaInstance(id, playback.Annotation, currentPage)
	if err != nil {
		return nil, err
	}
	action := &Action{Event: "CLICK", Movie: &Movie{ResourceID: id, Operator: string(playback.Operation)}}
	if playback.Operation == "Play" && playback.Activation.FloatingScale == nil {
		if err := p.moviePlaybackBounds(action.Movie, source, playback.Annotation, currentPage, strict); err != nil {
			return nil, err
		}
	}
	return action, nil
}

// moviePlaybackBounds 保存同页嵌入视频的播放区域，不改变触发注解的点击区域
// 入参: movie OFD视频动作, source 触发注解, target 播放注解, currentPage 当前页, strict 是否禁止语义损失
// 返回: error 播放区域、标志或严格模式错误
func (p *pdfImporter) moviePlaybackBounds(movie *Movie, source, target pdfgo.Annotation, currentPage int, strict bool) error {
	if source.Subtype == "" || currentPage != p.page {
		return p.movieActionLoss("movie playback window", strict, true)
	}
	if source.Rect == target.Rect {
		return nil
	}
	flags, err := p.reader.ReadAnnotationFlags(target)
	if err != nil {
		return err
	}
	if flags&(8|16) != 0 {
		return p.movieActionLoss("movie playback window scaling", strict, true)
	}
	box := pdfBounds([]pdfgo.Point{
		p.matrix.Apply(pdfgo.Point{X: target.Rect.XMin, Y: target.Rect.YMin}),
		p.matrix.Apply(pdfgo.Point{X: target.Rect.XMax, Y: target.Rect.YMin}),
		p.matrix.Apply(pdfgo.Point{X: target.Rect.XMax, Y: target.Rect.YMax}),
		p.matrix.Apply(pdfgo.Point{X: target.Rect.XMin, Y: target.Rect.YMax}),
	})
	if box.W <= 0 || box.H <= 0 {
		return p.movieActionLoss("empty movie playback window", strict, true)
	}
	if p.movieBounds == nil {
		p.movieBounds = make(map[*Movie]Box)
	}
	p.movieBounds[movie] = box
	return nil
}

// annotationMovieBounds 校验同一动作链的播放区域，保持单一图元上的动作顺序
// 入参: actions 注解动作, source 触发区域, flags 触发注解标志
// 返回: Box 播放区域, error 无法等价转换的窗口要求
func (p *pdfImporter) annotationMovieBounds(actions []Action, source Box, flags int64) (Box, error) {
	playback, found := source, false
	for _, action := range actions {
		if action.Movie == nil || action.Movie.Operator != "" && action.Movie.Operator != "Play" {
			continue
		}
		box, ok := p.movieBounds[action.Movie]
		if !ok {
			box = source
		}
		if found && playback != box || box != source && flags&(8|16) != 0 {
			return source, p.movieActionLoss("multiple or fixed-scale movie playback windows", p.warning == nil, true)
		}
		playback, found = box, true
	}
	return playback, nil
}

// moviePlaybackLoss 保留不可等价转换的视频文件，不生成改变播放内容的动作
// 入参: ctx 取消上下文, file 视频文件说明, strict 是否禁止语义损失
// 返回: error 严格模式、资源读取或取消错误
func (p *pdfImporter) moviePlaybackLoss(ctx context.Context, file pdfgo.FileSpecification, strict bool) error {
	if strict {
		return &pdfgo.UnsupportedError{Feature: "movie playback parameters conversion"}
	}
	id, err := p.movieResource(ctx, file, true)
	if err != nil {
		return err
	}
	message := "PDF movie playback parameters not transferred to OFD; action omitted"
	if id != "" {
		message += "; original media retained as attachment"
	}
	p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: message})
	return nil
}

// movieActionLoss 按策略报告OFD无法表达的视频参数，不自行添加扩展属性
// 入参: feature 差异内容, strict 严格模式, retained 是否保留视频操作
// 返回: error 严格模式下的不可等价转换错误
func (p *pdfImporter) movieActionLoss(feature string, strict, retained bool) error {
	if strict {
		return &pdfgo.UnsupportedError{Feature: feature + " conversion"}
	}
	suffix := "; action omitted"
	if retained {
		suffix = "; video operation retained"
	}
	p.warning(pdfgo.Diagnostic{Message: "PDF " + feature + " not transferred to OFD" + suffix})
	return nil
}

// documentAttachments 导入文档名称树中的附件，与注解及动作引用共用附件资源
// 入参: ctx 取消上下文
// 返回: error 名称树、附件读取或写入错误
func (p *pdfImporter) documentAttachments(ctx context.Context) error {
	var original pdfgo.Object
	if p.warning != nil {
		names, err := p.pdfCatalogObject("Names")
		if err != nil {
			return err
		}
		value, err := p.reader.Resolve(names)
		if err != nil {
			return p.recoverPDFObject(ctx, "Names", names, err)
		}
		if dictionary, ok := value.(pdfgo.Dictionary); ok {
			original = dictionary["EmbeddedFiles"]
			if original != nil {
				if err := p.preservePDFObject(ctx, "EmbeddedFiles", original); err != nil {
					return err
				}
			}
		} else if value != nil {
			return p.recoverPDFObject(ctx, "Names", names, fmt.Errorf("invalid names dictionary"))
		}
	}
	err := p.reader.WalkEmbeddedFiles(ctx, func(_ string, file pdfgo.FileSpecification) error {
		if file.Embedded == nil {
			if p.warning == nil {
				return fmt.Errorf("PDF embedded file has no embedded data")
			}
			p.warning(pdfgo.Diagnostic{Message: "PDF embedded file without embedded data ignored"})
			return nil
		}
		data, err := p.reader.DecodeStreamContext(ctx, file.Embedded)
		if err != nil {
			if p.warning != nil && pdfAuxiliaryError(err) {
				p.warning(pdfgo.Diagnostic{Message: "PDF document attachment retained as metadata: " + err.Error()})
				return nil
			}
			return err
		}
		_, err = p.attachmentFile(file.Name, data)
		if err != nil && p.warning != nil && pdfAuxiliaryError(err) {
			p.warning(pdfgo.Diagnostic{Message: "PDF document attachment retained as metadata: " + err.Error()})
			return nil
		}
		return err
	})
	if err != nil {
		return p.recoverPDFObject(ctx, "EmbeddedFiles", original, err)
	}
	return ctx.Err()
}

// attachmentFile 按原名及数据复用附件，兼容末尾NUL，缺名使用固定名称
// 入参: name 附件显示名, data 原始文件数据
// 返回: string 附件标识, error 附件写入错误
func (p *pdfImporter) attachmentFile(name string, data []byte) (string, error) {
	if name == "" {
		name = "Attachment"
	}
	key := pdfAttachmentKey{name: name, digest: sha256.Sum256(data)}
	if id, ok := p.attachmentIDs[key]; ok {
		return id, nil
	}
	if p.warning != nil {
		name = strings.TrimRight(name, "\x00")
		if name == "" {
			name = "Attachment"
		}
	}
	id, err := p.editor.AddAttachment(name, data)
	if err != nil {
		return "", err
	}
	if p.attachmentIDs == nil {
		p.attachmentIDs = make(map[pdfAttachmentKey]string)
	}
	p.recordUndoAttachmentID(key)
	p.attachmentIDs[key] = id
	if name != key.name {
		p.warning(pdfgo.Diagnostic{Message: "PDF attachment name trailing NUL removed; file data retained"})
	}
	return id, nil
}

// screenAnnotation 转换屏幕注解的音视频呈现，不忽略必须遵守的播放器约束
// 入参: ctx 取消上下文, page PDF页面, annotation 屏幕注解, strict 严格检查开关
// 返回: error 动作、媒体或外观错误
func (p *pdfImporter) screenAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, strict bool) error {
	if annotation.Dictionary["A"] == nil {
		return p.appearanceAnnotation(ctx, page, annotation)
	}
	appearance := annotation
	appearance.Dictionary = maps.Clone(annotation.Dictionary)
	delete(appearance.Dictionary, "A")
	additional, err := p.reader.Resolve(annotation.Dictionary["AA"])
	if err != nil {
		if err := p.recoverPDFObject(ctx, "Annotation.AA", annotation.Dictionary["AA"], err); err != nil {
			return err
		}
		delete(appearance.Dictionary, "AA")
	}
	if dict, ok := additional.(pdfgo.Dictionary); ok {
		dict = maps.Clone(dict)
		delete(dict, "U")
		appearance.Dictionary["AA"] = dict
	}
	if appearance.Dictionary["AP"] == nil {
		appearance.Dictionary["AP"] = pdfgo.Dictionary{"N": &pdfgo.Stream{Dictionary: pdfgo.Dictionary{
			"Type": pdfgo.Name("XObject"), "Subtype": pdfgo.Name("Form"), "BBox": pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Integer(1), pdfgo.Integer(1)},
		}}}
	}
	flags, err := p.reader.ReadAnnotationFlags(annotation)
	if err != nil {
		if err := p.recoverPDFObject(ctx, "Annotation.F", annotation.Dictionary["F"], err); err != nil {
			return err
		}
		delete(appearance.Dictionary, "F")
		flags = 0
	}
	if flags&64 != 0 {
		return p.appearanceAnnotation(ctx, page, appearance)
	}
	var actions []Action
	currentPage := p.page
	if err := p.reader.WalkActions(ctx, annotation.Dictionary["A"], func(info pdfgo.ActionInfo) error {
		current := annotation
		current.Dictionary = pdfgo.Dictionary{"A": info.Dictionary}
		converted, err := p.linkActions(current, strict, &currentPage)
		actions = append(actions, converted...)
		return err
	}); err != nil {
		if err := p.recoverPDFObject(ctx, "Annotation.Screen.A", annotation.Dictionary["A"], err); err != nil {
			return err
		}
		actions = nil
	}
	return p.appearanceAnnotation(ctx, page, appearance, actions...)
}

// renditionLinkActions 按屏幕关联转换播放及控制，切换视频时先停止其他候选
// 入参: object PDF媒体动作, source 触发注解，零值表示非图元动作, strict 是否禁止语义损失, currentPage 动作链当前页
// 返回: []Action 有序OFD动作，无法转换时为空, error 参数、资源或严格模式错误
func (p *pdfImporter) renditionLinkActions(object pdfgo.Object, source pdfgo.Annotation, strict bool, currentPage int) ([]Action, error) {
	playback, err := p.reader.ReadRenditionPlayback(p.ctx, object)
	if err != nil {
		if !strict && errors.Is(err, pdfgo.ErrInvalidAction) {
			p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("invalid PDF rendition action ignored: %v", err)})
			return nil, nil
		}
		return nil, err
	}
	if playback.Operation == nil || *playback.Operation < 0 || *playback.Operation >= 4 {
		return nil, p.renditionActionLoss("conditional rendition playback or script", strict)
	}
	if _, ok := p.pages[playback.Page]; !ok {
		return nil, p.renditionActionLoss("screen page is outside the document", strict)
	}
	if *playback.Operation != 0 {
		return p.renditionControls(playback.Annotation.Reference, *playback.Operation, "", strict)
	}
	selected, err := playback.Rendition.Select(p.ctx, func(candidate *pdfgo.Rendition) (bool, error) {
		_, _, viable, err := p.nativeRendition(candidate)
		return viable, err
	})
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, p.renditionActionLoss("no equivalent media rendition", strict)
	}
	converted, kind, _, err := p.nativeRendition(selected)
	if err != nil {
		return nil, err
	}
	if kind == "Video" {
		parameters, _, err := codecpdf.RenditionParameters(p.reader, selected.Screen, map[pdfgo.Name]func(pdfgo.Object) bool{
			"W": func(value pdfgo.Object) bool { return value == pdfgo.Integer(0) || value == pdfgo.Integer(3) },
		})
		if err != nil {
			return nil, err
		}
		window := pdfgo.Integer(3)
		if value, ok := parameters["W"].(pdfgo.Integer); ok {
			window = value
		}
		matches := window == 0 && source.Subtype == ""
		if window == 3 && source.Subtype != "" {
			index := p.pageIndexes[playback.Page]
			matches = currentPage == index && p.page == index
			if matches {
				if err := p.moviePlaybackBounds(converted.Movie, source, playback.Annotation, currentPage, strict); err != nil {
					return nil, err
				}
			}
		}
		if !matches {
			if err := p.renditionActionLoss("media playback window differs in OFD", strict); err != nil {
				return nil, err
			}
		}
	}
	id, err := p.renditionResource(selected, kind, playback)
	if err != nil || id == "" {
		return nil, err
	}
	controls, err := p.renditionControls(playback.Annotation.Reference, 1, id, strict)
	if err != nil || controls == nil {
		return nil, err
	}
	if kind == "Audio" {
		converted.Sound.ResourceID = id
	} else {
		converted.Movie.ResourceID = id
	}
	if len(selected.Play) != 0 || len(selected.Screen) != 0 || len(selected.Clip.BestEffort) != 0 {
		p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF media rendition converted; best-effort presentation preferences may differ in OFD"})
	}
	return append(controls, converted), nil
}

// renditionResource 注册所选媒体，按屏幕区分播放实例并共用原始文件
// 入参: selected 已选择的原生呈现, kind 媒体类型, playback 播放目标
// 返回: string 资源标识，不可用时为空, error 文件或资源错误
func (p *pdfImporter) renditionResource(selected *pdfgo.Rendition, kind string, playback pdfgo.RenditionPlayback) (string, error) {
	format := codecpdf.MediaFormat(*selected.Clip.File)
	if format == "" {
		mediaType, _, _ := mime.ParseMediaType(selected.Clip.ContentType)
		format = strings.TrimPrefix(strings.SplitN(mediaType, "/", 2)[1], "x-")
	}
	id, err := p.mediaResource(p.ctx, *selected.Clip.File, kind, format, false)
	if err != nil || id == "" {
		return "", err
	}
	return p.mediaInstance(id, playback.Annotation, p.pageIndexes[playback.Page])
}

// renditionActionLoss 按导入策略报告媒体控制或呈现差异，不执行脚本
// 入参: reason 无法等价转换的原因, strict 是否禁止语义损失
// 返回: error 严格模式错误
func (p *pdfImporter) renditionActionLoss(reason string, strict bool) error {
	if strict {
		return &pdfgo.UnsupportedError{Feature: reason}
	}
	p.warning(pdfgo.Diagnostic{Message: "PDF rendition action: " + reason})
	return nil
}

// nativeRendition 检查可等价转换的媒体分支，视频不接受无法表达的音量及循环
// 入参: rendition 媒体呈现或选择器
// 返回: Action 播放动作, string 媒体类别, bool 是否可用, error 参数错误
func (p *pdfImporter) nativeRendition(rendition *pdfgo.Rendition) (Action, string, bool, error) {
	result := Action{Event: "CLICK"}
	viable, err := codecpdf.RenditionCriteria(p.reader, rendition)
	if err != nil || !viable {
		return result, "", false, err
	}
	if rendition.Subtype == "SR" {
		return result, "", true, nil
	}
	clip := rendition.Clip
	if clip == nil || clip.Subtype != "MCD" || clip.File == nil || len(clip.MustHonor) != 0 || len(clip.Players) != 0 {
		return result, "", false, nil
	}
	if clip.File.Embedded == nil && p.resolveFile == nil {
		return result, "", false, nil
	}
	for key, object := range clip.Permissions {
		value, err := p.reader.Resolve(object)
		if err != nil {
			return result, "", false, err
		}
		if key == "Type" && value == pdfgo.Name("MediaPermissions") {
			continue
		}
		if key != "TF" {
			return result, "", false, nil
		}
		if _, ok := value.(pdfgo.String); !ok {
			return result, "", false, fmt.Errorf("invalid media temporary-file permission")
		}
	}
	mediaType, _, err := mime.ParseMediaType(clip.ContentType)
	if err != nil || !strings.HasPrefix(mediaType, "audio/") && !strings.HasPrefix(mediaType, "video/") {
		return result, "", false, nil
	}
	audio := strings.HasPrefix(mediaType, "audio/")
	play, viable, err := codecpdf.RenditionParameters(p.reader, rendition.Play, map[pdfgo.Name]func(pdfgo.Object) bool{
		"V": func(value pdfgo.Object) bool {
			number, ok := value.(pdfgo.Integer)
			return ok && number >= 0 && number <= 100 && (audio || number == 100)
		},
		"RC": func(value pdfgo.Object) bool {
			return value == pdfgo.Integer(1) || value == pdfgo.Real(1) || audio && (value == pdfgo.Integer(0) || value == pdfgo.Real(0))
		},
		"A": func(value pdfgo.Object) bool { return value == pdfgo.Boolean(true) },
		"F": func(value pdfgo.Object) bool { return value == pdfgo.Integer(0) || value == pdfgo.Integer(5) },
	})
	if err != nil || !viable {
		return result, "", false, err
	}
	screen, viable, err := codecpdf.RenditionParameters(p.reader, rendition.Screen, map[pdfgo.Name]func(pdfgo.Object) bool{
		"W": func(value pdfgo.Object) bool { return !audio && value == pdfgo.Integer(0) || value == pdfgo.Integer(3) },
	})
	if err != nil || !viable {
		return result, "", false, err
	}
	if screen["W"] == pdfgo.Integer(0) {
		valid, err := codecpdf.RenditionFloatingWindow(p.reader, rendition.Screen)
		if err != nil || !valid {
			return result, "", false, err
		}
	}
	volume := 100
	if value := play["V"]; value != nil {
		volume = int(value.(pdfgo.Integer))
	}
	repeat := false
	if value := play["RC"]; value != nil && value != pdfgo.Integer(1) && value != pdfgo.Real(1) {
		repeat = true
	}
	if audio {
		result.Sound = &Sound{Volume: &volume, Repeat: repeat}
		return result, "Audio", true, nil
	}
	result.Movie = &Movie{Operator: "Play"}
	return result, "Video", true, nil
}

// renditionControls 生成屏幕关联的控制序列，切换时不停止即将重新播放的资源
// 入参: screen 屏幕引用, operation 停止、暂停或恢复操作, playing 即将播放的资源，控制动作为空, strict 是否禁止语义损失
// 返回: []Action 控制序列，nil表示无法转换, error 资源或严格模式错误
func (p *pdfImporter) renditionControls(screen pdfgo.Reference, operation int64, playing string, strict bool) ([]Action, error) {
	if p.renditions == nil {
		p.renditions = &pdfRenditionImport{actions: make(map[pdfgo.Reference][]pdfgo.Dictionary), media: make(map[pdfgo.Reference][]pdfRenditionResource)}
		p.renditions.err = p.collectRenditions()
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if p.renditions.err != nil {
		return nil, p.renditionActionLoss("screen associations cannot be determined: "+p.renditions.err.Error(), strict)
	}
	resources, err := p.renditionResources(screen, strict)
	if err != nil {
		return nil, err
	}
	for _, resource := range resources {
		if resource.Kind != "Video" && (playing == "" || len(resources) > 1) {
			return nil, p.renditionActionLoss("audio rendition control cannot be represented by OFD Sound", strict)
		}
	}
	operator := map[int64]string{1: "Stop", 2: "Pause", 3: "Resume"}[operation]
	actions := make([]Action, 0, len(resources))
	for _, resource := range resources {
		if resource.ID != playing {
			actions = append(actions, Action{Event: "CLICK", Movie: &Movie{ResourceID: resource.ID, Operator: operator}})
		}
	}
	return actions, nil
}

// renditionResources 解析一个屏幕的可用媒体，文件数据仅在该屏幕参与转换时读取
// 入参: screen 屏幕引用, strict 是否禁止忽略无效动作
// 返回: []pdfRenditionResource 候选媒体, error 解析、资源或取消错误
func (p *pdfImporter) renditionResources(screen pdfgo.Reference, strict bool) ([]pdfRenditionResource, error) {
	if resources, exists := p.renditions.media[screen]; exists {
		return resources, nil
	}
	resources := make([]pdfRenditionResource, 0)
	seen := make(map[string]bool)
	for _, object := range p.renditions.actions[screen] {
		playback, err := p.reader.ReadRenditionPlayback(p.ctx, object)
		if err != nil {
			if !strict && errors.Is(err, pdfgo.ErrInvalidAction) {
				continue
			}
			return nil, err
		}
		if _, exists := p.pages[playback.Page]; !exists {
			continue
		}
		selected, err := playback.Rendition.Select(p.ctx, func(candidate *pdfgo.Rendition) (bool, error) {
			_, _, viable, err := p.nativeRendition(candidate)
			return viable, err
		})
		if err != nil {
			return nil, err
		}
		if selected == nil {
			continue
		}
		_, kind, _, err := p.nativeRendition(selected)
		if err != nil {
			return nil, err
		}
		id, err := p.renditionResource(selected, kind, playback)
		if err != nil {
			return nil, err
		}
		if id != "" && !seen[id] {
			seen[id] = true
			resources = append(resources, pdfRenditionResource{ID: id, Kind: kind})
		}
	}
	p.recordUndoRenditionMedia(screen)
	p.renditions.media[screen] = resources
	return resources, p.ctx.Err()
}

// collectRenditions 索引可转换事件中的媒体关联，不解码媒体或执行脚本
// 返回: error 动作结构、引用或取消错误
func (p *pdfImporter) collectRenditions() error {
	seen := make(map[pdfRenditionAssignment]bool)
	ignore := func(err error) error {
		if err == nil {
			return nil
		}
		if ctxErr := p.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if p.warning != nil && pdfAuxiliaryError(err) {
			return nil
		}
		return err
	}
	collect := func(object pdfgo.Object) error {
		err := p.reader.WalkActions(p.ctx, object, func(info pdfgo.ActionInfo) error {
			if info.Type != "Rendition" {
				return nil
			}
			value, err := p.reader.Resolve(info.Dictionary["OP"])
			if err != nil {
				return err
			}
			if value != pdfgo.Integer(0) && value != pdfgo.Integer(4) {
				return nil
			}
			screen, ok := info.Dictionary["AN"].(pdfgo.Reference)
			if !ok {
				return nil
			}
			value, err = p.reader.Resolve(info.Dictionary["R"])
			if err != nil {
				return err
			}
			r, ok := value.(pdfgo.Dictionary)
			if !ok || r == nil {
				return nil
			}
			key := pdfRenditionAssignment{Screen: screen, Rendition: pdfDictPointer(r)}
			if !seen[key] {
				seen[key] = true
				p.renditions.actions[screen] = append(p.renditions.actions[screen], info.Dictionary)
			}
			return nil
		})
		return ignore(err)
	}
	opened, err := p.reader.ReadOpenAction(p.ctx)
	if err != nil && !errors.Is(err, pdfgo.ErrInvalidDestination) {
		if err := ignore(err); err != nil {
			return err
		}
		opened = pdfgo.OpenAction{}
	}
	if entry := opened.Entry(); entry != nil {
		if err := collect(entry); err != nil {
			return err
		}
	}
	if err := p.reader.WalkOutlines(p.ctx, func(_ int, item pdfgo.OutlineItem) error {
		return collect(item.Action)
	}); err != nil {
		if err := ignore(err); err != nil {
			return err
		}
	}
	for _, page := range p.pageOrder {
		triggers, err := p.reader.ReadPageTriggers(p.ctx, page)
		if err != nil {
			if err := ignore(err); err != nil {
				return err
			}
			triggers = nil
		}
		for _, trigger := range triggers {
			if trigger.Event == "O" {
				if err := collect(trigger.Entry()); err != nil {
					return err
				}
			}
		}
		annotations, err := page.AnnotationsContext(p.ctx)
		if err != nil {
			if err := ignore(err); err != nil {
				return err
			}
			continue
		}
		for _, annotation := range annotations {
			flags, err := p.reader.ReadAnnotationFlags(annotation)
			if err != nil {
				if err := ignore(err); err != nil {
					return err
				}
				continue
			}
			if flags&64 == 0 && (annotation.Subtype == "Screen" || annotation.Subtype == "Link") {
				if err := collect(annotation.Dictionary["A"]); err != nil {
					return err
				}
			}
			triggers, err := p.reader.ReadAnnotationTriggers(p.ctx, annotation)
			if err != nil {
				if err := ignore(err); err != nil {
					return err
				}
				continue
			}
			for _, trigger := range triggers {
				if trigger.Event == "PO" || trigger.Event == "U" && flags&64 == 0 && annotation.Subtype != "Widget" {
					if err := collect(trigger.Entry()); err != nil {
						return err
					}
				}
			}
		}
	}
	return p.ctx.Err()
}

// has 检查指定模型键是否已存在解码缓存条目
// 入参: key 三维模型标识键
// 返回: bool 是否已缓存
func (c *pdfSharedThreeDCache) has(key pdfThreeDKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case <-entry.done:
		return entry.err == nil && entry.model != nil
	default:
		return false
	}
}

// load 并发去重解码并缓存只读U3D模型，失败或panic时不占位且不传染取消给其他协程
// 入参: ctx 取消Context, key 模型键, decode 实际解码函数
// 返回: *basethreed.U3DModel 只读模型, error 解码或取消错误
func (c *pdfSharedThreeDCache) load(ctx context.Context, key pdfThreeDKey, decode func() (*basethreed.U3DModel, error)) (*basethreed.U3DModel, error) {
	if c == nil || (key.ref == (pdfgo.Reference{}) && key.stream == nil) {
		return decode()
	}
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		c.mu.Lock()
		if entry, ok := c.entries[key]; ok {
			c.mu.Unlock()
			if ctx != nil {
				select {
				case <-entry.done:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				<-entry.done
			}
			if entry.err != nil && (errors.Is(entry.err, context.Canceled) || errors.Is(entry.err, context.DeadlineExceeded)) && (ctx == nil || ctx.Err() == nil) {
				continue
			}
			return entry.model, entry.err
		}
		if len(c.entries) >= pdfModelAttachmentLimit {
			c.mu.Unlock()
			return decode()
		}
		entry := &pdfSharedThreeDEntry{done: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()
		completed := false
		defer func() {
			if !completed {
				entry.err = fmt.Errorf("PDF 3D model decode aborted")
				c.mu.Lock()
				if c.entries[key] == entry {
					delete(c.entries, key)
				}
				c.mu.Unlock()
			}
			close(entry.done)
		}()
		model, err := decode()
		entry.model, entry.err = model, err
		if err != nil || model == nil {
			c.mu.Lock()
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			c.mu.Unlock()
		}
		completed = true
		return model, err
	}
}

// threeDModelKey 为PDF三维模型流构造稳定去重键
// 入参: stream 模型流指针
// 返回: pdfThreeDKey 去重键
func (p *pdfImporter) threeDModelKey(stream *pdfgo.Stream) pdfThreeDKey {
	if stream == nil {
		return pdfThreeDKey{}
	}
	if !p.hasReferenceDocuments() && stream.Reference != (pdfgo.Reference{}) {
		return pdfThreeDKey{ref: stream.Reference}
	}
	return pdfThreeDKey{ref: stream.Reference, stream: stream}
}

// decodeU3DModel 获取并缓存只读U3D模型，避免同文档多视图或多页重复全量解码
// 入参: ctx 取消Context, stream 模型流, data 原始模型字节，可为空时从流读取
// 返回: *basethreed.U3DModel 只读模型, error 解码或取消错误
func (p *pdfImporter) decodeU3DModel(ctx context.Context, stream *pdfgo.Stream, data []byte) (*basethreed.U3DModel, error) {
	if p.sharedThreeD == nil {
		p.sharedThreeD = newPDFSharedThreeDCache()
	}
	key := p.threeDModelKey(stream)
	return p.sharedThreeD.load(ctx, key, func() (*basethreed.U3DModel, error) {
		raw := data
		if len(raw) == 0 && stream != nil && p.reader != nil {
			var err error
			raw, err = p.reader.DecodeStreamContext(ctx, stream)
			if err != nil {
				return nil, err
			}
		}
		return basethreed.DecodeU3D(ctx, raw, basethreed.U3DOptions{})
	})
}

// threeDAnnotation 按非交互呈现规则处理激活状态，保留原始模型与附件动作
// 入参: ctx 取消上下文, page PDF页面, annotation 三维注解
// 返回: error 外观、资源或取消错误
func (p *pdfImporter) threeDAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation) error {
	source, err := p.reader.ReadThreeDContext(ctx, annotation)
	if err != nil {
		return p.interactiveAppearanceFallback(ctx, page, annotation, "metadata", err)
	}
	var data []byte
	id := p.modelAttachments[source.Stream]
	if id == "" {
		data, err = p.reader.DecodeStreamContext(ctx, source.Stream)
		if err != nil {
			return p.interactiveAppearanceFallback(ctx, page, annotation, "model", err)
		}
		id, err = p.editor.AddAttachment(fmt.Sprintf("Model_%d.%s", p.page+1, strings.ToLower(string(source.Format))), data)
		if err != nil {
			return err
		}
		if p.modelAttachments == nil {
			p.modelAttachments = make(map[*pdfgo.Stream]string)
		}
		if len(p.modelAttachments) < pdfModelAttachmentLimit {
			p.recordUndoModelAttachment(source.Stream)
			p.modelAttachments[source.Stream] = id
		}
	}
	action := Action{Event: "CLICK", GotoA: &GotoA{AttachID: id}}
	appearance, err := p.reader.ReadAnnotationAppearance(annotation)
	if err != nil {
		return p.interactiveAppearanceFallback(ctx, page, annotation, "appearance", err)
	}
	hasAppearance := appearance != nil
	var paint func(*pdfImporter) error
	hasStaticView := false
	if source.ActivationPolicy.Activation != "XA" {
		if data == nil && (source.Format != "U3D" || p.sharedThreeD == nil || !p.sharedThreeD.has(p.threeDModelKey(source.Stream))) {
			if p.editor.source != nil && p.editor.source.reader != nil {
				data, err = p.editor.source.reader.AttachmentData(id)
				if err != nil {
					return err
				}
			}
		}
		paint, err = p.threeDPainter(ctx, page, source, annotation, data)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if hasAppearance {
				p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF 3D rendering unavailable; normal appearance retained: " + err.Error()})
			} else {
				p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF 3D rendering unavailable; normal appearance missing: " + err.Error()})
			}
		} else {
			hasStaticView = paint != nil
		}
	}
	if !hasStaticView && !hasAppearance {
		if err := p.recoverPDFObject(ctx, "Annotation.Appearance", annotation.Dictionary, fmt.Errorf("missing PDF 3D normal appearance")); err != nil {
			return err
		}
		paint = func(*pdfImporter) error { return nil }
	}
	if err := p.paintedAnnotation(ctx, page, annotation, paint, action); err != nil {
		return err
	}
	message := "PDF 3D original model retained; normal appearance missing and interactive rendering not transferred to OFD"
	if hasStaticView {
		message = "PDF 3D static view and original model retained; interactive rendering not transferred to OFD"
	} else if hasAppearance {
		message = "PDF 3D appearance and original model retained; advanced interaction not transferred to OFD"
	}
	p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: message})
	return nil
}

// threeDPainter 准备三维静态图像，复用库层压缩，失败时不提交注解对象
// 入参: ctx 取消上下文, page PDF页面, source 三维参数, annotation 注解, data 原始模型
// 返回: func(*pdfImporter) error 绘制回调, error 模型、绘制或资源错误
func (p *pdfImporter) threeDPainter(ctx context.Context, page *pdfgo.Page, source pdfgo.ThreeD, annotation pdfgo.Annotation, data []byte) (func(*pdfImporter) error, error) {
	box := source.ViewBox
	width, height := box.XMax-box.XMin, box.YMax-box.YMin
	x, y := annotation.Rect.XMin/2+annotation.Rect.XMax/2, annotation.Rect.YMin/2+annotation.Rect.YMax/2
	var nodes []pdfCompositeNode
	if source.Background.RGB == nil {
		return nil, &pdfgo.UnsupportedError{Feature: "3D background color space"}
	}
	if source.Background.EntireAnnotation {
		r := annotation.Rect
		path := pdfPatternRectanglePath(r)
		nodes = append(nodes, pdfCompositeNode{path: &pdfgo.PathMark{Path: path, Fill: true, Style: pdfgo.Style{Fill: pdfgo.Paint{RGB: *source.Background.RGB, Alpha: 1}}}})
	}
	if width > 0 && height > 0 {
		var overlay []pdfCompositeNode
		if source.Presentation.Overlay != nil {
			var err error
			overlay, err = p.collectCompositeNodes(func(visitor pdfgo.Visitor) error {
				return p.reader.WalkThreeDOverlay(ctx, page, source, visitor)
			}, false)
			if err != nil {
				return nil, err
			}
			source.Presentation.Overlay = nil
		}
		if source.Format != "U3D" {
			return nil, &pdfgo.UnsupportedError{Feature: "3D model format " + string(source.Format)}
		}
		model, err := p.decodeU3DModel(ctx, source.Stream, data)
		if err != nil {
			return nil, err
		}
		widthMM := width * math.Hypot(p.matrix[0], p.matrix[1])
		heightMM := height * math.Hypot(p.matrix[2], p.matrix[3])
		w, h := math.Ceil(widthMM*p.rasterDPI/25.4), math.Ceil(heightMM*p.rasterDPI/25.4)
		if !finite(w) || !finite(h) || w <= 0 || h <= 0 || w > 1<<30 || h > 1<<30 {
			return nil, fmt.Errorf("invalid PDF 3D raster dimensions")
		}
		limits := baseimage.DecodeLimitsFromContext(ctx)
		maxPixels := uint64(math.MaxInt) / 8
		if limits.MaxPixels > 0 && limits.MaxPixels < maxPixels {
			maxPixels = limits.MaxPixels
		}
		var maxMemBytes int64
		if limits.MaxMemoryBytes > 0 {
			memPixels := max(uint64(1), limits.MaxMemoryBytes/4)
			if memPixels < maxPixels {
				maxPixels = memPixels
			}
			if limits.MaxMemoryBytes <= math.MaxInt64 {
				maxMemBytes = int64(limits.MaxMemoryBytes)
			}
		}
		if p.runtime != nil && p.runtime.options.MemoryLimit > 0 {
			memPixels := max(uint64(1), uint64(p.runtime.options.MemoryLimit)/4)
			if memPixels < maxPixels {
				maxPixels = memPixels
			}
			if maxMemBytes == 0 || p.runtime.options.MemoryLimit < maxMemBytes {
				maxMemBytes = p.runtime.options.MemoryLimit
			}
		}
		wU, hU := uint64(w), uint64(h)
		if wU > maxPixels || hU > maxPixels/wU {
			if p.warning == nil {
				return nil, fmt.Errorf("PDF 3D raster pixels exceed limit")
			}
			scale := math.Sqrt(float64(maxPixels) / (w * h))
			w, h = math.Max(1, math.Floor(w*scale)), math.Max(1, math.Floor(h*scale))
			for uint64(w) > maxPixels || uint64(h) > maxPixels/uint64(w) {
				if w >= h && w > 1 {
					w--
				} else if h > 1 {
					h--
				} else {
					break
				}
			}
			p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: fmt.Sprintf("oversized PDF 3D raster scaled to %dx%d", int(w), int(h))})
		}
		options := codecpdf.ThreeDRenderOptions{Width: int(w), Height: int(h), MaxMemoryBytes: maxMemBytes}
		if p.resolveFile != nil {
			options.ResolveTexture = func(ctx context.Context, address string) ([]byte, error) {
				return p.resolveFile(ctx, pdfgo.FileSpecification{Name: address, FileSystem: "URL"})
			}
		}
		img, err := codecpdf.RenderThreeD(ctx, model, source, options)
		if err != nil {
			return nil, err
		}
		resource, err := p.reader.CreateImage(ctx, img, pdfgo.ImageWriteOptions{})
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, pdfCompositeNode{image: &pdfgo.ImageMark{Image: resource, Matrix: pdfgo.Matrix{width, 0, 0, height, x + box.XMin, y + box.YMin}, Style: pdfgo.Style{Fill: pdfgo.Paint{Alpha: 1}}}})
		nodes = append(nodes, overlay...)
	}
	return func(stamp *pdfImporter) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return stamp.compositeObjects(nodes)
	}, nil
}

// threeDMarkupAnnotation 应用默认三维视图的批注可见性，其他视图批注保留为隐藏注解
// 入参: ctx 取消上下文, annotation 批注, markup 关联, state 同页缓存, strict 严格检查开关
// 返回: pdfgo.Annotation 静态批注, error 关联、校验或取消错误
func (p *pdfImporter) threeDMarkupAnnotation(ctx context.Context, annotation pdfgo.Annotation, markup *pdfgo.ThreeDMarkup, state *pdfThreeDMarkupState, strict bool) (pdfgo.Annotation, error) {
	if markup == nil {
		return annotation, nil
	}
	if strict {
		return annotation, &pdfgo.UnsupportedError{Feature: "3D markup view switching conversion"}
	}
	source, ok := state.sources[markup.Annotation.Reference]
	if !ok || markup.Annotation.Reference == (pdfgo.Reference{}) {
		var err error
		source, err = p.reader.ReadThreeDContext(ctx, markup.Annotation)
		if err != nil {
			return annotation, p.recoverPDFObject(ctx, "Annotation.ExData", annotation.Dictionary["ExData"], err)
		}
		if markup.Annotation.Reference != (pdfgo.Reference{}) {
			if state.sources == nil {
				state.sources = make(map[pdfgo.Reference]pdfgo.ThreeD)
			}
			state.sources[markup.Annotation.Reference] = source
		}
	}
	if markup.Checksum != nil {
		sum, ok := state.sums[source.Stream]
		if !ok {
			var err error
			sum, err = p.reader.ThreeDArtworkChecksum(ctx, source.Stream)
			if err != nil {
				return annotation, p.recoverPDFObject(ctx, "Annotation.ExData", annotation.Dictionary["ExData"], err)
			}
			if state.sums == nil {
				state.sums = make(map[*pdfgo.Stream][16]byte)
			}
			state.sums[source.Stream] = sum
		}
		if sum != *markup.Checksum {
			p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF 3D markup artwork checksum differs; view association may be stale"})
		}
	}
	visible := source.ActivationPolicy.Activation != "XA" && markup.MatchesView(source.SelectedView)
	if !visible {
		flags, err := p.reader.ReadAnnotationFlags(annotation)
		if err != nil {
			return annotation, p.recoverPDFObject(ctx, "Annotation.F", annotation.Dictionary["F"], err)
		}
		annotation.Dictionary = maps.Clone(annotation.Dictionary)
		annotation.Dictionary["F"] = pdfgo.Integer(flags | 2)
	}
	p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF 3D markup default view visibility applied; view switching not transferred"})
	return annotation, ctx.Err()
}
