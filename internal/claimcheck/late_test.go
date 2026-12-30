package claimcheck

import (
	"context"
	"reflect"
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
// текст с меткой снова получает отказ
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

func TestStopLateMarksCheckAnswerAndDraftWithoutJudge(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	h := stopHook(t, judge)
	h.Now = func() time.Time { return time.Date(2026, 1, 10, 10, 19, 0, 0, time.FixedZone("CET", 3600)) }
	h.LateMarks = func(text string, _ time.Time) ([]TimeMark, error) {
		if strings.Contains(text, "11:30") {
			return []TimeMark{{Text: "на 11:30 по Кипру", AheadS: 660}}, nil
		}
		return nil, nil
	}
	event := StopEvent{LastMessage: "на 11:30 по Кипру\n**ТЕКСТ ПРОВЕРЕН: Маша**\n`Готово, на 11:30 по Кипру`",
		Draft: "Готово, на 11:30 по Кипру"}
	got := h.Stop(context.Background(), event)
	if !got.Block || !strings.Contains(got.Reason, "11:19:00 по Кипру") || !strings.Contains(got.Reason, "TZ=Asia/Nicosia date") || strings.Count(got.Reason, "на 11:30 по Кипру") != 1 {
		t.Fatalf("outcome %+v", got)
	}
	if judge.calls.Load() != 0 {
		t.Fatalf("judge called %d times", judge.calls.Load())
	}
}

func TestStopSecondMultilineRechecksLateMark(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	h := stopHook(t, judge)
	h.LateMarks = func(text string, _ time.Time) ([]TimeMark, error) {
		if strings.Contains(text, "11:12") {
			return []TimeMark{{Text: "на 11:12", AheadS: 420}}, nil
		}
		return nil, nil
	}
	event := StopEvent{LastMessage: "Сделано.\nПроверил на 11:12", StopHookActive: true}
	got := h.Stop(context.Background(), event)
	if !got.Block || got.Result != OutcomeBlock || judge.calls.Load() != 0 {
		t.Fatalf("outcome %+v, judge calls %d", got, judge.calls.Load())
	}
}

func TestStopSecondSingleLinePasses(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	h := stopHook(t, judge)
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) {
		return []TimeMark{{Text: "на 11:12", AheadS: 420}}, nil
	}
	event := StopEvent{LastMessage: "Проверил на 11:12", StopHookActive: true}
	got := h.Stop(context.Background(), event)
	if got.Block || got.Result != OutcomeSecondAnswer || judge.calls.Load() != 0 {
		t.Fatalf("outcome %+v, judge calls %d", got, judge.calls.Load())
	}
}

func TestLateReasonUsesMarkTimezone(t *testing.T) {
	sent := time.Date(2026, 1, 10, 10, 19, 0, 0, time.FixedZone("CET", 3600))
	for _, tc := range []struct{ mark, clock, command string }{
		{"на 11:30 по Кипру", "11:19:00 по Кипру", "TZ=Asia/Nicosia date"},
		{"на 11:30 мск", "12:19:00 мск", "TZ=Europe/Moscow date"},
		{"на 11:30 UTC", "09:19:00 UTC", "date -u"},
		{"на 11:30 CET", "10:19:00 CET", "date"},
	} {
		reason := lateReason([]TimeMark{{Text: tc.mark, AheadS: 60}}, sent)
		if !strings.Contains(reason, tc.clock) || !strings.Contains(reason, tc.command) {
			t.Errorf("lateReason(%q) = %q", tc.mark, reason)
		}
	}
}

// lateAt — сверка меток, которая находит в тексте метку mark
func lateAt(mark string) func(string, time.Time) ([]TimeMark, error) {
	return func(text string, _ time.Time) ([]TimeMark, error) {
		if strings.Contains(text, mark) {
			return []TimeMark{{Text: mark, AheadS: 420}}, nil
		}
		return nil, nil
	}
}

// Обычный ответ судья не смотрит и после возврата
func TestStopSecondPlainAnswerNotJudged(t *testing.T) {
	judge := &stubJudge{answer: answerOf(okClaim)}
	event := StopEvent{SessionID: "s1", TranscriptPath: stopTranscript(t), LastMessage: "Готово.\nТесты прошли.", StopHookActive: true}
	if got := stopHook(t, judge).Stop(context.Background(), event); got.Block || judge.calls.Load() != 0 {
		t.Fatalf("outcome %+v, judge calls %d", got, judge.calls.Load())
	}
}

// Возврат сразу по факту и по времени: ответ агента о факте судья следующего
// текста увидит
func TestStopFactAndTimeKeepsReply(t *testing.T) {
	h := stopHook(t, firstOf("тест прошёл"))
	h.LateMarks = lateAt("на 11:12")
	event := stopEvent(t)
	event.LastMessage += "\n\n⏳ Прогон идёт, на 11:12"
	got := h.Stop(context.Background(), event)
	if !got.Block || !strings.Contains(got.Reason, "тест прошёл") || !strings.Contains(got.Reason, "на 11:12") {
		t.Fatalf("%+v", got)
	}
	if err := h.StoreReply("s1", "Подтверждено: go test."); err != nil {
		t.Fatal(err)
	}
	if replies, err := h.confirmedReplies("s1"); err != nil || len(replies) != 1 || replies[0].Claim != "тест прошёл" {
		t.Fatalf("replies %+v %v", replies, err)
	}
}

// Рамка — о тексте для людей: время рядом с ним её исход не меняет, время в
// самом тексте называет
func TestStopMarkOfLateAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		mark string
		want StopMark
	}{
		"время рядом с текстом": {"на 11:12", StopMark{Kind: MarkNoFact, Late: true}},
		"время в тексте":        {"файл есть", StopMark{Kind: MarkReturned, Note: "время «файл есть» позже отправки"}},
	} {
		h := stopHook(t, firstOf())
		h.LateMarks = lateAt(tc.mark)
		event := stopEvent(t)
		event.LastMessage += "\n\n⏳ Прогон идёт, на 11:12"
		if got := h.Stop(context.Background(), event); !got.Block {
			t.Fatalf("%s: %+v", name, got)
		}
		if got, err := ReadStopMark(h.StateDir, "s1", time.Unix(0, 0)); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: frame %+v %v, want %+v", name, got, err, tc.want)
		}
	}
}

// Второй ответ вернули из-за времени, а о непроверенном факте агенту не
// сказано: рамка остаётся красной, итог агента её не зеленит
func TestStopMarkOfLateSecondAnswer(t *testing.T) {
	h := stopHook(t, firstOf("тест прошёл"))
	h.LateMarks = lateAt("на 11:12")
	event := stopEvent(t)
	event.StopHookActive = true
	event.LastMessage += "\n\n⏳ Прогон идёт, на 11:12"
	if got := h.Stop(context.Background(), event); !got.Block || strings.Contains(got.Reason, "тест прошёл") {
		t.Fatalf("%+v", got)
	}
	want := StopMark{Kind: MarkUnchecked, Note: "тест прошёл", Late: true}
	if got, err := ReadStopMark(h.StateDir, "s1", time.Unix(0, 0)); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("frame %+v %v, want %+v", got, err, want)
	}
}
