package main

import (
	"encoding/json"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/spf13/cobra"
)

// newAnswerMarksCmd — пометки в тексте ответа для мода answer-draft: признак
// черновика у рамки на экране и у проверки claim-stop один
func newAnswerMarksCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "answer-marks -- <текст ответа>",
		Short: "Пометки ответа: JSON с draft (текст для людей на проверке), verified (текст проверен), checked (строка «Проверил: <id>») marks (каждая пометка: вид, адресат, есть ли под ней эта строка) и texts (сами тексты и их строки в ответе)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			draft := claimcheck.FindDraft(args[0])
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
				"draft":    draft.Pending,
				"verified": draft.Verified,
				"checked":  draft.Checked,
				"marks":    append([]claimcheck.Mark{}, draft.Marks...),
				"texts":    draft.Copies(),
			})
		},
	}
}
