package unsentcheck

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/mdfence"
	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Сверка черновиков ответа с тем, что пользователь уже отправил: агент не
// показывает отправленное как черновик. Письмо сверяется целиком: абзацы по
// отдельности давали в декабре 28 совпадений на 2808 ответов с черновиком, из них 18
// ложных: общая ссылка или одна прежняя просьба в новом письме. Целиком и с временем
// первого показа — 12 на 2816, все 10 верных на месте. Ложных 2: короткий ответ
// дословно повторил прежний.

// SentThreshold — доля общих шинглов, с которой черновик считается
// отправленным. На парах «черновик — отправленное» 0,7 находит дословные 77 из 77,
// ушедшие частью 14 из 14, с правкой 40 из 41; пропуск — правка с долей 0,58
const SentThreshold = 0.7

// minShared — меньше общих шинглов не совпадение: короткая общая фраза
// («спасибо, посмотрю завтра») не делает черновик отправленным
const minShared = 4

// shingleWords — длина шингла в словах
const shingleWords = 5

// minDraft — короче текст в бэктиках не черновик, а имя, команда или путь
const minDraft = 60

// SentWindow — за сколько до ответа отправленное идёт в сверку
const SentWindow = 7 * 24 * time.Hour

var inlineDraft = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(fmt.Sprintf("`([^`\n]{%d,})`", minDraft)) })

// wholeParagraph — строка целиком в бэктиках: абзац письма, в том числе пунктом списка
var wholeParagraph = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("^\\s*(?:- |\\d+[.)] )?`([^`\n]+)`\\s*$") })

// link — ссылка: одна и та же стоит в разных письмах, и общей фразой не считается
var link = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`https?://\S+`) })
var nonWord = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^\p{L}\p{N}_]+`) })

// SentMessage — сообщение пользователя из reddy sent
type SentMessage struct {
	Chat string
	Date time.Time
	Text string
}

// Text — черновик ответа и адресат из пометки над ним; пусто — не назван
type Text struct {
	To, Text string
	// First — когда письмо показали впервые; нулевое — не известно
	First time.Time
	// Passed — когда этот самый текст прошёл проверку до показа; нулевое — не проходил
	Passed time.Time
}

// DraftMatch — черновик ответа, совпавший с отправленным
type DraftMatch struct {
	Sent  SentMessage
	Share float64
	// Phrase — самый длинный общий кусок словами черновика, без ссылок
	Phrase string
}

// Drafts — черновики ответа, каждое письмо целиком: тексты под пометками, затем
// без пометок — блоки кода и абзацы в бэктиках. Абзацы подряд — одно письмо, строка
// другого текста между ними его кончает
func Drafts(answer string) []Text {
	found := claimcheck.FindDraft(answer)
	var letters, blocks, inline []Text
	marked := map[string]bool{} // строки писем под пометками
	for _, c := range found.Copies() {
		to := found.Marks[c.Mark].To
		letters = append(letters, Text{To: to, Text: c.Own})
		if c.Rest != "" {
			// Код под «Проверил» бывает другим письмом
			letters = append(letters, Text{To: to, Text: c.Rest})
		}
		// Остальной код под «Проверил» — не часть письма
		for line := range strings.SplitSeq(c.Own+"\n"+c.Rest, "\n") {
			marked[strings.TrimSpace(line)] = true
		}
	}
	var block, paragraphs []string
	to := ""
	add := func(list *[]Text, lines *[]string) {
		isOwn := slices.ContainsFunc(*lines, func(l string) bool { return !marked[strings.TrimSpace(l)] })
		if isOwn {
			*list = append(*list, Text{To: to, Text: strings.Join(*lines, "\n")})
		}
		*lines = nil
	}
	endLetter := func() {
		if len([]rune(strings.Join(paragraphs, "\n"))) < minDraft {
			paragraphs = nil
		}
		add(&inline, &paragraphs)
	}
	for _, line := range mdfence.Lines(answer) {
		switch {
		case line.Kind == mdfence.FenceLine:
			endLetter()
			add(&blocks, &block)
		case line.Block > 0:
			block = append(block, line.Raw)
		case strings.TrimSpace(line.Raw) == "":
		default:
			if m := wholeParagraph().FindStringSubmatch(line.Raw); m != nil {
				paragraphs = append(paragraphs, m[1])
				continue
			}
			endLetter()
			if next, ok := claimcheck.MarkedFor(line.Raw); ok {
				to = next
			}
			for _, m := range inlineDraft().FindAllStringSubmatch(line.Raw, -1) {
				lines := []string{m[1]}
				add(&inline, &lines)
			}
		}
	}
	endLetter()
	add(&blocks, &block)
	return slices.Concat(letters, blocks, inline)
}

// MatchSent — первый черновик, у которого доля общих шинглов с отправленным
// после since (от меньшего из двух наборов) не ниже threshold и общих не
// меньше minShared; доля от меньшего ловит и отправку части черновика. Часть
// уходит только после показа письма, более раннее сообщение — его отправка, лишь
// когда совпало целиком. О сообщениях до проверки текста перед показом агент уже
// ответил. Письмо по тому же образцу в личный чат другого человека —
// не отправка этого
func MatchSent(drafts []Text, sent []SentMessage, since time.Time, threshold float64) (DraftMatch, bool) {
	best, from := DraftMatch{}, ""
	for _, d := range drafts {
		ds := shingles(d.Text)
		for _, s := range sent {
			if s.Date.Before(since) || !s.Date.After(d.Passed) || len([]rune(s.Text)) < minDraft || isOtherPerson(d.To, s.Chat) {
				continue
			}
			ss := shingles(s.Text)
			shared := 0
			for k := range ds {
				if _, ok := ss[k]; ok {
					shared++
				}
			}
			if shared < minShared {
				continue
			}
			share := float64(shared) / float64(min(len(ds), len(ss)))
			if s.Date.Before(d.First) && float64(shared)/float64(max(len(ds), len(ss))) < threshold {
				continue
			}
			if share >= threshold && share > best.Share {
				best, from = DraftMatch{Sent: s, Share: share}, d.Text
			}
		}
	}
	if best.Share == 0 {
		return DraftMatch{}, false
	}
	best.Phrase = commonPhrase(from, best.Sent.Text)
	return best, true
}

// phraseLimit — сколько знаков общей фразы показать в причине
const phraseLimit = 160

var word = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[\p{L}\p{N}_]+`) })

// commonPhrase — самый длинный ряд слов черновика, который стоит и в отправленном
func commonPhrase(draft, sent string) string {
	draft = link().ReplaceAllStringFunc(draft, func(l string) string { return strings.Repeat(" ", len(l)) })
	at := word().FindAllStringIndex(draft, -1)
	words := make([]string, len(at))
	for i, a := range at {
		words[i] = strings.ReplaceAll(strings.ToLower(draft[a[0]:a[1]]), "ё", "е")
	}
	other := textWords(sent)
	row := make([]int, len(other)+1) // row[j] — длина общего ряда, который кончается на other[j-1]
	end, size := 0, 0
	for i, w := range words {
		for j := len(other); j > 0; j-- {
			if other[j-1] != w {
				row[j] = 0
				continue
			}
			if row[j] = row[j-1] + 1; row[j] > size {
				end, size = i+1, row[j]
			}
		}
	}
	if size == 0 {
		return ""
	}
	phrase := strings.Join(strings.Fields(draft[at[end-size][0]:at[end-1][1]]), " ")
	if runes := []rune(phrase); len(runes) > phraseLimit {
		return string(runes[:phraseLimit]) + "…"
	}
	return phrase
}

// sentRepeat — что делать с ответом, который совпал не по делу
const sentRepeat = "Если это другое письмо или ответ нарочно цитирует отправленное, повтори его как есть."

func shingles(text string) map[string]struct{} {
	words := textWords(text)
	out := map[string]struct{}{}
	for i := 0; i+shingleWords <= len(words); i++ {
		out[strings.Join(words[i:i+shingleWords], " ")] = struct{}{}
	}
	return out
}

// ParseSent — сообщения из вывода reddy sent --json
func ParseSent(data []byte) ([]SentMessage, error) {
	var raw struct {
		Messages []struct {
			Chat    string `json:"chat"`
			Message struct {
				Date time.Time `json:"date"`
				Text string    `json:"text"`
			} `json:"message"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse reddy sent: %w", err)
	}
	out := make([]SentMessage, 0, len(raw.Messages))
	for _, m := range raw.Messages {
		out = append(out, SentMessage{Chat: m.Chat, Date: m.Message.Date, Text: m.Message.Text})
	}
	return out, nil
}

// sentReason — причина остановки за черновик, совпавший с отправленным:
// пользователь мог отправить его с правкой или частью (слово 03.12: «я могу
// отредактировать сообщение перед отправкой»), поэтому — сверить, а не
// «уже отправлен»
func sentReason(m DraftMatch, loc *time.Location) string {
	return fmt.Sprintf("Письмо в ответе похоже на сообщение, которое пользователь отправил в «%s» в %s: общих фраз %.0f%%, самая длинная — «%s». "+
		"Возможно, ушло всё письмо или его часть. Сверь с `reddy sent` и не показывай отправленное как неотправленное.",
		m.Sent.Chat, m.Sent.Date.In(loc).Format("02.01 15:04"), m.Share*100, m.Phrase)
}
