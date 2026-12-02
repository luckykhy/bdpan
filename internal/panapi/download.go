package panapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"time"
)

// DlinkResult 是 filemetas 接口解析后的下载直链信息。
type DlinkResult struct {
	Dlink    string
	Size     int64
	MD5      string
	Filename string
}

// GetDlink 获取文件的下载直链(先查父目录拿 fs_id)。
func (c *Client) GetDlink(remotePath string) (*DlinkResult, error) {
	entry, err := c.EntryByPath(remotePath)
	if err != nil {
		return nil, err
	}
	if entry.IsDir == 1 {
		return nil, fmt.Errorf("%s 是目录,不能下载", remotePath)
	}
	v := url.Values{
		"method": []string{"filemetas"},
		"fsids":  []string{fmt.Sprintf("[%d]", entry.FsID)},
		"dlink":  []string{"1"},
	}
	if c.InOAuth() {
		u := c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?" + v.Encode())
		return c.filemetasRequest(u)
	}
	v.Set("app_id", AppID)
	return c.filemetasRequest("https://pan.baidu.com/rest/2.0/xpan/file?" + v.Encode())
}

func (c *Client) filemetasRequest(u string) (*DlinkResult, error) {
	var out struct {
		envelope
		// 注意: cookie 直连的 filemetas 返回字段是 info,不是开放平台文档里的 list
		Info []struct {
			Dlink    string `json:"dlink"`
			Size     int64  `json:"size"`
			MD5      string `json:"md5"`
			Filename string `json:"server_filename"`
		} `json:"info"`
	}
	if err := c.callJSON(httpGET, u, nil, &out); err != nil {
		return nil, err
	}
	if len(out.Info) == 0 {
		return nil, fmt.Errorf("获取下载直链失败: 空响应")
	}
	return &DlinkResult{
		Dlink:    out.Info[0].Dlink,
		Size:     out.Info[0].Size,
		MD5:      out.Info[0].MD5,
		Filename: out.Info[0].Filename,
	}, nil
}

// DownloadProgress 用于向调用方报告进度(已下载字节数)。
type DownloadProgress func(written int64, total int64)

// DownloadFile 下载远端文件到本地路径,支持断点续传(Range)。
func (c *Client) DownloadFile(ctx context.Context, remotePath, localPath string, progress DownloadProgress) (int64, error) {
	info, err := c.GetDlink(remotePath)
	if err != nil {
		return 0, err
	}

	var have int64
	if st, err := os.Stat(localPath); err == nil && st.Mode().IsRegular() {
		if st.Size() == info.Size {
			return st.Size(), nil // 已下载完成
		}
		if st.Size() < info.Size {
			have = st.Size() // 从已有部分续传
		} else {
			os.Remove(localPath)
		}
	}

	u := c.DlinkURL(info.Dlink)
	req, err := http.NewRequestWithContext(ctx, httpGET, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", NetdiskUA)
	if c.BDUSS != "" && !c.InOAuth() {
		req.Header.Set("Cookie", c.cookieString())
	}
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}

	resp, err := DownloadHTTPClient.Do(req)
	if err != nil {
		return have, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && have > 0 {
		// 服务器不支持 Range,重新下载
		have = 0
	} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return have, fmt.Errorf("下载失败 HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return have, err
	}
	defer f.Close()
	if _, err := f.Seek(have, io.SeekStart); err != nil {
		return have, err
	}

	var written int64 = have
	buf := make([]byte, 256<<10)
	lastReport := time.Now()
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return written, werr
			}
			written += int64(n)
			if progress != nil && time.Since(lastReport) > 500*time.Millisecond {
				progress(written, info.Size)
				lastReport = time.Now()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return written, err
		}
	}
	if progress != nil {
		progress(written, info.Size)
	}
	if written != info.Size {
		return written, fmt.Errorf("下载不完整: 已下载 %d / 共 %d 字节(可重新执行续传)", written, info.Size)
	}
	return written, nil
}

// LocalPathForRemote 根据远端路径给出默认本地文件名。
func LocalPathForRemote(remotePath, outDir string) string {
	name := path.Base(remotePath)
	if outDir == "" {
		return name
	}
	return path.Join(outDir, name)
}
