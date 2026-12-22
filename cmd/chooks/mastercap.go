package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// masterCapTool — ключ в config.yaml; без ключа включено. Общий предел
// бойцов и суб-агентов мастера: слово пользователя 20.12 11:15 CET (tl
// 0feabd7d:16347) «следует ограничить число бойцов/тредов 4-мя по дефолту»;
// счёт и брони ведёт worker (тикет master-cap-agent-hook, llmark
// master-cap-joint-count-1221)
const masterCapTool = "master_cap"

// masterCapBudget — свой срок worker cap-check: --timeout хука (5 с) остаётся
// прочим проверкам, вместе они укладываются в 15 с таймаута pre-tool-use в
// settings.json. Переменная — для теста срока
var masterCapBudget = 8 * time.Second

// masterCapDenyCode — код worker cap-check «предел занят»
const masterCapDenyCode = 5

// masterCap — решение по вызову Agent: Deny — отказ с текстом worker, Warn —
// вызов проходит, но проверка не удалась
type masterCap struct{ Deny, Warn string }

// checkMasterCap спрашивает worker, есть ли у мастера место для суб-агента.
// Хук идёт в демоне chooks serve: worker получает env запроса и владельца
// по CLAUDE_PID, а не по своим предкам. Сбой проверки (нет worker, иной
// код, срок) вызов не останавливает: второй предел —
// CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS. Тень worker не зовёт: он бронирует
// место, это внешний эффект
func checkMasterCap(ctx context.Context, input *core.ToolInput, config *core.Config, logger core.Logger) masterCap {
	if tool, exists := config.Tools[masterCapTool]; exists && !tool.Enabled {
		return masterCap{}
	}
	if input.ToolName != "Agent" {
		return masterCap{}
	}
	if capture := shadowCaptureFrom(ctx); capture != nil && capture.dry {
		capture.mu.Lock()
		defer capture.mu.Unlock()
		capture.missing = append(capture.missing, "master cap")
		return masterCap{}
	}
	return askMasterCap(ctx, input, logger)
}

// askMasterCap — сам вызов worker cap-check
func askMasterCap(ctx context.Context, input *core.ToolInput, logger core.Logger) masterCap {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), masterCapBudget)
	defer cancel()
	cmd, err := capCheckCommand(ctx, input)
	if err != nil {
		return masterCapFailure(logger, input, err)
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err = cmd.Run()
	text := strings.TrimSpace(output.String())
	var exit *exec.ExitError
	switch {
	case err == nil:
		logger.Info("master cap: place", "session", input.SessionID, "tool_use_id", input.ToolUseID)
		return masterCap{}
	case ctx.Err() != nil:
		return masterCapFailure(logger, input, fmt.Errorf("worker cap-check не ответил за %s", masterCapBudget))
	case errors.As(err, &exit) && exit.ExitCode() == masterCapDenyCode:
		logger.Info("master cap: denied", "session", input.SessionID, "tool_use_id", input.ToolUseID)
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

// capCheckCommand — вызов worker cap-check со средой запроса. Группа процессов
// своя: по сроку убиваются и потомки worker
func capCheckCommand(ctx context.Context, input *core.ToolInput) (*exec.Cmd, error) {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return nil, errors.New("hook request is missing")
	}
	var call struct {
		SubagentType string `json:"subagent_type"`
	}
	if err := json.Unmarshal(input.ToolInput, &call); err != nil {
		return nil, fmt.Errorf("tool input unreadable: %w", err)
	}
	path, err := request.LookPath("worker")
	if err != nil {
		return nil, err
	}
	pid := request.Getenv("CLAUDE_PID")
	if pid == "" {
		return nil, errors.New("CLAUDE_PID is missing")
	}
	cmd := exec.CommandContext(ctx, path, "cap-check", "--tool-use-id", input.ToolUseID, "--agent-type", call.SubagentType, "--claude-pid", pid)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := proc.CancelByStop(cmd, 0, syscall.SIGKILL); err != nil {
		return nil, fmt.Errorf("prepare the stop: %w", err)
	}
	cmd.Env = append([]string{}, request.Env...)
	cmd.Dir = request.ChildDir()
	cmd.WaitDelay = time.Second
	return cmd, nil
}

func masterCapFailure(logger core.Logger, input *core.ToolInput, err error) masterCap {
	logger.Warn("master cap not checked, call let through", "session", input.SessionID, "error", err)
	return masterCap{Warn: "Предел бойцов и суб-агентов мастера не проверен (worker cap-check: " + err.Error() + "); суб-агент запущен без него."}
}
