package session

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lite-agent/agent"
)

// 用真实会话文件（0.9MB、含工具调用）验证防回退：临时拷贝，不动原文件。
func TestRealSessionStalePrefix(t *testing.T) {
	src := os.Getenv("REAL_SESSION_FILE")
	if src == "" {
		t.Skip("未设置 REAL_SESSION_FILE")
	}
	dir := t.TempDir()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, filepath.Base(src)))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatalf("copy: %v", err)
	}
	out.Close()

	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	id := filepath.Base(src[:len(src)-len(".json")])
	full, err := st.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	original := len(full.Messages)
	if original < 20 {
		t.Skipf("消息太少(%d)，跳过", original)
	}

	// 模拟旧连接副本：截掉最后 10 条，并把 UpdatedAt 刷成更晚
	stale := &Session{Version: full.Version, ID: full.ID, CreatedAt: full.CreatedAt}
	cut := original - 10
	stale.SetMessages(full.Messages[:cut])
	stale.UpdatedAt = time.Now().Add(time.Hour).Format(time.RFC3339)

	start := time.Now()
	if err := st.Save(stale); err != nil {
		t.Fatalf("Save: %v", err)
	}
	t.Logf("在 %d 条真实消息上执行防回退检查耗时 %v", original, time.Since(start))

	got, err := st.Load(id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(got.Messages) != original {
		t.Fatalf("真实会话被旧副本覆盖：期望 %d 条，实际 %d 条", original, len(got.Messages))
	}

	// 常规追加路径（内存更长）：验证不会误伤，并观察额外开销
	appended := &Session{Version: full.Version, ID: full.ID, CreatedAt: full.CreatedAt}
	appended.SetMessages(append(append([]agent.Message{}, full.Messages...), agent.Message{Role: "user", Content: "新增"}))
	start = time.Now()
	if err := st.Save(appended); err != nil {
		t.Fatalf("追加保存失败: %v", err)
	}
	t.Logf("追加保存（%d 条消息）耗时 %v", original+1, time.Since(start))
	if got2, err := st.Load(id); err != nil || len(got2.Messages) != original+1 {
		t.Fatalf("追加未生效：%v, %d 条", err, len(got2.Messages))
	}
}
