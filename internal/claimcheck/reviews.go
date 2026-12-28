package claimcheck

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/transcript"
)

const (
	// reviewsLimit — сколько символов отчётов идёт судье, поровну на отчёт, но не
	// больше reviewReportLimit на один
	reviewsLimit      = 20000
	reviewReportLimit = 4000
	// reviewsTail — сколько байт хвоста транскрипта просматривается: отчёт бывает
	// за десяток тысяч записей до ответа, а транскрипт — больше гигабайта
	reviewsTail = 256 << 20
)

// Review — отчёт агента, проверявшего текст
type Review struct {
	ID     string `json:"id"`
	Time   string `json:"time"`
	Report string `json:"report"`
}

// reviewReports — все отчёты агентов ids из транскрипта: уведомления о конце
// агента с этим номером. Последний отчёт часто только о правках, факты сверял
// первый. Номера, которого в беседе нет, нет и здесь
func reviewReports(ctx context.Context, path string, ids, words []string) ([]Review, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var found []Review
	err := eachTailLine(ctx, path, reviewsTail, func(line []byte) {
		if !slices.ContainsFunc(ids, func(id string) bool { return bytes.Contains(line, []byte(id)) }) {
			return
		}
		record, err := transcript.ParseRecord(line)
		if err != nil {
			return // чужая или недописанная строка — не отчёт
		}
		prompt, ok, err := userPrompt(&row{E: record})
		if err != nil || !ok || prompt.Type != "task-notification" {
			return
		}
		for _, id := range ids {
			if strings.Contains(prompt.Text, "<task-id>"+id+"</task-id>") {
				found = append(found, Review{ID: id, Time: record.Timestamp, Report: prompt.Text})
				return
			}
		}
	})
	for i := range found {
		found[i].Report = excerptWithWords(found[i].Report, words, min(reviewReportLimit, reviewsLimit/len(found)))
	}
	return found, err
}

// eachTailLine отдаёт fn целые строки последних limit байт файла
func eachTailLine(ctx context.Context, path string, limit int64, fn func(line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	if from := info.Size() - limit; from > 0 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return fmt.Errorf("seek transcript: %w", err)
		}
		if _, err := r.ReadBytes('\n'); err != nil {
			return fmt.Errorf("read transcript: %w", err)
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			fn(line)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read transcript: %w", err)
		}
	}
}
