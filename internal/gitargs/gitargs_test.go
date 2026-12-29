package gitargs

import (
	"slices"
	"testing"
)

func TestGlobals(t *testing.T) {
	for _, tt := range []struct {
		name       string
		args       []string
		options    []Option
		subcommand int
	}{
		{"без опций", []string{"status", "-C", "x"}, nil, 0},
		{"значение следующим словом", []string{"-C", "/tmp", "-c", "a.b=c", "push"},
			[]Option{{"-C", "/tmp", 1}, {"-c", "a.b=c", 3}}, 4},
		{"значение через равно", []string{"--git-dir=/x/.git", "log"}, []Option{{"--git-dir", "/x/.git", 0}}, 1},
		{"значение похоже на опцию", []string{"-c", "-C", "x", "y"}, []Option{{"-c", "-C", 1}}, 2},
		{"флаг", []string{"--no-pager", "log"}, []Option{{"--no-pager", "", -1}}, 1},
		{"значения нет", []string{"-C"}, []Option{{"-C", "", -1}}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options, subcommand := Globals(tt.args)
			if !slices.Equal(options, tt.options) || subcommand != tt.subcommand {
				t.Errorf("Globals(%q) = %+v, %d; want %+v, %d", tt.args, options, subcommand, tt.options, tt.subcommand)
			}
		})
	}
}
