package claimcheck

import (
	"fmt"

	"github.com/aiseeq/akit/v2/transcript"
)

// TurnBoundary — роль строки транскрипта в нарезке на ходы ответа, как её
// режет вход судьи (answerTurnStart): ход начинает первая после конца
// прошлого хода реплика человека, письмо пира, уведомление о задаче или
// сжатие, кончает — запись system/turn_duration
type TurnBoundary int

const (
	// TurnInside — строка ни начинает, ни кончает ход
	TurnInside TurnBoundary = iota
	// TurnBegins — строка может начать ход: в ходе считается первая такая
	// после прошлого TurnEnds
	TurnBegins
	// TurnEnds — конец хода (system/turn_duration)
	TurnEnds
)

// ClassifyTurnLine — роль одной строки jsonl в нарезке на ходы. Ошибка —
// строка не JSON (запись дописывается) или кривое содержимое
func ClassifyTurnLine(raw []byte) (TurnBoundary, error) {
	e, err := transcript.ParseRecord(raw)
	if err != nil {
		return TurnInside, fmt.Errorf("decode transcript line: %w", err)
	}
	if e.Type == "system" && e.Subtype == "turn_duration" {
		return TurnEnds, nil
	}
	blocks, err := transcript.ParseBlocks(e.Message.Content)
	if err != nil {
		return TurnInside, fmt.Errorf("parse transcript line content: %w", err)
	}
	begins, err := beginsAnswerTurn(&row{E: e, Blocks: blocks})
	if err != nil || !begins {
		return TurnInside, err
	}
	return TurnBegins, nil
}
