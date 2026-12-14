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

//go:build !js || !wasm

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/xiaoqidun/ofdgo/assets/webui"
	"github.com/xiaoqidun/ofdgo/assets/webui/wasm"
	"github.com/xiaoqidun/ofdgo/internal/build"
)

// staticTypes 定义静态资产扩展名对应的媒体类型与压缩标志
var staticTypes = map[string]struct {
	contentType  string
	compressible bool
}{
	".wasm": {"application/wasm", true},
	".js":   {"text/javascript; charset=utf-8", true},
	".css":  {"text/css; charset=utf-8", true},
	".html": {"text/html; charset=utf-8", true},
	".json": {"application/json; charset=utf-8", true},
	".svg":  {"image/svg+xml", true},
	".ico":  {"image/x-icon", false},
	".png":  {"image/png", false},
}

// assetServer 管理WebUI静态资产索引与HTTP服务
type assetServer struct {
	once     sync.Once
	checksum string
	assets   map[string]*staticAsset
}

// staticAsset 保存单个静态资产内容与压缩缓存
type staticAsset struct {
	contentType  string
	raw          []byte
	hash         string
	compressible bool
	brOnce       sync.Once
	brData       []byte
	gzOnce       sync.Once
	gzData       []byte
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "listen address")
	flag.Parse()
	server := &http.Server{
		Addr:              *listen,
		Handler:           serveWebUI(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// serveWebUI 创建WebUI静态文件处理器
// 返回: http.Handler HTTP处理器
func serveWebUI() http.Handler {
	server := &assetServer{}
	go server.ready()
	return http.HandlerFunc(server.serveHTTP)
}

// serveHTTP 处理WebUI静态资产请求
// 入参: w 响应写入器, r HTTP请求
func (s *assetServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	rawPath := r.URL.Path
	cleaned := path.Clean("/" + rawPath)
	if strings.Contains(rawPath, "\\") || (cleaned != "/" && strings.HasSuffix(rawPath, "/")) {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(cleaned, "/")
	if name == "" {
		name = "index.html"
	}
	s.ready()
	asset := s.assets[name]
	if asset == nil {
		http.NotFound(w, r)
		return
	}
	header := w.Header()
	header.Set("X-OFDGo-Checksum", s.checksum)
	header.Set("X-OFDGo-Build-Version", build.Version)
	header.Set("Content-Type", asset.contentType)
	if asset.compressible {
		header.Set("Vary", "Accept-Encoding")
	}
	release := build.DisplayVersion() != "develop"
	if release {
		header.Set("Cache-Control", "no-cache")
	} else {
		header.Set("Cache-Control", "no-store")
	}
	if r.Header.Get("Range") != "" {
		if release {
			header.Set("ETag", `"`+asset.hash+`"`)
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(asset.raw))
		return
	}
	encoding := ""
	if asset.compressible {
		encoding = selectEncoding(r.Header.Get("Accept-Encoding"))
	}
	if release {
		etag := `"` + asset.hash + `"`
		if encoding != "" {
			etag = `"` + asset.hash + `-` + encoding + `"`
		}
		header.Set("ETag", etag)
		for item := range strings.SplitSeq(r.Header.Get("If-None-Match"), ",") {
			item = strings.TrimSpace(item)
			if item == "*" || strings.TrimPrefix(item, "W/") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	payload, actualEncoding := asset.encode(encoding)
	if release && actualEncoding != encoding {
		header.Set("ETag", `"`+asset.hash+`"`)
	}
	if actualEncoding != "" {
		header.Set("Content-Encoding", actualEncoding)
	} else {
		header.Set("Accept-Ranges", "bytes")
	}
	header.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}

// ready 初始化嵌入静态资产索引与SHA-256校验值
func (s *assetServer) ready() {
	s.once.Do(func() {
		total := sha256.New()
		assets := make(map[string]*staticAsset, 24)
		for _, resources := range []embed.FS{webuiassets.FS, wasmassets.FS} {
			entries, _ := resources.ReadDir(".")
			for _, entry := range entries {
				name := entry.Name()
				data, _ := resources.ReadFile(name)
				sum := sha256.Sum256(data)
				_, _ = total.Write(data)
				meta, ok := staticTypes[strings.ToLower(path.Ext(name))]
				if !ok {
					meta.contentType = http.DetectContentType(data)
				}
				assets[name] = &staticAsset{
					contentType:  meta.contentType,
					raw:          data,
					hash:         hex.EncodeToString(sum[:16]),
					compressible: meta.compressible,
				}
			}
		}
		s.checksum = hex.EncodeToString(total.Sum(nil))
		if sw := assets["ofdgo_work.js"]; sw != nil {
			data := append([]byte("const BUNDLE_CHECKSUM = "+strconv.Quote(s.checksum)+";\n"), sw.raw...)
			sum := sha256.Sum256(data)
			sw.raw = data
			sw.hash = hex.EncodeToString(sum[:16])
		}
		s.assets = assets
	})
}

// encode 按协商编码生成并缓存压缩数据
// 入参: encoding 协商编码
// 返回: []byte 响应字节, string 实际编码名称
func (a *staticAsset) encode(encoding string) ([]byte, string) {
	var once *sync.Once
	var dst *[]byte
	switch encoding {
	case "br":
		once, dst = &a.brOnce, &a.brData
	case "gzip":
		once, dst = &a.gzOnce, &a.gzData
	default:
		return a.raw, ""
	}
	once.Do(func() {
		var buf bytes.Buffer
		var writer io.WriteCloser
		if encoding == "br" {
			level := 6
			if len(a.raw) >= 4<<20 {
				level = 4
			}
			writer = brotli.NewWriterLevel(&buf, level)
		} else {
			writer, _ = gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		}
		_, err := writer.Write(a.raw)
		if closeErr := writer.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			*dst = buf.Bytes()
		}
	})
	if len(*dst) > 0 {
		return *dst, encoding
	}
	return a.raw, ""
}

// selectEncoding 根据Accept-Encoding选择最优压缩编码
// 入参: header Accept-Encoding请求头
// 返回: string 压缩编码名称
func selectEncoding(header string) string {
	brQ, gzQ := -1.0, -1.0
	for part := range strings.SplitSeq(header, ",") {
		token, params, _ := strings.Cut(part, ";")
		token = strings.ToLower(strings.TrimSpace(token))
		if token != "br" && token != "gzip" {
			continue
		}
		q := 1.0
		for param := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(param, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					q = parsed
				} else {
					q = 0
				}
			}
		}
		if token == "br" {
			brQ = q
		} else {
			gzQ = q
		}
	}
	if brQ > 0 && brQ >= gzQ {
		return "br"
	}
	if gzQ > 0 {
		return "gzip"
	}
	return ""
}
