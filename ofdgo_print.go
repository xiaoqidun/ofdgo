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
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"image"
	"image/draw"
	"image/png"
	"io"
	"maps"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"

	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	// PrintModeSingle 单页逐页打印
	PrintModeSingle PrintMode = "single"
	// PrintModeMultiple 多页合印
	PrintModeMultiple PrintMode = "multiple"
	// PrintModeBooklet 小册子骑马钉拼版
	PrintModeBooklet PrintMode = "booklet"
	// PrintModePoster 海报分块拼版
	PrintModePoster PrintMode = "poster"
)

const (
	// PrintScalingFit 缩放至贴合单元区域
	PrintScalingFit PrintScaling = "fit"
	// PrintScalingShrink 仅在超大时缩小至单元区域
	PrintScalingShrink PrintScaling = "shrink"
	// PrintScalingActual 按实际毫米尺寸输出
	PrintScalingActual PrintScaling = "actual"
	// PrintScalingCustom 按Scale自定义比例缩放
	PrintScalingCustom PrintScaling = "custom"
)

const (
	// PrintDuplexSimplex 单面打印
	PrintDuplexSimplex PrintDuplex = "simplex"
	// PrintDuplexLongEdge 长边翻页双面打印
	PrintDuplexLongEdge PrintDuplex = "longEdge"
	// PrintDuplexShortEdge 短边翻页双面打印
	PrintDuplexShortEdge PrintDuplex = "shortEdge"
)

const (
	// PrintParityAll 打印全部选中页
	PrintParityAll PrintParity = "all"
	// PrintParityOdd 仅打印奇数页
	PrintParityOdd PrintParity = "odd"
	// PrintParityEven 仅打印偶数页
	PrintParityEven PrintParity = "even"
)

const (
	// PrintSidesAll 输出正反全部纸面
	PrintSidesAll PrintSides = "all"
	// PrintSidesFront 仅输出正面
	PrintSidesFront PrintSides = "front"
	// PrintSidesBack 仅输出背面
	PrintSidesBack PrintSides = "back"
)

const (
	// PrintPageOrderHorizontal 横向从左到右逐行排列
	PrintPageOrderHorizontal PrintPageOrder = "horizontal"
	// PrintPageOrderHorizontalReverse 横向从右到左逐行排列
	PrintPageOrderHorizontalReverse PrintPageOrder = "horizontalReverse"
	// PrintPageOrderVertical 纵向从左到右逐列排列
	PrintPageOrderVertical PrintPageOrder = "vertical"
	// PrintPageOrderVerticalReverse 纵向从右到左逐列排列
	PrintPageOrderVerticalReverse PrintPageOrder = "verticalReverse"
)

const (
	// PrintBindingLeft 左侧装订
	PrintBindingLeft PrintBinding = "left"
	// PrintBindingRight 右侧装订
	PrintBindingRight PrintBinding = "right"
)

const (
	// PrintContentsDocumentAndAnnotations 打印文档正文及全部注释
	PrintContentsDocumentAndAnnotations PrintContents = "documentAndAnnotations"
	// PrintContentsDocument 仅打印文档正文并保留表单域外观
	PrintContentsDocument PrintContents = "document"
	// PrintContentsAnnotations 仅打印非表单注释
	PrintContentsAnnotations PrintContents = "annotations"
	// PrintContentsForms 仅打印表单域外观
	PrintContentsForms PrintContents = "forms"
)

// PrintMode 表示打印排版模式
type PrintMode string

// PrintScaling 表示打印缩放方式
type PrintScaling string

// PrintDuplex 表示打印双面翻页方式
type PrintDuplex string

// PrintParity 表示源页码奇偶过滤方式
type PrintParity string

// PrintSides 表示双面纸面正反过滤方式
type PrintSides string

// PrintPageOrder 表示多页合印的单元填充顺序
type PrintPageOrder string

// PrintBinding 表示小册子装订边位置
type PrintBinding string

// PrintContents 表示参与打印的文档及注释内容范围
type PrintContents string

// PrintOptions 设置内容排版，长度以毫米为单位，比例1表示100%
// Pages为零基有序页码，nil表示全部，非nil空列表表示不选择页面；与PageRange互斥
// Mode支持single、multiple、booklet、poster；Scaling支持fit、shrink、actual、custom
// PaperWidth和PaperHeight为实际纸面尺寸，显式提供时不自动交换方向
// 两者同时为零时，单页沿用源尺寸，其他模式采用A4，小册子默认横向
// Parity支持all、odd、even，按源页码过滤；Sides支持all、front、back，按输出纸面过滤
// BookletSheets为每册纸张数，0表示整份一册；Binding支持left、right
// Rows和Columns仅用于多页，Gap为单元间隔，Overlap为海报相邻纸面的重叠
// Duplex支持simplex、longEdge、shortEdge；小册子默认shortEdge，其他模式默认simplex
// PrintableArea为已选设备当前方向下的可打印区域，Margins为该区域内的额外留白
// Reverse反转纸张输出顺序，保留每张纸内部的正背面与拼版顺序
// Copies和Collate描述设备作业，不展开重复内容；SheetFrom/SheetTo为一基纸张范围
// Contents支持documentAndAnnotations、document、annotations、forms，document保留表单外观
// PageOrder支持horizontal、horizontalReverse、vertical、verticalReverse
// BackRotate将背面绕纸张中心旋转180度；海报Labels保留底部5毫米绘制拼接标签
// Scale用于自定义缩放及海报分块，零值采用1；Rotate允许自动旋转页面以适应单元
// Raster将纸面光栅化，Grayscale以光栅方式输出灰度；DPI默认300，上限2400
// Borders绘制单元边框，CropMarks绘制裁切标记，TileOnlyLarge仅分块超大页面
type PrintOptions struct {
	Pages         []int          `json:"pages,omitempty"`
	PageRange     string         `json:"pageRange,omitempty"`
	Mode          PrintMode      `json:"mode,omitempty"`
	Scaling       PrintScaling   `json:"scaling,omitempty"`
	PaperWidth    float64        `json:"paperWidth,omitempty"`
	PaperHeight   float64        `json:"paperHeight,omitempty"`
	Margins       PrintMargins   `json:"margins"`
	PrintableArea *Box           `json:"printableArea,omitempty"`
	Duplex        PrintDuplex    `json:"duplex,omitempty"`
	BackRotate    bool           `json:"backRotate,omitempty"`
	Copies        int            `json:"copies,omitempty"`
	Collate       *bool          `json:"collate,omitempty"`
	SheetFrom     int            `json:"sheetFrom,omitempty"`
	SheetTo       int            `json:"sheetTo,omitempty"`
	Scale         float64        `json:"scale,omitempty"`
	Rotate        bool           `json:"rotate,omitempty"`
	Reverse       bool           `json:"reverse,omitempty"`
	Parity        PrintParity    `json:"parity,omitempty"`
	Sides         PrintSides     `json:"sides,omitempty"`
	Rows          int            `json:"rows,omitempty"`
	Columns       int            `json:"columns,omitempty"`
	PageOrder     PrintPageOrder `json:"pageOrder,omitempty"`
	Gap           float64        `json:"gap,omitempty"`
	Overlap       float64        `json:"overlap,omitempty"`
	BookletSheets int            `json:"bookletSheets,omitempty"`
	Binding       PrintBinding   `json:"binding,omitempty"`
	Contents      PrintContents  `json:"contents,omitempty"`
	Raster        bool           `json:"raster,omitempty"`
	DPI           float64        `json:"dpi,omitempty"`
	Grayscale     bool           `json:"grayscale,omitempty"`
	Borders       bool           `json:"borders,omitempty"`
	CropMarks     bool           `json:"cropMarks,omitempty"`
	TileOnlyLarge bool           `json:"tileOnlyLarge,omitempty"`
	Labels        bool           `json:"labels,omitempty"`
}

// PrintMargins 保存纸面四边的非负页边距
type PrintMargins struct {
	Top    float64 `json:"top"`
	Right  float64 `json:"right"`
	Bottom float64 `json:"bottom"`
	Left   float64 `json:"left"`
}

// PrintPlacement 将归一化源页面坐标映射到纸面，Transform按a、b、c、d、e、f排列
// Clip为纸面坐标裁剪；PageIndex从零开始，同一页面可以多次放置
// Width和Height为归一化源页尺寸；Clipped表示变换后的内容超出裁剪区域
type PrintPlacement struct {
	PageIndex int        `json:"pageIndex"`
	Width     float64    `json:"width"`
	Height    float64    `json:"height"`
	Transform [6]float64 `json:"transform"`
	Clip      Box        `json:"clip"`
	Clipped   bool       `json:"clipped"`
}

// PrintSide 保存一个输出纸面，Number是过滤前的一基纸面序号，Sheet为一基纸张编号
// Back仅在双面作业中表示背面，TileRow/TileColumn为海报的一基拼接位置
type PrintSide struct {
	Number      int              `json:"number"`
	Sheet       int              `json:"sheet"`
	Back        bool             `json:"back"`
	Width       float64          `json:"width"`
	Height      float64          `json:"height"`
	Placements  []PrintPlacement `json:"placements"`
	TileRow     int              `json:"tileRow,omitempty"`
	TileColumn  int              `json:"tileColumn,omitempty"`
	TileRows    int              `json:"tileRows,omitempty"`
	TileColumns int              `json:"tileColumns,omitempty"`
	Label       string           `json:"label,omitempty"`
	LabelX      float64          `json:"labelX,omitempty"`
	LabelY      float64          `json:"labelY,omitempty"`
}

// PrintLayout 保存独立排版结果，SourcePages为选中源页数，CopiesLimit为文档声明的份数上限
// CopiesLimit为-1时无限制；纯布局计算不绑定文档，默认同样为-1
// Sheets为筛选后的纸张数；BackContent表示正背面筛选前存在含页面内容的背面
type PrintLayout struct {
	SourcePages int         `json:"sourcePages"`
	CopiesLimit int         `json:"copiesLimit"`
	Copies      int         `json:"copies"`
	Collate     bool        `json:"collate"`
	Duplex      PrintDuplex `json:"duplex"`
	Sheets      int         `json:"sheets"`
	BackContent bool        `json:"backContent"`
	Sides       []PrintSide `json:"sides"`
}

// PrintDocument 固定排版和渲染配置，内部以共享只读基座与Renderer.Fork并发池支持多核并行输出，Close后不可再渲染
// Renderer.PreparePrint借用输入，使用结束前不得关闭或修改源输入及外部字体
// Editor.PreparePrint创建独立编辑快照，不要求保留原编辑器；外部字体仍须可读
// WriteSVG、RenderImage与Layout支持并发执行，取消只中断当前输出，不销毁任务
type PrintDocument struct {
	stateMu  sync.RWMutex
	poolMu   sync.Mutex
	forkMu   sync.Mutex
	renderer *Renderer
	pool     []*Renderer
	maxPool  int
	layout   PrintLayout
	options  PrintOptions
	pages    *renderCache[int, []byte]
	closed   bool
}

// printSharedImageKey 按图片资源名与声明宽高唯一标识可跨页复用的图片定义
type printSharedImageKey struct {
	name   string
	width  string
	height string
}

// printSharedImageDef 保存首张纸面SVG中待输出的共享图片定义
type printSharedImageDef struct {
	id     string
	width  string
	height string
	url    string
}

// svgTagAttr 保存单个SVG标签属性的名称、值与引号字符
type svgTagAttr struct {
	name  string
	val   string
	quote byte
}

// svgTextWriter 抽象支持字符串和单字节写入的流式输出目标
type svgTextWriter interface {
	WriteString(string) (int, error)
	WriteByte(byte) error
}

// svgErrWriter 封装bufio.Writer并记录首次写入错误以支持流式SVG改写
type svgErrWriter struct {
	out *bufio.Writer
	err *error
}

// PlanPrint 仅根据源页面区域和选项计算打印布局，不读取文档或调用设备
// 入参: pages 按文档顺序排列的页面区域, options 打印内容选项
// 返回: PrintLayout 有序纸面, error 尺寸、页码或选项错误
func PlanPrint(pages []Box, options PrintOptions) (PrintLayout, error) {
	o, err := normalizePrintOptions(options)
	if err != nil {
		return PrintLayout{CopiesLimit: -1}, err
	}
	return planPrint(pages, o)
}

// planPrint 按已校验的选项计算纸面，供独立布局和打印任务共用
// 入参: pages 按文档顺序排列的页面区域, o 规范排版选项
// 返回: PrintLayout 有序纸面, error 尺寸、页码或排版错误
func planPrint(pages []Box, o PrintOptions) (PrintLayout, error) {
	result := PrintLayout{CopiesLimit: -1}
	if len(pages) == 0 {
		return result, fmt.Errorf("no pages to print")
	}
	for _, page := range pages {
		if !printPositive(page.W) || !printPositive(page.H) {
			return result, fmt.Errorf("invalid print page size")
		}
	}
	indices := o.Pages
	if o.PageRange != "" {
		var err error
		indices, err = ParsePageRange(o.PageRange, len(pages))
		if err != nil {
			return result, err
		}
	} else if o.Pages == nil {
		indices = make([]int, len(pages))
		for i := range indices {
			indices[i] = i
		}
	}
	selected := make([]int, 0, len(indices))
	for _, index := range indices {
		if index < 0 || index >= len(pages) {
			return result, fmt.Errorf("print page index %d outside document", index)
		}
		if o.Parity == "odd" && index%2 != 0 || o.Parity == "even" && index%2 == 0 {
			continue
		}
		selected = append(selected, index)
	}
	if len(selected) == 0 {
		return result, fmt.Errorf("no pages selected for printing")
	}
	result.SourcePages = len(selected)
	result.Copies, result.Collate, result.Duplex = o.Copies, *o.Collate, o.Duplex
	addSide := func(width, height float64, order []int, rows, columns int) error {
		area := printPageArea(width, height, o)
		cw, ch := (area.W-float64(columns-1)*o.Gap)/float64(columns), (area.H-float64(rows-1)*o.Gap)/float64(rows)
		if !printPositive(cw) || !printPositive(ch) {
			return fmt.Errorf("print margins or gap exceed paper size")
		}
		side := PrintSide{Width: width, Height: height, Placements: []PrintPlacement{}}
		for cell, index := range order {
			if index < 0 {
				continue
			}
			x, y := cell%columns, cell/columns
			if o.Mode == PrintModeMultiple {
				if o.PageOrder == PrintPageOrderVertical || o.PageOrder == PrintPageOrderVerticalReverse {
					x, y = cell/rows, cell%rows
				}
				if o.PageOrder == PrintPageOrderHorizontalReverse || o.PageOrder == PrintPageOrderVerticalReverse {
					x = columns - 1 - x
				}
			}
			box := Box{X: area.X + float64(x)*(cw+o.Gap), Y: area.Y + float64(y)*(ch+o.Gap), W: cw, H: ch}
			placement := printPlacement(index, pages[index], box, o)
			for _, value := range placement.Transform {
				if math.IsNaN(value) || math.IsInf(value, 0) {
					return fmt.Errorf("invalid print placement")
				}
			}
			side.Placements = append(side.Placements, placement)
		}
		result.Sides = append(result.Sides, side)
		return nil
	}
	w, h := o.PaperWidth, o.PaperHeight
	if w == 0 && o.Mode != "single" {
		w, h = 210, 297
		if o.Mode == "booklet" {
			w, h = h, w
		}
	}
	switch o.Mode {
	case "single":
		for _, index := range selected {
			pw, ph := w, h
			if pw == 0 {
				pw, ph = pages[index].W, pages[index].H
			}
			if err := addSide(pw, ph, []int{index}, 1, 1); err != nil {
				return PrintLayout{}, err
			}
		}
	case "multiple":
		count := o.Rows * o.Columns
		for start := 0; start < len(selected); start += count {
			if err := addSide(w, h, selected[start:min(start+count, len(selected))], o.Rows, o.Columns); err != nil {
				return PrintLayout{}, err
			}
		}
	case "booklet":
		chunk := ((len(selected) + 3) / 4) * 4
		if o.BookletSheets > 0 {
			chunk = o.BookletSheets * 4
		}
		for start := 0; start < len(selected); start += chunk {
			end := min(start+chunk, len(selected))
			order := make([]int, ((end-start+3)/4)*4)
			for i := range order {
				order[i] = -1
			}
			copy(order, selected[start:end])
			for i := 0; i < len(order)/4; i++ {
				for _, pair := range [][]int{{order[len(order)-1-i*2], order[i*2]}, {order[i*2+1], order[len(order)-2-i*2]}} {
					if o.Binding == "right" {
						slices.Reverse(pair)
					}
					if err := addSide(w, h, pair, 1, 2); err != nil {
						return PrintLayout{}, err
					}
				}
			}
		}
	case "poster":
		area := printPageArea(w, h, o)
		if area.W <= o.Overlap || area.H <= o.Overlap {
			return result, fmt.Errorf("poster overlap or margins exceed paper size")
		}
		for _, index := range selected {
			pw, ph := pages[index].W*o.Scale, pages[index].H*o.Scale
			if o.TileOnlyLarge && pw <= area.W && ph <= area.H {
				if len(result.Sides) == math.MaxInt {
					return result, fmt.Errorf("poster tile count overflow")
				}
				m := [6]float64{o.Scale, 0, 0, o.Scale, area.X + (area.W-pw)/2, area.Y + (area.H-ph)/2}
				side := PrintSide{Width: w, Height: h, TileRow: 1, TileColumn: 1, TileRows: 1, TileColumns: 1, Placements: []PrintPlacement{{PageIndex: index, Width: pages[index].W, Height: pages[index].H, Transform: m, Clip: area}}}
				if o.Labels {
					side.Label = fmt.Sprintf("Page %d  Row 1/1  Column 1/1", index+1)
					side.LabelX, side.LabelY = area.X+1, area.Y+area.H+3.5
				}
				result.Sides = append(result.Sides, side)
				continue
			}
			columns, rows := max(1, math.Ceil((pw-o.Overlap)/(area.W-o.Overlap))), max(1, math.Ceil((ph-o.Overlap)/(area.H-o.Overlap)))
			maxIntF := float64(math.MaxInt)
			if !printPositive(columns) || !printPositive(rows) || columns >= maxIntF || rows >= maxIntF {
				return result, fmt.Errorf("poster tile count overflow")
			}
			colsInt, rowsInt := int(columns), int(rows)
			if colsInt <= 0 || rowsInt <= 0 || colsInt > math.MaxInt/rowsInt || colsInt*rowsInt > math.MaxInt-len(result.Sides) {
				return result, fmt.Errorf("poster tile count overflow")
			}
			for row := 0; row < rowsInt; row++ {
				for column := 0; column < colsInt; column++ {
					m := [6]float64{o.Scale, 0, 0, o.Scale, area.X - float64(column)*(area.W-o.Overlap), area.Y - float64(row)*(area.H-o.Overlap)}
					side := PrintSide{Width: w, Height: h, TileRow: row + 1, TileColumn: column + 1, TileRows: rowsInt, TileColumns: colsInt, Placements: []PrintPlacement{{PageIndex: index, Width: pages[index].W, Height: pages[index].H, Transform: m, Clip: area}}}
					if o.Labels {
						side.Label = fmt.Sprintf("Page %d  Row %d/%d  Column %d/%d", index+1, row+1, rowsInt, column+1, colsInt)
						side.LabelX, side.LabelY = area.X+1, area.Y+area.H+3.5
					}
					result.Sides = append(result.Sides, side)
				}
			}
		}
	}
	if o.Duplex != "simplex" {
		paired := make([]PrintSide, 0, len(result.Sides)+1)
		for _, side := range result.Sides {
			if len(paired)%2 == 1 {
				previous := paired[len(paired)-1]
				if previous.Width != side.Width || previous.Height != side.Height {
					paired = append(paired, PrintSide{Width: previous.Width, Height: previous.Height, Placements: []PrintPlacement{}})
				}
			}
			paired = append(paired, side)
		}
		if len(paired)%2 == 1 {
			previous := paired[len(paired)-1]
			paired = append(paired, PrintSide{Width: previous.Width, Height: previous.Height, Placements: []PrintPlacement{}})
		}
		result.Sides = paired
	}
	for i := range result.Sides {
		result.Sides[i].Number = i + 1
		result.Sides[i].Sheet = i + 1
		if o.Duplex != "simplex" {
			result.Sides[i].Sheet = i/2 + 1
			result.Sides[i].Back = i%2 == 1
		}
		if o.BackRotate && result.Sides[i].Back {
			for j := range result.Sides[i].Placements {
				placement := &result.Sides[i].Placements[j]
				m := placement.Transform
				placement.Transform = [6]float64{-m[0], -m[1], -m[2], -m[3], result.Sides[i].Width - m[4], result.Sides[i].Height - m[5]}
				placement.Clip.X = result.Sides[i].Width - placement.Clip.X - placement.Clip.W
				placement.Clip.Y = result.Sides[i].Height - placement.Clip.Y - placement.Clip.H
				area := printPageArea(result.Sides[i].Width, result.Sides[i].Height, o)
				x, y := math.Max(area.X, placement.Clip.X), math.Max(area.Y, placement.Clip.Y)
				right, bottom := math.Min(area.X+area.W, placement.Clip.X+placement.Clip.W), math.Min(area.Y+area.H, placement.Clip.Y+placement.Clip.H)
				if right-x < placement.Clip.W-1e-6 || bottom-y < placement.Clip.H-1e-6 {
					placement.Clipped = true
				}
				placement.Clip = Box{X: x, Y: y, W: math.Max(0, right-x), H: math.Max(0, bottom-y)}
			}
		}
	}
	lastSheet := result.Sides[len(result.Sides)-1].Sheet
	if o.SheetFrom > lastSheet || o.SheetTo > lastSheet {
		return result, fmt.Errorf("print sheet outside layout")
	}
	for _, side := range result.Sides {
		if side.Back && len(side.Placements) > 0 && (o.SheetFrom == 0 || side.Sheet >= o.SheetFrom) && (o.SheetTo == 0 || side.Sheet <= o.SheetTo) {
			result.BackContent = true
			break
		}
	}
	if o.Sides != "all" || o.SheetFrom != 0 || o.SheetTo != 0 {
		filtered := make([]PrintSide, 0, len(result.Sides))
		for _, side := range result.Sides {
			if o.SheetFrom > 0 && side.Sheet < o.SheetFrom || o.SheetTo > 0 && side.Sheet > o.SheetTo {
				continue
			}
			if o.Sides == "all" || o.Sides == "front" && !side.Back || o.Sides == "back" && side.Back {
				filtered = append(filtered, side)
			}
		}
		result.Sides = filtered
	}
	if len(result.Sides) == 0 {
		return result, fmt.Errorf("no print sides selected")
	}
	if o.Reverse {
		slices.Reverse(result.Sides)
		for i := 0; i+1 < len(result.Sides); i++ {
			if result.Sides[i].Sheet == result.Sides[i+1].Sheet {
				result.Sides[i], result.Sides[i+1] = result.Sides[i+1], result.Sides[i]
				i++
			}
		}
	}
	previous := 0
	for _, side := range result.Sides {
		if side.Sheet != previous {
			result.Sheets++
			previous = side.Sheet
		}
	}
	return result, nil
}

// normalizePrintOptions 校验有限尺寸并填充公共默认值
// 入参: o 原始排版选项
// 返回: PrintOptions 独立规范选项, error 配置错误
func normalizePrintOptions(o PrintOptions) (PrintOptions, error) {
	if o.Mode == "" {
		o.Mode = PrintModeSingle
	}
	if o.Scaling == "" {
		o.Scaling = PrintScalingShrink
	}
	if o.Parity == "" {
		o.Parity = PrintParityAll
	}
	if o.Sides == "" {
		o.Sides = PrintSidesAll
	}
	if o.Binding == "" {
		o.Binding = PrintBindingLeft
	}
	if o.Duplex == "" {
		o.Duplex = PrintDuplexSimplex
		if o.Mode == PrintModeBooklet {
			o.Duplex = PrintDuplexShortEdge
		}
	}
	if o.Copies == 0 {
		o.Copies = 1
	}
	if o.Collate == nil {
		collate := true
		o.Collate = &collate
	} else {
		collate := *o.Collate
		o.Collate = &collate
	}
	if o.PageOrder == "" {
		o.PageOrder = PrintPageOrderHorizontal
	}
	if o.Contents == "" {
		o.Contents = PrintContentsDocumentAndAnnotations
	}
	if !slices.Contains([]PrintContents{PrintContentsDocument, PrintContentsDocumentAndAnnotations, PrintContentsAnnotations, PrintContentsForms}, o.Contents) {
		return o, fmt.Errorf("invalid print contents")
	}
	if o.Scale == 0 {
		o.Scale = 1
	}
	if o.DPI == 0 {
		o.DPI = 300
	}
	if o.Rows == 0 {
		o.Rows = 1
	}
	if o.Columns == 0 {
		o.Columns = 2
	}
	if !slices.Contains([]PrintMode{PrintModeSingle, PrintModeMultiple, PrintModeBooklet, PrintModePoster}, o.Mode) || !slices.Contains([]PrintScaling{PrintScalingFit, PrintScalingShrink, PrintScalingActual, PrintScalingCustom}, o.Scaling) || !slices.Contains([]PrintParity{PrintParityAll, PrintParityOdd, PrintParityEven}, o.Parity) || !slices.Contains([]PrintSides{PrintSidesAll, PrintSidesFront, PrintSidesBack}, o.Sides) || !slices.Contains([]PrintBinding{PrintBindingLeft, PrintBindingRight}, o.Binding) || !slices.Contains([]PrintDuplex{PrintDuplexSimplex, PrintDuplexLongEdge, PrintDuplexShortEdge}, o.Duplex) || !slices.Contains([]PrintPageOrder{PrintPageOrderHorizontal, PrintPageOrderHorizontalReverse, PrintPageOrderVertical, PrintPageOrderVerticalReverse}, o.PageOrder) {
		return o, fmt.Errorf("invalid print mode")
	}
	if o.Copies < 1 || o.Copies > 999 || o.SheetFrom < 0 || o.SheetTo < 0 || o.SheetTo > 0 && o.SheetTo < o.SheetFrom || o.Duplex == PrintDuplexSimplex && (o.Mode == PrintModeBooklet || o.Sides != PrintSidesAll) {
		return o, fmt.Errorf("invalid print job options")
	}
	if o.PrintableArea != nil {
		area := *o.PrintableArea
		if !printPositive(area.W) || !printPositive(area.H) || !printPositive(area.X+1) || !printPositive(area.Y+1) || area.X < 0 || area.Y < 0 || o.PaperWidth <= 0 || area.X+area.W > o.PaperWidth+1e-6 || area.Y+area.H > o.PaperHeight+1e-6 {
			return o, fmt.Errorf("invalid printer printable area")
		}
		o.PrintableArea = &area
	}
	for _, v := range []float64{o.PaperWidth, o.PaperHeight, o.Margins.Top, o.Margins.Right, o.Margins.Bottom, o.Margins.Left, o.Gap, o.Overlap} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return o, fmt.Errorf("invalid print dimensions")
		}
	}
	if (o.PaperWidth == 0) != (o.PaperHeight == 0) || !printPositive(o.Scale) || o.Scale > 100 || !printPositive(o.DPI) || o.DPI > 2400 || o.Rows < 1 || o.Columns < 1 || o.Rows > 16 || o.Columns > 16 || o.BookletSheets < 0 || o.BookletSheets > 2500 || o.Pages != nil && o.PageRange != "" {
		return o, fmt.Errorf("invalid print options")
	}
	o.Pages = slices.Clone(o.Pages)
	return o, nil
}

// printPositive 检查正有限数
// 入参: v 待校验数值
// 返回: bool 是否为正有限数
func printPositive(v float64) bool {
	return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
}

// printPageArea 在设备可打印区域内应用额外留白，未知设备时使用整张纸
// 入参: w 纸面宽度, h 纸面高度, o 排版选项
// 返回: Box 应用额外边距后的毫米区域
func printPageArea(w, h float64, o PrintOptions) Box {
	area := Box{W: w, H: h}
	if o.PrintableArea != nil {
		area = *o.PrintableArea
	}
	area.X += o.Margins.Left
	area.Y += o.Margins.Top
	area.W -= o.Margins.Left + o.Margins.Right
	area.H -= o.Margins.Top + o.Margins.Bottom
	if o.Mode == "poster" && o.Labels {
		area.H -= 5
	}
	return area
}

// printPlacement 计算居中及自动旋转后的单元变换
// 入参: index 零基源页码, source 源页面区域, cell 纸面单元区域, o 排版选项
// 返回: PrintPlacement 页面放置及裁剪信息
func printPlacement(index int, source, cell Box, o PrintOptions) PrintPlacement {
	w, h := source.W, source.H
	rotated := o.Rotate && math.Min(cell.W/h, cell.H/w) > math.Min(cell.W/w, cell.H/h)
	if rotated {
		w, h = h, w
	}
	scale := 1.0
	switch o.Scaling {
	case "fit":
		scale = math.Min(cell.W/w, cell.H/h)
	case "shrink":
		scale = math.Min(1, math.Min(cell.W/w, cell.H/h))
	case "custom":
		scale = o.Scale
	}
	x, y := cell.X+(cell.W-w*scale)/2, cell.Y+(cell.H-h*scale)/2
	m := [6]float64{scale, 0, 0, scale, x, y}
	if rotated {
		m = [6]float64{0, scale, -scale, 0, x + source.H*scale, y}
	}
	clipped := w*scale > cell.W+1e-6 || h*scale > cell.H+1e-6
	return PrintPlacement{PageIndex: index, Width: source.W, Height: source.H, Transform: m, Clip: cell, Clipped: clipped}
}

// selectedPrintPageSet 预先确定本次打印实际选中的零基页码集合，避免读取未打印页
// 入参: pageCount 文档总页数, o 规范排版选项
// 返回: map[int]bool 选中页码集合, error 页码越界或为空错误
func selectedPrintPageSet(pageCount int, o PrintOptions) (map[int]bool, error) {
	if pageCount == 0 {
		return nil, fmt.Errorf("no pages to print")
	}
	indices := o.Pages
	if o.PageRange != "" {
		var err error
		indices, err = ParsePageRange(o.PageRange, pageCount)
		if err != nil {
			return nil, err
		}
	} else if o.Pages == nil {
		indices = make([]int, pageCount)
		for i := range indices {
			indices[i] = i
		}
	}
	needed := make(map[int]bool, len(indices))
	for _, index := range indices {
		if index < 0 || index >= pageCount {
			return nil, fmt.Errorf("print page index %d outside document", index)
		}
		if o.Parity == "odd" && index%2 != 0 || o.Parity == "even" && index%2 == 0 {
			continue
		}
		needed[index] = true
	}
	if len(needed) == 0 {
		return nil, fmt.Errorf("no pages selected for printing")
	}
	return needed, nil
}

// stripSVGOuterTag 剥离单页SVG的根标签外壳与制作软件元数据，保留内部图元与局部样式定义
// 入参: raw 完整单页SVG文本
// 返回: string 内部SVG片段
func stripSVGOuterTag(raw string) string {
	start := strings.Index(raw, "<svg")
	if start >= 0 {
		if endOpen := strings.IndexByte(raw[start:], '>'); endOpen >= 0 {
			raw = raw[start+endOpen+1:]
		}
	}
	if closeIdx := strings.LastIndex(raw, "</svg>"); closeIdx >= 0 {
		raw = raw[:closeIdx]
	}
	return strings.TrimPrefix(raw, svgCreatorMetadata)
}

// walkSVGFragment 顺序扫描SVG片段，将非元素内容透传至out并对开始或自闭合元素标签调用回调
// 入参: fragment SVG内部片段, out 非元素片段输出目标(可为nil), onTag 元素标签回调
func walkSVGFragment(fragment string, out svgTextWriter, onTag func(string)) {
	writeRaw := func(s string) {
		if out != nil {
			_, _ = out.WriteString(s)
		}
	}
	pos := 0
	for pos < len(fragment) {
		rel := strings.IndexByte(fragment[pos:], '<')
		if rel < 0 {
			writeRaw(fragment[pos:])
			return
		}
		tagStart := pos + rel
		writeRaw(fragment[pos:tagStart])
		rest := fragment[tagStart:]
		if strings.HasPrefix(rest, "<!--") {
			end := strings.Index(rest[4:], "-->")
			if end < 0 {
				writeRaw(rest)
				return
			}
			writeRaw(rest[:4+end+3])
			pos = tagStart + 4 + end + 3
			continue
		}
		if strings.HasPrefix(rest, "<![CDATA[") {
			end := strings.Index(rest[9:], "]]>")
			if end < 0 {
				writeRaw(rest)
				return
			}
			writeRaw(rest[:9+end+3])
			pos = tagStart + 9 + end + 3
			continue
		}
		if len(rest) < 2 || rest[1] == '/' || rest[1] == '!' || rest[1] == '?' {
			end := strings.IndexByte(rest, '>')
			if end < 0 {
				writeRaw(rest)
				return
			}
			writeRaw(rest[:end+1])
			pos = tagStart + end + 1
			continue
		}
		tagEnd := findSVGTagEnd(rest)
		if tagEnd < 0 {
			writeRaw(rest)
			return
		}
		onTag(rest[:tagEnd+1])
		pos = tagStart + tagEnd + 1
	}
}

// writeNamespacedSVGFragment 流式重写SVG标签属性中的局部标识与共享图片引用并直接写入输出流
// 入参: out 缓冲输出流, fragment SVG内部片段, prefix 唯一前缀, imageURLs 共享图片DataURL映射, sharedImages 顶层复用图片标识映射
// 返回: error 写入错误
func writeNamespacedSVGFragment(out *bufio.Writer, fragment, prefix string, imageURLs map[string]string, sharedImages map[printSharedImageKey]string) error {
	var firstErr error
	w := &svgErrWriter{out: out, err: &firstErr}
	walkSVGFragment(fragment, w, func(tag string) {
		if firstErr == nil {
			rewriteSVGTag(w, tag, prefix, imageURLs, sharedImages)
		}
	})
	return firstErr
}

// collectSVGImageKeys 收集单页SVG片段中可复用的自闭合图片标签键
// 入参: fragment SVG内部片段, imageURLs 图片资源映射
// 返回: []printSharedImageKey 可复用图片键列表
func collectSVGImageKeys(fragment string, imageURLs map[string]string) []printSharedImageKey {
	if len(imageURLs) == 0 {
		return nil
	}
	var keys []printSharedImageKey
	walkSVGFragment(fragment, nil, func(tag string) {
		if key, _, ok := parseSharedSVGImageTag(tag, imageURLs); ok {
			keys = append(keys, key)
		}
	})
	return keys
}

// parseSharedSVGImageTag 解析可跨页复用的自闭合SVG图片标签及其属性列表
// 入参: tag 完整XML元素标签, imageURLs 图片资源映射
// 返回: printSharedImageKey 图片键, []svgTagAttr 标签属性列表, bool 是否满足复用条件
func parseSharedSVGImageTag(tag string, imageURLs map[string]string) (printSharedImageKey, []svgTagAttr, bool) {
	if !strings.HasSuffix(tag, "/>") || len(tag) < 8 || !strings.HasPrefix(tag, "<image") || !isSVGAttrSpace(tag[6]) {
		return printSharedImageKey{}, nil, false
	}
	i := 6
	var attrs []svgTagAttr
	var href, width, height string
	for i < len(tag) {
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] == '>' || tag[i] == '/' {
			break
		}
		nameStart := i
		for i < len(tag) && !isSVGAttrSpace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '>' && tag[i] != '"' && tag[i] != '\'' {
			i++
		}
		if i == nameStart {
			return printSharedImageKey{}, nil, false
		}
		name := tag[nameStart:i]
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			return printSharedImageKey{}, nil, false
		}
		i++
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || (tag[i] != '"' && tag[i] != '\'') {
			return printSharedImageKey{}, nil, false
		}
		quote := tag[i]
		valStart := i + 1
		relEnd := strings.IndexByte(tag[valStart:], quote)
		if relEnd < 0 {
			return printSharedImageKey{}, nil, false
		}
		val := tag[valStart : valStart+relEnd]
		i = valStart + relEnd + 1
		switch name {
		case "href", "xlink:href":
			href = val
		case "width":
			width = val
		case "height":
			height = val
		case "preserveAspectRatio":
			return printSharedImageKey{}, nil, false
		}
		attrs = append(attrs, svgTagAttr{name: name, val: val, quote: quote})
	}
	if href == "" || width == "" || height == "" {
		return printSharedImageKey{}, nil, false
	}
	if imageURLs != nil {
		if _, ok := imageURLs[href]; !ok {
			return printSharedImageKey{}, nil, false
		}
	}
	return printSharedImageKey{name: href, width: width, height: height}, attrs, true
}

// findSVGTagEnd 定位XML开始或自闭合标签的结束尖括号，跳过引号内的尖括号
// 入参: s 从左尖括号开始的切片
// 返回: int 结束尖括号索引，未闭合时为-1
func findSVGTagEnd(s string) int {
	var quote byte
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
		} else if ch == '>' {
			return i
		}
	}
	return -1
}

// rewriteSVGTag 扫描单个XML元素标签并重写id、href、xlink:href与url(#...)属性引用
// 入参: out 输出目标, tag 单个完整XML元素标签, prefix 唯一前缀, imageURLs 共享图片DataURL映射, sharedImages 顶层复用图片标识映射
func rewriteSVGTag(out svgTextWriter, tag, prefix string, imageURLs map[string]string, sharedImages map[printSharedImageKey]string) {
	if len(sharedImages) != 0 {
		if key, attrs, ok := parseSharedSVGImageTag(tag, nil); ok {
			if sharedID, exists := sharedImages[key]; exists {
				_, _ = out.WriteString("<use")
				for _, attr := range attrs {
					if attr.name == "width" || attr.name == "height" || attr.name == "href" || attr.name == "xlink:href" {
						continue
					}
					val := rewriteSVGAttrValue(attr.name, attr.val, prefix, nil)
					_ = out.WriteByte(' ')
					_, _ = out.WriteString(attr.name)
					_ = out.WriteByte('=')
					_ = out.WriteByte(attr.quote)
					_, _ = out.WriteString(val)
					_ = out.WriteByte(attr.quote)
				}
				_, _ = out.WriteString(` href="#`)
				_, _ = out.WriteString(sharedID)
				_, _ = out.WriteString(`" xlink:href="#`)
				_, _ = out.WriteString(sharedID)
				_, _ = out.WriteString(`"/>`)
				return
			}
		}
	}
	i := 1
	for i < len(tag) && !isSVGAttrSpace(tag[i]) && tag[i] != '/' && tag[i] != '>' {
		i++
	}
	_, _ = out.WriteString(tag[:i])
	for i < len(tag) {
		wsStart := i
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		_, _ = out.WriteString(tag[wsStart:i])
		if i >= len(tag) || tag[i] == '>' || tag[i] == '/' {
			_, _ = out.WriteString(tag[i:])
			return
		}
		nameStart := i
		for i < len(tag) && !isSVGAttrSpace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '>' && tag[i] != '"' && tag[i] != '\'' {
			i++
		}
		if i == nameStart {
			_ = out.WriteByte(tag[i])
			i++
			continue
		}
		name := tag[nameStart:i]
		_, _ = out.WriteString(name)
		wsEq := i
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		_, _ = out.WriteString(tag[wsEq:i])
		if i >= len(tag) || tag[i] != '=' {
			continue
		}
		_ = out.WriteByte('=')
		i++
		wsVal := i
		for i < len(tag) && isSVGAttrSpace(tag[i]) {
			i++
		}
		_, _ = out.WriteString(tag[wsVal:i])
		if i >= len(tag) {
			return
		}
		if tag[i] == '"' || tag[i] == '\'' {
			quote := tag[i]
			valStart := i + 1
			relEnd := strings.IndexByte(tag[valStart:], quote)
			if relEnd < 0 {
				_, _ = out.WriteString(tag[i:])
				return
			}
			val := tag[valStart : valStart+relEnd]
			val = rewriteSVGAttrValue(name, val, prefix, imageURLs)
			_ = out.WriteByte(quote)
			_, _ = out.WriteString(val)
			_ = out.WriteByte(quote)
			i = valStart + relEnd + 1
			continue
		}
		rawStart := i
		for i < len(tag) && !isSVGAttrSpace(tag[i]) && tag[i] != '/' && tag[i] != '>' {
			i++
		}
		_, _ = out.WriteString(tag[rawStart:i])
	}
}

// rewriteSVGAttrValue 重写单个SVG属性值中的局部标识定义、井号引用与图片资源链接
// 入参: name 属性名称, val 属性原值, prefix 唯一前缀, imageURLs 共享图片DataURL映射
// 返回: string 重写后的属性值
func rewriteSVGAttrValue(name, val, prefix string, imageURLs map[string]string) string {
	if name == "id" {
		if val != "" {
			return prefix + val
		}
		return val
	}
	if name == "href" || name == "xlink:href" {
		if strings.HasPrefix(val, "#") && len(val) > 1 {
			return "#" + prefix + val[1:]
		}
		if dataURL, ok := imageURLs[val]; ok {
			return dataURL
		}
		return val
	}
	if strings.Contains(val, "url(#") {
		return strings.ReplaceAll(val, "url(#", "url(#"+prefix)
	}
	return val
}

// isSVGAttrSpace 判断字节是否为XML标签内的空白字符
// 入参: ch 待判断字节
// 返回: bool 是否为空白字符
func isSVGAttrSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

// WriteString 向底层缓冲写入字符串并在已出错时短路
// 入参: s 待写字符串
// 返回: int 写入字节数, error 写入错误
func (w *svgErrWriter) WriteString(s string) (int, error) {
	if *w.err != nil {
		return 0, *w.err
	}
	n, err := w.out.WriteString(s)
	if err != nil {
		*w.err = err
	}
	return n, err
}

// WriteByte 向底层缓冲写入单字节并在已出错时短路
// 入参: b 待写字节
// 返回: error 写入错误
func (w *svgErrWriter) WriteByte(b byte) error {
	if *w.err != nil {
		return *w.err
	}
	if err := w.out.WriteByte(b); err != nil {
		*w.err = err
		return err
	}
	return nil
}

// Layout 返回可供第三方预览和检查的独立布局副本
// 返回: PrintLayout 独立布局副本
func (p *PrintDocument) Layout() PrintLayout {
	if p == nil {
		return PrintLayout{CopiesLimit: -1}
	}
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	result := p.layout
	result.Sides = slices.Clone(result.Sides)
	for i := range result.Sides {
		result.Sides[i].Placements = slices.Clone(result.Sides[i].Placements)
	}
	return result
}

// Reconfigure 在相同文档快照上创建新的打印任务，不改变原任务的布局
// 入参: ctx 准备上下文, options 新排版选项
// 返回: *PrintDocument 独立打印任务, error 布局或读取错误
func (p *PrintDocument) Reconfigure(ctx context.Context, options PrintOptions) (*PrintDocument, error) {
	if p == nil {
		return nil, fmt.Errorf("nil print document")
	}
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	if p.closed || p.renderer == nil {
		return nil, fmt.Errorf("print document is closed")
	}
	p.forkMu.Lock()
	defer p.forkMu.Unlock()
	return p.renderer.PreparePrint(ctx, options)
}

// Close 释放任务持有的派生缓存、并发渲染池和快照，不关闭调用方借入的输入
// 返回: error 资源释放错误
func (p *PrintDocument) Close() error {
	if p == nil {
		return nil
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	p.pages.clear()
	p.poolMu.Lock()
	pooled := p.pool
	p.pool = nil
	p.poolMu.Unlock()
	var err error
	for _, worker := range pooled {
		if worker != nil {
			if closeErr := worker.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
	}
	if p.renderer == nil {
		return err
	}
	if closeErr := p.renderer.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	p.renderer = nil
	return err
}

// acquireWorker 在读锁保护下从并发池借用或通过Renderer.Fork派生独立渲染器，调用方必须执行返回释放回调
// 入参: ctx 输出Context
// 返回: *Renderer 独立渲染器, func(bool) 归还与解锁回调, error 关闭或派生错误
func (p *PrintDocument) acquireWorker(ctx context.Context) (*Renderer, func(bool), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	p.stateMu.RLock()
	if p.closed || p.renderer == nil {
		p.stateMu.RUnlock()
		return nil, nil, fmt.Errorf("print document is closed")
	}
	var worker *Renderer
	p.poolMu.Lock()
	if n := len(p.pool); n > 0 {
		worker = p.pool[n-1]
		p.pool[n-1] = nil
		p.pool = p.pool[:n-1]
	}
	p.poolMu.Unlock()
	if worker == nil {
		p.forkMu.Lock()
		var err error
		worker, err = p.renderer.Fork(ctx)
		p.forkMu.Unlock()
		if err != nil {
			p.stateMu.RUnlock()
			return nil, nil, err
		}
	}
	released := false
	release := func(reusable bool) {
		if released {
			return
		}
		released = true
		worker.pageContext = nil
		if reusable && ctx.Err() == nil {
			p.poolMu.Lock()
			if len(p.pool) < p.maxPool {
				p.pool = append(p.pool, worker)
				worker = nil
			}
			p.poolMu.Unlock()
		}
		if worker != nil {
			_ = worker.Close()
		}
		p.stateMu.RUnlock()
	}
	return worker, release, nil
}

// acquireWorkerLocked 在调用方已持stateMu读锁时借用或派生额外渲染器，避免嵌套RLock死锁
// 入参: ctx 输出Context
// 返回: *Renderer 独立渲染器, func(bool) 归还回调, error 派生或取消错误
func (p *PrintDocument) acquireWorkerLocked(ctx context.Context) (*Renderer, func(bool), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var worker *Renderer
	p.poolMu.Lock()
	if n := len(p.pool); n > 0 {
		worker = p.pool[n-1]
		p.pool[n-1] = nil
		p.pool = p.pool[:n-1]
	}
	p.poolMu.Unlock()
	if worker == nil {
		p.forkMu.Lock()
		var err error
		worker, err = p.renderer.Fork(ctx)
		p.forkMu.Unlock()
		if err != nil {
			return nil, nil, err
		}
	}
	released := false
	release := func(reusable bool) {
		if released {
			return
		}
		released = true
		worker.pageContext = nil
		if reusable && ctx.Err() == nil {
			p.poolMu.Lock()
			if len(p.pool) < p.maxPool {
				p.pool = append(p.pool, worker)
				worker = nil
			}
			p.poolMu.Unlock()
		}
		if worker != nil {
			_ = worker.Close()
		}
	}
	return worker, release, nil
}

// renderPrintImagesOrdered 激活并发渲染池执行有界有序滑窗光栅预渲染，调用方须在结束时调用cleanup
// 入参: ctx 输出Context, primary 调用方已持有的主渲染器, dpi 目标DPI, count 总纸面数
// 返回: func(int) (image.Image, error) 按序获取纸面图像回调, func() 资源回收函数
func (p *PrintDocument) renderPrintImagesOrdered(ctx context.Context, primary *Renderer, dpi float64, count int) (func(int) (image.Image, error), func()) {
	workers := min(p.maxPool, count)
	if rt := primary.runtime(); rt != nil && rt.options.Parallelism > 0 && rt.options.Parallelism < workers {
		workers = rt.options.Parallelism
	}
	if count < 2 || workers <= 1 {
		return func(i int) (image.Image, error) {
			return p.renderPrintImageWith(ctx, primary, i, dpi)
		}, func() {}
	}
	workCtx, cancel := context.WithCancel(ctx)
	extra := make([]*Renderer, 0, workers-1)
	releases := make([]func(bool), 0, workers-1)
	for range workers - 1 {
		w, rel, err := p.acquireWorkerLocked(workCtx)
		if err != nil {
			break
		}
		extra = append(extra, w)
		releases = append(releases, rel)
	}
	if len(extra) == 0 {
		cancel()
		return func(i int) (image.Image, error) {
			return p.renderPrintImageWith(ctx, primary, i, dpi)
		}, func() {}
	}
	allWorkers := make([]*Renderer, 0, 1+len(extra))
	allWorkers = append(allWorkers, primary)
	allWorkers = append(allWorkers, extra...)
	type rasterSlot struct {
		img image.Image
		err error
	}
	window := min(len(allWorkers), 8)
	slots := make([]chan rasterSlot, count)
	for i := range slots {
		slots[i] = make(chan rasterSlot, 1)
	}
	jobs := make(chan int, window)
	var wg sync.WaitGroup
	wg.Add(len(allWorkers))
	for _, w := range allWorkers {
		worker := w
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					slots[idx] <- rasterSlot{err: workCtx.Err()}
					continue
				}
				img, err := p.renderPrintImageWith(workCtx, worker, idx, dpi)
				slots[idx] <- rasterSlot{img: img, err: err}
			}
		}()
	}
	nextSubmit := 0
	submitUpTo := func(limit int) {
		for nextSubmit < count && nextSubmit < limit {
			if workCtx.Err() != nil {
				return
			}
			jobs <- nextSubmit
			nextSubmit++
		}
	}
	submitUpTo(window)
	cleaned := false
	cleanup := func() {
		if cleaned {
			return
		}
		cleaned = true
		cancel()
		close(jobs)
		wg.Wait()
		ok := ctx.Err() == nil
		for _, rel := range releases {
			rel(ok)
		}
	}
	get := func(i int) (image.Image, error) {
		if i < 0 || i >= count {
			return nil, fmt.Errorf("print side outside layout")
		}
		if i >= nextSubmit {
			submitUpTo(i + 1)
		}
		res := <-slots[i]
		slots[i] = nil
		if res.err != nil {
			cancel()
			return nil, res.err
		}
		submitUpTo(i + 1 + window)
		return res.img, nil
	}
	return get, cleanup
}

// PreparePrint 固定当前阅读入口、版本及配置，底层输入由调用方保持存活
// 入参: ctx 准备上下文, options 排版选项
// 返回: *PrintDocument 打印任务, error 准备错误
func (r *Renderer) PreparePrint(ctx context.Context, options PrintOptions) (*PrintDocument, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("missing print renderer")
	}
	if err := r.compatibility.Validate(); err != nil {
		return nil, err
	}
	if err := r.compression.Validate(); err != nil {
		return nil, err
	}
	o, err := normalizePrintOptions(options)
	if err != nil {
		return nil, err
	}
	view, err := r.Fork(ctx)
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = view.Close()
		}
	}()
	doc, err := view.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	needed, err := selectedPrintPageSet(len(doc.Pages.Page), o)
	if err != nil {
		return nil, err
	}
	boxes := make([]Box, len(doc.Pages.Page))
	for i, page := range doc.Pages.Page {
		if !needed[i] {
			boxes[i] = Box{W: 1, H: 1}
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		area, err := view.reader.readPageHeaderContext(ctx, page)
		if err != nil {
			return nil, err
		}
		boxes[i], err = view.PageBoxContext(ctx, &area)
		if err != nil {
			return nil, err
		}
	}
	layout, err := planPrint(boxes, o)
	if err != nil {
		return nil, err
	}
	layout.CopiesLimit = doc.Permissions.Copies
	view.printing = true
	view.printContents = string(o.Contents)
	view.renderAnnotations = true
	cleanup = false
	return &PrintDocument{renderer: view, maxPool: max(2, min(8, runtime.GOMAXPROCS(0))), layout: layout, options: o, pages: newRenderCache[int, []byte](view.runtime(), 32<<20)}, nil
}

// PreparePrint 从独立编辑快照创建打印任务，继承编辑器后端与字体配置，不修改源编辑器或撤销记录
// 入参: ctx 准备上下文, options 排版选项, rendererOptions 字体及后端覆盖配置
// 返回: *PrintDocument 打印任务, error 快照或准备错误
func (e *Editor) PreparePrint(ctx context.Context, options PrintOptions, rendererOptions ...RendererOption) (*PrintDocument, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e == nil {
		return nil, fmt.Errorf("missing print editor")
	}
	snapshot, err := e.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	reader, err := snapshot.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	opts := make([]RendererOption, 0, 3+len(rendererOptions))
	opts = append(opts, WithRenderBackends(e.backends))
	if len(e.fontDirs) > 0 {
		opts = append(opts, WithFontDirs(e.fontDirs...))
	}
	if len(e.fontFS) > 0 {
		opts = append(opts, WithFontFS(e.fontFS...))
	}
	opts = append(opts, rendererOptions...)
	renderer := NewRenderer(reader, opts...)
	return renderer.PreparePrint(ctx, options)
}

// WriteSVG 输出一个完整纸面的独立SVG，字体和图片内嵌，不依赖界面资源，支持多Goroutine并发调用
// 入参: ctx 输出Context, side 零基纸面索引, writer 输出流
// 返回: error 读取、后端、写入或取消错误；失败时调用方丢弃部分输出
func (p *PrintDocument) WriteSVG(ctx context.Context, side int, writer io.Writer) error {
	if p == nil {
		return fmt.Errorf("nil print document")
	}
	worker, release, err := p.acquireWorker(ctx)
	if err != nil {
		return err
	}
	ok := false
	defer func() { release(ok) }()
	if err := p.renderPrintSVGWith(ctx, worker, side, writer); err != nil {
		return err
	}
	ok = true
	return nil
}

// RenderImage 按指定DPI输出一个纸面的独立白底图像，dpi为0时采用任务配置，支持多Goroutine并发调用
// 入参: ctx 输出Context, side 零基纸面索引, dpi 输出分辨率
// 返回: image.Image 纸面图像, error 配置、读取、后端或取消错误
func (p *PrintDocument) RenderImage(ctx context.Context, side int, dpi float64) (image.Image, error) {
	if p == nil {
		return nil, fmt.Errorf("nil print document")
	}
	worker, release, err := p.acquireWorker(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() { release(ok) }()
	img, err := p.renderPrintImageWith(ctx, worker, side, dpi)
	if err != nil {
		return nil, err
	}
	ok = true
	return img, nil
}

// WriteHTML 输出不含应用脚本的独立打印文档，每个纸面按毫米尺寸分页
// 入参: ctx 输出Context, writer 输出流, title 文档标题
// 返回: error 输出或取消错误；调用方在字体和图片加载后触发打印
func (p *PrintDocument) WriteHTML(ctx context.Context, writer io.Writer, title string) error {
	if p == nil {
		return fmt.Errorf("nil print document")
	}
	worker, release, err := p.acquireWorker(ctx)
	if err != nil {
		return err
	}
	ok := false
	defer func() { release(ok) }()
	ctx, _, restore, err := p.printSideWith(ctx, worker, 0)
	if err != nil {
		return err
	}
	defer restore()
	if writer == nil {
		return fmt.Errorf("missing print writer")
	}
	bw := bufio.NewWriterSize(convertWriter{ctx: ctx, writer: writer, count: new(int64)}, 64<<10)
	if _, err := fmt.Fprintf(bw, `<!doctype html><html><head><meta charset="utf-8"><meta name="generator" content="`+ofdCreator+`"><title>%s</title><style>html,body{margin:0;padding:0;background:white}*{box-sizing:border-box}section{break-after:page;overflow:hidden;print-color-adjust:exact;-webkit-print-color-adjust:exact}section:last-child{break-after:auto}svg.sheet{display:block;width:100%%;height:100%%}@media screen{section{margin:12px auto;box-shadow:0 0 4px #888}}</style><style>`, html.EscapeString(title)); err != nil {
		return err
	}
	for i, side := range p.layout.Sides {
		if _, err := fmt.Fprintf(bw, "@page s%d{size:%gmm %gmm;margin:0}.s%d{page:s%d;width:%gmm;height:%gmm}", i, side.Width, side.Height, i, i, side.Width, side.Height); err != nil {
			return err
		}
	}
	if p.options.Raster || p.options.Grayscale {
		if worker.backends.SVG == nil {
			return fmt.Errorf("svg: %w", ErrBackendUnavailable)
		}
		if _, err := bw.WriteString("</style></head><body>"); err != nil {
			return err
		}
		nextImg, stopRender := p.renderPrintImagesOrdered(ctx, worker, p.options.DPI, len(p.layout.Sides))
		defer stopRender()
		for i, side := range p.layout.Sides {
			if err := ctx.Err(); err != nil {
				return err
			}
			img, err := nextImg(i)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(bw, `<section class="s%d"><svg class="sheet" xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="%gmm" height="%gmm" viewBox="0 0 %g %g">`+svgCreatorMetadata+`<rect width="100%%" height="100%%" fill="white"/><image width="%g" height="%g" xlink:href="data:image/png;base64,`, i, side.Width, side.Height, side.Width, side.Height, side.Width, side.Height); err != nil {
				return err
			}
			encoder := base64.NewEncoder(base64.StdEncoding, bw)
			if err := png.Encode(encoder, img); err != nil {
				return err
			}
			if err := encoder.Close(); err != nil {
				return err
			}
			if _, err := bw.WriteString(`"/></svg></section>`); err != nil {
				return err
			}
		}
		if _, err := bw.WriteString("</body></html>"); err != nil {
			return err
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		ok = true
		return nil
	}
	if err := p.writeVectorPrintHTMLWith(ctx, worker, bw); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	ok = true
	return nil
}

// WritePDF 将相同打印布局写成矢量PDF；显式图像或灰度模式按任务DPI输出
// 入参: ctx 输出Context, writer 输出流
// 返回: error 后端、读取、写入或取消错误；失败时调用方丢弃部分输出
func (p *PrintDocument) WritePDF(ctx context.Context, writer io.Writer) error {
	if p == nil {
		return fmt.Errorf("nil print document")
	}
	worker, release, err := p.acquireWorker(ctx)
	if err != nil {
		return err
	}
	ok := false
	defer func() { release(ok) }()
	ctx, _, restore, err := p.printSideWith(ctx, worker, 0)
	if err != nil {
		return err
	}
	defer restore()
	if writer == nil {
		return fmt.Errorf("missing print writer")
	}
	if worker.backends.PDF == nil {
		return fmt.Errorf("pdf: %w", ErrBackendUnavailable)
	}
	sheets := make([]codecpdf.PrintSheet, len(p.layout.Sides))
	raster := p.options.Raster || p.options.Grayscale
	for i, side := range p.layout.Sides {
		sheets[i] = codecpdf.PrintSheet{Width: side.Width, Height: side.Height}
		if raster {
			continue
		}
		sheets[i].Lines = p.printLines(side)
		sheets[i].Label, sheets[i].LabelX, sheets[i].LabelY = side.Label, side.LabelX, side.LabelY
		for _, placement := range side.Placements {
			sheets[i].Placements = append(sheets[i].Placements, codecpdf.PrintPlacement{Page: placement.PageIndex, Matrix: placement.Transform, Clip: [4]float64{placement.Clip.X, placement.Clip.Y, placement.Clip.W, placement.Clip.H}})
		}
	}
	info, err := buildPDFInfoDict(worker)
	if err != nil {
		return err
	}
	if raster {
		nextImg, stopRender := p.renderPrintImagesOrdered(ctx, worker, p.options.DPI, len(sheets))
		defer stopRender()
		if err := codecpdf.WritePrintImages(ctx, writer, sheets, info, nextImg); err != nil {
			return err
		}
		ok = true
		return nil
	}
	var indices []int
	for _, side := range p.layout.Sides {
		for _, placement := range side.Placements {
			indices = append(indices, placement.PageIndex)
		}
	}
	slices.Sort(indices)
	indices = slices.Compact(indices)
	if len(indices) == 0 {
		if err := codecpdf.WritePrintPDFWithLimit(ctx, writer, nil, 0, sheets, info, worker.runtime().pdfMaxStreamBytes()); err != nil {
			return err
		}
		ok = true
		return nil
	}
	source := editorSnapshotBuffer{spillLimit: worker.runtime().snapshotSpillLimit(), encryptSpill: worker.reader != nil && worker.reader.encryption != nil}
	defer func() { _ = source.Close() }()
	prevDPI := worker.dpi
	if p.options.DPI > 0 {
		worker.dpi = p.options.DPI
	}
	defer func() { worker.dpi = prevDPI }()
	if err := worker.RenderToMultiPagePDFContext(ctx, &source, indices...); err != nil {
		return err
	}
	for i := range sheets {
		for j := range sheets[i].Placements {
			sheets[i].Placements[j].Page, _ = slices.BinarySearch(indices, sheets[i].Placements[j].Page)
		}
	}
	if err := codecpdf.WritePrintPDFWithLimit(ctx, writer, &source, source.size, sheets, info, worker.runtime().pdfMaxStreamBytes()); err != nil {
		return err
	}
	ok = true
	return nil
}

// WriteXPS 将相同打印布局输出为带作业级PrintTicket的XPS 1.0矢量或光栅流
// 入参: ctx 输出Context, writer 输出流
// 返回: error 后端、读取、写入或取消错误
func (p *PrintDocument) WriteXPS(ctx context.Context, writer io.Writer) error {
	return p.writeXPSFormat(ctx, FormatXPS, writer)
}

// WriteOpenXPS 将相同打印布局输出为带作业级PrintTicket的OpenXPS矢量或光栅流
// 入参: ctx 输出Context, writer 输出流
// 返回: error 后端、读取、写入或取消错误
func (p *PrintDocument) WriteOpenXPS(ctx context.Context, writer io.Writer) error {
	return p.writeXPSFormat(ctx, FormatOXPS, writer)
}

// writeXPSFormat 将打印布局按指定XPS方言流式写出并嵌入PrintTicket打印设置
// 入参: ctx 输出Context, format 格式标识xps或oxps, writer 输出流
// 返回: error 写出错误
func (p *PrintDocument) writeXPSFormat(ctx context.Context, format string, writer io.Writer) error {
	if p == nil {
		return fmt.Errorf("nil print document")
	}
	worker, release, err := p.acquireWorker(ctx)
	if err != nil {
		return err
	}
	ok := false
	defer func() { release(ok) }()
	ctx, _, restore, err := p.printSideWith(ctx, worker, 0)
	if err != nil {
		return err
	}
	defer restore()
	if writer == nil {
		return fmt.Errorf("missing print writer")
	}
	if worker.backends.XPS == nil {
		return fmt.Errorf("xps: %w", ErrBackendUnavailable)
	}
	xpsFormat, err := codecxps.OutputFormat(format)
	if err != nil {
		return err
	}
	swOpts := xpsStreamWriteOptions(worker.compression, true)
	swOpts.EarlyExcludePrintTicket = false
	ticket, err := p.buildPrintTicket()
	if err != nil {
		return err
	}
	sheets := make([]codecxps.PrintSheet, len(p.layout.Sides))
	raster := p.options.Raster || p.options.Grayscale
	for i, side := range p.layout.Sides {
		sheets[i] = codecxps.PrintSheet{Width: side.Width, Height: side.Height}
		if raster {
			continue
		}
		sheets[i].Lines = p.printLines(side)
		sheets[i].Label, sheets[i].LabelX, sheets[i].LabelY = side.Label, side.LabelX, side.LabelY
		for _, placement := range side.Placements {
			if placement.Clip.W <= 0 || placement.Clip.H <= 0 {
				continue
			}
			sheets[i].Placements = append(sheets[i].Placements, codecxps.PrintPlacement{Page: placement.PageIndex, Matrix: placement.Transform, Clip: [4]float64{placement.Clip.X, placement.Clip.Y, placement.Clip.W, placement.Clip.H}})
		}
	}
	if raster {
		nextImg, stopRender := p.renderPrintImagesOrdered(ctx, worker, p.options.DPI, len(sheets))
		defer stopRender()
		if err := codecxps.WritePrintImages(ctx, writer, xpsFormat, swOpts, ticket, worker.compression.ImageQuality(), worker.compression.Mode == CompressionLossy, sheets, nextImg); err != nil {
			return err
		}
		ok = true
		return nil
	}
	var indices []int
	for _, sheet := range sheets {
		for _, placement := range sheet.Placements {
			indices = append(indices, placement.Page)
		}
	}
	slices.Sort(indices)
	indices = slices.Compact(indices)
	xpsReaderOpts := xpsgo.DefaultReaderOptions()
	worker.runtime().applyXPSLimits(&xpsReaderOpts.Limits)
	if len(indices) == 0 {
		if err := codecxps.WritePrintXPSWithOptions(ctx, writer, xpsFormat, swOpts, ticket, nil, 0, sheets, &xpsReaderOpts); err != nil {
			return err
		}
		ok = true
		return nil
	}
	source := editorSnapshotBuffer{spillLimit: worker.runtime().snapshotSpillLimit(), encryptSpill: worker.reader != nil && worker.reader.encryption != nil}
	defer func() { _ = source.Close() }()
	prevDPI := worker.dpi
	if p.options.DPI > 0 {
		worker.dpi = p.options.DPI
	}
	defer func() { worker.dpi = prevDPI }()
	if format == "oxps" {
		err = worker.RenderToMultiPageOpenXPSContext(ctx, &source, indices...)
	} else {
		err = worker.RenderToMultiPageXPSContext(ctx, &source, indices...)
	}
	if err != nil {
		return err
	}
	for i := range sheets {
		for j := range sheets[i].Placements {
			sheets[i].Placements[j].Page, _ = slices.BinarySearch(indices, sheets[i].Placements[j].Page)
		}
	}
	if err := codecxps.WritePrintXPSWithOptions(ctx, writer, xpsFormat, swOpts, ticket, &source, source.size, sheets, &xpsReaderOpts); err != nil {
		return err
	}
	ok = true
	return nil
}

// buildPrintTicket 根据PrintDocument打印配置构建标准PrintTicket设置
// 返回: *xpsgo.PrintSettings 作业级打印设置, error 构建错误
func (p *PrintDocument) buildPrintTicket() (*xpsgo.PrintSettings, error) {
	spec := xpsgo.PrintTicketSpec{}
	if len(p.layout.Sides) > 0 && p.layout.Sides[0].Width > 0 && p.layout.Sides[0].Height > 0 {
		spec.CustomWidthMicrons = int64(math.Round(p.layout.Sides[0].Width * 1000))
		spec.CustomHeightMicrons = int64(math.Round(p.layout.Sides[0].Height * 1000))
	}
	if p.options.Grayscale {
		spec.OutputColor = &xpsgo.PrintColor{Mode: xpsgo.PrintColorGrayscale}
	}
	if p.options.DPI > 0 {
		spec.Resolution = &xpsgo.PrintResolution{X: p.options.DPI, Y: p.options.DPI}
	}
	if p.layout.Copies > 1 {
		spec.Copies = p.layout.Copies
		if p.layout.Collate {
			spec.Collate = "Collated"
		} else {
			spec.Collate = "Uncollated"
		}
	}
	if p.options.Sides == PrintSidesAll {
		var duplex xpsgo.PrintDuplex
		switch p.layout.Duplex {
		case PrintDuplexLongEdge:
			duplex = xpsgo.PrintDuplexLongEdge
		case PrintDuplexShortEdge:
			duplex = xpsgo.PrintDuplexShortEdge
		default:
			duplex = xpsgo.PrintSimplex
		}
		spec.Duplex = &duplex
		spec.JobLevelDuplex = true
	}
	return xpsgo.BuildPrintTicket(spec)
}

// printSideWith 校验任务及纸面索引，返回归一化Context、当前纸面与恢复回调
// 入参: ctx 输出Context, worker 独立渲染器, index 零基纸面索引
// 返回: context.Context 归一化输出Context, PrintSide 当前纸面, func() Context恢复回调, error 状态、索引或取消错误
func (p *PrintDocument) printSideWith(ctx context.Context, worker *Renderer, index int) (context.Context, PrintSide, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ctx, PrintSide{}, nil, err
	}
	if worker == nil || p.closed {
		return ctx, PrintSide{}, nil, fmt.Errorf("print document is closed")
	}
	if index < 0 || index >= len(p.layout.Sides) {
		return ctx, PrintSide{}, nil, fmt.Errorf("print side outside layout")
	}
	prev := worker.pageContext
	worker.pageContext = ctx
	return ctx, p.layout.Sides[index], func() {
		worker.pageContext = prev
	}, nil
}

// renderPrintSVGWith 使用独立渲染器按统一布局输出矢量或显式光栅纸面
// 入参: ctx 输出Context, worker 独立渲染器, index 零基纸面索引, writer 输出流
// 返回: error 渲染、写入或取消错误
func (p *PrintDocument) renderPrintSVGWith(ctx context.Context, worker *Renderer, index int, writer io.Writer) error {
	ctx, side, restore, err := p.printSideWith(ctx, worker, index)
	if err != nil {
		return err
	}
	defer restore()
	if writer == nil {
		return fmt.Errorf("missing print writer")
	}
	if worker.backends.SVG == nil {
		return fmt.Errorf("svg: %w", ErrBackendUnavailable)
	}
	out := bufio.NewWriter(convertWriter{ctx: ctx, writer: writer, count: new(int64)})
	if _, err := fmt.Fprintf(out, `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="%gmm" height="%gmm" viewBox="0 0 %g %g">`+svgCreatorMetadata+`<rect width="100%%" height="100%%" fill="white"/>`, side.Width, side.Height, side.Width, side.Height); err != nil {
		return err
	}
	if p.options.Raster || p.options.Grayscale {
		img, err := p.renderPrintImageWith(ctx, worker, index, p.options.DPI)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, `<image width="%g" height="%g" xlink:href="data:image/png;base64,`, side.Width, side.Height); err != nil {
			return err
		}
		encoder := base64.NewEncoder(base64.StdEncoding, out)
		if err := png.Encode(encoder, img); err != nil {
			return err
		}
		if err := encoder.Close(); err != nil {
			return err
		}
		if _, err := out.WriteString(`"/>`); err != nil {
			return err
		}
	} else {
		for i, placement := range side.Placements {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := p.pages.load(ctx, placement.PageIndex, func() ([]byte, int, error) {
				page, err := worker.reader.readPageContentByIndexReadOnly(ctx, placement.PageIndex, false)
				if err != nil {
					return nil, 0, err
				}
				var output bytes.Buffer
				if err := worker.RenderToSVGContext(ctx, page, &output); err != nil {
					return nil, 0, err
				}
				return output.Bytes(), output.Cap(), nil
			})
			if err != nil {
				return err
			}
			c, m := placement.Clip, placement.Transform
			if _, err := fmt.Fprintf(out, `<defs><clipPath id="print%d"><rect x="%g" y="%g" width="%g" height="%g"/></clipPath></defs><g clip-path="url(#print%d)"><image width="%g" height="%g" transform="matrix(%g %g %g %g %g %g)" xlink:href="data:image/svg+xml;base64,`, i, c.X, c.Y, c.W, c.H, i, placement.Width, placement.Height, m[0], m[1], m[2], m[3], m[4], m[5]); err != nil {
				return err
			}
			encoder := base64.NewEncoder(base64.StdEncoding, out)
			if _, err := encoder.Write(data); err != nil {
				return err
			}
			if err := encoder.Close(); err != nil {
				return err
			}
			if _, err := out.WriteString(`"/></g>`); err != nil {
				return err
			}
		}
		for _, line := range p.printLines(side) {
			if _, err := fmt.Fprintf(out, `<path d="M %g %g L %g %g" fill="none" stroke="black" stroke-width="0.15"/>`, line[0], line[1], line[2], line[3]); err != nil {
				return err
			}
		}
		if side.Label != "" {
			if _, err := fmt.Fprintf(out, `<text x="%g" y="%g" font-family="sans-serif" font-size="2.8" fill="black">%s</text>`, side.LabelX, side.LabelY, html.EscapeString(side.Label)); err != nil {
				return err
			}
		}
	}
	if _, err := out.WriteString(`</svg>`); err != nil {
		return err
	}
	return out.Flush()
}

// renderPrintImageWith 使用独立渲染器仅保留当前纸面及单个源页图像，不积累整份文档像素
// 入参: ctx 输出Context, worker 独立渲染器, index 零基纸面索引, dpi 输出分辨率
// 返回: image.Image 白底纸面图像, error 渲染或取消错误
func (p *PrintDocument) renderPrintImageWith(ctx context.Context, worker *Renderer, index int, dpi float64) (image.Image, error) {
	ctx, side, restore, err := p.printSideWith(ctx, worker, index)
	if err != nil {
		return nil, err
	}
	defer restore()
	if dpi == 0 {
		dpi = p.options.DPI
	}
	if !printPositive(dpi) || dpi > 2400 {
		return nil, fmt.Errorf("invalid print DPI")
	}
	scale := dpi / 25.4
	w, h, err := (&RasterPage{Width: side.Width, Height: side.Height, DPI: dpi}).PixelSize()
	if err != nil {
		return nil, err
	}
	if worker.backends.Raster == nil {
		return nil, fmt.Errorf("raster scene: %w", ErrBackendUnavailable)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	type compiledKey struct {
		page int
		dpi  float64
	}
	compiledCache := make(map[compiledKey]*RasterPage)
	for _, placement := range side.Placements {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clip := placement.Clip
		if clip.W <= 0 || clip.H <= 0 {
			continue
		}
		x0, y0 := int(math.Ceil(clip.X*scale)), int(math.Ceil(clip.Y*scale))
		x1, y1 := int(math.Floor((clip.X+clip.W)*scale)), int(math.Floor((clip.Y+clip.H)*scale))
		if x0 >= x1 || y0 >= y1 {
			continue
		}
		rect := image.Rectangle{Min: image.Pt(x0, y0), Max: image.Pt(x1, y1)}.Intersect(dst.Bounds())
		if rect.Empty() {
			continue
		}
		m := placement.Transform
		factor := math.Hypot(m[0], m[1])
		if !printPositive(factor) {
			continue
		}
		compileDPI := printCompileDPI(placement.Width, placement.Height, dpi*factor)
		key := compiledKey{page: placement.PageIndex, dpi: compileDPI}
		compiled, ok := compiledCache[key]
		if !ok {
			page, err := worker.reader.readPageContentByIndexReadOnly(ctx, placement.PageIndex, false)
			if err != nil {
				return nil, err
			}
			prevDPI := worker.dpi
			worker.dpi = compileDPI
			compiled, err = worker.CompilePageContext(ctx, page)
			worker.dpi = prevDPI
			if err != nil {
				return nil, err
			}
			compiledCache[key] = compiled
		}
		tilePage, targetRect := transformRasterPageTile(compiled, rect, dpi, m, placement.Width, placement.Height)
		if tilePage == nil || targetRect.Empty() {
			continue
		}
		tileImg, err := worker.backends.Raster.Render(ctx, tilePage)
		if cancelErr := ctx.Err(); cancelErr != nil {
			return nil, cancelErr
		}
		if err != nil {
			return nil, err
		}
		if tileImg != nil {
			draw.Draw(dst, targetRect, tileImg, tileImg.Bounds().Min, draw.Over)
		}
	}
	lineThick := max(1, int(math.Round(0.15*scale)))
	halfLow := (lineThick - 1) / 2
	halfHigh := lineThick - 1 - halfLow
	for _, line := range p.printLines(side) {
		x0, y0, x1, y1 := line[0]*scale, line[1]*scale, line[2]*scale, line[3]*scale
		steps := max(1, int(math.Ceil(math.Max(math.Abs(x1-x0), math.Abs(y1-y0)))))
		for i := 0; i <= steps; i++ {
			t := float64(i) / float64(steps)
			px := min(max(0, int(math.Round(x0+(x1-x0)*t))), w-1)
			py := min(max(0, int(math.Round(y0+(y1-y0)*t))), h-1)
			for dy := -halfLow; dy <= halfHigh; dy++ {
				yy := py + dy
				if yy < 0 || yy >= h {
					continue
				}
				for dx := -halfLow; dx <= halfHigh; dx++ {
					xx := px + dx
					if xx >= 0 && xx < w {
						off := dst.PixOffset(xx, yy)
						dst.Pix[off], dst.Pix[off+1], dst.Pix[off+2], dst.Pix[off+3] = 0, 0, 0, 255
					}
				}
			}
		}
	}
	if side.Label != "" {
		label := image.NewRGBA(image.Rect(0, 0, len(side.Label)*7, 13))
		(&font.Drawer{Dst: label, Src: image.Black, Face: basicfont.Face7x13, Dot: fixed.P(0, 11)}).DrawString(side.Label)
		x, y := int(side.LabelX*scale), int((side.LabelY-2.8)*scale)
		width, height := int(math.Round(float64(label.Bounds().Dx())*2.8/13*scale)), max(1, int(math.Round(2.8*scale)))
		xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+max(1, width), y+height), label, label.Bounds(), draw.Over, nil)
	}
	if p.options.Grayscale {
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			row := dst.Pix[y*dst.Stride : y*dst.Stride+rowBytes]
			for i := 0; i < len(row); i += 4 {
				v := uint8((uint32(row[i])*19595 + uint32(row[i+1])*38470 + uint32(row[i+2])*7471 + 32768) >> 16)
				row[i], row[i+1], row[i+2] = v, v, v
			}
		}
	}
	return dst, ctx.Err()
}

// printLines 生成纸面边框和位于可打印区域内的裁切标记
// 入参: side 当前输出纸面
// 返回: [][4]float64 毫米坐标线段
func (p *PrintDocument) printLines(side PrintSide) [][4]float64 {
	var result [][4]float64
	for _, placement := range side.Placements {
		b := placement.Clip
		if p.options.Borders && b.W > 0 && b.H > 0 {
			result = append(result, [4]float64{b.X, b.Y, b.X + b.W, b.Y}, [4]float64{b.X, b.Y, b.X, b.Y + b.H}, [4]float64{b.X + b.W, b.Y, b.X + b.W, b.Y + b.H}, [4]float64{b.X, b.Y + b.H, b.X + b.W, b.Y + b.H})
		}
		if p.options.CropMarks {
			limits := b
			m := placement.Transform
			x0, y0, x1, y1 := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
			for _, point := range [][2]float64{{0, 0}, {placement.Width, 0}, {0, placement.Height}, {placement.Width, placement.Height}} {
				x, y := m[0]*point[0]+m[2]*point[1]+m[4], m[1]*point[0]+m[3]*point[1]+m[5]
				x0, y0, x1, y1 = math.Min(x0, x), math.Min(y0, y), math.Max(x1, x), math.Max(y1, y)
			}
			if side.TileColumns > 0 {
				if side.TileColumn > 1 {
					b.X += p.options.Overlap / 2
					b.W -= p.options.Overlap / 2
				}
				if side.TileColumn < side.TileColumns {
					b.W -= p.options.Overlap / 2
				}
				if side.TileRow > 1 {
					b.Y += p.options.Overlap / 2
					b.H -= p.options.Overlap / 2
				}
				if side.TileRow < side.TileRows {
					b.H -= p.options.Overlap / 2
				}
			}
			x0, y0, x1, y1 = math.Max(x0, b.X), math.Max(y0, b.Y), math.Min(x1, b.X+b.W), math.Min(y1, b.Y+b.H)
			b = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
			if b.W <= 0 || b.H <= 0 {
				continue
			}
			for _, x := range []float64{b.X, b.X + b.W} {
				for _, y := range []float64{b.Y, b.Y + b.H} {
					dx, dy, roomX, roomY := -1.0, -1.0, x-limits.X, y-limits.Y
					if x > b.X {
						dx = 1
						roomX = limits.X + limits.W - x
					}
					if y > b.Y {
						dy = 1
						roomY = limits.Y + limits.H - y
					}
					if roomX > 0.7 {
						result = append(result, [4]float64{x + dx*0.5, y, x + dx*math.Min(3.5, roomX-0.1), y})
					}
					if roomY > 0.7 {
						result = append(result, [4]float64{x, y + dy*0.5, x, y + dy*math.Min(3.5, roomY-0.1)})
					}
				}
			}
		}
	}
	return result
}

// writeVectorPrintHTMLWith 使用独立渲染器以跨页共享单份字体和流式内联SVG输出矢量打印文档，降低峰值内存占用
// 入参: ctx 输出Context, worker 独立渲染器, out 缓冲输出流
// 返回: error 渲染或写入错误
func (p *PrintDocument) writeVectorPrintHTMLWith(ctx context.Context, worker *Renderer, out *bufio.Writer) error {
	emitted := make(map[string]bool)
	pageFragments := make(map[int]string)
	pageBoxes := make(map[int]Box)
	pageRemUses := make(map[int]int)
	imageURLs := make(map[string]string)
	var buf bytes.Buffer
	for _, side := range p.layout.Sides {
		for _, placement := range side.Placements {
			pageRemUses[placement.PageIndex]++
			if _, exists := pageFragments[placement.PageIndex]; exists {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := worker.reader.readPageContentByIndexReadOnly(ctx, placement.PageIndex, false)
			if err != nil {
				return err
			}
			box, err := worker.PageBoxContext(ctx, page)
			if err != nil {
				return err
			}
			buf.Reset()
			res, err := worker.RenderPreviewContext(ctx, page, &buf, PreviewOptions{KnownResources: maps.Clone(emitted)})
			if err != nil {
				return err
			}
			for _, f := range res.Fonts {
				if !emitted[f.Name] {
					emitted[f.Name] = true
					if _, err := fmt.Fprintf(out, "@font-face{font-family:'%s';font-style:%s;font-weight:%d;src:url(data:font/sfnt;base64,%s)}.%s{font-family:'%s'!important}", f.Name, f.Style, f.Weight, base64.StdEncoding.EncodeToString(f.Data), f.Name, f.Name); err != nil {
						return err
					}
				}
			}
			for _, img := range res.Images {
				if !emitted[img.Name] {
					emitted[img.Name] = true
					imageURLs[img.Name] = "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
				}
			}
			pageBoxes[placement.PageIndex] = box
			pageFragments[placement.PageIndex] = stripSVGOuterTag(buf.String())
			if buf.Cap() > 4<<20 {
				buf = bytes.Buffer{}
			}
		}
	}
	buf = bytes.Buffer{}
	pageImageKeys := make(map[int][]printSharedImageKey, len(pageFragments))
	for pageIdx, fragment := range pageFragments {
		pageImageKeys[pageIdx] = collectSVGImageKeys(fragment, imageURLs)
	}
	imageUseCounts := make(map[printSharedImageKey]int)
	for _, side := range p.layout.Sides {
		for _, placement := range side.Placements {
			for _, key := range pageImageKeys[placement.PageIndex] {
				imageUseCounts[key]++
			}
		}
	}
	clear(pageImageKeys)
	var sharedKeys []printSharedImageKey
	for key, count := range imageUseCounts {
		if count > 1 {
			sharedKeys = append(sharedKeys, key)
		}
	}
	slices.SortFunc(sharedKeys, func(a, b printSharedImageKey) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		if c := strings.Compare(a.width, b.width); c != 0 {
			return c
		}
		return strings.Compare(a.height, b.height)
	})
	sharedImages := make(map[printSharedImageKey]string, len(sharedKeys))
	sharedDefs := make([]printSharedImageDef, len(sharedKeys))
	for i, key := range sharedKeys {
		id := fmt.Sprintf("shared_img_%d", i)
		sharedImages[key] = id
		sharedDefs[i] = printSharedImageDef{id: id, width: key.width, height: key.height, url: imageURLs[key.name]}
	}
	if _, err := out.WriteString("</style></head><body>"); err != nil {
		return err
	}
	for sIdx, side := range p.layout.Sides {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, `<section class="s%d"><svg class="sheet" xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="%gmm" height="%gmm" viewBox="0 0 %g %g">`, sIdx, side.Width, side.Height, side.Width, side.Height); err != nil {
			return err
		}
		if sIdx == 0 && len(sharedDefs) != 0 {
			if _, err := out.WriteString(`<defs>`); err != nil {
				return err
			}
			for _, def := range sharedDefs {
				if _, err := fmt.Fprintf(out, `<image id="%s" width="%s" height="%s" href="%s" xlink:href="%s"/>`, def.id, def.width, def.height, def.url, def.url); err != nil {
					return err
				}
			}
			if _, err := out.WriteString(`</defs>`); err != nil {
				return err
			}
			sharedDefs = nil
		}
		if _, err := out.WriteString(`<rect width="100%" height="100%" fill="white"/>`); err != nil {
			return err
		}
		for pIdx, placement := range side.Placements {
			c, m := placement.Clip, placement.Transform
			box := pageBoxes[placement.PageIndex]
			prefix := fmt.Sprintf("s%dp%d_", sIdx, pIdx)
			clipID := fmt.Sprintf("pclip_%d_%d", sIdx, pIdx)
			if _, err := fmt.Fprintf(out, `<defs><clipPath id="%s"><rect x="%g" y="%g" width="%g" height="%g"/></clipPath></defs><g clip-path="url(#%s)"><g transform="matrix(%g %g %g %g %g %g)"><svg width="%g" height="%g" viewBox="0 0 %g %g" overflow="hidden">`, clipID, c.X, c.Y, c.W, c.H, clipID, m[0], m[1], m[2], m[3], m[4], m[5], placement.Width, placement.Height, box.W, box.H); err != nil {
				return err
			}
			if err := writeNamespacedSVGFragment(out, pageFragments[placement.PageIndex], prefix, imageURLs, sharedImages); err != nil {
				return err
			}
			if _, err := out.WriteString(`</svg></g></g>`); err != nil {
				return err
			}
			pageRemUses[placement.PageIndex]--
			if pageRemUses[placement.PageIndex] <= 0 {
				delete(pageFragments, placement.PageIndex)
			}
		}
		for _, line := range p.printLines(side) {
			if _, err := fmt.Fprintf(out, `<path d="M %g %g L %g %g" fill="none" stroke="black" stroke-width="0.15"/>`, line[0], line[1], line[2], line[3]); err != nil {
				return err
			}
		}
		if side.Label != "" {
			if _, err := fmt.Fprintf(out, `<text x="%g" y="%g" font-family="sans-serif" font-size="2.8" fill="black">%s</text>`, side.LabelX, side.LabelY, html.EscapeString(side.Label)); err != nil {
				return err
			}
		}
		if _, err := out.WriteString("</svg></section>"); err != nil {
			return err
		}
	}
	_, err := out.WriteString("</body></html>")
	return err
}
