package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// Текст, который к моменту отправки собирает программа в той же команде, до
// запуска не узнать: python читает другие файлы, режет и склеивает их. Три
// приёмки подряд находили новый приём, которого разбор литералов не видел.
// Поэтому такая команда делится: одна команда готовит файл, следующая
// отправляет его, и хук читает с диска ровно то, что уйдёт.

// programWrites — программа пишет файл
var programWrites = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\.write(?:_text|_bytes|lines)?\(|json\.dump\(|,\s*(?:mode\s*=\s*)?["'][wax]b?\+?["']|["']r\+b?["']|\.save\(|writeFile(?:Sync)?\(|shutil\.|os\.(?:rename|replace)\(`)
})

// proseField — имя поля с текстом для людей в теле Jira и Bitbucket. Нет его
// в программе — она собирает переход, метки или исполнителя
var proseField = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(?:body|text|summary|description|comment|content)\b`)
})

// binaryFile — файл, из которого хук текст не достаёт и после отдельной
// подготовки: делить команду ради него незачем
func binaryFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".xlsx", ".docx", ".pptx", ".pdf", ".png", ".jpg", ".jpeg", ".zip":
		return true
	}
	return false
}

// computedInput — программа открывает файл по вычисленному пути: какой текст
// она из него возьмёт, до запуска не видно
var computedInput = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(?:open|Path|readFileSync)\(\s*(?:f["']|[^\s"'sfr)]|s[^y]|[fr][^"'])`)
})

// rebuiltBy — вызов до отправки, который меняет файл src не литералом из
// команды; "" — хук видит то, что уйдёт
func (p *commandPlan) rebuiltBy(src payloadSource) string {
	if binaryFile(src.raw) {
		return ""
	}
	abs := absPath(src.raw, src.cwd)
	literal, by := false, ""
	for i := range p.calls[:min(src.at, len(p.calls))] {
		if p.redirectsTo(i, src.raw, abs, ">", ">|", "&>") {
			// Файл заново пишет сама команда: heredoc, printf и jq видны в
			// ней, а у программы — только входы с путём в тексте
			literal, by = true, p.changesText(i)
			continue
		}
		if name := p.changes(i, src, abs, literal); name != "" {
			by = name
		}
	}
	return by
}

// rewords — sed или perl вызова i меняет слова текста: в его программе есть
// не-ASCII буквы. Файл на диске несёт прежний текст, а уйдёт новый
func (p *commandPlan) rewords(i int) bool {
	name := filepath.Base(p.calls[i].Name)
	return (name == "sed" || name == "perl") && slices.ContainsFunc(p.calls[i].Args, hasNonASCII)
}

// changesText — имя программы вызова i, чей вывод по самой команде не узнать
func (p *commandPlan) changesText(i int) string {
	if p.rewords(i) {
		return filepath.Base(p.calls[i].Name)
	}
	return p.hiddenInput(i)
}

// hiddenInput — имя программы вызова i, если она берёт текст из файла по
// вычисленному пути
func (p *commandPlan) hiddenInput(i int) string {
	name := filepath.Base(p.calls[i].Name)
	if !programName(name) {
		return ""
	}
	if text, ok := p.programText(i); ok && !computedInput().MatchString(text) {
		return ""
	}
	return name
}

func programName(name string) bool {
	return strings.HasPrefix(name, "python") || name == "node" || name == "ruby"
}

// redirectsTo — вызов i направляет вывод в файл raw (abs) одной из операций
func (p *commandPlan) redirectsTo(i int, raw, abs string, ops ...string) bool {
	return slices.ContainsFunc(p.calls[i].Redirs, func(r shellcmd.Redir) bool {
		return r.N != "2" && slices.Contains(ops, r.Op) && p.sameFile(p.path(r.Target, i, r.Tilde), i, raw, abs)
	})
}

func (p *commandPlan) sameFile(path string, i int, raw, abs string) bool {
	return path == raw || abs != "" && absPath(path, p.cwds[i]) == abs
}

// changes — имя вызова i, если он меняет src. literal — до него файл заново
// записала сама команда: программа, которая его не называет, не в счёт
func (p *commandPlan) changes(i int, src payloadSource, abs string, literal bool) string {
	name, words := filepath.Base(p.calls[i].Name), p.words(i)
	names := strings.Contains(p.inlineText(i), filepath.Base(src.raw))
	var changed bool
	switch {
	case p.redirectsTo(i, src.raw, abs, ">>", "&>>"):
		// К прежнему файлу дописывают: на диске лишь первая часть
		changed = !literal
	case name == "cp" || name == "mv" || name == "install":
		changed = len(words) > 0 && p.sameFile(words[len(words)-1], i, src.raw, abs)
	case name == "sed" || name == "perl":
		changed = p.editsInPlace(i, src.raw, abs)
	case name == "sub":
		// sub OLD NEW FILE с литералами применяет applyEdits
		changed = names && !slices.ContainsFunc(p.edits, func(e fileEdit) bool { return e.index == i && !e.computedNew })
	case programName(name):
		changed = (names || !literal && !src.optional) && p.programChanges(i, src.at)
	}
	if !changed {
		return ""
	}
	return name
}

// editsInPlace — sed -i или perl -i вызова i правит файл raw (abs)
func (p *commandPlan) editsInPlace(i int, raw, abs string) bool {
	return slices.ContainsFunc(p.written, func(w writtenFile) bool {
		return w.index == i && (w.raw == raw || abs != "" && w.abs == abs)
	})
}

// programChanges — программа вызова i пишет файлы с текстом для отправки at
// или её не прочитать
func (p *commandPlan) programChanges(i, at int) bool {
	text, ok := p.programText(i)
	return !ok || programWrites().MatchString(text) && (p.sendsWhole(at) || proseField().MatchString(text))
}

// sendsWhole — вызов at отправляет файл как текст целиком: док Google или
// письмо, а не поля Jira
func (p *commandPlan) sendsWhole(at int) bool {
	channel, _, _ := callOutbound(&p.calls[at])
	return channel != ""
}

// words — слова вызова i с раскрытыми путями
func (p *commandPlan) words(i int) []string {
	c := &p.calls[i]
	words := make([]string, len(c.Args))
	for ai, a := range c.Args {
		words[ai] = p.path(a, i, c.ArgTilde(ai))
	}
	return words
}

// inlineText — слова вызова i и его heredoc
func (p *commandPlan) inlineText(i int) string {
	parts := p.words(i)
	for _, r := range p.calls[i].Redirs {
		if r.Op == "<<" || r.Op == "<<-" {
			parts = append(parts, r.Body)
		}
	}
	return strings.Join(parts, "\n")
}

// programFile — место файла программы среди слов вызова c. false — программа
// стоит в самой команде или приходит на вход: python3 - f.md <<EOF, слова после
// «-» — её аргументы. У node и ruby файл — первое слово не опция
func programFile(c *shellcmd.Call) (int, bool) {
	if strings.HasPrefix(filepath.Base(c.Name), "python") {
		source, at, _ := shellcmd.PythonProgram(c.Args)
		return at, source == shellcmd.ScriptFile
	}
	at := slices.IndexFunc(c.Args, func(a string) bool { return a == "-" || !strings.HasPrefix(a, "-") })
	return at, at >= 0 && c.Args[at] != "-"
}

// programText — текст программы вызова i: из команды или из её файла
// (python3 build.py). false — файл не прочитать
func (p *commandPlan) programText(i int) (string, bool) {
	at, ok := programFile(&p.calls[i])
	if !ok {
		return p.inlineText(i), true
	}
	path := absPath(p.words(i)[at], p.cwds[i])
	if path == "" || unexpanded(path) || p.writtenBefore(i, p.words(i)[at], path) {
		return "", false
	}
	body, err := os.ReadFile(path)
	return string(body), err == nil
}
