package tools

import (
	"slices"
	"unicode/utf8"

	"github.com/aiseeq/akit/shellcmd"
)

// shellcmdReasons причины отказа по вызовам rm и rmdir верхнего уровня
// команды, которые находит akit shellcmd за любой цепочкой обёрток (sudo,
// env, time, nice, timeout, flock, xargs, find -exec и подобных). Вызов
// судится, только если слово его имени стоит в самой команде (Offset
// совпадает с началом слова прежнего разбора) и в цепочке нет вложенного
// скрипта (startsNestedScript): вызовы из bash -c, here-doc и stdin оболочки, eval,
// ssh, docker/podman/kubectl exec, su -c, script -c, watch, trap судит только
// прежний разбор, как на main. Цели проверяют те же правила, что у прежнего
// разбора, в контексте команды: её переменные и место в цепочке cd для
// исключения Claude Code. Сменой каталога для глоба после cd считается и cd,
// который shellcmd нашёл за обёрткой из модели Claude Code (cdGlobVisible):
// cd за sudo, xargs, find -exec каталог оболочки не меняет
//
// calls — разбор shellcmd.Calls всей команды
func (t *RmGuardTool) shellcmdReasons(cmd string, calls []shellcmd.Call, script *shScript, vars *rmVars, cwd string) (rmForms, error) {
	cmds := withInlineScripts(script.cmds)
	changes := changesDir(cmds)
	for i := range calls {
		changes = changes || dirChangers[calls[i].Name] && cdGlobVisible(calls[i].Via)
	}
	var f rmForms
	var rms [][]shWord
	for i := range calls {
		c := &calls[i]
		if c.Name != "rm" && c.Name != "rmdir" || slices.ContainsFunc(c.Via, startsNestedScript) {
			continue
		}
		words, index := callCommandWords(cmd, cmds, c)
		if index < 0 {
			continue
		}
		f.vars = append(f.vars, homeGlobReasons(words)...)
		if vars != nil {
			f.vars = append(f.vars, t.checkTargets(words, vars, inlineNone)...)
		}
		if changes && cdGlobVisible(c.Via) {
			f.cdGlob = append(f.cdGlob, cdGlobTargetReasons(cmds, words, index, cwd)...)
		}
		rms = append(rms, words)
	}
	var err error
	f.workspace, err = t.workspaceReasons(script, cwd, rms)
	return f, err
}

// nestedVia элементы цепочки Via, за которыми вызов исполняется во
// вложенном скрипте или не на этой машине; оболочки — по shellcmd.IsShell
var nestedVia = map[string]bool{
	"eval": true, "source": true, ".": true, "trap": true, "watch": true, "script": true, "su": true, "pipe": true,
	"ssh": true, "docker": true, "podman": true, "kubectl": true, "docker-compose": true, "podman-compose": true, "nerdctl": true,
}

// startsNestedScript элемент цепочки Via начинает вложенный скрипт
func startsNestedScript(via string) bool {
	return nestedVia[via] || shellcmd.IsShell(via) || inlineShells[via]
}

// cdGlobVisible Claude Code проверяет глоб после cd у rm за этими обёртками:
// cdWrappers и sh -c; за sudo, xargs, find -exec, eval — нет, и не заглядывает
// в скрипт оболочки со stdin (here-doc, конвейер, sh -s)
func cdGlobVisible(via []string) bool {
	for i, v := range via {
		switch {
		case inlineShells[v]:
			if i+1 >= len(via) || !shellCFlag(via[i+1]) {
				return false
			}
		case cdWrappers[v], v != "" && v[0] == '-':
		default:
			return false
		}
	}
	return true
}

// callCommandWords слова вызова c с имени утилиты и номер его команды в cmds;
// -1 — слова имени нет в разборе команды (строка eval, sh -c, here-doc),
// тогда слова берутся из текста вызова
func callCommandWords(cmd string, cmds []shCommand, c *shellcmd.Call) ([]shWord, int) {
	if c.Offset >= 0 && c.Offset <= len(cmd) {
		pos := utf8.RuneCountInString(cmd[:c.Offset])
		for i, sc := range cmds {
			for k, w := range sc.words {
				if w.hasPos && w.pos == pos && !w.redirect && commandName(unquoteWord(w.text)) == c.Name {
					return takeCallWords(sc.words[k:], len(c.Args)+1), i
				}
			}
		}
	}
	return rawCallWords(c), -1
}

// takeCallWords первые n слов без перенаправлений вместе с перенаправлениями
// между ними и сразу за ними: аргументы вызова, без хвоста find -exec … \;
func takeCallWords(words []shWord, n int) []shWord {
	end := 0
	for count := 0; end < len(words); end++ {
		if words[end].redirect {
			continue
		}
		if count == n {
			break
		}
		count++
	}
	return words[:end]
}

// rawCallWords слова вызова из его текста Raw (обёртки в нём идут перед
// именем, перенаправлений нет): последние len(Args)+1 слов. Не сошлось —
// слова из самих Args
func rawCallWords(c *shellcmd.Call) []shWord {
	parsed := &shScript{}
	parseInline(c.Raw, parsed)
	for _, sc := range parsed.cmds {
		if sc.nested {
			continue
		}
		var words []shWord
		for _, w := range sc.words {
			if !w.redirect {
				words = append(words, w)
			}
		}
		if n := len(c.Args) + 1; len(words) >= n && commandName(unquoteWord(words[len(words)-n].text)) == c.Name {
			return words[len(words)-n:]
		}
		break
	}
	words := []shWord{{raw: c.Name, text: c.Name}}
	for _, arg := range c.Args {
		parsed := &shScript{}
		parseInline(arg, parsed)
		for _, sc := range parsed.cmds {
			if !sc.nested {
				words = append(words, sc.words...)
			}
		}
	}
	return words
}
