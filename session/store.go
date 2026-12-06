package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Store 会话文件存储
type Store struct {
	baseDir string
	mu      sync.RWMutex // 保护并发读写：写独占，读共享

	// inflight 记录正在进行中的落盘操作数量。
	// 进程退出前必须等它归零，否则正在写的文件会被 os.Exit 打断，
	// 表现为「会话文件只剩一个 .tmp，原 .json 已消失」。
	inflight atomic.Int64
}

// NewStore 创建 Store，自动创建存储目录。
// 启动时会顺带做一次自愈：把上次进程被强杀时遗留的孤儿 .json.tmp 还原成 .json。
func NewStore(baseDir string) (*Store, error) {
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		return nil, fmt.Errorf("创建会话目录失败: %w", err)
	}
	s := &Store{baseDir: baseDir}
	s.recoverOrphanTemps()
	return s, nil
}

// validSessionID 校验 session ID 是否合法。
// 仅允许字母、数字、'-' 和 '_'，防止路径穿越（如 "../xxx"）。
func validSessionID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

// Save 保存会话到 JSON 文件（原子写入：tmp + rename）
func (s *Store) Save(session *Session) error {
	if !validSessionID(session.ID) {
		return fmt.Errorf("非法会话 ID: %q", session.ID)
	}
	if session.MessageCount == 0 {
		return nil // 空会话不保存
	}

	data, err := json.MarshalIndent(session, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化会话失败: %w", err)
	}

	filePath := s.filePath(session.ID)

	s.inflight.Add(1)
	defer s.inflight.Add(-1)

	s.mu.Lock()
	defer s.mu.Unlock()

	// 版本校验：磁盘上的快照比内存副本更新，说明别的连接/进程已经写入更新的内容，
	// 此时用旧副本覆盖会造成「对话内容回退」，直接跳过。
	if s.isDiskNewer(filePath, session.UpdatedAt) {
		return nil
	}

	// 临时文件名带 pid 与纳秒后缀，避免并发保存互踩同一个 tmp 文件
	tmpPath := fmt.Sprintf("%s.tmp-%d-%d", filePath, os.Getpid(), time.Now().UnixNano())

	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		os.Remove(tmpPath) //nolint:errcheck
		return fmt.Errorf("写入临时文件失败: %w", err)
	}

	// 直接用 Rename 覆盖目标文件：POSIX 的 rename 与 Windows 的
	// MoveFileEx(MOVEFILE_REPLACE_EXISTING)（os.Rename 在 Windows 上的实现）都是原子替换。
	//
	// 绝不能「先 os.Remove 目标文件、再 Rename」——那会把一次替换拆成两步，
	// 进程若在两步之间被 SIGKILL 或 os.Exit 打断，原文件已被删除、新内容还停在
	// .tmp 上，重启后该会话就从列表里彻底消失（只能靠启动自愈捡回来）。
	if err := os.Rename(tmpPath, filePath); err != nil {
		os.Remove(tmpPath) // 清理临时文件
		return fmt.Errorf("替换会话文件失败: %w", err)
	}

	return nil
}

// isDiskNewer 判断磁盘上已有的会话快照是否比给定时间更新（调用方需持有写锁）
func (s *Store) isDiskNewer(filePath string, updatedAt string) bool {
	if updatedAt == "" {
		return false
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false
	}
	var old sessionMetaJSON
	if err := json.Unmarshal(data, &old); err != nil || old.UpdatedAt == "" {
		return false
	}
	oldT, err1 := time.Parse(time.RFC3339, old.UpdatedAt)
	newT, err2 := time.Parse(time.RFC3339, updatedAt)
	if err1 != nil || err2 != nil {
		return false
	}
	return oldT.After(newT)
}

// Wait 等待所有进行中的落盘操作完成，最多等到 ctx 到期。
// 进程退出（os.Exit）前必须调用：os.Exit 不会等待其他 goroutine，
// 正在写的会话会被截断成孤儿 .tmp。
func (s *Store) Wait(ctx context.Context) {
	for {
		if s.inflight.Load() <= 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// recoverOrphanTemps 启动自愈：扫描并还原孤儿临时文件。
//
// Save 的正常流程是「写 tmp → Rename 覆盖」。若进程在这两步之间被强杀
// （例如模型自己执行了 lite-agent service restart / kill），就会出现
// 目标 .json 已消失、内容还停在 .json.tmp 的情况，重启后该会话从列表里消失。
// 这里在启动时把它们捡回来。
func (s *Store) recoverOrphanTemps() {
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return
	}

	type candidate struct {
		path      string
		updatedAt string
	}
	// 同一会话可能残留多个 tmp（多次崩溃），只取 updated_at 最新的那个
	best := make(map[string]candidate)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		idx := strings.Index(name, ".json.tmp")
		if idx <= 0 {
			continue // 不是临时文件
		}
		id := name[:idx]
		if !validSessionID(id) {
			continue
		}

		fullPath := filepath.Join(s.baseDir, name)
		data, err := os.ReadFile(fullPath)
		if err != nil || len(data) == 0 {
			continue // 空文件（写入被截断到 0 字节），无内容可救
		}

		var meta sessionMetaJSON
		if err := json.Unmarshal(data, &meta); err != nil {
			continue // 内容不完整，保持原样不动，避免误删数据
		}
		if meta.ID != id {
			continue // 文件名与内容不符，不处理
		}

		if cur, ok := best[id]; ok && cur.updatedAt >= meta.UpdatedAt {
			continue
		}
		best[id] = candidate{path: fullPath, updatedAt: meta.UpdatedAt}
	}

	for id, cand := range best {
		target := s.filePath(id)

		// 目标已存在：只有磁盘内容更旧时才用 tmp 覆盖
		if data, err := os.ReadFile(target); err == nil {
			var meta sessionMetaJSON
			if json.Unmarshal(data, &meta) == nil && meta.UpdatedAt >= cand.updatedAt {
				os.Remove(cand.path) //nolint:errcheck // 磁盘版本更新，清理陈旧 tmp
				continue
			}
		}

		if err := os.Rename(cand.path, target); err != nil {
			log.Printf("⚠️ 会话自愈失败 %s: %v", id, err)
			continue
		}
		log.Printf("✅ 会话自愈: 从临时文件恢复会话 %s（updated_at=%s）", id, cand.updatedAt)
	}
}

// Load 按 ID 加载完整会话
func (s *Store) Load(id string) (*Session, error) {
	if !validSessionID(id) {
		return nil, fmt.Errorf("非法会话 ID: %q", id)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	data, err := os.ReadFile(s.filePath(id))
	if err != nil {
		return nil, fmt.Errorf("读取会话文件失败: %w", err)
	}

	var session Session
	if err := json.Unmarshal(data, &session); err != nil {
		return nil, fmt.Errorf("解析会话文件失败: %w", err)
	}

	return &session, nil
}

// sessionMetaJSON 仅用于解析会话文件中的元数据字段。
// 与 Session 共用 JSON 标签，但刻意不含 Messages，避免反序列化整个消息数组。
type sessionMetaJSON struct {
	ID           string `json:"id"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	Preview      string `json:"preview"`
	MessageCount int    `json:"message_count"`
}

// loadMeta 只解析单个会话文件的元数据（调用方需自行持有读锁）
func (s *Store) loadMeta(id string) (Meta, error) {
	data, err := os.ReadFile(s.filePath(id))
	if err != nil {
		return Meta{}, err
	}

	var m sessionMetaJSON
	if err := json.Unmarshal(data, &m); err != nil {
		return Meta{}, err
	}

	return Meta{
		ID:           m.ID,
		CreatedAt:    m.CreatedAt,
		UpdatedAt:    m.UpdatedAt,
		Preview:      m.Preview,
		MessageCount: m.MessageCount,
	}, nil
}

// List 列出所有会话元数据，按时间倒序。
// 仅读取每个会话文件的元数据字段，不解析 Messages，避免大文件开销。
func (s *Store) List() ([]Meta, error) {
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return nil, fmt.Errorf("读取会话目录失败: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var metas []Meta
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		id := strings.TrimSuffix(entry.Name(), ".json")
		meta, err := s.loadMeta(id)
		if err != nil {
			continue // 跳过损坏的文件
		}
		if meta.ID == "" {
			meta.ID = id // 兼容极旧文件缺少 id 字段的情况
		}

		metas = append(metas, meta)
	}

	// 按 ID 倒序排列（ID 本身包含时间，天然有序）
	sort.Slice(metas, func(i, j int) bool {
		return metas[i].ID > metas[j].ID
	})

	return metas, nil
}

// Latest 加载最近一次会话
func (s *Store) Latest() (*Session, error) {
	metas, err := s.List()
	if err != nil {
		return nil, err
	}
	if len(metas) == 0 {
		return nil, nil // 无历史会话
	}
	return s.Load(metas[0].ID)
}

// Delete 删除会话文件
func (s *Store) Delete(id string) error {
	if !validSessionID(id) {
		return fmt.Errorf("非法会话 ID: %q", id)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	filePath := s.filePath(id)
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return fmt.Errorf("会话 %s 不存在", id)
	}
	return os.Remove(filePath)
}

// filePath 返回会话文件完整路径
func (s *Store) filePath(id string) string {
	return filepath.Join(s.baseDir, id+".json")
}
