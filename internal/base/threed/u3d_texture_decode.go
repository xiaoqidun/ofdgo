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

package threed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"golang.org/x/image/tiff"
)

// U3DTextureResolver 由调用方按原始URL读取外部纹理，地址解析、访问策略和读取限额由调用方控制
// 返回的数据在本次绘制结束前不得修改；失败时尝试下一候选地址，取消及超时错误立即返回
// 入参: ctx 取消上下文, url 绝对或相对地址
// 返回: []byte 压缩图像数据, error 读取错误
type U3DTextureResolver func(ctx context.Context, url string) ([]byte, error)

// u3dImageReader 在图像解码器读取压缩数据时检查取消状态
type u3dImageReader struct {
	ctx  context.Context
	data *bytes.Reader
}

// Read 读取顺序图像数据
// 入参: p 接收缓冲
// 返回: int 已读字节数, error 读取或取消错误
func (r *u3dImageReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.data.Read(p)
}

// ReadAt 读取指定偏移的图像数据
// 入参: p 接收缓冲, offset 字节偏移
// 返回: int 已读字节数, error 读取或取消错误
func (r *u3dImageReader) ReadAt(p []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.data.ReadAt(p, offset)
}

// texture 按需合成纹理并缓存，空名称使用ECMA-363第8.4.1节规定的默认纹理
// 入参: name 纹理名称
// 返回: *image.NRGBA64 非预乘纹理, error 资源、解码、预算或取消错误
func (r *Renderer) texture(name string) (*image.NRGBA64, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if cached := r.textures[name]; cached != nil {
		return cached, nil
	}
	if err := r.Reserve(1, 256); err != nil {
		return nil, err
	}
	var pixels *image.NRGBA64
	if name == "" {
		if err := r.Reserve(64, 8); err != nil {
			return nil, err
		}
		pixels = image.NewNRGBA64(image.Rect(0, 0, 8, 8))
		for y := range 8 {
			for x := range 8 {
				c := color.NRGBA64{65535, 65535, 65535, 65535}
				if x/4 != y/4 {
					c.G, c.B = 26214, 13107
				}
				pixels.SetNRGBA64(x, y, c)
			}
		}
	} else {
		index, exists := r.textureIndex[name]
		if !exists {
			return nil, fmt.Errorf("missing U3D texture %q", name)
		}
		var err error
		pixels, err = r.decodeTexture(&r.model.Textures[index])
		if err != nil {
			return nil, fmt.Errorf("U3D texture %q: %w", name, err)
		}
	}
	if r.textures == nil {
		r.textures = make(map[string]*image.NRGBA64)
	}
	r.textures[name] = pixels
	return pixels, nil
}

// decodeTexture 合成各续图像指定的通道，保留十六位颜色与非预乘透明度
// 入参: texture 纹理资源
// 返回: *image.NRGBA64 合成图像, error 格式、预算或取消错误
func (r *Renderer) decodeTexture(texture *U3DTexture) (*image.NRGBA64, error) {
	switch texture.ImageType {
	case 1, 14, 15, 16, 17:
	default:
		return nil, fmt.Errorf("invalid image type")
	}
	if texture.Width == 0 || texture.Height == 0 || len(texture.Images) == 0 || len(texture.Images) > 4 {
		return nil, fmt.Errorf("invalid image dimensions or channel count")
	}
	var covered uint8
	for _, source := range texture.Images {
		if source.Compression < 1 || source.Compression > 4 {
			return nil, fmt.Errorf("invalid image compression")
		}
		channels := u3dTextureChannels(source.Channels)
		if source.Channels == 0 || source.Channels&^uint8(31) != 0 || channels&covered != 0 || channels&^u3dTextureChannels(texture.ImageType) != 0 {
			return nil, fmt.Errorf("invalid image channels")
		}
		covered |= channels
		if source.External && (r.resolveTexture == nil || len(source.URLs) == 0) {
			return nil, fmt.Errorf("external texture image requires resolution")
		}
		if !source.External && uint64(len(source.Data)) != uint64(source.ByteCount) {
			return nil, fmt.Errorf("invalid image data length")
		}
	}
	if covered != u3dTextureChannels(texture.ImageType) {
		return nil, fmt.Errorf("incomplete image channels")
	}
	if err := r.Reserve(uint64(texture.Width)*uint64(texture.Height), 8); err != nil {
		return nil, err
	}
	pixels := image.NewNRGBA64(image.Rect(0, 0, int(texture.Width), int(texture.Height)))
	if !(len(texture.Images) == 1 && covered == 15) {
		pix := pixels.Pix
		if len(pix) > 0 {
			fill := min(len(pix), 4096)
			for i := range fill {
				pix[i] = 0xff
			}
			for done := fill; done < len(pix); done *= 2 {
				if err := r.ctx.Err(); err != nil {
					return nil, err
				}
				copy(pix[done:], pix[:done])
			}
		}
	}
	for _, source := range texture.Images {
		if err := r.textureSource(pixels, source); err != nil {
			return nil, err
		}
	}
	return pixels, r.ctx.Err()
}

// textureSource 读取内置通道或按顺序尝试外部地址，不修改模型中的图像声明
// 入参: pixels 目标纹理, source 通道图像
// 返回: error 读取、解码、预算或取消错误
func (r *Renderer) textureSource(pixels *image.NRGBA64, source U3DTextureImage) error {
	if !source.External {
		return r.textureChannels(pixels, source)
	}
	if r.resolveTexture == nil || len(source.URLs) == 0 {
		return fmt.Errorf("external texture image requires resolution")
	}
	var last error
	for _, address := range source.URLs {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		data, err := r.resolveTexture(r.ctx, address)
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		if err == nil {
			source.Data = data
			err = r.textureChannels(pixels, source)
			source.Data = nil
		}
		if canceled := r.ctx.Err(); canceled != nil {
			return canceled
		}
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		last = fmt.Errorf("external texture image %q: %w", address, err)
	}
	return last
}

// textureChannels 解码并合成一幅续图像，临时预算包括像素、分块及压缩数据开销
// 入参: pixels 目标纹理, source 通道图像
// 返回: error 格式、预算或取消错误
func (r *Renderer) textureChannels(pixels *image.NRGBA64, source U3DTextureImage) error {
	var config func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	switch source.Compression {
	case 1, 3:
		config, decode = jpeg.DecodeConfig, jpeg.Decode
	case 2:
		config, decode = png.DecodeConfig, png.Decode
	case 4:
		config, decode = tiff.DecodeConfig, tiff.Decode
	default:
		return fmt.Errorf("invalid image compression")
	}
	budget := r.remaining
	defer func() { r.remaining = budget }()
	if err := r.Reserve(uint64(len(source.Data)), 4); err != nil {
		return err
	}
	if err := r.Reserve(1, 1<<20); err != nil {
		return err
	}
	reader := &u3dImageReader{ctx: r.ctx, data: bytes.NewReader(source.Data)}
	cfg, err := config(reader)
	if err != nil {
		return err
	}
	if cfg.Width != pixels.Rect.Dx() || cfg.Height != pixels.Rect.Dy() {
		return fmt.Errorf("image dimensions differ from texture declaration")
	}
	if source.Compression == 3 && cfg.ColorModel != color.GrayModel || source.Compression == 1 && cfg.ColorModel != color.YCbCrModel {
		return fmt.Errorf("invalid JPEG texture color model")
	}
	w, h := uint64(cfg.Width)+16, uint64(cfg.Height)+16
	if source.Compression == 4 {
		w, h = max(w, 1024), max(h, 1024)
	}
	if err := r.Reserve(w*h, 32); err != nil {
		return err
	}
	reader.data.Reset(source.Data)
	img, err := decode(reader)
	if err != nil {
		return err
	}
	if img.Bounds() != pixels.Bounds() {
		return fmt.Errorf("invalid decoded image dimensions")
	}
	channels := u3dTextureChannels(source.Channels)
	grayAlpha := source.Channels == 1 && (cfg.ColorModel == color.GrayModel || cfg.ColorModel == color.Gray16Model)
	fullMask := channels == 15 && !grayAlpha
	dstPix := pixels.Pix
	dstStride := pixels.Stride
	switch src := img.(type) {
	case *image.NRGBA64:
		if fullMask {
			rowBytes := cfg.Width * 8
			for y := range cfg.Height {
				if err := r.ctx.Err(); err != nil {
					return err
				}
				copy(dstPix[y*dstStride:y*dstStride+rowBytes], src.Pix[y*src.Stride:y*src.Stride+rowBytes])
			}
			return r.ctx.Err()
		}
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			sRow := src.Pix[y*src.Stride:]
			dRow := dstPix[y*dstStride:]
			for x := range cfg.Width {
				so, do := x*8, x*8
				if channels&8 != 0 {
					dRow[do], dRow[do+1] = sRow[so], sRow[so+1]
				}
				if channels&4 != 0 {
					dRow[do+2], dRow[do+3] = sRow[so+2], sRow[so+3]
				}
				if channels&2 != 0 {
					dRow[do+4], dRow[do+5] = sRow[so+4], sRow[so+5]
				}
				if channels&1 != 0 {
					if grayAlpha {
						dRow[do+6], dRow[do+7] = sRow[so], sRow[so+1]
					} else {
						dRow[do+6], dRow[do+7] = sRow[so+6], sRow[so+7]
					}
				}
			}
		}
		return r.ctx.Err()
	case *image.NRGBA:
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			sRow := src.Pix[y*src.Stride:]
			dRow := dstPix[y*dstStride:]
			if fullMask {
				for x := range cfg.Width {
					so, do := x*4, x*8
					rv, gv, bv, av := sRow[so], sRow[so+1], sRow[so+2], sRow[so+3]
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = av, av
				}
				continue
			}
			for x := range cfg.Width {
				so, do := x*4, x*8
				if channels&8 != 0 {
					rv := sRow[so]
					dRow[do], dRow[do+1] = rv, rv
				}
				if channels&4 != 0 {
					gv := sRow[so+1]
					dRow[do+2], dRow[do+3] = gv, gv
				}
				if channels&2 != 0 {
					bv := sRow[so+2]
					dRow[do+4], dRow[do+5] = bv, bv
				}
				if channels&1 != 0 {
					av := sRow[so+3]
					if grayAlpha {
						av = sRow[so]
					}
					dRow[do+6], dRow[do+7] = av, av
				}
			}
		}
		return r.ctx.Err()
	case *image.RGBA:
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			sRow := src.Pix[y*src.Stride:]
			dRow := dstPix[y*dstStride:]
			for x := range cfg.Width {
				so, do := x*4, x*8
				rv, gv, bv, av := uint32(sRow[so]), uint32(sRow[so+1]), uint32(sRow[so+2]), uint32(sRow[so+3])
				var r16, g16, b16, a16 uint16
				if av == 255 {
					r16, g16, b16, a16 = uint16(rv)*257, uint16(gv)*257, uint16(bv)*257, 0xffff
				} else if av != 0 {
					r16 = uint16(min(rv, av) * 0xffff / av)
					g16 = uint16(min(gv, av) * 0xffff / av)
					b16 = uint16(min(bv, av) * 0xffff / av)
					a16 = uint16(av) * 257
				}
				if fullMask {
					dRow[do], dRow[do+1] = byte(r16>>8), byte(r16)
					dRow[do+2], dRow[do+3] = byte(g16>>8), byte(g16)
					dRow[do+4], dRow[do+5] = byte(b16>>8), byte(b16)
					dRow[do+6], dRow[do+7] = byte(a16>>8), byte(a16)
					continue
				}
				if channels&8 != 0 {
					dRow[do], dRow[do+1] = byte(r16>>8), byte(r16)
				}
				if channels&4 != 0 {
					dRow[do+2], dRow[do+3] = byte(g16>>8), byte(g16)
				}
				if channels&2 != 0 {
					dRow[do+4], dRow[do+5] = byte(b16>>8), byte(b16)
				}
				if channels&1 != 0 {
					if grayAlpha {
						dRow[do+6], dRow[do+7] = byte(r16>>8), byte(r16)
					} else {
						dRow[do+6], dRow[do+7] = byte(a16>>8), byte(a16)
					}
				}
			}
		}
		return r.ctx.Err()
	case *image.YCbCr:
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			dRow := dstPix[y*dstStride:]
			yiBase := y * src.YStride
			for x := range cfg.Width {
				ci := src.COffset(x, y)
				rv, gv, bv := color.YCbCrToRGB(src.Y[yiBase+x], src.Cb[ci], src.Cr[ci])
				do := x * 8
				if fullMask {
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = 0xff, 0xff
					continue
				}
				if channels&8 != 0 {
					dRow[do], dRow[do+1] = rv, rv
				}
				if channels&4 != 0 {
					dRow[do+2], dRow[do+3] = gv, gv
				}
				if channels&2 != 0 {
					dRow[do+4], dRow[do+5] = bv, bv
				}
				if channels&1 != 0 {
					if grayAlpha {
						dRow[do+6], dRow[do+7] = rv, rv
					} else {
						dRow[do+6], dRow[do+7] = 0xff, 0xff
					}
				}
			}
		}
		return r.ctx.Err()
	case *image.Gray:
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			sRow := src.Pix[y*src.Stride:]
			dRow := dstPix[y*dstStride:]
			if grayAlpha {
				for x := range cfg.Width {
					v := sRow[x]
					do := x * 8
					dRow[do+6], dRow[do+7] = v, v
				}
				continue
			}
			for x := range cfg.Width {
				v := sRow[x]
				do := x * 8
				if channels&8 != 0 {
					dRow[do], dRow[do+1] = v, v
				}
				if channels&4 != 0 {
					dRow[do+2], dRow[do+3] = v, v
				}
				if channels&2 != 0 {
					dRow[do+4], dRow[do+5] = v, v
				}
				if channels&1 != 0 {
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
		}
		return r.ctx.Err()
	case *image.Gray16:
		for y := range cfg.Height {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			sRow := src.Pix[y*src.Stride:]
			dRow := dstPix[y*dstStride:]
			if grayAlpha {
				for x := range cfg.Width {
					so, do := x*2, x*8
					dRow[do+6], dRow[do+7] = sRow[so], sRow[so+1]
				}
				continue
			}
			for x := range cfg.Width {
				so, do := x*2, x*8
				hi, lo := sRow[so], sRow[so+1]
				if channels&8 != 0 {
					dRow[do], dRow[do+1] = hi, lo
				}
				if channels&4 != 0 {
					dRow[do+2], dRow[do+3] = hi, lo
				}
				if channels&2 != 0 {
					dRow[do+4], dRow[do+5] = hi, lo
				}
				if channels&1 != 0 {
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
		}
		return r.ctx.Err()
	}
	for y := range cfg.Height {
		dRow := dstPix[y*dstStride:]
		for x := range cfg.Width {
			if x&4095 == 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			value := baseimage.NRGBA64At(img, x, y)
			do := x * 8
			if channels&8 != 0 {
				dRow[do], dRow[do+1] = byte(value.R>>8), byte(value.R)
			}
			if channels&4 != 0 {
				dRow[do+2], dRow[do+3] = byte(value.G>>8), byte(value.G)
			}
			if channels&2 != 0 {
				dRow[do+4], dRow[do+5] = byte(value.B>>8), byte(value.B)
			}
			if channels&1 != 0 {
				a := value.A
				if grayAlpha {
					a = value.R
				}
				dRow[do+6], dRow[do+7] = byte(a>>8), byte(a)
			}
		}
	}
	return r.ctx.Err()
}
