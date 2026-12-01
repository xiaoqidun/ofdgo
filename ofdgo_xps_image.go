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
	"fmt"
	"image"
	"image/jpeg"
	"image/png"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// onImage 将XPS ImageBrush驱动的图像绘制事件转换为OFD ImageObject或平铺图案路径
// 入参: ctx 取消上下文, ev 图像绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onImage(ctx context.Context, ev xpsgo.WalkImageEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ev.TileMode != xpsgo.TileNone {
		if ev.ClipPath != nil && ev.Brush != nil {
			toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
			pageMatrix := codecxps.Multiply(toMM, ev.State.Matrix)
			return c.emitFilledGeometry(ctx, ev.ClipPath, pageMatrix, ev.Brush, ev.State, ev.State.Opacity, c.resolveActions(ctx, ev.State))
		}
	}
	forceFallback := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
	if !forceFallback && ev.NeedsRasterFallback {
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackImageViewbox | xpsgo.FallbackImageTile)
		if otherReasons != 0 || ev.ImageExtent.X <= 0 || ev.ImageExtent.Y <= 0 {
			forceFallback = true
		}
	}
	if forceFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS image requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	resID, err := c.importer.loadImage(ctx, ev.ImagePart, ev.ImageProfilePart)
	if err != nil {
		if c.importer.strict {
			return err
		}
		c.importer.addWarning(XPSDiagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.ImagePart, Element: "ImageBrush", Message: err.Error()})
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
	actions := c.resolveActions(ctx, ev.State)
	imgObj := ImageObject{
		Boundary:   codecxps.FormatNumbers(box.X, box.Y, box.W, box.H),
		CTM:        codecxps.FormatMatrix(ctm),
		ResourceID: resID,
		Actions:    actions,
	}
	alphaByte := xpsClampByte(ev.State.Opacity)
	if alphaByte < 255 {
		a := alphaByte
		imgObj.Alpha = &a
	}
	clipStack := ev.State.Clip
	if ev.ClipPath != nil {
		extra := make([]xpsgo.WalkClip, len(clipStack)+1)
		copy(extra, clipStack)
		extra[len(clipStack)] = xpsgo.WalkClip{Geometry: ev.ClipPath, Matrix: ev.State.Matrix}
		clipStack = extra
	}
	clips := c.buildClips(clipStack, box)
	if clips != nil {
		imgObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	c.importer.report.ImageObjects++
	return nil
}

// loadImage 读取XPS图像部件并按压缩与色彩策略直通或转码注册为OFD媒体资源
// 入参: ctx 取消上下文, imagePart 图像部件URI, profilePart 可选外部ICC部件URI
// 返回: string 媒体资源ID, error 解码或注册错误
func (p *xpsImporter) loadImage(ctx context.Context, imagePart, profilePart string) (string, error) {
	cacheKey := imagePart + "\x00" + profilePart
	if id, ok := p.images[cacheKey]; ok {
		return id, nil
	}
	if profilePart == "" && p.compression.Mode != CompressionLossy {
		if raw, err := p.source.ReadPart(ctx, imagePart); err == nil && len(raw) > 0 {
			if baseimage.IsPNG(raw) || baseimage.IsJPEG(raw) {
				digest := sha256.Sum256(raw)
				if id, ok := p.imageByHash[digest]; ok {
					p.images[cacheKey] = id
					return id, nil
				}
				id, err := p.editor.AddImageContext(ctx, raw)
				if err == nil {
					p.images[cacheKey] = id
					p.imageByHash[digest] = id
					return id, nil
				}
			}
		}
	}
	imgRes, err := p.source.Image(ctx, imagePart, nil)
	if err != nil {
		return "", fmt.Errorf("decode XPS image %s: %w", imagePart, err)
	}
	var convertOpts *xpsgo.ImageConvertOptions
	if profilePart != "" {
		if prof, pErr := p.source.ReadPart(ctx, profilePart); pErr == nil && len(prof) > 0 {
			convertOpts = &xpsgo.ImageConvertOptions{Profile: prof}
		}
	}
	nrgba, err := imgRes.ToNRGBA(ctx, convertOpts)
	if err != nil {
		return "", fmt.Errorf("convert XPS image %s: %w", imagePart, err)
	}
	encoded, err := encodeXPSImportedImage(nrgba, p.compression)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	if id, ok := p.imageByHash[digest]; ok {
		p.images[cacheKey] = id
		return id, nil
	}
	id, err := p.editor.addDecodedImageContext(ctx, encoded, nrgba)
	if err != nil {
		return "", err
	}
	p.images[cacheKey] = id
	p.imageByHash[digest] = id
	return id, nil
}

// encodeXPSImportedImage 按压缩选项将解码后的NRGBA图像编码为JPEG或无损PNG
// 入参: img NRGBA图像, compression 压缩配置
// 返回: []byte 编码字节, error 编码错误
func encodeXPSImportedImage(img *image.NRGBA, compression CompressionOptions) ([]byte, error) {
	if compression.Mode == CompressionLossy && pdfImageOpaque(img) {
		quality := compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err == nil {
			return buf.Bytes(), nil
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
