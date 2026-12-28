package claimcheck

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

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

// reviewReports — все отчёты проверявших с номерами ids: суб-агентов — из
// транскрипта, бойцов — из их папок. Последний отчёт часто только о правках,
// факты сверял первый. Номера, которого нет ни там, ни там, нет и здесь
func (h Hook) reviewReports(ctx context.Context, path string, ids, words []string) ([]Review, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	found, err := agentReports(ctx, path, ids)
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		reports, workerErr := h.workerReports(ctx, id)
		found, err = append(found, reports...), errors.Join(err, workerErr)
	}
	for i := range found {
		found[i].Report = excerptWithWords(found[i].Report, words, min(reviewReportLimit, reviewsLimit/len(found)))
	}
	return found, err
}

// agentReports — уведомления о конце суб-агентов ids в транскрипте. Строка с
// номером, которую не разобрать, — ошибка вместе с найденным в остальных
func agentReports(ctx context.Context, path string, ids []string) ([]Review, error) {
	var found []Review
	var broken error
	err := eachTailLine(ctx, path, reviewsTail, func(line []byte) {
		if !slices.ContainsFunc(ids, func(id string) bool { return bytes.Contains(line, []byte(id)) }) {
			return
		}
		record, err := transcript.ParseRecord(line)
		if err != nil {
			if bytes.HasSuffix(line, []byte("\n")) { // без конца строки — ещё пишется
				broken = fmt.Errorf("decode transcript line with a review: %w", err)
			}
			return
		}
		prompt, ok, err := userPrompt(&row{E: record})
		if err != nil {
			broken = fmt.Errorf("read transcript prompt with a review: %w", err)
			return
		}
		if !ok || prompt.Type != "task-notification" {
			return
		}
		for _, id := range ids {
			if strings.Contains(prompt.Text, "<task-id>"+id+"</task-id>") {
				found = append(found, Review{ID: id, Time: record.Timestamp, Report: prompt.Text})
				return
			}
		}
	})
	return found, errors.Join(err, broken)
}

// shortWorkerID — «дата-время», начало номера бойца
var shortWorkerID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d{4}-\d{4}$`) })

// workerReports — итог каждого захода бойца worker: последнее его сообщение в
// att<N>.jsonl. Под текстом бывает и короткий номер, «дата-время»: он годится,
// когда боец с ним один
func (h Hook) workerReports(ctx context.Context, id string) ([]Review, error) {
	if h.WorkerDir == "" || !strings.Contains(id, "-") {
		return nil, nil
	}
	dir := filepath.Join(h.WorkerDir, id)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) && shortWorkerID().MatchString(id) {
		longer, err := filepath.Glob(dir + "-*")
		if err != nil {
			return nil, fmt.Errorf("find worker %s: %w", id, err)
		}
		if len(longer) != 1 {
			return nil, nil
		}
		dir = longer[0]
	}
	rounds, err := filepath.Glob(filepath.Join(dir, "att*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("find rounds of worker %s: %w", id, err)
	}
	var found []Review
	for _, path := range rounds {
		info, err := os.Stat(path)
		if err != nil {
			return found, fmt.Errorf("stat worker round: %w", err)
		}
		last := ""
		err = eachTailLine(ctx, path, reviewsTail, func(line []byte) {
			var event struct {
				Item struct{ Type, Phase, Text string }
			}
			if bytes.Contains(line, []byte(`"agent_message"`)) && json.Unmarshal(line, &event) == nil &&
				event.Item.Type == "agent_message" && event.Item.Phase != "commentary" {
				last = event.Item.Text
			}
		})
		if err != nil {
			return found, err
		}
		if last != "" {
			found = append(found, Review{ID: id, Time: info.ModTime().Format(time.RFC3339), Report: last})
		}
	}
	return found, nil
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
