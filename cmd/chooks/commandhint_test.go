package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/nighthint"
	"github.com/aiseeq/chooks/internal/tools"
)

// Обход большого дерева получает additionalContext, pgrep -f в той же
// команде переписан в том же ответе
func TestWideSearchHint(t *testing.T) {
	home := t.TempDir()
	config, logger := silentConfig(t)
	req := hookctx.New(nil, nil, nil, []string{"HOME=" + home}, home, 1, 2)
	ctx := hookctx.WithRequest(context.Background(), req)
	cases := map[string]struct {
		tool, command, updated string
	}{
		"Bash":           {"Bash", "grep -r x ~/.cache", ""},
		"Monitor":        {"Monitor", "rg --files /", ""},
		"вместе с pgrep": {"Bash", "pgrep -f x; du -sh ~/.cache/claude-tmp", "pgrep -A -f x; du -sh ~/.cache/claude-tmp"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"command": c.command})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			writeAllowedOutputContext(ctx, &core.ToolInput{SessionID: name, ToolName: c.tool, CWD: home, ToolInput: raw}, config, logger, &out, "")
			var got preToolUseOutput
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("output %q: %v", out.String(), err)
			}
			h := got.HookSpecificOutput
			if h.HookEventName != "PreToolUse" || !strings.HasSuffix(h.AdditionalContext, ": "+tools.WideSearchHintText) {
				t.Errorf("output = %s", out.String())
			}
			if c.updated == "" && h.UpdatedInput != nil || c.updated != "" && h.UpdatedInput["command"] != c.updated {
				t.Errorf("updatedInput = %v, want %q", h.UpdatedInput, c.updated)
			}
		})
	}
}

func TestWideSearchHintXargsFileArguments(t *testing.T) {
	config, logger := silentConfig(t)
	home := t.TempDir()
	req := hookctx.New(nil, nil, nil, []string{"HOME=" + home}, home, 1, 2)
	ctx := hookctx.WithRequest(context.Background(), req)
	cases := []struct {
		name, command string
		hint          bool
	}{
		{"xargs list of files", "cut -d: -f1 hits | xargs rg -c -F -f pat", false},
		{"xargs -r list", "printf '%s\\n' a b | xargs -r rg foo", false},
		{"xargs -r without input", "xargs -r rg foo", false},
		{"xargs -r empty list", "printf '' | xargs -r rg foo", false},
		{"implicit cwd", "rg foo", true},
		{"explicit wide path", "rg foo " + home, true},
		{"xargs explicit wide path", "xargs rg foo " + home, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"command": tc.command})
			if err != nil {
				t.Fatal(err)
			}
			input := &core.ToolInput{SessionID: tc.name, ToolName: "Bash", CWD: home, ToolInput: raw}
			got, err := commandHintContext(ctx, input, config, logger)
			if err != nil {
				t.Fatal(err)
			}
			if (got != "") != tc.hint {
				t.Errorf("commandHintContext() = %q; want hint=%v", got, tc.hint)
			}
		})
	}
}

// Узкий поиск, чужой инструмент и выключенный ключ ответа не дают
func TestWideSearchHintSilent(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	config, logger := silentConfig(t)
	off := &core.Config{Tools: map[string]core.ToolConfig{wideSearchHintTool: {Enabled: false}}}
	cases := map[string]struct {
		config *core.Config
		tool   string
	}{
		"Write":    {config, "Write"},
		"выключен": {off, "Bash"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			writeAllowedOutput(&core.ToolInput{ToolName: c.tool, CWD: "/tmp", ToolInput: json.RawMessage(`{"command":"grep -r x ~/.cache"}`)}, c.config, logger, &out)
			if out.Len() != 0 {
				t.Errorf("output = %q, want none", out.String())
			}
		})
	}
	var out bytes.Buffer
	writeAllowedOutput(&core.ToolInput{ToolName: "Bash", CWD: "/home/u/git/chooks", ToolInput: json.RawMessage(`{"command":"grep -r x ."}`)}, config, logger, &out)
	if out.Len() != 0 {
		t.Errorf("narrow search output = %q, want none", out.String())
	}
}

// Подсказка одна на сессию и одна на работу суб-агента, в том числе при
// одновременных вызовах; без номера сессии отметить её негде
func TestWideSearchHintOncePerSession(t *testing.T) {
	config, logger := silentConfig(t)
	home := t.TempDir()
	ctx := hookctx.WithRequest(context.Background(), hookctx.New(nil, nil, nil, []string{"HOME=" + home}, home, 1, 2))
	hints := func(session, agent string, calls int) int {
		t.Helper()
		var given atomic.Int32
		var wg sync.WaitGroup
		for range calls {
			wg.Go(func() {
				input := &core.ToolInput{SessionID: session, AgentID: agent, ToolName: "Bash", CWD: home, ToolInput: json.RawMessage(`{"command":"rg foo"}`)}
				got, err := commandHintContext(ctx, input, config, logger)
				if err != nil {
					t.Error(err)
				}
				if got != "" {
					given.Add(1)
				}
			})
		}
		wg.Wait()
		return int(given.Load())
	}
	for _, c := range []struct {
		name, session, agent string
		calls, want          int
	}{
		{"одновременные вызовы сессии", "s1", "", 8, 1},
		{"та же сессия позже", "s1", "", 1, 0},
		{"суб-агент той же сессии", "s1", "a1", 8, 1},
		{"другой суб-агент", "s1", "a2", 1, 1},
		{"новая сессия", "s2", "", 1, 1},
		{"без номера сессии", "", "", 2, 2},
	} {
		if got := hints(c.session, c.agent, c.calls); got != c.want {
			t.Errorf("%s: подсказок %d, ждали %d", c.name, got, c.want)
		}
	}
}

// Отметка сессии, которая работает дольше недели, уборку переживает: иначе
// подсказка пришла бы ей снова
func TestWideSearchMarkOfLongSessionKept(t *testing.T) {
	store := nighthint.Store{Dir: t.TempDir()}
	mark := func(want bool) {
		t.Helper()
		if first, err := store.MarkOnce("long", ""); err != nil || first != want {
			t.Fatalf("отметка %v, ошибка %v, ждали %v", first, err, want)
		}
	}
	mark(true)
	old := time.Now().Add(-6 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(store.Dir, "long.json"), old, old); err != nil {
		t.Fatal(err)
	}
	mark(false)
	if err := store.Sweep(time.Now().Add(2 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	mark(false)
}

// Запись живой сессии тесты узнают по имени: иначе её появление во время
// прогона сошло бы за запись теста в настоящий HOME
func TestWideSearchMarkNamedBySession(t *testing.T) {
	store := nighthint.Store{Dir: t.TempDir()}
	for _, agent := range []string{"", "a1b2c3"} {
		if first, err := store.MarkOnce("12345678-1234-1234-1234-123456789abc", agent); err != nil || !first {
			t.Fatalf("отметка %v, ошибка %v", first, err)
		}
	}
	entries, err := os.ReadDir(store.Dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("записей %d, ошибка %v", len(entries), err)
	}
	for _, entry := range entries {
		if !liveSession.MatchString(entry.Name()) {
			t.Errorf("имя %s не похоже на запись живой сессии", entry.Name())
		}
	}
}

// Каталог отметок не создаётся — подсказка всё равно показана
func TestWideSearchHintWithoutState(t *testing.T) {
	config, logger := silentConfig(t)
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".local"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := hookctx.WithRequest(context.Background(), hookctx.New(nil, nil, nil, []string{"HOME=" + home}, home, 1, 2))
	input := &core.ToolInput{SessionID: "s1", ToolName: "Bash", CWD: home, ToolInput: json.RawMessage(`{"command":"rg foo"}`)}
	if got, err := commandHintContext(ctx, input, config, logger); err != nil || got == "" {
		t.Errorf("подсказка %q, ошибка %v", got, err)
	}
}

// Отказ на grep с длинным повтором — на каждую такую команду, и в той же
// сессии тоже; команда не запускается. Подсказка об обходе остаётся разовой
func TestGrepGuardDeniesEveryTime(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("logger:\n  level: error\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	off := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(off, []byte("logger:\n  level: error\ntools:\n  grep_guard: {enabled: false}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	run := func(config, tool, agent, command string) (code int, stdout, stderr string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"session_id": "s1", "agent_id": agent, "tool_name": tool, "cwd": home, "tool_input": map[string]string{"command": command}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		req := hookctx.New(bytes.NewReader(data), &out, &errOut, []string{"HOME=" + home, "XDG_RUNTIME_DIR=" + home}, home, 123, 45)
		req.ConfigPath = config
		code = executeHook(context.Background(), req, hookPreToolUse)
		return code, out.String(), errOut.String()
	}
	const transcript = " ~/.claude/projects/-home-u-git-demo/0b0c.jsonl"
	extended := `grep -oE '"command":"[^"]{0,1500}corpus-demo[^"]{0,600}'` + transcript
	basic := `grep -a -o '[^"]\{0,50\}noon.txt[^"]\{0,1500\}'` + transcript + ` | tail -3`
	for i, c := range []struct{ tool, agent, command string }{
		{"Bash", "", extended}, {"Bash", "", extended}, {"Bash", "", basic}, {"Bash", "", basic},
		{"Bash", "a1", extended}, {"Bash", "a1", extended}, {"Monitor", "", extended},
	} {
		code, stdout, stderr := run(config, c.tool, c.agent, c.command)
		if code != exitBlocked || stdout != "" || !strings.HasPrefix(stderr, "Команда не запущена: ") || !strings.Contains(stderr, "`tl ") || !strings.Contains(stderr, "`rg --no-mmap") {
			t.Errorf("вызов %d %+v: код %d, stdout %q, stderr %q", i, c, code, stdout, stderr)
		}
	}
	for name, c := range map[string]struct{ config, command string }{
		"короткий повтор": {config, `grep -oE 'x.{0,80}' f`},
		"-P":              {config, `grep -oP 'x.{0,1500}' f`},
		"-F":              {config, `grep -F 'x.{0,1500}' f`},
		"rg":              {config, `rg -o 'x.{0,1500}' f`},
		"не разобрать":    {config, "grep -oE 'x.{0,1500}' f\nif then"},
		"выключен":        {off, extended},
	} {
		if code, stdout, stderr := run(c.config, "Bash", "", c.command); code != exitAllowed || stdout != "" || stderr != "" {
			t.Errorf("%s: код %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
	}
	for i, hint := range []bool{true, false} {
		code, stdout, _ := run(config, "Bash", "", "rg foo ~/.cache")
		if code != exitAllowed || strings.Contains(stdout, "additionalContext") != hint {
			t.Errorf("обход, вызов %d: код %d, stdout %q", i, code, stdout)
		}
	}
}
