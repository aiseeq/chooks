package statusline

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
)

// Настоящий режим rush машины тестам не виден: rushPart читает env процесса
func TestMain(m *testing.M) {
	state, err := os.MkdirTemp("", "statusline-state-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_STATE_HOME", state); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(state)
	os.Exit(code)
}

// rushOn включает режим, как busy --rush: репозиторий demo с тикетом release,
// состояние в своём XDG_STATE_HOME. Ответ — файл режима и файл тикета
func rushOn(t *testing.T) (state, ticket string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(filepath.Join(root, "docs", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	ticket = filepath.Join(root, "docs", "tasks", "20261201-1000-HIGH-DO-release.md")
	if err := os.WriteFile(ticket, []byte("# release\n\nСтатус: в работе\n## Журнал\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)
	if err := pressure.SetRush(state, pressure.Rush{Project: root, Ticket: "release", TicketStamp: "20261201-1000", Since: since}); err != nil {
		t.Fatal(err)
	}
	return state, ticket
}

func TestRushPart(t *testing.T) {
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, state, ticket string)
		want   string
	}{
		{"active", func(*testing.T, string, string) {}, "🚨 rush: demo до закрытия release"},
		{"ticket closed", func(t *testing.T, _, ticket string) {
			write(t, ticket, "# release\n\nСтатус: готово\n## Журнал\n")
		}, ""},
		{"ticket missing", func(t *testing.T, _, ticket string) {
			if err := os.Remove(ticket); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"broken state", func(t *testing.T, state, _ string) { write(t, state, `{"project":`) }, ""},
		{"mode off", func(t *testing.T, state, _ string) {
			if err := pressure.ClearRush(state); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, ticket := rushOn(t)
			tc.change(t, state, ticket)
			if got := rushPart(time.Now(), testLogger(t)); got != tc.want {
				t.Errorf("rushPart = %q, want %q", got, tc.want)
			}
		})
	}
}

// Часть режима — в самой строке статуса; битое состояние строку не срывает
func TestRenderRush(t *testing.T) {
	isolateRender(t)
	state, _ := rushOn(t)
	input := `{"session_id":"s1","cwd":"/work/project","model":{"id":"m"}}`
	line, err := Render(statusRequestContext(t), strings.NewReader(input), testLogger(t))
	if err != nil || !strings.HasSuffix(plain(line), " · 🚨 rush: demo до закрытия release") {
		t.Errorf("line %q, %v", line, err)
	}
	if err := os.WriteFile(state, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	line, err = Render(statusRequestContext(t), strings.NewReader(input), testLogger(t))
	if err != nil || line == "" || strings.Contains(line, "rush") {
		t.Errorf("broken state: line %q, %v", line, err)
	}
}
