package questioncheck

import "github.com/aiseeq/akit/v2/secretmask"

// Excerpt — выдержка для судьи и журнала: без значений секретов, до limit
// знаков с пометкой «…[обрезано]», судья должен знать, что видит не всё.
// Значения скрываются до среза: начало ключа после него короче образца и
// прошло бы и дверь Ask
func Excerpt(text string, limit int) string {
	text, _ = secretmask.Mask(text)
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + " …[обрезано]"
}
