package main

import (
	"encoding/json"
	"fmt"

	"github.com/aiseeq/chooks/internal/core"
)

// webFetchEffortTool — ключ в config.yaml; без ключа включено
const webFetchEffortTool = "webfetch_effort"

// webFetchEffort — усилие, которое получает вызов web-fetch без своего: по
// умолчанию встроенный web-fetch работает на medium, а общий CLAUDE.md требует
// не ниже high (слово пользователя 13.12.2026, тикет web-fetch-effort-hook)
const webFetchEffort = "high"

// rewriteWebFetchEffort дописывает усилие high в вызов Agent с subagent_type
// web-fetch без усилия (поля effort нет, оно null или пустое); явное усилие и
// другие агенты не трогает. nil — подменять нечего
func rewriteWebFetchEffort(input *core.ToolInput, config *core.Config) (map[string]any, error) {
	if tool, exists := config.Tools[webFetchEffortTool]; exists && !tool.Enabled {
		return nil, nil
	}
	if input.ToolName != "Agent" {
		return nil, nil
	}
	var toolInput map[string]any
	if err := json.Unmarshal(input.ToolInput, &toolInput); err != nil {
		return nil, fmt.Errorf("tool input unreadable: %w", err)
	}
	if toolInput["subagent_type"] != "web-fetch" {
		return nil, nil
	}
	if effort, _ := toolInput["effort"].(string); effort != "" {
		return nil, nil
	}
	toolInput["effort"] = webFetchEffort
	return toolInput, nil
}
