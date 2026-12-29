package claimcheck

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	callClaim = "Олег на встрече просил проверить форму"
	pendingTo = "**ЧЕРНОВИК, НА ПРОВЕРКЕ: "
	readyTo   = "**ТЕКСТ ПРОВЕРЕН: "
	reviewID  = "a123456789abcdef0"
)

// talk — ответы одной сессии подряд
type talk struct {
	t       *testing.T
	hook    Hook
	session string
	// review — номер под «Проверил»; пусто — reviewID
	review string
	before []any
}

func (s *talk) stop(mark, to, text string, active bool) Outcome {
	s.t.Helper()
	answer := mark + to + "**\n\n`" + text + "`"
	if mark == readyTo {
		answer += "\n\nПроверил: `" + cmp.Or(s.review, reviewID) + "`"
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
	// Новая фраза судится вместе с соседней, а пропущенную раньше судья не видит
	got := s.stop(readyTo, "Маша", callClaim+". Глянешь? Пётр уже согласовал.", false)
	if got.Block || strings.Contains(judge.body, `"answer":"`+callClaim) || !strings.Contains(judge.body, "Пётр уже согласовал") {
		t.Fatalf("%+v %s", got, judge.body)
	}
	judge.reply = firstOf("Пётр уже выкатил").reply
	if got := s.stop(readyTo, "Маша", callClaim+". Глянешь? Пётр уже выкатил.", false); !got.Block {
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
	s.before = []any{notice("a99999999999", "2026-01-01T00:00:20Z", "Чужой отчёт."), notice(reviewID+"0", "2026-01-01T00:00:21Z", "Номер длиннее.")}
	s.stop(readyTo, "Иван", callClaim, false)
	if got := reports(); len(got) != 0 {
		t.Fatalf("foreign reviews %+v", got)
	}
}

// Рамку «ТЕКСТ ПРОВЕРЕН» после возврата зеленит пометка, и возврат её просит;
// черновик ещё проверяют, и у него возврат просит только источник
func TestStopReturnAsksForGreenMark(t *testing.T) {
	const green, source = "«ПОДТВЕРДИЛОСЬ: <чем и когда проверено>»", "чем и когда проверено"
	for mark, want := range map[string]bool{readyTo: true, pendingTo: false} {
		got := newTalk(t, firstOf(callClaim)).stop(mark, "Маша", callClaim, false)
		if !got.Block || !strings.Contains(got.Reason, source) || strings.Contains(got.Reason, green) != want {
			t.Errorf("%s: %+v", mark, got)
		}
	}
}

// Проверенных текстов два: возврат просит одну строку на все, без адресатов и
// номеров, — иначе служебный список вытесняет с экрана сам ответ
func TestGreenAskIsOneLine(t *testing.T) {
	id := "\nПроверил: " + reviewID + "\n"
	got := GreenAsk("ТЕКСТ ПРОВЕРЕН: Маша\nодин" + id + "ТЕКСТ ПРОВЕРЕН: Олег\nдва" + id + "ТЕКСТ ПРОВЕРЕН: Пётр\nбез номера\nЧЕРНОВИК, НА ПРОВЕРКЕ: Анна\nтри")
	if strings.Count(got, "ПОДТВЕРДИЛОСЬ") != 1 || strings.Contains(got, "Маша") || strings.Contains(got, reviewID) {
		t.Errorf("просьба не об одной строке: %s", got)
	}
	if got := GreenAsk("ТЕКСТ ПРОВЕРЕН: Пётр\nбез номера"); got != "" {
		t.Errorf("просьба о тексте без номера проверки: %s", got)
	}
	if got := GreenAsk("Готово."); got != "" {
		t.Errorf("просьба без текста: %s", got)
	}
}

// Время встречи в проверенном тексте верно: возврат просит ту же строку, и
// ответ с ней второй раз из-за времени не возвращается
func TestStopLateInReadyTextAsksForGreenMark(t *testing.T) {
	const green = "«ПОДТВЕРДИЛОСЬ:»"
	for mark, want := range map[string]bool{readyTo: true, pendingTo: false} {
		s := newTalk(t, firstOf())
		s.hook.LateMarks = lateAt("на 13:42")
		if got := s.stop(mark, "Маша", "Встреча сегодня на 13:42", false); !got.Block || strings.Contains(got.Reason, green) != want {
			t.Errorf("%s: %+v", mark, got)
		}
		for answer, block := range map[string]bool{
			"ПОДТВЕРДИЛОСЬ: это время встречи, на 13:42.":                                                  false,
			"Это время встречи, на 13:42.\n\n**ПРОВЕРЕНО БЕЗ ПРАВОК: Маша**\nПроверил: `" + reviewID + "`": false,
			"ПОДТВЕРДИЛОСЬ: это время встречи, на 13:42.\nТесты прошли.":                                   true,
		} {
			if got := s.hook.Stop(context.Background(), StopEvent{SessionID: "s1", LastMessage: answer, StopHookActive: true}); got.Block != block {
				t.Errorf("%q: %+v", answer, got)
			}
		}
	}
}

// Факт, который опирается на изменённое начало текста, судится снова
func TestStopMemoryKeepsContext(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	s.stop(pendingTo, "Маша", "Речь о форме А. Срок — среда. Она согласована.", false)
	judge.reply = firstOf("Она согласована").reply
	if got := s.stop(readyTo, "Маша", "Речь о форме Б. Срок — среда. Она согласована.", false); !got.Block {
		t.Fatalf("claim about another form hidden: %+v", got)
	}
}

// Источник рядом с первым утверждением не делает пропущенным второе: до него
// судья не дошёл
func TestStopSourcedClaimDoesNotSettleRest(t *testing.T) {
	const text = "Олег подтвердил встречу: https://example.com/meeting/7. Пётр уже уволился."
	s := newTalk(t, firstOf("Олег подтвердил встречу", "Пётр уже уволился"))
	if got := s.stop(pendingTo, "Маша", text, false); got.Block {
		t.Fatalf("%+v", got)
	}
	s.hook.Judge = firstOf("Пётр уже уволился")
	if got := s.stop(readyTo, "Маша", text, false); !got.Block {
		t.Fatalf("unjudged claim settled: %+v", got)
	}
}

// Первый отчёт бывает за тысячи записей до ответа и до сжатия беседы, а после
// него — много отчётов о правках: судья получает все
func TestReviewReportsWholeSession(t *testing.T) {
	notice := func(report string) any {
		return map[string]any{"type": "attachment", "timestamp": "2026-01-01T00:00:10Z", "attachment": map[string]any{"type": "queued_command", "commandMode": "task-notification",
			"prompt": "<task-notification>\n<task-id>" + reviewID + "</task-id>\n<result>" + report + "</result>\n</task-notification>"}}
	}
	events := []any{notice("Просьба верна, реплика 10:39:23."), map[string]any{"type": "system", "subtype": "compact_boundary"}}
	for range 5000 {
		events = append(events, ev("assistant", "2026-01-01T00:00:20Z", []any{map[string]any{"type": "text", "text": "работаю, " + reviewID}}))
	}
	for range 11 {
		events = append(events, notice(strings.Repeat("Правка верна. ", 400)))
	}
	got, err := Hook{}.reviewReports(context.Background(), fixture(t, events...), []string{reviewID}, answerWords(callClaim))
	if err != nil || len(got) != 12 || !strings.Contains(got[0].Report, "10:39:23") {
		t.Fatalf("%d reports, err %v", len(got), err)
	}
	size := 0
	for _, r := range got {
		size += len([]rune(r.Report))
	}
	if size > reviewsLimit {
		t.Fatalf("%d runes of reports, limit %d", size, reviewsLimit)
	}
}

// Текст проверял боец worker: судья получает итог каждого его захода по номеру
// задачи, полному или коротким «дата-время»
func TestStopJudgeSeesWorkerReports(t *testing.T) {
	message := func(phase, text string) string {
		line, err := json.Marshal(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "phase": phase, "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		return string(line) + "\n"
	}
	dir := t.TempDir()
	write := func(id, name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const id = "1111-1215-ask-проверка.md"
	write(id, "att1.jsonl", message("commentary", "Сверю с перепиской.")+message("final_answer", "Просьба верна, реплика 10:39:23."))
	write(id, "att2.jsonl", message("final_answer", "Отправлять как есть."))
	write(id, "att3.jsonl", message("commentary", "Смотрю ещё раз."))
	write("1111-1215-ask-проверка.md-2", "att1.jsonl", message("final_answer", "Чужой отчёт."))
	write("1111-1300-first", "att1.jsonl", message("final_answer", "Чужой отчёт."))
	write("1111-1300-second", "att1.jsonl", message("final_answer", "Чужой отчёт."))
	write("1111-1400-only", "att1.jsonl", message("final_answer", "Просьба верна."))
	write("1111-1600-ask-one", "att1.jsonl", message("final_answer", "Чужой отчёт."))
	for review, want := range map[string][]string{
		id:                {"Просьба верна, реплика 10:39:23.", "Отправлять как есть."},
		"1111-1400":       {"Просьба верна."},
		"1111-1300":       nil, // два бойца в одну минуту: чей отчёт, неизвестно
		"1111-1500-never": nil,
		"1111-1400-on":    nil,
		"1111-1600-ask":   nil, // начало номера другого бойца, а не короткий номер
	} {
		judge := firstOf()
		s := newTalk(t, judge)
		s.hook.WorkerDir, s.review = dir, review
		s.stop(readyTo, "Маша", callClaim, false)
		var in Input
		if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range in.Reviews {
			got = append(got, r.Report)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", review, got, want)
		}
	}
}

// Вводная фраза говорит о том, что после неё: другое продолжение — судится и она
func TestStopMemoryKeepsNextPhrase(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	s.stop(pendingTo, "Маша", "Привет. Согласовано следующее. Выкатка на тест.", false)
	s.stop(readyTo, "Маша", "Привет. Согласовано следующее. Выкатка на прод.", false)
	if !strings.Contains(judge.body, "Согласовано следующее") {
		t.Fatalf("intro of another list hidden: %s", judge.body)
	}
}

// Черновик, который не удалось проверить, стирает память прежнего, и когда он в
// ответе не один
func TestStopFailedDraftForgetsOld(t *testing.T) {
	one := pendingTo + "Маша**\n\n`" + callClaim + "`"
	for _, answer := range []string{one, one + "\n\n" + pendingTo + "Иван**\n\n`Привет`"} {
		s := newTalk(t, firstOf())
		s.stop(pendingTo, "Маша", callClaim, false)
		s.hook.Stop(context.Background(), StopEvent{SessionID: s.session, TranscriptPath: filepath.Join(t.TempDir(), "none.jsonl"),
			LastMessage: answer, Draft: FindDraft(answer).Text})
		s.hook.Judge = firstOf(callClaim)
		if got := s.stop(readyTo, "Маша", callClaim, false); !got.Block {
			t.Errorf("memory survived an unchecked draft %q: %+v", answer, got)
		}
	}
}

// Битая строка с номером проверяющего — ошибка, но отчёт из целой строки есть;
// недописанный конец файла — не ошибка
func TestReviewReportsBrokenLine(t *testing.T) {
	good := `{"type":"attachment","timestamp":"2026-01-01T00:00:10Z","attachment":{"type":"queued_command","commandMode":"task-notification","prompt":"<task-id>` + reviewID + `</task-id> верно"}}` + "\n"
	for tail, broken := range map[string]bool{`{"type": "` + reviewID + "\n": true, `{"type": "` + reviewID: false} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(good+tail), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := Hook{}.reviewReports(context.Background(), path, []string{reviewID}, nil)
		if len(got) != 1 || (err != nil) != broken {
			t.Errorf("tail %q: %d reports, err %v", tail, len(got), err)
		}
	}
}
