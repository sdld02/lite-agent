package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"lite-agent/agent"
	"lite-agent/session"
	"lite-agent/tools"
)

// awaitTestProvider 第一轮返回 ask_user_question 的 tool_call，恢复后返回最终文本
type awaitTestProvider struct {
	calls  int
	resume bool
}

func (p *awaitTestProvider) Chat(ctx context.Context, messages []agent.Message, tools []agent.ToolDefinition) (*agent.Message, error) {
	return &agent.Message{Role: "assistant", Content: "非流式"}, nil
}

func (p *awaitTestProvider) ChatStream(ctx context.Context, messages []agent.Message, tools []agent.ToolDefinition, handler agent.StreamEventHandler) (*agent.Message, error) {
	p.calls++
	if p.calls == 1 {
		args := json.RawMessage(`{"questions":[{"question":"选哪个？","header":"方案","options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}],"intent":"澄清"}`)
		return &agent.Message{
			Role: "assistant",
			ToolCalls: []agent.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: agent.FunctionCall{Name: "ask_user_question", Arguments: args},
			}},
		}, nil
	}
	p.resume = true
	return &agent.Message{Role: "assistant", Content: "按 A 继续完成了"}, nil
}

// newTestHandler 构造一个不依赖真实 WebSocket 的连接处理器
func newTestHandler(t *testing.T, provider agent.LLMProvider) (*ConnectionHandler, *SessionRunner) {
	t.Helper()

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("创建 store 失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv := &Server{
		store:    store,
		provider: provider,
	}
	h := &ConnectionHandler{
		store:   store,
		outChan: make(chan outMsg, 256),
		ctx:     ctx,
		cancel:  cancel,
		runners: make(map[string]*SessionRunner),
		server:  srv,
	}

	sess := session.NewSession()
	ag := agent.NewAgent(provider)
	ag.AddTool(tools.NewAskUserQuestionTool())
	runnerCtx, runnerCancel := context.WithCancel(ctx)
	runner := &SessionRunner{
		sess:   sess,
		ag:     ag,
		ctx:    runnerCtx,
		cancel: runnerCancel,
	}
	h.runners[sess.ID] = runner
	h.activeSessionID = sess.ID
	return h, runner
}

// drainMessages 取出写队列中的全部消息
func drainMessages(h *ConnectionHandler) []ServerMessage {
	var out []ServerMessage
	for {
		select {
		case om := <-h.outChan:
			if om.msgType != 1 { // 跳过 ping
				continue
			}
			var m ServerMessage
			if err := json.Unmarshal(om.data, &m); err != nil {
				continue
			}
			out = append(out, m)
		default:
			return out
		}
	}
}

func hasMsg(msgs []ServerMessage, typ string) *ServerMessage {
	for i := range msgs {
		if msgs[i].Type == typ {
			return &msgs[i]
		}
	}
	return nil
}

// TestAskQuestionPauseAndResume 验证：提问会暂停本轮并下发卡片，
// 回答后从暂停点恢复执行，且会话持久化了提问状态。
func TestAskQuestionPauseAndResume(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)

	if !runner.tryStartTurn() {
		t.Fatal("占用执行权失败")
	}
	h.execTurn(runner, "开始", false)

	msgs := drainMessages(h)
	askMsg := hasMsg(msgs, MsgTypeAskQuestion)
	if askMsg == nil {
		t.Fatalf("未下发 ask_question，实际消息: %+v", msgs)
	}
	if askMsg.QuestionID == "" || len(askMsg.Questions) != 1 {
		t.Fatalf("ask_question 内容不完整: %+v", askMsg)
	}
	// 必须下发创建时间，否则刷新后前端会重新计时
	if askMsg.CreatedAt == "" {
		t.Fatalf("ask_question 缺少 created_at: %+v", askMsg)
	}
	if hasMsg(msgs, MsgTypeDone) != nil {
		t.Fatal("提问暂停时不应下发 done")
	}
	if runner.running.Load() {
		t.Fatal("暂停后应释放执行权")
	}
	if !runner.sess.HasPendingQuestion() {
		t.Fatal("提问状态未写入会话")
	}

	// 答案带回 question_id 后应触发恢复执行
	h.handleAnswerQuestion(runner.sess.ID, askMsg.QuestionID, map[string]string{"选哪个？": "A"})
	waitFor(t, func() bool { return !runner.running.Load() && provider.calls >= 2 })

	msgs = drainMessages(h)
	if hasMsg(msgs, MsgTypeQuestionCleared) == nil {
		t.Fatalf("未下发 question_cleared: %+v", msgs)
	}
	if hasMsg(msgs, MsgTypeDone) == nil {
		t.Fatalf("恢复执行后应下发 done: %+v", msgs)
	}
	if runner.sess.HasPendingQuestion() {
		t.Fatal("回答后应清除会话中的提问状态")
	}

	// 恢复后持久化中不应再残留提问状态
	loaded, err := h.store.Load(runner.sess.ID)
	if err != nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	if loaded.PendingQuestion != nil {
		t.Fatalf("持久化中仍残留提问: %+v", loaded.PendingQuestion)
	}
}

// TestAnswerQuestionIDMismatch 验证旧卡片的答案不会误提交到新提问
func TestAnswerQuestionIDMismatch(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)

	if !runner.tryStartTurn() {
		t.Fatal("占用执行权失败")
	}
	h.execTurn(runner, "开始", false)
	DrainAndGetAsk := hasMsg(drainMessages(h), MsgTypeAskQuestion)
	if DrainAndGetAsk == nil {
		t.Fatal("未下发 ask_question")
	}

	// 用错误的 question_id 提交
	h.handleAnswerQuestion(runner.sess.ID, "q-bogus", map[string]string{"选哪个？": "A"})
	msgs := drainMessages(h)
	if hasMsg(msgs, MsgTypeError) == nil {
		t.Fatalf("question_id 不匹配应报错: %+v", msgs)
	}
	if !runner.sess.HasPendingQuestion() {
		t.Fatal("答案被拒绝时不应清除提问状态")
	}
	if provider.calls != 1 {
		t.Fatal("答案被拒绝时不应触发恢复执行")
	}
}

// TestAnswerWithText 验证提问期间用户直接发消息时，文本会作为该提问的答案
// （对应前端「打字即作答」路径）
func TestAnswerWithText(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)

	if !runner.tryStartTurn() {
		t.Fatal("占用执行权失败")
	}
	h.execTurn(runner, "开始", false)
	if hasMsg(drainMessages(h), MsgTypeAskQuestion) == nil {
		t.Fatal("未下发 ask_question")
	}

	// 用户在提问期间直接发消息（等价于在输入框打字作答）
	h.handleChat(runner.sess.ID, "用方案 B，顺便把日志级别调成 debug")
	waitFor(t, func() bool { return !runner.running.Load() && provider.calls >= 2 })

	mem := runner.ag.GetMemory()
	var backfilled bool
	for _, m := range mem {
		if m.Role == "user" && strings.Contains(m.Content, "用方案 B") {
			t.Fatalf("作答不应作为新的 user 消息追加: %+v", m)
		}
		if m.Role == "tool" && m.ToolCallID == "call-1" && strings.Contains(m.Content, "用方案 B") {
			backfilled = true
		}
	}
	if !backfilled {
		t.Fatalf("文本回答未回填到工具结果: %+v", mem)
	}
	if runner.sess.HasPendingQuestion() {
		t.Fatal("作答后应清除提问状态")
	}
}

// TestRestoreSkipsStalePendingQuestion 验证持久化快照滞后时（提问实际已回答）不会重复恢复提问
func TestRestoreSkipsStalePendingQuestion(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)
	_ = h

	// 模拟：memory 中该提问已有真实答案，但会话文件里还残留 pending_question
	runner.ag.SetMemory([]agent.Message{
		{Role: "user", Content: "开始"},
		{Role: "assistant", ToolCalls: []agent.ToolCall{{
			ID: "call-1", Type: "function",
			Function: agent.FunctionCall{Name: "ask_user_question"},
		}}},
		{Role: "tool", ToolCallID: "call-1", Content: "用户已回答了以下问题：\n- \"选哪个？\" → \"A\""},
	})
	runner.sess.SetPendingQuestion(&session.PendingQuestion{
		ID:         "q-stale",
		ToolCallID: "call-1",
		Questions:  []tools.Question{{Question: "选哪个？", Header: "方案"}},
		CreatedAt:  time.Now().Format(time.RFC3339),
	})

	runner.restorePendingQuestion()

	if runner.sess.HasPendingQuestion() {
		t.Fatal("已回答的陈旧提问不应被恢复")
	}
	if runner.getPendingQuestion() != nil {
		t.Fatal("内存中不应产生待回答提问")
	}
}

// TestQuestionCancelBackfillsResult 验证取消提问会回填占位结果，避免 tool_calls 悬空
func TestQuestionCancelBackfillsResult(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)

	if !runner.tryStartTurn() {
		t.Fatal("占用执行权失败")
	}
	h.execTurn(runner, "开始", false)
	_ = drainMessages(h)

	h.handleCancel(runner.sess.ID)
	if runner.sess.HasPendingQuestion() {
		t.Fatal("取消后应清除提问状态")
	}

	mem := runner.ag.GetMemory()
	last := mem[len(mem)-1]
	if last.Role != "tool" || last.ToolCallID != "call-1" {
		t.Fatalf("取消后工具结果未回填: %+v", last)
	}
	if last.Content == "" || last.Content == "(该提问正在等待用户回答，尚未返回结果)" {
		t.Fatalf("取消后应回填有效内容: %q", last.Content)
	}
}

// TestQuestionTimeoutAutoResume 验证配置了超时后会自动跳过并继续执行
func TestQuestionTimeoutAutoResume(t *testing.T) {
	provider := &awaitTestProvider{}
	h, runner := newTestHandler(t, provider)
	h.server.SetQuestionTimeout(50 * time.Millisecond)

	if !runner.tryStartTurn() {
		t.Fatal("占用执行权失败")
	}
	h.execTurn(runner, "开始", false)
	if hasMsg(drainMessages(h), MsgTypeAskQuestion) == nil {
		t.Fatal("未下发 ask_question")
	}

	waitFor(t, func() bool { return !runner.running.Load() && provider.calls >= 2 })

	msgs := drainMessages(h)
	cleared := hasMsg(msgs, MsgTypeQuestionCleared)
	if cleared == nil || cleared.Reason != "expired" {
		t.Fatalf("超时后应下发 question_cleared(expired): %+v", msgs)
	}
	if hasMsg(msgs, MsgTypeDone) == nil {
		t.Fatalf("超时后应继续执行并下发 done: %+v", msgs)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待超时")
}
