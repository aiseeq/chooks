package tools

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func shellANSIValue(value string) (string, error) {
	for i := 0; i+2 < len(value); i++ {
		if value[i] != '\\' {
			continue
		}
		if value[i+1] == 'c' && value[i+2]&0x1f == 0 {
			return "", fmt.Errorf("ANSI-строка содержит NUL; убери управляющее экранирование и укажи значение литералом")
		}
		i++
	}
	decoded, _, err := expand.Format(nil, value, nil)
	if err != nil {
		return "", fmt.Errorf("decode ANSI string: %w", err)
	}
	if strings.ContainsRune(decoded, 0) {
		return "", fmt.Errorf("ANSI-строка содержит NUL; убери \\0 и укажи значение литералом")
	}
	return decoded, nil
}

// word слово команды; literal — в нём нет подстановок $ и `; braces — bash
// раскрывает в нём фигурные скобки ({a,b}, {1..3}) в несколько слов
type word struct {
	text              string
	literal           bool
	shellLiteral      bool
	shellLiteralKnown bool
	tilde             shellcmd.Tilde
	braces            bool
	invalidANSI       bool
	ansiEscapedQuote  bool
}

// computedArg — слово из shellcmd.Call.Args вычисляется при запуске.
// shellcmd отдаёт литеральное слово значением, а слово с подстановкой —
// исходным текстом, и этот текст разбирается в одно слово с подстановкой.
// Значение литерала, которое само так выглядит ('$X'), тоже считается
// вычисляемым: отказ, а не пропуск. Признака литерала по слову в shellcmd
// нет (akit shellcmd-arg-literal-per-call)
func computedArg(arg string) bool {
	if !strings.ContainsAny(arg, "$`") {
		return false
	}
	words, err := parseWords(arg)
	if err != nil || len(words) != 1 {
		return false
	}
	_, literal := literalValue(words[0])
	return !literal
}

// argWord слово из shellcmd.Call.Args; литерал — без подстановки по разбору
// (computedArg), а не по символу $: якорь в шаблоне pkill '^cat$' — литерал
func argWord(a string) word {
	return word{text: a, literal: !computedArg(a)}
}

// wholeSubstitution — слово из shellcmd.Call.Args целиком одна подстановка:
// $X, "$X", ${X:-…}, "$(…)", `…`. Его текст при запуске — значение целиком,
// и как скрипт оно не видно. Подстановка рядом с литералом ("make -C $DIR",
// "$HOME/bin/tool") — нет
func wholeSubstitution(arg string) bool {
	if !strings.ContainsAny(arg, "$`") {
		return false
	}
	words, err := parseWords(arg)
	if err != nil || len(words) != 1 {
		return false
	}
	parts := words[0].Parts
	if len(parts) == 1 {
		if dq, ok := parts[0].(*syntax.DblQuoted); ok {
			parts = dq.Parts
		}
	}
	if len(parts) != 1 {
		return false
	}
	switch parts[0].(type) {
	case *syntax.ParamExp, *syntax.CmdSubst:
		return true
	}
	return false
}

// literalValue значение слова без кавычек; false — в слове есть подстановка
func literalValue(w *syntax.Word) (string, bool) {
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			if p.Dollar {
				value, err := expand.Literal(nil, &syntax.Word{Parts: []syntax.WordPart{p}})
				if err != nil {
					// error-masked-as-false-bool: safe — false means the value is unknown and callers refuse or conservatively analyse it.
					return "", false
				}
				b.WriteString(value)
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

// parseWords — слова оболочки в src по порядку; ошибка разбора — ошибка
func parseWords(src string) ([]*syntax.Word, error) {
	var words []*syntax.Word
	for w, err := range syntax.NewParser().WordsSeq(strings.NewReader(src)) {
		if err != nil {
			return nil, err
		}
		words = append(words, w)
	}
	return words, nil
}

func singleQuotedWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// literalShellWords — слова, полученные программой после разбора внешней
// команды, как буквальные операнды для shellcmd
func literalShellWords(args []string) string {
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = singleQuotedWord(arg)
	}
	return strings.Join(words, " ")
}

// shortValue опция со значением в связке коротких опций (-qC foo, -Cfoo):
// её буква, значение в той же связке (rest: -s9 → 9) и next — значение в
// следующем слове (буква последняя в связке). "" — в связке такой нет
func shortValue(bundle string, values []string) (letter, rest string, next bool) {
	for j := 1; j < len(bundle); j++ {
		if l := bundle[j : j+1]; slices.Contains(values, l) {
			return l, bundle[j+1:], j == len(bundle)-1
		}
	}
	return "", "", false
}

// callWords места слов вызова c в text: at — начало текста вызова (c.Raw),
// spans — слова от имени (spans[0]) и его аргументов, относительно at.
// spans nil — c нет в тексте словом; err — c.Raw не разобран на слова
func callWords(text string, c shellcmd.Call) (at int, spans [][2]int, err error) {
	if c.Offset < 0 {
		return 0, nil, nil
	}
	parsed, err := parseWords(c.Raw)
	if err != nil {
		return 0, nil, fmt.Errorf("слова вызова в %q: %w", c.Raw, err)
	}
	words := make([][2]int, 0, len(parsed))
	for _, w := range parsed {
		words = append(words, [2]int{int(w.Pos().Offset()), int(w.End().Offset())})
	}
	for k, w := range words {
		at = c.Offset - w[0]
		if at < 0 || at+len(c.Raw) > len(text) || text[at:at+len(c.Raw)] != c.Raw || len(words)-k-1 < len(c.Args) {
			continue
		}
		return at, words[k:], nil
	}
	return 0, nil, nil
}

// afterXargs — c идёт за xargs или parallel: слова их ввода — аргументы c
func afterXargs(c shellcmd.Call) bool {
	return slices.Contains(c.Via, "xargs") || slices.Contains(c.Via, "parallel")
}
