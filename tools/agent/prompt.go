package agent

import (
	"strings"

	"lite-agent/agent"
)

// AgentNamePlaceholder 子 Agent 提示词中的助手展示名称占位符。
// 在 Runner 组装子 Agent 时替换为当前配置的名称（config.json 的 runtime.displayName），
// 使内置与自定义子 Agent 的身份描述与主 Agent 保持一致。
const AgentNamePlaceholder = "{{agentName}}"

// ResolvePrompt 将提示词中的展示名称占位符替换为当前生效的名称。
// 不含占位符时原样返回，避免无谓的内存分配。
func ResolvePrompt(prompt string) string {
	if !strings.Contains(prompt, AgentNamePlaceholder) {
		return prompt
	}
	return strings.ReplaceAll(prompt, AgentNamePlaceholder, agent.DisplayName())
}
