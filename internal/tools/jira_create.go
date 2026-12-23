package tools

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// jiraNew — команда akit, которая создаёт задачу Jira, показав её сначала
// проверяющему: jira-new ТЕЛО.json|-
const jiraNew = "jira-new"

const jiraCreateMessage = "Задача Jira создаётся через проверку черновика, прямой запрос POST /issue остановлен."

// jiraCreateSuggestions — что запустить вместо прямого запроса: первая строка
// — команда
func jiraCreateSuggestions() []string {
	return []string{
		"Сохрани то же JSON-тело, что шло в POST /issue, в файл и запусти: jira-new ТЕЛО.json",
		"Проверка занимает около 40 секунд; в stdout - ответ Jira как есть. Срочная задача (приоритет Urgent) создаётся сразу и проверяется потом",
		`Не согласен с замечанием - решает мастер проекта (автор и есть мастер - админ): jira-new ТЕЛО.json --despite "ИМЯ: причина"`,
		"Запрос идёт в API 3: description - документ ADF, а не строка, как в API 2. Пачку (/issue/bulk) раздели: один файл - одна задача с fields",
		"Комментарии, статусы, связи и правки задач идут прежним запросом. Одной командой с созданием их не отправляй: возьми ключ из ответа jira-new",
	}
}

// jiraCreateEndpoint — адрес создания задачи Jira, одной или пачкой. Правка
// (/issue/PROJ-1), /comment, /transitions, /createmeta и issueLink — не он
var jiraCreateEndpoint = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`rest/api/(?:[23]|latest)/issue(?:/bulk)?/?(?:["'?\s]|$)`)
})

// JiraCreateTool отклоняет создание задачи Jira прямым запросом и называет
// команду с проверкой черновика. Пользователь 22.12.2026 21:50 (tl
// eaa9b825:304): «А, и не ждём неделю, а по готовности включаем Б»; в Б этот
// хук описан. Комментарии, статусы и правки задач он не трогает
type JiraCreateTool struct{ *BaseTool }

// NewJiraCreateTool создаёт проверку; без ключа в config.yaml она выключена
func NewJiraCreateTool(config core.ToolConfig, logger core.Logger) (*JiraCreateTool, error) {
	return &JiraCreateTool{BaseTool: NewBaseTool("jira_create", config.Enabled, core.ShellTools, logger)}, nil
}

// ValidateTool отклоняет команду, которая создаёт задачу мимо jira-new
func (t *JiraCreateTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	valid := &core.ValidationResult{IsValid: true}
	if !t.IsEnabled() || input == nil || !core.IsShellTool(input.ToolName) {
		return valid, nil
	}
	home, err := hookctx.UserHomeDir(ctx)
	//nolint:fallback-return // home нужен только для ~: скрипт с таким путём не прочесть, и он проходит, а запрос в самой команде судится и без home
	if err != nil {
		t.Logger().Warn("jira_create: домашний каталог неизвестен, пути ~ не раскрыть", "error", err)
	}
	if !createsJiraIssue(input.Command, input.CWD, home, nil, scriptDepth) {
		return valid, nil
	}
	suggestions := jiraCreateSuggestions()
	violation := core.NewViolation("jira_create", jiraCreateMessage, suggestions[0], core.LevelCritical, 0, 0)
	return core.NewValidationResult(false, []core.Violation{violation}, suggestions), nil
}

// createsJiraIssue — команда создаёт задачу прямым запросом curl: сама, через
// функцию или в скрипте, который она пишет или запускает. Ложный отказ
// комментарию или правке хуже пропуска, поэтому считается только запрос, о
// котором это видно до запуска. callers — функции, которые зовёт команда,
// подключившая этот текст через source
func createsJiraIssue(command, cwd, home string, callers []string, depth int) bool {
	if !strings.Contains(command, "issue") && !scriptCandidate(command) {
		return false
	}
	calls, err := shellcmd.Calls(command)
	if calls == nil && err != nil {
		return false
	}
	plan := planSends(command, cwd, home, calls, jiraCreateEndpoint().FindString, true)
	runs := plan.executed(callers)
	if slices.ContainsFunc(plan.sends, func(send commentSend) bool { return runs(send.index) && plan.createsIssue(&send) }) {
		return true
	}
	if depth == 0 {
		return false
	}
	names := make([]string, len(plan.calls))
	for i := range plan.calls {
		names[i] = plan.calls[i].Name
	}
	for i := range plan.calls {
		if !runs(i) || plan.scriptEdited(i) {
			continue
		}
		var sourcedBy []string
		if names[i] == "source" || names[i] == "." {
			sourcedBy = names
		}
		script, err := plan.shellScript(i)
		if err == nil && script != "" && createsJiraIssue(script, plan.cwds[i], home, sourcedBy, depth-1) {
			return true
		}
	}
	return false
}

// createsIssue — отправка идёт методом POST на адрес, который до запуска
// известен: переменную, которую команда меняет, не угадать
func (p *commandPlan) createsIssue(send *commentSend) bool {
	if verb := send.req.verb; verb != "" && !unexpanded(verb) && !strings.EqualFold(verb, "POST") {
		return false
	}
	values, match := p.steadyValues(), jiraCreateEndpoint().FindString
	return parseCurl(send.call.Args, func(arg string) string {
		return addressAmong(p.path(arg, send.index, 0), values, match)
	}, match).url
}

// scriptEdited — скрипт вызова i меняет эта же команда (sed -i, sub, cp): на
// диске ещё прежний текст, и отказ по нему остановил бы само исправление.
// optional: программа, которая скрипт не называет, готовит тело, а не его
func (p *commandPlan) scriptEdited(i int) bool {
	raw := p.scriptPath(i)
	if raw == "" {
		return false
	}
	abs := absPath(raw, p.cwds[i])
	return p.rebuiltBy(payloadSource{raw: raw, cwd: p.cwds[i], at: i, optional: true}) != "" ||
		slices.ContainsFunc(p.edits, func(e fileEdit) bool { return e.index < i && (e.raw == raw || abs != "" && e.abs == abs) })
}

// commandRegion — часть команды, которая исполнится не всегда: тело функции
// name или ветка case (name пустое)
type commandRegion struct {
	start, end int
	name       string
}

// executed отличает вызовы, которые команда исполнит, от тела функции,
// которую никто не зовёт, и от ветки case: до запуска не видно, та ли она.
// callers — имена функций, которые позовут снаружи
func (p *commandPlan) executed(callers []string) func(i int) bool {
	var regions []commandRegion
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(p.command), "")
	if err != nil { //nolint:silent-error-handling команду, которую не разобрать, уже не разобрал shellcmd.Calls
		return func(int) bool { return false }
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.FuncDecl:
			if n.Name != nil {
				regions = append(regions, commandRegion{int(n.Body.Pos().Offset()), int(n.Body.End().Offset()), n.Name.Value})
			}
		case *syntax.CaseItem:
			regions = append(regions, commandRegion{start: int(n.Pos().Offset()), end: int(n.End().Offset())})
		}
		return true
	})
	called := map[string]bool{}
	for _, name := range callers {
		called[name] = true
	}
	runs := func(i int) bool {
		// Раскрытый вызов функции своего места не имеет (-1) и идёт сразу за
		// вызовом, который его дал: J -X POST … -> curl … -X POST
		for i > 0 && p.calls[i].Offset < 0 && len(p.calls[i].Via) > 0 {
			i--
		}
		at := p.calls[i].Offset
		return !slices.ContainsFunc(regions, func(r commandRegion) bool {
			return r.start <= at && at < r.end && (r.name == "" || !called[r.name])
		})
	}
	// Функцию зовёт и другая функция: повторять, пока находятся новые
	for known := -1; known < len(called); {
		known = len(called)
		for i := range p.calls {
			if runs(i) {
				called[p.calls[i].Name] = true
			}
		}
	}
	return runs
}

// addJiraNew — jira-new ТЕЛО.json отправляет то же тело, что curl на /issue:
// дальше оно разбирается как такая отправка
func (p *commandPlan) addJiraNew() {
	for i := range p.calls {
		c := p.calls[i]
		if filepath.Base(c.Name) != jiraNew {
			continue
		}
		args := p.words(i) // пути раскрыты: ~/b.json, $D/b.json
		if at := slices.Index(args, "--despite"); at >= 0 {
			args = slices.Delete(args, at, min(at+2, len(args)))
		}
		if len(args) != 1 || args[0] == "-h" || args[0] == "--help" {
			continue
		}
		c.Args = []string{"rest/api/3/issue", "--data-binary", "@" + strings.Trim(args[0], `"`)}
		literal := func(arg string) string { return arg }
		p.sends = append(p.sends, commentSend{index: i, call: &c, req: parseCurl(c.Args, literal, outboundChannelMatch), cwd: p.cwds[i]})
	}
}
