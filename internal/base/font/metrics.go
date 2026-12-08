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

package font

import (
	"encoding/binary"
	"fmt"
	"io"
)

// glyphPather 接收字体设计坐标中的轮廓指令
type glyphPather interface {
	MoveTo(float64, float64)
	LineTo(float64, float64)
	QuadTo(float64, float64, float64, float64)
	CubeTo(float64, float64, float64, float64, float64, float64)
	Close()
}

// ReadFontVerticalMetricsAt 仅读取head、hhea与可选OS/2表头获取垂直行度量，免全量读盘数MB字体
// 入参: reader 随机读取流, size 文件总字节数, faceIndex 集合字面索引
// 返回: uint16 每em设计单位, uint16 上升高度, uint16 下降高度, uint16 行间隙, error 读取或格式错误
func ReadFontVerticalMetricsAt(reader io.ReaderAt, size int64, faceIndex int) (uint16, uint16, uint16, uint16, error) {
	if reader == nil || size < 12 || faceIndex < 0 {
		return 0, 0, 0, 0, fmt.Errorf("invalid font header")
	}
	fileSize := uint64(size)
	var header [12]byte
	if err := readAtFull(reader, header[:], 0); err != nil {
		return 0, 0, 0, 0, err
	}
	var faceOffset uint64
	switch string(header[:4]) {
	case "\x00\x01\x00\x00", "OTTO", "true":
		if faceIndex != 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid font face index")
		}
	case "ttcf":
		version := binary.BigEndian.Uint32(header[4:])
		count := uint64(binary.BigEndian.Uint32(header[8:]))
		if (version != 0x00010000 && version != 0x00020000) || count == 0 || uint64(faceIndex) >= count || count > (fileSize-12)/4 {
			return 0, 0, 0, 0, fmt.Errorf("invalid font collection header")
		}
		var offBuf [4]byte
		if err := readAtFull(reader, offBuf[:], int64(12+uint64(faceIndex)*4)); err != nil {
			return 0, 0, 0, 0, err
		}
		faceOffset = uint64(binary.BigEndian.Uint32(offBuf[:]))
		if faceOffset > fileSize-12 {
			return 0, 0, 0, 0, fmt.Errorf("invalid font offset")
		}
		if err := readAtFull(reader, header[:], int64(faceOffset)); err != nil {
			return 0, 0, 0, 0, err
		}
		if string(header[:4]) != "\x00\x01\x00\x00" && string(header[:4]) != "OTTO" && string(header[:4]) != "true" {
			return 0, 0, 0, 0, fmt.Errorf("invalid OpenType header")
		}
	default:
		return 0, 0, 0, 0, fmt.Errorf("invalid OpenType header")
	}
	numTables := uint64(binary.BigEndian.Uint16(header[4:]))
	if numTables == 0 || faceOffset+12+numTables*16 > fileSize {
		return 0, 0, 0, 0, fmt.Errorf("invalid font table directory")
	}
	dir := make([]byte, numTables*16)
	if err := readAtFull(reader, dir, int64(faceOffset+12)); err != nil {
		return 0, 0, 0, 0, err
	}
	var headOff, headLen, hheaOff, hheaLen, os2Off, os2Len uint64
	for i := range int(numTables) {
		rec := dir[i*16 : i*16+16]
		tag := string(rec[0:4])
		off := uint64(binary.BigEndian.Uint32(rec[8:12]))
		length := uint64(binary.BigEndian.Uint32(rec[12:16]))
		if off+length > fileSize {
			continue
		}
		switch tag {
		case "head":
			headOff, headLen = off, length
		case "hhea":
			hheaOff, hheaLen = off, length
		case "OS/2":
			os2Off, os2Len = off, length
		}
	}
	if headLen < 54 || hheaLen < 36 {
		return 0, 0, 0, 0, fmt.Errorf("missing head or hhea table")
	}
	var headBuf [54]byte
	if err := readAtFull(reader, headBuf[:], int64(headOff)); err != nil {
		return 0, 0, 0, 0, err
	}
	var hheaBuf [36]byte
	if err := readAtFull(reader, hheaBuf[:], int64(hheaOff)); err != nil {
		return 0, 0, 0, 0, err
	}
	var os2Slice []byte
	if os2Len >= 78 {
		var os2Buf [78]byte
		if err := readAtFull(reader, os2Buf[:], int64(os2Off)); err == nil {
			os2Slice = os2Buf[:]
		}
	}
	return verticalMetricsFromTables(headBuf[:], hheaBuf[:], os2Slice)
}

// verticalMetricsFromTables 依据head、hhea与OS/2字节计算单位与垂直行度量，与SFNT保持一致
// 入参: head head表字节, hhea hhea表字节, os2 OS/2表字节，可为空
// 返回: uint16 每em单位, uint16 上升高度, uint16 下降高度, uint16 行间隙, error 校验错误
func verticalMetricsFromTables(head, hhea, os2 []byte) (uint16, uint16, uint16, uint16, error) {
	if len(head) < 54 || len(hhea) < 36 {
		return 0, 0, 0, 0, fmt.Errorf("truncated font metrics")
	}
	units := binary.BigEndian.Uint16(head[18:])
	if units < 16 || units > 16384 {
		return 0, 0, 0, 0, fmt.Errorf("invalid unitsPerEm")
	}
	a, d, gap := int(int16(binary.BigEndian.Uint16(hhea[4:]))), int(int16(binary.BigEndian.Uint16(hhea[6:]))), int(int16(binary.BigEndian.Uint16(hhea[8:])))
	if len(os2) >= 78 {
		if binary.BigEndian.Uint16(os2[62:])&0x80 != 0 {
			ta, td := int(int16(binary.BigEndian.Uint16(os2[68:]))), int(int16(binary.BigEndian.Uint16(os2[70:])))
			if ta > 0 && td < 0 {
				a, d, gap = ta, td, int(int16(binary.BigEndian.Uint16(os2[72:])))
			}
		} else {
			wa, wd := int(binary.BigEndian.Uint16(os2[74:])), int(binary.BigEndian.Uint16(os2[76:]))
			if wa != 0 && wd != 0 {
				gap, a, d = a-d+gap-wa-wd, wa, -wd
			}
		}
	}
	return units, uint16(max(0, a)), uint16(max(0, -d)), uint16(min(65535, max(0, gap))), nil
}
