package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/cloudsession"
)

// Клиент получает терминал, а окружение вызвавшей сессии и подмену модели — нет
func TestCloudClient(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n[ -t 0 ] && [ -t 1 ] || { echo no terminal; exit 1; }\n" +
		"printf '\\033[1mView:\\033[0m https://claude.ai/code/session_x\\r\\n'\necho \"$1 $CCR_FORCE_BUNDLE $CLAUDE_CODE_ASK_BEFORE_CLOUD_UPLOAD [$CLAUDECODE$ANTHROPIC_MODEL$SOME_TOKEN]\"\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("ANTHROPIC_MODEL", "other")
	t.Setenv("SOME_TOKEN", "secret")
	output, err := cloudClient(context.Background(), t.TempDir(), []string{"--cloud"})
	if want := "View: https://claude.ai/code/session_x\n--cloud 1 0 []\n"; err != nil || output != want {
		t.Errorf("вывод %q, %v; нужен %q", output, err, want)
	}
}

// Окно доверия клиент ждёт до конца срока, а команда уходит сразу
func TestCloudClientUntrusted(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '\\033[1mTrust\\033[1Cthis\\033[1Cfolder?\\033[0m\\r\\n No, exit\\r\\n'\nexec sleep 100\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	started := time.Now()
	if _, err := cloudClient(context.Background(), t.TempDir(), nil); !errors.Is(err, cloudsession.ErrUntrusted) {
		t.Errorf("ошибка %v", err)
	}
	if spent := time.Since(started); spent > 20*time.Second {
		t.Errorf("ждали %s", spent)
	}
}

func TestPublicGitEnv(t *testing.T) {
	env := publicGitEnv([]string{"PATH=/bin", "HOME=/home/u", "GIT_ASKPASS=x", "SSH_AUTH_SOCK=s", "https_proxy=p"}, "/empty")
	for _, want := range []string{"PATH=/bin", "HOME=/empty", "https_proxy=p", "GIT_CONFIG_GLOBAL=/dev/null"} {
		if !slices.Contains(env, want) {
			t.Errorf("нет %s в %v", want, env)
		}
	}
	if joined := strings.Join(env, " "); strings.Contains(joined, "ASKPASS") || strings.Contains(joined, "SSH_AUTH_SOCK") || strings.Contains(joined, "/home/u") {
		t.Errorf("лишнее в %v", env)
	}
}

func TestCloudVersion(t *testing.T) {
	for in, want := range map[string]string{"go1.26.12-X:nodwarf5\n": "1.26.12", "go1.27.5": "1.27.5",
		"ShellCheck - shell script analysis tool\nversion: 0.11.0\nlicense: GNU General Public License, version 3\n": "0.11.0", "Version 7.0.2\n": "7.0.2", "devel": ""} {
		if got := cloudVersion(in); got != want {
			t.Errorf("%q → %q, нужно %q", in, got, want)
		}
	}
}
