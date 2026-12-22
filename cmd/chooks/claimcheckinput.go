package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aiseeq/chooks/internal/claimcheck"
	"github.com/aiseeq/chooks/internal/tools"
	"github.com/spf13/cobra"
)

func newClaimCheckInputCmd() *cobra.Command {
	var transcript string
	var line, contextLimit int
	var unbounded, callsOnly, lastMessage, noContext, outbound bool
	cmd := &cobra.Command{
		Use:   "claim-check-input --transcript <jsonl> --line <N>",
		Short: "Построить вход судьи из транскрипта на указанном событии",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if transcript == "" || line < 1 {
				return fmt.Errorf("--transcript and positive --line are required")
			}
			options := claimcheck.Options{ContextLimit: contextLimit, Unbounded: unbounded, CallsOnly: callsOnly, LastMessage: lastMessage, NoContext: noContext}
			channel := ""
			if outbound {
				var err error
				channel, options.Answer, err = outboundAt(transcript, line)
				if err != nil {
					return err
				}
			}
			input, err := claimcheck.BuildInput(cmd.Context(), transcript, line, options)
			if err != nil {
				return err
			}
			input.Channel = channel
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			return enc.Encode(input)
		},
	}
	cmd.Flags().StringVar(&transcript, "transcript", "", "path to Claude Code JSONL transcript")
	cmd.Flags().IntVar(&line, "line", 0, "one-based physical JSONL event line")
	cmd.Flags().IntVar(&contextLimit, "context-limit", claimcheck.DefaultContextLimit, "maximum context size in characters")
	cmd.Flags().BoolVar(&unbounded, "unbounded", false, "build full input for visibility measurement")
	cmd.Flags().BoolVar(&callsOnly, "calls-only", false, "include calls without outputs")
	cmd.Flags().BoolVar(&lastMessage, "last-message", false, "answer is the last agent message only, as the final-claim judge (v6-v8) sees it")
	cmd.Flags().BoolVar(&noContext, "no-context", false, "omit checks from previous turns")
	cmd.Flags().BoolVar(&outbound, "outbound", false, "event is a Bash call writing to people: answer is its outbound text, as the outbound judge sees it")
	if err := cmd.Flags().MarkHidden("unbounded"); err != nil {
		panic(err)
	}
	return cmd
}

// outboundAt — канал и текст людям из вызова Bash на строке line транскрипта
// (тексты файлов тела — как они на диске сейчас)
func outboundAt(transcript string, line int) (channel, text string, err error) {
	f, err := os.Open(transcript)
	if err != nil {
		return "", "", fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for n := 1; scanner.Scan(); n++ {
		if n != line {
			continue
		}
		var event struct {
			Type    string `json:"type"`
			CWD     string `json:"cwd"`
			Message struct {
				Content []struct {
					Type  string `json:"type"`
					Name  string `json:"name"`
					Input struct {
						Command string `json:"command"`
					} `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return "", "", fmt.Errorf("line %d: %w", line, err)
		}
		if event.Type != "assistant" {
			// api-request-blob повторяет сообщение агента служебной записью
			return "", "", fmt.Errorf("line %d: record %q is not an assistant message", line, event.Type)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", fmt.Errorf("home dir: %w", err)
		}
		var channels, texts []string
		for _, b := range event.Message.Content {
			if b.Type != "tool_use" || b.Name != "Bash" {
				continue
			}
			for _, s := range tools.OutboundTexts(b.Input.Command, event.CWD, home) {
				channels, texts = append(channels, s.Channel), append(texts, s.Text)
			}
		}
		if len(texts) == 0 {
			return "", "", fmt.Errorf("line %d: no outbound Bash call", line)
		}
		return strings.Join(channels, ", "), strings.TrimSpace(strings.Join(texts, "\n\n")), nil
	}
	if err := scanner.Err(); err != nil {
		return "", "", fmt.Errorf("read transcript: %w", err)
	}
	return "", "", fmt.Errorf("transcript has no line %d", line)
}
