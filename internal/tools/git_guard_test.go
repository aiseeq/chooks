package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// gitGuardTree — общее дерево мастера (.git — каталог) с файлом main.go и
// подмодулем sub, linked worktree суб-агента (.git — файл) на ветке f
func gitGuardTree(t *testing.T) (shared, own string) {
	t.Helper()
	root := t.TempDir()
	shared, own = filepath.Join(root, "repo"), filepath.Join(root, "wt")
	wtGit := filepath.Join(shared, ".git", "worktrees", "wt")
	for _, dir := range []string{wtGit, filepath.Join(shared, ".git", "modules", "sub", "objects"), filepath.Join(shared, ".git", "modules", "sub", "refs"), filepath.Join(shared, ".git", "objects"), filepath.Join(shared, ".git", "refs"), filepath.Join(shared, "pkg"), filepath.Join(shared, "sub"), own} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, text := range map[string]string{
		filepath.Join(shared, "main.go"):                        "package main\n",
		filepath.Join(shared, "sub", ".git"):                    "gitdir: ../.git/modules/sub\n",
		filepath.Join(own, ".git"):                              "gitdir: " + wtGit + "\n",
		filepath.Join(wtGit, "HEAD"):                            "ref: refs/heads/f\n",
		filepath.Join(wtGit, "commondir"):                       "../..\n",
		filepath.Join(shared, ".git", "HEAD"):                   "ref: refs/heads/main\n",
		filepath.Join(shared, ".git", "modules", "sub", "HEAD"): "ref: refs/heads/main\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return shared, own
}

func TestGitGuard(t *testing.T) {
	shared, own := gitGuardTree(t)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	// Дерево теста само лежит во временном каталоге: временные — свои
	scratch := filepath.Join(t.TempDir(), "claude-tmp")
	t.Setenv("SCRATCH", scratch)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(scratch, "link")); err != nil {
		t.Fatal(err)
	}
	tool.tempRoots = []string{scratch, "/var/tmp/gg-test"}
	// Суб-агент стартовал до worktree own: worktree создан им
	transcript := agentTranscript(t, "a1", time.Now().Add(-time.Hour))
	cases := []struct {
		name, command string
		reject        bool
	}{
		{"reset --hard", "git reset --hard HEAD", true},
		{"reset --merge", "git reset --merge", true},
		{"restore", "git restore main.go", true},
		{"restore -W --staged", "git restore --staged --worktree main.go", true},
		{"checkout --", "git checkout -- main.go", true},
		{"checkout файла без --", "git checkout main.go", true},
		{"checkout .", "git checkout .", true},
		{"checkout коммит путь", "git checkout HEAD~1 pkg", true},
		{"checkout -f", "git checkout -f main", true},
		{"checkout -B", "git checkout -B main origin/main", true},
		{"clean", "git clean -fd", true},
		{"stash", "git stash", true},
		{"stash push", "git stash push -m x", true},
		{"stash drop", "git stash drop", true},
		{"switch --discard-changes", "git switch --discard-changes main", true},
		{"push --force", "git push --force origin main", true},
		{"push -f", "git push -fu origin main", true},
		{"push --force-with-lease", "git push --force-with-lease=main origin main", true},
		{"push +refspec", "git push origin +main", true},
		{"push --delete", "git push origin --delete feature", true},
		{"push :ветка", "git push origin :feature", true},
		{"за cd и -C", "cd /tmp && git -C " + shared + " reset --hard", true},
		{"в bash -c", `bash -c "git stash"`, true},
		{"за обёрткой", "timeout 10 git clean -fdx", true},
		{"--git-dir: дерево неизвестно", "git --git-dir=" + own + "/.git reset --hard", true},
		{"--work-tree словом: дерево неизвестно", "cd " + own + " && git --work-tree " + shared + " reset --hard", true},
		{"checkout по шаблону", "git checkout '*.go'", true},
		{"checkout pathspec :/", "git checkout :/", true},
		{"checkout --pathspec-from-file", "git checkout --pathspec-from-file=list", true},
		{"reset --har", "git reset --har", true},
		{"checkout --forc", "git checkout --forc main", true},
		{"switch --discard", "git switch --discard main", true},
		{"switch -qf", "git switch -qf main", true},
		{"switch -C", "git switch -C main", true},
		{"checkout -qB", "git checkout -qB main", true},
		{"checkout -p", "git checkout -p", true},
		{"push --del", "git push --del origin x", true},
		{"push --mirr", "git push --mirr origin", true},
		{"push --force-w", "git push --force-w origin main", true},
		{"push --pru", "git push --pru origin", true},
		{"push --force-if-includes", "git push --force-if-includes origin main", true},
		{"push -- +ref", "git push -- origin +main", true},
		{"push -- :ref", "git push -- origin :main", true},
		{"clean -e слитно", "git clean -fdx -enode_modules", true},
		{"clean --dry-run", "git clean --dry-run -d", false},
		{"GIT_DIR из своего worktree", "cd " + own + " && GIT_DIR=" + shared + "/.git git reset --hard", true},
		{"export GIT_WORK_TREE", "cd " + own + " && export GIT_WORK_TREE=" + shared + " && git reset --hard", true},
		{"pushd в дерево мастера", "cd " + own + " && pushd " + shared + " && git reset --hard", true},
		{"после popd каталог неизвестен", "pushd " + own + " && popd && git reset --hard", true},
		{"симлинк из временного", "git -C " + filepath.Join(scratch, "link") + " reset --hard", true},
		{"алиас через -c", "git -c alias.w='reset --hard' w", true},
		{"алиас через --config-env", "W='reset --hard' git --config-env=alias.w=W w", true},
		{"алиас через GIT_CONFIG_*", "GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=alias.w GIT_CONFIG_VALUE_0='reset --hard' git w", true},
		{"-c remote.*.push", "git -c remote.origin.push=+HEAD:main push origin", true},
		{"--config-env remote.*.mirror", "git --config-env remote.origin.mirror=M push origin", true},
		{"clean -e -n", "git clean -fdx -e -n", true},
		{"clean --exclude --dry-run", "git clean -f --exclude --dry-run", true},
		{"clean -n -e x", "git clean -n -e x", false},
		{"rm --cached -f", "git rm --cached -f main.go", false},
		{"(cd свой) и git в дереве мастера", "(cd " + own + "); git reset --hard", true},
		{"cd свой в конвейере", "cd " + own + " | true; git reset --hard", true},
		{"cd свой в bash -c", "bash -c 'cd " + own + "'; git reset --hard", true},
		{"(cd свой && git) — свой", "(cd " + own + " && git reset --hard)", false},
		{"pushd -n", "pushd -n " + own + " && git reset --hard", true},
		{"ссылка в той же команде", "cd " + scratch + " && ln -s " + shared + " l2 && git -C l2 reset --hard", true},
		{"клон в той же команде", "git clone x " + scratch + "/c2 && cd " + scratch + "/c2 && git reset --hard", false},
		{"-c без алиаса", "git -c core.pager=cat reset --hard", true},
		{"-c без алиаса: status", "git -c core.pager=cat status", false},
		{"изоляция настроек", "GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null git status; env -u GIT_CONFIG_PARAMETERS git log", false},
		{"неизвестный каталог: checkout пути", "git --git-dir=x checkout pkg/a", true},
		{"неизвестный каталог: checkout ветки", "git --git-dir=x checkout main", false},

		{"rm -f", "git rm -f main.go", true},
		{"checkout-index -f", "git checkout-index -f -a", true},
		{"read-tree --reset -u", "git read-tree -u --reset HEAD", true},

		{"reflog expire", "git reflog expire --expire=now --all", true},
		{"подмодуль — дерево мастера", "git -C " + filepath.Join(shared, "sub") + " reset --hard", true},
		// Безобидные формы (решение 12.11 в тикете)
		{"stash list", "git stash list", false},
		{"stash show", "git stash show -p stash@{0}", false},
		{"restore --staged", "git restore --staged main.go", false},
		{"restore -S", "git restore -S main.go", false},
		{"checkout ветки", "git checkout main", false},
		{"checkout -b", "git checkout -b feature", false},
		{"checkout -b слитно", "git checkout -bfix", false},
		{"branch -D (уборка своих веток)", "git branch -D x", false},
		{"worktree remove --force (уборка своих worktree)", "git worktree remove --force ../wt2", false},
		{"rm", "git rm main.go", false},
		{"read-tree", "git read-tree HEAD", false},
		{"reflog", "git reflog show", false},
		{"switch", "git switch main", false},
		{"clean -n", "git clean -nd", false},
		{"reset без --hard", "git reset main.go", false},
		{"push", "git push origin main", false},
		{"status", "git status && git diff", false},
		{"не git", "echo 'git reset --hard'", false},
		{"grep", "grep -rn 'git stash' docs", false},
		// Свой linked worktree
		{"свой worktree", "cd " + own + " && git reset --hard && git stash", false},
		{"свой worktree через -C", "git -C " + own + " clean -fdx", false},
		{"свой worktree: push --force-with-lease", "cd " + own + " && git push --force-with-lease=f:abc --force-if-includes origin HEAD:refs/heads/f", false},
		{"свой worktree: lease без refspec", "cd " + own + " && git push --force-with-lease", false},
		{"свой worktree: lease ветки", "cd " + own + " && git push --force-with-lease origin f HEAD", false},
		{"свой worktree: lease в чужую ветку", "cd " + own + " && git push --force-with-lease origin HEAD:main", true},
		{"свой worktree: lease --all", "cd " + own + " && git push --force-with-lease --all origin", true},
		{"свой worktree: push --force", "cd " + own + " && git push --force origin HEAD:main", true},
		{"свой worktree: lease и +ref", "cd " + own + " && git push --force-with-lease origin +HEAD:main", true},
		{"свой worktree: push --delete", "git -C " + own + " push origin --delete main", true},
		{"свой worktree: reflog expire", "cd " + own + " && git reflog expire --all", true},
		{"свой worktree: switch и lease HEAD", "cd " + own + " && git switch develop && git push --force-with-lease origin HEAD", true},
		{"свой worktree: checkout -B", "cd " + own + " && git checkout -B develop origin/main", true},
		{"свой worktree: checkout -b", "cd " + own + " && git checkout -b feat2", false},
		{"свой worktree: stash", "cd " + own + " && git stash && git rm -f a", false},
		{"клон в scratchpad: push --force", "cd " + filepath.Join(scratch, "s", "repo") + " && git push --force origin main", false},
		{"клон в scratchpad через переменную окружения", "cd $SCRATCH/s/repo && git reset --hard", true},
		{"клон в scratchpad", "cd " + filepath.Join(scratch, "s", "repo") + " && git reset --hard && git clean -fdx", false},
		{"клон во втором временном", "git -C /var/tmp/gg-test/x/repo stash", false},
		{"соседний с временным", "git -C /var/tmp/gg-test2/repo stash", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: "Bash", Command: tc.command, CWD: shared, AgentID: "a1", AgentType: "fighter", TranscriptPath: transcript}
			got, err := tool.ValidateTool(gitGuardTestContext(t), input)
			if err != nil {
				t.Fatal(err)
			}
			if got.IsValid == tc.reject {
				t.Fatalf("valid=%v violations=%v", got.IsValid, got.Violations)
			}
			if tc.reject && (len(got.Suggestions) != 1 || !strings.Contains(got.Suggestions[0], "напиши об этом в итоге мастеру") || strings.Contains(got.Violations[0].Message, "напиши")) {
				t.Errorf("подсказка не отдельной строкой: %q %q", got.Violations[0].Message, got.Suggestions)
			}
			// Основная сессия делает их по «да» пользователя — без отказа
			input.AgentID, input.AgentType = "", ""
			if main, err := tool.ValidateTool(gitGuardTestContext(t), input); err != nil || !main.IsValid {
				t.Errorf("основной сессии отказ: %v %v", err, main)
			}
		})
	}
}

// agentTranscript — транскрипт основной сессии (каталог проекта -home-x) и
// суб-агента id, стартовавшего в start
func agentTranscript(t *testing.T, id string, start time.Time) string {
	t.Helper()
	return agentTranscriptIn(t, "-home-x", id, start)
}

// agentTranscriptIn — agentTranscript с каталогом проекта project
func agentTranscriptIn(t *testing.T, project, id string, start time.Time) string {
	t.Helper()
	main := filepath.Join(t.TempDir(), project, "s.jsonl")
	sub := core.AgentTranscript(main, id)
	if err := os.MkdirAll(filepath.Dir(sub), 0o755); err != nil {
		t.Fatal(err)
	}
	first := `{"type":"user","message":{"content":"бриф"},"timestamp":"` + start.UTC().Format(time.RFC3339Nano) + `"}` + "\n"
	if err := os.WriteFile(sub, []byte(first+`{"type":"assistant"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return main
}

// noTimestamp — транскрипт суб-агента a1, в первой записи которого нет времени
func noTimestamp(t *testing.T) string {
	t.Helper()
	main := agentTranscript(t, "a1", time.Now())
	if err := os.WriteFile(core.AgentTranscript(main, "a1"), []byte(`{"type":"user"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return main
}

// writeGitDir — каталог git с метаданными, которые требует gitroot.Read;
// link — файл .git, который на него ссылается, "" — без файла
func writeGitDir(t *testing.T, gitDir, link, target string) {
	t.Helper()
	for _, dir := range []string{filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{filepath.Join(gitDir, "HEAD"): "ref: refs/heads/main\n"}
	if link != "" {
		files[link] = "gitdir: " + target + "\n"
	}
	for path, text := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Своё дерево — linked worktree и подмодуль внутри него. Имена worktrees и
// modules у обычных папок на пути своим деревом репозиторий не делают
func TestGitGuardLinkedWorktree(t *testing.T) {
	shared, own := gitGuardTree(t)
	root := filepath.Dir(shared)
	wtGit := filepath.Join(shared, ".git", "worktrees", "wt")
	module := filepath.Join(own, "sub")
	writeGitDir(t, filepath.Join(wtGit, "modules", "sub"), filepath.Join(module, ".git"), "../../repo/.git/worktrees/wt/modules/sub")
	relative := filepath.Join(root, "relative")
	writeGitDir(t, filepath.Join(shared, ".git", "worktrees", "relative"), filepath.Join(relative, ".git"), "../repo/.git/worktrees/relative")
	if err := os.WriteFile(filepath.Join(shared, ".git", "worktrees", "relative", "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling")
	writeGitDir(t, filepath.Join(root, "unused"), filepath.Join(dangling, ".git"), filepath.Join(shared, ".git", "worktrees", "removed"))
	clone := filepath.Join(root, "worktrees", "x")
	writeGitDir(t, filepath.Join(clone, ".git"), "", "")
	writeGitDir(t, filepath.Join(clone, ".git", "modules", "sub"), filepath.Join(clone, "sub", ".git"), "../.git/modules/sub")
	deep := filepath.Join(root, "worktrees", "y", "modules", "repo")
	writeGitDir(t, filepath.Join(deep, ".git"), "", "")
	writeGitDir(t, filepath.Join(deep, ".git", "modules", "sub"), filepath.Join(deep, "sub", ".git"), "../.git/modules/sub")
	inside := filepath.Join(wtGit, "modules", "clone")
	writeGitDir(t, filepath.Join(inside, ".git"), "", "")
	writeGitDir(t, filepath.Join(inside, ".git", "modules", "sub"), filepath.Join(inside, "sub", ".git"), "../.git/modules/sub")

	separate := filepath.Join(root, "separate")
	writeGitDir(t, filepath.Join(root, "worktrees", "store"), filepath.Join(separate, ".git"), filepath.Join(root, "worktrees", "store"))

	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, err := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	if err != nil {
		t.Fatal(err)
	}
	tool.tempRoots = nil // дерево теста само лежит во временном каталоге
	transcript := agentTranscript(t, "a1", time.Now().Add(-time.Hour))
	for _, tc := range []struct {
		name, dir, root string
		broken          bool
	}{
		{"каталога в worktree ещё нет", filepath.Join(own, "new", "nested"), own, false},
		{"подмодуль внутри worktree", module, module, false},
		{"относительная ссылка", relative, relative, false},
		{"оборванная ссылка", dangling, "", true},
		{"подмодуль общего дерева", filepath.Join(shared, "sub"), "", false},
		{"клон в папке worktrees", clone, "", false},
		{"подмодуль клона в папке worktrees", filepath.Join(clone, "sub"), "", false},
		{"подмодуль клона в папке worktrees/y/modules", filepath.Join(deep, "sub"), "", false},
		{"каталог git отдельно, в папке worktrees", separate, "", false},
		{"подмодуль клона среди метаданных worktree", filepath.Join(inside, "sub"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := linkedWorktree(tc.dir)
			if (err != nil) != tc.broken || wt.root != tc.root {
				t.Errorf("linkedWorktree = %+v, %v; want root %q, broken=%v", wt, err, tc.root, tc.broken)
			}
			got, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: "git -C " + tc.dir + " reset --hard", CWD: shared, AgentID: "a1", AgentType: "fighter", TranscriptPath: transcript})
			if err != nil || got.IsValid != (tc.root != "") {
				t.Errorf("reset --hard: valid=%v err=%v", got != nil && got.IsValid, err)
			}
		})
	}
}

// Свой linked worktree — только изоляции суб-агента или созданный после его
// старта; чужой (другой сессии) — отказ
func TestGitGuardAgentWorktree(t *testing.T) {
	shared, own := gitGuardTree(t)
	isolated := filepath.Join(shared, ".claude", "worktrees", "agent-a1")
	other := filepath.Join(shared, ".claude", "worktrees", "agent-zz")
	named := filepath.Join(shared, ".claude", "agent-a1") // имя как у изоляции, но не в worktrees
	for _, wt := range []string{isolated, other, named} {
		gitdir := filepath.Join(shared, ".git", "worktrees", filepath.Base(wt))
		for path, text := range map[string]string{
			filepath.Join(wt, ".git"):          "gitdir: " + gitdir + "\n",
			filepath.Join(gitdir, "HEAD"):      "ref: refs/heads/" + filepath.Base(wt) + "\n",
			filepath.Join(gitdir, "commondir"): "../..\n",
		} {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Все worktree созданы за день до старта суб-агента
	old := time.Now().Add(-24 * time.Hour)
	for _, wt := range []string{own, isolated, other, named} {
		if err := os.Chtimes(filepath.Join(wt, ".git"), old, old); err != nil {
			t.Fatal(err)
		}
	}
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	tool.tempRoots = nil
	started := agentTranscript(t, "a1", time.Now().Add(-time.Hour))
	cases := []struct {
		name, dir, transcript string
		valid                 bool
	}{
		{"worktree изоляции", isolated, started, true},
		{"worktree изоляции другого агента", other, started, false},
		{"имя изоляции не в worktrees", named, started, false},
		{"в первой записи нет timestamp", own, noTimestamp(t), false},
		{"чужой worktree, созданный до старта", own, started, false},
		{"создан после старта", own, agentTranscript(t, "a1", old.Add(-time.Hour)), true},
		{"транскрипта нет", own, filepath.Join(t.TempDir(), "-home-x", "s.jsonl"), false},
		{"transcript_path пуст", own, "", false},
	}
	for _, tc := range cases {
		input := &core.ToolInput{ToolName: "Bash", Command: "git stash", CWD: tc.dir, AgentID: "a1", TranscriptPath: tc.transcript}
		got, err := tool.ValidateTool(gitGuardTestContext(t), input)
		if err != nil || got.IsValid != tc.valid {
			t.Errorf("%s: %v valid=%v, нужно %v", tc.name, err, got.IsValid, tc.valid)
		}
	}
}

// Основная сессия работает в linked worktree: её суб-агентам это дерево не
// своё
func TestGitGuardMasterInWorktree(t *testing.T) {
	shared, own := gitGuardTree(t)
	rocket, rocketGit := filepath.Join(filepath.Dir(own), "🚀-fix"), filepath.Join(shared, ".git", "worktrees", "rocket")
	for path, text := range map[string]string{
		filepath.Join(rocket, ".git"):         "gitdir: " + rocketGit + "\n",
		filepath.Join(rocketGit, "HEAD"):      "ref: refs/heads/rocket\n",
		filepath.Join(rocketGit, "commondir"): "../..\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	tool.tempRoots = nil
	// Суб-агент стартовал раньше дерева: без мастера в нём git stash разрешён,
	// отказ — только из-за мастера
	started := time.Now().Add(-time.Hour)
	for _, tc := range []struct{ dir, project string }{
		{own, session.ProjectFolder(own)},
		{own, session.ProjectFolder(filepath.Join(own, "cmd"))},
		// Знак выше U+FFFF — два дефиса в имени папки проекта
		{rocket, session.ProjectFolder(filepath.Dir(rocket)) + "----fix"},
	} {
		input := &core.ToolInput{ToolName: "Bash", Command: "git stash", CWD: tc.dir, AgentID: "a1", TranscriptPath: agentTranscriptIn(t, tc.project, "a1", started)}
		if got, err := tool.ValidateTool(gitGuardTestContext(t), input); err != nil || got.IsValid {
			t.Errorf("мастер в %s: git stash суб-агенту: %v %+v", tc.project, err, got)
		}
	}
	// Мастер в другом каталоге: worktree — суб-агента
	input := &core.ToolInput{ToolName: "Bash", Command: "git stash", CWD: own, AgentID: "a1", TranscriptPath: agentTranscript(t, "a1", time.Now().Add(-time.Hour))}
	if got, err := tool.ValidateTool(gitGuardTestContext(t), input); err != nil || !got.IsValid {
		t.Errorf("свой worktree: %v %+v", err, got)
	}
}

// Временные каталоги — системный и scratchpad Claude Code
func TestGitGuardTempRoots(t *testing.T) {
	t.Setenv("CLAUDE_CODE_TMPDIR", "/var/scratch-x")
	if roots := tempRoots(); !slices.Contains(roots, "/var/scratch-x") || !slices.Contains(roots, "/tmp") {
		t.Errorf("tempRoots: %v", roots)
	}
}

// Форк — тоже суб-агент: работает в дереве мастера
func TestGitGuardFork(t *testing.T) {
	shared, _ := gitGuardTree(t)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	tool.tempRoots = nil // дерево теста лежит во временном каталоге
	got, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: "git stash", CWD: shared, AgentID: "f1", AgentType: "fork"})
	if err != nil || got.IsValid {
		t.Errorf("форку git stash: %v %+v", err, got)
	}
}

// Каталог вызова: cd действует только в своей области
func TestPlanCommandScopes(t *testing.T) {
	cases := []struct{ command, want string }{
		{"cd /a && git x", "/a"},
		{"(cd /a); git x", "/w"},
		{"(cd /a && git x)", "/a"},
		{"cd /a | true; git x", "/w"},
		{"bash -c 'cd /a'; git x", "/w"},
		{"bash -c 'cd /a && git x'", "/a"},
		{"bash <<'E'\ncd /a\nE\ngit x", "/w"},
		{"bash <<'E'\ncd /a\ngit x\nE", "/a"},
		{"bash <<'E'\ncd /a\nE\nbash <<'F'\ngit x\nF", "/w"},
		{"G=git; (cd /a); $G x", ""}, // смещение вызова неизвестно: в области ли — не узнать
		{"G=git; cd /a; $G x", "/a"},
		{"cd /a & git x", "/w"},
		{"echo $(cd /a); git x", "/w"},
		{"timeout 5 cd /a; git x", "/w"},
		{"builtin cd /a; git x", "/a"},
		{"{ cd /a; }; git x", "/a"},
		{"cd /a; (cd /b); git x", "/a"},
		{"cd /a && pushd -n /b && git x", "/a"},
		{"pushd /a && popd && git x", ""},
		{"cd /a && cd - && git x", ""},
		// ~ bash раскрывает только без кавычек
		{"cd ~/a && git x", "/h/a"},
		{`cd "~/a" && git x`, "/w/~/a"},
		{`cd \~/a && git x`, "/w/~/a"},
	}
	for _, tc := range cases {
		calls, err := shellcmd.Calls(tc.command)
		if err != nil {
			t.Fatal(err)
		}
		plan := planCommand(tc.command, "/w", "/h", calls)
		got := "нет git"
		for i, c := range calls {
			if c.Name == "git" {
				got = plan.cwds[i]
			}
		}
		if got != tc.want {
			t.Errorf("%q: каталог git %q, нужен %q", tc.command, got, tc.want)
		}
	}
}

func TestGitGuardTildeDirectoryForms(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		name, command string
		want          string
	}{
		{"expanded", "git -C ~/x reset --hard", filepath.Join(home, "x")},
		{"quoted literal", `git -C "~/x" reset --hard`, filepath.Join(cwd, "~", "x")},
		{"escaped literal", `git -C \~/x reset --hard`, filepath.Join(cwd, "~", "x")},
		{"only leading tilde expands", `git -C ~/q:~/x reset --hard`, filepath.Join(home, "q:~", "x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := shellcmd.Calls(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || calls[0].Name != "git" {
				t.Fatalf("calls=%+v", calls)
			}
			g := parseGit(calls[0].Args, cwd, home, calls[0].ArgTilde, func(path string) string { return path })
			if g.dir != tc.want {
				t.Fatalf("dir=%q, want %q", g.dir, tc.want)
			}
		})
	}
}

func TestGitGuardTildeDirectoryDecision(t *testing.T) {
	shared, own := gitGuardTree(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Symlink(own, filepath.Join(home, "x")); err != nil {
		t.Fatal(err)
	}
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	tool.tempRoots = []string{filepath.Join(t.TempDir(), "outside")}
	transcript := agentTranscript(t, "a1", time.Now().Add(-time.Hour))
	for _, tc := range []struct {
		name, command string
		reject        bool
	}{
		{"expanded home", "git -C ~/x reset --hard", false},
		{"quoted literal", `git -C "~/x" reset --hard`, true},
		{"escaped literal", `git -C \~/x reset --hard`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{
				ToolName: "Bash", Command: tc.command, CWD: shared,
				AgentID: "a1", AgentType: "fighter", TranscriptPath: transcript,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.IsValid == tc.reject {
				t.Fatalf("valid=%v violations=%v, want reject=%v", got.IsValid, got.Violations, tc.reject)
			}
		})
	}
}

func gitGuardTestContext(t *testing.T) context.Context {
	t.Helper()
	request, err := hookctx.FromProcess()
	if err != nil {
		t.Fatal(err)
	}
	return hookctx.WithRequest(context.Background(), request)
}

// Команда с ошибкой разбора пропускается (решение по тикету
// shellcmd-parse-error-pass), хотя bash выполнит строки до строки с ошибкой;
// без ошибки та же строка — отказ. Незакрытый heredoc верхнего уровня — не
// ошибка разбора: bash его выполняет
func TestGitGuardParseErrorPasses(t *testing.T) {
	shared, _ := gitGuardTree(t)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	tool.tempRoots = nil
	for command, valid := range map[string]bool{
		"git reset --hard":                  false,
		"git reset --hard\nif then":         true,
		"git reset --hard\ncase x in":       true,
		"git reset --hard\ncat <<E\nx":      false,
		"git reset --hard\ncat <<E\nx\nE\n": false,
		// akit v1.96.2: вызов после heredoc в обратных кавычках, после
		// объявления с префиксом-присваиванием и под coproc в конвейере
		"x=`cat <<E\nb\n`\ngit reset --hard":       false,
		"A=1 declare -a B=(1 2)\ngit reset --hard": false,
		"coproc git reset --hard | cat":            false,
	} {
		_, parseErr := shellcmd.Calls(command)
		if valid != (parseErr != nil) {
			t.Errorf("%q: ошибка разбора %v", command, parseErr)
		}
		input := &core.ToolInput{ToolName: "Bash", Command: command, CWD: shared, AgentID: "a1"}
		if got, err := tool.ValidateTool(gitGuardTestContext(t), input); err != nil || got.IsValid != valid {
			t.Errorf("%q: %v valid=%v, нужно %v", command, err, got.IsValid, valid)
		}
	}
}

// Имя программы из переменной или подстановки, которое akit не раскрыл, Bash
// может раскрыть в git: аргументы разрушающего git — отказ и во временном
// каталоге (в значении бывают -C и --git-dir). Раскрытое не-git имя с теми же
// словами — не git. Guard разбирает только команды со словом git
func TestGitGuardUnresolvedName(t *testing.T) {
	shared, _ := gitGuardTree(t)
	logger, err := core.NewLogger(core.DefaultLoggerConfig())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := NewGitGuardTool(core.ToolConfig{Enabled: true}, logger)
	scratch := t.TempDir()
	tool.tempRoots = []string{scratch}
	check := func(command, cwd string, valid bool) {
		t.Helper()
		input := &core.ToolInput{ToolName: "Bash", Command: command, CWD: cwd, AgentID: "a1"}
		if got, err := tool.ValidateTool(gitGuardTestContext(t), input); err != nil || got.IsValid != valid {
			t.Errorf("%q в %s: %v valid=%v, нужно %v", command, cwd, err, got.IsValid, valid)
		}
	}
	for command, valid := range map[string]bool{
		"$(echo git) reset --hard":                                       false,
		"`which git` clean -fd":                                          false,
		"gi${T} reset --hard # git":                                      false,
		"${GIT:-git} stash":                                              false,
		"G=$(command -v git); $G push --force origin main":               false,
		"$G status && $G diff --stat # git":                              true,
		"$G reset -q -- main.go && $G restore --staged -- main.go # git": true,
		"\"$EDITOR\" main.go # git":                                      true,
		"$(echo git) log --oneline -3":                                   true,
		"make clean # git":                                               true,
		"docker rm -f web # git":                                         true,
	} {
		check(command, shared, valid)
		check(command, scratch, valid)
	}
	// -C во временный каталог не спасает: в значении имени бывает --git-dir
	check("$G -C "+scratch+" reset --hard # git", shared, false)
	// Bash запускает git reset --hard (ревью akit shellcmd-decl-heredoc): отказ,
	// раскроет akit имя в git или оставит его нераскрытым
	for _, command := range []string{
		"G=git; declare G; $G reset --hard",
		"G=git; $X; $G reset --hard",
		"G=git; \"$EDITOR\" f; $G reset --hard",
		"G=git; echo | read G; $G reset --hard",
		"G=git; export G=echo E=$($G reset --hard)",
		"G=git; bash -c 'export G=echo'; $G reset --hard",
		"G=git; false && eval 'export G=echo'; $G reset --hard",
	} {
		check(command, shared, false)
	}
}
