package tools

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

const (
	// ownChild — значение $!, свой потомок: задание (%…) kill пропускает
	ownChild = "%!"
	// unknownScriptPart — неизвестный кусок скрипта sh -c "…": kill с ним — отказ
	unknownScriptPart = "${CHOOKS_UNKNOWN}"
	// пределы: варианты слова и вызова, переменные в значениях переменных
	maxValues, maxValueDepth = 64, 4
)

// killValueRe — значение для kill: PID, свой потомок или сигнал (-$sig)
var killValueRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([0-9]+|%!|-[A-Z0-9]+)$`) })

// shellValues — значения переменных из текста одной оболочки. Порядок и
// ветвления не учитываются: берутся все значения, которые текст присваивает
// имени, и каждое проверяется как записанное прямо
type shellValues struct {
	file *syntax.File
	// unknown — чем заменить неизвестную часть слова; "" — слово не известно
	unknown string
}

// errUnknownValue — значение станет известно только при запуске
var errUnknownValue = errors.New("значение вычисляется при запуске")

func parseShellValues(text string) (*shellValues, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(text), "")
	return &shellValues{file: file}, err
}

// valuesAt — значения там, где стоит вызов c: в литеральном скрипте -c вокруг
// него или во всей команде. Ошибка — внутри ssh и у вызова без места в тексте
func (s *killScan) valuesAt(c shellcmd.Call) (*shellValues, error) {
	if c.Offset < 0 || slices.Contains(c.Via, "ssh") {
		return nil, errUnknownValue
	}
	v, err := parseShellValues(s.text)
	if err != nil {
		return nil, err
	}
	inner := v
	syntax.Walk(v.file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		for i := 1; ok && i < len(call.Args); i++ {
			text, at, literal := scriptText(call.Args[i])
			if literal && at <= c.Offset && c.Offset < at+len(text) && shellCOption().MatchString(call.Args[i-1].Lit()) {
				inner, err = parseShellValues(text)
			}
		}
		return inner == v
	})
	return inner, err
}

// signalArgs — слова kill или pkill со значениями вместо переменных: набор
// слов на каждый вариант. Что не известно, судится как написано
func (s *killScan) signalArgs(c shellcmd.Call, args []word) [][]word {
	written, variants := [][]word{args}, [][]word{{}}
	if !slices.ContainsFunc(args, func(w word) bool { return !w.literal }) || c.Name != "kill" && c.Name != "pkill" {
		return written
	}
	v, err := s.valuesAt(c)
	for _, a := range args {
		texts, ok := []string{a.text}, err == nil
		if ok && !a.literal {
			texts, ok = v.signalWord(c, a.text)
		}
		if !ok || len(variants)*len(texts) > maxValues {
			return written
		}
		var next [][]word
		for _, variant := range variants {
			for _, text := range texts {
				next = append(next, append(slices.Clone(variant), word{text: text, literal: true}))
			}
		}
		variants = next
	}
	return variants
}

// signalWord — варианты слова kill или pkill. Переменную шаблона pkill должна
// задать до него команда верхнего уровня: с пустой он задел бы больше
func (v *shellValues) signalWord(c shellcmd.Call, text string) ([]string, bool) {
	texts, err := v.word(text)
	known := err == nil
	if c.Name == "kill" {
		return texts, known && !slices.ContainsFunc(texts, func(t string) bool {
			return !killValueRe().MatchString(t) || t[0] == '-' && strings.TrimLeft(text, `"`)[0] != '-'
		})
	}
	for _, m := range nameVarRe().FindAllStringSubmatch(text, -1) {
		known = known && slices.ContainsFunc(v.file.Stmts, func(stmt *syntax.Stmt) bool {
			call, ok := stmt.Cmd.(*syntax.CallExpr)
			return ok && len(call.Args) == 0 && int(stmt.End().Offset()) <= c.Offset &&
				slices.ContainsFunc(call.Assigns, func(a *syntax.Assign) bool { return a.Name.Value == m[1] })
		})
	}
	return texts, known && !strings.Contains(text, "$!")
}

// unquotedSpecial — значение без кавычек, которое оболочка разделит или раскроет
func unquotedSpecial(value string) bool {
	return value == "" || strings.ContainsAny(value, " \t\n*?[{~\\")
}

// word — варианты слова в исходной записи
func (v *shellValues) word(text string) ([]string, error) {
	words, err := parseWords(text)
	if err != nil {
		return nil, err
	}
	if len(words) == 1 {
		if texts, known := v.parts(words[0].Parts, false, 0); known {
			return texts, nil
		}
	}
	return nil, errUnknownValue
}

// parts — варианты текста из частей слова
func (v *shellValues) parts(parts []syntax.WordPart, quoted bool, depth int) ([]string, bool) {
	out := []string{""}
	for _, part := range parts {
		values, known := []string(nil), true
		switch p := part.(type) {
		case *syntax.Lit:
			if values, known = []string{p.Value}, quoted || !unquotedSpecial(p.Value); quoted {
				// в кавычках \ снимается только перед $, `, ", \ и концом строки
				values[0] = strings.NewReplacer(`\\`, `\`, `\$`, `$`, "\\`", "`", `\"`, `"`, "\\\n", "").Replace(p.Value)
			}
		case *syntax.SglQuoted:
			values, known = []string{p.Value}, !p.Dollar
		case *syntax.DblQuoted:
			values, known = v.parts(p.Parts, true, depth)
		default:
			values, known = v.values(simpleParam(part), depth)
			known = known && (quoted || !slices.ContainsFunc(values, unquotedSpecial))
		}
		if !known && v.unknown != "" {
			values, known = []string{v.unknown}, true
		}
		if !known || len(out)*len(values) > maxValues {
			return nil, false
		}
		var next []string
		for _, head := range out {
			for _, tail := range values {
				next = append(next, head+tail)
			}
		}
		out = next
	}
	return out, true
}

// simpleParam — имя в $X, ${X} или $!; "" — другая подстановка
func simpleParam(part syntax.WordPart) string {
	p, ok := part.(*syntax.ParamExp)
	if !ok || p.Param == nil || p.Excl || p.Length || p.Width || p.Index != nil || p.Slice != nil || p.Repl != nil || p.Exp != nil || p.Names != 0 || p.NestedParam != nil {
		return ""
	}
	return p.Param.Value
}

// values — все значения из X=…, X=$! и for X in …; false — значение вычисляется
// или его пишет что-то ещё (read, unset, eval, source)
func (v *shellValues) values(name string, depth int) ([]string, bool) {
	if name == "!" {
		return []string{ownChild}, true
	}
	var out []string
	known := name != "" && depth < maxValueDepth
	add := func(w *syntax.Word) {
		values, ok := (&shellValues{file: v.file}).parts(w.Parts, false, depth+1)
		out, known = append(out, values...), known && ok
	}
	syntax.Walk(v.file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			if n.Name == nil || n.Name.Value != name || n.Naked {
				break
			}
			known = known && plainAssign(n)
			if n.Value != nil {
				add(n.Value)
			}
		case *syntax.ForClause:
			if iter, ok := n.Loop.(*syntax.WordIter); ok && iter.Name.Value == name {
				known = known && iter.InPos.IsValid()
				for _, item := range iter.Items {
					add(item)
				}
			}
		case *syntax.CallExpr:
			known = known && !writesVariable(n, name)
		}
		return known
	})
	slices.Sort(out)
	return slices.Compact(out), known && len(out) > 0
}

// plainAssign — X=значение целиком: не X+=…, не X[i]=… и не массив
func plainAssign(a *syntax.Assign) bool {
	return !a.Append && a.Index == nil && a.Array == nil
}

// writesVariable — вызов пишет name сам (read, unset) или исполняет чужой текст (eval, source)
func writesVariable(call *syntax.CallExpr, name string) bool {
	command, ok := shellEffectiveCommand(call.Args)
	if !ok {
		return false
	}
	return slices.Contains(environmentSourcing(), command) || shellVariableWriter(command) &&
		slices.ContainsFunc(call.Args, func(w *syntax.Word) bool { return w.Lit() == name })
}

// knownScripts — тексты скрипта sh -c со значениями вместо переменных и словом
// unknownScriptPart вместо неизвестных. Ошибка — такое слово стоит на месте команды
func (s *killScan) knownScripts(c shellcmd.Call, arg string) ([]string, error) {
	v, err := s.valuesAt(c)
	if err != nil {
		return nil, err
	}
	v.unknown = unknownScriptPart
	texts, err := v.word(arg)
	for _, text := range texts {
		calls, err := shellcmd.Calls(text)
		if err != nil {
			return nil, fmt.Errorf("разбор скрипта с подставленными значениями: %w", err)
		}
		for i := range calls {
			if name := calls[i].Name; name == "" || strings.ContainsAny(name, "${}") {
				return nil, errUnknownValue
			}
		}
	}
	return texts, err
}

// shellCOption опция -c оболочки, возможно в связке (-c, -ec, -lc): слово за
// ней — скрипт
var shellCOption = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^-[a-zA-Z]*c[a-zA-Z]*$`) })

// scriptText текст скрипта в слове 'текст' или "текст" без подстановок и
// \ — и место его начала: тогда места в нём совпадают с местами в команде
func scriptText(w *syntax.Word) (string, int, bool) {
	if len(w.Parts) != 1 {
		return "", 0, false
	}
	switch p := w.Parts[0].(type) {
	case *syntax.SglQuoted:
		if p.Dollar {
			return "", 0, false
		}
		return p.Value, int(p.Pos().Offset()) + 1, true
	case *syntax.DblQuoted:
		if len(p.Parts) != 1 {
			return "", 0, false
		}
		lit, ok := p.Parts[0].(*syntax.Lit)
		if !ok || strings.Contains(lit.Value, `\`) {
			return "", 0, false
		}
		return lit.Value, int(p.Pos().Offset()) + 1, true
	}
	return "", 0, false
}
