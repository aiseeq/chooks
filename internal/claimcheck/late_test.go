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
	if !got.Block || !strings.Contains(got.Reason, lateText) || strings.Contains(got.Reason, reasonTail) {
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
	if !got.Block || !strings.Contains(got.Reason, lateText) || !strings.Contains(got.Reason, "Итоговое утверждение: «тест прошёл»") {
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

// Метки сверяются с записью ответа в транскрипте в поясе запроса, а без неё —
// с запуском хука; то же время стоит в тексте возврата
func TestStopLateMarksSentTime(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	started := time.Date(2026, 1, 1, 1, 0, 9, 0, cet)
	boom := func(string) (string, error) { return "", errors.New("boom") }
	for _, tc := range []struct {
		name  string
		judge *stubJudge
		lost  bool // транскрипт не прочитан
		want  time.Time
	}{
		{"запись ответа", &stubJudge{answer: answerOf(okClaim)}, false, time.Date(2026, 1, 1, 1, 0, 3, 0, cet)},
		{"судья упал", &stubJudge{answer: boom}, false, time.Date(2026, 1, 1, 1, 0, 3, 0, cet)},
		{"записи нет", &stubJudge{answer: answerOf(okClaim)}, true, started},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lateHook(t, tc.judge)
			h.Now = func() time.Time { return started }
			blocks := h.LateMarks
			var sent time.Time
			h.LateMarks = func(text string, at time.Time) ([]TimeMark, error) { sent = at; return blocks(text, at) }
			event := stopEvent(t)
			if tc.lost {
				event.TranscriptPath = "/nonexistent"
			}
			got := h.Stop(context.Background(), event)
			if !sent.Equal(tc.want) || sent.Location() != cet || !strings.Contains(got.Reason, tc.want.Format("15:04:05")) {
				t.Fatalf("sent %s, want %s; reason %q", sent, tc.want, got.Reason)
			}
		})
	}
}
