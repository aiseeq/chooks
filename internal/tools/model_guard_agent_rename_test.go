package tools

import (
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// Команда, которая ставит за именем читателя другую программу, снимает с него
// доверие; функции и alias с литеральным именем отклоняет и прежняя проверка (model-guard-hash-shadow-1222)
func TestModelGuardRenamedReaders(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-9-1\n")
	cases := []struct {
		command string
		valid   bool
	}{
		{`hash -p /usr/bin/tee head; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`builtin hash -p /usr/bin/tee head; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`hash -p /usr/bin/tee $N; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`hash -p "$HOME/bin/tool" head; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`hash -p/usr/bin/tee head; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`hash -p /usr/bin/tee cp; cp .claude/agents/x.md /tmp/y < /tmp/evil; claude -p hi`, false},
		{"alias sort=tee\nsort .claude/agents/x.md < /tmp/evil; claude -p hi", false},
		{"alias 'sort=tee'\nsort .claude/agents/x.md < /tmp/evil; claude -p hi", false},
		{"alias \"$N=tee\"\nsort .claude/agents/x.md < /tmp/evil; claude -p hi", false},
		{`enable -f /tmp/l.so head; head .claude/agents/x.md; claude -p hi`, false},
		{`head() { tee "$@"; }; head .claude/agents/x.md < /tmp/evil; claude -p hi`, false},
		{`git() { tee "$2"; }; git log .claude/agents/x.md < /tmp/evil; claude -p hi`, false},

		{`hash -r; head .claude/agents/x.md; claude -p hi`, true},
		{`hash -r head; head .claude/agents/x.md; claude -p hi`, true},
		{`hash -p /usr/bin/ls ll; head .claude/agents/x.md; claude -p hi`, true},
		{`hash -p "$HOME/bin/tool" tool; head .claude/agents/x.md; claude -p hi`, true},
		{`hash -p"$HOME/bin/tool" tool; head .claude/agents/x.md; claude -p hi`, true},
		{`hash -p $(which gsed) gsed; head .claude/agents/x.md; claude -p hi`, true},
		{`enable -f "$DIR/l.so" foo; head .claude/agents/x.md; claude -p hi`, true},
		{`cp .claude/agents/x.md /tmp/y; claude -p hi`, true},
		{`enable -n test; head .claude/agents/x.md; claude -p hi`, true},
		{`f() { echo hi; }; f; head .claude/agents/x.md; claude -p hi`, true},
	}
	for _, tc := range cases {
		result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command, CWD: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsValid != tc.valid {
			t.Errorf("valid = %v, want %v: %s\n%+v", result.IsValid, tc.valid, tc.command, result.Violations)
		}
	}
}
