package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestRmGuardSubsequentCdHook проверяет выход процесса и текст, который
// PreToolUse передаёт вызывающей стороне при блокировке. CLI — сам бинарь
// тестов: сборка chooks внутри теста шла с пустым кешем (TestMain подменяет
// HOME) и стоила около 90 с процессора
func TestRmGuardSubsequentCdHook(t *testing.T) {
	home := t.TempDir()
	config := "logger:\n  level: error\ntools:\n  rm_guard:\n    enabled: true\n  git_guard:\n    enabled: false\n  rsync_guard:\n    enabled: false\n"
	writeFiles(t, home, map[string]string{"config.yaml": config, "work/build/next/keep": "", "work/work/nested/keep": ""})
	work := filepath.Join(home, "work")
	for _, tc := range []struct {
		command string
		target  string
		deny    bool
	}{
		{`cd ./build && cd ./next extra && rm -f cache/*`, "cache/*", true},
		{`cd ./work && cd ./nested other && rmdir out/*`, "out/*", true},
		{`cd ./build && K=v cd ./next && rm -f cache/*`, "cache/*", true},
		{`cd ./work && X=y cd ./nested && rmdir out/*`, "out/*", true},
		{`cd ./build && cd ./next && rm -f cache/*`, "", false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			input, err := json.Marshal(map[string]any{
				"hook_event_name": "PreToolUse", "session_id": "rm-guard-test", "cwd": work,
				"tool_name": "Bash", "tool_input": map[string]string{"command": tc.command},
			})
			if err != nil {
				t.Fatal(err)
			}
			run := runBinary(t, argvCLIHelper, []string{"--config", filepath.Join(home, "config.yaml"), hookPreToolUse}, absoluteEnv(home), work, input)
			if !tc.deny {
				if run.code != exitAllowed {
					t.Fatalf("ожидался пропуск: код %d; stderr: %s", run.code, run.stderr)
				}
				return
			}
			if run.code != exitBlocked {
				t.Fatalf("ожидался код %d, получен %d; stderr: %s", exitBlocked, run.code, run.stderr)
			}
			for _, want := range []string{"rm с относительным глобом после cd", "после cd каталог глоба", tc.target} {
				if !strings.Contains(run.stderr, want) {
					t.Errorf("нет %q в отказе: %s", want, run.stderr)
				}
			}
		})
	}
}
