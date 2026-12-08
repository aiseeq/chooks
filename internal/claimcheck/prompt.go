package claimcheck

import _ "embed"

// JudgePrompt — промпт судьи v3: копия ~/agent-data/claim-check-20261122/luna-data/prompt-v3.md.
// Пользователь 22.11 23:41 CET (tl 27d21ddd:21337): «Включайте хук на luna high v3»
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
// без строки ❓ или «Проверил: <id>». Пользователь 27.11 18:38 CET
// (tl 27d21ddd:63954) на карточку tl 27d21ddd:63950: «1» — включить v7
//
//go:embed prompt-v7.md
var JudgePromptV7 string

//go:embed verdict-schema-v7.json
var SchemaV7 []byte

// JudgePromptV8 — v6, но судья видит вывод вызовов хода и проверки прошлых
// ходов (context). Пользователь 07.12 23:00 CET (tl 811fde06:1051) на вариант 2
// вопроса лида: «Окей, давай попробуем 2» (тикет claim-stop-v6-sees-output)
//
//go:embed prompt-v8.md
var JudgePromptV8 string

// FinalOnly — промпт судит только итог хода (v6, v7, v8, v8t): письма
// SendMessage не судятся
func FinalOnly(prompt string) bool {
	return prompt == "v6" || prompt == "v7" || prompt == "v8" || prompt == "v8t"
}

// NoContext — v8t: промпт v8 и вывод вызовов хода, но без проверок прошлых
// ходов (context). Замер 08.12 (тикет claim-stop-v6-sees-output): возвратов
// на треть меньше, чем у v6, при тех же возвратах по делу; полный v8 снимает
// почти все ложные, но теряет и возвраты по делу
func NoContext(prompt string) bool {
	return prompt == "v8t"
}

// CallsOnly — вход судьи без вывода вызовов и без прошлых ходов (v6 и v7);
// v8 видит и то и другое
func CallsOnly(prompt string) bool {
	return prompt == "v6" || prompt == "v7"
}
