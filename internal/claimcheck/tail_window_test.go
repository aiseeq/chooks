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
	for range 7 {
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
	before := readChars(t)
	input, err := testHook(t, nil).stopInput(ctx, StopEvent{SessionID: "s1", TranscriptPath: path, LastMessage: draftAnswer, Draft: lastAnswer}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// окно 1+1+2 МиБ на поиск и около 1 МиБ на построение входа (замер
	// 5,25 МБ): расширение не перечитывает уже прочитанное
	if read := readChars(t) - before; read > 6<<20 {
		t.Fatalf("read %d bytes", read)
	}
	if input.Answer != lastAnswer || input.AnswerTime != "2026-01-01T00:00:03Z" || len(input.TurnTools) != 1 {
		t.Fatalf("answer %q at %s, turn tools %d; want %q of the last turn", input.Answer, input.AnswerTime, len(input.TurnTools), lastAnswer)
	}
}
