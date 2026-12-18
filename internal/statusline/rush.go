package statusline

import (
	"path/filepath"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/chooks/internal/core"
)

// rushPart — действующий режим rush (akit, пакет pressure) одной частью
// строки статуса: «🚨 rush: demo до закрытия demo-release». Режим выключен или
// его тикет закрыт — пусто. Сбой чтения строку не срывает: часть не
// показывается, сбой — Debug: строка обновляется каждые 2 с в каждой сессии, и
// Warn за часы вытеснил бы лог, а сам сбой показывает busy (тикет
// rush-mode-statusline). Режим один на машину: файл akit находит по env процесса, не запроса
func rushPart(now time.Time, logger core.Logger) string {
	rush, active, err := pressure.CurrentRush(now)
	if err != nil {
		logger.Debug("rush mode unreadable, not shown", "error", err)
		return ""
	}
	if !active {
		return ""
	}
	return "🚨 rush: " + filepath.Base(rush.Root) + " до закрытия " + rush.Ticket
}
