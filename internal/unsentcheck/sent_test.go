package unsentcheck

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const draftText = "Привет! Посмотрел логи за вчера: платёж завис на стороне банка, повторная отправка ушла в 10:05, статус обновится к вечеру. Если не обновится, напишу в поддержку банка. Последовательность авторизационных транзакций перепроверена полностью вчерашним вечером."

func TestDrafts(t *testing.T) {
	short := "`graft test ./internal/...`"
	answer := "Черновик Ане:\n```\n" + draftText + "\n```\nКороткий " + short + " и в строке `" + strings.Repeat("слово ", 12) + "`."
	got := textsOf(Drafts(answer))
	if len(got) != 2 {
		t.Fatalf("Drafts = %d черновиков %q, ждали 2: блок и бэктики от 60 знаков", len(got), got)
	}
	if strings.TrimSpace(got[0]) != draftText {
		t.Errorf("блок = %q", got[0])
	}
	if !strings.HasPrefix(got[1], "слово слово") {
		t.Errorf("текст в бэктиках = %q", got[1])
	}
}

func TestDraftsInlineInsideBlockOnce(t *testing.T) {
	inline := "`" + strings.Repeat("внутри ", 12) + "`"
	got := textsOf(Drafts("```\n" + inline + "\n```"))
	if len(got) != 1 {
		t.Fatalf("Drafts = %q, ждали один блок без повтора бэктиков внутри", got)
	}
}

func TestDraftsCodeBlocks(t *testing.T) {
	inline := strings.Repeat("слово ", 12)
	for name, tc := range map[string]struct {
		answer string
		want   []string
	}{
		"блок в блоке длиннее":    {"````\nодин\n```\nдва\n```\nтри\n````\nДальше.", []string{"один\n```\nдва\n```\nтри"}},
		"тильды, кавычки внутри":  {"~~~\nодин\n```\nдва\n~~~\nДальше.", []string{"один\n```\nдва"}},
		"кавычки в строке текста": {"```код``` в строке\n`" + inline + "`\nдальше ```", []string{inline}},
		"ограда в пункте списка":  {"- шаг\n  - ```text\n    один\n    ```\n`" + inline + "`", []string{"    один", inline}},
		"слова после ограды":      {"``` text title=x\nодин\n```", []string{"один"}},
		"незакрытый блок":         {"Ане:\n```\nодин\nдва", []string{"один\nдва"}},
	} {
		if got := textsOf(Drafts(tc.answer)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: черновики %q, ждали %q", name, got, tc.want)
		}
	}
}

func textsOf(drafts []Text) []string {
	var texts []string
	for _, d := range drafts {
		texts = append(texts, d.Text)
	}
	return texts
}

func TestMatchSent(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	since := now.Add(-SentWindow)
	at := now.Add(-time.Hour)
	other := SentMessage{Chat: "Офис", Date: at, Text: "Завтра созвон переносится на 15:00, повестка та же, ссылку пришлю за полчаса до начала встречи."}
	cases := []struct {
		name  string
		sent  SentMessage
		match bool
	}{
		{"дословно", SentMessage{Chat: "Аня", Date: at, Text: draftText}, true},
		{"с правкой слова", SentMessage{Chat: "Аня", Date: at, Text: strings.Replace(draftText, "к вечеру", "до вечера", 1)}, true},
		{"первая фраза черновика", SentMessage{Chat: "Аня", Date: at, Text: "Привет! Посмотрел логи за вчера: платёж завис на стороне банка, повторная отправка ушла в 10:05."}, true},
		{"первая фраза без ё", SentMessage{Chat: "Аня", Date: at, Text: "Привет! Посмотрел логи за вчера: платеж завис на стороне банка, повторная отправка ушла в 10:05."}, true},
		{"другой текст", other, false},
		{"меньше 4 общих фраз", SentMessage{Chat: "Аня", Date: at, Text: "Последовательность авторизационных транзакций перепроверена полностью вчерашним вечером."}, false},
		{"общая короткая фраза", SentMessage{Chat: "Аня", Date: at, Text: "Привет! Посмотрел логи за вчера: всё чисто, ничего не падало, можно выкатывать сегодня после обеда."}, false},
		{"до окна", SentMessage{Chat: "Аня", Date: since.Add(-time.Minute), Text: draftText}, false},
		{"короче 60 знаков", SentMessage{Chat: "Аня", Date: at, Text: "платёж завис на стороне банка, повторная отправка ушла"}, false},
	}
	for _, c := range cases {
		m, ok := MatchSent([]Text{{Text: draftText}}, []SentMessage{other, c.sent}, since, SentThreshold)
		if ok != c.match {
			t.Errorf("%s: совпадение %v (доля %.2f), ждали %v", c.name, ok, m.Share, c.match)
		}
		if ok && m.Sent.Chat != "Аня" {
			t.Errorf("%s: чат %q", c.name, m.Sent.Chat)
		}
	}
}

func TestMatchSentBest(t *testing.T) {
	at := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	edited := SentMessage{Chat: "Правка", Date: at, Text: strings.Replace(draftText, "к вечеру", "до вечера", 1)}
	exact := SentMessage{Chat: "Дословно", Date: at, Text: draftText}
	m, ok := MatchSent([]Text{{Text: draftText}}, []SentMessage{exact, edited}, at.Add(-time.Hour), SentThreshold)
	if !ok || m.Sent.Chat != "Дословно" || m.Share != 1 {
		t.Fatalf("MatchSent = %+v %v, ждали дословное с долей 1", m, ok)
	}
}

func TestParseSent(t *testing.T) {
	data := []byte(`{"since":"2026-12-07T12:00:00+01:00","messages":[{"chat":"Аня","chatId":7,"message":{"id":1,"date":"2026-12-08T10:05:00+01:00","from":"Я","text":"текст"}}],"failed":[]}`)
	got, err := ParseSent(data)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 8, 9, 5, 0, 0, time.UTC)
	if len(got) != 1 || got[0].Chat != "Аня" || got[0].Text != "текст" || !got[0].Date.Equal(want) {
		t.Fatalf("ParseSent = %+v", got)
	}
	if _, err := ParseSent([]byte("reddy: нет сети")); err == nil {
		t.Fatal("ParseSent принял не JSON")
	}
}

func TestSentReason(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	r := sentReason(DraftMatch{Sent: SentMessage{Chat: "Аня", Date: time.Date(2026, 12, 8, 9, 5, 0, 0, time.UTC)}, Share: 0.86}, loc)
	for _, want := range []string{"«Аня»", "08.12 10:05", "86%", "его часть", "reddy sent"} {
		if !strings.Contains(r, want) {
			t.Errorf("причина без %q: %s", want, r)
		}
	}
}

func TestChatCallSent(t *testing.T) {
	for _, tc := range []struct {
		command  string
		sentOnly bool
		want     bool
	}{
		{"reddy sent --since 1d --json", false, true},
		{"reddy sent --since 1d --json", true, true},
		{"reddy sent --offline --json", true, false},
		{"reddy history 11111111 --since review", false, true},
		{"reddy history 11111111 --since review", true, false},
	} {
		if got := chatCall(tc.command, tc.sentOnly); got != tc.want {
			t.Errorf("chatCall(%q, sentOnly=%v) = %v, ждали %v", tc.command, tc.sentOnly, got, tc.want)
		}
	}
}

func TestRunSentMatch(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	sent := []SentMessage{{Chat: "Аня", Date: now.Add(-time.Hour), Text: draftText}}
	load := func() ([]SentMessage, error) { return sent, nil }
	draft := "Черновик Ане:\n```\n" + draftText + "\n```"
	empty := writeTranscript(t)
	for _, tc := range []struct {
		name    string
		answer  string
		load    func() ([]SentMessage, error)
		block   bool
		reasons []string
		err     bool
	}{
		{"черновик отправлен", draft, load, true, []string{"«Аня»"}, false},
		{"черновик отправлен и «не отправлен» без чата — одна остановка", "Ответ Ане ещё не отправлен.\n" + draft, load, true, []string{"«Аня»", "не отправлен («"}, false},
		{"черновик не отправлен", "Черновик:\n```\nСовсем другой текст про созвон в четверг, повестку и ссылку на встречу за полчаса.\n```", load, false, nil, false},
		{"без черновика кэш не читается", "Готово.", func() ([]SentMessage, error) { t.Fatal("LoadSent без черновика"); return nil, nil }, false, nil, false},
		{"сбой кэша не держит ход", draft, func() ([]SentMessage, error) { return nil, errors.New("reddy: нет кэша") }, false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runErr(Event{TranscriptPath: empty, LastMessage: tc.answer, LoadSent: tc.load, Now: now, Location: time.UTC})
			if (err != nil) != tc.err || got.Block != tc.block {
				t.Fatalf("Run = %+v, %v; ждали block %v, ошибку %v", got, err, tc.block, tc.err)
			}
			for _, want := range tc.reasons {
				if !strings.Contains(got.Reason, want) {
					t.Errorf("причина без %q: %s", want, got.Reason)
				}
			}
		})
	}
}

// Тексты по одному образцу двум людям: отправка одному другой не останавливает.
// Чат личный или нет, reddy sent не говорит: в сомнении текст сверяют
func TestRunSentToOtherPerson(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	empty := writeTranscript(t)
	block := func(chat, answer string) Result {
		load := func() ([]SentMessage, error) {
			return []SentMessage{{Chat: chat, Date: now.Add(-time.Hour), Text: draftText}}, nil
		}
		got, err := runErr(Event{TranscriptPath: empty, LastMessage: answer, LoadSent: load, Now: now, Location: time.UTC})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	text := "\n```\n" + draftText + "\n```\nПроверил: a1234567890abcdef\n"
	for _, tc := range []struct {
		to, chat string
		want     bool
	}{
		{"Олег Смирнов", "Maria Petrova", false},
		{"Олег Смирнов, личный чат", "Мария Петрова", false},
		{"Мария Смирнова", "Maria Petrova", false},
		{"Мария Петрова", "Maria Petrova", true},
		{"Маша Петрова (личка)", "Maria Petrova (vacation)", true},
		{"Петрова Мария", "Maria Petrova | OOO", true},
		{"Андрей Алексеевич", "Andrei Alekseevich", true},
		{"Пётр Зелёный", "Petr Zeleny", true},
		{"Олег Смирнов", "Shop <-> Pay dev chat", true},
		{"Олег Смирнов", "SHOP INTERNAL  team chat", true},
		{"Олег Смирнов", "Shop Support", true},
		{"SHOP INTERNAL, Олег Смирнов", "Maria Petrova", true},
		{"Олег", "Maria Petrova", true},
		{"Олег Смирнов", "Мария Петрова (группа)", true},
		{"Shop Support", "Мария Петрова", true},
		{"Олег Смирнов", "Maria Petrova | team", true},
		{"Иван Алексеевич", "Иван Петров", true},
		{"Иван Петров", "Ivan Alekseevich", true},
		{"Олег Алексеевич", "Иван Петров", false},
		{"Маша", "Maria Petrova", true},
	} {
		if got := block(tc.chat, "ТЕКСТ ПРОВЕРЕН: "+tc.to+text); got.Block != tc.want {
			t.Errorf("адресат %q, чат %q: остановка %v, ждали %v", tc.to, tc.chat, got.Block, tc.want)
		}
	}
	// Адресат — из ближайшей пометки над текстом, итог без текста его не даёт
	first := "ТЕКСТ ПРОВЕРЕН: Олег Смирнов\n```\nСовсем другой текст про созвон в четверг.\n```\n"
	for answer, want := range map[string]bool{
		first + "ТЕКСТ ПРОВЕРЕН: Мария Петрова" + text:      true,
		first + "ПРОВЕРЕНО БЕЗ ПРАВОК: Олег Смирнов" + text: true,
		"ЧЕРНОВИК, НА ПРОВЕРКЕ: Олег Смирнов" + text:        false,
	} {
		if got := block("Maria Petrova", answer); got.Block != want {
			t.Errorf("%q: остановка %v, ждали %v", answer, got.Block, want)
		}
	}
}

// Возврат проверенного текста называет пометку, без которой рамка жёлтая
func TestRunAsksForGreenMark(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	load := func() ([]SentMessage, error) {
		return []SentMessage{{Chat: "Аня", Date: now.Add(-time.Hour), Text: draftText}}, nil
	}
	const green = "«ПРОВЕРЕНО БЕЗ ПРАВОК: Аня» и под ней «Проверил: a1234567890abcdef»"
	for mark, want := range map[string]bool{"ТЕКСТ ПРОВЕРЕН": true, "ЧЕРНОВИК, НА ПРОВЕРКЕ": false} {
		answer := mark + ": Аня\n```\n" + draftText + "\n```\nПроверил: a1234567890abcdef"
		got, err := runErr(Event{TranscriptPath: writeTranscript(t), LastMessage: answer, LoadSent: load, Now: now, Location: time.UTC})
		if err != nil || !got.Block || strings.Contains(got.Reason, green) != want {
			t.Errorf("%s: %+v, %v", mark, got, err)
		}
	}
}
