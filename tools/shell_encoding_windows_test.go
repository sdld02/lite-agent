//go:build windows

package tools

import (
	"strings"
	"testing"
	"time"
)

// TestShellChineseOutputNotMangled 验证 PowerShell 的中文输出不会被按错误编码解码。
//
// 回归点：Windows 控制台默认代码页是 936(GBK)，PowerShell 按它把字符串编码后
// 写入 stdout，而 Go 侧直接按 UTF-8 解释这些字节，于是中文全部变成 "����"。
// 修复方式是在用户命令前注入 [Console]::OutputEncoding = UTF8。
func TestShellChineseOutputNotMangled(t *testing.T) {
	const want = "中文输出测试"
	r := execShell(t, map[string]interface{}{
		"command": "Write-Output '" + want + "'",
	})

	if !strings.Contains(r.Content, want) {
		t.Errorf("中文输出被破坏\n  期望包含: %q\n  实际输出:\n%s", want, r.Content)
	}
	if strings.Contains(r.Content, "\uFFFD") {
		t.Errorf("输出中出现 U+FFFD 替换字符，说明解码时用错了编码：\n%s", r.Content)
	}
}

// TestShellChineseFromNativeProcess 验证由 PowerShell 拉起的原生程序
// （cmd.exe）输出的中文同样正常 —— 这条路径依赖 [Console]::OutputEncoding
// 对子进程输出的解码行为，光改 PowerShell 自己的输出编码不够。
func TestShellChineseFromNativeProcess(t *testing.T) {
	const want = "原生程序中文"
	r := execShell(t, map[string]interface{}{
		"command": "cmd /c echo " + want,
	})

	if !strings.Contains(r.Content, want) {
		t.Errorf("原生程序的中文输出被破坏\n  期望包含: %q\n  实际输出:\n%s", want, r.Content)
	}
}

// TestShellStderrChineseNotMangled stderr 是独立文件，走的是同一条编码路径，
// 必须单独验证 —— 只修 stdout 会让错误信息继续是乱码。
func TestShellStderrChineseNotMangled(t *testing.T) {
	const want = "中文错误输出"
	r := execShell(t, map[string]interface{}{
		"command": "[Console]::Error.WriteLine('" + want + "')",
	})

	if !strings.Contains(r.Content, want) {
		t.Errorf("stderr 中文输出被破坏\n  期望包含: %q\n  实际输出:\n%s", want, r.Content)
	}
}

// TestEncodingPreludeKeepsExitCodes 确认注入的编码设置不会污染退出码语义。
//
// prelude 是脚本的第一条语句，理论上不影响末尾的 $? / $LASTEXITCODE 取值，
// 但这属于「改了 A 却弄坏 B」的典型风险点，必须锁死。
func TestEncodingPreludeKeepsExitCodes(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    string
	}{
		{"显式 exit 7", "exit 7", "exit=7"},
		{"命令不存在", "no_such_command_xyz_123", "exit=1"},
		{"正常结束", "Write-Output ok", "exit=0"},
		{"末尾失败命令", "Write-Output a; throw 'boom'", "exit=1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := execShell(t, map[string]interface{}{"command": c.command})
			if !strings.Contains(r.Content, c.want) {
				t.Errorf("命令 %q 应以 %q 结束，实际：\n%s", c.command, c.want, r.Content)
			}
		})
	}
}

// TestShellKillReportsKilled 验证被主动终止的任务被如实标记为 killed。
//
// 回归点：Windows 上 taskkill /F 结束进程后，cmd.Wait() 只给出一个退出码
// （通常是 1），与业务代码自己的失败退出码完全同形。finish 因此把状态记成
// JobExited，shell_job kill 便报告「任务在终止前已自然结束（exit=1）」——
// 调用方无法分辨「我杀掉了它」和「它自己失败了」。
func TestShellKillReportsKilled(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "Start-Sleep -Seconds 60",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id：%s", r.Content)
	}
	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	t.Cleanup(func() { _ = killProcessGroup(j.Pid, true) })

	// 等 PowerShell 真正把进程拉起来，否则 taskkill 可能扑空
	time.Sleep(1200 * time.Millisecond)

	res := execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
	if strings.Contains(res.Content, "自然结束") {
		t.Errorf("被终止的任务不应报告为「自然结束」：\n%s", res.Content)
	}
	if !strings.Contains(res.Content, "status=killed") {
		t.Errorf("期望 status=killed，实际：\n%s", res.Content)
	}
	if !strings.Contains(res.Content, "任务已终止") {
		t.Errorf("期望「任务已终止」提示，实际：\n%s", res.Content)
	}
}

// TestShellKillIsFast 验证 Windows 上 kill 不再白等 2 秒优雅期。
//
// Windows 的 taskkill 不带 /F 只是给窗口发 WM_CLOSE，控制台程序收不到，
// 等待宽限期毫无意义。原先每次 kill 固定多花 2s，从调用方看就是
// 「kill 一个立刻该死的进程要等 3 秒」。
func TestShellKillIsFast(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "Start-Sleep -Seconds 60",
		"mode":    "async",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id：%s", r.Content)
	}
	j := jobs.get(id)
	if j == nil {
		t.Fatalf("registry 中找不到任务 %s", id)
	}
	t.Cleanup(func() { _ = killProcessGroup(j.Pid, true) })

	time.Sleep(1200 * time.Millisecond)

	start := time.Now()
	execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
	elapsed := time.Since(start)

	if elapsed > 1800*time.Millisecond {
		t.Errorf("kill 耗时 %v，超过预期（应在 1.8s 内完成，即 killHardWait 的量级）",
			elapsed.Round(time.Millisecond))
	}
}

// TestStartsWithParamBlock 覆盖 param 块的识别边界。
//
// 这段判断决定「要不要注入编码修正」：误判成 true 会让普通命令白白丢掉
// 中文修正，误判成 false 则会让 param 命令直接跑不起来。
func TestStartsWithParamBlock(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"param()", true},
		{"param($x)", true},
		{"  \n\tparam($x)\nWrite-Output $x", true},
		{"PARAM($x)", true},
		{"param", false},     // 单个词不是参数块
		{"params -x", false}, // 前缀相似但是另一个关键字
		{"Write-Output param", false},
		{"", false},
	}
	for _, c := range cases {
		if got := startsWithParamBlock(c.cmd); got != c.want {
			t.Errorf("startsWithParamBlock(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}
}

// TestParamCommandStillRuns 端到端验证以 param 块开头的命令仍可执行。
//
// 代价是这类命令放弃自动编码修正（中文可能乱码），换取「命令不会因为
// prelude 插在 param 前面而直接报语法错误」。
func TestParamCommandStillRuns(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "param()\nWrite-Output 'param-ok'",
	})
	if !strings.Contains(r.Content, "param-ok") {
		t.Errorf("param 块命令未能正常执行：\n%s", r.Content)
	}
}
