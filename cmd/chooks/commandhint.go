package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/nighthint"
	"github.com/aiseeq/chooks/internal/tools"
)

// wideSearchHintTool — ключ в config.yaml; без ключа включено, действует
// там, куда settings.json направляет PreToolUse (Bash, Monitor)
const wideSearchHintTool = "wide_search_hint"

// grepRepeatHintTool — ключ в config.yaml; без ключа включено, действует там
// же, где wide_search_hint
const grepRepeatHintTool = "grep_repeat_hint"

// commandHint — разовая подсказка модели по тексту команды. Вызов не
// прерывается
type commandHint struct {
	tool string // ключ в config.yaml
	dir  string // каталог отметок: у каждой подсказки свой
	find func(command, cwd, home string, codexRoots []string) (string, error)
}

// commandHints — подсказки в порядке выдачи
var commandHints = []commandHint{
	{wideSearchHintTool, "wide-search-hint", func(command, cwd, home string, codexRoots []string) (string, error) {
		walk, err := tools.WideSearch(command, cwd, home, codexRoots)
		if err != nil || walk == "" {
			return "", err
		}
		return walk + ": " + tools.WideSearchHintText, nil
	}},
	{grepRepeatHintTool, "grep-repeat-hint", func(command, cwd, _ string, codexRoots []string) (string, error) {
		return tools.LongGrepRepeat(command, cwd, codexRoots)
	}},
}

// commandHintContext — подсказки на команду, по строке на каждую. Пустая
// строка — подсказок нет; сбой одной другую не гасит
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
	home, err := hookctx.UserHomeDir(ctx)
	if err != nil {
		return "", fmt.Errorf("home unknown: %w", err)
	}
	var texts []string
	var errs []error
	// Сбой списка подсказок не гасит: годные папки приходят вместе с ошибкой
	codexRoots, err := tools.CodexRoots(home)
	if err != nil {
		errs = append(errs, err)
	}
	for _, h := range commandHints {
		if tool, exists := config.Tools[h.tool]; exists && !tool.Enabled {
			continue
		}
		text, err := h.find(toolInput.Command, input.CWD, home, codexRoots)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if text != "" && h.firstTime(ctx, input, logger) {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n"), errors.Join(errs...)
}

// firstTime — подсказки в этой сессии ещё не было, у суб-агента — за его
// работу. Отметить негде — показываем: повтор дешевле потери
func (h commandHint) firstTime(ctx context.Context, input *core.ToolInput, logger core.Logger) bool {
	req, ok := hookctx.Request(ctx)
	if !ok || input.SessionID == "" {
		return true
	}
	state, err := req.StateDir()
	if err != nil {
		logger.Warn("command hint state unavailable", "hint", h.tool, "session", input.SessionID, "agent_id", input.AgentID, "error", err)
		return true
	}
	store := nighthint.Store{Dir: filepath.Join(state, h.dir), Context: ctx}
	first, err := store.MarkOnce(input.SessionID, input.AgentID)
	if err != nil {
		logger.Warn("command hint state failed", "hint", h.tool, "session", input.SessionID, "agent_id", input.AgentID, "error", err)
		return true
	}
	if !first {
		return false
	}
	if err := store.Sweep(time.Now()); err != nil {
		logger.Warn("command hint stale records not swept", "hint", h.tool, "error", err)
	}
	logger.Info("command hint", "hint", h.tool, "session", input.SessionID)
	return true
}
