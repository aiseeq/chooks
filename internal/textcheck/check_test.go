package textcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

const (
	reviewID = "a123456789abcdef0"
	claim    = "Олег на встрече просил проверить форму"
	letter   = "**ТЕКСТ ПРОВЕРЕН: Маша**\n\n`" + claim + ". Глянешь?`\n\nПроверил: `" + reviewID + "`"
)

// stubJudge называет claim, пока он есть во входе
type stubJudge struct {
	calls int
	// claims — что ещё назвать, если это есть во входе
	claims []string
	fail   error
}

func (*stubJudge) Model() string { return "stub" }

func (j *stubJudge) Ask(_ context.Context, _, body string) (string, questioncheck.Usage, error) {
	j.calls++
	if j.fail != nil {
		return "", questioncheck.Usage{}, j.fail
	}
	var in struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		return "", questioncheck.Usage{}, fmt.Errorf("judge input: %w", err)
	}
	final := ""
	if strings.Contains(in.Answer, claim) {
		final = claim
	}
	for _, one := range j.claims {
		if final == "" && strings.Contains(in.Answer, one) {
			final = one
		}
	}
	out, err := json.Marshal(map[string]any{"final": final, "sourced": false, "marked": false, "evidence": "запись встречи"})
	return string(out), questioncheck.Usage{}, err
}

func newCheck(t *testing.T, seen string) (Check, *stubJudge) {
	t.Helper()
	root := t.TempDir()
	write := func(path string, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	transcript := filepath.Join(root, "project", "s1.jsonl")
	write(transcript, map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:00Z", "message": map[string]any{"content": "напиши Маше"}})
	write(filepath.Join(root, "project", "s1", "subagents", "agent-"+reviewID+".jsonl"), map[string]any{"message": map[string]any{"content": seen}})
	judge := &stubJudge{}
	return Check{
		Hook: claimcheck.Hook{Judge: judge, Prompt: claimcheck.PromptOutbound, StateDir: filepath.Join(root, "state"), SlotDir: filepath.Join(root, "run"),
			Budget: 10 * time.Second, SlotPoll: 10 * time.Millisecond, Warn: func(string, ...any) {}},
		Session: "s1", Transcript: transcript, Now: time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC),
		Sent: func(string) ([]string, error) { return nil, nil },
	}, judge
}

func (c Check) must(t *testing.T, answer string, confirmed ...string) Report {
	t.Helper()
	report, err := c.Run(context.Background(), answer, confirmed)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func (c Check) isPassed(t *testing.T, answer string) bool {
	t.Helper()
	passed, err := claimcheck.ReadPassed(c.Hook.StateDir, c.Session)
	if err != nil {
		t.Fatal(err)
	}
	found, err := claimcheck.ReadyDraft(answer)
	if err != nil {
		t.Fatal(err)
	}
	return !passed.At("Маша", found.Copies()[0].Text).IsZero()
}

func TestCleanTextPasses(t *testing.T) {
	c, _ := newCheck(t, "Форма готова, глянешь её сегодня?")
	answer := strings.Replace(letter, claim+". Глянешь?", "Форма готова, глянешь её сегодня?", 1)
	if r := c.must(t, answer); !r.IsPassed() || !c.isPassed(t, answer) {
		t.Fatalf("%+v", r)
	}
}

// Все виды замечаний — одним списком, факты первыми; подтверждены все — текст
// прошёл без нового вызова судьи
func TestFindingsInOneListThenConfirmed(t *testing.T) {
	c, judge := newCheck(t, "другой текст")
	c.Sent = func(string) ([]string, error) { return []string{"Похоже на отправленное"}, nil }
	c.Hook.LateMarks = func(string, time.Time) ([]claimcheck.TimeMark, error) {
		return []claimcheck.TimeMark{{Text: "на 05:40", AheadS: 3600}}, nil
	}
	r := c.must(t, letter)
	if len(r.Findings) != 4 || !r.Findings[0].IsFact || c.isPassed(t, letter) {
		t.Fatalf("%+v", r)
	}
	if _, err := c.Run(context.Background(), letter, []string{"1 — запись встречи", "2 — срок"}); err == nil || !strings.Contains(err.Error(), "3, 4") {
		t.Fatalf("not all confirmed: %v", err)
	}
	calls := judge.calls
	r = c.must(t, letter, "1 — запись встречи", "2 — срок", "3 — другое письмо", "4 — оформление")
	if !r.IsPassed() || judge.calls != calls || !c.isPassed(t, letter) {
		t.Fatalf("%+v, judge calls %d, want %d", r, judge.calls, calls)
	}
}

// Подтверждение относится к тому файлу, к которому были замечания
func TestConfirmOtherFileFails(t *testing.T) {
	c, _ := newCheck(t, claim+". Глянешь?")
	c.must(t, letter)
	changed := strings.Replace(letter, "Глянешь?", "Глянешь сегодня?", 1)
	if _, err := c.Run(context.Background(), changed, []string{"1 — запись встречи"}); err == nil || c.isPassed(t, changed) {
		t.Fatalf("confirmed a changed file: %v", err)
	}
}

// Проверка не до конца допуска не даёт: после подтверждения остаток сверяется снова
func TestPartialIsJudgedAgain(t *testing.T) {
	c, judge := newCheck(t, claim+". Глянешь?")
	if err := c.store(&pending{Key: contentKey(letter), Report: Report{Partial: true, Findings: []Finding{{Text: "время"}}}}); err != nil {
		t.Fatal(err)
	}
	if r := c.must(t, letter, "1 — срок"); r.IsPassed() || judge.calls == 0 || c.isPassed(t, letter) {
		t.Fatalf("%+v", r)
	}
}

// Допуск снимает вопрос о прежних сообщениях: не сверено с ними — агент сверяет сам
func TestSentFailureIsFinding(t *testing.T) {
	c, _ := newCheck(t, claim+". Глянешь?")
	c.Sent = func(string) ([]string, error) {
		return []string{"Похоже на отправленное"}, errors.New("нет кэша")
	}
	r := c.must(t, letter)
	if len(r.Findings) != 3 || !strings.Contains(r.Message(), "2. С отправленным сверено не полностью: нет кэша") {
		t.Fatalf("%s", r.Message())
	}
}

// Судья не ответил — ни допуска, ни замечаний, которые можно подтвердить
func TestJudgeFailureGivesNoPass(t *testing.T) {
	c, judge := newCheck(t, claim+". Глянешь?")
	judge.fail = errors.New("нет связи")
	for _, confirmed := range [][]string{nil, {"1 — запись встречи"}} {
		if _, err := c.Run(context.Background(), letter, confirmed); err == nil || c.isPassed(t, letter) {
			t.Fatalf("confirmed %q: %v", confirmed, err)
		}
	}
}

// Записи агента с таким номером нет — его могли и не звать
func TestUnknownReviewerIsFinding(t *testing.T) {
	c, _ := newCheck(t, claim+". Глянешь?")
	answer := strings.Replace(letter, reviewID, "a99999999abcdef00", 1)
	if r := c.must(t, answer); len(r.Findings) != 2 || !strings.Contains(r.Message(), "a99999999abcdef00") {
		t.Fatalf("%s", r.Message())
	}
}

// Утверждений с источником больше, чем вызовов судьи: сверено не всё, и это
// замечание, а не допуск
func TestPartialWithoutFactsIsFinding(t *testing.T) {
	var claims []string
	for _, what := range []string{"забор", "крыша", "крыльцо", "сарай", "колодец", "погреб", "веранда"} {
		claims = append(claims, "По словам Олега, "+what+" уже в порядке.")
	}
	text := strings.Join(claims, " ")
	c, judge := newCheck(t, text)
	judge.claims = claims
	answer := strings.Replace(letter, claim+". Глянешь?", text, 1)
	r := c.must(t, answer)
	if len(r.Findings) != 1 || r.Findings[0].IsFact || !strings.Contains(r.Findings[0].Text, "не весь текст") || c.isPassed(t, answer) {
		t.Fatalf("%+v, judge calls %d", r, judge.calls)
	}
}

// Допуск — от времени сверки с отправленным, а не подтверждения: между ними текст
// могли отправить
func TestPassedSinceFirstRun(t *testing.T) {
	c, _ := newCheck(t, claim+". Глянешь?")
	c.must(t, letter)
	first := c.Now
	c.Now = first.Add(time.Hour)
	c.must(t, letter, "1 — запись встречи")
	passed, err := claimcheck.ReadPassed(c.Hook.StateDir, c.Session)
	if err != nil || len(passed) != 1 || !passed[0].At.Equal(first) {
		t.Fatalf("%+v %v, want %v", passed, err, first)
	}
}
