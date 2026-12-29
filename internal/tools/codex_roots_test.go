package tools

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// testCodexRoots — папки записей Codex двух учёток, путями от домашней папки
var testCodexRoots = []string{".codex/sessions", ".codex-personal/sessions"}

func TestCodexRoots(t *testing.T) {
	home := t.TempDir()
	if got, err := CodexRoots(home); err != nil || !slices.Equal(got, []string{".codex/sessions"}) {
		t.Errorf("без списка: %q, %v", got, err)
	}
	list := filepath.Join(home, ".config", "akit", "codex-roots")
	if err := os.MkdirAll(filepath.Dir(list), 0o700); err != nil {
		t.Fatal(err)
	}
	text := "# учётки\n~/.codex/sessions\n" + home + "/.codex-personal/sessions/\n~/runs/*/codex-home/sessions\n/srv/codex/sessions\n~/\n"
	if err := os.WriteFile(list, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := CodexRoots(home); err != nil || !slices.Equal(got, testCodexRoots) {
		t.Errorf("шаблон, папка вне дома и сам дом не нужны: %q, %v", got, err)
	}
	if err := os.WriteFile(list, []byte(text+"relative/sessions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := CodexRoots(home); err == nil || !slices.Equal(got, testCodexRoots) {
		t.Errorf("негодная строка — ошибка вместе с годными папками: %q, %v", got, err)
	}
}
