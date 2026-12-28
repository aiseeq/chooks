package tools

import (
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

// Outbound — текст, который команда Bash отправит людям от имени
// пользователя (тикет outbound-claim-check-1221): запись в Jira и Bitbucket,
// в Google Docs и Drive через workspace-cli и gdoc-import, черновик письма
// himalaya, задача Jira из тикета (tk transfer) и через jira-new. Unreadable — файлы тела,
// которые не прочитать до запуска: их текста в Text нет
type Outbound struct {
	Channel    string
	Text       string
	Unreadable []string
	// Document — id документа, который команда перезаливает целиком (gdoc-import
	// -u ID); пусто — не перезаливка или в Text есть и другой текст
	Document string
	// Rebuilt — файлы, которые программа меняет в этой же команде: какой текст
	// уйдёт, до запуска не узнать, и команду надо разделить
	Rebuilt []Rebuilt
}

// Rebuilt — файл отправки и программа, которая его меняет до неё. File ""
// — тело идёт в отправку сразу, без файла
type Rebuilt struct{ File, By string }

// outboundEndpoint — адрес записи людям через curl: задача Jira и всё под
// ней (комментарий, поля, переходы, worklog), создание задачи, комментарий
// к pull request Bitbucket (Cloud и Server). Чтение задач пачкой
// (bulkfetch) и метаданные создания — не запись
var outboundEndpoint = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`rest/api/[23]/issue(?:Link\b[^\s"'?]*|/[^\s"'?]*)?|pull-?requests/[^/\s"']+/comments`)
})

var outboundRead = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`issue/(?:bulkfetch|createmeta|picker)`)
})

// outboundChannel — канал по адресу отправки curl; "" — не запись людям
func outboundChannel(word string) string {
	m := outboundEndpoint().FindString(word)
	switch {
	case m == "" || outboundRead().MatchString(m):
		return ""
	case strings.Contains(m, "comments") && strings.Contains(m, "pull"):
		return "bitbucket"
	case issueBody().MatchString(m):
		return outboundIssue
	}
	return "jira"
}

// outboundIssue — канал описания и полей самой задачи (создание, правка):
// в нём пишут, что должно стать, и судья не принимает это за итог
const outboundIssue = "jira, описание задачи"

// issueBody — адрес самой задачи, без /comment, /transitions и прочего
var issueBody = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`/issue/?$|/issue/[^/]+/?$`)
})

// commentField — поле комментария в теле перехода или связи задач
var commentField = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\bcomment\b\\?["']?\s*:`)
})

// workspaceWrite — операция workspace-cli, которая пишет в документ, на
// диск, в таблицу или в почту
var workspaceWrite = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:create|modify|update|insert|batch_update|import|manage|reply|send|draft|find_and_replace|append)_`)
})

// OutboundTexts — тексты людям в команде Bash по каналам. Пусто — команда
// людям ничего не пишет. home — домашний каталог для ~; пусто — пути ~ не
// раскрыть, такие файлы уходят в Unreadable
func OutboundTexts(command, cwd, home string) []Outbound {
	return outboundTexts(command, cwd, home, scriptDepth)
}

func outboundTexts(command, cwd, home string, depth int) []Outbound {
	if !outboundCandidate(command) && !scriptCandidate(command) {
		return nil
	}
	calls, err := shellcmd.Calls(command)
	if calls == nil && err != nil {
		// Команду не разобрать — канал не выделить; комментарий Jira по
		// тексту команды всё равно проверяет jira_style
		return nil
	}
	plan := planSends(command, cwd, home, calls, outboundChannelMatch, true)
	plan.addJiraNew()
	var out []Outbound
	add := func(channel, text, document string, unreadable []string) {
		rebuilt := plan.rebuilt
		plan.rebuilt = nil
		for i := range out {
			if out[i].Channel == channel {
				out[i].Text = joinOutbound(out[i].Text, text)
				out[i].Unreadable = append(out[i].Unreadable, unreadable...)
				out[i].Rebuilt = append(out[i].Rebuilt, rebuilt...)
				out[i].Document = ""
				return
			}
		}
		out = append(out, Outbound{Channel: channel, Text: text, Unreadable: unreadable, Document: document, Rebuilt: rebuilt})
	}
	for i := range plan.sends {
		send := &plan.sends[i]
		text, unreadable := plan.sendText(send)
		add(outboundChannel(send.req.endpoint), text, "", unreadable)
	}
	for i := range plan.calls {
		if channel, files, args := callOutbound(&plan.calls[i]); channel != "" {
			text, unreadable := plan.callText(i, channel, files, args)
			add(channel, text, importedDocument(&plan.calls[i]), unreadable)
		}
	}
	for i := range plan.calls {
		if id, ok := plan.transferID(i); ok {
			text, unreadable := plan.transferText(i, id)
			add(outboundIssue, text, "", unreadable)
		}
	}
	if depth > 0 {
		for i := range plan.calls {
			for _, o := range plan.scriptOutbound(i, depth-1) {
				plan.rebuilt = o.Rebuilt
				add(o.Channel, o.Text, o.Document, o.Unreadable)
			}
		}
	}
	// Запись без текста людям (связь задач, переход без комментария) судье
	// не идёт
	return slices.DeleteFunc(out, func(o Outbound) bool { return !speaks(o.Text) && len(o.Unreadable) == 0 && len(o.Rebuilt) == 0 })
}

// sendText — текст одной отправки curl
func (p *commandPlan) sendText(send *commentSend) (text string, unreadable []string) {
	bodies, unreadable := p.sendBodies(send)
	texts := append(literalBodies(send), bodies...)
	sideAction := strings.Contains(send.req.endpoint, "/transitions") || strings.Contains(send.req.endpoint, "/issueLink")
	// Переход и связь задач несут текст только полем comment: прочие строки
	// команды — не их тело
	if p.bodyBuilt(send) && (!sideAction || commentField().MatchString(p.command)) {
		functions, err := functionNames(p.command)
		if err != nil {
			unreadable = append(unreadable, err.Error())
		}
		built, failed := p.builderText(send, functions)
		unreadable = append(unreadable, failed...)
		if built == "" && strings.TrimSpace(strings.Join(texts, "")) == "" && len(unreadable) == 0 && len(p.rebuilt) == 0 {
			unreadable = append(unreadable, "тело собирает сама команда: текста в ней не видно")
		}
		texts = append(texts, built)
	}
	return joinOutbound("", strings.Join(uniqueTexts(texts), "\n")), unreadable
}

// callText — текст вызова i не через curl: слова args и файлы files
// (индексы слов), у письма — и его вход
func (p *commandPlan) callText(i int, channel string, files []int, args []string) (text string, unreadable []string) {
	c := &p.calls[i]
	texts := []string{proseOf(args)}
	if slices.ContainsFunc(args, unexpanded) {
		assigned, err := p.assignedProse(len(p.command))
		if err != nil {
			unreadable = append(unreadable, err.Error())
		}
		texts = append(texts, assigned)
	}
	if channel == "mail" {
		piped, failed := p.pipedText(i)
		texts, unreadable = append(texts, piped), append(unreadable, failed...)
		if strings.TrimSpace(strings.Join(texts, "")) == "" && len(files) == 0 && len(failed) == 0 {
			unreadable = append(unreadable, "письмо без видимого текста")
		}
	}
	for _, ai := range files {
		src := payloadSource{raw: p.path(normalizeShellPath(fileValue(c.Args[ai])), i, c.ArgTilde(ai)), cwd: p.cwds[i], at: i}
		read, written, failed := p.sourceTexts(src)
		texts, unreadable = append(texts, read...), append(unreadable, failed...)
		if written {
			// Файл пишет сама команда: его текст — в её heredoc и printf
			produced, failed := p.pipedText(i)
			texts, unreadable = append(texts, outboundHeredocs(p.calls[:i]), produced), append(unreadable, failed...)
		}
	}
	return joinOutbound("", strings.Join(uniqueTexts(texts), "\n")), unreadable
}

// literalBodies — тексты тела прямо в -d: и с переменной внутри
// ({"body":"Готово, $K"}). Значение из одной ссылки или подстановки — не
// текст, его собирает builderText
func literalBodies(send *commentSend) []string {
	var texts []string
	for _, d := range send.req.data {
		v := dataWord(d.value)
		if v == "" || d.option == "--data-urlencode" || strings.HasPrefix(v, "@") || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "`") {
			continue
		}
		texts = append(texts, bodyText(v))
	}
	return texts
}

// dataWord — слово -d без кавычек оболочки: у слова с переменной akit
// оставляет исходный текст ("$body", "{\"body\":\"$t\"}")
func dataWord(value string) string {
	v := strings.TrimSpace(value)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' && strings.ContainsAny(v, "$`") {
		v = strings.ReplaceAll(v[1:len(v)-1], `\"`, `"`)
	}
	return v
}

// textField — поле JSON с текстом для людей
var textField = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`"(?:body|text|summary|description|comment)"\s*:`)
})

// bodyBuilt — тело собирает сама команда: -d "$body", -d "$(jq …)", ввод
// конвейером, файл, который пишет вызов раньше. Переменная в литерале без
// поля текста (id перехода, спринт) не в счёт
func (p *commandPlan) bodyBuilt(send *commentSend) bool {
	for _, d := range send.req.data {
		v := dataWord(d.value)
		path, isFile := strings.CutPrefix(v, "@")
		switch {
		case d.option == "--data-urlencode":
		case v == "@-" || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "`"):
			return true
		case isFile:
			raw := p.path(path, send.index, 0)
			if p.writtenBefore(send.index, raw, absPath(raw, send.cwd)) {
				return true
			}
		case strings.Contains(v, "$") && textField().MatchString(v):
			return true
		}
	}
	return false
}

// builderText — текст, из которого команда собирает тело: строки программ и
// аргументов jq, python, printf и echo до конца вызова отправки и файлы с
// текстом, которые они читают. Берутся все такие вызовы, а не только цепочка
// до тела: лишняя строка судье не мешает, а потерянная прячет утверждение.
// Строки — только с не-ASCII буквами: остальное — код
func (p *commandPlan) builderText(send *commentSend, functions map[string]bool) (text string, unreadable []string) {
	end := len(p.command)
	if at := p.callOffset(send.index); at >= 0 {
		end = at + len(p.calls[send.index].Raw)
	}
	var texts []string
	for i := range p.calls {
		c := &p.calls[i]
		// post(){ curl … -d "$(jq --arg t "$1" …)"; }; post 'текст' — текст
		// стоит в вызове своей функции, и после её тела
		if functions[c.Name] {
			texts = append(texts, proseAndLinks(c.Args))
			continue
		}
		if i == send.index {
			// curl -d @- <<'EOF' и <<<
			texts = append(texts, outboundHeredocs(p.calls[i:i+1]))
			continue
		}
		if at := p.callOffset(i); at < 0 || at >= end {
			continue
		}
		texts = append(texts, outboundHeredocs(p.calls[i:i+1]))
		if by := p.changesText(i); by != "" && p.feeds(i) {
			p.rebuilt = append(p.rebuilt, Rebuilt{By: by})
		}
		switch name := filepath.Base(c.Name); {
		case name == "jq" || strings.HasPrefix(name, "python"):
			texts = append(texts, proseAndLinks(codeStrings(c.Args)))
		case (name == "printf" || name == "echo") && p.feeds(i):
			texts = append(texts, proseAndLinks(c.Args))
		case name == "cat", name == "sed" && p.feeds(i):
		default:
			continue
		}
		for _, src := range append(p.callFiles(i), p.scriptFiles(i)...) {
			if !proseFile(src.raw) {
				continue
			}
			// Файл, который пишет сама команда, — heredoc или вызов выше: их
			// текст уже взят
			read, _, failed := p.sourceTexts(src)
			texts, unreadable = append(texts, read...), append(unreadable, failed...)
		}
	}
	assigned, err := p.assignedProse(end)
	if err != nil {
		unreadable = append(unreadable, err.Error())
	}
	texts = append(texts, assigned)
	return joinOutbound("", strings.Join(texts, "\n")), unreadable
}

// pipedText — письмо, которое вызов i читает со входа: < файл, heredoc и
// звенья конвейера перед ним
func (p *commandPlan) pipedText(i int) (text string, unreadable []string) {
	texts := []string{outboundHeredocs(p.calls[i : i+1])}
	read := func(src payloadSource) {
		found, _, failed := p.sourceTexts(src)
		texts, unreadable = append(texts, found...), append(unreadable, failed...)
	}
	if r := stdinRedir(p.calls[i].Redirs); r != nil && r.Op == "<" {
		read(payloadSource{raw: p.path(r.Target, i, r.Tilde), cwd: p.cwds[i], at: i})
	}
	for j := range i {
		if !p.feeds(j) {
			continue
		}
		c := &p.calls[j]
		texts = append(texts, outboundHeredocs(p.calls[j:j+1]))
		switch filepath.Base(c.Name) {
		case "printf", "echo":
			texts = append(texts, proseOf(c.Args))
			if slices.ContainsFunc(c.Args, unexpanded) {
				assigned, err := p.assignedProse(len(p.command))
				if err != nil {
					unreadable = append(unreadable, err.Error())
				}
				texts = append(texts, assigned)
			}
		case "cat", "sed":
			for _, src := range p.callFiles(j) {
				read(src)
			}
		}
	}
	return joinOutbound("", strings.Join(texts, "\n")), unreadable
}

// assignedProse — тексты, присвоенные переменным до места end:
// body='{"body":"…"}'; curl -d "$body", T='…'; jq --arg t "$T"
func (p *commandPlan) assignedProse(end int) (string, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(p.command), "")
	if err != nil {
		return "", fmt.Errorf("присваивания не разобраны: %w", err)
	}
	var texts []string
	syntax.Walk(file, func(node syntax.Node) bool {
		a, ok := node.(*syntax.Assign)
		if !ok || a.Value == nil || int(a.Pos().Offset()) >= end {
			return true
		}
		value := strings.TrimSpace(unquotedWord(a.Value))
		switch {
		case !speaks(value) && !textField().MatchString(value):
		case strings.HasPrefix(value, "{"):
			texts = append(texts, bodyText(value))
		default:
			texts = append(texts, proseOf([]string{value}))
		}
		return true
	})
	return strings.Join(texts, "\n"), nil
}

// unquotedWord — слово без кавычек оболочки; переменная остаётся именем, а
// подстановка $(…) выпадает: её вызовы разобраны отдельно
func unquotedWord(word *syntax.Word) string {
	var b strings.Builder
	var write func(parts []syntax.WordPart, quoted bool)
	write = func(parts []syntax.WordPart, quoted bool) {
		for _, part := range parts {
			switch part := part.(type) {
			case *syntax.Lit:
				value := part.Value
				if quoted {
					value = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\$`, `$`, "\\`", "`").Replace(value)
				}
				b.WriteString(value)
			case *syntax.SglQuoted:
				b.WriteString(part.Value)
			case *syntax.DblQuoted:
				write(part.Parts, true)
			case *syntax.ParamExp:
				if part.Param != nil {
					b.WriteString("$" + part.Param.Value)
				}
			}
		}
	}
	write(word.Parts, false)
	return b.String()
}

// scriptFiles — файлы, которые открывает программа в heredoc вызова python:
// open('/…/comment.md').read(). Открытый на запись — её вывод, не вход
func (p *commandPlan) scriptFiles(i int) []payloadSource {
	c := &p.calls[i]
	if !strings.HasPrefix(filepath.Base(c.Name), "python") {
		return nil
	}
	var files []payloadSource
	for _, r := range c.Redirs {
		if r.Op != "<<" && r.Op != "<<-" {
			continue
		}
		for _, m := range scriptPath().FindAllStringSubmatch(r.Body, -1) {
			if m[2] == "" {
				files = append(files, payloadSource{raw: m[1], cwd: p.cwds[i], at: i})
			}
		}
	}
	return files
}

// functionNames — функции, объявленные в команде
func functionNames(command string) (map[string]bool, error) {
	scopes, err := shellcmd.Scopes(command)
	if err != nil {
		return nil, fmt.Errorf("объявления функций не разобраны: %w", err)
	}
	out := map[string]bool{}
	for _, s := range scopes {
		if s.Kind == shellcmd.ScopeFunctionBody && s.Name != "" {
			out[s.Name] = true
		}
	}
	return out, nil
}

// redirWords — перенаправления после слов вызова: Raw их не включает
// (python3 - <<'EOF' | curl)
var redirWords = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:[ \t]*\d*(?:<<<|<<-?|>>|[<>]&?)[ \t]*(?:'[^'\n]*'|"[^"\n]*"|[^\s|;&)'"]+))+`)
})

// feeds — вывод вызова уходит в файл или дальше по команде, а не на экран
func (p *commandPlan) feeds(i int) bool {
	c := &p.calls[i]
	if slices.ContainsFunc(c.Redirs, func(r shellcmd.Redir) bool {
		return strings.HasPrefix(r.Op, ">") && r.N != "2" && r.Target != "/dev/null"
	}) {
		return true
	}
	at := p.callOffset(i)
	if at < 0 {
		return false
	}
	rest := p.command[min(at+len(c.Raw), len(p.command)):]
	rest = strings.TrimLeft(rest[len(redirWords().FindString(rest)):], " \t")
	return strings.HasPrefix(rest, ")") || strings.HasPrefix(rest, "|") && !strings.HasPrefix(rest, "||")
}

// codeStrings — тексты слов вызова jq или python: значение --arg целиком, у
// программы — её строковые литералы
func codeStrings(args []string) []string {
	var out []string
	for i, a := range args {
		if i >= 2 && args[i-2] == "--arg" || !strings.ContainsAny(a, "\"'") {
			out = append(out, a)
			continue
		}
		out = append(out, jsStrings(a)...)
	}
	return out
}

// proseFile — файл с текстом тела, а не программа и не данные
func proseFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".txt", ".md", ".html", ".adf", ".json":
		return true
	}
	return false
}

// outboundBase — адрес API в переменной: J=$URL/rest/api/3; curl "$J/issue"
var outboundBase = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?s)(?:\brest/api|api\.bitbucket\.org).*(?:[/"' ]issue|pull-?requests/)`)
})

// addressOf — адрес, который получается из raw при каких-то значениях его
// переменных из команды и подходит match; нет такого — raw. Переменная без
// значения в команде ($JIRA_BASE_URL) остаётся именем
func (p *commandPlan) addressOf(raw string, match func(string) string) string {
	return addressAmong(raw, p.assignedValues(), match)
}

// addressAmong — addressOf со значениями переменных values
func addressAmong(raw string, values map[string][]string, match func(string) string) string {
	pending := []string{raw}
	for steps := 0; len(pending) > 0 && steps < 10*possiblePathsLimit; steps++ {
		address := pending[0]
		pending = pending[1:]
		known := false
		for _, at := range shellVarRef().FindAllStringSubmatchIndex(address, -1) {
			name := strings.Trim(address[at[0]:at[1]], "${}")
			for _, value := range values[name] {
				known = true
				pending = append(pending, address[:at[0]]+value+address[at[1]:])
			}
			if known {
				break
			}
		}
		if !known && match(address) != "" {
			return address
		}
	}
	return raw
}

var ticketTransfer = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\btk[\s\\]+transfer\b`)
})

// outboundCandidate — быстрый отбор: в команде есть канал записи людям
func outboundCandidate(command string) bool {
	return outboundEndpoint().MatchString(command) || outboundBase().MatchString(command) || strings.Contains(command, "workspace-cli") || strings.Contains(command, "$CLI") || strings.Contains(command, "${CLI}") ||
		ticketTransfer().MatchString(command) || strings.Contains(command, "gdoc-import") || strings.Contains(command, jiraNew) || strings.Contains(command, "himalaya")
}

func outboundChannelMatch(word string) string {
	if outboundChannel(word) == "" {
		return ""
	}
	return outboundEndpoint().FindString(word)
}

// sendBodies — тексты файлов тела одной отправки curl
func (p *commandPlan) sendBodies(send *commentSend) (bodies, unreadable []string) {
	for _, src := range p.payloadFiles(send) {
		read, _, failed := p.sourceTexts(src)
		bodies, unreadable = append(bodies, read...), append(unreadable, failed...)
	}
	return bodies, unreadable
}

// sourceTexts — тексты файла src; written — его пишет сама команда. Путь
// через переменную, значение которой до запуска не узнать (k=2408 после &&,
// for k in PROJ-1 PROJ-2), раскрывается во все значения, какие ей даёт команда:
// лишний файл судье не мешает, а пропущенный прячет текст
func (p *commandPlan) sourceTexts(src payloadSource) (texts []string, written bool, unreadable []string) {
	if by := p.rebuiltBy(src); by != "" {
		p.rebuilt = append(p.rebuilt, Rebuilt{File: src.raw, By: by})
		return nil, false, nil
	}
	body, written, err := p.readSource(src)
	switch {
	case written:
		return nil, true, nil
	case err == nil:
		return []string{bodyText(body)}, false, nil
	case src.optional && !(unexpanded(src.raw) && (src.fileArg || proseFile(src.raw))):
		return nil, false, nil
	}
	paths := p.possiblePaths(src.raw)
	if len(paths) == 0 {
		return nil, false, []string{src.raw + ": " + err.Error()}
	}
	for _, path := range paths {
		one := payloadSource{raw: path, cwd: src.cwd, at: src.at}
		if by := p.rebuiltBy(one); by != "" {
			p.rebuilt = append(p.rebuilt, Rebuilt{File: path, By: by})
			continue
		}
		body, own, err := p.readSource(one)
		switch {
		case own:
			written = true
		case err != nil:
			unreadable = append(unreadable, path+": "+err.Error())
		default:
			texts = append(texts, bodyText(body))
		}
	}
	return texts, written, unreadable
}

// possiblePathsLimit — предел путей на один файл тела: пачка комментариев в
// цикле укладывается, а перебор сочетаний переменных не растёт
const possiblePathsLimit = 40

// possiblePaths — пути, в которые раскрывается raw при значениях переменных
// из текста команды; пусто — в raw нет переменных или их значений в команде
// нет
func (p *commandPlan) possiblePaths(raw string) []string {
	if !unexpanded(raw) {
		return nil
	}
	values := p.assignedValues()
	pending, done := []string{raw}, []string(nil)
	for steps := 0; len(pending) > 0 && len(done) < possiblePathsLimit && steps < 10*possiblePathsLimit; steps++ {
		path := pending[0]
		pending = pending[1:]
		m := shellVarRef().FindStringSubmatchIndex(path)
		if m == nil {
			if !unexpanded(path) && !slices.Contains(done, path) {
				done = append(done, path)
			}
			continue
		}
		name := shellVarRef().FindStringSubmatch(path)
		for _, value := range values[name[1]+name[2]] {
			pending = append(pending, path[:m[0]]+value+path[m[1]:])
		}
	}
	return done
}

// assignedValues — все значения, которые команда даёт переменным: NAME=слово
// и список for. Вычисляемые ($(…)) и ссылка на саму себя — не в счёт
func (p *commandPlan) assignedValues() map[string][]string {
	values := map[string][]string{"HOME": {p.home}}
	p.eachAssigned(func(name, value string, known bool) {
		if known && !slices.Contains(values[name], value) {
			values[name] = append(values[name], value)
		}
	})
	return values
}

// steadyValues — assignedValues без переменных, которые команда меняет:
// U=$B/issue && U="$U/PROJ-1/comment"
func (p *commandPlan) steadyValues() map[string][]string {
	values, all := p.assignedValues(), map[string]map[string]bool{}
	p.eachAssigned(func(name, value string, _ bool) {
		if all[name] == nil {
			all[name] = map[string]bool{}
		}
		all[name][value] = true
	})
	for name, seen := range all {
		if len(seen) > 1 {
			delete(values, name)
		}
	}
	return values
}

// eachAssigned перечисляет присваивания команды; known — значение не зависит
// от подстановки и от прежнего значения той же переменной
func (p *commandPlan) eachAssigned(visit func(name, value string, known bool)) {
	file, err := syntax.NewParser().Parse(strings.NewReader(p.command), "")
	if err != nil { //nolint:silent-error-handling команду, которую не разобрать, уже не разобрал shellcmd.Calls: сюда она не доходит, а путь остаётся в Unreadable
		return
	}
	add := func(name string, word *syntax.Word) {
		value := normalizeShellPath(p.command[word.Pos().Offset():word.End().Offset()])
		if rest, ok := strings.CutPrefix(value, "~/"); ok {
			value = p.home + "/" + rest
		}
		visit(name, value, !strings.Contains(value, "$(") && !strings.Contains(value, "`") && !refersTo(value, name))
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			if n.Name != nil && n.Value != nil {
				add(n.Name.Value, n.Value)
			}
		case *syntax.WordIter:
			for _, item := range n.Items {
				add(n.Name.Value, item)
			}
		}
		return true
	})
}

// refersTo — в значении есть ссылка на переменную name: $J, но не $JIRA
func refersTo(value, name string) bool {
	return slices.ContainsFunc(shellVarRef().FindAllString(value, -1), func(ref string) bool { return strings.Trim(ref, "${}") == name })
}

// callOutbound — канал вызова не через curl, индексы слов-файлов с текстом
// и слова-тексты. "" — вызов людям не пишет
func callOutbound(c *shellcmd.Call) (channel string, files []int, args []string) {
	name := filepath.Base(c.Name)
	switch {
	case strings.Contains(name, "workspace-cli") || c.Name == "$CLI" || c.Name == "${CLI}":
		return workspaceOutbound(c.Args)
	case name == "gdoc-import":
		for i, a := range c.Args {
			// Путь в переменной раскроет sourceTexts; id документа и ключи —
			// не файлы
			path := normalizeShellPath(a)
			variable := strings.HasPrefix(path, "$") && (i == 0 || !strings.HasPrefix(c.Args[i-1], "-"))
			if variable || strings.HasSuffix(path, ".md") && fileNamed().MatchString(path) {
				files = append(files, i)
			}
		}
		return "google", files, nil
	case name == "himalaya":
		return mailOutbound(c.Args)
	}
	return "", nil, nil
}

// importedDocument — id документа, который перезаливает gdoc-import -u ID;
// пусто — новый документ, другой вызов или id в переменной
func importedDocument(c *shellcmd.Call) string {
	if filepath.Base(c.Name) != "gdoc-import" {
		return ""
	}
	i := slices.Index(c.Args, "-u") + 1
	if i == 0 || i >= len(c.Args) || unexpanded(c.Args[i]) {
		return ""
	}
	return c.Args[i]
}

// workspaceOutbound — workspace-cli … call <операция записи> key=value:
// значения — текст, ключи …path — файлы
func workspaceOutbound(callArgs []string) (channel string, files []int, args []string) {
	op := slices.Index(callArgs, "call") + 1
	if op == 0 || op >= len(callArgs) || !workspaceWrite().MatchString(callArgs[op]) {
		return "", nil, nil
	}
	for i := op + 1; i < len(callArgs); i++ {
		key, value, ok := strings.Cut(callArgs[i], "=")
		switch {
		case !ok:
		case strings.HasSuffix(key, "path"):
			files = append(files, i)
		default:
			args = append(args, value)
		}
	}
	return "google", files, args
}

// mailOutbound — himalaya message add|send|write|reply|forward: файлы .eml
func mailOutbound(callArgs []string) (channel string, files []int, args []string) {
	if !slices.Contains(callArgs, "message") {
		return "", nil, nil
	}
	write := false
	for i, a := range callArgs {
		switch {
		case a == "add" || a == "send" || a == "write" || a == "reply" || a == "forward":
			write = true
		case strings.HasSuffix(normalizeShellPath(a), ".eml"):
			files = append(files, i)
		case write:
			args = append(args, a)
		}
	}
	if !write {
		return "", nil, nil
	}
	return "mail", files, args
}

// fileValue — путь из слова key=path или слова-файла
func fileValue(arg string) string {
	if key, value, ok := strings.Cut(arg, "="); ok && !strings.ContainsAny(key, "/.") {
		return value
	}
	return arg
}

// bodyText — текст тела: строки JSON, если тело JSON; строки литералов, если
// тело — код генератора (python, jq); иначе тело как есть (Markdown, текст)
func bodyText(body string) string {
	trimmed := strings.TrimSpace(body)
	switch {
	case strings.ContainsRune(trimmed, 0):
		// Двоичный файл (xlsx, картинка): текста судье в нём нет
		return ""
	case json.Valid([]byte(trimmed)):
		// JSON без текста людям (связь задач, переход) — пусто
		return jsonProse(trimmed)
	case strings.HasPrefix(trimmed, "{"):
		// JSON с подстановкой оболочки ({"fields":{"sprint":$SP}})
		return proseOf(jsStrings(trimmed))
	case generatorCode().MatchString(trimmed):
		return proseOf(jsStrings(trimmed))
	}
	return trimmed
}

// jsonProse — тексты JSON; узлы ADF одного абзаца — одной строкой, адрес
// ссылки и карточки — рядом с её текстом: по нему судья видит источник
func jsonProse(body string) string {
	var v any
	if json.Unmarshal([]byte(body), &v) != nil {
		return ""
	}
	var lines []string
	collectProse(v, &lines)
	return strings.Join(lines, "\n")
}

func collectProse(v any, lines *[]string) {
	switch v := v.(type) {
	case string:
		if line := proseOf([]string{v}); line != "" {
			*lines = append(*lines, line)
		}
	case []any:
		for _, item := range v {
			collectProse(item, lines)
		}
	case map[string]any:
		if children, ok := v["content"].([]any); ok && slices.ContainsFunc(children, adfInline) {
			var b strings.Builder
			for _, child := range children {
				b.WriteString(adfText(child))
			}
			if line := strings.TrimSpace(b.String()); line != "" {
				*lines = append(*lines, line)
			}
			return
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			// type — вид связи, задачи или узла ADF, а не текст
			if key != "type" {
				collectProse(v[key], lines)
			}
		}
	}
}

// adfInline — строчный узел ADF: текст, карточка ссылки, упоминание, перенос
func adfInline(node any) bool {
	n, ok := node.(map[string]any)
	if !ok {
		return false
	}
	switch n["type"] {
	case "text", "inlineCard", "mention", "hardBreak", "emoji", "status", "date":
		return true
	}
	return false
}

// adfText — видимый текст строчного узла ADF; у ссылки — и её адрес
func adfText(node any) string {
	n, ok := node.(map[string]any)
	if !ok {
		return ""
	}
	attrs, hasAttrs := n["attrs"].(map[string]any)
	if n["type"] == "hardBreak" {
		return "\n"
	}
	if hasAttrs {
		for _, key := range []string{"url", "text"} {
			if value, ok := attrs[key].(string); ok {
				return " " + value + " "
			}
		}
	}
	text, ok := n["text"].(string)
	if !ok {
		return ""
	}
	marks, ok := n["marks"].([]any)
	if !ok {
		return text
	}
	if href := markLink(marks); href != "" && !strings.Contains(text, href) {
		return text + " (" + href + ")"
	}
	return text
}

// markLink — адрес ссылки из marks текста ADF; "" — текст не ссылка
func markLink(marks []any) string {
	for _, mark := range marks {
		m, ok := mark.(map[string]any)
		if !ok {
			continue
		}
		if link, ok := m["attrs"].(map[string]any); ok {
			if href, ok := link["href"].(string); ok {
				return href
			}
		}
	}
	return ""
}

// generatorCode — тело heredoc — код, который собирает тело запроса
var generatorCode = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*(?:import |from \S+ import |def |json\.dump)|json\.dumps\(`)
})

// speaks — в тексте есть что сказать людям: слово кириллицей или фраза;
// оценка «2h 30m» и id — нет
func speaks(text string) bool {
	words := 0
	for w := range strings.FieldsFuncSeq(text, func(r rune) bool { return !unicode.IsLetter(r) }) {
		if w[0] >= 0x80 {
			return true
		}
		if len(w) >= 3 {
			words++
		}
	}
	return words >= 3
}

// heredocOther — heredoc этих программ — не тело запроса: сообщение
// коммита, тикет, правка файла
var heredocOther = map[string]bool{"git": true, "graft": true, "tk": true, "sub": true, "ssh": true}

// outboundHeredocs — тексты тел heredoc вызовов
func outboundHeredocs(calls []shellcmd.Call) string {
	var texts []string
	for i := range calls {
		if heredocOther[calls[i].Name] {
			continue
		}
		for _, r := range calls[i].Redirs {
			switch {
			case (r.Op == "<<" || r.Op == "<<-") && strings.TrimSpace(r.Body) != "":
				texts = append(texts, bodyText(r.Body))
			case r.Op == "<<<" && !strings.HasPrefix(dataWord(r.Target), "$"):
				texts = append(texts, bodyText(dataWord(r.Target)))
			}
		}
	}
	return strings.Join(texts, "\n")
}

// proseOf — строки с текстом для людей: в строке есть пробел или не-ASCII
// буква. Имена узлов ADF (doc, paragraph), ключи и адреса без пробела
// отбрасываются
func proseOf(values []string) string { return joinProse(values, false) }

// proseAndLinks — proseOf строк кода с не-ASCII буквами и адреса страниц:
// ссылка в разметке — источник утверждения рядом. Адреса API и схем — нет
func proseAndLinks(values []string) string {
	return joinProse(slices.DeleteFunc(slices.Clone(values), func(v string) bool { return !hasNonASCII(v) && !pageLink(v) }), true)
}

func pageLink(v string) bool {
	return (strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "http://")) && !strings.Contains(v, "/rest/") &&
		!strings.Contains(v, "://www.w3.org") && !strings.ContainsFunc(v, unicode.IsSpace)
}

func hasNonASCII(v string) bool {
	return strings.ContainsFunc(v, func(r rune) bool { return r > unicode.MaxASCII && unicode.IsLetter(r) })
}

func joinProse(values []string, links bool) string {
	var out []string
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || strings.HasPrefix(v, "$") {
			continue
		}
		spaced := strings.ContainsFunc(v, unicode.IsSpace)
		if (spaced || hasNonASCII(v) || links && pageLink(v)) && !headerLike(v) {
			out = append(out, v)
		}
	}
	return strings.Join(out, "\n")
}

// headerLikeRe — начало заголовка HTTP
var headerLikeRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^(?:content-type|accept|authorization|user-agent|x-[a-z-]+):`)
})

// headerLike — заголовок HTTP в -H: «Content-Type: application/json»
func headerLike(v string) bool { return headerLikeRe().MatchString(v) }

// uniqueTexts — тексты без повторов: файл тела находят и отправка, и сборка
func uniqueTexts(texts []string) []string {
	var out []string
	for _, t := range texts {
		if t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func joinOutbound(a, b string) string {
	return strings.TrimSpace(strings.Join([]string{a, b}, "\n"))
}

// PageFile — файл страницы из входа publish_files: путь на диске
type PageFile struct {
	Path string `json:"path"`
	As   string `json:"as"`
}

// OutboundPage — текст страницы для людей (mcp__claude-artifacts__publish_files):
// видимый текст HTML и Markdown, строки скриптов и данных JS/JSON — страница
// бывает собрана из данных (противник замысла outbound-claim-check-1221,
// п. 1). Строки JS — только с не-ASCII буквами: английские строки кода
// библиотек (gazette.js) судье не нужны
func OutboundPage(files []PageFile) Outbound {
	out := Outbound{Channel: "page"}
	var texts []string
	for _, f := range files {
		body, err := readPayloadFile(f.Path)
		if err != nil {
			out.Unreadable = append(out.Unreadable, f.Path+": "+err.Error())
			continue
		}
		switch strings.ToLower(filepath.Ext(f.Path)) {
		case ".html", ".htm":
			texts = append(texts, htmlText(body))
		case ".md", ".txt":
			texts = append(texts, body)
		case ".js", ".mjs", ".json":
			texts = append(texts, proseAndLinks(jsStrings(body)))
		}
	}
	out.Text = joinOutbound("", strings.Join(texts, "\n"))
	return out
}

var (
	htmlScript = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?is)<(script|style)\b[^>]*>(.*?)</(?:script|style)>`)
	})
	scriptPath = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`["'](/[^"'\s*{}]+\.(?:txt|md|html|adf|json))["'](\s*,\s*["'][wa]|\)\.write_)?`)
	})
	htmlLink = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?is)<a\b[^>]*\bhref=["'](https?://[^"']+)["'][^>]*>(.*?)</a>`)
	})
	htmlInline = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)</?(?:a|abbr|b|code|em|i|kbd|mark|small|span|strong|sub|sup|time|u)\b[^>]*>`)
	})
	htmlTag    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?s)<[^>]*>`) })
	blankLines = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\n\s*\n+`) })
	jsString   = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`"""[\s\S]*?"""|'''[\s\S]*?'''|` + "\"(?:[^\"\\\\\\n]|\\\\.)*\"|'(?:[^'\\\\\\n]|\\\\.)*'|`(?:[^`\\\\]|\\\\.)*`")
	})
)

// htmlText — видимый текст HTML и строки встроенных скриптов
func htmlText(page string) string {
	var scripts []string
	visible := htmlScript().ReplaceAllStringFunc(page, func(block string) string {
		m := htmlScript().FindStringSubmatch(block)
		if strings.EqualFold(m[1], "script") {
			scripts = append(scripts, proseAndLinks(jsStrings(m[2])))
		}
		return "\n"
	})
	// Строчные теги фразу не рвут, адрес ссылки — рядом с её текстом
	visible = htmlInline().ReplaceAllString(htmlLink().ReplaceAllString(visible, "$2 ($1)"), "")
	visible = html.UnescapeString(htmlTag().ReplaceAllString(visible, "\n"))
	visible = blankLines().ReplaceAllString(visible, "\n")
	return joinOutbound(strings.TrimSpace(visible), strings.Join(scripts, "\n"))
}

// jsStrings — строковые литералы JS и JSON в "…", '…' и `…`
func jsStrings(code string) []string {
	var out []string
	for _, lit := range jsString().FindAllString(code, -1) {
		inner := lit[1 : len(lit)-1]
		if len(lit) >= 6 && (strings.HasPrefix(lit, `"""`) || strings.HasPrefix(lit, "'''")) {
			out = append(out, lit[3:len(lit)-3])
			continue
		}
		if lit[0] == '"' {
			var v string
			if json.Unmarshal([]byte(lit), &v) == nil {
				out = append(out, v)
				continue
			}
		}
		out = append(out, inner)
	}
	return out
}
