package tools

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/shellcmd"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// jiraCommentEndpoint запрос, создающий или редактирующий комментарий в Jira
var jiraCommentEndpoint = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`rest/api/[23]/issue/[^/\s"']+/comment`) })

// jiraWriteRequest признак записи в тексте команды, которую shellcmd не
// разобрал: тело запроса или явный POST/PUT. Чтение комментариев (GET)
// проверять нельзя — тире в остальной команде не относится к Jira
var jiraWriteRequest = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)--data(?:-binary|-raw)?\b|(?:^|\s)-d[=\s]|-X\s*(?:POST|PUT)\b|--request\s*(?:POST|PUT)\b`)
})

// sedSubstitution замена s/старое/новое/ в sed или perl с разделителем
// /, | или #: одна из групп - старый текст
var sedSubstitution = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[\s'"])s(?:/((?:[^/\\\n]|\\.)*)/|\|((?:[^|\\\n]|\\.)*)\||#((?:[^#\\\n]|\\.)*)#)`)
})

// stripSedPatterns убирает из команды старый текст замен sed: правка
// комментария после блокировки ('s/три проекта/3 проекта/') несёт в шаблоне
// именно то, что заменяется. Новый текст остаётся и проверяется
func stripSedPatterns(command string) string {
	var b strings.Builder
	last := 0
	for _, m := range sedSubstitution().FindAllStringSubmatchIndex(command, -1) {
		for group := 1; group <= 3; group++ {
			if start := m[2*group]; start >= 0 {
				b.WriteString(command[last:start])
				last = m[2*group+1]
			}
		}
	}
	b.WriteString(command[last:])
	return b.String()
}

// stripSubOld убирает из команды старый текст правок sub OLD NEW FILE...:
// как левая часть замены sed, это то, что команда и убирает (ложный отказ
// 03.12, afbee126:7314). Место — по слову вызова, а не поиском строки: тот
// же текст в NEW остаётся и проверяется
// Слова вызова sub не разобраны — его OLD остаётся в проверке (строже, а не
// мягче), ошибка — в журнал
func stripSubOld(command string, calls []shellcmd.Call, logger core.Logger) string {
	var cuts [][2]int
	for i := range calls {
		edit, ok := subEditArgs(calls[i])
		if !ok {
			continue
		}
		at, words, err := callWords(command, calls[i])
		if err != nil {
			logger.Warn("jira_style: старый текст sub не убран", "error", err)
			continue
		}
		// words[0] — имя вызова, аргументы — следом
		if len(words) <= edit.old+1 {
			continue
		}
		w := words[edit.old+1]
		cuts = append(cuts, [2]int{at + w[0], at + w[1]})
	}
	slices.SortFunc(cuts, func(a, b [2]int) int { return a[0] - b[0] })
	var b strings.Builder
	last := 0
	for _, cut := range cuts {
		if cut[0] < last {
			continue
		}
		b.WriteString(command[last:cut[0]])
		last = cut[1]
	}
	b.WriteString(command[last:])
	return b.String()
}

// readBodies тексты файлов тела всех отправок и файлы, которые не
// прочитать. Файл, записанный в этой же команде, и необязательный аргумент
// генератора, которого нет на диске, пропускаются; нераскрытый путь
// генератора ("$dir/c.md") — нет
func (p *commandPlan) readBodies() (bodies, unreadable []string) {
	for i := range p.sends {
		send := &p.sends[i]
		for _, src := range p.payloadFiles(send) {
			body, written, err := p.readSource(src)
			switch {
			case written, err != nil && src.optional && !(src.fileArg && unexpanded(src.raw)):
				continue
			case err != nil:
				unreadable = append(unreadable, fmt.Sprintf("%s (%s): %v", src.raw, describeSend(send), err))
				continue
			}
			bodies = append(bodies, body)
		}
	}
	return bodies, unreadable
}

// editedText — команда без старого текста правок sub и sed: его команда и
// убирает
func (t *JiraStyleTool) editedText(command string, calls []shellcmd.Call) string {
	return stripSedPatterns(stripSubOld(command, calls, t.Logger()))
}

// maxPayloadFileSize файл больше этого размера телом комментария не является
const maxPayloadFileSize = 1 << 20

// JiraStyleTool находит в отправляемом комментарии Jira маркеры агентского
// стиля и сообщает о них, не останавливая отправку
type JiraStyleTool struct {
	*BaseTool
}

// NewJiraStyleTool создает валидатор стиля Jira-комментариев
func NewJiraStyleTool(config core.ToolConfig, logger core.Logger) (*JiraStyleTool, error) {
	return &JiraStyleTool{
		BaseTool: NewBaseTool("jira_style", config.Enabled, []string{"Bash"}, logger),
	}, nil
}

// ValidateTool проверяет команду, постящую комментарий в Jira
func (t *JiraStyleTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	if _, ok := hookctx.Request(ctx); !ok {
		return nil, fmt.Errorf("hook request is missing")
	}
	if !t.IsEnabled() || input.ToolName != "Bash" || input.Command == "" {
		return &core.ValidationResult{IsValid: true}, nil
	}
	if !jiraCommentEndpoint().MatchString(input.Command) {
		return &core.ValidationResult{IsValid: true}, nil
	}

	calls, err := shellcmd.Calls(input.Command)
	if err != nil {
		// Вызовы до ошибки во вложенном скрипте всё равно проверяются
		t.Logger().Warn("jira_style: shellcmd не разобрал команду", "error", err)
	}
	if calls == nil && err != nil {
		// Команду не разобрать: вызов curl не выделить, отправкой считается
		// текст с адресом и признаком записи, файлы тела не читаются
		if !jiraWriteRequest().MatchString(input.Command) {
			return &core.ValidationResult{IsValid: true}, nil
		}
		return t.checkTexts(stripSedPatterns(input.Command), nil), nil
	}
	home, err := hookctx.UserHomeDir(ctx)
	if err != nil {
		// ~ и cd без аргументов не раскрыть: такие пути тела - находка
		t.Logger().Warn("jira_style: домашний каталог неизвестен", "error", err)
	}
	plan := planCommand(input.Command, input.CWD, home, calls)
	if plan.varsErr != nil {
		// Пути через переменные команды не раскрыть: такие файлы тела - находка
		t.Logger().Warn("jira_style: присваивания команды не разобраны", "error", plan.varsErr)
	}
	if len(plan.sends) == 0 {
		return &core.ValidationResult{IsValid: true}, nil
	}

	// Текст комментария - раскодированные строки JSON (тело в -d '...',
	// heredoc или генераторе в той же команде) и файлы тела. Остальная
	// команда - код: шаблон grep, assert, комментарий shell. Левая часть
	// замены sed - старый текст, который команда и убирает
	bodies, unreadable := plan.readBodies()
	result := t.checkTexts(t.editedText(input.Command, calls), bodies)
	if len(unreadable) == 0 {
		return result, nil
	}
	t.Logger().Info("jira payload file unavailable, form unchecked", "files", unreadable)
	// Непрочитанный файл - первым: находка показывает первое сообщение,
	// а маркеры в видимой части тела идут подсказками следом
	violations := make([]core.Violation, 0, len(unreadable)+len(result.Violations))
	for _, u := range unreadable {
		violations = append(violations, core.NewViolation(
			"jira_comment_payload",
			"Тело комментария для Jira в файле, который хук не прочитал до отправки, форма не проверена:",
			u,
			core.LevelInfo,
			0,
			0,
		))
	}
	suggestions := append(slices.Clone(unreadable),
		"Проверь форму отправленного комментария: chooks style <файл тела>")
	return core.NewValidationResult(true, append(violations, result.Violations...),
		append(suggestions, result.Suggestions...)), nil
}

// checkTexts ищет маркеры в теле комментария: строки JSON команды и файлов
// тела, сами файлы. Маркеры не только для текста ищутся и по всей команде.
// Находка отправку не останавливает: отказа на форму пользователь не давал
// (ревизия 13.12, walls-no-word-1213), её текст модель видит после вызова
func (t *JiraStyleTool) checkTexts(command string, bodies []string) *core.ValidationResult {
	texts := jsonStrings(command)
	for _, body := range bodies {
		texts = append(texts, jsonStrings(body)...)
	}
	// Строки JSON первыми: фрагмент в подсказке из них читается без
	// JSON-обвязки
	texts = append(texts, bodies...)
	everywhere := append(slices.Clone(texts), command)

	var violations []core.Violation
	var suggestions []string
	for _, marker := range jiraStyleMarkers() {
		scope := everywhere
		if marker.textOnly {
			scope = texts
		}
		for _, text := range scope {
			fragment := marker.Find(text)
			if fragment == "" {
				continue
			}
			suggestion := fmt.Sprintf("%s: %q, нужно: %s", marker.Description, strings.TrimSpace(fragment), marker.Fix)
			violations = append(violations, core.NewViolation(
				"jira_comment_style",
				// Сообщение одно на все нарушения: ответ хука показывает
				// первое, а список найденного идёт подсказками
				"Комментарий для Jira ушёл мимо правил формы write-as-user:",
				suggestion,
				core.LevelInfo,
				0,
				0,
			))
			suggestions = append(suggestions, suggestion)
			break
		}
	}
	if len(suggestions) > 0 {
		suggestions = append(suggestions, "Поправь комментарий в Jira по скиллу write-as-user")
	}

	return core.NewValidationResult(true, violations, suggestions)
}

// readPayloadFile читает файл с телом запроса по абсолютному пути. Ошибка
// называет причину, по которой файл не годится: нет файла, каталог, слишком
// большой, нечитаемый
func readPayloadFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("файла нет или он недоступен: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s - каталог", path)
	}
	if info.Size() > maxPayloadFileSize {
		return "", fmt.Errorf("%s: %d байт, больше %d", path, info.Size(), maxPayloadFileSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("файл не прочитать: %w", err)
	}
	return string(data), nil
}
