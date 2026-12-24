package claimcheck

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// lateHook — хук, для которого в ответе стоит метка на 79 с позже отправки
func lateHook(t *testing.T, judge Asker) Hook {
	t.Helper()
	h := testHook(t, judge)
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) {
		return []TimeMark{{Text: "на 13:00", AheadS: 79}}, nil
	}
	return h
}

const lateText = "«на 13:00» (на 1m19s позже)"

// timeMarked — строки журнала с возвратом по метке
func timeMarked(entries []Entry) int {
	n := 0
	for _, e := range entries {
		if len(e.TimeMarks) > 0 {
			n++
		}
	}
	return n
}

// Судья замечаний не дал: возврат по одной метке
func TestStopLateMarkBlocks(t *testing.T) {
	h := lateHook(t, &stubJudge{answer: answerOf(okClaim)})
	got := h.Stop(context.Background(), stopEvent(t))
	if !got.Block || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "ответь одной строкой") || strings.Contains(got.Reason, reasonTail) {
		t.Fatalf("outcome %+v", got)
	}
	entries := journal(t, h)
	if !slices.Equal(outcomes(entries), []string{OutcomeBlock}) || timeMarked(entries) != 1 {
		t.Fatalf("journal %+v", entries)
	}
}

// Метка и замечание судьи — один возврат и одна строка журнала, обе причины:
// исправленный ответ судья уже не смотрит (stop_hook_active)
func TestStopLateMarkJoinsJudge(t *testing.T) {
	h := lateHook(t, &stubJudge{answer: answerOf(flagClaim)})
	got := h.Stop(context.Background(), stopEvent(t))
	if !got.Block || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "«тест прошёл» — unchecked") {
		t.Fatalf("outcome %+v", got)
	}
	entries := journal(t, h)
	if !slices.Equal(outcomes(entries), []string{OutcomeBlock}) || timeMarked(entries) != 1 || entries[0].Flags != 1 {
		t.Fatalf("journal %+v", entries)
	}
}

// То же на промпте итога хода: живой claim-stop судит им
func TestStopLateMarkJoinsFinalJudge(t *testing.T) {
	h := lateHook(t, &stubJudge{answer: func(string) (string, error) {
		return `{"final":"тест прошёл","sourced":false,"marked":false,"evidence":"go test"}`, nil
	}})
	h.Prompt = "v9"
	got := h.Stop(context.Background(), stopEvent(t))
	if !got.Block || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "Итоговое утверждение: «тест прошёл»") ||
		!strings.Contains(got.Reason, "Учти это в том же ответе") || !strings.Contains(got.Reason, "а ошибочное не повторяй") || !strings.Contains(got.Reason, "назови его сроком") || strings.Contains(got.Reason, "ответь одной строкой") {
		t.Fatalf("outcome %+v", got)
	}
	if entries := journal(t, h); !slices.Equal(outcomes(entries), []string{OutcomeBlock}) || timeMarked(entries) != 1 {
		t.Fatalf("journal %+v", entries)
	}
}

// Сбой судьи метку не снимает: сбой и возврат — отдельными строками
// журнала, признак метки — только у возврата
func TestStopLateMarkSurvivesJudgeFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		judge *stubJudge
		event func(*StopEvent)
		want  string // reason строки сбоя
	}{
		{"упал", &stubJudge{answer: func(string) (string, error) { return "", errors.New("boom") }}, nil, FailJudge},
		{"молчит", &stubJudge{answer: answerOf(okClaim), delay: time.Minute}, nil, FailTimeout},
		{"ответ не разобрался", &stubJudge{answer: func(string) (string, error) { return "не JSON", nil }}, nil, FailParse},
		{"транскрипт не прочитан", &stubJudge{answer: answerOf(okClaim)}, func(e *StopEvent) { e.TranscriptPath = "/nonexistent" }, FailInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lateHook(t, tc.judge)
			h.Budget = 300 * time.Millisecond
			event := stopEvent(t)
			if tc.event != nil {
				tc.event(&event)
			}
			got := h.Stop(context.Background(), event)
			if !got.Block || got.Result != OutcomeBlock || !strings.Contains(got.Reason, lateText) {
				t.Fatalf("outcome %+v", got)
			}
			entries := journal(t, h)
			if !slices.Equal(outcomes(entries), []string{OutcomeError, OutcomeBlock}) || entries[0].Reason != tc.want ||
				timeMarked(entries) != 1 || len(entries[1].TimeMarks) != 1 || entries[1].Error != "" || entries[1].Usage != nil {
				t.Fatalf("journal %+v", entries)
			}
		})
	}
}

// Без меток исход прежний, признака в журнале нет
func TestStopNoLateMarks(t *testing.T) {
	h := testHook(t, &stubJudge{answer: answerOf(okClaim)})
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) { return nil, nil }
	if got := h.Stop(context.Background(), stopEvent(t)); got.Block || got.Result != OutcomePass {
		t.Fatalf("outcome %+v", got)
	}
	if entries := journal(t, h); timeMarked(entries) != 0 {
		t.Fatalf("journal %+v", entries)
	}
}

// Метки сверяются с запуском хука; это же время — в тексте возврата
func TestStopLateMarksSentTime(t *testing.T) {
	started := time.Date(2026, 1, 1, 1, 0, 9, 0, time.FixedZone("CET", 3600))
	h := lateHook(t, &stubJudge{answer: answerOf(okClaim)})
	h.Now = func() time.Time { return started }
	blocks := h.LateMarks
	var sent time.Time
	h.LateMarks = func(text string, at time.Time) ([]TimeMark, error) { sent = at; return blocks(text, at) }
	got := h.Stop(context.Background(), stopEvent(t))
	if sent != started || !strings.Contains(got.Reason, "в 01:00:09") {
		t.Fatalf("sent %s, reason %q", sent, got.Reason)
	}
}

// Второй ответ (stop_hook_active) после долгого продолжения хода: возврат
// 23:16 по «на 23:20», 20 мин работы, многострочный отчёт 23:36 с «на 23:40»
// возвращается по метке; судья не зовётся (тикет claim-stop-missed-future-1211)
func TestStopHookActiveLateMarkBlocks(t *testing.T) {
	judge := &stubJudge{answer: answerOf(flagClaim)}
	h := lateHook(t, judge)
	event := stopEvent(t)
	event.StopHookActive = true
	event.LastMessage = "Отчёт на 13:00:\n\n⏳ прогон идёт"
	got := h.Stop(context.Background(), event)
	if !got.Block || got.Result != OutcomeBlock || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "ответь одной строкой") || strings.Contains(got.Reason, reasonTail) {
		t.Fatalf("outcome %+v", got)
	}
	if judge.calls.Load() != 0 {
		t.Fatalf("judge called %d times on second answer", judge.calls.Load())
	}
	entries := journal(t, h)
	if !slices.Equal(outcomes(entries), []string{OutcomeBlock}) || timeMarked(entries) != 1 {
		t.Fatalf("journal %+v", entries)
	}
}

// Ответ на возврат одной строкой — формат объяснения будущего времени,
// который просит текст возврата: метки в нём не проверяются, петли нет
func TestStopHookActiveOneLineSkipsMarks(t *testing.T) {
	h := lateHook(t, &stubJudge{answer: answerOf(okClaim)})
	event := stopEvent(t)
	event.StopHookActive = true
	event.LastMessage = "  Это срок таймера на 13:00, а не время проверки.\n"
	if got := h.Stop(context.Background(), event); got.Block || got.Result != OutcomeSecondAnswer {
		t.Fatalf("outcome %+v", got)
	}
	entries := journal(t, h)
	if !slices.Equal(outcomes(entries), []string{OutcomeSecondAnswer}) || timeMarked(entries) != 0 {
		t.Fatalf("journal %+v", entries)
	}
}

// Письмо с меткой позже отправки при промпте v9: отказ без судьи, строка
// журнала с меткой; повтор того же текста проходит (retry_same), другой
// текст с меткой снова получает отказ (тикет send-marks-ahead-1217)
func TestSendLateMarkDeniesWithoutJudge(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	h := lateHook(t, judge)
	h.Prompt = "v9"
	letter := SendEvent{SessionID: "s1", Text: "факты на 13:00"}
	got := h.Send(context.Background(), letter)
	if !got.Block || got.Result != OutcomeDeny || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "Время в письме") {
		t.Fatalf("outcome %+v", got)
	}
	if again := h.Send(context.Background(), letter); again.Block || again.Result != OutcomeSkip {
		t.Fatalf("repeat outcome %+v", again)
	}
	if other := h.Send(context.Background(), SendEvent{SessionID: "s1", Text: "итог на 13:00"}); !other.Block {
		t.Fatalf("other letter outcome %+v", other)
	}
	if judge.calls.Load() != 0 {
		t.Fatalf("judge called %d times", judge.calls.Load())
	}
	entries := journal(t, h)
	if !slices.Equal(outcomes(entries), []string{OutcomeDeny, OutcomeRetrySame, OutcomeDeny}) || timeMarked(entries) != 3 {
		t.Fatalf("journal %+v", entries)
	}
}

// Письмо без меток при v9 — пропуск без судьи и без строки журнала, как
// до проверки меток
func TestSendNoLateMarkSkipsFinalOnly(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	h := testHook(t, judge)
	h.Prompt = "v9"
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) { return nil, nil }
	if got := h.Send(context.Background(), SendEvent{SessionID: "s1", Text: "письмо"}); got.Block || got.Result != OutcomeSkip || judge.calls.Load() != 0 {
		t.Fatalf("outcome %+v", got)
	}
	if entries := journal(t, h); len(entries) != 0 {
		t.Fatalf("journal %+v", entries)
	}
}
