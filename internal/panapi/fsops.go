package panapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
)

// Entry 是网盘中的一个文件/目录条目。
type Entry struct {
	FsID           int64  `json:"fs_id"`
	Path           string `json:"path"`
	ServerFilename string `json:"server_filename"`
	IsDir          int    `json:"isdir"`
	Size           int64  `json:"size"`
	MD5            string `json:"md5"`
	ServerMtime    int64  `json:"server_mtime"`
	Category       int    `json:"category"`
}

// List 列出目录内容,自动翻页。
func (c *Client) List(dir string) ([]*Entry, error) {
	var all []*Entry
	limit := 1000
	for page := 1; page <= 1000; page++ {
		var u string
		if c.InOAuth() {
			// 官方 xpan 接口(沙箱目录)
			v := url.Values{
				"method": []string{"list"},
				"dir":    []string{dir},
				"limit":  []string{fmt.Sprint(limit)},
				"page":   []string{fmt.Sprint(page)},
				"order":  []string{"name"},
				"desc":   []string{"0"},
				"web":    []string{"1"},
			}
			u = c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?" + v.Encode())
		} else {
			v := url.Values{
				"dir":   []string{dir},
				"limit": []string{fmt.Sprint(limit)},
				"page":  []string{fmt.Sprint(page)},
				"order": []string{"name"},
				"desc":  []string{"0"},
				"web":   []string{"5"},
			}
			u = "https://pan.baidu.com/api/list?" + v.Encode()
		}
		var out struct {
			envelope
			List []*Entry `json:"list"`
		}
		if err := c.callJSON(httpGET, u, nil, &out); err != nil {
			return all, err
		}
		all = append(all, out.List...)
		if len(out.List) < limit {
			return all, nil
		}
	}
	return all, nil
}

// EntryByPath 通过完整路径取条目: 列出父目录后按文件名匹配。
func (c *Client) EntryByPath(p string) (*Entry, error) {
	parent, base := path.Split(p)
	parent = path.Clean("/" + parent)
	base = path.Clean(base)
	if base == "/" || base == "." {
		return nil, fmt.Errorf("路径 %q 不是文件", p)
	}
	entries, err := c.List(parent)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.ServerFilename == base || path.Clean(e.Path) == path.Clean(p) {
			return e, nil
		}
	}
	return nil, &APIError{Errno: -9, Message: "文件不存在: " + p}
}

// Mkdir 创建目录(逐级创建缺失的父目录)。
// 使用 /api/create?a=commit (isdir=1);filemanager 的 mkdir 接口已不可用。
func (c *Client) Mkdir(dirPath string) error {
	dirPath = path.Clean("/" + dirPath)
	if dirPath == "/" {
		return nil
	}
	if _, err := c.EntryByPath(dirPath); err == nil {
		return nil // 已存在
	}
	cur := ""
	for _, seg := range splitPath(dirPath) {
		cur += "/" + seg
		if _, err := c.EntryByPath(cur); err == nil {
			continue
		}
		var u string
		var f url.Values
		if c.InOAuth() {
			// 官方 xpan create 接口建目录
			u = c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?method=create")
			f = form("path", cur, "isdir", "1", "size", "0", "block_list", "[]", "uploadid", "")
		} else {
			u = "https://pan.baidu.com/api/create?a=commit"
			f = form("path", cur, "isdir", "1", "block_list", "[]")
		}
		var out struct {
			envelope
			FsID int64 `json:"fs_id"`
		}
		if err := c.callJSON(httpPOST, u, f, &out); err != nil {
			return err
		}
	}
	return nil
}

// MkdirOne 只创建最后一级目录(父目录须已存在),已存在时也返回成功。
// 递归上传时父目录已由遍历顺序保证存在,可省掉 Mkdir 的逐级探测。
func (c *Client) MkdirOne(dirPath string) error {
	dirPath = path.Clean("/" + dirPath)
	if dirPath == "/" {
		return nil
	}
	var u string
	var f url.Values
	if c.InOAuth() {
		u = c.addTokenParam("https://pan.baidu.com/rest/2.0/xpan/file?method=create")
		f = form("path", dirPath, "isdir", "1", "size", "0", "block_list", "[]", "uploadid", "")
	} else {
		u = "https://pan.baidu.com/api/create?a=commit"
		f = form("path", dirPath, "isdir", "1", "block_list", "[]")
	}
	var out struct {
		envelope
		FsID int64 `json:"fs_id"`
	}
	if err := c.callJSON(httpPOST, u, f, &out); err != nil {
		if _, e := c.EntryByPath(dirPath); e == nil {
			return nil // 并发或重跑时目录已存在
		}
		return err
	}
	return nil
}

// filemanagerResult 解析 xpan filemanager 的批量结果。
type filemanagerResult struct {
	envelope
	Info []struct {
		Errno  int    `json:"errno"`
		Path   string `json:"path"`
		ToPath string `json:"to_path"`
	} `json:"info"`
}

// xpanFileManager 调用 rest/2.0/xpan/file?method=filemanager。
// OAuth 模式带 access_token;Cookie 模式必须带 clienttype=4,否则 delete 报 8001。
func (c *Client) xpanFileManager(opera string, filelist any) error {
	fl, err := json.Marshal(filelist)
	if err != nil {
		return err
	}
	u := "https://pan.baidu.com/rest/2.0/xpan/file?method=filemanager&opera=" + opera
	if c.InOAuth() {
		u = c.addTokenParam(u)
	} else {
		u += "&app_id=" + AppID + "&clienttype=4&async=1"
	}
	var out filemanagerResult
	if err := c.callJSON(httpPOST, u, form("filelist", string(fl)), &out); err != nil {
		return err
	}
	for i, item := range out.Info {
		if item.Errno != 0 {
			return fmt.Errorf("第 %d 项操作失败: errno=%d (%s)", i+1, item.Errno, errnoMessage(item.Errno))
		}
	}
	return nil
}

// Delete 删除一个或多个文件/目录(移入回收站)。
func (c *Client) Delete(paths ...string) error {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		cleaned = append(cleaned, path.Clean("/"+p))
	}
	return c.xpanFileManager("delete", cleaned)
}

// Rename 重命名(在同一目录内)。
func (c *Client) Rename(p, newName string) error {
	item := []map[string]string{{"path": path.Clean("/" + p), "newname": newName}}
	return c.xpanFileManager("rename", item)
}

// Move 移动文件到目标目录,或移动并改名(当 dst 文件名与 src 不同时)。
func (c *Client) Move(src, dst string) error {
	src = path.Clean("/" + src)
	dst = path.Clean("/" + dst)
	// 若 dst 是已存在的目录,移入该目录
	if e, err := c.EntryByPath(dst); err == nil && e.IsDir == 1 {
		dst = path.Join(dst, path.Base(src))
	}
	item := []map[string]string{
		{"path": src, "dest": path.Dir(dst), "newname": path.Base(dst)},
	}
	return c.xpanFileManager("move", item)
}

func splitPath(p string) []string {
	var segs []string
	for _, s := range splitString(p, '/') {
		if s != "" {
			segs = append(segs, s)
		}
	}
	return segs
}

func splitString(s string, sep byte) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}
