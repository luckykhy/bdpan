package panapi

import (
	"net/http"
	"strings"
)

// DownloadHTTPClient 是用于 dlink 下载的专用客户端:
// 1. 强制 HTTP/1.1 (Go 默认的 HTTP/2 访问 d.pcs.baidu.com 会间歇性 403)
// 2. 不设总超时(大文件流式下载)
// 3. 共享传输层,连接池支持并行 Range 请求
var DownloadHTTPClient = &http.Client{
	Timeout:   0,
	Transport: sharedTransport,
}

// PCSHTTPURL 把 d.pcs.baidu.com 的 https 直链替换为 http(与上传分片通道一致)。
func PCSHTTPURL(u string) string {
	if strings.HasPrefix(u, "https://d.pcs.baidu.com") {
		return "http://" + u[len("https://"):]
	}
	return u
}
