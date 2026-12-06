package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"lite-agent/agent"
	"lite-agent/bot"
	"lite-agent/internal/appconfig"
	"lite-agent/llm"
	"lite-agent/mcp"
	"lite-agent/session"
	agentpkg "lite-agent/tools/agent"
	taskpkg "lite-agent/tools/task"

	"github.com/gorilla/websocket"
)

//go:embed all:static
var staticFiles embed.FS

// ToolFactory 工具工厂函数类型
// 每次创建新连接时需要创建独立的工具实例
type ToolFactory func() agent.Tool

// Server WebSocket 服务
type Server struct {
	addr         string
	store        *session.Store
	registry     *agentpkg.ToolRegistry
	provider     agent.LLMProvider
	systemPrompt string
	maxSteps     int // 最大执行步数，0 表示不限制
	maxConns     int
	// questionTimeout 提问等待用户回答的超时时间，0 表示不超时
	questionTimeout time.Duration
	startTime       time.Time

	// LLM 配置（可在运行时通过 WebSocket 修改）
	llmCfgMu  sync.RWMutex
	llmConfig llm.OpenAIConfig

	// 工具工厂列表（用于为每个连接创建独立工具实例）
	toolFactories []ToolFactory

	// 任务管理器（用于按 session 查询任务列表）
	taskMgr *taskpkg.Manager

	// 会话写者：同一会话同一时间只允许一个连接写入，
	// 避免多个标签页各自持有整份内存副本、互相覆盖。
	writerReg *sessionWriterRegistry

	// 连接管理
	connMu   sync.RWMutex
	conns    map[*ConnectionHandler]struct{}
	upgrader websocket.Upgrader

	// Telegram Bot 管理
	tgBot         *bot.Bot
	tgBotMu       sync.Mutex
	tgBotCancel   context.CancelFunc
	tgBotToken    string // 存储的 Bot Token（用于重启）
	tgBotStatus   string // "stopped", "running", "error"
	tgBotError    string
	tgBotUsername string

	// 用户主目录（用于写入用户级 MCP 配置）
	homeDir string

	// 配置存储（用于将运行时配置变更回写到 config.json）
	cfgStore *appconfig.Store

	// HTTP 服务器
	httpServer *http.Server
}

// NewServer 创建 WebSocket 服务实例
func NewServer(addr string, store *session.Store, registry *agentpkg.ToolRegistry,
	provider agent.LLMProvider, systemPrompt string, maxSteps int, toolFactories []ToolFactory,
	taskMgr *taskpkg.Manager) *Server {

	// 从 provider 提取初始配置
	cfg := llm.OpenAIConfig{}
	if openaiP, ok := provider.(*llm.OpenAIProvider); ok {
		cfg = openaiP.GetConfig()
	}

	// 获取用户主目录
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = ""
		log.Printf("⚠️ 无法获取用户主目录: %v", err)
	}

	return &Server{
		addr:          addr,
		store:         store,
		registry:      registry,
		provider:      provider,
		systemPrompt:  systemPrompt,
		maxSteps:      maxSteps,
		maxConns:      20, // 默认最大连接数
		llmConfig:     cfg,
		toolFactories: toolFactories,
		taskMgr:       taskMgr,
		startTime:     time.Now(),
		homeDir:       homeDir,
		writerReg:     newSessionWriterRegistry(),
		conns:         make(map[*ConnectionHandler]struct{}),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			// 允许所有来源（开发环境），生产环境应配置 CheckOrigin
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}
}

// SetConfigStore 注入配置存储，使运行时配置变更可回写到 config.json
func (s *Server) SetConfigStore(store *appconfig.Store) {
	s.cfgStore = store
}

// SetQuestionTimeout 设置提问等待超时时间（0 表示不超时）
func (s *Server) SetQuestionTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.questionTimeout = d
}

// questionTimeout 返回当前提问超时配置（0 表示不超时）
func (s *Server) questionTimeoutSetting() time.Duration {
	return s.questionTimeout
}

// Start 启动 HTTP 服务，监听并处理 WebSocket 升级请求
func (s *Server) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handleUpgrade)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/api/info", s.handleInfo)

	// 嵌入式静态文件（HTML 控制面板）；embeded FS 无 ModTime，由 handler 自行补 ETag 与 gzip
	staticSub, _ := fs.Sub(staticFiles, "static")
	mux.Handle("/", newStaticHandler(staticSub))

	s.httpServer = &http.Server{
		Addr:    s.addr,
		Handler: mux,
	}

	log.Printf("🚀 WebSocket 服务已启动: ws://%s/ws", s.addr)
	log.Printf("🖥️  控制面板: http://%s/", s.addr)
	log.Printf("❤️  健康检查: http://%s/health", s.addr)

	return s.httpServer.ListenAndServe()
}

// Shutdown 优雅关闭服务
func (s *Server) Shutdown(ctx context.Context) error {
	log.Println("正在关闭 WebSocket 服务...")

	// 第一优先：先把内存中的会话落盘。
	// 服务管理器（launchd / kardianos）对停机有超时限制，后续步骤一旦拖到超时
	// 就会被 SIGKILL，所以保存不能排在它们后面。
	s.connMu.RLock()
	for h := range s.conns {
		h.saveAllSessions()
	}
	s.connMu.RUnlock()

	// 停止 Telegram Bot（服务关闭，不改变持久化的 enabled 状态）
	s.StopTelegramBot(false)

	// 关闭所有活跃连接
	s.connMu.RLock()
	handlers := make([]*ConnectionHandler, 0, len(s.conns))
	for h := range s.conns {
		h.cancelAllRunners()
		h.cancel()
		h.conn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, "服务正在关闭"))
		h.conn.Close()
		handlers = append(handlers, h)
	}
	s.connMu.RUnlock()

	// 等每个连接的 Run() 完全收尾：它的 defer 会在 cancel 之后再落一次盘。
	// 不等的话，这次 save 可能刚建好 .tmp 就被 os.Exit 截断，
	// 磁盘上就少了最后一条消息（现场会残留 0 字节 .tmp）。
	for _, h := range handlers {
		select {
		case <-h.runDone:
		case <-ctx.Done():
		}
	}

	// 关闭 HTTP 服务器
	err := s.httpServer.Shutdown(ctx)

	// WebSocket 是 hijacked 连接，http.Server.Shutdown 不会等待它们收尾。
	// 这里显式等待各连接内正在运行的对话 goroutine 退出：它们感知 ctx 取消后
	// 会把本轮的 memory（含已显示但尚未 flush 的正文）落盘。
	for _, h := range handlers {
		done := make(chan struct{})
		go func(ch *ConnectionHandler) {
			defer close(done)
			ch.chatWg.Wait()
		}(h)
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	// 最后等所有进行中的写盘完成。超出 ctx 时限则放弃等待，
	// 残留的 .tmp 会在下次启动时由 Store 的自愈逻辑捡回来。
	if s.store != nil {
		s.store.Wait(ctx)
	}

	return err
}

// handleUpgrade 处理 WebSocket 升级请求
func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	// 连接数限制
	if s.activeConnectionCount() >= s.maxConns {
		log.Printf("⚠️ 连接数已达上限 (%d)，拒绝新连接", s.maxConns)
		http.Error(w, "连接数已达上限", http.StatusServiceUnavailable)
		return
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket 升级失败: %v", err)
		return
	}

	// 创建连接处理器
	handler := newConnectionHandler(conn, s)

	// 注册连接
	s.addConnection(handler)

	log.Printf("📡 新连接建立 (当前连接数: %d)", s.activeConnectionCount())

	// 启动消息处理循环（阻塞）
	handler.Run()
}

// handleHealth 健康检查端点
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"status":"ok","connections":%d,"uptime":"%s"}`,
		s.activeConnectionCount(),
		time.Since(s.startTime).Round(time.Second).String())
}

// handleInfo 返回控制面板所需的运行时信息（当前仅助手展示名称）。
// 静态资源是 embed 的 HTML，无法在服务端做变量替换，因此由前端拉取后注入。
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	// 优先取配置存储中的实时值：手动修改 config.json 后刷新页面即可生效
	name := agent.DisplayName()
	if s.cfgStore != nil {
		if n := s.cfgStore.Get().Runtime.DisplayName; n != "" {
			name = n
		}
	}

	body, err := json.Marshal(map[string]string{
		"displayName": name,
	})
	if err != nil {
		http.Error(w, "序列化响应失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// addConnection 注册新连接
func (s *Server) addConnection(h *ConnectionHandler) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.conns[h] = struct{}{}
}

// removeConnection 移除连接
func (s *Server) removeConnection(h *ConnectionHandler) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	delete(s.conns, h)
	log.Printf("📡 连接断开 (当前连接数: %d)", len(s.conns))
}

// activeConnectionCount 返回当前活跃连接数
func (s *Server) activeConnectionCount() int {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	return len(s.conns)
}

// GetProvider 返回当前的 LLM Provider（线程安全）
func (s *Server) GetProvider() agent.LLMProvider {
	s.llmCfgMu.RLock()
	defer s.llmCfgMu.RUnlock()
	return s.provider
}

// GetLLMConfig 返回当前 LLM 配置（线程安全）
func (s *Server) GetLLMConfig() LLMConfigInfo {
	s.llmCfgMu.RLock()
	defer s.llmCfgMu.RUnlock()

	cfg := s.llmConfig
	// API Key 脱敏：只显示前4后4位
	maskedKey := cfg.APIKey
	if len(maskedKey) > 8 {
		maskedKey = maskedKey[:4] + "****" + maskedKey[len(maskedKey)-4:]
	}

	// 推断 provider 名称
	providerName := inferProviderName(cfg.BaseURL, cfg.Model)

	return LLMConfigInfo{
		Provider: providerName,
		APIKey:   maskedKey,
		BaseURL:  cfg.BaseURL,
		Model:    cfg.Model,
	}
}

// SetLLMConfig 更新 LLM 配置（线程安全）
// 返回更新后的 LLMConfigInfo
func (s *Server) SetLLMConfig(input LLMConfigInfo) LLMConfigInfo {
	s.llmCfgMu.Lock()
	defer s.llmCfgMu.Unlock()

	// 如果传入的 API Key 包含脱敏标记（****），保留原 API Key
	if input.APIKey != "" && !containsMasked(input.APIKey) {
		s.llmConfig.APIKey = input.APIKey
	}
	if input.BaseURL != "" {
		s.llmConfig.BaseURL = input.BaseURL
	}
	if input.Model != "" {
		s.llmConfig.Model = input.Model
	}

	// 重建 provider
	s.provider = llm.NewOpenAIProvider(s.llmConfig)

	log.Printf("⚙️  LLM 配置已更新: url=%s model=%s", s.llmConfig.BaseURL, s.llmConfig.Model)

	// 持久化到 config.json，重启后保留
	s.persistLLMLocked()

	// 直接构建返回值，不能调用 GetLLMConfig（会死锁：当前已持有写锁，GetLLMConfig 会尝试获取读锁）
	cfg := s.llmConfig
	maskedKey := cfg.APIKey
	if len(maskedKey) > 8 {
		maskedKey = maskedKey[:4] + "****" + maskedKey[len(maskedKey)-4:]
	}
	providerName := inferProviderName(cfg.BaseURL, cfg.Model)
	return LLMConfigInfo{
		Provider: providerName,
		APIKey:   maskedKey,
		BaseURL:  cfg.BaseURL,
		Model:    cfg.Model,
	}
}

// inferProviderName 根据 URL 和 model 推断 provider 名称
func inferProviderName(baseURL, model string) string {
	switch {
	case baseURL == "":
		return "custom"
	case strings.Contains(baseURL, "api.openai.com"):
		return "openai"
	case strings.Contains(baseURL, "api.deepseek.com"):
		return "deepseek"
	case strings.Contains(baseURL, "api.moonshot.cn"):
		return "moonshot"
	case strings.Contains(baseURL, "open.bigmodel.cn"):
		return "zhipu"
	case strings.Contains(baseURL, "dashscope.aliyuncs.com"):
		return "qwen"
	case strings.Contains(baseURL, "localhost:11434"):
		return "ollama"
	default:
		return "custom"
	}
}

func containsMasked(s string) bool {
	return strings.Contains(s, "****")
}

// ============================================================================
// Telegram Bot 管理
// ============================================================================

// GetTelegramConfig 返回 Telegram Bot 当前配置和状态
func (s *Server) GetTelegramConfig() TelegramConfigInfo {
	s.tgBotMu.Lock()
	defer s.tgBotMu.Unlock()

	// Token 脱敏
	maskedToken := s.tgBotToken
	if len(maskedToken) > 8 {
		maskedToken = maskedToken[:4] + "****" + maskedToken[len(maskedToken)-4:]
	}

	status := s.tgBotStatus
	if status == "" {
		status = "stopped"
	}

	return TelegramConfigInfo{
		Token:    maskedToken,
		Status:   status,
		Username: s.tgBotUsername,
		Error:    s.tgBotError,
	}
}

// SetTelegramConfig 保存 Telegram Bot Token
func (s *Server) SetTelegramConfig(token string) {
	s.tgBotMu.Lock()
	defer s.tgBotMu.Unlock()
	s.tgBotToken = token
	s.persistTelegramLocked()
}

// StartTelegramBot 启动 Telegram Bot（异步，不阻塞）
// 需要先通过 SetTelegramConfig 设置 Token
func (s *Server) StartTelegramBot() error {
	s.tgBotMu.Lock()
	defer s.tgBotMu.Unlock()

	// 如果已在运行，先停止
	if s.tgBotCancel != nil {
		s.tgBotCancel()
		s.tgBotCancel = nil
		s.tgBot = nil
		s.tgBotStatus = "stopped"
	}

	if s.tgBotToken == "" {
		return fmt.Errorf("请先设置 Telegram Bot Token")
	}

	// 构建 Bot 配置（复用当前 LLM 配置和 registry）
	cfg := bot.Config{
		Token:        s.tgBotToken,
		ProviderCfg:  s.GetProvider(),
		SystemPrompt: s.systemPrompt,
		MaxSteps:     s.maxSteps,
		Registry:     s.registry,
	}

	b, err := bot.New(cfg)
	if err != nil {
		s.tgBotStatus = "error"
		s.tgBotError = err.Error()
		return fmt.Errorf("创建 Telegram Bot 失败: %w", err)
	}

	s.tgBot = b
	s.tgBotUsername = "" // 启动后会从 API 获取
	s.tgBotStatus = "running"
	s.tgBotError = ""
	s.persistTelegramLocked()

	// 在 goroutine 中启动（Start 是阻塞的）
	_, cancel := context.WithCancel(context.Background())
	s.tgBotCancel = cancel
	currentBot := b

	go func() {
		log.Println("🤖 Telegram Bot 正在启动...")
		if err := b.StartWithoutSignal(); err != nil {
			s.tgBotMu.Lock()
			s.tgBotStatus = "error"
			s.tgBotError = err.Error()
			s.tgBotMu.Unlock()
			log.Printf("❌ Telegram Bot 运行错误: %v", err)
		}
		// Bot 停止后清理状态（仅当仍是同一个 bot 实例时）
		s.tgBotMu.Lock()
		if s.tgBot == currentBot {
			s.tgBotStatus = "stopped"
			s.tgBotCancel = nil
			s.tgBot = nil
		}
		s.tgBotMu.Unlock()
		log.Println("🛑 Telegram Bot 已停止")
	}()

	return nil
}

// StopTelegramBot 停止 Telegram Bot。
// persist 为 true 时把「已停止」状态回写 config.json（供外部主动停止使用）；
// 服务自身关闭（Shutdown）时传 false，避免影响下次开机自启行为。
func (s *Server) StopTelegramBot(persist bool) {
	s.tgBotMu.Lock()
	defer s.tgBotMu.Unlock()

	if s.tgBotCancel != nil {
		s.tgBotCancel()
		s.tgBotCancel = nil
	}
	s.tgBot = nil
	s.tgBotStatus = "stopped"
	s.tgBotError = ""
	s.tgBotUsername = ""
	log.Println("🛑 Telegram Bot 已停止")
	if persist {
		s.persistTelegramLocked()
	}
}

// persistLLMLocked 将当前 LLM 配置回写 config.json（需持有 llmCfgMu）
func (s *Server) persistLLMLocked() {
	if s.cfgStore == nil {
		return
	}
	cfg := s.llmConfig
	providerName := inferProviderName(cfg.BaseURL, cfg.Model)
	if err := s.cfgStore.Update(func(c *appconfig.Config) error {
		c.LLM.Provider = providerName
		c.LLM.APIKey = cfg.APIKey
		c.LLM.BaseURL = cfg.BaseURL
		c.LLM.Model = cfg.Model
		return nil
	}); err != nil {
		log.Printf("⚠️ 保存 LLM 配置失败: %v", err)
	}
}

// persistTelegramLocked 将当前 Telegram 配置回写 config.json（需持有 tgBotMu）
func (s *Server) persistTelegramLocked() {
	if s.cfgStore == nil {
		return
	}
	token := s.tgBotToken
	enabled := s.tgBotStatus == "running"
	if err := s.cfgStore.Update(func(c *appconfig.Config) error {
		c.Telegram.Token = token
		c.Telegram.Enabled = enabled
		return nil
	}); err != nil {
		log.Printf("⚠️ 保存 Telegram 配置失败: %v", err)
	}
}

// ============================================================================
// MCP 服务器配置管理
// ============================================================================

// GetMCPConfig 返回当前 MCP 服务器配置列表（含已缓存的工具列表）
func (s *Server) GetMCPConfig() MCPConfigInfo {
	mgr := mcp.GetGlobalManager()
	if mgr == nil {
		return MCPConfigInfo{Servers: []MCPServerConfigInfo{}}
	}

	configs := mgr.GetConfigs()
	servers := make([]MCPServerConfigInfo, 0, len(configs))
	for _, cfg := range configs {
		info := MCPServerConfigInfo{
			Name:     cfg.Name,
			Command:  cfg.Command,
			Args:     cfg.Args,
			Env:      cfg.Env,
			Disabled: cfg.Disabled,
		}
		// 已连接的服务器，补充缓存的工具列表
		if !cfg.Disabled {
			if tools, ok := mgr.GetCachedTools(cfg.Name); ok {
				info.Tools = make([]MCPToolInfo, 0, len(tools))
				for _, t := range tools {
					info.Tools = append(info.Tools, MCPToolInfo{
						Name:        t.Name,
						Description: t.Description,
					})
				}
			}
		}
		servers = append(servers, info)
	}
	return MCPConfigInfo{Servers: servers}
}

// SetMCPConfig 保存 MCP 服务器配置并热重载管理器
func (s *Server) SetMCPConfig(input MCPConfigInfo) (MCPConfigInfo, error) {
	// 转换为内部类型
	configs := make([]mcp.ServerConfig, 0, len(input.Servers))
	for _, srv := range input.Servers {
		if srv.Name == "" || srv.Command == "" {
			continue // 跳过无效配置
		}
		configs = append(configs, mcp.ServerConfig{
			Name:     srv.Name,
			Command:  srv.Command,
			Args:     srv.Args,
			Env:      srv.Env,
			Disabled: srv.Disabled,
		})
	}

	// 持久化到 ~/.lite-agent/mcp.json
	if s.homeDir != "" {
		if err := mcp.SaveUserConfig(s.homeDir, configs); err != nil {
			return MCPConfigInfo{}, fmt.Errorf("保存 MCP 配置失败: %w", err)
		}
	}

	// 热重载全局管理器
	mgr := mcp.GetGlobalManager()
	if mgr == nil {
		// 没有管理器时初始化一个
		mcp.InitGlobalManager(configs)
	} else {
		mgr.Reload(configs)
	}

	log.Printf("⚙️  MCP 配置已更新: %d 个服务器", len(configs))
	return s.GetMCPConfig(), nil
}
