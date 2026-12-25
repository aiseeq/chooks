package claimcheck

// Находки проверки ac64d6d (worker 1214-1102): строка длиннее предела чтения
// дописанного не обрывает поиск события; недописанная строка не
// перечитывается, пока файл не вырос

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func r6Pad(n int) string {
	const prefix = `{"type":"system","pad":"`
	const end = "\"}\n"
	return prefix + strings.Repeat("a", n-len(prefix)-len(end)) + end
}

func r6Append(t *testing.T, path string, data ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range data {
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// Служебная строка дописывается до appendLineMax+1 МиБ, за ней ответ: ответ
// находится, длинная строка пропускается
func TestWaitLineSkipsOversizedAppendedLine(t *testing.T) {
	line := r6Pad(appendLineMax + 1<<20)
	const cut = 2<<20 + 153
	path := filepath.Join(t.TempDir(), "r6.jsonl")
	r6Append(t, path, r4Prompt, r4Call, line[:cut])
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sent := false
	want := int64(len(r4Prompt) + len(r4Call) + len(line))
	got, err := testHook(t, nil).waitLine(ctx, path, Options{}, nil, true, func(r *row) bool {
		if !sent {
			sent = true
			r6Append(t, path, line[cut:], r4Answer)
		}
		if messageText(r.Blocks) != "zebra" {
			return false
		}
		if r.Offset != want {
			t.Errorf("answer offset %d, want %d", r.Offset, want)
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Answer != "zebra" {
		t.Fatalf("answer %q", got.Answer)
	}
}

// Недописанная строка 4 МиБ не меняется между опросами: опросы не читают её
// заново
func TestScanAppendsSkipsUnchangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r6.jsonl")
	r6Append(t, path, r4Prompt, r6Pad(4 << 20)[:4<<20-10])
	cursor := transcriptCursor{}
	if err := scanTranscriptTail(path, &cursor, func(*row) {}); err != nil {
		t.Fatal(err)
	}
	for cursor.canExpand(false) {
		cursor.expand = true
		if err := scanTranscriptTail(path, &cursor, func(*row) {}); err != nil {
			t.Fatal(err)
		}
	}
	if err := scanTranscriptTail(path, &cursor, func(*row) {}); err != nil {
		t.Fatal(err)
	}
	before := readChars(t)
	for range 3 {
		if err := scanTranscriptTail(path, &cursor, func(*row) {}); err != nil {
			t.Fatal(err)
		}
	}
	if read := readChars(t) - before; read > 1<<20 {
		t.Fatalf("three polls of an unchanged file read %d bytes", read)
	}
}
