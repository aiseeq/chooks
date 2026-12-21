package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// masterCapTool — ключ в config.yaml; без ключа включено. Общий предел
// бойцов и суб-агентов мастера: слово пользователя 20.12 11:15 CET (tl
// 0feabd7d:16347) «следует ограничить число бойцов/тредов 4-мя по дефолту»;
// счёт и брони ведёт worker (тикет master-cap-agent-hook, llmark
// master-cap-joint-count-1221)
const masterCapTool = "master_cap"

// masterCapBudget — срок worker cap-check; таймаут хука pre-tool-use в
// settings.json — 15 с. Переменная — для теста срока
var masterCapBudget = 10 * time.Second

// masterCapDenyCode — код worker cap-check «предел занят»
const masterCapDenyCode = 5

// masterCap — решение по вызову Agent: Deny — отказ с текстом worker, Warn —
// вызов проходит, но проверка не удалась
type masterCap struct {
	Deny string `json:"deny,omitempty"`
	Warn string `json:"warn,omitempty"`
}

// checkMasterCap спрашивает worker, есть ли у мастера место для суб-агента.
// Хук идёт в демоне chooks serve: worker получает env запроса и владельца
// по CLAUDE_PID, а не по своим предкам. Сбой проверки (нет worker, иной
// код, срок) вызов не останавливает: второй предел —
// CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS. Тень: worker бронирует место, это
// внешний эффект — CLI записывает ответ, демон отвечает записанным
func checkMasterCap(ctx context.Context, input *core.ToolInput, config *core.Config, logger core.Logger) masterCap {
	if tool, exists := config.Tools[masterCapTool]; exists && !tool.Enabled {
		return masterCap{}
	}
	if input.ToolName != "Agent" {
		return masterCap{}
	}
	capture := shadowCaptureFrom(ctx)
	if capture != nil && capture.dry {
		return capture.masterCapReplay()
	}
	answer := askMasterCap(ctx, input, logger)
	if capture != nil {
		capture.recordMasterCap(answer)
	}
	return answer
}

// askMasterCap — сам вызов worker cap-check
func askMasterCap(ctx context.Context, input *core.ToolInput, logger core.Logger) masterCap {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return masterCapFailure(logger, input, errors.New("hook request is missing"))
	}
	var call struct {
		SubagentType string `json:"subagent_type"`
	}
	if err := json.Unmarshal(input.ToolInput, &call); err != nil {
		return masterCapFailure(logger, input, fmt.Errorf("tool input unreadable: %w", err))
	}
	path, err := request.LookPath("worker")
	if err != nil {
		return masterCapFailure(logger, input, err)
	}
	args := []string{"cap-check", "--tool-use-id", input.ToolUseID, "--agent-type", call.SubagentType}
	if pid := request.Getenv("CLAUDE_PID"); pid != "" {
		args = append(args, "--claude-pid", pid)
	}
	ctx, cancel := context.WithTimeout(ctx, masterCapBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append([]string{}, request.Env...)
	cmd.Dir = request.ChildDir()
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err = cmd.Run()
	text := strings.TrimSpace(output.String())
	var exit *exec.ExitError
	switch {
	case err == nil:
		logger.Info("master cap: place", "session", input.SessionID, "agent_type", call.SubagentType)
		return masterCap{}
	case ctx.Err() != nil:
		return masterCapFailure(logger, input, fmt.Errorf("worker cap-check не ответил за %s", masterCapBudget))
	case errors.As(err, &exit) && exit.ExitCode() == masterCapDenyCode:
		logger.Info("master cap: denied", "session", input.SessionID, "agent_type", call.SubagentType)
		if text == "" {
			text = "worker cap-check: предел бойцов и суб-агентов мастера занят"
		}
		return masterCap{Deny: text}
	}
	if text != "" {
		err = fmt.Errorf("%w: %s", err, text)
	}
	return masterCapFailure(logger, input, err)
}

func masterCapFailure(logger core.Logger, input *core.ToolInput, err error) masterCap {
	logger.Warn("master cap not checked, call let through", "session", input.SessionID, "error", err)
	return masterCap{Warn: "Предел бойцов и суб-агентов мастера не проверен (worker cap-check: " + err.Error() + "); суб-агент запущен без него."}
}

// recordMasterCap — CLI под тенью запоминает ответ worker для записи
func (c *shadowCapture) recordMasterCap(answer masterCap) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.masterCap = &answer
}

// masterCapReplay — демон отвечает тем, что получил CLI; ответа нет в
// записи — тень его не сравнит (missing), вызов проходит
func (c *shadowCapture) masterCapReplay() masterCap {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.masterCap == nil {
		c.missing = append(c.missing, "master cap")
		return masterCap{}
	}
	return *c.masterCap
}
