package bot

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"lite-agent/agent"
	"lite-agent/internal/strutil"
	"lite-agent/session"
	"lite-agent/tools"
	agentpkg "lite-agent/tools/agent"
	taskpkg "lite-agent/tools/task"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// ToolFactory 工具工厂函数类型（与 server 包保持一致）
type ToolFactory func() agent.Tool

// Config Telegram Bot 配置
type Config struct {
	Token        string                 // Bot Token
	SystemPrompt string                 // 系统提示词
	MaxSteps     int                    // 最大执行步数，0 表示不限制
	Registry     *agentpkg.ToolRegistry // 工具注册表（用于子 Agent 工具）
	ProviderCfg  agent.LLMProvider      // LLM Provider
}

// Bot Telegram Bot 结构体
type Bot struct {
	cfg      Config
	api      *tgbotapi.BotAPI
	store    *session.Store
	registry *agentpkg.ToolRegistry

	// 每个 chat 一个 session runner
	runners   map[int64]*chatRunner
	runnersMu sync.RWMutex
}

// pendingQuestion 等待用户回答的问题状态
type pendingQuestion struct {
	questions     []tools.Question
	answers       map[string]string // 已收集的答案
	currentIdx    int               // 当前问题索引
	multiSelected []string          // 多选已选中的选项
	waitingOther  bool              // 是否等待"其他"文字输入
	msgID         int               // 发送的问题消息 ID（用于更新）
	done          chan struct{}     // 所有问题回答完毕后关闭
}

// chatRunner 单个聊天会话的运行状态
type chatRunner struct {
	sess    *session.Session
	ag      *agent.Agent
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	running bool // 是否正在执行

	// 等待用户回答问题的状态（nil 表示当前没有待回答的问题）
	pending *pendingQuestion
}

// toolInfo 工具调用信息（用于流式显示）
type toolInfo struct {
	name string
	args map[string]interface{}
}

// New 创建 Telegram Bot 实例
func New(cfg Config) (*Bot, error) {
	api, err := tgbotapi.NewBotAPI(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("创建 Telegram Bot API 失败: %w", err)
	}

	api.Debug = false // 设为 true 可查看详细日志

	log.Printf("🤖 Telegram Bot 已授权，用户名: @%s", api.Self.UserName)

	// 初始化会话存储
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = "."
	}
	store, err := session.NewStore(filepath.Join(homeDir, ".lite-agent", "telegram_sessions"))
	if err != nil {
		return nil, fmt.Errorf("初始化会话存储失败: %w", err)
	}

	return &Bot{
		cfg:      cfg,
		api:      api,
		store:    store,
		registry: cfg.Registry,
		runners:  make(map[int64]*chatRunner),
	}, nil
}

// Start 启动 Bot（长轮询模式，阻塞），自动注册 SIGINT/SIGTERM 信号处理。
// 如果 Bot 运行在已有信号管理的进程中（如 server 模式），请使用 StartWithoutSignal。
func (b *Bot) Start() error {
	return b.start(true)
}

// StartWithoutSignal 启动 Bot（长轮询模式，阻塞），不注册信号处理。
// 适用于上层（如 server）已统一管理信号处理的场景。
func (b *Bot) StartWithoutSignal() error {
	return b.start(false)
}

func (b *Bot) start(withSignalHandler bool) error {
	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := b.api.GetUpdatesChan(u)

	log.Println("🚀 Telegram Bot 已启动，等待消息...")

	processUpdate := func(update tgbotapi.Update) {
		if update.CallbackQuery != nil {
			go b.handleCallbackQuery(update.CallbackQuery)
			return
		}
		if update.Message == nil {
			return
		}
		go b.handleMessage(update.Message)
	}

	if withSignalHandler {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

		for {
			select {
			case update := <-updates:
				processUpdate(update)

			case <-sigChan:
				log.Println("🛑 收到退出信号，正在关闭 Telegram Bot...")
				b.saveAllSessions()
				b.api.StopReceivingUpdates()
				return nil
			}
		}
	}

	// 无信号处理模式
	for update := range updates {
		processUpdate(update)
	}

	return nil
}

// handleMessage 处理接收到的消息
func (b *Bot) handleMessage(msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	userName := msg.Chat.UserName
	if userName == "" {
		userName = msg.Chat.FirstName
	}
	text := msg.Text

	if text == "" {
		return
	}

	log.Printf("📩 [%s] (chat=%d): %s", userName, chatID, text)

	// 处理命令
	if strings.HasPrefix(text, "/") {
		b.handleCommand(chatID, text)
		return
	}

	// 检查是否有待回答的问题（等待文字输入的"其他"）
	b.runnersMu.RLock()
	runner, hasRunner := b.runners[chatID]
	b.runnersMu.RUnlock()

	if hasRunner {
		runner.mu.Lock()
		pq := runner.pending
		runner.mu.Unlock()

		if pq != nil && pq.waitingOther {
			b.handleOtherInput(chatID, runner, text)
			return
		}
	}

	// 正常对话
	b.handleChat(chatID, text)
}

// ============================================================================
// ask_user_question Telegram 实现
// ============================================================================

// Callback data 前缀常量
const (
	cbPrefixSelect = "aq:sel:"  // 选择某个选项（单选/多选）
	cbPrefixDone   = "aq:done"  // 多选完成
	cbPrefixOther  = "aq:other" // 选择"其他"
)

// makeTelegramQuestionHandler 创建一个 Telegram 专属的 QuestionHandler
// 通过 InlineKeyboard 向用户展示选项，阻塞直到所有问题都被回答
func (b *Bot) makeTelegramQuestionHandler(chatID int64, runner *chatRunner) tools.QuestionHandler {
	return func(ctx context.Context, questions []tools.Question) (map[string]string, error) {
		answers := make(map[string]string)
		done := make(chan struct{})

		pq := &pendingQuestion{
			questions: questions,
			answers:   answers,
			done:      done,
		}

		// 注册到 runner
		runner.mu.Lock()
		runner.pending = pq
		runner.mu.Unlock()

		// 发送第一个问题
		b.sendQuestion(chatID, pq)

		// 阻塞等待所有问题回答完毕（或 runner ctx 被取消）
		runner.mu.Lock()
		runCtx := runner.ctx
		runner.mu.Unlock()

		select {
		case <-done:
		case <-runCtx.Done():
			runner.mu.Lock()
			runner.pending = nil
			runner.mu.Unlock()
			return nil, runCtx.Err()
		case <-ctx.Done():
			runner.mu.Lock()
			runner.pending = nil
			runner.mu.Unlock()
			return nil, ctx.Err()
		}

		// 清除 pending 状态
		runner.mu.Lock()
		runner.pending = nil
		runner.mu.Unlock()

		return answers, nil
	}
}

// sendQuestion 发送当前问题的 InlineKeyboard 消息
func (b *Bot) sendQuestion(chatID int64, pq *pendingQuestion) {
	if pq.currentIdx >= len(pq.questions) {
		return
	}
	q := pq.questions[pq.currentIdx]

	// 构建消息文本
	var sb strings.Builder
	total := len(pq.questions)
	if total > 1 {
		fmt.Fprintf(&sb, "❓ *问题 %d/%d* — %s\n\n", pq.currentIdx+1, total, escapeMarkdownV2(q.Header))
	} else {
		fmt.Fprintf(&sb, "❓ *%s*\n\n", escapeMarkdownV2(q.Header))
	}
	sb.WriteString(escapeMarkdownV2(q.Question))

	if q.MultiSelect {
		sb.WriteString("\n\n_\\(可多选，选完后点「✅ 完成」\\)_")
		// 显示已选中的选项
		if len(pq.multiSelected) > 0 {
			sb.WriteString("\n已选: ")
			for i, s := range pq.multiSelected {
				if i > 0 {
					sb.WriteString(", ")
				}
				sb.WriteString(escapeMarkdownV2(s))
			}
		}
	}

	// 构建 InlineKeyboard
	var rows [][]tgbotapi.InlineKeyboardButton
	for i, opt := range q.Options {
		label := opt.Label
		// 多选时，已选中的选项加勾
		if q.MultiSelect {
			for _, sel := range pq.multiSelected {
				if sel == label {
					label = "✓ " + label
					break
				}
			}
		}
		btn := tgbotapi.NewInlineKeyboardButtonData(
			label,
			fmt.Sprintf("%s%d:%d", cbPrefixSelect, pq.currentIdx, i),
		)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}

	// "其他"按钮
	otherBtn := tgbotapi.NewInlineKeyboardButtonData("✏️ 其他...", cbPrefixOther)
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(otherBtn))

	// 多选时加"完成"按钮
	if q.MultiSelect {
		doneBtn := tgbotapi.NewInlineKeyboardButtonData("✅ 完成", cbPrefixDone)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(doneBtn))
	}

	keyboard := tgbotapi.NewInlineKeyboardMarkup(rows...)

	msg := tgbotapi.NewMessage(chatID, sb.String())
	msg.ParseMode = tgbotapi.ModeMarkdownV2
	msg.ReplyMarkup = keyboard

	sent, err := b.api.Send(msg)
	if err != nil {
		log.Printf("发送问题消息失败 (chat=%d): %v", chatID, err)
		// 回退到纯文本
		fallback := tgbotapi.NewMessage(chatID, fmt.Sprintf("❓ %s\n\n%s", q.Header, q.Question))
		fallback.ReplyMarkup = keyboard
		if sent2, err2 := b.api.Send(fallback); err2 == nil {
			pq.msgID = sent2.MessageID
		}
		return
	}
	pq.msgID = sent.MessageID
}

// handleCallbackQuery 处理按钮点击回调
func (b *Bot) handleCallbackQuery(cq *tgbotapi.CallbackQuery) {
	chatID := cq.Message.Chat.ID
	data := cq.Data

	// 先应答回调（消除按钮加载动画）
	callback := tgbotapi.NewCallback(cq.ID, "")
	b.api.Request(callback) //nolint:errcheck

	b.runnersMu.RLock()
	runner, exists := b.runners[chatID]
	b.runnersMu.RUnlock()

	if !exists {
		return
	}

	runner.mu.Lock()
	pq := runner.pending
	runner.mu.Unlock()

	if pq == nil {
		return
	}

	switch {
	case data == cbPrefixOther:
		// 等待用户文字输入
		runner.mu.Lock()
		pq.waitingOther = true
		runner.mu.Unlock()
		b.sendText(chatID, "✏️ 请输入你的自定义答案：")

	case data == cbPrefixDone:
		// 多选完成
		q := pq.questions[pq.currentIdx]
		answer := strings.Join(pq.multiSelected, ", ")
		if answer == "" {
			answer = "(未选择)"
		}
		pq.answers[q.Question] = answer
		pq.multiSelected = nil
		b.removeKeyboard(chatID, pq.msgID, fmt.Sprintf("✅ 已选：%s", answer))
		b.advanceQuestion(chatID, pq)

	case strings.HasPrefix(data, cbPrefixSelect):
		// 解析 "aq:sel:<questionIdx>:<optionIdx>"
		rest := strings.TrimPrefix(data, cbPrefixSelect)
		var qIdx, oIdx int
		fmt.Sscanf(rest, "%d:%d", &qIdx, &oIdx)

		if qIdx != pq.currentIdx || oIdx >= len(pq.questions[qIdx].Options) {
			return
		}

		q := pq.questions[qIdx]
		chosen := q.Options[oIdx].Label

		if q.MultiSelect {
			// 切换选中状态
			found := false
			newSelected := pq.multiSelected[:0]
			for _, s := range pq.multiSelected {
				if s == chosen {
					found = true
					continue
				}
				newSelected = append(newSelected, s)
			}
			if !found {
				newSelected = append(newSelected, chosen)
			}
			pq.multiSelected = newSelected
			// 更新消息，刷新勾选状态
			b.updateQuestion(chatID, pq)
		} else {
			// 单选：直接记录答案，前进到下一题
			pq.answers[q.Question] = chosen
			b.removeKeyboard(chatID, pq.msgID, fmt.Sprintf("✅ 已选：%s", chosen))
			b.advanceQuestion(chatID, pq)
		}
	}
}

// handleOtherInput 处理"其他"文字输入
func (b *Bot) handleOtherInput(chatID int64, runner *chatRunner, text string) {
	runner.mu.Lock()
	pq := runner.pending
	runner.mu.Unlock()

	if pq == nil {
		return
	}

	q := pq.questions[pq.currentIdx]
	runner.mu.Lock()
	pq.waitingOther = false
	runner.mu.Unlock()

	if q.MultiSelect {
		// 多选模式：追加到已选中
		pq.multiSelected = append(pq.multiSelected, text)
		b.sendText(chatID, fmt.Sprintf("✅ 已添加「%s」，继续选择或点「✅ 完成」", text))
		b.updateQuestion(chatID, pq)
	} else {
		// 单选模式：直接记录
		pq.answers[q.Question] = text
		b.removeKeyboard(chatID, pq.msgID, fmt.Sprintf("✅ 已输入：%s", text))
		b.advanceQuestion(chatID, pq)
	}
}

// advanceQuestion 前进到下一个问题，或者完成所有问题
func (b *Bot) advanceQuestion(chatID int64, pq *pendingQuestion) {
	pq.currentIdx++
	if pq.currentIdx >= len(pq.questions) {
		// 所有问题已回答
		close(pq.done)
		return
	}
	// 发送下一个问题
	b.sendQuestion(chatID, pq)
}

// updateQuestion 更新已发送的问题消息（刷新多选勾选状态）
func (b *Bot) updateQuestion(chatID int64, pq *pendingQuestion) {
	if pq.msgID == 0 {
		return
	}
	q := pq.questions[pq.currentIdx]

	var sb strings.Builder
	total := len(pq.questions)
	if total > 1 {
		fmt.Fprintf(&sb, "❓ *问题 %d/%d* — %s\n\n", pq.currentIdx+1, total, escapeMarkdownV2(q.Header))
	} else {
		fmt.Fprintf(&sb, "❓ *%s*\n\n", escapeMarkdownV2(q.Header))
	}
	sb.WriteString(escapeMarkdownV2(q.Question))
	sb.WriteString("\n\n_\\(可多选，选完后点「✅ 完成」\\)_")
	if len(pq.multiSelected) > 0 {
		sb.WriteString("\n已选: ")
		for i, s := range pq.multiSelected {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeMarkdownV2(s))
		}
	}

	var rows [][]tgbotapi.InlineKeyboardButton
	for i, opt := range q.Options {
		label := opt.Label
		for _, sel := range pq.multiSelected {
			if sel == label {
				label = "✓ " + label
				break
			}
		}
		btn := tgbotapi.NewInlineKeyboardButtonData(
			label,
			fmt.Sprintf("%s%d:%d", cbPrefixSelect, pq.currentIdx, i),
		)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}
	otherBtn := tgbotapi.NewInlineKeyboardButtonData("✏️ 其他...", cbPrefixOther)
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(otherBtn))
	doneBtn := tgbotapi.NewInlineKeyboardButtonData("✅ 完成", cbPrefixDone)
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(doneBtn))

	keyboard := tgbotapi.NewInlineKeyboardMarkup(rows...)
	edit := tgbotapi.NewEditMessageTextAndMarkup(chatID, pq.msgID, sb.String(), keyboard)
	edit.ParseMode = tgbotapi.ModeMarkdownV2
	if _, err := b.api.Send(edit); err != nil {
		if !strings.Contains(err.Error(), "message is not modified") {
			log.Printf("更新问题消息失败 (chat=%d): %v", chatID, err)
		}
	}
}

// removeKeyboard 移除消息的 InlineKeyboard 并更新文本
func (b *Bot) removeKeyboard(chatID int64, msgID int, confirmText string) {
	if msgID == 0 {
		return
	}
	emptyKeyboard := tgbotapi.InlineKeyboardMarkup{
		InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{},
	}
	edit := tgbotapi.NewEditMessageReplyMarkup(chatID, msgID, emptyKeyboard)
	if _, err := b.api.Send(edit); err != nil {
		if !strings.Contains(err.Error(), "message is not modified") {
			log.Printf("移除键盘失败 (chat=%d): %v", chatID, err)
		}
	}
	if confirmText != "" {
		b.sendText(chatID, confirmText)
	}
}

// handleCommand 处理 Telegram 命令
func (b *Bot) handleCommand(chatID int64, text string) {
	parts := strings.Fields(text)
	cmd := strings.ToLower(parts[0])

	switch cmd {
	case "/start":
		b.sendText(chatID, fmt.Sprintf("👋 你好！我是 %s。\n\n", agent.DisplayName())+
			"你可以直接向我提问或让我执行任务。\n\n"+
			"支持的命令：\n"+
			"/new - 开始新会话\n"+
			"/sessions - 查看历史会话\n"+
			"/load <id> - 加载历史会话\n"+
			"/cancel - 取消当前执行\n"+
			"/status - 查看状态")

	case "/new":
		b.createNewSession(chatID)

	case "/sessions":
		b.listSessions(chatID)

	case "/load":
		if len(parts) < 2 {
			b.sendText(chatID, "用法: /load <session-id>")
			return
		}
		b.loadSession(chatID, parts[1])

	case "/cancel":
		b.cancelChat(chatID)

	case "/status":
		b.showStatus(chatID)

	default:
		b.sendText(chatID, "未知命令。支持: /new, /sessions, /load, /cancel, /status")
	}
}

// handleChat 处理普通对话
func (b *Bot) handleChat(chatID int64, text string) {
	runner := b.getOrCreateRunner(chatID)
	if runner == nil {
		b.sendText(chatID, "❌ 初始化会话失败")
		return
	}

	// 检查是否正在执行
	runner.mu.Lock()
	if runner.running {
		runner.mu.Unlock()
		b.sendText(chatID, "⏳ 当前会话正在执行中，请等待完成或使用 /cancel 取消")
		return
	}
	runner.running = true

	// 每次执行使用新的 context，注入 QuestionHandler
	runner.ctx, runner.cancel = context.WithCancel(context.Background())
	ctx := tools.SetQuestionHandler(runner.ctx, b.makeTelegramQuestionHandler(chatID, runner))
	// 按 chat 隔离 shell 后台任务与任务列表（多用户时互不可见）
	ctx = taskpkg.ContextWithSessionID(ctx, fmt.Sprintf("telegram:%d", chatID))
	runner.mu.Unlock()

	defer func() {
		runner.mu.Lock()
		runner.running = false
		runner.mu.Unlock()
	}()

	// 发送"正在思考"消息（稍后会被编辑为实际响应）
	// Bug 修复 #2: 检查发送结果，避免 nil
	thinkingMsg, err := b.api.Send(tgbotapi.NewMessage(chatID, "🤔 思考中..."))
	if err != nil || thinkingMsg.MessageID == 0 {
		log.Printf("发送「思考中」消息失败 (chat=%d): %v", chatID, err)
		b.sendText(chatID, "❌ 服务暂时不可用，请稍后重试")
		return
	}

	// 累积内容
	var contentBuilder strings.Builder
	var reasoningBuilder strings.Builder
	var lastEditTime time.Time
	editInterval := 800 * time.Millisecond // 编辑间隔（429 时动态延长）

	// 工具调用后需要创建新的"思考中"消息
	var needNewBubble bool

	// 工具调用信息
	var pendingToolCalls []toolInfo

	// 启动新的 thinking bubble：发送新消息并重置累积器
	startNewBubble := func() {
		newMsg, err := b.api.Send(tgbotapi.NewMessage(chatID, "🤔 ..."))
		if err != nil || newMsg.MessageID == 0 {
			log.Printf("创建新气泡失败 (chat=%d): %v", chatID, err)
			return
		}
		thinkingMsg = newMsg
		contentBuilder.Reset()
		reasoningBuilder.Reset()
		lastEditTime = time.Time{} // 重置限频计时，让新消息立即显示
		needNewBubble = false
	}

	// editOrThrottle 限频编辑消息，遇到 429 自动退避
	editOrThrottle := func(final bool) {
		now := time.Now()
		if !final && now.Sub(lastEditTime) < editInterval {
			return
		}
		lastEditTime = now

		// 流式过程用纯文本（MarkdownV2 在内容未收完时代码块/转义容易出错）
		rawText := buildDisplayTextPlain(contentBuilder.String(), reasoningBuilder.String(), pendingToolCalls)
		if rawText == "" {
			return
		}

		// 按 rune 截断，避免破坏 UTF-8 多字节字符（UTF-8 安全）
		text := strutil.TruncateRunes(rawText, 4000, "\n\n...（内容过长已截断）")

		edit := tgbotapi.NewEditMessageText(chatID, thinkingMsg.MessageID, text)
		// 不设置 ParseMode，使用纯文本，避免流式未完成时 MarkdownV2 解析失败
		if _, err := b.api.Send(edit); err != nil {
			errStr := err.Error()
			switch {
			case strings.Contains(errStr, "message is not modified"):
				// 内容未变，忽略
			case strings.Contains(errStr, "message to edit not found"):
				// 消息已消失，忽略
			case strings.Contains(errStr, "Too Many Requests"):
				// 解析 retry_after，动态退避：下次至少等 retry_after 秒
				retryAfter := parseTelegramRetryAfter(errStr)
				backoff := time.Duration(retryAfter+1) * time.Second
				if backoff > editInterval {
					editInterval = backoff
					log.Printf("触发 429，流式编辑退避至 %.0fs (chat=%d)", backoff.Seconds(), chatID)
				}
				// 把 lastEditTime 推迟，让 backoff 后才能再次编辑
				lastEditTime = now.Add(backoff - editInterval)
			default:
				log.Printf("编辑消息失败 (chat=%d): %v", chatID, err)
			}
		} else {
			// 成功后逐步恢复正常间隔
			if editInterval > 800*time.Millisecond {
				editInterval = editInterval * 3 / 4
				if editInterval < 800*time.Millisecond {
					editInterval = 800 * time.Millisecond
				}
			}
		}
	}

	// 运行 Agent（流式）
	response, err := runner.ag.RunStream(ctx, text, func(event agent.StreamEvent) {
		switch event.Type {
		case agent.EventContent:
			if needNewBubble {
				startNewBubble()
			}
			contentBuilder.WriteString(event.Content)
			editOrThrottle(false)

		case agent.EventReasoning:
			if needNewBubble {
				startNewBubble()
			}
			reasoningBuilder.WriteString(event.Content)
			editOrThrottle(false)

		case agent.EventToolCallStart:
			// 工具执行前先落盘：工具可能重启本进程，之后本轮不会再有机会保存
			b.saveRunnerSession(chatID)
			// 先强制刷新流式内容到「思考中」消息，确保在工具消息之前到达
			editOrThrottle(true)

			pendingToolCalls = append(pendingToolCalls, toolInfo{
				name: event.ToolName,
				args: event.ToolArgs,
			})
			// 工具调用开始，发送单独消息
			toolName := escapeMarkdownV2(event.ToolName)
			toolText := fmt.Sprintf("🔧 调用工具: *%s*", toolName)
			if event.ToolName == "shell" {
				if intent, ok := event.ToolArgs["intent"]; ok {
					toolText += fmt.Sprintf("\n   意图: %s", escapeMarkdownV2(fmt.Sprintf("%v", intent)))
				}
				if cmd, ok := event.ToolArgs["command"]; ok {
					cmdStr := fmt.Sprintf("%v", cmd)
					toolText += fmt.Sprintf("\n   命令: `%s`", escapeMarkdownV2(cmdStr))
				}
			}
			b.sendMarkdown(chatID, toolText)

		case agent.EventToolCallEnd:
			// Bug 修复 #6: 从 pending 中正确移除（倒序遍历，匹配最后一个同名工具）
			for i := len(pendingToolCalls) - 1; i >= 0; i-- {
				if pendingToolCalls[i].name == event.ToolName {
					pendingToolCalls = append(pendingToolCalls[:i], pendingToolCalls[i+1:]...)
					break
				}
			}
			if event.ToolResult != nil {
				if event.ToolResult.IsError {
					b.sendText(chatID, fmt.Sprintf("❌ 错误: %s", event.ToolResult.Content))
				} else {
					// 工具结果太长则截断（UTF-8 安全）
					result := strutil.TruncateRunes(event.ToolResult.Content, 500, "...")
					b.sendText(chatID, fmt.Sprintf("✅ 完成: %s", result))
				}
			}
			// 工具调用后，下一轮 LLM 输出应该从新消息开始（而非继续编辑旧消息）
			needNewBubble = true

		case agent.EventFlush:
			// 刷新当前内容
			editOrThrottle(true)
		}
	})

	if err != nil {
		if ctx.Err() == context.Canceled {
			b.sendText(chatID, "⏹ 已取消")
		} else {
			b.sendText(chatID, fmt.Sprintf("❌ Agent 执行失败: %v", err))
		}
		// 删除"思考中"消息
		b.api.Send(tgbotapi.NewDeleteMessage(chatID, thinkingMsg.MessageID))
		return
	}

	// Bug 修复 #4: 使用流式累积的内容构建最终响应（保留推理过程）
	finalText := buildDisplayText(contentBuilder.String(), reasoningBuilder.String(), nil)
	// 如果流式过程中没有任何内容积累，回退到 RunStream 的返回值
	if finalText == "" {
		finalText = escapeMarkdownV2(response)
	}
	if finalText == "" {
		finalText = "（无内容）"
	}

	// 长消息分段发送
	if utf8.RuneCountInString(finalText) > 4000 {
		// 删除"思考中"消息
		b.api.Send(tgbotapi.NewDeleteMessage(chatID, thinkingMsg.MessageID))
		// 分段发送
		for _, chunk := range splitMessage(finalText, 4000) {
			b.sendMarkdown(chatID, chunk)
		}
	} else {
		edit := tgbotapi.NewEditMessageText(chatID, thinkingMsg.MessageID, finalText)
		edit.ParseMode = tgbotapi.ModeMarkdownV2
		if _, err := b.api.Send(edit); err != nil {
			// 编辑失败（可能消息已被删除），直接发送
			b.sendMarkdown(chatID, finalText)
		}
	}

	// 保存会话
	b.saveRunnerSession(chatID)
}

// getOrCreateRunner 获取或创建指定 chat 的 runner
func (b *Bot) getOrCreateRunner(chatID int64) *chatRunner {
	b.runnersMu.RLock()
	runner, exists := b.runners[chatID]
	b.runnersMu.RUnlock()

	if exists {
		// 重建 context（每次对话使用新 context）
		runner.mu.Lock()
		runner.ctx, runner.cancel = context.WithCancel(context.Background())
		runner.mu.Unlock()
		return runner
	}

	// 创建新会话
	return b.createRunner(chatID, session.NewSession())
}

// createNewSession 创建新会话
func (b *Bot) createNewSession(chatID int64) {
	// 保存旧会话
	b.saveRunnerSession(chatID)

	// 创建新会话
	b.createRunner(chatID, session.NewSession())
	b.sendText(chatID, "✨ 已创建新会话")
}

// createRunner 创建 runner 并注册
func (b *Bot) createRunner(chatID int64, sess *session.Session) *chatRunner {
	ctx, cancel := context.WithCancel(context.Background())

	ag := agent.NewAgent(b.cfg.ProviderCfg)
	ag.SetSystemPrompt(b.cfg.SystemPrompt)
	ag.SetMaxSteps(b.cfg.MaxSteps)

	// 注册工具（与 main.go 保持一致）
	ag.AddTool(tools.NewCalculatorTool())
	ag.AddTool(tools.NewSystemInfoTool())
	ag.AddTool(tools.NewShellToolUnsafe())
	ag.AddTool(tools.NewShellJobTool())
	ag.AddTool(tools.NewFileEditTool())
	ag.AddTool(tools.NewFileWriteTool())
	ag.AddTool(tools.NewFileDiffTool())
	ag.AddTool(tools.NewFileReadTool())
	ag.AddTool(tools.NewCodeProbeTool())
	ag.AddTool(tools.NewCodeStatsTool())
	ag.AddTool(tools.NewLSPTool())
	ag.AddTool(tools.NewTaskCreateTool())
	ag.AddTool(tools.NewTaskUpdateTool())
	ag.AddTool(tools.NewTaskListTool())
	ag.AddTool(tools.NewTaskGetTool())
	// AskUserQuestion 用户提问工具
	ag.AddTool(tools.NewAskUserQuestionTool())
	// Grep 代码搜索工具
	ag.AddTool(tools.NewGrepTool())
	// Glob 文件名匹配工具
	ag.AddTool(tools.NewGlobTool())
	// WebFetch 网页抓取工具
	ag.AddTool(tools.NewWebFetchTool(b.cfg.ProviderCfg))
	// WebSearch 网页搜索工具
	ag.AddTool(tools.NewWebSearchTool())
	// 子 Agent 工具（使用传入的 registry）
	if b.registry != nil {
		ag.AddTool(tools.NewAgentTool(b.registry, b.cfg.ProviderCfg))
	}
	// Skill 技能工具
	homeDir, _ := os.UserHomeDir()
	workDir, _ := os.Getwd()
	ag.AddTool(tools.NewSkillTool(homeDir, workDir, b.registry, b.cfg.ProviderCfg))
	// MCP 工具
	if mgr := tools.GetMCPManager(); mgr != nil && mgr.HasServers() {
		ag.AddTool(tools.NewMCPTool(mgr))
	}

	// 恢复 memory
	if len(sess.Messages) > 0 {
		ag.SetMemory(sess.Messages)
	}

	runner := &chatRunner{
		sess:   sess,
		ag:     ag,
		ctx:    ctx,
		cancel: cancel,
	}

	b.runnersMu.Lock()
	b.runners[chatID] = runner
	b.runnersMu.Unlock()

	return runner
}

// listSessions 列出历史会话
func (b *Bot) listSessions(chatID int64) {
	metas, err := b.store.List()
	if err != nil {
		b.sendText(chatID, fmt.Sprintf("❌ 读取会话列表失败: %v", err))
		return
	}

	if len(metas) == 0 {
		b.sendText(chatID, "暂无历史会话")
		return
	}

	var sb strings.Builder
	sb.WriteString("📋 *历史会话：*\n\n")

	// 找到当前 chat 的活跃 session ID
	b.runnersMu.RLock()
	currentRunner, hasCurrent := b.runners[chatID]
	b.runnersMu.RUnlock()
	var currentID string
	if hasCurrent {
		currentID = currentRunner.sess.ID
	}

	for i, m := range metas {
		if i >= 20 {
			sb.WriteString("...（仅显示最近 20 条）\n")
			break
		}
		marker := "  "
		if m.ID == currentID {
			marker = "🟢 "
		}
		displayTime := m.UpdatedAt
		if len(displayTime) >= 16 {
			displayTime = displayTime[:16]
		}
		sb.WriteString(fmt.Sprintf("%s`%s`\n", marker, m.ID[:8]))
		sb.WriteString(fmt.Sprintf("   %s \\| %d 条消息\n", displayTime, m.MessageCount))
		if m.Preview != "" {
			preview := strutil.TruncateRunes(m.Preview, 60, "...")
			sb.WriteString(fmt.Sprintf("   _%s_\n", escapeMarkdownV2(preview)))
		}
		sb.WriteString("\n")
	}

	b.sendMarkdown(chatID, sb.String())
}

// loadSession 加载历史会话
func (b *Bot) loadSession(chatID int64, sessionID string) {
	// 保存当前会话
	b.saveRunnerSession(chatID)

	loaded, err := b.store.Load(sessionID)
	if err != nil {
		// 尝试模糊匹配（前缀匹配）
		found := false
		metas, listErr := b.store.List()
		if listErr == nil {
			for _, m := range metas {
				if strings.HasPrefix(m.ID, sessionID) {
					loaded, err = b.store.Load(m.ID)
					if err == nil {
						found = true
						break
					}
				}
			}
		}
		if !found {
			b.sendText(chatID, fmt.Sprintf("❌ 加载会话失败: %v", err))
			return
		}
	}

	b.createRunner(chatID, loaded)
	b.sendText(chatID, fmt.Sprintf("📂 已加载会话 `%s`（%d 条消息）", loaded.ID[:8], loaded.MessageCount))
}

// cancelChat 取消当前执行
func (b *Bot) cancelChat(chatID int64) {
	b.runnersMu.RLock()
	runner, exists := b.runners[chatID]
	b.runnersMu.RUnlock()

	if !exists || !runner.running {
		b.sendText(chatID, "当前没有正在执行的任务")
		return
	}

	runner.mu.Lock()
	if runner.cancel != nil {
		runner.cancel()
	}
	runner.mu.Unlock()

	b.sendText(chatID, "⏹ 已发送取消信号...")
}

// showStatus 显示状态
func (b *Bot) showStatus(chatID int64) {
	b.runnersMu.RLock()
	runner, exists := b.runners[chatID]
	b.runnersMu.RUnlock()

	var status string
	if !exists {
		status = "未初始化"
	} else {
		status = fmt.Sprintf(
			"会话ID: `%s`\n消息数: %d\n状态: %s",
			runner.sess.ID[:8],
			runner.sess.MessageCount,
			map[bool]string{true: "🟢 执行中", false: "⏸ 空闲"}[runner.running],
		)
	}

	b.sendMarkdown(chatID, "📊 *状态*\n\n"+status)
}

// sendText 发送纯文本消息
func (b *Bot) sendText(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	if _, err := b.api.Send(msg); err != nil {
		log.Printf("发送消息失败 (chat=%d): %v", chatID, err)
	}
}

// sendMarkdown 发送 MarkdownV2 格式消息，自动处理分段和转义回退
func (b *Bot) sendMarkdown(chatID int64, text string) {
	if utf8.RuneCountInString(text) > 4000 {
		// 分段发送
		for i, chunk := range splitMessage(text, 4000) {
			if i > 0 {
				// 分段间短暂延迟，避免被 Telegram 限频
				time.Sleep(200 * time.Millisecond)
			}
			b.sendSingleMarkdown(chatID, chunk)
		}
		return
	}
	b.sendSingleMarkdown(chatID, text)
}

// sendSingleMarkdown 发送单条 MarkdownV2 消息（不超过 4000 字符）
func (b *Bot) sendSingleMarkdown(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = tgbotapi.ModeMarkdownV2
	if _, err := b.api.Send(msg); err != nil {
		log.Printf("MarkdownV2 发送失败 (chat=%d, len=%d): %v", chatID, len(text), err)
		// 回退到纯文本
		msg.ParseMode = ""
		if _, err2 := b.api.Send(msg); err2 != nil {
			log.Printf("纯文本回退也失败 (chat=%d): %v", chatID, err2)
		}
	}
}

// saveRunnerSession 保存指定 chat 的会话
func (b *Bot) saveRunnerSession(chatID int64) {
	b.runnersMu.RLock()
	runner, exists := b.runners[chatID]
	b.runnersMu.RUnlock()

	if !exists {
		return
	}

	runner.mu.Lock()
	runner.sess.SetMessages(runner.ag.GetMemory())
	runner.mu.Unlock()

	if err := b.store.Save(runner.sess); err != nil {
		log.Printf("保存会话失败 (chat=%d): %v", chatID, err)
	}
}

// Shutdown 保存所有会话（供服务模式优雅停止调用）
func (b *Bot) Shutdown() {
	b.saveAllSessions()
}

// saveAllSessions 保存所有会话
func (b *Bot) saveAllSessions() {
	b.runnersMu.RLock()
	defer b.runnersMu.RUnlock()

	for chatID, runner := range b.runners {
		runner.mu.Lock()
		runner.sess.SetMessages(runner.ag.GetMemory())
		runner.mu.Unlock()

		if err := b.store.Save(runner.sess); err != nil {
			log.Printf("保存会话失败 (chat=%d): %v", chatID, err)
		}
	}
	log.Println("💾 所有会话已保存")
}

// ============================================================================
// 辅助函数
// ============================================================================

// escapeMarkdownV2 转义 Telegram MarkdownV2 特殊字符
// 参考: https://core.telegram.org/bots/api#markdownv2-style
// 需要转义的字符: _ * [ ] ( ) ~ ` > # + - = | { } . !
func escapeMarkdownV2(s string) string {
	// 按顺序替换，注意 \\ 必须在最前面
	replacer := strings.NewReplacer(
		"\\", "\\\\",
		"_", "\\_",
		"*", "\\*",
		"[", "\\[",
		"]", "\\]",
		"(", "\\(",
		")", "\\)",
		"~", "\\~",
		"`", "\\`",
		">", "\\>",
		"#", "\\#",
		"+", "\\+",
		"-", "\\-",
		"=", "\\=",
		"|", "\\|",
		"{", "\\{",
		"}", "\\}",
		".", "\\.",
		"!", "\\!",
	)
	return replacer.Replace(s)
}

// buildDisplayText 构建显示文本（整合内容和推理过程）
// 用于最终结果，使用 MarkdownV2 格式
func buildDisplayText(content, reasoning string, tools []toolInfo) string {
	var sb strings.Builder

	// Bug 修复 #5: 推理内容中的 ``` 会破坏代码块格式，替换为三个单引号
	if reasoning != "" {
		sb.WriteString("💭 *思考过程:*\n")
		sb.WriteString("```\n")
		safeReasoning := strings.ReplaceAll(reasoning, "```", "'''")
		sb.WriteString(safeReasoning)
		sb.WriteString("\n```\n\n")
	}

	// Bug 修复 #1: LLM 输出内容进行 MarkdownV2 转义（- 等字符必须转义）
	if content != "" {
		sb.WriteString(escapeMarkdownV2(content))
	}

	// 正在执行的工具
	if len(tools) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		for _, t := range tools {
			sb.WriteString(fmt.Sprintf("⏳ 正在执行: *%s*\n", escapeMarkdownV2(t.name)))
		}
	}

	return sb.String()
}

// buildDisplayTextPlain 构建纯文本显示（用于流式编辑，避免 MarkdownV2 未完成时解析失败）
func buildDisplayTextPlain(content, reasoning string, tools []toolInfo) string {
	var sb strings.Builder

	if reasoning != "" {
		sb.WriteString("💭 思考过程:\n")
		sb.WriteString(reasoning)
		sb.WriteString("\n\n")
	}

	if content != "" {
		sb.WriteString(content)
	}

	if len(tools) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		for _, t := range tools {
			sb.WriteString(fmt.Sprintf("⏳ 正在执行: %s\n", t.name))
		}
	}

	return sb.String()
}

// parseTelegramRetryAfter 从 Telegram 429 错误信息中解析 retry_after 秒数
// 错误格式示例: "Too Many Requests: retry after 99"
func parseTelegramRetryAfter(errMsg string) int {
	const prefix = "retry after "
	idx := strings.Index(errMsg, prefix)
	if idx < 0 {
		return 30 // 默认退避 30s
	}
	numStr := strings.TrimSpace(errMsg[idx+len(prefix):])
	end := 0
	for end < len(numStr) && numStr[end] >= '0' && numStr[end] <= '9' {
		end++
	}
	if end == 0 {
		return 30
	}
	n := 0
	for _, c := range numStr[:end] {
		n = n*10 + int(c-'0')
	}
	return n
}

// splitMessage 按最大 rune 数分割消息（尽量在换行处分割）
func splitMessage(text string, maxLen int) []string {
	if utf8.RuneCountInString(text) <= maxLen {
		return []string{text}
	}

	var chunks []string
	lines := strings.Split(text, "\n")

	current := ""
	for _, line := range lines {
		// 如果单行超过 maxLen，需要按 rune 再分割
		for utf8.RuneCountInString(line) > maxLen {
			runes := []rune(line)
			chunks = append(chunks, string(runes[:maxLen]))
			line = string(runes[maxLen:])
		}

		if current == "" {
			current = line
		} else if utf8.RuneCountInString(current)+1+utf8.RuneCountInString(line) > maxLen {
			chunks = append(chunks, current)
			current = line
		} else {
			current += "\n" + line
		}
	}

	if current != "" {
		chunks = append(chunks, current)
	}

	return chunks
}
