package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// Monitor с pgrep -f получает updatedInput с -A, прочие поля входа целы
func TestRewritePgrepMonitor(t *testing.T) {
	config, logger := silentConfig(t)
	input := &core.ToolInput{
		ToolName:  "Monitor",
		ToolInput: json.RawMessage(`{"command":"until ! pgrep -f 'x.sh'; do sleep 5; done","description":"ждать x","timeout_ms":1800000}`),
	}

	var out bytes.Buffer
	writeAllowedOutput(input, config, logger, &out)

	var got preToolUseOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	updated := got.HookSpecificOutput.UpdatedInput
	if got.HookSpecificOutput.HookEventName != "PreToolUse" ||
		updated["command"] != "until ! pgrep -A -f 'x.sh'; do sleep 5; done" ||
		updated["description"] != "ждать x" || updated["timeout_ms"] != float64(1800000) {
		t.Errorf("output = %s", out.String())
	}
}

// Без pgrep -f, в чужом инструменте и при выключенном ключе ответа нет
func TestRewritePgrepSilent(t *testing.T) {
	config, logger := silentConfig(t)
	off := &core.Config{Tools: map[string]core.ToolConfig{pgrepAncestorsTool: {Enabled: false}}}
	cases := map[string]struct {
		config *core.Config
		input  *core.ToolInput
	}{
		"без -f":   {config, &core.ToolInput{ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"pgrep -x claude"}`)}},
		"Write":    {config, &core.ToolInput{ToolName: "Write", ToolInput: json.RawMessage(`{"command":"pgrep -f x"}`)}},
		"выключен": {off, &core.ToolInput{ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"pgrep -f x"}`)}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			writeAllowedOutput(c.input, c.config, logger, &out)
			if out.Len() != 0 {
				t.Errorf("output = %q, want none", out.String())
			}
		})
	}
}

// Переписывание молчит: в ответе нет additionalContext
func TestRewritePgrepNoContext(t *testing.T) {
	config, logger := silentConfig(t)
	var out bytes.Buffer
	writeAllowedOutput(&core.ToolInput{ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"pgrep -f x"}`)}, config, logger, &out)
	if out.Len() == 0 || bytes.Contains(out.Bytes(), []byte("additionalContext")) {
		t.Errorf("output = %q", out.String())
	}
}

// Битый скрипт sh -c упадёт сам: остальные pgrep всё равно переписаны
func TestRewritePgrepBesideMalformedNestedScript(t *testing.T) {
	config, logger := silentConfig(t)
	var out bytes.Buffer
	writeAllowedOutput(&core.ToolInput{ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"pgrep -f x; sh -c 'echo \"y'"}`)}, config, logger, &out)
	var got preToolUseOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if got.HookSpecificOutput.UpdatedInput["command"] != `pgrep -A -f x; sh -c 'echo "y'` {
		t.Errorf("output = %s", out.String())
	}
}

// web-fetch без усилия (поля нет, null, пустая строка) получает high, прочие
// поля входа целы
func TestWebFetchEffortSet(t *testing.T) {
	config, logger := silentConfig(t)
	for name, effort := range map[string]string{"без поля": ``, "null": `,"effort":null`, "пусто": `,"effort":""`} {
		t.Run(name, func(t *testing.T) {
			input := &core.ToolInput{
				ToolName:  "Agent",
				ToolInput: json.RawMessage(`{"subagent_type":"web-fetch","description":"прочесть","prompt":"https://example.com"` + effort + `}`),
			}
			var out bytes.Buffer
			writeAllowedOutput(input, config, logger, &out)

			var got preToolUseOutput
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("output %q: %v", out.String(), err)
			}
			updated := got.HookSpecificOutput.UpdatedInput
			if updated["effort"] != "high" || updated["subagent_type"] != "web-fetch" ||
				updated["prompt"] != "https://example.com" || updated["description"] != "прочесть" {
				t.Errorf("output = %s", out.String())
			}
		})
	}
}

// Явное усилие, другой агент, агент без типа и выключенный ключ — без подмены
func TestWebFetchEffortSilent(t *testing.T) {
	config, logger := silentConfig(t)
	off := &core.Config{Tools: map[string]core.ToolConfig{webFetchEffortTool: {Enabled: false}}}
	cases := map[string]struct {
		config *core.Config
		input  string
	}{
		"явный max":   {config, `{"subagent_type":"web-fetch","prompt":"x","effort":"max"}`},
		"явный low":   {config, `{"subagent_type":"web-fetch","prompt":"x","effort":"low"}`},
		"shop-worker": {config, `{"subagent_type":"shop-worker","prompt":"x"}`},
		"без типа":    {config, `{"prompt":"x"}`},
		"выключен":    {off, `{"subagent_type":"web-fetch","prompt":"x"}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			writeAllowedOutput(&core.ToolInput{ToolName: "Agent", ToolInput: json.RawMessage(c.input)}, c.config, logger, &out)
			if out.Len() != 0 {
				t.Errorf("output = %q, want none", out.String())
			}
		})
	}
}
