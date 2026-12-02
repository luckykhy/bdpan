package webdavsrv

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"bdpan/internal/webdavsrv/webdav"
)

// 分片参数:与百度秒传协议一致(通用层在检测到 HashingBackend 时才增量算这些哈希)。
const (
	uploadSliceSize = 4 << 20
	rapidSliceSize  = 256 << 10
)

func md5New() hash.Hash         { return md5.New() }
func hexMD5(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// webdav.File 接口要求实现全部方法,未支持的操作返回错误。
var errNotSupported = fmt.Errorf("该操作在此文件类型上不支持")

// 读文件(readFile)在 prefetch.go: 带服务端并行预取窗口。

// ------ 目录文件:PROPFIND depth 1 的 Readdir 来源 ------

type dirFile struct {
	fs        *DavFS
	net       string
	entries   []Entry
	cursor    int
	deadProps map[xml.Name]webdav.Property // 根目录容量属性(其它目录为 nil)
}

// DeadProps 实现 webdav.DeadPropsHolder:根目录返回 RFC 4331 quota 属性,
// 让支持该标准的 WebDAV 客户端显示真实盘符容量。
func (f *dirFile) DeadProps() (map[xml.Name]webdav.Property, error) {
	return f.deadProps, nil
}

// Patch 实现 DeadPropsHolder 的第二半:quota 属受保护属性,拒绝客户端 PROPPATCH 改写。
func (f *dirFile) Patch(patches []webdav.Proppatch) ([]webdav.Propstat, error) {
	stat := webdav.Propstat{
		Status:   http.StatusBadRequest,
		XMLError: `<D:cannot-modify-protected-property xmlns:D="DAV:"/>`,
	}
	return []webdav.Propstat{stat}, nil
}

func newDirFile(fs *DavFS, net string, e *Entry) (*dirFile, error) {
	entries, err := fs.listDir(context.Background(), net)
	if err != nil {
		return nil, err
	}
	return &dirFile{fs: fs, net: net, entries: entries}, nil
}

func (f *dirFile) Read(p []byte) (int, error)                   { return 0, errNotSupported }
func (f *dirFile) Write(p []byte) (int, error)                  { return 0, errNotSupported }
func (f *dirFile) Seek(offset int64, whence int) (int64, error) { return 0, errNotSupported }
func (f *dirFile) Close() error                                 { return nil }

func (f *dirFile) Stat() (os.FileInfo, error) {
	return &fileInfo{name: baseName(f.net), isDir: true, mtime: time.Now()}, nil
}

func (f *dirFile) Readdir(count int) ([]os.FileInfo, error) {
	var out []os.FileInfo
	for f.cursor < len(f.entries) {
		e := f.entries[f.cursor]
		f.cursor++
		out = append(out, entryFileInfo(&e))
		if count > 0 && len(out) >= count {
			break
		}
	}
	if len(out) == 0 && count > 0 {
		return nil, io.EOF
	}
	return out, nil
}

// ------ 写文件:本地缓冲,Close 时上传 ------

type writeFile struct {
	fs      *DavFS
	net     string // 目标后端路径
	tmpPath string
	tmp     *os.File
	closed  bool

	// 仅当后端实现 HashingBackend 时启用: 写入的同时增量计算百度秒传所需哈希,
	// 免 Close 后重读整个临时文件。非哈希后端只落盘,上传时后端自己算校验和。
	hashing bool

	contentMD5 hashState // 整文件
	sliceMD5   hashState // 首 256KB
	curBlock   hashState // 当前 4MB 分片
	blockMD5s  []string
	inSlice    int64 // 当前分片已计入字节数
}

type hashState struct {
	h hash.Hash
	n int64
}

func newWriteFile(fs *DavFS, net string) (*writeFile, error) {
	suffix, err := randHex(8)
	if err != nil {
		return nil, err
	}
	tmpPath := filepath.Join(fs.TmpDir, "upload-"+suffix+".part")
	tmp, err := os.Create(tmpPath)
	if err != nil {
		return nil, err
	}
	_, hashing := fs.backend.(HashingBackend)
	f := &writeFile{fs: fs, net: net, tmpPath: tmpPath, tmp: tmp, hashing: hashing}
	if hashing {
		// 整文件哈希从头累积,必须在首次 Write 前就绪(sliceMD5/curBlock 走惰性初始化)。
		f.contentMD5.h = md5New()
	}
	return f, nil
}

func (f *writeFile) Write(p []byte) (int, error) {
	n, err := f.tmp.Write(p)
	if err != nil {
		return n, err
	}
	if !f.hashing {
		return n, nil
	}
	data := p[:n]
	// 整文件 MD5
	f.contentMD5.h.Write(data)
	f.contentMD5.n += int64(n)
	// 首 256KB slice MD5
	if f.sliceMD5.h == nil {
		f.sliceMD5.h = md5New()
	}
	if f.sliceMD5.n < rapidSliceSize {
		take := int64(len(data))
		if f.sliceMD5.n+take > rapidSliceSize {
			take = rapidSliceSize - f.sliceMD5.n
		}
		f.sliceMD5.h.Write(data[:take])
		f.sliceMD5.n += take
	}
	// 4MB 分片 MD5
	if f.curBlock.h == nil {
		f.curBlock.h = md5New()
	}
	for len(data) > 0 {
		room := uploadSliceSize - f.inSlice
		take := int64(len(data))
		if take > room {
			take = room
		}
		f.curBlock.h.Write(data[:take])
		f.inSlice += take
		data = data[take:]
		if f.inSlice == uploadSliceSize {
			f.blockMD5s = append(f.blockMD5s, hexMD5(f.curBlock.h))
			f.curBlock.h = md5New()
			f.inSlice = 0
		}
	}
	return n, nil
}

func (f *writeFile) Read(p []byte) (int, error)                   { return 0, errNotSupported }
func (f *writeFile) Seek(offset int64, whence int) (int64, error) { return 0, errNotSupported }
func (f *writeFile) Readdir(count int) ([]os.FileInfo, error)     { return nil, errNotSupported }

func (f *writeFile) Stat() (os.FileInfo, error) {
	fi, err := f.tmp.Stat()
	if err != nil {
		return nil, err
	}
	return &fileInfo{name: baseName(f.net), size: fi.Size(), mtime: time.Now()}, nil
}

// Close 触发真正的上传(此步完成前 PUT 不会返回)。
// 特例: Windows 的 WebDAV 重定向器(MiniRedir)会先发一个 Content-Length:0 的
// 空 PUT 当"创建占位",再发真正的内容 PUT。网盘不接受空文件,这里直接跳过上传。
func (f *writeFile) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true
	defer os.Remove(f.tmpPath)
	f.tmp.Close()

	if fi, err := os.Stat(f.tmpPath); err == nil && fi.Size() == 0 {
		return nil
	}

	ctx := context.Background()
	if hb, ok := f.fs.backend.(HashingBackend); f.hashing && ok {
		// 收尾未满的最后一个分片
		if f.inSlice > 0 {
			f.blockMD5s = append(f.blockMD5s, hexMD5(f.curBlock.h))
			f.inSlice = 0
		}
		sliceMD5 := ""
		if f.sliceMD5.h != nil {
			sliceMD5 = hex.EncodeToString(f.sliceMD5.h.Sum(nil))
		} else {
			// 空文件理论上走不到这里(前面已跳过),兜底算空 md5
			sliceMD5 = hexMD5(md5New())
		}
		hashes := PrecomputedHashes{
			Size:       f.contentMD5.n,
			ContentMD5: hex.EncodeToString(f.contentMD5.h.Sum(nil)),
			SliceMD5:   sliceMD5,
			BlockList:  f.blockMD5s,
		}
		if err := hb.UploadHashed(ctx, f.tmpPath, f.net, hashes); err != nil {
			return fmt.Errorf("上传 %s 失败: %w", f.net, err)
		}
	} else {
		if err := f.fs.backend.Upload(ctx, f.tmpPath, f.net); err != nil {
			return fmt.Errorf("上传 %s 失败: %w", f.net, err)
		}
	}
	f.fs.invalidateDir(pathDir(f.net))
	f.fs.segCache.invalidatePath(f.net)
	return nil
}

// ------ 静态虚拟文件(凭据失效提示等) ------

type staticFile struct {
	name   string
	data   []byte
	mtime  time.Time
	reader *bytes.Reader
}

func newStaticFile(name string, data []byte, mtime time.Time) *staticFile {
	return &staticFile{
		name:   name,
		data:   data,
		mtime:  mtime,
		reader: bytes.NewReader(data),
	}
}

func (f *staticFile) Read(p []byte) (int, error)               { return f.reader.Read(p) }
func (f *staticFile) Write(p []byte) (int, error)              { return 0, errNotSupported }
func (f *staticFile) Close() error                             { return nil }
func (f *staticFile) Readdir(count int) ([]os.FileInfo, error) { return nil, errNotSupported }

func (f *staticFile) Seek(offset int64, whence int) (int64, error) {
	return f.reader.Seek(offset, whence)
}

func (f *staticFile) Stat() (os.FileInfo, error) {
	return &fileInfo{name: f.name, size: int64(len(f.data)), mtime: f.mtime}, nil
}

var _ webdav.File = (*staticFile)(nil)
var _ webdav.File = (*dirFile)(nil)
var _ webdav.File = (*writeFile)(nil)
var _ webdav.DeadPropsHolder = (*dirFile)(nil)

// ------ 小工具 ------

func baseName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

func pathDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			d := p[:i]
			if d == "" {
				return "/"
			}
			return d
		}
	}
	return "/"
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
