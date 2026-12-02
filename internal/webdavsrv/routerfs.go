package webdavsrv

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"sort"
	"time"

	"bdpan/internal/webdavsrv/webdav"
)

// RouterFS 是 provider 无关的多后端挂载路由层:实现 webdav.FileSystem,
// 按路径首段把请求分发到对应的子文件系统(通常是各家 *DavFS)。
//
//	/baidu/...  → mounts["baidu"]
//	/gitee/...  → mounts["gitee"]
//
// 虚拟根 "/" 只读:它只列出已挂载的后端名,不支持在其下新建/删除/改名
// (那等于凭空造一个后端,不属于文件系统该做的事)。
// RouterFS 不认识任何具体家,新后端只要挂进 mounts 即可,零改本文件。
type RouterFS struct {
	mounts map[string]webdav.FileSystem
	names  []string // 稳定顺序,供根目录列表
}

// NewRouterFS 用给定的后端集合构造路由层。names 决定根目录列出顺序;
// 未在 mounts 中出现的 name 会被忽略。
func NewRouterFS(mounts map[string]webdav.FileSystem, names []string) *RouterFS {
	var kept []string
	seen := map[string]bool{}
	for _, n := range names {
		if _, ok := mounts[n]; ok && !seen[n] {
			kept = append(kept, n)
			seen[n] = true
		}
	}
	sort.Strings(kept) // 稳定、可预期
	return &RouterFS{mounts: mounts, names: kept}
}

// Mounts 返回已挂载的后端名(排序)。
func (r *RouterFS) Mounts() []string { return append([]string(nil), r.names...) }

// split 把 WebDAV 路径拆成 (后端名, 后端内路径)。
// "/" → ("", "/", true 表示根)。命中已挂载后端 → (name, rest, false)。
// 首段不是任何后端 → (name, "", false) 且 name 非空,调用方据此判不存在。
func (r *RouterFS) split(name string) (provider, rest string, isRoot bool) {
	name = path.Clean("/" + name)
	if name == "/" {
		return "", "/", true
	}
	trimmed := name[1:] // 去掉前导 /
	i := indexByte(trimmed, '/')
	if i < 0 {
		return trimmed, "/", false
	}
	return trimmed[:i], path.Clean("/" + trimmed[i:]), false
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

// resolve 找到 name 对应的子文件系统与其内部路径。
// 根路径 ("/") 返回 (nil, "", true)。未知后端返回 ok=false。
func (r *RouterFS) resolve(name string) (fs webdav.FileSystem, rest string, isRoot, ok bool) {
	provider, rest, isRoot := r.split(name)
	if isRoot {
		return nil, "/", true, true
	}
	fs, ok = r.mounts[provider]
	return fs, rest, false, ok
}

// Stat 实现 webdav.FileSystem。
func (r *RouterFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	fs, rest, isRoot, ok := r.resolve(name)
	if !ok {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrNotExist}
	}
	if isRoot {
		return rootInfo{}, nil
	}
	return fs.Stat(ctx, rest)
}

// OpenFile 实现 webdav.FileSystem。
func (r *RouterFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	fs, rest, isRoot, ok := r.resolve(name)
	if !ok {
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	}
	if isRoot {
		// 根只读:写模式直接拒绝
		if flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0 {
			return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrPermission}
		}
		return &rootDir{names: r.names}, nil
	}
	return fs.OpenFile(ctx, rest, flag, perm)
}

// Mkdir 实现 webdav.FileSystem:禁止在根下直接建目录(那等于新建后端)。
func (r *RouterFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	fs, rest, isRoot, ok := r.resolve(name)
	if isRoot {
		return &os.PathError{Op: "mkdir", Path: name, Err: os.ErrPermission}
	}
	if !ok {
		return &os.PathError{Op: "mkdir", Path: name, Err: os.ErrNotExist}
	}
	// 后端内的根(如 "/baidu" 归一为 rest="/")也不允许再建
	if path.Clean(rest) == "/" {
		return &os.PathError{Op: "mkdir", Path: name, Err: os.ErrPermission}
	}
	return fs.Mkdir(ctx, rest, perm)
}

// RemoveAll 实现 webdav.FileSystem:禁止删除整个后端目录。
func (r *RouterFS) RemoveAll(ctx context.Context, name string) error {
	fs, rest, isRoot, ok := r.resolve(name)
	if isRoot {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrPermission}
	}
	if !ok {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrNotExist}
	}
	if path.Clean(rest) == "/" {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrPermission}
	}
	return fs.RemoveAll(ctx, rest)
}

// Rename 实现 webdav.FileSystem:源与目标必须落在同一个后端内,且不得触及后端根。
func (r *RouterFS) Rename(ctx context.Context, oldName, newName string) error {
	oFS, oRest, oRoot, oOK := r.resolve(oldName)
	nFS, nRest, nRoot, nOK := r.resolve(newName)
	if oRoot || nRoot {
		return &os.PathError{Op: "rename", Path: oldName, Err: os.ErrPermission}
	}
	if !oOK || !nOK {
		return &os.PathError{Op: "rename", Path: oldName, Err: os.ErrNotExist}
	}
	if oFS != nFS {
		return &os.PathError{Op: "rename", Path: oldName, Err: errCrossProviderRename}
	}
	if path.Clean(oRest) == "/" || path.Clean(nRest) == "/" {
		return &os.PathError{Op: "rename", Path: oldName, Err: os.ErrPermission}
	}
	return oFS.Rename(ctx, oRest, nRest)
}

var errCrossProviderRename = errors.New("跨后端改名不支持(请在客户端里复制而非移动)")

// ------ 虚拟根:只读目录,列出已挂载后端名 ------

type rootInfo struct{}

func (rootInfo) Name() string       { return "/" }
func (rootInfo) Size() int64        { return 0 }
func (rootInfo) Mode() os.FileMode  { return os.ModeDir | 0o555 }
func (rootInfo) ModTime() time.Time { return time.Time{} }
func (rootInfo) IsDir() bool        { return true }
func (rootInfo) Sys() any           { return nil }

type rootDir struct {
	names  []string
	cursor int
}

func (d *rootDir) Read(p []byte) (int, error)                   { return 0, errNotSupported }
func (d *rootDir) Write(p []byte) (int, error)                  { return 0, errNotSupported }
func (d *rootDir) Seek(offset int64, whence int) (int64, error) { return 0, errNotSupported }
func (d *rootDir) Close() error                                 { return nil }
func (d *rootDir) Stat() (os.FileInfo, error)                   { return rootInfo{}, nil }

func (d *rootDir) Readdir(count int) ([]os.FileInfo, error) {
	var out []os.FileInfo
	for d.cursor < len(d.names) {
		out = append(out, mountDirInfo{name: d.names[d.cursor]})
		d.cursor++
		if count > 0 && len(out) >= count {
			break
		}
	}
	if len(out) == 0 && count > 0 {
		return nil, io.EOF
	}
	return out, nil
}

// mountDirInfo 是根目录里"某个后端"的目录条目(只读)。
type mountDirInfo struct{ name string }

func (m mountDirInfo) Name() string       { return m.name }
func (m mountDirInfo) Size() int64        { return 0 }
func (m mountDirInfo) Mode() os.FileMode  { return os.ModeDir | 0o555 }
func (m mountDirInfo) ModTime() time.Time { return time.Time{} }
func (m mountDirInfo) IsDir() bool        { return true }
func (m mountDirInfo) Sys() any           { return nil }

var _ webdav.FileSystem = (*RouterFS)(nil)
var _ webdav.File = (*rootDir)(nil)
