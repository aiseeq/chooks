package tools

import (
	"slices"
	"strings"
	"testing"
)

// Формы systemctl и qdbus, гасящие сессию или рабочий стол. Юнит своей сессии —
// agent-x-1.scope (в нём claude), рабочего стола — plasma-kwin_wayland.service,
// системный — sddm.service и user@1000.service
func TestKillGuardSessionEndBlocks(t *testing.T) {
	for _, command := range []string{
		// set-property на юнит своей сессии или рабочего стола
		`systemctl --user set-property agent-x-1.scope MemoryMax=1M`,
		`systemctl --user set-property --runtime agent-x-1.scope MemoryMax=1M`,
		`systemctl --user set-property plasma-kwin_wayland.service CPUQuota=1%`,
		`systemctl --user set-property "$U" MemoryMax=1M`,
		// имя команды из подстановки: аргументы — разрушающий вызов
		"`echo systemctl` --user stop plasma-kwin_wayland.service",
		`$(echo loginctl) terminate-user aisee`,
		`$(echo systemctl) --user set-property agent-x-1.scope MemoryMax=1M`,
		// KDE: выход из сеанса, остановка панели и композитора
		`qdbus org.kde.Shutdown /Shutdown org.kde.Shutdown.logout`,
		`qdbus org.kde.Shutdown /Shutdown logoutAndReboot`,
		`qdbus org.kde.ksmserver /KSMServer logout 0 0 0`,
		`qdbus org.kde.ksmserver /KSMServer org.kde.KSMServerInterface.logout 0 0 0`,
		`qdbus org.kde.plasmashell /MainApplication quit`,
		`qdbus6 org.kde.KWin /MainApplication quit`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Соседи: запуск и свойства чужого юнита, чтение,
// вычисляемое имя с безопасными аргументами, прочие вызовы KDE
func TestKillGuardSessionEndAllows(t *testing.T) {
	for _, command := range []string{
		`systemctl --user start asg-dummy-kill.service`,
		`systemctl --user start default.target`,
		`systemctl --user status exit.target`,
		`systemctl --user cat shutdown.target`,
		`systemctl --user set-property asg-dummy-kill.service MemoryMax=1M`,
		`systemctl --user set-property opencode.service CPUWeight=50`,
		`systemctl --user show -p MemoryMax agent-x-1.scope`,
		`$(which systemctl) --user stop asg-dummy-kill.service`,
		`$X --user status plasma-kwin_wayland.service`,
		`qdbus org.kde.KWin /KWin reconfigure`,
		`qdbus org.kde.plasmashell /PlasmaShell org.kde.PlasmaShell.evaluateScript 'x'`,
		`qdbus org.kde.LogoutPrompt /LogoutPrompt promptLogout`,
		`qdbus org.kde.Solid.PowerManagement /org/kde/Solid/PowerManagement/Actions/SuspendSession suspendToRam`,
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

// Причина называет форму и что погаснет; подсказка — что делать вместо
func TestKillGuardSessionEndTexts(t *testing.T) {
	for _, tc := range []struct{ command, reason, hint string }{
		{`systemctl --user set-property agent-x-1.scope MemoryMax=1M`, "systemctl --user set-property agent-x-1.scope: в юните идёт claude (PID 2100)", "Свойства (лимит памяти, CPU) меняй у юнита без процессов сессии"},
		{`qdbus org.kde.Shutdown /Shutdown org.kde.Shutdown.logout`, "qdbus org.kde.Shutdown logout завершает сеанс KDE", kdeHint},
		{`qdbus org.kde.plasmashell /MainApplication quit`, "qdbus org.kde.plasmashell quit гасит рабочий стол", kdeHint},
	} {
		r := validateKill(t, tc.command)
		if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), tc.reason) || !slices.ContainsFunc(r.Suggestions, func(h string) bool { return strings.HasPrefix(h, tc.hint) }) {
			t.Errorf("%s: ждали отказ с «%s» и подсказкой «%s», получили %v %q", tc.command, tc.reason, tc.hint, r.IsValid, r.Suggestions)
		}
	}
}
