package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/aiseeq/chooks/internal/accounts"
	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/textcheck"
	"github.com/aiseeq/chooks/internal/unsentcheck"
)

// Коды выхода text-check
const (
	exitTextFindings = 1
	exitTextError    = 2
)

// envSessionID — сессия, из которой агент зовёт команду
const envSessionID = "CLAUDE_CODE_SESSION_ID"

// newTextCheckCmd — проверка текста для людей до показа: всё, из-за чего Stop-хуки
// вернули бы ответ после него
func newTextCheckCmd(exitCode *int) *cobra.Command {
	var confirmed []string
	cmd := &cobra.Command{
		Use:   "text-check <файл|-> [--confirmed '1 — чем и когда проверено']...",
		Short: "Проверить текст для людей до того, как его увидит пользователь",
		Long: `Файл — фрагмент ответа, каким его увидит пользователь: над текстом «ТЕКСТ
ПРОВЕРЕН: <адресат>», каждый абзац отдельной строкой в обратных кавычках, под
ним «Проверил: <id агента>». Текстов бывает несколько.

Проверяет: утверждения без проверки в этой сессии (судья claim-stop), время
позже текущего, похожее отправленное сообщение, строки, которых не видел агент
из «Проверил». Замечания печатает одним списком с номерами. Верное подтверждают
той же командой с --confirmed на каждый номер, после правки текста проверяют
заново. Прошедший текст Stop-хуки не возвращают, пока он не изменился и не
отправлен.

Код выхода 0 — показывать, 1 — есть замечания, 2 — не проверено.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			answer, err := readDraft(cmd.InOrStdin(), args[0])
			if err != nil {
				*exitCode = exitTextError
				return err
			}
			report, err := runTextCheck(cmd.Context(), commandConfigPath(cmd), answer, confirmed)
			if err != nil {
				*exitCode = exitTextError
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), report.Message())
			if !report.IsPassed() {
				*exitCode = exitTextFindings
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&confirmed, "confirmed", nil, "подтверждение замечания прошлого запуска: номер и чем проверено; на каждое своё")
	return cmd
}

func runTextCheck(ctx context.Context, configPath, answer string, confirmed []string) (textcheck.Report, error) {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return textcheck.Report{}, fmt.Errorf("hook request is missing")
	}
	session := request.Getenv(envSessionID)
	if session == "" {
		return textcheck.Report{}, fmt.Errorf("%s пуст: команду зовёт агент из своей сессии", envSessionID)
	}
	transcript, err := sessionTranscript(request, session)
	if err != nil {
		return textcheck.Report{}, err
	}
	config, err := core.LoadConfigForRequest(configPath, request)
	if err != nil {
		return textcheck.Report{}, fmt.Errorf("failed to load config: %w", err)
	}
	logger, err := newRequestLogger(config.Logger, request, nil)
	if err != nil {
		return textcheck.Report{}, fmt.Errorf("failed to create logger: %w", err)
	}
	defer logger.Close()
	budget := claimStopBudget
	if deps := claimDepsOf(ctx); deps.stopBudget > 0 {
		budget = deps.stopBudget
	}
	hook, err := newClaimHook(ctx, outboundConfig(config), logger, budget)
	if err != nil {
		return textcheck.Report{}, err
	}
	state, err := request.StateDir()
	if err != nil {
		return textcheck.Report{}, err
	}
	passed, err := claimcheck.ReadPassed(state, session)
	if err != nil {
		return textcheck.Report{}, err
	}
	now := request.Now()
	var stale error
	check := textcheck.Check{Hook: hook, Session: session, Transcript: transcript, Name: sessionNameOf(ctx, logger), Now: now,
		Sent: func(answer string) ([]string, error) {
			reasons, err := unsentcheck.SentBefore(unsentcheck.Event{LastMessage: answer, Letters: lettersPath(state), Passed: passed, Now: now, Location: request.Location(),
				LoadSent: func() ([]unsentcheck.SentMessage, error) {
					sent, fresh, err := sentNow(ctx, request)
					stale = fresh
					return sent, err
				}})
			if errors.Is(err, errNoReddy) {
				// Сверять не с чем и у Stop
				return nil, nil
			}
			return reasons, errors.Join(err, stale)
		}}
	report, err := check.Run(ctx, answer, confirmed)
	logger.Info("text check", "session", session, "findings", len(report.Findings), "partial", report.Partial, "passed", err == nil && report.IsPassed(), "error", err)
	return report, err
}

// textSentBudget — срок reddy sent с сетью: 27 с на замере
const textSentBudget = 90 * time.Second

// sentNow — отправленное по эту минуту: у хука на сеть времени нет, а кэш отстаёт. Без
// сети — кэш, и stale говорит почему
func sentNow(ctx context.Context, request hookctx.Context) (sent []unsentcheck.SentMessage, stale, err error) {
	path, err := reddyPath(request)
	if err != nil {
		return nil, nil, err
	}
	sent, stale = runReddySent(ctx, request, path, textSentBudget)
	if stale == nil {
		return sent, nil, nil
	}
	sent, err = runReddySent(ctx, request, path, textSentBudget, "--offline")
	return sent, fmt.Errorf("сверено по кэшу, без последних сообщений: %w", stale), err
}

// sessionTranscript — транскрипт сессии: папку проекта команда не знает, её каталог
// бывает другим
func sessionTranscript(request hookctx.Context, session string) (string, error) {
	paths, err := accounts.DefaultPaths(request)
	if err != nil {
		return "", err
	}
	if session != filepath.Base(session) {
		return "", fmt.Errorf("bad session id %q", session)
	}
	found, err := filepath.Glob(filepath.Join(paths.ClaudeDir, "projects", "*", session+".jsonl"))
	if err != nil {
		return "", fmt.Errorf("find session transcript: %w", err)
	}
	if len(found) != 1 {
		return "", fmt.Errorf("транскриптов сессии %s: %d, нужен один", session, len(found))
	}
	return found[0], nil
}
