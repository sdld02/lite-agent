//go:build windows

package task

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestWindowsLockExcludesSecondHandle 验证字节锁真的互斥。
//
// 这条性质是「不能拿数据文件当锁文件」的根据：LockFileEx 不仅拒绝其他
// 加锁请求，也会拒绝其他句柄对锁定区间的读写，所以锁住 1.json 之后
// s.Get/os.WriteFile 都无法工作。
func TestWindowsLockExcludesSecondHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")

	l1, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock 失败: %v", err)
	}
	defer l1.Close()
	if err := l1.Lock(); err != nil {
		t.Fatalf("首个 Lock 应成功: %v", err)
	}

	l2, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock#2 失败: %v", err)
	}
	defer l2.Close()

	start := time.Now()
	err = l2.Lock()
	elapsed := time.Since(start)
	if err == nil {
		_ = l2.Unlock()
		t.Fatal("锁已被占用时，第二个句柄的 Lock 不应成功")
	}
	// Lock 层把「被占用」统一包装成 errLockTimeout，两个平台行为一致
	if !errors.Is(err, errLockTimeout) {
		t.Errorf("期望 errLockTimeout，实际: %v", err)
	}
	// tryLock 把「锁被占用」规范化成 (false, nil) —— 被占用不算错误，
	// 由 lockWithRetry 决定是否继续重试。Lock 层再把它转成 errLockTimeout。
	if ok, terr := l2.tryLock(); ok || terr != nil {
		t.Errorf("tryLock 应返回 (false, nil) 表示锁被占用，实际: ok=%v err=%v", ok, terr)
	}
	// 退避重试的总耗时应落在 4~6s 量级
	if elapsed < 3*time.Second {
		t.Logf("注意：重试仅耗时 %v，退避参数可能有变", elapsed)
	}

	// 释放后第二个句柄应能拿到锁
	if err := l1.Unlock(); err != nil {
		t.Errorf("Unlock 失败: %v", err)
	}
	if err := l2.Lock(); err != nil {
		t.Fatalf("释放后应能加锁: %v", err)
	}
	_ = l2.Unlock()
}

// TestWindowsLockBlocksReadWriteOnLockedRegion 直接钉住探针里观察到的行为：
// 持锁期间，用新句柄读写同一区域会失败。这条测试就是「Update 不能锁数据文件」
// 这个结论的证据。
func TestWindowsLockBlocksReadWriteOnLockedRegion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(path, []byte(`{"id":"1","subject":"keep-me"}`), 0o644); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	l, err := newFileLock(path)
	if err != nil {
		t.Fatalf("newFileLock 失败: %v", err)
	}
	defer l.Close()
	if err := l.Lock(); err != nil {
		t.Fatalf("Lock 失败: %v", err)
	}

	if _, err := os.ReadFile(path); err == nil {
		t.Error("持锁期间新句柄 ReadFile 本应失败，实际成功了 —— 说明锁没有生效")
	} else if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Errorf("期望 ERROR_LOCK_VIOLATION，实际: %v", err)
	}

	if err := os.WriteFile(path, []byte("x"), 0o644); err == nil {
		t.Error("持锁期间新句柄 WriteFile 本应失败，实际成功了")
	}

	// 解锁后终于能读了，但内容已经被上一次失败的写入清空 —— 这正是 O_TRUNC
	// 的破坏性：os.WriteFile 打开文件时就截断了，报错发生在截断之后。
	// 这里只记录而不失败：这是操作系统的既定行为，不是本项目的缺陷；
	// 断言它的目的是固化「绝不能锁住自己要写入的数据文件」这个结论。
	if err := l.Unlock(); err != nil {
		t.Errorf("Unlock 失败: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("解锁后读取应成功: %v", err)
	}
	t.Logf("解锁后文件内容长度 = %d 字节（原内容已被持有锁期间的 WriteFile 截断）", len(data))
}
