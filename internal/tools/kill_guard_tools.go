package tools

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// sessionToolWordRe names session-ending tools without a `kill` word;
// busAddressRe detects address overrides that can swap systemd managers.
var busAddressRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`DBUS_(SYSTEM|SESSION)_BUS_ADDRESS=`) })

var sessionToolWordRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(^|[^[:alnum:]_.-])(loginctl|systemctl|fuser|busctl|gdbus|dbus-send|qdbus(6|-qt[56])?|kquitapp[56]?|systemd-run)([^[:alnum:]_.-]|$)`)
})

// sessionTool checks session-ending tools other than kill/pkill/killall.
// Narrow literal targets may pass; broad, ancestor, and input-fed targets
// are refused. Calls through ssh affect the remote host, not this session.
func (s *killScan) sessionTool(c shellcmd.Call, args []word, via string) error {
	if slices.Contains(c.Via, "ssh") {
		return nil
	}
	reason, hint, group, err := s.toolReason(c, args, via)
	if err != nil {
		return err
	}
	s.addToolReason(reason, hint, group)
	return nil
}

// addToolReason добавляет отказ на средство с его подсказкой; group —
// отказ на сигнал группе процессов
func (s *killScan) addToolReason(reason, hint string, group bool) {
	if reason == "" {
		return
	}
	s.addReason(reason)
	if hint != "" {
		if s.toolHints == nil {
			s.toolHints = map[string]string{}
		}
		s.toolHints[reason] = hint
	}
	if group && !slices.Contains(s.groupReasons, reason) {
		s.groupReasons = append(s.groupReasons, reason)
	}
}

// toolReason отказ на вызов средства c.Name с аргументами args (см.
// sessionTool): причина, подсказка, отказ на сигнал группе
func (s *killScan) toolReason(c shellcmd.Call, args []word, via string) (reason, hint string, group bool, err error) {
	hint = toolHints()[c.Name]
	switch {
	case c.Name == "loginctl":
		reason = loginctlReason(args)
	case c.Name == "systemctl":
		if err := s.loadProcs(); err != nil {
			return "", "", false, err
		}
		reason, hint = s.tool.systemctlReason(args, via, s.anyBus, s.procs)
	case c.Name == "fuser":
		reason = fuserReason(args, via)
	case c.Name == "systemd-run":
		reason, hint = systemdRunReason(args)
	case dbusTools()[c.Name] != nil:
		dc, ok := dbusTools()[c.Name](args, via)
		if !ok {
			return "", "", false, nil
		}
		if err := s.loadProcs(); err != nil {
			return "", "", false, err
		}
		if s.anyBus && dc.bus != "capsule" {
			dc.bus = ""
		}
		reason, hint = s.tool.dbusReason(dc, via, s.procs)
	case c.Name == "skill":
		reason = skillReason(args)
	case c.Name == "tmux":
		reason = tmuxReason(args)
	case pythonNameRe().MatchString(c.Name):
		if err := s.loadProcs(); err != nil {
			return "", "", false, err
		}
		reason, group = s.tool.pythonReason(c, args, s.procs)
	}
	return reason, hint, group, nil
}

// computedNames are tools recognized when a command name comes from a
// substitution or variable assignment; unrelated dynamic names are ignored.
func computedNames(c shellcmd.Call, command string) []string {
	texts := append([]string{c.Name}, assignedValues(c.Name, command)...)
	if c.Name == "" {
		texts[0] = nameSubstitution(c.Raw)
	}
	var names []string
	for _, t := range texts {
		for _, m := range sessionToolWordRe().FindAllStringSubmatch(unquoted(t), -1) {
			if !slices.Contains(names, m[2]) {
				names = append(names, m[2])
			}
		}
	}
	return names
}

// nameSubstitution первая подстановка команды в тексте вызова: $(…) с
// вложенными скобками или `…`. Текст вызова начинается с имени, у
// обёртки (sudo $(echo systemctl) …) — с её имени
func nameSubstitution(raw string) string {
	start := strings.Index(raw, "$(")
	if tick := strings.IndexByte(raw, '`'); tick >= 0 && (start < 0 || tick < start) {
		if end := strings.IndexByte(raw[tick+1:], '`'); end >= 0 {
			return raw[tick : tick+end+2]
		}
		return raw[tick:]
	}
	if start < 0 {
		return ""
	}
	depth := 0
	for i := start + 1; i < len(raw); i++ {
		switch raw[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return raw[start : i+1]
			}
		}
	}
	return raw[start:]
}

// computedTool вызов, чьё имя вычисляется при запуске ($(echo systemctl),
// `…`, $X) и связано со средствами names (computedNames): его аргументы
// разбираются как у каждого из них; разрушающий вызов — отказ, как у того
// же вызова с именем литералом
func (s *killScan) computedTool(c shellcmd.Call, args []word, via string, names []string) error {
	for _, name := range names {
		named := c
		named.Name = name
		reason, hint, _, err := s.toolReason(named, args, via)
		if err != nil {
			return err
		}
		if reason != "" {
			s.addToolReason("имя команды вычисляется при запуске ($(…), `…` или $X), а с именем "+name+" это отказ: "+reason, hint, false)
			return nil
		}
	}
	return nil
}

// toolHints подсказка к отказу на средство, где узкая цель — не PID: сессия
// tmux, порт. У systemctl она своя по отказу (unitHint)
var toolHints = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"tmux":  "Назови цель литералом: tmux kill-session -t имя — только для своей сессии, которую запустил сам; чужую не трогай, сообщи в ответе",
		"fuser": "Найди PID без сигнала: fuser 8080/tcp или ss -ltnp; проверь его и останови свой через pstop PID (осиротевший свой из прошлого вызова — попробуй pstop --own-unit PID)",
	}
})

// systemctlHint подсказка к отказу systemctl с менеджером scope (systemctl
// или systemctl --user): юнит из переменной, шаблона или ввода — назвать
// литералом; юнит назван, но задевает сессию, — выбрать юнит без
// защищённых процессов. Команде без юнита, гасящей
// сессию целиком (systemctlEndVerbs), — systemctlEndHint
func systemctlHint(scope string, named bool) string {
	if !named {
		return "Назови юнит литералом и проверь, что он не держит сессию: " + scope + " status юнит"
	}
	return "Останавливай юнит только если в нём нет защищённых процессов: проверь их (" + scope + " status юнит). Если в юните все процессы защищены, остановить его этим guard нельзя — заверши тестовый процесс штатным способом или управляй сессией штатно"
}

// systemctlEndEffect describes the effect documented by systemctl. User
// manager calls may still reach logind; one phrase feeds both refusal and hint.
func systemctlEndEffect(scope, verb string) string {
	if slices.Contains(systemctlTargetVerbs(), verb) {
		if scope == "systemctl" {
			return "переключает цель системы и гасит юниты вне неё"
		}
		return "переключает цель менеджера " + scope + " и гасит юниты вне неё"
	}
	if verb == "exit" && scope != "systemctl" {
		return "гасит менеджер " + scope
	}
	return systemctlSystemEffects()[verb]
}

// systemctlEndHint подсказка к отказу на команду без юнита, гасящую сессию
// целиком (systemctl --user exit, systemctl poweroff, systemctl isolate):
// подсказка про юнит из status тут не к месту
func systemctlEndHint(scope, verb string) string {
	return "Команда " + systemctlEndEffect(scope, verb) + ": такое запускает пользователь сам. Остановить один юнит, который ты запустил сам и где нет процессов сессии, — назови его литералом: " + scope + " stop юнит; чужое не трогай, сообщи в ответе"
}

// optionValue значение опции со значением: из слова (--signal=9, -s9) или
// следующим словом; i сдвигается на слово значения
func optionValue(args []word, i *int, rest string) word {
	if rest != "" {
		return word{text: rest, literal: args[*i].literal}
	}
	*i++
	if *i < len(args) {
		return args[*i]
	}
	return word{literal: true}
}

// optionOperands слова вызова без опций: values — опции со значением отдельным
// словом (короткие — буквой, длинные — с --), их значения не операнды.
// В склейке коротких опций (-ps) значение берёт первая буква со значением,
// как у getopt: остаток склейки — её значение, следующее слово — только
// если она последняя
func optionOperands(args []word, values []string) []word {
	var out []word
	for i := 0; i < len(args); i++ {
		a := args[i].text
		switch {
		case a == "--":
			return append(out, args[i+1:]...)
		case strings.HasPrefix(a, "--"):
			if !strings.Contains(a, "=") && slices.Contains(values, a[2:]) {
				i++
			}
		case len(a) > 1 && a[0] == '-':
			if clusterTakesNext(a[1:], values) {
				i++
			}
		default:
			out = append(out, args[i])
		}
	}
	return out
}

// clusterTakesNext склейка коротких опций берёт значением следующее слово:
// первая буква со значением стоит последней
func clusterTakesNext(letters string, values []string) bool {
	for j, r := range letters {
		if slices.Contains(values, string(r)) {
			return j+len(string(r)) == len(letters)
		}
	}
	return false
}

// loginctlValues опции loginctl со значением
var loginctlValues = sync.OnceValue(func() []string {
	return []string{"H", "host", "M", "machine", "p", "property", "s", "signal", "kill-whom", "n", "lines", "o", "output"}
})

// loginEndEffect что делают loginctl terminate-*, kill-* и те же методы
// logind по D-Bus (KillSession, TerminateUser)
const loginEndEffect = "завершает процессы сеанса или всех сеансов пользователя: сессии Claude, терминал и графическую оболочку"

// loginctlReason loginctl terminate-* и kill-* завершают процессы сеанса или
// всех сеансов пользователя: свой сеанс среди них не отличить по номеру
// (аудит-сеанс процесса и сеанс logind бывают разными)
func loginctlReason(args []word) string {
	ops := optionOperands(args, loginctlValues())
	if len(ops) == 0 {
		return ""
	}
	if verb := ops[0].text; slices.Contains(loginctlEndVerbs(), verb) {
		return "loginctl " + verb + " " + loginEndEffect
	}
	return ""
}

// loginctlEndVerbs команды loginctl, которые завершают процессы сеанса
var loginctlEndVerbs = sync.OnceValue(func() []string {
	return []string{"terminate-user", "kill-user", "terminate-session", "kill-session", "terminate-seat"}
})

// systemctlValues опции systemctl со значением отдельным словом
var systemctlValues = sync.OnceValue(func() []string {
	return []string{
		"t", "type", "s", "signal", "p", "property", "P", "H", "host", "M", "machine", "n", "lines", "o", "output",
		"state", "job-mode", "root", "image", "kill-whom", "kill-value", "what", "timestamp", "when", "message",
		"boot-loader-entry", "reboot-argument", "drop-in", "check-inhibitors", "preset-mode",
		"C", "capsule", "legend", "image-policy", "boot-loader-menu", "kill-subgroup",
	}
})

// systemctlEndVerbs команды systemctl без юнита, которые гасят сессию
// целиком: переключение цели, выход менеджера, выключение, смена корня
var systemctlEndVerbs = sync.OnceValue(func() []string {
	return []string{"isolate", "exit", "poweroff", "reboot", "halt", "kexec", "soft-reboot", "emergency", "rescue", "default", "switch-root"}
})

// systemctlTargetVerbs команды из systemctlEndVerbs, которые переключают
// цель менеджера и останавливают юниты вне её (default, rescue и emergency
// — isolate своей цели)
var systemctlTargetVerbs = sync.OnceValue(func() []string { return []string{"isolate", "default", "rescue", "emergency"} })

// systemctlSystemEffects что делают прочие команды из systemctlEndVerbs
// (man systemctl; их выполняет только системный менеджер, и с --user тоже
// — кроме exit у --user, который гасит свой менеджер): exit вне контейнера — то же, что
// poweroff; soft-reboot перезапускает систему, оставляя ядро; switch-root
// машину не гасит, а меняет корень и запускает на нём новый системный менеджер
var systemctlSystemEffects = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"poweroff": "выключает машину", "exit": "выключает машину", "halt": "останавливает машину",
		"reboot": "перезагружает машину", "kexec": "перезагружает машину",
		"soft-reboot": "перезапускает систему без перезагрузки ядра",
		"switch-root": "меняет корень системы и запускает на нём новый системный менеджер",
		// не команда systemctl: запуск shutdown.target у любого менеджера
		"shutdown": "останавливает все службы менеджера",
	}
})

// systemctlStopVerbs команды systemctl, которые останавливают, перезапускают
// или замораживают процессы юнитов (disable и mask — с --now)
var systemctlStopVerbs = sync.OnceValue(func() []string {
	return []string{"stop", "kill", "restart", "try-restart", "reload-or-restart", "try-reload-or-restart", "condrestart", "force-reload", "freeze"}
})

// systemctlRestartVerbs команды systemctl из systemctlStopVerbs, которые
// запускают юнит снова
var systemctlRestartVerbs = sync.OnceValue(func() []string {
	return []string{"restart", "try-restart", "reload-or-restart", "try-reload-or-restart", "condrestart", "force-reload"}
})

// restartableComms юниты (имя без .service и .socket), рестарт которых
// сессию не гасит, и процесс в них: plasmashell (панель, рабочий стол)
// поднимается заново, окна и терминалы живут — в отличие от kwin; звук
// (pipewire, wireplumber) перезапускают, когда он пропал. pipewire-pulse
// сессию не держит (нет в protectedComms): его юнит можно и так. Стоп и
// kill — отказ, как у прочих
var restartableComms = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"plasma-plasmashell": "plasmashell", "pipewire": "pipewire", "wireplumber": "wireplumber",
	}
})

// restartableComm процесс, которому рестарт юнита name (с типом) не
// страшен; "" — такого нет
func restartableComm(name string) string {
	base, ok := strings.CutSuffix(name, ".service")
	if !ok {
		base, _ = strings.CutSuffix(name, ".socket")
	}
	return restartableComms()[base]
}

// unitSuffixes типы юнитов: имя без них systemctl дополняет .service
var unitSuffixes = sync.OnceValue(func() []string {
	return []string{".service", ".socket", ".target", ".scope", ".slice", ".timer", ".mount", ".automount", ".path", ".device", ".swap"}
})

// systemctlReason rejects actions affecting session ancestors, protected
// processes, broad targets, and input-fed units. unitActionReason shares the
// decision with D-Bus calls. If the bus address is overridden, check both
// managers because systemctl follows the request environment.
func (t *KillGuardTool) systemctlReason(args []word, via string, anyBus bool, procs []procInfo) (reason, hint string) {
	a := systemctlFlags(args)
	ops := optionOperands(args, systemctlValues())
	if len(ops) == 0 {
		return "", ""
	}
	if o := busOptions(args, systemctlValues()); o.capsule && !o.transport && !slices.Contains(systemctlEndVerbs(), ops[0].text) {
		// systemctl -C имя — юниты менеджера пользователя капсулы, не этой
		// сессии. poweroff и прочие systemctlEndVerbs systemctl может
		// отдать logind — их отказ остаётся
		return "", ""
	}
	a.verb, a.units = ops[0].text, ops[1:]
	if a.verb == "set-property" && len(a.units) > 1 {
		// за юнитом — свойства (MemoryMax=1M), не юниты
		a.units, a.props = a.units[:1], a.units[1:]
	}
	label := a.scope() + " " + a.verb
	reason, hint = t.unitActionReason(label, a, via, procs)
	if reason != "" || !anyBus {
		return reason, hint
	}
	other := a
	other.user = !a.user
	return t.unitActionReason(fmt.Sprintf("%s (адрес шины подменён в окружении — как %s %s)", label, other.scope(), a.verb), other, via, procs)
}

// unitAction действие менеджера systemd над юнитами: verb — команда
// systemctl (stop, kill, isolate), user — менеджер пользователя, now — с
// --now (disable и mask останавливают), zero — сигнал 0 у kill
type unitAction struct {
	user, now, zero bool
	verb            string
	units           []word
	// dbus — действие пришло вызовом D-Bus: пустое имя юнита там — юнит
	// вызывающего
	dbus bool
	// props — свойства set-property из systemctl (Имя=значение); у D-Bus не
	// разбираются
	props []word
}

// scope менеджер действия так, как его пишет systemctl
func (a unitAction) scope() string {
	if a.user {
		return "systemctl --user"
	}
	return "systemctl"
}

// unitActionReason отказ на действие a: гасит юнит сессии или весь
// менеджер. label — как действие названо в причине (systemctl --user stop,
// busctl call …KillUnit); via — обёртка, подающая юниты из ввода
func (t *KillGuardTool) unitActionReason(label string, a unitAction, via string, procs []procInfo) (reason, hint string) {
	scope, verb := a.scope(), a.verb
	if reason, hint := endTargetReason(label, a); reason != "" {
		return reason, hint
	}
	switch {
	case slices.Contains(systemctlEndVerbs(), verb):
		return label + " " + systemctlEndEffect(scope, verb) + ": гаснут сессии Claude, терминал и графическая оболочка", systemctlEndHint(scope, verb)
	case verb == "kill" && a.zero:
		return "", ""
	case slices.Contains(systemctlStopVerbs(), verb) || verb == "set-property" || a.now && (verb == "disable" || verb == "mask"):
	default:
		return "", ""
	}
	if via != "" {
		return label + " через " + via + ": юниты приходят из ввода, проверить их до запуска нельзя", unitHint(scope, verb, false)
	}
	hosts := t.sessionUnits(procs, a.user, "")
	for _, u := range a.units {
		h := hosts
		if spare := restartableComm(unitName(u.text)); spare != "" && slices.Contains(systemctlRestartVerbs(), verb) {
			h = t.sessionUnits(procs, a.user, spare)
		}
		if reason, hint := actionUnitReason(a, u, h); reason != "" {
			return fmt.Sprintf("%s %s: %s", label, shownUnit(u.text), reason), hint
		}
	}
	return "", ""
}

// actionUnitReason почему действие a нельзя над юнитом u: юнит сессии из
// hosts (unitReason), пустое имя, юнит другого агента (agentUnitReason); с
// подсказкой. "" — можно
func actionUnitReason(a unitAction, u word, hosts map[string]string) (reason, hint string) {
	scope := a.scope()
	reason = unitReason(u, hosts)
	if u.literal && u.text == "" {
		reason = emptyUnitReason(a.dbus)
	}
	if reason == "" && u.literal {
		name := unitName(u.text)
		if a.verb == "set-property" && workerUnitRe().MatchString(name) && throttleOnly(a.props) {
			// предел IO или CPU бойца замедляет его, а не гасит: мастер
			// унимает бойца, который вешает машину, не останавливая его
			return "", ""
		}
		return agentUnitReason(scope, name)
	}
	if reason == "" {
		return "", ""
	}
	named := u.literal && !strings.ContainsAny(u.text, "*?[{")
	return reason, unitHint(scope, a.verb, named)
}

// emptyUnitReason отказ на пустое имя юнита: по D-Bus systemd берёт юнит
// вызывающего, systemctl такое имя отвергает сам
func emptyUnitReason(dbus bool) string {
	if dbus {
		return "пустое имя — юнит самой команды, то есть этой сессии Claude"
	}
	return "пустое имя юнита systemctl отвергает, но тот же вызов по D-Bus гасит юнит самой команды — назови юнит литералом"
}

// unitHint подсказка к отказу на действие verb над юнитом: у set-property —
// про свойства, у прочих — systemctlHint
func unitHint(scope, verb string, named bool) string {
	if verb == "set-property" && named {
		return "Свойства (лимит памяти, CPU) меняй у юнита без процессов сессии: посмотри их (" + scope + " status юнит)"
	}
	return systemctlHint(scope, named)
}

// startVerbs команды systemctl, которые запускают юнит (restart — после
// остановки)
var startVerbs = sync.OnceValue(func() []string { return []string{"start", "restart", "reload-or-restart"} })

// userEndTargets цели менеджера пользователя, запуск которых гасит его, как
// systemctl --user exit; systemEndTargets — цели системного менеджера, как
// systemctl poweroff, reboot. shutdown.target у обоих останавливает все службы.
// Те же действия под другими именами: runlevel0.target и runlevel6.target —
// алиасы poweroff и reboot, ctrl-alt-del.target ведёт к reboot, а службы
// systemd-poweroff, -reboot, -halt, -kexec, -soft-reboot и -exit.service
// цели запускают сами (у менеджера пользователя — systemd-exit.service).
// rescue.target и emergency.target (и их службы) переводят систему в
// однопользовательский режим, как systemctl rescue и emergency
var (
	userEndTargets = sync.OnceValue(func() map[string]string {
		return map[string]string{
			"exit.target": "exit", "systemd-exit.service": "exit", "shutdown.target": "shutdown",
		}
	})
	systemEndTargets = sync.OnceValue(func() map[string]string {
		return map[string]string{
			"poweroff.target": "poweroff", "runlevel0.target": "poweroff", "systemd-poweroff.service": "poweroff",
			"reboot.target": "reboot", "runlevel6.target": "reboot", "ctrl-alt-del.target": "reboot", "systemd-reboot.service": "reboot",
			"halt.target": "halt", "systemd-halt.service": "halt",
			"kexec.target": "kexec", "systemd-kexec.service": "kexec",
			"soft-reboot.target": "soft-reboot", "systemd-soft-reboot.service": "soft-reboot",
			"exit.target": "exit", "systemd-exit.service": "exit", "shutdown.target": "shutdown",
			"rescue.target": "rescue", "runlevel1.target": "rescue", "rescue.service": "rescue", "emergency.target": "emergency", "emergency.service": "emergency",
		}
	})
)

// endTargetReason отказ на запуск цели, которая гасит менеджер или машину
// (systemctl --user start exit.target, StartUnit poweroff.target): то же,
// что systemctl --user exit и systemctl poweroff
func endTargetReason(label string, a unitAction) (reason, hint string) {
	if !slices.Contains(startVerbs(), a.verb) && !(a.now && a.verb == "enable") {
		return "", ""
	}
	targets := systemEndTargets()
	if a.user {
		targets = userEndTargets()
	}
	scope := a.scope()
	for _, u := range a.units {
		if v := targets[unitName(u.text)]; v != "" && u.literal {
			return fmt.Sprintf("%s %s %s: гаснут сессии Claude, терминал и графическая оболочка", label, u.text, systemctlEndEffect(scope, v)), systemctlEndHint(scope, v)
		}
	}
	return "", ""
}

// systemctlFlags опции systemctl, от которых зависит отказ: менеджер
// (--user или --system — действует последний), --now (disable и mask
// останавливают), сигнал 0 у kill (последний -s или --signal). Опции —
// как их разбирает getopt systemctl: до --, без значений опций со значением
// (-p --global, --message --user — значения, не опции), с короткими в
// связке (-qs 0). --global менеджер не выбирает
func systemctlFlags(args []word) (a unitAction) {
	for i := 0; i < len(args); i++ {
		t := args[i].text
		switch {
		case t == "--":
			return a
		case strings.HasPrefix(t, "--"):
			name, value, inline := strings.Cut(t[2:], "=")
			if !inline && slices.Contains(systemctlValues(), name) {
				value = optionValue(args, &i, "").text
			}
			systemctlOption(&a, name, value)
		case len(t) > 1 && t[0] == '-':
			letter, rest, _ := shortValue(t, systemctlValues())
			if letter != "" {
				systemctlOption(&a, letter, optionValue(args, &i, rest).text)
			}
		}
	}
	return a
}

// systemctlOption учитывает в a опцию name (длинное имя или буква) со
// значением value
func systemctlOption(a *unitAction, name, value string) {
	switch name {
	case "user":
		a.user = true
	case "system":
		a.user = false
	case "now":
		a.now = true
	case "s", "signal":
		a.zero = value == "0"
	}
}

// unitName имя юнита с типом: имя без типа systemctl дополняет .service
func unitName(text string) string {
	if !hasUnitSuffix(text) {
		return text + ".service"
	}
	return text
}

// hasUnitSuffix — у имени есть тип юнита (.service, .scope)
func hasUnitSuffix(text string) bool {
	return slices.ContainsFunc(unitSuffixes(), func(s string) bool { return strings.HasSuffix(text, s) })
}

// sessionScopeRe юнит сеанса logind: session-3.scope, session-c2.scope
var sessionScopeRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^session-[^.]+\.scope$`) })

// unitAliases алиасы юнитов, за которыми идёт процесс сессии: в cgroup
// стоит имя настоящего юнита (dbus.service → dbus-broker.service)
var unitAliases = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"display-manager.service": {"sddm.service", "gdm.service", "lightdm.service"},
		"dbus.service":            {"dbus-broker.service", "dbus-daemon.service"},
	}
})

// unitHosts юниты, чьи процессы гаснут со стопом юнита name: он сам, за
// сокетом — служба того же имени (dbus.socket → dbus.service: служба
// требует свой сокет и останавливается с ним), за алиасом — настоящий юнит
func unitHosts(name string) []string {
	out := []string{name}
	if base, ok := strings.CutSuffix(name, ".socket"); ok {
		out = append(out, base+".service")
	}
	for _, n := range out {
		out = append(out, unitAliases()[n]...)
	}
	return out
}

// unitReason почему юнит u останавливать нельзя: вычисляется, шаблон или
// {…}, цель или корневой срез, сеанс logind, юнит сессии из hosts (и за
// сокетом или алиасом); "" — можно. Пустое имя — emptyUnitReason
func unitReason(u word, hosts map[string]string) string {
	name := unitName(u.text)
	switch {
	case !u.literal:
		return "юнит вычисляется при запуске, проверить его заранее нельзя"
	case strings.ContainsAny(name, "*?[{"):
		return "шаблон или {…} выбирает юниты при запуске, среди них может быть юнит этой сессии"
	case strings.HasSuffix(name, ".target") || name == "-.slice":
		return "с целью или корневым срезом остановятся связанные юниты, проверка их не сверяет"
	case sessionScopeRe().MatchString(name):
		return "сеанс logind: с ним завершатся процессы сеанса, как от loginctl terminate-session"
	}
	for _, n := range unitHosts(name) {
		switch {
		case hosts[n] == "":
		case n == name:
			return hosts[n]
		default:
			return "за ним " + n + ": " + hosts[n]
		}
	}
	return ""
}

// userManagerRe юнит менеджера пользователя в пути cgroup: user@1000.service
var userManagerRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^user@[0-9]+\.service$`) })

// sessionUnits юниты, в cgroup которых идут предки этой сессии и процессы,
// без которых падает сессия пользователя, — с причиной. user — юниты
// менеджера пользователя (после user@UID.service в пути), иначе системного.
// spare — имя процесса, которому рестарт не страшен: он не держит юнит,
// если не предок сессии
func (t *KillGuardTool) sessionUnits(procs []procInfo, user bool, spare string) map[string]string {
	out := map[string]string{}
	t.eachSessionCgroup(procs, spare, func(p procInfo, why, path string) {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		k := slices.IndexFunc(parts, userManagerRe().MatchString)
		units := parts
		if k >= 0 && user {
			units = parts[k+1:]
		} else if k >= 0 {
			units = parts[:k+1]
		} else if user {
			units = nil
		}
		for _, u := range units {
			if out[u] == "" {
				out[u] = fmt.Sprintf("в юните идёт %s (PID %d) — %s", p.comm, p.pid, why)
			}
		}
	})
	return out
}

// eachSessionCgroup вызывает fn для процессов, без которых падает сессия
// (предки этой сессии, рабочий стол — dangerous), с путём cgroup из
// /proc/PID/cgroup и причиной. spare — как у sessionUnits
func (t *KillGuardTool) eachSessionCgroup(procs []procInfo, spare string, fn func(p procInfo, why, path string)) {
	ancestors := t.ancestors(procs)
	for _, p := range procs {
		why := t.dangerous(p.pid, procs, ancestors)
		if why == "" || p.pid <= 1 || p.comm == spare && !ancestors[p.pid] {
			continue
		}
		data, err := t.procFS().ReadFile(filepath.Join(t.procRoot, fmt.Sprint(p.pid), "cgroup"))
		if err != nil {
			t.Logger().Debug("cgroup не читается", "pid", p.pid, "error", err)
			continue
		}
		for line := range strings.Lines(string(data)) {
			_, path, _ := strings.Cut(strings.TrimSpace(line), "::")
			fn(p, why, path)
		}
	}
}

// portRe порт fuser: 8080/tcp, 8080,host,80/udp
var portRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9]*(,[^/]*)?/(tcp|udp)$`) })

// barePortRe порт без /tcp при fuser -n tcp: 8080, 8080,host,80
var barePortRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9]+(,.*)?$`) })

// fuserArgs разобранные аргументы fuser: -k, -m (вся файловая система),
// -n tcp|udp (имена — порты) и имена
type fuserArgs struct {
	kill, mount, ports bool
	names              []word
}

// parseFuserArgs разбирает опции fuser; -SIGNAL (-TERM, -9) — сигнал
func parseFuserArgs(args []word) fuserArgs {
	var fa fuserArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a.text == "--kill":
			fa.kill = true
		case a.text == "--mount" || a.text == "--ismountpoint":
			fa.mount = true
		case a.text == "--namespace":
			fa.ports = isPortSpace(optionValue(args, &i, "").text)
		case a.text == "-" || strings.HasPrefix(a.text, "--") || len(a.text) > 1 && a.text[0] == '-' && signalNameRe().MatchString(a.text[1:]):
		case len(a.text) > 1 && a.text[0] == '-':
			fa.shortOptions(args, &i)
		default:
			fa.names = append(fa.names, a)
		}
	}
	return fa
}

// shortOptions связка коротких опций fuser: -k, -m, -M, -n со значением
func (fa *fuserArgs) shortOptions(args []word, i *int) {
	a := args[*i].text
	for k := 1; k < len(a); k++ {
		switch a[k] {
		case 'k':
			fa.kill = true
		case 'm', 'M':
			fa.mount = true
		case 'n':
			fa.ports = isPortSpace(optionValue(args, i, a[k+1:]).text)
			return
		}
	}
}

// isPortSpace пространство имён fuser -n, где имена — порты
func isPortSpace(space string) bool { return space == "tcp" || space == "udp" }

// fuserReason fuser -k шлёт сигнал всем, кто держит файл, каталог или
// терминал (оболочка в каталоге, claude с открытым журналом, терминал на
// pts), с -m — всем на файловой системе. Порт (8080/tcp) слушает сервер,
// которого просили остановить, — можно
func fuserReason(args []word, via string) string {
	fa := parseFuserArgs(args)
	switch {
	case !fa.kill:
		return ""
	case via != "":
		return "fuser -k через " + via + ": цели приходят из ввода, проверить их до запуска нельзя"
	case fa.mount:
		return "fuser -km шлёт сигнал всем процессам на файловой системе: оболочке, claude, терминалу"
	}
	for _, n := range fa.names {
		switch {
		case !n.literal:
			return fmt.Sprintf("fuser -k %s: цель вычисляется при запуске, проверить её заранее нельзя", n.text)
		case portRe().MatchString(n.text) || fa.ports && barePortRe().MatchString(n.text):
		default:
			return fmt.Sprintf("fuser -k %s шлёт сигнал всем, кто держит файл, каталог или терминал (оболочка в каталоге, claude, терминал на pts): найди PID через fuser -v %s или ss -ltnp, проверь его и останови свой через pstop PID (осиротевший свой из прошлого вызова — попробуй pstop --own-unit PID); отказал — сигнал не шли", n.text, n.text)
		}
	}
	return ""
}

// skillReason skill выбирает процессы по терминалу, пользователю или
// команде (skill -9 -u aisee — все сессии): справка, список сигналов и
// -n (только показать) никого не трогают
func skillReason(args []word) string {
	if len(args) == 0 || slices.ContainsFunc(args, func(a word) bool {
		return slices.Contains([]string{"-l", "-L", "-V", "-h", "-n", "--list", "--table", "--help", "--version", "--no-action"}, a.text)
	}) {
		return ""
	}
	return "skill выбирает процессы по терминалу, пользователю или команде (skill -9 -u $USER гасит все сессии): проверка его не разбирает"
}

// tmuxReason tmux kill-server гасит все сессии tmux на сокете, kill-session,
// kill-window и kill-pane без -t — текущую (вне tmux — последнюю), с -a —
// все, кроме неё: сессия Claude может быть среди них. Свой сервер (-L, -S
// в глобальных опциях, кроме сервера по умолчанию) и цель литералом (-t
// name) — можно
func tmuxReason(args []word) string {
	i, own := tmuxGlobalOptions(args)
	if own {
		return ""
	}
	var segment []word
	for _, a := range append(tmuxWords(args[i:]), word{text: ";", literal: true}) {
		if a.text != ";" {
			segment = append(segment, a)
			continue
		}
		if reason := tmuxCommandReason(segment); reason != "" {
			return reason
		}
		segment = nil
	}
	return ""
}

// tmuxGlobalOptions разбирает опции tmux до команды: i — первое слово
// команды, own — сервер не тот, где по умолчанию идут сессии. -c, -f, -L,
// -S, -T берут значение (остаток связки или следующее слово), прочие буквы
// и -- значения не берут; -S задаёт сокет и перекрывает -L, из нескольких
// -L действует последний. Сервер по
// умолчанию — -L default и сокет default в каталоге tmux-UID
// (/tmp/tmux-1000/default, "$TMUX_TMPDIR/tmux-$UID/default": у слова с $
// текст — исходник с кавычками)
func tmuxGlobalOptions(args []word) (int, bool) {
	label, path := "default", ""
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i].text, "-"); i++ {
		a := args[i].text
		k := strings.IndexAny(a, "cfLST")
		if k < 0 {
			continue
		}
		switch v := optionValue(args, &i, a[k+1:]).text; a[k] {
		case 'L':
			label = v
		case 'S':
			path = v
		}
	}
	if path != "" {
		return min(i, len(args)), !defaultTmuxSocket(unquoted(path))
	}
	return min(i, len(args)), label != "default"
}

// defaultTmuxSocket сокет сервера tmux по умолчанию: default в каталоге
// tmux-UID
func defaultTmuxSocket(path string) bool {
	p := filepath.Clean(path)
	return filepath.Base(p) == "default" && strings.HasPrefix(filepath.Base(filepath.Dir(p)), "tmux-")
}

// tmuxWords слова команд tmux с разделителями: слово, кончающееся на ;
// (kill-server\; в оболочке), tmux делит на слово без ; и разделитель
// команд, а \; на конце слова — литерал ;. Отдельное ; даёт пустое слово
// и разделитель: пустое слово цели не задаёт и команды не называет
func tmuxWords(args []word) []word {
	var out []word
	for _, a := range args {
		body, ok := strings.CutSuffix(a.text, ";")
		switch {
		case !ok:
			out = append(out, a)
		case strings.HasSuffix(body, `\`):
			out = append(out, word{text: strings.TrimSuffix(body, `\`) + ";", literal: a.literal})
		default:
			out = append(out, word{text: body, literal: a.literal}, word{text: ";", literal: true})
		}
	}
	return out
}

// tmuxKillCommands команды tmux, гасящие сервер, сессию, окно или панель
var tmuxKillCommands = sync.OnceValue(func() []string { return []string{"kill-server", "kill-session", "kill-window", "kill-pane"} })

// tmuxCommand полное имя команды tmux kill-*: tmux принимает и алиас
// (killw, killp), и однозначное начало имени (kill-ser, kill-ses, kill-p).
// Других команд на kill у tmux нет; прочее — как есть
func tmuxCommand(name string) string {
	switch name {
	case "killw":
		return "kill-window"
	case "killp":
		return "kill-pane"
	}
	var found []string
	for _, c := range tmuxKillCommands() {
		if strings.HasPrefix(c, name) {
			found = append(found, c)
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return name
}

// tmuxCommandReason одна команда tmux из цепочки через ;
func tmuxCommandReason(cmd []word) string {
	if len(cmd) == 0 {
		return ""
	}
	name := tmuxCommand(cmd[0].text)
	switch {
	case name == "kill-server":
		return "tmux kill-server гасит все сессии tmux, в том числе ту, где может идти Claude; свой сервер — tmux -L имя"
	case !slices.Contains(tmuxKillCommands(), name):
		return ""
	}
	target := false
	for i := 1; i < len(cmd); i++ {
		a := cmd[i].text
		switch {
		case a == "-t":
			v := optionValue(cmd, &i, "")
			if !v.literal {
				return fmt.Sprintf("tmux %s -t %s: цель вычисляется при запуске, проверить её заранее нельзя", name, v.text)
			}
			// пустая цель (-t '') у tmux — текущая
			target = v.text != ""
		case strings.HasPrefix(a, "-t"):
			target = cmd[i].literal
		case len(a) > 1 && a[0] == '-' && strings.Contains(a, "a"):
			return "tmux " + name + " -a гасит все, кроме текущей: среди них может быть сессия Claude"
		}
	}
	if !target {
		return "tmux " + name + " без -t гасит текущую (вне tmux — последнюю) сессию, окно или панель: это может быть сессия Claude; назови цель: -t имя"
	}
	return ""
}

// pythonNameRe интерпретатор python: python, python3, python3.12
var pythonNameRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^python[0-9.]*$`) })

// pyKillRe вызов os.kill или os.killpg с двумя аргументами (один уровень скобок в каждом)
var pyKillRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\bos\s*\.\s*(kill|killpg)\s*\(\s*((?:[^,()]|\([^()]*\))*?)\s*,\s*((?:[^,()]|\([^()]*\))*?)\s*\)`)
})

// pyIntRe целое литералом
var pyIntRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^-?[0-9]+$`) })

// pyKillWordRe упоминание os.kill или os.killpg в скрипте
var pyKillWordRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\bos\s*\.\s*kill(pg)?\b`) })

// pythonReason os.kill и os.killpg в скрипте python, который виден в
// команде (-c или here-doc и here-string на вход без файла скрипта): PID —
// по правилам kill (литерал чужого процесса — можно), killpg — группа,
// сигнал 0 — можно. Вызов, который не разобрать, — отказ
func (t *KillGuardTool) pythonReason(c shellcmd.Call, args []word, procs []procInfo) (string, bool) {
	for _, script := range pythonScripts(c, args) {
		calls := pyKillRe().FindAllStringSubmatch(script, -1)
		if len(calls) < len(pyKillWordRe().FindAllString(script, -1)) {
			return c.Name + ": os.kill в скрипте не разобрать (PID и сигнал — два простых аргумента), проверить цель нельзя", false
		}
		for _, m := range calls {
			if m[3] == "0" || m[1] == "kill" && m[2] == "os.getpid()" {
				// сигнал 0 или сигнал себе: python завершит только себя
				continue
			}
			if m[1] == "killpg" {
				return fmt.Sprintf("%s: os.killpg(%s, …) шлёт сигнал группе процессов целиком; кто в ней, проверка не сверяет", c.Name, m[2]), true
			}
			pid := word{text: m[2], literal: pyIntRe().MatchString(m[2])}
			if reason, group := t.checkKill([]word{{text: "--", literal: true}, pid}, procs); reason != "" {
				return fmt.Sprintf("%s: os.kill(%s, …): %s", c.Name, m[2], reason), group
			}
		}
	}
	return "", false
}

// pythonScripts тексты, которые python исполнит как скрипт: значение -c,
// а без файла скрипта и модуля (-m) — тело here-doc и here-string на вход
func pythonScripts(c shellcmd.Call, args []word) []string {
	var scripts []string
	file := false
	for i := 0; i < len(args); i++ {
		switch a := args[i].text; {
		case a == "-c":
			scripts = append(scripts, optionValue(args, &i, "").text)
			i = len(args)
		case a == "-m" || a == "-W" || a == "-X":
			// модуль или файл запускает свой код, а у -W, -X значение
			i++
			file = file || a == "-m"
		case a == "-":
		case strings.HasPrefix(a, "-"):
		default:
			file = true
			i = len(args)
		}
	}
	if !file {
		for _, r := range c.Redirs {
			switch {
			case r.Op == "<<" || r.Op == "<<-":
				scripts = append(scripts, r.Body)
			case r.Op == "<<<":
				scripts = append(scripts, r.Target)
			}
		}
	}
	return scripts
}

// shownUnit имя юнита в причине отказа: пустое — кавычками
func shownUnit(name string) string {
	if name == "" {
		return `""`
	}
	return name
}
