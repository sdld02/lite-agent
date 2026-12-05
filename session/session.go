package session

import (
	"time"

	"lite-agent/agent"
	"lite-agent/internal/strutil"
	"lite-agent/tools"
)

// PendingQuestion 等待用户回答的提问（随会话持久化，支持刷新页面/重启后恢复）
type PendingQuestion struct {
	ID         string           `json:"id"`                   // 提问唯一标识，应答时用于匹配
	ToolCallID string           `json:"tool_call_id"`         // 产生该提问的 tool_call_id，恢复时回填工具结果
	Questions  []tools.Question `json:"questions"`            // 问题列表
	CreatedAt  string           `json:"created_at"`           // 提问创建时间（RFC3339）
	ExpiresAt  string           `json:"expires_at,omitempty"` // 过期时间；空表示不超时
}

// Session 完整会话对象
type Session struct {
	Version      int             `json:"version"`       // 格式版本，当前为 1
	ID           string          `json:"id"`            // 如 "20260424-153000"
	CreatedAt    string          `json:"created_at"`    // RFC3339
	UpdatedAt    string          `json:"updated_at"`    // RFC3339
	Preview      string          `json:"preview"`       // 首条 user 消息前 50 字符
	MessageCount int             `json:"message_count"` // 消息条数
	Messages     []agent.Message `json:"messages"`      // 完整消息历史

	// PendingQuestion 当前等待用户回答的提问（nil 表示无）
	// 持久化后即使页面刷新或进程重启，也能继续回答并恢复执行
	PendingQuestion *PendingQuestion `json:"pending_question,omitempty"`
}

// Meta 轻量元数据（用于列表展示，不含 Messages）
type Meta struct {
	ID           string `json:"id"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	Preview      string `json:"preview"`
	MessageCount int    `json:"message_count"`
}

// SetPendingQuestion 记录/清除当前待回答提问（nil 表示清除）
func (s *Session) SetPendingQuestion(pq *PendingQuestion) {
	s.PendingQuestion = pq
	s.UpdatedAt = time.Now().Format(time.RFC3339)
}

// HasPendingQuestion 是否存在待回答提问
func (s *Session) HasPendingQuestion() bool {
	return s.PendingQuestion != nil && s.PendingQuestion.ID != ""
}

// PendingQuestionExpired 待回答提问是否已超时（无过期时间时永远返回 false）
func (s *Session) PendingQuestionExpired(now time.Time) bool {
	if !s.HasPendingQuestion() || s.PendingQuestion.ExpiresAt == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, s.PendingQuestion.ExpiresAt)
	if err != nil {
		return false
	}
	return now.After(exp)
}

// NewSession 创建新会话，自动生成 ID 和时间戳
func NewSession() *Session {
	now := time.Now()
	return &Session{
		Version:   1,
		ID:        now.Format("20060102-150405"),
		CreatedAt: now.Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}
}

// Meta 提取轻量元数据
func (s *Session) Meta() Meta {
	return Meta{
		ID:           s.ID,
		CreatedAt:    s.CreatedAt,
		UpdatedAt:    s.UpdatedAt,
		Preview:      s.Preview,
		MessageCount: s.MessageCount,
	}
}

// SetMessages 设置消息列表，自动更新 UpdatedAt、MessageCount、Preview
func (s *Session) SetMessages(msgs []agent.Message) {
	s.Messages = msgs
	s.MessageCount = len(msgs)
	s.UpdatedAt = time.Now().Format(time.RFC3339)

	// 提取首条 user 消息作为预览
	s.Preview = ""
	for _, msg := range msgs {
		if msg.Role == "user" && msg.Content != "" {
			s.Preview = truncate(msg.Content, 50)
			break
		}
	}
}

// truncate 截断字符串到指定 rune 长度（UTF-8 安全）
func truncate(s string, maxLen int) string {
	return strutil.TruncateRunes(s, maxLen, "...")
}
