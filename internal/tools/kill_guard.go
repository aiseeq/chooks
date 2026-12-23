package tools

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/procfs"
)

// protectedComms процессы, без которых падает сессия пользователя целиком:
// init и менеджеры служб, шина, графическая оболочка, звук, вход по ssh
var protectedComms = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"systemd": true, "init": true, "systemd-logind": true,
		"dbus-broker": true, "sshd": true, "sshd-session": true,
		"Xwayland": true, "Xorg": true, "kwin_wayland": true, "kwin_x11": true,
		"plasmashell": true, "gnome-shell": true, "sway": true, "Hyprland": true,
		"sddm": true, "gdm": true, "pipewire": true, "wireplumber": true,
	}
})

// KillGuardTool блокирует kill, pkill и killall, цель которых нельзя
// проверить до запуска или которые заденут саму сессию: PID 1, systemd,
// предков хука (claude, терминал), оболочку, исполняющую команду
type KillGuardTool struct {
	*BaseTool
	procRoot string
	// proc — чтение /proc запроса (hookctx.Context.ProcFS); nil — /proc машины
	proc        procfs.FS
	selfPID     int
	resolvePath func(string) (string, error)
	lstatPath   func(string) (fs.FileInfo, error)
}

// NewKillGuardToolForRequest — проверка с деревом процессов запроса: pid и
// чтение /proc из запроса
func NewKillGuardToolForRequest(config core.ToolConfig, logger core.Logger, request hookctx.Context) (*KillGuardTool, error) {
	tool, err := NewKillGuardToolForPID(config, logger, request.PID)
	if err != nil {
		return nil, err
	}
	tool.proc = request.ProcFS()
	return tool, nil
}

// NewKillGuardToolForPID protects the process tree of this hook request.
func NewKillGuardToolForPID(config core.ToolConfig, logger core.Logger, pid int) (*KillGuardTool, error) {
	return &KillGuardTool{
		BaseTool:    NewBaseTool("kill_guard", config.Enabled, core.ShellTools, logger),
		procRoot:    "/proc",
		selfPID:     pid,
		resolvePath: filepath.EvalSymlinks,
		lstatPath:   os.Lstat,
	}, nil
}

const killGuardHint = "Найди и проверь PID (ps -o pid,ppid,comm,args -p … или pgrep -a '[x]yz'). Свой потомок текущего вызова: pstop PID; свой осиротевший из прошлого: попробуй pstop --own-unit PID; оба отказали — сигнал не шли. Работу бойца сигналом не снимают: worker stop <id>, чужого бойца — --other-master по слову пользователя"
const protectedProcessHint = "Процесс защищён: не посылай ему сигнал. Если это тестовый процесс, заверши его штатным механизмом теста; для сессии используй её штатное управление"
const protectedProcessMarker = "\x00protected-process"

// killGroupHint подсказка к отказу на сигнал группе: отдельные PID группу не
// заменяют — процесс, который группа породит после перечисления, сигнал не получит
const killGroupHint = "pstop не умеет группы. Покажи процессы группы: pgrep -a -g PGID; свои PID останавливай по одному через pstop и проверь группу снова — могли появиться новые. Для своего осиротевшего из прошлого вызова попробуй pstop --own-unit PID; отказал — сигнал не шли"

// ValidateTool проверяет команды, посылающие сигналы процессам
func (t *KillGuardTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	if !t.IsEnabled() || !core.IsShellTool(input.ToolName) {
		return &core.ValidationResult{IsValid: true}, nil
	}
	text := unquoted(input.Command)
	killText := strings.Contains(text, "kill")
	if !killText && !sessionToolWordRe().MatchString(text) && !strings.Contains(text, cgroupRoot) {
		return &core.ValidationResult{IsValid: true}, nil
	}

	scan := killScan{tool: t, command: input.Command, text: input.Command, killText: killText,
		busAddress: requestSessionBusAddress(ctx), signalWord: signalWordRe().MatchString(text)}
	if err := scan.parsedCalls(); err != nil {
		return nil, err
	}
	if len(scan.reasons) == 0 {
		return &core.ValidationResult{IsValid: true}, nil
	}

	violations := make([]core.Violation, 0, len(scan.reasons))
	for _, r := range scan.reasons {
		violations = append(violations, core.NewViolation("kill_guard",
			"Сигнал может убить не тот процесс или саму сессию:", r, core.LevelCritical, 0, 0))
	}
	return core.NewValidationResult(false, violations, append(scan.reasons, scan.hints()...)), nil
}

// hints подсказки к отказам без повторов, по порядку отказов: про группу —
// к отказу на сигнал группе, своя у средства (systemctl, tmux, fuser) — к
// его отказу, обычная про литеральный PID — к прочим
func (s *killScan) hints() []string {
	var out []string
	for _, r := range s.reasons {
		hint := killGuardHint
		switch {
		case slices.Contains(s.groupReasons, r):
			hint = killGroupHint
		case s.toolHints[r] != "":
			hint = s.toolHints[r]
		}
		if !slices.Contains(out, hint) {
			out = append(out, hint)
		}
	}
	return out
}

// unquoted команда без кавычек и \: k\ill и 'k'ill оболочка исполнит как kill
func unquoted(command string) string {
	return strings.NewReplacer(`\`, "", `'`, "", `"`, "").Replace(command)
}

// killScan проверка вызовов команды, найденных разбором оболочки
type killScan struct {
	tool       *KillGuardTool
	busAddress string
	// command — команда целиком; text — текст, к которому отнесены места
	// вызовов: команда или скрипт sh -c со значениями переменных (knownScript)
	command, text string
	procs         []procInfo
	reasons       []string
	// groupReasons — те из reasons, что про сигнал группе процессов (kill -N)
	groupReasons []string
	// toolHints — подсказка к отказу на средство с узкой целью не PID
	// (systemctl, tmux, fuser): причина → подсказка
	toolHints map[string]string
	// signalWord — в команде без кавычек есть отдельное слово kill, pkill
	// или killall: скрипт, который станет известен только при запуске, рядом
	// с ним — отказ. Подстрока kill (skills) — не повод
	signalWord bool
	// killText — в команде без кавычек есть подстрока kill. Без неё сторож
	// смотрит только loginctl, systemctl и fuser, и ошибка разбора — не отказ
	killText bool
}

// signalWordRe отдельное слово kill, pkill, killall, killall5
var signalWordRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(^|[^[:alnum:]_.-])(p?kill|killall5?)([^[:alnum:]_.-]|$)`)
})

// signalNames утилиты, посылающие сигнал
var signalNames = sync.OnceValue(func() []string { return []string{"kill", "pkill", "killall", "killall5"} })

// scriptRunners команды, исполняющие свои аргументы как скрипт оболочки,
// кроме sh -c и env -S (их видно по опции): eval, watch, trap, su -c и
// runuser -c. Скрипт с подстановкой shellcmd не разбирает и об этом не
// сообщает (кроме eval) — признак берётся отсюда
var scriptRunners = sync.OnceValue(func() []string { return []string{"eval", "watch", "trap", "su", "runuser"} })

// shellCommandOption короткая связка опций оболочки (после - или +) с c:
// -c, -lc, -ec; bash исполняет скрипт и с +c (+xc). Длинные опции (--…)
// shellScript разбирает раньше
func shellCommandOption(arg string) bool {
	return strings.Contains(arg[1:], "c")
}

// shellScript скрипт оболочки с -c: первый операнд после опций. Без -c
// первый операнд — файл скрипта, а слова за ним — его аргументы
// (bash x.sh -count=1). Связка, кончающаяся на o или O (-o pipefail,
// -eO extglob), и --rcfile, --init-file берут значение следующим словом;
// операнд, похожий на опцию (bash -c -- -x), — редкость, он не различается
func shellScript(args []string) (string, bool) {
	command := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+"):
			command = command || shellCommandOption(a)
			if strings.HasSuffix(a, "o") || strings.HasSuffix(a, "O") {
				i++
			}
		default:
			return a, command
		}
	}
	return "", false
}

// envSplitOption опция env -S (--split-string): значение исполняется как
// командная строка; -S бывает в связке после -i, -0, -v (env -iS'…')
func envSplitOption(arg string) bool {
	return strings.HasPrefix(arg, "--split-string") ||
		strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.HasPrefix(strings.TrimLeft(arg[1:], "0iv"), "S")
}

// scriptArgs слова вызова, которые исполнятся как скрипт: аргументы eval,
// watch, trap, su, runuser и env с -S, скрипт оболочки с -c; false — вызов
// скрипт из аргументов не исполняет
func scriptArgs(c shellcmd.Call) ([]string, bool) {
	switch {
	case slices.Contains(scriptRunners(), c.Name):
		return c.Args, true
	case c.Name == "env" && slices.ContainsFunc(c.Args, envSplitOption):
		return c.Args, true
	case shellcmd.IsShell(c.Name):
		if script, ok := shellScript(c.Args); ok {
			return []string{script}, true
		}
		for _, a := range c.Args {
			if (strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+")) && shellCommandOption(a) {
				return nil, true
			}
		}
	}
	return nil, false
}

// parsedCalls проверяет вызовы, найденные полным разбором оболочки
// (akit/shellcmd): обёртки с опциями, sh -c, eval, watch, trap, su -c,
// here-doc и here-string на вход оболочке, find -exec, имя из переменной
// (K=kill; $K), $'kill', тела функций и coproc. Ошибка разбора — отказ:
// вызывается только для команд со словом kill, а kill за ошибкой (глубже
// предела вложенности akit, в неразобранном вложенном скрипте) не виден
// — кроме не разобранной целиком команды, где kill — часть слова (skills)
func (s *killScan) parsedCalls() error {
	calls, err := shellcmd.Calls(s.command)
	if err != nil && s.killText && (calls != nil || s.signalMention()) {
		s.tool.Logger().Warn("kill_guard: shellcmd не разобрал команду со словом kill, отказ", "error", err)
		s.addReason("разбор оболочки не прошёл (" + err.Error() + "): проверить сигналы в команде нельзя")
	}
	return s.calls(calls)
}

// signalMention — в тексте есть слово сигнала или средство с ним (systemctl kill)
func (s *killScan) signalMention() bool {
	text := unquoted(s.command)
	return s.signalWord || sessionToolWordRe().MatchString(text) || strings.Contains(text, cgroupRoot)
}

// calls проверяет вызовы одного текста
func (s *killScan) calls(calls []shellcmd.Call) error {
	for i := range calls {
		if err := s.call(calls[i], calls); err != nil {
			return err
		}
	}
	return nil
}

// call проверяет один вызов из разбора оболочки; calls — все вызовы
// команды: среди них ищутся systemd-run и xargs над ним
func (s *killScan) call(c shellcmd.Call, calls []shellcmd.Call) error {
	if err := s.cgroupWrite(c); err != nil {
		return err
	}
	reason, hint := systemdRunSignalReason(c, calls)
	s.addToolReason(reason, hint, false)
	if s.signalWord {
		if err := s.checkScriptCall(c, calls); err != nil {
			return err
		}
	}
	return s.signal(c)
}

// checkScriptCall проверяет скрипт, который исполняет c: известный из текста
// команды — по его вызовам, вычисляемый и приходящий из ввода — отказ
func (s *killScan) checkScriptCall(c shellcmd.Call, calls []shellcmd.Call) error {
	script, runner := scriptArgs(c)
	fed, computed := runner && fedIntoScript(c, script, calls), slices.ContainsFunc(script, computedArg)
	if computed && !fed && !c.ScriptInput && shellcmd.IsShell(c.Name) {
		if texts, err := s.knownScripts(c, script[0]); err == nil {
			for _, text := range texts {
				if err := s.knownScript(c, text); err != nil {
					return err
				}
			}
			return nil
		}
	}
	switch {
	case c.ScriptInput:
		// оболочка исполняет текст из ввода или <(…) (bash <(…), source
		// <(…), … | bash -): shellcmd его не читает, kill в нём не виден
		s.addReason(c.Name + " читает скрипт из ввода (… | " + c.Name + " или <(…)): проверить его до запуска нельзя")
	case computed:
		s.addReason(c.Name + " исполняет скрипт с подстановкой $ или ` (eval \"$(…)\", sh -c \"$X\"): текст станет известен только при запуске, проверить его нельзя")
	case fed:
		s.addReason(c.Name + " получает скрипт из ввода через xargs (-I, {}): проверить его до запуска нельзя")
	}
	return nil
}

// knownScript проверяет вызовы скрипта text, который исполнит оболочка c
func (s *killScan) knownScript(c shellcmd.Call, text string) error {
	calls, err := shellcmd.Calls(text)
	if err != nil {
		return fmt.Errorf("разбор скрипта %s -c: %w", c.Name, err)
	}
	for i := range calls {
		calls[i].Via = slices.Concat(c.Via, []string{c.Name}, calls[i].Via)
	}
	outer := s.text
	defer func() { s.text = outer }()
	s.text = text
	return s.calls(calls)
}

// signal проверяет вызов как сигнал: kill, pkill, killall или имя,
// вычисляемое при запуске. Такое имя — отказ, если в тексте вызова есть
// слово kill ($(echo kill) 1, $X kill 1); kill внутри чужого слова
// (-r raw-process-kill) — не повод. Подстановку команды в имени ($(…),
// `…`) shellcmd отдаёт пустым именем, раскрытие параметра — его текстом с
// $, без значения (K=kill; sudo $K -9 -1 даёт вызов «$K» за sudo). Имя из
// раскрытия переменной или массива ($K, "${a[@]}") — отказ, если в
// команде им присвоено слово сигнала (a=(kill -9 -1)): слово kill стоит в
// присваивании, а не в тексте вызова. Значение по умолчанию в имени
// (${X:-kill}) — то же слово kill. Прочее вычисляемое имя, связанное со
// средством (имя systemctl, loginctl… в подстановке имени или в значении,
// присвоенном его переменной), проверяется по аргументам как это средство
// (computedTool)
func (s *killScan) signal(c shellcmd.Call) error {
	args := make([]word, 0, len(c.Args))
	for _, a := range c.Args {
		args = append(args, argWord(a))
	}
	via := ""
	if slices.Contains(c.Via, "xargs") {
		via = "xargs"
	}
	if name := substitutedPathName(c); name != "" {
		// $(npm bin)/pm2 kill — программа pm2, kill — её аргумент
		c.Name = name
	}
	// имя без каталога от ${X-/bin/kill} — «kill}»: скобка — тоже раскрытие
	if c.Name == "" || strings.ContainsAny(c.Name, "${}") {
		switch {
		case signalWordRe().MatchString(withoutParamOperators(unquoted(c.Raw))):
			s.addReason("имя команды вычисляется при запуске ($(…), `…` или $X) рядом с kill: проверить, что исполнится, нельзя")
		case arraySignal(c.Name, s.command):
			s.addReason("имя команды — раскрытие переменной или массива, которым в команде присвоено слово kill (a=(kill …); \"${a[@]}\"): проверить, что исполнится, нельзя")
		case !slices.Contains(c.Via, "ssh"):
			return s.computedTool(c, args, via, computedNames(c, s.command))
		}
		return nil
	}
	if err := s.sessionTool(c, args, via); err != nil {
		return err
	}
	for _, variant := range s.signalArgs(c, args) {
		if err := s.check(c.Name, variant, via); err != nil {
			return err
		}
	}
	return nil
}

// paramOperatorRe начало раскрытия с операндом: ${X:-, ${X-, ${X:=, ${X+, ${X?
var paramOperatorRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:?[-=+?]`) })

// withoutParamOperators текст, где начало раскрытия с операндом заменено
// пробелом: слово kill в ${X:-kill} становится отдельным словом
func withoutParamOperators(text string) string {
	return paramOperatorRe().ReplaceAllString(text, " ")
}

// fedIntoScript — xargs подаёт ввод в скрипт script вызова c: подставляет
// (-I, -i, --replace) или дописывает слова в конец команды без скрипта (sh -c).
// Слова за скриптом — его параметры ($0, $1): kill с ними судит правило PID
func fedIntoScript(c shellcmd.Call, script []string, calls []shellcmd.Call) bool {
	return slices.Contains(c.Via, "xargs") && (len(script) == 0 || slices.ContainsFunc(xargsOptions(c, calls), replaceOption))
}

// replaceOption опция xargs, подставляющая ввод в аргументы команды
func replaceOption(opt string) bool {
	if strings.HasPrefix(opt, "--replace") {
		return true
	}
	if len(opt) < 2 || opt[0] != '-' || opt[1] == '-' {
		return false
	}
	for i := 1; i < len(opt); i++ {
		switch opt[i] {
		case 'I', 'i':
			return true
		// These xargs options take the rest of a short cluster as their value,
		// so an I/i in that value does not enable replacement.
		case 'a', 'd', 'e', 'E', 'L', 'l', 'n', 'P', 's':
			return false
		}
	}
	return false
}

// xargsOptions опции xargs, за которым исполняется c. Обёртки shellcmd
// снимает, но отдельным вызовом отдаёт только голову цепочки (sudo xargs
// nice sh -c: вызовы sudo и sh, а xargs и nice — в Via вызова sh). Опции —
// слова головы между xargs и следующей за ним командой цепочки (в Via или
// сам c); голова — вызов с тем же текстом и самым коротким Via
func xargsOptions(c shellcmd.Call, calls []shellcmd.Call) []string {
	k := slices.Index(c.Via, "xargs")
	if k < 0 {
		return nil
	}
	next := c.Name
	if k+1 < len(c.Via) {
		next = c.Via[k+1]
	}
	head := c
	for i := range calls {
		x := &calls[i]
		if x.Raw == c.Raw && len(x.Via) < len(head.Via) {
			head = *x
		}
	}
	args := head.Args
	if head.Name != "xargs" {
		args = args[slices.Index(args, "xargs")+1:]
	}
	i := slices.IndexFunc(args, func(a string) bool { return filepath.Base(a) == next })
	if i < 0 {
		return nil
	}
	return args[:i]
}

// addReason добавляет причину отказа без повторов: один сигнал виден и
// вызовом, и через обёртку
func (s *killScan) addReason(reason string) {
	if !slices.Contains(s.reasons, reason) {
		s.reasons = append(s.reasons, reason)
	}
}

// loadProcs читает процессы один раз на команду
func (s *killScan) loadProcs() error {
	if s.procs != nil {
		return nil
	}
	procs, err := s.tool.listProcs()
	if err != nil {
		return err
	}
	for i := range procs {
		bus, err := dbusSessionBus(procs[i], s.busAddress, s.tool.resolvePath, s.tool.lstatPath)
		if err != nil {
			s.tool.Logger().Debug("D-Bus address path could not be resolved; process remains protected", "pid", procs[i].pid, "error", err)
			procs[i].protected = true
			continue
		}
		procs[i].protected = protectedComms()[procs[i].comm] || bus
	}
	s.procs = procs
	return nil
}

// check проверяет одну простую команду, если она шлёт сигнал; via — обёртка,
// подающая аргументы из ввода (xargs)
func (s *killScan) check(name string, args []word, via string) error {
	if !slices.Contains(signalNames(), name) {
		return nil
	}
	if err := s.loadProcs(); err != nil {
		return err
	}
	var reason string
	group := false
	switch {
	case via != "":
		reason = name + " через " + via + ": цели приходят из ввода или списка, проверить их до запуска нельзя"
	case name == "killall5":
		reason = "killall5 шлёт сигнал всем процессам системы вне своей сессии: погасит все сессии Claude"
	case name == "kill":
		reason, group = s.tool.checkKill(args, s.procs)
	default:
		reason, group = s.tool.checkPattern(name, args, s.command, s.procs)
	}
	if reason != "" {
		if before, _, ok := strings.Cut(reason, protectedProcessMarker); ok {
			s.addToolReason(before, protectedProcessHint, false)
		} else {
			s.addReason(reason)
		}
	}
	if group && !slices.Contains(s.groupReasons, reason) {
		s.groupReasons = append(s.groupReasons, reason)
	}
	return nil
}

// checkKill проверяет цели kill: только литеральные PID и job spec, ни один
// не задевает сессию. Сигнал 0 лишь проверяет, жив ли процесс, — цели любые.
// group — отказ из-за сигнала группе процессов (PID меньше -1)
func (t *KillGuardTool) checkKill(args []word, procs []procInfo) (reason string, group bool) {
	// сигнал 0 пропускается без отрицательных целей: kill -s 0 -9 -1
	// встроенный kill bash шлёт 0, а /bin/kill может прочесть -9 сигналом
	targets, zero, computed := killOptions(args)
	if computed != "" {
		return fmt.Sprintf("kill %s: сигнал вычисляется при запуске, а без кавычек значение несёт и цели (S='9 -1' даст kill -s 9 -1), проверить его заранее нельзя", computed), false
	}
	if zero && !slices.ContainsFunc(targets, func(w word) bool { return strings.HasPrefix(w.text, "-") }) {
		return "", false
	}
	ancestors := t.ancestors(procs)
	for _, w := range targets {
		if !w.literal {
			return fmt.Sprintf("kill %s: PID вычисляется при запуске, проверить его заранее нельзя", w.text), false
		}
		if strings.HasPrefix(w.text, "%") {
			continue
		}
		pid, err := strconv.Atoi(w.text)
		if err != nil {
			return fmt.Sprintf("kill %s: цель не PID (%v)", w.text, err), false
		}
		switch {
		case pid < -1:
			return fmt.Sprintf("kill %d: сигнал группе процессов %d целиком; кто в ней, проверка не сверяет", pid, -pid), true
		case pid == -1:
			return "kill -1: сигнал всем процессам пользователя — всем сессиям Claude и терминалам", false
		case pid == 0:
			return "kill 0: сигнал своей группе процессов — той, где идёт сама эта команда", false
		}
		if reason := t.dangerous(pid, procs, ancestors); reason != "" {
			return fmt.Sprintf("kill %d: %s", pid, reason) + protectedProcessMarker, false
		}
	}
	return "", false
}

// dangerous возвращает причину, по которой процесс трогать нельзя
func (t *KillGuardTool) dangerous(pid int, procs []procInfo, ancestors map[int]bool) string {
	if pid <= 1 {
		return "PID 1 — init (systemd), на нём держится система"
	}
	if pid == t.selfPID || ancestors[pid] {
		return "предок этой сессии Claude (claude, оболочка, терминал или менеджер сессии)"
	}
	for _, p := range procs {
		if p.pid == pid && (p.protected || protectedComms()[p.comm]) {
			return fmt.Sprintf("%s — на нём держится сессия пользователя", p.comm)
		}
	}
	return ""
}

// procInfo процесс по /proc
type procInfo struct {
	pid, ppid     int
	comm, cmdline string
	argv          []string
	protected     bool
}

// listProcs читает все процессы из procRoot. Процесс, завершившийся между
// ReadDir и чтением его файлов, пропускается
func (t *KillGuardTool) listProcs() ([]procInfo, error) {
	names, err := t.procFS().ReadDir(t.procRoot)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.procRoot, err)
	}
	procs := make([]procInfo, 0, len(names))
	for _, name := range names {
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue // не процесс: self, sys, meminfo
		}
		pid, err := strconv.Atoi(name)
		if err != nil {
			t.Logger().Debug("proc entry skipped", "name", name, "error", err)
			continue
		}
		p, err := readProc(t.procFS(), filepath.Join(t.procRoot, name), pid)
		if err != nil {
			t.Logger().Debug("process skipped", "pid", pid, "error", err)
			continue
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// procFS — чтение /proc запроса; без него — /proc машины
func (t *KillGuardTool) procFS() procfs.FS {
	if t.proc == nil {
		return procfs.OS{}
	}
	return t.proc
}

// readProc читает stat и cmdline одного процесса
func readProc(proc procfs.FS, dir string, pid int) (procInfo, error) {
	stat, err := proc.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return procInfo{}, fmt.Errorf("read stat: %w", err)
	}
	// comm в stat может содержать пробелы и скобки: поля после последней ')'
	s := string(stat)
	start, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if start < 0 || end < start {
		return procInfo{}, fmt.Errorf("stat без comm: %q", s)
	}
	fields := strings.Fields(s[end+1:])
	if len(fields) < 2 {
		return procInfo{}, fmt.Errorf("stat без ppid: %q", s)
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procInfo{}, fmt.Errorf("ppid: %w", err)
	}
	cmdline, err := proc.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return procInfo{}, fmt.Errorf("read cmdline: %w", err)
	}
	return procInfo{
		pid:     pid,
		ppid:    ppid,
		comm:    s[start+1 : end],
		cmdline: strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " ")),
		argv:    processArgs(cmdline),
	}, nil
}

// ancestors цепочка родителей хука до init
func (t *KillGuardTool) ancestors(procs []procInfo) map[int]bool {
	parent := make(map[int]int, len(procs))
	for _, p := range procs {
		parent[p.pid] = p.ppid
	}
	out := map[int]bool{}
	for pid := parent[t.selfPID]; pid > 1 && !out[pid]; pid = parent[pid] {
		out[pid] = true
	}
	return out
}

// substitutedPathName имя программы у вызова, чьё имя — путь с
// подстановкой каталога и литеральным файлом: $(npm bin)/pm2,
// "$(go env GOPATH)/bin/tool". Файл известен до запуска, и слово kill в
// аргументах — аргумент этой программы, а не сигнал. Подстановка со словом
// сигнала ($(echo kill -9 -1 x)/pm2: без кавычек вывод делится на слова) —
// не такое имя; "" — не такое имя
func substitutedPathName(c shellcmd.Call) string {
	if c.Name != "" {
		return ""
	}
	raw := strings.TrimPrefix(c.Raw, `"`)
	sub := nameSubstitution(raw)
	if sub == "" || !strings.HasPrefix(raw, sub) || signalWordRe().MatchString(unquoted(sub)) {
		return ""
	}
	tail := strings.TrimPrefix(raw[len(sub):], `"`)
	if end := strings.IndexAny(tail, " \t\n\"';|&<>()"); end >= 0 {
		tail = tail[:end]
	}
	name := filepath.Base(tail)
	if !strings.HasPrefix(tail, "/") || strings.ContainsAny(tail, "$`\\*?[") || name == "/" {
		return ""
	}
	return name
}

// nameVarRe переменная, которую раскрывает имя вызова: ${a[@]}, ${a[0]},
// $a, ${a}, $P$a
var nameVarRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`) })

// arraySignal — имя вызова раскрывает переменную или массив, а в команде
// им присвоено значение со словом сигнала: a=(kill -9 -1), a+=(…),
// a[0]=kill, declare -a a=(…); a=(kill); $a -9 -1 и K=kill; $P$K 1
// исполнят kill. shellcmd значение массива в имя не подставляет.
// Присваивание ищется в тексте всей команды: оно бывает и в теле heredoc
// для оболочки
func arraySignal(name, command string) bool {
	return slices.ContainsFunc(assignedValues(name, command), func(v string) bool {
		return signalWordRe().MatchString(unquoted(v))
	})
}

// assignedValues значения, которые команда присваивает переменным из имени
// вызова (a=(…), a+=(…), a[0]=…, X="…", export X=…), без снятия кавычек
func assignedValues(name, command string) []string {
	var out []string
	for _, m := range nameVarRe().FindAllStringSubmatch(name, -1) {
		assign := regexp.MustCompile(`(^|[^A-Za-z0-9_])` + m[1] + `(\[[^\]]*\])?\+?=(\([^)]*\)|"[^"]*"|'[^']*'|\S*)`)
		for _, a := range assign.FindAllStringSubmatch(command, -1) {
			out = append(out, a[3])
		}
	}
	return out
}

// killOptions отделяет опции kill от целей так же, как встроенный kill
// bash: -s и -n со значением повторяются, и сигнал задаёт последний
// (kill -0 -s 9 -- -1 шлёт 9, не 0); -SIG (-9, -KILL) — сигнал только
// первым таким словом, дальше -N — цель (группа процессов); -- кончает
// опции. zero — сигнал задан и равен 0. -l, -L, --list и --table печатают
// список сигналов: целей нет. computed — значение -s, -n или --signal,
// вычисляемое при запуске (kill -s $S): без кавычек оно несёт и цели
// (S='9 -1'), как kill -$S. Значение в двойных кавычках ("$SIG") — одно
// слово: только сигнал, не 0 заранее
func killOptions(args []word) (targets []word, zero bool, computed string) {
	targets = args
	sawSignal := false
	record := func(isZero bool) {
		sawSignal = true
		zero = isZero
	}
options:
	for len(targets) > 0 && targets[0].literal && strings.HasPrefix(targets[0].text, "-") {
		opt := targets[0].text
		switch {
		case opt == "-l" || opt == "-L" || opt == "--list" || opt == "--table":
			return nil, false, ""
		case opt == "--":
			targets = targets[1:]
			break options
		case opt == "-s" || opt == "-n" || opt == "--signal":
			if len(targets) < 2 {
				return nil, false, ""
			}
			if !targets[1].literal && !oneWord(targets[1].text) {
				return targets[2:], false, opt + " " + targets[1].text
			}
			record(targets[1].text == "0")
			targets = targets[2:]
		case strings.HasPrefix(opt, "--signal="):
			record(opt == "--signal=0")
			targets = targets[1:]
		case !sawSignal:
			record(opt == "-0")
			targets = targets[1:]
		default:
			break options
		}
	}
	return targets, zero, ""
}

// oneWord — слово оболочки останется одним словом при запуске: раскрытия
// ($, `) только в двойных кавычках ("$SIG", x"${S}"). "$@" и "${a[@]}"
// дают несколько слов, $'…' и прочее вне кавычек — неизвестно: false.
// Текст — исходник слова из разбора: кавычки в нём закрыты
func oneWord(text string) bool {
	if strings.Contains(text, "@") {
		return false
	}
	double := false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			i++
		case c == '"':
			double = !double
		case c == '\'' && !double:
			i += strings.IndexByte(text[i+1:], '\'') + 1
		case (c == '$' || c == '`') && !double:
			return false
		}
	}
	return true
}
