package marks

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Время без пометки в ответе с «по Кипру» сверяется с часами Кипра: они на
// час впереди часов машины, и верное время не считается будущим
func TestStopUnmarkedClockInCyprusAnswer(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	at := func(hour, minute, second int) time.Time { return time.Date(2026, 12, 29, hour, minute, second, 0, loc) }
	for name, c := range map[string]struct {
		sent    time.Time
		text    string
		want    string // метка в причине; пусто — ответ проходит
		clock   string
		command string
	}{
		"пометка у первого времени": {at(10, 29, 17),
			"На 11:29 по Кипру не закончена одна проверка.\n\nСрок ты обещал, но на 11:28 ещё не отправил.", "", "", ""},
		"пометка общей фразой": {at(10, 38, 11),
			"Ответа ждут двое, время ниже по  Кипру.\n\nПо журналу на 11:37 всплеска нет.", "", "", ""},
		"пометка после времени": {at(10, 29, 17),
			"Тесты идут на 11:28.\nСборка готова на 11:29 по Кипру.", "", "", ""},
		"позже и по Кипру": {at(10, 29, 17),
			"На 11:29 по Кипру тесты прошли.\nСборка идёт на 11:50.", "«на 11:50» (на 20m43s позже)", "11:29:17 по Кипру", "TZ=Asia/Nicosia date"},
		"другой пояс рядом с Кипром": {at(10, 29, 17),
			"На 11:29 по Кипру тесты прошли.\nСборка идёт на 10:50 CET.", "«на 10:50 CET»", "10:29:17 CET", "выполни date"},
		"без Кипра": {at(10, 29, 17),
			"Тесты прошли.\nСборка идёт на 11:28.", "«на 11:28» (на 58m43s позже)", "10:29:17:", "выполни date"},
	} {
		t.Run(name, func(t *testing.T) {
			got := sendHook(t, c.sent).Stop(context.Background(), claimcheck.StopEvent{SessionID: "s1", LastMessage: c.text})
			if c.want == "" {
				if got.Block {
					t.Fatalf("outcome %+v", got)
				}
				return
			}
			if !got.Block {
				t.Fatalf("outcome %+v", got)
			}
			for _, part := range []string{c.want, c.clock, c.command} {
				if !strings.Contains(got.Reason, part) {
					t.Errorf("в причине нет %q: %s", part, got.Reason)
				}
			}
		})
	}
}

// Письмо сессии: время без пометки — время машины, даже если рядом есть «по Кипру»
func TestSendUnmarkedClockBesideCyprusDenied(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	h := sendHook(t, time.Date(2026, 12, 29, 10, 22, 0, 0, loc))
	got := h.Send(context.Background(), claimcheck.SendEvent{SessionID: "s1", Text: "Скриншот приложен в 11:18 по Кипру. Тесты идут на 10:50"})
	if !got.Block || !strings.Contains(got.Reason, "«на 10:50»") || !strings.Contains(got.Reason, "10:22:00:") {
		t.Fatalf("outcome %+v", got)
	}
}
