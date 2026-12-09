//go:build windows
// +build windows

package task

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// fileLock 封装 Windows LockFileEx 文件锁
type fileLock struct {
	f *os.File
}

func newFileLock(path string) (*fileLock, error) {
	dir := filepath.Dir(path)
	os.MkdirAll(dir, 0755) //nolint:errcheck

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	return &fileLock{f: f}, nil
}

// Lock 获取排他锁。锁被占用时按指数退避重试，超过窗口返回 errLockTimeout。
func (l *fileLock) Lock() error {
	if l.f == nil {
		return windows.ERROR_INVALID_HANDLE
	}
	return lockWithRetry(l.tryLock)
}

// tryLock 尝试一次非阻塞加锁。ok=false 且 err=nil 表示锁只是被占用。
func (l *fileLock) tryLock() (bool, error) {
	// 必须传入一个有效的 OVERLAPPED 结构体，不能传 nil。
	// 实测（Windows + go1.25）：传 nil 会直接触发 0xC0000005 访问违规，
	// 进程整个崩掉 —— LockFileEx 内部会写 OVERLAPPED.Offset（偏移 0x10）。
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(windows.Handle(l.f.Fd()), flags, 0, 1, 0, &windows.Overlapped{})
	if err == nil {
		return true, nil
	}
	// ERROR_LOCK_VIOLATION(33)：锁被其他句柄持有，属于可重试的情况
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}

func (l *fileLock) Unlock() error {
	f := l.f
	if f == nil {
		return nil
	}
	// 解锁区间必须与加锁时完全一致：都是 [0,1)。
	// OVERLAPPED 里的偏移/长度对不上会导致解锁静默失效。
	err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &windows.Overlapped{})
	// 关闭句柄会一并释放它持有的所有字节锁，即使上面解锁失败也能兜底。
	_ = l.Close()
	return err
}

// Close 释放底层文件句柄。对同一个 fileLock 重复调用是安全的。
//
// Lock 失败时也必须调用：句柄在 newFileLock 里就已经打开，不关闭就会
// 在每次失败的 Create/Update/Delete 上泄漏一个 HANDLE，长时间运行的
// agent 最终会把句柄耗尽。
func (l *fileLock) Close() error {
	f := l.f
	l.f = nil
	if f == nil {
		return nil
	}
	return f.Close()
}
