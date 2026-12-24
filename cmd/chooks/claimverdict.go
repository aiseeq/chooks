package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/spf13/cobra"
)

// newClaimVerdictCmd — исход проверки ответа для пометки на экране: его читает
// мод answer-draft после Stop-хуков
func newClaimVerdictCmd() *cobra.Command {
	var session string
	var sinceMS int64
	cmd := &cobra.Command{
		Use:   "claim-verdict --session <id> --since-ms <unix ms>",
		Short: "Исход последней проверки ответа claim-stop в сессии: JSON с kind и note",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if session == "" || sinceMS <= 0 {
				return fmt.Errorf("--session and positive --since-ms are required")
			}
			request, ok := hookctx.Request(cmd.Context())
			if !ok {
				return fmt.Errorf("hook request is missing")
			}
			stateDir, err := request.StateDir()
			if err != nil {
				return err
			}
			mark, err := claimcheck.ReadStopMark(stateDir, session, time.UnixMilli(sinceMS))
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			return enc.Encode(mark)
		},
	}
	cmd.Flags().StringVar(&session, "session", "", "id сессии Claude Code")
	cmd.Flags().Int64Var(&sinceMS, "since-ms", 0, "начало остановки, миллисекунды Unix: более ранние записи не подходят")
	return cmd
}
