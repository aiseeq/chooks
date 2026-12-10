package marks

import (
	"testing"
	"time"
)

// Метка возвращается, только если она позже отправки больше чем на 30 с
func TestLate(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	at := func(clock string) time.Time {
		sent, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-12-10 "+clock, cet)
		if err != nil {
			t.Fatal(err)
		}
		return sent
	}
	for _, tc := range []struct {
		name, text, sent string
		want             int // на сколько секунд вперёд; 0 — метки нет
	}{
		{"31 с вперёд", "✅ Готово, на 12:01", "12:00:29", 31},
		{"30 с вперёд", "✅ Готово, на 12:01", "12:00:30", 0},
		{"29 с вперёд", "✅ Готово, на 12:01", "12:00:31", 0},
		{"назад", "✅ Готово, на 11:20", "12:00:30", 0},
		{"назад на секунды", "✅ Готово, на 12:01", "12:01:40", 0},
		{"другой пояс", "Тесты идут (на 11:30 UTC).", "12:00:00", 1800},
		{"через полночь", "⏳ Идёт, на 00:01", "23:59:00", 120},
		{"план: поставлен на", "Замер поставлен на 13:30.", "12:00:00", 0},
		{"план: стоит на", "Таймер стоит на 13:30.", "12:00:00", 0},
		{"план: перенёс на", "Перенёс на 13:30.", "12:00:00", 0},
		{"цитата", "Он написал «на 13:30».", "12:00:00", 0},
		{"блок кода", "```\nна 13:30\n```", "12:00:00", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Late(tc.text, at(tc.sent))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if len(got) != 0 {
					t.Fatalf("got %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].AheadS != tc.want {
				t.Fatalf("got %+v, want one mark %d s ahead", got, tc.want)
			}
		})
	}
}

// В журнал идут метка и её строка; верная метка рядом не мешает
func TestLateFields(t *testing.T) {
	sent := time.Date(2026, 12, 10, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	got, err := Late("✅ Тесты прошли на 11:59\n- Сборка идёт, на 12:05", sent)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "на 12:05" || got[0].Line != "- Сборка идёт, на 12:05" || got[0].AheadS != 300 {
		t.Fatalf("got %+v", got)
	}
}
