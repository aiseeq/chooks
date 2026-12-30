package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/akit/v2/hookstate"
)

// StopAnnouncer — хук Stop, без которого человека в этом раунде не зовут
const StopAnnouncer = "stop"

// StopOutcome — чем хук Stop закончил
type StopOutcome string

const (
	stopRunning StopOutcome = "running"
	// StopPassed — ответ пропущен
	StopPassed StopOutcome = "pass"
	// StopReturned — ход продолжается: ответ возвращён или к нему дана подсказка
	StopReturned StopOutcome = "returned"
	// StopCanceled — хук прервали, исхода у него нет
	StopCanceled StopOutcome = "canceled"
)

// stopRound — хуки одного события Stop. Claude Code запускает их разом, и возвращает
// ответ любой, поэтому человека зовёт тот, кто закончил последним
type stopRound struct {
	// Number растёт с каждым событием Stop и с каждым новым запросом: по нему хук
	// узнаёт, что раунд ещё его
	Number int `json:"number"`
	// Answer — отпечаток ответа, о котором событие
	Answer string `json:"answer,omitempty"`
	// Hooks — исход каждого хука, который начал работу
	Hooks map[string]StopOutcome `json:"hooks,omitempty"`
	// Announced — человека по этому событию уже зовут
	Announced bool `json:"announced,omitempty"`
}

func (r stopRound) isPassed() bool {
	for _, outcome := range r.Hooks {
		if outcome == stopRunning || outcome == StopReturned {
			return false
		}
	}
	return r.Hooks[StopAnnouncer] == StopPassed
}

// StopTurn — участие одного хука в раунде
type StopTurn struct {
	runtimeDir, session, hook string
	number                    int
}

// BeginStop отмечает, что хук начал работу. Тот же хук второй раз — это следующее
// событие с тем же ответом; isRetry — повтор хука после обрыва демона, раунд прежний
func BeginStop(ctx context.Context, runtimeDir, sessionID, answer, hook string, isRetry bool) (StopTurn, error) {
	turn := StopTurn{runtimeDir: runtimeDir, session: sessionID, hook: hook}
	err := turn.update(ctx, func(round *stopRound) bool {
		_, isRepeated := round.Hooks[hook]
		if len(round.Hooks) == 0 || round.Answer != answer || isRepeated && !isRetry {
			*round = stopRound{Number: round.Number + 1, Answer: answer, Hooks: map[string]StopOutcome{}}
		}
		round.Hooks[hook] = stopRunning
		turn.number = round.Number
		return true
	})
	if err != nil {
		return StopTurn{}, err
	}
	return turn, nil
}

// Await ждёт не дольше limit, пока начнут работу все hooks: с этого момента каждый
// из них сам позовёт человека, если закончит последним
func (t StopTurn) Await(ctx context.Context, hooks []string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		isReady := false
		err := t.update(ctx, func(round *stopRound) bool {
			isReady = round.Number != t.number || hasAll(round.Hooks, hooks)
			return false
		})
		if err != nil && ctx.Err() == nil {
			return err
		}
		if isReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(stopPoll):
		}
	}
}

func hasAll(started map[string]StopOutcome, hooks []string) bool {
	for _, hook := range hooks {
		if _, ok := started[hook]; !ok {
			return false
		}
	}
	return true
}

// End записывает исход хука. true — все закончили, ответ пропущен, и звать человека
// этому хуку. После возврата сессия снова работает: следующий конец хода звонит
func (t StopTurn) End(ctx context.Context, outcome StopOutcome) (bool, error) {
	isMine := false
	var stateErr error
	err := t.update(context.WithoutCancel(ctx), func(round *stopRound) bool {
		if round.Number != t.number {
			// Пришёл новый запрос: раунд о прошлом ответе закрыт
			return false
		}
		round.Hooks[t.hook] = outcome
		if outcome == StopReturned {
			stateErr = SaveSessionStateIn(ctx, t.runtimeDir, t.session, StateWorking)
		}
		if outcome == StopPassed && !round.Announced && round.isPassed() {
			round.Announced, isMine = true, true
		}
		return true
	})
	return isMine, errors.Join(err, stateErr)
}

// DropStop закрывает раунд сессии: поздний исход проверки о прошлом ответе не звонит.
// Попутно вычищает записи давно завершившихся сессий
func DropStop(ctx context.Context, runtimeDir, sessionID string) error {
	turn := StopTurn{runtimeDir: runtimeDir, session: sessionID}
	err := turn.update(context.WithoutCancel(ctx), func(round *stopRound) bool {
		isOpen := len(round.Hooks) > 0
		*round = stopRound{Number: round.Number + 1}
		return isOpen
	})
	if err != nil {
		return err
	}
	return cleanupStaleStates(filepath.Join(runtimeDir, stopRoundsDir))
}

const (
	stopRoundsDir = "stop-rounds"
	stopPoll      = 10 * time.Millisecond
)

// update даёт change запись раунда под замком и сохраняет её, если он вернул true.
// Нечитаемая запись — новый раунд
func (t StopTurn) update(ctx context.Context, change func(*stopRound) bool) error {
	path, err := hookstate.StatePath(filepath.Join(t.runtimeDir, stopRoundsDir), t.session)
	if err != nil {
		return fmt.Errorf("stop round path: %w", err)
	}
	return withStateLock(ctx, filepath.Dir(path), func() error {
		var round stopRound
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot read stop round: %w", err)
		}
		if err == nil && json.Unmarshal(data, &round) != nil {
			round = stopRound{}
		}
		if !change(&round) {
			return nil
		}
		if data, err = json.Marshal(round); err != nil {
			return fmt.Errorf("cannot encode stop round: %w", err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return fmt.Errorf("cannot write stop round: %w", err)
		}
		return nil
	})
}
