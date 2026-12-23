package tools

import (
	"slices"
	"strings"
	"testing"
)

// cgUser cgroup менеджера пользователя в дереве теста
const cgUser = `/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service`

// Редкие формы, гасящие сессию: запись в cgroupfs сессии и её срезов,
// KDE-служба из переменной, quit у Konsole, isolate
func TestKillGuardRareBlocks(t *testing.T) {
	for _, command := range []string{
		`echo 1 > ` + cgUser + `/agents.slice/agent-x-1.scope/cgroup.kill`,
		`echo 1 >> ` + cgUser + `/agents.slice/cgroup.freeze`,
		`echo 1M | tee ` + cgUser + `/session.slice/plasma-kwin_wayland.service/memory.max`,
		`echo 10 | sudo tee -a /sys/fs/cgroup/user.slice/user-1000.slice/pids.max`,
		`sh -c 'echo "50000 100000" > /sys/fs/cgroup/user.slice/cpu.max'`,
		`cp /tmp/one ` + cgUser + `/memory.high`,
		`dd if=/tmp/one of=` + cgUser + `/agents.slice/agent-x-1.scope/cgroup.kill`,
		`printf 1 > /sys/fs/cgroup/system.slice/sddm.service/cgroup.kill`,
		`echo 1 > ` + cgUser + `/agents.slice/agent-x-1.scope/../cgroup.kill`,

		`qdbus "$S" /Shutdown logout`,
		`qdbus $SVC /MainApplication quit`,
		`qdbus org.kde.konsole /MainApplication quit`,
		`qdbus org.kde.konsole-7438 /MainApplication quit`,

		`systemctl isolate emergency.target`,

		`$(npm bin)/kill -9 -1`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Соседи: cgroup без процессов сессии, чтение cgroupfs, запись на другой
// машине; systemd-run с командой; KDE-вызовы без выхода; путь с подстановкой каталога
// и литеральной программой ($(npm bin)/pm2 kill)
func TestKillGuardRareAllows(t *testing.T) {
	for _, command := range []string{
		`echo 1 > ` + cgUser + `/opencode.service/cgroup.kill`,
		`echo 1M > ` + cgUser + `/background.slice/run-sleep.scope/memory.max`,
		`cat ` + cgUser + `/agents.slice/agent-x-1.scope/memory.max`,
		`cat ` + cgUser + `/agents.slice/agent-x-1.scope/cgroup.procs > /tmp/procs`,
		`ssh host 'echo 1 > /sys/fs/cgroup/user.slice/cgroup.kill'`,

		`systemd-run --user -p MemoryMax=1G make`,
		`systemd-run --user --unit=x sleep 10`,

		`qdbus "$S" /MainApplication applicationName`,
		`qdbus org.kde.konsole-7438 /Sessions/1 title 0`,

		`systemctl status rescue.target`,
		`systemctl --user start rescue.target`,

		`cd /x && $(npm bin)/pm2 kill`,
		`"$(npm bin)/pm2" kill`,
		"`npm bin`/pm2 kill",
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

// Причина называет форму и что погаснет; подсказка — что делать вместо
func TestKillGuardRareTexts(t *testing.T) {
	for _, tc := range []struct{ command, reason, hint string }{
		{`echo 1 > ` + cgUser + `/agents.slice/agent-x-1.scope/cgroup.kill`, "cgroup.kill убивает все процессы cgroup и вложенных: в ней идёт claude (PID 2100)", "Cgroup и срезы сессии"},
		{`qdbus "$S" /Shutdown logout`, `qdbus "$S" logout: служба вычисляется при запуске`, kdeHint},
		{`qdbus org.kde.konsole /MainApplication quit`, "qdbus org.kde.konsole quit гасит рабочий стол или терминал", kdeHint},
	} {
		r := validateKill(t, tc.command)
		if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), tc.reason) || !slices.ContainsFunc(r.Suggestions, func(h string) bool { return strings.HasPrefix(h, tc.hint) }) {
			t.Errorf("%s: ждали отказ с «%s» и подсказкой «%s», получили %v %q", tc.command, tc.reason, tc.hint, r.IsValid, r.Suggestions)
		}
	}
}

// Запись, снимающая ограничение cgroup, — пропуск, если значение видно: max
// у лимитов, 0 у cgroup.freeze; cgroup.kill и невидимое значение — отказ.
func TestKillGuardRareRelease(t *testing.T) {
	const scope = cgUser + `/agents.slice/agent-x-1.scope`
	for _, tc := range []struct {
		command string
		allow   bool
	}{
		{`echo max > ` + scope + `/memory.max`, true},
		{`echo -n max > ` + scope + `/memory.high`, true},
		{`printf 'max\n' > ` + scope + `/pids.max`, true},
		{`echo "max 100000" > ` + scope + `/cpu.max`, true},
		{`echo max > ` + scope + `/cpu.max`, true},
		{`echo 0 > ` + scope + `/cgroup.freeze`, true},
		{`echo 0 > ` + scope + `/cgroup.kill`, false},
		{`echo max > ` + scope + `/cgroup.kill`, false},
		{`echo 1 > ` + scope + `/cgroup.freeze`, false},
		{`echo 0 > ` + scope + `/memory.max`, false},
		{`echo "$V" > ` + scope + `/memory.max`, false},
		{`echo max | tee ` + scope + `/memory.max`, false},
		{`cp /tmp/max ` + scope + `/memory.max`, false},
		{`echo "max 1 2" > ` + scope + `/cpu.max`, false},
	} {
		if r := validateKill(t, tc.command); r.IsValid != tc.allow {
			t.Errorf("%s: ждали пропуск %v, получили %v %v", tc.command, tc.allow, r.IsValid, r.Suggestions)
		}
	}
}
