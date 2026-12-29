package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/nighthint"
	"github.com/aiseeq/chooks/internal/tools"
)

// wideSearchHintTool — ключ в config.yaml; без ключа включено, действует
// там, куда settings.json направляет PreToolUse (Bash, Monitor)
const wideSearchHintTool = "wide_search_hint"

// wideSearchHintDir — каталог отметок «подсказка показана»
const wideSearchHintDir = "wide-search-hint"

// commandHintContext — разовая подсказка модели на обход большого дерева; вызов
// она не прерывает. Пустая строка — подсказки нет
func commandHintContext(ctx context.Context, input *core.ToolInput, config *core.Config, logger core.Logger) (string, error) {
	if input.ToolName != "Bash" && input.ToolName != "Monitor" {
		return "", nil
	}
	var toolInput struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input.ToolInput, &toolInput); err != nil {
		return "", fmt.Errorf("tool input unreadable: %w", err)
	}
	if tool, exists := config.Tools[wideSearchHintTool]; exists && !tool.Enabled {
		return "", nil
	}
	home, err := hookctx.UserHomeDir(ctx)
	if err != nil {
		return "", fmt.Errorf("home unknown: %w", err)
	}
	// Сбой списка подсказку не гасит: годные папки приходят вместе с ошибкой
	codexRoots, rootsErr := tools.CodexRoots(home)
	walk, err := tools.WideSearch(toolInput.Command, input.CWD, home, codexRoots)
	if err != nil || walk == "" || !firstWideSearchHint(ctx, input, logger) {
		return "", errors.Join(rootsErr, err)
	}
	return walk + ": " + tools.WideSearchHintText, rootsErr
}

// firstWideSearchHint — подсказки в этой сессии ещё не было, у суб-агента — за его
// работу. Отметить негде — показываем: повтор дешевле потери
func firstWideSearchHint(ctx context.Context, input *core.ToolInput, logger core.Logger) bool {
	req, ok := hookctx.Request(ctx)
	if !ok || input.SessionID == "" {
		return true
	}
	state, err := req.StateDir()
	if err != nil {
		logger.Warn("command hint state unavailable", "hint", wideSearchHintTool, "session", input.SessionID, "agent_id", input.AgentID, "error", err)
		return true
	}
	store := nighthint.Store{Dir: filepath.Join(state, wideSearchHintDir), Context: ctx}
	first, err := store.MarkOnce(input.SessionID, input.AgentID)
	if err != nil {
		logger.Warn("command hint state failed", "hint", wideSearchHintTool, "session", input.SessionID, "agent_id", input.AgentID, "error", err)
		return true
	}
	if !first {
		return false
	}
	if err := store.Sweep(time.Now()); err != nil {
		logger.Warn("command hint stale records not swept", "hint", wideSearchHintTool, "error", err)
	}
	logger.Info("command hint", "hint", wideSearchHintTool, "session", input.SessionID)
	return true
}
