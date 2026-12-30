package unsentcheck

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Просьба, с которой письмо повторяет прежнее сообщение, и письмо из шести частей
const (
	oldRequest = "какого цвета занавес заказывать для спектакля: тёмно-синий бархат или бордовый лён, который висит в актовом зале соседней школы?"
	oldMessage = "Сценарий второго акта дописан, роли раздали. Декорации красим в субботу после обеда, ключ от мастерской у вахтёра. Осталось решить, " +
		oldRequest + " Заодно посчитай стулья для родителей: в прошлый раз последний ряд стоял у стены."
	bigLetter = "`Здравствуй! Репетиции идут по плану, до генеральной осталось две.`\n\n" +
		"`До пятницы нужно закрыть пять мелочей:`\n" +
		"`- договориться с электриком о прожекторе над левой кулисой`\n" +
		"https://example.com/task/1\n" +
		"`- купить грим и булавки, прошлогодние закончились`\n" +
		"`- решить, " + oldRequest + "`\n" +
		"`- выяснить у вахтёра, до какого часа открыт чёрный ход`"
	// alien — чужой короткий текст, где почти половина слов из письма
	alien = "`до пятницы купить новые лампы и договориться с электриком о замене проводки в гараже`"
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
	paragraph := "До пятницы нужно закрыть пять мелочей: договориться с электриком о прожекторе над левой кулисой"
	fixed := strings.Replace(bigLetter, "До пятницы", "До четверга", 1)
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
		{"ушло всё письмо до показа", SentMessage{Chat: "Аня", Date: before, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked}, "Репетиции идут по плану"},
		{"ушло всё письмо", SentMessage{Chat: "Аня", Date: after, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked, marked}, "Репетиции идут по плану"},
		{"ушёл один абзац", SentMessage{Chat: "Аня", Date: after, Text: paragraph}, []string{marked, marked}, "нужно закрыть пять мелочей"},
		{"ушёл абзац с правкой", SentMessage{Chat: "Аня", Date: after, Text: strings.Replace(paragraph, "До пятницы", "К пятнице", 1)}, []string{marked, marked}, "нужно закрыть пять мелочей"},
		{"ушла первая версия, показана исправленная", SentMessage{Chat: "Аня", Date: after, Text: strings.NewReplacer("`", "").Replace(bigLetter)}, []string{marked, strings.Replace(marked, bigLetter, fixed, 1)}, "нужно закрыть пять мелочей"},
		{"ушёл абзац первой версии, показана исправленная", SentMessage{Chat: "Аня", Date: after, Text: paragraph}, []string{marked, strings.Replace(marked, bigLetter, fixed, 1)}, "нужно закрыть пять мелочей"},
		{"между показами был чужой текст", SentMessage{Chat: "Аня", Date: after, Text: paragraph}, []string{marked, alien, marked}, "нужно закрыть пять мелочей"},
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

// Испорченная память: сбой в Failure, возвращает только совпавшее целиком, а
// следующий показ пишется в новую
func TestRunBrokenLetters(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for sent, want := range map[string]bool{strings.ReplaceAll(bigLetter, "`", ""): true, oldRequest: false} {
		path := filepath.Join(t.TempDir(), "l.json")
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		event := Event{TranscriptPath: writeTranscript(t), LastMessage: "ТЕКСТ ПРОВЕРЕН: Аня\n\n" + bigLetter, Letters: path, Now: now, Location: time.UTC, LoadSent: func() ([]SentMessage, error) {
			return []SentMessage{{Chat: "Аня", Date: now.Add(-time.Hour), Text: sent}}, nil
		}}
		if got := Run(event); got.Block != want || got.Failure == nil {
			t.Errorf("Run = %+v, ждали остановку %v и сбой памяти", got, want)
		}
		if got := Run(event); got.Block != want || got.Failure != nil {
			t.Errorf("второй показ: %+v, ждали остановку %v без сбоя", got, want)
		}
		event.Letters = ""
		if got := Run(event); got.Block != want || got.Failure != nil {
			t.Errorf("без памяти: %+v, ждали остановку %v", got, want)
		}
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

// Два похожих письма одного ответа — разные: в памяти остаются оба
func TestRememberLettersOfOneAnswer(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	other := strings.Replace(draftText, "к вечеру", "до утра", 1)
	for name, before := range map[string][]Text{"первый показ": nil, "письмо уже показано": {{Text: draftText}}} {
		path := filepath.Join(t.TempDir(), "l.json")
		for _, drafts := range [][]Text{before, {{Text: draftText}, {Text: other}}} {
			if err := rememberLetters(path, drafts, now); err != nil {
				t.Fatal(err)
			}
		}
		if letters, err := readLetters(path, now); err != nil || len(letters) != 2 {
			t.Errorf("%s: писем %d, ждали 2 (%v)", name, len(letters), err)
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
		"короткие абзацы письма":       {"`Привет! Всё готово.`\n`- купи грим и булавки на всех`\n`- закажи занавес до пятницы`", []Text{{Text: "Привет! Всё готово.\n- купи грим и булавки на всех\n- закажи занавес до пятницы"}}},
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
		{"Да. Берём бордовый лён, как у\nних в школе", "берём бордовый лён, как у них. Ок", "Берём бордовый лён, как у них"},
		{"Всё https://example.com/a готово", "все готово", "Всё готово"},
		{"один", "два", ""},
		{strings.Repeat("слово ", 60), strings.Repeat("слово ", 60), string([]rune(strings.Repeat("слово ", 60))[:phraseLimit]) + "…"},
	} {
		if got := commonPhrase(tc.draft, tc.sent); got != tc.want {
			t.Errorf("commonPhrase(%.40q) = %q, ждали %q", tc.draft, got, tc.want)
		}
	}
}

// Сообщение, о котором агент ответил при проверке текста до показа, показанный текст не
// возвращает; ушедшее после неё — возвращает
func TestRunPassedLetter(t *testing.T) {
	passed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	answer := "ТЕКСТ ПРОВЕРЕН: Аня\n\n" + bigLetter + "\n\nПроверил: a1234567890abcdef"
	shown := answer + "\n\n`/srv/Документы/смета.pdf`"
	hook := claimcheck.Hook{StateDir: t.TempDir()}
	found, err := claimcheck.ReadyDraft(answer)
	if err != nil {
		t.Fatal(err)
	}
	if err := hook.PassTexts("s1", found, passed); err != nil {
		t.Fatal(err)
	}
	memory, err := claimcheck.ReadPassed(hook.StateDir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	for sentAt, want := range map[time.Duration]bool{-time.Hour: false, time.Hour: true} {
		event := Event{TranscriptPath: writeTranscript(t), LastMessage: shown, Passed: memory, Now: passed.Add(2 * time.Hour), Location: time.UTC,
			LoadSent: func() ([]SentMessage, error) {
				return []SentMessage{{Chat: "Аня", Date: passed.Add(sentAt), Text: strings.ReplaceAll(bigLetter, "`", "")}}, nil
			}}
		if got := Run(event); got.Block != want || got.Failure != nil {
			t.Errorf("отправлено через %v после проверки: %+v", sentAt, got)
		}
	}
}

// До показа похожим называется каждое письмо, но показанным не запоминается
func TestSentBefore(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "l.json")
	message := func(to, text string) SentMessage {
		return SentMessage{Chat: to, Date: now.Add(-time.Hour), Text: strings.ReplaceAll(text, "`", "")}
	}
	event := Event{LastMessage: "ТЕКСТ ПРОВЕРЕН: Аня\n\n" + bigLetter + "\n\nПроверил: a1234567890abcdef\n\nТЕКСТ ПРОВЕРЕН: Олег\n\n`" + oldMessage + "`\n\nПроверил: a1234567890abcdef",
		Letters: path, Now: now, Location: time.UTC, LoadSent: func() ([]SentMessage, error) {
			return []SentMessage{message("Аня", bigLetter), message("Олег", oldMessage)}, nil
		}}
	reasons, err := SentBefore(event)
	if err != nil || len(reasons) != 2 || !strings.Contains(reasons[0], "«Аня»") || !strings.Contains(reasons[1], "«Олег»") || !strings.Contains(reasons[1], "подтверди") {
		t.Fatalf("%q %v", reasons, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("непоказанное письмо запомнено: %v", err)
	}
	event.LoadSent = func() ([]SentMessage, error) { return []SentMessage{message("Олег", oldMessage)}, nil }
	if reasons, err := SentBefore(event); err != nil || len(reasons) != 1 || !strings.Contains(reasons[0], "«Олег»") {
		t.Fatalf("отправлено одно второе: %q %v", reasons, err)
	}
}

// Уже отправленный код под чужим «Проверил» тоже сверяется, даже не похожий на фразу
func TestRunLatinCodeBelowReview(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for name, latin := range map[string]string{
		"letter":  "Dear Anna, the curtains arrive on Thursday, the electrician comes at noon and the rehearsal starts right after that.",
		"details": "Hall: B-12, row: 4, seats: 15-18, ticket: SPR-2026-0412, gate: 3, code: 77-41-09, desk: +000 00 000000, entry: 18:30",
	} {
		t.Run(name, func(t *testing.T) {
			got := Run(Event{TranscriptPath: writeTranscript(t), Now: now, Location: time.UTC,
				LastMessage: "ТЕКСТ ПРОВЕРЕН: Аня\n\n" + bigLetter + "\n\nПроверил: a1234567890abcdef\n\n`" + latin + "`",
				LoadSent: func() ([]SentMessage, error) {
					return []SentMessage{{Chat: "Аня", Date: now.Add(-time.Hour), Text: latin}}, nil
				}})
			if !got.Block || got.Failure != nil {
				t.Fatalf("%+v", got)
			}
		})
	}
}
