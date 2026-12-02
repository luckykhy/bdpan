package cli

import (
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"

	"bdpan/internal/panapi"
)

// cmdDlDebug 调试 OAuth dlink 的 Range 行为(工程诊断命令)。
// 用法: bdpan dldebug <远端路径> [本地对照文件]
func cmdDlDebug(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: bdpan dldebug <远端路径> [本地对照文件]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	info, err := c.GetDlink(args[0])
	if err != nil {
		return err
	}
	u := c.DlinkURL(info.Dlink)
	fmt.Println("InOAuth:", c.InOAuth(), " Size:", info.Size)

	var local []byte
	if len(args) > 1 {
		local, err = os.ReadFile(args[1])
		if err != nil {
			return err
		}
	}

	client := &http.Client{Transport: &http.Transport{
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConnsPerHost: 32,
	}}
	fetch := func(rng string) ([]byte, *http.Response, error) {
		req, _ := http.NewRequestWithContext(context.Background(), "GET", u, nil)
		req.Header.Set("User-Agent", panapi.NetdiskUA)
		req.Header.Set("Range", rng)
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return data, resp, err
	}

	// 1. 串行 5 块
	fmt.Println("---- 串行 5 x 4MB ----")
	for i := 0; i < 5; i++ {
		lo, hi := int64(i)*4194304, (int64(i)+1)*4194304-1
		rng := fmt.Sprintf("bytes=%d-%d", lo, hi)
		data, resp, err := fetch(rng)
		if err != nil {
			fmt.Println(rng, "ERR", err)
			continue
		}
		sum := md5.Sum(data)
		line := fmt.Sprintf("blk%d HTTP=%d CR=%q len=%d md5=%s", i, resp.StatusCode,
			resp.Header.Get("Content-Range"), len(data), hex.EncodeToString(sum[:8]))
		if local != nil && lo+int64(len(data)) <= int64(len(local)) {
			lsum := md5.Sum(local[lo : lo+int64(len(data))])
			line += " localMatch=" + fmt.Sprint(sum == lsum)
		}
		fmt.Println(line)
	}

	// 2. 并发 5 块
	fmt.Println("---- 并发 5 x 4MB ----")
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lo, hi := int64(i)*4194304, (int64(i)+1)*4194304-1
			rng := fmt.Sprintf("bytes=%d-%d", lo, hi)
			data, resp, err := fetch(rng)
			if err != nil {
				fmt.Println(rng, "ERR", err)
				return
			}
			sum := md5.Sum(data)
			line := fmt.Sprintf("blk%d HTTP=%d CR=%q len=%d md5=%s", i, resp.StatusCode,
				resp.Header.Get("Content-Range"), len(data), hex.EncodeToString(sum[:8]))
			if local != nil && lo+int64(len(data)) <= int64(len(local)) {
				lsum := md5.Sum(local[lo : lo+int64(len(data))])
				line += " localMatch=" + fmt.Sprint(sum == lsum)
			}
			fmt.Println(line)
		}(i)
	}
	wg.Wait()
	return nil
}
