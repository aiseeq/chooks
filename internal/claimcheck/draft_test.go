package claimcheck

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDraftText(t *testing.T) {
	for _, tc := range []struct{ name, answer, want string }{
		{"рамка из знаков", "Ответ Ивану:\n\n=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\n\nРелиз завтра.", "Релиз завтра."},
		{"голая строка", "Готово.\n\nЧЕРНОВИК, НА ПРОВЕРКЕ\n\nРелиз завтра.", "Релиз завтра."},
		{"сводка вокруг не входит", "⏳ **Идёт прогон.**\n\n**ЧЕРНОВИК, НА ПРОВЕРКЕ.** Ивану в личку:\n\n`Релиз завтра.`\n\n`Глянь задачу`\n\n✅ Прод обновлён.", "Релиз завтра.\nГлянь задачу"},
		{"адресат перед", "❓ **Текст Ивану, ЧЕРНОВИК, НА ПРОВЕРКЕ:**\n\n`Релиз завтра.`\n\nДальше.", "Релиз завтра."},
		{"до конца черновика", "=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\nРелиз завтра.\n=== КОНЕЦ ЧЕРНОВИКА ===\nПрод обновлён.", "Релиз завтра."},
		{"два адресата", "=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\n`Релиз завтра.`\n=== КОНЕЦ ЧЕРНОВИКА ===\n**2. Петру.**\n`Тест готов.`", "Релиз завтра.\nТест готов."},
		{"блок кода", "=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\n```\nРелиз завтра.\n\nГлянь\n```\nДальше.", "Релиз завтра.\nГлянь"},
		{"код из нескольких строк", "**ЧЕРНОВИК, НА ПРОВЕРКЕ**\n`Релиз\nзавтра`\nДальше.", "Релиз\nзавтра"},
		{"код до пометки не входит", "```\ngo test\n```\n**ЧЕРНОВИК, НА ПРОВЕРКЕ**\nРелиз завтра.", "Релиз завтра."},
		{"код внутри строки — не абзац", "**ЧЕРНОВИК, НА ПРОВЕРКЕ**\n`main` и `dev` слиты, релиз завтра", "`main` и `dev` слиты, релиз завтра"},

		{"обычный ответ", "Тест прошёл, файл на месте.", ""},
		{"рассказ в кавычках", "Тексты показываем с пометкой «ЧЕРНОВИК, НА ПРОВЕРКЕ», потом пишем итог.\nДальше.", ""},
		{"рассказ с начала строки", "ЧЕРНОВИК, НА ПРОВЕРКЕ — так помечен текст для людей.\nДальше.", ""},
		{"рассказ в кавычках с начала строки", "«ЧЕРНОВИК, НА ПРОВЕРКЕ» стоит над текстом.\nДальше.", ""},
		{"рассказ без кавычек", "Над текстом стоит ЧЕРНОВИК, НА ПРОВЕРКЕ.\nДальше.", ""},
		{"цитата", "> === ЧЕРНОВИК, НА ПРОВЕРКЕ ===\n> Релиз завтра.", ""},
		{"цитата с адресатом", "> Текст Ивану, ЧЕРНОВИК, НА ПРОВЕРКЕ:\n> Релиз завтра.", ""},
		{"пометка в блоке кода", "Вид рамки:\n```\n=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\nРелиз завтра.\n```\nДальше.", ""},
		{"пометка в кавычках кода", "`ЧЕРНОВИК, НА ПРОВЕРКЕ`\nДальше.", ""},
		{"пометка без текста", "Готово.\n=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===\n", ""},
		{"слова рамки мода", "ЧЕРНОВИК === НА ПРОВЕРКЕ === 12:00 ===\nДальше.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DraftText(tc.answer); got != tc.want {
				t.Fatalf("DraftText(%q) = %q, want %q", tc.answer, got, tc.want)
			}
		})
	}
}

// Судья Stop получает текст для людей, а не сводку вокруг; возврат — по нему
func TestStopJudgesDraftText(t *testing.T) {
	const draft = "Релиз выкачен, Пётр согласовал"
	answer := "⏳ **Идёт повторный прогон.**\n\n**ЧЕРНОВИК, НА ПРОВЕРКЕ.** Ивану:\n\n`" + draft + "`\n\nЛог лежит рядом."
	for _, tc := range []struct {
		name, reply string
		active      bool
		block       bool
	}{
		{"без проверки", `{"final":"Пётр согласовал","sourced":false,"marked":false,"evidence":"переписка"}`, false, true},
		{"подтверждён", `{"final":"Пётр согласовал","sourced":true,"marked":false,"evidence":"переписка"}`, false, false},
		{"второй ответ не возвращается", `{"final":"Пётр согласовал","sourced":false,"marked":false,"evidence":"переписка"}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judge := &outboundJudge{reply: func(string) string { return tc.reply }}
			h := testHook(t, judge)
			h.Prompt = PromptOutbound
			path := fixture(t,
				ev("user", "2026-01-01T00:00:00Z", "напиши Ивану"),
				ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "text", "text": answer}}),
			)
			got := h.Stop(context.Background(), StopEvent{SessionID: "s1", TranscriptPath: path, LastMessage: answer, Draft: DraftText(answer), StopHookActive: tc.active})
			if got.Block != tc.block || tc.block && !strings.Contains(got.Reason, "«Пётр согласовал»") {
				t.Fatalf("outcome %+v", got)
			}
			var in map[string]any
			if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
				t.Fatal(err)
			}
			if in["answer"] != draft || in["channel"] != draftChannel {
				t.Fatalf("judge input: %s", judge.body)
			}
			if entries := journal(t, h); len(entries) != 1 || entries[0].Event != EventStop || entries[0].Channel != draftChannel {
				t.Fatalf("journal %+v", entries)
			}
		})
	}
}
