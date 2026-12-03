package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// lineSink — запись строк очереди, которая стоит до thaw, как при фризе диска
type lineSink struct {
	thaw    chan struct{}
	err     error
	mu      sync.Mutex
	lines   []string
	errs    []error
	dropped []int
}

func (s *lineSink) write(path string, maxSizeMB int, line string) error {
	<-s.thaw
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf("%s|%d|%s", path, maxSizeMB, line))
	return s.err
}

func (s *lineSink) onError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs = append(s.errs, err)
}

func (s *lineSink) onDropped(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropped = append(s.dropped, n)
}

func (s *lineSink) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines)
}

// Запись стоит — Append не ждёт; после размораживания строки разных файлов
// идут в порядке постановки, и Close дожидается их
func TestLineQueueKeepsOrderPastFrozenWrite(t *testing.T) {
	sink := &lineSink{thaw: make(chan struct{})}
	q := newLineQueue(1<<20, sink.write, sink.onError, sink.onDropped)
	want := []string{"a|1|one", "b|2|two", "a|1|three"}
	for _, line := range want {
		part := strings.Split(line, "|")
		if err := q.Append(part[0], int(part[1][0]-'0'), part[2]); err != nil {
			t.Fatal(err)
		}
	}
	if q.Flush(20 * time.Millisecond) {
		t.Error("Flush reports written lines while the write is frozen")
	}
	close(sink.thaw)
	if lost := q.Close(5 * time.Second); lost != 0 {
		t.Errorf("lost %d", lost)
	}
	if got := sink.written(); !slices.Equal(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
	if len(sink.errs) != 0 || len(sink.dropped) != 0 {
		t.Errorf("errors %v dropped %v", sink.errs, sink.dropped)
	}
}

// Сверх предела строки отбрасываются со счётом, а после размораживания место
// освобождается
func TestLineQueueLimit(t *testing.T) {
	sink := &lineSink{thaw: make(chan struct{})}
	q := newLineQueue(10, sink.write, sink.onError, sink.onDropped)
	for range 5 {
		_ = q.Append("f", 0, "1234")
	}
	close(sink.thaw)
	if !q.Flush(5 * time.Second) {
		t.Fatal("not flushed")
	}
	_ = q.Append("f", 0, "1234")
	if lost := q.Close(5 * time.Second); lost != 0 {
		t.Errorf("lost %d", lost)
	}
	if got := sink.written(); len(got) != 3 {
		t.Errorf("written %q, want 2 lines before the limit and 1 after", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !slices.Equal(sink.dropped, []int{3}) {
		t.Errorf("dropped reports %v, want [3]", sink.dropped)
	}
}

// Запись стоит и к сроку Close: ответ — счёт незаписанных строк, вместе со
// строкой в руках пишущей горутины; после Close строки не принимаются
func TestLineQueueCloseTimeout(t *testing.T) {
	sink := &lineSink{thaw: make(chan struct{})}
	q := newLineQueue(1<<20, sink.write, sink.onError, sink.onDropped)
	for range 3 {
		_ = q.Append("f", 0, "line")
	}
	if !waitLine(func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.lines) == 2 }) {
		t.Fatal("the writer did not take a line")
	}
	start := time.Now()
	if lost := q.Close(50 * time.Millisecond); lost != 3 {
		t.Errorf("lost %d, want 3", lost)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Close took %s", elapsed)
	}
	_ = q.Append("f", 0, "late")
	close(sink.thaw)
	waitQueueDone(t, q)
	if got := sink.written(); len(got) != 3 || slices.Contains(got, "f|0|late") {
		t.Errorf("written %q", got)
	}
}

func waitQueueDone(t *testing.T, q *LineQueue) {
	t.Helper()
	select {
	case <-q.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer goroutine did not end")
	}
}

func waitLine(cond func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// Ошибка записи уходит в onError и очередь не останавливает
func TestLineQueueWriteError(t *testing.T) {
	sink := &lineSink{thaw: make(chan struct{}), err: errors.New("disk full")}
	close(sink.thaw)
	q := newLineQueue(1<<20, sink.write, sink.onError, sink.onDropped)
	_ = q.Append("f", 0, "one")
	_ = q.Append("f", 0, "two")
	if lost := q.Close(5 * time.Second); lost != 0 {
		t.Errorf("lost %d", lost)
	}
	waitQueueDone(t, q)
	if len(sink.written()) != 2 || len(sink.errs) != 2 || !errors.Is(sink.errs[0], sink.err) {
		t.Errorf("written %q errors %v", sink.lines, sink.errs)
	}
}

// Паника записи — ошибка своей строки, следующие пишутся
func TestLineQueueWritePanic(t *testing.T) {
	sink := &lineSink{thaw: make(chan struct{})}
	close(sink.thaw)
	q := newLineQueue(1<<20, func(path string, maxSizeMB int, line string) error {
		if line == "boom" {
			panic("broken write")
		}
		return sink.write(path, maxSizeMB, line)
	}, sink.onError, sink.onDropped)
	_ = q.Append("f", 0, "boom")
	_ = q.Append("f", 0, "next")
	if lost := q.Close(5 * time.Second); lost != 0 {
		t.Errorf("lost %d", lost)
	}
	waitQueueDone(t, q)
	if got := sink.written(); !slices.Equal(got, []string{"f|0|next"}) || len(sink.errs) != 1 || !strings.Contains(sink.errs[0].Error(), "broken write") {
		t.Errorf("written %q errors %v", got, sink.errs)
	}
}

// nil — запись сразу; настоящая очередь пишет файл через AppendLine
func TestLineQueueFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "a.log")
	var none *LineQueue
	if err := none.Append(path, 0, "direct"); err != nil {
		t.Fatal(err)
	}
	if !none.Flush(0) || none.Close(0) != 0 {
		t.Error("nil queue: Flush or Close")
	}
	q := NewLineQueue(func(err error) { t.Error(err) }, func(n int) { t.Error("dropped", n) })
	if err := q.Append(path, 0, "queued"); err != nil {
		t.Fatal(err)
	}
	if lost := q.Close(5 * time.Second); lost != 0 {
		t.Errorf("lost %d", lost)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "direct\nqueued\n" {
		t.Errorf("file %q, %v", data, err)
	}
}
