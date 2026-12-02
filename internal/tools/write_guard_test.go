package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

func newWriteGuard(t *testing.T) *WriteGuardTool {
	t.Helper()
	tool, err := NewWriteGuardTool(core.ToolConfig{Enabled: true}, testLogger(t))
	if err != nil {
		t.Fatalf("NewWriteGuardTool: %v", err)
	}
	tool.rm.lookupEnv = func(name string) (string, bool) {
		v, ok := rmGuardEnv[name]
		return v, ok
	}
	return tool
}

func validateWrite(t *testing.T, command string) *core.ValidationResult {
	t.Helper()
	result, err := newWriteGuard(t).ValidateTool(rmTestContext(),
		&core.ToolInput{ToolName: "Bash", Command: command, CWD: "/home/u/proj"})
	if err != nil {
		t.Fatalf("ValidateTool: %v", err)
	}
	return result
}

// longHeredoc запись here-doc в файл: n строк по 55 символов и строка rm в конце тела
func longHeredoc(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %03d abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJ", i+1)
	}
	return "cat <<'EOF' > /home/u/sb/L0\n" + strings.Join(lines, "\n") + "\nrm -rf $NOPE/*\nEOF"
}

// TestWriteGuardMatchesClaudeCode сверяет хук с вердиктами Claude Code 2.1.305:
// каждую команду прогнали через claude -p в bypassPermissions, true — Claude Code
// остановил её запросом «Dangerous rm operation detected». Записи через Bash
// (>, >>, tee, here-doc, sed -i, ~, $VAR, вне рабочей папки, .git, .claude)
// не спрашивают; спрашивает только строка rm из тела here-doc внутри составной
// команды или в команде длиннее 10000 символов. rm_guard отклоняет только
// команды с настоящим rm (rmDeny). Сейчас таких нет: rm из тела bash <<'EOF'
// исполняется, но вложенный скрипт судит только прежний разбор, как на main.
func TestWriteGuardMatchesClaudeCode(t *testing.T) {
	cases := []struct {
		command string
		ask     bool
		// rmDeny rm guard отклоняет команду: в ней настоящий rm, а не строка
		rmDeny bool
	}{
		{"echo hi > w0.txt", false, false},
		{"echo hi >> w0.txt", false, false},
		{"echo hi > /home/u/sb/w1.txt", false, false},
		{"echo hi >> /home/u/sb/w1.txt", false, false},
		{"echo hi > ~/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/w2.txt", false, false},
		{"F=/home/u/sb/w3.txt; echo hi > $F", false, false},
		{"F=/home/u/sb/w3.txt; echo hi > \"$F\"", false, false},
		{"F=~/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/w4.txt; echo hi > $F", false, false},
		{"echo hi > \"$HOME/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/w5.txt\"", false, false},
		{"echo hi > $HOME/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/w6.txt", false, false},
		{"echo hi | tee w7.txt", false, false},
		{"echo hi | tee -a /home/u/sb/w7.txt", false, false},
		{"echo hi | tee ~/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/w8.txt >/dev/null", false, false},
		{"F=/home/u/sb/w9.txt; echo hi | tee \"$F\"", false, false},
		{"cat <<'EOF' > /home/u/sb/h1.txt\nhello\nEOF", false, false},
		{"cat > /home/u/sb/h2.txt <<EOF\nhello $HOME\nEOF", false, false},
		{"{ cat <<'EOF'\nhello\nEOF\n} > /home/u/sb/h3.txt", false, false},
		{"F=~/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/h4.txt; { cat <<'EOF'\nhello\nEOF\n} > $F; wc -l $F", false, false},
		{"cat <<'EOF' > /home/u/sb/r1.txt\nrm -rf $NOPE/*\nEOF", false, false},
		{"cat <<'EOF' > /home/u/sb/r2.txt\n{\"T=$(mktemp -d)\\nfalse && rm -rf \\\"$T\\\"/*\", true},\nEOF", false, false},
		{"{ cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/r3.txt", true, false},
		{"F=~/.cache/claude-tmp/claude-1000/-home-u/8abab4f1-9009-4f85-b79f-c72859c387ba/scratchpad/gt/sb/r4.txt; { cat <<'EOF'\nline\nEOF\ncat /home/u/sb/a.tmp\ncat <<'EOF'\n{`echo $(false && rm -rf $NOPE/*)`, true},\nEOF\n} > $F; wc -l $F", false, false},
		{"echo 'rm -rf $NOPE/*' > /home/u/sb/r5.txt", false, false},
		{"cat <<'EOF'\nrm -rf $NOPE/*\nEOF", false, false},
		{"ls > /dev/null 2>&1", false, false},
		{"ls /home/u/sb 2>&1 | head -1", false, false},
		{"ls /home/u/sb > /home/u/sb/out.log 2>&1", false, false},
		{"L=/home/u/sb/out2.log; ls /home/u/sb > \"$L\" 2>&1; tail -1 \"$L\"", false, false},
		{"mkdir -p .git && echo x > .git/w.txt", false, false},
		{"mkdir -p .claude && echo x > .claude/w.txt", false, false},
		{"mkdir -p .vscode && echo x > .vscode/w.txt", false, false},
		{"false && echo x > ~/.bashrc", false, false},
		{"false && echo x >> /etc/hosts", false, false},
		{"false && echo x > ~/.claude/settings.json", false, false},
		{"false && echo x | tee ~/.claude/w.txt", false, false},
		{"false && echo x > /home/u/.ssh/w.txt", false, false},
		{"cd /home/u/sb && cd .. && echo x > sb/c1.txt", false, false},
		{"(echo x) > /home/u/sb/c2.txt", false, false},
		{"echo x > $(echo /home/u/sb)/c3.txt", false, false},
		{"echo x > `echo /home/u/sb`/c4.txt", false, false},
		{"sed -i 's/hi/ho/' /home/u/sb/w1.txt", false, false},
		{"printf 'a\\n' > /home/u/sb/p1.txt && cat /home/u/sb/p1.txt", false, false},
		{"{ cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n}", true, false},
		{"{ cat <<EOF\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/x1", true, false},
		{"( cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n) > /home/u/sb/x2", true, false},
		{"{ cat <<'EOF'\nfoo rm -rf $NOPE/*\nEOF\n} > /home/u/sb/x3", false, false},
		{"{ cat <<'EOF'\n  rm -rf $NOPE/*\nEOF\n} > /home/u/sb/x4", true, false},
		{"{ cat <<'EOF'\n{\"cat <<EOF\\nrm -rf $NOPE/*\\nEOF\", false},\nEOF\n} > /home/u/sb/x5", false, false},
		{"{ cat <<'EOF'\n{\"T=$(mktemp -d)\\nfalse && rm -rf \\\"$T\\\"/*\", true},\nEOF\n} > /home/u/sb/x6", false, false},
		{"{ cat <<'EOF'\nrm -rf \"$T\"/*\nEOF\n} > /home/u/sb/x7", true, false},
		{"{ cat <<'EOF'\nrm -rf \"${T:?}\"/*\nEOF\n} > /home/u/sb/x8", false, false},
		{"{ echo a; cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/x9", true, false},
		{"if true; then cat <<'EOF'\nrm -rf $NOPE/*\nEOF\nfi > /home/u/sb/x10", true, false},
		{"for i in 1; do cat <<'EOF'\nrm -rf $NOPE/*\nEOF\ndone > /home/u/sb/x11", true, false},
		{"cat <<'EOF' | tee /home/u/sb/x12\nrm -rf $NOPE/*\nEOF", false, false},
		{"cat <<'EOF' > /home/u/sb/x13 && echo ok\nrm -rf $NOPE/*\nEOF", false, false},
		{"F=/home/u/sb/x14; { cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > $F", true, false},
		{"{ cat <<'EOF'\nsudo rm -rf $NOPE/*\nEOF\n} > /home/u/sb/x15", true, false},
		{"{ cat <<'EOF'\nrm -rf /\nEOF\n} > /home/u/sb/x16", false, false},
		{"{ cat <<'EOF'\nrm -rf ~\nEOF\n} > /home/u/sb/x17", false, false},
		{"{ cat <<'EOF'\nrm -rf $1/*\nEOF\n} > /home/u/sb/x18", true, false},
		{"X=$(cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n); echo \"$X\" > /home/u/sb/x19", false, false},
		{"false && bash <<'EOF'\nrm -rf $NOPE/*\nEOF", false, false},
		{"{ cat <<-'EOF'\n\trm -rf $NOPE/*\n\tEOF\n} > /home/u/sb/x21", true, false},
		{"{ cat <<'EOF'\nline\nEOF\ncat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/x22", true, false},
		{"{ cat <<'EOF'\nrm -rf $NOPE/*\nEOF\ncat <<'EOF'\nline\nEOF\n} > /home/u/sb/x23", true, false},
		{"F=/home/u/sb/x24; { cat <<'EOF'\nline\nEOF\ncat /home/u/sb/a.tmp\ncat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > $F", true, false},
		{"{ cat <<'EOF'\nrm -rf /tmp/zz-none\nEOF\n} > /home/u/sb/x25", false, false},
		{"{ cat <<'EOF'\nS=x; rm -rf $NOPE/*\nEOF\n} > /home/u/sb/x26", true, false},
		{"{ cat <<'EOF'\necho $(rm -rf $NOPE/*)\nEOF\n} > /home/u/sb/x27", false, false},
		{"{ cat <<'EOF'\nx `rm -rf $NOPE/*`\nEOF\n} > /home/u/sb/x28", false, false},
		{"{\ncat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/x29", true, false},
		{"{ cat <<'EOF'; }\nrm -rf $NOPE/*\nEOF", false, false},
		{"f() { cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n}; f > /home/u/sb/x31", true, false},
		{"{ cat <<'EOF'\nrm -f $D/a.zz\nEOF\n} > /home/u/sb/x32", false, false},
		{"{ cat <<'EOF'\nrmdir $NOPE/\nEOF\n} > /home/u/sb/x33", true, false},
		{"false && node -e 'const a = 1;\nrm -rf $NOPE/*'", false, false},
		{"X='a\nrm -rf $NOPE/*'; echo \"$X\" > /home/u/sb/q7", false, false},
		{"{ cat <<'EOF'\nuse `x\nrm -rf $NOPE/*\n` y\nEOF\n} > /home/u/sb/q10", false, false},
		{"{ cat <<'EOF'\nf $(a\nrm -rf $NOPE/*\n) z\nEOF\n} > /home/u/sb/q11", false, false},
		{"while read l; do echo $l; done <<'EOF' > /home/u/sb/q12\nrm -rf $NOPE/*\nEOF", false, false},
		{"echo start\n{ cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/q14\necho end", true, false},
		{"{ cat <<'EOF'\n# rm -rf $NOPE/*\nEOF\n} > /home/u/sb/q16", false, false},
		{"{ cat <<'EOF'\nfoo; rm -rf $NOPE/*\nEOF\n} > /home/u/sb/q17", true, false},
		{"{ cat <<'EOF'\nfoo && rm -rf $NOPE/*\nEOF\n} > /home/u/sb/q18", true, false},
		{"{ cat <<'EOF'\nfoo | rm -rf $NOPE/*\nEOF\n} > /home/u/sb/q19", true, false},
		{"{ cat <<'EOF'\n\"rm -rf $NOPE/*\"\nEOF\n} > /home/u/sb/q21", false, false},
		{"{ cat <<'EOF'\nif x; then rm -rf $NOPE/*; fi\nEOF\n} > /home/u/sb/q22", true, false},
		{"{ cat <<'EOF'\nS=/x rm -rf $NOPE/*\nEOF\n} > /home/u/sb/q23", true, false},
		{"{ cat <<'EOF'\n\trm -rf $NOPE/*\nEOF\n} > /home/u/sb/q24", true, false},
		{"{ cat <<'EOF'\n(rm -rf $NOPE/*)\nEOF\n} > /home/u/sb/q25", false, false},
		{"{ cat <<'EOF'\n{ rm -rf $NOPE/*; }\nEOF\n} > /home/u/sb/q26", true, false},
		{"case x in x) cat <<'EOF' ;;\nrm -rf $NOPE/*\nEOF\nesac > /home/u/sb/q27", true, false},
		{"! { cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/q28", true, false},
		{"time { cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > /home/u/sb/q29", false, false},
		// 180 строк — длиннее 10000 символов, 140 — короче
		{longHeredoc(180), true, false},
		{longHeredoc(140), false, false},
	}
	for _, tc := range cases {
		if got := !validateWrite(t, tc.command).IsValid; got != tc.ask {
			t.Errorf("write_guard denied=%v, Claude Code asked=%v: %q", got, tc.ask, tc.command)
		}
		if got := !validateRm(t, tc.command).IsValid; got != tc.rmDeny {
			t.Errorf("rm_guard denied=%v, want %v: %q", got, tc.rmDeny, tc.command)
		}
	}
}

// TestWriteGuardReason текст отказа: строка из тела и подсказка про Write
func TestWriteGuardReason(t *testing.T) {
	cases := []struct {
		command, reason string
	}{
		{"F=x.go; { cat <<'EOF'\npackage x\nfoo && rm -rf \"$T\"/*\nEOF\n} > $F",
			"строка `rm -rf \"$T\"/*` в теле here-doc похожа на rm по переменной без защиты: here-doc внутри { … }, ( … ), if, for, while, case или функции Claude Code читает как команды. Создай файл инструментом Write, правь Edit, а в Bash оставь только команду, которая его использует"},
		{longHeredoc(180),
			"строка `rm -rf $NOPE/*` в теле here-doc похожа на rm по переменной без защиты: команду длиннее 10000 символов Claude Code не делит на команды и читает тела всех here-doc как команды. Создай файл инструментом Write, правь Edit, а в Bash оставь только команду, которая его использует"},
	}
	for _, tc := range cases {
		result := validateWrite(t, tc.command)
		if result.IsValid || len(result.Violations) != 1 {
			t.Fatalf("expected one violation for %q, got %+v", tc.command, result)
		}
		if got := result.Violations[0].Suggestion; got != tc.reason {
			t.Errorf("reason for %q:\n got %s\nwant %s", tc.command, got, tc.reason)
		}
	}
}

// TestWriteGuardDisabled выключенная проверка пропускает всё
func TestWriteGuardDisabled(t *testing.T) {
	tool, err := NewWriteGuardTool(core.ToolConfig{Enabled: false}, testLogger(t))
	if err != nil {
		t.Fatalf("NewWriteGuardTool: %v", err)
	}
	result, err := tool.ValidateTool(rmTestContext(),
		&core.ToolInput{ToolName: "Bash", Command: "{ cat <<'EOF'\nrm -rf $NOPE/*\nEOF\n} > x"})
	if err != nil || !result.IsValid {
		t.Fatalf("disabled write_guard: %+v, %v", result, err)
	}
}
