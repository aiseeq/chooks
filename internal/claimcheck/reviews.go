package claimcheck

import (
	"context"
	"slices"
	"strings"
)

const (
	// reviewsKeep — сколько последних отчётов идёт судье: после правок агент
	// проверяет только изменённое, а факты сверял первый отчёт
	reviewsKeep       = 5
	reviewReportLimit = 4000
)

// Review — отчёт агента, проверявшего текст
type Review struct {
	ID     string `json:"id"`
	Time   string `json:"time"`
	Report string `json:"report"`
}

// reviewReports — отчёты агентов ids в записях беседы: уведомление о конце
// агента, вывод вызова Agent и команды worker с этим номером. Номера, которого в
// беседе нет, нет и здесь
func reviewReports(ctx context.Context, rows []row, ids, words []string) ([]Review, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var found []Review
	add := func(id, at, text string) {
		found = append(found, Review{ID: id, Time: at, Report: excerptWithWords(mask(text), words, reviewReportLimit)})
	}
	calls := make(map[string]*block)
	for i := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r := &rows[i]
		prompt, ok, err := userPrompt(r)
		if err != nil {
			return nil, err
		}
		if ok && prompt.Type == "task-notification" {
			if id := slices.IndexFunc(ids, func(id string) bool { return strings.Contains(prompt.Text, "<task-id>"+id+"</task-id>") }); id >= 0 {
				add(ids[id], r.E.Timestamp, prompt.Text)
			}
			continue
		}
		for j := range r.Blocks {
			b := &r.Blocks[j]
			if b.Type == "tool_use" {
				calls[b.ID] = b
				continue
			}
			call := calls[b.ToolUseID]
			if b.Type != "tool_result" || call == nil {
				continue
			}
			text, err := plain(b.Content)
			if err != nil {
				return nil, err
			}
			if id := slices.IndexFunc(ids, func(id string) bool { return reportsOf(call, id, text) }); id >= 0 {
				add(ids[id], r.E.Timestamp, text)
			}
		}
	}
	return found[max(0, len(found)-reviewsKeep):], nil
}

// reportsOf — вывод text вызова call — отчёт агента id, а не упоминание номера
func reportsOf(call *block, id, text string) bool {
	switch call.Name {
	case "Agent":
		// Запуск в фоне только называет номер, отчёт придёт уведомлением
		return strings.Contains(text, "agentId: "+id) && !strings.HasPrefix(text, "Async agent launched")
	case "Bash":
		input := string(call.Input)
		return strings.Contains(input, "worker ") && strings.Contains(input, id)
	}
	return false
}
