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
	"fmt"
	"image/color"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// 支持的工业与国标条码类型
const (
	BarcodeQR      BarcodeKind = "qr"
	BarcodeCode128 BarcodeKind = "code128"
	BarcodeEAN13   BarcodeKind = "ean13"
	BarcodePDF417  BarcodeKind = "pdf417"
)

// 条码默认颜色与编码常量
const (
	barcodeDefaultForeground = "#000000"
	barcodeDefaultBackground = "#FFFFFF"
	qrModeNumeric            = 1
	qrModeAlnum              = 2
	qrModeByte               = 4
	pdf417StartPattern       = 0x1fea8
	pdf417StopPattern        = 0x3fa29
	pdf417LatchText          = 900
	pdf417LatchByte          = 901
	pdf417LatchNumeric       = 902
	pdf417LatchByte6         = 924
	barcodeMaxDimension      = 1e6
	qrMaxContentLen          = 7089
	pdf417MaxContentLen      = 2800
)

// qrECPerBlock 为ISO/IEC18004表9各版本及纠错等级的单块纠错码字数
var qrECPerBlock = [4][40]int{
	{7, 10, 15, 20, 26, 18, 20, 24, 30, 18, 20, 24, 26, 30, 22, 24, 28, 30, 28, 28, 28, 28, 30, 30, 26, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
	{10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26, 26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28},
	{13, 22, 18, 26, 18, 24, 18, 22, 20, 24, 28, 26, 24, 20, 30, 24, 28, 28, 26, 30, 28, 30, 30, 30, 30, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
	{17, 28, 22, 16, 22, 28, 26, 26, 24, 28, 24, 28, 22, 24, 24, 30, 28, 28, 26, 28, 30, 24, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
}

// qrNumBlocks 为ISO/IEC18004表9各版本及纠错等级的总RS块数
var qrNumBlocks = [4][40]int{
	{1, 1, 1, 1, 1, 2, 2, 2, 2, 4, 4, 4, 4, 4, 6, 6, 6, 6, 7, 8, 8, 9, 9, 10, 12, 12, 12, 13, 14, 15, 16, 17, 18, 19, 19, 20, 21, 22, 24, 25},
	{1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16, 17, 17, 18, 20, 21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49},
	{1, 1, 2, 2, 4, 4, 6, 6, 8, 8, 8, 10, 12, 16, 12, 17, 16, 18, 21, 20, 23, 23, 25, 27, 29, 34, 34, 35, 38, 40, 43, 45, 48, 51, 53, 56, 59, 62, 65, 68},
	{1, 1, 2, 4, 4, 4, 5, 6, 8, 8, 11, 11, 16, 16, 18, 16, 19, 21, 25, 25, 25, 34, 30, 32, 35, 37, 40, 42, 45, 48, 51, 54, 57, 60, 63, 66, 70, 74, 77, 81},
}

// qrFormatECBits 为L/M/Q/H对应的2位格式信息编码
var qrFormatECBits = [4]int{1, 0, 3, 2}

// qrAlnumChars 为QR字母数字模式45字符集
var qrAlnumChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ $%*+-./:"

// qrGFExp与qrGFLog为GF(256)本原多项式0x11D查表，qrRSGenTable缓存全部标准纠错字节数生成多项式
var (
	qrGFExp      [512]byte
	qrGFLog      [256]byte
	qrRSGenTable [31][]byte
)

// code128Patterns 为ISO/IEC15417全部107个条空宽度模式
var code128Patterns = [107]string{
	"212222", "222122", "222221", "121223", "121322", "131222", "122213", "122312", "132212", "221213",
	"221312", "231212", "112232", "122132", "122231", "113222", "123122", "123221", "223211", "221132",
	"221231", "213212", "223112", "312131", "311222", "321122", "321221", "312212", "322112", "322211",
	"212123", "212321", "232121", "111323", "131123", "131321", "112313", "132113", "132311", "211313",
	"231113", "231311", "112133", "112331", "132131", "113123", "113321", "133121", "313121", "211331",
	"231131", "213113", "213311", "213131", "311123", "311321", "331121", "312113", "312311", "332111",
	"314111", "221411", "431111", "111224", "111422", "121124", "121421", "141122", "141221", "112214",
	"112412", "122114", "122411", "142112", "142211", "241211", "221114", "413111", "241112", "134111",
	"111242", "121142", "121241", "114212", "124112", "124211", "411212", "421112", "421211", "212141",
	"214121", "412121", "111143", "111341", "131141", "114113", "114311", "411113", "411311", "113141",
	"114131", "311141", "411131", "211412", "211214", "211232", "2331112",
}

// ean13LPatterns 为ISO/IEC15420左侧L编码7位比特表
var ean13LPatterns = [10]uint8{0x0d, 0x19, 0x13, 0x3d, 0x23, 0x31, 0x2f, 0x3b, 0x37, 0x0b}

// ean13ParityMap 为EAN-13首数字对应的左6位L/G奇偶序列
var ean13ParityMap = [10]string{
	"LLLLLL", "LLGLGG", "LLGGLG", "LLGGGL", "LGLLGG",
	"LGGLLG", "LGGGLL", "LGLGLG", "LGLGGL", "LGGLGL",
}

// pdf417MixedChars 为PDF417文本压缩Mixed子模式字符表
var pdf417MixedChars = "0123456789&\r\t,:#-.$/+%*=^"

// pdf417PunctChars 为PDF417文本压缩Punctuation子模式字符表
var pdf417PunctChars = ";<>@[\\]_`~!\r\t,:\n-.$/\"|*()?{}'"

// pdf417Codewords 为ISO/IEC15438附录A表A.1的3簇929项17模块比特编码表
var pdf417Codewords = [3][929]uint32{
	{
		0x1d5c0, 0x1eaf0, 0x1f57c, 0x1d4e0, 0x1ea78, 0x1f53e, 0x1a8c0, 0x1d470, 0x1a860, 0x15040, 0x1a830, 0x15020,
		0x1adc0, 0x1d6f0, 0x1eb7c, 0x1ace0, 0x1d678, 0x1eb3e, 0x158c0, 0x1ac70, 0x15860, 0x15dc0, 0x1aef0, 0x1d77c,
		0x15ce0, 0x1ae78, 0x1d73e, 0x15c70, 0x1ae3c, 0x15ef0, 0x1af7c, 0x15e78, 0x1af3e, 0x15f7c, 0x1f5fa, 0x1d2e0,
		0x1e978, 0x1f4be, 0x1a4c0, 0x1d270, 0x1e93c, 0x1a460, 0x1d238, 0x14840, 0x1a430, 0x1d21c, 0x14820, 0x1a418,
		0x14810, 0x1a6e0, 0x1d378, 0x1e9be, 0x14cc0, 0x1a670, 0x1d33c, 0x14c60, 0x1a638, 0x1d31e, 0x14c30, 0x1a61c,
		0x14ee0, 0x1a778, 0x1d3be, 0x14e70, 0x1a73c, 0x14e38, 0x1a71e, 0x14f78, 0x1a7be, 0x14f3c, 0x14f1e, 0x1a2c0,
		0x1d170, 0x1e8bc, 0x1a260, 0x1d138, 0x1e89e, 0x14440, 0x1a230, 0x1d11c, 0x14420, 0x1a218, 0x14410, 0x14408,
		0x146c0, 0x1a370, 0x1d1bc, 0x14660, 0x1a338, 0x1d19e, 0x14630, 0x1a31c, 0x14618, 0x1460c, 0x14770, 0x1a3bc,
		0x14738, 0x1a39e, 0x1471c, 0x147bc, 0x1a160, 0x1d0b8, 0x1e85e, 0x14240, 0x1a130, 0x1d09c, 0x14220, 0x1a118,
		0x1d08e, 0x14210, 0x1a10c, 0x14208, 0x1a106, 0x14360, 0x1a1b8, 0x1d0de, 0x14330, 0x1a19c, 0x14318, 0x1a18e,
		0x1430c, 0x14306, 0x1a1de, 0x1438e, 0x14140, 0x1a0b0, 0x1d05c, 0x14120, 0x1a098, 0x1d04e, 0x14110, 0x1a08c,
		0x14108, 0x1a086, 0x14104, 0x141b0, 0x14198, 0x1418c, 0x140a0, 0x1d02e, 0x1a04c, 0x1a046, 0x14082, 0x1cae0,
		0x1e578, 0x1f2be, 0x194c0, 0x1ca70, 0x1e53c, 0x19460, 0x1ca38, 0x1e51e, 0x12840, 0x19430, 0x12820, 0x196e0,
		0x1cb78, 0x1e5be, 0x12cc0, 0x19670, 0x1cb3c, 0x12c60, 0x19638, 0x12c30, 0x12c18, 0x12ee0, 0x19778, 0x1cbbe,
		0x12e70, 0x1973c, 0x12e38, 0x12e1c, 0x12f78, 0x197be, 0x12f3c, 0x12fbe, 0x1dac0, 0x1ed70, 0x1f6bc, 0x1da60,
		0x1ed38, 0x1f69e, 0x1b440, 0x1da30, 0x1ed1c, 0x1b420, 0x1da18, 0x1ed0e, 0x1b410, 0x1da0c, 0x192c0, 0x1c970,
		0x1e4bc, 0x1b6c0, 0x19260, 0x1c938, 0x1e49e, 0x1b660, 0x1db38, 0x1ed9e, 0x16c40, 0x12420, 0x19218, 0x1c90e,
		0x16c20, 0x1b618, 0x16c10, 0x126c0, 0x19370, 0x1c9bc, 0x16ec0, 0x12660, 0x19338, 0x1c99e, 0x16e60, 0x1b738,
		0x1db9e, 0x16e30, 0x12618, 0x16e18, 0x12770, 0x193bc, 0x16f70, 0x12738, 0x1939e, 0x16f38, 0x1b79e, 0x16f1c,
		0x127bc, 0x16fbc, 0x1279e, 0x16f9e, 0x1d960, 0x1ecb8, 0x1f65e, 0x1b240, 0x1d930, 0x1ec9c, 0x1b220, 0x1d918,
		0x1ec8e, 0x1b210, 0x1d90c, 0x1b208, 0x1b204, 0x19160, 0x1c8b8, 0x1e45e, 0x1b360, 0x19130, 0x1c89c, 0x16640,
		0x12220, 0x1d99c, 0x1c88e, 0x16620, 0x12210, 0x1910c, 0x16610, 0x1b30c, 0x19106, 0x12204, 0x12360, 0x191b8,
		0x1c8de, 0x16760, 0x12330, 0x1919c, 0x16730, 0x1b39c, 0x1918e, 0x16718, 0x1230c, 0x12306, 0x123b8, 0x191de,
		0x167b8, 0x1239c, 0x1679c, 0x1238e, 0x1678e, 0x167de, 0x1b140, 0x1d8b0, 0x1ec5c, 0x1b120, 0x1d898, 0x1ec4e,
		0x1b110, 0x1d88c, 0x1b108, 0x1d886, 0x1b104, 0x1b102, 0x12140, 0x190b0, 0x1c85c, 0x16340, 0x12120, 0x19098,
		0x1c84e, 0x16320, 0x1b198, 0x1d8ce, 0x16310, 0x12108, 0x19086, 0x16308, 0x1b186, 0x16304, 0x121b0, 0x190dc,
		0x163b0, 0x12198, 0x190ce, 0x16398, 0x1b1ce, 0x1638c, 0x12186, 0x16386, 0x163dc, 0x163ce, 0x1b0a0, 0x1d858,
		0x1ec2e, 0x1b090, 0x1d84c, 0x1b088, 0x1d846, 0x1b084, 0x1b082, 0x120a0, 0x19058, 0x1c82e, 0x161a0, 0x12090,
		0x1904c, 0x16190, 0x1b0cc, 0x19046, 0x16188, 0x12084, 0x16184, 0x12082, 0x120d8, 0x161d8, 0x161cc, 0x161c6,
		0x1d82c, 0x1d826, 0x1b042, 0x1902c, 0x12048, 0x160c8, 0x160c4, 0x160c2, 0x18ac0, 0x1c570, 0x1e2bc, 0x18a60,
		0x1c538, 0x11440, 0x18a30, 0x1c51c, 0x11420, 0x18a18, 0x11410, 0x11408, 0x116c0, 0x18b70, 0x1c5bc, 0x11660,
		0x18b38, 0x1c59e, 0x11630, 0x18b1c, 0x11618, 0x1160c, 0x11770, 0x18bbc, 0x11738, 0x18b9e, 0x1171c, 0x117bc,
		0x1179e, 0x1cd60, 0x1e6b8, 0x1f35e, 0x19a40, 0x1cd30, 0x1e69c, 0x19a20, 0x1cd18, 0x1e68e, 0x19a10, 0x1cd0c,
		0x19a08, 0x1cd06, 0x18960, 0x1c4b8, 0x1e25e, 0x19b60, 0x18930, 0x1c49c, 0x13640, 0x11220, 0x1cd9c, 0x1c48e,
		0x13620, 0x19b18, 0x1890c, 0x13610, 0x11208, 0x13608, 0x11360, 0x189b8, 0x1c4de, 0x13760, 0x11330, 0x1cdde,
		0x13730, 0x19b9c, 0x1898e, 0x13718, 0x1130c, 0x1370c, 0x113b8, 0x189de, 0x137b8, 0x1139c, 0x1379c, 0x1138e,
		0x113de, 0x137de, 0x1dd40, 0x1eeb0, 0x1f75c, 0x1dd20, 0x1ee98, 0x1f74e, 0x1dd10, 0x1ee8c, 0x1dd08, 0x1ee86,
		0x1dd04, 0x19940, 0x1ccb0, 0x1e65c, 0x1bb40, 0x19920, 0x1eedc, 0x1e64e, 0x1bb20, 0x1dd98, 0x1eece, 0x1bb10,
		0x19908, 0x1cc86, 0x1bb08, 0x1dd86, 0x19902, 0x11140, 0x188b0, 0x1c45c, 0x13340, 0x11120, 0x18898, 0x1c44e,
		0x17740, 0x13320, 0x19998, 0x1ccce, 0x17720, 0x1bb98, 0x1ddce, 0x18886, 0x17710, 0x13308, 0x19986, 0x17708,
		0x11102, 0x111b0, 0x188dc, 0x133b0, 0x11198, 0x188ce, 0x177b0, 0x13398, 0x199ce, 0x17798, 0x1bbce, 0x11186,
		0x13386, 0x111dc, 0x133dc, 0x111ce, 0x177dc, 0x133ce, 0x1dca0, 0x1ee58, 0x1f72e, 0x1dc90, 0x1ee4c, 0x1dc88,
		0x1ee46, 0x1dc84, 0x1dc82, 0x198a0, 0x1cc58, 0x1e62e, 0x1b9a0, 0x19890, 0x1ee6e, 0x1b990, 0x1dccc, 0x1cc46,
		0x1b988, 0x19884, 0x1b984, 0x19882, 0x1b982, 0x110a0, 0x18858, 0x1c42e, 0x131a0, 0x11090, 0x1884c, 0x173a0,
		0x13190, 0x198cc, 0x18846, 0x17390, 0x1b9cc, 0x11084, 0x17388, 0x13184, 0x11082, 0x13182, 0x110d8, 0x1886e,
		0x131d8, 0x110cc, 0x173d8, 0x131cc, 0x110c6, 0x173cc, 0x131c6, 0x110ee, 0x173ee, 0x1dc50, 0x1ee2c, 0x1dc48,
		0x1ee26, 0x1dc44, 0x1dc42, 0x19850, 0x1cc2c, 0x1b8d0, 0x19848, 0x1cc26, 0x1b8c8, 0x1dc66, 0x1b8c4, 0x19842,
		0x1b8c2, 0x11050, 0x1882c, 0x130d0, 0x11048, 0x18826, 0x171d0, 0x130c8, 0x19866, 0x171c8, 0x1b8e6, 0x11042,
		0x171c4, 0x130c2, 0x171c2, 0x130ec, 0x171ec, 0x171e6, 0x1ee16, 0x1dc22, 0x1cc16, 0x19824, 0x19822, 0x11028,
		0x13068, 0x170e8, 0x11022, 0x13062, 0x18560, 0x10a40, 0x18530, 0x10a20, 0x18518, 0x1c28e, 0x10a10, 0x1850c,
		0x10a08, 0x18506, 0x10b60, 0x185b8, 0x1c2de, 0x10b30, 0x1859c, 0x10b18, 0x1858e, 0x10b0c, 0x10b06, 0x10bb8,
		0x185de, 0x10b9c, 0x10b8e, 0x10bde, 0x18d40, 0x1c6b0, 0x1e35c, 0x18d20, 0x1c698, 0x18d10, 0x1c68c, 0x18d08,
		0x1c686, 0x18d04, 0x10940, 0x184b0, 0x1c25c, 0x11b40, 0x10920, 0x1c6dc, 0x1c24e, 0x11b20, 0x18d98, 0x1c6ce,
		0x11b10, 0x10908, 0x18486, 0x11b08, 0x18d86, 0x10902, 0x109b0, 0x184dc, 0x11bb0, 0x10998, 0x184ce, 0x11b98,
		0x18dce, 0x11b8c, 0x10986, 0x109dc, 0x11bdc, 0x109ce, 0x11bce, 0x1cea0, 0x1e758, 0x1f3ae, 0x1ce90, 0x1e74c,
		0x1ce88, 0x1e746, 0x1ce84, 0x1ce82, 0x18ca0, 0x1c658, 0x19da0, 0x18c90, 0x1c64c, 0x19d90, 0x1cecc, 0x1c646,
		0x19d88, 0x18c84, 0x19d84, 0x18c82, 0x19d82, 0x108a0, 0x18458, 0x119a0, 0x10890, 0x1c66e, 0x13ba0, 0x11990,
		0x18ccc, 0x18446, 0x13b90, 0x19dcc, 0x10884, 0x13b88, 0x11984, 0x10882, 0x11982, 0x108d8, 0x1846e, 0x119d8,
		0x108cc, 0x13bd8, 0x119cc, 0x108c6, 0x13bcc, 0x119c6, 0x108ee, 0x119ee, 0x13bee, 0x1ef50, 0x1f7ac, 0x1ef48,
		0x1f7a6, 0x1ef44, 0x1ef42, 0x1ce50, 0x1e72c, 0x1ded0, 0x1ef6c, 0x1e726, 0x1dec8, 0x1ef66, 0x1dec4, 0x1ce42,
		0x1dec2, 0x18c50, 0x1c62c, 0x19cd0, 0x18c48, 0x1c626, 0x1bdd0, 0x19cc8, 0x1ce66, 0x1bdc8, 0x1dee6, 0x18c42,
		0x1bdc4, 0x19cc2, 0x1bdc2, 0x10850, 0x1842c, 0x118d0, 0x10848, 0x18426, 0x139d0, 0x118c8, 0x18c66, 0x17bd0,
		0x139c8, 0x19ce6, 0x10842, 0x17bc8, 0x1bde6, 0x118c2, 0x17bc4, 0x1086c, 0x118ec, 0x10866, 0x139ec, 0x118e6,
		0x17bec, 0x139e6, 0x17be6, 0x1ef28, 0x1f796, 0x1ef24, 0x1ef22, 0x1ce28, 0x1e716, 0x1de68, 0x1ef36, 0x1de64,
		0x1ce22, 0x1de62, 0x18c28, 0x1c616, 0x19c68, 0x18c24, 0x1bce8, 0x19c64, 0x18c22, 0x1bce4, 0x19c62, 0x1bce2,
		0x10828, 0x18416, 0x11868, 0x18c36, 0x138e8, 0x11864, 0x10822, 0x179e8, 0x138e4, 0x11862, 0x179e4, 0x138e2,
		0x179e2, 0x11876, 0x179f6, 0x1ef12, 0x1de34, 0x1de32, 0x19c34, 0x1bc74, 0x1bc72, 0x11834, 0x13874, 0x178f4,
		0x178f2, 0x10540, 0x10520, 0x18298, 0x10510, 0x10508, 0x10504, 0x105b0, 0x10598, 0x1058c, 0x10586, 0x105dc,
		0x105ce, 0x186a0, 0x18690, 0x1c34c, 0x18688, 0x1c346, 0x18684, 0x18682, 0x104a0, 0x18258, 0x10da0, 0x186d8,
		0x1824c, 0x10d90, 0x186cc, 0x10d88, 0x186c6, 0x10d84, 0x10482, 0x10d82, 0x104d8, 0x1826e, 0x10dd8, 0x186ee,
		0x10dcc, 0x104c6, 0x10dc6, 0x104ee, 0x10dee, 0x1c750, 0x1c748, 0x1c744, 0x1c742, 0x18650, 0x18ed0, 0x1c76c,
		0x1c326, 0x18ec8, 0x1c766, 0x18ec4, 0x18642, 0x18ec2, 0x10450, 0x10cd0, 0x10448, 0x18226, 0x11dd0, 0x10cc8,
		0x10444, 0x11dc8, 0x10cc4, 0x10442, 0x11dc4, 0x10cc2, 0x1046c, 0x10cec, 0x10466, 0x11dec, 0x10ce6, 0x11de6,
		0x1e7a8, 0x1e7a4, 0x1e7a2, 0x1c728, 0x1cf68, 0x1e7b6, 0x1cf64, 0x1c722, 0x1cf62, 0x18628, 0x1c316, 0x18e68,
		0x1c736, 0x19ee8, 0x18e64, 0x18622, 0x19ee4, 0x18e62, 0x19ee2, 0x10428, 0x18216, 0x10c68, 0x18636, 0x11ce8,
		0x10c64, 0x10422, 0x13de8, 0x11ce4, 0x10c62, 0x13de4, 0x11ce2, 0x10436, 0x10c76, 0x11cf6, 0x13df6, 0x1f7d4,
		0x1f7d2, 0x1e794, 0x1efb4, 0x1e792, 0x1efb2, 0x1c714, 0x1cf34, 0x1c712, 0x1df74, 0x1cf32, 0x1df72, 0x18614,
		0x18e34, 0x18612, 0x19e74, 0x18e32, 0x1bef4,
	},
	{
		0x1f560, 0x1fab8, 0x1ea40, 0x1f530, 0x1fa9c, 0x1ea20, 0x1f518, 0x1fa8e, 0x1ea10, 0x1f50c, 0x1ea08, 0x1f506,
		0x1ea04, 0x1eb60, 0x1f5b8, 0x1fade, 0x1d640, 0x1eb30, 0x1f59c, 0x1d620, 0x1eb18, 0x1f58e, 0x1d610, 0x1eb0c,
		0x1d608, 0x1eb06, 0x1d604, 0x1d760, 0x1ebb8, 0x1f5de, 0x1ae40, 0x1d730, 0x1eb9c, 0x1ae20, 0x1d718, 0x1eb8e,
		0x1ae10, 0x1d70c, 0x1ae08, 0x1d706, 0x1ae04, 0x1af60, 0x1d7b8, 0x1ebde, 0x15e40, 0x1af30, 0x1d79c, 0x15e20,
		0x1af18, 0x1d78e, 0x15e10, 0x1af0c, 0x15e08, 0x1af06, 0x15f60, 0x1afb8, 0x1d7de, 0x15f30, 0x1af9c, 0x15f18,
		0x1af8e, 0x15f0c, 0x15fb8, 0x1afde, 0x15f9c, 0x15f8e, 0x1e940, 0x1f4b0, 0x1fa5c, 0x1e920, 0x1f498, 0x1fa4e,
		0x1e910, 0x1f48c, 0x1e908, 0x1f486, 0x1e904, 0x1e902, 0x1d340, 0x1e9b0, 0x1f4dc, 0x1d320, 0x1e998, 0x1f4ce,
		0x1d310, 0x1e98c, 0x1d308, 0x1e986, 0x1d304, 0x1d302, 0x1a740, 0x1d3b0, 0x1e9dc, 0x1a720, 0x1d398, 0x1e9ce,
		0x1a710, 0x1d38c, 0x1a708, 0x1d386, 0x1a704, 0x1a702, 0x14f40, 0x1a7b0, 0x1d3dc, 0x14f20, 0x1a798, 0x1d3ce,
		0x14f10, 0x1a78c, 0x14f08, 0x1a786, 0x14f04, 0x14fb0, 0x1a7dc, 0x14f98, 0x1a7ce, 0x14f8c, 0x14f86, 0x14fdc,
		0x14fce, 0x1e8a0, 0x1f458, 0x1fa2e, 0x1e890, 0x1f44c, 0x1e888, 0x1f446, 0x1e884, 0x1e882, 0x1d1a0, 0x1e8d8,
		0x1f46e, 0x1d190, 0x1e8cc, 0x1d188, 0x1e8c6, 0x1d184, 0x1d182, 0x1a3a0, 0x1d1d8, 0x1e8ee, 0x1a390, 0x1d1cc,
		0x1a388, 0x1d1c6, 0x1a384, 0x1a382, 0x147a0, 0x1a3d8, 0x1d1ee, 0x14790, 0x1a3cc, 0x14788, 0x1a3c6, 0x14784,
		0x14782, 0x147d8, 0x1a3ee, 0x147cc, 0x147c6, 0x147ee, 0x1e850, 0x1f42c, 0x1e848, 0x1f426, 0x1e844, 0x1e842,
		0x1d0d0, 0x1e86c, 0x1d0c8, 0x1e866, 0x1d0c4, 0x1d0c2, 0x1a1d0, 0x1d0ec, 0x1a1c8, 0x1d0e6, 0x1a1c4, 0x1a1c2,
		0x143d0, 0x1a1ec, 0x143c8, 0x1a1e6, 0x143c4, 0x143c2, 0x143ec, 0x143e6, 0x1e828, 0x1f416, 0x1e824, 0x1e822,
		0x1d068, 0x1e836, 0x1d064, 0x1d062, 0x1a0e8, 0x1d076, 0x1a0e4, 0x1a0e2, 0x141e8, 0x1a0f6, 0x141e4, 0x141e2,
		0x1e814, 0x1e812, 0x1d034, 0x1d032, 0x1a074, 0x1a072, 0x1e540, 0x1f2b0, 0x1f95c, 0x1e520, 0x1f298, 0x1f94e,
		0x1e510, 0x1f28c, 0x1e508, 0x1f286, 0x1e504, 0x1e502, 0x1cb40, 0x1e5b0, 0x1f2dc, 0x1cb20, 0x1e598, 0x1f2ce,
		0x1cb10, 0x1e58c, 0x1cb08, 0x1e586, 0x1cb04, 0x1cb02, 0x19740, 0x1cbb0, 0x1e5dc, 0x19720, 0x1cb98, 0x1e5ce,
		0x19710, 0x1cb8c, 0x19708, 0x1cb86, 0x19704, 0x19702, 0x12f40, 0x197b0, 0x1cbdc, 0x12f20, 0x19798, 0x1cbce,
		0x12f10, 0x1978c, 0x12f08, 0x19786, 0x12f04, 0x12fb0, 0x197dc, 0x12f98, 0x197ce, 0x12f8c, 0x12f86, 0x12fdc,
		0x12fce, 0x1f6a0, 0x1fb58, 0x16bf0, 0x1f690, 0x1fb4c, 0x169f8, 0x1f688, 0x1fb46, 0x168fc, 0x1f684, 0x1f682,
		0x1e4a0, 0x1f258, 0x1f92e, 0x1eda0, 0x1e490, 0x1fb6e, 0x1ed90, 0x1f6cc, 0x1f246, 0x1ed88, 0x1e484, 0x1ed84,
		0x1e482, 0x1ed82, 0x1c9a0, 0x1e4d8, 0x1f26e, 0x1dba0, 0x1c990, 0x1e4cc, 0x1db90, 0x1edcc, 0x1e4c6, 0x1db88,
		0x1c984, 0x1db84, 0x1c982, 0x1db82, 0x193a0, 0x1c9d8, 0x1e4ee, 0x1b7a0, 0x19390, 0x1c9cc, 0x1b790, 0x1dbcc,
		0x1c9c6, 0x1b788, 0x19384, 0x1b784, 0x19382, 0x1b782, 0x127a0, 0x193d8, 0x1c9ee, 0x16fa0, 0x12790, 0x193cc,
		0x16f90, 0x1b7cc, 0x193c6, 0x16f88, 0x12784, 0x16f84, 0x12782, 0x127d8, 0x193ee, 0x16fd8, 0x127cc, 0x16fcc,
		0x127c6, 0x16fc6, 0x127ee, 0x1f650, 0x1fb2c, 0x165f8, 0x1f648, 0x1fb26, 0x164fc, 0x1f644, 0x1647e, 0x1f642,
		0x1e450, 0x1f22c, 0x1ecd0, 0x1e448, 0x1f226, 0x1ecc8, 0x1f666, 0x1ecc4, 0x1e442, 0x1ecc2, 0x1c8d0, 0x1e46c,
		0x1d9d0, 0x1c8c8, 0x1e466, 0x1d9c8, 0x1ece6, 0x1d9c4, 0x1c8c2, 0x1d9c2, 0x191d0, 0x1c8ec, 0x1b3d0, 0x191c8,
		0x1c8e6, 0x1b3c8, 0x1d9e6, 0x1b3c4, 0x191c2, 0x1b3c2, 0x123d0, 0x191ec, 0x167d0, 0x123c8, 0x191e6, 0x167c8,
		0x1b3e6, 0x167c4, 0x123c2, 0x167c2, 0x123ec, 0x167ec, 0x123e6, 0x167e6, 0x1f628, 0x1fb16, 0x162fc, 0x1f624,
		0x1627e, 0x1f622, 0x1e428, 0x1f216, 0x1ec68, 0x1f636, 0x1ec64, 0x1e422, 0x1ec62, 0x1c868, 0x1e436, 0x1d8e8,
		0x1c864, 0x1d8e4, 0x1c862, 0x1d8e2, 0x190e8, 0x1c876, 0x1b1e8, 0x1d8f6, 0x1b1e4, 0x190e2, 0x1b1e2, 0x121e8,
		0x190f6, 0x163e8, 0x121e4, 0x163e4, 0x121e2, 0x163e2, 0x121f6, 0x163f6, 0x1f614, 0x1617e, 0x1f612, 0x1e414,
		0x1ec34, 0x1e412, 0x1ec32, 0x1c834, 0x1d874, 0x1c832, 0x1d872, 0x19074, 0x1b0f4, 0x19072, 0x1b0f2, 0x120f4,
		0x161f4, 0x120f2, 0x161f2, 0x1f60a, 0x1e40a, 0x1ec1a, 0x1c81a, 0x1d83a, 0x1903a, 0x1b07a, 0x1e2a0, 0x1f158,
		0x1f8ae, 0x1e290, 0x1f14c, 0x1e288, 0x1f146, 0x1e284, 0x1e282, 0x1c5a0, 0x1e2d8, 0x1f16e, 0x1c590, 0x1e2cc,
		0x1c588, 0x1e2c6, 0x1c584, 0x1c582, 0x18ba0, 0x1c5d8, 0x1e2ee, 0x18b90, 0x1c5cc, 0x18b88, 0x1c5c6, 0x18b84,
		0x18b82, 0x117a0, 0x18bd8, 0x1c5ee, 0x11790, 0x18bcc, 0x11788, 0x18bc6, 0x11784, 0x11782, 0x117d8, 0x18bee,
		0x117cc, 0x117c6, 0x117ee, 0x1f350, 0x1f9ac, 0x135f8, 0x1f348, 0x1f9a6, 0x134fc, 0x1f344, 0x1347e, 0x1f342,
		0x1e250, 0x1f12c, 0x1e6d0, 0x1e248, 0x1f126, 0x1e6c8, 0x1f366, 0x1e6c4, 0x1e242, 0x1e6c2, 0x1c4d0, 0x1e26c,
		0x1cdd0, 0x1c4c8, 0x1e266, 0x1cdc8, 0x1e6e6, 0x1cdc4, 0x1c4c2, 0x1cdc2, 0x189d0, 0x1c4ec, 0x19bd0, 0x189c8,
		0x1c4e6, 0x19bc8, 0x1cde6, 0x19bc4, 0x189c2, 0x19bc2, 0x113d0, 0x189ec, 0x137d0, 0x113c8, 0x189e6, 0x137c8,
		0x19be6, 0x137c4, 0x113c2, 0x137c2, 0x113ec, 0x137ec, 0x113e6, 0x137e6, 0x1fba8, 0x175f0, 0x1bafc, 0x1fba4,
		0x174f8, 0x1ba7e, 0x1fba2, 0x1747c, 0x1743e, 0x1f328, 0x1f996, 0x132fc, 0x1f768, 0x1fbb6, 0x176fc, 0x1327e,
		0x1f764, 0x1f322, 0x1767e, 0x1f762, 0x1e228, 0x1f116, 0x1e668, 0x1e224, 0x1eee8, 0x1f776, 0x1e222, 0x1eee4,
		0x1e662, 0x1eee2, 0x1c468, 0x1e236, 0x1cce8, 0x1c464, 0x1dde8, 0x1cce4, 0x1c462, 0x1dde4, 0x1cce2, 0x1dde2,
		0x188e8, 0x1c476, 0x199e8, 0x188e4, 0x1bbe8, 0x199e4, 0x188e2, 0x1bbe4, 0x199e2, 0x1bbe2, 0x111e8, 0x188f6,
		0x133e8, 0x111e4, 0x177e8, 0x133e4, 0x111e2, 0x177e4, 0x133e2, 0x177e2, 0x111f6, 0x133f6, 0x1fb94, 0x172f8,
		0x1b97e, 0x1fb92, 0x1727c, 0x1723e, 0x1f314, 0x1317e, 0x1f734, 0x1f312, 0x1737e, 0x1f732, 0x1e214, 0x1e634,
		0x1e212, 0x1ee74, 0x1e632, 0x1ee72, 0x1c434, 0x1cc74, 0x1c432, 0x1dcf4, 0x1cc72, 0x1dcf2, 0x18874, 0x198f4,
		0x18872, 0x1b9f4, 0x198f2, 0x1b9f2, 0x110f4, 0x131f4, 0x110f2, 0x173f4, 0x131f2, 0x173f2, 0x1fb8a, 0x1717c,
		0x1713e, 0x1f30a, 0x1f71a, 0x1e20a, 0x1e61a, 0x1ee3a, 0x1c41a, 0x1cc3a, 0x1dc7a, 0x1883a, 0x1987a, 0x1b8fa,
		0x1107a, 0x130fa, 0x171fa, 0x170be, 0x1e150, 0x1f0ac, 0x1e148, 0x1f0a6, 0x1e144, 0x1e142, 0x1c2d0, 0x1e16c,
		0x1c2c8, 0x1e166, 0x1c2c4, 0x1c2c2, 0x185d0, 0x1c2ec, 0x185c8, 0x1c2e6, 0x185c4, 0x185c2, 0x10bd0, 0x185ec,
		0x10bc8, 0x185e6, 0x10bc4, 0x10bc2, 0x10bec, 0x10be6, 0x1f1a8, 0x1f8d6, 0x11afc, 0x1f1a4, 0x11a7e, 0x1f1a2,
		0x1e128, 0x1f096, 0x1e368, 0x1e124, 0x1e364, 0x1e122, 0x1e362, 0x1c268, 0x1e136, 0x1c6e8, 0x1c264, 0x1c6e4,
		0x1c262, 0x1c6e2, 0x184e8, 0x1c276, 0x18de8, 0x184e4, 0x18de4, 0x184e2, 0x18de2, 0x109e8, 0x184f6, 0x11be8,
		0x109e4, 0x11be4, 0x109e2, 0x11be2, 0x109f6, 0x11bf6, 0x1f9d4, 0x13af8, 0x19d7e, 0x1f9d2, 0x13a7c, 0x13a3e,
		0x1f194, 0x1197e, 0x1f3b4, 0x1f192, 0x13b7e, 0x1f3b2, 0x1e114, 0x1e334, 0x1e112, 0x1e774, 0x1e332, 0x1e772,
		0x1c234, 0x1c674, 0x1c232, 0x1cef4, 0x1c672, 0x1cef2, 0x18474, 0x18cf4, 0x18472, 0x19df4, 0x18cf2, 0x19df2,
		0x108f4, 0x119f4, 0x108f2, 0x13bf4, 0x119f2, 0x13bf2, 0x17af0, 0x1bd7c, 0x17a78, 0x1bd3e, 0x17a3c, 0x17a1e,
		0x1f9ca, 0x1397c, 0x1fbda, 0x17b7c, 0x1393e, 0x17b3e, 0x1f18a, 0x1f39a, 0x1f7ba, 0x1e10a, 0x1e31a, 0x1e73a,
		0x1ef7a, 0x1c21a, 0x1c63a, 0x1ce7a, 0x1defa, 0x1843a, 0x18c7a, 0x19cfa, 0x1bdfa, 0x1087a, 0x118fa, 0x139fa,
		0x17978, 0x1bcbe, 0x1793c, 0x1791e, 0x138be, 0x179be, 0x178bc, 0x1789e, 0x1785e, 0x1e0a8, 0x1e0a4, 0x1e0a2,
		0x1c168, 0x1e0b6, 0x1c164, 0x1c162, 0x182e8, 0x1c176, 0x182e4, 0x182e2, 0x105e8, 0x182f6, 0x105e4, 0x105e2,
		0x105f6, 0x1f0d4, 0x10d7e, 0x1f0d2, 0x1e094, 0x1e1b4, 0x1e092, 0x1e1b2, 0x1c134, 0x1c374, 0x1c132, 0x1c372,
		0x18274, 0x186f4, 0x18272, 0x186f2, 0x104f4, 0x10df4, 0x104f2, 0x10df2, 0x1f8ea, 0x11d7c, 0x11d3e, 0x1f0ca,
		0x1f1da, 0x1e08a, 0x1e19a, 0x1e3ba, 0x1c11a, 0x1c33a, 0x1c77a, 0x1823a, 0x1867a, 0x18efa, 0x1047a, 0x10cfa,
		0x11dfa, 0x13d78, 0x19ebe, 0x13d3c, 0x13d1e, 0x11cbe, 0x13dbe, 0x17d70, 0x1bebc, 0x17d38, 0x1be9e, 0x17d1c,
		0x17d0e, 0x13cbc, 0x17dbc, 0x13c9e, 0x17d9e, 0x17cb8, 0x1be5e, 0x17c9c, 0x17c8e, 0x13c5e, 0x17cde, 0x17c5c,
		0x17c4e, 0x17c2e, 0x1c0b4, 0x1c0b2, 0x18174, 0x18172, 0x102f4, 0x102f2, 0x1e0da, 0x1c09a, 0x1c1ba, 0x1813a,
		0x1837a, 0x1027a, 0x106fa, 0x10ebe, 0x11ebc, 0x11e9e, 0x13eb8, 0x19f5e, 0x13e9c, 0x13e8e, 0x11e5e, 0x13ede,
		0x17eb0, 0x1bf5c, 0x17e98, 0x1bf4e, 0x17e8c, 0x17e86, 0x13e5c, 0x17edc, 0x13e4e, 0x17ece, 0x17e58, 0x1bf2e,
		0x17e4c, 0x17e46, 0x13e2e, 0x17e6e, 0x17e2c, 0x17e26, 0x10f5e, 0x11f5c, 0x11f4e, 0x13f58, 0x19fae, 0x13f4c,
		0x13f46, 0x11f2e, 0x13f6e, 0x13f2c, 0x13f26,
	},
	{
		0x1abe0, 0x1d5f8, 0x153c0, 0x1a9f0, 0x1d4fc, 0x151e0, 0x1a8f8, 0x1d47e, 0x150f0, 0x1a87c, 0x15078, 0x1fad0,
		0x15be0, 0x1adf8, 0x1fac8, 0x159f0, 0x1acfc, 0x1fac4, 0x158f8, 0x1ac7e, 0x1fac2, 0x1587c, 0x1f5d0, 0x1faec,
		0x15df8, 0x1f5c8, 0x1fae6, 0x15cfc, 0x1f5c4, 0x15c7e, 0x1f5c2, 0x1ebd0, 0x1f5ec, 0x1ebc8, 0x1f5e6, 0x1ebc4,
		0x1ebc2, 0x1d7d0, 0x1ebec, 0x1d7c8, 0x1ebe6, 0x1d7c4, 0x1d7c2, 0x1afd0, 0x1d7ec, 0x1afc8, 0x1d7e6, 0x1afc4,
		0x14bc0, 0x1a5f0, 0x1d2fc, 0x149e0, 0x1a4f8, 0x1d27e, 0x148f0, 0x1a47c, 0x14878, 0x1a43e, 0x1483c, 0x1fa68,
		0x14df0, 0x1a6fc, 0x1fa64, 0x14cf8, 0x1a67e, 0x1fa62, 0x14c7c, 0x14c3e, 0x1f4e8, 0x1fa76, 0x14efc, 0x1f4e4,
		0x14e7e, 0x1f4e2, 0x1e9e8, 0x1f4f6, 0x1e9e4, 0x1e9e2, 0x1d3e8, 0x1e9f6, 0x1d3e4, 0x1d3e2, 0x1a7e8, 0x1d3f6,
		0x1a7e4, 0x1a7e2, 0x145e0, 0x1a2f8, 0x1d17e, 0x144f0, 0x1a27c, 0x14478, 0x1a23e, 0x1443c, 0x1441e, 0x1fa34,
		0x146f8, 0x1a37e, 0x1fa32, 0x1467c, 0x1463e, 0x1f474, 0x1477e, 0x1f472, 0x1e8f4, 0x1e8f2, 0x1d1f4, 0x1d1f2,
		0x1a3f4, 0x1a3f2, 0x142f0, 0x1a17c, 0x14278, 0x1a13e, 0x1423c, 0x1421e, 0x1fa1a, 0x1437c, 0x1433e, 0x1f43a,
		0x1e87a, 0x1d0fa, 0x14178, 0x1a0be, 0x1413c, 0x1411e, 0x141be, 0x140bc, 0x1409e, 0x12bc0, 0x195f0, 0x1cafc,
		0x129e0, 0x194f8, 0x1ca7e, 0x128f0, 0x1947c, 0x12878, 0x1943e, 0x1283c, 0x1f968, 0x12df0, 0x196fc, 0x1f964,
		0x12cf8, 0x1967e, 0x1f962, 0x12c7c, 0x12c3e, 0x1f2e8, 0x1f976, 0x12efc, 0x1f2e4, 0x12e7e, 0x1f2e2, 0x1e5e8,
		0x1f2f6, 0x1e5e4, 0x1e5e2, 0x1cbe8, 0x1e5f6, 0x1cbe4, 0x1cbe2, 0x197e8, 0x1cbf6, 0x197e4, 0x197e2, 0x1b5e0,
		0x1daf8, 0x1ed7e, 0x169c0, 0x1b4f0, 0x1da7c, 0x168e0, 0x1b478, 0x1da3e, 0x16870, 0x1b43c, 0x16838, 0x1b41e,
		0x1681c, 0x125e0, 0x192f8, 0x1c97e, 0x16de0, 0x124f0, 0x1927c, 0x16cf0, 0x1b67c, 0x1923e, 0x16c78, 0x1243c,
		0x16c3c, 0x1241e, 0x16c1e, 0x1f934, 0x126f8, 0x1937e, 0x1fb74, 0x1f932, 0x16ef8, 0x1267c, 0x1fb72, 0x16e7c,
		0x1263e, 0x16e3e, 0x1f274, 0x1277e, 0x1f6f4, 0x1f272, 0x16f7e, 0x1f6f2, 0x1e4f4, 0x1edf4, 0x1e4f2, 0x1edf2,
		0x1c9f4, 0x1dbf4, 0x1c9f2, 0x1dbf2, 0x193f4, 0x193f2, 0x165c0, 0x1b2f0, 0x1d97c, 0x164e0, 0x1b278, 0x1d93e,
		0x16470, 0x1b23c, 0x16438, 0x1b21e, 0x1641c, 0x1640e, 0x122f0, 0x1917c, 0x166f0, 0x12278, 0x1913e, 0x16678,
		0x1b33e, 0x1663c, 0x1221e, 0x1661e, 0x1f91a, 0x1237c, 0x1fb3a, 0x1677c, 0x1233e, 0x1673e, 0x1f23a, 0x1f67a,
		0x1e47a, 0x1ecfa, 0x1c8fa, 0x1d9fa, 0x191fa, 0x162e0, 0x1b178, 0x1d8be, 0x16270, 0x1b13c, 0x16238, 0x1b11e,
		0x1621c, 0x1620e, 0x12178, 0x190be, 0x16378, 0x1213c, 0x1633c, 0x1211e, 0x1631e, 0x121be, 0x163be, 0x16170,
		0x1b0bc, 0x16138, 0x1b09e, 0x1611c, 0x1610e, 0x120bc, 0x161bc, 0x1209e, 0x1619e, 0x160b8, 0x1b05e, 0x1609c,
		0x1608e, 0x1205e, 0x160de, 0x1605c, 0x1604e, 0x115e0, 0x18af8, 0x1c57e, 0x114f0, 0x18a7c, 0x11478, 0x18a3e,
		0x1143c, 0x1141e, 0x1f8b4, 0x116f8, 0x18b7e, 0x1f8b2, 0x1167c, 0x1163e, 0x1f174, 0x1177e, 0x1f172, 0x1e2f4,
		0x1e2f2, 0x1c5f4, 0x1c5f2, 0x18bf4, 0x18bf2, 0x135c0, 0x19af0, 0x1cd7c, 0x134e0, 0x19a78, 0x1cd3e, 0x13470,
		0x19a3c, 0x13438, 0x19a1e, 0x1341c, 0x1340e, 0x112f0, 0x1897c, 0x136f0, 0x11278, 0x1893e, 0x13678, 0x19b3e,
		0x1363c, 0x1121e, 0x1361e, 0x1f89a, 0x1137c, 0x1f9ba, 0x1377c, 0x1133e, 0x1373e, 0x1f13a, 0x1f37a, 0x1e27a,
		0x1e6fa, 0x1c4fa, 0x1cdfa, 0x189fa, 0x1bae0, 0x1dd78, 0x1eebe, 0x174c0, 0x1ba70, 0x1dd3c, 0x17460, 0x1ba38,
		0x1dd1e, 0x17430, 0x1ba1c, 0x17418, 0x1ba0e, 0x1740c, 0x132e0, 0x19978, 0x1ccbe, 0x176e0, 0x13270, 0x1993c,
		0x17670, 0x1bb3c, 0x1991e, 0x17638, 0x1321c, 0x1761c, 0x1320e, 0x1760e, 0x11178, 0x188be, 0x13378, 0x1113c,
		0x17778, 0x1333c, 0x1111e, 0x1773c, 0x1331e, 0x1771e, 0x111be, 0x133be, 0x177be, 0x172c0, 0x1b970, 0x1dcbc,
		0x17260, 0x1b938, 0x1dc9e, 0x17230, 0x1b91c, 0x17218, 0x1b90e, 0x1720c, 0x17206, 0x13170, 0x198bc, 0x17370,
		0x13138, 0x1989e, 0x17338, 0x1b99e, 0x1731c, 0x1310e, 0x1730e, 0x110bc, 0x131bc, 0x1109e, 0x173bc, 0x1319e,
		0x1739e, 0x17160, 0x1b8b8, 0x1dc5e, 0x17130, 0x1b89c, 0x17118, 0x1b88e, 0x1710c, 0x17106, 0x130b8, 0x1985e,
		0x171b8, 0x1309c, 0x1719c, 0x1308e, 0x1718e, 0x1105e, 0x130de, 0x171de, 0x170b0, 0x1b85c, 0x17098, 0x1b84e,
		0x1708c, 0x17086, 0x1305c, 0x170dc, 0x1304e, 0x170ce, 0x17058, 0x1b82e, 0x1704c, 0x17046, 0x1302e, 0x1706e,
		0x1702c, 0x17026, 0x10af0, 0x1857c, 0x10a78, 0x1853e, 0x10a3c, 0x10a1e, 0x10b7c, 0x10b3e, 0x1f0ba, 0x1e17a,
		0x1c2fa, 0x185fa, 0x11ae0, 0x18d78, 0x1c6be, 0x11a70, 0x18d3c, 0x11a38, 0x18d1e, 0x11a1c, 0x11a0e, 0x10978,
		0x184be, 0x11b78, 0x1093c, 0x11b3c, 0x1091e, 0x11b1e, 0x109be, 0x11bbe, 0x13ac0, 0x19d70, 0x1cebc, 0x13a60,
		0x19d38, 0x1ce9e, 0x13a30, 0x19d1c, 0x13a18, 0x19d0e, 0x13a0c, 0x13a06, 0x11970, 0x18cbc, 0x13b70, 0x11938,
		0x18c9e, 0x13b38, 0x1191c, 0x13b1c, 0x1190e, 0x13b0e, 0x108bc, 0x119bc, 0x1089e, 0x13bbc, 0x1199e, 0x13b9e,
		0x1bd60, 0x1deb8, 0x1ef5e, 0x17a40, 0x1bd30, 0x1de9c, 0x17a20, 0x1bd18, 0x1de8e, 0x17a10, 0x1bd0c, 0x17a08,
		0x1bd06, 0x17a04, 0x13960, 0x19cb8, 0x1ce5e, 0x17b60, 0x13930, 0x19c9c, 0x17b30, 0x1bd9c, 0x19c8e, 0x17b18,
		0x1390c, 0x17b0c, 0x13906, 0x17b06, 0x118b8, 0x18c5e, 0x139b8, 0x1189c, 0x17bb8, 0x1399c, 0x1188e, 0x17b9c,
		0x1398e, 0x17b8e, 0x1085e, 0x118de, 0x139de, 0x17bde, 0x17940, 0x1bcb0, 0x1de5c, 0x17920, 0x1bc98, 0x1de4e,
		0x17910, 0x1bc8c, 0x17908, 0x1bc86, 0x17904, 0x17902, 0x138b0, 0x19c5c, 0x179b0, 0x13898, 0x19c4e, 0x17998,
		0x1bcce, 0x1798c, 0x13886, 0x17986, 0x1185c, 0x138dc, 0x1184e, 0x179dc, 0x138ce, 0x179ce, 0x178a0, 0x1bc58,
		0x1de2e, 0x17890, 0x1bc4c, 0x17888, 0x1bc46, 0x17884, 0x17882, 0x13858, 0x19c2e, 0x178d8, 0x1384c, 0x178cc,
		0x13846, 0x178c6, 0x1182e, 0x1386e, 0x178ee, 0x17850, 0x1bc2c, 0x17848, 0x1bc26, 0x17844, 0x17842, 0x1382c,
		0x1786c, 0x13826, 0x17866, 0x17828, 0x1bc16, 0x17824, 0x17822, 0x13816, 0x17836, 0x10578, 0x182be, 0x1053c,
		0x1051e, 0x105be, 0x10d70, 0x186bc, 0x10d38, 0x1869e, 0x10d1c, 0x10d0e, 0x104bc, 0x10dbc, 0x1049e, 0x10d9e,
		0x11d60, 0x18eb8, 0x1c75e, 0x11d30, 0x18e9c, 0x11d18, 0x18e8e, 0x11d0c, 0x11d06, 0x10cb8, 0x1865e, 0x11db8,
		0x10c9c, 0x11d9c, 0x10c8e, 0x11d8e, 0x1045e, 0x10cde, 0x11dde, 0x13d40, 0x19eb0, 0x1cf5c, 0x13d20, 0x19e98,
		0x1cf4e, 0x13d10, 0x19e8c, 0x13d08, 0x19e86, 0x13d04, 0x13d02, 0x11cb0, 0x18e5c, 0x13db0, 0x11c98, 0x18e4e,
		0x13d98, 0x19ece, 0x13d8c, 0x11c86, 0x13d86, 0x10c5c, 0x11cdc, 0x10c4e, 0x13ddc, 0x11cce, 0x13dce, 0x1bea0,
		0x1df58, 0x1efae, 0x1be90, 0x1df4c, 0x1be88, 0x1df46, 0x1be84, 0x1be82, 0x13ca0, 0x19e58, 0x1cf2e, 0x17da0,
		0x13c90, 0x19e4c, 0x17d90, 0x1becc, 0x19e46, 0x17d88, 0x13c84, 0x17d84, 0x13c82, 0x17d82, 0x11c58, 0x18e2e,
		0x13cd8, 0x11c4c, 0x17dd8, 0x13ccc, 0x11c46, 0x17dcc, 0x13cc6, 0x17dc6, 0x10c2e, 0x11c6e, 0x13cee, 0x17dee,
		0x1be50, 0x1df2c, 0x1be48, 0x1df26, 0x1be44, 0x1be42, 0x13c50, 0x19e2c, 0x17cd0, 0x13c48, 0x19e26, 0x17cc8,
		0x1be66, 0x17cc4, 0x13c42, 0x17cc2, 0x11c2c, 0x13c6c, 0x11c26, 0x17cec, 0x13c66, 0x17ce6, 0x1be28, 0x1df16,
		0x1be24, 0x1be22, 0x13c28, 0x19e16, 0x17c68, 0x13c24, 0x17c64, 0x13c22, 0x17c62, 0x11c16, 0x13c36, 0x17c76,
		0x1be14, 0x1be12, 0x13c14, 0x17c34, 0x13c12, 0x17c32, 0x102bc, 0x1029e, 0x106b8, 0x1835e, 0x1069c, 0x1068e,
		0x1025e, 0x106de, 0x10eb0, 0x1875c, 0x10e98, 0x1874e, 0x10e8c, 0x10e86, 0x1065c, 0x10edc, 0x1064e, 0x10ece,
		0x11ea0, 0x18f58, 0x1c7ae, 0x11e90, 0x18f4c, 0x11e88, 0x18f46, 0x11e84, 0x11e82, 0x10e58, 0x1872e, 0x11ed8,
		0x18f6e, 0x11ecc, 0x10e46, 0x11ec6, 0x1062e, 0x10e6e, 0x11eee, 0x19f50, 0x1cfac, 0x19f48, 0x1cfa6, 0x19f44,
		0x19f42, 0x11e50, 0x18f2c, 0x13ed0, 0x19f6c, 0x18f26, 0x13ec8, 0x11e44, 0x13ec4, 0x11e42, 0x13ec2, 0x10e2c,
		0x11e6c, 0x10e26, 0x13eec, 0x11e66, 0x13ee6, 0x1dfa8, 0x1efd6, 0x1dfa4, 0x1dfa2, 0x19f28, 0x1cf96, 0x1bf68,
		0x19f24, 0x1bf64, 0x19f22, 0x1bf62, 0x11e28, 0x18f16, 0x13e68, 0x11e24, 0x17ee8, 0x13e64, 0x11e22, 0x17ee4,
		0x13e62, 0x17ee2, 0x10e16, 0x11e36, 0x13e76, 0x17ef6, 0x1df94, 0x1df92, 0x19f14, 0x1bf34, 0x19f12, 0x1bf32,
		0x11e14, 0x13e34, 0x11e12, 0x17e74, 0x13e32, 0x17e72, 0x1df8a, 0x19f0a, 0x1bf1a, 0x11e0a, 0x13e1a, 0x17e3a,
		0x1035c, 0x1034e, 0x10758, 0x183ae, 0x1074c, 0x10746, 0x1032e, 0x1076e, 0x10f50, 0x187ac, 0x10f48, 0x187a6,
		0x10f44, 0x10f42, 0x1072c, 0x10f6c, 0x10726, 0x10f66, 0x18fa8, 0x1c7d6, 0x18fa4, 0x18fa2, 0x10f28, 0x18796,
		0x11f68, 0x18fb6, 0x11f64, 0x10f22, 0x11f62, 0x10716, 0x10f36, 0x11f76, 0x1cfd4, 0x1cfd2, 0x18f94, 0x19fb4,
		0x18f92, 0x19fb2, 0x10f14, 0x11f34, 0x10f12, 0x13f74, 0x11f32, 0x13f72, 0x1cfca, 0x18f8a, 0x19f9a, 0x10f0a,
		0x11f1a, 0x13f3a, 0x103ac, 0x103a6, 0x107a8, 0x183d6, 0x107a4, 0x107a2, 0x10396, 0x107b6, 0x187d4, 0x187d2,
		0x10794, 0x10fb4, 0x10792, 0x10fb2, 0x1c7ea,
	},
}

// barcodeGlyphs 为ASCII 0x20-0x7E无字体依赖等宽矢量折线字形表，定义在4x6逻辑网格
var barcodeGlyphs = [95]string{
	"", "2023;2526", "1012;3032", "1016;3036;0242;0444", "2026;4111021333443505",
	"0640;0010110100;3545463635", "46021020311304163644", "2022", "30212536", "10212516",
	"2125;0244;4204", "2125;0343", "252617", "0343", "2526", "0640",
	"103041453616050110", "112026;1636", "01103041420646", "01103041423323;334445361605", "36300444",
	"400003334445361605", "30100105163645443303", "0040412426", "13020110304142331304051636454433", "43130201103041453616",
	"2122;2425", "2122;242516", "410345", "0242;0444", "014305", "011030414223;2526",
	"3424132232344441301001051646", "0602204246;0444", "06003041423303;3344453606", "4130100105163645", "06003041453606",
	"40000646;0333", "400006;0333", "41301001051636454323", "0006;4046;0343", "1030;2026;1636",
	"1040;3035261605", "0006;400346", "000646", "0600234046", "06004640",
	"103041453616050110", "06003041423303", "103041453616050110;2446", "06003041423303;2346", "413010010213334445361605",
	"0040;2026", "000516364540", "002640", "0016233640", "0046;4006",
	"002340;2326", "00400646", "30101636", "0046", "10303616", "022042", "0646", "1032",
	"12324346;441405163645", "00063645433202", "4332120305163645", "40461605031242", "04444332120305163645",
	"40302126;1343", "42463717;4332120305163645", "0006;0312324346", "2021;2326", "3031;33362717",
	"0006;420446", "102026;1636", "0206;03122326;23324346", "0206;0312324346", "123243453616050312",
	"0207;0312324345361605", "4247;4332120305163645", "0206;03123243", "4212031434453606", "20253646;1242",
	"0205163645;4246", "022642", "0216233642", "0246;4206", "0225;4217", "02420646",
	"30212213242536", "2026", "10212233242516", "03123443",
}

// BarcodeKind 表示条码码制类型
type BarcodeKind string

// BarcodeOptions 描述条码编码与外观参数
type BarcodeOptions struct {
	Kind       BarcodeKind `json:"kind"`
	Content    string      `json:"content"`
	ErrorLevel string      `json:"errorLevel,omitempty"`
	ShowText   bool        `json:"showText,omitempty"`
	Foreground string      `json:"foreground,omitempty"`
	Background string      `json:"background,omitempty"`
	QuietZone  *int        `json:"quietZone,omitempty"`
}

// BarcodeInfo 描述页面上已插入条码对象的可读信息与边界框
type BarcodeInfo struct {
	ID         string      `json:"id"`
	Kind       BarcodeKind `json:"kind"`
	Content    string      `json:"content"`
	ErrorLevel string      `json:"errorLevel,omitempty"`
	ShowText   bool        `json:"showText,omitempty"`
	Foreground string      `json:"foreground,omitempty"`
	Background string      `json:"background,omitempty"`
	Bounds     Box         `json:"bounds"`
}

// barcodeRect 表示局部坐标系下的实心矩形
type barcodeRect struct {
	x float64
	y float64
	w float64
	h float64
}

// barcodePolyline 表示局部坐标系下的连续折线路径
type barcodePolyline struct {
	pts [][2]float64
}

// barcodeVector 保存统一构建后的条码纯矢量几何与配色信息
type barcodeVector struct {
	width       float64
	height      float64
	fg          color.NRGBA
	bg          color.NRGBA
	hasBG       bool
	rects       []barcodeRect
	strokes     []barcodePolyline
	strokeWidth float64
}

// qrBitBuffer 按高位在前顺序拼接QR比特流
type qrBitBuffer struct {
	bits   []byte
	bitLen int
}

// EncodeBarcodeSVG 生成独立内联矢量SVG字符串，零写事务用于实时预览或直接调用
// 入参: options 条码编码与外观选项, box 目标尺寸框（使用W与H）
// 返回: string 独立SVG文本, error 参数校验或编码错误
func EncodeBarcodeSVG(options BarcodeOptions, box Box) (string, error) {
	vec, _, err := buildBarcodeVector(options, box.W, box.H)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	wStr, hStr := ofdNumber(vec.width), ofdNumber(vec.height)
	b.Grow(len(vec.rects)*28 + len(vec.strokes)*32 + 192)
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 `)
	b.WriteString(wStr)
	b.WriteByte(' ')
	b.WriteString(hStr)
	b.WriteString(`" width="`)
	b.WriteString(wStr)
	b.WriteString(`" height="`)
	b.WriteString(hStr)
	b.WriteString(`">`)
	if vec.hasBG {
		b.WriteString(`<rect x="0" y="0" width="`)
		b.WriteString(wStr)
		b.WriteString(`" height="`)
		b.WriteString(hStr)
		b.WriteString(`" fill="`)
		b.WriteString(barcodeSVGRGB(vec.bg))
		b.WriteByte('"')
		if vec.bg.A != 255 {
			b.WriteString(` fill-opacity="`)
			b.WriteString(ofdNumber(float64(vec.bg.A) / 255))
			b.WriteByte('"')
		}
		b.WriteString(`/>`)
	}
	if len(vec.rects) > 0 {
		b.WriteString(`<path d="`)
		barcodeWriteRectsPath(&b, vec.rects, 'Z')
		b.WriteString(`" fill="`)
		b.WriteString(barcodeSVGRGB(vec.fg))
		b.WriteByte('"')
		if vec.fg.A != 255 {
			b.WriteString(` fill-opacity="`)
			b.WriteString(ofdNumber(float64(vec.fg.A) / 255))
			b.WriteByte('"')
		}
		b.WriteString(`/>`)
	}
	if len(vec.strokes) > 0 {
		b.WriteString(`<path d="`)
		barcodeWriteStrokesPath(&b, vec.strokes)
		b.WriteString(`" fill="none" stroke="`)
		b.WriteString(barcodeSVGRGB(vec.fg))
		b.WriteString(`" stroke-width="`)
		b.WriteString(ofdNumber(vec.strokeWidth))
		b.WriteString(`" stroke-linecap="round" stroke-linejoin="round"`)
		if vec.fg.A != 255 {
			b.WriteString(` stroke-opacity="`)
			b.WriteString(ofdNumber(float64(vec.fg.A) / 255))
			b.WriteByte('"')
		}
		b.WriteString(`/>`)
	}
	b.WriteString(`</svg>`)
	return b.String(), nil
}

// barcodeSVGRGB 将RGB分量编码为SVG标准六位十六进制色值
// 入参: c 颜色值
// 返回: string 十六进制颜色文本
func barcodeSVGRGB(c color.NRGBA) string {
	return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
}

// parseBarcodeHexColor 校验并解析标准#RGB/#RGBA/#RRGGBB/#RRGGBBAA颜色
// 入参: raw 颜色文本, allowTransparent 是否允许transparent或none
// 返回: color.NRGBA 解析颜色, bool 是否绘制, string 归一化文本, error 校验错误
func parseBarcodeHexColor(raw string, allowTransparent bool) (color.NRGBA, bool, string, error) {
	s := strings.TrimSpace(raw)
	if allowTransparent && (strings.EqualFold(s, "transparent") || strings.EqualFold(s, "none")) {
		return color.NRGBA{}, false, "transparent", nil
	}
	if !strings.HasPrefix(s, "#") {
		return color.NRGBA{}, false, "", fmt.Errorf("invalid barcode color %q", raw)
	}
	c, ok := parseColorRGBA(s)
	if !ok {
		return color.NRGBA{}, false, "", fmt.Errorf("invalid barcode color %q", raw)
	}
	if c.A == 255 {
		return c, true, fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B), nil
	}
	return c, true, fmt.Sprintf("#%02X%02X%02X%02X", c.R, c.G, c.B, c.A), nil
}

// normalizeBarcodeOptions 校验并归一化条码选项
// 入参: options 原始条码选项
// 返回: BarcodeOptions 归一化选项, color.NRGBA 前景色, color.NRGBA 背景色, bool 是否绘制背景, error 校验错误
func normalizeBarcodeOptions(options BarcodeOptions) (BarcodeOptions, color.NRGBA, color.NRGBA, bool, error) {
	if options.Content == "" {
		return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, fmt.Errorf("barcode content must not be empty")
	}
	out := options
	if out.QuietZone != nil {
		if *out.QuietZone < 0 || *out.QuietZone > 100 {
			return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, fmt.Errorf("invalid barcode quiet zone %d", *out.QuietZone)
		}
		qz := *out.QuietZone
		out.QuietZone = &qz
	}
	fgRaw := strings.TrimSpace(out.Foreground)
	if fgRaw == "" {
		fgRaw = barcodeDefaultForeground
	}
	fg, _, fgNorm, err := parseBarcodeHexColor(fgRaw, false)
	if err != nil {
		return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, err
	}
	out.Foreground = fgNorm
	bgRaw := strings.TrimSpace(out.Background)
	if bgRaw == "" {
		bgRaw = barcodeDefaultBackground
	}
	bg, hasBG, bgNorm, err := parseBarcodeHexColor(bgRaw, true)
	if err != nil {
		return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, err
	}
	out.Background = bgNorm
	switch out.Kind {
	case BarcodeQR:
		if len(out.Content) > qrMaxContentLen {
			return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, fmt.Errorf("QR content length %d exceeds maximum limit %d", len(out.Content), qrMaxContentLen)
		}
		lvl := strings.ToUpper(strings.TrimSpace(out.ErrorLevel))
		if lvl == "" {
			lvl = "M"
		}
		if _, err := qrParseErrorLevel(lvl); err != nil {
			return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, err
		}
		out.ErrorLevel = lvl
		out.ShowText = false
	case BarcodeCode128:
		out.ErrorLevel = ""
	case BarcodeEAN13:
		out.ErrorLevel = ""
	case BarcodePDF417:
		if len(out.Content) > pdf417MaxContentLen {
			return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, fmt.Errorf("PDF417 content length %d exceeds maximum limit %d", len(out.Content), pdf417MaxContentLen)
		}
		lvl := strings.TrimSpace(out.ErrorLevel)
		if lvl != "" {
			if _, _, err := pdf417ParseErrorLevel(lvl); err != nil {
				return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, err
			}
		}
		out.ErrorLevel = lvl
		out.ShowText = false
	default:
		return BarcodeOptions{}, color.NRGBA{}, color.NRGBA{}, false, fmt.Errorf("unsupported barcode kind %q", out.Kind)
	}
	return out, fg, bg, hasBG, nil
}

// buildBarcodeVector 按码制编码并生成局部坐标系[0,w]x[0,h]内的纯矢量几何
// 入参: options 条码选项, width 目标宽（毫米）, height 目标高（毫米）
// 返回: barcodeVector 矢量几何, BarcodeOptions 归一化选项, error 校验或编码错误
func buildBarcodeVector(options BarcodeOptions, width, height float64) (barcodeVector, BarcodeOptions, error) {
	if !finite(width) || !finite(height) || width <= 0 || height <= 0 || width > barcodeMaxDimension || height > barcodeMaxDimension {
		return barcodeVector{}, BarcodeOptions{}, fmt.Errorf("barcode dimensions must be positive and within %g mm", barcodeMaxDimension)
	}
	norm, fg, bg, hasBG, err := normalizeBarcodeOptions(options)
	if err != nil {
		return barcodeVector{}, BarcodeOptions{}, err
	}
	vec := barcodeVector{width: width, height: height, fg: fg, bg: bg, hasBG: hasBG}
	switch norm.Kind {
	case BarcodeQR:
		matrix, _, err := encodeQR(norm.Content, norm.ErrorLevel)
		if err != nil {
			return barcodeVector{}, BarcodeOptions{}, err
		}
		qz := 4
		if norm.QuietZone != nil {
			qz = *norm.QuietZone
		}
		side := math.Min(width, height)
		total := float64(len(matrix) + 2*qz)
		mod := side / total
		ox := (width-side)/2 + float64(qz)*mod
		oy := (height-side)/2 + float64(qz)*mod
		vec.rects = barcodeMatrixRects(matrix, ox, oy, mod, mod)
	case BarcodeCode128:
		bits, _, err := encodeCode128(norm.Content)
		if err != nil {
			return barcodeVector{}, BarcodeOptions{}, err
		}
		qz := 10
		if norm.QuietZone != nil {
			qz = *norm.QuietZone
		}
		totalCols := len(bits) + 2*qz
		modW := width / float64(totalCols)
		ox := float64(qz) * modW
		topPad := math.Min(height*0.04, modW*2)
		bottomPad := topPad
		barTop := topPad
		barH := height - topPad - bottomPad
		if norm.ShowText {
			textArea := math.Min(height*0.24, math.Max(height*0.14, width*0.08))
			if barH-textArea < height*0.5 {
				textArea = height * 0.22
			}
			gap := textArea * 0.14
			barH = height - topPad - bottomPad - textArea
			textTop := barTop + barH + gap
			textH := textArea - gap
			barSpan := float64(len(bits)) * modW
			vec.strokes, vec.strokeWidth = barcodeLayoutText(norm.Content, ox, textTop, barSpan, textH)
		}
		vec.rects = barcode1DRects(bits, ox, barTop, modW, barH, nil, 0)
	case BarcodeEAN13:
		bits, fullDigits, err := encodeEAN13(norm.Content)
		if err != nil {
			return barcodeVector{}, BarcodeOptions{}, err
		}
		leftQZ, rightQZ := 11, 7
		if norm.QuietZone != nil {
			leftQZ, rightQZ = *norm.QuietZone, *norm.QuietZone
		}
		totalCols := leftQZ + len(bits) + rightQZ
		modW := width / float64(totalCols)
		ox := float64(leftQZ) * modW
		topPad := math.Min(height*0.04, modW*2)
		bottomPad := topPad
		barTop := topPad
		barH := height - topPad - bottomPad
		if norm.ShowText {
			textArea := math.Min(height*0.24, math.Max(height*0.14, width*0.1))
			if barH-textArea < height*0.5 {
				textArea = height * 0.22
			}
			barH = height - topPad - bottomPad - textArea
			guardExt := textArea * 0.45
			guard := func(col int) bool {
				return col < 3 || (col >= 45 && col < 50) || col >= 92
			}
			vec.rects = barcode1DRects(bits, ox, barTop, modW, barH, guard, guardExt)
			textTop := barTop + barH + textArea*0.12
			textH := textArea * 0.86
			groupW := 42 * modW
			charPitch := groupW / 6
			charH := math.Min(textH, charPitch*1.25)
			charW := charH * 4.0 / 6.0
			if charW > charPitch*0.72 {
				charW = charPitch * 0.72
				charH = charW * 6.0 / 4.0
			}
			cy := textTop + (textH-charH)/2
			vec.strokeWidth = math.Min(math.Max(charH*0.11, modW*0.45), charW*0.35)
			firstW, firstH, firstY := charW, charH, cy
			var firstX float64
			if ox >= charW {
				firstX = ox - charW - math.Max(modW*1.5, (ox-charW)*0.25)
				if firstX < modW*0.5 {
					firstX = math.Max(0, (ox-charW)/2)
				}
			} else if ox > 0 {
				firstW = math.Min(charW, ox*0.85)
				firstH = math.Min(charH, firstW*6.0/4.0)
				firstX = math.Max(0, (ox-firstW)/2)
				firstY = textTop + (textH-firstH)/2
			} else {
				firstW = math.Min(charW, width)
				firstH = math.Min(charH, firstW*6.0/4.0)
				firstX = 0
				firstY = textTop + (textH-firstH)/2
			}
			if firstX+firstW > width {
				firstW = math.Max(0, width-firstX)
				firstH = math.Min(firstH, firstW*6.0/4.0)
				firstY = textTop + (textH-firstH)/2
			}
			if firstW > 0 && firstH > 0 {
				vec.strokes = append(vec.strokes, barcodeGlyphStrokes(fullDigits[0], firstX, firstY, firstW, firstH)...)
			}
			for i := 0; i < 6; i++ {
				cx := ox + float64(3+i*7)*modW + (7*modW-charW)/2
				vec.strokes = append(vec.strokes, barcodeGlyphStrokes(fullDigits[1+i], cx, cy, charW, charH)...)
			}
			for i := 0; i < 6; i++ {
				cx := ox + float64(50+i*7)*modW + (7*modW-charW)/2
				vec.strokes = append(vec.strokes, barcodeGlyphStrokes(fullDigits[7+i], cx, cy, charW, charH)...)
			}
		} else {
			vec.rects = barcode1DRects(bits, ox, barTop, modW, barH, nil, 0)
		}
	case BarcodePDF417:
		matrix, _, _, _, err := encodePDF417(norm.Content, norm.ErrorLevel, width/height)
		if err != nil {
			return barcodeVector{}, BarcodeOptions{}, err
		}
		qz := 2
		if norm.QuietZone != nil {
			qz = *norm.QuietZone
		}
		cols := len(matrix[0])
		rows := len(matrix)
		modW := width / float64(cols+2*qz)
		ox := float64(qz) * modW
		padY := math.Min(float64(qz)*modW, height*0.12)
		rowH := (height - 2*padY) / float64(rows)
		vec.rects = barcodeMatrixRects(matrix, ox, padY, modW, rowH)
	}
	return vec, norm, nil
}

// barcodeMatrixRects 将二维布尔矩阵每行连续黑模块合并为矩形切片，避免细缝并减小体积
// 入参: matrix 二维模块矩阵, ox 左起点, oy 上起点, modW 模块宽, modH 模块高
// 返回: []barcodeRect 合并后的矩形列表
func barcodeMatrixRects(matrix [][]bool, ox, oy, modW, modH float64) []barcodeRect {
	rects := make([]barcodeRect, 0, len(matrix)*8)
	for r, row := range matrix {
		y := oy + float64(r)*modH
		for c := 0; c < len(row); {
			if !row[c] {
				c++
				continue
			}
			start := c
			for c < len(row) && row[c] {
				c++
			}
			rects = append(rects, barcodeRect{
				x: ox + float64(start)*modW,
				y: y,
				w: float64(c-start) * modW,
				h: modH,
			})
		}
	}
	return rects
}

// barcode1DRects 将一维比特序列合并为黑条矩形，支持指定护条向下延伸
// 入参: bits 模块比特切片, ox 左起点, top 上起点, modW 模块宽, barH 标准条高, guard 护条判定函数, guardExt 护条下伸高度
// 返回: []barcodeRect 条码黑条矩形列表
func barcode1DRects(bits []bool, ox, top, modW, barH float64, guard func(int) bool, guardExt float64) []barcodeRect {
	rects := make([]barcodeRect, 0, len(bits)/2)
	for i := 0; i < len(bits); {
		if !bits[i] {
			i++
			continue
		}
		start := i
		isGuard := guard != nil && guard(start)
		for i < len(bits) && bits[i] && (guard == nil || guard(i) == isGuard) {
			i++
		}
		h := barH
		if isGuard {
			h += guardExt
		}
		rects = append(rects, barcodeRect{
			x: ox + float64(start)*modW,
			y: top,
			w: float64(i-start) * modW,
			h: h,
		})
	}
	return rects
}

// barcodeLayoutText 在给定矩形内水平居中排版等宽无字体矢量明文
// 入参: text ASCII明文, x 左边界, y 上边界, w 可用宽, h 可用高
// 返回: []barcodePolyline 折线列表, float64 描边线宽
func barcodeLayoutText(text string, x, y, w, h float64) ([]barcodePolyline, float64) {
	n := len(text)
	if n == 0 || w <= 0 || h <= 0 {
		return nil, 0
	}
	unitsW := float64(n)*6.0 - 2.0
	scale := math.Min(w/unitsW, h/7.0)
	charW := 4.0 * scale
	charH := 6.0 * scale
	step := 6.0 * scale
	totalW := unitsW * scale
	ox := x + (w-totalW)/2
	oy := y + (h-charH)/2
	strokes := make([]barcodePolyline, 0, n*2)
	for i := 0; i < n; i++ {
		strokes = append(strokes, barcodeGlyphStrokes(text[i], ox+float64(i)*step, oy, charW, charH)...)
	}
	strokeW := math.Max(scale*0.65, 0.08)
	if maxStroke := charW * 0.35; strokeW > maxStroke {
		strokeW = maxStroke
	}
	return strokes, strokeW
}

// barcodeGlyphStrokes 将单个可打印ASCII字符解码为局部坐标折线集合
// 入参: ch ASCII字符, x 左起点, y 上起点, w 字宽, h 字高
// 返回: []barcodePolyline 字符折线列表
func barcodeGlyphStrokes(ch byte, x, y, w, h float64) []barcodePolyline {
	if ch < 32 || ch > 126 {
		return nil
	}
	spec := barcodeGlyphs[ch-32]
	if spec == "" {
		return nil
	}
	sx, sy := w/4.0, h/6.0
	var result []barcodePolyline
	for seg := range strings.SplitSeq(spec, ";") {
		if len(seg) < 4 || len(seg)%2 != 0 {
			continue
		}
		pts := make([][2]float64, len(seg)/2)
		for i := 0; i < len(seg); i += 2 {
			gx := float64(seg[i] - '0')
			gy := float64(seg[i+1] - '0')
			pts[i/2] = [2]float64{x + gx*sx, y + gy*sy}
		}
		result = append(result, barcodePolyline{pts: pts})
	}
	return result
}

// barcodeWriteRectsPath 将矩形集合编码为OFD或SVG闭合路径指令
// 入参: b 字符串构建器, rects 矩形集合, closeCmd 闭合命令字符（OFD用'C'，SVG用'Z'）
func barcodeWriteRectsPath(b *strings.Builder, rects []barcodeRect, closeCmd byte) {
	for i, r := range rects {
		if i > 0 {
			b.WriteByte(' ')
		}
		x1, y1 := ofdNumber(r.x), ofdNumber(r.y)
		x2, y2 := ofdNumber(r.x+r.w), ofdNumber(r.y+r.h)
		b.WriteString("M ")
		b.WriteString(x1)
		b.WriteByte(' ')
		b.WriteString(y1)
		b.WriteString(" L ")
		b.WriteString(x2)
		b.WriteByte(' ')
		b.WriteString(y1)
		b.WriteString(" L ")
		b.WriteString(x2)
		b.WriteByte(' ')
		b.WriteString(y2)
		b.WriteString(" L ")
		b.WriteString(x1)
		b.WriteByte(' ')
		b.WriteString(y2)
		b.WriteByte(' ')
		b.WriteByte(closeCmd)
	}
}

// barcodeWriteStrokesPath 将折线集合编码为M/L路径指令
// 入参: b 字符串构建器, strokes 折线列表
func barcodeWriteStrokesPath(b *strings.Builder, strokes []barcodePolyline) {
	first := true
	for _, line := range strokes {
		if len(line.pts) < 2 {
			continue
		}
		for i, pt := range line.pts {
			if !first {
				b.WriteByte(' ')
			}
			first = false
			if i == 0 {
				b.WriteString("M ")
			} else {
				b.WriteString("L ")
			}
			b.WriteString(ofdNumber(pt[0]))
			b.WriteByte(' ')
			b.WriteString(ofdNumber(pt[1]))
		}
	}
}

// qrParseErrorLevel 将纠错等级文本解析为0..3索引（L=0,M=1,Q=2,H=3）
// 入参: level 纠错等级文本
// 返回: int 等级索引, error 非法等级错误
func qrParseErrorLevel(level string) (int, error) {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "L":
		return 0, nil
	case "", "M":
		return 1, nil
	case "Q":
		return 2, nil
	case "H":
		return 3, nil
	default:
		return 0, fmt.Errorf("invalid QR error correction level %q", level)
	}
}

// qrChooseMode 按内容字符集自动选择最优QR编码模式
// 入参: content 待编码文本
// 返回: int QR模式常量
func qrChooseMode(content string) int {
	numeric := true
	alnum := true
	for i := 0; i < len(content); i++ {
		c := content[i]
		if c < '0' || c > '9' {
			numeric = false
		}
		if strings.IndexByte(qrAlnumChars, c) < 0 {
			alnum = false
			break
		}
	}
	if numeric {
		return qrModeNumeric
	}
	if alnum {
		return qrModeAlnum
	}
	return qrModeByte
}

// qrCharCountBits 返回指定版本和模式下的字符计数字段位数
// 入参: version 版本号1..40, mode 编码模式
// 返回: int 计数字段位数
func qrCharCountBits(version, mode int) int {
	band := 0
	if version >= 27 {
		band = 2
	} else if version >= 10 {
		band = 1
	}
	switch mode {
	case qrModeNumeric:
		return [3]int{10, 12, 14}[band]
	case qrModeAlnum:
		return [3]int{9, 11, 13}[band]
	default:
		return [3]int{8, 16, 16}[band]
	}
}

// qrTotalCodewords 计算指定QR版本的总码字容量（数据+纠错）
// 入参: version 版本号1..40
// 返回: int 总码字数
func qrTotalCodewords(version int) int {
	modules := (16*version+128)*version + 64
	if version >= 2 {
		a := version/7 + 2
		modules -= (25*a-10)*a - 55
	}
	if version >= 7 {
		modules -= 36
	}
	return modules / 8
}

// qrDataCapacity 计算指定版本和纠错等级的数据码字容量
// 入参: version 版本号1..40, ecLevel 纠错等级索引0..3
// 返回: int 数据码字容量
func qrDataCapacity(version, ecLevel int) int {
	return qrTotalCodewords(version) - qrECPerBlock[ecLevel][version-1]*qrNumBlocks[ecLevel][version-1]
}

// qrAlignCoords 计算ISO/IEC18004附录E校正图形中心坐标序列
// 入参: version 版本号1..40
// 返回: []int 升序中心坐标列表
func qrAlignCoords(version int) []int {
	if version == 1 {
		return nil
	}
	numAlign := version/7 + 2
	step := ((version*4 + numAlign*2 + 1) / (numAlign*2 - 2)) * 2
	if version == 32 {
		step = 26
	}
	coords := make([]int, numAlign)
	coords[0] = 6
	pos := version*4 + 10
	for i := numAlign - 1; i >= 1; i-- {
		coords[i] = pos
		pos -= step
	}
	return coords
}

// qrPayloadBits 计算指定模式与内容在不包含模式头和计数字段时的数据比特数
// 入参: content 待编码文本, mode 编码模式
// 返回: int 净数据比特数
func qrPayloadBits(content string, mode int) int {
	n := len(content)
	switch mode {
	case qrModeNumeric:
		rem := n % 3
		extra := 0
		if rem == 1 {
			extra = 4
		} else if rem == 2 {
			extra = 7
		}
		return (n/3)*10 + extra
	case qrModeAlnum:
		return (n/2)*11 + (n%2)*6
	default:
		return n * 8
	}
}

// qrEncodeDataCodewords 生成指定版本的完整数据码字序列（含终止符与交替填充字节）
// 入参: content 待编码文本, mode 编码模式, version 版本号1..40, ecLevel 纠错等级索引0..3
// 返回: []byte 完整数据码字序列
func qrEncodeDataCodewords(content string, mode, version, ecLevel int) []byte {
	capBytes := qrDataCapacity(version, ecLevel)
	var buf qrBitBuffer
	buf.appendBits(uint32(mode), 4)
	buf.appendBits(uint32(len(content)), qrCharCountBits(version, mode))
	switch mode {
	case qrModeNumeric:
		for i := 0; i < len(content); i += 3 {
			end := min(i+3, len(content))
			val := 0
			for j := i; j < end; j++ {
				val = val*10 + int(content[j]-'0')
			}
			bits := 10
			if end-i == 2 {
				bits = 7
			} else if end-i == 1 {
				bits = 4
			}
			buf.appendBits(uint32(val), bits)
		}
	case qrModeAlnum:
		for i := 0; i < len(content); i += 2 {
			v1 := strings.IndexByte(qrAlnumChars, content[i])
			if i+1 < len(content) {
				v2 := strings.IndexByte(qrAlnumChars, content[i+1])
				buf.appendBits(uint32(v1*45+v2), 11)
			} else {
				buf.appendBits(uint32(v1), 6)
			}
		}
	default:
		for i := 0; i < len(content); i++ {
			buf.appendBits(uint32(content[i]), 8)
		}
	}
	capBits := capBytes * 8
	term := min(4, capBits-buf.bitLen)
	buf.appendBits(0, term)
	if rem := buf.bitLen % 8; rem != 0 {
		buf.appendBits(0, 8-rem)
	}
	for pad := 0; len(buf.bits) < capBytes; pad++ {
		if pad%2 == 0 {
			buf.bits = append(buf.bits, 0xEC)
		} else {
			buf.bits = append(buf.bits, 0x11)
		}
	}
	return buf.bits
}

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		qrGFExp[i] = byte(x)
		qrGFExp[i+255] = byte(x)
		qrGFLog[x] = byte(i)
		x <<= 1
		if x >= 256 {
			x ^= 0x11D
		}
	}
	for ecLevel := range qrECPerBlock {
		for ver := range qrECPerBlock[ecLevel] {
			ecCount := qrECPerBlock[ecLevel][ver]
			if ecCount > 0 && ecCount < len(qrRSGenTable) && qrRSGenTable[ecCount] == nil {
				qrRSGenTable[ecCount] = qrBuildRSGenerator(ecCount)
			}
		}
	}
}

// qrGFMul 在GF(256)本原多项式0x11D下通过查表计算乘法
// 入参: x 乘数, y 被乘数
// 返回: byte 乘积
func qrGFMul(x, y byte) byte {
	if x == 0 || y == 0 {
		return 0
	}
	return qrGFExp[int(qrGFLog[x])+int(qrGFLog[y])]
}

// qrBuildRSGenerator 构造指定纠错码字数的Reed-Solomon生成多项式系数
// 入参: ecCount 纠错码字数
// 返回: []byte 生成多项式系数切片
func qrBuildRSGenerator(ecCount int) []byte {
	gen := make([]byte, ecCount)
	gen[ecCount-1] = 1
	root := byte(1)
	for i := 0; i < ecCount; i++ {
		for j := 0; j < ecCount; j++ {
			gen[j] = qrGFMul(gen[j], root)
			if j+1 < ecCount {
				gen[j] ^= gen[j+1]
			}
		}
		root = qrGFMul(root, 2)
	}
	return gen
}

// qrRSCompute 计算单块数据的Reed-Solomon纠错码字
// 入参: data 数据字节切片, ecCount 纠错码字数
// 返回: []byte 纠错码字切片
func qrRSCompute(data []byte, ecCount int) []byte {
	var gen []byte
	if ecCount > 0 && ecCount < len(qrRSGenTable) && qrRSGenTable[ecCount] != nil {
		gen = qrRSGenTable[ecCount]
	} else {
		gen = qrBuildRSGenerator(ecCount)
	}
	rem := make([]byte, ecCount)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[ecCount-1] = 0
		if factor == 0 {
			continue
		}
		logFactor := int(qrGFLog[factor])
		for j := 0; j < ecCount; j++ {
			if g := gen[j]; g != 0 {
				rem[j] ^= qrGFExp[logFactor+int(qrGFLog[g])]
			}
		}
	}
	return rem
}

// qrInterleaveBlocks 按ISO/IEC18004多块规则计算RS纠错并交错全部码字
// 入参: data 数据码字, version 版本号1..40, ecLevel 纠错等级索引0..3
// 返回: []byte 交错后的完整码字序列
func qrInterleaveBlocks(data []byte, version, ecLevel int) []byte {
	totalCW := qrTotalCodewords(version)
	ecPerBlock := qrECPerBlock[ecLevel][version-1]
	numBlocks := qrNumBlocks[ecLevel][version-1]
	numShort := numBlocks - totalCW%numBlocks
	shortLen := totalCW / numBlocks
	shortDataLen := shortLen - ecPerBlock
	dataBlocks := make([][]byte, numBlocks)
	ecBlocks := make([][]byte, numBlocks)
	offset := 0
	for b := 0; b < numBlocks; b++ {
		dLen := shortDataLen
		if b >= numShort {
			dLen++
		}
		block := data[offset : offset+dLen]
		offset += dLen
		dataBlocks[b] = block
		ecBlocks[b] = qrRSCompute(block, ecPerBlock)
	}
	out := make([]byte, 0, totalCW)
	maxDataLen := shortDataLen
	if numShort < numBlocks {
		maxDataLen++
	}
	for i := 0; i < maxDataLen; i++ {
		for b := 0; b < numBlocks; b++ {
			if i < len(dataBlocks[b]) {
				out = append(out, dataBlocks[b][i])
			}
		}
	}
	for i := 0; i < ecPerBlock; i++ {
		for b := 0; b < numBlocks; b++ {
			out = append(out, ecBlocks[b][i])
		}
	}
	return out
}

// qrFormatInfo 计算15位BCH格式信息（含0x5412掩码）
// 入参: ecLevel 纠错等级索引0..3, mask 掩码编号0..7
// 返回: int 15位格式信息
func qrFormatInfo(ecLevel, mask int) int {
	data := (qrFormatECBits[ecLevel] << 3) | mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	return ((data << 10) | rem) ^ 0x5412
}

// qrVersionInfo 计算Version>=7的18位BCH版本信息
// 入参: version 版本号7..40
// 返回: int 18位版本信息
func qrVersionInfo(version int) int {
	rem := version
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	return (version << 12) | rem
}

// qrMaskCondition 判断坐标在指定掩码下是否需要翻转
// 入参: mask 掩码编号0..7, r 行号, c 列号
// 返回: bool 是否翻转
func qrMaskCondition(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	default:
		return ((r+c)%2+(r*c)%3)%2 == 0
	}
}

// qrDrawFunctionPatterns 绘制定位符、分隔符、校正图形、时序图形与格式/版本占位
// 入参: version 版本号1..40, modules 模块值矩阵, isFunc 功能模块标记矩阵
func qrDrawFunctionPatterns(version int, modules, isFunc [][]bool) {
	size := len(modules)
	set := func(r, c int, dark bool) {
		if r >= 0 && r < size && c >= 0 && c < size {
			modules[r][c] = dark
			isFunc[r][c] = true
		}
	}
	for i := 0; i < size; i++ {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	finders := [3][2]int{{3, 3}, {3, size - 4}, {size - 4, 3}}
	for _, f := range finders {
		for dr := -4; dr <= 4; dr++ {
			for dc := -4; dc <= 4; dc++ {
				dist := max(qrAbs(dr), qrAbs(dc))
				set(f[0]+dr, f[1]+dc, dist != 2 && dist != 4)
			}
		}
	}
	coords := qrAlignCoords(version)
	n := len(coords)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if (i == 0 && j == 0) || (i == 0 && j == n-1) || (i == n-1 && j == 0) {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					dist := max(qrAbs(dr), qrAbs(dc))
					set(coords[i]+dr, coords[j]+dc, dist != 1)
				}
			}
		}
	}
	qrWriteFormatBits(modules, isFunc, 0)
	if version >= 7 {
		bits := qrVersionInfo(version)
		for i := 0; i < 18; i++ {
			dark := (bits>>i)&1 != 0
			a := size - 11 + i%3
			b := i / 3
			set(a, b, dark)
			set(b, a, dark)
		}
	}
}

// qrWriteFormatBits 将15位格式信息与暗模块写入矩阵两处标准位置
// 入参: modules 模块矩阵, isFunc 功能模块标记矩阵, bits 15位格式信息
func qrWriteFormatBits(modules, isFunc [][]bool, bits int) {
	size := len(modules)
	for i := 0; i <= 5; i++ {
		dark := (bits>>i)&1 != 0
		modules[i][8] = dark
		isFunc[i][8] = true
	}
	modules[7][8], isFunc[7][8] = (bits>>6)&1 != 0, true
	modules[8][8], isFunc[8][8] = (bits>>7)&1 != 0, true
	modules[8][7], isFunc[8][7] = (bits>>8)&1 != 0, true
	for i := 9; i < 15; i++ {
		dark := (bits>>i)&1 != 0
		modules[8][14-i] = dark
		isFunc[8][14-i] = true
	}
	for i := 0; i < 8; i++ {
		dark := (bits>>i)&1 != 0
		modules[8][size-1-i] = dark
		isFunc[8][size-1-i] = true
	}
	for i := 8; i < 15; i++ {
		dark := (bits>>i)&1 != 0
		modules[size-15+i][8] = dark
		isFunc[size-15+i][8] = true
	}
	modules[size-8][8], isFunc[size-8][8] = true, true
}

// qrPlaceData 按ISO/IEC18004蛇形顺序将交错码字写入非功能模块
// 入参: modules 模块矩阵, isFunc 功能模块标记矩阵, codewords 交错码字
func qrPlaceData(modules, isFunc [][]bool, codewords []byte) {
	size := len(modules)
	bitIdx := 0
	totalBits := len(codewords) * 8
	upward := true
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < size; vert++ {
			r := vert
			if upward {
				r = size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				c := right - j
				if !isFunc[r][c] {
					dark := false
					if bitIdx < totalBits {
						dark = (codewords[bitIdx>>3]>>(7-(bitIdx&7)))&1 != 0
						bitIdx++
					}
					modules[r][c] = dark
				}
			}
		}
		upward = !upward
	}
}

// qrPenaltyScore 按ISO/IEC18004四项惩罚规则计算掩码总罚分
// 入参: modules 模块矩阵
// 返回: int 惩罚总分
func qrPenaltyScore(modules [][]bool) int {
	size := len(modules)
	score := 0
	for r := 0; r < size; r++ {
		runColor := false
		runLen := 0
		for c := 0; c < size; c++ {
			if modules[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = modules[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for c := 0; c < size; c++ {
		runColor := false
		runLen := 0
		for r := 0; r < size; r++ {
			if modules[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = modules[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for r := 0; r < size-1; r++ {
		for c := 0; c < size-1; c++ {
			v := modules[r][c]
			if v == modules[r][c+1] && v == modules[r+1][c] && v == modules[r+1][c+1] {
				score += 3
			}
		}
	}
	const patA = 0b10111010000
	const patB = 0b00001011101
	for r := 0; r < size; r++ {
		bits := 0
		for c := 0; c < size; c++ {
			bits = ((bits << 1) & 0x7FF)
			if modules[r][c] {
				bits |= 1
			}
			if c >= 10 && (bits == patA || bits == patB) {
				score += 40
			}
		}
	}
	for c := 0; c < size; c++ {
		bits := 0
		for r := 0; r < size; r++ {
			bits = ((bits << 1) & 0x7FF)
			if modules[r][c] {
				bits |= 1
			}
			if r >= 10 && (bits == patA || bits == patB) {
				score += 40
			}
		}
	}
	dark := 0
	for r := 0; r < size; r++ {
		for c := 0; c < size; c++ {
			if modules[r][c] {
				dark++
			}
		}
	}
	total := size * size
	k := qrAbs(dark*20-total*10) / total
	score += k * 10
	return score
}

// qrAbs 返回整数绝对值
// 入参: v 整数
// 返回: int 绝对值
func qrAbs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// encodeQR 按ISO/IEC18004自动选版、纠错、交错并择优8种掩码生成QR布尔矩阵
// 入参: content 编码文本, errorLevel 纠错等级L/M/Q/H
// 返回: [][]bool QR矩阵, int 选定版本号1..40, error 容量或参数错误
func encodeQR(content, errorLevel string) ([][]bool, int, error) {
	if len(content) > qrMaxContentLen {
		return nil, 0, fmt.Errorf("QR content length %d exceeds maximum limit %d", len(content), qrMaxContentLen)
	}
	ecLevel, err := qrParseErrorLevel(errorLevel)
	if err != nil {
		return nil, 0, err
	}
	mode := qrChooseMode(content)
	payloadBits := qrPayloadBits(content, mode)
	version := 0
	for v := 1; v <= 40; v++ {
		totalBits := 4 + qrCharCountBits(v, mode) + payloadBits
		if totalBits <= qrDataCapacity(v, ecLevel)*8 {
			version = v
			break
		}
	}
	if version == 0 {
		return nil, 0, fmt.Errorf("QR content length %d exceeds version 40 capacity", len(content))
	}
	dataCW := qrEncodeDataCodewords(content, mode, version, ecLevel)
	allCW := qrInterleaveBlocks(dataCW, version, ecLevel)
	size := 4*version + 17
	baseBuf := make([]bool, size*size)
	isFuncBuf := make([]bool, size*size)
	candBuf := make([]bool, size*size)
	base := make([][]bool, size)
	isFunc := make([][]bool, size)
	cand := make([][]bool, size)
	for r := 0; r < size; r++ {
		off := r * size
		base[r] = baseBuf[off : off+size : off+size]
		isFunc[r] = isFuncBuf[off : off+size : off+size]
		cand[r] = candBuf[off : off+size : off+size]
	}
	qrDrawFunctionPatterns(version, base, isFunc)
	qrPlaceData(base, isFunc, allCW)
	applyMask := func(mask int) {
		for r := 0; r < size; r++ {
			baseRow := base[r]
			funcRow := isFunc[r]
			candRow := cand[r]
			for c := 0; c < size; c++ {
				v := baseRow[c]
				if !funcRow[c] && qrMaskCondition(mask, r, c) {
					v = !v
				}
				candRow[c] = v
			}
		}
		qrWriteFormatBits(cand, isFunc, qrFormatInfo(ecLevel, mask))
	}
	bestMask := 0
	bestPenalty := math.MaxInt
	for mask := 0; mask < 8; mask++ {
		applyMask(mask)
		if p := qrPenaltyScore(cand); p < bestPenalty {
			bestPenalty = p
			bestMask = mask
		}
	}
	if bestMask != 7 {
		applyMask(bestMask)
	}
	return cand, version, nil
}

// code128CharValue 返回指定字节在Code A或Code B下的符号值
// 入参: set 字符集0(A)或1(B), ch ASCII字节
// 返回: int 符号值0..95，不支持时返回-1
func code128CharValue(set int, ch byte) int {
	if set == 0 {
		if ch >= 32 && ch <= 95 {
			return int(ch - 32)
		}
		if ch <= 31 {
			return int(ch) + 64
		}
		return -1
	}
	if ch >= 32 && ch <= 127 {
		return int(ch - 32)
	}
	return -1
}

// encodeCode128Codes 按动态规划计算ISO/IEC15417最短Code128码字序列（含起止与Mod103校验）
// 入参: content ASCII文本
// 返回: []int 完整符号值序列, error 非ASCII或空内容错误
func encodeCode128Codes(content string) ([]int, error) {
	n := len(content)
	if n == 0 {
		return nil, fmt.Errorf("Code 128 content must not be empty")
	}
	for i := 0; i < n; i++ {
		if content[i] > 127 {
			return nil, fmt.Errorf("Code 128 requires ASCII characters, got byte 0x%02X", content[i])
		}
	}
	const inf = math.MaxInt / 4
	dp := make([][3]int, n+1)
	prevPos := make([][3]int, n+1)
	prevSet := make([][3]int, n+1)
	prevCode1 := make([][3]int, n+1)
	prevCode2 := make([][3]int, n+1)
	for i := 0; i <= n; i++ {
		dp[i] = [3]int{inf, inf, inf}
	}
	dp[0] = [3]int{1, 1, 1}
	prevCode1[0] = [3]int{103, 104, 105}
	prevCode2[0] = [3]int{-1, -1, -1}
	latch := [3]int{101, 100, 99}
	relax := func(toPos, toSet, cost, fromPos, fromSet, c1, c2 int) {
		if cost < dp[toPos][toSet] {
			dp[toPos][toSet] = cost
			prevPos[toPos][toSet] = fromPos
			prevSet[toPos][toSet] = fromSet
			prevCode1[toPos][toSet] = c1
			prevCode2[toPos][toSet] = c2
		}
	}
	for i := 0; i < n; i++ {
		ch := content[i]
		isPair := i+1 < n && ch >= '0' && ch <= '9' && content[i+1] >= '0' && content[i+1] <= '9'
		for _, fromSet := range [3]int{1, 0, 2} {
			cur := dp[i][fromSet]
			if cur >= inf {
				continue
			}
			for _, toSet := range [2]int{1, 0} {
				if val := code128CharValue(toSet, ch); val >= 0 {
					if fromSet == toSet {
						relax(i+1, toSet, cur+1, i, fromSet, val, -1)
					} else {
						relax(i+1, toSet, cur+2, i, fromSet, latch[toSet], val)
						if fromSet != 2 {
							relax(i+1, fromSet, cur+2, i, fromSet, 98, val)
						}
					}
				}
			}
			if isPair {
				pairVal := int(ch-'0')*10 + int(content[i+1]-'0')
				if fromSet == 2 {
					relax(i+2, 2, cur+1, i, fromSet, pairVal, -1)
				} else {
					relax(i+2, 2, cur+2, i, fromSet, latch[2], pairVal)
				}
			}
		}
	}
	bestSet := 1
	for _, s := range [3]int{1, 2, 0} {
		if dp[n][s] < dp[n][bestSet] {
			bestSet = s
		}
	}
	var rev []int
	pos, set := n, bestSet
	for pos > 0 {
		c1, c2 := prevCode1[pos][set], prevCode2[pos][set]
		if c2 >= 0 {
			rev = append(rev, c2)
		}
		rev = append(rev, c1)
		np, ns := prevPos[pos][set], prevSet[pos][set]
		pos, set = np, ns
	}
	rev = append(rev, prevCode1[0][set])
	codes := make([]int, len(rev)+2)
	for i := 0; i < len(rev); i++ {
		codes[i] = rev[len(rev)-1-i]
	}
	check := codes[0] % 103
	for i := 1; i < len(rev); i++ {
		check = (check + (i%103)*codes[i]) % 103
	}
	codes[len(rev)] = check
	codes[len(rev)+1] = 106
	return codes, nil
}

// encodeCode128 编码Code128条码模块比特序列与符号值序列
// 入参: content ASCII文本
// 返回: []bool 模块比特流, []int 码字序列, error 编码错误
func encodeCode128(content string) ([]bool, []int, error) {
	codes, err := encodeCode128Codes(content)
	if err != nil {
		return nil, nil, err
	}
	bits := make([]bool, 0, (len(codes)-1)*11+13)
	for _, code := range codes {
		pat := code128Patterns[code]
		for i := 0; i < len(pat); i++ {
			dark := i%2 == 0
			w := int(pat[i] - '0')
			for k := 0; k < w; k++ {
				bits = append(bits, dark)
			}
		}
	}
	return bits, codes, nil
}

// ean13CheckDigit 计算12位数字的EAN-13标准Mod10加权校验位
// 入参: digits12 12位数字文本
// 返回: byte 校验位数字字符
func ean13CheckDigit(digits12 string) byte {
	sum := 0
	for i := 0; i < 12; i++ {
		d := int(digits12[i] - '0')
		if i%2 == 1 {
			d *= 3
		}
		sum += d
	}
	return byte('0' + (10-sum%10)%10)
}

// ean13ReverseBits7 将7位编码比特左右反转用于G编码推导
// 入参: v 7位编码值
// 返回: uint8 反转后的7位编码
func ean13ReverseBits7(v uint8) uint8 {
	var out uint8
	for i := 0; i < 7; i++ {
		out = (out << 1) | ((v >> i) & 1)
	}
	return out
}

// encodeEAN13 校验并编码ISO/IEC15420标准95模块EAN-13条码
// 入参: content 12或13位纯数字
// 返回: []bool 95模块比特流, string 完整13位数字, error 位数或校验错误
func encodeEAN13(content string) ([]bool, string, error) {
	if len(content) != 12 && len(content) != 13 {
		return nil, "", fmt.Errorf("EAN-13 requires 12 or 13 digits, got %d", len(content))
	}
	for i := 0; i < len(content); i++ {
		if content[i] < '0' || content[i] > '9' {
			return nil, "", fmt.Errorf("EAN-13 requires numeric digits only")
		}
	}
	check := ean13CheckDigit(content[:12])
	full := content
	if len(content) == 12 {
		full = content + string(check)
	} else if content[12] != check {
		return nil, "", fmt.Errorf("invalid EAN-13 check digit: expected %c, got %c", check, content[12])
	}
	bits := make([]bool, 0, 95)
	appendBits := func(pat uint8, width int) {
		for i := width - 1; i >= 0; i-- {
			bits = append(bits, (pat>>i)&1 != 0)
		}
	}
	appendBits(0b101, 3)
	parity := ean13ParityMap[full[0]-'0']
	for i := 0; i < 6; i++ {
		d := full[1+i] - '0'
		lPat := ean13LPatterns[d]
		if parity[i] == 'L' {
			appendBits(lPat, 7)
		} else {
			rPat := (^lPat) & 0x7F
			appendBits(ean13ReverseBits7(rPat), 7)
		}
	}
	appendBits(0b01010, 5)
	for i := 0; i < 6; i++ {
		d := full[7+i] - '0'
		rPat := (^ean13LPatterns[d]) & 0x7F
		appendBits(rPat, 7)
	}
	appendBits(0b101, 3)
	return bits, full, nil
}

// pdf417ParseErrorLevel 解析PDF417纠错等级0..8，空串表示自动选择
// 入参: level 纠错等级文本
// 返回: int 等级值0..8, bool 是否显式指定, error 非法等级错误
func pdf417ParseErrorLevel(level string) (int, bool, error) {
	s := strings.TrimSpace(level)
	if s == "" {
		return 2, false, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > 8 {
		return 0, false, fmt.Errorf("invalid PDF417 error correction level %q", level)
	}
	return v, true, nil
}

// pdf417IsTextByte 判断字节是否属于PDF417文本压缩可编码字符集
// 入参: b 字节值
// 返回: bool 是否为文本模式字符
func pdf417IsTextByte(b byte) bool {
	return b == '\t' || b == '\n' || b == '\r' || (b >= 32 && b <= 126)
}

// pdf417CountDigits 统计从起始偏移开始的连续ASCII数字长度
// 入参: data 字节切片, start 起始索引
// 返回: int 连续数字个数
func pdf417CountDigits(data []byte, start int) int {
	n := 0
	for start+n < len(data) && data[start+n] >= '0' && data[start+n] <= '9' {
		n++
	}
	return n
}

// pdf417CountText 统计从起始偏移开始的连续文本字符长度
// 入参: data 字节切片, start 起始索引
// 返回: int 连续文本字符个数
func pdf417CountText(data []byte, start int) int {
	n := 0
	for start+n < len(data) && pdf417IsTextByte(data[start+n]) {
		n++
	}
	return n
}

// pdf417TextSubValue 查询字节在指定文本子模式下的编码值
// 入参: sub 子模式0(Alpha)/1(Lower)/2(Mixed)/3(Punct), b 字节值
// 返回: int 编码值0..28，不在当前子模式返回-1
func pdf417TextSubValue(sub int, b byte) int {
	switch sub {
	case 0:
		if b >= 'A' && b <= 'Z' {
			return int(b - 'A')
		}
		if b == ' ' {
			return 26
		}
	case 1:
		if b >= 'a' && b <= 'z' {
			return int(b - 'a')
		}
		if b == ' ' {
			return 26
		}
	case 2:
		if idx := strings.IndexByte(pdf417MixedChars, b); idx >= 0 {
			return idx
		}
		if b == ' ' {
			return 26
		}
	case 3:
		if idx := strings.IndexByte(pdf417PunctChars, b); idx >= 0 {
			return idx
		}
	}
	return -1
}

// pdf417EncodeText 按ISO/IEC15438文本压缩模式将ASCII段编码为码字切片
// 入参: data 文本字节切片
// 返回: []int 编码后的码字切片
func pdf417EncodeText(data []byte) []int {
	vals := make([]int, 0, len(data)*2)
	sub := 0
	for i := 0; i < len(data); i++ {
		b := data[i]
		if v := pdf417TextSubValue(sub, b); v >= 0 {
			vals = append(vals, v)
			continue
		}
		if b >= 'A' && b <= 'Z' {
			switch sub {
			case 1:
				if i+1 < len(data) && data[i+1] >= 'A' && data[i+1] <= 'Z' {
					vals = append(vals, 28, 28)
					sub = 0
				} else {
					vals = append(vals, 27)
				}
			case 2:
				vals = append(vals, 28)
				sub = 0
			case 3:
				vals = append(vals, 29)
				sub = 0
			}
			vals = append(vals, int(b-'A'))
			continue
		}
		if b >= 'a' && b <= 'z' {
			switch sub {
			case 0, 2:
				vals = append(vals, 27)
			case 3:
				vals = append(vals, 29, 27)
			}
			sub = 1
			vals = append(vals, int(b-'a'))
			continue
		}
		if v := pdf417TextSubValue(2, b); v >= 0 {
			if sub == 3 {
				vals = append(vals, 29, 28)
			} else {
				vals = append(vals, 28)
			}
			sub = 2
			vals = append(vals, v)
			continue
		}
		pv := pdf417TextSubValue(3, b)
		nextPunct := i+1 < len(data) && pdf417TextSubValue(0, data[i+1]) < 0 && pdf417TextSubValue(1, data[i+1]) < 0 && pdf417TextSubValue(2, data[i+1]) < 0 && pdf417TextSubValue(3, data[i+1]) >= 0
		if nextPunct {
			if sub == 0 || sub == 1 {
				vals = append(vals, 28, 25)
			} else if sub == 2 {
				vals = append(vals, 25)
			}
			sub = 3
			vals = append(vals, pv)
		} else {
			vals = append(vals, 29, pv)
		}
	}
	if len(vals)%2 == 1 {
		vals = append(vals, 29)
	}
	out := make([]int, 0, len(vals)/2)
	for i := 0; i < len(vals); i += 2 {
		out = append(out, vals[i]*30+vals[i+1])
	}
	return out
}

// pdf417EncodeNumeric 按ISO/IEC15438数字压缩模式编码纯数字段
// 入参: data 数字字节切片
// 返回: []int 编码后的码字切片
func pdf417EncodeNumeric(data []byte) []int {
	base900 := big.NewInt(900)
	var out []int
	for i := 0; i < len(data); i += 44 {
		end := min(i+44, len(data))
		chunk := make([]byte, 1+(end-i))
		chunk[0] = '1'
		copy(chunk[1:], data[i:end])
		num, _ := new(big.Int).SetString(string(chunk), 10)
		var rem big.Int
		var rev []int
		for num.Sign() > 0 {
			num.QuoRem(num, base900, &rem)
			rev = append(rev, int(rem.Int64()))
		}
		for j := len(rev) - 1; j >= 0; j-- {
			out = append(out, rev[j])
		}
	}
	return out
}

// pdf417EncodeBytes 按ISO/IEC15438字节压缩模式编码任意字节流（每6字节压5码字）
// 入参: data 字节切片
// 返回: []int 编码后的码字切片
func pdf417EncodeBytes(data []byte) []int {
	out := make([]int, 0, (len(data)/6)*5+len(data)%6)
	i := 0
	for ; i+6 <= len(data); i += 6 {
		var v uint64
		for j := 0; j < 6; j++ {
			v = (v << 8) | uint64(data[i+j])
		}
		var cw [5]int
		for j := 4; j >= 0; j-- {
			cw[j] = int(v % 900)
			v /= 900
		}
		out = append(out, cw[:]...)
	}
	for ; i < len(data); i++ {
		out = append(out, int(data[i]))
	}
	return out
}

// pdf417EncodeData 自动在Text、Numeric与Byte压缩模式间切换生成PDF417原始数据码字
// 入参: data 待编码UTF-8字节切片
// 返回: []int 数据码字序列（不含SLD与填充）
func pdf417EncodeData(data []byte) []int {
	var out []int
	mode := pdf417LatchText
	for i := 0; i < len(data); {
		if dn := pdf417CountDigits(data, i); dn >= 13 {
			out = append(out, pdf417LatchNumeric)
			out = append(out, pdf417EncodeNumeric(data[i:i+dn])...)
			mode = pdf417LatchNumeric
			i += dn
			continue
		}
		if pdf417IsTextByte(data[i]) {
			end := i
			for end < len(data) && pdf417IsTextByte(data[end]) {
				if pdf417CountDigits(data, end) >= 13 {
					break
				}
				end++
			}
			if mode != pdf417LatchText {
				out = append(out, pdf417LatchText)
				mode = pdf417LatchText
			}
			out = append(out, pdf417EncodeText(data[i:end])...)
			i = end
			continue
		}
		end := i
		for end < len(data) {
			if pdf417CountDigits(data, end) >= 13 {
				break
			}
			if pdf417CountText(data, end) >= 5 {
				break
			}
			end++
		}
		seg := data[i:end]
		if len(seg)%6 == 0 {
			out = append(out, pdf417LatchByte6)
		} else {
			out = append(out, pdf417LatchByte)
		}
		out = append(out, pdf417EncodeBytes(seg)...)
		mode = pdf417LatchByte
		i = end
	}
	return out
}

// pdf417RSCompute 在GF(929)上计算ISO/IEC15438标准Reed-Solomon纠错码字
// 入参: data 含SLD和填充的完整数据码字, ecLevel 纠错等级0..8
// 返回: []int 长度为2^(ecLevel+1)的纠错码字切片
func pdf417RSCompute(data []int, ecLevel int) []int {
	k := 1 << (ecLevel + 1)
	gen := make([]int, k+1)
	gen[0] = 1
	factor := 3
	for i := 0; i < k; i++ {
		for j := i + 1; j >= 1; j-- {
			gen[j] = (gen[j-1] + 929 - (gen[j]*factor)%929) % 929
		}
		gen[0] = (929 - (gen[0]*factor)%929) % 929
		factor = (factor * 3) % 929
	}
	e := make([]int, k)
	for _, d := range data {
		t1 := (d + e[k-1]) % 929
		for j := k - 1; j >= 1; j-- {
			t2 := (t1 * gen[j]) % 929
			e[j] = (e[j-1] + 929 - t2) % 929
		}
		e[0] = (929 - (t1*gen[0])%929) % 929
	}
	out := make([]int, k)
	for j := 0; j < k; j++ {
		v := e[k-1-j]
		if v != 0 {
			v = 929 - v
		}
		out[j] = v
	}
	return out
}

// pdf417ChooseLayout 按总码字数和目标宽高比择优列数（1..30）与行数（3..90）
// 入参: minTotal 最少所需格子数（1+数据+纠错）, aspect 目标宽高比
// 返回: int 列数, int 行数, error 超出容量错误
func pdf417ChooseLayout(minTotal int, aspect float64) (int, int, error) {
	if !finite(aspect) || aspect <= 0 {
		aspect = 3.0
	}
	bestCols, bestRows := 0, 0
	bestDiff := math.MaxFloat64
	for cols := 1; cols <= 30; cols++ {
		rows := (minTotal + cols - 1) / cols
		if rows < 3 {
			rows = 3
		}
		if rows > 90 || rows*cols > 928 {
			continue
		}
		natAspect := float64(17*cols+69) / float64(3*rows)
		diff := math.Abs(math.Log(natAspect / aspect))
		if diff < bestDiff {
			bestDiff = diff
			bestCols = cols
			bestRows = rows
		}
	}
	if bestCols == 0 {
		return 0, 0, fmt.Errorf("PDF417 content exceeds maximum capacity (928 codewords)")
	}
	return bestCols, bestRows, nil
}

// pdf417RowIndicators 计算第r行的左行指示符与右行指示符码字
// 入参: r 零基行号, rows 总行数, cols 数据列数, ecLevel 纠错等级0..8
// 返回: int 左行指示符, int 右行指示符
func pdf417RowIndicators(r, rows, cols, ecLevel int) (int, int) {
	y := r / 3
	a := (rows - 1) / 3
	b := ecLevel*3 + (rows-1)%3
	c := cols - 1
	switch r % 3 {
	case 0:
		return 30*y + a, 30*y + c
	case 1:
		return 30*y + b, 30*y + a
	default:
		return 30*y + c, 30*y + b
	}
}

// encodePDF417 按ISO/IEC15438生成PDF417完整模块布尔矩阵
// 入参: content 编码文本, errorLevel 纠错等级0..8或空串自动, aspect 目标宽高比
// 返回: [][]bool 模块矩阵, int 数据列数, int 行数, int 实际纠错等级, error 容量或参数错误
func encodePDF417(content, errorLevel string, aspect float64) ([][]bool, int, int, int, error) {
	if len(content) > pdf417MaxContentLen {
		return nil, 0, 0, 0, fmt.Errorf("PDF417 content length %d exceeds maximum limit %d", len(content), pdf417MaxContentLen)
	}
	ecLevel, explicit, err := pdf417ParseErrorLevel(errorLevel)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	rawData := pdf417EncodeData([]byte(content))
	if !explicit {
		dataCount := 1 + len(rawData)
		switch {
		case dataCount <= 40:
			ecLevel = 2
		case dataCount <= 160:
			ecLevel = 3
		case dataCount <= 320:
			ecLevel = 4
		default:
			ecLevel = 5
		}
	}
	ecCount := 1 << (ecLevel + 1)
	minTotal := 1 + len(rawData) + ecCount
	if minTotal > 928 {
		return nil, 0, 0, 0, fmt.Errorf("PDF417 content requires %d codewords, exceeding limit 928", minTotal)
	}
	cols, rows, err := pdf417ChooseLayout(minTotal, aspect)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	totalSlots := rows * cols
	dataLen := totalSlots - ecCount
	dataCW := make([]int, 0, dataLen)
	dataCW = append(dataCW, dataLen)
	dataCW = append(dataCW, rawData...)
	for len(dataCW) < dataLen {
		dataCW = append(dataCW, pdf417LatchText)
	}
	ecCW := pdf417RSCompute(dataCW, ecLevel)
	allCW := make([]int, 0, totalSlots)
	allCW = append(allCW, dataCW...)
	allCW = append(allCW, ecCW...)
	rowWidth := 17*cols + 69
	matrix := make([][]bool, rows)
	writeBits := func(row []bool, pos int, pat uint32, width int) int {
		for i := width - 1; i >= 0; i-- {
			row[pos] = (pat>>i)&1 != 0
			pos++
		}
		return pos
	}
	for r := 0; r < rows; r++ {
		row := make([]bool, rowWidth)
		cluster := r % 3
		leftInd, rightInd := pdf417RowIndicators(r, rows, cols, ecLevel)
		pos := writeBits(row, 0, pdf417StartPattern, 17)
		pos = writeBits(row, pos, pdf417Codewords[cluster][leftInd], 17)
		for c := 0; c < cols; c++ {
			cw := allCW[r*cols+c]
			pos = writeBits(row, pos, pdf417Codewords[cluster][cw], 17)
		}
		pos = writeBits(row, pos, pdf417Codewords[cluster][rightInd], 17)
		writeBits(row, pos, pdf417StopPattern, 18)
		matrix[r] = row
	}
	return matrix, cols, rows, ecLevel, nil
}

// appendBits 按高位在前顺序向比特缓冲追加指定位数
// 入参: val 无符号整数值, count 追加位数
func (b *qrBitBuffer) appendBits(val uint32, count int) {
	for i := count - 1; i >= 0; i-- {
		if b.bitLen%8 == 0 {
			b.bits = append(b.bits, 0)
		}
		if (val>>i)&1 != 0 {
			b.bits[b.bitLen>>3] |= 1 << (7 - (b.bitLen & 7))
		}
		b.bitLen++
	}
}
