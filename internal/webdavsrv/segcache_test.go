package webdavsrv

import (
	"sync"
	"sync/atomic"
	"testing"
)

func readAll(t *testing.T, e *segEntry, n int) string {
	t.Helper()
	out := make([]byte, 0, n)
	tmp := make([]byte, n)
	for len(out) < n {
		got, err := e.read(tmp[:n-len(out)], len(out))
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("读取失败: %v", err)
		}
		out = append(out, tmp[:got]...)
	}
	return string(out)
}

// 同一段重复读取只应触发一次下载。
func TestSegCacheHit(t *testing.T) {
	c := newSegCache(1 << 20)
	var calls int32
	fetch := func(e *segEntry) error {
		atomic.AddInt32(&calls, 1)
		e.append([]byte("hello"))
		return nil
	}
	k := segKey{net: "/a.bin", size: 100, mtime: 1, idx: 0}
	for i := 0; i < 3; i++ {
		e := c.get(k, 5, fetch)
		if got := readAll(t, e, 5); got != "hello" {
			t.Fatalf("第 %d 次取段: %q", i, got)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("命中缓存时不应重复下载,实际下载 %d 次", n)
	}
}

// 并发请求同一段时只下载一次(single-flight),且数据可边下边读。
func TestSegCacheSingleFlight(t *testing.T) {
	c := newSegCache(1 << 20)
	var calls int32
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	fetch := func(e *segEntry) error {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })
		<-release
		e.append([]byte("pay"))
		e.append([]byte("load"))
		return nil
	}
	k := segKey{net: "/b.bin", size: 100, mtime: 1, idx: 2}

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan string, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			e := c.get(k, 7, fetch)
			// 数据边下边读: 循环读到 7 字节为止
			if got := readAll(t, e, 7); got != "payload" {
				errs <- "内容不符: " + got
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发取段失败: %s", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("并发取同段应只下载 1 次,实际 %d 次", got)
	}
}

// 超过上限时应淘汰最旧的段。
func TestSegCacheEvict(t *testing.T) {
	c := newSegCache(8) // 只放得下 2 个 4 字节段
	mk := func(s string) func(*segEntry) error {
		return func(e *segEntry) error { e.append([]byte(s)); return nil }
	}
	c.get(segKey{net: "/x", idx: 0}, 4, mk("aaaa"))
	c.get(segKey{net: "/x", idx: 1}, 4, mk("bbbb"))
	c.get(segKey{net: "/x", idx: 2}, 4, mk("cccc"))
	if c.bytes > c.limit {
		t.Fatalf("缓存超限: %d > %d", c.bytes, c.limit)
	}
	if _, ok := c.items[segKey{net: "/x", idx: 0}]; ok {
		t.Fatal("最旧的段应被淘汰")
	}
	if len(c.items) != 2 {
		t.Fatalf("淘汰后应保留 2 段,实际 %d", len(c.items))
	}
}

// 写入/删除后按路径失效。
func TestSegCacheInvalidatePath(t *testing.T) {
	c := newSegCache(1 << 20)
	mk := func(e *segEntry) error { e.append([]byte("z")); return nil }
	c.get(segKey{net: "/a", idx: 0}, 1, mk)
	c.get(segKey{net: "/b", idx: 0}, 1, mk)
	c.invalidatePath("/a")
	if _, ok := c.items[segKey{net: "/a", idx: 0}]; ok {
		t.Fatal("/a 的段应被清除")
	}
	if _, ok := c.items[segKey{net: "/b", idx: 0}]; !ok {
		t.Fatal("/b 的段不应受影响")
	}
}
