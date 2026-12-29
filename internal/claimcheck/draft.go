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
	// cleanMark и droppedMark — итог проверки без текста: он прошёл как есть или
	// отправлять его не надо
	cleanMark   = "ПРОВЕРЕНО БЕЗ ПРАВОК"
	droppedMark = "ЧЕРНОВИК СНЯТ"
	// confirmMark — ответ на возврат: замечание сверено, проверенные тексты
	// возвращённого ответа в силе. Адресатов и номера проверок не повторяет
	confirmMark = "ПОДТВЕРДИЛОСЬ"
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
	// Checked — в ответе есть строка «Проверил: <id>», итог свежего агента. Чем
	// проверка кончилась, она не говорит: это говорят Marks
	Checked bool
	// Reviews — номера проверок из строк «Проверил: <id>»
	Reviews []string
	// Marks — пометки ответа по порядку
	Marks []Mark
}

// Mark — пометка о тексте для людей
type Mark struct {
	// Kind — вид пометки, одно из значений markKinds
	Kind string `json:"kind"`
	// To — адресат из строки «ПОМЕТКА: <адресат>»; пусто — не назван
	To string `json:"to"`
	// Checked — под пометкой есть «Проверил: <id>»; одна такая строка годится на
	// все пометки одного вида подряд над ней
	Checked bool `json:"checked"`
}

var markKinds = map[string]string{draftMark: "draft", verifiedMark: "fixed", cleanMark: "clean", droppedMark: "dropped", confirmMark: "confirmed"}

// FindDraft ищет текст для людей под пометкой draftMark или verifiedMark (вид
// строки с пометкой — afterText) и итоги проверки без текста. Пометок бывает
// несколько, у каждой свой текст
func FindDraft(answer string) Draft {
	var found Draft
	var texts []string
	var part *draftPart
	finish := func() {
		if part == nil || part.mark == cleanMark || part.mark == droppedMark || part.mark == confirmMark {
			return
		}
		text := part.text()
		if text == "" {
			found.Marks = found.Marks[:len(found.Marks)-1]
			return
		}
		texts = append(texts, text)
		found.Pending = found.Pending || part.mark == draftMark
		found.Verified = found.Verified || part.mark == verifiedMark
	}
	for line, inCode := range draftLines(answer) {
		if !inCode {
			if rest, mark := afterMark(line); mark != "" {
				finish()
				part = &draftPart{mark: mark}
				part.add(rest, false)
				found.Marks = append(found.Marks, Mark{Kind: markKinds[mark], To: addressee(line, mark, rest)})
				continue
			}
			if m := checkedLine().FindStringSubmatch(line); m != nil {
				found.Checked = true
				found.Reviews = append(found.Reviews, m[1])
				for i := len(found.Marks) - 1; i >= 0 && found.Marks[i].Kind == found.Marks[len(found.Marks)-1].Kind; i-- {
					found.Marks[i].Checked = true
				}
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

// single — пометка единственного текста ответа с названным адресатом; ok=false —
// текстов несколько или адресата нет, и фразу к своему тексту не отнести
func (d Draft) single() (mark Mark, ok bool) {
	for _, m := range d.Marks {
		if m.Kind != markKinds[draftMark] && m.Kind != markKinds[verifiedMark] {
			continue
		}
		if ok || m.To == "" {
			return Mark{}, false
		}
		mark, ok = m, true
	}
	return mark, ok
}

// MarkedFor — адресат из строки с пометкой о тексте для людей. ok=false — пометки
// в строке нет; у пометки итога текста под ней нет, и адресат пуст
func MarkedFor(line string) (to string, ok bool) {
	line = strings.TrimSpace(line)
	rest, mark := afterMark(line)
	if mark == draftMark || mark == verifiedMark {
		return addressee(line, mark, rest), true
	}
	return "", mark != ""
}

// addressee — адресат после двоеточия в строке с пометкой; rest — её остаток
func addressee(line, mark, rest string) string {
	_, after, _ := strings.Cut(line, mark)
	if mark == confirmMark || !strings.HasPrefix(strings.TrimLeft(after, " *_"), ":") {
		return ""
	}
	return rest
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
	for _, mark := range []string{draftMark, verifiedMark, cleanMark, droppedMark, confirmMark} {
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
	t := tailOf(line, rest)
	switch {
	case beforeMark().MatchString(before):
		return t.body(rest), strings.Trim(t.text, draftDecor) == "" || t.inline || t.note || t.text[0] == '=' || t.label
	case boldLabel().MatchString(before):
		return t.body(rest), t.text == "" || t.inline || t.label
	}
	return t.body(rest), separated(before) && t.closes(line, before, rest)
}

// markTail — что стоит в строке после пометки
type markTail struct {
	text string
	// inline — после двоеточия или точки стоит сам текст, прочее — подпись к нему
	inline bool
	note   bool // пояснение в скобках
	label  bool // строка кончается двоеточием
}

func tailOf(line, rest string) markTail {
	text := strings.TrimLeft(rest, " \t*_)")
	return markTail{
		text:   text,
		inline: text != "" && strings.ContainsRune(".:", rune(text[0])),
		note:   strings.HasPrefix(text, "("),
		label:  strings.HasSuffix(strings.Trim(line, draftDecor), ":"),
	}
}

// body — текст для людей в самой строке пометки; подпись к нему — не текст
func (t markTail) body(rest string) string {
	if !t.inline && (t.label || t.note) || strings.HasPrefix(t.text, ".") && t.label {
		return ""
	}
	return strings.TrimRight(strings.TrimLeft(rest, draftDecor+".:)"), draftDecor)
}

// closes — пометка завершает подпись: вся строка — заголовок, а не фраза
func (t markTail) closes(line, before, rest string) bool {
	heading := strings.Trim(t.text, draftDecor+".") == "" && (strings.HasPrefix(line, "#") || strings.HasPrefix(line, "="))
	closesBold := strings.Count(before, "**")%2 == 1 && strings.HasPrefix(strings.TrimLeft(rest, ".:)"), "**")
	return heading || closesBold || strings.HasPrefix(t.text, ":") || t.note && t.label
}

// separated — подпись отделена от пометки знаком
func separated(before string) bool {
	name := strings.TrimRight(before, " \t*_")
	return strings.HasSuffix(name, "—") || name != "" && strings.ContainsRune(",.:(-", rune(name[len(name)-1]))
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
// (a11111111) или бойца (1111-1111-ask)
var checkedLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("^[^\\p{L}\\d`>]*Проверил:[ *]*`?(a[0-9a-f]{7,}|(?:0[1-9]|1[0-2])[0-3]\\d-[0-2]\\d[0-5]\\d(?:[\\p{L}\\w.-]*[\\p{L}\\w])?)")
})
