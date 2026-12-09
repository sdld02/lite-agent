//go:build !windows
// +build !windows

package task

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// fileLock 封装 syscall.Flock 文件锁（Unix/Linux/macOS）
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
//
// 这里用 LOCK_EX|LOCK_NB 而不是阻塞的 LOCK_EX：调用方（Create/Update/Delete）
// 都是先持 s.mu 再拿文件锁，阻塞会让 s.mu 永不释放 —— 一旦持锁进程卡住，
// 整个任务系统就死锁。非阻塞 + 重试把「永久挂起」降级为「一次操作失败」，
// 并且与 Windows 实现行为保持一致。
func (l *fileLock) Lock() error {
	if l.f == nil {
		return os.ErrClosed
	}
	return lockWithRetry(l.tryLock)
}

// tryLock 尝试一次非阻塞加锁。ok=false 且 err=nil 表示锁只是被占用。
func (l *fileLock) tryLock() (bool, error) {
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	// EWOULDBLOCK / EAGAIN：锁被其他进程持有，属于可重试的情况。
	// 两者在 Linux/macOS 上取值相同，但都判一下更稳当。
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return false, nil
	}
	return false, err
}

func (l *fileLock) Unlock() error {
	f := l.f
	if f == nil {
		return nil
	}
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = l.Close()
	return err
}

// Close 释放底层文件句柄。对同一个 fileLock 重复调用是安全的。
//
// Lock 失败时也必须调用：句柄在 newFileLock 里就已经打开，不关闭就会
// 在每次失败的 Create/Update/Delete 上泄漏一个 fd。
func (l *fileLock) Close() error {
	f := l.f
	l.f = nil
	if f == nil {
		return nil
	}
	return f.Close()
}
