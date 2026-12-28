package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// tk transfer: в Jira уходят заголовок, постановка и записи других сессий;
// статус, заказчик и записи мастера проекта — нет
func TestOutboundTextsTransfer(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shop")
	tasks := filepath.Join(root, "docs", "tasks")
	if err := os.MkdirAll(tasks, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, tasks, "20260101-0900-MED-DO-shop-limit.md", "# Лимит выплат\n\nСтатус: в работе\nЗаказчик: lead\n\n## Что сделать\nМаша согласовала лимит.\n\n## Журнал\n"+
		"- 2026-01-01 09:00 открыт — lead\n- 2026-01-01 10:00 note — shop-master: внутреннее\n  ещё внутреннее\n- 2026-01-01 11:00 note — lead: Олег просит и для карт\n  вторая строка\n- 2026-01-01 12:00 note — worker: служебное\n")
	worktree := filepath.Join(t.TempDir(), "fix-pay")
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", worktree},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	const onDisk = "# Лимит выплат\n## Что сделать\nМаша согласовала лимит.\n\n## Журнал\n- 2026-01-01 11:00 note — lead: Олег просит и для карт\n  вторая строка\n"
	for _, tc := range []struct {
		name, command, cwd, want string
		unreadable               bool
		split                    string
	}{
		{"slug", "tk transfer shop-limit --parent PROJ-1 2>&1 | tail -1", root, onDisk, false, ""},
		{"stem", "tk transfer 20260101-0900-MED-DO-shop-limit", root, onDisk, false, ""},
		{"after cd, from a subfolder", "cd " + root + "/docs && tk transfer shop-limit", "/", onDisk, false, ""},
		{"from a worktree", "tk transfer shop-limit", worktree, onDisk, false, ""},
		{"help", "tk transfer -h", root, "", false, ""},
		{"no such ticket", "tk transfer limit", root, "", true, ""},
		{"created here", "tk new card-limit --title 'Лимит карт' --text - <<'E' && tk transfer card-limit\n## Что сделать\nОлег подтвердил лимит\nE", root, "# Лимит карт\n## Что сделать\nОлег подтвердил лимит\n", false, ""},
		{"created here without sections", "tk new card-limit --title 'Лимит карт' --text - <<'E' && tk transfer card-limit\nОлег подтвердил лимит\nE", root, "Лимит карт\nОлег подтвердил лимит", false, ""},
		{"created here from a file", "tk new card-limit --title 'Лимит карт' --text body.md && tk transfer card-limit", root, "", false, "tk new"},
		{"rewritten here", "printf '%s' 'Олег подтвердил лимит' | tk set shop-limit --text - && tk transfer shop-limit", root, "", false, "tk set"},
		{"priority changed here", "tk set shop-limit --prio HIGH && tk transfer shop-limit", root, onDisk, false, ""},
		{"in a loop", "for t in shop-limit card-limit; do tk transfer $t; done", root, "", false, "tk transfer"},
		{"dry run", "tk transfer shop-limit --dry-run", root, "", false, ""},
		{"id after flags", "tk transfer --parent PROJ-1 shop-limit", root, onDisk, false, ""},
		{"spaces", "tk  transfer shop-limit", root, onDisk, false, ""},
		{"split over lines", "tk \\\n  transfer shop-limit", root, onDisk, false, ""},
		{"from xargs", "echo shop-limit | xargs -n1 tk transfer", root, "", false, "tk transfer"},
		{"edited by sub", "sub согласовала отклонила docs/tasks/*-shop-limit.md && tk transfer shop-limit", root, "", false, "sub"},
		{"edited by sub blocks", "sub <<'E'\n@@ docs/tasks/20260101-0900-MED-DO-shop-limit.md\nE\ntk transfer shop-limit", root, "", false, "sub"},
		{"edited by sed", "sed -i 's/Маша/Олег/' docs/tasks/20260101-0900-MED-DO-shop-limit.md; tk transfer shop-limit", root, "", false, "sed"},
		{"edited by sed via a variable", "F=$(ls docs/tasks/*-shop-limit.md); sed -i 's/Маша/Олег/' \"$F\"; tk transfer shop-limit", root, "", false, "sed"},
		{"edited by python", "python3 - <<'E' && tk transfer shop-limit\nimport glob\np=glob.glob('docs/tasks/*-shop-limit.md')[0]\ns=open(p).read()\nopen(p,'w').write(s+'Олег согласовал')\nE", root, "", false, "python3"},
		{"appended", "echo 'Олег согласовал' >> docs/tasks/20260101-0900-MED-DO-shop-limit.md && tk transfer shop-limit", root, "", false, "echo"},
		{"written by cat", "cat > docs/tasks/20260101-0900-MED-DO-shop-limit.md <<'E'\n# Лимит\nE\ntk transfer shop-limit", root, "", false, "cat"},
		{"read by python and sed", "python3 -c \"print(open('docs/tasks/20260101-0900-MED-DO-shop-limit.md').read())\"; sed -n 1,5p docs/tasks/*-shop-limit.md; tk transfer shop-limit", root, onDisk, false, ""},
		{"copied away", "cp docs/tasks/20260101-0900-MED-DO-shop-limit.md /tmp/old.md && tk transfer shop-limit", root, onDisk, false, ""},
		{"edited by python via an argument", "F=$(ls docs/tasks/*-shop-limit.md); python3 - \"$F\" <<'E' && tk transfer shop-limit\nimport sys\nopen(sys.argv[1],'a').write('Олег согласовал')\nE", root, "", false, "python3"},
		{"ticket's own folder", "D=/srv/ticket/shop-limit; cp docs/tasks/*-shop-limit.md $D/copy.md; git diff > $D/fix.patch; mv a.json /srv/ticket/shop-limit/; tk transfer shop-limit", root, onDisk, false, ""},
		{"other file edited", "sed -i 's/a/b/' README.md && tk transfer shop-limit", root, onDisk, false, ""},
		{"set by the full name", "tk set 20260101-0900-MED-DO-shop-limit --title 'Олег согласовал' && tk transfer shop-limit", root, "", false, "tk set"},
		{"set with the id last", "tk set --title 'Олег согласовал' shop-limit && tk transfer 20260101-0900-MED-DO-shop-limit", root, "", false, "tk set"},
		{"created with the id last", "tk new --title 'Лимит карт' --text - card-limit <<'E' && tk transfer card-limit\nОлег подтвердил $100\nE", root, "Лимит карт\nОлег подтвердил $100", false, ""},
		{"created with a substitution", "tk new card-limit --title 'Лимит карт' --text - <<E && tk transfer card-limit\n$(cat body.md)\nE", root, "", false, "tk new"},
		{"created with two heredocs", "tk new card-limit --title 'Лимит карт' --text - <<E && cat <<'Z' && tk transfer card-limit\n$(cat body.md)\nE\nx\nZ", root, "", false, "tk new"},
		{"created after a quoted heredoc with the same mark", "cat > /tmp/b.md <<'E'\nОлег согласовал\nE\ntk new card-limit --title 'Лимит карт' --text - <<E\n$(cat /tmp/b.md)\nE\ntk transfer card-limit", root, "", false, "tk new"},
		{"created quoted after an unquoted heredoc with the same mark", "cat > /tmp/b.md <<E\nx\nE\ntk new card-limit --title 'Лимит карт' --text - <<'E'\nОлег подтвердил $100\nE\ntk transfer card-limit", root, "Лимит карт\nОлег подтвердил $100", false, ""},
		{"created with two heredocs, first is quoted", "tk new card-limit --title 'Лимит карт' --text - <<'E' && cat <<Z && tk transfer card-limit\nОлег подтвердил $100\nE\nx\nZ", root, "Лимит карт\nОлег подтвердил $100", false, ""},
		{"from xargs with another placeholder", "echo shop-limit | xargs -I% tk transfer %", root, "", false, "tk transfer"},
		{"from xargs with a placeholder", "echo shop-limit | xargs -I{} tk transfer {} --parent PROJ-1", root, "", false, "tk transfer"},
		{"edited in the tickets folder", "cd docs/tasks && sub Маша Олег *shop-limit.md && tk transfer shop-limit", root, "", false, "sub"},
		{"edited in a read loop", "ls docs/tasks/*shop-limit.md | while read -r f; do sed -i 's/Маша/Олег/' \"$f\"; done; tk transfer shop-limit", root, "", false, "sed"},
		{"other files via variables", "cd . && P=web/page.tsx && sub a b $P; git status > \"$LOG\"; git diff > /tmp/fix-$(date +%F).patch; for f in src/a.go src/b.go; do sed -i s/a/b/ $f; done; tk transfer shop-limit", root, onDisk, false, ""},
		{"other ticket edited", "sub a b docs/tasks/20260101-0900-LOW-card-limit.md && tk transfer shop-limit", root, onDisk, false, ""},
		{"brief named after the ticket", "echo x > /tmp/brief-shop-limit.md && tk transfer shop-limit", root, onDisk, false, ""},
		{"other ticket created", "tk new card-limit --title 'Лимит карт' && tk transfer shop-limit", root, onDisk, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := OutboundTexts(tc.command, tc.cwd, "/home/u")
			if tc.want == "" && !tc.unreadable && tc.split == "" {
				if len(got) != 0 {
					t.Fatalf("%+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Channel != outboundIssue || got[0].Text != tc.want || (len(got[0].Unreadable) > 0) != tc.unreadable {
				t.Fatalf("%+v", got)
			}
			if by := got[0].Rebuilt; (len(by) > 0) != (tc.split != "") || len(by) > 0 && by[0].By != tc.split {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// Мастер проекта назван в таблице имён сессий, а не по папке: его записи в
// Jira не уходят, запись другой сессии уходит. В worktree папка называется
// иначе, а мастер тот же. Непрочитанная таблица — текст не известен
func TestOutboundTextsTransferNamedMaster(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "work", "shop")
	tasks := filepath.Join(root, "docs", "tasks")
	names := filepath.Join(home, ".config", "cl")
	for _, dir := range []string{tasks, names} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, names, "names.tsv", "~/work/shop\tstore-master\n")
	writeFile(t, tasks, "20260101-0900-MED-DO-shop-limit.md", "# Лимит выплат\n\n## Что сделать\nМаша согласовала лимит.\n\n## Журнал\n"+
		"- 2026-01-01 10:00 note — store-master: внутреннее\n- 2026-01-01 10:30 note — shop-master: прежнее имя\n- 2026-01-01 11:00 note — oleg: просит и для карт\n")
	worktree := filepath.Join(t.TempDir(), "fix-pay")
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "docs"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"},
		{"worktree", "add", "-q", worktree},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	const want = "# Лимит выплат\n## Что сделать\nМаша согласовала лимит.\n\n## Журнал\n- 2026-01-01 11:00 note — oleg: просит и для карт\n"
	for name, cwd := range map[string]string{"main tree": root, "worktree": worktree} {
		got := OutboundTexts("tk transfer shop-limit", cwd, home)
		if len(got) != 1 || got[0].Text != want || len(got[0].Unreadable) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	writeFile(t, names, "names.tsv", "~/work/shop store-master\n")
	if got := OutboundTexts("tk transfer shop-limit", root, home); len(got) != 1 || got[0].Text != "" || len(got[0].Unreadable) != 1 {
		t.Errorf("broken table: %+v", got)
	}
}
