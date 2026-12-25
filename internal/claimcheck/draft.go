package claimcheck

import "strings"

const (
	// draftMark — пометка над текстом, который пользователь отправит людям сам
	draftMark = "ЧЕРНОВИК, НА ПРОВЕРКЕ"
	// draftEnd — необязательная строка после текста
	draftEnd = "КОНЕЦ ЧЕРНОВИКА"
	// draftDecor — оформление строки с пометкой: рамка, жирный шрифт,
	// заголовок, значок
	draftDecor = " \t=*_#-—❓✅⏳⚠\ufe0f"
	// draftChannel — канал такого текста для судьи и журнала
	draftChannel = "черновик, отправит сам пользователь"
)

// DraftText — текст для людей под пометкой draftMark; пусто — в ответе его нет.
// Пометка начинает строку («=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===», «**ЧЕРНОВИК, НА
// ПРОВЕРКЕ.** Кому:») или закрывает подпись с адресатом («Текст Ивану,
// ЧЕРНОВИК, НА ПРОВЕРКЕ:»). Упоминание во фразе, цитата и блок кода — рассказ о
// пометке, а не черновик.
//
// Текст для копирования стоит в коде: абзацами `…` или блоком ```. Тогда он и
// есть всё, что взято в код после пометки, — у второго адресата своей пометки
// часто нет, — а сводка вокруг в него не входит. Без кода текст — всё от
// пометки до draftEnd или конца ответа
func DraftText(answer string) string {
	var code, plain []string
	marked, ended := false, false
	var block codeBlock
	for line := range strings.Lines(answer) {
		line = strings.TrimSpace(line)
		text, inCode := block.next(line)
		switch {
		case inCode:
			if marked && text != "" {
				code = append(code, text)
			}
			if marked && !ended {
				plain = append(plain, text)
			}
		case !marked:
			var rest string
			if rest, marked = afterDraftMark(line); marked {
				plain = append(plain, strings.Trim(rest, draftDecor+".:"))
			}
		case strings.Trim(line, draftDecor) == draftEnd:
			ended = true
		case !ended:
			plain = append(plain, line)
		}
	}
	if len(code) > 0 {
		return strings.Join(code, "\n")
	}
	text := strings.TrimSpace(strings.Join(plain, "\n"))
	if strings.Trim(text, draftDecor+"\n") == "" {
		return ""
	}
	return text
}

// codeBlock — разбор кода по строкам: блок ``` или ~~~ и абзац, целиком
// взятый в обратные кавычки, в том числе из нескольких строк
type codeBlock struct{ closing string }

// next — текст строки без кавычек и признак, что строка — код
func (b *codeBlock) next(line string) (string, bool) {
	switch b.closing {
	case "":
		for _, fence := range []string{"```", "~~~"} {
			if strings.HasPrefix(line, fence) {
				b.closing = fence
				return "", true
			}
		}
		rest, quoted := strings.CutPrefix(line, "`")
		if !quoted || rest == "" {
			return line, false
		}
		inner, closed := strings.CutSuffix(rest, "`")
		if strings.Contains(inner, "`") {
			return line, false
		}
		if !closed {
			b.closing = "`"
		}
		return inner, true
	case "`":
		inner, closed := strings.CutSuffix(line, "`")
		if closed || line == "" {
			b.closing = ""
		}
		return inner, true
	default:
		if strings.HasPrefix(line, b.closing) {
			b.closing = ""
			return "", true
		}
		return line, true
	}
}

// afterDraftMark — остаток строки после пометки; false — пометки в строке нет
// или она только упомянута
func afterDraftMark(line string) (string, bool) {
	before, rest, found := strings.Cut(line, draftMark)
	if !found {
		return "", false
	}
	// За пометкой — конец строки, рамка, точка или двоеточие; буква, кавычка,
	// запятая и тире продолжают фразу
	tail := strings.TrimLeft(rest, " \t*_")
	if tail != "" && !strings.ContainsRune(".:=", rune(tail[0])) {
		return "", false
	}
	if strings.Trim(before, draftDecor) == "" {
		return rest, true
	}
	label := strings.HasSuffix(strings.TrimRight(before, " \t*_"), ",") && strings.HasPrefix(tail, ":")
	return rest, label && !strings.HasPrefix(line, ">")
}
