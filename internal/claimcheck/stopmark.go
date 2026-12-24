package claimcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/tailscan"
)

// Виды пометки ответа на экране
const (
	MarkPassed    = "passed"
	MarkNoFact    = "nofact"
	MarkMarked    = "marked"
	MarkReturned  = "returned"
	MarkUnchecked = "unchecked"
	MarkFailed    = "failed"
)

// StopMark — чем кончилась проверка ответа: вид пометки и утверждение, на
// котором она держится
type StopMark struct {
	Kind string `json:"kind"`
	Note string `json:"note,omitempty"`
}

// ReadStopMark — исход последней проверки Stop сессии session, начатой не
// раньше since. Записи нет (хук выключен, убит, журнал не записан) — MarkFailed:
// непроверенный ответ не выдаётся за проверенный
func ReadStopMark(stateDir, session string, since time.Time) (StopMark, error) {
	// Время записи — с точностью до секунды
	since = since.Truncate(time.Second)
	mark := StopMark{Kind: MarkFailed}
	err := tailscan.Scan(JournalPath(stateDir), func(buf []byte) bool {
		lines := bytes.Split(buf, []byte("\n"))
		for i := len(lines) - 1; i >= 0; i-- {
			var e Entry
			if len(lines[i]) == 0 || json.Unmarshal(lines[i], &e) != nil {
				continue
			}
			at, err := time.Parse(time.RFC3339, e.Time)
			if err != nil || e.Event != EventStop || e.SessionID != session {
				continue
			}
			if !at.Before(since) {
				mark = e.stopMark()
			}
			return true
		}
		// Проверка только что кончилась: её запись — в первом же окне
		return true
	})
	if err != nil {
		return mark, fmt.Errorf("read claim-check journal: %w", err)
	}
	return mark, nil
}

func (e Entry) stopMark() StopMark {
	switch {
	case e.Outcome == OutcomeBlock:
		note := ""
		if e.openFinal() {
			note = strings.TrimSpace(*e.Final)
		}
		return StopMark{Kind: MarkReturned, Note: note}
	case e.Outcome != OutcomePass && e.Outcome != OutcomeSecondAnswer, e.Final == nil:
		return StopMark{Kind: MarkFailed}
	case e.openFinal():
		return StopMark{Kind: MarkUnchecked, Note: strings.TrimSpace(*e.Final)}
	case strings.TrimSpace(*e.Final) == "":
		return StopMark{Kind: MarkNoFact}
	case *e.Marked:
		// Ответ сам оговаривает итог: «по памяти», «со слов X». Источник при этом
		// бывает, но судья путает его с просьбой ответить по памяти, поэтому
		// оговорка важнее
		return StopMark{Kind: MarkMarked}
	}
	return StopMark{Kind: MarkPassed}
}
