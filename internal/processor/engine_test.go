package processor

import (
	"context"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

func newEngine(t *testing.T, config *core.Config) *Engine {
	t.Helper()

	request, err := hookctx.FromProcess()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := NewForRequest(config, testLogger(t), request)
	if err != nil {
		t.Fatalf("не удалось создать процессор: %v", err)
	}
	return engine
}

// Находка jira_style вызов не останавливает: ответ allow с нарушением
func TestEngine_FlagsJiraCommentStyle(t *testing.T) {
	engine := newEngine(t, &core.Config{
		Tools: map[string]core.ToolConfig{
			"jira_style": {Enabled: true},
		},
	})

	response, err := engine.ProcessPreToolUse(requestTestContext(t), &core.ToolInput{
		ToolName: "Bash",
		Command:  "curl -X POST https://x.atlassian.net/rest/api/3/issue/PROJ-1/comment -d '{\"body\":\"готово — проверь\"}'",
	})
	if err != nil {
		t.Fatalf("обработка не удалась: %v", err)
	}

	if response.Action != core.HookActionAllow || len(response.Violations) == 0 {
		t.Errorf("ожидался allow с находкой, получено %s, нарушений %d", response.Action, len(response.Violations))
	}
}

func TestEngine_AllowsOrdinaryCommand(t *testing.T) {
	engine := newEngine(t, &core.Config{
		Tools: map[string]core.ToolConfig{
			"jira_style": {Enabled: true},
		},
	})

	response, err := engine.ProcessPreToolUse(requestTestContext(t), &core.ToolInput{
		ToolName: "Bash",
		Command:  "echo 'сборка — готово'",
	})
	if err != nil {
		t.Fatalf("обработка не удалась: %v", err)
	}

	if response.Action != core.HookActionAllow {
		t.Errorf("команда не для Jira проходит, получено %s", response.Action)
	}
}

func TestEngine_DisabledToolsAreNotCreated(t *testing.T) {
	engine := newEngine(t, &core.Config{
		Tools: map[string]core.ToolConfig{
			"jira_style":  {Enabled: false},
			"git_guard":   {Enabled: false},
			"rsync_guard": {Enabled: false},
		},
	})

	if len(engine.tools) != 0 {
		t.Errorf("выключенная проверка не должна создаваться, создано %d", len(engine.tools))
	}
}

// git_guard без ключа в config.yaml включён: установленный config.yaml при
// обновлении не перезаписывается
func TestEngine_GitGuardOnWhenAbsent(t *testing.T) {
	engine := newEngine(t, &core.Config{Tools: map[string]core.ToolConfig{}})
	response, err := engine.ProcessPreToolUse(requestTestContext(t), &core.ToolInput{
		ToolName: "Bash",
		// Каталог неизвестен — дерево не своё (временный каталог теста был бы своим)
		Command: "git stash",
		AgentID: "a1",
	})
	if err != nil {
		t.Fatalf("обработка не удалась: %v", err)
	}
	if response.Action != core.HookActionBlock {
		t.Errorf("суб-агенту git stash без ключа git_guard: %s", response.Action)
	}
}

func TestDeduplicate(t *testing.T) {
	got := deduplicate([]string{"a", "b", "a", "c", "b"})
	expected := []string{"a", "b", "c"}

	if len(got) != len(expected) {
		t.Fatalf("получено %v, ожидалось %v", got, expected)
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Errorf("позиция %d: получено %q, ожидалось %q", i, got[i], expected[i])
		}
	}
}

// testLogger — логгер для тестов пакета: пишет в stderr, который go test
// показывает только при провале
func testLogger(t *testing.T) core.Logger {
	t.Helper()
	logger, err := core.NewLogger(core.LoggerConfig{Level: "debug"})
	if err != nil {
		t.Fatalf("не удалось создать логгер: %v", err)
	}
	return logger
}

func requestTestContext(t *testing.T) context.Context {
	t.Helper()
	request, err := hookctx.FromProcess()
	if err != nil {
		t.Fatal(err)
	}
	return hookctx.WithRequest(context.Background(), request)
}
