package unsentcheck

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/mdfence"
	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Сверка черновиков ответа с тем, что пользователь уже отправил: агент не
// показывает отправленное как черновик. Замер на ответах ~/work 24.11–08.12:
// 7 совпадений из 924 ответов с черновиком, одно ложное. Пары «черновик —
// отправленное»: дословные 77 из 77, частью 14 из 14, с правкой 40 из 41;
// пропуск — правка с долей 0,58.

// SentThreshold — доля общих шинглов, с которой черновик считается
// отправленным (при 0,6 на ноябре ложных 2 из 161, при 0,7 — 1)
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
}

// DraftMatch — черновик ответа, совпавший с отправленным
type DraftMatch struct {
	Sent  SentMessage
	Share float64
}

// Drafts — черновики ответа: сначала блоки кода, затем текст в бэктиках от 60
// знаков вне их
func Drafts(answer string) []Text {
	var blocks, inline []Text
	var block []string
	to := ""
	finish := func() {
		if len(block) > 0 {
			blocks = append(blocks, Text{to, strings.Join(block, "\n")})
			block = nil
		}
	}
	for _, line := range mdfence.Lines(answer) {
		switch {
		case line.Kind == mdfence.FenceLine:
			finish()
		case line.Block > 0:
			block = append(block, line.Raw)
		default:
			if next, ok := claimcheck.MarkedFor(line.Raw); ok {
				to = next
			}
			for _, m := range inlineDraft().FindAllStringSubmatch(line.Raw, -1) {
				inline = append(inline, Text{to, m[1]})
			}
		}
	}
	finish()
	return append(blocks, inline...)
}

// MatchSent — первый черновик, у которого доля общих шинглов с отправленным
// после since (от меньшего из двух наборов) не ниже threshold и общих не
// меньше minShared; доля от меньшего ловит и отправку части черновика. Письмо по
// тому же образцу в личный чат другого человека — не отправка этого
func MatchSent(drafts []Text, sent []SentMessage, since time.Time, threshold float64) (DraftMatch, bool) {
	best := DraftMatch{}
	for _, d := range drafts {
		ds := shingles(d.Text)
		for _, s := range sent {
			if s.Date.Before(since) || len([]rune(s.Text)) < minDraft || isOtherPerson(d.To, s.Chat) {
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
			if share >= threshold && share > best.Share {
				best = DraftMatch{Sent: s, Share: share}
			}
		}
	}
	return best, best.Share > 0
}

func shingles(text string) map[string]struct{} {
	norm := strings.ReplaceAll(strings.ToLower(text), "ё", "е")
	words := strings.Fields(nonWord().ReplaceAllString(norm, " "))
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
	return fmt.Sprintf("Черновик в ответе совпадает с сообщением, которое пользователь отправил в «%s» в %s (общих фраз %.0f%%): "+
		"ушёл весь черновик или его часть. Сверь с `reddy sent` и не показывай отправленное как неотправленное; "+
		"если ответ нарочно цитирует отправленное, повтори его как есть.",
		m.Sent.Chat, m.Sent.Date.In(loc).Format("02.01 15:04"), m.Share*100)
}
