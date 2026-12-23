package skillreload

// truncatedMarker — пометка Claude Code в конце копии скилла, урезанной
// сжатием (2.1.308, qBn)
const truncatedMarker = "[... skill content truncated for compaction; use Read on the skill path if you need the full text]"

// outputBudget — предел выдачи одного события, с запасом: additionalContext
// хука длиннее 10 000 символов (длина строки JS) Claude Code уносит в файл
// tool-results, агенту остаётся превью на 2 КБ (2.1.308: Tge, Y7s=1e4)
var outputBudget = 9000
