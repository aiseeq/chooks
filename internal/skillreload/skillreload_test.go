package skillreload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/core"
)

// fixture — скилл, файл инструкций и транскрипт сессии во временном каталоге
type fixture struct {
	t          *testing.T
	root       string
	skillDir   string
	memory     string
	transcript string
	checker    Checker
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{
		t:          t,
		root:       root,
		skillDir:   filepath.Join(root, "skills", "demo"),
		memory:     filepath.Join(root, "proj", "CLAUDE.md"),
		transcript: filepath.Join(root, "projects", "p", "sess-1.jsonl"),
		checker:    Checker{Context: context.Background(), StateDir: filepath.Join(root, "state"), FullSections: []string{"demo"}},
	}
	for _, dir := range []string{f.skillDir, filepath.Dir(f.memory), filepath.Dir(f.transcript)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

const demoFrontmatter = "---\nname: demo\ndescription: тестовый скилл\n---\n\n"

// writeFile пишет файл с временем изменения at
func (f *fixture) writeFile(path, text string, at time.Time) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

// writeSkill пишет SKILL.md с телом body и временем изменения at
func (f *fixture) writeSkill(body string, at time.Time) {
	f.t.Helper()
	f.writeFile(filepath.Join(f.skillDir, skillFileName), demoFrontmatter+body+"\n", at)
}

func jsonLine(t *testing.T, record map[string]any) string {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func stamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

// snapshotLine — запись транскрипта, которой Claude Code кладёт скилл в контекст
func snapshotLine(t *testing.T, dir, body string, at time.Time) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"type":            "user",
		"isMeta":          true,
		"timestamp":       stamp(at),
		"sourceToolUseID": "toolu_1",
		"message": map[string]any{
			"role":    "user",
			"content": []map[string]string{{"type": "text", "text": loadHeader + dir + "\n\n" + body}},
		},
	})
}

// attachmentLine — вложение Claude Code
func attachmentLine(t *testing.T, at time.Time, attachment map[string]any) string {
	t.Helper()
	return jsonLine(t, map[string]any{"type": "attachment", "timestamp": stamp(at), "attachment": attachment})
}

// instructionsLine — список инструкций при старте или после сжатия
func (f *fixture) instructionsLine(content string, at time.Time) string {
	return attachmentLine(f.t, at, map[string]any{
		"type":  "instructions",
		"files": []map[string]string{{"path": f.memory, "type": "Project", "content": content}},
	})
}

// noteLine — заметка Claude Code «файл изменён на диске»
func (f *fixture) noteLine(path, snippet string, at time.Time) string {
	return attachmentLine(f.t, at, map[string]any{"type": "edited_text_file", "filename": path, "snippet": snippet})
}

// compactLines — сжатие: граница и переложенный список инструкций
func (f *fixture) compactLines(memoryContent string, at time.Time) []string {
	lines := []string{jsonLine(f.t, map[string]any{"type": "system", "subtype": "compact_boundary", "timestamp": stamp(at)})}
	if memoryContent != "" {
		lines = append(lines, f.instructionsLine(memoryContent, at))
	}
	return lines
}

// assistantLine — ответ модели, возможно с вызовом инструмента по файлу
func assistantLine(t *testing.T, at time.Time, tool, path string) string {
	t.Helper()
	content := []map[string]any{{"type": "text", "text": "ок"}}
	if tool != "" {
		content = append(content, map[string]any{"type": "tool_use", "id": "toolu_2", "name": tool, "input": map[string]any{"file_path": path}})
	}
	return jsonLine(t, map[string]any{"type": "assistant", "timestamp": stamp(at), "message": map[string]any{"role": "assistant", "content": content}})
}

// appendTranscript дописывает строки в транскрипт
func (f *fixture) appendTranscript(lines ...string) {
	f.t.Helper()
	file, err := os.OpenFile(f.transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	for _, line := range lines {
		if _, err := file.WriteString(line); err != nil {
			f.t.Fatal(err)
		}
	}
}

// load дописывает вызов скилла
func (f *fixture) load(body string, at time.Time) {
	f.t.Helper()
	f.appendTranscript(snapshotLine(f.t, f.skillDir, body, at))
}

func (f *fixture) check(event Event) []Notice {
	f.t.Helper()
	if event.SessionID == "" {
		event.SessionID = "sess-1"
	}
	if event.TranscriptPath == "" {
		event.TranscriptPath = f.transcript
	}
	result, err := f.checker.Check(event)
	if err != nil {
		f.t.Fatalf("Check: %v", err)
	}
	for _, w := range result.Warnings {
		f.t.Logf("warning: %v", w)
	}
	return result.Notices
}

// compactSkill — сжатие, после которого Claude Code вернул агенту копию скилла
func (f *fixture) compactSkill(body string, at time.Time) {
	f.t.Helper()
	f.appendTranscript(f.compactLines("", at)...)
	f.appendTranscript(attachmentLine(f.t, at, map[string]any{
		"type":   "invoked_skills",
		"skills": []map[string]string{{"name": "demo", "path": "userSettings:demo", "content": loadHeader + f.skillDir + "\n\n" + body}},
	}))
}

// wantDiff проверяет одну выдачу с diff, где есть и нет нужные строки
func wantDiff(t *testing.T, got []Notice, has, hasNot []string) Notice {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("ждали одну выдачу, получили %d: %+v", len(got), got)
	}
	n := got[0]
	if n.Diff == "" {
		t.Fatalf("ждали diff, получили выдачу без него: %+v", n)
	}
	for _, s := range has {
		if !strings.Contains(n.Diff, s) {
			t.Errorf("в diff нет %q:\n%s", s, n.Diff)
		}
	}
	for _, s := range hasNot {
		if strings.Contains(n.Diff, s) {
			t.Errorf("в diff лишнее %q:\n%s", s, n.Diff)
		}
	}
	return n
}

func TestSkillDiffOncePerEditFromDeliveredText(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("# Правила\nВерсия 1.", base)
	f.load("# Правила\nВерсия 1.", base.Add(time.Minute))

	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("скилл не менялся, а выдач %d", len(got))
	}

	f.writeSkill("# Правила\nВерсия 2.", base.Add(10*time.Minute))
	n := wantDiff(t, f.check(Event{}), []string{"-Версия 1.", "+Версия 2.", "@@ -2 +2 @@ Правила"}, nil)
	if n.Name != "demo" || n.Kind != kindSkill {
		t.Errorf("выдача не о скилле demo: %+v", n)
	}
	if !strings.Contains(FormatIn([]Notice{n}, time.Local), "Правка уже действует") {
		t.Errorf("текст выдачи с diff просит перечитать: %s", FormatIn([]Notice{n}, time.Local))
	}

	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("о той же правке сказали повторно: %+v", got)
	}

	// Следующий diff — от показанного текста, а не от снимка вызова
	f.writeSkill("# Правила\nВерсия 3.", base.Add(20*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Версия 2.", "+Версия 3."}, []string{"Версия 1."})
}

func TestCheckAbandonedDuringSaveRedeliversNotice(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("# Rules\nVersion one.", base)
	f.load("# Rules\nVersion one.", base.Add(time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("unchanged skill produced notices: %+v", got)
	}
	f.writeSkill("# Rules\nVersion two.", base.Add(10*time.Minute))
	stateName, err := stateFileName("sess-1", "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := readStateUnlocked(f.checker.StateDir, stateName)
	if err != nil {
		t.Fatal(err)
	}
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}

	first := f.checker
	first.Ready = func(Result) bool { return false } // хук уже бросил ожидание
	result, err := first.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil || len(result.Notices) != 0 {
		t.Fatalf("abandoned check result = %+v, %v", result, err)
	}
	after, err := readStateUnlocked(f.checker.StateDir, stateName)
	if err != nil {
		t.Fatal(err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeJSON, afterJSON) {
		t.Fatalf("state changed after abandoned notice rollback:\nbefore: %s\nafter:  %s", beforeJSON, afterJSON)
	}

	got := f.check(Event{})
	n := wantDiff(t, got, []string{"-Version one.", "+Version two."}, nil)
	if n.Name != "demo" {
		t.Fatalf("unexpected notice: %+v", n)
	}
}

func TestCheckClaimedNoticeDeliveredOnce(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("# Rules\nVersion one.", base)
	f.load("# Rules\nVersion one.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("# Rules\nVersion two.", base.Add(10*time.Minute))

	checker := f.checker
	stateName, err := stateFileName("sess-1", "")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(f.checker.StateDir, stateName)
	readState := func() string {
		t.Helper()
		data, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := readState()
	var ready Result
	checker.Ready = func(result Result) bool {
		ready = result
		if readState() != before {
			t.Error("состояние записано до выдачи итога: хук ждёт диск")
		}
		return true
	}
	result, err := checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil || len(result.Notices) != 1 {
		t.Fatalf("claimed check result = %+v, %v", result, err)
	}
	if len(ready.Notices) != 1 {
		t.Fatalf("итог до записи без напоминания: %+v", ready)
	}
	if readState() == before {
		t.Fatal("состояние после выдачи не записано")
	}
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("claimed notice repeated: %+v", got)
	}
}

func TestBaseSurvivesHookRestart(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("А.", base)
	f.load("А.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("Б.", base.Add(2*time.Minute))
	f.check(Event{})

	// Новый процесс хука: только каталог записей
	f.checker = Checker{Context: context.Background(), StateDir: f.checker.StateDir}
	f.writeSkill("В.", base.Add(3*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Б.", "+В."}, []string{"А."})
}

func TestLargeEditGivesChangedSectionsInFull(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	text := "Вступление.\n\n# Шаги\nкоротко.\n\n# Лишнее\nуберём.\n\n# Итог\nготово."
	f.writeSkill(text, base)
	f.load(text, base.Add(time.Minute))
	f.check(Event{})

	long := strings.TrimSpace(strings.Repeat("длинное правило ```код``` ", 150))
	f.writeSkill("Вступление.\n\n# Шаги\n"+long+"\n\n# Итог\nготово.", base.Add(5*time.Minute))
	got := f.check(Event{})
	if len(got) != 1 || got[0].Diff != "" || got[0].DiffBytes <= diffLimit {
		t.Fatalf("правка больше %d Б: ждали выдачу без diff, получили %+v", diffLimit, got)
	}
	n := got[0]
	if len(n.Full) != 1 || n.Full[0].Title != "Шаги" || !strings.Contains(n.Full[0].Text, long) {
		t.Fatalf("ждали раздел «Шаги» целиком, получили %+v", n.Full)
	}
	if strings.Join(n.Dropped, ",") != "Лишнее" {
		t.Errorf("удалённые разделы %v, ждали [Лишнее]", n.Dropped)
	}
	out := FormatIn(got, time.Local)
	for _, want := range []string{"Правка уже действует", "Раздел «Шаги»:\n````markdown\n# Шаги\n" + long + "\n````", "Раздел «Лишнее» удалён."} {
		if !strings.Contains(out, want) {
			t.Errorf("в выдаче нет %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"готово.", "Вступление.", "Вызови Skill"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("в выдаче лишнее %q: неизменённый раздел или просьба вызвать заново", unwanted)
		}
	}
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("о большой правке сказали повторно: %d", len(got))
	}
}

func TestHugeEditFallsBackToReload(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("# Шаги\nкоротко.\n# Итог\nготово.", base)
	f.load("# Шаги\nкоротко.\n# Итог\nготово.", base.Add(time.Minute))
	f.check(Event{})

	long := strings.Repeat("длинное правило ", 600)
	f.writeSkill("# Шаги\n"+long+"\n# Итог\nготово.", base.Add(5*time.Minute))
	got := f.check(Event{})
	if len(got) != 1 || got[0].Diff != "" || len(got[0].Full) != 0 {
		t.Fatalf("разделы больше %d Б: ждали просьбу вызвать заново, получили %+v", sectionsLimit, got)
	}
	if strings.Join(got[0].Sections, ",") != "Шаги" {
		t.Errorf("изменённые разделы %v, ждали [Шаги]", got[0].Sections)
	}
	text := FormatIn(got, time.Local)
	for _, want := range []string{"изменены разделы «Шаги»", "вызови его заново"} {
		if !strings.Contains(text, want) {
			t.Errorf("в выдаче нет %q: %s", want, text)
		}
	}
}

// Правка на 5 КБ: обычному скиллу — строка с названиями разделов и больше
// ничего, исключениям и файлу инструкций — разделы целиком
func TestMiddleEditSectionsOnlyForExceptions(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("длинное правило ", 170))
	cases := map[string]struct {
		name, tail string
		configured []string
		full       bool
	}{
		"обычный скилл":            {name: "demo"},
		"другой скилл в настройке": {name: "demo", configured: []string{"other"}},
		"скилл из настройки":       {name: "demo", configured: []string{"demo"}, full: true},
		"скилл каталога проекта":   {name: "apps/web:demo", configured: []string{"demo"}, full: true},
		"условие согласия":         {name: "demo", tail: "\nПосле «да» пользователя.", full: true},
		"согласие с заглавной":     {name: "demo", tail: "\n«Да» пользователя.", full: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := fullSectionsSkill(c.name, "", long+c.tail, c.configured); got != c.full {
				t.Errorf("fullSectionsSkill = %v, ждали %v", got, c.full)
			}
			if c.name != "demo" {
				return
			}
			f := newFixture(t)
			f.checker.FullSections = c.configured
			base := time.Now().Add(-time.Hour)
			f.writeSkill("# Шаги\nкоротко."+c.tail, base)
			f.load("# Шаги\nкоротко."+c.tail, base.Add(time.Minute))
			f.check(Event{})
			f.writeSkill("# Шаги\n"+long+c.tail, base.Add(5*time.Minute))
			got := f.check(Event{})
			if len(got) != 1 || (len(got[0].Full) == 1) != c.full {
				t.Fatalf("разделы целиком: ждали %v, получили %+v", c.full, got)
			}
			text := FormatIn(got, time.Local)
			if strings.Contains(text, long) != c.full || strings.Contains(text, "иначе ничего не делай") == c.full {
				t.Errorf("текст выдачи: %s", text)
			}
			if again := f.check(Event{}); len(again) != 0 {
				t.Errorf("правка пришла второй раз: %+v", again)
			}
		})
	}
}

// Файлу инструкций предел прежний: правка на 5 КБ приходит разделами, а
// сверх предела — просьбой перечитать
func TestMiddleMemoryEditGivesSections(t *testing.T) {
	f := newFixture(t)
	f.checker.FullSections = nil
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "# А\n- правило 1\n", base)
	f.appendTranscript(f.instructionsLine("# А\n- правило 1", base.Add(time.Minute)))
	f.check(Event{})
	// Первую правку показывает Claude Code, дальше файл несёт хук
	f.writeFile(f.memory, "# А\n- правило 2\n", base.Add(5*time.Minute))
	f.appendTranscript(f.noteLine(f.memory, "1\t# А\n2\t- правило 2", base.Add(5*time.Minute)), assistantLine(t, base.Add(5*time.Minute), "", ""))
	f.check(Event{})

	long := strings.TrimSpace(strings.Repeat("длинное правило ", 170))
	f.writeFile(f.memory, "# А\n"+long+"\n", base.Add(10*time.Minute))
	got := f.check(Event{})
	if len(got) != 1 || got[0].Kind != kindMemory || len(got[0].Full) != 1 || !strings.Contains(FormatIn(got, time.Local), long) {
		t.Fatalf("ждали раздел «А» целиком, получили %+v", got)
	}

	f.writeFile(f.memory, "# А\n"+strings.Repeat("другое правило ", 600)+"\n", base.Add(15*time.Minute))
	got = f.check(Event{})
	if text := FormatIn(got, time.Local); len(got) != 1 || !strings.Contains(text, "изменены разделы «А». Перечитай их (Read "+f.memory+")") {
		t.Errorf("правка сверх предела: %s", text)
	}
}

func TestEditsBetweenEventsGiveOneCumulativeDiff(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Шаг 1.\nХвост 1.", base)
	f.load("Шаг 1.\nХвост 1.", base.Add(time.Minute))
	f.check(Event{})

	// Две правки подряд без события хука между ними
	f.writeSkill("Шаг 2.\nХвост 1.", base.Add(5*time.Minute))
	f.writeSkill("Шаг 3.\nХвост 3.", base.Add(6*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Шаг 1.", "-Хвост 1.", "+Шаг 3.", "+Хвост 3."}, []string{"Шаг 2."})
}

func TestTouchWithoutEditIsSilent(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Текст.", base)
	f.load("Текст.", base.Add(time.Minute))
	f.check(Event{})

	// Сон и выкладка конфигурации меняют время файла, не трогая текст
	f.writeSkill("Текст.", base.Add(30*time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("время изменилось без правки текста, а выдач %d", len(got))
	}
}

func TestRevertToSnapshotAfterNoticeIsShown(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Исходный.", base)
	f.load("Исходный.", base.Add(time.Minute))
	f.check(Event{})

	f.writeSkill("Правка.", base.Add(5*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"+Правка."}, nil)
	// Агент уже работает по правке: откат — тоже правка
	f.writeSkill("Исходный.", base.Add(6*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Правка.", "+Исходный."}, nil)
}

func TestReloadResetsBase(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Старый.", base)
	f.load("Старый.", base.Add(time.Minute))
	f.check(Event{})

	f.writeSkill("Новый.", base.Add(5*time.Minute))
	f.load("Новый.", base.Add(6*time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("скилл вызван заново, а выдач %d", len(got))
	}
	f.writeSkill("Новейший.", base.Add(7*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Новый.", "+Новейший."}, nil)
}

func TestCompactionRestoresOldSnapshot(t *testing.T) {
	// Сжатие подкладывает снимок вызова, а не текст с показанной правкой
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Снимок.", base)
	f.load("Снимок.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("Правка.", base.Add(5*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"+Правка."}, nil)

	// До выдачи после сжатия файл изменился ещё раз: новую правку агент не
	// видел, она приходит от текста вызова
	f.compactSkill("Снимок.", base.Add(10*time.Minute))
	f.writeSkill("Вторая правка.", base.Add(11*time.Minute))
	got := f.check(Event{})
	wantDiff(t, got, []string{"-Снимок.", "+Вторая правка."}, nil)
	// Сессия 7ec55eed 01.11 04:24: в выдаче «текст в контексте от» стояло время
	// прошлой выдачи (позже правки), хотя в контексте снова текст вызова
	if loaded := got[0].LoadedAt; loaded.Sub(base.Add(time.Minute)).Abs() > time.Second {
		t.Fatalf("текст в контексте — снимок вызова %s, а в выдаче %s", timeIn(base.Add(time.Minute), time.Local), timeIn(loaded, time.Local))
	}
}

// repeatLine — выдача повтора после сжатия
const repeatLine = "Скилл demo обновлён, после сжатия к тебе вернулся прежний текст. Вызови его заново: тогда новый останется и после следующих сжатий."

// Правка, которую агент уже получил, после каждого сжатия приходит одной
// строкой: у скилла с условием согласия и у урезанной копии тоже
func TestRepeatAfterCompactionIsOneLine(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("длинное правило ", 170))
	for name, c := range map[string]struct{ old, edited, copied string }{
		"diff":              {"Снимок.", "Правка.", "Снимок."},
		"разделы целиком":   {"# Шаги\nПосле «да».", "# Шаги\nПосле «да».\n" + long, "# Шаги\nПосле «да»."},
		"перечень разделов": {"# Шаги\nкоротко.", "# Шаги\n" + long, "# Шаги\nкоротко."},
		"урезанная копия":   {"# Шаги\nкоротко.", "# Шаги\nПравка.", "# Шаги\n\n" + truncatedMarker},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checker.FullSections = nil
			base := time.Now().Add(-time.Hour)
			f.writeSkill(c.old, base)
			f.load(c.old, base.Add(time.Minute))
			f.check(Event{})
			f.writeSkill(c.edited, base.Add(5*time.Minute))
			if first := FormatIn(f.check(Event{}), time.Local); first == "" || strings.Contains(first, "после сжатия") {
				t.Fatalf("первая выдача: %q", first)
			}
			stored := filepath.Join(newDirStore(f.checker.StateDir).dir, textHash(c.edited))
			for _, at := range []time.Duration{10, 20} {
				if err := os.Chtimes(stored, base.AddDate(0, 0, -20), base.AddDate(0, 0, -20)); err != nil {
					t.Fatal(err)
				}
				f.compactSkill(c.copied, base.Add(at*time.Minute))
				if got := FormatIn(f.check(Event{}), time.Local); got != repeatLine {
					t.Errorf("повтор после сжатия: %q", got)
				}
				if info, err := os.Stat(stored); err != nil || time.Since(info.ModTime()) > time.Hour {
					t.Errorf("текст, от которого пойдёт следующий diff, не освежён: %v", err)
				}
				if again := f.check(Event{}); len(again) != 0 {
					t.Errorf("строка пришла второй раз без сжатия: %+v", again)
				}
			}
			f.writeSkill(c.edited+"\nЕщё.", base.Add(30*time.Minute))
			if next := FormatIn(f.check(Event{}), time.Local); next == "" || strings.Contains(next, "после сжатия") {
				t.Errorf("новая правка после повтора: %q", next)
			}
			f.load(c.edited+"\nЕщё.", base.Add(40*time.Minute))
			f.compactSkill(c.edited+"\nЕщё.", base.Add(50*time.Minute))
			if got := f.check(Event{}); len(got) != 0 {
				t.Errorf("скилл вызван заново, а после сжатия выдача %+v", got)
			}
		})
	}
}

// Скилл вызван заново, а Claude Code отдал прежнюю копию: это не сжатие,
// правка приходит целиком
func TestStaleReloadIsNotRepeat(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Снимок.", base)
	f.load("Снимок.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("Правка.", base.Add(5*time.Minute))
	f.check(Event{})
	f.load("Снимок.", base.Add(6*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Снимок.", "+Правка."}, nil)
}

// Агент получил правку, сам вернул файл к тексту вызова, и правка появилась
// снова: сжатия не было, она приходит целиком. Прочёл её сам — после сжатия
// это по-прежнему повтор
func TestOwnEditBetweenDeliveriesIsNotRepeat(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Снимок.", base)
	f.load("Снимок.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("Правка.", base.Add(5*time.Minute))
	f.check(Event{})

	f.appendTranscript(assistantLine(t, base.Add(6*time.Minute), "Read", filepath.Join(f.skillDir, skillFileName)))
	f.check(Event{})
	f.compactSkill("Снимок.", base.Add(7*time.Minute))
	if got := FormatIn(f.check(Event{}), time.Local); got != repeatLine {
		t.Errorf("после чтения и сжатия: %q", got)
	}

	f.writeSkill("Снимок.", base.Add(10*time.Minute))
	f.appendTranscript(assistantLine(t, base.Add(10*time.Minute), "Edit", filepath.Join(f.skillDir, skillFileName)))
	f.check(Event{})
	f.writeSkill("Правка.", base.Add(15*time.Minute))
	f.check(Event{})
	f.appendTranscript(assistantLine(t, base.Add(16*time.Minute), "", ""))
	wantDiff(t, f.check(Event{}), []string{"-Снимок.", "+Правка."}, nil)
}

func TestOwnEditIsNotShown(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("До.", base)
	f.load("До.", base.Add(time.Minute))
	f.check(Event{})

	f.writeSkill("После.", base.Add(2*time.Minute))
	f.appendTranscript(assistantLine(t, base.Add(2*time.Minute), "Edit", filepath.Join(f.skillDir, skillFileName)))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("агент сам изменил файл, а ему показали правку: %+v", got)
	}
	f.appendTranscript(assistantLine(t, base.Add(3*time.Minute), "", ""))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("после ответа модели своя правка всплыла как чужая: %+v", got)
	}
}

func TestFirstSightComparesSnapshot(t *testing.T) {
	// Сессия жила до установки хука: вызов давний, файл с тех пор правили
	f := newFixture(t)
	base := time.Now().Add(-48 * time.Hour)
	f.load("Как было.", base)
	f.writeSkill("Как стало.", base.Add(time.Hour))
	wantDiff(t, f.check(Event{}), []string{"-Как было.", "+Как стало."}, nil)

	g := newFixture(t)
	g.load("Тот же.", base)
	g.writeSkill("Тот же.", base.Add(time.Hour))
	if got := g.check(Event{}); len(got) != 0 {
		t.Fatalf("текст совпал со снимком, а выдач %d", len(got))
	}
}

func TestSlashArgumentsAndSkillDirAreRendered(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-48 * time.Hour)
	// Снимок с подставленным каталогом и хвостом аргументов /имя
	snapshot := "Папка " + f.skillDir + ".\n\n\nARGUMENTS: что-то"
	f.load(snapshot, base)
	f.writeSkill("Папка ${CLAUDE_SKILL_DIR}.", base.Add(time.Hour))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("тот же текст после подстановок, а выдач %d", len(got))
	}
}

func TestMemoryFirstEditLeftToClaudeCode(t *testing.T) {
	// При старте Claude Code сам показывает первую правку CLAUDE.md
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "Раздел\n- правило 1\n", base)
	f.appendTranscript(f.instructionsLine("Раздел\n- правило 1", base.Add(time.Minute)))
	f.check(Event{})

	f.writeFile(f.memory, "Раздел\n- правило 2\n", base.Add(5*time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("первую правку покажет Claude Code, а хук выдал %+v", got)
	}
	f.appendTranscript(f.noteLine(f.memory, "1\tРаздел\n2\t- правило 2", base.Add(5*time.Minute)), assistantLine(t, base.Add(5*time.Minute), "", ""))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("Claude Code показал правку, а хук повторил её: %+v", got)
	}

	// После своей заметки Claude Code файл не отслеживает: правку несёт хук
	f.writeFile(f.memory, "Раздел\n- правило 3\n", base.Add(10*time.Minute))
	n := wantDiff(t, f.check(Event{}), []string{"-- правило 2", "+- правило 3", "@@ -2 +2 @@ Раздел"}, []string{"правило 1"})
	if n.Kind != kindMemory || !strings.Contains(FormatIn([]Notice{n}, time.Local), "Инструкции "+f.memory) {
		t.Errorf("выдача не о файле инструкций: %s", FormatIn([]Notice{n}, time.Local))
	}
}

func TestMemoryEditMissedByClaudeCodeIsShown(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- было\n", base)
	f.appendTranscript(f.instructionsLine("- было", base.Add(time.Minute)))
	f.check(Event{})

	f.writeFile(f.memory, "- стало\n", base.Add(5*time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("до ответа модели правку ждут от Claude Code, а хук выдал %+v", got)
	}
	// Второе событие до ответа модели (UserPromptSubmit вслед за PostToolBatch)
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("модель ещё не отвечала, а хук выдал %+v", got)
	}
	f.appendTranscript(assistantLine(t, base.Add(6*time.Minute), "", ""))
	wantDiff(t, f.check(Event{}), []string{"-- было", "+- стало"}, nil)
}

func TestMemoryEmptyNoteIsNotDelivery(t *testing.T) {
	// Заметка без фрагмента («changes are not shown») правку не показала
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- раз\n", base)
	f.appendTranscript(f.instructionsLine("- раз", base.Add(time.Minute)))
	f.check(Event{})
	f.writeFile(f.memory, "- два\n", base.Add(5*time.Minute))
	f.check(Event{})
	f.appendTranscript(f.noteLine(f.memory, "", base.Add(5*time.Minute)))
	wantDiff(t, f.check(Event{}), []string{"-- раз", "+- два"}, nil)
}

func TestMemoryAfterCompactionShownAtOnce(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- старт\n", base)
	f.appendTranscript(f.instructionsLine("- старт", base.Add(time.Minute)))
	f.writeFile(f.memory, "- до сжатия\n", base.Add(3*time.Minute))
	// Сжатие переложило текущий текст: правка до сжатия у агента уже есть
	f.appendTranscript(f.compactLines("- до сжатия", base.Add(4*time.Minute))...)
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("сжатие переложило текущий текст, а хук выдал %+v", got)
	}

	f.writeFile(f.memory, "- после сжатия\n", base.Add(10*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-- до сжатия", "+- после сжатия"}, []string{"старт"})
}

func TestMemoryNestedLostOnCompaction(t *testing.T) {
	// Сжатие не перекладывает подгруженный по ходу файл: Claude Code его больше
	// не отслеживает, правку несёт хук сразу
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- вложенный\n", base)
	f.appendTranscript(attachmentLine(t, base.Add(time.Minute), map[string]any{
		"type": "nested_memory", "path": f.memory, "content": map[string]any{"path": f.memory, "content": "- вложенный"},
	}))
	f.appendTranscript(f.compactLines("", base.Add(4*time.Minute))...)
	f.writeFile(f.memory, "- вложенный, правка\n", base.Add(10*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"+- вложенный, правка"}, nil)
}

func TestStaleLoadShownAtOnce(t *testing.T) {
	// Claude Code положил при старте прежнюю версию из кеша: файл изменён
	// раньше загрузки, заметки о нём не будет
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- новое\n", base)
	f.appendTranscript(f.instructionsLine("- старое", base.Add(time.Minute)))
	wantDiff(t, f.check(Event{}), []string{"-- старое", "+- новое"}, nil)
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("о той же правке сказали повторно: %+v", got)
	}
}

func TestMemoryCommentsAreNotChanges(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeFile(f.memory, "- правило\n<!--\nзаметка для людей\n-->\n", base)
	f.appendTranscript(f.instructionsLine("- правило", base.Add(time.Minute)))
	f.appendTranscript(f.compactLines("- правило", base.Add(2*time.Minute))...)
	f.writeFile(f.memory, "- правило\n<!--\nдругая заметка\n-->\n", base.Add(5*time.Minute))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("изменился только HTML-комментарий, которого нет в контексте, а выдач %d", len(got))
	}
}

func TestPartialLineWaitsForCompletion(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Один.", base)
	line := snapshotLine(t, f.skillDir, "Один.", base.Add(time.Minute))
	f.appendTranscript(line[:len(line)/2])

	result, err := f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil {
		t.Fatal(err)
	}
	if result.NewLoads != 0 {
		t.Fatalf("недописанная строка засчитана как вызов")
	}

	f.appendTranscript(line[len(line)/2:])
	result, err = f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil {
		t.Fatal(err)
	}
	if result.NewLoads != 1 {
		t.Fatalf("дописанная строка не прочитана: вызовов %d", result.NewLoads)
	}
}

func TestIgnoresCopiesOfSnapshotText(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Тело.", base)
	text := loadHeader + f.skillDir + "\n\nТело."
	blob, _ := json.Marshal(map[string]any{"type": "api-request-blob", "message": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}})
	// Результат инструмента с копией вложения инструкций (вывод jq по транскрипту)
	copied := `{"type":"attachment","attachment":{"type":"instructions","files":[{"path":"` + f.memory + `","content":"x"}]}}`
	result, _ := json.Marshal(map[string]any{"type": "user", "timestamp": stamp(base), "message": map[string]any{"content": []map[string]any{{"type": "tool_result", "content": text + copied}}}})
	f.appendTranscript(string(blob)+"\n", string(result)+"\n")

	got, err := f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil {
		t.Fatal(err)
	}
	if got.NewLoads != 0 {
		t.Fatalf("копии текста засчитаны как загрузка: %d", got.NewLoads)
	}
}

// Запись без вложения и с "attachment": null — не вложение и не ошибка: метка
// в её тексте лишь пропускает строку к разбору
func TestRecordWithoutAttachmentIsSkipped(t *testing.T) {
	f := newFixture(t)
	f.appendTranscript(`{"type":"summary","timestamp":"2026-11-10T10:00:00Z","note":{"type":"assistant"}}`+"\n",
		`{"type":"attachment","timestamp":"2026-11-10T10:00:00Z","attachment":null,"note":{"type":"assistant"}}`+"\n")

	result, err := scanTranscript(f.transcript, 0, time.Time{}, false)
	if err != nil || !result.Complete || len(result.Broken) != 0 || len(result.Events) != 0 {
		t.Fatalf("result = %+v, err = %v, want both records skipped without an error", result, err)
	}
}

// Нечитаемый вход Edit — ошибка в Broken, а чтение идёт дальше: иначе смещение
// осталось бы на этой записи и хук не увидел бы ничего после неё
func TestMalformedToolInputIsReportedAndSkipped(t *testing.T) {
	f := newFixture(t)
	f.appendTranscript(`{"type":"assistant","timestamp":"2026-11-10T10:00:00Z","message":{"content":[{"type":"tool_use","name":"Edit","input":"malformed"}]}}` + "\n")
	f.appendTranscript(`{"type":"system","subtype":"compact_boundary","timestamp":"2026-11-10T10:01:00Z"}` + "\n")

	result, err := scanTranscript(f.transcript, 0, time.Time{}, false)
	if err != nil || !result.Complete {
		t.Fatalf("complete = %v, err = %v", result.Complete, err)
	}
	if len(result.Broken) != 1 || !strings.Contains(result.Broken[0].Error(), "Edit input is malformed") {
		t.Errorf("broken = %v, want the malformed Edit input", result.Broken)
	}
	if n := len(result.Events); n == 0 || result.Events[n-1].Kind != evCompact {
		t.Errorf("events = %+v, want the compaction after the broken record", result.Events)
	}
}

func TestSubagentHasOwnTranscriptAndForkInherits(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Родитель.", base)
	f.load("Родитель.", base.Add(time.Minute))
	f.check(Event{})

	agentTranscript := strings.TrimSuffix(f.transcript, ".jsonl") + "/subagents/agent-a1.jsonl"
	if err := os.MkdirAll(filepath.Dir(agentTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentTranscript, []byte(`{"type":"user","message":{"content":"задание"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Обычный субагент скилл не вызывал: родительский вызов не его
	f.check(Event{AgentID: "a1", AgentType: "general-purpose"})
	// Форк унаследовал снимок родителя
	f.check(Event{AgentID: "a2", AgentType: "fork"})

	f.writeSkill("Правка.", base.Add(10*time.Minute))
	if got := f.check(Event{AgentID: "a1", AgentType: "general-purpose"}); len(got) != 0 {
		t.Fatalf("субагент без вызова получил выдачу: %+v", got)
	}
	if got := f.check(Event{AgentID: "a2", AgentType: "fork"}); len(got) != 1 {
		t.Fatalf("форк с унаследованным снимком не получил выдачу: %d", len(got))
	}
	if got := f.check(Event{}); len(got) != 1 {
		t.Fatalf("основной разговор не получил выдачу: %d", len(got))
	}
}

func TestConcurrentEventsNotifyOnce(t *testing.T) {
	// UserPromptSubmit и PostToolBatch приходят почти одновременно
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("А.", base)
	f.load("А.", base.Add(time.Minute))
	f.check(Event{})
	f.writeSkill("Б.", base.Add(5*time.Minute))

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 8 {
		wg.Go(func() {
			result, err := f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			total += len(result.Notices)
			mu.Unlock()
		})
	}
	wg.Wait()
	if total != 1 {
		t.Fatalf("одна правка — одна выдача, а пришло %d", total)
	}
}

func TestScanBudgetDefersNotices(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.load("Давний.", base)
	f.writeSkill("Изменённый.", base.Add(time.Minute))
	filler := `{"type":"user","message":{"content":"x"}}` + "\n"
	f.appendTranscript(strings.Repeat(filler, 5000))

	f.checker.ScanBudget = time.Nanosecond
	result, err := f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Pending || len(result.Notices) != 0 {
		t.Fatalf("недочитанный транскрипт: ждали отложенную выдачу, получили pending=%v, %d", result.Pending, len(result.Notices))
	}

	f.checker.ScanBudget = 0
	result, err = f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if err != nil {
		t.Fatal(err)
	}
	if result.Pending || len(result.Notices) != 1 {
		t.Fatalf("дочитанный транскрипт: ждали одну выдачу, получили pending=%v, %d", result.Pending, len(result.Notices))
	}
}

func TestSchema1StateKeepsAnnouncedEdit(t *testing.T) {
	// Прежняя версия хука уже сказала «вызови заново» об этой правке
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.load("Старое.", base)
	f.writeSkill("Новое.", base.Add(time.Minute))
	raw, err := os.ReadFile(filepath.Join(f.skillDir, skillFileName))
	if err != nil {
		t.Fatal(err)
	}
	schema1 := `{"transcript":"` + f.transcript + `","offset":1,"skills":{"` + f.skillDir + `":{"name":"demo","baseline":"x","notified":"` + contentHash(raw) + `"}}}`
	if err := os.MkdirAll(f.checker.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.checker.StateDir, "sess-1.json"), []byte(schema1), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("правку уже объявила прежняя версия, а выдач %d", len(got))
	}
	f.writeSkill("Новейшее.", base.Add(2*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"-Новое.", "+Новейшее."}, nil)
}

func TestLostBaseAsksToReload(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("Раз.", base)
	f.load("Раз.", base.Add(time.Minute))
	f.check(Event{})
	if err := os.RemoveAll(newDirStore(f.checker.StateDir).dir); err != nil {
		t.Fatal(err)
	}
	f.writeSkill("Два.", base.Add(2*time.Minute))
	got := f.check(Event{})
	if len(got) != 1 || !got[0].Lost || !strings.Contains(FormatIn(got, time.Local), "вызови его заново") {
		t.Fatalf("текст в контексте потерян: ждали просьбу вызвать заново, получили %+v", got)
	}
}

func TestSkillName(t *testing.T) {
	cases := []struct {
		dir, raw, want string
	}{
		{"/h/.claude/skills/web-page", "---\nname: web-page\n---\n", "web-page"},
		{"/h/.claude/skills/dir-name", "без шапки", "dir-name"},
		{"/h/.claude/plugins/cache/official/frontend-design/ea10/skills/frontend-design", "---\nname: frontend-design\n---\n", "frontend-design:frontend-design"},
	}
	for _, c := range cases {
		if got := skillName(c.dir, []byte(c.raw)); got != c.want {
			t.Errorf("skillName(%s) = %q, ждали %q", c.dir, got, c.want)
		}
	}
}

func TestLineDiffSections(t *testing.T) {
	old := "Вступление\n\nТексты\n- правило А\n- правило Б\n\n## Git\n```bash\n# не заголовок\n```\nстрока"
	updated := "Вступление\n\nТексты\n- правило А\n\n## Git\n```bash\n# не заголовок\n```\nновая строка"
	diff, sections := lineDiff(old, updated, "f")
	if strings.Join(sections, "|") != "Тексты|Git" {
		t.Fatalf("разделы %q, ждали [Тексты Git]:\n%s", sections, diff)
	}
	for _, want := range []string{"@@ -5 +4,0 @@ Тексты\n-- правило Б\n", "@@ -11 +10 @@ Git\n-строка\n+новая строка\n"} {
		if !strings.Contains(diff, want) {
			t.Errorf("в diff нет %q:\n%s", want, diff)
		}
	}
}

func TestHeadingIndexCodeBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want []int
	}{
		"блок в блоке длиннее":    {"````\n```\n# код\n```\n# код\n````\n# Раздел", []int{6}},
		"тильды, кавычки внутри":  {"~~~\n```\n# код\n~~~\n# Раздел", []int{4}},
		"кавычки в строке текста": {"```код``` в строке\n# Раздел", []int{1}},
		"ограда в пункте списка":  {"- шаг\n  - ```\n# код\n    ```\n# Раздел", []int{4}},
		"пустой текст":            {"", nil},
	} {
		if got := headingIndex(splitLines(tc.text)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: заголовки %v, ждали %v", name, got, tc.want)
		}
	}
}

func TestChangedSections(t *testing.T) {
	old := "Шапка.\n\n## Пример\nА\n\n## Пример\nБ\n\n## Код\n```\n# не заголовок\n```\n\n## Старый\nтекст"
	updated := "Шапка, правка.\n\n## Пример\nА\n\n## Пример\nБ2\n\n## Код\n```\n# не заголовок\n```\n\n## Новый\nтекст"
	changed, removed := changedSections(old, updated)
	var titles []string
	for _, s := range changed {
		titles = append(titles, s.Title)
	}
	if strings.Join(titles, "|") != preambleTitle+"|Пример|Новый" {
		t.Errorf("изменённые разделы %q", titles)
	}
	if len(changed) == 3 && changed[1].Text != "## Пример\nБ2" {
		t.Errorf("второй «Пример» целиком: %q", changed[1].Text)
	}
	if strings.Join(removed, "|") != "Старый" {
		t.Errorf("удалённые разделы %q", removed)
	}
	if got := fence("a ```` b"); got != "`````" {
		t.Errorf("ограда для текста с ````: %q", got)
	}
}

// reinvocationLine — пометка Claude Code перед повторным вызовом скилла
func reinvocationLine(t *testing.T, at time.Time) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"type": "user", "isMeta": true, "timestamp": stamp(at),
		"message": map[string]any{"role": "user", "content": "(Re-invocation of /demo — the skill instructions were previously loaded; the arguments or dynamic output below are new.)"},
	})
}

func TestReinvocationWithArgumentsIsNotAnEdit(t *testing.T) {
	// Сессия лида 22.10 18:59: web-page вызван заново с аргументами, Claude
	// Code подставил второе слово аргументов вместо $1; файл старше вызова
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	body := "# Страница\n- цена ÷ сколько $ API подписка даёт на $1 (Ollama ×3)\n- выполнить $ARGUMENTS сразу\n- буквально \\$2 и $ARGUMENTS[5]"
	f.writeSkill(body, base)
	f.load(strings.ReplaceAll(strings.ReplaceAll(body, "$1", "старое"), "$ARGUMENTS сразу", "старое дело сразу"), base.Add(time.Minute))
	f.check(Event{})

	args := "правка страницы Сна"
	rendered := strings.NewReplacer("$1", "страницы", "$ARGUMENTS сразу", args+" сразу", "\\$2", "$2").Replace(body)
	f.appendTranscript(reinvocationLine(t, base.Add(10*time.Minute)), snapshotLine(t, f.skillDir, rendered, base.Add(10*time.Minute)))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("повторный вызов с аргументами: файл не менялся, а выдача %s", FormatIn(got, time.Local))
	}

	// Настоящая правка после вызова — diff по тексту файла, без подстановок
	f.writeSkill(body+"\n- новое правило", base.Add(20*time.Minute))
	wantDiff(t, f.check(Event{}), []string{"+- новое правило"}, []string{"страницы", "$1"})
}

func TestTruncatedReinjectIsNotAnEdit(t *testing.T) {
	// Сжатие подложило урезанную копию скилла с пометкой Claude Code
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	body := "# Шаги\n" + strings.Repeat("- правило\n", 50) + "# Итог\nготово."
	f.writeSkill(body, base)
	f.load(body, base.Add(time.Minute))
	f.check(Event{})

	f.appendTranscript(f.compactLines("", base.Add(10*time.Minute))...)
	f.appendTranscript(attachmentLine(t, base.Add(10*time.Minute), map[string]any{
		"type":   "invoked_skills",
		"skills": []map[string]string{{"name": "demo", "path": "userSettings:demo", "content": loadHeader + f.skillDir + "\n\n" + body[:100] + "\n\n" + truncatedMarker}},
	}))
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("урезанная сжатием копия — не правка файла, а выдача %s", FormatIn(got, time.Local))
	}
}

func TestEventOutputFitsClaudeCodeLimit(t *testing.T) {
	// Сессия dddc27fd 22.10 19:0x: выдача 14.6 КБ ушла в файл, агенту — превью
	root := t.TempDir()
	f := newFixture(t)
	f.root = root
	base := time.Now().Add(-time.Hour)
	var paths []string
	var lines []string
	for i := range 4 {
		path := filepath.Join(root, "proj", fmt.Sprintf("p%d", i), "CLAUDE.md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("Раздел %d\n- старое правило %d", i, i)
		f.writeFile(path, text+"\n", base)
		paths = append(paths, path)
		lines = append(lines, attachmentLine(t, base.Add(time.Minute), map[string]any{
			"type":  "instructions",
			"files": []map[string]string{{"path": path, "type": "Project", "content": text}},
		}))
	}
	f.appendTranscript(lines...)
	f.appendTranscript(f.compactLines("", base.Add(2*time.Minute))...)
	f.check(Event{})

	// Каждая правка — раздел целиком около 3.5 тыс. символов: вместе больше лимита
	for i, path := range paths {
		f.writeFile(path, fmt.Sprintf("Раздел %d\n", i)+strings.Repeat(fmt.Sprintf("- новое правило %d, длинная строка\n", i), 110), base.Add(10*time.Minute))
	}
	first := f.check(Event{})
	text := FormatIn(first, time.Local)
	if n := core.UTF16Len(text); n > outputBudget {
		t.Fatalf("выдача %d символов больше бюджета %d", n, outputBudget)
	}
	full, overflow := 0, 0
	for i := range first {
		if first[i].Overflow {
			overflow++
		} else {
			full++
		}
	}
	if len(first) != 4 || full == 0 || overflow == 0 {
		t.Fatalf("ждали 4 файла, часть целиком и часть перечнем, получили целиком %d, перечнем %d из %d", full, overflow, len(first))
	}
	if !strings.Contains(text, "не поместилась") {
		t.Errorf("в перечне нет пометки о непоместившейся правке:\n%s", text)
	}

	// Не поместившиеся приходят следующей выдачей целиком
	second := f.check(Event{})
	if len(second) == 0 {
		t.Fatal("правки, не поместившиеся в первую выдачу, пропали")
	}
	for i := range second {
		if second[i].Diff == "" && len(second[i].Full) == 0 {
			t.Errorf("вторая выдача без правки: %+v", second[i])
		}
	}
	shown := full
	for len(second) > 0 && shown < 4 {
		for i := range second {
			if !second[i].Overflow {
				shown++
			}
		}
		second = f.check(Event{})
	}
	if shown != 4 {
		t.Fatalf("целиком показано %d файлов из 4", shown)
	}
}

func TestOversizedNoticeAloneIsReloadOnce(t *testing.T) {
	// Одна правка, которая и одна больше бюджета, — просьба перечитать, база сдвигается
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("# А\nкоротко.", base)
	f.load("# А\nкоротко.", base.Add(time.Minute))
	f.check(Event{})
	// Раздел до 8 КБ, но в символах с пометками больше бюджета не выйдет;
	// поэтому бюджет проверяется на искусственно малом пределе
	defer func(old int) { outputBudget = old }(outputBudget)
	outputBudget = 500
	f.writeSkill("# А\n"+strings.Repeat("длинное правило ", 200), base.Add(5*time.Minute))
	got := f.check(Event{})
	if len(got) != 1 || got[0].Overflow || got[0].Diff != "" || len(got[0].Full) != 0 {
		t.Fatalf("ждали просьбу вызвать заново, получили %+v", got)
	}
	if got := f.check(Event{}); len(got) != 0 {
		t.Fatalf("о той же правке сказали повторно: %d", len(got))
	}
}

// Срок хука наступил — проверка не начинается и запись сессии не трогает
func TestCheck_DeadlinePassed(t *testing.T) {
	f := newFixture(t)
	f.writeFile(f.transcript, "", time.Now())
	f.checker.Deadline = time.Now().Add(-time.Millisecond)
	_, err := f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if !errors.Is(err, ErrNoTime) {
		t.Fatalf("ожидалась ErrNoTime, получено %v", err)
	}
	if entries, _ := os.ReadDir(f.checker.StateDir); len(entries) != 0 {
		t.Errorf("запись сессии создана без времени на проверку: %d файлов", len(entries))
	}
}

// Блокировку записи держит другой хук: ожидание не заходит за срок хука,
// хотя своё ожидание блокировки — секунда
func TestCheck_LockWaitBoundedByDeadline(t *testing.T) {
	f := newFixture(t)
	f.writeFile(f.transcript, "", time.Now())
	if err := os.MkdirAll(f.checker.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(filepath.Join(f.checker.StateDir, "sess-1.json"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	f.checker.Deadline = started.Add(150 * time.Millisecond)
	_, err = f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	waited := time.Since(started)
	if !errors.Is(err, core.ErrLockBusy) {
		t.Fatalf("ожидалась занятая блокировка, получено %v", err)
	}
	if waited > 600*time.Millisecond {
		t.Errorf("ждали блокировку %s при сроке 150ms", waited)
	}
}

type expiryStore struct {
	textStore
	now      *time.Time
	deadline time.Time
	puts     int
}

func (s *expiryStore) put(text string) (string, error) {
	hash, err := s.textStore.put(text)
	s.puts++
	*s.now = s.deadline
	return hash, err
}

// Просроченная проверка не сохраняет сдвинутую базу после store.put:
// следующая проверка выдаёт ту же правку, не теряя напоминание.
func TestCheck_DeadlineAfterNoticePutKeepsStateAndNotice(t *testing.T) {
	f := newFixture(t)
	base := time.Now().Add(-time.Hour)
	f.writeSkill("до", base)
	f.load("до", base.Add(time.Minute))
	f.check(Event{})
	statePath := filepath.Join(f.checker.StateDir, "sess-1.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	f.writeSkill("после", base.Add(5*time.Minute))
	now := time.Now()
	deadline := now.Add(time.Second)
	store := &expiryStore{textStore: newDirStore(f.checker.StateDir), now: &now, deadline: deadline}
	f.checker.Now = func() time.Time { return now }
	f.checker.Deadline = deadline
	f.checker.store = store
	var stages []string
	f.checker.Substage = func(stage string) { stages = append(stages, stage) }
	_, err = f.checker.Check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if !errors.Is(err, ErrNoTime) {
		t.Fatalf("ждали ErrNoTime после put, получили %v", err)
	}
	if store.puts != 1 {
		t.Fatalf("store.put вызван %d раз", store.puts)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("запись изменилась после срока: err=%v, before=%s, after=%s", err, before, after)
	}
	if stages[len(stages)-1] != "notices" {
		t.Fatalf("после истечения срока началась следующая подстадия: %v", stages)
	}
	f.checker.Now = nil
	f.checker.Deadline = time.Time{}
	f.checker.store = nil
	f.checker.Substage = nil
	got := f.check(Event{SessionID: "sess-1", TranscriptPath: f.transcript})
	if len(got) != 1 || !strings.Contains(got[0].Diff, "+после") {
		t.Fatalf("следующая проверка потеряла напоминание: %+v", got)
	}
	if got := f.check(Event{SessionID: "sess-1", TranscriptPath: f.transcript}); len(got) != 0 {
		t.Fatalf("напоминание выдано повторно: %+v", got)
	}
}

// При неполном сканировании сохраняется смещение даже после срока Check:
// три последовательных события продолжают чтение с предыдущего места.
func TestCheck_ExpiredPendingScanAdvancesOffset(t *testing.T) {
	f := newFixture(t)
	line := `{"type":"progress","payload":"` + strings.Repeat("x", 96) + `"}` + "\n"
	if err := os.WriteFile(f.transcript, []byte(strings.Repeat(line, 400_000)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.checker.ScanBudget = time.Second
	event := Event{SessionID: "sess-1", TranscriptPath: f.transcript}
	var previous int64
	for i := range 3 {
		f.checker.Deadline = time.Now().Add(30 * time.Millisecond)
		result, err := f.checker.Check(event)
		if err != nil {
			t.Fatalf("событие %d: Check: %v", i+1, err)
		}
		if !result.Pending {
			t.Fatalf("событие %d: транскрипт неожиданно дочитан", i+1)
		}
		state, err := readStateUnlocked(f.checker.StateDir, "sess-1.json")
		if err != nil {
			t.Fatalf("событие %d: read state: %v", i+1, err)
		}
		if state.Offset <= previous {
			t.Fatalf("событие %d: смещение не выросло: было %d, стало %d", i+1, previous, state.Offset)
		}
		previous = state.Offset
	}
}

// Метку не записать — чистка всё равно идёт, сбой виден вызывающему
func TestCleanupRunsWhenMarkUnwritable(t *testing.T) {
	f := newFixture(t)
	mark := filepath.Join(f.checker.StateDir, cleanupMark)
	if err := os.MkdirAll(mark, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)
	if err := os.Chtimes(mark, now.Add(-2*cleanupEvery), now.Add(-2*cleanupEvery)); err != nil {
		t.Fatal(err)
	}
	f.checker.Now = func() time.Time { return now }
	old := filepath.Join(f.checker.StateDir, "old.json")
	f.writeFile(old, "{}", now.Add(-stateTTL-time.Hour))
	started := make(chan struct{}, 1)
	f.checker.StartCleanup = func(stateDir, textsDir string, at time.Time) error {
		started <- struct{}{}
		if stateDir != f.checker.StateDir || textsDir != newDirStore(stateDir).dir || !at.Equal(now) {
			t.Errorf("аргументы запуска: %q %q %v", stateDir, textsDir, at)
		}
		return nil
	}
	errs := f.checker.prepareFresh(Event{SessionID: "s"}, &sessionState{})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("запуск чистки не состоялся")
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "cleanup mark") {
		t.Errorf("сбой метки: %v", errs)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("подставленный запуск не должен удалять файлы: %v", err)
	}
}

// Давние записи убирает первое событие суток, а не каждое: обход каталога
// стоит первому событию сессии десятки мс. Метка из будущего чистку не держит
func TestCleanupAtMostDaily(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(f.checker.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)
	f.checker.Now = func() time.Time { return now }
	stale := func(name string) string {
		path := filepath.Join(f.checker.StateDir, name)
		f.writeFile(path, "{}", now.Add(-stateTTL-time.Hour))
		return path
	}
	type cleanupCall struct {
		stateDir, textsDir string
		now                time.Time
	}
	calls := make(chan cleanupCall, 4)
	f.checker.StartCleanup = func(stateDir, textsDir string, at time.Time) error {
		calls <- cleanupCall{stateDir, textsDir, at}
		return nil
	}
	starts := 0
	checkCall := func(expected time.Time) {
		t.Helper()
		select {
		case call := <-calls:
			starts++
			if call.stateDir != f.checker.StateDir || call.textsDir != newDirStore(call.stateDir).dir || !call.now.Equal(expected) {
				t.Errorf("аргументы запуска: %q %q %v", call.stateDir, call.textsDir, call.now)
			}
		case <-time.After(time.Second):
			t.Fatal("не дождались запуска чистки")
		}
	}
	fresh := func() {
		t.Helper()
		if errs := f.checker.prepareFresh(Event{SessionID: "s"}, &sessionState{}); len(errs) != 0 {
			t.Fatalf("сбои чистки: %v", errs)
		}
	}
	gone := func(path string) bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}

	first := stale("first.json")
	textsDir := newDirStore(f.checker.StateDir).dir
	if err := os.MkdirAll(textsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleText := func(name string) string {
		path := filepath.Join(textsDir, name)
		f.writeFile(path, "текст", now.Add(-stateTTL-time.Hour))
		return path
	}
	text := staleText("first.txt")
	fresh()
	checkCall(now)
	if gone(first) || gone(text) || starts != 1 {
		t.Error("первый запуск чистки не передан")
	}
	text = staleText("second.txt")

	second := stale("second.json")
	now = now.Add(cleanupEvery - time.Minute)
	f.writeFile(second, "{}", now.Add(-stateTTL-time.Hour))
	fresh()
	f.writeFile(text, "текст", now.Add(-stateTTL-time.Hour))
	fresh()
	if gone(second) || gone(text) || starts != 1 {
		t.Error("повторный запуск раньше суток")
	}

	now = now.Add(2 * time.Minute)
	fresh()
	checkCall(now)
	if gone(second) || gone(text) || starts != 2 {
		t.Error("через сутки чистка не запущена")
	}

	third := stale("third.json")
	mark := filepath.Join(f.checker.StateDir, cleanupMark)
	if err := os.Chtimes(mark, now.Add(48*time.Hour), now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	fresh()
	checkCall(now)
	if gone(third) || starts != 3 {
		t.Error("метка из будущего задержала запуск чистки")
	}
	if info, err := os.Stat(mark); err != nil || !info.ModTime().Equal(now) {
		t.Errorf("метка не поправлена: %v %v", info, err)
	}
}

func TestCheckStartsCleanupWithoutWalkingDirectories(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)
	f.checker.Now = func() time.Time { return now }
	if err := os.MkdirAll(f.checker.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	textsDir := newDirStore(f.checker.StateDir).dir
	if err := os.MkdirAll(textsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleState := filepath.Join(f.checker.StateDir, "stale.json")
	staleText := filepath.Join(textsDir, "stale.txt")
	f.writeFile(staleState, "{}", now.Add(-stateTTL-time.Hour))
	f.writeFile(staleText, "old text", now.Add(-stateTTL-time.Hour))
	type cleanupCall struct {
		stateDir, textsDir string
		now                time.Time
	}
	var calls []cleanupCall
	f.checker.StartCleanup = func(stateDir, textsDir string, at time.Time) error {
		calls = append(calls, cleanupCall{stateDir, textsDir, at})
		return nil
	}
	if _, err := f.checker.Check(Event{SessionID: "new-session", TranscriptPath: f.transcript}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(calls) != 1 || calls[0].stateDir != f.checker.StateDir || calls[0].textsDir != textsDir || !calls[0].now.Equal(now) {
		t.Fatalf("аргументы запуска: %#v", calls)
	}
	for _, path := range []string{staleState, staleText} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("устаревший файл удалён в пути Check: %s: %v", path, err)
		}
	}
}

// Писатель погиб до переименования: временный файл не читается как текст и уходит
// с общей уборкой, свежий остаётся
func TestCleanupRemovesAbandonedTextTemp(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	store := newDirStore(f.checker.StateDir)
	if _, err := store.put("другой текст"); err != nil {
		t.Fatal(err)
	}
	hash := textHash("текст")
	abandoned, fresh := filepath.Join(store.dir, "."+hash+".tmp-1"), filepath.Join(store.dir, "."+hash+".tmp-2")
	f.writeFile(abandoned, "тек", now.Add(-stateTTL-time.Hour))
	f.writeFile(fresh, "тек", now)
	if got, err := store.get(hash); !errors.Is(err, errTextLost) {
		t.Errorf("текст прочитан из временного файла: %q, %v", got, err)
	}
	if err := CleanupStale(f.checker.StateDir, store.dir, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("брошенный временный файл остался: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("свежий временный файл удалён: %v", err)
	}
}

func TestCleanupStartsOnceForTwoFreshChecks(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)
	f.checker.Now = func() time.Time { return now }
	calls := 0
	f.checker.StartCleanup = func(string, string, time.Time) error {
		calls++
		return nil
	}
	for _, session := range []string{"session-a", "session-b"} {
		if _, err := f.checker.Check(Event{SessionID: session, TranscriptPath: f.transcript}); err != nil {
			t.Fatalf("Check %s: %v", session, err)
		}
	}
	if calls != 1 {
		t.Fatalf("запусков чистки: %d, want 1", calls)
	}
}

func TestCleanupStaleRemovesOldFilesAndKeepsFresh(t *testing.T) {
	root := t.TempDir()
	stateDir, textsDir := filepath.Join(root, "state"), filepath.Join(root, "texts")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(textsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)
	for _, item := range []struct {
		dir, name string
		at        time.Time
	}{
		{stateDir, "old.json", now.Add(-stateTTL - time.Second)},
		{stateDir, "fresh.json", now.Add(-stateTTL + time.Second)},
		{textsDir, "old.txt", now.Add(-stateTTL - time.Second)},
		{textsDir, "fresh.txt", now.Add(-stateTTL + time.Second)},
	} {
		path := filepath.Join(item.dir, item.name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, item.at, item.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := CleanupStale(stateDir, textsDir, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(stateDir, "old.json"), filepath.Join(textsDir, "old.txt")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("устаревший файл остался %s: %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(stateDir, "fresh.json"), filepath.Join(textsDir, "fresh.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("свежий файл удалён %s: %v", path, err)
		}
	}
}

// SkillCalled читает запись главного агента: вызов скилла виден после
// события хука, сжатие его не отменяет, вызов субагента не в счёт
func TestSkillCalledFromRecord(t *testing.T) {
	f := newFixture(t)
	dir := f.checker.StateDir
	base := time.Now().Add(-time.Hour)

	// Записи нет — ErrNoState, файл не создаётся
	if _, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"demo"}, time.Now().Add(time.Second)); !errors.Is(err, ErrNoState) {
		t.Fatalf("без записи: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sess-1.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("чтение создало запись: %v", err)
	}

	// Запись есть, скилл не вызван
	f.writeSkill("Тело.", base)
	f.appendTranscript(jsonLine(t, map[string]any{"type": "user", "timestamp": stamp(base), "message": map[string]any{"role": "user", "content": "письмо сессии"}}))
	f.check(Event{})
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"demo"}, time.Now().Add(time.Second)); err != nil || called {
		t.Fatalf("до вызова: called %t, %v", called, err)
	}

	// Субагент вызвал скилл в своём транскрипте — не вызов главного агента
	agentTranscript := strings.TrimSuffix(f.transcript, ".jsonl") + "/subagents/agent-a1.jsonl"
	if err := os.MkdirAll(filepath.Dir(agentTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentTranscript, []byte(snapshotLine(t, f.skillDir, "Тело.", base.Add(time.Minute))), 0o600); err != nil {
		t.Fatal(err)
	}
	f.check(Event{AgentID: "a1", AgentType: "general-purpose"})
	if data, err := os.ReadFile(filepath.Join(dir, "sess-1.a1.json")); err != nil || !strings.Contains(string(data), `"name":"demo"`) {
		t.Fatalf("в записи субагента нет вызова: %s, %v", data, err)
	}
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"demo"}, time.Now().Add(time.Second)); err != nil || called {
		t.Fatalf("вызов субагента засчитан: called %t, %v", called, err)
	}

	// Вызов главным агентом, затем сжатие
	f.load("Тело.", base.Add(2*time.Minute))
	f.check(Event{})
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"demo"}, time.Now().Add(time.Second)); err != nil || !called {
		t.Fatalf("после вызова: called %t, %v", called, err)
	}
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"other"}, time.Now().Add(time.Second)); err != nil || called {
		t.Fatalf("другой скилл: called %t, %v", called, err)
	}
	// Любой из списка засчитывается
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"other", "demo"}, time.Now().Add(time.Second)); err != nil || !called {
		t.Fatalf("скилл вторым в списке: called %t, %v", called, err)
	}
	f.appendTranscript(f.compactLines("", base.Add(3*time.Minute))...)
	f.check(Event{})
	if called, err := SkillCalledContext(context.Background(), dir, "sess-1", []string{"demo"}, time.Now().Add(time.Second)); err != nil || !called {
		t.Fatalf("после сжатия: called %t, %v", called, err)
	}
}

func TestSkillCalledBadRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.json")
	for name, body := range map[string]string{
		"empty":    "",
		"broken":   `{"schema":2,"files":`,
		"schema 1": `{"schema":1,"skills":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			called, err := SkillCalledContext(context.Background(), dir, "s1", []string{"demo"}, time.Now().Add(time.Second))
			if err == nil || called {
				t.Fatalf("called %t, ошибка %v", called, err)
			}
			if got := errors.Is(err, ErrNoState); got != (name == "empty") {
				t.Errorf("ErrNoState = %t: %v", got, err)
			}
		})
	}
	if _, err := SkillCalledContext(context.Background(), dir, "../s1", []string{"demo"}, time.Now()); err == nil {
		t.Error("имя сессии с путём принято")
	}
}

// Запись держит хук skill-reload: чтение ждёт блокировку не дольше срока
func TestSkillCalledLockBounded(t *testing.T) {
	dir := t.TempDir()
	holder, err := os.OpenFile(filepath.Join(dir, "s1.json"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = SkillCalledContext(context.Background(), dir, "s1", []string{"demo"}, started.Add(150*time.Millisecond))
	if !errors.Is(err, core.ErrLockBusy) {
		t.Fatalf("ожидалась занятая блокировка, получено %v", err)
	}
	if waited := time.Since(started); waited > 600*time.Millisecond {
		t.Errorf("ждали блокировку %s при сроке 150ms", waited)
	}
}

// Короткая запись поверх длинной не укорачивает файл (без Truncate: на btrfs
// он стоял секунды) и читается без хвоста прежней
func TestSaveShorterStateKeepsSizeAndReads(t *testing.T) {
	dir := t.TempDir()
	long, err := openState(context.Background(), dir, "s.json", time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	long.State.Transcript = strings.Repeat("x", 500)
	long.State.Offset = 123456789
	if err := long.save(); err != nil {
		t.Fatal(err)
	}
	long.close()
	before, err := os.Stat(filepath.Join(dir, "s.json"))
	if err != nil {
		t.Fatal(err)
	}

	short, err := openState(context.Background(), dir, "s.json", time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	short.State.Transcript = "t"
	short.State.Offset = 7
	if err := short.save(); err != nil {
		t.Fatal(err)
	}
	short.close()
	after, err := os.Stat(filepath.Join(dir, "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("размер записи %d, ждали прежний %d", after.Size(), before.Size())
	}

	again, err := openState(context.Background(), dir, "s.json", time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if again.Recovered != nil || again.Fresh {
		t.Fatalf("запись не прочитана: fresh=%v recovered=%v", again.Fresh, again.Recovered)
	}
	if again.State.Transcript != "t" || again.State.Offset != 7 {
		t.Fatalf("прочитано %q/%d, ждали t/7", again.State.Transcript, again.State.Offset)
	}
	again.close()
	if called, err := SkillCalledContext(context.Background(), dir, "s", []string{"x"}, time.Now().Add(time.Second)); err != nil || called {
		t.Fatalf("SkillCalled по добитой записи: %v, %v", called, err)
	}
}
