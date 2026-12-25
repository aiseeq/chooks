package claimcheck

import (
	"context"
	"testing"
)

func TestV7SendSkipped(t *testing.T) {
	j := &stubJudge{answer: answerOf(flagClaim)}
	h := testHook(t, j)
	h.Prompt = "v7"
	if got := h.Send(context.Background(), SendEvent{Text: "письмо"}); got.Result != OutcomeSkip || j.calls.Load() != 0 {
		t.Fatalf("%+v", got)
	}
}
