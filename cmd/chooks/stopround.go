package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// stopCheckers — хуки Stop, после которых ход может продолжиться
var stopCheckers = []string{hookUnsentCheck, hookClaimStop, hookNightHint}

// stopStartWait — сколько хук stop ждёт начала проверок. Claude Code запускает их вместе
// с ним, поэтому весь срок уходит, только когда проверки нет в settings.json. Короче
// трёх секунд, которые хуку даны
const stopStartWait = time.Second

// runInStopRound выполняет хук события Stop. Человека зовёт тот из них, кто закончил
// последним, и только к пропущенному ответу: иначе звонок звучал бы, пока судья ещё
// смотрит текст, а к исправленному ответу молчал. Упавшую проверку страхует минутное
// напоминание Claude Code
func runInStopRound(ctx context.Context, hookType string, data []byte, isLost bool, config *core.Config, logger core.Logger, request hookctx.Context, terminated <-chan struct{},
	run func(context.Context, hookctx.Context) (int, error)) (int, error) {
	if hookType != hookStop && !slices.Contains(stopCheckers, hookType) {
		return run(ctx, request)
	}
	input := parseSessionInputForRequest(logger, hookType, data, &request)
	if input.SessionID == "" || input.AgentID != "" || input.HookEventName != core.EventStop {
		return run(ctx, request)
	}
	if printMode, err := core.PrintModeSessionIn(request.ProcFS(), request.Getenv("CLAUDE_PID")); err == nil && printMode {
		return run(ctx, request)
	}
	turn, err := core.BeginStop(ctx, request.RuntimeDir(), input.SessionID, answerKey(input), hookType, isLost)
	if err != nil {
		// Хуки не договорятся: stop звонит сам, как без раунда
		logger.Warn("stop round unavailable", "hook", hookType, "session", input.SessionID, "error", err)
		return run(ctx, request)
	}

	code := exitAllowed
	var runErr error
	outcome := core.StopPassed
	if hookType == hookStop {
		if err := turn.Await(ctx, stopCheckers, stopStartWait); err != nil {
			logger.Warn("stop round not read", "session", input.SessionID, "error", err)
		}
	} else {
		// Любой вывод проверки на Stop продолжает ход: это возврат или подсказка
		out := &usedWriter{Writer: request.Stdout}
		request.Stdout = out
		code, runErr = run(hookctx.WithRequest(ctx, request), request)
		if out.isUsed || code == exitBlocked {
			outcome = core.StopReturned
		}
	}
	if outcome == core.StopPassed && isCanceled(ctx, terminated) {
		outcome = core.StopCanceled
	}
	isMine, err := turn.End(ctx, outcome)
	if err != nil {
		logger.Warn("stop round not finished", "hook", hookType, "session", input.SessionID, "error", err)
		// Лишний звонок лучше пропущенного
		isMine = hookType == hookStop
	}
	if isMine {
		runSessionEventForRequest(ctx, core.EventStop, data, config, logger, &request)
	}
	return code, runErr
}

func isCanceled(ctx context.Context, terminated <-chan struct{}) bool {
	select {
	case <-terminated:
		return true
	default:
		return ctx.Err() != nil
	}
}

// answerKey — отпечаток ответа: у хуков одного события он один
func answerKey(input *core.ToolInput) string {
	sum := sha256.Sum256([]byte(strconv.FormatBool(input.StopHookActive) + "\n" + input.LastAssistantMessage))
	return hex.EncodeToString(sum[:])
}

// usedWriter помнит, писали ли в него
type usedWriter struct {
	io.Writer
	isUsed bool
}

func (w *usedWriter) Write(p []byte) (int, error) {
	w.isUsed = w.isUsed || len(p) > 0
	return w.Writer.Write(p)
}
