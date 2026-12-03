package core

import (
	"fmt"
	"sync"
	"time"
)

// lineQueueLimit — сколько байт строк ждёт записи: при фризе диска на минуты
// память демона не растёт, строки сверх предела отбрасываются со счётом
const lineQueueLimit = 4 << 20

// LineQueue — очередь строк журналов долгоживущего процесса: Append ставит
// строку и диска не ждёт, пишет одна горутина через AppendLine в порядке
// постановки. Без неё готовый ответ хука ждал записи в лог на фризе диска до
// SIGTERM, и отказ терялся (daemon-answer-before-log). nil — запись сразу, как
// у CLI. Цена: строки, не дописанные к SIGKILL или падению, теряются
type LineQueue struct {
	limit int
	// onError — ошибка записи строки; onDropped — строк отброшено с прошлого
	// раза. Зовёт их пишущая горутина, без блокировки очереди
	onError   func(error)
	onDropped func(int)
	append    func(path string, maxSizeMB int, line string) error

	mu      sync.Mutex
	changed *sync.Cond
	lines   []queuedLine
	bytes   int
	dropped int
	closed  bool
	done    chan struct{}
}

type queuedLine struct {
	path      string
	maxSizeMB int
	line      string
}

// NewLineQueue запускает очередь; останавливает её Close
func NewLineQueue(onError func(error), onDropped func(int)) *LineQueue {
	return newLineQueue(lineQueueLimit, AppendLine, onError, onDropped)
}

func newLineQueue(limit int, write func(string, int, string) error, onError func(error), onDropped func(int)) *LineQueue {
	q := &LineQueue{limit: limit, append: write, onError: onError, onDropped: onDropped, done: make(chan struct{})}
	q.changed = sync.NewCond(&q.mu)
	go q.run()
	return q
}

// Append ставит строку в очередь; у nil пишет её сразу (AppendLine). Ошибку
// записи из очереди получает onError
func (q *LineQueue) Append(path string, maxSizeMB int, line string) error {
	if q == nil {
		return AppendLine(path, maxSizeMB, line)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.bytes+len(line) > q.limit {
		q.dropped++
		return nil
	}
	q.lines = append(q.lines, queuedLine{path, maxSizeMB, line})
	q.bytes += len(line)
	q.changed.Broadcast()
	return nil
}

func (q *LineQueue) run() {
	defer close(q.done)
	for {
		q.mu.Lock()
		for len(q.lines) == 0 && !q.closed {
			q.changed.Wait()
		}
		if len(q.lines) == 0 {
			q.mu.Unlock()
			return
		}
		next := q.lines[0]
		q.lines = q.lines[1:]
		q.mu.Unlock()

		err := q.write(next)

		q.mu.Lock()
		q.bytes -= len(next.line)
		dropped := 0
		if !q.closed {
			dropped, q.dropped = q.dropped, 0
		}
		q.changed.Broadcast()
		q.mu.Unlock()
		if err != nil {
			q.onError(err)
		}
		if dropped > 0 {
			q.onDropped(dropped)
		}
	}
}

// write пишет строку; паника записи — ошибка строки, а не конец демона
func (q *LineQueue) write(next queuedLine) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic writing a line to %s: %v", next.path, r)
		}
	}()
	return q.append(next.path, next.maxSizeMB, next.line)
}

// Flush ждёт записи всего поставленного, не дольше timeout; false — не успела
func (q *LineQueue) Flush(timeout time.Duration) bool {
	if q == nil {
		return true
	}
	expired := false
	timer := time.AfterFunc(timeout, func() {
		q.mu.Lock()
		expired = true
		q.changed.Broadcast()
		q.mu.Unlock()
	})
	defer timer.Stop()
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.bytes > 0 && !expired {
		q.changed.Wait()
	}
	return q.bytes == 0
}

// Close прекращает приём и ждёт записи оставшегося не дольше timeout; ответ —
// сколько строк потеряно: не записано к сроку и отброшено без отчёта onDropped
func (q *LineQueue) Close(timeout time.Duration) int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	q.closed = true
	q.changed.Broadcast()
	q.mu.Unlock()
	select {
	case <-q.done:
	case <-time.After(timeout):
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	lost := len(q.lines) + q.dropped
	if q.bytes > 0 {
		lost++ // строка в руках пишущей горутины
	}
	return lost
}
