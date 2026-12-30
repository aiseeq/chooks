package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// slowAsker — судья, который отвечает не сразу
type slowAsker struct {
	fixedAsker
	wait time.Duration
}

func (a slowAsker) Ask(ctx context.Context, instructions, input string) (string, questioncheck.Usage, error) {
	time.Sleep(a.wait)
	return a.fixedAsker.Ask(ctx, instructions, input)
}

// Все четыре хука Stop настоящие: звонок идёт после вердикта судьи, а возвращённый
// ответ не глушит звонок к исправленному
func TestStopHooksRingAfterVerdict(t *testing.T) {
	const passed = `{"final":"","sourced":true,"marked":false,"evidence":""}`
	e := newClaimEnv(t)
	logFile, config := filepath.Join(e.root, "hook.log"), filepath.Join(e.root, "config.yaml")
	if err := os.WriteFile(config, fmt.Appendf(nil, "logger:\n  output: file\n  file: %s\ntools:\n  notifier:\n    enabled: false\n", logFile), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := func(answer, verdict string, isActive bool) (events []string) {
		t.Helper()
		if err := os.WriteFile(logFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": writeStopTranscript(t, e.root, answer), "hook_event_name": "Stop",
			"stop_hook_active": isActive, "last_assistant_message": answer, "background_tasks": []any{}, "session_crons": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		deps := claimDeps{judge: slowAsker{fixedAsker{answer: verdict, calls: new(int)}, 300 * time.Millisecond}, notify: func(string, string) error { return nil }}
		var wg sync.WaitGroup
		for _, hook := range []string{hookStop, hookUnsentCheck, hookClaimStop, hookNightHint} {
			wg.Go(func() {
				request := e.request(&bytes.Buffer{})
				request.Stdin, request.ConfigPath = bytes.NewReader(data), config
				if code, err := runHook(context.WithValue(hookctx.WithRequest(context.Background(), request), claimDepsKey{}, deps), hook); err != nil || code != exitAllowed {
					t.Errorf("%s: code %d, %v", hook, code, err)
				}
			})
		}
		wg.Wait()
		log, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`msg="(alert \w+|claim check stop)".*?(?:outcome=(\w+))?\n`).FindAllStringSubmatch(string(log), -1) {
			events = append(events, strings.TrimSpace(m[1]+" "+m[2]))
		}
		return events
	}
	for _, step := range []struct {
		name, answer, verdict string
		isActive              bool
		want                  []string
	}{
		{"судья вернул", stopDraft, claimAnswerFlag, false, []string{"claim check stop block"}},
		{"исправлено", "Готово: тест прошёл.", passed, true, []string{"claim check stop second_answer", "alert allowed"}},
	} {
		if got := stop(step.answer, step.verdict, step.isActive); !slices.Equal(got, step.want) {
			t.Fatalf("%s: %q, нужно %q", step.name, got, step.want)
		}
	}
	// Новый запрос возвращает сессию к работе
	request := e.request(&bytes.Buffer{})
	request.Stdin, request.ConfigPath = strings.NewReader(`{"session_id":"s1","hook_event_name":"UserPromptSubmit"}`), config
	if _, err := runHook(hookctx.WithRequest(context.Background(), request), hookUserPromptSubmit); err != nil {
		t.Fatal(err)
	}
	if got, want := stop(stopDraft, passed, false), []string{"claim check stop pass", "alert allowed"}; !slices.Equal(got, want) {
		t.Fatalf("судья пропустил: %q, нужно %q", got, want)
	}
}
