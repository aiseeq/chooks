package tools

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aiseeq/akit/shellcmd"
)

// TestRmGuardSources какой источник вызовов rm отказывает: прежний разбор
// (main), akit shellcmd или оба. Отказ — если отказывает любой
func TestRmGuardSources(t *testing.T) {
	const proj = "/home/u/lab/proj"
	for _, tc := range []struct {
		command, source string
	}{
		{`rm -f build/x.o`, ""},
		{`rm -rf "$NOPE"/*`, "both"},
		{`sudo -u root rm -rf "$NOPE"/*`, "both"},
		{`rm -rf .`, "both"},
		{`cd /tmp && rm -f x/*`, "both"},
		// shellcmd находит rm, которого прежний разбор не видит
		{`taskset -c 1 rm -rf "$NOPE"/*`, "shellcmd"},
		{`chrt -i 0 rm -rf .`, "shellcmd"},
		{`x=$(rm -rf .)`, "shellcmd"},
		// вызовы из вложенного скрипта и не на этой машине shellcmd-источник
		// не судит: их судит только прежний разбор, как на main
		{"bash <<'EOF'\nrm -rf $NOPE/*\nEOF", ""},
		{`echo 'rm -rf "$NOPE"/*' | bash`, ""},
		{`bash -c 'rm -rf .'`, ""},
		{"bash <<'EOF'\nrm -rf .\nEOF", ""},
		{`eval rm -rf .`, ""},
		{`trap 'rm -rf .' EXIT`, ""},
		{`watch -n 5 'rm -f $LOGDIR/*.tmp'`, ""},
		{`script -q -c 'rm -rf $OUT/*' /dev/null`, ""},
		{`find . -exec sh -c 'rm -rf "$1"/*' _ {} \;`, ""},
		{`ssh host "rm -rf $NOPE/"`, ""},
		{`kubectl exec pod -- rm -rf $CACHE/*`, ""},
		{`docker exec ctr sh -c "rm -rf $APP_TMP/*"`, ""},
		{`sh -c "rm -rf $NOPE/*"`, "main"},
		{`bash -c 'cd $HOME && rm -rf ./*'`, "main"},
		// обёртки верхнего уровня shellcmd-источник судит
		{`nohup rm -rf . &`, "both"},
		{`setsid -f rm -rf .`, "both"},
		{`busybox rm -rf .`, "both"},
		{`sudo -u root env A=1 nice timeout 5 flock /tmp/l rm -rf "$NOPE"/*`, "shellcmd"},
		{`find . -name x -exec rm -rf . +`, "shellcmd"},
		// ошибка вложенного скрипта: найденные вызовы всё равно судятся
		{`bash -c 'if'; rm -rf "$NOPE"/*`, "both"},
		// прежний разбор снимает обёртку без учёта регистра и \: команда SUDO
		// есть только как функция или псевдоним, shellcmd её не раскрывает
		{`SUDO rm -rf .`, "main"},
		{`TIME() { shift; "$@"; }; cd /tmp && TIME -- rm -f x/*`, "main"},
		// ради этих форм прежний разбор жив: rm исполняется, shellcmd его не
		// видит (тикет akit): time --, переменная или подстановка в слове
		// команды или обёртки, перенаправление перед time, env -P (BSD)
		{`time -- rm -rf .`, "main"},
		{`time -p -- rm -rf "$NOPE"/*`, "main"},
		{`sudo $FLAGS rm -rf "$NOPE"/*`, "main"},
		{`$SUDO rm -rf .`, "main"},
		{`$(echo sudo) rm -rf .`, "main"},
		{`>/dev/null time rm -rf .`, "main"},
		{`env -P /bin rm -rf .`, "main"},
		// глоб после cd за sudo, xargs, find -exec Claude Code не проверяет
		{`cd /tmp && sudo rm -f x/*`, ""},
		{`cd /tmp && find . -exec rm -f x/* \;`, ""},
		// исключение Claude Code для cd ./X && rm: shellcmd берёт место вызова
		// из разбора команды
		{`cd ./build && rm -f cache/*`, ""},
		// аргументы sh -c задают $1, без них он пуст; в eval $1 — параметр
		// самой команды Bash, пустой
		{`find . -exec sh -c 'rm -rf "$1"/' _ {} \;`, ""},
		{`bash -c 'rm -rf "$1"/' _ x`, ""},
		{`bash -c 'rm -rf "$1"/'`, "main"},
		{`eval 'rm -rf "$1"/'`, "main"},
		// rm в строке не исполняется
		{`git commit -m "rm -rf ."`, ""},
		{`node -e "rm -rf ."`, ""},
		// shellcmd не разобрал команду — решает прежний разбор
		{`rm -rf "$NOPE"/*; fi`, "main"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			s, err := newRmGuard(t).rmReasons(tc.command, proj)
			if err != nil {
				t.Fatalf("rmReasons: %v", err)
			}
			if got := s.label(); got != tc.source {
				t.Errorf("источник отказа %q, ждали %q (main %v, shellcmd %v)", got, tc.source, s.main, s.shellcmd)
			}
			if deny := !validateRmWith(t, newRmGuard(t), tc.command, proj).IsValid; deny != (tc.source != "") {
				t.Errorf("отказ %v при источнике %q", deny, tc.source)
			}
		})
	}
}

// TestRmGuardShellcmdErr ошибка shellcmd: нет вызовов — не сбой; ошибка
// вложенного скрипта — найденные вызовы судятся; ошибка внешнего разбора —
// решает прежний разбор
func TestRmGuardShellcmdErr(t *testing.T) {
	for _, tc := range []struct {
		command      string
		err, partial bool
	}{
		{`# rm -rf later`, false, false},
		{`bash -c 'if'; rm -rf "$NOPE"/*`, true, true},
		{`rm -rf "$NOPE"/*; fi`, true, false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			s, err := newRmGuard(t).rmReasons(tc.command, "/home/u/lab/proj")
			if err != nil {
				t.Fatalf("rmReasons: %v", err)
			}
			var nested *shellcmd.NestedError
			if got := s.shellcmdErr != nil; got != tc.err {
				t.Errorf("ошибка shellcmd %v, ждали %v", s.shellcmdErr, tc.err)
			}
			if got := errors.As(s.shellcmdErr, &nested); got != tc.partial {
				t.Errorf("ошибка вложенного скрипта %v, ждали %v (%v)", got, tc.partial, s.shellcmdErr)
			}
		})
	}
}

// TestRmGuardReviewSynthetic правдоподобные команды ревью r9, r10 и приёмки r11: вердикт
// по пробе в bash 5.3 с подставным rm и по форме без обёртки (testdata, why —
// откуда команда и почему вердикт расходится с пробой или первым вариантом;
// «вложенный — прежний разбор» — вызов из вложенного скрипта, вердикт main)
func TestRmGuardReviewSynthetic(t *testing.T) {
	const proj = "/home/u/git/chooks"
	for k, v := range map[string]string{"PWD": proj, "CLAUDE_PROJECT_DIR": proj, "CLAUDE_PID": "4242"} {
		old, had := rmGuardEnv[k]
		rmGuardEnv[k] = v
		t.Cleanup(func() {
			if had {
				rmGuardEnv[k] = old
			} else {
				delete(rmGuardEnv, k)
			}
		})
	}
	tool := newRmGuard(t)
	tool.addDirs = func(string) ([]string, error) { return nil, nil }
	for _, file := range []string{"testdata/rm_guard_review_r9.jsonl", "testdata/rm_guard_review_r10.jsonl", "testdata/rm_guard_review_r11.jsonl"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var tc struct {
				Cmd  string `json:"cmd"`
				Deny bool   `json:"deny"`
				Why  string `json:"why"`
			}
			if err := json.Unmarshal([]byte(line), &tc); err != nil {
				t.Fatalf("%s:%d: %v", file, i+1, err)
			}
			if r := validateRmWith(t, tool, tc.Cmd, proj); !r.IsValid != tc.Deny {
				t.Errorf("%s:%d %q: отказ %v, ждали %v (%s) %q", file, i+1, tc.Cmd, !r.IsValid, tc.Deny, tc.Why, r.Suggestions)
			}
		}
	}
}

// TestRmGuardShellcmdCallWords слова вызова: из разбора команды по Offset,
// из текста вызова для строк eval и sh -c
func TestRmGuardShellcmdCallWords(t *testing.T) {
	for _, tc := range []struct {
		command, want string
	}{
		{`sudo -u root rm -rf "$D"/* 2>/dev/null; echo`, `rm -rf "$D"/* 2> /dev/null`},
		{`find . -exec rm -rf {} \;`, `rm -rf {}`},
		{`echo é; xargs rm -f a`, `rm -f a`},
		{`eval "rm -rf $X/"`, `rm -rf $X/`},
		{`bash -c 'rm -f "$X"/*'`, `rm -f "$X"/*`},
		{`echo "$(rm -rf $X/)"`, `rm -rf $X/`},
	} {
		t.Run(tc.command, func(t *testing.T) {
			if got := shellcmdRmWords(t, tc.command); got != tc.want {
				t.Errorf("слова вызова %q, ждали %q", got, tc.want)
			}
		})
	}
}

// shellcmdRmWords текст слов первого вызова rm, который нашёл shellcmd
func shellcmdRmWords(t *testing.T, command string) string {
	t.Helper()
	calls, err := shellcmd.Calls(command)
	if err != nil {
		t.Fatalf("shellcmd.Calls: %v", err)
	}
	script := &shScript{}
	parseShell(command, false, script)
	cmds := withInlineScripts(script.cmds)
	for _, c := range calls {
		if c.Name != "rm" {
			continue
		}
		words, _ := callCommandWords(command, cmds, &c)
		parts := make([]string, 0, len(words))
		for _, w := range words {
			parts = append(parts, w.text)
		}
		return strings.Join(parts, " ")
	}
	t.Fatalf("shellcmd не нашёл rm в %q", command)
	return ""
}
