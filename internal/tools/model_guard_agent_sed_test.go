package tools

import (
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// TestModelGuardAgentSedReads — sed, который только печатает строки, читает
// определение агента; правка на месте, запись из скрипта и слова, по которым
// этого не установить, — отказ
func TestModelGuardAgentSedReads(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-9-1\n")
	cases := []struct {
		command string
		valid   bool
	}{
		// чтение файла агента рядом с вызовом claude
		{`sed -n 28,40p agents/codex.toml; ssh pc '~/.local/bin/claude --version'`, true},
		{`sed -n '1,5p' "agents/a.toml" /tmp/x; claude -p hi`, true},
		{`/usr/bin/sed -n 1p .claude/agents/x.md | head -5; claude -p hi`, true},
		{`cat .claude/agents/x.md | sed -n 1,5p; claude -p hi`, true},
		{`claude -p -- "$(sed -n 1,5p .claude/agents/x.md)"`, true},

		{`sed -i s/opus/fable/ agents/codex.toml; claude -p hi`, false},
		{`sed -i 28,40d agents/codex.toml; claude -p hi`, false},
		{`sed -n -i 28,40p agents/codex.toml; claude -p hi`, false},
		{`sed -ni 28,40p agents/codex.toml; claude -p hi`, false},
		{`sed -n 28,40p agents/codex.toml -i; claude -p hi`, false},
		{`sed --in-place=.bak 1d agents/codex.toml; claude -p hi`, false},
		{`sed --in 1d agents/codex.toml; claude -p hi`, false},
		{`sed \-i 1d agents/codex.toml; claude -p hi`, false},
		{`sed $'\x2di' 1d agents/codex.toml; claude -p hi`, false},
		{`sed "$X" 1d agents/codex.toml; claude -p hi`, false},
		{`sed -n 1p $X agents/codex.toml; claude -p hi`, false},
		{`sed -n 1p {-i,agents/codex.toml}; claude -p hi`, false},
		{`sed -n 1p * agents/codex.toml; claude -p hi`, false},
		// по ревью: тильда раскрывается в -i, глоб на месте скрипта исчезает
		{`HOME=-i; /usr/bin/sed -n ~ -e 1d agents/codex.toml; claude -p hi`, false},
		{`HOME=-i; sed -n 1p ~ agents/codex.toml; claude -p hi`, false},
		{`HOME=-i; sed -n 1p ~/x agents/codex.toml; claude -p hi`, false},
		// перевод $"…" из каталога сообщений меняет слово
		{`sed -n 1p $"x" agents/codex.toml; claude -p hi`, false},
		{`$"sed" -n 1p agents/codex.toml; claude -p hi`, false},
		{`sed -n $"1p" agents/codex.toml; claude -p hi`, false},
		{"GLOBIGNORE='/_probe_*/p'; shopt -s nullglob; /usr/bin/sed -n /_probe_*/p 'e touch agents/probe' <<< x; claude -p hi", false},
		{`sed -n 1p [-]i agents/codex.toml; claude -p hi`, false},
		{`sed -n 'w agents/codex.toml' /tmp/x; claude -p hi`, false},
		{`sed -n '1p;w agents/codex.toml' /tmp/x; claude -p hi`, false},
		{`sed -n '/a/w agents/codex.toml' /tmp/x; claude -p hi`, false},
		{`sed 's/a/b/w agents/codex.toml' /tmp/x; claude -p hi`, false},
		{`sed 's/.*/cp x &/e' agents/codex.toml; claude -p hi`, false},
		{`sed '1e cp /tmp/x agents/codex.toml' /tmp/y; claude -p hi`, false},
		{`sed -e 1p -e 'w agents/codex.toml' /tmp/x; claude -p hi`, false},
		{`sed -f /tmp/x.sed agents/codex.toml; claude -p hi`, false},
		{`sed agents/codex.toml; claude -p hi`, false},
		{`./sed -n 1p agents/codex.toml; claude -p hi`, false},
		{`sed -n 1p /tmp/x > agents/codex.toml; claude -p hi`, false},
		{`sed -n 1p agents/x.toml | tee agents/codex.toml; claude -p hi`, false},
		{`sed -n 1p agents/list | xargs sed -i 1d; claude -p hi`, false},
	}
	for _, c := range cases {
		t.Run(c.command, func(t *testing.T) {
			result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: c.command})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid != c.valid {
				t.Fatalf("пропуск = %v, ждали %v: %+v", result.IsValid, c.valid, result.Violations)
			}
		})
	}
}
