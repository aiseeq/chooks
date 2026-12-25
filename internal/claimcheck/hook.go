package claimcheck

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/limitrefusal"
	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/chooks/internal/questioncheck"
	"github.com/aiseeq/chooks/internal/tailscan"
)

// Хук claim-check: судья по ходу агента ищет утверждения о фактах без
// проверки. На ответе в конце хода (Stop) флаги не дают ходу закончиться, на
// письме другой сессии (PreToolUse SendMessage) — отклоняют письмо. Вариант
// «а» карточки №38 git-admin: «на флаг агент проверяет утверждение или коротко
// отвечает, что оно проверено». Сбой судьи ход и письмо не держит: исход —
// в журнале, сбои подряд — уведомлением

// Исходы в журнале claim-check.jsonl
const (
	OutcomeBlock          = "block"
	OutcomeDeny           = "deny"
	OutcomePass           = "pass"
	OutcomeSkip           = "skip"
	OutcomeError          = "error"
	OutcomeUnknownVerdict = "unknown_verdict"
	OutcomeRetrySame      = "retry_same"
	OutcomeRetryLimit     = "retry_limit"
	OutcomeQueueTimeout   = "queue_timeout"
	OutcomeSecondAnswer   = "second_answer"
	OutcomeRecovered      = "recovered"
)

// Причины сбоя (поле reason у error). Сбоем судьи для счётчика подряд
// считаются все, кроме input и state: те — о транскрипте и состоянии хука
const (
	FailTimeout = "timeout"
	FailNoCodex = "no_codex"
	FailAuth    = "auth"
	FailLimit   = "limit"
	// FailPick — сбой выбора учётки (worker account pick: нет в PATH, код 2,
	// неразборчивый вывод)
	FailPick  = "pick"
	FailParse = "parse"
	FailJudge = "judge"
	FailInput = "input"
	FailState = "state"
)

// События хука
const (
	EventStop = "stop"
	EventSend = "send"
	// EventOutbound — текст людям от имени пользователя (запись в Jira,
	// Bitbucket, Google Docs и другие каналы) из входа PreToolUse
	EventOutbound = "outbound"
)

// Asker — судья: account — каталог учётки (CODEX_HOME), пусто — без выбора
type Asker interface {
	Model() string
	Ask(ctx context.Context, account, input string) (string, questioncheck.Usage, error)
}

// Hook — проверка утверждений по ходу
type Hook struct {
	Judge  Asker
	Prompt string
	// Picker — выбор учётки codex на каждый вызов судьи (worker account
	// pick); nil — один вызов без учётки
	Picker Picker
	// StateDir — каталог состояния chooks: журнал claim-check.jsonl и
	// claim-check/ (счётчик сбоев, отказы писем)
	StateDir string
	// SlotDir — места судей на машине ($XDG_RUNTIME_DIR/chooks/claimcheck)
	SlotDir string
	// Slots — сколько судей одновременно; 0 — DefaultSlots
	Slots int
	// SlotPoll — шаг ожидания места; 0 — 100 мс
	SlotPoll time.Duration
	// Budget — срок судьи вместе с ожиданием места
	Budget time.Duration
	// Build — построение входа по смещению записи события; nil —
	// BuildInputAtOffset (подмена для тестов)
	Build func(context.Context, string, int64, Options) (*Input, error)
	// LateMarks — метки времени ответа, которые позже его отправки
	// (marks.Late); nil — метки не проверяются
	LateMarks func(text string, sent time.Time) ([]TimeMark, error)
	Now       func() time.Time
	Warn      func(msg string, args ...any)
	// Notify — уведомление на рабочий стол о сбоях подряд; nil — без него
	Notify func(title, message string) error
}

// Entry — строка журнала
type Entry struct {
	Prompt   string  `json:"prompt,omitempty"`
	Final    *string `json:"final,omitempty"`
	Sourced  *bool   `json:"sourced,omitempty"`
	Marked   *bool   `json:"marked,omitempty"`
	Evidence *string `json:"evidence,omitempty"`
	// v7: вопрос или черновик и его признаки
	Ask         *string `json:"ask,omitempty"`
	AskKind     *string `json:"ask_kind,omitempty"`
	AskMark     *bool   `json:"ask_mark,omitempty"`
	CheckedLine *bool   `json:"checked_line,omitempty"`
	Time        string  `json:"time"`
	Session     string  `json:"session,omitempty"`
	SessionID   string  `json:"session_id"`
	Transcript  string  `json:"transcript,omitempty"`
	Event       string  `json:"event"`
	Outcome     string  `json:"outcome"`
	Reason      string  `json:"reason,omitempty"`
	Error       string  `json:"error,omitempty"`
	// LatencyMS — от начала хука до исхода; SlotWaitMS — из них ожидание места
	LatencyMS  int64 `json:"latency_ms"`
	SlotWaitMS int64 `json:"slot_wait_ms"`
	Claims     int   `json:"claims"`
	Flags      int   `json:"flags"`
	Unknown    int   `json:"unknown,omitempty"`
	// TimeMarks — метки позже отправки: у Stop — только в строке возврата
	// (block), в том числе вместе с замечанием судьи; у письма — в строках
	// deny, retry_same и error по меткам (sendMarks)
	TimeMarks []TimeMark `json:"time_marks,omitempty"`
	// Flagged — утверждения с флагом: по ним меряют реакцию агента
	Flagged       []Claim        `json:"flagged,omitempty"`
	UnknownClaims []UnknownClaim `json:"unknown_claims,omitempty"`
	// Key — ключ текста письма: повтор того же текста проходит
	Key string `json:"key,omitempty"`
	// Channel — канал действия наружу (outbound): jira, bitbucket, google…
	Channel string               `json:"channel,omitempty"`
	Account string               `json:"account,omitempty"`
	Model   string               `json:"model,omitempty"`
	Usage   *questioncheck.Usage `json:"usage,omitempty"`
	// Answer — начало второго ответа после блока (second_answer): его
	// ошибки меряют отдельно, судья его судит, но не возвращает
	Answer        string `json:"answer,omitempty"`
	Note          string `json:"note,omitempty"`
	AfterFailures int    `json:"after_failures,omitempty"`
	FailingSince  string `json:"failing_since,omitempty"`
}

// TimeMark — метка времени ответа позже его отправки
type TimeMark struct {
	Text string `json:"text"`
	// AheadS — на сколько секунд метка позже отправки
	AheadS int `json:"ahead_s"`
}

// Outcome — что хук отдаёт Claude Code
type Outcome struct {
	// Block — не дать ходу закончиться (Stop) или отклонить письмо (send)
	Block  bool
	Reason string
	// Result — исход в журнале
	Result string
}

// StopEvent — вход Stop
type StopEvent struct {
	SessionID      string
	Name           string
	TranscriptPath string
	StopHookActive bool
	LastMessage    string
	// Draft — текст для людей из ответа (FindDraft): судится он, промптом
	// PromptOutbound; пусто — судится весь ответ
	Draft string
}

// text — что в ответе судится
func (e StopEvent) text() string {
	if e.Draft != "" {
		return e.Draft
	}
	return e.LastMessage
}

// SendEvent — письмо из входа PreToolUse SendMessage
type SendEvent struct {
	SessionID      string
	Name           string
	TranscriptPath string
	ToolUseID      string
	Text           string
}

// OutboundEvent — действие наружу из входа PreToolUse: вызов ToolUseID
// отправляет людям текст Text по каналу Channel
type OutboundEvent struct {
	SessionID      string
	Name           string
	TranscriptPath string
	ToolUseID      string
	// ToolName и ToolInput — сам вызов: судья видит его, даже когда записи о
	// нём в транскрипте ещё нет
	ToolName  string
	ToolInput json.RawMessage
	Channel   string
	Text      string
}

// JournalPath — журнал хука в каталоге состояния
func JournalPath(stateDir string) string { return filepath.Join(stateDir, "claim-check.jsonl") }

// answerExcerpt — сколько знаков второго ответа идёт в журнал, errorExcerpt —
// текста ошибки
const (
	answerExcerpt = 2000
	errorExcerpt  = 600
)

// transcriptWait — сколько ждать, пока транскрипт догонит вход хука:
// последний ответ или вызов письма ещё могут быть не дописаны
const transcriptWait = 15 * time.Second

// outboundWait — сколько ждать запись вызова отправки. Claude Code бывает
// пишет её только после хука; тогда вход строится без неё, по беседе до
// конца файла
const outboundWait = 2 * time.Second

// Stop судит ответ в конце хода. Второй ответ после блока (stop_hook_active)
// судья смотрит, но не возвращает: один круг на ход, его исход — в журнал,
// откуда его берёт пометка на экране (StopMark)
func (h Hook) Stop(ctx context.Context, event StopEvent) Outcome {
	started := h.now()
	entry := Entry{Time: started.Format(time.RFC3339), Session: event.Name, SessionID: event.SessionID,
		Transcript: event.TranscriptPath, Event: EventStop}
	if event.Draft != "" {
		entry.Channel = draftChannel
	}
	if FinalOnly(h.Prompt) {
		entry.Prompt = h.Prompt
	}
	if event.StopHookActive {
		return h.secondAnswer(ctx, entry, event, started)
	}
	if strings.TrimSpace(event.LastMessage) == "" {
		return Outcome{Result: OutcomeSkip}
	}
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	judged := entry
	reasons, err := h.stopReasons(ctx, event, &judged, started)
	// Отправка ответа — запуск хука: на 752 живых ответах он позже записи
	// ответа в транскрипте не больше чем на 0,4 с (тикет claim-stop-future-time-on)
	late := h.stopLateMarks(event, started)
	if err != nil { //nolint:silent-error-handling stopReasons logs the failure in the journal before returning
		if len(late) == 0 {
			return Outcome{Result: judged.Outcome}
		}
		// Сбой судьи уже в журнале своей строкой, возврат по метке — своей
		judged = entry
	}
	if len(late) > 0 {
		judged.TimeMarks = late
		reason := lateReason(late, started)
		if len(reasons) > 0 {
			reason = lateBesideReason(late, started)
		}
		reasons = append(reasons, reason)
	}
	if len(reasons) == 0 {
		judged.Outcome = OutcomePass
		h.finish(judged, started)
		return Outcome{Result: OutcomePass}
	}
	judged.Outcome = OutcomeBlock
	h.finish(judged, started)
	return Outcome{Block: true, Reason: strings.Join(reasons, "\n\n"), Result: OutcomeBlock}
}

// stopReasons — причины возврата ответа от судьи; пусто — замечаний нет.
// Ошибка — сбой судьи или входа: она уже в журнале, исход — в entry.Outcome
func (h Hook) stopReasons(ctx context.Context, event StopEvent, entry *Entry, started time.Time) ([]string, error) {
	input, err := h.stopInput(ctx, event)
	if err != nil {
		entry.Outcome = h.fail(*entry, started, FailInput, err).Result
		return nil, err
	}
	if event.Draft != "" {
		input.Channel = draftChannel
	} else if FinalOnly(h.Prompt) {
		input.Answer = mask(event.LastMessage)
		input.CallsOnly = CallsOnly(h.Prompt)
	}
	verdict, err := h.verdict(ctx, entry, input, started)
	if err != nil {
		return nil, err
	}
	if event.Draft != "" {
		return draftReasons(*entry, event.Draft), nil
	}
	if FinalOnly(h.Prompt) {
		return finalReasons(*entry), nil
	}
	if flagged := verdict.FlaggedClaims(); len(flagged) > 0 {
		return []string{StopReason(flagged)}, nil
	}
	return nil, nil
}

// secondAnswer — Stop после возврата Stop-хука в том же ходе (stop_hook_active).
// Claude Code держит флаг до новой реплики пользователя, и за ним бывает долгое
// продолжение хода: 11.12 возврат 23:16, отчёт 23:36 с «на 23:40» прошёл без
// проверки (тикет claim-stop-missed-future-1211). Метки проверяются; ответ
// одной строкой — формат объяснения будущего времени из lateReason, его метки
// не сверяются, иначе петля. Судья итога зовётся, но возврата не даёт: исход
// остаётся в полях записи second_answer, без них — судья не ответил
func (h Hook) secondAnswer(ctx context.Context, entry Entry, event StopEvent, started time.Time) Outcome {
	text := event.text()
	entry.Answer = questioncheck.Excerpt(text, answerExcerpt)
	var late []TimeMark
	if strings.Contains(strings.TrimSpace(event.LastMessage), "\n") {
		late = h.stopLateMarks(event, started)
	}
	if len(late) == 0 {
		if FinalOnly(h.Prompt) && strings.TrimSpace(text) != "" {
			ctx, cancel := context.WithTimeout(ctx, h.Budget)
			defer cancel()
			judged := entry
			if _, err := h.stopReasons(ctx, event, &judged, started); err == nil { //nolint:error-checked-only-for-success stopReasons logs the failure in the journal before returning
				entry = judged
			}
		}
		entry.Outcome = OutcomeSecondAnswer
		h.finish(entry, started)
		return Outcome{Result: OutcomeSecondAnswer}
	}
	entry.Outcome, entry.TimeMarks = OutcomeBlock, late
	reason := lateReason(late, started)
	h.finish(entry, started)
	return Outcome{Block: true, Reason: reason, Result: OutcomeBlock}
}

// stopLateMarks — метки ответа позже его отправки. В тексте для людей время —
// чаще встреча или релиз, чем проверка, его не сверяем
func (h Hook) stopLateMarks(event StopEvent, sent time.Time) []TimeMark {
	if event.Draft != "" {
		return nil
	}
	return h.lateMarks(event.LastMessage, sent)
}

// lateMarks — метки текста позже его отправки
func (h Hook) lateMarks(text string, sent time.Time) []TimeMark {
	if h.LateMarks == nil {
		return nil
	}
	late, err := h.LateMarks(text, sent)
	if err != nil {
		h.warn("claim check time marks not parsed", "error", err)
	}
	return late
}

// lateReason — текст возврата по меткам позже отправки ответа
func lateReason(late []TimeMark, sent time.Time) string {
	return fmt.Sprintf("Время в ответе позже его отправки в %s: %s. Если это время проверки, выполни date, перепроверь факт и поставь время из вывода. Если это время будущего события (срок, таймер), ответь одной строкой, что это за время, и итог не повторяй.",
		sent.Format("15:04:05"), quoteLate(late))
}

// lateBesideReason — то же рядом с другой причиной возврата: сколько писать,
// решает она, иначе «ответь одной строкой» спорит с «исправленный ответ целиком»
func lateBesideReason(late []TimeMark, sent time.Time) string {
	return fmt.Sprintf("Время в ответе позже его отправки в %s: %s. Учти это в том же ответе, отдельного не пиши. Если это время проверки, выполни date, перепроверь факт и поставь время из вывода, а ошибочное не повторяй. Если это время будущего события (срок, таймер), назови его сроком.",
		sent.Format("15:04:05"), quoteLate(late))
}

// lateSendReason — текст отказа письму по меткам позже его отправки
func lateSendReason(late []TimeMark, sent time.Time) string {
	return fmt.Sprintf("Время в письме позже его отправки в %s: %s. Если это время проверки, выполни date, перепроверь факт и поставь время из вывода. Если это время будущего события (срок, таймер), отправь то же письмо без изменений: повтор пройдёт без этой проверки.",
		sent.Format("15:04:05"), quoteLate(late))
}

func quoteLate(late []TimeMark) string {
	quoted := make([]string, len(late))
	for i, m := range late {
		quoted[i] = fmt.Sprintf("«%s» (на %s позже)", m.Text, time.Duration(m.AheadS)*time.Second)
	}
	return strings.Join(quoted, ", ")
}

// sendMarks — отказ письму с метками позже отправки, без судьи и при любом
// промпте: с v6 судья письма не смотрит, и метки «на 11:12» в письме,
// отправленном в 11:05, проходили (тикет send-marks-ahead-1217). Тот же текст
// после отказа проходит: метка бывает временем события. Пустой Result — меток
// нет или повтор, письмо идёт дальше
func (h Hook) sendMarks(entry Entry, text string, started time.Time) Outcome {
	late := h.lateMarks(text, started)
	if len(late) == 0 {
		return Outcome{}
	}
	entry.TimeMarks = late
	repeat, err := h.markSendDenied(entry.SessionID, entry.Key)
	if err != nil {
		return h.fail(entry, started, FailState, fmt.Errorf("time marks deny not stored, letter let through: %w", err))
	}
	if repeat {
		entry.Outcome = OutcomeRetrySame
		h.finish(entry, started)
		return Outcome{}
	}
	entry.Outcome = OutcomeDeny
	h.finish(entry, started)
	return Outcome{Block: true, Reason: lateSendReason(late, started), Result: OutcomeDeny}
}

// Send проверяет письмо другой сессии: сначала метки позже отправки, без
// судьи и при любом промпте (sendMarks); затем, если промпт смотрит не только
// итог (не FinalOnly), — судья. Тот же текст после отказа проходит
// (retry_same); изменённый судится заново, но отказов за ход сессии не больше
// sendDenialLimit — дальше пропуск (retry_limit)
func (h Hook) Send(ctx context.Context, event SendEvent) Outcome {
	started := h.now()
	entry := Entry{Time: started.Format(time.RFC3339), Session: event.Name, SessionID: event.SessionID,
		Transcript: event.TranscriptPath, Event: EventSend, Key: textKey(event.Text)}
	if strings.TrimSpace(event.Text) == "" {
		return Outcome{Result: OutcomeSkip}
	}
	if outcome := h.sendMarks(entry, event.Text, started); outcome.Result != "" {
		return outcome
	}
	if FinalOnly(h.Prompt) {
		return Outcome{Result: OutcomeSkip}
	}
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	statePath, err := h.sendStatePath(event.SessionID)
	if err != nil {
		return h.fail(entry, started, FailState, err)
	}
	input, err := h.sendInput(ctx, event)
	if err != nil {
		return h.fail(entry, started, FailInput, err)
	}
	return h.judgeText(ctx, entry, statePath, event.SessionID, event.TranscriptPath, input, started, func(_ Entry, verdict Verdict) string {
		if flagged := verdict.FlaggedClaims(); len(flagged) > 0 {
			return SendReason(flagged)
		}
		return ""
	})
}

// Outbound судит текст людям от имени пользователя до отправки (тикет
// outbound-claim-check-1221): метки времени позже отправки, затем судья с
// промптом PromptOutbound — утверждения о состоянии и о действиях других
// людей без подтверждающего вызова в сессии получают отказ. Повтор и предел
// отказов — как у письма. Пользователь 21.12 18:52 (tl be8c309a:10912): «При
// любом действии от моего имени должны быть ровно те же проверки, что
// проходят сообщения в консоли claude»
func (h Hook) Outbound(ctx context.Context, event OutboundEvent) Outcome {
	started := h.now()
	entry := Entry{Time: started.Format(time.RFC3339), Session: event.Name, SessionID: event.SessionID,
		Transcript: event.TranscriptPath, Event: EventOutbound, Key: textKey(event.Text), Prompt: h.Prompt, Channel: event.Channel}
	if strings.TrimSpace(event.Text) == "" {
		return Outcome{Result: OutcomeSkip}
	}
	if outcome := h.sendMarks(entry, event.Text, started); outcome.Result != "" {
		return outcome
	}
	if len(h.lateMarks(event.Text, started)) > 0 {
		// Метки пропущены как повтор: текст уже отклоняли, второй раз тот же
		// текст не отклоняется и по другой причине
		return Outcome{Result: OutcomeRetrySame}
	}
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	statePath, err := h.sendStatePath(event.SessionID)
	if err != nil {
		return h.fail(entry, started, FailState, err)
	}
	statePath = strings.TrimSuffix(statePath, ".json") + ".outbound.json"
	input, err := h.waitLine(ctx, event.TranscriptPath, h.buildOptions(&event), &event, false, func(r *row) bool {
		for i := range r.Blocks {
			if b := &r.Blocks[i]; b.Type == "tool_use" && b.ID == event.ToolUseID {
				return true
			}
		}
		return false
	})
	if err != nil {
		return h.fail(entry, started, FailInput, err)
	}
	input.Channel = event.Channel
	return h.judgeText(ctx, entry, statePath, event.SessionID, event.TranscriptPath, input, started, func(e Entry, _ Verdict) string {
		return OutboundReason(e, event.Channel, event.Text)
	})
}

// OutboundReason — текст отказа действию наружу по ответу судьи; пусто —
// утверждения без источника нет или оно помечено
//
// Источник в самом утверждении снимает отказ, даже если судья его не учёл:
// на одном и том же тексте со ссылкой он то пропускал, то отказывал (стенд и
// живой прогон 22.12, outbound-claim-check-1221)
func OutboundReason(e Entry, channel, text string) string {
	if !unsourced(e, text) {
		return ""
	}
	return fmt.Sprintf("Проверка утверждений (claim-check): в тексте людям (%s) есть утверждение без проверки в этой сессии: «%s». Чем проверить: %s. "+
		"До отправки проверь его сам или пометь в тексте источник (ссылка на сообщение, комментарий или тикет, где это видно) либо что оно не проверено. "+
		"Если флаг неверен, тот же текст без изменений пройдёт без повторной проверки.", channel, *e.Final, strings.TrimRight(strings.TrimSpace(*e.Evidence), "."))
}

// unsourced — судья нашёл в тексте людям утверждение без источника и пометки
func unsourced(e Entry, text string) bool { return e.openFinal() && !sourceBeside(text, *e.Final) }

// draftReasons — причина возврата ответа с черновиком; пусто — замечаний нет.
// Черновик пользователь уже видит и может отправить: возврат просит
// исправленный текст, а не молчаливую замену
func draftReasons(e Entry, text string) []string {
	if !unsourced(e, text) {
		return nil
	}
	return []string{fmt.Sprintf("Проверка утверждений (claim-check): в тексте для людей есть утверждение без проверки в этой сессии: «%s». Чем проверить: %s. "+
		"Пользователь этот текст уже видит и может отправить: проверь утверждение и ответь сразу, до другой работы. "+
		"Подтвердилось — одна короткая строка: чем и когда проверено; текст не повторяй. "+
		"Неверно — одной фразой назови, что было неверно, и дай исправленный текст целиком под пометкой «%s»: его проверяют заново. "+
		"Проверить нечем — назови источник в самом тексте или скажи одной строкой, что именно не проверено.",
		*e.Final, strings.TrimRight(strings.TrimSpace(*e.Evidence), "."), draftMark)}
}

// sourceMark — источник или пометка в тексте: ссылка на страницу, номер
// сообщения чата, «по словам», «не проверено»
var (
	sourceLink = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`https?://[^\s)»"]+`) })
	bareIssue  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`/browse/[A-Z][A-Z0-9]*-\d+/?[.,;]?$`) })
	sourceMark = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:^|[^\p{L}\d\s]\s*|[а-яё]\s+)#\d{2,}|по словам\s|со слов\s|не проверен[оа]?(?:$|[^\p{L}])`)
	})
	// Конец предложения — группа 1. Перед ссылкой — только после слова:
	// «см. https://…» фразу не рвёт
	sentenceEnd = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(\n)|(;)\s|([.!?])["»)*_]*\s+(?:["«(\[*_]*\p{Lu}|["«(\[*_]*\d)|[\p{L}\d]{4}([.!?])["»)*_]*\s+https?://`)
	})
	// loneLink — предложение из одной ссылки: источник фразы перед ней
	loneLink = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[.!?]\s+https?://\S+\s*(?:$|\n|\s["«(]?\p{Lu})`) })
)

// sourceBeside — в предложении с утверждением final есть источник. Ссылка на
// саму задачу (…/browse/PROJ-1 без комментария) — не источник: она называет
// предмет, а не место, где это видно
func sourceBeside(text, final string) bool {
	// Ссылка отдельной строкой сразу после фразы — её источник
	text = strings.ReplaceAll(text, "\nhttp", " http")
	final = strings.ReplaceAll(strings.TrimSpace(final), "\nhttp", " http")
	at := strings.Index(text, final)
	if at < 0 {
		return false
	}
	// Концы предложений — по всему тексту: заглавная буква после точки бывает
	// первой буквой самого утверждения
	start, end := 0, len(text)
	after := at + len(strings.TrimRight(final, ".!? \n"))
	for pos := 0; pos < len(text); {
		m := sentenceEnd().FindStringSubmatchIndex(text[pos:])
		if m == nil {
			break
		}
		stop := pos + max(m[2], m[4], m[6], m[8])
		pos = stop + 1
		switch {
		case stop < at:
			start = stop + 1
		case stop >= after:
			end = min(end, stop)
		}
	}
	if link := loneLink().FindString(text[end:]); link != "" {
		end += len(link)
	}
	sentence := text[start:end]
	if sourceMark().MatchString(sentence) {
		return true
	}
	return slices.ContainsFunc(sourceLink().FindAllString(sentence, -1), func(link string) bool { return !bareIssue().MatchString(link) })
}

// judgeText судит текст письма или действия наружу: повтор того же текста
// после отказа проходит (retry_same), отказов за ход — не больше
// sendDenialLimit. reason — текст отказа по ответу судьи; пусто — пропуск
func (h Hook) judgeText(ctx context.Context, entry Entry, statePath, session, transcript string, input *Input, started time.Time, reason func(Entry, Verdict) string) Outcome {
	// Одно письмо судится одним судьёй: тот же текст, пришедший параллельно,
	// ждёт здесь записи отказа и уходит retry_same (ревью Terra 5ec62fa, п. 3)
	unlock, err := lockWithin(ctx, filepath.Join(h.SlotDir, "send", session+"-"+entry.Key+".lock"), h.SlotPoll)
	if errors.Is(err, errQueueTimeout) {
		entry.Outcome, entry.Error = OutcomeQueueTimeout, "same letter is being judged: "+err.Error()
		h.finish(entry, started)
		return Outcome{Result: OutcomeQueueTimeout}
	}
	if err != nil {
		return h.fail(entry, started, FailState, err)
	}
	defer unlock()
	turn := fmt.Sprintf("%s:%d", transcript, input.TurnLine)
	if input.TurnOffset > 0 {
		turn = fmt.Sprintf("%s:@%d", transcript, input.TurnOffset)
	}
	state, err := h.readSendState(statePath, turn)
	if err != nil {
		return h.fail(entry, started, FailState, err)
	}
	if slices.Contains(state.Keys, entry.Key) {
		entry.Outcome = OutcomeRetrySame
		h.finish(entry, started)
		return Outcome{Result: OutcomeRetrySame}
	}
	if state.Denials >= sendDenialLimit {
		entry.Outcome = OutcomeRetryLimit
		h.finish(entry, started)
		return Outcome{Result: OutcomeRetryLimit}
	}
	verdict, err := h.verdict(ctx, &entry, input, started)
	if err != nil { //nolint:silent-error-handling verdict logs failures through h.fail and records queue timeouts before returning
		return Outcome{Result: entry.Outcome}
	}
	text := reason(entry, verdict)
	if text == "" {
		entry.Outcome = OutcomePass
		h.finish(entry, started)
		return Outcome{Result: OutcomePass}
	}
	// Отказ — только с записанным ключом: иначе повтор того же текста снова
	// попал бы к судье. Предел проверяется под блокировкой: параллельные
	// письма хода не превышают его. Свой ключ здесь не перепроверяется: его
	// пишет только держатель блокировки письма, взятой выше
	outcome := OutcomeDeny
	err = withFileLock(statePath+".lock", func() error {
		state, err := h.readSendState(statePath, turn)
		if err != nil {
			return err
		}
		if state.Denials >= sendDenialLimit {
			outcome = OutcomeRetryLimit
			return nil
		}
		state.Denials++
		state.Keys = append(state.Keys, entry.Key)
		return writeJSON(statePath, state)
	})
	if err != nil {
		return h.fail(entry, started, FailState, fmt.Errorf("deny not stored, letter let through: %w", err))
	}
	entry.Outcome = outcome
	h.finish(entry, started)
	if outcome != OutcomeDeny {
		return Outcome{Result: outcome}
	}
	return Outcome{Block: true, Reason: text, Result: OutcomeDeny}
}

// verdict зовёт судью на свободном месте. Ошибка — исхода нет: очередь, сбой
// или ошибка разбора; она уже в журнале, исход — в entry.Outcome, и вызывающий
// пропускает ход или письмо
func (h Hook) verdict(ctx context.Context, entry *Entry, input *Input, started time.Time) (Verdict, error) {
	body, err := encodeInput(input)
	if err != nil {
		h.fail(*entry, started, FailInput, err)
		entry.Outcome = OutcomeError
		return Verdict{}, err
	}
	waitStart := h.now()
	release, err := acquireSlot(ctx, h.SlotDir, h.slots(), h.SlotPoll)
	entry.SlotWaitMS = h.now().Sub(waitStart).Milliseconds()
	if errors.Is(err, errQueueTimeout) {
		entry.Outcome, entry.Error = OutcomeQueueTimeout, err.Error()
		h.finish(*entry, started)
		return Verdict{}, err
	}
	if err != nil {
		h.fail(*entry, started, FailState, err)
		entry.Outcome = OutcomeError
		return Verdict{}, err
	}
	answer, usage, account, err := h.askInSlot(ctx, body, release)
	entry.Model, entry.Account = h.Judge.Model(), account
	if usage != (questioncheck.Usage{}) {
		entry.Usage = &usage
	}
	if err != nil {
		reason := failReason(ctx, err)
		h.fail(*entry, started, reason, err)
		h.judgeFailed(reason, h.now())
		entry.Outcome = OutcomeError
		return Verdict{}, err
	}
	if FinalOnly(h.Prompt) {
		v, parseErr := parseFinal(answer, h.Prompt == "v7")
		if parseErr != nil {
			h.fail(*entry, started, FailParse, parseErr)
			h.judgeFailed(FailParse, h.now())
			entry.Outcome = OutcomeError
			return Verdict{}, parseErr
		}
		entry.Final, entry.Sourced, entry.Marked, entry.Evidence = v.Final, v.Sourced, v.Marked, v.Evidence
		entry.Ask, entry.AskKind, entry.AskMark, entry.CheckedLine = v.Ask, v.AskKind, v.AskMark, v.CheckedLine
		h.judgeAnswered(*entry, h.now())
		return Verdict{}, nil
	}
	verdict, unknown, err := ParseClaims(answer)
	if err != nil {
		h.fail(*entry, started, FailParse, err)
		h.judgeFailed(FailParse, h.now())
		entry.Outcome = OutcomeError
		return Verdict{}, err
	}
	h.judgeAnswered(*entry, h.now())
	flagged := verdict.FlaggedClaims()
	entry.Claims, entry.Flags, entry.Flagged = len(verdict.Claims)+len(unknown), len(flagged), flagged
	if len(unknown) > 0 {
		entry.Unknown = len(unknown)
		// Отдельная строка — метрика сбоя: исход хода по верным пунктам
		// пишется своей строкой
		bad := *entry
		bad.Outcome, bad.UnknownClaims, bad.Flagged = OutcomeUnknownVerdict, unknown, nil
		h.finish(bad, started)
	}
	return verdict, nil
}

// askInSlot зовёт судью и освобождает место и при панике: в живом демоне
// восстановленная паника иначе держала бы место до queue_timeout у следующих
// (ревью Terra 5ec62fa, п. 2)
func (h Hook) askInSlot(ctx context.Context, body string, release func()) (string, questioncheck.Usage, string, error) {
	defer release()
	return AskAccount(ctx, h.Judge, h.Picker, body)
}

// AskAccount — вызов судьи на учётке от picker: единственный цикл выбора
// учётки codex у chooks (хук и стенды). Отказ модели (oneshot.Refusal) уходит
// picker полным текстом: он решает, метить ли учётку, и выбирает замену;
// вызов идёт на замену в том же бюджете, пока она не повторится. picker nil —
// вызов без учётки (судья не codex). Возвращает и каталог учётки
func AskAccount(ctx context.Context, judge Asker, picker Picker, body string) (string, questioncheck.Usage, string, error) {
	if picker == nil {
		answer, usage, err := judge.Ask(ctx, "", body)
		return answer, usage, "", err
	}
	account, err := picker.Pick(ctx)
	if err != nil {
		return "", questioncheck.Usage{}, "", err
	}
	var total questioncheck.Usage
	tried := []string{account.Name}
	for {
		answer, usage, err := judge.Ask(ctx, account.Home, body)
		total = total.Add(usage)
		var refused *oneshot.Refusal
		if err == nil || ctx.Err() != nil || !errors.As(err, &refused) {
			return answer, total, account.Home, err
		}
		next, outErr := picker.Out(ctx, account.Name, refused.Message)
		if outErr != nil {
			// Причина выбора — первой: журнал режет ошибку по длине
			return "", total, account.Home, errors.Join(outErr, err)
		}
		if slices.Contains(tried, next.Name) {
			return "", total, account.Home, err
		}
		tried = append(tried, next.Name)
		account = next
	}
}

var authRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b401\b|unauthori[sz]ed|not logged in|log ?in again|authentication|refresh token|codex login`)
})

// failReason — класс сбоя судьи для журнала и уведомления
func failReason(ctx context.Context, err error) string {
	msg := err.Error()
	// Текст ошибки сокращён, поэтому признак ищем и в полном отказе; причина из
	// stderr есть только в тексте ошибки
	if refusal, ok := errors.AsType[*oneshot.Refusal](err); ok {
		msg += "\n" + refusal.Message
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return FailTimeout
	case errors.Is(err, ErrNoAccount):
		return FailLimit
	case errors.Is(err, ErrPick):
		return FailPick
	case limitrefusal.Classify(msg).Tempo:
		return FailLimit
	case errors.Is(err, exec.ErrNotFound):
		return FailNoCodex
	case authRe().MatchString(msg):
		return FailAuth
	}
	return FailJudge
}

// stopInput — вход судьи на последнем ответе. Транскрипт может отставать от
// входа Stop: ждём, пока последний ответ в нём совпадёт с last_assistant_message
func (h Hook) stopInput(ctx context.Context, event StopEvent) (*Input, error) {
	want := normalizeSpace(event.LastMessage)
	options := h.buildOptions(nil)
	options.Answer = event.Draft
	return h.waitLine(ctx, event.TranscriptPath, options, nil, true, func(r *row) bool {
		got := normalizeSpace(messageText(r.Blocks))
		return got != "" && (strings.Contains(want, got) || strings.Contains(got, want))
	})
}

// sendInput — вход судьи на вызове письма: строка с tool_use этого вызова
func (h Hook) sendInput(ctx context.Context, event SendEvent) (*Input, error) {
	return h.waitLine(ctx, event.TranscriptPath, h.buildOptions(nil), nil, false, func(r *row) bool {
		for i := range r.Blocks {
			b := &r.Blocks[i]
			if b.Type != "tool_use" || !isSend(b.Name) {
				continue
			}
			if event.ToolUseID != "" && b.ID == event.ToolUseID {
				return true
			}
			if event.ToolUseID == "" {
				if message, err := stringField(b.Input, "message"); err == nil && message == event.Text {
					return true
				}
			}
		}
		return false
	})
}

// waitLine ждёт в транскрипте запись find и строит на ней вход судьи;
// outbound — действие наружу: судится его текст, а не ответ хода (nil — ответ
// хода)
func (h Hook) waitLine(ctx context.Context, path string, options Options, outbound *OutboundEvent, latest bool, find func(*row) bool) (*Input, error) {
	if path == "" {
		return nil, errors.New("no transcript path in hook input")
	}
	wait, err := lineWait(ctx, outbound != nil)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	cursor := transcriptCursor{}
	lastLine := 0
	var found int64 = -1
	textSeen := false
	for {
		err := scanTranscriptTail(path, &cursor, func(r *row) {
			if latest && messageText(r.Blocks) != "" {
				found = -1
				textSeen = true
			}
			if find(r) {
				found = r.Offset
			}
		})
		lastLine = cursor.line
		if err != nil {
			return nil, err
		}
		if found < 0 && cursor.canExpand(latest && textSeen) {
			// Событие дальше окна хвоста (после него записано много или
			// сама запись длинная): окно вдвое больше, дочитывается только
			// более ранняя часть. При latest ответ с текстом в окне уже
			// перекрывает всё раннее — расширять незачем. Дальше tailscan.Max
			// не идём: событие хука пишется в конец файла, и если его нет в
			// 32 МиБ, оно ещё не записано — ждём дописанных строк, а не
			// читаем историю сессии в сотни МБ
			cursor.expand = true
			continue
		}
		if found >= 0 {
			return h.buildAt(ctx, path, found, options)
		}
		if time.Now().After(deadline) {
			if outbound != nil && !cursor.lineStartUnknown {
				options.Pending = &PendingCall{ID: outbound.ToolUseID, Name: outbound.ToolName, Input: outbound.ToolInput, Time: h.now().UTC().Format(time.RFC3339Nano)}
				return h.buildAt(ctx, path, cursor.offset, options)
			}
			return nil, fmt.Errorf("transcript %s has no matching event yet (last candidate line %d)", path, lastLine)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("transcript wait: %w", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// lineWait — сколько ждать запись: не больше трети срока хука, остальное нужно
// судье. Срок вышел — ошибка
func lineWait(ctx context.Context, outbound bool) (time.Duration, error) {
	wait := transcriptWait
	if outbound {
		wait = outboundWait
	}
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/3)
	}
	if wait > 0 {
		return wait, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("transcript wait: %w", err)
	}
	return 0, fmt.Errorf("transcript wait: %w", context.DeadlineExceeded)
}

// buildOptions — настройки входа судьи по промпту хука и действию наружу
func (h Hook) buildOptions(outbound *OutboundEvent) Options {
	options := Options{CallsOnly: CallsOnly(h.Prompt), LastMessage: FinalOnly(h.Prompt), NoContext: NoContext(h.Prompt)}
	if outbound != nil {
		options.Answer = outbound.Text
	}
	return options
}

// buildAt строит вход судьи на записи по смещению offset (options.Pending —
// записи ещё нет, беседа берётся до offset); отмена ctx возвращает сразу, не
// дожидаясь разбора транскрипта
func (h Hook) buildAt(ctx context.Context, path string, offset int64, options Options) (*Input, error) {
	build := h.Build
	if build == nil {
		build = BuildInputAtOffset
	}
	type result struct {
		input *Input
		err   error
	}
	done := make(chan result, 1)
	go func() {
		input, err := build(ctx, path, offset, options)
		done <- result{input, err}
	}()
	select {
	case got := <-done:
		if got.input != nil {
			got.input.Location = h.now().Location()
		}
		return got.input, got.err
	case <-ctx.Done():
		return nil, fmt.Errorf("build claim-check input: %w", ctx.Err())
	}
}

type transcriptCursor struct {
	offset int64
	line   int
	// window — окно первого прохода с конца файла; 0 — initialTailWindow
	window int64
	// head — смещение первой целой строки, прочитанной первым проходом
	// (окном хвоста и его расширениями); tailEnd — размер файла при первом
	// проходе: окно window отсчитывается от него
	head, tailEnd int64
	// seen — размер файла при прошлом чтении дописанного
	seen int64
	// lineStartUnknown — в окне первого прохода не нашлось перевода строки:
	// offset стоит не на начале недописанной строки, её начало ищет
	// расширение окна
	lineStartUnknown bool
	// initial — последний проход был первым (по окну хвоста или его
	// расширению); expand — следующий проход дочитывает окно до вдвое
	// большего перед head
	initial, expand bool
}

// canExpand — первый проход можно расширить к началу файла: он ещё не дошёл
// до начала и до tailscan.Max, а superseded (ответ с текстом в окне при поиске
// последнего ответа) не перекрывает всё раннее
func (c *transcriptCursor) canExpand(superseded bool) bool {
	return c.initial && c.head > 0 && c.window < tailscan.Max && !superseded
}

// appendLineMax — предел строки, которую разбирает чтение дописанного
const appendLineMax = 32 << 20

// initialTailWindow — первое окно поиска события с конца транскрипта
const initialTailWindow = 1 << 20

// scanTranscriptTail consumes only complete JSONL records appended since the
// prior pass. The offset stays at the start of an incomplete trailing record.
func scanTranscriptTail(path string, cursor *transcriptCursor, fn func(*row)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	if cursor.expand {
		return scanTranscriptPrefix(f, cursor, fn)
	}
	if cursor.offset > 0 {
		return scanTranscriptAppends(f, info.Size(), cursor, fn)
	}
	return scanInitialTranscriptTail(f, info.Size(), cursor, fn)
}

func scanTranscriptAppends(f *os.File, size int64, cursor *transcriptCursor, fn func(*row)) error {
	cursor.initial = false
	if size == cursor.seen {
		// файл не вырос: недописанная строка за offset уже прочитана
		return nil
	}
	cursor.seen = size
	reader := bufio.NewReaderSize(io.NewSectionReader(f, cursor.offset, size-cursor.offset), 64*1024)
	var line []byte
	var lineLen int64
	skip := false
	for {
		chunk, err := reader.ReadSlice('\n')
		lineLen += int64(len(chunk))
		if errors.Is(err, bufio.ErrBufferFull) {
			// строка длиннее appendLineMax не бывает ответом агента: её
			// хвост пропускается до перевода строки, а не обрывает проверку
			skip = skip || len(line)+len(chunk) > appendLineMax
			if !skip {
				line = append(line, chunk...)
			}
			continue
		}
		if err != nil {
			// io.EOF: недописанная строка — с её начала читает следующий опрос
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read transcript: %w", err)
		}
		lineOffset := cursor.offset
		cursor.offset += lineLen
		cursor.line++
		data := append(line, chunk[:len(chunk)-1]...)
		tooLong := skip || len(data) > appendLineMax
		line, lineLen, skip = line[:0], 0, false
		if tooLong || !bytes.Contains(data, []byte(`"assistant"`)) {
			continue
		}
		e, err := transcript.ParseRecord(data)
		if err != nil || e.Type != "assistant" {
			continue
		}
		if blocks, err := transcript.ParseBlocks(e.Message.Content); err == nil {
			fn(&row{Line: cursor.line, Offset: lineOffset, E: e, Blocks: blocks})
		}
	}
}

func scanInitialTranscriptTail(f *os.File, size int64, cursor *transcriptCursor, fn func(*row)) error {
	if cursor.window == 0 {
		cursor.window = initialTailWindow
	}
	window := min(size, cursor.window)
	start := size - window
	cursor.initial = true
	buf := make([]byte, window)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return fmt.Errorf("read transcript tail: %w", err)
	}
	cursor.tailEnd = size
	buf, start, found := dropPartialFirstLine(buf, start, size)
	cursor.head = start
	cursor.lineStartUnknown = !found
	cursor.offset = scanTailLines(buf, start, cursor, fn)
	return nil
}

// scanTranscriptPrefix дочитывает окно первого прохода до вдвое большего:
// только часть перед cursor.head, cursor.offset (конец прочитанного) не
// меняется
func scanTranscriptPrefix(f *os.File, cursor *transcriptCursor, fn func(*row)) error {
	cursor.expand = false
	cursor.window *= 2
	end := cursor.head
	// окно отсчитывается от конца файла при первом проходе, а не от head:
	// отброшенная неполная строка на краю каждого куска не съедает окно
	start := min(max(cursor.tailEnd-cursor.window, 0), end)
	buf := make([]byte, end-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return fmt.Errorf("read transcript tail: %w", err)
	}
	buf, start, found := dropPartialFirstLine(buf, start, end)
	cursor.head = start
	next := scanTailLines(buf, start, cursor, fn)
	if cursor.lineStartUnknown && found {
		// нашлось начало недописанной строки: дописывание читается с него
		cursor.offset, cursor.lineStartUnknown = next, false
	}
	return nil
}

// dropPartialFirstLine отбрасывает начало buf до первой целой строки, если
// buf прочитан не с начала файла; end — смещение конца buf. found — начало
// строки нашлось (начало файла или перевод строки в buf)
func dropPartialFirstLine(buf []byte, start, end int64) ([]byte, int64, bool) {
	if start == 0 {
		return buf, start, true
	}
	i := bytes.IndexByte(buf, '\n')
	if i < 0 {
		return nil, end, false
	}
	return buf[i+1:], start + int64(i+1), true
}

// scanTailLines разбирает целые строки buf с ответом агента, начиная со
// смещения start; возвращает смещение после последней целой строки
func scanTailLines(buf []byte, start int64, cursor *transcriptCursor, fn func(*row)) int64 {
	for len(buf) > 0 {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		data := buf[:i]
		lineOffset := start
		cursor.line++
		if !bytes.Contains(data, []byte(`"assistant"`)) {
			buf = buf[i+1:]
			start += int64(i + 1)
			continue
		}
		e, err := transcript.ParseRecord(data)
		if err != nil || e.Type != "assistant" {
			buf = buf[i+1:]
			start += int64(i + 1)
			continue
		}
		blocks, err := transcript.ParseBlocks(e.Message.Content)
		if err == nil {
			fn(&row{Line: cursor.line, Offset: lineOffset, E: e, Blocks: blocks})
		}
		buf = buf[i+1:]
		start += int64(i + 1)
	}
	return start
}

// lastAnswerLine — номер и текст последней строки ответа агента с текстом
func lastAnswerLine(path string) (int, string, error) {
	line, text := 0, ""
	err := scanTranscript(path, []byte(`"assistant"`), func(n int, r *row) {
		if t := messageText(r.Blocks); t != "" {
			line, text = n, t
		}
	})
	return line, text, err
}

// scanTranscript разбирает только строки ответа агента с needle: транскрипт
// бывает в сотни МБ
func scanTranscript(path string, needle []byte, fn func(int, *row)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for n := 1; scanner.Scan(); n++ {
		data := scanner.Bytes()
		if !bytes.Contains(data, needle) || !bytes.Contains(data, []byte(`"assistant"`)) {
			continue
		}
		// Недописанная последняя строка не читается: её ждёт waitLine
		e, err := transcript.ParseRecord(data)
		if err != nil || e.Type != "assistant" {
			continue
		}
		// Строку с нечитаемыми блоками пропускаем: строку решения потом
		// разбирает BuildInput и вернёт её ошибку сам
		if blocks, err := transcript.ParseBlocks(e.Message.Content); err == nil {
			fn(n, &row{Line: n, E: e, Blocks: blocks})
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	return nil
}

func encodeInput(input *Input) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(input); err != nil {
		return "", fmt.Errorf("encode judge input: %w", err)
	}
	return b.String(), nil
}

// textKey — ключ текста письма: адресат не в ключе, как у understand-check
func textKey(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

func (h Hook) slots() int {
	if h.Slots > 0 {
		return h.Slots
	}
	return DefaultSlots
}

func (h Hook) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h Hook) warn(msg string, args ...any) {
	if h.Warn != nil {
		h.Warn(msg, args...)
	}
}

// fail пишет сбой и пропускает ход или письмо
func (h Hook) fail(entry Entry, started time.Time, reason string, err error) Outcome {
	entry.Outcome, entry.Reason, entry.Error = OutcomeError, reason, questioncheck.Excerpt(err.Error(), errorExcerpt)
	h.warn("claim check failed, let through", "event", entry.Event, "reason", reason, "error", err)
	h.finish(entry, started)
	return Outcome{Result: OutcomeError}
}

func (h Hook) finish(entry Entry, started time.Time) {
	entry.LatencyMS = h.now().Sub(started).Milliseconds()
	h.write(entry)
}

func (h Hook) write(entry Entry) {
	if err := questioncheck.AppendJSONL(JournalPath(h.StateDir), entry); err != nil {
		h.warn("claim check journal not written", "error", err)
	}
}

// reasonTail — что агент делает с флагом (вариант «а» карточки №38)
const reasonTail = "Проверь каждое утверждение или коротко ответь, чем оно уже проверено (вызов и его время). Чего проверить нечем — пометь как непроверенное."

// StopReason — текст блока Stop: флаги судьи как есть
func StopReason(flagged []Claim) string {
	var b strings.Builder
	b.WriteString("Проверка утверждений (claim-check): судья по ходу не нашёл проверки этих утверждений ответа.\n")
	writeFlags(&b, flagged)
	b.WriteString(reasonTail)
	return b.String()
}

// SendReason — текст отказа письму
func SendReason(flagged []Claim) string {
	var b strings.Builder
	b.WriteString("Проверка утверждений (claim-check): судья по ходу не нашёл проверки этих утверждений письма.\n")
	writeFlags(&b, flagged)
	b.WriteString(reasonTail)
	b.WriteString(" Исправь письмо и отправь заново; если флаг неверен, тот же текст без изменений пройдёт без повторной проверки.")
	return b.String()
}

func writeFlags(b *strings.Builder, flagged []Claim) {
	for _, c := range flagged {
		fmt.Fprintf(b, "- «%s» — %s: %s\n", c.Text, c.Verdict, c.Basis)
		if c.CouldCheck != "" {
			fmt.Fprintf(b, "  Чем проверить: %s\n", c.CouldCheck)
		}
	}
}

// v6 и v7: указатели отличают пропущенное или null поле от пустого значения
type finalVerdict struct {
	Final    *string `json:"final"`
	Sourced  *bool   `json:"sourced"`
	Marked   *bool   `json:"marked"`
	Evidence *string `json:"evidence"`
	// v7: вопрос пользователю или черновик людям
	Ask         *string `json:"ask"`
	AskKind     *string `json:"ask_kind"`
	AskMark     *bool   `json:"ask_mark"`
	CheckedLine *bool   `json:"checked_line"`
}

func (v finalVerdict) complete(withAsk bool) bool {
	if v.Final == nil || v.Sourced == nil || v.Marked == nil || v.Evidence == nil {
		return false
	}
	if !withAsk {
		return true
	}
	if v.Ask == nil || v.AskKind == nil || v.AskMark == nil || v.CheckedLine == nil {
		return false
	}
	switch *v.AskKind {
	case askQuestion, askDraft, "":
		return true
	}
	return false
}

// openFinal — итог есть, но не опирается на источник и не помечен
func (e Entry) openFinal() bool {
	return e.Final != nil && strings.TrimSpace(*e.Final) != "" && !*e.Sourced && !*e.Marked
}

const (
	askQuestion = "question"
	askDraft    = "draft"
)

// finalTail — что агент делает с возвратом итога. Первый ответ пользователь
// уже прочитал: подтверждённый итог он второй раз не читает, а неверный факт
// получает исправленным с первой строки, с названной ошибкой, иначе два
// ответа молча противоречат друг другу
const finalTail = "Прошлый ответ пользователь уже видит. Проверь утверждение и ответь по итогу проверки сразу, до другой работы. " +
	"Подтвердилось — одна короткая строка: чем и когда проверено; прошлый ответ не пересказывай. " +
	"Проверить нечем или проверка ещё идёт — одна короткая строка: что именно не проверено. " +
	"Неверно — исправленный ответ целиком: начни с верного факта и одной короткой фразой назови, что в прошлом ответе было неверно. " +
	"Вводных слов вроде «поправлю себя» и «уточню» не пиши."

// finalReasons — причины возврата агента: итог без источника (v6) и вопрос
// или черновик без строки ❓ или «Проверил: <id>» (v7). Пусто — пропуск
func finalReasons(e Entry) []string {
	var reasons []string
	if e.openFinal() {
		reasons = append(reasons, fmt.Sprintf("Итоговое утверждение: «%s». Чем проверить: %s. %s", *e.Final, strings.TrimRight(strings.TrimSpace(*e.Evidence), "."), finalTail))
	}
	if e.AskKind == nil {
		return reasons
	}
	const check = "Нет строки «Проверил: <id>». До показа %s проверяет свежий агент (общий CLAUDE.md, «Проверка свежим агентом»)%s, а под ним строку «Проверил: <id>», где id — метка этой проверки (вызов Agent или задача worker). Без проведённой проверки строку не пиши."
	switch *e.AskKind {
	case askQuestion:
		switch {
		case !*e.AskMark:
			reasons = append(reasons, fmt.Sprintf("Вопрос пользователю: «%s». %s", *e.Ask, unmarkedQuestion(*e.CheckedLine)))
		case !*e.CheckedLine:
			reasons = append(reasons, fmt.Sprintf("Вопрос пользователю: «%s». %s", *e.Ask, fmt.Sprintf(check, "вопрос", ": отдай ему вопрос со строкой «Искал» без своих выводов. Нашёл он ответ — сделай по нему и вопрос не задавай; не нашёл — повтори вопрос в строке ❓")))
		}
	case askDraft:
		if !*e.CheckedLine {
			reasons = append(reasons, fmt.Sprintf("Черновик людям: «%s». %s", *e.Ask, fmt.Sprintf(check, "черновик", "; после проверки покажи исправленный черновик")))
		}
	}
	return reasons
}

// unmarkedQuestion — подсказка на вопрос без строки ❓ (тикет
// claim-stop-card-reminder): вопрос, который уже задан с проверкой или стоит
// в доке, называют без повторной проверки; новый — проверяют и ставят в ❓ или,
// если ход начал не пользователь или он спит, отдают в док вопросов; молча не
// снимают. Ложный возврат (работа без ответа идёт дальше — граница
// fresh-check для условной фразы) агент закрывает одной строкой, не повторяя
// итог: о ложных тревогах этого хука пользователь 22.11 — «Ну заставят лишний
// раз агента проверить утверждение или же он ответит кратко, что всё верно»
// (tl 27d21ddd:19305; моё: слова сказаны об утверждениях, на вопросы перенесены
// по тому же доводу); тикет claim-stop-v7-future-decision. checked —
// строка «Проверил» уже есть
func unmarkedQuestion(checked bool) string {
	check := "проверь его свежим агентом (общий CLAUDE.md, «Проверка свежим агентом»): отдай ему вопрос со строкой «Искал» без своих выводов; нашёл он ответ — сделай по нему и вопрос не задавай. Не нашёл — "
	if checked {
		check = "он уже проверен: "
	}
	return "Нет строки ❓. Если работа без ответа пользователя идёт дальше (предложение вида «если нужно — скажи», ожидание других сессий), это не вопрос: ответь на этот пункт одной строкой «Вопроса нет: <почему>» и итог не повторяй. " +
		"Если работа ждёт ответа («после твоего „удали“ сделаю», «если скажешь „делай“, поставлю», «нужно твоё „да“»), это вопрос. Молча его снимать нельзя: сделай одно из трёх. " +
		"1) Вопрос уже стоит карточкой в доке вопросов, отдан тикетом админу пространства или задан раньше строкой ❓ с проверкой — так и напиши одной строкой, где он ждёт («карточка N ждёт ответа в доке вопросов»; для вопроса, заданного раньше, — с id его проверки), без ❓ или, если пользователь не спит, ❓-указателем со строкой «Проверил: <id>» той проверки; итог не повторяй, заново не проверяй. " +
		"2) Вопрос новый — " + check + "поставь вопрос в строку, которая начинается с ❓, с «Проверил: <id>» этой проверки; а если ход начал не пользователь или пользователь спит (fresh-check; autonomous-work, п. 3), отдай проверенный вопрос карточкой в док вопросов тикетом админу пространства, строкой ❓ — только HIGH и CRIT, и назови, где он ждёт. Журнал тикета и письмо местом для вопроса не считаются, даже с id проверки; прежнее сообщение — только с id его проверки. " +
		"3) Ответ больше не нужен — напиши одной строкой почему."
}

// ParseFinalVerdict — ответ судьи итога хода (схема v6: final, sourced,
// marked) для стенда claim-check-bench: итоговое утверждение и возврат, как
// у хука (finalReasons) — итог есть, не опирается на источник и не помечен
func ParseFinalVerdict(answer string) (final string, flagged bool, err error) {
	v, err := parseFinal(answer, false)
	if err != nil {
		return "", false, err
	}
	return *v.Final, strings.TrimSpace(*v.Final) != "" && !*v.Sourced && !*v.Marked, nil
}

func parseFinal(answer string, withAsk bool) (finalVerdict, error) {
	for i := strings.Index(answer, "{"); i >= 0; {
		var v finalVerdict
		if err := json.NewDecoder(strings.NewReader(answer[i:])).Decode(&v); err == nil && v.complete(withAsk) {
			if !withAsk {
				v.Ask, v.AskKind, v.AskMark, v.CheckedLine = nil, nil, nil, nil
			}
			return v, nil
		}
		next := strings.Index(answer[i+1:], "{")
		if next < 0 {
			break
		}
		i += next + 1
	}
	if withAsk {
		return finalVerdict{}, fmt.Errorf("invalid v7 judge answer")
	}
	return finalVerdict{}, fmt.Errorf("invalid v6 judge answer")
}
