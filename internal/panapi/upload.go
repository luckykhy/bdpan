package panapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
)

const (
	// UploadSliceSize 是默认分片大小,百度限制单片 4MiB。
	UploadSliceSize = 4 << 20
	// MaxUploadSliceSize 是分片大小上限,再大百度会拒绝。
	MaxUploadSliceSize = 32 << 20
	// MaxUploadSlices 是单文件分片数上限;超过后百度返回 part_id 非法(31299)。
	MaxUploadSlices = 1024
	// RapidSliceSize 是秒传校验所需的前 256KB 切片 md5。
	RapidSliceSize = 256 << 10
)

// sliceSizeFor 按文件大小选择分片大小:默认 4MiB,大文件逐级翻倍,
// 保证分片数不超过 MaxUploadSlices(否则百度的 part_id 会越界)。
func sliceSizeFor(size int64) int64 {
	s := int64(UploadSliceSize)
	for size > 0 && (size+s-1)/s > MaxUploadSlices && s < MaxUploadSliceSize {
		s <<= 1
	}
	return s
}

// PrecomputedHashes 是预先算好的上传校验值(WebDAV 写入时增量计算,免二次读盘)。
type PrecomputedHashes struct {
	Size       int64
	ContentMD5 string // 整文件 md5
	SliceMD5   string // 首 256KB md5(小文件时等于 ContentMD5)
	BlockList  []string
	SliceSize  int64 // 分片大小,0 表示用 UploadSliceSize
}

// UploadResult 是上传结果。
type UploadResult struct {
	RapidUpload bool   // 是否命中秒传
	FsID        int64  `json:"fs_id"`
	Path        string `json:"path"`
}

type precreateResp struct {
	envelope
	ReturnType int    `json:"return_type"`
	ReturnCode int    `json:"return_code"`
	UploadID   string `json:"uploadid"`
	BlockList  []int  `json:"block_list"`
}

type createResp struct {
	envelope
	FsID int64 `json:"fs_id"`
}

// UploadProgress 用于向调用方报告分片上传进度。
type UploadProgress func(doneSlices, totalSlices int)

// uploadState 是断点续传状态文件内容。
type uploadState struct {
	RemotePath string   `json:"remote"`
	Size       int64    `json:"size"`
	UploadID   string   `json:"uploadid"`
	BlockList  []string `json:"block_list"`
	Done       []bool   `json:"done"`
	SliceSize  int64    `json:"slice_size"`
	ContentMD5 string   `json:"content_md5"`
	SliceMD5   string   `json:"slice_md5"`
}

// UploadFile 上传本地文件(自动秒传检测 + 并行分片 + 断点续传)。
// threads 为分片上传并发数(<=1 时串行)。
func (c *Client) UploadFile(ctx context.Context, localPath, remotePath string, overwrite bool, threads int, progress UploadProgress) (*UploadResult, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, errors.New("不支持上传目录(请打包为 zip 后上传)")
	}
	statePath := localPath + ".bdup-state"
	ss := sliceSizeFor(st.Size())
	hashes := PrecomputedHashes{Size: st.Size(), SliceSize: ss}
	// 有可用的续传状态时直接复用其中的分片表,省掉整文件重算 md5(10GB 级很值)。
	if cached, ok := loadUploadState(statePath, remotePath, st.Size(), ss); ok && cached.ContentMD5 != "" {
		hashes.ContentMD5 = cached.ContentMD5
		hashes.SliceMD5 = cached.SliceMD5
		hashes.BlockList = cached.BlockList
	} else {
		blocks, contentMD5, sliceMD5, err := computeMD5s(f, st.Size(), ss)
		if err != nil {
			return nil, err
		}
		hashes.ContentMD5 = contentMD5
		hashes.SliceMD5 = sliceMD5
		hashes.BlockList = blocks
	}
	return c.UploadFileHashed(ctx, localPath, remotePath, hashes, overwrite, threads, progress, statePath)
}

// UploadFileHashed 用预计算的哈希走上传管线。
// statePath 非空时启用断点续传(成功后删除状态文件)。
func (c *Client) UploadFileHashed(ctx context.Context, localPath, remotePath string, hashes PrecomputedHashes, overwrite bool, threads int, progress UploadProgress, statePath string) (*UploadResult, error) {
	if threads < 1 {
		threads = 1
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	rtype := "1" // 跳过
	if overwrite {
		rtype = "3" // 覆盖
	}

	total := len(hashes.BlockList)
	done := make([]bool, total)
	var uploadID string
	ss := hashes.SliceSize
	if ss <= 0 {
		ss = UploadSliceSize
	}

	// 1. 尝试复用续传状态
	if statePath != "" {
		if st, ok := loadUploadState(statePath, remotePath, hashes.Size, ss); ok {
			uploadID = st.UploadID
			copy(done, st.Done)
		}
	}

	// 2. 无有效状态时走 precreate(含秒传检测)
	if uploadID == "" {
		var preURL string
		var preForm url.Values
		if c.InOAuth() {
			// xpan precreate 不接受空 uploadid 字段(报 errno=2),全新上传时不传
			preURL = c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?method=precreate")
			preForm = form(
				"path", remotePath,
				"size", itoa(hashes.Size),
				"isdir", "0",
				"autoinit", "1",
				"block_list", quoteList(hashes.BlockList),
				"content-md5", hashes.ContentMD5,
				"slice-md5", hashes.SliceMD5,
			)
		} else {
			preURL = "https://pan.baidu.com/api/precreate"
			preForm = form(
				"path", remotePath,
				"target_path", remotePath,
				"size", itoa(hashes.Size),
				"isdir", "0",
				"autoinit", "1",
				"block_list", quoteList(hashes.BlockList),
				"content-md5", hashes.ContentMD5,
				"slice-md5", hashes.SliceMD5,
			)
		}
		var pre precreateResp
		if err := c.callJSON(httpPOST, preURL, preForm, &pre); err != nil {
			return nil, fmt.Errorf("precreate 失败: %w", err)
		}
		// 秒传命中: return_type=2 且 return_code=0(普通上传时 return_code 字段不存在)
		if pre.ReturnType == 2 && pre.ReturnCode == 0 {
			return c.finishCreate(remotePath, hashes.Size, hashes.BlockList, pre.UploadID, rtype, true)
		}
		uploadID = pre.UploadID
		if uploadID == "" {
			return nil, errors.New("precreate 未返回 uploadid")
		}
		missing := pre.BlockList
		if missing == nil {
			missing = allIndexes(total)
		}
		for _, i := range missing {
			if i >= 0 && i < total {
				done[i] = false
			}
		}
	} else {
		fmt.Printf("(检测到上传进度,续传 uploadid=%s)\n", uploadID)
	}

	// 3. 并行上传缺失分片
	var missing []int
	for i, d := range done {
		if !d {
			missing = append(missing, i)
		}
	}
	st := &uploadState{
		RemotePath: remotePath,
		Size:       hashes.Size,
		UploadID:   uploadID,
		BlockList:  hashes.BlockList,
		Done:       done,
		SliceSize:  ss,
		ContentMD5: hashes.ContentMD5,
		SliceMD5:   hashes.SliceMD5,
	}
	if len(missing) > 0 {
		if threads > len(missing) {
			threads = len(missing)
		}
		jobs := make(chan int)
		errCh := make(chan error, 1)
		var wg sync.WaitGroup
		var doneCount atomic.Int64
		var stMu sync.Mutex
		saveState := func() {
			stMu.Lock()
			data, _ := json.Marshal(st)
			_ = os.WriteFile(statePath, data, 0o600)
			stMu.Unlock()
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		for w := 0; w < threads; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seq := range jobs {
					buf := make([]byte, ss)
					lo := int64(seq) * ss
					room := hashes.Size - lo
					if room > ss {
						room = ss
					}
					if _, err := f.ReadAt(buf[:room], lo); err != nil && err != io.EOF {
						select {
						case errCh <- fmt.Errorf("分片 %d 读取失败: %w", seq, err):
						default:
						}
						cancel()
						return
					}
					if err := c.doUploadSlice(ctx, uploadID, remotePath, seq, buf[:room]); err != nil {
						select {
						case errCh <- fmt.Errorf("分片 %d 上传失败: %w", seq, err):
						default:
						}
						cancel()
						return
					}
					stMu.Lock()
					st.Done[seq] = true
					stMu.Unlock()
					saveState()
					if progress != nil {
						progress(int(doneCount.Add(1)), total)
					}
				}
			}()
		}
		for _, seq := range missing {
			select {
			case jobs <- seq:
			case <-ctx.Done():
			}
		}
		close(jobs)
		wg.Wait()
		select {
		case err := <-errCh:
			return nil, err
		default:
		}
	}

	// 4. create 提交合并
	res, err := c.finishCreate(remotePath, hashes.Size, hashes.BlockList, uploadID, rtype, false)
	if err == nil && statePath != "" {
		os.Remove(statePath)
	}
	return res, err
}

// finishCreate 调用 create 提交文件。
func (c *Client) finishCreate(remotePath string, size int64, blockMD5s []string, uploadID, rtype string, rapid bool) (*UploadResult, error) {
	var u string
	var f url.Values
	if c.InOAuth() {
		u = c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?method=create")
		f = form(
			"path", remotePath,
			"size", itoa(size),
			"isdir", "0",
			"block_list", quoteList(blockMD5s),
			"uploadid", uploadID,
			"rtype", rtype,
		)
	} else {
		u = "https://pan.baidu.com/api/create"
		f = form(
			"path", remotePath,
			"target_path", remotePath,
			"size", itoa(size),
			"isdir", "0",
			"block_list", quoteList(blockMD5s),
			"uploadid", uploadID,
			"rtype", rtype,
		)
	}
	var out createResp
	if err := c.callJSON(httpPOST, u, f, &out); err != nil {
		return nil, fmt.Errorf("create 失败: %w", err)
	}
	return &UploadResult{RapidUpload: rapid, FsID: out.FsID, Path: remotePath}, nil
}

// doUploadSlice 上传单个分片(自带重试与频控退避)。
func (c *Client) doUploadSlice(ctx context.Context, uploadID, remotePath string, seq int, data []byte) error {
	return WithRetry(ctx, 8, func() error {
		v := form(
			"method", "upload",
			"type", "object",
			"uploadid", uploadID,
			"path", remotePath,
			"partseq", fmt.Sprint(seq),
		)
		// 定长 body(禁 chunked)。Cookie 模式走 http(https 间歇被拦);
		// OAuth 模式必须走 https(http 对 token 报 403 No permission)
		var u string
		if c.InOAuth() {
			u = "https://d.pcs.baidu.com/rest/2.0/pcs/superfile2?" + v.Encode() +
				"&access_token=" + url.QueryEscape(c.AccessToken)
		} else {
			u = "http://d.pcs.baidu.com/rest/2.0/pcs/superfile2?" + v.Encode() + "&app_id=" + AppID
		}

		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "blob")
		if err != nil {
			return fatalErr{err}
		}
		if _, err := io.Copy(part, bytes.NewReader(data)); err != nil {
			return fatalErr{err}
		}
		if err := mw.Close(); err != nil {
			return fatalErr{err}
		}

		req, err := http.NewRequestWithContext(ctx, httpPOST, u, &body)
		if err != nil {
			return fatalErr{err}
		}
		req.ContentLength = int64(body.Len())
		req.Header.Set("User-Agent", NetdiskUA)
		if c.BDUSS != "" && !c.InOAuth() {
			req.Header.Set("Cookie", "BDUSS="+c.BDUSS)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())

		resp, err := DownloadHTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return &httpStatusError{Code: resp.StatusCode, Body: string(respBody)}
		}
		var env envelope
		if err := json.Unmarshal(respBody, &env); err != nil {
			return fatalErr{fmt.Errorf("响应解析失败: %s", truncate(string(respBody), 200))}
		}
		if env.Errno != 0 {
			return &APIError{Errno: env.Errno, Message: errnoMessage(env.Errno), URL: u}
		}
		return nil
	})
}

// computeMD5s 计算分片 md5 列表、整文件 md5(content) 与首 256KB md5(slice)。
func computeMD5s(f *os.File, size, sliceSize int64) (blocks []string, content, slice string, err error) {
	if sliceSize <= 0 {
		sliceSize = UploadSliceSize
	}
	hashAll := md5.New()
	hashSlice := md5.New()
	sliceHashed := false

	buf := make([]byte, sliceSize)
	var off int64
	for off < size {
		n := sliceSize
		if size-off < n {
			n = size - off
		}
		if _, err := f.ReadAt(buf[:n], off); err != nil && err != io.EOF {
			return nil, "", "", err
		}
		h := md5.Sum(buf[:n])
		blocks = append(blocks, hex.EncodeToString(h[:]))
		hashAll.Write(buf[:n])
		if !sliceHashed {
			hashSlice.Write(buf[:n])
			sliceHashed = true
		}
		off += n
	}

	contentHex := hex.EncodeToString(hashAll.Sum(nil))
	if size <= RapidSliceSize {
		slice = contentHex // 小文件时 slice-md5 即整文件 md5
	} else {
		first := make([]byte, RapidSliceSize)
		if _, err := f.ReadAt(first, 0); err != nil && err != io.EOF {
			return nil, "", "", err
		}
		h := md5.Sum(first)
		slice = hex.EncodeToString(h[:])
	}
	return blocks, contentHex, slice, nil
}

func loadUploadState(path, remote string, size, sliceSize int64) (*uploadState, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var st uploadState
	if json.Unmarshal(data, &st) != nil {
		return nil, false
	}
	if st.RemotePath != remote || st.Size != size || st.UploadID == "" || len(st.Done) != len(st.BlockList) {
		return nil, false
	}
	if st.SliceSize != sliceSize {
		return nil, false // 分片大小变了(旧状态来自固定 4MiB 实现),重新上传
	}
	return &st, true
}

func quoteList(items []string) string {
	out := "["
	for i, s := range items {
		if i > 0 {
			out += ","
		}
		out += "\"" + s + "\""
	}
	return out + "]"
}

func allIndexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}
