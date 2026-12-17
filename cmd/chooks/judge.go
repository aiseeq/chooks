package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// newJudge — судья из списка одобренных моделей, запускаемый в пустом
// каталоге времени выполнения: там нет CLAUDE.md и AGENTS.md
func newJudge(model, effort string) (questioncheck.CLIJudge, error) {
	dir := filepath.Join(core.RuntimeDir(), "question-judge")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return questioncheck.CLIJudge{}, fmt.Errorf("create judge dir: %w", err)
	}
	return questioncheck.NewCLIJudge(model, effort, dir)
}

func newJudgeForRequest(model, effort string, request hookctx.Context) (questioncheck.CLIJudge, error) {
	dir := filepath.Join(request.RuntimeDir(), "question-judge")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return questioncheck.CLIJudge{}, fmt.Errorf("create judge dir: %w", err)
	}
	path := request.Path(hookctx.EnvModelsApproved)
	if path == "" {
		home := request.Path(hookctx.EnvHome)
		if home == "" {
			return questioncheck.CLIJudge{}, fmt.Errorf("cannot resolve home dir for the approved models list: $HOME is not defined")
		}
		path = filepath.Join(home, ".config", "models", "approved")
	}
	return questioncheck.NewCLIJudgeFromPath(model, effort, dir, path)
}

// stopBlockOutput — ответ Stop-хука, который не даёт ходу закончиться:
// агент получает reason и продолжает
type stopBlockOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// pickedJudge — судья стенда с учёткой codex от worker на каждый вызов, как у
// хука (claimcheck.AskAccount): своего выбора учётки у стендов нет
type pickedJudge struct {
	cli    questioncheck.CLIJudge
	picker claimcheck.Picker
}

// newPickedJudge — судья cli с учёткой от worker; perCall — предел одного
// вызова, он же срок учётки (--for). Судья не codex — без учётки
func newPickedJudge(cli questioncheck.CLIJudge, perCall time.Duration) pickedJudge {
	judge := pickedJudge{cli: cli}
	if cli.Codex() {
		judge.picker = workerPicker{For: perCall}
	}
	return judge
}

func (j pickedJudge) Model() string { return j.cli.Model() }

func (j pickedJudge) Ask(ctx context.Context, input string) (string, questioncheck.Usage, error) {
	answer, usage, _, err := claimcheck.AskAccount(ctx, codexAsker{judge: j.cli}, j.picker, input)
	return answer, usage, err
}
