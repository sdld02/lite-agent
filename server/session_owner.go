package server

import (
	"log"
	"sync"
)

// sessionWriterRegistry 记录每个会话当前的「写者连接」。
//
// 背景：每个 WebSocket 连接各自持有一份会话内存副本（ConnectionHandler.runners），
// 连接关闭时 saveAllSessions 会整份覆盖会话文件。多个标签页 / 多设备同时打开
// 同一会话时，旧副本会抹掉新消息：
//   - 纯回退（旧副本是新内容的前缀）已由 session.Store 的前缀校验拦下；
//   - 但如果两个连接都各自新增了消息，内容不再是前缀关系，无法判断谁更新，
//     只能靠「同一时间只允许一个写者」从源头避免。
//
// 规则：
//   - 加载/新建会话时尝试成为写者；
//   - 写者正在生成回复时，其它连接发消息会被拒绝（避免两个 turn 并发写同一份 memory）；
//   - 写者空闲时允许抢占 —— 覆盖「刷新页面后旧连接尚未断开」的场景；
//   - 保存时校验写者身份，非写者一律跳过，避免旧连接回写覆盖。
type sessionWriterRegistry struct {
	mu   sync.Mutex
	owns map[string]*ConnectionHandler
}

func newSessionWriterRegistry() *sessionWriterRegistry {
	return &sessionWriterRegistry{owns: make(map[string]*ConnectionHandler)}
}

// claim 尝试成为会话写者。
// 返回值：ok 是否获得写权限；stole 是否从其他连接抢占而来（调用方需要先与磁盘对账）；
// 失败时 reason 说明原因。
func (r *sessionWriterRegistry) claim(sessionID string, h *ConnectionHandler) (ok bool, stole bool, reason string) {
	r.mu.Lock()
	cur := r.owns[sessionID]
	if cur == nil {
		r.owns[sessionID] = h
		r.mu.Unlock()
		return true, false, ""
	}
	if cur == h {
		r.mu.Unlock()
		return true, false, ""
	}
	r.mu.Unlock()

	// 不持 registry.mu 调用对方连接的方法：
	// saveAllSessions 的加锁顺序是 runnersMu → registry.mu，
	// 这里必须反过来先放锁再取 runnersMu，否则会死锁。
	busy := false
	if runner := cur.getRunner(sessionID); runner != nil {
		busy = runner.running.Load()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// 期间所有权可能已变化
	if r.owns[sessionID] != cur {
		if r.owns[sessionID] == h {
			return true, false, ""
		}
		return false, false, "该会话正在另一个窗口中生成回复，请等待完成，或只保留一个窗口操作"
	}
	if busy {
		return false, false, "该会话正在另一个窗口中生成回复，请等待完成，或只保留一个窗口操作"
	}
	log.Printf("🔄 会话 %s 的写权限转移到新连接（原连接空闲）", sessionID)
	r.owns[sessionID] = h
	return true, true, ""
}

// release 释放写者（仅当持有者是自己时）。
func (r *sessionWriterRegistry) release(sessionID string, h *ConnectionHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owns[sessionID] == h {
		delete(r.owns, sessionID)
	}
}

// releaseAll 释放某个连接持有的全部会话写权限。
func (r *sessionWriterRegistry) releaseAll(h *ConnectionHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, owner := range r.owns {
		if owner == h {
			delete(r.owns, id)
		}
	}
}

// isWriter 判断 h 是否仍是该会话的写者。
// 无人持有（例如会话已被删除）时返回 false，宁可少存一次也不让旧副本回写。
func (r *sessionWriterRegistry) isWriter(sessionID string, h *ConnectionHandler) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.owns[sessionID] == h
}
