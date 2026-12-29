package tools

import "testing"

// Обход транскриптов, который подсказка раньше пропускала: команды пяти
// случаев, сокращённые до обхода
func TestWideSearchTranscriptCases(t *testing.T) {
	const home = "/home/u"
	cases := []struct{ name, command, walk string }{
		{"скрипт записан и запущен", `cat > /home/u/agent-data/shapes.py <<'EOF'
import json,glob,os,time,collections
fs=[f for f in glob.glob(os.path.expanduser('~/.claude/projects/*/*.jsonl')) if time.time()-os.path.getmtime(f)<5*86400]
for f in fs:
    for l in open(f,errors='replace'): pass
EOF
timeout 110 python3 /home/u/agent-data/shapes.py`, "python3 glob /home/u/.claude/projects"},
		{"heredoc на stdin", `date; python3 -I - <<'E'
import glob,os
h=os.path.expanduser('~')
files=[f for f in glob.glob(h+'/.claude/projects/*/*.jsonl')]
E`, "python3 glob /home/u/.claude/projects"},
		{"список find в xargs grep", `SP=/tmp/s; find ~/.claude/projects -name '*.jsonl' -newermt '2026-12-08 02:18' > $SP/recent-all.txt 2>/dev/null; xargs -a $SP/recent-all.txt grep -h -E 'x' | jq -c .`, "find /home/u/.claude/projects"},
		{"find в xargs sh -c", `cd /home/u && { find .local/state/worker -name 'rollout-*.jsonl' -print0; find .codex/sessions .codex-personal/sessions -name 'rollout-*.jsonl' -print0; } | xargs -0 -P8 -n200 sh -c 'for f; do grep -h x "$f" | jq -c .; done' sh`, "find /home/u/.local/state/worker"},
		{"find по codex", `cd ~ && find .codex/sessions .codex-personal/sessions -name '*.jsonl' -mtime -9 2>/dev/null > /var/tmp/cxfiles.txt; xargs -a /var/tmp/cxfiles.txt grep -ho 'x'`, "find /home/u/.codex/sessions"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			walk, err := WideSearch(c.command, "/tmp", home, testCodexRoots)
			if err != nil {
				t.Fatal(err)
			}
			if walk != c.walk {
				t.Errorf("walk=%q, want %q", walk, c.walk)
			}
		})
	}
}

// heredoc — запуск python со скриптом на stdin
func heredoc(script string) string {
	return "python3 - <<'E'\n" + script + "\nE"
}

func TestWideSearchPython(t *testing.T) {
	const home = "/home/u"
	cases := []struct {
		name, command string
		wide          bool
	}{
		{"-c", `python3 -c "import glob; print(glob.glob('/home/u/.claude/projects/*/*.jsonl'))"`, true},
		{"связка -Ic", `python3 -Ic "import glob; glob.glob('/home/u/.claude/projects/**/*.jsonl', recursive=True)"`, true},
		{"-W со значением", "python3 -W ignore - <<'E'\nglob.glob('/home/u/.codex/sessions/*/*/*/*.jsonl')\nE", true},
		{"stdin без дефиса", "python3 <<'E'\nglob.iglob('/home/u/.claude/projects/*/*.jsonl')\nE", true},
		{"here-string", `python3 - <<< "glob.glob('/home/u/.claude/projects/*/*.jsonl')"`, true},
		{"корень в переменной", heredoc("R=os.path.expanduser('~/.claude/projects')\nfor p in sorted(glob.glob(R+'/*/*.jsonl')): pass"), true},
		{"корень в f-строке", heredoc("R='/home/u/.claude/projects'\nglob.glob(f'{R}/*/*.jsonl')"), true},
		{"join", heredoc("glob.glob(os.path.join(H, '.claude', 'projects', '*', '*.jsonl'))"), true},
		{"Path rglob", heredoc("for p in (Path.home() / '.claude/projects').rglob('*.jsonl'): pass"), true},
		{"Path по частям", heredoc("root = Path.home() / '.claude' / 'projects'\nroot.rglob('*.jsonl')"), true},
		{"Path.glob от дома", heredoc("Path.home().glob('.claude/projects/*/*.jsonl')"), true},
		{"rglob codex", heredoc("Path('/home/u/.codex/sessions').rglob('rollout-*.jsonl')"), true},
		{"весь проект", heredoc("glob.glob('/home/u/.claude/projects/-home-u-git-shop-master/*.jsonl')"), true},
		{"субагенты всех сеансов", heredoc("glob.glob('/home/u/.claude/projects/*/*/subagents/agent-*.jsonl')"), true},
		{"tee и запуск", "tee /tmp/a.py <<'E' >/dev/null\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 /tmp/a.py", true},
		{"запись от cwd, запуск", "cd /tmp && cat > a.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 -I /tmp/a.py", true},

		{"запись по полному пути, запуск через переменную", "cat > /tmp/a/x.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\nd=/tmp/a; python3 $d/x.py", true},
		{"запуск от cwd через ./", "cd /tmp; cat > /tmp/a.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 ./a.py", true},
		{"запись от ~, запуск по полному пути", "cat > ~/x/a.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 /home/u/x/a.py", true},
		{"корень с косой на конце", heredoc("R=os.path.expanduser('~/.claude/projects/')\nglob.glob(R+'*/*.jsonl')"), true},
		{"корень с косой на конце, **", heredoc("R='/home/u/.claude/projects/'\nglob.glob(R+'**/*.jsonl', recursive=True)"), true},
		{"корень с косой на конце, os.sep", heredoc("R='/home/u/.claude/projects'\nglob.glob(R+os.sep+'*/*.jsonl')"), true},
		{"корень с косой на конце, f-строка", heredoc("R='/home/u/.claude/projects/'\nglob.glob(f'{R}*/*.jsonl')"), true},
		{"дом по частям", heredoc("glob.glob('/home/'+u+'/.claude/projects/*/*.jsonl')"), true},
		{"-c с $HOME", `python3 -c "import glob; glob.glob('$HOME/.claude/projects/*/*.jsonl')"`, true},
		{"-c с $HOME и экранированными кавычками", `python3 -c "import glob; glob.glob(\"$HOME/.claude/projects/*/*.jsonl\")"`, true},
		{"here-string с $HOME", `python3 - <<< "glob.glob('$HOME/.claude/projects/*/*.jsonl')"`, true},
		{"шаблон в переменной", heredoc("pat='/home/u/.claude/projects/*/*.jsonl'\nglob.glob(pat)"), true},
		{"шаблон в переменной, expanduser", heredoc("pat='~/.claude/projects/*/*.jsonl'\nglob.glob(os.path.expanduser(pat))"), true},
		{"from glob import glob", heredoc("from glob import glob\nglob('/home/u/.claude/projects/*/*.jsonl')"), true},
		{"проект из переменной", heredoc("R='/home/u/.claude/projects'\nglob.glob(f'{R}/{p}/*.jsonl')"), true},
		{"папка проекта отдельной строкой", heredoc("d='/home/u/.claude/projects/-home-u-git-shop-master'\nglob.glob(d+'/*.jsonl')"), true},
		{"класс символов вместо имени", heredoc("glob.glob('/home/u/.claude/projects/*/[a-f]*.jsonl')"), true},
		{"субагенты через **", heredoc("glob.glob('/home/u/.claude/projects/**/subagents/*.jsonl', recursive=True)"), true},

		{"шаблон одного сеанса в переменной", heredoc("pat='/home/u/.claude/projects/*/11111111*.jsonl'\nglob.glob(pat)"), false},
		{"subagents сеанса из переменных", heredoc("R='/home/u/.claude/projects'\nd=os.path.join(R,p,sid)\nglob.glob(d+'/subagents/*.jsonl')"), false},
		{"файл от корня, glob в другой папке", heredoc("R='/home/u/.claude/projects'\nopen(R+'/-x/abc.jsonl')\nglob.glob('out/*.jsonl')"), false},
		{"начало имени сеанса из переменной", heredoc("R='/home/u/.claude/projects'\nos.chdir(R+'/-x')\nglob.glob(sid+'*.jsonl')"), false},
		{"временный дом по частям", heredoc("glob.glob(os.path.join('/tmp/stand/.claude','projects','*','*.jsonl'))\nglob.glob(R+'/*/*.jsonl')"), false},
		{"временный дом", heredoc("glob.glob('/tmp/stand/.claude/projects/*/*.jsonl')"), false},
		{"запуск одноимённого файла", "cat > /tmp/a/run.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 /tmp/b/run.py", false},
		{"один названный файл", heredoc("for l in open('/home/u/.claude/projects/-home-u-git-shop-master/22222222-29ee.jsonl'): pass"), false},
		{"один файл и чужой glob", heredoc("open('/home/u/.claude/projects/-home-u-git-shop-master/22222222.jsonl')\nglob.glob('/proc/1/task/*')"), false},
		{"один сеанс по началу имени", heredoc("f=glob.glob('/home/u/.claude/projects/-home-u-git-billing/11111111*.jsonl')[0]"), false},
		{"один сеанс в любом проекте", heredoc("glob.glob('/home/u/.claude/projects/*/11111111*.jsonl')"), false},
		{"имя сеанса из переменной", heredoc("R='/home/u/.claude/projects'\nglob.glob(R+'/*/'+sid+'.jsonl')"), false},
		{"имя сеанса в f-строке", heredoc("glob.glob(f'/home/u/.claude/projects/*/{sid}*.jsonl')"), false},
		{"всё внутри одного сеанса", heredoc("glob.glob('/home/u/.claude/projects/-home-u-git-billing/11111111*/**/*.jsonl',recursive=True)"), false},
		{"subagents одного сеанса", heredoc("b='/home/u/.claude/projects/-home-u-git-shop-master/22222222'\nglob.glob(b+'/subagents/*.jsonl')"), false},
		{"один день codex", heredoc("glob.glob('/home/u/.codex/sessions/2026/12/18/*.jsonl')"), false},
		{"список проектов", heredoc("glob.glob('/home/u/.claude/projects/*')"), false},
		{"корень рядом, glob по репо", heredoc("h='/home/u/.claude/projects'\nglob.glob(home+'/git/*')\nPath('docs').rglob('*.md')"), false},
		{"glob в комментарии", heredoc("# glob.glob('/home/u/.claude/projects/*/*.jsonl')\nprint(1)"), false},
		{"запись без запуска", "cat > /tmp/a.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 -m py_compile /tmp/a.py", false},
		{"запуск другого файла", "cat > /tmp/a.py <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE\npython3 /tmp/b.py", false},
		{"не python", "cat <<'E'\nglob.glob('/home/u/.claude/projects/*/*.jsonl')\nE", false},
		{"скрипт не в команде", "python3 /home/u/scan.py", false},
		{"незакрытая скобка", heredoc("glob.glob('/home/u/git/*'"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			walk, err := WideSearch(c.command, "/tmp", home, testCodexRoots)
			if err != nil {
				t.Fatal(err)
			}
			if (walk != "") != c.wide {
				t.Errorf("walk=%q, want wide=%v", walk, c.wide)
			}
		})
	}
}
