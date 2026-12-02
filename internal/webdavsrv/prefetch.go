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
const (
	prefetchSegSize = 2 << 20 // 每段 2MB
	prefetchAhead   = 10      // 当前段之后预取 10 段(≈20MB 窗口)
	prefetchKeep    = 2       // 当前段之前保留 2 段
)

// prefetcher 为一个打开的文件维护预取窗口。
type prefetcher struct {
	fs   *DavFS
	net  string
	size int64

	mu      sync.Mutex
	segs    map[int64]*segResult
	schedTo int64 // 已调度到的段号(不含)
	closed  bool
}

type segResult struct {
	ready chan struct{}
	data  []byte
	err   error
}

func newPrefetcher(fs *DavFS, net string, size int64) *prefetcher {
	return &prefetcher{fs: fs, net: net, size: size, segs: map[int64]*segResult{}}
}

// getSeg 取第 idx 段数据(未就绪则等待其后台下载完成)。
func (pf *prefetcher) getSeg(ctx context.Context, idx int64) ([]byte, error) {
	for {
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

		select {
		case <-seg.ready:
			if seg.err != nil {
				// 失败段清掉,下次重取
				pf.mu.Lock()
				if pf.segs[idx] == seg {
					delete(pf.segs, idx)
				}
				pf.mu.Unlock()
				return nil, seg.err
			}
			pf.evictBefore(idx)
			return seg.data, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// scheduleLocked 调度 [idx, idx+ahead) 的段,返回 idx 段的 result(调用方持有锁)。
func (pf *prefetcher) scheduleLocked(idx int64) *segResult {
	end := idx + prefetchAhead
	if end > pf.totalSegs() {
		end = pf.totalSegs()
	}
	for i := pf.schedTo; i < end; i++ {
		if _, ok := pf.segs[i]; !ok {
			pf.segs[i] = pf.startFetch(i)
		}
	}
	if idx >= pf.schedTo {
		pf.schedTo = end
	} else if end > pf.schedTo {
		pf.schedTo = end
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

// evictBefore 释放当前段之前的旧段,控制内存。
func (pf *prefetcher) evictBefore(idx int64) {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	for i, seg := range pf.segs {
		select {
		case <-seg.ready:
		default:
			continue // 未完成的段不动
		}
		if i < idx-prefetchKeep {
			delete(pf.segs, i)
		}
	}
}

// drop 关闭预取器,释放窗口内所有缓冲。
func (pf *prefetcher) drop() {
	pf.mu.Lock()
	pf.closed = true
	pf.segs = map[int64]*segResult{}
	pf.mu.Unlock()
}

// startFetch 启动一个段的后台下载 goroutine。
func (pf *prefetcher) startFetch(idx int64) *segResult {
	seg := &segResult{ready: make(chan struct{})}
	go func() {
		defer close(seg.ready)
		lo := idx * prefetchSegSize
		hi := lo + prefetchSegSize - 1
		if hi >= pf.size {
			hi = pf.size - 1
		}
		if lo > hi {
			seg.data = []byte{}
			return
		}
		data, err := pf.fetchRange(lo, hi)
		if err != nil {
			// 直链失效刷新一次重试
			pf.fs.invalidateDlink(pf.net)
			data, err = pf.fetchRange(lo, hi)
		}
		seg.data, seg.err = data, err
	}()
	return seg
}

func (pf *prefetcher) fetchRange(lo, hi int64) ([]byte, error) {
	dl, err := pf.fs.resolveDownload(context.Background(), pf.net)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, dl.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range dl.Header {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", lo, hi))

	resp, err := downloadClient(dl.ForceHTTP1).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, hi-lo+1)
	_, err = io.ReadFull(bufio.NewReader(resp.Body), buf)
	if err != nil {
		return nil, err
	}
	return buf, nil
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
		f.pf = newPrefetcher(f.fs, f.net, f.size)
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
	data, err := f.pf.getSeg(context.Background(), idx)
	if err != nil {
		return 0, fmt.Errorf("读取 %s 偏移 %d 失败: %w", f.net, f.offset, err)
	}
	within := f.offset % prefetchSegSize
	n := copy(p, data[within:])
	f.offset += int64(n)
	if n == 0 && f.offset < f.size {
		return 0, io.ErrUnexpectedEOF
	}
	return n, nil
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
		f.pf.drop()
	}
	return nil
}
