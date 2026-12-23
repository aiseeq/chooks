package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aiseeq/akit/v2/modelgrant"
	"github.com/aiseeq/chooks/internal/core"
)

// modelGranted — допущена ли модель вне списка на задачу, которую называет
// prompt вызова Agent: слово пользователя 23.12.2026 (tl cfb26daa:18253) —
// «должна быть возможность запускать задачи с любой моделью по моему слову».
// Допуск — строка тикета, её пишет tk model. Команды Bash и правки настроек
// задачу не называют, допуска у них нет. Без допуска возвращает подсказку
func (t *ModelGuardTool) modelGranted(input *core.ToolInput, model string) (granted bool, hint string) {
	if input.ToolName != "Agent" {
		return false, ""
	}
	model = strings.TrimSpace(model)
	var call struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(input.ToolInput, &call); err != nil {
		t.Logger().Warn("model_guard: prompt вызова Agent не прочитан, допуск не искали", "error", err)
		return false, grantHint(model, nil)
	}
	grant, err := modelgrant.Find(call.Prompt, model)
	if err != nil {
		var refusal *modelgrant.Refusal
		if !errors.As(err, &refusal) || refusal.Reason == modelgrant.TicketUnreadable {
			t.Logger().Warn("model_guard: допуск модели не прочитан", "model", model, "error", err)
		}
		return false, grantHint(model, refusal)
	}
	t.Logger().Info("model_guard: модель вне списка допущена словом пользователя",
		"model", model, "ticket", grant.Ticket, "word", grant.Word, "session", input.SessionID)
	return true, ""
}

// grantHint — как запустить модель вне списка, если пользователь сам назвал её
// для задачи, и чего не хватило в этом вызове
func grantHint(model string, refusal *modelgrant.Refusal) string {
	ticket := "<тикет>"
	var missing string
	if refusal != nil {
		if refusal.Ticket != "" {
			ticket = refusal.Ticket
		}
		switch refusal.Reason {
		case modelgrant.NoTicketLine:
			// Обычный вызов без тикета: хватает общей подсказки
		case modelgrant.SeveralTicketLines:
			missing = "В prompt несколько строк «Тикет:», оставь одну. "
		case modelgrant.BadTicketLine:
			missing = "Строка «Тикет:» в prompt не называет тикет: нужно только <проект>/<slug>. "
		case modelgrant.TicketNotFound:
			missing = fmt.Sprintf("Тикет %s не найден, проверь проект и slug. ", ticket)
			ticket = "<тикет>"
		case modelgrant.TicketClosed:
			missing = fmt.Sprintf("Тикет %s закрыт, его допуск кончился: нужен открытый. ", ticket)
			ticket = "<открытый тикет>"
		case modelgrant.ModelNotGranted:
			missing = fmt.Sprintf("В тикете %s нет допуска этой модели. ", ticket)
		default:
			return fmt.Sprintf("Допуск модели %s не прочитан, почини причину и повтори вызов: %v", model, refusal)
		}
	}
	return fmt.Sprintf("%sЕсли пользователь сам назвал модель %s для этой задачи, запиши его слово: tk model %s %s --word <сессия>:<строка из tl>, и добавь в prompt «%s <проект>/<slug>» отдельной строкой с начала строки, вне цитаты и блока кода",
		missing, model, ticket, model, modelgrant.TicketPrefix)
}
