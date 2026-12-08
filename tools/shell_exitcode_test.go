package tools

import (
	"os"
	"strings"
	"testing"
	"time"
)

// ==================== 退出码 ====================

// TestExitCodeFromFailingCommand 验证普通失败命令的退出码不会被吞成 0。
//
// 回归保护：wrapCommand 注入的收尾语句（printf > .exit）是脚本最后一条命令，
// 它成功执行会把 shell 进程的退出码重置为 0。若 Job.finish 只信 cmd.Wait()，
// 下面这些失败全部会被报告成 exit=0，让模型把失败当成功。
func TestExitCodeFromFailingCommand(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"false 内建", "false", "exit=1"},
		{"命令不存在", "not_a_real_command_zzz", "exit=127"},
		{"子 shell 退出码", "sh -c 'exit 7'", "exit=7"},
		{"管道末端失败", "true | false", "exit=1"},
		{"多语句最后一条失败", "true; false", "exit=1"},
		{"复合命令短路失败", "false && echo never", "exit=1"},
		{"显式 exit", "exit 42", "exit=42"},
		{"exec 替换进程", "exec false", "exit=1"},
		{"成功命令", "true", "exit=0"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := execShell(t, map[string]interface{}{"command": c.cmd})
			if !strings.Contains(r.Content, c.want) {
				t.Errorf("命令 %q 期望 %s，实际输出:\n%s", c.cmd, c.want, r.Content)
			}
		})
	}
}

// TestExitFileRecordsRealCode 验证 .exit 文件落盘的是真实退出码，
// 而不只是"收尾语句成功"的 0。
func TestExitFileRecordsRealCode(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "false"})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	code, ok := readExitFile(j.ExitPath)
	if !ok || code != 1 {
		t.Errorf(".exit 应记录真实退出码 1，实际 code=%d ok=%v", code, ok)
	}
}

// TestExitFileBackfilledForExit 验证 exit 提前终止（收尾语句未执行）时，
// finish 会把 cmd.Wait() 的退出码补写进 .exit。
//
// 这关系到 agent 重启后的恢复：没有这份记录，recover 只能把任务判成 killed。
func TestExitFileBackfilledForExit(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "exit 9"})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	code, ok := readExitFile(j.ExitPath)
	if !ok || code != 9 {
		t.Errorf("exit 9 后 .exit 应被补写为 9，实际 code=%d ok=%v", code, ok)
	}
	if snap := j.Snapshot(); snap.ExitCode != 9 {
		t.Errorf("快照退出码应为 9，实际 %d", snap.ExitCode)
	}
}

// ==================== wait_ms 语义 ====================

// TestWaitMsWaitsForNewOutput 验证 wait_ms 对「已有历史输出」的任务仍然生效。
//
// 回归保护：旧实现把「文件非空」当成有进展，于是已经输出过内容的任务
// 会在第一个轮询周期就返回，wait_ms 形同虚设。
func TestWaitMsWaitsForNewOutput(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "echo first; sleep 10",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id})

	// 等 first 落盘，确保调用时文件已非空
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	execJob(t, map[string]interface{}{
		"action":  "output",
		"job_id":  id,
		"wait_ms": float64(1200),
	})
	elapsed := time.Since(start)

	if elapsed < 900*time.Millisecond {
		t.Errorf("无新增输出时 wait_ms 应等待接近 1200ms，实际只等了 %v", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Errorf("wait_ms 不应显著超过请求时长，实际 %v", elapsed)
	}
}

// ==================== 孤儿任务安全 ====================

// TestAdoptedJobCannotBeKilled 验证 agent 重启后认领的孤儿任务拒绝终止。
//
// 原因：孤儿任务没有可校验的进程句柄，磁盘上的 pid 可能已被系统复用；
// kill(-pid) 会连带杀掉一个无关的进程组，极端情况下包括 agent 自己。
//
// 这个用例故意把 Pid 设成本进程：若实现漏掉保护，误发的 kill(-pid)
// 会直接把测试进程打掉，而不是留下一个能被断言的失败。
func TestAdoptedJobCannotBeKilled(t *testing.T) {
	const id = "jadopt1"
	dir := jobsDir()

	j := &Job{
		ID: id, Command: "sleep 999", Pid: os.Getpid(),
		Status: JobRunning, ExitCode: -1,
		StartedAt: time.Now(),
		OutPath:   dir + "/" + id + ".out",
		ErrPath:   dir + "/" + id + ".err",
		ExitPath:  dir + "/" + id + ".exit",
		done:      make(chan struct{}),
	}
	jobs.mu.Lock()
	jobs.jobs[id] = j
	jobs.mu.Unlock()
	defer func() {
		jobs.mu.Lock()
		delete(jobs.jobs, id)
		jobs.mu.Unlock()
		removeJobFiles(id)
	}()

	_, err := jobs.Kill(id, "")
	if err == nil {
		t.Fatal("孤儿任务不应允许终止，但 Kill 返回了 nil")
	}
	if !strings.Contains(err.Error(), "无法安全终止") {
		t.Errorf("错误信息应说明无法安全终止，实际: %v", err)
	}
	if !processAlive(os.Getpid()) {
		t.Fatal("测试进程被误杀：孤儿任务保护失效")
	}
}

// TestIsSessionLeader 验证 setsid 启动的 job 满足 pgid == pid，
// 这是 recover 识别 pid 复用的依据。
func TestIsSessionLeader(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "sleep 5",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id})

	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	snap := j.Snapshot()
	if !isSessionLeader(snap.Pid) {
		t.Errorf("setsid 启动的 job 应为进程组组长: pid=%d", snap.Pid)
	}
	if isSessionLeader(0) {
		t.Error("pid=0 不应被判为组长")
	}
}

// ==================== 清理触发 ====================

// TestStartTriggersCleanup 验证清理不再只依赖 shell_job action=list。
//
// 若模型整场会话都不调 list，过期任务的落盘文件会一直堆着。
func TestStartTriggersCleanup(t *testing.T) {
	const id = "jstartcl"
	dir := jobsDir()

	j := &Job{
		ID: id, Command: "true", Pid: 1,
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
	// 清空上次清理时间，让 Start 里的 maybeCleanup 立即触发
	jobs.lastCleanup = time.Time{}
	jobs.mu.Unlock()

	execShell(t, map[string]interface{}{"command": "true"})

	if jobs.get(id) != nil {
		t.Error("过期任务应由 Start 触发的清理移除")
	}
	if _, err := os.Stat(j.OutPath); !os.IsNotExist(err) {
		t.Error("过期任务的文件应被删除")
	}
}
