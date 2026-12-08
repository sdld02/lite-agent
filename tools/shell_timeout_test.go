package tools

import (
	"strings"
	"testing"
)

// TestShellNegativeTimeoutRejected 验证负数 timeout_ms 显式报错，
// 而不是被静默当成「使用默认值」。否则调用方会误以为超时保护已生效。
func TestShellNegativeTimeoutRejected(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command":    "echo should-not-run",
		"timeout_ms": float64(-500),
	})

	if !r.IsError {
		t.Errorf("负数 timeout_ms 应返回校验错误，实际：%s", r.Content)
	}
	if !strings.Contains(r.Content, "timeout_ms") {
		t.Errorf("错误信息应点明 timeout_ms 参数，实际：%s", r.Content)
	}
	// 校验失败必须在启动命令之前拦下
	if strings.Contains(r.Content, "should-not-run") {
		t.Errorf("校验失败时不应执行命令，实际：%s", r.Content)
	}
}

// TestShellZeroTimeoutUsesDefault 验证 timeout_ms=0 等价于不传（用默认值）。
func TestShellZeroTimeoutUsesDefault(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command":    "echo zero-default-ok",
		"timeout_ms": float64(0),
	})

	if r.IsError {
		t.Fatalf("timeout_ms=0 应使用默认值而不是报错：%s", r.Content)
	}
	if !strings.Contains(r.Content, "zero-default-ok") {
		t.Errorf("命令应正常执行：%s", r.Content)
	}
}
