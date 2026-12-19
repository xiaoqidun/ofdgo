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
	"math"
	"net/http"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/xiaoqidun/ofdgo/assets/webui"
	"github.com/xiaoqidun/ofdgo/assets/webui/wasm"
	"github.com/xiaoqidun/ofdgo/internal/build"
)

// largeAssetSize 大资产阈值
const largeAssetSize = 2 << 20

// assetTypes 扩展名媒体类型与压缩标志
var assetTypes = map[string]struct {
	contentType  string
	compressible bool
}{
	".wasm": {"application/wasm", true},
	".html": {"text/html; charset=utf-8", true},
	".css":  {"text/css; charset=utf-8", true},
	".js":   {"text/javascript; charset=utf-8", true},
	".json": {"application/json; charset=utf-8", true},
	".svg":  {"image/svg+xml", true},
	".png":  {"image/png", false},
	".ico":  {"image/x-icon", false},
}

// assetServer WebUI静态资产服务
type assetServer struct {
	loadOnce   sync.Once
	checksum   string
	etagPrefix string
	assets     map[string]*staticAsset
}

// staticAsset 静态资产与压缩缓存
type staticAsset struct {
	contentType  string
	raw          []byte
	compressible bool
	brOnce       sync.Once
	brData       atomic.Pointer[[]byte]
	gzOnce       sync.Once
	gzData       atomic.Pointer[[]byte]
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "listen address")
	flag.Parse()
	server := &http.Server{
		Addr:              *listen,
		Handler:           newAssetServer(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// newAssetServer 创建WebUI资产服务
// 返回: *assetServer 资产服务实例
func newAssetServer() *assetServer {
	server := &assetServer{}
	go server.precompress()
	return server
}

// parseAcceptEncoding 解析br与gzip支持
// 入参: header Accept-Encoding头
// 返回: br 支持br, gz 支持gzip
func parseAcceptEncoding(header string) (br, gz bool) {
	for part := range strings.SplitSeq(header, ",") {
		token, params, _ := strings.Cut(part, ";")
		token = strings.ToLower(strings.TrimSpace(token))
		if token != "br" && token != "gzip" {
			continue
		}
		if _, val, ok := strings.Cut(strings.ToLower(params), "q="); ok {
			val, _, _ = strings.Cut(val, ";")
			if q, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err != nil || math.IsNaN(q) || q <= 0 {
				continue
			}
		}
		if token == "br" {
			br = true
		} else {
			gz = true
		}
	}
	return br, gz
}

// ServeHTTP 处理静态资产请求
// 入参: w 响应写入器, r HTTP请求
func (s *assetServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	s.load()
	asset := s.assets[name]
	if asset == nil {
		http.NotFound(w, r)
		return
	}
	var encoding string
	if asset.compressible {
		br, gz := parseAcceptEncoding(r.Header.Get("Accept-Encoding"))
		if len(asset.raw) >= largeAssetSize {
			if br && asset.brData.Load() != nil {
				encoding = "br"
			} else if gz && (asset.gzData.Load() != nil || r.Method != http.MethodHead) {
				encoding = "gzip"
			}
		} else if br {
			encoding = "br"
		} else if gz {
			encoding = "gzip"
		}
	}
	etag := `"` + s.etagPrefix + `"`
	if encoding != "" {
		etag = `"` + s.etagPrefix + `-` + encoding + `"`
	}
	header := w.Header()
	header.Set("Cache-Control", "no-cache")
	header.Set("ETag", etag)
	header.Set("X-OFDGo-Checksum", s.checksum)
	header.Set("X-OFDGo-Build-Version", build.Version)
	header.Set("Content-Type", asset.contentType)
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Cross-Origin-Embedder-Policy", "require-corp")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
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
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	payload := asset.compress(encoding)
	header.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}

// load 初始化资产索引与校验值
func (s *assetServer) load() {
	s.loadOnce.Do(func() {
		total := sha256.New()
		assets := make(map[string]*staticAsset, 24)
		for _, resources := range []embed.FS{webuiassets.FS, wasmassets.FS} {
			entries, _ := resources.ReadDir(".")
			for _, entry := range entries {
				name := entry.Name()
				data, _ := resources.ReadFile(name)
				_, _ = total.Write(data)
				meta := assetTypes[strings.ToLower(path.Ext(name))]
				assets[name] = &staticAsset{
					contentType:  meta.contentType,
					raw:          data,
					compressible: meta.compressible,
				}
			}
		}
		s.checksum = hex.EncodeToString(total.Sum(nil))
		s.etagPrefix = s.checksum[:32]
		if sw := assets["ofdgo_work.js"]; sw != nil {
			sw.raw = append([]byte("const BUNDLE_CHECKSUM = "+strconv.Quote(s.checksum)+";\n"), sw.raw...)
		}
		s.assets = assets
	})
}

// precompress 后台并行预压缩小资产并随后预压缩大资产Brotli缓存
func (s *assetServer) precompress() {
	s.load()
	var small []*staticAsset
	var large []*staticAsset
	for _, asset := range s.assets {
		if !asset.compressible {
			continue
		}
		if len(asset.raw) >= largeAssetSize {
			large = append(large, asset)
			continue
		}
		small = append(small, asset)
	}
	if len(small) > 0 {
		workers := min(len(small), max(1, runtime.GOMAXPROCS(0)))
		jobs := make(chan *staticAsset, len(small))
		for _, asset := range small {
			jobs <- asset
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for asset := range jobs {
					asset.compress("br")
				}
			}()
		}
		wg.Wait()
	}
	for _, asset := range large {
		asset.compress("br")
	}
}

// compress 生成并缓存压缩数据
// 入参: encoding 压缩编码
// 返回: []byte 响应字节
func (a *staticAsset) compress(encoding string) []byte {
	switch encoding {
	case "br":
		a.brOnce.Do(func() {
			level := 6
			if len(a.raw) >= largeAssetSize {
				level = 4
			}
			var buf bytes.Buffer
			buf.Grow(len(a.raw) / 3)
			writer := brotli.NewWriterLevel(&buf, level)
			_, _ = writer.Write(a.raw)
			_ = writer.Close()
			data := buf.Bytes()
			a.brData.Store(&data)
		})
		return *a.brData.Load()
	case "gzip":
		a.gzOnce.Do(func() {
			var buf bytes.Buffer
			buf.Grow(len(a.raw) / 3)
			writer, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
			_, _ = writer.Write(a.raw)
			_ = writer.Close()
			data := buf.Bytes()
			a.gzData.Store(&data)
		})
		return *a.gzData.Load()
	default:
		return a.raw
	}
}
