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

package font

import (
	"bytes"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// 字体匹配按精确、部分和模糊匹配排列，零值表示未匹配
const (
	MatchNone = iota
	MatchExact
	MatchPartial
	MatchFuzzy
	patternMatcherCacheLimit = 4096
)

// matchRules、exactRuleIndex、knownStyleSuffixes与patternMatcherCache维护字体匹配规则与无锁匹配器缓存
var (
	matchRules = normalizeMatchRules([]matchRule{
		{
			Keys:            []string{"小标宋", "方正小标宋", "xiaobiaosong", "fzxiaobiaosong", "fzxbs"},
			Names:           []string{"小标宋体", "方正小标宋简体", "FZXiaoBiaoSong-B05", "FZXiaoBiaoSong-B05S"},
			Files:           []string{"FZXBSJW.TTF", "fzxbs*.ttf", "fzxbs*.otf", "fzxiaobiaosong*.ttf", "fzxiaobiaosong*.otf", "xiaobiaosong*.ttf", "xiaobiaosong*.otf"},
			FallbackFiles:   []string{"Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf", "SourceHanSerif*.otf", "SourceHanSerif*.ttc", "simsun*.ttc", "simsun*.ttf"},
			System:          "FZXiaoBiaoSong-B05S",
			NoSyntheticBold: true,
		},
		{
			Keys:          []string{"宋体", "新宋体", "simsun", "nsimsun", "simsunextb", "song", "songti", "stsong", "书宋", "方正书宋", "fzss", "fzshusong"},
			Names:         []string{"宋体", "新宋体", "SimSun", "NSimSun", "SongTi", "STSong", "方正书宋简体", "FZShuSong-Z01", "FZShuSong-Z01S"},
			Files:         []string{"simsun.ttc", "simsun.ttf", "simsun*.ttc", "simsun*.ttf", "nsimsun.ttf", "nsimsun*.ttf", "nsimsun*.ttc", "STSONG.TTF", "FZSSJW.TTF", "fzss*.ttf", "fzss*.otf", "songti*.ttc", "songti*.ttf"},
			FallbackFiles: []string{"Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf", "SourceHanSerif*.otf", "SourceHanSerif*.ttc", "ARPLUMing*.ttc", "uming*.ttc", "wqy-zenhei*.ttc", "Noto Sans CJK SC", "NotoSansCJK*.ttc"},
			System:        "SimSun",
		},
		{
			Keys:          []string{"黑体", "hei", "simhei", "heiti", "sthei", "方正黑体", "fzht", "fzhei"},
			Names:         []string{"黑体", "SimHei", "HeiTi", "STHeiti", "方正黑体简体", "FZHei-B01", "FZHei-B01S"},
			Files:         []string{"simhei.ttf", "simhei*.ttf", "simhei*.ttc", "STXIHEI.TTF", "stheiti*.ttc", "FZHT_GB18030.TTF", "FZHTJW.TTF", "fzht*.ttf", "fzht*.otf"},
			FallbackFiles: []string{"Noto Sans CJK SC", "NotoSansCJK*.ttc", "NotoSansCJK*.otf", "SourceHanSans*.otf", "SourceHanSans*.ttc", "wqy-zenhei*.ttc", "wqy-zenhei*.ttf", "wqy-microhei*.ttc"},
			System:        "SimHei",
		},
		{
			Keys:          []string{"楷体_GB2312", "KaiTi_GB2312", "kaitigb2312", "楷体gb2312"},
			Names:         []string{"楷体_GB2312", "KaiTi_GB2312"},
			Files:         []string{"simkai_gb2312*.ttf", "kaiti_gb2312*.ttf", "kaitigb2312*.ttf", "楷体_GB2312*.ttf", "楷体_GB2312*.otf"},
			FallbackFiles: []string{"simkai.ttf", "simkai*.ttf", "kaiti*.ttf", "STKAITI.TTF", "ARPLUKai*.ttc", "Noto Serif CJK SC", "NotoSerifCJK*.ttc"},
			System:        "KaiTi_GB2312",
		},
		{
			Keys:          []string{"楷体", "kai", "kaiti", "simkai", "stkaiti", "华文楷体", "方正楷体", "fzkt", "fzkai"},
			Names:         []string{"楷体", "KaiTi", "SimKai", "STKaiti", "华文楷体", "方正楷体简体", "FZKai-Z03", "FZKai-Z03S"},
			Files:         []string{"simkai.ttf", "simkai*.ttf", "kaiti.ttf", "kaiti*.ttf", "STKAITI.TTF", "FZKTJ.TTF", "FZKTJW.TTF", "fzkai*.ttf", "fzkai*.otf", "fzkt*.ttf", "fzkt*.otf"},
			FallbackFiles: []string{"ARPLUKai*.ttc", "ukai*.ttc", "Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf", "wqy-zenhei*.ttc"},
			System:        "KaiTi",
		},
		{
			Keys:          []string{"仿宋_GB2312", "FangSong_GB2312", "fangsonggb2312", "仿宋gb2312"},
			Names:         []string{"仿宋_GB2312", "FangSong_GB2312"},
			Files:         []string{"simfang_gb2312*.ttf", "fangsong_gb2312*.ttf", "fangsonggb2312*.ttf", "仿宋_GB2312*.ttf", "仿宋_GB2312*.otf"},
			FallbackFiles: []string{"simfang.ttf", "simfang*.ttf", "fangsong*.ttf", "STFANGSO.TTF", "Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf"},
			System:        "FangSong_GB2312",
		},
		{
			Keys:          []string{"仿宋", "fang", "fangsong", "simfang", "stfangsong", "华文仿宋", "方正仿宋", "fzfs", "fzfangsong"},
			Names:         []string{"仿宋", "FangSong", "SimFang", "STFangsong", "华文仿宋", "方正仿宋简体", "FZFangSong-Z02", "FZFangSong-Z02S"},
			Files:         []string{"simfang.ttf", "simfang*.ttf", "fangsong.ttf", "fangsong*.ttf", "STFANGSO.TTF", "FZFSJ.TTF", "FZFSJW.TTF", "fzfs*.ttf", "fzfs*.otf"},
			FallbackFiles: []string{"Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf", "SourceHanSerif*.otf", "wqy-zenhei*.ttc"},
			System:        "FangSong",
		},
		{
			Keys:          []string{"华文中宋", "stzhongsong", "zhongsong"},
			Names:         []string{"华文中宋", "STZhongsong"},
			Files:         []string{"STZHONGS.TTF", "stzhongsong*.ttf", "stzhongsong*.otf"},
			FallbackFiles: []string{"simsun.ttc", "simsun*.ttc", "STSONG.TTF", "Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf"},
			System:        "STZhongsong",
		},
		{
			Keys:          []string{"华文宋体", "stsong"},
			Names:         []string{"华文宋体", "STSong"},
			Files:         []string{"STSONG.TTF", "stsong*.ttf", "stsong*.otf"},
			FallbackFiles: []string{"simsun.ttc", "simsun*.ttc", "Noto Serif CJK SC", "NotoSerifCJK*.ttc", "NotoSerifCJK*.otf"},
			System:        "STSong",
		},
		{
			Keys:          []string{"华文细黑", "stxihei"},
			Names:         []string{"华文细黑", "STXihei"},
			Files:         []string{"STXIHEI.TTF", "stxihei*.ttf", "stxihei*.otf"},
			FallbackFiles: []string{"simhei.ttf", "msyh.ttc", "Noto Sans CJK SC", "NotoSansCJK*.ttc", "NotoSansCJK*.otf"},
			System:        "STXihei",
		},
		{
			Keys:          []string{"华文行楷", "stxingkai"},
			Names:         []string{"华文行楷", "STXingkai"},
			Files:         []string{"STXINGKA.TTF", "stxingkai*.ttf", "stxingkai*.otf"},
			FallbackFiles: []string{"simkai.ttf", "STKAITI.TTF", "Noto Serif CJK SC", "NotoSerifCJK*.ttc"},
			System:        "STXingkai",
		},
		{
			Keys:          []string{"华文新魏", "stxinwei"},
			Names:         []string{"华文新魏", "STXinwei"},
			Files:         []string{"STXINWEI.TTF", "stxinwei*.ttf", "stxinwei*.otf"},
			FallbackFiles: []string{"STZHONGS.TTF", "simsun.ttc", "Noto Serif CJK SC", "NotoSerifCJK*.ttc"},
			System:        "STXinwei",
		},
		{
			Keys:          []string{"华文隶书", "stliti", "隶书", "lisu", "simli"},
			Names:         []string{"华文隶书", "STLiti", "隶书", "LiSu", "SimLi"},
			Files:         []string{"STLITI.TTF", "SIMLI.TTF", "stliti*.ttf", "simli*.ttf", "lisu*.ttf"},
			FallbackFiles: []string{"simkai.ttf", "Noto Serif CJK SC", "NotoSerifCJK*.ttc"},
			System:        "LiSu",
		},
		{
			Keys:          []string{"华文彩云", "stcaiyun"},
			Names:         []string{"华文彩云", "STCaiyun"},
			Files:         []string{"STCAIYUN.TTF", "stcaiyun*.ttf", "stcaiyun*.otf"},
			FallbackFiles: []string{"simhei.ttf", "Noto Sans CJK SC", "NotoSansCJK*.ttc"},
			System:        "STCaiyun",
		},
		{
			Keys:          []string{"华文琥珀", "sthupo"},
			Names:         []string{"华文琥珀", "STHupo"},
			Files:         []string{"STHUPO.TTF", "sthupo*.ttf", "sthupo*.otf"},
			FallbackFiles: []string{"simhei.ttf", "Noto Sans CJK SC", "NotoSansCJK*.ttc"},
			System:        "STHupo",
		},
		{
			Keys:          []string{"幼圆", "youyuan", "simyou"},
			Names:         []string{"幼圆", "YouYuan", "SimYou"},
			Files:         []string{"SIMYOU.TTF", "simyou*.ttf", "youyuan*.ttf"},
			FallbackFiles: []string{"msyh.ttc", "simhei.ttf", "Noto Sans CJK SC", "NotoSansCJK*.ttc"},
			System:        "YouYuan",
		},
		{
			Keys:          []string{"等线", "dengxian", "deng"},
			Names:         []string{"等线", "DengXian", "等线 Light", "DengXian Light"},
			Files:         []string{"Deng.ttf", "Dengb.ttf", "Dengl.ttf", "deng*.ttf", "dengxian*.ttf"},
			FallbackFiles: []string{"msyh.ttc", "msyh*.ttc", "Noto Sans CJK SC", "NotoSansCJK*.ttc", "NotoSansCJK*.otf", "simhei.ttf"},
			System:        "DengXian",
		},
		{
			Keys:          []string{"微软雅黑", "microsoftyahei", "yahei", "msyh"},
			Names:         []string{"微软雅黑", "Microsoft YaHei", "YaHei", "MSYH"},
			Files:         []string{"msyh.ttc", "msyh.ttf", "msyh*.ttc", "msyh*.ttf"},
			FallbackFiles: []string{"Noto Sans CJK SC", "NotoSansCJK*.ttc", "NotoSansCJK*.otf", "SourceHanSans*.otf", "wqy-zenhei*.ttc", "wqy-microhei*.ttc"},
			System:        "Microsoft YaHei",
		},
		{
			Keys:          []string{"calibri"},
			Names:         []string{"Calibri", "Calibri Light"},
			Files:         []string{"calibri.ttf", "calibrib.ttf", "calibrii.ttf", "calibriz.ttf", "calibril.ttf", "calibrili.ttf", "calibri*.ttf"},
			FallbackFiles: []string{"Carlito*.ttf", "LiberationSans*.ttf", "DejaVuSans*.ttf", "arial*.ttf"},
			System:        "Calibri",
		},
		{
			Keys:          []string{"cambria"},
			Names:         []string{"Cambria", "Cambria Math"},
			Files:         []string{"cambria.ttc", "cambriab.ttf", "cambriai.ttf", "cambriaz.ttf", "cambria*.ttc", "cambria*.ttf"},
			FallbackFiles: []string{"Caladea*.ttf", "LiberationSerif*.ttf", "DejaVuSerif*.ttf", "times*.ttf"},
			System:        "Cambria",
		},
		{
			Keys:          []string{"consolas"},
			Names:         []string{"Consolas"},
			Files:         []string{"consola.ttf", "consolab.ttf", "consolai.ttf", "consolaz.ttf", "consola*.ttf"},
			FallbackFiles: []string{"LiberationMono*.ttf", "DejaVuSansMono*.ttf", "cour*.ttf"},
			System:        "Consolas",
		},
		{
			Keys:          []string{"tahoma"},
			Names:         []string{"Tahoma"},
			Files:         []string{"tahoma.ttf", "tahomabd.ttf", "tahoma*.ttf"},
			FallbackFiles: []string{"LiberationSans*.ttf", "DejaVuSans*.ttf", "arial*.ttf"},
			System:        "Tahoma",
		},
		{
			Keys:          []string{"verdana"},
			Names:         []string{"Verdana"},
			Files:         []string{"verdana.ttf", "verdanab.ttf", "verdanai.ttf", "verdanaz.ttf", "verdana*.ttf"},
			FallbackFiles: []string{"DejaVuSans*.ttf", "LiberationSans*.ttf", "arial*.ttf"},
			System:        "Verdana",
		},
		{
			Keys:          []string{"georgia"},
			Names:         []string{"Georgia"},
			Files:         []string{"georgia.ttf", "georgiab.ttf", "georgiai.ttf", "georgiaz.ttf", "georgia*.ttf"},
			FallbackFiles: []string{"LiberationSerif*.ttf", "DejaVuSerif*.ttf", "times*.ttf"},
			System:        "Georgia",
		},
		{
			Keys:          []string{"trebuchetms", "trebuchet"},
			Names:         []string{"Trebuchet MS", "TrebuchetMS"},
			Files:         []string{"trebuc.ttf", "trebucbd.ttf", "trebucit.ttf", "trebucbi.ttf", "trebuc*.ttf"},
			FallbackFiles: []string{"LiberationSans*.ttf", "DejaVuSans*.ttf", "arial*.ttf"},
			System:        "Trebuchet MS",
		},
		{
			Keys:          []string{"notosanscjk", "notosanscjksc", "notosanscjktc", "notosanscjkjp", "notosanscjkkr", "sourcehansans", "sourcehansanssc", "sourcehansanscn", "思源黑体"},
			Names:         []string{"Noto Sans CJK SC", "Noto Sans CJK", "Source Han Sans SC", "Source Han Sans CN", "思源黑体"},
			Files:         []string{"NotoSansCJK*.ttc", "NotoSansCJK*.otf", "NotoSansSC*.otf", "NotoSansSC*.ttf", "SourceHanSans*.otf", "SourceHanSans*.ttc"},
			FallbackFiles: []string{"wqy-zenhei*.ttc", "wqy-microhei*.ttc", "msyh*.ttc", "simhei*.ttf"},
			System:        "Noto Sans CJK SC",
		},
		{
			Keys:          []string{"notoserifcjk", "notoserifcjksc", "notoserifcjktc", "sourcehanserif", "sourcehanserifsc", "sourcehanserifcn", "思源宋体"},
			Names:         []string{"Noto Serif CJK SC", "Noto Serif CJK", "Source Han Serif SC", "Source Han Serif CN", "思源宋体"},
			Files:         []string{"NotoSerifCJK*.ttc", "NotoSerifCJK*.otf", "NotoSerifSC*.otf", "NotoSerifSC*.ttf", "SourceHanSerif*.otf", "SourceHanSerif*.ttc"},
			FallbackFiles: []string{"simsun*.ttc", "simsun*.ttf", "ARPLUMing*.ttc", "uming*.ttc"},
			System:        "Noto Serif CJK SC",
		},
		{
			Keys:          []string{"wenquanyizenhei", "wqyzenhei", "文泉驿正黑", "wenquanyimicrohei", "wqymicrohei", "文泉驿微米黑"},
			Names:         []string{"WenQuanYi Zen Hei", "文泉驿正黑", "WenQuanYi Micro Hei", "文泉驿微米黑"},
			Files:         []string{"wqy-zenhei*.ttc", "wqy-zenhei*.ttf", "wqy-microhei*.ttc", "wqy-microhei*.ttf"},
			FallbackFiles: []string{"NotoSansCJK*.ttc", "NotoSansCJK*.otf", "simhei*.ttf"},
			System:        "WenQuanYi Zen Hei",
		},
		{
			Keys:          []string{"arialblack"},
			Names:         []string{"Arial Black", "ArialBlack"},
			Files:         []string{"ariblk.ttf", "arial black*.ttf", "arialblack*.ttf"},
			FallbackFiles: []string{"LiberationSans-Bold*.ttf", "DejaVuSans-Bold*.ttf", "NotoSans-Bold*.ttf"},
			System:        "Arial Black",
		},
		{
			Keys:          []string{"arial"},
			Names:         []string{"Arial"},
			Files:         []string{"arial.ttf", "arial*.ttf"},
			FallbackFiles: []string{"LiberationSans*.ttf", "LiberationSans*.otf", "DejaVuSans*.ttf", "NotoSans-*.ttf", "NimbusSans*.otf"},
			System:        "Arial",
		},
		{
			Keys:          []string{"helvetica", "helveticaneue"},
			Names:         []string{"Helvetica", "Arial"},
			Files:         []string{"helvetica*.ttf", "helvetica*.otf", "helvetica*.ttc", "arial.ttf", "arial*.ttf"},
			FallbackFiles: []string{"LiberationSans*.ttf", "LiberationSans*.otf", "NimbusSans*.otf", "DejaVuSans*.ttf", "NotoSans-*.ttf", "FreeSans*.ttf"},
			System:        "Arial",
		},
		{
			Keys:          []string{"couriernew", "courier"},
			Names:         []string{"Courier New", "CourierNew", "Courier"},
			Files:         []string{"cour.ttf", "cour*.ttf", "courier new*.ttf", "courier*.ttf", "courier*.ttc"},
			FallbackFiles: []string{"LiberationMono*.ttf", "LiberationMono*.otf", "DejaVuSansMono*.ttf", "NimbusMono*.otf", "NotoSansMono*.ttf", "FreeMono*.ttf"},
			System:        "Courier New",
		},
		{
			Keys:          []string{"segoeui"},
			Names:         []string{"Segoe UI", "SegoeUI"},
			Files:         []string{"segoeui.ttf", "segoe*.ttf"},
			FallbackFiles: []string{"LiberationSans*.ttf", "DejaVuSans*.ttf", "NotoSans-*.ttf"},
			System:        "Segoe UI",
		},
		{
			Keys:          []string{"timesnewroman", "times", "timesroman"},
			Names:         []string{"Times New Roman", "TimesNewRoman"},
			Files:         []string{"times.ttf", "times*.ttf", "times*.ttc", "times new roman*.ttf"},
			FallbackFiles: []string{"LiberationSerif*.ttf", "LiberationSerif*.otf", "NimbusRoman*.otf", "DejaVuSerif*.ttf", "NotoSerif-*.ttf", "FreeSerif*.ttf"},
			System:        "Times New Roman",
		},
		{
			Keys:   []string{"liberationsans"},
			Names:  []string{"Liberation Sans"},
			Files:  []string{"LiberationSans*.ttf", "LiberationSans*.otf"},
			System: "Liberation Sans",
		},
		{
			Keys:   []string{"liberationserif"},
			Names:  []string{"Liberation Serif"},
			Files:  []string{"LiberationSerif*.ttf", "LiberationSerif*.otf"},
			System: "Liberation Serif",
		},
		{
			Keys:   []string{"liberationmono"},
			Names:  []string{"Liberation Mono"},
			Files:  []string{"LiberationMono*.ttf", "LiberationMono*.otf"},
			System: "Liberation Mono",
		},
		{
			Keys:   []string{"dejavusansmono"},
			Names:  []string{"DejaVu Sans Mono"},
			Files:  []string{"DejaVuSansMono*.ttf", "DejaVuSansMono*.otf"},
			System: "DejaVu Sans Mono",
		},
		{
			Keys:   []string{"dejavusans"},
			Names:  []string{"DejaVu Sans"},
			Files:  []string{"DejaVuSans*.ttf", "DejaVuSans*.otf"},
			System: "DejaVu Sans",
		},
		{
			Keys:   []string{"dejavuserif"},
			Names:  []string{"DejaVu Serif"},
			Files:  []string{"DejaVuSerif*.ttf", "DejaVuSerif*.otf"},
			System: "DejaVu Serif",
		},
	})
	exactRuleIndex     = buildExactRuleIndex(matchRules)
	knownStyleSuffixes = [...]string{
		"r", "regular", "normal", "roman", "常规",
		"b", "bd", "bold",
		"i", "it", "italic", "oblique", "slanted",
		"bi", "bolditalic", "boldoblique", "boldslanted",
		"italicbold", "obliquebold", "slantedbold",
	}
	patternMatcherCache      sync.Map
	patternMatcherCacheCount atomic.Int64
)

// candidateFace 共享同一字体文件字面的规范化内部名称及首字节位图
type candidateFace struct {
	names      []string
	firstBytes [4]uint64
}

// FileCandidate 字体文件候选
type FileCandidate struct {
	Name       string
	Face       int
	base       string
	lowerBase  string
	filename   string
	normalized string
	face       *candidateFace
	fold       string
	normMask   uint64
	fileMask   uint64
}

// FileMatch 字体文件匹配结果
type FileMatch struct {
	Name      string
	Face      int
	Priority  int
	Rank      int
	styleRank int
	sortName  string
}

// FileIndex 保存字体文件候选及按规范化名称、文件名与前缀双字节建立的只读倒排索引
type FileIndex struct {
	candidates    []FileCandidate
	byName        map[string][]int
	byLowerBase   map[string][]int
	byPrefix      map[string][]int
	byLowerPrefix map[string][]int
	byBigram      map[uint16][]int
	faceSlots     []int
	faceCount     int
}

// matchRule 字体匹配规则
type matchRule struct {
	Keys            []string
	Names           []string
	normNames       []string
	Files           []string
	FallbackFiles   []string
	System          string
	NoSyntheticBold bool
}

// patternSpec 记录文件匹配模式及优先级层级
type patternSpec struct {
	pattern string
	tier    int
}

// patternMatcher 字体文件匹配器
type patternMatcher struct {
	pattern      string
	lowerPattern string
	stem         string
	aliases      []string
	priority     int
	tier         int
	stemFirst    [4]uint64
	stemMask     uint64
	aliasMasks   []uint64
	simpleGlob   bool
	globPrefix   string
	globSuffix   string
	lowerPrefix  string
	lowerSuffix  string
}

// fileKey 字体文件与集合索引的去重键
type fileKey struct {
	Name string
	Face int
}

// NormalizeName 规范化字体名称
// 入参: name 字体名称
// 返回: string 规范化后的字体名称
func NormalizeName(name string) string {
	if name == "" {
		return ""
	}
	ascii := true
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return normalizeASCIIFontName(name)
	}
	return normalizeUnicodeFontName(name)
}

// normalizeUnicodeFontName 无genericReplacer零或单分配规范化含非ASCII字符的字体名称
// 入参: name 含非ASCII字符的字体名称
// 返回: string 规范化后的字体名称
func normalizeUnicodeFontName(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return "."
	}
	lastSep := -1
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' || s[i] == '\\' {
			lastSep = i
			break
		}
	}
	if lastSep == len(s)-1 {
		for len(s) > 0 && (s[len(s)-1] == '/' || s[len(s)-1] == '\\') {
			s = s[:len(s)-1]
		}
		if len(s) == 0 {
			return "/"
		}
		lastSep = -1
		for i := len(s) - 1; i >= 0; i-- {
			if s[i] == '/' || s[i] == '\\' {
				lastSep = i
				break
			}
		}
	}
	if lastSep >= 0 {
		s = s[lastSep+1:]
	}
	if IsFontFileName(s) {
		s = s[:len(s)-4]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	clean := true
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if (b >= 'A' && b <= 'Z') || b == ' ' || b == '-' || b == '_' || b == ',' || b == '(' || b == ')' {
				clean = false
				break
			}
			i++
			continue
		}
		if b >= 0xE4 && b <= 0xE9 && i+2 < len(s) && s[i+1]&0xC0 == 0x80 && s[i+2]&0xC0 == 0x80 {
			i += 3
			continue
		}
		if b == 0xEF && i+2 < len(s) && s[i+1] == 0xBC && (s[i+2] == 0x88 || s[i+2] == 0x89) {
			clean = false
			break
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if unicode.ToLower(r) != r {
			clean = false
			break
		}
		i += sz
	}
	if clean {
		return s
	}
	var stackBuf [128]byte
	var dst []byte
	if len(s) <= len(stackBuf) {
		dst = stackBuf[:0]
	} else {
		dst = make([]byte, 0, len(s))
	}
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b == ' ' || b == '-' || b == '_' || b == ',' || b == '(' || b == ')' {
				i++
				continue
			}
			dst = append(dst, asciiLower(b))
			i++
			continue
		}
		if b >= 0xE4 && b <= 0xE9 && i+2 < len(s) && s[i+1]&0xC0 == 0x80 && s[i+2]&0xC0 == 0x80 {
			dst = append(dst, s[i], s[i+1], s[i+2])
			i += 3
			continue
		}
		if b == 0xEF && i+2 < len(s) && s[i+1] == 0xBC && (s[i+2] == 0x88 || s[i+2] == 0x89) {
			i += 3
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		lr := unicode.ToLower(r)
		if lr == r {
			dst = append(dst, s[i:i+sz]...)
		} else {
			dst = utf8.AppendRune(dst, lr)
		}
		i += sz
	}
	return string(dst)
}

// SplitNameStyle 从字体名称提取基础家族名称与粗斜体样式，兼容逗号分隔与Oblique/Slanted命名
// 入参: name 字体名称
// 返回: string 去除尾部样式词的基础名称, bool 是否粗体, bool 是否斜体
func SplitNameStyle(name string) (string, bool, bool) {
	base := strings.TrimSpace(name)
	if base == "" {
		return "", false, false
	}
	var bold, italic bool
	for {
		next, tokenBold, tokenItalic, ok := trimSeparatedStyleToken(base)
		if !ok {
			next, tokenBold, tokenItalic, ok = trimCompactStyleSuffix(base)
		}
		if !ok {
			break
		}
		base = next
		bold = bold || tokenBold
		italic = italic || tokenItalic
	}
	return base, bold, italic
}

// IsFontFileName 判断是否为字体文件名
// 入参: name 文件名
// 返回: bool 是否为字体文件
func IsFontFileName(name string) bool {
	n := len(name)
	if n < 4 || name[n-4] != '.' {
		return false
	}
	c1 := asciiLower(name[n-3])
	c2 := asciiLower(name[n-2])
	c3 := asciiLower(name[n-1])
	return (c1 == 't' || c1 == 'o') && c2 == 't' && (c3 == 'f' || c3 == 'c')
}

// ExactCandidateNames 获取精确字体候选名称
// 入参: names 字体名称列表
// 返回: []string 精确字体候选名称
func ExactCandidateNames(names ...string) []string {
	return candidateNamesByLevel(MatchExact, names...)
}

// SystemNames 获取系统字体名称
// 入参: names 字体名称列表
// 返回: []string 系统字体名称
func SystemNames(names ...string) []string {
	var result []string
	seen := make(map[string]bool)
	for _, name := range names {
		for _, item := range candidateNamesByLevel(MatchPartial, name) {
			result = appendFontName(result, seen, item)
		}
	}
	return result
}

// DefaultSystemNames 获取默认系统字体名称
// 返回: []string 默认系统字体名称
func DefaultSystemNames() []string {
	return []string{
		"SimSun", "Microsoft YaHei", "SimHei", "KaiTi", "FangSong",
		"Noto Sans CJK SC", "Source Han Sans SC", "WenQuanYi Zen Hei",
		"Arial", "Segoe UI", "Times New Roman", "Liberation Sans", "DejaVu Sans",
	}
}

// NoSyntheticBold 判断字体是否禁用合成粗体
// 入参: names 字体名称列表
// 返回: bool 是否禁用合成粗体
func NoSyntheticBold(names ...string) bool {
	for _, name := range names {
		name = NormalizeName(name)
		for _, rule := range matchRules {
			if !rule.NoSyntheticBold {
				continue
			}
			level := ruleMatchLevel(rule, name)
			if level >= MatchExact && level <= MatchPartial {
				return true
			}
		}
	}
	return false
}

// AppendFileNames 建立各字体的内部名称与文件别名匹配候选
// 入参: candidates 字体候选, index 文件候选索引, faces 各字体内部名称
// 返回: []FileCandidate 字体候选列表
func AppendFileNames(candidates []FileCandidate, index int, faces [][]string) []FileCandidate {
	file := candidates[index]
	replaced := false
	for faceIdx, names := range faces {
		file.Face = faceIdx
		cf := newCandidateFace(names)
		file.face = cf
		for _, name := range cf.names {
			file.normalized = name
			file.normMask = strCharMask(name)
			if !replaced {
				candidates[index] = file
				replaced = true
			} else {
				candidates = append(candidates, file)
			}
		}
	}
	return candidates
}

// CollectionIndex 按内部名称与样式选择集合项，未匹配时保留首项
// 入参: data 集合数据, names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: int 零起始字体索引
func CollectionIndex(data []byte, names []string, bold, italic bool) int {
	return NameIndex(FileNames(bytes.NewReader(data)), names, bold, italic)
}

// NameIndex 按名称与样式选择字体索引，未匹配时保留首项
// 入参: faces 各字体名称, names 目标名称, bold 是否粗体, italic 是否斜体
// 返回: int 零起始字体索引
func NameIndex(faces [][]string, names []string, bold, italic bool) int {
	candidates := AppendFileNames([]FileCandidate{{}}, 0, faces)
	if matches := FileMatches(candidates, names, bold, italic); len(matches) > 0 {
		return matches[0].Face
	}
	return 0
}

// BuildFileIndex 为字体文件候选构建规范化名称、文件名、前缀与双字节倒排索引，候选列表后续不得修改
// 入参: candidates 字体文件候选列表
// 返回: *FileIndex 字体文件倒排索引
func BuildFileIndex(candidates []FileCandidate) *FileIndex {
	byName := make(map[string][]int, len(candidates))
	byLowerBase := make(map[string][]int, len(candidates))
	byPrefix := make(map[string][]int, len(candidates))
	byLowerPrefix := make(map[string][]int, len(candidates))
	byBigram := make(map[uint16][]int, min(len(candidates)*4, 4096))
	faceSlots := make([]int, len(candidates))
	faceIDs := make(map[*candidateFace]int, len(candidates))
	faceCount := 0
	addBigrams := func(s string, pos int) {
		for k := 0; k+1 < len(s); k++ {
			bg := uint16(s[k])<<8 | uint16(s[k+1])
			list := byBigram[bg]
			if len(list) == 0 || list[len(list)-1] != pos {
				byBigram[bg] = append(list, pos)
			}
		}
	}
	for i := range candidates {
		file := &candidates[i]
		if file.face != nil {
			slot, ok := faceIDs[file.face]
			if !ok {
				slot = faceCount
				faceCount++
				faceIDs[file.face] = slot
			}
			faceSlots[i] = slot
		} else {
			faceSlots[i] = -1
		}
		if file.normalized != "" {
			byName[file.normalized] = append(byName[file.normalized], i)
			if len(file.normalized) >= 2 {
				prefix := file.normalized[:2]
				byPrefix[prefix] = append(byPrefix[prefix], i)
				addBigrams(file.normalized, i)
			}
		}
		if file.filename != "" && file.filename != file.normalized {
			byName[file.filename] = append(byName[file.filename], i)
			if len(file.filename) >= 2 {
				prefix := file.filename[:2]
				if len(file.normalized) < 2 || file.normalized[:2] != prefix {
					byPrefix[prefix] = append(byPrefix[prefix], i)
				}
				addBigrams(file.filename, i)
			}
		}
		if file.lowerBase != "" {
			byLowerBase[file.lowerBase] = append(byLowerBase[file.lowerBase], i)
			if len(file.lowerBase) >= 2 {
				lp := file.lowerBase[:2]
				byLowerPrefix[lp] = append(byLowerPrefix[lp], i)
			}
		}
	}
	return &FileIndex{
		candidates:    candidates,
		byName:        byName,
		byLowerBase:   byLowerBase,
		byPrefix:      byPrefix,
		byLowerPrefix: byLowerPrefix,
		byBigram:      byBigram,
		faceSlots:     faceSlots,
		faceCount:     faceCount,
	}
}

// FileMatches 匹配字体文件候选
// 入参: candidates 字体候选, names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 按优先级排列的字体匹配
func FileMatches(candidates []FileCandidate, names []string, bold, italic bool) []FileMatch {
	if len(candidates) == 0 {
		return nil
	}
	if len(names) == 0 && len(candidates) >= 16 {
		return BuildFileIndex(candidates).Matches(nil, bold, italic)
	}
	return matchFileCandidates(candidates, nil, names, bold, italic)
}

// FileCandidates 筛选字体文件候选
// 入参: names 文件名列表, base 文件名提取函数
// 返回: []FileCandidate 字体文件候选列表
func FileCandidates(names []string, base func(string) string) []FileCandidate {
	files := make([]FileCandidate, 0, len(names))
	for _, name := range names {
		if IsFontFileName(name) {
			baseName := base(name)
			normalized := NormalizeName(baseName)
			mask := strCharMask(normalized)
			files = append(files, FileCandidate{
				Name:       name,
				base:       baseName,
				lowerBase:  strings.ToLower(baseName),
				filename:   normalized,
				normalized: normalized,
				fold:       strings.ToLower(name),
				normMask:   mask,
				fileMask:   mask,
			})
		}
	}
	return files
}

// FileMatchNames 获取字体文件匹配名称
// 入参: matches 匹配结果
// 返回: []string 字体文件列表
func FileMatchNames(matches []FileMatch) []string {
	names := make([]string, 0, len(matches))
	seen := make(map[string]bool, len(matches))
	for _, match := range matches {
		key := strings.ToLower(match.Name)
		if !seen[key] {
			seen[key] = true
			names = append(names, match.Name)
		}
	}
	return names
}

// asciiLower 将ASCII大写字母转为小写
// 入参: c ASCII字节
// 返回: byte 小写字节
func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// normalizeASCIIFontName 零额外中间分配地规范化纯ASCII字体名称
// 入参: name 纯ASCII字体名称
// 返回: string 规范化后的名称
func normalizeASCIIFontName(name string) string {
	start, end := 0, len(name)
	for start < end && (name[start] == ' ' || name[start] == '\t' || name[start] == '\n' || name[start] == '\r' || name[start] == '\v' || name[start] == '\f') {
		start++
	}
	for end > start && (name[end-1] == ' ' || name[end-1] == '\t' || name[end-1] == '\n' || name[end-1] == '\r' || name[end-1] == '\v' || name[end-1] == '\f') {
		end--
	}
	if start == end {
		return "."
	}
	s := name[start:end]
	lastSep := -1
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' || s[i] == '\\' {
			lastSep = i
			break
		}
	}
	if lastSep == len(s)-1 {
		for len(s) > 0 && (s[len(s)-1] == '/' || s[len(s)-1] == '\\') {
			s = s[:len(s)-1]
		}
		if len(s) == 0 {
			return "/"
		}
		lastSep = -1
		for i := len(s) - 1; i >= 0; i-- {
			if s[i] == '/' || s[i] == '\\' {
				lastSep = i
				break
			}
		}
	}
	if lastSep >= 0 {
		s = s[lastSep+1:]
	}
	if IsFontFileName(s) {
		s = s[:len(s)-4]
	}
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || c == ' ' || c == '-' || c == '_' || c == ',' || c == '(' || c == ')' || c == '\t' || c == '\n' || c == '\r' {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var stackBuf [64]byte
	var dst []byte
	if len(s) <= len(stackBuf) {
		dst = stackBuf[:0]
	} else {
		dst = make([]byte, 0, len(s))
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '-' || c == '_' || c == ',' || c == '(' || c == ')' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			continue
		}
		dst = append(dst, asciiLower(c))
	}
	return string(dst)
}

// setFirstByteBit 将非空字符串的首字节登记到256位掩码中
// 入参: mask 256位掩码指针, s 待登记字符串
func setFirstByteBit(mask *[4]uint64, s string) {
	if s == "" {
		return
	}
	b := s[0]
	mask[b>>6] |= 1 << (b & 63)
}

// masksOverlap 判断两个256位首字节掩码是否存在交集
// 入参: a 掩码A, b 掩码B
// 返回: bool 是否存在交集
func masksOverlap(a, b [4]uint64) bool {
	return (a[0]&b[0])|(a[1]&b[1])|(a[2]&b[2])|(a[3]&b[3]) != 0
}

// strCharMask 计算字符串所含字节的64位集合掩码，用于O(1)排除不可能的子串匹配
// 入参: s 目标字符串
// 返回: uint64 64位字节集合掩码
func strCharMask(s string) uint64 {
	var mask uint64
	for i := 0; i < len(s); i++ {
		mask |= 1 << (s[i] & 63)
	}
	return mask
}

// newCandidateFace 规范化、去重并构建同字面共享名称集合及首字节位图
// 入参: names 原始内部名称列表
// 返回: *candidateFace 共享字面名称集合
func newCandidateFace(names []string) *candidateFace {
	cf := &candidateFace{names: make([]string, 0, len(names))}
	for _, name := range names {
		norm := NormalizeName(name)
		if !slices.Contains(cf.names, norm) {
			cf.names = append(cf.names, norm)
			setFirstByteBit(&cf.firstBytes, norm)
		}
	}
	return cf
}

// appendFontName 追加字体名称
// 入参: names 字体名称列表, seen 去重映射, name 字体名称
// 返回: []string 字体名称列表
func appendFontName(names []string, seen map[string]bool, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return names
	}
	key := NormalizeName(name)
	if key == "" || seen[key] {
		return names
	}
	seen[key] = true
	return append(names, name)
}

// filePatternSpecs 获取带优先级层级的字体文件匹配模式列表
// 入参: names 字体名称列表, includeFallback 是否追加跨平台替代文件模式
// 返回: []patternSpec 字体文件匹配模式与层级
func filePatternSpecs(names []string, includeFallback bool) []patternSpec {
	names = expandPatternNames(names)
	var result []patternSpec
	var fallbacks []patternSpec
	seen := make(map[string]bool, len(names)*4)
	levels := matchLevels(names)
	addSpec := func(dst *[]patternSpec, pattern string, tier int) {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			return
		}
		key := strings.ToLower(pattern)
		if seen[key] {
			return
		}
		seen[key] = true
		*dst = append(*dst, patternSpec{pattern: pattern, tier: tier})
	}
	for level := MatchExact; level <= MatchFuzzy; level++ {
		for _, name := range candidateNamesAtLevel(level, names, levels) {
			addSpec(&result, name+"*", 0)
		}
		for i := range names {
			for j, rule := range matchRules {
				if levels[i*len(matchRules)+j] == level {
					for _, item := range rule.Files {
						addSpec(&result, item, 0)
					}
					if includeFallback {
						for _, item := range rule.FallbackFiles {
							addSpec(&fallbacks, item, 1)
						}
					}
				}
			}
		}
	}
	return append(result, fallbacks...)
}

// matchFileCandidates 执行字体文件候选匹配，提供倒排表时精确匹配走哈希索引并缓存同字面名称判定
// 入参: candidates 字体候选, index 可选倒排索引, names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 按优先级排列的字体匹配
func matchFileCandidates(candidates []FileCandidate, index *FileIndex, names []string, bold, italic bool) []FileMatch {
	return matchFileCandidatesWithFallback(candidates, index, names, bold, italic, false)
}

// matchFileCandidatesWithFallback 执行字体文件候选匹配，可按需启用跨平台替代文件模式
// 入参: candidates 字体候选, index 可选倒排索引, names 字体名称, bold 是否粗体, italic 是否斜体, includeFallback 是否允许跨平台替代文件匹配
// 返回: []FileMatch 按优先级排列的字体匹配
func matchFileCandidatesWithFallback(candidates []FileCandidate, index *FileIndex, names []string, bold, italic, includeFallback bool) []FileMatch {
	var byName map[string][]int
	var byLowerBase map[string][]int
	var byLowerPrefix map[string][]int
	var byBigram map[uint16][]int
	var faceSlots []int
	faceCount := 0
	if index != nil {
		byName = index.byName
		byLowerBase = index.byLowerBase
		byLowerPrefix = index.byLowerPrefix
		byBigram = index.byBigram
		faceSlots = index.faceSlots
		faceCount = index.faceCount
	}
	matches := make([]FileMatch, 0, min(len(candidates), 32))
	seen := make(map[fileKey]int, min(len(candidates), 32))
	if len(names) == 0 {
		for _, name := range DefaultSystemNames() {
			matches = append(matches, matchFileCandidatesWithFallback(candidates, index, []string{name}, bold, italic, includeFallback)...)
		}
		sort.SliceStable(matches, func(i, j int) bool {
			return matches[i].Rank < matches[j].Rank
		})
		unique := matches[:0]
		for _, match := range matches {
			key := fileKey{strings.ToLower(match.Name), match.Face}
			if _, ok := seen[key]; !ok {
				seen[key] = len(unique)
				unique = append(unique, match)
			}
		}
		return unique
	}
	wantBold, wantItalic := bold, italic
	for _, name := range names {
		if _, nameBold, nameItalic := SplitNameStyle(name); nameBold || nameItalic {
			wantBold = wantBold || nameBold
			wantItalic = wantItalic || nameItalic
		}
	}
	var hitBuf [16]int
	var faceCacheStack [256]uint8
	var faceCache []uint8
	if faceCount > 0 {
		if faceCount <= len(faceCacheStack) {
			faceCache = faceCacheStack[:faceCount]
		} else {
			faceCache = make([]uint8, faceCount)
		}
	}
	for i, name := range names {
		if name == "" {
			continue
		}
		basePriority := (i - len(names)) * 4
		base, _, _ := SplitNameStyle(name)
		origNorm := NormalizeName(name)
		matchExact := func(stem string, priority int) {
			if stem == "" {
				return
			}
			matcher := patternMatcher{stem: stem, stemMask: strCharMask(stem), priority: priority}
			setFirstByteBit(&matcher.stemFirst, stem)
			if byName != nil {
				hits := hitBuf[:0]
				if list := byName[stem]; len(list) > 0 {
					hits = append(hits, list...)
				}
				for _, suffix := range knownStyleSuffixes {
					if list := byName[stem+suffix]; len(list) > 0 {
						hits = append(hits, list...)
					}
				}
				if len(hits) == 0 {
					return
				}
				if len(hits) > 1 {
					slices.Sort(hits)
				}
				prev := -1
				for _, pos := range hits {
					if pos == prev {
						continue
					}
					prev = pos
					file := &candidates[pos]
					if rank, candName := matcher.rankAndName(file, nil, -1); rank == MatchExact {
						appendFileMatch(&matches, seen, &matcher, file, rank, candName, wantBold, wantItalic)
					}
				}
				return
			}
			for j := range candidates {
				file := &candidates[j]
				if rank, candName := matcher.rankAndName(file, nil, -1); rank == MatchExact {
					appendFileMatch(&matches, seen, &matcher, file, rank, candName, wantBold, wantItalic)
				}
			}
		}
		matchExact(origNorm, basePriority)
		for _, variant := range styleNameVariants(base, wantBold, wantItalic) {
			if variant != origNorm {
				matchExact(variant, basePriority+1)
			}
		}
		if baseNorm := NormalizeName(base); baseNorm != "" && baseNorm != origNorm {
			matchExact(baseNorm, basePriority+2)
		}
		for _, alias := range qualifiedNames(name) {
			matchExact(NormalizeName(alias), basePriority+3)
		}
	}
	specs := filePatternSpecs(names, includeFallback)
	scannedStems := make(map[string]bool, len(specs))
	selectBigramList := func(s string) []int {
		best := byBigram[uint16(s[0])<<8|uint16(s[1])]
		if len(best) == 0 || len(s) == 2 {
			return best
		}
		last := len(s) - 2
		if cand := byBigram[uint16(s[last])<<8|uint16(s[last+1])]; len(cand) < len(best) {
			best = cand
			if len(best) == 0 {
				return nil
			}
		}
		if len(s) >= 4 {
			mid := len(s) / 2
			if cand := byBigram[uint16(s[mid-1])<<8|uint16(s[mid])]; len(cand) < len(best) {
				best = cand
			}
		}
		return best
	}
	globIndexedList := func(m *patternMatcher) ([]int, bool) {
		if m.pattern == "" {
			return nil, true
		}
		if byLowerBase != nil && !strings.ContainsAny(m.lowerPattern, "*?[\\") {
			return byLowerBase[m.lowerPattern], true
		}
		if byLowerPrefix != nil && m.simpleGlob && len(m.lowerPrefix) >= 2 {
			return byLowerPrefix[m.lowerPrefix[:2]], true
		}
		if byLowerPrefix != nil {
			if idx := strings.IndexAny(m.lowerPattern, "*?[\\"); idx >= 2 {
				return byLowerPrefix[m.lowerPattern[:2]], true
			}
		}
		return nil, false
	}
	var candHitsBuf [64]int
	for priority, spec := range specs {
		matcher := cachedPatternMatcher(spec.pattern)
		matcher.priority = priority
		matcher.tier = spec.tier
		if matcher.stem == "" && index != nil {
			if list, ok := globIndexedList(&matcher); ok {
				for _, pos := range list {
					file := &candidates[pos]
					rank, candName := matcher.rankAndName(file, nil, -1)
					if rank != MatchNone {
						appendFileMatch(&matches, seen, &matcher, file, rank, candName, wantBold, wantItalic)
					}
				}
				continue
			}
		}
		if matcher.stem != "" && scannedStems[matcher.stem] {
			if index != nil {
				if list, ok := globIndexedList(&matcher); ok {
					for _, pos := range list {
						file := &candidates[pos]
						if matcher.matchGlob(file.base, file.lowerBase) {
							appendFileMatch(&matches, seen, &matcher, file, MatchFuzzy, file.filename, wantBold, wantItalic)
						}
					}
					continue
				}
			}
			for j := range candidates {
				file := &candidates[j]
				if matcher.matchGlob(file.base, file.lowerBase) {
					appendFileMatch(&matches, seen, &matcher, file, MatchFuzzy, file.filename, wantBold, wantItalic)
				}
			}
			continue
		}
		if matcher.stem != "" {
			scannedStems[matcher.stem] = true
		}
		if len(faceCache) > 0 {
			clear(faceCache)
		}
		if index != nil && byBigram != nil && len(matcher.stem) >= 2 {
			canIndex := true
			for _, alias := range matcher.aliases {
				if len(alias) < 2 {
					canIndex = false
					break
				}
			}
			var globList []int
			if canIndex {
				var globOK bool
				globList, globOK = globIndexedList(&matcher)
				canIndex = globOK
			}
			if canIndex {
				hits := candHitsBuf[:0]
				if list := selectBigramList(matcher.stem); len(list) > 0 {
					hits = append(hits, list...)
				}
				for _, alias := range matcher.aliases {
					if list := selectBigramList(alias); len(list) > 0 {
						hits = append(hits, list...)
					}
				}
				if len(globList) > 0 {
					hits = append(hits, globList...)
				}
				if len(hits) == 0 {
					continue
				}
				if len(hits) > 1 {
					slices.Sort(hits)
				}
				prev := -1
				for _, j := range hits {
					if j == prev {
						continue
					}
					prev = j
					file := &candidates[j]
					slot := -1
					if faceSlots != nil {
						slot = faceSlots[j]
					}
					rank, candName := matcher.rankAndName(file, faceCache, slot)
					if rank != MatchNone {
						appendFileMatch(&matches, seen, &matcher, file, rank, candName, wantBold, wantItalic)
					}
				}
				continue
			}
		}
		for j := range candidates {
			file := &candidates[j]
			slot := -1
			if faceSlots != nil {
				slot = faceSlots[j]
			}
			rank, candName := matcher.rankAndName(file, faceCache, slot)
			if rank != MatchNone {
				appendFileMatch(&matches, seen, &matcher, file, rank, candName, wantBold, wantItalic)
			}
		}
	}
	sortFileMatches(matches)
	return matches
}

// cachedPatternMatcher 从进程级无锁缓存获取预构建的字体文件匹配器
// 入参: pattern 匹配模式
// 返回: patternMatcher 预构建匹配器副本
func cachedPatternMatcher(pattern string) patternMatcher {
	if v, ok := patternMatcherCache.Load(pattern); ok {
		return v.(patternMatcher)
	}
	matcher := newPatternMatcher(pattern)
	if patternMatcherCacheCount.Load() >= patternMatcherCacheLimit {
		patternMatcherCache.Clear()
		patternMatcherCacheCount.Store(0)
	}
	if _, loaded := patternMatcherCache.LoadOrStore(pattern, matcher); !loaded {
		patternMatcherCacheCount.Add(1)
	}
	return matcher
}

// newPatternMatcher 创建字体文件匹配器并预计算首字节位图、字符集掩码与简单通配符前后缀
// 入参: pattern 匹配模式
// 返回: patternMatcher 字体文件匹配器
func newPatternMatcher(pattern string) patternMatcher {
	matcher := patternMatcher{
		pattern:      pattern,
		lowerPattern: strings.ToLower(pattern),
		stem:         patternStem(pattern),
	}
	if matcher.stem != "" {
		setFirstByteBit(&matcher.stemFirst, matcher.stem)
		matcher.stemMask = strCharMask(matcher.stem)
		for _, ruleIdx := range exactRuleIndex[matcher.stem] {
			for _, alias := range matchRules[ruleIdx].normNames {
				if alias != "" && alias != matcher.stem && !slices.Contains(matcher.aliases, alias) {
					matcher.aliases = append(matcher.aliases, alias)
					matcher.aliasMasks = append(matcher.aliasMasks, strCharMask(alias))
					setFirstByteBit(&matcher.stemFirst, alias)
				}
			}
		}
	}
	if pattern != "" && !strings.ContainsAny(pattern, "?[\\") {
		if idx := strings.IndexByte(pattern, '*'); idx < 0 {
			matcher.simpleGlob = true
			matcher.globPrefix = pattern
			matcher.lowerPrefix = matcher.lowerPattern
		} else if strings.IndexByte(pattern[idx+1:], '*') < 0 {
			matcher.simpleGlob = true
			matcher.globPrefix = pattern[:idx]
			matcher.globSuffix = pattern[idx+1:]
			lIdx := strings.IndexByte(matcher.lowerPattern, '*')
			matcher.lowerPrefix = matcher.lowerPattern[:lIdx]
			matcher.lowerSuffix = matcher.lowerPattern[lIdx+1:]
		}
	}
	return matcher
}

// normalizeMatchRules 预处理固定字体规则的匹配名称与归一化候选名称，保留候选名称及顺序
// 入参: rules 字体匹配规则
// 返回: []matchRule 预处理后的规则
func normalizeMatchRules(rules []matchRule) []matchRule {
	for i := range rules {
		rule := &rules[i]
		keys := append(append(rule.Keys, rule.Names...), rule.System)
		rule.Keys = nil
		for _, key := range keys {
			key = NormalizeName(key)
			if key != "" && !slices.Contains(rule.Keys, key) {
				rule.Keys = append(rule.Keys, key)
			}
		}
		normNames := make([]string, 0, len(rule.Names)+1)
		if sys := NormalizeName(rule.System); sys != "" {
			normNames = append(normNames, sys)
		}
		for _, item := range rule.Names {
			if norm := NormalizeName(item); norm != "" && !slices.Contains(normNames, norm) {
				normNames = append(normNames, norm)
			}
		}
		rule.normNames = normNames
	}
	return rules
}

// buildExactRuleIndex 构建规范键到匹配规则下标的只读倒排索引，供精确别名O(1)查询
// 入参: rules 预处理后的字体匹配规则
// 返回: map[string][]int 键到规则下标列表映射
func buildExactRuleIndex(rules []matchRule) map[string][]int {
	index := make(map[string][]int, len(rules)*6)
	for i := range rules {
		for _, key := range rules[i].Keys {
			index[key] = append(index[key], i)
		}
	}
	return index
}

// qualifiedNames 获取保留名称后缀的字体候选
// 入参: name 字体名称
// 返回: []string 保留后缀的候选名称
func qualifiedNames(name string) []string {
	base, bold, italic := SplitNameStyle(name)
	norm := NormalizeName(name)
	baseNorm := NormalizeName(base)
	var names []string
	seen := make(map[string]bool)
	for _, rule := range matchRules {
		level := ruleMatchLevel(rule, norm)
		if level != MatchPartial && (baseNorm == "" || baseNorm == norm || ruleMatchLevel(rule, baseNorm) != MatchExact) {
			continue
		}
		prefix := ""
		for _, alias := range rule.Keys {
			if len(alias) > len(prefix) && strings.HasPrefix(norm, alias) {
				prefix = alias
			}
		}
		suffix := strings.TrimPrefix(norm, prefix)
		suffixes := equivalentStyleSuffixes(suffix, bold, italic)
		for _, alias := range append([]string{rule.System}, rule.Names...) {
			aliasNorm := NormalizeName(alias)
			for _, item := range suffixes {
				names = appendFontName(names, seen, aliasNorm+item)
			}
		}
	}
	return names
}

// candidateNamesByLevel 获取指定等级内的字体候选名称
// 入参: maxLevel 最大匹配等级, names 字体名称列表
// 返回: []string 字体候选名称
func candidateNamesByLevel(maxLevel int, names ...string) []string {
	var result []string
	seen := make(map[string]bool)
	var bases []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		result = appendFontName(result, seen, name)
		bases = append(bases, name)
	}
	levels := matchLevels(bases)
	for level := MatchExact; level <= maxLevel; level++ {
		for i := range bases {
			for j, rule := range matchRules {
				if levels[i*len(matchRules)+j] == level {
					result = appendFontName(result, seen, rule.System)
					for _, item := range rule.Names {
						result = appendFontName(result, seen, item)
					}
				}
			}
		}
	}
	return result
}

// patternStem 获取字体匹配模式主干
// 入参: pattern 字体文件匹配模式
// 返回: string 字体匹配模式主干
func patternStem(pattern string) string {
	stem := strings.TrimSuffix(pattern, "*")
	if IsFontFileName(stem) {
		stem = stem[:len(stem)-4]
	}
	if index := strings.IndexAny(stem, "*?["); index >= 0 {
		stem = stem[:index]
	}
	return NormalizeName(stem)
}

// candidateNamesAtLevel 获取指定等级的字体候选名称
// 入参: level 匹配等级, names 字体名称列表, levels 名称与规则的匹配等级
// 返回: []string 字体候选名称
func candidateNamesAtLevel(level int, names []string, levels []int) []string {
	var result []string
	seen := make(map[string]bool)
	for i, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if level == MatchExact {
			result = appendFontName(result, seen, name)
		}
		for j, rule := range matchRules {
			if levels[i*len(matchRules)+j] == level {
				result = appendFontName(result, seen, rule.System)
				for _, item := range rule.Names {
					result = appendFontName(result, seen, item)
				}
			}
		}
	}
	return result
}

// matchLevels 按名称和规则顺序计算匹配等级
// 入参: names 字体名称列表
// 返回: []int 名称与规则的匹配等级
func matchLevels(names []string) []int {
	levels := make([]int, len(names)*len(matchRules))
	for i, name := range names {
		name = NormalizeName(name)
		for j, rule := range matchRules {
			levels[i*len(matchRules)+j] = ruleMatchLevel(rule, name)
		}
	}
	return levels
}

// ruleMatchLevel 获取字体规则匹配等级
// 入参: rule 字体匹配规则, name 规范化后的字体名称
// 返回: int 匹配等级
func ruleMatchLevel(rule matchRule, name string) int {
	if name == "" {
		return MatchNone
	}
	level := MatchNone
	for _, item := range rule.Keys {
		if name == item {
			return MatchExact
		}
		if strings.HasPrefix(name, item) {
			level = MatchPartial
		} else if level == MatchNone && strings.Contains(name, item) {
			level = MatchFuzzy
		}
	}
	return level
}

// appendFileMatch 追加字体文件匹配结果
// 入参: matches 匹配结果, seen 已匹配文件, matcher 匹配器, file 字体文件候选, rank 匹配等级, candName 匹配使用的规范名, bold 是否粗体, italic 是否斜体
func appendFileMatch(matches *[]FileMatch, seen map[fileKey]int, matcher *patternMatcher, file *FileCandidate, rank int, candName string, bold, italic bool) {
	if rank == MatchNone {
		return
	}
	suffix := resolveCandidateStyleSuffix(matcher, file, candName, rank)
	next := FileMatch{
		Name:      file.Name,
		Face:      file.Face,
		Priority:  matcher.priority,
		Rank:      rank,
		styleRank: fileStyleRank(suffix, bold, italic),
		sortName:  file.lowerBase,
	}
	key := fileKey{file.fold, file.Face}
	if index, ok := seen[key]; ok {
		if fileMatchLess(next, (*matches)[index]) {
			(*matches)[index] = next
		}
		return
	}
	seen[key] = len(*matches)
	*matches = append(*matches, next)
}

// resolveCandidateStyleSuffix 结合匹配名后缀与文件名尾段提取字体真实字重与斜体样式后缀
// 入参: matcher 匹配器, file 字体文件候选, candName 匹配所用规范名, rank 匹配等级
// 返回: string 样式后缀
func resolveCandidateStyleSuffix(matcher *patternMatcher, file *FileCandidate, candName string, rank int) string {
	suffix := matcher.styleSuffixNormalized(candName)
	if _, _, known := fileWeightStyle(suffix); known {
		return suffix
	}
	if fileSuffix := matcher.styleSuffixNormalized(file.filename); fileSuffix != "" {
		if _, _, fileKnown := fileWeightStyle(fileSuffix); fileKnown || rank == MatchFuzzy || suffix == "" {
			suffix = fileSuffix
		}
	}
	if _, _, knownNow := fileWeightStyle(suffix); !knownNow {
		if baseSuffix := fileBaseStyleSuffix(file.lowerBase); baseSuffix != "" {
			suffix = baseSuffix
		}
	}
	return suffix
}

// fileBaseStyleSuffix 从小写文件名分隔尾段提取OpenType字重或斜体词，避免集合字面同名时误选Black/Thin等极端字重
// 入参: lowerBase 小写基础文件名
// 返回: string 识别到的样式词，未命中返回空串
func fileBaseStyleSuffix(lowerBase string) string {
	if lowerBase == "" {
		return ""
	}
	stem := lowerBase
	if dot := strings.LastIndexByte(stem, '.'); dot > 0 {
		stem = stem[:dot]
	}
	sep := strings.LastIndexAny(stem, "-_ ")
	if sep < 0 || sep+1 >= len(stem) {
		return ""
	}
	tail := stem[sep+1:]
	if _, _, known := fileWeightStyle(tail); known {
		return tail
	}
	return ""
}

// fileWeightStyle 解析样式后缀对应的标准字重与斜体标志
// 入参: suffix 样式后缀
// 返回: int 标准字重(100至900), bool 是否斜体, bool 是否明确识别为样式词
func fileWeightStyle(suffix string) (int, bool, bool) {
	switch suffix {
	case "r", "regular", "normal", "roman", "常规":
		return 400, false, true
	case "thin":
		return 100, false, true
	case "thinitalic", "thinoblique":
		return 100, true, true
	case "extralight", "ultralight":
		return 200, false, true
	case "extralightitalic", "ultralightitalic", "extralightoblique", "ultralightoblique":
		return 200, true, true
	case "light", "demilight":
		return 300, false, true
	case "lightitalic", "demilightitalic", "lightoblique", "demilightoblique":
		return 300, true, true
	case "medium":
		return 500, false, true
	case "mediumitalic", "mediumoblique":
		return 500, true, true
	case "semibold", "demibold":
		return 600, false, true
	case "semibolditalic", "demibolditalic", "semiboldoblique", "demiboldoblique":
		return 600, true, true
	case "b", "bd", "bold":
		return 700, false, true
	case "bi", "bolditalic", "boldoblique", "boldslanted", "italicbold", "obliquebold", "slantedbold":
		return 700, true, true
	case "extrabold", "ultrabold":
		return 800, false, true
	case "extrabolditalic", "ultrabolditalic", "extraboldoblique", "ultraboldoblique":
		return 800, true, true
	case "black", "heavy":
		return 900, false, true
	case "blackitalic", "heavyitalic", "blackoblique", "heavyoblique":
		return 900, true, true
	case "i", "it", "italic", "oblique", "slanted":
		return 400, true, true
	default:
		return 400, false, false
	}
}

// sortFileMatches 排序字体文件匹配结果
// 入参: matches 匹配结果
func sortFileMatches(matches []FileMatch) {
	sort.SliceStable(matches, func(i, j int) bool {
		return fileMatchLess(matches[i], matches[j])
	})
}

// fileMatchLess 判断字体文件匹配结果优先级
// 入参: left 左侧匹配结果, right 右侧匹配结果
// 返回: bool 左侧是否优先
func fileMatchLess(left, right FileMatch) bool {
	if left.Priority != right.Priority {
		return left.Priority < right.Priority
	}
	if left.Rank != right.Rank {
		return left.Rank < right.Rank
	}
	if left.styleRank != right.styleRank {
		return left.styleRank < right.styleRank
	}
	return left.sortName < right.sortName
}

// fileStyleRank 按目标粗斜体与标准字重距离计算字体文件样式匹配等级
// 入参: suffix 样式后缀, bold 是否粗体, italic 是否斜体
// 返回: int 样式匹配等级，越小越优先
func fileStyleRank(suffix string, bold, italic bool) int {
	weight, fileItalic, known := fileWeightStyle(suffix)
	rank := 0
	if bold {
		switch weight {
		case 700:
		case 600, 800:
			rank += 1
		case 500, 900:
			rank += 2
		case 400:
			rank += 3
		default:
			rank += 4
		}
	} else {
		switch weight {
		case 400:
		case 300, 500:
			rank += 1
		case 200, 600:
			rank += 2
		case 100, 700:
			rank += 3
		default:
			rank += 4
		}
		if !known && suffix != "" {
			rank++
		}
	}
	if fileItalic != italic {
		rank += 5
	}
	return rank
}

// fileKnownStyleSuffix 判断是否为已知样式后缀
// 入参: suffix 样式后缀
// 返回: bool 是否为已知样式后缀
func fileKnownStyleSuffix(suffix string) bool {
	switch suffix {
	case "r", "regular", "normal", "roman", "常规",
		"b", "bd", "bold",
		"i", "it", "italic", "oblique", "slanted",
		"bi", "bolditalic", "boldoblique", "boldslanted",
		"italicbold", "obliquebold", "slantedbold":
		return true
	default:
		return false
	}
}

// trimSeparatedStyleToken 剥离名称末尾由分隔符引出的样式词
// 入参: name 字体名称
// 返回: string 去除样式词后的基础名称, bool 是否粗体, bool 是否斜体, bool 是否成功剥离
func trimSeparatedStyleToken(name string) (string, bool, bool, bool) {
	trimmed := strings.TrimRight(name, " -_,")
	if trimmed == "" {
		return name, false, false, false
	}
	idx := strings.LastIndexAny(trimmed, " -_,")
	if idx < 0 {
		return name, false, false, false
	}
	prefix := strings.TrimRight(trimmed[:idx], " -_,")
	if prefix == "" {
		return name, false, false, false
	}
	bold, italic, ok := parseStyleToken(strings.ToLower(trimmed[idx+1:]))
	if !ok {
		return name, false, false, false
	}
	return prefix, bold, italic, true
}

// trimCompactStyleSuffix 剥离紧凑拼接在名称末尾的完整样式词
// 入参: name 字体名称
// 返回: string 去除样式词后的基础名称, bool 是否粗体, bool 是否斜体, bool 是否成功剥离
func trimCompactStyleSuffix(name string) (string, bool, bool, bool) {
	trimmed := strings.TrimRight(name, " -_,")
	lower := strings.ToLower(trimmed)
	for _, suffix := range []struct {
		text   string
		bold   bool
		italic bool
	}{
		{"bolditalic", true, true},
		{"boldoblique", true, true},
		{"boldslanted", true, true},
		{"italicbold", true, true},
		{"obliquebold", true, true},
		{"slantedbold", true, true},
		{"bold", true, false},
		{"italic", false, true},
		{"oblique", false, true},
		{"slanted", false, true},
	} {
		if strings.HasSuffix(lower, suffix.text) {
			prefix := strings.TrimRight(trimmed[:len(trimmed)-len(suffix.text)], " -_,")
			if prefix != "" {
				return prefix, suffix.bold, suffix.italic, true
			}
		}
	}
	return name, false, false, false
}

// parseStyleToken 解析独立样式词对应的粗体与斜体标志
// 入参: token 小写样式词
// 返回: bool 是否粗体, bool 是否斜体, bool 是否为已识别样式词
func parseStyleToken(token string) (bool, bool, bool) {
	switch token {
	case "bolditalic", "boldoblique", "boldslanted", "italicbold", "obliquebold", "slantedbold", "bolditalicmt", "boldobliquemt", "boldslantedmt":
		return true, true, true
	case "bold", "boldmt":
		return true, false, true
	case "italic", "oblique", "slanted", "italicmt", "obliquemt", "slantedmt":
		return false, true, true
	case "regular", "normal", "常规", "regularmt":
		return false, false, true
	default:
		return false, false, false
	}
}

// styleNameVariants 生成同族等价斜体样式名称，将Oblique与Slanted视作与Italic等价
// 入参: base 基础字体名称, bold 是否粗体, italic 是否斜体
// 返回: []string 同族等价样式名称列表
func styleNameVariants(base string, bold, italic bool) []string {
	baseNorm := NormalizeName(base)
	if baseNorm == "" || !italic {
		return nil
	}
	if bold {
		return []string{baseNorm + "bolditalic", baseNorm + "boldoblique", baseNorm + "boldslanted"}
	}
	return []string{baseNorm + "italic", baseNorm + "oblique", baseNorm + "slanted"}
}

// equivalentStyleSuffixes 扩展样式后缀的等价斜体变体，保留原始后缀优先顺序
// 入参: suffix 原始后缀, bold 是否粗体, italic 是否斜体
// 返回: []string 等价样式后缀列表
func equivalentStyleSuffixes(suffix string, bold, italic bool) []string {
	result := make([]string, 0, 4)
	if suffix != "" {
		result = append(result, suffix)
	}
	var extra []string
	switch {
	case bold && italic:
		extra = []string{"bolditalic", "boldoblique", "boldslanted"}
	case bold:
		extra = []string{"bold"}
	case italic:
		extra = []string{"italic", "oblique", "slanted"}
	}
	for _, item := range extra {
		if !slices.Contains(result, item) {
			result = append(result, item)
		}
	}
	return result
}

// expandPatternNames 保留原始字体名称并追加剥离样式后的基础家族名称
// 入参: names 原始字体名称列表
// 返回: []string 扩展后的去重名称列表
func expandPatternNames(names []string) []string {
	expanded := make([]string, 0, len(names)*2)
	seen := make(map[string]bool, len(names)*2)
	for _, name := range names {
		expanded = appendFontName(expanded, seen, name)
		if base, _, _ := SplitNameStyle(name); base != "" {
			expanded = appendFontName(expanded, seen, base)
		}
	}
	return expanded
}

// isCanonicalExactAlias 判断两个字体名称是否同属同一规则的规范精确同义别名
// 入参: a 字体名称A, b 字体名称B
// 返回: bool 是否互为规范精确别名
func isCanonicalExactAlias(a, b string) bool {
	baseA, _, _ := SplitNameStyle(a)
	baseB, _, _ := SplitNameStyle(b)
	na := NormalizeName(baseA)
	nb := NormalizeName(baseB)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	for _, rule := range matchRules {
		if ruleMatchLevel(rule, na) == MatchExact && ruleMatchLevel(rule, nb) == MatchExact {
			return true
		}
	}
	return false
}

// primaryExactSpecLimit 计算首个非空查询名在filePatternSpecs中生成的精确规范别名索引上限
// 入参: queryNames 查询字体名称列表
// 返回: int 首个主名对应的精确别名模式计数
func primaryExactSpecLimit(queryNames []string) int {
	for _, name := range queryNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		expanded := expandPatternNames([]string{name})
		levels := matchLevels(expanded)
		return len(candidateNamesAtLevel(MatchExact, expanded, levels))
	}
	return 0
}

// ProbePaths 基于文件名倒排索引按规范名映射定位最可能命中的少量候选路径，不触盘读取文件内容
// 入参: names 请求字体名称, bold 是否粗体, italic 是否斜体, limit 最大候选路径数
// 返回: []string 按层级、样式与名称优先级排序的去重路径列表
func (idx *FileIndex) ProbePaths(names []string, bold, italic bool, limit int) []string {
	if idx == nil || len(idx.candidates) == 0 || len(names) == 0 {
		return nil
	}
	wantBold, wantItalic := bold, italic
	for _, name := range names {
		if _, nb, ni := SplitNameStyle(name); nb || ni {
			wantBold = wantBold || nb
			wantItalic = wantItalic || ni
		}
	}
	type scoredPath struct {
		name      string
		tier      int
		styleRank int
		priority  int
	}
	var scored []scoredPath
	seen := make(map[string]int, 8)
	addCandidate := func(pos int, matcher *patternMatcher, tier, priority int) {
		file := &idx.candidates[pos]
		key := file.fold
		sr := fileStyleRank(resolveCandidateStyleSuffix(matcher, file, matcher.candidateName(file), MatchPartial), wantBold, wantItalic)
		if existing, ok := seen[key]; ok {
			cur := &scored[existing]
			if tier < cur.tier || (tier == cur.tier && (sr < cur.styleRank || (sr == cur.styleRank && priority < cur.priority))) {
				cur.tier = tier
				cur.styleRank = sr
				cur.priority = priority
			}
			return
		}
		seen[key] = len(scored)
		scored = append(scored, scoredPath{name: file.Name, tier: tier, styleRank: sr, priority: priority})
	}
	addStem := func(stem string, tier, priority int) {
		if stem == "" {
			return
		}
		matcher := patternMatcher{stem: stem, stemMask: strCharMask(stem), priority: priority, tier: tier}
		setFirstByteBit(&matcher.stemFirst, stem)
		for _, pos := range idx.byName[stem] {
			addCandidate(pos, &matcher, tier, priority)
		}
		for _, suffix := range knownStyleSuffixes {
			for _, pos := range idx.byName[stem+suffix] {
				addCandidate(pos, &matcher, tier, priority)
			}
		}
	}
	for i, name := range names {
		if name == "" {
			continue
		}
		basePriority := (i - len(names)) * 4
		base, _, _ := SplitNameStyle(name)
		origNorm := NormalizeName(name)
		addStem(origNorm, 0, basePriority)
		for _, variant := range styleNameVariants(base, wantBold, wantItalic) {
			if variant != origNorm {
				addStem(variant, 0, basePriority+1)
			}
		}
		if baseNorm := NormalizeName(base); baseNorm != "" && baseNorm != origNorm {
			addStem(baseNorm, 0, basePriority+2)
		}
		for _, alias := range qualifiedNames(name) {
			addStem(NormalizeName(alias), 0, basePriority+3)
		}
	}
	for pIdx, spec := range filePatternSpecs(names, true) {
		matcher := cachedPatternMatcher(spec.pattern)
		matcher.priority = pIdx
		matcher.tier = spec.tier
		if !strings.ContainsAny(matcher.lowerPattern, "*?[") {
			for _, pos := range idx.byLowerBase[matcher.lowerPattern] {
				addCandidate(pos, &matcher, spec.tier, pIdx)
			}
		}
		if matcher.stem != "" {
			addStem(matcher.stem, spec.tier, pIdx)
			for _, alias := range matcher.aliases {
				addStem(alias, spec.tier, pIdx)
			}
			if len(matcher.stem) >= 2 {
				for _, pos := range idx.byPrefix[matcher.stem[:2]] {
					file := &idx.candidates[pos]
					if rank, _ := matcher.rankAndName(file, nil, -1); rank == MatchExact || rank == MatchPartial {
						addCandidate(pos, &matcher, spec.tier, pIdx+rank*16)
					}
				}
			}
		}
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].tier != scored[j].tier {
			return scored[i].tier < scored[j].tier
		}
		if scored[i].styleRank != scored[j].styleRank {
			return scored[i].styleRank < scored[j].styleRank
		}
		return scored[i].priority < scored[j].priority
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	paths := make([]string, len(scored))
	for i, item := range scored {
		paths[i] = item.name
	}
	return paths
}

// Matches 使用预建倒排索引匹配字体文件候选
// 入参: names 字体名称, bold 是否粗体, italic 是否斜体
// 返回: []FileMatch 按优先级排列的字体匹配
func (idx *FileIndex) Matches(names []string, bold, italic bool) []FileMatch {
	if idx == nil || len(idx.candidates) == 0 {
		return nil
	}
	return matchFileCandidates(idx.candidates, idx, names, bold, italic)
}

// matchGlob 检查文件名是否匹配通配符模式，简单单星号模式走零分配前后缀快路
// 入参: base 原始文件名, lowerBase 小写文件名
// 返回: bool 是否匹配
func (m *patternMatcher) matchGlob(base, lowerBase string) bool {
	if m.pattern == "" {
		return false
	}
	if m.simpleGlob {
		if m.globSuffix == "" {
			if m.globPrefix == m.pattern {
				if base == m.globPrefix || lowerBase == m.lowerPrefix {
					return true
				}
				return false
			}
			return strings.HasPrefix(base, m.globPrefix) || strings.HasPrefix(lowerBase, m.lowerPrefix)
		}
		if len(base) >= len(m.globPrefix)+len(m.globSuffix) && strings.HasPrefix(base, m.globPrefix) && strings.HasSuffix(base, m.globSuffix) {
			return true
		}
		return len(lowerBase) >= len(m.lowerPrefix)+len(m.lowerSuffix) && strings.HasPrefix(lowerBase, m.lowerPrefix) && strings.HasSuffix(lowerBase, m.lowerSuffix)
	}
	if exactPath, _ := path.Match(m.pattern, base); exactPath {
		return true
	}
	lowerPath, _ := path.Match(m.lowerPattern, lowerBase)
	return lowerPath
}

// rankName 仅依据单个规范化名称与字符集掩码单遍计算匹配等级
// 入参: name 规范化字体名称, nameMask 名称字符集掩码
// 返回: int 匹配等级
func (m *patternMatcher) rankName(name string, nameMask uint64) int {
	best := MatchNone
	if nameMask&m.stemMask == m.stemMask {
		if name == m.stem {
			return MatchExact
		}
		if strings.HasPrefix(name, m.stem) {
			if fileKnownStyleSuffix(name[len(m.stem):]) {
				return MatchExact
			}
			best = MatchPartial
		} else if strings.Contains(name, m.stem) {
			best = MatchFuzzy
		}
	}
	for i, alias := range m.aliases {
		if nameMask&m.aliasMasks[i] != m.aliasMasks[i] {
			continue
		}
		if name == alias {
			return MatchExact
		}
		if strings.HasPrefix(name, alias) {
			if fileKnownStyleSuffix(name[len(alias):]) {
				return MatchExact
			}
			best = MatchPartial
		} else if best == MatchNone && strings.Contains(name, alias) {
			best = MatchFuzzy
		}
	}
	return best
}

// rankAndName 计算候选字体匹配等级并同步返回所用规范名称，利用首字节位图、字符集掩码与同字面缓存消除重复扫描
// 入参: file 字体文件候选, faceCache 可选同字面命中状态缓存(0未知/1命中/2未命中), faceSlot 字面缓存槽位
// 返回: int 匹配等级, string 匹配所用规范名
func (m *patternMatcher) rankAndName(file *FileCandidate, faceCache []uint8, faceSlot int) (int, string) {
	if m.stem == "" {
		if m.matchGlob(file.base, file.lowerBase) {
			return MatchFuzzy, ""
		}
		return MatchNone, ""
	}
	name, nameMask := m.candidateNameAndMask(file, faceCache, faceSlot)
	if rank := m.rankName(name, nameMask); rank != MatchNone {
		return rank, name
	}
	if m.matchGlob(file.base, file.lowerBase) {
		return MatchFuzzy, name
	}
	return MatchNone, name
}

// candidateName 保留同族内部名称的区分，只有无关联时使用调用方文件别名
// 入参: file 字体文件候选
// 返回: string 用于统一匹配名称与样式的规范名称
func (m *patternMatcher) candidateName(file *FileCandidate) string {
	name, _ := m.candidateNameAndMask(file, nil, -1)
	return name
}

// candidateNameAndMask 结合首字节位图剪枝与字面状态缓存计算候选规范名称及其字符集掩码
// 入参: file 字体文件候选, faceCache 可选字面状态缓存, faceSlot 槽位索引
// 返回: string 规范化候选名称, uint64 对应字符集掩码
func (m *patternMatcher) candidateNameAndMask(file *FileCandidate, faceCache []uint8, faceSlot int) (string, uint64) {
	if file.face == nil || len(file.face.names) == 0 || file.base == "" || m.stem == "" || file.normalized == file.filename {
		return file.normalized, file.normMask
	}
	if !masksOverlap(file.face.firstBytes, m.stemFirst) {
		return file.filename, file.fileMask
	}
	if faceSlot >= 0 && faceSlot < len(faceCache) {
		if state := faceCache[faceSlot]; state != 0 {
			if state == 1 {
				return file.normalized, file.normMask
			}
			return file.filename, file.fileMask
		}
	}
	for _, name := range file.face.names {
		if strings.HasPrefix(name, m.stem) {
			if faceSlot >= 0 && faceSlot < len(faceCache) {
				faceCache[faceSlot] = 1
			}
			return file.normalized, file.normMask
		}
		for _, alias := range m.aliases {
			if strings.HasPrefix(name, alias) {
				if faceSlot >= 0 && faceSlot < len(faceCache) {
					faceCache[faceSlot] = 1
				}
				return file.normalized, file.normMask
			}
		}
	}
	if faceSlot >= 0 && faceSlot < len(faceCache) {
		faceCache[faceSlot] = 2
	}
	return file.filename, file.fileMask
}

// styleSuffixNormalized 获取规范字体名称的样式后缀
// 入参: name 规范字体名称
// 返回: string 样式后缀
func (m *patternMatcher) styleSuffixNormalized(name string) string {
	if m.stem == "" || name == "" {
		return ""
	}
	if strings.HasPrefix(name, m.stem) {
		return name[len(m.stem):]
	}
	for _, alias := range m.aliases {
		if strings.HasPrefix(name, alias) {
			return name[len(alias):]
		}
	}
	return ""
}
