package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// slowFloor — меньше этого хук не медленный ни при каком таймауте: самый
// короткий таймаут хука в settings.json — 3 с, половина — 1,5 с. Ниже порога
// settings.json не читается
const slowFloor = 1500 * time.Millisecond

// optionalBudget — сколько от старта процесса хук с таймаутом 3 с даёт
// необязательной работе (напоминанию о скиллах, чтению записи skill-reload в
// night-hint): остаток таймаута — запас
// на вывод и на запуск процесса под нагрузкой
const optionalBudget = 2 * time.Second

// skillHardBudget даёт Check 2 с и ещё 0,5 с на завершение записи,
// начатой до срока Check; остаток до SIGTERM на 3 с нужен для лога и выхода.
const skillHardBudget = 2500 * time.Millisecond

// killedExitCode — код выхода по SIGTERM, как у процесса без обработчика
const killedExitCode = 128 + int(syscall.SIGTERM)

// Исход запуска, оборванного SIGTERM, в файле длительностей
const (
	statusKilled    = "killed"    // по таймауту
	statusCancelled = "cancelled" // отмена хода, до таймаута
)

// Исходы вызова, у которого связь прокси с демоном оборвалась после 'C':
// statusLost — повторная проверка CLI не запускалась; statusLostRetried —
// CLI повторил проверку и дошёл до решения; statusLostRetryFailed — повтор
// CLI сам упал (конфиг, вход, execve), хук отдал «проверка прервана».
const statusLost = "lost"
const statusLostRetried = "lost-retried"
const statusLostRetryFailed = "lost-retry-failed"

// timeoutSlack — насколько раньше своего таймаута SIGTERM считается всё же
// таймаутом: таймер Claude Code стартует раньше процесса, отсчёт которого под
// нагрузкой отстаёт (запуск до 269 мс за окно 03-05.11)
const timeoutSlack = time.Second

// hookTimer отмечает стадии хука. Claude Code пишет длительность в
// транскрипт только у Stop-хуков и у запусков, которые что-то вывели, а
// убитый по таймауту — нигде. Поэтому длительность каждого запуска уходит
// строкой в файл длительностей, а стадии — в лог: при SIGTERM и у запуска
// дольше половины таймаута
type hookTimer struct {
	mu       sync.Mutex
	hook     string
	stderr   io.Writer
	start    time.Time
	mark     time.Time
	current  string
	substage string
	stages   []string
	// subMark и substages — начало текущей подстадии и длительности
	// закрытых: завершённый запуск сбрасывает подстадию до строки о
	// медленном хуке, и без них не видно, где ушло время
	subMark   time.Time
	substages []string
	logger    core.Logger
	session   string
	// startErr — старт процесса не прочитан, отсчёт идёт от main
	startErr error
	now      func() time.Time
	// loc — пояс запроса: время строки длительностей пишется в нём, а не
	// в time.Local процесса; nil (таймер собран без запроса) — пояс at
	loc *time.Location
	// settingsPath — где взять таймаут хука; читается только у медленного
	settingsPath func() (string, error)
	startup      time.Duration
	// durations — файл длительностей; пусто — лог не в файле (тесты, отладка)
	durations      string
	durationsMaxMB int
	// queue — очередь строк демона; nil (CLI) — строка пишется сразу
	queue *core.LineQueue
	// executor и fallback — кто исполнил вызов прокси chooks-hook (executorDaemon
	// или executorCLI) и причина запасного пути; пусто — вызов не через прокси
	executor, fallback string
	// endMu и terminated — исход SIGTERM пишется один раз, и finish после
	// него молчит (запрос демона: обработчик вернулся по отмене после 'T').
	// SIGTERM после finish пишет свою строку, как в базе CLI
	endMu      sync.Mutex
	terminated bool
}

// Кто исполнил вызов хука, пришедший через прокси chooks-hook: столбец 7
// файла длительностей
const (
	executorDaemon = "daemon"
	executorCLI    = "cli"
)

// durationsFile — файл длительностей рядом с логом: в основной лог строка
// на каждый запуск (порядка 100 тыс. в сутки) вытеснила бы остальное
const durationsFile = "chooks-hooks.tsv"

// requestTimer — таймер запроса без отсчёта: вывод, пояс и путь
// settings.json берутся из запроса, отсчёт ставит вызывающий
func requestTimer(hook string, request hookctx.Context) *hookTimer {
	return &hookTimer{hook: hook, stderr: request.Stderr, now: time.Now, loc: request.Location(), settingsPath: func() (string, error) {
		return settingsPathFor(request)
	}}
}

// newHookTimerForRequest начинает отсчёт со старта процесса: запуск бинаря
// под свопом — тоже часть таймаута
func newHookTimerForRequest(hook string, request hookctx.Context) *hookTimer {
	t := requestTimer(hook, request)
	t.mark = t.now()
	start, err := processStartPID(request.PID)
	if err != nil {
		// Явный failover: без старта процесса отсчёт от main, сбой — в лог
		// вместе со строкой о медленном запуске
		start = t.mark
		t.startErr = err
	}
	t.start = start
	t.startup = t.mark.Sub(start)
	t.stages = append(t.stages, formatStage("startup", t.startup))
	t.current = "input"
	return t
}

// settingsPathFor — settings.json Claude Code по env запроса:
// $CLAUDE_CONFIG_DIR/settings.json, иначе ~/.claude/settings.json
func settingsPathFor(request hookctx.Context) (string, error) {
	if dir := request.Path(hookctx.EnvClaudeConfigDir); dir != "" {
		return filepath.Join(dir, "settings.json"), nil
	}
	if home := request.Path(hookctx.EnvHome); home != "" {
		return filepath.Join(home, ".claude", "settings.json"), nil
	}
	return "", fmt.Errorf("cannot resolve home dir: $HOME is not defined")
}

// stage закрывает текущую стадию и начинает name
func (t *hookTimer) stage(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.stages = append(t.stages, formatStage(t.current, now.Sub(t.mark)))
	t.mark = now
	t.current = name
	t.closeSubstage(now)
	t.substage = ""
}

// setSubstage обновляет подстадию долгой стадии, видимую в логах таймаута,
// и запоминает длительность закрытой
func (t *hookTimer) setSubstage(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.closeSubstage(now)
	t.substage = name
	t.subMark = now
}

// closeSubstage дописывает длительность текущей подстадии; вызывать под mu
func (t *hookTimer) closeSubstage(now time.Time) {
	if t.substage != "" {
		t.substages = append(t.substages, formatStage(t.substage, now.Sub(t.subMark)))
	}
}

// substageList — длительности подстадий, идущая — с пометкой (running);
// вызывать под mu
func (t *hookTimer) substageList(now time.Time) string {
	list := append([]string{}, t.substages...)
	if t.substage != "" {
		list = append(list, formatStage(t.substage+"(running)", now.Sub(t.subMark)))
	}
	return strings.Join(list, ",")
}

func (t *hookTimer) currentSubstage() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.substage
}

// setSession — сессия известна после разбора входа
func (t *hookTimer) setSession(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.session = id
}

// setLogger — лог появляется после чтения конфига
func (t *hookTimer) setLogger(logger core.Logger) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.logger = logger
}

// setExecutor — кто исполнил вызов прокси и причина запасного пути
func (t *hookTimer) setExecutor(executor, fallback string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.executor, t.fallback = executor, fallback
}

// setQueue — очередь строк демона для файла длительностей
func (t *hookTimer) setQueue(queue *core.LineQueue) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.queue = queue
}

// setDurations включает файл длительностей рядом с файлом лога
func (t *hookTimer) setDurations(logger core.LoggerConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if logger.Output != "file" || logger.LogFile == "" {
		return
	}
	t.durations = filepath.Join(filepath.Dir(logger.LogFile), durationsFile)
	t.durationsMaxMB = logger.MaxSizeMB
}

// recordDuration пишет строку TSV: время, хук, сессия, мс всего, мс запуска,
// исход (ok, error, killed, cancelled, lost, lost-retried или
// lost-retry-failed). Вызов через прокси chooks-hook
// добавляет ещё два столбца: кто исполнил (daemon или cli) и причину
// запасного пути; у вызова CLI напрямую столбцов шесть, как раньше (их
// разбирает dream/dreamstats). Запуск, убитый или упавший до чтения конфига,
// строки не оставляет: путь файла — из конфига. Сбой записи — в лог: хук от
// него не страдает
func (t *hookTimer) recordDuration(at time.Time, session string, elapsed time.Duration, status string) {
	t.mu.Lock()
	path, maxMB, logger, startup := t.durations, t.durationsMaxMB, t.logger, t.startup
	executor, fallback, queue := t.executor, t.fallback, t.queue
	t.mu.Unlock()
	if path == "" {
		return
	}
	if t.loc != nil {
		at = at.In(t.loc)
	}
	fields := []string{
		at.Format("2006-01-02T15:04:05.000Z07:00"), t.hook, session,
		strconv.FormatInt(elapsed.Milliseconds(), 10), strconv.FormatInt(startup.Milliseconds(), 10), status,
	}
	if executor != "" {
		fields = append(fields, executor, tsvField(fallback))
	}
	line := strings.Join(fields, "\t")
	if err := queue.Append(path, maxMB, line); err != nil && logger != nil {
		logger.Warn("hook duration log line", "hook", t.hook, "error", err)
	}
}

// tsvField — значение без табуляций и переводов строк: столбец не рвётся
func tsvField(value string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(value)
}

// deadline — срок необязательной работы от старта процесса
func (t *hookTimer) deadline(budget time.Duration) time.Time {
	return t.start.Add(budget)
}

// terminationStatus отличает таймаут от отмены хода по таймауту хука из
// settings. Явный failover: таймаут не прочитан — считается таймаутом, ошибка
// уходит в лог той же строкой: лишняя тревога лучше пропущенной
func (t *hookTimer) terminationStatus(elapsed time.Duration) (string, error) {
	settingsPath, err := t.settingsPath()
	if err != nil {
		return statusKilled, err
	}
	timeout, err := hookTimeout(settingsPath, t.hook)
	if err != nil {
		return statusKilled, err
	}
	if elapsed < timeout-timeoutSlack {
		return statusCancelled, nil
	}
	return statusKilled, nil
}

// watchTermination пишет в лог, на какой стадии хук оборван: Claude Code шлёт
// SIGTERM по таймауту (проба 02.11, claude 2.1.316) и при отмене хода
// (hook_cancelled в транскрипте, 04.11, claude 2.1.317) и выбрасывает вывод.
// До выхода убивает группы запущенных судей: судья идёт своей группой и без
// этого пережил бы хук. Убивает сразу, а не отменой контекста: отмена шлёт
// SIGKILL из горутины exec и гонится с os.Exit (ревью Terra 5ec62fa, п. 1)
func (t *hookTimer) watchTermination(exit func(int)) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	go func() {
		<-signals
		questioncheck.KillJudgeGroups(func(msg string, args ...any) {
			t.mu.Lock()
			logger := t.logger
			t.mu.Unlock()
			if logger != nil {
				logger.Warn(msg, args...)
			}
		})
		t.reportTermination()
		exit(killedExitCode)
	}()
}

// reportTermination пишет исход запуска, оборванного SIGTERM, в лог и в файл
// длительностей
func (t *hookTimer) reportTermination() {
	t.endMu.Lock()
	defer t.endMu.Unlock()
	if t.terminated {
		return
	}
	t.terminated = true
	t.mu.Lock()
	at := t.now()
	elapsed := at.Sub(t.start)
	current := t.current
	substage := t.substage
	session := t.session
	running := current + "(running)"
	if substage != "" {
		running = current + "." + substage + "(running)"
	}
	stages := append(append([]string{}, t.stages...), formatStage(running, t.now().Sub(t.mark)))
	substages := t.substageList(at)
	logger := t.logger
	t.mu.Unlock()
	args := []string{"hook", t.hook, "session", session, "elapsed_ms", strconv.FormatInt(elapsed.Milliseconds(), 10),
		"stage", current, "stages", strings.Join(stages, ",")}
	if substages != "" {
		args = append(args, "substages", substages)
	}
	if substage != "" {
		args = append(args, "substage", substage)
	}
	status, statusErr := t.terminationStatus(elapsed)
	if statusErr != nil {
		args = append(args, "timeout_error", statusErr.Error())
	}
	switch {
	case logger == nil:
		if t.stderr != nil {
			fmt.Fprintf(t.stderr, "chooks: hook terminated by SIGTERM, %s: %s\n", status, strings.Join(args, " "))
		}
	case status == statusCancelled:
		logger.Info("hook cancelled by SIGTERM before timeout", toAny(args)...)
	default:
		logger.Warn("hook killed by SIGTERM (timeout)", toAny(args)...)
	}
	t.recordDuration(at, session, elapsed, status)
}

// finish пишет длительность запуска, а в лог — строку, если хук шёл дольше
// половины своего таймаута
func (t *hookTimer) finish(status string) {
	t.endMu.Lock()
	defer t.endMu.Unlock()
	if t.terminated {
		return
	}
	t.mu.Lock()
	now := t.now()
	t.stages = append(t.stages, formatStage(t.current, now.Sub(t.mark)))
	elapsed := now.Sub(t.start)
	stages := strings.Join(t.stages, ",")
	substage := t.substage
	substages := t.substageList(now)
	logger := t.logger
	session := t.session
	t.mu.Unlock()

	t.recordDuration(now, session, elapsed, status)
	if elapsed < slowFloor || logger == nil {
		return
	}
	args := []any{"hook", t.hook, "session", session, "elapsed_ms", elapsed.Milliseconds(), "stages", stages}
	if substages != "" {
		args = append(args, "substages", substages)
	}
	if substage != "" {
		args = append(args, "substage", substage)
	}
	if t.startErr != nil {
		args = append(args, "process_start_error", t.startErr)
	}
	settingsPath, err := t.settingsPath()
	if err != nil {
		logger.Warn("hook slow, timeout unknown", append(args, "error", err)...)
		return
	}
	timeout, err := hookTimeout(settingsPath, t.hook)
	if err != nil {
		logger.Warn("hook slow, timeout unknown", append(args, "error", err)...)
		return
	}
	if elapsed*2 > timeout {
		logger.Warn("hook slow: over half of timeout", append(args, "timeout_ms", timeout.Milliseconds())...)
	}
}

// hookTimeout — самый короткий таймаут подкоманды в settings.json
func hookTimeout(settingsPath, subcommand string) (time.Duration, error) {
	// Ошибка в другом событии не отменяет найденный таймаут
	hooks, parseErr := core.SettingsHooks(settingsPath)
	var shortest time.Duration
	for _, hook := range hooks {
		if hook.Subcommand != subcommand {
			continue
		}
		if hook.Timeout == 0 {
			return 0, fmt.Errorf("hook %s (%s) has no timeout in %s", subcommand, hook.Event, settingsPath)
		}
		if shortest == 0 || hook.Timeout < shortest {
			shortest = hook.Timeout
		}
	}
	if shortest == 0 {
		return 0, errors.Join(fmt.Errorf("hook %s is not in %s", subcommand, settingsPath), parseErr)
	}
	return shortest, nil
}

func formatStage(name string, d time.Duration) string {
	return name + "=" + strconv.FormatInt(d.Milliseconds(), 10)
}

func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// clockTicks — USER_HZ: единица starttime в /proc; на Linux x86_64 и arm64
// ядро отдаёт её всегда равной 100
const clockTicks = 100

// processStartPID — время старта процесса pid по /proc: его возраст — время от
// загрузки (/proc/uptime) минус starttime в тиках от загрузки. Оба в одних
// часах с точностью 10 мс; btime из /proc/stat округлён до секунды и дал бы
// ошибку до секунды
func processStartPID(pid int) (time.Time, error) {
	now := time.Now()
	uptimeData, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return time.Time{}, fmt.Errorf("read /proc/uptime: %w", err)
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return time.Time{}, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	uptime, err := parseUptime(string(uptimeData))
	if err != nil {
		return time.Time{}, err
	}
	ticks, err := parseStartTicks(string(stat))
	if err != nil {
		return time.Time{}, err
	}
	age := uptime - time.Duration(ticks)*time.Second/clockTicks
	if age < 0 {
		return time.Time{}, fmt.Errorf("process started after uptime: uptime %s, starttime %d ticks", uptime, ticks)
	}
	return now.Add(-age), nil
}

// parseUptime — первое поле /proc/uptime: секунды от загрузки с дробью
func parseUptime(data string) (time.Duration, error) {
	fields := strings.Fields(data)
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty /proc/uptime")
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse /proc/uptime: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// parseStartTicks — поле 22 /proc/<pid>/stat. Имя процесса в скобках может
// содержать пробелы, поэтому счёт полей — после последней «)»
func parseStartTicks(stat string) (int64, error) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, fmt.Errorf("unexpected /proc/<pid>/stat: no command name")
	}
	// После «)» идут поля с 3-го: state — индекс 0, starttime (22) — индекс 19
	fields := strings.Fields(stat[end+1:])
	const startIndex = 22 - 3
	if len(fields) <= startIndex {
		return 0, fmt.Errorf("unexpected /proc/<pid>/stat: %d fields after command", len(fields))
	}
	ticks, err := strconv.ParseInt(fields[startIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse starttime: %w", err)
	}
	return ticks, nil
}
