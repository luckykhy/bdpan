// Package webdavsrv 把网盘/仓库包装成 WebDAV 文件系统,
// 供 x/net/webdav Handler 使用(供 RaiDrive 等客户端挂载盘符)。
// 通用层只依赖 Backend 接口,不认具体数据源;各家差异通过能力位表达。
package webdavsrv

import (
	"context"
	"encoding/xml"
	"fmt"
	"mime"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bdpan/internal/webdavsrv/webdav"
)

// DavFS 是 webdav.FileSystem 的通用实现:缓存/watchdog/预取与数据源无关,
// 数据操作全部下沉到 Backend。WebDAV 路径 (/a/b) 映射到后端路径 (Root + /a/b)。
type DavFS struct {
	backend Backend
	Root    string // 后端上的根目录,默认 "/"
	TTL     time.Duration
	TmpDir  string // PUT 写入的本地缓冲目录

	// watchdog 探测间隔:云盘 30s,API 主机(GitHub/Gitee/OneDrive/华为)放宽到 5min。
	WatchdogInterval time.Duration

	mu         sync.Mutex
	cache      map[string]*dirCacheEntry // key: 后端目录路径
	dlinks     map[string]*dlinkEntry    // key: 后端文件路径
	expired    atomic.Bool               // 凭据失效: 根目录显示虚拟提示文件
	expName    string                    // 提示文件名(来自后端 ExpiredHint)
	expContent []byte                    // 提示文件内容

	// 容量缓存: 根目录 PROPFIND 注入 quota 属性用,避免每次客户端探测都打后端。
	quotaMu      sync.Mutex
	quota        *Quota
	quotaExpires time.Time
	quotaTTL     time.Duration

	// 跨请求段缓存: 客户端把文件拆成多次 Range 请求时共享已下载的段。
	segCache *segCache
}

type dirCacheEntry struct {
	entries []Entry
	expires time.Time
}

type dlinkEntry struct {
	dl      *Download
	expires time.Time
}

// NewDavFS 创建文件系统并准备临时目录。
func NewDavFS(backend Backend, root string, ttl time.Duration, tmpDir string) (*DavFS, error) {
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	return &DavFS{
		backend:          backend,
		Root:             path.Clean("/" + root),
		TTL:              ttl,
		TmpDir:           tmpDir,
		WatchdogInterval: 30 * time.Second,
		quotaTTL:         10 * time.Minute,
		cache:            map[string]*dirCacheEntry{},
		dlinks:           map[string]*dlinkEntry{},
		segCache:         newSegCache(segCacheLimit),
	}, nil
}

// StartWatchdog 启动自检: 每 WatchdogInterval 探测一次连通性,
// 连续 3 次失败则清空全部缓存(下次访问自动重建)。
// 返回一个停止函数(服务退出时调用)。
func (fs *DavFS) StartWatchdog() (stop func()) {
	interval := fs.WatchdogInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	fails := 0
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
			err := fs.backend.Probe(pctx)
			pcancel()
			if err == nil {
				fails = 0
				continue
			}
			fails++
			fmt.Fprintf(os.Stderr, "[watchdog] 探测失败(%d/3): %v\n", fails, err)
			if fails >= 3 {
				fs.invalidateDir()
				fails = 0
				fmt.Fprintln(os.Stderr, "[watchdog] 连续失败,已清空全部缓存")
			}
		}
	}()
	return cancel
}

// netPath 把 WebDAV 路径映射为后端路径。
func (fs *DavFS) netPath(davPath string) string {
	return path.Clean(fs.Root + "/" + strings.TrimPrefix(path.Clean("/"+davPath), "/"))
}

// listDir 列出后端目录(带 TTL 缓存)。
// 后端实现 AuthExpiredReporter 时,凭据失效的根目录降级为虚拟提示文件
// (点开盘符即可看到恢复方法)。
func (fs *DavFS) listDir(ctx context.Context, netDir string) ([]Entry, error) {
	fs.mu.Lock()
	if e, ok := fs.cache[netDir]; ok && time.Now().Before(e.expires) {
		entries := e.entries
		fs.mu.Unlock()
		return entries, nil
	}
	fs.mu.Unlock()

	entries, err := fs.backend.List(netDir)
	if err != nil {
		if rep, ok := fs.backend.(AuthExpiredReporter); ok && rep.IsAuthExpired(err) {
			name, content := rep.ExpiredHint()
			fs.expired.Store(true)
			fs.mu.Lock()
			fs.expName = name
			fs.expContent = content
			fake := []Entry{{Name: name, Size: int64(len(content)), Mtime: time.Now()}}
			fs.cache[netDir] = &dirCacheEntry{entries: fake, expires: time.Now().Add(fs.TTL)}
			fs.mu.Unlock()
			return fake, nil
		}
		return nil, err
	}
	fs.expired.Store(false)
	fs.mu.Lock()
	fs.cache[netDir] = &dirCacheEntry{entries: entries, expires: time.Now().Add(fs.TTL)}
	fs.mu.Unlock()
	return entries, nil
}

// entry 取单个路径的条目信息;根目录返回虚拟条目。
func (fs *DavFS) entry(ctx context.Context, netPath string) (*Entry, error) {
	if path.Clean(netPath) == "/" {
		return &Entry{Name: "/", IsDir: true, Mtime: time.Now()}, nil
	}
	parent, base := path.Split(path.Clean(netPath))
	entries, err := fs.listDir(ctx, path.Clean(parent))
	if err != nil {
		return nil, err
	}
	want := path.Clean(base)
	for i := range entries {
		if entries[i].Name == want {
			e := entries[i]
			return &e, nil
		}
	}
	return nil, &os.PathError{Op: "stat", Path: netPath, Err: os.ErrNotExist}
}

// resolveDownload 取文件下载直链(带缓存,有效期由 Download.TTL 决定)。
func (fs *DavFS) resolveDownload(ctx context.Context, netFile string) (*Download, error) {
	fs.mu.Lock()
	if e, ok := fs.dlinks[netFile]; ok && time.Now().Before(e.expires) {
		dl := e.dl
		fs.mu.Unlock()
		return dl, nil
	}
	fs.mu.Unlock()
	dl, err := fs.backend.ResolveDownload(netFile)
	if err != nil {
		return nil, err
	}
	ttl := dl.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	fs.mu.Lock()
	fs.dlinks[netFile] = &dlinkEntry{dl: dl, expires: time.Now().Add(ttl)}
	fs.mu.Unlock()
	return dl, nil
}

// invalidateDir 主动失效目录缓存(写操作后调用)。
// dir 为空串时清空全部缓存。
func (fs *DavFS) invalidateDir(dirs ...string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(dirs) == 0 {
		fs.cache = map[string]*dirCacheEntry{}
		fs.dlinks = map[string]*dlinkEntry{}
		return
	}
	for _, d := range dirs {
		delete(fs.cache, d)
	}
}

// invalidateDlink 失效单个文件的下载直链缓存。
func (fs *DavFS) invalidateDlink(netFile string) {
	fs.mu.Lock()
	delete(fs.dlinks, netFile)
	fs.mu.Unlock()
}

// cachedQuota 返回带 TTL 缓存的容量;后端不支持 QuotaBackend 或取不到时返回 nil(不注入属性)。
func (fs *DavFS) cachedQuota(ctx context.Context) *Quota {
	qb, ok := fs.backend.(QuotaBackend)
	if !ok {
		return nil
	}
	ttl := fs.quotaTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	fs.quotaMu.Lock()
	defer fs.quotaMu.Unlock()
	if fs.quota != nil && time.Now().Before(fs.quotaExpires) {
		return fs.quota
	}
	q, err := qb.Quota(ctx)
	if err != nil || q == nil {
		return fs.quota // 取失败时沿用旧值(可能为 nil),不阻断 PROPFIND
	}
	fs.quota = q
	fs.quotaExpires = time.Now().Add(ttl)
	return q
}

// rootQuotaDeadProps 为根目录构造 RFC 4331 quota 属性;无容量信息时返回 nil。
func (fs *DavFS) rootQuotaDeadProps(ctx context.Context) map[xml.Name]webdav.Property {
	q := fs.cachedQuota(ctx)
	if q == nil {
		return nil
	}
	mk := func(local string, v int64) (xml.Name, webdav.Property) {
		n := xml.Name{Space: "DAV:", Local: local}
		return n, webdav.Property{XMLName: n, InnerXML: []byte(strconv.FormatInt(v, 10))}
	}
	nu, pu := mk("quota-used-bytes", q.Used)
	na, pa := mk("quota-available-bytes", q.Available)
	return map[xml.Name]webdav.Property{nu: pu, na: pa}
}

// ------ webdav.FileSystem 接口实现 ------

// Mkdir 实现 webdav.FileSystem。
func (fs *DavFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	net := fs.netPath(name)
	if net == "/" {
		return os.ErrExist
	}
	if _, err := fs.entry(ctx, net); err == nil {
		return &os.PathError{Op: "mkdir", Path: name, Err: os.ErrExist}
	}
	if err := fs.backend.Mkdir(net); err != nil {
		return err
	}
	fs.invalidateDir(path.Dir(net))
	return nil
}

// OpenFile 实现 webdav.FileSystem。
func (fs *DavFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	net := fs.netPath(name)
	writeMode := flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0

	if writeMode {
		if path.Clean(net) == "/" {
			return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrPermission}
		}
		// 确保父目录存在(RaiDrive 复制文件时通常先建好,但保险起见)
		if err := fs.backend.Mkdir(path.Dir(net)); err != nil {
			return nil, err
		}
		return newWriteFile(fs, net)
	}

	e, err := fs.entry(ctx, net)
	if err != nil {
		return nil, err
	}
	if e.IsDir {
		df, err := newDirFile(fs, net, e)
		if err != nil {
			return nil, err
		}
		// 根目录注入真实容量属性(RFC 4331),供支持 quota 的客户端显示正确盘符大小。
		if path.Clean(net) == "/" {
			df.deadProps = fs.rootQuotaDeadProps(ctx)
		}
		return df, nil
	}
	// 凭据失效时,虚拟提示文件由服务端直接提供内容
	if fs.expired.Load() && baseName(net) == fs.expName {
		fs.mu.Lock()
		name, content := fs.expName, fs.expContent
		fs.mu.Unlock()
		return newStaticFile(name, content, e.Mtime), nil
	}
	return newReadFile(fs, net, e)
}

// RemoveAll 实现 webdav.FileSystem。
func (fs *DavFS) RemoveAll(ctx context.Context, name string) error {
	net := fs.netPath(name)
	if path.Clean(net) == "/" {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrPermission}
	}
	if err := fs.backend.Delete(net); err != nil {
		return err
	}
	fs.invalidateDir()
	fs.segCache.invalidatePath(net)
	return nil
}

// Rename 实现 webdav.FileSystem。
func (fs *DavFS) Rename(ctx context.Context, oldName, newName string) error {
	if err := fs.backend.Move(fs.netPath(oldName), fs.netPath(newName)); err != nil {
		return err
	}
	fs.invalidateDir()
	fs.segCache.invalidatePath(fs.netPath(oldName))
	return nil
}

// Stat 实现 webdav.FileSystem。
func (fs *DavFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	e, err := fs.entry(ctx, fs.netPath(name))
	if err != nil {
		return nil, err
	}
	return entryFileInfo(e), nil
}

// entryFileInfo 把通用条目转成 os.FileInfo。
func entryFileInfo(e *Entry) os.FileInfo {
	name := e.Name
	if name == "" {
		name = "/"
	}
	return &fileInfo{
		name:  name,
		size:  e.Size,
		isDir: e.IsDir,
		mtime: e.Mtime,
	}
}

// fileInfo 实现 os.FileInfo。
type fileInfo struct {
	name  string
	size  int64
	isDir bool
	mtime time.Time
}

func (fi *fileInfo) Name() string       { return fi.name }
func (fi *fileInfo) Size() int64        { return fi.size }
func (fi *fileInfo) IsDir() bool        { return fi.isDir }
func (fi *fileInfo) ModTime() time.Time { return fi.mtime }
func (fi *fileInfo) Sys() any           { return nil }
func (fi *fileInfo) Mode() os.FileMode {
	if fi.isDir {
		return os.ModeDir | 0o755
	}
	return 0o644
}

// ContentType 实现 webdav 的 ContentTyper 接口。
// 必须实现: 否则 x/net/webdav 对 mime 未知的扩展名会真的打开文件嗅探,
// 导致 PROPFIND 目录列表触发网络下载。
func (fi *fileInfo) ContentType(ctx context.Context) (string, error) {
	if ct := mime.TypeByExtension(path.Ext(fi.name)); ct != "" {
		return ct, nil
	}
	return "application/octet-stream", nil
}
