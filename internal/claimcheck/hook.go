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
	"iter"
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
// проверки. На тексте для людей в ответе (Stop) флаг не даёт ходу закончиться,
// на письме другой сессии (PreToolUse SendMessage) — отклоняет письмо.
// Флаг просит агента проверить утверждение или коротко ответить, что оно
// проверено. Сбой судьи ход и письмо не держит: исход — в журнале, сбои
// подряд — уведомлением.

// Исходы в журнале claim-check.jsonl
const (
	OutcomeBlock          = "block"
	OutcomeDeny           = "deny"
	OutcomePass           = "pass"
	OutcomeSkip           = "skip"
	OutcomeError          = "error"
	OutcomeUnknownVerdict = "unknown_verdict"
	OutcomeRetrySame      = "retry_same"
	OutcomeQueueTimeout   = "queue_timeout"
	OutcomeSecondAnswer   = "second_answer"
	OutcomeRecovered      = "recovered"
	// OutcomeSettled — в перезаливаемом документе нет ни одной новой строки:
	// судья не зовётся
	OutcomeSettled = "settled"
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
	// WorkerDir — задачи бойцов worker, по папке на номер; пусто — их отчётов у
	// судьи нет
	WorkerDir string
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
	// LateMarks — метки времени письма или текста людям, которые позже
	// отправки (marks.Late); nil — метки не проверяются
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
	// Facts — все утверждения возврата Stop, Final — первое из них. Partial —
	// остальное в текстах судья не сверил. Beside — источник Final стоит в тексте
	// рядом с ним, других утверждений без проверки не нашлось
	Facts      []Fact `json:"facts,omitempty"`
	Partial    bool   `json:"partial,omitempty"`
	Beside     bool   `json:"beside,omitempty"`
	Time       string `json:"time"`
	Session    string `json:"session,omitempty"`
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript,omitempty"`
	Event      string `json:"event"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
	// LatencyMS — от начала хука до исхода; SlotWaitMS — из них ожидание места
	LatencyMS  int64 `json:"latency_ms"`
	SlotWaitMS int64 `json:"slot_wait_ms"`
	Claims     int   `json:"claims"`
	Flags      int   `json:"flags"`
	Unknown    int   `json:"unknown,omitempty"`
	// TimeMarks — метки письма или текста людям позже отправки: строки deny,
	// retry_same и error по меткам (sendMarks). В старых строках block они есть
	// и у Stop
	TimeMarks []TimeMark `json:"time_marks,omitempty"`
	// Flagged — утверждения с флагом: по ним меряют реакцию агента
	Flagged       []Claim        `json:"flagged,omitempty"`
	UnknownClaims []UnknownClaim `json:"unknown_claims,omitempty"`
	// Key — ключ текста письма: повтор того же текста проходит
	Key string `json:"key,omitempty"`
	// Channel — канал действия наружу (outbound): jira, bitbucket, google…
	Channel string `json:"channel,omitempty"`
	// Settled — сколько фраз документа не показано судье: они пропущены раньше
	Settled int                  `json:"settled,omitempty"`
	Account string               `json:"account,omitempty"`
	Model   string               `json:"model,omitempty"`
	Usage   *questioncheck.Usage `json:"usage,omitempty"`
	// Answer — начало второго ответа после блока (second_answer): его
	// ошибки меряют отдельно, судья его судит, но не возвращает
	Answer string `json:"answer,omitempty"`
	// Second — это второй ответ: факт, найденный в нём, агенту не назван
	Second        bool   `json:"second,omitempty"`
	Note          string `json:"note,omitempty"`
	AfterFailures int    `json:"after_failures,omitempty"`
	FailingSince  string `json:"failing_since,omitempty"`
}

// TimeMark — метка времени текста позже его отправки
type TimeMark struct {
	Text string `json:"text"`
	// AheadS — на сколько секунд метка позже отправки
	AheadS int `json:"ahead_s"`
	// InDraft — метка стоит в самом тексте для людей
	InDraft bool `json:"in_draft,omitempty"`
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
	// LastMessage — ответ целиком: по нему ищется его запись в транскрипте
	LastMessage string
	// Draft — текст для людей из ответа (FindDraft): судится только он. Пусто —
	// судить нечего
	Draft string
	// beforeShow — текста в транскрипте ещё нет: его проверяют до показа
	beforeShow bool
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
	// Document — id документа, который Text заменяет целиком; его фразы,
	// пропущенные в прошлых версиях, судье не идут. Пусто — памяти нет
	Document string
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

// Stop сверяет метки времени каждого ответа в конце хода, а текст для людей из
// него отдаёт судье; промпт хука — PromptOutbound. Второй ответ после блока
// (stop_hook_active) судья смотрит, но не возвращает: один круг на ход, его
// исход — в журнал, откуда его берёт пометка на экране (StopMark)
func (h Hook) Stop(ctx context.Context, event StopEvent) Outcome {
	started := h.now()
	entry := Entry{Time: started.Format(time.RFC3339), Session: event.Name, SessionID: event.SessionID,
		Transcript: event.TranscriptPath, Event: EventStop, Prompt: h.Prompt}
	started = h.answerClock(event.LastMessage, started)
	late := h.stopLateMarks(event, started)
	if !event.StopHookActive {
		if err := h.dropReturn(event.SessionID); err != nil {
			h.warn("claim check return not dropped", "error", err)
		}
	}
	if event.Draft == "" {
		return h.stopPlain(entry, event, late, started)
	}
	entry.Channel = draftChannel
	if event.StopHookActive {
		entry.Answer, entry.Second = questioncheck.Excerpt(event.Draft, answerExcerpt), true
	}
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	judged := entry
	reason, err := h.stopReason(ctx, event, &judged, started)
	if err == nil {
		entry = judged
	}
	if event.StopHookActive {
		// Второй ответ судья смотрит, но не возвращает. Исход — в полях записи,
		// без них судья не ответил
		reason = ""
	}
	if reason == "" && len(late) == 0 {
		switch {
		case event.StopHookActive:
			entry.Outcome = OutcomeSecondAnswer
		case err != nil:
			return Outcome{Result: judged.Outcome}
		default:
			entry.Outcome = OutcomePass
		}
		h.finish(entry, started)
		return Outcome{Result: entry.Outcome}
	}
	return h.stopBlock(entry, reason, FindDraft(event.LastMessage), late, started)
}

// stopPlain — ответ без текста для людей: судьи нет, сверяется только время
func (h Hook) stopPlain(entry Entry, event StopEvent, late []TimeMark, started time.Time) Outcome {
	switch {
	case len(late) > 0:
		if event.StopHookActive {
			entry.Answer = questioncheck.Excerpt(event.LastMessage, answerExcerpt)
		}
		return h.stopBlock(entry, "", Draft{}, late, started)
	case event.StopHookActive:
		return Outcome{Result: OutcomeSecondAnswer}
	case strings.TrimSpace(event.LastMessage) == "":
		return Outcome{Result: OutcomeSkip}
	}
	return Outcome{Result: OutcomePass}
}

// stopBlock — возврат ответа: reason — причина от судьи, late — метки времени
func (h Hook) stopBlock(entry Entry, reason string, found Draft, late []TimeMark, started time.Time) Outcome {
	if len(late) > 0 {
		entry.TimeMarks = late
		if reason == "" {
			reason = lateReason(late, started)
			if slices.ContainsFunc(late, func(m TimeMark) bool { return m.InDraft }) {
				if hasVerified(found) {
					reason += " Текст остаётся в силе — начни эту строку с «" + confirmMark + ":». " + confirmAsk
				}
			}
		} else {
			reason += "\n\n" + lateBesideReason(late, started)
		}
	}
	entry.Outcome = OutcomeBlock
	h.finish(entry, started)
	return Outcome{Block: true, Reason: reason, Result: OutcomeBlock}
}

// stopReason — причина возврата ответа от судьи; пусто — замечаний нет.
// Ошибка — сбой судьи или входа: она уже в журнале, исход — в entry.Outcome
func (h Hook) stopReason(ctx context.Context, event StopEvent, entry *Entry, started time.Time) (string, error) {
	found := FindDraft(event.LastMessage)
	texts := h.openDraft(event.SessionID, event.Draft, found)
	for i := range texts {
		entry.Settled += texts[i].hidden()
	}
	if openText(texts) == "" {
		// Весь текст судья пропустил раньше: утверждений без проверки в нём нет
		none, yes, no := "", true, false
		entry.Final, entry.Evidence, entry.Sourced, entry.Marked = &none, &none, &yes, &no
		return "", nil
	}
	event.Draft = openText(texts)
	facts, isPartial, err := h.findFacts(ctx, event, found, texts, entry, started)
	if err != nil {
		return "", err
	}
	if len(facts) == 0 {
		entry.Partial, entry.Beside = isPartial, entry.openFinal()
		if !isPartial {
			if err := settleDraft(texts); err != nil {
				h.warn("claim check draft state not written", "error", err)
			}
		}
		return "", nil
	}
	if !event.StopHookActive {
		entry.Facts, entry.Partial = facts, isPartial
		if err := h.expectReply(event.SessionID, facts, isPartial, texts); err != nil {
			h.warn("claim check return not stored", "error", err)
		}
	}
	return draftReason(facts, isPartial, found), nil
}

// Fact — утверждение текста для людей без проверки, источника и пометки
type Fact struct {
	Claim string `json:"claim"`
	// To — адресаты текстов, где оно стоит
	To []string `json:"to,omitempty"`
	// Evidence — чем его проверить
	Evidence string `json:"evidence,omitempty"`
}

// factsLimit — сколько раз судья смотрит тексты ответа: одного вызова хватает на одно
// утверждение
const factsLimit = 5

// findFacts — утверждения без проверки в текстах texts. Судья называет одно, поэтому
// его зовут снова, уже без названного: после подтверждения и после «без правок»
// текст зеленеет, и сверен он должен быть весь. Второй ответ не возвращают, ему
// хватает первого утверждения. isPartial — часть текстов не сверена. Запись entry —
// о первом утверждении, а если их нет — о последнем с источником рядом с ним
func (h Hook) findFacts(ctx context.Context, event StopEvent, found Draft, texts []draftText, entry *Entry, started time.Time) (facts []Fact, isPartial bool, err error) {
	// Повторные вызовы не съедают весь срок хука: найденное надо успеть вернуть
	again, cancel := context.WithTimeout(ctx, h.Budget*9/10)
	defer cancel()
	judged := *entry
	var usage questioncheck.Usage
	defer func() {
		if usage != (questioncheck.Usage{}) {
			entry.Usage = &usage
		}
	}()
	// Вход собирают один раз: длинный транскрипт читается секундами, а у повторных
	// вызовов другой в нём только текст
	input, err := h.draftInput(ctx, event, found)
	if err != nil {
		entry.Outcome = h.fail(*entry, started, FailInput, err).Result
		return nil, true, err
	}
	for range factsLimit {
		open := openText(texts)
		if open == "" {
			return facts, false, nil
		}
		asked := *input
		asked.Answer = mask(open)
		judged.Usage = nil
		_, err := h.verdict(ctx, &judged, &asked, started)
		if judged.Usage != nil {
			usage = usage.Add(*judged.Usage)
		}
		// Дальше замечаний нет — в записи остаётся утверждение с источником рядом
		if len(facts) == 0 && (err != nil || entry.Final == nil || judged.openFinal()) {
			*entry = judged
		}
		//nolint:error-masking // найденное уже возвращается агенту, а о сбое говорит isPartial: остаток не считается сверенным
		if err != nil {
			if len(facts) == 0 {
				return nil, true, err
			}
			h.warn("claim check draft judged in part", "error", err)
			return facts, true, nil
		}
		ctx = again
		if !judged.openFinal() {
			return facts, false, nil
		}
		isOpen := unsourced(judged, open) || lacksSource(texts, *judged.Final)
		to := cutClaim(texts, *judged.Final)
		if len(to) == 0 && len(facts) > 0 {
			// Слов судьи в остатке нет: он повторил уже вырезанное
			return facts, true, nil
		}
		if isOpen {
			facts = append(facts, Fact{Claim: strings.TrimSpace(*judged.Final), To: to,
				Evidence: strings.TrimRight(strings.TrimSpace(*judged.Evidence), ".")})
		}
		if event.StopHookActive && len(facts) > 0 {
			return facts, true, nil
		}
		if len(to) == 0 {
			// Слов судьи в текстах нет: не вырезать, и он назвал бы их снова
			return facts, true, nil
		}
	}
	return facts, openText(texts) != "", nil
}

// draftInput — вход судьи о текстах event.Draft
func (h Hook) draftInput(ctx context.Context, event StopEvent, found Draft) (*Input, error) {
	build := h.stopInput
	if event.beforeShow {
		build = h.textInput
	}
	input, err := build(ctx, event)
	if err != nil {
		return nil, err
	}
	input.Channel = draftChannel
	if input.Reviews, err = h.reviewReports(ctx, event.TranscriptPath, found, answerWords(event.Draft)); err != nil {
		// Без отчётов судья строже, но проверка идёт
		h.warn("claim check reviews not read", "error", err)
	}
	if input.Confirmed, err = h.confirmedReplies(event.SessionID); err != nil {
		// Без прошлых ответов судья строже, но проверка идёт
		h.warn("claim check replies not read", "error", err)
	}
	return input, nil
}

// cyprusZone — пояс пометки «по Кипру»
const cyprusZone = "Asia/Nicosia"

// namesCyprus — в тексте есть «по Кипру», при любом регистре и пробелах
func namesCyprus(text string) bool {
	return strings.Contains(strings.ToLower(strings.Join(strings.Fields(text), " ")), "по кипру")
}

// answerClock — время отправки в поясе ответа. Если в ответе есть «по Кипру»,
// то и время без пометки в нём кипрское: пометку у одного из времён агент
// пропускает, а время верное. Письмам пояс не меняется: без пометки в них
// время машины
func (h Hook) answerClock(answer string, sent time.Time) time.Time {
	if !namesCyprus(answer) {
		return sent
	}
	loc, err := time.LoadLocation(cyprusZone)
	if err != nil {
		h.warn("claim check answer time zone not loaded", "error", err)
		return sent
	}
	return sent.In(loc)
}

// stopLateMarks — метки ответа и текста для людей в нём позже отправки. Текст
// сверяется и отдельно: в ответе он часто стоит в кавычках кода, а метки в них
// считаются цитатой. Второй ответ в одну строку — объяснение, что это за время
func (h Hook) stopLateMarks(event StopEvent, sent time.Time) []TimeMark {
	if event.StopHookActive && isOneLine(event.LastMessage) {
		return nil
	}
	late := h.lateMarks(event.Draft, sent)
	for i := range late {
		late[i].InDraft = true
	}
	for _, mark := range h.lateMarks(event.LastMessage, sent) {
		if !slices.ContainsFunc(late, func(m TimeMark) bool { return m.Text == mark.Text }) {
			late = append(late, mark)
		}
	}
	if len(late) == 0 {
		return nil
	}
	// Время в тексте, прошедшем проверку до показа, агент уже сверил
	for _, c := range h.passed(event.SessionID).passedOf(FindDraft(event.LastMessage)) {
		known := h.lateMarks(c.Own, sent)
		late = slices.DeleteFunc(late, func(m TimeMark) bool {
			return slices.ContainsFunc(known, func(k TimeMark) bool { return k.Text == m.Text })
		})
	}
	return late
}

// isOneLine — ответ в одну строку, не считая пометки «ПРОВЕРЕНО БЕЗ ПРАВОК» и
// номера проверки
func isOneLine(answer string) bool {
	count := 0
	for line := range strings.Lines(answer) {
		if strings.TrimSpace(line) != "" && !strings.Contains(line, cleanMark) && !checkedLine().MatchString(line) {
			count++
		}
	}
	return count <= 1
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

// lateSendReason — текст отказа письму по меткам позже его отправки
func lateSendReason(late []TimeMark, sent time.Time) string {
	clock, command := lateClock(late, sent)
	return fmt.Sprintf("Время в письме позже его отправки в %s: %s. Если это время проверки, выполни %s, перепроверь факт и поставь время из вывода. Если это время будущего события (срок, таймер), отправь то же письмо без изменений: повтор пройдёт без этой проверки.",
		clock, quoteLate(late), command)
}

// lateReason — причина возврата ответа по меткам позже его отправки
func lateReason(late []TimeMark, sent time.Time) string {
	clock, command := lateClock(late, sent)
	return fmt.Sprintf("Время в ответе позже его отправки в %s: %s. Если это время проверки, выполни %s, перепроверь факт и поставь время из вывода. Если это время будущего события (срок, таймер), ответь одной строкой, что это за время, и итог не повторяй.", clock, quoteLate(late), command)
}

// lateBesideReason — то же рядом с возвратом судьи: ответ нужен один
func lateBesideReason(late []TimeMark, sent time.Time) string {
	clock, command := lateClock(late, sent)
	return fmt.Sprintf("Время в ответе позже его отправки в %s: %s. Учти это в том же ответе, отдельного не пиши. Если это время проверки, выполни %s, перепроверь факт и поставь время из вывода, а ошибочное не повторяй. Если это время будущего события (срок, таймер), назови его сроком.", clock, quoteLate(late), command)
}

// lateClock — время отправки в поясе первой метки и команда, которая его даёт;
// у метки без пояса — пояс sent
func lateClock(late []TimeMark, sent time.Time) (clock, command string) {
	const cyprusFormat, cyprusDate = "15:04:05 по Кипру", "TZ=" + cyprusZone + " date"
	text := strings.ToLower(late[0].Text)
	switch {
	case namesCyprus(text):
		if loc, err := time.LoadLocation(cyprusZone); err == nil {
			return sent.In(loc).Format(cyprusFormat), cyprusDate
		}
	case strings.Contains(text, "мск"):
		if loc, err := time.LoadLocation("Europe/Moscow"); err == nil {
			return sent.In(loc).Format("15:04:05 мск"), "TZ=Europe/Moscow date"
		}
	case strings.Contains(text, "utc"):
		return sent.UTC().Format("15:04:05 UTC"), "date -u"
	case strings.Contains(text, "cet"):
		return sent.In(time.FixedZone("CET", 3600)).Format("15:04:05 CET"), "date"
	case sent.Location().String() == cyprusZone:
		return sent.Format(cyprusFormat), cyprusDate
	}
	return sent.Format("15:04:05"), "date"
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
// отправленном в 11:05, проходили. Тот же текст после отказа проходит: метка
// бывает временем события. Пустой Result — меток нет или повтор, письмо идёт
// дальше.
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
// (retry_same); изменённый судится заново, сколько бы отказов ни было в ходе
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

// Outbound судит текст людям от имени пользователя до отправки: сначала
// проверяются поздние метки времени, затем судья с промптом PromptOutbound.
// Утверждения о состоянии и о действиях других людей без подтверждающего
// вызова в сессии получают отказ. Повтор снимает только тот отказ, который уже
// был: после отказа по меткам утверждения текста судятся впервые. Для любого действия от имени пользователя нужны те
// же проверки, что и для сообщений в консоли.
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
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	statePath, err := h.sendStatePath(event.SessionID)
	if err != nil {
		return h.fail(entry, started, FailState, err)
	}
	statePath = strings.TrimSuffix(statePath, ".json") + ".outbound.json"
	doc := h.openDocument(event)
	entry.Settled = doc.hidden()
	if doc.open == "" {
		entry.Outcome = OutcomeSettled
		h.finish(entry, started)
		return Outcome{Result: OutcomeSettled}
	}
	input, err := h.waitLine(ctx, event.TranscriptPath, Options{Answer: doc.open}, &event, false, func(r *row) bool {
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
	outcome := h.judgeText(ctx, entry, statePath, event.SessionID, event.TranscriptPath, input, started, func(e Entry, _ Verdict) string {
		entry = e
		// Источник ищется в том, что видел судья: ссылка у пропущенной
		// строки новую с теми же словами не подтверждает
		return OutboundReason(e, event.Channel, doc.open)
	})
	if err := h.settleDocument(doc, entry, outcome.Result); err != nil {
		h.warn("claim check document state not written", "document", event.Document, "error", err)
	}
	return outcome
}

// OutboundReason — текст отказа действию наружу по ответу судьи; пусто —
// утверждения без источника нет или оно помечено
//
// Источник в самом утверждении снимает отказ, даже если судья его не учёл:
// на одном и том же тексте со ссылкой он то пропускал, то отказывал.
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

// draftReason — причина возврата ответа с утверждениями facts без проверки.
// Черновик пользователь уже видит и может отправить: возврат просит исправленный
// текст, а не молчаливую замену. isPartial — остальное в текстах ещё не сверено
func draftReason(facts []Fact, isPartial bool, found Draft) string {
	named := fmt.Sprintf("есть утверждение без проверки в этой сессии: «%s». Чем проверить: %s. ", facts[0].Claim, facts[0].Evidence)
	check, line, number := "проверь утверждение", "одна короткая строка", ""
	if len(facts) > 1 {
		var list strings.Builder
		for i, fact := range facts {
			fmt.Fprintf(&list, "%d. «%s». Чем проверить: %s.\n", i+1, fact.Claim, fact.Evidence)
		}
		named = "есть утверждения без проверки в этой сессии:\n" + list.String()
		check, line, number = "проверь каждое", "на каждое своя короткая строка с его номером", "1 — "
	}
	confirm := "Подтвердилось — " + line + ": " + number + "чем и когда проверено"
	if !isPartial {
		confirm += "; текст не повторяй"
	}
	confirm += ". "
	if hasVerified(found) {
		confirm = "Подтвердилось — " + line + " «" + confirmMark + ": " + number + "<чем и когда проверено>». "
		if len(facts) > 1 {
			confirm += "Текст, у которого подтверждено не всё, зелёным не станет. "
		}
	}
	switch {
	case isPartial && hasVerified(found):
		confirm += "Остальное в текстах ещё не сверено: сначала прогони `" + CheckCommand + "`, а под этой строкой дай проверенные тексты ещё раз целиком, с адресатами и номерами проверок. "
	case isPartial:
		confirm += "Остальное в тексте ещё не сверено, поэтому после свежего агента прогони `" + CheckCommand + "` и только потом дай его целиком под пометкой «" + verifiedMark + "». "
	case hasVerified(found):
		confirm += confirmAsk + " "
	}
	return "Проверка утверждений (claim-check): в тексте для людей " + named +
		"Пользователь этот текст уже видит и может отправить: " + check + " и ответь сразу, до другой работы. " + confirm +
		fmt.Sprintf("Неверно — одной фразой назови, что было неверно, и напиши «Текст <кому> на проверке», а сам исправленный текст пока не показывай. "+
			"Когда свежий агент его пропустит, прогони `%s` и дай весь текст, над ним «%s: <адресат>», под ним «Проверил: <id>». "+
			"Проверить нечем — назови источник в самом тексте или скажи одной строкой, что именно не проверено.", CheckCommand, verifiedMark)
}

// hasVerified — в ответе есть текст, который пропустил свежий агент: после
// возврата его рамка зеленеет по строке confirmMark
func hasVerified(found Draft) bool {
	return slices.ContainsFunc(found.Marks, Mark.isVerified)
}

// isVerified — «ТЕКСТ ПРОВЕРЕН» с номером проверки
func (m Mark) isVerified() bool { return m.Kind == markKinds[verifiedMark] && m.Checked }

// confirmAsk — о чём не писать рядом с confirmMark: итог с адресатами рисует под
// этой строкой мод answer-draft. Прежняя рамка к тому времени бывает за верхом
// экрана и там не меняется
const confirmAsk = "Тексты, адресатов и номера проверок не повторяй: под этой строкой встанет зелёная «ПРОВЕРЕНО» с адресатами."

// GreenAsk — просьба подтвердить тексты после возврата не из-за фактов: агент
// сверил замечание, и они остаются в силе
func GreenAsk(answer string) string {
	if !hasVerified(FindDraft(answer)) {
		return ""
	}
	return "Рамка проверенного текста на экране после возврата жёлтая, и пользователь его не отправит. Текст остаётся в силе — ответь одной короткой строкой «" + confirmMark + ": <что сверено>». " + confirmAsk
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
	at, size := locate(text, final)
	if size == 0 {
		return false
	}
	// Концы предложений — по всему тексту: заглавная буква после точки бывает
	// первой буквой самого утверждения
	start, end := 0, len(text)
	after := at + len(strings.TrimRight(text[at:at+size], ".!? \n"))
	for stop := range sentenceStops(text) {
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

// sentenceStops — смещения знаков, которыми кончаются предложения text
func sentenceStops(text string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for pos := 0; pos < len(text); {
			m := sentenceEnd().FindStringSubmatchIndex(text[pos:])
			if m == nil {
				return
			}
			stop := pos + max(m[2], m[4], m[6], m[8])
			pos = stop + 1
			if !yield(stop) {
				return
			}
		}
	}
}

// judgeText судит текст письма или действия наружу: повтор того же текста
// после отказа проходит (retry_same), другой текст судится всегда: отказы
// соседним текстам хода о нём ничего не говорят. reason — текст отказа по ответу судьи; пусто — пропуск
func (h Hook) judgeText(ctx context.Context, entry Entry, statePath, session, transcript string, input *Input, started time.Time, reason func(Entry, Verdict) string) Outcome {
	// Одно письмо судится одним судьёй: тот же текст, пришедший параллельно,
	// ждёт здесь записи отказа и уходит retry_same (ревью Terra 5ec62fa, п. 3)
	unlock, err := lockWithin(ctx, filepath.Join(h.SlotDir, "send", session+"-"+entry.Key+".lock"))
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
	// попал бы к судье. Свой ключ здесь не перепроверяется: его пишет только
	// держатель блокировки письма, взятой выше
	err = withFileLock(statePath+".lock", func() error {
		state, err := h.readSendState(statePath, turn)
		if err != nil {
			return err
		}
		state.Keys = append(state.Keys, entry.Key)
		return writeJSON(statePath, state)
	})
	if err != nil {
		return h.fail(entry, started, FailState, fmt.Errorf("deny not stored, letter let through: %w", err))
	}
	entry.Outcome = OutcomeDeny
	h.finish(entry, started)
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
		v, parseErr := parseFinal(answer)
		if parseErr != nil {
			h.fail(*entry, started, FailParse, parseErr)
			h.judgeFailed(FailParse, h.now())
			entry.Outcome = OutcomeError
			return Verdict{}, parseErr
		}
		entry.Final, entry.Sourced, entry.Marked, entry.Evidence = v.Final, v.Sourced, v.Marked, v.Evidence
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
	return h.waitLine(ctx, event.TranscriptPath, Options{Answer: event.Draft}, nil, true, func(r *row) bool {
		got := normalizeSpace(messageText(r.Blocks))
		return got != "" && (strings.Contains(want, got) || strings.Contains(got, want))
	})
}

// sendInput — вход судьи на вызове письма: строка с tool_use этого вызова
func (h Hook) sendInput(ctx context.Context, event SendEvent) (*Input, error) {
	return h.waitLine(ctx, event.TranscriptPath, Options{}, nil, false, func(r *row) bool {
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
	if outbound != nil && outbound.ToolUseID == "" {
		// Текст проверяют до показа: записи о нём не будет, ждать её незачем
		wait = 0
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

// reasonTail — что агент делает с флагом
const reasonTail = "Проверь каждое утверждение или коротко ответь, чем оно уже проверено (вызов и его время). Чего проверить нечем — пометь как непроверенное."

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

// finalVerdict — ответ судьи по схеме v6: указатели отличают пропущенное или
// null поле от пустого значения
type finalVerdict struct {
	Final    *string `json:"final"`
	Sourced  *bool   `json:"sourced"`
	Marked   *bool   `json:"marked"`
	Evidence *string `json:"evidence"`
}

func (v finalVerdict) complete() bool {
	return v.Final != nil && v.Sourced != nil && v.Marked != nil && v.Evidence != nil
}

// openFinal — утверждение есть, но не опирается на источник и не помечен
func (e Entry) openFinal() bool {
	return e.Final != nil && strings.TrimSpace(*e.Final) != "" && !*e.Sourced && !*e.Marked
}

// ParseFinalVerdict — ответ судьи по схеме v6 (final, sourced, marked) для
// стенда claim-check-bench: утверждение и возврат, как у хука (openFinal) —
// оно есть, не опирается на источник и не помечено
func ParseFinalVerdict(answer string) (final string, flagged bool, err error) {
	v, err := parseFinal(answer)
	if err != nil {
		return "", false, err
	}
	return *v.Final, strings.TrimSpace(*v.Final) != "" && !*v.Sourced && !*v.Marked, nil
}

func parseFinal(answer string) (finalVerdict, error) {
	for i := strings.Index(answer, "{"); i >= 0; {
		var v finalVerdict
		if err := json.NewDecoder(strings.NewReader(answer[i:])).Decode(&v); err == nil && v.complete() {
			return v, nil
		}
		next := strings.Index(answer[i+1:], "{")
		if next < 0 {
			break
		}
		i += next + 1
	}
	return finalVerdict{}, fmt.Errorf("invalid v6 judge answer")
}
