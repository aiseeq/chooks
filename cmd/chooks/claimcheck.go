package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/desktop"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/marks"
	"github.com/aiseeq/chooks/internal/questioncheck"
	"github.com/aiseeq/chooks/internal/tools"
	"github.com/aiseeq/chooks/internal/tools/notifier"
	"github.com/aiseeq/chooks/internal/understandcheck"
)

// claimCheckTool — ключ в config.yaml. Отсутствие ключа — включено: ответы
// включает строка claim-stop в settings.json, письма — строка understand-check
const claimCheckTool = "claim_check"

// Судья claim-check использует модель luna/high и промпт v3.
const (
	claimModel  = "luna"
	claimEffort = "high"
)

// Бюджеты судьи вместе с ожиданием места: ответ — 100 с при таймауте
// claim-stop в settings 120 с, письмо — 75 с при таймауте understand-check
// 90 с (configs/claim-check-hooks.json)
const (
	claimStopBudget = 100 * time.Second
	claimSendBudget = 75 * time.Second
)

// claimDepsKey — ключ ctx запроса с claimDeps: тест подставляет судей,
// уведомление и сроки одному запросу
type claimDepsKey struct{}

// claimDeps — подмена для claim-check и understand-check одного запроса;
// пустое поле — настоящее
type claimDeps struct {
	judge            claimcheck.Asker
	understand       understandcheck.Asker
	notify           func(title, message string) error
	stopBudget       time.Duration
	sendBudget       time.Duration
	understandBudget time.Duration
	slots            int
}

func claimDepsOf(ctx context.Context) claimDeps {
	deps, _ := ctx.Value(claimDepsKey{}).(claimDeps)
	return deps
}

func claimEnabled(config *core.Config) bool {
	tool, exists := config.Tools[claimCheckTool]
	return !exists || tool.Enabled
}

// codexAsker — CLIJudge с учёткой вызова: CODEX_HOME — каталог учётки
type codexAsker struct{ judge questioncheck.CLIJudge }

func (a codexAsker) Model() string { return a.judge.Model() }

func (a codexAsker) Ask(ctx context.Context, account, input string) (string, questioncheck.Usage, error) {
	judge := a.judge
	judge.CodexHome = account
	return judge.Ask(ctx, input)
}

// brokenJudge — судья, который не собрался: его ошибка — сбой судьи в
// журнале, а проверка меток времени идёт без него
type brokenJudge struct{ err error }

func (brokenJudge) Model() string { return claimModel + "/" + claimEffort }

func (j brokenJudge) Ask(context.Context, string, string) (string, questioncheck.Usage, error) {
	return "", questioncheck.Usage{}, j.err
}

// newClaimJudge — судья codex с промптом и схемой ответа версии prompt
func newClaimJudge(request hookctx.Context, prompt string) (claimcheck.Asker, error) {
	cli, err := newJudgeForRequest(claimModel, claimEffort, request)
	if err != nil {
		return nil, err
	}
	cli.Prompt = claimcheck.PromptText(prompt)
	cli.OutputSchema = claimSchema(prompt)
	return codexAsker{judge: cli}, nil
}

// newClaimHook собирает проверку с путями запроса
func newClaimHook(ctx context.Context, config *core.Config, logger core.Logger, budget time.Duration) (claimcheck.Hook, error) {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return claimcheck.Hook{}, fmt.Errorf("hook request is missing")
	}
	stateDir, err := request.StateDir()
	if err != nil {
		return claimcheck.Hook{}, err
	}
	slotDir := filepath.Join(request.RuntimeDir(), "claimcheck")
	deps := claimDepsOf(ctx)
	prompt := config.Tools[claimCheckTool].Prompt
	var picker claimcheck.Picker = workerPicker{For: budget}
	judge := deps.judge
	if judge != nil {
		picker = nil // судья теста: учётка не нужна
	} else {
		judge, err = newClaimJudge(request, prompt)
		if err != nil {
			// судья не собрался: учётка ему не нужна, worker не зовётся
			judge, picker = brokenJudge{err}, nil
		}
	}
	notify := deps.notify
	if notify == nil {
		notify = func(title, message string) error { return claimAlert(request, title, message) }
	}
	return claimcheck.Hook{
		Judge:     judge,
		Prompt:    prompt,
		Picker:    picker,
		StateDir:  stateDir,
		WorkerDir: filepath.Join(filepath.Dir(stateDir), "worker"),
		SlotDir:   slotDir,
		Slots:     deps.slots,
		Budget:    budget,
		LateMarks: marks.Late,
		Now:       func() time.Time { return time.Now().In(request.Location()) },
		Warn:      logger.Warn,
		Notify:    notify,
	}, nil
}

// claimSchema — схема ответа судьи по версии промпта
func claimSchema(version string) string {
	switch version {
	case "v6", "v8", "v8t", "v9", claimcheck.PromptOutbound:
		return string(claimcheck.SchemaV6)
	case "v7":
		return string(claimcheck.SchemaV7)
	}
	return string(claimcheck.Schema)
}

// claimAlert — уведомление на рабочий стол о сбоях судьи подряд, в фоне
func claimAlert(request hookctx.Context, title, message string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to locate own executable: %w", err)
	}
	return desktop.DeliverInBackgroundForRequest(executable, notifier.WatchCommand, warningAlert(title, message), request)
}

// warningAlert — предупреждение chooks на рабочий стол: сбои судьи
// claim-check, уход хуков мимо демона
func warningAlert(title, message string) desktop.Alert {
	return desktop.Alert{Title: title, Message: message, AppName: "chooks", Icon: "dialog-warning",
		Urgency: desktop.UrgencyNormal, Desktop: true}
}

// sessionNameOf — имя сессии Claude Code по CLAUDE_PID, только для журнала
func sessionNameOf(ctx context.Context, logger core.Logger) string {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return ""
	}
	pid := request.Getenv("CLAUDE_PID")
	home := request.Path(hookctx.EnvHome)
	if pid == "" || home == "" {
		return ""
	}
	name, err := questioncheck.SessionName(filepath.Join(home, ".claude"), pid)
	if err != nil {
		logger.Debug("claim check session name unknown", "pid", pid, "error", err)
		return ""
	}
	return name
}

// runClaimStop — Stop-хук claim-stop: текст для людей под пометкой черновика или проверенного с
// утверждением без проверки не заканчивает ход, агент получает флаг. Метки
// времени сверяются в каждом ответе, без судьи. Сбой судьи ход не держит
func runClaimStop(ctx context.Context, data []byte, config *core.Config, logger core.Logger, out io.Writer) {
	if !claimEnabled(config) {
		return
	}
	request, ok := hookctx.Request(ctx)
	if !ok {
		logger.Warn("claim check: hook request is missing")
		return
	}
	input := parseSessionInputForRequest(logger, hookClaimStop, data, &request)
	if input.AgentID != "" {
		return
	}
	budget := claimStopBudget
	if deps := claimDepsOf(ctx); deps.stopBudget > 0 {
		budget = deps.stopBudget
	}
	hook, err := newClaimHook(ctx, outboundConfig(config), logger, budget)
	if err != nil {
		logger.Warn("claim check unavailable, stop let through", "error", err)
		return
	}
	if input.StopHookActive {
		if err := hook.StoreReply(input.SessionID, input.LastAssistantMessage); err != nil {
			logger.Warn("claim check reply not stored", "error", err)
		}
	}
	outcome := hook.Stop(ctx, claimcheck.StopEvent{
		SessionID:      input.SessionID,
		Name:           sessionNameOf(ctx, logger),
		TranscriptPath: input.TranscriptPath,
		StopHookActive: input.StopHookActive,
		LastMessage:    input.LastAssistantMessage,
		Draft:          claimcheck.FindDraft(input.LastAssistantMessage).Text,
	})
	logger.Info("claim check stop", "session", input.SessionID, "outcome", outcome.Result)
	if !outcome.Block {
		return
	}
	if err := json.NewEncoder(out).Encode(stopBlockOutput{Decision: "block", Reason: outcome.Reason}); err != nil {
		logger.Warn("claim check block not printed", "error", err)
	}
}

// outcomeSplit — отказ без судьи: текст отправки собирает программа в той же
// команде
const outcomeSplit = "deny_split"

func splitReason(r tools.Rebuilt) string {
	what := fmt.Sprintf("файл %s меняет %s в этой же команде", r.File, r.By)
	if r.File == "" {
		what = fmt.Sprintf("тело собирает %s из файлов, путь к которым вычисляется при запуске", r.By)
	}
	return "Проверка утверждений (claim-check): " + what + ", поэтому текст людям до отправки не прочитать. " +
		"Раздели команду: сначала подготовь файл с готовым текстом, следующей командой отправь его."
}

// outboundConfig — настройки с судьёй текста людям вместо судьи писем
func outboundConfig(config *core.Config) *core.Config {
	outbound := *config
	outbound.Tools = maps.Clone(config.Tools)
	if outbound.Tools == nil {
		outbound.Tools = make(map[string]core.ToolConfig)
	}
	tool := outbound.Tools[claimCheckTool]
	tool.Prompt = claimcheck.PromptOutbound
	outbound.Tools[claimCheckTool] = tool
	return &outbound
}

// runClaimOutbound проверяет текст людям из команды Bash: все каналы команды —
// одним судьёй. Файл тела, который не прочитать до запуска, уходит в журнал,
// а текст судится без него. Документ, который читает только пользователь
// (own_documents), — не текст людям: остальные отправки команды судятся без него.
func runClaimOutbound(ctx context.Context, input *core.ToolInput, sends []tools.Outbound, config *core.Config, logger core.Logger) claimcheck.Outcome {
	own := config.Tools[claimCheckTool].OwnDocuments
	sends = slices.DeleteFunc(slices.Clone(sends), func(s tools.Outbound) bool { return s.Document != "" && slices.Contains(own, s.Document) })
	if len(sends) == 0 {
		logger.Info("claim check outbound", "session", input.SessionID, "outcome", claimcheck.OutcomeSkip, "reason", "own document")
		return claimcheck.Outcome{Result: claimcheck.OutcomeSkip}
	}
	var channels, texts, unreadable []string
	var rebuilt []tools.Rebuilt
	for _, s := range sends {
		rebuilt = append(rebuilt, s.Rebuilt...)
		channels = append(channels, s.Channel)
		texts = append(texts, s.Text)
		unreadable = append(unreadable, s.Unreadable...)
	}
	if len(rebuilt) > 0 {
		logger.Info("claim check outbound", "session", input.SessionID, "channel", strings.Join(channels, ","), "outcome", outcomeSplit, "file", rebuilt[0].File, "by", rebuilt[0].By)
		return claimcheck.Outcome{Result: outcomeSplit, Block: true, Reason: splitReason(rebuilt[0])}
	}
	if len(unreadable) > 0 {
		logger.Warn("claim check outbound body unreadable, judged without it", "session", input.SessionID, "files", unreadable)
	}
	text := strings.TrimSpace(strings.Join(texts, "\n\n"))
	document := ""
	if len(sends) == 1 && len(unreadable) == 0 {
		document = sends[0].Document
	}
	if text == "" {
		return claimcheck.Outcome{Result: claimcheck.OutcomeSkip}
	}
	budget := claimSendBudget
	if deps := claimDepsOf(ctx); deps.sendBudget > 0 {
		budget = deps.sendBudget
	}
	hook, err := newClaimHook(ctx, outboundConfig(config), logger, budget)
	if err != nil {
		logger.Warn("claim check unavailable, outbound let through", "error", err)
		return claimcheck.Outcome{Result: claimcheck.OutcomeError}
	}
	outcome := hook.Outbound(ctx, claimcheck.OutboundEvent{
		SessionID:      input.SessionID,
		Name:           sessionNameOf(ctx, logger),
		TranscriptPath: input.TranscriptPath,
		ToolUseID:      input.ToolUseID,
		ToolName:       input.ToolName,
		ToolInput:      input.ToolInput,
		Channel:        strings.Join(channels, ", "),
		Text:           text,
		Document:       document,
	})
	logger.Info("claim check outbound", "session", input.SessionID, "channel", strings.Join(channels, ","), "outcome", outcome.Result)
	return outcome
}

// runClaimSend проверяет письмо SendMessage: метки времени — при любом
// промпте, судья — до v6; не письмо или пустой текст — без проверки
func runClaimSend(ctx context.Context, input *core.ToolInput, config *core.Config, logger core.Logger) claimcheck.Outcome {
	var call struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(input.ToolInput, &call); err != nil {
		logger.Warn("claim check letter unreadable, call let through", "error", err)
		return claimcheck.Outcome{Result: claimcheck.OutcomeError}
	}
	if strings.TrimSpace(call.Message) == "" {
		return claimcheck.Outcome{Result: claimcheck.OutcomeSkip}
	}
	budget := claimSendBudget
	if deps := claimDepsOf(ctx); deps.sendBudget > 0 {
		budget = deps.sendBudget
	}
	hook, err := newClaimHook(ctx, config, logger, budget)
	if err != nil {
		logger.Warn("claim check unavailable, letter let through", "error", err)
		return claimcheck.Outcome{Result: claimcheck.OutcomeError}
	}
	outcome := hook.Send(ctx, claimcheck.SendEvent{
		SessionID:      input.SessionID,
		Name:           sessionNameOf(ctx, logger),
		TranscriptPath: input.TranscriptPath,
		ToolUseID:      input.ToolUseID,
		Text:           call.Message,
	})
	logger.Info("claim check send", "session", input.SessionID, "outcome", outcome.Result)
	return outcome
}
