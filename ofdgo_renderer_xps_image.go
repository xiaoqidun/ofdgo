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
	"crypto/sha256"
	"image"
	"image/jpeg"
	"image/png"
	"math"

	"github.com/tdewolff/canvas"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
	xdraw "golang.org/x/image/draw"
)

// RenderImage 将图片输出为精确定位的XPS ImageBrush Path元素，保留原图直通与几何裁剪
// 入参: img 图像对象, m 像素到画布变换矩阵
func (r *xpsPageRenderer) RenderImage(img image.Image, m canvas.Matrix) {
	if r.err != nil || img == nil {
		return
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	info, err := r.session.addImage(img, m)
	if err != nil {
		r.err = err
		return
	}
	fh := float64(h)
	xpsMat := xpsgo.Matrix{
		A: m[0][0] * codecxps.UnitPerMM,
		B: -m[1][0] * codecxps.UnitPerMM,
		C: -m[0][1] * codecxps.UnitPerMM,
		D: m[1][1] * codecxps.UnitPerMM,
		E: (m[0][2] + m[0][1]*fh) * codecxps.UnitPerMM,
		F: (r.heightMM - m[1][2] - m[1][1]*fh) * codecxps.UnitPerMM,
	}
	rectGeo, err := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
		MoveTo(xpsgo.Point{X: 0, Y: 0}).
		LineTo(xpsgo.Point{X: float64(w), Y: 0}).
		LineTo(xpsgo.Point{X: float64(w), Y: fh}).
		LineTo(xpsgo.Point{X: 0, Y: fh}).
		Close().
		Build()
	if err != nil {
		r.err = err
		return
	}
	vb := xpsgo.Rect{Width: float64(info.width), Height: float64(info.height)}
	vp := xpsgo.Rect{Width: float64(w), Height: fh}
	brush := xpsgo.ImageBrush(info.uri, vb, vp)
	pathObj := xpsgo.NewPath(rectGeo)
	pathObj.Fill = brush
	pathObj.RenderTransform = &xpsMat
	if r.imageClip != nil {
		clipGeo, cErr := canvasPathToXPSGeometry(r.imageClip, canvas.Identity, r.heightMM, xpsgo.GeometryNonZero)
		if cErr != nil {
			r.err = cErr
			return
		}
		if clipGeo != nil && len(clipGeo.Figures) > 0 {
			holder := xpsgo.NewCanvas()
			holder.Clip = clipGeo
			holder.Elements = append(holder.Elements, pathObj)
			r.appendElement(holder)
			return
		}
	}
	r.appendElement(pathObj)
}

// addImage 优先对未压缩PNG/JPEG原字节直通写入流式写出器，否则解码并按压缩配置编码去重写入
// 入参: img 源图像, m 像素变换矩阵
// 返回: xpsExportImage 已写入图像信息, error 编码或写入错误
func (s *xpsStreamSession) addImage(img image.Image, m canvas.Matrix) (xpsExportImage, error) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if encoded, ok := img.(*EncodedImage); ok && s.compression.Mode != CompressionLossy {
		raw := encoded.Bytes()
		if baseimage.IsPNG(raw) || baseimage.IsJPEG(raw) {
			return s.addRawImage(raw, w, h)
		}
	}
	pixels, err := baseimage.PixelDataContext(s.ctx, img)
	if err != nil {
		return xpsExportImage{}, err
	}
	if s.compression.Mode == CompressionLossy && s.compression.ImageDPI() > 0 {
		widthMM := math.Hypot(m[0][0], m[1][0]) * float64(w)
		heightMM := math.Hypot(m[0][1], m[1][1]) * float64(h)
		targetW := int(math.Round(widthMM * float64(s.compression.ImageDPI()) / 25.4))
		targetH := int(math.Round(heightMM * float64(s.compression.ImageDPI()) / 25.4))
		if targetW > 0 && targetH > 0 && (targetW < w || targetH < h) {
			dst := image.NewNRGBA(image.Rect(0, 0, min(w, targetW), min(h, targetH)))
			xdraw.CatmullRom.Scale(dst, dst.Bounds(), pixels, pixels.Bounds(), xdraw.Src, nil)
			pixels = dst
		}
	}
	return s.addGoImage(pixels)
}

// addRawImage 按摘要去重写入原始PNG或JPEG字节流
// 入参: raw 原始编码字节, w, h 图像像素宽高
// 返回: xpsExportImage 图像信息, error 写入错误
func (s *xpsStreamSession) addRawImage(raw []byte, w, h int) (xpsExportImage, error) {
	digest := sha256.Sum256(raw)
	if existing, ok := s.images[digest]; ok {
		return existing, nil
	}
	uri, err := s.writer.AddImageWithOptions(s.ctx, raw, &xpsgo.AddImageOptions{Deduplicate: true})
	if err != nil {
		return xpsExportImage{}, err
	}
	entry := xpsExportImage{uri: uri, width: w, height: h}
	s.images[digest] = entry
	return entry, nil
}

// addGoImage 按压缩选项将Go图像编码为PNG或JPEG并去重写入流式写出器
// 入参: img 像素图像
// 返回: xpsExportImage 图像信息, error 编码或写入错误
func (s *xpsStreamSession) addGoImage(img image.Image) (xpsExportImage, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var buf bytes.Buffer
	if s.compression.Mode == CompressionLossy && pdfImageOpaque(img) {
		quality := s.compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err == nil {
			return s.addRawImage(buf.Bytes(), w, h)
		}
		buf.Reset()
	}
	if err := png.Encode(&buf, img); err != nil {
		return xpsExportImage{}, err
	}
	return s.addRawImage(buf.Bytes(), w, h)
}
