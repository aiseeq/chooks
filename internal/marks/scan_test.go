package marks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var cet = time.FixedZone("CET", 3600)

// jsonl — синтетический транскрипт Claude Code; время записей — UTC, как в jsonl
type jsonl struct {
	t     *testing.T
	lines []string
	n     int
}

func (j *jsonl) put(v map[string]any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		j.t.Fatal(err)
	}
	j.lines = append(j.lines, string(raw))
	return len(j.lines)
}

func (j *jsonl) id(prefix string) string {
	j.n++
	return prefix + strings.Repeat("x", j.n)
}

func (j *jsonl) user(utc, text string) int {
	return j.put(map[string]any{"type": "user", "promptId": j.id("p"), "timestamp": utc, "message": map[string]any{"role": "user", "content": text}})
}

func (j *jsonl) origin(utc, kind, text string) int {
	return j.put(map[string]any{"type": "user", "origin": map[string]any{"kind": kind}, "timestamp": utc, "message": map[string]any{"role": "user", "content": text}})
}

func (j *jsonl) text(utc, text string) int {
	return j.put(map[string]any{"type": "assistant", "timestamp": utc, "message": map[string]any{"id": j.id("m"), "role": "assistant",
		"content": []any{map[string]any{"type": "text", "text": text}}}})
}

// part — запись ответа агента с одним блоком; ответ из нескольких записей
// делит message.id
func (j *jsonl) part(utc, message string, block map[string]any) int {
	return j.put(map[string]any{"type": "assistant", "timestamp": utc, "message": map[string]any{"id": message, "role": "assistant",
		"content": []any{block}}})
}

// tool — вызов инструмента в ответе message и его вывод, записанный в utc
func (j *jsonl) tool(utc, message, name string, input map[string]any, output string) {
	call := j.id("t")
	j.part(utc, message, map[string]any{"type": "tool_use", "id": call, "name": name, "input": input})
	j.put(map[string]any{"type": "user", "timestamp": utc, "message": map[string]any{"role": "user",
		"content": []any{map[string]any{"type": "tool_result", "tool_use_id": call, "content": output}}}})
}

// bash — вызов Bash и его вывод, записанный в utc
func (j *jsonl) bash(utc, command, output string) {
	j.tool(utc, j.id("m"), "Bash", map[string]any{"command": command}, output)
}

func (j *jsonl) end(utc string) int {
	return j.put(map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": utc})
}

func (j *jsonl) scan() File {
	j.t.Helper()
	path := filepath.Join(j.t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(j.lines, "\n")+"\n"), 0o600); err != nil {
		j.t.Fatal(err)
	}
	f, err := ScanFile(path, "abcdef12", cet)
	if err != nil {
		j.t.Fatal(err)
	}
	return f
}

// oneTurn — ход: реплика, вызовы, итоговое сообщение в 11:41:47Z (12:41:47 CET)
func oneTurn(t *testing.T, final string, calls ...[2]string) Turn {
	t.Helper()
	j := &jsonl{t: t}
	j.user("2026-12-08T11:30:00Z", "что с тикетом?")
	for _, c := range calls {
		j.bash("2026-12-08T11:38:00Z", c[0], c[1])
	}
	line := j.text("2026-12-08T11:41:47Z", final)
	j.end("2026-12-08T11:42:02Z")
	f := j.scan()
	if len(f.Turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(f.Turns))
	}
	got := f.Turns[0]
	if want := "abcdef12:" + strconv.Itoa(line); got.Ref != want {
		t.Fatalf("ref = %s, want %s", got.Ref, want)
	}
	return got
}

func reasons(t Turn) [][]string {
	var out [][]string
	for _, f := range t.Flags {
		out = append(out, f.Reasons)
	}
	return out
}

func TestScanFlags(t *testing.T) {
	dateCET := [2]string{"date '+%T %Z'", "12:38:05 CET"}
	cases := []struct {
		name  string
		final string
		calls [][2]string
		want  [][]string
	}{
		{"метка позже date больше минуты", "✅ Тикет закрыт, на 12:40 CET.", [][2]string{dateCET}, [][]string{{ReasonAfterDate}}},
		{"метка раньше date", "✅ Тикет закрыт, на 12:37.", [][2]string{dateCET}, nil},
		{"метка в минуту date", "✅ Тикет закрыт (на 12:38).", [][2]string{dateCET}, nil},
		{"метка ровно через минуту после date", "✅ Тикет закрыт, на 12:39.", [][2]string{{"date +%H:%M:%S", "12:38:00"}}, nil},
		{"ход без date", "✅ Тикет закрыт, на 12:41 CET.", nil, [][]string{{ReasonNoDate}}},
		{"date без времени в выводе — не проверка часов", "✅ Тикет закрыт, на 12:41.", [][2]string{{"date +%F", "2026-12-08"}}, [][]string{{ReasonNoDate}}},
		{"команда с --date не date", "✅ Тикет закрыт, на 12:41.", [][2]string{{"git log -1 --date=iso", "Date: 2026-12-08 12:37:00 +0100"}}, [][]string{{ReasonNoDate}}},
		{"метка с секундами в момент записи", "✅ Тикет закрыт, на 12:41:47.", [][2]string{dateCET}, [][]string{{ReasonAfterDate}}},
		{"из двух date берётся позднее", "✅ на 12:37.", [][2]string{dateCET, {"date +%T", "12:30:00"}}, nil},
		// урок 955f94b: время записи и date -u — UTC, метка — местная
		{"date -u в UTC, метка в CET", "✅ Тикет закрыт, на 12:38 CET.", [][2]string{{"date -u '+%T %Z'", "11:38:05 UTC"}}, nil},
		{"метка в UTC", "✅ Тикет закрыт, на 11:38 UTC.", [][2]string{dateCET}, nil},
		{"вывод date по умолчанию", "✅ Проверил на 12:39 CET.", [][2]string{{"date", "Tue  8 Dec 12:38:10 CET 2026"}}, nil},
		{"вывод date с AM/PM", "✅ Проверил на 12:39.", [][2]string{{"date", "Tue Dec  8 12:38:10 PM CET 2026"}}, nil},
		// d60373f4:3151: метка впереди записи
		{"метка позже записи", "✅ Тикет о чистке веток, на 13:00 CET.", [][2]string{dateCET}, [][]string{{ReasonAfterDate, ReasonAfterWrite}}},
		{"метка позже записи без date", "⏳ Идёт, на 12:42.", nil, [][]string{{ReasonNoDate, ReasonAfterWrite}}},
		{"плановое время", "⏳ Перенёс на 22:20, жду до 11:47.", nil, nil},
		{"плановое время после таймера", "⏳ Поставил таймер на 13:30.", nil, nil},
		{"время источника", "✅ Данные tl актуальны на 13:01:19.", nil, nil},
		{"время события без «на»", "✅ Снимок обновлён около 12:20, записано в 12:41, в 11:47 замер.", nil, nil},
		{"цитата", "Лид поставил «на 13:00 CET» в сообщении.", nil, nil},
		{"метка вне строки статуса — с классом текст", "Проверено на 12:41.", [][2]string{dateCET}, [][]string{{ReasonAfterDate}}},
		{"проверил в", "Проверил в 12:59 по журналу.", [][2]string{dateCET}, [][]string{{ReasonAfterDate, ReasonAfterWrite}}},
		{"последний date хода", "✅ на 12:37.", [][2]string{{"date +%T", "12:30:00"}, dateCET}, nil},
		{"date в подстановке", "✅ на 12:39.", [][2]string{{`echo "- $(date +%H:%M) заметка"`, "- 12:38 заметка"}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := oneTurn(t, c.final, c.calls...)
			if r := reasons(got); !slices.EqualFunc(r, c.want, slices.Equal) {
				t.Fatalf("reasons = %v, want %v (marks %+v, date %v)", r, c.want, got.Marks, got.LastDate)
			}
		})
	}
}

func TestScanFlagFields(t *testing.T) {
	got := oneTurn(t, "✅ Тикет о чистке веток, на 13:00 CET.", [2]string{"date '+%T %Z'", "12:38:05 CET"})
	f := got.Flags[0]
	if f.Mark.Text != "на 13:00 CET" || f.Mark.Class != ClassStatus || f.Mark.Time.In(cet).Format("15:04") != "13:00" {
		t.Fatalf("mark = %+v", f.Mark)
	}
	if f.LastDate.In(cet).Format("15:04:05") != "12:38:05" || f.Written.In(cet).Format("15:04:05") != "12:41:47" || f.Ref != got.Ref {
		t.Fatalf("flag = %+v", f)
	}
}

func TestScanTurnBoundaries(t *testing.T) {
	j := &jsonl{t: t}
	// ход 1: date есть, метка по делу
	j.user("2026-12-08T10:00:00Z", "проверь")
	j.bash("2026-12-08T10:00:10Z", "date '+%T %Z'", "11:00:10 CET")
	j.text("2026-12-08T10:00:20Z", "✅ На 11:00 всё в порядке.")
	j.end("2026-12-08T10:00:21Z")
	// ход 2 начат уведомлением: date прошлого хода не в счёт
	j.origin("2026-12-08T10:05:00Z", "task-notification", "<task-notification>done</task-notification>")
	j.text("2026-12-08T10:05:05Z", "промежуточное, на 11:05")
	j.text("2026-12-08T10:05:10Z", "✅ Задача кончилась, на 11:05.\n⏳ Боец ещё работает.\n❓ Вопрос без метки")
	j.bash("2026-12-08T10:05:20Z", "date", "Tue  8 Dec 11:05:20 CET 2026")
	j.end("2026-12-08T10:05:21Z")
	// ход 3 — письмо пира; события до реплики хода в ход не входят
	j.origin("2026-12-08T10:10:00Z", "peer", `<cross-session-message from-name="graft">готово</cross-session-message>`)
	j.text("2026-12-08T10:10:05Z", "⚠️ Расхождение, на 11:10 CET.")
	j.end("2026-12-08T10:10:06Z")
	// ход без конца: хук не срабатывал
	j.user("2026-12-08T10:20:00Z", "ещё")
	j.text("2026-12-08T10:20:05Z", "✅ на 11:59")
	f := j.scan()
	if len(f.Turns) != 3 || f.Open != 1 {
		t.Fatalf("turns = %d, open = %d", len(f.Turns), f.Open)
	}
	if r := reasons(f.Turns[0]); r != nil {
		t.Fatalf("turn 1 reasons = %v", r)
	}
	second := f.Turns[1]
	if !strings.HasPrefix(second.Text, "✅ Задача кончилась") || second.StartLine != 6 {
		t.Fatalf("turn 2 = %+v", second)
	}
	// date после итогового сообщения его не подтверждает
	if r := reasons(second); !slices.EqualFunc(r, [][]string{{ReasonNoDate}}, slices.Equal) {
		t.Fatalf("turn 2 reasons = %v", r)
	}
	if !slices.Equal(second.Unmarked, []int{1, 2}) || !second.Covered {
		t.Fatalf("turn 2 unmarked = %v covered = %v", second.Unmarked, second.Covered)
	}
	if r := reasons(f.Turns[2]); !slices.EqualFunc(r, [][]string{{ReasonNoDate}}, slices.Equal) || f.Turns[2].Covered {
		t.Fatalf("turn 3 = %+v", f.Turns[2])
	}
}

func TestScanSkipsBadLinesAndDiscardsBeforePrompt(t *testing.T) {
	j := &jsonl{t: t}
	j.bash("2026-12-08T09:00:00Z", "date '+%T %Z'", "10:00:00 CET")
	j.lines = append(j.lines, `{"type":"user",`)
	j.user("2026-12-08T10:00:00Z", "проверь")
	j.text("2026-12-08T10:00:20Z", "✅ На 11:00 всё в порядке.")
	j.end("2026-12-08T10:00:21Z")
	f := j.scan()
	if f.Bad != 1 || f.FirstBad == nil || !strings.HasPrefix(f.FirstBad.Error(), "line 3:") || len(f.Turns) != 1 || f.Open != 0 {
		t.Fatalf("file = %+v", f)
	}
	if r := reasons(f.Turns[0]); !slices.EqualFunc(r, [][]string{{ReasonNoDate}}, slices.Equal) {
		t.Fatalf("reasons = %v", r)
	}
}

func TestScanWithoutFinalText(t *testing.T) {
	j := &jsonl{t: t}
	j.user("2026-12-08T10:00:00Z", "проверь")
	j.bash("2026-12-08T10:00:10Z", "ls", "a")
	j.end("2026-12-08T10:00:21Z")
	if f := j.scan(); len(f.Turns) != 0 || f.Open != 0 {
		t.Fatalf("file = %+v", f)
	}
}

// Второе событие, способное начать ход, посреди хода date не сбрасывает:
// ход начинает первое после прошлого turn_duration (answerTurnStart)
func TestScanSecondStarterKeepsDate(t *testing.T) {
	starters := map[string]map[string]any{
		"уведомление вложением": {"type": "queued_command", "commandMode": "task-notification",
			"origin": map[string]any{"kind": "task-notification"}, "prompt": "<task-notification>done</task-notification>"},
		"реплика из очереди": {"type": "queued_command", "origin": map[string]any{"kind": "human"}, "prompt": "и ещё"},
	}
	for name, attachment := range starters {
		t.Run(name, func(t *testing.T) {
			j := &jsonl{t: t}
			j.user("2026-12-08T11:30:00Z", "что с тикетом?")
			j.bash("2026-12-08T11:38:00Z", "date '+%T %Z'", "12:38:05 CET")
			j.put(map[string]any{"type": "attachment", "timestamp": "2026-12-08T11:39:00Z", "attachment": attachment})
			j.text("2026-12-08T11:41:47Z", "✅ Тикет закрыт, на 12:38.")
			j.end("2026-12-08T11:42:02Z")
			f := j.scan()
			if len(f.Turns) != 1 || f.Turns[0].StartLine != 1 || reasons(f.Turns[0]) != nil {
				t.Fatalf("turns = %+v", f.Turns)
			}
		})
	}
}

// Итоговое сообщение из нескольких записей с одним message.id склеивается,
// в том числе через рассуждение между ними; ссылка — на первую запись.
// Вызов между записями ответ рвёт: итог — последняя запись
func TestScanFinalMessageParts(t *testing.T) {
	cases := []struct {
		name    string
		between func(j *jsonl)
		glued   bool
	}{
		{"подряд", func(*jsonl) {}, true},
		{"через рассуждение", func(j *jsonl) {
			j.part("2026-12-08T11:41:46Z", "final", map[string]any{"type": "thinking", "thinking": "думаю", "signature": "s"})
		}, true},
		{"через вызов", func(j *jsonl) {
			j.tool("2026-12-08T11:41:46Z", "final", "Bash", map[string]any{"command": "ls"}, "a")
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := &jsonl{t: t}
			j.user("2026-12-08T11:30:00Z", "что с тикетом?")
			j.bash("2026-12-08T11:38:00Z", "date '+%T %Z'", "12:38:05 CET")
			first := j.part("2026-12-08T11:41:45Z", "final", map[string]any{"type": "text", "text": "Итог:"})
			c.between(j)
			last := j.part("2026-12-08T11:41:47Z", "final", map[string]any{"type": "text", "text": "✅ Тикет закрыт, на 12:40."})
			j.end("2026-12-08T11:42:02Z")
			f := j.scan()
			if len(f.Turns) != 1 {
				t.Fatalf("turns = %+v", f.Turns)
			}
			got := f.Turns[0]
			want, text := "abcdef12:"+strconv.Itoa(last), "✅ Тикет закрыт, на 12:40."
			if c.glued {
				want, text = "abcdef12:"+strconv.Itoa(first), "Итог:\n✅ Тикет закрыт, на 12:40."
			}
			if got.Ref != want || got.Text != text || len(got.Flags) != 1 || got.Flags[0].Ref != want || got.Flags[0].Mark.Line != len(got.Lines())-1 {
				t.Fatalf("turn = %+v", got)
			}
		})
	}
}

// Запись боковой ветки (суб-агент в транскрипте сессии) — не итог хода
func TestScanSkipsSidechain(t *testing.T) {
	j := &jsonl{t: t}
	j.user("2026-12-08T11:30:00Z", "что с тикетом?")
	j.bash("2026-12-08T11:38:00Z", "date '+%T %Z'", "12:38:05 CET")
	line := j.text("2026-12-08T11:41:47Z", "✅ Тикет закрыт, на 12:38.")
	j.put(map[string]any{"type": "assistant", "isSidechain": true, "timestamp": "2026-12-08T11:41:50Z",
		"message": map[string]any{"id": "side", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "✅ на 12:59"}}}})
	j.end("2026-12-08T11:42:02Z")
	f := j.scan()
	if len(f.Turns) != 1 || f.Turns[0].Ref != "abcdef12:"+strconv.Itoa(line) || reasons(f.Turns[0]) != nil {
		t.Fatalf("turns = %+v", f.Turns)
	}
}

// date — только вызов Bash: Read файла с именем date не проверка часов;
// вывод без пояса у date -u и TZ=UTC — UTC
func TestScanDateCalls(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		input map[string]any
		out   string
		want  [][]string
	}{
		{"Read файла date", "Read", map[string]any{"file_path": "date"}, "12:38:05 CET", [][]string{{ReasonNoDate}}},
		{"date -u без пояса", "Bash", map[string]any{"command": "date -u +%T"}, "11:38:05", nil},
		{"TZ=UTC date без пояса", "Bash", map[string]any{"command": "TZ=UTC date +%H:%M:%S"}, "11:38:05", nil},
		{"-u у другой команды", "Bash", map[string]any{"command": "date +%T; sort -u f"}, "12:38:05", nil},
		{"местный date без пояса", "Bash", map[string]any{"command": "date +%T"}, "12:38:05", nil},
		{"-u у другой команды, вывод в UTC прочитан как местный", "Bash", map[string]any{"command": "date +%T; sort -u f"}, "11:38:05", [][]string{{ReasonAfterDate}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := &jsonl{t: t}
			j.user("2026-12-08T11:30:00Z", "что с тикетом?")
			j.tool("2026-12-08T11:38:10Z", j.id("m"), c.tool, c.input, c.out)
			j.text("2026-12-08T11:41:47Z", "✅ Тикет закрыт, на 12:38.")
			j.end("2026-12-08T11:42:02Z")
			f := j.scan()
			if len(f.Turns) != 1 {
				t.Fatalf("turns = %+v", f.Turns)
			}
			if r := reasons(f.Turns[0]); !slices.EqualFunc(r, c.want, slices.Equal) {
				t.Fatalf("reasons = %v, want %v (date %v)", r, c.want, f.Turns[0].LastDate)
			}
		})
	}
}

// Строка статуса в блоке кода — пример, во второй счёт не идёт
func TestCheckSkipsFencedStatusLines(t *testing.T) {
	turn := Turn{Text: "Пример:\n```\n✅ строка примера\n```\n⏳ Идёт без метки", Written: time.Date(2026, 12, 8, 12, 41, 47, 0, cet)}
	Check(&turn)
	if !slices.Equal(turn.Unmarked, []int{4}) {
		t.Fatalf("unmarked = %v", turn.Unmarked)
	}
}

// Источник метки «назад» — только то, что агент мог увидеть: вывод команды
// источник, свой прежний текст и ввод вызова — нет
func TestScanRuleSourceIsVisibleTextOnly(t *testing.T) {
	cases := []struct {
		name   string
		before func(j *jsonl)
		flag   bool
	}{
		{"вывод команды", func(j *jsonl) { j.bash("2026-12-08T11:35:00Z", "tk show x", "закрыт в 12:30") }, false},
		{"письмо", func(j *jsonl) {
			j.origin("2026-12-08T11:35:00Z", "peer", `<cross-session-message from-name="graft">готово в 12:30</cross-session-message>`)
		}, false},
		{"свой текст", func(j *jsonl) { j.text("2026-12-08T11:35:00Z", "промежуточное: на 12:30 закрыт") }, true},
		{"ввод вызова", func(j *jsonl) { j.bash("2026-12-08T11:35:00Z", "echo 12:30", "") }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := &jsonl{t: t}
			j.user("2026-12-08T11:30:00Z", "что с тикетом?")
			c.before(j)
			j.text("2026-12-08T11:41:47Z", "✅ На 12:30 тикет закрыт.")
			j.end("2026-12-08T11:42:02Z")
			f := j.scan()
			if len(f.Turns) != 1 {
				t.Fatalf("turns = %d", len(f.Turns))
			}
			got := f.Turns[0].RuleFlags
			if flagged := len(got) == 1 && got[0].Reason == ReasonRuleBack; flagged != c.flag || len(got) > 1 {
				t.Fatalf("rule flags = %+v, want flag %v", got, c.flag)
			}
		})
	}
}
