package claimcheck

import _ "embed"

// JudgePrompt — промпт судьи v3.
//
//go:embed prompt-v3.md
var JudgePrompt string

// Schema — строгая JSON-схема ответа судьи для `codex exec --output-schema`:
// claims[] с text, verdict из четырёх слов, basis и could_check. Строгая схема
// снижает, но не исключает неизвестный вердикт: ParseClaims его всё равно
// отделяет
//
//go:embed verdict-schema.json
var Schema []byte

//go:embed prompt-v6.md
var JudgePromptV6 string

//go:embed verdict-schema-v6.json
var SchemaV6 []byte

// JudgePromptV7 — v6 и вторая задача: вопрос пользователю или черновик людям
// без строки ❓ или «Проверил: <id>».
//
//go:embed prompt-v7.md
var JudgePromptV7 string

//go:embed verdict-schema-v7.json
var SchemaV7 []byte

// JudgePromptV8 — v6, но судья видит вывод вызовов хода и проверки прошлых
// ходов (context), чтобы учитывать их результаты.
//
//go:embed prompt-v8.md
var JudgePromptV8 string

// JudgePromptV9 — v8 и правило «Ход процесса»: итог о процессе, который ещё
// идёт («скоро закончится», «около 3 минут»), засчитывается только по выводу,
// показывающему нынешнее состояние процесса. Вход — как у v8t, без context.
// Запуск мимо очереди (суб-агент, ожидание, своя команда в фоне без graft и
// worker) меньше минуты назад засчитывается как идущий; graft и worker —
// только по выводу о работе. Пометка одного утверждения итога не переходит
// на соседние утверждения.
//
//go:embed prompt-v9.md
var JudgePromptV9 string

// PromptOutbound — промпт судьи текста людям от имени пользователя (Outbound):
// схема ответа v6, вход с прошлыми ходами (context) — утверждения текста
// людям чаще опираются на проверку прошлых ходов
const PromptOutbound = "outbound"

// JudgePromptOutbound — судья текста людям: каждое утверждение о состоянии и
// о действиях других людей должно подтверждаться вызовом в сессии или
// помечаться источником в тексте
//
//go:embed prompt-outbound.md
var JudgePromptOutbound string

// PromptText — текст промпта судьи по версии из настройки; пусто и v3 — v3
func PromptText(version string) string {
	switch version {
	case "v6":
		return JudgePromptV6
	case "v7":
		return JudgePromptV7
	case "v8", "v8t":
		return JudgePromptV8
	case "v9":
		return JudgePromptV9
	case PromptOutbound:
		return JudgePromptOutbound
	}
	return JudgePrompt
}

// FinalOnly — ответ судьи по схеме v6: одно утверждение. PromptOutbound судит
// тексты людям, с остальными (v6, v7, v8, v8t, v9) письма SendMessage не судятся
func FinalOnly(prompt string) bool {
	return prompt == "v6" || prompt == "v7" || prompt == "v8" || prompt == "v8t" || prompt == "v9" || prompt == PromptOutbound
}
