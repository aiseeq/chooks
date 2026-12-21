package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

func TestModelGuardRequestApproved(t *testing.T) {
	root := t.TempDir()
	input := &core.ToolInput{ToolName: "Agent", ToolInput: []byte(`{"model":"sonnet"}`), CWD: root}
	guard, err := NewModelGuardTool(core.ToolConfig{Enabled: true}, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contents string
		valid          bool
	}{
		{"allowed", "sonnet claude-sonnet-9-1\n", true},
		{"denied", "opus claude-opus-9-1\n", false},
	} {
		path := filepath.Join(root, tc.name)
		if err := os.WriteFile(path, []byte(tc.contents), 0600); err != nil {
			t.Fatal(err)
		}
		req := hookctx.New(nil, nil, nil, []string{"HOME=" + root, "MODELS_APPROVED=" + path}, root, 1, 2)
		result, err := guard.ValidateTool(hookctx.WithRequest(context.Background(), req), input)
		if err != nil || result.IsValid != tc.valid {
			t.Errorf("%s: result=%+v err=%v", tc.name, result, err)
		}
	}
}

// От файла списка до решения: маршрут в id списка не теряется при чтении, тот
// же id под другим маршрутом отклоняется
func TestModelGuardApprovedFileRoute(t *testing.T) {
	guard, err := NewModelGuardTool(core.ToolConfig{Enabled: true}, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, "approved")
	if err := os.WriteFile(path, []byte("# шапка\n\nprobe gate/vendor/probe-id-1  # заметка\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, model string
		valid       bool
	}{
		{"имя", "probe", true},
		{"тот же маршрут", "gate/vendor/probe-id-1", true},
		{"id без маршрута", "probe-id-1", true},
		{"другой маршрут", "other/vendor/probe-id-1", false},
		{"короткий маршрут", "vendor/probe-id-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &core.ToolInput{ToolName: "Agent", ToolInput: fmt.Appendf(nil, `{"model":%q}`, tc.model), CWD: root}
			req := hookctx.New(nil, nil, nil, []string{"HOME=" + root, "MODELS_APPROVED=" + path}, root, 1, 2)
			result, err := guard.ValidateTool(hookctx.WithRequest(context.Background(), req), input)
			if err != nil || result.IsValid != tc.valid {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestModelGuardParallel(t *testing.T) {
	const count = 50
	root := t.TempDir()
	guard, err := NewModelGuardTool(core.ToolConfig{Enabled: true}, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	input := &core.ToolInput{ToolName: "Agent", ToolInput: []byte(`{"model":"sonnet"}`), CWD: root}
	for i := range count {
		contents := "opus claude-opus-9-1\n"
		if i%2 == 0 {
			contents = "sonnet claude-sonnet-9-1\n"
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprint(i)), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			req := hookctx.New(nil, nil, nil, []string{"HOME=" + root, "MODELS_APPROVED=" + filepath.Join(root, fmt.Sprint(i))}, root, 1000+i, 500+i)
			result, err := guard.ValidateTool(hookctx.WithRequest(context.Background(), req), input)
			if err != nil || result.IsValid != (i%2 == 0) {
				t.Errorf("request %d: result=%+v err=%v", i, result, err)
			}
		})
	}
	wg.Wait()
}
