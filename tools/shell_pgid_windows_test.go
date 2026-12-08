//go:build windows

package tools

import "testing"

// readPgid Windows 无进程组概念，直接返回 pid 使断言退化。
func readPgid(t *testing.T, pid int) int {
	t.Helper()
	return pid
}
