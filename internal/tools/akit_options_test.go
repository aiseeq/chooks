package tools

import (
	"slices"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

// Формы, на которых прежние свои разборы опций отвечали неверно

func killWords(line string) []word {
	var words []word
	for field := range strings.FieldsSeq(line) {
		words = append(words, word{text: field, literal: !strings.Contains(field, "$")})
	}
	return words
}

func TestKillOptions(t *testing.T) {
	for _, tt := range []struct {
		line, targets string
		zero          bool
		computed      string
	}{
		{"-0 12", "12", true, ""},
		{"-s0 12", "12", true, ""},
		{"-s 0 -9 -1", "-9 -1", true, ""},
		{"-0 -s 9 -- -1", "-1", false, ""},
		{"--timeout 100 KILL -s 0 12", "12", false, ""},
		{"-s $S 12", "", false, "-s $S"},
		{`-s "$S" 12`, "12", false, ""},
		{"-$S 12", "-$S 12", false, ""},
		{"--signal=$S 12", "--signal=$S 12", false, ""},
		{"-q $V 12", "$V 12", false, ""},
		{"-l $S", "", false, ""},
		{"-s $S -l", "", false, "-s $S"},
	} {
		t.Run(tt.line, func(t *testing.T) {
			targets, zero, computed := killOptions(killWords(tt.line))
			var texts []string
			for _, w := range targets {
				texts = append(texts, w.text)
			}
			if got := strings.Join(texts, " "); got != tt.targets || zero != tt.zero || computed != tt.computed {
				t.Errorf("цели %q, ноль %v, вычисляется %q; want %q, %v, %q", got, zero, computed, tt.targets, tt.zero, tt.computed)
			}
		})
	}
}

func TestSudoAssignments(t *testing.T) {
	for _, tt := range []struct{ line, want string }{
		{"X=y claude", "X=y"},
		{"-u root X=y Z=w claude A=b", "X=y Z=w"},
		{"--role staff X=y claude", "X=y"},
		{`X="$Y" Z=w claude`, "Z=w"},
		{"$O X=y claude", "X=y"},
		{"-u $U X=y claude", "X=y"},
	} {
		t.Run(tt.line, func(t *testing.T) {
			args, err := parseWords(tt.line)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(sudoAssignments(args), " "); got != tt.want {
				t.Errorf("= %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnvChdir(t *testing.T) {
	for _, tt := range []struct {
		args         string
		dir          string
		found, known bool
	}{
		{"-C /tmp pwd", "/tmp", true, true},
		{"-C/tmp pwd", "/tmp", true, true},
		{"--chdir=/tmp pwd", "/tmp", true, true},
		{"-C /a -C /b pwd", "/b", true, true},
		{"git -C /tmp status", "", false, false},
		{"-C", "", true, false},
	} {
		t.Run(tt.args, func(t *testing.T) {
			if dir, found, known := envChdir(strings.Fields(tt.args), "/repo", "/home/u"); dir != tt.dir || found != tt.found || known != tt.known {
				t.Errorf("= %q, %v, %v; want %q, %v, %v", dir, found, known, tt.dir, tt.found, tt.known)
			}
		})
	}
}

func TestNeedsAncestors(t *testing.T) {
	for args, want := range map[string]bool{
		"-f worker":     true,
		"worker -f":     true,
		"--full worker": true,
		"-f -A worker":  false,
		"-u f worker":   false,
		"-uf worker":    false,
		"worker":        false,
	} {
		if got := needsAncestors(strings.Fields(args)); got != want {
			t.Errorf("needsAncestors(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestRedirectWrites(t *testing.T) {
	for command, want := range map[string]bool{
		"echo x > out":     true,
		"echo x &>> out":   true,
		"echo x >& out":    true,
		"echo x >&2":       false,
		"echo x 2>&1":      false,
		"echo x 2>&-":      false,
		"cat < in":         false,
		"cat <> in":        false,
		`echo x >& "$out"`: true,
	} {
		file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
		if err != nil {
			t.Fatal(err)
		}
		if got := redirectWrites(file.Stmts[0].Redirs[0]); got != want {
			t.Errorf("redirectWrites(%q) = %v, want %v", command, got, want)
		}
	}
}

func TestJqFiles(t *testing.T) {
	for command, want := range map[string][]int{
		"-L lib --argjson v true --arg a b .x=$v in.json --slurpfile s side.json --args rest": {9, 12},
		"--args .x rest":                  nil,
		"-1 data.json":                    {1},
		"-n -f prog.jq data.json":         {2, 3},
		"--from-file prog.jq data.json":   {1, 2},
		"--rawfile r raw.txt . data.json": {2, 4},
		". -":                             nil,
	} {
		if got := jqFiles(strings.Fields(command)); !slices.Equal(got, want) {
			t.Errorf("jqFiles(%q) = %v, want %v", command, got, want)
		}
	}
}

func TestJqArgJSONHookOff(t *testing.T) {
	for command, want := range map[string]bool{
		"--argjson v true .disableAllHooks=$v s.json":  true,
		".disableAllHooks=$v s.json --argjson v true":  true,
		"--argjson v false .disableAllHooks=$v s.json": false,
		"--arg v true .disableAllHooks=$v s.json":      false,
		"--argjson w true .disableAllHooks=$v s.json":  false,
		// имя файла программы - не её текст
		"-n --argjson v true -f .disableAllHooks=$v": false,
		// из повторных jq берёт первое значение
		"--argjson v true --argjson v false .disableAllHooks=$v": true,
		"--argjson v false --argjson v true .disableAllHooks=$v": false,
	} {
		if got := jqArgJSONHookOff(strings.Fields(command)); got != want {
			t.Errorf("jqArgJSONHookOff(%q) = %v, want %v", command, got, want)
		}
	}
	// Значение - JSON: пробелы вокруг него смысла не меняют
	if !jqArgJSONHookOff([]string{"--argjson", "v", " true\n", ".disableAllHooks=$v"}) {
		t.Error("true с пробелами вокруг не найдено")
	}
}
