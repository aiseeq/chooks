package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/hookproxy"
	"github.com/aiseeq/chooks/internal/questioncheck"
	"github.com/aiseeq/chooks/internal/tools"
	"github.com/aiseeq/chooks/internal/understandcheck"
)

// claimEnv — каталоги запроса и заглушки codex и claude: ни одна модель не
// вызывается. Заглушки спят FAKE_*_DELAY секунд в дочернем sleep и пишут pid
// свой и sleep: по ним тест видит, что процессы не остались
type claimEnv struct {
	root, bin, pids string
	env             []string
}

// stopDraft — ответ с текстом для людей: только такой claim-stop и судит
const stopDraft = "**ЧЕРНОВИК, НА ПРОВЕРКЕ.** Готово: тест прошёл."

const (
	// claimAnswerFlag — отказ в обеих схемах: письма (claims) и текста людям
	// (final), заглушка codex у них одна
	claimAnswerFlag = `{"claims":[{"text":"тест прошёл","verdict":"unchecked","basis":"нет вызова go test","could_check":"go test ./..."}],"final":"тест прошёл","sourced":false,"marked":false,"evidence":"go test ./..."}`
	understandFix   = `{"verdict":"fix","fixes":[{"quote":"напиши","action":"тест прошёл","why":"в реплике этого нет","fix":"убери"}]}`
)

func newClaimEnv(t *testing.T) claimEnv {
	t.Helper()
	root := t.TempDir()
	e := claimEnv{root: root, bin: filepath.Join(root, "bin"), pids: filepath.Join(root, "pids")}
	for _, dir := range []string{e.bin, e.pids, filepath.Join(root, "home")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	agent, _ := json.Marshal(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": claimAnswerFlag}})
	claude, _ := json.Marshal(map[string]any{"result": understandFix, "is_error": false, "usage": map[string]int{"input_tokens": 5, "output_tokens": 1}})
	scripts := map[string]string{
		"codex": `#!/bin/sh
echo $$ >> "$FAKE_PIDS/codex"
printf '%s\n' "CODEX_HOME=$CODEX_HOME $*" >> "$FAKE_PIDS/codex-args"
cat > /dev/null
if [ -n "$FAKE_CODEX_OUT_HOME" ] && [ "$CODEX_HOME" = "$FAKE_CODEX_OUT_HOME" ]; then
	echo '{"type":"turn.started"}'
	echo '{"type":"turn.failed","error":{"message":"Your workspace is out of credits. Ask your workspace owner to refill."}}'
	exit 1
fi
sleep "$FAKE_CODEX_DELAY" &
echo $! >> "$FAKE_PIDS/codex"
wait $!
cat <<'EOF'
` + string(agent) + `
{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10}}
EOF
`,
		// worker account pick: work — ~/.codex; отказ на work (--out work) —
		// замена personal; FAKE_WORKER_NONE — годной учётки нет (код 1),
		// FAKE_WORKER_FAIL — ошибка вызова (код 2)
		"worker": `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_PIDS/worker-args"
if [ -n "$FAKE_WORKER_FAIL" ]; then
	echo "worker: неверный вызов" >&2
	exit 2
fi
if [ -n "$FAKE_WORKER_NONE" ]; then
	echo '{"account":"","accounts":[{"name":"work","status":"исключена","reason":"нет кредитов до 18:45"}]}'
	exit 1
fi
name=work
home="$HOME/.codex"
case " $* " in *" --out work "*) name=personal; home="$HOME/.codex-personal";; esac
printf '{"account":"%s","codex_home":"%s","marked":false}\n' "$name" "$home"
`,
		"claude": `#!/bin/sh
echo $$ >> "$FAKE_PIDS/claude"
cat > /dev/null
sleep "$FAKE_CLAUDE_DELAY" &
echo $! >> "$FAKE_PIDS/claude"
wait $!
cat <<'EOF'
` + string(claude) + `
EOF
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(e.bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	approved := filepath.Join(root, "approved")
	if err := os.WriteFile(approved, []byte("opus claude-opus-9-1\nluna gpt-6-luna\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.env = []string{"HOME=" + filepath.Join(root, "home"), "PATH=" + e.bin + ":/usr/bin:/bin", "MODELS_APPROVED=" + approved,
		"XDG_RUNTIME_DIR=" + filepath.Join(root, "run"), "XDG_STATE_HOME=" + filepath.Join(root, "state"), "FAKE_PIDS=" + e.pids}
	return e
}

func (e claimEnv) request(stdout *bytes.Buffer, extra ...string) hookctx.Context {
	return hookctx.New(strings.NewReader(""), stdout, &bytes.Buffer{}, append(append([]string{}, e.env...), extra...), e.root, 100, 99)
}

// alive — pid ещё жив и не зомби
func alive(pid int) bool { return !processExited(pid) }

func processExited(pid int) bool {
	stat, err := proc.ReadStat("/proc", pid)
	return proc.Gone(err) || stat.State == "Z" || stat.State == "X"
}

func (e claimEnv) assertNoProcesses(t *testing.T) {
	t.Helper()
	entries, _ := os.ReadDir(e.pids)
	for _, entry := range entries {
		// codex-args и worker-args — аргументы вызовов, не PID
		if strings.HasSuffix(entry.Name(), "-args") {
			continue
		}
		f, err := os.Open(filepath.Join(e.pids, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			pid, err := strconv.Atoi(strings.TrimSpace(scanner.Text()))
			if err != nil {
				t.Fatalf("%s: pid line %q: %v", entry.Name(), scanner.Text(), err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for alive(pid) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if alive(pid) {
				t.Errorf("%s process %d left running", entry.Name(), pid)
			}
		}
		f.Close()
	}
}

func readJournal(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("journal: %v", err)
	}
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

const claimLetter = "Иван, тест прошёл."

func letterTranscript(t *testing.T, dir string) string {
	t.Helper()
	human, _ := json.Marshal("напиши Иван итог")
	call, _ := json.Marshal(map[string]any{"to": "Иван", "message": claimLetter})
	lines := []string{
		`{"type":"user","message":{"role":"user","content":` + string(human) + `},"uuid":"u1","timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"},"sessionId":"s"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"SendMessage","input":` + string(call) + `}]},"uuid":"a1","timestamp":"2026-11-23T00:00:05Z","sessionId":"s"}`,
	}
	path := filepath.Join(dir, "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Письмо: судьи понимания и claim-check идут параллельно через настоящие
// CLIJudge на заглушках codex и claude с задержками в единицах u. Сроки как в
// хуке: понимание 30u, claim-check 75u, таймаут хука 90u. Отказ одного судьи
// не теряется при сбое или таймауте другого, процессы не остаются
func TestLetterJudgesCombined(t *testing.T) {
	// u и задержки сохраняют запас на запуск заглушки под нагрузкой гейта.
	// Первый сценарий оставляет 800 мс между ответом судьи и сроком 30u.
	const u = 40 * time.Millisecond
	cases := []struct {
		name                      string
		understand, claim         float64 // задержки в u
		wantUnderstand, wantClaim bool
		understandVerdict         string
		claimOutcome              string
	}{
		// 50 и 50: понимание выходит за свои 30u — таймаут, отказ
		// claim-check остаётся
		{"50/50", 50, 50, false, true, understandcheck.VerdictTimeout, claimcheck.OutcomeDeny},
		{"15/50 both deny", 15, 50, true, true, understandcheck.VerdictFix, claimcheck.OutcomeDeny},
		{"claim hangs", 15, 100, true, false, understandcheck.VerdictFix, claimcheck.OutcomeError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Сценарий почти целиком ждёт заглушки судей, процессор свободен
			t.Parallel()
			e := newClaimEnv(t)
			transcript := letterTranscript(t, e.root)
			secs := func(n float64) string { return strconv.FormatFloat((time.Duration(n) * u).Seconds(), 'f', 3, 64) }
			var stdout bytes.Buffer
			req := e.request(&stdout, "FAKE_CODEX_DELAY="+secs(tc.claim), "FAKE_CLAUDE_DELAY="+secs(tc.understand))
			deps := claimDeps{understandBudget: 30 * u, sendBudget: 75 * u, notify: func(string, string) error { return nil }}
			ctx := context.WithValue(hookctx.WithRequest(context.Background(), req), claimDepsKey{}, deps)
			config, logger := silentConfigNoEnv(t)
			input, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "tool_name": "SendMessage",
				"tool_use_id": "toolu_1", "tool_input": map[string]any{"to": "Иван", "message": claimLetter}})
			started := time.Now()
			runUnderstandCheck(ctx, input, config, logger, &stdout)
			elapsed := time.Since(started)
			if elapsed >= 90*u {
				t.Errorf("hook took %s, over its 90u timeout %s", elapsed, 90*u)
			}
			var out preToolDenyOutput
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.HookSpecificOutput.PermissionDecision != "deny" {
				t.Fatalf("no deny: %q %v", stdout.String(), err)
			}
			reason := out.HookSpecificOutput.PermissionDecisionReason
			if got := strings.Contains(reason, "Проверка понимания"); got != tc.wantUnderstand {
				t.Errorf("understand reason present=%v, want %v:\n%s", got, tc.wantUnderstand, reason)
			}
			if got := strings.Contains(reason, "claim-check") && strings.Contains(reason, "«тест прошёл» — unchecked: нет вызова go test"); got != tc.wantClaim {
				t.Errorf("claim reason present=%v, want %v:\n%s", got, tc.wantClaim, reason)
			}
			state := filepath.Join(e.root, "state", "chooks")
			if got := readJournal(t, filepath.Join(state, "understand-check.jsonl")); got[0]["verdict"] != tc.understandVerdict {
				t.Errorf("understand journal %v", got)
			}
			claim := readJournal(t, claimcheck.JournalPath(state))
			if claim[0]["outcome"] != tc.claimOutcome || claim[0]["event"] != "send" {
				t.Errorf("claim journal %v", claim)
			}
			args, err := os.ReadFile(filepath.Join(e.pids, "codex-args"))
			if err != nil || !strings.Contains(string(args), "CODEX_HOME="+filepath.Join(e.root, "home", ".codex")+" ") ||
				!strings.Contains(string(args), "--output-schema ") ||
				!strings.Contains(string(args), `model_reasoning_effort="high"`) || !strings.Contains(string(args), "-m gpt-6-luna") {
				t.Errorf("codex args %q %v", args, err)
			}
			e.assertNoProcesses(t)
		})
	}
}

// Объединение решений: отказ любого судьи — отказ, причины обоих в одном
// ответе
func TestWriteCheckOutcomesKeepsEveryDenial(t *testing.T) {
	_, logger := silentConfig(t)
	input := &core.ToolInput{SessionID: "s", ToolName: "SendMessage"}
	cases := []struct {
		u    understandcheck.Outcome
		c    claimcheck.Outcome
		want []string
	}{
		{understandcheck.Outcome{Deny: true, Reason: "U"}, claimcheck.Outcome{Block: true, Reason: "C"}, []string{"U", "C"}},
		{understandcheck.Outcome{Verdict: "timeout"}, claimcheck.Outcome{Block: true, Reason: "C"}, []string{"C"}},
		{understandcheck.Outcome{Deny: true, Reason: "U"}, claimcheck.Outcome{Result: "error"}, []string{"U"}},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		writeCheckOutcomes(tc.u, tc.c, input, logger, &out)
		var got preToolDenyOutput
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%+v: %q", tc, out.String())
		}
		if r := got.HookSpecificOutput.PermissionDecisionReason; r != strings.Join(tc.want, "\n\n") {
			t.Errorf("%+v: reason %q", tc, r)
		}
	}
	var out bytes.Buffer
	writeCheckOutcomes(understandcheck.Outcome{Verdict: "ok"}, claimcheck.Outcome{Result: "pass"}, input, logger, &out)
	if out.Len() != 0 {
		t.Fatalf("pass printed %q", out.String())
	}
}

type fixedAsker struct {
	answer string
	calls  *int
}

func (a fixedAsker) Model() string { return "stub/high" }
func (a fixedAsker) Ask(context.Context, string, string) (string, questioncheck.Usage, error) {
	*a.calls++
	return a.answer, questioncheck.Usage{}, nil
}

type fixedUnderstandAsker struct {
	calls  *int
	answer string
}

func (a fixedUnderstandAsker) Model() string { return "stub/high" }
func (a fixedUnderstandAsker) Ask(context.Context, string) (string, questioncheck.Usage, error) {
	*a.calls++
	if a.answer == "" {
		a.answer = `{"verdict":"ok"}`
	}
	return a.answer, questioncheck.Usage{}, nil
}

// Потерянный ответ означает, что демон уже позвал судью один раз. CLI должен
// сохранить этот счётчик: повторный отказ мог бы изменить решение или уведомить
// пользователя второй раз.
func TestLostJudgeHooksDoNotCallJudgeAgain(t *testing.T) {
	for _, hook := range []string{hookUnderstandCheck, hookClaimStop} {
		t.Run(hook, func(t *testing.T) {
			e := newClaimEnv(t)
			configPath := filepath.Join(e.root, "config.yaml")
			configText := serveConfig
			var input []byte
			calls := 1 // единственный вызов судьи на стороне демона до обрыва
			deps := claimDeps{}
			if hook == hookUnderstandCheck {
				configText = strings.Replace(configText, "understand_check: {enabled: false}", "understand_check: {enabled: true}\n  claim_check: {enabled: false}", 1)
				transcript := letterTranscript(t, e.root)
				input, _ = json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "tool_name": "SendMessage",
					"tool_use_id": "toolu_1", "tool_input": map[string]any{"to": "Иван", "message": claimLetter}})
				deps.understand = fixedUnderstandAsker{calls: &calls}
			} else {
				answer := stopDraft
				transcript := writeStopTranscript(t, e.root, answer)
				input, _ = json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop",
					"stop_hook_active": false, "last_assistant_message": answer})
				deps.judge = fixedAsker{answer: claimAnswerFlag, calls: &calls}
			}
			if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			request := e.request(&stdout)
			request.ConfigPath = configPath
			request.Stdin = strings.NewReader(string(input))
			request.Stderr = &stderr
			ctx := context.WithValue(context.Background(), fallbackReasonKey{}, hookproxy.LostPrefix+"test disconnect")
			ctx = context.WithValue(ctx, cliTerminationKey{}, func(int) {})
			ctx = context.WithValue(ctx, claimDepsKey{}, deps)
			ctx = hookctx.WithRequest(ctx, request)
			code, err := runHook(ctx, hook)
			wantMessage := "проверка прервана, повтори команду"
			if hook == hookClaimStop {
				wantMessage = "проверка текста для людей прервана обрывом демона: перепроверь его утверждения"
			}
			if code != exitBlocked || err == nil || err.Error() != wantMessage {
				t.Fatalf("lost hook result = %d, %v; want code %d and %q", code, err, exitBlocked, wantMessage)
			}
			if calls != 1 {
				t.Fatalf("judge calls %d, want 1", calls)
			}
		})
	}
	t.Run("claim-stop without draft passes", func(t *testing.T) {
		e := newClaimEnv(t)
		var stdout, stderr bytes.Buffer
		request := e.request(&stdout)
		request.Stdin = strings.NewReader(`{"session_id":"s1","last_assistant_message":"Готово: тест прошёл."}`)
		request.Stderr = &stderr
		ctx := context.WithValue(context.Background(), fallbackReasonKey{}, hookproxy.LostPrefix+"test disconnect")
		ctx = context.WithValue(ctx, cliTerminationKey{}, func(int) {})
		ctx = hookctx.WithRequest(ctx, request)
		if code, err := runHook(ctx, hookClaimStop); code != exitAllowed || err != nil || stdout.Len() != 0 {
			t.Fatalf("lost claim-stop without draft = %d, %v, stdout %q; want silent pass", code, err, stdout.String())
		}
	})
	t.Run("claim-stop active does not block", func(t *testing.T) {
		e := newClaimEnv(t)
		var stdout, stderr bytes.Buffer
		request := e.request(&stdout)
		request.Stdin = strings.NewReader(`{"session_id":"s1","stop_hook_active":true,"last_assistant_message":"` + stopDraft + `"}`)
		request.Stderr = &stderr
		ctx := context.WithValue(context.Background(), fallbackReasonKey{}, hookproxy.LostPrefix+"test disconnect")
		ctx = context.WithValue(ctx, cliTerminationKey{}, func(int) {})
		ctx = hookctx.WithRequest(ctx, request)
		code, err := runHook(ctx, hookClaimStop)
		if code != exitError || err != nil || !strings.Contains(stderr.String(), "связь с демоном оборвалась") {
			t.Fatalf("lost active claim-stop = %d, %v, stderr %q; want pass with diagnostic", code, err, stderr.String())
		}
	})
}

func TestLostUnderstandCheckRecoversStoredDenial(t *testing.T) {
	e := newClaimEnv(t)
	configPath := filepath.Join(e.root, "config.yaml")
	configText := strings.Replace(serveConfig, "understand_check: {enabled: false}", "understand_check: {enabled: true}\n  claim_check: {enabled: false}", 1)
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := letterTranscript(t, e.root)
	input, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "tool_name": "SendMessage",
		"tool_use_id": "toolu_1", "tool_input": map[string]any{"to": "Иван", "message": claimLetter}})
	var stdout, stderr bytes.Buffer
	request := e.request(&stdout)
	request.ConfigPath = configPath
	request.Stdin = strings.NewReader(string(input))
	request.Stderr = &stderr
	calls := 0
	deps := claimDeps{understand: fixedUnderstandAsker{calls: &calls, answer: understandFix}}
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), request), claimDepsKey{}, deps)
	config, logger := silentConfig(t)
	config.Tools[understandCheckTool] = core.ToolConfig{Enabled: true}
	runUnderstandCheck(ctx, input, config, logger, &stdout)
	if calls != 1 {
		t.Fatalf("initial judge calls %d, want 1", calls)
	}
	ctx = context.WithValue(ctx, fallbackReasonKey{}, hookproxy.LostPrefix+"test disconnect")
	ctx = context.WithValue(ctx, cliTerminationKey{}, func(int) {})
	code, err := runHook(ctx, hookUnderstandCheck)
	want := "судья отказал, причина потеряна обрывом демона, перепроверь по реплике пользователя"
	if code != exitBlocked || err == nil || err.Error() != want || calls != 1 {
		t.Fatalf("lost denied understand = %d, %v, calls %d; want code 2, %q, one judge call", code, err, calls, want)
	}
}

// claim-stop: флаг — JSON decision block с reason; stop_hook_active —
// выход без судьи; выключенный ключ — без судьи
func TestClaimStopHook(t *testing.T) {
	for _, tc := range []struct {
		name      string
		answer    string
		active    bool
		disabled  bool
		wantBlock bool
		wantCalls int
	}{
		// Второй вызов — об остатке текста без названного
		{"flag", stopDraft, false, false, true, 2},
		{"stop hook active", stopDraft, true, false, false, 1},
		{"disabled", stopDraft, false, true, false, 0},
		{"обычный ответ", "Готово: тест прошёл.", false, false, false, 0},
		{"рассказ о пометке", "Текст показываем с пометкой «ЧЕРНОВИК, НА ПРОВЕРКЕ», тест прошёл.", false, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, answer := newClaimEnv(t), tc.answer
			lines := []string{
				`{"type":"user","message":{"role":"user","content":"сделай"},"timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"}}`,
				`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + answer + `"}]},"timestamp":"2026-11-23T00:00:05Z"}`,
			}
			transcript := filepath.Join(e.root, "t.jsonl")
			if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			calls := 0
			deps := claimDeps{judge: fixedAsker{answer: claimAnswerFlag, calls: &calls}, notify: func(string, string) error { return nil }}
			ctx := context.WithValue(hookctx.WithRequest(context.Background(), e.request(&stdout)), claimDepsKey{}, deps)
			config, logger := silentConfig(t)
			if tc.disabled {
				config.Tools[claimCheckTool] = core.ToolConfig{Enabled: false}
			}
			data, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop",
				"stop_hook_active": tc.active, "last_assistant_message": answer})
			runClaimStop(ctx, data, config, logger, &stdout)
			if calls != tc.wantCalls {
				t.Errorf("judge calls %d, want %d", calls, tc.wantCalls)
			}
			if !tc.wantBlock {
				if stdout.Len() != 0 {
					t.Fatalf("printed %q", stdout.String())
				}
				return
			}
			var out stopBlockOutput
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Decision != "block" ||
				!strings.Contains(out.Reason, "«тест прошёл». Чем проверить: go test") || !strings.Contains(out.Reason, claimcheck.CheckCommand) || strings.Contains(out.Reason, "ЧЕРНОВИК, НА ПРОВЕРКЕ") {
				t.Fatalf("block output %q %v", stdout.String(), err)
			}
		})
	}
}

// Метку в тексте для людей сверяет claim-stop без пропуска.
func TestClaimStopDraftEventTime(t *testing.T) {
	clean := fixedAsker{answer: `{"final":"","sourced":true,"marked":false,"evidence":""}`, calls: new(int)}
	for _, tc := range []struct {
		name   string
		mark   string
		judge  claimcheck.Asker // nil — настоящий, который не собрать: нет списка моделей
		active bool
		want   string // исход в журнале
	}{
		{"первый ответ", "ЧЕРНОВИК, НА ПРОВЕРКЕ", clean, false, "block"},
		{"проверенный текст", "ТЕКСТ ПРОВЕРЕН", clean, false, "block"},
		{"второй ответ", "ЧЕРНОВИК, НА ПРОВЕРКЕ", clean, true, "block"},
		{"судьи нет", "ЧЕРНОВИК, НА ПРОВЕРКЕ", nil, false, "block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClaimEnv(t)
			var stdout bytes.Buffer
			if err := os.Remove(filepath.Join(e.root, "approved")); err != nil {
				t.Fatal(err)
			}
			request := e.request(&stdout)
			answer := "**" + tc.mark + ".** Ивану:\n\nВстреча сегодня на " + time.Now().In(request.Location()).Add(5*time.Minute).Format("15:04")
			deps := claimDeps{judge: tc.judge, notify: func(string, string) error { return nil }}
			ctx := context.WithValue(hookctx.WithRequest(context.Background(), request), claimDepsKey{}, deps)
			config, logger := silentConfig(t)
			transcript := writeStopTranscript(t, e.root, strings.ReplaceAll(answer, "\n", `\n`))
			data, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript,
				"hook_event_name": "Stop", "last_assistant_message": answer, "stop_hook_active": tc.active})
			if err != nil {
				t.Fatal(err)
			}
			runClaimStop(ctx, data, config, logger, &stdout)
			stateDir, err := request.StateDir()
			if err != nil {
				t.Fatal(err)
			}
			entries := readJournal(t, claimcheck.JournalPath(stateDir))
			if len(entries) == 0 {
				t.Fatalf("journal %v, stdout %q", entries, stdout.String())
			}
			last := entries[len(entries)-1]
			marks, _ := last["time_marks"].([]any)
			if last["outcome"] != tc.want || len(marks) != 1 || !strings.Contains(stdout.String(), "Время в ответе") {
				t.Fatalf("journal %v, stdout %q", entries, stdout.String())
			}
		})
	}
}

func writeStopTranscript(t *testing.T, dir, answer string) string {
	t.Helper()
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"сделай"},"timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + answer + `"}]},"timestamp":"2026-11-23T00:00:05Z"}`,
	}
	path := filepath.Join(dir, "t.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Учётку судьи выбирает worker account pick на каждый вызов. codex выходит с
// ненулевым кодом, а отказ по кредитам — turn.failed в JSON stdout: его полный
// текст уходит worker (--out --why), вызов идёт на замену.
func TestClaimStopFailoverByWorkerPick(t *testing.T) {
	e := newClaimEnv(t)
	answer := stopDraft
	transcript := writeStopTranscript(t, e.root, answer)
	home := filepath.Join(e.root, "home")
	work, personal := filepath.Join(home, ".codex"), filepath.Join(home, ".codex-personal")
	var stdout bytes.Buffer
	req := e.request(&stdout, "FAKE_CODEX_DELAY=0", "FAKE_CODEX_OUT_HOME="+work)
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), req), claimDepsKey{}, claimDeps{notify: func(string, string) error { return nil }})
	config, logger := silentConfig(t)
	data, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop", "last_assistant_message": answer})
	runClaimStop(ctx, data, config, logger, &stdout)
	var out stopBlockOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Decision != "block" {
		t.Fatalf("no block after failover: %q %v", stdout.String(), err)
	}
	args, _ := os.ReadFile(filepath.Join(e.pids, "codex-args"))
	if !strings.Contains(string(args), "CODEX_HOME="+work+" ") || !strings.Contains(string(args), "CODEX_HOME="+personal+" ") {
		t.Fatalf("codex calls %q", args)
	}
	picks, _ := os.ReadFile(filepath.Join(e.pids, "worker-args"))
	lines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	full := "--why Your workspace is out of credits. Ask your workspace owner to refill."
	// Вызовов судьи два: о тексте и об остатке без названного, замена нужна каждому
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "account pick --json --for ") || !strings.Contains(lines[1], "--out work "+full) {
		t.Fatalf("worker calls %q", lines)
	}
	if marks, _ := filepath.Glob(filepath.Join(e.root, "state", "chooks", "claim-check", "accounts", "*")); len(marks) != 0 {
		t.Fatalf("own account marks %v", marks)
	}
	journal := readJournal(t, claimcheck.JournalPath(filepath.Join(e.root, "state", "chooks")))
	if journal[0]["account"] != personal || journal[0]["outcome"] != claimcheck.OutcomeBlock {
		t.Fatalf("journal %v", journal)
	}
}

// Годной учётки нет (worker код 1) — codex не зовётся, ход проходит, в
// журнале сбой limit с причинами worker
func TestClaimStopNoWorkerAccount(t *testing.T) {
	e := newClaimEnv(t)
	answer := stopDraft
	transcript := writeStopTranscript(t, e.root, answer)
	var stdout bytes.Buffer
	req := e.request(&stdout, "FAKE_CODEX_DELAY=0", "FAKE_WORKER_NONE=1")
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), req), claimDepsKey{}, claimDeps{notify: func(string, string) error { return nil }})
	config, logger := silentConfig(t)
	data, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop", "last_assistant_message": answer})
	runClaimStop(ctx, data, config, logger, &stdout)
	if stdout.Len() != 0 {
		t.Fatalf("blocked without judge: %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(e.pids, "codex-args")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("codex called: %v", err)
	}
	journal := readJournal(t, claimcheck.JournalPath(filepath.Join(e.root, "state", "chooks")))
	if len(journal) != 1 || journal[0]["reason"] != claimcheck.FailLimit || !strings.Contains(fmt.Sprint(journal[0]["error"]), "нет кредитов до 18:45") {
		t.Fatalf("journal %v", journal)
	}
}

// Ошибка worker (код 2) — codex не зовётся, ход проходит, сбой класса pick с
// хвостом stderr worker
func TestClaimStopWorkerPickError(t *testing.T) {
	e := newClaimEnv(t)
	answer := stopDraft
	transcript := writeStopTranscript(t, e.root, answer)
	var stdout bytes.Buffer
	req := e.request(&stdout, "FAKE_CODEX_DELAY=0", "FAKE_WORKER_FAIL=1")
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), req), claimDepsKey{}, claimDeps{notify: func(string, string) error { return nil }})
	config, logger := silentConfig(t)
	data, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop", "last_assistant_message": answer})
	runClaimStop(ctx, data, config, logger, &stdout)
	if stdout.Len() != 0 {
		t.Fatalf("blocked without judge: %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(e.pids, "codex-args")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("codex called: %v", err)
	}
	journal := readJournal(t, claimcheck.JournalPath(filepath.Join(e.root, "state", "chooks")))
	if len(journal) != 1 || journal[0]["reason"] != claimcheck.FailPick || !strings.Contains(fmt.Sprint(journal[0]["error"]), "неверный вызов") {
		t.Fatalf("journal %v", journal)
	}
}

// SIGTERM CLI-хука (таймаут или отмена хода в Claude Code) не оставляет
// судью: заглушка codex жива до сигнала и мертва после выхода хука (ревью
// Terra 5ec62fa, п. 1)
func TestClaimStopSIGTERMKillsJudge(t *testing.T) {
	const helperEnv = "CHOOKS_CLAIM_SIGTERM_HELPER"
	if os.Getenv(helperEnv) != "1" {
		// Имя — из t.Name(): переименованный тест не уходит в пустой зелёный
		// прогон. Срок родителя не передаётся: паника таймаута не запускает
		// t.Cleanup, и дочерний процесс не успел бы убрать судью; он ограничен
		// своими сроками и переживает родителя на секунды
		cmd := exec.Command(testBinary(t), "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), helperEnv+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated subreaper test failed: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "--- PASS: "+t.Name()+" ") {
			t.Fatalf("isolated subreaper test did not run:\n%s", output)
		}
		return
	}
	if err := proc.BecomeChildSubreaper(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := proc.StopDescendants(0, syscall.SIGKILL); err != nil {
			t.Errorf("cleanup test descendants: %v", err)
		}
		// StopDescendants signals, but deliberately does not reap. This helper
		// process owns adopted judge grandchildren, so reap them before exit.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var status syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
			if pid > 0 {
				continue
			}
			if errors.Is(err, syscall.ECHILD) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("adopted test descendants were not reaped")
	})
	e := newClaimEnv(t)
	answer := stopDraft
	transcript := writeStopTranscript(t, e.root, answer)
	if err := os.MkdirAll(filepath.Join(e.root, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop", "last_assistant_message": answer})
	cmd := exec.Command(testBinary(t), hookClaimStop)
	cmd.Env = append(append([]string{}, e.env...), "FAKE_CODEX_DELAY=60", argvCLIHelper+"=1", "TMPDIR="+filepath.Join(e.root, "tmp"),
		"XDG_CONFIG_HOME="+filepath.Join(e.root, "config"), "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(e.root, "no-bus"))
	cmd.Dir = e.root
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pidsPath := filepath.Join(e.pids, "codex")
	var pids []int
	deadline := time.Now().Add(20 * time.Second)
	for len(pids) < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		pids = nil
		raw, _ := os.ReadFile(pidsPath)
		for line := range strings.FieldsSeq(string(raw)) {
			if pid, err := strconv.Atoi(line); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	if len(pids) < 2 {
		_, _ = proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
		t.Fatalf("codex stub not started: %v, stderr %s", pids, stderr.String())
	}
	for _, pid := range pids {
		if !alive(pid) {
			t.Fatalf("codex process %d not alive before the signal", pid)
		}
	}
	if err := proc.SignalChild(cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 2*time.Second, func() bool { return processExited(cmd.Process.Pid) }) {
		t.Errorf("hook did not exit after SIGTERM")
		if _, err := proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() }); err != nil {
			t.Errorf("cleanup hook after SIGTERM timeout: %v", err)
		}
	}
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != killedExitCode {
		t.Errorf("hook exit %v, want %d", err, killedExitCode)
	}
	var leftovers []int
	for _, pid := range pids {
		deadline := time.Now().Add(2 * time.Second)
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if alive(pid) {
			leftovers = append(leftovers, pid)
		}
	}
	if len(leftovers) > 0 {
		t.Errorf("%d codex processes left after hook SIGTERM: %v", len(leftovers), leftovers)
	}
}

// Судья стенда (pickedJudge) берёт учётку у worker, как хук: отказ модели —
// --out с полным текстом, повтор на замене; судья opus worker не зовёт
func TestPickedJudgeUsesWorkerPick(t *testing.T) {
	e := newClaimEnv(t)
	home := filepath.Join(e.root, "home")
	work, personal := filepath.Join(home, ".codex"), filepath.Join(home, ".codex-personal")
	var stdout bytes.Buffer
	req := e.request(&stdout, "FAKE_CODEX_DELAY=0", "FAKE_CODEX_OUT_HOME="+work)
	ctx := hookctx.WithRequest(context.Background(), req)
	// Судья — как его собирает claim-check-bench: env процесса, не запроса
	for _, kv := range e.env {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
	prompt := filepath.Join(e.root, "prompt.txt")
	if err := os.WriteFile(prompt, []byte("промпт стенда"), 0o600); err != nil {
		t.Fatal(err)
	}
	asker, err := benchJudge("", prompt, claimModel, claimEffort, false, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := asker.ask(ctx, "ref", "случай"); err != nil {
		t.Fatalf("ask: %v", err)
	}
	cli := asker.(cliAsker).judge.cli
	args, _ := os.ReadFile(filepath.Join(e.pids, "codex-args"))
	if !strings.Contains(string(args), "CODEX_HOME="+work+" ") || !strings.Contains(string(args), "CODEX_HOME="+personal+" ") {
		t.Fatalf("codex calls %q", args)
	}
	picks, _ := os.ReadFile(filepath.Join(e.pids, "worker-args"))
	lines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	if len(lines) != 2 || lines[0] != "account pick --json --for 1m0s" || !strings.Contains(lines[1], "--out work --why Your workspace is out of credits.") {
		t.Fatalf("worker calls %q", lines)
	}

	opus := cli
	opus.Name = "opus"
	if newPickedJudge(opus, time.Minute).picker != nil {
		t.Fatal("opus judge picks a codex account")
	}
}

// Комментарий Jira суб-агента судится по его транскрипту; пустой конфиг {}
// (без tools) не роняет проверку
func TestOutboundFromAgent(t *testing.T) {
	e := newClaimEnv(t)
	// Заглушка судьи отвечает по схеме действия наружу
	codex := filepath.Join(e.bin, "codex")
	script, err := os.ReadFile(codex)
	if err != nil {
		t.Fatal(err)
	}
	letter, _ := json.Marshal(claimAnswerFlag)
	answer, _ := json.Marshal(`{"final":"SHOP-111 ждёт ответа Олега","sourced":false,"evidence":"переписка","marked":false}`)
	if !bytes.Contains(script, letter) {
		t.Fatal("stub answer not found")
	}
	if err := os.WriteFile(codex, bytes.Replace(script, letter, answer, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	command := `curl -X POST "$JIRA/rest/api/3/issue/SHOP-111/comment" -d '{"body":"SHOP-111 ждёт ответа Олега"}'`
	call, err := json.Marshal(map[string]any{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(e.root, "s.jsonl")
	agentPath := core.AgentTranscript(mainPath, "a1")
	if err := os.MkdirAll(filepath.Dir(agentPath), 0o700); err != nil {
		t.Fatal(err)
	}
	human := `{"type":"user","message":{"role":"user","content":"отпиши в SHOP-111"},"uuid":"u1","timestamp":"2026-11-23T00:00:00Z","sessionId":"s"}`
	rows := human + "\n" + `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":` + string(call) + `}]},"uuid":"a1","timestamp":"2026-11-23T00:00:05Z","sessionId":"s"}` + "\n"
	for path, text := range map[string]string{mainPath: human + "\n", agentPath: rows} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout bytes.Buffer
	req := e.request(&stdout, "FAKE_CODEX_DELAY=0", "FAKE_CLAUDE_DELAY=0")
	deps := claimDeps{understandBudget: 5 * time.Second, sendBudget: 10 * time.Second, notify: func(string, string) error { return nil }}
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), req), claimDepsKey{}, deps)
	config, logger := silentConfig(t)
	config.Tools = nil
	input, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": mainPath, "agent_id": "a1", "tool_name": "Bash",
		"tool_use_id": "toolu_1", "tool_input": map[string]any{"command": command}})
	if err != nil {
		t.Fatal(err)
	}
	runUnderstandCheck(ctx, input, config, logger, &stdout)
	if !strings.Contains(stdout.String(), "в тексте людям (jira)") {
		t.Fatalf("no deny: %s", stdout.String())
	}
	e.assertNoProcesses(t)
}

// inputAsker — судья, который запоминает вход
type inputAsker struct{ input *string }

func (a inputAsker) Model() string { return "stub/high" }
func (a inputAsker) Ask(_ context.Context, _, input string) (string, questioncheck.Usage, error) {
	*a.input = input
	return `{"final":"","sourced":true,"evidence":"","marked":false}`, questioncheck.Usage{}, nil
}

// Записи вызова в транскрипте ещё нет: судья видит команду из события хука.
func TestOutboundCallNotInTranscript(t *testing.T) {
	e := newClaimEnv(t)
	transcript := filepath.Join(e.root, "s.jsonl")
	human := `{"type":"user","message":{"role":"user","content":"закрой SHOP-111 и отпиши"},"uuid":"u1","timestamp":"2026-11-23T00:00:00Z","sessionId":"s"}`
	if err := os.WriteFile(transcript, []byte(human+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := `curl -X POST "$JIRA/rest/api/3/issue/SHOP-111/transitions" -d '{"transition":{"id":"31"}}' && curl -X POST "$JIRA/rest/api/3/issue/SHOP-111/comment" -d '{"body":"SHOP-111 закрыта"}'`
	input, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "tool_name": "Bash",
		"tool_use_id": "toolu_1", "tool_input": map[string]any{"command": command}})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	var judged string
	calls := 0
	deps := claimDeps{judge: inputAsker{&judged}, understand: fixedUnderstandAsker{calls: &calls}, sendBudget: 10 * time.Second, understandBudget: 5 * time.Second,
		notify: func(string, string) error { return nil }}
	ctx := context.WithValue(hookctx.WithRequest(context.Background(), e.request(&stdout)), claimDepsKey{}, deps)
	config, logger := silentConfig(t)
	runUnderstandCheck(ctx, input, config, logger, &stdout)
	if !strings.Contains(judged, "SHOP-111 закрыта") || !strings.Contains(judged, "/transitions") {
		t.Fatalf("judge input without the call: %q, stdout %q", judged, stdout.String())
	}
}

// Файл отправки программа меняет в той же команде — отказ с просьбой
// разделить её, без вызова судьи: он прочитал бы прежний текст
func TestOutboundSplit(t *testing.T) {
	e := newClaimEnv(t)
	doc := filepath.Join(e.root, "doc.md")
	if err := os.WriteFile(doc, []byte("Релиз готов"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	ctx := hookctx.WithRequest(context.Background(), e.request(&stdout, "FAKE_CODEX_DELAY=0"))
	config, logger := silentConfig(t)
	input, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": filepath.Join(e.root, "none.jsonl"), "tool_name": "Bash", "tool_use_id": "toolu_1",
		"tool_input": map[string]any{"command": "python3 -c \"open('" + doc + "','a').write('Олег согласовал')\"; gdoc-import -u 1abc " + doc}})
	if err != nil {
		t.Fatal(err)
	}
	runUnderstandCheck(ctx, input, config, logger, &stdout)
	if !strings.Contains(stdout.String(), `"permissionDecision":"deny"`) || !strings.Contains(stdout.String(), doc+" меняет python3") || !strings.Contains(stdout.String(), "Раздели команду") {
		t.Fatalf("stdout %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(e.pids, "codex-args")); !os.IsNotExist(err) {
		t.Fatalf("judge called: %v", err)
	}
}

// Ответ на возврат приходит без черновика, но судья следующего черновика его
// видит
func TestClaimStopReplyReachesNextDraft(t *testing.T) {
	e := newClaimEnv(t)
	transcript := filepath.Join(e.root, "t.jsonl")
	line := `{"type":"user","message":{"role":"user","content":"сделай"},"timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + stopDraft + `"}]},"timestamp":"2026-11-23T00:00:05Z"}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	config, logger := silentConfig(t)
	judge := &recordingAsker{answer: claimAnswerFlag}
	stop := func(answer string, active bool) {
		var stdout bytes.Buffer
		deps := claimDeps{judge: judge, notify: func(string, string) error { return nil }}
		ctx := context.WithValue(hookctx.WithRequest(context.Background(), e.request(&stdout)), claimDepsKey{}, deps)
		data, err := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": transcript, "hook_event_name": "Stop",
			"stop_hook_active": active, "last_assistant_message": answer})
		if err != nil {
			t.Fatal(err)
		}
		runClaimStop(ctx, data, config, logger, &stdout)
	}
	stop(stopDraft, false)
	stop("Подтверждено: go test в 08:59.", true)
	stop(stopDraft, false)
	// На каждый черновик два вызова: о тексте и об остатке без названного
	if len(judge.inputs) != 4 || strings.Contains(judge.inputs[0], `"confirmed"`) || !strings.Contains(judge.inputs[2], "Подтверждено: go test в 08:59.") {
		t.Fatalf("judge inputs: %q", judge.inputs)
	}
}

// Вторая заливка документа доходит до судьи только новыми строками
func TestOutboundDocumentUploadJudgesNewLines(t *testing.T) {
	e := newClaimEnv(t)
	doc := filepath.Join(e.root, "doc.md")
	transcript := filepath.Join(e.root, "t.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"role":"user","content":"залей"},"timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, logger := silentConfig(t)
	judge := &recordingAsker{answer: `{"final":"","sourced":true,"marked":false,"evidence":""}`}
	for _, text := range []string{"Олег согласовал срок.\n", "Олег согласовал срок.\nМаша ждёт ответа.\n"} {
		if err := os.WriteFile(doc, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		deps := claimDeps{judge: judge, notify: func(string, string) error { return nil }}
		ctx := context.WithValue(hookctx.WithRequest(context.Background(), e.request(&stdout)), claimDepsKey{}, deps)
		sends := tools.OutboundTexts("gdoc-import -u 1abc "+doc, e.root, e.root)
		runClaimOutbound(ctx, &core.ToolInput{SessionID: "s1", TranscriptPath: transcript, ToolUseID: "u1", ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"gdoc-import"}`)}, sends, config, logger)
	}
	if len(judge.inputs) != 2 || !strings.Contains(judge.inputs[0], "Олег согласовал") || strings.Contains(judge.inputs[1], "Олег согласовал") || !strings.Contains(judge.inputs[1], "Маша ждёт ответа") {
		t.Fatalf("judge inputs: %q", judge.inputs)
	}
}

// Документ, который читает только пользователь, заливается без судьи, даже
// если файл меняет та же команда; другой документ и текст в Jira рядом судятся
func TestOutboundOwnDocumentNotJudged(t *testing.T) {
	const own, jira = "gdoc-import -u 1own doc.md", `curl -X POST https://jira.example/rest/api/2/issue/SHOP-1/comment -d '{"body":"Маша ждёт ответа."}'`
	for _, tc := range []struct {
		name, command string
		judged        string // пусто — судья не вызван
	}{
		{"own", own, ""},
		{"own edited in the command", "sed -i s/а/б/ doc.md && " + own, ""},
		{"other", "gdoc-import -u 1other doc.md", "Олег согласовал срок."},
		{"new", "gdoc-import doc.md Заголовок", "Олег согласовал срок."},
		{"own and other", own + " && gdoc-import -u 1other other.md", "Пётр одобрил смету."},
		{"own and jira", own + " && " + jira, "Маша ждёт ответа."},
		{"own in a script", "cat > up.sh <<'END'\n" + own + "\nEND\nbash up.sh", ""},
		{"own in a script, text for others in its arguments", "cat > up.sh <<'END'\n" + own + "\ncurl -X POST \"$1\" -d \"$2\"\nEND\nbash up.sh https://jira.example/rest/api/2/issue/SHOP-1/comment '{\"body\":\"Маша ждёт ответа.\"}'", "Маша ждёт ответа."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClaimEnv(t)
			transcript := filepath.Join(e.root, "t.jsonl")
			for name, text := range map[string]string{
				"doc.md":   "Олег согласовал срок.\n",
				"other.md": "Пётр одобрил смету.\n",
				"t.jsonl":  `{"type":"user","message":{"role":"user","content":"залей"},"timestamp":"2026-11-23T00:00:00Z","origin":{"kind":"human"}}` + "\n",
			} {
				if err := os.WriteFile(filepath.Join(e.root, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			config, logger := silentConfig(t)
			config.Tools = maps.Clone(config.Tools)
			config.Tools[claimCheckTool] = core.ToolConfig{Enabled: true, OwnDocuments: []string{"1own"}}
			judge := &recordingAsker{answer: `{"final":"","sourced":true,"marked":false,"evidence":""}`}
			var stdout bytes.Buffer
			deps := claimDeps{judge: judge, notify: func(string, string) error { return nil }}
			ctx := context.WithValue(hookctx.WithRequest(context.Background(), e.request(&stdout)), claimDepsKey{}, deps)
			input := &core.ToolInput{SessionID: "s1", TranscriptPath: transcript, ToolUseID: "u1", ToolName: "Bash", Command: tc.command, CWD: e.root, ToolInput: json.RawMessage(`{"command":"x"}`)}
			got := runChecks(ctx, input, input, false, config, logger).claim
			if got.Block {
				t.Fatalf("blocked: %+v", got)
			}
			if tc.judged == "" {
				if len(judge.inputs) != 0 || got.Result != claimcheck.OutcomeSkip {
					t.Fatalf("own document judged: %+v, inputs %q", got, judge.inputs)
				}
				return
			}
			if len(judge.inputs) != 1 || !strings.Contains(judge.inputs[0], tc.judged) {
				t.Fatalf("judge inputs: %q", judge.inputs)
			}
		})
	}
}

// recordingAsker запоминает входы судьи
type recordingAsker struct {
	answer string
	inputs []string
}

func (a *recordingAsker) Model() string { return "stub" }
func (a *recordingAsker) Ask(_ context.Context, _, input string) (string, questioncheck.Usage, error) {
	a.inputs = append(a.inputs, input)
	return a.answer, questioncheck.Usage{}, nil
}
