package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// gitGuardHint — что делать суб-агенту вместо запрещённой команды
const gitGuardHint = "суб-агенту такие git-команды запрещены: они стирают незакоммиченную работу или меняют запушенное, а суб-агент работает в общем дереве мастера. " +
	"Нужна такая — напиши об этом в итоге мастеру; для своей работы — свой worktree (graft worktree add), там можно"

// GitGuardTool отказывает суб-агентам Claude (не основной сессии) в
// git-командах, которые стирают незакоммиченную работу или меняют
// запушенное: reset --hard, restore, checkout пути, clean, stash,
// force-push, удаление ветки. Основная сессия делает их по «да»
// пользователя (пользователь 12.11: «пускай то, что требует моего разрешения
// делает только мастер», выбор 4а — запрет кодом всем суб-агентам).
// В своём linked worktree суб-агенту можно всё, что меняет только это
// дерево; общее для всех worktree репо (ветки, ссылки, remote) — нельзя,
// кроме push --force-with-lease своей ветки (git.md: после graft worktree
// sync). Во временном каталоге — всё: там клоны и пробы
type GitGuardTool struct {
	*BaseTool
	// tempRoots — временные каталоги: репо в них — клон или проба
	// суб-агента; тесты подставляют свои
	tempRoots []string
}

// NewGitGuardToolForRequest uses the hook's temporary directories.
func NewGitGuardToolForRequest(config core.ToolConfig, logger core.Logger, request hookctx.Context) (*GitGuardTool, error) {
	// Корни сравниваются с каталогом git-вызова: RootPath, не Path
	tmp := request.RootPath(hookctx.EnvTmpDir)
	if tmp == "" {
		tmp = "/tmp"
	}
	roots := []string{tmp, "/tmp"}
	if dir := request.RootPath(hookctx.EnvClaudeCodeTmpDir); dir != "" {
		roots = append(roots, dir)
	}
	return &GitGuardTool{BaseTool: NewBaseTool("git_guard", config.Enabled, core.ShellTools, logger), tempRoots: roots}, nil
}

// ValidateTool проверяет git-вызовы команды суб-агента
func (t *GitGuardTool) ValidateTool(ctx context.Context, input *core.ToolInput) (*core.ValidationResult, error) {
	if _, ok := hookctx.Request(ctx); !ok {
		return nil, fmt.Errorf("hook request is missing")
	}
	if !t.IsEnabled() || input == nil || input.AgentID == "" || !strings.Contains(input.Command, "git") {
		return &core.ValidationResult{IsValid: true}, nil
	}
	calls, err := shellcmd.Calls(input.Command)
	if calls == nil {
		if err != nil {
			// Отказ разбора — пропуск: bash выполняет строки до строки с ошибкой, но
			// разрушающих git в таких командах не встречалось (тикет
			// shellcmd-parse-error-pass); случаи видны в логе
			t.Logger().Warn("git_guard: shellcmd не разобрал команду", "error", err)
		}
		return &core.ValidationResult{IsValid: true}, nil
	}
	home, homeErr := hookctx.UserHomeDir(ctx)
	//nolint:fallback-return // home нужен только для ~: без него путь с ~ неизвестен, а неизвестный каталог — чужое дерево, то есть отказ (безопасная сторона)
	if homeErr != nil {
		t.Logger().Warn("git_guard: домашний каталог неизвестен", "error", homeErr)
	}
	gitCallsByIndex, callContext := gitCalls(input, calls, home)
	var reasons []string
	for i := range calls {
		c := &calls[i]
		if c.Name != "git" && !unresolvedName(c.Name) {
			continue
		}
		g := gitCallsByIndex[i]
		why, shared := g.destructive()
		if why == "" || t.ownTree(g, shared, callContext) {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("git %s — %s", g.sub, why))
	}
	if len(reasons) == 0 {
		return &core.ValidationResult{IsValid: true}, nil
	}
	v := core.NewViolation("git_guard", strings.Join(reasons, "; "), "", core.LevelCritical, 0, 0)
	return core.NewValidationResult(false, []core.Violation{v}, []string{gitGuardHint}), nil
}

// gitConfigEnv — присваивание переменной, добавляющей git настройки
// (GIT_CONFIG_NOSYSTEM и GIT_CONFIG_GLOBAL только изолируют от файлов)
var gitConfigEnv = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`GIT_CONFIG_(COUNT|KEY_\d+|PARAMETERS)=`) })

// gitCalls разбирает git-вызовы команды (gits[i] — вызов calls[i]) и
// собирает её контекст
func gitCalls(input *core.ToolInput, calls []shellcmd.Call, home string) ([]gitCall, commandContext) {
	// GIT_DIR и GIT_WORK_TREE переносят git в другое репо: каталог неизвестен
	envRepo := strings.Contains(input.Command, "GIT_DIR") || strings.Contains(input.Command, "GIT_WORK_TREE")
	envConfig := gitConfigEnv().MatchString(input.Command)
	ctx := commandContext{
		master:   sessionProject(input.TranscriptPath),
		agentID:  input.AgentID,
		agentLog: core.AgentTranscript(input.TranscriptPath, input.AgentID),
	}
	gits := make([]gitCall, len(calls))
	plan := planCommand(input.Command, input.CWD, home, calls)
	for i := range calls {
		c := &calls[i]
		switch c.Name {
		case "ln":
			ctx.links = true
		case "git":
			g := parseGit(c.Args, plan.cwds[i], home, c.ArgTilde, func(p string) string { return plan.path(p, i, 0) })
			g.config = g.config || envConfig
			if envRepo {
				g.dir = ""
			}
			ctx.branchMoved = ctx.branchMoved || g.sub == "switch" || g.sub == "checkout"
			gits[i] = g
		default:
			if !unresolvedName(c.Name) {
				continue
			}
			// Имя из переменной или подстановки Bash может раскрыть в git, в том
			// числе с -C или --git-dir в значении (G="git --git-dir=…"; $G reset
			// --hard): аргументы разбираются как у git, каталог неизвестен
			g := parseGit(c.Args, "", home, c.ArgTilde, func(p string) string { return plan.path(p, i, 0) })
			g.dir = ""
			gits[i] = g
		}
	}
	return gits, ctx
}

// unresolvedName — имя программы не известно до запуска: в нём переменная
// или подстановка (имя с `$(` или обратной кавычкой akit отдаёт пустым)
func unresolvedName(name string) bool {
	return name == "" || strings.Contains(name, "$")
}

// commandContext — что в команде влияет на опознание своего дерева
type commandContext struct {
	master      string // каталог проекта основной сессии (sessionProject)
	links       bool   // команда создаёт ссылки (ln): несуществующий пока каталог может оказаться ссылкой
	branchMoved bool   // команда переключает ветку: HEAD worktree на момент push не тот, что сейчас
	agentID     string // суб-агент: его worktree изоляции — .claude/worktrees/agent-<id>
	agentLog    string // транскрипт суб-агента: первая запись — время его старта
}

// ownTree — опасная подкоманда g работает в дереве суб-агента: каталог во
// временном или в linked worktree, где не работает основная сессия.
// shared — подкоманда меняет общее для всех worktree (ветки, ссылки,
// remote): в worktree можно только push --force-with-lease его ветки.
// Каталог неизвестен — не своё
func (t *GitGuardTool) ownTree(g gitCall, shared bool, ctx commandContext) bool {
	if g.dir == "" {
		return false
	}
	dir := g.dir
	real, err := filepath.EvalSymlinks(dir)
	switch {
	case err == nil:
		dir = real
	case ctx.links:
		// Каталога ещё нет, а команда делает ссылки: куда он ведёт — не узнать
		return false
	}
	if inTemp(dir, t.tempRoots) {
		return true
	}
	wt, err := linkedWorktree(dir)
	if err != nil {
		// Worktree не прочитать — не опознать своё: отказ (безопасная сторона)
		t.Logger().Warn("git_guard: worktree не прочитан", "dir", dir, "error", err)
		return false
	}
	switch {
	case wt.root == "" || masterIn(wt.root, ctx.master) || !t.agentWorktree(wt.root, ctx):
		return false
	case !shared:
		return true
	}
	return g.sub == "push" && !ctx.branchMoved && leasePush(g.args, wt.branch)
}

// agentWorktree — linked worktree суб-агента, а не другой сессии: его
// worktree изоляции (Agent isolation: .claude/worktrees/agent-<id>) или
// созданный после его старта (.git-файл корня не старше первой записи
// транскрипта суб-агента). Время не узнать — не его
func (t *GitGuardTool) agentWorktree(root string, ctx commandContext) bool {
	if filepath.Base(root) == "agent-"+ctx.agentID && filepath.Base(filepath.Dir(root)) == "worktrees" {
		return true
	}
	info, err := os.Lstat(filepath.Join(root, ".git"))
	if err != nil {
		t.Logger().Warn("git_guard: .git worktree не прочитан", "root", root, "error", err)
		return false
	}
	start, err := agentStart(ctx.agentLog)
	if err != nil {
		t.Logger().Warn("git_guard: время старта суб-агента неизвестно", "error", err)
		return false
	}
	return !info.ModTime().Before(start)
}

// agentStartLine — предел первой записи транскрипта суб-агента (бриф);
// 12.11 у 2000 транскриптов самая длинная — 11.8 КБ
const agentStartLine = 256 << 10

// agentStart — время старта суб-агента: timestamp первой записи его транскрипта
func agentStart(transcript string) (time.Time, error) {
	if transcript == "" {
		return time.Time{}, errors.New("транскрипта суб-агента нет во входе хука")
	}
	f, err := os.Open(transcript)
	if err != nil {
		return time.Time{}, fmt.Errorf("транскрипт суб-агента: %w", err)
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReaderSize(f, agentStartLine).ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return time.Time{}, fmt.Errorf("первая запись %s: %w", transcript, err)
	}
	var record struct {
		Timestamp time.Time `json:"timestamp"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		return time.Time{}, fmt.Errorf("первая запись %s: %w", transcript, err)
	}
	if record.Timestamp.IsZero() {
		return time.Time{}, fmt.Errorf("в первой записи %s нет timestamp", transcript)
	}
	return record.Timestamp, nil
}

// gitCall — вызов git: каталог репо, подкоманда и её аргументы
type gitCall struct {
	dir  string // каталог, где работает git; "" — не раскрыть до запуска
	sub  string
	args []string
	// config — настройка из команды (-c, --config-env, GIT_CONFIG_*) может
	// сделать подкоманду алиасом или push принудительным
	config bool
}

// riskyConfig — настройка git, меняющая смысл подкоманды: алиас, refspec
// или зеркало remote
func riskyConfig(setting string) bool {
	key, _, _ := strings.Cut(strings.ToLower(setting), "=")
	return strings.HasPrefix(key, "alias.") ||
		strings.HasPrefix(key, "remote.") && (strings.HasSuffix(key, ".push") || strings.HasSuffix(key, ".mirror"))
}

// parseGit снимает глобальные опции git: -C меняет каталог, --git-dir и
// --work-tree делают его неизвестным (своё дерево не опознать). expand
// подставляет в слово переменные, присвоенные в команде раньше вызова
func parseGit(args []string, cwd, home string, tilde func(int) shellcmd.Tilde, expand func(string) string) gitCall {
	g := gitCall{dir: cwd}
	index := shellcmd.GitSubcommand(args)
	for i := 0; i < index; i++ {
		a := args[i]
		switch {
		case a == "-C" && i+1 < len(args):
			i++
			path := tildePath(args[i], tilde(i), home)
			g.dir = absPath(expand(path), g.dir)
		case a == "--git-dir" || a == "--work-tree":
			i++
			g.dir = ""
		case strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree="):
			g.dir = ""
		case (a == "-c" || a == "--config-env") && i+1 < len(args):
			i++
			g.config = g.config || riskyConfig(args[i])
		case a == "--namespace" || a == "--attr-source" || a == "--shallow-file":
			i++ // значение, даже похожее на опцию
		case strings.HasPrefix(a, "--config-env="):
			g.config = g.config || riskyConfig(strings.TrimPrefix(a, "--config-env="))
		}
	}
	if index < len(args) {
		g.sub, g.args = args[index], args[index+1:]
	}
	return g
}

// destructive — чем подкоманда опасна для чужой работы ("" — безопасна) и
// меняет ли она общее для всех worktree репо (ветки, ссылки, remote)
func (g gitCall) destructive() (why string, shared bool) {
	if g.config {
		return "настройку из команды (алиас, push remote, GIT_CONFIG_*) не проверить", true
	}
	if check, ok := gitDangers()[g.sub]; ok {
		return check(g)
	}
	return "", false
}

// gitDangers — проверки опасных подкоманд. Пропускается (решение 12.11):
// git stash list/show, restore --staged без --worktree (только снимает из
// индекса), checkout -b/--orphan (новая ветка), checkout и switch на ветку
// (переключение не стирает правки: git отказывает при конфликте), clean -n,
// reset без --hard/--merge/--keep (дерево не трогает), обычный push.
// worktree remove --force и branch -D не проверяются: сухой прогон 12.11 —
// 107 таких команд суб-агентов, все уборка их же временных worktree и
// веток проверки
var gitDangers = sync.OnceValue(func() map[string]func(gitCall) (string, bool) {
	return map[string]func(gitCall) (string, bool){
		"reset": func(g gitCall) (string, bool) {
			return when(hasLong(g.args, "--hard", "--merge", "--keep"), "стирает правки дерева"), false
		},
		"restore": func(g gitCall) (string, bool) {
			staged := hasLong(g.args, "--staged") || hasShort(g.args, 'S', "s")
			worktree := hasLong(g.args, "--worktree") || hasShort(g.args, 'W', "s")
			return when(!staged || worktree, "стирает правки файлов"), false
		},
		"checkout": func(g gitCall) (string, bool) { return g.checkout(), hasShort(g.args, 'B', "b") },
		"switch": func(g gitCall) (string, bool) {
			if hasLong(g.args, "--force", "--discard-changes") || hasShort(g.args, 'f', "cC") {
				return "стирает правки дерева", false
			}
			return when(hasLong(g.args, "--force-create") || hasShort(g.args, 'C', "c"), "переставляет существующую ветку"), true
		},
		"clean": func(g gitCall) (string, bool) {
			args := dropValues(g.args, "-e", "--exclude")
			return when(!hasLong(args, "--dry-run") && !hasShort(args, 'n', "e"), "удаляет неотслеживаемые файлы"), false
		},
		"stash": func(g gitCall) (string, bool) {
			ops := gitOperands(g.args)
			return when(len(ops) == 0 || (ops[0] != "list" && ops[0] != "show"), "убирает правки из дерева или стирает отложенные"), false
		},
		"rm": func(g gitCall) (string, bool) {
			// --cached трогает только индекс
			why, _ := forced("стирает правки файлов")(g)
			return when(!hasLong(g.args, "--cached"), why), false
		},
		"checkout-index": forced("стирает правки файлов"),
		"read-tree": func(g gitCall) (string, bool) {
			return when(hasLong(g.args, "--reset") && hasShort(g.args, 'u', ""), "стирает правки дерева"), false
		},
		"reflog": func(g gitCall) (string, bool) {
			ops := gitOperands(g.args)
			return when(len(ops) > 0 && (ops[0] == "expire" || ops[0] == "delete"), "стирает историю ссылок"), true
		},
		"push": func(g gitCall) (string, bool) { return pushDanger(g.args), true },
	}
})

// when — why, если условие верно, иначе ""
func when(cond bool, why string) string {
	if cond {
		return why
	}
	return ""
}

// dropValues — слова без значений опций, данных отдельным словом
// (-e -n: «-n» — шаблон исключения, не ключ)
func dropValues(args []string, opts ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		out = append(out, args[i])
		if args[i] == "--" {
			out = append(out, args[i+1:]...)
			break
		}
		if slices.Contains(opts, args[i]) {
			i++
		}
	}
	return out
}

// forced — подкоманда опасна только с --force/-f
func forced(why string) func(gitCall) (string, bool) {
	return func(g gitCall) (string, bool) {
		return when(hasLong(g.args, "--force") || hasShort(g.args, 'f', ""), why), false
	}
}

// checkout — опасная форма git checkout: путь (после -- или существующий
// файл, шаблон, pathspec), принудительный, по частям, -B
func (g gitCall) checkout() string {
	switch {
	case hasLong(g.args, "--force") || hasShort(g.args, 'f', "bB"):
		return "стирает правки дерева"
	case hasLong(g.args, "--patch") || hasShort(g.args, 'p', "bB"):
		return "стирает правки файла по частям"
	case hasShort(g.args, 'B', "b"):
		return "переставляет существующую ветку"
	case slices.Contains(g.args, "--") || hasLong(g.args, "--pathspec-from-file"):
		return "checkout -- путь стирает правки файла"
	case hasLong(g.args, "--orphan") || hasShort(g.args, 'b', "B"):
		return ""
	}
	ops := gitOperands(g.args)
	switch {
	case len(ops) > 1:
		return "checkout <коммит> <путь> стирает правки файла"
	case len(ops) == 1 && (ops[0] == "." || g.isPath(ops[0])):
		return "checkout пути стирает правки файла; ветку переключай git switch"
	}
	return ""
}

// isPath — слово называет файл или каталог дерева. Шаблон и pathspec
// («*», «?», «[», «:») именем ветки быть не могут (git check-ref-format).
// Каталог неизвестен — похожее на путь слово (с «/») считается путём
func (g gitCall) isPath(op string) bool {
	if strings.ContainsAny(op, "*?[:") {
		return true
	}
	if g.dir == "" {
		return strings.Contains(op, "/")
	}
	_, err := os.Lstat(filepath.Join(g.dir, op))
	return err == nil
}

// pushDanger — push, меняющий запушенное: принудительный, зеркальный,
// удаление ветки на remote
func pushDanger(args []string) string {
	switch {
	case hasLong(args, "--force", "--mirror", "--force-if-includes", "--force-with-lease") || hasShort(args, 'f', "o"):
		return "принудительный push меняет запушенное"
	case hasLong(args, "--delete", "--prune") || hasShort(args, 'd', "o"):
		return "удаляет ветку на remote"
	}
	for _, op := range pushOperands(args) {
		switch {
		case strings.HasPrefix(op, "+"):
			return "принудительный push меняет запушенное"
		case strings.HasPrefix(op, ":"):
			return "удаляет ветку на remote"
		}
	}
	return ""
}

// leasePush — push --force-with-lease только ветки branch своего worktree
// (refspec без приёмника или с приёмником branch), без других опасных форм
func leasePush(args []string, branch string) bool {
	rest := slices.DeleteFunc(slices.Clone(args), func(a string) bool {
		name, _, _ := strings.Cut(a, "=")
		// «--force-» и короче — сокращение и для --force: не lease
		return len(name) > len("--force-") && (strings.HasPrefix("--force-with-lease", name) || strings.HasPrefix("--force-if-includes", name))
	})
	if branch == "" || pushDanger(rest) != "" || hasLong(rest, "--all", "--branches", "--tags") {
		return false
	}
	ops := pushOperands(rest)
	if len(ops) == 0 {
		return true
	}
	for _, refspec := range ops[1:] {
		src, dst, mapped := strings.Cut(refspec, ":")
		if !mapped {
			dst = src
		}
		dst = strings.TrimPrefix(dst, "refs/heads/")
		if dst != branch && !(dst == "HEAD" && !mapped) {
			return false
		}
	}
	return true
}

// pushOperands — remote и refspec push: слова не опции, и после «--» тоже
// (refspec с «-» не начинается)
func pushOperands(args []string) []string {
	return slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "-") })
}

// hasLong — длинная опция из названных до «--», в том числе сокращённая:
// git принимает однозначное начало имени (--har, --forc). Неоднозначное git
// отвергает сам, так что начало любого из названных — уже опасно
func hasLong(args []string, names ...string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, _, _ := strings.Cut(a, "=")
		if len(name) < 3 || !strings.HasPrefix(name, "--") {
			continue
		}
		if slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, name) }) {
			return true
		}
	}
	return false
}

// hasShort — короткий ключ в связке (-fd, -nx) до «--»; values — ключи со
// значением: после такого ключа остаток слова — значение (-bfix, -enode)
func hasShort(args []string, flag rune, values string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if len(a) < 2 || a[0] != '-' || a[1] == '-' {
			continue
		}
		for _, c := range a[1:] {
			if c == flag {
				return true
			}
			if strings.ContainsRune(values, c) {
				break
			}
		}
	}
	return false
}

// gitOperands — слова подкоманды, не опции, до «--»
func gitOperands(args []string) []string {
	var out []string
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			out = append(out, a)
		}
	}
	return out
}

// inTemp — каталог во временном: репо там — клон или проба суб-агента
func inTemp(dir string, temp []string) bool {
	for _, root := range temp {
		if rel, err := filepath.Rel(filepath.Clean(root), dir); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

// worktree — linked worktree: корень и ветка в нём ("" — HEAD отделён)
type worktree struct {
	root, branch string
}

// linkedWorktree — своё дерево, в котором лежит каталог: linked worktree или
// подмодуль внутри него. Обычный репозиторий и его подмодуль (он часть дерева
// мастера) — пустой. Каталога может ещё не быть: ищем от ближайшего
// существующего, gitroot.Read другого не примет
func linkedWorktree(dir string) (worktree, error) {
	for filepath.Dir(dir) != dir {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			break
		}
		dir = filepath.Dir(dir)
	}
	repo, err := gitroot.Read(dir)
	if errors.Is(err, gitroot.ErrNotRepository) {
		return worktree{}, nil
	}
	if err != nil {
		return worktree{}, fmt.Errorf("чтение worktree: %w", err)
	}
	info, err := os.Lstat(filepath.Join(repo.Root, ".git"))
	if err != nil {
		return worktree{}, fmt.Errorf("чтение worktree: %w", err)
	}
	if !info.Mode().IsRegular() || (repo.GitDir == repo.CommonDir && !inWorktreeModule(repo.GitDir)) {
		return worktree{}, nil
	}
	return readWorktree(repo)
}

// readWorktree читает ветку из HEAD worktree (HEAD отделён — ветки нет: push с
// lease не пройдёт)
func readWorktree(repo gitroot.Repository) (worktree, error) {
	head, err := os.ReadFile(filepath.Join(repo.GitDir, "HEAD"))
	if err != nil {
		return worktree{}, fmt.Errorf("чтение worktree %s: %w", repo.Root, err)
	}
	wt := worktree{root: repo.Root}
	if branch, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/"); ok {
		wt.branch = branch
	}
	return wt, nil
}

// inWorktreeModule — каталог git подмодуля внутри linked worktree:
// <каталог git worktree>/modules/<подмодуль>. Каталог git worktree узнаётся по
// файлу commondir: имена worktrees и modules бывают и у обычных папок на пути.
// Выше .git — уже другой репозиторий
func inWorktreeModule(gitDir string) bool {
	for dir := gitDir; filepath.Base(dir) != ".git" && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if filepath.Base(dir) != "modules" {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "commondir")); err == nil {
			return true
		}
	}
	return false
}

// sessionProject — каталог проекта основной сессии в ~/.claude/projects:
// её стартовый каталог, где не буквы и не цифры заменены на «-». Для
// суб-агента transcript_path — транскрипт основной сессии
func sessionProject(transcript string) string {
	if transcript == "" {
		return ""
	}
	return filepath.Base(filepath.Dir(transcript))
}

// masterIn — основная сессия начата в дереве root (или в нём самом): это
// дерево мастера. Кодирование с потерями: совпадение с соседом (x и x-y) —
// в сторону отказа
func masterIn(root, master string) bool {
	if master == "" {
		return false
	}
	enc := session.ProjectFolder(root)
	return master == enc || strings.HasPrefix(master, enc+"-")
}
