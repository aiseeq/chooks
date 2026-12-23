package tools

import (
	"slices"
	"strings"
	"testing"
)

// Вычисляемое имя, связанное со средством; последний из --user и --system
// выбирает менеджер
func TestKillGuardSessionEndReviewBlocks(t *testing.T) {
	for _, command := range []string{
		`export X=systemctl; $X --user stop plasma-kwin_wayland.service`,
		`X="sudo systemctl"; $X stop sddm.service`,
		`$(command -v systemctl) --user stop plasma-kwin_wayland.service`,

		`systemctl --user --system stop sddm.service`,
		`sudo systemctl --user --system stop user@1000.service`,
		`systemctl --global --user stop plasma-kwin_wayland.service`,
		`systemctl -M .host --user --system stop sddm.service`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Соседи: вычисляемое имя без связи со средством, менеджер по последнему
// флагу, чтение целей
func TestKillGuardSessionEndReviewAllows(t *testing.T) {
	for _, command := range []string{
		`ls ~/.claude/skills; "$ADB" reboot`,
		`ls ~/.claude/skills; $VAGRANT halt`,
		`ls ~/.claude/skills; "$CLI" exit`,
		`ls ~/.claude/skills; $(which grep) -r stop ''`,
		`systemctl --user status x; "$GAME" default`,

		`systemctl --user --system stop plasma-kwin_wayland.service`,
		`systemctl --system --user stop sddm.service`,

		`systemctl status runlevel0.target`,
		`systemctl --user cat systemd-exit.service`,
		`systemctl --user start systemd-tmpfiles-clean.service`,

		`qdbus org.kde.ksmserver /KSMServer isShuttingDown`,
	} {
		if r := validateKill(t, command); !r.IsValid {
			t.Errorf("не должно блокироваться: %s: %v", command, r.Suggestions)
		}
	}
}

// Менеджер systemctl — только из опций до -- и не из значений опций
// (-p --global, --message --user), --global менеджер не меняет
func TestKillGuardSessionEndOptionBlocks(t *testing.T) {
	for _, command := range []string{
		`systemctl --user stop plasma-kwin_wayland.service -- --global`,
		`systemctl --user stop plasma-kwin_wayland.service --global`,
		`systemctl --user stop -- plasma-kwin_wayland.service --global`,
		`systemctl --user kill agent-x-1.scope -- --global`,
		`systemctl --user disable --now plasma-kwin_wayland.service --global`,
		`systemctl --user --global disable --now plasma-kwin_wayland.service`,
		`systemctl --user -p --global stop plasma-kwin_wayland.service`,
		`systemctl --user stop plasma-kwin_wayland.service -p --global`,
		`systemctl --user --message --global stop plasma-kwin_wayland.service`,
		`systemctl --user -P --global kill agent-x-1.scope`,
		`systemctl --user --property=x stop plasma-kwin_wayland.service --property --global`,
		`systemctl --user -p --system stop plasma-kwin_wayland.service`,
		`systemctl --user stop -- plasma-kwin_wayland.service --system`,
		`systemctl -p --user stop sddm.service`,
		`systemctl --user --system stop sddm.service`,
	} {
		if validateKill(t, command).IsValid {
			t.Errorf("должно блокироваться: %s", command)
		}
	}
}

// Причина называет форму и что погаснет; подсказка — что делать вместо
func TestKillGuardSessionEndReviewTexts(t *testing.T) {
	for _, tc := range []struct{ command, reason, hint string }{
		{`export X=systemctl; $X --user stop plasma-kwin_wayland.service`, "systemctl --user stop plasma-kwin_wayland.service: в юните идёт kwin_wayland (PID 3500)", "Останавливай юнит"},
	} {
		r := validateKill(t, tc.command)
		if r.IsValid || !strings.Contains(strings.Join(r.Suggestions, "\n"), tc.reason) || !slices.ContainsFunc(r.Suggestions, func(h string) bool { return strings.HasPrefix(h, tc.hint) }) {
			t.Errorf("%s: ждали отказ с «%s» и подсказкой «%s», получили %v %q", tc.command, tc.reason, tc.hint, r.IsValid, r.Suggestions)
		}
	}
}
