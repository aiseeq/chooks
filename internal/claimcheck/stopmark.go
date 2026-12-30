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
	// Late — ответ вернули только из-за времени рядом с текстом: сам текст
	// проверен, хотя ход и продолжается
	Late bool `json:"late,omitempty"`
	// Facts — все утверждения возврата по порядку: подтверждают их по номерам
	Facts []Fact `json:"facts,omitempty"`
	// Partial — остальное в текстах не сверено, подтверждения мало
	Partial bool `json:"partial,omitempty"`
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
	if e.Outcome != OutcomeBlock || e.flagged() && !e.Second {
		return e.judgedMark()
	}
	// Вернули только из-за времени. Факт второго ответа в причину не входит
	for _, m := range e.TimeMarks {
		if m.InDraft && !e.flagged() {
			return StopMark{Kind: MarkReturned, Note: "время «" + m.Text + "» позже отправки"}
		}
	}
	e.Outcome = OutcomePass
	mark := e.judgedMark()
	mark.Late = true
	return mark
}

// flagged — в тексте есть утверждение без проверки, и источника рядом с ним нет
func (e Entry) flagged() bool { return e.openFinal() && !e.Beside }

// judgedMark — пометка по исходу судьи
func (e Entry) judgedMark() StopMark {
	switch {
	case e.Outcome != OutcomeBlock && e.Partial && !e.flagged():
		return StopMark{Kind: MarkFailed}
	case e.Outcome == OutcomeBlock:
		return StopMark{Kind: MarkReturned, Note: strings.TrimSpace(*e.Final), Facts: e.Facts, Partial: e.Partial}
	case e.Outcome != OutcomePass && e.Outcome != OutcomeSecondAnswer, e.Final == nil:
		return StopMark{Kind: MarkFailed}
	case e.Beside:
		return StopMark{Kind: MarkMarked}
	case e.flagged():
		return StopMark{Kind: MarkUnchecked, Note: strings.TrimSpace(*e.Final)}
	case strings.TrimSpace(*e.Final) == "":
		return StopMark{Kind: MarkNoFact}
	case *e.Marked:
		// Ответ сам оговаривает итог: «по памяти», «со слов X». Источник при этом
		// бывает, но это чужие слова, а не своя проверка: оговорка важнее
		return StopMark{Kind: MarkMarked}
	}
	return StopMark{Kind: MarkPassed}
}
