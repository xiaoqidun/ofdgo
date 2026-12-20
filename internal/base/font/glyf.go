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
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/go-text/typesetting/font/cff"
	"github.com/go-text/typesetting/font/opentype"
)

// TrueType复合字形展开的最大嵌套深度和分量访问次数
const (
	maxTTCompositeDepth = 32
	maxTTCompositeSteps = 4096
)

// ttGlyphScratchPool 复用TrueType简单字形解析临时缓冲
var ttGlyphScratchPool = sync.Pool{
	New: func() any {
		return &ttGlyphScratch{
			ends:   make([]uint16, 0, 16),
			flags:  make([]byte, 0, 128),
			points: make([]ttPoint, 0, 128),
		}
	},
}

// ttEmptyGlyphData 为空TrueType字形提供只读零值头缓冲，避免空字形堆分配
var ttEmptyGlyphData [12]byte

// Outliner 缓存字体程序并提取独立字形轮廓
type Outliner struct {
	Font     *SFNT
	cffOnce  sync.Once
	cff      *cff.CFF
	cffErr   error
	once     sync.Once
	program  *ttInterpreter
	err      error
	mu       sync.Mutex
	warnings map[uint16]error
}

// ttCompositeWalk 使用固定栈数组记录TrueType复合字形递归展开时的环检测与预算状态，避免每个简单字形分配map
type ttCompositeWalk struct {
	stack [maxTTCompositeDepth + 2]uint16
	depth int
	steps int
}

// ttGlyphScratch 池化简单字形解码期间复用的临时切片，消除每字形3次堆分配
type ttGlyphScratch struct {
	ends   []uint16
	flags  []byte
	points []ttPoint
}

// ttGlyph 保存字形轮廓及四个度量虚拟点
type ttGlyph struct {
	points  []ttPoint
	ends    []uint16
	metrics *[4]ttPoint
	warning error
}

// contains 判断指定字形编号是否已在当前递归调用链中
// 入参: id 字形编号
// 返回: bool 是否构成环引用
func (w *ttCompositeWalk) contains(id uint16) bool {
	for i := range w.depth {
		if w.stack[i] == id {
			return true
		}
	}
	return false
}

// ttRecoverableHint 判断栈参数、区点轮廓及函数引用或控制流错误是否允许保留执行前轮廓
// 入参: err 指令错误
// 返回: bool 是否可恢复
func ttRecoverableHint(err error) bool {
	return errors.Is(err, errTTStackUnderflow) || errors.Is(err, errTTInvalidReference) || errors.Is(err, errTTInvalidControlFlow)
}

// trueTypeGlyphData 按loca索引读取字形，拒绝倒序或越界的数据范围
// 入参: tables 字体表, id 字形编号
// 返回: []byte 字形数据, error 索引错误
func trueTypeGlyphData(tables map[string][]byte, id uint16) ([]byte, error) {
	head, loca, glyf := tables["head"], tables["loca"], tables["glyf"]
	if len(head) < 52 {
		return nil, fmt.Errorf("truncated TrueType head")
	}
	var start, end uint64
	switch binary.BigEndian.Uint16(head[50:]) {
	case 0:
		offset := int(id) * 2
		if offset+4 > len(loca) {
			return nil, fmt.Errorf("truncated TrueType loca")
		}
		start, end = uint64(binary.BigEndian.Uint16(loca[offset:]))*2, uint64(binary.BigEndian.Uint16(loca[offset+2:]))*2
	case 1:
		offset := int(id) * 4
		if offset+8 > len(loca) {
			return nil, fmt.Errorf("truncated TrueType loca")
		}
		start, end = uint64(binary.BigEndian.Uint32(loca[offset:])), uint64(binary.BigEndian.Uint32(loca[offset+4:]))
	default:
		return nil, fmt.Errorf("invalid TrueType loca format")
	}
	if start > end || end > uint64(len(glyf)) {
		return nil, fmt.Errorf("invalid TrueType glyph %d range", id)
	}
	return glyf[start:end], nil
}

// readTTSimpleInto 读取简单字形的重复标志、差分坐标和字节码，优先复用池化切片缓冲
// 入参: data 字形数据, count 轮廓数, scratch 可选复用临时缓冲
// 返回: ttGlyph 字形轮廓, []byte 字节码, error 数据错误
func readTTSimpleInto(data []byte, count int, scratch *ttGlyphScratch) (ttGlyph, []byte, error) {
	var result ttGlyph
	if count == 0 && len(data) == 10 {
		return result, nil, nil
	}
	if len(data) < 12+2*count {
		return result, nil, fmt.Errorf("truncated TrueType contour endpoints")
	}
	pos := 10
	var ends []uint16
	if scratch != nil {
		if cap(scratch.ends) < count {
			scratch.ends = make([]uint16, 0, count)
		}
		ends = scratch.ends[:0]
	} else if count > 0 {
		ends = make([]uint16, 0, count)
	}
	for i := 0; i < count; i++ {
		end := binary.BigEndian.Uint16(data[pos:])
		pos += 2
		if i > 0 && end <= ends[i-1] {
			return result, nil, fmt.Errorf("unordered TrueType contour endpoints")
		}
		ends = append(ends, end)
	}
	result.ends = ends
	length := int(binary.BigEndian.Uint16(data[pos:]))
	pos += 2
	if length > len(data)-pos {
		return result, nil, fmt.Errorf("truncated TrueType glyph instructions")
	}
	program := data[pos : pos+length]
	pos += length
	points := 0
	if count > 0 {
		points = int(result.ends[count-1]) + 1
	}
	var flags []byte
	if scratch != nil {
		if cap(scratch.flags) < points {
			scratch.flags = make([]byte, 0, points)
		}
		flags = scratch.flags[:0]
	} else {
		flags = make([]byte, 0, points)
	}
	for len(flags) < points {
		if pos >= len(data) {
			return result, nil, fmt.Errorf("truncated TrueType point flags")
		}
		flag := data[pos]
		pos++
		repeat := 1
		if flag&8 != 0 {
			if pos >= len(data) {
				return result, nil, fmt.Errorf("truncated TrueType flag repeat")
			}
			repeat += int(data[pos])
			pos++
		}
		if repeat > points-len(flags) {
			return result, nil, fmt.Errorf("excessive TrueType flag repeat")
		}
		for i := 0; i < repeat; i++ {
			flags = append(flags, flag)
		}
	}
	if scratch != nil {
		scratch.flags = flags
	}
	needPoints := points + 4
	if scratch != nil {
		if cap(scratch.points) < needPoints {
			scratch.points = make([]ttPoint, points, needPoints)
		} else {
			scratch.points = scratch.points[:points]
			clear(scratch.points)
		}
		result.points = scratch.points
	} else {
		result.points = make([]ttPoint, points, needPoints)
	}
	for axis := 0; axis < 2; axis++ {
		coordinate := int32(0)
		short, same := byte(2<<axis), byte(16<<axis)
		for i, flag := range flags {
			if flag&short != 0 {
				if pos >= len(data) {
					return result, nil, fmt.Errorf("truncated TrueType short coordinate")
				}
				delta := int32(data[pos])
				pos++
				if flag&same == 0 {
					delta = -delta
				}
				coordinate += delta
			} else if flag&same == 0 {
				if len(data)-pos < 2 {
					return result, nil, fmt.Errorf("truncated TrueType coordinate")
				}
				coordinate += int32(int16(binary.BigEndian.Uint16(data[pos:])))
				pos += 2
			}
			p := &result.points[i]
			p.on = flag&1 != 0
			if axis == 0 {
				p.x, p.ox = coordinate*64, coordinate*64
			} else {
				p.y, p.oy = coordinate*64, coordinate*64
			}
		}
	}
	return result, program, nil
}

// ttOutlineOnly 识别已剥离提示表但仍引用字体函数或控制值的子集字形，使用设计轮廓
// 入参: tables 字体表, code 字形程序
// 返回: bool 是否只提取轮廓, error 字节码错误
func ttOutlineOnly(tables map[string][]byte, code []byte) (bool, error) {
	if len(tables["fpgm"])+len(tables["prep"])+len(tables["cvt "]) != 0 {
		return false, nil
	}
	for pc := 0; pc < len(code); {
		op := code[pc]
		if op == 0x2a || op == 0x2b || op == 0x3e || op == 0x3f || op == 0x44 || op == 0x45 || op == 0x70 || op >= 0x73 && op <= 0x75 || op >= 0xe0 {
			return true, nil
		}
		var err error
		pc, err = ttInstructionEnd(code, pc)
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// EmptyGlyph 快速判定TrueType字形是否为空轮廓，非空或CFF字形返回false由轮廓求精确包围盒
// 入参: glyph 字形编号
// 返回: bool 是否确定为空字形, error 索引或头错误
func (f *Outliner) EmptyGlyph(glyph uint16) (bool, error) {
	if f == nil || f.Font == nil || !f.Font.IsTrueType {
		return false, nil
	}
	start, end, err := f.Font.trueTypeGlyphRange(glyph)
	if err != nil {
		return false, err
	}
	if start == end {
		return true, nil
	}
	if end-start < 10 {
		return false, fmt.Errorf("truncated TrueType glyph header")
	}
	var hdr [10]byte
	if !f.Font.trueTypeGlyphHeader(glyph, start, end, &hdr) {
		return false, fmt.Errorf("truncated TrueType glyph header")
	}
	return int16(binary.BigEndian.Uint16(hdr[0:2])) == 0, nil
}

// FastGlyphBounds 直接从TrueType glyf十字节头读取未缩放设计边界，零map查表且零临时分配，空字形返回empty为真
// 入参: glyph 字形编号
// 返回: int16 最小横坐标, int16 最小纵坐标, int16 最大横坐标, int16 最大纵坐标, bool 是否为空字形, bool 是否成功获取
func (f *Outliner) FastGlyphBounds(glyph uint16) (int16, int16, int16, int16, bool, bool) {
	if f == nil || f.Font == nil || !f.Font.IsTrueType {
		return 0, 0, 0, 0, false, false
	}
	start, end, err := f.Font.trueTypeGlyphRange(glyph)
	if err != nil {
		return 0, 0, 0, 0, false, false
	}
	if start == end {
		return 0, 0, 0, 0, true, true
	}
	if end-start < 10 {
		return 0, 0, 0, 0, false, false
	}
	var hdr [10]byte
	if !f.Font.trueTypeGlyphHeader(glyph, start, end, &hdr) {
		return 0, 0, 0, 0, false, false
	}
	if int16(binary.BigEndian.Uint16(hdr[0:2])) == 0 {
		return 0, 0, 0, 0, true, true
	}
	xMin := int16(binary.BigEndian.Uint16(hdr[2:4]))
	yMin := int16(binary.BigEndian.Uint16(hdr[4:6]))
	xMax := int16(binary.BigEndian.Uint16(hdr[6:8]))
	yMax := int16(binary.BigEndian.Uint16(hdr[8:10]))
	if xMin >= xMax || yMin >= yMax {
		return 0, 0, 0, 0, false, false
	}
	return xMin, yMin, xMax, yMax, false, true
}

// Path 按字体设计坐标提取闭合轮廓，TrueType保留字形指令处理
// 入参: path 路径接收器, glyph 字形编号, scale 字体单位缩放
// 返回: error 字形解析错误
func (f *Outliner) Path(path glyphPather, glyph uint16, scale float64) error {
	type point struct{ X, Y float64 }
	if !f.Font.IsTrueType {
		f.cffOnce.Do(func() {
			data, err := SanitizeCFF(f.Font.Tables["CFF "])
			if err == nil {
				data, err = NormalizeCFFCharstringsAt(data, f.Font.UnitsPerEm())
			}
			if err != nil {
				f.cffErr = err
				return
			}
			f.cff, f.cffErr = cff.Parse(data)
		})
		if f.cffErr != nil {
			return f.cffErr
		}
		segments, _, err := f.cff.LoadGlyph(glyph)
		if err != nil {
			return err
		}
		open := false
		for _, segment := range segments {
			p := segment.Args
			switch segment.Op {
			case opentype.SegmentOpMoveTo:
				if open {
					path.Close()
				}
				path.MoveTo(float64(p[0].X)*scale, float64(p[0].Y)*scale)
				open = true
			case opentype.SegmentOpLineTo:
				path.LineTo(float64(p[0].X)*scale, float64(p[0].Y)*scale)
			case opentype.SegmentOpCubeTo:
				path.CubeTo(float64(p[0].X)*scale, float64(p[0].Y)*scale, float64(p[1].X)*scale, float64(p[1].Y)*scale, float64(p[2].X)*scale, float64(p[2].Y)*scale)
			default:
				return fmt.Errorf("invalid CFF curve")
			}
		}
		if open {
			path.Close()
		}
		return nil
	}
	scratch := ttGlyphScratchPool.Get().(*ttGlyphScratch)
	defer func() {
		if cap(scratch.ends) <= 512 && cap(scratch.flags) <= 4096 && cap(scratch.points) <= 4096 {
			scratch.ends = scratch.ends[:0]
			scratch.flags = scratch.flags[:0]
			scratch.points = scratch.points[:0]
			ttGlyphScratchPool.Put(scratch)
		}
	}()
	var walk ttCompositeWalk
	contour, err := f.glyphInto(glyph, &walk, 0, scratch)
	if err != nil {
		return err
	}
	points := contour.points
	first := 0
	for _, endpoint := range contour.ends {
		last := int(endpoint)
		if last < first || last >= len(points)-4 {
			return fmt.Errorf("invalid TrueType contour endpoints")
		}
		if last == first {
			first = last + 1
			continue
		}
		coordinate := func(i int) point {
			return point{X: float64(points[i].x) * scale / 64, Y: float64(points[i].y) * scale / 64}
		}
		start, end := coordinate(first), coordinate(last)
		begin, stop := first, last
		if points[first].on {
			begin++
		} else if points[last].on {
			start, stop = end, last-1
		} else {
			start = point{X: (start.X + end.X) / 2, Y: (start.Y + end.Y) / 2}
		}
		path.MoveTo(start.X, start.Y)
		var control point
		pending := false
		for i := begin; i <= stop; i++ {
			p := coordinate(i)
			if points[i].on {
				if pending {
					path.QuadTo(control.X, control.Y, p.X, p.Y)
				} else {
					path.LineTo(p.X, p.Y)
				}
				pending = false
			} else {
				if pending {
					path.QuadTo(control.X, control.Y, (control.X+p.X)/2, (control.Y+p.Y)/2)
				}
				control, pending = p, true
			}
		}
		if pending {
			path.QuadTo(control.X, control.Y, start.X, start.Y)
		}
		path.Close()
		first = last + 1
	}
	return nil
}

// GlyphWarning 返回字形恢复为执行前轮廓的原因
// 入参: id 字形编号
// 返回: error 恢复原因，无恢复时为空
func (f *Outliner) GlyphWarning(id uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.warnings[id]
}

// glyph 解码简单或复合字形并执行对应字节码，不改写字体资源
// 入参: id 字形编号, walk 复合字形展开状态, depth 当前嵌套深度
// 返回: ttGlyph 字形轮廓, error 字形错误
func (f *Outliner) glyph(id uint16, walk *ttCompositeWalk, depth int) (ttGlyph, error) {
	return f.glyphInto(id, walk, depth, nil)
}

// glyphInto 解码简单或复合字形并执行对应字节码，顶层简单字形直接复用池化切片缓冲
// 入参: id 字形编号, walk 复合字形展开状态, depth 当前嵌套深度, scratch 可选复用缓冲
// 返回: ttGlyph 字形轮廓, error 字形错误
func (f *Outliner) glyphInto(id uint16, walk *ttCompositeWalk, depth int, scratch *ttGlyphScratch) (ttGlyph, error) {
	var result ttGlyph
	if depth > maxTTCompositeDepth {
		return result, fmt.Errorf("TrueType composite depth limit exceeded")
	}
	walk.steps++
	if walk.steps > maxTTCompositeSteps {
		return result, fmt.Errorf("TrueType composite expansion limit exceeded")
	}
	if id >= f.Font.NumGlyphs() || walk.contains(id) {
		return result, fmt.Errorf("invalid TrueType component reference %d", id)
	}
	data, err := f.Font.trueTypeGlyphData(id)
	if err != nil {
		return result, err
	}
	if len(data) == 0 {
		data = ttEmptyGlyphData[:]
	}
	if len(data) < 10 {
		return result, fmt.Errorf("truncated TrueType glyph %d", id)
	}
	n := int(int16(binary.BigEndian.Uint16(data)))
	phantoms := f.phantomPoints(id, data)
	var program []byte
	if n >= 0 {
		result, program, err = readTTSimpleInto(data, n, scratch)
	} else {
		walk.stack[walk.depth] = id
		walk.depth++
		result, program, err = f.composite(id, data, phantoms, walk, depth)
		walk.depth--
	}
	if err != nil {
		return result, err
	}
	if result.warning != nil {
		f.recordGlyphWarning(id, result.warning)
	}
	if result.metrics != nil {
		result.points = append(result.points, result.metrics[:]...)
	} else {
		result.points = append(result.points, phantoms[:]...)
	}
	if len(program) == 0 {
		return result, nil
	}
	outlineOnly, err := ttOutlineOnly(f.Font.Tables, program)
	if err != nil {
		return result, err
	}
	if outlineOnly {
		return result, nil
	}
	f.once.Do(func() { f.program, f.err = newTTInterpreter(f.Font.Tables, f.Font.UnitsPerEm()) })
	if f.err != nil {
		if ttRecoverableHint(f.err) {
			result.warning = f.err
			f.recordGlyphWarning(id, f.err)
			return result, nil
		}
		return result, f.err
	}
	if f.program.graphics.inhibit {
		return result, nil
	}
	vm := f.program.clone()
	vm.zones[1], vm.ends = append([]ttPoint(nil), result.points...), result.ends
	if err := vm.run(program); err != nil {
		if ttRecoverableHint(err) {
			result.warning = err
			f.recordGlyphWarning(id, err)
			return result, nil
		}
		return result, fmt.Errorf("TrueType glyph %d: %w", id, err)
	}
	result.points = vm.zones[1]
	return result, nil
}

// phantomPoints 按水平和垂直度量生成字形末尾的四个虚拟点
// 入参: id 字形编号, data 完整字形头
// 返回: [4]ttPoint 左右边距与上下原点
func (f *Outliner) phantomPoints(id uint16, data []byte) [4]ttPoint {
	left := int32(int16(binary.BigEndian.Uint16(data[2:]))) - int32(f.Font.sideBearing(id, false))
	top := int32(int16(binary.BigEndian.Uint16(data[8:])))
	if f.Font.vertical != 0 {
		top += int32(f.Font.sideBearing(id, true))
	}
	return [4]ttPoint{{x: left * 64, ox: left * 64}, {x: (left + int32(f.Font.GlyphAdvance(id))) * 64, ox: (left + int32(f.Font.GlyphAdvance(id))) * 64}, {y: top * 64, oy: top * 64}, {y: (top - int32(f.Font.GlyphVerticalAdvance(id))) * 64, oy: (top - int32(f.Font.GlyphVerticalAdvance(id))) * 64}}
}

// recordGlyphWarning 记录字形恢复提示，允许并发提取轮廓
// 入参: id 字形编号, warning 恢复原因
func (f *Outliner) recordGlyphWarning(id uint16, warning error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.warnings == nil {
		f.warnings = make(map[uint16]error)
	}
	f.warnings[id] = warning
}

// composite 合成分量变换和点匹配，保留分量顺序及父级字节码
// 入参: glyph 父字形编号, data 复合字形数据, phantoms 父字形虚拟点, walk 复合字形展开状态, depth 当前嵌套深度
// 返回: ttGlyph 字形轮廓, []byte 字节码, error 数据错误
func (f *Outliner) composite(glyph uint16, data []byte, phantoms [4]ttPoint, walk *ttCompositeWalk, depth int) (ttGlyph, []byte, error) {
	var result ttGlyph
	pos := 10
	total := -1
	first := true
	hasInstructions := false
	for {
		if len(data)-pos < 6 {
			return result, nil, fmt.Errorf("truncated TrueType component")
		}
		flags, id := binary.BigEndian.Uint16(data[pos:]), binary.BigEndian.Uint16(data[pos+2:])
		if first && flags&2 == 0 {
			return result, nil, fmt.Errorf("first TrueType component requires coordinate offsets")
		}
		first = false
		pos += 4
		a, b := int32(data[pos]), int32(data[pos+1])
		pos += 2
		if flags&1 != 0 {
			pos -= 2
			if len(data)-pos < 4 {
				return result, nil, fmt.Errorf("truncated TrueType component arguments")
			}
			a, b = int32(binary.BigEndian.Uint16(data[pos:])), int32(binary.BigEndian.Uint16(data[pos+2:]))
			pos += 4
		}
		if flags&2 != 0 {
			if flags&1 != 0 {
				a, b = int32(int16(a)), int32(int16(b))
			} else {
				a, b = int32(int8(a)), int32(int8(b))
			}
		}
		matrix := [4]float64{1, 0, 0, 1}
		var idxArr [4]int
		idxCount := 0
		switch flags & 0xc8 {
		case 8:
			idxArr[0] = 0
			idxCount = 1
		case 0x40:
			idxArr[0], idxArr[1] = 0, 3
			idxCount = 2
		case 0x80:
			idxArr = [4]int{0, 1, 2, 3}
			idxCount = 4
		case 0:
		default:
			return result, nil, fmt.Errorf("conflicting TrueType component transforms")
		}
		for _, index := range idxArr[:idxCount] {
			if len(data)-pos < 2 {
				return result, nil, fmt.Errorf("truncated TrueType component transform")
			}
			matrix[index] = float64(int16(binary.BigEndian.Uint16(data[pos:]))) / 16384
			pos += 2
		}
		if flags&8 != 0 {
			matrix[3] = matrix[0]
		}
		part, err := f.glyphInto(id, walk, depth+1, nil)
		if err != nil {
			return result, nil, err
		}
		if part.warning != nil {
			result.warning = fmt.Errorf("TrueType component %d: %w", id, part.warning)
		}
		if flags&0x200 != 0 {
			if result.metrics == nil {
				result.metrics = new([4]ttPoint)
			}
			copy(result.metrics[:], part.points[len(part.points)-4:])
		}
		pointCount := len(part.points) - 4
		for i := range pointCount {
			p := &part.points[i]
			x, y := float64(p.x), float64(p.y)
			p.x = int32(math.Round(matrix[0]*x + matrix[2]*y))
			p.y = int32(math.Round(matrix[1]*x + matrix[3]*y))
		}
		dx, dy := a*64, b*64
		if flags&2 == 0 {
			if b < 0 || int64(b) >= int64(len(part.points)) {
				return result, nil, fmt.Errorf("invalid TrueType component point matching")
			}
			child := part.points[b]
			if int64(b) >= int64(pointCount) {
				x, y := float64(child.x), float64(child.y)
				child.x = int32(math.Round(matrix[0]*x + matrix[2]*y))
				child.y = int32(math.Round(matrix[1]*x + matrix[3]*y))
			}
			var parent ttPoint
			if a >= 0 && int64(a) < int64(len(result.points)) {
				parent = result.points[a]
			} else {
				if total < 0 {
					var err error
					total, err = f.Font.trueTypePointCount(glyph, map[uint16]int{}, map[uint16]bool{}, 0)
					if err != nil {
						return result, nil, err
					}
				}
				if a < int32(total) || a >= int32(total)+4 {
					return result, nil, fmt.Errorf("invalid TrueType component point matching")
				}
				metrics := &phantoms
				if result.metrics != nil {
					metrics = result.metrics
				}
				parent = metrics[a-int32(total)]
			}
			dx, dy = parent.x-child.x, parent.y-child.y
		} else if flags&0x1800 == 0x800 {
			x, y := float64(dx), float64(dy)
			dx, dy = int32(math.Round(matrix[0]*x+matrix[2]*y)), int32(math.Round(matrix[1]*x+matrix[3]*y))
		}
		if flags&6 == 6 {
			dx, dy = int32(math.Round(float64(dx)/64))*64, int32(math.Round(float64(dy)/64))*64
		}
		part.points = part.points[:pointCount]
		if len(result.points)+len(part.points) > 65536 {
			return result, nil, fmt.Errorf("excessive TrueType component points")
		}
		for _, end := range part.ends {
			result.ends = append(result.ends, uint16(len(result.points)+int(end)))
		}
		for i := range part.points {
			p := &part.points[i]
			p.x += dx
			p.y += dy
			p.ox, p.oy = p.x, p.y
			p.tx, p.ty = false, false
		}
		result.points = append(result.points, part.points...)
		hasInstructions = hasInstructions || flags&0x100 != 0
		if flags&0x20 == 0 {
			break
		}
	}
	var program []byte
	if hasInstructions {
		if len(data)-pos < 2 {
			return result, nil, fmt.Errorf("truncated TrueType composite instructions")
		}
		n := int(binary.BigEndian.Uint16(data[pos:]))
		pos += 2
		if n > len(data)-pos {
			return result, nil, fmt.Errorf("truncated TrueType composite instructions")
		}
		program = data[pos : pos+n]
	}
	return result, program, nil
}
