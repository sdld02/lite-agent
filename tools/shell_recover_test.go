package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRecoverAdoptsOrphan 验证 agent 重启后能认领遗留的运行中任务。
func TestRecoverAdoptsOrphan(t *testing.T) {
	// 模拟上一个 agent 进程遗留的后台任务
	cmd := exec.Command("sleep", "30")
	setDetach(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动模拟孤儿进程失败: %v", err)
	}
	pid := cmd.Process.Pid

	id := "jorphan"
	dir := jobsDir()
	m := jobMeta{
		ID:        id,
		Command:   "sleep 30",
		Pid:       pid,
		Status:    JobRunning,
		StartedAt: time.Now(),
		OutPath:   filepath.Join(dir, id+".out"),
		ErrPath:   filepath.Join(dir, id+".err"),
		ExitPath:  filepath.Join(dir, id+".exit"),
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatalf("写入元数据失败: %v", err)
	}
	defer func() {
		os.Remove(filepath.Join(dir, id+".json"))
		os.Remove(m.OutPath)
		os.Remove(m.ErrPath)
		os.Remove(m.ExitPath)
	}()

	// 新 registry 模拟 agent 重启后的首次访问
	r := &jobRegistry{jobs: make(map[string]*Job)}
	r.recover()

	j := r.get(id)
	if j == nil {
		t.Fatalf("应认领遗留任务 %s", id)
	}
	snap := j.Snapshot()
	if snap.Status != JobRunning {
		t.Errorf("认领后应仍为 running，实际 %s", snap.Status)
	}
	if !snap.Adopted {
		t.Errorf("应标记为认领来的任务（Adopted=true）")
	}

	// 清理：杀掉并回收，避免留下僵尸进程
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// TestRecoverMarksDeadJob 验证进程已消失的遗留任务被正确标记为结束。
func TestRecoverMarksDeadJob(t *testing.T) {
	id := "jdead"
	dir := jobsDir()

	// 用一个肯定不存在的 pid。
	// StartedAt 取当前时间：recover 只保留最近 maxRecentJobs 条已完成记录，
	// 用过去的时间戳会被同目录下更新的记录挤出，导致用例受环境污染。
	m := jobMeta{
		ID:        id,
		Command:   "no-such-command",
		Pid:       999999,
		Status:    JobRunning,
		StartedAt: time.Now(),
		OutPath:   filepath.Join(dir, id+".out"),
		ErrPath:   filepath.Join(dir, id+".err"),
		ExitPath:  filepath.Join(dir, id+".exit"),
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatalf("写入元数据失败: %v", err)
	}
	// 模拟 .exit 记录了真实退出码
	if err := os.WriteFile(m.ExitPath, []byte("137"), 0o644); err != nil {
		t.Fatalf("写入退出码失败: %v", err)
	}
	defer func() {
		os.Remove(filepath.Join(dir, id+".json"))
		os.Remove(m.OutPath)
		os.Remove(m.ErrPath)
		os.Remove(m.ExitPath)
	}()

	r := &jobRegistry{jobs: make(map[string]*Job)}
	r.recover()

	j := r.get(id)
	if j == nil {
		t.Fatalf("应恢复任务 %s 的记录", id)
	}
	snap := j.Snapshot()
	if snap.Status != JobExited {
		t.Errorf("进程已消失的任务应标记为 exited，实际 %s", snap.Status)
	}
	if snap.ExitCode != 137 {
		t.Errorf("应从 .exit 文件恢复退出码 137，实际 %d", snap.ExitCode)
	}
}

// TestShellJobOutputAfterCompletion 验证已结束的任务仍可回溯输出。
func TestShellJobOutputAfterCompletion(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "echo done-and-gone"})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}

	out := execJob(t, map[string]interface{}{"action": "output", "job_id": id})
	if !strings.Contains(out.Content, "done-and-gone") {
		t.Errorf("已完成任务的输出应可查询: %s", out.Content)
	}
	if !strings.Contains(out.Content, "status=exited") {
		t.Errorf("应显示已结束状态: %s", out.Content)
	}
	// 已结束的任务不应再提示 kill
	if strings.Contains(out.Content, "终止执行") {
		t.Errorf("已结束的任务不应提示终止: %s", out.Content)
	}
}

// TestShellMaxConcurrent 验证并发上限生效。
func TestShellMaxConcurrent(t *testing.T) {
	tool := NewShellToolUnsafe()
	var ids []string
	defer func() {
		for _, id := range ids {
			execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
		}
	}()

	var lastErr string
	for i := 0; i < maxConcurrentJobs+2; i++ {
		res, _ := tool.Execute(nil, map[string]interface{}{
			"command": "sleep 10",
			"mode":    "async",
			"intent":  "test",
		})
		if res.IsError {
			lastErr = res.Content
			break
		}
		if id := extractJobID(res.Content); id != "" {
			ids = append(ids, id)
		}
	}
	if lastErr == "" {
		t.Fatalf("超过 %d 个并发任务时应拒绝，实际全部成功", maxConcurrentJobs)
	}
	if !strings.Contains(lastErr, "并发任务已达上限") {
		t.Errorf("错误信息应说明并发上限: %s", lastErr)
	}
}
