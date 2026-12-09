package tools

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"lite-agent/agent"
)

const (
	// defaultShellTimeoutMs 默认同步等待上限（2 分钟）。
	// 超时后命令不会被 kill，而是转入后台由 shell_job 继续跟踪。
	defaultShellTimeoutMs = 2 * 60 * 1000
	// maxShellTimeoutMs 允许模型指定的最大等待时长（30 分钟）。
	maxShellTimeoutMs = 30 * 60 * 1000
	// asyncSnapshotMs async 模式下的快照窗口：命令若在此时间内结束，
	// 直接返回结果而不必让模型再调一次 shell_job。
	asyncSnapshotMs = 150
)

// ShellTool Shell 命令执行工具
type ShellTool struct {
	allowedCommands map[string]bool // 允许执行的命令白名单（nil 表示不限制）
}

// NewShellTool 创建 Shell 工具（带默认安全白名单）
func NewShellTool() *ShellTool {
	// 默认允许的安全命令
	allowed := map[string]bool{
		// Unix 常用命令
		"ls": true, "pwd": true, "echo": true, "cat": true, "whoami": true,
		"date": true, "ping": true, "curl": true, "wget": true, "git": true,
		"go": true, "npm": true, "node": true, "python": true, "python3": true,
		"docker": true, "make": true, "mkdir": true, "sed": true, "awk": true,
		"grep": true, "head": true, "tail": true, "wc": true, "sort": true,
		"uniq": true, "diff": true, "find": true, "which": true, "env": true,

		// Windows 常用命令
		"dir": true, "cd": true, "type": true, "copy": true, "move": true,
		"del": true, "rmdir": true, "ren": true, "findstr": true,
		"tasklist": true, "taskkill": true, "netstat": true, "ipconfig": true,
		"systeminfo": true, "hostname": true, "where": true, "more": true,
		"attrib": true, "tree": true, "wmic": true, "chcp": true,

		// PowerShell 常用命令
		"Get-Content": true, "Get-ChildItem": true, "Get-Location": true,
		"Get-Process": true, "Get-Service": true, "Get-NetIPAddress": true,
		"Get-ComputerInfo": true, "Write-Output": true, "Test-Connection": true,
		"Select-String": true,
	}
	return &ShellTool{allowedCommands: allowed}
}

// NewShellToolUnsafe 创建不限制命令的 Shell 工具（慎用！）
func NewShellToolUnsafe() *ShellTool {
	return &ShellTool{allowedCommands: nil}
}

func (t *ShellTool) Name() string {
	return "shell"
}

func (t *ShellTool) Description() string {
	desc := "执行 shell 命令并返回输出结果。命令默认同步等待，超时后自动转入后台并返回 job_id，" +
		"之后可用 shell_job 查询输出或终止执行。" +
		"长驻进程（开发服务器、监听任务）建议显式使用 mode=\"async\" 立即返回。" +
		"注意：NEVER 使用 shell 执行 grep/rg/find 进行文件内容搜索，请使用专用的 grep 工具。"
	if runtime.GOOS == "windows" {
		// 底层是 PowerShell，与 cmd/bash 的习惯性写法差异很大，而且踩中后
		// 大多是「静默不执行」而非报错，必须提前说清楚。
		desc += "【Windows/PowerShell】多条命令用分号 ; 分隔，不要用 & —— PowerShell 里 & 是" +
			"后台作业/调用操作符，会把前一条命令丢进后台而静默不执行；环境变量用 $env:NAME 而非 %NAME%；" +
			"ver 等 cmd 内置命令不存在。"
	}
	return desc
}

func (t *ShellTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "要执行的 shell 命令，如: ls -la, git status, npm run build",
			},
			"cwd": map[string]interface{}{
				"type":        "string",
				"description": "可选，命令的工作目录。不填则使用 agent 当前目录。填了就不需要在命令里写 cd",
			},
			"env": map[string]interface{}{
				"type":                 "object",
				"description":          "可选，额外注入的环境变量，如 {\"NODE_ENV\":\"test\"}，会覆盖同名变量",
				"additionalProperties": map[string]interface{}{"type": "string"},
			},
			"timeout_ms": map[string]interface{}{
				"type":        "integer",
				"description": fmt.Sprintf("可选，同步等待上限（毫秒，不能为负），默认 %d，最大 %d（超出按上限执行）。注意不要用 timeout 命令（macOS 上不存在）", defaultShellTimeoutMs, maxShellTimeoutMs),
			},
			"mode": map[string]interface{}{
				"type": "string",
				"enum": []string{"auto", "sync", "async"},
				"description": "auto（默认）超时转后台；sync 超时则终止并返回失败；" +
					"async 立即返回 job_id，适合长驻进程",
			},
			"intent": map[string]interface{}{
				"type":        "string",
				"description": "命令的意图，如: 获取文件列表, 查看目录, 获取 Git 状态",
			},
		},
		"required": []string{"command", "intent"},
	}
}

func (t *ShellTool) Execute(ctx context.Context, args map[string]interface{}) (*agent.ToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	command, ok := args["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		return validationResult("command 参数必须是非空字符串"), nil
	}
	if _, ok := args["intent"].(string); !ok {
		return validationResult("intent 参数必须是字符串"), nil
	}

	// 白名单检查（仅在非 Unsafe 模式下生效）
	if t.allowedCommands != nil {
		parts := strings.Fields(command)
		if len(parts) > 0 && !t.allowedCommands[parts[0]] {
			return errResult(fmt.Sprintf("命令 '%s' 不在允许列表中", parts[0])), nil
		}
	}

	mode, _ := args["mode"].(string)
	switch mode {
	case "":
		mode = "auto"
	case "auto", "sync", "async":
	default:
		return validationResult(fmt.Sprintf("mode 只能是 auto / sync / async，收到 %q", mode)), nil
	}

	timeoutMs := toInt64(args["timeout_ms"])
	// 负数一律报错而不是悄悄回落到默认值：传 -1 的调用方往往是算错了，
	// 静默变成「等 2 分钟」会让它以为超时保护已经生效。
	if timeoutMs < 0 {
		return validationResult(fmt.Sprintf(
			"timeout_ms 不能为负数（收到 %d）；不传或传 0 表示使用默认值 %dms",
			timeoutMs, int64(defaultShellTimeoutMs))), nil
	}
	if timeoutMs == 0 {
		timeoutMs = defaultShellTimeoutMs
	}
	// 超上限时截到上限并告知调用方，而不是默默按上限跑——
	// 否则调用方会以为命令能等 40 分钟，却在 30 分钟时突然拿到 job_id。
	clampedNote := ""
	if timeoutMs > maxShellTimeoutMs {
		clampedNote = fmt.Sprintf("（timeout_ms=%d 超过上限，已按 %dms 执行）",
			timeoutMs, int64(maxShellTimeoutMs))
		timeoutMs = maxShellTimeoutMs
	}

	cwd, _ := args["cwd"].(string)
	if cwd != "" {
		if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
			return errResult(fmt.Sprintf("cwd 不是有效目录: %s", cwd)), nil
		}
	}

	var envMap map[string]string
	if raw, ok := args["env"].(map[string]interface{}); ok {
		envMap = make(map[string]string, len(raw))
		for k, v := range raw {
			if s, ok := v.(string); ok {
				envMap[k] = s
			}
		}
	}

	job, err := jobs.Start(StartSpec{
		Command: command,
		Cwd:     cwd,
		Env:     buildEnv(envMap),
		Owner:   jobOwner(ctx),
	})
	if err != nil {
		return errResult(err.Error()), nil
	}

	switch mode {
	case "async":
		select {
		case <-job.Done():
			return renderJob(job, clampedNote), nil
		case <-time.After(asyncSnapshotMs * time.Millisecond):
			return renderJob(job, clampedNote+"命令已在后台启动（未等待完成）。"), nil
		}

	default: // auto / sync
		timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
		defer timer.Stop()

		select {
		case <-job.Done():
			return renderJob(job, clampedNote), nil

		case <-ctx.Done():
			_, _ = jobs.Kill(job.ID, "")
			return renderJob(job, "命令因上下文取消被终止。"), nil

		case <-timer.C:
			if mode == "sync" {
				_, _ = jobs.Kill(job.ID, "")
				return renderJob(job, clampedNote+fmt.Sprintf("命令超过 %dms 未完成，已按 mode=\"sync\" 终止。", timeoutMs)), nil
			}
			return renderJob(job, clampedNote+fmt.Sprintf(
				"命令超过 %dms 未完成，已转入后台，进程继续运行。", timeoutMs)), nil
		}
	}
}

// renderJob 渲染一次 job 的执行结果。
func renderJob(j *Job, note string) *agent.ToolResult {
	snap := j.Snapshot()

	outView, err := readOutput(snap.OutPath, 0, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		return errResult(fmt.Sprintf("读取输出失败: %v", err))
	}
	errView, _ := readOutput(snap.ErrPath, 0, outputHeadBytes, outputTailBytes, outputRangeBytes)

	var b strings.Builder
	b.WriteString(statusHeader(snap))
	if note != "" {
		b.WriteString("\n")
		b.WriteString(note)
	}
	b.WriteString("\n")

	appendStream(&b, "stdout", outView, 0)
	appendStream(&b, "stderr", errView, 0)

	if outView.Mode == "empty" && errView.Mode == "empty" {
		b.WriteString("(无输出)\n")
	}

	// 被截断时给出完整日志路径，模型需要全文时可自行检索
	if outView.Mode == "head-tail" {
		fmt.Fprintf(&b, "\n[stdout 全文: %s]", snap.OutPath)
	}
	if errView.Mode == "head-tail" {
		fmt.Fprintf(&b, "\n[stderr 全文: %s]", snap.ErrPath)
	}

	// 运行中的任务给出明确的下一步，避免模型拿到 job_id 却不知道如何使用
	if snap.Status == JobRunning {
		fmt.Fprintf(&b, "\n后续查询：shell_job(action=\"output\", job_id=%q)\n", snap.ID)
		fmt.Fprintf(&b, "终止执行：shell_job(action=\"kill\", job_id=%q)\n", snap.ID)
	}

	return &agent.ToolResult{Content: b.String()}
}

// buildEnv 合并额外环境变量到当前进程环境。
// 同名变量先剔除原始定义再追加，避免重复 key 导致子进程读到旧值。
func buildEnv(extra map[string]string) []string {
	if len(extra) == 0 {
		return nil // nil → exec 继承 os.Environ()
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		key := kv
		if i := strings.IndexByte(kv, '='); i > 0 {
			key = kv[:i]
		}
		if _, override := extra[key]; override {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func validationResult(msg string) *agent.ToolResult {
	return &agent.ToolResult{
		Content: agent.FormatValidationError(msg),
		IsError: true,
	}
}
