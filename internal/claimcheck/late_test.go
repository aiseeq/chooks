package claimcheck

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// lateHook — хук, для которого в письме стоит метка на 79 с позже отправки
func lateHook(t *testing.T, judge Asker) Hook {
	t.Helper()
	h := testHook(t, judge)
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) {
		return []TimeMark{{Text: "на 13:00", AheadS: 79}}, nil
	}
	return h
}

const lateText = "«на 13:00» (на 1m19s позже)"

// timeMarked — строки журнала с меткой
func timeMarked(entries []Entry) int {
	n := 0
	for _, e := range entries {
		if len(e.TimeMarks) > 0 {
			n++
		}
	}
	return n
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
