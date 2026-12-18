package tools

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/chooks/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// Функции скрипта и скрипты на stdin оболочки (тикет
// model-guard-wrapper-stdin-holes, проба bash 5.3.9): `f() { "$@"; }; f
// claude …` запускает claude словами вызова, а `bash <<EOF`, `bash <<<'…'`,
// `echo '…' | bash` и `bash < <(echo '…')` исполняют текст, в котором
// присваивания окружения (HOME=/x claude, export) видит только разбор этого
// текста целиком, как скрипта bash -c

// functionInlineRounds — сколько раз подряд вызовы функций заменяются их
// телами: вызов функции из функции раскрывается следующим кругом, цепочка
// f8 → … → f1 раскрывается целиком; рекурсию круги не исчерпают
const functionInlineRounds = 8

// functionInlineLimit — предел длины команды с раскрытыми функциями
const functionInlineLimit = 1 << 16

// inlineShellFunctions — команда, где вызов функции скрипта заменён её телом
// (`{ тело; }`), в котором на месте "$@", $*, "$1"… стоят слова вызова, а
// префикс вызова (`A=x f`) стоит перед каждой командой тела, кроме
// специальных встроенных. Так тело судится обычным путём: f() { "$@"; }; f
// claude … — как claude …, g() { claude …; }; A=x g — как A=x claude ….
// Тела раскрытых функций в объявлениях становятся `{ :; }`: их вызовов в
// тексте больше нет. Те же круги раскрывают eval литералом и `. <(echo
// '…')`, если в тексте есть функция или claude. unknown — причина отказа:
// вызов функции, которую не раскрыть (shift, ${@:2}, рекурсия глубже
// кругов, предел длины, строка с here-doc), а в словах этого вызова claude
// или оболочка (или префикс окружения и claude в теле)
func inlineShellFunctions(command string, logger core.Logger) (inlined, unknown string) {
	if !tmuxClientWord().MatchString(command) {
		return command, ""
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		// неразобранную команду с claude судит unparsedClientCandidates
		// (или разбор с затёртыми ключами массивов): функции не раскрыть
		logger.Warn("model_guard: mvdan/sh не разобрал команду, функции не раскрываются", "error", err)
		return command, ""
	}
	text := command
	state := inlineState{expanded: map[string]bool{}, left: map[string]bool{}, reasons: map[string]bool{}, logger: logger}
	for round := 0; ; round++ {
		if round == functionInlineRounds {
			state.markLeft(text, file, "функции вложены глубже "+strconv.Itoa(functionInlineRounds)+" уровней или рекурсивны")
			break
		}
		next, edited := state.inlineOnce(text, file)
		if !edited {
			break
		}
		if len(next) > functionInlineLimit {
			state.markLeft(text, file, "текст с раскрытыми функциями длиннее "+strconv.Itoa(functionInlineLimit>>10)+" КБ")
			break
		}
		nextFile, err := syntax.NewParser().Parse(strings.NewReader(next), "")
		if err != nil {
			logger.Warn("model_guard: раскрытие функций сломало разбор, судится текст прошлого круга", "error", err)
			state.markLeft(text, file, "раскрытое тело функции не разбирается")
			break
		}
		text, file = next, nextFile
	}
	if len(state.expanded) > 0 {
		text = state.blankBodies(text, file)
	}
	reasons := slices.Sorted(maps.Keys(state.reasons))
	return text, strings.Join(reasons, "; ")
}

// inlineState — раскрытые функции (expanded), функции с нераскрытым вызовом
// (left), причины отказа нераскрытых вызовов с claude или оболочкой и
// журнал для ошибок разбора
type inlineState struct {
	expanded, left, reasons map[string]bool
	logger                  core.Logger
}

type textEdit struct {
	start, end int
	with       string
}

// applyEdits — текст с заменами; замена внутри уже заменённого куска
// пропускается (её раскроет следующий круг)
func applyEdits(text string, edits []textEdit) string {
	slices.SortStableFunc(edits, func(a, b textEdit) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	var b strings.Builder
	at := 0
	for _, e := range edits {
		if e.start < at {
			continue
		}
		b.WriteString(text[at:e.start])
		b.WriteString(e.with)
		at = e.end
	}
	b.WriteString(text[at:])
	return b.String()
}

// functionBody — тело объявления: `f() { …; } && f claude` mvdan разбирает
// как функцию с телом `{ …; } && f claude` (BinaryCmd), bash — как
// объявление и команду после &&; rest — эти команды после тела
func functionBody(fn *syntax.FuncDecl) (body *syntax.Stmt, rest []*syntax.Stmt) {
	body = fn.Body
	for {
		binary, ok := body.Cmd.(*syntax.BinaryCmd)
		if !ok || len(body.Redirs) > 0 || body.Negated || body.Background {
			return body, rest
		}
		rest = append(rest, binary.Y)
		body = binary.X
	}
}

// walkOutsideBodies — обход file, где тела объявлений функций пропущены, а
// команды после тела (`f() {…} && f …`) обходятся
func walkOutsideBodies(file *syntax.File, visit func(syntax.Node) bool) {
	var walk func(syntax.Node) bool
	walk = func(node syntax.Node) bool {
		if fn, ok := node.(*syntax.FuncDecl); ok {
			if fn.Body != nil {
				_, rest := functionBody(fn)
				for _, stmt := range rest {
					syntax.Walk(stmt, walk)
				}
			}
			return false
		}
		return visit(node)
	}
	syntax.Walk(file, walk)
}

// scriptFunctions — тела функций скрипта по имени (объявленной не раз — все)
func scriptFunctions(file *syntax.File) map[string][]*syntax.Stmt {
	functions := map[string][]*syntax.Stmt{}
	syntax.Walk(file, func(node syntax.Node) bool {
		if fn, ok := node.(*syntax.FuncDecl); ok && fn.Name != nil && fn.Body != nil {
			body, _ := functionBody(fn)
			functions[fn.Name.Value] = append(functions[fn.Name.Value], body)
		}
		return true
	})
	return functions
}

// heredocLines — участки от оператора here-doc до его тела: команда,
// вставленная туда с переводом строки, разорвала бы here-doc
func heredocLines(file *syntax.File) [][2]int {
	var spans [][2]int
	syntax.Walk(file, func(node syntax.Node) bool {
		if r, ok := node.(*syntax.Redirect); ok && r.Hdoc != nil {
			spans = append(spans, [2]int{int(r.Pos().Offset()), int(r.Hdoc.Pos().Offset())})
		}
		return true
	})
	return spans
}

// walkCalls — вызовы команды вне тел функций (`f() {…} && f …` — в
// обходе) с их командой stmt и именем программы (callProgramName); visit
// false — не обходить слова вызова
func (s *inlineState) walkCalls(text string, file *syntax.File, visit func(stmt *syntax.Stmt, n *syntax.CallExpr, name string) bool) {
	// без вызовов shellcmd имя из переменной остаётся неизвестным: такой
	// вызов не раскрывается, вызовы с литеральным именем — раскрываются
	var calls []shellcmd.Call
	if found, err := shellcmd.Calls(text); err == nil {
		calls = found
	} else {
		s.logger.Warn("model_guard: shellcmd не разобрал команду, имена вызовов из переменных не раскрываются", "error", err)
	}
	var stmt *syntax.Stmt
	walkOutsideBodies(file, func(node syntax.Node) bool {
		if parent, ok := node.(*syntax.Stmt); ok {
			stmt = parent
		}
		n, ok := node.(*syntax.CallExpr)
		if !ok || len(n.Args) == 0 {
			return true
		}
		name, known := callProgramName(text, n, calls)
		return !known || visit(stmt, n, name)
	})
}

// inlineOnce — один круг раскрытия: вызовы функций и eval/source текста
// заменены; edited=false — заменять нечего
func (s *inlineState) inlineOnce(text string, file *syntax.File) (string, bool) {
	functions := scriptFunctions(file)
	pending := heredocLines(file)
	var edits []textEdit
	s.walkCalls(text, file, func(stmt *syntax.Stmt, n *syntax.CallExpr, name string) bool {
		start, end := int(n.Pos().Offset()), int(n.End().Offset())
		if slices.ContainsFunc(pending, func(span [2]int) bool { return span[0] < start && start < span[1] }) {
			s.leave(text, stmt, n, name, functions[name], "вызов функции стоит на строке с here-doc")
			return true
		}
		if bodies, ok := functions[name]; ok {
			inline, ok := inlineFunctionCall(text, n, bodies)
			if !ok {
				s.leave(text, stmt, n, name, bodies, "тело функции сдвигает параметры или берёт их с модификатором (shift, ${@:2})")
				return true
			}
			s.expanded[name] = true
			edits = append(edits, textEdit{start, end, inline})
			return false
		}
		if script, ok := sourcedText(text, n, name); ok {
			edits = append(edits, textEdit{start, end, "{ " + script + "\n}"})
			return false
		}
		return true
	})
	if len(edits) == 0 {
		return text, false
	}
	return applyEdits(text, edits), true
}

// markLeft — все вызовы функций в тексте остаются нераскрытыми по причине
// reason
func (s *inlineState) markLeft(text string, file *syntax.File, reason string) {
	functions := scriptFunctions(file)
	s.walkCalls(text, file, func(stmt *syntax.Stmt, n *syntax.CallExpr, name string) bool {
		s.leave(text, stmt, n, name, functions[name], reason)
		return true
	})
}

// leave — вызов n функции name (команда stmt) не раскрыт; причина отказа
// — если в словах вызова есть claude (и в тексте `bash -c '…'`), или
// оболочка, а на входе команды here-doc или here-string с claude, или у
// вызова префикс, а в теле claude. Оболочка в словах без входа с claude —
// значение опции (`parse --shell bash`) или вызов с файлом: не отказ
func (s *inlineState) leave(text string, stmt *syntax.Stmt, n *syntax.CallExpr, name string, bodies []*syntax.Stmt, reason string) {
	if len(bodies) == 0 {
		return
	}
	s.left[name] = true
	prefixed := len(n.Assigns) > 0 && slices.ContainsFunc(bodies, func(body *syntax.Stmt) bool {
		return tmuxClientWord().MatchString(text[body.Pos().Offset():body.End().Offset()])
	})
	client, shell := wordsRunClientOrShell(n.Args[1:])
	if client || prefixed || shell && stmt != nil && slices.ContainsFunc(stmt.Redirs, func(r *syntax.Redirect) bool {
		return redirectMentionsClient(text, r)
	}) {
		s.reasons[reason] = true
	}
}

// redirectMentionsClient — here-doc или here-string с claude в тексте
func redirectMentionsClient(text string, r *syntax.Redirect) bool {
	switch {
	case r.Hdoc != nil:
		return tmuxClientWord().MatchString(text[r.Hdoc.Pos().Offset():r.Hdoc.End().Offset()])
	case r.Op == syntax.WordHdoc:
		return tmuxClientWord().MatchString(text[r.Word.Pos().Offset():r.Word.End().Offset()])
	}
	return false
}

// blankBodies — тела раскрытых функций без нераскрытых вызовов становятся
// `{ :; }`: "$@" в объявлении разбор счёл бы неизвестной командой
func (s *inlineState) blankBodies(text string, file *syntax.File) string {
	var edits []textEdit
	syntax.Walk(file, func(node syntax.Node) bool {
		fn, ok := node.(*syntax.FuncDecl)
		if !ok || fn.Name == nil || fn.Body == nil {
			return true
		}
		if s.expanded[fn.Name.Value] && !s.left[fn.Name.Value] {
			body, _ := functionBody(fn)
			edits = append(edits, textEdit{int(body.Pos().Offset()), int(body.End().Offset()), "{ :; }"})
		}
		return true
	})
	return applyEdits(text, edits)
}

// sourcedText — текст, который eval литералами или `. <(echo '…')`
// исполняет в той же оболочке, если в нём объявлена функция или есть
// claude: раскрытый на месте, он судится вместе с командой
func sourcedText(text string, n *syntax.CallExpr, name string) (string, bool) {
	if len(n.Assigns) != 0 || len(n.Args) < 2 {
		return "", false
	}
	var script string
	switch name {
	case "eval":
		values := make([]string, 0, len(n.Args)-1)
		for _, arg := range n.Args[1:] {
			value, literal := literalValue(arg)
			if !literal {
				return "", false
			}
			values = append(values, value)
		}
		script = strings.Join(values, " ")
	case ".", "source":
		if len(n.Args) != 2 || len(n.Args[1].Parts) != 1 {
			return "", false
		}
		proc, ok := n.Args[1].Parts[0].(*syntax.ProcSubst)
		if !ok || proc.Op != syntax.CmdIn {
			return "", false
		}
		produced := producedText(text, proc.Stmts)
		if produced.opaque {
			return "", false
		}
		script = produced.text
	default:
		return "", false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		// error-masked-as-false-bool: safe — неразобранный текст остаётся вызовом eval или source, как до раскрытия
		return "", false
	}
	defines := false
	syntax.Walk(file, func(node syntax.Node) bool {
		_, fn := node.(*syntax.FuncDecl)
		defines = defines || fn
		return !defines
	})
	return script, defines || tmuxClientWord().MatchString(script)
}

// matchingCalls — вызовы shellcmd для вызова n разбора mvdan: по смещению
// имени, а вызов с именем из переменной (`x=f; $x`, `c=:; $c`) shellcmd
// отдаёт без смещения — он узнаётся по тексту слов (Raw)
func matchingCalls(script string, n *syntax.CallExpr, calls []shellcmd.Call) []*shellcmd.Call {
	start, end := int(n.Args[0].Pos().Offset()), int(n.End().Offset())
	raw := ""
	if start >= 0 && start <= end && end <= len(script) {
		raw = script[start:end]
	}
	var found []*shellcmd.Call
	for i := range calls {
		c := &calls[i]
		if c.Offset == start || c.Offset < 0 && raw != "" && c.Raw == raw {
			found = append(found, c)
		}
	}
	return found
}

// callProgramName — имя программы вызова: литерал без кавычек и обратной
// косой черты (`\readonly`, `\f`, `'f'`) или имя, которое shellcmd дал
// вызову с именем из переменной; known=false — имя не определить или у
// одинакового текста разные имена
func callProgramName(script string, n *syntax.CallExpr, calls []shellcmd.Call) (string, bool) {
	if _, literal := literalValue(n.Args[0]); literal {
		value, err := shellStaticValue(n.Args[0])
		return value, err == nil
	}
	name, found := "", false
	for _, c := range matchingCalls(script, n, calls) {
		if c.Name == "" || strings.ContainsAny(c.Name, "$`") || found && c.Name != name {
			return "", false
		}
		name, found = c.Name, true
	}
	return name, found
}

// wordsRunClientOrShell — среди литеральных слов вызова есть claude:
// слово-имя клиента или, после слова оболочки, слово текста скрипта с
// claude (`bash -c 'claude …'`); shell — есть слово оболочки. Текст
// сообщения с claude (`say INFO "claude finished"`) — не клиент
func wordsRunClientOrShell(words []*syntax.Word) (client, shell bool) {
	for _, w := range words {
		value, literal := literalValue(w)
		if !literal {
			continue
		}
		client = client || clientDialect(filepath.Base(value)) == "claude" || shell && tmuxClientWord().MatchString(value)
		shell = shell || isShellName(filepath.Base(value))
	}
	return client, shell
}

// callArgument — слово вызова: исходный текст и значение, если оно литерал
type callArgument struct {
	text, value string
	literal     bool
	word        *syntax.Word
	src         string
	// variadic — bash может раскрыть слово в несколько слов или ни в одно
	variadic bool
}

// wordCountVaries — слово, которое bash раскрывает в несколько слов или ни
// в одно: фигурные скобки, глоб, подстановка без кавычек, "$@", "${a[@]}"
func wordCountVaries(w *syntax.Word) bool {
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "{*?[") {
				return true
			}
		case *syntax.SglQuoted, *syntax.ProcSubst:
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if param, isParam := inner.(*syntax.ParamExp); isParam && listParam(param) {
					return true
				}
			}
		default:
			return true
		}
	}
	return false
}

// listParam — "$@" или "${a[@]}" (с модификаторами): в кавычках — список слов
func listParam(p *syntax.ParamExp) bool {
	if p.Param != nil && p.Param.Value == "@" {
		return true
	}
	if p.Index == nil {
		return false
	}
	index, isWord := p.Index.(*syntax.Word)
	if !isWord || len(index.Parts) != 1 {
		return false
	}
	lit, isLit := index.Parts[0].(*syntax.Lit)
	return isLit && lit.Value == "@"
}

// countUnknown — значение позиционного параметра p зависит от числа слов,
// в которое bash раскроет слова вызова: после слова, которое раскрывается
// в несколько слов или ни в одно, не известны $N, $# и разделители "$*"
// (joined — параметр склеивает слова в одно: "$*", часть слова, here-doc)
func countUnknown(p *syntax.ParamExp, args []callArgument, joined bool) bool {
	variadic := func(a callArgument) bool { return a.variadic }
	switch name := p.Param.Value; name {
	case "@", "*":
		return joined && slices.ContainsFunc(args, variadic)
	case "#":
		return slices.ContainsFunc(args, variadic)
	default:
		i, isNumber := positionalNumber(name)
		return !isNumber || slices.ContainsFunc(args[:min(i, len(args))], variadic)
	}
}

// quotedArgs — слова вызова текстом внутри двойных кавычек (heredoc —
// внутри тела here-doc без кавычек): подстановки остаются подстановками
func quotedArgs(args []callArgument, heredoc bool) (string, bool) {
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")
	if heredoc {
		esc = strings.NewReplacer(`\`, `\\`, `$`, `\$`, "`", "\\`")
	}
	texts := make([]string, len(args))
	for i, a := range args {
		if a.literal {
			texts[i] = esc.Replace(a.value)
			continue
		}
		var b strings.Builder
		for _, part := range a.word.Parts {
			switch p := part.(type) {
			case *syntax.Lit:
				if strings.Contains(p.Value, `\`) {
					return "", false
				}
				b.WriteString(esc.Replace(p.Value))
			case *syntax.SglQuoted:
				if p.Dollar {
					return "", false
				}
				b.WriteString(esc.Replace(p.Value))
			case *syntax.DblQuoted:
				if len(p.Parts) == 0 {
					continue
				}
				inner := a.src[p.Parts[0].Pos().Offset():p.Parts[len(p.Parts)-1].End().Offset()]
				if heredoc && strings.Contains(inner, `\`) {
					return "", false
				}
				b.WriteString(inner)
			case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp:
				b.WriteString(a.src[p.Pos().Offset():p.End().Offset()])
			default:
				return "", false
			}
		}
		texts[i] = b.String()
	}
	return strings.Join(texts, " "), true
}

// inlineFunctionCall — `{ тело; }` для вызова n функции с телами bodies
// (объявленной не раз — все тела подряд); ok=false — тело не раскрыть
func inlineFunctionCall(text string, n *syntax.CallExpr, bodies []*syntax.Stmt) (string, bool) {
	args := make([]callArgument, len(n.Args)-1)
	for i, w := range n.Args[1:] {
		value, literal := literalValue(w)
		args[i] = callArgument{text[w.Pos().Offset():w.End().Offset()], value, literal, w, text, wordCountVaries(w)}
	}
	prefix := strings.TrimSpace(text[n.Pos().Offset():n.Args[0].Pos().Offset()])
	parts := make([]string, 0, len(bodies))
	for _, body := range bodies {
		part, ok := substituteFunctionBody(text, body, args, prefix)
		if !ok {
			return "", false
		}
		parts = append(parts, part)
	}
	return "{ " + strings.Join(parts, "\n") + "\n}", true
}

// substituteFunctionBody — текст тела функции со словами вызова на месте
// позиционных параметров и префиксом вызова перед его командами; ok=false
// — тело сдвигает или переопределяет параметры (shift, set --, getopts)
// или берёт их с модификатором (${@:2}, ${1:-x})
func substituteFunctionBody(text string, body *syntax.Stmt, args []callArgument, prefix string) (string, bool) {
	start := int(body.Pos().Offset())
	var edits []textEdit
	quoting := map[*syntax.ParamExp]paramQuoting{}
	ok := true
	syntax.Walk(body, func(node syntax.Node) bool {
		if !ok {
			return false
		}
		switch n := node.(type) {
		case *syntax.FuncDecl:
			return false
		case *syntax.CallExpr:
			ok = !shiftsPositional(n)
			if takesCallPrefix(n, prefix) {
				at := int(n.Pos().Offset()) - start
				edits = append(edits, textEdit{at, at, prefix + " "})
			}
		case *syntax.Redirect:
			// тело here-doc без кавычек: bash раскрывает в нём $1
			if n.Hdoc != nil {
				markParams(n.Hdoc.Parts, quoting, inHeredoc)
			}
		case *syntax.Word:
			if quoting[firstParam(n)] == inHeredoc {
				break
			}
			if with, whole, wholeOK := wholeWordPositional(text, n, args); whole {
				ok = wholeOK
				edits = append(edits, textEdit{int(n.Pos().Offset()) - start, int(n.End().Offset()) - start, with})
				return false
			}
			for _, part := range n.Parts {
				if dq, isDq := part.(*syntax.DblQuoted); isDq {
					markParams(dq.Parts, quoting, inDoubleQuotes)
				}
			}
		case *syntax.ParamExp:
			if !positionalParam(n) {
				return true
			}
			with, known, simple := partPositional(n, args, quoting[n])
			ok = simple
			if known {
				edits = append(edits, textEdit{int(n.Pos().Offset()) - start, int(n.End().Offset()) - start, with})
			}
		}
		return ok
	})
	if !ok {
		return "", false
	}
	return applyEdits(text[start:body.End().Offset()], edits), true
}

// takesCallPrefix — перед командой n тела ставится префикс вызова функции
// (`A=x f`): у специальных встроенных и declare, typeset, local он
// остался бы в оболочке после команды
func takesCallPrefix(n *syntax.CallExpr, prefix string) bool {
	if prefix == "" || len(n.Args) == 0 {
		return false
	}
	name, literal := literalValue(n.Args[0])
	return !literal || !posixSpecialBuiltins()[name] && !slices.Contains([]string{"declare", "typeset", "local"}, name)
}

// markParams — параметры среди частей parts стоят в месте where
func markParams(parts []syntax.WordPart, quoting map[*syntax.ParamExp]paramQuoting, where paramQuoting) {
	for _, part := range parts {
		if p, isParam := part.(*syntax.ParamExp); isParam {
			quoting[p] = where
		}
	}
}

// paramQuoting — где стоит параметр: без кавычек, в двойных кавычках или
// в теле here-doc без кавычек
type paramQuoting int

const (
	bareParam paramQuoting = iota
	inDoubleQuotes
	inHeredoc
)

// firstParam — параметр первой части слова (тело here-doc — слово из
// частей; в нём подставляются части, а не слово целиком)
func firstParam(w *syntax.Word) *syntax.ParamExp {
	if len(w.Parts) > 0 {
		if p, ok := w.Parts[0].(*syntax.ParamExp); ok {
			return p
		}
	}
	return nil
}

// shiftsPositional — команда сдвигает или задаёт позиционные параметры
func shiftsPositional(n *syntax.CallExpr) bool {
	if len(n.Args) == 0 {
		return false
	}
	name, literal := literalValue(n.Args[0])
	if !literal {
		return false
	}
	switch name {
	case "shift", "getopts":
		return true
	case "set":
		for i := 1; i < len(n.Args); i++ {
			value, literal := literalValue(n.Args[i])
			if !literal || value == "--" || value == "-" || !strings.HasPrefix(value, "-") && !strings.HasPrefix(value, "+") {
				return true
			}
			if value == "-o" || value == "+o" {
				// имя опции: set -o pipefail
				i++
			}
		}
	}
	return false
}

// positionalParam — $@, $*, $#, $1… (не $0)
func positionalParam(p *syntax.ParamExp) bool {
	if p.Param == nil {
		return false
	}
	name := p.Param.Value
	if name == "@" || name == "*" || name == "#" {
		return true
	}
	_, isNumber := positionalNumber(name)
	return isNumber
}

// positionalNumber — номер позиционного параметра $1, ${2}…; false — имя
// не номер параметра
func positionalNumber(name string) (int, bool) {
	n, err := strconv.Atoi(name)
	if err != nil {
		// error-masked-as-false-bool: safe — имя параметра не из цифр ($@, $x) — ответ «не номер», а не сбой: Atoi здесь и есть проверка
		return 0, false
	}
	return n, n > 0
}

// positionalArgs — слова вызова, из которых bash берёт значение параметра
// name: все для $@ и $*, одно (или ни одного за концом слов) для $N;
// false — параметр не $@, $* или $N
func positionalArgs(name string, args []callArgument) ([]callArgument, bool) {
	if name == "@" || name == "*" {
		return args, true
	}
	i, isNumber := positionalNumber(name)
	if !isNumber {
		return nil, false
	}
	if i > len(args) {
		return nil, true
	}
	return args[i-1 : i], true
}

// plainParam — параметр без модификаторов: $x, ${x}, "$x"
func plainParam(p *syntax.ParamExp) bool {
	return !p.Excl && !p.Length && !p.Width && p.Index == nil && p.Slice == nil && p.Repl == nil && p.Exp == nil && p.NestedParam == nil
}

// wholeWordPositional — слово из одного позиционного параметра ("$@", $1,
// "${2}") и текст на его месте; whole=false — слово не такое
func wholeWordPositional(text string, w *syntax.Word, args []callArgument) (with string, whole, ok bool) {
	parts := w.Parts
	inQuotes := false
	if len(parts) == 1 {
		if dq, isDq := parts[0].(*syntax.DblQuoted); isDq {
			parts, inQuotes = dq.Parts, true
		}
	}
	if len(parts) != 1 {
		return "", false, true
	}
	p, isParam := parts[0].(*syntax.ParamExp)
	if !isParam || !positionalParam(p) {
		return "", false, true
	}
	if countUnknown(p, args, inQuotes && p.Param.Value == "*") {
		return "", true, false
	}
	if def, isDefault := defaultExpansion(p); isDefault {
		// "${@:-true}", ${1-x}: без слов вызова — слово по умолчанию
		if !positionalSet(p, args, def.Op == syntax.DefaultUnsetOrNull) {
			if def.Word == nil {
				return "''", true, true
			}
			with = text[def.Word.Pos().Offset():def.Word.End().Offset()]
			if inQuotes {
				with = `"` + with + `"`
			}
			return with, true, true
		}
	} else if !plainParam(p) {
		return "", true, false
	}
	switch name := p.Param.Value; name {
	case "@":
		return joinArgumentTexts(args), true, true
	case "*":
		if !inQuotes {
			return joinArgumentTexts(args), true, true
		}
		value, literal := joinArgumentValues(args)
		if !literal {
			joined, ok := quotedArgs(args, false)
			return "\"" + joined + "\"", true, ok
		}
		return ShellQuote(value), true, true
	case "#":
		return strconv.Itoa(len(args)), true, true
	default:
		i, isNumber := positionalNumber(name)
		if !isNumber {
			return "", true, false
		}
		if i > len(args) {
			return "''", true, true
		}
		return args[i-1].text, true, true
	}
}

// defaultExpansion — ${x-слово} или ${x:-слово} без других модификаторов
func defaultExpansion(p *syntax.ParamExp) (*syntax.Expansion, bool) {
	if p.Exp == nil || p.Exp.Op != syntax.DefaultUnset && p.Exp.Op != syntax.DefaultUnsetOrNull {
		return nil, false
	}
	plain := *p
	plain.Exp = nil
	return p.Exp, plainParam(&plain)
}

// positionalSet — параметр задан словами вызова (с nonEmpty — и не пуст;
// значение подстановки считается непустым)
func positionalSet(p *syntax.ParamExp, args []callArgument, nonEmpty bool) bool {
	empty := func(a callArgument) bool { return a.literal && a.value == "" }
	switch name := p.Param.Value; name {
	case "@", "*":
		return len(args) > 0 && !(nonEmpty && len(args) == 1 && empty(args[0]))
	case "#":
		return true
	default:
		i, isNumber := positionalNumber(name)
		return isNumber && i <= len(args) && !(nonEmpty && empty(args[i-1]))
	}
}

// partPositional — позиционный параметр внутри большего слова ("+ $*",
// x$1) или тела here-doc: значение слов вызова, если они литералы, в
// кавычках по месту; в двойных кавычках и here-doc слово с подстановкой —
// её текстом (quotedArgs). known=false — значение не известно, параметр
// остаётся как есть; ok=false — слово не собрать
func partPositional(p *syntax.ParamExp, args []callArgument, quoting paramQuoting) (with string, known, ok bool) {
	if !plainParam(p) || countUnknown(p, args, true) {
		return "", false, false
	}
	value := strconv.Itoa(len(args))
	if p.Param.Value != "#" {
		selected, isPositional := positionalArgs(p.Param.Value, args)
		if !isPositional {
			return "", false, false
		}
		joined, literal := joinArgumentValues(selected)
		if !literal {
			if quoting == bareParam {
				return "", false, true
			}
			// в кавычках и here-doc — текст слов с подстановками
			quoted, ok := quotedArgs(selected, quoting == inHeredoc)
			return quoted, ok, ok
		}
		value = joined
	}
	switch quoting {
	case inDoubleQuotes:
		return strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(value), true, true
	case inHeredoc:
		// кавычки в теле here-doc — буквы: экранируются только \, $ и `
		return strings.NewReplacer(`\`, `\\`, `$`, `\$`, "`", "\\`").Replace(value), true, true
	}
	return ShellQuote(value), true, true
}

func joinArgumentTexts(args []callArgument) string {
	texts := make([]string, len(args))
	for i, a := range args {
		texts[i] = a.text
	}
	return strings.Join(texts, " ")
}

func joinArgumentValues(args []callArgument) (string, bool) {
	values := make([]string, len(args))
	for i, a := range args {
		if !a.literal {
			return "", false
		}
		values[i] = a.value
	}
	return strings.Join(values, " "), true
}

// ShellQuote — value в одинарных кавычках POSIX sh: одно слово с этим
// значением
func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// stdinScript — текст, который оболочка читает со stdin как скрипт: тело
// here-doc, here-string, вывод echo, printf, cat <<EOF перед ней в
// конвейере (и через подоболочку, группу, tee) или в `< <(…)`. text —
// восстановленная часть; opaque — часть из литералов команды не
// восстановить (echo -e, printf с другим форматом, here-string с
// подстановкой); вывод другой программы (curl, cat файла) — как скрипт в
// файле (`bash s.sh`): вне разбора. source — исходный текст входа
type stdinScript struct {
	text   string
	source string
	opaque bool
}

// stdinProbeName — имя команды-метки: shellcmd отдаёт её вызовом с
// оболочкой в Via, только если оболочка читает скрипт со stdin
const stdinProbeName = "__chooks_stdin_probe"

// shellStdinScripts — скрипты на stdin оболочек команды (вложенные тексты
// bash -c судит своя рекурсия). Вход файлом (`bash < s.sh`) — вне разбора.
// calls — вызовы shellcmd той же команды
func shellStdinScripts(command string, file *syntax.File, calls []shellcmd.Call) []stdinScript {
	var scripts []stdinScript
	var stack []syntax.Node
	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if stmt, ok := node.(*syntax.Stmt); ok {
			if call, isCall := stmt.Cmd.(*syntax.CallExpr); isCall && readsStdinScript(command, call, calls) {
				if script, ok := stdinScriptOf(command, stmt, stack); ok {
					scripts = append(scripts, script)
				}
			}
		}
		stack = append(stack, node)
		return true
	})
	return scripts
}

// readsStdinScript — вызов запускает оболочку (и за обёртками: sudo,
// command, \bash, ssh host), которая читает скрипт со stdin. Решает
// shellcmd: вызов с here-doc из команды-метки отдаёт метку вызовом с
// оболочкой в Via, только если оболочка исполняет stdin (не -c, не файл
// скрипта, не -n); -xo pipefail и прочие слитные опции он знает
func readsStdinScript(command string, call *syntax.CallExpr, calls []shellcmd.Call) bool {
	start, end := int(call.Pos().Offset()), int(call.End().Offset())
	shell := false
	for i := range calls {
		shell = shell || calls[i].Offset >= start && calls[i].Offset < end && isShellName(calls[i].Name)
	}
	if !shell {
		return false
	}
	probe, err := shellcmd.Calls(command[start:end] + " <<'__CHOOKS_STDIN__'\n" + stdinProbeName + "\n__CHOOKS_STDIN__\n")
	if err != nil {
		// error-masked-as-false-bool: safe — вызовы оболочки с claude в stdin shellcmd отдал во внешнем разборе, их судит цикл вызовов
		return false
	}
	for i := range probe {
		if via := probe[i].Via; probe[i].Name == stdinProbeName && len(via) > 0 && isShellName(via[len(via)-1]) {
			return true
		}
	}
	return false
}

// stdinScriptOf — скрипт на stdin оболочки stmt: её перенаправление, иначе
// перенаправление или конвейер объемлющей команды (stack — предки stmt).
// Оболочку в теле функции судит раскрытый вызов функции
func stdinScriptOf(command string, stmt *syntax.Stmt, stack []syntax.Node) (stdinScript, bool) {
	if r := lastStdinRedirect(stmt); r != nil {
		return redirectScript(command, r)
	}
	child := syntax.Node(stmt)
	for i := len(stack) - 1; i >= 0; i-- {
		switch n := stack[i].(type) {
		case *syntax.Stmt:
			if r := lastStdinRedirect(n); r != nil {
				return redirectScript(command, r)
			}
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				// `echo … | tee f | bash`: вход tee идёт дальше по конвейеру
				tee, isCall := n.X.Cmd.(*syntax.CallExpr)
				if child == syntax.Node(n.Y) && !(isCall && teeCall(tee) && lastStdinRedirect(n.X) == nil) {
					return producerScript(command, []*syntax.Stmt{n.X})
				}
			}
		case *syntax.FuncDecl:
			if body, _ := functionBody(n); stmt.Pos().Offset() >= body.Pos().Offset() && stmt.End().Offset() <= body.End().Offset() {
				return stdinScript{}, false
			}
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return stdinScript{}, false
		}
		child = stack[i]
	}
	return stdinScript{}, false
}

// lastStdinRedirect — последнее перенаправление stdin команды
func lastStdinRedirect(stmt *syntax.Stmt) *syntax.Redirect {
	var found *syntax.Redirect
	for _, r := range stmt.Redirs {
		if r.N != nil && r.N.Value != "0" {
			continue
		}
		switch r.Op {
		case syntax.RdrIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc, syntax.RdrInOut:
			found = r
		}
	}
	return found
}

func redirectScript(command string, r *syntax.Redirect) (stdinScript, bool) {
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc:
		if r.Hdoc == nil {
			return stdinScript{}, false
		}
		body := command[r.Hdoc.Pos().Offset():r.Hdoc.End().Offset()]
		source := body
		if _, literal := literalValue(r.Word); literal && !strings.ContainsAny(command[r.Word.Pos().Offset():r.Word.End().Offset()], `'"\`) {
			// тело без кавычек у ограничителя: bash снимает \$, \`, \\ и
			// \<перевод строки>, подстановки остаются текстом скрипта; вывод
			// $(…) с claude — тоже текст скрипта, но его не восстановить
			if substitutionMentionsClient(command, r.Hdoc) {
				return stdinScript{source: source, opaque: true}, true
			}
			body = strings.NewReplacer("\\\n", "", `\$`, "$", "\\`", "`", `\\`, `\`).Replace(body)
		}
		if r.Op == syntax.DashHdoc {
			lines := strings.Split(body, "\n")
			for i := range lines {
				lines[i] = strings.TrimLeft(lines[i], "\t")
			}
			body = strings.Join(lines, "\n")
		}
		return stdinScript{text: body, source: source}, true
	case syntax.WordHdoc:
		source := command[r.Word.Pos().Offset():r.Word.End().Offset()]
		value, literal := literalValue(r.Word)
		if !literal {
			return stdinScript{source: source, opaque: true}, true
		}
		return stdinScript{text: value, source: source}, true
	case syntax.RdrIn:
		if len(r.Word.Parts) == 1 {
			if proc, ok := r.Word.Parts[0].(*syntax.ProcSubst); ok && proc.Op == syntax.CmdIn {
				return producerScript(command, proc.Stmts)
			}
		}
	}
	// вход файлом: скрипт в файле вне разбора
	return stdinScript{}, false
}

// substitutionMentionsClient — в словe w есть $(…) с claude или cl
func substitutionMentionsClient(command string, w *syntax.Word) bool {
	for _, part := range w.Parts {
		if subst, isSubst := part.(*syntax.CmdSubst); isSubst {
			text := command[subst.Pos().Offset():subst.End().Offset()]
			if strings.Contains(text, "claude") || tmuxClientWord().MatchString(text) {
				return true
			}
		}
	}
	return false
}

// producerScript — скрипт, который команды stmts выводят в stdin оболочки
func producerScript(command string, stmts []*syntax.Stmt) (stdinScript, bool) {
	if len(stmts) == 0 {
		return stdinScript{}, false
	}
	script := producedText(command, stmts)
	script.source = command[stmts[0].Pos().Offset():stmts[len(stmts)-1].End().Offset()]
	return script, true
}

// producedText — вывод команд: echo склеивает слова пробелом (слово с
// подстановкой — его исходным текстом без кавычек, как тело here-doc без
// кавычек); printf — с форматом '%s' или '%s\n' или без % и \; cat — тело
// своего here-doc; подоболочка и группа — вывод своих команд, `| tee файл`
// — вывод до tee. echo -e и printf с другим форматом — opaque; вывод
// другой программы в текст не входит
func producedText(command string, stmts []*syntax.Stmt) stdinScript {
	var text strings.Builder
	opaque := false
	for _, stmt := range stmts {
		part := stmtOutput(command, stmt)
		text.WriteString(part.text)
		opaque = opaque || part.opaque
	}
	return stdinScript{text: text.String(), opaque: opaque}
}

func stmtOutput(command string, stmt *syntax.Stmt) stdinScript {
	switch n := stmt.Cmd.(type) {
	case *syntax.Subshell:
		return producedText(command, n.Stmts)
	case *syntax.Block:
		return producedText(command, n.Stmts)
	case *syntax.BinaryCmd:
		if n.Op == syntax.Pipe {
			if tee, ok := n.Y.Cmd.(*syntax.CallExpr); ok && teeCall(tee) {
				return stmtOutput(command, n.X)
			}
		}
	case *syntax.CallExpr:
		if len(n.Args) == 0 {
			return stdinScript{}
		}
		name, literal := literalValue(n.Args[0])
		if !literal {
			return stdinScript{}
		}
		switch name {
		case "echo":
			return echoOutput(command, n.Args[1:])
		case "printf":
			return printfOutput(n.Args[1:])
		case "cat":
			if r := lastStdinRedirect(stmt); r != nil && len(n.Args) == 1 && r.Op != syntax.RdrIn {
				if script, ok := redirectScript(command, r); ok {
					return script
				}
			}
		}
	}
	return stdinScript{}
}

func teeCall(call *syntax.CallExpr) bool {
	name, literal := literalValue(call.Args[0])
	if !literal || name != "tee" {
		return false
	}
	for _, arg := range call.Args[1:] {
		value, literal := literalValue(arg)
		if !literal || strings.HasPrefix(value, "-") && value != "-a" {
			return false
		}
	}
	return true
}

func echoOutput(command string, args []*syntax.Word) stdinScript {
	newline := true
	for len(args) > 0 {
		option, literal := literalValue(args[0])
		if !literal || len(option) < 2 || option[0] != '-' || strings.Trim(option[1:], "neE") != "" {
			break
		}
		if strings.ContainsAny(option, "eE") {
			return stdinScript{opaque: true}
		}
		newline = false
		args = args[1:]
	}
	words := make([]string, len(args))
	for i, arg := range args {
		if value, literal := literalValue(arg); literal {
			words[i] = value
			continue
		}
		words[i] = unquotedSource(command, arg)
	}
	text := strings.Join(words, " ")
	if newline {
		text += "\n"
	}
	return stdinScript{text: text}
}

// unquotedSource — исходный текст слова без двойных кавычек вокруг частей
func unquotedSource(command string, w *syntax.Word) string {
	var b strings.Builder
	for _, part := range w.Parts {
		if dq, ok := part.(*syntax.DblQuoted); ok && len(dq.Parts) > 0 {
			b.WriteString(command[dq.Parts[0].Pos().Offset():dq.Parts[len(dq.Parts)-1].End().Offset()])
			continue
		}
		b.WriteString(command[part.Pos().Offset():part.End().Offset()])
	}
	return b.String()
}

func printfOutput(args []*syntax.Word) stdinScript {
	if len(args) == 0 {
		return stdinScript{}
	}
	values := make([]string, len(args))
	for i, arg := range args {
		value, literal := literalValue(arg)
		if !literal {
			return stdinScript{opaque: true}
		}
		values[i] = value
	}
	format, rest := values[0], values[1:]
	switch {
	case format == `%s` || format == `%s\n`:
		separator := ""
		if format == `%s\n` {
			separator = "\n"
		}
		if len(rest) == 0 {
			// формат без аргументов выводится один раз с пустым %s
			rest = []string{""}
		}
		var b strings.Builder
		for _, value := range rest {
			b.WriteString(value + separator)
		}
		return stdinScript{text: b.String()}
	case len(rest) == 0 && !strings.ContainsAny(format, `%\`):
		return stdinScript{text: format}
	}
	return stdinScript{opaque: true}
}

// stdinScriptCandidates — кандидаты скриптов на stdin оболочек команды:
// текст с claude судит judge, как вложенную команду (одинаковый текст —
// один раз); вход, который собран из литералов команды, но не
// восстанавливается (echo -e, printf с форматом), — отказ, если в нём есть
// claude. calls — вызовы shellcmd той же команды. Ошибка — mvdan/sh не
// разобрал команду, которую разобрал shellcmd: скрипты на stdin не найдены
func stdinScriptCandidates(command string, calls []shellcmd.Call, judge func(string) []modelCandidate) ([]modelCandidate, error) {
	// скрипт на stdin бывает только у вызова оболочки (readsStdinScript)
	if !runsShell(calls) {
		return nil, nil
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, fmt.Errorf("разбор команды для скриптов на stdin оболочки: %w", err)
	}
	var found []modelCandidate
	judged := map[string]bool{}
	opaque := false
	for _, script := range shellStdinScripts(command, file, calls) {
		// `\tclaude` из echo -e: имя клиента может стоять за
		// escape-последовательностью без границы слова
		opaque = opaque || script.opaque && (strings.Contains(script.source, "claude") || tmuxClientWord().MatchString(script.source))
		if !judged[script.text] && len(script.text) < len(command) && tmuxClientWord().MatchString(script.text) {
			judged[script.text] = true
			found = append(found, judge(script.text)...)
		}
	}
	if opaque {
		found = append(found, clientOptionCandidate("окружение не разобрано: скрипт с клиентом claude на входе оболочки собран echo -e или printf с форматом, его текст не восстановить; передай скрипт here-doc с кавычками (bash <<'EOF') или вызови claude напрямую"))
	}
	return found, nil
}

// runsShell — среди вызовов есть оболочка, в том числе за обёрткой (Via)
func runsShell(calls []shellcmd.Call) bool {
	for i := range calls {
		if isShellName(calls[i].Name) || slices.ContainsFunc(calls[i].Via, isShellName) {
			return true
		}
	}
	return false
}

// withoutRepeats — кандидаты more, кроме тех, что уже есть в found (каждый
// из found снимает одно совпадение): вызовы claude в here-doc shellcmd
// отдаёт и внешнему разбору, и разбору тела — причина не повторяется
func withoutRepeats(more, found []modelCandidate) []modelCandidate {
	have := map[modelCandidate]int{}
	for _, c := range found {
		have[c]++
	}
	var fresh []modelCandidate
	for _, c := range more {
		if have[c] > 0 {
			have[c]--
			continue
		}
		fresh = append(fresh, c)
	}
	return fresh
}
