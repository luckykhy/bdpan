package panapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
)

const (
	// downloadSegSize 是并行下载的块大小(4MB: OAuth dlink 对大块 Range 更容易触发风控)。
	downloadSegSize = 4 << 20
	// downloadSmallFile 小于该值时退化为单流下载。
	downloadSmallFile = 4 << 20
)

// downloadState 是并行下载的断点续传状态文件内容。
type downloadState struct {
	Size    int64   `json:"size"`
	SegSize int64   `json:"seg_size"`
	Done    []bool  `json:"done"`
}

// DownloadFileParallel 多线程分块下载:非会员限速按连接计,并行 Range 请求
// 可成倍提速。自动写 .bdp-state 状态文件,中断后重新执行可按块续传。
// 小文件(<4MB)或 threads<=1 时退化为单流。
func (c *Client) DownloadFileParallel(ctx context.Context, remotePath, localPath string, threads int, progress func(written, total int64)) (int64, error) {
	if threads < 1 {
		threads = 1
	}
	info, err := c.GetDlink(remotePath)
	if err != nil {
		return 0, err
	}
	if info.Size < downloadSmallFile || threads == 1 {
		return c.DownloadFile(ctx, remotePath, localPath, progress)
	}

	statePath := localPath + ".bdp-state"
	nSeg := int((info.Size + downloadSegSize - 1) / downloadSegSize)
	done := make([]bool, nSeg)

	// 恢复已有进度
	if data, err := os.ReadFile(statePath); err == nil {
		var st downloadState
		if json.Unmarshal(data, &st) == nil && st.Size == info.Size && st.SegSize == downloadSegSize &&
			len(st.Done) == nSeg {
			done = st.Done
			fmt.Printf("(检测到下载进度: %d/%d 块,续传)\n", countTrue(done), nSeg)
		}
	}

	saveState := func() {
		data, _ := json.Marshal(downloadState{Size: info.Size, SegSize: downloadSegSize, Done: done})
		_ = os.WriteFile(statePath, data, 0o644)
	}

	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := f.Truncate(info.Size); err != nil {
		return 0, err
	}

	var doneBytes int64
	for i, d := range done {
		if d {
			segLen := segmentLength(info.Size, i, downloadSegSize)
			doneBytes += segLen
		}
	}
	var doneBytesCounter atomic.Int64
	doneBytesCounter.Store(doneBytes)

	u := c.DlinkURL(info.Dlink)

	jobs := make(chan int)
	var mu sync.Mutex // 保护 done/saveState
	var wg sync.WaitGroup
	var firstErr atomic.Value
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if threads > nSeg {
		threads = nSeg
	}
	for w := 0; w < threads; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				lo := int64(idx) * downloadSegSize
				hi := lo + segmentLength(info.Size, idx, downloadSegSize) - 1
				if err := c.fetchRange(ctx, u, lo, hi, f, info.Size); err != nil {
					firstErr.CompareAndSwap(nil, fmt.Errorf("块 %d: %w", idx, err))
					cancel() // 出错即停,保留进度供续传
					return
				}
				mu.Lock()
				done[idx] = true
				saveState()
				mu.Unlock()
				if progress != nil {
					progress(doneBytesCounter.Add(segmentLength(info.Size, idx, downloadSegSize)), info.Size)
				}
			}
		}()
	}

	// 派发未完成块
	for i := 0; i < nSeg; i++ {
		mu.Lock()
		d := done[i]
		mu.Unlock()
		if d {
			continue
		}
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()

	if err, _ := firstErr.Load().(error); err != nil {
		saveState()
		// 并行路径失败(风控/断流): 清掉状态回落单流,保证拿到正确数据
		fmt.Fprintf(os.Stderr, "(并行下载失败: %v; 回落单流模式重下)\n", err)
		os.Remove(statePath)
		os.Remove(localPath)
		return c.DownloadFile(ctx, remotePath, localPath, progress)
	}
	os.Remove(statePath)
	if progress != nil {
		progress(info.Size, info.Size)
	}
	return info.Size, nil
}

// errRangeUnsupported 表示服务器不支持 Range(返回了 200 全文件)。
var errRangeUnsupported = errors.New("服务器未按 Range 返回 206")

// fetchRange 拉取 [lo,hi] 区间写入文件对应偏移,失败自动重试。
// 完整性三重校验: 状态码必须是 206、Content-Range 必须与请求一致、
// 实际写入字节数必须等于区间长度 —— 防止服务端短读/错位导致静默损坏。
func (c *Client) fetchRange(ctx context.Context, u string, lo, hi int64, f *os.File, total int64) error {
	expect := hi - lo + 1
	wantCR := fmt.Sprintf("bytes %d-%d/%d", lo, hi, total)
	return WithRetry(ctx, 4, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return fatalErr{err}
		}
		req.Header.Set("User-Agent", NetdiskUA)
		if c.BDUSS != "" && !c.InOAuth() {
			req.Header.Set("Cookie", "BDUSS="+c.BDUSS)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", lo, hi))

		resp, err := DownloadHTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return errRangeUnsupported // 忽略了 Range
		}
		if resp.StatusCode != http.StatusPartialContent {
			return &httpStatusError{Code: resp.StatusCode, Body: readSmall(resp.Body)}
		}
		if cr := resp.Header.Get("Content-Range"); cr != wantCR {
			return fmt.Errorf("Content-Range 不符: got %q want %q", cr, wantCR)
		}
		buf := bytes.NewBuffer(make([]byte, 0, expect))
		n, err := io.Copy(buf, resp.Body)
		if err != nil {
			return err
		}
		if n != expect {
			return fmt.Errorf("块不完整: 期望 %d 字节,实收 %d 字节", expect, n)
		}
		data := buf.Bytes()
		if _, err := f.WriteAt(data, lo); err != nil {
			return err
		}
		// 写后读回校验(定位磁盘/外部干扰导致的静默损坏)
		back := make([]byte, expect)
		if _, err := f.ReadAt(back, lo); err != nil {
			return fmt.Errorf("读回校验失败: %w", err)
		}
		if string(back) != string(data) {
			return fmt.Errorf("读回校验不一致(写入内容与磁盘不符,疑似外部软件干扰)")
		}
		return nil
	})
}

// offsetWriter 在固定偏移处顺序写入。
type offsetWriter struct {
	f   *os.File
	off int64
}

func (w offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

func segmentLength(total int64, idx int, segSize int64) int64 {
	lo := int64(idx) * segSize
	if total-lo < segSize {
		return total - lo
	}
	return segSize
}

func countTrue(b []bool) int {
	n := 0
	for _, v := range b {
		if v {
			n++
		}
	}
	return n
}

func readSmall(r io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(r, 512))
	return string(data)
}
