package tools

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// GrepGuardTool отклоняет grep с длинным повтором в шаблоне. Разовая подсказка
// на такую команду число запусков не снизила, поэтому отказ — на каждую
type GrepGuardTool struct{ *BaseTool }

// NewGrepGuardTool создаёт проверку grep с длинным повтором
func NewGrepGuardTool(config core.ToolConfig, logger core.Logger) (*GrepGuardTool, error) {
	return &GrepGuardTool{BaseTool: NewBaseTool("grep_guard", config.Enabled, core.ShellTools, logger)}, nil
}

// ValidateTool отклоняет команду, в которой есть такой grep. Команду, которую
// не разобрать, пропускает
func (t *GrepGuardTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	valid := core.NewValidationResult(true, nil, nil)
	denial, err := LongGrepRepeat(input.Command, input.CWD, func() []string { return t.codexRoots(ctx) })
	if err != nil {
		t.Logger().Warn("grep_guard: команда не разобрана, пропуск", "error", err)
		return valid, nil
	}
	if denial == "" {
		return valid, nil
	}
	return core.NewValidationResult(false, []core.Violation{core.NewViolation("grep_guard", denial, "", core.LevelCritical, 0, 0)}, nil), nil
}

// codexRoots — папки записей Codex. От них зависит только совет про tl, поэтому
// сбой списка отказа не отменяет: годные папки приходят вместе с ошибкой
func (t *GrepGuardTool) codexRoots(ctx context.Context) []string {
	home, err := hookctx.UserHomeDir(ctx)
	if err != nil {
		t.Logger().Warn("grep_guard: домашняя папка неизвестна", "error", err)
		return nil
	}
	roots, err := CodexRoots(home)
	if err != nil {
		t.Logger().Warn("grep_guard: список папок Codex неполный", "error", err)
	}
	return roots
}

// Текст отказа на grep с длинным повтором: grep строит на .{0,1500} автомат на
// гигабайты, на кириллице и при маленьком файле. rg на том же шаблоне занимает
// 6–16 МБ. grepRepeatBasic — для шаблона в записи без -E
const (
	grepRepeatHead        = "Команда не запущена: grep с длинным повтором в шаблоне может занять гигабайты. Вместо него: "
	grepRepeatTranscript  = "по транскрипту — `tl <сессия или путь к .jsonl> --role all --grep <слово> --around 300`, по другим файлам — "
	grepRepeatReplacement = "`rg --no-mmap --dfa-size-limit 10M -o '<шаблон>' файл`; шаблон — как для grep -E, ключи -E и -h в rg значат другое, не переноси их"
	grepRepeatBasic       = "; `\\{ \\} \\( \\) \\| \\+ \\?` пиши без обратной косой черты, буквальные `{ } ( ) | + ?` — с ней"
)

// grepRepeatLimit — сумма верхних пределов повторов в шаблоне, с которой
// команда отклоняется. grep 3.12, русский текст 3 МБ, один повтор: {0,300} —
// 57 МБ и 27 с, {0,500} — 215 МБ и не закончил за минуту, {0,900} — 789 МБ;
// латиница — в 4–6 раз меньше. Сумма, а не наибольший: .{0,200}слово.{0,250}
// в живом журнале памяти занял 620 МБ
const grepRepeatLimit = 400

// grepValueOpts — опции grep, которые берут значение следующим словом
var grepValueOpts = []string{"-e", "-f", "-m", "-A", "-B", "-C", "-d", "-D", "--regexp", "--file", "--max-count", "--context", "--after-context", "--before-context", "--include", "--exclude", "--exclude-dir", "--exclude-from", "--directories", "--devices", "--label", "--binary-files", "--group-separator"}

// Повтор с диапазоном, {n,m} и {,m}. Точный {n} и {n,} автомат не раздувают:
// .{700}слово.{700} на том же тексте занял 33 МБ. Экранированная пара слева
// читается раньше, поэтому \{ в -E и \\{ без него — буквальная скобка
var (
	extendedRepeat = regexp.MustCompile(`\\.|\{\d*,(\d+)\}`)
	basicRepeat    = regexp.MustCompile(`\\\\|\\\{\d*,(\d+)\\\}`)
)

// LongGrepRepeat — текст отказа на первый в команде grep или egrep, у которого
// сумма верхних пределов повторов в шаблонах не меньше grepRepeatLimit; пустая
// строка — таких нет. grep -P и -F повторы разбирают иначе
func LongGrepRepeat(command, cwd string, codexRoots func() []string) (string, error) {
	if !strings.Contains(command, "grep") || !strings.Contains(command, "{") {
		return "", nil
	}
	calls, err := shellcmd.Calls(command)
	if err != nil {
		return "", fmt.Errorf("grep repeat: %w", err)
	}
	for i := range calls {
		if name := calls[i].Name; name != "grep" && name != "egrep" {
			continue
		}
		if patterns, extended, ok := grepPatterns(&calls[i]); ok && repeatSum(patterns, extended) >= grepRepeatLimit {
			roots := codexRoots()
			return grepRepeatDenial(namesTranscripts(command, roots) || namesTranscripts(cwd, roots), extended), nil
		}
	}
	return "", nil
}

func grepRepeatDenial(transcript, extended bool) string {
	parts := []string{grepRepeatHead}
	if transcript {
		parts = append(parts, grepRepeatTranscript)
	}
	parts = append(parts, grepRepeatReplacement)
	if !extended {
		parts = append(parts, grepRepeatBasic)
	}
	return strings.Join(parts, "")
}

// namesTranscripts — в тексте назван каталог транскриптов. Путь ищем во всей
// команде: файл часто стоит в переменной или приходит по конвейеру, а совет
// сам оговаривает, что tl — для транскрипта
func namesTranscripts(text string, codexRoots []string) bool {
	return strings.Contains(text, transcriptsRoot) || slices.ContainsFunc(codexRoots, func(root string) bool {
		return strings.Contains(text, root)
	})
}

// grepPatterns — шаблоны вызова grep и их запись; ok=false — шаблон читает
// другой движок (-P, -F). Действует последний из ключей -E, -F, -G, -P
func grepPatterns(c *shellcmd.Call) (patterns []string, extended, ok bool) {
	options, rest := grepOptions(c.Args)
	extended, ok = c.Name == "egrep", true
	fromFile := false
	for _, o := range options {
		switch o.name {
		case "-e", "--regexp":
			patterns = append(patterns, o.value)
		case "-f", "--file":
			fromFile = true
		case "-E", "--extended-regexp":
			extended, ok = true, true
		case "-G", "--basic-regexp":
			extended, ok = false, true
		case "-F", "--fixed-strings", "-P", "--perl-regexp":
			extended, ok = false, false
		}
	}
	if len(patterns) == 0 && !fromFile && len(rest) > 0 {
		patterns = rest[:1]
	}
	return patterns, extended, ok
}

type grepOption struct{ name, value string }

// grepOptions делит аргументы grep на ключи и остальное: связка -oE — два
// ключа, значение берётся из того же слова или из следующего
func grepOptions(args []string) (options []grepOption, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return options, append(rest, args[i+1:]...)
		}
		if len(a) < 2 || a[0] != '-' {
			rest = append(rest, a)
			continue
		}
		var last grepOption
		var joined bool
		if strings.HasPrefix(a, "--") {
			last.name, last.value, joined = strings.Cut(a, "=")
		} else {
			letters := a[1:]
			for len(letters) > 1 && !slices.Contains(grepValueOpts, "-"+letters[:1]) {
				options = append(options, grepOption{name: "-" + letters[:1]})
				letters = letters[1:]
			}
			last.name, last.value = "-"+letters[:1], letters[1:]
			joined = last.value != ""
		}
		if !joined && slices.Contains(grepValueOpts, last.name) && i+1 < len(args) {
			i++
			last.value = args[i]
		}
		options = append(options, last)
	}
	return options, rest
}

// repeatSum — сумма верхних пределов повторов с диапазоном
func repeatSum(patterns []string, extended bool) int {
	repeat := basicRepeat
	if extended {
		repeat = extendedRepeat
	}
	sum := 0
	for _, p := range patterns {
		for _, m := range repeat.FindAllStringSubmatch(p, -1) {
			// Предел больше 32767 grep не примет, а у экранированной пары его нет
			if n, err := strconv.Atoi(m[1]); err == nil && n <= 32767 {
				sum += n
			}
		}
	}
	return sum
}
