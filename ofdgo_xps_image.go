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
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// onImage 将XPS ImageBrush驱动的图像绘制事件转换为OFD ImageObject或平铺图案路径
// 入参: ctx 取消Context, ev 图像绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onImage(ctx context.Context, ev xpsgo.WalkImageEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	c.clearPendingImageLink()
	forceFallback := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
	if !forceFallback && ev.TileMode != xpsgo.TileNone {
		if ev.ClipPath != nil && ev.Brush != nil {
			toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
			pageMatrix := codecxps.Multiply(toMM, ev.State.Matrix)
			beforeObjs := len(c.objects)
			beforeDeferred := len(c.importer.deferredLinks)
			brushCopy := *ev.Brush
			brushCopy.Opacity = 1
			_, err := c.emitFilledGeometry(ctx, ev.ClipPath, pageMatrix, &brushCopy, ev.State, ev.State.Opacity, c.resolveActions(ctx, ev.State), ev.Element())
			if err == nil && ev.State.NavigateURI != "" && (len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred) {
				c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
			}
			return err
		}
	}
	if !forceFallback && ev.NeedsRasterFallback {
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackImageViewbox | xpsgo.FallbackImageTile | xpsgo.FallbackMissingWatermarkFont)
		if otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone || ev.ImageExtent.X <= 0 || ev.ImageExtent.Y <= 0 {
			forceFallback = true
		} else if ev.FallbackReasons&xpsgo.FallbackImageViewbox != 0 {
			if ev.Brush == nil || !finite(ev.Brush.Viewbox.X) || !finite(ev.Brush.Viewbox.Y) || !finite(ev.Brush.Viewbox.Width) || !finite(ev.Brush.Viewbox.Height) || ev.Brush.Viewbox.Width <= 0 || ev.Brush.Viewbox.Height <= 0 || !finite(ev.Brush.Viewport.X) || !finite(ev.Brush.Viewport.Y) || !finite(ev.Brush.Viewport.Width) || !finite(ev.Brush.Viewport.Height) || ev.Brush.Viewport.Width <= 0 || ev.Brush.Viewport.Height <= 0 {
				forceFallback = true
			} else if _, invOK := codecxps.Invert(ev.ImageTransform); !invOK {
				forceFallback = true
			}
		}
	}
	if forceFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS image requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			beforeObjs := len(c.objects)
			beforeDeferred := len(c.importer.deferredLinks)
			if err := c.rasterizeElement(ctx, elem, ev.State); err != nil {
				return err
			}
			if ev.ClipPath != nil && ev.State.NavigateURI != "" && (len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred) {
				c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
			}
		}
		return nil
	}
	resID, err := c.importer.loadImage(ctx, ev.ImagePart, ev.ImageProfilePart)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.importer.strict {
			return err
		}
		c.importer.addWarning(Diagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.ImagePart, Element: "ImageBrush", Message: err.Error()})
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	unitToExtent := codecxps.Scale(ev.ImageExtent.X, ev.ImageExtent.Y)
	imgToPageMM := codecxps.Multiply(toMM, codecxps.Multiply(ev.ImageTransform, unitToExtent))
	imgRect := codecxps.TransformRect(imgToPageMM, xpsgo.Rect{Width: 1, Height: 1})
	box := xpsRectToBox(imgRect)
	if ev.ClipPath != nil {
		pageMat := codecxps.Multiply(toMM, ev.State.Matrix)
		if clipBounds, ok := codecxps.GeometryBounds(ev.ClipPath, pageMat); ok {
			box = xpsRectToBox(clipBounds)
		}
	}
	ctm := xpsgo.Matrix{
		A: imgToPageMM.A,
		B: imgToPageMM.B,
		C: imgToPageMM.C,
		D: imgToPageMM.D,
		E: imgToPageMM.E - box.X,
		F: imgToPageMM.F - box.Y,
	}
	clipStack := ev.State.Clip
	if ev.ClipPath != nil {
		extra := make([]xpsgo.WalkClip, len(clipStack)+1)
		copy(extra, clipStack)
		extra[len(clipStack)] = xpsgo.WalkClip{Geometry: ev.ClipPath, Matrix: ev.State.Matrix}
		clipStack = extra
	}
	clips, emptyClip := c.buildClips(clipStack, box)
	if emptyClip {
		return nil
	}
	actions := c.resolveActions(ctx, ev.State)
	imgObj := c.arena.allocImage()
	imgObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	imgObj.CTM = codecxps.FormatMatrix(ctm)
	imgObj.ResourceID = resID
	imgObj.Actions = actions
	alphaByte := xpsClampByte(ev.State.Opacity)
	if alphaByte < 255 {
		imgObj.Alpha = c.arena.allocInt(alphaByte)
	}
	if clips != nil {
		imgObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	if ev.ClipPath != nil && ev.State.NavigateURI != "" {
		c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
	}
	c.objects = append(c.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	c.importer.report.ImageObjects++
	return nil
}

// pngHasCICP 检查PNG数据块头是否包含cICP色彩空间描述块
// 入参: data 原始PNG字节
// 返回: bool 是否含cICP块
func pngHasCICP(data []byte) bool {
	if len(data) < 20 {
		return false
	}
	pos := 8
	for pos+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		if chunkType == "cICP" {
			return true
		}
		if chunkType == "IDAT" || chunkType == "IEND" {
			return false
		}
		next := pos + 12 + chunkLen
		if chunkLen < 0 || next <= pos || next > len(data) {
			return false
		}
		pos = next
	}
	return false
}

// decodeXPSImage 读取并按压缩与色彩策略直通或解码编码XPS图像部件
// 入参: ctx 取消Context, imagePart 图像部件URI, profilePart 可选外部ICC部件URI
// 返回: *xpsCachedImage 缓存图像结果, error 读取、解码或编码错误
func (p *xpsImporter) decodeXPSImage(ctx context.Context, imagePart, profilePart string) (*xpsCachedImage, error) {
	if profilePart == "" && p.compression.Mode != CompressionLossy {
		if raw, err := p.source.ReadPart(ctx, imagePart); err == nil && len(raw) > 0 {
			if (baseimage.IsPNG(raw) && !pngHasCICP(raw)) || baseimage.IsJPEG(raw) {
				if cfg, format, cfgErr := baseimage.DecodeConfigDataContext(ctx, raw); cfgErr == nil && (format == "png" || format == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && validateImageStructure(ctx, raw, format) == nil {
					return &xpsCachedImage{digest: sha256.Sum256(raw), raw: raw, isRaw: true}, nil
				}
			}
		} else if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	imgRes, err := p.source.Image(ctx, imagePart, &xpsgo.ImageOptions{MaxPixels: xpsMaxImagePixels})
	if err != nil {
		return nil, fmt.Errorf("decode XPS image %s: %w", imagePart, err)
	}
	var convertOpts *xpsgo.ImageConvertOptions
	if profilePart != "" {
		prof, pErr := p.source.ReadPart(ctx, profilePart)
		if pErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if p.strict {
				return nil, fmt.Errorf("read XPS image profile %s: %w", profilePart, pErr)
			}
			p.addWarning(Diagnostic{Document: p.docIndex + 1, Part: profilePart, Element: "ImageBrush", Message: pErr.Error()})
		} else if len(prof) > 0 {
			convertOpts = &xpsgo.ImageConvertOptions{Profile: prof}
		}
	}
	nrgba, err := imgRes.ToNRGBA(ctx, convertOpts)
	if err != nil {
		return nil, fmt.Errorf("convert XPS image %s: %w", imagePart, err)
	}
	encoded, err := encodeXPSImportedImageContext(ctx, nrgba, p.compression)
	if err != nil {
		return nil, err
	}
	return &xpsCachedImage{digest: sha256.Sum256(encoded), raw: encoded, decoded: nrgba, isRaw: false}, nil
}

// loadImage 读取XPS图像部件并按压缩与色彩策略直通或转码注册为OFD媒体资源，并发模式下写入页级暂存区
// 入参: ctx 取消Context, imagePart 图像部件URI, profilePart 可选外部ICC部件URI
// 返回: string 媒体资源ID或占位标识, error 解码或注册错误
func (p *xpsImporter) loadImage(ctx context.Context, imagePart, profilePart string) (string, error) {
	cacheKey := imagePart + "\x00" + profilePart
	if id, ok := p.images[cacheKey]; ok {
		return id, nil
	}
	if p.stage != nil {
		var loaded *xpsCachedImage
		var err error
		if p.shared != nil {
			loaded, err = p.shared.loadImage(ctx, cacheKey, func() (*xpsCachedImage, error) {
				return p.decodeXPSImage(ctx, imagePart, profilePart)
			})
		} else {
			loaded, err = p.decodeXPSImage(ctx, imagePart, profilePart)
		}
		if err != nil {
			return "", err
		}
		if id, ok := p.imageByHash[loaded.digest]; ok {
			p.images[cacheKey] = id
			return id, nil
		}
		placeholder := p.stage.addImage(cacheKey, imagePart, profilePart, loaded)
		p.images[cacheKey] = placeholder
		p.imageByHash[loaded.digest] = placeholder
		return placeholder, nil
	}
	loaded, err := p.decodeXPSImage(ctx, imagePart, profilePart)
	if err != nil {
		return "", err
	}
	if id, ok := p.imageByHash[loaded.digest]; ok {
		p.images[cacheKey] = id
		return id, nil
	}
	var id string
	if loaded.isRaw {
		id, err = p.editor.AddImageContext(ctx, loaded.raw)
		if err != nil {
			imgRes, decErr := p.source.Image(ctx, imagePart, &xpsgo.ImageOptions{MaxPixels: xpsMaxImagePixels})
			if decErr != nil {
				return "", err
			}
			nrgba, convErr := imgRes.ToNRGBA(ctx, nil)
			if convErr != nil {
				return "", convErr
			}
			encoded, encErr := encodeXPSImportedImageContext(ctx, nrgba, p.compression)
			if encErr != nil {
				return "", encErr
			}
			loaded = &xpsCachedImage{digest: sha256.Sum256(encoded), raw: encoded, decoded: nrgba}
			if existID, ok := p.imageByHash[loaded.digest]; ok {
				p.images[cacheKey] = existID
				return existID, nil
			}
			id, err = p.editor.addDecodedImageContext(ctx, loaded.raw, loaded.decoded)
		}
	} else {
		id, err = p.editor.addDecodedImageContext(ctx, loaded.raw, loaded.decoded)
	}
	if err != nil {
		return "", err
	}
	p.images[cacheKey] = id
	p.imageByHash[loaded.digest] = id
	return id, nil
}

// encodeXPSImportedImageContext 按压缩选项将解码后的NRGBA图像使用gfxgo编码为最优JPEG或紧凑无损PNG
// 入参: ctx 取消Context, img NRGBA图像, compression 压缩配置
// 返回: []byte 编码字节, error 编码或取消错误
func encodeXPSImportedImageContext(ctx context.Context, img *image.NRGBA, compression CompressionOptions) ([]byte, error) {
	opaque := pdfImageOpaque(img)
	if compression.Mode == CompressionLossy && opaque {
		quality := compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		var buf bytes.Buffer
		if err := encodePDFJPEGContext(ctx, &buf, img, quality, 1); err == nil {
			return buf.Bytes(), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &buf, img, opaque, 1); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
