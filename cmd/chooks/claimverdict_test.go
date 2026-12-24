package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/questioncheck"
)

// Мод на экране верит только этой команде: чужая сессия, прежняя запись и
// неполный вызов не дают passed
func TestClaimVerdict(t *testing.T) {
	stateHome := t.TempDir()
	request := hookctx.Context{Env: []string{"HOME=" + t.TempDir(), "XDG_STATE_HOME=" + stateHome}}
	stateDir, err := request.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	final, yes, no := "тест <прошёл>", true, false
	entry := claimcheck.Entry{Time: at.Format(time.RFC3339), SessionID: "s1", Event: claimcheck.EventStop, Outcome: claimcheck.OutcomeBlock, Final: &final, Sourced: &no, Marked: &no}
	passed := entry
	passed.SessionID, passed.Outcome, passed.Sourced = "s2", claimcheck.OutcomePass, &yes
	for _, e := range []claimcheck.Entry{entry, passed} {
		if err := questioncheck.AppendJSONL(claimcheck.JournalPath(stateDir), e); err != nil {
			t.Fatal(err)
		}
	}
	const since, later = "1772366400000", "1772366460000"
	for _, tc := range []struct{ args, want string }{
		{"--session s1 --since-ms " + since, `{"kind":"returned","note":"тест <прошёл>"}`},
		{"--session s2 --since-ms " + since, `{"kind":"passed"}`},
		{"--session s2 --since-ms " + later, `{"kind":"failed"}`},
		{"--session s3 --since-ms " + since, `{"kind":"failed"}`},
		{"--session s2", ""},
		{"--since-ms " + since, ""},
	} {
		var out bytes.Buffer
		cmd := newClaimVerdictCmd()
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetOut(&out)
		cmd.SetArgs(strings.Fields(tc.args))
		err := cmd.ExecuteContext(hookctx.WithRequest(context.Background(), request))
		if got := strings.TrimSpace(out.String()); got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%s: %q, err %v, want %q", tc.args, got, err, tc.want)
		}
	}
}
