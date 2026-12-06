package server

import (
	"sync"
	"testing"
)

func newTestHandler(sessionIDs ...string) *ConnectionHandler {
	h := &ConnectionHandler{runners: make(map[string]*SessionRunner)}
	for _, id := range sessionIDs {
		h.runners[id] = &SessionRunner{}
	}
	return h
}

func TestClaimThenStealWhenOwnerIdle(t *testing.T) {
	reg := newSessionWriterRegistry()
	a := newTestHandler("s1")
	b := newTestHandler("s1")

	if ok, _, reason := reg.claim("s1", a); !ok {
		t.Fatalf("首次 claim 应成功: %s", reason)
	}
	if !reg.isWriter("s1", a) {
		t.Fatal("a 应是写者")
	}
	if reg.isWriter("s1", b) {
		t.Fatal("b 不应该是写者")
	}

	// a 空闲 → b 可以抢占（模拟刷新/切标签页）
	if ok, _, reason := reg.claim("s1", b); !ok {
		t.Fatalf("空闲时抢响应成功: %s", reason)
	}
	if !reg.isWriter("s1", b) || reg.isWriter("s1", a) {
		t.Fatal("写权限应已转移到 b")
	}
}

func TestClaimRefusedWhenOwnerBusy(t *testing.T) {
	reg := newSessionWriterRegistry()
	a := newTestHandler("s1")
	b := newTestHandler("s1")
	a.runners["s1"].running.Store(true)

	if ok, _, _ := reg.claim("s1", a); !ok {
		t.Fatal("a 首次 claim 应成功")
	}
	ok, _, reason := reg.claim("s1", b)
	if ok {
		t.Fatal("对方正在生成时不应抢占成功")
	}
	if reason == "" {
		t.Fatal("拒绝时应给出原因")
	}
	if !reg.isWriter("s1", a) {
		t.Fatal("写权限应仍在 a")
	}

	// a 结束后 b 可以抢占
	a.runners["s1"].running.Store(false)
	if ok, _, _ := reg.claim("s1", b); !ok {
		t.Fatal("对方空闲后应可抢占")
	}
}

func TestIsWriterStrictWhenUnowned(t *testing.T) {
	reg := newSessionWriterRegistry()
	h := newTestHandler("s1")
	if reg.isWriter("s1", h) {
		t.Fatal("无人持有时应返回 false，避免旧副本回写")
	}
}

func TestRelease(t *testing.T) {
	reg := newSessionWriterRegistry()
	a := newTestHandler("s1")
	b := newTestHandler("s1", "s2")

	reg.claim("s1", a)
	reg.claim("s2", b)

	// 非持有者 release 不生效
	reg.release("s1", b)
	if !reg.isWriter("s1", a) {
		t.Fatal("非持有者不应能释放写权限")
	}

	reg.releaseAll(a)
	if reg.isWriter("s1", a) {
		t.Fatal("a 的写权限应已释放")
	}
	if !reg.isWriter("s2", b) {
		t.Fatal("b 的写权限不应受影响")
	}
}

func TestConcurrentClaims(t *testing.T) {
	reg := newSessionWriterRegistry()
	handlers := []*ConnectionHandler{
		newTestHandler("s1"), newTestHandler("s1"), newTestHandler("s1"), newTestHandler("s1"),
	}

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h := handlers[i%len(handlers)]
			reg.claim("s1", h)
			_ = reg.isWriter("s1", h)
		}(i)
	}
	wg.Wait()

	// 最终必须恰好有一个写者
	count := 0
	for _, h := range handlers {
		if reg.isWriter("s1", h) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("并发抢占后应恰好有 1 个写者，实际 %d", count)
	}
}
