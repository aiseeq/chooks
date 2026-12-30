package claimcheck

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/questioncheck"
)

// Пометка на экране следует исходу проверки: сбой судьи и чужая или прежняя
// запись не выдают ответ за проверенный, второй ответ судится без возврата
func TestReadStopMark(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  func(string) (string, error)
		second  bool
		session string
		later   time.Duration
		want    StopMark
	}{
		{"источник есть", finalOf("тест прошёл", true, false), false, "", 0, StopMark{Kind: MarkPassed}},
		{"помечен", finalOf("тест прошёл", false, true), false, "", 0, StopMark{Kind: MarkMarked}},
		{"помечен при источнике", finalOf("тест прошёл", true, true), false, "", 0, StopMark{Kind: MarkMarked}},
		{"второй ответ помечен", finalOf("тест прошёл", false, true), true, "", 0, StopMark{Kind: MarkMarked}},
		{"фактов нет", finalOf("", true, false), false, "", 0, StopMark{Kind: MarkNoFact}},
		{"возврат", finalOf("тест прошёл", false, false), false, "", 0, StopMark{Kind: MarkReturned, Note: "тест прошёл",
			Facts: []Fact{{Claim: "тест прошёл", To: []string{""}, Evidence: "go test"}}, Partial: true}},
		{"второй ответ проверен", finalOf("тест прошёл", true, false), true, "", 0, StopMark{Kind: MarkPassed}},
		{"второй ответ снова без источника", finalOf("тест прошёл", false, false), true, "", 0, StopMark{Kind: MarkUnchecked, Note: "тест прошёл"}},
		{"судья упал", func(string) (string, error) { return "", errors.New("boom") }, false, "", 0, StopMark{Kind: MarkFailed}},
		{"судья упал на втором ответе", func(string) (string, error) { return "", errors.New("boom") }, true, "", 0, StopMark{Kind: MarkFailed}},
		{"другая сессия", finalOf("тест прошёл", true, false), false, "other", 0, StopMark{Kind: MarkFailed}},
		{"запись прежней остановки", finalOf("тест прошёл", true, false), false, "", time.Hour, StopMark{Kind: MarkFailed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stopHook(t, &stubJudge{answer: tc.answer})
			event := stopEvent(t)
			event.StopHookActive = tc.second
			since := h.now()
			got := h.Stop(context.Background(), event)
			if tc.second && got.Block {
				t.Fatalf("second answer blocked: %+v", got)
			}
			session := event.SessionID
			if tc.session != "" {
				session = tc.session
			}
			mark, err := ReadStopMark(h.StateDir, session, since.Add(tc.later))
			if err != nil || !reflect.DeepEqual(mark, tc.want) {
				t.Fatalf("mark %+v, err %v, want %+v", mark, err, tc.want)
			}
		})
	}
}

// Источник назван в самом тексте: хук ответ пропустил, и рамка не красная
func TestReadStopMarkSourceInText(t *testing.T) {
	const text = "Олег подтвердил встречу: https://example.com/meeting/7."
	for _, second := range []bool{false, true} {
		s := newTalk(t, firstOf("Олег подтвердил встречу", "Пётр уже уволился"))
		if got := s.stop(pendingTo, "Маша", text, second); got.Block {
			t.Fatalf("second %v: source beside the claim, but blocked: %+v", second, got)
		}
		s.frame(MarkMarked)
		// Источник у одного утверждения не покрывает соседнее
		s.stop(pendingTo, "Маша", text+" Пётр уже уволился.", second)
		s.frame(map[bool]string{false: MarkReturned, true: MarkUnchecked}[second])
	}
}

// Одна фраза в текстах двум людям: ссылка в одном не закрывает её в другом, а
// посторонний текст рядом ничего не меняет
func TestReadStopMarkSourceInOtherText(t *testing.T) {
	const claim = "Олег подтвердил встречу"
	for other, want := range map[string]map[bool]string{
		claim + ".":     {false: MarkReturned, true: MarkUnchecked},
		"Релиз завтра.": {false: MarkMarked, true: MarkMarked},
	} {
		answer := pendingTo + "Маша**\n\n`" + claim + ": https://example.com/meeting/7.`\n\n" + pendingTo + "Иван**\n\n`" + other + "`"
		for second, kind := range want {
			s := newTalk(t, firstOf(claim))
			got := s.hook.Stop(context.Background(), StopEvent{SessionID: "s1", LastMessage: answer, Draft: FindDraft(answer).Text, StopHookActive: second,
				TranscriptPath: fixture(t, ev("user", "2026-01-01T00:00:00Z", "напиши"), ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "text", "text": answer}}))})
			if got.Block != (kind == MarkReturned) {
				t.Fatalf("%q, second %v: %+v", other, second, got)
			}
			s.frame(kind)
		}
	}
}

// Время позже отправки рядом с источником: рамка называет время, а не утверждение
func TestStopMarkOfLateSourcedAnswer(t *testing.T) {
	const text = "Олег подтвердил встречу: https://example.com/meeting/7."
	for late, want := range map[string]StopMark{
		"на 11:12": {Kind: MarkMarked, Late: true},
		"Олег":     {Kind: MarkReturned, Note: "время «Олег» позже отправки"},
	} {
		for _, second := range []bool{false, true} {
			s := newTalk(t, firstOf("Олег подтвердил встречу"))
			s.hook.LateMarks = lateAt(late)
			answer := pendingTo + "Маша**\n\n`" + text + "`\n\n⏳ Прогон идёт, на 11:12"
			got := s.hook.Stop(context.Background(), StopEvent{SessionID: "s1", LastMessage: answer, Draft: FindDraft(answer).Text, StopHookActive: second,
				TranscriptPath: fixture(t, ev("user", "2026-01-01T00:00:00Z", "напиши"), ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "text", "text": answer}}))})
			if !got.Block {
				t.Fatalf("%s, second %v: %+v", late, second, got)
			}
			if mark, err := ReadStopMark(s.hook.StateDir, "s1", time.Time{}); err != nil || !reflect.DeepEqual(mark, want) {
				t.Errorf("%s, second %v: mark %+v, err %v, want %+v", late, second, mark, err, want)
			}
		}
	}
}

// Источник рядом есть, а остаток судья не сверил: ответ не выдаётся за проверенный
func TestReadStopMarkSourceInTextPartial(t *testing.T) {
	for _, second := range []bool{false, true} {
		calls := 0
		s := newTalk(t, &outboundJudge{reply: func(answer string) string {
			calls++
			return firstOf(fmt.Sprintf("Встреча %d назначена", calls)).reply(answer)
		}})
		var text strings.Builder
		for n := range factsLimit + 1 {
			fmt.Fprintf(&text, "Встреча %d назначена: https://example.com/meeting/%d. ", n+1, n+1)
		}
		if got := s.stop(pendingTo, "Маша", strings.TrimSpace(text.String()), second); got.Block || calls != factsLimit {
			t.Fatalf("second %v: %d calls, %+v", second, calls, got)
		}
		s.frame(MarkFailed)
	}
}

// Время записи несёт свой сдвиг: летом и зимой начало остановки сверяется с
// ним, а не с часом, вычтенным заранее
func TestReadStopMarkUsesOffset(t *testing.T) {
	for _, at := range []string{"2026-07-01T12:00:00+02:00", "2026-12-24T12:00:00+01:00"} {
		started, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		final, yes, no := "тест прошёл", true, false
		if err := questioncheck.AppendJSONL(JournalPath(dir), Entry{Time: at, SessionID: "s1", Event: EventStop, Outcome: OutcomePass, Final: &final, Sourced: &yes, Marked: &no}); err != nil {
			t.Fatal(err)
		}
		for since, want := range map[time.Time]string{started.UTC().Add(900 * time.Millisecond): MarkPassed, started.UTC().Add(2 * time.Second): MarkFailed} {
			if mark, err := ReadStopMark(dir, "s1", since); err != nil || mark.Kind != want {
				t.Errorf("%s since %s: mark %+v, err %v, want %s", at, since, mark, err, want)
			}
		}
	}
}
