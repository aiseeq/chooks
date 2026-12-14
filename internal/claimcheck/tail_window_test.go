package claimcheck

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Ответ, за которым записано больше первого окна хвоста (служебные записи по
// 512 КБ), находится: окно первого прохода растёт, а не ждёт срока впустую
func TestStopInputFindsAnswerBeyondFirstTailWindow(t *testing.T) {
	path := stopTranscript(t)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	filler := strings.Repeat("y", 512<<10)
	for range 6 {
		b, err := json.Marshal(map[string]any{"type": "system", "subtype": "note", "content": filler})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	input, err := testHook(t, nil).stopInput(ctx, StopEvent{SessionID: "s1", TranscriptPath: path, LastMessage: lastAnswer})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(input.Answer, lastAnswer) {
		t.Fatalf("answer %q, want %q", input.Answer, lastAnswer)
	}
}
