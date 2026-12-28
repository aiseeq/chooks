package marks

import (
	"strings"
	"testing"
	"time"
)

var cet = time.FixedZone("CET", 3600)

func TestMarksForms(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 41, 47, 0, cet)
	cases := []struct {
		text, mark, class, at string
	}{
		{"✅ Готово, на 09:05.", "на 09:05", ClassStatus, "09:05"},
		{"✅ Готово (12:00 CET)", "12:00 CET", ClassStatus, "12:00"},
		{"✅ Готово (11:30 по Кипру)", "11:30 по Кипру", ClassStatus, "10:30"},
		{"По date сейчас 12:49 CET", "12:49 CET", ClassText, "12:49"},
		{"⏳ замер поставлен на 11:47", "на 11:47", ClassPlan, "11:47"},
		{"- ⏳ разовая задача стоит на 11:47 сегодня", "на 11:47", ClassPlan, "11:47"},
		{"- ✅ Готово на 09:05 CET", "на 09:05 CET", ClassStatus, "09:05"},
		{"**⚠️ Расхождение** (на 12:38)", "на 12:38", ClassStatus, "12:38"},
		{"⚠ без селектора, на 12:38", "на 12:38", ClassStatus, "12:38"},
		{"На 15:14:", "На 15:14", ClassText, "15:14"},
		{"Проверил в 12:59, всё сходится", "в 12:59", ClassText, "12:59"},
		{"проверено на 12:30:15 UTC", "на 12:30:15 UTC", ClassText, "13:30"},
		{"✅ На 08.12 12:40 тикет закрыт", "На 08.12 12:40", ClassStatus, "12:40"},
		{"⏳ перенёс на 10.11 в 22:20", "на 10.11 в 22:20", ClassPlan, "22:20"},
		{"✅ Вопрос на 05.12 12:40 закрыт", "на 05.12 12:40", ClassOther, "12:40"},
		{"✅ Срок сдвинут на 13:30", "на 13:30", ClassPlan, "13:30"},
		{"Выгрузка снята на 12:00", "на 12:00", ClassSource, "12:00"},
		{"Он написал `на 12:00`", "на 12:00", ClassQuote, "12:00"},
		{`Он написал "на 12:00"`, "на 12:00", ClassQuote, "12:00"},
		{"вечерняя метка на 23:59 у дневной записи", "на 23:59", ClassText, "23:59"},
		// метка в скобках и после «проверил» — не план, какое бы слово ни стояло раньше
		{"✅ Таймеры пересозданы (на 02:41)", "на 02:41", ClassStatus, "02:41"},
		{"- ⏳ Таймеры на месте (проверил в 01:22)", "в 01:22", ClassStatus, "01:22"},
		{"Проверил по запускам и журналу исходов на 19:30", "на 19:30", ClassText, "19:30"},
		// слово плана и источника — целиком, не часть другого
		{"Роль поднята после перезапуска консоли на 23:07 CET", "на 23:07 CET", ClassText, "23:07"},
		{"По файлу возобновления на 13:04", "на 13:04", ClassText, "13:04"},
		{"Перенёс срок ещё раз, теперь на 13:30", "на 13:30", ClassText, "13:30"},
		{"⏳ Срок (на 13:30) не сдвигался", "на 13:30", ClassStatus, "13:30"},
		{"Выгрузка снята, проверил на 12:00", "на 12:00", ClassText, "12:00"},
	}
	for _, c := range cases {
		got := mustMarks(t, c.text, written)
		if len(got) != 1 || got[0].Text != c.mark || got[0].Class != c.class || got[0].Time.Format("15:04") != c.at {
			t.Errorf("%q: marks = %+v, want %q %s %s", c.text, got, c.mark, c.class, c.at)
		}
	}
	for _, text := range []string{"жду до 11:47", "в 11:47 замер", "записано в 12:41", "обновлён около 12:20", "на 25:00", "на 12:60", "к 13:15", "окно 12:00–13:00", "данные на12:00", "Таймеры Сна (02:17) и Дайджеста (06:41) уже стоят"} {
		if got := mustMarks(t, text, written); len(got) != 0 {
			t.Errorf("%q: marks = %+v, want none", text, got)
		}
	}
}

func TestMarksMidnightAndFence(t *testing.T) {
	written := time.Date(2026, 12, 9, 0, 1, 0, 0, cet)
	got := mustMarks(t, "✅ на 23:59", written)
	if len(got) != 1 || !got[0].Time.Equal(time.Date(2026, 12, 8, 23, 59, 0, 0, cet)) {
		t.Fatalf("marks = %+v", got)
	}
	got = mustMarks(t, "пример:\n```\n✅ на 23:59\n```\n✅ на 00:00", written)
	if len(got) != 2 || got[0].Class != ClassQuote || got[1].Class != ClassStatus || got[1].Line != 4 || got[0].Line != 2 {
		t.Fatalf("marks = %+v", got)
	}
	if !got[1].Checked() || got[0].Checked() {
		t.Fatal("сверяется только метка вне кода")
	}
}

func TestMarksCodeBlocks(t *testing.T) {
	written := time.Date(2026, 12, 9, 12, 0, 0, 0, cet)
	for name, tc := range map[string]struct{ text, want string }{
		"блок в блоке длиннее":     {"````\n```\n✅ на 11:50\n```\n✅ на 11:51\n````\n✅ на 11:52", "цитата цитата статус"},
		"тильды, кавычки внутри":   {"~~~\n```\n✅ на 11:50\n~~~\n✅ на 11:52", "цитата статус"},
		"кавычки в строке текста":  {"```код``` в строке\n✅ на 11:52", "статус"},
		"ограда в пункте списка":   {"- шаг\n  - ```\n    ✅ на 11:50\n    ```\n  - ✅ на 11:52", "цитата статус"},
		"отступ без ограды":        {"Вывод:\n\n    ✅ на 11:52", "статус"},
		"незакрытый блок до конца": {"```\n✅ на 11:50\n\n✅ на 11:51", "цитата цитата"},
	} {
		var classes []string
		for _, m := range mustMarks(t, tc.text, written) {
			classes = append(classes, m.Class)
		}
		if got := strings.Join(classes, " "); got != tc.want {
			t.Errorf("%s: классы %q, ждали %q", name, got, tc.want)
		}
	}
}

func TestStatusLine(t *testing.T) {
	for _, line := range []string{"✅ да", "  ⏳ идёт", "- ⚠️ риск", "* ❓ вопрос", "**✅ Сделано**", "> ✅ цитата"} {
		if !StatusLine(line) {
			t.Errorf("%q — строка статуса", line)
		}
	}
	for _, line := range []string{"Сделано ✅", "", "- пункт", "текст ⏳"} {
		if StatusLine(line) {
			t.Errorf("%q — не строка статуса", line)
		}
	}
}

func TestClockOf(t *testing.T) {
	if h, m, s, err := clockOf("09", "05", ""); err != nil || h != 9 || m != 5 || s != 0 {
		t.Fatalf("got %d %d %d %v", h, m, s, err)
	}
	if _, _, _, err := clockOf("9", "x5", "1"); err == nil {
		t.Fatal("не число — ошибка")
	}
}

func mustMarks(t *testing.T, text string, written time.Time) []Mark {
	t.Helper()
	got, err := Marks(text, written, cet)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
