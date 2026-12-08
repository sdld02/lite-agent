package main

import (
	"testing"
)

// TestShellJobRegistered 确保 shell_job 完整接入 toolCatalog，
// 从而同时出现在：
//   - WebSocket 每连接工具工厂列表（baseToolFactories）
//   - 子 Agent 工具注册表（registerBaseTools）
//   - 系统提示词的可用工具清单（toolPromptSection）
func TestShellJobRegistered(t *testing.T) {
	cat := toolCatalog(nil)

	var meta *toolMeta
	for i := range cat {
		if cat[i].name == "shell_job" {
			meta = &cat[i]
			break
		}
	}
	if meta == nil {
		t.Fatal("toolCatalog 缺少 shell_job")
	}
	if meta.role != roleBase {
		t.Errorf("shell_job 应为 roleBase，实际 %v", meta.role)
	}
	if meta.factory == nil {
		t.Error("shell_job 缺少 factory，无法注册到 Agent")
	}
	if meta.promptDesc == "" {
		t.Error("shell_job 缺少 promptDesc，系统提示词会漏掉它")
	}

	// 必须进入 WebSocket 的工具工厂列表
	specs := baseToolSpecs(cat)
	found := false
	for _, s := range specs {
		if s.name == "shell_job" {
			found = true
			break
		}
	}
	if !found {
		t.Error("shell_job 未进入 baseToolSpecs，WebSocket 与子 Agent 都无法使用")
	}

	// 必须出现在系统提示词说明中
	if section := toolPromptSection(cat); !contains(section, "shell_job") {
		t.Error("shell_job 未出现在工具提示词清单中")
	}

	// 工厂必须能真正实例化出工具（WebSocket 每连接会调用它）
	var instantiated bool
	for _, f := range baseToolFactories(specs) {
		tool := f()
		if tool == nil {
			continue
		}
		if tool.Name() == "shell_job" {
			instantiated = true
			if _, err := tool.Execute(nil, map[string]interface{}{
				"action": "list", "intent": "test",
			}); err != nil {
				t.Errorf("shell_job 实例执行失败: %v", err)
			}
		}
	}
	if !instantiated {
		t.Error("shell_job 工厂未能实例化")
	}
}

// TestShellAndJobPaired 确保 shell 与 shell_job 成对存在，
// 避免只注册了 shell 导致超时转后台后模型无法跟进。
func TestShellAndJobPaired(t *testing.T) {
	cat := toolCatalog(nil)
	var hasShell, hasJob bool
	for _, m := range cat {
		switch m.name {
		case "shell":
			hasShell = true
		case "shell_job":
			hasJob = true
		}
	}
	if hasShell != hasJob {
		t.Errorf("shell 与 shell_job 必须成对注册（shell=%v, shell_job=%v）", hasShell, hasJob)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
