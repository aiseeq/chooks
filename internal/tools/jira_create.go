package tools

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// jiraNew — команда akit, которая создаёт задачу Jira, показав её сначала
// проверяющему: jira-new ТЕЛО.json|-
const jiraNew = "jira-new"

const jiraCreateMessage = "Задача Jira создаётся через проверку черновика, прямой запрос POST /issue остановлен."

const jiraCreateSuggestion = `Сохрани то же JSON-тело, что шло в POST /issue, в файл и запусти: jira-new ТЕЛО.json
Проверка занимает около 40 секунд; в stdout - ответ Jira как есть. Срочная задача (приоритет Urgent) создаётся сразу и проверяется потом. Не согласен с замечанием - решает мастер проекта (автор и есть мастер - админ): jira-new ТЕЛО.json --despite "ИМЯ: причина".
Комментарии, статусы, связи и правки задач идут прежним запросом. Одной командой с созданием их не отправляй: возьми ключ из ответа jira-new.`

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
	if err != nil {
		t.Logger().Warn("jira_create: домашний каталог неизвестен, пути ~ не раскрыть", "error", err)
	}
	if !createsJiraIssue(input.Command, input.CWD, home, scriptDepth) {
		return valid, nil
	}
	violation := core.NewViolation("jira_create", jiraCreateMessage, jiraCreateSuggestion, core.LevelCritical, 0, 0)
	return &core.ValidationResult{IsValid: false, Violations: []core.Violation{violation}}, nil
}

// createsJiraIssue — команда создаёт задачу прямым запросом curl: сама, через
// функцию или в скрипте, который она пишет или запускает
func createsJiraIssue(command, cwd, home string, depth int) bool {
	if !strings.Contains(command, "issue") && !scriptCandidate(command) {
		return false
	}
	calls, err := shellcmd.Calls(command)
	if calls == nil && err != nil {
		return false
	}
	plan := planSends(command, cwd, home, calls, jiraCreateEndpoint().FindString, true)
	if len(plan.sends) > 0 {
		return true
	}
	if depth == 0 {
		return false
	}
	for i := range plan.calls {
		script, err := plan.shellScript(i)
		if err == nil && script != "" && createsJiraIssue(script, plan.cwds[i], home, depth-1) {
			return true
		}
	}
	return false
}

// addJiraNew — jira-new ТЕЛО.json отправляет то же тело, что curl на /issue:
// дальше оно разбирается как такая отправка
func (p *commandPlan) addJiraNew() {
	for i := range p.calls {
		c := p.calls[i]
		if filepath.Base(c.Name) != jiraNew {
			continue
		}
		args := slices.Clone(c.Args)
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
