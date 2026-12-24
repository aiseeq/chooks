package claimcheck

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/questioncheck"
)

// Пометка на экране следует исходу проверки: сбой судьи и чужая или прежняя
// запись не выдают ответ за проверенный, второй ответ судится без возврата
func TestReadStopMark(t *testing.T) {
	verdict := func(final string, sourced, marked bool) func(string) (string, error) {
		return func(string) (string, error) {
			return fmt.Sprintf(`{"final":%q,"sourced":%t,"marked":%t,"evidence":"go test"}`, final, sourced, marked), nil
		}
	}
	for _, tc := range []struct {
		name    string
		answer  func(string) (string, error)
		second  bool
		session string
		later   time.Duration
		want    StopMark
	}{
		{"источник есть", verdict("тест прошёл", true, false), false, "", 0, StopMark{Kind: MarkPassed}},
		{"помечен", verdict("тест прошёл", false, true), false, "", 0, StopMark{Kind: MarkMarked}},
		{"помечен при источнике", verdict("тест прошёл", true, true), false, "", 0, StopMark{Kind: MarkMarked}},
		{"второй ответ помечен", verdict("тест прошёл", false, true), true, "", 0, StopMark{Kind: MarkMarked}},
		{"фактов нет", verdict("", true, false), false, "", 0, StopMark{Kind: MarkNoFact}},
		{"возврат", verdict("тест прошёл", false, false), false, "", 0, StopMark{MarkReturned, "тест прошёл"}},
		{"второй ответ проверен", verdict("тест прошёл", true, false), true, "", 0, StopMark{Kind: MarkPassed}},
		{"второй ответ снова без источника", verdict("тест прошёл", false, false), true, "", 0, StopMark{MarkUnchecked, "тест прошёл"}},
		{"судья упал", func(string) (string, error) { return "", errors.New("boom") }, false, "", 0, StopMark{Kind: MarkFailed}},
		{"судья упал на втором ответе", func(string) (string, error) { return "", errors.New("boom") }, true, "", 0, StopMark{Kind: MarkFailed}},
		{"другая сессия", verdict("тест прошёл", true, false), false, "other", 0, StopMark{Kind: MarkFailed}},
		{"запись прежней остановки", verdict("тест прошёл", true, false), false, "", time.Hour, StopMark{Kind: MarkFailed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := testHook(t, &stubJudge{answer: tc.answer})
			h.Prompt = "v9"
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
			if err != nil || mark != tc.want {
				t.Fatalf("mark %+v, err %v, want %+v", mark, err, tc.want)
			}
		})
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
