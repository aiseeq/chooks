package questioncheck

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/hookctx"
)

// Инструмент получает окружение запроса без признаков сессии-родителя
func TestRunToolDropsParentSessionEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool"), []byte("#!/bin/sh\nexec /usr/bin/env\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	kept := []string{"PATH=" + dir, "CLAUDE_CONFIG_DIR=/x", "KEEP=a=b"}
	env := append([]string{"CLAUDE_CODE_SESSION_NAME=n", "CLAUDE_PID=1", "CLAUDE_CODE_SESSION_ID=s", "CLAUDECODE=1"}, kept...)
	out, err := RunTool(hookctx.WithRequest(context.Background(), hookctx.Context{Env: env, Cwd: dir}), "tool")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	// sh добавляет свои переменные
	got = slices.DeleteFunc(got, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "PWD" || name == "SHLVL" || name == "_" || name == "OLDPWD"
	})
	slices.Sort(got)
	slices.Sort(kept)
	if !slices.Equal(got, kept) {
		t.Fatalf("env = %q, want %q", got, kept)
	}
}
