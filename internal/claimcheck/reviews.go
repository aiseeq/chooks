package claimcheck

import (
	"bufio"
	"bytes"
	"context"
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
	"unicode/utf8"

	"github.com/aiseeq/akit/v2/oneshot"
	"github.com/aiseeq/akit/v2/transcript"
)

const (
	// reviewsLimit — сколько символов отчётов идёт судье, поровну на отчёт, но не
	// больше reviewReportLimit на один. Живые отчёты о текстах — до 6200 символов:
	// от обрезанного остаётся меньше предела, и источник факта из него выпадал
	reviewsLimit      = 20000
	reviewReportLimit = 7000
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
// факты сверял первый, и бывает, что другой агент: его отчёт берётся по словам
// любого из текстов found. По words из длинных отчётов берутся строки. Номера, которого нет ни там, ни там, нет и здесь
func (h Hook) reviewReports(ctx context.Context, path string, found Draft, words []string) ([]Review, error) {
	ids := found.Reviews
	if len(ids) == 0 {
		return nil, nil
	}
	texts := make([][]string, len(found.texts))
	for i, t := range found.texts {
		texts[i] = longWords(answerWords(t.text))
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	agents := make([]string, len(ids))
	var unread error
	for i, id := range ids {
		full, _, err := subagentRecords(path, id)
		agents[i], unread = full, errors.Join(unread, err)
	}
	reviews, err := agentReports(ctx, path, agents, texts)
	err = errors.Join(unread, err)
	for _, id := range ids {
		reports, workerErr := h.workerReports(ctx, id)
		reviews, err = append(reviews, reports...), errors.Join(err, workerErr)
	}
	for i := range reviews {
		reviews[i].Report = excerptWithWords(reviews[i].Report, words, min(reviewReportLimit, reviewsLimit/len(reviews)))
	}
	return reviews, err
}

// aboutMinWords — у текста короче общие слова ничего не говорят
const aboutMinWords = 5

// sameTextShare — отчёт с такой долей длинных слов текста (1/2) — о нём же. На живых
// ответах у отчётов другого агента о том же тексте общих слов от 76 %, у посторонних —
// до 41 %
const sameTextShare = 2

// longWords — слова от пяти букв: короткие общие у любых двух текстов
func longWords(words []string) []string {
	return slices.DeleteFunc(slices.Clone(words), func(w string) bool { return utf8.RuneCountInString(w) < 5 })
}

// isAbout — отчёт report о тексте с длинными словами words
func isAbout(report string, words []string) bool {
	if len(words) < aboutMinWords {
		return false
	}
	same := 0
	for _, w := range answerWords(report) {
		if _, ok := slices.BinarySearch(words, w); ok {
			same++
		}
	}
	return same*sameTextShare >= len(words)
}

// subagentRecords — полный номер суб-агента id и файлы с его записью в любой сессии
// проекта. Под текстом бывает и начало номера: оно годится, когда суб-агент с ним
// один. Записи нет — номер остаётся как есть
func subagentRecords(transcriptPath, id string) (full string, paths []string, err error) {
	const prefix, suffix = "agent-", ".jsonl"
	found, err := filepath.Glob(filepath.Join(filepath.Dir(transcriptPath), "*", "subagents", prefix+id+"*"+suffix))
	if err != nil {
		return id, nil, fmt.Errorf("find subagent %s: %w", id, err)
	}
	records := map[string][]string{}
	for _, path := range found {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), prefix), suffix)
		records[name] = append(records[name], path)
	}
	for name, files := range records {
		if name == id || len(records) == 1 {
			return name, files, nil
		}
	}
	return id, nil, nil
}

// taskID — номер суб-агента в уведомлении о его конце
var taskID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`<task-id>(a[0-9a-f]{7,})</task-id>`) })

// agentReports — уведомления о конце суб-агентов в транскрипте: ids и те, чей
// отчёт об одном из текстов, texts — их длинные слова. Строка с номером, которую не
// разобрать, — ошибка вместе с найденным в остальных
func agentReports(ctx context.Context, path string, ids []string, texts [][]string) ([]Review, error) {
	var found []Review
	var broken error
	err := eachTailLine(ctx, path, reviewsTail, func(line []byte) {
		if !bytes.Contains(line, []byte("task-id")) && !slices.ContainsFunc(ids, func(id string) bool { return bytes.Contains(line, []byte(id)) }) {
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
		isOurs := func(words []string) bool { return isAbout(prompt.Text, words) }
		if m := taskID().FindStringSubmatch(prompt.Text); m != nil && (slices.Contains(ids, m[1]) || slices.ContainsFunc(texts, isOurs)) {
			found = append(found, Review{ID: m[1], Time: record.Timestamp, Report: prompt.Text})
		}
	})
	return found, errors.Join(err, broken)
}

// shortWorkerID — «дата-время», начало номера бойца
var shortWorkerID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d{4}-\d{4}$`) })

// workerTask — папка бойца worker с номером id; пусто — такого нет. Под текстом
// бывает и короткий номер, «дата-время»: он годится, когда боец с ним один
func (h Hook) workerTask(id string) (string, error) {
	if h.WorkerDir == "" || !strings.Contains(id, "-") {
		return "", nil
	}
	dir := filepath.Join(h.WorkerDir, id)
	_, err := os.Stat(dir)
	if err == nil {
		return dir, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("find worker %s: %w", id, err)
	}
	if !shortWorkerID().MatchString(id) {
		return "", nil
	}
	longer, err := filepath.Glob(dir + "-*")
	if err != nil {
		return "", fmt.Errorf("find worker %s: %w", id, err)
	}
	if len(longer) != 1 {
		return "", nil
	}
	return longer[0], nil
}

// workerReports — итог каждого захода бойца worker: последнее его сообщение в
// att<N>.jsonl
func (h Hook) workerReports(ctx context.Context, id string) ([]Review, error) {
	dir, err := h.workerTask(id)
	if err != nil || dir == "" {
		return nil, err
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
			if !bytes.Contains(line, []byte(`"agent_message"`)) { // вывод команд бывает большим, разбирать его незачем
				return
			}
			if event, ok := oneshot.ParseCodexEvent(line); ok && oneshot.IsCodexAnswer(event) {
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
