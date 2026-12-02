package webdavsrv

import "testing"

// 从文件中间开始读时,必须只调度 [idx, idx+ahead),不能回到文件头。
// 历史 bug: 循环从 schedTo(初始 0)开始,导致任意偏移读取都先下载文件头几段,
// 且当前段之后没有任何预取(实测因此从 4.2 MB/s 掉到 1.5 MB/s)。
func TestScheduleStartsAtOffset(t *testing.T) {
	size := int64(8) * prefetchSegSize
	pf := newPrefetcher(nil, "/big.bin", size, 1)
	pf.fetch = func(idx int64) ([]byte, error) { return []byte{}, nil }

	pf.mu.Lock()
	pf.scheduleLocked(4)
	pf.mu.Unlock()

	if _, ok := pf.segs[0]; ok {
		t.Fatal("不应调度文件头段")
	}
	for i := int64(4); i < 4+prefetchAhead && i < pf.totalSegs(); i++ {
		if _, ok := pf.segs[i]; !ok {
			t.Fatalf("段 %d 未调度", i)
		}
	}
	if got := len(pf.segs); got != prefetchAhead {
		t.Fatalf("应调度 %d 段,实际 %d", prefetchAhead, got)
	}
}

// 顺序读取过程中,后续窗口要继续提前调度。
func TestScheduleFollowsSequentialRead(t *testing.T) {
	size := int64(10) * prefetchSegSize
	pf := newPrefetcher(nil, "/seq.bin", size, 1)
	pf.fetch = func(idx int64) ([]byte, error) { return []byte{}, nil }

	for idx := int64(0); idx < 6; idx++ {
		pf.mu.Lock()
		pf.scheduleLocked(idx)
		pf.mu.Unlock()
	}
	for i := int64(0); i < 9; i++ {
		if _, ok := pf.segs[i]; !ok {
			t.Fatalf("读到第 5 段后,第 %d 段应已在预取窗口内", i)
		}
	}
	// 不应超出文件末尾
	pf.mu.Lock()
	pf.scheduleLocked(9)
	pf.mu.Unlock()
	if _, ok := pf.segs[10]; ok {
		t.Fatal("不应调度越过文件末尾的段")
	}
}
