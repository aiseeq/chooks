package tools

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain отвязывает тесты от машины: model_guard читает модель из
// ~/.claude/settings.json и переменных клиента, и на ноутбуке с живыми
// настройками отказывал там, где тест ждёт пропуска
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "ANTHROPIC_") && !strings.HasPrefix(name, "CLAUDE") {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, "очистка окружения тестов:", err)
			return 1
		}
	}
	home, err := os.MkdirTemp("", "tools-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "домашний каталог тестов:", err)
		return 1
	}
	defer os.RemoveAll(home)
	if err := os.Setenv("HOME", home); err != nil {
		fmt.Fprintln(os.Stderr, "домашний каталог тестов:", err)
		return 1
	}
	return m.Run()
}
