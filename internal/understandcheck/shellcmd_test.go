package understandcheck

import (
	"testing"

	"github.com/aiseeq/akit/v2/shellcmd"
)

func TestShellWriteFindsInPlaceEdits(t *testing.T) {
	const rule = "/home/u/.claude/CLAUDE.md"
	for _, tt := range []struct{ name, command, want string }{
		{"sed", "sed -i 's/a/b/' " + rule, rule},
		{"sed, separate program", "sed -i -e 's/a/b/' " + rule, rule},
		{"sed, cluster", "sed -Ei 's/a/b/' " + rule, rule},
		{"perl", "perl -pi -e 's/a/b/' " + rule, rule},
		{"ruby", "ruby -pi -e 'x' " + rule, rule},
		{"home folder", "sed -i 's/a/b/' ~/.claude/CLAUDE.md", rule},
		{"i in the sed program", "sed -es/i/x/ " + rule, ""},
		{"i is the perl program", "perl -Ei " + rule, ""},
		{"no arguments", "sed", ""},
		{"redirection", "echo a > " + rule, rule},
		{"both outputs", "echo a &>> " + rule, rule},
		{"read and write", "cat <> " + rule, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls, err := shellcmd.Calls(tt.command)
			if err != nil || len(calls) != 1 {
				t.Fatalf("Calls(%q) = (%d, %v)", tt.command, len(calls), err)
			}
			if got := shellWrite(calls[0], "/w", "/home/u"); got != tt.want {
				t.Fatalf("shellWrite(%q) = %q, want %q", tt.command, got, tt.want)
			}
		})
	}
}

func TestMassEditEditors(t *testing.T) {
	const rules = "/home/u/.claude/rules"
	for _, tt := range []struct{ name, command, want string }{
		{"find and sub", "find " + rules + " -name '*.md' -exec sub a b {} +", rules},
		{"find and sed cluster", "find " + rules + " -exec sed -Ei 's/a/b/' {} +", rules},
		{"find and reading sed", "find " + rules + " -exec sed -n 's/i/b/p' {} +", ""},
		{"xargs and sub", "grep -rl x " + rules + " | xargs sub a b", rules},
		{"xargs and sed", "grep -rl x " + rules + " | xargs sed -i 's/a/b/'", rules},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls, err := shellcmd.Calls(tt.command)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for i := range calls {
				if got == "" {
					got = massEdit(calls, i, "/w", "/home/u")
				}
			}
			if got != tt.want {
				t.Fatalf("massEdit(%q) = %q, want %q", tt.command, got, tt.want)
			}
		})
	}
}
