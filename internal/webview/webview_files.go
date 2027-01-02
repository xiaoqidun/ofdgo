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

//go:build (windows && amd64) || (linux && !android && (amd64 || arm64))

package webview

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiaoqidun/guigo"
	"github.com/xiaoqidun/ofdgo"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
)

// 独占预留重名尝试上限、遗留临时目录清理阈值、专属目录标识及只读句柄池与流式写盘预算
const (
	maxReserveAttempts     = 10000
	staleTempDirAge        = 24 * time.Hour
	tempDirPrefix          = "ofdgo-webview-"
	tempDirLockName        = ".lock"
	readFilePoolMaxEntries = 24
	readFilePoolIdleTTL    = 20 * time.Second
	readFilePoolMaxAge     = 30 * time.Second
	dirStreamWriteBufBytes = 256 << 10
)

// fontFileInput 描述批量注册系统字体元数据的单条文件信息
type fontFileInput struct {
	path    string
	size    int64
	modTime int64
}

// fontFileMeta 保存按需读取系统字体的轻量路径元数据，避免启动即常驻大量文件授权条目
type fontFileMeta struct {
	path    string
	name    string
	size    int64
	modTime int64
}

// readPoolEntry 保存只读句柄LRU池中的单个打开文件节点及并发引用计数
type readPoolEntry struct {
	key      string
	path     string
	file     *os.File
	size     int64
	modTime  int64
	refs     int
	openedAt time.Time
	lastUsed time.Time
	evicted  bool
	prev     *readPoolEntry
	next     *readPoolEntry
}

// readFilePool 维护固定有界、带空闲TTL与写前同步逐出的只读文件句柄LRU缓存池
type readFilePool struct {
	mu         sync.Mutex
	maxEntries int
	idleTTL    time.Duration
	maxAge     time.Duration
	now        func() time.Time
	onOpenHook func()
	evictGen   uint64
	entries    map[string]*readPoolEntry
	head       *readPoolEntry
	tail       *readPoolEntry
	timer      *time.Timer
	closed     bool
}

// dirStreamWriter 基于已授权目录句柄提供线程安全、防覆盖、原子落盘的流式目录写入能力
type dirStreamWriter struct {
	store   *fileStore
	dirID   string
	dirPath string
	mu      sync.Mutex
	used    map[string]struct{}
}

// dirStreamFileWriter 封装单个流式目录输出文件的临时缓冲写入、原子重命名提交与失败回滚
type dirStreamFileWriter struct {
	store      *fileStore
	targetPath string
	tmpPath    string
	file       *os.File
	bw         *bufio.Writer
	perm       os.FileMode
	size       int64
	closed     bool
}

// fileEntry 保存窗口授权的文件或目录
type fileEntry struct {
	id         string
	parentID   string
	path       string
	pathKey    string
	name       string
	size       int64
	modTime    int64
	data       []byte
	file       *os.File
	stop       func() bool
	directory  bool
	owned      bool
	temporary  bool
	readOnly   bool
	saveTarget ofdgo.Output
	readers    int
	reused     bool
	removing   bool
	retired    bool
	dropHandle string
}

// fileHolder 维护单个原生引擎会话持有的文件引用与调用状态
type fileHolder struct {
	entries     map[string]*fileEntry
	mainToken   string
	detectToken string
	importToken string
	activeCalls int
	packing     int
	pack        *packFileSlot
}

// fileStore 管理窗口范围内的文件授权和临时数据
type fileStore struct {
	mu            sync.Mutex
	entries       map[string]*fileEntry
	fontFiles     map[string]fontFileMeta
	fontIDPrefix  string
	fontSeq       uint64
	pathIndex     map[string]string
	children      map[string]map[string]struct{}
	holders       map[string]*fileHolder
	writers       map[string]*fileWriter
	readPool      *readFilePool
	temporary     string
	lockFile      *os.File
	cleanupCancel context.CancelFunc
	cleanupDone   chan struct{}
	closed        bool
}

// fileWriter 在同目录临时文件中保存输出
type fileWriter struct {
	id      string
	entryID string
	path    string
	store   *fileStore
	output  ofdgo.WriteTransaction
}

// packFileSlot 在单次打包任务中按顺序复用单个打开的文件句柄
type packFileSlot struct {
	mu      sync.Mutex
	store   *fileStore
	id      string
	reader  io.ReaderAt
	release func() error
}

// packSlotReader 将打包文件的随机读取转发到共享单槽缓存
type packSlotReader struct {
	slot *packFileSlot
	id   string
}

// newFileStore 创建独立文件授权表并清理系统临时目录下过期遗留的宿主临时目录
// 返回: *fileStore 文件授权表, error 创建错误
func newFileStore() (*fileStore, error) {
	dir, err := temporaryDirectory()
	if err != nil {
		return nil, err
	}
	lock, err := lockTempDir(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	cleanupCtx, cleanupCancel := context.WithCancel(context.Background())
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		cleanupStaleTempDirsContext(cleanupCtx, filepath.Dir(dir), dir, time.Now(), staleTempDirAge)
	}()
	return &fileStore{entries: make(map[string]*fileEntry), fontFiles: make(map[string]fontFileMeta), fontIDPrefix: rand.Text(), pathIndex: make(map[string]string), children: make(map[string]map[string]struct{}), holders: make(map[string]*fileHolder), writers: make(map[string]*fileWriter), readPool: newReadFilePool(readFilePoolMaxEntries, readFilePoolIdleTTL), temporary: dir, lockFile: lock, cleanupCancel: cleanupCancel, cleanupDone: cleanupDone}, nil
}

// newReadFilePool 创建固定有界且带空闲TTL淘汰的只读文件句柄LRU池
// 入参: maxEntries 最大缓存句柄数, idleTTL 空闲句柄过期时间
// 返回: *readFilePool 只读句柄缓存池
func newReadFilePool(maxEntries int, idleTTL time.Duration) *readFilePool {
	if maxEntries <= 0 {
		maxEntries = readFilePoolMaxEntries
	}
	if idleTTL <= 0 {
		idleTTL = readFilePoolIdleTTL
	}
	return &readFilePool{
		maxEntries: maxEntries,
		idleTTL:    idleTTL,
		maxAge:     readFilePoolMaxAge,
		now:        time.Now,
		entries:    make(map[string]*readPoolEntry, maxEntries),
	}
}

// isWindowsReservedName 判断不含扩展名的文件主干是否为Windows保留设备名
// 入参: base 文件主干名
// 返回: bool 是否为Windows保留设备名
func isWindowsReservedName(base string) bool {
	upper := strings.ToUpper(base)
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		return upper[3] >= '1' && upper[3] <= '9'
	}
	return false
}

// sanitizeDirFileName 清洗输出相对文件名为单层安全基础名与扩展名，防路径穿越及非法字符
// 入参: relName 原始文件名
// 返回: string 安全主干名, string 含点扩展名（无扩展名时为空串）
func sanitizeDirFileName(relName string) (string, string) {
	trimmed := strings.TrimSpace(relName)
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if r < 0x20 || strings.ContainsRune(`/\:*?"<>|`, r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "output", ""
	}
	ext := filepath.Ext(cleaned)
	if ext == "." {
		ext = ""
	}
	base := strings.TrimRight(strings.TrimSuffix(cleaned, ext), ". ")
	if base == "" || base == "." || base == ".." {
		base = "output"
	}
	if isWindowsReservedName(base) {
		base += "_"
	}
	return base, ext
}

// dirLatestModTimeContext 递归统计目录自身及全部子项的最新修改时间并响应Context取消
// 入参: ctx 取消Context, root 目标目录路径
// 返回: time.Time 最新修改时间, error 遍历或取消错误
func dirLatestModTimeContext(ctx context.Context, root string) (time.Time, error) {
	var latest time.Time
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if mod := info.ModTime(); mod.After(latest) {
			latest = mod
		}
		return nil
	})
	return latest, err
}

// cleanupStaleTempDirsContext 清理临时根目录下超过保留期且无存活进程占用的旧ofdgo-webview临时目录并响应取消
// 入参: ctx 取消Context, root 临时根目录, currentDir 当前进程临时目录, now 当前时间, maxAge 过期时长阈值
func cleanupStaleTempDirsContext(ctx context.Context, root, currentDir string, now time.Time, maxAge time.Duration) {
	if ctx.Err() != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	currentKey := normalizePath(currentDir)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, tempDirPrefix) {
			continue
		}
		fullPath := filepath.Join(root, name)
		if normalizePath(fullPath) == currentKey {
			continue
		}
		latest, err := dirLatestModTimeContext(ctx, fullPath)
		if err != nil || latest.IsZero() || now.Sub(latest) < maxAge {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		lock, err := lockTempDir(fullPath)
		if err != nil {
			continue
		}
		unlockTempDir(lock)
		_ = os.RemoveAll(fullPath)
	}
}

// temporaryDirectory 创建独立临时目录
// 返回: string 目录路径, error 创建错误
func temporaryDirectory() (string, error) {
	return os.MkdirTemp("", tempDirPrefix+"*")
}

// openFontFile 按字体元数据在锁外打开只读常规文件并校验文件类型
// 入参: meta 字体文件元数据
// 返回: *os.File 已打开文件句柄, os.FileInfo 文件元信息, error 打开或类型错误
func openFontFile(meta fontFileMeta) (*os.File, os.FileInfo, error) {
	file, err := basefile.Open(meta.path)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, fmt.Errorf("文件类型不匹配")
	}
	return file, info, nil
}

// isNewImageDocument 判断图片导入参数是否为新建文档模式
// 入参: args 调用参数列表
// 返回: bool 插入位置为负数时返回true
func isNewImageDocument(args []any) bool {
	if len(args) <= 2 {
		return false
	}
	switch v := args[2].(type) {
	case float64:
		return v < 0
	case int:
		return v < 0
	case int64:
		return v < 0
	default:
		return false
	}
}

// nativeFileToken 提取调用首参数中的原生文件标识
// 入参: args 调用参数列表
// 返回: string 文件授权标识，不存在时返回空字符串
func nativeFileToken(args []any) string {
	if len(args) == 0 {
		return ""
	}
	descriptor, ok := args[0].(map[string]any)
	if !ok {
		return ""
	}
	token, _ := descriptor["nativeFile"].(string)
	return token
}

// normalizePath 生成用于路径索引的规范化键
// 入参: path 文件或目录路径
// 返回: string 规范化路径键
func normalizePath(path string) string {
	cleaned := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// isSubPath 判断目标路径是否严格位于根目录之下
// 入参: root 根目录路径, target 目标路径
// 返回: bool 是否为有效子路径
func isSubPath(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// saveError 将文件保存冲突与权限错误转换为面向用户的中文提示
// 入参: err 原始错误
// 返回: error 中文提示错误
func saveError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ofdgo.ErrSaveConflict) {
		return errors.New("目标文件已被其他程序修改，请重新打开或另存为")
	}
	if errors.Is(err, ofdgo.ErrSaveBusy) {
		return errors.New("目标文件正在保存中，请稍后再试")
	}
	if errors.Is(err, os.ErrPermission) {
		return &guigo.BridgeError{Name: "NotAllowedError", Message: "没有写入该文件的权限"}
	}
	return err
}

// add 登记已有授权文件
// 入参: name 文件路径, directory 是否为目录, writable 是否允许初始化保存目标
// 返回: map[string]any 句柄描述, error 登记错误
func (s *fileStore) add(name string, directory, writable bool) (map[string]any, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() != directory {
		if info.IsDir() {
			return nil, fmt.Errorf("不支持打开文件夹: %s", filepath.Base(name))
		}
		return nil, fmt.Errorf("不是有效目录: %s", filepath.Base(name))
	}
	if !directory && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("不支持的文件类型: %s", filepath.Base(name))
	}
	var target ofdgo.Output
	if !directory && writable {
		linfo, lerr := os.Lstat(name)
		if lerr != nil {
			return nil, lerr
		}
		if linfo.Mode().IsRegular() {
			target, err = ofdgo.NewFileOutput(name)
			if err != nil {
				return nil, err
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	id := rand.Text()
	entry := &fileEntry{id: id, path: name, name: filepath.Base(name), size: info.Size(), modTime: info.ModTime().UnixMilli(), directory: directory, readOnly: !directory && !writable, saveTarget: target}
	s.registerEntry(entry, true)
	return s.descriptor(id), nil
}

// addFont 登记轻量系统字体元数据，仅在读取或匹配命中时按需打开只读句柄
// 入参: name 字体文件路径, size 文件大小, modTime 修改时间毫秒戳
// 返回: map[string]any 文件描述, error 登记错误
func (s *fileStore) addFont(name string, size, modTime int64) (map[string]any, error) {
	list, err := s.addFontsBatch([]fontFileInput{{path: name, size: size, modTime: modTime}})
	if err != nil {
		return nil, err
	}
	return list[0], nil
}

// addFontsBatch 单次加锁并用前缀递增序列标识批量登记系统字体元数据，避免数百次随机熵与加锁开销
// 入参: items 待登记字体文件元信息列表
// 返回: []map[string]any 与入参等长的原生文件描述切片, error 登记错误
func (s *fileStore) addFontsBatch(items []fontFileInput) ([]map[string]any, error) {
	if len(items) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.fontFiles == nil {
		s.fontFiles = make(map[string]fontFileMeta, len(items))
	}
	if s.fontIDPrefix == "" {
		s.fontIDPrefix = rand.Text()
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		s.fontSeq++
		id := "font-" + s.fontIDPrefix + "-" + strconv.FormatUint(s.fontSeq, 36)
		base := filepath.Base(item.path)
		s.fontFiles[id] = fontFileMeta{path: item.path, name: base, size: item.size, modTime: item.modTime}
		out[i] = map[string]any{"nativeFile": id, "name": base, "size": item.size, "lastModified": item.modTime, "url": "/__native/data/" + id}
	}
	return out, nil
}

// evictReadPoolPath 按规范化路径同步逐出只读句柄池中的对应缓存句柄
// 入参: path 目标文件路径
func (s *fileStore) evictReadPoolPath(path string) {
	if s == nil || s.readPool == nil || path == "" {
		return
	}
	s.readPool.evictPath(path)
}

// evictReadPoolPrefix 按目录前缀同步逐出只读句柄池中的整个子树句柄
// 入参: dirPath 目标目录路径
func (s *fileStore) evictReadPoolPrefix(dirPath string) {
	if s == nil || s.readPool == nil || dirPath == "" {
		return
	}
	s.readPool.evictPrefix(dirPath)
}

// openDirStreamWriter 校验托管目录句柄授权并返回线程安全的受控流式目录写入器，严禁接受未授权任意路径
// 入参: dirID 托管目录句柄标识
// 返回: *dirStreamWriter 受控流式目录写入器, error 授权校验错误
func (s *fileStore) openDirStreamWriter(dirID string) (*dirStreamWriter, error) {
	if s == nil || dirID == "" {
		return nil, fmt.Errorf("目录授权无效")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	entry := s.entries[dirID]
	if entry == nil || !entry.directory || entry.retired || entry.removing || entry.path == "" {
		s.mu.Unlock()
		return nil, fmt.Errorf("目录授权无效")
	}
	dirPath := entry.path
	s.mu.Unlock()
	return &dirStreamWriter{
		store:   s,
		dirID:   dirID,
		dirPath: dirPath,
		used:    make(map[string]struct{}),
	}, nil
}

// addDrop 登记拖放文件及读取快照，失败时撤销本次授权
// 入参: name 拖放文件路径
// 返回: map[string]any 文件描述, error 登记错误
func (s *fileStore) addDrop(name string) (map[string]any, error) {
	handle, err := s.add(name, false, true)
	if err != nil {
		return nil, err
	}
	id := handle["nativeHandle"].(string)
	file, err := s.file(id)
	var files []*os.File
	var stops []func() bool
	s.mu.Lock()
	if err == nil && !s.closed {
		if entry := s.entries[file["nativeFile"].(string)]; entry != nil && s.entries[id] != nil {
			entry.dropHandle = id
			file["drop"] = true
			s.mu.Unlock()
			return file, nil
		}
		err = os.ErrNotExist
	}
	if drop := s.entries[id]; drop != nil {
		f, _, stop := s.retireEntry(drop)
		if f != nil {
			files = append(files, f)
		}
		if stop != nil {
			stops = append(stops, stop)
		}
	}
	if file != nil {
		key := file["nativeFile"].(string)
		if entry := s.entries[key]; entry != nil {
			f, _, stop := s.retireEntry(entry)
			if f != nil {
				files = append(files, f)
			}
			if stop != nil {
				stops = append(stops, stop)
			}
		}
	}
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, f := range files {
		_ = f.Close()
	}
	if err == nil {
		err = os.ErrClosed
	}
	return nil, err
}

// discardDrop 撤销未接收的拖放文件及其授权，不删除源文件
// 入参: id 拖放读取快照标识
func (s *fileStore) discardDrop(id string) {
	var files []*os.File
	var stops []func() bool
	var path string
	var evictPaths []string
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil || entry.dropHandle == "" || entry.retired {
		s.mu.Unlock()
		return
	}
	if entry.path != "" {
		evictPaths = append(evictPaths, entry.path)
	}
	if drop := s.entries[entry.dropHandle]; drop != nil {
		if drop.path != "" {
			evictPaths = append(evictPaths, drop.path)
		}
		f, _, stop := s.retireEntry(drop)
		if f != nil {
			files = append(files, f)
		}
		if stop != nil {
			stops = append(stops, stop)
		}
	}
	file, p, stop := s.retireEntry(entry)
	path = p
	if file != nil {
		files = append(files, file)
	}
	if stop != nil {
		stops = append(stops, stop)
	}
	s.mu.Unlock()
	for _, sfn := range stops {
		sfn()
	}
	for _, f := range files {
		_ = f.Close()
	}
	for _, ep := range evictPaths {
		s.evictReadPoolPath(ep)
	}
	if path != "" {
		_ = os.Remove(path)
	}
}

// save 登记用户选择的输出路径
// 入参: name 输出文件路径
// 返回: map[string]any 句柄描述, error 登记错误
func (s *fileStore) save(name string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	id := rand.Text()
	s.registerEntry(&fileEntry{id: id, path: name, name: filepath.Base(name)}, true)
	return s.descriptor(id), nil
}

// descriptor 返回文件句柄，不暴露本机路径
// 入参: id 授权标识
// 返回: map[string]any 句柄描述
func (s *fileStore) descriptor(id string) map[string]any {
	entry := s.entries[id]
	kind := "file"
	if entry.directory {
		kind = "directory"
	}
	return map[string]any{"nativeHandle": id, "name": entry.name, "kind": kind}
}

// file 创建按需读取的文件描述，选文件阶段不预先长驻打开句柄
// 入参: id 授权标识
// 返回: map[string]any 资源描述, error 读取错误
func (s *fileStore) file(id string) (map[string]any, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing {
		s.mu.Unlock()
		return nil, fmt.Errorf("文件授权无效")
	}
	handle := s.descriptor(id)
	name := entry.name
	if entry.data != nil {
		size := int64(len(entry.data))
		s.mu.Unlock()
		return map[string]any{"nativeFile": id, "name": name, "size": size, "lastModified": int64(0), "url": "/__native/data/" + id, "handle": handle}, nil
	}
	if entry.temporary && entry.file != nil {
		entry.readers++
		tmpFile := entry.file
		s.mu.Unlock()
		info, err := tmpFile.Stat()
		_ = s.releaseEntry(entry)
		if err != nil {
			return nil, err
		}
		return map[string]any{"nativeFile": id, "name": name, "size": info.Size(), "lastModified": info.ModTime().UnixMilli(), "url": "/__native/data/" + id, "handle": handle}, nil
	}
	path := entry.path
	s.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("不支持的文件类型: %s", name)
	}
	size := info.Size()
	modified := info.ModTime().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	current := s.entries[id]
	if current == nil || current != entry || current.directory || current.retired || current.removing {
		return nil, fmt.Errorf("文件授权无效")
	}
	current.size, current.modTime = size, modified
	fileID := rand.Text()
	s.registerEntry(&fileEntry{id: fileID, path: path, name: name, size: size, modTime: modified, readOnly: true}, false)
	return map[string]any{"nativeFile": fileID, "name": name, "size": size, "lastModified": modified, "url": "/__native/data/" + fileID, "handle": handle}, nil
}

// openHolder 登记独立业务会话的文件持有表
// 入参: holder 会话标识
// 返回: error 状态错误
func (s *fileStore) openHolder(holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || holder == "" {
		return os.ErrClosed
	}
	if s.holders[holder] == nil {
		s.holders[holder] = &fileHolder{entries: make(map[string]*fileEntry)}
	}
	return nil
}

// beginHolderCall 登记会话调用作用域并在结束时释放非长驻文件句柄
// 入参: holder 会话标识, name 操作名称, args 操作参数
// 返回: func(bool) 幂等结束回调
func (s *fileStore) beginHolderCall(holder, name string, args []any) func(bool) {
	firstToken := nativeFileToken(args)
	var slot *packFileSlot
	s.mu.Lock()
	state := s.holders[holder]
	if state != nil && !s.closed {
		state.activeCalls++
		if name == "ofdgoPackFiles" {
			if state.pack == nil {
				state.pack = &packFileSlot{store: s}
			}
			slot = state.pack
			state.packing++
		}
	} else {
		state = nil
	}
	s.mu.Unlock()
	if state == nil {
		return func(bool) {}
	}
	var once sync.Once
	return func(ok bool) {
		once.Do(func() {
			var closeSlot *packFileSlot
			var files []*os.File
			var paths []string
			s.mu.Lock()
			current := s.holders[holder]
			if current == state {
				if name == "ofdgoPackFiles" && state.packing > 0 {
					state.packing--
					if state.packing == 0 {
						closeSlot = state.pack
						state.pack = nil
					}
				}
				switch name {
				case "ofdgoDetectFormat":
					if ok && firstToken != "" {
						state.detectToken = firstToken
					} else {
						state.detectToken = ""
					}
				case "ofdgoOpen", "ofdgoOpenSource":
					if ok {
						state.mainToken = firstToken
						state.detectToken = ""
						state.importToken = ""
					} else {
						state.detectToken = ""
					}
				case "ofdgoCreateDocument":
					if ok {
						state.mainToken = ""
						state.detectToken = ""
						state.importToken = ""
					}
				case "ofdgoImportImages":
					if ok {
						if isNewImageDocument(args) {
							state.mainToken = ""
						}
						state.detectToken = ""
						state.importToken = ""
					}
				case "ofdgoLoadImport":
					state.detectToken = ""
					if ok {
						state.importToken = firstToken
					} else {
						state.importToken = ""
					}
				case "ofdgoClearImport":
					state.importToken = ""
					state.detectToken = ""
				case "ofdgoImportPages", "ofdgoImportDocuments", "ofdgoSelectDocument", "ofdgoSelectVersion":
					if ok {
						state.importToken = ""
						state.detectToken = ""
					}
				}
				state.activeCalls--
				if state.activeCalls == 0 {
					for token, entry := range state.entries {
						if token == state.mainToken || token == state.detectToken || token == state.importToken {
							continue
						}
						delete(state.entries, token)
						entry.readers--
						file, path := s.collectIdleEntry(entry)
						if file != nil {
							files = append(files, file)
						}
						if path != "" {
							paths = append(paths, path)
						}
					}
				}
			} else if slot != nil {
				closeSlot = slot
			}
			s.mu.Unlock()
			if closeSlot != nil {
				_ = closeSlot.close()
			}
			for _, file := range files {
				_ = file.Close()
			}
			for _, path := range paths {
				_ = os.Remove(path)
			}
		})
	}
}

// resolveHolder 按会话与授权标识读取文件并登记会话持有引用
// 入参: holder 会话标识, id 授权标识
// 返回: io.ReaderAt 随机读取器, int64 文件大小, error 读取错误
func (s *fileStore) resolveHolder(holder, id string) (io.ReaderAt, int64, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, os.ErrClosed
	}
	state, ok := s.holders[holder]
	if !ok || state == nil {
		s.mu.Unlock()
		return nil, 0, os.ErrClosed
	}
	if entry := state.entries[id]; entry != nil && entry.file != nil {
		if entry.readOnly && !entry.removing && (!entry.retired || entry.readers > 0) {
			file, size := entry.file, entry.size
			s.mu.Unlock()
			return file, size, nil
		}
		entry.readers++
		file := entry.file
		s.mu.Unlock()
		info, err := file.Stat()
		s.mu.Lock()
		entry.readers--
		stillValid := !s.closed && s.holders[holder] == state && state.entries[id] == entry && entry.file == file && !entry.removing && (!entry.retired || entry.readers > 0)
		var closeFile *os.File
		var removePath string
		if !stillValid {
			closeFile, removePath = s.collectIdleEntry(entry)
		}
		s.mu.Unlock()
		if closeFile != nil {
			_ = closeFile.Close()
		}
		if removePath != "" {
			_ = os.Remove(removePath)
		}
		if err != nil {
			return nil, 0, err
		}
		if !stillValid {
			return nil, 0, os.ErrClosed
		}
		return file, info.Size(), nil
	}
	raw := s.entries[id]
	if raw == nil || raw.directory || raw.retired || raw.removing {
		meta, fontOK := s.fontFiles[id]
		s.mu.Unlock()
		if !fontOK {
			return nil, 0, fmt.Errorf("文件授权无效")
		}
		file, info, err := openFontFile(meta)
		if err != nil {
			return nil, 0, err
		}
		s.mu.Lock()
		if s.closed || s.holders[holder] != state {
			s.mu.Unlock()
			_ = file.Close()
			return nil, 0, os.ErrClosed
		}
		if currentMeta, exists := s.fontFiles[id]; !exists || currentMeta != meta {
			s.mu.Unlock()
			_ = file.Close()
			return nil, 0, fmt.Errorf("文件授权无效")
		}
		if existing := state.entries[id]; existing != nil && existing.file != nil {
			existingFile, existingSize := existing.file, existing.size
			s.mu.Unlock()
			_ = file.Close()
			return existingFile, existingSize, nil
		}
		entry := &fileEntry{id: id, path: meta.path, name: meta.name, size: info.Size(), modTime: info.ModTime().UnixMilli(), file: file, readOnly: true, retired: true, readers: 1}
		state.entries[id] = entry
		s.mu.Unlock()
		return file, entry.size, nil
	}
	if raw.data != nil {
		data := raw.data
		s.mu.Unlock()
		return bytes.NewReader(data), int64(len(data)), nil
	}
	if state.packing > 0 && state.pack != nil && !raw.temporary {
		pack, path := state.pack, raw.path
		s.mu.Unlock()
		info, err := os.Stat(path)
		if err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("文件类型不匹配")
		}
		return packSlotReader{slot: pack, id: id}, info.Size(), nil
	}
	s.mu.Unlock()
	entry, file, data, size, err := s.openEntry(id)
	if err != nil {
		return nil, 0, err
	}
	if data != nil {
		return bytes.NewReader(data), size, nil
	}
	s.mu.Lock()
	if s.closed || s.holders[holder] != state {
		s.mu.Unlock()
		_ = s.releaseEntry(entry)
		return nil, 0, os.ErrClosed
	}
	if existing := state.entries[id]; existing != nil && existing.file != nil {
		existingFile, existingSize := existing.file, existing.size
		s.mu.Unlock()
		_ = s.releaseEntry(entry)
		return existingFile, existingSize, nil
	}
	state.entries[id] = entry
	s.mu.Unlock()
	return file, size, nil
}

// closeHolder 释放指定会话持有的全部文件引用
// 入参: holder 会话标识
// 返回: error 关闭错误
func (s *fileStore) closeHolder(holder string) error {
	s.mu.Lock()
	state := s.holders[holder]
	delete(s.holders, holder)
	var files []*os.File
	var paths []string
	var evictPaths []string
	var pack *packFileSlot
	if state != nil {
		pack = state.pack
		state.pack = nil
		for _, entry := range state.entries {
			if entry.path != "" {
				evictPaths = append(evictPaths, entry.path)
			}
			entry.readers--
			file, path := s.collectIdleEntry(entry)
			if file != nil {
				files = append(files, file)
			}
			if path != "" {
				paths = append(paths, path)
			}
		}
	}
	s.mu.Unlock()
	var err error
	if pack != nil {
		err = errors.Join(err, pack.close())
	}
	for _, file := range files {
		err = errors.Join(err, file.Close())
	}
	for _, ep := range evictPaths {
		s.evictReadPoolPath(ep)
	}
	for _, path := range paths {
		_ = os.Remove(path)
	}
	return err
}

// acquire 获取单次文件读取引用及释放函数，只读常规文件走有界只读句柄LRU池复用
// 入参: id 授权标识
// 返回: io.ReaderAt 随机读取器, int64 文件大小, func() error 释放函数, error 读取错误
func (s *fileStore) acquire(id string) (io.ReaderAt, int64, func() error, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, nil, os.ErrClosed
	}
	entry := s.entries[id]
	if entry == nil {
		if meta, ok := s.fontFiles[id]; ok {
			pool := s.readPool
			s.mu.Unlock()
			if pool != nil {
				return pool.acquire(meta.path)
			}
			file, info, err := openFontFile(meta)
			if err != nil {
				return nil, 0, nil, err
			}
			return file, info.Size(), file.Close, nil
		}
		s.mu.Unlock()
		return nil, 0, nil, fmt.Errorf("文件授权无效")
	}
	if entry.directory || entry.retired || entry.removing {
		s.mu.Unlock()
		return nil, 0, nil, fmt.Errorf("文件授权无效")
	}
	if entry.data != nil {
		data := entry.data
		s.mu.Unlock()
		return bytes.NewReader(data), int64(len(data)), func() error { return nil }, nil
	}
	if entry.file == nil && !entry.temporary && entry.path != "" && s.readPool != nil {
		path := entry.path
		pool := s.readPool
		s.mu.Unlock()
		return pool.acquire(path)
	}
	s.mu.Unlock()
	opened, file, data, size, err := s.openEntry(id)
	if err != nil {
		return nil, 0, nil, err
	}
	if data != nil {
		return bytes.NewReader(data), size, func() error { return nil }, nil
	}
	var once sync.Once
	var closeErr error
	return file, size, func() error {
		once.Do(func() { closeErr = s.releaseEntry(opened) })
		return closeErr
	}, nil
}

// openEntry 按授权标识在锁外执行磁盘打开与元信息校验，文件条目返回前已递增readers引用
// 入参: id 授权标识
// 返回: *fileEntry 文件条目, *os.File 打开的文件句柄, []byte 内存字节数据, int64 数据大小, error 读取错误
func (s *fileStore) openEntry(id string) (*fileEntry, *os.File, []byte, int64, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, nil, 0, os.ErrClosed
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing {
		s.mu.Unlock()
		return nil, nil, nil, 0, fmt.Errorf("文件授权无效")
	}
	if entry.data != nil {
		data := entry.data
		s.mu.Unlock()
		return entry, nil, data, int64(len(data)), nil
	}
	if entry.file != nil {
		entry.readers++
		file := entry.file
		if entry.readOnly {
			size := entry.size
			s.mu.Unlock()
			return entry, file, nil, size, nil
		}
		s.mu.Unlock()
		info, err := file.Stat()
		if err != nil {
			_ = s.releaseEntry(entry)
			return nil, nil, nil, 0, err
		}
		return entry, file, nil, info.Size(), nil
	}
	path := entry.path
	s.mu.Unlock()
	file, err := basefile.Open(path)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, nil, 0, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, nil, 0, fmt.Errorf("文件类型不匹配")
	}
	size := info.Size()
	modified := info.ModTime().UnixMilli()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = file.Close()
		return nil, nil, nil, 0, os.ErrClosed
	}
	current := s.entries[id]
	if current == nil || current != entry || current.directory || current.retired || current.removing {
		s.mu.Unlock()
		_ = file.Close()
		return nil, nil, nil, 0, fmt.Errorf("文件授权无效")
	}
	if current.data != nil {
		data := current.data
		s.mu.Unlock()
		_ = file.Close()
		return current, nil, data, int64(len(data)), nil
	}
	if current.file != nil {
		current.readers++
		existing := current.file
		if current.readOnly {
			existingSize := current.size
			s.mu.Unlock()
			_ = file.Close()
			return current, existing, nil, existingSize, nil
		}
		s.mu.Unlock()
		_ = file.Close()
		curInfo, statErr := existing.Stat()
		if statErr != nil {
			_ = s.releaseEntry(current)
			return nil, nil, nil, 0, statErr
		}
		return current, existing, nil, curInfo.Size(), nil
	}
	current.file = file
	current.size = size
	current.modTime = modified
	current.readers++
	s.mu.Unlock()
	return current, file, nil, size, nil
}

// registerEntry 登记条目并按需写入路径索引及父子关系，调用方持有mu
// 入参: entry 文件条目, indexed 是否写入路径索引
func (s *fileStore) registerEntry(entry *fileEntry, indexed bool) {
	s.entries[entry.id] = entry
	if indexed && entry.path != "" {
		entry.pathKey = normalizePath(entry.path)
		existing := s.entries[s.pathIndex[entry.pathKey]]
		if existing == nil || existing.retired || entry.owned || !existing.owned {
			s.pathIndex[entry.pathKey] = entry.id
		}
	}
	if entry.parentID != "" {
		if s.children[entry.parentID] == nil {
			s.children[entry.parentID] = make(map[string]struct{})
		}
		s.children[entry.parentID][entry.id] = struct{}{}
	}
}

// unregisterIndex 从路径索引及父子关系表中移除条目，调用方持有mu
// 入参: entry 文件条目
func (s *fileStore) unregisterIndex(entry *fileEntry) {
	if entry.pathKey != "" && s.pathIndex[entry.pathKey] == entry.id {
		delete(s.pathIndex, entry.pathKey)
	}
	if entry.parentID != "" {
		if set := s.children[entry.parentID]; set != nil {
			delete(set, entry.id)
			if len(set) == 0 {
				delete(s.children, entry.parentID)
			}
		}
	}
}

// collectIdleEntry 在无在途读取时回收底层文件句柄，已退役条目同步从表中移除
// 入参: entry 文件条目
// 返回: *os.File 待关闭文件, string 待删除临时路径
func (s *fileStore) collectIdleEntry(entry *fileEntry) (*os.File, string) {
	if entry.readers != 0 {
		return nil, ""
	}
	var file *os.File
	var path string
	if entry.path != "" && !entry.temporary {
		file = entry.file
		entry.file = nil
	}
	if entry.retired {
		if entry.id != "" && s.entries[entry.id] == entry {
			delete(s.entries, entry.id)
		}
		entry.data = nil
		if file == nil {
			file = entry.file
			entry.file = nil
		}
		if entry.temporary && !entry.directory {
			path = entry.path
		}
	}
	return file, path
}

// retireEntry 标记条目退役、取出待停止清理回调并在无在途读取时交出待清理资源，调用方持有mu
// 入参: entry 文件条目
// 返回: *os.File 待关闭文件, string 待删除临时路径, func() bool 待停止AfterFunc回调
func (s *fileStore) retireEntry(entry *fileEntry) (*os.File, string, func() bool) {
	stop := entry.stop
	entry.stop = nil
	if !entry.retired {
		entry.retired = true
		s.unregisterIndex(entry)
	}
	file, path := s.collectIdleEntry(entry)
	return file, path, stop
}

// markRemovingTree 在持锁状态下为待删除条目及其子项置removing标记并收集闲置文件句柄
// 入参: entry 根条目, recursive 是否递归子项, files 待关闭文件句柄列表
func (s *fileStore) markRemovingTree(entry *fileEntry, recursive bool, files *[]*os.File) {
	if entry == nil || entry.retired {
		return
	}
	entry.removing = true
	if recursive {
		for childID := range s.children[entry.id] {
			s.markRemovingTree(s.entries[childID], true, files)
		}
	}
	if file, _ := s.collectIdleEntry(entry); file != nil {
		*files = append(*files, file)
	}
}

// unmarkRemovingTree 在磁盘删除失败后撤销未退役条目及其子项的removing标记，调用方持有mu
// 入参: entry 根条目, recursive 是否递归子项
func (s *fileStore) unmarkRemovingTree(entry *fileEntry, recursive bool) {
	if entry == nil || entry.retired {
		return
	}
	entry.removing = false
	if recursive {
		for childID := range s.children[entry.id] {
			s.unmarkRemovingTree(s.entries[childID], true)
		}
	}
}

// retireTree 递归退役目录条目及其登记的子条目并收集全部待关闭句柄与清理回调，调用方持有mu
// 入参: entry 根条目, files 待关闭文件句柄列表, stops 待停止AfterFunc回调列表
func (s *fileStore) retireTree(entry *fileEntry, files *[]*os.File, stops *[]func() bool) {
	if entry == nil {
		return
	}
	if set := s.children[entry.id]; len(set) != 0 {
		ids := make([]string, 0, len(set))
		for childID := range set {
			ids = append(ids, childID)
		}
		delete(s.children, entry.id)
		for _, childID := range ids {
			s.retireTree(s.entries[childID], files, stops)
		}
	}
	file, _, stop := s.retireEntry(entry)
	if file != nil {
		*files = append(*files, file)
	}
	if stop != nil {
		*stops = append(*stops, stop)
	}
}

// disownTree 递归剥离条目及子项的本次创建标记，调用方持有mu
// 入参: entry 根条目
func (s *fileStore) disownTree(entry *fileEntry) {
	if entry == nil || entry.retired || entry.removing {
		return
	}
	entry.owned = false
	for childID := range s.children[entry.id] {
		s.disownTree(s.entries[childID])
	}
}

// releaseEntry 递减条目读取计数并在无在途读取时立即释放底层文件句柄
// 入参: entry 文件条目
// 返回: error 关闭错误
func (s *fileStore) releaseEntry(entry *fileEntry) error {
	s.mu.Lock()
	entry.readers--
	file, path := s.collectIdleEntry(entry)
	s.mu.Unlock()
	var err error
	if file != nil {
		err = file.Close()
	}
	if path != "" {
		_ = os.Remove(path)
	}
	return err
}

// bytes 登记原生输出，页面退出时释放未读取数据
// 入参: ctx 页面Context, data 输出数据
// 返回: map[string]any 资源描述，页面取消或授权表关闭时返回nil
func (s *fileStore) bytes(ctx context.Context, data []byte) map[string]any {
	if data == nil {
		data = []byte{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil {
		return nil
	}
	id := rand.Text()
	s.registerEntry(&fileEntry{id: id, data: data, name: "data", stop: context.AfterFunc(ctx, func() { s.release(id) })}, false)
	return map[string]any{"nativeFile": id, "size": len(data), "name": "data", "url": "/__native/data/" + id, "temporary": true}
}

// resourceBytes 获取内存数据条目的只读字节切片，非内存条目返回false
// 入参: id 文件标识
// 返回: []byte 只读字节切片, bool 是否命中内存数据条目
func (s *fileStore) resourceBytes(id string) ([]byte, bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing || entry.data == nil {
		s.mu.Unlock()
		return nil, false
	}
	data := entry.data
	s.mu.Unlock()
	return data, true
}

// resource 创建独立资源读取句柄
// 入参: id 文件标识
// 返回: io.ReaderAt 随机读取器, int64 文件大小, func() error 关闭函数, error 读取错误
func (s *fileStore) resource(id string) (io.ReaderAt, int64, func() error, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, nil, os.ErrNotExist
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing {
		meta, ok := s.fontFiles[id]
		pool := s.readPool
		s.mu.Unlock()
		if !ok {
			return nil, 0, nil, os.ErrNotExist
		}
		if pool != nil {
			return pool.acquire(meta.path)
		}
		file, info, err := openFontFile(meta)
		if err != nil {
			return nil, 0, nil, err
		}
		return file, info.Size(), file.Close, nil
	}
	if entry.data != nil {
		data := entry.data
		s.mu.Unlock()
		return bytes.NewReader(data), int64(len(data)), nil, nil
	}
	if entry.file != nil && !entry.temporary {
		entry.readers++
		file := entry.file
		if entry.readOnly {
			size := entry.size
			s.mu.Unlock()
			var once sync.Once
			var closeErr error
			return file, size, func() error {
				once.Do(func() { closeErr = s.releaseEntry(entry) })
				return closeErr
			}, nil
		}
		s.mu.Unlock()
		info, err := file.Stat()
		if err != nil {
			_ = s.releaseEntry(entry)
			return nil, 0, nil, err
		}
		if !info.Mode().IsRegular() {
			_ = s.releaseEntry(entry)
			return nil, 0, nil, os.ErrInvalid
		}
		var once sync.Once
		var closeErr error
		return file, info.Size(), func() error {
			once.Do(func() { closeErr = s.releaseEntry(entry) })
			return closeErr
		}, nil
	}
	path := entry.path
	temporary := entry.temporary
	pool := s.readPool
	s.mu.Unlock()
	if !temporary && pool != nil {
		return pool.acquire(path)
	}
	file, err := basefile.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, nil, os.ErrInvalid
	}
	return file, info.Size(), file.Close, nil
}

// release 释放可读条目、句柄、非临时目录树、内存结果或临时文件，保留临时目录、在途读取及源文件
// 入参: id 资源标识
func (s *fileStore) release(id string) {
	if id == "" {
		return
	}
	var files []*os.File
	var stops []func() bool
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil || entry.retired || entry.directory && entry.temporary {
		s.mu.Unlock()
		return
	}
	if entry.directory {
		dirPath := entry.path
		s.retireTree(entry, &files, &stops)
		s.mu.Unlock()
		for _, stop := range stops {
			stop()
		}
		for _, file := range files {
			_ = file.Close()
		}
		s.evictReadPoolPrefix(dirPath)
		return
	}
	entryPath := entry.path
	file, path, stop := s.retireEntry(entry)
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	if file != nil {
		_ = file.Close()
	}
	s.evictReadPoolPath(entryPath)
	if path != "" {
		_ = os.Remove(path)
	}
}

// discardEntries 批量撤销刚登记但未交付的授权条目，不删除源文件
// 入参: ids 待撤销的授权标识列表
func (s *fileStore) discardEntries(ids []string) {
	if len(ids) == 0 {
		return
	}
	var files []*os.File
	var stops []func() bool
	var evictPaths []string
	s.mu.Lock()
	for _, id := range ids {
		if entry := s.entries[id]; entry != nil && !entry.retired {
			if entry.path != "" {
				evictPaths = append(evictPaths, entry.path)
			}
			file, _, stop := s.retireEntry(entry)
			if file != nil {
				files = append(files, file)
			}
			if stop != nil {
				stops = append(stops, stop)
			}
		}
	}
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, file := range files {
		_ = file.Close()
	}
	for _, ep := range evictPaths {
		s.evictReadPoolPath(ep)
	}
}

// disown 剥离已交付批量输出项及子项的本次创建标记，避免外部重建同名文件被误删
// 入参: id 父目录授权标识, name 输出入口名称
func (s *fileStore) disown(id, name string) {
	if id == "" || name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.entries[id]
	if parent == nil || !parent.directory || parent.retired {
		return
	}
	norm := normalizePath(filepath.Join(parent.path, name))
	s.disownTree(s.entries[s.pathIndex[norm]])
}

// tempDirectory 在宿主临时根目录下创建并登记批量暂存子目录
// 返回: map[string]any 临时目录描述, error 创建错误
func (s *fileStore) tempDirectory() (map[string]any, error) {
	s.mu.Lock()
	if s.closed || s.temporary == "" {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	tempRoot := s.temporary
	s.mu.Unlock()
	dir, err := os.MkdirTemp(tempRoot, "batch-*")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = os.RemoveAll(dir)
		return nil, os.ErrClosed
	}
	id := rand.Text()
	s.registerEntry(&fileEntry{id: id, path: dir, name: filepath.Base(dir), directory: true, owned: true, temporary: true}, true)
	result := s.descriptor(id)
	s.mu.Unlock()
	return result, nil
}

// removeTempDirectory 校验并删除由宿主创建的批量暂存子目录及其全部子条目
// 入参: id 临时目录授权标识
// 返回: error 删除或越权校验错误
func (s *fileStore) removeTempDirectory(id string) error {
	if id == "" {
		return fmt.Errorf("临时目录授权无效")
	}
	var files []*os.File
	var stops []func() bool
	var targetPath string
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil || entry.retired {
		s.mu.Unlock()
		return nil
	}
	if !entry.directory || !entry.temporary || !isSubPath(s.temporary, entry.path) {
		s.mu.Unlock()
		return fmt.Errorf("临时目录授权无效")
	}
	targetPath = entry.path
	s.retireTree(entry, &files, &stops)
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, file := range files {
		_ = file.Close()
	}
	s.evictReadPoolPrefix(targetPath)
	return os.RemoveAll(targetPath)
}

// child 在已授权目录中锁外查找或创建直接子项
// 入参: id 目录授权标识, name 子项名称, directory 是否为目录, create 是否允许创建
// 返回: map[string]any 句柄描述, bool 是否本次新登记条目, bool 是否本次新建磁盘项, error 访问错误
func (s *fileStore) child(id, name string, directory, create bool) (map[string]any, bool, bool, error) {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "/\\:") {
		return nil, false, false, fmt.Errorf("文件名无效")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, false, os.ErrClosed
	}
	parent := s.entries[id]
	if parent == nil || !parent.directory || parent.retired {
		s.mu.Unlock()
		return nil, false, false, fmt.Errorf("目录授权无效")
	}
	parentPath := parent.path
	path := filepath.Join(parentPath, name)
	norm := normalizePath(path)
	indexedKey := s.pathIndex[norm]
	s.mu.Unlock()
	root, err := os.OpenRoot(parentPath)
	if err != nil {
		return nil, false, false, err
	}
	defer root.Close()
	info, err := root.Stat(name)
	if errors.Is(err, os.ErrNotExist) && indexedKey != "" {
		s.mu.Lock()
		if existing := s.entries[indexedKey]; existing != nil && !existing.retired && existing.pathKey == norm {
			s.unregisterIndex(existing)
		}
		s.mu.Unlock()
	}
	created := false
	if errors.Is(err, os.ErrNotExist) && create {
		if directory {
			err = root.Mkdir(name, 0755)
		} else {
			var file *os.File
			file, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
			if err == nil {
				err = file.Close()
				if err != nil {
					_ = root.Remove(name)
				}
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				info, err = root.Stat(name)
			} else {
				return nil, false, false, err
			}
		} else {
			created = true
			info, err = root.Stat(name)
		}
	}
	if err != nil {
		if created {
			_ = root.Remove(name)
		}
		return nil, false, false, err
	}
	if info.IsDir() != directory {
		return nil, false, false, fmt.Errorf("文件类型不匹配")
	}
	size := info.Size()
	modified := info.ModTime().UnixMilli()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if created {
			_ = root.Remove(name)
		}
		return nil, false, false, os.ErrClosed
	}
	currentParent := s.entries[id]
	if currentParent == nil || !currentParent.directory || currentParent.retired {
		s.mu.Unlock()
		if created {
			_ = root.Remove(name)
		}
		return nil, false, false, fmt.Errorf("目录授权无效")
	}
	if !created {
		if key, ok := s.pathIndex[norm]; ok {
			if existing := s.entries[key]; existing != nil && !existing.retired && existing.directory == directory {
				existing.reused = true
				desc := s.descriptor(key)
				s.mu.Unlock()
				return desc, false, false, nil
			}
		}
	}
	key := rand.Text()
	s.registerEntry(&fileEntry{id: key, parentID: id, path: path, name: name, size: size, modTime: modified, directory: directory, owned: created}, true)
	desc := s.descriptor(key)
	s.mu.Unlock()
	return desc, true, created, nil
}

// reserve 为批量输出独占创建入口并避开已有文件
// 入参: id 目录授权标识, base 基础名称, extension 扩展名, directory 是否创建目录
// 返回: string 输出基础名称, string 输出入口名称, error 创建错误
func (s *fileStore) reserve(id, base, extension string, directory bool) (string, string, error) {
	return s.reserveWithLimit(id, base, extension, directory, maxReserveAttempts)
}

// reserveWithLimit 在锁外按上限独占创建输出入口，仅读取目录路径与登记结果时短持全局锁
// 入参: id 目录授权标识, base 基础名称, extension 扩展名, directory 是否创建目录, limit 最大尝试次数
// 返回: string 输出基础名称, string 输出入口名称, error 创建错误
func (s *fileStore) reserveWithLimit(id, base, extension string, directory bool, limit int) (string, string, error) {
	if !fs.ValidPath(base) || base == "." || strings.ContainsAny(base+extension, "/\\:") {
		return "", "", fmt.Errorf("文件名无效")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", "", os.ErrClosed
	}
	parent := s.entries[id]
	if parent == nil || !parent.directory || parent.retired {
		s.mu.Unlock()
		return "", "", fmt.Errorf("目录授权无效")
	}
	parentPath := parent.path
	s.mu.Unlock()
	root, err := os.OpenRoot(parentPath)
	if err != nil {
		return "", "", err
	}
	defer root.Close()
	for suffix := 0; suffix < limit; suffix++ {
		stem := base
		if suffix > 0 {
			stem = fmt.Sprintf("%s (%d)", base, suffix+1)
		}
		name := stem
		if !directory {
			name += "." + extension
		}
		if directory {
			err = root.Mkdir(name, 0755)
		} else {
			var file *os.File
			file, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
			if err == nil {
				err = file.Close()
				if err != nil {
					_ = root.Remove(name)
				}
			}
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		s.mu.Lock()
		current := s.entries[id]
		if s.closed || current == nil || !current.directory || current.retired {
			closed := s.closed
			s.mu.Unlock()
			_ = root.Remove(name)
			if closed {
				return "", "", os.ErrClosed
			}
			return "", "", fmt.Errorf("目录授权无效")
		}
		key := rand.Text()
		s.registerEntry(&fileEntry{id: key, parentID: id, path: filepath.Join(parentPath, name), name: name, directory: directory, owned: true}, true)
		s.mu.Unlock()
		return stem, name, nil
	}
	return "", "", fmt.Errorf("输出文件重名过多，无法预留文件名")
}

// begin 创建文件写入事务
// 入参: ctx 取消Context, id 输出授权标识
// 返回: *fileWriter 事务写入器, error 创建错误
func (s *fileStore) begin(ctx context.Context, id string) (*fileWriter, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing || entry.path == "" {
		s.mu.Unlock()
		return nil, fmt.Errorf("输出授权无效")
	}
	if entry.readOnly {
		s.mu.Unlock()
		return nil, &guigo.BridgeError{Name: "NotAllowedError", Message: "文件为只读，无法写入"}
	}
	path := entry.path
	target := entry.saveTarget
	s.mu.Unlock()
	s.evictReadPoolPath(path)
	if target == nil {
		if linfo, lerr := os.Lstat(path); lerr == nil && linfo.Mode()&fs.ModeSymlink != 0 {
			return nil, &guigo.BridgeError{Name: "NotAllowedError", Message: "不支持直接覆盖符号链接，请另存为"}
		}
		var err error
		target, err = ofdgo.NewFileOutput(path)
		if err != nil {
			return nil, saveError(err)
		}
	}
	output, err := target.Begin(ctx)
	if err != nil {
		return nil, saveError(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = output.Abort()
		return nil, os.ErrClosed
	}
	current := s.entries[id]
	if current == nil || current != entry || current.directory || current.retired || current.removing || current.readOnly {
		s.mu.Unlock()
		_ = output.Abort()
		return nil, fmt.Errorf("输出授权无效")
	}
	if current.saveTarget == nil {
		current.saveTarget = target
	}
	writer := &fileWriter{id: rand.Text(), entryID: id, path: path, store: s, output: output}
	s.writers[writer.id] = writer
	s.mu.Unlock()
	return writer, nil
}

// committedFile 基于已提交文件条目登记挂接在其名下的只读临时读取描述
// 入参: id 已提交文件授权标识
// 返回: map[string]any 原生只读文件描述, error 登记错误
func (s *fileStore) committedFile(id string) (map[string]any, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	entry := s.entries[id]
	if entry == nil || entry.directory || entry.retired || entry.removing || entry.path == "" {
		s.mu.Unlock()
		return nil, fmt.Errorf("文件授权无效")
	}
	path, name := entry.path, entry.name
	s.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("文件类型不匹配")
	}
	size := info.Size()
	modified := info.ModTime().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	current := s.entries[id]
	if current == nil || current != entry || current.directory || current.retired || current.removing || current.path == "" {
		return nil, fmt.Errorf("文件授权无效")
	}
	current.size, current.modTime = size, modified
	fileID := rand.Text()
	s.registerEntry(&fileEntry{id: fileID, parentID: id, path: path, name: name, size: size, modTime: modified, readOnly: true}, false)
	return map[string]any{"nativeFile": fileID, "name": name, "size": size, "lastModified": modified, "url": "/__native/data/" + fileID, "temporary": true}, nil
}

// hasActiveHolder 判断授权标识是否仍被任一会话持有，调用方持有mu
// 入参: id 授权标识
// 返回: bool 是否存在活跃会话持有者
func (s *fileStore) hasActiveHolder(id string) bool {
	for _, holder := range s.holders {
		if holder == nil {
			continue
		}
		if holder.entries[id] != nil || holder.mainToken == id || holder.detectToken == id || holder.importToken == id {
			return true
		}
	}
	return false
}

// hasActiveWriter 判断授权标识是否仍存在未结束的写入事务，调用方持有mu
// 入参: id 授权标识
// 返回: bool 是否存在活跃写入事务
func (s *fileStore) hasActiveWriter(id string) bool {
	for _, writer := range s.writers {
		if writer != nil && writer.entryID == id {
			return true
		}
	}
	return false
}

// discardChild 精确按条目ID回滚未交付的子项授权并按条件清理本次新建的磁盘路径
// 入参: childID 子项授权标识, created 是否本次新建磁盘项
func (s *fileStore) discardChild(childID string, created bool) {
	if childID == "" {
		return
	}
	var files []*os.File
	var stops []func() bool
	var removeParentPath, removeName string
	var removeDir bool
	s.mu.Lock()
	entry := s.entries[childID]
	if entry == nil || entry.retired || entry.removing || entry.directory && entry.temporary || entry.reused {
		s.mu.Unlock()
		return
	}
	otherActive := entry.readers > 0 || entry.saveTarget != nil || len(s.children[childID]) > 0 || s.hasActiveHolder(childID) || s.hasActiveWriter(childID)
	canRemove := created && entry.owned && !otherActive && entry.path != "" && s.pathIndex[normalizePath(entry.path)] == childID
	if canRemove {
		parent := s.entries[entry.parentID]
		if parent != nil && parent.directory && !parent.retired && parent.path != "" && entry.name != "" {
			removeParentPath = parent.path
			removeName = entry.name
			removeDir = entry.directory
		}
	}
	if entry.directory {
		s.retireTree(entry, &files, &stops)
	} else {
		file, _, stop := s.retireEntry(entry)
		if file != nil {
			files = append(files, file)
		}
		if stop != nil {
			stops = append(stops, stop)
		}
	}
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, file := range files {
		_ = file.Close()
	}
	if removeParentPath != "" && removeName != "" {
		target := filepath.Join(removeParentPath, removeName)
		if removeDir {
			s.evictReadPoolPrefix(target)
		} else {
			s.evictReadPoolPath(target)
		}
		if root, err := os.OpenRoot(removeParentPath); err == nil {
			if removeDir {
				_ = root.RemoveAll(removeName)
			} else {
				_ = root.Remove(removeName)
			}
			_ = root.Close()
		}
	}
}

// remove 清理由当前窗口创建的目录子项
// 入参: id 目录授权标识, name 子项名称, recursive 是否递归删除
// 返回: error 删除错误
func (s *fileStore) remove(id, name string, recursive bool) error {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "/\\:") {
		return fmt.Errorf("文件名无效")
	}
	s.mu.Lock()
	parent := s.entries[id]
	if parent == nil || !parent.directory || parent.retired {
		s.mu.Unlock()
		return fmt.Errorf("目录授权无效")
	}
	parentPath := parent.path
	target := filepath.Join(parentPath, name)
	norm := normalizePath(target)
	entry := s.entries[s.pathIndex[norm]]
	if entry == nil || entry.retired || !entry.owned {
		s.mu.Unlock()
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("只能清理本次创建的输出")
	}
	if entry.removing {
		s.mu.Unlock()
		return fmt.Errorf("文件正在清理中")
	}
	var files []*os.File
	s.markRemovingTree(entry, recursive, &files)
	s.mu.Unlock()
	for _, file := range files {
		_ = file.Close()
	}
	if recursive {
		s.evictReadPoolPrefix(target)
	} else {
		s.evictReadPoolPath(target)
	}
	root, err := os.OpenRoot(parentPath)
	if err != nil {
		s.mu.Lock()
		s.unmarkRemovingTree(entry, recursive)
		s.mu.Unlock()
		return err
	}
	defer root.Close()
	if recursive {
		err = root.RemoveAll(name)
	} else {
		err = root.Remove(name)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.mu.Lock()
		s.unmarkRemovingTree(entry, recursive)
		s.mu.Unlock()
		return err
	}
	var retired []*os.File
	var stops []func() bool
	s.mu.Lock()
	if recursive {
		s.retireTree(entry, &retired, &stops)
	} else {
		file, _, stop := s.retireEntry(entry)
		if file != nil {
			retired = append(retired, file)
		}
		if stop != nil {
			stops = append(stops, stop)
		}
	}
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, file := range retired {
		_ = file.Close()
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// serve 提供窗口内资源，无范围请求时通过guigo.ServeStream零拷贝免落盘直通，不建立网络监听器
// 入参: w 响应写入器, r 资源请求
func (s *fileStore) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !strings.HasPrefix(r.URL.Path, "/__native/data/") || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/__native/data/")
	s.mu.Lock()
	entry := s.entries[id]
	name := ""
	if entry != nil && !entry.retired {
		name = entry.name
	} else if meta, ok := s.fontFiles[id]; ok {
		name = meta.name
	}
	s.mu.Unlock()
	reader, size, release, err := s.acquire(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Header.Get("Range") != "" || hasConditionalHeaders(r) {
		defer release()
		http.ServeContent(w, r, name, time.Time{}, io.NewSectionReader(reader, 0, size))
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		release()
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = guigo.ServeStream(w, http.StatusOK, newCallbackReadSeekCloser(io.NewSectionReader(reader, 0, size), func() error {
		release()
		return nil
	}))
}

// close 强制释放全部残留只读句柄、授权文件、打包槽位与未提交输出并清理临时目录
// 返回: error 清理错误
func (s *fileStore) close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	writers := s.writers
	entries := s.entries
	holders := s.holders
	s.writers = make(map[string]*fileWriter)
	s.entries = make(map[string]*fileEntry)
	s.fontFiles = make(map[string]fontFileMeta)
	s.pathIndex = make(map[string]string)
	s.children = make(map[string]map[string]struct{})
	s.holders = make(map[string]*fileHolder)
	var stops []func() bool
	var files []*os.File
	var packs []*packFileSlot
	seenFiles := make(map[*os.File]struct{})
	collectFile := func(f *os.File) {
		if f == nil {
			return
		}
		if _, dup := seenFiles[f]; dup {
			return
		}
		seenFiles[f] = struct{}{}
		files = append(files, f)
	}
	for _, entry := range entries {
		if entry.stop != nil {
			stops = append(stops, entry.stop)
			entry.stop = nil
		}
		entry.retired = true
		entry.data = nil
		collectFile(entry.file)
		entry.file = nil
	}
	for _, holder := range holders {
		if holder == nil {
			continue
		}
		if holder.pack != nil {
			packs = append(packs, holder.pack)
			holder.pack = nil
		}
		for _, entry := range holder.entries {
			if entry == nil {
				continue
			}
			entry.retired = true
			entry.data = nil
			collectFile(entry.file)
			entry.file = nil
		}
	}
	tempDir := s.temporary
	lockFile := s.lockFile
	cleanupCancel := s.cleanupCancel
	cleanupDone := s.cleanupDone
	pool := s.readPool
	s.lockFile = nil
	s.cleanupCancel = nil
	s.cleanupDone = nil
	s.mu.Unlock()
	if cleanupCancel != nil {
		cleanupCancel()
	}
	if cleanupDone != nil {
		<-cleanupDone
	}
	var err error
	if pool != nil {
		err = errors.Join(err, pool.close())
	}
	for _, writer := range writers {
		err = errors.Join(err, writer.Abort())
	}
	for _, stop := range stops {
		stop()
	}
	for _, pack := range packs {
		err = errors.Join(err, pack.close())
	}
	for _, file := range files {
		err = errors.Join(err, file.Close())
	}
	unlockTempDir(lockFile)
	return errors.Join(err, os.RemoveAll(tempDir))
}

// Write 追加输出数据
// 入参: data 输出数据
// 返回: int 写入字节数, error 写入错误
func (w *fileWriter) Write(data []byte) (int, error) {
	n, err := w.output.Write(data)
	return n, saveError(err)
}

// Close 同步并替换目标文件，提交前后同步逐出只读句柄池防Windows文件锁与脏缓存
// 返回: error 提交错误
func (w *fileWriter) Close() error {
	defer w.release()
	w.store.evictReadPoolPath(w.path)
	if err := w.output.Commit(); err != nil {
		return saveError(errors.Join(err, w.output.Abort()))
	}
	w.store.evictReadPoolPath(w.path)
	return nil
}

// Abort 删除未提交的临时输出
// 返回: error 清理错误
func (w *fileWriter) Abort() error {
	defer w.release()
	return saveError(w.output.Abort())
}

// release 移除已结束的写入事务
func (w *fileWriter) release() {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	delete(w.store.writers, w.id)
}

// readAt 按需切换打包槽位文件并读取指定区间数据
// 入参: id 文件授权标识, data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取或切换错误
func (p *packFileSlot) readAt(id string, data []byte, offset int64) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.id != id || p.reader == nil {
		if p.release != nil {
			_ = p.release()
			p.release = nil
			p.reader = nil
			p.id = ""
		}
		reader, _, release, err := p.store.acquire(id)
		if err != nil {
			return 0, err
		}
		p.id = id
		p.reader = reader
		p.release = release
	}
	return p.reader.ReadAt(data, offset)
}

// close 释放打包槽位当前持有的文件句柄
// 返回: error 关闭错误
func (p *packFileSlot) close() error {
	p.mu.Lock()
	release := p.release
	p.release = nil
	p.reader = nil
	p.id = ""
	p.mu.Unlock()
	if release != nil {
		return release()
	}
	return nil
}

// ReadAt 从共享打包槽位读取指定位置的数据
// 入参: data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取错误
func (r packSlotReader) ReadAt(data []byte, offset int64) (int, error) {
	return r.slot.readAt(r.id, data, offset)
}

// nowTime 返回当前时间戳，支持测试注入虚拟时钟
// 返回: time.Time 当前时间
func (p *readFilePool) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// pushFrontLocked 将节点插入LRU链表表头，调用方持有mu
// 入参: entry 待插入节点
func (p *readFilePool) pushFrontLocked(entry *readPoolEntry) {
	entry.prev = nil
	entry.next = p.head
	if p.head != nil {
		p.head.prev = entry
	} else {
		p.tail = entry
	}
	p.head = entry
}

// removeNodeLocked 将节点从LRU链表摘除，调用方持有mu
// 入参: entry 待摘除节点
func (p *readFilePool) removeNodeLocked(entry *readPoolEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else if p.head == entry {
		p.head = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else if p.tail == entry {
		p.tail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

// moveToFrontLocked 将已入链节点移至表头，调用方持有mu
// 入参: entry 目标节点
func (p *readFilePool) moveToFrontLocked(entry *readPoolEntry) {
	if p.head == entry {
		return
	}
	p.removeNodeLocked(entry)
	p.pushFrontLocked(entry)
}

// isExpiredLocked 判断空闲条目是否达到空闲TTL或绝对存活上限，调用方持有mu
// 入参: entry 句柄节点, now 当前时间
// 返回: bool 是否已过期
func (p *readFilePool) isExpiredLocked(entry *readPoolEntry, now time.Time) bool {
	if p.idleTTL > 0 && now.Sub(entry.lastUsed) >= p.idleTTL {
		return true
	}
	if p.maxAge > 0 && !entry.openedAt.IsZero() && now.Sub(entry.openedAt) >= p.maxAge {
		return true
	}
	return false
}

// expireAtLocked 计算空闲条目的最早到期时刻，调用方持有mu
// 入参: entry 句柄节点
// 返回: time.Time 最早到期时间，零值表示不自动过期
func (p *readFilePool) expireAtLocked(entry *readPoolEntry) time.Time {
	var deadline time.Time
	if p.idleTTL > 0 {
		deadline = entry.lastUsed.Add(p.idleTTL)
	}
	if p.maxAge > 0 && !entry.openedAt.IsZero() {
		ageDeadline := entry.openedAt.Add(p.maxAge)
		if deadline.IsZero() || ageDeadline.Before(deadline) {
			deadline = ageDeadline
		}
	}
	return deadline
}

// evictIdleLocked 清理全部超时空闲条目与超容量尾部空闲条目，收集待锁外关闭句柄，调用方持有mu
// 入参: now 当前时间
// 返回: []*os.File 待锁外关闭的文件句柄列表
func (p *readFilePool) evictIdleLocked(now time.Time) []*os.File {
	var toClose []*os.File
	for node := p.tail; node != nil; {
		prev := node.prev
		if node.refs == 0 && p.isExpiredLocked(node, now) {
			delete(p.entries, node.key)
			p.removeNodeLocked(node)
			node.evicted = true
			if node.file != nil {
				toClose = append(toClose, node.file)
				node.file = nil
			}
		}
		node = prev
	}
	for len(p.entries) > p.maxEntries {
		victim := p.tail
		for victim != nil && victim.refs > 0 {
			victim = victim.prev
		}
		if victim == nil {
			break
		}
		delete(p.entries, victim.key)
		p.removeNodeLocked(victim)
		victim.evicted = true
		if victim.file != nil {
			toClose = append(toClose, victim.file)
			victim.file = nil
		}
	}
	return toClose
}

// scheduleTimerLocked 按最旧空闲条目的最早到期时间调度或停止后台清理定时器，调用方持有mu
// 入参: now 当前时间
func (p *readFilePool) scheduleTimerLocked(now time.Time) {
	if p.closed || (p.idleTTL <= 0 && p.maxAge <= 0) {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		return
	}
	var earliest time.Time
	for node := p.tail; node != nil; node = node.prev {
		if node.refs == 0 {
			deadline := p.expireAtLocked(node)
			if !deadline.IsZero() && (earliest.IsZero() || deadline.Before(earliest)) {
				earliest = deadline
			}
		}
	}
	if earliest.IsZero() {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		return
	}
	delay := earliest.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if p.timer == nil {
		p.timer = time.AfterFunc(delay, p.cleanupExpired)
		return
	}
	p.timer.Reset(delay)
}

// cleanupExpired 定期回收达到空闲TTL的池化只读句柄并重调度下一次清理
func (p *readFilePool) cleanupExpired() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	now := p.nowTime()
	toClose := p.evictIdleLocked(now)
	p.scheduleTimerLocked(now)
	p.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

// acquire 从有界LRU池借用或锁外打开只读常规文件句柄，返回支持并发无锁ReadAt的句柄与幂等归还回调
// 入参: path 目标文件路径
// 返回: io.ReaderAt 只读随机读取器, int64 文件字节数, func() error 归还回调, error 打开或类型错误
func (p *readFilePool) acquire(path string) (io.ReaderAt, int64, func() error, error) {
	key := normalizePath(path)
	now := p.nowTime()
	var expiredClose []*os.File
	var gen uint64
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, 0, nil, os.ErrClosed
	}
	if entry := p.entries[key]; entry != nil && !entry.evicted && entry.file != nil {
		if entry.refs == 0 && p.isExpiredLocked(entry, now) {
			delete(p.entries, key)
			p.removeNodeLocked(entry)
			entry.evicted = true
			expiredClose = append(expiredClose, entry.file)
			entry.file = nil
		} else {
			entry.refs++
			entryFile, entrySize, entryModTime := entry.file, entry.size, entry.modTime
			p.mu.Unlock()
			if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() == entrySize && st.ModTime().UnixMilli() == entryModTime {
				p.mu.Lock()
				if !entry.evicted && !p.closed {
					entry.lastUsed = now
					p.moveToFrontLocked(entry)
				}
				p.mu.Unlock()
				var once sync.Once
				var relErr error
				return entryFile, entrySize, func() error {
					once.Do(func() { relErr = p.release(entry) })
					return relErr
				}, nil
			}
			p.mu.Lock()
			if p.entries[key] == entry {
				delete(p.entries, key)
				p.removeNodeLocked(entry)
				entry.evicted = true
			}
			p.mu.Unlock()
			_ = p.release(entry)
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return nil, 0, nil, os.ErrClosed
			}
		}
	}
	gen = p.evictGen
	hook := p.onOpenHook
	p.mu.Unlock()
	for _, f := range expiredClose {
		_ = f.Close()
	}
	if hook != nil {
		hook()
	}
	file, err := basefile.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, nil, fmt.Errorf("文件类型不匹配")
	}
	size := info.Size()
	modTime := info.ModTime().UnixMilli()
	now = p.nowTime()
	var toClose []*os.File
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = file.Close()
		return nil, 0, nil, os.ErrClosed
	}
	if p.evictGen != gen {
		p.mu.Unlock()
		var once sync.Once
		var closeErr error
		return file, size, func() error {
			once.Do(func() { closeErr = file.Close() })
			return closeErr
		}, nil
	}
	if existing := p.entries[key]; existing != nil && !existing.evicted && existing.file != nil {
		if (existing.refs == 0 && p.isExpiredLocked(existing, now)) || existing.size != size || existing.modTime != modTime {
			delete(p.entries, key)
			p.removeNodeLocked(existing)
			existing.evicted = true
			if existing.refs == 0 {
				toClose = append(toClose, existing.file)
				existing.file = nil
			}
		} else {
			existing.refs++
			existing.lastUsed = now
			p.moveToFrontLocked(existing)
			existingFile, existingSize := existing.file, existing.size
			p.mu.Unlock()
			_ = file.Close()
			var once sync.Once
			var relErr error
			return existingFile, existingSize, func() error {
				once.Do(func() { relErr = p.release(existing) })
				return relErr
			}, nil
		}
	}
	entry := &readPoolEntry{
		key:      key,
		path:     path,
		file:     file,
		size:     size,
		modTime:  modTime,
		refs:     1,
		openedAt: now,
		lastUsed: now,
	}
	p.entries[key] = entry
	p.pushFrontLocked(entry)
	toClose = append(toClose, p.evictIdleLocked(now)...)
	p.scheduleTimerLocked(now)
	p.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
	var once sync.Once
	var relErr error
	return file, size, func() error {
		once.Do(func() { relErr = p.release(entry) })
		return relErr
	}, nil
}

// release 递减只读句柄引用计数，若已逐出或关闭则立即关闭底层文件，否则触发容量与TTL维护
// 入参: entry 句柄节点
// 返回: error 关闭错误
func (p *readFilePool) release(entry *readPoolEntry) error {
	if entry == nil {
		return nil
	}
	var toClose []*os.File
	p.mu.Lock()
	if entry.refs > 0 {
		entry.refs--
	}
	now := p.nowTime()
	entry.lastUsed = now
	if entry.refs == 0 && (entry.evicted || p.closed) {
		if entry.file != nil {
			toClose = append(toClose, entry.file)
			entry.file = nil
		}
	} else if !p.closed {
		toClose = append(toClose, p.evictIdleLocked(now)...)
		p.scheduleTimerLocked(now)
	}
	p.mu.Unlock()
	var err error
	for _, f := range toClose {
		err = errors.Join(err, f.Close())
	}
	return err
}

// evictPath 同步逐出指定路径的池化只读句柄，无在途读取时立即关闭文件防止Windows文件占用锁死
// 入参: path 目标文件路径
func (p *readFilePool) evictPath(path string) {
	if p == nil || path == "" {
		return
	}
	key := normalizePath(path)
	var closeFile *os.File
	p.mu.Lock()
	p.evictGen++
	if entry := p.entries[key]; entry != nil {
		delete(p.entries, key)
		p.removeNodeLocked(entry)
		entry.evicted = true
		if entry.refs == 0 && entry.file != nil {
			closeFile = entry.file
			entry.file = nil
		}
		p.scheduleTimerLocked(p.nowTime())
	}
	p.mu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

// evictPrefix 同步逐出指定目录路径及其全部子路径的池化只读句柄
// 入参: dirPath 目标目录路径
func (p *readFilePool) evictPrefix(dirPath string) {
	if p == nil || dirPath == "" {
		return
	}
	dirKey := normalizePath(dirPath)
	prefix := dirKey
	sep := string(filepath.Separator)
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	var toClose []*os.File
	p.mu.Lock()
	p.evictGen++
	for k, entry := range p.entries {
		if k != dirKey && !strings.HasPrefix(k, prefix) {
			continue
		}
		delete(p.entries, k)
		p.removeNodeLocked(entry)
		entry.evicted = true
		if entry.refs == 0 && entry.file != nil {
			toClose = append(toClose, entry.file)
			entry.file = nil
		}
	}
	p.scheduleTimerLocked(p.nowTime())
	p.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

// close 关闭只读句柄缓存池并强制释放全部在池与在途文件句柄
// 返回: error 关闭错误
func (p *readFilePool) close() error {
	if p == nil {
		return nil
	}
	var toClose []*os.File
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	for k, entry := range p.entries {
		delete(p.entries, k)
		entry.evicted = true
		if entry.file != nil {
			toClose = append(toClose, entry.file)
			entry.file = nil
		}
	}
	p.head = nil
	p.tail = nil
	p.mu.Unlock()
	var err error
	for _, f := range toClose {
		err = errors.Join(err, f.Close())
	}
	return err
}

// WriteFile 将内存字节流式原子写入已授权目录，自动冲突重命名并逐出只读句柄池
// 入参: relName 期望文件名, data 待写入字节数据
// 返回: string 最终文件名, int64 写入字节数, error 写入或提交错误
func (w *dirStreamWriter) WriteFile(relName string, data []byte) (string, int64, error) {
	finalName, wc, err := w.OpenWriter(relName)
	if err != nil {
		return "", 0, err
	}
	n, writeErr := wc.Write(data)
	if writeErr != nil {
		if aborter, ok := wc.(interface{ Abort() error }); ok {
			_ = aborter.Abort()
		} else {
			_ = wc.Close()
		}
		return "", 0, writeErr
	}
	if closeErr := wc.Close(); closeErr != nil {
		return "", 0, closeErr
	}
	return finalName, int64(n), nil
}

// OpenWriter 在已授权目录内独占预留无冲突文件名并返回原子提交的流式写入器
// 入参: relName 期望文件名
// 返回: string 最终文件名, io.WriteCloser 流式写入器, error 授权、预留或创建错误
func (w *dirStreamWriter) OpenWriter(relName string) (string, io.WriteCloser, error) {
	if w == nil || w.store == nil || w.dirID == "" || w.dirPath == "" {
		return "", nil, fmt.Errorf("目录授权无效")
	}
	w.store.mu.Lock()
	closed := w.store.closed
	entry := w.store.entries[w.dirID]
	valid := !closed && entry != nil && entry.directory && !entry.retired && !entry.removing && entry.path == w.dirPath
	w.store.mu.Unlock()
	if closed {
		return "", nil, os.ErrClosed
	}
	if !valid {
		return "", nil, fmt.Errorf("目录授权无效")
	}
	base, ext := sanitizeDirFileName(relName)
	root, err := os.OpenRoot(w.dirPath)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	w.mu.Lock()
	var finalName string
	perm := os.FileMode(0644)
	for n := 1; n <= maxReserveAttempts; n++ {
		candidate := base + ext
		if n > 1 {
			candidate = fmt.Sprintf("%s_%d%s", base, n, ext)
		}
		lower := strings.ToLower(candidate)
		if _, dup := w.used[lower]; dup {
			continue
		}
		placeholder, openErr := root.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
		if errors.Is(openErr, os.ErrExist) {
			continue
		}
		if openErr != nil {
			w.mu.Unlock()
			return "", nil, openErr
		}
		if info, statErr := placeholder.Stat(); statErr == nil {
			if modePerm := info.Mode().Perm(); modePerm != 0 {
				perm = modePerm
			}
		}
		if closeErr := placeholder.Close(); closeErr != nil {
			_ = root.Remove(candidate)
			w.mu.Unlock()
			return "", nil, closeErr
		}
		w.used[lower] = struct{}{}
		finalName = candidate
		break
	}
	w.mu.Unlock()
	if finalName == "" {
		return "", nil, fmt.Errorf("输出文件重名过多，无法预留文件名")
	}
	targetPath := filepath.Join(w.dirPath, finalName)
	tmpFile, err := os.CreateTemp(w.dirPath, ".ofdgo-stream-*")
	if err != nil {
		_ = os.Remove(targetPath)
		return "", nil, err
	}
	return finalName, &dirStreamFileWriter{
		store:      w.store,
		targetPath: targetPath,
		tmpPath:    tmpFile.Name(),
		file:       tmpFile,
		bw:         bufio.NewWriterSize(tmpFile, dirStreamWriteBufBytes),
		perm:       perm,
	}, nil
}

// Write 将字节追加到临时缓冲文件
// 入参: p 待写入字节切片
// 返回: int 写入字节数, error 写入错误
func (w *dirStreamFileWriter) Write(p []byte) (int, error) {
	if w.closed || w.bw == nil {
		return 0, os.ErrClosed
	}
	n, err := w.bw.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 刷盘并关闭临时句柄，同步逐出只读句柄池后原子重命名替换占位文件
// 返回: error 刷盘、关闭或提交错误
func (w *dirStreamFileWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	flushErr := w.bw.Flush()
	var chmodErr error
	var syncErr error
	if flushErr == nil {
		perm := w.perm
		if perm == 0 {
			perm = 0644
		}
		chmodErr = w.file.Chmod(perm)
		syncErr = w.file.Sync()
	}
	closeErr := w.file.Close()
	w.bw = nil
	w.file = nil
	if err := errors.Join(flushErr, chmodErr, syncErr, closeErr); err != nil {
		_ = os.Remove(w.tmpPath)
		_ = os.Remove(w.targetPath)
		return err
	}
	w.store.evictReadPoolPath(w.targetPath)
	if err := basefile.Replace(w.tmpPath, w.targetPath); err != nil {
		_ = os.Remove(w.tmpPath)
		_ = os.Remove(w.targetPath)
		return err
	}
	w.store.evictReadPoolPath(w.targetPath)
	return nil
}

// Abort 中止写入并清理临时文件与占位文件
// 返回: error 清理错误
func (w *dirStreamFileWriter) Abort() error {
	if w.closed {
		return nil
	}
	w.closed = true
	var closeErr error
	if w.file != nil {
		closeErr = w.file.Close()
		w.file = nil
	}
	w.bw = nil
	_ = os.Remove(w.tmpPath)
	w.store.evictReadPoolPath(w.targetPath)
	_ = os.Remove(w.targetPath)
	return closeErr
}
