package claimcheck

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// stubJudge — судья-заглушка: ответ по учётке, задержка, счёт вызовов и
// одновременных вызовов
type stubJudge struct {
	answer   func(account string) (string, error)
	delay    time.Duration
	calls    atomic.Int64
	running  atomic.Int64
	maxSeen  atomic.Int64
	mu       sync.Mutex
	accounts []string
}

type heldJudge struct {
	entered chan struct{}
	release chan struct{}
}

func (*heldJudge) Model() string { return "stub/held" }

func (j *heldJudge) Ask(ctx context.Context, _, _ string) (string, questioncheck.Usage, error) {
	select {
	case j.entered <- struct{}{}:
	case <-ctx.Done():
		return "", questioncheck.Usage{}, ctx.Err()
	}
	select {
	case <-j.release:
		answer, _ := okFinal("")
		return answer, questioncheck.Usage{}, nil
	case <-ctx.Done():
		return "", questioncheck.Usage{}, ctx.Err()
	}
}

func (s *stubJudge) Model() string { return "stub/high" }

func (s *stubJudge) Ask(ctx context.Context, account, _ string) (string, questioncheck.Usage, error) {
	s.calls.Add(1)
	s.mu.Lock()
	s.accounts = append(s.accounts, account)
	s.mu.Unlock()
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for {
		seen := s.maxSeen.Load()
		if n <= seen || s.maxSeen.CompareAndSwap(seen, n) {
			break
		}
	}
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return "", questioncheck.Usage{}, ctx.Err()
		}
	}
	answer, err := s.answer(account)
	return answer, questioncheck.Usage{InputTokens: 10, OutputTokens: 2}, err
}

func answerOf(claims ...Claim) func(string) (string, error) {
	data, _ := json.Marshal(map[string]any{"claims": claims})
	return func(string) (string, error) { return string(data), nil }
}

// finalOf — ответ судьи текста для людей
func finalOf(final string, sourced, marked bool) func(string) (string, error) {
	return func(string) (string, error) {
		return fmt.Sprintf(`{"final":%q,"sourced":%t,"marked":%t,"evidence":"go test"}`, final, sourced, marked), nil
	}
}

var (
	flagFinal = finalOf("тест прошёл", false, false)
	okFinal   = finalOf("тест прошёл", true, false)
)

var (
	flagClaim  = Claim{Text: "тест прошёл", Verdict: VerdictUnchecked, Basis: "нет", CouldCheck: "go test"}
	okClaim    = Claim{Text: "файл есть", Verdict: VerdictChecked, Basis: "Read 10:00"}
	bogusClaim = Claim{Text: "не факт", Verdict: "нет утверждения о факте", Basis: "нет"}
)

func testHook(t *testing.T, judge Asker) Hook {
	t.Helper()
	root := t.TempDir()
	return Hook{Judge: judge, StateDir: filepath.Join(root, "state"), SlotDir: filepath.Join(root, "run", "claimcheck"),
		Budget: 10 * time.Second, SlotPoll: 10 * time.Millisecond, Warn: func(string, ...any) {}}
}

// stopHook — хук claim-stop: судья текста для людей
func stopHook(t *testing.T, judge Asker) Hook {
	t.Helper()
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	return h
}

const (
	// lastAnswer — текст для людей, draftAnswer — ответ, в котором он показан
	lastAnswer  = "Готово: тест прошёл, файл есть."
	draftAnswer = "**ЧЕРНОВИК, НА ПРОВЕРКЕ**\n" + lastAnswer
)

func stopTranscript(t *testing.T) string {
	return fixture(t,
		ev("user", "2026-01-01T00:00:00Z", "сделай"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "Bash", "input": map[string]any{"command": "go test"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "ok"}}}},
		ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": draftAnswer}}),
	)
}

func stopEvent(t *testing.T) StopEvent {
	return StopEvent{SessionID: "s1", TranscriptPath: stopTranscript(t), LastMessage: draftAnswer, Draft: FindDraft(draftAnswer).Text}
}

func journal(t *testing.T, h Hook) []Entry {
	t.Helper()
	f, err := os.Open(JournalPath(h.StateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Entry
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var e Entry
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func outcomes(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Outcome)
	}
	return out
}

// letterEvent — письмо «тест прошёл» и его вызов в транскрипте
func letterEvent(t *testing.T) SendEvent {
	return SendEvent{SessionID: "s1", TranscriptPath: sendTranscript(t, "тест прошёл"), ToolUseID: "send0", Text: "тест прошёл"}
}

func TestSendFlagDeniesWithReason(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim, flagClaim)}
	h := testHook(t, judge)
	got := h.Send(context.Background(), letterEvent(t))
	if !got.Block || got.Result != OutcomeDeny {
		t.Fatalf("outcome %+v", got)
	}
	for _, want := range []string{"«тест прошёл» — unchecked: нет", "go test",
		"Проверь каждое утверждение или коротко ответь, чем оно уже проверено (вызов и его время). Чего проверить нечем — пометь как непроверенное."} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason lacks %q:\n%s", want, got.Reason)
		}
	}
	if strings.Contains(got.Reason, "файл есть") {
		t.Errorf("checked claim in reason:\n%s", got.Reason)
	}
	entries := journal(t, h)
	if len(entries) != 1 || entries[0].Outcome != OutcomeDeny || entries[0].Claims != 2 || entries[0].Flags != 1 || entries[0].Usage == nil {
		t.Fatalf("journal %+v", entries)
	}
}

func TestSendWithoutFlagsPasses(t *testing.T) {
	h := testHook(t, &stubJudge{answer: answerOf(okClaim, Claim{Text: "x", Verdict: VerdictUncheckedMarked})})
	if got := h.Send(context.Background(), letterEvent(t)); got.Block || got.Result != OutcomePass {
		t.Fatalf("outcome %+v", got)
	}
	if got := outcomes(journal(t, h)); !slices.Equal(got, []string{OutcomePass}) {
		t.Fatalf("journal %v", got)
	}
}

// Второй ответ после блока судится, но не возвращается; его текст и исход
// суда — в журнале
func TestStopHookActiveJudgedNotReturned(t *testing.T) {
	judge := &stubJudge{answer: flagFinal}
	h := stopHook(t, judge)
	event := stopEvent(t)
	event.StopHookActive = true
	if got := h.Stop(context.Background(), event); got.Block || got.Result != OutcomeSecondAnswer {
		t.Fatalf("outcome %+v", got)
	}
	if judge.calls.Load() != 1 {
		t.Fatalf("judge called %d times on second answer", judge.calls.Load())
	}
	entries := journal(t, h)
	if len(entries) != 1 || entries[0].Outcome != OutcomeSecondAnswer || entries[0].Answer != lastAnswer || !entries[0].openFinal() {
		t.Fatalf("journal %+v", entries)
	}
}

// Ответ без текста для людей не судится, даже весь целиком
func TestStopWithoutDraftSkips(t *testing.T) {
	for active, want := range map[bool]string{false: OutcomePass, true: OutcomeSecondAnswer} {
		judge := &stubJudge{answer: flagFinal}
		h := stopHook(t, judge)
		event := stopEvent(t)
		event.Draft, event.StopHookActive = "", active
		if got := h.Stop(context.Background(), event); got.Block || got.Result != want || judge.calls.Load() != 0 {
			t.Fatalf("active %v: outcome %+v, judge calls %d", active, got, judge.calls.Load())
		}
		if entries := journal(t, h); len(entries) != 0 {
			t.Fatalf("active %v: journal %+v", active, entries)
		}
	}
}

// Сбой судьи и входа ход не держит, класс сбоя — в журнале
func TestStopFailurePassesAndLogs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		judge *stubJudge
		event func(*StopEvent)
		want  string // reason строки сбоя
		text  string // часть error
	}{
		{"упал", &stubJudge{answer: func(string) (string, error) { return "", errors.New("codex failed: boom") }}, nil, FailJudge, "boom"},
		{"молчит", &stubJudge{answer: flagFinal, delay: time.Minute}, nil, FailTimeout, "deadline"},
		{"ответ не разобрался", &stubJudge{answer: func(string) (string, error) { return "не JSON", nil }}, nil, FailParse, "judge answer"},
		{"транскрипт не прочитан", &stubJudge{answer: flagFinal}, func(e *StopEvent) { e.TranscriptPath = "/nonexistent" }, FailInput, "transcript"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stopHook(t, tc.judge)
			h.Budget = 300 * time.Millisecond
			event := stopEvent(t)
			if tc.event != nil {
				tc.event(&event)
			}
			if got := h.Stop(context.Background(), event); got.Block || got.Result != OutcomeError {
				t.Fatalf("outcome %+v", got)
			}
			entries := journal(t, h)
			if len(entries) != 1 || entries[0].Outcome != OutcomeError || entries[0].Reason != tc.want || !strings.Contains(entries[0].Error, tc.text) {
				t.Fatalf("journal %+v", entries)
			}
		})
	}
}

func TestStopJudgeTimeoutPasses(t *testing.T) {
	judge := &stubJudge{answer: flagFinal, delay: time.Second}
	h := stopHook(t, judge)
	h.Budget = 100 * time.Millisecond
	if got := h.Stop(context.Background(), stopEvent(t)); got.Block {
		t.Fatalf("outcome %+v", got)
	}
	if e := journal(t, h); len(e) != 1 || e[0].Reason != FailTimeout {
		t.Fatalf("journal %+v", e)
	}
}

// Неизвестный вердикт среди верных: верные флаги отклоняют письмо, неизвестный
// пункт — отдельной строкой unknown_verdict
func TestSendUnknownVerdictKeepsKnownFlags(t *testing.T) {
	h := testHook(t, &stubJudge{answer: answerOf(bogusClaim, flagClaim)})
	got := h.Send(context.Background(), letterEvent(t))
	if !got.Block || !strings.Contains(got.Reason, "тест прошёл") {
		t.Fatalf("outcome %+v", got)
	}
	entries := journal(t, h)
	if got := outcomes(entries); !slices.Equal(got, []string{OutcomeUnknownVerdict, OutcomeDeny}) {
		t.Fatalf("journal %v", got)
	}
	if len(entries[0].UnknownClaims) != 1 || entries[0].UnknownClaims[0].Index != 0 || entries[1].Unknown != 1 || entries[1].Flags != 1 {
		t.Fatalf("journal %+v", entries)
	}
}

func TestSendOnlyUnknownVerdictPasses(t *testing.T) {
	h := testHook(t, &stubJudge{answer: answerOf(bogusClaim)})
	if got := h.Send(context.Background(), letterEvent(t)); got.Block || got.Result != OutcomePass {
		t.Fatalf("outcome %+v", got)
	}
	if got := outcomes(journal(t, h)); !slices.Equal(got, []string{OutcomeUnknownVerdict, OutcomePass}) {
		t.Fatalf("journal %v", got)
	}
}

// Транскрипт ещё без последнего ответа — сбой входа, ход проходит
func TestStopTranscriptBehindPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		judge := &stubJudge{answer: flagFinal}
		h := stopHook(t, judge)
		event := stopEvent(t)
		event.LastMessage = "другой ответ"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if got := h.Stop(ctx, event); got.Block || got.Result != OutcomeError || judge.calls.Load() != 0 {
			t.Fatalf("outcome %+v calls %d", got, judge.calls.Load())
		}
	})
}

// stubPicker — выбор учётки как у worker: Pick отдаёт текущую, Out — замену
// из next (пусто — та же учётка); noAccount — годной учётки нет
type stubPicker struct {
	current   Account
	next      map[string]Account
	noAccount bool
	pickErr   error
	outErr    error
	outs      []string
}

func (p *stubPicker) Pick(context.Context) (Account, error) {
	if p.noAccount {
		return Account{}, fmt.Errorf("%w: work: кредиты до 18:45", ErrNoAccount)
	}
	return p.current, p.pickErr
}

func (p *stubPicker) Out(_ context.Context, name, why string) (Account, error) {
	p.outs = append(p.outs, name+": "+why)
	if p.outErr != nil {
		return Account{}, p.outErr
	}
	if next, ok := p.next[name]; ok {
		p.current = next
	}
	return p.current, nil
}

var (
	workAccount     = Account{Name: "work", Home: "/acc/work"}
	personalAccount = Account{Name: "personal", Home: "/acc/personal"}
)

// Учётка вызова — та, что выбрал Picker; отказ модели уходит ему полным
// текстом, вызов идёт на его замену, журнал пишет учётку ответа
func TestPickerFailover(t *testing.T) {
	refusal := "Your workspace is out of credits. " + strings.Repeat("Ask your workspace owner to refill. ", 20)
	judge := &stubJudge{}
	ok := okFinal
	judge.answer = func(account string) (string, error) {
		if account == "/acc/work" {
			return "", &oneshot.Refusal{Message: refusal}
		}
		return ok(account)
	}
	h := stopHook(t, judge)
	picker := &stubPicker{current: workAccount, next: map[string]Account{"work": personalAccount}}
	h.Picker = picker
	if got := h.Stop(context.Background(), stopEvent(t)); got.Result != OutcomePass {
		t.Fatalf("outcome %+v", got)
	}
	if !slices.Equal(judge.accounts, []string{"/acc/work", "/acc/personal"}) {
		t.Fatalf("accounts %v", judge.accounts)
	}
	if !slices.Equal(picker.outs, []string{"work: " + refusal}) {
		t.Fatalf("refusals passed %q", picker.outs)
	}
	if e := journal(t, h); e[len(e)-1].Account != "/acc/personal" {
		t.Fatalf("journal %+v", e)
	}
	// Следующий вызов — снова по выбору Picker, без своей памяти об отказе
	judge.accounts, picker.current = nil, workAccount
	picker.next = nil
	h.Stop(context.Background(), stopEvent(t))
	if !slices.Equal(judge.accounts, []string{"/acc/work"}) {
		t.Fatalf("second call %v", judge.accounts)
	}
}

// Замена — та же учётка (worker не пометил отказ, например темп): вызов не
// повторяется, ошибка — сбой судьи с классом limit по тексту темпа
func TestPickerSameAccountStops(t *testing.T) {
	judge := &stubJudge{answer: func(string) (string, error) {
		return "", &oneshot.Refusal{Message: "429 rate limit: too many requests"}
	}}
	h := stopHook(t, judge)
	picker := &stubPicker{current: workAccount}
	h.Picker = picker
	if got := h.Stop(context.Background(), stopEvent(t)); got.Result != OutcomeError {
		t.Fatalf("outcome %+v", got)
	}
	if !slices.Equal(judge.accounts, []string{"/acc/work"}) || len(picker.outs) != 1 {
		t.Fatalf("accounts %v outs %v", judge.accounts, picker.outs)
	}
	if e := journal(t, h); len(e) != 1 || e[0].Reason != FailLimit {
		t.Fatalf("journal %+v", e)
	}
}

// Сбой не модели (codex упал до хода) в Picker не передаётся
func TestPickerLocalErrorNotPassed(t *testing.T) {
	judge := &stubJudge{answer: func(string) (string, error) { return "", errors.New("codex failed: exec format error") }}
	h := stopHook(t, judge)
	picker := &stubPicker{current: workAccount, next: map[string]Account{"work": personalAccount}}
	h.Picker = picker
	h.Stop(context.Background(), stopEvent(t))
	if len(picker.outs) != 0 || !slices.Equal(judge.accounts, []string{"/acc/work"}) {
		t.Fatalf("outs %v accounts %v", picker.outs, judge.accounts)
	}
}

// Годной учётки нет — судья не зовётся, сбой класса limit
func TestNoAccountIsLimitFailure(t *testing.T) {
	judge := &stubJudge{answer: okFinal}
	h := stopHook(t, judge)
	h.Picker = &stubPicker{noAccount: true}
	h.Stop(context.Background(), stopEvent(t))
	if e := journal(t, h); len(e) != 1 || e[0].Reason != FailLimit || judge.calls.Load() != 0 {
		t.Fatalf("journal %+v calls %d", e, judge.calls.Load())
	}
}

// Сбой выбора учётки (worker нет, код 2) — свой класс pick, а не no_codex
// или limit по тексту отказа модели; причина выбора в журнале первой
func TestPickFailureClass(t *testing.T) {
	judge := &stubJudge{answer: okFinal}
	h := stopHook(t, judge)
	h.Picker = &stubPicker{pickErr: fmt.Errorf("%w: worker: %w", ErrPick, exec.ErrNotFound)}
	h.Stop(context.Background(), stopEvent(t))
	if e := journal(t, h); len(e) != 1 || e[0].Reason != FailPick || judge.calls.Load() != 0 {
		t.Fatalf("journal %+v calls %d", e, judge.calls.Load())
	}

	refused := &stubJudge{answer: func(string) (string, error) {
		return "", &oneshot.Refusal{Message: "429 rate limit " + strings.Repeat("x", 900)}
	}}
	h = stopHook(t, refused)
	h.Picker = &stubPicker{current: workAccount, outErr: fmt.Errorf("%w: worker exit status 2", ErrPick)}
	h.Stop(context.Background(), stopEvent(t))
	e := journal(t, h)
	if len(e) != 1 || e[0].Reason != FailPick || !strings.Contains(e[0].Error, "worker exit status 2") {
		t.Fatalf("journal %+v", e)
	}
}

// 5 сбоев подряд — одно уведомление; 6-й в тот же час не шлёт; успех
// сбрасывает счётчик строкой «восстановлен»; через час снова 5 — снова одно
func TestConsecutiveFailuresNotifyOnce(t *testing.T) {
	now := time.Date(2026, 11, 23, 1, 0, 0, 0, time.UTC)
	fail := true
	judge := &stubJudge{}
	ok := okFinal
	judge.answer = func(a string) (string, error) {
		if fail {
			return "", errors.New("codex failed: boom")
		}
		return ok(a)
	}
	h := stopHook(t, judge)
	h.Now = func() time.Time { return now }
	var notes []string
	h.Notify = func(title, message string) error { notes = append(notes, message); return nil }
	for i := 1; i <= 6; i++ {
		h.Stop(context.Background(), stopEvent(t))
		now = now.Add(time.Minute)
		want := 0
		if i >= 5 {
			want = 1
		}
		if len(notes) != want {
			t.Fatalf("after %d failures: %d alerts %v", i, len(notes), notes)
		}
	}
	if notes[0] != "claim-check: судья недоступен 5 раз подряд (judge)" {
		t.Fatalf("alert %q", notes[0])
	}
	fail = false
	h.Stop(context.Background(), stopEvent(t))
	e := journal(t, h)
	last := e[len(e)-2]
	if last.Outcome != OutcomeRecovered || last.Note != "восстановлен" || last.AfterFailures != 6 {
		t.Fatalf("recovery entry %+v", last)
	}
	var state health
	if err := readJSON(h.healthPath(), &state); err != nil || state.Failures != 0 {
		t.Fatalf("health %+v %v", state, err)
	}
	fail = true
	for range 5 {
		h.Stop(context.Background(), stopEvent(t))
	}
	if len(notes) != 1 {
		t.Fatalf("alert within the hour after reset: %v", notes)
	}
	now = now.Add(time.Hour)
	for range 5 {
		h.Stop(context.Background(), stopEvent(t))
	}
	if len(notes) != 2 {
		t.Fatalf("no alert an hour later: %v", notes)
	}
}

// 16 одновременных Stop с судьёй на 500 мс: не больше 4 судей сразу; ожидание
// места — в журнале. Бюджет меньше очереди — queue_timeout
func TestStopSlotsLimitConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		judge := &stubJudge{answer: okFinal, delay: 500 * time.Millisecond}
		h := stopHook(t, judge)
		h.Budget = 30 * time.Second
		run := func(h Hook) {
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() { h.Stop(context.Background(), stopEvent(t)) })
			}
			wg.Wait()
		}
		run(h)
		if got := judge.maxSeen.Load(); got > DefaultSlots {
			t.Fatalf("max concurrent judges %d, want no more than %d slots in use", got, DefaultSlots)
		}
		entries := journal(t, h)
		var waited int64
		passes := 0
		for _, e := range entries {
			if e.Outcome != OutcomePass {
				t.Fatalf("entry %+v", e)
			}
			if e.SlotWaitMS > waited {
				waited = e.SlotWaitMS
			}
			passes++
		}
		if len(entries) != 16 || passes < 4 || time.Duration(waited)*time.Millisecond < judge.delay {
			t.Fatalf("journal entries %d, passes %d, max slot wait %dms; want 16 entries, at least 4 passes, and a wait of at least %s", len(entries), passes, waited, judge.delay)
		}

		// Подтверждаем заполнение каждого слота событием: судьи не возвращаются,
		// пока тест не снимет заслон.
		occupied := &heldJudge{entered: make(chan struct{}, DefaultSlots), release: make(chan struct{})}
		hOccupied := stopHook(t, occupied)
		hOccupied.Budget = 5 * time.Second
		hOccupied.SlotPoll = time.Millisecond
		completed := make(chan Outcome, DefaultSlots)
		occupiedEvent := stopEvent(t)
		for range DefaultSlots {
			go func() { completed <- hOccupied.Stop(context.Background(), occupiedEvent) }()
		}
		filled := 0
		for filled < DefaultSlots {
			select {
			case <-occupied.entered:
				filled++
			case outcome := <-completed:
				close(occupied.release)
				for range DefaultSlots - 1 {
					<-completed
				}
				t.Fatalf("judge finished with %q before all %d slots were held", outcome.Result, DefaultSlots)
			}
		}
		close(occupied.release)
		for range DefaultSlots {
			<-completed
		}

		judge2 := &stubJudge{answer: okFinal, delay: 500 * time.Millisecond}
		h2 := stopHook(t, judge2)
		h2.Budget = time.Second
		run(h2)
		counts := map[string]int{}
		for _, e := range journal(t, h2) {
			counts[e.Outcome]++
		}
		if total := counts[OutcomeQueueTimeout] + counts[OutcomePass] + counts[OutcomeError]; total != 16 ||
			counts[OutcomePass] < 1 || judge2.maxSeen.Load() > DefaultSlots {
			t.Fatalf("outcomes %v, max %d", counts, judge2.maxSeen.Load())
		}
		t.Logf("budget 1 s: outcomes %v", counts)

		// Пока первый судья держит единственное место, второй Stop неизбежно
		// исчерпывает свой бюджет в очереди. После освобождения места новый Stop
		// проходит; исходы не зависят от того, сколько успели стартовать горутины.
		held := &heldJudge{entered: make(chan struct{}, 1), release: make(chan struct{})}
		h3 := stopHook(t, held)
		h3.Slots = 1
		h3.Budget = 10 * time.Second
		h3.SlotPoll = time.Millisecond
		firstDone := make(chan struct{})
		firstEvent := stopEvent(t)
		go func() {
			h3.Stop(context.Background(), firstEvent)
			close(firstDone)
		}()
		select {
		case <-held.entered:
		case <-time.After(10 * time.Second):
			close(held.release)
			<-firstDone
			t.Fatal("held judge did not start before timeout")
		}
		// Бюджет ждущего — на весь Stop, включая чтение транскрипта до очереди:
		// 1 с хватает на вход при допуске гейта, а место держит канал, не часы
		waiting := h3
		waiting.Budget = time.Second
		queued := waiting.Stop(context.Background(), stopEvent(t))
		if queued.Result != OutcomeQueueTimeout {
			close(held.release)
			<-firstDone
			t.Fatalf("Stop waiting behind held slot: got %q, want %q", queued.Result, OutcomeQueueTimeout)
		}
		close(held.release)
		<-firstDone
		h3.Budget = time.Second
		afterRelease := h3.Stop(context.Background(), stopEvent(t))
		if afterRelease.Result != OutcomePass {
			t.Fatalf("Stop after slot release: got %q, want %q", afterRelease.Result, OutcomePass)
		}
	})
}

func sendTranscript(t *testing.T, letters ...string) string {
	rows := []any{ev("user", "2026-01-01T00:00:00Z", "напиши мастеру")}
	for i, text := range letters {
		rows = append(rows, ev("assistant", fmt.Sprintf("2026-01-01T00:00:%02dZ", i+1), []any{map[string]any{"type": "tool_use", "id": fmt.Sprintf("send%d", i),
			"name": "SendMessage", "input": map[string]any{"to": "Иван", "message": text}}}))
	}
	return fixture(t, rows...)
}

// Тот же текст после отказа проходит без судьи; третий изменённый текст
// после двух отказов — retry_limit без судьи
func TestSendRetries(t *testing.T) {
	letters := []string{"тест прошёл", "тест прошёл, проверено", "тест прошёл в 10:00"}
	path := sendTranscript(t, letters...)
	judge := &stubJudge{answer: answerOf(flagClaim)}
	h := testHook(t, judge)
	send := func(i int, text string) Outcome {
		return h.Send(context.Background(), SendEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: fmt.Sprintf("send%d", i), Text: text})
	}
	if got := send(0, letters[0]); !got.Block || !strings.Contains(got.Reason, "тот же текст без изменений пройдёт") {
		t.Fatalf("first %+v", got)
	}
	if got := send(0, letters[0]); got.Block || got.Result != OutcomeRetrySame {
		t.Fatalf("same %+v", got)
	}
	if got := send(1, letters[1]); !got.Block {
		t.Fatalf("second changed %+v", got)
	}
	if got := send(2, letters[2]); got.Block || got.Result != OutcomeRetryLimit {
		t.Fatalf("third changed %+v", got)
	}
	if judge.calls.Load() != 2 {
		t.Fatalf("judge calls %d, want 2", judge.calls.Load())
	}
	if got := outcomes(journal(t, h)); !slices.Equal(got, []string{OutcomeDeny, OutcomeRetrySame, OutcomeDeny, OutcomeRetryLimit}) {
		t.Fatalf("journal %v", got)
	}
	// Новый ход сессии — отказы прошлого не считаются
	next := fixture(t, ev("user", "2026-01-01T00:01:00Z", "ещё"),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "tool_use", "id": "n0", "name": "SendMessage", "input": map[string]any{"to": "x", "message": letters[2]}}}))
	if got := h.Send(context.Background(), SendEvent{SessionID: "s1", TranscriptPath: next, ToolUseID: "n0", Text: letters[2]}); !got.Block {
		t.Fatalf("new turn %+v", got)
	}
}

func TestSendInputIsLetterCall(t *testing.T) {
	path := sendTranscript(t, "первое письмо 1", "второе письмо 2")
	input, err := Hook{}.sendInput(context.Background(), SendEvent{TranscriptPath: path, ToolUseID: "send1", Text: "второе письмо 2"})
	if err != nil || input.Event != EventSend || input.Answer != "второе письмо 2" {
		t.Fatalf("input %+v err %v", input, err)
	}
	input, err = Hook{}.sendInput(context.Background(), SendEvent{TranscriptPath: path, Text: "первое письмо 1"})
	if err != nil || input.Answer != "первое письмо 1" {
		t.Fatalf("by text: %+v err %v", input, err)
	}
}

// panicJudge паникует первым вызовом, дальше отвечает
type panicJudge struct {
	stubJudge
	panicked atomic.Bool
}

func (p *panicJudge) Ask(ctx context.Context, account, input string) (string, questioncheck.Usage, error) {
	if p.panicked.CompareAndSwap(false, true) {
		panic("judge panic")
	}
	return p.stubJudge.Ask(ctx, account, input)
}

// Восстановленная паника судьи не держит место: следующий вызов в том же
// процессе (демон) берёт его без queue_timeout (ревью Terra 5ec62fa, п. 2)
func TestSlotReleasedAfterPanic(t *testing.T) {
	judge := &panicJudge{stubJudge: stubJudge{answer: okFinal}}
	h := stopHook(t, judge)
	h.Slots, h.Budget = 1, 500*time.Millisecond
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("judge did not panic")
			}
		}()
		h.Stop(context.Background(), stopEvent(t))
	}()
	if got := h.Stop(context.Background(), stopEvent(t)); got.Result != OutcomePass {
		t.Fatalf("after recovered panic: %+v", got)
	}
}

// Два одновременных одинаковых письма: один вызов судьи, второе —
// retry_same; изменённое письмо после них ещё судится (ревью Terra 5ec62fa, п. 3)
func TestSendParallelSameLetter(t *testing.T) {
	letter := "тест прошёл"
	path := sendTranscript(t, letter, letter, "тест прошёл, проверено")
	judge := &stubJudge{answer: answerOf(flagClaim), delay: 300 * time.Millisecond}
	h := testHook(t, judge)
	results := make([]Outcome, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			results[i] = h.Send(context.Background(), SendEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: fmt.Sprintf("send%d", i), Text: letter})
		})
	}
	wg.Wait()
	got := []string{results[0].Result, results[1].Result}
	slices.Sort(got)
	if !slices.Equal(got, []string{OutcomeDeny, OutcomeRetrySame}) || judge.calls.Load() != 1 {
		t.Fatalf("results %v, judge calls %d", got, judge.calls.Load())
	}
	if out := h.Send(context.Background(), SendEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "send2", Text: "тест прошёл, проверено"}); out.Result != OutcomeDeny {
		t.Fatalf("changed letter after the pair: %+v", out)
	}
}

func TestWaitLinePassesCancellationToBuild(t *testing.T) {
	path := fixture(t, ev("assistant", "t1", []any{map[string]any{"type": "text", "text": "ответ"}}))
	h := testHook(t, &stubJudge{answer: answerOf(okClaim)})
	started, exited := make(chan struct{}), make(chan struct{})
	h.Build = func(ctx context.Context, _ string, _ int64, _ Options) (*Input, error) {
		close(started)
		<-ctx.Done()
		close(exited)
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.waitLine(ctx, path, Options{}, nil, false, func(r *row) bool { return messageText(r.Blocks) == "ответ" })
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("waitLine error = %v", err)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("build did not receive cancellation")
	}
}

func TestScanTranscriptTailWaitsForCompleteLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	data, err := json.Marshal(ev("assistant", "t1", []any{map[string]any{"type": "text", "text": "готово"}}))
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) / 2
	if err := os.WriteFile(path, data[:cut], 0o600); err != nil {
		t.Fatal(err)
	}
	cursor := transcriptCursor{}
	seen := 0
	if err := scanTranscriptTail(path, &cursor, func(*row) { seen++ }); err != nil {
		t.Fatal(err)
	}
	if seen != 0 || cursor.offset != 0 {
		t.Fatalf("partial line consumed: seen=%d cursor=%+v", seen, cursor)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(data[cut:], '\n')); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := scanTranscriptTail(path, &cursor, func(r *row) {
		seen++
		if messageText(r.Blocks) != "готово" {
			t.Errorf("row=%+v", r)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Fatalf("complete row count = %d", seen)
	}
}

func TestWaitLineLatestDropsEarlierMatch(t *testing.T) {
	path := fixture(t,
		ev("assistant", "t1", []any{map[string]any{"type": "text", "text": "ранний ответ"}}),
		ev("assistant", "t2", []any{map[string]any{"type": "text", "text": "новый ответ"}}),
	)
	h := testHook(t, &stubJudge{answer: answerOf(okClaim)})
	var builds atomic.Int64
	h.Build = func(context.Context, string, int64, Options) (*Input, error) { builds.Add(1); return &Input{}, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := h.waitLine(ctx, path, Options{}, nil, true, func(r *row) bool { return messageText(r.Blocks) == "ранний ответ" })
	if err == nil {
		t.Fatal("waitLine accepted an earlier answer after a newer one")
	}
	if builds.Load() != 0 {
		t.Fatalf("build called %d times", builds.Load())
	}
}

type expiredLiveContext struct{}

func (expiredLiveContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }
func (expiredLiveContext) Done() <-chan struct{}       { return nil }
func (expiredLiveContext) Err() error                  { return nil }
func (expiredLiveContext) Value(any) any               { return nil }

func TestWaitLineNonPositiveWaitReturnsDeadlineError(t *testing.T) {
	path := fixture(t)
	_, err := (Hook{}).waitLine(expiredLiveContext{}, path, Options{}, nil, false, func(*row) bool { return false })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitLine error = %v, want deadline exceeded", err)
	}
}

// Класс limit — только отказ по темпу: исчерпанная квота учётки и баланс шлюза
// в журнале остаются сбоем судьи, как до перехода на limitrefusal
func TestFailReasonTempoOnly(t *testing.T) {
	ctx := context.Background()
	for msg, want := range map[string]string{
		"429 rate limit: too many requests":           FailLimit,
		"You've hit your usage limit, quota exceeded": FailJudge,
		"402 insufficient_funds":                      FailJudge,
	} {
		if got := failReason(ctx, errors.New(msg)); got != want {
			t.Errorf("failReason(%q) = %s, want %s", msg, got, want)
		}
	}
	// Длинный отказ: в Error остаётся его хвост, признак темпа — в начале
	long := fmt.Errorf("judge luna/high: %w", &oneshot.Refusal{CLI: "codex", Message: "429 rate limit" + strings.Repeat(" подробности", 60)})
	if got := failReason(ctx, long); got != FailLimit {
		t.Errorf("long refusal: failReason = %s, want %s", got, FailLimit)
	}
	// Событие codex говорит о переподключении, причина — в stderr
	stderr := fmt.Errorf("codex: Reconnecting 1/5; 401 Unauthorized: %w", &oneshot.Refusal{CLI: "codex", Message: "Reconnecting 1/5"})
	if got := failReason(ctx, stderr); got != FailAuth {
		t.Errorf("reason in stderr: failReason = %s, want %s", got, FailAuth)
	}
}
