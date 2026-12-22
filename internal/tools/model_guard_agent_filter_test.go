package tools

import (
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// Фильтры, которые пишут только в stdout, не делают чтение агентов записью
// (agent-def-grep-pattern-1222); их пишущие формы — по-прежнему отказ
func TestModelGuardAgentFilters(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-9-1\n")
	cases := []struct {
		command string
		valid   bool
	}{
		// команда из тикета
		{`cl --cl-ls 2>&1 | head -40; ls manifest | grep -v '^.claude' | tr '\n' ' '`, true},
		{`ls .claude/agents | sort | uniq -c | sort -rn | head -5; claude -p hi`, true},
		{`sort -t: -k2,2 -u .claude/agents/x.md; claude -p hi`, true},
		{`grep -h model .claude/agents/x.md | nl | tac | rev | fold -w 80; claude -p hi`, true},
		{`paste .claude/agents/x.md /tmp/y | column -t; claude -p hi`, true},
		{`comm -3 .claude/agents/x.md /tmp/y; claude -p hi`, true},

		{`ls manifest | grep -v '^.claude' | tr '\n' ' ' > agents/x.md; claude -p hi`, false},
		{`echo .claude/agents/x.md | tr a a | xargs touch; claude -p hi`, false},
		{`echo .claude/agents/x.md | sort | xargs cp /tmp/x; claude -p hi`, false},
		{`sort -o .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort -uo .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort '-o' .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort \-o .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort $'\x2do' .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort /tmp/x -o.claude/agents/x.md; claude -p hi`, false},
		{`sort --output=.claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort --o .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`sort --compress-program=/tmp/p .claude/agents/x.md; claude -p hi`, false},
		{`sort $X .claude/agents/x.md; claude -p hi`, false},
		{`sort "$X" .claude/agents/x.md; claude -p hi`, false},
		{`sort {-o,.claude/agents/x.md} /tmp/x; claude -p hi`, false},
		{`sort * .claude/agents/x.md; claude -p hi`, false},
		{`HOME=-o; sort ~ .claude/agents/x.md; claude -p hi`, false},
		{`uniq /tmp/x .claude/agents/x.md; claude -p hi`, false},
		{`cat .claude/agents/x.md | uniq - .claude/agents/y.md; claude -p hi`, false},
		{`cat .claude/agents/x.md | uniq $X; claude -p hi`, false},
		{`cat .claude/agents/x.md | uniq -$X; claude -p hi`, false},
		{`sort ?o .claude/agents/x.md; claude -p hi`, false},
		{`sort [-]o .claude/agents/x.md; claude -p hi`, false},
		{`OLDPWD=-o; sort ~- .claude/agents/x.md; claude -p hi`, false},
		{`sort --comp /tmp/p .claude/agents/x.md; claude -p hi`, false},
		{"sort \"\\\n-o\" .claude/agents/x.md /tmp/x; claude -p hi", false},
		{"sort -\\\no .claude/agents/x.md /tmp/x; claude -p hi", false},
		// операнд uniq, похожий на опцию: файл с именем на «-»
		{`mkdir -p ./-d; uniq -- - -d/../.claude/agents/x.md < /tmp/x; claude -p hi`, false},
		{`cat /tmp/x | POSIXLY_CORRECT=1 uniq - -d/../.claude/agents/x.md; claude -p hi`, false},
		{`echo .claude/agents/x.md | uniq -- - -l; xargs cp /tmp/x < ./-l; claude -p hi`, false},
		{`cd ~/.claude && cat /tmp/x | uniq -- - -b.md && claude`, false},
		{`uniq -- -a -d/../.claude/agents/x.md; claude -p hi`, false},
		{`(HOME=-o; sort ~ .claude/agents/x.md /tmp/x); claude -p hi`, false},
		// тильда — значение HOME, а его можно задать и массивом
		{`HOME=(-o); sort ~ .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`HOME=(-o.); sort ~/.claude/agents/x.md /tmp/x; claude -p hi`, false},
		// extglob подставляет имя файла «-o»
		{`shopt -s extglob
sort @(x|-)o .claude/agents/x.md /tmp/x; claude -p hi`, false},
		{`shopt -s extglob
sort !(x) .claude/agents/x.md /tmp/x; claude -p hi`, false},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid != tc.valid {
				t.Fatalf("valid = %v, want %v: %+v", result.IsValid, tc.valid, result.Violations)
			}
		})
	}
}
