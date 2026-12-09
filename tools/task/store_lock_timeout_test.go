package task

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestLockTimesOutWhenHeld 验证锁被占用时不会永久阻塞，而是在重试窗口
// 结束后返回 errLockTimeout。
//
// 这条性质是「不能让文件锁阻塞 s.mu」的保障：Create/Update/Delete 都是
// 先持 s.mu 再拿文件锁，一旦文件锁永久阻塞，s.mu 永不释放，整个任务系统
// 死锁。Unix 版原先用的阻塞式 Flock(LOCK_EX) 正是这个隐患 —— 本测试在
// 那个实现下会直接挂住。
func TestLockTimesOutWhenHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	l1, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock: %v", err)
	}
	defer l1.Close()
	if err := l1.Lock(); err != nil {
		t.Fatalf("首个 Lock 应成功: %v", err)
	}

	l2, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock#2: %v", err)
	}
	defer l2.Close()

	start := time.Now()
	err = l2.Lock()
	elapsed := time.Since(start)

	if err == nil {
		_ = l2.Unlock()
		t.Fatal("锁被占用时，第二个 Lock 不应成功")
	}
	if !errors.Is(err, errLockTimeout) {
		t.Errorf("期望错误链中包含 errLockTimeout，实际: %v", err)
	}
	// 必须在上限内返回，而不是无限等待
	if elapsed > 15*time.Second {
		t.Errorf("重试耗时 %v，远超预期上限", elapsed)
	}
	t.Logf("占用期间重试 %v 后返回: %v", elapsed.Round(time.Millisecond), err)
}

// TestLockSucceedsWhenReleasedDuringRetry 验证退避重试是「真等待」：
// 锁在重试窗口内被释放时，第二个 Lock 应当成功拿到，而不是立刻失败。
func TestLockSucceedsWhenReleasedDuringRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	l1, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock: %v", err)
	}
	defer l1.Close()
	if err := l1.Lock(); err != nil {
		t.Fatalf("首个 Lock 应成功: %v", err)
	}

	l2, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock#2: %v", err)
	}
	defer l2.Close()

	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = l1.Unlock()
	}()

	start := time.Now()
	if err := l2.Lock(); err != nil {
		t.Fatalf("锁已在重试窗口内释放，第二个 Lock 应当成功: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 200*time.Millisecond {
		t.Errorf("耗时 %v 过短，说明没有真正等待重试", elapsed)
	}
	t.Logf("等待 %v 后获得锁", elapsed.Round(time.Millisecond))
	_ = l2.Unlock()
}

// TestLockRetryEventuallyFails 确认重试不会无限进行：持锁不放时最终返回错误。
// 与 TestLockTimesOutWhenHeld 互补——那条测错误类型，这条测「一定有尽头」。
func TestLockRetryEventuallyFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	holder, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock: %v", err)
	}
	defer holder.Close()
	if err := holder.Lock(); err != nil {
		t.Fatalf("holder Lock: %v", err)
	}

	waiter, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock#2: %v", err)
	}
	defer waiter.Close()

	done := make(chan error, 1)
	go func() { done <- waiter.Lock() }()

	select {
	case err := <-done:
		if err == nil {
			_ = waiter.Unlock()
			t.Fatal("持锁不放时不应拿到锁")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Lock 超过 15s 仍未返回 —— 重试没有上限，可能导致调用方死锁")
	}
}
