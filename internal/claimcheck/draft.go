package claimcheck

import (
	"regexp"
	"strings"
	"sync"
)

const (
	// draftMark и verifiedMark — пометки над текстом, который пользователь
	// отправит людям сам: до проверки свежим агентом и после неё
	draftMark    = "ЧЕРНОВИК, НА ПРОВЕРКЕ"
	verifiedMark = "ТЕКСТ ПРОВЕРЕН"
	// draftEnd — необязательная строка после текста
	draftEnd = "КОНЕЦ ЧЕРНОВИКА"
	// draftDecor — оформление строки с пометкой: рамка, жирный шрифт,
	// заголовок, значок
	draftDecor = " \t=*_#-—❓✅⏳⚠\ufe0f"
	// draftChannel — канал такого текста для судьи и журнала
	draftChannel = "сообщение, отправит сам пользователь"
)

// Draft — текст для людей в ответе агента
type Draft struct {
	// Text — сам текст; пусто — в ответе его нет
	Text string
	// Pending — есть пометка draftMark, Verified — есть verifiedMark
	Pending, Verified bool
}

// FindDraft ищет текст для людей под пометкой draftMark или verifiedMark. Пометка начинает строку («=== ЧЕРНОВИК, НА ПРОВЕРКЕ ===», «**ЧЕРНОВИК, НА
// ПРОВЕРКЕ.** Кому:») или закрывает подпись с адресатом («Текст Ивану,
// ЧЕРНОВИК, НА ПРОВЕРКЕ:»). Упоминание во фразе, цитата и блок кода — рассказ о
// пометке, а не черновик.
//
// Текст для копирования стоит в коде: абзацами `…` или блоком ```. Тогда он и
// есть всё, что взято в код после пометки, — у второго адресата своей пометки
// часто нет, — а сводка вокруг в него не входит. Без кода текст — всё от
// пометки до draftEnd или конца ответа
func FindDraft(answer string) Draft {
	var found Draft
	var code, plain []string
	marked, ended := false, false
	var block codeBlock
	for line := range strings.Lines(answer) {
		line = strings.TrimSpace(line)
		text, inCode := block.next(line)
		rest, mark := "", ""
		if !inCode {
			rest, mark = afterMark(line)
		}
		found.Pending = found.Pending || mark == draftMark
		found.Verified = found.Verified || mark == verifiedMark
		switch {
		case inCode:
			if marked && text != "" {
				code = append(code, text)
			}
			if marked && !ended {
				plain = append(plain, text)
			}
		case mark != "":
			marked, ended = true, false
			plain = append(plain, strings.Trim(rest, draftDecor+".:"))
		case !marked:
		case strings.Trim(line, draftDecor) == draftEnd:
			ended = true
		case !ended:
			plain = append(plain, line)
		}
	}
	if len(code) > 0 {
		found.Text = strings.Join(code, "\n")
		return found
	}
	found.Text = strings.TrimSpace(strings.Join(plain, "\n"))
	if strings.Trim(found.Text, draftDecor+"\n") == "" {
		return Draft{}
	}
	return found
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

// afterMark — остаток строки после пометки и сама пометка; пусто — пометки в
// строке нет или она только упомянута
func afterMark(line string) (rest, mark string) {
	for _, mark := range []string{draftMark, verifiedMark} {
		if rest, ok := afterText(line, mark); ok {
			return rest, mark
		}
	}
	return "", ""
}

func afterText(line, mark string) (string, bool) {
	before, rest, found := strings.Cut(line, mark)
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

// checkedLine — строка «Проверил: <id>» с номером проверки свежего агента
var checkedLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("^[^\\p{L}\\d`>]*Проверил:[ *]*`?[0-9a-z][0-9a-z-]{5,}")
})

// HasCheckedLine — в ответе есть итог проверки свежим агентом. Чем она
// кончилась, строка не говорит: с ней же пишут и «не отправляй»
func HasCheckedLine(answer string) bool {
	var block codeBlock
	for line := range strings.Lines(answer) {
		text, inCode := block.next(strings.TrimSpace(line))
		if !inCode && checkedLine().MatchString(text) {
			return true
		}
	}
	return false
}
