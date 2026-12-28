package claimcheck

// Находки независимой приёмки ee6b0fc (worker 1214-1006): недописанная строка
// длиннее первого окна, окно поиска события на строках по 1 МиБ, слова
// LastMessage при поиске вызова за окном

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Недописанная последняя строка длиннее первого окна: после дописывания
// событие находится, курсор не встаёт посреди записи
func TestScanTailFindsLongPartialLineAfterAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r5.jsonl")
	head := `{"type":"assistant","padding":"` + strings.Repeat("a", 1<<20+2) + `",`
	if err := os.WriteFile(path, []byte(r4Prompt+head), 0o600); err != nil {
		t.Fatal(err)
	}
	cursor := transcriptCursor{}
	seen := 0
	visit := func(r *row) {
		if messageText(r.Blocks) == "zebra" {
			seen++
		}
	}
	for {
		if err := scanTranscriptTail(path, &cursor, visit); err != nil {
			t.Fatal(err)
		}
		if !cursor.canExpand(false) {
			break
		}
		cursor.expand = true
	}
	if cursor.offset != int64(len(r4Prompt)) {
		t.Fatalf("cursor offset %d, want start of the partial line %d", cursor.offset, len(r4Prompt))
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.TrimPrefix(r4Answer, `{"type":"assistant",`)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := scanTranscriptTail(path, &cursor, visit); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Fatalf("answer seen %d times, want 1", seen)
	}
}

// Ответ, за которым 28 строк по 1 МиБ, лежит в пределах 32 МиБ от конца и
// находится: неполная строка на краю каждого куска не съедает окно
func TestStopInputFindsAnswerBehindMegabyteLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r5.jsonl")
	if err := os.WriteFile(path, []byte(r4Prompt+r4Answer+strings.Repeat(r4Big, 28)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	input, err := testHook(t, nil).stopInput(ctx, StopEvent{TranscriptPath: path, LastMessage: "zebra", Draft: "zebra"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if input.Answer != "zebra" || input.UserPrompt == nil || input.UserPrompt.Text != "original" {
		t.Fatalf("answer %q, prompt %+v", input.Answer, input.UserPrompt)
	}
}

// С LastMessage слова для поиска вызова за окном — только из последнего
// сообщения, как у входа по всему файлу
func TestTailInputOutsideCallLastMessageWords(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r5.jsonl")
	for _, earlier := range []string{"early", "early."} {
		prior := r4Call + r4Big + r4Hist + r4Result + r4Turn + r4Q + strings.ReplaceAll(r4Answer, "zebra", earlier)
		if err := os.WriteFile(path, []byte(prior+r4Answer), 0o600); err != nil {
			t.Fatal(err)
		}
		opt := Options{LastMessage: true}
		want, err := BuildInput(ctx, path, strings.Count(prior, "\n")+1, opt)
		if err != nil {
			t.Fatal(err)
		}
		got, err := BuildInputAtOffset(ctx, path, int64(len(prior)), opt)
		if err != nil {
			t.Fatal(err)
		}
		r4Equal(t, want, got)
	}
}
