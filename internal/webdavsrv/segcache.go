package webdavsrv

import (
	"container/list"
	"io"
	"sync"
)

// 跨请求段缓存。
//
// WebDAV 客户端(尤其 RaiDrive)会把一个文件拆成多次 Range 请求,
// 而 handleGetHeadPost 每次请求都会新建 readFile + 预取器。没有共享缓存时,
// 每个小请求都要重新下载对齐后的 4MB 段,再叠加 4 段预取,
// 实测同一文件 8 个并发连接吞吐从 2.9 MB/s 掉到 0.26 MB/s。
//
// 段的下载状态由所有请求共享,并且"边下边读":点击一个 1MB 的请求
// 不需要等整段 4MB 下载完(RaiDrive 每次只读 64KB~1MB,等整段会多出秒级延迟)。
//
// 缓存键含 (后端路径, 文件大小, 修改时间, 段号): 上传/改名后 mtime 或路径变化,
// 旧段自然不再命中,无需额外失效逻辑。
const (
	segCacheLimit   = 128 << 20 // 段缓存上限(约 32 个 4MB 段)
	upstreamFetches = 6         // 上游并发上限: 再多会被百度整体限速
)

// 全局上游并发信号量: 所有预取器共享,多客户端访问时互相排队而不是一起被限速。
var upstreamSem = make(chan struct{}, upstreamFetches)

func acquireUpstream() { upstreamSem <- struct{}{} }
func releaseUpstream() { <-upstreamSem }

type segKey struct {
	net   string
	size  int64
	mtime int64
	idx   int64
}

// segEntry 是一段的下载状态;data[:avail] 随时可读。
type segEntry struct {
	key  segKey
	data []byte // 固定长度,已下载部分为 data[:avail]

	mu    sync.Mutex
	cond  *sync.Cond
	avail int
	err   error
	done  bool
}

func newSegEntry(k segKey, size int) *segEntry {
	e := &segEntry{key: k, data: make([]byte, size)}
	e.cond = sync.NewCond(&e.mu)
	return e
}

// read 等待 off 之后的数据可读,并复制到 p;段结束仍无数据时返回 EOF 或下载错误。
func (e *segEntry) read(p []byte, off int) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.avail <= off && !e.done {
		e.cond.Wait()
	}
	if off >= e.avail {
		if e.err != nil {
			return 0, e.err
		}
		return 0, io.EOF
	}
	return copy(p, e.data[off:e.avail]), nil
}

// append 写入新下载的数据并唤醒等待的读者。
func (e *segEntry) append(b []byte) {
	e.mu.Lock()
	n := copy(e.data[e.avail:], b)
	e.avail += n
	e.mu.Unlock()
	e.cond.Broadcast()
}

// reset 丢弃已下载部分(直链刷新后重试时用)。
func (e *segEntry) reset() {
	e.mu.Lock()
	e.avail = 0
	e.mu.Unlock()
}

// finish 标记下载结束并唤醒所有读者。
func (e *segEntry) finish(err error) {
	e.mu.Lock()
	e.err = err
	e.done = true
	e.mu.Unlock()
	e.cond.Broadcast()
}

func (e *segEntry) finished() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.done
}

// segCache 是带 LRU 淘汰的段缓存;同一段的所有请求共享一个 segEntry。
type segCache struct {
	mu    sync.Mutex
	lru   *list.List // 前端最新
	items map[segKey]*list.Element
	bytes int64
	limit int64
}

func newSegCache(limit int64) *segCache {
	return &segCache{lru: list.New(), items: map[segKey]*list.Element{}, limit: limit}
}

// begin 取段状态;leader 为 true 时调用方负责下载,完成后调用 settle。
func (c *segCache) begin(k segKey, size int) (e *segEntry, leader bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*segEntry), false
	}
	e = newSegEntry(k, size)
	c.items[k] = c.lru.PushFront(e)
	c.bytes += int64(size)
	return e, true
}

// settle 登记一次下载的结果: 失败段移出缓存(下次重取),成功段参与 LRU 淘汰。
func (c *segCache) settle(e *segEntry, err error) {
	e.finish(err)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if el, ok := c.items[e.key]; ok && el.Value.(*segEntry) == e {
			c.lru.Remove(el)
			delete(c.items, e.key)
			c.bytes -= int64(len(e.data))
		}
		return
	}
	c.evictLocked()
}

// get 同步取段: 首次调用执行下载,其余调用方直接复用。
func (c *segCache) get(k segKey, size int, fetch func(*segEntry) error) *segEntry {
	e, leader := c.begin(k, size)
	if leader {
		c.settle(e, fetch(e))
	}
	return e
}

// evictLocked 从最旧的一端淘汰已完成段(调用方持有锁)。
func (c *segCache) evictLocked() {
	for c.bytes > c.limit {
		el := c.lru.Back()
		if el == nil {
			return
		}
		e := el.Value.(*segEntry)
		if !e.finished() { // 还在下载,后面再说
			return
		}
		c.lru.Remove(el)
		delete(c.items, e.key)
		c.bytes -= int64(len(e.data))
	}
}

// invalidatePath 丢弃某个后端文件的全部已完成段(删除/覆盖写后调用)。
func (c *segCache) invalidatePath(net string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, el := range c.items {
		if k.net != net {
			continue
		}
		e := el.Value.(*segEntry)
		if !e.finished() { // 下载中的段留给其调用方
			continue
		}
		c.lru.Remove(el)
		delete(c.items, k)
		c.bytes -= int64(len(e.data))
	}
}
