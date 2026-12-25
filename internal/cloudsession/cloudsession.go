// Package cloudsession запускает облачную сессию Claude Code на публичном
// репозитории: только из списка, из свежей копии с публичного адреса и с
// запретами в задании. Рабочее дерево пользователя в облако не попадает
package cloudsession

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// owner — чьи репозитории разрешены
const owner = "aiseeq"

// repositories — репозитории, которые можно отдать облачной сессии
var repositories = []string{"akit", "glint", "graft"}

// Модель и усилие сессии: имя модели всегда ведёт к последней версии
const (
	Model  = "opus"
	Effort = "high"
)

// publicTimeout — срок ответа GitHub о том, что репозиторий публичный
const publicTimeout = 15 * time.Second

// lockTimeout — сколько ждать соседний запуск: его загрузка копии и клиент
const lockTimeout = 10 * time.Minute

// Rules — запреты, с которых начинается каждое задание
const Rules = `Rules of this session, they outrank the task below:
- Do not use any connector or MCP server, even if one is available.
- Do not push, do not open or change pull requests or issues, do not publish anything.
- Contact only package registries and GitHub, only to download tools and dependencies.
- Give the whole result in your last message: it is the only thing that will be read. If you changed files, put the full diff there.
- Start your last message with this line, filled in from what you see: session: model <model id>, effort <value of CLAUDE_EFFORT>, connectors <names of the MCP servers whose tools you have, or none>.`

//go:embed prepare.sh
var prepareScript string

// ErrUntrusted — клиент спросил, доверять ли папке копии
var ErrUntrusted = errors.New("папке копии Claude Code не доверяет")

// Launcher — внешний мир запуска; тесты подменяют его
type Launcher struct {
	HTTP      *http.Client
	APIBase   string // адрес API GitHub
	CloneBase string // откуда берётся копия
	Dir       string // откуда запускают
	Copy      string // папка копии, одна на все репозитории: доверие Claude Code привязано к пути
	Private   string // каталог закрытых проектов: запуск из него и задание оттуда — отказ
	Versions  Versions
	// Git запускает git в каталоге dir и возвращает его вывод; public — без
	// настроек и учётных данных пользователя
	Git func(ctx context.Context, dir string, public bool, args ...string) (string, error)
	// Claude запускает клиент в каталоге dir с терминалом и возвращает его вывод
	Claude func(ctx context.Context, dir string, args []string) (string, error)
}

// Versions — версии инструментов дома, вида 1.26.12: в облаке ставятся те же
type Versions struct {
	Go, ShellCheck, TypeScript string
}

// Request — что запустить
type Request struct {
	Repository string
	Ref        string // ветка, тег или коммит; пусто — основная ветка
	TaskFile   string
	Prepare    bool // добавить в задание подготовку машины
}

// Session — созданная сессия
type Session struct {
	ID     string
	Commit string
}

var (
	// Номер полный, только если вывод на нём не оборвался
	sessionURL = regexp.MustCompile(`claude\.ai/code/(session_[A-Za-z0-9]+)[?\s]`)
	version    = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)
)

// Start проверяет запрос, берёт копию и создаёт сессию
func (l Launcher) Start(ctx context.Context, request Request) (Session, error) {
	if !slices.Contains(repositories, request.Repository) {
		return Session{}, fmt.Errorf("репозиторий %q облаку не отдают: можно только %s, именем без пути и адреса", request.Repository, strings.Join(repositories, ", "))
	}
	if strings.HasPrefix(request.Ref, "-") {
		return Session{}, fmt.Errorf("--ref %q: нужна ветка, тег или коммит", request.Ref)
	}
	task, err := l.task(request)
	if err != nil {
		return Session{}, err
	}
	if err := l.checkDir(ctx, request.Repository); err != nil {
		return Session{}, err
	}
	if err := l.checkPublic(ctx, request.Repository); err != nil {
		return Session{}, err
	}
	unlock, err := l.lock(ctx)
	if err != nil {
		return Session{}, err
	}
	defer unlock()
	commit, err := l.clone(ctx, request)
	if err != nil {
		return Session{}, err
	}
	output, err := l.Claude(ctx, l.Copy, clientArgs(task))
	if match := sessionURL.FindStringSubmatch(output); match != nil {
		return Session{ID: match[1], Commit: commit}, nil
	}
	if errors.Is(err, ErrUntrusted) {
		return Session{}, fmt.Errorf("%w: сессия не создана. Доверие решает пользователь, один раз: пусть выполнит в терминале «cd %s && claude», выберет «Yes, I trust this folder» и выйдет; затем повтори", err, l.Copy)
	}
	if err == nil {
		err = errors.New("клиент завершился без номера")
	}
	return Session{}, fmt.Errorf("номера сессии нет, но она могла создаться: до повтора посмотри список на https://claude.ai/code: %w\nвывод клиента:\n%s", err, strings.TrimSpace(output))
}

// clientArgs — опции клиента. Коннекторы в облаке подключает сам сервис, и
// запрет их инструментов дублирует запрет из задания
func clientArgs(task string) []string {
	return []string{"--model", Model, "--effort", Effort, "--disallowedTools=mcp__*", "--cloud", task}
}

// task — текст для сессии: запреты, подготовка машины, задание
func (l Launcher) task(request Request) (string, error) {
	path, err := filepath.Abs(filepath.Join(l.Dir, request.TaskFile))
	if filepath.IsAbs(request.TaskFile) {
		path, err = request.TaskFile, nil
	}
	if err != nil {
		return "", fmt.Errorf("файл задания: %w", err)
	}
	private, err := l.private(path)
	if err != nil {
		return "", fmt.Errorf("файл задания: %w", err)
	}
	if private {
		return "", fmt.Errorf("задание %s лежит в закрытых проектах (%s): в облако оттуда ничего не отдают", path, l.Private)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("файл задания: %w", err)
	}
	text := strings.TrimSpace(string(content))
	if text == "" {
		return "", fmt.Errorf("файл задания %s пуст", path)
	}
	parts := []string{Rules}
	if request.Prepare {
		script := prepareScript
		for _, tool := range []struct{ name, mark, version string }{
			{"Go", "@GO_VERSION@", l.Versions.Go},
			{"shellcheck", "@SHELLCHECK_VERSION@", l.Versions.ShellCheck},
			{"tsc", "@TSC_VERSION@", l.Versions.TypeScript},
		} {
			if !version.MatchString(tool.version) {
				return "", fmt.Errorf("версия %s %q не разобрана: подготовке машины нужна версия вида 1.26.12", tool.name, tool.version)
			}
			script = strings.ReplaceAll(script, tool.mark, tool.version)
		}
		parts = append(parts, "Before the task, save this script outside the repository and run it unchanged with bash from the repository. It must end with \"prepare: done\". If it fails, stop and report its output. After it, run every build and test command of the task through `dev`, for example `dev go test ./...`: tests must not run as root.\n\n```bash\n"+script+"```")
	}
	return strings.Join(append(parts, "Task:\n"+text), "\n\n"), nil
}

// private — путь лежит в каталоге закрытых проектов, в том числе через ссылку
func (l Launcher) private(path string) (bool, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, fmt.Errorf("путь %s: %w", path, err)
	}
	root := l.Private
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("каталог закрытых проектов %s: %w", root, err)
	}
	for _, p := range []string{path, real} {
		for _, r := range []string{l.Private, root} {
			if rel, err := filepath.Rel(r, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
				return true, nil
			}
		}
	}
	return false, nil
}

// checkDir не пускает из закрытых проектов и из дерева того же репозитория с
// правками: в облако ушла бы опубликованная версия, а не они
func (l Launcher) checkDir(ctx context.Context, repository string) error {
	private, err := l.private(l.Dir)
	if err != nil {
		return err
	}
	if private {
		return fmt.Errorf("запуск из закрытых проектов (%s): в облако оттуда ничего не отдают", l.Private)
	}
	if !insideRepository(l.Dir) {
		return nil
	}
	remotes, err := l.Git(ctx, l.Dir, false, "remote", "-v")
	if err != nil {
		return fmt.Errorf("репозиторий папки %s: %w", l.Dir, err)
	}
	if !regexp.MustCompile(`github\.com[:/]` + owner + `/` + repository + `(\.git)?\s`).MatchString(remotes) {
		return nil
	}
	status, err := l.Git(ctx, l.Dir, false, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("состояние дерева %s: %w", l.Dir, err)
	}
	if strings.TrimSpace(status) != "" {
		return fmt.Errorf("в дереве %s есть незакоммиченное, а сессия получит только опубликованный код: закоммить и отправь ветку, затем укажи её в --ref", l.Dir)
	}
	return nil
}

// insideRepository — в папке или выше неё есть .git
func insideRepository(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// checkPublic — GitHub без входа отвечает, что репозиторий публичный
func (l Launcher) checkPublic(ctx context.Context, repository string) error {
	ctx, cancel := context.WithTimeout(ctx, publicTimeout)
	defer cancel()
	url := l.APIBase + "/repos/" + owner + "/" + repository
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("запрос %s: %w", url, err)
	}
	response, err := l.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("публичность не проверена, запуска нет: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("публичность не подтверждена, запуска нет: %s ответил %s", url, response.Status)
	}
	var answer struct {
		FullName string `json:"full_name"`
		Private  *bool  `json:"private"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return fmt.Errorf("публичность не проверена, запуска нет: ответ %s: %w", url, err)
	}
	if answer.Private == nil || *answer.Private || answer.FullName != owner+"/"+repository {
		return fmt.Errorf("репозиторий %s/%s не публичный или переименован: запуска нет", owner, repository)
	}
	return nil
}

// lock не даёт двум запускам менять одну копию; второй ждёт первого, пока не
// кончится lockTimeout
func (l Launcher) lock(ctx context.Context) (func(), error) {
	parent := filepath.Dir(l.Copy)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("папка копий: %w", err)
	}
	file, err := os.OpenFile(l.Copy+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("замок копии: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("замок копии: %w", err), file.Close())
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("копию %s держит другой запуск: %w", l.Copy, ctx.Err()), file.Close())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// checkOwnCopy — на месте копии пусто или прошлая копия с публичного адреса;
// папку с чем-то другим стирать нельзя
func (l Launcher) checkOwnCopy(ctx context.Context) error {
	entries, err := os.ReadDir(l.Copy)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(entries) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("папка копии: %w", err)
	}
	if _, err := os.Lstat(filepath.Join(l.Copy, ".git")); err != nil {
		return fmt.Errorf("папка копии %s занята не копией репозитория, стирать её нельзя: %w", l.Copy, err)
	}
	origin, err := l.Git(ctx, l.Copy, true, "remote", "get-url", "origin")
	if err != nil {
		return fmt.Errorf("папка копии %s: %w", l.Copy, err)
	}
	if !strings.HasPrefix(strings.TrimSpace(origin), l.CloneBase+"/"+owner+"/") {
		return fmt.Errorf("папка копии %s занята другим репозиторием (%s), стирать её нельзя", l.Copy, strings.TrimSpace(origin))
	}
	return nil
}

// clone берёт копию заново: клиент загружает папку целиком, со всеми ветками,
// и от прошлого запуска в ней ничего остаться не должно. Возвращает коммит, с которым
// начнёт сессия
func (l Launcher) clone(ctx context.Context, request Request) (string, error) {
	dir := l.Copy
	url := l.CloneBase + "/" + owner + "/" + request.Repository + ".git"
	if err := l.checkOwnCopy(ctx); err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("прежняя копия: %w", err)
	}
	if _, err := l.Git(ctx, filepath.Dir(dir), true, "clone", "--quiet", url, dir); err != nil {
		return "", fmt.Errorf("копия %s: %w", url, err)
	}
	if request.Ref != "" {
		// Сначала ветка, потом тег или коммит
		commit, branchErr := l.Git(ctx, dir, true, "rev-parse", "--verify", "origin/"+request.Ref+"^{commit}")
		if branchErr != nil {
			var err error
			if commit, err = l.Git(ctx, dir, true, "rev-parse", "--verify", request.Ref+"^{commit}"); err != nil {
				return "", fmt.Errorf("--ref %s: на %s такого нет, сначала отправь ветку: %w", request.Ref, url, errors.Join(branchErr, err))
			}
		}
		if _, err := l.Git(ctx, dir, true, "checkout", "--quiet", "-B", "cloud", strings.TrimSpace(commit)); err != nil {
			return "", err
		}
	}
	commit, err := l.Git(ctx, dir, true, "rev-parse", "HEAD")
	return strings.TrimSpace(commit), err
}
