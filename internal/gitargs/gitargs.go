// Package gitargs читает опции самого git, стоящие до подкоманды. Границу и
// список опций со значением знает shellcmd.GitSubcommand, но значений он не
// отдаёт
package gitargs

import (
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// Option — опция git до подкоманды
type Option struct {
	Name  string // с дефисами, без значения: -C, --git-dir
	Value string
	// ValueIndex — слово со значением: само слово опции у --git-dir=x, -1 — значения нет
	ValueIndex int
}

// Globals возвращает опции git из args (слова после git) и место подкоманды;
// len(args) — её нет
func Globals(args []string) (options []Option, subcommand int) {
	subcommand = shellcmd.GitSubcommand(args)
	for i := 0; i < subcommand; i++ {
		option := Option{Name: args[i], ValueIndex: -1}
		if name, value, attached := strings.Cut(args[i], "="); attached {
			option = Option{Name: name, Value: value, ValueIndex: i}
		} else if takesNextWord(args[i]) && i+1 < len(args) {
			i++
			option.Value, option.ValueIndex = args[i], i
		}
		options = append(options, option)
	}
	return options, subcommand
}

// takesNextWord — значение опции — следующее слово: тогда слово за ней не
// подкоманда
func takesNextWord(option string) bool {
	return shellcmd.GitSubcommand([]string{option, "status"}) != 1
}
