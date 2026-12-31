package claimcheck

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func ready(to, text string) string {
	return readyTo + to + "**\n\n`" + text + "`\n\nПроверил: `" + reviewID + "`"
}

func (s *talk) pass(answer string) {
	s.t.Helper()
	found, err := ReadyDraft(answer)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.hook.PassTexts(s.session, found, time.Now()); err != nil {
		s.t.Fatal(err)
	}
}

// Прошедший проверку до показа текст Stop не судит, и рамка остаётся зелёной
func TestStopSkipsTextPassedBeforeShow(t *testing.T) {
	judge := firstOf(callClaim)
	s := newTalk(t, judge)
	s.pass(ready("Маша", callClaim+". Глянешь?"))
	if got := s.stop(readyTo, "Маша", callClaim+".  Глянешь?", false); got.Block || judge.calls != 0 {
		t.Fatalf("%+v, judge calls %d", got, judge.calls)
	}
	s.frame(MarkNoFact)
}

// Команда, путь и другое письмо под «Проверил» — не этот текст: допуск он не теряет, а
// письмо судится
func TestStopPassedTextWithCodeBelow(t *testing.T) {
	const serbian = "Proba je u petak, donesite kostime."
	for name, c := range map[string]struct {
		text, below string
		want        bool
	}{
		"nothing":       {callClaim, "", false},
		"command":       {callClaim, "```\nmake deploy\n```", false},
		"russian path":  {callClaim, "`/srv/Документы/форма.pdf`", false},
		"latin letter":  {serbian, "Перевод: проба в пятницу.\n\n`Проба в пятницу`", false},
		"other message": {serbian, "`" + callClaim + "`", true},
		"latin message": {callClaim, "`Dear Anna, the contract was signed yesterday.`", true},
		"latin command": {callClaim, "`go test ./internal/a -run TestSigned -count=1`", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTalk(t, firstOf(callClaim, serbian, "the contract was signed", "TestSigned"))
			answer := "Готово.\n\n" + ready("Маша", c.text)
			s.pass(ready("Маша", c.text))
			answer += "\n\n" + c.below
			got := s.hook.Stop(context.Background(), StopEvent{SessionID: s.session, LastMessage: answer, Draft: FindDraft(answer).Text,
				TranscriptPath: fixture(t, ev("user", "2026-01-01T00:01:00Z", "дай текст"),
					ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "text", "text": answer}}))})
			if got.Block != c.want {
				t.Fatalf("%+v, want block %v", got, c.want)
			}
		})
	}
	if _, err := ReadyDraft(ready("Маша", callClaim) + "\n\n`Другой текст`"); err == nil {
		t.Fatal("a file with a text below the review line is accepted")
	}
}

// Допуск — на этот текст, этого адресата и эту сессию
func TestStopJudgesTextThatDidNotPass(t *testing.T) {
	text := callClaim + ". Глянешь?"
	for name, c := range map[string]struct{ mark, to, text, session string }{
		"changed":       {readyTo, "Маша", callClaim + " сегодня. Глянешь?", "s1"},
		"other person":  {readyTo, "Иван", text, "s1"},
		"other session": {readyTo, "Маша", text, "s2"},
		"draft":         {pendingTo, "Маша", text, "s1"},
	} {
		t.Run(name, func(t *testing.T) {
			judge := firstOf(callClaim)
			s := newTalk(t, judge)
			s.pass(ready("Маша", text))
			s.session = c.session
			if got := s.stop(c.mark, c.to, c.text, false); !got.Block || judge.calls == 0 {
				t.Fatalf("%+v, judge calls %d", got, judge.calls)
			}
		})
	}
}

// Срок в проверенном тексте агент подтвердил до показа, время вне него — нет
func TestStopLateTimeInPassedText(t *testing.T) {
	text := "Сделаю на 05:40, проверку пришлю."
	late := func(text string, _ time.Time) ([]TimeMark, error) {
		if strings.Contains(text, "на 05:40") {
			return []TimeMark{{Text: "на 05:40", AheadS: 3600}}, nil
		}
		return nil, nil
	}
	for _, isPassed := range []bool{false, true} {
		s := newTalk(t, firstOf())
		s.hook.LateMarks = late
		if isPassed {
			s.pass(ready("Маша", text))
		}
		if got := s.stop(readyTo, "Маша", text, false); got.Block == isPassed {
			t.Fatalf("passed %v: %+v", isPassed, got)
		}
		if got := s.stop(pendingTo, "Маша", text, false); !got.Block {
			t.Fatalf("a draft did not pass: %+v", got)
		}
	}
}

// Два проверенных текста одному адресату: у каждого своя память, повтор ответа
// судью не зовёт
func TestStopRemembersTwoTextsToOnePerson(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	answer := ready("Маша", "Форма готова, глянь её.") + "\n\n" + ready("Маша", "Отчёт пришлю отдельно, жди к обеду.")
	stop := func() Outcome {
		return s.hook.Stop(context.Background(), StopEvent{SessionID: s.session, LastMessage: answer, Draft: FindDraft(answer).Text,
			TranscriptPath: fixture(t, ev("user", "2026-01-01T00:01:00Z", "дай тексты"),
				ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "text", "text": answer}}))})
	}
	stop()
	calls := judge.calls
	if got := stop(); got.Block || calls == 0 || judge.calls != calls {
		t.Fatalf("%+v, judge calls %d, want %d", got, judge.calls, calls)
	}
}

// Возврат не просит показать непроверенный текст
func TestDraftReasonHidesUncheckedText(t *testing.T) {
	s := newTalk(t, firstOf(callClaim))
	got := s.stop(readyTo, "Маша", callClaim+". Глянешь?", false)
	if !got.Block || strings.Contains(got.Reason, draftMark) || !strings.Contains(got.Reason, CheckCommand) {
		t.Fatalf("%+v", got)
	}
	for _, mark := range []string{pendingTo, readyTo} {
		reason := draftReason([]Fact{{Claim: callClaim}}, true, FindDraft(mark+"Маша**\n\n`"+callClaim+"`\n\nПроверил: `"+reviewID+"`"))
		_, left, ok := strings.Cut(reason, "ещё не сверено")
		left, _, _ = strings.Cut(left, "Неверно — ")
		if at := strings.Index(left, CheckCommand); !ok || at < 0 || strings.Index(left, "целиком") < at {
			t.Fatalf("shows the text before the check: %s", reason)
		}
	}
}

func TestJudgeTextsNamesFactsAndRemembersReply(t *testing.T) {
	judge := firstOf(callClaim)
	s := newTalk(t, judge)
	event := StopEvent{SessionID: s.session, TranscriptPath: stopTranscript(t), LastMessage: ready("Маша", callClaim+". Глянешь?")}
	facts, isPartial, err := s.hook.JudgeTexts(context.Background(), event)
	if err != nil || isPartial || len(facts) != 1 || facts[0].Claim != callClaim {
		t.Fatalf("%+v %v %v", facts, isPartial, err)
	}
	if err := s.hook.StoreReply(s.session, confirmMark+": 1 — запись встречи"); err != nil {
		t.Fatal(err)
	}
	if facts, _, err = s.hook.JudgeTexts(context.Background(), event); err != nil || len(facts) != 0 {
		t.Fatalf("confirmed fact named again: %+v %v", facts, err)
	}
}

func TestReadyDraftNeedsMarks(t *testing.T) {
	for name, answer := range map[string]string{
		"no mark":      "`текст письма`",
		"draft":        pendingTo + "Маша**\n\n`текст`\n\nПроверил: `" + reviewID + "`",
		"no addressee": "**ТЕКСТ ПРОВЕРЕН**\n\n`текст`\n\nПроверил: `" + reviewID + "`",
		"no review":    readyTo + "Маша**\n\n`текст`",
	} {
		if _, err := ReadyDraft(answer); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestUnseenLines(t *testing.T) {
	project := t.TempDir()
	dir := filepath.Join(project, "s0", "subagents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"message":{"content":[{"type":"text","text":"Проверь:\n«Форма готова, глянь её на тестовой среде.»\nProba je u petak.\nThe form is ready, please look."}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "agent-"+reviewID+".jsonl"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	h := stopHook(t, firstOf())
	transcript := filepath.Join(project, "s1.jsonl")
	check := func(answer string) (unseen, missing []string) {
		t.Helper()
		unseen, missing, err := h.UnseenLines(context.Background(), transcript, FindDraft(answer))
		if err != nil {
			t.Fatal(err)
		}
		return unseen, missing
	}
	if unseen, missing := check(ready("Маша", "форма готова - глянь её на тестовой среде")); len(unseen)+len(missing) != 0 {
		t.Fatalf("same words: %q %q", unseen, missing)
	}
	if unseen, _ := check(ready("Маша", "Форма готова, глянь её на боевой среде.")); len(unseen) != 1 {
		t.Fatalf("changed word: %q", unseen)
	}
	for _, seen := range []string{"Proba je u petak.", "The form is ready, please look."} {
		if unseen, missing := check(ready("Маша, вторым сообщением", seen)); len(unseen)+len(missing) != 0 {
			t.Fatalf("a latin letter: %q %q", unseen, missing)
		}
	}
	if unseen, _ := check(ready("Маша", "The form is broken.")); len(unseen) != 1 {
		t.Fatalf("a changed latin letter: %q", unseen)
	}
	if unseen, _ := check(ready("Маша", "срок: 30 дней")); len(unseen) != 1 {
		t.Fatalf("a short line: %q", unseen)
	}
	other := strings.Replace(ready("Маша", "Форма готова, глянь её на боевой среде."), reviewID, "a99999999abcdef00", 1)
	if unseen, missing := check(other); !slices.Equal(missing, []string{"a99999999abcdef00"}) || len(unseen) != 0 {
		t.Fatalf("no record: %q %q", unseen, missing)
	}
}

// Боец из «Проверил» — тот же, чей отчёт видит судья: запись другого, чей номер
// продолжает названный, текста не подтверждает
func TestUnseenLinesTakeOnlyTheNamedWorker(t *testing.T) {
	const text = "Форма готова, глянь её на тестовой среде."
	h := stopHook(t, firstOf())
	h.WorkerDir = t.TempDir()
	for path, data := range map[string]string{
		"1111-1600-ask-one/att1.jsonl": `{"type":"item.completed","item":{"type":"agent_message","text":"` + text + `"}}`,
		"1230-1010-foo/brief.md":       "Проверь другое письмо.",
		"1230-1010-foo-extra/brief.md": text,
		"1230-1100-only/brief.md":      text,
		"1230-1200-first/brief.md":     text,
		"1230-1200-second/brief.md":    text,
		"1230-1300-named/brief.md":     "Проверь другое письмо.",
		"1230-1300-named/att1.jsonl":   `{"type":"item.completed","item":{"type":"agent_message","text":"` + text + `"}}`,
		"1230-1300-named-2/att1.jsonl": `{"type":"item.completed","item":{"type":"agent_message","text":"Чужой отчёт."}}`,
	} {
		full := filepath.Join(h.WorkerDir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]struct{ unseen, missing int }{
		"1111-1600-ask":   {missing: 1},
		"1230-1010-foo":   {unseen: 1},
		"1230-1100":       {},
		"1230-1200":       {missing: 1}, // два бойца в одну минуту
		"1230-1300-named": {},
	} {
		answer := strings.Replace(ready("Маша", text), reviewID, id, 1)
		unseen, missing, err := h.UnseenLines(context.Background(), filepath.Join(t.TempDir(), "s1.jsonl"), FindDraft(answer))
		if err != nil {
			t.Fatal(err)
		}
		if len(unseen) != want.unseen || len(missing) != want.missing {
			t.Errorf("%s: unseen %q, missing %q, want %+v", id, unseen, missing, want)
		}
	}
}
