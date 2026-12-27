package claimcheck

import (
	"iter"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/aiseeq/akit/v2/mdfence"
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

// FindDraft ищет текст для людей под пометкой draftMark или verifiedMark (вид
// строки с пометкой — afterText). Пометок бывает несколько, у каждой свой текст
func FindDraft(answer string) Draft {
	var found Draft
	var texts []string
	var part *draftPart
	finish := func() {
		if part == nil {
			return
		}
		if text := part.text(); text != "" {
			texts = append(texts, text)
			found.Pending = found.Pending || part.mark == draftMark
			found.Verified = found.Verified || part.mark == verifiedMark
		}
	}
	for line, inCode := range draftLines(answer) {
		if !inCode {
			if rest, mark := afterMark(line); mark != "" {
				finish()
				part = &draftPart{mark: mark}
				part.add(rest, false)
				continue
			}
		}
		if part != nil {
			part.add(line, inCode)
		}
	}
	finish()
	found.Text = strings.Join(texts, "\n")
	return found
}

// draftPart — строки ответа от пометки до следующей пометки
type draftPart struct {
	mark string
	// all — строки до draftEnd, code — из них взятые в код, after — код после
	// draftEnd: у второго адресата своей пометки часто нет
	all, code, after []string
	ended            bool
}

func (p *draftPart) add(line string, inCode bool) {
	switch {
	case !inCode && strings.Trim(line, draftDecor) == draftEnd:
		p.ended = true
	case !p.ended:
		p.all = append(p.all, line)
		if inCode && line != "" {
			p.code = append(p.code, line)
		}
	case inCode && (cyrillic(line) || strings.HasPrefix(line, "http")):
		// Команда или путь под концом черновика — не текст для людей
		p.after = append(p.after, line)
	}
}

// text — сам текст. Между пометкой и draftEnd всё — он. Без draftEnd он стоит в
// коде, и сводка вокруг в него не входит; кода со словами нет — идёт до конца
// ответа
func (p *draftPart) text() string {
	lines := p.all
	if !p.ended && slices.ContainsFunc(p.code, cyrillic) {
		lines = p.code
	}
	text := strings.TrimSpace(strings.Join(append(slices.Clone(lines), p.after...), "\n"))
	if strings.Trim(text, draftDecor+"\n") == "" {
		return ""
	}
	return text
}

func cyrillic(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) })
}

// draftLines — строки ответа без отступов и признак, что строка — код: блок с
// оградой или абзац, целиком взятый в обратные кавычки, в том числе из нескольких
// строк и пунктом списка. Ограда отдаётся пустой строкой, абзац — без кавычек
func draftLines(answer string) iter.Seq2[string, bool] {
	return func(yield func(string, bool) bool) {
		quoted := false // абзац в обратных кавычках ещё не закрыт
		for _, l := range mdfence.Lines(answer) {
			line, inCode := strings.TrimSpace(l.Raw), true
			switch {
			case l.Kind == mdfence.FenceLine:
				line, quoted = "", false
			case l.Block == 0:
				line, inCode, quoted = quotedLine(line, quoted)
			}
			if !yield(line, inCode) {
				return
			}
		}
	}
}

// quotedLine — строка вне блока кода без обратных кавычек абзаца, признак, что она
// в таком абзаце, и не закрыт ли он после неё; quoted — не закрыт ли он перед ней
func quotedLine(line string, quoted bool) (text string, inCode, open bool) {
	if quoted {
		inner, closed := strings.CutSuffix(line, "`")
		return inner, true, !closed && line != ""
	}
	rest, starts := strings.CutPrefix(strings.TrimPrefix(line, "- "), "`")
	inner, closed := strings.CutSuffix(rest, "`")
	if !starts || rest == "" || strings.Contains(inner, "`") {
		return line, false, false
	}
	return inner, true, !closed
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

// afterText узнаёт пометку в начале строки («=== ПОМЕТКА ===», «**ПОМЕТКА.**
// Кому:», «**ПОМЕТКА** (пояснение)») и после подписи с адресатом («**Текст
// Ивану, ПОМЕТКА.** Пояснение», «Ивану — ПОМЕТКА:», «**Ивану.** ✅ ПОМЕТКА.»).
// Упоминание во фразе, в кавычках и цитата — рассказ о пометке, а не черновик
func afterText(line, mark string) (string, bool) {
	before, rest, found := strings.Cut(line, mark)
	quoted := strings.Count(before, "`")%2 == 1 || strings.Count(before, "«") > strings.Count(before, "»")
	if !found || quoted || strings.HasPrefix(line, ">") {
		return "", false
	}
	tail := strings.TrimLeft(rest, " \t*_)")
	// После двоеточия или точки стоит сам текст, прочее — подпись к нему
	inline := tail != "" && strings.ContainsRune(".:", rune(tail[0]))
	note := strings.HasPrefix(tail, "(")
	label := strings.HasSuffix(strings.Trim(line, draftDecor), ":")
	closesBold := strings.Count(before, "**")%2 == 1 && strings.HasPrefix(strings.TrimLeft(rest, ".:)"), "**")
	if !inline && (label || note) || strings.HasPrefix(tail, ".") && label {
		rest = ""
	}
	rest = strings.TrimRight(strings.TrimLeft(rest, draftDecor+".:)"), draftDecor)
	if beforeMark().MatchString(before) {
		return rest, strings.Trim(tail, draftDecor) == "" || inline || note || tail[0] == '=' || label
	}
	if boldLabel().MatchString(before) {
		return rest, tail == "" || inline || label
	}
	// Подпись отделена от пометки знаком; вся строка — заголовок, а не фраза
	name := strings.TrimRight(before, " \t*_")
	separated := strings.HasSuffix(name, "—") || name != "" && strings.ContainsRune(",.:(-", rune(name[len(name)-1]))
	heading := strings.Trim(tail, draftDecor+".") == "" && (strings.HasPrefix(line, "#") || strings.HasPrefix(line, "="))
	return rest, separated && (heading || closesBold || strings.HasPrefix(tail, ":") || note && label)
}

// beforeMark — перед пометкой только оформление, значок и номер
var beforeMark = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[\s=*_#—\p{So}\x{fe0f}-]*(?:\d+[.)][\s*_]*)?$`)
})

// boldLabel — перед пометкой жирная подпись целиком: «**2. Ивану в личку.** ✅ »
var boldLabel = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[\s#\p{So}\x{fe0f}-]*\*\*[^*]+\*\*[\s\p{So}\x{fe0f}]*$`)
})

// checkedLine — строка «Проверил: <id>» с номером проверки: id суб-агента
// (a07277f212cc98040) или бойца (1222-0823-ask)
var checkedLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("^[^\\p{L}\\d`>]*Проверил:[ *]*`?(?:a[0-9a-f]{7,}|(?:0[1-9]|1[0-2])[0-3]\\d-[0-2]\\d[0-5]\\d)")
})

// HasCheckedLine — в ответе есть итог проверки свежим агентом. Чем она
// кончилась, строка не говорит: с ней же пишут и «не отправляй»
func HasCheckedLine(answer string) bool {
	for line, inCode := range draftLines(answer) {
		if !inCode && checkedLine().MatchString(line) {
			return true
		}
	}
	return false
}
