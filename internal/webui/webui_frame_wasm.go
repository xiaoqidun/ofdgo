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

//go:build js && wasm

package webui

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
)

// wasmFrameBlob 记录单块二进制帧中单个尾部切片的相对偏移与目标元数据引用
type wasmFrameBlob struct {
	data   []byte
	relOff int
	target map[string]any
}

// marshalNoEscapeWASMJSON 以无HTML转义方式编码WASM页面帧元数据，遇非有限浮点自动规整后重试
// 入参: value 待编码元数据对象
// 返回: []byte 紧凑JSON字节, error 编码错误
func marshalNoEscapeWASMJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		buf.Reset()
		enc = json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if retryErr := enc.Encode(sanitizeJSONFloats(value)); retryErr != nil {
			return nil, retryErr
		}
	}
	raw := buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, nil
}

// wasmRawJSONField 将页面文本或注解字段归一化为可直接嵌入帧元数据的JSON原始消息
// 入参: value 字段原始值, fallback 空值回退JSON
// 返回: any 合法JSON原始消息或原对象
func wasmRawJSONField(value any, fallback string) any {
	switch raw := value.(type) {
	case nil:
		return json.RawMessage(fallback)
	case json.RawMessage:
		if len(raw) == 0 {
			return json.RawMessage(fallback)
		}
		return raw
	case []byte:
		if len(raw) == 0 {
			return json.RawMessage(fallback)
		}
		return json.RawMessage(raw)
	case string:
		if len(raw) == 0 {
			return json.RawMessage(fallback)
		}
		return json.RawMessage(raw)
	default:
		return value
	}
}

// encodeWASMPageFrame 将ofdgoRenderPage结果打包为单块连续二进制帧[4B uint32BE metaLen][metaJSON][svg][fonts][images]
// 入参: data 页面渲染原始映射
// 返回: []byte 连续二进制帧字节切片, error 编码错误
func encodeWASMPageFrame(data map[string]any) ([]byte, error) {
	var svgBytes []byte
	meta := make(map[string]any, len(data)+4)
	var fontBlobs []wasmFrameBlob
	var imageBlobs []wasmFrameBlob
	var fontEntries []map[string]any
	var imageEntries []map[string]any
	for key, item := range data {
		switch key {
		case "svg":
			switch v := item.(type) {
			case []byte:
				svgBytes = v
			case string:
				svgBytes = []byte(v)
			}
		case "text":
			meta[key] = wasmRawJSONField(item, "{}")
		case "annotations":
			meta[key] = wasmRawJSONField(item, "[]")
		case "fonts":
			if list, ok := item.([]any); ok {
				fontEntries = make([]map[string]any, 0, len(list))
				for _, entry := range list {
					src, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					dst := make(map[string]any, len(src)+2)
					var rawData []byte
					for fk, fv := range src {
						if fk == "data" {
							if b, isBytes := fv.([]byte); isBytes {
								rawData = b
							}
							continue
						}
						dst[fk] = fv
					}
					if len(rawData) > 0 {
						fontBlobs = append(fontBlobs, wasmFrameBlob{data: rawData, target: dst})
					}
					fontEntries = append(fontEntries, dst)
				}
				meta[key] = fontEntries
			}
		case "images":
			if list, ok := item.([]any); ok {
				imageEntries = make([]map[string]any, 0, len(list))
				for _, entry := range list {
					src, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					dst := make(map[string]any, len(src)+2)
					var rawBytes []byte
					for ik, iv := range src {
						if ik == "bytes" {
							if b, isBytes := iv.([]byte); isBytes {
								rawBytes = b
							}
							continue
						}
						dst[ik] = iv
					}
					if len(rawBytes) > 0 {
						imageBlobs = append(imageBlobs, wasmFrameBlob{data: rawBytes, target: dst})
					}
					imageEntries = append(imageEntries, dst)
				}
				meta[key] = imageEntries
			}
		default:
			meta[key] = item
		}
	}
	if trusted, _ := meta["trustedSvg"].(bool); trusted {
		meta["svgSafe"] = true
	}
	cursor := len(svgBytes)
	for i := range fontBlobs {
		fontBlobs[i].relOff = cursor
		cursor += len(fontBlobs[i].data)
	}
	for i := range imageBlobs {
		imageBlobs[i].relOff = cursor
		cursor += len(imageBlobs[i].data)
	}
	tailTotal := cursor
	base := 4 + 256
	var metaJSON []byte
	var err error
	for attempt := range 6 {
		meta["svgOffset"] = base
		meta["svgLength"] = len(svgBytes)
		for i := range fontBlobs {
			fontBlobs[i].target["offset"] = base + fontBlobs[i].relOff
			fontBlobs[i].target["length"] = len(fontBlobs[i].data)
		}
		for i := range imageBlobs {
			imageBlobs[i].target["offset"] = base + imageBlobs[i].relOff
			imageBlobs[i].target["length"] = len(imageBlobs[i].data)
		}
		metaJSON, err = marshalNoEscapeWASMJSON(meta)
		if err != nil {
			return nil, err
		}
		actualBase := 4 + len(metaJSON)
		if actualBase == base {
			break
		}
		if attempt == 5 {
			if actualBase < base {
				pad := base - actualBase
				padded := make([]byte, len(metaJSON)+pad)
				copy(padded, metaJSON)
				for i := len(metaJSON); i < len(padded); i++ {
					padded[i] = ' '
				}
				metaJSON = padded
				break
			}
			base = actualBase
			meta["svgOffset"] = base
			for i := range fontBlobs {
				fontBlobs[i].target["offset"] = base + fontBlobs[i].relOff
			}
			for i := range imageBlobs {
				imageBlobs[i].target["offset"] = base + imageBlobs[i].relOff
			}
			metaJSON, err = marshalNoEscapeWASMJSON(meta)
			if err != nil {
				return nil, err
			}
			if 4+len(metaJSON) < base {
				pad := base - (4 + len(metaJSON))
				padded := make([]byte, len(metaJSON)+pad)
				copy(padded, metaJSON)
				for i := len(metaJSON); i < len(padded); i++ {
					padded[i] = ' '
				}
				metaJSON = padded
			}
			break
		}
		base = actualBase
	}
	if 4+len(metaJSON) != base {
		return nil, fmt.Errorf("wasm frame metadata offset mismatch: header=%d base=%d", 4+len(metaJSON), base)
	}
	if len(metaJSON) > math.MaxUint32 {
		return nil, fmt.Errorf("wasm frame metadata exceeds uint32 limit")
	}
	frame := make([]byte, 4+len(metaJSON)+tailTotal)
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metaJSON)))
	copy(frame[4:], metaJSON)
	pos := 4 + len(metaJSON)
	copy(frame[pos:], svgBytes)
	pos += len(svgBytes)
	for i := range fontBlobs {
		copy(frame[pos:], fontBlobs[i].data)
		pos += len(fontBlobs[i].data)
	}
	for i := range imageBlobs {
		copy(frame[pos:], imageBlobs[i].data)
		pos += len(imageBlobs[i].data)
	}
	return frame, nil
}
