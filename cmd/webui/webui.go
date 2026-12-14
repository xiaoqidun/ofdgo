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
	etagBase string
	assets   map[string]*staticAsset
}

// staticAsset 保存单个静态资产内容与压缩缓存
type staticAsset struct {
	contentType  string
	raw          []byte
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
	cleaned := path.Clean("/" + r.URL.Path)
	if cleaned != "/" && strings.HasSuffix(r.URL.Path, "/") {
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
	encoding := ""
	if asset.compressible {
		encoding = selectEncoding(r.Header.Get("Accept-Encoding"))
	}
	etag := `"` + s.etagBase + `"`
	if encoding != "" {
		etag = `"` + s.etagBase + `-` + encoding + `"`
	}
	header := w.Header()
	header.Set("Cache-Control", "no-cache")
	header.Set("ETag", etag)
	header.Set("X-OFDGo-Checksum", s.checksum)
	header.Set("X-OFDGo-Build-Version", build.Version)
	header.Set("Content-Type", asset.contentType)
	if asset.compressible {
		header.Set("Vary", "Accept-Encoding")
	}
	for item := range strings.SplitSeq(r.Header.Get("If-None-Match"), ",") {
		item = strings.TrimSpace(item)
		if item == "*" || strings.TrimPrefix(item, "W/") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	payload := asset.encode(encoding)
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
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
				_, _ = total.Write(data)
				meta := staticTypes[strings.ToLower(path.Ext(name))]
				assets[name] = &staticAsset{
					contentType:  meta.contentType,
					raw:          data,
					compressible: meta.compressible,
				}
			}
		}
		s.checksum = hex.EncodeToString(total.Sum(nil))
		s.etagBase = s.checksum[:32]
		if sw := assets["ofdgo_work.js"]; sw != nil {
			sw.raw = append([]byte("const BUNDLE_CHECKSUM = "+strconv.Quote(s.checksum)+";\n"), sw.raw...)
		}
		s.assets = assets
	})
}

// encode 按协商编码生成并缓存压缩数据
// 入参: encoding 协商编码
// 返回: []byte 响应字节
func (a *staticAsset) encode(encoding string) []byte {
	switch encoding {
	case "br":
		a.brOnce.Do(func() {
			level := 6
			if len(a.raw) >= 4<<20 {
				level = 4
			}
			var buf bytes.Buffer
			writer := brotli.NewWriterLevel(&buf, level)
			_, _ = writer.Write(a.raw)
			_ = writer.Close()
			a.brData = buf.Bytes()
		})
		return a.brData
	case "gzip":
		a.gzOnce.Do(func() {
			var buf bytes.Buffer
			writer, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
			_, _ = writer.Write(a.raw)
			_ = writer.Close()
			a.gzData = buf.Bytes()
		})
		return a.gzData
	default:
		return a.raw
	}
}

// selectEncoding 根据Accept-Encoding选择最优压缩编码
// 入参: header Accept-Encoding请求头
// 返回: string 压缩编码名称
func selectEncoding(header string) string {
	var hasBr, hasGz bool
	for part := range strings.SplitSeq(header, ",") {
		token, params, _ := strings.Cut(part, ";")
		token = strings.ToLower(strings.TrimSpace(token))
		if token != "br" && token != "gzip" {
			continue
		}
		if _, val, ok := strings.Cut(strings.ToLower(params), "q="); ok {
			val, _, _ = strings.Cut(val, ";")
			if q, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err != nil || q <= 0 {
				continue
			}
		}
		if token == "br" {
			hasBr = true
		} else {
			hasGz = true
		}
	}
	if hasBr {
		return "br"
	}
	if hasGz {
		return "gzip"
	}
	return ""
}
