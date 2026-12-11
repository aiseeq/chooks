package marks

import (
	"testing"
	"time"
)

func TestMarksForms(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 41, 47, 0, cet)
	cases := []struct {
		text, mark, class, at string
	}{
		{"✅ Готово, на 09:05.", "на 09:05", ClassStatus, "09:05"},
		{"✅ Готово (12:00 CET)", "12:00 CET", ClassStatus, "12:00"},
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

func TestRuleForwardThreshold(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 0, 0, 0, cet)
	for _, tc := range []struct {
		seconds int
		want    bool
	}{{30, false}, {31, true}} {
		turn := ruleTurn(t, written, written.Add(time.Duration(tc.seconds)*time.Second).Format("15:04:05"))
		CheckRule(&turn)
		if got := len(turn.RuleFlags) > 0; got != tc.want {
			t.Errorf("+%ds flagged=%v want %v", tc.seconds, got, tc.want)
		}
	}
}

func TestRuleBackwardThreshold(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 2, 0, 0, cet)
	for _, tc := range []struct {
		at   string
		want bool
	}{{"12:01:00", false}, {"12:00:59", true}, {"12:00:58", true}} {
		parsed, err := time.Parse("15:04:05", tc.at)
		if err != nil {
			t.Fatal(err)
		}
		mark := time.Date(2026, 12, 8, parsed.Hour(), parsed.Minute(), parsed.Second(), 0, cet)
		turn := Turn{Ref: "12345678:1", Written: written, Marks: []Mark{{Text: tc.at, Time: mark, Class: ClassStatus}}}
		CheckRule(&turn)
		if got := len(turn.RuleFlags) > 0; got != tc.want {
			t.Errorf("%s flagged=%v want %v", tc.at, got, tc.want)
		}
	}
}

func TestRuleRecentContextWindow(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 0, 0, 0, cet)
	mark := written.Add(-2 * time.Minute)
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{{30 * time.Minute, false}, {29*time.Minute + 59*time.Second, false}, {30*time.Minute + time.Second, true}} {
		turn := Turn{Written: written, Text: "✅ на 11:58", Marks: []Mark{{Text: "на 11:58", Time: mark, Class: ClassStatus}}, Context: []visibleText{{At: written.Add(-tc.age), Text: "команда вывела 11:58 CET"}}}
		CheckRule(&turn)
		if got := len(turn.RuleFlags) > 0; got != tc.want {
			t.Errorf("age %s flagged=%v want %v", tc.age, got, tc.want)
		}
	}
}

func TestRuleClockPresentInOutputAndAbsent(t *testing.T) {
	written := time.Date(2026, 12, 8, 12, 0, 0, 0, cet)
	mark := written.Add(-2 * time.Minute)
	for _, tc := range []struct {
		text string
		want bool
	}{{"в выводе 11:58:00", false}, {"в выводе 11:57:00", true}} {
		turn := Turn{Written: written, Text: "✅ на 11:58", Marks: []Mark{{Text: "на 11:58", Time: mark, Class: ClassStatus}}, Context: []visibleText{{At: written.Add(-time.Minute), Text: tc.text}}}
		CheckRule(&turn)
		if got := len(turn.RuleFlags) > 0; got != tc.want {
			t.Errorf("%q flagged=%v want %v", tc.text, got, tc.want)
		}
	}
}

func ruleTurn(t *testing.T, written time.Time, text string) Turn {
	t.Helper()
	marks := mustMarks(t, "✅ на "+text, written)
	return Turn{Ref: "12345678:1", Written: written, Text: "✅ на " + text, Marks: marks}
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

func TestIsDateCommand(t *testing.T) {
	for _, cmd := range []string{"date", "date '+%T %Z'; tl lead", "tk ls; date +%H:%M", "echo \"$(date +%H:%M)\"", "TZ=UTC date", "x && date", "a|date", "`date`"} {
		if !IsDateCommand(cmd) {
			t.Errorf("%q — date", cmd)
		}
	}
	for _, cmd := range []string{"if true; then\n  date +%T\nfi", "X=1 Y=2 date"} {
		if !IsDateCommand(cmd) {
			t.Errorf("%q — date", cmd)
		}
	}
	for _, cmd := range []string{"git log --date=iso", "go run ./update", "validate x", "jq .date f", "dated", "date-check", "grep date f", "psql -c 'select date from t'"} {
		if IsDateCommand(cmd) {
			t.Errorf("%q — не date", cmd)
		}
	}
}

func TestDateOutput(t *testing.T) {
	written := time.Date(2026, 12, 8, 11, 41, 47, 0, time.UTC) // 12:41:47 CET
	cases := []struct {
		output, want string
	}{
		{"12:41:13 CET", "12:41:13"},
		{"11:41:13 UTC", "12:41:13"},
		{"2026-12-08T11:41:13+00:00", "12:41:13"},
		{"2026-12-08T12:41:13+01:00", "12:41:13"},
		{"2026-12-08T06:41:13-05:00", "12:41:13"},
		{"2026-12-08T06:41:13-0500", "12:41:13"},
		{"Tue  8 Dec 12:41:13 CET 2026", "12:41:13"},
		{"12:41", "12:41:00"},
		{"12:42:40 CET", "12:42:40"}, // в пределах минуты после записи
		// время с поясом важнее строк вывода без пояса
		{"12:30:00 CET\n08.12 12:40:00 lead agent …", "12:30:00"},
		{"08.12 12:40:00 lead agent …\n12:30:00 CET", "12:30:00"},
		// из равных — самое позднее
		{"12:10:00\n12:20:00", "12:20:00"},
		// после записи больше минуты и раньше на 2 часа — не время проверки
		{"12:43:00 CET\n12:35:00", "12:35:00"},
		{"10:40:00 CET\n12:35:00", "12:35:00"},
		{"12:38:00 INFO", "12:38:00"},
		{"12:38:10.123", "12:38:10"},
	}
	for _, c := range cases {
		got, ok := mustDate(t, c.output, written)
		if !ok || got.Format("15:04:05") != c.want || got.Location() != cet {
			t.Errorf("%q: %v %v, want %s", c.output, got, ok, c.want)
		}
	}
	for _, output := range []string{"2026-12-08", "", "12:43:00", "10:41:00 CET", "25:00", "12:61"} {
		if got, ok := mustDate(t, output, written); ok {
			t.Errorf("%q: %v, want none", output, got)
		}
	}
}

func TestDateOutputMidnight(t *testing.T) {
	written := time.Date(2026, 12, 8, 23, 0, 30, 0, time.UTC) // 00:00:30 CET 09.12
	got, ok := mustDate(t, "23:59:50 CET", written)
	if !ok || !got.Equal(time.Date(2026, 12, 8, 23, 59, 50, 0, cet)) {
		t.Fatalf("got %v %v", got, ok)
	}
	got, ok = mustDate(t, "11:59:50 PM", written)
	if !ok || !got.Equal(time.Date(2026, 12, 8, 23, 59, 50, 0, cet)) {
		t.Fatalf("PM: got %v %v", got, ok)
	}
	got, ok = mustDate(t, "12:00:10 AM", written)
	if !ok || !got.Equal(time.Date(2026, 12, 9, 0, 0, 10, 0, cet)) {
		t.Fatalf("AM: got %v %v", got, ok)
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

func mustDate(t *testing.T, output string, written time.Time) (time.Time, bool) {
	t.Helper()
	got, ok, err := DateOutput(output, written, cet, cet)
	if err != nil {
		t.Fatal(err)
	}
	return got, ok
}

func TestDateZone(t *testing.T) {
	for _, cmd := range []string{"date -u", "date -u +%T", "date '+%T' --utc", "date --universal", "TZ=UTC date", "TZ=Etc/UTC date +%T", "x; date -Iseconds -u"} {
		if DateZone(cmd, cet) != time.UTC {
			t.Errorf("%q — UTC", cmd)
		}
	}
	for _, cmd := range []string{"date", "date +%T; sort -u f", "date | uniq -u", "TZ=UTC tl lead; date", "TZ=Europe/Berlin date", "date +%T-u"} {
		if DateZone(cmd, cet) != cet {
			t.Errorf("%q — местный пояс", cmd)
		}
	}
	got, ok, err := DateOutput("11:38:05", time.Date(2026, 12, 8, 11, 41, 47, 0, time.UTC), time.UTC, cet)
	if err != nil || !ok || got.Format("15:04:05") != "12:38:05" || got.Location() != cet {
		t.Fatalf("UTC без пояса: %v %v %v", got, ok, err)
	}
}
