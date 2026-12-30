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
// письмо началом длинного, а остаток после отправленного абзаца — то же письмо. На
// декабрьских ответах 0,4 находит все верные; 0,25 добавляет 2 ложных, 0,55 теряет верный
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

// readLetters — память без писем, которым вышел срок
func readLetters(path string, now time.Time) ([]letter, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read letters: %w", err)
	}
	var letters []letter
	if err := json.Unmarshal(data, &letters); err != nil {
		return nil, fmt.Errorf("parse letters: %w", err)
	}
	return slices.DeleteFunc(letters, func(l letter) bool { return now.Sub(l.Last) > lettersKeep }), nil
}

// rememberLetters ставит черновикам время первого показа и запоминает их. При сбое
// первый показ — сейчас: вернёт только сообщение, совпавшее целиком. Нечитаемая
// память начинается заново
func rememberLetters(path string, drafts []Text, now time.Time) error {
	for i := range drafts {
		drafts[i].First = now
	}
	if path == "" {
		return nil
	}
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
	letters, readErr := readLetters(path, now)
	data, err := json.Marshal(addLetters(letters, drafts, now))
	if err != nil {
		return errors.Join(readErr, fmt.Errorf("encode letters: %w", err))
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return errors.Join(readErr, fmt.Errorf("write letters: %w", err))
	}
	return readErr
}

// addLetters ставит черновикам время первого показа по памяти letters и добавляет их к
// ней. Новая версия заменяет прежнюю, а отрывок письма и чужой короткий текст с его
// словами встают рядом: само письмо ещё покажут
func addLetters(letters []letter, drafts []Text, now time.Time) []letter {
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
		if at >= 0 {
			next.First = letters[at].First
		}
		d.First = next.First
		if at >= 0 && versionShare(letters[at], next) >= letterVersion {
			letters[at], taken[at] = next, true
		} else {
			letters = append(letters, next)
		}
	}
	return letters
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
