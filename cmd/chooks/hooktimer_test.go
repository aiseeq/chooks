package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/skillreload"
)

// captureLogger запоминает предупреждения и сообщения INFO
type captureLogger struct {
	mu    sync.Mutex
	warns []string
	infos []string
}

func (l *captureLogger) Debug(string, ...any) {}
func (l *captureLogger) Info(msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.infos = append(l.infos, msg)
}
func (l *captureLogger) Error(string, ...any) {}
func (l *captureLogger) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, msg+" "+fmt.Sprintln(args...))
}
func (l *captureLogger) With(...any) core.Logger { return l }

// fakeClock — часы, которые двигает тест
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestTimer(t *testing.T, hook, settings string) (*hookTimer, *fakeClock, *captureLogger) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Date(2026, 11, 2, 18, 45, 23, 0, time.UTC)}
	logger := &captureLogger{}
	timer := &hookTimer{
		hook:         hook,
		start:        clock.now,
		mark:         clock.now,
		current:      "input",
		now:          clock.Now,
		settingsPath: func() (string, error) { return path, nil },
	}
	timer.setLogger(logger)
	return timer, clock, logger
}

const upsSettings = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"$HOME/bin/chooks user-prompt-submit","timeout":3}]}],
"Stop":[{"hooks":[{"command":"$HOME/bin/chooks question-check","timeout":60}]}]}}`

func TestHookTimer_SlowOverHalfTimeout(t *testing.T) {
	timer, clock, logger := newTestTimer(t, "user-prompt-submit", upsSettings)
	clock.advance(10 * time.Millisecond)
	timer.stage("state")
	clock.advance(1600 * time.Millisecond)
	timer.stage("skills")
	timer.setSubstage("notices")
	clock.advance(20 * time.Millisecond)
	timer.finish("ok")

	if len(logger.warns) != 1 {
		t.Fatalf("ожидалась одна строка о медленном хуке, получено %q", logger.warns)
	}
	line := logger.warns[0]
	for _, want := range []string{"over half of timeout", "elapsed_ms 1630", "timeout_ms 3000", "input=10,state=1600,skills=20", "substage notices"} {
		if !strings.Contains(line, want) {
			t.Errorf("в строке нет %q: %s", want, line)
		}
	}
}

// Завершённый медленный запуск сбрасывает подстадию до строки о медленном
// хуке: без длительностей подстадий не видно, где ушло время (тикет
// hook-skills-stage-slow-1205)
func TestHookTimer_SlowNamesSubstageDurations(t *testing.T) {
	timer, clock, logger := newTestTimer(t, "user-prompt-submit", upsSettings)
	timer.stage("skills")
	timer.setSubstage("lock")
	clock.advance(5 * time.Millisecond)
	timer.setSubstage("scan")
	clock.advance(1200 * time.Millisecond)
	timer.setSubstage("save")
	clock.advance(400 * time.Millisecond)
	timer.setSubstage("")
	clock.advance(time.Millisecond)
	timer.finish("ok")

	if len(logger.warns) != 1 {
		t.Fatalf("ожидалась одна строка о медленном хуке, получено %q", logger.warns)
	}
	if want := "substages lock=5,scan=1200,save=400"; !strings.Contains(logger.warns[0], want) {
		t.Errorf("в строке нет %q: %s", want, logger.warns[0])
	}
}

// Брошенная подстадия видна в списке как идущая
func TestHookTimer_SlowNamesRunningSubstage(t *testing.T) {
	timer, clock, logger := newTestTimer(t, "user-prompt-submit", upsSettings)
	timer.stage("skills")
	timer.setSubstage("lock")
	clock.advance(5 * time.Millisecond)
	timer.setSubstage("save")
	clock.advance(2400 * time.Millisecond)
	timer.finish("ok")

	if len(logger.warns) != 1 {
		t.Fatalf("ожидалась одна строка о медленном хуке, получено %q", logger.warns)
	}
	for _, want := range []string{"substages lock=5,save(running)=2400", "substage save"} {
		if !strings.Contains(logger.warns[0], want) {
			t.Errorf("в строке нет %q: %s", want, logger.warns[0])
		}
	}
}

func TestHookTimer_QuietWhenFast(t *testing.T) {
	// Ниже порога settings.json не читается вовсе
	timer, clock, logger := newTestTimer(t, "user-prompt-submit", upsSettings)
	timer.settingsPath = func() (string, error) { return "", errors.New("must not be read") }
	clock.advance(1400 * time.Millisecond)
	timer.finish("ok")
	if len(logger.warns) != 0 {
		t.Errorf("быстрый хук не пишет: %q", logger.warns)
	}

	// 2 с при таймауте 60 с — меньше половины
	timer, clock, logger = newTestTimer(t, "question-check", upsSettings)
	clock.advance(2 * time.Second)
	timer.finish("ok")
	if len(logger.warns) != 0 {
		t.Errorf("question-check 2 с из 60 не медленный: %q", logger.warns)
	}
}

func TestHookTimer_TimeoutUnknown(t *testing.T) {
	timer, clock, logger := newTestTimer(t, "post-tool-batch", upsSettings)
	clock.advance(2 * time.Second)
	timer.finish("ok")
	if len(logger.warns) != 1 || !strings.Contains(logger.warns[0], "timeout unknown") {
		t.Errorf("хука нет в settings — строка с ошибкой, получено %q", logger.warns)
	}
}

func TestAwaitSkillCheckAbandonsAtHardDeadlineWithSubstage(t *testing.T) {
	timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
	timer.start = time.Now().Add(-1900 * time.Millisecond)
	timer.now = time.Now
	input := &core.ToolInput{SessionID: "session-1", AgentID: "agent-2"}
	finished := make(chan struct{})
	started := time.Now()
	awaitSkillCheck(context.Background(), timer, logger, eventPostToolBatch, input, func() {
		timer.setSubstage("notices")
		<-finished
	}, newSkillHandoff())
	defer close(finished)
	if time.Since(started) > 700*time.Millisecond {
		t.Fatalf("хук ждал Check после жёсткого срока: %s", time.Since(started))
	}
	if len(logger.warns) != 1 {
		t.Fatalf("ожидался WARN об обрыве, получено %q", logger.warns)
	}
	for _, want := range []string{"skill reload abandoned: hook budget spent", "hook PostToolBatch", "session session-1", "agent agent-2", "substage notices", "thread S "} {
		if !strings.Contains(logger.warns[0], want) {
			t.Errorf("WARN не содержит %q: %s", want, logger.warns[0])
		}
	}
}

// recvWithin ждёт значение канала не дольше 5 с: тесты идут с -timeout 0,
// и сломанная передача итога должна падать, а не висеть
func recvWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("%s за 5 с", what)
	}
	var zero T
	return zero
}

func TestAwaitSkillCheckAbandonsBeforeOffer(t *testing.T) {
	timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
	timer.start = time.Now().Add(-skillHardBudget + 40*time.Millisecond)
	timer.now = func() time.Time { return timer.deadline(optionalBudget).Add(-time.Millisecond) }
	handoff := newSkillHandoff()
	release := make(chan struct{})
	defer close(release)
	result := make(chan bool, 1)
	go func() {
		result <- awaitSkillCheck(context.Background(), timer, logger, eventUserPromptSubmit,
			&core.ToolInput{SessionID: "session-1"}, func() { <-release }, handoff)
	}()
	if recvWithin(t, result, "awaitSkillCheck не вернулся") {
		t.Fatal("awaitSkillCheck returned true before Check offered the result")
	}
	if handoff.offer(skillreload.Result{}) {
		t.Fatal("Check offered a result after the hook abandoned it")
	}
}

// Запись состояния идёт после итога: демон её не ждёт, CLI ждёт до срока и
// всё равно выводит готовый итог
func TestAwaitSkillCheckDoesNotWaitForSave(t *testing.T) {
	daemon := context.WithValue(context.Background(), daemonCallKey{}, &daemonCall{})
	for _, c := range []struct {
		name  string
		ctx   context.Context
		waits bool
	}{{"daemon", daemon, false}, {"cli", context.Background(), true}} {
		t.Run(c.name, func(t *testing.T) {
			timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
			timer.start, timer.now = time.Now().Add(-time.Second), time.Now
			handoff := newSkillHandoff()
			release := make(chan struct{})
			defer close(release)
			started := time.Now()
			ok := awaitSkillCheck(c.ctx, timer, logger, eventUserPromptSubmit, &core.ToolInput{SessionID: "session-1"}, func() {
				handoff.offer(skillreload.Result{NewLoads: 7})
				<-release // запись стоит
			}, handoff)
			waited := time.Since(started)
			if result, err := handoff.taken(); !ok || err != nil || result.NewLoads != 7 {
				t.Fatalf("итог потерян: ok=%v %+v %v", ok, result, err)
			}
			if got := waited > time.Second; got != c.waits {
				t.Fatalf("ждал %s, ждать запись: %v", waited, c.waits)
			}
		})
	}
}

func TestSkillHandoffReturnsWarningsAfterOffer(t *testing.T) {
	handoff := newSkillHandoff()
	early, late := errors.New("early"), errors.New("save failed")
	handoff.offer(skillreload.Result{Warnings: []error{early}})
	got := handoff.finish(skillreload.Result{Warnings: []error{early, late}}, nil)
	if len(got) != 1 || !errors.Is(got[0], late) {
		t.Fatalf("предупреждения после итога = %v", got)
	}
}

func TestPostToolBatchCleanupLaunchRefusedInTestBinary(t *testing.T) {
	timer, _, logger := newTestTimer(t, eventPostToolBatch, upsSettings)
	timer.start = time.Now()
	timer.now = time.Now
	root := t.TempDir()
	stateHome := filepath.Join(root, "state")
	transcript := filepath.Join(root, "transcript.jsonl")
	if err := os.MkdirAll(stateHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	request := hookctx.Context{
		Env: []string{"HOME=" + root, "XDG_STATE_HOME=" + stateHome},
		Cwd: root, Stdout: io.Discard, Stderr: io.Discard,
	}
	input := &core.ToolInput{SessionID: "fresh", TranscriptPath: transcript}
	remindStaleSkills(context.Background(), eventPostToolBatch, input, &core.Config{}, logger,
		timer.deadline(skillHardBudget), timer, request)
	if len(logger.warns) != 1 || !strings.Contains(logger.warns[0], "cleanup launch refused in test binary") {
		t.Fatalf("cleanup refusal warning missing: %q", logger.warns)
	}
}

func TestAwaitSlowSkillCheckerReturnsBeforeHardDeadline(t *testing.T) {
	timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
	timer.start = time.Now().Add(-1950 * time.Millisecond)
	timer.now = time.Now
	root := t.TempDir()
	transcript := filepath.Join(root, "transcript.jsonl")
	if err := os.WriteFile(transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	checker := skillreload.Checker{
		StateDir: root, Deadline: timer.deadline(optionalBudget),
		Substage: func(stage string) {
			timer.setSubstage(stage)
			if stage == "lock" {
				close(entered)
				<-release
			}
		},
	}
	input := &core.ToolInput{SessionID: "session-1", AgentID: "agent-2"}
	started := time.Now()
	checkDone := make(chan struct{})
	awaitSkillCheck(context.Background(), timer, logger, eventUserPromptSubmit, input, func() {
		defer close(checkDone)
		_, _ = checker.Check(skillreload.Event{SessionID: input.SessionID, TranscriptPath: transcript})
	}, newSkillHandoff())
	<-entered
	// Check остаётся в lock callback после жёсткого срока; освобождаем его
	// только после того, как awaitSkillCheck уже вернул управление.
	close(release)
	<-checkDone
	if time.Since(started) > 650*time.Millisecond {
		t.Fatalf("хук ждал медленный Checker: %s", time.Since(started))
	}
	if len(logger.warns) != 1 || !strings.Contains(logger.warns[0], "substage lock") {
		t.Fatalf("WARN не назвал подстадию: %q", logger.warns)
	}
}

func TestAwaitSkillCheckSkipsWhenOptionalBudgetSpent(t *testing.T) {
	timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
	timer.start = time.Now().Add(-2100 * time.Millisecond)
	timer.now = time.Now
	called := false
	awaitSkillCheck(context.Background(), timer, logger, eventUserPromptSubmit, &core.ToolInput{SessionID: "s1"}, func() { called = true }, newSkillHandoff())
	if called {
		t.Fatal("Check запущен после срока optionalBudget")
	}
	if len(logger.warns) != 1 || !strings.Contains(logger.warns[0], "skill reload skipped: hook budget spent") {
		t.Fatalf("нет WARN о пропуске: %q", logger.warns)
	}
}

func TestFinishSkillCheckLogsScanErrorWithExpiredDeadline(t *testing.T) {
	logger := &captureLogger{}
	readErr := errors.New("transcript read failed")
	finishSkillCheck(eventPostToolBatch, &core.ToolInput{SessionID: "s1"}, logger, skillreload.Result{}, errors.Join(readErr, skillreload.ErrNoTime), io.Discard, time.Local)
	if len(logger.warns) != 1 || !strings.Contains(logger.warns[0], readErr.Error()) {
		t.Fatalf("ошибка чтения транскрипта потеряна: %q", logger.warns)
	}
}

func TestHookTimeout_Shortest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	settings := `{"hooks":{"PostToolUse":[{"hooks":[{"command":"chooks webfetch-fallback","timeout":60}]}],
"PostToolUseFailure":[{"hooks":[{"command":"chooks webfetch-fallback","timeout":30}]}],
"Stop":[{"hooks":[{"command":"chooks stop"}]}]}}`
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := hookTimeout(path, "webfetch-fallback")
	if err != nil || got != 30*time.Second {
		t.Errorf("самый короткий из двух: %s, %v", got, err)
	}
	if _, err := hookTimeout(path, "stop"); err == nil {
		t.Error("хук без timeout — ошибка, а не выдуманный срок")
	}
}

func TestParseStartTicks(t *testing.T) {
	fields := make([]string, 50)
	for i := range fields {
		fields[i] = "0"
	}
	fields[19] = "4242" // поле 22 — 20-е после «)»
	stat := "3542860 (chooks ) x) " + strings.Join(fields, " ")
	got, err := parseStartTicks(stat)
	if err != nil || got != 4242 {
		t.Errorf("получено %d, %v", got, err)
	}
	if _, err := parseStartTicks("no command"); err == nil {
		t.Error("строка без имени процесса — ошибка")
	}
}

func TestProcessStart(t *testing.T) {
	start, err := processStart()
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(start); age < 0 || age > time.Hour {
		t.Errorf("старт тестового процесса %s назад", age)
	}
	if got, err := parseUptime("12345.67 99.00\n"); err != nil || got != 12345670*time.Millisecond {
		t.Errorf("uptime: %s, %v", got, err)
	}
	if _, err := parseUptime(""); err == nil {
		t.Error("пустой /proc/uptime — ошибка")
	}
}

// Процесс-помощник для TestHookTimer_SIGTERM: ставит обработчик и ждёт
func TestHookTimerHelper(t *testing.T) {
	if os.Getenv("CHOOKS_HOOKTIMER_HELPER") != "1" {
		t.Skip("помощник для TestHookTimer_SIGTERM")
	}
	timer := newHookTimer("user-prompt-submit")
	timer.setSession("helper-session")
	timer.setDurations(core.LoggerConfig{Output: "file", LogFile: os.Getenv("CHOOKS_HOOKTIMER_LOG")})
	timer.watchTermination(os.Exit)
	timer.stage("skills")
	timer.setSubstage("notices")
	fmt.Println("ready")
	// Родитель держит stdin открытым: выход отсюда — только по SIGTERM
	if _, err := io.ReadAll(os.Stdin); err != nil {
		t.Fatal(err)
	}
	t.Fatal("stdin закрыт без SIGTERM")
}

// Claude Code по таймауту шлёт хуку SIGTERM: хук пишет стадию и выходит 143.
// Таймаут в пустом settings не прочитан — запуск считается убитым по таймауту
func TestHookTimer_SIGTERM(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHookTimerHelper$")
	logDir := t.TempDir()
	cmd.Env = append(os.Environ(), "CHOOKS_HOOKTIMER_HELPER=1", "CHOOKS_HOOKTIMER_LOG="+filepath.Join(logDir, "chooks.log"), "CLAUDE_CONFIG_DIR="+t.TempDir())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	ready := false
	for !ready && scanner.Scan() {
		ready = scanner.Text() == "ready"
	}
	if !ready {
		t.Fatal("помощник не дошёл до ожидания сигнала")
	}
	// SIGTERM — то, что проверяется: хук должен сам выйти по нему. Запас до
	// SIGKILL большой: убитый по запасу помощник даст другой код выхода
	if _, err := proc.StopChild(cmd.Process.Pid, 10*time.Second, func() error { return cmd.Process.Signal(syscall.SIGTERM) }); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != killedExitCode {
		t.Fatalf("ожидался выход %d, получено %v", killedExitCode, err)
	}
	for _, want := range []string{"terminated by SIGTERM, killed", "stage skills", "skills.notices(running)=", "substage notices", "timeout_error"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("в stderr нет %q: %s", want, stderr.String())
		}
	}
	durations, err := os.ReadFile(filepath.Join(logDir, durationsFile))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSpace(string(durations)), "\t")
	if len(fields) != 6 || fields[1] != "user-prompt-submit" || fields[2] != "helper-session" || fields[5] != "killed" {
		t.Errorf("строка длительности убитого хука: %q", durations)
	}
}

// Длительность пишется на каждый запуск, и быстрый тоже: Claude Code
// не пишет в транскрипт тихие запуски не-Stop хуков
func TestHookTimer_RecordsEveryRun(t *testing.T) {
	timer, clock, logger := newTestTimer(t, "post-tool-batch", upsSettings)
	logDir := t.TempDir()
	timer.setDurations(core.LoggerConfig{Output: "file", LogFile: filepath.Join(logDir, "chooks.log")})
	timer.setSession("s1")
	clock.advance(12 * time.Millisecond)
	timer.finish("ok")

	data, err := os.ReadFile(filepath.Join(logDir, durationsFile))
	if err != nil {
		t.Fatal(err)
	}
	want := "2026-11-02T18:45:23.012Z\tpost-tool-batch\ts1\t12\t0\tok\n"
	if string(data) != want {
		t.Errorf("получено %q, ожидалось %q", data, want)
	}
	if len(logger.warns) != 0 {
		t.Errorf("быстрый запуск не пишет в лог: %q", logger.warns)
	}

	// Лог не в файле (stderr) — файла длительностей нет
	quiet, clock, _ := newTestTimer(t, "stop", upsSettings)
	quiet.setDurations(core.LoggerConfig{Output: "stderr"})
	clock.advance(time.Millisecond)
	quiet.finish("ok")
	if quiet.durations != "" {
		t.Errorf("без файла лога длительности некуда писать: %q", quiet.durations)
	}
}

// Хук, вернувший ошибку, помечен error: «ok» значит, что хук отработал
func TestRunHook_ErrorStatus(t *testing.T) {
	logDir := t.TempDir()
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig := "logger:\n  output: \"file\"\n  file: \"" + filepath.Join(logDir, "chooks.log") + "\"\n"
	if err := os.WriteFile(configFile, []byte(writeConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	request, err := hookctx.FromProcess()
	if err != nil {
		t.Fatal(err)
	}
	request.Stdin = stdin
	request.ConfigPath = configFile
	if _, err := runHook(hookctx.WithRequest(t.Context(), request), "no-such-hook"); err == nil {
		t.Fatal("неизвестный хук должен давать ошибку")
	}
	data, err := os.ReadFile(filepath.Join(logDir, durationsFile))
	if err != nil {
		t.Fatal(err)
	}
	if fields := strings.Split(strings.TrimSpace(string(data)), "\t"); len(fields) != 6 || fields[1] != "no-such-hook" || fields[5] != "error" {
		t.Errorf("строка длительности: %q", data)
	}
}

func TestAwaitSkillCheckLogsThreadWaitOfSlowCheck(t *testing.T) {
	timer, _, logger := newTestTimer(t, hookUserPromptSubmit, upsSettings)
	timer.start = time.Now()
	timer.now = time.Now
	input := &core.ToolInput{SessionID: "session-1", AgentID: "agent-2"}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	// Запас 800 мс до закрытия pipe — на опоздание таймера пробы под нагрузкой;
	// 1,2 + 0,8 с ещё до жёсткого срока 2,5 с
	release := time.AfterFunc(skillProbeAfter+800*time.Millisecond, func() { writer.Close() })
	defer release.Stop()
	if !awaitSkillCheck(context.Background(), timer, logger, eventPostToolBatch, input, func() {
		timer.setSubstage("save")
		// Блокирующее чтение из pipe держит поток в ядре, как WriteAt на диске
		_, _ = syscall.Read(int(reader.Fd()), make([]byte, 1))
	}, newSkillHandoff()) {
		t.Fatal("Check закончился до жёсткого срока, а awaitSkillCheck вернул false")
	}
	// Строку пишет таймер в своей горутине: читать под mutex логгера
	logger.mu.Lock()
	warns := append([]string{}, logger.warns...)
	logger.mu.Unlock()
	if len(warns) != 1 {
		t.Fatalf("ожидалась одна строка о долгой проверке, получено %q", warns)
	}
	for _, want := range []string{"skill reload slow: thread wait", "session session-1", "substage save", "thread S "} {
		if !strings.Contains(warns[0], want) {
			t.Errorf("WARN не содержит %q: %s", want, warns[0])
		}
	}
	// pipe_read (anon_pipe_read на новых ядрах) — только у потока, который
	// читает pipe: проба другого потока (главного, по Getpid) его не даст
	if !strings.Contains(warns[0], "pipe_read") {
		t.Errorf("проба смотрит не поток Check: %s", warns[0])
	}
}

func TestThreadProbeEmptyWhenReleased(t *testing.T) {
	probe := &threadProbe{}
	if got := probe.wait(); got != "" {
		t.Fatalf("незакреплённая проба дала %q", got)
	}
	release := probe.pin()
	if got := probe.wait(); !strings.HasPrefix(got, "R ") {
		t.Errorf("закреплённый идущий поток: ожидалось состояние R, получено %q", got)
	}
	release()
	if got := probe.wait(); got != "" {
		t.Fatalf("отпущенная проба дала %q", got)
	}
}

// Одновременно закреплённые пробы стоят на разных потоках ОС: проба,
// взявшая не tid потока (например pid процесса), дала бы одно число
func TestThreadProbeDistinctThreads(t *testing.T) {
	const n = 4
	tids := make(chan int32, n)
	hold := make(chan struct{})
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			probe := &threadProbe{}
			defer probe.pin()()
			tids <- probe.tid.Load()
			<-hold
		})
	}
	seen := map[int32]bool{}
	for range n {
		seen[recvWithin(t, tids, "проба не закрепилась")] = true
	}
	close(hold)
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("%d одновременно закреплённых проб дали %d разных tid: %v", n, len(seen), seen)
	}
}
