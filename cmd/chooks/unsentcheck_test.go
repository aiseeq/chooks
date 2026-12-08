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
	runUnsentCheck(context.Background(), &core.ToolInput{SessionID: "s1", TranscriptPath: filepath.Join(t.TempDir(), "нет.jsonl"), LastAssistantMessage: answer}, &core.Config{}, unsentRequest(t, &out, string(sentJSON)), logger)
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
