// Package panapi 封装百度网盘的 Cookie 直连接口
// (参考 BaiduPCS-Go 的路线: pan.baidu.com 的 web 接口 + pcs 上传下载通道)。
package panapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NetdiskUA 是官方客户端使用的 User-Agent,
// 下载通道(dlink)必须使用 netdisk 系 UA,否则会被拒绝(403)。
const NetdiskUA = "netdisk;P2SP;3.0.0.8;netdisk;11.12.3;ANG-AN00;android-android;10.0;JSbridge4.4.0;jointBridge;1.1.0;"

// AppID 是第三方工具通用的应用 ID(与 BaiduPCS-Go 一致)。
const AppID = "250528"

// Client 是百度网盘 API 客户端。
// 双模式: AccessToken 为空时走 Cookie(web 接口);非空时走官方 xpan 接口(沙箱目录)。
type Client struct {
	BDUSS       string
	STOKEN      string
	AccessToken string
}

// NewClient 创建客户端。
func NewClient(bduss, stoken string) *Client {
	return &Client{BDUSS: bduss, STOKEN: stoken}
}

// APIError 是百度接口返回的业务错误(errno != 0)。
type APIError struct {
	Errno   int
	Message string
	URL     string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("百度网盘接口错误 errno=%d (%s) url=%s", e.Errno, e.Message, e.URL)
}

// errnoMessages 是常见 errno 的含义(部分参考 BaiduPCS-Go)。
var errnoMessages = map[int]string{
	-1:    "文件或目录不存在",
	-2:    "参数错误",
	-3:    "会员有效期到 2033 年或配置异常",
	-4:    "登录凭证已失效(需要重新登录)",
	-6:    "身份验证失败,Cookie 无效或已过期",
	-7:    "文件或目录名错误或无法访问",
	-8:    "文件已存在(同名文件冲突)",
	-9:    "文件不存在",
	-10:   "云盘容量已满",
	-62:   "命中风控,需要验证码",
	-66:   "命中风控,请求被拒绝",
	-70:   "上传文件命中黑名单",
	111:   "access token 或凭据错误",
	2:     "参数错误",
	4:     "文件数量超限",
	12:    "文件已存在",
	105:   "请求错误",
	31034: "命中接口频控,请稍后再试",
}

func errnoMessage(errno int) string {
	if m, ok := errnoMessages[errno]; ok {
		return m
	}
	return "未知错误"
}

func (c *Client) cookieString() string {
	s := "BDUSS=" + c.BDUSS
	if c.STOKEN != "" {
		s += "; STOKEN=" + c.STOKEN
	}
	return s
}

// InOAuth 是否处于 OAuth 模式。
func (c *Client) InOAuth() bool { return c.AccessToken != "" }

// IsAuthError 判断错误是否属于"登录凭据失效/未授权"
// (Cookie 过期 -6、token 失效 -4/111、HTTP 401)。
func IsAuthError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Errno {
		case -6, -4, 111:
			return true
		}
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Code == http.StatusUnauthorized
	}
	return false
}

// addTokenParam 给 xpan 接口 URL 追加 access_token 参数。
func (c *Client) addTokenParam(rawURL string) string {
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + "access_token=" + url.QueryEscape(c.AccessToken)
}

// DlinkURL 构造下载直链的最终 URL:
// OAuth 模式追加 access_token;Cookie 模式追加 app_id 并切换 http 通道。
func (c *Client) DlinkURL(dlink string) string {
	if c.InOAuth() {
		return c.addTokenParam(dlink)
	}
	u := PCSHTTPURL(dlink + "&app_id=" + AppID)
	if strings.HasPrefix(u, "//") {
		u = "https:" + u
	}
	return u
}

// baseHeaders 返回通用请求头。
// 关键: token 请求(access_token= 的 URL)绝不能同时携带 Cookie,
// 双身份并存会触发 31326 "user is not authorized"。
func (c *Client) baseHeaders(rawURL string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", NetdiskUA)
	if c.BDUSS != "" && !(c.InOAuth() && strings.Contains(rawURL, "access_token=")) {
		h.Set("Cookie", c.cookieString())
		h.Set("Referer", "https://pan.baidu.com/")
	}
	return h
}

// doRequest 执行一个 HTTP 请求并返回 body。
// 如果 form != nil,以 POST urlencoded 发送;否则 GET。
func (c *Client) doRequest(method, rawURL string, form url.Values) ([]byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, err
	}
	for k, vs := range c.baseHeaders(rawURL) {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Code: resp.StatusCode, Body: string(data)}
	}
	return data, nil
}

// envelope 是接口通用外层结构,任意接口都可以先解码 errno。
type envelope struct {
	Errno  int    `json:"errno"`
	Errmsg string `json:"errmsg"`
}

// callJSON 调用接口并把响应解码到 out(out 可为 nil)。
// 先检查外层 errno,再解码业务字段;网络/5xx/频控错误自动重试。
func (c *Client) callJSON(method, rawURL string, form url.Values, out any) error {
	return WithRetry(context.Background(), 3, func() error {
		data, err := c.doRequest(method, rawURL, form)
		if err != nil {
			return err
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			return fatalErr{fmt.Errorf("响应不是有效 JSON: %v: %s", err, truncate(string(data), 200))}
		}
		if env.Errno != 0 {
			msg := env.Errmsg
			if msg == "" {
				msg = errnoMessage(env.Errno)
			}
			return &APIError{Errno: env.Errno, Message: msg, URL: rawURL}
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fatalErr{fmt.Errorf("解析响应失败: %v", err)} // 业务已成功,解析失败不重试
			}
		}
		return nil
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
