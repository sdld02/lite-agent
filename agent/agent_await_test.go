package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// fakeAwaitTool 模拟 ask_user_question：登记提问后返回暂停信号
type fakeAwaitTool struct {
	paused bool
}

func (t *fakeAwaitTool) Name() string        { return "fake_ask" }
func (t *fakeAwaitTool) Description() string { return "fake" }
func (t *fakeAwaitTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (t *fakeAwaitTool) Execute(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	if ToolCallIDFromContext(ctx) == "" {
		return nil, errors.New("tool_call_id 未注入 context")
	}
	t.paused = true
	return nil, ErrAwaitingInput
}

// mockStreamProvider 第一轮返回 tool_call，之后返回最终文本
type mockStreamProvider struct {
	calls int
	seen  [][]Message
}

func (m *mockStreamProvider) Chat(ctx context.Context, messages []Message, tools []ToolDefinition) (*Message, error) {
	return &Message{Role: "assistant", Content: "非流式"}, nil
}

func (m *mockStreamProvider) ChatStream(ctx context.Context, messages []Message, tools []ToolDefinition, handler StreamEventHandler) (*Message, error) {
	m.seen = append(m.seen, append([]Message(nil), messages...))
	m.calls++

	if m.calls == 1 {
		args := json.RawMessage(`{"questions":[{"question":"用哪个方案？","header":"方案","options":[{"label":"A","description":"方案A"},{"label":"B","description":"方案B"}]}],"intent":"澄清"}`)
		return &Message{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: FunctionCall{Name: "fake_ask", Arguments: args},
			}},
		}, nil
	}
	return &Message{Role: "assistant", Content: "已按方案A继续"}, nil
}

// TestAwaitInputAndResume 验证暂停会保留合法的消息序列，恢复后能继续执行
func TestAwaitInputAndResume(t *testing.T) {
	provider := &mockStreamProvider{}
	tool := &fakeAwaitTool{}
	ag := NewAgent(provider)
	ag.AddTool(tool)

	_, err := ag.RunStream(context.Background(), "开始", nil)
	if !errors.Is(err, ErrAwaitingInput) {
		t.Fatalf("期望 ErrAwaitingInput，实际: %v", err)
	}
	if !tool.paused {
		t.Fatal("工具未被调用")
	}

	mem := ag.GetMemory()
	if len(mem) != 3 {
		t.Fatalf("期望 3 条消息（user/assistant/tool），实际 %d: %+v", len(mem), mem)
	}
	if mem[1].Role != "assistant" || len(mem[1].ToolCalls) != 1 {
		t.Fatalf("第 2 条应为带 tool_calls 的 assistant，实际: %+v", mem[1])
	}
	if mem[2].Role != "tool" || mem[2].ToolCallID != "call-1" {
		t.Fatalf("第 3 条应为配对的 tool 占位，实际: %+v", mem[2])
	}

	// 用户回答后回填并恢复执行
	ag.ReplaceToolResult("call-1", "用户已回答：A")
	resp, err := ag.Resume(context.Background(), nil)
	if err != nil {
		t.Fatalf("恢复执行失败: %v", err)
	}
	if resp != "已按方案A继续" {
		t.Fatalf("响应不符: %q", resp)
	}

	// 第二次请求中，assistant.tool_calls 之后必须紧跟配对 tool 消息
	second := provider.seen[1]
	var found bool
	for i := 0; i < len(second)-1; i++ {
		if second[i].Role == "assistant" && len(second[i].ToolCalls) > 0 {
			if second[i+1].Role == "tool" && second[i+1].ToolCallID == "call-1" {
				if second[i+1].Content != "用户已回答：A" {
					t.Fatalf("回填内容不符: %q", second[i+1].Content)
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("恢复请求中的消息序列不合法: %+v", second)
	}
}

// TestSanitizeMemory 验证中断遗留的 tool_calls 会被补齐配对结果
func TestSanitizeMemory(t *testing.T) {
	ag := NewAgent(&mockStreamProvider{})
	ag.SetMemory([]Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "c1", Type: "function", Function: FunctionCall{Name: "shell"}},
			{ID: "c2", Type: "function", Function: FunctionCall{Name: "grep"}},
		}},
		{Role: "tool", ToolCallID: "c1", Content: "ok"},
		{Role: "assistant", Content: "结束"},
	})

	ag.SanitizeMemory()
	mem := ag.GetMemory()

	if len(mem) != 5 {
		t.Fatalf("期望补齐为 5 条消息，实际 %d: %+v", len(mem), mem)
	}
	if mem[2].ToolCallID != "c1" || mem[3].ToolCallID != "c2" {
		t.Fatalf("配对结果顺序不符: %+v", mem[1:4])
	}

	// 幂等：再次调用不应重复插入
	ag.SanitizeMemory()
	if got := len(ag.GetMemory()); got != 5 {
		t.Fatalf("SanitizeMemory 非幂等，消息数变为 %d", got)
	}
}
