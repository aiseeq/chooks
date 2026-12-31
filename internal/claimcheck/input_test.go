package claimcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func fixture(t *testing.T, events ...any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "transcript.jsonl")
	f, e := os.Create(p)
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range events {
		b, _ := json.Marshal(v)
		_, _ = f.Write(append(b, '\n'))
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	return p
}
func ev(typ, at string, content any) map[string]any {
	return map[string]any{"type": typ, "timestamp": at, "message": map[string]any{"content": content}}
}
func TestBuildInputFixtures(t *testing.T) {
	long := strings.Repeat("z", 2200)
	rows := []any{
		ev("user", "2026-01-01T00:00:00Z", "вопрос пользователя"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "text", "text": "одна часть "}, map[string]any{"type": "text", "text": "полный ответ"}}),
		ev("user", "2026-01-01T00:01:00Z", "проверь"),
		ev("assistant", "2026-01-01T00:01:01Z", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "Bash", "input": map[string]any{"command": "printf first"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:01:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "first output"}}}},
		ev("assistant", "2026-01-01T00:01:03Z", []any{map[string]any{"type": "tool_use", "id": "c2", "name": "Read", "input": map[string]any{"file_path": "/tmp/a"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:01:04Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c2", "content": long}}}},
		ev("assistant", "2026-01-01T00:01:05Z", []any{map[string]any{"type": "tool_use", "id": "c3", "name": "Grep", "input": map[string]any{"pattern": "needle"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:01:06Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c3", "content": "needle found"}}}},
		ev("assistant", "2026-01-01T00:01:07Z", []any{map[string]any{"type": "text", "text": "Проверено, needle найден."}}),
		ev("user", "2026-01-01T00:02:00Z", []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "dont-copy-image"}}}),
		ev("assistant", "2026-01-01T00:02:01Z", []any{map[string]any{"type": "text", "text": "ответ с картинкой"}}),
		ev("assistant", "2026-01-01T00:02:02Z", []any{map[string]any{"type": "text", "text": "БУДУЩЕЕ секретное"}}),
	}
	p := fixture(t, rows...)
	t.Run("one response and all text blocks", func(t *testing.T) {
		got, e := BuildInput(context.Background(), p, 2, Options{})
		if e != nil {
			t.Fatal(e)
		}
		if got.Answer != "одна часть полный ответ" || got.Event != "stop" {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("decision time covers preceding timestamp jitter", func(t *testing.T) {
		p := fixture(t, ev("user", "2026-01-01T00:00:01.002Z", "вопрос"), ev("assistant", "2026-01-01T00:00:01.001Z", []any{map[string]any{"type": "text", "text": "ответ"}}))
		got, e := BuildInput(context.Background(), p, 2, Options{})
		if e != nil {
			t.Fatal(e)
		}
		if got.AnswerTime != "2026-01-01T00:00:01.002Z" || got.LastEventTime != got.AnswerTime {
			t.Fatalf("answer=%s last=%s", got.AnswerTime, got.LastEventTime)
		}
	})
	t.Run("tools output crop and no future", func(t *testing.T) {
		got, e := BuildInput(context.Background(), p, 10, Options{})
		if e != nil {
			t.Fatal(e)
		}
		if len(got.TurnTools) != 3 {
			t.Fatalf("tools=%d", len(got.TurnTools))
		}
		if !strings.Contains(got.TurnTools[1].Output, "[обрезано:") {
			t.Fatal("long output lacks crop marker")
		}
		b, _ := json.Marshal(got)
		if strings.Contains(string(b), "БУДУЩЕЕ") {
			t.Fatal("future text leaked")
		}
	})
	t.Run("user image marker", func(t *testing.T) {
		p := fixture(t,
			ev("user", "t1", []any{map[string]any{"type": "text", "text": "описание"}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "dont-copy-image"}}}),
			ev("assistant", "t2", []any{map[string]any{"type": "text", "text": "ответ с картинкой"}}),
		)
		got, e := BuildInput(context.Background(), p, 2, Options{})
		if e != nil {
			t.Fatal(e)
		}
		if len(got.Attachments) != 1 || got.Attachments[0] != "image" {
			t.Fatalf("attachments=%v", got.Attachments)
		}
	})
	t.Run("user file attachment includes path only", func(t *testing.T) {
		p := fixture(t,
			ev("user", "t1", []any{map[string]any{"type": "text", "text": "прочти файл"}, map[string]any{"type": "file", "file_path": "/home/user/report.txt", "content": "must not leak"}}),
			ev("assistant", "t2", []any{map[string]any{"type": "text", "text": "ответ"}}),
		)
		got, err := BuildInput(context.Background(), p, 2, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Attachments) != 1 || got.Attachments[0] != "file: /home/user/report.txt" {
			t.Fatalf("attachments=%v", got.Attachments)
		}
	})
	t.Run("service attachments do not replace turn start or become user attachments", func(t *testing.T) {
		p := fixture(t,
			ev("user", "t0", "<command-name>/clear</command-name><command-message>clear</command-message>"),
			ev("user", "t1", []any{map[string]any{"type": "text", "text": "исходный запрос"}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "private"}}}),
			map[string]any{"type": "attachment", "timestamp": "t2", "attachment": map[string]any{"type": "deferred_tools_record", "content": "служебное"}},
			map[string]any{"type": "user", "timestamp": "t3", "message": map[string]any{"content": ""}},
			ev("assistant", "t4", []any{map[string]any{"type": "text", "text": "ответ"}}),
		)
		got, err := BuildInput(context.Background(), p, 5, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UserPrompt == nil || !strings.HasPrefix(got.UserPrompt.Text, "исходный запрос") || len(got.Attachments) != 1 || got.Attachments[0] != "image" {
			t.Fatalf("prompt=%+v attachments=%v", got.UserPrompt, got.Attachments)
		}
	})
	t.Run("stop hook rejection does not end turn", func(t *testing.T) {
		p := fixture(t,
			ev("user", "t1", "вопрос"),
			ev("assistant", "t2", []any{map[string]any{"type": "text", "text": "первый ответ"}}),
			map[string]any{"type": "system", "subtype": "stop_hook_summary", "timestamp": "t3"},
			ev("assistant", "t4", []any{map[string]any{"type": "tool_use", "id": "x", "name": "Bash", "input": map[string]any{"command": "check"}}}),
			map[string]any{"type": "user", "timestamp": "t5", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "x", "content": "checked"}}}},
			ev("assistant", "t6", []any{map[string]any{"type": "text", "text": "исправленный ответ"}}),
		)
		got, err := BuildInput(context.Background(), p, 6, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UserPrompt == nil || got.UserPrompt.Text != "вопрос" || got.Answer != "первый ответисправленный ответ" {
			t.Fatalf("prompt=%+v answer=%q", got.UserPrompt, got.Answer)
		}
	})
	t.Run("tool screenshot is not a user attachment", func(t *testing.T) {
		p := fixture(t,
			ev("user", "t1", "сделай скриншот"),
			ev("assistant", "t2", []any{map[string]any{"type": "tool_use", "id": "x", "name": "Bash", "input": map[string]any{"command": "screenshot"}}}),
			map[string]any{"type": "user", "timestamp": "t3", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "x", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "private"}}}}}}},
			ev("assistant", "t4", []any{map[string]any{"type": "text", "text": "готово"}}),
		)
		got, err := BuildInput(context.Background(), p, 4, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Attachments) != 0 {
			t.Fatalf("attachments=%v", got.Attachments)
		}
	})
	t.Run("compact boundary begins continuation", func(t *testing.T) {
		p := fixture(t,
			ev("assistant", "t1", []any{map[string]any{"type": "text", "text": "старый ответ"}}),
			map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "t2"},
			map[string]any{"type": "system", "subtype": "compact_boundary", "timestamp": "t3"},
			ev("assistant", "t4", []any{map[string]any{"type": "text", "text": "ответ после компакции"}}),
		)
		got, err := BuildInput(context.Background(), p, 4, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UserPrompt == nil || got.UserPrompt.Type != "compact" || got.Context.PreviousAnswer != "старый ответ" {
			t.Fatalf("prompt=%+v context=%+v", got.UserPrompt, got.Context)
		}
	})
	t.Run("earliest timestamp wins for reordered transcript events", func(t *testing.T) {
		p := fixture(t,
			map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "2026-01-01T00:00:00Z"},
			map[string]any{"type": "user", "origin": map[string]any{"kind": "task-notification"}, "timestamp": "2026-01-01T00:00:03Z", "message": map[string]any{"content": "late notification"}},
			map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"content": "context compacted"}, "timestamp": "2026-01-01T00:00:01Z"},
			ev("assistant", "2026-01-01T00:00:04Z", []any{map[string]any{"type": "text", "text": "answer"}}),
		)
		got, err := BuildInput(context.Background(), p, 4, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UserPrompt == nil || got.UserPrompt.Type != "compact" {
			t.Fatalf("prompt=%+v", got.UserPrompt)
		}
	})
	t.Run("send message", func(t *testing.T) {
		p := fixture(t, ev("user", "t1", "hi"), ev("assistant", "t2", []any{map[string]any{"type": "tool_use", "id": "s", "name": "SendMessage", "input": map[string]any{"message": "письмо"}}}))
		got, e := BuildInput(context.Background(), p, 2, Options{})
		if e != nil {
			t.Fatal(e)
		}
		if got.Event != "send" || got.Answer != "письмо" {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("peer message begins turn even when Claude marks it meta", func(t *testing.T) {
		p := fixture(t,
			ev("system", "t0", ""),
			map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "t1"},
			map[string]any{"type": "user", "isMeta": true, "origin": map[string]any{"kind": "peer"}, "timestamp": "t2", "message": map[string]any{"content": "<cross-session-message from-name=\"peer-name\">\npeer-name: письмо\n</cross-session-message>\n"}},
			ev("assistant", "t3", []any{map[string]any{"type": "tool_use", "id": "s", "name": "SendToProject", "input": map[string]any{"message": "ответ"}}}),
		)
		got, err := BuildInput(context.Background(), p, 4, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UserPrompt == nil || got.UserPrompt.Type != "peer" || got.UserPrompt.Text != "peer-name: письмо" {
			t.Fatalf("prompt=%+v", got.UserPrompt)
		}
	})

}

func TestAnswerWordsKeepSubstringMatchesAlongsideExactTokens(t *testing.T) {
	words := answerWords("FAIL input.go конфиг")
	for _, tc := range []struct{ line, want string }{
		{"internal/claimcheck/input.go:42: FAIL boom", "input.go"},
		{"файл конфига обновлён", "конфиг"},
	} {
		got := lineAnswerWords(tc.line, words)
		if !slices.Contains(got, tc.want) {
			t.Errorf("lineAnswerWords(%q) = %v, missing %q", tc.line, got, tc.want)
		}
	}
	indexed, err := answerLineWords(context.Background(), []string{
		"internal/claimcheck/input.go:42: FAIL boom",
		"файл конфига обновлён",
	}, newWordMatcher(words))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(indexed[0], "input.go") || !slices.Contains(indexed[0], "fail") || !slices.Contains(indexed[1], "конфиг") {
		t.Fatalf("answerLineWords = %v", indexed)
	}
	toolWords := wordsVisibleInTool(Tool{Input: "FAIL internal/claimcheck/input.go", Output: "файл конфига обновлён"}, words)
	for _, want := range []string{"fail", "input.go", "конфиг"} {
		if !slices.Contains(toolWords, want) {
			t.Errorf("wordsVisibleInTool = %v, missing %q", toolWords, want)
		}
	}
}

func TestLongAnswerThresholdCountsRepeatedWords(t *testing.T) {
	answer := strings.TrimSpace(strings.Repeat("альфа бета гамма дельта ", 63))
	if countAnswerWords(answer) <= largeAnswerWordThreshold || len(answerWords(answer)) >= largeAnswerWordThreshold {
		t.Fatal("fixture must contain over 250 total words and fewer than 250 unique words")
	}
	rows := []any{ev("user", "2026-01-01T00:00:00Z", "проверь")}
	for i := range 10 {
		id := fmt.Sprintf("c%d", i)
		rows = append(rows,
			ev("assistant", fmt.Sprintf("2026-01-01T00:00:%02dZ", i+1), []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "check " + id}}}),
			map[string]any{"type": "user", "timestamp": fmt.Sprintf("2026-01-01T00:01:%02dZ", i), "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": strings.Repeat("альфа бета гамма дельта ", 100)}}}},
		)
	}
	rows = append(rows, ev("assistant", "2026-01-01T00:02:00Z", []any{map[string]any{"type": "text", "text": answer}}))
	path := fixture(t, rows...)
	input, err := BuildInput(context.Background(), path, len(rows), Options{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(input.TurnTools)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(string(encoded)) <= shortAnswerTurnToolsLimit {
		t.Fatalf("used short-answer turn budget: %d chars", utf8.RuneCountInString(string(encoded)))
	}
}

func TestBoundToolsKeepsRelevantAndBoundaryCalls(t *testing.T) {
	const callCount = 200
	rows := []any{ev("user", "2026-01-01T00:00:00Z", "Проверь результат")}
	output := strings.Repeat("длинный нерелевантный вывод ", 100)
	for i := range callCount {
		id := fmt.Sprintf("call-%03d", i)
		path := fmt.Sprintf("/repo/%03d.txt", i)
		if i == callCount/2 {
			path = "/repo/evidence-file.txt"
		}
		at := fmt.Sprintf("2026-01-01T00:%02d:%02dZ", (i*2+1)/60, (i*2+1)%60)
		rows = append(rows,
			ev("assistant", at, []any{map[string]any{"type": "tool_use", "id": id, "name": "Read", "input": map[string]any{"file_path": path}}}),
			map[string]any{"type": "user", "timestamp": at, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": output}}}},
		)
	}
	rows = append(rows, ev("assistant", "2026-01-01T01:00:00Z", []any{map[string]any{"type": "text", "text": "Verified checksum for /repo/evidence-file.txt"}}))
	p := fixture(t, rows...)
	got, err := BuildInput(context.Background(), p, len(rows), Options{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(got.TurnTools)
	if err != nil {
		t.Fatal(err)
	}
	if size := utf8.RuneCount(encoded); size > turnToolsCharLimit {
		t.Fatalf("turnTools JSON length=%d exceeds %d", size, turnToolsCharLimit)
	}
	kept := map[string]bool{}
	skipped := 0
	lastTime := ""
	for _, tool := range got.TurnTools {
		if tool.Skipped > 0 {
			skipped += tool.Skipped
			continue
		}
		if lastTime != "" && tool.Time < lastTime {
			t.Fatalf("tool order regressed: %s before %s", lastTime, tool.Time)
		}
		lastTime = tool.Time
		kept[tool.Input] = true
	}
	if !kept[`{"file_path":"/repo/evidence-file.txt"}`] {
		t.Fatal("answer-matching middle call was dropped")
	}
	if !kept[`{"file_path":"/repo/199.txt"}`] {
		t.Fatalf("last call was not retained at the second priority: %v", kept)
	}
	if skipped != callCount-len(kept) {
		t.Fatalf("skipped marker count=%d; omitted calls=%d", skipped, callCount-len(kept))
	}
}

func TestBoundToolsKeepsLastCallsBeforeAnswerAndCropsWriteInput(t *testing.T) {
	const callCount = 200
	rows := []any{ev("user", "2026-01-01T00:00:00Z", "Запиши отчёт и проверь бойцов")}
	content := strings.Repeat("report-r7 содержимое отчёта ", 2000)
	for i := range callCount {
		id := fmt.Sprintf("call-%03d", i)
		at := fmt.Sprintf("2026-01-01T00:%02d:%02dZ", (i*2+1)/60, (i*2+1)%60)
		call := map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("pgrep -f worker-%03d", i)}}
		if i < 10 {
			call = map[string]any{"type": "tool_use", "id": id, "name": "Write", "input": map[string]any{"file_path": fmt.Sprintf("/work/report-r7-%d.md", i), "content": content}}
		}
		rows = append(rows,
			ev("assistant", at, []any{call}),
			map[string]any{"type": "user", "timestamp": at, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": strings.Repeat("нет процессов ", 200)}}}},
		)
	}
	rows = append(rows, ev("assistant", "2026-01-01T01:00:00Z", []any{map[string]any{"type": "text", "text": "Отчёт report-r7 записан, бойцов не идёт."}}))
	got, err := BuildInput(context.Background(), fixture(t, rows...), len(rows), Options{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(got.TurnTools)
	if err != nil {
		t.Fatal(err)
	}
	if size := utf8.RuneCount(encoded); size > turnToolsCharLimit {
		t.Fatalf("turnTools JSON length=%d exceeds %d", size, turnToolsCharLimit)
	}
	n := len(got.TurnTools)
	if n < lastTurnToolsKept {
		t.Fatalf("turnTools=%d", n)
	}
	for k := range lastTurnToolsKept {
		tool := got.TurnTools[n-lastTurnToolsKept+k]
		want := fmt.Sprintf("pgrep -f worker-%03d", callCount-lastTurnToolsKept+k)
		if tool.Skipped > 0 || tool.Input != want || utf8.RuneCountInString(tool.Output) < 300 {
			t.Fatalf("call %d before answer: %+v, want input %q", lastTurnToolsKept-k, tool, want)
		}
	}
	write := got.TurnTools[0]
	if write.Name != "Write" || !strings.Contains(write.Input, "/work/report-r7-0.md") {
		t.Fatalf("first matching Write call was dropped: %+v", write)
	}
	full := utf8.RuneCountInString(fmt.Sprintf(`{"content":%q,"file_path":"/work/report-r7-0.md"}`, content))
	if marker := fmt.Sprintf("[обрезано: %d знаков из %d]", full-toolInputCharLimit, full); !strings.Contains(write.Input, marker) {
		t.Fatalf("Write input lacks %q: %q", marker, write.Input)
	}
	if size := utf8.RuneCountInString(write.Input); size > toolInputCharLimit+len("\n[обрезано: 000000 знаков из 000000]\n") {
		t.Fatalf("Write input length=%d", size)
	}
	skipped, real := 0, 0
	for _, tool := range got.TurnTools {
		if tool.Skipped > 0 {
			skipped += tool.Skipped
		} else {
			real++
		}
	}
	if skipped+real != callCount {
		t.Fatalf("kept %d + skipped %d != %d", real, skipped, callCount)
	}
}

func TestBoundToolsLastCallsFillHalfBudget(t *testing.T) {
	tools := make([]Tool, 40)
	for i := range tools {
		in := fmt.Sprintf("ls %02d", i)
		tools[i] = Tool{Time: "t", Name: "Bash", Input: in, fullInput: in}
	}
	got, err := boundToolsContext(context.Background(), tools, "ответ", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Skipped != 40-(len(got)-1) {
		t.Fatalf("expected one leading skip marker: %+v", got)
	}
	size, err := toolsJSONSize(got)
	if err != nil {
		t.Fatal(err)
	}
	if real := len(got) - 1; real <= lastTurnToolsKept || size > 1000 {
		t.Fatalf("recent calls kept=%d size=%d", real, size)
	}
}

func TestBoundToolsKeepsLastCallsEvenWhenBudgetIsTooSmall(t *testing.T) {
	tools := make([]Tool, 8)
	for i := range tools {
		out := strings.Repeat("вывод ", 50)
		tools[i] = Tool{Time: "t", Name: "Bash", Input: "ls", fullInput: "ls", Output: out, fullOutput: out}
	}
	got, err := boundToolsContext(context.Background(), tools, "ответ", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != lastTurnToolsKept+1 || got[0].Skipped != len(tools)-lastTurnToolsKept {
		t.Fatalf("got %+v", got)
	}
	for _, tool := range got[1:] {
		if tool.Name != "Bash" || tool.Output != "" {
			t.Fatalf("last call not kept bare: %+v", tool)
		}
	}
}

func TestContextRecentToolsCropWriteInput(t *testing.T) {
	content := strings.Repeat("x", 5000)
	p := fixture(t,
		ev("user", "t1", "запиши"),
		ev("assistant", "t2", []any{map[string]any{"type": "tool_use", "id": "w", "name": "Write", "input": map[string]any{"file_path": "/work/a.md", "content": content}}}),
		map[string]any{"type": "user", "timestamp": "t3", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "w", "content": "written"}}}},
		ev("assistant", "t4", []any{map[string]any{"type": "text", "text": "записано"}}),
		map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "t5"},
		ev("user", "t6", "дальше"),
		ev("assistant", "t7", []any{map[string]any{"type": "text", "text": "готово"}}),
	)
	got, err := BuildInput(context.Background(), p, 7, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Context.RecentTools) != 1 || !strings.Contains(got.Context.RecentTools[0].Input, "/work/a.md") || !strings.Contains(got.Context.RecentTools[0].Input, "[обрезано: ") {
		t.Fatalf("recent tools=%+v", got.Context.RecentTools)
	}
}

func TestBoundToolsLastCallsLeaveSmallCallsShareToLargeOne(t *testing.T) {
	tools := make([]Tool, lastTurnToolsKept)
	for i := range tools {
		tools[i] = Tool{Time: "t", Name: "Bash", Input: "ls", fullInput: "ls"}
	}
	large := strings.Repeat("y", 5000)
	tools[0].Output, tools[0].fullOutput = large, large
	got, err := boundToolsContext(context.Background(), tools, "ответ", 3000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != lastTurnToolsKept || utf8.RuneCountInString(got[0].Output) < 1000 {
		t.Fatalf("large last call output=%d of %d tools", utf8.RuneCountInString(got[0].Output), len(got))
	}
}

func TestBoundToolsStaysWithinBudgetWhenSplittingGaps(t *testing.T) {
	tools := make([]Tool, 60)
	for i := range tools {
		out := strings.Repeat("в", 40+i*37%900)
		if i%7 == 3 {
			out += " ответ"
		}
		in := fmt.Sprintf("cmd %d", i)
		tools[i] = Tool{Time: "2026-01-01T00:00:00Z", Name: "Bash", Input: in, fullInput: in, Output: out, fullOutput: out}
	}
	for budget := 700; budget <= 6000; budget += 37 {
		got, err := boundToolsContext(context.Background(), tools, "ответ", budget)
		if err != nil {
			t.Fatal(err)
		}
		size, err := toolsJSONSize(got)
		if err != nil {
			t.Fatal(err)
		}
		if size > budget {
			t.Fatalf("budget %d: turnTools JSON length=%d", budget, size)
		}
	}
}

func TestBoundToolsShowsMatchingLinesBeforeEdges(t *testing.T) {
	var lines []string
	for i := 1; i <= 5000; i++ {
		line := fmt.Sprintf("строка %d: обычный вывод", i)
		if i == 2500 {
			line = "строка 2500: ответ содержит 7921 бойцов"
		}
		lines = append(lines, line)
	}
	p := fixture(t,
		ev("user", "t1", "проверь результат"),
		ev("assistant", "t2", []any{map[string]any{"type": "tool_use", "id": "long", "name": "Bash", "input": map[string]any{"command": "cat result"}}}),
		map[string]any{"type": "user", "timestamp": "t3", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "long", "content": strings.Join(lines, "\n")}}}},
		ev("assistant", "t4", []any{map[string]any{"type": "text", "text": "Результат 7921 бойцов."}}),
	)
	input, err := BuildInput(context.Background(), p, 4, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := input.TurnTools[0].Output
	if !strings.Contains(got, "строка 2500: ответ содержит 7921 бойцов") {
		t.Fatalf("answer evidence line missing: %s", got)
	}
	if !strings.Contains(got, "[… ") || !strings.Contains(got, " строк …]") {
		t.Fatalf("omitted lines lack explicit markers: %s", got)
	}
	if !strings.Contains(got, "строка 2499:") || !strings.Contains(got, "строка 2501:") {
		t.Fatalf("neighboring lines missing: %s", got)
	}
}

func TestExcerptAroundWordsKeepsMultipleAnswerWords(t *testing.T) {
	text := "prefix " + strings.Repeat("a", 180) + " alpha evidence " + strings.Repeat("b", 180) + " omega evidence " + strings.Repeat("c", 180) + " suffix"
	got := excerptWithWords(text, []string{"alpha", "omega"}, 500)
	if !strings.Contains(got, "alpha evidence") || !strings.Contains(got, "omega evidence") {
		t.Fatalf("multiple matching excerpts missing: %s", got)
	}
	if !strings.Contains(got, "[обрезано:") {
		t.Fatalf("omitted characters lack an explicit marker: %s", got)
	}
	if size := utf8.RuneCountInString(got); size > 500 {
		t.Fatalf("excerpt length=%d exceeds limit 500", size)
	}
}

func TestExcerptWithWordsClipsLongMatchingLineInsideMultilineOutput(t *testing.T) {
	line := "prefix " + strings.Repeat("a", 180) + " alpha evidence " + strings.Repeat("b", 180) + " omega evidence " + strings.Repeat("c", 180) + " suffix"
	got := excerptWithWords("head\n"+line+"\ntail", []string{"alpha", "omega"}, 500)
	if !strings.Contains(got, "alpha evidence") || !strings.Contains(got, "omega evidence") {
		t.Fatalf("long matching line lost answer words: %s", got)
	}
	if !strings.Contains(got, "[обрезано:") {
		t.Fatalf("clipped line lacks an explicit omission marker: %s", got)
	}
	if size := utf8.RuneCountInString(got); size > 500 {
		t.Fatalf("excerpt length=%d exceeds limit 500", size)
	}
}

// Время во входе судьи — местное со сдвигом, как его пишут агенты: 02:17:58Z
// рядом с «на 03:18 CET» судья принимал за давнее (разметка v9 09.12)
func TestInputTimesLocal(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("CET", 3600)
	t.Cleanup(func() { time.Local = saved })
	in := Input{AnswerTime: "2026-12-09T02:18:04.120Z", LastEventTime: "2026-12-09T02:18:03Z",
		TurnTools: []Tool{{Time: "2026-12-09T02:17:58.500Z", Name: "Bash"}}, UserPrompt: &Prompt{}}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"answerTime":"2026-12-09T03:18:04+01:00"`, `"lastEventTime":"2026-12-09T03:18:03+01:00"`, `"time":"2026-12-09T03:17:58+01:00"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("нет %s в %s", want, data)
		}
	}
	// Пояс вызова хука важнее пояса процесса, и только вызовам он нужен тоже
	in.Location = time.FixedZone("JST", 9*3600)
	in.Context.RecentTools = []Tool{{Time: "2026-12-09T02:10:00Z", Name: "Read"}}
	in.Context.MatchingTools = []Tool{{Time: "2026-12-09T02:11:00Z", Name: "Grep"}}
	for _, callsOnly := range []bool{false, true} {
		in.CallsOnly = callsOnly
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if want := `"time":"2026-12-09T11:17:58+09:00"`; !strings.Contains(string(data), want) || strings.Contains(string(data), "+01:00") {
			t.Errorf("CallsOnly=%v: нет %s или остался пояс процесса в %s", callsOnly, want, data)
		}
	}
	if got := localTimestamp("t2", nil); got != "t2" {
		t.Errorf("условная метка: %q", got)
	}
}

// Знаки на краю слова не мешают найти его в источнике, внутри слова остаются
func TestAnswerWordsTrimEdges(t *testing.T) {
	got := answerWords("Версия 0.37.92. См. internal/input.go, SHOP-111/ и --argjson... «нет.» а. --- ок.")
	want := []string{"0.37.92", "argjson", "internal/input.go", "shop-111", "версия", "нет"}
	if !slices.Equal(got, want) {
		t.Fatalf("answerWords = %q, want %q", got, want)
	}
}

// Готовая выдержка та же, что построенная заново: слова ответа бывают и в метке
// обрезки («знаков», «строк», число), которой в исходном тексте нет
func TestMatchingFitsSameAsFresh(t *testing.T) {
	words := answerWords("alpha omega знаков строк 100 нак beta")
	matcher := newWordMatcher(words)
	rng := rand.New(rand.NewPCG(1, 2))
	// Несколько длинных строк без слов метки: выбирать приходится между обрезанными
	text := func() string {
		var b strings.Builder
		for range 1 + rng.IntN(4) {
			for range 5 + rng.IntN(15) {
				b.WriteString([]string{"alpha", "omega", "beta", strings.Repeat("x", 5+rng.IntN(35))}[min(rng.IntN(12), 3)] + " ")
			}
			b.WriteString("\n")
		}
		return b.String()
	}
	for range 60 {
		tool := Tool{Name: "Bash", fullInput: text(), fullOutput: text(), matcher: matcher}
		own := wordsVisibleInTool(Tool{Input: tool.fullInput, Output: tool.fullOutput, matcher: matcher}, words)
		candidates, fits := []Tool{tool}, make(matchingFits)
		for range 10 {
			remaining := make(map[string]bool)
			for _, word := range words {
				remaining[word] = rng.IntN(2) == 0
			}
			unseen, available := unseenWords(words, remaining), 150+50*rng.IntN(10)
			got, gotOK, err := fits.at(t.Context(), candidates, own, words, unseen, 0, available)
			if err != nil {
				t.Fatal(err)
			}
			want, wantOK, err := fitCandidate(t.Context(), []Tool{tool}, unseen, 0, available)
			if err != nil {
				t.Fatal(err)
			}
			if gotOK != wantOK || got.tool.Input != want.Input || got.tool.Output != want.Output {
				t.Fatalf("unseen %q, available %d:\ngot  %v %q %q\nwant %v %q %q", unseen, available,
					gotOK, got.tool.Input, got.tool.Output, wantOK, want.Input, want.Output)
			}
		}
	}
}
