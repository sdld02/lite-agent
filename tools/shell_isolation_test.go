package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"lite-agent/tools/task"
)

// TestShellJobSessionIsolation 验证不同会话之间无法互相查看或终止 shell 任务。
func TestShellJobSessionIsolation(t *testing.T) {
	tool := NewShellToolUnsafe()
	jt := NewShellJobTool()

	ctxA := task.ContextWithSessionID(context.Background(), "sess-A")
	ctxB := task.ContextWithSessionID(context.Background(), "sess-B")

	res, _ := tool.Execute(ctxA, map[string]interface{}{
		"command": "echo marker-A; sleep 20",
		"mode":    "async",
		"intent":  "test",
	})
	idA := extractJobID(res.Content)
	if idA == "" {
		t.Fatalf("A 未拿到 job_id: %s", res.Content)
	}
	defer func() { _, _ = jobs.Kill(idA, "") }()

	// B 的任务列表里不应出现 A 的任务
	listB, _ := jt.Execute(ctxB, map[string]interface{}{"action": "list", "intent": "test"})
	if strings.Contains(listB.Content, idA) {
		t.Errorf("会话 B 不应看到会话 A 的任务:\n%s", listB.Content)
	}

	// B 不能读 A 的输出
	outB, _ := jt.Execute(ctxB, map[string]interface{}{"action": "output", "job_id": idA, "intent": "test"})
	if !outB.IsError {
		t.Errorf("会话 B 不应能读取 A 的任务输出: %s", outB.Content)
	}

	// B 不能杀 A 的任务
	killB, _ := jt.Execute(ctxB, map[string]interface{}{"action": "kill", "job_id": idA, "intent": "test"})
	if !killB.IsError {
		t.Errorf("会话 B 不应能终止 A 的任务: %s", killB.Content)
	}

	// A 的任务未受 B 的操作影响
	if snap := jobs.get(idA).Snapshot(); snap.Status != JobRunning {
		t.Errorf("A 的任务被 B 影响了，当前状态 %s", snap.Status)
	}

	// A 自己能读
	outA, _ := jt.Execute(ctxA, map[string]interface{}{"action": "output", "job_id": idA, "intent": "test"})
	if outA.IsError {
		t.Fatalf("会话 A 应能读取自己的任务: %s", outA.Content)
	}
	if !strings.Contains(outA.Content, "marker-A") {
		t.Errorf("A 应能看到自己的输出: %s", outA.Content)
	}

	// A 自己能杀
	killA, _ := jt.Execute(ctxA, map[string]interface{}{"action": "kill", "job_id": idA, "intent": "test"})
	if killA.IsError {
		t.Errorf("会话 A 应能终止自己的任务: %s", killA.Content)
	}
	if snap := jobs.get(idA).Snapshot(); snap.Status != JobKilled {
		t.Errorf("A 的任务应已被终止，当前状态 %s", snap.Status)
	}
}

// TestShellJobListPerSession 验证各会话只能看到自己的任务。
func TestShellJobListPerSession(t *testing.T) {
	tool := NewShellToolUnsafe()
	jt := NewShellJobTool()

	ctxC := task.ContextWithSessionID(context.Background(), "sess-C")
	ctxD := task.ContextWithSessionID(context.Background(), "sess-D")

	resC, _ := tool.Execute(ctxC, map[string]interface{}{"command": "echo marker-C", "intent": "test"})
	idC := extractJobID(resC.Content)

	resD, _ := tool.Execute(ctxD, map[string]interface{}{"command": "echo marker-D", "intent": "test"})
	idD := extractJobID(resD.Content)

	if idC == "" || idD == "" {
		t.Fatalf("未拿到 job_id: C=%s D=%s", idC, idD)
	}

	listC, _ := jt.Execute(ctxC, map[string]interface{}{"action": "list", "intent": "test"})
	if !strings.Contains(listC.Content, idC) {
		t.Errorf("会话 C 应能看到自己的任务: %s", listC.Content)
	}
	if strings.Contains(listC.Content, idD) {
		t.Errorf("会话 C 不应看到会话 D 的任务: %s", listC.Content)
	}

	listD, _ := jt.Execute(ctxD, map[string]interface{}{"action": "list", "intent": "test"})
	if strings.Contains(listD.Content, idC) {
		t.Errorf("会话 D 不应看到会话 C 的任务: %s", listD.Content)
	}
}

// TestJobOwnerResolution 验证归属解析的优先级。
func TestJobOwnerResolution(t *testing.T) {
	t.Run("context 优先", func(t *testing.T) {
		ctx := task.ContextWithSessionID(context.Background(), "sess-X")
		if got := jobOwner(ctx); got != "sess-X" {
			t.Errorf("期望 sess-X，实际 %q", got)
		}
	})

	t.Run("无会话信息回退 default", func(t *testing.T) {
		t.Setenv("LITE_SESSION_ID", "")
		if got := jobOwner(context.Background()); got != "default" {
			t.Errorf("期望 default，实际 %q", got)
		}
	})

	t.Run("环境变量兜底", func(t *testing.T) {
		t.Setenv("LITE_SESSION_ID", "env-sess")
		if got := jobOwner(context.Background()); got != "env-sess" {
			t.Errorf("期望 env-sess，实际 %q", got)
		}
	})

	t.Run("context 高于环境变量", func(t *testing.T) {
		t.Setenv("LITE_SESSION_ID", "env-sess")
		ctx := task.ContextWithSessionID(context.Background(), "ctx-sess")
		if got := jobOwner(ctx); got != "ctx-sess" {
			t.Errorf("期望 ctx-sess，实际 %q", got)
		}
	})
}

// TestShellJobOwnerPersisted 验证归属能跨 agent 重启保留（从 JSON 恢复）。
func TestShellJobOwnerPersisted(t *testing.T) {
	now := time.Now()
	j := &Job{
		ID: "jown01", Owner: "sess-P", Command: "echo x", Pid: 1,
		Status:    JobExited,
		ExitCode:  0,
		StartedAt: now,
		EndedAt:   now,
		OutPath:   jobsDir() + "/jown01.out",
		ErrPath:   jobsDir() + "/jown01.err",
		ExitPath:  jobsDir() + "/jown01.exit",
		done:      make(chan struct{}),
	}
	j.persistMeta()
	defer removeJobFiles("jown01")

	r := &jobRegistry{jobs: make(map[string]*Job)}
	r.recover()

	got := r.get("jown01")
	if got == nil {
		t.Fatal("应恢复任务记录")
	}
	if owner := got.ownerFast(); owner != "sess-P" {
		t.Errorf("归属应被持久化并恢复，实际 %q", owner)
	}

	if snaps := r.List("sess-other"); len(snaps) != 0 {
		t.Errorf("其他会话不应看到该任务，实际 %d 条", len(snaps))
	}
	if snaps := r.List("sess-P"); len(snaps) != 1 {
		t.Errorf("所属会话应看到该任务，实际 %d 条", len(snaps))
	}
}
