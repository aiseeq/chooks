package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const adfComment = `{"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"PROJ-2628 ждёт ответа Олега"}]}]}}`

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Каналы записи людям в командах Bash: канал и текст, который уйдёт
func TestOutboundTexts(t *testing.T) {
	dir := t.TempDir()
	comment := writeFile(t, dir, "c.json", adfComment)
	bb := writeFile(t, dir, "bb.json", `{"content":{"raw":"Поправил, тесты проходят"}}`)
	writeFile(t, dir, "plain.txt", "Маша согласовала текст\n")
	md := writeFile(t, dir, "notes.md", "# Итоги\nРелиз выкачен на прод 21.12.")
	script := writeFile(t, dir, "post.sh", `curl -X POST "$JIRA/rest/api/3/issue/PROJ-1/comment" -d '{"body":"Маша согласовала"}'`)
	eml := writeFile(t, dir, "d.eml", "Subject: x\n\nЮля, задача закрыта.")
	for _, tc := range []struct {
		name, command, channel, want string
	}{
		{"jira literal", `curl -s -X POST -H "Content-Type: application/json" "$JIRA/rest/api/3/issue/PROJ-2628/comment" -d '` + adfComment + `'`, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"jira file", `curl -s -X POST "$JIRA/rest/api/3/issue/PROJ-2628/comment" -d @` + comment, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"jira fields", `curl -X PUT "$JIRA/rest/api/3/issue/PROJ-1" --json '{"fields":{"summary":"Готово к релизу"}}'`, outboundIssue, "Готово к релизу"},
		{"jira create", `curl -X POST "$JIRA/rest/api/3/issue" -d @` + comment, outboundIssue, "PROJ-2628 ждёт ответа Олега"},
		{"jira heredoc", "cat > " + dir + "/n.json <<'EOF'\n" + adfComment + "\nEOF\ncurl -X POST $JIRA/rest/api/3/issue/PROJ-2/comment -d @" + dir + "/n.json", "jira", "PROJ-2628 ждёт ответа Олега"},
		{"bitbucket", `curl -X POST "https://api.bitbucket.org/2.0/repositories/w/r/pullrequests/12/comments" -d @` + bb, "bitbucket", "Поправил, тесты проходят"},
		{"google doc text", `$CLI call modify_doc_text document_id=1abc text='Согласовано с Машей'`, "google", "Согласовано с Машей"},
		{"google import", `/home/u/.claude/skills/google-workspace/gdoc-import -u 1abc ` + md, "google", "Релиз выкачен на прод"},
		{"google drive file", `/home/u/.local/bin/workspace-cli --url http://127.0.0.1:8765/mcp call update_drive_file file_id=1 file_path=` + md, "google", "Релиз выкачен на прод"},
		{"issue link no text", `curl -X POST "$JIRA/rest/api/3/issueLink" -d '{"type":{"name":"Relates"},"inwardIssue":{"key":"PROJ-1"}}' && curl -X POST "$JIRA/rest/api/3/issue/PROJ-1/comment" -d @` + comment, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"mail draft", `himalaya message add -m "[Gmail]/Drafts" ` + eml, "mail", "задача закрыта"},
		{"python generator", "python3 - <<'EOF' | curl -s -w '%{http_code}' -X POST $JIRA/rest/api/3/issue/PROJ-3/comment -d @-\nimport json\ntext = \"\"\"Выкачено на тест,\nпроверено QA\"\"\"\nprint(json.dumps({\"body\": text}))\nEOF", "jira", "проверено QA"},
		{"google file from heredoc", "cat > " + dir + "/new.md <<'EOF'\nРелиз согласован с Машей\nEOF\ngdoc-import -u 1abc " + dir + "/new.md", "google", "Релиз согласован с Машей"},
		{"adf link", `curl -X POST "$JIRA/rest/api/3/issue/PROJ-1/comment" -d '{"body":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"PROJ-2 ждёт ответа Маши, "},{"type":"text","text":"вопрос","marks":[{"type":"link","attrs":{"href":"https://chat.example/m/1"}}]},{"type":"inlineCard","attrs":{"url":"https://j.example/browse/PROJ-2"}}]}]}}'`, "jira", "PROJ-2 ждёт ответа Маши, вопрос (https://chat.example/m/1) https://j.example/browse/PROJ-2"},
		{"body in variable", `body='{"body":"PROJ-2628 ждёт ответа Олега"}'; curl -X POST -d "$body" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"adf in variable", `body='` + adfComment + `' && curl -X POST -d "$body" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"jq arg from variable", `T="Ждём \"ответа\" Маши"; curl -X POST -d "$(jq -n --arg t "$T" '{body:$t}')" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", `Ждём "ответа" Маши`},
		{"curl heredoc", "curl -X POST --data-binary @- \"$JIRA/rest/api/3/issue/PROJ-1/comment\" <<'EOF'\n{\"body\":\"Маша согласовала\"}\nEOF", "jira", "Маша согласовала"},
		{"transition comment", `c='Маша согласовала'; curl -X POST -d "$(jq -n --arg c "$c" '{transition:{id:"31"},update:{comment:[{add:{body:$c}}]}}')" "$JIRA/rest/api/3/issue/PROJ-1/transitions"`, "jira", "Маша согласовала"},
		{"mail stdin", `himalaya message send < ` + eml, "mail", "задача закрыта"},
		{"mail pipe", `cat ` + eml + ` | himalaya message send`, "mail", "задача закрыта"},
		{"mail heredoc", "himalaya message send <<'EOF'\nSubject: x\n\nМаша согласовала\nEOF", "mail", "Маша согласовала"},
		{"mail literal", `himalaya message send 'Subject: x Маша согласовала'`, "mail", "Маша согласовала"},
		{"google import variable", `f=` + md + `; gdoc-import -u 1abc "$f"`, "google", "Релиз выкачен на прод"},
		{"google text variable", `T='Согласовано с Машей'; workspace-cli call modify_doc_text document_id=1 text="$T"`, "google", "Согласовано с Машей"},
		{"english in variable", `M='Release approved by Ivan'; curl -X POST -d "$(jq -n --arg t "$M" '{body:$t}')" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Release approved by Ivan"},
		{"mail echo variable", `T='Олег подтвердил выкатку'; echo "$T" | himalaya message send`, "mail", "Олег подтвердил выкатку"},
		{"google printf file", `printf 'Олег подтвердил выкатку' > ` + dir + `/a.md; gdoc-import -u 1abc ` + dir + `/a.md`, "google", "Олег подтвердил выкатку"},
		{"script opens file", "python3 - > /tmp/x-adf.json <<'PY'\nimport json\nt=open('" + dir + "/notes.md').read()\nopen('/tmp/x-other.md','w').write(t)\nprint(json.dumps({'body':t}))\nPY\ncurl -X POST -d @/tmp/x-adf.json \"$JIRA/rest/api/3/issue/PROJ-1/comment\"", "jira", "Релиз выкачен на прод"},
		{"sed edits body", `sed 's/a/b/' ` + dir + `/c.json > /tmp/x-c2.json && curl -X POST -d @/tmp/x-c2.json "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"path after and", `source .env && k=c && curl -X POST -d @` + dir + `/$k.json "$JIRA/rest/api/3/issue/PROJ-$k/comment"`, "jira", "PROJ-2628 ждёт ответа Олега"},
		{"path in loop", `D=` + dir + ` && for k in c bb; do curl -X POST -d @$D/$k.json "$JIRA/rest/api/3/issue/PROJ-1/comment"; done`, "jira", "PROJ-2628 ждёт ответа Олега\nПоправил, тесты проходят"},
		{"built in loop", `for k in notes; do jq -Rs '{body:.}' ` + dir + `/$k.md > /tmp/x-$k.json && curl -X POST -d @/tmp/x-$k.json "$JIRA/rest/api/3/issue/PROJ-1/comment"; done`, "jira", "Релиз выкачен на прод"},
		{"jq in variable", `body=$(jq -n '{body:{type:"doc",content:[{type:"text",text:"Ждём ответа Маши"}]}}'); curl -X POST -d "$body" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Ждём ответа Маши"},
		{"jq arg inline", `T='Ждём ответа Маши'; curl -X POST -d "$(jq -n --arg t 'Ждём "ответа" Маши' '{body:$t}')" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", `Ждём "ответа" Маши`},
		{"jq to file", `jq -Rs '{body:.}' ` + md + ` > ` + dir + `/b.json && curl -X POST -d @` + dir + `/b.json "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Релиз выкачен на прод"},
		{"printf pipe", `printf '{"body":"%s"}' 'Согласовано с Машей' | curl -X POST -d @- "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Согласовано с Машей"},
		{"literal with variable", `curl -X POST -d "{\"body\":\"Выкачено в $V\"}" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Выкачено в $V"},
		{"text file argument after source", `D=` + dir + `; source .env; python3 - $D/plain.txt > $D/b2.json <<'E'` + "\nimport sys,json\nprint(json.dumps({'body':open(sys.argv[1]).read()}))\nE\n" + `curl -X POST -d @$D/b2.json "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Маша согласовала текст"},
		{"base address in variable", `source .env && A="$JIRA_BASE_URL/rest/api/3" && curl -X POST "$A/issue/PROJ-1/comment" -d '{"body":"Маша согласовала"}'`, "jira", "Маша согласовала"},
		{"base address, name is a prefix", `true && J="$JIRA_BASE_URL/rest/api/3" && curl -X POST "$J/issue" -d '{"fields":{"summary":"Маша согласовала"}}'`, outboundIssue, "Маша согласовала"},
		{"write before next read", `curl -X POST -d '{"body":"Маша согласовала"}' "$JIRA/rest/api/3/issue/PROJ-1/comment" --next -X GET https://x.example`, "jira", "Маша согласовала"},
		{"two writes", `curl -X POST -d '{"body":"Готово"}' "$JIRA/rest/api/3/issue/PROJ-1/comment" --next -X POST -d '{"body":"Маша согласовала"}' "$JIRA/rest/api/3/issue/PROJ-2/comment"`, "jira", "Готово\nМаша согласовала"},
		{"two requests, clustered separator", `b='{"body":"Релиз выкачен"}'; curl --json '{"transition":{"id":"31"}}' "$JIRA/rest/api/3/issue/PROJ-1/comment" -s: --json "$b" "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Релиз выкачен"},
		{"get cancelled", `curl -G --no-get --json '{"body":"Релиз выкачен"}' "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Релиз выкачен"},
		{"write after next", `curl https://x.example --next -X POST -d '{"body":"Маша согласовала"}' "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Маша согласовала"},
		{"base address through function", `J(){ curl -s -K <(printf 'user = "%s:%s"' "$U" "$P") "$@"; }; A="$JIRA_BASE_URL/rest/api/3"; J -X POST "$A/issue" --data '{"fields":{"summary":"Маша согласовала"}}'`, outboundIssue, "Маша согласовала"},
		{"curl function", `J(){ curl -s -K <(printf 'user = "%s:%s"' "$U" "$P") "$@"; }; J -X POST -d '{"body":"Маша согласовала"}' "$JIRA/rest/api/3/issue/PROJ-1/comment"`, "jira", "Маша согласовала"},
		{"address prefix in function", `J(){ curl -s "$JIRA_BASE_URL/rest/api/3/$@"; }; body=$(jq -n --arg t 'Маша согласовала' '{body:$t}'); J "issue/PROJ-1/comment" -X POST --data-binary "$body"`, "jira", "Маша согласовала"},
		{"script in same command", "cat > /tmp/x-post.sh <<'EOF'\ncurl -X POST \"$JIRA/rest/api/3/issue/PROJ-1/comment\" -d '{\"body\":\"Маша согласовала\"}'\nEOF\nbash /tmp/x-post.sh", "jira", "Маша согласовала"},
		{"script run by path", "cat > /tmp/x-post.sh <<'EOF'\ncurl -X POST \"$JIRA/rest/api/3/issue/$1/comment\" -d \"$(jq -n --arg t \"$2\" '{body:$t}')\"\nEOF\nchmod +x /tmp/x-post.sh && /tmp/x-post.sh PROJ-1 'Маша согласовала'", "jira", "Маша согласовала"},
		{"script on disk", "bash " + script, "jira", "Маша согласовала"},
		{"function argument", `C(){ curl -s "$@"; }; post(){ C -X POST "$JIRA/rest/api/3/issue/$1/comment" -d "$(jq -n --arg t "$2" '{body:$t}')"; }; post PROJ-1 'Маша согласовала'`, "jira", "Маша согласовала"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := OutboundTexts(tc.command, dir, "/home/u")
			if len(got) != 1 || got[0].Channel != tc.channel || !strings.Contains(got[0].Text, tc.want) || len(got[0].Unreadable) != 0 {
				t.Fatalf("%+v", got)
			}
			if strings.Contains(got[0].Text, "paragraph") || strings.Contains(got[0].Text, "Content-Type") || strings.Contains(got[0].Text, "http_code") {
				t.Fatalf("markup in text: %q", got[0].Text)
			}
		})
	}
}

// Чтение — не запись людям: GET задачи, поиск с -G --data-urlencode
// (противник замысла, п. 8), bulkfetch, чтение дока, grep по имени скрипта
func TestOutboundTextsReads(t *testing.T) {
	for _, command := range []string{
		`curl -s "$JIRA/rest/api/3/issue/PROJ-2628?fields=status"`,
		`curl -s -G "$JIRA/rest/api/3/issue/PROJ-2628/comment" --data-urlencode 'expand=renderedBody'`,
		`curl -sG --data-urlencode 'jql=key=PROJ-1' "$JIRA/rest/api/3/issue/PROJ-1/comment"`,
		`curl -X POST "$JIRA/rest/api/3/issue/bulkfetch" -d '{"issueIdsOrKeys":["PROJ-1"]}'`,
		`$CLI call get_doc_as_markdown document_id=1abc`,
		`curl -X POST "$JIRA/rest/api/3/issueLink" -d '{"type":{"name":"Relates"},"inwardIssue":{"key":"PROJ-1"}}'`,
		`curl -X GET "$JIRA/rest/api/3/issue/PROJ-1" -d '{"body":"Маша согласовала"}'`,
		`curl -X POST "$JIRA/rest/api/3/issueLink" -d '{"type":{"name":"Связано с"},"inwardIssue":{"key":"PROJ-1"}}'`,
		`t=$(jq -r '"Задача закрыта: \(.key)"' x.json); b='{"transition":{"id":"31"}}'; curl -X POST -d "$b" "$JIRA/rest/api/3/issue/PROJ-1/transitions"`,
		`x='Команда согласовала релиз'; b='{"type":{"name":"Связано с"}}'; curl -X POST -d "$b" "$JIRA/rest/api/3/issueLink"`,
		`grep -rn gdoc-import ~/.claude/skills`,
		`true && A="$JIRA_BASE_URL/rest/api/3" && op=bulkfetch && curl -X POST "$A/issue/$op" -d '{"issueIdsOrKeys":["PROJ-1"],"fields":["Дата начала"]}'`,
		`A="$A/x"; curl -X POST "$A/issue" -d '{"summary":"Маша согласовала"}' # rest/api/3`,
		`A="$JIRA/rest/api/3"; curl -s "$A/issue/PROJ-1?fields=status"`,
		`A="$JIRA/rest/api/3"; curl -X PUT "$A/issue/PROJ-1" -d '{"fields":{"customfield_10020":2313}}'`,
		`himalaya envelope list -f INBOX`,
		`J(){ curl -s "$@"; }; J "$JIRA/rest/api/3/issue/PROJ-1" | jq -r '"Задача \(.key)"'`,
		`curl -X PUT -d "{\"fields\":{\"customfield_10020\":$SP}}" "$JIRA/rest/api/3/issue/PROJ-1"`,
		`curl -X PUT --json '{"fields":{"timetracking":{"originalEstimate":"2h 30m"}}}' "$JIRA/rest/api/3/issue/PROJ-1"`,
		"git commit -F - <<'EOF'\nfix: PROJ-1 итог считается верно\nEOF\ncurl -X POST -d '{\"transition\":{\"id\":\"31\"}}' \"$JIRA/rest/api/3/issue/PROJ-1/transitions\"",
		`for t in 21 31; do curl -X POST -d "{\"transition\":{\"id\":\"$t\"}}" "$JIRA/rest/api/3/issue/PROJ-1/transitions"; done; echo "влито в main"`,
	} {
		if got := OutboundTexts(command, "/", "/home/u"); len(got) != 0 {
			t.Fatalf("%s: %+v", command, got)
		}
	}
	// -G с явным POST — запись
	if got := OutboundTexts(`curl -G -X POST "$JIRA/rest/api/3/issue/PROJ-1/comment" -d '{"body":"тест прошёл"}'`, "/", "/home/u"); len(got) != 1 {
		t.Fatalf("explicit POST: %+v", got)
	}
}

// Файл тела, которого нет, — в Unreadable, текст команды остаётся
func TestOutboundTextsUnreadable(t *testing.T) {
	got := OutboundTexts(`curl -X POST "$JIRA/rest/api/3/issue/PROJ-1/comment" -d @/nonexistent/c.json`, "/", "/home/u")
	if len(got) != 1 || len(got[0].Unreadable) != 1 {
		t.Fatalf("%+v", got)
	}
}

// Страница: видимый текст, строки встроенного скрипта и файла данных JS —
// утверждение только в данных тоже доходит до судьи (противник замысла,
// п. 1); английские строки кода библиотеки и разметка — нет
func TestOutboundPage(t *testing.T) {
	dir := t.TempDir()
	page := writeFile(t, dir, "index.html", `<html><head><style>.a{color:red}</style></head><body><h1>Релиз 22.12</h1>
<p>PROJ-1 &mdash; выкачено</p><p><b>PROJ-3</b> ждёт ответа Маши: <a class="x" href="https://chat.example/m/3">вопрос</a></p><div id="x"></div><script>const rows = [{"key":"PROJ-2422","note":"ждёт решения Олега"}]; render("ok now");</script></body></html>`)
	data := writeFile(t, dir, "data.js", `window.DATA = {"PROJ-2628": "ждёт ответа Олега", "kind": "error while loading"};`)
	lib := writeFile(t, dir, "gazette.js", `function g(){ throw new Error("gazette: bad layout here") }`)
	got := OutboundPage([]PageFile{{Path: page}, {Path: data}, {Path: lib}})
	for _, want := range []string{"Релиз 22.12", "PROJ-1 — выкачено", "PROJ-3 ждёт ответа Маши: вопрос (https://chat.example/m/3)", "ждёт решения Олега", "ждёт ответа Олега"} {
		if !strings.Contains(got.Text, want) {
			t.Fatalf("no %q in %q", want, got.Text)
		}
	}
	for _, not := range []string{"color:red", "<p>", "gazette: bad layout", "error while loading", "ok now"} {
		if strings.Contains(got.Text, not) {
			t.Fatalf("%q in %q", not, got.Text)
		}
	}
	if got.Channel != "page" || len(got.Unreadable) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Document — только у перезаливки целого документа, когда другого текста в
// этот канал команда не шлёт
func TestOutboundDocument(t *testing.T) {
	dir := t.TempDir()
	md := writeFile(t, dir, "notes.md", "Релиз выкачен")
	for command, want := range map[string]string{
		"gdoc-import -u 1abc " + md:                                    "1abc",
		"/opt/x/gdoc-import -u 1abc " + md + `; echo "exit $?"`:        "1abc",
		"gdoc-import " + md + " Заголовок root":                        "",
		`gdoc-import -u "$ID" ` + md:                                   "",
		"gdoc-import -u 1abc " + md + " && gdoc-import -u 2abc " + md:  "",
		"$CLI call modify_doc_text document_id=1abc text='Всё готово'": "",
	} {
		got := OutboundTexts(command, dir, "/home/u")
		if len(got) != 1 || got[0].Document != want {
			t.Errorf("%s: %+v, want document %q", command, got, want)
		}
	}
}
