package claimcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Проверка текста до показа (chooks text-check): те же судья и память, что у Stop.
// Прошедший текст Stop больше не судит и не возвращает из-за времени

// EventText — текст для людей проверен до показа
const EventText = "text"

// CheckCommand — проверка файла с текстом до показа
const CheckCommand = "chooks text-check <файл>"

// passedKeep — сколько прошедших текстов помнить в сессии
const passedKeep = 64

// passedText — текст, который прошёл все проверки до показа: Key — хеш его слов и
// знаков без переносов и регистра, At — когда его сверили с отправленным
type passedText struct {
	To  string    `json:"to"`
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

// Passed — тексты сессии, прошедшие проверку до показа
type Passed []passedText

func passedKey(text string) string { return textKey(normalizeSpace(text)) }

func passedPath(stateDir, session string) (string, error) {
	if session == "" || session != filepath.Base(session) || session == "." || session == ".." {
		return "", fmt.Errorf("bad session id %q", session)
	}
	return filepath.Join(stateDir, "claim-check", "passed", session+".json"), nil
}

// ReadPassed — память сессии session; её нет — пусто
func ReadPassed(stateDir, session string) (Passed, error) {
	path, err := passedPath(stateDir, session)
	if err != nil {
		return nil, err
	}
	var passed Passed
	if err := readJSON(path, &passed); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return passed, nil
}

// At — когда этот самый текст адресату to прошёл проверку; нулевое — не проходил
func (p Passed) At(to, text string) time.Time {
	key := passedKey(text)
	for _, one := range slices.Backward(p) {
		if one.Key == key && (Mark{To: to}).isSameAddressee(Mark{To: one.To}) {
			return one.At
		}
	}
	return time.Time{}
}

// passed — память сессии; не прочлась — тексты проверяются заново
func (h Hook) passed(session string) Passed {
	if session == "" {
		return nil
	}
	passed, err := ReadPassed(h.StateDir, session)
	if err != nil {
		h.warn("claim check passed texts unreadable, judged again", "error", err)
	}
	return passed
}

// passedOf — тексты ответа found, прошедшие проверку до показа
func (p Passed) passedOf(found Draft) []Copy {
	return slices.DeleteFunc(found.Copies(), func(c Copy) bool {
		mark := found.Marks[c.Mark]
		return mark.Kind != markKinds[verifiedMark] || p.At(mark.To, c.Own).IsZero()
	})
}

// PassTexts запоминает тексты found: проверка до показа закончена без замечаний или
// каждое подтверждено; at — время этой проверки
func (h Hook) PassTexts(session string, found Draft, at time.Time) error {
	path, err := passedPath(h.StateDir, session)
	if err != nil {
		return err
	}
	return withFileLock(path+".lock", func() error {
		var passed Passed
		if err := readJSON(path, &passed); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, c := range found.Copies() {
			passed = append(passed, passedText{To: found.Marks[c.Mark].To, Key: passedKey(c.Own), At: at})
		}
		return writeJSON(path, passed[max(0, len(passed)-passedKeep):])
	})
}

// ReadyDraft разбирает файл с текстом, каким его покажут: у каждого текста пометка
// «ТЕКСТ ПРОВЕРЕН: <адресат>» над ним и «Проверил: <id>» под ним
func ReadyDraft(answer string) (Draft, error) {
	found := FindDraft(answer)
	isReady := func(c Copy) bool { m := found.Marks[c.Mark]; return m.isVerified() && m.person() != "" }
	copies := found.Copies()
	if len(copies) == 0 || slices.ContainsFunc(copies, func(c Copy) bool { return !isReady(c) }) {
		return found, fmt.Errorf("в файле нужен текст, каким его увидит пользователь: над ним «%s: <адресат>», каждый абзац отдельной строкой в `коде`, под ним «Проверил: <id агента>»", verifiedMark)
	}
	for _, c := range copies {
		if c.Rest != "" {
			return found, fmt.Errorf("под «Проверил» в файле ещё текст: «%s». Дай ему свою пометку или убери", c.Rest)
		}
	}
	return found, nil
}

// JudgeTexts — утверждения без проверки в текстах до их показа. isPartial — тексты
// сверены не до конца. Возврат ждёт подтверждения так же, как у Stop (StoreReply)
func (h Hook) JudgeTexts(ctx context.Context, event StopEvent) ([]Fact, bool, error) {
	started := h.now()
	found := FindDraft(event.LastMessage)
	event.Draft = found.Text
	entry := Entry{Time: started.Format(time.RFC3339), Session: event.Name, SessionID: event.SessionID,
		Transcript: event.TranscriptPath, Event: EventText, Prompt: h.Prompt, Channel: draftChannel}
	ctx, cancel := context.WithTimeout(ctx, h.Budget)
	defer cancel()
	event.beforeShow = true
	reason, err := h.stopReason(ctx, event, &entry, started)
	if err != nil {
		return nil, true, err
	}
	entry.Outcome = OutcomePass
	if reason != "" {
		entry.Outcome = OutcomeBlock
	}
	h.finish(entry, started)
	return entry.Facts, entry.Partial, nil
}

// textInput — вход судьи о тексте, которого в транскрипте ещё нет: беседа до конца
// файла. Команда проверки стоит на месте вызова отправки, без id: ждать его запись не надо
func (h Hook) textInput(ctx context.Context, event StopEvent) (*Input, error) {
	command, err := json.Marshal(map[string]string{"command": "chooks text-check"})
	if err != nil {
		return nil, fmt.Errorf("encode text check call: %w", err)
	}
	call := &OutboundEvent{ToolName: "Bash", ToolInput: command}
	return h.waitLine(ctx, event.TranscriptPath, Options{Answer: event.Draft}, call, false, func(*row) bool { return false })
}

// LateIn — метки времени в текстах found позже now и now в поясе этих текстов
func (h Hook) LateIn(found Draft, now time.Time) ([]TimeMark, time.Time) {
	now = h.answerClock(found.Text, now)
	return h.lateMarks(found.Text, now), now
}

// UnseenLines — строки текстов found, которых нет в записях агентов из «Проверил»:
// им дали другую версию. missing — номера, чьей записи не нашлось
func (h Hook) UnseenLines(ctx context.Context, transcriptPath string, found Draft) (unseen, missing []string, err error) {
	var seen strings.Builder
	for _, id := range slices.Compact(slices.Sorted(slices.Values(found.Reviews))) {
		paths, err := h.reviewRecords(transcriptPath, id)
		if err != nil {
			return nil, nil, err
		}
		if len(paths) == 0 {
			missing = append(missing, id)
		}
		for _, path := range paths {
			if err := eachTailLine(ctx, path, reviewsTail, func(line []byte) { addStrings(&seen, line) }); err != nil {
				return nil, nil, err
			}
		}
	}
	if seen.Len() == 0 {
		return nil, missing, nil
	}
	all := seen.String()
	for _, c := range found.Copies() {
		// Текст без кириллицы начинается с адресата из пометки: проверяющему его не дают
		addressee := plainWords(found.Marks[c.Mark].To)
		for line := range strings.Lines(c.Own) {
			words := plainWords(line)
			if words != addressee && strings.TrimSpace(words) != "" && !strings.Contains(all, words) {
				unseen = append(unseen, strings.TrimSpace(line))
			}
		}
	}
	return unseen, missing, nil
}

// reviewRecords — файлы с записью агента id: суб-агента любой сессии проекта (текст
// бывает проверен до /clear) или бойца
func (h Hook) reviewRecords(transcriptPath, id string) ([]string, error) {
	if id != filepath.Base(id) || strings.ContainsAny(id, `*?[\`) {
		return nil, fmt.Errorf("bad review id %q", id)
	}
	patterns := []string{filepath.Join(filepath.Dir(transcriptPath), "*", "subagents", "agent-"+id+"*.jsonl")}
	task, err := h.workerTask(id)
	if err != nil {
		return nil, err
	}
	if task != "" {
		for _, name := range []string{"*.jsonl", "*.md", "*.txt"} {
			patterns = append(patterns, filepath.Join(task, name))
		}
	}
	var paths []string
	for _, pattern := range patterns {
		found, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("find records of review %s: %w", id, err)
		}
		paths = append(paths, found...)
	}
	return paths, nil
}

// addStrings дописывает слова всех строк JSON-записи line; не JSON — самой line
func addStrings(b *strings.Builder, line []byte) {
	var value any
	if json.Unmarshal(line, &value) != nil {
		b.WriteString(plainWords(string(line)))
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			b.WriteString(plainWords(v))
		case []any:
			for _, one := range v {
				walk(one)
			}
		case map[string]any:
			for _, one := range v {
				walk(one)
			}
		}
	}
	walk(value)
}

// plainWords — слова текста через пробел, с пробелами по краям: оформление и знаки
// версию не меняют
func plainWords(text string) string {
	text = strings.ReplaceAll(strings.ToLower(text), "ё", "е")
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return " " + strings.Join(words, " ") + " "
}
