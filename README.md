# OFDGo [![PkgGoDev](https://pkg.go.dev/badge/github.com/xiaoqidun/ofdgo)](https://pkg.go.dev/github.com/xiaoqidun/ofdgo)
首个原生、全平台、纯 Go 语言高性能 OFD 引擎

# 实施标准
- 文档标准：GB/T 33190、ISO 32000、XPS 1.0、ECMA-388、ECMA-376、ISO/IEC 29500
- 文档格式：OFD（.ofd）、[PDF](https://github.com/xiaoqidun/pdfgo)（.pdf）、[XPS](https://github.com/xiaoqidun/xpsgo)（.xps、.oxps）、[OOXML](https://github.com/xiaoqidun/ooxgo)（.docx、.xlsx、.pptx）
- 矢量格式：[SVG 1.1、SVG 2](https://github.com/xiaoqidun/gfxgo) 静态图形（.svg）
- 三维格式：U3D（ECMA-363）
- 条码格式：Code 128、EAN-13、QR Code、PDF417
- 图像格式：PNG、JPEG、GIF、WebP、BMP、TIFF、[JBIG2](https://github.com/xiaoqidun/jbig2)、[JPEG 2000](https://github.com/xiaoqidun/j2kgo)、[JPEG XL](https://github.com/xiaoqidun/jxlgo)、[JPEG XR](https://github.com/xiaoqidun/jxrgo)（.wdp、.jxr）
- 色彩空间：Gray、RGB、CMYK（ICC Profile）
- 字体格式：TrueType（.ttf、.ttc）、CFF1、CFF2（.otf）、Type 1、WOFF
- 字体排版：OpenType（GDEF、GSUB、GPOS）、Unicode Bidi（UAX #9）
- 网页标准：HTML5、CSS3（@page、@font-face、@keyframes）
- 加密标准：GM/T 0099（SM4-CBC 口令与 SM2 证书加解密）
- 数字签名：GB/T 35275、RFC 5652 CMS 签名验签（SM2、RSA、ECDSA）
- 电子签章：GM/T 0031（SES v1、v2 验签）、GB/T 38540（SES v4 签章验签）
- 信任校验：X.509 证书链、RFC 5280 CRL、RFC 6960 OCSP、RFC 3161 时间戳
- 发票标准：财政部电子凭证会计数据标准（XBRL 实例）、电子发票 XML
- 打印协议：IPP 1.1、IPP 2.0（RFC 8010、RFC 8011）
- 模型协议：Gemini Interactions、OpenAI Responses、Anthropic Messages

# 在线使用
[OFDGo WebUI](https://ofdgo.aite.me/)，将OFDGo编译为WASM提供服务

# 链接接入
```text
https://ofdgo.aite.me/#url=<URL编码后的文件地址>
```

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `url` | 是 | 文件地址，支持OFD、PDF、XPS、OXPS、DOCX、XLSX、PPTX |
| `name` | 否 | 文件名称，默认自动获取 |
| `page` | 否 | 物理页码，默认1，超过总页数取末页 |

参数用`&`连接，参数值需URL编码。跨域访问时，服务器头需包含：

```http
Access-Control-Allow-Origin: https://ofdgo.aite.me
```

公开资源可设为`*`；自建编辑器替换为对应源（协议、域名及端口）。

# 一键部署
```shell
docker run -d -p 80:80 ccr.ccs.tencentyun.com/xiaoqidun/ofdgo:latest
```

# 构建指南
```batch
set CGO_ENABLED=0

:: 1. 编译OFDGo WASM
set GOOS=js
set GOARCH=wasm
go build -o assets/webui/wasm/ofdgo.wasm -trimpath -ldflags "-s -w -buildid=" ./cmd/webui/wasm.go

:: 2. 编译OFDGo WebUI
set GOOS=windows
set GOARCH=amd64
go build -o ofdgo_webui.exe -trimpath -ldflags "-s -w -buildid=" ./cmd/webui/webui.go
```

# 原生桌面
基于 [GUIGo](https://github.com/xiaoqidun/guigo) 实现，运行前需参照其说明安装系统依赖

```batch
set CGO_ENABLED=0

:: 构建Linux arm64（aarch64）
set GOOS=linux
set GOARCH=arm64
go build -o ofdgo_linux_arm64 -trimpath -ldflags "-s -w -buildid=" ./cmd/webview

:: 构建Linux amd64（x64/x86_64）
set GOOS=linux
set GOARCH=amd64
go build -o ofdgo_linux_amd64 -trimpath -ldflags "-s -w -buildid=" ./cmd/webview

:: 构建Windows amd64（x64/x86_64）
set GOOS=windows
set GOARCH=amd64
go build -o ofdgo_windows_amd64.exe -trimpath -ldflags "-H windowsgui -s -w -buildid=" ./cmd/webview
```

# 虚拟打印
基于IPP协议实现，打印输出OFD，默认：`http://127.0.0.1:8631/ipp/print`

```batch
set CGO_ENABLED=0

:: 构建Linux arm64（aarch64）
set GOOS=linux
set GOARCH=arm64
go build -o printer_linux_arm64 -trimpath -ldflags "-s -w -buildid=" ./cmd/printer

:: 构建Linux amd64（x64/x86_64）
set GOOS=linux
set GOARCH=amd64
go build -o printer_linux_amd64 -trimpath -ldflags "-s -w -buildid=" ./cmd/printer

:: 构建Windows amd64（x64/x86_64）
set GOOS=windows
set GOARCH=amd64
go build -o printer_windows_amd64.exe -trimpath -ldflags "-s -w -buildid=" ./cmd/printer
```

```shell
./printer_linux_amd64 -listen 127.0.0.1:8631 -output ./output
```

# 安装引擎
```shell
go get -u github.com/xiaoqidun/ofdgo
```

# 创建文档
```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 创建文档
	editor := ofdgo.NewEditor()
	defer editor.Close()
	editor.Info.Title = "示例文档"
	page, err := editor.AddPage(210, 297)
	if err != nil {
		log.Fatal(err)
	}
	// 2. 添加文字
	fontData, err := os.ReadFile("font.ttf")
	if err != nil {
		log.Fatal(err)
	}
	fontID, err := editor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
	if err != nil {
		log.Fatal(err)
	}
	_, err = editor.AddText(page, ofdgo.Box{X: 20, Y: 20, W: 170, H: 15}, "你好，OFDGo！", fontID, 6)
	if err != nil {
		log.Fatal(err)
	}
	// 3. 保存文档
	output, err := ofdgo.NewFileOutput("test.ofd")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := editor.SaveAs(context.Background(), output, ofdgo.WriteOptions{}); err != nil {
		log.Fatal(err)
	}
}
```

# 编辑文档
```go
package main

import (
	"context"
	"log"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 打开文档
	input, err := ofdgo.OpenFile(context.Background(), "test.ofd", ofdgo.InputOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer input.Close()
	reader, err := ofdgo.NewReader(input)
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()
	// 2. 编辑标题
	editor, err := reader.Editor()
	if err != nil {
		log.Fatal(err)
	}
	defer editor.Close()
	editor.Info.Title = "编辑后的"
	// 3. 另存文档
	output, err := ofdgo.NewFileOutput("edited.ofd")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := editor.SaveAs(context.Background(), output, ofdgo.WriteOptions{}); err != nil {
		log.Fatal(err)
	}
}
```

# 转换文档
```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 打开文档
	input, err := ofdgo.OpenFile(context.Background(), "test.pdf", ofdgo.InputOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer input.Close()
	// 2. 创建文件
	ofdFile, err := os.Create("test.ofd")
	if err != nil {
		log.Fatal(err)
	}
	// 3. 转换文档
	report, err := ofdgo.Convert(context.Background(), input, ofdFile, ofdgo.ConvertOptions{OutputFormat: ofdgo.FormatOFD})
	if err != nil {
		log.Fatal(err)
	}
	if err := ofdFile.Close(); err != nil {
		log.Fatal(err)
	}
	// 4. 查看警告
	for _, warning := range report.Warnings {
		log.Printf("第%d页: %s", warning.Page, warning.Message)
	}
}
```

# 渲染文档
```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 打开OFD文件
	input, err := ofdgo.OpenFile(context.Background(), "test.ofd", ofdgo.InputOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer input.Close()
	reader, err := ofdgo.NewReader(input)
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()
	// 2. 创建PDF文件
	pdfFile, err := os.Create("test.pdf")
	if err != nil {
		log.Fatal(err)
	}
	// 3. 渲染PDF文件
	renderer := ofdgo.NewRenderer(reader)
	if err := renderer.RenderToMultiPagePDF(pdfFile); err != nil {
		log.Fatal(err)
	}
	if err := pdfFile.Close(); err != nil {
		log.Fatal(err)
	}
}
```

# 验证签名
```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 打开OFD文件
	input, err := ofdgo.OpenFile(context.Background(), "test.ofd", ofdgo.InputOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer input.Close()
	// 2. 信任的根证书
	trustCert, err := os.ReadFile("ca.crt")
	if err != nil {
		log.Fatal(err)
	}
	// 3. 验证OFD签名
	reports, err := ofdgo.VerifySignatures(input, ofdgo.WithSignatureTrustCert(trustCert))
	if err != nil {
		log.Fatal(err)
	}
	// 4. 判断验证结果
	if len(reports) == 0 {
		log.Println("文件未发现签名")
		return
	}
	valid := true
	for _, report := range reports {
		if report.TrustedValid() {
			log.Printf("签名%s验证通过", report.ID)
			continue
		}
		valid = false
		if report.Error == "" {
			log.Printf("签名%s验证失败", report.ID)
		} else {
			log.Printf("签名%s验证失败: %s", report.ID, report.Error)
		}
	}
	if !valid {
		os.Exit(1)
	}
}
```

# 提取发票
```go
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"

	"github.com/xiaoqidun/ofdgo"
)

func main() {
	// 1. 打开OFD文件
	input, err := ofdgo.OpenFile(context.Background(), "invoice.ofd", ofdgo.InputOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer input.Close()
	reader, err := ofdgo.NewReader(input)
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()
	// 2. 提取发票信息
	report, err := reader.Invoices()
	if err != nil {
		log.Fatal(err)
	}
	// 3. 输出提取结果
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		log.Fatal(err)
	}
}
```

# 授权协议
本项目基于 [Apache License 2.0](https://github.com/xiaoqidun/ofdgo/blob/main/LICENSE) 协议开源，版权与署名声明详见 [NOTICE](https://github.com/xiaoqidun/ofdgo/blob/main/NOTICE) 文件