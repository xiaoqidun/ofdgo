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
	"errors"
	"image"
	"math"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// emitImage 将图片输出为精确定位的XPS ImageBrush Path元素，保留原图直通与独立几何裁剪
// 入参: img 图像对象, placed 像素到OFD页面毫米矩阵, clip 可选页面裁剪路径
// 返回: error 编码或构建错误
func (r *xpsPageRenderer) emitImage(img image.Image, placed Matrix, clip *GeometryPath) error {
	if img == nil {
		return nil
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	fw, fh := float64(w), float64(h)
	var clipGeo *xpsgo.Geometry
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		outline, err := geometryRectangle(Box{W: fw, H: fh}).Transform(placed)
		contained := false
		if err == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, bErr := outline.Bounds(); bErr == nil {
					contained = ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6
				}
			} else {
				contained = geometryConvexContains(*clip, outline)
			}
		}
		if !contained {
			gp, gErr := geometryToGfxPath(*clip)
			if gErr != nil {
				return gErr
			}
			clipGeo, err = gfxPathToXPSGeometry(gp, xpsgo.GeometryNonZero)
			if err != nil {
				return err
			}
			if clipGeo == nil || len(clipGeo.Figures) == 0 {
				return nil
			}
		}
	}
	info, err := r.session.addImage(r.ctx, img, placed)
	if err != nil {
		return err
	}
	u := codecxps.UnitPerMM
	xpsMat := xpsgo.Matrix{
		A: placed.a * u,
		B: placed.b * u,
		C: placed.c * u,
		D: placed.d * u,
		E: placed.e * u,
		F: placed.f * u,
	}
	rectGeo, err := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
		MoveTo(xpsgo.Point{X: 0, Y: 0}).
		LineTo(xpsgo.Point{X: fw, Y: 0}).
		LineTo(xpsgo.Point{X: fw, Y: fh}).
		LineTo(xpsgo.Point{X: 0, Y: fh}).
		Close().
		Build()
	if err != nil {
		return err
	}
	vb := xpsgo.Rect{Width: info.viewboxW, Height: info.viewboxH}
	vp := xpsgo.Rect{Width: fw, Height: fh}
	brush := xpsgo.ImageBrush(info.uri, vb, vp)
	pathObj := xpsgo.NewPath(rectGeo)
	pathObj.Fill = brush
	pathObj.RenderTransform = &xpsMat
	if clipGeo != nil {
		holder := xpsgo.NewCanvas()
		holder.Clip = clipGeo
		holder.Elements = append(holder.Elements, pathObj)
		r.appendElement(holder)
		return nil
	}
	r.appendElement(pathObj)
	return nil
}

// addImage 优先对符合规范且无色彩空间或方向转换的原生PNG/JPEG原字节直通写入流式写出器，否则解码并按压缩配置编码去重写入
// 入参: ctx 取消Context, img 源图像, placed 像素到OFD页面毫米矩阵
// 返回: xpsExportImage 已写入图像信息, error 编码或写入错误
func (s *xpsStreamSession) addImage(ctx context.Context, img image.Image, placed Matrix) (xpsExportImage, error) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if encoded, ok := img.(*EncodedImage); ok && s.compression.Mode != CompressionLossy && encoded.inner != nil && !encoded.inner.NeedsColorTransform() {
		raw := encoded.Bytes()
		if vbW, vbH, direct := xpsRawImageViewbox(raw, w, h); direct {
			digest, _ := encoded.ContentMeta()
			if expImg, rawErr := s.addRawImageWithDigest(ctx, raw, digest, vbW, vbH); rawErr == nil {
				return expImg, nil
			} else if ctx.Err() != nil {
				return xpsExportImage{}, ctx.Err()
			}
		}
	}
	pixels, err := baseimage.PixelDataContext(ctx, img)
	if err != nil {
		return xpsExportImage{}, err
	}
	if s.compression.Mode == CompressionLossy && s.compression.ImageDPI() > 0 {
		widthMM := math.Hypot(placed.a, placed.b) * float64(w)
		heightMM := math.Hypot(placed.c, placed.d) * float64(h)
		targetW := int(math.Round(widthMM * float64(s.compression.ImageDPI()) / 25.4))
		targetH := int(math.Round(heightMM * float64(s.compression.ImageDPI()) / 25.4))
		if targetW > 0 && targetH > 0 && (targetW < w || targetH < h) {
			resized, rErr := gfxgo.ResizeImageContext(ctx, pixels, min(w, targetW), min(h, targetH), gfxgo.FilterBicubic)
			if rErr != nil {
				return xpsExportImage{}, rErr
			}
			pixels = resized
		}
	}
	return s.addGoImage(ctx, pixels)
}

// xpsRawImageViewbox 计算原生PNG或JPEG字节在XPS 96DPI坐标系下的精确ImageBrush Viewbox宽高
// 入参: raw 原始图像字节, w 像素宽度, h 像素高度
// 返回: float64 Viewbox宽(DIP), float64 Viewbox高(DIP), bool 是否允许零重编码直通
func xpsRawImageViewbox(raw []byte, w, h int) (float64, float64, bool) {
	if len(raw) == 0 || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	dpiX, dpiY := 96.0, 96.0
	switch {
	case baseimage.IsPNG(raw):
		px, py, ok := xpsPNGEffectiveDPI(raw)
		if !ok {
			return 0, 0, false
		}
		dpiX, dpiY = px, py
	case baseimage.IsJPEG(raw):
		jx, jy, ok := xpsJPEGEffectiveDPI(raw)
		if !ok {
			return 0, 0, false
		}
		dpiX, dpiY = jx, jy
	default:
		return 0, 0, false
	}
	vbW := float64(w) * 96.0 / dpiX
	vbH := float64(h) * 96.0 / dpiY
	if !finite(vbW) || !finite(vbH) || vbW <= 0 || vbH <= 0 {
		return 0, 0, false
	}
	return vbW, vbH, true
}

// xpsPNGEffectiveDPI 按XPS与WPF规则提取PNG的96DPI有效物理分辨率
// 入参: data PNG原始字节
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否可安全直通
func xpsPNGEffectiveDPI(data []byte) (float64, float64, bool) {
	dpiX, dpiY := 96.0, 96.0
	for offset := 8; offset+12 <= len(data); {
		n := uint64(binary.BigEndian.Uint32(data[offset:]))
		if n > uint64(len(data)-offset-12) {
			return 0, 0, false
		}
		kind := string(data[offset+4 : offset+8])
		if kind == "acTL" {
			return 0, 0, false
		}
		payload := data[offset+8 : offset+8+int(n)]
		if kind == "pHYs" {
			if len(payload) != 9 {
				return 0, 0, false
			}
			x := binary.BigEndian.Uint32(payload[0:4])
			y := binary.BigEndian.Uint32(payload[4:8])
			unit := payload[8]
			switch unit {
			case 0:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY = 96.0, 96.0
			case 1:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY = float64(x)*0.0254, float64(y)*0.0254
			default:
				return 0, 0, false
			}
		}
		offset += 12 + int(n)
		if kind == "IEND" {
			break
		}
	}
	return dpiX, dpiY, true
}

// xpsJPEGEffectiveDPI 按XPS与WPF规则提取JPEG的JFIF与EXIF有效物理分辨率
// 入参: data JPEG原始字节
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否可安全直通
func xpsJPEGEffectiveDPI(data []byte) (float64, float64, bool) {
	dpiX, dpiY := 96.0, 96.0
	jfifAbs := false
	hasExif, exifAbs := false, false
	exifX, exifY := 96.0, 96.0
	for offset := 2; offset < len(data); {
		if data[offset] != 0xff {
			return 0, 0, false
		}
		for offset < len(data) && data[offset] == 0xff {
			offset++
		}
		if offset >= len(data) {
			break
		}
		marker := data[offset]
		offset++
		if marker == 0xda || marker == 0xd9 {
			break
		}
		if marker == 0x01 || marker >= 0xd0 && marker <= 0xd7 {
			continue
		}
		if offset+2 > len(data) {
			return 0, 0, false
		}
		n := int(binary.BigEndian.Uint16(data[offset:]))
		if n < 2 || offset+n > len(data) {
			return 0, 0, false
		}
		payload := data[offset+2 : offset+n]
		if marker == 0xe0 && len(payload) >= 14 && bytes.Equal(payload[:5], []byte("JFIF\x00")) {
			unit := payload[7]
			x := binary.BigEndian.Uint16(payload[8:10])
			y := binary.BigEndian.Uint16(payload[10:12])
			switch unit {
			case 0:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = 96.0, 96.0, false
			case 1:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = float64(x), float64(y), true
			case 2:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = float64(x)*2.54, float64(y)*2.54, true
			default:
				return 0, 0, false
			}
		} else if marker == 0xe1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
			ex, ey, present, abs, ok := xpsTIFFIFDDPI(payload[6:])
			if !ok {
				return 0, 0, false
			}
			if present {
				exifX, exifY, hasExif, exifAbs = ex, ey, true, abs
			}
		}
		offset += n
	}
	if hasExif && (exifAbs || !jfifAbs) {
		dpiX, dpiY = exifX, exifY
	}
	return dpiX, dpiY, true
}

// xpsTIFFIFDDPI 从EXIF主目录中提取XResolution、YResolution、ResolutionUnit有效DPI并拦截非正向Orientation
// 入参: data EXIF数据
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否存在分辨率标签, bool 是否绝对分辨率, bool 校验是否通过
func xpsTIFFIFDDPI(data []byte) (float64, float64, bool, bool, bool) {
	if len(data) < 8 {
		return 0, 0, false, false, false
	}
	var order binary.ByteOrder
	switch string(data[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0, 0, false, false, false
	}
	if order.Uint16(data[2:4]) != 42 {
		return 0, 0, false, false, false
	}
	offset := uint64(order.Uint32(data[4:8]))
	if offset < 8 || offset+2 > uint64(len(data)) {
		return 0, 0, false, false, false
	}
	count := uint64(order.Uint16(data[offset : offset+2]))
	if offset+2+count*12 > uint64(len(data)) {
		return 0, 0, false, false, false
	}
	unit := uint16(2)
	hasX, hasY := false, false
	var rx, ry float64
	for i := range count {
		entry := data[offset+2+i*12 : offset+14+i*12]
		tag := order.Uint16(entry[0:2])
		kind := order.Uint16(entry[2:4])
		num := order.Uint32(entry[4:8])
		switch tag {
		case 0x112:
			if kind != 3 || num != 1 || order.Uint16(entry[8:10]) != 1 {
				return 0, 0, false, false, false
			}
		case 0x128:
			if kind != 3 || num != 1 {
				return 0, 0, false, false, false
			}
			unit = order.Uint16(entry[8:10])
		case 0x11a, 0x11b:
			if kind != 5 || num != 1 {
				return 0, 0, false, false, false
			}
			at := uint64(order.Uint32(entry[8:12]))
			if at+8 > uint64(len(data)) {
				return 0, 0, false, false, false
			}
			nVal := order.Uint32(data[at : at+4])
			dVal := order.Uint32(data[at+4 : at+8])
			if nVal == 0 || dVal == 0 {
				return 0, 0, false, false, false
			}
			v := float64(nVal) / float64(dVal)
			if tag == 0x11a {
				rx, hasX = v, true
			} else {
				ry, hasY = v, true
			}
		}
	}
	if !hasX && !hasY {
		return 96.0, 96.0, false, false, true
	}
	if hasX != hasY {
		return 0, 0, false, false, false
	}
	switch unit {
	case 1:
		return 96.0, 96.0, true, false, true
	case 2:
		return rx, ry, true, true, true
	case 3:
		return rx * 2.54, ry * 2.54, true, true, true
	default:
		return 0, 0, false, false, false
	}
}

// addRawImage 按摘要去重写入原始PNG或JPEG字节流
// 入参: ctx 取消Context, raw 原始编码字节, vbW 96DPI逻辑视图框宽度, vbH 96DPI逻辑视图框高度
// 返回: xpsExportImage 图像信息, error 写入错误
func (s *xpsStreamSession) addRawImage(ctx context.Context, raw []byte, vbW, vbH float64) (xpsExportImage, error) {
	return s.addRawImageWithDigest(ctx, raw, [32]byte{}, vbW, vbH)
}

// addRawImageWithDigest 按哈希分片singleflight去重写入原始图像字节流，避免重复SHA-256与并发重复写
// 入参: ctx 取消Context, raw 原始编码字节, digest 预计算SHA-256摘要，零值时自动计算, vbW 96DPI逻辑视图框宽度, vbH 96DPI逻辑视图框高度
// 返回: xpsExportImage 图像信息, error 写入错误
func (s *xpsStreamSession) addRawImageWithDigest(ctx context.Context, raw []byte, digest [32]byte, vbW, vbH float64) (xpsExportImage, error) {
	if digest == ([32]byte{}) {
		digest = sha256.Sum256(raw)
	}
	shard := &s.imageShards[digest[0]&(xpsStreamShardCount-1)]
	for {
		shard.mu.Lock()
		if existing, ok := shard.entries[digest]; ok {
			shard.mu.Unlock()
			return existing, nil
		}
		if call, ok := shard.inflight[digest]; ok {
			shard.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return xpsExportImage{}, ctx.Err()
			}
			if call.err == nil {
				return call.entry, nil
			}
			if errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded) {
				if err := ctx.Err(); err != nil {
					return xpsExportImage{}, err
				}
				continue
			}
			return xpsExportImage{}, call.err
		}
		call := &xpsImageCall{done: make(chan struct{})}
		if shard.inflight == nil {
			shard.inflight = make(map[[32]byte]*xpsImageCall)
		}
		shard.inflight[digest] = call
		shard.mu.Unlock()
		var entry xpsExportImage
		var err error
		func() {
			defer func() {
				call.entry, call.err = entry, err
				shard.mu.Lock()
				if err == nil && entry.uri != "" {
					if shard.entries == nil {
						shard.entries = make(map[[32]byte]xpsExportImage)
					}
					shard.entries[digest] = entry
				}
				if shard.inflight[digest] == call {
					delete(shard.inflight, digest)
				}
				shard.mu.Unlock()
				close(call.done)
			}()
			var uri string
			uri, err = s.writer.AddImageWithOptions(ctx, raw, &xpsgo.AddImageOptions{Deduplicate: false})
			if err == nil {
				entry = xpsExportImage{uri: uri, viewboxW: vbW, viewboxH: vbH}
			}
		}()
		return entry, err
	}
}

// addGoImage 按压缩选项将Go图像编码为PNG或JPEG并去重写入流式写出器
// 入参: ctx 取消Context, img 像素图像
// 返回: xpsExportImage 图像信息, error 编码或写入错误
func (s *xpsStreamSession) addGoImage(ctx context.Context, img image.Image) (xpsExportImage, error) {
	b := img.Bounds()
	fw, fh := float64(b.Dx()), float64(b.Dy())
	var buf bytes.Buffer
	opaque := pdfImageOpaque(img)
	if s.compression.Mode == CompressionLossy && opaque {
		quality := s.compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: quality, OptimizeCoding: true}); err == nil {
			return s.addRawImage(ctx, buf.Bytes(), fw, fh)
		}
		buf.Reset()
	}
	level := 5
	if s.compression.Mode == CompressionLossless {
		level = 6
	}
	if err := gfxgo.EncodePNGContext(ctx, &buf, img, gfxgo.PNGEncodeOptions{CompressionLevel: level, Workers: 1, Encoder: s.pngEncoder, KnownOpaque: opaque}); err != nil {
		return xpsExportImage{}, err
	}
	return s.addRawImage(ctx, buf.Bytes(), fw, fh)
}
