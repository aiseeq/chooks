package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

func newJiraStyleTool(t *testing.T) *JiraStyleTool {
	t.Helper()
	tool, err := NewJiraStyleTool(core.ToolConfig{Enabled: true}, testLogger(t))
	if err != nil {
		t.Fatalf("NewJiraStyleTool: %v", err)
	}
	return tool
}

func validateJiraCommand(t *testing.T, command string) *core.ValidationResult {
	t.Helper()
	return validateJiraCommandIn(t, "", command)
}

// validateJiraCommandIn проверяет команду, запущенную в каталоге cwd
func validateJiraCommandIn(t *testing.T, cwd, command string) *core.ValidationResult {
	t.Helper()
	result, err := newJiraStyleTool(t).ValidateTool(gitGuardTestContext(t), &core.ToolInput{
		ToolName: "Bash",
		Command:  command,
		CWD:      cwd,
	})
	if err != nil {
		t.Fatalf("ValidateTool: %v", err)
	}
	return result
}

func TestJiraStyleBlocksEmDashInInlinePayload(t *testing.T) {
	result := validateJiraCommand(t,
		`curl -s -X POST --data-binary '{"body":"Готово — выкачено"}' "$JIRA_BASE_URL/rest/api/3/issue/PROJ-123/comment"`)
	if result.IsValid {
		t.Fatal("длинное тире в теле комментария должно блокироваться")
	}
}

func TestJiraStyleBlocksEscapedEmDash(t *testing.T) {
	result := validateJiraCommand(t,
		`curl -X PUT -d '{"text":"a — b"}' https://x.atlassian.net/rest/api/3/issue/PROJ-1/comment/42`)
	if result.IsValid {
		t.Fatal("длинное тире в escape-форме должно блокироваться")
	}
}

func TestJiraStyleBlocksMarkdownInPayloadFile(t *testing.T) {
	payload := filepath.Join(t.TempDir(), "comment.json")
	if err := os.WriteFile(payload, []byte(`{"body":"**Итог:** сделано"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result := validateJiraCommand(t,
		`curl -s -X POST --data-binary @`+payload+` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-123/comment"`)
	if result.IsValid {
		t.Fatal("markdown в файле с телом комментария должен блокироваться")
	}
}

func TestJiraStyleAllowsPlainComment(t *testing.T) {
	result := validateJiraCommand(t,
		`curl -s -X POST --data-binary '{"body":"Выкачено на UAT, версия 2.0.123"}' "$JIRA_BASE_URL/rest/api/3/issue/PROJ-123/comment"`)
	if !result.IsValid {
		t.Fatalf("обычный комментарий не должен блокироваться: %+v", result.Violations)
	}
}

func TestJiraStyleIgnoresNonCommentRequests(t *testing.T) {
	result := validateJiraCommand(t,
		`echo "тире — в обычной команде" && curl "$JIRA_BASE_URL/rest/api/3/issue/PROJ-123?fields=summary"`)
	if !result.IsValid {
		t.Fatal("команда без комментария в Jira не должна блокироваться")
	}
}

func TestJiraStyleIgnoresReadingComments(t *testing.T) {
	result := validateJiraCommand(t,
		`curl -s "$JIRA_BASE_URL/rest/api/3/issue/PROJ-123/comment" | python3 render.py # — сверка`)
	if result.IsValid {
		return
	}
	// GET за комментариями не содержит тела, но тире в остальной команде не повод блокировать чтение
	t.Fatal("чтение комментариев не должно блокироваться")
}

// jiraComment собирает команду, постящую комментарий с телом в формате
// Jira REST v2 ({"body": "..."}): текст экранируется как JSON-строка
func jiraComment(t *testing.T, text string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"body": text})
	if err != nil {
		t.Fatal(err)
	}
	return `curl -s -X POST --data-binary '` + string(body) + `' "$JIRA_BASE_URL/rest/api/2/issue/PROJ-7/comment"`
}

// jiraCommentFile пишет тело комментария в файл и собирает команду, которая
// его отправляет
func jiraCommentFile(t *testing.T, adf string) string {
	t.Helper()
	payload := filepath.Join(t.TempDir(), "comment.json")
	if err := os.WriteFile(payload, []byte(adf), 0o600); err != nil {
		t.Fatal(err)
	}
	return `curl -s -X POST --data-binary @` + payload + ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-7/comment"`
}

func TestJiraStyleBlocksFormViolations(t *testing.T) {
	cases := map[string]string{
		"ёлочки":                    `В карточке «Итог за день» теперь сумма без комиссии`,
		"лапки":                     `Статус “в обработке” больше не залипает`,
		"немецкие кавычки":          `Кнопка „Выгрузить“ появилась у всех ролей`,
		"X, а не Y":                 `Повторный прогон перезаписывает запись, а не копит версии`,
		"X, а не только Y":          `Вкладка открыта всем ролям, а не только админу`,
		"это не X, а Y":             `Это не ошибка расчёта, а реальная просадка стратегии`,
		"не из X, а из Y":           `Форма берёт варианты не из зашитого списка, а из ответа провайдера`,
		"приветствие":               `Привет, выкатил на UAT, можно проверять`,
		"приветствие после имени":   `@Иван Петров привет. Фид ордеров теперь идёт с прода`,
		"добрый день":               `Добрый день! Отчёт за вчера пересчитан`,
		"здравствуйте":              `Здравствуйте, ключ перевыпущен`,
		"числительное":              `Осталось три расхождения в журнале`,
		"числительное с заглавной":  `Две причины занижения закрыты`,
		"числительное в падеже":     `Из двух операций у нас нет только одной`,
		"десяток":                   `Прогон занимает двадцать секунд`,
		"числительное творительный": `Отчёт собирается тремя запросами`,
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if result := validateJiraCommand(t, jiraComment(t, text)); result.IsValid {
				t.Fatalf("должно блокироваться: %s", text)
			}
		})
	}
}

func TestJiraStyleBlocksEscapedCyrillicInADF(t *testing.T) {
	// {"type":"text","text":"Две причины закрыты"}, записанный json.dumps
	// без ensure_ascii=False: кириллица уходит в \uXXXX
	adf := `{"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[` +
		`{"type":"text","text":"Две причины закрыты"}]}]}}`
	if result := validateJiraCommand(t, jiraCommentFile(t, adf)); result.IsValid {
		t.Fatal("числительное прописью в escape-форме должно блокироваться")
	}
}

func TestJiraStyleBlocksGreetingAfterMentionNode(t *testing.T) {
	adf := `{"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[` +
		`{"type":"mention","attrs":{"id":"acc-1","text":"@Иван Петров"}},` +
		`{"type":"text","text":" привет, напомню про задачу"}]}]}}`
	if result := validateJiraCommand(t, jiraCommentFile(t, adf)); result.IsValid {
		t.Fatal("приветствие после упоминания должно блокироваться")
	}
}

func TestJiraStyleNamesWhatToReplace(t *testing.T) {
	result := validateJiraCommand(t, jiraComment(t, `Две причины закрыты, а не одна`))
	joined := strings.Join(result.Suggestions, "\n")
	for _, want := range []string{"Две причины", ", а не "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("подсказка должна называть фрагмент %q: %s", want, joined)
		}
	}
}

// Похожие на нарушения, но допустимые тексты: переписаны с ложных
// срабатываний на реальных комментариях
func TestJiraStyleAllowsLookalikes(t *testing.T) {
	cases := map[string]string{
		"не X, а связка предложений":   `Строка без хэша сопоставиться не может по построению, а нулевая расходы не двигает`,
		"это не глагол, а связка":      `Клиент получает 499, в алерты это не попадает, а настоящий сбой виден как раньше`,
		"не X, а без предлога":         `Поле не пускает дальше недели, а запрос за окном получает отказ`,
		"не из X, а связка":            `Конвертер не возьмёт строку из реестра, а остальные посчитает как обычно`,
		"не в X, а другой предлог":     `Платёж не уходит в обход настроек, а по лимиту отклоняется`,
		"числительное перед союзом":    `Причин было три, и все закрыты`,
		"числительное перед предлогом": `Проверил три из них`,
		"слова с числом внутри":        `Опять просто дважды семинар пятиминутный двадцатый`,
		"цифры":                     `Осталось 3 расхождения, прогон за 20 секунд`,
		"привет не в начале":        `Коллеги из поддержки передали привет, фикс им подошёл`,
		"формат суммы в интерфейсе": `Сумма показана в валюте депозита, например 10,50 EUR`,
		"прямые кавычки":            `Статус "в обработке" больше не залипает`,
		"дефис":                     `Готово - выкачено на UAT`,
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if result := validateJiraCommand(t, jiraComment(t, text)); !result.IsValid {
				t.Fatalf("не должно блокироваться: %s: %v", text, result.Suggestions)
			}
		})
	}
}

// Команды отправки, в которых маркер стоит в коде рядом с телом, а не в
// тексте комментария: своя проверка перед отправкой, комментарий shell или
// Python, старый текст в замене sed. Сутью переписаны с ложных блокировок
// 09-10.2026
func TestJiraStyleAllowsMarkersInCode(t *testing.T) {
	const send = `curl -s -o /dev/null -w "%{http_code}\n" -u "$JIRA_EMAIL:$JIRA_API_TOKEN" -X POST ` +
		`-H "Content-Type: application/json" --data-binary @$S/c.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"`
	const generator = `python3 - > $S/c.json <<'PY'
import json
def para(t): return {"type":"paragraph","content":[{"type":"text","text":t}]}
print(json.dumps({"body":{"type":"doc","version":1,"content":[para("Сверка снова сходится, допуск 0.1%")]}}))
PY
`
	cases := map[string]string{
		"grep тире в двойных кавычках": generator + `grep -c "—" $S/c.json; ` + send,
		"grep набора символов":         generator + `grep -l '—\|«\|\*\*' $S/c.json; ` + send,
		"grep -P класса символов":      generator + `grep -n -P '[—–«»“”]' $S/c.json && ` + send,
		"assert в генераторе": `python3 - > $S/c.json <<'PY'
import json
t = "Сверка снова сходится, допуск 0.1%"
assert "—" not in t and "–" not in t and "«" not in t
print(json.dumps({"body": t}))
PY
` + send,
		"python -c с проверкой": generator +
			`python3 -c "import sys;s=open('$S/c.json').read();print('dash' if '—' in s else 'clean')" && ` + send,
		"комментарий в генераторе": `python3 - > $S/c.json <<'PY'
import json
# drop the last "Открыто" heading and append new sections
print(json.dumps({"body": "Сверка снова сходится"}))
PY
` + send,
		"комментарий shell в пакете": "# 1. Онбординг\n" + generator + send,
		"старый текст в замене sed":  `sed -i 's/на все три проекта/на все 3 проекта/' $S/c.json; ` + send,
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			if result := validateJiraCommand(t, command); !result.IsValid {
				t.Fatalf("маркер в коде не должен блокировать отправку: %v", result.Suggestions)
			}
		})
	}
}

// Текст комментария в генераторе той же команды, который строками JSON не
// разобрать: строки Python в одинарных кавычках, многострочный аргумент
// функции shell, новый текст замены sed
func TestJiraStyleBlocksTextInGenerator(t *testing.T) {
	const send = ` curl -s -X POST --data-binary @$S/c.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"`
	cases := map[string]string{
		"строка Python в одинарных кавычках": `python3 - > $S/c.json <<'EOF'
import json
P = lambda t: {"type":"paragraph","content":[{"type":"text","text":t}]}
print(json.dumps({"body":{"type":"doc","version":1,"content":[P('На копии данных десять одновременных запусков отвечают за 4.3 с')]}}))
EOF
` + send,
		"многострочный аргумент shell": `mk() { python3 -c 'import json,sys; print(json.dumps({"body": sys.argv[1]}))' "$1" > $S/c.json; }
mk "Кнопка поддержки на проде с 05.10.
Как проверить: внизу страницы нажать «Написать в поддержку», откроется почта."
` + send,
		"тире в строке генератора": `python3 - > $S/c.json <<'EOF'
import json
print(json.dumps({"body": "в колонке Slippage — статус расчёта"}))
EOF
` + send,
		"новый текст замены sed": `sed -i 's/на все 3 проекта/на все три проекта/' $S/c.json;` + send,
		"заголовок в теле":       jiraComment(t, "# Итог\nВыкачено на UAT"),
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			if result := validateJiraCommand(t, command); result.IsValid {
				t.Fatal("нарушение в тексте комментария должно блокироваться")
			}
		})
	}
}

// Формы отправки комментария: тело в файле видно при любой записи пути
// (-d@f, --json @f, относительный путь от cwd или после cd, $(cat f), вход
// curl из файла или cat), нераскрытый файл - отказ, файл из heredoc этой же
// команды не читается. Команды без вызова curl с адресом комментария и
// признаком записи не проверяются
func TestJiraStyleSendForms(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("bad.json", `{"body":"Готово — выкачено. **Важно**: проверь."}`)
	write("clean.json", `{"body":"Выкатил на stage, проверь вход."}`)
	write("bad.txt", "Готово — выкачено.")
	// Прежнее тело файла, который команда перезаписывает: читать его
	// нельзя, на отправку уйдёт новый текст
	write("stale.json", `{"body":"Готово — выкачено."}`)
	// Тот же файл body.json в двух каталогах: в good чистый, в dir с
	// нарушением. Переменная с прежним значением good и присваиванием dir,
	// значение которого видно только при запуске, должна дать отказ
	good := filepath.Join(dir, "good")
	if err := os.Mkdir(good, 0o700); err != nil {
		t.Fatal(err)
	}
	write("good/body.json", `{"body":"Выкатил на stage, проверь вход."}`)
	write("body.json", `{"body":"Готово — выкачено."}`)
	write("lp.sh", "shopt -s lastpipe\n")
	const (
		auth = `curl -s -u "$JIRA_EMAIL:$JIRA_API_TOKEN" -H 'Content-Type: application/json' `
		url  = ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"`
	)
	bad, clean := filepath.Join(dir, "bad.json"), filepath.Join(dir, "clean.json")
	// ~ bash раскрывает только в начале слова без кавычек и в значении
	// присваивания (S=~/t, S=a:~/t, export S=~/t); в остальных формах это
	// литера, и curl читает каталог «~» от cwd. home.json с нарушением - в
	// домашнем каталоге, lit.json с нарушением - в буквальном dir/~/t: при
	// ошибке в любую сторону хук читает чистый файл и пропускает отправку
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, f := range []struct{ path, body string }{
		{filepath.Join(home, "t", "home.json"), `{"body":"Готово — выкачено."}`},
		{filepath.Join(home, "t", "lit.json"), `{"body":"Выкатил на stage, проверь вход."}`},
		{filepath.Join(dir, "~", "t", "home.json"), `{"body":"Выкатил на stage, проверь вход."}`},
		{filepath.Join(dir, "~", "t", "lit.json"), `{"body":"Готово — выкачено."}`},
		// S=a:~/t: bash раскрывает ~ и после :
		{filepath.Join(dir, "a:"+home, "t", "home.json"), `{"body":"Готово — выкачено."}`},
		// В аргументе раскрывается только начальный ~; второй после : литерален.
		{filepath.Join(home, "q:~", "x", "j.json"), `{"body":"Готово — выкачено."}`},
		{filepath.Join(home, "q:"+home, "x", "j.json"), `{"body":"Выкатил на stage, проверь вход."}`},
		// tee с начальным ~ пишет в HOME, а в кавычках curl читает ./~/x.
		{filepath.Join(home, "x", "j.json"), `{"body":"Выкатил на stage, проверь вход."}`},
		{filepath.Join(dir, "~", "x", "j.json"), `{"body":"Готово — выкачено."}`},
		// S=~:"~/x" и S=~:~/x: раскрыть второй ~ без первого - чистый файл не тот.
		{filepath.Join(dir, "~:"+home, "x", "j.json"), `{"body":"Выкатил на stage, проверь вход."}`},
	} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.path, []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	heredoc := func(path, body string) string {
		return "cat > " + path + " <<'JSON'\n" + body + "\nJSON\n"
	}
	cases := []struct {
		name string
		cwd  string
		cmd  string
		want string // "" - пропуск, иначе тип первого нарушения
	}{
		{"-d @абсолютный", "/", auth + "-X POST -d @" + bad + url, "jira_comment_style"},
		{"-d@ слитно", "/", auth + "-d@" + bad + url, "jira_comment_style"},
		{"--json @", "/", auth + "--json @" + bad + url, "jira_comment_style"},
		{"связка -sSd", "/", `curl -sSd @` + bad + url, "jira_comment_style"},
		{"относительный от cwd", dir, auth + "--data-binary @bad.json" + url, "jira_comment_style"},
		{"cd перед curl", "/", "cd " + dir + " && " + auth + "-d @bad.json" + url, "jira_comment_style"},
		{"$(cat файл)", "/", auth + `-X POST -d "$(cat ` + bad + `)"` + url, "jira_comment_style"},
		{"вход из файла", "/", auth + "-X POST -d @-" + url + " < " + bad, "jira_comment_style"},
		{"cat в конвейере", "/", "cat " + bad + " | " + auth + "-X POST -d @-" + url, "jira_comment_style"},
		{"правка /comment/ID", "/", auth + "--request PUT -d @" + bad + ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/10001"`, "jira_comment_style"},
		{"переменная из команды", "/", "S=" + dir + "; " + auth + "-d @$S/bad.json" + url, "jira_comment_style"},
		{"переменная после отправки", "/", auth + "-d @$S/bad.json" + url + "; S=" + dir, "jira_comment_payload"},
		{"переменная в той же подоболочке", "/", "(S=" + dir + "; " + auth + "-d @$S/bad.json" + url + ")", "jira_comment_style"},
		{"переменная из закрытой подоболочки", "/", "(S=" + dir + "); " + auth + "-d @$S/bad.json" + url, "jira_comment_payload"},
		{"переменная из звена конвейера", "/", "S=" + dir + " | true; " + auth + "-d @$S/bad.json" + url, "jira_comment_payload"},
		{"переменная дописана +=", "/", "S=" + filepath.Dir(dir) + "; S+=/" + filepath.Base(dir) + "; " + auth + "-d @$S/bad.json" + url, "jira_comment_style"},
		{"переменная из тела функции", "/", "f() { S=" + dir + "; }; f; " + auth + "-d @$S/bad.json" + url, "jira_comment_payload"},
		{"вызов функции меняет прежнее значение", "/", "S=" + good + "; f() { S=" + dir + "; }; f; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"элемент массива поверх прежнего", "/", "S=" + good + "; S[0]=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"переменная for поверх прежней", "/", "S=" + good + "; for S in " + dir + "; do :; done; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"read меняет путь", "/", "S=" + good + "; read S <<< " + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"printf -v меняет путь", "/", "S=" + good + "; printf -v S %s " + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"unset удаляет путь", "/", "S=" + good + "; unset S; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"mapfile меняет путь", "/", "S=" + good + "; mapfile -t S <<< " + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"readarray меняет путь", "/", "S=" + good + "; readarray -d '' S <<< " + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"getopts меняет путь", "/", "S=" + good + "; getopts x S -x; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		// Тело функции присваивает S: ссылка вне тела после определения не
		// раскрывается, даже если функция не вызвана (её вызовет alias, trap
		// DEBUG/ERR, mapfile -C или другая функция) - цена правила
		{"функция объявлена, не вызвана", "/", "S=" + good + "; f() { S=" + dir + "; }; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"command f не вызывает функцию", "/", "S=" + good + "; f() { S=" + dir + "; }; command f; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"вызов функции в закрытой подоболочке", "/", "S=" + good + "; f() { S=" + dir + "; }; (f); " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"функция f() ( … ) не меняет S", "/", "S=" + good + "; f() ( S=" + dir + " ); f; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},          // akit v1.90.19: запись в теле функции — S неизвестна во всём скрипте; цена правила
		{"функция меняет S в подоболочке тела", "/", "S=" + good + "; f() { (S=" + dir + "); }; f; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"}, // akit v1.90.19: запись в теле функции — S неизвестна во всём скрипте; цена правила
		{"отправка в другой функции после вызова f", "/", "S=" + good + "; f() { S=" + dir + "; }; g() { " + auth + "-d @$S/body.json" + url + "; }; f; g", "jira_comment_payload"},
		{"alias на функцию", "/", "S=" + good + "; f() { S=" + dir + "; }; alias g=f\ng; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"trap DEBUG на функцию", "/", "S=" + good + "; f() { S=" + dir + "; }; trap f DEBUG; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"trap ERR на функцию", "/", "S=" + good + "; f() { S=" + dir + "; }; trap f ERR; false; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"mapfile -C на функцию", "/", "S=" + good + "; f() { S=" + dir + "; }; mapfile -C f -c 1 A <<< x; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: последнее звено конвейера", "/", "shopt -s lastpipe; S=" + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		// Присваивание в звене конвейера (любом, на любой глубине): ссылка не
		// раскрывается, включён ли lastpipe и где, не выясняется - отказ и без
		// lastpipe, цена правила
		{"без lastpipe звено конвейера закрыто", "/", "S=" + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"отправка в теле функции, присвоено до вызова", "/", "S=" + good + "; g() { " + auth + "-d @$S/body.json" + url + "; }; S=" + dir + "; g", "jira_comment_payload"},
		{"отправка в теле функции, присвоено до определения", "/", "S=" + good + "; g() { " + auth + "-d @$S/body.json" + url + "; }; g", ""},
		{"lastpipe через переменную", "/", "o=lastpipe; shopt -s $o; S=" + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe из подстановки", "/", `shopt -s "$(echo lastpipe)"; S=` + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe через eval переменной", "/", `c='shopt -s lastpipe'; eval "$c"; S=` + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe в теле функции", "/", "f() { shopt -s lastpipe; }; f; S=" + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: звено после отправки", "/", "shopt -s lastpipe; S=" + good + "; " + auth + "-d @$S/body.json" + url + "; true | S=" + dir, "jira_comment_payload"},
		{"lastpipe включён после конвейера", "/", "S=" + good + "; true | S=" + dir + "; shopt -s lastpipe; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe включён в подоболочке", "/", "(shopt -s lastpipe); S=" + good + "; true | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: первое звено", "/", "shopt -s lastpipe; S=" + good + "; S=" + dir + " | true; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: конвейер в подоболочке", "/", "shopt -s lastpipe; S=" + good + "; (true | S=" + dir + "); " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: звено в теле функции до shopt", "/", "S=" + good + "; f() { echo | S=" + dir + "; }; shopt -s lastpipe; f; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe: shopt после звена в цикле", "/", "S=" + good + "; for i in 1 2; do echo | S=" + dir + "; shopt -s lastpipe; done; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe из source", "/", "S=" + good + "; source " + dir + "/lp.sh; echo | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"lastpipe через alias", "/", "S=" + good + "; alias x='shopt -s lastpipe'\nx; echo | S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		// ${ ; } и ${| ; } (bash 5.3) идут в текущей оболочке: присваивание
		// внутри видно после подстановки
		{"присвоено в ${ ; }", "/", "S=" + good + "; x=${ S=" + dir + "; }; " + auth + "-d @$S/body.json" + url, "jira_comment_style"},
		{"присвоено в ${| ; }", "/", "S=" + good + "; x=${| S=" + dir + "; }; " + auth + "-d @$S/body.json" + url, "jira_comment_style"},
		// Here-doc звена или coproc: команда после ; на строке с <<EOF
		// идёт в текущей оболочке, не в звене
		{"here-doc в первом звене, присвоено после ;", "/", "S=" + good + "; cat <<EOF | cat >/dev/null; S=" + dir + "\nx\nEOF\n" + auth + "-d @$S/body.json" + url, "jira_comment_payload"}, // akit v1.90.19: S неизвестна — отказ раньше проверки стиля
		{"here-doc у coproc, присвоено после ;", "/", "S=" + good + "; coproc cat <<EOF; S=" + dir + "\nx\nEOF\n" + auth + "-d @$S/body.json" + url, "jira_comment_payload"},                 // akit v1.90.19: S неизвестна — отказ раньше проверки стиля
		{"here-doc в звене, присвоено после &&", "/", "S=" + good + "; cat <<EOF | cat >/dev/null && S=" + dir + "\nx\nEOF\n" + auth + "-d @$S/body.json" + url, "jira_comment_payload"},     // akit v1.90.19: S неизвестна — отказ раньше проверки стиля
		{"функция присваивает и отправляет, чистый", "/", "f() { S=" + good + "; " + auth + "-d @$S/body.json" + url + "; }; f", "jira_comment_payload"},                                     // akit v1.90.19: запись в теле функции — S неизвестна во всём скрипте; цена правила
		{"функция присваивает и отправляет, плохой", "/", "f() { S=" + dir + "; " + auth + "-d @$S/body.json" + url + "; }; f", "jira_comment_payload"},                                      // akit v1.90.19: S неизвестна — отказ раньше проверки стиля
		{"в теле вызов другой функции между присваиванием и отправкой", "/", "f() { S=" + good + "; g; " + auth + "-d @$S/body.json" + url + "; }; g() { S=" + dir + "; }; f", "jira_comment_payload"},
		{"trap DEBUG на другую функцию, отправка в теле", "/", "f() { S=" + good + "; " + auth + "-d @$S/body.json" + url + "; }; g() { S=" + dir + "; }; trap g DEBUG; f", "jira_comment_payload"},
		{"присвоено в подоболочке тела, вызов той же функции", "/", "S=" + good + "; f() { (S=" + good + "; :); " + auth + "-d @$S/body.json" + url + "; }; S=" + dir + "; f", "jira_comment_payload"},
		// trap f DEBUG перед curl вернул бы good: тело f присваивает S, ссылка
		// после определения не раскрывается и после прямого присваивания
		{"присвоено после вызова функции", "/", "S=" + good + "; f() { S=" + good + "; }; f; S=" + dir + "; " + auth + "-d @$S/body.json" + url, "jira_comment_payload"},
		{"файл переписан после отправки", "/", auth + "-d @" + bad + url + "; " + heredoc(bad, `{"body":"ok"}`), "jira_comment_style"},
		{"адрес в переменной", "/", `U="$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"; ` + auth + "-d @" + bad + ` "$U"`, "jira_comment_style"},
		{"perl -i поверх старого", "/", "perl -pi -e 's/ — / - /' " + dir + "/stale.json && " + auth + "-d @" + dir + "/stale.json" + url, ""},
		{"perl -M без правки на месте", "/", "perl -Mwarnings -ne 'print' " + bad + " && " + auth + "-d @" + bad + url, "jira_comment_style"},
		{"heredoc с нарушением", "/", heredoc(dir+"/new-bad.json", `{"body":"Готово — выкачено"}`) + auth + "-d @" + dir + "/new-bad.json" + url, "jira_comment_style"},
		{"нераскрытая переменная", "/", auth + "-X POST -d @$S/c.json" + url, "jira_comment_payload"},
		{"файла нет", "/", auth + "-X POST -d @" + dir + "/missing.json" + url, "jira_comment_payload"},
		{"относительный без cwd", "", auth + "-d @clean.json" + url, "jira_comment_payload"},
		{"каталог после cd $X", "/", "cd $X && " + auth + "-d @clean.json" + url, "jira_comment_payload"},
		{"правка задачи, не комментария", "/", auth + "-X PUT -d @" + bad + ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1"`, ""},
		{"правка задачи и чтение комментариев", "/", auth + "-X PUT -d @" + bad + ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1"; curl -s` + url, ""},
		{"чтение комментариев", "/", auth + "-X GET" + url + ` | grep -c "Готово — выкачено"`, ""},
		{"запись, затем чтение через --next", "/", auth + `-X POST -d '{"body":"Готово — выкачено"}'` + url + " --next -X GET https://x.example", "jira_comment_style"},
		{"две записи через --next", "/", auth + "-X POST -d @" + clean + url + " --next -X POST -d @" + bad + url, "jira_comment_style"},
		{"grep по адресу", "/", `grep -rn "rest/api/3/issue/PROJ-1/comment" docs/ -X POST # заметка — не отправка`, ""},
		{"echo адреса в файл", "/", `echo 'curl -d @x.json $JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment — пример' > ` + dir + "/note.txt", ""},
		{"чистый файл", "/", auth + "-X POST -d @" + clean + url, ""},
		{"чистый относительный", dir, auth + "-X POST -d @clean.json" + url, ""},
		{"чистый heredoc поверх старого", "/", heredoc(dir+"/stale.json", `{"body":"Выкатил на stage, проверь вход."}`) + auth + "-d @" + dir + "/stale.json" + url, ""},
		{"sed -i поверх старого", "/", "sed -i 's/ — / - /' " + dir + "/stale.json; " + auth + "-d @" + dir + "/stale.json" + url, ""},
		{"jq --rawfile в конвейере", "/", "jq -n --rawfile b " + dir + "/bad.txt '{body:$b}' | " + auth + "-X POST -d @-" + url, "jira_comment_style"},
		{"jq по файлу в конвейере", dir, "jq -c . bad.json | " + auth + "-d @-" + url, "jira_comment_style"},
		{"cat | jq | curl", "/", "cat " + bad + " | jq . | " + auth + "-d @-" + url, "jira_comment_style"},
		{"python с файлом в конвейере", "/", `python3 -c 'import json,sys; print(json.dumps({"body": open(sys.argv[1]).read()}))' ` + dir + "/bad.txt | " + auth + "-d @-" + url, "jira_comment_style"},
		{"jq < файл в конвейере", "/", "jq -c . < " + bad + " | " + auth + "-d @-" + url, "jira_comment_style"},
		{"cat нет файла в конвейере", "/", "cat " + dir + "/missing.json | " + auth + "-d @-" + url, "jira_comment_payload"},
		{"jq без файла-аргумента", "/", "jq -n \"{body:1}\" | " + auth + "-d @-" + url, ""},
		{"< обрывает конвейер", "/", "cat " + bad + " | jq -c . < " + clean + " | " + auth + "-d @-" + url, ""},
		{"чистый jq в конвейере", "/", "jq -c . " + clean + " | " + auth + "-d @-" + url, ""},
		{"--upload-file", "/", auth + "-X POST --upload-file " + bad + url, "jira_comment_style"},
		{"-T на /comment/ID", "/", auth + "-T " + bad + ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/10001"`, "jira_comment_style"},
		{"генератор в конвейере", "/", `printf '{"body":"Выкатил на stage"}' | ` + auth + "-d @-" + url, ""},
		{"--data-urlencode не тело", "/", auth + "--data-urlencode q@" + dir + "/missing.json" + url, ""},
		{"--data-binary=@ через =", dir, auth + "-X POST --data-binary=@bad.json" + url, "jira_comment_style"},
		{"-d @~ - литера", dir, auth + "-d @~/t/lit.json" + url, "jira_comment_style"},
		{`-d @"~"`, dir, auth + `-d @"~/t/lit.json"` + url, "jira_comment_style"},
		{"--data-binary=@~ - литера", dir, auth + "-X POST --data-binary=@~/t/lit.json" + url, "jira_comment_style"},
		{"-T ~ - домашний", dir, auth + "-T ~/t/home.json" + url, "jira_comment_style"},
		{`-T "~" - литера`, dir, auth + `-T "~/t/lit.json"` + url, "jira_comment_style"},
		{"-T~ слитно - литера", dir, auth + "-T~/t/lit.json" + url, "jira_comment_style"},
		{"--upload-file ~ - домашний", dir, auth + "--upload-file ~/t/home.json" + url, "jira_comment_style"},
		{"--upload-file '~' - литера", dir, auth + "--upload-file '~/t/lit.json'" + url, "jira_comment_style"},
		{"S=~ - домашний", dir, "S=~/t; " + auth + "-d @$S/home.json" + url, "jira_comment_style"},
		{`S="~" - литера`, dir, `S="~/t"; ` + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{"S='~' - литера", dir, "S='~/t'; " + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{`S=\~ - литера`, dir, `S=\~/t; ` + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{`S=~"/t" - литера`, dir, `S=~"/t"; ` + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{"S=a:~ - домашний после :", dir, "S=a:~/t; " + auth + "-d @$S/home.json" + url, "jira_comment_style"},
		{"аргумент: раскрыть только ведущую тильду", dir, auth + "-T ~/q:~/x/j.json" + url, "jira_comment_style"},
		{"присваивание с неясной тильдой", dir, `S=~/q:"~/x"; ` + auth + "-d @$S/j.json" + url, "jira_comment_payload"},
		{"присваивание ~: с тильдой в кавычках - неясно", dir, `S=~:"~/x"; ` + auth + "-d @$S/j.json" + url, "jira_comment_payload"},
		{"присваивание ~:~ - неясно", dir, "S=~:~/x; " + auth + "-d @$S/j.json" + url, "jira_comment_payload"},
		{"tee пишет в путь с ведущей тильдой", dir, `printf '{"body":"Выкатил на stage, проверь вход."}' | tee ~/x/new.json >/dev/null && ` + auth + "-T ~/x/new.json" + url, ""},
		{"tee HOME не маскирует литерал в curl", dir, `printf '{"body":"ok"}' | tee ~/x/j.json >/dev/null && ` + auth + `-T "~/x/j.json"` + url, "jira_comment_style"},
		{"export S=~ - домашний", dir, "export S=~/t; " + auth + "-d @$S/home.json" + url, "jira_comment_style"},
		{`export S="~" - литера`, dir, `export S="~/t"; ` + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{`~ из значения переменной - литера`, dir, `H="~"; S=$H/t; ` + auth + "-d @$S/lit.json" + url, "jira_comment_style"},
		{"< ~ - домашний", dir, auth + "-d @-" + url + " < ~/t/home.json", "jira_comment_style"},
		{`< "~" - литера`, dir, auth + "-d @-" + url + ` < "~/t/lit.json"`, "jira_comment_style"},
		{`cat "~" | curl - литера`, dir, `cat "~/t/lit.json" | ` + auth + "-d @-" + url, "jira_comment_style"},
		{`$(cat "~") - литера`, dir, auth + `-X POST -d "$(cat "~/t/lit.json")"` + url, "jira_comment_style"},
		{"cd ~ - домашний", dir, "cd ~/t && " + auth + "-d @home.json" + url, "jira_comment_style"},
		{`cd "~" - литера`, dir, `cd "~/t" && ` + auth + "-d @lit.json" + url, "jira_comment_style"},
		{"> ~ пишет домашний, @~ читает литеру", dir, heredoc("~/t/lit.json", `{"body":"ok"}`) + auth + "-d @~/t/lit.json" + url, "jira_comment_style"},
		{"bash -c, -T ~ - домашний", dir, `bash -c 'curl -s -T ~/t/home.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"'`, "jira_comment_style"},
		{`bash -c, -T "~" - литера`, dir, `bash -c 'curl -s -T "~/t/lit.json" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"'`, "jira_comment_style"},
		{"~user - не раскрыть до запуска", dir, auth + "-T ~root/t/home.json" + url, "jira_comment_payload"},
		{"S=~user - не раскрыть до запуска", dir, "S=~root/t; " + auth + "-d @$S/home.json" + url, "jira_comment_payload"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := validateJiraCommandIn(t, tc.cwd, tc.cmd)
			got := ""
			if !result.IsValid && len(result.Violations) > 0 {
				got = result.Violations[0].Type
			}
			if got != tc.want || result.IsValid != (tc.want == "") {
				t.Fatalf("нарушение %q (пропуск %v), ожидалось %q: %v", got, result.IsValid, tc.want, result.Suggestions)
			}
		})
	}
}

// Нераскрытый файл называется первым сообщением, маркеры видимой части
// тела идут подсказками следом
func TestJiraStyleNamesUnreadablePayloadFirst(t *testing.T) {
	result := validateJiraCommandIn(t, "/",
		`curl -X POST -d @$S/c.json -d '{"body":"Готово — выкачено"}' "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"`)
	if result.IsValid || len(result.Violations) < 2 {
		t.Fatalf("ожидался отказ и по файлу, и по маркеру: %+v", result.Violations)
	}
	if result.Violations[0].Type != "jira_comment_payload" || !strings.Contains(result.Violations[0].Suggestion, "$S/c.json") {
		t.Fatalf("первым должен быть нераскрытый файл: %+v", result.Violations[0])
	}
	if !strings.Contains(strings.Join(result.Suggestions, "\n"), "длинное тире") {
		t.Fatalf("маркер видимой части должен остаться в подсказках: %v", result.Suggestions)
	}
}

// testLogger — логгер для тестов пакета: пишет в stderr, который go test
// показывает только при провале
func testLogger(t *testing.T) core.Logger {
	t.Helper()
	logger, err := core.NewLogger(core.LoggerConfig{Level: "debug"})
	if err != nil {
		t.Fatalf("не удалось создать логгер: %v", err)
	}
	return logger
}

// Правка sub OLD NEW FILE перед отправкой файла: проверяется текст файла
// после правки. Тире только в OLD — пропуск.
// Тире в NEW, в нетронутой части файла или при правке, которая не сработает
// (другое число совпадений, --dry-run) — отказ.
func TestJiraStyleSubEdit(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"edit.json":  `{"body":"Пересмотр — отдельным. Остальное без изменений."}`,
		"part.json":  `{"body":"Пересмотр — отдельным. Второй пункт — с тире."}`,
		"clean.json": `{"body":"Пересмотр отдельным. Остальное без изменений."}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const send = ` && curl -s -X PUT -d @edit.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`
	to := func(file string) string { return strings.Replace(send, "edit.json", file, 1) }
	cases := []struct {
		name  string
		cmd   string
		allow bool
	}{
		{"тире только в OLD", `sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json` + send, true},
		{"-n 1", `sub -n 1 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json` + send, true},
		{"-n2 слитно при одном совпадении", `sub -n2 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json;` + strings.TrimPrefix(send, " &&"), false},
		{"sub после отправки", strings.TrimPrefix(send, " && ") + `; sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json`, false},
		{"путь в известной переменной", `F=edit.json && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' "$F" && curl -s -X PUT -d @"$F" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, true},
		{"тире в NEW", `sub 'Остальное без' 'Остальное — без' clean.json` + to("clean.json"), false},
		{"тот же текст в NEW", `sub 'Пересмотр — отдельным' 'Итог: Пересмотр — отдельным' edit.json` + send, false},
		{"тире в нетронутой части", `sub 'Пересмотр — отдельным' 'Пересмотр отдельным' part.json` + to("part.json"), false},
		{"OLD не найден", `sub 'Нет такого — текста' 'x' edit.json;` + strings.TrimPrefix(send, " &&"), false},
		{"-n 2 при одном совпадении", `sub -n 2 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json;` + strings.TrimPrefix(send, " &&"), false},
		{"--dry-run", `sub --dry-run 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json` + send, false},
		{"NEW вычисляется", `sub 'Пересмотр — отдельным' "$(cat part.json)" edit.json` + send, false},
		{"правка в мёртвой ветке", `false && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json;` + strings.TrimPrefix(send, " &&"), false},
		{"правка в if", `if false; then sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json; fi;` + strings.TrimPrefix(send, " &&"), false},
		{"правка после ||", `true || sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json;` + strings.TrimPrefix(send, " &&"), false},
		{"правка после || в цепочке отправки", `true || sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json` + send, false},
		{"правка в подстановке", `echo "$(false && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json)";` + strings.TrimPrefix(send, " &&"), false},
		{"правка в фоне", `sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json &` + strings.TrimPrefix(send, " &&"), false},
		{"правка во вложенном скрипте", `bash -c "false && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json";` + strings.TrimPrefix(send, " &&"), false},
		{"правка первой строкой", "sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json\n" + strings.TrimPrefix(send, " && "), true},
		{"cd и правка в цепочке", "cd . && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json" + send, true},
		{"чтение в конвейере", "sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.json && jq . edit.json | curl -s -X PUT -d @- \"$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5\"", true},
		{"NEW из переменной", `N=$(cat part.json) && sub 'Остальное без' "$N" clean.json` + to("clean.json"), false},
		{"путь в неизвестной переменной", `sub 'Пересмотр — отдельным' 'Пересмотр отдельным' "$X/edit.json" && curl -s -X PUT -d @"$X/edit.json" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := validateJiraCommandIn(t, dir, tc.cmd)
			if result.IsValid != tc.allow {
				t.Fatalf("IsValid = %v, want %v: %v", result.IsValid, tc.allow, result.Suggestions)
			}
		})
	}
}

// Тело в переменной, присвоенной подстановкой раньше отправки:
// body=$(jq -Rs '{body:.}' f) && curl -d "$body" — файл f читается
func TestJiraStyleBodyVarFile(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"dash.md":   "Готово — выкачено.",
		"clean.md":  "Выкатил на stage, проверь вход.",
		"dash.json": `{"body":"Готово — выкачено."}`,
		"edit.md":   "Пересмотр — отдельным. Остальное без изменений.",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const send = ` && curl -s -X PUT -d "$body" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`
	cases := []struct {
		name  string
		cmd   string
		allow bool
	}{
		{"jq по файлу с тире", `body=$(jq -Rs '{body:.}' dash.md)` + send, false},
		{"jq по чистому файлу", `body=$(jq -Rs '{body:.}' clean.md)` + send, true},
		{"cat файла с тире", `body=$(cat dash.json)` + send, false},
		{"${body}", `body=$(jq -Rs '{body:.}' dash.md) && curl -s -X PUT -d "${body}" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, false},
		{"правка sub перед сборкой", `sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.md && body=$(jq -Rs '{body:.}' edit.md)` + send, true},
		{"правка sub в мёртвой ветке", `false && sub 'Пересмотр — отдельным' 'Пересмотр отдельным' edit.md; body=$(jq -Rs '{body:.}' edit.md)` + send, false},
		// присваивание после && akit не раскрывает (Unknown): вызовы — по месту
		{"cd && body=", `cd . && body=$(jq -Rs '{body:.}' dash.md)` + send, false},
		{"cd && body= с чистым файлом", `cd . && body=$(jq -Rs '{body:.}' clean.md)` + send, true},
		{"путь в переменной", `F=dash.json && body=$(cat "$F")` + send, false},
		{"присваивание в if", `if true; then body=$(cat dash.json); fi;` + strings.TrimPrefix(send, " &&"), false},
		{"вход из файла в подстановке", `body=$(jq -Rs '{body:.}' < dash.md)` + send, false},
		{"echo переменной в curl", `body=$(cat dash.json) && echo "$body" | curl -s -X PUT -d @- "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, false},
		{"jq прямо в -d", `curl -s -X PUT -d "$(jq -Rs '{body:.}' dash.md)" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, false},
		{"jq прямо в -d с чистым файлом", `curl -s -X PUT -d "$(jq -Rs '{body:.}' clean.md)" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, true},
		{"двухступенчатая сборка", `text=$(cat dash.md) && body=$(jq -n --arg b "$text" '{body:$b}')` + send, false},
		{"двухступенчатая сборка прямо в -d", `text=$(cat dash.md) && curl -s -X PUT -d "$(jq -n --arg b "$text" '{body:$b}')" "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`, false},
		{"двухступенчатая сборка с чистым файлом", `text=$(cat clean.md) && body=$(jq -n --arg b "$text" '{body:$b}')` + send, true},
		{"литерал в переменной", `body='{"body":"Выкатил на stage"}'` + send, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := validateJiraCommandIn(t, dir, tc.cmd)
			if result.IsValid != tc.allow {
				t.Fatalf("IsValid = %v, want %v: %v", result.IsValid, tc.allow, result.Suggestions)
			}
		})
	}
}

// Файл генератора по пути через переменную: $HOME раскрывается, нераскрытый
// путь — отказ, а не молчаливый пропуск
func TestJiraStyleGeneratorVarPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for name, body := range map[string]string{"dash.md": "Готово — выкачено.", "clean.md": "Выкатил на stage, проверь вход."} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const url = ` "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment/5"`
	const stdinScript = "\nimport json,sys\nprint(json.dumps({'body': open(sys.argv[1]).read()}))\nE"
	cases := []struct {
		name  string
		cmd   string
		allow bool
	}{
		{"$HOME в jq, тело в переменной", `body=$(jq -Rs '{body:.}' "$HOME/dash.md") && curl -s -X PUT -d "$body"` + url, false},
		{"${HOME} в конвейере", `jq -Rs '{body:.}' "${HOME}/dash.md" | curl -s -X PUT -d @-` + url, false},
		{"$HOME с чистым файлом", `body=$(jq -Rs '{body:.}' "$HOME/clean.md") && curl -s -X PUT -d "$body"` + url, true},
		{"нераскрытый каталог", `dir=$(pwd) && curl -s -X PUT -d "$(jq -Rs '{body:.}' "$dir/clean.md")"` + url, false},
		// HOME из команды, а не настоящий: /nonexistent/dash.md нет, и
		// необязательный аргумент генератора пропускается
		{"HOME присвоен в команде", `HOME=/nonexistent; jq -Rs '{body:.}' "$HOME/dash.md" | curl -s -X PUT -d @-` + url, true},
		// значение HOME после && не известно: настоящий домашний каталог не
		// подставляется, путь не раскрыть
		{"HOME присвоен после &&", `true && HOME=/nonexistent; jq -Rs '{body:.}' "$HOME/clean.md" | curl -s -X PUT -d @-` + url, false},
		{"фильтр jq с переменной и /", `text=$(cat "$HOME/clean.md") && jq -n --arg t "$text" '{body: ($t | split("/") | join(" "))}' | curl -s -X PUT -d @-` + url, true},
		{"--arg с переменной", `x=1 && jq -n --arg b "$x" '{body:$b}' | curl -s -X PUT -d @-` + url, true},
		// значения --arg, фильтр, аргументы printf — не файлы, как бы ни
		// выглядели (регресс bf33ae5, приёмка a2cf871e)
		{"--arg со ссылкой через переменную", `jq -n --arg b "Выкатил" --arg u "$JIRA_BASE_URL/browse/P-1" '{body:($b+" "+$u)}' | curl -s -X PUT -d @-` + url, true},
		{"--arg с версией", `jq -n --arg v "$VERSION.1" '{body:$v}' | curl -s -X PUT -d @-` + url, true},
		{"фильтр $ENV.USER", `jq -n '$ENV.USER' | curl -s -X PUT -d @-` + url, true},
		{"printf со ссылкой", `printf '{"body":"%s"}' "$JIRA_BASE_URL/browse/P-1" | curl -s -X PUT -d @-` + url, true},
		{"путь из подстановки с пробелом", `root=$(git rev-parse --show-toplevel) && body=$(jq -Rs '{body:.}' "$root/dash.md") && curl -s -X PUT -d "$body"` + url, false},
		{"--rawfile через переменную", `dir=$(pwd) && jq -n --rawfile b "$dir/clean.md" '{body:$b}' | curl -s -X PUT -d @-` + url, false},
		{"python3 -c с переменной в коде", `python3 -c "import json; print(json.dumps({'body': 'сборка $BUILD'}))" | curl -s -X PUT -d @-` + url, true},
		// аргументы скрипта python — не файлы, если без расширения (приёмка
		// fe50330)
		{"python3 -c с ключом", `body=$(python3 -c 'import json,sys;print(json.dumps({"body":sys.argv[1]}))' "$KEY") && curl -s -X PUT -d "$body"` + url, true},
		{"python3 скрипт со ссылкой", `python3 -c 'import json,sys;print(json.dumps({"body":sys.argv[1]}))' "$JIRA_BASE_URL/browse/P-1" | curl -s -X PUT -d @-` + url, true},
		{"python3 двухступенчатая с чистым файлом", `text=$(cat "$HOME/clean.md") && body=$(python3 -c 'import json,sys;print(json.dumps({"body":sys.argv[1]}))' "$text") && curl -s -X PUT -d "$body"` + url, true},
		{"python3 двухступенчатая с тире", `text=$(cat "$HOME/dash.md") && body=$(python3 -c 'import json,sys;print(json.dumps({"body":sys.argv[1]}))' "$text") && curl -s -X PUT -d "$body"` + url, false},
		{"python3 -W и файл через переменную", `dir=$(pwd) && python3 -W ignore -c 'import json,sys;print(json.dumps({"body":open(sys.argv[1]).read()}))' "$dir/clean.md" | curl -s -X PUT -d @-` + url, false},
		{"python3 -W и скрипт через переменную", `dir=$(pwd) && python3 -W ignore "$dir/build.py" "$KEY" | curl -s -X PUT -d @-` + url, true},
		{"python3 -c и файл через переменную", `dir=$(pwd) && python3 -c 'import json,sys; print(json.dumps({"body": open(sys.argv[1]).read()}))' "$dir/clean.md" | curl -s -X PUT -d @-` + url, false},
		{"python3 - и файл через переменную", `dir=$(pwd) && python3 - "$dir/clean.md" <<'E' | curl -s -X PUT -d @-` + url + stdinScript, false},
		{"python3 - и файл с раскрытым путём", `python3 - "$HOME/clean.md" <<'E' | curl -s -X PUT -d @-` + url + stdinScript, true},
		{"python3 - и ключ", `python3 - "$KEY" <<'E' | curl -s -X PUT -d @-` + url + stdinScript, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := validateJiraCommandIn(t, home, tc.cmd)
			if result.IsValid != tc.allow {
				t.Fatalf("IsValid = %v, want %v: %v", result.IsValid, tc.allow, result.Suggestions)
			}
		})
	}
}
