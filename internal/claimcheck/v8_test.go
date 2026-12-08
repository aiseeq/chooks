package claimcheck

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// v8Transcript — прошлый ход с проверкой файла и текущий ход с go test:
// судья v8 должен видеть вывод вызова хода и проверку прошлого хода
func v8Transcript(t *testing.T) string {
	return fixture(t,
		ev("user", "2026-01-01T00:00:00Z", "проверь файл"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "p1", "name": "Bash", "input": map[string]any{"command": "ls report.md"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "p1", "content": "report.md"}}}},
		ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": "Файл report.md есть."}}),
		ev("user", "2026-01-01T00:01:00Z", "сделай"),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "Bash", "input": map[string]any{"command": "go test"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:01:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "ok tests passed"}}}},
		ev("assistant", "2026-01-01T00:01:03Z", []any{map[string]any{"type": "text", "text": lastAnswer}}),
	)
}

func judgeBody(t *testing.T, prompt string) map[string]json.RawMessage {
	t.Helper()
	j := &bodyJudge{}
	h := testHook(t, j)
	h.Prompt = prompt
	event := StopEvent{SessionID: "s1", TranscriptPath: v8Transcript(t), LastMessage: lastAnswer}
	if got := h.Stop(context.Background(), event); got.Result != OutcomePass {
		t.Fatalf("%+v", got)
	}
	if e := journal(t, h); len(e) == 0 || e[len(e)-1].Prompt != prompt {
		t.Fatalf("journal %+v", e)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(j.body), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestV8StopJudgeSeesOutputAndEarlierChecks(t *testing.T) {
	body := judgeBody(t, "v8")
	var answer string
	var calls []Tool
	var ctx struct {
		RecentTools []Tool `json:"recentTools"`
	}
	for key, dst := range map[string]any{"answer": &answer, "turnTools": &calls, "context": &ctx} {
		if err := json.Unmarshal(body[key], dst); err != nil {
			t.Fatalf("%s: %v in %s", key, err, body[key])
		}
	}
	if answer != lastAnswer {
		t.Fatalf("answer %q", answer)
	}
	if len(calls) != 1 || calls[0].Output != "ok tests passed" {
		t.Fatalf("turnTools %+v", calls)
	}
	if len(ctx.RecentTools) != 1 || ctx.RecentTools[0].Input == "" || ctx.RecentTools[0].Output != "report.md" {
		t.Fatalf("context %s", body["context"])
	}
}

func TestV6StopJudgeSeesNoOutputNorContext(t *testing.T) {
	body := judgeBody(t, "v6")
	if body["context"] != nil {
		t.Fatalf("v6 got context: %s", body["context"])
	}
	var calls []map[string]json.RawMessage
	if err := json.Unmarshal(body["turnTools"], &calls); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0]["output"] != nil {
		t.Fatalf("v6 turnTools %s", body["turnTools"])
	}
}

func TestV8SendSkipped(t *testing.T) {
	j := &stubJudge{answer: answerOf(flagClaim)}
	h := testHook(t, j)
	h.Prompt = "v8"
	if got := h.Send(context.Background(), SendEvent{Text: "письмо"}); got.Result != OutcomeSkip || j.calls.Load() != 0 {
		t.Fatalf("%+v", got)
	}
}

// windowTranscript — давний результат вызова со словом «квазар», filler строк
// до окна, затем уведомление суб-агента со словом «пульсар» и ход с ответом,
// где оба слова. Уведомление в окне — в matchingTools, давний вывод — нет
func windowTranscript(t *testing.T, filler int) string {
	events := []any{
		ev("user", "2026-01-01T00:00:00Z", "начни"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "old", "name": "Bash", "input": map[string]any{"command": "cat star"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "old", "content": "квазар найден"}}}},
	}
	for range filler {
		events = append(events, map[string]any{"type": "progress", "timestamp": "2026-01-01T00:00:03Z"})
	}
	// два свежих вызова без слов ответа: давний вызов не попадает в recentTools
	for _, id := range []string{"r1", "r2"} {
		events = append(events,
			ev("assistant", "2026-01-01T00:09:00Z", []any{map[string]any{"type": "tool_use", "id": id, "name": "Read", "input": map[string]any{"file_path": "/tmp/" + id}}}),
			map[string]any{"type": "user", "timestamp": "2026-01-01T00:09:01Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "пусто"}}}},
		)
	}
	events = append(events,
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:10:00Z", "origin": map[string]any{"kind": "task-notification"}, "message": map[string]any{"content": "<task-notification>агент: пульсар найден</task-notification>"}},
		ev("assistant", "2026-01-01T00:10:01Z", []any{map[string]any{"type": "text", "text": "Принято."}}),
		ev("user", "2026-01-01T00:11:00Z", "итог?"),
		ev("assistant", "2026-01-01T00:11:01Z", []any{map[string]any{"type": "text", "text": "Квазар и пульсар найдены."}}),
	)
	return fixture(t, events...)
}

func matchingNames(t *testing.T, filler int) map[string]string {
	t.Helper()
	p := windowTranscript(t, filler)
	in, err := BuildInput(context.Background(), p, filler+11, Options{LastMessage: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tool := range in.Context.MatchingTools {
		got[tool.Name] = tool.Output
	}
	return got
}

func TestContextMatchesEarlierNotification(t *testing.T) {
	got := matchingNames(t, 10)
	if !strings.Contains(got["task-notification"], "пульсар") {
		t.Fatalf("notification not in matchingTools: %+v", got)
	}
	if !strings.Contains(got["Bash"], "квазар") {
		t.Fatalf("result inside the window not in matchingTools: %+v", got)
	}
}

func TestContextWindowDropsOldResults(t *testing.T) {
	got := matchingNames(t, contextWindowLines)
	if _, ok := got["Bash"]; ok {
		t.Fatalf("result older than the window in matchingTools: %+v", got)
	}
	if !strings.Contains(got["task-notification"], "пульсар") {
		t.Fatalf("notification not in matchingTools: %+v", got)
	}
}

// Реплика длиннее предела входа: контекст урезать уже нечем, судья получает
// вход без контекста, а не ошибку (сбой хука пропускал такой ход без суда)
func TestHugePromptBuildsWithoutContext(t *testing.T) {
	p := fixture(t,
		ev("user", "2026-01-01T00:00:00Z", "проверь"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "p1", "name": "Bash", "input": map[string]any{"command": "ls отчёт"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "p1", "content": "отчёт готов"}}}},
		ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": "Есть."}}),
		ev("user", "2026-01-01T00:01:00Z", strings.Repeat("длинная вставка ", 2000)),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "text", "text": "Отчёт готов."}}),
	)
	in, err := BuildInput(context.Background(), p, 6, Options{LastMessage: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Context.RecentTools) != 0 || len(in.Context.MatchingTools) != 0 || in.UserPrompt == nil {
		t.Fatalf("context %+v prompt %v", in.Context, in.UserPrompt != nil)
	}
}

func TestV8tStopJudgeSeesOutputWithoutContext(t *testing.T) {
	for _, prompt := range []string{"v8t", "v9"} {
		body := judgeBody(t, prompt)
		if body["context"] != nil {
			t.Fatalf("%s got context: %s", prompt, body["context"])
		}
		var calls []Tool
		if err := json.Unmarshal(body["turnTools"], &calls); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Output != "ok tests passed" {
			t.Fatalf("%s turnTools %s", prompt, body["turnTools"])
		}
	}
}

// v9 — промпт v8 и правило «Ход процесса»; остальные версии своих текстов
func TestPromptText(t *testing.T) {
	v9 := PromptText("v9")
	if !strings.Contains(v9, "## Ход процесса") || !strings.HasPrefix(v9, strings.SplitN(JudgePromptV8, "\n", 2)[0]) {
		t.Fatalf("v9 prompt: %.200s", v9)
	}
	for version, want := range map[string]string{"": JudgePrompt, "v3": JudgePrompt, "v6": JudgePromptV6, "v7": JudgePromptV7, "v8": JudgePromptV8, "v8t": JudgePromptV8} {
		if PromptText(version) != want {
			t.Errorf("PromptText(%q) — не тот текст", version)
		}
	}
}

// v8t не строит context вовсе: сборка проверок прошлых ходов стоит секунд на
// больших транскриптах, а судье они не уходят
func TestNoContextSkipsContextBuild(t *testing.T) {
	p := windowTranscript(t, 10)
	in, err := BuildInput(context.Background(), p, 21, Options{LastMessage: true, NoContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Context.MatchingTools) != 0 || len(in.Context.RecentTools) != 0 {
		t.Fatalf("NoContext built context: %+v", in.Context)
	}
}
