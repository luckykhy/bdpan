package webdavsrv

import (
	"context"
	"crypto/tls"
	"net/http"
	"time"
)

// Entry 是后端返回的通用目录条目。各家后端把自身响应(百度 panapi.Entry 等)
// 映射到这个统一形状,通用层只认 Name/IsDir/Size/Mtime。
type Entry struct {
	Name  string
	IsDir bool
	Size  int64
	Mtime time.Time
}

// Download 描述"怎么把这个文件拉下来":直链 + 必需请求头 + 有效期。
// 七家(百度 dlink、夸克 302、蓝奏解析直链、GitHub/Gitee raw、OneDrive CDN、华为文件 URL)
// 形状统一,Range 拉流/刷新重试/并行预取全部留在通用层,后端永远不碰字节流。
type Download struct {
	URL        string            // 直链(可能是 302 解析后的最终 URL)
	Header     map[string]string // 必需请求头(UA/Referer/Cookie/Authorization)
	TTL        time.Duration     // 直链有效期(进通用直链缓存)
	ForceHTTP1 bool              // 强制 HTTP/1.1(百度 d.pcs 对 H2 间歇 403)
}

// Backend 是通用层对一个数据源(网盘/git 主机)所需能力的全部依赖。
// 从现有 PanFS 实际调用面反推,不预支未来。
type Backend interface {
	Name() string                                   // "baidu"/"quark"/"github"/...
	List(dir string) ([]Entry, error)               // 列目录(后端自行翻页)
	Mkdir(dir string) error                         // 建目录(git 后端可返回成功但零请求)
	Delete(path string) error                       // 递归删除
	Move(old, new string) error                     // 重命名/移动
	ResolveDownload(path string) (*Download, error) // 只拿直链,不拉流
	Upload(ctx context.Context, localPath, remotePath string) error
	Probe(ctx context.Context) error // watchdog 探测
}

// PrecomputedHashes 是写过程中顺手算出的校验值,供能秒传/分片校验的后端复用,
// 避免 Close 后重读临时文件。字段形状按百度秒传协议(ContentMD5/SliceMD5/分片列表)。
type PrecomputedHashes struct {
	Size       int64
	ContentMD5 string
	SliceMD5   string
	BlockList  []string
}

// HashingBackend 是可选能力位:后端能利用写过程中增量算好的哈希(仅百度实现)。
// 通用层做类型断言——是就传哈希、否则只传本地路径让后端自己算校验和。
type HashingBackend interface {
	UploadHashed(ctx context.Context, localPath, remotePath string, hashes PrecomputedHashes) error
}

// AuthExpiredReporter 是可选能力位:后端能判断"登录凭据已失效"这类错误,
// 并给出在根目录展示的虚拟提示文件(点开盘符即可看到恢复方法)。
type AuthExpiredReporter interface {
	IsAuthExpired(err error) bool
	ExpiredHint() (name string, content []byte)
}

// Quota 是后端容量(字节)。Available = Total - Used(不小于 0)。
type Quota struct {
	Total     int64
	Used      int64
	Available int64
}

// QuotaBackend 是可选能力位:后端能报告真实容量。通用层据此在根目录 PROPFIND
// 注入 RFC 4331 的 DAV:quota-used-bytes / DAV:quota-available-bytes,
// 让支持该标准的客户端显示真实盘符容量(而非占位值)。取不到时静默不注入。
type QuotaBackend interface {
	Quota(ctx context.Context) (*Quota, error)
}

// ------ 通用下载传输层(与后端无关) ------

// http1Transport 强制 HTTP/1.1(禁 H2)、较大连接池(并行 Range 预取需要),
// 与分片下载语义对齐。ForceHTTP1 的直链走这个 client。
var http1Transport = &http.Transport{
	TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	MaxIdleConnsPerHost: 32,
	MaxConnsPerHost:     0,
	IdleConnTimeout:     90 * time.Second,
}

var (
	http1DownloadClient   = &http.Client{Timeout: 0, Transport: http1Transport}
	defaultDownloadClient = &http.Client{Timeout: 0} // 允许 H2,无总超时(大文件流式)
)

// downloadClient 按直链能力位选择下载 HTTP 客户端。
func downloadClient(forceHTTP1 bool) *http.Client {
	if forceHTTP1 {
		return http1DownloadClient
	}
	return defaultDownloadClient
}
