package claimcheck

import (
	"cmp"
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
	// To — адресат текста из ответа (Stop) с уточнением; у документа пусто
	To string `json:"to,omitempty"`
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
	// to — адресат текста из ответа (Stop), known — он же с уточнением из памяти: без
	// уточнения текст достался бы и другому человеку с тем же именем
	to, known string
	phrases   []phrase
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
	if doc.to != "" && !(Mark{To: doc.to}).isSameAddressee(Mark{To: state.To}) {
		return
	}
	if addresseeName(doc.to) == (Mark{To: doc.to}).person() {
		doc.known = state.To
	}
	doc.apply(state.Phrases)
	doc.hide()
}

// draftText — один из текстов людям в ответе
type draftText struct {
	document
	mark Mark
}

// openDraft — то же для текстов людям в ответе (Stop). Память у каждого своя, у
// пары «сессия и адресат»: пропущенный текст под «ТЕКСТ ПРОВЕРЕН» заново не
// судится, а прошедший проверку до показа (Passed) не судится совсем. Новый
// черновик тому же адресату — новый текст: судится он весь, а память прежнего
// стирается сразу, чтобы не пережить сбой проверки. Адресат не назван или у него в
// ответе несколько черновиков — памяти нет, а у нескольких проверенных она у
// каждого своя, по самому тексту. answer — весь текст людям: судится целиком, когда
// пометок в found нет
func (h Hook) openDraft(session, answer string, found Draft) []draftText {
	if len(found.texts) == 0 {
		return []draftText{{document: h.newDocument(answer, "")}}
	}
	perPerson := make(map[string]int, len(found.texts))
	for _, t := range found.texts {
		perPerson[found.Marks[t.mark].person()]++
	}
	texts := make([]draftText, 0, len(found.texts))
	passed := h.passed(session)
	for _, t := range found.texts {
		mark := found.Marks[t.mark]
		person := mark.person()
		id := "stop\n" + session + "\n" + person
		if person != "" && mark.Kind == markKinds[draftMark] {
			if err := h.newDocument("", id).remember(documentState{}); err != nil {
				h.warn("claim check draft memory not cleared", "error", err)
			}
		}
		isVerified := mark.Kind == markKinds[verifiedMark]
		switch {
		case person == "" || perPerson[person] > 1 && !isVerified:
			id = ""
		case perPerson[person] > 1:
			id += "\n" + passedKey(t.text)
		}
		text := t.text
		if isVerified && !passed.At(mark.To, t.own).IsZero() {
			// Судится только код под «Проверил»: он может быть другим текстом
			if text, id = t.rest, ""; text != "" {
				id = "stop\n" + session + "\n" + person + "\n" + passedKey(text)
			}
		}
		doc := h.newDocument(text, id)
		doc.to = mark.To
		if doc.path == "" {
			doc.phrases = splitPhrases(text)
		}
		doc.chainKeys()
		if isVerified {
			h.hideSettled(&doc)
		}
		texts = append(texts, draftText{document: doc, mark: mark})
	}
	return texts
}

// chainKeys: фраза помнится вместе со всем текстом до неё и со следующей фразой:
// «она согласована» после правки начала и «согласовано следующее» перед другим
// продолжением — уже о другом
func (d document) chainKeys() {
	before := ""
	for i := range d.phrases {
		p := &d.phrases[i]
		before = textKey(before + p.key)
		p.key = before
		if i+1 < len(d.phrases) {
			p.key = textKey(before + "\n" + d.phrases[i+1].key)
		}
	}
}

// openText — что из текстов идёт судье; пусто — всё пропущено раньше
func openText(texts []draftText) string {
	var open []string
	for i := range texts {
		t := &texts[i]
		if t.open != "" {
			open = append(open, t.open)
		}
	}
	return strings.Join(open, "\n")
}

// settleDraft запоминает тексты, в которых судья не нашёл непроверенного
func settleDraft(texts []draftText) error {
	var failed error
	for i := range texts {
		t := &texts[i]
		if t.path != "" {
			failed = errors.Join(failed, t.remember(t.allSettled()))
		}
	}
	return failed
}

// lacksSource — утверждение стоит в одном из текстов, а источника рядом нет: ссылка в
// тексте другому человеку его не заменяет
func lacksSource(texts []draftText, claim string) bool {
	for i := range texts {
		open := texts[i].open
		if _, size := locate(open, claim); size > 0 && !sourceBeside(open, claim) {
			return true
		}
	}
	return false
}

// cutClaim вырезает утверждение судьи из текстов, где оно стоит, и отдаёт их
// адресатов
func cutClaim(texts []draftText, claim string) []string {
	var to []string
	for i := range texts {
		t := &texts[i]
		if claims := t.named(claim); len(claims) > 0 {
			t.settle(claims)
			t.hide()
			to = append(to, t.to)
		}
	}
	return to
}

// allSettled — память текста, пропущенного целиком
func (d document) allSettled() documentState {
	for i := range d.phrases {
		d.phrases[i].settled = true
	}
	return d.state()
}

// state — память текста по отметкам его фраз
func (d document) state() documentState {
	return documentState{To: cmp.Or(d.known, d.to), Phrases: d.marks()}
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
// отказ ждёт повтора. Остальные исходы (сбой судьи, очередь) ничего не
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
	at, size := locate(d.open, final)
	if size == 0 {
		return nil
	}
	var claims []span
	for _, part := range d.shown {
		start := part.from.Start + max(0, at-part.at)
		end := min(part.from.End, part.from.Start+at+size-part.at)
		if start < end {
			claims = append(claims, span{start, end})
		}
	}
	return claims
}

// locate — место и длина слов судьи claim в тексте; длина 0 — их там нет. Тире,
// кавычки, пробелы и «ё» судья бывает пишет свои
func locate(text, claim string) (at, size int) {
	fold := func(s string) (runes []rune, starts []int) {
		for i, r := range s {
			switch {
			case unicode.Is(unicode.Pd, r) || r == '−':
				r = '-'
			case strings.ContainsRune("«»„“”", r):
				r = '"'
			case unicode.IsSpace(r):
				r = ' '
			case r == 'ё':
				r = 'е'
			case r == 'Ё':
				r = 'Е'
			}
			runes, starts = append(runes, r), append(starts, i)
		}
		return runes, append(starts, len(s))
	}
	where, starts := fold(text)
	what, _ := fold(strings.TrimSpace(claim))
	if len(what) == 0 {
		return 0, 0
	}
	for i := 0; i+len(what) <= len(where); i++ {
		if slices.Equal(where[i:i+len(what)], what) {
			return starts[i], starts[i+len(what)] - starts[i]
		}
	}
	return 0, 0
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
	phrases := []phrase{}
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
	// Claims — утверждения возврата по порядку
	Claims []string `json:"claims,omitempty"`
	// Texts — память проверенных текстов возвращённого ответа, по её файлам: она
	// начнёт действовать, когда агент подтвердит их утверждения
	Texts   map[string]returnedText `json:"texts,omitempty"`
	Replies []Reply                 `json:"replies,omitempty"`
}

// returnedText — State — что помнить о тексте после подтверждения, Facts — номера
// его утверждений в возврате
type returnedText struct {
	State documentState `json:"state"`
	Facts []int         `json:"facts,omitempty"`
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

// expectReply запоминает возврат: его утверждения и тексты, которые проверил
// свежий агент. Ответ на него — следующий Stop того же хода. Текст без единого
// утверждения подтверждения не ждёт: судья его пропустил. isPartial — прошёл он не
// все тексты: подтверждение снимет только названное
func (h Hook) expectReply(session string, facts []Fact, isPartial bool, texts []draftText) error {
	returned := make(map[string]returnedText)
	var failed error
	for i := range texts {
		t := &texts[i]
		if t.path == "" {
			continue
		}
		var numbers []int
		for n, fact := range facts {
			if slices.Contains(fact.To, t.to) {
				numbers = append(numbers, n+1)
			}
		}
		state := t.state()
		if !isPartial {
			state = t.allSettled()
		}
		switch {
		case len(numbers) > 0 && t.mark.isVerified():
			returned[t.path] = returnedText{State: state, Facts: numbers}
		case len(numbers) == 0 && !isPartial:
			failed = errors.Join(failed, t.remember(state))
		}
	}
	claims := make([]string, len(facts))
	for i, fact := range facts {
		claims[i] = fact.Claim
	}
	return errors.Join(failed, h.editReplies(session, func(state *replyState) bool {
		state.Claims, state.Texts = claims, returned
		return true
	}))
}

// dropReturn забывает возврат, на который в его ходе не ответили: ответ следующего
// хода — уже о другом
func (h Hook) dropReturn(session string) error {
	path, err := h.repliesPath(session)
	if err != nil {
		return err
	}
	var state replyState
	if err := readJSON(path, &state); errors.Is(err, fs.ErrNotExist) || err == nil && len(state.Claims) == 0 {
		return nil
	}
	return h.editReplies(session, func(state *replyState) bool {
		state.Claims, state.Texts = nil, nil
		return true
	})
}

// StoreReply запоминает ответ агента после возврата Stop (stop_hook_active): чем
// он проверил утверждения, следующий черновик судят, уже зная. Строка confirmMark
// оставляет проверенные тексты в силе: без правок они заново не судятся
func (h Hook) StoreReply(session, message string) error {
	marks := FindDraft(message).Marks
	upheld := make(map[string]documentState)
	err := h.editReplies(session, func(state *replyState) bool {
		if len(state.Claims) == 0 {
			return false
		}
		for path, text := range state.Texts {
			if isUpheld(text, len(state.Claims), marks) {
				upheld[path] = text.State
			}
		}
		for _, claim := range state.Claims {
			state.Replies = append(state.Replies, Reply{Time: h.now().Format(time.RFC3339), Claim: claim,
				Reply: questioncheck.Excerpt(mask(message), replyExcerpt)})
		}
		if len(state.Replies) > repliesKeep {
			state.Replies = state.Replies[len(state.Replies)-repliesKeep:]
		}
		state.Claims, state.Texts = nil, nil
		return true
	})
	for path, state := range upheld {
		err = errors.Join(err, document{path: path}.remember(state))
	}
	return err
}

// isUpheld — ответ на возврат с пометками marks оставил текст в силе: есть строка
// confirmMark, и каждое утверждение текста подтверждено. Утверждение одно — о нём
// любая такая строка, несколько (total) — строка с его номером. Текст, который в
// том же ответе исправлен или снят, в силе не остался
func isUpheld(text returnedText, total int, marks []Mark) bool {
	var confirmed []int
	isConfirmed := false
	for _, m := range marks {
		switch m.Kind {
		case markKinds[confirmMark]:
			isConfirmed = true
			confirmed = append(confirmed, m.Facts...)
		case markKinds[draftMark], markKinds[droppedMark]:
			// Новый текст без адресата исправляет тот, чьё утверждение в возврате одно
			if m.isSameAddressee(Mark{To: text.State.To}) || m.person() == "" && total == 1 {
				return false
			}
		}
	}
	return isConfirmed && (total == 1 || !slices.ContainsFunc(text.Facts, func(n int) bool { return !slices.Contains(confirmed, n) }))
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
