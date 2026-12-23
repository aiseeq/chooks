package claimcheck

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// crowdedTurn — ход, открытый уведомлением: шесть вызовов со словами ответа,
// письмо, пять последних вызовов и шесть уведомлений и писем посреди них.
// Вместе они больше предела turnTools
func crowdedTurn(t *testing.T) (path string, line int, last []string) {
	t.Helper()
	call := func(id, output string) []any {
		return []any{
			ev("assistant", "2026-01-01T00:01:00Z", []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "status " + id}}}),
			map[string]any{"type": "user", "timestamp": "2026-01-01T00:01:01Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": output}}}},
		}
	}
	delivery := func(kind, mode, text string) any {
		return map[string]any{"type": "attachment", "timestamp": "2026-01-01T00:01:02Z", "attachment": map[string]any{"type": "queued_command", "commandMode": mode, "origin": map[string]any{"kind": kind}, "prompt": text}}
	}
	filler := strings.Repeat("строка журнала\n", 120)
	events := []any{
		ev("user", "2026-01-01T00:00:00Z", "давний вопрос"),
		map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "2026-01-01T00:00:10Z"},
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:50Z", "origin": map[string]any{"kind": "task-notification"}, "message": map[string]any{"content": "<task-notification><result>обход закончен</result></task-notification>"}},
	}
	for i := range 6 {
		events = append(events, call(fmt.Sprintf("early-%d", i), "сборка склада\n"+filler)...)
	}
	events = append(events, delivery("peer", "prompt", "проверь поставку "+filler))
	for i := range 5 {
		id := fmt.Sprintf("last-%d", i)
		last = append(last, id)
		events = append(events, call(id, "вывод "+id+"\n"+filler)...)
		events = append(events, delivery("task-notification", "task-notification", fmt.Sprintf("<task-notification><result>итог %d\n%s</result></task-notification>", i, filler)))
	}
	events = append(events,
		delivery("peer", "prompt", "накладная подписана "+filler),
		ev("assistant", "2026-01-01T00:02:00Z", []any{map[string]any{"type": "text", "text": "Сборка склада закончена, накладная подписана."}}))
	return fixture(t, events...), len(events), last
}

// Пять последних вызовов хода идут судье всегда, с выводом: уведомления и
// письма их мест не занимают, а письмо посреди хода не отрезает вызовы до него.
// Вход проверки исходящих текстов собирают те же функции
func TestTurnKeepsLastCallsAmongDeliveries(t *testing.T) {
	path, line, last := crowdedTurn(t)
	for name, options := range map[string]Options{
		"stop":     {LastMessage: true, NoContext: true},
		"outbound": {LastMessage: true, Answer: "Сборка склада закончена, накладная подписана."},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := BuildInput(context.Background(), path, line, options)
			if err != nil {
				t.Fatal(err)
			}
			if in.UserPrompt == nil || in.UserPrompt.Type != "peer" || !strings.Contains(in.UserPrompt.Text, "накладная подписана") {
				t.Errorf("prompt is not the last letter: %+v", in.UserPrompt)
			}
			outputs := make(map[string]string)
			letter, early := false, false
			for _, tool := range in.TurnTools {
				outputs[strings.TrimPrefix(tool.Input, "status ")] = tool.Output
				letter = letter || tool.Name == "peer" && strings.Contains(tool.Output, "накладная подписана")
				early = early || strings.HasPrefix(tool.Input, "status early-")
			}
			for _, id := range last {
				if !strings.Contains(outputs[id], "вывод "+id) {
					t.Errorf("call %s is not in the input with its output: %q", id, outputs[id])
				}
			}
			if !letter {
				t.Error("letter with answer words is not in turnTools")
			}
			if !early {
				t.Error("no call made before the first letter is in turnTools")
			}
			size, err := toolsJSONSize(in.TurnTools)
			if err != nil {
				t.Fatal(err)
			}
			if size > shortAnswerTurnToolsLimit {
				t.Errorf("turnTools JSON length=%d exceeds %d", size, shortAnswerTurnToolsLimit)
			}
		})
	}
}

// Итог фоновой задачи без слов ответа остаётся во входе целиком, даже если
// вызовов со словами ответа хватает на весь бюджет
func TestBoundToolsKeepsLastNotices(t *testing.T) {
	add := func(tools []Tool, name, input, output string) []Tool {
		return append(tools, Tool{Time: "2026-01-01T00:00:00Z", Name: name, Input: input, fullInput: input, Output: output, fullOutput: output, notice: name == "task-notification", relevant: name == "task-notification"})
	}
	var tools []Tool
	for i := range 40 {
		tools = add(tools, "Bash", fmt.Sprintf("early %d", i), strings.Repeat("склад ", 60))
	}
	for i := range lastTurnToolsKept {
		tools = add(tools, "Bash", fmt.Sprintf("last %d", i), strings.Repeat("журнал ", 300))
	}
	notice := func(i int) string { return fmt.Sprintf("итог %d ", i) + strings.Repeat("готово ", 130) }
	for i := range lastTurnNoticesKept {
		tools = add(tools, "task-notification", "", notice(i))
	}
	got, err := boundToolsContext(context.Background(), tools, "склад", shortAnswerTurnToolsLimit)
	if err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, tool := range got {
		shown.WriteString(tool.Input + "|" + tool.Output + "\n")
	}
	for i := range lastTurnNoticesKept {
		if !strings.Contains(shown.String(), notice(i)) {
			t.Errorf("notification %d is not whole in turnTools", i)
		}
	}
	for i := range lastTurnToolsKept {
		if want := fmt.Sprintf("last %d|журнал", i); !strings.Contains(shown.String(), want) {
			t.Errorf("call %q is not in turnTools with its output", want)
		}
	}
	if size, err := toolsJSONSize(got); err != nil || size > shortAnswerTurnToolsLimit {
		t.Errorf("turnTools JSON length=%d, limit %d, err %v", size, shortAnswerTurnToolsLimit, err)
	}
}
