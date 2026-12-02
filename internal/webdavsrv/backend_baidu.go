package webdavsrv

import (
	"context"
	"time"

	"bdpan/internal/panapi"
)

// baiduBackend 把 *panapi.Client 适配成通用 Backend。
// 百度是第一个后端,充当抽象层的回归基准;百度专属的秒传哈希、netdisk UA、
// HTTP/1.1 强制、凭据失效提示全部通过能力位(HashingBackend/AuthExpiredReporter)表达。
type baiduBackend struct {
	c             *panapi.Client
	uploadThreads int
}

// 编译期确认百度后端实现全部所需接口。
var (
	_ Backend             = (*baiduBackend)(nil)
	_ HashingBackend      = (*baiduBackend)(nil)
	_ AuthExpiredReporter = (*baiduBackend)(nil)
	_ QuotaBackend        = (*baiduBackend)(nil)
)

// NewBaiduBackend 创建百度后端。uploadThreads 默认 6。
func NewBaiduBackend(c *panapi.Client) *baiduBackend {
	return &baiduBackend{c: c, uploadThreads: 6}
}

// SetUploadThreads 设置 PUT 收尾时的分片上传并发数。
func (b *baiduBackend) SetUploadThreads(n int) { b.uploadThreads = n }

func (b *baiduBackend) Name() string { return "baidu" }

func (b *baiduBackend) List(dir string) ([]Entry, error) {
	es, err := b.c.List(dir)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(es))
	for _, e := range es {
		out = append(out, Entry{
			Name:  e.ServerFilename,
			IsDir: e.IsDir == 1,
			Size:  e.Size,
			Mtime: time.Unix(e.ServerMtime, 0),
		})
	}
	return out, nil
}

func (b *baiduBackend) Mkdir(dir string) error     { return b.c.Mkdir(dir) }
func (b *baiduBackend) Delete(p string) error      { return b.c.Delete(p) }
func (b *baiduBackend) Move(old, new string) error { return b.c.Move(old, new) }

// ResolveDownload 把百度 dlink 组装成通用直链:最终 URL(DlinkURL 处理 token/http 降级)、
// netdisk UA + BDUSS cookie 必需头、1 小时有效期、强制 HTTP/1.1。
func (b *baiduBackend) ResolveDownload(p string) (*Download, error) {
	info, err := b.c.GetDlink(p)
	if err != nil {
		return nil, err
	}
	h := map[string]string{"User-Agent": panapi.NetdiskUA}
	if b.c.BDUSS != "" && !b.c.InOAuth() {
		h["Cookie"] = "BDUSS=" + b.c.BDUSS
	}
	return &Download{
		URL:        b.c.DlinkURL(info.Dlink),
		Header:     h,
		TTL:        time.Hour,
		ForceHTTP1: true,
	}, nil
}

// Upload 是通用整文件上传路径(不依赖写时哈希);百度主用 UploadHashed。
func (b *baiduBackend) Upload(ctx context.Context, localPath, remotePath string) error {
	_, err := b.c.UploadFile(ctx, localPath, remotePath, true, b.uploadThreads, nil)
	return err
}

// UploadHashed 复用写过程中算好的哈希走百度秒传/分片管线(overwrite=true,无续传状态文件)。
func (b *baiduBackend) UploadHashed(ctx context.Context, localPath, remotePath string, h PrecomputedHashes) error {
	ph := panapi.PrecomputedHashes{
		Size:       h.Size,
		ContentMD5: h.ContentMD5,
		SliceMD5:   h.SliceMD5,
		BlockList:  h.BlockList,
	}
	_, err := b.c.UploadFileHashed(ctx, localPath, remotePath, ph, true, b.uploadThreads, nil, "")
	return err
}

// Probe 直接探测网盘连通性(不走缓存,15s 超时由调用方 ctx 控制)。
func (b *baiduBackend) Probe(ctx context.Context) error {
	ch := make(chan error, 1)
	go func() {
		_, err := b.c.List("/")
		ch <- err
	}()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Quota 返回百度真实容量(字节)。Cookie 模式经 /api/quota 获取;
// 当前配置同时带 BDUSS 时,即使处于 OAuth 也能用 Cookie 端点取到。
func (b *baiduBackend) Quota(ctx context.Context) (*Quota, error) {
	q, err := b.c.Quota()
	if err != nil {
		return nil, err
	}
	avail := q.Total - q.Used
	if avail < 0 {
		avail = 0
	}
	return &Quota{Total: q.Total, Used: q.Used, Available: avail}, nil
}

// baiduExpiredName 是凭据失效时根目录里的虚拟提示文件名。
const baiduExpiredName = "【重要】网盘登录已过期-点开看恢复方法.txt"

// IsAuthExpired 判断错误是否属于百度登录凭据失效(BDUSS/STOKEN 过期、token 失效、401)。
func (b *baiduBackend) IsAuthExpired(err error) bool { return panapi.IsAuthError(err) }

// ExpiredHint 返回凭据失效时展示在根目录的提示文件(UTF-8 BOM 便于记事本识别)。
func (b *baiduBackend) ExpiredHint() (string, []byte) {
	body := "⚠ 网盘登录已过期\n" +
		"==================\n\n" +
		"百度网盘的登录凭据已失效,所以这个盘里暂时看不到文件。\n\n" +
		"恢复方法(任选其一,在 PowerShell 或 CMD 中执行):\n\n" +
		"  1) bdpan oauth            ← 推荐:浏览器点一次授权,token 长期自动续期\n" +
		"  2) bdpan login            ← 重新粘贴 BDUSS\n\n" +
		"完成后最长 1 小时内本盘自动恢复;想立即恢复,请以管理员运行:\n\n" +
		"  nssm restart bdpan-webdav\n\n" +
		"恢复后本提示文件会自动消失,原文件原样保留,数据没有丢失。\n\n" +
		"—— bdpan 自动生成于 " + time.Now().Format("2006-01-02 15:04") + "\n"
	bom := []byte{0xEF, 0xBB, 0xBF}
	return baiduExpiredName, append(bom, []byte(body)...)
}
