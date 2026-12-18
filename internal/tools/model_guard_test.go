package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/models"
	"github.com/aiseeq/chooks/internal/core"
)

func modelGuardForTest(t *testing.T, contents string) *ModelGuardTool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approved")
	if contents != "\x00" {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MODELS_APPROVED", path)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	return tool
}

func TestModelGuard(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\nsol gpt-6.1-sol\nluna gpt-6-luna\n")
	cases := []struct {
		name, tool, raw, command string
		reject                   bool
	}{
		{"Agent без модели", "Agent", `{}`, "", false},
		{"Agent имя", "Agent", `{"model":"opus"}`, "", false},
		{"Agent id", "Agent", `{"model":"claude-opus-5-5"}`, "", false},
		{"Agent sonnet", "Agent", `{"model":"sonnet"}`, "", true},
		{"Agent haiku", "Agent", `{"model":"haiku"}`, "", true},
		{"claude sonnet", "Bash", "", "claude -p --model sonnet \"x\"", true},
		{"claude approved", "Bash", "", "claude --model=opus", false},
		{"codex luna", "Bash", "", "codex exec -m gpt-6-luna", false},
		{"codex unknown", "Bash", "", "codex -m gpt-5", true},
		{"opencode provider", "Bash", "", "opencode run -m openai/gpt-6-luna", false},
		{"opencode unknown", "Bash", "", "opencode run -m deepseek/deepseek-v4", true},
		{"timeout", "Bash", "", "timeout 60 claude --model haiku", true},
		{"codex config", "Bash", "", "codex -c model=gpt-4o", true},
		{"dynamic", "Bash", "", `claude --model "$M"`, true},
		{"echo", "Bash", "", "echo 'claude --model sonnet'", false},
		{"grep", "Bash", "", "grep -- '--model sonnet' f", false},
		{"here-doc", "Bash", "", "cat <<'EOF'\nclaude --model sonnet\nEOF", false},
		{"here-doc с табуляцией", "Bash", "", "cat <<-EOF >out\n\tclaude --model sonnet\n\tEOF", false},
		{"here-doc через пробел", "Bash", "", "cat << \"EOF\" 2>&1\nclaude --model sonnet\nEOF", false},
		{"команда после here-doc", "Bash", "", "cat <<EOF\nx\nEOF\nclaude --model sonnet", true},
		{"ls", "Bash", "", "ls", false},
		// Monitor исполняет command оболочкой (тикет kill-guard-gaps)
		{"Monitor sonnet", "Monitor", "", "claude --model sonnet", true},
		{"if claude", "Bash", "", "if claude -p --model sonnet x; then echo; fi", true},
		// Ревизия хуков 11.11 п.3: модель без --model
		{"переменная окружения", "Bash", "", "ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"export переменной", "Bash", "", "export ANTHROPIC_MODEL='claude-sonnet-5-5'; claude -p hi", true},
		{"переменная одобренной", "Bash", "", "ANTHROPIC_MODEL=opus claude -p hi", false},
		{"переменная субагентов", "Bash", "", "CLAUDE_CODE_SUBAGENT_MODEL=haiku claude -p hi", true},
		{"переменная из переменной", "Bash", "", `ANTHROPIC_MODEL="$M" claude -p hi`, true},
		{"переменная без claude", "Bash", "", "ANTHROPIC_MODEL=sonnet env | grep MODEL", false},
		{"bash -c", "Bash", "", `bash -c "claude --model sonnet -p hi"`, true},
		{"ssh", "Bash", "", `ssh pc 'claude --model sonnet -p hi'`, true},
		{"here-doc в оболочку", "Bash", "", "bash <<'EOF'\nclaude --model sonnet -p hi\nEOF", true},
		{"settings json", "Bash", "", `claude -p hi --settings '{"model":"sonnet"}'`, true},
		{"settings json env", "Bash", "", `claude -p hi --settings '{"env":{"ANTHROPIC_MODEL":"sonnet"}}'`, true},
		{"settings json одобренной", "Bash", "", `claude -p hi --settings '{"model":"opus"}'`, false},
		{"fallback-model", "Bash", "", "claude -p hi --model opus --fallback-model sonnet", true},
		// Ревью 12.11: упоминание переменной — не присваивание
		{"переменная в промпте", "Bash", "", `claude -p "объясни, почему ANTHROPIC_MODEL=sonnet не работает" --model opus`, false},
		{"переменная в here-doc промпта", "Bash", "", "cat <<'EOF' | claude --model opus -p\nревью: ANTHROPIC_MODEL=sonnet claude -p hi обходил guard\nEOF", false},
		{"переменная в $(here-doc)", "Bash", "", "claude --model opus -p \"$(cat <<'EOF'\nANTHROPIC_MODEL=sonnet\nEOF\n)\"", false},
		{"переменная в файле скрипта", "Bash", "", "cat > /tmp/x.sh <<'X'\nANTHROPIC_MODEL=sonnet claude -p hi\nX\nclaude --model opus -p review", false},
		{"переменная у другой команды", "Bash", "", "ANTHROPIC_MODEL=sonnet python3 bench.py; claude --model opus -p hi", false},
		{"переменная в echo", "Bash", "", "echo 'ANTHROPIC_MODEL=sonnet' >> /tmp/notes.md && claude --model opus -p hi", false},
		{"одобренная в кавычках", "Bash", "", "ANTHROPIC_MODEL='opus' claude -p hi", false},
		{"одобренная с переносом строки", "Bash", "", "ANTHROPIC_MODEL=opus \\\n  claude -p hi", false},
		{"переменная в bash -c", "Bash", "", `bash -c 'ANTHROPIC_MODEL=sonnet claude -p hi'`, true},
		{"env переменной", "Bash", "", "env ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"declare -x", "Bash", "", "declare -x ANTHROPIC_MODEL=sonnet; claude -p hi", true},
		{"запасной поиск", "Bash", "", `claude --model sonnet -p "hi`, true},
		{"запасной поиск, переменная", "Bash", "", `ANTHROPIC_MODEL=sonnet claude -p "hi`, true},
		{"agents inherit", "Bash", "", `claude -p hi --agents '{"r":{"description":"d","prompt":"p","model":"inherit"}}'`, false},
		{"agents file path unreadable", "Bash", "", `claude -p hi --agents agents.json`, true},
		{"settings=", "Bash", "", `claude -p hi --settings='{"model":"sonnet"}'`, true},
		{"fallback-model=", "Bash", "", "claude -p hi --fallback-model=sonnet", true},
		{"agents=", "Bash", "", `claude -p hi --agents='{"r":{"description":"d","prompt":"p","model":"haiku"}}'`, true},
		{"settings поле не того типа", "Bash", "", `claude -p hi --settings '{"model":"sonnet","env":{"X":1}}'`, true},
		{"settings файл из той же команды", "Bash", "", `echo '{"model":"sonnet"}' > /tmp/mg-absent-s.json && claude -p hi --settings /tmp/mg-absent-s.json`, true},
		{"settings файл из той же команды, одобренная", "Bash", "", `echo '{"model":"opus"}' > /tmp/mg-absent-s.json && claude -p hi --settings /tmp/mg-absent-s.json`, false},
		// 12.11 сухой прогон: путь настроек из переменной — не модель
		{"settings путь из переменной", "Bash", "", `S=/tmp/p; claude -p hi --settings $S/a.json`, false},
		{"settings json с подстановкой", "Bash", "", `claude -p hi --settings "{\"model\":\"$M\"}"`, true},
		{"agents json", "Bash", "", `claude -p hi --agents '{"r":{"description":"d","prompt":"p","model":"haiku"}}'`, true},
		// присваивания по разбору mvdan/sh и вызовам shellcmd (тикет kill-guard-shellcmd)
		{"переменная перед обёрткой", "Bash", "", "ANTHROPIC_MODEL=sonnet timeout 5 claude -p hi", true},
		{"переменная перед оболочкой", "Bash", "", "ANTHROPIC_MODEL=sonnet bash -c 'claude -p hi'", true},
		{"переменная в ssh", "Bash", "", "ssh pc 'ANTHROPIC_MODEL=sonnet claude -p hi'", true},
		{"env с опцией", "Bash", "", "env -u X ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная в here-doc оболочки", "Bash", "", "bash <<'EOF'\nANTHROPIC_MODEL=sonnet claude -p hi\nEOF", true},
		{"переменная в here-doc через конвейер", "Bash", "", "cat <<'EOF' | sudo bash\nANTHROPIC_MODEL=sonnet claude -p hi\nEOF", true},
		{"переменная у команды с claude в $(…)", "Bash", "", `ANTHROPIC_MODEL=sonnet python3 x.py "$(claude --model opus -p hi)"`, false},
		// команда с claude не разобрана: его опции не проверить — отказ;
		// модель в тексте с одобренной — TestModelGuardModelsOnlySkipsClientOptions
		{"запасной поиск, одобренная", "Bash", "", `claude --model opus -p "hi`, true},
		{"запасной поиск без агента", "Bash", "", `echo --model sonnet "hi`, false},
		// env перед оболочкой задаёт модель для claude в её скрипте; пустое
		// значение — модель по умолчанию; присваивание в промпте за env — не
		// присваивание
		{"env перед оболочкой", "Bash", "", `env ANTHROPIC_MODEL=sonnet bash -c 'claude -p hi'`, true},
		{"env у другой команды", "Bash", "", "env ANTHROPIC_MODEL=sonnet python3 x.py; claude --model opus -p hi", false},
		{"env в промпте", "Bash", "", "env FOO=1 claude -p ANTHROPIC_MODEL=sonnet", false},
		{"пустая переменная", "Bash", "", "ANTHROPIC_MODEL= claude -p hi", false},
		{"пустая переменная в кавычках", "Bash", "", "ANTHROPIC_MODEL='' claude -p hi", false},
		{"env пустой переменной", "Bash", "", "env ANTHROPIC_MODEL= claude -p hi", false},
		// незакрытый here-doc: shellcmd его дописывает, mvdan/sh — нет;
		// присваивание ищется в тексте
		{"незакрытый here-doc", "Bash", "", "ANTHROPIC_MODEL=sonnet claude -p hi <<EOF\nx", true},
		{"незакрытый here-doc, одобренная", "Bash", "", "ANTHROPIC_MODEL=opus claude -p hi <<EOF\nx", false},
		{"незакрытый here-doc, пустая", "Bash", "", "ANTHROPIC_MODEL= claude -p hi <<EOF\nx", false},
		// setsid — обёртка, ksh, mksh и fish — оболочки (akit v1.76.1)
		{"setsid", "Bash", "", "setsid -f claude --model sonnet -p hi", true},
		{"setsid сокращённый ключ", "Bash", "", "setsid --fo claude --model sonnet -p hi", true},
		{"setsid одобренная", "Bash", "", "setsid -f claude --model opus -p hi", false},
		{"переменная перед setsid", "Bash", "", "ANTHROPIC_MODEL=sonnet setsid claude -p hi", true},
		{"ksh -c", "Bash", "", "ksh -c 'claude --model sonnet -p hi'", true},
		{"mksh -c", "Bash", "", "mksh -c 'claude --model sonnet -p hi'", true},
		{"fish -c", "Bash", "", "fish -c 'claude --model sonnet -p hi'", true},
		{"fish из echo", "Bash", "", "echo 'claude --model sonnet -p hi' | fish", true},
		{"fish here-string", "Bash", "", "fish <<< 'claude --model sonnet -p hi'", true},
		{"fish -c одобренная", "Bash", "", "fish -c 'claude --model opus -p hi'", false},
		{"переменная в ksh -c", "Bash", "", "ksh -c 'ANTHROPIC_MODEL=sonnet claude -p hi'", true},
		{"env перед fish", "Bash", "", "env ANTHROPIC_MODEL=sonnet fish -c 'claude -p hi'", true},
		// fish вне подмножества akit: разбор даёт только вызов fish и ошибку,
		// модели ищутся в тексте
		{"fish and", "Bash", "", "fish -c 'claude --model sonnet -p hi; and true'", true},
		{"fish set -x", "Bash", "", "fish -c 'set -x ANTHROPIC_MODEL sonnet; claude -p hi'", true},
		{"fish set -gx", "Bash", "", "fish -c 'set -gx ANTHROPIC_MODEL sonnet; claude -p hi; and true'", true},
		{"fish set без ключа", "Bash", "", "fish -c 'set ANTHROPIC_MODEL sonnet; claude -p hi'", true},
		// fish вне подмножества: опции claude не проверить — отказ
		{"fish set -gx одобренной", "Bash", "", "fish -c 'set -gx ANTHROPIC_MODEL opus; claude -p hi'", true},
		{"fish and одобренная", "Bash", "", "fish -c 'claude --model opus -p hi; and true'", true},
		{"fish and codex -m", "Bash", "", "fish -c 'codex exec -m gpt-5 hi; and true'", true},
		{"fish and codex -m одобренная", "Bash", "", "fish -c 'codex exec -m gpt-6-luna hi; and true'", false},
		// текст ищется только в неразобранном скрипте: set -x внутри fish -c
		// не задаёт модель claude за ним; модель из разобранной части
		// команды проверяется и при ошибке в другой
		{"fish set -x до claude снаружи", "Bash", "", "fish -c 'set -x ANTHROPIC_MODEL sonnet' ; claude -p hi", false},
		{"settings рядом с неразобранным fish", "Bash", "", `claude -p hi --settings '{"model":"sonnet"}'; fish -c 'a; and b'`, true},
		{"переменная в bash -c с неразобранным fish", "Bash", "", `bash -c 'ANTHROPIC_MODEL=sonnet claude -p hi; fish -c "a; and b"'`, true},
		// --model у программы не из modelClients — не модель агента
		{"--model у другой программы", "Bash", "", "python3 bench.py --model sonnet", false},
		// присваивание после опций sudo (akit v1.76.2, shellcmd-sudo-assign)
		{"sudo с присваиванием", "Bash", "", "sudo X=1 claude --model sonnet -p hi", true},
		{"sudo -u с присваиванием", "Bash", "", "sudo -u aisee X=1 claude --model sonnet -p hi", true},
		{"переменная модели после sudo", "Bash", "", "sudo ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная одобренной после sudo", "Bash", "", "sudo ANTHROPIC_MODEL=opus claude -p hi", false},
		// присваивание за промежуточной обёрткой и за sudo -- (тикет kill-guard-gaps-3)
		{"переменная модели за timeout и sudo", "Bash", "", "timeout 5 sudo ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная одобренной за timeout и sudo", "Bash", "", "timeout 5 sudo ANTHROPIC_MODEL=opus claude -p hi", false},
		{"переменная модели за nice env", "Bash", "", "nice -n 5 env ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная модели за sudo --", "Bash", "", "sudo -- ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная модели с / за sudo --", "Bash", "", "sudo -- ANTHROPIC_MODEL=a/sonnet claude -p hi", true},
		{"переменная одобренной за sudo --", "Bash", "", "sudo -- ANTHROPIC_MODEL=opus claude -p hi", false},
		{"--model за sudo -- X=1", "Bash", "", "sudo -- X=1 claude --model sonnet -p hi", true},
		{"--model за sudo -- X=1 и путём к claude", "Bash", "", "sudo -- X=1 /usr/local/bin/claude --model sonnet -p hi", true},
		{"--model одобренной за sudo -- X=1", "Bash", "", "sudo -- X=1 claude --model opus -p hi", false},
		{"переменная модели за timeout и sudo --", "Bash", "", "timeout 5 sudo -u aisee -- ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"оболочка за sudo --", "Bash", "", "sudo -- ANTHROPIC_MODEL=sonnet bash -c 'claude -p hi'", true},
		{"переменная модели за nice и sudo --", "Bash", "", "nice sudo -- ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная модели за sudo -- перед timeout", "Bash", "", "sudo -- ANTHROPIC_MODEL=sonnet timeout 5 claude -p hi", true},
		{"переменная модели второй за sudo --", "Bash", "", "sudo -- X=1 ANTHROPIC_MODEL=sonnet claude -p hi", true},
		{"переменная одобренной второй за sudo --", "Bash", "", "sudo -- X=1 ANTHROPIC_MODEL=opus claude -p hi", false},
		{"переменная модели за sudo -- без claude", "Bash", "", "sudo -- ANTHROPIC_MODEL=sonnet make test", false},
		{"sudo -- в тексте echo", "Bash", "", "echo sudo -- ANTHROPIC_MODEL=sonnet claude --model sonnet", false},
		{"sudo -- без claude", "Bash", "", "sudo -- ANTHROPIC_MODEL=sonnet make test", false},
		// codex -m сразу за именем в неразобранном fish
		{"fish and codex -m сразу", "Bash", "", "fish -c 'true; and codex -m gpt-5 exec hi'", true},
		{"fish and codex -m одобренной сразу", "Bash", "", "fish -c 'true; and codex -m gpt-6-luna exec hi'", false},
		// echo печатает текст, а не запускает агента
		{"fish echo с --model", "Bash", "", "fish -c 'echo x; and echo claude --model sonnet'", false},
		{"fish printf с -m", "Bash", "", "fish -c 'true; and printf \"%s\" codex -m gpt-5'", false},
		{"fish запуск после echo", "Bash", "", "fish -c 'echo x; and claude --model sonnet'", true},
		{"fish запуск после not", "Bash", "", "fish -c 'not claude --model sonnet; and true'", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: tc.tool, Command: tc.command, ToolInput: []byte(tc.raw)}
			got, err := settingsModelJudge(tool, tc.command).ValidateTool(gitGuardTestContext(t), input)
			if err != nil {
				t.Fatal(err)
			}
			if got.IsValid == tc.reject {
				t.Fatalf("valid=%v violations=%v", got.IsValid, got.Violations)
			}
			// Подсказка — отдельной строкой, не повтором причины; текст —
			// литералом: он называет место правила в ~/.claude/CLAUDE.md
			if tc.reject && (!slices.Equal(got.Suggestions, []string{wantModelGuardHint}) || strings.Contains(got.Violations[0].Message, wantModelGuardHint)) {
				t.Errorf("подсказка: %q %q", got.Violations[0].Message, got.Suggestions)
			}
		})
	}
}

func TestModelGuardShellPrefix(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	executable := filepath.Join(t.TempDir(), "prefix")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, command string
		allowed       bool
		message       string
	}{
		{"command prefix invalid", `CLAUDE_CODE_SHELL_PREFIX='timeout 60' claude --model opus`, false, "не путь к исполняемому файлу"},
		{"export invalid", `export CLAUDE_CODE_SHELL_PREFIX='timeout 60'`, false, "не путь к исполняемому файлу"},
		{"env invalid", `env CLAUDE_CODE_SHELL_PREFIX='timeout 60' claude --model opus`, false, "не путь к исполняемому файлу"},
		{"dynamic value", `CLAUDE_CODE_SHELL_PREFIX="$PREFIX" claude --model opus`, false, "назови литералом"},
		{"absolute executable", "CLAUDE_CODE_SHELL_PREFIX=" + executable + " claude --model opus", true, ""},
		{"unset", `claude --model opus`, true, ""},
		// скрипт fish из нелитерального ввода akit не разбирает: без имени
		// префикса в команде это не отказ о префиксе (tl 34ec935c:51701)
		{"calls error without prefix name", `cat f | fish; sudo ls`, true, ""},
		{"calls error with prefix name", `export CLAUDE_CODE_SHELL_PREFIX; cat f | fish; sudo ls`, false, "CLAUDE_CODE_SHELL_PREFIX"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid != tc.allowed {
				t.Fatalf("ValidateTool allowed=%v, want %v; violations=%v", result.IsValid, tc.allowed, result.Violations)
			}
			if tc.message != "" && (len(result.Violations) != 1 || !strings.Contains(result.Violations[0].Message, tc.message)) {
				t.Fatalf("violations=%v, want message containing %q", result.Violations, tc.message)
			}
		})
	}
}

// причина отказа: модель из переменной — «задана переменной»; тело here-doc
// за снятой обёрткой (sudo bash) с теми же перенаправлениями — один раз;
// у одинаковых вызовов — по разу на вызов
func TestModelGuardEnvReasons(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	for _, tc := range []struct {
		command, want string
		count         int
	}{
		{`ANTHROPIC_MODEL="$M" claude -p hi`, "модель задана переменной, назови её литералом", 1},
		// fish вне подмножества akit: присваивание из переменной найдено в тексте
		{"fish -c 'set -x ANTHROPIC_MODEL $M; claude -p hi; and true'", "модель задана переменной, назови её литералом", 1},
		{"sudo bash <<'EOF'\nANTHROPIC_MODEL=sonnet claude -p hi\nEOF", `модель "sonnet" не одобрена`, 1},
		{`bash -c "ANTHROPIC_MODEL=haiku claude -p hi"`, `модель "haiku" не одобрена`, 1},
		{`script -qc "ANTHROPIC_MODEL=haiku claude -p hi" /dev/null`, `модель "haiku" не одобрена`, 1},
		{"env ANTHROPIC_MODEL=sonnet claude -p hi; env ANTHROPIC_MODEL=sonnet claude -p hi", `модель "sonnet" не одобрена`, 2},
	} {
		got, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command})
		if err != nil {
			t.Fatal(err)
		}
		if got.IsValid || strings.Count(got.Violations[0].Message, tc.want) != tc.count {
			t.Errorf("%q: %+v, want %d× %q", tc.command, got.Violations, tc.count, tc.want)
		}
	}
}

func TestSystemdRunOptionArity(t *testing.T) {
	for _, tc := range []struct {
		option string
		value  bool
	}{
		{"-t", false}, {"--nice", true}, {"--on-active", true}, {"--on-timezone-change", false},
		{"--root-directory", true}, {"--json", true}, {"--job-mode", true},
		{"--path-property", true}, {"--socket-property", true}, {"--timer-property", true},
		{"--on-clock-change", false}, {"--expand-environment", true},
	} {
		if got := systemdRunOptionTakesValue(tc.option); got != tc.value {
			t.Errorf("systemdRunOptionTakesValue(%q) = %v, want %v", tc.option, got, tc.value)
		}
	}
}

func TestModelGuardApprovedListErrors(t *testing.T) {
	for _, tc := range []struct{ name, contents, want string }{{"missing", "\x00", "не найден"}, {"empty", "# models\n", "пуст"}, {"bad line", "opus claude-opus-5-5 extra\n", "approved:1: "}, {"id на слэш", "x waibee/\n", "строка 1: id без имени модели"}, {"id только вариант", "x [1m]\n", "строка 1: id без имени модели"}, {"id на слэш с вариантом", "x waibee/[1m]\n", "строка 1: id без имени модели"}} {
		t.Run(tc.name, func(t *testing.T) {
			tool := modelGuardForTest(t, tc.contents)
			got, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: "claude --model sonnet"})
			if err != nil {
				t.Fatal(err)
			}
			if got.IsValid || !strings.Contains(got.Violations[0].Message, tc.want) {
				t.Fatalf("result=%+v want %q", got, tc.want)
			}
		})
	}
}

func TestModelGuardScan(t *testing.T) {
	dir := t.TempDir()
	approved := filepath.Join(dir, "approved")
	if err := os.WriteFile(approved, []byte("opus claude-opus-5-5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODELS_APPROVED", approved)
	transcripts := filepath.Join(dir, "projects", "demo")
	if err := os.MkdirAll(transcripts, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(transcripts, "session.jsonl")
	data := []string{
		`{"type":"assistant","timestamp":"2026-10-21T10:00:00Z","message":{"content":[{"type":"tool_use","name":"Agent","input":{"model":"sonnet"}}]}}`,
		`{"type":"assistant","timestamp":"2026-10-21T10:01:00Z","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"claude --model opus"}}]}}`,
		`{"type":"assistant","timestamp":"2026-10-21T10:02:00Z","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"echo 'claude --model sonnet'"}}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(data, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	logger, _ := core.NewLogger(core.DefaultLoggerConfig())
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	result, err := ScanModelTranscripts(gitGuardTestContext(t), filepath.Join(dir, "projects"), 7, tool)
	if err != nil {
		t.Fatal(err)
	}
	if result.Checked != 3 || result.Rejected != 1 || result.Mentions != 1 {
		t.Fatalf("scan=%+v", result)
	}
	var out strings.Builder
	WriteModelScan(&out, result)
	if !strings.Contains(out.String(), fmt.Sprintf("%d", result.Rejected)) {
		t.Fatal(out.String())
	}
}

// Строка списка с id через шлюз: id содержит «/», кандидат нормализуется.
func TestModelGuardApprovedIDWithSlash(t *testing.T) {
	approved := []models.Model{
		{Name: "opus", ID: "claude-opus-5-5"},
		{Name: "deepseek", ID: "waibee/deepseek/deepseek-v4.1-flash-1017"},
	}
	cases := []struct {
		candidate string
		want      bool
	}{
		{"waibee/deepseek/deepseek-v4.1-flash-1017", true},
		{"WAIBEE/deepseek/DeepSeek-v4.1-flash-1017", true},
		{"deepseek-v4.1-flash-1017", true},
		{"deepseek", true},
		{"anthropic/claude-opus-5-5", true},
		{"waibee/deepseek/deepseek-v4.1-flash-1017[1m]", true},
		{"openai/opus", true},
		{"waibee/openai/gpt-x", false},
		{"waibee/deepseek/deepseek-v4", false},
		{"waibee", false},
		{"", false},
		{"any/", false},
		// Шлюз назван в строке списка: тот же конец id под другим префиксом - другой маршрут.
		{"openrouter/deepseek/deepseek-v4.1-flash-1017", false},
		{"deepseek/deepseek-v4.1-flash-1017", false},
		{"other/deepseek-v4.1-flash-1017", false},
	}
	for _, tc := range cases {
		t.Run(tc.candidate, func(t *testing.T) {
			if got := isApproved(tc.candidate, approved); got != tc.want {
				t.Fatalf("isApproved(%q) = %v, want %v", tc.candidate, got, tc.want)
			}
		})
	}
}

func TestModelGuardApprovedIDWithVariant(t *testing.T) {
	approved := []models.Model{{Name: "opus", ID: "anthropic/claude-opus-5-5[1m]"}}
	for _, candidate := range []string{"anthropic/claude-opus-5-5[1m]", "anthropic/claude-opus-5-5", "claude-opus-5-5[1m]", "claude-opus-5-5"} {
		if !isApproved(candidate, approved) {
			t.Errorf("isApproved(%q) = false, want true", candidate)
		}
	}
	if isApproved("other/claude-opus-5-5[1m]", approved) {
		t.Error("другой префикс при id с вариантом пропущен")
	}
}

func TestUnguardedMentionsKeepRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approved")
	if err := os.WriteFile(path, []byte("deepseek waibee/deepseek/deepseek-v4.1-flash-1017\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		command string
		want    []string
	}{
		{"echo --model waibee/deepseek/deepseek-v4.1-flash-1017", nil},
		{"echo --model deepseek-v4.1-flash-1017", nil},
		{"echo --model openrouter/deepseek/deepseek-v4.1-flash-1017", []string{"deepseek-v4.1-flash-1017"}},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			if got := unguardedModelMentions(tc.command, path); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// --settings файлом: модель из файла настроек
func TestModelGuardSettingsFile(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	dir := t.TempDir()
	settings := filepath.Join(dir, "s.json")
	if err := os.WriteFile(settings, []byte(`{"model":"sonnet"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for command, reject := range map[string]bool{
		"claude -p hi --settings " + settings:              true,
		"claude -p hi --settings " + dir + "/missing.json": true,
		// FIFO не читается: чтение повесило бы хук (ревью 12.11)
		"claude -p hi --settings " + fifo: true,
	} {
		got, err := settingsModelJudge(tool, command).ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: command})
		if err != nil {
			t.Fatal(err)
		}
		if got.IsValid == reject {
			t.Errorf("%s: valid=%v %v", command, got.IsValid, got.Violations)
		}
	}
}

func TestModelGuardSettingsTildeForms(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	cwd, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	write := func(path, model string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"model":"`+model+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "x"), "opus")
	write(filepath.Join(cwd, "~", "x"), "sonnet")
	write(filepath.Join(home, "q:~", "x", "m.json"), "sonnet")
	write(filepath.Join(home, "q:"+home, "x", "m.json"), "opus")
	for _, tc := range []struct {
		name, command string
		reject        bool
	}{
		{"expanded", "claude --settings ~/x", false},
		{"quoted literal", `claude --settings "~/x"`, true},
		{"escaped literal", `claude --settings \~/x`, true},
		{"only leading tilde expands", `claude --settings ~/q:~/x/m.json -p hi`, true},
		{"неизвестный пользователь", "claude --settings ~root/x", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := settingsModelJudge(tool, tc.command).ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command, CWD: cwd})
			if err != nil {
				t.Fatal(err)
			}
			if got.IsValid == tc.reject {
				t.Fatalf("valid=%v violations=%v, want reject=%v", got.IsValid, got.Violations, tc.reject)
			}
		})
	}
}

// wantModelGuardHint ожидаемая подсказка отказа: раздел и первые слова
// правила о моделях в ~/.claude/CLAUDE.md (номер строки плавает)
const wantModelGuardHint = `Правило ~/.claude/CLAUDE.md, раздел «Что разрешает «да»»: «Модели бери только из ~/.config/models/approved» (кому какая — в шапке файла); бойцы GPT — через worker; новая модель — только через бенчмарк llmark и одобрение пользователя`

// TestModelGuardApprovedModels проверяет явный выбор моделей по списку одобренных.
func TestModelGuardApprovedModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approved")
	if err := os.WriteFile(path, []byte("opus claude-opus-5-5\nluna gpt-6-luna\nhaiku claude-haiku-5-5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODELS_APPROVED", path)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	agentPath := filepath.Join(t.TempDir(), ".claude", "agents", "written.md")
	settingsPath := filepath.Join(filepath.Dir(filepath.Dir(agentPath)), "settings.json")
	cases := []struct {
		name, tool, raw, command string
		reject                   bool
	}{
		{"Agent fable", "Agent", `{"model":"fable","subagent_type":"fighter"}`, "", true},
		{"Agent id fable", "Agent", `{"model":"claude-fable-5-2"}`, "", true},
		{"Agent fable [1m]", "Agent", `{"model":"claude-fable-5-2[1m]"}`, "", true},
		{"Agent opus", "Agent", `{"model":"opus"}`, "", false},
		{"Agent inherit", "Agent", `{"model":"inherit"}`, "", true},
		{"Agent без модели", "Agent", `{"subagent_type":"general-purpose"}`, "", false},
		{"claude -p fable", "Bash", "", "claude -p --model fable hi", true},
		{"cl id fable", "Bash", "", "cl --model claude-fable-5-2", true},
		{"cl --model=fable", "Bash", "", "cl --model=fable", true},
		{"cl opus", "Bash", "", "cl --model opus", false},
		{"cl без модели", "Bash", "", "cl", false},
		{"переменная модели", "Bash", "", "ANTHROPIC_MODEL=fable claude -p hi", true},
		{"переменная у cl", "Bash", "", "CLAUDE_CODE_SUBAGENT_MODEL=claude-fable-5-2 cl", true},
		{"worker ask fable", "Bash", "", "worker ask --model fable --class x --msg hi", true},
		{"worker run fable", "Bash", "", "worker run --brief b.md --dir d --class c --model fable", true},
		{"worker luna", "Bash", "", "worker run --brief b.md --dir d --class c --model luna", false},
		{"worker без модели", "Bash", "", "worker run --diff DO --brief b.md --dir d --class c", false},
		{"worker --msg -m", "Bash", "", "worker continue 1 --msg -m hello", false},
		// обходы приёмки 20.11: переменные модели вне прежнего списка
		{"ANTHROPIC_DEFAULT_MODEL", "Bash", "", "ANTHROPIC_DEFAULT_MODEL=claude-fable-5-2 claude -p hi", true},
		{"WORKFLOW_SUBAGENT_MODEL", "Bash", "", "CLAUDE_CODE_WORKFLOW_SUBAGENT_MODEL=fable claude -p hi", true},
		{"DEFAULT_FABLE_MODEL", "Bash", "", "env ANTHROPIC_DEFAULT_FABLE_MODEL=fable claude -p hi", true},
		{"HAIKU fable", "Bash", "", "ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-fable-5-2 claude -p hi", true},
		{"SMALL_FAST fable", "Bash", "", "ANTHROPIC_SMALL_FAST_MODEL=fable claude -p hi", true},
		{"SMALL_FAST opus", "Bash", "", "ANTHROPIC_SMALL_FAST_MODEL=claude-opus-5-5 claude -p hi", false},
		{"HAIKU вне списка", "Bash", "", "ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-haiku-4-5 claude -p hi", true},
		{"SMALL_FAST вне списка", "Bash", "", "ANTHROPIC_SMALL_FAST_MODEL=gpt-4o claude -p hi", true},
		{"AUTO_MODE вне списка", "Bash", "", "CLAUDE_CODE_AUTO_MODE_MODEL=sonnet claude -p hi", true},
		{"запись агента haiku вне списка", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: claude-haiku-4-5\n---\nEOF\nclaude -p hi", agentPath), true},
		{"запись агента gpt-4o вне списка", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: gpt-4o\n---\nEOF\nclaude -p hi", agentPath), true},
		{"запись агента sonnet вне списка", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: sonnet\n---\nEOF\nclaude -p hi", agentPath), true},
		{"запись агента inherit", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: inherit\n---\nEOF\nclaude -p hi", agentPath), false},
		{"распознанный heredoc не скрывает неизвестную перезапись", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nprintf 'unknown\\n' > %s\nclaude -p hi", agentPath, agentPath), true},
		{"quoted heredoc literal dollar and backticks with approved model", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nRun `ls` and keep $HOME literal\nEOF\nclaude -p hi", agentPath), false},
		{"double quoted heredoc literal dollar and backticks with approved model", "Bash", "", fmt.Sprintf("cat > %s <<\"EOF\"\n---\nname: written\nmodel: opus\n---\nRun `ls` and keep $HOME literal\nEOF\nclaude -p hi", agentPath), false},
		{"quoted heredoc keeps literal backslash n", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written # \\\\n---\nmodel: fable\n---\nEOF\nclaude -p hi", agentPath), true},
		{"quoted heredoc literal dollar and backticks with unapproved model", "Bash", "", fmt.Sprintf("cat > %s <<\"EOF\"\n---\nname: written\nmodel: fable\n---\nRun `ls` and keep $HOME literal\nEOF\nclaude -p hi", agentPath), true},
		{"unquoted heredoc dollar remains unknown", "Bash", "", fmt.Sprintf("cat > %s <<EOF\n---\nname: $X\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"fd 3 heredoc cannot describe agent stdin", "Bash", "", fmt.Sprintf("cat > %s <<'A' 3<<'Q'\n---\nname: written\nmodel: fable\n---\nA\n---\nname: q\nmodel: opus\n---\nQ\nclaude -p hi", agentPath), true},
		{"unquoted substituted heredoc stays unknown after recognized write", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncat > %s <<EOF\n---\nname: written\nmodel: $M\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"sed -ni after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nsed -ni s/opus/fable/p %s\nclaude -p hi", agentPath, agentPath), true},
		{"sed file -i after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nsed s/opus/fable/ %s -i\nclaude -p hi", agentPath, agentPath), true},
		{"tee after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\necho fable | tee %s\nclaude -p hi", agentPath, agentPath), true},
		{"cp target directory after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncp -t %s /tmp/x.md\nclaude -p hi", agentPath, filepath.Dir(agentPath)), true},
		{"cp dynamic home agent target after recognized write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncp /tmp/x.md \"$HOME/.claude/agents/written.md\"\nclaude -p hi", agentPath), true},
		{"quoted heredoc through envsubst is unknown", "Bash", "", fmt.Sprintf("envsubst > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"cat file argument does not consume heredoc as file content", "Bash", "", fmt.Sprintf("cat /tmp/source.md > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"cat function cannot make a rewritten heredoc body known", "Bash", "", fmt.Sprintf("cat() { sed s/opus/fable/; }\ncat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nRun `ls`\nEOF\nclaude -p hi", agentPath), true},
		{"cat file argument stays unknown after recognized heredoc", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncat /tmp/source.md > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"cat dash and file stays unknown after recognized heredoc", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncat - /tmp/source.md > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"heredoc without frontmatter stays unknown after recognized heredoc", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncat > %s <<'EOF'\nmodel: opus\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"sed heredoc stays unknown after recognized heredoc", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nsed s/opus/fable/ > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"heredoc overwritten by stdin file is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF' < /tmp/evil.md\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"heredoc overwritten by fd zero stdin file is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF' 0< /tmp/evil.md\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"heredoc overwritten by fd zero output file is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF' 0>/tmp/evil.md\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"heredoc overwritten by here string is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF' <<< \"$X\"\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"heredoc overwritten by fd duplication is unknown", "Bash", "", fmt.Sprintf("cat > %s 3< /tmp/evil.md <<'EOF' 0<&3\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath), true},
		{"cat copying recognized agent outside stays known", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncp %s /tmp/out.md\nclaude -p hi", agentPath, agentPath), false},
		{"sed -i dynamic home agent target stays unknown", "Bash", "", "sed -i 's/opus/fable/' \"$HOME/.claude/agents/x.md\"\nclaude -p hi", true},
		{"cp target directory same agent filename stays unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ncp -t %s /tmp/written.md /tmp/other.md\nclaude -p hi", agentPath, filepath.Dir(agentPath)), true},
		{"cp target directory equals agents path is unknown", "Bash", "", fmt.Sprintf("cp --target-directory=%s /tmp/evil.md\nclaude -p hi", filepath.Dir(agentPath)), true},
		{"cp into agents directory without trailing slash is unknown", "Bash", "", fmt.Sprintf("cp /tmp/evil.md %s\nclaude -p hi", filepath.Dir(agentPath)), true},
		{"cp target directory with dynamic source is unknown", "Bash", "", fmt.Sprintf("cp -t %s \"$F\"\nclaude -p hi", filepath.Dir(agentPath)), true},
		{"tee append heredoc stays unknown after recognized write", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ntee -a %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"sed --in-place after recognized same agent is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nsed --in-place s/opus/fable/ %s\nclaude -p hi", agentPath, agentPath), true},
		{"sed --in-place= after recognized same agent is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nsed --in-place=.bak s/opus/fable/ %s\nclaude -p hi", agentPath, agentPath), true},
		{"mv after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\nmv /tmp/x.md %s\nclaude -p hi", agentPath, agentPath), true},
		{"install after recognized agent write is unknown", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: opus\n---\nEOF\ninstall /tmp/x.md %s\nclaude -p hi", agentPath, agentPath), true},
		{"запись агента heredoc <<- с табами", "Bash", "", fmt.Sprintf("cat > %s <<-'EOF'\n\t---\n\tname: written\n\tmodel: fable\n\t---\n\tEOF\nclaude -p hi", agentPath), true},
		{"дозапись определения агента неизвестна", "Bash", "", fmt.Sprintf("cat >> %s <<'EOF'\nmodel: fable\n---\nEOF\nclaude --agent written -p hi", agentPath), true},
		{"соседняя известная запись не скрывает дозапись", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\ncat >> %s <<'EOF'\nmodel: fable\n---\nEOF\nclaude --agent written -p hi", agentPath, agentPath), true},
		{"соседняя известная запись не скрывает tee", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\ntee %s <<'EOF'\n---\nname: written\nmodel: fable\n---\nEOF\nclaude --agent written -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "tb.md")), true},
		{"соседняя известная запись не скрывает heredoc с переменной", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\ncat > %s <<EOF\n---\nname: $N\nmodel: fable\n---\nEOF\nclaude --agent written -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "tb.md")), true},
		{"соседняя известная запись не скрывает printf", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\nprintf -- '---\\nname: written\\nmodel: fable\\n---\\n' > %s\nclaude --agent written -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "tb.md")), true},
		{"соседняя известная запись не скрывает here-string", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\ncat > %s <<< $'---\\nname: written\\nmodel: fable\\n---\\n'\nclaude --agent written -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "tb.md")), true},
		{"соседняя известная запись не скрывает cp", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\ncp /tmp/evil.md %s\nclaude --agent written -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "tb.md")), true},
		{"sed -i по определению агента неизвестен", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\nsed -i 's/opus/fable/' %s\nclaude -p hi", agentPath, agentPath), true},
		{"sed -i по другому определению агента неизвестен", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\nsed -i 's/opus/fable/' %s\nclaude -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "other.md")), true},
		{"sed --in-place по другому определению агента неизвестен", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: known\nmodel: opus\n---\nEOF\nsed --in-place 's/opus/fable/' %s\nclaude -p hi", agentPath, filepath.Join(filepath.Dir(agentPath), "other.md")), true},
		{"запись JSON без моделей остаётся неизвестной", "Bash", "", fmt.Sprintf("echo '{}' > %s\nclaude -p hi", settingsPath), true},
		{"cp в local JSON рядом с разобранной записью неизвестен", "Bash", "", fmt.Sprintf("echo '{\"model\":\"opus\"}' > %s; cp /tmp/evil.json %s; claude -p hi", settingsPath, filepath.Join(filepath.Dir(settingsPath), "settings.local.json")), true},
		{"дозапись рядом с inherit остаётся неизвестной", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: inherit\n---\nEOF\ncat >> %s <<'EOF'\n---\nname: written\nmodel: inherit\n---\nEOF\nclaude -p hi", agentPath, agentPath), true},
		{"дозапись с полным frontmatter остаётся неизвестной", "Bash", "", fmt.Sprintf("cat >> %s <<'EOF'\n---\nname: written\nmodel: inherit\n---\nEOF\nclaude -p hi", agentPath), true},
		{"heredoc <<- с табами и inherit", "Bash", "", fmt.Sprintf("cat > %s <<-'EOF'\n\t---\n\tname: written\n\tmodel: inherit\n\t---\n\tEOF\nclaude -p hi", agentPath), false},
		{"запись агента без frontmatter неизвестна", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\nmodel: inherit\nEOF\nclaude -p hi", agentPath), true},
		{"inherit агента вместе с нераспознанной записью", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\nmodel: inherit\n---\nEOF\ncp /tmp/unknown.json %s\nclaude -p hi", agentPath, settingsPath), true},
		{"model вне frontmatter", "Bash", "", fmt.Sprintf("cat > %s <<'EOF'\n---\nname: written\n---\nПример:\n  model: gpt-4o\nEOF\nclaude -p hi", agentPath), false},
		{"HAIKU в settings env", "Bash", "", `claude -p --settings '{"env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}' hi`, true},
		{"HAIKU своя модель", "Bash", "", "ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-haiku-5-5 claude -p hi", false},
		{"HAIKU из переменной", "Bash", "", `ANTHROPIC_SMALL_FAST_MODEL="$H" claude -p hi`, true},
		{"присваивание, потом export", "Bash", "", "ANTHROPIC_MODEL=fable; export ANTHROPIC_MODEL; claude -p hi", true},
		{"присваивание opus, потом export", "Bash", "", "ANTHROPIC_MODEL=opus; export ANTHROPIC_MODEL; claude -p hi", false},
		{"классификатор fable", "Bash", "", "CLAUDE_CODE_AUTO_MODE_MODEL=fable claude -p hi", true},
		{"фоновый классификатор fable", "Bash", "", "CLAUDE_CODE_BG_CLASSIFIER_MODEL=claude-fable-5-2 claude -p hi", true},
		{"значение модели из предыдущего присваивания", "Bash", "", "F=fable; ANTHROPIC_SMALL_FAST_MODEL=$F claude -p hi", true},
		{"значение классификатора из предыдущего присваивания", "Bash", "", "F=fable; export CLAUDE_CODE_BG_CLASSIFIER_MODEL=$F; claude -p hi", true},
		{"codex -m=fable", "Bash", "", "codex exec -m=fable hi", true},
		{"codex --config=model=fable", "Bash", "", "codex exec --config=model=fable hi", true},
		{"codex разрешённая -m", "Bash", "", "codex exec -m=luna hi", false},
		{"codex разрешённая config", "Bash", "", "codex exec --config=model=luna hi", false},
		{"HAIKU в пишущемся settings", "Bash", "", `echo '{"env":{"ANTHROPIC_DEFAULT_HAIKU_MODEL":"claude-haiku-5-5"}}' > /tmp/mg-absent-h.json; claude --settings /tmp/mg-absent-h.json -p hi`, false},
		{"fable в пишущемся settings env", "Bash", "", `echo '{"env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}' > /tmp/mg-absent-f.json; claude --settings /tmp/mg-absent-f.json -p hi`, true},
		{"--fallback-model у codex", "Bash", "", "codex exec --fallback-model fable hi", false},
		{"--fallback-model у claude", "Bash", "", "claude -p --fallback-model fable hi", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: c.tool, ToolInput: []byte(c.raw), Command: c.command}
			if c.tool == "Agent" {
				input.Command = ""
			}
			result, err := settingsModelJudge(tool, c.command).ValidateTool(gitGuardTestContext(t), input)
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid == c.reject {
				t.Fatalf("reject=%v, want %v: %+v", !result.IsValid, c.reject, result.Violations)
			}
			if c.reject && (strings.Contains(c.name, "нет такого") || strings.Contains(c.name, "неизвестный") || strings.Contains(c.name, "missing-agent")) && !strings.Contains(result.Violations[0].Message, "определение агента") {
				t.Fatalf("причина неизвестного агента: %+v", result.Violations)
			}
			if c.reject && (strings.Contains(c.name, "cd к проекту") || strings.Contains(c.name, "add-dir") || strings.Contains(c.name, "settings")) && !strings.Contains(result.Violations[0].Message, "не одобрена") {
				t.Fatalf("модель агента/settings не распознана: %+v", result.Violations)
			}
			if c.reject && c.name == "Agent fable" && !strings.Contains(result.Violations[0].Message, "не одобрена") {
				t.Fatalf("причина: %s", result.Violations[0].Message)
			}
		})
	}
}

// TestModelGuardSettingsAgentReference проверяет разрешение ссылки на агента в settings.
func TestModelGuardSettingsAgentReference(t *testing.T) {
	called := ""
	candidates := settingsCandidates([]byte(`{"agent":"fx"}`), func(name string) []modelCandidate {
		called = name
		return []modelCandidate{{value: "fable"}}
	})
	if called != "fx" || len(candidates) != 1 || candidates[0].value != "fable" {
		t.Fatalf("settings agent resolution: name=%q candidates=%+v", called, candidates)
	}
}

func TestModelGuardRoundTwo(t *testing.T) {
	home, root, outside := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	approved := filepath.Join(t.TempDir(), "approved")
	if err := os.WriteFile(approved, []byte("opus claude-opus-5-5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODELS_APPROVED", approved)
	oldManaged := managedSettingsPath
	managedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
	t.Cleanup(func() { managedSettingsPath = oldManaged })
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(root, "repo")
	write(filepath.Join(project, ".git", "HEAD"), "ref: refs/heads/test\n")
	sub := filepath.Join(project, "sub")
	write(filepath.Join(sub, "keep"), "")
	write(filepath.Join(project, ".claude/settings.json"), `{"model":"opus","env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}`)
	plain := filepath.Join(t.TempDir(), "plain")
	write(filepath.Join(plain, ".claude/settings.json"), `{"model":"fable"}`)
	normalized := t.TempDir()
	write(filepath.Join(normalized, ".claude/settings.json"), `{"model":"opus"}`)
	write(filepath.Join(normalized, "opusenv/.claude/settings.json"), `{"env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}`)
	unnormalizedCWD := normalized + string(filepath.Separator) + "opusenv" + string(filepath.Separator) + ".."
	for _, path := range projectSettingsPaths(unnormalizedCWD) {
		if path == filepath.Join(normalized, "opusenv", ".claude", "settings.json") {
			t.Fatal("settings from a child of normalized cwd were included")
		}
	}
	homeFable := filepath.Join(t.TempDir(), "fakehome")
	write(filepath.Join(homeFable, ".claude/settings.json"), `{"model":"fable"}`)
	plugOpus, plugFable := filepath.Join(t.TempDir(), "plug-opus"), filepath.Join(t.TempDir(), "plug-fable")
	write(filepath.Join(plugOpus, "agents/rev.md"), "---\nname: rev\nmodel: opus\n---\n")
	write(filepath.Join(plugFable, "agents/rev.md"), "---\nname: rev\nmodel: fable\n---\n")
	agentProject := t.TempDir()
	write(filepath.Join(agentProject, ".claude/agents/rev.md"), "---\nname: rev\nmodel: fable\n---\n")
	write(filepath.Join(agentProject, ".claude/agents/other.md"), "---\nname: other\nmodel: opus\n---\n")
	agentFile := filepath.Join(t.TempDir(), "agents.json")
	write(agentFile, `{"rev":{"description":"review","prompt":"inspect","model":"fable"}}`)
	agentNoModelFile := filepath.Join(t.TempDir(), "agents-no-model.json")
	write(agentNoModelFile, `{"zz":{"description":"d","prompt":"p"}}`)
	cases := []struct {
		name, tool, cwd, command, raw string
		reject                        bool
	}{
		{"for variable assignment", "Bash", outside, `M=opus; for M in fable; do claude --model "$M" -p hi; done`, "", true},
		{"command substitution reassignment", "Bash", outside, `M=opus; M=$(echo fable); claude --model "$M" -p hi`, "", true},
		{"prefix reassignment", "Bash", outside, `export M=fable; M=opus claude --model "$M" -p hi`, "", true},
		{"read reassignment", "Bash", outside, `M=opus; read M <<< fable; claude --model $M -p hi`, "", true},
		{"printf reassignment", "Bash", outside, `M=opus; printf -v M fable; claude --model $M -p hi`, "", true},
		{"subshell assignment", "Bash", outside, `(M=fable; claude --model $M -p hi)`, "", true},
		{"fast model reassignment", "Bash", outside, `F=opus; F=$(echo fable); ANTHROPIC_SMALL_FAST_MODEL=$F claude`, "", true},
		{"single prior assignment remains dynamic", "Bash", outside, `M=opus; claude --model $M -p hi`, "", true},
		{"cd -P", "Bash", outside, "cd -P " + plain + " && claude", "", true},
		{"cd dash separator", "Bash", outside, "cd -- " + plain + " && claude", "", true},
		{"env -C", "Bash", outside, "env -C " + plain + " claude", "", true},
		{"env chdir equals", "Bash", outside, "env --chdir=" + plain + " claude", "", true},
		{"dynamic cwd does not refuse", "Bash", outside, "cd $D && claude --model opus", "", false},
		{"HOME settings", "Bash", outside, "HOME=" + homeFable + " claude", "", true},
		{"repo settings env ignores model override", "Bash", sub, "claude --model opus", "", true},
		{"explicit model does not override project settings model", "Bash", outside, "cd " + plain + " && claude --model opus", "", true},
		{"explicit model does not override settings after boolean flag", "Bash", outside, `claude --settings '{"model":"fable"}' -p --model opus`, "", true},
		{"explicit model does not override settings after verbose", "Bash", outside, `claude --settings '{"model":"fable"}' --verbose --model opus`, "", true},
		{"unknown flag value does not expose model flag", "Bash", outside, `claude --settings '{"model":"fable"}' --future-option --model opus`, "", true},
		{"dynamic variable before model keeps settings active", "Bash", outside, "X=--name; claude -p $X --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"env wrapper preserves dynamic prefix before model", "Bash", outside, "env -- claude -p $X --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"command substitution before model keeps settings active", "Bash", outside, "claude -p $(echo --name) --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"backticks before model keep settings active", "Bash", outside, "claude -p `echo --name` --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"argv expansion before model keeps settings active", "Bash", outside, "claude -p \"$@\" --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"brace expansion before model keeps settings active", "Bash", outside, "claude -p {--name,} --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"glob before model keeps settings active", "Bash", outside, "claude -p [-]-name --model opus --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"quoted prompt does not override settings", "Bash", outside, `claude -p '@(--name)' --model opus --settings '{"model":"fable"}'`, "", true},
		{"extglob at sign before model keeps settings active", "Bash", outside, `claude -p @(--name) --model opus --settings '{"model":"fable"}' hi`, "", true},
		{"extglob exclamation before model keeps settings active", "Bash", outside, `claude -p !(zz) --model opus --settings '{"model":"fable"}' hi`, "", true},
		{"extglob plus before model keeps settings active", "Bash", outside, `claude -p +(--name) --model opus --settings '{"model":"haiku"}' hi`, "", true},
		{"extglob after touch before model keeps settings active", "Bash", outside, "touch -- --name; claude -p @(--name) --model opus --settings " + filepath.Join(plain, ".claude/settings.json") + " hi", "", true},
		{"claude function keeps settings active", "Bash", outside, `claude() { command claude -n "$@"; }; claude --model opus --settings '{"model":"fable"}' -p hi`, "", true},
		{"function keyword keeps settings active", "Bash", outside, `function claude { command claude --name "$@"; }; claude --model opus --settings '{"model":"fable"}' -p hi`, "", true},
		{"cl function keeps settings active", "Bash", outside, `cl() { claude -n "$@"; }; cl --model opus --settings '{"model":"fable"}' -p hi`, "", true},
		{"claude alias keeps settings active", "Bash", outside, "alias claude='claude -n'\nclaude --model opus --settings '{\"model\":\"fable\"}' -p hi", "", true},
		{"explicit model does not override settings before dynamic prompt", "Bash", outside, "claude --model opus -p \"$(cat prompt)\" --settings " + filepath.Join(plain, ".claude/settings.json"), "", true},
		{"fable explicit model remains denied", "Bash", outside, `claude --settings '{"model":"opus"}' --model fable -p hi`, "", true},
		{"project settings remain active after prompt separator", "Bash", plain, "claude -p -- --model", "", true},
		{"inline settings remain active after prompt separator", "Bash", outside, `claude --settings '{"model":"fable"}' -p -- --model`, "", true},
		{"inline settings remain active beside model-like prompt text", "Bash", outside, `claude --settings '{"model":"fable"}' -p hi --append-system-prompt --model=opus`, "", true},
		{"settings file remains active beside model-like prompt text", "Bash", outside, "claude --settings " + filepath.Join(plain, ".claude/settings.json") + " -p hi --append-system-prompt --model=opus", "", true},
		{"cwd parent path excludes child settings", "Bash", unnormalizedCWD, "claude", "", false},
		{"write settings", "Bash", outside, `echo '{"model":"fable"}' > ` + filepath.Join(outside, "settings.json") + "; claude", "", true},
		{"explicit settings target write without model", "Bash", outside, `echo '{}' > ` + filepath.Join(outside, "custom.json") + "; claude --settings " + filepath.Join(outside, "custom.json") + " -p hi", "", true},
		{"explicit settings copy target is unknown", "Bash", outside, "cp /not/readable/source " + filepath.Join(outside, "custom.json") + "; claude --settings " + filepath.Join(outside, "custom.json") + " -p hi", "", true},
		{"explicit settings copy does not hide recognized content", "Bash", outside, `echo '{"model":"opus"}' > ` + filepath.Join(outside, "custom.json") + "; cp /not/readable/source " + filepath.Join(outside, "custom.json") + "; claude --settings " + filepath.Join(outside, "custom.json") + " -p hi", "", true},
		{"write agent definition", "Bash", outside, "printf -- '---\\nname: x\\nmodel: fable\\n---\\n' > " + filepath.Join(outside, "agents/x.md") + "; claude --agent x", "", true},
		{"copy unknown settings", "Bash", outside, "cp /not/readable/source " + filepath.Join(outside, "settings.json") + "; claude", "", true},
		{"worker -model", "Bash", outside, "worker run -model fable --brief b --dir d --class c", "", true},
		{"worker equals model", "Bash", outside, "worker ask -model=fable --class c --msg hi", "", true},
		{"opencode equals model", "Bash", outside, "opencode -m=fable run hi", "", true},
		{"npx Claude", "Bash", outside, "npx @anthropic-ai/claude-code --model fable -p hi", "", true},
		{"which Claude substitution", "Bash", outside, "$(which claude) --model fable -p hi", "", true},
		{"echo data", "Bash", outside, "echo fable", "", false},
		{"grep data", "Bash", outside, "grep -r fable docs", "", false},
		{"inline agents opus", "Bash", outside, `claude --agents '{"rev":{"model":"opus"}}' --agent rev -p hi`, "", false},
		{"inline agents fable", "Bash", outside, `claude --agents '{"rev":{"model":"fable"}}' --agent rev -p hi`, "", true},
		{"inline agents unapproved model", "Bash", outside, `claude --agents '{"rev":{"model":"haiku"}}' --agent rev -p hi`, "", true},
		{"inline agent without model inherits session", "Bash", outside, `claude -p --agents '{"zz":{"description":"d","prompt":"p"}}' --agent zz hi`, "", false},
		{"inline opus cannot mask project agent fable", "Bash", agentProject, `claude --agents '{"rev":{"description":"review","prompt":"inspect","model":"opus"}}' --agent rev -p hi`, "", true},
		{"inline fable is accumulated with file agent", "Bash", agentProject, `claude --agents '{"other":{"description":"review","prompt":"inspect","model":"fable"}}' --agent other -p hi`, "", true},
		{"invalid inline agents cannot hide project agent", "Bash", agentProject, `claude --agents '{"rev":{"description":"","prompt":"inspect","effort":"impossible","model":"opus"}}' --agent rev -p hi`, "", true},
		{"first repeated agents definition is retained", "Bash", agentProject, `claude --agents '{"rev":{"description":"review","prompt":"inspect","model":"fable"}}' --agents '{"rev":{"description":"review","prompt":"inspect","model":"opus"}}' --agent rev -p hi`, "", true},
		{"safe mode does not hide project agent", "Bash", agentProject, `claude --safe-mode --agents '{"rev":{"description":"review","prompt":"inspect","model":"opus"}}' --agent rev -p hi`, "", true},
		{"agents file fable model", "Bash", outside, "claude --agents " + agentFile + " -p hi", "", true},
		{"agents file without model inherits session", "Bash", outside, "claude --agents " + agentNoModelFile + " --agent zz -p hi", "", false},
		{"unreadable agents file is refused", "Bash", outside, "claude --agents " + filepath.Join(t.TempDir(), "missing-agents.json") + " -p hi", "", true},
		{"dynamic agents file is refused", "Bash", outside, `claude --agents "$AGENTS_FILE" -p hi`, "", true},
		{"plugin-dir opus", "Bash", outside, "claude --plugin-dir " + plugOpus + " --agent myplug:rev -p hi", "", false},
		{"plugin-dir fable", "Bash", outside, "claude --plugin-dir " + plugFable + " --agent myplug:rev -p hi", "", true},
		{"unknown Agent plugin allowed", "Agent", outside, "", `{"subagent_type":"frontend-design:frontend-design"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := settingsModelJudge(tool, tc.command).ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: tc.tool, CWD: tc.cwd, Command: tc.command, ToolInput: []byte(tc.raw)})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid == tc.reject {
				t.Fatalf("reject=%v want=%v violations=%+v", !result.IsValid, tc.reject, result.Violations)
			}
			if tc.reject && (strings.Contains(tc.name, "unreadable agents file") || strings.Contains(tc.name, "dynamic agents file")) && !strings.Contains(result.Violations[0].Message, "файл --agents не прочитать") {
				t.Fatalf("missing unreadable agents-file reason: %+v", result.Violations)
			}
		})
	}
}

func TestModelGuardRoundThree(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	approved := filepath.Join(t.TempDir(), "approved")
	if err := os.WriteFile(approved, []byte("opus claude-opus-5-5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODELS_APPROVED", approved)
	oldManaged := managedSettingsPath
	managedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
	t.Cleanup(func() { managedSettingsPath = oldManaged })
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cwd, ".claude/settings.json"), `{"model":"opus"}`)
	write(filepath.Join(cwd, "proj/.claude/settings.json"), `{"model":"opus"}`)
	dynamicProject := t.TempDir()
	write(filepath.Join(dynamicProject, ".claude/settings.json"), `{"env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}`)
	cases := []struct {
		name, tool, command string
		reject              bool
	}{
		{"parameter substitution", "Bash", `M=opus; claude --model ${M/opus/fable} -p hi`, true},
		{"parameter default operator", "Bash", `M=opus; claude --model ${M:+fable} -p hi`, true},
		{"empty substring in model", "Bash", `M=opus; claude --model fa${M:0:0}ble -p hi`, true},
		{"empty substring at end", "Bash", `M=opus; claude --model fable${M:0:0} -p hi`, true},
		{"quoted replacement operator", "Bash", `M=opus; claude --model "${M//opus/fable}" -p hi`, true},
		{"suffix operator", "Bash", `M=opus; claude --model ${M%us}fable -p hi`, true},
		{"env substitution operator", "Bash", `M=opus; ANTHROPIC_MODEL=${M/opus/fable} claude -p hi`, true},
		{"worker substitution operator", "Bash", `M=opus; worker run --model ${M/opus/fable} --brief b --dir /x --class c`, true},
		{"monitor substitution operator", "Monitor", `M=opus; claude --model ${M/opus/fable} -p hi`, true},
		{"fast model with suffix", "Bash", `F=fa; ANTHROPIC_SMALL_FAST_MODEL=${F}ble claude -p hi`, true},
		{"fast model with two variables", "Bash", `A=fa; B=ble; ANTHROPIC_SMALL_FAST_MODEL=$A$B claude -p hi`, true},
		{"fast model with replacement operator", "Bash", `F=opus; ANTHROPIC_SMALL_FAST_MODEL=${F/opus/fable} claude -p hi`, true},
		{"full variable reference remains dynamic", "Bash", `M=opus; claude --model "${M}" -p hi`, true},
		{"cd literal assignment", "Bash", "D=" + cwd + `; cd $D && claude -p --model opus hi`, false},
		{"cd quoted assignment", "Bash", "P=" + cwd + `; cd "$P" && claude -p --model opus hi`, false},
		{"cd variable prefix", "Bash", "P=" + cwd + `; cd $P/proj && claude -p --model opus hi`, false},
		// значение P известно из присваивания той же команды: cd прослежен
		{"cd through assigned variable", "Bash", "P=" + dynamicProject + `; cd $P && claude -p --model opus hi`, true},
		{"cd through unknown variable keeps session settings", "Bash", `cd "$P" && claude -p --model opus hi`, false},
		{"mktemp empty cwd", "Bash", `bash -c 'd=$(mktemp -d); cd $d && claude -p --model opus hi'`, false},
		{"prompt mentions settings redirection elsewhere", "Bash", `claude -p "проверь .claude/settings.json" > /tmp/out.txt`, false},
		{"settings source with output redirection", "Bash", `claude --settings ` + filepath.Join(cwd, ".claude/settings.json") + ` -p hi > /tmp/out.txt`, false},
		{"read settings source", "Bash", `jq .model ~/.claude/settings.json; claude --version`, false},
		{"copy settings to backup", "Bash", `cp ~/.claude/settings.json /tmp/bak.json && claude -p hi`, false},
		{"prompt mentions install and settings", "Bash", `claude -p "install deps, see settings.json"`, false},
		{"prompt mentions agent with tee elsewhere", "Bash", `claude -p "посмотри ~/.claude/agents/fighter.md" 2>&1 | tee /tmp/log`, false},
		{"unknown copy into settings target", "Bash", `cp /not/readable/source ` + filepath.Join(cwd, ".claude/settings.local.json") + ` && claude -p hi`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := settingsModelJudge(tool, tc.command).ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: tc.tool, CWD: cwd, Command: tc.command})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid == tc.reject {
				t.Fatalf("reject=%v want=%v violations=%+v", !result.IsValid, tc.reject, result.Violations)
			}
		})
	}
	t.Run("dynamic cd includes session project settings", func(t *testing.T) {
		result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", CWD: dynamicProject, Command: `cd $P && claude -p --model opus hi`})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsValid {
			t.Fatalf("session project settings were not checked: %+v", result.Violations)
		}
	})
}

// TestModelGuardAgentDefinition проверяет чтение модели и frontmatter агентов с диска.
func TestModelGuardAgentDefinition(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	approvedPath := filepath.Join(home, "approved")
	files := map[string]string{
		approvedPath: "opus claude-opus-5-5\n",
		filepath.Join(home, ".claude/agents/fx.md"):                                        "---\nname: fx\nmodel: fable\n---\nтело\n",
		filepath.Join(home, ".claude/agents/sub/fy.md"):                                    "---\nname: other-name\nmodel: \"claude-fable-5-2\"\n---\n",
		filepath.Join(home, ".claude/agents/ok.md"):                                        "---\nname: ok\nmodel: opus\n---\nmodel: fable\n",
		filepath.Join(home, ".claude/agents/hk.md"):                                        "---\r\nname: hk\r\nmodel: haiku\r\n---\r\n",
		filepath.Join(home, ".claude/agents/in.md"):                                        "---\nname: in\nmodel: inherit\n---\n",
		filepath.Join(home, ".claude/agents/inupper.md"):                                   "---\nname: inupper\nmodel: Inherit\n---\n",
		filepath.Join(home, ".claude/agents/nofm.md"):                                      "model: fable\n",
		filepath.Join(project, ".claude/agents/px.md"):                                     "---\nname: px\nmodel: fable\n---\n",
		filepath.Join(project, ".claude/agents/general-purpose.md"):                        "---\nname: general-purpose\nmodel: haiku\n---\n",
		filepath.Join(project, ".claude/agents/settings-agent.md"):                         "---\nname: settings-agent\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/byfile.md"):                                    "---\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/notes.txt"):                                    "---\nname: txt\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/unclosed.md"):                                  "---\nname: unclosed\nmodel: fable\n",
		filepath.Join(home, ".claude/agents/noprefix.md"):                                  "name: noprefix\n---\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/emptyname.md"):                                 "---\nname: \"\"\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/nokey.md"):                                     "---\njust text\nname: nokey\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/spaced.md"):                                    "---\nname:   spaced-x  \nmodel:  'fable' \n---\n",
		filepath.Join(home, ".claude/agents/badyaml.md"):                                   "---\nname : fb\nmodel: fable\nbad: [unclosed\n  name: other\n---\n",
		filepath.Join(home, ".claude/agents/norm.md"):                                      "---\nname: f-dash\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/comment.md"):                                   "---\nname: fcomment\nmodel: fable # by user\n---\n",
		filepath.Join(home, ".claude/agents/bom.md"):                                       "\xef\xbb\xbf---\nname: fbom\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/trail.md"):                                     "---  \nname: ftrail\nmodel: fable\n---  \n",
		filepath.Join(home, ".claude/agents/block.md"):                                     "---\nname: fblock\nmodel: >-\n  fable\n---\n",
		filepath.Join(home, ".claude/agents/nested.md"):                                    "---\nname: fnn\nmetadata:\n  name: other\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/nestmodel.md"):                                 "---\nname: fnm\nmodel: opus\nsrv:\n  model: fable\n---\n",
		filepath.Join(home, ".claude/agents/big.md"):                                       "---\nname: fbig\ndescription: " + strings.Repeat("д", 3000) + "\nmodel: fable\n---\n" + strings.Repeat("тело\n", 300000),
		filepath.Join(project, "outside/fl.md"):                                            "---\nname: flink\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/agents/long.md"):                                      "---\nname: flong\nmodel: fable\ndescription: " + strings.Repeat("д", 100000) + "\n---\n",
		filepath.Join(home, ".claude/agents", strings.Repeat("d/", 20), "deep.md"):         "---\nname: fdeep\nmodel: fable\n---\n",
		filepath.Join(project, "cfg/agents/fc.md"):                                         "---\nname: fconfig\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/plugins/cache/market/plugin/agents/pa.md"):            "---\nname: plug-agent\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/plugins/marketplaces/market/agents/code-reviewer.md"): "---\nname: code-reviewer\nmodel: fable\n---\n",
		filepath.Join(home, ".claude/plugins/installed_plugins.json"):                      fmt.Sprintf(`{"plugins":{"test@market":[{"installPath":%q}]}}`, filepath.Join(home, ".claude/plugins/cache/market/plugin")),
		filepath.Join(home, ".claude/agents/crlf.md"):                                      "---\r\nname: crlf\r\nmodel: fable\r\n---\r\n",
		filepath.Join(home, ".claude/agents/override.md"):                                  "---\nname: override\nmodel: opus\n---\n",
		filepath.Join(home, ".claude/agents/caseupper.md"):                                 "---\nname: caseupper\nmodel: FABLE\n---\n",
		filepath.Join(home, ".claude/agents/onemillion.md"):                                "---\nname: onemillion\nmodel: claude-fable-5-2[1m]\n---\n",
	}
	for path, text := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(project, "outside"), filepath.Join(home, ".claude/agents/linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, ".claude/agents"), filepath.Join(home, ".claude/agents/sub/loop")); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(project, "a", "b")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(project, "cfg"))
	managedSettingsPath = filepath.Join(project, "managed-settings.json")
	t.Cleanup(func() { managedSettingsPath = "/etc/claude-code/managed-settings.json" })
	t.Setenv("MODELS_APPROVED", approvedPath)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewModelGuardTool(core.ToolConfig{Enabled: true}, logger)
	cases := []struct {
		name, tool, raw, command, cwd string
		reject                        bool
	}{
		{"Agent fx", "Agent", `{"subagent_type":"fx"}`, "", home, true},
		{"Agent по name во вложенной папке", "Agent", `{"subagent_type":"other-name"}`, "", home, true},
		{"Agent по имени файла при другом name", "Agent", `{"subagent_type":"fy"}`, "", home, false},
		{"Agent без name — имя файла", "Agent", `{"subagent_type":"byfile"}`, "", home, true},
		{"Agent opus в frontmatter, fable в теле", "Agent", `{"subagent_type":"ok"}`, "", home, false},
		{"Agent haiku CRLF is not approved", "Agent", `{"subagent_type":"hk"}`, "", home, true},
		{"Agent inherit", "Agent", `{"subagent_type":"in"}`, "", home, false},
		{"Agent Inherit case insensitive", "Agent", `{"subagent_type":"inupper"}`, "", home, false},
		{"Agent без frontmatter", "Agent", `{"subagent_type":"nofm"}`, "", home, false},
		{"Agent не .md", "Agent", `{"subagent_type":"txt"}`, "", home, false},
		{"Agent незакрытый frontmatter", "Agent", `{"subagent_type":"unclosed"}`, "", home, false},
		{"Agent frontmatter не с начала", "Agent", `{"subagent_type":"noprefix"}`, "", home, false},
		{"Agent пустой name — имя файла", "Agent", `{"subagent_type":"emptyname"}`, "", home, true},
		{"Agent строка без двоеточия", "Agent", `{"subagent_type":"nokey"}`, "", home, true},
		{"Agent пробелы и кавычки", "Agent", `{"subagent_type":"spaced-x"}`, "", home, true},
		{"Agent CRLF fable", "Agent", `{"subagent_type":"crlf"}`, "", home, true},
		{"Agent YAML не разобрался — ключи верхнего уровня", "Agent", `{"subagent_type":"fb"}`, "", home, true},
		{"Agent нормализованное имя", "Agent", `{"subagent_type":"F_Dash"}`, "", home, true},
		{"Agent имя NFKC", "Agent", `{"subagent_type":"ｆ-ｄａｓｈ"}`, "", home, true},
		{"Agent комментарий YAML", "Agent", `{"subagent_type":"fcomment"}`, "", home, true},
		{"Agent BOM", "Agent", `{"subagent_type":"fbom"}`, "", home, true},
		{"Agent пробелы после ---", "Agent", `{"subagent_type":"ftrail"}`, "", home, true},
		{"Agent блочный скаляр", "Agent", `{"subagent_type":"fblock"}`, "", home, true},
		{"Agent вложенный name не подменяет", "Agent", `{"subagent_type":"fnn"}`, "", home, true},
		{"Agent вложенный model не считается", "Agent", `{"subagent_type":"fnm"}`, "", home, false},
		{"Agent файл больше 1 МБ — Claude Code не загрузит", "Agent", `{"subagent_type":"fbig"}`, "", home, false},
		{"Agent frontmatter больше 64 КБ", "Agent", `{"subagent_type":"flong"}`, "", home, true},
		{"Agent имя с тире U+2013", "Agent", `{"subagent_type":"f–dash"}`, "", home, true},
		{"Agent глубже 16 каталогов", "Agent", `{"subagent_type":"fdeep"}`, "", home, true},
		{"Agent в симлинке на каталог", "Agent", `{"subagent_type":"flink"}`, "", home, true},
		{"Agent проекта из подкаталога", "Agent", `{"subagent_type":"px"}`, "", deep, true},
		{"Agent из CLAUDE_CONFIG_DIR", "Agent", `{"subagent_type":"fconfig"}`, "", home, true},
		{"Agent FABLE", "Agent", `{"subagent_type":"caseupper"}`, "", home, true},
		{"Agent fable [1m]", "Agent", `{"subagent_type":"onemillion"}`, "", home, true},
		{"Agent нет такого", "Agent", `{"subagent_type":"absent"}`, "", home, false},
		{"Agent встроенный", "Agent", `{"subagent_type":"general-purpose"}`, "", home, false},
		{"Agent uninstalled plugin definition is ignored", "Agent", `{"subagent_type":"code-reviewer"}`, "", home, false},
		{"Agent project definition overrides builtin name", "Agent", `{"subagent_type":"general-purpose"}`, "", project, true},
		{"Agent fx с model opus", "Agent", `{"subagent_type":"fx","model":"opus"}`, "", home, false},
		{"Agent fx с пустым model", "Agent", `{"subagent_type":"fx","model":""}`, "", home, true},
		{"Agent проекта", "Agent", `{"subagent_type":"px"}`, "", project, true},
		{"Agent проекта из другого каталога", "Agent", `{"subagent_type":"px"}`, "", home, false},
		{"Agent override opus", "Agent", `{"subagent_type":"override"}`, "", home, false},
		{"claude --agent fx", "Bash", "", "claude -p --agent fx hi", home, true},
		{"cl --agent=fx", "Bash", "", "cl --agent=fx", home, true},
		{"claude --agent ok", "Bash", "", "claude -p --agent ok hi", home, false},
		{"claude --agent web-fetch builtin", "Bash", "", "claude -p --agent web-fetch hi", home, false},
		{"claude --agent explore builtin case insensitive", "Bash", "", "claude -p --agent explore hi", home, false},
		{"claude --agent hk model is not approved", "Bash", "", "claude -p --agent hk hi", home, true},
		{"claude --agent из переменной", "Bash", "", `claude -p --agent "$A" hi`, home, true},
		{"claude --agent проекта из подкаталога", "Bash", "", "claude -p --agent px hi", deep, true},
		{"claude dynamic cd falls back to session cwd agent", "Bash", "", `cd "$PWD" && claude --agent px -p hi`, project, true},
		{"claude cd к проекту", "Bash", "", "cd " + project + " && claude -p --agent px hi", home, true},
		{"claude add-dir", "Bash", "", "claude --add-dir " + project + " -p --agent px hi", home, true},
		{"claude неизвестный агент", "Bash", "", "claude --agent missing-agent", home, true},
		{"claude неизвестный plugin", "Bash", "", "claude --agent plugin:missing-agent", home, true},
		{"claude plugin agent fable", "Bash", "", "claude --agent plugin:plug-agent", home, true},
		{"claude переменный config dir", "Bash", "", "CLAUDE_CONFIG_DIR=$DIR claude", home, true},
		{"codex --agent fx", "Bash", "", "codex exec --agent fx hi", home, false},
	}
	for path, value := range map[string]string{
		filepath.Join(project, ".claude/settings.json"):       `{"model":"opus"}`,
		filepath.Join(project, ".claude/settings.local.json"): `{"agent":"settings-agent"}`,
		filepath.Join(project, "cfg/settings.json"):           `{"model":"opus"}`,
		filepath.Join(project, "cfg-fable/settings.json"):     `{"model":"fable"}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cases = append(cases,
		struct {
			name, tool, raw, command, cwd string
			reject                        bool
		}{"claude project settings", "Bash", "", "cd " + project + " && claude", home, true},
		struct {
			name, tool, raw, command, cwd string
			reject                        bool
		}{"explicit model overrides settings model but not agent", "Bash", "", "cd " + project + " && claude --model opus", home, true},
		struct {
			name, tool, raw, command, cwd string
			reject                        bool
		}{"settings config dir", "Bash", "", "CLAUDE_CONFIG_DIR=" + filepath.Join(project, "cfg-fable") + " claude", home, true},
		struct {
			name, tool, raw, command, cwd string
			reject                        bool
		}{"settings managed", "Bash", "", "cd " + project + " && claude", home, true},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: c.tool, ToolInput: []byte(c.raw), Command: c.command, CWD: c.cwd}
			start := time.Now()
			result, err := tool.ValidateTool(gitGuardTestContext(t), input)
			if err != nil {
				t.Fatal(err)
			}
			// петля симлинков sub/loop не должна доводить обход до срока agentScanBudget
			if elapsed := time.Since(start); elapsed > agentScanBudget/2 {
				t.Fatalf("обход каталогов агентов %v", elapsed)
			}
			if result.IsValid == c.reject {
				t.Fatalf("reject=%v, want %v: %+v", !result.IsValid, c.reject, result.Violations)
			}
			if c.reject && (strings.Contains(c.name, "нет такого") || strings.Contains(c.name, "неизвестный") || strings.Contains(c.name, "missing-agent")) && !strings.Contains(result.Violations[0].Message, "определение агента") {
				t.Fatalf("причина неизвестного агента: %+v", result.Violations)
			}
			if c.name == "claude dynamic cd falls back to session cwd agent" && !strings.Contains(result.Violations[0].Message, "не одобрена") {
				t.Fatalf("session cwd agent definition was not used: %+v", result.Violations)
			}
			if c.reject && (strings.Contains(c.name, "cd к проекту") || strings.Contains(c.name, "add-dir") || strings.Contains(c.name, "project settings")) && !strings.Contains(result.Violations[0].Message, "не одобрена") {
				t.Fatalf("модель агента/settings не распознана: %+v", result.Violations)
			}
		})
	}
	if err := os.WriteFile(managedSettingsPath, []byte(`{"env":{"ANTHROPIC_SMALL_FAST_MODEL":"fable"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "cfg/settings.json"), []byte(`{"model":"opus"}`), 0600); err != nil {
		t.Fatal(err)
	}
	managedResult, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: "cd " + home + " && claude", CWD: home})
	if err != nil || managedResult.IsValid {
		t.Fatalf("managed settings: valid=%v err=%v", managedResult.IsValid, err)
	}
	if !strings.Contains(managedResult.Violations[0].Message, "не одобрена") {
		t.Fatalf("managed settings reason: %+v", managedResult.Violations)
	}
}

func TestModelGuardRoundTenPaths(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	decoyHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	oldManaged := managedSettingsPath
	managedSettingsPath = filepath.Join(t.TempDir(), "managed-settings.json")
	t.Cleanup(func() { managedSettingsPath = oldManaged })
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cwd, ".claude/settings.json"), `{"model":"opus"}`)
	write(filepath.Join(cwd, "sub/.claude/settings.json"), `{"model":"haiku"}`)
	write(filepath.Join(cwd, "s.json"), `{"model":"opus"}`)
	write(filepath.Join(cwd, "sub/s.json"), `{"model":"haiku"}`)
	badCWD := t.TempDir()
	write(filepath.Join(badCWD, ".claude/settings.json"), `{"model":"haiku"}`)
	write(filepath.Join(home, "s.json"), `{"model":"opus"}`)
	write(filepath.Join(home, ".claude/settings.json"), `{"model":"opus"}`)
	write(filepath.Join(decoyHome, "s.json"), `{"model":"haiku"}`)
	cases := []struct {
		name, command string
		cwd           string
		reject        bool
	}{
		{"failed cd preserves session settings candidate", "cd /nonexistent; claude -p hi", badCWD, true},
		{"cd target contributes relative settings", "cd sub || true; claude --settings s.json -p hi", cwd, true},
		{"subshell cd contributes settings", "(cd sub); claude -p hi", cwd, true},
		{"conditional cd contributes settings", "cd sub || true; claude -p hi", cwd, true},
		{"short circuited cd contributes settings", "false && cd sub; claude -p hi", cwd, true},
		{"command substitution cd contributes settings", "x=$(cd sub); claude -p hi", cwd, true},
		{"function cd contributes settings", "f(){ cd sub; }; claude -p hi", cwd, true},
		{"pushd target remains candidate", "pushd sub; popd; claude -p hi", cwd, true},
		{"env chdir target contributes settings", "env -C sub true; claude -p hi", cwd, true},
		{"HOME assignment adds second tilde root", "HOME=" + decoyHome + " claude --settings ~/s.json -p hi", cwd, true},
		{"echo HOME text is not assignment", "echo HOME=" + decoyHome + "; claude --settings ~/s.json -p hi", cwd, false},
		{"comment HOME text is not assignment", "claude --settings ~/s.json -p hi # HOME=" + decoyHome, cwd, false},
		{"prompt HOME text is not assignment", `claude --settings ~/s.json -p 'explain HOME=$PATH'`, cwd, false},
		{"HOME self assignment is unchanged", `HOME="$HOME" claude -p --model opus hi`, cwd, false},
		{"non-directory cd is not a candidate", "cd " + filepath.Join(cwd, "s.json") + " 2>/dev/null; claude -p --model opus hi", cwd, false},
		{"failed cd does not replace candidate before next cd", "cd " + filepath.Join(cwd, "s.json") + " 2>/dev/null || cd " + cwd + "; claude -p --model opus hi", cwd, false},
		{"command text model checked with existing settings", `printf '{"model":"fable"}' | dd of=s.json; claude -p --settings s.json hi`, cwd, true},
		{"sponge text model checked with existing settings", `printf '{"model":"haiku"}' | sponge s.json; claude -p --settings s.json hi`, cwd, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := settingsModelJudge(tool, tc.command).ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", CWD: tc.cwd, Command: tc.command})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid == tc.reject {
				t.Fatalf("reject=%v want=%v violations=%+v", !result.IsValid, tc.reject, result.Violations)
			}
		})
	}
}

// Цель cd — именованный канал: хук не ждёт писателя (ревью 14f14ed)
func TestModelGuardFIFOCandidate(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	fifo := filepath.Join(cwd, "p")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		command string
		reject  bool
	}{
		{"cd " + fifo + " 2>/dev/null; claude -p --model fable hi", true},
		{"env -C " + fifo + " true; claude -p --model opus hi", false},
	}
	for _, tc := range cases {
		done := make(chan *core.ValidationResult, 1)
		go func() {
			result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", CWD: cwd, Command: tc.command})
			if err != nil {
				t.Error(err)
			}
			done <- result
		}()
		select {
		case result := <-done:
			if result != nil && result.IsValid == tc.reject {
				t.Fatalf("%s: reject=%v want=%v", tc.command, !result.IsValid, tc.reject)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: hook hangs on FIFO", tc.command)
		}
	}
}
