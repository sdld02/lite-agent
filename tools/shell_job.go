package tools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"lite-agent/agent"
)

// 输出展示阈值：head 小于 tail，因为命令的失败原因几乎总在输出末尾。
//
// 这三个值是「上下文成本」与「信息完整度」的平衡点。判断依据：
//   - 一次工具调用塞进 10KB 输出，就足以挤掉大段对话上下文，而绝大多数
//     命令的有效信息只有首尾几十行；
//   - head 只用于确认「命令确实开始执行了」，tail 才承载失败原因；
//   - 增量窗口（outputRangeBytes）单独收窄，因为它常常被高频轮询。
const (
	outputHeadBytes  = 1536
	outputTailBytes  = 6 * 1024
	outputRangeBytes = 8 * 1024
	// 行数上限。字节阈值封不住「大量短行」这类输出：seq 1 3000 只有 13KB，
	// 按字节算会保留上千行毫无信息量的数字。有效信息几乎总集中在首尾
	// 几十行，所以再叠一层行数限制，两个上限取更严的那个。
	outputHeadLines = 40
	outputTailLines = 60
	// maxDisplayLineRunes 单行显示上限。base64、压缩 JSON、进度条刷屏这类
	// 长行信息密度极低，原样展示只会挤占上下文，超过就折叠。
	maxDisplayLineRunes = 400
	// maxWaitMs output 长轮询上限
	maxWaitMs = 60 * 1000
)

// ShellJobTool 管理 shell 后台任务：查询输出、终止执行、列出任务。
type ShellJobTool struct{}

func NewShellJobTool() *ShellJobTool {
	return &ShellJobTool{}
}

func (t *ShellJobTool) Name() string {
	return "shell_job"
}

func (t *ShellJobTool) Description() string {
	return "管理 shell 后台任务。action=output 查询任务输出（支持增量），action=kill 终止任务，" +
		"action=list 列出所有任务。当 shell 工具返回 job_id 且状态为 running 时使用。" +
		"输出可能因非 TTY 全缓冲而略有延迟。"
}

func (t *ShellJobTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"output", "kill", "list"},
				"description": "操作类型：output 查询输出，kill 终止任务，list 列出所有任务",
			},
			"job_id": map[string]interface{}{
				"type":        "string",
				"description": "任务 ID（如 j3f8k2）。action=output/kill 时必填，可从 shell 的返回结果中获取",
			},
			// 两条流的偏移必须独立传递：stdout 常常刷屏而 stderr 只有几行报错，
			// 共用一个偏移会让较短那条流的未读内容被永久跳过。
			"out_cursor": map[string]interface{}{
				"type":        "integer",
				"description": "可选，上一次返回的 out_cursor。传入后只返回 stdout 新增部分",
			},
			"err_cursor": map[string]interface{}{
				"type":        "integer",
				"description": "可选，上一次返回的 err_cursor。与 out_cursor 相互独立，不能套用同一个值",
			},
			"wait_ms": map[string]interface{}{
				"type":        "integer",
				"description": "可选，最长等待毫秒数（上限 60000）。有新增输出或任务结束即返回，用于等待任务完成",
			},
			"limit": map[string]interface{}{
				"type":        "integer",
				"description": "可选（action=list），最多显示多少条，默认 20，上限 200",
			},
			"offset": map[string]interface{}{
				"type":        "integer",
				"description": "可选（action=list），跳过最近的多少条，用于翻页查看更早的任务",
			},
			"intent": map[string]interface{}{
				"type":        "string",
				"description": "调用此工具的意图，如: 查询构建进度",
			},
		},
		"required": []string{"action", "intent"},
	}
}

func (t *ShellJobTool) Execute(ctx context.Context, args map[string]interface{}) (*agent.ToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 归属隔离：只能看到并操作本会话自己发起的任务
	owner := jobOwner(ctx)

	action, _ := args["action"].(string)
	jobID, _ := args["job_id"].(string)

	switch action {
	case "output":
		if jobID == "" {
			return errResult("action=output 时 job_id 必填"), nil
		}
		// 旧版单一 cursor 取自 stdout 的字节偏移，却被同时用于读取 stderr：
		// stderr 比 stdout 短时，其新增内容会被跳过且永不补回 —— stdout 刷屏
		// 的长跑任务因此会静默吞掉错误输出。这里直接拒绝旧参数，不做静默降级，
		// 否则调用方会得到一个「看起来正常、实际漏读」的结果。
		if _, legacy := args["cursor"]; legacy {
			return validationResult("cursor 参数已废弃，请分别使用 out_cursor 与 err_cursor" +
				"（两者取自上一次返回的 out_cursor / err_cursor）"), nil
		}
		outCursor := toInt64(args["out_cursor"])
		if outCursor < 0 {
			return validationResult(fmt.Sprintf("out_cursor 不能为负数（收到 %d）；不传或传 0 表示从头读取", outCursor)), nil
		}
		errCursor := toInt64(args["err_cursor"])
		if errCursor < 0 {
			return validationResult(fmt.Sprintf("err_cursor 不能为负数（收到 %d）；不传或传 0 表示从头读取", errCursor)), nil
		}
		waitMs := int(toInt64(args["wait_ms"]))
		return t.execOutput(owner, jobID, outCursor, errCursor, waitMs), nil

	case "kill":
		if jobID == "" {
			return errResult("action=kill 时 job_id 必填"), nil
		}
		return t.execKill(owner, jobID), nil

	case "list":
		limit := int(toInt64(args["limit"]))
		offset := int(toInt64(args["offset"]))
		if offset < 0 {
			return validationResult(fmt.Sprintf("offset 不能为负数（收到 %d）", offset)), nil
		}
		return t.execList(owner, limit, offset), nil

	default:
		return errResult(fmt.Sprintf("未知 action %q，可选值：output / kill / list", action)), nil
	}
}

// execOutput 查询任务输出。
//
// outCursor / errCursor 分别是 stdout 与 stderr 的字节偏移。两条流的长度
// 通常相差极大（stdout 刷屏、stderr 只有几行报错），因此必须各自推进。
func (t *ShellJobTool) execOutput(owner, jobID string, outCursor, errCursor int64, waitMs int) *agent.ToolResult {
	j := jobs.getOwned(jobID, owner)
	if j == nil {
		return errResult(fmt.Sprintf("任务 %q 不存在（可用 shell_job action=list 查看）", jobID))
	}

	if waitMs > 0 {
		if waitMs > maxWaitMs {
			waitMs = maxWaitMs
		}
		waitForProgress(j, outCursor, errCursor, time.Duration(waitMs)*time.Millisecond)
	}

	snap := j.Snapshot()

	outView, err := readOutput(snap.OutPath, outCursor, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		return errResult(fmt.Sprintf("读取输出失败: %v", err))
	}
	errView, _ := readOutput(snap.ErrPath, errCursor, outputHeadBytes, outputTailBytes, outputRangeBytes)

	var b strings.Builder
	b.WriteString(statusHeader(snap))
	b.WriteString("\n")

	appendStream(&b, "stdout", outView, outCursor)
	appendStream(&b, "stderr", errView, errCursor)

	// 增量查询却两条流都没拿到新内容：要明说，否则模型只能看到一行 header，
	// 无法分辨是「确实没有新输出」还是「这次调用把内容丢了」。
	// 偏移按流分别汇报，避免再次制造「一条流的偏移代表两条流」的误解。
	noNewOut := outView.Mode == "eof" || outView.Mode == "empty"
	noNewErr := errView.Mode == "eof" || errView.Mode == "empty"
	if (outCursor > 0 || errCursor > 0) && noNewOut && noNewErr {
		fmt.Fprintf(&b, "无新增输出（stdout 已读到 %d，stderr 已读到 %d）\n",
			outView.NextCursor, errView.NextCursor)
	}

	if snap.Status == JobRunning {
		fmt.Fprintf(&b, "\n命令仍在运行。非 TTY 环境下程序输出为全缓冲，可能略有延迟。\n")
		if outView.NextCursor > 0 || errView.NextCursor > 0 {
			fmt.Fprintf(&b, "继续追踪：shell_job(action=\"output\", job_id=%q, out_cursor=%d, err_cursor=%d)\n",
				jobID, outView.NextCursor, errView.NextCursor)
		}
		fmt.Fprintf(&b, "终止执行：shell_job(action=\"kill\", job_id=%q)\n", jobID)
	}

	return &agent.ToolResult{Content: b.String()}
}

// execKill 终止任务。
func (t *ShellJobTool) execKill(owner, jobID string) *agent.ToolResult {
	snap, err := jobs.Kill(jobID, owner)
	if err != nil {
		// 任务此前已被终止：只如实说明「本次没做任何事」。否则会走下面的
		// 成功分支，把历史上的那次终止过程重放一遍，调用方会误以为刚刚
		// 又杀了一次（并且会反复看到同一份「终止前输出」）。
		if errors.Is(err, errJobAlreadyKilled) {
			return &agent.ToolResult{Content: statusHeader(snap) + "\n" + err.Error() +
				"\n本次未发送任何信号。"}
		}
		// 已结束的任务不是错误，如实展示即可
		if snap.ID != "" {
			// 命令自身退出了，但它可能留下脱离 job 生命周期的后台子进程
			// （如 `nohup svc &` 之后 shell 立刻返回）。这些进程不再属于
			// 任何 job，shell_job 永远碰不到，不在这里回收就只能靠人工。
			if reapResidualGroup(snap) {
				return &agent.ToolResult{Content: statusHeader(snap) + "\n" + err.Error() +
					fmt.Sprintf("\n已清理该命令遗留的后台进程（原进程组 %d）", snap.Pid)}
			}
			return &agent.ToolResult{Content: statusHeader(snap) + "\n" + err.Error()}
		}
		return errResult(err.Error())
	}

	var b strings.Builder
	b.WriteString(statusHeader(snap))
	b.WriteString("\n")
	if snap.Status == JobKilled {
		if snap.Signal != "" {
			fmt.Fprintf(&b, "任务已终止（收到 %s，进程组已清理）\n", snap.Signal)
		} else {
			b.WriteString("任务已终止（进程组已清理）\n")
		}
	} else if snap.Status == JobRunning {
		b.WriteString("已发送终止信号，但进程仍未退出（可能处于不可中断状态）。\n")
		b.WriteString("可稍后用 shell_job(action=\"output\") 确认，或用系统工具手工清理。\n")
	} else {
		fmt.Fprintf(&b, "任务在终止前已自然结束（exit=%d）\n", snap.ExitCode)
	}
	if ov, err := readOutput(snap.OutPath, 0, outputHeadBytes, outputTailBytes, outputRangeBytes); err == nil && ov.Mode != "empty" {
		b.WriteString("\n终止前已产生的 stdout：\n")
		b.WriteString(ov.Data)
		b.WriteString("\n")
	}
	return &agent.ToolResult{Content: b.String()}
}

// execList 列出当前会话的任务，支持分页。
func (t *ShellJobTool) execList(owner string, limit, offset int) *agent.ToolResult {
	jobs.cleanup()
	snaps := jobs.List(owner)
	if len(snaps) == 0 {
		return &agent.ToolResult{Content: "当前没有 shell 任务。"}
	}

	running := 0
	for _, s := range snaps {
		if s.Status == JobRunning {
			running++
		}
	}

	// 默认只显示最近 20 条：任务多时全量列表会占满上下文，而模型真正关心的
	// 通常是刚启动的那几个。更早的任务通过 offset 翻页查看。
	const (
		defaultRows = 20
		maxRowsCap  = 200
	)
	if limit <= 0 {
		limit = defaultRows
	}
	if limit > maxRowsCap {
		limit = maxRowsCap
	}
	if offset > len(snaps) {
		offset = len(snaps)
	}

	window := snaps[offset:]
	if len(window) > limit {
		window = window[:limit]
	}

	var b strings.Builder
	fmt.Fprintf(&b, "共 %d 个任务（运行中 %d 个）\n\n", len(snaps), running)
	// 表头用 ASCII 以保证列对齐（中文宽度按字节算会错位）
	fmt.Fprintf(&b, "%-8s %-8s %-6s %-9s %s\n", "ID", "STATUS", "EXIT", "DURATION", "COMMAND")
	for _, s := range window {
		code := "-"
		if s.Status == JobExited {
			code = fmt.Sprintf("%d", s.ExitCode)
		} else if s.Status == JobKilled {
			code = "killed"
		}
		fmt.Fprintf(&b, "%-8s %-8s %-6s %-9s %s\n",
			s.ID, s.Status, code, humanDuration(s.Duration), truncateCommand(s.Command, 70))
	}

	// 分页边界必须说清楚，否则模型无法判断列表是否已经到底
	end := offset + len(window)
	if len(snaps) > end {
		fmt.Fprintf(&b, "\n（第 %d-%d 条，共 %d 个；继续查看更早的任务：offset=%d）\n",
			offset+1, end, len(snaps), end)
	} else if offset > 0 {
		if len(window) == 0 {
			// offset 已越过末尾：此时 offset+1 > end，不能按区间渲染，
			// 否则会打出「第 35-34 条」这种倒置区间。
			fmt.Fprintf(&b, "\n（offset=%d 已超出范围，共 %d 个任务，已到底）\n", offset, len(snaps))
		} else {
			fmt.Fprintf(&b, "\n（第 %d-%d 条，共 %d 个，已到底）\n", offset+1, end, len(snaps))
		}
	}
	return &agent.ToolResult{Content: b.String()}
}

// truncateCommand 把命令压成一行并限制长度，避免多行命令把表格捣乱。
func truncateCommand(cmd string, maxLen int) string {
	flat := strings.Join(strings.Fields(cmd), " ")
	r := []rune(flat)
	if len(r) <= maxLen {
		return flat
	}
	return string(r[:maxLen]) + "..."
}

// ==================== 渲染辅助 ====================

// statusHeader 生成一行任务状态摘要，形如：
// <job id=j3f8k2 status=exited exit=1 duration=1.2s>
func statusHeader(s JobSnapshot) string {
	switch s.Status {
	case JobRunning:
		return fmt.Sprintf("<job id=%s status=running duration=%s>", s.ID, humanDuration(s.Duration))
	case JobExited:
		return fmt.Sprintf("<job id=%s status=exited exit=%d duration=%s>", s.ID, s.ExitCode, humanDuration(s.Duration))
	default:
		sig := s.Signal
		if sig == "" {
			sig = "unknown"
		}
		return fmt.Sprintf("<job id=%s status=killed signal=%s duration=%s>", s.ID, sig, humanDuration(s.Duration))
	}
}

// appendStream 追加一个输出流的展示内容。
//
// 截断提示的措辞全部基于 outputView 里已算好的事实，不在展示层重新推断，
// 否则阈值一改就会出现「提示的省略量与实际不符」。
func appendStream(b *strings.Builder, name string, ov outputView, cursor int64) {
	data := strings.TrimRight(ov.Data, "\n")
	switch ov.Mode {
	case "empty", "eof":
		return
	case "full":
		fmt.Fprintf(b, "%s (%s):\n%s\n", name, humanBytes(int64(len(ov.Data))), data)
		appendFoldNote(b, ov)
	case "head-tail":
		fmt.Fprintf(b, "%s (共 %s):\n%s\n", name, humanBytes(ov.Total), data)
		appendFoldNote(b, ov)
	case "range":
		if strings.TrimSpace(data) == "" {
			return
		}
		fmt.Fprintf(b, "%s 新增 (offset %d → %d):\n%s\n", name, cursor, ov.NextCursor, data)
		appendFoldNote(b, ov)
	}
}

// appendFoldNote 提示本次展示中被折叠的超长行。
func appendFoldNote(b *strings.Builder, ov outputView) {
	if ov.FoldedLines > 0 {
		fmt.Fprintf(b, "（其中 %d 个超长行已折叠，单行最多显示 %d 字符）\n",
			ov.FoldedLines, maxDisplayLineRunes)
	}
}

// waitForProgress 等待任务产生「新增」输出或结束，最多 d。
//
// 新增的判定基准：outCursor/errCursor 是调用方上次读到的位置（两条流各自
// 独立）；两者都为 0（首次读全量）时必须取调用时刻的文件大小作为基线，
// 而不能拿「文件非空」当有进展 —— 已经输出过内容的任务会在第一个轮询
// 周期就返回，让 wait_ms 完全失效。
func waitForProgress(j *Job, outCursor, errCursor int64, d time.Duration) {
	s := j.Snapshot()

	// 调用时刻若任一条流已有未读内容，本次就能取到数据，不必再等新输出。
	// 两条流各自比较：早期版本拿「单条流的偏移」去比两条流的总字节数，
	// 只要 stderr 非空就恒成立，wait_ms 退化成每次都立即返回，长轮询失效。
	if (outCursor > 0 || errCursor > 0) && (s.OutSize > outCursor || s.ErrSize > errCursor) {
		return
	}
	// 基线也按流分别记录，避免两条流的增长混在一起互相干扰。
	baseOut, baseErr := s.OutSize, s.ErrSize

	deadline := time.Now().Add(d)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-j.Done():
			return
		case <-ticker.C:
		}

		cur := j.Snapshot()
		if cur.Status != JobRunning {
			return
		}
		if cur.OutSize > baseOut || cur.ErrSize > baseErr {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
	}
}

func errResult(msg string) *agent.ToolResult {
	return &agent.ToolResult{
		Content: agent.FormatToolError(fmt.Errorf("%s", msg)),
		IsError: true,
	}
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

func humanDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm%ds", m, s)
}

func toInt64(v interface{}) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case string:
		// 模型有时会把数字写成字符串，宽松接受；解析失败就当作未提供
		if r, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return r
		}
		return 0
	}
	return 0
}
