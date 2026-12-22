package main

import (
	"testing"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Схема ответа судьи по версии промпта: v7 — восемь полей с вопросом
func TestClaimSchema(t *testing.T) {
	for version, want := range map[string][]byte{
		"": claimcheck.Schema, "v6": claimcheck.SchemaV6, "v7": claimcheck.SchemaV7, "v9": claimcheck.SchemaV6,
		claimcheck.PromptOutbound: claimcheck.SchemaV6,
	} {
		if got := claimSchema(version); got != string(want) {
			t.Errorf("version %q: schema %s", version, got)
		}
	}
}
