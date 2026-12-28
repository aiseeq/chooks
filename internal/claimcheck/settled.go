package claimcheck

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aiseeq/chooks/internal/questioncheck"
)

// Память проверки: фразы документа и текста людям, уже пропущенные в прошлых
// его версиях (settled/), и ответы агента на возвраты Stop (replies/). Без неё документ,
// который перезаливают целиком, получал отказ на одну и ту же верную строку
// при каждой правке соседней

// deniedKeep — сколько последних отказов документу помнить: повтор идёт сразу
// за отказом
const deniedKeep = 8

// documentState — что из документа судье больше не идёт
type documentState struct {
	// Phrases — отметки одинаковых фраз (ключ — phrase.key) по порядку в тексте;
	// фраз без отметок здесь нет
	Phrases map[string][]phraseMark `json:"phrases"`
	Denied  []deniedText            `json:"denied,omitempty"`
}

// phraseMark — фраза пропущена целиком или только названные судьёй утверждения
// в ней: до остальных он не дошёл
type phraseMark struct {
	Settled bool     `json:"settled,omitempty"`
	Cut     []string `json:"cut,omitempty"`
}

// deniedText — отказанный текст (ключ Entry.Key) и место утверждения, которое
// назвал судья: его пропускает повтор того же текста
type deniedText struct {
	Key    string `json:"key"`
	Claims []span `json:"claims"`
}

// span — кусок текста документа, смещения в байтах
type span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// phrase — предложение документа. Ключ — вместе с заголовками над ним: «ждёт
// ответа» под другим заголовком — другое утверждение
type phrase struct {
	start, end int
	key        string
	heading    bool
	// section — ближайший заголовок над фразой
	section string
	settled bool
	// cut — пропущенные утверждения непропущенной фразы, по порядку
	cut []span
}

// document — перезаливаемый текст: phrases — его фразы, open — то, что идёт
// судье. path пусто — у текста нет документа, судится целиком
type document struct {
	path, text, open string
	phrases          []phrase
	// shown — из каких кусков text собран open
	shown []shownPart
}

// shownPart — кусок документа from стоит в тексте судьи с места at
type shownPart struct {
	at   int
	from span
}

func (d document) hidden() int {
	n := 0
	for i := range d.phrases {
		if d.phrases[i].settled {
			n++
		}
	}
	return n
}

// openDocument отделяет от текста то, что пропущено раньше. Состояние не
// прочиталось — судится весь текст
func (h Hook) openDocument(event OutboundEvent) document {
	doc := h.newDocument(event.Text, event.Document)
	h.hideSettled(&doc)
	return doc
}

// newDocument — текст целиком; id — чья у него память, пусто — ничья
func (h Hook) newDocument(text, id string) document {
	doc := document{text: text, open: text, shown: []shownPart{{from: span{0, len(text)}}}}
	if id != "" {
		doc.path = filepath.Join(h.stateDir(), "settled", textKey(id)+".json")
		doc.phrases = splitPhrases(text)
	}
	return doc
}

func (h Hook) hideSettled(doc *document) {
	if doc.path == "" {
		return
	}
	var state documentState
	if err := readJSON(doc.path, &state); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			h.warn("claim check document state unreadable, whole text judged", "path", doc.path, "error", err)
		}
		return
	}
	doc.apply(state.Phrases)
	doc.hide()
}

// openDraft — то же для текста людям в ответе (Stop). Память — у пары «сессия и
// адресат»: пропущенный черновик под «ТЕКСТ ПРОВЕРЕН» заново не судится. Новый
// черновик тому же адресату — новый текст: судится он весь, а память прежнего
// стирается сразу, чтобы не пережить сбой проверки
func (h Hook) openDraft(session, text string, found Draft) document {
	id := func(m Mark) string {
		return "stop\n" + session + "\n" + strings.ToLower(strings.Join(strings.Fields(m.To), " "))
	}
	for _, m := range found.Marks {
		if m.Kind != markKinds[draftMark] || m.To == "" {
			continue
		}
		if err := h.newDocument("", id(m)).remember(documentState{}); err != nil {
			h.warn("claim check draft memory not cleared", "error", err)
		}
	}
	mark, ok := found.single()
	if !ok {
		return h.newDocument(text, "")
	}
	doc := h.newDocument(text, id(mark))
	// Фраза помнится вместе со всем текстом до неё и со следующей фразой: «она
	// согласована» после правки начала и «согласовано следующее» перед другим
	// продолжением — уже о другом
	before := ""
	for i := range doc.phrases {
		p := &doc.phrases[i]
		before = textKey(before + p.key)
		p.key = before
		if i+1 < len(doc.phrases) {
			p.key = textKey(before + "\n" + doc.phrases[i+1].key)
		}
	}
	if mark.Kind == markKinds[verifiedMark] {
		h.hideSettled(&doc)
	}
	return doc
}

// settleDraft запоминает фразы текста, в котором судья не нашёл непроверенного
func settleDraft(doc document, judged Entry) error {
	if doc.path == "" || judged.Final == nil || judged.openFinal() {
		return nil
	}
	for i := range doc.phrases {
		doc.phrases[i].settled = true
	}
	return doc.remember(documentState{Phrases: doc.marks()})
}

// remember заменяет память текста
func (d document) remember(state documentState) error {
	return withFileLock(d.path+".lock", func() error { return writeJSON(d.path, state) })
}

// sameKey — номера фраз с одним ключом, по порядку в тексте
func (d document) sameKey() map[string][]int {
	same := make(map[string][]int)
	for i := range d.phrases {
		same[d.phrases[i].key] = append(same[d.phrases[i].key], i)
	}
	return same
}

// apply ставит отметки прошлой версии. Число одинаковых фраз изменилось —
// какая из них прежняя, не узнать: отметки годятся, только если фраз стало
// меньше, а пропущены были все
func (d document) apply(marks map[string][]phraseMark) {
	for key, same := range d.sameKey() {
		old := marks[key]
		if len(old) != len(same) && (len(old) < len(same) ||
			slices.ContainsFunc(old, func(m phraseMark) bool { return !m.Settled })) {
			continue
		}
		for n, i := range same {
			p := &d.phrases[i]
			p.settled = old[n].Settled
			from := p.start
			for _, claim := range old[n].Cut {
				if at := strings.Index(d.text[from:p.end], claim); at >= 0 {
					p.cut = append(p.cut, span{from + at, from + at + len(claim)})
					from += at + len(claim)
				}
			}
		}
	}
}

// marks — отметки для следующей версии
func (d document) marks() map[string][]phraseMark {
	marks := make(map[string][]phraseMark)
	for key, same := range d.sameKey() {
		found, list := false, make([]phraseMark, len(same))
		for n, i := range same {
			p := &d.phrases[i]
			list[n].Settled = p.settled
			if !p.settled {
				for _, c := range p.cut {
					list[n].Cut = append(list[n].Cut, d.text[c.Start:c.End])
				}
			}
			found = found || p.settled || len(p.cut) > 0
		}
		if found {
			marks[key] = list
		}
	}
	return marks
}

// settleDocument запоминает исход: прошедший текст заменяет прежнюю версию,
// отказ ждёт повтора. Остальные исходы (предел отказов, сбой судьи) ничего не
// проверили и память не меняют
func (h Hook) settleDocument(doc document, judged Entry, result string) error {
	if doc.path == "" || result != OutcomePass && result != OutcomeRetrySame && result != OutcomeDeny {
		return nil
	}
	return withFileLock(doc.path+".lock", func() error {
		var state documentState
		if err := readJSON(doc.path, &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.warn("claim check document state restarted", "error", err)
			state = documentState{}
		}
		switch result {
		case OutcomeDeny:
			state.Denied = append(state.Denied, deniedText{Key: judged.Key, Claims: doc.named(*judged.Final)})
			if len(state.Denied) > deniedKeep {
				state.Denied = state.Denied[len(state.Denied)-deniedKeep:]
			}
		case OutcomeRetrySame:
			// Последний отказ этому тексту: у прежних было другое утверждение
			for i := len(state.Denied) - 1; i >= 0; i-- {
				if state.Denied[i].Key == judged.Key {
					doc.settle(state.Denied[i].Claims)
					break
				}
			}
			state.Phrases = doc.marks()
		case OutcomePass:
			if judged.openFinal() {
				// Утверждение прошло по источнику рядом с ним; судья называет
				// только первое, и остальное он не судил
				doc.settle(doc.named(*judged.Final))
			} else {
				for i := range doc.phrases {
					doc.phrases[i].settled = true
				}
			}
			state.Phrases = doc.marks()
		}
		return writeJSON(doc.path, state)
	})
}

// named — куски документа, из которых судья взял утверждение final. Ищется оно
// в тексте судьи: в документе те же слова бывают и в местах, которых он не
// видел или не называл
func (d document) named(final string) []span {
	final = strings.TrimSpace(final)
	at := strings.Index(d.open, final)
	if final == "" || at < 0 {
		return nil
	}
	var claims []span
	for _, part := range d.shown {
		start := part.from.Start + max(0, at-part.at)
		end := min(part.from.End, part.from.Start+at+len(final)-part.at)
		if start < end {
			claims = append(claims, span{start, end})
		}
	}
	return claims
}

// settle вырезает утверждения из их фраз; фраза, от которой не осталось слов,
// пропущена целиком
func (d document) settle(claims []span) {
	for _, claim := range claims {
		for i := range d.phrases {
			p := &d.phrases[i]
			if p.settled || p.start >= claim.End || claim.Start >= p.end {
				continue
			}
			p.cut = mergeSpans(append(p.cut, span{max(p.start, claim.Start), min(p.end, claim.End)}))
			p.settled = !slices.ContainsFunc(p.visible(), func(v span) bool { return hasWords(d.text[v.Start:v.End]) })
		}
	}
}

// mergeSpans — куски по порядку, пересекающиеся слиты: другая сессия могла
// вырезать часть того же места между отказом и повтором
func mergeSpans(spans []span) []span {
	slices.SortFunc(spans, func(a, b span) int { return a.Start - b.Start })
	merged := spans[:1]
	for _, s := range spans[1:] {
		if last := &merged[len(merged)-1]; s.Start <= last.End {
			last.End = max(last.End, s.End)
		} else {
			merged = append(merged, s)
		}
	}
	return merged
}

// visible — куски фразы между вырезанными утверждениями; у края вырезанного
// кусок пуст
func (p *phrase) visible() []span {
	var parts []span
	from := p.start
	for _, c := range p.cut {
		parts = append(parts, span{from, c.Start})
		from = c.End
	}
	return append(parts, span{from, p.end})
}

func hasWords(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// splitPhrases делит markdown на предложения; заголовок — фраза целиком
func splitPhrases(text string) []phrase {
	var phrases []phrase
	var headings [6]string
	section := ""
	add := func(start, end int, heading bool) {
		body := text[start:end]
		start += len(body) - len(strings.TrimLeft(body, " \t\r"))
		body = strings.TrimSpace(body)
		if body == "" {
			return
		}
		key := textKey(strings.Join(headings[:], "\n") + "\n\n" + strings.Join(strings.Fields(body), " "))
		phrases = append(phrases, phrase{start: start, end: start + len(body), key: key, heading: heading, section: section})
	}
	start := 0
	for line := range strings.Lines(text) {
		end := start + len(line)
		if level, title := headingLine(line); level > 0 {
			clear(headings[level-1:])
			add(start, end, true)
			headings[level-1], section = title, title
		} else {
			from := start
			for stop := range sentenceStops(line) {
				add(from, start+stop+1, false)
				from = start + stop + 1
			}
			add(from, end, false)
		}
		start = end
	}
	return phrases
}

// headingLine — уровень и текст заголовка markdown; 0 — не заголовок
func headingLine(line string) (int, string) {
	rest := strings.TrimLeft(line, "#")
	level := len(line) - len(rest)
	if level == 0 || level > 6 || !strings.HasPrefix(rest, " ") {
		return 0, ""
	}
	return level, strings.TrimSpace(rest)
}

// settledMark — на месте пропущенных фраз; о нём знает промпт судьи. Слов
// «проверено раньше» в нём нет: судья относил их и к новой строке рядом
const settledMark = "[…]"

// hide собирает текст судьи без пропущенных фраз и утверждений; пусто — новых
// нет. Над новой фразой остаётся её заголовок, хотя сам он пропущен: без него
// не понять, о чём она
func (d *document) hide() {
	var b strings.Builder
	d.shown = nil
	last, section, skipped := 0, "", false
	for i := range d.phrases {
		p := &d.phrases[i]
		if p.settled {
			skipped = true
			continue
		}
		if skipped {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			if !p.heading && p.section != "" && p.section != section {
				b.WriteString("[… раздел «" + p.section + "»]\n")
			} else {
				b.WriteString(settledMark + "\n")
			}
			last = p.start
		}
		b.WriteString(d.text[last:p.start])
		for n, part := range p.visible() {
			if n > 0 {
				b.WriteString(settledMark)
			}
			d.shown = append(d.shown, shownPart{at: b.Len(), from: part})
			b.WriteString(d.text[part.Start:part.End])
		}
		last, section, skipped = p.end, p.section, false
		if p.heading {
			_, section = headingLine(d.text[p.start:p.end])
		}
	}
	if skipped && b.Len() > 0 {
		b.WriteString("\n" + settledMark)
	}
	d.open = b.String()
}

// Reply — утверждение, из-за которого Stop вернул ответ, и что агент ответил
type Reply struct {
	Time  string `json:"time"`
	Claim string `json:"claim"`
	Reply string `json:"reply"`
}

// replyState — последний возврат, на который ещё нет ответа, и прошлые ответы
type replyState struct {
	Pending string  `json:"pending,omitempty"`
	Replies []Reply `json:"replies,omitempty"`
}

const (
	repliesKeep  = 8
	replyExcerpt = 600
)

func (h Hook) repliesPath(session string) (string, error) {
	path, err := h.sendStatePath(session)
	if err != nil {
		return "", err
	}
	return filepath.Join(h.stateDir(), "replies", filepath.Base(path)), nil
}

func (h Hook) editReplies(session string, edit func(*replyState) bool) error {
	path, err := h.repliesPath(session)
	if err != nil {
		return err
	}
	return withFileLock(path+".lock", func() error {
		var state replyState
		if err := readJSON(path, &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !edit(&state) {
			return nil
		}
		return writeJSON(path, state)
	})
}

// expectReply запоминает утверждение возврата: ответ на него — следующий Stop
func (h Hook) expectReply(session, claim string) error {
	return h.editReplies(session, func(state *replyState) bool {
		state.Pending = strings.TrimSpace(claim)
		return true
	})
}

// StoreReply запоминает ответ агента после возврата Stop (stop_hook_active):
// чем он проверил утверждение, следующий черновик судят, уже зная
func (h Hook) StoreReply(session, message string) error {
	return h.editReplies(session, func(state *replyState) bool {
		if state.Pending == "" {
			return false
		}
		state.Replies = append(state.Replies, Reply{Time: h.now().Format(time.RFC3339), Claim: state.Pending,
			Reply: questioncheck.Excerpt(mask(message), replyExcerpt)})
		if len(state.Replies) > repliesKeep {
			state.Replies = state.Replies[len(state.Replies)-repliesKeep:]
		}
		state.Pending = ""
		return true
	})
}

func (h Hook) confirmedReplies(session string) ([]Reply, error) {
	path, err := h.repliesPath(session)
	if err != nil {
		return nil, err
	}
	var state replyState
	if err := readJSON(path, &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return state.Replies, nil
}
