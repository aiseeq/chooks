package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// stopStage — сессия, хуки Stop которой запускают вместе
type stopStage struct {
	t       *testing.T
	runtime string
	config  *core.Config
	mu      sync.Mutex
}

func newStopStage(t *testing.T) *stopStage {
	s := &stopStage{t: t, runtime: t.TempDir(),
		config: &core.Config{Tools: map[string]core.ToolConfig{"notifier": {Enabled: false}}}}
	s.prompt()
	return s
}

func (s *stopStage) request(out io.Writer) hookctx.Context {
	return hookctx.New(nil, out, io.Discard, []string{"HOME=" + s.runtime, "XDG_RUNTIME_DIR=" + s.runtime}, s.runtime, 100, 50)
}

func (s *stopStage) dir() string { return filepath.Join(s.runtime, "chooks") }

// prompt — новый запрос человека
func (s *stopStage) prompt() {
	s.t.Helper()
	if err := core.DropStop(s.t.Context(), s.dir(), "s"); err != nil {
		s.t.Fatal(err)
	}
	s.save(core.StateWorking)
}

func (s *stopStage) save(state core.SessionState) {
	s.t.Helper()
	if err := core.SaveSessionStateIn(s.t.Context(), s.dir(), "s", state); err != nil {
		s.t.Fatal(err)
	}
}

// check — хук события Stop: начинает через start, работает work и пишет output
type check struct {
	start, work time.Duration
	output      string
	code        int
	isLost      bool
	isKilled    bool // убит, не дойдя до конца
}

// stop запускает хуки одного ответа разом и ждёт их, как Claude Code. Ключ — хук,
// значения — что его вызов сделал со звонком
func (s *stopStage) stop(answer string, isActive bool, checks map[string]check) (rang []string) {
	s.t.Helper()
	data, err := json.Marshal(map[string]any{"session_id": "s", "hook_event_name": "Stop", "last_assistant_message": answer,
		"stop_hook_active": isActive, "background_tasks": []any{}, "session_crons": []any{}})
	if err != nil {
		s.t.Fatal(err)
	}
	var wg sync.WaitGroup
	for hook, c := range checks {
		wg.Go(func() {
			time.Sleep(c.start)
			var out bytes.Buffer
			logger, request := &captureLogger{}, s.request(&out)
			terminated := make(chan struct{})
			ctx := hookctx.WithRequest(context.Background(), request)
			if c.isKilled {
				if _, err := core.BeginStop(ctx, s.dir(), "s", answerKey(&core.ToolInput{LastAssistantMessage: answer, StopHookActive: isActive}), hook, false); err != nil {
					s.t.Error(err)
				}
				return
			}
			code, err := runInStopRound(ctx, hook, data, c.isLost, s.config, logger, request, terminated, func(_ context.Context, request hookctx.Context) (int, error) {
				time.Sleep(c.work)
				_, err := io.WriteString(request.Stdout, c.output)
				return c.code, err
			})
			if err != nil || code != c.code || out.String() != c.output {
				s.t.Errorf("%s: code %d, output %q, %v", hook, code, out.String(), err)
			}
			if slices.ContainsFunc(logger.infos, func(l string) bool { return strings.Contains(l, "alert allowed") }) {
				s.mu.Lock()
				rang = append(rang, hook)
				s.mu.Unlock()
			}
		})
	}
	wg.Wait()
	return rang
}

func (s *stopStage) want(step string, rang []string, count int, state core.SessionState) {
	s.t.Helper()
	got, _, err := core.LookupSessionStateIn(s.dir(), "s")
	if err != nil || len(rang) != count || got != state {
		s.t.Fatalf("%s: звонили %q, состояние %q %v; нужно звонков %d, состояние %q", step, rang, got, err, count, state)
	}
}

const (
	blocked = `{"decision":"block","reason":"проверь"}`
	hinted  = `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":"ночь"}}`
)

// Человека зовут один раз и к пропущенному ответу, кто бы из хуков ни закончил
// последним; возвращённый ответ оставляет сессию работающей
func TestStopRoundRingsOnceAfterChecks(t *testing.T) {
	quick := func(change map[string]check) map[string]check {
		all := map[string]check{hookStop: {}, hookUnsentCheck: {}, hookClaimStop: {}, hookNightHint: {}}
		for hook, c := range change {
			all[hook] = c
		}
		return all
	}
	for name, first := range map[string]map[string]check{
		"судья вернул через 40 с":     {hookClaimStop: {work: 40 * time.Second, output: blocked}},
		"сверка отправленного 2 с":    {hookUnsentCheck: {work: 2 * time.Second, output: blocked}},
		"сверка раньше stop":          {hookStop: {start: 300 * time.Millisecond}, hookUnsentCheck: {output: blocked}},
		"ночная подсказка":            {hookNightHint: {work: time.Second, output: hinted}},
		"подсказка раньше stop":       {hookStop: {start: 300 * time.Millisecond}, hookNightHint: {output: hinted}},
		"вернули двое":                {hookClaimStop: {work: 5 * time.Second, output: blocked}, hookUnsentCheck: {output: blocked}},
		"вернул, а судья ещё шёл":     {hookClaimStop: {work: 5 * time.Second}, hookUnsentCheck: {output: blocked}},
		"проверки начались позже":     {hookClaimStop: {start: 700 * time.Millisecond, output: blocked}},
		"судья оборван с демоном":     {hookClaimStop: {isLost: true, code: exitBlocked}},
		"сверка повторена без демона": {hookUnsentCheck: {isLost: true, output: blocked}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStopStage(t)
				s.want("возврат", s.stop("Черновик", false, quick(first)), 0, core.StateWorking)
				s.want("исправленный ответ", s.stop("Готово", true, quick(nil)), 1, core.StateDone)
			})
		})
	}
	for name, only := range map[string]struct {
		checks map[string]check
		last   string
	}{
		"судья пропустил через 40 с":  {quick(map[string]check{hookClaimStop: {work: 40 * time.Second}}), hookClaimStop},
		"сверка пропустила через 2 с": {quick(map[string]check{hookUnsentCheck: {work: 2 * time.Second}}), hookUnsentCheck},
		"stop начал последним":        {quick(map[string]check{hookStop: {start: 5 * time.Second}}), hookStop},
		"проверок в настройках нет":   {map[string]check{hookStop: {}}, hookStop},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStopStage(t)
				rang := s.stop("Готово", false, only.checks)
				s.want("пропущен", rang, 1, core.StateDone)
				if rang[0] != only.last {
					t.Errorf("звонил %s, нужно %s", rang[0], only.last)
				}
			})
		})
	}
}

// Тот же ответ второй раз — новое событие, а не прежнее: возврат в прошлом раунде его не глушит
func TestStopRoundSameAnswerAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopStage(t)
		passed := map[string]check{hookStop: {}, hookUnsentCheck: {}, hookClaimStop: {}, hookNightHint: {}}
		s.want("возврат", s.stop("Готово", true, map[string]check{hookStop: {}, hookUnsentCheck: {}, hookClaimStop: {output: blocked}, hookNightHint: {}}), 0, core.StateWorking)
		s.want("тот же ответ", s.stop("Готово", true, passed), 1, core.StateDone)
		// Фоновая задача разбудила агента без нового запроса, и ответ снова тот же
		s.save(core.StateWorking)
		s.want("тот же ответ после звонка", s.stop("Готово", true, passed), 1, core.StateDone)
		// Повтор stop после обрыва демона — прежнее событие, второго звонка нет
		s.save(core.StateWorking)
		s.want("повтор stop", s.stop("Готово", true, map[string]check{hookStop: {isLost: true}}), 0, core.StateWorking)
	})
}

// Поздний исход проверки не звонит о прошлом ответе и не меняет состояние нового хода
func TestStopRoundNewPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopStage(t)
		go func() {
			time.Sleep(10 * time.Second)
			s.prompt()
		}()
		rang := s.stop("Готово", false, map[string]check{hookStop: {}, hookUnsentCheck: {work: 12 * time.Second}, hookClaimStop: {work: 40 * time.Second}, hookNightHint: {}})
		s.want("новый запрос", rang, 0, core.StateWorking)
	})
}

// Проверка убита: никто не звонит, состояние «работа», и человека позовёт минутное напоминание
func TestStopRoundKilledCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopStage(t)
		s.want("убита", s.stop("Готово", false, map[string]check{hookStop: {}, hookUnsentCheck: {}, hookClaimStop: {isKilled: true}, hookNightHint: {}}), 0, core.StateWorking)
		logger, request := &captureLogger{}, s.request(io.Discard)
		decision := announceSessionEvent(t.Context(), core.EventNotification, &core.ToolInput{SessionID: "s", NotificationType: "idle_prompt"}, s.config, logger, &request)
		if !decision.Alert {
			t.Fatalf("%+v", decision)
		}
	})
}

// В прошлом раунде начали не все хуки: новый ответ в него не попадает
func TestStopRoundAfterPartialRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopStage(t)
		s.want("возврат", s.stop("Черновик", false, map[string]check{hookStop: {}, hookUnsentCheck: {output: blocked}}), 0, core.StateWorking)
		late := check{start: 100 * time.Millisecond}
		s.want("судья вернул", s.stop("Готово", true, map[string]check{hookStop: late, hookUnsentCheck: late, hookClaimStop: {work: 40 * time.Second, output: blocked}, hookNightHint: {}}), 0, core.StateWorking)
	})
}

// Раунд перестал записываться посреди события: лишний звонок лучше пропущенного
func TestStopRoundLostMidway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopStage(t)
		go func() {
			time.Sleep(stopStartWait / 2)
			s.breakRounds()
		}()
		s.want("сбой записи", s.stop("Готово", false, map[string]check{hookStop: {}}), 1, core.StateDone)
	})
}

// breakRounds ставит файл на место папки раундов
func (s *stopStage) breakRounds() {
	s.t.Helper()
	rounds := filepath.Join(s.dir(), "stop-rounds")
	if err := errors.Join(os.RemoveAll(rounds), os.WriteFile(rounds, nil, 0o600)); err != nil {
		s.t.Error(err)
	}
}

// Раунд не записать: stop звонит сам, как раньше
func TestStopRoundUnavailable(t *testing.T) {
	s := newStopStage(t)
	s.breakRounds()
	data := []byte(`{"session_id":"s","hook_event_name":"Stop"}`)
	isRun := false
	code, err := runInStopRound(t.Context(), hookStop, data, false, s.config, &captureLogger{}, s.request(io.Discard), nil, func(context.Context, hookctx.Context) (int, error) {
		isRun = true
		return exitAllowed, nil
	})
	if !isRun || code != exitAllowed || err != nil {
		t.Fatalf("run %v, code %d, %v", isRun, code, err)
	}
}
