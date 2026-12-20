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
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"hash/maphash"
	"io"
	"math"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
)

// ZIP容器签名、标志位与结构常量
const (
	zipSigLFH             uint32 = 0x04034b50
	zipSigCD              uint32 = 0x02014b50
	zipSigZIP64EOCD       uint32 = 0x06064b50
	zipSigZIP64Loc        uint32 = 0x07064b50
	zipEOCDMinLen                = 22
	zipEOCDMaxComment            = 65535
	zip64LocLen                  = 20
	zip64EOCDMin                 = 56
	zipCDHeaderLen               = 46
	zipLFHHeaderLen              = 30
	zipFlagDataDescriptor uint16 = 1 << 3
	zipFlagUTF8           uint16 = 1 << 11
	zipCreatorFAT         uint16 = 0
	zipCreatorUnix        uint16 = 3
	zipCreatorNTFS        uint16 = 11
	zipCreatorVFAT        uint16 = 14
	zipCreatorMacOS       uint16 = 19
	zipExtraIDZIP64       uint16 = 0x0001
	zipUint16Max                 = (1 << 16) - 1
	zipUint32Max                 = (1 << 32) - 1
	zipMaxCDReadSize             = 256 << 20
)

// fastZipEntry 描述单个无GC指针的只读ZIP文件索引项
type fastZipEntry struct {
	nameOff    uint32
	nameLen    uint32
	method     uint16
	flags      uint16
	crc32      uint32
	compSize   uint64
	uncompSize uint64
	lfhOffset  int64
	hash       uint64
}

// fastZipReader 是遵循PKWARE APPNOTE 6.3.x的零GC指针只读惰性ZIP索引器
type fastZipReader struct {
	r           io.ReaderAt
	size        int64
	baseOffset  int64
	comment     string
	seed        maphash.Seed
	nameArena   string
	entries     []fastZipEntry
	dataOffsets []atomic.Int64
	slots       []uint32
	slotMask    uint32
	lowerOnce   sync.Once
	lowerArena  string
	lowerSlots  []uint32
	lowerMask   uint32
	lowerOffs   []uint32
	lowerLens   []uint32
	stdOnce     sync.Once
	stdZip      *zip.Reader
	stdErr      error
}

// fastZipChecksumReader 包装条目流并在读到EOF时严格验证长度与CRC32，关闭时归还池化Flate解压器
type fastZipChecksumReader struct {
	src      io.Reader
	flate    *gfxgo.FlateReader
	wantCRC  uint32
	wantSize uint64
	gotCRC   uint32
	gotSize  uint64
	closed   bool
}

// fastZipDirectoryEnd 描述解析完成的标准或ZIP64 EOCD元数据
type fastZipDirectoryEnd struct {
	dirRecords uint64
	dirSize    int64
	dirOffset  int64
	comment    string
	zip64      bool
}

// newFastZipReader 打开只读ZIP索引器并完成路径规范化与重复路径校验
// 入参: r 随机读取源, size 归档字节数
// 返回: *fastZipReader 只读ZIP索引器, error 解析或校验错误
func newFastZipReader(r io.ReaderAt, size int64) (*fastZipReader, error) {
	return newFastZipReaderContext(context.Background(), r, size)
}

// newFastZipReaderContext 按取消Context打开只读ZIP索引器并构建零指针索引表
// 入参: ctx 取消Context, r 随机读取源, size 归档字节数
// 返回: *fastZipReader 只读ZIP索引器, error 解析、校验或取消错误
func newFastZipReaderContext(ctx context.Context, r io.ReaderAt, size int64) (*fastZipReader, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if r == nil || size < zipEOCDMinLen {
		return nil, zip.ErrFormat
	}
	dirEnd, dirEndOff, err := readFastZipDirectoryEnd(r, size)
	if err != nil {
		return nil, err
	}
	if dirEnd.dirOffset < 0 || dirEnd.dirSize < 0 || dirEnd.dirOffset > size || dirEnd.dirSize > size {
		return nil, zip.ErrFormat
	}
	var baseOffset int64
	if dirEnd.dirSize <= dirEndOff && dirEnd.dirOffset <= dirEndOff-dirEnd.dirSize {
		baseOffset = dirEndOff - dirEnd.dirSize - dirEnd.dirOffset
	}
	var cdStart int64
	if baseOffset <= size-dirEnd.dirOffset && dirEnd.dirOffset+baseOffset <= size-dirEnd.dirSize {
		cdStart = dirEnd.dirOffset + baseOffset
	} else {
		baseOffset = 0
		cdStart = dirEnd.dirOffset
		if cdStart > size-dirEnd.dirSize {
			return nil, zip.ErrFormat
		}
	}
	if dirEnd.dirSize > zipMaxCDReadSize {
		return nil, zip.ErrFormat
	}
	cdBuf := make([]byte, int(dirEnd.dirSize))
	if len(cdBuf) > 0 {
		if _, err := readFullAt(r, cdBuf, cdStart); err != nil {
			return nil, err
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	maxPossible := len(cdBuf) / zipCDHeaderLen
	estEntries := maxPossible
	if dirEnd.dirRecords > 0 && dirEnd.dirRecords < uint64(estEntries) {
		estEntries = int(dirEnd.dirRecords)
	}
	initCap := estEntries
	seed := maphash.MakeSeed()
	entries := make([]fastZipEntry, 0, initCap)
	cdOffsets := make([]uint32, 0, initCap)
	arenaEst := min(max(len(cdBuf)-estEntries*zipCDHeaderLen, 256), 16<<20)
	arenaBuf := make([]byte, 0, arenaEst)
	slotCap := fastZipNextPow2(max(initCap*2, 16))
	slots := make([]uint32, slotCap)
	slotMask := uint32(slotCap - 1)
	var cleanScratch []byte
	pos := 0
	recordCount := uint64(0)
	for pos < len(cdBuf) {
		if recordCount&4095 == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if len(cdBuf)-pos < zipCDHeaderLen {
			return nil, zip.ErrFormat
		}
		if binary.LittleEndian.Uint32(cdBuf[pos:pos+4]) != zipSigCD {
			return nil, zip.ErrFormat
		}
		creatorVer := binary.LittleEndian.Uint16(cdBuf[pos+4 : pos+6])
		flags := binary.LittleEndian.Uint16(cdBuf[pos+8 : pos+10])
		method := binary.LittleEndian.Uint16(cdBuf[pos+10 : pos+12])
		crc := binary.LittleEndian.Uint32(cdBuf[pos+16 : pos+20])
		compSize := uint64(binary.LittleEndian.Uint32(cdBuf[pos+20 : pos+24]))
		uncompSize := uint64(binary.LittleEndian.Uint32(cdBuf[pos+24 : pos+28]))
		nameLen := int(binary.LittleEndian.Uint16(cdBuf[pos+28 : pos+30]))
		extraLen := int(binary.LittleEndian.Uint16(cdBuf[pos+30 : pos+32]))
		commentLen := int(binary.LittleEndian.Uint16(cdBuf[pos+32 : pos+34]))
		extAttrs := binary.LittleEndian.Uint32(cdBuf[pos+38 : pos+42])
		lfhOffset := int64(binary.LittleEndian.Uint32(cdBuf[pos+42 : pos+46]))
		entryTotal := zipCDHeaderLen + nameLen + extraLen + commentLen
		if entryTotal > len(cdBuf)-pos {
			return nil, zip.ErrFormat
		}
		rawName := cdBuf[pos+zipCDHeaderLen : pos+zipCDHeaderLen+nameLen]
		extra := cdBuf[pos+zipCDHeaderLen+nameLen : pos+zipCDHeaderLen+nameLen+extraLen]
		cdPos := uint32(pos)
		pos += entryTotal
		recordCount++
		if uncompSize == zipUint32Max || compSize == zipUint32Max || lfhOffset == int64(zipUint32Max) {
			var ok bool
			uncompSize, compSize, lfhOffset, ok = parseFastZip64Extra(extra, uncompSize, compSize, lfhOffset)
			if !ok {
				return nil, zip.ErrFormat
			}
		}
		if isFastZipDirRecord(rawName, creatorVer, extAttrs) {
			continue
		}
		var cleanName []byte
		if isCleanValidPackagePathBytes(rawName) {
			cleanName = rawName
		} else {
			cleanScratch = cleanPackagePathBytes(cleanScratch[:0], rawName)
			if !validPackagePathBytes(cleanScratch) {
				return nil, fmt.Errorf("invalid package path: %q", string(rawName))
			}
			cleanName = cleanScratch
		}
		if len(cleanName) > math.MaxUint32-len(arenaBuf) {
			return nil, zip.ErrFormat
		}
		h := maphash.Bytes(seed, cleanName)
		if (len(entries)+1)*2 > len(slots) {
			slots, slotMask = growFastZipSlots(entries, len(slots)*2)
		}
		idx := uint32(h) & slotMask
		for {
			cur := slots[idx]
			if cur == 0 {
				break
			}
			prev := entries[cur-1]
			if prev.hash == h && int(prev.nameLen) == len(cleanName) && bytes.Equal(arenaBuf[prev.nameOff:prev.nameOff+prev.nameLen], cleanName) {
				prevPos := int(cdOffsets[cur-1])
				prevNameLen := int(binary.LittleEndian.Uint16(cdBuf[prevPos+28 : prevPos+30]))
				prevRaw := string(cdBuf[prevPos+zipCDHeaderLen : prevPos+zipCDHeaderLen+prevNameLen])
				return nil, fmt.Errorf("ambiguous package paths: %q and %q", prevRaw, string(rawName))
			}
			idx = (idx + 1) & slotMask
		}
		nameOff := uint32(len(arenaBuf))
		arenaBuf = append(arenaBuf, cleanName...)
		entryIdx := uint32(len(entries))
		entries = append(entries, fastZipEntry{
			nameOff:    nameOff,
			nameLen:    uint32(len(cleanName)),
			method:     method,
			flags:      flags,
			crc32:      crc,
			compSize:   compSize,
			uncompSize: uncompSize,
			lfhOffset:  lfhOffset,
			hash:       h,
		})
		cdOffsets = append(cdOffsets, cdPos)
		slots[idx] = entryIdx + 1
	}
	if dirEnd.dirRecords != 0 && uint64(zipUint16Max) != dirEnd.dirRecords && !dirEnd.zip64 && recordCount&0xFFFF != dirEnd.dirRecords&0xFFFF {
		return nil, zip.ErrFormat
	}
	if dirEnd.zip64 && recordCount != dirEnd.dirRecords {
		return nil, zip.ErrFormat
	}
	var nameArena string
	if len(arenaBuf) > 0 {
		nameArena = unsafe.String(unsafe.SliceData(arenaBuf), len(arenaBuf))
	}
	return &fastZipReader{
		r:           r,
		size:        size,
		baseOffset:  baseOffset,
		comment:     dirEnd.comment,
		seed:        seed,
		nameArena:   nameArena,
		entries:     entries,
		dataOffsets: make([]atomic.Int64, len(entries)),
		slots:       slots,
		slotMask:    slotMask,
	}, nil
}

// fileCount 返回归档内非目录文件条目总数
// 返回: int 文件总数
func (r *fastZipReader) fileCount() int {
	if r == nil {
		return 0
	}
	return len(r.entries)
}

// entry 返回指定下标处的值类型条目元数据
// 入参: idx 条目下标
// 返回: fastZipEntry 条目元数据
func (r *fastZipReader) entry(idx int) fastZipEntry {
	return r.entries[idx]
}

// name 返回指定下标条目的规范化路径，直接切片只读nameArena零堆分配
// 入参: idx 条目下标
// 返回: string 规范化包内路径
func (r *fastZipReader) name(idx int) string {
	e := r.entries[idx]
	return r.nameArena[e.nameOff : e.nameOff+e.nameLen]
}

// lookup 按精确规范化路径在开放地址哈希表中常数时间查找条目下标
// 入参: clean 规范化包内路径
// 返回: int 条目下标, bool 是否命中
func (r *fastZipReader) lookup(clean string) (int, bool) {
	if r == nil || len(r.entries) == 0 || len(clean) == 0 {
		return -1, false
	}
	h := maphash.String(r.seed, clean)
	idx := uint32(h) & r.slotMask
	for {
		cur := r.slots[idx]
		if cur == 0 {
			return -1, false
		}
		e := r.entries[cur-1]
		if e.hash == h && int(e.nameLen) == len(clean) && r.nameArena[e.nameOff:e.nameOff+e.nameLen] == clean {
			return int(cur - 1), true
		}
		idx = (idx + 1) & r.slotMask
	}
}

// lookupLower 按小写路径惰性构建并查询忽略大小写索引，多条目冲突时返回ambiguous为真
// 入参: lower 已转小写的规范化路径
// 返回: int 唯一命中条目下标, bool 是否存在多个同名歧义, bool 是否命中
func (r *fastZipReader) lookupLower(lower string) (int, bool, bool) {
	if r == nil || len(r.entries) == 0 || len(lower) == 0 {
		return -1, false, false
	}
	r.ensureLowerIndex()
	h := maphash.String(r.seed, lower)
	idx := uint32(h) & r.lowerMask
	for {
		cur := r.lowerSlots[idx]
		if cur == 0 {
			return -1, false, false
		}
		entIdx := cur & 0x7FFFFFFF
		isAmb := cur&0x80000000 != 0
		off := r.lowerOffs[entIdx-1]
		ln := r.lowerLens[entIdx-1]
		if int(ln) == len(lower) && r.lowerArena[off:off+ln] == lower {
			if isAmb {
				return -1, true, true
			}
			return int(entIdx - 1), false, true
		}
		idx = (idx + 1) & r.lowerMask
	}
}

// ensureLowerIndex 线程安全按需构建全包小写路径开放地址索引
func (r *fastZipReader) ensureLowerIndex() {
	r.lowerOnce.Do(func() {
		n := len(r.entries)
		if n == 0 {
			return
		}
		slotCap := fastZipNextPow2(max(n*2, 16))
		slots := make([]uint32, slotCap)
		mask := uint32(slotCap - 1)
		offs := make([]uint32, n)
		lens := make([]uint32, n)
		arena := make([]byte, 0, len(r.nameArena))
		var lowerScratch []byte
		for i := range n {
			name := r.name(i)
			lowerScratch = appendFastZipLowerString(lowerScratch[:0], name)
			h := maphash.Bytes(r.seed, lowerScratch)
			slotIdx := uint32(h) & mask
			placed := false
			for {
				cur := slots[slotIdx]
				if cur == 0 {
					break
				}
				entIdx := cur & 0x7FFFFFFF
				po := offs[entIdx-1]
				pl := lens[entIdx-1]
				if int(pl) == len(lowerScratch) && bytes.Equal(arena[po:po+pl], lowerScratch) {
					slots[slotIdx] = cur | 0x80000000
					placed = true
					break
				}
				slotIdx = (slotIdx + 1) & mask
			}
			if !placed {
				offs[i] = uint32(len(arena))
				lens[i] = uint32(len(lowerScratch))
				arena = append(arena, lowerScratch...)
				slots[slotIdx] = uint32(i + 1)
			}
		}
		if len(arena) > 0 {
			r.lowerArena = unsafe.String(unsafe.SliceData(arena), len(arena))
		}
		r.lowerOffs = offs
		r.lowerLens = lens
		r.lowerSlots = slots
		r.lowerMask = mask
	})
}

// dataOffset 惰性读取30字节LFH本地文件头并并发安全缓存真实数据体起始偏移
// 入参: idx 条目下标
// 返回: int64 真实数据起始偏移, error 读取或格式错误
func (r *fastZipReader) dataOffset(idx int) (int64, error) {
	if r == nil || idx < 0 || idx >= len(r.entries) {
		return 0, zip.ErrFormat
	}
	if cached := r.dataOffsets[idx].Load(); cached > 0 {
		return cached - 1, nil
	}
	e := r.entries[idx]
	if e.lfhOffset < 0 || r.baseOffset < 0 || e.lfhOffset > r.size-r.baseOffset {
		return 0, zip.ErrFormat
	}
	lfhPos := e.lfhOffset + r.baseOffset
	if lfhPos > r.size-zipLFHHeaderLen {
		return 0, zip.ErrFormat
	}
	var hdr [zipLFHHeaderLen]byte
	if _, err := readFullAt(r.r, hdr[:], lfhPos); err != nil {
		return 0, err
	}
	if binary.LittleEndian.Uint32(hdr[0:4]) != zipSigLFH {
		return 0, zip.ErrFormat
	}
	nameLen := int64(binary.LittleEndian.Uint16(hdr[26:28]))
	extraLen := int64(binary.LittleEndian.Uint16(hdr[28:30]))
	headerTail := nameLen + extraLen
	if headerTail > r.size-lfhPos-zipLFHHeaderLen {
		return 0, zip.ErrFormat
	}
	dataOff := lfhPos + zipLFHHeaderLen + headerTail
	if uint64(r.size-dataOff) < e.compSize {
		return 0, zip.ErrFormat
	}
	if dataOff < math.MaxInt64 {
		r.dataOffsets[idx].Store(dataOff + 1)
	}
	return dataOff, nil
}

// openRaw 返回条目压缩数据体的零拷贝区间读取器
// 入参: idx 条目下标
// 返回: io.Reader 压缩数据流, error 读取或格式错误
func (r *fastZipReader) openRaw(idx int) (io.Reader, error) {
	off, err := r.dataOffset(idx)
	if err != nil {
		return nil, err
	}
	e := r.entries[idx]
	return io.NewSectionReader(r.r, off, int64(e.compSize)), nil
}

// readCompressedAt 将指定条目指定偏移处的原始压缩数据读入目标缓冲，绕过SectionReader分配
// 入参: idx 条目下标, dst 目标缓冲, relOff 条目内压缩数据偏移
// 返回: int 读取字节数, error 读取错误
func (r *fastZipReader) readCompressedAt(idx int, dst []byte, relOff int64) (int, error) {
	off, err := r.dataOffset(idx)
	if err != nil {
		return 0, err
	}
	e := r.entries[idx]
	compLen := int64(e.compSize)
	if relOff < 0 || relOff >= compLen {
		return 0, io.EOF
	}
	rem := compLen - relOff
	if int64(len(dst)) > rem {
		n, rerr := r.r.ReadAt(dst[:rem], off+relOff)
		if rerr == nil {
			rerr = io.EOF
		}
		return n, rerr
	}
	return r.r.ReadAt(dst, off+relOff)
}

// open 打开条目解压流并严格校验CRC32与长度，Store直通读取，Deflate复用gfxgo池化解压器
// 入参: idx 条目下标
// 返回: io.ReadCloser 解压流, error 打开或方法不支持错误
func (r *fastZipReader) open(idx int) (io.ReadCloser, error) {
	off, err := r.dataOffset(idx)
	if err != nil {
		return nil, err
	}
	e := r.entries[idx]
	raw := io.NewSectionReader(r.r, off, int64(e.compSize))
	switch e.method {
	case zip.Store:
		return &fastZipChecksumReader{src: raw, wantCRC: e.crc32, wantSize: e.uncompSize}, nil
	case zip.Deflate:
		fr := gfxgo.AcquireFlateReader(raw)
		return &fastZipChecksumReader{src: fr, flate: fr, wantCRC: e.crc32, wantSize: e.uncompSize}, nil
	default:
		return nil, zip.ErrAlgorithm
	}
}

// stdZipReader 并发安全按需惰性物化标准archive/zip.Reader，仅供编辑、签章与加密冷路径使用
// 返回: *zip.Reader 标准ZIP阅读器, error 打开错误
func (r *fastZipReader) stdZipReader() (*zip.Reader, error) {
	if r == nil {
		return nil, zip.ErrFormat
	}
	r.stdOnce.Do(func() {
		zr, err := zip.NewReader(r.r, r.size)
		if err != nil {
			r.stdErr = err
			return
		}
		registerFastZipDecompressor(zr)
		r.stdZip = zr
	})
	return r.stdZip, r.stdErr
}

// Read 读取解压数据并累加CRC32校验，EOF时核对解压长度与校验值
// 入参: p 目标缓冲
// 返回: int 读取字节数, error 读取或校验错误
func (c *fastZipChecksumReader) Read(p []byte) (int, error) {
	if c.closed {
		return 0, io.EOF
	}
	n, err := c.src.Read(p)
	if n > 0 {
		c.gotCRC = crc32.Update(c.gotCRC, crc32.IEEETable, p[:n])
		c.gotSize += uint64(n)
	}
	if err == io.EOF {
		if c.gotSize != c.wantSize || c.gotCRC != c.wantCRC {
			return n, zip.ErrChecksum
		}
	}
	return n, err
}

// Close 关闭解压流并将池化Flate解压器归还全局池
// 返回: error 关闭错误
func (c *fastZipChecksumReader) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	if c.flate != nil {
		gfxgo.ReleaseFlateReader(c.flate)
		c.flate = nil
	}
	c.src = nil
	return nil
}

// readFastZipDirectoryEnd 反向扫描EOCD并按需解析ZIP64 Locator与ZIP64 EOCD Record
// 入参: r 随机读取源, size 归档总字节数
// 返回: fastZipDirectoryEnd 目录尾元数据, int64 目录尾在归档中的起始偏移, error 格式或读取错误
func readFastZipDirectoryEnd(r io.ReaderAt, size int64) (fastZipDirectoryEnd, int64, error) {
	var buf []byte
	var bufStart int64
	var eocdIdx int
	found := false
	for _, winLen := range [2]int64{1024, zipEOCDMaxComment + zipEOCDMinLen} {
		readLen := min(size, winLen)
		bufStart = size - readLen
		buf = make([]byte, int(readLen))
		if _, err := readFullAt(r, buf, bufStart); err != nil {
			return fastZipDirectoryEnd{}, 0, err
		}
		idx, exact := findFastZipEOCD(buf)
		if exact {
			eocdIdx = idx
			found = true
			break
		}
		if readLen == size || winLen == zipEOCDMaxComment+zipEOCDMinLen {
			if idx >= 0 {
				eocdIdx = idx
				found = true
			}
			break
		}
	}
	if !found {
		return fastZipDirectoryEnd{}, 0, zip.ErrFormat
	}
	b := buf[eocdIdx:]
	diskNum := uint32(binary.LittleEndian.Uint16(b[4:6]))
	cdDisk := uint32(binary.LittleEndian.Uint16(b[6:8]))
	diskRecs := uint64(binary.LittleEndian.Uint16(b[8:10]))
	totalRecs := uint64(binary.LittleEndian.Uint16(b[10:12]))
	cdSize := int64(binary.LittleEndian.Uint32(b[12:16]))
	cdOffset := int64(binary.LittleEndian.Uint32(b[16:20]))
	commentLen := int(binary.LittleEndian.Uint16(b[20:22]))
	comment := ""
	if commentLen > 0 && zipEOCDMinLen+commentLen <= len(b) {
		comment = string(b[zipEOCDMinLen : zipEOCDMinLen+commentLen])
	}
	eocdOff := bufStart + int64(eocdIdx)
	d := fastZipDirectoryEnd{
		dirRecords: totalRecs,
		dirSize:    cdSize,
		dirOffset:  cdOffset,
		comment:    comment,
	}
	needZIP64 := diskRecs == zipUint16Max || totalRecs == zipUint16Max || cdSize == int64(zipUint32Max) || cdOffset == int64(zipUint32Max) || diskNum == zipUint16Max || cdDisk == zipUint16Max
	if eocdOff >= zip64LocLen {
		z64Off, hasLoc, err := findFastZip64EndOffset(r, eocdOff)
		if err != nil {
			return fastZipDirectoryEnd{}, 0, err
		}
		if hasLoc {
			if err := readFastZip64DirectoryEnd(r, size, z64Off, &d); err != nil {
				if needZIP64 {
					return fastZipDirectoryEnd{}, 0, err
				}
			} else {
				return d, z64Off, nil
			}
		} else if needZIP64 {
			return fastZipDirectoryEnd{}, 0, zip.ErrFormat
		}
	} else if needZIP64 {
		return fastZipDirectoryEnd{}, 0, zip.ErrFormat
	}
	return d, eocdOff, nil
}

// findFastZipEOCD 在尾部缓冲中反向定位合法EOCD记录下标，精确匹配直达末尾时返回exact为真
// 入参: buf 归档尾部缓冲
// 返回: int EOCD偏移，未找到时返回-1, bool 是否精确匹配至缓冲末尾
func findFastZipEOCD(buf []byte) (int, bool) {
	fallback := -1
	for i := len(buf) - zipEOCDMinLen; i >= 0; i-- {
		if buf[i] == 'P' && buf[i+1] == 'K' && buf[i+2] == 0x05 && buf[i+3] == 0x06 {
			commentLen := int(binary.LittleEndian.Uint16(buf[i+20 : i+22]))
			commentEnd := i + zipEOCDMinLen + commentLen
			if commentEnd == len(buf) {
				return i, true
			}
			if fallback < 0 && commentEnd < len(buf) {
				fallback = i
			}
		}
	}
	return fallback, false
}

// findFastZip64EndOffset 读取并校验紧邻EOCD前方的20字节ZIP64 Locator记录
// 入参: r 随机读取源, eocdOff EOCD偏移
// 返回: int64 ZIP64 EOCD偏移, bool 是否存在有效Locator, error 读取错误
func findFastZip64EndOffset(r io.ReaderAt, eocdOff int64) (int64, bool, error) {
	var loc [zip64LocLen]byte
	if _, err := readFullAt(r, loc[:], eocdOff-zip64LocLen); err != nil {
		return 0, false, err
	}
	if binary.LittleEndian.Uint32(loc[0:4]) != zipSigZIP64Loc {
		return 0, false, nil
	}
	off := binary.LittleEndian.Uint64(loc[8:16])
	if off > math.MaxInt64 {
		return 0, false, zip.ErrFormat
	}
	return int64(off), true, nil
}

// readFastZip64DirectoryEnd 解析56字节ZIP64 EOCD Record并覆盖目录记录数、大小与偏移
// 入参: r 随机读取源, size 归档总长度, off ZIP64 EOCD偏移, d 输出目录尾元数据
// 返回: error 读取或格式错误
func readFastZip64DirectoryEnd(r io.ReaderAt, size, off int64, d *fastZipDirectoryEnd) error {
	if off < 0 || size < zip64EOCDMin || off > size-zip64EOCDMin {
		return zip.ErrFormat
	}
	var rec [zip64EOCDMin]byte
	if _, err := readFullAt(r, rec[:], off); err != nil {
		return err
	}
	if binary.LittleEndian.Uint32(rec[0:4]) != zipSigZIP64EOCD {
		return zip.ErrFormat
	}
	totalRecs := binary.LittleEndian.Uint64(rec[32:40])
	cdSize := binary.LittleEndian.Uint64(rec[40:48])
	cdOffset := binary.LittleEndian.Uint64(rec[48:56])
	if cdSize > math.MaxInt64 || cdOffset > math.MaxInt64 {
		return zip.ErrFormat
	}
	d.dirRecords = totalRecs
	d.dirSize = int64(cdSize)
	d.dirOffset = int64(cdOffset)
	d.zip64 = true
	return nil
}

// parseFastZip64Extra 按APPNOTE顺序从中央目录扩展字段提取ZIP64未压缩大小、压缩大小与LFH偏移
// 入参: extra 扩展字段字节, uncomp 当前未压缩大小, comp 当前压缩大小, lfhOff 当前LFH偏移
// 返回: uint64 真实未压缩大小, uint64 真实压缩大小, int64 真实LFH偏移, bool 是否解析成功
func parseFastZip64Extra(extra []byte, uncomp, comp uint64, lfhOff int64) (uint64, uint64, int64, bool) {
	pos := 0
	for pos+4 <= len(extra) {
		tag := binary.LittleEndian.Uint16(extra[pos : pos+2])
		sz := int(binary.LittleEndian.Uint16(extra[pos+2 : pos+4]))
		pos += 4
		if pos+sz > len(extra) {
			return 0, 0, 0, false
		}
		if tag == zipExtraIDZIP64 {
			field := extra[pos : pos+sz]
			fp := 0
			if uncomp == zipUint32Max {
				if fp+8 > len(field) {
					return 0, 0, 0, false
				}
				uncomp = binary.LittleEndian.Uint64(field[fp : fp+8])
				fp += 8
			}
			if comp == zipUint32Max {
				if fp+8 > len(field) {
					return 0, 0, 0, false
				}
				comp = binary.LittleEndian.Uint64(field[fp : fp+8])
				fp += 8
			}
			if lfhOff == int64(zipUint32Max) {
				if fp+8 > len(field) {
					return 0, 0, 0, false
				}
				v := binary.LittleEndian.Uint64(field[fp : fp+8])
				if v > math.MaxInt64 {
					return 0, 0, 0, false
				}
				lfhOff = int64(v)
			}
			return uncomp, comp, lfhOff, true
		}
		pos += sz
	}
	return 0, 0, 0, false
}

// isFastZipDirRecord 零分配判断中央目录条目是否为目录，与archive/zip.FileHeader.Mode语义等价
// 入参: rawName 原始条目名, creatorVer 创建系统版本, extAttrs 外部文件属性
// 返回: bool 是否为目录条目
func isFastZipDirRecord(rawName []byte, creatorVer uint16, extAttrs uint32) bool {
	if len(rawName) > 0 && (rawName[len(rawName)-1] == '/' || rawName[len(rawName)-1] == '\\') {
		return true
	}
	if extAttrs == 0 {
		return false
	}
	switch creatorVer >> 8 {
	case zipCreatorUnix, zipCreatorMacOS:
		return (extAttrs>>16)&0xF000 == 0x4000
	case zipCreatorNTFS, zipCreatorVFAT, zipCreatorFAT:
		return extAttrs&0x10 != 0
	default:
		return false
	}
}

// isCleanValidPackagePathBytes 单遍零分配判断原始路径字节是否已规范化且位于包内
// 入参: name 原始路径字节
// 返回: bool 是否无需规范化且合法
func isCleanValidPackagePathBytes(name []byte) bool {
	n := len(name)
	if n == 0 || name[0] == '/' || name[n-1] == '/' {
		return false
	}
	segStart := true
	for i := range n {
		b := name[i]
		if b == '\\' || b == ':' || b == 0 {
			return false
		}
		if b == '/' {
			if segStart {
				return false
			}
			segStart = true
			continue
		}
		if segStart && b == '.' {
			if i+1 == n || name[i+1] == '/' {
				return false
			}
			if name[i+1] == '.' && (i+2 == n || name[i+2] == '/') {
				return false
			}
		}
		segStart = false
	}
	return true
}

// cleanPackagePathBytes 将含反斜杠、前导斜杠或相对段的路径规范化并写入复用缓冲
// 入参: dst 复用目标缓冲, raw 原始路径字节
// 返回: []byte 规范化路径字节
func cleanPackagePathBytes(dst, raw []byte) []byte {
	tmp := append(dst[:0], raw...)
	for i, b := range tmp {
		if b == '\\' {
			tmp[i] = '/'
		}
	}
	start := 0
	for start < len(tmp) && tmp[start] == '/' {
		start++
	}
	cleaned := path.Clean(string(tmp[start:]))
	return append(dst[:0], cleaned...)
}

// validPackagePathBytes 校验规范化路径是否安全落在包根内部
// 入参: name 规范化路径字节
// 返回: bool 是否安全有效
func validPackagePathBytes(name []byte) bool {
	if len(name) == 0 {
		return false
	}
	if len(name) == 1 && name[0] == '.' {
		return false
	}
	if len(name) == 2 && name[0] == '.' && name[1] == '.' {
		return false
	}
	if name[0] == '/' {
		return false
	}
	if len(name) >= 3 && name[0] == '.' && name[1] == '.' && name[2] == '/' {
		return false
	}
	for _, b := range name {
		if b == ':' || b == 0 {
			return false
		}
	}
	return true
}

// growFastZipSlots 扩容开放地址哈希槽数组并重新散列全部已登记条目
// 入参: entries 已登记条目切片, newCap 新槽容量(2的幂)
// 返回: []uint32 新哈希槽切片, uint32 槽掩码
func growFastZipSlots(entries []fastZipEntry, newCap int) ([]uint32, uint32) {
	slots := make([]uint32, newCap)
	mask := uint32(newCap - 1)
	for i := range entries {
		idx := uint32(entries[i].hash) & mask
		for slots[idx] != 0 {
			idx = (idx + 1) & mask
		}
		slots[idx] = uint32(i + 1)
	}
	return slots, mask
}

// readFullAt 从随机读取源完整读取len(buf)字节，容忍单次短读与末尾EOF同时返回完整数据
// 入参: r 随机读取源, buf 目标缓冲, off 起始偏移
// 返回: int 读取字节数, error 读取错误
func readFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.ReadAt(buf[total:], off+int64(total))
		total += n
		if total == len(buf) {
			return total, nil
		}
		if err != nil {
			if err == io.EOF {
				return total, io.ErrUnexpectedEOF
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

// fastZipNextPow2 返回不小于n的最小2的幂
// 入参: n 最小需求值
// 返回: int 2的幂容量
func fastZipNextPow2(n int) int {
	if n <= 16 {
		return 16
	}
	p := 16
	for p < n && p < 1<<30 {
		p <<= 1
	}
	return p
}

// appendFastZipLowerString 将字符串转为小写并追加至dst，纯ASCII走零分配快路
// 入参: dst 目标缓冲, s 输入字符串
// 返回: []byte 小写字节切片
func appendFastZipLowerString(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if c >= 0x80 {
			return append(dst[:0], strings.ToLower(s)...)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}
