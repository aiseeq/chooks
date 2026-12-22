// Package questioncheck — судья-модель для проверок хуков: вызов одобренной
// модели через её CLI (CLIJudge), выдержки из журнала реплик пользователя и
// сверка сообщения агента с его словами (said-bench), журнал срабатываний.
// Имя — от снятой 07.11 проверки вопросов (question-check), из которой это
// выросло
package questioncheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/chooks/internal/hookctx"
)

var errNoRequest = errors.New("hook request is missing")

// Usage — токены вызова: по ним итог недели считает цену по ценам модели
type Usage struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens  int `json:"cache_write_tokens,omitempty"`
	OutputTokens      int `json:"output_tokens"`
}

// CLIJudge зовёт модель через её CLI: opus — `claude -p` без инструментов и
// со своим системным промптом, sol и luna — `codex exec` в пустом каталоге
// без пользовательского конфига. Подписки те же, что у агентов
type CLIJudge struct {
	// Name — имя модели из Approved (opus, sol, luna)
	Name string
	// Approved — список одобренных моделей: id для CLI берётся оттуда
	Approved string
	// Effort — усилие рассуждения: high или xhigh (не ниже high)
	Effort string
	// Dir — пустой каталог запуска: в нём нет CLAUDE.md и AGENTS.md
	Dir string
	// Prompt — промпт судьи
	Prompt string
	// CodexHome — каталог учётки codex (CODEX_HOME) для вызова; пусто —
	// CODEX_HOME из env запроса или умолчание codex (~/.codex). Каталог берётся
	// как есть: вход и auth.json судья не трогает
	CodexHome string
	// OutputSchema — JSON-схема ответа; пусто — без схемы
	OutputSchema string
}

// Add — сумма токенов двух вызовов
func (u Usage) Add(other Usage) Usage {
	return Usage{InputTokens: u.InputTokens + other.InputTokens, CachedInputTokens: u.CachedInputTokens + other.CachedInputTokens,
		CacheWriteTokens: u.CacheWriteTokens + other.CacheWriteTokens, OutputTokens: u.OutputTokens + other.OutputTokens}
}

// Model — имя модели для журнала
func (j CLIJudge) Model() string {
	return j.Name + "/" + j.Effort
}

// Ask отдаёт модели промпт и случай и возвращает её ответ как есть. Это
// единственная дверь к модели: значения секретов скрываются здесь для любого
// входа, у моделей кроме opus текст уходит другому поставщику. Отказ модели
// (кредиты, квота, темп, вход) — *oneshot.Refusal с полным текстом: его
// классифицирует выбор учётки (worker account pick --why)
func (j CLIJudge) Ask(ctx context.Context, input string) (string, Usage, error) {
	if j.Prompt == "" {
		return "", Usage{}, fmt.Errorf("judge %s has no prompt", j.Model())
	}
	input, _ = secretmask.Mask(input)
	request, ok := hookctx.Request(ctx)
	if !ok {
		return "", Usage{}, errNoRequest
	}
	ask := oneshot.Request{Model: j.Name, Effort: j.Effort, System: j.Prompt, Input: input, Schema: j.OutputSchema, Dir: j.Dir,
		Env: request.Env, Run: runTracked, Approved: j.Approved, CodexHome: j.CodexHome}
	name := "claude"
	if j.Codex() {
		// Промпт codex — в тексте запроса: на таком входе судьи замерены
		name, ask.System = "codex", ""
		ask.Input = j.Prompt + "\n\nКоманд не запускай и файлов не читай: всё нужное ниже.\n\n" + input
	}
	var err error
	if ask.CLI, err = judgeExecutable(ctx, name); err != nil {
		return "", Usage{}, err
	}
	res, err := oneshot.Ask(ctx, ask)
	usage := Usage{InputTokens: int(res.Usage.Input), CachedInputTokens: int(res.Usage.CacheRead),
		CacheWriteTokens: int(res.Usage.CacheWrite), OutputTokens: int(res.Usage.Output)}
	if err != nil {
		return "", usage, fmt.Errorf("judge %s: %w", j.Model(), err)
	}
	return res.Text, usage, nil
}

// Codex — судья зовёт codex exec: ему нужна учётка codex (CodexHome)
func (j CLIJudge) Codex() bool {
	return j.Name != "opus"
}

// judgeExecutable — путь CLI судьи по PATH запроса
func judgeExecutable(ctx context.Context, name string) (string, error) {
	if request, ok := hookctx.Request(ctx); ok {
		path, err := request.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("%s failed: %w: ", name, err)
		}
		return path, nil
	}
	return "", errNoRequest
}

// RunTool запускает name из PATH запроса с env запроса, как судью: своей
// группой, которую убивает отмена контекста и SIGTERM хука. stdout
// возвращается и при ошибке: в нём бывает причина отказа; ошибка несёт хвост
// stderr и код выхода (*exec.ExitError)
func RunTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	path, err := judgeExecutable(ctx, name)
	if err != nil {
		return nil, err
	}
	request, _ := hookctx.Request(ctx)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Args[0] = name
	cmd.Env = toolEnv(request.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := proc.CancelByStop(cmd, 0, syscall.SIGKILL); err != nil {
		return nil, fmt.Errorf("%s: prepare the stop: %w", name, err)
	}
	// Потомок вне группы мог бы держать stdout: без WaitDelay хук ждал бы его
	// и выходил за свой таймаут
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runTracked(cmd); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s failed: %w: %s", name, err, Excerpt(strings.TrimSpace(stderr.String()), 300))
	}
	return stdout.Bytes(), nil
}

// toolEnv — окружение инструмента без признаков сессии-родителя: вложенный
// claude иначе принял бы чужое имя сессии и CLAUDE_PID. Судье их убирает
// oneshot
func toolEnv(source []string) []string {
	return slices.DeleteFunc(slices.Clone(source), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"CLAUDE_CODE_SESSION_NAME", "CLAUDE_PID", "CLAUDE_CODE_SESSION_ID", "CLAUDECODE"}, name)
	})
}

// judgeGroups — группы процессов запущенных судей: по SIGTERM хука
// KillJudgeGroups убивает их до выхода процесса, иначе судья в своей группе
// пережил бы хук (ревью Terra 5ec62fa, п. 1)
var judgeGroups = struct {
	sync.Mutex
	commands    map[*exec.Cmd]bool
	terminating bool
}{commands: map[*exec.Cmd]bool{}}

// runTracked запускает cmd с учётом его группы и ждёт конца, как cmd.Run
func runTracked(cmd *exec.Cmd) error {
	judgeGroups.Lock()
	if judgeGroups.terminating {
		judgeGroups.Unlock()
		return fmt.Errorf("hook is terminating, judge not started")
	}
	if err := cmd.Start(); err != nil {
		judgeGroups.Unlock()
		return fmt.Errorf("start judge command: %w", err)
	}
	judgeGroups.commands[cmd] = true
	judgeGroups.Unlock()
	err := cmd.Wait()
	judgeGroups.Lock()
	delete(judgeGroups.commands, cmd)
	judgeGroups.Unlock()
	return err
}

// KillJudgeGroups убивает группы всех идущих судей и запрещает новые: его
// зовёт обработчик SIGTERM CLI-хука перед выходом. Возвращает число групп
func KillJudgeGroups(warn func(string, ...any)) int {
	judgeGroups.Lock()
	defer judgeGroups.Unlock()
	judgeGroups.terminating = true
	commands := slices.Collect(maps.Keys(judgeGroups.commands))
	slices.SortFunc(commands, func(a, b *exec.Cmd) int { return a.Process.Pid - b.Process.Pid })
	for _, cmd := range commands {
		pid := cmd.Process.Pid
		if _, err := proc.StopChild(pid, 0, func() error { return syscall.Kill(-pid, syscall.SIGKILL) }); err != nil {
			if warn != nil {
				warn("questioncheck: failed to stop judge process group", "pid", pid, "error", err)
			}
		}
	}
	return len(judgeGroups.commands)
}
