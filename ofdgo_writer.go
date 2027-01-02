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
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"io"
	"maps"
	"math"
	"math/bits"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/emmansun/gmsm/sm4"
	"github.com/xiaoqidun/gfxgo"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// editorSnapshotArchiveLimit 限制编辑器常驻的快照压缩包字节数
const editorSnapshotArchiveLimit = 32 << 20

// editorSnapshotChunkSize 指定快照压缩数据的分块大小
const editorSnapshotChunkSize = 256 << 10

// editorOwnedTemplatePrefix 标记新建文档中由内部托管的模板页资源前缀
const editorOwnedTemplatePrefix = "TemplatePage|"

// editorStreamPageBufferLimit 限制流式写出页面XML时复用的单页缓冲上限
const editorStreamPageBufferLimit = 4 << 20

// ofdParallelPageMinCount 定义启用并行页XML编码与Deflate流水线的最小页数阈值
const ofdParallelPageMinCount = 4

// ofdParallelPageMemBudget 定义并行页编码与暂存累计允许驻留堆内存的上限
const ofdParallelPageMemBudget = 64 << 20

// ofdTwoDigitTable 预存00至99两位十进制数字表用于无除法小数展开
const ofdTwoDigitTable = "00010203040506070809101112131415161718192021222324252627282930313233343536373839404142434445464748495051525354555657585960616263646566676869707172737475767778798081828384858687888990919293949596979899"

// eiselLemireMinExp10与eiselLemireMaxExp10定义128位5的幂次表覆盖的十进制指数范围
const (
	eiselLemireMinExp10 = -348
	eiselLemireMaxExp10 = 347
)

// ofdPow10Table 预存10^0至10^22全部IEEE-754精确双精度幂表用于无分配快速十进制浮点解析
var ofdPow10Table = [23]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7,
	1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15,
	1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22,
}

// eiselLemirePow5 预存q=-348至347范围内规格化到[2^127,2^128)的5^q高128位有效数字
var eiselLemirePow5 = [696][2]uint64{
	{0xfa8fd5a0081c0288, 0x1732c869cd60e454}, {0x9c99e58405118195, 0x0e7fbd42205c8eb5},
	{0xc3c05ee50655e1fa, 0x521fac92a873b262}, {0xf4b0769e47eb5a78, 0xe6a797b752909efa},
	{0x98ee4a22ecf3188b, 0x9028bed2939a635d}, {0xbf29dcaba82fdeae, 0x7432ee873880fc34},
	{0xeef453d6923bd65a, 0x113faa2906a13b40}, {0x9558b4661b6565f8, 0x4ac7ca59a424c508},
	{0xbaaee17fa23ebf76, 0x5d79bcf00d2df64a}, {0xe95a99df8ace6f53, 0xf4d82c2c107973dd},
	{0x91d8a02bb6c10594, 0x79071b9b8a4be86a}, {0xb64ec836a47146f9, 0x9748e2826cdee285},
	{0xe3e27a444d8d98b7, 0xfd1b1b2308169b26}, {0x8e6d8c6ab0787f72, 0xfe30f0f5e50e20f8},
	{0xb208ef855c969f4f, 0xbdbd2d335e51a936}, {0xde8b2b66b3bc4723, 0xad2c788035e61383},
	{0x8b16fb203055ac76, 0x4c3bcb5021afcc32}, {0xaddcb9e83c6b1793, 0xdf4abe242a1bbf3e},
	{0xd953e8624b85dd78, 0xd71d6dad34a2af0e}, {0x87d4713d6f33aa6b, 0x8672648c40e5ad69},
	{0xa9c98d8ccb009506, 0x680efdaf511f18c3}, {0xd43bf0effdc0ba48, 0x0212bd1b2566def3},
	{0x84a57695fe98746d, 0x014bb630f7604b58}, {0xa5ced43b7e3e9188, 0x419ea3bd35385e2e},
	{0xcf42894a5dce35ea, 0x52064cac828675ba}, {0x818995ce7aa0e1b2, 0x7343efebd1940994},
	{0xa1ebfb4219491a1f, 0x1014ebe6c5f90bf9}, {0xca66fa129f9b60a6, 0xd41a26e077774ef7},
	{0xfd00b897478238d0, 0x8920b098955522b5}, {0x9e20735e8cb16382, 0x55b46e5f5d5535b1},
	{0xc5a890362fddbc62, 0xeb2189f734aa831e}, {0xf712b443bbd52b7b, 0xa5e9ec7501d523e5},
	{0x9a6bb0aa55653b2d, 0x47b233c92125366f}, {0xc1069cd4eabe89f8, 0x999ec0bb696e840b},
	{0xf148440a256e2c76, 0xc00670ea43ca250e}, {0x96cd2a865764dbca, 0x380406926a5e5729},
	{0xbc807527ed3e12bc, 0xc605083704f5ecf3}, {0xeba09271e88d976b, 0xf7864a44c633682f},
	{0x93445b8731587ea3, 0x7ab3ee6afbe0211e}, {0xb8157268fdae9e4c, 0x5960ea05bad82965},
	{0xe61acf033d1a45df, 0x6fb92487298e33be}, {0x8fd0c16206306bab, 0xa5d3b6d479f8e057},
	{0xb3c4f1ba87bc8696, 0x8f48a4899877186d}, {0xe0b62e2929aba83c, 0x331acdabfe94de88},
	{0x8c71dcd9ba0b4925, 0x9ff0c08b7f1d0b15}, {0xaf8e5410288e1b6f, 0x07ecf0ae5ee44dda},
	{0xdb71e91432b1a24a, 0xc9e82cd9f69d6151}, {0x892731ac9faf056e, 0xbe311c083a225cd3},
	{0xab70fe17c79ac6ca, 0x6dbd630a48aaf407}, {0xd64d3d9db981787d, 0x092cbbccdad5b109},
	{0x85f0468293f0eb4e, 0x25bbf56008c58ea6}, {0xa76c582338ed2621, 0xaf2af2b80af6f24f},
	{0xd1476e2c07286faa, 0x1af5af660db4aee2}, {0x82cca4db847945ca, 0x50d98d9fc890ed4e},
	{0xa37fce126597973c, 0xe50ff107bab528a1}, {0xcc5fc196fefd7d0c, 0x1e53ed49a96272c9},
	{0xff77b1fcbebcdc4f, 0x25e8e89c13bb0f7b}, {0x9faacf3df73609b1, 0x77b191618c54e9ad},
	{0xc795830d75038c1d, 0xd59df5b9ef6a2418}, {0xf97ae3d0d2446f25, 0x4b0573286b44ad1e},
	{0x9becce62836ac577, 0x4ee367f9430aec33}, {0xc2e801fb244576d5, 0x229c41f793cda740},
	{0xf3a20279ed56d48a, 0x6b43527578c11110}, {0x9845418c345644d6, 0x830a13896b78aaaa},
	{0xbe5691ef416bd60c, 0x23cc986bc656d554}, {0xedec366b11c6cb8f, 0x2cbfbe86b7ec8aa9},
	{0x94b3a202eb1c3f39, 0x7bf7d71432f3d6aa}, {0xb9e08a83a5e34f07, 0xdaf5ccd93fb0cc54},
	{0xe858ad248f5c22c9, 0xd1b3400f8f9cff69}, {0x91376c36d99995be, 0x23100809b9c21fa2},
	{0xb58547448ffffb2d, 0xabd40a0c2832a78b}, {0xe2e69915b3fff9f9, 0x16c90c8f323f516d},
	{0x8dd01fad907ffc3b, 0xae3da7d97f6792e4}, {0xb1442798f49ffb4a, 0x99cd11cfdf41779d},
	{0xdd95317f31c7fa1d, 0x40405643d711d584}, {0x8a7d3eef7f1cfc52, 0x482835ea666b2573},
	{0xad1c8eab5ee43b66, 0xda3243650005eed0}, {0xd863b256369d4a40, 0x90bed43e40076a83},
	{0x873e4f75e2224e68, 0x5a7744a6e804a292}, {0xa90de3535aaae202, 0x711515d0a205cb37},
	{0xd3515c2831559a83, 0x0d5a5b44ca873e04}, {0x8412d9991ed58091, 0xe858790afe9486c3},
	{0xa5178fff668ae0b6, 0x626e974dbe39a873}, {0xce5d73ff402d98e3, 0xfb0a3d212dc81290},
	{0x80fa687f881c7f8e, 0x7ce66634bc9d0b9a}, {0xa139029f6a239f72, 0x1c1fffc1ebc44e81},
	{0xc987434744ac874e, 0xa327ffb266b56221}, {0xfbe9141915d7a922, 0x4bf1ff9f0062baa9},
	{0x9d71ac8fada6c9b5, 0x6f773fc3603db4aa}, {0xc4ce17b399107c22, 0xcb550fb4384d21d4},
	{0xf6019da07f549b2b, 0x7e2a53a146606a49}, {0x99c102844f94e0fb, 0x2eda7444cbfc426e},
	{0xc0314325637a1939, 0xfa911155fefb5309}, {0xf03d93eebc589f88, 0x793555ab7eba27cb},
	{0x96267c7535b763b5, 0x4bc1558b2f3458df}, {0xbbb01b9283253ca2, 0x9eb1aaedfb016f17},
	{0xea9c227723ee8bcb, 0x465e15a979c1cadd}, {0x92a1958a7675175f, 0x0bfacd89ec191eca},
	{0xb749faed14125d36, 0xcef980ec671f667c}, {0xe51c79a85916f484, 0x82b7e12780e7401b},
	{0x8f31cc0937ae58d2, 0xd1b2ecb8b0908811}, {0xb2fe3f0b8599ef07, 0x861fa7e6dcb4aa16},
	{0xdfbdcece67006ac9, 0x67a791e093e1d49b}, {0x8bd6a141006042bd, 0xe0c8bb2c5c6d24e1},
	{0xaecc49914078536d, 0x58fae9f773886e19}, {0xda7f5bf590966848, 0xaf39a475506a899f},
	{0x888f99797a5e012d, 0x6d8406c952429604}, {0xaab37fd7d8f58178, 0xc8e5087ba6d33b84},
	{0xd5605fcdcf32e1d6, 0xfb1e4a9a90880a65}, {0x855c3be0a17fcd26, 0x5cf2eea09a550680},
	{0xa6b34ad8c9dfc06f, 0xf42faa48c0ea481f}, {0xd0601d8efc57b08b, 0xf13b94daf124da27},
	{0x823c12795db6ce57, 0x76c53d08d6b70859}, {0xa2cb1717b52481ed, 0x54768c4b0c64ca6f},
	{0xcb7ddcdda26da268, 0xa9942f5dcf7dfd0a}, {0xfe5d54150b090b02, 0xd3f93b35435d7c4d},
	{0x9efa548d26e5a6e1, 0xc47bc5014a1a6db0}, {0xc6b8e9b0709f109a, 0x359ab6419ca1091c},
	{0xf867241c8cc6d4c0, 0xc30163d203c94b63}, {0x9b407691d7fc44f8, 0x79e0de63425dcf1e},
	{0xc21094364dfb5636, 0x985915fc12f542e5}, {0xf294b943e17a2bc4, 0x3e6f5b7b17b2939e},
	{0x979cf3ca6cec5b5a, 0xa705992ceecf9c43}, {0xbd8430bd08277231, 0x50c6ff782a838354},
	{0xece53cec4a314ebd, 0xa4f8bf5635246429}, {0x940f4613ae5ed136, 0x871b7795e136be9a},
	{0xb913179899f68584, 0x28e2557b59846e40}, {0xe757dd7ec07426e5, 0x331aeada2fe589d0},
	{0x9096ea6f3848984f, 0x3ff0d2c85def7622}, {0xb4bca50b065abe63, 0x0fed077a756b53aa},
	{0xe1ebce4dc7f16dfb, 0xd3e8495912c62895}, {0x8d3360f09cf6e4bd, 0x64712dd7abbbd95d},
	{0xb080392cc4349dec, 0xbd8d794d96aacfb4}, {0xdca04777f541c567, 0xecf0d7a0fc5583a1},
	{0x89e42caaf9491b60, 0xf41686c49db57245}, {0xac5d37d5b79b6239, 0x311c2875c522ced6},
	{0xd77485cb25823ac7, 0x7d633293366b828c}, {0x86a8d39ef77164bc, 0xae5dff9c02033198},
	{0xa8530886b54dbdeb, 0xd9f57f830283fdfd}, {0xd267caa862a12d66, 0xd072df63c324fd7c},
	{0x8380dea93da4bc60, 0x4247cb9e59f71e6e}, {0xa46116538d0deb78, 0x52d9be85f074e609},
	{0xcd795be870516656, 0x67902e276c921f8c}, {0x806bd9714632dff6, 0x00ba1cd8a3db53b7},
	{0xa086cfcd97bf97f3, 0x80e8a40eccd228a5}, {0xc8a883c0fdaf7df0, 0x6122cd128006b2ce},
	{0xfad2a4b13d1b5d6c, 0x796b805720085f82}, {0x9cc3a6eec6311a63, 0xcbe3303674053bb1},
	{0xc3f490aa77bd60fc, 0xbedbfc4411068a9d}, {0xf4f1b4d515acb93b, 0xee92fb5515482d45},
	{0x991711052d8bf3c5, 0x751bdd152d4d1c4b}, {0xbf5cd54678eef0b6, 0xd262d45a78a0635e},
	{0xef340a98172aace4, 0x86fb897116c87c35}, {0x9580869f0e7aac0e, 0xd45d35e6ae3d4da1},
	{0xbae0a846d2195712, 0x8974836059cca10a}, {0xe998d258869facd7, 0x2bd1a438703fc94c},
	{0x91ff83775423cc06, 0x7b6306a34627ddd0}, {0xb67f6455292cbf08, 0x1a3bc84c17b1d543},
	{0xe41f3d6a7377eeca, 0x20caba5f1d9e4a94}, {0x8e938662882af53e, 0x547eb47b7282ee9d},
	{0xb23867fb2a35b28d, 0xe99e619a4f23aa44}, {0xdec681f9f4c31f31, 0x6405fa00e2ec94d5},
	{0x8b3c113c38f9f37e, 0xde83bc408dd3dd05}, {0xae0b158b4738705e, 0x9624ab50b148d446},
	{0xd98ddaee19068c76, 0x3badd624dd9b0958}, {0x87f8a8d4cfa417c9, 0xe54ca5d70a80e5d7},
	{0xa9f6d30a038d1dbc, 0x5e9fcf4ccd211f4d}, {0xd47487cc8470652b, 0x7647c32000696720},
	{0x84c8d4dfd2c63f3b, 0x29ecd9f40041e074}, {0xa5fb0a17c777cf09, 0xf468107100525891},
	{0xcf79cc9db955c2cc, 0x7182148d4066eeb5}, {0x81ac1fe293d599bf, 0xc6f14cd848405531},
	{0xa21727db38cb002f, 0xb8ada00e5a506a7d}, {0xca9cf1d206fdc03b, 0xa6d90811f0e4851d},
	{0xfd442e4688bd304a, 0x908f4a166d1da664}, {0x9e4a9cec15763e2e, 0x9a598e4e043287ff},
	{0xc5dd44271ad3cdba, 0x40eff1e1853f29fe}, {0xf7549530e188c128, 0xd12bee59e68ef47d},
	{0x9a94dd3e8cf578b9, 0x82bb74f8301958cf}, {0xc13a148e3032d6e7, 0xe36a52363c1faf02},
	{0xf18899b1bc3f8ca1, 0xdc44e6c3cb279ac2}, {0x96f5600f15a7b7e5, 0x29ab103a5ef8c0ba},
	{0xbcb2b812db11a5de, 0x7415d448f6b6f0e8}, {0xebdf661791d60f56, 0x111b495b3464ad22},
	{0x936b9fcebb25c995, 0xcab10dd900beec35}, {0xb84687c269ef3bfb, 0x3d5d514f40eea743},
	{0xe65829b3046b0afa, 0x0cb4a5a3112a5113}, {0x8ff71a0fe2c2e6dc, 0x47f0e785eaba72ac},
	{0xb3f4e093db73a093, 0x59ed216765690f57}, {0xe0f218b8d25088b8, 0x306869c13ec3532d},
	{0x8c974f7383725573, 0x1e414218c73a13fc}, {0xafbd2350644eeacf, 0xe5d1929ef90898fb},
	{0xdbac6c247d62a583, 0xdf45f746b74abf3a}, {0x894bc396ce5da772, 0x6b8bba8c328eb784},
	{0xab9eb47c81f5114f, 0x066ea92f3f326565}, {0xd686619ba27255a2, 0xc80a537b0efefebe},
	{0x8613fd0145877585, 0xbd06742ce95f5f37}, {0xa798fc4196e952e7, 0x2c48113823b73705},
	{0xd17f3b51fca3a7a0, 0xf75a15862ca504c6}, {0x82ef85133de648c4, 0x9a984d73dbe722fc},
	{0xa3ab66580d5fdaf5, 0xc13e60d0d2e0ebbb}, {0xcc963fee10b7d1b3, 0x318df905079926a9},
	{0xffbbcfe994e5c61f, 0xfdf17746497f7053}, {0x9fd561f1fd0f9bd3, 0xfeb6ea8bedefa634},
	{0xc7caba6e7c5382c8, 0xfe64a52ee96b8fc1}, {0xf9bd690a1b68637b, 0x3dfdce7aa3c673b1},
	{0x9c1661a651213e2d, 0x06bea10ca65c084f}, {0xc31bfa0fe5698db8, 0x486e494fcff30a63},
	{0xf3e2f893dec3f126, 0x5a89dba3c3efccfb}, {0x986ddb5c6b3a76b7, 0xf89629465a75e01d},
	{0xbe89523386091465, 0xf6bbb397f1135824}, {0xee2ba6c0678b597f, 0x746aa07ded582e2d},
	{0x94db483840b717ef, 0xa8c2a44eb4571cdd}, {0xba121a4650e4ddeb, 0x92f34d62616ce414},
	{0xe896a0d7e51e1566, 0x77b020baf9c81d18}, {0x915e2486ef32cd60, 0x0ace1474dc1d122f},
	{0xb5b5ada8aaff80b8, 0x0d819992132456bb}, {0xe3231912d5bf60e6, 0x10e1fff697ed6c6a},
	{0x8df5efabc5979c8f, 0xca8d3ffa1ef463c2}, {0xb1736b96b6fd83b3, 0xbd308ff8a6b17cb3},
	{0xddd0467c64bce4a0, 0xac7cb3f6d05ddbdf}, {0x8aa22c0dbef60ee4, 0x6bcdf07a423aa96c},
	{0xad4ab7112eb3929d, 0x86c16c98d2c953c7}, {0xd89d64d57a607744, 0xe871c7bf077ba8b8},
	{0x87625f056c7c4a8b, 0x11471cd764ad4973}, {0xa93af6c6c79b5d2d, 0xd598e40d3dd89bd0},
	{0xd389b47879823479, 0x4aff1d108d4ec2c4}, {0x843610cb4bf160cb, 0xcedf722a585139bb},
	{0xa54394fe1eedb8fe, 0xc2974eb4ee658829}, {0xce947a3da6a9273e, 0x733d226229feea33},
	{0x811ccc668829b887, 0x0806357d5a3f5260}, {0xa163ff802a3426a8, 0xca07c2dcb0cf26f8},
	{0xc9bcff6034c13052, 0xfc89b393dd02f0b6}, {0xfc2c3f3841f17c67, 0xbbac2078d443ace3},
	{0x9d9ba7832936edc0, 0xd54b944b84aa4c0e}, {0xc5029163f384a931, 0x0a9e795e65d4df12},
	{0xf64335bcf065d37d, 0x4d4617b5ff4a16d6}, {0x99ea0196163fa42e, 0x504bced1bf8e4e46},
	{0xc06481fb9bcf8d39, 0xe45ec2862f71e1d7}, {0xf07da27a82c37088, 0x5d767327bb4e5a4d},
	{0x964e858c91ba2655, 0x3a6a07f8d510f870}, {0xbbe226efb628afea, 0x890489f70a55368c},
	{0xeadab0aba3b2dbe5, 0x2b45ac74ccea842f}, {0x92c8ae6b464fc96f, 0x3b0b8bc90012929e},
	{0xb77ada0617e3bbcb, 0x09ce6ebb40173745}, {0xe55990879ddcaabd, 0xcc420a6a101d0516},
	{0x8f57fa54c2a9eab6, 0x9fa946824a12232e}, {0xb32df8e9f3546564, 0x47939822dc96abfa},
	{0xdff9772470297ebd, 0x59787e2b93bc56f8}, {0x8bfbea76c619ef36, 0x57eb4edb3c55b65b},
	{0xaefae51477a06b03, 0xede622920b6b23f2}, {0xdab99e59958885c4, 0xe95fab368e45ecee},
	{0x88b402f7fd75539b, 0x11dbcb0218ebb415}, {0xaae103b5fcd2a881, 0xd652bdc29f26a11a},
	{0xd59944a37c0752a2, 0x4be76d3346f04960}, {0x857fcae62d8493a5, 0x6f70a4400c562ddc},
	{0xa6dfbd9fb8e5b88e, 0xcb4ccd500f6bb953}, {0xd097ad07a71f26b2, 0x7e2000a41346a7a8},
	{0x825ecc24c873782f, 0x8ed400668c0c28c9}, {0xa2f67f2dfa90563b, 0x728900802f0f32fb},
	{0xcbb41ef979346bca, 0x4f2b40a03ad2ffba}, {0xfea126b7d78186bc, 0xe2f610c84987bfa9},
	{0x9f24b832e6b0f436, 0x0dd9ca7d2df4d7ca}, {0xc6ede63fa05d3143, 0x91503d1c79720dbc},
	{0xf8a95fcf88747d94, 0x75a44c6397ce912b}, {0x9b69dbe1b548ce7c, 0xc986afbe3ee11abb},
	{0xc24452da229b021b, 0xfbe85badce996169}, {0xf2d56790ab41c2a2, 0xfae27299423fb9c4},
	{0x97c560ba6b0919a5, 0xdccd879fc967d41b}, {0xbdb6b8e905cb600f, 0x5400e987bbc1c921},
	{0xed246723473e3813, 0x290123e9aab23b69}, {0x9436c0760c86e30b, 0xf9a0b6720aaf6522},
	{0xb94470938fa89bce, 0xf808e40e8d5b3e6a}, {0xe7958cb87392c2c2, 0xb60b1d1230b20e05},
	{0x90bd77f3483bb9b9, 0xb1c6f22b5e6f48c3}, {0xb4ecd5f01a4aa828, 0x1e38aeb6360b1af4},
	{0xe2280b6c20dd5232, 0x25c6da63c38de1b1}, {0x8d590723948a535f, 0x579c487e5a38ad0f},
	{0xb0af48ec79ace837, 0x2d835a9df0c6d852}, {0xdcdb1b2798182244, 0xf8e431456cf88e66},
	{0x8a08f0f8bf0f156b, 0x1b8e9ecb641b5900}, {0xac8b2d36eed2dac5, 0xe272467e3d222f40},
	{0xd7adf884aa879177, 0x5b0ed81dcc6abb10}, {0x86ccbb52ea94baea, 0x98e947129fc2b4ea},
	{0xa87fea27a539e9a5, 0x3f2398d747b36225}, {0xd29fe4b18e88640e, 0x8eec7f0d19a03aae},
	{0x83a3eeeef9153e89, 0x1953cf68300424ad}, {0xa48ceaaab75a8e2b, 0x5fa8c3423c052dd8},
	{0xcdb02555653131b6, 0x3792f412cb06794e}, {0x808e17555f3ebf11, 0xe2bbd88bbee40bd1},
	{0xa0b19d2ab70e6ed6, 0x5b6aceaeae9d0ec5}, {0xc8de047564d20a8b, 0xf245825a5a445276},
	{0xfb158592be068d2e, 0xeed6e2f0f0d56713}, {0x9ced737bb6c4183d, 0x55464dd69685606c},
	{0xc428d05aa4751e4c, 0xaa97e14c3c26b887}, {0xf53304714d9265df, 0xd53dd99f4b3066a9},
	{0x993fe2c6d07b7fab, 0xe546a8038efe402a}, {0xbf8fdb78849a5f96, 0xde98520472bdd034},
	{0xef73d256a5c0f77c, 0x963e66858f6d4441}, {0x95a8637627989aad, 0xdde7001379a44aa9},
	{0xbb127c53b17ec159, 0x5560c018580d5d53}, {0xe9d71b689dde71af, 0xaab8f01e6e10b4a7},
	{0x9226712162ab070d, 0xcab3961304ca70e9}, {0xb6b00d69bb55c8d1, 0x3d607b97c5fd0d23},
	{0xe45c10c42a2b3b05, 0x8cb89a7db77c506b}, {0x8eb98a7a9a5b04e3, 0x77f3608e92adb243},
	{0xb267ed1940f1c61c, 0x55f038b237591ed4}, {0xdf01e85f912e37a3, 0x6b6c46dec52f6689},
	{0x8b61313bbabce2c6, 0x2323ac4b3b3da016}, {0xae397d8aa96c1b77, 0xabec975e0a0d081b},
	{0xd9c7dced53c72255, 0x96e7bd358c904a22}, {0x881cea14545c7575, 0x7e50d64177da2e55},
	{0xaa242499697392d2, 0xdde50bd1d5d0b9ea}, {0xd4ad2dbfc3d07787, 0x955e4ec64b44e865},
	{0x84ec3c97da624ab4, 0xbd5af13bef0b113f}, {0xa6274bbdd0fadd61, 0xecb1ad8aeacdd58f},
	{0xcfb11ead453994ba, 0x67de18eda5814af3}, {0x81ceb32c4b43fcf4, 0x80eacf948770ced8},
	{0xa2425ff75e14fc31, 0xa1258379a94d028e}, {0xcad2f7f5359a3b3e, 0x096ee45813a04331},
	{0xfd87b5f28300ca0d, 0x8bca9d6e188853fd}, {0x9e74d1b791e07e48, 0x775ea264cf55347e},
	{0xc612062576589dda, 0x95364afe032a819e}, {0xf79687aed3eec551, 0x3a83ddbd83f52205},
	{0x9abe14cd44753b52, 0xc4926a9672793543}, {0xc16d9a0095928a27, 0x75b7053c0f178294},
	{0xf1c90080baf72cb1, 0x5324c68b12dd6339}, {0x971da05074da7bee, 0xd3f6fc16ebca5e04},
	{0xbce5086492111aea, 0x88f4bb1ca6bcf585}, {0xec1e4a7db69561a5, 0x2b31e9e3d06c32e6},
	{0x9392ee8e921d5d07, 0x3aff322e62439fd0}, {0xb877aa3236a4b449, 0x09befeb9fad487c3},
	{0xe69594bec44de15b, 0x4c2ebe687989a9b4}, {0x901d7cf73ab0acd9, 0x0f9d37014bf60a11},
	{0xb424dc35095cd80f, 0x538484c19ef38c95}, {0xe12e13424bb40e13, 0x2865a5f206b06fba},
	{0x8cbccc096f5088cb, 0xf93f87b7442e45d4}, {0xafebff0bcb24aafe, 0xf78f69a51539d749},
	{0xdbe6fecebdedd5be, 0xb573440e5a884d1c}, {0x89705f4136b4a597, 0x31680a88f8953031},
	{0xabcc77118461cefc, 0xfdc20d2b36ba7c3e}, {0xd6bf94d5e57a42bc, 0x3d32907604691b4d},
	{0x8637bd05af6c69b5, 0xa63f9a49c2c1b110}, {0xa7c5ac471b478423, 0x0fcf80dc33721d54},
	{0xd1b71758e219652b, 0xd3c36113404ea4a9}, {0x83126e978d4fdf3b, 0x645a1cac083126ea},
	{0xa3d70a3d70a3d70a, 0x3d70a3d70a3d70a4}, {0xcccccccccccccccc, 0xcccccccccccccccd},
	{0x8000000000000000, 0x0000000000000000}, {0xa000000000000000, 0x0000000000000000},
	{0xc800000000000000, 0x0000000000000000}, {0xfa00000000000000, 0x0000000000000000},
	{0x9c40000000000000, 0x0000000000000000}, {0xc350000000000000, 0x0000000000000000},
	{0xf424000000000000, 0x0000000000000000}, {0x9896800000000000, 0x0000000000000000},
	{0xbebc200000000000, 0x0000000000000000}, {0xee6b280000000000, 0x0000000000000000},
	{0x9502f90000000000, 0x0000000000000000}, {0xba43b74000000000, 0x0000000000000000},
	{0xe8d4a51000000000, 0x0000000000000000}, {0x9184e72a00000000, 0x0000000000000000},
	{0xb5e620f480000000, 0x0000000000000000}, {0xe35fa931a0000000, 0x0000000000000000},
	{0x8e1bc9bf04000000, 0x0000000000000000}, {0xb1a2bc2ec5000000, 0x0000000000000000},
	{0xde0b6b3a76400000, 0x0000000000000000}, {0x8ac7230489e80000, 0x0000000000000000},
	{0xad78ebc5ac620000, 0x0000000000000000}, {0xd8d726b7177a8000, 0x0000000000000000},
	{0x878678326eac9000, 0x0000000000000000}, {0xa968163f0a57b400, 0x0000000000000000},
	{0xd3c21bcecceda100, 0x0000000000000000}, {0x84595161401484a0, 0x0000000000000000},
	{0xa56fa5b99019a5c8, 0x0000000000000000}, {0xcecb8f27f4200f3a, 0x0000000000000000},
	{0x813f3978f8940984, 0x4000000000000000}, {0xa18f07d736b90be5, 0x5000000000000000},
	{0xc9f2c9cd04674ede, 0xa400000000000000}, {0xfc6f7c4045812296, 0x4d00000000000000},
	{0x9dc5ada82b70b59d, 0xf020000000000000}, {0xc5371912364ce305, 0x6c28000000000000},
	{0xf684df56c3e01bc6, 0xc732000000000000}, {0x9a130b963a6c115c, 0x3c7f400000000000},
	{0xc097ce7bc90715b3, 0x4b9f100000000000}, {0xf0bdc21abb48db20, 0x1e86d40000000000},
	{0x96769950b50d88f4, 0x1314448000000000}, {0xbc143fa4e250eb31, 0x17d955a000000000},
	{0xeb194f8e1ae525fd, 0x5dcfab0800000000}, {0x92efd1b8d0cf37be, 0x5aa1cae500000000},
	{0xb7abc627050305ad, 0xf14a3d9e40000000}, {0xe596b7b0c643c719, 0x6d9ccd05d0000000},
	{0x8f7e32ce7bea5c6f, 0xe4820023a2000000}, {0xb35dbf821ae4f38b, 0xdda2802c8a800000},
	{0xe0352f62a19e306e, 0xd50b2037ad200000}, {0x8c213d9da502de45, 0x4526f422cc340000},
	{0xaf298d050e4395d6, 0x9670b12b7f410000}, {0xdaf3f04651d47b4c, 0x3c0cdd765f114000},
	{0x88d8762bf324cd0f, 0xa5880a69fb6ac800}, {0xab0e93b6efee0053, 0x8eea0d047a457a00},
	{0xd5d238a4abe98068, 0x72a4904598d6d880}, {0x85a36366eb71f041, 0x47a6da2b7f864750},
	{0xa70c3c40a64e6c51, 0x999090b65f67d924}, {0xd0cf4b50cfe20765, 0xfff4b4e3f741cf6d},
	{0x82818f1281ed449f, 0xbff8f10e7a8921a4}, {0xa321f2d7226895c7, 0xaff72d52192b6a0d},
	{0xcbea6f8ceb02bb39, 0x9bf4f8a69f764490}, {0xfee50b7025c36a08, 0x02f236d04753d5b4},
	{0x9f4f2726179a2245, 0x01d762422c946590}, {0xc722f0ef9d80aad6, 0x424d3ad2b7b97ef5},
	{0xf8ebad2b84e0d58b, 0xd2e0898765a7deb2}, {0x9b934c3b330c8577, 0x63cc55f49f88eb2f},
	{0xc2781f49ffcfa6d5, 0x3cbf6b71c76b25fb}, {0xf316271c7fc3908a, 0x8bef464e3945ef7a},
	{0x97edd871cfda3a56, 0x97758bf0e3cbb5ac}, {0xbde94e8e43d0c8ec, 0x3d52eeed1cbea317},
	{0xed63a231d4c4fb27, 0x4ca7aaa863ee4bdd}, {0x945e455f24fb1cf8, 0x8fe8caa93e74ef6a},
	{0xb975d6b6ee39e436, 0xb3e2fd538e122b44}, {0xe7d34c64a9c85d44, 0x60dbbca87196b616},
	{0x90e40fbeea1d3a4a, 0xbc8955e946fe31cd}, {0xb51d13aea4a488dd, 0x6babab6398bdbe41},
	{0xe264589a4dcdab14, 0xc696963c7eed2dd1}, {0x8d7eb76070a08aec, 0xfc1e1de5cf543ca2},
	{0xb0de65388cc8ada8, 0x3b25a55f43294bcb}, {0xdd15fe86affad912, 0x49ef0eb713f39ebe},
	{0x8a2dbf142dfcc7ab, 0x6e3569326c784337}, {0xacb92ed9397bf996, 0x49c2c37f07965404},
	{0xd7e77a8f87daf7fb, 0xdc33745ec97be906}, {0x86f0ac99b4e8dafd, 0x69a028bb3ded71a3},
	{0xa8acd7c0222311bc, 0xc40832ea0d68ce0c}, {0xd2d80db02aabd62b, 0xf50a3fa490c30190},
	{0x83c7088e1aab65db, 0x792667c6da79e0fa}, {0xa4b8cab1a1563f52, 0x577001b891185938},
	{0xcde6fd5e09abcf26, 0xed4c0226b55e6f86}, {0x80b05e5ac60b6178, 0x544f8158315b05b4},
	{0xa0dc75f1778e39d6, 0x696361ae3db1c721}, {0xc913936dd571c84c, 0x03bc3a19cd1e38e9},
	{0xfb5878494ace3a5f, 0x04ab48a04065c723}, {0x9d174b2dcec0e47b, 0x62eb0d64283f9c76},
	{0xc45d1df942711d9a, 0x3ba5d0bd324f8394}, {0xf5746577930d6500, 0xca8f44ec7ee36479},
	{0x9968bf6abbe85f20, 0x7e998b13cf4e1ecb}, {0xbfc2ef456ae276e8, 0x9e3fedd8c321a67e},
	{0xefb3ab16c59b14a2, 0xc5cfe94ef3ea101e}, {0x95d04aee3b80ece5, 0xbba1f1d158724a12},
	{0xbb445da9ca61281f, 0x2a8a6e45ae8edc97}, {0xea1575143cf97226, 0xf52d09d71a3293bd},
	{0x924d692ca61be758, 0x593c2626705f9c56}, {0xb6e0c377cfa2e12e, 0x6f8b2fb00c77836c},
	{0xe498f455c38b997a, 0x0b6dfb9c0f956447}, {0x8edf98b59a373fec, 0x4724bd4189bd5eac},
	{0xb2977ee300c50fe7, 0x58edec91ec2cb657}, {0xdf3d5e9bc0f653e1, 0x2f2967b66737e3ed},
	{0x8b865b215899f46c, 0xbd79e0d20082ee74}, {0xae67f1e9aec07187, 0xecd8590680a3aa11},
	{0xda01ee641a708de9, 0xe80e6f4820cc9495}, {0x884134fe908658b2, 0x3109058d147fdcdd},
	{0xaa51823e34a7eede, 0xbd4b46f0599fd415}, {0xd4e5e2cdc1d1ea96, 0x6c9e18ac7007c91a},
	{0x850fadc09923329e, 0x03e2cf6bc604ddb0}, {0xa6539930bf6bff45, 0x84db8346b786151c},
	{0xcfe87f7cef46ff16, 0xe612641865679a63}, {0x81f14fae158c5f6e, 0x4fcb7e8f3f60c07e},
	{0xa26da3999aef7749, 0xe3be5e330f38f09d}, {0xcb090c8001ab551c, 0x5cadf5bfd3072cc5},
	{0xfdcb4fa002162a63, 0x73d9732fc7c8f7f6}, {0x9e9f11c4014dda7e, 0x2867e7fddcdd9afa},
	{0xc646d63501a1511d, 0xb281e1fd541501b8}, {0xf7d88bc24209a565, 0x1f225a7ca91a4226},
	{0x9ae757596946075f, 0x3375788de9b06958}, {0xc1a12d2fc3978937, 0x0052d6b1641c83ae},
	{0xf209787bb47d6b84, 0xc0678c5dbd23a49a}, {0x9745eb4d50ce6332, 0xf840b7ba963646e0},
	{0xbd176620a501fbff, 0xb650e5a93bc3d898}, {0xec5d3fa8ce427aff, 0xa3e51f138ab4cebe},
	{0x93ba47c980e98cdf, 0xc66f336c36b10137}, {0xb8a8d9bbe123f017, 0xb80b0047445d4184},
	{0xe6d3102ad96cec1d, 0xa60dc059157491e5}, {0x9043ea1ac7e41392, 0x87c89837ad68db2f},
	{0xb454e4a179dd1877, 0x29babe4598c311fb}, {0xe16a1dc9d8545e94, 0xf4296dd6fef3d67a},
	{0x8ce2529e2734bb1d, 0x1899e4a65f58660c}, {0xb01ae745b101e9e4, 0x5ec05dcff72e7f8f},
	{0xdc21a1171d42645d, 0x76707543f4fa1f73}, {0x899504ae72497eba, 0x6a06494a791c53a8},
	{0xabfa45da0edbde69, 0x0487db9d17636892}, {0xd6f8d7509292d603, 0x45a9d2845d3c42b6},
	{0x865b86925b9bc5c2, 0x0b8a2392ba45a9b2}, {0xa7f26836f282b732, 0x8e6cac7768d7141e},
	{0xd1ef0244af2364ff, 0x3207d795430cd926}, {0x8335616aed761f1f, 0x7f44e6bd49e807b8},
	{0xa402b9c5a8d3a6e7, 0x5f16206c9c6209a6}, {0xcd036837130890a1, 0x36dba887c37a8c0f},
	{0x802221226be55a64, 0xc2494954da2c9789}, {0xa02aa96b06deb0fd, 0xf2db9baa10b7bd6c},
	{0xc83553c5c8965d3d, 0x6f92829494e5acc7}, {0xfa42a8b73abbf48c, 0xcb772339ba1f17f9},
	{0x9c69a97284b578d7, 0xff2a760414536efb}, {0xc38413cf25e2d70d, 0xfef5138519684aba},
	{0xf46518c2ef5b8cd1, 0x7eb258665fc25d69}, {0x98bf2f79d5993802, 0xef2f773ffbd97a61},
	{0xbeeefb584aff8603, 0xaafb550ffacfd8fa}, {0xeeaaba2e5dbf6784, 0x95ba2a53f983cf38},
	{0x952ab45cfa97a0b2, 0xdd945a747bf26183}, {0xba756174393d88df, 0x94f971119aeef9e4},
	{0xe912b9d1478ceb17, 0x7a37cd5601aab85d}, {0x91abb422ccb812ee, 0xac62e055c10ab33a},
	{0xb616a12b7fe617aa, 0x577b986b314d6009}, {0xe39c49765fdf9d94, 0xed5a7e85fda0b80b},
	{0x8e41ade9fbebc27d, 0x14588f13be847307}, {0xb1d219647ae6b31c, 0x596eb2d8ae258fc8},
	{0xde469fbd99a05fe3, 0x6fca5f8ed9aef3bb}, {0x8aec23d680043bee, 0x25de7bb9480d5854},
	{0xada72ccc20054ae9, 0xaf561aa79a10ae6a}, {0xd910f7ff28069da4, 0x1b2ba1518094da04},
	{0x87aa9aff79042286, 0x90fb44d2f05d0842}, {0xa99541bf57452b28, 0x353a1607ac744a53},
	{0xd3fa922f2d1675f2, 0x42889b8997915ce8}, {0x847c9b5d7c2e09b7, 0x69956135febada11},
	{0xa59bc234db398c25, 0x43fab9837e699095}, {0xcf02b2c21207ef2e, 0x94f967e45e03f4bb},
	{0x8161afb94b44f57d, 0x1d1be0eebac278f5}, {0xa1ba1ba79e1632dc, 0x6462d92a69731732},
	{0xca28a291859bbf93, 0x7d7b8f7503cfdcfe}, {0xfcb2cb35e702af78, 0x5cda735244c3d43e},
	{0x9defbf01b061adab, 0x3a0888136afa64a7}, {0xc56baec21c7a1916, 0x088aaa1845b8fdd0},
	{0xf6c69a72a3989f5b, 0x8aad549e57273d45}, {0x9a3c2087a63f6399, 0x36ac54e2f678864b},
	{0xc0cb28a98fcf3c7f, 0x84576a1bb416a7dd}, {0xf0fdf2d3f3c30b9f, 0x656d44a2a11c51d5},
	{0x969eb7c47859e743, 0x9f644ae5a4b1b325}, {0xbc4665b596706114, 0x873d5d9f0dde1fee},
	{0xeb57ff22fc0c7959, 0xa90cb506d155a7ea}, {0x9316ff75dd87cbd8, 0x09a7f12442d588f2},
	{0xb7dcbf5354e9bece, 0x0c11ed6d538aeb2f}, {0xe5d3ef282a242e81, 0x8f1668c8a86da5fa},
	{0x8fa475791a569d10, 0xf96e017d694487bc}, {0xb38d92d760ec4455, 0x37c981dcc395a9ac},
	{0xe070f78d3927556a, 0x85bbe253f47b1417}, {0x8c469ab843b89562, 0x93956d7478ccec8e},
	{0xaf58416654a6babb, 0x387ac8d1970027b2}, {0xdb2e51bfe9d0696a, 0x06997b05fcc0319e},
	{0x88fcf317f22241e2, 0x441fece3bdf81f03}, {0xab3c2fddeeaad25a, 0xd527e81cad7626c3},
	{0xd60b3bd56a5586f1, 0x8a71e223d8d3b074}, {0x85c7056562757456, 0xf6872d5667844e49},
	{0xa738c6bebb12d16c, 0xb428f8ac016561db}, {0xd106f86e69d785c7, 0xe13336d701beba52},
	{0x82a45b450226b39c, 0xecc0024661173473}, {0xa34d721642b06084, 0x27f002d7f95d0190},
	{0xcc20ce9bd35c78a5, 0x31ec038df7b441f4}, {0xff290242c83396ce, 0x7e67047175a15271},
	{0x9f79a169bd203e41, 0x0f0062c6e984d386}, {0xc75809c42c684dd1, 0x52c07b78a3e60868},
	{0xf92e0c3537826145, 0xa7709a56ccdf8a82}, {0x9bbcc7a142b17ccb, 0x88a66076400bb691},
	{0xc2abf989935ddbfe, 0x6acff893d00ea435}, {0xf356f7ebf83552fe, 0x0583f6b8c4124d43},
	{0x98165af37b2153de, 0xc3727a337a8b704a}, {0xbe1bf1b059e9a8d6, 0x744f18c0592e4c5c},
	{0xeda2ee1c7064130c, 0x1162def06f79df73}, {0x9485d4d1c63e8be7, 0x8addcb5645ac2ba8},
	{0xb9a74a0637ce2ee1, 0x6d953e2bd7173692}, {0xe8111c87c5c1ba99, 0xc8fa8db6ccdd0437},
	{0x910ab1d4db9914a0, 0x1d9c9892400a22a2}, {0xb54d5e4a127f59c8, 0x2503beb6d00cab4b},
	{0xe2a0b5dc971f303a, 0x2e44ae64840fd61d}, {0x8da471a9de737e24, 0x5ceaecfed289e5d2},
	{0xb10d8e1456105dad, 0x7425a83e872c5f47}, {0xdd50f1996b947518, 0xd12f124e28f77719},
	{0x8a5296ffe33cc92f, 0x82bd6b70d99aaa6f}, {0xace73cbfdc0bfb7b, 0x636cc64d1001550b},
	{0xd8210befd30efa5a, 0x3c47f7e05401aa4e}, {0x8714a775e3e95c78, 0x65acfaec34810a71},
	{0xa8d9d1535ce3b396, 0x7f1839a741a14d0d}, {0xd31045a8341ca07c, 0x1ede48111209a050},
	{0x83ea2b892091e44d, 0x934aed0aab460432}, {0xa4e4b66b68b65d60, 0xf81da84d5617853f},
	{0xce1de40642e3f4b9, 0x36251260ab9d668e}, {0x80d2ae83e9ce78f3, 0xc1d72b7c6b426019},
	{0xa1075a24e4421730, 0xb24cf65b8612f81f}, {0xc94930ae1d529cfc, 0xdee033f26797b627},
	{0xfb9b7cd9a4a7443c, 0x169840ef017da3b1}, {0x9d412e0806e88aa5, 0x8e1f289560ee864e},
	{0xc491798a08a2ad4e, 0xf1a6f2bab92a27e2}, {0xf5b5d7ec8acb58a2, 0xae10af696774b1db},
	{0x9991a6f3d6bf1765, 0xacca6da1e0a8ef29}, {0xbff610b0cc6edd3f, 0x17fd090a58d32af3},
	{0xeff394dcff8a948e, 0xddfc4b4cef07f5b0}, {0x95f83d0a1fb69cd9, 0x4abdaf101564f98e},
	{0xbb764c4ca7a4440f, 0x9d6d1ad41abe37f1}, {0xea53df5fd18d5513, 0x84c86189216dc5ed},
	{0x92746b9be2f8552c, 0x32fd3cf5b4e49bb4}, {0xb7118682dbb66a77, 0x3fbc8c33221dc2a1},
	{0xe4d5e82392a40515, 0x0fabaf3feaa5334a}, {0x8f05b1163ba6832d, 0x29cb4d87f2a7400e},
	{0xb2c71d5bca9023f8, 0x743e20e9ef511012}, {0xdf78e4b2bd342cf6, 0x914da9246b255416},
	{0x8bab8eefb6409c1a, 0x1ad089b6c2f7548e}, {0xae9672aba3d0c320, 0xa184ac2473b529b1},
	{0xda3c0f568cc4f3e8, 0xc9e5d72d90a2741e}, {0x8865899617fb1871, 0x7e2fa67c7a658892},
	{0xaa7eebfb9df9de8d, 0xddbb901b98feeab7}, {0xd51ea6fa85785631, 0x552a74227f3ea565},
	{0x8533285c936b35de, 0xd53a88958f87275f}, {0xa67ff273b8460356, 0x8a892abaf368f137},
	{0xd01fef10a657842c, 0x2d2b7569b0432d85}, {0x8213f56a67f6b29b, 0x9c3b29620e29fc73},
	{0xa298f2c501f45f42, 0x8349f3ba91b47b8f}, {0xcb3f2f7642717713, 0x241c70a936219a73},
	{0xfe0efb53d30dd4d7, 0xed238cd383aa0110}, {0x9ec95d1463e8a506, 0xf4363804324a40aa},
	{0xc67bb4597ce2ce48, 0xb143c6053edcd0d5}, {0xf81aa16fdc1b81da, 0xdd94b7868e94050a},
	{0x9b10a4e5e9913128, 0xca7cf2b4191c8326}, {0xc1d4ce1f63f57d72, 0xfd1c2f611f63a3f0},
	{0xf24a01a73cf2dccf, 0xbc633b39673c8cec}, {0x976e41088617ca01, 0xd5be0503e085d813},
	{0xbd49d14aa79dbc82, 0x4b2d8644d8a74e18}, {0xec9c459d51852ba2, 0xddf8e7d60ed1219e},
	{0x93e1ab8252f33b45, 0xcabb90e5c942b503}, {0xb8da1662e7b00a17, 0x3d6a751f3b936243},
	{0xe7109bfba19c0c9d, 0x0cc512670a783ad4}, {0x906a617d450187e2, 0x27fb2b80668b24c5},
	{0xb484f9dc9641e9da, 0xb1f9f660802dedf6}, {0xe1a63853bbd26451, 0x5e7873f8a0396973},
	{0x8d07e33455637eb2, 0xdb0b487b6423e1e8}, {0xb049dc016abc5e5f, 0x91ce1a9a3d2cda62},
	{0xdc5c5301c56b75f7, 0x7641a140cc7810fb}, {0x89b9b3e11b6329ba, 0xa9e904c87fcb0a9d},
	{0xac2820d9623bf429, 0x546345fa9fbdcd44}, {0xd732290fbacaf133, 0xa97c177947ad4095},
	{0x867f59a9d4bed6c0, 0x49ed8eabcccc485d}, {0xa81f301449ee8c70, 0x5c68f256bfff5a74},
	{0xd226fc195c6a2f8c, 0x73832eec6fff3111}, {0x83585d8fd9c25db7, 0xc831fd53c5ff7eab},
	{0xa42e74f3d032f525, 0xba3e7ca8b77f5e55}, {0xcd3a1230c43fb26f, 0x28ce1bd2e55f35eb},
	{0x80444b5e7aa7cf85, 0x7980d163cf5b81b3}, {0xa0555e361951c366, 0xd7e105bcc332621f},
	{0xc86ab5c39fa63440, 0x8dd9472bf3fefaa7}, {0xfa856334878fc150, 0xb14f98f6f0feb951},
	{0x9c935e00d4b9d8d2, 0x6ed1bf9a569f33d3}, {0xc3b8358109e84f07, 0x0a862f80ec4700c8},
	{0xf4a642e14c6262c8, 0xcd27bb612758c0fa}, {0x98e7e9cccfbd7dbd, 0x8038d51cb897789c},
	{0xbf21e44003acdd2c, 0xe0470a63e6bd56c3}, {0xeeea5d5004981478, 0x1858ccfce06cac74},
	{0x95527a5202df0ccb, 0x0f37801e0c43ebc8}, {0xbaa718e68396cffd, 0xd30560258f54e6ba},
	{0xe950df20247c83fd, 0x47c6b82ef32a2069}, {0x91d28b7416cdd27e, 0x4cdc331d57fa5441},
	{0xb6472e511c81471d, 0xe0133fe4adf8e952}, {0xe3d8f9e563a198e5, 0x58180fddd97723a6},
	{0x8e679c2f5e44ff8f, 0x570f09eaa7ea7648}, {0xb201833b35d63f73, 0x2cd2cc6551e513da},
	{0xde81e40a034bcf4f, 0xf8077f7ea65e58d1}, {0x8b112e86420f6191, 0xfb04afaf27faf782},
	{0xadd57a27d29339f6, 0x79c5db9af1f9b563}, {0xd94ad8b1c7380874, 0x18375281ae7822bc},
	{0x87cec76f1c830548, 0x8f2293910d0b15b5}, {0xa9c2794ae3a3c69a, 0xb2eb3875504ddb22},
	{0xd433179d9c8cb841, 0x5fa60692a46151eb}, {0x849feec281d7f328, 0xdbc7c41ba6bcd333},
	{0xa5c7ea73224deff3, 0x12b9b522906c0800}, {0xcf39e50feae16bef, 0xd768226b34870a00},
	{0x81842f29f2cce375, 0xe6a1158300d46640}, {0xa1e53af46f801c53, 0x60495ae3c1097fd0},
	{0xca5e89b18b602368, 0x385bb19cb14bdfc4}, {0xfcf62c1dee382c42, 0x46729e03dd9ed7b5},
	{0x9e19db92b4e31ba9, 0x6c07a2c26a8346d1}, {0xc5a05277621be293, 0xc7098b7305241885},
	{0xf70867153aa2db38, 0xb8cbee4fc66d1ea7}, {0x9a65406d44a5c903, 0x737f74f1dc043328},
	{0xc0fe908895cf3b44, 0x505f522e53053ff2}, {0xf13e34aabb430a15, 0x647726b9e7c68fef},
	{0x96c6e0eab509e64d, 0x5eca783430dc19f5}, {0xbc789925624c5fe0, 0xb67d16413d132072},
	{0xeb96bf6ebadf77d8, 0xe41c5bd18c57e88f}, {0x933e37a534cbaae7, 0x8e91b962f7b6f159},
	{0xb80dc58e81fe95a1, 0x723627bbb5a4adb0}, {0xe61136f2227e3b09, 0xcec3b1aaa30dd91c},
	{0x8fcac257558ee4e6, 0x213a4f0aa5e8a7b1}, {0xb3bd72ed2af29e1f, 0xa988e2cd4f62d19d},
	{0xe0accfa875af45a7, 0x93eb1b80a33b8605}, {0x8c6c01c9498d8b88, 0xbc72f130660533c3},
	{0xaf87023b9bf0ee6a, 0xeb8fad7c7f8680b4}, {0xdb68c2ca82ed2a05, 0xa67398db9f6820e1},
	{0x892179be91d43a43, 0x88083f8943a1148c}, {0xab69d82e364948d4, 0x6a0a4f6b948959b0},
	{0xd6444e39c3db9b09, 0x848ce34679abb01c}, {0x85eab0e41a6940e5, 0xf2d80e0c0c0b4e11},
	{0xa7655d1d2103911f, 0x6f8e118f0f0e2195}, {0xd13eb46469447567, 0x4b7195f2d2d1a9fb},
}

// ofdXMLAttrSafe 标记可直接整段写出而无需XML转义的ASCII安全字节
var ofdXMLAttrSafe = func() [256]uint8 {
	var table [256]uint8
	for i := 0x20; i < 0x80; i++ {
		table[i] = 1
	}
	table['&'] = 0
	table['<'] = 0
	table['>'] = 0
	table['"'] = 0
	table['\''] = 0
	return table
}()

// ErrSaveTarget 表示编辑器尚未绑定保存目标
var ErrSaveTarget = errors.New("save target is not set")

// ErrSaveConflict 表示保存目标在打开或最近保存后被其他操作修改
var ErrSaveConflict = basefile.ErrChanged

// ErrSaveBusy 表示保存目标已有其他写入事务
var ErrSaveBusy = basefile.ErrBusy

// outputBufWriterPool 复用256KiB输出缓冲写入器，归还前重置为io.Discard防止滞留底层流引用
var outputBufWriterPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(io.Discard, 256<<10)
	},
}

// ofdXMLPool 复用XML编码器及其内部缓冲区与属性切片
var ofdXMLPool = sync.Pool{
	New: func() any {
		x := &ofdXML{attrs: make(ofdAttrs, 0, 24)}
		x.ownedBuf.Grow(4096)
		return x
	},
}

// writeNewPageBufPool 复用流式写出单页XML时的临时字节缓冲
var writeNewPageBufPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// Output 创建完整文档的输出事务，可用于文件或远程存储
// 实现需支持并发调用Begin，按目标协调并发写入并校验版本冲突
// Begin失败时由实现释放资源；事务持有ctx，提交前应检查取消状态
type Output interface {
	Begin(ctx context.Context) (WriteTransaction, error)
}

// WriteTransaction 暂存文档并提交完整内容，不直接覆盖已提交版本
// Commit成功后释放资源并更新目标版本；失败时不得自动重试提交
// Abort释放未提交资源且可重复调用，不撤销已提交内容
// 远程提交结果不确定时，由实现返回可识别错误并重新确认目标版本
type WriteTransaction interface {
	io.Writer
	Commit() error
	Abort() error
}

// fileOutput 使用本地文件事务保存文档
type fileOutput struct {
	target *basefile.Target
}

// editorSnapshotArchive 复用独立压缩包，超预算时仅在已有快照存活期间共享
type editorSnapshotArchive struct {
	files    []*zip.File
	archive  weak.Pointer[zip.Reader]
	retained *renderCache[int, *zip.Reader]
}

// snapshotTempHandle 管理溢出快照临时文件的并发读取、可选一次性密流加解密与原子防双关清理
type snapshotTempHandle struct {
	closed atomic.Bool
	mu     sync.RWMutex
	file   *os.File
	name   string
	key    []byte
	nonce  [8]byte
	block  cipher.Block
}

// snapshotReaderAt 封装快照随机读取器作为ZIP条目共同持有的底层ReaderAt对象
type snapshotReaderAt struct {
	buf *editorSnapshotBuffer
}

// editorSnapshotBuffer 分块保存压缩数据，超预算时自动溢出至临时文件并支持并发随机读取
type editorSnapshotBuffer struct {
	chunks       [][]byte
	size         int64
	spillLimit   int64
	encryptSpill bool
	temp         *snapshotTempHandle
	err          error
}

// editorProgress 编辑与保存阶段的进度回调，nil表示不回报进度
type editorProgress func(stage string, completed, total int) error

// ofdCountingWriter 记录实际输出字节数
type ofdCountingWriter struct {
	writer io.Writer
	count  int64
}

// ofdXML 使用标准ofd命名空间写出XML
type ofdXML struct {
	w           io.Writer
	buf         *bytes.Buffer
	ownedBuf    bytes.Buffer
	direct      bool
	references  *editorReferenceScan
	glyphRemaps map[string]map[uint16]uint16
	ctx         context.Context
	attrs       ofdAttrs
	ctxOps      uint32
	err         error
}

// ofdAttrs OFD节点属性
type ofdAttrs []xml.Attr

// editorResourceSelection 保存单次输出中同一编辑快照的资源筛选结果
type editorResourceSelection struct {
	owner         *Editor
	fonts, images []editorResource
	spaces        []ColorSpace
	files         map[string]bool
	extra         map[string][]byte
}

// ofdParallelPageResult 保存单页并行XML编码、引用扫描与Deflate预压缩结果
type ofdParallelPageResult struct {
	name   string
	staged *editorStagedPage
	scan   *editorReferenceScan
	err    error
}

// resetFlateWriter 统一兼容标准库flate.Writer与gfxgo.FlateWriter流式压缩接口
type resetFlateWriter interface {
	io.WriteCloser
	Reset(io.Writer)
}

// pdfStreamOFDSink 管理oneShot PDF转OFD的带模板页动态流式ZIP写出，逐页剥离公共模板、压写并即时释放AST
type pdfStreamOFDSink struct {
	writer           io.Writer
	counting         *ofdCountingWriter
	buffered         io.Writer
	bw               *bufio.Writer
	archive          *zip.Writer
	pipeline         *zipParallelWriter
	streamedPages    map[string]bool
	pendingPages     []int
	seenEdge         map[editorTemplateObjectKey]int
	seenEdgeOrder    []editorTemplateObjectKey
	activeTpls       map[editorTemplateObjectKey]string
	usedIDs          map[string]bool
	fontUsage        map[string]*editorFontUsage
	fontMapped       map[string]bool
	hasNested        bool
	lastPageXMLBytes int
	xmlBuf           bytes.Buffer
	closed           bool
}

// acquireDefaultDeflater 从gfxgo全局强热池借用默认级别DEFLATE压缩器
// 入参: writer 目标输出流
// 返回: *gfxgo.FlateWriter 压缩器
func acquireDefaultDeflater(writer io.Writer) *gfxgo.FlateWriter {
	return gfxgo.AcquireFlateWriter(writer, 6)
}

// releaseDefaultDeflater 将默认级别DEFLATE压缩器归还gfxgo全局强热池
// 入参: w 待归还压缩器
func releaseDefaultDeflater(w *gfxgo.FlateWriter) {
	gfxgo.ReleaseFlateWriter(w)
}

// NewFileOutput 创建本地保存目标并记录当前文件状态，不创建或修改文件
// 同一目标应复用返回值，以便后续保存检测外部修改
// 替换前比较文件标识、大小和修改时间，不提供跨进程排他锁
// 入参: name 文件路径
// 返回: Output 保存目标, error 路径或文件状态错误
func NewFileOutput(name string) (Output, error) {
	target, err := basefile.NewTarget(name)
	if err != nil {
		return nil, err
	}
	return &fileOutput{target: target}, nil
}

// isMemoryOutputWriter 判断目标输出流剥离计数与取消包装后是否为纯内存或已缓冲写入器
// 入参: writer 目标输出流
// 返回: bool 是否无需额外包装256KiB缓冲
func isMemoryOutputWriter(writer io.Writer) bool {
	for {
		switch w := writer.(type) {
		case *bufio.Writer, *bytes.Buffer:
			return true
		case *ofdCountingWriter:
			writer = w.writer
		case convertWriter:
			writer = w.writer
		case *convertWriter:
			writer = w.writer
		default:
			return writer == io.Discard
		}
	}
}

// wrapBufferedOutput 为非缓冲输出流包装256KiB写入缓冲，降低小块写入系统调用
// 入参: writer 目标输出流
// 返回: io.Writer 包装后输出流, *bufio.Writer 需在结束时刷新的缓冲写入器
func wrapBufferedOutput(writer io.Writer) (io.Writer, *bufio.Writer) {
	if isMemoryOutputWriter(writer) {
		return writer, nil
	}
	bw := bufio.NewWriterSize(writer, 256<<10)
	return bw, bw
}

// acquireBufferedOutput 从对象池借用256KiB输出缓冲写入器，纯内存或已缓冲流直接透传
// 入参: writer 目标输出流
// 返回: io.Writer 包装后输出流, *bufio.Writer 待刷新与归还的缓冲写入器
func acquireBufferedOutput(writer io.Writer) (io.Writer, *bufio.Writer) {
	if isMemoryOutputWriter(writer) {
		return writer, nil
	}
	bw := outputBufWriterPool.Get().(*bufio.Writer)
	bw.Reset(writer)
	return bw, bw
}

// releaseBufferedOutput 清除底层流引用并将缓冲写入器归还对象池
// 入参: bw 待归还缓冲写入器
func releaseBufferedOutput(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(io.Discard)
	outputBufWriterPool.Put(bw)
}

// acquireOFDXML 从对象池借用XML编码器，目标为*bytes.Buffer时直写以消除二次拷贝
// 入参: writer 输出流, withHeader 是否写入XML声明头
// 返回: *ofdXML 编码器
func acquireOFDXML(writer io.Writer, withHeader bool) *ofdXML {
	x := ofdXMLPool.Get().(*ofdXML)
	x.w = writer
	x.references = nil
	x.glyphRemaps = nil
	x.ctx = nil
	x.ctxOps = 0
	x.err = nil
	x.attrs = x.attrs[:0]
	if target, ok := writer.(*bytes.Buffer); ok {
		x.buf = target
		x.direct = true
		if target.Cap() < 4096 {
			target.Grow(4096)
		}
	} else {
		x.ownedBuf.Reset()
		if x.ownedBuf.Cap() < 4096 {
			x.ownedBuf.Grow(4096)
		}
		x.buf = &x.ownedBuf
		x.direct = false
	}
	if withHeader {
		x.buf.WriteString(xml.Header)
	}
	return x
}

// releaseOFDXML 清理引用并将XML编码器归还对象池
// 入参: x 待归还编码器
func releaseOFDXML(x *ofdXML) {
	if x == nil {
		return
	}
	x.w = nil
	x.buf = nil
	x.direct = false
	x.references = nil
	x.glyphRemaps = nil
	x.ctx = nil
	x.ctxOps = 0
	x.err = nil
	if cap(x.attrs) > 128 {
		x.attrs = nil
	} else {
		clear(x.attrs[:cap(x.attrs)])
		x.attrs = x.attrs[:0]
	}
	if x.ownedBuf.Cap() > 256<<10 {
		x.ownedBuf = bytes.Buffer{}
	} else {
		x.ownedBuf.Reset()
	}
	ofdXMLPool.Put(x)
}

// newOFDXML 创建XML编码器
// 入参: writer 输出流
// 返回: *ofdXML 编码器
func newOFDXML(writer io.Writer) *ofdXML {
	x := &ofdXML{w: writer}
	if target, ok := writer.(*bytes.Buffer); ok {
		x.buf = target
		x.direct = true
		if target.Cap() < 4096 {
			target.Grow(4096)
		}
	} else {
		x.ownedBuf.Grow(4096)
		x.buf = &x.ownedBuf
	}
	x.buf.WriteString(xml.Header)
	return x
}

// parseOwnedTemplateResource 解析托管模板页资源元数据
// 入参: resource 编辑器资源条目
// 返回: TemplatePage 模板定义, bool 是否为托管模板页
func parseOwnedTemplateResource(resource editorResource) (TemplatePage, bool) {
	if resource.draw != nil || !strings.HasPrefix(resource.drawSource, editorOwnedTemplatePrefix) {
		return TemplatePage{}, false
	}
	rest := strings.TrimPrefix(resource.drawSource, editorOwnedTemplatePrefix)
	parts := strings.SplitN(rest, "|", 3)
	if len(parts) != 3 || parts[0] == "" {
		return TemplatePage{}, false
	}
	return TemplatePage{ID: parts[0], ZOrder: parts[1], Name: parts[2], BaseLoc: "/" + resource.name}, true
}

// newSnapshotZipReader 用快照缓冲构造ZIP阅读器并将临时文件清理绑定至所有条目共享的ReaderAt
// 入参: data 快照缓冲
// 返回: *zip.Reader ZIP阅读器, error 打开错误
func newSnapshotZipReader(data *editorSnapshotBuffer) (*zip.Reader, error) {
	if data == nil {
		return nil, fmt.Errorf("snapshot buffer is nil")
	}
	ra := &snapshotReaderAt{buf: data}
	reader, err := zip.NewReader(ra, data.size)
	if err != nil {
		return nil, err
	}
	registerFastZipDecompressor(reader)
	if data.temp != nil {
		runtime.AddCleanup(ra, cleanupSnapshotHandle, data.temp)
	}
	return reader, nil
}

// pruneReaderZip 按保留条件裁剪阅读器ZIP条目并同步刷新归档缓存标识与最大标识缓存
// 入参: r 目标阅读器, keep 保留条目判定函数
func pruneReaderZip(r *Reader, keep func(*zip.File) bool) {
	if r == nil {
		return
	}
	if r.zip == nil && r.fastZip != nil {
		if err := r.materializeStdZip(context.Background(), true); err != nil {
			return
		}
	}
	if r.zip == nil {
		return
	}
	files := make([]*zip.File, 0, len(r.zip.File))
	for _, file := range r.zip.File {
		if keep(file) {
			files = append(files, file)
		}
	}
	r.zip = &zip.Reader{Comment: r.zip.Comment, File: files}
	registerFastZipDecompressor(r.zip)
	r.fastZip = nil
	r.archiveID = nextReaderArchiveID.Add(1)
	r.maxIDCache = &archiveMaxIDCache{}
	r.fileIndex = nil
	r.fileNames = nil
	r.archiveLower = nil
	r.pageHeaderCache = nil
	r.pageHeaders = nil
}

// cleanupSnapshotHandle 在最后一个持有共享ReaderAt的ZIP对象回收后原子关闭并删除临时文件
// 入参: handle 待清理的临时文件句柄
func cleanupSnapshotHandle(handle *snapshotTempHandle) {
	if handle != nil {
		_ = handle.Close()
	}
}

// encodeOFDXML 编码文档节点，用于保存和独立副本
// 入参: encode 节点写入方法
// 返回: []byte XML数据, error 错误信息
func encodeOFDXML(encode func(*ofdXML)) ([]byte, error) {
	return encodeOFDXMLContext(nil, encode)
}

// encodeOFDXMLContext 编码文档节点，失败时不返回部分数据
// 入参: ctx 取消上下文，可为nil, encode 节点写入方法
// 返回: []byte XML数据, error 编码或取消错误
func encodeOFDXMLContext(ctx context.Context, encode func(*ofdXML)) ([]byte, error) {
	var data bytes.Buffer
	x := acquireOFDXML(&data, true)
	defer releaseOFDXML(x)
	x.ctx = ctx
	if !x.checkContext() {
		return nil, x.err
	}
	encode(x)
	if err := x.finish(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// shadingAttrs 编码轴向和径向渐变的共同属性
// 入参: mapType 映射方式, mapUnit 映射周期, extend 延伸方式, start 渐变起点, end 渐变终点
// 返回: ofdAttrs 属性集合
func shadingAttrs(mapType string, mapUnit float64, extend, start, end string) ofdAttrs {
	var attrs ofdAttrs
	attrs.add("MapType", mapType)
	attrs.number("MapUnit", mapUnit)
	attrs.add("Extend", extend)
	attrs.add("StartPoint", start)
	attrs.add("EndPoint", end)
	return attrs
}

// readerHasUncompactedFonts 判断阅读器是否由含未裁剪字体或待整理资源的编辑器快照产出
// 入参: reader 待检查阅读器
// 返回: bool 是否需要执行资源整理与字体裁剪
func readerHasUncompactedFonts(reader *Reader) bool {
	if reader == nil {
		return false
	}
	return reader.uncompactedFonts || !reader.hasArchive() && reader.encryptedSource() == nil && len(reader.files) != 0
}

// xorSnapshotCTR 使用SM4-CTR一次性密流在任意字节偏移执行无状态并发安全异或加解密
// 入参: block 分组密码, nonce 一次性随机数, offset 字节偏移, dst 输出缓冲, src 输入数据
func xorSnapshotCTR(block cipher.Block, nonce [8]byte, offset int64, dst, src []byte) {
	var counter [sm4.BlockSize]byte
	copy(counter[:8], nonce[:])
	blockIndex := uint64(offset / sm4.BlockSize)
	blockOffset := int(offset % sm4.BlockSize)
	var keystream [sm4.BlockSize]byte
	pos := 0
	for pos < len(src) {
		binary.BigEndian.PutUint64(counter[8:], blockIndex)
		block.Encrypt(keystream[:], counter[:])
		take := min(len(src)-pos, sm4.BlockSize-blockOffset)
		for j := range take {
			dst[pos+j] = src[pos+j] ^ keystream[blockOffset+j]
		}
		pos += take
		blockIndex++
		blockOffset = 0
	}
	clear(keystream[:])
	clear(counter[:])
}

// writeSnapshotFile 将切片直接或经SM4-CTR加密写入临时文件，不修改调用方输入缓冲
// 入参: file 临时文件, block 分组密码, nonce 一次性随机数, offset 字节偏移, data 待写数据
// 返回: int 写入字节数, error 写入错误
func writeSnapshotFile(file *os.File, block cipher.Block, nonce [8]byte, offset int64, data []byte) (int, error) {
	if block == nil {
		return file.Write(data)
	}
	var buf [32 * 1024]byte
	defer clear(buf[:])
	written := 0
	for written < len(data) {
		chunk := min(len(buf), len(data)-written)
		xorSnapshotCTR(block, nonce, offset+int64(written), buf[:chunk], data[written:written+chunk])
		n, err := file.Write(buf[:chunk])
		written += n
		if err != nil {
			return written, err
		}
		if n != chunk {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// eiselLemireScale 使用Clinger快轨与Eisel-Lemire 128位乘法精确缩放mant*10^exp10，平局边界回退标准库
// 入参: mant 非零64位十进制有效尾数, exp10 十进制指数, neg 是否为负数
// 返回: float64 精确IEEE-754双精度值, bool 是否在无歧义范围内精确解析
func eiselLemireScale(mant uint64, exp10 int, neg bool) (float64, bool) {
	if mant == 0 {
		if neg {
			return math.Copysign(0, -1), true
		}
		return 0, true
	}
	if mant < 1<<53 {
		if exp10 == 0 {
			v := float64(mant)
			if neg {
				v = -v
			}
			return v, true
		}
		if exp10 > 0 && exp10 <= 22 {
			v := float64(mant) * ofdPow10Table[exp10]
			if neg {
				v = -v
			}
			return v, true
		}
		if exp10 < 0 && exp10 >= -22 {
			v := float64(mant) / ofdPow10Table[-exp10]
			if neg {
				v = -v
			}
			return v, true
		}
	}
	if exp10 < eiselLemireMinExp10 || exp10 > eiselLemireMaxExp10 {
		return 0, false
	}
	lz := bits.LeadingZeros64(mant)
	w := mant << uint(lz)
	pow := eiselLemirePow5[exp10-eiselLemireMinExp10]
	hi, mid1 := bits.Mul64(w, pow[0])
	mid2, _ := bits.Mul64(w, pow[1])
	_, carry := bits.Add64(mid1, mid2, 0)
	hi += carry
	upperBit := hi >> 63
	shift := uint(10 + upperBit)
	mask := (uint64(1) << shift) - 1
	half := uint64(1) << (shift - 1)
	rem := hi & mask
	mant53 := hi >> shift
	if rem > 1 && rem < half-1 {
	} else if rem > half+1 && rem < mask-1 {
		mant53++
	} else {
		return 0, false
	}
	exp2 := (217706*exp10)>>16 + 63 - lz + int(upperBit) + 1023
	if mant53 >= 1<<53 {
		mant53 >>= 1
		exp2++
	}
	if exp2 <= 0 || exp2 >= 2047 {
		return 0, false
	}
	bits64 := (uint64(exp2) << 52) | (mant53 & ((1 << 52) - 1))
	if neg {
		bits64 |= 1 << 63
	}
	return math.Float64frombits(bits64), true
}

// parseOFDFastFloatCore 零分配解析ASCII十进制与科学计数法浮点数，去前导尾随零并采用Eisel-Lemire精确舍入
// 入参: s ASCII字符串或字节切片
// 返回: float64 IEEE-754双精度值, bool 是否命中快速路径
func parseOFDFastFloatCore[T ~string | ~[]byte](s T) (float64, bool) {
	n := len(s)
	if n == 0 {
		return 0, false
	}
	i := 0
	neg := false
	switch s[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i == n {
		return 0, false
	}
	var mant uint64
	sigDigits := 0
	pendingZeros := 0
	fracDigits := 0
	seenDigit := false
	seenDot := false
	for ; i < n; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
			if seenDot {
				fracDigits++
			}
			d := uint64(c - '0')
			if d == 0 {
				if mant != 0 {
					pendingZeros++
				}
				continue
			}
			if mant == 0 {
				mant = d
				sigDigits = 1
				continue
			}
			if sigDigits+pendingZeros+1 > 19 {
				return 0, false
			}
			for pendingZeros > 0 {
				mant *= 10
				sigDigits++
				pendingZeros--
			}
			mant = mant*10 + d
			sigDigits++
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			continue
		}
		if c == 'e' || c == 'E' {
			break
		}
		return 0, false
	}
	if !seenDigit {
		return 0, false
	}
	explicitExp := 0
	if i < n {
		i++
		expNeg := false
		if i < n {
			if s[i] == '-' {
				expNeg = true
				i++
			} else if s[i] == '+' {
				i++
			}
		}
		if i == n {
			return 0, false
		}
		expDigits := 0
		for ; i < n; i++ {
			c := s[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			expDigits++
			if explicitExp < 10000 {
				explicitExp = explicitExp*10 + int(c-'0')
			}
		}
		if expDigits == 0 {
			return 0, false
		}
		if expNeg {
			explicitExp = -explicitExp
		}
	}
	if mant == 0 {
		if neg {
			return math.Copysign(0, -1), true
		}
		return 0, true
	}
	exp10 := explicitExp + pendingZeros - fracDigits
	return eiselLemireScale(mant, exp10, neg)
}

// parseOFDFastFloat 零分配解析常规与科学计数法ASCII浮点数，采用Eisel-Lemire保证与strconv.ParseFloat逐bit一致
// 入参: s 数值文本
// 返回: float64 浮点数值, bool 是否命中快速路径
func parseOFDFastFloat(s string) (float64, bool) {
	return parseOFDFastFloatCore(s)
}

// parseOFDFloat 解析OFD浮点数值，常规十进制走无分配快速路径，复杂格式回退strconv.ParseFloat
// 入参: s 数值文本
// 返回: float64 有限数值, bool 是否解析成功且为有限数
func parseOFDFloat(s string) (float64, bool) {
	if v, ok := parseOFDFastFloat(s); ok {
		return v, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !finite(v) {
		return 0, false
	}
	return v, true
}

// isCompactNumberToken 纯字节检验单个数值文本是否已符合6位小数去尾零无负零紧凑规范
// 入参: s 单个数值文本
// 返回: bool 是否已归一化
func isCompactNumberToken(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	neg := false
	if s[0] == '-' {
		neg = true
		i = 1
		if i == n {
			return false
		}
	}
	intStart := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intLen := i - intStart
	if intLen == 0 || intLen > 11 {
		return false
	}
	if intLen > 1 && s[intStart] == '0' {
		return false
	}
	if i == n {
		if neg && intLen == 1 && s[intStart] == '0' {
			return false
		}
		return true
	}
	if s[i] != '.' {
		return false
	}
	i++
	fracStart := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	fracLen := i - fracStart
	if i != n || fracLen == 0 || fracLen > 6 || s[n-1] == '0' {
		return false
	}
	return true
}

// isCompactCTMLinearToken 检验CTM前4个线性缩放分量是否已等价于strconv的g格式紧凑输出
// 入参: s 单个分量文本
// 返回: bool 是否无需重解析
func isCompactCTMLinearToken(s string) bool {
	if !isCompactNumberToken(s) {
		return false
	}
	start := 0
	if s[0] == '-' {
		start = 1
	}
	dot := strings.IndexByte(s[start:], '.')
	if dot < 0 {
		return len(s)-start <= 6
	}
	if dot > 6 {
		return false
	}
	if dot == 1 && s[start] == '0' {
		zeros := 0
		for i := start + 2; i < len(s) && s[i] == '0'; i++ {
			zeros++
		}
		return zeros <= 3
	}
	return true
}

// isCompactNumberList 纯字节检验空格分隔数值串是否已完全归一化
// 入参: s 空格分隔数值串
// 返回: bool 是否可直接原样写出
func isCompactNumberList(s string) bool {
	n := len(s)
	if n == 0 || s[0] == ' ' || s[n-1] == ' ' {
		return false
	}
	start := 0
	for i := 0; i <= n; i++ {
		if i == n || s[i] == ' ' {
			if i == start || !isCompactNumberToken(s[start:i]) {
				return false
			}
			start = i + 1
		}
	}
	return true
}

// isCompactCTMString 纯字节检验6参数变换矩阵串是否已完全归一化，返回是否可跳过重解析及是否应省略
// 入参: value 变换矩阵文本, omitIdentity 是否省略单位矩阵
// 返回: bool 是否已归一化, bool 是否为空或应省略单位阵
func isCompactCTMString(value string, omitIdentity bool) (bool, bool) {
	if value == "" {
		return true, true
	}
	if omitIdentity && value == "1 0 0 1 0 0" {
		return true, true
	}
	n := len(value)
	if value[0] == ' ' || value[n-1] == ' ' {
		return false, false
	}
	start, count := 0, 0
	for i := 0; i <= n; i++ {
		if i == n || value[i] == ' ' {
			if i == start || count >= 6 {
				return false, false
			}
			tok := value[start:i]
			if count < 4 {
				if !isCompactCTMLinearToken(tok) {
					return false, false
				}
			} else if !isCompactNumberToken(tok) {
				return false, false
			}
			count++
			start = i + 1
		}
	}
	return count == 6, false
}

// appendCompactNumber 按1纳米精度将毫米数值零分配追加至目标字节切片，去除尾零与负零
// 入参: dst 目标切片, value 毫米数值
// 返回: []byte 追加后的切片
func appendCompactNumber(dst []byte, value float64) []byte {
	if !finite(value) {
		return strconv.AppendFloat(dst, value, 'g', -1, 64)
	}
	if value == 0 {
		return append(dst, '0')
	}
	neg := value < 0
	abs := value
	if neg {
		abs = -value
	}
	if abs >= 1e12 {
		return strconv.AppendFloat(dst, value, 'g', -1, 64)
	}
	var intPart, fracPart uint64
	if abs < 1e9 {
		scaled := uint64(math.Round(abs * 1e6))
		if scaled == 0 {
			return append(dst, '0')
		}
		intPart = scaled / 1_000_000
		fracPart = scaled % 1_000_000
	} else {
		intPart = uint64(abs)
		fracPart = uint64(math.Round((abs - float64(intPart)) * 1e6))
		if fracPart >= 1_000_000 {
			intPart++
			fracPart = 0
		}
	}
	if neg {
		dst = append(dst, '-')
	}
	if intPart < 10 {
		dst = append(dst, byte('0'+intPart))
	} else if intPart < 100 {
		p := intPart * 2
		dst = append(dst, ofdTwoDigitTable[p], ofdTwoDigitTable[p+1])
	} else {
		dst = strconv.AppendUint(dst, intPart, 10)
	}
	if fracPart == 0 {
		return dst
	}
	var frac [7]byte
	frac[0] = '.'
	hi := (fracPart / 10_000) * 2
	rem := fracPart % 10_000
	mid := (rem / 100) * 2
	lo := (rem % 100) * 2
	frac[1], frac[2] = ofdTwoDigitTable[hi], ofdTwoDigitTable[hi+1]
	frac[3], frac[4] = ofdTwoDigitTable[mid], ofdTwoDigitTable[mid+1]
	frac[5], frac[6] = ofdTwoDigitTable[lo], ofdTwoDigitTable[lo+1]
	end := 7
	for end > 2 && frac[end-1] == '0' {
		end--
	}
	return append(dst, frac[:end]...)
}

// ofdCompactNumber 按1纳米精度量化毫米数值至至多6位小数，去除多余尾零和负零
// 入参: value 毫米数值
// 返回: string 紧凑数值文本
func ofdCompactNumber(value float64) string {
	var buf [32]byte
	return string(appendCompactNumber(buf[:0], value))
}

// appendCompactList 将空格分隔毫米数值序列零分配追加至dst，含非数字字段时返回false
// 入参: dst 目标切片, value 坐标或矩形文本
// 返回: []byte 追加后切片, bool 是否合法数字序列
func appendCompactList(dst []byte, value string) ([]byte, bool) {
	base := len(dst)
	first := true
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		if !first {
			dst = append(dst, ' ')
		}
		first = false
		if isCompactNumberToken(field) {
			dst = append(dst, field...)
			continue
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst[:base], false
		}
		dst = appendCompactNumber(dst, num)
	}
	return dst, true
}

// appendCompactCTM 将紧凑变换矩阵零分配追加至dst，返回是否保留输出以及是否有效6参数矩阵
// 入参: dst 目标切片, value 变换矩阵文本, omitIdentity 是否省略单位矩阵
// 返回: []byte 追加后切片, bool 是否为合法6参数矩阵, bool 是否应省略单位阵
func appendCompactCTM(dst []byte, value string, omitIdentity bool) ([]byte, bool, bool) {
	var vals [6]float64
	count := 0
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		if count >= 6 {
			return dst, false, false
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst, false, false
		}
		vals[count] = num
		count++
	}
	if count != 6 {
		return dst, false, false
	}
	if omitIdentity && vals[0] == 1 && vals[1] == 0 && vals[2] == 0 && vals[3] == 1 && vals[4] == 0 && vals[5] == 0 {
		return dst, true, true
	}
	for idx, num := range vals {
		if idx > 0 {
			dst = append(dst, ' ')
		}
		if idx >= 4 {
			dst = appendCompactNumber(dst, num)
		} else if num == 0 {
			dst = append(dst, '0')
		} else {
			dst = strconv.AppendFloat(dst, num, 'g', -1, 64)
		}
	}
	return dst, true, false
}

// appendCompactDelta 零分配将DeltaX或DeltaY量化并执行GB/T 33190标准g N V游程压缩后追加至dst
// 入参: dst 目标切片, value 原始位移数组文本
// 返回: []byte 追加后切片, bool 是否合法数字序列
func appendCompactDelta(dst []byte, value string) ([]byte, bool) {
	base := len(dst)
	first := true
	var runBuf [32]byte
	var runSlice []byte
	var curBuf [32]byte
	runCount := 0
	flush := func() {
		if runCount == 0 {
			return
		}
		if !first {
			dst = append(dst, ' ')
		}
		first = false
		if runCount >= 3 {
			var nBuf [20]byte
			nBytes := strconv.AppendInt(nBuf[:0], int64(runCount), 10)
			if 3+len(nBytes)+len(runSlice) < runCount*(len(runSlice)+1)-1 {
				dst = append(dst, 'g', ' ')
				dst = append(dst, nBytes...)
				dst = append(dst, ' ')
				dst = append(dst, runSlice...)
				runCount = 0
				return
			}
		}
		for k := range runCount {
			if k > 0 {
				dst = append(dst, ' ')
			}
			dst = append(dst, runSlice...)
		}
		runCount = 0
	}
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		repeat := 1
		if field == "g" {
			cntField, next2 := nextField(value, i, true)
			valField, next3 := nextField(value, next2, true)
			cnt, err := strconv.Atoi(cntField)
			if err != nil || cnt <= 0 || valField == "" {
				return dst[:base], false
			}
			repeat = cnt
			field = valField
			i = next3
		}
		var formatted []byte
		if isCompactNumberToken(field) {
			if runCount > 0 && len(runSlice) == len(field) && string(runSlice) == field {
				if repeat > math.MaxInt-runCount {
					return dst[:base], false
				}
				runCount += repeat
				continue
			}
			flush()
			if len(field) <= len(runBuf) {
				runSlice = append(runBuf[:0], field...)
			} else {
				runSlice = []byte(field)
			}
			runCount = repeat
			continue
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst[:base], false
		}
		formatted = appendCompactNumber(curBuf[:0], num)
		if runCount > 0 && bytes.Equal(runSlice, formatted) {
			if repeat > math.MaxInt-runCount {
				return dst[:base], false
			}
			runCount += repeat
		} else {
			flush()
			if len(formatted) <= len(runBuf) {
				runSlice = append(runBuf[:0], formatted...)
			} else {
				runSlice = slices.Clone(formatted)
			}
			runCount = repeat
		}
	}
	flush()
	return dst, true
}

// isCompactDeltaFast 纯字节检验位移数组是否已全部紧凑且无3连及以上可折叠游程
// 入参: value 原始位移数组文本
// 返回: bool 是否可直接原样写出
func isCompactDeltaFast(value string) bool {
	n := len(value)
	if n == 0 || value[0] == ' ' || value[n-1] == ' ' {
		return false
	}
	prev := ""
	runCount := 0
	start := 0
	for i := 0; i <= n; i++ {
		if i == n || value[i] == ' ' {
			if i == start {
				return false
			}
			tok := value[start:i]
			if !isCompactNumberToken(tok) {
				return false
			}
			if tok == prev {
				runCount++
				if runCount >= 3 {
					return false
				}
			} else {
				prev = tok
				runCount = 1
			}
			start = i + 1
		}
	}
	return true
}

// spillStagedBytes 将单页编码结果流式落盘至临时文件并释放堆内存，敏感模式下以一次性SM4-CTR密流落盘
// 入参: raw 待落盘字节, method ZIP存储方式, size 未压缩字节数, checksum IEEE CRC32校验值, encrypt 是否加密落盘
// 返回: *editorStagedPage 落盘句柄, error 创建或写入错误
func spillStagedBytes(raw []byte, method uint16, size uint64, checksum uint32, encrypt bool) (*editorStagedPage, error) {
	var key []byte
	var nonce [8]byte
	var block cipher.Block
	if encrypt {
		key = make([]byte, sm4.BlockSize)
		if _, err := rand.Read(key); err != nil {
			clear(key)
			return nil, err
		}
		if _, err := rand.Read(nonce[:]); err != nil {
			clear(key)
			clear(nonce[:])
			return nil, err
		}
		var err error
		if block, err = sm4.NewCipher(key); err != nil {
			clear(key)
			clear(nonce[:])
			return nil, err
		}
	}
	f, err := os.CreateTemp("", "ofdgo-stage-*.tmp")
	if err != nil {
		clear(key)
		clear(nonce[:])
		return nil, err
	}
	filePath := f.Name()
	var writeErr error
	if block != nil {
		_, writeErr = writeSnapshotFile(f, block, nonce, 0, raw)
	} else {
		_, writeErr = f.Write(raw)
	}
	closeErr := f.Close()
	if writeErr != nil {
		clear(key)
		clear(nonce[:])
		_ = os.Remove(filePath)
		return nil, writeErr
	}
	if closeErr != nil {
		clear(key)
		clear(nonce[:])
		_ = os.Remove(filePath)
		return nil, closeErr
	}
	return &editorStagedPage{
		filePath: filePath,
		key:      key,
		nonce:    nonce,
		block:    block,
		method:   method,
		size:     size,
		compSize: uint64(len(raw)),
		checksum: checksum,
	}, nil
}

// encodeParallelPage 在工作Goroutine内完成单页XML编码、可选引用扫描、CRC32校验及Deflate压缩，超预算自动落盘
// 入参: ctx 取消上下文, e 编辑器只读快照, page 页面内容, name 包内路径, withHeader 是否写XML头, needScan 是否同步引用扫描, boundGraphicIDs 是否采集图元编号, storeOnly 是否仅存储不压缩, deflater 复用压缩器, xmlBuf 复用XML缓冲, compBuf 复用压缩缓冲, inFlight 累计堆内存计数
// 返回: *editorStagedPage 预压缩页句柄, *editorReferenceScan 引用扫描结果, error 编码或取消错误
func encodeParallelPage(ctx context.Context, e *Editor, page PageContent, name string, withHeader, needScan, boundGraphicIDs, storeOnly bool, deflater resetFlateWriter, xmlBuf, compBuf *bytes.Buffer, inFlight *atomic.Int64) (*editorStagedPage, *editorReferenceScan, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var scan *editorReferenceScan
	if needScan {
		scan = &editorReferenceScan{
			refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)},
			name: name,
			safe: true,
		}
		if boundGraphicIDs {
			scan.graphicIDs = make(map[string]bool)
		}
	}
	checkRemoved := len(e.removedPages) != 0
	var rawComp []byte
	var size uint64
	var checksum uint32
	method := uint16(zip.Deflate)
	if storeOnly || checkRemoved {
		if xmlBuf.Cap() > editorStreamPageBufferLimit {
			*xmlBuf = bytes.Buffer{}
		} else {
			xmlBuf.Reset()
		}
		x := acquireOFDXML(xmlBuf, withHeader)
		x.ctx = ctx
		x.references = scan
		x.glyphRemaps = e.writeGlyphRemaps
		x.page(page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			return nil, nil, err
		}
		raw := xmlBuf.Bytes()
		if checkRemoved && bytes.Contains(raw, []byte("PageID")) {
			pruned, pruneErr := pruneCreatedPageReferences(ctx, raw, e.removedPages)
			if pruneErr != nil {
				return nil, nil, pruneErr
			}
			if !bytes.Equal(pruned, raw) {
				raw = pruned
				if scan != nil {
					rescan := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
					_, safe := rescan.scanContext(ctx, bytes.NewReader(raw), name)
					scan.refs, scan.safe, scan.seen, scan.stack = rescan, safe, safe, nil
				}
			}
		}
		size = uint64(len(raw))
		checksum = crc32.ChecksumIEEE(raw)
		if storeOnly {
			method = zip.Store
			rawComp = raw
		} else {
			if compBuf.Cap() > editorStreamPageBufferLimit {
				*compBuf = bytes.Buffer{}
			} else {
				compBuf.Reset()
			}
			deflater.Reset(compBuf)
			if _, err := deflater.Write(raw); err != nil {
				return nil, nil, err
			}
			if err := deflater.Close(); err != nil {
				return nil, nil, err
			}
			rawComp = compBuf.Bytes()
		}
	} else {
		if compBuf.Cap() > editorStreamPageBufferLimit {
			*compBuf = bytes.Buffer{}
		} else {
			compBuf.Reset()
		}
		deflater.Reset(compBuf)
		output := editorPageEncoding{writer: deflater}
		x := acquireOFDXML(&output, withHeader)
		x.ctx = ctx
		x.references = scan
		x.glyphRemaps = e.writeGlyphRemaps
		x.page(page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			return nil, nil, err
		}
		if err := deflater.Close(); err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		size = output.size
		checksum = output.checksum
		rawComp = compBuf.Bytes()
	}
	outLen := int64(len(rawComp))
	if outLen >= editorStagedFileThreshold || inFlight.Load()+outLen > ofdParallelPageMemBudget {
		staged, err := spillStagedBytes(rawComp, method, size, checksum, e.disallowPlaintextSpill())
		if err != nil {
			return nil, nil, err
		}
		return staged, scan, nil
	}
	copied := bytes.Clone(rawComp)
	inFlight.Add(outLen)
	return &editorStagedPage{
		data:     copied,
		method:   method,
		size:     size,
		compSize: uint64(outLen),
		checksum: checksum,
	}, scan, nil
}

// acquireWriteNewPageBuf 从池中获取可复用的单页XML编码缓冲
// 返回: *bytes.Buffer 清零后的缓冲
func acquireWriteNewPageBuf() *bytes.Buffer {
	buf := writeNewPageBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// releaseWriteNewPageBuf 归还单页XML编码缓冲，超限大缓冲直接丢弃以控制常驻堆内存
// 入参: buf 待归还缓冲
func releaseWriteNewPageBuf(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > editorStreamPageBufferLimit {
		return
	}
	buf.Reset()
	writeNewPageBufPool.Put(buf)
}

// scanImageMasksFast 单遍零反射扫描UTF-8 XML中ImageObject的蒙版与关联资源标识，遇特殊编码或异常语法返回false回退标准库
// 入参: data XML原始字节
// 返回: []string 需禁止有损处理的规范资源ID列表, bool 是否完成快速扫描
func scanImageMasksFast(data []byte) ([]string, bool) {
	if len(data) < 12 {
		return nil, false
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return nil, false
	}
	s := fastDocScanner{ctx: context.Background(), data: data, pos: pos}
	var masked []string
	n := len(data)
	for s.pos < n {
		lt := bytes.IndexByte(data[s.pos:], '<')
		if lt < 0 {
			break
		}
		s.pos += lt
		if s.pos+1 >= n {
			return nil, false
		}
		next := data[s.pos+1]
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return nil, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(data[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return nil, false
				}
				s.pos += 9 + idx + 3
				continue
			}
			return nil, false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return nil, false
			}
			continue
		}
		if next == '/' {
			gt := bytes.IndexByte(data[s.pos+2:], '>')
			if gt < 0 {
				return nil, false
			}
			s.pos += 2 + gt + 1
			continue
		}
		p := s.pos + 1
		nameStart := p
		colon := -1
		for p < n {
			c := data[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return nil, false
				}
				colon = p
			}
			p++
		}
		if p == nameStart || p >= n {
			return nil, false
		}
		local := data[nameStart:p]
		if colon >= 0 {
			local = data[colon+1 : p]
		}
		if len(local) != 11 || string(local) != "ImageObject" {
			endPos, _, ok := scanXMLTagEnd(data, p)
			if !ok {
				return nil, false
			}
			s.pos = endPos
			continue
		}
		var resourceID, substitution string
		hasMask := false
		for {
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if p >= n {
				return nil, false
			}
			if data[p] == '>' {
				p++
				break
			}
			if data[p] == '/' {
				if p+1 >= n || data[p+1] != '>' {
					return nil, false
				}
				p += 2
				break
			}
			aStart := p
			aColon := -1
			for p < n {
				c := data[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					aColon = p
				}
				p++
			}
			aEnd := p
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if aEnd == aStart || p >= n || data[p] != '=' {
				return nil, false
			}
			p++
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if p >= n || (data[p] != '"' && data[p] != '\'') {
				return nil, false
			}
			quote := data[p]
			p++
			vStart := p
			for p < n && data[p] != quote {
				if data[p] == '<' {
					return nil, false
				}
				p++
			}
			if p >= n {
				return nil, false
			}
			val := data[vStart:p]
			p++
			aLocal := data[aStart:aEnd]
			if aColon >= 0 {
				aLocal = data[aColon+1 : aEnd]
			}
			switch string(aLocal) {
			case "ResourceID":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				resourceID = editorResourceID(v)
			case "Substitution":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				substitution = editorResourceID(v)
			case "ImageMask":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				if id := editorResourceID(v); id != "" {
					masked = append(masked, id)
					hasMask = true
				}
			}
		}
		if hasMask {
			if resourceID != "" {
				masked = append(masked, resourceID)
			}
			if substitution != "" {
				masked = append(masked, substitution)
			}
		}
		s.pos = p
	}
	return masked, true
}

// bindPageTemplate 向指定页绑定模板引用，保持去重并按ZOrder顺序插入
// 入参: page 目标页面指针, tplID 模板标识, zOrder 模板层次, prependTail 是否插在同层已有模板之前
func bindPageTemplate(page *PageContent, tplID, zOrder string, prependTail bool) {
	for _, existing := range page.Template {
		if existing.TemplateID == tplID && existing.ZOrder == zOrder {
			return
		}
	}
	ref := Template{TemplateID: tplID, ZOrder: zOrder}
	if prependTail {
		insertAt := len(page.Template)
		for insertAt > 0 && page.Template[insertAt-1].ZOrder == zOrder {
			insertAt--
		}
		page.Template = append(page.Template, Template{})
		copy(page.Template[insertAt+1:], page.Template[insertAt:])
		page.Template[insertAt] = ref
		return
	}
	page.Template = append(page.Template, ref)
}

// newPDFStreamOFDSink 创建oneShot PDF转OFD逐页流式ZIP写出器
// 入参: ctx 取消上下文, e 主编辑器, writer 目标输出流
// 返回: *pdfStreamOFDSink 流式写出器
func newPDFStreamOFDSink(ctx context.Context, e *Editor, writer io.Writer) *pdfStreamOFDSink {
	counting := &ofdCountingWriter{writer: writer}
	buffered, bw := acquireBufferedOutput(counting)
	archive := zip.NewWriter(buffered)
	configureArchive(archive, CompressionOptions{})
	return &pdfStreamOFDSink{
		writer:        writer,
		counting:      counting,
		buffered:      buffered,
		bw:            bw,
		archive:       archive,
		pipeline:      newZipParallelWriterAll(e, archive, ctx),
		streamedPages: make(map[string]bool),
		usedIDs:       make(map[string]bool),
		fontUsage:     make(map[string]*editorFontUsage),
		fontMapped:    make(map[string]bool),
	}
}

// hasEmbeddedSessionFonts 判断当前会话资源列表是否包含内嵌字体文件
// 返回: bool 是否存在内嵌字体
func (e *Editor) hasEmbeddedSessionFonts() bool {
	for _, resource := range e.resources {
		if resource.font != nil && resource.font.FontFile != "" {
			return true
		}
	}
	return false
}

// Snapshot 创建独立编辑快照，完成后可与原编辑器并行使用
// 创建过程需与原实例串行，保留修订、附件清理状态及保存目标，不复制撤销记录和进度回调
// 保存目标与原实例共享，由输出实现协调并发事务及提交版本
// 原包压缩数据独立复制并在快照间复用，超预算数据随最后一个快照释放
// 自定义后端及字体文件系统仍由调用方提供，需支持并行读取
// 入参: ctx 取消上下文
// 返回: *Editor 独立快照, error 准备或取消错误
func (e *Editor) Snapshot(ctx context.Context) (*Editor, error) {
	if err := e.EnsureComplete(ctx); err != nil {
		return nil, err
	}
	mayShrink := e.source == nil || !e.canSkipResourceCompaction(e.source.reader)
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	next := &Reader{files: make(map[string][]byte, len(reader.files)), deleted: maps.Clone(reader.deleted), documentIndex: reader.documentIndex, selectedVersion: cloneEditorData(reader.selectedVersion), runtime: e.runtime, pdfDestinations: reader.pdfDestinations.clone(), uncompactedFonts: reader.uncompactedFonts, compatibility: e.compatibility}
	if reader.encryption != nil {
		next.encryption = newEncryptionState(cloneEditorData(reader.encryption.info), cloneEncryptionOptions(reader.encryption.options), nil)
		next.adoptEncryptionHold()
	}
	defer next.Close()
	srcZip := reader.zip
	if srcZip == nil && reader.fastZip != nil {
		srcZip, err = reader.fastZip.stdZipReader()
		if err != nil {
			return nil, err
		}
	}
	if srcZip != nil {
		next.zip, err = e.copySnapshotArchive(ctx, srcZip)
		if err != nil {
			return nil, err
		}
	}
	for name, data := range reader.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next.files[name] = bytes.Clone(data)
	}
	if err := next.initRootContext(ctx); err != nil {
		return nil, err
	}
	snapshot, err := next.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	snapshot.revision, snapshot.serial, snapshot.saveTarget = e.revision, e.serial, e.saveTarget
	snapshot.backends, snapshot.fontDirs, snapshot.fontFS = e.backends, slices.Clone(e.fontDirs), slices.Clone(e.fontFS)
	hasMaterialized, err := snapshot.retainMaterializedFonts(ctx, e)
	if err != nil {
		return nil, err
	}
	snapshot.source.mayShrinkResources = mayShrink || hasMaterialized
	if e.source != nil {
		snapshot.source.retiredAttachments = maps.Clone(e.source.retiredAttachments)
		if len(retiredTags) != 0 {
			if snapshot.source.retiredAttachments == nil {
				snapshot.source.retiredAttachments = make(map[string]bool, len(retiredTags))
			}
			maps.Copy(snapshot.source.retiredAttachments, retiredTags)
		}
		snapshot.source.removedAttachments = maps.Clone(e.source.removedAttachments)
		snapshot.source.retiredTemplates = maps.Clone(e.source.retiredTemplates)
		snapshot.source.structureObjects = cloneNestedMap(e.source.structureObjects)
		snapshot.source.structureStarts = cloneNestedMap(e.source.structureStarts)
	}
	return snapshot, nil
}

// SetOutput 绑定保存目标，不读取或修改编辑内容，nil解除绑定
// 调用需与编辑操作串行，目标生命周期由调用方管理
// 入参: output 保存目标
func (e *Editor) SetOutput(output Output) {
	e.saveTarget = output
}

// Output 返回当前保存目标，未绑定时返回nil
// 返回: Output 保存目标
func (e *Editor) Output() Output {
	return e.saveTarget
}

// Save 将当前完整OFD文档写回已绑定目标，不改变编辑状态及撤销记录
// 调用需与编辑操作串行；后台保存应先创建Snapshot，成功后可继续编辑和保存
// 入参: ctx 取消上下文, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) Save(ctx context.Context, options WriteOptions) (int64, error) {
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if format != FormatOFD {
		return 0, fmt.Errorf("Save only supports OFD format; use SaveAs for %s", format)
	}
	return e.saveOutput(ctx, e.saveTarget, options)
}

// SaveAs 将完整文档另存为指定文档格式（OFD、PDF、XPS、OpenXPS、DOCX、XLSX、PPTX或HTML），仅OFD格式成功后切换保存目标，不改变撤销记录
// 调用需与编辑操作串行，取消或失败时保持原目标
// 入参: ctx 取消上下文, output 保存目标, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) SaveAs(ctx context.Context, output Output, options WriteOptions) (int64, error) {
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	n, err := e.saveOutput(ctx, output, options)
	if err == nil && format == FormatOFD {
		e.saveTarget = output
	}
	return n, err
}

// WriteTo 逐个条目写出OFD，不关闭调用方输出流，出错时应丢弃本次输出
// 新增资源仅写入实际引用的部分，静态轮廓字体按实际文字生成子集
// 原有字体在全包引用可确定时保留字形编号裁剪；编辑资源、复杂字体及无法确定的引用保持原样
// 制作软件统一为xiaoqidun/ofdgo，未修改的文档保留原制作软件及版本
// 重开子集文档后通过AddFont注册同源完整字体时，在安全兼容条件下自动合并升级，其余情况分配新字体引用
// 入参: writer 输出流
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) WriteTo(writer io.Writer) (int64, error) {
	if err := e.EnsureComplete(context.Background()); err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if e.encryption != nil {
		return e.writeEncrypted(writer)
	}
	return e.writePlaintext(writer)
}

// Reader 获取当前文档的独立内存快照，不进行ZIP压缩，后续修改不影响已有快照
// 优先以内存页面直挂避免全书XML预编码，返回的Reader可用于渲染、搜索和导出，二进制数据内部共享只读
// 失败时不返回部分结果，不改变当前编辑状态或撤销记录
// 入参: ctx 取消上下文
// 返回: *Reader 阅读器, error 准备或取消错误
func (e *Editor) Reader(ctx context.Context) (*Reader, error) {
	return e.readerContext(ctx, nil)
}

// SyncPreviewReader 增量覆写指定脏页与新增资源至已有预览阅读器，仅重编脏页而不扫描全书usedResources
// 页面总数或页面标识顺序发生结构变化时返回错误，调用方应通过Reader重新创建快照
// 入参: ctx 取消上下文, target 目标预览阅读器, dirtyPages 发生修改的零基页码列表
// 返回: error 同步、结构失配或取消错误
func (e *Editor) SyncPreviewReader(ctx context.Context, target *Reader, dirtyPages []int) error {
	if e == nil {
		return fmt.Errorf("editor is nil")
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(e.pages) != len(target.doc.Pages.Page) {
		return fmt.Errorf("preview reader page structure changed")
	}
	for i := range e.pages {
		if e.pages[i].ID != target.doc.Pages.Page[i].ID {
			return fmt.Errorf("preview reader page structure changed")
		}
	}
	seen := make(map[int]bool, len(dirtyPages))
	validDirty := make([]int, 0, len(dirtyPages))
	for _, idx := range dirtyPages {
		if idx < 0 || idx >= len(e.pages) {
			return fmt.Errorf("page index %d out of range", idx)
		}
		if seen[idx] {
			continue
		}
		seen[idx] = true
		validDirty = append(validDirty, idx)
	}
	if len(validDirty) > 0 && e.pendingImport != nil {
		if err := e.ensurePendingPagesContext(ctx, validDirty); err != nil {
			return err
		}
	}
	var baseSnap readerLiveSnapshot
	if prev := target.activeLiveSnapshot(); prev != nil {
		baseSnap = *prev
	} else {
		baseSnap = target.captureLiveSnapshot()
	}
	docResPath := target.ResPath("DocumentRes.xml")
	var nextFiles map[string][]byte
	var nextDeleted map[string]bool
	var nextReady map[string]bool
	var nextMemPages map[string]*PageContent
	ensureFiles := func() {
		if nextFiles == nil {
			nextFiles = maps.Clone(baseSnap.files)
			if nextFiles == nil {
				nextFiles = make(map[string][]byte)
			}
			nextDeleted = maps.Clone(baseSnap.deleted)
		}
	}
	ensureReady := func() {
		if nextReady == nil && baseSnap.pageReady != nil {
			nextReady = maps.Clone(baseSnap.pageReady)
		}
	}
	ensureMemPages := func() {
		if nextMemPages == nil {
			nextMemPages = maps.Clone(baseSnap.memPages)
			if nextMemPages == nil {
				nextMemPages = make(map[string]*PageContent)
			}
		}
	}
	type dirtyHeaderItem struct {
		path   string
		header PageContent
		source []byte
	}
	var dirtyHeaders []dirtyHeaderItem
	overwroteMemPage := false
	directMemoryOK := e.source == nil && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0
	for _, idx := range validDirty {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageRef := target.doc.Pages.Page[idx]
		pagePath := cleanPackagePath(target.ResPath(pageRef.BaseLoc))
		page := e.pages[idx]
		useMemory := directMemoryOK
		if !useMemory && e.source != nil && e.source.page(page.ID) == nil && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0 {
			useMemory = true
		}
		if useMemory {
			memPage, err := cloneMemoryPageContent(ctx, page)
			if err != nil {
				return err
			}
			ensureFiles()
			ensureMemPages()
			ensureReady()
			if baseSnap.memPages[pagePath] != nil {
				overwroteMemPage = true
			}
			delete(nextFiles, pagePath)
			delete(nextDeleted, pagePath)
			nextMemPages[pagePath] = memPage
			if nextReady != nil {
				nextReady[pageRef.ID] = true
			}
			dirtyHeaders = append(dirtyHeaders, dirtyHeaderItem{
				path:   pagePath,
				header: PageContent{Area: memPage.Area, Template: slices.Clone(memPage.Template), PageRes: slices.Clone(memPage.PageRes)},
			})
			continue
		}
		var pageXML []byte
		var err error
		if e.source != nil {
			if srcPage := e.source.page(page.ID); srcPage != nil {
				if srcPage.original == nil {
					if err := e.loadSourcePageContext(ctx, idx); err != nil {
						return err
					}
					srcPage = e.source.page(page.ID)
				}
				if err := e.ensureSourcePageXMLContext(ctx, idx); err != nil {
					return err
				}
				srcPage = e.source.page(page.ID)
				pageXML, err = e.sourcePageXML(idx, srcPage)
			} else {
				pageXML, err = e.sourceNewPageXML(page)
			}
		} else {
			pageXML, err = e.sourceNewPageXML(page)
		}
		if err != nil {
			return err
		}
		if len(e.removedPages) != 0 && bytes.Contains(pageXML, []byte("PageID")) {
			pageXML, err = pruneCreatedPageReferences(ctx, pageXML, e.removedPages)
			if err != nil {
				return err
			}
		}
		ensureFiles()
		ensureReady()
		if baseSnap.memPages[pagePath] != nil {
			ensureMemPages()
			delete(nextMemPages, pagePath)
			overwroteMemPage = true
		}
		nextFiles[pagePath] = pageXML
		delete(nextDeleted, pagePath)
		if nextReady != nil {
			nextReady[pageRef.ID] = true
		}
		dirtyHeaders = append(dirtyHeaders, dirtyHeaderItem{
			path:   pagePath,
			header: PageContent{Area: page.Area, Template: slices.Clone(page.Template), PageRes: slices.Clone(page.PageRes)},
			source: pageXML,
		})
	}
	var pendingFonts []*Font
	var pendingMedias []MultiMedia
	var pendingSpaces []*ColorSpace
	var pendingTemplates []TemplatePage
	var defPaths []string
	var writtenFiles []string
	defSeen := make(map[string]bool)
	addDefPath := func(loc string) {
		full := cleanPackagePath(target.ResPath(loc))
		if full == "" || full == "." || defSeen[full] {
			return
		}
		defSeen[full] = true
		defPaths = append(defPaths, loc)
	}
	overwroteRes := false
	for _, res := range e.resources {
		if err := ctx.Err(); err != nil {
			return err
		}
		clean := ""
		resFileChanged := false
		if res.name != "" {
			clean = cleanPackagePath(res.name)
			if res.data != nil {
				if prev, ok := baseSnap.files[clean]; !ok || (!sameByteSlice(prev, res.data) && !bytes.Equal(prev, res.data)) {
					ensureFiles()
					nextFiles[clean] = res.data
					delete(nextDeleted, clean)
					writtenFiles = append(writtenFiles, clean)
					resFileChanged = true
					if ok {
						overwroteRes = true
					}
				}
			}
		}
		if tpl, ok := parseOwnedTemplateResource(res); ok {
			pendingTemplates = append(pendingTemplates, tpl)
		}
		if res.font != nil {
			f := *res.font
			if f.FontFile != "" {
				f.FontFile = target.resourceLocation(docResPath, "Res", f.FontFile)
			}
			if existing := baseSnap.fontCache[f.ID]; existing == nil || *existing != f {
				pendingFonts = append(pendingFonts, &f)
				if existing != nil {
					overwroteRes = true
				}
			}
		}
		if res.image != nil {
			mm := *res.image
			if mm.MediaFile != "" {
				if finalPath := target.resourceLocation(docResPath, "Res", mm.MediaFile); finalPath != "" {
					mm.MediaFile = finalPath
					if existing, ok := baseSnap.mediaCache[mm.ID]; !ok || existing != mm {
						pendingMedias = append(pendingMedias, mm)
						if ok {
							overwroteRes = true
						}
					}
				}
			}
		}
		if res.space != nil {
			cs := *res.space
			if cs.Profile != "" {
				cs.Profile = target.resourceLocation(docResPath, "Res", cs.Profile)
			}
			if existing := baseSnap.colorSpaceCache[cs.ID]; existing == nil || existing.Profile != cs.Profile || existing.Type != cs.Type {
				pendingSpaces = append(pendingSpaces, &cs)
				if existing != nil {
					overwroteRes = true
				}
			}
		}
		if res.definition() != "" && clean != "" {
			fullPath := target.ResPath("/" + clean)
			if !baseSnap.resourcesRead[fullPath] || resFileChanged {
				addDefPath("/" + clean)
			}
		}
	}
	updateAnnotations := false
	annotIndexChanged := false
	var dirtyAnnotPages []string
	var pendingAnnotations string
	prevDoc := target.doc
	var nextDoc *Document
	docResCloned := false
	pubResCloned := false
	ensureNextDoc := func() *Document {
		if nextDoc == nil {
			copied := *prevDoc
			nextDoc = &copied
		}
		return nextDoc
	}
	oldAnnPath := ""
	if prevDoc.Annotations != "" {
		oldAnnPath = cleanPackagePath(target.ResPath(prevDoc.Annotations))
	}
	if e.source != nil && e.source.reader != nil {
		pageLocs := make(map[string]bool, len(prevDoc.Pages.Page))
		for _, p := range prevDoc.Pages.Page {
			pageLocs[cleanPackagePath(target.ResPath(p.BaseLoc))] = true
		}
		srcFiles := e.source.reader.currentFiles()
		srcChanged := false
		var srcChangedFiles map[string]bool
		for name, data := range srcFiles {
			if err := ctx.Err(); err != nil {
				return err
			}
			if pageLocs[name] || name == "OFD.xml" || name == "Doc_0/Document.xml" || name == target.documentRoot {
				continue
			}
			if prev, ok := baseSnap.files[name]; ok && (sameByteSlice(prev, data) || bytes.Equal(prev, data)) {
				continue
			}
			ensureFiles()
			if _, existed := baseSnap.files[name]; existed {
				overwroteRes = true
			}
			nextFiles[name] = data
			delete(nextDeleted, name)
			writtenFiles = append(writtenFiles, name)
			if srcChangedFiles == nil {
				srcChangedFiles = make(map[string]bool)
			}
			srcChangedFiles[name] = true
			srcChanged = true
		}
		for name := range baseSnap.files {
			if _, exists := srcFiles[name]; exists {
				continue
			}
			if (oldAnnPath != "" && name == oldAnnPath) || len(target.annotationFiles[name]) > 0 {
				ensureFiles()
				delete(nextFiles, name)
				if target.hasArchivePath(name) || target.encryptedSource().has(name) {
					if nextDeleted == nil {
						nextDeleted = make(map[string]bool)
					}
					nextDeleted[name] = true
				}
				if srcChangedFiles == nil {
					srcChangedFiles = make(map[string]bool)
				}
				srcChangedFiles[name] = true
				srcChanged = true
				overwroteRes = true
			}
		}
		if srcDoc := e.source.document; srcDoc != nil {
			for _, loc := range srcDoc.CommonData.DocumentRes {
				curDocRes := prevDoc.CommonData.DocumentRes
				if nextDoc != nil {
					curDocRes = nextDoc.CommonData.DocumentRes
				}
				if !slices.Contains(curDocRes, loc) {
					doc := ensureNextDoc()
					if !docResCloned {
						doc.CommonData.DocumentRes = slices.Clone(doc.CommonData.DocumentRes)
						docResCloned = true
					}
					doc.CommonData.DocumentRes = append(doc.CommonData.DocumentRes, loc)
					addDefPath(loc)
				} else if srcChangedFiles[cleanPackagePath(target.ResPath(loc))] {
					addDefPath(loc)
					overwroteRes = true
				}
			}
			for _, loc := range srcDoc.CommonData.PublicRes {
				curPubRes := prevDoc.CommonData.PublicRes
				if nextDoc != nil {
					curPubRes = nextDoc.CommonData.PublicRes
				}
				if !slices.Contains(curPubRes, loc) {
					doc := ensureNextDoc()
					if !pubResCloned {
						doc.CommonData.PublicRes = slices.Clone(doc.CommonData.PublicRes)
						pubResCloned = true
					}
					doc.CommonData.PublicRes = append(doc.CommonData.PublicRes, loc)
					addDefPath(loc)
				} else if srcChangedFiles[cleanPackagePath(target.ResPath(loc))] {
					addDefPath(loc)
					overwroteRes = true
				}
			}
			if prevDoc.Annotations != srcDoc.Annotations {
				updateAnnotations = true
				annotIndexChanged = true
				pendingAnnotations = srcDoc.Annotations
			} else if srcDoc.Annotations != "" && srcChanged {
				annPath := cleanPackagePath(target.ResPath(srcDoc.Annotations))
				if srcChangedFiles[annPath] || !target.annotIndexLoaded {
					updateAnnotations = true
					annotIndexChanged = true
					pendingAnnotations = srcDoc.Annotations
				} else {
					for name := range srcChangedFiles {
						if pages := target.annotationFiles[name]; len(pages) > 0 {
							updateAnnotations = true
							pendingAnnotations = srcDoc.Annotations
							dirtyAnnotPages = append(dirtyAnnotPages, pages...)
						}
					}
					if !updateAnnotations {
						for _, idx := range validDirty {
							pid := prevDoc.Pages.Page[idx].ID
							for _, af := range target.pageAnnotFiles[pid] {
								if srcChangedFiles[af] {
									updateAnnotations = true
									pendingAnnotations = srcDoc.Annotations
									dirtyAnnotPages = append(dirtyAnnotPages, pid)
									break
								}
							}
						}
					}
				}
			}
		}
	} else if prevDoc.Annotations != "" || len(target.annotationFiles) > 0 {
		for name := range baseSnap.files {
			if (oldAnnPath != "" && name == oldAnnPath) || len(target.annotationFiles[name]) > 0 {
				ensureFiles()
				delete(nextFiles, name)
				if target.hasArchivePath(name) || target.encryptedSource().has(name) {
					if nextDeleted == nil {
						nextDeleted = make(map[string]bool)
					}
					nextDeleted[name] = true
				}
				overwroteRes = true
			}
		}
		updateAnnotations = true
		annotIndexChanged = true
		pendingAnnotations = ""
	}
	var pendingParsed []*parsedRes
	if len(defPaths) > 0 {
		parseFiles := baseSnap.files
		if nextFiles != nil {
			parseFiles = nextFiles
		}
		parseView := Reader{
			ofd:           target.ofd,
			zip:           target.zip,
			fastZip:       target.fastZip,
			rootDir:       target.rootDir,
			documentIndex: target.documentIndex,
			documentRoot:  target.documentRoot,
			files:         parseFiles,
			fileIndex:     target.fileIndex,
			encrypted:     target.encryptedSource(),
			runtime:       target.runtime,
			compatibility: target.compatibility,
			archiveLower:  target.archiveLower,
			resFileCache:  make(map[string]*parsedRes, len(defPaths)),
		}
		defer parseView.releaseZipScratch()
		for _, defPath := range defPaths {
			fullPath := target.ResPath(defPath)
			parsed, err := parseView.parseResFileContext(ctx, fullPath)
			if err != nil {
				return err
			}
			if parsed != nil {
				pendingParsed = append(pendingParsed, parsed)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSnap := baseSnap
	snapChanged := false
	if len(pendingFonts) != 0 || len(pendingMedias) != 0 || len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
		snapChanged = true
		nextByKind := cloneResourceFilesByKind(baseSnap.resourceFilesByKind)
		recordKind := func(kind, id string) {
			bucket := nextByKind[kind]
			if bucket == nil {
				bucket = make(map[string]string)
				nextByKind[kind] = bucket
			}
			bucket[id] = docResPath
		}
		if len(pendingFonts) != 0 || len(pendingParsed) != 0 {
			nextDocFonts := baseSnap.docFonts.clone()
			if nextDocFonts == nil {
				nextDocFonts = &resourceIndex[*Font]{}
			}
			nextFontCache := maps.Clone(baseSnap.fontCache)
			if nextFontCache == nil {
				nextFontCache = make(map[string]*Font, len(pendingFonts))
			}
			for _, f := range pendingFonts {
				nextDocFonts.put(f.ID, f)
				nextFontCache[f.ID] = f
				recordKind("Font", f.ID)
			}
			nextSnap.docFonts = nextDocFonts
			nextSnap.fontCache = nextFontCache
		}
		if len(pendingMedias) != 0 || len(pendingParsed) != 0 {
			nextDocMedias := baseSnap.docMedias.clone()
			if nextDocMedias == nil {
				nextDocMedias = &resourceIndex[MultiMedia]{}
			}
			nextMediaCache := maps.Clone(baseSnap.mediaCache)
			if nextMediaCache == nil {
				nextMediaCache = make(map[string]MultiMedia, len(pendingMedias))
			}
			nextDocResPaths := baseSnap.docResPaths.clone()
			if nextDocResPaths == nil {
				nextDocResPaths = &resourceIndex[string]{}
			}
			nextResMap := maps.Clone(baseSnap.resMap)
			if nextResMap == nil {
				nextResMap = make(map[string]string, len(pendingMedias))
			}
			for _, mm := range pendingMedias {
				nextDocMedias.put(mm.ID, mm)
				nextMediaCache[mm.ID] = mm
				nextDocResPaths.put(mm.ID, mm.MediaFile)
				nextResMap[mm.ID] = mm.MediaFile
				recordKind("MultiMedia", mm.ID)
			}
			nextSnap.docMedias = nextDocMedias
			nextSnap.mediaCache = nextMediaCache
			nextSnap.docResPaths = nextDocResPaths
			nextSnap.resMap = nextResMap
		}
		if len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
			nextDocSpaces := baseSnap.docColorSpaces.clone()
			if nextDocSpaces == nil {
				nextDocSpaces = &resourceIndex[*ColorSpace]{}
			}
			nextSpaceCache := maps.Clone(baseSnap.colorSpaceCache)
			if nextSpaceCache == nil {
				nextSpaceCache = make(map[string]*ColorSpace, len(pendingSpaces))
			}
			for _, cs := range pendingSpaces {
				nextDocSpaces.put(cs.ID, cs)
				nextSpaceCache[cs.ID] = cs
				recordKind("ColorSpace", cs.ID)
			}
			nextSnap.docColorSpaces = nextDocSpaces
			nextSnap.colorSpaceCache = nextSpaceCache
		}
		nextSnap.resourceFilesByKind = nextByKind
		if len(pendingParsed) != 0 {
			nextDocDrawParams := baseSnap.docDrawParams.clone()
			if nextDocDrawParams == nil {
				nextDocDrawParams = &resourceIndex[*DrawParam]{}
			}
			nextDrawParamCache := maps.Clone(baseSnap.drawParamCache)
			nextDocComposites := baseSnap.docComposites.clone()
			if nextDocComposites == nil {
				nextDocComposites = &resourceIndex[*CompositeGraphicUnit]{}
			}
			nextCompositeCache := maps.Clone(baseSnap.compositeUnitCache)
			nextResourcesRead := maps.Clone(baseSnap.resourcesRead)
			nextResFileCache := maps.Clone(target.resFileCache)
			resView := Reader{
				resFileCache:              nextResFileCache,
				resourcesRead:             nextResourcesRead,
				resourceFilesByKind:       nextByKind,
				docColorSpaces:            nextSnap.docColorSpaces,
				colorSpaceCache:           nextSnap.colorSpaceCache,
				docMedias:                 nextSnap.docMedias,
				mediaCache:                nextSnap.mediaCache,
				docResPaths:               nextSnap.docResPaths,
				resMap:                    nextSnap.resMap,
				docFonts:                  nextSnap.docFonts,
				fontCache:                 nextSnap.fontCache,
				docDrawParams:             nextDocDrawParams,
				drawParamCache:            nextDrawParamCache,
				docComposites:             nextDocComposites,
				compositeGraphicUnitCache: nextCompositeCache,
			}
			loadState := &resLoadState{}
			for _, parsed := range pendingParsed {
				resView.applyParsedRes(parsed, loadState)
			}
			target.resFileCache = resView.resFileCache
			nextSnap.resourcesRead = resView.resourcesRead
			nextSnap.resourceFilesByKind = resView.resourceFilesByKind
			nextSnap.docColorSpaces = resView.docColorSpaces
			nextSnap.colorSpaceCache = resView.colorSpaceCache
			nextSnap.docMedias = resView.docMedias
			nextSnap.mediaCache = resView.mediaCache
			nextSnap.docResPaths = resView.docResPaths
			nextSnap.resMap = resView.resMap
			nextSnap.docFonts = resView.docFonts
			nextSnap.fontCache = resView.fontCache
			nextSnap.docDrawParams = resView.docDrawParams
			nextSnap.drawParamCache = resView.drawParamCache
			nextSnap.docComposites = resView.docComposites
			nextSnap.compositeUnitCache = resView.compositeGraphicUnitCache
		}
	}
	overwroteTemplates := false
	var desiredTemplates []TemplatePage
	if e.source != nil && e.source.document != nil {
		desiredTemplates = slices.Clone(e.source.document.CommonData.TemplatePage)
	} else {
		desiredTemplates = slices.Clone(baseSnap.templates)
	}
	if len(pendingTemplates) != 0 {
		existingTpl := make(map[string]bool, len(desiredTemplates))
		for _, tpl := range desiredTemplates {
			existingTpl[tpl.ID] = true
		}
		for _, tpl := range pendingTemplates {
			if !existingTpl[tpl.ID] {
				desiredTemplates = append(desiredTemplates, tpl)
				existingTpl[tpl.ID] = true
			}
		}
	}
	if !slices.Equal(desiredTemplates, baseSnap.templates) {
		if len(desiredTemplates) < len(baseSnap.templates) || !slices.Equal(desiredTemplates[:len(baseSnap.templates)], baseSnap.templates) {
			overwroteTemplates = true
		}
		ensureNextDoc().CommonData.TemplatePage = desiredTemplates
		nextSnap.templates = desiredTemplates
		snapChanged = true
	}
	if updateAnnotations {
		if annotIndexChanged {
			ensureNextDoc().Annotations = pendingAnnotations
			target.relatedPending = true
			target.annotIndexLoaded = false
			target.annots = nil
			target.pageAnnotsLoaded = nil
			target.annotationFiles = nil
			target.pageAnnotFiles = nil
			target.pageAnnotCanon = nil
			target.annotCanon = nil
			target.annotCanonLen = 0
		} else {
			for _, pageID := range dirtyAnnotPages {
				delete(target.annots, pageID)
				delete(target.pageAnnotsLoaded, pageID)
			}
			for _, idx := range validDirty {
				pageID := prevDoc.Pages.Page[idx].ID
				delete(target.annots, pageID)
				delete(target.pageAnnotsLoaded, pageID)
			}
			target.annotCanon = nil
			target.annotCanonLen = 0
		}
	}
	if nextDoc != nil {
		target.doc = nextDoc
		if target.docPageIDs != nil && target.docPageIDsDoc == prevDoc {
			target.docPageIDsDoc = nextDoc
		}
	}
	if !samePDFDestinations(baseSnap.pdfDestinations, e.pdfDestinations) {
		nextSnap.pdfDestinations = e.pdfDestinations.clone()
		snapChanged = true
	}
	target.encryption = e.encryption
	target.bindEncryptionHold()
	if nextMemPages != nil {
		nextSnap.memPages = nextMemPages
		snapChanged = true
	}
	if nextFiles != nil {
		nextSnap.files = nextFiles
		nextSnap.deleted = nextDeleted
		nextSnap.fileNames = nil
		if nextReady != nil {
			nextSnap.pageReady = nextReady
		}
		snapChanged = true
		target.imageCatalog = nil
		target.resourceInfoCache = nil
		target.sharedResourceList = nil
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
		parsedPaths := make(map[string]bool, len(pendingParsed))
		for _, parsed := range pendingParsed {
			if parsed != nil {
				parsedPaths[cleanPackagePath(parsed.path)] = true
			}
		}
		for _, name := range writtenFiles {
			target.deleteCachedFontFaces(name)
			if target.resFileCache != nil && !parsedPaths[name] {
				delete(target.resFileCache, name)
			}
		}
	} else if len(pendingFonts) != 0 || len(pendingParsed) != 0 || updateAnnotations || overwroteTemplates {
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
	}
	if len(dirtyHeaders) > 0 && target.pageHeaders == nil {
		target.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	for _, item := range dirtyHeaders {
		delete(target.pageHeaderCache, item.path)
		target.pageHeaders.put(item.path, item.header, item.source)
	}
	if snapChanged || updateAnnotations {
		target.publishLiveSnapshotOverwrite(&nextSnap, overwroteMemPage || overwroteTemplates || overwroteRes || updateAnnotations)
	}
	return nil
}

// copySnapshotArchive 复用条目未变的独立压缩包，取消或失败不发布缓存
// 入参: ctx 取消上下文, source 原压缩包
// 返回: *zip.Reader 独立压缩包, error 复制错误
func (e *Editor) copySnapshotArchive(ctx context.Context, source *zip.Reader) (*zip.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached := e.snapshotArchive; cached != nil && slices.Equal(cached.files, source.File) {
		if cached.retained != nil {
			if archive, ok := cached.retained.get(0); ok {
				return archive, nil
			}
		}
		if archive := cached.archive.Value(); archive != nil {
			return archive, nil
		}
	}
	limit := e.runtime.snapshotSpillLimit()
	data := &editorSnapshotBuffer{spillLimit: limit, encryptSpill: e.encryption != nil}
	cleanupData := true
	defer func() {
		if cleanupData {
			_ = data.Close()
		}
	}()
	var count int64
	archive := zip.NewWriter(convertWriter{ctx: ctx, writer: data, count: &count})
	configureArchive(archive, CompressionOptions{})
	for _, file := range source.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasSuffix(file.Name, "/") {
			continue
		}
		if err := archive.Copy(file); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	reader, err := newSnapshotZipReader(data)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanupData = false
	cached := &editorSnapshotArchive{files: slices.Clone(source.File), archive: weak.Make(reader)}
	if limit > 0 && data.temp == nil && int64(len(data.chunks)) <= limit/editorSnapshotChunkSize {
		cached.retained = newRenderCache[int, *zip.Reader](e.runtime, editorSnapshotArchiveLimit)
		cached.retained.limit = int(min(limit, int64(int(^uint(0)>>1)-1)))
		cached.retained.put(0, reader, len(data.chunks)*editorSnapshotChunkSize)
	}
	e.snapshotArchive = cached
	return reader, nil
}

// saveOutput 使用输出事务提交文档并释放失败事务
// 入参: ctx 取消上下文, target 保存目标, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) saveOutput(ctx context.Context, target Output, options WriteOptions) (n int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if target == nil {
		return 0, ErrSaveTarget
	}
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if format != FormatOFD {
		if _, err := e.resolveDocumentFormatPassword(format, options); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	writer, err := target.Begin(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			abortErr := writer.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	n, err = e.WriteToWithOptions(ctx, writer, options)
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	err = writer.Commit()
	committed = true
	return n, err
}

// writePagesTo 按指定顺序将页面另存为独立OFD，不修改当前文档或撤销记录
// 保留描述信息并生成新文档标识，迁移相关资源、目录、注释和签章外观，移除指向未选页面的跳转
// 快照只准备所选页面，关联引用由页面导入流程统一筛选，沿用当前后端及字体来源
// 签名凭据不代表另存文件验签有效；进度与取消复用OnWriteProgress，另含snapshot、ids和commit阶段
// 入参: writer 输出流, indexes 从0开始的页面索引，不可重复或为空
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) writePagesTo(writer io.Writer, indexes []int) (int64, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if len(indexes) == 0 {
		return 0, fmt.Errorf("no pages selected")
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return 0, err
	}
	progress := editorProgress(e.OnWriteProgress).withContext(ctx)
	if err := progress.report("snapshot", 0, 0); err != nil {
		return 0, err
	}
	snapshot := *e
	snapshot.pages = make([]PageContent, len(indexes))
	if e.source != nil {
		source := *e.source
		subsetPages := make(map[string]*editorSourcePage, len(indexes))
		source.basePages = subsetPages
		source.pageOverrides = make(map[string]*editorSourcePage)
		source.loadedPages = maps.Clone(source.loadedPages)
		source.origins = maps.Clone(source.origins)
		source.objectPage = maps.Clone(source.objectPage)
		source.annotationPages = nil
		for _, index := range indexes {
			id := e.pages[index].ID
			if page := e.source.page(id); page != nil {
				subsetPages[id] = page
			}
		}
		snapshot.source = &source
	}
	positions := make([]int, len(indexes))
	for i, index := range indexes {
		snapshot.pages[i] = e.pages[index]
		positions[i] = i
	}
	if err := snapshot.compressPatternPaints(); err != nil {
		return 0, err
	}
	reader, _, err := snapshot.snapshotReader(ctx, progress)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	selected := NewEditor()
	selected.SetRuntime(e.runtime)
	selected.SetCompatibility(e.compatibility)
	selected.SetRenderBackends(e.backends)
	selected.SetFontDirs(e.fontDirs...)
	selected.SetFontFS(e.fontFS...)
	selected.encryption = e.encryption
	selected.syncEncryptionHold()
	defer selected.Close()
	selected.optimizedImages = maps.Clone(e.optimizedImages)
	id := selected.Info.DocID
	selected.Info = cloneEditorData(e.Info)
	selected.Info.DocID = id
	selected.Info.Cover = ""
	selected.OnWriteProgress = e.OnWriteProgress
	if _, err := selected.ImportPagesContext(ctx, reader, positions, 0, PageImportOptions{Outlines: true, OnProgress: e.OnWriteProgress}); err != nil {
		return 0, err
	}
	if e.Info.Cover != "" {
		coverPath := cleanPackagePath(resolveResourcePath("OFD.xml", "", e.Info.Cover))
		if validPackagePath(coverPath) {
			if coverData, coverErr := reader.readFileViewContext(ctx, coverPath); coverErr == nil {
				targetCover := packageAvailableName(selected.source.reader, selected.source.reader.files, selected.packageName(path.Join("Res", path.Base(coverPath))))
				selected.source.reader.files[targetCover] = bytes.Clone(coverData)
				selected.source.reader.clearPackageFileDeleted(targetCover)
				selected.Info.Cover = "/" + targetCover
			}
		}
	}
	if e.output != nil {
		return selected.WriteToWithOptions(e.output.ctx, writer, WriteOptions{Compression: e.output.options, OutputPassword: e.output.outputPassword, AllowDecrypted: e.output.allowDecrypted})
	}
	return selected.WriteTo(writer)
}

// encodePagesParallel 在有界并发滑动窗口内并行执行页XML编码与Deflate压缩，并严格按确定页序交付主Goroutine拼装
// 入参: ctx 取消上下文, pages 待编码页面切片, names 对应包内路径切片, withHeader 是否写XML头, needScan 是否执行引用扫描, boundMask 可选页级图元编号采集掩码, progress 进度回调, onPage 确定页序消费回调
// 返回: error 首个编码、写入或取消错误
func (e *Editor) encodePagesParallel(ctx context.Context, pages []PageContent, names []string, withHeader, needScan bool, boundMask []bool, progress editorProgress, onPage func(index int, name string, staged *editorStagedPage, scan *editorReferenceScan) error) error {
	total := len(pages)
	if total == 0 {
		return nil
	}
	workers := conversionWorkers(ctx)
	if workers < 1 {
		workers = 1
	}
	if workers > total {
		workers = total
	}
	window := min(total, workers*2)
	storeOnly := e.output != nil && e.output.storeOnly
	optimize := e.output != nil && e.output.options.Mode != CompressionUnchanged
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, window)
	slots := make([]chan ofdParallelPageResult, window)
	for i := range slots {
		slots[i] = make(chan ofdParallelPageResult, 1)
	}
	var inFlight atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var deflater *gfxgo.FlateWriter
			if !storeOnly {
				level := 6
				if optimize {
					level = 9
				}
				deflater = gfxgo.AcquireFlateWriter(io.Discard, level)
				defer gfxgo.ReleaseFlateWriter(deflater)
			}
			var xmlBuf, compBuf bytes.Buffer
			for idx := range jobs {
				bound := boundMask != nil && boundMask[idx]
				staged, scan, err := encodeParallelPage(runCtx, e, pages[idx], names[idx], withHeader, needScan, bound, storeOnly, deflater, &xmlBuf, &compBuf, &inFlight)
				slots[idx%window] <- ofdParallelPageResult{name: names[idx], staged: staged, scan: scan, err: err}
			}
		}()
	}
	submitted := 0
	for submitted < window {
		jobs <- submitted
		submitted++
	}
	var firstErr error
	for i := 0; i < submitted; i++ {
		res := <-slots[i%window]
		if firstErr == nil {
			if progress != nil {
				if err := progress.report("pages", i, total); err != nil {
					firstErr = err
					cancel()
				}
			}
			if firstErr == nil {
				if res.err != nil {
					firstErr = res.err
					cancel()
				} else if err := onPage(i, res.name, res.staged, res.scan); err != nil {
					firstErr = err
					cancel()
				}
			}
		}
		if res.staged != nil {
			if len(res.staged.data) > 0 {
				inFlight.Add(-int64(len(res.staged.data)))
			}
			if firstErr != nil {
				res.staged.cleanup()
			}
		}
		if firstErr == nil && submitted < total {
			jobs <- submitted
			submitted++
		}
	}
	close(jobs)
	wg.Wait()
	return firstErr
}

// attachPreallocatedFont 按共享资源中心预分配的最终文档级ID零重映射挂载嵌入字体资源
// 入参: id 最终文档级ID, parsed 已解析字体资源, metrics 字体度量, checksum 内容摘要
func (e *Editor) attachPreallocatedFont(id string, parsed *FontResource, metrics FontMetrics, checksum [32]byte) {
	if e == nil || parsed == nil || id == "" {
		return
	}
	e.observeUnitID(id)
	if e.fonts[id] != nil || e.lookupFontResource(id) != nil {
		return
	}
	key := editorResourceKey{checksum: checksum}
	definition := parsed.Font
	definition.ID = id
	name := e.packageName("Res/Fonts/Font_" + id + parsed.Extension)
	definition.FontFile = "/" + name
	e.resources = append(e.resources, editorResource{
		name:       name,
		data:       parsed.Data,
		font:       &definition,
		drawSource: editorSessionNewFontMark,
	})
	e.recordFontResource(&definition)
	e.fonts[id] = parsed
	if metrics != nil {
		e.fontMetrics[id] = metrics
	}
	if _, exists := e.resourceID[key]; !exists {
		e.resourceID[key] = id
	}
}

// attachPreallocatedExternalFont 按共享资源中心预分配的最终文档级ID零重映射挂载外部字体声明
// 入参: id 最终文档级ID, fontDef 外部字体声明
func (e *Editor) attachPreallocatedExternalFont(id string, fontDef *Font) {
	if e == nil || fontDef == nil || id == "" {
		return
	}
	e.observeUnitID(id)
	if e.lookupFontResource(id) != nil {
		return
	}
	var keyBuf strings.Builder
	keyBuf.Grow(len(fontDef.FontName) + len(fontDef.FamilyName) + len(fontDef.Charset) + 5)
	keyBuf.WriteString(fontDef.FontName)
	keyBuf.WriteByte(0)
	keyBuf.WriteString(fontDef.FamilyName)
	keyBuf.WriteByte(0)
	keyBuf.WriteString(fontDef.Charset)
	keyBuf.WriteByte(0)
	if fontDef.Bold {
		keyBuf.WriteByte('1')
	} else {
		keyBuf.WriteByte('0')
	}
	if fontDef.Italic {
		keyBuf.WriteByte('1')
	} else {
		keyBuf.WriteByte('0')
	}
	key := editorResourceKey{checksum: pdfFastDigest32([]byte(keyBuf.String())), kind: "Font/external"}
	copyDef := *fontDef
	copyDef.ID = id
	e.resources = append(e.resources, editorResource{font: &copyDef})
	e.recordFontResource(&copyDef)
	if _, exists := e.resourceID[key]; !exists {
		e.resourceID[key] = id
	}
}

// attachPreallocatedImage 按共享资源中心预分配的最终文档级ID零重映射挂载已预处理图像资源
// 入参: id 最终文档级ID, data 图像字节, size 像素尺寸, format 格式名, checksum SHA-256摘要, opt 压缩配置, hasOpt 是否已优化
func (e *Editor) attachPreallocatedImage(id string, data []byte, size image.Point, format string, checksum [32]byte, opt CompressionOptions, hasOpt bool) {
	if e == nil || id == "" {
		return
	}
	e.observeUnitID(id)
	if _, exists := e.images[id]; exists {
		return
	}
	key := editorResourceKey{checksum: checksum, index: -1}
	extension := format
	if extension == "jpeg" {
		extension = "jpg"
	} else if extension == "jbig2" {
		extension = "jb2"
	}
	name := e.packageName("Res/Images/Image_" + id + "." + extension)
	e.resources = append(e.resources, editorResource{
		name:  name,
		data:  data,
		image: &MultiMedia{ID: id, Type: "Image", Format: strings.ToUpper(format), MediaFile: "/" + name},
	})
	e.images[id] = size
	if _, exists := e.resourceID[key]; !exists {
		e.resourceID[key] = id
	}
	if hasOpt {
		e.markOptimizedImageHash(checksum, opt)
	}
}

// attachPreallocatedColorSpace 按共享资源中心预分配的最终文档级ID零重映射挂载ICC颜色空间资源
// 入参: id 最终文档级ID, model 颜色模型, profile 已解析色彩配置, icc 原始ICC字节
func (e *Editor) attachPreallocatedColorSpace(id, model string, profile *colorProfile, icc []byte) {
	if e == nil || id == "" {
		return
	}
	e.observeUnitID(id)
	space := ColorSpace{ID: id, Type: model, BitsPerComponent: 8, profile: profile}
	resource := editorResource{space: &space, pinned: true}
	if len(icc) > 0 {
		key := editorResourceKey{checksum: sha256.Sum256(icc), index: -1, kind: "ColorSpace/" + model}
		if existID := e.resourceID[key]; existID != "" {
			for _, existing := range e.resources {
				if existing.space != nil && existing.space.ID == existID && bytes.Equal(existing.data, icc) {
					space.Profile = existing.space.Profile
					break
				}
			}
		}
		if space.Profile == "" {
			resource.name = e.packageName("Res/ColorSpaces/ColorSpace_" + id + ".icc")
			resource.data = bytes.Clone(icc)
			space.Profile = "/" + resource.name
			e.resourceID[key] = id
		}
	}
	e.resources = append(e.resources, resource)
}

// preparePlaintextSinglePass 对新建纯内存文档执行单遍全页扫描，同时预填充资源选择表与字体用字缓存，将writePlaintext三遍扫描合为一遍
// 入参: ctx 取消上下文
// 返回: func() 退出清理函数, error 扫描或取消错误
func (e *Editor) preparePlaintextSinglePass(ctx context.Context) (func(), error) {
	if e.source != nil || len(e.origins) != 0 || len(e.removedPages) != 0 {
		return func() {}, nil
	}
	_, templateFiles := e.usedOwnedTemplates()
	if len(templateFiles) != 0 {
		return func() {}, nil
	}
	needResources := e.output == nil || e.output.resources == nil || e.output.resources.owner != e
	needFonts := !(e.precollectedFontValid && e.precollectedFontRevision == e.revision)
	if !needResources && !needFonts {
		return func() {}, nil
	}
	used := make(map[string]bool)
	retainAll := false
	if len(e.outlines) != 0 {
		refs := editorResourceRefs{ids: used, files: make(map[string]bool)}
		if _, safe := refs.scanContext(ctx, bytes.NewReader(e.outlines), e.packageName("Document.xml")); !safe {
			retainAll = true
		}
	}
	hasDraw := false
	var fontUsage map[string]*editorFontUsage
	var fontMapped map[string]bool
	if needFonts {
		for _, res := range e.resources {
			if res.draw != nil {
				hasDraw = true
				break
			}
		}
		if !hasDraw && e.backends.FontResources != nil {
			for _, res := range e.resources {
				if res.font == nil || res.font.FontFile == "" || res.name == "" || len(res.data) == 0 {
					continue
				}
				if res.font.Charset != "" && !strings.EqualFold(res.font.Charset, "unicode") {
					continue
				}
				if bytes.HasPrefix(res.data, []byte("ttcf")) {
					continue
				}
				if fontUsage == nil {
					fontUsage = make(map[string]*editorFontUsage)
					fontMapped = make(map[string]bool)
				}
				fontUsage[res.font.ID] = newEditorFontUsage()
			}
		}
	}
	var collector editorMemoryFontCollector
	if len(fontUsage) > 0 {
		collector = editorMemoryFontCollector{editor: e, ctx: ctx, used: fontUsage, mapped: fontMapped}
	}
	fontNested := false
	for i, page := range e.pages {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return func() {}, err
			}
		}
		collectActionReferences(page.Actions, used)
		for _, layer := range page.Content.Layer {
			if layer.DrawParam != "" {
				used[layer.DrawParam] = true
			}
			for _, object := range layer.Objects {
				collectObjectReferences(object, used)
				e.collectInlineCompositeReferences(object, used)
				if len(fontUsage) > 0 && !fontNested {
					if editorObjectFontScan(object) {
						collector.hasResourceRef = false
						if err := collector.collectObject(object); err != nil {
							return func() {}, err
						}
						if collector.hasResourceRef {
							fontNested = true
						}
					} else if object.Type == "TextObject" || object.Type == "Text" {
						if err := e.collectTextFontUsagePtr(ctx, object.TextObject, fontUsage, fontMapped); err != nil {
							return func() {}, err
						}
					}
				}
			}
		}
	}
	if retainAll {
		for _, res := range e.resources {
			if res.font != nil {
				used[res.font.ID] = true
			}
			if res.image != nil {
				used[res.image.ID] = true
			}
			if res.space != nil {
				used[res.space.ID] = true
			}
			used[res.definition()] = true
		}
	}
	normalizeResourceReferences(used)
	definitions := make(map[string]int)
	var pending []string
	for index, res := range e.resources {
		if id := res.definition(); id != "" {
			definitions[id] = index
			if used[id] {
				pending = append(pending, id)
			}
		}
	}
	for len(pending) != 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		index, ok := definitions[id]
		if !ok {
			continue
		}
		delete(definitions, id)
		for _, ref := range e.resources[index].references {
			used[ref] = true
			if _, ok := definitions[ref]; ok {
				pending = append(pending, ref)
			}
		}
	}
	var selFonts, selImages []editorResource
	var selSpaces []ColorSpace
	selFiles := make(map[string]bool)
	for _, res := range e.resources {
		if res.definition() != "" && used[res.definition()] {
			selFiles[res.name] = true
		}
		if res.font != nil && used[res.font.ID] {
			selFonts = append(selFonts, res)
		}
		if res.image != nil && used[res.image.ID] {
			selImages = append(selImages, res)
		}
		if res.space != nil && used[res.space.ID] {
			selSpaces = append(selSpaces, *res.space)
		}
	}
	prevOutput := e.output
	var prevRes *editorResourceSelection
	if e.output != nil {
		prevRes = e.output.resources
	}
	if needResources {
		if e.output == nil {
			e.output = &outputOptimization{ctx: ctx}
		}
		e.output.resources = &editorResourceSelection{
			owner:  e,
			fonts:  selFonts,
			images: selImages,
			spaces: selSpaces,
			files:  selFiles,
			extra:  make(map[string][]byte),
		}
	}
	prevPreValid := e.precollectedFontValid
	prevPreRev := e.precollectedFontRevision
	prevPreUsage := e.precollectedFontUsage
	prevPreMapped := e.precollectedFontMapped
	installedFonts := false
	if needFonts && !hasDraw && !fontNested && len(fontUsage) > 0 {
		e.precollectedFontUsage = fontUsage
		e.precollectedFontMapped = fontMapped
		e.precollectedFontRevision = e.revision
		e.precollectedFontValid = true
		installedFonts = true
	}
	return func() {
		if needResources {
			if prevOutput == nil {
				e.output = nil
			} else {
				e.output.resources = prevRes
			}
		}
		if installedFonts {
			e.precollectedFontUsage = prevPreUsage
			e.precollectedFontMapped = prevPreMapped
			e.precollectedFontRevision = prevPreRev
			e.precollectedFontValid = prevPreValid
		}
	}, nil
}

// abort 在出错或取消时释放流式写出器持有的缓冲与并发管线
func (s *pdfStreamOFDSink) abort() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	if s.pipeline != nil {
		s.pipeline.close()
	}
	if s.archive != nil {
		_ = s.archive.Close()
	}
	releaseBufferedOutput(s.bw)
	s.bw = nil
}

// scanPageResourcesAndFonts 单遍收集单页动作与图层对象引用的资源ID和字体使用集合
// 入参: ctx 取消上下文, e 编辑器, page 页面内容
// 返回: error 扫描或取消错误
func (s *pdfStreamOFDSink) scanPageResourcesAndFonts(ctx context.Context, e *Editor, page *PageContent) error {
	collectActionReferences(page.Actions, s.usedIDs)
	collector := editorMemoryFontCollector{editor: e, ctx: ctx, used: s.fontUsage, mapped: s.fontMapped}
	for _, layer := range page.Content.Layer {
		if layer.DrawParam != "" {
			s.usedIDs[layer.DrawParam] = true
		}
		for _, object := range layer.Objects {
			collectObjectReferences(object, s.usedIDs)
			e.collectInlineCompositeReferences(object, s.usedIDs)
			if editorObjectFontScan(object) {
				collector.hasResourceRef = false
				if err := collector.collectObject(object); err != nil {
					return err
				}
				if collector.hasResourceRef {
					s.hasNested = true
				}
				continue
			}
			if object.Type == "TextObject" || object.Type == "Text" {
				if err := s.recordTextUsage(ctx, e, object.TextObject); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// recordTextUsage 确保字体使用桶就绪并收集单个TextObject的字符与字形
// 入参: ctx 取消上下文, e 编辑器, obj 文本对象
// 返回: error 收集错误
func (s *pdfStreamOFDSink) recordTextUsage(ctx context.Context, e *Editor, obj *TextObject) error {
	if obj == nil || obj.Font == "" {
		return nil
	}
	if s.fontUsage[obj.Font] == nil {
		s.fontUsage[obj.Font] = newEditorFontUsage()
	}
	return e.collectTextFontUsagePtr(ctx, obj, s.fontUsage, s.fontMapped)
}

// hasStreamedPages 返回当前流式写出器是否已有页面写入ZIP并清空图层
// 返回: bool 是否已有页面流式写出
func (s *pdfStreamOFDSink) hasStreamedPages() bool {
	return s != nil && len(s.streamedPages) > 0
}

// recordSeenEdge 记录尚未成模板的单次边缘静态对象摘要并维持有界候选集合，允许文档任意页新模板增量触发
// 入参: key 边缘对象模板键, pageIdx 首次出现的编辑器页索引
func (s *pdfStreamOFDSink) recordSeenEdge(key editorTemplateObjectKey, pageIdx int) {
	if s.seenEdge == nil {
		s.seenEdge = make(map[editorTemplateObjectKey]int, 32)
	}
	if len(s.seenEdgeOrder) >= 4096 {
		evict := s.seenEdgeOrder[:1024]
		for _, oldKey := range evict {
			delete(s.seenEdge, oldKey)
		}
		copy(s.seenEdgeOrder, s.seenEdgeOrder[1024:])
		s.seenEdgeOrder = s.seenEdgeOrder[:len(s.seenEdgeOrder)-1024]
	}
	s.seenEdge[key] = pageIdx
	s.seenEdgeOrder = append(s.seenEdgeOrder, key)
}

// stripEdgeFromPendingPage 对仍在短缓冲窗口内的前序未刷盘页剥离指定边缘模板对象并绑定模板标识
// 入参: ctx 取消上下文, e 主编辑器, targetIdx 目标页索引, key 模板对象键, tplID 模板标识
// 返回: error 编码或取消错误
func (s *pdfStreamOFDSink) stripEdgeFromPendingPage(ctx context.Context, e *Editor, targetIdx int, key editorTemplateObjectKey, tplID string) error {
	if targetIdx < 0 || targetIdx >= len(e.pages) {
		return nil
	}
	inPending := false
	for _, idx := range s.pendingPages {
		if idx == targetIdx {
			inPending = true
			break
		}
	}
	if !inPending {
		return nil
	}
	page := &e.pages[targetIdx]
	if s.streamedPages[page.ID] || page.Area != key.pageArea || len(page.PageRes) != 0 || len(page.Content.Layer) != 1 {
		return nil
	}
	layer := &page.Content.Layer[0]
	if layer.DrawParam != "" || (layer.Type != "" && layer.Type != "Body") || len(layer.Objects) == 0 {
		return nil
	}
	if key.zOrder == "Background" {
		if digest, ok, err := editorStaticTemplateObject(ctx, layer.Objects[0], nil); err != nil {
			return err
		} else if ok && digest == key.digest {
			layer.Objects = layer.Objects[1:]
			bindPageTemplate(page, tplID, "Background", false)
		}
		return nil
	}
	last := len(layer.Objects) - 1
	if digest, ok, err := editorStaticTemplateObject(ctx, layer.Objects[last], nil); err != nil {
		return err
	} else if ok && digest == key.digest {
		layer.Objects = layer.Objects[:last]
		bindPageTemplate(page, tplID, "Foreground", true)
	}
	return nil
}

// stripAndPromotePageTemplates 扫描页面首尾静态对象，动态复用已有模板页或按需增量创建新模板页并剥离图元
// 入参: ctx 取消上下文, e 主编辑器, pageIdx 编辑器页索引
// 返回: error 编码、模板创建或取消错误
func (s *pdfStreamOFDSink) stripAndPromotePageTemplates(ctx context.Context, e *Editor, pageIdx int) error {
	page := &e.pages[pageIdx]
	if page.Area.PhysicalBox == "" || len(page.PageRes) != 0 || len(page.Content.Layer) != 1 {
		return nil
	}
	layer := &page.Content.Layer[0]
	if layer.DrawParam != "" || (layer.Type != "" && layer.Type != "Body") || len(layer.Objects) == 0 {
		return nil
	}
	for len(layer.Objects) > 0 {
		digest, ok, err := editorStaticTemplateObject(ctx, layer.Objects[0], nil)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		key := editorTemplateObjectKey{pageArea: page.Area, zOrder: "Background", digest: digest}
		if tplID, active := s.activeTpls[key]; active {
			layer.Objects = layer.Objects[1:]
			bindPageTemplate(page, tplID, "Background", false)
			continue
		}
		if firstPage, seen := s.seenEdge[key]; seen && firstPage != pageIdx {
			tplID, err := e.addOwnedTemplatePage(ctx, page.Area, []GraphicObject{editorClearGraphicObjectID(layer.Objects[0])}, "Background", "")
			if err != nil {
				return err
			}
			if s.activeTpls == nil {
				s.activeTpls = make(map[editorTemplateObjectKey]string, 8)
			}
			s.activeTpls[key] = tplID
			delete(s.seenEdge, key)
			layer.Objects = layer.Objects[1:]
			bindPageTemplate(page, tplID, "Background", false)
			if err := s.stripEdgeFromPendingPage(ctx, e, firstPage, key, tplID); err != nil {
				return err
			}
			continue
		}
		s.recordSeenEdge(key, pageIdx)
		break
	}
	var fgBound []string
	for len(layer.Objects) > 0 {
		last := len(layer.Objects) - 1
		digest, ok, err := editorStaticTemplateObject(ctx, layer.Objects[last], nil)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		key := editorTemplateObjectKey{pageArea: page.Area, zOrder: "Foreground", digest: digest}
		if tplID, active := s.activeTpls[key]; active {
			layer.Objects = layer.Objects[:last]
			fgBound = append(fgBound, tplID)
			continue
		}
		if firstPage, seen := s.seenEdge[key]; seen && firstPage != pageIdx {
			tplID, err := e.addOwnedTemplatePage(ctx, page.Area, []GraphicObject{editorClearGraphicObjectID(layer.Objects[last])}, "Foreground", "")
			if err != nil {
				return err
			}
			if s.activeTpls == nil {
				s.activeTpls = make(map[editorTemplateObjectKey]string, 8)
			}
			s.activeTpls[key] = tplID
			delete(s.seenEdge, key)
			layer.Objects = layer.Objects[:last]
			fgBound = append(fgBound, tplID)
			if err := s.stripEdgeFromPendingPage(ctx, e, firstPage, key, tplID); err != nil {
				return err
			}
			continue
		}
		s.recordSeenEdge(key, pageIdx)
		break
	}
	for i := len(fgBound) - 1; i >= 0; i-- {
		bindPageTemplate(page, fgBound[i], "Foreground", false)
	}
	return nil
}

// offerPage 接收单页转换完成通知，动态剥离与增量创建公共页眉页脚模板页，并始终以1页滑窗流式压写释放AST
// 入参: ctx 取消上下文, e 主编辑器, pageIdx 编辑器页索引
// 返回: error 探测、模板提升、编码或写入错误
func (s *pdfStreamOFDSink) offerPage(ctx context.Context, e *Editor, pageIdx int) error {
	if s == nil || s.closed || e == nil || e.source != nil || len(e.origins) != 0 || pageIdx < 0 || pageIdx >= len(e.pages) {
		return nil
	}
	if err := s.stripAndPromotePageTemplates(ctx, e, pageIdx); err != nil {
		return err
	}
	s.pendingPages = append(s.pendingPages, pageIdx)
	if len(s.pendingPages) < 2 {
		return nil
	}
	flushIdx := s.pendingPages[0]
	copy(s.pendingPages, s.pendingPages[1:])
	s.pendingPages = s.pendingPages[:len(s.pendingPages)-1]
	return s.flushPage(ctx, e, flushIdx)
}

// flushPage 单遍采集本页资源与用字、借用池化缓冲序列化压写进流式ZIP并当场释放页面图元AST
// 入参: ctx 取消上下文, e 主编辑器, pageIdx 编辑器页索引
// 返回: error 编码、写入或取消错误
func (s *pdfStreamOFDSink) flushPage(ctx context.Context, e *Editor, pageIdx int) error {
	if s == nil || s.closed || e == nil || e.source != nil || len(e.origins) != 0 || pageIdx < 0 || pageIdx >= len(e.pages) {
		return nil
	}
	page := &e.pages[pageIdx]
	if s.streamedPages[page.ID] {
		return nil
	}
	if err := s.scanPageResourcesAndFonts(ctx, e, page); err != nil {
		return err
	}
	name := packagePagePath(e.packageDirectory(), page.ID)
	header := zip.FileHeader{Name: name, Method: zip.Deflate}
	if s.pipeline != nil && !s.pipeline.syncDirect {
		buf := acquireOutputBytesBuf(max(s.lastPageXMLBytes, 4096))
		x := acquireOFDXML(buf, true)
		x.ctx = ctx
		x.page(*page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			releaseOutputBytesBuf(buf)
			return err
		}
		s.lastPageXMLBytes = buf.Len()
		if err := s.pipeline.submitEntryBuf(header, buf); err != nil {
			return err
		}
	} else {
		s.xmlBuf.Reset()
		x := acquireOFDXML(&s.xmlBuf, true)
		x.ctx = ctx
		x.page(*page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			return err
		}
		s.lastPageXMLBytes = s.xmlBuf.Len()
		if s.pipeline != nil {
			if err := s.pipeline.submitEntry(header, s.xmlBuf.Bytes()); err != nil {
				return err
			}
		} else if err := e.writeOutputEntry(s.archive, header, s.xmlBuf.Bytes()); err != nil {
			return err
		}
	}
	s.streamedPages[page.ID] = true
	page.Content.Layer = nil
	return nil
}

// finish 写出残留页面、批注、非紧凑字体子集、引用资源、DocumentRes.xml、Document.xml与OFD.xml并关闭ZIP
// 入参: ctx 取消上下文, e 主编辑器, pendingAnnots 待写出页批注切片, progress 写出进度回调
// 返回: int64 写入总字节数, error 编码或写入错误
func (s *pdfStreamOFDSink) finish(ctx context.Context, e *Editor, pendingAnnots []pdfPendingPageAnnotation, progress editorProgress) (int64, error) {
	if err := e.validate(); err != nil {
		s.abort()
		return 0, err
	}
	if err := progress.report("write", 0, 0); err != nil {
		s.abort()
		return 0, err
	}
	writeEntry := func(name string, data []byte, precompressed bool) error {
		method := uint16(zip.Deflate)
		if precompressed || isPrecompressedOutputData(name, data) {
			method = zip.Store
		}
		header := zip.FileHeader{Name: name, Method: method}
		if s.pipeline != nil {
			return s.pipeline.submitEntry(header, data)
		}
		return e.writeOutputEntry(s.archive, header, data)
	}
	if len(e.outlines) != 0 {
		refs := editorResourceRefs{ids: s.usedIDs, files: make(map[string]bool)}
		_, _ = refs.scanContext(ctx, bytes.NewReader(e.outlines), e.packageName("Document.xml"))
	}
	for i := range e.pages {
		if s.streamedPages[e.pages[i].ID] {
			continue
		}
		if err := s.flushPage(ctx, e, i); err != nil {
			s.abort()
			return 0, err
		}
	}
	var annotIndexBuf bytes.Buffer
	annotPartName := ""
	if len(pendingAnnots) > 0 {
		byPage := make(map[int][]byte, len(pendingAnnots))
		var pageOrder []int
		for _, item := range pendingAnnots {
			if item.editorIdx < 0 || item.editorIdx >= len(e.pages) || len(item.data) == 0 {
				continue
			}
			if _, exists := byPage[item.editorIdx]; !exists {
				pageOrder = append(pageOrder, item.editorIdx)
			}
			byPage[item.editorIdx] = append(byPage[item.editorIdx], item.data...)
		}
		if len(pageOrder) > 0 {
			annotPartName = e.packageName("Annotations.xml")
			annotIndexBuf.WriteString(`<ofd:Annotations xmlns:ofd="`)
			annotIndexBuf.WriteString(ofdNamespace2016)
			annotIndexBuf.WriteString(`">`)
			pagePrefix := `<ofd:PageAnnot xmlns:ofd="` + ofdNamespace2016 + `">`
			pageSuffix := `</ofd:PageAnnot>`
			annotRefs := editorResourceRefs{ids: s.usedIDs, files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
			for _, idx := range pageOrder {
				added := bytes.TrimPrefix(byPage[idx], []byte(xml.Header))
				content := make([]byte, 0, len(pagePrefix)+len(added)+len(pageSuffix))
				content = append(content, pagePrefix...)
				content = append(content, added...)
				content = append(content, pageSuffix...)
				file := e.packageName(path.Join("Annotations", "Page_"+e.pages[idx].ID+".xml"))
				if _, safe := annotRefs.scanContext(ctx, bytes.NewReader(content), file); !safe {
					s.hasNested = true
				}
				if err := writeEntry(file, content, false); err != nil {
					s.abort()
					return 0, err
				}
				annotIndexBuf.WriteString(`<ofd:Page PageID="`)
				_ = xml.EscapeText(&annotIndexBuf, []byte(e.pages[idx].ID))
				annotIndexBuf.WriteString(`"><ofd:FileLoc>/`)
				_ = xml.EscapeText(&annotIndexBuf, []byte(file))
				annotIndexBuf.WriteString(`</ofd:FileLoc></ofd:Page>`)
			}
			annotIndexBuf.WriteString(`</ofd:Annotations>`)
			if err := writeEntry(annotPartName, annotIndexBuf.Bytes(), false); err != nil {
				s.abort()
				return 0, err
			}
			for id, usage := range annotRefs.fonts {
				if s.fontUsage[id] == nil {
					s.fontUsage[id] = newEditorFontUsage()
				}
				if usage.unsafe {
					s.fontUsage[id].unsafe = true
					continue
				}
				s.fontUsage[id].merge(usage, false)
			}
		}
	}
	templates, templateFiles := e.usedOwnedTemplates()
	for _, res := range e.resources {
		if !templateFiles[res.name] {
			continue
		}
		var tplPage PageContent
		if err := xml.Unmarshal(res.data, &tplPage); err == nil {
			if err := s.scanPageResourcesAndFonts(ctx, e, &tplPage); err != nil {
				s.abort()
				return 0, err
			}
		}
		for _, ref := range res.references {
			s.usedIDs[ref] = true
		}
	}
	normalizeResourceReferences(s.usedIDs)
	definitions := make(map[string]int)
	var pendingDefs []string
	for idx, res := range e.resources {
		if id := res.definition(); id != "" {
			definitions[id] = idx
			if s.usedIDs[id] {
				pendingDefs = append(pendingDefs, id)
			}
		}
	}
	for len(pendingDefs) != 0 {
		id := pendingDefs[len(pendingDefs)-1]
		pendingDefs = pendingDefs[:len(pendingDefs)-1]
		idx, ok := definitions[id]
		if !ok {
			continue
		}
		delete(definitions, id)
		for _, ref := range e.resources[idx].references {
			s.usedIDs[ref] = true
			if _, ok := definitions[ref]; ok {
				pendingDefs = append(pendingDefs, ref)
			}
		}
	}
	var fonts, images []editorResource
	var spaces []ColorSpace
	defFiles := make(map[string]bool)
	for _, res := range e.resources {
		if res.definition() != "" && s.usedIDs[res.definition()] {
			defFiles[res.name] = true
		}
		if res.font != nil && s.usedIDs[res.font.ID] {
			fonts = append(fonts, res)
		}
		if res.image != nil && s.usedIDs[res.image.ID] {
			images = append(images, res)
		}
		if res.space != nil && s.usedIDs[res.space.ID] {
			spaces = append(spaces, *res.space)
		}
	}
	if s.hasNested || len(defFiles) > 0 {
		defRefs := editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
		for _, res := range e.resources {
			if res.definition() == "" || !defFiles[res.name] {
				continue
			}
			_, _ = defRefs.scanContext(ctx, bytes.NewReader(res.data), res.name)
		}
		for id, usage := range defRefs.fonts {
			if s.fontUsage[id] == nil {
				s.fontUsage[id] = newEditorFontUsage()
			}
			if usage.unsafe {
				s.fontUsage[id].unsafe = true
				continue
			}
			s.fontUsage[id].merge(usage, false)
		}
	}
	subsetted := make(map[string][]byte)
	if e.backends.FontResources != nil {
		type fontSubJob struct {
			name   string
			data   []byte
			parsed *FontResource
			usage  *editorFontUsage
		}
		var jobs []fontSubJob
		for _, res := range fonts {
			if res.font.FontFile == "" || res.name == "" || len(res.data) == 0 {
				continue
			}
			if res.font.Charset != "" && !strings.EqualFold(res.font.Charset, "unicode") {
				continue
			}
			if bytes.HasPrefix(res.data, []byte("ttcf")) {
				continue
			}
			usage := s.fontUsage[res.font.ID]
			if usage == nil || usage.unsafe || (len(usage.chars) == 0 && len(usage.glyphs) == 0) {
				continue
			}
			parsed := e.fonts[res.font.ID]
			if parsed == nil {
				var err error
				parsed, err = e.backends.FontResources.OpenFontResource(FontFile{Data: res.data}, 0)
				if err != nil {
					continue
				}
				e.fonts[res.font.ID] = parsed
			}
			if parsed.CanSubset {
				jobs = append(jobs, fontSubJob{name: res.name, data: res.data, parsed: parsed, usage: usage})
			}
		}
		if len(jobs) > 0 {
			runJob := func(j fontSubJob) []byte {
				var chars []rune
				if len(j.usage.chars) > 0 {
					chars = make([]rune, 0, len(j.usage.chars))
					for ch := range j.usage.chars {
						chars = append(chars, ch)
					}
					slices.Sort(chars)
				}
				var explicit []uint16
				if len(j.usage.glyphs) > 0 {
					explicit = make([]uint16, 0, len(j.usage.glyphs))
					for gid := range j.usage.glyphs {
						explicit = append(explicit, gid)
					}
					slices.Sort(explicit)
				}
				idSet := make(map[uint16]bool, len(chars)+len(explicit))
				for _, gid := range explicit {
					idSet[gid] = true
				}
				if j.parsed != nil && j.parsed.FontMetrics != nil {
					for _, ch := range chars {
						if gid := j.parsed.GlyphIndex(ch); gid != 0 {
							idSet[gid] = true
						}
					}
				}
				ids := make([]uint16, 0, len(idSet))
				for gid := range idSet {
					ids = append(ids, gid)
				}
				slices.Sort(ids)
				var sfnt *basefont.SFNT
				if j.parsed != nil {
					if fm, ok := j.parsed.FontMetrics.(*sfntFontMetrics); ok && fm != nil {
						sfnt = fm.SFNT
					}
				}
				out, err := subsetEditorFontData(ctx, e.backends.FontResources, sfnt, j.data, chars, explicit, ids, true)
				if err == nil && len(out) > 0 && len(out) < len(j.data) {
					return out
				}
				return nil
			}
			outs := make([][]byte, len(jobs))
			workers := min(len(jobs), conversionWorkers(ctx))
			if workers <= 1 {
				for i, j := range jobs {
					outs[i] = runJob(j)
				}
			} else {
				var nextIdx atomic.Int32
				var wg sync.WaitGroup
				for range workers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							i := int(nextIdx.Add(1) - 1)
							if i >= len(jobs) || ctx.Err() != nil {
								return
							}
							outs[i] = runJob(jobs[i])
						}
					}()
				}
				wg.Wait()
			}
			for i, j := range jobs {
				if len(outs[i]) > 0 {
					subsetted[j.name] = outs[i]
				}
			}
		}
	}
	writeXML := func(name string, encode func(*ofdXML)) error {
		data, err := encodeOFDXMLContext(ctx, encode)
		if err != nil {
			return err
		}
		if name == "Doc_0/Document.xml" {
			data, err = e.withOutlines(data)
			if err != nil {
				return err
			}
		}
		return writeEntry(name, data, false)
	}
	if err := writeXML("OFD.xml", func(x *ofdXML) {
		x.root("OFD", ofdAttrs{{Name: xml.Name{Local: "Version"}, Value: "1.0"}, {Name: xml.Name{Local: "DocType"}, Value: "OFD"}})
		x.start("DocBody", nil)
		x.start("DocInfo", nil)
		for _, field := range [][2]string{
			{"DocID", e.Info.DocID}, {"Title", e.Info.Title}, {"Author", e.Info.Author},
			{"Subject", e.Info.Subject}, {"Abstract", e.Info.Abstract},
			{"CreationDate", e.Info.CreationDate}, {"ModDate", e.Info.ModDate},
			{"DocUsage", e.Info.DocUsage}, {"Cover", e.Info.Cover},
		} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if len(e.Info.Keywords) != 0 {
			x.start("Keywords", nil)
			for _, kw := range e.Info.Keywords {
				x.text("Keyword", kw)
			}
			x.end("Keywords")
		}
		for _, field := range [][2]string{{"Creator", e.Info.Creator}, {"CreatorVersion", e.Info.CreatorVersion}} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if e.Info.CustomDatas != nil && len(e.Info.CustomDatas.CustomData) != 0 {
			x.start("CustomDatas", nil)
			for _, item := range e.Info.CustomDatas.CustomData {
				x.start("CustomData", ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: item.Name}})
				x.token(xml.CharData(item.Value))
				x.end("CustomData")
			}
			x.end("CustomDatas")
		}
		x.end("DocInfo")
		x.text("DocRoot", "Doc_0/Document.xml")
		x.end("DocBody")
		x.end("OFD")
	}); err != nil {
		s.abort()
		return 0, err
	}
	if err := writeXML("Doc_0/Document.xml", func(x *ofdXML) {
		x.root("Document", nil)
		x.start("CommonData", nil)
		x.text("MaxUnitID", formatUnitID(e.maxID))
		x.pageArea("PageArea", e.pages[0].Area)
		if len(fonts)+len(images)+len(spaces) != 0 {
			x.text("DocumentRes", "DocumentRes.xml")
		}
		for _, name := range slices.Sorted(maps.Keys(defFiles)) {
			x.text("DocumentRes", "/"+name)
		}
		for _, tpl := range templates {
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: tpl.ID}, {Name: xml.Name{Local: "BaseLoc"}, Value: tpl.BaseLoc}}
			attrs.add("Name", tpl.Name)
			attrs.add("ZOrder", tpl.ZOrder)
			x.start("TemplatePage", attrs)
			x.end("TemplatePage")
		}
		x.end("CommonData")
		x.start("Pages", nil)
		for _, page := range e.pages {
			var attrs ofdAttrs
			attrs.add("ID", page.ID)
			attrs.add("BaseLoc", packagePagePath("", page.ID))
			x.start("Page", attrs)
			x.end("Page")
		}
		x.end("Pages")
		if annotPartName != "" {
			x.text("Annotations", "/"+annotPartName)
		}
		x.end("Document")
	}); err != nil {
		s.abort()
		return 0, err
	}
	if len(fonts)+len(images)+len(spaces) != 0 {
		if err := writeXML("Doc_0/DocumentRes.xml", func(x *ofdXML) { x.resources(fonts, images, spaces) }); err != nil {
			s.abort()
			return 0, err
		}
	}
	writtenFiles := make(map[string]bool)
	for _, res := range fonts {
		if res.name == "" || len(res.data) == 0 || writtenFiles[res.name] {
			continue
		}
		writtenFiles[res.name] = true
		data := res.data
		if sub, ok := subsetted[res.name]; ok {
			data = sub
		}
		if err := writeEntry(res.name, data, false); err != nil {
			s.abort()
			return 0, err
		}
	}
	for _, res := range images {
		if res.name == "" || len(res.data) == 0 || writtenFiles[res.name] {
			continue
		}
		writtenFiles[res.name] = true
		if err := writeEntry(res.name, res.data, false); err != nil {
			s.abort()
			return 0, err
		}
	}
	for _, res := range e.resources {
		if res.name == "" || len(res.data) == 0 || writtenFiles[res.name] {
			continue
		}
		if defFiles[res.name] || templateFiles[res.name] || (res.space != nil && res.space.Profile != "" && s.usedIDs[res.space.ID]) {
			writtenFiles[res.name] = true
			if err := writeEntry(res.name, res.data, false); err != nil {
				s.abort()
				return 0, err
			}
		}
	}
	if s.pipeline != nil {
		if err := s.pipeline.flush(); err != nil {
			s.abort()
			return s.counting.count, err
		}
		s.pipeline.close()
		s.pipeline = nil
	}
	err := s.archive.Close()
	s.archive = nil
	if err == nil && s.bw != nil {
		err = s.bw.Flush()
	}
	releaseBufferedOutput(s.bw)
	s.bw = nil
	s.closed = true
	return s.counting.count, err
}

// writePlaintext 写出未加密包，供显式明文输出与加密封装共用
// 入参: writer 输出流
// 返回: int64 写入字节数, error 错误信息
func (e *Editor) writePlaintext(writer io.Writer) (int64, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if err := e.validate(); err != nil {
		return 0, err
	}
	progress := editorProgress(e.OnWriteProgress)
	defer func() { e.writeGlyphRemaps = nil }()
	cleanupSinglePass, err := e.preparePlaintextSinglePass(ctx)
	if err != nil {
		return 0, err
	}
	defer cleanupSinglePass()
	fonts, err := e.subsetFontsWithTemplates(progress)
	if err != nil {
		return 0, err
	}
	if e.source != nil {
		return e.writeSource(writer, fonts, progress)
	}
	if err := progress.report("write", 0, 0); err != nil {
		return 0, err
	}
	output := &ofdCountingWriter{writer: writer}
	buffered, bw := acquireBufferedOutput(output)
	defer releaseBufferedOutput(bw)
	archive := zip.NewWriter(buffered)
	var compOpts CompressionOptions
	if e.output != nil {
		compOpts = e.output.options
	}
	configureArchive(archive, compOpts)
	flushOutput := func(err error) (int64, error) {
		if err == nil && bw != nil {
			err = bw.Flush()
		}
		return output.count, err
	}
	if e.output != nil && e.output.options.Mode != CompressionUnchanged {
		if len(e.origins) == 0 {
			_, err := e.writeStreamingCompressed(ctx, archive, output, fonts, progress)
			return flushOutput(err)
		}
		parts := make(map[string][]byte)
		err := e.writeParts(ctx, func(name string, data []byte, _ bool) error {
			if subset, ok := fonts[name]; ok {
				data = subset
			}
			parts[name] = bytes.Clone(data)
			return nil
		}, progress)
		if err != nil {
			return 0, err
		}
		removed := make(map[string]bool)
		if err := e.compressResourceParts(parts, nil, removed); err != nil {
			return 0, err
		}
		partCount := 0
		var partBytes uint64
		for name, data := range parts {
			if removed[cleanPackagePath(name)] {
				continue
			}
			partCount++
			partBytes += uint64(len(data))
		}
		pipeline := newZipParallelWriterWithHint(e, archive, ctx, true, partCount, partBytes, true)
		defer pipeline.close()
		for _, name := range slices.Sorted(maps.Keys(parts)) {
			if removed[cleanPackagePath(name)] {
				continue
			}
			header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, parts[name])}
			if pipeline != nil {
				if err := pipeline.submitEntry(header, parts[name]); err != nil {
					return output.count, err
				}
			} else if err := e.writeOutputEntry(archive, header, parts[name]); err != nil {
				return output.count, err
			}
		}
		if pipeline != nil {
			if err := pipeline.flush(); err != nil {
				return output.count, err
			}
			pipeline.close()
		}
		err = archive.Close()
		return flushOutput(err)
	}
	pipeline := newZipParallelWriterAll(e, archive, ctx)
	defer pipeline.close()
	var parallelPages func(context.Context, editorProgress) error
	if len(e.origins) == 0 && len(e.pages) >= ofdParallelPageMinCount && conversionWorkers(ctx) > 1 {
		parallelPages = func(pageCtx context.Context, pageProgress editorProgress) error {
			if pipeline != nil {
				if err := pipeline.flush(); err != nil {
					return err
				}
			}
			dir := e.packageDirectory()
			names := make([]string, len(e.pages))
			for i, page := range e.pages {
				names[i] = packagePagePath(dir, page.ID)
			}
			if err := e.encodePagesParallel(pageCtx, e.pages, names, true, false, nil, pageProgress, func(_ int, name string, staged *editorStagedPage, _ *editorReferenceScan) error {
				defer staged.cleanup()
				return e.writeStagedPage(archive, zip.FileHeader{Name: name}, staged)
			}); err != nil {
				return err
			}
			return pageProgress.report("pages", len(e.pages), len(e.pages))
		}
	}
	err = e.writePartsWithPageWriter(ctx, func(name string, data []byte, compressed bool) error {
		if subset, ok := fonts[name]; ok {
			data = subset
		}
		method := uint16(zip.Deflate)
		if e.output != nil && e.output.storeOnly || compressed || isPrecompressedOutputData(name, data) {
			method = zip.Store
		}
		header := zip.FileHeader{Name: name, Method: method}
		if pipeline != nil {
			return pipeline.submitEntry(header, data)
		}
		return e.writeOutputEntry(archive, header, data)
	}, progress, true, false, nil, parallelPages)
	if err == nil && pipeline != nil {
		err = pipeline.flush()
		pipeline.close()
	}
	if err == nil {
		err = archive.Close()
	}
	return flushOutput(err)
}

// reader 生成内存快照，保存时复用准备进度，预览时不触发回调
// 入参: progress 准备进度回调
// 返回: *Reader 阅读器, error 错误信息
func (e *Editor) reader(progress editorProgress) (*Reader, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	return e.readerContext(ctx, progress)
}

// readerContext 准备可取消的内存快照，版本隔离沿用调用方上下文
// 入参: ctx 取消上下文, progress 准备进度回调
// 返回: *Reader 独立快照, error 准备或取消错误
func (e *Editor) readerContext(ctx context.Context, progress editorProgress) (result *Reader, err error) {
	result, _, err = e.readerWithOptions(ctx, progress, false)
	return result, err
}

// snapshotReader 准备包含普通文字排版标引同步结果的导出快照
// 入参: ctx 取消上下文, progress 准备进度回调
// 返回: *Reader 独立快照, map[string]bool 已淘汰的旧标引路径, error 准备或取消错误
func (e *Editor) snapshotReader(ctx context.Context, progress editorProgress) (*Reader, map[string]bool, error) {
	return e.readerWithOptions(ctx, progress, true)
}

// readerWithOptions 按预览或导出要求生成内存快照，预览模式保持原CustomTags下标不变
// 入参: ctx 取消上下文, progress 准备进度回调, syncText 是否同步普通文字标引
// 返回: *Reader 独立快照, map[string]bool 已淘汰的旧标引路径, error 准备或取消错误
func (e *Editor) readerWithOptions(ctx context.Context, progress editorProgress, syncText bool) (result *Reader, retired map[string]bool, err error) {
	uncompacted := e.source == nil || !e.canSkipResourceCompaction(e.source.reader) || e.hasEmbeddedSessionFonts()
	defer func() {
		if result != nil {
			result.pdfDestinations = e.pdfDestinations.clone()
			result.bindEncryptionHold()
			result.uncompactedFonts = uncompacted
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	progress = progress.withContext(ctx)
	if err := e.validate(); err != nil {
		return nil, nil, err
	}
	if e.source != nil {
		res, ret, srcErr := e.sourceReader(ctx, progress, syncText)
		if srcErr == nil && res != nil && !syncText && e.pendingImport != nil {
			hasPending := false
			for _, page := range e.pages {
				if !e.isPendingPageReady(page.ID) {
					hasPending = true
					break
				}
			}
			if hasPending {
				ready := make(map[string]bool, len(e.pages))
				for _, page := range e.pages {
					if e.isPendingPageReady(page.ID) {
						ready[page.ID] = true
					}
				}
				res.pageReady = ready
			}
		}
		return res, ret, srcErr
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), encryption: e.encryption, runtime: e.runtime, compatibility: e.compatibility}
	if !syncText && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0 {
		if err := e.writePartsWithOptions(ctx, func(name string, data []byte, _ bool) error {
			r.files[name] = data
			return nil
		}, progress, true, true, nil); err != nil {
			return nil, nil, err
		}
		if err := r.initRootContext(ctx); err != nil {
			return nil, nil, err
		}
		if _, err := r.docContext(ctx); err != nil {
			return nil, nil, err
		}
		r.memPages = make(map[string]*PageContent, len(r.doc.Pages.Page))
		hasPending := false
		if e.pendingImport != nil {
			for _, page := range e.pages {
				if !e.isPendingPageReady(page.ID) {
					hasPending = true
					break
				}
			}
		}
		if hasPending {
			r.pageReady = make(map[string]bool, len(r.doc.Pages.Page))
		}
		if len(r.doc.Pages.Page) > 0 && r.pageHeaders == nil {
			r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
		}
		for i, page := range r.doc.Pages.Page {
			name := cleanPackagePath(r.ResPath(page.BaseLoc))
			if hasPending && !e.isPendingPageReady(e.pages[i].ID) {
				r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, nil)
				continue
			}
			memPage, err := cloneMemoryPageContent(ctx, e.pages[i])
			if err != nil {
				return nil, nil, err
			}
			r.memPages[name] = memPage
			r.clearPackageFileDeleted(name)
			if hasPending {
				r.pageReady[page.ID] = true
			}
			r.pageHeaders.put(name, PageContent{Area: memPage.Area, Template: slices.Clone(memPage.Template), PageRes: slices.Clone(memPage.PageRes)}, nil)
		}
		return r, nil, nil
	}
	pages := maps.Clone(e.previewPages)
	if pages == nil {
		pages = make(map[string][]byte)
	}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, progress, true, pages); err != nil {
		return nil, nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := r.docContext(ctx); err != nil {
		return nil, nil, err
	}
	if len(r.doc.Pages.Page) > 0 && r.pageHeaders == nil {
		r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	for i, page := range r.doc.Pages.Page {
		name := r.ResPath(page.BaseLoc)
		r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, r.files[name])
	}
	e.previewPages = pages
	return r, nil, nil
}

// skeletonReader 为渐进PDF导入创建不含未就绪页面XML的常驻骨架阅读器
// 入参: ctx 取消上下文
// 返回: *Reader 骨架阅读器, error 构建或取消错误
func (e *Editor) skeletonReader(ctx context.Context) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	if e.source != nil || len(e.origins) != 0 {
		return e.readerContext(ctx, nil)
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), encryption: e.encryption, runtime: e.runtime, compatibility: e.compatibility}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, nil, false, nil); err != nil {
		return nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, err
	}
	if _, err := r.docStructureContext(ctx); err != nil {
		return nil, err
	}
	r.pdfDestinations = e.pdfDestinations.clone()
	if len(r.doc.Pages.Page) > 0 && r.pageHeaders == nil {
		r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	for i, page := range r.doc.Pages.Page {
		name := r.ResPath(page.BaseLoc)
		r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, nil)
	}
	r.bindEncryptionHold()
	return r, nil
}

// invalidatePreviewPages 失效受影响页面的预览编码，保留事务和历史快照的独立缓存
// 入参: changes 页面或文档变化范围
func (e *Editor) invalidatePreviewPages(changes EditorChanges) {
	if changes.All {
		e.previewPages = nil
		return
	}
	if len(e.previewPages) == 0 {
		return
	}
	e.previewPages = maps.Clone(e.previewPages)
	for _, index := range changes.Pages {
		delete(e.previewPages, e.pages[index].ID)
	}
}

// resourceReader 为临时图元编译准备资源索引，不序列化页面或作为公共快照
// 入参: ctx 取消上下文
// 返回: *Reader 资源阅读器, error 资源错误
func (e *Editor) resourceReader(ctx context.Context) (*Reader, error) {
	if e.source != nil || len(e.origins) != 0 {
		return nil, fmt.Errorf("resource reader requires created objects")
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), runtime: e.runtime, compatibility: e.compatibility}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, nil, false, nil); err != nil {
		return nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, err
	}
	if _, err := r.docContext(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// validate 校验文档保存条件
// 返回: error 错误信息
func (e *Editor) validate() error {
	if len(e.pages) == 0 {
		return fmt.Errorf("document must contain at least one page")
	}
	if e.source == nil || e.Info.DocID != e.source.info.DocID {
		if data, err := hex.DecodeString(e.Info.DocID); err != nil || len(data) != 16 {
			return fmt.Errorf("DocID must contain 32 hexadecimal characters")
		}
	}
	for i, date := range []string{e.Info.CreationDate, e.Info.ModDate} {
		if e.source != nil && date == []string{e.source.info.CreationDate, e.source.info.ModDate}[i] {
			continue
		}
		if date != "" {
			if _, err := time.Parse("2006-01-02", date); err != nil {
				return fmt.Errorf("invalid document date: %w", err)
			}
		}
	}
	if e.maxID > maxUnitID {
		return fmt.Errorf("MaxUnitID %d exceeds uint32 range", e.maxID)
	}
	return nil
}

// writeParts 生成根节点、文档、资源索引、页面及二进制资源
// 入参: ctx 取消上下文, write 条目写入方法, progress 保存进度回调，预览时为nil
// 返回: error 错误信息
func (e *Editor) writeParts(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress) error {
	return e.writePartsWithPages(ctx, write, progress, true, nil)
}

// writePartsWithPages 统一生成包条目，临时编译可省去页面XML和自定义标引
// 入参: ctx 取消上下文, write 条目写入方法, progress 保存进度回调, includePages 是否写出页面, previews 预览页面编码缓存
// 返回: error 写入错误
func (e *Editor) writePartsWithPages(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages bool, previews map[string][]byte) error {
	return e.writePartsWithOptions(ctx, write, progress, includePages, false, previews)
}

// writePartsWithOptions 统一生成包条目，支持跳过页面XML落地以便调用方按页流式写出ZIP
// 入参: ctx 取消上下文, write 条目写入方法, progress 保存进度回调, includePages 是否包含页面语义, skipPageEntries 是否由调用方流式写出页面条目, previews 预览页面编码缓存
// 返回: error 写入错误
func (e *Editor) writePartsWithOptions(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages, skipPageEntries bool, previews map[string][]byte) error {
	return e.writePartsWithPageWriter(ctx, write, progress, includePages, skipPageEntries, previews, nil)
}

// writePartsWithPageWriter 统一生成包条目，支持注入并行页编码回调以零重压顺序写出页面
// 入参: ctx 取消上下文, write 条目写入方法, progress 保存进度回调, includePages 是否包含页面语义, skipPageEntries 是否跳过页面条目, previews 预览页面编码缓存, customPages 可选自定义页面写出回调
// 返回: error 写入错误
func (e *Editor) writePartsWithPageWriter(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages, skipPageEntries bool, previews map[string][]byte, customPages func(context.Context, editorProgress) error) error {
	progress = progress.withContext(ctx)
	if len(e.removedPages) != 0 {
		output := write
		write = func(name string, data []byte, binary bool) error {
			if !binary && strings.EqualFold(path.Ext(name), ".xml") {
				var err error
				data, err = pruneCreatedPageReferences(ctx, data, e.removedPages)
				if err != nil {
					return err
				}
			}
			return output(name, data, binary)
		}
	}
	var textGroups []textLayoutGroup
	if includePages {
		var err error
		textGroups, err = e.collectTextLayoutGroups(ctx, e.pages, nil)
		if err != nil {
			return err
		}
	}
	fonts, images, spaces, definitions, extraParts, err := e.usedResources(ctx)
	if err != nil {
		return err
	}
	templates, templateFiles := e.usedOwnedTemplates()
	writeXML := func(name string, encode func(*ofdXML)) error {
		data, err := encodeOFDXMLContext(ctx, encode)
		if err != nil {
			return err
		}
		if name == "Doc_0/Document.xml" {
			data, err = e.withOutlines(data)
			if err != nil {
				return err
			}
		}
		return write(name, data, false)
	}
	if err := writeXML("OFD.xml", func(x *ofdXML) {
		x.root("OFD", ofdAttrs{{Name: xml.Name{Local: "Version"}, Value: "1.0"}, {Name: xml.Name{Local: "DocType"}, Value: "OFD"}})
		x.start("DocBody", nil)
		x.start("DocInfo", nil)
		for _, field := range [][2]string{
			{"DocID", e.Info.DocID}, {"Title", e.Info.Title}, {"Author", e.Info.Author},
			{"Subject", e.Info.Subject}, {"Abstract", e.Info.Abstract},
			{"CreationDate", e.Info.CreationDate}, {"ModDate", e.Info.ModDate},
			{"DocUsage", e.Info.DocUsage}, {"Cover", e.Info.Cover},
		} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if len(e.Info.Keywords) != 0 {
			x.start("Keywords", nil)
			for _, keyword := range e.Info.Keywords {
				x.text("Keyword", keyword)
			}
			x.end("Keywords")
		}
		for _, field := range [][2]string{{"Creator", e.Info.Creator}, {"CreatorVersion", e.Info.CreatorVersion}} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if e.Info.CustomDatas != nil && len(e.Info.CustomDatas.CustomData) != 0 {
			x.start("CustomDatas", nil)
			for _, item := range e.Info.CustomDatas.CustomData {
				attrs := ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: item.Name}}
				x.start("CustomData", attrs)
				x.token(xml.CharData(item.Value))
				x.end("CustomData")
			}
			x.end("CustomDatas")
		}
		x.end("DocInfo")
		x.text("DocRoot", "Doc_0/Document.xml")
		x.end("DocBody")
		x.end("OFD")
	}); err != nil {
		return err
	}
	if err := writeXML("Doc_0/Document.xml", func(x *ofdXML) {
		x.root("Document", nil)
		x.start("CommonData", nil)
		x.text("MaxUnitID", formatUnitID(e.maxID))
		x.pageArea("PageArea", e.pages[0].Area)
		if len(fonts)+len(images)+len(spaces) != 0 {
			x.text("DocumentRes", "DocumentRes.xml")
		}
		for _, name := range slices.Sorted(maps.Keys(definitions)) {
			x.text("DocumentRes", "/"+name)
		}
		for _, tpl := range templates {
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: tpl.ID}, {Name: xml.Name{Local: "BaseLoc"}, Value: tpl.BaseLoc}}
			attrs.add("Name", tpl.Name)
			attrs.add("ZOrder", tpl.ZOrder)
			x.start("TemplatePage", attrs)
			x.end("TemplatePage")
		}
		x.end("CommonData")
		x.start("Pages", nil)
		for _, page := range e.pages {
			var attrs ofdAttrs
			attrs.add("ID", page.ID)
			attrs.add("BaseLoc", packagePagePath("", page.ID))
			x.start("Page", attrs)
			x.end("Page")
		}
		x.end("Pages")
		if len(textGroups) != 0 {
			x.text("CustomTags", "CustomTags.xml")
		}
		x.end("Document")
	}); err != nil {
		return err
	}
	if len(fonts)+len(images)+len(spaces) != 0 {
		if err := writeXML("Doc_0/DocumentRes.xml", func(x *ofdXML) { x.resources(fonts, images, spaces) }); err != nil {
			return err
		}
	}
	if len(textGroups) != 0 {
		if err := writeXML("Doc_0/CustomTags.xml", func(x *ofdXML) {
			x.root("CustomTags", nil)
			for i := range textGroups {
				x.start("CustomTag", ofdAttrs{{Name: xml.Name{Local: "TypeID"}, Value: textTagType}, {Name: xml.Name{Local: "NameSpace"}, Value: textNamespace}})
				x.text("FileLoc", fmt.Sprintf("Tags/Tag_%d.xml", i+1))
				x.end("CustomTag")
			}
			x.end("CustomTags")
		}); err != nil {
			return err
		}
		for i, group := range textGroups {
			tagData, encErr := encodeStructureNodeContext(ctx, buildTextLayoutNode(group))
			if encErr != nil {
				return encErr
			}
			if err := write(fmt.Sprintf("Doc_0/Tags/Tag_%d.xml", i+1), tagData, false); err != nil {
				return err
			}
		}
	}
	if includePages && !skipPageEntries {
		if customPages != nil {
			if err := customPages(ctx, progress); err != nil {
				return err
			}
		} else {
			var pageBuf bytes.Buffer
			for i, page := range e.pages {
				if err := progress.report("pages", i, len(e.pages)); err != nil {
					return err
				}
				name := packagePagePath(e.packageDirectory(), page.ID)
				if len(e.origins) == 0 {
					data := previews[page.ID]
					if data == nil {
						if previews == nil {
							if pageBuf.Cap() > editorStreamPageBufferLimit {
								pageBuf = bytes.Buffer{}
							} else {
								pageBuf.Reset()
							}
							x := acquireOFDXML(&pageBuf, true)
							x.ctx = ctx
							x.glyphRemaps = e.writeGlyphRemaps
							x.page(page)
							err = x.finish()
							releaseOFDXML(x)
							if err != nil {
								return err
							}
							data = bytes.Clone(pageBuf.Bytes())
						} else {
							data, err = encodeOFDXMLContext(ctx, func(x *ofdXML) {
								x.glyphRemaps = e.writeGlyphRemaps
								x.page(page)
							})
							if err != nil {
								return err
							}
							previews[page.ID] = data
						}
					}
					if err := write(name, data, false); err != nil {
						return err
					}
				} else {
					data := previews[page.ID]
					if data == nil {
						var err error
						data, err = e.sourceNewPageXML(page)
						if err != nil {
							return err
						}
						if previews != nil {
							previews[page.ID] = data
						}
					}
					if err := write(name, data, false); err != nil {
						return err
					}
				}
			}
			if err := progress.report("pages", len(e.pages), len(e.pages)); err != nil {
				return err
			}
		}
	}
	written := make(map[string]bool)
	for _, resources := range [][]editorResource{fonts, images} {
		for _, resource := range resources {
			if resource.name == "" || written[resource.name] {
				continue
			}
			if err := write(resource.name, resource.data, isPrecompressedOutputData(resource.name, resource.data)); err != nil {
				return err
			}
			written[resource.name] = true
		}
	}
	for _, resource := range e.resources {
		mediaUsed := resource.mediaFileUsed(images)
		if resource.definition() != "" && definitions[resource.name] || resource.colorProfileUsed(spaces) || templateFiles[resource.name] || mediaUsed {
			if written[resource.name] {
				continue
			}
			if err := write(resource.name, resource.data, isPrecompressedOutputData(resource.name, resource.data)); err != nil {
				return err
			}
			written[resource.name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(extraParts)) {
		if written[name] {
			continue
		}
		if err := write(name, extraParts[name], isPrecompressedOutputData(name, extraParts[name])); err != nil {
			return err
		}
		written[name] = true
	}
	return nil
}

// usedResources 沿图层、对象及资源依赖筛选新增资源、共享文件及提升生成的附加资源条目，不修改资源池
// 入参: ctx 取消上下文
// 返回: []editorResource 新增字体, []editorResource 新增图片, []ColorSpace 新增颜色空间, map[string]bool 独立资源文件集合, map[string][]byte 附加资源条目, error 取消错误
func (e *Editor) usedResources(ctx context.Context) (fonts, images []editorResource, spaces []ColorSpace, sourceFiles map[string]bool, extraParts map[string][]byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if e.output != nil && e.output.resources != nil && e.output.resources.owner == e {
		cached := e.output.resources
		return slices.Clone(cached.fonts), slices.Clone(cached.images), slices.Clone(cached.spaces), maps.Clone(cached.files), maps.Clone(cached.extra), nil
	}
	used := make(map[string]bool)
	promoted := make(map[string]bool)
	files := make(map[string]bool)
	retainAll := false
	if len(e.outlines) != 0 {
		refs := editorResourceRefs{ids: used, files: make(map[string]bool)}
		if _, safe := refs.scanContext(ctx, bytes.NewReader(e.outlines), e.packageName("Document.xml")); !safe {
			retainAll = true
		}
	}
	normPageID := func(id string) string {
		if key := editorResourceID(id); key != "" {
			return key
		}
		return id
	}
	var editorPageRes map[string][]*parsedRes
	var sourcePageRefs map[string]Page
	localResCache := make(map[string][]*parsedRes)
	localResForPageID := func(pageID string) ([]*parsedRes, error) {
		key := normPageID(pageID)
		if cached, ok := localResCache[key]; ok {
			return cached, nil
		}
		if editorPageRes == nil {
			editorPageRes = make(map[string][]*parsedRes)
			for _, p := range e.pages {
				if len(p.pageResources) == 0 {
					continue
				}
				pk := normPageID(p.ID)
				if _, exists := editorPageRes[pk]; !exists {
					editorPageRes[pk] = p.pageResources
				}
			}
		}
		if res, ok := editorPageRes[key]; ok {
			localResCache[key] = res
			return res, nil
		}
		if e.source == nil {
			localResCache[key] = nil
			return nil, nil
		}
		if sp := e.source.page(pageID); sp != nil {
			if sp.original != nil && len(sp.original.pageResources) > 0 {
				localResCache[key] = sp.original.pageResources
				return sp.original.pageResources, nil
			}
			hdr, hdrErr := e.source.reader.readPageHeaderContext(ctx, sp.ref)
			if hdrErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				localResCache[key] = nil
				return nil, nil
			}
			if len(hdr.PageRes) == 0 {
				localResCache[key] = nil
				return nil, nil
			}
			res, resErr := e.source.reader.collectPageResourcesContext(ctx, e.source.reader.ResPath(sp.ref.BaseLoc), &hdr)
			if resErr != nil {
				return nil, resErr
			}
			localResCache[key] = res
			return res, nil
		}
		if sourcePageRefs == nil {
			sourcePageRefs = make(map[string]Page, len(e.source.document.Pages.Page))
			for _, p := range e.source.document.Pages.Page {
				pk := normPageID(p.ID)
				if _, exists := sourcePageRefs[pk]; !exists {
					sourcePageRefs[pk] = p
				}
			}
		}
		if p, ok := sourcePageRefs[key]; ok {
			hdr, hdrErr := e.source.reader.readPageHeaderContext(ctx, p)
			if hdrErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				localResCache[key] = nil
				return nil, nil
			}
			if len(hdr.PageRes) == 0 {
				localResCache[key] = nil
				return nil, nil
			}
			res, resErr := e.source.reader.collectPageResourcesContext(ctx, e.source.reader.ResPath(p.BaseLoc), &hdr)
			if resErr != nil {
				return nil, resErr
			}
			localResCache[key] = res
			return res, nil
		}
		localResCache[key] = nil
		return nil, nil
	}
	pageOrigins := make(map[string][]*parsedRes)
	if e.source != nil {
		collectActionReferences(e.source.document.Actions, used)
		maps.Copy(promoted, used)
		for _, name := range e.annotationFiles() {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, nil, nil, err
			}
			data, changed := e.source.reader.files[name]
			if !changed {
				continue
			}
			annotUsed := make(map[string]bool)
			refs := editorResourceRefs{ids: annotUsed, files: make(map[string]bool)}
			if _, safe := refs.scanContext(ctx, bytes.NewReader(data), name); !safe {
				retainAll = true
			}
			maps.Copy(used, annotUsed)
			var ownerPages []string
			for _, pid := range e.source.reader.annotationFiles[name] {
				if norm := editorResourceID(pid); norm != "" && !slices.Contains(ownerPages, norm) {
					ownerPages = append(ownerPages, norm)
				}
			}
			if len(ownerPages) == 1 {
				annotLocal, locErr := localResForPageID(ownerPages[0])
				if locErr != nil {
					return nil, nil, nil, nil, nil, locErr
				}
				normalizeResourceReferences(annotUsed)
				for ref := range annotUsed {
					if !slices.ContainsFunc(annotLocal, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
						promoted[ref] = true
					}
				}
			} else {
				maps.Copy(promoted, annotUsed)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if retainAll {
		for _, resource := range e.resources {
			if resource.font != nil {
				used[resource.font.ID] = true
			}
			if resource.image != nil {
				used[resource.image.ID] = true
			}
			if resource.space != nil {
				used[resource.space.ID] = true
			}
			used[resource.definition()] = true
		}
		if e.source != nil {
			maps.Copy(promoted, used)
		}
	}
	usedTemplates := make(map[string]bool)
	for i, page := range e.pages {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, nil, nil, err
			}
		}
		var srcPage *editorSourcePage
		if e.source != nil {
			srcPage = e.source.page(page.ID)
			if srcPage != nil && srcPage.original == nil {
				continue
			}
		}
		for _, tpl := range page.Template {
			if id := editorResourceID(tpl.TemplateID); id != "" {
				usedTemplates[id] = true
			}
		}
		if e.source != nil && sourcePageUntouched(page, srcPage) {
			collectActionReferences(page.Actions, used)
			for _, layer := range page.Content.Layer {
				if layer.DrawParam != "" {
					used[layer.DrawParam] = true
				}
				for _, object := range layer.Objects {
					if err := ctx.Err(); err != nil {
						return nil, nil, nil, nil, nil, err
					}
					collectObjectReferences(object, used)
					e.collectInlineCompositeReferences(object, used)
				}
			}
			continue
		}
		var localRes []*parsedRes
		localResLoaded := false
		getLocalRes := func() ([]*parsedRes, error) {
			if !localResLoaded {
				localResLoaded = true
				if len(page.pageResources) > 0 {
					localRes = page.pageResources
				} else if e.source != nil {
					var locErr error
					localRes, locErr = localResForPageID(page.ID)
					if locErr != nil {
						return nil, locErr
					}
				}
			}
			return localRes, nil
		}
		actionRefs := make(map[string]bool)
		collectActionReferences(page.Actions, actionRefs)
		maps.Copy(used, actionRefs)
		if e.source != nil && len(actionRefs) > 0 {
			if srcPage == nil || srcPage.original == nil || !actionsEqual(page.Actions, srcPage.original.Actions) {
				resList, locErr := getLocalRes()
				if locErr != nil {
					return nil, nil, nil, nil, nil, locErr
				}
				normalizeResourceReferences(actionRefs)
				for ref := range actionRefs {
					if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
						promoted[ref] = true
					}
				}
			}
		}
		var original map[string]GraphicObject
		var originalLayers map[string]string
		if e.source != nil {
			original = make(map[string]GraphicObject)
			originalLayers = make(map[string]string)
			if srcPage != nil && srcPage.original != nil {
				for _, layer := range srcPage.original.Content.Layer {
					originalLayers[layer.ID] = layer.DrawParam
					for _, object := range layer.Objects {
						original[editorObjectID(object)] = object
					}
				}
			}
		}
		for _, layer := range page.Content.Layer {
			if layer.DrawParam != "" {
				used[layer.DrawParam] = true
				if e.source != nil && originalLayers[layer.ID] != layer.DrawParam {
					resList, locErr := getLocalRes()
					if locErr != nil {
						return nil, nil, nil, nil, nil, locErr
					}
					key := editorResourceID(layer.DrawParam)
					if key == "" {
						key = layer.DrawParam
					}
					if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, key, "") }) {
						promoted[key] = true
					}
				}
			}
			for _, object := range layer.Objects {
				if err := ctx.Err(); err != nil {
					return nil, nil, nil, nil, nil, err
				}
				before, exists := original[editorObjectID(object)]
				collectObjectReferences(object, used)
				e.collectInlineCompositeReferences(object, used)
				origin := e.objectOrigin(editorObjectID(object))
				inlineModified := object.Type == "CompositeObject" && object.CompositeObject != nil && object.CompositeObject.ResourceID == "" && origin != nil && origin.page == nil
				if e.source != nil && (!exists || inlineModified || !graphicObjectEqual(before, object)) {
					resList, locErr := getLocalRes()
					if locErr != nil {
						return nil, nil, nil, nil, nil, locErr
					}
					refs := make(map[string]bool)
					collectObjectReferences(object, refs)
					e.collectInlineCompositeReferences(object, refs)
					normalizeResourceReferences(refs)
					for ref := range refs {
						if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
							promoted[ref] = true
							if origin != nil && origin.page != nil && origin.page.original != nil && len(origin.page.original.pageResources) > 0 {
								pageOrigins[ref] = origin.page.original.pageResources
							}
						}
					}
				}
			}
		}
	}
	for _, resource := range e.resources {
		tpl, ok := parseOwnedTemplateResource(resource)
		if !ok {
			continue
		}
		if retainAll || usedTemplates[editorResourceID(tpl.ID)] {
			for _, reference := range resource.references {
				used[reference] = true
				if e.source != nil {
					promoted[reference] = true
				}
			}
		}
	}
	normalizeResourceReferences(used)
	normalizeResourceReferences(promoted)
	definitions := make(map[string]int)
	var pending []string
	for index, resource := range e.resources {
		if id := resource.definition(); id != "" {
			definitions[id] = index
			if used[id] {
				pending = append(pending, id)
			}
		}
	}
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		index, ok := definitions[id]
		if !ok {
			continue
		}
		delete(definitions, id)
		for _, reference := range e.resources[index].references {
			used[reference] = true
			if e.source != nil {
				promoted[reference] = true
			}
			if _, ok := definitions[reference]; ok {
				pending = append(pending, reference)
			}
		}
	}
	for _, resource := range e.resources {
		if resource.definition() != "" && used[resource.definition()] {
			files[resource.name] = true
			delete(promoted, resource.definition())
		}
		if resource.font != nil && used[resource.font.ID] {
			fonts = append(fonts, resource)
			delete(promoted, resource.font.ID)
		}
		if resource.image != nil && used[resource.image.ID] {
			images = append(images, resource)
			delete(promoted, resource.image.ID)
		}
		if resource.space != nil && used[resource.space.ID] {
			spaces = append(spaces, *resource.space)
			delete(promoted, resource.space.ID)
		}
	}
	extraParts = make(map[string][]byte)
	promoQueue := slices.Sorted(maps.Keys(promoted))
	promoVisited := make(map[string]bool)
	for len(promoQueue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		id := promoQueue[0]
		promoQueue = promoQueue[1:]
		if id == "" || promoVisited[id] {
			continue
		}
		promoVisited[id] = true
		var found string
		for _, parsed := range slices.Backward(pageOrigins[id]) {
			if parsedHasResource(parsed, id, "") {
				found = parsed.path
				break
			}
		}
		if found == "" {
			if name, _ := e.source.reader.resourceFileByKind("", id); name != "" {
				files[name] = true
				continue
			}
		}
		if found == "" && e.resolveScopeResourceFile(nil, id) == "" {
			allPageRes, resErr := e.ensureSourcePageResourcesContext(ctx)
			if resErr != nil {
				return nil, nil, nil, nil, nil, resErr
			}
			matches := 0
			for _, candidate := range allPageRes {
				if parsedHasResource(candidate, id, "") {
					found = candidate.path
					matches++
				}
			}
			if matches != 1 {
				found = ""
			}
		}
		if found == "" || files[found] {
			continue
		}
		parsed, err := e.source.reader.parseResFileContext(ctx, found)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if parsed == nil {
			continue
		}
		safe, err := e.pageResSafeForDocument(ctx, parsed)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if safe {
			files[found] = true
			continue
		}
		unconflicted, err := e.pageResItemUnconflicted(ctx, parsed, id)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if !unconflicted {
			continue
		}
		subRefs, err := e.appendUnconflictedPageResItem(ctx, parsed, id, &fonts, &images, &spaces, files, extraParts)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for _, subRef := range subRefs {
			if norm := editorResourceID(subRef); norm != "" {
				used[norm] = true
				if !promoVisited[norm] {
					if len(pageOrigins[norm]) == 0 {
						pageOrigins[norm] = []*parsedRes{parsed}
					}
					promoQueue = append(promoQueue, norm)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if e.output != nil {
		e.output.resources = &editorResourceSelection{owner: e, fonts: slices.Clone(fonts), images: slices.Clone(images), spaces: slices.Clone(spaces), files: maps.Clone(files), extra: maps.Clone(extraParts)}
	}
	return fonts, images, spaces, files, extraParts, nil
}

// pageResItemUnconflicted 检查单个页级资源标识是否不与公共资源或其他页级资源同名冲突
// 入参: ctx 取消上下文, parsed 所属页级资源, id 资源标识
// 返回: bool 是否无冲突, error 读取或解析错误
func (e *Editor) pageResItemUnconflicted(ctx context.Context, parsed *parsedRes, id string) (bool, error) {
	if e.resolveScopeResourceFile(nil, id) != "" {
		return false, nil
	}
	allPageRes, err := e.ensureSourcePageResourcesContext(ctx)
	if err != nil {
		return false, err
	}
	for _, other := range allPageRes {
		if other.path != parsed.path && parsedHasResource(other, id, "") {
			return false, nil
		}
	}
	return true, nil
}

// pageResSafeForDocument 检查页级资源文件是否不含与公共资源或其他页级资源同名的冲突标识
// 入参: ctx 取消上下文, parsed 已解析页级资源
// 返回: bool 是否可安全挂入文档级资源, error 读取或解析错误
func (e *Editor) pageResSafeForDocument(ctx context.Context, parsed *parsedRes) (bool, error) {
	allPageRes, err := e.ensureSourcePageResourcesContext(ctx)
	if err != nil {
		return false, err
	}
	ids := make(map[string]bool)
	for id := range parsed.fonts.exact {
		ids[id] = true
	}
	for id := range parsed.medias.exact {
		ids[id] = true
	}
	for id := range parsed.colorSpaces.exact {
		ids[id] = true
	}
	for id := range parsed.drawParams.exact {
		ids[id] = true
	}
	for id := range parsed.composites.exact {
		ids[id] = true
	}
	for id := range ids {
		if e.resolveScopeResourceFile(nil, id) != "" {
			return false, nil
		}
		for _, other := range allPageRes {
			if other.path != parsed.path && parsedHasResource(other, id, "") {
				return false, nil
			}
		}
	}
	return true, nil
}

// appendUnconflictedPageResItem 提取不含标识冲突的单个页级资源声明及嵌套引用供输出写入
// 入参: ctx 取消上下文, parsed 已解析页级资源, id 资源标识, fonts 待输出字体切片, images 待输出图片切片, spaces 待输出颜色空间切片, files 独立资源文件集合, extraParts 附加资源文件内容
// 返回: []string 传递引用的资源标识, error 读取或编码错误
func (e *Editor) appendUnconflictedPageResItem(ctx context.Context, parsed *parsedRes, id string, fonts, images *[]editorResource, spaces *[]ColorSpace, files map[string]bool, extraParts map[string][]byte) ([]string, error) {
	reader := e.source.reader
	if fontDef, ok := parsed.fonts.get(id); ok {
		f := *fontDef
		if f.FontFile != "" {
			f.FontFile = "/" + reader.ResPath(f.FontFile)
		}
		*fonts = append(*fonts, editorResource{font: &f})
		return nil, nil
	}
	if mediaDef, ok := parsed.medias.get(id); ok {
		if mediaDef.MediaFile != "" {
			mediaDef.MediaFile = "/" + reader.ResPath(mediaDef.MediaFile)
		}
		*images = append(*images, editorResource{image: &mediaDef})
		return nil, nil
	}
	if csDef, ok := parsed.colorSpaces.get(id); ok {
		cs := *csDef
		if cs.Profile != "" {
			cs.Profile = "/" + reader.ResPath(cs.Profile)
		}
		*spaces = append(*spaces, cs)
		return nil, nil
	}
	groupName, elemName, locAttr := "", "", ""
	if _, ok := parsed.drawParams.get(id); ok {
		groupName, elemName, locAttr = "DrawParams", "DrawParam", "Link"
	} else if _, ok := parsed.composites.get(id); ok {
		groupName, elemName, locAttr = "CompositeGraphicUnits", "CompositeGraphicUnit", "BaseLoc"
	}
	if groupName == "" {
		return nil, nil
	}
	raw, err := reader.readFileViewContext(ctx, parsed.path)
	if err != nil {
		return nil, err
	}
	resRoot, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return nil, err
	}
	node := editorResourceNode(resRoot, groupName, elemName, id)
	if node == nil {
		return nil, nil
	}
	fragment, err := editorXMLStandaloneContext(ctx, raw[node.start:node.end], node)
	if err != nil {
		return nil, err
	}
	if loc := strings.TrimSpace(node.attr(locAttr)); loc != "" {
		fragRoot, err := parseEditorXMLContext(ctx, fragment)
		if err != nil {
			return nil, err
		}
		resolved := "/" + cleanPackagePath(resolveResourcePath(parsed.path, resRoot.attr("BaseLoc"), loc))
		fragment, err = editorXMLAttribute(fragment, fragRoot, locAttr, resolved)
		if err != nil {
			return nil, err
		}
	}
	wrapped, err := editorXMLContainer(groupName, nil, fragment)
	if err != nil {
		return nil, err
	}
	wrapped, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, wrapped)
	if err != nil {
		return nil, err
	}
	refs, err := editorResourceReferences(wrapped)
	if err != nil {
		return nil, err
	}
	genName := packageAvailableName(reader, extraParts, e.packageName("Res/Promoted_"+id+".xml"))
	extraParts[genName] = wrapped
	files[genName] = true
	return refs, nil
}

// encodeXML 按本次保存上下文编码，不改变普通快照的输出
// 入参: encode 节点写入方法
// 返回: []byte XML数据, error 编码或取消错误
func (e *Editor) encodeXML(encode func(*ofdXML)) ([]byte, error) {
	var ctx context.Context
	if e.output != nil {
		ctx = e.output.ctx
	}
	return encodeOFDXMLContext(ctx, encode)
}

// writeConvertedPDF 为PDF导入文档提供低内存流式写出，跳过重复全页快照扫描
// 入参: ctx 取消上下文, writer 输出流, options 输出压缩配置
// 返回: int64 已写入字节数, error 写出或取消错误
func (e *Editor) writeConvertedPDF(ctx context.Context, writer io.Writer, options CompressionOptions) (int64, error) {
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	ctx = e.runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := options.Validate(); err != nil {
		return 0, err
	}
	snapshot := *e
	snapshot.OnWriteProgress = editorProgress(e.OnWriteProgress).withContext(ctx)
	snapshot.output = &outputOptimization{ctx: ctx, options: options}
	defer snapshot.output.release()
	if options.Mode == CompressionLossy {
		snapshot.output.images = snapshot.convertedLossyImages()
		if options.ImageDPI() > 0 && snapshot.hasUnoptimizedLossyImages(snapshot.output.images, options) {
			reader, err := e.readerContext(ctx, editorProgress(snapshot.OnWriteProgress))
			if err != nil {
				return 0, err
			}
			defer reader.Close()
			_, snapshot.output.sizes, err = reader.compressionImagePlanProtected(ctx, options, nil)
			if err != nil {
				return 0, err
			}
		}
	}
	if options.Mode != CompressionUnchanged {
		if err := snapshot.compressPatternPaints(); err != nil {
			return 0, err
		}
	}
	var count int64
	return snapshot.WriteTo(convertWriter{ctx: ctx, writer: writer, count: &count})
}

// hasUnoptimizedLossyImages 判断新导入文档是否存在尚未按目标有损配置预优化的允许有损图像
// 入参: allowed 允许有损压缩的图像包路径集合, options 目标压缩配置
// 返回: bool 是否需要补充计算页面显示尺寸需求
func (e *Editor) hasUnoptimizedLossyImages(allowed map[string]bool, options CompressionOptions) bool {
	if len(allowed) == 0 {
		return false
	}
	for i := range e.resources {
		res := e.resources[i]
		if res.image == nil || res.name == "" || len(res.data) == 0 {
			continue
		}
		if !allowed[cleanPackagePath(res.name)] {
			continue
		}
		if !e.imageAlreadyOptimized(sha256.Sum256(res.data), options) {
			return true
		}
	}
	return false
}

// convertedLossyImages 统计新导入文档中允许有损压缩的非蒙版图像包路径集合
// 返回: map[string]bool 允许有损压缩的图像包路径映射
func (e *Editor) convertedLossyImages() map[string]bool {
	masked := make(map[string]bool)
	var markColor func(color *FillColor)
	var markPageBlock func(block *PageBlock)
	var markObjects func(objects []GraphicObject)
	markImage := func(img ImageObject) {
		if img.Border != nil {
			markColor((*FillColor)(img.Border.BorderColor))
		}
		if img.ImageMask == "" {
			return
		}
		masked[editorResourceID(img.ImageMask)] = true
		if img.ResourceID != "" {
			masked[editorResourceID(img.ResourceID)] = true
		}
		if img.Substitution != "" {
			masked[editorResourceID(img.Substitution)] = true
		}
	}
	markColor = func(color *FillColor) {
		if color == nil || color.Pattern == nil {
			return
		}
		cell := &color.Pattern.CellContent
		markObjects(cell.Objects)
		for i := range cell.ImageObject {
			markImage(cell.ImageObject[i])
		}
		for i := range cell.TextObject {
			markColor(cell.TextObject[i].FillColor)
			markColor((*FillColor)(cell.TextObject[i].StrokeColor))
		}
		for i := range cell.PathObject {
			markColor(cell.PathObject[i].FillColor)
			markColor((*FillColor)(cell.PathObject[i].StrokeColor))
		}
		for i := range cell.PageBlock {
			markPageBlock(&cell.PageBlock[i])
		}
	}
	markPageBlock = func(block *PageBlock) {
		markObjects(block.Objects)
		for i := range block.ImageObject {
			markImage(block.ImageObject[i])
		}
		for i := range block.TextObject {
			markColor(block.TextObject[i].FillColor)
			markColor((*FillColor)(block.TextObject[i].StrokeColor))
		}
		for i := range block.PathObject {
			markColor(block.PathObject[i].FillColor)
			markColor((*FillColor)(block.PathObject[i].StrokeColor))
		}
		for i := range block.PageBlock {
			markPageBlock(&block.PageBlock[i])
		}
	}
	markObjects = func(objects []GraphicObject) {
		for i := range objects {
			switch objects[i].Type {
			case "ImageObject":
				markImage(*objects[i].ImageObject)
			case "TextObject", "Text":
				markColor(objects[i].TextObject.FillColor)
				markColor((*FillColor)(objects[i].TextObject.StrokeColor))
			case "PathObject", "Path":
				markColor(objects[i].PathObject.FillColor)
				markColor((*FillColor)(objects[i].PathObject.StrokeColor))
			}
		}
	}
	markXML := func(data []byte) {
		if !bytes.Contains(data, []byte("ImageMask")) {
			return
		}
		if fastMasks, ok := scanImageMasksFast(data); ok {
			for _, id := range fastMasks {
				masked[id] = true
			}
			return
		}
		decoder := xml.NewDecoder(bytes.NewReader(data))
		for {
			tok, err := decoder.Token()
			if err != nil {
				return
			}
			start, ok := tok.(xml.StartElement)
			if !ok || start.Name.Local != "ImageObject" {
				continue
			}
			var resourceID, substitution string
			hasMask := false
			for _, attr := range start.Attr {
				switch attr.Name.Local {
				case "ResourceID":
					resourceID = editorResourceID(attr.Value)
				case "Substitution":
					substitution = editorResourceID(attr.Value)
				case "ImageMask":
					if id := editorResourceID(attr.Value); id != "" {
						masked[id] = true
						hasMask = true
					}
				}
			}
			if hasMask {
				if resourceID != "" {
					masked[resourceID] = true
				}
				if substitution != "" {
					masked[substitution] = true
				}
			}
		}
	}
	for i := range e.pages {
		for j := range e.pages[i].Content.Layer {
			layer := &e.pages[i].Content.Layer[j]
			markObjects(layer.Objects)
			for k := range layer.ImageObject {
				markImage(layer.ImageObject[k])
			}
			for k := range layer.TextObject {
				markColor(layer.TextObject[k].FillColor)
				markColor((*FillColor)(layer.TextObject[k].StrokeColor))
			}
			for k := range layer.PathObject {
				markColor(layer.PathObject[k].FillColor)
				markColor((*FillColor)(layer.PathObject[k].StrokeColor))
			}
			for k := range layer.PageBlock {
				markPageBlock(&layer.PageBlock[k])
			}
		}
	}
	for i := range e.resources {
		if strings.HasSuffix(strings.ToLower(e.resources[i].name), ".xml") && len(e.resources[i].data) > 0 {
			markXML(e.resources[i].data)
		}
	}
	if e.source != nil && e.source.reader != nil {
		for name, data := range e.source.reader.files {
			if strings.HasSuffix(strings.ToLower(name), ".xml") && len(data) > 0 {
				markXML(data)
			}
		}
	}
	allowed := make(map[string]bool, len(e.resources))
	for i := range e.resources {
		res := e.resources[i]
		if res.image == nil || res.name == "" {
			continue
		}
		if masked[editorResourceID(res.image.ID)] {
			continue
		}
		allowed[cleanPackagePath(res.name)] = true
	}
	return allowed
}

// writeStreamingCompressed 按页流式编码直写ZIP并仅对非页面资源执行压缩去重，避免万页XML驻留内存
// 入参: ctx 取消上下文, archive 目标ZIP写出器, output 字节计数包装器, fonts 字体子集表, progress 进度回调
// 返回: int64 已写入字节数, error 编码或写入错误
func (e *Editor) writeStreamingCompressed(ctx context.Context, archive *zip.Writer, output *ofdCountingWriter, fonts map[string][]byte, progress editorProgress) (int64, error) {
	parts := make(map[string][]byte)
	err := e.writePartsWithOptions(ctx, func(name string, data []byte, _ bool) error {
		if subset, ok := fonts[name]; ok {
			data = subset
		}
		parts[name] = data
		return nil
	}, progress, true, true, nil)
	if err != nil {
		return 0, err
	}
	generated := make(map[string]editorGeneratedReferences, len(e.pages))
	defer func() {
		cleanupStagedFiles(generated)
		if e.output != nil && e.output.scan != nil {
			e.output.scan.cleanupStagedFiles()
		}
	}()
	type pooledPageSubmission struct {
		seq int
		buf *bytes.Buffer
	}
	var inFlight []pooledPageSubmission
	releaseAllInFlight := func() {
		for i := range inFlight {
			releaseWriteNewPageBuf(inFlight[i].buf)
			inFlight[i].buf = nil
		}
		inFlight = inFlight[:0]
	}
	defer releaseAllInFlight()
	progressCtx := progress.withContext(ctx)
	pipeline := newZipParallelWriter(e, archive, ctx)
	defer pipeline.close()
	if len(e.pages) >= ofdParallelPageMinCount && conversionWorkers(ctx) > 1 {
		dir := e.packageDirectory()
		names := make([]string, len(e.pages))
		for i, page := range e.pages {
			names[i] = packagePagePath(dir, page.ID)
		}
		if err := e.encodePagesParallel(ctx, e.pages, names, true, true, nil, progressCtx, func(_ int, name string, staged *editorStagedPage, scan *editorReferenceScan) error {
			defer staged.cleanup()
			if scan != nil && scan.safe && scan.seen && len(scan.stack) == 0 {
				if err := e.writeStagedPage(archive, zip.FileHeader{Name: name}, staged); err != nil {
					return err
				}
				parts[name] = nil
				generated[name] = editorGeneratedReferences{refs: scan.refs}
				return nil
			}
			input := imageInput{ReadCloser: staged.open(), ctx: ctx}
			raw, readErr := io.ReadAll(input)
			_ = input.Close()
			if readErr != nil {
				return readErr
			}
			parts[name] = raw
			return nil
		}); err != nil {
			return output.count, err
		}
	} else {
		submitted := 0
		reclaimCompleted := func() {
			if pipeline == nil || len(inFlight) == 0 {
				return
			}
			completed := submitted - pipeline.count
			reclaimed := 0
			for reclaimed < len(inFlight) && inFlight[reclaimed].seq <= completed {
				releaseWriteNewPageBuf(inFlight[reclaimed].buf)
				inFlight[reclaimed].buf = nil
				reclaimed++
			}
			if reclaimed > 0 {
				copy(inFlight, inFlight[reclaimed:])
				clear(inFlight[len(inFlight)-reclaimed:])
				inFlight = inFlight[:len(inFlight)-reclaimed]
			}
		}
		for i, page := range e.pages {
			if err := progressCtx.report("pages", i, len(e.pages)); err != nil {
				return output.count, err
			}
			reclaimCompleted()
			name := packagePagePath(e.packageDirectory(), page.ID)
			pageBuf := acquireWriteNewPageBuf()
			scan := &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, name: name, safe: true}
			x := acquireOFDXML(pageBuf, true)
			x.ctx = ctx
			x.references = scan
			x.glyphRemaps = e.writeGlyphRemaps
			x.page(page)
			err = x.finish()
			releaseOFDXML(x)
			if err != nil {
				releaseWriteNewPageBuf(pageBuf)
				return output.count, err
			}
			data := pageBuf.Bytes()
			if len(e.removedPages) != 0 && bytes.Contains(data, []byte("PageID")) {
				pruned, pruneErr := pruneCreatedPageReferences(ctx, data, e.removedPages)
				if pruneErr != nil {
					releaseWriteNewPageBuf(pageBuf)
					return output.count, pruneErr
				}
				if !bytes.Equal(pruned, data) {
					releaseWriteNewPageBuf(pageBuf)
					pageBuf = nil
					data = pruned
					rescan := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
					_, safe := rescan.scanContext(ctx, bytes.NewReader(data), name)
					scan.refs, scan.safe, scan.seen, scan.stack = rescan, safe, safe, nil
				}
			}
			if scan.safe && scan.seen && len(scan.stack) == 0 {
				method := uint16(zip.Deflate)
				if e.output != nil && e.output.storeOnly {
					method = zip.Store
				}
				header := zip.FileHeader{Name: name, Method: method}
				if pipeline != nil {
					if err := pipeline.submitEntry(header, data); err != nil {
						releaseWriteNewPageBuf(pageBuf)
						return output.count, err
					}
					if pipeline.syncDirect {
						releaseWriteNewPageBuf(pageBuf)
					} else {
						submitted++
						if pageBuf != nil {
							inFlight = append(inFlight, pooledPageSubmission{seq: submitted, buf: pageBuf})
						}
					}
					reclaimCompleted()
				} else {
					if err := e.writeOutputEntry(archive, header, data); err != nil {
						releaseWriteNewPageBuf(pageBuf)
						return output.count, err
					}
					releaseWriteNewPageBuf(pageBuf)
				}
				parts[name] = nil
				generated[name] = editorGeneratedReferences{refs: scan.refs}
			} else {
				if pageBuf != nil {
					parts[name] = bytes.Clone(data)
					releaseWriteNewPageBuf(pageBuf)
				} else {
					parts[name] = data
				}
			}
		}
	}
	if err := progressCtx.report("pages", len(e.pages), len(e.pages)); err != nil {
		return output.count, err
	}
	removed := make(map[string]bool)
	if e.output != nil && !e.output.protected {
		unused, err := e.compactResourceReferences(parts, nil, editorProgress(e.OnWriteProgress), generated, nil)
		if err != nil {
			return output.count, err
		}
		maps.Copy(removed, unused)
	}
	if err := e.compressResourceReferences(parts, nil, removed, generated); err != nil {
		return output.count, err
	}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		if removed[cleanPackagePath(name)] {
			continue
		}
		if parts[name] == nil {
			if staged := generated[name].staged; staged != nil {
				header := zip.FileHeader{Name: name}
				if pipeline != nil {
					if err := pipeline.submitStaged(header, staged); err != nil {
						return output.count, err
					}
				} else if err := e.writeStagedPage(archive, header, staged); err != nil {
					return output.count, err
				}
			}
			continue
		}
		header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, parts[name])}
		if pipeline != nil {
			if err := pipeline.submitEntry(header, parts[name]); err != nil {
				return output.count, err
			}
		} else if err := e.writeOutputEntry(archive, header, parts[name]); err != nil {
			return output.count, err
		}
	}
	if pipeline != nil {
		if err := pipeline.flush(); err != nil {
			return output.count, err
		}
		pipeline.close()
	}
	err = archive.Close()
	return output.count, err
}

// subsetFontsWithTemplates 在裁剪新增字体时纳入托管模板页用字，避免模板字符被裁除
// 入参: progress 写出进度回调
// 返回: map[string][]byte 字体子集表, error 扫描或裁剪错误
func (e *Editor) subsetFontsWithTemplates(progress editorProgress) (map[string][]byte, error) {
	_, templateFiles := e.usedOwnedTemplates()
	if len(templateFiles) == 0 {
		return e.subsetFonts(progress)
	}
	subsetEditor := *e
	subsetEditor.pages = slices.Clone(e.pages)
	for _, resource := range e.resources {
		if !templateFiles[resource.name] {
			continue
		}
		var tplPage PageContent
		if err := xml.Unmarshal(resource.data, &tplPage); err != nil {
			return nil, err
		}
		subsetEditor.pages = append(subsetEditor.pages, tplPage)
	}
	result, err := subsetEditor.subsetNewFonts(progress)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	source, err := e.subsetSnapshotFonts(ctx, progress.withContext(ctx))
	if err != nil {
		return nil, err
	}
	if result == nil {
		return source, nil
	}
	maps.Copy(result, source)
	return result, nil
}

// addOwnedTemplatePage 将本库生成的对象注册为标准OFD模板页，同时兼容纯内存与源文档模式
// 入参: ctx 取消上下文, area 模板页面区域, objects 模板图元对象, zOrder 模板层次, title 可选模板名称
// 返回: string 模板标识, error 校验、编码或取消错误
func (e *Editor) addOwnedTemplatePage(ctx context.Context, area PageArea, objects []GraphicObject, zOrder, title string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := e.prepareSourceIDsContext(ctx); err != nil {
		return "", err
	}
	savedMaxID := e.maxID
	committed := false
	defer func() {
		if !committed && e.sharedIDAlloc == nil {
			e.maxID = savedMaxID
		}
	}()
	zOrder = editorTemplateOrder(zOrder)
	validation := &editorValidation{Editor: e}
	prepared := make([]GraphicObject, len(objects))
	for i, object := range objects {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		objID, err := e.nextID()
		if err != nil {
			return "", err
		}
		item, err := validation.prepareObject(objID, object)
		if err != nil {
			return "", err
		}
		prepared[i] = item
	}
	tplID, err := e.nextID()
	if err != nil {
		return "", err
	}
	layerID, err := e.nextID()
	if err != nil {
		return "", err
	}
	tplPage := PageContent{
		Area:    area,
		Content: Content{Layer: []Layer{{ID: layerID, Type: "Body", Objects: prepared}}},
	}
	loc := e.packageName("Templates/Template_" + tplID + "/Content.xml")
	scan := &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, objects: make(map[string]bool), name: loc, safe: true}
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.references = scan
		x.page(tplPage)
	})
	if err != nil {
		return "", err
	}
	var refs []string
	var usage *editorVectorUsage
	if scan.safe && scan.seen && len(scan.stack) == 0 {
		refs = slices.Sorted(maps.Keys(scan.objects))
		usage = scan.vectorUsage(data)
	} else {
		refs, err = editorResourceReferences(data)
		if err != nil {
			return "", err
		}
	}
	tag := editorOwnedTemplatePrefix + tplID + "|" + zOrder + "|" + title
	resource := editorResource{
		name:       loc,
		data:       data,
		drawSource: tag,
		references: refs,
		usage:      usage,
	}
	if e.source != nil {
		baseSource := e.source
		baseReader := baseSource.reader
		docData, err := baseReader.readFileViewContext(ctx, baseReader.documentRoot)
		if err != nil {
			return "", err
		}
		root, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return "", err
		}
		common := root.child("CommonData")
		if common == nil {
			return "", fmt.Errorf("document has no CommonData")
		}
		attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: tplID}, {Name: xml.Name{Local: "BaseLoc"}, Value: "/" + loc}, {Name: xml.Name{Local: "ZOrder"}, Value: zOrder}}
		attrs.add("Name", title)
		fragment, err := common.containerXML("TemplatePage", attrs, nil)
		if err != nil {
			return "", err
		}
		var patched []byte
		if common.open == common.end {
			patched = editorAppendStructure(docData, common, fragment)
		} else {
			at := common.close
			if node := common.child("DefaultCS"); node != nil {
				at = node.start
			}
			patched = editorPatchXML(docData, []editorXMLPatch{{at, at, fragment}})
		}
		docPath := baseReader.resolvePackagePath(baseReader.documentRoot)
		nextReader := baseReader.detachedCopy()
		nextReader.encHold = nil
		nextReader.files = maps.Clone(baseReader.files)
		if nextReader.files == nil {
			nextReader.files = make(map[string][]byte, 2)
		}
		nextReader.deleted = maps.Clone(baseReader.deleted)
		nextReader.fileNames = nil
		nextReader.files[loc] = data
		delete(nextReader.deleted, loc)
		nextReader.files[docPath] = patched
		delete(nextReader.deleted, docPath)
		nextDoc := *baseSource.document
		nextDoc.CommonData.TemplatePage = append(slices.Clone(baseSource.document.CommonData.TemplatePage), TemplatePage{ID: tplID, Name: title, BaseLoc: "/" + loc, ZOrder: zOrder})
		nextReader.doc = &nextDoc
		nextSource := *baseSource
		nextSource.reader = nextReader
		nextSource.document = &nextDoc
		nextSource.appendOnlyFiles = maps.Clone(baseSource.appendOnlyFiles)
		nextSource.recordAppendOnlyFiles(map[string][]byte{loc: data, docPath: patched})
		e.resources = append(e.resources, resource)
		e.source = &nextSource
		if e.ownedReader == baseReader {
			e.ownedReader = nextReader
			e.ownedOwner = e
			e.ownedTx = e.transactionChanges
		}
		committed = true
		return tplID, nil
	}
	if e.precollectedFontValid {
		ok, err := e.collectPrecollectedObjects(ctx, prepared)
		if err != nil {
			e.precollectedFontValid = false
			return "", err
		}
		if !ok {
			e.precollectedFontValid = false
		}
	}
	e.resources = append(e.resources, resource)
	committed = true
	return tplID, nil
}

// usedOwnedTemplates 返回当前文档页面实际引用的托管模板页定义与文件路径集合
// 返回: []TemplatePage 模板定义清单, map[string]bool 模板文件路径集合
func (e *Editor) usedOwnedTemplates() ([]TemplatePage, map[string]bool) {
	usedIDs := make(map[string]bool)
	for _, page := range e.pages {
		for _, tpl := range page.Template {
			if id := editorResourceID(tpl.TemplateID); id != "" {
				usedIDs[id] = true
			}
		}
	}
	if len(usedIDs) == 0 {
		return nil, nil
	}
	var list []TemplatePage
	files := make(map[string]bool)
	for _, resource := range e.resources {
		tpl, ok := parseOwnedTemplateResource(resource)
		if !ok || !usedIDs[editorResourceID(tpl.ID)] {
			continue
		}
		list = append(list, tpl)
		files[resource.name] = true
	}
	return list, files
}

// Begin 创建本地文件写入事务
// 入参: ctx 取消上下文
// 返回: WriteTransaction 写入事务, error 文件状态错误
func (o *fileOutput) Begin(ctx context.Context) (WriteTransaction, error) {
	return o.target.Begin(ctx)
}

// ReadAt 在读锁保护下从临时文件随机读取指定字节区间
// 入参: data 目标缓冲, offset 数据偏移, limit 读取长度上限
// 返回: int 读取字节数, error 读取或关闭错误
func (h *snapshotTempHandle) ReadAt(data []byte, offset, limit int64) (int, error) {
	if h == nil || h.closed.Load() {
		return 0, os.ErrClosed
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.file == nil {
		return 0, os.ErrClosed
	}
	n, err := h.file.ReadAt(data[:limit], offset)
	if n > 0 && h.block != nil {
		xorSnapshotCTR(h.block, h.nonce, offset, data[:n], data[:n])
	}
	if err == nil && n < len(data) {
		err = io.EOF
	}
	return n, err
}

// Close 原子关闭并删除底层快照临时文件同时清零临时密钥，重复调用安全
// 返回: error 关闭或删除错误
func (h *snapshotTempHandle) Close() error {
	if h == nil || !h.closed.CompareAndSwap(false, true) {
		return nil
	}
	h.mu.Lock()
	file, name := h.file, h.name
	h.file, h.name = nil, ""
	clear(h.key)
	h.key = nil
	clear(h.nonce[:])
	h.block = nil
	h.mu.Unlock()
	if file == nil {
		return nil
	}
	err := file.Close()
	if name != "" {
		if rmErr := os.Remove(name); err == nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = rmErr
		}
	}
	return err
}

// ReadAt 从底层快照缓冲随机读取字节
// 入参: data 目标缓冲, offset 数据偏移
// 返回: int 读取字节数, error 偏移或结束错误
func (r *snapshotReaderAt) ReadAt(data []byte, offset int64) (int, error) {
	return r.buf.ReadAt(data, offset)
}

// Write 追加快照数据，超出内存阈值时自动迁移至临时文件并在敏感模式下以一次性密钥加密落盘
// 入参: data 待写数据
// 返回: int 写入字节数, error 写入错误
func (b *editorSnapshotBuffer) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	limit := b.spillLimit
	if limit < 0 {
		limit = 0
	} else if limit == 0 {
		limit = editorSnapshotArchiveLimit
	}
	if b.temp == nil && b.err == nil && b.size+int64(len(data)) > limit {
		var key []byte
		var nonce [8]byte
		var block cipher.Block
		var initErr error
		if b.encryptSpill {
			key = make([]byte, sm4.BlockSize)
			if _, err := rand.Read(key); err != nil {
				initErr = err
			} else if _, err := rand.Read(nonce[:]); err != nil {
				initErr = err
			} else if block, err = sm4.NewCipher(key); err != nil {
				initErr = err
			}
		}
		if initErr != nil {
			clear(key)
			clear(nonce[:])
			b.err = initErr
		} else {
			temp, err := os.CreateTemp("", "ofdgo-snapshot-*.tmp")
			if err != nil {
				clear(key)
				clear(nonce[:])
				b.err = err
			} else {
				written := int64(0)
				var spillErr error
				for i, chunk := range b.chunks {
					valid := len(chunk)
					if i == len(b.chunks)-1 {
						if rem := int(b.size % editorSnapshotChunkSize); rem != 0 {
							valid = rem
						}
					}
					if _, wErr := writeSnapshotFile(temp, block, nonce, written, chunk[:valid]); wErr != nil {
						spillErr = wErr
						break
					}
					written += int64(valid)
				}
				if spillErr == nil && written == b.size {
					for _, chunk := range b.chunks {
						clear(chunk)
					}
					b.temp = &snapshotTempHandle{file: temp, name: temp.Name(), key: key, nonce: nonce, block: block}
					b.chunks = nil
				} else {
					if spillErr == nil {
						spillErr = io.ErrShortWrite
					}
					clear(key)
					clear(nonce[:])
					b.err = spillErr
					name := temp.Name()
					_ = temp.Close()
					_ = os.Remove(name)
				}
			}
		}
	}
	if b.temp != nil {
		b.temp.mu.RLock()
		file, block, nonce := b.temp.file, b.temp.block, b.temp.nonce
		if file == nil {
			b.temp.mu.RUnlock()
			return 0, os.ErrClosed
		}
		n, err := writeSnapshotFile(file, block, nonce, b.size, data)
		b.temp.mu.RUnlock()
		b.size += int64(n)
		return n, err
	}
	size := len(data)
	for len(data) > 0 {
		offset := int(b.size % editorSnapshotChunkSize)
		if offset == 0 {
			b.chunks = append(b.chunks, make([]byte, editorSnapshotChunkSize))
		}
		n := copy(b.chunks[len(b.chunks)-1][offset:], data)
		b.size += int64(n)
		data = data[n:]
	}
	return size, nil
}

// ReadAt 跨块或从溢出临时文件读取快照，支持并发随机读取
// 入参: data 目标缓冲, offset 数据偏移
// 返回: int 读取字节数, error 偏移或结束错误
func (b *editorSnapshotBuffer) ReadAt(data []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("negative snapshot offset")
	}
	if b.temp != nil {
		if offset >= b.size {
			return 0, io.EOF
		}
		limit := min(int64(len(data)), b.size-offset)
		return b.temp.ReadAt(data, offset, limit)
	}
	read := 0
	for len(data) > 0 {
		if offset >= b.size {
			return read, io.EOF
		}
		block := b.chunks[offset/editorSnapshotChunkSize]
		start := int(offset % editorSnapshotChunkSize)
		size := min(int64(len(block)-start), b.size-offset, int64(len(data)))
		n := copy(data, block[start:start+int(size)])
		read += n
		offset += int64(n)
		data = data[n:]
	}
	return read, nil
}

// Close 释放内存分块并原子关闭删除溢出的临时文件
// 返回: error 关闭或删除错误
func (b *editorSnapshotBuffer) Close() error {
	for _, chunk := range b.chunks {
		clear(chunk)
	}
	b.chunks = nil
	if b.temp == nil {
		return nil
	}
	return b.temp.Close()
}

// report 回报进度并原样传递调用方停止原因
// 入参: stage 阶段, completed 已处理项, total 总项数
// 返回: error 调用方停止原因
func (progress editorProgress) report(stage string, completed, total int) error {
	if progress != nil {
		return progress(stage, completed, total)
	}
	return nil
}

// withContext 在进度回调前后检查取消，保留回调的原始错误
// 入参: ctx 取消上下文
// 返回: editorProgress 可取消的进度回调
func (progress editorProgress) withContext(ctx context.Context) editorProgress {
	return func(stage string, completed, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := progress.report(stage, completed, total); err != nil {
			return err
		}
		return ctx.Err()
	}
}

// Write 写入并累计字节数
// 入参: data 数据
// 返回: int 字节数, error 错误信息
func (w *ofdCountingWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.count += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// page 按标准顺序写出页面定义、图层、对象及动作
// 入参: page 页面内容
func (x *ofdXML) page(page PageContent) {
	x.root("Page", nil)
	x.pageHeader(page)
	if len(page.Content.Layer) > 0 {
		x.start("Content", nil)
		for _, layer := range page.Content.Layer {
			if x.err != nil {
				return
			}
			x.layer(layer)
		}
		x.end("Content")
	}
	x.actions(page.Actions)
	x.end("Page")
}

// pageHeader 写出模板、页资源及页面区域
// 入参: page 页面内容
func (x *ofdXML) pageHeader(page PageContent) {
	for _, template := range page.Template {
		attrs := ofdAttrs{{Name: xml.Name{Local: "TemplateID"}, Value: template.TemplateID}}
		attrs.add("ZOrder", template.ZOrder)
		x.start("Template", attrs)
		x.end("Template")
	}
	for _, resource := range page.PageRes {
		x.text("PageRes", resource)
	}
	if page.Area != (PageArea{}) && page.Area.PhysicalBox != "" {
		x.pageArea("Area", page.Area)
	}
}

// pageArea 写出物理、显示、版心及出血区域，省略未定义的可选区域
// 入参: name 区域容器名称, area 页面区域
func (x *ofdXML) pageArea(name string, area PageArea) {
	x.start(name, nil)
	x.text("PhysicalBox", area.PhysicalBox)
	for _, field := range [][2]string{{"ApplicationBox", area.ApplicationBox}, {"ContentBox", area.ContentBox}, {"BleedBox", area.BleedBox}} {
		if field[1] != "" {
			x.text(field[0], field[1])
		}
	}
	x.end(name)
}

// layer 写出新建图层及其对象，恢复嵌套PageBlock结构与ID
// 入参: layer 图层对象
func (x *ofdXML) layer(layer Layer) {
	var attrs ofdAttrs
	attrs.add("ID", layer.ID)
	attrs.add("Type", layer.Type)
	attrs.add("DrawParam", layer.DrawParam)
	x.start("Layer", attrs)
	x.graphicObjects(layer.Objects, layer.PageBlock)
	x.end("Layer")
}

// graphicObjects 按嵌套PageBlock路径栈写出图形对象序列并保留空页块
// 入参: objects 图形对象序列, blocks 页块列表
func (x *ofdXML) graphicObjects(objects []GraphicObject, blocks []PageBlock) {
	if len(objects) == 0 {
		for _, block := range blocks {
			if x.err != nil {
				return
			}
			x.pageBlock(block)
		}
		return
	}
	var open []string
	var emitted map[string]bool
	trackEmitted := len(blocks) > 0
	for _, object := range objects {
		if x.err != nil {
			return
		}
		target := object.pageBlocks
		common := 0
		for common < len(open) && common < len(target) && open[common] == target[common] {
			common++
		}
		for i := len(open) - 1; i >= common; i-- {
			x.end("PageBlock")
		}
		for i := common; i < len(target); i++ {
			var attrs ofdAttrs
			attrs.add("ID", target[i])
			x.start("PageBlock", attrs)
			if trackEmitted {
				if emitted == nil {
					emitted = make(map[string]bool, len(blocks))
				}
				emitted[target[i]] = true
			}
		}
		open = target
		x.object(object, false)
	}
	for range open {
		x.end("PageBlock")
	}
	if trackEmitted {
		x.emitEmptyPageBlocks(blocks, emitted)
	}
}

// pageBlock 递归写出结构化PageBlock节点及其内部对象
// 入参: block 页块对象
func (x *ofdXML) pageBlock(block PageBlock) {
	var attrs ofdAttrs
	attrs.add("ID", block.ID)
	x.start("PageBlock", attrs)
	if len(block.Objects) != 0 {
		trimmed := make([]GraphicObject, len(block.Objects))
		for i, object := range block.Objects {
			if len(object.pageBlocks) > 0 && object.pageBlocks[0] == block.ID {
				object.pageBlocks = object.pageBlocks[1:]
			}
			trimmed[i] = object
		}
		x.graphicObjects(trimmed, block.PageBlock)
	} else {
		for i := range block.TextObject {
			x.object(GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i]}, false)
		}
		for i := range block.PathObject {
			x.object(GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i]}, false)
		}
		for i := range block.ImageObject {
			x.object(GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i]}, false)
		}
		for i := range block.CompositeObject {
			x.object(GraphicObject{Type: "CompositeObject", CompositeObject: &block.CompositeObject[i]}, false)
		}
		for _, child := range block.PageBlock {
			x.pageBlock(child)
		}
	}
	x.end("PageBlock")
}

// emitEmptyPageBlocks 补写未在扁平对象序列中出现的空PageBlock节点
// 入参: blocks 页块列表, emitted 已输出页块集合
func (x *ofdXML) emitEmptyPageBlocks(blocks []PageBlock, emitted map[string]bool) {
	for _, block := range blocks {
		if x.err != nil {
			return
		}
		if len(block.Objects) == 0 && len(block.TextObject) == 0 && len(block.PathObject) == 0 && len(block.ImageObject) == 0 && len(block.CompositeObject) == 0 {
			if !emitted[block.ID] {
				var attrs ofdAttrs
				attrs.add("ID", block.ID)
				x.start("PageBlock", attrs)
				x.emitEmptyPageBlocks(block.PageBlock, emitted)
				x.end("PageBlock")
			}
			continue
		}
		x.emitEmptyPageBlocks(block.PageBlock, emitted)
	}
}

// resources 写出文档资源索引
// 入参: fonts 字体资源, images 图片资源, spaces 颜色空间
func (x *ofdXML) resources(fonts, images []editorResource, spaces []ColorSpace) {
	x.root("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "Res"}})
	if len(spaces) != 0 {
		x.start("ColorSpaces", nil)
		for _, space := range spaces {
			if x.err != nil {
				return
			}
			bits := space.BitsPerComponent
			if bits <= 0 {
				bits = 8
			}
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: space.ID}, {Name: xml.Name{Local: "Type"}, Value: space.Type}, {Name: xml.Name{Local: "BitsPerComponent"}, Value: strconv.Itoa(bits)}}
			attrs.add("Profile", space.Profile)
			x.start("ColorSpace", attrs)
			if len(space.Palette) != 0 {
				x.start("Palette", nil)
				for _, entry := range space.Palette {
					x.text("CV", entry)
				}
				x.end("Palette")
			}
			x.end("ColorSpace")
		}
		x.end("ColorSpaces")
	}
	if len(fonts) != 0 {
		x.start("Fonts", nil)
		for _, resource := range fonts {
			if x.err != nil {
				return
			}
			font := resource.font
			var attrs ofdAttrs
			attrs.add("ID", font.ID)
			attrs.add("FontName", font.FontName)
			attrs.add("FamilyName", font.FamilyName)
			attrs.add("Charset", font.Charset)
			if font.Bold {
				attrs.add("Bold", "true")
			}
			if font.Italic {
				attrs.add("Italic", "true")
			}
			if font.Serif {
				attrs.add("Serif", "true")
			}
			if font.FixedWidth {
				attrs.add("FixedWidth", "true")
			}
			x.start("Font", attrs)
			if font.FontFile != "" {
				x.text("FontFile", font.FontFile)
			}
			x.end("Font")
		}
		x.end("Fonts")
	}
	if len(images) != 0 {
		x.start("MultiMedias", nil)
		for _, resource := range images {
			if x.err != nil {
				return
			}
			image := resource.image
			var attrs ofdAttrs
			attrs.add("ID", image.ID)
			attrs.add("Type", image.Type)
			attrs.add("Format", image.Format)
			x.start("MultiMedia", attrs)
			x.text("MediaFile", image.MediaFile)
			x.end("MultiMedia")
		}
		x.end("MultiMedias")
	}
	x.end("Res")
}

// flushIfNeeded 当内部缓冲达到阈值时刷写到底层输出流
func (x *ofdXML) flushIfNeeded() {
	if !x.direct && x.err == nil && x.buf.Len() >= 16384 {
		_, x.err = x.w.Write(x.buf.Bytes())
		x.buf.Reset()
	}
}

// writeEscapedTextCode 仅对首尾及连续空格转义为&#x20;，单个中间空格保持原字符
// 入参: value 文本编码内容
func (x *ofdXML) writeEscapedTextCode(value string) {
	n := len(value)
	if n == 0 {
		return
	}
	fast := true
	if value[0] == ' ' || value[n-1] == ' ' {
		fast = false
	} else {
		for i := range n {
			b := value[i]
			if ofdXMLAttrSafe[b] == 0 || (b == ' ' && value[i-1] == ' ') {
				fast = false
				break
			}
		}
	}
	if fast {
		x.buf.WriteString(value)
		return
	}
	last := 0
	for i := 0; i < n; {
		b := value[i]
		if b < utf8.RuneSelf {
			var esc string
			switch b {
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			case ' ':
				if i == 0 || i == n-1 || value[i-1] == ' ' || value[i+1] == ' ' {
					esc = "&#x20;"
				}
			default:
				if b < 0x20 {
					esc = "\uFFFD"
				}
			}
			if esc != "" {
				if i > last {
					x.buf.WriteString(value[last:i])
				}
				x.buf.WriteString(esc)
				last = i + 1
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if (r == utf8.RuneError && width == 1) || r == 0xFFFE || r == 0xFFFF {
			if i > last {
				x.buf.WriteString(value[last:i])
			}
			x.buf.WriteString("\uFFFD")
			last = i + width
		}
		i += width
	}
	if last < n {
		x.buf.WriteString(value[last:])
	}
}

// writeEscaped 按XML 1.0规范单遍高速转义文本至内部缓冲，纯安全ASCII整段直写
// 入参: value 原始文本, escapeSpace 是否将空格转为&#x20;
func (x *ofdXML) writeEscaped(value string, escapeSpace bool) {
	n := len(value)
	if n == 0 {
		return
	}
	i := 0
	if !escapeSpace {
		for i < n && ofdXMLAttrSafe[value[i]] != 0 {
			i++
		}
		if i == n {
			x.buf.WriteString(value)
			return
		}
	}
	last := 0
	for i < n {
		b := value[i]
		if b < utf8.RuneSelf {
			if ofdXMLAttrSafe[b] != 0 && (!escapeSpace || b != ' ') {
				i++
				continue
			}
			var esc string
			switch b {
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			case ' ':
				if escapeSpace {
					esc = "&#x20;"
				}
			default:
				if b < 0x20 {
					esc = "\uFFFD"
				}
			}
			if esc != "" {
				if i > last {
					x.buf.WriteString(value[last:i])
				}
				x.buf.WriteString(esc)
				last = i + 1
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if (r == utf8.RuneError && width == 1) || r == 0xFFFE || r == 0xFFFF {
			if i > last {
				x.buf.WriteString(value[last:i])
			}
			x.buf.WriteString("\uFFFD")
			last = i + width
		}
		i += width
	}
	if last < n {
		x.buf.WriteString(value[last:])
	}
}

// writeAttrRaw 零转义直写已知安全属性（数值、枚举、布尔及已检验紧凑列表）
// 入参: name 属性名, value 安全属性值
func (x *ofdXML) writeAttrRaw(name, value string) {
	if value == "" {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.WriteString(value)
	x.buf.WriteByte('"')
}

// writeAttrEscaped 写出需要XML转义的非空属性
// 入参: name 属性名, value 属性值
func (x *ofdXML) writeAttrEscaped(name, value string) {
	if value == "" {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.writeEscaped(value, false)
	x.buf.WriteByte('"')
}

// writeCompactListAttr 零分配写出紧凑数值列表属性
// 入参: name 属性名, value 坐标或矩形文本
func (x *ofdXML) writeCompactListAttr(name, value string) {
	if value == "" {
		return
	}
	if isCompactNumberList(value) {
		x.writeAttrRaw(name, value)
		return
	}
	var stack [128]byte
	out, ok := appendCompactList(stack[:0], value)
	if !ok {
		x.writeAttrEscaped(name, value)
		return
	}
	if len(out) == 0 {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactCTMAttr 零分配写出紧凑变换矩阵属性
// 入参: value 变换矩阵文本, omitIdentity 是否省略单位阵
func (x *ofdXML) writeCompactCTMAttr(value string, omitIdentity bool) {
	if compact, omit := isCompactCTMString(value, omitIdentity); compact {
		if !omit {
			x.writeAttrRaw("CTM", value)
		}
		return
	}
	var stack [128]byte
	out, valid, omit := appendCompactCTM(stack[:0], value, omitIdentity)
	if !valid {
		x.writeAttrEscaped("CTM", value)
		return
	}
	if omit {
		return
	}
	x.buf.WriteString(` CTM="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactDeltaAttr 零分配写出紧凑位移数组属性
// 入参: name 属性名, value 位移数组文本
func (x *ofdXML) writeCompactDeltaAttr(name, value string) {
	if value == "" {
		return
	}
	if isCompactDeltaFast(value) {
		x.writeAttrRaw(name, value)
		return
	}
	var stack [256]byte
	out, ok := appendCompactDelta(stack[:0], value)
	if !ok {
		x.writeAttrEscaped(name, value)
		return
	}
	if len(out) == 0 {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactNumAttr 零分配写出量化至6位小数的非零毫米属性
// 入参: name 属性名, value 数值
func (x *ofdXML) writeCompactNumAttr(name string, value float64) {
	if value == 0 {
		return
	}
	var buf [32]byte
	out := appendCompactNumber(buf[:0], value)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeNumAttr 零分配写出非零双精度属性
// 入参: name 属性名, value 数值
func (x *ofdXML) writeNumAttr(name string, value float64) {
	if value == 0 {
		return
	}
	var buf [32]byte
	out := strconv.AppendFloat(buf[:0], value, 'g', -1, 64)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeIntAttr 零分配写出整数属性
// 入参: name 属性名, value 整数值
func (x *ofdXML) writeIntAttr(name string, value int) {
	var buf [24]byte
	out := strconv.AppendInt(buf[:0], int64(value), 10)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeFlagAttr 写出显式布尔属性
// 入参: name 属性名, value 布尔指针
func (x *ofdXML) writeFlagAttr(name string, value *bool) {
	if value != nil {
		if *value {
			x.writeAttrRaw(name, "true")
		} else {
			x.writeAttrRaw(name, "false")
		}
	}
}

// writeFlagDefaultAttr 省略等于规范默认值的布尔属性
// 入参: name 属性名, value 布尔指针, def 标准默认值
func (x *ofdXML) writeFlagDefaultAttr(name string, value *bool, def bool) {
	if value != nil && *value != def {
		if *value {
			x.writeAttrRaw(name, "true")
		} else {
			x.writeAttrRaw(name, "false")
		}
	}
}

// writeAlphaDefaultAttr 省略等于规范默认值255的透明度属性
// 入参: value 透明度指针
func (x *ofdXML) writeAlphaDefaultAttr(value *int) {
	if value != nil && *value != 255 {
		x.writeIntAttr("Alpha", *value)
	}
}

// token 写入XML标记并保留首个错误
// 入参: token XML标记
func (x *ofdXML) token(token xml.Token) {
	if !x.checkContext() {
		return
	}
	switch v := token.(type) {
	case xml.StartElement:
		x.buf.WriteByte('<')
		x.buf.WriteString(v.Name.Local)
		for _, attr := range v.Attr {
			x.buf.WriteByte(' ')
			x.buf.WriteString(attr.Name.Local)
			x.buf.WriteString(`="`)
			x.writeEscaped(attr.Value, false)
			x.buf.WriteByte('"')
		}
		x.buf.WriteByte('>')
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	case xml.EndElement:
		x.buf.WriteString("</")
		x.buf.WriteString(v.Name.Local)
		x.buf.WriteByte('>')
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	case xml.CharData:
		x.writeEscaped(string(v), false)
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	}
}

// checkContext 保留首个编码或取消错误，高频调用每64步检查一次上下文以降低接口调度开销
// 返回: bool 是否可以继续编码
func (x *ofdXML) checkContext() bool {
	if x.err != nil {
		return false
	}
	if x.ctx != nil {
		x.ctxOps++
		if x.ctxOps&63 == 1 {
			x.err = x.ctx.Err()
		}
	}
	return x.err == nil
}

// checkContextNow 立即检查上下文是否取消
// 返回: bool 是否可以继续编码
func (x *ofdXML) checkContextNow() bool {
	if x.err == nil && x.ctx != nil {
		x.err = x.ctx.Err()
	}
	return x.err == nil
}

// referenceStart 零装箱记录标准OFD命名空间起始元素，消除ofd前缀拼接与xml.Token装箱
// 入参: localName 不含ofd前缀的元素名, attrs 元素属性列表
func (x *ofdXML) referenceStart(localName string, attrs ofdAttrs) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	s.ctx = x.ctx
	if !s.safe {
		x.references = nil
		return
	}
	if len(s.stack) > 0 && (s.stack[0] == "RichText" || s.stack[0] == "Text" || s.stack[0] == "Table" || s.stack[0] == "HeaderFooter" || s.stack[0] == "Barcode") {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "CustomTags" {
		if !(len(s.stack) == 0 || len(s.stack) == 1 && s.stack[0] == "Document") {
			s.safe = false
			x.references = nil
			return
		}
	}
	ctDepth := s.customTagsDepth()
	if ctDepth >= 0 {
		if !(len(s.stack) == ctDepth+1 && localName == "CustomTag" || len(s.stack) == ctDepth+2 && s.stack[ctDepth+1] == "CustomTag" && (localName == "FileLoc" || localName == "SchemaLoc")) {
			s.safe = false
			x.references = nil
			return
		}
	} else if localName == "CustomTag" {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "Extensions" || localName == "ExtendData" || localName == "Data" {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "CustomTag" {
		var kind, namespace string
		for _, attr := range attrs {
			if attr.Name.Space == "" && attr.Name.Local == "TypeID" {
				kind = attr.Value
			}
			if attr.Name.Space == "" && attr.Name.Local == "NameSpace" {
				namespace = attr.Value
			}
		}
		tag := CustomTag{TypeID: kind, NameSpace: namespace}
		internalFontSafe := kind == textTagType && namespace == textNamespace || kind == richTextTagType && namespace == richTextNamespace || kind == tableTagType && namespace == tableNamespace || kind == headerFooterTagType && namespace == headerFooterNamespace || kind == barcodeTagType && namespace == barcodeNamespace
		if !internalFontSafe && !isKnownResourceSafeTagMeta(tag) {
			s.safe = false
			x.references = nil
			return
		}
		s.currentCustomTag = tag
		s.externalCustomTag = !internalFontSafe
	}
	if len(s.stack) == 0 {
		if s.seen {
			s.safe = false
			x.references = nil
			return
		}
		s.seen = true
		if localName == "Document" {
			if s.refs.documents == nil {
				s.refs.documents = make(map[string]bool)
			}
			s.refs.documents[s.name] = true
		}
		s.resource = localName == "Res"
		if s.resource {
			for _, attr := range attrs {
				if attr.Name.Local == "BaseLoc" {
					s.base = attr.Value
				}
			}
		}
	}
	var usage *editorFontUsage
	switch localName {
	case "Template", "PageRes", "CompositeObject", "CompositeGraphicUnit", "PageBlock":
		s.graphicIDs = nil
	}
	if len(s.fonts) != 0 {
		usage = s.fonts[len(s.fonts)-1]
		if usage != nil && (s.stack[len(s.stack)-1] == "TextCode" || s.stack[len(s.stack)-1] == "Glyphs") {
			usage.unsafe = true
		}
	}
	custom := localName == "CustomTags" || ctDepth >= 0
	root, parent := localName, ""
	if len(s.stack) != 0 {
		root, parent = s.stack[0], s.stack[len(s.stack)-1]
	}
	for _, attr := range attrs {
		attrName := attr.Name.Local
		if attr.Name.Space == "xmlns" || attrName == "xmlns" || attrName == "xmlns:ofd" || attr.Name.Space == XMLNamespace {
			continue
		}
		if attr.Name.Space != "" || custom && (localName != "CustomTag" || attrName != "TypeID" && attrName != "NameSpace") {
			s.safe = false
			x.references = nil
			return
		}
		if editorResourceReferenceKind(attrName, s.resource) != editorReferenceNone && !editorReferenceTextSafe(attr.Value) {
			s.safe = false
			x.references = nil
			return
		}
		if attrName != "ID" {
			s.refs.reference(s.name, s.base, attrName, attr.Value, s.resource)
		} else if s.resource && len(s.stack) == 2 && editorResourceElement(s.stack[1]) == localName {
			if id := editorResourceID(attr.Value); id != "" {
				if s.refs.definedIDs == nil {
					s.refs.definedIDs = make(map[string]int)
				}
				s.refs.definedIDs[id]++
			}
		} else if s.graphicIDs != nil {
			switch localName {
			case "TextObject", "PathObject", "ImageObject":
				if id := editorResourceID(attr.Value); id != "" {
					s.graphicIDs[id] = true
				}
			}
		}
		s.fileReference(root, parent, localName, attrName, attr.Value)
		if s.objects != nil && editorObjectReference(attrName) {
			id := attr.Value
			if key := editorResourceID(id); key != "" {
				id = key
			}
			s.objects[id] = true
		}
		if attrName == "Font" {
			usage = s.refs.fontUsage(attr.Value)
			if localName != "TextObject" && localName != "Text" {
				usage.unsafe = true
			}
		}
		if localName == "TextCode" && attrName == "Index" && attr.Value != "" && usage != nil {
			if err := usage.index(s.ctx, attr.Value); err != nil {
				s.safe = false
				x.references = nil
				x.checkContextNow()
				return
			}
		}
	}
	s.stack = append(s.stack, localName)
	s.fonts = append(s.fonts, usage)
	s.text.Reset()
	s.capture = editorResourceReferenceKind(localName, s.resource) != editorReferenceNone || usage != nil && (localName == "TextCode" || localName == "Glyphs")
	if len(s.stack) >= 2 && packageReference(s.stack[0], s.stack[len(s.stack)-2], localName, "") != packageReferenceNone {
		s.capture = true
	}
}

// referenceEnd 零装箱记录标准OFD命名空间结束元素
// 入参: localName 不含ofd前缀的元素名
func (x *ofdXML) referenceEnd(localName string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	s.ctx = x.ctx
	if !s.safe {
		x.references = nil
		return
	}
	if len(s.stack) == 0 || s.stack[len(s.stack)-1] != localName {
		s.safe = false
		x.references = nil
		return
	}
	ctDepth := s.customTagsDepth()
	if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && localName == "SchemaLoc" {
		schema := strings.TrimSpace(s.text.String())
		if schema != "" {
			if !s.externalCustomTag {
				s.safe = false
				x.references = nil
				return
			}
			s.currentCustomTag.SchemaLoc = schema
		}
	}
	if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && localName == "FileLoc" {
		if target := cleanPackagePath(resolveResourcePath(s.name, s.base, s.text.String())); target != "" {
			s.refs.addCustomTagFile(target, s.currentCustomTag)
		}
	}
	if ctDepth >= 0 && len(s.stack) == ctDepth+2 && localName == "CustomTag" {
		s.currentCustomTag = CustomTag{}
		s.externalCustomTag = false
	}
	textVal := s.text.String()
	s.refs.reference(s.name, s.base, localName, textVal, s.resource)
	if len(s.stack) >= 2 {
		root := s.stack[0]
		if ctDepth >= 0 && len(s.stack) == ctDepth+3 {
			root = "CustomTags"
		}
		s.fileReference(root, s.stack[len(s.stack)-2], localName, "", textVal)
	}
	if len(s.stack) == 3 && s.stack[0] == "DocVersion" && s.stack[1] == "FileList" && localName == "File" {
		if name := editorResourceLocation(s.name, "", textVal); name != "" {
			if s.refs.versions == nil {
				s.refs.versions = make(map[string]bool)
			}
			s.refs.versions[name] = true
		}
	}
	if s.objects != nil && (localName == "Thumbnail" || localName == "Substitution") {
		if id := editorResourceID(textVal); id != "" {
			s.objects[id] = true
		}
	}
	if localName == "Font" && strings.TrimSpace(textVal) != "" {
		s.refs.fontUsage(textVal).unsafe = true
	}
	if usage := s.fonts[len(s.fonts)-1]; usage != nil {
		if err := usage.text(s.ctx, localName, textVal); err != nil {
			s.safe = false
			x.references = nil
			x.checkContextNow()
			return
		}
	}
	s.stack = s.stack[:len(s.stack)-1]
	s.fonts = s.fonts[:len(s.fonts)-1]
	s.text.Reset()
	s.capture = false
	if len(s.stack) != 0 {
		key, usage := s.stack[len(s.stack)-1], s.fonts[len(s.fonts)-1]
		s.capture = editorResourceReferenceKind(key, s.resource) != editorReferenceNone || usage != nil && (key == "TextCode" || key == "Glyphs")
	}
}

// referenceText 零装箱记录标准OFD文本叶子元素，跳过路径指令等无引用叶子并避免CharData拷贝
// 入参: localName 不含ofd前缀的元素名, value 文本内容
func (x *ofdXML) referenceText(localName, value string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	if localName == "AbbreviatedData" && s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			return
		}
	}
	if localName == "Glyphs" && s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			if len(s.fonts) != 0 {
				if usage := s.fonts[len(s.fonts)-1]; usage != nil {
					if !editorReferenceTextSafe(value) {
						s.safe = false
						x.references = nil
						return
					}
					if err := usage.text(x.ctx, "Glyphs", value); err != nil {
						s.safe = false
						x.references = nil
						x.checkContextNow()
					}
				}
			}
			return
		}
	}
	x.referenceStart(localName, nil)
	if x.references == nil {
		return
	}
	if s.capture {
		if !editorReferenceTextSafe(value) {
			s.safe = false
			x.references = nil
			return
		}
		s.text.WriteString(value)
	}
	x.referenceEnd(localName)
}

// referenceTextCode 零装箱记录TextCode节点字体用字与可选索引属性，彻底消除CharData切片分配
// 入参: attrs 节点属性, value 已规范化的文本内容
func (x *ofdXML) referenceTextCode(attrs ofdAttrs, value string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	if s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			var usage *editorFontUsage
			if len(s.fonts) != 0 {
				usage = s.fonts[len(s.fonts)-1]
			}
			if usage == nil {
				return
			}
			for _, attr := range attrs {
				if attr.Name.Local == "Index" && attr.Value != "" {
					if err := usage.index(x.ctx, attr.Value); err != nil {
						s.safe = false
						x.references = nil
						x.checkContextNow()
						return
					}
				}
			}
			if !editorReferenceTextSafe(value) {
				s.safe = false
				x.references = nil
				return
			}
			if err := usage.text(x.ctx, "TextCode", value); err != nil {
				s.safe = false
				x.references = nil
				x.checkContextNow()
			}
			return
		}
	}
	x.referenceStart("TextCode", attrs)
	if x.references == nil {
		return
	}
	if s.capture {
		if !editorReferenceTextSafe(value) {
			s.safe = false
			x.references = nil
			return
		}
		s.text.WriteString(value)
	}
	x.referenceEnd("TextCode")
}

// root 写入声明命名空间的根节点
// 入参: name 节点名, attrs 属性
func (x *ofdXML) root(name string, attrs ofdAttrs) {
	attrs.add("xmlns:ofd", ofdNamespace2016)
	x.start(name, attrs)
}

// start 写入节点起始标记
// 入参: name 节点名, attrs 属性
func (x *ofdXML) start(name string, attrs ofdAttrs) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	for _, attr := range attrs {
		x.buf.WriteByte(' ')
		x.buf.WriteString(attr.Name.Local)
		x.buf.WriteString(`="`)
		x.writeEscaped(attr.Value, false)
		x.buf.WriteByte('"')
	}
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceStart(name, attrs)
	}
}

// end 写入节点结束标记
// 入参: name 节点名
func (x *ofdXML) end(name string) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("</ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceEnd(name)
	}
}

// text 写入文本节点
// 入参: name 节点名, value 文本
func (x *ofdXML) text(name, value string) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.writeEscaped(value, false)
	x.buf.WriteString("</ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceText(name, value)
	}
}

// finish 完成XML输出
// 返回: error 错误信息
func (x *ofdXML) finish() error {
	if !x.checkContextNow() {
		return x.err
	}
	if !x.direct && x.buf.Len() > 0 {
		_, x.err = x.w.Write(x.buf.Bytes())
		x.buf.Reset()
	}
	return x.err
}

// object 按OFD规定顺序写出基本对象，数值与紧凑列表直写缓冲消除中间字符串分配
// 入参: object 图形对象, root 是否为根节点
func (x *ofdXML) object(object GraphicObject, root bool) {
	if !x.checkContext() {
		return
	}
	var fill, stroke *FillColor
	var actions []Action
	tagName := object.Type
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(tagName)
	if root {
		x.writeAttrRaw("xmlns:ofd", ofdNamespace2016)
	}
	var refAttrs ofdAttrs
	if x.references != nil {
		refAttrs = x.attrs[:0]
	}
	switch object.Type {
	case "TextObject", "Text":
		obj := object.TextObject
		if object.Type == "TextObject" {
			x.writeAttrEscaped("ID", obj.ID)
			if x.references != nil {
				refAttrs.add("ID", obj.ID)
			}
		}
		x.writeAttrEscaped("Name", obj.Name)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		x.writeAttrEscaped("Font", obj.Font)
		x.writeCompactNumAttr("Size", obj.Size)
		if obj.HScale != 0 && obj.HScale != 1 {
			x.writeNumAttr("HScale", obj.HScale)
		}
		if obj.WeightSet && obj.Weight == 0 {
			x.writeAttrRaw("Weight", "0")
		} else if obj.Weight != 0 {
			x.writeIntAttr("Weight", obj.Weight)
		}
		if obj.ReadDirection != 0 {
			x.writeIntAttr("ReadDirection", obj.ReadDirection)
		}
		if obj.CharDirection != 0 {
			x.writeIntAttr("CharDirection", obj.CharDirection)
		}
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		if obj.Italic {
			x.writeAttrRaw("Italic", "true")
		} else if obj.ItalicSet {
			x.writeAttrRaw("Italic", "false")
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeFlagDefaultAttr("Stroke", obj.Stroke, false)
		x.writeFlagDefaultAttr("Fill", obj.Fill, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("DrawParam", obj.DrawParam)
			refAttrs.add("Font", obj.Font)
		}
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
		actions = obj.Actions
	case "PathObject", "Path":
		obj := object.PathObject
		if object.Type == "PathObject" {
			x.writeAttrEscaped("ID", obj.ID)
			if x.references != nil {
				refAttrs.add("ID", obj.ID)
			}
		}
		x.writeAttrEscaped("Name", obj.Name)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		x.writeAttrEscaped("Rule", obj.Rule)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		if object.Type == "PathObject" {
			x.writeFlagDefaultAttr("Stroke", obj.Stroke, true)
			x.writeFlagDefaultAttr("Fill", obj.Fill, false)
		} else {
			x.writeFlagAttr("Stroke", obj.Stroke)
			x.writeFlagAttr("Fill", obj.Fill)
		}
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
		actions = obj.Actions
	case "ImageObject":
		obj := object.ImageObject
		x.writeAttrEscaped("ID", obj.ID)
		x.writeAttrEscaped("Name", obj.Name)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, false)
		x.writeAttrEscaped("ResourceID", obj.ResourceID)
		x.writeAttrEscaped("ImageMask", obj.ImageMask)
		x.writeAttrEscaped("Substitution", obj.Substitution)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("ID", obj.ID)
			refAttrs.add("ResourceID", obj.ResourceID)
			refAttrs.add("ImageMask", obj.ImageMask)
			refAttrs.add("Substitution", obj.Substitution)
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		actions = obj.Actions
	case "CompositeObject":
		obj := object.CompositeObject
		x.writeAttrEscaped("ID", obj.ID)
		x.writeAttrEscaped("Name", obj.Name)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		x.writeAttrEscaped("ResourceID", obj.ResourceID)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("ID", obj.ID)
			refAttrs.add("ResourceID", obj.ResourceID)
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		actions = obj.Actions
	}
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.attrs = refAttrs
		x.referenceStart(tagName, refAttrs)
	}
	x.actions(actions)
	if object.Type == "ImageObject" {
		ctm := object.ImageObject.CTM
		if ctm == "" && object.ImageObject.Clips.usesObjectMatrix() {
			box, _ := ParseBox(object.ImageObject.Boundary)
			ctm = (Matrix{a: box.W, d: box.H}).String()
		}
		x.clips(object.ImageObject.Clips, ctm)
		x.border(object.ImageObject.Border)
	} else if object.Type == "CompositeObject" {
		x.clips(object.CompositeObject.Clips, object.CompositeObject.CTM)
	} else if object.Type == "PathObject" || object.Type == "Path" {
		if object.Type == "PathObject" {
			x.clips(object.PathObject.Clips, object.PathObject.CTM)
		}
		x.color("StrokeColor", stroke)
		x.color("FillColor", fill)
		x.text("AbbreviatedData", object.PathObject.AbbreviatedData)
	} else if object.Type == "TextObject" || object.Type == "Text" {
		if object.Type == "TextObject" {
			x.clips(object.TextObject.Clips, object.TextObject.CTM)
		}
		x.color("FillColor", fill)
		x.color("StrokeColor", stroke)
		transforms := object.TextObject.CGTransform
		preserveLayoutText := object.TextObject.layout != nil
		if len(transforms) == 0 {
			for _, code := range object.TextObject.TextCode {
				if x.err != nil {
					return
				}
				x.writeTextCodeDirect(code, preserveLayoutText)
			}
		} else {
			if len(transforms) > 1 {
				sorted := true
				for i := 1; i < len(transforms); i++ {
					if transforms[i].CodePosition < transforms[i-1].CodePosition {
						sorted = false
						break
					}
				}
				if !sorted {
					transforms = slices.Clone(transforms)
					slices.SortStableFunc(transforms, func(a, b CGTransform) int {
						return cmp.Compare(a.CodePosition, b.CodePosition)
					})
				}
			}
			offset, index := 0, 0
			for _, code := range object.TextObject.TextCode {
				if x.err != nil {
					return
				}
				end := offset + textCodeRuneCount(code.Value)
				for index < len(transforms) && transforms[index].CodePosition < offset {
					index++
				}
				for index < len(transforms) && transforms[index].CodePosition < end {
					if x.err != nil {
						return
					}
					transform := transforms[index]
					codeCount := transform.CodeCount
					if codeCount <= 0 {
						codeCount = 1
					}
					if maxCount := end - transform.CodePosition; maxCount > 0 && codeCount > maxCount {
						codeCount = maxCount
					}
					glyphCount := transform.GlyphCount
					if glyphCount <= 0 {
						if fields := len(strings.Fields(transform.Glyphs)); fields > 0 {
							glyphCount = fields
						} else {
							glyphCount = 1
						}
					}
					x.buf.WriteString("<ofd:CGTransform")
					x.writeIntAttr("CodePosition", transform.CodePosition-offset)
					x.writeIntAttr("CodeCount", codeCount)
					x.writeIntAttr("GlyphCount", glyphCount)
					x.buf.WriteByte('>')
					x.flushIfNeeded()
					if x.references != nil {
						x.referenceStart("CGTransform", nil)
					}
					glyphs := transform.Glyphs
					if x.glyphRemaps != nil {
						if remap := x.glyphRemaps[editorResourceID(object.TextObject.Font)]; len(remap) > 0 {
							glyphs = remapCGTransformGlyphs(glyphs, remap)
						}
					}
					x.text("Glyphs", glyphs)
					x.end("CGTransform")
					index++
				}
				x.writeTextCodeDirect(code, preserveLayoutText)
				offset = end
			}
		}
	}
	x.end(tagName)
}

// writeTextCodeDirect 零分配直写TextCode标签及其定位属性与文本内容
// 入参: code 文本编码项, preserveLayoutText 是否保留原始排版定位属性
func (x *ofdXML) writeTextCodeDirect(code TextCode, preserveLayoutText bool) {
	if !x.checkContext() {
		return
	}
	value := textCodeXMLValue(code.Value)
	x.buf.WriteString("<ofd:TextCode")
	if preserveLayoutText {
		x.writeAttrEscaped("X", code.X)
		x.writeAttrEscaped("Y", code.Y)
		x.writeAttrEscaped("DeltaX", code.DeltaX)
		x.writeAttrEscaped("DeltaY", code.DeltaY)
	} else {
		x.writeCompactListAttr("X", code.X)
		x.writeCompactListAttr("Y", code.Y)
		x.writeCompactDeltaAttr("DeltaX", code.DeltaX)
		x.writeCompactDeltaAttr("DeltaY", code.DeltaY)
	}
	x.buf.WriteByte('>')
	x.writeEscapedTextCode(value)
	x.buf.WriteString("</ofd:TextCode>")
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceTextCode(nil, value)
	}
}

// clips 写出标准裁剪，将旧式随动裁剪折算为区域变换
// 入参: clips 裁剪集合，nil不输出节点, ctm 对象变换矩阵
func (x *ofdXML) clips(clips *Clips, ctm string) {
	if clips == nil || !x.checkContext() {
		return
	}
	matrix := IdentityMatrix()
	if clips.usesObjectMatrix() {
		matrix = NewMatrix(ctm)
	}
	x.start("Clips", nil)
	for _, clip := range clips.Clip {
		if x.err != nil {
			return
		}
		x.start("Clip", nil)
		for _, area := range clip.Area {
			if x.err != nil {
				return
			}
			var attrs ofdAttrs
			if clips.usesObjectMatrix() {
				area.CTM = matrix.Multiply(NewMatrix(area.CTM)).String()
			}
			attrs.add("CTM", area.CTM)
			attrs.add("DrawParam", area.DrawParam)
			for i := range area.Path {
				if x.err != nil {
					return
				}
				x.start("Area", attrs)
				x.object(GraphicObject{Type: "Path", PathObject: &area.Path[i]}, false)
				x.end("Area")
			}
			for i := range area.Text {
				if x.err != nil {
					return
				}
				x.start("Area", attrs)
				x.object(GraphicObject{Type: "Text", TextObject: &area.Text[i]}, false)
				x.end("Area")
			}
		}
		x.end("Clip")
	}
	x.end("Clips")
}

// color 写出纯色、渐变和图案，保留颜色空间与透明度
// 入参: name 节点名, color 颜色
func (x *ofdXML) color(name string, color *FillColor) {
	if color == nil || !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	x.writeAttrEscaped("Value", color.Value)
	x.writeAttrEscaped("ColorSpace", color.ColorSpace)
	if color.Index != nil {
		x.writeIntAttr("Index", *color.Index)
	}
	x.writeAlphaDefaultAttr(color.Alpha)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		var attrBuf [1]xml.Attr
		attrs := ofdAttrs(attrBuf[:0])
		attrs.add("ColorSpace", color.ColorSpace)
		x.referenceStart(name, attrs)
	}
	if color.AxialShd != nil {
		shading := color.AxialShd
		x.shading("AxialShd", shadingAttrs(shading.MapType, shading.MapUnit, shading.Extend, shading.StartPoint, shading.EndPoint), shading.Segment)
	}
	if color.RadialShd != nil {
		shading := color.RadialShd
		attrs := shadingAttrs(shading.MapType, shading.MapUnit, shading.Extend, shading.StartPoint, shading.EndPoint)
		attrs.add("StartRadius", ofdNumber(shading.StartRadius))
		attrs.add("EndRadius", ofdNumber(shading.EndRadius))
		attrs.number("Eccentricity", shading.Eccentricity)
		attrs.number("Angle", shading.Angle)
		x.shading("RadialShd", attrs, shading.Segment)
	}
	if color.Pattern != nil {
		x.pattern(color.Pattern)
	}
	if color.GouraudShd != nil {
		node := color.GouraudShd
		x.meshShading("GouraudShd", node.Extend, 0, node.Point, node.BackColor)
	}
	if color.LaGouraudShd != nil {
		node := color.LaGouraudShd
		x.meshShading("LaGouraudShd", node.Extend, node.VerticesPerRow, node.Point, node.BackColor)
	}
	x.end(name)
}

// meshShading 写出网格控制点，仅非格构渐变保存共享边标志
// 入参: name 元素名称, extend 延伸标志, columns 格构列数, points 控制点, back 背景颜色
func (x *ofdXML) meshShading(name string, extend, columns int, points []ShdPoint, back *ShdColor) {
	var attrs ofdAttrs
	if extend != 0 {
		attrs.add("Extend", strconv.Itoa(extend))
	}
	if columns != 0 {
		attrs.add("VerticesPerRow", strconv.Itoa(columns))
	}
	x.start(name, attrs)
	for _, point := range points {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		attrs.add("X", ofdNumber(point.X))
		attrs.add("Y", ofdNumber(point.Y))
		if columns == 0 && point.EdgeFlag != 0 {
			attrs.add("EdgeFlag", strconv.Itoa(point.EdgeFlag))
		}
		x.start("Point", attrs)
		x.element("Color", point.Color)
		x.end("Point")
	}
	if back != nil {
		x.element("BackColor", *back)
	}
	x.end(name)
}

// shading 写出渐变分段，保留未显式设置的位置
// 入参: name 渐变类型, attrs 属性, segments 色标
func (x *ofdXML) shading(name string, attrs ofdAttrs, segments []ShdSegment) {
	x.start(name, attrs)
	for _, segment := range segments {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		if !segment.positionMissing {
			attrs.add("Position", ofdNumber(segment.Position))
		}
		x.start("Segment", attrs)
		x.element("Color", segment.Color)
		x.end("Segment")
	}
	x.end(name)
}

// element 写出具有标准ofd前缀的叶子节点并同步记录资源引用
// 入参: name 元素名称, value 元素内容
func (x *ofdXML) element(name string, value any) {
	if !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	switch value := value.(type) {
	case ShdColor:
		attrs.add("Value", value.Value)
		attrs.add("ColorSpace", value.ColorSpace)
		if value.Index != nil {
			attrs.add("Index", strconv.Itoa(*value.Index))
		}
		attrs.alphaDefault(value.Alpha)
	case *Dest:
		var err error
		attrs, err = value.attributes()
		if err != nil {
			x.err = err
			return
		}
	case *GotoBookmark:
		attrs = ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: value.Name}}
	case *URI:
		attrs = ofdAttrs{{Name: xml.Name{Local: "URI"}, Value: value.URI}}
		attrs.add("Base", value.Base)
		attrs.add("Target", value.Target)
	case *GotoA:
		attrs = ofdAttrs{{Name: xml.Name{Local: "AttachID"}, Value: value.AttachID}}
		attrs.flag("NewWindow", value.NewWindow)
	case *Sound:
		attrs = ofdAttrs{{Name: xml.Name{Local: "ResourceID"}, Value: value.ResourceID}}
		if value.Volume != nil {
			attrs.add("Volume", strconv.Itoa(*value.Volume))
		}
		if value.Repeat {
			attrs.add("Repeat", "true")
		}
		if value.Synchronous {
			attrs.add("Synchronous", "true")
		}
	case *Movie:
		attrs = ofdAttrs{{Name: xml.Name{Local: "ResourceID"}, Value: value.ResourceID}}
		attrs.add("Operator", value.Operator)
	default:
		x.err = fmt.Errorf("unsupported OFD XML element %s (%T)", name, value)
		return
	}
	x.start(name, attrs)
	x.end(name)
}

// border 写出图片边框及其绘制颜色
// 入参: border 边框，nil不输出节点
func (x *ofdXML) border(border *ImageBorder) {
	if border == nil || !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	if border.LineWidth != nil {
		attrs.add("LineWidth", ofdNumber(*border.LineWidth))
	}
	attrs.number("HorizonalCornerRadius", border.HorizonalCornerRadius)
	attrs.number("VerticalCornerRadius", border.VerticalCornerRadius)
	attrs.number("DashOffset", border.DashOffset)
	attrs.add("DashPattern", border.DashPattern)
	x.start("Border", attrs)
	x.color("BorderColor", (*FillColor)(border.BorderColor))
	x.end("Border")
}

// pattern 写出图案单元，保留对象绘制顺序
// 入参: pattern 图案
func (x *ofdXML) pattern(pattern *Pattern) {
	if !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	attrs.number("Width", pattern.Width)
	attrs.number("Height", pattern.Height)
	attrs.number("XStep", pattern.XStep)
	attrs.number("YStep", pattern.YStep)
	attrs.add("ReflectMethod", pattern.ReflectMethod)
	attrs.add("RelativeTo", pattern.RelativeTo)
	attrs.add("CTM", pattern.CTM)
	x.start("Pattern", attrs)
	var content ofdAttrs
	content.add("Thumbnail", pattern.CellContent.Thumbnail)
	x.start("CellContent", content)
	if len(pattern.CellContent.Objects) != 0 {
		x.graphicObjects(pattern.CellContent.Objects, pattern.CellContent.PageBlock)
	} else {
		for i := range pattern.CellContent.TextObject {
			x.object(GraphicObject{Type: "TextObject", TextObject: &pattern.CellContent.TextObject[i]}, false)
		}
		for i := range pattern.CellContent.PathObject {
			x.object(GraphicObject{Type: "PathObject", PathObject: &pattern.CellContent.PathObject[i]}, false)
		}
		for i := range pattern.CellContent.ImageObject {
			x.object(GraphicObject{Type: "ImageObject", ImageObject: &pattern.CellContent.ImageObject[i]}, false)
		}
		for i := range pattern.CellContent.CompositeObject {
			x.object(GraphicObject{Type: "CompositeObject", CompositeObject: &pattern.CellContent.CompositeObject[i]}, false)
		}
		x.graphicObjects(nil, pattern.CellContent.PageBlock)
	}
	x.end("CellContent")
	x.end("Pattern")
}

// actions 写出对象动作及精确点击区域，不检查链接可达性
// 入参: actions 动作列表
func (x *ofdXML) actions(actions []Action) {
	if len(actions) == 0 || !x.checkContext() {
		return
	}
	x.start("Actions", nil)
	for _, action := range actions {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		attrs.add("Event", action.Event)
		x.start("Action", attrs)
		if action.Region != nil {
			x.start("Region", nil)
			for _, area := range action.Region.Area {
				if x.err != nil {
					return
				}
				x.start("Area", ofdAttrs{{Name: xml.Name{Local: "Start"}, Value: area.Start}})
				for _, command := range area.Command {
					if x.err != nil {
						return
					}
					if !validRegionCommandType(command.Type) {
						x.err = fmt.Errorf("invalid region command type: %q", command.Type)
						return
					}
					var attrs ofdAttrs
					if command.Type == "Arc" && command.EllipseSize == "" {
						attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "EllipseSize"}})
					}
					for _, pair := range [][2]string{{"Point1", command.Point1}, {"Point2", command.Point2}, {"Point3", command.Point3}, {"EllipseSize", command.EllipseSize}, {"RotationAngle", command.RotationAngle}, {"LargeArc", command.LargeArc}, {"SweepDirection", command.SweepDirection}, {"EndPoint", command.EndPoint}} {
						attrs.add(pair[0], pair[1])
					}
					x.start(command.Type, attrs)
					x.end(command.Type)
				}
				x.end("Area")
			}
			x.end("Region")
		}
		if action.Goto != nil {
			x.start("Goto", nil)
			if dest := action.Goto.Dest; dest != nil {
				x.element("Dest", dest)
			}
			if action.Goto.Bookmark != nil {
				x.element("Bookmark", action.Goto.Bookmark)
			}
			x.end("Goto")
		}
		if action.URI != nil {
			x.element("URI", action.URI)
		}
		if action.GotoA != nil {
			x.element("GotoA", action.GotoA)
		}
		if action.Sound != nil {
			x.element("Sound", action.Sound)
		}
		if action.Movie != nil {
			x.element("Movie", action.Movie)
		}
		x.end("Action")
	}
	x.end("Actions")
}

// add 添加非空属性
// 入参: name 属性名, value 属性值
func (a *ofdAttrs) add(name, value string) {
	if value != "" {
		*a = append(*a, xml.Attr{Name: xml.Name{Local: name}, Value: value})
	}
}

// number 添加非零数值属性
// 入参: name 属性名, value 数值
func (a *ofdAttrs) number(name string, value float64) {
	if value != 0 {
		a.add(name, ofdNumber(value))
	}
}

// flag 添加显式布尔属性
// 入参: name 属性名, value 布尔值
func (a *ofdAttrs) flag(name string, value *bool) {
	if value != nil {
		a.add(name, strconv.FormatBool(*value))
	}
}

// alphaDefault 省略等于规范默认值255的不透明度属性
// 入参: value 透明度
func (a *ofdAttrs) alphaDefault(value *int) {
	if value != nil && *value != 255 {
		a.add("Alpha", strconv.Itoa(*value))
	}
}

// mediaFileUsed 判断新增媒体底层文件是否被已引用的共享媒体副本指向
// 入参: images 当前使用的多媒体资源列表
// 返回: bool 是否需要写出该底层媒体文件
func (r editorResource) mediaFileUsed(images []editorResource) bool {
	if r.image == nil || r.name == "" || len(r.data) == 0 {
		return false
	}
	target := cleanPackagePath(r.name)
	if target == "" || target == "." {
		return false
	}
	return slices.ContainsFunc(images, func(item editorResource) bool {
		return item.image != nil && item.image.MediaFile != "" && cleanPackagePath(item.image.MediaFile) == target
	})
}
