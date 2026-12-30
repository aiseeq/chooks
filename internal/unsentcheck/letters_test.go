package unsentcheck

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Просьба, с которой письмо повторяет прежнее сообщение, и письмо из шести частей
const (
	oldRequest = "выбрать краску для забора, без неё бригада не выедет: берём 5 банок зелёной, как у соседей на Садовой и Луговой?"
	oldMessage = "По даче: чертёж посмотрел, начали копать. Одно меняем против прошлого раза: столбы ставим на бетон, а не на щебень, иначе весной поведёт. От тебя нужно: " +
		oldRequest + " И ещё пришли, пожалуйста, список растений, которые переживут пересадку, мы сверим его с тем, что есть в питомнике."
	bigLetter = "`Привет! По даче всё готово с нашей стороны, на сушке 2 доски.`\n\n" +
		"`Чтобы начать стройку в среду, нужно 4 вещи:`\n" +
		"`- проверить на участке глубину ямы и уровень воды в ней`\n" +
		"https://example.com/task/1\n" +
		"`- заправить бензопилу у сторожа, сейчас там пусто`\n" +
		"`- " + oldRequest + "`\n" +
		"`- узнать у сторожа, пускают ли они машины тяжелее 5 тонн без пропуска`"
)

// showLetters — ответы по порядку в одной памяти; итог — сверка последнего
func showLetters(t *testing.T, sent []SentMessage, start time.Time, answers ...string) Result {
	t.Helper()
	memory := filepath.Join(t.TempDir(), "state", "letters.json")
	var got Result
	for i, answer := range answers {
		now := start.Add(time.Duration(i) * time.Hour)
		load := func() ([]SentMessage, error) {
			return slices.DeleteFunc(slices.Clone(sent), func(s SentMessage) bool { return s.Date.After(now) }), nil
		}
		var err error
		if got, err = runErr(Event{TranscriptPath: writeTranscript(t), LastMessage: answer, LoadSent: load, Letters: memory, Now: now, Location: time.UTC}); err != nil {
			t.Fatal(err)
		}
	}
	return got
}

func TestRunComparesWholeLetter(t *testing.T) {
	start := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	marked := "ТЕКСТ ПРОВЕРЕН: Аня\n\n" + bigLetter + "\n\nПроверил: a1234567890abcdef"
	before, after := start.Add(-6*24*time.Hour), start.Add(30*time.Minute)
	paragraph := "Чтобы начать стройку в среду, нужно 4 вещи: проверить на участке глубину ямы и уровень воды"
	fixed := strings.Replace(bigLetter, "в среду", "в четверг", 1)
	for _, tc := range []struct {
		name    string
		sent    SentMessage
		answers []string
		phrase  string // пусто — ответ не возвращается
	}{
		{"просьба из длинного прежнего сообщения", SentMessage{Chat: "Аня", Date: before, Text: oldMessage}, []string{marked}, ""},
		{"просьба ушла раньше отдельным сообщением", SentMessage{Chat: "Аня", Date: before, Text: oldRequest}, []string{marked}, ""},
		{"та же просьба, письмо показано снова", SentMessage{Chat: "Аня", Date: before, Text: oldRequest}, []string{marked, marked}, ""},
		{"просьба была своим черновиком", SentMessage{Chat: "Аня", Date: start.Add(10 * time.Minute), Text: oldRequest}, []string{"`" + oldRequest + "`", marked}, ""},
		{"та же просьба без пометки", SentMessage{Chat: "Аня", Date: before, Text: oldRequest}, []string{"Черновик:\n" + bigLetter}, ""},
		{"ушло всё письмо до показа", SentMessage{Chat: "Аня", Date: before, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked}, "По даче всё готово"},
		{"ушло всё письмо", SentMessage{Chat: "Аня", Date: after, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked, marked}, "По даче всё готово"},
		{"ушёл один абзац", SentMessage{Chat: "Аня", Date: after, Text: paragraph}, []string{marked, marked}, "нужно 4 вещи"},
		{"ушёл абзац с правкой", SentMessage{Chat: "Аня", Date: after, Text: strings.Replace(paragraph, "Чтобы начать", "Чтобы открыть", 1)}, []string{marked, marked}, "нужно 4 вещи"},
		{"ушла первая версия, показана исправленная", SentMessage{Chat: "Аня", Date: after, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked, strings.Replace(marked, bigLetter, fixed, 1)}, "нужно 4 вещи"},
	} {
		got := showLetters(t, []SentMessage{tc.sent}, start, tc.answers...)
		if got.Block != (tc.phrase != "") || !strings.Contains(got.Reason, tc.phrase) {
			t.Errorf("%s: остановка %v, ждали фразу %q; причина: %s", tc.name, got.Block, tc.phrase, got.Reason)
		}
	}
}

// Повторный Stop не сверяет, но показ запоминает: письмо после возврата новое
func TestRunRemembersLetterOnRepeatedStop(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	event := Event{TranscriptPath: writeTranscript(t), LastMessage: bigLetter, StopHookActive: true, Letters: filepath.Join(t.TempDir(), "l.json"), Now: now, Location: time.UTC,
		LoadSent: func() ([]SentMessage, error) {
			return []SentMessage{{Chat: "Аня", Date: now.Add(time.Minute), Text: oldRequest}}, nil
		}}
	if got := Run(event); got.Block || got.Failure != nil {
		t.Fatalf("повторный Stop: %+v", got)
	}
	event.StopHookActive, event.Now = false, now.Add(time.Hour)
	if got := Run(event); !got.Block {
		t.Fatalf("часть письма ушла после показа на повторном Stop: %+v", got)
	}
}

// Испорченная память не держит ход: сбой в Failure, сверка идёт
func TestRunBrokenLetters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	load := func() ([]SentMessage, error) {
		return []SentMessage{{Chat: "Аня", Date: now.Add(-time.Hour), Text: draftText}}, nil
	}
	got := Run(Event{TranscriptPath: writeTranscript(t), LastMessage: "```\n" + draftText + "\n```", LoadSent: load, Letters: path, Now: now, Location: time.UTC})
	if !got.Block || got.Failure == nil {
		t.Fatalf("Run = %+v, ждали остановку и сбой памяти", got)
	}
}

func TestRememberLetters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.json")
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	show := func(at time.Time, to, text string) time.Time {
		t.Helper()
		drafts := []Text{{To: to, Text: text}}
		if err := rememberLetters(path, drafts, at); err != nil {
			t.Fatal(err)
		}
		return drafts[0].First
	}
	day := 24 * time.Hour
	for _, tc := range []struct {
		name     string
		after    time.Duration
		to, text string
		want     time.Duration
	}{
		{"первый показ", 0, "Олег Смирнов", draftText, 0},
		{"новая версия", day, "Олег Смирнов", strings.Replace(draftText, "к вечеру", "до утра", 1), 0},
		{"остаток письма", 2 * day, "Олег Смирнов", "Если не обновится, напишу в поддержку банка.", 0},
		{"то же другому человеку", 3 * day, "Мария Петрова", draftText, 3 * day},
		{"другое письмо", 4 * day, "Олег Смирнов", oldMessage, 4 * day},
		{"забыто после срока", 3*day + lettersKeep + time.Hour, "Мария Петрова", draftText, 3*day + lettersKeep + time.Hour},
	} {
		if got := show(start.Add(tc.after), tc.to, tc.text); !got.Equal(start.Add(tc.want)) {
			t.Errorf("%s: первый показ %v, ждали %v", tc.name, got, start.Add(tc.want))
		}
	}
}

func TestDraftsWholeLetter(t *testing.T) {
	a, b := strings.Repeat("раз ", 20), strings.Repeat("два ", 20)
	for name, tc := range map[string]struct {
		answer string
		want   []Text
	}{
		"абзацы подряд — одно письмо":  {"`" + a + "`\n\n`" + b + "`", []Text{{Text: a + "\n" + b}}},
		"текст между — два письма":     {"`" + a + "`\nИ Оле:\n`" + b + "`", []Text{{Text: a}, {Text: b}}},
		"короткие абзацы письма":       {"`Привет! Всё готово.`\n`- проверь глубину ямы и уровень`\n`- заправь бензопилу у сторожа`", []Text{{Text: "Привет! Всё готово.\n- проверь глубину ямы и уровень\n- заправь бензопилу у сторожа"}}},
		"короткая команда — не письмо": {"`go test ./...`", nil},
	} {
		if got := Drafts(tc.answer); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, ждали %q", name, got, tc.want)
		}
	}
	marked := Drafts("ТЕКСТ ПРОВЕРЕН: Олег Смирнов\n\n`" + a + "`\n\n`" + b + "`\n\nПроверил: a1234567890abcdef")
	if len(marked) != 1 || marked[0].To != "Олег Смирнов" || !strings.Contains(marked[0].Text, "раз") || !strings.Contains(marked[0].Text, "два") {
		t.Errorf("письмо под пометкой = %q, ждали одно с обоими абзацами", marked)
	}
}

func TestCommonPhrase(t *testing.T) {
	for _, tc := range []struct{ draft, sent, want string }{
		{"Да. Берём 5 банок зелёной, как у\nних на Садовой", "берём 5 банок зелёной, как у них. Ок", "Берём 5 банок зелёной, как у них"},
		{"Всё https://example.com/a готово", "все готово", "Всё готово"},
		{"один", "два", ""},
		{strings.Repeat("слово ", 60), strings.Repeat("слово ", 60), string([]rune(strings.Repeat("слово ", 60))[:phraseLimit]) + "…"},
	} {
		if got := commonPhrase(tc.draft, tc.sent); got != tc.want {
			t.Errorf("commonPhrase(%.40q) = %q, ждали %q", tc.draft, got, tc.want)
		}
	}
}
