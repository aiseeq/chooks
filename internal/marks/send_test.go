package marks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// sendHook — хук писем с настоящим Late и промптом v9: судья писем не
// смотрит, отказать может только проверка меток
func sendHook(t *testing.T, sent time.Time) claimcheck.Hook {
	t.Helper()
	root := t.TempDir()
	return claimcheck.Hook{Prompt: "v9", StateDir: filepath.Join(root, "state"), SlotDir: filepath.Join(root, "run"),
		Budget: time.Second, SlotPoll: time.Millisecond, Warn: func(string, ...any) {},
		LateMarks: Late, Now: func() time.Time { return sent }}
}

// Случаи тикета send-marks-ahead-1217: два письма одной сессии 16.12 с метками
// впереди часов отправки (ef426810:2376 и ef426810:2542) прошли без проверки
func TestSendLateMarkLettersDenied(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sent time.Time
		text string
		mark string
	}{
		{time.Date(2026, 12, 16, 11, 5, 11, 0, loc),
			"test-add-1216: факты на 11:12 CET (тестовая база, код — master).\n\n1. Повторно проверить добавление на тесте.",
			"«на 11:12 CET»"},
		{time.Date(2026, 12, 16, 11, 6, 21, 0, loc),
			"test-add-1216, дополнение на 11:20 CET. В прошлом сообщении метка «11:12» неверна.",
			"«на 11:20 CET»"},
	}
	for _, c := range cases {
		h := sendHook(t, c.sent)
		event := claimcheck.SendEvent{SessionID: "s1", Text: c.text}
		got := h.Send(context.Background(), event)
		if !got.Block || !strings.Contains(got.Reason, c.mark) || !strings.Contains(got.Reason, c.sent.Format("15:04:05")) {
			t.Fatalf("%s: outcome %+v", c.mark, got)
		}
		// Метка бывает временем события: тот же текст после отказа проходит
		if again := h.Send(context.Background(), event); again.Block {
			t.Fatalf("%s: repeat outcome %+v", c.mark, again)
		}
	}
}

// Плановое время и срок «на ЧЧ:ММ» впереди отправки — не метки проверки
func TestSendPlanMarkPasses(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	h := sendHook(t, time.Date(2026, 12, 16, 11, 5, 11, 0, loc))
	for _, text := range []string{
		"Релиз перенёс на 19:00 CET, факты в тикете.",
		"Поставил таймер на 13:30, вернусь с итогом.",
		"Срок на 18:00, до него жду ответа.",
	} {
		if got := h.Send(context.Background(), claimcheck.SendEvent{SessionID: "s1", Text: text}); got.Block {
			t.Fatalf("%q: outcome %+v", text, got)
		}
	}
}
