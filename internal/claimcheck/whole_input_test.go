package claimcheck

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// wholeInput — эталон для чтения хвостом: вход, для которого прочитан весь
// транскрипт от начала до записи line
func wholeInput(ctx context.Context, path string, line int, options Options) (*Input, error) {
	offset, err := transcriptLineOffset(ctx, path, line)
	if err != nil {
		return nil, err
	}
	rows, target, err := readTailRows(ctx, path, offset, Options{Unbounded: true, Pending: options.Pending})
	if err != nil {
		return nil, err
	}
	in, err := buildInputFromRows(ctx, rows, target.Line, options)
	if err == nil && in.TurnLine > 0 {
		in.TurnOffset = rows[in.TurnLine-1].Offset
	}
	return in, err
}

// Вход команды claim-check-input тот же, что у хука, а расход памяти от длины
// транскрипта не зависит
func TestBuildInputMemoryIndependentOfTranscriptSize(t *testing.T) {
	ctx := context.Background()
	turn := r4Hist + r4Result + r4Turn + r4Q
	old := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-01-01T10:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":"%d %s"}]}}`+"\n", i, strings.Repeat("слово ", 200))
		}
		return b.String()
	}
	measure := func(records int) uint64 {
		t.Helper()
		path := filepath.Join(t.TempDir(), "session.jsonl")
		prior := old(records) + turn
		if err := os.WriteFile(path, []byte(prior+r4Answer), 0o600); err != nil {
			t.Fatal(err)
		}
		line := strings.Count(prior, "\n") + 1
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := BuildInput(ctx, path, line, Options{LastMessage: true})
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		want, err := BuildInputAtOffset(ctx, path, int64(len(prior)), Options{LastMessage: true})
		if err != nil {
			t.Fatal(err)
		}
		r4Equal(t, want, got)
		return after.TotalAlloc - before.TotalAlloc
	}
	short := measure(4000)
	long := measure(32000)
	if long > short*3/2 {
		t.Errorf("memory grew with the transcript: %d bytes at 4000 records, %d at 32000", short, long)
	}
}
