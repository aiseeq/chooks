package tools

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

func TestShellcmdShellScript(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
		isC  bool
	}{
		{name: "short option value", args: []string{"-oc", "pipefail", "go test"}, want: "go test", isC: true},
		{name: "combined mode flags", args: []string{"-euo", "pipefail", "-c", "echo ok"}, want: "echo ok", isC: true},
		{name: "dash before script", args: []string{"-c", "--", "echo ok"}, want: "echo ok", isC: true},
		{name: "shell file", args: []string{"-e", "script.sh"}, want: "script.sh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, isC := shellScript("bash", tt.args)
			if got != tt.want || isC != tt.isC {
				t.Fatalf("shellScript(%q) = (%q, %t), want (%q, %t)", tt.args, got, isC, tt.want, tt.isC)
			}
		})
	}
}

func TestShellcmdShellCommandStrings(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{"combined mode flags", []string{"-euo", "pipefail", "-c", "echo ok"}, []string{"echo ok"}},
		{"cluster with the option value", []string{"-oc", "pipefail", "echo ok"}, []string{"echo ok"}},
		{"dash before command", []string{"-c", "--", "echo ok"}, []string{"echo ok"}},
		{"file is not command text", []string{"-e", "script.sh"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := shellCommandStrings("bash", tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("shellCommandStrings(%q) = %#v, want %#v", tt.args, got, tt.want)
			}
		})
	}
}

func TestShellcmdShellScriptIndex(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    int
	}{
		{"bash --rcfile rc y.sh", 2},
		{"bash +x y.sh", 1},
		{"bash -euo pipefail y.sh", 2},
		{"bash -n y.sh", -1},
		{"bash -s y.sh", -1},
		{"bash y.sh -c x", 0},
	} {
		calls, err := shellcmd.Calls(tt.command)
		if err != nil || len(calls) == 0 {
			t.Fatalf("Calls(%q) = (%d, %v)", tt.command, len(calls), err)
		}
		if got := shellScriptIndex(calls[0].Name, calls[0].Args); got != tt.want {
			t.Errorf("%q: shellScriptIndex = %d, want %d", tt.command, got, tt.want)
		}
	}
	if got := shellScriptIndex("bash", []string{"-c", "echo ok"}); got != -1 {
		t.Errorf("bash -c: shellScriptIndex = %d, want -1", got)
	}
}

func migrationWord(t *testing.T, raw string) *syntax.Word {
	t.Helper()
	file, err := syntax.NewParser().Parse(strings.NewReader("echo "+raw), "")
	if err != nil {
		t.Fatal(err)
	}
	return file.Stmts[0].Cmd.(*syntax.CallExpr).Args[1]
}

func TestShellcmdWordValue(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{"escaped literal", `cl\aude`, "claude", true},
		{"ANSI hex escape", `$'a\x20b'`, "a b", true},
		{"expansion", `a"$X"b`, "", false},
		{"locale dependent ANSI escape", `$'\u00e9'`, "", false},
		{"single quoted literal", `'plain value'`, "plain value", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := literalValue(migrationWord(t, tt.raw))
			if got != tt.want || ok != tt.ok {
				t.Fatalf("literalValue(%q) = (%q, %t), want (%q, %t)", tt.raw, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestShellcmdEffectiveCommandWrappers(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{`sudo printf -v X x`, "sudo"},
		{`xargs printf -v X x`, "xargs"},
		{`builtin command printf -v X x`, "printf"},
		{`command env printf -v X x`, "env"},
	} {
		file, err := syntax.NewParser().Parse(strings.NewReader(tt.raw), "")
		if err != nil {
			t.Fatal(err)
		}
		call := file.Stmts[0].Cmd.(*syntax.CallExpr)
		got, ok := shellEffectiveCommand(call.Args)
		if !ok || got != tt.want {
			t.Errorf("%q: shellEffectiveCommand = (%q, %t), want (%q, true)", tt.raw, got, ok, tt.want)
		}
	}
}

func TestShellcmdSedInPlace(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{"sed -Ei.bak 's/a/b/' x.md", true},
		{"sed -es/i/x/ x.md", false},
	} {
		file, err := syntax.NewParser().Parse(strings.NewReader(tc.command), "")
		if err != nil {
			t.Fatal(err)
		}
		words := file.Stmts[0].Cmd.(*syntax.CallExpr).Args[1:]
		if got := sedWritesInPlace(words); got != tc.want {
			t.Errorf("sedWritesInPlace(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

func TestShellcmdGitSubcommand(t *testing.T) {
	calls, err := shellcmd.Calls("git --attr-source HEAD push --force")
	if err != nil {
		t.Fatal(err)
	}
	g := parseGit(calls[0].Args, "/repo", "/home/u", calls[0].ArgTilde, func(path string) string { return path })
	if g.sub != "push" || !slices.Equal(g.args, []string{"--force"}) {
		t.Fatalf("parseGit = %q %q, want push --force", g.sub, g.args)
	}
}

func TestShellcmdGitOptionValueLooksLikeOption(t *testing.T) {
	for _, option := range []string{"--namespace", "--attr-source"} {
		calls, err := shellcmd.Calls("git " + option + " -c -c alias.foo='!echo hi' foo")
		if err != nil {
			t.Fatal(err)
		}
		g := parseGit(calls[0].Args, "/repo", "/home/u", calls[0].ArgTilde, func(path string) string { return path })
		if g.sub != "foo" || !g.config {
			t.Errorf("%s: parseGit = %q, config %t, want foo with a risky config", option, g.sub, g.config)
		}
	}
}

func TestShellcmdReadsOnlyGitUnknownOptions(t *testing.T) {
	for _, command := range []string{"git --config-env=diff.external=X diff", "git --exec-path=/tmp/w log"} {
		file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
		if err != nil {
			t.Fatal(err)
		}
		call := file.Stmts[0].Cmd.(*syntax.CallExpr)
		if readsOnly(call, []string{"git"}, []string{"diff", "log"}) {
			t.Errorf("readsOnly(%q) = true, want false", command)
		}
	}
}

func TestShellcmdSourcedFile(t *testing.T) {
	for _, shell := range []string{"source", "."} {
		for _, tt := range []struct {
			args []string
			want int
		}{
			{[]string{"x.sh", "-c"}, 0},
			{[]string{"--", "x.sh"}, 1},
			{[]string{"-p", "/opt", "x.sh"}, 2},
			{[]string{"-c", "x"}, -1}, // неверный ключ: ничего не исполнится
		} {
			if got := shellScriptIndex(shell, tt.args); got != tt.want {
				t.Errorf("shellScriptIndex(%s, %q) = %d, want %d", shell, tt.args, got, tt.want)
			}
		}
		if got := shellScriptIndex(shell, nil); got != -1 {
			t.Errorf("shellScriptIndex(%s) without words = %d, want -1", shell, got)
		}
	}
}

func TestShellcmdParallelPath(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want bool
	}{
		{"recursive command, path from input", []string{"-j", "4", "du", "-s"}, true},
		{"attached value, plain command", []string{"--jobs=4", "echo", "x"}, false},
		{"unknown option, plain command", []string{"--dry-run", "echo", "{}"}, false},
		{"unknown option, recursive command", []string{"-j", "4", "--will-cite", "du", "-s", "{}"}, true},
		{"recursive name as an argument", []string{"--will-cite", "echo", "du", "{}"}, false},
		{"cleanup takes no value, recursive command", []string{"--cleanup", "du", "-s", "{}"}, true},
		{"cleanup takes no value, plain command", []string{"--cleanup", "echo", "du", "{}"}, false},
		{"options only", []string{"--will-cite"}, false},
		{"no arguments", nil, false},
	} {
		call := &shellcmd.Call{Name: "parallel", Args: tt.args}
		if got := parallelHasUnknownRecursivePath(call, "/home/u"); got != tt.want {
			t.Errorf("%s: parallelHasUnknownRecursivePath(%q) = %t, want %t", tt.name, tt.args, got, tt.want)
		}
	}
}

func TestShellcmdJiraWrites(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    []string
	}{
		{"sed -Ei.bak 's/a/b/' x.md", []string{"/w/x.md"}},
		{"perl -pi -e 's/a/b/' x.md", []string{"/w/x.md"}},
		{"sed -es/i/x/ x.md > y.md", []string{"/w/y.md"}},
		{"echo a | tee x.md", []string{"/w/x.md"}},
	} {
		calls, err := shellcmd.Calls(tt.command)
		if err != nil {
			t.Fatal(err)
		}
		plan := commandPlan{calls: calls}
		for i := range calls {
			plan.addWrites(i, "/w")
		}
		var got []string
		for _, w := range plan.written {
			got = append(got, w.abs)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%q: written %q, want %q", tt.command, got, tt.want)
		}
	}
}
