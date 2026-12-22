package questioncheck

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// approvedList — список одобренных моделей для подставных CLI
func approvedList(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approved")
	if err := os.WriteFile(path, []byte("opus claude-opus-9-1\nluna gate/vendor/probe-luna\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A local shell stub stands in for the model CLI; no model is invoked.
func TestJudgeRequestEnvironment(t *testing.T) {
	root := t.TempDir()
	bin, work := filepath.Join(root, "bin"), filepath.Join(root, "work")
	for _, dir := range []string{bin, work} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	stub := `#!/bin/sh
printf '{"result":"%s|%s|%s","is_error":false}' "$REQUEST_MARK" "$PWD" "${CLAUDE_PID-unset}"
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	req := hookctx.New(nil, nil, nil, []string{"PATH=" + bin, "REQUEST_MARK=one", "CLAUDE_PID=123"}, root, 456, 123)
	judge := CLIJudge{Name: "opus", Approved: approvedList(t), Effort: "high", Dir: work, Prompt: "test"}
	got, _, err := judge.Ask(hookctx.WithRequest(context.Background(), req), "test")
	if err != nil || got != strings.Join([]string{"one", work, "unset"}, "|") {
		t.Fatalf("result=%q err=%v", got, err)
	}
}

// codex с ненулевым кодом и отказом хода в JSON stdout: причина отказа — в
// ошибке, по ней хук метит учётку (ревью Terra 5ec62fa, п. 4)
func TestCodexFailedTurnOnNonZeroExit(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
cat > /dev/null
echo '{"type":"turn.started"}'
echo '{"type":"turn.failed","error":{"message":"Your workspace is out of credits."}}'
echo 'stderr tail' >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	req := hookctx.New(nil, nil, nil, []string{"PATH=" + bin + ":/usr/bin:/bin"}, root, 456, 123)
	judge := CLIJudge{Name: "luna", Approved: approvedList(t), Effort: "high", Dir: root, Prompt: "test"}
	_, _, err := judge.Ask(hookctx.WithRequest(context.Background(), req), "test")
	if err == nil || !strings.Contains(err.Error(), "out of credits") || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("err = %v", err)
	}
}

// Отказ хода при коде 0 — отказ, даже если модель успела дать текст: иначе
// обрывок ушёл бы в разбор как вердикт, а учётка осталась бы без метки
func TestCodexFailedTurnOnZeroExitKeepsRefusalAndUsage(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
cat > /dev/null
echo '{"type":"turn.completed","usage":{"input_tokens":19,"cached_input_tokens":7,"output_tokens":5}}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"partial"}}'
echo '{"type":"turn.failed","error":{"message":"full refusal text"}}'
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	req := hookctx.New(nil, nil, nil, []string{"PATH=" + bin + ":/usr/bin:/bin"}, root, 456, 123)
	judge := CLIJudge{Name: "luna", Approved: approvedList(t), Effort: "high", Dir: root, Prompt: "test"}
	answer, usage, err := judge.Ask(hookctx.WithRequest(context.Background(), req), "test")
	if answer != "" {
		t.Errorf("answer = %q, want none", answer)
	}
	var failed *oneshot.Refusal
	if !errors.As(err, &failed) || failed.Message != "full refusal text" || failed.Err != nil {
		t.Fatalf("err = %#v, want code-zero Refusal with full message", err)
	}
	if usage.InputTokens != 12 || usage.CachedInputTokens != 7 || usage.OutputTokens != 5 {
		t.Fatalf("usage = %+v", usage)
	}
}

// Расход opus доходит до журнала весь, с записью в кэш: по нему считают цену
func TestClaudeUsageReachesCaller(t *testing.T) {
	bin := t.TempDir()
	stub := `#!/bin/sh
cat > /dev/null
echo '{"type":"result","is_error":false,"result":"answer","usage":{"input_tokens":3,"cache_creation_input_tokens":11,"cache_read_input_tokens":20,"output_tokens":7}}'
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	req := hookctx.New(nil, nil, nil, []string{"PATH=" + bin + ":/usr/bin:/bin"}, bin, 456, 123)
	judge := CLIJudge{Name: "opus", Approved: approvedList(t), Effort: "high", Dir: bin, Prompt: "test"}
	answer, usage, err := judge.Ask(hookctx.WithRequest(context.Background(), req), "test")
	if err != nil || answer != "answer" {
		t.Fatalf("answer = %q, err = %v", answer, err)
	}
	if want := (Usage{InputTokens: 3, CachedInputTokens: 20, CacheWriteTokens: 11, OutputTokens: 7}); usage != want {
		t.Fatalf("usage = %+v, want %+v", usage, want)
	}
}

func TestCodexHomeAndOutputSchemaReachCLI(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	account := filepath.Join(root, "account")
	work := filepath.Join(root, "work")
	for _, dir := range []string{account, work} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	argsFile := filepath.Join(root, "args")
	schemaFile := filepath.Join(root, "schema")
	stdinFile := filepath.Join(root, "stdin")
	stub := `#!/bin/sh
printf '%s\n%s\n' "$CODEX_HOME" "$PWD" > '` + argsFile + `'
prev=
for arg in "$@"; do
  if [ "$prev" = model ]; then echo "$arg" >> '` + argsFile + `'; fi
  if [ "$prev" = schema ]; then cat "$arg" > '` + schemaFile + `'; fi
  if [ "$arg" = --output-schema ]; then prev=schema; elif [ "$arg" = -m ]; then prev=model; else prev=; fi
done
cat > '` + stdinFile + `'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	req := hookctx.New(nil, nil, nil, []string{"PATH=" + bin + ":/usr/bin:/bin", "CODEX_HOME=/wrong-account"}, root, 456, 123)
	judge := CLIJudge{Name: "luna", Approved: approvedList(t), Effort: "high", Dir: work, Prompt: "test prompt", CodexHome: account, OutputSchema: `{"type":"object"}`}
	got, _, err := judge.Ask(hookctx.WithRequest(context.Background(), req), "case")
	if err != nil || got != "ok" {
		t.Fatalf("Ask = %q, %v", got, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil || string(args) != account+"\n"+work+"\ngate/vendor/probe-luna\n" {
		t.Fatalf("CODEX_HOME/cwd/model = %q, %v", args, err)
	}
	if got, err := os.ReadFile(schemaFile); err != nil || string(got) != `{"type":"object"}` {
		t.Fatalf("schema = %q, %v", got, err)
	}
	input, err := os.ReadFile(stdinFile)
	if err != nil || !strings.Contains(string(input), "test prompt") || !strings.Contains(string(input), "case") {
		t.Fatalf("input = %q, %v", input, err)
	}
}

// KillJudgeGroups убивает всю группу идущего судьи, и потомка тоже, и не
// даёт запустить нового (ревью Terra 5ec62fa, п. 1)
func TestKillJudgeGroups(t *testing.T) {
	if err := proc.BecomeChildSubreaper(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		judgeGroups.Lock()
		judgeGroups.terminating = false
		judgeGroups.Unlock()
	})
	root := t.TempDir()
	pidFile := filepath.Join(root, "child")
	cmd := exec.Command("/bin/sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	done := make(chan error, 1)
	go func() {
		done <- runTracked(cmd)
	}()
	var child int
	for deadline := time.Now().Add(10 * time.Second); child == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		raw, _ := os.ReadFile(pidFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	if child == 0 {
		t.Fatal("judge child not started")
	}
	reaped := false
	t.Cleanup(func() {
		if reaped {
			return
		}
		stat, err := proc.ReadStat("/proc", child)
		if err == nil && stat.State != "Z" && stat.State != "X" {
			_ = proc.SignalDescendant(child, syscall.SIGKILL)
		}
		var status syscall.WaitStatus
		_, _ = syscall.Wait4(child, &status, 0, nil)
	})
	if n := KillJudgeGroups(nil); n != 1 {
		t.Errorf("killed groups %d, want 1", n)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// При мутанте shell и sleep остаются нашими потомками. Сначала
		// останавливаем sleep по проверенному владению, затем сам cmd.
		_ = proc.SignalDescendant(child, syscall.SIGKILL)
		_ = proc.SignalCmd(cmd, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("judge not killed")
	}
	// Потомок без wait родителя становится зомби у subreaper: проверяем это,
	// затем забираем его статус, чтобы зомби не жил до конца тестового бинаря.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", child))
		if err != nil || strings.Contains(string(stat), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			_ = proc.SignalDescendant(child, syscall.SIGKILL)
			t.Fatalf("judge child %d survived", child)
		}
	}
	var status syscall.WaitStatus
	waited, err := syscall.Wait4(child, &status, 0, nil)
	if err != nil && err != syscall.ECHILD || err == nil && waited != child {
		t.Fatalf("reap judge child %d: waited=%d err=%v", child, waited, err)
	}
	reaped = true
	if _, err := proc.ReadStat("/proc", child); !proc.Gone(err) {
		t.Fatalf("judge child %d remains after Wait4: %v", child, err)
	}
	if err := runTracked(exec.Command("/bin/true")); err == nil {
		t.Error("judge started after KillJudgeGroups")
	}
}
