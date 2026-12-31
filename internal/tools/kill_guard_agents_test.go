package tools

import (
	"slices"
	"strings"
	"testing"
)

// stop/kill/restart/freeze юнита
// другого агента через systemctl — отказ. Своя сессия — agent-x-1.scope
// (в нём claude), чужая — agent-y-2.scope
func TestKillGuardForeignUnitsBlock(t *testing.T) {
	var commands []string
	for _, unit := range []string{"agent-y-2.scope", "worker-x.service", "graft-heavy-x.scope", "run-x.service"} {
		for _, verb := range []string{"stop", "kill", "restart", "freeze", "try-restart", "kill -s 9"} {
			commands = append(commands, "systemctl --user "+verb+" "+unit)
		}
	}
	commands = append(commands,
		// имя без типа systemctl дополняет .service; прочие типы run-*
		`systemctl --user stop worker-job-1111-1111-audit-thunk`,
		`systemctl --user stop run-u123`,
		`systemctl --user stop run-sleep.scope`,
		`systemctl --user stop run-r0123abcd.timer`,
		`systemctl --user stop agent-shop-master-1331786-r1.scope worker-x.service`,
		`sudo systemctl stop run-u5.service`,
		`systemctl --user --now disable worker-x.service`,
		// юнит из переменной, ввода, шаблоном
		`systemctl --user stop "$W"`,
		`systemctl --user stop 'worker-*'`,
		`systemctl --user kill 'agent-*.scope'`,
		`systemctl --user stop graft-heavy-{1,2}.scope`,
		`echo worker-x.service | xargs systemctl --user stop`,
	)
	for _, command := range commands {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Своя пустышка вне этих имён, сигнал 0, чтение — пропуск
func TestKillGuardForeignUnitsAllow(t *testing.T) {
	for _, command := range []string{
		`systemctl --user stop asg-dummy-kill.service`,
		`systemctl --user restart asg-dummy-kill`,
		// сигнал 0 лишь проверяет, жив ли процесс
		`systemctl --user kill -s 0 worker-x.service`,
		`systemctl --user kill --signal=0 agent-y-2.scope`,
		// чтение
		`systemctl --user status worker-x.service`,
		`systemctl --user status agent-y-2.scope graft-heavy-x.scope run-x.service`,
		`systemctl --user show -p MainPID worker-x.service`,
		`systemctl --user is-active agent-y-2.scope`,
		`systemctl --user list-units 'worker-*' 'agent-*'`,
		`journalctl --user -u worker-x.service`,
		// запуск — не остановка; похожие имена другого вида
		`systemctl --user start worker-x.service`,
		`systemctl --user stop agent-y-2.service`,
		`systemctl --user stop run-docker-netns-x.mount`,
		`systemctl --user stop myworker-x.service`,
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

// systemd-run с любыми опциями, если внутри kill, pkill, killall или
// podman rm/stop/kill — отказ, и через sh -c и обёртки. PID 455274
// (opencode) без systemd-run убить можно — отказ только из-за systemd-run
func TestKillGuardSystemdRunSignalBlocks(t *testing.T) {
	for _, command := range []string{
		`systemd-run --user kill 1`,
		`systemd-run --user kill 455274`,
		`systemd-run --user --scope bash -c "kill -9 455274"`,
		`systemd-run --user --unit=x -p MemoryMax=1G killall sleep`,
		`systemd-run --user -- env timeout 5 /usr/bin/kill 455274`,
		`sudo systemd-run -q bash -c 'killall5 -15'`,
		`systemd-run --user --on-active=30 kill 455274`,
		`nice systemd-run --user pkill -f farm`,
		`systemd-run --user podman stop x`,
		`systemd-run --user podman rm -f x`,
		`systemd-run --user podman kill x`,
		`systemd-run --user podman restart x`,
		`systemd-run --user podman container stop x`,
		`systemd-run --user podman --log-level debug pod rm p`,
		`systemd-run --user podman pod --log-level debug rm p`,
		`systemd-run --user podman -rc lab stop box`,
		`systemd-run --user podman -- stop x`,
		`systemd-run --user podman -- --log-level info stop x`,
		`systemd-run --user podman container -- --log-level info stop x`,
		`systemd-run --user podman --noout stop x`,
		`systemd-run --user podman --trace stop x`,
		`systemd-run --user podman-remote stop x`,
		// контейнер удалён в обход отказа ядра на podman rm -f
		`systemd-run --user --wait --quiet --unit orphan-rm-app podman rm -f -t 5 0123456789ab >/dev/null 2>&1; echo rc=$?; podman ps -a --filter id=0123456789ab --format '{{.ID}} {{.State}}'; kill -0 455274 2>&1 | cut -c1-60; date '+%H:%M:%S'`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

func TestKillGuardSystemdRunSignalAllows(t *testing.T) {
	for _, command := range []string{
		`systemd-run --user sleep 1`,
		`systemd-run --user --scope make test`,
		`systemd-run --user sh -c 'echo kill'`,
		`systemd-run --user podman ps`,
		`systemd-run --user podman run --rm alpine true`,
		`systemd-run --user podman logs kill`,
		`systemd-run --user --scope podman stop x`,
		`kill 455274`,
		`podman stop x`,
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

// Отказ называет, чей юнит; у бойца подсказка — worker stop
func TestKillGuardForeignUnitTexts(t *testing.T) {
	for _, tc := range []struct{ command, reason, hint string }{
		{`systemctl --user stop worker-x.service`, "systemctl --user stop worker-x.service: юнит бойца", "Бойца снимает его мастер: worker stop"},
		{`systemctl --user kill agent-y-2.scope`, "systemctl --user kill agent-y-2.scope: юнит другого агента", "Чужой юнит гасит его хозяин"},
		{`systemctl --user freeze graft-heavy-x.scope`, "тяжёлая команда graft другого агента", "Чужой юнит гасит его хозяин"},
		{`systemctl --user restart run-x.service`, "юнит systemd-run без имени", "Чужой юнит гасит его хозяин"},
		{`systemd-run --user kill 1`, "systemd-run запускает kill потомком systemd", "Без systemd-run: найди PID"},
		{`systemd-run --user podman stop x`, "systemd-run запускает podman stop потомком systemd", "Без systemd-run: найди PID"},
	} {
		r := validateKill(t, tc.command)
		if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), tc.reason) || !slices.ContainsFunc(r.Suggestions, func(h string) bool { return strings.HasPrefix(h, tc.hint) }) {
			t.Errorf("%s: ждали отказ с «%s» и подсказкой «%s», получили %v %q", tc.command, tc.reason, tc.hint, r.IsValid, r.Suggestions)
		}
		// боец чужого мастера: путь назван, чтобы агент не уходил в сигналы по PID
		if strings.HasPrefix(tc.hint, "Бойца снимает") && !strings.Contains(strings.Join(r.Suggestions, "\n"), "worker stop --other-master <id> по слову пользователя") {
			t.Errorf("%s: подсказка без пути для бойца чужого мастера: %q", tc.command, r.Suggestions)
		}
	}
	// своя сессия — прежняя причина: в юните идёт claude
	r := validateKill(t, `systemctl --user stop agent-x-1.scope`)
	if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), "в юните идёт claude") {
		t.Errorf("свой agent-x-1.scope: ждали прежний отказ, получили %v %q", r.IsValid, r.Suggestions)
	}
}

// Команда под systemd-run, которую
// до запуска не видно (имя или скрипт sh -c из переменной или подстановки),
// — отказ, как юнит из переменной
func TestKillGuardSystemdRunHiddenBlocks(t *testing.T) {
	for _, command := range []string{
		`systemd-run --user sh -c "$CMD"`,
		`systemd-run --user "$X" 455274`,
		`systemd-run --user $X 455274`,
		`systemd-run --user ${X} 455274`,
		`systemd-run --user --scope bash -c "$(cat script)"`,
		"systemd-run --user sh -c `cat script`",
		`systemd-run --user sh -c 'sh -c "$CMD"'`,
		`systemd-run --user sh -c '$X 455274'`,
		`systemd-run --user env "$X" 455274`,
		`sudo systemd-run "$X" 455274`,
		// скрипт — одна подстановка
		`systemd-run --user sh -c "${CMD:-kill 455274}"`,
		`systemd-run --user sh -c ${CMD}`,
		`systemd-run --user bash -lc "$CMD"`,
		`systemd-run --user eval "$CMD"`,
		// подстановка на месте имени команды в скрипте — правило имени
		`systemd-run --user sh -c "make && $X"`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Видимые имя и скрипт под systemd-run — пропуск
func TestKillGuardSystemdRunVisibleAllows(t *testing.T) {
	for _, command := range []string{
		`systemd-run --user sh -c 'make -C "$DIR"'`,
		`systemd-run --user "$(go env GOPATH)/bin/tool" 1`,
		`systemd-run --user "$HOME/bin/tool" 1`,
		`systemd-run --user --scope -p MemoryMax=4G go test ./...`,
		// подстановка только в аргументах скрипта — команды видны
		`systemd-run --user sh -c "cd $DIR && make"`,
		`systemd-run --user sh -c "make -C $DIR"`,
		`systemd-run --user bash -c "go test ./... > $LOG 2>&1"`,
		`systemd-run --user sh -c "echo $HOME"`,
		`systemd-run --user sh -c "make -j$(nproc)"`,
		`DIR=/x; systemd-run --user sh -c "cd $DIR && make"`,
		`systemd-run --user sh -c "$HOME/bin/tool"`,
		`systemd-run --user -E DIR="$DIR" sh -c 'make -C "$DIR"'`,
		`systemd-run --user --working-directory="$DIR" make`,
		// файл скрипта и ввод агента — вне проверки
		`systemd-run --user bash script.sh`,
		`systemd-run --user -t bash`,
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

func TestKillGuardSystemdRunHiddenTexts(t *testing.T) {
	for _, tc := range []struct{ command, reason string }{
		{`systemd-run --user "$X" 455274`, "systemd-run запускает команду, имя которой вычисляется при запуске"},
		{`systemd-run --user sh -c "$CMD"`, "systemd-run запускает sh со скриптом из одной подстановки"},
	} {
		r := validateKill(t, tc.command)
		if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), tc.reason) || !slices.Contains(r.Suggestions, systemdRunHiddenHint) {
			t.Errorf("%s: ждали отказ с «%s» и подсказкой, получили %v %q", tc.command, tc.reason, r.IsValid, r.Suggestions)
		}
	}
}
