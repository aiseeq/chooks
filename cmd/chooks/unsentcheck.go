package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/unsentcheck"
)

const unsentCheckTool = "unsent_check"

// reddySentBudget — предел вызова reddy sent из кэша: замер 08.12 — 0,6 с, у
// хука всего 5 с
const reddySentBudget = 2 * time.Second

// lettersPath — память о показанных письмах
func lettersPath(stateDir string) string {
	return filepath.Join(stateDir, "unsent-check", "letters.json")
}

// runUnsentCheck — Stop-хук unsent-check: ответ «текст человеку не
// отправлен» без проверки отправленного в ходе не выпускается,
// а черновик, который пользователь уже отправил,
// не показывается как неотправленный. Сбой чтения
// транскрипта или кэша Reddy ход не держит: человек без ответа хуже
// непроверенного статуса, сбой остаётся в логе
func runUnsentCheck(ctx context.Context, input *core.ToolInput, config *core.Config, request hookctx.Context, logger core.Logger) {
	letters := ""
	var passed claimcheck.Passed
	if dir, err := request.StateDir(); err != nil {
		logger.Error("unsent check runs without shown letters", "session", input.SessionID, "error", err)
	} else {
		letters = lettersPath(dir)
		if passed, err = claimcheck.ReadPassed(dir, input.SessionID); err != nil {
			logger.Error("unsent check runs without passed texts", "session", input.SessionID, "error", err)
		}
	}
	result := unsentcheck.Run(unsentcheck.Event{
		TranscriptPath: input.TranscriptPath,
		AgentID:        input.AgentID,
		StopHookActive: input.StopHookActive,
		LastMessage:    input.LastAssistantMessage,
		SentOnly:       config.Tools[unsentCheckTool].SentOnly,
		LoadSent:       func() ([]unsentcheck.SentMessage, error) { return reddySent(ctx, request) },
		Letters:        letters,
		Passed:         passed,
		Now:            request.Now(),
		Location:       request.Location(),
	})
	if result.Failure != nil {
		logger.Error("unsent check failed", "session", input.SessionID, "claim", result.Claim, "block", result.Block, "error", result.Failure)
	}
	switch {
	case result.Block:
		logger.Info("unsent claim blocked stop", "session", input.SessionID, "claim", result.Claim, "sent_match", sentMatchLog(result.Sent))
		if err := json.NewEncoder(request.Stdout).Encode(stopBlockOutput{Decision: "block", Reason: result.Reason}); err != nil {
			logger.Warn("unsent check block not printed", "error", err)
		}
	case result.Skip != "":
		logger.Debug("unsent check skipped", "session", input.SessionID, "reason", result.Skip)
	case result.Claim != "" && result.Failure == nil:
		logger.Info("unsent claim let through, chat opened in turn", "session", input.SessionID, "claim", result.Claim)
	}
}

func sentMatchLog(m *unsentcheck.DraftMatch) string {
	if m == nil {
		return ""
	}
	return fmt.Sprintf("%s %s %.2f", m.Sent.Chat, m.Sent.Date.Format(time.RFC3339), m.Share)
}

// reddySent — отправленное пользователем за неделю из кэша Reddy, без сети:
// сеть у хука не укладывается в 5 с (онлайн 14 с, замер 04.12)
func reddySent(ctx context.Context, request hookctx.Context) ([]unsentcheck.SentMessage, error) {
	path, err := reddyPath(request)
	if err != nil {
		return nil, err
	}
	return reddySentCache.load(time.Now,
		func() (sentKey, error) { return reddySentKey(request, path) },
		func() ([]unsentcheck.SentMessage, error) {
			return runReddySent(ctx, request, path, reddySentBudget, "--offline")
		})
}

// prewarmReddySent — в демоне после пакета инструментов: кэш reddy sent
// обновляется в фоне, если база сменилась (агент прочёл чат через reddy, и
// следующий Stop с черновиком сверяет его). Запрос не ждёт: работа идёт
// после ответа, паника — строкой Error в лог демона (goRequest). В CLI кэш
// живёт один вызов — обновлять незачем. Срок — тот же reddySentBudget, что
// у Stop: Stop, пришедший во время обновления, ждёт mutex не дольше него.
// Горутина обновления — для теста; nil — обновление не начиналось
func prewarmReddySent(ctx context.Context, request hookctx.Context, logger core.Logger) *requestTask {
	if _, daemon := ctx.Value(daemonCallKey{}).(*daemonCall); !daemon {
		return nil
	}
	path, err := reddyPath(request)
	if err != nil {
		logger.Debug("reddy sent prewarm skipped", "error", err)
		return nil
	}
	background := context.WithoutCancel(ctx)
	task := goRequest(ctx, func() {
		started := time.Now()
		ran, err := reddySentCache.prewarm(time.Now,
			func() (sentKey, error) { return reddySentKey(request, path) },
			func() ([]unsentcheck.SentMessage, error) {
				return runReddySent(background, request, path, reddySentBudget, "--offline")
			})
		switch {
		case err != nil:
			logger.Warn("reddy sent prewarm failed", "error", err)
		case ran:
			logger.Info("reddy sent prewarmed", "elapsed_ms", time.Since(started).Milliseconds())
		}
	})
	task.leave()
	return task
}

// runReddySent — сам вызов reddy sent; с --offline — из кэша Reddy
func runReddySent(ctx context.Context, request hookctx.Context, path string, budget time.Duration, flags ...string) ([]unsentcheck.SentMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	args := append([]string{"sent", "--json"}, flags...)
	cmd := exec.CommandContext(ctx, path, append(args, "--since", fmt.Sprintf("%dh", int(unsentcheck.SentWindow.Hours())))...)
	cmd.Env = append([]string{}, request.Env...)
	cmd.Dir = request.ChildDir()
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("reddy sent: %w: %s", err, lastLine(stderr.Bytes()))
	}
	return unsentcheck.ParseSent(stdout.Bytes())
}

// lastLine — последняя непустая строка stderr: reddy пишет причину сбоя
// последней, выше — предупреждения о чатах без кэша
func lastLine(data []byte) string {
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	return string(lines[len(lines)-1])
}

var errNoReddy = errors.New("reddy not found")

// reddyPath — reddy из PATH, а без него — ~/bin/reddy: у фоновых claude -p
// PATH бывает урезан
func reddyPath(request hookctx.Context) (string, error) {
	if path, err := request.LookPath("reddy"); err == nil {
		return path, nil
	}
	if home := request.Path(hookctx.EnvHome); home != "" {
		path := filepath.Join(home, "bin", "reddy")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return "", errNoReddy
}
