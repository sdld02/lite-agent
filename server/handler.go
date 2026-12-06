package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lite-agent/agent"
	"lite-agent/session"
	"lite-agent/tools"
	agentpkg "lite-agent/tools/agent"
	"lite-agent/tools/task"

	"github.com/gorilla/websocket"
)

// pendingQuestion 等待用户回答的提问（内存态；持久化副本在 session.PendingQuestion）
type pendingQuestion struct {
	id         string           // 提问唯一标识，应答时用于匹配
	toolCallID string           // 产生该提问的 tool_call_id，恢复时回填工具结果
	questions  []tools.Question // 问题列表
	createdAt  time.Time        // 创建时间
	expiresAt  time.Time        // 过期时间，零值表示不超时
	timer      *time.Timer      // 超时计时器（仅配置了超时时间时创建）
}

// stopTimer 停止超时计时器
func (pq *pendingQuestion) stopTimer() {
	if pq != nil && pq.timer != nil {
		pq.timer.Stop()
		pq.timer = nil
	}
}

// SessionRunner 封装单个 session 的独立运行状态
// 每个 session 拥有独立的 Agent 实例、context 和运行标志
type SessionRunner struct {
	sess   *session.Session
	ag     *agent.Agent
	mu     sync.Mutex // 保护 ctx/cancel 的并发访问
	ctx    context.Context
	cancel context.CancelFunc

	running atomic.Bool // 是否正在执行一轮对话（含暂停后的恢复执行）

	// 等待用户回答的提问（同一时间只会有一个）
	pendingQMu sync.Mutex
	pendingQ   *pendingQuestion
}

// tryStartTurn 尝试占用本轮执行权，成功后方可读写 Agent memory
func (r *SessionRunner) tryStartTurn() bool {
	return r.running.CompareAndSwap(false, true)
}

// getPendingQuestion 返回当前待回答提问（nil 表示无）
func (r *SessionRunner) getPendingQuestion() *pendingQuestion {
	r.pendingQMu.Lock()
	defer r.pendingQMu.Unlock()
	return r.pendingQ
}

// setPendingQuestion 设置/清除待回答提问，并同步到 session（持久化）
func (r *SessionRunner) setPendingQuestion(pq *pendingQuestion) {
	r.pendingQMu.Lock()
	old := r.pendingQ
	r.pendingQ = pq
	r.pendingQMu.Unlock()

	if old != nil && old != pq {
		old.stopTimer()
	}

	if pq == nil {
		r.sess.SetPendingQuestion(nil)
		return
	}

	spq := &session.PendingQuestion{
		ID:         pq.id,
		ToolCallID: pq.toolCallID,
		Questions:  pq.questions,
		CreatedAt:  pq.createdAt.Format(time.RFC3339),
	}
	if !pq.expiresAt.IsZero() {
		spq.ExpiresAt = pq.expiresAt.Format(time.RFC3339)
	}
	r.sess.SetPendingQuestion(spq)
}

// outMsg 表示一条待发送的 WebSocket 消息
type outMsg struct {
	msgType int    // websocket.TextMessage 或 websocket.PingMessage
	data    []byte // 消息数据
}

// ConnectionHandler 管理单个 WebSocket 连接
// 支持多个 session 并发执行
type ConnectionHandler struct {
	conn     *websocket.Conn
	store    *session.Store
	registry *agentpkg.ToolRegistry
	outChan  chan outMsg // 写队列，所有 WebSocket 写入通过此 channel 序列化

	ctx    context.Context
	cancel context.CancelFunc

	// 多 session 并发支持
	runners         map[string]*SessionRunner // key = server session ID
	runnersMu       sync.RWMutex
	activeSessionID string // 当前聚焦的 session ID

	// 追踪活跃的 runChat goroutine，确保关闭 outChan 前所有发送者已退出
	chatWg sync.WaitGroup

	// runDone 在 Run() 完全退出（含最后两次落盘）后关闭。
	// Server.Shutdown 会等它，若不等，defer 里的第二次落盘会被 os.Exit 截断。
	runDone chan struct{}

	// 服务引用（用于状态查询等）
	server *Server
}

// newConnectionHandler 创建连接处理器（内部使用，由 Server 调用）
func newConnectionHandler(conn *websocket.Conn, srv *Server) *ConnectionHandler {
	ctx, cancel := context.WithCancel(context.Background())

	h := &ConnectionHandler{
		conn:     conn,
		store:    srv.store,
		registry: srv.registry,
		outChan:  make(chan outMsg, 512), // 缓冲队列，解耦消息生产与 WebSocket 写入
		ctx:      ctx,
		cancel:   cancel,
		runners:  make(map[string]*SessionRunner),
		runDone:  make(chan struct{}),
		server:   srv,
	}

	// 恢复最新会话
	latest, err := srv.store.Latest()
	if err == nil && latest != nil {
		runner := h.createRunner(latest)
		h.runners[latest.ID] = runner
		h.activeSessionID = latest.ID
	} else {
		sess := session.NewSession()
		runner := h.createRunner(sess)
		h.runners[sess.ID] = runner
		h.activeSessionID = sess.ID
	}

	return h
}

// createRunner 创建一个新的 SessionRunner（初始化 Agent、注册工具、设置 memory）
func (h *ConnectionHandler) createRunner(sess *session.Session) *SessionRunner {
	ctx, cancel := context.WithCancel(h.ctx)

	ag := agent.NewAgent(h.server.GetProvider())
	ag.SetSystemPrompt(h.server.systemPrompt)
	ag.SetMaxSteps(h.server.maxSteps)

	// 注册工具
	for _, toolFactory := range h.server.toolFactories {
		tool := toolFactory()
		if tool != nil {
			ag.AddTool(tool)
		}
	}

	// 恢复 memory
	if len(sess.Messages) > 0 {
		ag.SetMemory(sess.Messages)
	}

	runner := &SessionRunner{
		sess:   sess,
		ag:     ag,
		ctx:    ctx,
		cancel: cancel,
	}

	// 恢复待回答提问：页面刷新或进程重启后仍可继续回答
	if sess.HasPendingQuestion() {
		runner.restorePendingQuestion()
		// 重新装配超时计时器（仅当配了超时时间）
		if pq := runner.getPendingQuestion(); pq != nil && !pq.expiresAt.IsZero() {
			h.scheduleQuestionTimeout(runner, pq)
		}
	}

	return runner
}

// scheduleQuestionTimeout 为待回答提问装配超时计时器（到点自动跳过并继续执行）
func (h *ConnectionHandler) scheduleQuestionTimeout(runner *SessionRunner, pq *pendingQuestion) {
	if pq == nil || pq.expiresAt.IsZero() {
		return
	}
	delay := time.Until(pq.expiresAt)
	if delay < 0 {
		delay = 0
	}
	questionID := pq.id
	pq.timer = time.AfterFunc(delay, func() {
		h.onQuestionTimeout(runner, questionID)
	})
}

// restorePendingQuestion 从会话持久化状态恢复待回答提问
// 已超时的提问会静默作废并回填结果，保证消息序列合法
func (r *SessionRunner) restorePendingQuestion() {
	spq := r.sess.PendingQuestion
	if spq == nil {
		return
	}

	now := time.Now()
	if r.sess.PendingQuestionExpired(now) {
		r.ag.ReplaceToolResult(spq.ToolCallID, tools.FormatTimeoutAnswers(spq.Questions))
		r.sess.SetPendingQuestion(nil)
		return
	}

	// 该提问实际已被回答（持久化快照滞后于内存）：丢弃陈旧状态，不重复让用户作答
	if content, ok := r.ag.ToolResultContent(spq.ToolCallID); ok && !agent.IsAwaitingPlaceholder(content) {
		r.sess.SetPendingQuestion(nil)
		return
	}

	pq := &pendingQuestion{
		id:         spq.ID,
		toolCallID: spq.ToolCallID,
		questions:  spq.Questions,
		createdAt:  now,
	}
	if t, err := time.Parse(time.RFC3339, spq.CreatedAt); err == nil {
		pq.createdAt = t
	}
	if spq.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, spq.ExpiresAt); err == nil {
			pq.expiresAt = t
		}
	}

	r.pendingQMu.Lock()
	r.pendingQ = pq
	r.pendingQMu.Unlock()
}

// getRunner 获取指定 session ID 的 runner（线程安全）
func (h *ConnectionHandler) getRunner(sessionID string) *SessionRunner {
	h.runnersMu.RLock()
	defer h.runnersMu.RUnlock()
	return h.runners[sessionID]
}

// getActiveRunner 获取当前聚焦 session 的 runner
func (h *ConnectionHandler) getActiveRunner() *SessionRunner {
	h.runnersMu.RLock()
	defer h.runnersMu.RUnlock()
	return h.runners[h.activeSessionID]
}

// Run 启动消息循环（阻塞）
func (h *ConnectionHandler) Run() {
	// 启动专用写入 goroutine
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		h.writeLoop()
	}()

	defer func() {
		// 先停掉在途回合，再落盘：
		// 原顺序是「先保存 → 后 cancel/wait」，刷新页面时会把握手到一半的回合
		// 当成最终状态写入，而被 cancel 掉的尾部内容再没有第二次保存机会。
		h.cancelAllRunners()
		h.cancel() // 通知所有 goroutine 停止（heartbeat 等）

		// 第一落：即使后续 wait 卡住、进程被 SIGKILL，已产生的输出也不会丢。
		h.saveAllSessions()

		// 等在途回合退出后再落一次，写入完整尾部（第二次必然比第一次更完整）。
		h.chatWg.Wait() // 防止 send on closed channel
		h.saveAllSessions()

		close(h.outChan) // 关闭写队列，writeLoop 退出
		<-writerDone     // 等待 writeLoop 完成，确保所有排队消息已写入
		h.conn.Close()
		h.server.removeConnection(h)
		// 释放本连接持有的会话写权限，后续落盘不再引用它
		if h.server.writerReg != nil {
			h.server.writerReg.releaseAll(h)
		}
		// 最后的落盘已全部完成，可以通知 Shutdown 继续退出
		close(h.runDone)
	}()

	// 发送连接成功消息
	h.sendConnected()

	// 设置读取超时（通过定期 ping/pong 维持）
	h.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
	h.conn.SetPongHandler(func(string) error {
		h.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		return nil
	})

	// 启动心跳
	go h.heartbeat()

	// 消息读取循环
	for {
		_, rawMsg, err := h.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				log.Printf("WebSocket 读取错误: %v", err)
			}
			return
		}

		var clientMsg ClientMessage
		if err := json.Unmarshal(rawMsg, &clientMsg); err != nil {
			h.sendError("", "消息格式无效，请使用 JSON: "+err.Error())
			continue
		}

		h.handleMessage(clientMsg)
	}
}

// handleMessage 消息路由分发
func (h *ConnectionHandler) handleMessage(msg ClientMessage) {
	switch msg.Type {
	case MsgTypeChat:
		h.handleChat(msg.SessionID, msg.Content)
	case MsgTypeNewSession:
		h.handleNewSession(msg.SessionID)
	case MsgTypeLoadSession:
		h.handleLoadSession(msg.SessionID)
	case MsgTypeListSessions:
		h.handleListSessions()
	case MsgTypeDeleteSession:
		h.handleDeleteSession(msg.SessionID)
	case MsgTypeGetTasks:
		h.handleGetTasks(msg.SessionID)
	case MsgTypeGetStatus:
		h.handleGetStatus()
	case MsgTypeCancel:
		h.handleCancel(msg.SessionID)
	case MsgTypeGetLLMConfig:
		h.handleGetLLMConfig()
	case MsgTypeSetLLMConfig:
		h.handleSetLLMConfig(msg.LLMConfig)
	case MsgTypeGetTelegramConfig:
		h.handleGetTelegramConfig()
	case MsgTypeSetTelegramConfig:
		h.handleSetTelegramConfig(msg.TelegramConfig)
	case MsgTypeStartTelegramBot:
		h.handleStartTelegramBot()
	case MsgTypeStopTelegramBot:
		h.handleStopTelegramBot()
	case MsgTypeAnswerQuestion:
		h.handleAnswerQuestion(msg.SessionID, msg.QuestionID, msg.Answers)
	case MsgTypeGetPendingQuestion:
		h.handleGetPendingQuestion(msg.SessionID)
	case MsgTypeGetMCPConfig:
		h.handleGetMCPConfig()
	case MsgTypeSetMCPConfig:
		h.handleSetMCPConfig(msg.MCPConfig)
	default:
		h.sendError("", "未知消息类型: "+msg.Type)
	}
}

// handleChat 处理对话消息（异步执行）
func (h *ConnectionHandler) handleChat(sessionID string, content string) {
	if content == "" {
		h.sendError(sessionID, "消息内容不能为空")
		return
	}

	// 确定目标 session ID
	if sessionID == "" {
		sessionID = h.activeSessionID
	}

	runner := h.getRunner(sessionID)
	if runner == nil {
		h.sendError(sessionID, "会话不存在: "+sessionID)
		return
	}

	// 写者校验：同一会话同时只允许一个连接写入，
	// 否则两个标签页会各持一份内存副本、互相覆盖。
	if ok, stole, reason := h.server.writerReg.claim(sessionID, h); !ok {
		h.sendError(sessionID, reason)
		return
	} else if stole {
		// 从其他连接手里接管：本连接内存可能落后于磁盘，先对账
		if fresh, why := h.reconcileRunnerWithDisk(runner); !fresh {
			h.sendError(sessionID, why)
			return
		}
	}

	// 若存在待回答提问：用户直接输入的内容即为该提问的自然语言答案
	if pq := runner.getPendingQuestion(); pq != nil {
		h.answerWithText(runner, pq, content)
		return
	}

	// 原子性检查并设置 running 标志，防止同一 session 重复请求
	if !runner.tryStartTurn() {
		h.sendError(sessionID, "该会话正在执行中，请等待完成或取消")
		return
	}

	// 用户消息先入 memory 并立即落盘，再发起模型调用。
	// 原先只有「本轮结束 / 首个工具调用 / 优雅关闭」三个落盘点，模型思考期间
	// 进程若被硬杀（service restart 的 SIGKILL、崩溃、断电），这条刚输入的
	// 消息就只存在于内存里，重启后从页面上消失。
	runner.ag.AppendUserMessage(content)
	h.saveRunnerSession(runner)

	// 异步执行 Agent（userInput 已入 memory，传空避免重复追加）
	h.chatWg.Add(1)
	go func() {
		defer h.chatWg.Done()
		h.execTurn(runner, "", false)
	}()
}

// streamHandler 构建流事件回调，将 Agent 事件转为 WebSocket 消息
func (h *ConnectionHandler) streamHandler(sessionID string) agent.StreamEventHandler {
	return func(event agent.StreamEvent) {
		switch event.Type {
		case agent.EventContent:
			h.sendSessionMessage(sessionID, ServerMessage{Type: MsgTypeContent, Content: event.Content})
		case agent.EventReasoning:
			h.sendSessionMessage(sessionID, ServerMessage{Type: MsgTypeReasoning, Content: event.Content})
		case agent.EventToolCallProgress:
			h.sendSessionMessage(sessionID, ServerMessage{
				Type:             MsgTypeToolCallProgress,
				ToolCallProgress: &ToolCallProgressMsg{Name: event.ToolName, ArgsBytes: event.ArgsBytes},
			})
		case agent.EventToolCallStart:
			// 工具执行前先落盘：工具可能重启本进程（例如 lite-agent service restart），
			// 那之后本轮就不会再有任何代码执行，这里是最后一个能保存的时机。
			// 否则用户最后一条消息与模型已产生的输出会随着进程被 SIGKILL 一起丢失。
			if r := h.getRunner(sessionID); r != nil {
				h.saveRunnerSession(r)
			}
			h.sendSessionMessage(sessionID, ServerMessage{
				Type:     MsgTypeToolCall,
				ToolCall: &ToolCallMsg{Name: event.ToolName, Args: event.ToolArgs},
			})
		case agent.EventToolCallEnd:
			msg := ServerMessage{Type: MsgTypeToolResult, Result: event.ToolResult.Content}
			if event.ToolResult.RichData != nil {
				msg.ToolResultData = event.ToolResult.RichData
			}
			h.sendSessionMessage(sessionID, msg)
			// 任务管理工具执行后，主动推送最新任务列表
			if event.ToolName == "task_create" || event.ToolName == "task_update" || event.ToolName == "task_list" {
				h.pushTasks(sessionID)
			}
		case agent.EventFlush:
			// WebSocket 模式无需清屏
		}
	}
}

// execTurn 执行（或恢复执行）一轮 Agent 对话。
// 调用前必须已通过 tryStartTurn 占用执行权；函数返回时释放。
// resume=true 表示从暂停点继续（memory 中已有 tool_calls 与回填答案）。
func (h *ConnectionHandler) execTurn(runner *SessionRunner, userInput string, resume bool) {
	defer runner.running.Store(false)

	sessionID := runner.sess.ID

	runner.mu.Lock()
	ctx := task.ContextWithSessionID(runner.ctx, sessionID)
	// 注入暂停式提问注册器：需要用户输入时登记提问并中断本轮，回答后 resume
	ctx = tools.SetQuestionPauser(ctx, func(req tools.QuestionRequest) error {
		return h.registerPendingQuestion(runner, req)
	})
	runner.mu.Unlock()

	// 修补历史中缺失的工具结果（取消/中断遗留），避免上游 API 因 tool_calls 未配对而报错
	runner.ag.SanitizeMemory()

	handler := h.streamHandler(sessionID)

	// 跟踪「最后一次 flush 之后已推送给用户、但还没进 memory」的正文。
	// EventFlush 表示该轮回复已写入 memory，此时清空累积；
	// 若中途中断，这段内容仍然能靠 pendingContent 补存，
	// 否则用户在界面上已经看到回复，重启后却消失了。
	var pendingContent strings.Builder
	trackedHandler := func(ev agent.StreamEvent) {
		switch ev.Type {
		case agent.EventContent:
			pendingContent.WriteString(ev.Content)
		case agent.EventFlush:
			pendingContent.Reset()
		}
		handler(ev)
	}

	var (
		response string
		err      error
	)
	if resume {
		response, err = runner.ag.Resume(ctx, trackedHandler)
	} else {
		response, err = runner.ag.RunStream(ctx, userInput, trackedHandler)
	}

	// 等待用户输入：保存暂停状态并通知前端，不发 done
	if errors.Is(err, agent.ErrAwaitingInput) {
		runner.sess.SetMessages(runner.ag.GetMemory())
		if saveErr := h.store.Save(runner.sess); saveErr != nil {
			log.Printf("保存提问暂停状态失败: %v", saveErr)
		}
		h.sendAskQuestion(runner)
		return
	}

	if err != nil {
		// 把尚未入库的部分回复补进 memory，再落盘。
		// 否则「界面上已显示、但 Flush 前被中断」的那段会永久丢失。
		if partial := pendingContent.String(); partial != "" {
			mem := runner.ag.GetMemory()
			mem = append(mem, agent.Message{Role: "assistant", Content: partial})
			runner.ag.SetMemory(mem)
		}
		// 即使本轮失败/被取消/因重启中断，也要把 memory 中已有内容落盘。
		// 否则用户已经看到的消息、已产生的工具调用记录会随进程消失，
		// 表现为「重启后最后一段对话不见了」。
		runner.sess.SetMessages(runner.ag.GetMemory())
		if saveErr := h.store.Save(runner.sess); saveErr != nil {
			log.Printf("中断后保存会话失败: %v", saveErr)
		}
		h.sendSessionMessage(sessionID, ServerMessage{
			Type:  MsgTypeError,
			Error: fmt.Sprintf("Agent 执行失败: %v", err),
		})
		return
	}

	// 自动保存会话
	runner.sess.SetMessages(runner.ag.GetMemory())
	if err := h.store.Save(runner.sess); err != nil {
		log.Printf("保存会话失败: %v", err)
	}

	// 发送完成消息
	info := sessionMetaToInfo(runner.sess.Meta())
	h.sendSessionMessage(sessionID, ServerMessage{
		Type:     MsgTypeDone,
		Response: response,
		Session:  &info,
	})
}

// registerPendingQuestion 登记待回答提问（由 ask_user_question 工具通过 pauser 调用）
func (h *ConnectionHandler) registerPendingQuestion(runner *SessionRunner, req tools.QuestionRequest) error {
	if runner.getPendingQuestion() != nil {
		return fmt.Errorf("当前已有等待回答的提问")
	}

	now := time.Now()
	pq := &pendingQuestion{
		id:         req.ID,
		toolCallID: req.ToolCallID,
		questions:  req.Questions,
		createdAt:  now,
	}

	// 可选超时：到点自动跳过并继续执行，避免会话无限期挂起
	if timeout := h.server.questionTimeoutSetting(); timeout > 0 {
		pq.expiresAt = now.Add(timeout)
	}

	runner.setPendingQuestion(pq)

	// 装配超时计时器（未配置超时时间时不武装）
	h.scheduleQuestionTimeout(runner, pq)
	return nil
}

// sendAskQuestion 将待回答提问推送给前端
func (h *ConnectionHandler) sendAskQuestion(runner *SessionRunner) {
	pq := runner.getPendingQuestion()
	if pq == nil {
		return
	}

	msg := ServerMessage{
		Type:       MsgTypeAskQuestion,
		QuestionID: pq.id,
		Questions:  pq.questions,
		CreatedAt:  pq.createdAt.Format(time.RFC3339),
	}
	if !pq.expiresAt.IsZero() {
		msg.ExpiresAt = pq.expiresAt.Format(time.RFC3339)
	}
	h.sendSessionMessage(runner.sess.ID, msg)
}

// onQuestionTimeout 提问超时：自动跳过并恢复执行
func (h *ConnectionHandler) onQuestionTimeout(runner *SessionRunner, questionID string) {
	pq := runner.getPendingQuestion()
	if pq == nil || pq.id != questionID {
		return
	}

	// 先抢占执行权，避免与正在收尾的轮次并发写 memory
	if !runner.tryStartTurn() {
		// 有轮次正在执行：仅清除提问并回填，不主动恢复（下一轮会带着该结果继续）
		runner.setPendingQuestion(nil)
		runner.ag.ReplaceToolResult(pq.toolCallID, tools.FormatTimeoutAnswers(pq.questions))
		h.sendSessionMessage(runner.sess.ID, ServerMessage{
			Type:       MsgTypeQuestionCleared,
			QuestionID: pq.id,
			Reason:     "expired",
		})
		h.saveRunnerSession(runner)
		return
	}

	runner.setPendingQuestion(nil)
	runner.ag.ReplaceToolResult(pq.toolCallID, tools.FormatTimeoutAnswers(pq.questions))
	h.sendSessionMessage(runner.sess.ID, ServerMessage{
		Type:       MsgTypeQuestionCleared,
		QuestionID: pq.id,
		Reason:     "expired",
	})
	// 立即落盘，避免崩溃后重复恢复已超时的提问
	h.saveRunnerSession(runner)

	h.chatWg.Add(1)
	go func() {
		defer h.chatWg.Done()
		h.execTurn(runner, "", true)
	}()
}

// answerWithText 把用户直接输入的文本作为当前提问的自然语言答案
func (h *ConnectionHandler) answerWithText(runner *SessionRunner, pq *pendingQuestion, text string) {
	if !runner.tryStartTurn() {
		h.sendError(runner.sess.ID, "该会话正在执行中，请稍后重试")
		return
	}

	runner.setPendingQuestion(nil)
	runner.ag.ReplaceToolResult(pq.toolCallID, fmt.Sprintf("用户未选择选项，而是直接回复：%s\n请结合该回复继续执行任务。", text))
	h.sendSessionMessage(runner.sess.ID, ServerMessage{
		Type:       MsgTypeQuestionCleared,
		QuestionID: pq.id,
		Reason:     "answered",
	})
	// 立即落盘，避免崩溃后重复作答
	h.saveRunnerSession(runner)

	h.chatWg.Add(1)
	go func() {
		defer h.chatWg.Done()
		h.execTurn(runner, "", true)
	}()
}

// handleNewSession 创建新会话
func (h *ConnectionHandler) handleNewSession(clientSessionID string) {
	// 保存当前聚焦 session
	if runner := h.getActiveRunner(); runner != nil {
		h.saveRunnerSession(runner)
	}

	// 创建新会话和 runner
	sess := session.NewSession()
	runner := h.createRunner(sess)

	h.runnersMu.Lock()
	h.runners[sess.ID] = runner
	h.activeSessionID = sess.ID
	h.runnersMu.Unlock()

	log.Printf("[handleNewSession] server_id=%s, client_id=%s", sess.ID, clientSessionID)

	// 新会话的写者就是当前连接
	h.server.writerReg.claim(sess.ID, h)

	info := sessionMetaToInfo(sess.Meta())
	h.sendSessionMessage(sess.ID, ServerMessage{
		Type:            MsgTypeSessionInfo,
		Session:         &info,
		ClientSessionID: clientSessionID, // 回传客户端 session ID，用于精确关联
	})
}

// handleLoadSession 加载历史会话
func (h *ConnectionHandler) handleLoadSession(sessionID string) {
	if sessionID == "" {
		h.sendError("", "session_id 不能为空")
		return
	}

	// 写者校验：加载不阻止查看。对方空闲时直接抢占（刷新/切标签页场景），
	// 对方正在生成时本连接以只读方式加载，后续发消息会被拒绝。
	claimOK, stole, claimReason := h.server.writerReg.claim(sessionID, h)
	if !claimOK {
		log.Printf("ℹ️  会话 %s 以只读方式加载：%s", sessionID, claimReason)
	}

	// 保存当前聚焦 session
	if runner := h.getActiveRunner(); runner != nil {
		h.saveRunnerSession(runner)
	}

	// 检查是否已有 runner
	existing := h.getRunner(sessionID)
	if existing != nil {
		// 已有 runner，直接切换焦点
		if stole {
			if fresh, why := h.reconcileRunnerWithDisk(existing); !fresh {
				log.Printf("ℹ️  会话 %s 与磁盘存在分叉：%s", sessionID, why)
			}
		}
		h.runnersMu.Lock()
		h.activeSessionID = sessionID
		h.runnersMu.Unlock()
		h.sendSessionLoaded(existing)
		return
	}

	// 从 store 加载
	loaded, err := h.store.Load(sessionID)
	if err != nil {
		h.sendError(sessionID, fmt.Sprintf("加载会话失败: %v", err))
		return
	}

	runner := h.createRunner(loaded)
	h.runnersMu.Lock()
	h.runners[sessionID] = runner
	h.activeSessionID = sessionID
	h.runnersMu.Unlock()

	h.sendSessionLoaded(runner)
}

// handleListSessions 列出所有会话
func (h *ConnectionHandler) handleListSessions() {
	metas, err := h.store.List()
	if err != nil {
		h.sendError("", fmt.Sprintf("读取会话列表失败: %v", err))
		return
	}

	sessions := make([]SessionInfo, 0, len(metas))
	for _, m := range metas {
		sessions = append(sessions, sessionMetaToInfo(m))
	}

	h.sendMessage(ServerMessage{
		Type:     MsgTypeSessionList,
		Sessions: sessions,
	})
}

// handleDeleteSession 删除会话
func (h *ConnectionHandler) handleDeleteSession(sessionID string) {
	if sessionID == "" {
		h.sendError("", "session_id 不能为空")
		return
	}

	if sessionID == h.activeSessionID {
		h.sendError(sessionID, "不能删除当前正在使用的会话")
		return
	}

	// 写者校验：另一个窗口正在生成时不允许删除
	if ok, _, reason := h.server.writerReg.claim(sessionID, h); !ok {
		h.sendError(sessionID, reason)
		return
	}

	// 如果有对应 runner，先取消并移除
	h.runnersMu.Lock()
	if runner, ok := h.runners[sessionID]; ok {
		runner.cancel()
		// 停止超时计时器，避免已删除会话再收到超时回调
		runner.pendingQMu.Lock()
		if runner.pendingQ != nil {
			runner.pendingQ.stopTimer()
		}
		runner.pendingQ = nil
		runner.pendingQMu.Unlock()
		delete(h.runners, sessionID)
	}
	h.runnersMu.Unlock()

	if err := h.store.Delete(sessionID); err != nil {
		h.sendError(sessionID, fmt.Sprintf("删除会话失败: %v", err))
		return
	}
	h.server.writerReg.release(sessionID, h)

	h.sendSessionMessage(sessionID, ServerMessage{
		Type:   MsgTypeSessionInfo,
		Result: fmt.Sprintf("已删除会话: %s", sessionID),
	})
}

// handleGetTasks 返回指定会话的任务列表
func (h *ConnectionHandler) handleGetTasks(sessionID string) {
	if sessionID == "" {
		sessionID = h.activeSessionID
	}

	taskMgr := h.server.taskMgr
	if taskMgr == nil || taskMgr.Store == nil {
		h.sendSessionMessage(sessionID, ServerMessage{
			Type:  MsgTypeTasks,
			Tasks: []TaskInfo{},
		})
		return
	}

	tasks, err := taskMgr.Store.List(sessionID)
	if err != nil {
		h.sendError(sessionID, fmt.Sprintf("读取任务列表失败: %v", err))
		return
	}

	filtered := filterTasks(tasks)
	h.sendSessionMessage(sessionID, ServerMessage{
		Type:  MsgTypeTasks,
		Tasks: filtered,
	})
}

// handleCancel 取消指定 session 的执行
func (h *ConnectionHandler) handleCancel(sessionID string) {
	if sessionID == "" {
		sessionID = h.activeSessionID
	}

	runner := h.getRunner(sessionID)
	if runner == nil {
		h.sendError(sessionID, "会话不存在: "+sessionID)
		return
	}

	// 写者校验：取消会改写 memory 并落盘
	if ok, stole, reason := h.server.writerReg.claim(sessionID, h); !ok {
		h.sendError(sessionID, reason)
		return
	} else if stole {
		if fresh, why := h.reconcileRunnerWithDisk(runner); !fresh {
			h.sendError(sessionID, why)
			return
		}
	}

	// 存在待回答提问时也算「有任务在执行」，否则用户无法取消挂起的提问
	if !runner.running.Load() && runner.getPendingQuestion() == nil {
		h.sendError(sessionID, "该会话当前没有在执行任务")
		return
	}

	// 若有待回答提问：回填占位结果，保证会话消息序列合法（tool_calls 必须有配对结果）
	if pq := runner.getPendingQuestion(); pq != nil {
		runner.setPendingQuestion(nil)
		runner.ag.ReplaceToolResult(pq.toolCallID, "(用户取消了该提问，未提供回答)")
		h.sendSessionMessage(sessionID, ServerMessage{
			Type:       MsgTypeQuestionCleared,
			QuestionID: pq.id,
			Reason:     "cancelled",
		})
	}

	// 取消当前 context，Agent.RunStream 会通过 ctx 感知取消；
	// 随后重建 context 以便该 session 后续继续使用
	runner.mu.Lock()
	runner.cancel()
	newCtx, newCancel := context.WithCancel(h.ctx)
	runner.ctx = newCtx
	runner.cancel = newCancel
	runner.mu.Unlock()

	h.saveRunnerSession(runner)
}

// handleGetStatus 返回服务状态
func (h *ConnectionHandler) handleGetStatus() {
	uptime := time.Since(h.server.startTime).Round(time.Second).String()
	h.sendMessage(ServerMessage{
		Type: MsgTypeStatus,
		Status: &StatusInfo{
			ActiveConnections: h.server.activeConnectionCount(),
			Uptime:            uptime,
			Version:           "0.1.0",
		},
	})
}

// pushTasks 主动推送指定会话的任务列表
func (h *ConnectionHandler) pushTasks(sessionID string) {
	taskMgr := h.server.taskMgr
	if taskMgr == nil || taskMgr.Store == nil {
		return
	}

	tasks, err := taskMgr.Store.List(sessionID)
	if err != nil {
		return
	}

	filtered := filterTasks(tasks)
	h.sendSessionMessage(sessionID, ServerMessage{
		Type:  MsgTypeTasks,
		Tasks: filtered,
	})
}

// sendConnected 发送连接建立确认
func (h *ConnectionHandler) sendConnected() {
	runner := h.getActiveRunner()
	if runner == nil {
		h.sendMessage(ServerMessage{Type: MsgTypeConnected})
		return
	}
	info := sessionMetaToInfo(runner.sess.Meta())
	msg := ServerMessage{
		Type:    MsgTypeConnected,
		Session: &info,
	}
	// 重连后带上未回答的提问，前端可直接恢复卡片
	if pq := runner.getPendingQuestion(); pq != nil {
		msg.QuestionID = pq.id
		msg.Questions = pq.questions
		msg.CreatedAt = pq.createdAt.Format(time.RFC3339)
		if !pq.expiresAt.IsZero() {
			msg.ExpiresAt = pq.expiresAt.Format(time.RFC3339)
		}
	}
	h.sendSessionMessage(runner.sess.ID, msg)
}

// sendSessionLoaded 发送会话加载完成消息（含完整历史消息）
func (h *ConnectionHandler) sendSessionLoaded(runner *SessionRunner) {
	info := sessionMetaToInfo(runner.sess.Meta())
	sessionID := runner.sess.ID

	// 序列化历史消息
	messages := make([]json.RawMessage, 0, len(runner.sess.Messages))
	for _, msg := range runner.sess.Messages {
		data, err := json.Marshal(msg)
		if err != nil {
			log.Printf("序列化消息失败: %v", err)
			continue
		}
		messages = append(messages, data)
	}

	h.sendSessionMessage(sessionID, ServerMessage{
		Type:     MsgTypeSessionLoaded,
		Session:  &info,
		Messages: messages,
	})

	// 会话中存在未回答的提问（如刷新页面后）：重发卡片以便继续回答
	if pq := runner.getPendingQuestion(); pq != nil {
		h.sendAskQuestion(runner)
	}
}

// sendError 发送错误消息（带 session_id）
func (h *ConnectionHandler) sendError(sessionID string, errMsg string) {
	h.sendSessionMessage(sessionID, ServerMessage{
		Type:  MsgTypeError,
		Error: errMsg,
	})
}

// sendSessionMessage 发送携带 session_id 的消息
func (h *ConnectionHandler) sendSessionMessage(sessionID string, msg ServerMessage) {
	msg.SessionID = sessionID
	h.sendMessage(msg)
}

// sendMessage 将消息推入写队列（非阻塞，不直接写 WebSocket）
// 多个 goroutine 可并发调用而不会相互阻塞
func (h *ConnectionHandler) sendMessage(msg ServerMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("序列化消息失败: %v", err)
		return
	}

	select {
	case h.outChan <- outMsg{msgType: websocket.TextMessage, data: data}:
	case <-h.ctx.Done():
		// 连接正在关闭，丢弃消息
	}
}

// writeLoop 专用写入 goroutine：从 channel 读取消息并写入 WebSocket
// 所有 WebSocket 写操作都通过此 goroutine 序列化，无需互斥锁
func (h *ConnectionHandler) writeLoop() {
	for msg := range h.outChan {
		h.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := h.conn.WriteMessage(msg.msgType, msg.data); err != nil {
			log.Printf("WebSocket 写入失败: %v", err)
			return
		}
	}
}

// reconcileRunnerWithDisk 在抢占会话写权限后调用：把落后的内存副本与磁盘对齐。
//
// 场景：标签页 B 很早加载过会话，之后标签页 A 又写入了新消息。
// 用户回到 B 发消息时会抢到写权限，但 B 的内存还是旧的——如果直接开新 turn，
// 落盘时内容与磁盘分叉，仍会丢掉 A 的消息。
//
// 返回 false 表示两边各自都有新消息、无法安全合并，需要用户刷新页面。
func (h *ConnectionHandler) reconcileRunnerWithDisk(runner *SessionRunner) (bool, string) {
	disk, err := h.store.Load(runner.sess.ID)
	if err != nil {
		return true, "" // 新会话 / 文件不存在：保持内存
	}
	mem := runner.ag.GetMemory()
	if len(mem) >= len(disk.Messages) {
		return true, "" // 内存不落后
	}
	if session.IsStalePrefix(mem, disk.Messages) {
		runner.ag.SetMemory(disk.Messages)
		runner.sess.SetMessages(disk.Messages)
		log.Printf("🔄 会话 %s 已从磁盘重新同步（%d → %d 条消息）",
			runner.sess.ID, len(mem), len(disk.Messages))
		return true, ""
	}
	return false, "该会话已在其他窗口更新，请刷新页面后再发送"
}

// saveRunnerSession 保存指定 runner 的会话
func (h *ConnectionHandler) saveRunnerSession(runner *SessionRunner) {
	// 写者校验：写权限已转移到其他连接（另一个标签页/设备）时，
	// 本连接的整份内存副本已经落后，落盘会抹掉对方刚写入的消息。
	if h.server != nil && h.server.writerReg != nil && !h.server.writerReg.isWriter(runner.sess.ID, h) {
		log.Printf("⚠️  跳过保存会话 %s：写权限已转移到其他连接", runner.sess.ID)
		return
	}
	runner.sess.SetMessages(runner.ag.GetMemory())
	if err := h.store.Save(runner.sess); err != nil {
		log.Printf("保存会话失败: %v", err)
	}
}

// saveAllSessions 保存所有 runner 的会话
func (h *ConnectionHandler) saveAllSessions() {
	h.runnersMu.RLock()
	defer h.runnersMu.RUnlock()
	for _, runner := range h.runners {
		if h.server != nil && h.server.writerReg != nil && !h.server.writerReg.isWriter(runner.sess.ID, h) {
			log.Printf("⚠️  跳过保存会话 %s：写权限已转移到其他连接", runner.sess.ID)
			continue
		}
		runner.sess.SetMessages(runner.ag.GetMemory())
		if err := h.store.Save(runner.sess); err != nil {
			log.Printf("保存会话失败: %v", err)
		}
	}
}

// cancelAllRunners 取消所有 runner 的 context
func (h *ConnectionHandler) cancelAllRunners() {
	h.runnersMu.RLock()
	defer h.runnersMu.RUnlock()
	for _, runner := range h.runners {
		runner.mu.Lock()
		runner.cancel()
		runner.mu.Unlock()
		// 停止超时计时器：提问状态已随会话持久化，新连接会重新装配计时器
		runner.pendingQMu.Lock()
		if runner.pendingQ != nil {
			runner.pendingQ.stopTimer()
		}
		runner.pendingQMu.Unlock()
	}
}

// heartbeat 心跳维护（通过写队列发送 ping）
func (h *ConnectionHandler) heartbeat() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			select {
			case h.outChan <- outMsg{msgType: websocket.PingMessage, data: nil}:
			case <-h.ctx.Done():
				return
			}
		case <-h.ctx.Done():
			return
		}
	}
}

// filterTasks 过滤 _internal metadata 的任务并转换格式
func filterTasks(tasks []task.Task) []TaskInfo {
	var filtered []TaskInfo
	for _, t := range tasks {
		if t.Metadata != nil {
			if _, ok := t.Metadata["_internal"]; ok {
				continue
			}
		}
		filtered = append(filtered, TaskInfo{
			ID:        t.ID,
			Subject:   t.Subject,
			Status:    string(t.Status),
			Owner:     t.Owner,
			BlockedBy: t.BlockedBy,
		})
	}
	if filtered == nil {
		filtered = []TaskInfo{}
	}
	return filtered
}

// sessionMetaToInfo 将 session.Meta 转换为 SessionInfo
func sessionMetaToInfo(m session.Meta) SessionInfo {
	return SessionInfo{
		ID:           m.ID,
		CreatedAt:    m.CreatedAt,
		UpdatedAt:    m.UpdatedAt,
		MessageCount: m.MessageCount,
		Preview:      m.Preview,
	}
}

// handleGetLLMConfig 处理获取 LLM 配置请求
func (h *ConnectionHandler) handleGetLLMConfig() {
	cfg := h.server.GetLLMConfig()
	h.sendMessage(ServerMessage{
		Type:      MsgTypeLLMConfig,
		LLMConfig: &cfg,
	})
}

// handleSetLLMConfig 处理设置 LLM 配置请求
func (h *ConnectionHandler) handleSetLLMConfig(input *LLMConfigInfo) {
	if input == nil {
		h.sendError("", "LLM 配置不能为空")
		return
	}

	cfg := h.server.SetLLMConfig(*input)
	h.sendMessage(ServerMessage{
		Type:      MsgTypeLLMConfig,
		LLMConfig: &cfg,
	})
}

// handleGetTelegramConfig 处理获取 Telegram Bot 配置请求
func (h *ConnectionHandler) handleGetTelegramConfig() {
	cfg := h.server.GetTelegramConfig()
	h.sendMessage(ServerMessage{
		Type:           MsgTypeTelegramConfig,
		TelegramConfig: &cfg,
	})
}

// handleGetMCPConfig 处理获取 MCP 服务器配置请求
func (h *ConnectionHandler) handleGetMCPConfig() {
	cfg := h.server.GetMCPConfig()
	h.sendMessage(ServerMessage{
		Type:      MsgTypeMCPConfig,
		MCPConfig: &cfg,
	})
}

// handleSetMCPConfig 处理保存 MCP 服务器配置请求
func (h *ConnectionHandler) handleSetMCPConfig(input *MCPConfigInfo) {
	if input == nil {
		h.sendError("", "MCP 配置不能为空")
		return
	}

	cfg, err := h.server.SetMCPConfig(*input)
	if err != nil {
		h.sendError("", "保存 MCP 配置失败: "+err.Error())
		return
	}
	h.sendMessage(ServerMessage{
		Type:      MsgTypeMCPConfig,
		MCPConfig: &cfg,
	})
}

// handleAnswerQuestion 处理用户回答提问
func (h *ConnectionHandler) handleAnswerQuestion(sessionID string, questionID string, answers map[string]string) {
	if sessionID == "" {
		sessionID = h.activeSessionID
	}

	if answers == nil || len(answers) == 0 {
		h.sendError(sessionID, "答案不能为空")
		return
	}

	runner := h.getRunner(sessionID)
	if runner == nil {
		h.sendError(sessionID, "会话不存在: "+sessionID)
		return
	}

	// 写者校验：回答提问会恢复执行并写 memory，必须持有写权限
	if ok, stole, reason := h.server.writerReg.claim(sessionID, h); !ok {
		h.sendError(sessionID, reason)
		return
	} else if stole {
		if fresh, why := h.reconcileRunnerWithDisk(runner); !fresh {
			h.sendError(sessionID, why)
			return
		}
	}

	pq := runner.getPendingQuestion()
	if pq == nil {
		h.sendError(sessionID, "当前没有等待回答的提问（可能已被回答、取消或超时）")
		return
	}

	// 应答匹配：防止旧页面/旧卡片把答案提交到新提问
	if questionID != "" && questionID != pq.id {
		h.sendError(sessionID, "该提问已结束或被新提问替换，请刷新页面后重试")
		return
	}

	// 先抢占执行权，避免与残留轮次并发写 memory
	if !runner.tryStartTurn() {
		h.sendError(sessionID, "该会话正在执行中，请稍后重试")
		return
	}

	// 回填真实答案并清除提问状态
	runner.setPendingQuestion(nil)
	runner.ag.ReplaceToolResult(pq.toolCallID, tools.FormatAnswers(pq.questions, answers))
	h.sendSessionMessage(sessionID, ServerMessage{
		Type:       MsgTypeQuestionCleared,
		QuestionID: pq.id,
		Reason:     "answered",
	})

	// 立即落盘：避免在恢复执行前进程崩溃/重启时，旧提问被当成未回答重新恢复
	h.saveRunnerSession(runner)

	// 异步从暂停点继续执行
	h.chatWg.Add(1)
	go func() {
		defer h.chatWg.Done()
		h.execTurn(runner, "", true)
	}()
}

// handleGetPendingQuestion 返回当前 session 是否存在待回答提问（用于页面刷新/重连后恢复）
func (h *ConnectionHandler) handleGetPendingQuestion(sessionID string) {
	if sessionID == "" {
		sessionID = h.activeSessionID
	}

	runner := h.getRunner(sessionID)
	if runner == nil {
		h.sendError(sessionID, "会话不存在: "+sessionID)
		return
	}

	if pq := runner.getPendingQuestion(); pq != nil {
		h.sendAskQuestion(runner)
		return
	}

	// 内存中无，但会话里可能残留（如进程重启前的提问）
	h.sendSessionMessage(sessionID, ServerMessage{Type: MsgTypeQuestionCleared, Reason: "none"})
}

// handleSetTelegramConfig 处理设置 Telegram Bot Token
func (h *ConnectionHandler) handleSetTelegramConfig(input *TelegramConfigInfo) {
	if input == nil || input.Token == "" {
		h.sendError("", "Telegram Bot Token 不能为空")
		return
	}

	// 如果 Token 包含脱敏标记，保留旧 Token
	if !containsMasked(input.Token) {
		h.server.SetTelegramConfig(input.Token)
	}

	// 返回当前配置
	cfg := h.server.GetTelegramConfig()
	h.sendMessage(ServerMessage{
		Type:           MsgTypeTelegramConfig,
		TelegramConfig: &cfg,
	})
}

// handleStartTelegramBot 处理启动 Telegram Bot
func (h *ConnectionHandler) handleStartTelegramBot() {
	if err := h.server.StartTelegramBot(); err != nil {
		h.sendError("", err.Error())
		return
	}

	cfg := h.server.GetTelegramConfig()
	h.sendMessage(ServerMessage{
		Type:           MsgTypeTelegramConfig,
		TelegramConfig: &cfg,
	})
}

// handleStopTelegramBot 处理停止 Telegram Bot
func (h *ConnectionHandler) handleStopTelegramBot() {
	h.server.StopTelegramBot(true)

	cfg := h.server.GetTelegramConfig()
	h.sendMessage(ServerMessage{
		Type:           MsgTypeTelegramConfig,
		TelegramConfig: &cfg,
	})
}
