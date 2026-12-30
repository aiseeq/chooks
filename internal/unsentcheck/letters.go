package unsentcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/filelock"
)

// Память о показанных письмах — общая для всех сессий: черновик переходит в
// следующую беседу. Она отвечает на один вопрос — когда письмо показали впервые:
// часть его не могла уйти раньше

// letterVersion — с какой доли слов нового письма, стоявших в прежнем, это его
// новая версия. Доля — от нового: одна общая просьба не делает короткое прежнее
// письмо началом длинного, а остаток после отправленного абзаца — то же письмо. От 0,25
// до 0,4 на декабрьских ответах набор совпадений один, с 0,55 теряются верные
const letterVersion = 0.4

// lettersKeep — сколько помнить письмо после последнего показа
const lettersKeep = 2 * SentWindow

// lettersLockWait — сколько ждать другую сессию: запись занимает миллисекунды
const lettersLockWait = time.Second

// letter — показанное письмо: Words — разные слова последней версии
type letter struct {
	To    string    `json:"to,omitempty"`
	Words []string  `json:"words"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// rememberLetters ставит черновикам время первого показа и запоминает их
func rememberLetters(path string, drafts []Text, now time.Time) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("letters dir: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lettersLockWait) // context-first: safe — запись памяти доводится до конца
	defer cancel()
	lock, err := filelock.Lock(ctx, path+".lock", filelock.Exclusive)
	if err != nil {
		return fmt.Errorf("letters lock: %w", err)
	}
	defer filelock.Unlock(lock)
	var letters []letter
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read letters: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(data, &letters); err != nil {
			return fmt.Errorf("parse letters: %w", err)
		}
	}
	letters = slices.DeleteFunc(letters, func(l letter) bool { return now.Sub(l.Last) > lettersKeep })
	known := len(letters) // письма этого же ответа — не версии друг друга
	taken := map[int]bool{}
	for i := range drafts {
		d := &drafts[i]
		next := letter{To: d.To, Words: distinctWords(d.Text), First: now, Last: now}
		at, best := -1, 0.0
		for k := range letters[:known] {
			if share := versionShare(next, letters[k]); !taken[k] && share >= letterVersion && share > best {
				at, best = k, share
			}
		}
		if at < 0 {
			letters = append(letters, next)
		} else {
			next.First, taken[at] = letters[at].First, true
			letters[at] = next
		}
		d.First = next.First
	}
	if data, err = json.Marshal(letters); err != nil {
		return fmt.Errorf("encode letters: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("write letters: %w", err)
	}
	return nil
}

// versionShare — доля слов письма next, стоявших в prev; письма двум разным
// людям — разные
func versionShare(next, prev letter) float64 {
	if len(next.Words) == 0 || isOtherPerson(next.To, prev.To) {
		return 0
	}
	shared := 0
	for _, w := range next.Words {
		if _, ok := slices.BinarySearch(prev.Words, w); ok {
			shared++
		}
	}
	return float64(shared) / float64(len(next.Words))
}

// distinctWords — разные слова текста по алфавиту; короткие есть в любом письме
func distinctWords(text string) []string {
	words := slices.DeleteFunc(textWords(text), func(w string) bool { return len([]rune(w)) < 3 })
	slices.Sort(words)
	return slices.Compact(words)
}

// textWords — слова текста строчными буквами, без ссылок
func textWords(text string) []string {
	text = strings.ReplaceAll(strings.ToLower(link().ReplaceAllString(text, " ")), "ё", "е")
	return strings.Fields(nonWord().ReplaceAllString(text, " "))
}
