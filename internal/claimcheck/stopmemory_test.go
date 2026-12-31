package claimcheck

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
// второй текст рядом судятся заново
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
	const longClaim = callClaim + ", договорились прислать замечания завтра"
	// Факты сверял другой агент, под текстом стоит номер последнего
	s.before = []any{
		notice("a88888888888", "2026-01-01T00:00:10Z", "Текст «"+longClaim+"»: реплика 10:39:23."),
		notice("a99999999999", "2026-01-01T00:00:20Z", "Чужой отчёт: релиз 5.6 готов, сборка зелёная."),
		notice(reviewID, "2026-01-01T00:00:30Z", "Отправлять как есть."),
	}
	s.stop(readyTo, "Маша**\n\n`Другой текст: перенос созвона, время уточняем завтра утром`\n\n"+readyTo+"Анна", longClaim, false)
	if got := reports(); len(got) != 2 || got[0].ID != "a88888888888" || got[1].ID != reviewID {
		t.Fatalf("reviews by another agent %+v", got)
	}
	// Номера, которого в сессии не было, судья не получит
	s.before = []any{notice("a99999999999", "2026-01-01T00:00:20Z", "Чужой отчёт."), notice(reviewID+"0", "2026-01-01T00:00:21Z", "Номер длиннее.")}
	s.stop(readyTo, "Иван", callClaim, false)
	if got := reports(); len(got) != 0 {
		t.Fatalf("foreign reviews %+v", got)
	}
}

// Начало номера суб-агента сверка строк и судья понимают одинаково: годится, пока
// суб-агент с ним один
func TestShortSubagentIDIsOneForBothChecks(t *testing.T) {
	const short = "a1234567"
	// Записи с самим номером short хватает, чтобы более длинный под него не подошёл
	for name, want := range map[string]struct{ missing, reports int }{"": {0, 1}, "a1234567fedcba098": {1, 0}, short: {0, 0}} {
		path := fixture(t, map[string]any{"type": "attachment", "timestamp": "2026-01-01T00:00:10Z", "attachment": map[string]any{
			"type": "queued_command", "commandMode": "task-notification", "prompt": "<task-id>" + reviewID + "</task-id> Отправлять как есть."}})
		for session, id := range map[string]string{"s0": reviewID, "s1": reviewID, "s2": name} {
			if id == "" {
				continue
			}
			file := filepath.Join(filepath.Dir(path), session, "subagents", "agent-"+id+".jsonl")
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(`{"text":"Привет, форма готова"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		h, found := stopHook(t, firstOf()), FindDraft(strings.Replace(ready("Маша", "Привет, форма готова"), reviewID, short, 1))
		unseen, missing, err := h.UnseenLines(context.Background(), path, found)
		if err != nil || len(unseen) != 0 || len(missing) != want.missing {
			t.Errorf("another %q: unseen %q, missing %q, err %v", name, unseen, missing, err)
		}
		got, err := h.reviewReports(context.Background(), path, found, nil)
		if err != nil || len(got) != want.reports {
			t.Errorf("another %q: reports %+v, err %v, want %d", name, got, err, want.reports)
		}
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

// Источник рядом с первым утверждением не делает пропущенным второе: судья смотрит
// остаток сразу
func TestStopSourcedClaimDoesNotSettleRest(t *testing.T) {
	const text = "Олег подтвердил встречу: https://example.com/meeting/7. Пётр уже уволился."
	s := newTalk(t, firstOf("Олег подтвердил встречу", "Пётр уже уволился"))
	for _, mark := range []string{pendingTo, readyTo} {
		if got := s.stop(mark, "Маша", text, false); !got.Block || !strings.Contains(got.Reason, "«Пётр уже уволился»") {
			t.Fatalf("%s: unjudged claim settled: %+v", mark, got)
		}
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
	got, err := Hook{}.reviewReports(context.Background(), fixture(t, events...), Draft{Reviews: []string{reviewID}}, answerWords(callClaim))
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
	write("1111-1800-blank", "att1.jsonl", message("final_answer", "Просьба верна.")+message("final_answer", ""))
	write("1111-1700-cut", "att1.jsonl", `{"type":"item.started","item":{"type":"agent_message","text":"Ещё не ответ."}}`+"\n")
	for review, want := range map[string][]string{
		id:                {"Просьба верна, реплика 10:39:23.", "Отправлять как есть."},
		"1111-1400":       {"Просьба верна."},
		"1111-1300":       nil, // два бойца в одну минуту: чей отчёт, неизвестно
		"1111-1500-never": nil,
		"1111-1400-on":    nil,
		"1111-1600-ask":   nil,                // начало номера другого бойца, а не короткий номер
		"1111-1700-cut":   nil,                // сообщение начато, но не закончено
		"1111-1800-blank": {"Просьба верна."}, // пустое сообщение в конце не стирает ответ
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
		got, err := Hook{}.reviewReports(context.Background(), path, Draft{Reviews: []string{reviewID}}, nil)
		if len(got) != 1 || (err != nil) != broken {
			t.Errorf("tail %q: %d reports, err %v", tail, len(got), err)
		}
	}
}

// Текстов в ответе несколько: память у каждого своя. Пропущенные заново не
// судятся, новая фраза судится, адресат узнаётся и без уточнения
func TestStopMemoryOfSeveralTexts(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	both := func(to string) string {
		return "Маша" + to + "**\n\n`Привет`\n\nПроверил: " + reviewID + "\n\n" + readyTo + "Олег"
	}
	s.stop(readyTo, both(", личный чат"), callClaim, false)
	judge.reply = firstOf(callClaim).reply
	calls := judge.calls
	if got := s.stop(readyTo, both(""), callClaim, false); got.Block || judge.calls != calls {
		t.Fatalf("%+v, judge calls %d, want %d", got, judge.calls, calls)
	}
	s.stop(readyTo, both(""), callClaim+". Пётр уволился", false)
	// Второй вызов — об остатке без названной фразы
	if judge.calls != calls+2 || strings.Contains(judge.body, "Привет") || !strings.Contains(judge.body, "Пётр уволился") {
		t.Fatalf("judge calls %d, body %s", judge.calls, judge.body)
	}
	// У адресата два текста: который из них прежний, не узнать
	if got := s.stop(readyTo, "Олег**\n\n`Привет`\n\n"+readyTo+"Олег", callClaim, false); !got.Block {
		t.Fatalf("not judged: %+v", got)
	}
}

// Возврат проверенных текстов подтверждён: без правок они второй раз не
// возвращаются, с правкой — судятся
func TestStopUpheldTextsNotReturnedAgain(t *testing.T) {
	const both = "Маша**\n\n`Пётр уже согласовал`\n\nПроверил: " + reviewID + "\n\n" + readyTo + "Олег"
	for name, c := range map[string]struct {
		mark, reply, text string
		block             bool
	}{
		"подтвердилось":          {readyTo, "ПОДТВЕРДИЛОСЬ: звонок в 12:05", callClaim, false},
		"новая фраза":            {readyTo, "ПОДТВЕРДИЛОСЬ: звонок в 12:05", callClaim + ". Пётр уже согласовал", true},
		"не подтвердилось":       {readyTo, "Проверить нечем", callClaim, true},
		"исправлен в том же":     {readyTo, "ПОДТВЕРДИЛОСЬ: первый\n\n" + pendingTo + "Олег**\n\n`" + callClaim + "`", callClaim, true},
		"свежий агент не прошёл": {pendingTo, "ПОДТВЕРДИЛОСЬ: звонок в 12:05", callClaim, true},
	} {
		t.Run(name, func(t *testing.T) {
			judge := firstOf(callClaim)
			s := newTalk(t, judge)
			got := s.stop(c.mark, both, callClaim, false)
			if !got.Block {
				t.Fatalf("%+v", got)
			}
			if err := s.hook.StoreReply("s1", c.reply); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(c.reply, pendingTo) {
				s.stop(pendingTo, "Олег", callClaim, true)
			}
			judge.reply = firstOf(callClaim, "Пётр уже согласовал").reply
			if got := s.stop(readyTo, both, c.text, false); got.Block != c.block {
				t.Errorf("%+v, want block %v", got, c.block)
			}
		})
	}
}

// Слова судьи находятся в тексте, даже когда знаки в них другие
func TestLocateFoldsSigns(t *testing.T) {
	const text = "Привет! Тест - это «всё ещё» проверка."
	for claim, want := range map[string]string{
		"Тест — это \"все ещё\" проверка": "Тест - это «всё ещё» проверка",
		"Привет":  "Привет",
		"Релиз":   "",
		" ":       "",
		"Приветы": "",
	} {
		at, size := locate(text, claim)
		if got := text[at : at+size]; got != want {
			t.Errorf("locate(%q) = %q, want %q", claim, got, want)
		}
	}
}

const otherClaim = "Пётр уже согласовал"

// twoClaims — тексты Маше и Олегу, в каждом по факту без проверки
func (s *talk) twoClaims() Outcome {
	return s.stop(readyTo, "Маша**\n\n`"+otherClaim+"`\n\nПроверил: "+reviewID+"\n\n"+readyTo+"Олег", callClaim, false)
}

// Возврат называет сомнительные утверждения всех текстов сразу, с адресатами
func TestStopNamesEveryClaim(t *testing.T) {
	judge := firstOf(otherClaim, callClaim)
	s := newTalk(t, judge)
	got := s.twoClaims()
	if !got.Block || !strings.Contains(got.Reason, "1. «"+otherClaim) || !strings.Contains(got.Reason, "2. «"+callClaim) {
		t.Fatalf("%+v", got)
	}
	mark, err := ReadStopMark(s.hook.StateDir, s.session, time.Unix(0, 0))
	if err != nil || mark.Kind != MarkReturned || mark.Partial || len(mark.Facts) != 2 ||
		!slices.Equal(mark.Facts[0].To, []string{"Маша"}) || !slices.Equal(mark.Facts[1].To, []string{"Олег"}) {
		t.Fatalf("mark %+v, err %v", mark, err)
	}
}

// После подтверждения не всех утверждений остальные из сверки не выпадают
func TestStopConfirmsOnlyNamedClaims(t *testing.T) {
	for name, c := range map[string]struct {
		reply       string
		masha, oleg bool // вернут ли текст снова
	}{
		"первое":            {"ПОДТВЕРДИЛОСЬ: 1 — письмо в 12:05", false, true},
		"оба по строке":     {"ПОДТВЕРДИЛОСЬ: 1 — письмо\nПОДТВЕРДИЛОСЬ: 2 — журнал", false, false},
		"оба в одной":       {"ПОДТВЕРДИЛОСЬ: 1 и 2 — письмо", false, false},
		"без номера":        {"ПОДТВЕРДИЛОСЬ: письмо в 12:05", true, true},
		"время — не номер":  {"ПОДТВЕРДИЛОСЬ: 1:05 письмо", true, true},
		"первое исправлено": {pendingTo + "Маша**\n\n`Пётр ещё думает`\n\nПОДТВЕРДИЛОСЬ: 2 — журнал", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			judge := firstOf(otherClaim, callClaim)
			s := newTalk(t, judge)
			s.twoClaims()
			if err := s.hook.StoreReply("s1", c.reply); err != nil {
				t.Fatal(err)
			}
			if got := s.stop(readyTo, "Маша", otherClaim, false); got.Block != c.masha {
				t.Errorf("Маша: block %v, want %v", got.Block, c.masha)
			}
			if got := s.stop(readyTo, "Олег", callClaim, false); got.Block != c.oleg {
				t.Errorf("Олег: block %v, want %v", got.Block, c.oleg)
			}
		})
	}
}

// Сверка остановилась на полпути: подтверждение снимает только названное
func TestStopPartialCheckKeepsRest(t *testing.T) {
	first := firstOf(otherClaim, callClaim)
	calls := 0
	judge := &outboundJudge{reply: func(answer string) string {
		if calls++; calls == 2 {
			return "сбой"
		}
		return first.reply(answer)
	}}
	s := newTalk(t, judge)
	if got := s.twoClaims(); !got.Block || strings.Contains(got.Reason, callClaim) || !strings.Contains(got.Reason, "ещё не сверено") {
		t.Fatalf("%+v", got)
	}
	if mark, err := ReadStopMark(s.hook.StateDir, s.session, time.Unix(0, 0)); err != nil || !mark.Partial || len(mark.Facts) != 1 {
		t.Fatalf("mark %+v, err %v", mark, err)
	}
	if err := s.hook.StoreReply("s1", "ПОДТВЕРДИЛОСЬ: письмо в 12:05"); err != nil {
		t.Fatal(err)
	}
	if got := s.twoClaims(); !got.Block || strings.Contains(got.Reason, otherClaim) || !strings.Contains(got.Reason, callClaim) {
		t.Fatalf("%+v", got)
	}
}

// Ход прервали до ответа на возврат: подтверждение следующего хода — о другом
func TestStopConfirmBelongsToItsTurn(t *testing.T) {
	s := newTalk(t, firstOf(callClaim))
	s.stop(readyTo, "Маша", callClaim, false)
	s.stop(readyTo, "Иван", "Оценка: три дня", false)
	if err := s.hook.StoreReply("s1", "ПОДТВЕРДИЛОСЬ: оценка в силе"); err != nil {
		t.Fatal(err)
	}
	if got := s.stop(readyTo, "Маша", callClaim, false); !got.Block {
		t.Fatalf("never confirmed, passed: %+v", got)
	}
}

// Одно имя с разными уточнениями — разные люди, без уточнения — тот же
func TestStopMemoryKeepsQualifier(t *testing.T) {
	for to, block := range map[string]bool{"Иван (поддержка)": true, "Иван (бухгалтерия)": false, "Иван": false} {
		judge := firstOf()
		s := newTalk(t, judge)
		s.stop(readyTo, "Иван (бухгалтерия)", callClaim, false)
		judge.reply = firstOf(callClaim).reply
		if got := s.stop(readyTo, to, callClaim, false); got.Block != block {
			t.Errorf("%s: block %v, want %v", to, got.Block, block)
		}
	}
}

// Текст, в котором судья ничего не нашёл, в силе и без подтверждения: возврат был о
// другом
func TestStopCleanTextNeedsNoConfirm(t *testing.T) {
	judge := firstOf(otherClaim)
	s := newTalk(t, judge)
	if got := s.twoClaims(); !got.Block {
		t.Fatalf("%+v", got)
	}
	if err := s.hook.StoreReply("s1", "Проверить нечем"); err != nil {
		t.Fatal(err)
	}
	judge.reply = firstOf(otherClaim, callClaim).reply
	if got := s.stop(readyTo, "Олег", callClaim, false); got.Block {
		t.Errorf("clean text returned: %+v", got)
	}
	if got := s.stop(readyTo, "Маша", otherClaim, false); !got.Block {
		t.Errorf("never confirmed, passed: %+v", got)
	}
}

// Черновик сверяется весь: после «без правок» его рамка зеленеет без новой сверки
func TestStopDraftNamesEveryClaim(t *testing.T) {
	s := newTalk(t, firstOf(otherClaim, callClaim))
	got := s.stop(pendingTo, "Маша", otherClaim+". "+callClaim, false)
	if !got.Block || !strings.Contains(got.Reason, otherClaim) || !strings.Contains(got.Reason, callClaim) {
		t.Fatalf("%+v", got)
	}
}

// Пределом вызовов сверка оборвана: ответ не вернули, но и сверенным он не считается
func TestStopPartialWithoutFactsNotVerified(t *testing.T) {
	var claims, lines []string
	for i := range factsLimit + 1 {
		claims = append(claims, fmt.Sprintf("Встреча %c согласована", 'А'+rune(i)))
		lines = append(lines, claims[i]+": https://example.com/meeting/7.")
	}
	s := newTalk(t, firstOf(claims...))
	if got := s.stop(readyTo, "Маша", strings.Join(lines, " "), false); got.Block {
		t.Fatalf("%+v", got)
	}
	if mark, err := ReadStopMark(s.hook.StateDir, s.session, time.Unix(0, 0)); err != nil || mark.Kind != MarkFailed {
		t.Fatalf("mark %+v, err %v", mark, err)
	}
}

// Имя без уточнения между двумя разными людьми память между ними не переносит
func TestStopMemoryKeepsQualifierThroughBareName(t *testing.T) {
	judge := firstOf()
	s := newTalk(t, judge)
	s.stop(readyTo, "Иван (бухгалтерия)", callClaim, false)
	s.stop(readyTo, "Иван", callClaim+". Привет", false)
	judge.reply = firstOf(callClaim).reply
	if got := s.stop(readyTo, "Иван (поддержка)", callClaim+". Привет", false); !got.Block {
		t.Fatalf("%+v", got)
	}
}

// Новый черновик без адресата исправляет единственное утверждение возврата: прежний
// текст не в силе
func TestStopUnnamedDraftReplacesText(t *testing.T) {
	s := newTalk(t, firstOf(callClaim))
	s.stop(readyTo, "Маша", callClaim, false)
	reply := "ПОДТВЕРДИЛОСЬ: звонок\n\n**ЧЕРНОВИК, НА ПРОВЕРКЕ**\n\n`Пётр ещё думает`"
	if err := s.hook.StoreReply("s1", reply); err != nil {
		t.Fatal(err)
	}
	if got := s.stop(readyTo, "Маша", callClaim, false); !got.Block {
		t.Fatalf("%+v", got)
	}
}

func TestFactNumbers(t *testing.T) {
	for line, want := range map[string][]int{
		"ПОДТВЕРДИЛОСЬ: №1 — письмо":       {1},
		"ПОДТВЕРДИЛОСЬ: 1–3 — письмо":      {1, 2, 3},
		"ПОДТВЕРДИЛОСЬ: 1, 2 и 4 — журнал": {1, 2, 4},
		"1. ПОДТВЕРДИЛОСЬ: письмо":         {1},
		"ПОДТВЕРДИЛОСЬ: 1:05 письмо":       nil,
		"ПОДТВЕРДИЛОСЬ: письмо в 12:05":    nil,
	} {
		marks := FindDraft(line).Marks
		if len(marks) != 1 || !slices.Equal(marks[0].Facts, want) {
			t.Errorf("%q: %+v, want %v", line, marks, want)
		}
	}
}
