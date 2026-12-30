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

// unsentRequest — запрос хука с HOME, где ~/bin/reddy печатает sent; пустой
// sent — reddy нет
func unsentRequest(t *testing.T, out *bytes.Buffer, sent string) hookctx.Context {
	t.Helper()
	home := t.TempDir()
	if sent != "" {
		if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n[ \"$1 $2 $3\" = 'sent --json --offline' ] || exit 2\nprintf '%s\\n' '" + sent + "'\n"
		if err := os.WriteFile(filepath.Join(home, "bin", "reddy"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return hookctx.New(strings.NewReader(""), out, &bytes.Buffer{}, []string{"HOME=" + home, "PATH=/nonexistent"}, home, 1, 1)
}

func TestRunUnsentCheck(t *testing.T) {
	logger, err := core.NewLogger(core.LoggerConfig{Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "t.jsonl")
	human := `{"type":"user","uuid":"u1","timestamp":"2026-10-29T10:00:00Z","origin":{"kind":"human"},"message":{"content":"что с ответом?"}}`
	if err := os.WriteFile(path, []byte(human+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := &core.Config{}
	ctx := context.Background()

	var out bytes.Buffer
	runUnsentCheck(ctx, &core.ToolInput{SessionID: "s1", TranscriptPath: path, LastAssistantMessage: "Ещё не отправлено: ответ Оле."}, config, unsentRequest(t, &out, ""), logger)
	var got stopBlockOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("вывод %q: %v", out.String(), err)
	}
	if got.Decision != "block" || !strings.Contains(got.Reason, "reddy history") || !strings.Contains(got.Reason, "reddy sent") {
		t.Errorf("вывод = %+v", got)
	}

	out.Reset()
	config.Tools = map[string]core.ToolConfig{unsentCheckTool: {SentOnly: true}}
	runUnsentCheck(ctx, &core.ToolInput{SessionID: "s1", TranscriptPath: path, LastAssistantMessage: "Ещё не отправлено: ответ Оле."}, config, unsentRequest(t, &out, ""), logger)
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || strings.Contains(got.Reason, "reddy history") {
		t.Errorf("sent_only: вывод %q, %v", out.String(), err)
	}

	out.Reset()
	runUnsentCheck(ctx, &core.ToolInput{SessionID: "s1", TranscriptPath: filepath.Join(t.TempDir(), "нет.jsonl"), LastAssistantMessage: "Ещё не отправлено: ответ Оле."}, config, unsentRequest(t, &out, ""), logger)
	if out.Len() != 0 {
		t.Errorf("сбой чтения держит ход: %q", out.String())
	}
}

func TestRunUnsentCheckSentDraft(t *testing.T) {
	logger, err := core.NewLogger(core.LoggerConfig{Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	text := "Привет! Посмотрел логи за вчера: платёж завис на стороне банка, повторная отправка ушла в 10:05, статус обновится к вечеру."
	sentJSON, err := json.Marshal(map[string]any{"messages": []any{map[string]any{"chat": "Аня", "message": map[string]any{
		"date": time.Now().Add(-time.Hour).Format(time.RFC3339), "text": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	answer := "Черновик Ане:\n```\n" + text + "\n```"
	var out bytes.Buffer
	request := unsentRequest(t, &out, string(sentJSON))
	runUnsentCheck(context.Background(), &core.ToolInput{SessionID: "s1", TranscriptPath: filepath.Join(t.TempDir(), "нет.jsonl"), LastAssistantMessage: answer}, &core.Config{}, request, logger)
	state, err := request.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "unsent-check", "letters.json")); err != nil {
		t.Errorf("показанное письмо не запомнено: %v", err)
	}
	var got stopBlockOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("вывод %q: %v", out.String(), err)
	}
	if got.Decision != "block" || !strings.Contains(got.Reason, "«Аня»") {
		t.Errorf("вывод = %+v", got)
	}

	out.Reset()
	runUnsentCheck(context.Background(), &core.ToolInput{SessionID: "s1", TranscriptPath: filepath.Join(t.TempDir(), "нет.jsonl"), LastAssistantMessage: answer}, &core.Config{}, unsentRequest(t, &out, ""), logger)
	if out.Len() != 0 {
		t.Errorf("без reddy ход держится: %q", out.String())
	}
}

// Сбой reddy — причина из последней строки stderr в ошибке: без неё в логе
// только «exit status 1» (приёмка 08.12)
func TestReddySentFailureReason(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf 'reddy: чат X без кэша\\nreddy: нет списка пропуска\\n' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "reddy"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	request := hookctx.New(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, []string{"HOME=" + home, "PATH=/nonexistent"}, home, 1, 1)
	_, err := reddySent(context.Background(), request)
	if err == nil || !strings.HasSuffix(err.Error(), ": reddy: нет списка пропуска") {
		t.Fatalf("ошибка = %v", err)
	}
}

// resetReddySentCache — пустой общий кэш демона до и после теста
func resetReddySentCache(t *testing.T) {
	t.Helper()
	reset := func() {
		reddySentCache.mu.Lock()
		defer reddySentCache.mu.Unlock()
		reddySentCache.ok, reddySentCache.messages, reddySentCache.key = false, nil, sentKey{}
	}
	reset()
	t.Cleanup(reset)
}

// Прогрев после пакета инструментов: в демоне запускает reddy, когда база
// сменилась, и Stop берёт готовый вывод; в CLI не запускается
func TestPrewarmReddySent(t *testing.T) {
	resetReddySentCache(t)
	logger, err := core.NewLogger(core.LoggerConfig{Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	runs := filepath.Join(home, "runs")
	db := filepath.Join(home, ".local", "share", "reddy", "reddy.db")
	for _, dir := range []string{filepath.Join(home, "bin"), filepath.Dir(db)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(db, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1 $2 $3\" = 'sent --json --offline' ] || exit 2\necho run >> '" + runs + "'\nprintf '%s\\n' '{\"messages\":[]}'\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "reddy"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	request := hookctx.New(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, []string{"HOME=" + home, "PATH=/nonexistent", "REDDY_SKIP="}, home, 1, 1)
	count := func() int {
		data, err := os.ReadFile(runs)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(data), "run")
	}
	daemon := context.WithValue(context.Background(), daemonCallKey{}, &daemonCall{})
	prewarm := func(ctx context.Context) {
		if task := prewarmReddySent(ctx, request, logger); task != nil {
			task.wait()
		}
	}

	prewarm(context.Background())
	if n := count(); n != 0 {
		t.Fatalf("CLI: запусков reddy %d, want 0", n)
	}
	prewarm(daemon)
	prewarm(daemon)
	if n := count(); n != 1 {
		t.Fatalf("демон, база прежняя: запусков %d, want 1", n)
	}
	if _, err := reddySent(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("Stop после прогрева: запусков %d, want 1", n)
	}
	if err := os.WriteFile(db, []byte("12"), 0o600); err != nil {
		t.Fatal(err)
	}
	prewarm(daemon)
	if _, err := reddySent(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 2 {
		t.Fatalf("база сменилась: запусков %d, want 2", n)
	}

	// Подкоманда post-tool-batch в демоне запускает прогрев после ответа
	if err := os.WriteFile(db, []byte("123"), 0o600); err != nil {
		t.Fatal(err)
	}
	batch := hookctx.New(strings.NewReader(`{"session_id":"s1","cwd":"`+home+`","hook_event_name":"PostToolBatch"}`), &bytes.Buffer{}, &bytes.Buffer{},
		[]string{"HOME=" + home, "PATH=/nonexistent", "REDDY_SKIP=", "XDG_RUNTIME_DIR=" + home, "XDG_STATE_HOME=" + home}, home, os.Getpid(), os.Getppid())
	if code := executeHook(daemon, batch, hookPostToolBatch); code != exitAllowed {
		t.Fatalf("post-tool-batch: код %d", code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for count() != 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := count(); n != 3 {
		t.Fatalf("post-tool-batch в демоне: запусков %d, want 3", n)
	}
}
