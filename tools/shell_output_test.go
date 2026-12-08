package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ==================== readOutput：截断与对齐 ====================

// writeTemp 写入临时输出文件，返回路径。
func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入临时文件失败: %v", err)
	}
	return path
}

// TestReadOutputFoldsLongLine 验证超长单行被折叠。
//
// 回归保护：一条 50KB 的单行输出（base64、压缩 JSON、进度条刷屏）在旧实现里
// 会原样占满 10KB 展示窗口，既昂贵又完全不可读。
func TestReadOutputFoldsLongLine(t *testing.T) {
	long := strings.Repeat("A", 50000)
	path := writeTemp(t, long)

	ov, err := readOutput(path, 0, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		t.Fatalf("readOutput 出错: %v", err)
	}
	if ov.FoldedLines == 0 {
		t.Fatal("超长单行应被折叠")
	}
	if len(ov.Data) > 4*maxDisplayLineRunes {
		t.Errorf("折叠后仍过长: %d 字节", len(ov.Data))
	}
	if !strings.Contains(ov.Data, "省略") {
		t.Errorf("应为折叠行给出省略说明: %s", ov.Data)
	}
	// 折叠必须保留开头，否则无法判断这一行是什么
	if !strings.HasPrefix(ov.Data, strings.Repeat("A", 100)) {
		t.Error("折叠后应保留行首内容")
	}
}

// TestReadOutputHeadTailOnLineBoundary 验证 head/tail 切割点落在行边界上。
func TestReadOutputHeadTailOnLineBoundary(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "row-%03d\n", i) // 每行 8 字节
	}
	path := writeTemp(t, b.String()) // 共 2400 字节

	// head=1020 不是 8 的整数倍，必然落在行中间，实现应回退到 1016（127 行）
	ov, err := readOutput(path, 0, 1020, 1024, outputRangeBytes)
	if err != nil {
		t.Fatalf("readOutput 出错: %v", err)
	}
	if ov.Mode != "head-tail" {
		t.Fatalf("应为 head-tail 模式，实际 %s", ov.Mode)
	}
	if !strings.Contains(ov.Data, "row-000") {
		t.Error("应保留头部内容")
	}
	if !strings.Contains(ov.Data, "row-299") {
		t.Error("应保留尾部内容")
	}
	if !strings.Contains(ov.Data, "中间省略") {
		t.Errorf("必须显式标出中间省略，否则首尾拼接会误导: %s", ov.Data)
	}

	// 任何被展示的行都必须完整（形如 row-NNN），不能出现被切断的半行
	for _, ln := range strings.Split(ov.Data, "\n") {
		if strings.HasPrefix(ln, "row-") && len(ln) != len("row-000") {
			t.Errorf("出现了被切断的半行: %q", ln)
		}
	}
	if ov.Omitted <= 0 {
		t.Errorf("省略量应为正，实际 %d", ov.Omitted)
	}
}

// TestReadOutputCursorMidRune 验证 cursor 落在多字节字符内部时不会产生乱码。
//
// 回归保护：旧实现直接按字节 offset 读取，片段以续字节开头，渲染成 U+FFFD。
// 期望行为是回退到该字符的起始位置，因此输出会从「包含 cursor 的那个字符」开始。
func TestReadOutputCursorMidRune(t *testing.T) {
	content := "中文测试行第1条🚀\n中文测试行第2条🚀\n"
	path := writeTemp(t, content)

	cases := []struct {
		name   string
		cursor int64
		want   string
	}{
		// cursor=1 落在"中"内部 → 回退到 0
		{"落在汉字内部", 1, content},
		// cursor=23 落在 emoji（22-25 字节）内部 → 回退到 22
		{"落在 emoji 内部", 23, "🚀\n中文测试行第2条🚀\n"},
		// cursor=4 落在"文"内部 → 回退到 3
		{"落在第二个汉字内部", 4, "文测试行第1条🚀\n中文测试行第2条🚀\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ov, err := readOutput(path, c.cursor, outputHeadBytes, outputTailBytes, outputRangeBytes)
			if err != nil {
				t.Fatalf("readOutput 出错: %v", err)
			}
			if ov.Mode != "range" {
				t.Fatalf("应为 range 模式，实际 %s", ov.Mode)
			}
			if strings.ContainsRune(ov.Data, '\uFFFD') {
				t.Errorf("cursor=%d 产生乱码: %q", c.cursor, ov.Data)
			}
			if ov.Data != c.want {
				t.Errorf("cursor=%d 回退后内容不符\n期望: %q\n实际: %q", c.cursor, c.want, ov.Data)
			}
		})
	}
}

// TestReadOutputCursorBeyondEnd 验证 cursor 越界时明确回报 EOF。
//
// 回归保护：旧实现返回一个 Data 为空的 range 片段，调用方只能看到一行
// header，无法分辨「确实没有新输出」还是「工具出错了」。
func TestReadOutputCursorBeyondEnd(t *testing.T) {
	path := writeTemp(t, "hello\n")

	ov, err := readOutput(path, 999999, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		t.Fatalf("readOutput 出错: %v", err)
	}
	if ov.Mode != "eof" {
		t.Errorf("越界 cursor 应返回 eof 模式，实际 %s", ov.Mode)
	}
	if ov.NextCursor != int64(len("hello\n")) {
		t.Errorf("eof 时 NextCursor 应对齐到文件末尾，实际 %d", ov.NextCursor)
	}
}

// TestReadOutputCursorKeepsTrailingPartialRune 验证增量读取不会跳过
// 落在窗口末尾的不完整字符。
//
// 旧实现的 NextCursor 按原始读取字节数前进，被 trim 掉的残字节就永久丢失了。
func TestReadOutputCursorKeepsTrailingPartialRune(t *testing.T) {
	// 让 maxBytes 恰好把一个 3 字节汉字切成 1 字节
	content := "ab中"
	path := writeTemp(t, content)

	ov, err := readOutput(path, 1, outputHeadBytes, outputTailBytes, 2) // 读 "b" + "中" 的第 1 字节
	if err != nil {
		t.Fatalf("readOutput 出错: %v", err)
	}
	if strings.ContainsRune(ov.Data, '\uFFFD') {
		t.Errorf("不应出现乱码: %q", ov.Data)
	}
	if ov.NextCursor != 2 {
		t.Errorf("NextCursor 应停在残字符之前（2），实际 %d", ov.NextCursor)
	}

	// 从 NextCursor 续读，必须能拿到完整字符
	next, err := readOutput(path, ov.NextCursor, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		t.Fatalf("续读出错: %v", err)
	}
	if !strings.Contains(next.Data, "中") {
		t.Errorf("续读应拿到完整字符，实际: %q", next.Data)
	}
}

// TestReadOutputSmallContentFull 验证小输出仍然全量返回，不做无谓截断。
func TestReadOutputSmallContentFull(t *testing.T) {
	path := writeTemp(t, "line1\nline2\n")
	ov, err := readOutput(path, 0, outputHeadBytes, outputTailBytes, outputRangeBytes)
	if err != nil {
		t.Fatalf("readOutput 出错: %v", err)
	}
	if ov.Mode != "full" || ov.Data != "line1\nline2\n" {
		t.Errorf("小输出应全量返回，实际 mode=%s data=%q", ov.Mode, ov.Data)
	}
}

// ==================== 工具层行为 ====================

// TestShellJobCursorNegative 验证负数游标被拒绝，且旧版单一 cursor 已废弃。
func TestShellJobCursorNegative(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "echo x"})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	out := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id, "out_cursor": float64(-5),
	})
	if !out.IsError {
		t.Errorf("负数 out_cursor 应报错: %s", out.Content)
	}
	if !strings.Contains(out.Content, "out_cursor") {
		t.Errorf("错误信息应说明是 out_cursor 的问题: %s", out.Content)
	}

	errOut := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id, "err_cursor": float64(-1),
	})
	if !errOut.IsError {
		t.Errorf("负数 err_cursor 应报错: %s", errOut.Content)
	}

	// 旧版单一 cursor 会把 stdout 的偏移套到 stderr 上导致漏读，
	// 因此不再静默接受，而是明确告知改用双游标。
	legacy := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id, "cursor": float64(1),
	})
	if !legacy.IsError || !strings.Contains(legacy.Content, "out_cursor") {
		t.Errorf("旧 cursor 参数应被拒绝并提示改用双游标: %s", legacy.Content)
	}
}

// TestShellJobIncrementalStderrNotSkipped 验证 stderr 的增量读取不会被
// stdout 的偏移跳过。
//
// 背景：早期实现用一个 cursor 同时读两条流，下一次的游标又取两者 max。
// stdout 远长于 stderr 时，stderr 后续新增的内容会被直接跳过且永不补回 ——
// stdout 刷屏的长跑任务（构建日志、npm install）因此会静默吞掉错误输出，
// 模型据此把失败当成成功。实测过的表现形式：.err 文件里明明白白有
// "FATAL-ERROR" 26 字节，带游标查询却回「无新增输出」。
func TestShellJobIncrementalStderrNotSkipped(t *testing.T) {
	// stdout 先刷出上千字节，1 秒后才往 stderr 写一行错误
	r := execShell(t, map[string]interface{}{
		"command": `seq 1 300; sleep 1; echo "FATAL-MARK" >&2; sleep 2`,
		"mode":    "async",
		"intent":  "test",
	})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	defer execJob(t, map[string]interface{}{"action": "kill", "job_id": id, "intent": "test"})

	// 首次全量读：此时 stderr 还是空的，拿到两条流各自的游标
	first := execJob(t, map[string]interface{}{"action": "output", "job_id": id, "intent": "test"})
	outCursor, errCursor := extractCursors(first.Content)
	if outCursor == 0 {
		t.Fatalf("未拿到 out_cursor: %s", first.Content)
	}

	// 等 stderr 真正写入
	time.Sleep(1500 * time.Millisecond)

	// 按游标增量读：err_cursor 仍为 0，stderr 的新内容必须拿得到
	second := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id,
		"out_cursor": float64(outCursor), "err_cursor": float64(errCursor),
		"intent": "test",
	})
	if !strings.Contains(second.Content, "FATAL-MARK") {
		t.Errorf("stderr 增量内容被跳过（stdout 游标 %d 越过了 stderr 长度）:\n%s",
			outCursor, second.Content)
	}
	// stdout 没有新内容，不应重复返回旧输出
	if strings.Contains(second.Content, "OUT-LINE") || strings.Contains(second.Content, "seq") {
		t.Errorf("stdout 不应重复返回旧内容: %s", second.Content)
	}

	// 两条流都推进到末尾后再查一次，应明确回报「无新增输出」
	final := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id,
		"out_cursor": float64(outCursor), "err_cursor": float64(len("FATAL-MARK\n")),
		"intent": "test",
	})
	if !strings.Contains(final.Content, "无新增输出") {
		t.Errorf("两流都已读到末尾时应提示无新增输出: %s", final.Content)
	}
}

// TestShellJobOutputEOFMessage 验证读到末尾时给出明确提示。
func TestShellJobOutputEOFMessage(t *testing.T) {
	r := execShell(t, map[string]interface{}{"command": "echo only-line"})
	id := extractJobID(r.Content)
	if id == "" {
		t.Fatalf("未拿到 job_id: %s", r.Content)
	}
	out := execJob(t, map[string]interface{}{
		"action": "output", "job_id": id,
		"out_cursor": float64(999999), "err_cursor": float64(999999),
	})
	if out.IsError {
		t.Fatalf("不应报错: %s", out.Content)
	}
	if !strings.Contains(out.Content, "无新增输出") {
		t.Errorf("应明确提示已到末尾: %s", out.Content)
	}
}

// TestShellJobListPagination 验证 list 的 limit / offset 分页。
func TestShellJobListPagination(t *testing.T) {
	for i := 0; i < 5; i++ {
		execShell(t, map[string]interface{}{"command": "echo paged"})
	}

	page := execJob(t, map[string]interface{}{"action": "list", "limit": float64(2)})
	if page.IsError {
		t.Fatalf("list 不应报错: %s", page.Content)
	}
	lines := 0
	for _, ln := range strings.Split(page.Content, "\n") {
		if strings.Contains(ln, " status=exited") || strings.HasPrefix(ln, "j") && strings.Contains(ln, "exited") {
			lines++
		}
	}
	if !strings.Contains(page.Content, "第 1-2 条") {
		t.Errorf("应给出分页边界提示: %s", page.Content)
	}

	next := execJob(t, map[string]interface{}{
		"action": "list", "limit": float64(2), "offset": float64(2),
	})
	if !strings.Contains(next.Content, "第 3-4 条") {
		t.Errorf("offset 翻页应生效: %s", next.Content)
	}

	bad := execJob(t, map[string]interface{}{"action": "list", "offset": float64(-1)})
	if !bad.IsError {
		t.Errorf("负数 offset 应报错: %s", bad.Content)
	}

	// offset 越过末尾时不能输出倒置区间（例如「第 35-34 条」）
	over := execJob(t, map[string]interface{}{"action": "list", "offset": float64(9999)})
	if over.IsError {
		t.Fatalf("offset 超界不应报错: %s", over.Content)
	}
	if !strings.Contains(over.Content, "已超出范围") {
		t.Errorf("offset 超界应明确说明超出范围而非给出区间: %s", over.Content)
	}
}

// TestShellTimeoutClampNotified 验证 timeout_ms 超上限时会告知调用方。
func TestShellTimeoutClampNotified(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command":    "echo fast",
		"timeout_ms": float64(maxShellTimeoutMs) * 10,
	})
	if !strings.Contains(r.Content, "超过上限") {
		t.Errorf("应提示 timeout_ms 被截到上限: %s", r.Content)
	}
}

// TestKillReapsResidualBackground 验证 shell_job kill 能回收命令遗留的后台进程。
//
// 场景：命令用 nohup + disown 启动后台进程后立即退出，job 变成 exited，
// 后台进程仍留在原进程组里。旧实现只回一句「已结束无需终止」，
// 那个进程从此无法通过任何工具回收。
func TestKillReapsResidualBackground(t *testing.T) {
	r := execShell(t, map[string]interface{}{
		"command": "nohup sleep 30 >/dev/null 2>&1 & echo started pid=$!; disown; exit 0",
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
		t.Fatalf("job 应已退出，实际 %s", snap.Status)
	}
	// 注意：后台进程可能还没完成 setsid 布局，稍等再断言
	time.Sleep(300 * time.Millisecond)
	if !processGroupAlive(snap.Pid) {
		t.Skip("后台进程已不在原进程组（环境差异），跳过残留回收校验")
	}

	kill := execJob(t, map[string]interface{}{"action": "kill", "job_id": id})
	if kill.IsError {
		t.Fatalf("kill 已结束任务不应报错: %s", kill.Content)
	}
	if !strings.Contains(kill.Content, "已清理") {
		t.Errorf("应提示已清理遗留后台进程: %s", kill.Content)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !processGroupAlive(snap.Pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("遗留的后台进程未被清理")
}
