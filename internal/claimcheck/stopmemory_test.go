package claimcheck

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const (
	callClaim = "Олег на встрече просил проверить форму"
	pendingTo = "**ЧЕРНОВИК, НА ПРОВЕРКЕ: "
	readyTo   = "**ТЕКСТ ПРОВЕРЕН: "
	reviewID  = "a07277f212cc98040"
)

// talk — ответы одной сессии подряд
type talk struct {
	t       *testing.T
	hook    Hook
	session string
	before  []any
}

func (s *talk) stop(mark, to, text string, active bool) Outcome {
	s.t.Helper()
	answer := mark + to + "**\n\n`" + text + "`"
	if mark == readyTo {
		answer += "\n\nПроверил: `" + reviewID + "`"
	}
	events := append([]any{ev("user", "2026-01-01T00:00:00Z", "напиши")}, s.before...)
	events = append(events, ev("user", "2026-01-01T00:01:00Z", "дай текст"),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "text", "text": answer}}))
	return s.hook.Stop(context.Background(), StopEvent{SessionID: s.session, TranscriptPath: fixture(s.t, events...), LastMessage: answer,
		Draft: FindDraft(answer).Text, StopHookActive: active})
}

func (s *talk) frame(want string) {
	s.t.Helper()
	got, err := ReadStopMark(s.hook.StateDir, s.session, time.Unix(0, 0))
	if err != nil || got.Kind != want {
		s.t.Fatalf("frame %+v %v, want %s", got, err, want)
	}
}

func newTalk(t *testing.T, judge Asker) *talk {
	return &talk{t: t, hook: stopHook(t, judge), session: "s1"}
}

// Пропущенный черновик под «ТЕКСТ ПРОВЕРЕН» заново не судится, даже когда между
// ними прошёл текст другому адресату
func TestStopPassedDraftNotJudgedAgain(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	s.stop(pendingTo, "Маша", callClaim+". Глянешь?", false)
	s.stop(readyTo, "Иван", "Оценка: три дня", false)
	judge.reply = firstOf(callClaim).reply
	calls := judge.calls
	if got := s.stop(readyTo, "Маша", callClaim+". Глянешь?", false); got.Block || judge.calls != calls {
		t.Fatalf("%+v, judge calls %d, want %d", got, judge.calls, calls)
	}
	s.frame(MarkNoFact)
	// Новая фраза рядом судится, и судья видит только её
	got := s.stop(readyTo, "Маша", callClaim+". Пётр уже согласовал. Глянешь?", false)
	if got.Block || strings.Contains(judge.body, `"answer":"`+callClaim) || !strings.Contains(judge.body, "Пётр уже согласовал") {
		t.Fatalf("%+v %s", got, judge.body)
	}
	judge.reply = firstOf("Пётр уже выкатил").reply
	if got := s.stop(readyTo, "Маша", callClaim+". Пётр уже выкатил. Глянешь?", false); !got.Block {
		t.Fatalf("new claim passed: %+v", got)
	}
}

// Память — только у этого текста: другой адресат, новый черновик, другая сессия,
// ответ с двумя текстами судятся целиком
func TestStopMemoryBelongsToOneText(t *testing.T) {
	for name, again := range map[string]func(*talk) Outcome{
		"другой адресат":    func(s *talk) Outcome { return s.stop(readyTo, "Иван", callClaim, false) },
		"новый черновик":    func(s *talk) Outcome { return s.stop(pendingTo, "Маша", callClaim, false) },
		"другая сессия":     func(s *talk) Outcome { s.session = "s2"; return s.stop(readyTo, "Маша", callClaim, false) },
		"адресат не назван": func(s *talk) Outcome { return s.stop("**ТЕКСТ ПРОВЕРЕН", "", callClaim, false) },
		"два текста": func(s *talk) Outcome {
			return s.stop(readyTo, "Маша**\n\n`Привет`\n\n"+readyTo+"Иван", callClaim, false)
		},
		"после задержанной новой": func(s *talk) Outcome {
			s.stop(pendingTo, "Маша", callClaim, false)
			return s.stop(readyTo, "Маша", callClaim, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			judge := firstOf()
			s := newTalk(t, judge)
			s.stop(pendingTo, "Маша", callClaim, false)
			judge.reply = firstOf(callClaim).reply
			if got := again(s); !got.Block {
				t.Fatalf("not judged: %+v", got)
			}
		})
	}
}

// Исправленный текст приходит вторым ответом: пропущенный — в памяти, с
// непроверенным фактом — нет
func TestStopSecondAnswerRemembered(t *testing.T) {
	for _, flagged := range []bool{false, true} {
		judge := firstOf(callClaim)
		s := newTalk(t, judge)
		if got := s.stop(pendingTo, "Маша", callClaim, false); !got.Block {
			t.Fatalf("%+v", got)
		}
		if !flagged {
			judge.reply = firstOf().reply
		}
		s.stop(pendingTo, "Маша", callClaim+" на входе", true)
		judge.reply = firstOf(callClaim).reply
		if got := s.stop(readyTo, "Маша", callClaim+" на входе", false); got.Block != flagged {
			t.Fatalf("second answer flagged %v: %+v", flagged, got)
		}
	}
}

// Судья не ответил — текст не считается пропущенным
func TestStopJudgeFailureNotRemembered(t *testing.T) {
	judge := &outboundJudge{reply: func(string) string { return "не json" }}
	s := newTalk(t, judge)
	s.stop(pendingTo, "Маша", callClaim, false)
	judge.reply = firstOf(callClaim).reply
	if got := s.stop(readyTo, "Маша", callClaim, false); !got.Block {
		t.Fatalf("%+v", got)
	}
}

// Судье идут все отчёты агента из «Проверил: <id>», а не только последний
func TestStopJudgeSeesReviewerReports(t *testing.T) {
	notice := func(id, at, report string) any {
		row := ev("user", at, "<task-notification>\n<task-id>"+id+"</task-id>\n<result>"+report+"</result>\n</task-notification>")
		row["origin"] = map[string]any{"kind": "task-notification"}
		return row
	}
	judge := firstOf()
	s := newTalk(t, judge)
	s.before = []any{
		notice(reviewID, "2026-01-01T00:00:10Z", "Просьба верна, реплика 10:39:23."),
		notice("a99999999999", "2026-01-01T00:00:20Z", "Чужой отчёт."),
		notice(reviewID, "2026-01-01T00:00:30Z", "Отправлять как есть."),
	}
	reports := func() []Review {
		t.Helper()
		var in Input
		if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
			t.Fatal(err)
		}
		return in.Reviews
	}
	s.stop(readyTo, "Маша", callClaim, false)
	got := reports()
	if len(got) != 2 || !strings.Contains(got[0].Report, "10:39:23") || !strings.Contains(got[1].Report, "как есть") {
		t.Fatalf("reviews %+v", got)
	}
	// Номера, которого в сессии не было, судья не получит
	s.before = s.before[1:2]
	s.stop(readyTo, "Иван", callClaim, false)
	if got := reports(); len(got) != 0 {
		t.Fatalf("foreign reviews %+v", got)
	}
}

func TestReportsOf(t *testing.T) {
	for _, tc := range []struct {
		tool, input, output string
		want                bool
	}{
		{"Agent", `{}`, "Верно.\nagentId: " + reviewID, true},
		{"Agent", `{}`, "Async agent launched successfully.\nagentId: " + reviewID, false},
		{"Bash", `{"command":"worker wait ` + reviewID + `"}`, "ответ бойца", true},
		{"Bash", `{"command":"grep ` + reviewID + ` log"}`, reviewID + " всё верно", false},
		{"Read", `{}`, "agentId: " + reviewID, false},
	} {
		if got := reportsOf(&block{Name: tc.tool, Input: json.RawMessage(tc.input)}, reviewID, tc.output); got != tc.want {
			t.Errorf("%s %s: %v", tc.tool, tc.input, got)
		}
	}
}

// Рамку «ТЕКСТ ПРОВЕРЕН» после возврата зеленит пометка, и возврат её просит;
// черновик ещё проверяют, и у него возврат просит только источник
func TestStopReturnAsksForGreenMark(t *testing.T) {
	const green, source = "«ПРОВЕРЕНО БЕЗ ПРАВОК: Маша» и под ней «Проверил: " + reviewID + "»", "чем и когда проверено"
	for mark, want := range map[string]bool{readyTo: true, pendingTo: false} {
		got := newTalk(t, firstOf(callClaim)).stop(mark, "Маша", callClaim, false)
		if !got.Block || !strings.Contains(got.Reason, source) || strings.Contains(got.Reason, green) != want {
			t.Errorf("%s: %+v", mark, got)
		}
	}
}

// Источник стоит в самом предложении: ответ не возвращён, и рамка не красная,
// даже когда судья источник не засчитал
func TestStopSourceBesideFrame(t *testing.T) {
	s := newTalk(t, firstOf(callClaim))
	if got := s.stop(readyTo, "Маша", callClaim+": https://example.com/calls/7#t12", false); got.Block {
		t.Fatalf("%+v", got)
	}
	s.frame(MarkPassed)
}

// Время встречи в проверенном тексте верно: возврат просит ту же пометку, и
// ответ с ней второй раз из-за времени не возвращается
func TestStopLateInReadyTextAsksForGreenMark(t *testing.T) {
	const green = "ПРОВЕРЕНО БЕЗ ПРАВОК: Маша"
	for mark, want := range map[string]bool{readyTo: true, pendingTo: false} {
		s := newTalk(t, firstOf())
		s.hook.LateMarks = lateAt("на 13:42")
		if got := s.stop(mark, "Маша", "Встреча сегодня на 13:42", false); !got.Block || strings.Contains(got.Reason, green) != want {
			t.Errorf("%s: %+v", mark, got)
		}
		for answer, block := range map[string]bool{
			"Это время встречи, на 13:42.\n\n**" + green + "**\nПроверил: `" + reviewID + "`": false,
			"Это время встречи, на 13:42.\nТесты прошли.\n**" + green + "**":                  true,
		} {
			if got := s.hook.Stop(context.Background(), StopEvent{SessionID: "s1", LastMessage: answer, StopHookActive: true}); got.Block != block {
				t.Errorf("%q: %+v", answer, got)
			}
		}
	}
}
