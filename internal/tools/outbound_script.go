package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// Скрипт оболочки, который агент написал ради отправки: cat > post.sh <<'EOF'
// … EOF; bash post.sh. curl стоит в нём, и сама команда выглядит как запуск
// файла (приёмка 22.12, выборка: 5 команд за две недели)

// scriptDepth — сколько вложенных скриптов разбирать: скрипт зовёт скрипт
const scriptDepth = 2

// scriptOutbound — тексты людям из скрипта, который запускает вызов i
func (p *commandPlan) scriptOutbound(i, depth int) []Outbound {
	script, err := p.shellScript(i)
	if err != nil {
		return []Outbound{{Channel: "скрипт", Unreadable: []string{err.Error()}}}
	}
	if script == "" {
		return nil
	}
	// post.sh PROJ-1 'текст': текст бывает словом запуска
	args := proseOf(p.calls[i].Args)
	found := outboundTexts(script, p.cwds[i], p.home, depth)
	for j := range found {
		if found[j].Text == "" && args != "" {
			found[j].Unreadable = nil // текст тела — слова запуска
		}
		if args != "" {
			// Слова запуска уходят, может быть, и не в этот документ: его памяти и
			// исключений они не получают
			found[j].Document = ""
		}
		found[j].Text = joinOutbound(found[j].Text, args)
	}
	return found
}

// shellScript — текст скрипта, который запускает вызов i; "" — не скрипт или
// не разовый скрипт агента. Скрипты репозиториев (выкатка, перенос тикета)
// пишут людям по своему шаблону: его судить по этой сессии нельзя
func (p *commandPlan) shellScript(i int) (string, error) {
	raw := p.scriptPath(i)
	if raw == "" {
		return "", nil
	}
	abs := absPath(raw, p.cwds[i])
	for j := i - 1; j >= 0; j-- {
		if !p.redirectsTo(j, raw, abs, ">", ">|") {
			continue
		}
		for _, r := range p.calls[j].Redirs {
			if r.Op == "<<" || r.Op == "<<-" {
				return r.Body, nil
			}
		}
		return "", nil
	}
	if abs == "" || unexpanded(abs) || !agentFile(abs) {
		return "", nil
	}
	body, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil // запуск упадёт и ничего не отправит
	}
	if err != nil {
		return "", fmt.Errorf("скрипт отправки: %w", err)
	}
	return string(body), nil
}

// scriptPath — путь скрипта, который запускает вызов i; "" — не скрипт.
// bash -n только проверяет синтаксис
func (p *commandPlan) scriptPath(i int) string {
	c, words := &p.calls[i], p.words(i)
	raw := c.Name
	if first, _, _ := strings.Cut(c.Raw, " "); filepath.Base(first) == c.Name {
		raw = first // разбор оставляет в имени вызова только последнюю часть пути
	}
	switch filepath.Base(c.Name) {
	case "bash", "sh", "zsh", "source", ".":
		at := shellScriptIndex(c.Name, c.Args)
		if at < 0 {
			return ""
		}
		raw = words[at]
	default:
		if !strings.HasSuffix(raw, ".sh") {
			return ""
		}
		raw = p.path(raw, i, 0)
	}
	return raw
}

// shellScriptIndex — место файла скрипта в словах вызова; -1 — файла нет, или
// он не исполнится: -c, -n
func shellScriptIndex(shell string, args []string) int {
	if shell == "source" || shell == "." {
		if index, ok := shellcmd.SourceFile(args); ok {
			return index
		}
		return -1
	}
	source, index, _ := shellcmd.ShellScript(shell, args)
	if source != shellcmd.ScriptFile {
		return -1
	}
	return index
}

// agentFile — временный файл агента: scratchpad, /tmp, папка тикета
func agentFile(path string) bool {
	return strings.HasPrefix(path, "/tmp/") || strings.Contains(path, "/.cache/claude-tmp/") || strings.Contains(path, "/agent-data/")
}

// scriptCandidate — в команде может запускаться скрипт с отправкой
func scriptCandidate(command string) bool { return strings.Contains(command, ".sh") }

// addGluedSends — отправки через функцию, где аргументы приклеены к адресу:
// J(){ curl "$URL/rest/api/3/$@"; }; J "issue/PROJ-1/comment" -X POST -d "$b".
// Первое слово вызова продолжает адрес, остальные — опции curl. То же в виде
// "$URL/rest/api/3/$1" "${@:2}". $@ отдельным словом раскрывает сам разбор
func (p *commandPlan) addGluedSends(i int, cwd string, expand, match func(string) string) error {
	curl := &p.calls[i]
	at := slices.IndexFunc(curl.Args, func(a string) bool {
		a = strings.Trim(a, `"`)
		return strings.HasSuffix(a, "/$@") || strings.HasSuffix(a, "/$1")
	})
	if at < 0 {
		return nil
	}
	functions, err := functionNames(p.command)
	if err != nil {
		return err
	}
	word := strings.Trim(curl.Args[at], `"`)
	base, rest := word[:len(word)-len("$@")], curl.Args[at+1:]
	restAt := 0 // место остальных слов вызова среди rest
	if strings.HasSuffix(word, "$1") {
		restAt = slices.IndexFunc(rest, func(a string) bool { return strings.Trim(a, `"`) == "${@:2}" })
	}
	for j := range p.calls {
		c := p.calls[j]
		if !functions[c.Name] || len(c.Args) == 0 {
			continue
		}
		args := slices.Concat(curl.Args[:at], []string{base + strings.Trim(c.Args[0], `"`)}, rest)
		if restAt >= 0 {
			args = slices.Insert(args, at+1+restAt, c.Args[1:]...)
		}
		if req := parseCurl(args, expand, match); req.url && req.write && !req.onlyReads(args) {
			c.Args = args
			p.sends = append(p.sends, commentSend{index: j, call: &c, req: req, cwd: cwd})
		}
	}
	return nil
}
