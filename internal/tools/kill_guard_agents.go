package tools

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// Ядро (agent-signal-guard) не даёт агенту послать сигнал чужому процессу,
// но просьба к systemd идёт мимо него: юнит гасит или команду запускает сам
// systemd, и ядро не знает, кто попросил. Поэтому kill guard отказывает
// агенту в остановке юнитов других агентов и в сигналах из-под systemd-run

// agentUnits юниты, где идёт работа других агентов (имя с типом), — почему
// их не трогать. Своя сессия в agent-*.scope — юнит предка, его ловит
// unitReason раньше. run-* — юниты systemd-run без имени: служба, scope и
// таймер, путь, сокет при --on-*, --path-property, --socket-property;
// run-*.mount — точки монтирования под /run, не systemd-run
//
// Это образцы имён для запрета, а не разбор: с proc.ParseUnitName из akit они
// не совпадают в обе стороны. Запрет ловит и имена, которые разбор не узнаёт
// (worker-settle.service, agent-foo.scope, graft-heavy-x.scope, run-*), но не
// ловит worker-io-<pid>.scope и worker-<дерево>.<16 hex>.scope, которые
// разбор узнаёт
var agentUnits = sync.OnceValue(func() []struct {
	re     *regexp.Regexp
	reason string
	worker bool
} {
	return []struct {
		re     *regexp.Regexp
		reason string
		worker bool
	}{
		{regexp.MustCompile(`^agent-.+\.scope$`), "юнит другого агента (agents.slice/agent-*.scope): с ним гаснет его сессия Claude", false},
		{workerUnitRe(), "юнит бойца (worker-*.service): с ним гаснет его работа, а мастер не узнает почему", true},
		{regexp.MustCompile(`^graft-heavy-.+\.scope$`), "тяжёлая команда graft другого агента (graft-heavy-*.scope): гаснут его сборка или тесты", false},
		{regexp.MustCompile(`^run-.+\.(service|scope|timer|path|socket)$`), "юнит systemd-run без имени (run-*): в нём может идти работа другого агента", false},
	}
})

// workerUnitRe юнит бойца (worker run). По нему же actionUnitReason пропускает
// set-property с пределом IO или CPU
var workerUnitRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^worker-.+\.service$`) })

// throttleProperties свойства ресурсов, которые только замедляют юнит:
// процесс не останавливается и сигналов не получает. Память (MemoryMax,
// MemoryHigh) и TasksMax сюда не входят: низкий предел убивает процесс
// (OOM) или ломает его работу (fork не проходит)
var throttleProperties = sync.OnceValue(func() []string {
	return []string{
		"IOReadBandwidthMax", "IOWriteBandwidthMax", "IOReadIOPSMax", "IOWriteIOPSMax",
		"IOWeight", "StartupIOWeight", "IODeviceWeight", "IODeviceLatencyTargetSec",
		"CPUWeight", "StartupCPUWeight", "CPUQuota", "CPUQuotaPeriodSec", "AllowedCPUs", "StartupAllowedCPUs",
	}
})

// throttleOnly все свойства set-property — литералы Имя=значение из
// throttleProperties. Пустой список — нет
func throttleOnly(props []word) bool {
	if len(props) == 0 {
		return false
	}
	for _, p := range props {
		name, _, ok := strings.Cut(p.text, "=")
		if !p.literal || !ok || !slices.Contains(throttleProperties(), name) {
			return false
		}
	}
	return true
}

// agentUnitReason отказ на действие над юнитом другого агента: name — имя
// с типом (unitName). hint — подсказка: у бойца — worker stop
func agentUnitReason(_ string, name string) (reason, hint string) {
	for _, u := range agentUnits() {
		if !u.re.MatchString(name) {
			continue
		}
		if u.worker {
			return u.reason, "Бойца снимает его мастер: worker stop <id> (id — из worker status), worker сам погасит юнит; боец чужого мастера — worker stop --other-master <id> по слову пользователя, затем сообщи его мастеру"
		}
		return u.reason, "Чужой юнит гасит его хозяин; состояние: systemctl --user status " + name
	}
	return "", ""
}

// hiddenTail конец причины отказа на невидимую команду под systemd-run
const hiddenTail = ", а исполнит его потомок systemd, не агента — ядро (agent-signal-guard) его сигналы не сверяет"

// systemdRunHiddenHint подсказка к отказу на невидимую команду под
// systemd-run: служба окружение агента не наследует, значения передаются
// опциями
const systemdRunHiddenHint = "Назови команду под systemd-run литералом, а значения передай опциями: -E VAR=\"$VAR\" (окружение службы) и --working-directory=\"$DIR\": systemd-run --user -E DIR=\"$DIR\" sh -c 'make -C \"$DIR\"'"

// systemdRunValues опции systemd-run со значением (getopt systemd v259)
var systemdRunValues = sync.OnceValue(func() []string {
	return []string{
		"C", "H", "M", "E", "p", "u",
		"capsule", "unit", "description", "slice", "expand-environment", "host", "machine", "service-type", "uid", "gid",
		"nice", "setenv", "property", "on-active", "on-boot", "on-startup", "on-unit-active", "on-unit-inactive",
		"on-calendar", "timer-property", "path-property", "socket-property", "working-directory", "root-directory",
		"job-mode", "background", "json",
	}
})

// systemdRunOptions разбирает опции systemd-run до первого слова команды
// (start): scope — среди них --scope
func systemdRunOptions(args []string) (start int, scope bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return i + 1, scope
		case !strings.HasPrefix(a, "-"):
			return i, scope
		case strings.HasPrefix(a, "--"):
			scope = scope || a == "--scope"
			if slices.Contains(systemdRunValues(), a[2:]) {
				i++
			}
		case clusterTakesNext(a[1:], systemdRunValues()):
			i++
		}
	}
	return len(args), scope
}

// podmanValues глобальные опции podman со значением отдельным словом
var podmanValues = sync.OnceValue(func() []string {
	return []string{
		"c", "connection", "url", "identity", "config", "conmon", "cgroup-manager", "db-backend", "events-backend",
		"hooks-dir", "imagestore", "log-level", "module", "network-cmd-path", "network-config-dir", "out",
		"registries-conf", "root", "runroot", "runtime", "runtime-flag", "ssh", "storage-driver", "storage-opt",
		"tmpdir", "volumepath", "cni-config-dir",
	}
})

// podmanStopVerbs команды podman (и podman container, podman pod), которые
// гасят контейнер: restart сначала останавливает его (сигнал процессам)
var podmanStopVerbs = sync.OnceValue(func() []string { return []string{"rm", "stop", "kill", "restart"} })

// podmanStop — вызов podman останавливает или удаляет контейнер (pod):
// первая команда после глобальных опций, за container и pod — следующая
func podmanStop(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			continue
		case strings.HasPrefix(a, "-"):
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && slices.Contains(podmanValues(), name) {
				i++
			}
		case a == "container" || a == "pod":
		default:
			return a, slices.Contains(podmanStopVerbs(), a)
		}
	}
	return "", false
}

// signalCommand c шлёт сигнал или гасит контейнер: kill, pkill, killall,
// podman rm/stop/kill; name — как назвать её в причине
func signalCommand(c shellcmd.Call) (name string, ok bool) {
	switch {
	case slices.Contains(signalNames(), c.Name):
		return c.Name, true
	case c.Name == "podman" || c.Name == "podman-remote":
		verb, ok := podmanStop(c.Args)
		return c.Name + " " + verb, ok
	}
	return c.Name, false
}

// systemdRunSignalReason отказ на сигнал из-под systemd-run (в том числе
// через sh -c и обёртки, которые снимает разбор) и на podman rm/stop/kill:
// процесс, запущенный systemd-run, — потомок systemd, не агента, ядро его
// сигналы не сверяет, и он дотянется до чужих процессов и контейнеров. Отказ и на команду, которую до запуска не
// видно: имя из переменной или подстановки (путь с литеральным файлом —
// нет), скрипт из одной подстановки. --scope делает exec в своём процессе:
// сигнал сверит ядро. Вызов в скрипте ssh исполнится не здесь. calls — все
// вызовы команды: среди них ищется сам systemd-run
func systemdRunSignalReason(c shellcmd.Call, calls []shellcmd.Call) (reason, hint string) {
	k := slices.Index(c.Via, "systemd-run")
	if k < 0 || slices.Contains(c.Via, "ssh") {
		return "", ""
	}
	path, scope := "", false
	for i := range calls {
		if x := &calls[i]; x.Name == "systemd-run" && x.Raw == c.Raw && slices.Equal(x.Via, c.Via[:k]) {
			var start int
			if start, scope = systemdRunOptions(x.Args); start < len(x.Args) {
				path = substitutedPathName(shellcmd.Call{Raw: x.Args[start]})
			}
		}
	}
	script, _ := scriptArgs(c)
	name, signal := signalCommand(c)
	switch {
	case scope && signal:
	case signal:
		return "systemd-run запускает " + name + " потомком systemd, а не агента: ядро (agent-signal-guard) его сигналы не сверяет, и он дотянется до процессов других агентов",
			"Без systemd-run: найди PID (pgrep -a '[x]yz'); своего потомка останови pstop PID, осиротевшего своего из прошлого вызова попробуй pstop --own-unit PID; отказал — сигнал не шли. Юнит найди через systemctl --user list-units; podman stop имя — только если сам запустил контейнер; чужое не трогай, сообщи в ответе"
	case path == "" && (c.Name == "" || strings.ContainsAny(c.Name, "$`{}")):
		return "systemd-run запускает команду, имя которой вычисляется при запуске ($X, $(…), `…`): текст команды станет известен только при запуске" + hiddenTail, systemdRunHiddenHint
	case slices.ContainsFunc(script, wholeSubstitution):
		return "systemd-run запускает " + c.Name + " со скриптом из одной подстановки (sh -c \"$CMD\", $(…), `…`): текст станет известен только при запуске" + hiddenTail, systemdRunHiddenHint
	}
	return "", ""
}
