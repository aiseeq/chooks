package cloudsession

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// world — запуск с настоящим git, поддельными GitHub и клиентом
type world struct {
	Launcher
	root   string
	answer string
	status int
	output string
	args   []string // аргументы клиента; nil — клиент не запускался
	files  string   // файлы копии, которую увидел клиент
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newWorld(t *testing.T) *world {
	root := t.TempDir()
	w := &world{root: root, status: http.StatusOK, answer: `{"full_name":"aiseeq/graft","private":false}`,
		output: "Created cloud session: x\nView: https://claude.ai/code/session_01AbC?from=cli&m=0\n"}
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, in *http.Request) {
		if in.URL.Path != "/repos/aiseeq/graft" || in.Header.Get("Authorization") != "" {
			t.Errorf("запрос %s, Authorization %q", in.URL, in.Header.Get("Authorization"))
		}
		out.WriteHeader(w.status)
		_, _ = out.Write([]byte(w.answer))
	}))
	t.Cleanup(server.Close)

	public := filepath.Join(root, "public", owner, "graft.git")
	source := filepath.Join(root, "source")
	write(t, filepath.Join(source, "a.txt"), "a\n")
	git(t, source, "init", "-q", "-b", "main")
	git(t, source, "add", ".")
	git(t, source, "commit", "-qm", "one")
	git(t, source, "checkout", "-qb", "topic")
	write(t, filepath.Join(source, "topic.txt"), "t\n")
	git(t, source, "add", ".")
	git(t, source, "commit", "-qm", "two")
	git(t, source, "checkout", "-q", "main")
	git(t, root, "clone", "-q", "--bare", source, public)

	for _, dir := range []string{"start", "work"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "task.md"), "Run the tests.\n")
	w.Launcher = Launcher{HTTP: server.Client(), APIBase: server.URL, CloneBase: filepath.Join(root, "public"),
		Dir: filepath.Join(root, "start"), Copy: filepath.Join(root, "copies", "repo"), Private: filepath.Join(root, "work"), Versions: Versions{Go: "1.26.12", ShellCheck: "0.11.0", TypeScript: "7.0.2"},
		Git: func(ctx context.Context, dir string, _ bool, args ...string) (string, error) {
			output, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
			return string(output), err
		},
		Claude: func(_ context.Context, dir string, args []string) (string, error) {
			w.args = args
			entries, err := os.ReadDir(dir)
			for _, entry := range entries {
				w.files += entry.Name() + " "
			}
			return w.output, err
		}}
	return w
}

func (w *world) start(request Request) (Session, error) {
	if request.Repository == "" {
		request.Repository = "graft"
	}
	if request.TaskFile == "" {
		request.TaskFile = filepath.Join(w.root, "task.md")
	}
	return w.Start(context.Background(), request)
}

func TestStart(t *testing.T) {
	w := newWorld(t)
	session, err := w.start(Request{})
	if err != nil {
		t.Fatal(err)
	}
	if want := git(t, filepath.Join(w.root, "source"), "rev-parse", "main"); session != (Session{ID: "session_01AbC", Commit: want}) {
		t.Errorf("сессия %+v, нужен коммит %s", session, want)
	}
	if w.files != ".git a.txt " {
		t.Errorf("в копии %q", w.files)
	}
	task := w.args[len(w.args)-1]
	if !slices.Equal(w.args[:len(w.args)-1], []string{"--model", "opus", "--effort", "high", "--disallowedTools=mcp__*", "--cloud"}) {
		t.Errorf("опции %q", w.args[:len(w.args)-1])
	}
	for _, want := range []string{"Do not use any connector", "Do not push", "pull requests", "Task:\nRun the tests."} {
		if !strings.Contains(task, want) {
			t.Errorf("в задании нет %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "prepare:") {
		t.Error("подготовка машины без просьбы")
	}
}

func TestStartRefAndPrepare(t *testing.T) {
	w := newWorld(t)
	session, err := w.start(Request{Ref: "topic", Prepare: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := git(t, filepath.Join(w.root, "source"), "rev-parse", "topic"); session.Commit != want || w.files != ".git a.txt topic.txt " {
		t.Errorf("коммит %s, нужен %s; файлы %q", session.Commit, want, w.files)
	}
	task := w.args[len(w.args)-1]
	for _, want := range []string{"GOTOOLCHAIN=go1.26.12 ", "/v0.11.0/shellcheck-v0.11.0.linux", " typescript@7.0.2 @types/node\n"} {
		if !strings.Contains(task, want) {
			t.Errorf("в подготовке нет %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "_VERSION@") {
		t.Errorf("подставлены не все версии:\n%s", task)
	}
	if _, err := w.start(Request{Ref: session.Commit}); err != nil {
		t.Errorf("--ref коммитом: %v", err)
	}
}

func TestStartRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		set     func(t *testing.T, w *world)
		request Request
		want    string
	}{
		"репозиторий не из списка": {request: Request{Repository: "other"}, want: "можно только akit, glint, graft"},
		"путь вместо имени":        {request: Request{Repository: "../graft"}, want: "именем без пути"},
		"закрытый репозиторий": {set: func(_ *testing.T, w *world) { w.answer = `{"full_name":"aiseeq/graft","private":true}` },
			want: "не публичный"},
		"нет поля private": {set: func(_ *testing.T, w *world) { w.answer = `{"full_name":"aiseeq/graft"}` }, want: "не публичный"},
		"переименован": {set: func(_ *testing.T, w *world) { w.answer = `{"full_name":"aiseeq/new","private":false}` },
			want: "переименован"},
		"GitHub не знает": {set: func(_ *testing.T, w *world) { w.status = http.StatusNotFound }, want: "404"},
		"GitHub не отвечает": {set: func(_ *testing.T, w *world) { w.APIBase = "http://127.0.0.1:1" },
			want: "публичность не проверена"},
		"запуск из закрытых проектов": {set: func(_ *testing.T, w *world) { w.Dir = w.Private }, want: "запуск из закрытых проектов"},
		"закрытые проекты через ссылку": {set: func(t *testing.T, w *world) {
			link := filepath.Join(w.root, "link")
			if err := os.Symlink(w.Private, link); err != nil {
				t.Fatal(err)
			}
			w.Dir = link
		}, want: "запуск из закрытых проектов"},
		"задание из закрытых проектов": {set: func(t *testing.T, w *world) { write(t, filepath.Join(w.Private, "t.md"), "x") },
			request: Request{TaskFile: "../work/t.md"}, want: "лежит в закрытых проектах"},
		"пустое задание": {set: func(t *testing.T, w *world) { write(t, filepath.Join(w.root, "empty.md"), " \n") },
			request: Request{TaskFile: "../empty.md"}, want: "пуст"},
		"грязное дерево": {set: func(t *testing.T, w *world) {
			w.Dir = filepath.Join(w.root, "source")
			git(t, w.Dir, "remote", "add", "origin", "git@github.com:aiseeq/graft.git")
			write(t, filepath.Join(w.Dir, "a.txt"), "changed\n")
		}, want: "есть незакоммиченное"},
		"git не ответил": {set: func(_ *testing.T, w *world) {
			w.Dir = filepath.Join(w.root, "source")
			w.Git = func(context.Context, string, bool, ...string) (string, error) {
				return "", errors.New("signal: killed")
			}
		}, want: "signal: killed"},
		"ветка не отправлена": {request: Request{Ref: "absent"}, want: "сначала отправь ветку"},
		"опция вместо ветки":  {request: Request{Ref: "--upload-pack=x"}, want: "нужна ветка"},
		"версия Go": {set: func(_ *testing.T, w *world) { w.Versions.Go = "devel" }, request: Request{Prepare: true},
			want: "версия Go"},
		"версия tsc": {set: func(_ *testing.T, w *world) { w.Versions.TypeScript = "" }, request: Request{Prepare: true},
			want: "версия tsc"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if c.set != nil {
				c.set(t, w)
			}
			_, err := w.start(c.request)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("ошибка %v, нужна %q", err, c.want)
			}
			if w.args != nil {
				t.Error("клиент запущен")
			}
		})
	}
}

// Копия каждый раз новая: след прошлого запуска в облако не уходит
func TestStartRenewsCopy(t *testing.T) {
	w := newWorld(t)
	if _, err := w.start(Request{}); err != nil {
		t.Fatal(err)
	}
	w.files = ""
	write(t, filepath.Join(w.Copy, "left.txt"), "x")
	if _, err := w.start(Request{}); err != nil || w.files != ".git a.txt " {
		t.Errorf("%v, файлы %q", err, w.files)
	}
}

// Папка с чужими файлами или другим репозиторием остаётся целой
func TestStartKeepsForeignFolder(t *testing.T) {
	for name, repository := range map[string]bool{"файлы": false, "другой репозиторий": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			file := filepath.Join(w.Copy, "own.txt")
			write(t, file, "x")
			if repository {
				git(t, w.Copy, "init", "-q")
				git(t, w.Copy, "remote", "add", "origin", "https://example.com/other.git")
			}
			if _, err := w.start(Request{}); err == nil || !strings.Contains(err.Error(), "стирать её нельзя") || w.args != nil {
				t.Errorf("ошибка %v, клиент %q", err, w.args)
			}
			if _, err := os.Stat(file); err != nil {
				t.Error(err)
			}
		})
	}
}

// Копию держит соседний запуск: ждём, а отмена ожидание кончает
func TestStartWaitsForCopy(t *testing.T) {
	w := newWorld(t)
	unlock, err := w.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := w.lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("занятая копия: %v", err)
	}
	time.AfterFunc(300*time.Millisecond, unlock)
	if _, err := w.start(Request{}); err != nil {
		t.Errorf("освобождённая копия: %v", err)
	}
}

// Чужие правки рядом не мешают: дерево другого репозитория и чистое дерево
// этого же
func TestStartFromOtherTrees(t *testing.T) {
	w := newWorld(t)
	w.Dir = filepath.Join(w.root, "source")
	git(t, w.Dir, "remote", "add", "origin", "https://github.com/aiseeq/graft-extra.git")
	write(t, filepath.Join(w.Dir, "a.txt"), "changed\n")
	if _, err := w.start(Request{}); err != nil {
		t.Errorf("дерево другого репозитория: %v", err)
	}
	git(t, w.Dir, "checkout", "-q", "a.txt")
	git(t, w.Dir, "remote", "set-url", "origin", "https://github.com/aiseeq/graft.git")
	if _, err := w.start(Request{}); err != nil {
		t.Errorf("чистое дерево: %v", err)
	}
}

// Номера нет — ошибка говорит, что сессия могла создаться, и показывает вывод
func TestStartWithoutSessionID(t *testing.T) {
	w := newWorld(t)
	w.output = "Uploading…\nsomething else\n"
	_, err := w.start(Request{})
	if err == nil || !strings.Contains(err.Error(), "могла создаться") || !strings.Contains(err.Error(), "something else") {
		t.Errorf("ошибка %v", err)
	}
	w.Claude = func(context.Context, string, []string) (string, error) { return "Trust this folder?", ErrUntrusted }
	if _, err := w.start(Request{}); !errors.Is(err, ErrUntrusted) || !strings.Contains(err.Error(), w.Copy) || strings.Contains(err.Error(), "могла создаться") {
		t.Errorf("недоверенная папка: %v", err)
	}
	w.output = "View: https://claude.ai/code/session_01A"
	w.Claude = func(context.Context, string, []string) (string, error) { return w.output, nil }
	if session, err := w.start(Request{}); err == nil {
		t.Errorf("оборванный номер принят: %+v", session)
	}
	failed := errors.New("exit status 1")
	w.Claude = func(context.Context, string, []string) (string, error) { return "", failed }
	if _, err := w.start(Request{}); !errors.Is(err, failed) {
		t.Errorf("ошибка клиента потеряна: %v", err)
	}
}
