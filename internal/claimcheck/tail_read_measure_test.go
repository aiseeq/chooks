package claimcheck

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// historyMB — объём прошлых ходов перед последним: живые транскрипты
// доходят до 667 МБ (13.12.2026), хук читал их целиком дважды на каждый Stop
const historyMB = 64

// historyOutput — вывод вызова в прошлом ходе: 4 КБ, как в среднем у живых
// транскриптов (~3 КБ на строку); ход — 4 строки, так что окно контекста
// (contextWindowLines строк до ответа) занимает ~2 МБ
const historyOutput = 4 << 10

// readLimitMB — предел чтения хука на последнем ходе: ход и окно контекста
// перед ним, не история сессии
const readLimitMB = 16

// longTranscript пишет historyMB прошлых ходов (вызов и вывод по
// historyOutput) и последний ход stopTranscript
func longTranscript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	write := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	// Вывод в JSON не меняется при экранировании: его дописывают в готовую
	// строку, а не кодируют заново на каждом из прошлых ходов
	const outputMark = "@OUTPUT@"
	output := strings.Repeat("x", historyOutput)
	writeOutput := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		before, after, found := strings.Cut(string(b), outputMark)
		if !found {
			t.Fatal("no output mark in the tool result")
		}
		for _, part := range []string{before, output, after, "\n"} {
			if _, err := w.WriteString(part); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range historyMB << 20 / historyOutput {
		at := fmt.Sprintf("2025-12-31T%02d:%02d:%02dZ", i/3600%24, i/60%60, i%60)
		id := fmt.Sprintf("h%d", i)
		write(ev("user", at, fmt.Sprintf("прошлый ход %d", i)))
		write(ev("assistant", at, []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "cat big"}}}))
		writeOutput(map[string]any{"type": "user", "timestamp": at, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": outputMark}}}})
		write(ev("assistant", at, []any{map[string]any{"type": "text", "text": fmt.Sprintf("ответ %d", i)}}))
	}
	write(ev("user", "2026-01-01T00:00:00Z", "сделай"))
	write(ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "Bash", "input": map[string]any{"command": "go test"}}}))
	write(map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "ok"}}}})
	write(ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": draftAnswer}}))
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// readChars — rchar процесса: байты, отданные read-вызовами (/proc/self/io)
func readChars(t *testing.T) int64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Skipf("no /proc/self/io: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "rchar: "); ok {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatal("no rchar in /proc/self/io")
	return 0
}

// Вход судьи последнего ответа строится по хвосту транскрипта: длинная
// история сессии перед ходом не читается (тикет io-freeze-user-freeze — Stop
// читал транскрипт в 667 МБ с начала дважды и держал его разобранным в памяти)
func TestStopInputReadsTailOnly(t *testing.T) {
	path := longTranscript(t)
	h := testHook(t, nil)
	before := readChars(t)
	input, err := h.stopInput(context.Background(), StopEvent{SessionID: "s1", TranscriptPath: path, LastMessage: draftAnswer, Draft: lastAnswer}, nil)
	read := readChars(t) - before
	if err != nil {
		t.Fatal(err)
	}
	if input.Answer != lastAnswer || input.AnswerTime != "2026-01-01T00:00:03Z" || len(input.TurnTools) != 1 {
		t.Fatalf("input answer %q at %s, turn tools %d; want last turn", input.Answer, input.AnswerTime, len(input.TurnTools))
	}
	if read > readLimitMB<<20 {
		t.Errorf("stop input read %d MB of a %d MB transcript; want at most %d MB", read>>20, historyMB, readLimitMB)
	}
}

// Вход судьи письма — тоже по хвосту
func TestSendInputReadsTailOnly(t *testing.T) {
	path := longTranscript(t)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	letter := ev("assistant", "2026-01-01T00:00:04Z", []any{map[string]any{"type": "tool_use", "id": "send1", "name": "SendMessage", "input": map[string]any{"to": "git-admin", "message": "письмо"}}})
	b, err := json.Marshal(letter)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	h := testHook(t, nil)
	before := readChars(t)
	_, err = h.sendInput(context.Background(), SendEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "send1", Text: "письмо"})
	read := readChars(t) - before
	if err != nil {
		t.Fatal(err)
	}
	if read > readLimitMB<<20 {
		t.Errorf("send input read %d MB of a %d MB transcript; want at most %d MB", read>>20, historyMB, readLimitMB)
	}
}
