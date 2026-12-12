package marks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Случай тикета claim-stop-missed-future-1211 (tl 6cb13c6c:82147): после
// возврата 23:16 ход шёл 20 мин, итог 23:36:18 со stop_hook_active и меткой
// «на 23:40» прошёл без проверки. Хук с настоящим Late обязан вернуть его
func TestStopHookActiveCaseReturnsLateMark(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2026, 12, 11, 23, 36, 18, 0, loc)
	root := t.TempDir()
	h := claimcheck.Hook{StateDir: filepath.Join(root, "state"), SlotDir: filepath.Join(root, "run"),
		Budget: time.Second, SlotPoll: time.Millisecond, Warn: func(string, ...any) {},
		LateMarks: Late, Now: func() time.Time { return sent }}
	text := "Отчёт на 23:40 (сверил с `date`):\n\n⚠️ Влитие ветки escalate в main не прошло: на гейте в 23:35 упал прогон тестов."
	got := h.Stop(context.Background(), claimcheck.StopEvent{SessionID: "s1", StopHookActive: true, LastMessage: text})
	if !got.Block || !strings.Contains(got.Reason, "«на 23:40»") {
		t.Fatalf("outcome %+v", got)
	}
}
