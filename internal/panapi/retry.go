package panapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ------ 错误分类 ------

// httpStatusError 是 HTTP 状态码层面的错误(非 200)。
type httpStatusError struct {
	Code int
	Body string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Code, truncate(e.Body, 200))
}

// throttleErrno 会触发全局限流的 errno 集合。
var throttleErrno = map[int]bool{
	31034: true, // 接口频控
	-66:   true, // 风控拒绝
	-62:   true, // 风控验证码
}
// fatalErrno 不应重试的业务错误。
var fatalErrno = map[int]bool{
	-1: true, -2: true, -4: true, -6: true, -7: true, -8: true, -9: true,
	-10: true, 2: true, 4: true, 12: true, 105: true,
}

// fatalErr 包裹后该错误不再重试(如 JSON 解析失败)。
type fatalErr struct{ error }

func (e fatalErr) Unwrap() error { return e.error }

// isRetryable 判断错误是否值得重试。
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var fe fatalErr
	if errors.As(err, &fe) {
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Code == http.StatusForbidden ||
			statusErr.Code == http.StatusTooManyRequests ||
			statusErr.Code >= 500
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return throttleErrno[apiErr.Errno]
	}
	// 其余(网络错误、超时、连接重置等)一律可重试
	return true
}

// noteThrottle 若是频控类错误,记录全局冷却时间。
func noteThrottle(err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if throttleErrno[apiErr.Errno] {
			NoteThrottled(30 * time.Second)
		}
		return
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		// 下载直链的风控错误以 JSON body 形式返回(HTTP 403 + error_code 31326)
		if strings.Contains(statusErr.Body, "31326") || strings.Contains(statusErr.Body, "31034") {
			NoteThrottled(30 * time.Second)
		}
	}
}

// ------ 全局频控冷却 ------

var throttleUntil atomic.Int64 // unix nanos

// NoteThrottled 记录全局冷却窗口(所有下载/上传 worker 共享)。
func NoteThrottled(d time.Duration) {
	until := time.Now().Add(d).UnixNano()
	for {
		cur := throttleUntil.Load()
		if until <= cur || throttleUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

// WaitIfThrottled 若处于冷却窗口则阻塞等待(ctx 可取消)。
func WaitIfThrottled(ctx context.Context) {
	for {
		rem := throttleUntil.Load() - time.Now().UnixNano()
		if rem <= 0 {
			return
		}
		wait := time.Duration(rem)
		if wait > 2*time.Second {
			wait = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// ------ 统一重试 ------

// WithRetry 对 op 做最多 maxAttempts 次执行:网络错误/5xx/403/频控
// 按指数退避(500ms 起,带随机抖动)重试;业务错误立即返回。
func WithRetry(ctx context.Context, maxAttempts int, op func() error) error {
	var last error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		WaitIfThrottled(ctx)
		if attempt > 0 {
			backoff := time.Duration(500<<uint(attempt-1))*time.Millisecond +
				time.Duration(rand.Intn(250))*time.Millisecond
			if backoff > 8*time.Second {
				backoff = 8 * time.Second
			}
			select {
			case <-ctx.Done():
				return last
			case <-time.After(backoff):
			}
		}
		last = op()
		if last == nil {
			return nil
		}
		noteThrottle(last)
		if !isRetryable(last) {
			return last
		}
	}
	return last
}

// ------ 共享 HTTP 传输层 ------

// sharedTransport 供 dlink 下载/预取/分片上传共用的连接池:
// HTTP/1.1(禁 H2)、较大连接池(并行 Range 请求需要)。
var sharedTransport = &http.Transport{
	TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	MaxIdleConnsPerHost: 32,
	MaxConnsPerHost:     0,
	IdleConnTimeout:     90 * time.Second,
}
