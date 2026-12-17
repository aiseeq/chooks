package claimcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/chooks/internal/atomicfile"
)

// Состояние хука в каталоге состояния chooks (~/.local/state/chooks):
// журнал claim-check.jsonl и каталог claim-check/ со счётчиком сбоев судьи и
// отказами писем по сессиям

// rateRe — отказ по темпу запросов: класс сбоя limit в журнале
var rateRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)rate limit|\b429\b|too many requests`) })

func (h Hook) stateDir() string { return filepath.Join(h.StateDir, "claim-check") }

// Сбои судьи подряд: на notifyAfter-м подряд — уведомление на рабочий стол,
// не чаще раза в notifyEvery (противник замысла, сценарий 6)
const (
	notifyAfter = 5
	notifyEvery = time.Hour
)

// health — счётчик подряд идущих сбоев судьи
type health struct {
	Failures   int       `json:"failures"`
	Reason     string    `json:"reason,omitempty"`
	Since      time.Time `json:"since,omitzero"`
	NotifiedAt time.Time `json:"notified_at,omitzero"`
}

func (h Hook) healthPath() string { return filepath.Join(h.stateDir(), "health.json") }

// judgeFailed считает сбой судьи; на пятом подряд и не чаще раза в час —
// уведомление. Ошибка уведомления — в лог хука: сбой судьи уже в журнале
func (h Hook) judgeFailed(reason string, now time.Time) {
	err := withFileLock(h.healthPath()+".lock", func() error {
		var state health
		if err := readJSON(h.healthPath(), &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.warn("claim check health unreadable, counter restarted", "error", err)
		}
		if state.Failures == 0 {
			state.Since = now
		}
		state.Failures++
		state.Reason = reason
		notify := state.Failures >= notifyAfter && (state.NotifiedAt.IsZero() || now.Sub(state.NotifiedAt) >= notifyEvery)
		if notify {
			state.NotifiedAt = now
		}
		if err := writeJSON(h.healthPath(), state); err != nil {
			return err
		}
		if notify && h.Notify != nil {
			message := fmt.Sprintf("claim-check: судья недоступен %d раз подряд (%s)", state.Failures, reason)
			if err := h.Notify("claim-check", message); err != nil {
				h.warn("claim check failure alert not delivered", "error", err)
			}
		}
		return nil
	})
	if err != nil {
		h.warn("claim check health not stored", "error", err)
	}
}

// judgeAnswered сбрасывает счётчик: после сбоев — строка «восстановлен» в
// журнале с числом сбоев до неё
func (h Hook) judgeAnswered(entry Entry, now time.Time) {
	err := withFileLock(h.healthPath()+".lock", func() error {
		var state health
		if err := readJSON(h.healthPath(), &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if state.Failures == 0 {
			return nil
		}
		recovered := Entry{Time: now.Format(time.RFC3339), Session: entry.Session, SessionID: entry.SessionID,
			Event: entry.Event, Outcome: OutcomeRecovered, Note: "восстановлен", AfterFailures: state.Failures,
			Reason: state.Reason}
		if !state.Since.IsZero() {
			recovered.FailingSince = state.Since.Format(time.RFC3339)
		}
		h.write(recovered)
		state.Failures, state.Reason, state.Since = 0, "", time.Time{}
		return writeJSON(h.healthPath(), state)
	})
	if err != nil {
		h.warn("claim check health not reset", "error", err)
	}
}

// sendState — отказы писем claim-check в ходе сессии: ключи отказанных
// текстов (их повтор проходит) и число отказов (не больше sendDenialLimit)
type sendState struct {
	Turn    string   `json:"turn"`
	Denials int      `json:"denials"`
	Keys    []string `json:"keys"`
}

// sendMarksState — ключи писем, которым отказано по меткам времени: их повтор
// проходит
type sendMarksState struct {
	Keys []string `json:"keys"`
}

// sendMarksKeep — сколько последних ключей отказов по меткам помнить
const sendMarksKeep = 32

// markSendDenied записывает отказ письму key по меткам; repeat — этому тексту
// уже отказывали, запись не меняется
func (h Hook) markSendDenied(session, key string) (repeat bool, err error) {
	path, err := h.sendStatePath(session)
	if err != nil {
		return false, err
	}
	path = strings.TrimSuffix(path, ".json") + ".marks.json"
	err = withFileLock(path+".lock", func() error {
		var state sendMarksState
		if err := readJSON(path, &state); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if repeat = slices.Contains(state.Keys, key); repeat {
			return nil
		}
		state.Keys = append(state.Keys, key)
		if len(state.Keys) > sendMarksKeep {
			state.Keys = state.Keys[len(state.Keys)-sendMarksKeep:]
		}
		return writeJSON(path, state)
	})
	return repeat, err
}

// sendDenialLimit — сколько отказов письмам claim-check даёт за ход сессии:
// дальше письмо проходит с записью retry_limit (противник замысла, сценарий 2)
const sendDenialLimit = 2

func (h Hook) sendStatePath(session string) (string, error) {
	if session == "" || strings.ContainsAny(session, `/\`) || session == "." || session == ".." {
		return "", fmt.Errorf("bad session id %q", session)
	}
	return filepath.Join(h.stateDir(), "send", session+".json"), nil
}

// readSendState — отказы хода turn: состояние прошлого хода не считается
func (h Hook) readSendState(path, turn string) (sendState, error) {
	var state sendState
	err := readJSON(path, &state)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && state.Turn != turn) {
		return sendState{Turn: turn}, nil
	}
	return state, err
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read state: %w", err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	return atomicfile.Write(path, data, 0o600)
}
