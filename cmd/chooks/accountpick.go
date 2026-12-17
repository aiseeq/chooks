package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// workerPicker — выбор учётки codex у worker (llmark, README worker, «Выбор
// учётки Codex»): правило одно на все вызовы codex, у хука своего нет
// (пользователь 16.12 21:50 CET, tl 0feabd7d:6076: «любой механизм должен
// быть реалиован только в одном месте»)
type workerPicker struct {
	// For — срок использования учётки (--for): бюджет вызова судьи
	For time.Duration
}

// workerPick — ответ worker account pick --json
type workerPick struct {
	Account   string `json:"account"`
	CodexHome string `json:"codex_home"`
	Accounts  []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"accounts"`
}

func (p workerPicker) Pick(ctx context.Context) (claimcheck.Account, error) {
	return p.run(ctx)
}

func (p workerPicker) Out(ctx context.Context, name, why string) (claimcheck.Account, error) {
	return p.run(ctx, "--out", name, "--why", why)
}

// run зовёт worker account pick: код 0 — учётка, код 1 — годной нет
// (ErrNoAccount с причинами по учёткам), иначе — сбой выбора
func (p workerPicker) run(ctx context.Context, extra ...string) (claimcheck.Account, error) {
	args := append([]string{"account", "pick", "--json", "--for", p.For.String()}, extra...)
	out, err := questioncheck.RunTool(ctx, "worker", args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		var pick workerPick
		if jsonErr := json.Unmarshal(out, &pick); jsonErr != nil {
			return claimcheck.Account{}, fmt.Errorf("%w: worker account pick: %s", claimcheck.ErrNoAccount, questioncheck.Excerpt(strings.TrimSpace(string(out)), 300))
		}
		reasons := make([]string, 0, len(pick.Accounts))
		for _, a := range pick.Accounts {
			reasons = append(reasons, strings.TrimSpace(a.Name+": "+a.Status+" "+a.Reason))
		}
		return claimcheck.Account{}, fmt.Errorf("%w: %s", claimcheck.ErrNoAccount, strings.Join(reasons, "; "))
	}
	if err != nil {
		return claimcheck.Account{}, fmt.Errorf("worker account pick: %w", err)
	}
	var pick workerPick
	if err := json.Unmarshal(out, &pick); err != nil {
		return claimcheck.Account{}, fmt.Errorf("worker account pick output: %w", err)
	}
	if pick.Account == "" || pick.CodexHome == "" {
		return claimcheck.Account{}, fmt.Errorf("worker account pick output has no account: %s", questioncheck.Excerpt(strings.TrimSpace(string(out)), 300))
	}
	return claimcheck.Account{Name: pick.Account, Home: pick.CodexHome}, nil
}
