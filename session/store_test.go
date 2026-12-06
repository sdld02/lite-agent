package session

import (
	"reflect"
	"testing"
	"time"

	"lite-agent/agent"
)

func newTestSession(id string, msgs ...agent.Message) *Session {
	s := &Session{
		Version:   1,
		ID:        id,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	s.SetMessages(msgs)
	return s
}

func mustLoad(t *testing.T, st *Store, id string) *Session {
	t.Helper()
	s, err := st.Load(id)
	if err != nil {
		t.Fatalf("Load(%s): %v", id, err)
	}
	return s
}

// 旧连接副本（内存是磁盘的前缀）不得覆盖磁盘上更新的会话。
func TestSaveRejectsStalePrefix(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	id := "20260101-000001"
	first := newTestSession(id,
		agent.Message{Role: "user", Content: "第一条"},
		agent.Message{Role: "assistant", Content: "第二条"},
		agent.Message{Role: "user", Content: "第三条"},
	)
	if err := st.Save(first); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}

	// 模拟另一条连接持有的旧副本：只有前两条，且 UpdatedAt 比磁盘更晚
	stale := newTestSession(id,
		agent.Message{Role: "user", Content: "第一条"},
		agent.Message{Role: "assistant", Content: "第二条"},
	)
	stale.UpdatedAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := st.Save(stale); err != nil {
		t.Fatalf("旧副本保存不应报错: %v", err)
	}

	got := mustLoad(t, st, id)
	if len(got.Messages) != 3 {
		t.Fatalf("旧副本覆盖了磁盘：期望 3 条，实际 %d 条", len(got.Messages))
	}
	if got.Messages[2].Content != "第三条" {
		t.Fatalf("尾部消息被抹掉：%q", got.Messages[2].Content)
	}
}

// 正常追加（内存比磁盘长）必须允许写入。
func TestSaveAllowsAppend(t *testing.T) {
	st, _ := NewStore(t.TempDir())
	id := "20260101-000002"
	base := []agent.Message{
		{Role: "user", Content: "a"},
		{Role: "assistant", Content: "b"},
	}
	if err := st.Save(newTestSession(id, base...)); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}

	appended := newTestSession(id, append(base, agent.Message{Role: "user", Content: "c"})...)
	if err := st.Save(appended); err != nil {
		t.Fatalf("追加保存失败: %v", err)
	}

	got := mustLoad(t, st, id)
	if len(got.Messages) != 3 || got.Messages[2].Content != "c" {
		t.Fatalf("追加未生效：%+v", got.Messages)
	}
}

// 内容确实变了（不是旧副本前缀）时，即使更短也允许覆盖（例如用户清空/重置）。
func TestSaveAllowsDivergentShorter(t *testing.T) {
	st, _ := NewStore(t.TempDir())
	id := "20260101-000003"
	if err := st.Save(newTestSession(id,
		agent.Message{Role: "user", Content: "旧1"},
		agent.Message{Role: "assistant", Content: "旧2"},
		agent.Message{Role: "user", Content: "旧3"},
	)); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}

	if err := st.Save(newTestSession(id,
		agent.Message{Role: "user", Content: "全新1"},
		agent.Message{Role: "assistant", Content: "全新2"},
	)); err != nil {
		t.Fatalf("覆盖保存失败: %v", err)
	}

	got := mustLoad(t, st, id)
	if len(got.Messages) != 2 || got.Messages[0].Content != "全新1" {
		t.Fatalf("合法覆盖被拒绝：%+v", got.Messages)
	}
}

// 磁盘快照的 updated_at 更晚时跳过写入（跨进程保护）。
func TestSaveSkipsWhenDiskNewer(t *testing.T) {
	st, _ := NewStore(t.TempDir())
	id := "20260101-000004"
	disk := newTestSession(id, agent.Message{Role: "user", Content: "磁盘内容"})
	disk.UpdatedAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := st.Save(disk); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}

	older := newTestSession(id, agent.Message{Role: "user", Content: "内存旧内容"})
	if err := st.Save(older); err != nil {
		t.Fatalf("应静默跳过而非报错: %v", err)
	}

	got := mustLoad(t, st, id)
	if got.Messages[0].Content != "磁盘内容" {
		t.Fatalf("被更旧的内存覆盖：%q", got.Messages[0].Content)
	}
}

// 前缀判定本身的行为
func TestIsStalePrefix(t *testing.T) {
	a := []agent.Message{{Role: "user", Content: "1"}, {Role: "assistant", Content: "2"}}
	longer := append(append([]agent.Message{}, a...), agent.Message{Role: "user", Content: "3"})
	divergent := []agent.Message{{Role: "user", Content: "1"}, {Role: "assistant", Content: "X"}}

	if !IsStalePrefix(a, longer) {
		t.Fatal("应判定为旧副本前缀")
	}
	if IsStalePrefix(longer, a) {
		t.Fatal("更长的消息不应判定为前缀")
	}
	if IsStalePrefix(a, a) {
		t.Fatal("等长不应判定为前缀")
	}
	if IsStalePrefix(divergent, longer) {
		t.Fatal("内容不同不应判定为前缀")
	}
	if !reflect.DeepEqual(longer[:2], a) {
		t.Fatal("测试数据构造有误")
	}
}
