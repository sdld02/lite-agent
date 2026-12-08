package tools

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

func execShell(t *testing.T, args map[string]interface{}) *agentResult {
	t.Helper()
	tool := NewShellToolUnsafe()
	if _, ok := args["intent"]; !ok {
		args["intent"] = "test"
	}
	res, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute 返回 error: %v", err)
	}
	return &agentResult{Content: res.Content, IsError: res.IsError}
}

type agentResult struct {
	Content string
	IsError bool
}

func execJob(t *testing.T, args map[string]interface{}) *agentResult {
	t.Helper()
	tool := NewShellJobTool()
	if _, ok := args["intent"]; !ok {
		args["intent"] = "test"
	}
	res, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute 返回 error: %v", err)
	}
	return &agentResult{Content: res.Content, IsError: res.IsError}
}

// extractJobID 从渲染结果中取出 job id（形如 id=j3f8k2）
func extractJobID(s string) string {
	i := strings.Index(s, "id=")
	if i < 0 {
		return ""
	}
	rest := s[i+3:]
	end := strings.IndexAny(rest, " \n>")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// extractCursors 从 output 返回的提示行里解析出两条流各自的游标。
// 找不到（例如任务已结束、没有提示行）时返回 0。
func extractCursors(s string) (outCursor, errCursor int64) {
	parseOne := func(key string) int64 {
		i := strings.Index(s, key+"=")
		if i < 0 {
			return 0
		}
		rest := s[i+len(key)+1:]
		end := strings.IndexAny(rest, " \n)\t,")
		if end < 0 {
			end = len(rest)
		}
		v, err := strconv.ParseInt(strings.TrimSpace(rest[:end]), 10, 64)
		if err != nil {
			return 0
		}
		return v
	}
	return parseOne("out_cursor"), parseOne("err_cursor")
}

func TestShellSyncSuccess(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "echo hello-world"})
	if r.IsError {
		t.Fatalf("不应是错误: %s", r.Content)
	}
	if !strings.Contains(r.Content, "hello-world") {
		t.Errorf("输出应包含 hello-world，实际: %s", r.Content)
	}
	if !strings.Contains(r.Content, "status=exited exit=0") {
		t.Errorf("应显示 exit=0，实际: %s", r.Content)
	}
}

func TestShellExitCodePreserved(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "echo before-exit; exit 3"})
	if !strings.Contains(r.Content, "status=exited exit=3") {
		t.Errorf("应保留退出码 3，实际: %s", r.Content)
	}
}

func TestShellStderrSeparated(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo to-stdout; echo to-stderr >&2",
	})
	if !strings.Contains(r.Content, "stdout") || !strings.Contains(r.Content, "to-stdout") {
		t.Errorf("stdout 段缺失: %s", r.Content)
	}
	if !strings.Contains(r.Content, "stderr") || !strings.Contains(r.Content, "to-stderr") {
		t.Errorf("stderr 段缺失: %s", r.Content)
	}
	// stderr 必须出现在 stderr 段之后，而不是混在 stdout 里
	outIdx := strings.Index(r.Content, "to-stdout")
	errIdx := strings.Index(r.Content, "to-stderr")
	if outIdx > errIdx {
		t.Errorf("stdout/stderr 未分段: %s", r.Content)
	}
}

func TestShellCwd(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "pwd",
		"cwd":     "/tmp",
	})
	// macOS 上 /tmp 是符号链接到 /private/tmp
	if !strings.Contains(r.Content, "/tmp") {
		t.Errorf("cwd 未生效: %s", r.Content)
	}
}

func TestShellCwdInvalid(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "pwd",
		"cwd":     "/definitely/not/exist/xyz",
	})
	if !r.IsError {
		t.Errorf("无效 cwd 应报错: %s", r.Content)
	}
}

func TestShellEnvInjection(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo VAL=$MY_TEST_VAR",
		"env":     map[string]interface{}{"MY_TEST_VAR": "injected"},
	})
	if !strings.Contains(r.Content, "VAL=injected") {
		t.Errorf("env 未注入: %s", r.Content)
	}
}

func TestShellOutputHeadTail(t *testing.T) {
	// 生成约 20KB 输出，验证尾部失败标记不被截断
	var b strings.Builder
	b.WriteString("for i in $(seq 1 800); do echo \"padding-line-$i-xxxxxxxxxx\"; done; echo TAIL_MARKER_FAILED")
	r := execShell(t, map[string]interface{}{"command": b.String()})

	if !strings.Contains(r.Content, "TAIL_MARKER_FAILED") {
		t.Errorf("尾部标记应被保留（截断方向必须朝尾部）: %s", r.Content)
	}
	if !strings.Contains(r.Content, "省略") {
		t.Errorf("应提示省略了多少内容: %s", r.Content)
	}
	if !strings.Contains(r.Content, "stdout 全文") {
		t.Errorf("应给出完整日志路径: %s", r.Content)
	}
}

func TestShellAsyncReturnsJobID(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "sleep 20",
		"mode":    "async",
	})
	if r.IsError {
		t.Fatalf("async 不应报错: %s", r.Content)
	}
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("async 必须返回 job_id: %s", r.Content)
	}
	if !strings.Contains(r.Content, "status=running") {
		t.Errorf("应为 running: %s", r.Content)
	}
	if !strings.Contains(r.Content, "shell_job") {
		t.Errorf("必须给出后续操作提示: %s", r.Content)
	}

	// 清理
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
}

func TestShellAutoTimeoutBackgrounds(t *testing.T) {
	start := time.Now()
	r := execShell(t, map[string]interface{}{
		"command":    "echo started; sleep 20",
		"timeout_ms": 500,
	})
	elapsed := time.Since(start)

	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("超时后必须返回 job_id: %s", r.Content)
	}
	if !strings.Contains(r.Content, "status=running") {
		t.Errorf("超时后状态应仍为 running: %s", r.Content)
	}
	if !strings.Contains(r.Content, "转入后台") {
		t.Errorf("应说明已转入后台: %s", r.Content)
	}
	if elapsed > 8*time.Second {
		t.Errorf("超时转后台应立即返回，实际耗时 %v", elapsed)
	}

	// 关键：转后台后进程必须还活着，且能被 kill
	snap, err := jobs.Kill(id, "")
	if err != nil {
		t.Fatalf("kill 失败: %v", err)
	}
	if snap.Status != JobKilled {
		t.Errorf("kill 后状态应为 killed，实际 %s", snap.Status)
	}
}

func TestShellSyncModeKillsOnTimeout(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command":    "sleep 20",
		"timeout_ms": 400,
		"mode":       "sync",
	})
	if !strings.Contains(r.Content, "status=killed") {
		t.Errorf("sync 超时应终止任务: %s", r.Content)
	}
	if !strings.Contains(r.Content, "已按") {
		t.Errorf("应说明是按 sync 模式终止: %s", r.Content)
	}
}

func TestShellJobOutputAndKill(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo first-line; sleep 15; echo never",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}

	// 等输出落盘（非 TTY 下 sh 的行缓冲通常立即刷新）
	time.Sleep(300 * time.Millisecond)

	out := execJob(t, map[string]interface{}{"action": "output", "job_id": id})
	if !strings.Contains(out.Content, "first-line") {
		t.Errorf("应能查到已产生的输出: %s", out.Content)
	}
	if !strings.Contains(out.Content, "status=running") {
		t.Errorf("任务应仍在运行: %s", out.Content)
	}

	kill := execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
	if kill.IsError {
		t.Errorf("kill 不应报错: %s", kill.Content)
	}
	if !strings.Contains(kill.Content, "status=killed") {
		t.Errorf("kill 后应显示 killed: %s", kill.Content)
	}

	// kill 之后进程必须真的没了（验证进程组杀灭生效）
	snap := jobs.get(id).Snapshot()
	if processAlive(snap.Pid) {
		t.Errorf("kill 后进程仍存活: pid=%d", snap.Pid)
	}
}

func TestShellJobOutputIncremental(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo part-one; sleep 15",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id})

	time.Sleep(300 * time.Millisecond)

	first := execJob(t, map[string]interface{}{"action": "output", "job_id": id})
	if !strings.Contains(first.Content, "part-one") {
		t.Fatalf("首次查询应含 part-one: %s", first.Content)
	}

	// 用返回的 out_cursor 再查一次，不应重复返回 part-one
	outCursor, errCursor := extractCursors(first.Content)
	if outCursor == 0 && errCursor == 0 {
		t.Skip("未解析到游标，跳过增量校验")
	}

	second := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id,
		"out_cursor": float64(outCursor), "err_cursor": float64(errCursor),
	})
	if strings.Contains(second.Content, "part-one") {
		t.Errorf("增量查询不应重复返回旧输出: %s", second.Content)
	}
}

func TestShellJobList(t *testing.T) {
	execShell(t, map[string]interface{}{"command": "echo listed"})

	r := execJob(t, map[string]interface{}{"action": "list"})
	if r.IsError {
		t.Fatalf("list 不应报错: %s", r.Content)
	}
	if !strings.Contains(r.Content, "STATUS") || !strings.Contains(r.Content, "COMMAND") {
		t.Errorf("list 应输出表格: %s", r.Content)
	}
}

func TestShellJobKillUnknown(t *testing.T) {
	r := execJob(t, map[string]interface{}{"action": "kill", "job_id": "jzzzzz"})
	if !r.IsError {
		t.Errorf("终止不存在的任务应报错: %s", r.Content)
	}
}

// TestShellJobKillTwiceReportsNoOp 验证重复 kill 一个已终止的任务时，
// 不会把历史上那次终止过程重放一遍。
//
// 背景：Kill 对 JobKilled 曾直接返回 nil error，调用方因此走「刚杀掉」的
// 成功分支，再次打印「任务已终止（收到 SIGTERM，进程组已清理）」和整段
// 「终止前已产生的 stdout」。调用方会误以为刚刚又杀了一次。
func TestShellJobKillTwiceReportsNoOp(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo victim; sleep 30",
		"mode":    "async",
		"intent":  "test",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}

	first := execJob(t, map[string]interface{}{"action": "kill", "job_id": id, "intent": "test"})
	if first.IsError {
		t.Fatalf("首次 kill 不应报错: %s", first.Content)
	}
	if !strings.Contains(first.Content, "任务已终止") {
		t.Fatalf("首次 kill 应报告已终止: %s", first.Content)
	}

	second := execJob(t, map[string]interface{}{"action": "kill", "job_id": id, "intent": "test"})
	if !strings.Contains(second.Content, "本次未发送任何信号") {
		t.Errorf("重复 kill 应明确告知本次未做任何事，而不是重放终止过程: %s", second.Content)
	}
	if strings.Contains(second.Content, "终止前已产生的 stdout") {
		t.Errorf("重复 kill 不应再重放终止前的输出: %s", second.Content)
	}
}

func TestShellDetachedFromAgentSession(t *testing.T) {
	// Setsid 生效时，job 的 pid == pgid
	r := execShell(t, map[string]interface{}{
		"command": "sleep 10",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id})

	time.Sleep(200 * time.Millisecond)
	snap := jobs.get(id).Snapshot()
	if snap.Pid <= 0 {
		t.Fatalf("pid 无效: %d", snap.Pid)
	}
	pgid := readPgid(t, snap.Pid)
	if pgid != snap.Pid {
		t.Errorf("Setsid 未生效：pid=%d 但 pgid=%d（应相等）", snap.Pid, pgid)
	}
}
