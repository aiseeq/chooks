package claimcheck

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
)

// firstOf — судья, который называет первое по тексту утверждение из bad
func firstOf(bad ...string) *outboundJudge {
	return &outboundJudge{reply: func(answer string) string {
		final, best := "", len(answer)
		for _, claim := range bad {
			if at := strings.Index(answer, claim); at >= 0 && at < best {
				final, best = claim, at
			}
		}
		out, err := json.Marshal(map[string]any{"final": final, "sourced": final == "", "marked": false, "evidence": "переписка"})
		if err != nil {
			return err.Error()
		}
		return string(out)
	}}
}

// uploads — заливки одного документа подряд: каждая — новый ход сессии, как
// у агента, который правит док между делом
type uploads struct {
	t    *testing.T
	hook Hook
	turn int
}

func (u *uploads) sameTurn(text string) Outcome {
	u.t.Helper()
	path := outboundTranscript(u.t, "gdoc-import -u 1abc doc.md")
	fixed := filepath.Join(u.hook.StateDir, "turn"+string(rune('a'+u.turn))+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		u.t.Fatal(err)
	}
	if err := os.MkdirAll(u.hook.StateDir, 0o700); err != nil {
		u.t.Fatal(err)
	}
	if err := os.WriteFile(fixed, data, 0o600); err != nil {
		u.t.Fatal(err)
	}
	return u.hook.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: fixed, ToolUseID: "out1", Channel: "google", Text: text, Document: "1abc"})
}

func (u *uploads) newTurn(text string) Outcome {
	u.t.Helper()
	u.turn++
	return u.sameTurn(text)
}

func (u *uploads) want(got Outcome, result, claim string) {
	u.t.Helper()
	if got.Result != result || got.Block != (result == OutcomeDeny) || !strings.Contains(got.Reason, claim) {
		u.t.Fatalf("got %+v, want %s %q", got, result, claim)
	}
}

func newUploads(t *testing.T, judge Asker) *uploads {
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	return &uploads{t: t, hook: h}
}

const (
	cardOne   = "### 1. Первый вопрос\n\n- Спрашивает: Маша, тикет PROJ-1.\n- Советую: а.\n"
	cardTwo   = "### 2. Второй вопрос\n\n- Олег согласовал перенос.\n"
	cardThree = "### 3. Третий вопрос\n\n- Ирина ждёт ответа.\n"
)

// Названная в отказе строка после повтора молчит, а строка ниже, до которой
// судья не дошёл, получает отказ в следующей версии
func TestDocumentRetrySettlesOnlyNamedClaim(t *testing.T) {
	u := newUploads(t, firstOf("Спрашивает: Маша, тикет PROJ-1", "Олег согласовал перенос"))
	first := "# Вопросы\n\n" + cardOne + "\n" + cardTwo
	u.want(u.newTurn(first), OutcomeDeny, "Спрашивает: Маша")
	u.want(u.sameTurn(first), OutcomeRetrySame, "")
	second := first + "\n### 4. Новый\n\n- Без спешки.\n"
	u.want(u.newTurn(second), OutcomeDeny, "Олег согласовал перенос")
	u.want(u.sameTurn(second), OutcomeRetrySame, "")
	third := second + "\nЕщё строка.\n"
	u.want(u.newTurn(third), OutcomePass, "")
}

// Новое утверждение получает отказ и ниже пропущенной строки, и выше неё
func TestDocumentNewClaimStillDenied(t *testing.T) {
	for name, next := range map[string]string{
		"below": cardOne + "\n" + cardThree,
		"above": cardThree + "\n" + cardOne,
	} {
		t.Run(name, func(t *testing.T) {
			judge := firstOf("Спрашивает: Маша, тикет PROJ-1", "Ирина ждёт ответа")
			u := newUploads(t, judge)
			u.want(u.newTurn(cardOne), OutcomeDeny, "Спрашивает: Маша")
			u.want(u.sameTurn(cardOne), OutcomeRetrySame, "")
			u.want(u.newTurn(next), OutcomeDeny, "Ирина ждёт ответа")
			if strings.Contains(judge.body, "Спрашивает: Маша") {
				t.Fatalf("settled line is in the judge input: %s", judge.body)
			}
		})
	}
}

// Версию, пропущенную судьёй, судят дальше только по новым фразам; без новых
// фраз судья не зовётся
func TestDocumentPassSettlesAllLines(t *testing.T) {
	judge := firstOf("Ирина ждёт ответа")
	u := newUploads(t, judge)
	u.want(u.newTurn(cardOne+"\n"+cardTwo), OutcomePass, "")
	calls := judge.calls
	u.want(u.newTurn(cardTwo), OutcomeSettled, "")
	if judge.calls != calls {
		t.Fatal("judge called for a document without new lines")
	}
	u.want(u.newTurn(cardTwo+"- Срок тот же.\n"), OutcomePass, "")
	var in struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
		t.Fatal(err)
	}
	if want := "[… раздел «2. Второй вопрос»]\n- Срок тот же."; in.Answer != want {
		t.Fatalf("answer %q, want %q", in.Answer, want)
	}
}

// Предел отказов и сбой судьи ничего не проверили: строки судятся и дальше
func TestDocumentUnjudgedVersionSettlesNothing(t *testing.T) {
	u := newUploads(t, firstOf("Олег согласовал перенос"))
	u.want(u.newTurn(cardTwo), OutcomeDeny, "Олег")
	u.want(u.sameTurn(cardTwo+"а\n"), OutcomeDeny, "Олег")
	u.want(u.sameTurn(cardTwo+"б\n"), OutcomeRetryLimit, "")
	u.want(u.newTurn(cardTwo+"б\n"), OutcomeDeny, "Олег")

	broken := newUploads(t, &outboundJudge{reply: func(string) string { return "не JSON" }})
	broken.want(broken.newTurn(cardTwo), OutcomeError, "")
	broken.hook.Judge = firstOf("Олег согласовал перенос")
	broken.want(broken.newTurn(cardTwo), OutcomeDeny, "Олег")
}

// Та же фраза под другим заголовком и лишняя такая же фраза — новые утверждения
func TestDocumentSamePhraseElsewhere(t *testing.T) {
	u := newUploads(t, firstOf("Ждём ответа Ирины"))
	card := "### 1. Первый\n\n- Ждём ответа Ирины.\n"
	u.want(u.newTurn(card), OutcomeDeny, "Ирины")
	u.want(u.sameTurn(card), OutcomeRetrySame, "")
	u.want(u.newTurn(card+"### 2. Второй\n\n- Ждём ответа Ирины.\n"), OutcomeDeny, "Ирины")
	u.want(u.newTurn(card+"- Ждём ответа Ирины.\n"), OutcomeDeny, "Ирины")
	u.want(u.newTurn("### 1. Первый, другой\n\n- Ждём ответа Ирины.\n"), OutcomeDeny, "Ирины")
}

// Утверждение с источником рядом прошло, но строки ниже судья не назвал: они
// не пропущены
func TestDocumentSourcedClaimSettlesAlone(t *testing.T) {
	sourced := "- Маша спросила (https://chat.example/m/1).\n"
	u := newUploads(t, firstOf("Маша спросила", "Олег согласовал перенос"))
	u.want(u.newTurn(sourced+cardTwo), OutcomePass, "")
	u.want(u.newTurn(sourced+cardTwo), OutcomeDeny, "Олег согласовал перенос")
}

// Без документа памяти нет: тот же комментарий в новом ходе судят заново
func TestOutboundWithoutDocumentHasNoMemory(t *testing.T) {
	judge := firstOf()
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	path := outboundTranscript(t, "curl -X POST")
	for range 2 {
		h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: cardTwo})
	}
	if judge.calls != 2 {
		t.Fatalf("judge calls %d", judge.calls)
	}
}

// Ответ агента на возврат Stop доходит до судьи следующего черновика
func TestStopJudgeSeesReplyToReturn(t *testing.T) {
	judge := firstOf("тест прошёл")
	h := stopHook(t, judge)
	h.Now = func() time.Time { return time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC) }
	event := StopEvent{SessionID: "s1", TranscriptPath: stopTranscript(t), LastMessage: draftAnswer, Draft: lastAnswer}
	if got := h.Stop(context.Background(), event); !got.Block {
		t.Fatalf("%+v", got)
	}
	if strings.Contains(judge.body, `"confirmed"`) {
		t.Fatalf("confirmed before any reply: %s", judge.body)
	}
	for _, reply := range []string{"Подтверждено: go test, 08:59.", "ответ на чужой возврат"} {
		if err := h.StoreReply("s1", reply); err != nil {
			t.Fatal(err)
		}
	}
	h.Stop(context.Background(), event)
	var in Input
	if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
		t.Fatal(err)
	}
	want := Reply{Time: "2026-01-01T09:00:00Z", Claim: "тест прошёл", Reply: "Подтверждено: go test, 08:59."}
	if len(in.Confirmed) != 1 || in.Confirmed[0] != want {
		t.Fatalf("confirmed %+v", in.Confirmed)
	}
}

// Прошлый вызов, где видно подтверждение, входит в запрос судье и тогда, когда
// все слова текста уже есть в файле, который агент написал сам
func TestOutboundInputKeepsEvidenceBesideOwnText(t *testing.T) {
	const text = "Новый вход, о котором писал в четверг, сегодня не включаю"
	bash := func(id, command, output string) []any {
		return []any{
			ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": command}}}),
			map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": output}}}},
		}
	}
	events := []any{ev("user", "2026-01-01T00:00:00Z", "напиши Маше")}
	events = append(events, bash("h1", "chat history 7", "#41 [01.01] Я: меняю вход на новый")...)
	events = append(events, bash("w1", "cat draft.txt", text)...)
	events = append(events, bash("x1", "ls", "")...)
	events = append(events, bash("x2", "pwd", "")...)
	events = append(events, ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": "готово"}}),
		ev("user", "2026-01-01T00:01:00Z", "покажи"),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "text", "text": text}}))
	input, err := BuildInput(context.Background(), fixture(t, events...), len(events), Options{Answer: text})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range input.Context.MatchingTools {
		if strings.Contains(tool.Output, "#41 [01.01]") {
			return
		}
	}
	t.Fatalf("no chat history in context: %+v", input.Context)
}

// Строка шапки тикета с именем из текста остаётся в выдержке длинного вывода
func TestExcerptKeepsTicketOwner(t *testing.T) {
	// Строка описания называет то же имя вместе с остальными словами ответа,
	// и ради них одних шапка в выдержку не попадает
	output := "# Настройка\n\nСтатус: открыт\nЗаказчик: projecta-master\n\n## Что сделать\n\n" +
		"Порог вывода и выкатка, тикет q-limit: сверяет projecta-master.\n\n" + strings.Repeat("Порог вывода проверяют до выкатки.\n", 60)
	got := excerptWithWords(output, answerWords("Спрашивает: projecta-master, тикет q-limit: порог вывода, выкатка"), 600)
	if !strings.Contains(got, "Заказчик: projecta-master") || len([]rune(got)) > 600 {
		t.Fatalf("%d runes: %s", len([]rune(got)), got)
	}
	if got := excerptWithWords(output, answerWords("порог вывода"), 600); strings.Contains(got, "Заказчик") {
		t.Fatalf("owner is not in the answer: %s", got)
	}
}

// Судья назвал одно утверждение предложения — второе, до которого он не дошёл,
// в следующей версии судится
func TestDocumentRetryKeepsRestOfSentence(t *testing.T) {
	u := newUploads(t, firstOf("Маша согласовала срок", "Олег согласовал перенос"))
	text := "# Вопросы\n\n- Маша согласовала срок, Олег согласовал перенос.\n"
	u.want(u.newTurn(text), OutcomeDeny, "Маша согласовала")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.want(u.newTurn(text+"Ещё строка.\n"), OutcomeDeny, "Олег согласовал перенос")
	u.want(u.sameTurn(text+"Ещё строка.\n"), OutcomeRetrySame, "")
	u.want(u.newTurn(text+"Ещё строка. И ещё.\n"), OutcomePass, "")
}

// Повтор пропускает одну из одинаковых строк: у второй может быть другой
// предмет, названный строкой выше
func TestDocumentRetrySettlesOneOfEqualPhrases(t *testing.T) {
	u := newUploads(t, firstOf("Олег согласовал"))
	text := "- Перенос:\n  - Олег согласовал.\n- Бюджет:\n  - Олег согласовал.\n"
	u.want(u.newTurn(text), OutcomeDeny, "Олег согласовал")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	second := text + "- Срок тот же.\n"
	u.want(u.newTurn(second), OutcomeDeny, "Олег согласовал")
	u.want(u.sameTurn(second), OutcomeRetrySame, "")
	u.want(u.newTurn(second+"- Без спешки.\n"), OutcomePass, "")
}

// Источник пропущенной строки не подтверждает такую же новую строку в другом
// разделе
func TestDocumentSettledSourceDoesNotCoverNewLine(t *testing.T) {
	judge := firstOf()
	u := newUploads(t, judge)
	first := "## Срок\n\nМаша согласовала (https://chat.example/m/1).\n"
	u.want(u.newTurn(first), OutcomePass, "")
	u.hook.Judge = firstOf("Маша согласовала")
	u.want(u.newTurn(first+"\n## Бюджет\n\nМаша согласовала.\n"), OutcomeDeny, "Маша согласовала")
}

// Одну из одинаковых строк убрали — осталась ли пропущенная, не узнать
func TestDocumentRemovedEqualPhraseIsJudged(t *testing.T) {
	u := newUploads(t, firstOf("Олег согласовал"))
	text := "- Перенос:\n  - Олег согласовал.\n- Бюджет:\n  - Олег согласовал.\n"
	u.want(u.newTurn(text), OutcomeDeny, "Олег согласовал")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.want(u.newTurn("- Бюджет:\n  - Олег согласовал.\n"), OutcomeDeny, "Олег согласовал")
}

// От предложения без названного утверждения остались одни знаки — судить нечего
func TestDocumentRetrySettlesWholeSentence(t *testing.T) {
	u := newUploads(t, firstOf("Олег согласовал перенос"))
	text := "- Олег согласовал перенос.\n"
	u.want(u.newTurn(text), OutcomeDeny, "Олег согласовал")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.want(u.newTurn(text), OutcomeSettled, "")
}

// Тот же текст отказан дважды из-за разного — повтор пропускает последнее
func TestDocumentRetrySettlesLastDenial(t *testing.T) {
	u := newUploads(t, firstOf("Маша согласовала срок"))
	text := "- Маша согласовала срок.\n- Олег согласовал перенос.\n"
	u.want(u.newTurn(text), OutcomeDeny, "Маша")
	u.hook.Judge = firstOf("Олег согласовал перенос")
	u.want(u.newTurn(text), OutcomeDeny, "Олег")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.hook.Judge = firstOf("Маша согласовала срок", "Олег согласовал перенос")
	u.want(u.newTurn(text+"- Без спешки.\n"), OutcomeDeny, "Маша")
}

// quoting — судья, который возвращает первую строку текста со словом word целиком
func quoting(word string) *outboundJudge {
	return &outboundJudge{reply: func(answer string) string {
		final := ""
		for line := range strings.Lines(answer) {
			if final == "" && strings.Contains(line, word) {
				final = strings.TrimSpace(line)
			}
		}
		out, err := json.Marshal(map[string]any{"final": final, "sourced": final == "", "marked": false, "evidence": "переписка"})
		if err != nil {
			return err.Error()
		}
		return string(out)
	}}
}

// Судья процитировал строку вместе с меткой пропуска, и куски вокруг неё
// одинаковы
func TestDocumentNamedAcrossMark(t *testing.T) {
	u := newUploads(t, firstOf("Маша согласовала"))
	text := "Олег согласовал Маша согласовала Олег согласовал\n"
	u.want(u.newTurn(text), OutcomeDeny, "Маша")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.hook.Judge = quoting("Олег")
	u.want(u.newTurn(text), OutcomeDeny, "Олег согласовал […] Олег согласовал")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.want(u.newTurn(text), OutcomeSettled, "")
}

// Выше стоят те же слова со ссылкой: повтор пропускает место, которое назвал
// судья, а не первое похожее
func TestDocumentRetrySettlesNamedPlace(t *testing.T) {
	u := newUploads(t, firstOf("Маша согласовала срок"))
	text := "- Ранее, Олег согласовал перенос (https://chat.example/m/1).\n- Маша согласовала срок, Олег согласовал перенос\n"
	u.want(u.newTurn(text), OutcomeDeny, "Маша")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.hook.Judge = quoting(settledMark + ", Олег")
	u.want(u.newTurn(text), OutcomeDeny, "[…], Олег согласовал перенос")
	u.want(u.sameTurn(text), OutcomeRetrySame, "")
	u.want(u.newTurn(text), OutcomePass, "")
}

// Свойства памяти на случайных документах из повторяющихся слов: повтор убирает
// из текста судьи ровно названное место, и отметки переживают запись и чтение
func TestDocumentSettleRemovesExactlyNamed(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	pieces := []string{"Олег согласовал", "Маша", "срок", ", ", ". ", " ", "\n", "\n- ", "\n## Раздел\n", "; ", " (https://chat.example/1)", "[…]"}
	letters := func(s string) int {
		return len(strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return 'x'
			}
			return -1
		}, s))
	}
	visible := func(d document) int {
		n := 0
		for _, part := range d.shown {
			n += letters(d.text[part.from.Start:part.from.End])
		}
		return n
	}
	for range 3000 {
		var b strings.Builder
		for range 3 + random.IntN(15) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}
		doc := document{text: b.String(), phrases: splitPhrases(b.String())}
		doc.hide()
		var previous []span
		for doc.open != "" && letters(doc.open) > 0 {
			runes := []rune(doc.open)
			from := random.IntN(len(runes))
			final := string(runes[from : from+1+random.IntN(len(runes)-from)])
			claims, named, before := doc.named(final), 0, visible(doc)
			for _, c := range claims {
				named += letters(doc.text[c.Start:c.End])
			}
			// Прошлые места ещё раз: отметки другой сессии пересекаются со своими
			doc.settle(append(claims, previous...))
			doc.hide()
			if got := visible(doc); got != before-named {
				t.Fatalf("text %q, final %q: %d letters shown, want %d-%d", doc.text, final, got, before, named)
			}
			if named == 0 {
				break
			}
			previous = claims
		}
		again := document{text: doc.text, phrases: splitPhrases(doc.text)}
		again.apply(doc.marks())
		again.hide()
		if visible(again) != visible(doc) {
			t.Fatalf("text %q: reloaded %q, want %q", doc.text, again.open, doc.open)
		}
	}
}

// Короткая цитата подходит к двум строкам, и судья имел в виду вторую: места он
// не называет, поэтому лишний отказ возможен, но только один
func TestDocumentAmbiguousQuoteEnds(t *testing.T) {
	budget := &outboundJudge{reply: func(answer string) string {
		if strings.Contains(answer, "Бюджет: Олег согласовал") {
			return `{"final":"Олег согласовал","sourced":false,"marked":false,"evidence":"переписка"}`
		}
		return `{"final":"","sourced":true,"marked":false,"evidence":""}`
	}}
	u := newUploads(t, budget)
	text := "- Срок: Олег согласовал\n- Бюджет: Олег согласовал\n"
	for range 2 {
		u.want(u.newTurn(text), OutcomeDeny, "Олег согласовал")
		u.want(u.sameTurn(text), OutcomeRetrySame, "")
	}
	u.want(u.newTurn(text+"- Без спешки.\n"), OutcomePass, "")
}
