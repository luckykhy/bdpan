package webdavsrv

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"bdpan/internal/webdavsrv/webdav"
)

// newDavForBackend 为一个 memBackend 起独立内容服务器并包成 DavFS。
func newDavForBackend(t *testing.T, b *memBackend) *DavFS {
	t.Helper()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	b.baseURL = content.URL
	dav, err := NewDavFS(b, "/", 30*time.Second, t.TempDir())
	if err != nil {
		t.Fatalf("NewDavFS: %v", err)
	}
	return dav
}

func newRouterServer(t *testing.T, mounts map[string]webdav.FileSystem, names []string) *httptest.Server {
	t.Helper()
	rfs := NewRouterFS(mounts, names)
	handler := &webdav.Handler{FileSystem: rfs, LockSystem: webdav.NewMemLS()}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func req(t *testing.T, method, url string, body []byte, hdr map[string]string) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	r, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("req: %v", err)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

// TestRouterRouting: 根列出两个后端;读写各自落到对应后端;跨后端隔离。
func TestRouterRouting(t *testing.T) {
	a := newMemBackend(false, false)
	a.addFile("/afile.txt", []byte("AAA-content"))
	b := newMemBackend(false, false)
	b.addFile("/bfile.txt", []byte("BBB-content"))
	srv := newRouterServer(t,
		map[string]webdav.FileSystem{"alpha": newDavForBackend(t, a), "beta": newDavForBackend(t, b)},
		[]string{"alpha", "beta"})

	// PROPFIND / depth1 → 恰好列出 alpha、beta
	resp := req(t, "PROPFIND", srv.URL+"/", nil, map[string]string{"Depth": "1"})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 207 {
		t.Fatalf("root PROPFIND status=%d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "alpha") || !strings.Contains(string(body), "beta") {
		t.Fatalf("root listing missing providers: %s", body)
	}
	// 根列表不应直接含后端内部文件
	if strings.Contains(string(body), "afile.txt") {
		t.Fatalf("root listing leaked inner file at depth1: %s", body)
	}

	// GET /alpha/afile.txt
	resp = req(t, "GET", srv.URL+"/alpha/afile.txt", nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "AAA-content" {
		t.Fatalf("read alpha got %q", got)
	}
	// GET /beta/bfile.txt
	resp = req(t, "GET", srv.URL+"/beta/bfile.txt", nil, nil)
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "BBB-content" {
		t.Fatalf("read beta got %q", got)
	}

	// PUT /alpha/new.txt 只进 alpha
	resp = req(t, "PUT", srv.URL+"/alpha/new.txt", []byte("written"), nil)
	if resp.StatusCode != 201 && resp.StatusCode != 204 && resp.StatusCode != 200 {
		t.Fatalf("PUT status=%d", resp.StatusCode)
	}
	resp.Body.Close()
	a.mu.Lock()
	inA := string(a.blobs["/new.txt"])
	a.mu.Unlock()
	b.mu.Lock()
	_, inB := b.blobs["/new.txt"]
	b.mu.Unlock()
	if inA != "written" {
		t.Fatalf("PUT did not land in alpha: %q", inA)
	}
	if inB {
		t.Fatalf("PUT leaked into beta")
	}

	// 未知后端 → 404
	resp = req(t, "GET", srv.URL+"/gamma/x.txt", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("unknown provider status=%d want 404", resp.StatusCode)
	}
}

// TestRouterRootReadOnly: 禁止在根/后端根上建、删、改名。
func TestRouterRootReadOnly(t *testing.T) {
	a := newMemBackend(false, false)
	a.addFile("/f.txt", []byte("x"))
	srv := newRouterServer(t,
		map[string]webdav.FileSystem{"alpha": newDavForBackend(t, a)},
		[]string{"alpha"})

	// MKCOL /newprov → 拒绝
	resp := req(t, "MKCOL", srv.URL+"/newprov", nil, nil)
	resp.Body.Close()
	if resp.StatusCode == 201 {
		t.Fatalf("MKCOL at root should be rejected")
	}
	// DELETE /alpha → 拒绝(不能删整个后端)
	resp = req(t, "DELETE", srv.URL+"/alpha", nil, nil)
	resp.Body.Close()
	if resp.StatusCode == 204 || resp.StatusCode == 200 {
		t.Fatalf("DELETE whole provider should be rejected")
	}
	// MOVE /alpha/f.txt -> /beta/f.txt(跨后端)→ 拒绝
	resp = req(t, "MOVE", srv.URL+"/alpha/f.txt", nil, map[string]string{"Destination": srv.URL + "/beta/f.txt"})
	resp.Body.Close()
	if resp.StatusCode == 201 || resp.StatusCode == 204 {
		t.Fatalf("cross-provider MOVE should be rejected")
	}
	// 同后端内 MOVE 允许
	resp = req(t, "MOVE", srv.URL+"/alpha/f.txt", nil, map[string]string{"Destination": srv.URL + "/alpha/g.txt"})
	resp.Body.Close()
	if resp.StatusCode != 201 && resp.StatusCode != 204 {
		t.Fatalf("same-provider MOVE should succeed, got %d", resp.StatusCode)
	}
}
