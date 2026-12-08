package tools

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestShellNilContext 验证 ctx 为 nil 时不会 panic。
func TestShellNilContext(t *testing.T) {
	tool := NewShellToolUnsafe()
	res, err := tool.Execute(nil, map[string]interface{}{
		"command": "echo nil-ctx-ok",
		"intent":  "test",
	})
	if err != nil {
		t.Fatalf("Execute 返回 error: %v", err)
	}
	if !strings.Contains(res.Content, "nil-ctx-ok") {
		t.Errorf("应正常执行: %s", res.Content)
	}
}

// TestShellContinuationGuard 验证以续行符结尾的命令不会把收尾逻辑拼进原命令。
func TestShellContinuationGuard(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": `echo hello \`,
	})
	if strings.Contains(r.Content, "__la_ec") {
		t.Errorf("收尾逻辑泄漏进了命令输出: %s", r.Content)
	}
	if !strings.Contains(r.Content, "hello") {
		t.Errorf("命令应正常执行: %s", r.Content)
	}
	if !strings.Contains(r.Content, "status=exited exit=0") {
		t.Errorf("退出码应正常捕获: %s", r.Content)
	}
}

// TestShellMaxConcurrentRace 验证并发启动不会突破上限（检查-占位的原子性）。
func TestShellMaxConcurrentRace(t *testing.T) {
	// 先清理其他测试遗留的运行中任务，避免干扰计数
	for _, s := range jobs.List("") {
		if s.Status == JobRunning {
			_, _ = jobs.Kill(s.ID, "")
		}
	}

	tool := NewShellToolUnsafe()
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := 0

	for i := 0; i < maxConcurrentJobs*2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := tool.Execute(context.Background(), map[string]interface{}{
				"command": "sleep 10",
				"mode":    "async",
				"intent":  "test",
			})
			if res != nil && !res.IsError {
				mu.Lock()
				success++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if success > maxConcurrentJobs {
		t.Errorf("并发启动成功 %d 个，超过上限 %d（存在检查-占位竞态）", success, maxConcurrentJobs)
	}
	if success == 0 {
		t.Error("应至少有一个任务能启动")
	}

	// 清理
	for _, s := range jobs.List("") {
		if s.Status == JobRunning {
			_, _ = jobs.Kill(s.ID, "")
		}
	}
}

// TestCleanupRemovesFiles 验证 TTL 清理会删除落盘文件且不影响运行中任务。
func TestCleanupRemovesFiles(t *testing.T) {
	id := "jttl01"
	dir := jobsDir()

	j := &Job{
		ID: id, Command: "echo ttl", Pid: 1,
		Status:    JobExited,
		ExitCode:  0,
		StartedAt: time.Now().Add(-2 * jobTTL),
		EndedAt:   time.Now().Add(-2 * jobTTL),
		OutPath:   dir + "/" + id + ".out",
		ErrPath:   dir + "/" + id + ".err",
		ExitPath:  dir + "/" + id + ".exit",
		done:      make(chan struct{}),
	}
	if err := os.WriteFile(j.OutPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("准备测试文件失败: %v", err)
	}

	jobs.mu.Lock()
	jobs.jobs[id] = j
	jobs.mu.Unlock()

	jobs.cleanup()

	if jobs.get(id) != nil {
		t.Error("过期任务应从 registry 移除")
	}
	if _, err := os.Stat(j.OutPath); !os.IsNotExist(err) {
		t.Error("过期任务的输出文件应被删除")
	}
}
