package webdavsrv

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// 预取参数: 网盘按连接限速,服务端用并行 Range 请求替客户端"抢带宽"。
// 2026-11 实测(SVIP 账号,百度 dlink):
//   2MB x 11 并发 ≈ 2.1 MB/s
//   4MB x 4  并发 ≈ 5.2 MB/s  ← 当前取值
//   8MB x 2  并发 ≈ 4.5 MB/s
// 小分片高并发反而被百度限速,故用较大分片、较少并发。
const (
	prefetchSegSize = 4 << 20 // 每段 4MB
	prefetchAhead   = 4       // 当前段之后预取 4 段(≈16MB 窗口)
	prefetchKeep    = 1       // 当前段之前保留 1 段
)

// prefetcher 为一个打开的文件维护预取窗口。
type prefetcher struct {
	fs    *DavFS
	net   string
	size  int64
	mtime int64 // 段缓存键的一部分: 内容变则旧段不再命中

	mu     sync.Mutex
	segs   map[int64]*segEntry
	closed bool

	// fetch 仅供单测注入;生产为 nil 时走真实下载。
	fetch func(idx int64) ([]byte, error)
}

func newPrefetcher(fs *DavFS, net string, size, mtime int64) *prefetcher {
	return &prefetcher{fs: fs, net: net, size: size, mtime: mtime, segs: map[int64]*segEntry{}}
}

// segment 取第 idx 段(可能还在下载,由 readFile 边下边读)。
func (pf *prefetcher) segment(idx int64) (*segEntry, error) {
	pf.mu.Lock()
	if pf.closed {
		pf.mu.Unlock()
		return nil, fmt.Errorf("文件已关闭")
	}
	seg, ok := pf.segs[idx]
	if !ok {
		seg = pf.scheduleLocked(idx)
	}
	pf.mu.Unlock()

	pf.evictBefore(idx)
	return seg, nil
}

// scheduleLocked 调度 [idx, idx+ahead) 的段,返回 idx 段的 buffer(调用方持有锁)。
// 起点必须是 idx 本身: 客户端可以从任意偏移开始读(视频拖动、RaiDrive 分块请求),
// 若从文件头开始调度,会先下载前面的段,且当前段之后完全没有预取。
func (pf *prefetcher) scheduleLocked(idx int64) *segEntry {
	end := idx + prefetchAhead
	if end > pf.totalSegs() {
		end = pf.totalSegs()
	}
	for i := idx; i < end; i++ {
		if _, ok := pf.segs[i]; !ok {
			pf.segs[i] = pf.startFetch(i)
		}
	}
	seg := pf.segs[idx]
	if seg == nil { // idx 超界等异常情况
		seg = pf.startFetch(idx)
		pf.segs[idx] = seg
	}
	return seg
}

func (pf *prefetcher) totalSegs() int64 {
	n := (pf.size + prefetchSegSize - 1) / prefetchSegSize
	if n < 1 {
		n = 1
	}
	return n
}

// evictBefore 释放当前段之前的旧段引用,控制内存(数据本身由段缓存管理)。
func (pf *prefetcher) evictBefore(idx int64) {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	for i, seg := range pf.segs {
		if seg.finished() && i < idx-prefetchKeep {
			delete(pf.segs, i)
		}
	}
}

// drop 关闭预取器,释放窗口内所有引用。
func (pf *prefetcher) drop() {
	pf.mu.Lock()
	pf.closed = true
	pf.segs = map[int64]*segEntry{}
	pf.mu.Unlock()
}

// startFetch 在跨请求段缓存中登记一个段;首次命中时后台下载。
func (pf *prefetcher) startFetch(idx int64) *segEntry {
	lo := idx * prefetchSegSize
	hi := lo + prefetchSegSize - 1
	if hi >= pf.size {
		hi = pf.size - 1
	}
	size := int(hi - lo + 1)
	if size <= 0 {
		e := newSegEntry(segKey{net: pf.net, idx: idx}, 0)
		e.finish(nil)
		return e
	}

	// 单测注入: 不访问网络,直接给出数据。
	if pf.fetch != nil {
		e := newSegEntry(segKey{net: pf.net, size: pf.size, mtime: pf.mtime, idx: idx}, size)
		go func() {
			data, err := pf.fetch(idx)
			if len(data) > 0 {
				e.append(data)
			}
			e.finish(err)
		}()
		return e
	}

	k := segKey{net: pf.net, size: pf.size, mtime: pf.mtime, idx: idx}
	e, leader := pf.fs.segCache.begin(k, size)
	if leader {
		go func() {
			pf.fs.segCache.settle(e, pf.download(e, lo, hi))
		}()
	}
	return e
}

// download 下载整段;直链失效时刷新后重试一次。
func (pf *prefetcher) download(e *segEntry, lo, hi int64) error {
	if err := pf.streamTo(e, lo, hi); err != nil {
		pf.fs.invalidateDlink(pf.net)
		e.reset()
		return pf.streamTo(e, lo, hi)
	}
	return nil
}

// streamTo 用后端直链下载 [lo, hi] 字节,边下边写入 e。
func (pf *prefetcher) streamTo(e *segEntry, lo, hi int64) error {
	acquireUpstream()
	defer releaseUpstream()

	dl, err := pf.fs.resolveDownload(context.Background(), pf.net)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, dl.URL, nil)
	if err != nil {
		return err
	}
	for k, v := range dl.Header {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", lo, hi))

	resp, err := downloadClient(dl.ForceHTTP1).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body := bufio.NewReader(resp.Body)
	buf := make([]byte, 64<<10)
	remaining := hi - lo + 1
	for remaining > 0 {
		want := int64(len(buf))
		if want > remaining {
			want = remaining
		}
		n, rerr := io.ReadFull(body, buf[:want])
		if n > 0 {
			e.append(buf[:n])
			remaining -= int64(n)
		}
		if rerr != nil {
			return rerr
		}
	}
	return nil
}

// ------ 改造后的读文件: 预取窗口 + 顺序读命中内存 ------

type readFile struct {
	fs     *DavFS
	net    string
	size   int64
	mtime  time.Time
	offset int64
	pf     *prefetcher
	eof    atomic.Bool
}

func newReadFile(fs *DavFS, net string, e *Entry) (*readFile, error) {
	return &readFile{
		fs:    fs,
		net:   net,
		size:  e.Size,
		mtime: e.Mtime,
	}, nil
}

func (f *readFile) ensurePrefetcher() {
	if f.pf == nil {
		f.pf = newPrefetcher(f.fs, f.net, f.size, f.mtime.UnixNano())
	}
}

func (f *readFile) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if f.offset >= f.size {
		return 0, io.EOF
	}
	f.ensurePrefetcher()

	idx := f.offset / prefetchSegSize
	seg, err := f.pf.segment(idx)
	if err != nil {
		return 0, fmt.Errorf("读取 %s 偏移 %d 失败: %w", f.net, f.offset, err)
	}
	within := int(f.offset % prefetchSegSize)
	n, rerr := seg.read(p, within)
	if n > 0 {
		f.offset += int64(n)
		return n, nil
	}
	if rerr == io.EOF {
		return 0, io.EOF
	}
	if rerr != nil {
		return 0, fmt.Errorf("读取 %s 偏移 %d 失败: %w", f.net, f.offset, rerr)
	}
	return 0, nil
}

func (f *readFile) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = f.offset + offset
	case io.SeekEnd:
		target = f.size + offset
	default:
		return 0, errNotSupported
	}
	if target < 0 {
		return 0, fmt.Errorf("seek 到负偏移")
	}
	f.offset = target
	return target, nil
}

func (f *readFile) Readdir(count int) ([]os.FileInfo, error) {
	return nil, errNotSupported
}

func (f *readFile) Stat() (os.FileInfo, error) {
	return &fileInfo{name: baseName(f.net), size: f.size, mtime: f.mtime}, nil
}

func (f *readFile) Write(p []byte) (int, error) { return 0, errNotSupported }

func (f *readFile) Close() error {
	if f.pf != nil {
		pf := f.pf
		pf.drop()
		// 关闭后尚未完成下载的段仍可能在后台写入;段缓存按 key 持有,
		// 不依赖 prefetcher,因此这里只释放引用。
	}
	return nil
}
