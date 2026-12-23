package tools

import (
	"slices"
	"strings"
	"testing"
)

// Подсказка к systemctl без юнита (выход менеджера, выключение, смена цели)
// — по смыслу команды, без подсказки про юнит. Текст каждой команды —
// TestKillGuardEndTexts
func TestKillGuardGaps6EndHint(t *testing.T) {
	for _, tc := range []struct{ command, hint string }{
		{`systemctl --user exit`, systemctlEndHint("systemctl --user", "exit")},
		{`systemctl --user isolate default.target`, systemctlEndHint("systemctl --user", "isolate")},
		{`sudo systemctl isolate rescue.target`, systemctlEndHint("systemctl", "isolate")},
		{`sudo systemctl rescue`, systemctlEndHint("systemctl", "rescue")},
		{`sudo systemctl poweroff`, systemctlEndHint("systemctl", "poweroff")},
		{`systemctl reboot`, systemctlEndHint("systemctl", "reboot")},
	} {
		got := validateKill(t, tc.command).Suggestions
		if !slices.Contains(got, tc.hint) || strings.Contains(strings.Join(got, "\n"), "status юнит") {
			t.Errorf("%s: ждали только подсказку %q, получили %q", tc.command, tc.hint, got)
		}
	}
}
