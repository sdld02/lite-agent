package agent

import (
	"strings"
	"sync"
)

// DefaultDisplayName 助手对外展示名称的内置默认值。
// 对应 config.json 的 runtime.displayName，未配置时使用该值。
const DefaultDisplayName = "lite-agent"

var (
	displayMu   sync.RWMutex
	displayName = DefaultDisplayName
)

// SetDisplayName 设置助手对外展示名称。
// 该名称会出现在 CLI 横幅与提示语、Web 控制面板、Telegram 欢迎语、
// 以及部分工具描述（会随 system prompt 进入模型上下文）中。
// 传入空字符串（含纯空白）时回退到 DefaultDisplayName，避免出现空白名称。
func SetDisplayName(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultDisplayName
	}

	displayMu.Lock()
	displayName = name
	displayMu.Unlock()
}

// DisplayName 返回助手对外展示名称，默认 "lite-agent"。
func DisplayName() string {
	displayMu.RLock()
	defer displayMu.RUnlock()
	return displayName
}
