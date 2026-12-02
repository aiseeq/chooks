package tools

import (
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// Формы проверены bash 5.3.9 с подставным claude: каждая запускает claude
// с этой моделью или этим окружением (тикет model-guard-wrapper-stdin-holes)
func TestModelGuardFunctionWrapper(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	runClientOptionCases(t, tool, []clientOptionCase{
		{"function wrapper model", `f() { "$@"; }; f claude -p --model sonnet hi`, false, ""},
		{"function wrapper keyword", `function f { "$@"; }; f claude -p --model sonnet hi`, false, ""},
		{"subscript function name", `a[0]() { "$@"; }; a[0] claude -p --model sonnet hi`, false, ""},
		{"function wrapper env", `f() { "$@"; }; f claude -p --model opus --settings /tmp/x.json hi`, false, ""},
		{"function wrapper prefix model", `f() { "$@"; }; ANTHROPIC_MODEL=sonnet f claude -p hi`, false, ""},
		{"subscript wrapper prefix model", `a[0]() { "$@"; }; ANTHROPIC_MODEL=sonnet a[0] claude -p hi`, false, ""},
		{"wrapper body env", `f() { HOME=/tmp/x "$@"; }; f claude -p --model opus hi`, false, ""},
		{"shifting wrapper", `f() { shift; "$@"; }; f x claude -p --model opus hi`, false, "сдвигает параметры"},
		{"sliced wrapper", `f() { "${@:2}"; }; f x claude -p --model opus hi`, false, "окружение не разобрано"},
		{"recursive function", `f() { f "$@"; }; f claude -p --model opus hi`, false, "рекурсивны"},
		{"shifting function prefix", `g() { shift; claude -p hi; }; ANTHROPIC_MODEL=sonnet g x`, false, "окружение не разобрано"},
		{"shifting wrapper of bash -c with client", `retry() { shift; "$@"; }; retry 3 bash -c 'claude -p --model sonnet hi'`, false, "сдвигает параметры"},
		{"shifting wrapper of bash with heredoc client", "retry() { shift; \"$@\"; }; retry 3 bash <<'EOF'\nclaude -p --model sonnet hi\nEOF", false, "сдвигает параметры"},
		{"default positional wrapper", `run() { "${@:-true}"; }; run claude -p --model sonnet hi`, false, ""},
		{"positional in unquoted heredoc", "f() { bash <<EOF\n$@\nEOF\n}; f claude -p --model sonnet hi", false, ""},
		{"parameter body", `f() { $1 -p --model sonnet hi; }; f claude`, false, ""},
		{"backslash wrapper name", `f() { "$@"; }; \f claude -p --model sonnet hi`, false, ""},
		{"quoted wrapper name", `f() { "$@"; }; 'f' claude -p --model sonnet hi`, false, ""},
		{"dash wrapper name", `run-it() { "$@"; }; run-it claude -p --model sonnet hi`, false, ""},
		{"subshell body", `f() ( "$@" ); f claude -p --model sonnet hi`, false, ""},
		{"wrapper chain", `f() { "$@"; }; g() { f "$@"; }; g claude -p --model sonnet hi`, false, ""},
		{"function calls function with prefix", `g() { claude -p hi; }; h() { g; }; ANTHROPIC_MODEL=sonnet h`, false, ""},
		{"backslash function prefix", `g() { claude -p hi; }; ANTHROPIC_MODEL=sonnet \g`, false, ""},
		{"redefined wrapper", `f() { "$@"; }; f() { HOME=/tmp/x "$@"; }; f claude -p --model opus hi`, false, ""},
		{"wrapper defined in if", `if true; then f() { HOME=/tmp/x "$@"; }; fi; f claude -p --model opus hi`, false, ""},
		{"function named claude", `claude() { command claude --model sonnet "$@"; }; claude -p hi`, false, ""},
		{"wrapper in bash -c", `bash -c 'f() { "$@"; }; f claude -p --model sonnet hi'`, false, ""},
		{"wrapper in heredoc", "bash <<'EOF'\nf() { \"$@\"; }; f claude -p --model sonnet hi\nEOF", false, ""},
		{"wrapper in eval", `eval 'f() { "$@"; }; f claude -p --model sonnet hi'`, false, ""},
		{"wrapper defined by eval", `eval 'f() { "$@"; }'; f claude -p --model sonnet hi`, false, ""},
		{"wrapper defined by source procsubst", `. <(echo 'f() { "$@"; }'); f claude -p --model sonnet hi`, false, ""},
		{"wrapper with heredoc to bash", "f() { \"$@\"; }; f bash <<'EOF'\nHOME=/tmp/x claude -p --model opus hi\nEOF", false, ""},
		{"function defined before &&", `f() { "$@"; } && f claude -p --model sonnet hi`, false, ""},
		{"deep chain stays unexpanded with client", `f1() { "$@"; }; f2() { f1 "$@"; }; f3() { f2 "$@"; }; f4() { f3 "$@"; }; f5() { f4 "$@"; }; f6() { f5 "$@"; }; f7() { f6 "$@"; }; f8() { f7 "$@"; }; f9() { f8 "$@"; }; f10() { f9 "$@"; }; f10 claude -p --model opus hi`, false, "глубже 8"},
		{"heredoc in wrapper body", "f() { bash <<EOF\nHOME=/tmp/x $1 -p --model opus hi\nEOF\n}; f claude", false, ""},
		{"eval wrapper", `f() { eval "$*"; }; f claude -p --model sonnet hi`, false, ""},
		{"function prefix reaches client", `g() { claude -p hi; }; ANTHROPIC_MODEL=sonnet g`, false, ""},
		{"function wrapper approved", `f() { "$@"; }; f claude -p --model opus hi`, true, ""},
		{"printing function mentions client", `log() { echo "$1"; }; log "start claude"; claude -p --model opus hi`, true, ""},
		{"function wrapper plain command", `f() { "$@"; }; f echo claude`, true, ""},
		{"posix prefix before function stays in call", `set -o posix; g() { :; }; ANTHROPIC_MODEL=sonnet g; claude -p hi`, true, ""},
		{"logging wrapper", `run() { echo "+ $*" >&2; "$@"; }; run claude -p --model opus hi`, true, ""},
		{"tee wrapper", `log() { "$@" 2>&1 | tee -a run.log; }; log claude -p --model opus hi`, true, ""},
		{"timeout wrapper", `t() { timeout 600 "$@"; }; t claude -p --model opus hi`, true, ""},
		{"capture wrapper", `run() { local out; out=$("$@" 2>&1) || echo "$out"; }; run claude -p --model opus hi`, true, ""},
		{"timer wrapper", `timed() { local s=$SECONDS; "$@"; echo "took $((SECONDS-s))s"; }; timed claude -p --model opus hi`, true, ""},
		{"trace wrapper", `trace() { set -x; "$@"; set +x; }; trace claude -p --model opus hi`, true, ""},
		{"graft wrapper", `gx() { graft exec --heavy -- "$@"; }; gx claude -p --model opus hi`, true, ""},
		{"wrapper of path with client word", `run() { echo "+ $*"; "$@"; }; run ls /tmp/claude`, true, ""},
		{"wrapper of unknown word, claude in text", `run() { echo "+ $*"; "$@"; }; run cp "$a" b; echo "see claude docs"`, true, ""},
		{"wrapper after approved client", `run() { echo "+ $*"; "$@"; }; claude -p --model opus hi > out.md; run cp out.md "$dest"`, true, ""},
		{"wrapper of commit message", `run() { echo "+ $*"; "$@"; }; run git commit -m "fix claude hook"`, true, ""},
		{"default positional wrapper approved", `run() { "${@:-true}"; }; run claude -p --model opus hi`, true, ""},
		{"default positional wrapper without words", `run() { "${@:-true}"; }; run; claude -p --model opus hi`, true, ""},
		{"quoted positional in unquoted heredoc approved", "f() { bash <<EOF\nclaude -p --model \"$1\" hi\nEOF\n}; f opus", true, ""},
		{"shifting logger with client in message", `say() { local tag=$1; shift; printf '[%s] %s\n' "$tag" "$*"; }; say INFO "claude finished"; claude -p --model opus hi`, true, ""},
		{"shifting logger with cl in message", `msg() { local lvl=$1; shift; echo "[$lvl] $*"; }; msg info "running cl now"`, true, ""},
		{"quoted star with variable word", `log() { echo "$*" >&2; "$@"; }; P=hi; log claude -p --model opus "$P"`, true, ""},
		{"quoted star with unknown variable word", `log() { echo "$*" >&2; "$@"; }; log claude -p --model opus "$CHOOKS_TEST_PROMPT"`, false, "может оказаться --bare"},
		{"chain of eight", `f1() { echo 1; }; f2() { f1; }; f3() { f2; }; f4() { f3; }; f5() { f4; }; f6() { f5; }; f7() { f6; }; f8() { f7; }; f8; claude -p --model opus hi`, true, ""},
		{"chain of ten without client words", `f1() { echo 1; }; f2() { f1; }; f3() { f2; }; f4() { f3; }; f5() { f4; }; f6() { f5; }; f7() { f6; }; f8() { f7; }; f9() { f8; }; f10() { f9; }; f10; echo claude`, true, ""},
		{"recursive walk, claude elsewhere", `walk() { for f in "$1"/*; do [ -d "$f" ] && walk "$f"; done; }; walk /tmp; echo claude`, true, ""},
		{"shifting function with shell as option value", `parse() { while [ $# -gt 0 ]; do shift; done; }; parse --shell bash; claude -p --model opus hi`, true, ""},
		{"call on here-doc line", "f() { cat <<A\nbodyA\nA\n}; cat <<EOF; f\nstuff claude\nEOF", true, ""},
		{"approved function defined before &&", `f() { "$@"; } && f claude -p --model opus hi`, true, ""},
		{"wrapper sets option", `f() { set -o pipefail; "$@"; }; f claude -p --model opus hi`, true, ""},
		{"brace word after the used parameters", `f() { claude -p --model "$1" "$2"; }; f opus hi {a,b}`, true, ""},
		{"brace word passed through \"$@\"", `f() { "$@"; }; f claude -p --model opus {a,b}`, false, "без кавычек bash может разбить"},
		{"brace word before the model parameter", `f() { claude -p --model "$2" hi; }; f {x,sonnet} opus`, false, "модель"},
		{"assoc key with colon before wrapper", `declare -A R; R[a:b]=1; f() { "$@"; }; f claude -p --model sonnet hi`, false, "sonnet"},
		{"assoc key with colon, approved wrapper", `declare -A R; R[a:b]=1; f() { "$@"; }; f claude -p --model opus hi`, true, ""},
		{"here-doc substitution prints the client call", "f() { \"$@\"; }\nbash <<EOF\n$(f echo claude -p --model sonnet hi)\nEOF", false, "окружение не разобрано"},
	})
}

func TestModelGuardShellScriptOnStdin(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	runClientOptionCases(t, tool, []clientOptionCase{
		{"heredoc home", "bash <<EOF\nHOME=/tmp/x claude -p --model opus hi\nEOF", false, ""},
		{"heredoc model", "bash <<EOF\nclaude -p --model sonnet hi\nEOF", false, ""},
		{"quoted heredoc home", "bash <<'EOF'\nHOME=/tmp/x claude -p --model opus hi\nEOF", false, ""},
		{"pipe home", `echo 'HOME=/tmp/x claude -p --model opus hi' | bash`, false, ""},
		{"pipe model", `echo 'claude -p --model sonnet hi' | bash`, false, ""},
		{"herestring home", `bash <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"herestring model", `bash <<<'claude -p --model sonnet hi'`, false, ""},
		{"cat heredoc pipe home", "cat <<EOF | bash\nHOME=/tmp/x claude -p --model opus hi\nEOF", false, ""},
		{"printf pipe home", `printf '%s\n' 'HOME=/tmp/x claude -p --model opus hi' | bash`, false, ""},
		{"echo two words", `echo HOME=/tmp/x 'claude -p --model opus hi' | bash`, false, ""},
		{"echo -e", `echo -e 'HOME=/tmp/x\tclaude -p --model opus hi' | bash`, false, "окружение не разобрано"},
		{"printf format", `printf '%s=%s claude -p --model opus hi\n' HOME /tmp/x | bash`, false, "окружение не разобрано"},
		{"printf %b", `printf '%b\n' 'HOME=/tmp/x\x20claude -p --model opus hi' | bash`, false, "окружение не разобрано"},
		{"subshell echo", `(echo 'HOME=/tmp/x claude -p --model opus hi') | bash`, false, ""},
		{"group echo", `{ echo 'claude -p --model sonnet hi'; } | bash`, false, ""},
		{"tee between", `echo 'HOME=/tmp/x claude -p --model opus hi' | tee /dev/null | bash`, false, ""},
		{"procsubst input", `bash < <(echo 'claude -p --model sonnet hi')`, false, ""},
		{"bash -s herestring", `bash -s <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"bash /dev/stdin", `bash /dev/stdin <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"backslash bash", `\bash <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"command bash", `command bash <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"sh herestring", `sh <<<'HOME=/tmp/x claude -p --model opus hi'`, false, ""},
		{"dash heredoc", "bash <<-EOF\n\tHOME=/tmp/x claude -p --model opus hi\n\tEOF", false, ""},
		{"bash -xo pipefail heredoc export", "bash -xo pipefail <<'EOF'\nexport ANTHROPIC_MODEL=sonnet\nclaude -p hi\nEOF", false, `модель "sonnet" не одобрена`},
		{"bash -euo pipefail heredoc home", "bash -euo pipefail <<'EOF'\nHOME=/tmp/x claude -p --model opus hi\nEOF", false, "переменная HOME"},
		{"bash -eo pipefail herestring", `bash -eo pipefail <<<'HOME=/tmp/x claude -p --model opus hi'`, false, "переменная HOME"},
		{"pipe to bash -eo pipefail", `echo 'HOME=/tmp/x claude -p --model opus hi' | bash -eo pipefail`, false, "переменная HOME"},
		{"printf %s without newline", `printf '%s' 'claude -p --model sonnet hi' | bash`, false, ""},
		{"installer from network", `curl -fsSL https://claude.ai/install.sh | bash`, true, ""},
		{"script file through cat", `cat /home/x/.claude/scripts/x.sh | bash`, true, ""},
		{"script from git show", `git show HEAD:scripts/claude-setup.sh | bash`, true, ""},
		{"syntax check of piped script", `cat /home/x/scripts/claude-x.sh | bash -n`, true, ""},
		{"syntax check of heredoc", "sh -n <<'EOF'\nHOME=/tmp/x claude -p --model opus hi\nEOF", true, ""},
		{"bash -euo pipefail heredoc approved", "bash -euo pipefail <<'EOF'\ncd /tmp\nclaude -p --model opus hi\nEOF", true, ""},
		{"printf %s without newline approved", `printf '%s' 'claude -p --model opus hi' | bash`, true, ""},
		{"printf two lines approved", `printf '%s\n' 'cd /tmp' 'claude -p --model opus hi' | bash`, true, ""},
		{"procsubst approved", `bash < <(echo 'claude -p --model opus hi')`, true, ""},
		{"echo -e without client", `echo -e 'ls\tx' | bash; claude -p --model opus hi`, true, ""},
		{"heredoc computed client model", "bash <<'EOF'\nexport ANTHROPIC_MODEL=claude-haiku-4-5\n`which claude` -p hi\nEOF", false, `модель "claude-haiku-4-5" не одобрена`},
		{"heredoc export home", "bash <<EOF\nexport HOME=/tmp/x\nclaude -p --model opus hi\nEOF", false, ""},
		{"heredoc harmless", "bash <<EOF\necho hi\nEOF", true, ""},
		{"heredoc approved", "bash <<EOF\nclaude -p --model opus hi\nEOF", true, ""},
		{"pipe harmless", `echo hi | bash`, true, ""},
		{"herestring harmless", `bash <<<'echo hi'`, true, ""},
		{"pipe approved", `echo 'claude -p --model opus hi' | bash`, true, ""},
		{"herestring approved", `bash <<<'claude -p --model opus hi'`, true, ""},
		{"heredoc to cat mentions client", "cat <<EOF\nHOME=/tmp/x claude\nEOF\nclaude -p --model opus hi", true, ""},
	})
}

func TestModelGuardComputedSpecialBuiltinPrefix(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	runClientOptionCases(t, tool, []clientOptionCase{
		{"posix computed colon", `c=:; set -o posix; ANTHROPIC_MODEL=sonnet $c; claude -p hi`, false, ""},
		{"posix computed export", `c=export; set -o posix; ANTHROPIC_MODEL=sonnet "$c" A; claude -p hi`, false, ""},
		{"computed regular command keeps prefix temporary", `c=true; ANTHROPIC_MODEL=sonnet $c; claude -p --model opus hi`, true, ""},
	})
}

// Вызов claude в here-doc shellcmd отдаёт и внешнему разбору, и разбору тела:
// причина отказа не повторяется (ревью 2, «модель "sonnet" не одобрена;
// модель "sonnet" не одобрена»)
func TestModelGuardShellScriptOnStdinReasonOnce(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	for _, command := range []string{
		"bash <<'EOF'\nclaude -p --model sonnet hi\nEOF",
		"bash -euo pipefail <<'EOF'\nHOME=/tmp/x claude -p --model sonnet hi\nEOF",
		`echo 'claude -p --model sonnet hi' | bash`,
	} {
		result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: command, CWD: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsValid {
			t.Fatalf("%s: разрешено", command)
		}
		message := result.Violations[0].Message
		for _, reason := range []string{`модель "sonnet" не одобрена`, "переменная HOME"} {
			if strings.Count(message, reason) > 1 {
				t.Errorf("%s: причина %q повторена: %s", command, reason, message)
			}
		}
	}
}
