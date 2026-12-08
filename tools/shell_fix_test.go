package tools

import (
	"strings"
	"testing"
	"time"
)

// ==================== 复现测试：修复前应当失败 ====================

// TestShellTrailingOperatorIsSyntaxError 验证残缺命令不会被静默「补全」成功。
//
// 背景：wrapCommand 在用户命令后追加 "\n__la_ec=$?...", 而 bash 允许 &&
// / || / | 跨行续接，于是 "echo hi &&" 被拼成 "echo hi && __la_ec=$?" ——
// 一条合法命令。结果是语法错误被伪装成 exit=0，调用方以为命令成功了。
//
// 期望：这类命令必须以非 0 退出码 + 语法错误信息返回。
func TestShellTrailingOperatorIsSyntaxError(t *testing.T) {
	cases := []struct {
		name    string
		command string
	}{
		{"and-and", "echo hi &&"},
		{"pipe", "echo hi |"},
		{"or-or", "false ||"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := execShell(t, map[string]interface{}{"command": c.command})

			if strings.Contains(r.Content, "exit=0") {
				t.Errorf("残缺命令 %q 被静默补全为成功（exit=0）：\n%s", c.command, r.Content)
			}
			// 期望看到 shell 的语法错误提示
			low := strings.ToLower(r.Content)
			if !strings.Contains(low, "syntax error") && !strings.Contains(low, "unexpected") {
				t.Errorf("残缺命令 %q 应报告语法错误，实际：\n%s", c.command, r.Content)
			}
		})
	}
}

// TestWaitMsNotFooledByOtherStreamBytes 验证 wait_ms 的「进展」判定不混用量纲。
//
// 背景：waitForProgress 曾把 baseline 设为单条流的字节偏移，却拿
// OutSize+ErrSize（两条流之和）与它比较。只要 stderr 非空，
// 「已经超出 baseline」就恒成立，wait_ms 立刻返回 —— 轮询退化成立即返回。
//
// 期望：调用时没有未读积压，wait_ms 应当真的等到有新输出或超时。
func TestWaitMsNotFooledByOtherStreamBytes(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": `echo out; echo err >&2; sleep 3; echo late`,
		"mode":    "async",
		"intent":  "test",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}

	// 两条流各自取当前长度（"out\n" / "err\n" 均为 4 字节），
	// 此时没有任何未读积压
	start := time.Now()
	res := execJob(t, map[string]interface{}{
		"action":     "output",
		"job_id":     id,
		"out_cursor": 4,
		"err_cursor": 4,
		"wait_ms":    1200,
		"intent":     "test",
	})
	elapsed := time.Since(start)

	// 1.2s 内没有任何新输出，因此至少应等接近 wait_ms
	if elapsed < 900*time.Millisecond {
		t.Errorf("wait_ms=1200 却只等了 %v，说明被 stderr 字节数误判为「有新输出」：\n%s",
			elapsed.Round(time.Millisecond), res.Content)
	}

	// 收尾，避免残留后台任务影响其他测试
	execJob(t, map[string]interface{}{"action": "kill", "job_id": id, "intent": "test"})
}

// TestResidualReapedAfterNaturalExit 验证任务自然结束（未调用 kill）后，
// 命令遗留的后台进程会被自动回收。
//
// 背景：reapResidualGroup 只在 shell_job kill 里调用。若命令是
// `sleep 30 & echo ...` 这种「立刻退出但留下后代」的形态，job 会变成
// exited，而那个 sleep 变成 PPID=1 的孤儿进程，任何工具都再也碰不到它。
//
// 期望：任务结束后的短时间内，原进程组被清理干净。
func TestResidualReapedAfterNaturalExit(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": `sleep 30 & echo "child=$!"`,
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}

	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	snap := j.Snapshot()
	if snap.Status != JobExited {
		t.Fatalf("job 应已自然退出，实际 %s", snap.Status)
	}

	// 无论断言结果如何，测试结束前都要清干净，避免污染宿主环境
	t.Cleanup(func() { _ = killProcessGroup(snap.Pid, true) })

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if !processGroupAlive(snap.Pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("任务自然结束后，遗留的后台进程（进程组 %d）未被回收", snap.Pid)
}

// ==================== 回归测试：包裹命令后这些写法必须继续可用 ====================

// TestWrappedCommandKeepsNormalScripts 验证收尾逻辑的包裹方式不会破坏
// 常见脚本形态：多行、函数定义、if/case、heredoc、trap、注释结尾、管道。
func TestWrappedCommandKeepsNormalScripts(t *testing.T) {
	cases := []struct {
		name     string
		command  string
		want     string
		wantExit string
	}{
		{
			name:     "多行脚本",
			command:  "echo one\necho two",
			want:     "two",
			wantExit: "exit=0",
		},
		{
			name:     "函数定义后调用",
			command:  "f() {\n  echo in-func\n}\nf",
			want:     "in-func",
			wantExit: "exit=0",
		},
		{
			name:     "if 块",
			command:  "if [ 1 -eq 1 ]; then\n  echo yes-if\nfi",
			want:     "yes-if",
			wantExit: "exit=0",
		},
		{
			name:     "case 块",
			command:  "case x in\n  x) echo hit-case ;;\nesac",
			want:     "hit-case",
			wantExit: "exit=0",
		},
		{
			name:     "heredoc",
			command:  "cat <<EOF\nheredoc-body\nEOF",
			want:     "heredoc-body",
			wantExit: "exit=0",
		},
		{
			name:     "注释结尾",
			command:  "echo commented # trailing comment",
			want:     "commented",
			wantExit: "exit=0",
		},
		{
			name:     "管道",
			command:  "printf 'a\\nb\\n' | head -1",
			want:     "a",
			wantExit: "exit=0",
		},
		{
			name:     "尾随分号",
			command:  "echo semi;",
			want:     "semi",
			wantExit: "exit=0",
		},
		{
			name:     "反斜杠续行",
			command:  "echo back \\\nslash",
			want:     "back slash",
			wantExit: "exit=0",
		},
		{
			name:     "失败命令退出码保留",
			command:  "exit 7",
			wantExit: "exit=7",
		},
		{
			name:     "false 退出码保留",
			command:  "false",
			wantExit: "exit=1",
		},
		{
			// exec 会替换掉 shell 本身，收尾语句不会执行；
			// 退出码必须由 WaitStatus 兜底给出。
			name:     "exec 替换进程",
			command:  "exec /bin/sh -c 'exit 9'",
			wantExit: "exit=9",
		},
		{
			// { } 分组不创建子 shell，trap 必须仍然生效
			name:     "trap 同 shell 生效",
			command:  "trap 'echo trap-fired' EXIT\necho body",
			want:     "trap-fired",
			wantExit: "exit=0",
		},
		{
			// set -e 在分组内同样生效，且失败退出码要能传出来
			name:     "set -e 提前退出",
			command:  "set -e\nfalse\necho never-printed",
			wantExit: "exit=1",
		},
		{
			// 分组内定义的变量仍在同一 shell，不外泄也不丢失
			name:     "变量赋值跨行",
			command:  "x=hello\necho \"val=$x\"",
			want:     "val=hello",
			wantExit: "exit=0",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := execShell(t, map[string]interface{}{"command": c.command})
			if c.want != "" && !strings.Contains(r.Content, c.want) {
				t.Errorf("输出应包含 %q，实际：\n%s", c.want, r.Content)
			}
			if c.wantExit != "" && !strings.Contains(r.Content, c.wantExit) {
				t.Errorf("应以 %q 结束，实际：\n%s", c.wantExit, r.Content)
			}
		})
	}
}
