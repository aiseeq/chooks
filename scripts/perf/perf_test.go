package perf

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	out, err := cmd.Output()
	if err == nil {
		return string(out), 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return string(out), exit.ExitCode()
	}
	t.Fatalf("запуск скрипта: %v", err)
	return "", -1
}

func writeJournal(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func journalRow(ts, subcommand string, duration int, status string) string {
	return fmt.Sprintf("%s\t%s\tsession\t%d\t\t%s\tdaemon\t", ts, subcommand, duration, status)
}

func TestHookMSPercentileAndFiltering(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "chooks-hooks.tsv")
	now := time.Now().UTC().Truncate(time.Second)
	lines := make([]string, 0, 28)
	for i := 1; i <= 25; i++ {
		lines = append(lines, journalRow(now.Add(-time.Hour).Format(time.RFC3339), "stop", i, "ok"))
	}
	lines = append(lines,
		journalRow(now.Add(-time.Hour).Format(time.RFC3339), "stop-failure", 9999, "ok"),
		journalRow(now.Add(time.Second).Format(time.RFC3339), "stop", 9999, "ok"),
		journalRow(now.Add(-48*time.Hour).Format(time.RFC3339), "stop", 9999, "ok"),
	)
	writeJournal(t, journal, lines...)
	out, code := run(t, "./hook-ms.sh", "--journal", journal, "--since", "24h", "--until", strconv.FormatInt(now.Unix(), 10), "--q", "95", "stop")
	if code != 0 || strings.TrimSpace(out) != "24" {
		t.Fatalf("p95: stdout+stderr=%q code=%d, ожидалось 24 и 0", out, code)
	}
}

func TestHookMSTimezoneOffsetsAtWindowEdges(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "chooks-hooks.tsv")
	until := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	from := until.Add(-24 * time.Hour)
	plusOne := time.FixedZone("plus-one", 60*60)
	minusOne := time.FixedZone("minus-one", -60*60)
	writeJournal(t, journal,
		journalRow(until.Add(-time.Hour).In(plusOne).Format(time.RFC3339), "stop", 10, "ok"),
		journalRow(from.Add(time.Hour).In(minusOne).Format(time.RFC3339), "stop", 20, "ok"),
		journalRow(from.Add(12*time.Hour).Format(time.RFC3339), "stop", 30, "ok"),
	)
	out, code := run(t, "./hook-ms.sh", "--journal", journal, "--since", "24h", "--until", strconv.FormatInt(until.Unix(), 10), "--q", "50", "stop")
	if code != 0 || strings.TrimSpace(out) != "20" {
		t.Fatalf("смещения пояса на границах окна: stdout+stderr=%q code=%d, ожидалось 20 и 0", out, code)
	}
}

func TestHookMSLowCountAndMedian(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "chooks-hooks.tsv")
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-time.Hour).Format(time.RFC3339)
	writeJournal(t, journal,
		journalRow(ts, "stop", 80, "ok"),
		journalRow(ts, "stop", 10, "ok"),
		journalRow(ts, "stop", 30, "ok"),
		journalRow(ts, "stop", 50, "ok"),
		journalRow(ts, "stop", 90, "ok"),
	)
	out, code := run(t, "./hook-ms.sh", "--journal", journal, "--until", strconv.FormatInt(now.Unix(), 10), "stop")
	if code != 3 || strings.TrimSpace(out) != "" {
		t.Fatalf("малое число: stdout+stderr=%q code=%d, ожидалось пусто и 3", out, code)
	}
	out, code = run(t, "./hook-ms.sh", "--journal", journal, "--until", strconv.FormatInt(now.Unix(), 10), "--q", "50", "stop")
	if code != 0 || strings.TrimSpace(out) != "50" {
		t.Fatalf("медиана: stdout+stderr=%q code=%d, ожидалось 50 и 0", out, code)
	}
}

func TestHookMSRotationAndMalformedRows(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "chooks-hooks.tsv")
	now := time.Now().UTC().Truncate(time.Second)
	oldTS := now.Add(-2 * time.Hour).Format(time.RFC3339)
	newTS := now.Add(-time.Hour).Format(time.RFC3339)
	writeJournal(t, journal+".1",
		journalRow(oldTS, "webfetch-fallback", 10, "ok"),
		"\twebfetch-fallback\t\t1\t\t\tok\t",
		"broken row",
	)
	writeJournal(t, journal,
		journalRow(newTS, "webfetch-fallback", 30, "error"),
		journalRow(newTS, "webfetch-fallback", 50, "killed"),
		strings.Replace(journalRow(newTS, "webfetch-fallback", 70, "ok"), "\t70\t", "\tbad\t", 1),
	)
	out, code := run(t, "./hook-ms.sh", "--q", "50", "--journal", journal, "--until", strconv.FormatInt(now.Unix(), 10), "webfetch-fallback")
	if code != 0 || strings.TrimSpace(out) != "30" {
		t.Fatalf("ротация, пустые/битые строки: stdout+stderr=%q code=%d, ожидалось 30 и 0", out, code)
	}
}

func TestExecMSIsolationAndFailure(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "mock.sh")
	result := filepath.Join(root, "env.txt")
	stdinCopy := filepath.Join(root, "stdin.txt")
	content := "#!/usr/bin/env bash\necho 1\ncat >\"" + stdinCopy + "\"\nprintf '%s|%s|%s|%s\\n' \"$HOME\" \"${KONSOLE_DBUS_SERVICE-unset}\" \"${CLAUDE_PID-unset}\" \"$(cat \"$HOME/.config/models/approved\" 2>/dev/null || echo missing)\" >\"$CHECK_FILE\"\nexit \"${MOCK_EXIT:-0}\"\n"
	if err := os.WriteFile(bin, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	input := "testdata/statusline.json"
	if _, err := os.Stat(input); err != nil {
		t.Fatal(err)
	}
	// Хук UserPromptSubmit сверяет модель сессии со списком одобренных: без копии списка
	// во временном HOME он отказывает (код 2), и замер user-prompt-submit под сессией Claude падает
	callerHome := filepath.Join(root, "home")
	if err := os.MkdirAll(filepath.Join(callerHome, ".config", "models"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(callerHome, ".config", "models", "approved"), []byte("opus\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("./exec-ms.sh", "--bin", bin, "statusline", input)
	cmd.Env = append(os.Environ(), "HOME="+callerHome, "TMPDIR="+filepath.Join(root, "tmp"), "CHECK_FILE="+result, "KONSOLE_DBUS_SERVICE=must-be-removed", "CLAUDE_PID=must-be-removed")
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("успешный замер: %v: %s", err, out)
	}
	if _, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); err != nil {
		t.Fatalf("не число в stdout: %q", out)
	}
	data, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSpace(string(data)), "|")
	if len(fields) != 4 || fields[0] == callerHome || fields[1] != "unset" || fields[2] != "unset" || fields[3] != "opus" {
		t.Fatalf("окружение mock бинаря: %q", data)
	}

	stdin, err := os.ReadFile(stdinCopy)
	if err != nil {
		t.Fatal(err)
	}
	if len(stdin) == 0 || strings.Contains(string(stdin), "@REPO@") {
		t.Fatalf("вход подкоманды не подготовлен: %q", stdin)
	}

	// Код 3 у ночного обхода значит «мало данных»: сбой подкоманды с этим кодом им не становится
	for _, code := range []string{"7", "3"} {
		cmd = exec.Command("./exec-ms.sh", "--bin", bin, "--", "statusline", input)
		cmd.Env = append(os.Environ(), "TMPDIR="+filepath.Join(root, "tmp"), "CHECK_FILE="+result, "MOCK_EXIT="+code)
		out, err = cmd.CombinedOutput()
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 2 || !strings.HasSuffix(strings.TrimSpace(string(out)), "Ошибка запуска подкоманды: statusline") {
			t.Fatalf("ошибка подкоманды с кодом %s: out=%q err=%v", code, out, err)
		}
	}
}
