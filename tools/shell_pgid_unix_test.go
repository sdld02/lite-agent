//go:build !windows

package tools

import (
	"syscall"
	"testing"
)

// readPgid 读取进程所属进程组 ID，用于验证 Setsid 是否生效。
func readPgid(t *testing.T, pid int) int {
	t.Helper()
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatalf("Getpgid(%d) 失败: %v", pid, err)
	}
	return pgid
}
