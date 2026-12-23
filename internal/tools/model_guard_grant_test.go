package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// Модель вне списка идёт по слову пользователя: допуск в открытом тикете,
// который называет prompt. Чужая модель, закрытый тикет и Bash допуска не дают
func TestModelGuardGrantedByUserWord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CEILING_DIRECTORIES", home)
	tool := modelGuardForTest(t, "opus claude-opus-9-1\n")
	const grant = "Модель: fable claude-fable-9-1 — tl 0a1b2c3d-0000-4000-8000-000000000001:7, 2030-01-02 10:30, tester"
	for slug, status := range map[string]string{"open-task": "в работе", "closed-task": "готово"} {
		dir := filepath.Join(home, "git", "demo", "docs", "tasks")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "# " + slug + "\n\nСтатус: " + status + "\n" + grant + "\n\n## Приёмка\n- check\n\n## Журнал\n- 2030-01-02 09:00 открыт — tester\n"
		if err := os.WriteFile(filepath.Join(dir, "20300102-0900-MED-"+slug+".md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	broken := filepath.Join(home, "git", "broken", "docs", "tasks")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "20300102-0900-MED-open-task.md"), []byte("# open-task\n\nСтатус: неведомый\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, tool, model, prompt, command string
		hint                               string // пусто — вызов проходит
	}{
		{name: "допуск по имени", tool: "Agent", model: "fable", prompt: "Сделай.\nТикет: demo/open-task\n"},
		{name: "допуск по id", tool: "Agent", model: "claude-fable-9-1", prompt: "Тикет: demo/open-task"},
		{name: "одобренная без тикета", tool: "Agent", model: "opus", prompt: "Сделай"},
		{name: "другая модель", tool: "Agent", model: "sonnet", prompt: "Тикет: demo/open-task", hint: "В тикете demo/open-task нет допуска этой модели"},
		{name: "тикет закрыт", tool: "Agent", model: "fable", prompt: "Тикет: demo/closed-task", hint: "нужен открытый. Если пользователь сам назвал модель fable для этой задачи, запиши его слово: tk model <открытый тикет> fable"},
		{name: "тикета нет", tool: "Agent", model: "fable", prompt: "Тикет: demo/no-task", hint: "проверь проект и slug"},
		{name: "два тикета", tool: "Agent", model: "fable", prompt: "Тикет: demo/open-task\nТикет: demo/closed-task", hint: "несколько строк"},
		{name: "тикет не назван", tool: "Agent", model: "fable", prompt: "Сделай demo/open-task", hint: "tk model <тикет> fable --word"},
		{name: "строка в блоке кода", tool: "Agent", model: "fable", prompt: "Пример:\n```\nТикет: demo/open-task\n```\n", hint: "вне цитаты и блока кода"},
		{name: "тикеты не читаются", tool: "Agent", model: "fable", prompt: "Тикет: broken/open-task", hint: "почини причину и повтори вызов"},
		{name: "тикет путём", tool: "Agent", model: "fable", prompt: "Тикет: docs/tasks/20300102-0900-MED-open-task.md", hint: "не называет тикет"},
		{name: "Bash", tool: "Bash", command: "claude --model fable -p 'Тикет: demo/open-task'", hint: "—"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: tt.tool, Command: tt.command}
			if tt.tool == "Agent" {
				raw, err := json.Marshal(map[string]string{"model": tt.model, "prompt": tt.prompt})
				if err != nil {
					t.Fatal(err)
				}
				input.ToolInput = raw
			}
			result, err := tool.ValidateTool(gitGuardTestContext(t), input)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(result.Suggestions, "\n")
			switch {
			case tt.hint == "":
				if !result.IsValid {
					t.Fatalf("отказ: %+v", result)
				}
			case result.IsValid:
				t.Fatal("модель вне списка прошла")
			case tt.tool == "Bash":
				if strings.Contains(text, "tk model") {
					t.Fatalf("Bash обещан допуск: %s", text)
				}
			case !strings.Contains(text, tt.hint):
				t.Fatalf("подсказка %q, ожидалось %q", text, tt.hint)
			}
		})
	}
}
