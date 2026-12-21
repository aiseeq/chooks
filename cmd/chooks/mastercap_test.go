package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// fakeWorker — worker в PATH запроса: пишет свои аргументы в args, печатает
// out и выходит с кодом code (через sleep — ждёт дольше срока)
type fakeWorker struct {
	dir, args string
}

func newFakeWorker(t *testing.T, script string) fakeWorker {
	t.Helper()
	dir := t.TempDir()
	w := fakeWorker{dir: dir, args: filepath.Join(dir, "args")}
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + w.args + "\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "worker"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w fakeWorker) called(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(w.args)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

type capRun struct {
	code           int
	stdout, stderr string
}

func runCapHook(t *testing.T, path string, input map[string]any, config *core.Config) capRun {
	t.Helper()
	home := t.TempDir()
	approved := filepath.Join(home, "approved")
	if err := os.WriteFile(approved, []byte("opus claude-opus-5-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=" + path, "CLAUDE_PID=4242", "MODELS_APPROVED=" + approved, "CLAUDE_CONFIG_DIR="}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	request := hookctx.New(strings.NewReader(""), &stdout, &stderr, env, home, 1, 1)
	logger, _ := fileLogger(t)
	code, err := runPreToolUse(hookctx.WithRequest(context.Background(), request), data, config, logger)
	if err != nil {
		t.Fatal(err)
	}
	return capRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func agentCall(subagent string) map[string]any {
	return map[string]any{
		"session_id":  "cap-test",
		"tool_name":   "Agent",
		"tool_use_id": "toolu_cap1",
		"tool_input":  map[string]any{"description": "d", "prompt": "p", "subagent_type": subagent},
	}
}

func capConfig() *core.Config {
	return &core.Config{Tools: map[string]core.ToolConfig{"model_guard": {Enabled: true}}}
}

// Код 5 — отказ с текстом worker; worker получает tool_use_id, тип
// суб-агента и владельца по CLAUDE_PID запроса (хук идёт в демоне, предки
// worker — не процесс Claude)
func TestMasterCapDenied(t *testing.T) {
	w := newFakeWorker(t, "echo 'предел 4 занят: 1221-2200-x, fighter a1' >&2; exit 5")
	got := runCapHook(t, w.dir, agentCall("fighter"), capConfig())
	if got.code != exitBlocked || !strings.Contains(got.stderr, "предел 4 занят: 1221-2200-x, fighter a1") {
		t.Fatalf("code %d stderr %q", got.code, got.stderr)
	}
	want := []string{"cap-check", "--tool-use-id", "toolu_cap1", "--agent-type", "fighter", "--claude-pid", "4242"}
	if args := w.called(t); strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("worker args %q, want %q", args, want)
	}
}

// Код 0 — вызов проходит без вывода
func TestMasterCapPlace(t *testing.T) {
	w := newFakeWorker(t, "exit 0")
	got := runCapHook(t, w.dir, agentCall("general-purpose"), capConfig())
	if got.code != exitAllowed || got.stdout != "" || got.stderr != "" {
		t.Fatalf("got %+v", got)
	}
	if w.called(t) == nil {
		t.Fatal("worker не вызван")
	}
}

// Сбой проверки — вызов проходит, предупреждение модели в additionalContext
func TestMasterCapFailureLetsThrough(t *testing.T) {
	cases := map[string]string{
		"exit 1":    "exit 1",
		"exit 2":    "echo 'unknown subcommand' >&2; exit 2",
		"no worker": "",
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir()
			if script != "" {
				path = newFakeWorker(t, script).dir
			}
			got := runCapHook(t, path, agentCall("fighter"), capConfig())
			if got.code != exitAllowed || !strings.Contains(got.stdout, "Предел бойцов и суб-агентов мастера не проверен") {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// worker не ответил за срок — вызов проходит с предупреждением
func TestMasterCapTimeout(t *testing.T) {
	old := masterCapBudget
	masterCapBudget = 200 * time.Millisecond
	t.Cleanup(func() { masterCapBudget = old })
	w := newFakeWorker(t, "exec /usr/bin/sleep 5")
	started := time.Now()
	got := runCapHook(t, w.dir, agentCall("fighter"), capConfig())
	if got.code != exitAllowed || !strings.Contains(got.stdout, "не ответил") {
		t.Fatalf("got %+v", got)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("хук ждал worker %s", elapsed)
	}
}

// Не Agent, выключенный ключ и Agent с отказом model_guard — worker не
// зовётся: отказанный вызов места не бронирует
func TestMasterCapNotAsked(t *testing.T) {
	w := newFakeWorker(t, "exit 5")
	bash := map[string]any{"session_id": "cap-test", "tool_name": "Bash", "tool_use_id": "toolu_b", "tool_input": map[string]any{"command": "true"}}
	if got := runCapHook(t, w.dir, bash, capConfig()); got.code != exitAllowed {
		t.Fatalf("bash %+v", got)
	}
	off := capConfig()
	off.Tools[masterCapTool] = core.ToolConfig{Enabled: false}
	if got := runCapHook(t, w.dir, agentCall("fighter"), off); got.code != exitAllowed {
		t.Fatalf("off %+v", got)
	}
	denied := agentCall("fighter")
	denied["tool_input"].(map[string]any)["model"] = "haiku"
	if got := runCapHook(t, w.dir, denied, capConfig()); got.code != exitBlocked {
		t.Fatalf("model_guard не отказал: %+v", got)
	}
	if args := w.called(t); args != nil {
		t.Fatalf("worker вызван: %q", args)
	}
}

// Тень: демон отвечает ответом CLI из записи и worker не зовёт; ответа в
// записи нет — пропуск и пометка missing
func TestMasterCapShadowReplay(t *testing.T) {
	w := newFakeWorker(t, "exit 0")
	input := &core.ToolInput{ToolName: "Agent", ToolInput: json.RawMessage(`{"subagent_type":"fighter"}`)}
	logger, _ := fileLogger(t)
	request := hookctx.New(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, []string{"PATH=" + w.dir}, t.TempDir(), 1, 1)
	recorded := &shadowCapture{dry: true, masterCap: &masterCap{Deny: "занято"}}
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), request), shadowCaptureKey{}, recorded)
	if got := checkMasterCap(ctx, input, capConfig(), logger); got.Deny != "занято" {
		t.Fatalf("replay %+v", got)
	}
	empty := &shadowCapture{dry: true}
	ctx = context.WithValue(hookctx.WithRequest(context.Background(), request), shadowCaptureKey{}, empty)
	if got := checkMasterCap(ctx, input, capConfig(), logger); got != (masterCap{}) || len(empty.missing) != 1 {
		t.Fatalf("empty replay %+v missing %v", got, empty.missing)
	}
	if args := w.called(t); args != nil {
		t.Fatalf("worker вызван в тени: %q", args)
	}
	cli := &shadowCapture{}
	ctx = context.WithValue(hookctx.WithRequest(context.Background(), request), shadowCaptureKey{}, cli)
	if got := checkMasterCap(ctx, input, capConfig(), logger); got != (masterCap{}) || cli.masterCap == nil {
		t.Fatalf("CLI не записал ответ: %+v %+v", got, cli.masterCap)
	}
}
