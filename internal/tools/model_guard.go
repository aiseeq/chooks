package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aiseeq/akit/v2/models"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
	"mvdan.cc/sh/v3/syntax"
)

const defaultApprovedModelsPath = "~/.config/models/approved"

const modelGuardHint = `Правило ~/.claude/CLAUDE.md, раздел «Что разрешает «да»»: модели бери из ~/.config/models/approved (кому какая — в шапке файла); бойцы GPT — через worker`

// ModelGuardTool пропускает только модели, явно перечисленные пользователем.
type ModelGuardTool struct {
	*BaseTool
	// modelsOnly — судится только модель: опции и окружение клиента
	// (clientOption) не судятся
	modelsOnly bool
}

// NewModelGuardTool создаёт проверку выбранной модели.
func NewModelGuardTool(config core.ToolConfig, logger core.Logger) (*ModelGuardTool, error) {
	return &ModelGuardTool{
		BaseTool: NewBaseTool("model_guard", config.Enabled, append([]string{"Agent"}, core.ShellTools...), logger),
	}, nil
}

// ModelsOnly — проверка запуска claude (modellaunch) судит модель по argv
// процесса; опции и окружение клиента судит PreToolUse по команде агента.
// Хуки процесса, которого судит проверка запуска, уже работают, а его
// --settings ставит и cl пользователя
func (t *ModelGuardTool) ModelsOnly() *ModelGuardTool {
	t.modelsOnly = true
	return t
}

// ValidateTool проверяет модель лишь у вызовов, которые её явно задают.
func (t *ModelGuardTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	if _, ok := hookctx.Request(ctx); !ok {
		return nil, fmt.Errorf("hook request is missing")
	}
	if !t.IsEnabled() || input == nil {
		return &core.ValidationResult{IsValid: true}, nil
	}
	if result := t.validateShellPrefix(input); result != nil {
		return result, nil
	}
	if result := t.validateTmuxShellPrefix(input); result != nil {
		return result, nil
	}
	candidates := modelCandidates(ctx, input, t.Logger())
	if len(candidates) == 0 {
		return &core.ValidationResult{IsValid: true}, nil
	}
	path := t.approvedPath(ctx)
	approved, reason := readApprovedModels(path)
	if reason != "" {
		return t.reject(reason, nil), nil
	}
	var reasons, hints []string
	for _, c := range candidates {
		if c.clientOption != "" {
			if !t.modelsOnly {
				reasons = append(reasons, c.clientOption)
			}
			continue
		}
		if r, ok := c.unknownReason(); ok {
			reasons = append(reasons, r)
			continue
		}
		if c.dynamic {
			reasons = append(reasons, "модель задана переменной, назови её литералом")
		} else if !isApproved(c.value, approved) {
			granted, hint := t.modelGranted(input, c.value)
			if granted {
				continue
			}
			reasons = append(reasons, fmt.Sprintf("модель %q не одобрена", c.value))
			if hint != "" {
				hints = append(hints, hint)
			}
		}
	}
	if len(reasons) == 0 {
		return &core.ValidationResult{IsValid: true}, nil
	}
	return t.reject(strings.Join(reasons, "; "), approved, hints...), nil
}

func (t *ModelGuardTool) validateShellPrefix(input *core.ToolInput) *core.ValidationResult {
	if !core.IsShellTool(input.ToolName) {
		return nil
	}
	reason, err := shellPrefixViolation(input.Command, t.Logger())
	if err != nil {
		t.Logger().Warn("model_guard: значение префикса хуков не удалось проверить", "error", err)
		return t.rejectPrefix(shellPrefixFailure)
	}
	if reason != "" {
		return t.rejectPrefix(reason)
	}
	return nil
}

const shellPrefixFailure = "префикс CLAUDE_CODE_SHELL_PREFIX: Claude Code запускает хуки через него одним словом; не путь к исполняемому файлу — все хуки молча падают со статусом 127"

const executableMode = 0111

func shellPrefixViolation(command string, logger core.Logger) (string, error) {
	values, dynamic := shellEnvValues(command, "CLAUDE_CODE_SHELL_PREFIX", logger)
	if dynamic {
		return shellPrefixFailure + "; назови литералом", nil
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, "~/") {
			value = filepath.Join(os.Getenv("HOME"), value[2:])
		}
		if !filepath.IsAbs(value) {
			return shellPrefixFailure, nil
		}
		info, err := os.Stat(value)
		if err != nil {
			return "", fmt.Errorf("stat hook shell prefix %q: %w", value, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&executableMode == 0 {
			return shellPrefixFailure, nil
		}
	}
	return "", nil
}

func (t *ModelGuardTool) rejectPrefix(reason string) *core.ValidationResult {
	v := core.NewViolation("model_guard", reason, "", core.LevelCritical, 0, 0)
	return core.NewValidationResult(false, []core.Violation{v}, nil)
}

// CandidateModels exposes the model values found by the same parser used for
// validation, for decision logging by runtime guards.
func (t *ModelGuardTool) CandidateModels(ctx context.Context, input *core.ToolInput) []string {
	candidates := modelCandidates(ctx, input, t.Logger())
	values := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.clientOption == "" {
			values = append(values, candidate.value)
		}
	}
	return values
}

// unknownReason — причина отказа по источнику модели, который не прочитать
// или не разобрать; ok=false — источник прочитан
func (c modelCandidate) unknownReason() (string, bool) {
	if c.unknownAgent {
		return fmt.Sprintf("определение агента %s не найдено: модель не проверить", c.value), true
	}
	if c.unknownWrite {
		return fmt.Sprintf("содержимое изменяемого файла настроек не проверить: %s", reasonExcerpt(c.value)), true
	}
	if c.unknownAgentWrite {
		return fmt.Sprintf("содержимое изменяемого определения агента не проверить: %s", reasonExcerpt(c.value)), true
	}
	if c.unknownAgents && c.agentsInline {
		return "строку --agents не разобрать: модель агента не проверить", true
	}
	if c.unknownAgents {
		return "файл --agents не прочитать: модель агента не проверить", true
	}
	if c.badOverrides && c.value == "" {
		return "modelOverrides не разобран: модель не проверить", true
	}
	if c.badOverrides {
		return fmt.Sprintf("modelOverrides в %s не разобран: модель не проверить", c.value), true
	}
	if c.unknownSettings {
		return "файл --settings не прочитать: модель не проверить", true
	}
	return "", false
}

type modelCandidate struct {
	value             string
	dynamic           bool
	unknownAgent      bool
	unknownWrite      bool
	unknownAgentWrite bool
	unknownAgents     bool
	agentsInline      bool
	unknownSettings   bool
	// badOverrides — modelOverrides не разобран; value — путь файла целиком (имя файла
	// не обрезается) или «строке --settings», пусто — источник не назван
	badOverrides bool
	// clientOption — отказ опции, подкоманде или окружению клиента claude
	clientOption string
}

// commandModelCandidates — кандидаты самой команды; текст, который она отдаёт
// оболочке через tmux, добавляет modelCandidates
func commandModelCandidates(ctx context.Context, input *core.ToolInput, logger core.Logger) []modelCandidate {
	if !modelGuardedTool(input.ToolName) {
		return nil
	}
	request, _ := hookctx.Request(ctx)
	if input.CWD == "" {
		input.CWD = request.Cwd
	}
	home, err := hookctx.UserHomeDir(ctx)
	if err != nil {
		logger.Warn("model_guard: домашний каталог неизвестен", "error", err)
		return []modelCandidate{{value: "HOME", dynamic: true}}
	}
	agentModels := func(name string) []modelCandidate {
		return agentDefinitionModels(ctx, name, input.CWD, home, nil, logger, false)
	}
	if input.ToolName == "Agent" {
		return agentToolCandidates(input, agentModels, logger)
	}
	cwdCandidates := commandCWDs(input.Command, input.CWD, []string{home}, logger)
	homes := commandPathCandidates(input.Command, "HOME", cwdCandidates, []string{home}, home, logger)
	cwdCandidates = commandCWDs(input.Command, input.CWD, homes.paths, logger)
	homes = commandPathCandidates(input.Command, "HOME", cwdCandidates, []string{home}, home, logger)
	configs := commandPathCandidates(input.Command, "CLAUDE_CONFIG_DIR", cwdCandidates, nonEmpty(claudeConfigDir(ctx)), home, logger)
	unresolvedTildeSettings := false
	readSettings := func(path string, tilde shellcmd.Tilde, _ string) [][]byte {
		var contents [][]byte
		for _, dir := range cwdCandidates {
			for _, commandHome := range homes.paths {
				abs := absPath(tildePath(path, tilde, commandHome), dir)
				if abs == "" {
					continue
				}
				data, err := readSettingsFile(abs)
				if err == nil {
					contents = append(contents, data)
				} else if !errors.Is(err, os.ErrNotExist) {
					logger.Warn("model_guard: файл --settings не читается, модель из него не проверена", "path", abs, "error", err)
				}
			}
		}
		// Проверяем текст команды вместе с файлами: запись может обновлять
		// уже существующий settings.json через dd, sponge и другие команды.
		if writtenModel().Match([]byte(input.Command)) || writtenOverrides().Match([]byte(input.Command)) {
			contents = append(contents, []byte(input.Command))
		}
		if len(contents) == 0 {
			unresolvedTildeSettings = true
			return nil
		}
		return contents
	}
	settingsAt := func(cwd string, includeProject bool) []modelCandidate {
		return settingsForCWD(ctx, cwd, homes, configs, logger, includeProject)
	}
	// значения слов клиента — по команде с раскрытыми функциями: вызов
	// функции `log claude … "$P"` иначе считается командой, что может
	// переписать P
	inlined, functionUnknown := inlineShellFunctions(input.Command, logger)
	files := modelFiles{settings: readSettings, agent: agentModels, envValues: clientWordValues(inlined, request, logger), tempDirs: clientTempDirs(request)}
	candidates := inlinedModelCandidatesAt(inlined, functionUnknown, input.CWD, home, cwdCandidates, homes, configs, files, settingsAt, func(name, cwd string, extra []string) []modelCandidate {
		var found []modelCandidate
		for _, commandHome := range homes.paths {
			agentExtra := append([]string(nil), extra...)
			for _, configDir := range configs.paths {
				agentExtra = append(agentExtra, filepath.Join(configDir, "agents"))
				agentExtra = append(agentExtra, installedPluginAgentDirsLogged(filepath.Join(configDir, "plugins", "installed_plugins.json"), logger)...)
			}
			agentExtra = append(agentExtra, filepath.Join(commandHome, ".claude", "agents"))
			found = append(found, agentDefinitionModels(ctx, name, cwd, commandHome, agentExtra, logger, true)...)
		}
		if homes.dynamic || configs.dynamic {
			found = append(found, modelCandidate{value: "HOME or CLAUDE_CONFIG_DIR", dynamic: true})
		}
		return found
	}, logger)
	if unresolvedTildeSettings {
		candidates = append(candidates, modelCandidate{value: "settings path with unknown home", dynamic: true})
	}
	return candidates
}

func settingsForCWD(ctx context.Context, cwd string, homes, configs pathSet, logger core.Logger, includeProject bool) []modelCandidate {
	// модель судится по файлам до git-корня (как до launchSettingsPaths);
	// снятие хуков — только по файлам, которые прочтёт claude
	var paths, hookPaths []string
	if includeProject {
		paths = append(paths, projectSettingsPaths(cwd)...)
		hookPaths = launchSettingsPaths(cwd, homes.paths, logger)
		for _, path := range hookPaths {
			if !slices.Contains(paths, path) {
				paths = append(paths, path)
			}
		}
	}
	for _, home := range homes.paths {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
		hookPaths = append(hookPaths, filepath.Join(home, ".claude", "settings.json"))
	}
	paths = append(paths, managedSettingsPath)
	var agentDirsForSettings []string
	for _, configDir := range configs.paths {
		paths = append(paths, filepath.Join(configDir, "settings.json"))
		hookPaths = append(hookPaths, filepath.Join(configDir, "settings.json"))
		agentDirsForSettings = append(agentDirsForSettings, filepath.Join(configDir, "agents"))
		agentDirsForSettings = append(agentDirsForSettings, installedPluginAgentDirsLogged(filepath.Join(configDir, "plugins", "installed_plugins.json"), logger)...)
	}
	for _, home := range homes.paths {
		agentDirsForSettings = append(agentDirsForSettings, filepath.Join(home, ".claude", "agents"))
	}
	lookupAgent := func(name string) []modelCandidate {
		var found []modelCandidate
		for _, home := range homes.paths {
			lookupCWD := cwd
			if !includeProject {
				lookupCWD = ""
			}
			found = append(found, agentDefinitionModels(ctx, name, lookupCWD, home, agentDirsForSettings, logger, true)...)
		}
		return found
	}
	var candidates []modelCandidate
	if homes.dynamic || configs.dynamic {
		candidates = append(candidates, modelCandidate{value: "HOME or CLAUDE_CONFIG_DIR", dynamic: true})
	}
	for _, path := range paths {
		raw, err := readSettingsFile(path)
		if err == nil {
			candidates = append(candidates, withSettingsSource(settingsCandidates(raw, lookupAgent), path)...)
			if slices.Contains(hookPaths, path) {
				candidates = append(candidates, hookSettingsCandidates(path, raw)...)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			logger.Warn("model_guard: файл настроек не читается, модель не проверена", "path", path, "error", err)
			candidates = append(candidates, modelCandidate{value: path, dynamic: true})
		}
	}
	return candidates
}

func projectSettingsPaths(cwd string) []string {
	var paths []string
	cwd = filepath.Clean(cwd)
	for dir := cwd; dir != ""; {
		paths = append(paths, filepath.Join(dir, ".claude", "settings.json"), filepath.Join(dir, ".claude", "settings.local.json"))
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return paths
}

type pathSet struct {
	paths   []string
	dynamic bool
}

func nonEmpty(value string) []string {
	if value == "" {
		return nil
	}
	return []string{value}
}

func commandPathCandidates(command, name string, cwds, defaults []string, defaultHome string, logger core.Logger) pathSet {
	set := pathSet{}
	add := func(path string) {
		if path != "" && !slices.Contains(set.paths, path) {
			set.paths = append(set.paths, path)
		}
	}
	for _, value := range defaults {
		add(filepath.Clean(value))
	}
	values, dynamic := shellEnvValues(command, name, logger)
	set.dynamic = dynamic
	for _, value := range values {
		if strings.ContainsAny(value, "$`*?[") {
			set.dynamic = true
			continue
		}
		for _, cwd := range cwds {
			if after, ok := strings.CutPrefix(value, "~/"); ok {
				value = filepath.Join(defaultHome, after)
			}
			add(resolvePath(value, 0, cwd, defaultHome))
		}
	}
	return set
}

func shellEnvValues(command, name string, logger core.Logger) ([]string, bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		logger.Warn("model_guard: присваивания пути не разобраны", "name", name, "error", err)
		// bash исполнит разобранное начало (незакрытый here-doc): имя в
		// неразобранной команде — «не проверить», без имени присваивания нет
		return nil, strings.Contains(command, name)
	}
	var values []string
	dynamic := false
	callValues, callDynamic, callErr := shellEnvCallValues(command, name)
	values = append(values, callValues...)
	dynamic = dynamic || callDynamic
	if callErr != nil {
		logger.Warn("model_guard: обёртки shell-присваиваний не разобраны", "name", name, "error", callErr)
		// как у неразобранной команды выше: без имени присваивания нет
		dynamic = dynamic || strings.Contains(command, name)
	}
	nestedValues, nestedDynamic := shellNestedEnvValues(file, name, logger)
	values = append(values, nestedValues...)
	dynamic = dynamic || nestedDynamic
	calls, callsErr := shellcmd.Calls(command)
	if callsErr != nil {
		logger.Warn("model_guard: вложенные вызовы оболочки не полностью разобраны", "error", callsErr)
		if nested, ok := errors.AsType[*shellcmd.NestedError](callsErr); ok && strings.Contains(nested.Script, name) {
			dynamic = true
		}
	}
	for i := range calls {
		c := &calls[i]
		var scripts []string
		if shellcmd.IsShell(c.Name) {
			scripts = shellCommandStrings(c.Args)
		} else if c.Name == "script" {
			scripts = scriptCommandStrings(c.Args)
		}
		for _, nested := range scripts {
			found, unknown := shellEnvValues(nested, name, logger)
			values = append(values, found...)
			dynamic = dynamic || unknown
		}
	}
	declaredValues, declaredDynamic := shellEnvDeclarations(file, command, name)
	values = append(values, declaredValues...)
	dynamic = dynamic || declaredDynamic
	return values, dynamic
}

func shellNestedEnvValues(file *syntax.File, name string, logger core.Logger) ([]string, bool) {
	var values []string
	dynamic := false
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		cmd, literal := literalValue(call.Args[0])
		if !literal || !shellcmd.IsShell(filepath.Base(cmd)) {
			return true
		}
		for _, arg := range call.Args[1:] {
			value, literal := literalValue(arg)
			if !literal || !strings.Contains(value, name) {
				continue
			}
			nested, nestedDynamic := shellEnvValues(value, name, logger)
			values = append(values, nested...)
			dynamic = dynamic || nestedDynamic
		}
		return true
	})
	return values, dynamic
}

func shellEnvDeclarations(file *syntax.File, command, name string) ([]string, bool) {
	var values []string
	dynamic := false
	add := func(key, value string, literal, selfReference bool) {
		if key != name {
			return
		}
		if !literal {
			if !selfReference {
				dynamic = true
			}
			return
		}
		values = append(values, value)
	}
	addAssign := func(assign *syntax.Assign) {
		if assign == nil || assign.Name == nil {
			return
		}
		// X= — пустое значение: claude 2.1.332 берёт CLAUDE_CONFIG_DIR через
		// ??, и пустой каталог настроек — текущий
		if assign.Value == nil && !assign.Naked && !assign.Append && assign.Array == nil && assign.Index == nil {
			add(assign.Name.Value, "", true, false)
			return
		}
		if assign.Value == nil {
			return
		}
		value, literal := literalValue(assign.Value)
		add(assign.Name.Value, value, literal, name == "HOME" && homeSelfReference(command, assign.Value))
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CallExpr:
			dynamic = shellEnvCallDeclaration(n, command, name, add, addAssign) || dynamic
		case *syntax.DeclClause:
			// префикс объявления (`HOME=/x export A`, DeclClause.Assigns с
			// mvdan.cc/sh v3.15) — как префикс вызова: в posix он остаётся
			for _, assign := range n.Assigns {
				addAssign(assign)
			}
			if !declarers()[n.Variant.Value] {
				return true
			}
			for _, assign := range n.Args {
				addAssign(assign)
			}
		}
		return true
	})
	return values, dynamic
}

func shellEnvCallDeclaration(call *syntax.CallExpr, command, name string, add func(string, string, bool, bool), addAssign func(*syntax.Assign)) bool {
	for _, assign := range call.Assigns {
		addAssign(assign)
	}
	if len(call.Args) == 0 {
		return false
	}
	cmd, ok := literalValue(call.Args[0])
	if !ok || !declarers()[cmd] || cmd == "local" {
		return false
	}
	dynamic := false
	for _, arg := range call.Args[1:] {
		value, literal := literalValue(arg)
		if literal {
			key, val, assigned := strings.Cut(value, "=")
			if assigned {
				add(key, val, true, false)
			}
			continue
		}
		start, end := int(arg.Pos().Offset()), int(arg.End().Offset())
		if start >= 0 && end >= start && end <= len(command) && strings.HasPrefix(command[start:end], name+"=") && !(name == "HOME" && homeSelfReference(command, arg)) {
			dynamic = true
		}
	}
	return dynamic
}

func shellEnvCallValues(command, name string) ([]string, bool, error) {
	calls, err := shellcmd.Calls(command)
	via := shellEnvWrapperVia(calls)
	if !via["env"] && !via["sudo"] && !via["systemd-run"] {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("shellcmd calls: %w", err)
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, false, fmt.Errorf("parse shell command: %w", err)
	}
	var values []string
	dynamic := false
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		found, unknown := shellEnvAssignmentsForCall(call, command, name, via)
		values = append(values, found...)
		dynamic = dynamic || unknown
		return true
	})
	return values, dynamic, nil
}

func shellEnvWrapperVia(calls []shellcmd.Call) map[string]bool {
	via := map[string]bool{}
	for i := range calls {
		call := &calls[i]
		base := filepath.Base(call.Name)
		if base == "env" || base == "sudo" || base == "systemd-run" {
			via[base] = true
		}
		for _, wrapper := range call.Via {
			via[wrapper] = true
		}
	}
	return via
}

func shellEnvAssignmentsForCall(call *syntax.CallExpr, source, name string, via map[string]bool) ([]string, bool) {
	cmd, literal := literalValue(call.Args[0])
	if !literal {
		return nil, false
	}
	base, args := filepath.Base(cmd), call.Args[1:]
	var values []string
	dynamic := false
	if base != "env" && via[base] && via["env"] {
		if found, unknown := nestedEnvAssignments(args, source, name); len(found) > 0 || unknown {
			values = append(values, found...)
			dynamic = dynamic || unknown
		}
	}
	switch base {
	case "env":
		words := shellWordsFromAST(args, source)
		found, unknown := envCallAssignments(words, name)
		values = append(values, found...)
		dynamic = dynamic || unknown
	case "sudo":
		if via["sudo"] {
			for _, assignment := range sudoAssignments(args) {
				if value, ok := selectedEnvValue(assignment, name); ok {
					values = append(values, value)
				}
			}
		}
	case "systemd-run":
		if via["systemd-run"] {
			for _, assignment := range systemdRunAssignments(args) {
				if value, ok := selectedEnvValue(assignment, name); ok {
					values = append(values, value)
				}
			}
		}
	}
	return values, dynamic
}

func nestedEnvAssignments(args []*syntax.Word, source, name string) ([]string, bool) {
	for i, arg := range args {
		word, ok := literalValue(arg)
		if !ok || filepath.Base(word) != "env" {
			continue
		}
		return envCallAssignments(shellWordsFromAST(args[i+1:], source), name)
	}
	return nil, false
}

func shellWordsFromAST(args []*syntax.Word, source string) []string {
	words := make([]string, len(args))
	for i, arg := range args {
		word, ok := literalValue(arg)
		if !ok {
			word = shellWordText(source, arg)
		}
		words[i] = word
	}
	return words
}

func selectedEnvValue(assignment, name string) (string, bool) {
	key, value, ok := strings.Cut(assignment, "=")
	return value, ok && key == name
}

func shellWordText(source string, word *syntax.Word) string {
	start, end := int(word.Pos().Offset()), int(word.End().Offset())
	if start < 0 || end < start || end > len(source) {
		return ""
	}
	return source[start:end]
}

func sudoAssignments(args []*syntax.Word) []string {
	var assignments []string
	for i := 0; i < len(args); i++ {
		arg, literal := literalValue(args[i])
		if !literal {
			continue
		}
		if arg == "--" {
			return append(assignments, shellWordsFromAST(args[i+1:], "")...)
		}
		if strings.HasPrefix(arg, "-") {
			if slices.Contains([]string{"-u", "--user", "-g", "--group", "-h", "--host", "-p", "--prompt", "-C", "--close-from", "-D", "--chdir", "-R", "--chroot"}, arg) {
				i++
			}
			continue
		}
		if strings.Contains(arg, "=") {
			assignments = append(assignments, arg)
			continue
		}
		break
	}
	return assignments
}

func systemdRunAssignments(args []*syntax.Word) []string {
	var assignments []string
	for i := 0; i < len(args); i++ {
		arg, literal := literalValue(args[i])
		if !literal {
			if strings.HasPrefix(shellWordTextFromWord(args[i]), "-") {
				continue
			}
			break
		}
		if arg == "-E" || arg == "--setenv" {
			i++
			if i < len(args) {
				value, ok := literalValue(args[i])
				if ok {
					assignments = append(assignments, value)
				}
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			break
		}
		if after, ok := strings.CutPrefix(arg, "--setenv="); ok {
			assignments = append(assignments, after)
			continue
		}
		if strings.HasPrefix(arg, "--") {
			if systemdRunOptionTakesValue(arg) {
				i++
			}
			continue
		}
		value, isSetenv, consumesNext := systemdRunShortValue(arg, args, i)
		if isSetenv {
			assignments = append(assignments, value)
		}
		if consumesNext {
			i++
		}
	}
	return assignments
}

func systemdRunShortValue(arg string, args []*syntax.Word, index int) (value string, isSetenv, consumesNext bool) {
	for j := 1; j < len(arg); j++ {
		option := "-" + string(arg[j])
		if !systemdRunOptionTakesValue(option) {
			continue
		}
		isSetenv = option == "-E"
		if attached := arg[j+1:]; attached != "" {
			return attached, isSetenv, false
		}
		if index+1 < len(args) {
			if isSetenv {
				value, _ = literalValue(args[index+1])
			}
			return value, isSetenv, true
		}
		return "", isSetenv, false
	}
	return "", false, false
}

func systemdRunOptionTakesValue(arg string) bool {
	// An explicit value belongs to this word, even when the option normally
	// takes a separate argument.
	if strings.Contains(arg, "=") {
		return false
	}
	if slices.Contains([]string{
		"-u", "--unit", "--description", "--slice", "-p", "--property", "-E", "--setenv", "--service-type",
		"--uid", "--gid", "--nice", "--working-directory", "--root-directory", "--expand-environment", "-M", "--machine",
		"-H", "--host", "--json", "--job-mode", "--background", "--path-property",
		"--socket-property", "--timer-property", "--on-active", "--on-boot", "--on-startup",
		"--on-unit-active", "--on-unit-inactive", "--on-calendar", "-C", "--capsule",
	}, arg) {
		return true
	}
	return false
}

func shellWordTextFromWord(word *syntax.Word) string {
	if len(word.Parts) == 0 {
		return ""
	}
	if lit, ok := word.Parts[0].(*syntax.Lit); ok {
		return lit.Value
	}
	return ""
}

func envCallAssignments(args []string, name string) ([]string, bool) {
	var values []string
	dynamic := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			i++
			if i < len(args) {
				key, val, assigned := strings.Cut(args[i], "=")
				if assigned && key == name {
					values = append(values, val)
				}
			}
			break
		}
		if arg == "-i" || arg == "--ignore-environment" {
			continue
		}
		if slices.Contains([]string{"-u", "--unset", "-C", "--chdir", "-S", "--split-string"}, arg) {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		key, val, assigned := strings.Cut(arg, "=")
		if !assigned {
			break
		}
		if key != name {
			continue
		}
		if strings.ContainsAny(val, "$`") {
			dynamic = true
		} else {
			values = append(values, val)
		}
	}
	return values, dynamic
}

func homeSelfReference(source string, node syntax.Node) bool {
	start, end := int(node.Pos().Offset()), int(node.End().Offset())
	if start < 0 || end < start || end > len(source) {
		return false
	}
	value := strings.TrimSpace(source[start:end])
	value = strings.Trim(value, `"'`)
	if key, rhs, ok := strings.Cut(value, "="); ok && key == "HOME" {
		value = strings.Trim(rhs, `"'`)
	}
	return value == "$HOME" || value == "${HOME}"
}

// maxSettingsSize — предел файла --settings: настройки — килобайты
const maxSettingsSize = 1 << 20

// agentToolCandidates — модель Agent: поле model, без него — модель
// определения агента subagent_type
func agentToolCandidates(input *core.ToolInput, agentModels func(string) []modelCandidate, logger core.Logger) []modelCandidate {
	var fields map[string]json.RawMessage
	if json.Unmarshal(input.ToolInput, &fields) != nil {
		return nil
	}
	if raw := fields["model"]; len(raw) > 0 && string(raw) != "null" {
		var model string
		if err := json.Unmarshal(raw, &model); err != nil {
			logger.Warn("поле модели Agent имеет неверный тип", "value", string(raw), "error", err)
			return []modelCandidate{{value: string(raw)}}
		}
		if strings.TrimSpace(model) != "" {
			return []modelCandidate{{value: model}}
		}
	}
	var agentType string
	if json.Unmarshal(fields["subagent_type"], &agentType) == nil && agentType != "" {
		return agentModels(agentType)
	}
	return nil
}

// agentFlagCandidates — модель агента claude --agent: имя из переменной не
// прочесть — модель переменной, как у --model
func agentFlagCandidates(agent word, files modelFiles) []modelCandidate {
	if !agent.literal {
		return []modelCandidate{{value: agent.text, dynamic: true}}
	}
	return files.agent(agent.text)
}

// modelFiles — файлы, откуда клиент берёт модель: --settings по пути и
// определение агента по имени
type modelFiles struct {
	settings func(path string, tilde shellcmd.Tilde, cwd string) [][]byte
	agent    func(name string) []modelCandidate
	// envValues — значения переменной для слов клиента: присваивания в
	// команде и env запроса; false — значение не установить
	envValues func(name string) ([]string, bool)
	// tempDirs — временные каталоги, куда можно писать журнал --debug-file
	tempDirs []string
}

// agentDefinitionModels — модель из определения агента name: Agent без
// model и claude --agent берут её оттуда. Определения — *.md в
// agentDirs, по симлинкам тоже; имя — поле name frontmatter, сравнивается
// точно и нормализованным, как в Claude Code 2.1.330 (приёмка 21.11).
// Модель определения проверяется по обычному списку одобренных моделей.
func agentDefinitionModels(ctx context.Context, name, cwd, home string, extra []string, logger core.Logger, rejectMissing bool) []modelCandidate {
	var found []modelCandidate
	definitionFound := false
	walk := agentWalk{seen: map[string]bool{}, logger: logger}
	dirs := append(agentDirs(ctx, cwd, home, logger), extra...)
	if builtinAgent(name) {
		pluginDirs := installedPluginAgentDirsLogged(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"), logger)
		dirs = slices.DeleteFunc(dirs, func(dir string) bool { return slices.Contains(pluginDirs, filepath.Clean(dir)) })
	}
	for _, dir := range dirs {
		// срок — каждому корню, как в Claude Code: большое дерево одного
		// каталога не снимает проверку остальных
		walk.deadline, walk.late = time.Now().Add(agentScanBudget), false
		walk.dir(dir)
	}
	for _, path := range walk.files {
		data, ok, err := readAgentDefinition(path)
		if err != nil {
			logger.Warn("model_guard: определение агента не читается, модель из него не проверена", "path", path, "error", err)
			continue
		}
		// больше maxAgentFile Claude Code определение не загружает; inherit
		// не задаёт отдельную модель и проверку проходит.
		if defName, model := agentFrontmatter(data, path); ok && agentNameMatches(defName, name) {
			definitionFound = true
			if model != "" && !strings.EqualFold(model, "inherit") {
				found = append(found, modelCandidate{value: model})
			}
		}
	}
	if rejectMissing && !definitionFound && !builtinAgent(name) {
		return []modelCandidate{{value: name, unknownAgent: true}}
	}
	return found
}

var managedSettingsPath = "/etc/claude-code/managed-settings.json"

// names confirmed in Claude Code 2.1.330 strings; Explore and Plan may be
// disabled by environment, but treating their names as built in is safe.
var builtinAgents = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"general-purpose": true, "Explore": true, "Plan": true, "claude-code-guide": true, "statusline-setup": true, "web-fetch": true, "claude": true, "fork": true}
})

func builtinAgent(name string) bool {
	if builtinAgents()[name] {
		return true
	}
	for builtin := range builtinAgents() {
		if strings.EqualFold(name, builtin) {
			return true
		}
	}
	return false
}

func agentNameMatches(defName, name string) bool {
	if sameAgentName(defName, name) {
		return true
	}
	_, pluginName, ok := strings.Cut(name, ":")
	return ok && sameAgentName(defName, pluginName)
}

// agentDirs — каталоги пользовательских и проектных определений, а также
// установленных плагинов из их реестра.
func agentDirs(ctx context.Context, cwd, home string, logger core.Logger) []string {
	var dirs []string
	if cwd != "" {
		cwd = filepath.Clean(cwd)
	}
	if config := claudeConfigDir(ctx); config != "" {
		dirs = append(dirs, filepath.Join(config, "agents"))
	}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".claude", "agents"))
		dirs = append(dirs, installedPluginAgentDirsLogged(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"), logger)...)
	}
	if cwd != "" {
		for dir := cwd; dir != ""; {
			dirs = append(dirs, filepath.Join(dir, ".claude", "agents"))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return dirs
}

type pluginRegistryError struct {
	kind string
	path string
	size int
	err  error
}

func (e *pluginRegistryError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("реестр %s: %v", e.path, e.err)
	}
	return fmt.Sprintf("реестр %s превышает лимит (%d байт)", e.path, e.size)
}

func (e *pluginRegistryError) Unwrap() error { return e.err }

func installedPluginAgentDirs(registry string) ([]string, error) {
	raw, err := os.ReadFile(registry)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &pluginRegistryError{kind: "read", path: registry, err: err}
	}
	if len(raw) > maxSettingsSize {
		return nil, &pluginRegistryError{kind: "size", path: registry, size: len(raw)}
	}
	var installed struct {
		Plugins map[string][]struct {
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &installed); err != nil {
		return nil, &pluginRegistryError{kind: "json", path: registry, err: err}
	}
	var dirs []string
	for _, entries := range installed.Plugins {
		for _, entry := range entries {
			if entry.InstallPath != "" && filepath.IsAbs(entry.InstallPath) {
				dirs = append(dirs, filepath.Join(entry.InstallPath, "agents"))
			}
		}
	}
	slices.Sort(dirs)
	return dirs, nil
}

func installedPluginAgentDirsLogged(registry string, logger core.Logger) []string {
	dirs, err := installedPluginAgentDirs(registry)
	if err != nil {
		var registryErr *pluginRegistryError
		if errors.As(err, &registryErr) {
			switch registryErr.kind {
			case "size":
				logger.Warn("model_guard: реестр установленных плагинов превышает лимит", "path", registry, "size", registryErr.size)
			case "json":
				logger.Warn("model_guard: реестр установленных плагинов имеет неверный JSON", "path", registry, "error", registryErr.err)
			default:
				logger.Warn("model_guard: реестр установленных плагинов не читается", "path", registry, "error", registryErr.err)
			}
		}
		return dirs
	}
	return dirs
}

// agentScanBudget — время на обход одного корня каталогов агентов: Claude
// Code обрывает обход каждого каталога через 3 с (AbortSignal.timeout на
// вызов, 2.1.330), хук не ждёт дольше
const agentScanBudget = 3 * time.Second

// agentWalk — обход каталогов агентов: обычные файлы *.md во всех
// подкаталогах, по симлинкам на файлы и каталоги, как Claude Code (rg
// --follow); каждый каталог — один раз по реальному пути (петли симлинков,
// ~/.claude/agents и как предок cwd, и как пользовательский)
type agentWalk struct {
	seen     map[string]bool
	deadline time.Time
	logger   core.Logger
	files    []string
	late     bool
}

func (w *agentWalk) dir(dir string) {
	if time.Now().After(w.deadline) {
		if !w.late {
			w.late = true
			w.logger.Warn("model_guard: обход каталогов агентов не уложился в срок, остальные определения не проверены", "budget", agentScanBudget, "dir", dir)
		}
		return
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		// нет каталога — определений в нём нет
		if !errors.Is(err, fs.ErrNotExist) {
			w.logger.Warn("model_guard: каталог агентов не читается, модели определений не проверены", "path", dir, "error", err)
		}
		return
	}
	if w.seen[real] {
		return
	}
	w.seen[real] = true
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.logger.Warn("model_guard: каталог агентов не читается, модели определений не проверены", "path", dir, "error", err)
		return
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path)
		if err != nil {
			// битый симлинк Claude Code тоже не прочтёт
			if !errors.Is(err, fs.ErrNotExist) {
				w.logger.Warn("model_guard: файл в каталоге агентов не читается, модель из него не проверена", "path", path, "error", err)
			}
			continue
		}
		if info.IsDir() {
			w.dir(path)
		} else if info.Mode().IsRegular() && strings.HasSuffix(e.Name(), ".md") {
			w.files = append(w.files, path)
		}
	}
}

// maxAgentFile — определение больше Claude Code не загружает (2.1.330)
const maxAgentFile = 1 << 20

// readAgentDefinition — определение агента целиком; ok=false — больше
// maxAgentFile, Claude Code его не загрузит
func readAgentDefinition(path string) (data []byte, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, fmt.Errorf("определение агента %s: %w", path, err)
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, maxAgentFile+1))
	if err != nil {
		return nil, false, fmt.Errorf("определение агента %s: %w", path, err)
	}
	return data, len(data) <= maxAgentFile, nil
}

// sameAgentName — имя subagent_type или --agent указывает на определение:
// точно или после нормализации Claude Code (NFKC, нижний регистр, без
// пробелов, тире \p{Pd} и _). Claude Code берёт нормализованное только при
// единственном совпадении — хук отказывает при любом, это шире
func sameAgentName(defName, name string) bool {
	return defName == name || normalizeAgentName(defName) == normalizeAgentName(name)
}

func normalizeAgentName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) || r == '_' {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFKC.String(name))
}

// agentFrontmatterBlock — frontmatter в начале определения, как в Claude
// Code: ^---\s*\n … \n---
var agentFrontmatterBlock = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^---\s*\n([\s\S]*?)\n---\s*(?:\n|$)`) })

// agentFrontmatter — name и model верхнего уровня frontmatter определения
// агента (YAML, как в Claude Code; BOM и CRLF снимаются); без name — имя
// файла. YAML не разобрался — ключи верхнего уровня построчно
func agentFrontmatter(data []byte, path string) (name, model string) {
	name = strings.TrimSuffix(filepath.Base(path), ".md")
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\uFEFF"), "\r\n", "\n")
	m := agentFrontmatterBlock().FindStringSubmatch(text)
	if m == nil {
		return name, ""
	}
	fields := map[string]any{}
	if yaml.Unmarshal([]byte(m[1]), &fields) != nil {
		fields = topLevelFields(m[1])
	}
	if v, ok := fields["name"].(string); ok && strings.TrimSpace(v) != "" {
		name = strings.TrimSpace(v)
	}
	if v, ok := fields["model"].(string); ok {
		model = strings.TrimSpace(v)
	}
	return name, model
}

// topLevelFields — ключи верхнего уровня frontmatter, который YAML не
// разобрал: строки без отступа key: value
func topLevelFields(text string) map[string]any {
	fields := map[string]any{}
	for line := range strings.Lines(text) {
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if key, value, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return fields
}

// readSettingsFile читает файл настроек, только обычный и не больше
// maxSettingsSize: чтение FIFO или /dev/zero повесило бы хук (ревью 12.11)
func readSettingsFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("файл настроек %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxSettingsSize {
		return nil, fmt.Errorf("не обычный файл или больше %d байт: %s", maxSettingsSize, info.Mode())
	}
	return os.ReadFile(path)
}

// modelClients — программы, которым модель задают в командной строке: cl
// передаёт флаги claude, worker run|ask|continue берёт --model
var modelClients = sync.OnceValue(func() []string { return []string{"claude", "cl", "codex", "opencode", "worker"} })

// clientDialect — по чьим правилам разбирать флаги клиента: cl — обёртка claude
func clientDialect(name string) string {
	if name == "cl" {
		return "claude"
	}
	return name
}

// commandCWDs возвращает cwd сессии и все известные цели cd, pushd и env -C.
func commandCWDs(command, initial string, homes []string, logger core.Logger) []string {
	paths := []string{}
	add := func(path string) {
		if path != "" && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	add(initial)
	calls, err := shellcmd.Calls(command)
	if calls == nil && err != nil {
		return paths
	}
	assigns := commandAssigns(command, logger)
	cwd := initial
	for i := range calls {
		call := &calls[i]
		if call.Name == "cd" || call.Name == "pushd" {
			resolved, assignErr := assignedArguments(call, assigns)
			if assignErr != nil {
				logger.Warn("model_guard: не удалось раскрыть значение аргумента", "error", assignErr)
				return paths
			}
			call = resolved
			for _, home := range homes {
				dir, known := changeDirKnown(call, cwd, home)
				if known && usableDirectory(dir, logger) {
					add(dir)
					cwd = dir
					break
				}
			}
		} else if call.Name == "env" {
			for _, home := range homes {
				if dir, found, known := envChdir(call.Args, cwd, home); found && known && usableDirectory(dir, logger) {
					add(dir)
					cwd = dir
					break
				}
			}
		}
	}
	return paths
}

// usableDirectory — каталог, в который cd выполнится. Stat идёт первым:
// открытие FIFO на чтение ждёт писателя и вешает хук
func usableDirectory(path string, logger core.Logger) bool {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		logger.Warn("model_guard: каталог запуска недоступен или не каталог и не рассматривается", "path", path, "error", err)
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		logger.Warn("model_guard: каталог запуска недоступен и не рассматривается", "path", path, "error", err)
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		logger.Warn("model_guard: не удалось проверить каталог запуска", "path", path, "error", err)
		return false
	}
	return info.IsDir()
}

// bashModelCandidatesAt — модели вызовов агентов в команде оболочки. Вызовы
// ищет akit shellcmd: он видит и вложенные скрипты (bash -c, ssh, here-doc на
// вход оболочке). Если shellcmd не разобрал команду, модели ищутся в её тексте
// (--model, -m, присваивание переменной модели). readSettings возвращает все
// прочитанные варианты файла --settings.
func bashModelCandidatesAt(command, initialCWD, home string, cwdCandidates []string, homes, configs pathSet, files modelFiles, settingsAt func(string, bool) []modelCandidate, agentAt func(string, string, []string) []modelCandidate, logger core.Logger) []modelCandidate {
	// `f() { "$@"; }; f claude …` исполняет `claude …`: команда с телами
	// функций на месте вызовов судится дальше вместо исходной
	inlined, functionUnknown := inlineShellFunctions(command, logger)
	return inlinedModelCandidatesAt(inlined, functionUnknown, initialCWD, home, cwdCandidates, homes, configs, files, settingsAt, agentAt, logger)
}

// inlinedModelCandidatesAt — bashModelCandidatesAt для команды, где функции
// уже раскрыты (inlineShellFunctions); functionUnknown — почему вызов
// функции не раскрыт
func inlinedModelCandidatesAt(command, functionUnknown, initialCWD, home string, cwdCandidates []string, homes, configs pathSet, files modelFiles, settingsAt func(string, bool) []modelCandidate, agentAt func(string, string, []string) []modelCandidate, logger core.Logger) []modelCandidate {
	calls, err := shellcmd.Calls(command)
	if calls == nil && err != nil {
		blanked, unknown, reparsed := reinlinedBlankedSubscripts(command, functionUnknown, logger)
		if reparsed {
			return inlinedModelCandidatesAt(blanked, unknown, initialCWD, home, cwdCandidates, homes, configs, files, settingsAt, agentAt, logger)
		}
		logger.Warn("model_guard: shellcmd не разобрал команду, модели ищутся в тексте", "error", err)
		return append(textModelCandidates(command), unparsedClientCandidates(command)...)
	}
	var found []modelCandidate
	if functionUnknown != "" {
		found = append(found, clientOptionCandidate("окружение не разобрано: вызов функции со словами claude или оболочки (или с префиксом окружения) не раскрыт — "+functionUnknown+"; вызови claude напрямую или обёрткой вида f() { \"$@\"; }"))
	}
	claude := false
	cwd := initialCWD
	for i := range calls {
		call := &calls[i]
		if nextCWD, changed := modelCallDirectory(call, cwd, home, logger); changed {
			cwd = nextCWD
			if !slices.Contains(cwdCandidates, nextCWD) {
				cwdCandidates = append(cwdCandidates, nextCWD)
			}
			continue
		}
		if isShellName(call.Name) {
			nested, nestedErr := nestedShellModelCandidates(command, call, cwd, home, homes, configs, files, settingsAt, agentAt, logger)
			if nestedErr != nil {
				logger.Warn("model_guard: не удалось разобрать присваивания перед вложенной оболочкой", "error", nestedErr)
				continue
			}
			found = append(found, nested...)
			continue
		}
		resolved, resolveErr := computedClientCall(call, command, logger)
		if resolveErr != nil {
			logger.Warn("model_guard: имя вызова из подстановки не разобрано, вызов судится как есть", "error", resolveErr)
		}
		if resolved != nil {
			call = resolved
		}
		callFound, isClaude := modelCallCandidates(call, cwd, home, cwdCandidates, homes, configs, files, settingsAt, agentAt)
		found = append(found, knownModels(command, callFound)...)
		claude = claude || isClaude
	}
	found = append(found, writtenHookSettingsCandidates(command)...)
	if claude {
		found = append(found, envModelCandidates(command, calls, logger)...)
		found = append(found, writtenProtectedFileCandidates(command)...)
		found = append(found, clientEnvironmentCandidates(command, calls, home, logger)...)
	}
	environmentUnknown, environmentErr := environmentHazard(command, claude)
	if environmentErr != nil {
		logger.Warn("model_guard: окружение не разобрано", "error", environmentErr)
	}
	if environmentUnknown || environmentErr != nil {
		found = append(found, clientOptionCandidate("окружение клиента claude задано через вычисляемое имя или обёртку: HOME и CLAUDE_CONFIG_DIR могут изменить настройки и хуки; укажи имена переменных литералами, убери присваивания HOME, его снятие через env -u, CLAUDE_CONFIG_DIR и переменные вроде CLAUDE_CODE_SIMPLE, затем вызови claude напрямую"))
	}
	if err != nil {
		logger.Warn("model_guard: shellcmd разобрал команду не целиком, модели ищутся и в тексте", "error", err)
		found = append(found, partlyParsedCandidates(command, err)...)
	}
	if whichClaudeSubstitution().MatchString(command) {
		// модели в тексте, где $(which claude) стоит вместо claude: и в
		// тексте промпта или тела here-doc (так было до computedClientCall,
		// который судит сам вызов)
		found = append(found, textModelCandidates(whichClaudeSubstitution().ReplaceAllString(command, "claude"))...)
	}
	// скрипт на stdin оболочки — после всех cd команды; вызовы claude в нём
	// shellcmd отдал и циклу выше: повтор причины снимается
	stdinFound, stdinErr := stdinScriptCandidates(command, calls, func(script string) []modelCandidate {
		return bashModelCandidatesAt(script, cwd, home, []string{cwd}, homes, configs, files, settingsAt, agentAt, logger)
	})
	if stdinErr != nil {
		// команду, которую mvdan/sh не разобрал, а shellcmd разобрал, судят
		// вызовы shellcmd выше
		logger.Warn("model_guard: скрипт на stdin оболочки не судится", "error", stdinErr)
		return found
	}
	return append(found, withoutRepeats(stdinFound, found)...)
}

// informationalClientCall — справка, версия и список сессий модель не запускают; внутри ssh отказ прежний
func informationalClientCall(call *shellcmd.Call) bool {
	dialect, args, _ := clientCallWords(call)
	return dialect == "claude" && len(args) > 0 && !afterXargs(*call) && !slices.Contains(call.Via, "ssh") && (call.Name == "cl" && args[0].text == "--cl-ls" ||
		len(args) == 1 && slices.Contains([]string{"-h", "--help", "-v", "--version"}, args[0].text))
}

// knownModels — переменная цикла (for m in luna terra) заменена её значениями
func knownModels(command string, candidates []modelCandidate) []modelCandidate {
	if !slices.ContainsFunc(candidates, func(c modelCandidate) bool { return c.dynamic }) {
		return candidates
	}
	v, parseErr := parseShellValues(command)
	var found []modelCandidate
	for _, candidate := range candidates {
		var values []string
		if parseErr == nil && candidate.dynamic {
			loop, _ := forLoopValues(v.file, strings.Trim(candidate.value, `"${}`))
			if all, err := v.word(candidate.value); err == nil && len(loop) > 0 {
				values = all
			}
		}
		if values == nil {
			found = append(found, candidate)
		}
		for _, value := range values {
			found = append(found, modelCandidate{value: value})
		}
	}
	return found
}

// partlyParsedCandidates — вызовы найдены не все (err от shellcmd):
// вложенный скрипт, который akit не разобрал (fish вне простого
// подмножества: and, set -x, подстановка), отдаёт только вызов оболочки —
// модели ищутся в тексте этого скрипта (set -x в fish -c не задаёт модель
// claude за ним), без него — в тексте команды
func partlyParsedCandidates(command string, err error) []modelCandidate {
	text := command
	if nested, ok := errors.AsType[*shellcmd.NestedError](err); ok {
		text = nested.Script
	}
	return append(textModelCandidates(text), unparsedClientCandidates(text)...)
}

// reinlinedBlankedSubscripts — команда, которую shellcmd не разобрал из-за
// ключа ассоциативного массива с `:` или `#`: текст с затёртыми ключами
// (blankLiteralSubscripts) и раскрытыми заново функциями — mvdan не
// разобрал исходный текст и функции не раскрыл; unknown — причина
// нераскрытого вызова (иначе прежняя functionUnknown); false — затирание не
// помогло
func reinlinedBlankedSubscripts(command, functionUnknown string, logger core.Logger) (string, string, bool) {
	blanked, changed := blankLiteralSubscripts(command)
	if !changed {
		return "", "", false
	}
	if _, err := shellcmd.Calls(blanked); err != nil {
		logger.Warn("model_guard: shellcmd не разобрал и команду с затёртыми ключами массивов", "error", err)
		return "", "", false
	}
	reinlined, unknown := inlineShellFunctions(blanked, logger)
	if unknown == "" {
		unknown = functionUnknown
	}
	return reinlined, unknown, true
}

func nestedShellModelCandidates(command string, call *shellcmd.Call, cwd, home string, homes, configs pathSet, files modelFiles, settingsAt func(string, bool) []modelCandidate, agentAt func(string, string, []string) []modelCandidate, logger core.Logger) ([]modelCandidate, error) {
	outerAssigns, visibleAt, err := nestedShellVisibleAssignments(command, call)
	if err != nil {
		return nil, err
	}
	var found []modelCandidate
	args, matched, renderErr := outerShellArgumentValues(command, call, outerAssigns, visibleAt)
	if renderErr != nil {
		return nil, fmt.Errorf("разбор argv вложенной оболочки: %w", renderErr)
	}
	if !matched {
		args = call.Args
	}
	if call.Name == "ssh" {
		// ssh передаёт удалённой оболочке слова после host как одну команду;
		// shellCommandStrings предназначен для флагов -c локальных оболочек.
		if len(args) > 1 {
			args = []string{strings.Join(args[1:], " ")}
		} else {
			args = nil
		}
	}
	for _, nested := range shellCommandStrings(args) {
		found = append(found, bashModelCandidatesAt(nested, cwd, home, []string{cwd}, homes, configs, files, settingsAt, agentAt, logger)...)
	}
	if call.Name == "ssh" && len(args) == 1 {
		found = append(found, bashModelCandidatesAt(args[0], cwd, home, []string{cwd}, homes, configs, files, settingsAt, agentAt, logger)...)
	}
	return found, nil
}

func nestedShellVisibleAssignments(command string, call *shellcmd.Call) ([]shellcmd.Assign, int, error) {
	visibleAt := 0
	assignmentText := ""
	if call.Offset >= 0 && call.Offset <= len(command) {
		visibleAt = call.Offset
		assignmentText = command[:call.Offset]
	} else if slices.Contains(call.Via, "tmux") {
		if outerCalls, outerErr := shellcmd.Calls(command); outerErr == nil {
			for i := range outerCalls {
				if outerCalls[i].Name == "tmux" && outerCalls[i].Offset >= 0 && outerCalls[i].Offset <= len(command) {
					visibleAt = outerCalls[i].Offset
					assignmentText = command[:visibleAt]
					break
				}
			}
		}
	}
	outerAssigns, err := shellcmd.Assigns(assignmentText)
	if err != nil {
		return nil, 0, fmt.Errorf("разбор присваиваний перед вложенной оболочкой: %w", err)
	}
	return outerAssigns, visibleAt, nil
}

// outerShellArgumentValues evaluates only parameter expansions that the outer
// shell performs while building this command's argv. Prefix assignments on the
// same command are deliberately unavailable during that expansion.
func outerShellArgumentValues(command string, call *shellcmd.Call, assigns []shellcmd.Assign, visibleAt int) ([]string, bool, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, false, fmt.Errorf("разбор команды для argv оболочки: %w", err)
	}
	if call.Offset < 0 || call.Offset >= len(command) {
		return nil, false, nil
	}
	var result []string
	found := false
	syntax.Walk(file, func(node syntax.Node) bool {
		outer, ok := node.(*syntax.CallExpr)
		if !ok || found {
			return !found
		}
		commandIndex := -1
		for i, word := range outer.Args {
			if int(word.Pos().Offset()) == call.Offset {
				commandIndex = i
				break
			}
		}
		if commandIndex < 0 {
			return true
		}
		blocked := make(map[string]bool)
		for _, assignment := range outer.Assigns {
			if assignment.Name != nil {
				blocked[assignment.Name.Value] = true
			}
		}
		for _, word := range outer.Args[commandIndex+1:] {
			value, ok := outerShellWordValue(command, word, assigns, visibleAt, blocked)
			if !ok {
				return true
			}
			result = append(result, value)
		}
		found = true
		return false
	})
	return result, found, nil
}

func outerShellWordValue(command string, word *syntax.Word, assigns []shellcmd.Assign, visibleAt int, blocked map[string]bool) (string, bool) {
	var b strings.Builder
	if !appendOuterShellParts(&b, word.Parts, command, assigns, visibleAt, blocked) {
		return "", false
	}
	return b.String(), true
}

func appendOuterShellParts(b *strings.Builder, parts []syntax.WordPart, command string, assigns []shellcmd.Assign, visibleAt int, blocked map[string]bool) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(shellOuterLiteral(p.Value))
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			if !appendOuterShellParts(b, p.Parts, command, assigns, visibleAt, blocked) {
				return false
			}
		case *syntax.ParamExp:
			if !appendOuterShellParameter(b, command, p, assigns, visibleAt, blocked) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func appendOuterShellParameter(b *strings.Builder, command string, p *syntax.ParamExp, assigns []shellcmd.Assign, visibleAt int, blocked map[string]bool) bool {
	if p.Param == nil {
		return false
	}
	value, known := "", false
	name := p.Param.Value
	if !blocked[name] {
		for i := len(assigns) - 1; i >= 0; i-- {
			a := assigns[i]
			if a.Name == name && a.VisibleAt(visibleAt) {
				value, known = a.Value, !a.Unknown && !a.Append && !strings.ContainsAny(a.Value, "$`~")
				break
			}
		}
	}
	if known && simpleVariableParameter(p) {
		b.WriteString(value)
		return true
	}
	start, end := int(p.Pos().Offset()), int(p.End().Offset())
	if start < 0 || end < start || end > len(command) {
		return false
	}
	b.WriteString(command[start:end])
	return true
}

func shellOuterLiteral(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) {
			i++
			if text[i] == '\n' {
				continue
			}
		}
		b.WriteByte(text[i])
	}
	return b.String()
}

var whichClaudeSubstitution = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\$\(\s*(?:which\s+claude|command\s+-v\s+claude)\s*\)`)
})

func modelCallDirectory(call *shellcmd.Call, cwd, home string, logger core.Logger) (string, bool) {
	if call.Name == "cd" || call.Name == "pushd" {
		if next, known := changeDirKnown(call, cwd, home); known && usableDirectory(next, logger) {
			return next, true
		}
		return cwd, true
	}
	if call.Name == "env" {
		if dir, found, known := envChdir(call.Args, cwd, home); found {
			if known && usableDirectory(dir, logger) {
				return dir, true
			}
		}
		return cwd, true
	}
	return cwd, false
}

// clientCallWords — диалект клиента модели в вызове и слова его аргументов
// (clientInvocation: у запускателя пакета — после пакета, у screen — после
// программы); false — вызов не клиента
func clientCallWords(call *shellcmd.Call) (string, []word, bool) {
	dialect, literalOffset, ok := clientInvocation(call.Name, call.Args, call.Raw)
	if !ok {
		return "", nil, false
	}
	callArgs := call.Args[literalOffset:]
	literalArgs, ansi := shellCallArgumentMetadata(call)
	args := modelCallWords(call, callArgs, literalArgs, literalOffset)
	for i := range args {
		if index := i + literalOffset; index < len(ansi) && ansi[index].present {
			args[i].text = ansi[index].text
			args[i].invalidANSI = ansi[index].invalid
			args[i].ansiEscapedQuote = ansi[index].escapedQuote
		}
	}
	braceWords, err := shellBraceWords(call.Raw)
	for i := range args {
		// вызов не разобран: фигурных скобок не видно, любое слово может
		// разбиться
		args[i].braces = err != nil || braceWords[args[i].text]
	}
	return dialect, args, true
}

type ansiWord struct {
	text         string
	present      bool
	invalid      bool
	escapedQuote bool
}

// shellCallArgumentMetadata uses the same wrapper expansion as call discovery
// to locate the client's source word, then recovers each argv word by position.
// cyclomatic-complexity: safe — the checks keep parsing and argument offsets aligned.
func shellCallArgumentMetadata(target *shellcmd.Call) ([]bool, []ansiWord) {
	raw := target.Raw
	calls, callsErr := shellcmd.Calls(raw)
	// silent-error-handling: safe — the ordinary call parser reports malformed input separately.
	if callsErr != nil {
		return nil, nil
	}
	offset := -1
	for i := range calls {
		if calls[i].Name == target.Name && slices.Equal(calls[i].Args, target.Args) {
			offset = calls[i].Offset
			break
		}
	}
	if offset < 0 {
		return nil, nil
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(raw), "")
	// silent-error-handling: safe — shellBraceWords parses the same call and rejects it on error.
	if err != nil {
		return nil, nil
	}
	var words []ansiWord
	var flags []bool
	found := false
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 || found {
			return true
		}
		startIndex := -1
		for i, arg := range call.Args {
			if int(arg.Pos().Offset()) == offset {
				startIndex = i
				break
			}
		}
		if startIndex < 0 {
			return true
		}
		args := call.Args[startIndex+1:]
		words = make([]ansiWord, len(args))
		flags = make([]bool, len(args))
		found = true
		for i, w := range args {
			start, end := int(w.Pos().Offset()), int(w.End().Offset())
			if start >= 0 && start <= end && end <= len(raw) {
				flags[i] = shellWordSourceLiteral(raw[start:end])
			}
			invalid := false
			hasANSI := false
			escapedQuote := false
			for _, part := range w.Parts {
				q, ok := part.(*syntax.SglQuoted)
				if !ok || !q.Dollar {
					continue
				}
				hasANSI = true
				escapedQuote = escapedQuote || strings.Contains(q.Value, `\'`)
				_, err := shellANSIValue(q.Value)
				invalid = invalid || err != nil
			}
			if value, ok := literalValue(w); hasANSI && ok {
				words[i] = ansiWord{text: value, present: true, invalid: invalid, escapedQuote: escapedQuote}
			}
		}
		return false
	})
	return flags, words
}

func modelCallCandidates(call *shellcmd.Call, cwd, home string, cwdCandidates []string, homes, configs pathSet, files modelFiles, settingsAt func(string, bool) []modelCandidate, agentAt func(string, string, []string) []modelCandidate) ([]modelCandidate, bool) {
	dialect, args, ok := clientCallWords(call)
	if !ok || informationalClientCall(call) {
		return nil, false
	}
	callExtraDirs := []string{}
	localFiles := files
	if localFiles.settings != nil {
		read := localFiles.settings
		localFiles.settings = func(path string, tilde shellcmd.Tilde, cwd string) [][]byte { return read(path, tilde, cwd) }
	}
	if agentAt != nil {
		localFiles.agent = func(name string) []modelCandidate {
			var candidates []modelCandidate
			for _, candidateCWD := range cwdCandidates {
				candidates = append(candidates, agentAt(name, candidateCWD, callExtraDirs)...)
			}
			return candidates
		}
	}
	var found []modelCandidate
	if dialect == "claude" {
		found, args = claudeCallCandidates(call, args, files, cwd, home)
		callExtraDirs = claudeAddedAgentDirs(args, cwd, home)
		found = append(found, claudeSettingsCandidates(cwdCandidates, homes, configs, settingsAt)...)
	}
	found = append(found, candidatesFromArgs(dialect, args, localFiles)...)
	return found, dialect == "claude"
}

func modelCallWords(call *shellcmd.Call, callArgs []string, literalArgs []bool, offset int) []word {
	args := make([]word, len(callArgs))
	for i, arg := range callArgs {
		shellLiteral := i+offset < len(literalArgs) && literalArgs[i+offset]
		args[i] = word{text: arg, literal: !strings.ContainsAny(arg, "$`"), shellLiteral: shellLiteral, shellLiteralKnown: true, tilde: call.ArgTilde(i + offset)}
	}
	return args
}

func claudeSettingsCandidates(cwdCandidates []string, homes, configs pathSet, settingsAt func(string, bool) []modelCandidate) []modelCandidate {
	if settingsAt == nil {
		return nil
	}
	var found []modelCandidate
	for _, candidateCWD := range cwdCandidates {
		found = append(found, settingsAt(candidateCWD, true)...)
	}
	if homes.dynamic || configs.dynamic {
		found = append(found, modelCandidate{value: "HOME or CLAUDE_CONFIG_DIR", dynamic: true})
	}
	return found
}

var protectedSettingsTarget = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:settings(?:\.local)?\.json|agents/[^\s"';&|<>]+\.md)`)
})
var writtenAgentTarget = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:^|/)agents/.+\.md$`) })

// protectedWriteTargetSet — цели записи в settings и агентов; copied — те
// из них, что пишут sed -i, cp, mv, install и tee: их содержимое не видно
func protectedWriteTargetSet(command string) (targets, copied []string) {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	//nolint:silent-error-handling // запись не проверяется: решение 27.11, см. model-guard-word-values-rest
	if err != nil {
		return nil, nil
	}
	byCommand := false
	addTarget := func(value string) {
		if protectedSettingsTarget().MatchString(value) || explicitSettingsTarget(command, value) {
			targets = append(targets, value)
			if byCommand {
				copied = append(copied, value)
			}
		}
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			byCommand = false
			for _, redirect := range n.Redirs {
				switch redirect.Op.String() {
				case ">", ">>", ">|", "&>", "&>>":
					if value, literal := literalValue(redirect.Word); literal {
						addTarget(value)
					}
				}
			}
		case *syntax.CallExpr:
			byCommand = true
			scanProtectedCall(n, command, addTarget)
		}
		return true
	})
	return targets, copied
}

func scanProtectedCall(call *syntax.CallExpr, command string, addTarget func(string)) {
	if len(call.Args) < 2 {
		return
	}
	name, literal := literalValue(call.Args[0])
	if !literal {
		return
	}
	base := filepath.Base(name)
	if base == "sed" {
		scanSedTargets(call.Args[1:], command, addTarget)
		return
	}
	if slices.Contains([]string{"cp", "mv", "install", "tee"}, base) {
		scanCopyTargets(call.Args, command, base, addTarget)
	}
}

func scanSedTargets(args []*syntax.Word, command string, addTarget func(string)) {
	if !sedInPlace(args) {
		return
	}
	for _, arg := range args {
		value, ok := literalValue(arg)
		if ok && !strings.HasPrefix(value, "-") && (protectedSettingsTarget().MatchString(value) || explicitSettingsTarget(command, value)) {
			addTarget(value)
		}
	}
}

func scanCopyTargets(args []*syntax.Word, command, base string, addTarget func(string)) {
	positional, targetDirectory := copyCommandArguments(args, command)
	if targetDirectory != "" {
		addTarget(targetDirectory)
		for _, source := range positional {
			addTarget(filepath.Join(targetDirectory, filepath.Base(source)))
		}
	}
	if len(positional) == 0 {
		return
	}
	if base == "tee" {
		for _, target := range positional {
			addTarget(target)
		}
		return
	}
	target := positional[len(positional)-1]
	addTarget(target)
	if strings.HasSuffix(target, string(os.PathSeparator)) && len(positional) > 1 {
		addTarget(filepath.Join(target, filepath.Base(positional[len(positional)-2])))
	}
}

func copyCommandArguments(args []*syntax.Word, command string) ([]string, string) {
	var positional []string
	targetDirectory := ""
	for i := 1; i < len(args); i++ {
		value, isLiteral := literalValue(args[i])
		if !isLiteral {
			if value = shellWordText(command, args[i]); protectedSettingsTarget().MatchString(value) {
				positional = append(positional, value)
			}
			continue
		}
		if (value == "-t" || value == "--target-directory") && i+1 < len(args) {
			target, ok := literalValue(args[i+1])
			if ok {
				targetDirectory = target
			}
			i++
			continue
		}
		if after, ok := strings.CutPrefix(value, "--target-directory="); ok {
			targetDirectory = after
			continue
		}
		if strings.HasPrefix(value, "-") {
			continue
		}
		positional = append(positional, value)
	}
	return positional, targetDirectory
}

// sedInPlace — sed правит файлы на месте: -i, -ni, -i.bak, --in-place[=…]
func sedInPlace(args []*syntax.Word) bool {
	for _, arg := range args {
		value, ok := literalValue(arg)
		if ok && (strings.HasPrefix(value, "-") && !strings.HasPrefix(value, "--") && strings.Contains(value, "i") || value == "--in-place" || strings.HasPrefix(value, "--in-place=")) {
			return true
		}
	}
	return false
}

var settingsFileArgument = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|\s)--settings(?:=|\s+)("[^"]*"|'[^']*'|[^\s;&|]+)`)
})

func explicitSettingsTarget(command, target string) bool {
	target = filepath.Clean(strings.Trim(target, `"'`))
	for _, match := range settingsFileArgument().FindAllStringSubmatch(command, -1) {
		path := strings.Trim(match[1], `"'`)
		if strings.HasPrefix(strings.TrimSpace(path), "{") {
			continue
		}
		if filepath.Clean(path) == target {
			return true
		}
	}
	return false
}

// writtenProtectedFileCandidates — модели из записей в settings и
// определения агентов в той же команде. Агентов решает белый список
// (writtenAgentDefinitionCandidates), settings — разбор JSON ниже; разбор
// settings ответа об агенте не меняет
func writtenProtectedFileCandidates(command string) []modelCandidate {
	agentModels, agentReason := agentWriteCandidates(command)
	if agentReason != "" {
		agentModels = append(agentModels, modelCandidate{value: agentReason, unknownAgentWrite: true})
	}
	targets, copied := protectedWriteTargetSet(command)
	if len(targets) == 0 {
		return agentModels
	}
	found, parsedSettingsContents, parsedSettingsModels, unknownSettings := writtenSettingsCandidates(command, copied)
	found = append(found, agentModels...)
	for _, target := range targets {
		target = strings.Trim(target, "\"'")
		if writtenAgentTarget().MatchString(target) {
			continue
		}
		isParsedSettings := (protectedSettingsTarget().MatchString(target) || explicitSettingsTarget(command, target)) && parsedSettingsContents && parsedSettingsModels
		if !isParsedSettings || unknownSettings[target] {
			found = append(found, modelCandidate{value: target, unknownWrite: true})
		}
	}
	return found
}

func writtenSettingsCandidates(command string, copied []string) ([]modelCandidate, bool, bool, map[string]bool) {
	decoded := strings.ReplaceAll(command, "\\\"", "\"")
	decoded = strings.ReplaceAll(decoded, "\\\\n", "\n")
	unknownSettings := map[string]bool{}
	for _, target := range copied {
		unknownSettings[strings.Trim(target, "\"'")] = true
	}
	found := writtenInlineModelCandidates(decoded)
	objects := jsonObjects(decoded)
	jsonFound, parsedSettingsContents, parsedSettingsModels := writtenJSONCandidates(objects, decoded)
	found = append(found, jsonFound...)
	scanWrittenSettingsTargets(decoded, parsedSettingsContents, unknownSettings)
	return found, parsedSettingsContents, parsedSettingsModels, unknownSettings
}

func writtenInlineModelCandidates(decoded string) []modelCandidate {
	var found []modelCandidate
	for _, match := range writtenModel().FindAllStringSubmatch(decoded, -1) {
		if match[1] == "model" {
			found = append(found, modelCandidate{value: match[2]})
		} else if c, ok := envCandidate(match[1], match[2], false); ok {
			found = append(found, c)
		}
	}
	return found
}

func writtenJSONCandidates(objects [][]byte, decoded string) ([]modelCandidate, bool, bool) {
	var found []modelCandidate
	parsedSettingsContents := false
	parsedSettingsModels := false
	for _, raw := range objects {
		if json.Valid(raw) {
			parsedSettingsContents = true
			settings := settingsCandidates(raw, nil)
			parsedSettingsModels = parsedSettingsModels || len(settings) > 0
			found = append(found, settings...)
		} else {
			found = append(found, writtenOverrideCandidates(raw)...)
		}
	}
	if len(objects) == 0 {
		found = append(found, writtenOverrideCandidates([]byte(decoded))...)
	}
	return found, parsedSettingsContents, parsedSettingsModels
}

func scanWrittenSettingsTargets(decoded string, parsedSettingsContents bool, unknownSettings map[string]bool) {
	if file, err := syntax.NewParser().Parse(strings.NewReader(decoded), ""); err == nil {
		syntax.Walk(file, func(node syntax.Node) bool {
			markWrittenSettingsNode(node, decoded, parsedSettingsContents, unknownSettings)
			return true
		})
	}
}

func markWrittenSettingsNode(node syntax.Node, decoded string, parsedSettingsContents bool, unknownSettings map[string]bool) {
	if call, ok := node.(*syntax.CallExpr); ok && len(call.Args) > 1 {
		markSedSettingsTargets(call, decoded, unknownSettings)
		return
	}
	stmt, ok := node.(*syntax.Stmt)
	if !ok {
		return
	}
	stmtHasHeredoc := false
	for _, redirect := range stmt.Redirs {
		stmtHasHeredoc = stmtHasHeredoc || redirect.Hdoc != nil
	}
	for _, redirect := range stmt.Redirs {
		if redirect.Word == nil {
			continue
		}
		target, literal := literalValue(redirect.Word)
		if literal && (protectedSettingsTarget().MatchString(target) || explicitSettingsTarget(decoded, target)) && writtenRedirectIsUnknown(redirect, stmtHasHeredoc, parsedSettingsContents) {
			unknownSettings[strings.Trim(target, "\"'")] = true
		}
	}
}

func markSedSettingsTargets(call *syntax.CallExpr, decoded string, unknownSettings map[string]bool) {
	name, literal := literalValue(call.Args[0])
	if !literal || filepath.Base(name) != "sed" || !sedInPlace(call.Args[1:]) {
		return
	}
	for _, arg := range call.Args[1:] {
		if value, ok := literalValue(arg); ok && (protectedSettingsTarget().MatchString(value) || explicitSettingsTarget(decoded, value)) {
			unknownSettings[strings.Trim(value, "\"'")] = true
		}
	}
}

func writtenRedirectIsUnknown(redirect *syntax.Redirect, stmtHasHeredoc, parsedSettingsContents bool) bool {
	if redirect.Op.String() == ">>" {
		return true
	}
	return !stmtHasHeredoc && !parsedSettingsContents && (redirect.Op.String() == ">" || redirect.Op.String() == ">|")
}

func envChdir(args []string, cwd, home string) (string, bool, bool) {
	for i := 0; i < len(args); i++ {
		var value string
		switch {
		case args[i] == "-C" || args[i] == "--chdir":
			if i+1 >= len(args) {
				return "", true, false
			}
			i++
			value = args[i]
		case strings.HasPrefix(args[i], "--chdir="):
			value = strings.TrimPrefix(args[i], "--chdir=")
		default:
			continue
		}
		path, known := knownPath(value, home)
		if !known {
			return "", true, false
		}
		return resolvePath(path, 0, cwd, home), true, true
	}
	return "", false, false
}

// claudeAddedAgentDirs — каталоги агентов из пар --add-dir и --plugin-dir
// (scanClaudeArguments: --opt=value уже разделено)
func claudeAddedAgentDirs(args []word, cwd, home string) []string {
	var dirs []string
	for i := 0; i+1 < len(args); i++ {
		if args[i].text != "--add-dir" && args[i].text != "--plugin-dir" {
			continue
		}
		i++
		text, known := knownPath(args[i].text, home)
		if !known {
			continue
		}
		resolved := resolvePath(text, args[i].tilde, cwd, home)
		dirs = append(dirs, resolved, filepath.Join(resolved, ".claude", "agents"))
	}
	return dirs
}

// claudeConfigDir — CLAUDE_CONFIG_DIR запроса: относительный путь — от cwd
// запроса, как его открыл бы процесс хука
func claudeConfigDir(ctx context.Context) string {
	request, ok := hookctx.Request(ctx)
	if !ok {
		return ""
	}
	return request.Path(hookctx.EnvClaudeConfigDir)
}

// modelClientWord — отдельное слово клиента из modelClients (не .claude/ и не claude-hooks)
var modelClientWord = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(^|[^[:alnum:]_.-])(claude|cl|codex|opencode|worker)([^[:alnum:]_.-]|$)`)
})

// envModelMention — присваивание переменной модели в тексте команды: A=x
// или set -x A x (fish)
var envModelMention = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(?:(` + modelEnvPattern() + `)=|set(?:\s+-\w+)*\s+(` + modelEnvPattern() + `)\s+)["']?([^\s"';&|]*)`)
})

// textModelCandidates — модели в тексте команды, которую не разобрала
// оболочка: --model, -m у агента и присваивания переменных модели, если в
// команде есть агент
func textModelCandidates(command string) []modelCandidate {
	if !modelClientWord().MatchString(command) {
		return nil
	}
	var found []modelCandidate
	for _, pattern := range []*regexp.Regexp{longModelMentionPattern(), shortModelMentionPattern()} {
		for _, m := range pattern.FindAllStringSubmatchIndex(command, -1) {
			if printedMention(command, m[0]) {
				continue
			}
			v := command[m[2]:m[3]]
			found = append(found, modelCandidate{value: v, dynamic: strings.ContainsAny(v, "$`")})
		}
	}
	return append(found, envTextCandidates(command)...)
}

// textKeywords слова перед командой в простой команде: and, or, not у fish,
// ключевые слова условий и циклов
var textKeywords = sync.OnceValue(func() []string {
	return []string{"and", "or", "not", "begin", "if", "while", "then", "do", "else", "!", "{"}
})

// textPrinters команды, которые печатают свои слова, а не запускают их
var textPrinters = sync.OnceValue(func() []string { return []string{"echo", "printf", "print"} })

// printedMention — упоминание модели с позиции at стоит в простой команде,
// которая его печатает (echo claude --model x): текст, а не запуск. Простая
// команда — от последнего ; & | ( ` или перевода строки до at, без
// ключевых слов в начале
func printedMention(text string, at int) bool {
	segment := text[strings.LastIndexAny(text[:at], ";&|(`\n")+1 : at]
	words := strings.Fields(segment)
	for len(words) > 0 && slices.Contains(textKeywords(), words[0]) {
		words = words[1:]
	}
	return len(words) > 0 && slices.Contains(textPrinters(), words[0])
}

// envTextCandidates — присваивания переменных модели в тексте скрипта
func envTextCandidates(script string) []modelCandidate {
	var found []modelCandidate
	for _, m := range envModelMention().FindAllStringSubmatch(script, -1) {
		if c, ok := envCandidate(m[1]+m[2], m[3], strings.ContainsAny(m[3], "$`")); ok {
			found = append(found, c)
		}
	}
	return found
}

// modelEnvNames — переменные Claude Code, которые явно задают модель.
var modelEnvNames = sync.OnceValue(func() map[string]struct{} {
	return map[string]struct{}{
		"ANTHROPIC_MODEL": {}, "ANTHROPIC_DEFAULT_MODEL": {},
		"ANTHROPIC_DEFAULT_OPUS_MODEL": {}, "ANTHROPIC_DEFAULT_SONNET_MODEL": {},
		"ANTHROPIC_DEFAULT_FABLE_MODEL": {}, "CLAUDE_CODE_SUBAGENT_MODEL": {},
		"CLAUDE_CODE_WORKFLOW_SUBAGENT_MODEL": {},
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":       {}, "ANTHROPIC_SMALL_FAST_MODEL": {},
		"CLAUDE_CODE_AUTO_MODE_MODEL": {}, "CLAUDE_CODE_BG_CLASSIFIER_MODEL": {},
	}
})

// ModelEnvironmentNames returns the environment keys inspected by model_guard.
func ModelEnvironmentNames() []string {
	return slices.Sorted(maps.Keys(modelEnvNames()))
}

// modelEnvPattern — имена modelEnvNames альтернативой регулярного выражения
func modelEnvPattern() string {
	names := slices.Sorted(maps.Keys(modelEnvNames()))
	return strings.Join(names, "|")
}

// envCandidate — кандидат из присваивания value переменной name; не
// переменная модели или пустое значение — нет кандидата
func envCandidate(name, value string, dynamic bool) (modelCandidate, bool) {
	_, ok := modelEnvNames()[name]
	if !ok || value == "" {
		return modelCandidate{}, false
	}
	return modelCandidate{value: value, dynamic: dynamic}, true
}

// posixSpecialBuiltins — специальные встроенные POSIX и source (bash 5.3,
// Special Builtins): префикс перед ними в posix остаётся в оболочке. Голые
// export и readonly mvdan/sh отдаёт DeclClause, в кавычках (`"export" A`) —
// вызовом
var posixSpecialBuiltins = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		":": true, ".": true, "source": true, "break": true, "continue": true, "eval": true, "exec": true,
		"exit": true, "export": true, "readonly": true, "return": true, "set": true, "shift": true,
		"times": true, "trap": true, "unset": true,
	}
})

// specialBuiltinCall — вызов может быть специальной встроенной POSIX: имя
// литералом из posixSpecialBuiltins или вычисляемое (`c=:; A=x $c`: bash
// решает, встроенная ли это, после подстановки), если shellcmd не назвал
// его другой командой или клиентом модели ($(type -P codex)). Вызов с
// именем из переменной shellcmd отдаёт без смещения — он узнаётся по
// тексту слов (Raw); несколько таких с разными именами или без имени —
// может быть встроенной
func specialBuiltinCall(script string, n *syntax.CallExpr, calls []shellcmd.Call, logger core.Logger) bool {
	if name, ok := literalValue(n.Args[0]); ok {
		// `\readonly A`: literalValue оставляет обратную косую черту
		// буквы, имени встроенной она не меняет
		return posixSpecialBuiltins()[strings.ReplaceAll(name, `\`, "")]
	}
	if computedClient(script, n.Args[0], logger) != "" {
		return false
	}
	named := false
	for _, c := range matchingCalls(script, n, calls) {
		if c.Name == "" || strings.ContainsAny(c.Name, "$`") || posixSpecialBuiltins()[c.Name] {
			return true
		}
		named = true
	}
	return !named
}

// envModelCandidates — модели из присваиваний переменных modelEnvNames, что
// действуют на claude: префиксом вызова, за которым (и за обёртками вроде
// timeout) claude или оболочка, присваиванием env перед claude,
// export/declare и внутри скриптов оболочки (bash -c, ssh, here-doc,
// исполняемый оболочкой). Слово с именем переменной в промпте, в теле
// here-doc для файла или у другой команды — не присваивание для claude
// (ревью 12.11). shellcmd присваиваний не отдаёт (тикет akit
// shellcmd-assignments): их читает разбор mvdan/sh, а что исполнится за
// присваиванием — вызовы shellcmd calls того же скрипта. Вложенный скрипт —
// часть внешнего, рекурсия кончается
func envModelCandidates(script string, calls []shellcmd.Call, logger core.Logger) []modelCandidate {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		// shellcmd скрипт разобрал, mvdan/sh — нет: присваиваний по разбору
		// не видно, они ищутся в тексте
		logger.Warn("model_guard: mvdan/sh не разобрал скрипт, присваивания модели ищутся в тексте", "error", err)
		return envTextCandidates(script)
	}
	var found []modelCandidate
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.DeclClause:
			// export, declare и родня: присваивания уходят в окружение
			// следующих команд; префикс export и readonly (`A=x export B`,
			// DeclClause.Assigns с mvdan.cc/sh v3.15) в posix остаётся в
			// оболочке, префикс declare, typeset и local — нет
			if posixSpecialBuiltins()[n.Variant.Value] {
				found = append(found, assignedModels(script, n.Assigns)...)
			}
			found = append(found, assignedModels(script, n.Args)...)
		case *syntax.CallExpr:
			if len(n.Args) > 0 {
				callFound := callEnvModels(script, n, calls, logger)
				found = append(found, callFound...)
				// A=x :, A=x set -e, A=x exec 3>f — префикс специальной
				// встроенной в posix остаётся в оболочке и доходит до claude
				// за ней; `A=x exec claude` цепочка callEnvModels уже нашла.
				// Префикс вызова функции здесь не судится: тело функции
				// стоит на месте вызова (inlineShellFunctions)
				if specialBuiltinCall(script, n, calls, logger) && len(callFound) == 0 {
					found = append(found, assignedModels(script, n.Assigns)...)
				}
			} else {
				// A=x; export A — присваивание без команды уходит в окружение
				// после export
				found = append(found, assignedModels(script, n.Assigns)...)
			}
		}
		return true
	})
	// скрипт на stdin оболочки (here-doc, echo | bash) судит целиком
	// bashModelCandidatesAt (stdinScriptCandidates)
	// `script` не относится к оболочкам shellcmd и его командная строка
	// не попадает в callEnvModels; разбираем её здесь.
	for i := range calls {
		c := &calls[i]
		if c.Name == "script" {
			for _, command := range scriptCommandStrings(c.Args) {
				found = append(found, nestedEnvModels(command, logger)...)
			}
		}
	}
	return found
}

func shellCommandStrings(args []string) []string {
	commandMode := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if commandMode && i+1 < len(args) {
				return []string{args[i+1]}
			}
			return nil
		}
		if arg == "--command" {
			commandMode = true
			continue
		}
		if arg == "--rcfile" || arg == "--init-file" || arg == "--startup-file" {
			i++
			continue
		}
		if arg == "-" || arg == "+" {
			if commandMode && i+1 < len(args) {
				// bash -c -/+ word assigns -/+ to $0; word is the command.
				return []string{args[i+1]}
			}
			return nil
		}
		if !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") {
			if commandMode {
				return []string{arg}
			}
			return nil
		}
		if strings.HasPrefix(arg, "--") || len(arg) < 2 {
			continue
		}
		var consumed int
		commandMode, consumed = bashShortOptionState(arg[1:], commandMode)
		i += consumed
	}
	return nil
}

func bashShortOptionState(options string, commandMode bool) (bool, int) {
	consumed := 0
	for _, option := range options {
		switch option {
		case 'c':
			commandMode = true
		case 'o', 'O':
			// Bash consumes the following argv word for -o/-O even when
			// the option occurs in a short-option cluster.
			consumed++
		}
	}
	return commandMode, consumed
}

type scriptOption struct {
	name        string
	requiresArg bool
	optionalArg bool
}

// getopt_long accepts an unambiguous prefix of a long option. Keep the
// argument behavior alongside the option names so abbreviations are handled
// exactly like their full spelling.
var scriptLongOptions = sync.OnceValue(func() []scriptOption {
	return []scriptOption{
		{name: "append"},
		{name: "command", requiresArg: true},
		{name: "return"},
		{name: "flush"},
		{name: "quiet"},
		{name: "force"},
		{name: "log-in", requiresArg: true},
		{name: "log-out", requiresArg: true},
		{name: "log-io", requiresArg: true},
		{name: "log-timing", optionalArg: true},
		{name: "logging-format", requiresArg: true},
		{name: "echo", requiresArg: true},
		{name: "output-limit", requiresArg: true},
		{name: "shell", requiresArg: true},
		{name: "session-command"},
		{name: "help"},
		{name: "version"},
	}
})

func scriptCommandStrings(args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if arg == "-c" {
			return scriptCommandArgument(args, i+1)
		}
		if slices.Contains([]string{"-I", "-O", "-B", "-T", "-m", "-E", "-o", "--log-in", "--log-out", "--log-io", "--log-timing", "--logging-format", "--echo", "--output-limit"}, arg) {
			i++
			continue
		}
		if after, ok := strings.CutPrefix(arg, "--"); ok {
			command, consumeNext, isCommand := scriptLongCommand(args, i, after)
			if isCommand {
				return command
			}
			if consumeNext {
				i++
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		// Разбираем короткие опции как getopt: параметрная опция
		// поглощает остаток слова, а -c — отдельный флаг.
		command, consumeNext, found := scriptShortCommand(args, i, arg[1:])
		if found {
			return command
		}
		if consumeNext {
			i++
		}
	}
	return nil
}

func scriptCommandArgument(args []string, index int) []string {
	if index < len(args) {
		return []string{args[index]}
	}
	return nil
}

func scriptLongCommand(args []string, index int, option string) ([]string, bool, bool) {
	name, value, hasValue := strings.Cut(option, "=")
	var match *scriptOption
	matches := 0
	for i := range scriptLongOptions() {
		if strings.HasPrefix(scriptLongOptions()[i].name, name) {
			match = &scriptLongOptions()[i]
			matches++
		}
	}
	if matches != 1 {
		return nil, false, false
	}
	if match.name == "command" {
		if hasValue {
			return []string{value}, false, true
		}
		return scriptCommandArgument(args, index+1), false, true
	}
	consumeNext := (match.requiresArg || match.optionalArg) && !hasValue
	return nil, consumeNext, false
}

func scriptShortCommand(args []string, index int, cluster string) ([]string, bool, bool) {
	for pos := 0; pos < len(cluster); pos++ {
		option := cluster[pos]
		if option == 'c' {
			if pos+1 < len(cluster) {
				return []string{cluster[pos+1:]}, false, true
			}
			return scriptCommandArgument(args, index+1), false, true
		}
		if strings.ContainsRune("IOBTmEo", rune(option)) {
			return nil, pos+1 == len(cluster), false
		}
		if option == 't' {
			return nil, false, false
		}
	}
	return nil, false, false
}

// callEnvModels — модели из присваиваний простого вызова n: префикс и
// присваивания env, если за ними исполнится claude или оболочка, и
// присваивания в скриптах оболочек этого вызова. Что исполнится — вызовы
// shellcmd с тем же исходным текстом в границах n: сам вызов и снятые с него
// обёртки
func callEnvModels(script string, n *syntax.CallExpr, calls []shellcmd.Call, logger core.Logger) []modelCandidate {
	start, end := int(n.Args[0].Pos().Offset()), int(n.End().Offset())
	head := -1
	for i := range calls {
		if calls[i].Offset == start {
			head = i
			break
		}
	}
	if head < 0 {
		// имя программы — подстановка или переменная, которая называет
		// claude (`which claude`, $(type -P claude)): shellcmd отдаёт такой
		// вызов без смещения. Другой клиент ($(which codex)) — не claude
		if clientDialect(computedClient(script, n.Args[0], logger)) == "claude" {
			return assignedModels(script, n.Assigns)
		}
		return nil
	}
	chain := envCallChain(calls, head, start, end)
	var found []modelCandidate
	runs := false
	for i := range chain {
		c := &chain[i]
		if claudeClientCall(c, script, logger) || isShellName(c.Name) {
			runs = true
			break
		}
	}
	if runs {
		found = append(found, assignedModels(script, n.Assigns)...)
	}
	for i := range chain {
		c := &chain[i]
		switch {
		case runs && i+1 < len(chain):
			// env A=x claude, sudo A=x claude, timeout 5 sudo A=x claude:
			// слова снятых обёрток до следующей команды цепочки и её имя —
			// опции и присваивания (shellcmd отдаёт голову цепочки и снятую
			// команду, промежуточные обёртки — словами головы). За sudo --
			// присваивание shellcmd отдаёт вызовом с ним вместо имени
			// (sudo -- A=x claude, A=a/x — именем x): оно — имя следующей
			opts := c.Args[:max(0, len(c.Args)-len(chain[i+1].Args))]
			for _, a := range opts {
				found = append(found, assignedModelWord(a)...)
			}
		}
	}
	return found
}

// envCallChain — вызовы shellcmd простой команды [start, end) с головой
// calls[head]: сама команда и снятые с неё обёртки. Снятая за обёрткой
// команда с именем из подстановки или переменной (timeout 5 $(type -P
// claude)) идёт без смещения сразу за своей обёрткой
func envCallChain(calls []shellcmd.Call, head, start, end int) []shellcmd.Call {
	var chain []shellcmd.Call
	last := -1
	for i := range calls {
		c := &calls[i]
		inside := start <= c.Offset && c.Offset < end
		unwrapped := c.Offset < 0 && i == last+1
		if c.Raw == calls[head].Raw && (inside || unwrapped) {
			chain = append(chain, *c)
			last = i
		}
	}
	return chain
}

// commandAssigns — присваивания команды для cd через переменную; не
// разобраны — нет присваиваний, и cd $D остаётся неизвестным каталогом
func commandAssigns(command string, logger core.Logger) []shellcmd.Assign {
	assigns, err := shellcmd.Assigns(command)
	if err != nil {
		logger.Warn("model_guard: присваивания не разобраны, cd через переменную не прослежен", "error", err)
		// log-and-return-zero: safe — без присваиваний cd $D судится неизвестным каталогом, как до разбора переменных; ошибку видит лог
		return nil
	}
	return assigns
}

// nestedEnvModels — модели из присваиваний во вложенном скрипте
func nestedEnvModels(script string, logger core.Logger) []modelCandidate {
	calls, err := shellcmd.Calls(script)
	if calls == nil && err != nil {
		return nil
	}
	return envModelCandidates(script, calls, logger)
}

// isShellName — программа исполняет свои аргументы или вход как команды
// оболочки: оболочка по shellcmd или ssh
func isShellName(name string) bool {
	return shellcmd.IsShell(name) || name == "ssh"
}

// assignedModels — значения присваиваний modelEnvNames
func assignedModels(script string, assigns []*syntax.Assign) []modelCandidate {
	var found []modelCandidate
	for _, a := range assigns {
		if a.Name == nil || a.Value == nil {
			continue
		}
		value, literal := literalValue(a.Value)
		if !literal {
			value = script[a.Value.Pos().Offset():a.Value.End().Offset()]
		}
		if c, ok := envCandidate(a.Name.Value, value, !literal); ok {
			found = append(found, c)
		}
	}
	return found
}

// assignedModelWord — значение присваивания modelEnvNames в слове из
// аргументов shellcmd (env A=x)
func assignedModelWord(w string) []modelCandidate {
	name, value, ok := strings.Cut(w, "=")
	if !ok {
		return nil
	}
	if c, ok := envCandidate(name, value, strings.ContainsAny(value, "$`")); ok {
		return []modelCandidate{c}
	}
	return nil
}

// valueFlags — флаги Claude, которые model_guard анализирует как пару.
var valueFlags = sync.OnceValue(func() []string { return []string{"--settings", "--agents", "--agent", "--fallback-model", "--advisor"} })

// ClaudeModelArgFlags — флаги claude, которые model_guard читает вместе со
// значением в следующем слове: модель, настройки, агенты и каталоги агентов.
// Остальные слова командной строки claude модель не задают
func ClaudeModelArgFlags() []string {
	return append([]string{"--model", "--add-dir", "--plugin-dir"}, valueFlags()...)
}

func claudeArgIsLiteral(arg word) bool {
	if arg.shellLiteralKnown {
		return arg.shellLiteral
	}
	return arg.literal
}

// shellBraceWords — слова raw, которые bash раскрывает фигурными скобками:
// значение литерального слова, исходный текст слова с подстановкой (так их
// отдаёт shellcmd.Call.Args). Слово в кавычках с тем же текстом тоже
// попадёт сюда: отказ лишний, но не пропуск
func shellBraceWords(raw string) (map[string]bool, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(raw), "")
	if err != nil {
		return nil, fmt.Errorf("parse call for brace expansion: %w", err)
	}
	var all []*syntax.Word
	syntax.Walk(file, func(node syntax.Node) bool {
		if w, ok := node.(*syntax.Word); ok {
			all = append(all, w)
		}
		return true
	})
	// SplitBraces меняет слово: после обхода
	words := map[string]bool{}
	for _, w := range all {
		text, literal := literalValue(w)
		if !literal {
			text = raw[w.Pos().Offset():w.End().Offset()]
		}
		if syntax.SplitBraces(w) {
			words[text] = true
		}
		for _, part := range w.Parts {
			if lit, ok := part.(*syntax.Lit); ok && shellUnquotedGlob(lit.Value) {
				words[text] = true
			}
		}
	}
	return words, nil
}

func shellUnquotedGlob(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' {
			i++
			continue
		}
		if strings.ContainsRune("*?[", rune(text[i])) {
			return true
		}
	}
	return false
}

func shellWordSourceLiteral(source string) bool {
	var quote byte
	for i := 0; i < len(source); i++ {
		ch := source[i]
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			switch ch {
			case '"':
				quote = 0
			case '$', '`':
				return false
			case '\\':
				i++
			}
			continue
		}
		switch ch {
		case '\\':
			i++
		case '\'', '"':
			quote = ch
		case '$', '`', '*', '?', '[', '{', '}', '(':
			return false
		case '<', '>':
			if i+1 < len(source) && source[i+1] == '(' {
				return false
			}
		}
	}
	return quote == 0
}

// modelValueFlag — флаг клиента name, значение которого в следующем слове —
// модель
func modelValueFlag(name, flag string) bool {
	switch flag {
	case "--model":
		return true
	case "-m":
		return name == "codex" || name == "opencode"
	case "-model":
		return name == "worker"
	case "--fallback-model", "--advisor":
		return name == "claude"
	}
	return false
}

// candidatesFromArgs — модели из слов клиента. Слова claude — пары «опция
// значение» из scanClaudeArguments: --opt=value и кластеры там уже разобраны
func candidatesFromArgs(name string, args []word, files modelFiles) []modelCandidate {
	if name == "worker" && workerChecksModel(args) {
		return nil
	}
	var agentOverrides map[string]bool
	if name == "claude" {
		agentOverrides = agentOverrideNames(args, files.settings)
	}
	var found []modelCandidate
	for i := 0; i < len(args); i++ {
		candidates, consumed := candidatesForArgument(name, args, i, files, agentOverrides)
		found = append(found, candidates...)
		if consumed {
			i++
		}
	}
	return found
}

// workerChecksModel — сверит ли модель сам worker: run и ask сверяют её со
// списком и с допуском тикета, который назван в брифе, а хук брифа не видит.
// С --bench worker берёт модель вне списка без допуска, а worker pc запускает
// чужую команду: там модель судит хук
func workerChecksModel(args []word) bool {
	if len(args) == 0 || args[0].text != "run" && args[0].text != "ask" {
		return false
	}
	return !slices.ContainsFunc(args, func(arg word) bool {
		flag, _, _ := strings.Cut(arg.text, "=")
		return flag == "--bench" || flag == "-bench"
	})
}

func candidatesForArgument(name string, args []word, i int, files modelFiles, agentOverrides map[string]bool) ([]modelCandidate, bool) {
	a := args[i]
	if value, ok := inlineModelCandidate(name, a); ok {
		return []modelCandidate{value}, false
	}
	if i+1 >= len(args) {
		return nil, false
	}
	return flaggedModelCandidates(name, args, i, files, agentOverrides), flaggedModelFlagConsumes(name, a.text)
}

func inlineModelCandidate(name string, arg word) (modelCandidate, bool) {
	if name == "opencode" {
		if value, ok := strings.CutPrefix(arg.text, "-m="); ok {
			return modelCandidate{value: value, dynamic: !arg.literal}, true
		}
	}
	if name == "worker" {
		if value, ok := strings.CutPrefix(arg.text, "-model="); ok {
			return modelCandidate{value: value, dynamic: !arg.literal}, true
		}
	}
	if name == "codex" {
		if value, ok := strings.CutPrefix(arg.text, "-m="); ok {
			return modelCandidate{value: value, dynamic: !arg.literal}, true
		}
		if value, ok := strings.CutPrefix(arg.text, "--config="); ok {
			candidate, ok := codexConfigCandidate(word{text: value, literal: arg.literal})
			return candidate, ok
		}
	}
	if value, ok := strings.CutPrefix(arg.text, "--model="); ok {
		return modelCandidate{value: value, dynamic: !arg.literal}, true
	}
	return modelCandidate{}, false
}

func flaggedModelCandidates(name string, args []word, i int, files modelFiles, agentOverrides map[string]bool) []modelCandidate {
	a, next := args[i], args[i+1]
	if modelValueFlag(name, a.text) {
		return []modelCandidate{{value: next.text, dynamic: !next.literal}}
	}
	if name == "claude" && (a.text == "--settings" || a.text == "--agents") {
		return jsonModelCandidates(a.text, next, files.settings, files.agent)
	}
	if name == "claude" && a.text == "--agent" {
		found := agentOverrideModels(args, next.text, files.settings)
		definitions := agentFlagCandidates(next, files)
		if agentOverrides[next.text] {
			definitions = slices.DeleteFunc(definitions, func(candidate modelCandidate) bool { return candidate.unknownAgent })
		}
		return append(found, definitions...)
	}
	if name == "codex" && (a.text == "-c" || a.text == "--config") {
		if candidate, ok := codexConfigCandidate(next); ok {
			return []modelCandidate{candidate}
		}
	}
	return nil
}

func flaggedModelFlagConsumes(name, flag string) bool {
	return modelValueFlag(name, flag) || name == "claude" && slices.Contains([]string{"--settings", "--agents", "--agent"}, flag) || name == "codex" && (flag == "-c" || flag == "--config")
}

func agentOverrideNames(args []word, readSettings func(string, shellcmd.Tilde, string) [][]byte) map[string]bool {
	names := map[string]bool{}
	for i := 0; i+1 < len(args); i++ {
		if args[i].text != "--agents" {
			continue
		}
		arg := args[i+1]
		raws := [][]byte{[]byte(arg.text)}
		if !inlineAgentsJSON(arg.text) {
			if !arg.literal || !claudeArgIsLiteral(arg) || arg.tilde&(shellcmd.TildeOther|shellcmd.TildeModeUnknown) != 0 {
				continue
			}
			raws = readSettings(arg.text, arg.tilde, "")
		}
		for _, raw := range raws {
			if parsed, ok := parseAgentsJSON(raw); ok {
				for name := range parsed {
					names[name] = true
				}
			}
		}
	}
	return names
}

func agentOverrideModels(args []word, name string, readSettings func(string, shellcmd.Tilde, string) [][]byte) []modelCandidate {
	var found []modelCandidate
	for i := 0; i+1 < len(args); i++ {
		if args[i].text != "--agents" {
			continue
		}
		arg := args[i+1]
		raws := [][]byte{[]byte(arg.text)}
		if !inlineAgentsJSON(arg.text) {
			if readSettings == nil || !arg.literal || !claudeArgIsLiteral(arg) {
				continue
			}
			raws = readSettings(arg.text, arg.tilde, "")
		}
		for _, raw := range raws {
			if parsed, ok := parseAgentsJSON(raw); ok {
				found = append(found, flattenAgentModels(map[string]map[string]json.RawMessage{name: parsed[name]})...)
			}
		}
	}
	return found
}

// parseAgentsJSON разбирает определения агентов один раз для проверок моделей
// и запрещённых ключей. Ключи остаются точными, как в JSON.
func parseAgentsJSON(raw []byte) (map[string]map[string]json.RawMessage, bool) {
	var agents map[string]json.RawMessage
	if json.Unmarshal(raw, &agents) != nil || agents == nil {
		return nil, false
	}
	parsed := make(map[string]map[string]json.RawMessage, len(agents))
	for name, rawAgent := range agents {
		var fields map[string]json.RawMessage
		if json.Unmarshal(rawAgent, &fields) != nil || fields == nil {
			return nil, false
		}
		if rawModel, ok := fields["model"]; ok {
			var model string
			if json.Unmarshal(rawModel, &model) != nil {
				return nil, false
			}
		}
		parsed[name] = fields
	}
	return parsed, true
}

func flattenAgentModels(agents map[string]map[string]json.RawMessage) []modelCandidate {
	var found []modelCandidate
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		rawModel, ok := agents[name]["model"]
		if !ok {
			continue
		}
		var model string
		if json.Unmarshal(rawModel, &model) == nil && strings.TrimSpace(model) != "" && !strings.EqualFold(model, "inherit") {
			found = append(found, modelCandidate{value: model})
		}
	}
	return found
}

func inlineAgentsJSON(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || trimmed == "null"
}

// jsonModelKey — ключ модели в исходном тексте JSON, в том числе с
// экранированными кавычками внутри "…": "model": и \"ANTHROPIC_MODEL\":
var jsonModelKey = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\b(?:model|[A-Z_]+_MODEL)\\*"\s*:`) })

// writtenModel — модель в тексте команды, которая пишет файл настроек:
// "model":"x" и "ANTHROPIC_MODEL":"x"
var writtenModel = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`"(model|` + modelEnvPattern() + `)"\s*:\s*"([^"]*)"`)
})

// writtenOverrides finds model IDs embedded in settings JSON in shell text.
var writtenOverrides = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`"modelOverrides"\s*:\s*\{([^}]*)\}`) })
var writtenOverrideValue = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`"[^"]+"\s*:\s*"([^"]*)"`) })

func writtenOverrideCandidates(raw []byte) []modelCandidate {
	var found []modelCandidate
	for _, object := range writtenOverrides().FindAllSubmatch(raw, -1) {
		for _, value := range writtenOverrideValue().FindAllSubmatch(object[1], -1) {
			if strings.TrimSpace(string(value[1])) != "" {
				found = append(found, modelCandidate{value: string(value[1])})
			}
		}
	}
	return found
}

// jsonObjects extracts brace-delimited objects from shell text while respecting
// quoted strings and escapes. The settings parser decides which objects matter.
func jsonObjects(text string) [][]byte {
	var objects [][]byte
	start, depth := -1, 0
	quoted, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c == '{' {
			if depth == 0 {
				start = i
			}
			depth++
		} else if c == '}' && depth > 0 {
			depth--
			if depth == 0 {
				objects = append(objects, []byte(text[start:i+1]))
			}
		}
	}
	return objects
}

// jsonModelCandidates — модели в JSON флага claude: --settings (строка JSON
// или файл: model и env.ANTHROPIC_MODEL…) и --agents (model каждого агента).
// Файла --settings ещё нет — модели в тексте команды, которая его пишет.
// Некорректный --agents возвращает unknownAgents, чтобы ошибка разбора не
// позволяла пропустить модель агента.
func jsonModelCandidates(flag string, arg word, readSettings func(string, shellcmd.Tilde, string) [][]byte, agent func(string) []modelCandidate) []modelCandidate {
	if flag == "--agents" {
		inlineJSON := inlineAgentsJSON(arg.text)
		if !arg.literal || (!inlineJSON && !claudeArgIsLiteral(arg)) {
			return []modelCandidate{{value: arg.text, unknownAgents: true, agentsInline: inlineJSON}}
		}
		raws := [][]byte{[]byte(arg.text)}
		if !inlineJSON {
			if arg.tilde&(shellcmd.TildeOther|shellcmd.TildeModeUnknown) != 0 {
				return []modelCandidate{{value: arg.text, unknownAgents: true}}
			}
			raws = readSettings(arg.text, arg.tilde, "")
			if len(raws) == 0 {
				return []modelCandidate{{value: arg.text, unknownAgents: true}}
			}
		}
		var found []modelCandidate
		for _, raw := range raws {
			models, ok := parseAgentsJSON(raw)
			if !ok {
				return []modelCandidate{{value: arg.text, unknownAgents: true, agentsInline: inlineJSON}}
			}
			found = append(found, flattenAgentModels(models)...)
		}
		return found
	}
	if !arg.literal {
		// Путь файла из переменной не прочесть, а JSON с подстановкой — модель
		// переменной, если в нём есть поле модели
		if jsonModelKey().MatchString(arg.text) {
			return []modelCandidate{{value: arg.text, dynamic: true}}
		}
		return nil
	}
	raws := [][]byte{[]byte(arg.text)}
	if !strings.HasPrefix(strings.TrimSpace(arg.text), "{") {
		if flag != "--settings" {
			return nil
		}
		if arg.tilde&(shellcmd.TildeOther|shellcmd.TildeModeUnknown) != 0 {
			return []modelCandidate{{value: arg.text, dynamic: true}}
		}
		raws = readSettings(arg.text, arg.tilde, "")
		if len(raws) == 0 {
			return []modelCandidate{{value: arg.text, unknownSettings: true}}
		}
	}
	var found []modelCandidate
	source := "строке " + flag
	if !strings.HasPrefix(strings.TrimSpace(arg.text), "{") {
		source = arg.text
	}
	for _, raw := range raws {
		found = append(found, withSettingsSource(settingsCandidates(raw, agent), source)...)
	}
	return found
}

// withSettingsSource называет источник неразобранного modelOverrides в тексте отказа
func withSettingsSource(found []modelCandidate, source string) []modelCandidate {
	for i := range found {
		if found[i].badOverrides {
			found[i].value = source
		}
	}
	return found
}

func settingsCandidates(raw []byte, agent func(string) []modelCandidate) []modelCandidate {
	found := (jsonModels{}).settings(raw)
	if agent != nil {
		var fields map[string]json.RawMessage
		var name string
		if json.Unmarshal(raw, &fields) == nil && json.Unmarshal(fields["agent"], &name) == nil && name != "" {
			found = append(found, agent(name)...)
		}
	}
	return found
}

// jsonModels — модели из JSON флага claude
type jsonModels []modelCandidate

func (found *jsonModels) add(model string) {
	// inherit — модель агента из основного вызова, она проверена отдельно
	if strings.TrimSpace(model) != "" && model != "inherit" {
		*found = append(*found, modelCandidate{value: model})
	}
}

// addField — поле настроек: model или переменная модели из env
func (found *jsonModels) addField(field, value string) {
	if field == "model" {
		found.add(value)
	} else if c, ok := envCandidate(field, value, false); ok {
		*found = append(*found, c)
	}
}

// settings — модели настроек --settings: model и переменные модели в env
func (found jsonModels) settings(raw []byte) []modelCandidate {
	// Поля разбираются по одному: поле не того типа рядом не прячет модель
	var settings map[string]json.RawMessage
	if json.Unmarshal(raw, &settings) != nil {
		if !json.Valid(raw) {
			// Текст команды вместо файла, которого ещё нет
			for _, m := range writtenModel().FindAllSubmatch(raw, -1) {
				found.addField(string(m[1]), string(m[2]))
			}
			found = append(found, writtenOverrideCandidates(raw)...)
		}
		return found
	}
	var model string
	if json.Unmarshal(settings["model"], &model) == nil {
		found.add(model)
	}
	var overrides map[string]json.RawMessage
	rawOverrides := settings["modelOverrides"]
	if len(rawOverrides) != 0 && strings.TrimSpace(string(rawOverrides)) != "null" {
		//nolint:silent-error-handling // Некорректный modelOverrides отмечается кандидатом badOverrides — отказ с именем источника.
		if err := json.Unmarshal(rawOverrides, &overrides); err != nil {
			found = append(found, modelCandidate{badOverrides: true})
		}
	}
	if overrides != nil {
		for _, key := range slices.Sorted(maps.Keys(overrides)) {
			rawModel := overrides[key]
			if strings.TrimSpace(string(rawModel)) == "null" {
				continue
			}
			var model string
			if json.Unmarshal(rawModel, &model) == nil {
				found.add(model)
			} else {
				found = append(found, modelCandidate{badOverrides: true})
			}
		}
	}
	var agent struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(settings["agent"], &agent) == nil {
		found.add(agent.Model)
	}
	var env map[string]json.RawMessage
	if json.Unmarshal(settings["env"], &env) == nil {
		// Порядок постоянный: он виден в отказе и в логе решений
		for _, name := range slices.Sorted(maps.Keys(env)) {
			var value string
			if json.Unmarshal(env[name], &value) == nil {
				found.addField(name, value)
			}
		}
	}
	return found
}

func codexConfigCandidate(config word) (modelCandidate, bool) {
	if !strings.HasPrefix(config.text, "model=") {
		return modelCandidate{}, false
	}
	value, ok := strings.CutPrefix(config.text, "model=")
	if !ok {
		return modelCandidate{}, false
	}
	return modelCandidate{value: value, dynamic: !config.literal}, true
}

func (t *ModelGuardTool) approvedPath(ctx context.Context) string {
	if request, ok := hookctx.Request(ctx); ok {
		path, err := request.ApprovedModelsPath()
		if err != nil {
			t.Logger().Warn("не удалось определить домашний каталог для списка моделей", "error", err)
			return request.Abs(defaultApprovedModelsPath)
		}
		return path
	}
	return ""
}

func readApprovedModels(path string) ([]models.Model, string) {
	list, err := models.ReadApproved(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Sprintf("список одобренных моделей %s не найден", path)
	case errors.Is(err, models.ErrEmpty):
		return nil, fmt.Sprintf("список одобренных моделей %s пуст", path)
	case err != nil:
		return nil, fmt.Sprintf("список одобренных моделей не читается: %v", err)
	}
	for _, m := range list {
		if normalizeModel(m.ID) == "" {
			return nil, fmt.Sprintf("список одобренных моделей %s, строка %d: id без имени модели", path, m.Line)
		}
	}
	return list, ""
}

func isApproved(candidate string, approved []models.Model) bool {
	for _, m := range approved {
		if strings.EqualFold(normalizeModel(candidate), m.Name) || matchesModelID(candidate, m.ID) {
			return true
		}
	}
	return false
}

// matchesModelID сравнивает кандидата с id из списка. id без «/» не называет
// маршрут: префикс провайдера у кандидата не важен. id с «/» называет его:
// кандидат с префиксом должен совпасть целиком, тот же конец под другим
// префиксом - другой маршрут; голое имя сравнивается с концом id
func matchesModelID(candidate, id string) bool {
	if strings.Contains(candidate, "/") && strings.Contains(id, "/") {
		return strings.EqualFold(withoutModelVariant(candidate), withoutModelVariant(id))
	}
	return strings.EqualFold(normalizeModel(candidate), normalizeModel(id))
}

func normalizeModel(model string) string {
	return withoutModelVariant(models.Normalize(model))
}

func withoutModelVariant(model string) string {
	if i := strings.Index(model, "["); i >= 0 && strings.HasSuffix(model, "]") {
		return model[:i]
	}
	return model
}

func (t *ModelGuardTool) reject(reason string, approved []models.Model, hints ...string) *core.ValidationResult {
	var list []string
	for _, m := range approved {
		list = append(list, fmt.Sprintf("%s (%s)", m.Name, m.ID))
	}
	message := reason
	if len(list) > 0 {
		message += "; одобрены: " + strings.Join(list, ", ")
	}
	v := core.NewViolation("model_guard", message, "", core.LevelCritical, 0, 0)
	return core.NewValidationResult(false, []core.Violation{v}, append([]string{modelGuardHint}, hints...))
}
