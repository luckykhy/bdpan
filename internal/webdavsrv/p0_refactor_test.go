package webdavsrv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bdpan/internal/webdavsrv/webdav"
)

// memBackend 是纯内存 Backend,用于离线验证通用层的文件系统语义与分发。
// hashed 控制是否实现 HashingBackend;forceHTTP1 演练 prefetch 两种下载 client。
type memBackend struct {
	mu         sync.Mutex
	entries    map[string]Entry
	blobs      map[string][]byte
	hashed     bool
	forceHTTP1 bool
	baseURL    string
	expired    bool

	uploadCalls int
	hashedCalls int
	lastHash    PrecomputedHashes
}

func newMemBackend(hashed, forceHTTP1 bool) *memBackend {
	m := &memBackend{
		entries:    map[string]Entry{"/": {Name: "/", IsDir: true, Mtime: time.Now()}},
		blobs:      map[string][]byte{},
		hashed:     hashed,
		forceHTTP1: forceHTTP1,
	}
	return m
}

// hashedBackendMem 让类型断言仅在 hashed 时成立:用一个实现 HashingBackend 的包装类型。
type hashedMem struct{ *memBackend }

func (h *memBackend) Name() string { return "mem" }

func (h *memBackend) addFile(p string, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p = path.Clean("/" + p)
	h.entries[p] = Entry{Name: path.Base(p), Size: int64(len(data)), Mtime: time.Now()}
	h.blobs[p] = data
}

func (h *memBackend) List(dir string) ([]Entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.expired {
		return nil, fmt.Errorf("auth expired")
	}
	dir = path.Clean("/" + dir)
	var out []Entry
	for p, e := range h.entries {
		if p != dir && path.Dir(p) == dir {
			out = append(out, e)
		}
	}
	return out, nil
}

func (h *memBackend) Mkdir(dir string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir = path.Clean("/" + dir)
	h.entries[dir] = Entry{Name: path.Base(dir), IsDir: true, Mtime: time.Now()}
	return nil
}

func (h *memBackend) Delete(p string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p = path.Clean("/" + p)
	delete(h.entries, p)
	delete(h.blobs, p)
	return nil
}

func (h *memBackend) Move(old, new string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	old, new = path.Clean("/"+old), path.Clean("/"+new)
	e, ok := h.entries[old]
	if !ok {
		return fmt.Errorf("not found: %s", old)
	}
	e.Name = path.Base(new)
	delete(h.entries, old)
	h.entries[new] = e
	if data, ok := h.blobs[old]; ok {
		delete(h.blobs, old)
		h.blobs[new] = data
	}
	return nil
}

func (h *memBackend) ResolveDownload(p string) (*Download, error) {
	h.mu.Lock()
	data := h.blobs[path.Clean("/"+p)]
	h.mu.Unlock()
	if data == nil {
		return nil, fmt.Errorf("no such file %s", p)
	}
	return &Download{
		URL:        h.baseURL + "/" + strings.TrimPrefix(path.Clean("/"+p), "/"),
		Header:     map[string]string{"X-Test": "1"},
		TTL:        time.Hour,
		ForceHTTP1: h.forceHTTP1,
	}, nil
}

func (h *memBackend) storeUpload(localPath, remotePath string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	p := path.Clean("/" + remotePath)
	h.blobs[p] = b
	h.entries[p] = Entry{Name: path.Base(p), Size: int64(len(b)), Mtime: time.Now()}
	return nil
}

func (h *memBackend) Upload(ctx context.Context, localPath, remotePath string) error {
	h.mu.Lock()
	h.uploadCalls++
	h.mu.Unlock()
	return h.storeUpload(localPath, remotePath)
}

func (h *hashedMem) UploadHashed(ctx context.Context, localPath, remotePath string, ph PrecomputedHashes) error {
	h.mu.Lock()
	h.hashedCalls++
	h.lastHash = ph
	h.mu.Unlock()
	return h.storeUpload(localPath, remotePath)
}

func (h *memBackend) Probe(ctx context.Context) error { return nil }

// expiredReporter 实现凭据失效能力位。
type expiredReporter struct{ *memBackend }

func (e *expiredReporter) IsAuthExpired(err error) bool {
	return err != nil && strings.Contains(err.Error(), "auth expired")
}
func (e *expiredReporter) ExpiredHint() (string, []byte) {
	return "EXPIRED.txt", []byte("restore steps here")
}

// newHandlerServer 把 DavFS 挂到真实 webdav.Handler 上并起一个 httptest 服务。
// tmpDir 由调用方提供(便于个别测试自行管理上传残留)。
func newHandlerServer(t *testing.T, backend Backend, tmpDir string) (*httptest.Server, *memBackend) {
	t.Helper()
	// 内容服务器(支持 Range),供 ResolveDownload 使用
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := baseOf(backend)
		b.mu.Lock()
		data := b.blobs[path.Clean(r.URL.Path)]
		b.mu.Unlock()
		if data == nil {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, path.Base(r.URL.Path), time.Now(), bytes.NewReader(data))
	}))
	t.Cleanup(content.Close)

	b := baseOf(backend)
	b.baseURL = content.URL
	dav, err := NewDavFS(backend, "/", 30*time.Second, tmpDir)
	if err != nil {
		t.Fatalf("NewDavFS: %v", err)
	}
	handler := &webdav.Handler{FileSystem: dav, LockSystem: webdav.NewMemLS()}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, b
}

func baseOf(backend Backend) *memBackend {
	switch v := backend.(type) {
	case *memBackend:
		return v
	case *hashedMem:
		return v.memBackend
	case *expiredReporter:
		return v.memBackend
	case *quotaMem:
		return v.memBackend
	}
	panic("unknown backend")
}

// quotaMem 额外实现 QuotaBackend,返回固定容量,用于验证根目录 quota 属性注入。
type quotaMem struct {
	*memBackend
	total, used int64
}

func (q *quotaMem) Quota(ctx context.Context) (*Quota, error) {
	return &Quota{Total: q.total, Used: q.used, Available: q.total - q.used}, nil
}

func do(t *testing.T, method, url, body string, hdr map[string]string) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("newreq: %v", err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

// TestP0DirectoryOps 验证 Stat/MKCOL/DELETE/MOVE 走通 Backend.Mkdir/Delete/Move。
func TestP0DirectoryOps(t *testing.T) {
	b := newMemBackend(false, false)
	b.addFile("/hello.txt", []byte("world"))
	srv, _ := newHandlerServer(t, b, t.TempDir())

	// PROPFIND 根目录应含 hello.txt
	resp := do(t, "PROPFIND", srv.URL+"/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != 207 {
		t.Fatalf("PROPFIND status=%d want 207", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "hello.txt") {
		t.Fatalf("PROPFIND missing hello.txt: %s", body)
	}

	// MKCOL /photos
	resp = do(t, "MKCOL", srv.URL+"/photos", "", nil)
	if resp.StatusCode != 201 {
		t.Fatalf("MKCOL status=%d want 201", resp.StatusCode)
	}
	resp.Body.Close()
	if _, ok := b.entries["/photos"]; !ok {
		t.Fatalf("backend did not create /photos")
	}

	// MOVE /hello.txt -> /moved.txt
	resp = do(t, "MOVE", srv.URL+"/hello.txt", "", map[string]string{"Destination": srv.URL + "/moved.txt"})
	if resp.StatusCode != 201 && resp.StatusCode != 204 {
		t.Fatalf("MOVE status=%d want 201/204", resp.StatusCode)
	}
	resp.Body.Close()
	if _, ok := b.entries["/moved.txt"]; !ok {
		t.Fatalf("backend did not move to /moved.txt")
	}

	// DELETE /moved.txt
	resp = do(t, "DELETE", srv.URL+"/moved.txt", "", nil)
	if resp.StatusCode != 204 && resp.StatusCode != 200 {
		t.Fatalf("DELETE status=%d want 204", resp.StatusCode)
	}
	resp.Body.Close()
	if _, ok := b.entries["/moved.txt"]; ok {
		t.Fatalf("backend still has /moved.txt after delete")
	}
}

// TestP0ReadWithRange 验证 GET 走 resolveDownload->fetchRange->downloadClient,内容逐字节一致。
func TestP0ReadWithRange(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefghij"), 100) // 1000 bytes
	for _, force := range []bool{false, true} {
		b := newMemBackend(false, force)
		b.addFile("/data.bin", payload)
		srv, _ := newHandlerServer(t, b, t.TempDir())

		resp := do(t, "GET", srv.URL+"/data.bin", "", nil)
		if resp.StatusCode != 200 {
			t.Fatalf("force=%v GET status=%d want 200", force, resp.StatusCode)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("force=%v body mismatch: got %d bytes want %d", force, len(got), len(payload))
		}

		// 范围读: 前 10 字节
		resp = do(t, "GET", srv.URL+"/data.bin", "", map[string]string{"Range": "bytes=0-9"})
		if resp.StatusCode != 206 {
			t.Fatalf("force=%v range status=%d want 206", force, resp.StatusCode)
		}
		got, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "abcdefghij" {
			t.Fatalf("force=%v range body=%q want abcdefghij", force, got)
		}
	}
}

// TestP0WriteDispatchHashing 验证 HashingBackend 走 UploadHashed 且增量哈希被正确填充。
// (P0-fix: newWriteFile 现在初始化 contentMD5.h,消除了原 panfile.go 遗留的 nil panic。)
func TestP0WriteDispatchHashing(t *testing.T) {
	b := newMemBackend(true, false)
	hs := &hashedMem{b}
	srv, _ := newHandlerServer(t, hs, t.TempDir())

	content := []byte("payload-for-hash-check")
	resp, err := http.DefaultClient.Do(mustReq("PUT", srv.URL+"/new.txt", content))
	if err != nil {
		t.Fatalf("PUT errored (contentMD5 nil-panic regressed?): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 && resp.StatusCode != 204 {
		t.Fatalf("PUT status=%d want 201/204", resp.StatusCode)
	}
	if b.hashedCalls != 1 {
		t.Fatalf("expected UploadHashed once, got %d (Upload calls=%d)", b.hashedCalls, b.uploadCalls)
	}
	if b.uploadCalls != 0 {
		t.Fatalf("HashingBackend must not fall through to plain Upload")
	}
	if b.lastHash.Size != int64(len(content)) {
		t.Fatalf("PrecomputedHashes.Size=%d want %d", b.lastHash.Size, len(content))
	}
	if b.lastHash.ContentMD5 == "" || b.lastHash.SliceMD5 == "" {
		t.Fatalf("incremental hashes not populated: %+v", b.lastHash)
	}
	// 20 字节 < 4MB 单块,应产出一个分片 md5
	if len(b.lastHash.BlockList) != 1 {
		t.Fatalf("BlockList len=%d want 1", len(b.lastHash.BlockList))
	}
	if string(b.blobs["/new.txt"]) != string(content) {
		t.Fatalf("stored bytes mismatch")
	}
}

func mustReq(method, url string, body []byte) *http.Request {
	r, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	return r
}

// TestP0WriteDispatchPlain 验证非 HashingBackend 走 Upload(只传路径)。
func TestP0WriteDispatchPlain(t *testing.T) {
	b := newMemBackend(false, false) // 纯 *memBackend 不实现 HashingBackend
	srv, _ := newHandlerServer(t, b, t.TempDir())

	resp := do(t, "PUT", srv.URL+"/plain.txt", "hello-plain", nil)
	if resp.StatusCode != 201 && resp.StatusCode != 204 {
		t.Fatalf("PUT status=%d want 201/204", resp.StatusCode)
	}
	resp.Body.Close()
	if b.uploadCalls != 1 {
		t.Fatalf("expected Upload once, got %d (hashedCalls=%d)", b.uploadCalls, b.hashedCalls)
	}
	if b.hashedCalls != 0 {
		t.Fatalf("non-hashing backend must not call UploadHashed")
	}
	if string(b.blobs["/plain.txt"]) != "hello-plain" {
		t.Fatalf("stored bytes mismatch")
	}
}

// TestP0ExpiredDegrade 验证后端实现 AuthExpiredReporter 时,凭据失效降级为虚拟提示文件。
func TestP0ExpiredDegrade(t *testing.T) {
	b := newMemBackend(false, false)
	b.expired = true
	er := &expiredReporter{b}
	srv, base := newHandlerServer(t, er, t.TempDir())

	resp := do(t, "PROPFIND", srv.URL+"/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != 207 {
		t.Fatalf("PROPFIND status=%d want 207", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "EXPIRED.txt") {
		t.Fatalf("expired hint not listed: %s", body)
	}

	// 读取虚拟提示文件
	resp = do(t, "GET", srv.URL+"/EXPIRED.txt", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET hint status=%d want 200", resp.StatusCode)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "restore steps here" {
		t.Fatalf("hint content=%q", got)
	}
	_ = base
}

// doPropfind 发一个 PROPFIND,可选带 XML 请求体(空体= allprop)。
func doPropfind(t *testing.T, url, depth, body string) string {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest("PROPFIND", url, rd)
	if err != nil {
		t.Fatalf("propfind req: %v", err)
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("propfind: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 207 {
		t.Fatalf("propfind status=%d want 207", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestP0QuotaRootPropfind 验证支持 QuotaBackend 时,根目录 PROPFIND(allprop 与具名)
// 都带上 RFC 4331 的 quota-used-bytes / quota-available-bytes,且数字正确。
func TestP0QuotaRootPropfind(t *testing.T) {
	const total = int64(2199023255552) // 2 TiB
	const used = int64(1073741824)     // 1 GiB
	b := newMemBackend(false, false)
	b.addFile("/hello.txt", []byte("world"))
	srv, _ := newHandlerServer(t, &quotaMem{memBackend: b, total: total, used: used}, t.TempDir())

	avail := total - used
	all := doPropfind(t, srv.URL+"/", "0", "") // 空体 -> allprop
	if !strings.Contains(all, "quota-available-bytes") || !strings.Contains(all, "quota-used-bytes") {
		t.Fatalf("allprop root missing quota props:\n%s", all)
	}
	if !strings.Contains(all, strconv.FormatInt(used, 10)) || !strings.Contains(all, strconv.FormatInt(avail, 10)) {
		t.Fatalf("quota numbers wrong (used=%d avail=%d):\n%s", used, avail, all)
	}

	named := `<A:propfind xmlns:A="DAV:"><A:prop><A:quota-available-bytes/></A:prop></A:propfind>`
	got := doPropfind(t, srv.URL+"/", "0", named)
	if !strings.Contains(got, "quota-available-bytes") || !strings.Contains(got, strconv.FormatInt(avail, 10)) {
		t.Fatalf("named quota-available-bytes missing/wrong:\n%s", got)
	}
}

// TestP0NoQuotaNoProps 验证后端不支持 QuotaBackend 时,根目录不出现 quota 属性(隔离)。
func TestP0NoQuotaNoProps(t *testing.T) {
	b := newMemBackend(false, false)
	b.addFile("/a.txt", []byte("x"))
	srv, _ := newHandlerServer(t, b, t.TempDir())
	got := doPropfind(t, srv.URL+"/", "0", "")
	if strings.Contains(got, "quota-available-bytes") || strings.Contains(got, "quota-used-bytes") {
		t.Fatalf("non-quota backend must not emit quota props:\n%s", got)
	}
}
