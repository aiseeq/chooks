package tools

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// pythonGlobRoot — корень транскриптов, который скрипт обходит через glob;
// unit — номер каталога или файла под корнем, который называет один сеанс
// (projects/<проект>/<сеанс>) или один день (sessions/<год>/<месяц>/<день>)
type pythonGlobRoot struct {
	path string
	unit int
}

func pythonGlobRoots(codexRoots []string) []pythonGlobRoot {
	roots := []pythonGlobRoot{{transcriptsRoot, 1}}
	for _, root := range codexRoots {
		roots = append(roots, pythonGlobRoot{root, 2})
	}
	return roots
}

// pythonBase — неизвестное начало шаблона: переменная или вызов до первого
// литерала
const pythonBase = "\x00"

var (
	pythonName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^python[0-9.]*$`) })
	// pythonToken — комментарий или строка с префиксом (f, r, b); группы 1-4 —
	// текст строки
	pythonToken = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`#[^\n]*|(?:\b[rbfuRBFU]{1,2})?(?:"""((?s:.*?))"""|'''((?s:.*?))'''|"((?:\\.|[^"\\\n])*)"|'((?:\\.|[^'\\\n])*)')`)
	})
	// pythonGlobCall — группа 1: «glob.» — функция модуля, «.» — метод Path,
	// пусто — функция из from glob import glob; группа 2 — имя
	pythonGlobCall = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(\bglob\.|\.|\b)(i?glob|rglob)\s*\(`) })
	pythonIdent    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[\pL_]`) })
	patternBase    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(?:` + pythonBase + `|\{[^}]*\})`) })
	globClass      = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[[^\]]*\]`) })
)

// pythonWideGlob — корень транскриптов, который обходит через glob или rglob
// скрипт вызова calls[i]: python с -c, с текстом на stdin (heredoc, <<<) или с
// файлом, записанным раньше в той же команде.
// Пустая строка — обхода нет
func pythonWideGlob(calls []shellcmd.Call, i int, home string, codexRoots []string) string {
	if !pythonName().MatchString(calls[i].Name) {
		return ""
	}
	return wideGlobRoot(pythonScript(calls, i), home, pythonGlobRoots(codexRoots))
}

// unquoteScript — слово с подстановкой shellcmd отдаёт исходным текстом:
// внешние двойные кавычки сняты, экранирование внутри них раскрыто
func unquoteScript(word string) string {
	if len(word) < 2 || word[0] != '"' || word[len(word)-1] != '"' {
		return word
	}
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`, "\\`", "`").Replace(word[1 : len(word)-1])
}

// pythonScript — текст скрипта вызова calls[i]; пустая строка — текста в
// команде нет
func pythonScript(calls []shellcmd.Call, i int) string {
	c := &calls[i]
	for j := 0; j < len(c.Args); j++ {
		a := c.Args[j]
		switch {
		case a == "-":
			return inputText(c)
		case !strings.HasPrefix(a, "-"):
			return writtenText(calls[:i], a)
		case strings.HasPrefix(a, "--"):
			continue
		}
		// Связка коротких: -c берёт скрипт, -m — модуль, -W и -X — значение
		k := strings.IndexAny(a, "cmWX")
		if k < 0 {
			continue
		}
		rest := a[k+1:]
		if rest == "" && j+1 < len(c.Args) {
			j++
			rest = c.Args[j]
		}
		switch a[k] {
		case 'c':
			return unquoteScript(rest)
		case 'm':
			return ""
		}
	}
	return inputText(c)
}

// inputText — текст, поданный вызову на stdin в самой команде
func inputText(c *shellcmd.Call) string {
	for _, r := range slices.Backward(c.Redirs) {
		switch r.Op {
		case "<<", "<<-":
			return r.Body
		case "<<<":
			return unquoteScript(r.Target)
		}
	}
	return ""
}

// writtenText — текст файла file, записанного вызовами calls из heredoc (cat >
// f, tee f)
func writtenText(calls []shellcmd.Call, file string) string {
	for i := range slices.Backward(calls) {
		c := &calls[i]
		body := inputText(c)
		if body == "" {
			continue
		}
		if c.Name == "tee" && slices.ContainsFunc(c.Args, func(a string) bool { return sameScript(a, file) }) {
			return body
		}
		for _, write := range c.Writes() {
			if sameScript(write.Path, file) {
				return body
			}
		}
	}
	return ""
}

// sameScript — запись и запуск одного файла; если один из путей — от cwd, от ~
// или с переменной ($d/a.py), сличаются имена
func sameScript(a, b string) bool {
	a, b = strings.Trim(a, `"'`), strings.Trim(b, `"'`)
	if filepath.IsAbs(a) && filepath.IsAbs(b) && !strings.Contains(a+b, "$") {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Base(a) == filepath.Base(b)
}

type pythonLiteral struct {
	text       string
	start, end int
}

// pythonLiterals — строки скрипта и его же текст, где строки и комментарии
// забиты пробелами: скобки, запятые и вызовы в нём — только из кода
func pythonLiterals(script string) (literals []pythonLiteral, code string) {
	blank := []byte(script)
	for _, m := range pythonToken().FindAllStringSubmatchIndex(script, -1) {
		for i := m[0]; i < m[1]; i++ {
			blank[i] = ' '
		}
		for g := 2; g < len(m); g += 2 {
			if m[g] >= 0 {
				literals = append(literals, pythonLiteral{text: script[m[g]:m[g+1]], start: m[0], end: m[1]})
			}
		}
	}
	return literals, string(blank)
}

// wideGlobRoot — корень, который скрипт обходит целиком или по целому
// проекту: шаблон вызова glob содержит корень сам либо корень стоит в
// скрипте отдельной строкой (R = '~/.claude/projects'), а шаблон берёт все
// .jsonl. Шаблон в переменной (glob.glob(pat)) — любая строка скрипта с
// широким шаблоном под корнем. Связь переменных не прослеживается: подсказка
// ничего не запрещает
func wideGlobRoot(script, home string, roots []pythonGlobRoot) string {
	literals, code := pythonLiterals(script)
	bare, hasBare := bareGlobRoot(literals, code, home, roots)
	for _, m := range pythonGlobCall().FindAllStringSubmatchIndex(code, -1) {
		method := code[m[2]:m[3]] == "."
		recursive := code[m[4]:m[5]] == "rglob"
		pattern := globPattern(literals, code, m[1])
		if pattern == pythonBase {
			for _, l := range literals {
				if root, rest, ok := cutGlobRoot(l.text, home, roots); ok && wideGlob(rest, root.unit, recursive) {
					return root.path
				}
			}
			continue
		}
		if root, rest, ok := cutGlobRoot(pattern, home, roots); ok {
			if wideGlob(rest, root.unit, recursive) {
				return root.path
			}
			continue
		}
		if !hasBare {
			continue
		}
		// Корень в шаблоне — переменная в начале или {R} f-строки, с косой в
		// конце или без неё; без косой вообще (sid+'*.jsonl') это начало имени.
		// Шаблон функции glob без переменной в начале с корнем не связан
		if base := patternBase().FindString(pattern); base != "" {
			if pattern = pattern[len(base):]; !strings.Contains(pattern, "/") {
				continue
			}
		} else if !method {
			continue
		}
		pattern = strings.TrimPrefix(pattern, "/")
		if !strings.HasPrefix(pattern, "subagents/") && wideGlob(pattern, bare.unit, recursive) {
			return bare.path
		}
	}
	return ""
}

// bareGlobRoot — корень отдельной строкой скрипта: '~/.claude/projects',
// папка одного проекта под ним или части '.claude', 'projects' через запятую
// или косую
func bareGlobRoot(literals []pythonLiteral, code, home string, roots []pythonGlobRoot) (pythonGlobRoot, bool) {
	for i, l := range literals {
		text := strings.TrimSuffix(l.text, "/")
		for _, root := range roots {
			if before, ok := strings.CutSuffix(text, root.path); ok && ownHome(before, home) {
				return root, true
			}
			if before, ok := strings.CutSuffix(filepath.Dir(text), root.path); ok && root.path == transcriptsRoot && ownHome(before, home) && strings.HasPrefix(filepath.Base(text), "-") {
				return root, true
			}
			dir, name := filepath.Split(root.path)
			before, ok := strings.CutSuffix(text+"/", dir)
			if ok && ownHome(before, home) && i+1 < len(literals) && literals[i+1].text == name &&
				strings.Trim(code[l.end:literals[i+1].start], " \n,/") == "" {
				return root, true
			}
		}
	}
	return pythonGlobRoot{}, false
}

// globPattern — шаблон первого аргумента вызова, чья скобка открыта перед
// start: литералы подряд, запятая и косая между ними (join, Path / 'x') —
// «/», код до первого литерала — pythonBase (кроме обёртки: expanduser('…'),
// join('…')), код дальше — имя «{x}»
func globPattern(literals []pythonLiteral, code string, start int) string {
	end := argumentEnd(code, start)
	var b strings.Builder
	pos := start
	gap := func(to int) {
		text := code[pos:to]
		wrapper := to < end && b.Len() == 0 && strings.HasSuffix(strings.TrimRight(text, " \n"), "(")
		if !wrapper && pythonIdent().MatchString(text) {
			name := "{x}"
			if b.Len() == 0 {
				name = pythonBase
			} else if strings.ContainsAny(text[:strings.IndexFunc(text, isPythonIdent)], ",/") {
				b.WriteByte('/')
			}
			b.WriteString(name)
			text = text[strings.LastIndexFunc(text, isPythonIdent):]
		}
		if strings.ContainsAny(text, ",/") {
			b.WriteByte('/')
		}
	}
	for _, l := range literals {
		if l.start < start || l.end > end {
			continue
		}
		gap(l.start)
		b.WriteString(l.text)
		pos = l.end
	}
	gap(end)
	return b.String()
}

func isPythonIdent(r rune) bool {
	return pythonIdent().MatchString(string(r))
}

// argumentEnd — конец первого аргумента вызова: запятая или скобка на его
// уровне
func argumentEnd(code string, start int) int {
	depth := 0
	for i := start; i < len(code); i++ {
		switch code[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return len(code)
}

// ownHome — текст перед корнем ведёт в домашний каталог: он сам, ~, пусто или
// неизвестная часть; другой абсолютный путь — чужой или временный дом
func ownHome(before, home string) bool {
	if before == "" || before == "/" {
		return true
	}
	dir, ok := strings.CutSuffix(before, "/")
	return ok && (dir == home || !strings.HasPrefix(dir, "/") || strings.Contains(dir, "{"))
}

func cutGlobRoot(pattern, home string, roots []pythonGlobRoot) (root pythonGlobRoot, rest string, ok bool) {
	for _, r := range roots {
		if before, after, found := strings.Cut(pattern, r.path+"/"); found && ownHome(before, home) {
			return r, after, true
		}
	}
	return pythonGlobRoot{}, "", false
}

// wideGlob — шаблон под корнем берёт файлы всех сеансов: ни файл, ни
// каталог сеанса (дня) не назван. Только каталоги (projects/*) — не обход
func wideGlob(pattern string, unit int, recursive bool) bool {
	parts := strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return false
	}
	last := parts[len(parts)-1]
	if namedPart(last) {
		return false
	}
	if i := slices.Index(parts, "**"); i >= 0 {
		recursive = true
		parts = parts[:i]
	}
	if len(parts) > unit && namedPart(parts[unit]) {
		return false
	}
	return recursive || strings.HasSuffix(last, ".jsonl")
}

// namedPart — в части шаблона названо что-то кроме общего для всех
// транскриптов: 11111111*.jsonl — да, *.jsonl, agent-*.jsonl, [a-f]* — нет
func namedPart(part string) bool {
	part = strings.TrimSuffix(globClass().ReplaceAllString(part, ""), ".jsonl")
	for _, prefix := range []string{"agent-", "rollout-"} {
		part = strings.TrimPrefix(part, prefix)
	}
	return strings.Trim(part, "*?") != ""
}
