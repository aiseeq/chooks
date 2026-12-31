package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// onceAsker называет «тест прошёл», пока эти слова есть в тексте
type onceAsker struct{ calls *int }

func (onceAsker) Model() string { return "stub/high" }
func (a onceAsker) Ask(_ context.Context, _, body string) (string, questioncheck.Usage, error) {
	*a.calls++
	var in struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		return "", questioncheck.Usage{}, fmt.Errorf("judge input: %w", err)
	}
	if strings.Contains(in.Answer, "тест прошёл") {
		return claimAnswerFlag, questioncheck.Usage{}, nil
	}
	return `{"final":"","sourced":true,"marked":false,"evidence":""}`, questioncheck.Usage{}, nil
}

// Путь агента целиком: замечания до показа, подтверждение, и оба Stop-хука показанный
// текст уже не возвращают
func TestTextCheckThenStop(t *testing.T) {
	const review = "a1234567890abcdef"
	text := "Репетиции идут по плану, тест прошёл, занавес заказан и приедет в четверг к обеду, встречать его будет вахтёр"
	answer := "ТЕКСТ ПРОВЕРЕН: Аня\n\n`" + text + "`\n\nПроверил: " + review
	e := newClaimEnv(t)
	sent, err := json.Marshal(map[string]any{"messages": []any{map[string]any{"chat": "Аня", "message": map[string]any{"date": time.Now().Add(-time.Hour), "text": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, data string, mode os.FileMode) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write(filepath.Join(e.bin, "reddy"), "#!/bin/sh\nprintf '%s\\n' '"+string(sent)+"'\n", 0o700)
	home := filepath.Join(e.root, "home")
	project := filepath.Join(home, ".claude", "projects", "p")
	user := `{"type":"user","uuid":"u1","timestamp":"2026-12-01T10:00:00Z","origin":{"kind":"human"},"message":{"content":"напиши Ане"}}` + "\n"
	transcript := write(filepath.Join(project, "s1.jsonl"), user, 0o600)
	// Сессию продолжили из другой папки: её транскрипт — последний
	moved := write(filepath.Join(home, ".claude", "projects", "old", "s1.jsonl"), user, 0o600)
	if past := time.Now().Add(-time.Hour); os.Chtimes(moved, past, past) != nil {
		t.Fatal("old transcript keeps its time")
	}
	record, err := json.Marshal(map[string]any{"message": map[string]any{"content": text}})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(project, "s1", "subagents", "agent-"+review+".jsonl"), string(record)+"\n", 0o600)
	write(filepath.Join(e.bin, "reddy-stale"), "#!/bin/sh\ncase \" $* \" in *' --offline '*) printf '%s\\n' '"+string(sent)+"';; *) echo 'нет сети' >&2; exit 1;; esac\n", 0o700)
	config := write(filepath.Join(e.root, "config.yaml"), serveConfig, 0o600)
	draft := write(filepath.Join(e.root, "draft.md"), answer, 0o600)

	calls := 0
	deps := claimDeps{judge: onceAsker{&calls}, notify: func(string, string) error { return nil }}
	check := func(args ...string) (string, int) {
		t.Helper()
		var out bytes.Buffer
		code := exitAllowed
		cmd := newTextCheckCmd(&code)
		cmd.PersistentFlags().String("config", config, "test config")
		cmd.SetContext(context.WithValue(hookctx.WithRequest(context.Background(), e.request(&bytes.Buffer{}, envSessionID+"=s1", "HOME="+home)), claimDepsKey{}, deps))
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{draft}, args...))
		if err := cmd.Execute(); err != nil {
			return err.Error(), code
		}
		return out.String(), code
	}
	stop := func(hook string) string {
		t.Helper()
		shown, err := json.Marshal(map[string]any{"type": "assistant", "timestamp": "2026-12-01T10:05:00Z",
			"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": answer}}}})
		if err != nil {
			t.Fatal(err)
		}
		write(transcript, user+string(shown)+"\n", 0o600)
		input, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop", "last_assistant_message": answer})
		if err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		request := e.request(&stdout, "HOME="+home)
		request.ConfigPath, request.Stdin = config, bytes.NewReader(input)
		if _, err := runHook(context.WithValue(hookctx.WithRequest(context.Background(), request), claimDepsKey{}, deps), hook); err != nil {
			t.Fatal(err)
		}
		return stdout.String()
	}

	online, stale := filepath.Join(e.bin, "reddy"), filepath.Join(e.bin, "reddy-stale")
	if err := errors.Join(os.Rename(online, online+"-ok"), os.Rename(stale, online)); err != nil {
		t.Fatal(err)
	}
	if out, code := check(); code != exitTextFindings || !strings.Contains(out, "сверено по кэшу") || !strings.Contains(out, "3. Письмо в ответе похоже") {
		t.Fatalf("no network: code %d: %s", code, out)
	}
	if err := os.Rename(online+"-ok", online); err != nil {
		t.Fatal(err)
	}
	out, code := check()
	if code != exitTextFindings || !strings.Contains(out, "1. Утверждение без проверки") || !strings.Contains(out, "2. Письмо в ответе похоже") {
		t.Fatalf("code %d: %s", code, out)
	}
	if out, code = check("--confirmed", "1 — go test в 12:05"); code != exitTextError || !strings.Contains(out, "2") {
		t.Fatalf("one of two confirmed: code %d: %s", code, out)
	}
	if out, code = check("--confirmed", "1 — go test в 12:05", "--confirmed", "2 — повтор нарочно"); code != exitAllowed {
		t.Fatalf("code %d: %s", code, out)
	}
	judged := calls
	for _, hook := range []string{hookClaimStop, hookUnsentCheck} {
		if out := stop(hook); strings.Contains(out, "block") || calls != judged {
			t.Errorf("%s: judge calls %d, want %d: %s", hook, calls, judged, out)
		}
	}
	answer = strings.Replace(answer, "вахтёр", "сторож", 1)
	for _, hook := range []string{hookClaimStop, hookUnsentCheck} {
		if out := stop(hook); !strings.Contains(out, "block") {
			t.Errorf("%s let a changed text through: %s", hook, out)
		}
	}
}

func TestTextCheckOutsideSession(t *testing.T) {
	code := exitAllowed
	cmd := newTextCheckCmd(&code)
	cmd.PersistentFlags().String("config", "", "test config")
	cmd.SetContext(hookctx.WithRequest(context.Background(), newClaimEnv(t).request(&bytes.Buffer{})))
	cmd.SetIn(strings.NewReader("текст"))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"-"})
	if err := cmd.Execute(); err == nil || code != exitTextError {
		t.Fatalf("code %d, %v", code, err)
	}
}
