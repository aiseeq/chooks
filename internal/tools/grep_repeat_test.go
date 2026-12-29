package tools

import (
	"errors"
	"strings"
	"testing"
)

func codexRoots() ([]string, error) { return testCodexRoots, nil }

// Отказ на grep с длинным повтором. Команды повторяют по форме живые
// случаи с пиком больше 0,5 ГБ
func TestLongGrepRepeat(t *testing.T) {
	const home = "/home/u"
	const session = home + "/.claude/projects/-home-u-git-demo/0b0c.jsonl"
	for name, c := range map[string]struct {
		command                   string
		denied, transcript, basic bool
	}{
		"без -E, транскрипт":       {`grep -o '"command":"[^"]\{0,1500\}' ` + session, true, true, true},
		"транскрипт через ~":       {`grep -o 'tr.events[^"]\{0,900\}' ~/.claude/projects/-home-u-git-demo/*.jsonl | head -3`, true, true, true},
		"транскрипт после cd":      {`cd ~/.codex/sessions/2026 && grep -oE 'x.{0,900}' a.jsonl`, true, true, false},
		"-oE":                      {`grep -oE '"text":"[^"]{200,1500}' att1.jsonl`, true, false, false},
		"двойные кавычки":          {`grep -o "\"text\":\"[^\"]\{0,800\}" att2.jsonl`, true, false, true},
		"повторы вместе":           {`grep -rnoiE '.{0,200}слово.{0,250}' docs/a docs/b.md`, true, false, false},
		"ветки с длинным повтором": {`grep -oE '^.{0,120}|.{0,500}(08\.12|PROJ-1).{0,500}' f`, true, false, false},
		"egrep":               {`egrep -o 'x.{0,900}' f`, true, false, false},
		"-e":                  {`grep -nEio -e '.{0,150}a.{0,300}' -e b f`, true, false, false},
		"-e в связке":         {`grep -oe 'x.\{0,900\}' f`, true, false, true},
		"--regexp=":           {`grep --extended-regexp --only-matching --regexp='x.{0,900}' f`, true, false, false},
		"после --":            {`grep -oE -- '-x.{0,900}' f`, true, false, false},
		"из конвейера":        {`curl -s https://example.com | grep -o 'id="a".\{0,3000\}'`, true, false, true},
		"в подстановке":       {`x=$(grep -m1 -oE 'a.{0,900}' f); echo "$x"`, true, false, false},
		"ровно порог":         {`grep -oE '.{0,200}x.{0,200}' f`, true, false, false},
		"{,m}":                {`grep -oE 'x.{,900}' f`, true, false, false},
		"точное число и {n,}": {`grep -oE '.{700}x.{700}y{900,}' f`, false, false, false},
		"чуть ниже порога":    {`grep -oE '.{0,200}x.{0,199}' f`, false, false, false},
		"короткий повтор":     {`grep -oE '[0-9a-f]{8}:[0-9]{1,6}.{0,80}' f`, false, false, false},
		"-P":                  {`grep -oP 'x.{0,1500}' f`, false, false, false},
		"-F":                  {`grep -F 'x.{0,1500}' f`, false, false, false},
		"fgrep":               {`fgrep 'x.{0,1500}' f`, false, false, false},
		"последний ключ сильнее": {`grep -E -F 'x.{0,1500}' f`, false, false, false},
		"rg":       {`rg -o 'x.{0,1500}' f`, false, false, false},
		"git grep": {`git grep -E 'x.{0,1500}'`, false, false, false},
		"скобки без -E — буквальные":      {`grep -o 'x.{0,1500}' f`, false, false, false},
		"экранированные с -E":             {`grep -oE 'x.\{0,1500\}' f`, false, false, false},
		"\\\\{ без -E — буквальная черта": {`grep -o 'x\\{0,1500\\}' f`, false, false, false},
		"текст чужой команды":             {`echo "grep -oE 'x.{0,1500}' f"`, false, false, false},
		"текст письма":                    {`tk note a-1 'замени grep -o "x.\{0,1500\}" на rg'`, false, false, false},
		"повтор в имени файла":            {`grep -E x 'f{0,1500}'`, false, false, false},
		"файл с шаблонами":                {`grep -E -f 'p{0,1500}' f`, false, false, false},
		"транскрипт в переменной":         {`J=~/.claude/projects/-home-u-git-demo/a.jsonl; grep -oE 'mut [^"]{0,400}' $J | tail -4`, true, true, false},
		"транскрипт по конвейеру":         {`tail -n 400 ` + session + ` | grep -o 'SELECT[^"]\{0,600\}'`, true, true, true},
		"связка с -m и числом":            {`grep -om1 'x.\{0,900\}' f`, true, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := LongGrepRepeat(c.command, home+"/git/demo", codexRoots)
			if err != nil {
				t.Fatal(err)
			}
			if (got != "") != c.denied || strings.Contains(got, "`tl ") != c.transcript || strings.Contains(got, "`\\{ \\} \\( \\) \\| \\+ \\?` пиши без обратной косой") != c.basic {
				t.Errorf("отказ %q", got)
			}
			if c.denied && !strings.Contains(got, "`rg --no-mmap --dfa-size-limit 10M -o '<шаблон>' файл`") {
				t.Errorf("нет готовой замены: %q", got)
			}
		})
	}
}

// Агент стоит в каталоге транскриптов: в команде остаётся одно имя файла
func TestLongGrepRepeatInTranscriptDir(t *testing.T) {
	got, err := LongGrepRepeat(`grep -oE 'x.{0,900}' a.jsonl`, "/home/u/.claude/projects/-home-u-git-demo", codexRoots)
	if err != nil || !strings.Contains(got, "`tl ") {
		t.Errorf("отказ %q, ошибка %v", got, err)
	}
}

// Список папок Codex не прочитан: отказ остаётся, ошибка видна вызывающему
func TestLongGrepRepeatWithoutCodexRoots(t *testing.T) {
	failed := errors.New("список не прочитан")
	got, err := LongGrepRepeat(`grep -oE 'x.{0,900}' a.txt`, "/repo", func() ([]string, error) { return nil, failed })
	if got == "" || !errors.Is(err, failed) {
		t.Errorf("отказ %q, ошибка %v", got, err)
	}
}
