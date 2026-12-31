// Package claimcheck builds the context shown to the claim-check judge from
// the Claude Code transcript as it existed at a particular event.
package claimcheck

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/akit/v2/transcript"
)

type Input struct {
	Event         string   `json:"event"`
	Answer        string   `json:"answer"`
	UserPrompt    *Prompt  `json:"userPrompt"`
	TurnTools     []Tool   `json:"turnTools"`
	Context       Context  `json:"context"`
	Attachments   []string `json:"attachments"`
	AnswerTime    string   `json:"answerTime"`
	LastEventTime string   `json:"lastEventTime"`
	// TurnLine — строка транскрипта, с которой начат ход: ключ хода у хука,
	// судье не идёт
	TurnLine   int   `json:"-"`
	TurnOffset int64 `json:"-"`
	CallsOnly  bool  `json:"-"`
	// NoContext — поле context судье не идёт (v8t)
	NoContext bool `json:"-"`
	// Location — пояс времени во входе судьи; nil — пояс процесса, у демона он не тот, что у вызова хука
	Location *time.Location `json:"-"`
	// Channel — канал действия наружу (событие outbound): куда уйдёт answer
	Channel string `json:"channel,omitempty"`
	// Confirmed — ответы агента на прошлые возвраты Stop в этой сессии
	Confirmed []Reply `json:"confirmed,omitempty"`
	// Reviews — отчёты агентов, чьи номера стоят под текстом: «Проверил: <id>»
	Reviews []Review `json:"reviews,omitempty"`
	// fits живёт, пока собирается контекст
	fits matchingFits
}
type Prompt struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type Tool struct {
	Time         string `json:"time"`
	Name         string `json:"name"`
	Input        string `json:"input"`
	OutputLength int    `json:"outputLength"`
	Output       string `json:"output"`
	ExitCode     *int   `json:"exitCode,omitempty"`
	IsError      *bool  `json:"is_error,omitempty"`
	Skipped      int    `json:"skipped,omitempty"`
	callsOnly    bool
	// notice — уведомление или письмо хода, а не вызов
	notice   bool
	relevant bool
	// fullInput and fullOutput are the masked, uncropped texts: every refit crops
	// from them, so the crop marker counts the real length.
	fullInput      string
	fullOutput     string
	answerWords    []string
	evidenceScore  int
	evidenceScored bool
	cropWords      []string
	outputLines    []string
	outputWords    [][]string
	outputLengths  []int
	outputRunes    int
	location       *time.Location
	outputPrefix   int
	inputLines     []string
	inputWords     [][]string
	inputLengths   []int
	inputRunes     int
	// inputRetainedRunes counts the runes of fullInput that Input keeps; it is
	// set wherever Input is cut, once inputExcerptMeasured.
	inputRetainedRunes   int
	inputExcerptMeasured bool
	matcher              *wordMatcher
	positions            map[int]map[string]int
	inputPositions       map[int]map[string]int
}

func (t Tool) MarshalJSON() ([]byte, error) {
	if t.Skipped > 0 {
		return json.Marshal(struct {
			Name    string `json:"name"`
			Skipped int    `json:"skipped"`
		}{Name: t.Name, Skipped: t.Skipped})
	}
	t.Time = localTimestamp(t.Time, t.location)
	if t.callsOnly {
		return json.Marshal(struct {
			Time  string `json:"time"`
			Name  string `json:"name"`
			Input string `json:"input"`
		}{t.Time, t.Name, t.Input})
	}
	type toolAlias Tool
	return json.Marshal(toolAlias(t))
}

// localTimestamp время транскрипта (UTC, Z) в местном поясе со сдвигом:
// агенты пишут время пользователя (CET), и судья, видя 02:17:58Z рядом с
// «на 03:18 CET», принимал запуск того же хода за давний (разметка v9). Строка не во времени RFC 3339
// (пусто, условная метка фикстуры) идёт как есть: это подпись для судьи, и
// вход без неё не хуже прежнего
func localTimestamp(s string, location *time.Location) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil { //nolint:silent-error-handling подпись для судьи: строку не во времени RFC 3339 судья видит как есть
		return s
	}
	if location == nil {
		location = time.Local
	}
	return t.In(location).Format("2006-01-02T15:04:05-07:00")
}

// toolsAt — копия вызовов, время которых пишется в поясе location
func toolsAt(tools []Tool, location *time.Location) []Tool {
	if location == nil {
		return tools
	}
	tools = slices.Clone(tools)
	for i := range tools {
		tools[i].location = location
	}
	return tools
}

func (in Input) MarshalJSON() ([]byte, error) {
	in.TurnTools = toolsAt(in.TurnTools, in.Location)
	in.Context.RecentTools = toolsAt(in.Context.RecentTools, in.Location)
	in.Context.MatchingTools = toolsAt(in.Context.MatchingTools, in.Location)
	if in.CallsOnly {
		return json.Marshal(struct {
			UserPrompt *Prompt `json:"userPrompt"`
			Answer     string  `json:"answer"`
			TurnTools  []Tool  `json:"turnTools"`
		}{in.UserPrompt, in.Answer, in.TurnTools})
	}
	in.AnswerTime, in.LastEventTime = localTimestamp(in.AnswerTime, in.Location), localTimestamp(in.LastEventTime, in.Location)
	type alias Input
	if in.NoContext {
		return json.Marshal(struct {
			alias
			Context *Context `json:"context,omitempty"`
		}{alias: alias(in)})
	}
	return json.Marshal(alias(in))
}

type Context struct {
	RecentTools    []Tool `json:"recentTools"`
	PreviousAnswer string `json:"previousAnswer,omitempty"`
	MatchingTools  []Tool `json:"matchingTools,omitempty"`
}
type Options struct {
	ContextLimit int
	Unbounded    bool
	CallsOnly    bool
	// LastMessage — answer только из последнего сообщения агента, а не из
	// всех текстов хода; слова для выдержек и matchingTools берутся из него же
	// (claim-check-input --last-message)
	LastMessage bool
	// NoContext — вывод вызовов хода без проверок прошлых ходов
	// (claim-check-input --no-context)
	NoContext bool
	// Answer — текст действия наружу (событие outbound): судья видит его
	// вместо ответа, ход — тот, в котором стоит вызов на строке входа
	Answer string
	// Pending — вызов, записи о котором в транскрипте ещё нет: смещение
	// указывает на конец беседы, известной хуку; только вместе с Answer
	Pending *PendingCall
}

// PendingCall — вызов из входа хука вместо записи транскрипта
type PendingCall struct {
	ID, Name string
	Input    json.RawMessage
	Time     string
}

// row — запись, которую Claude Code сделает об этом вызове
func (c *PendingCall) row(offset int64) row {
	return row{Line: 1, Offset: offset, E: event{Type: "assistant", Timestamp: c.Time},
		Blocks: []block{{Type: "tool_use", ID: c.ID, Name: c.Name, Input: c.Input}}}
}

const (
	transcriptContextCheckInterval = 255
	DefaultContextLimit            = 21000
	turnToolsCharLimit             = 20000
	shortAnswerTurnToolsLimit      = 11500
	longAnswerContextLimit         = 10000
	largeAnswerWordThreshold       = 250
	shortAnswerInputCharLimit      = 24300
	// Текст людям итожит работу многих ходов: проверка часто стоит раньше
	// окна консольного входа. Приёмка run5 (22.12): 6 из 9 ложных отказов —
	// проверка была в сессии, но во вход не вошла
	// Предел входа держится на тексте до 250 слов; длинный документ идёт
	// судье целиком, сверх предела, с контекстом до outboundContextLimit
	outboundContextLimit       = 45000
	outboundInputCharLimit     = 60000
	toolInputCharLimit         = 300
	callsOnlyBaselineCharLimit = 150
	callsOnlyMinimumCharLimit  = 120
	callsOnlyMediumCharLimit   = 700
	callsOnlyInputCharLimit    = 1000
	toolOutputCharLimit        = 1600
	lastTurnToolsKept          = 5
	lastTurnNoticesKept        = 5
	skippedToolName            = "[пропущено]"
	contextOutputCharLimit     = 4000
	contextRecentOutputLimit   = 300
	contextPreviousAnswerLimit = 1200
	maxContextToolCalls        = 2
	// contextWindowLines — сколько строк транскрипта до начала хода ищут
	// проверки прошлых ходов (matchingTools). Разметка 40 возвратов v6 показала:
	// проверка «раньше в сессии» лежала не дальше 1315 строк до ответа, чаще ближе
	// 300. Поиск по всей сессии на транскрипте 250 МБ строил вход 155 с при сроке
	// хука 120 с.
	contextWindowLines = 2000
)

// event и block — запись транскрипта и блок её содержимого в разборе akit:
// claimcheck своего разбора записи не держит
type (
	event = transcript.Record
	block = transcript.Block
)

type row struct {
	Line   int
	Offset int64
	E      event
	Blocks []block
}

// BuildInput builds the judge input for the 1-based line, reading the tail the
// Stop hook reads, and stops when ctx is canceled.
func BuildInput(ctx context.Context, path string, line int, options Options) (*Input, error) {
	if line < 1 {
		return nil, fmt.Errorf("line must be positive")
	}
	offset, err := transcriptLineOffset(ctx, path, line)
	if err != nil {
		return nil, err
	}
	return BuildInputAtOffset(ctx, path, offset, options)
}

// BuildInputAtOffset builds an input for the complete JSONL record starting at offset.
// Options.Unbounded reads the file from its start: memory grows with the transcript.
func BuildInputAtOffset(ctx context.Context, path string, offset int64, options Options) (*Input, error) {
	rows, target, err := readTailRows(ctx, path, offset, options)
	if err != nil {
		return nil, err
	}
	in, err := buildInputFromRows(ctx, rows, target.Line, options)
	if err == nil && in.TurnLine > 0 {
		in.TurnOffset = rows[in.TurnLine-1].Offset
	}
	return in, err
}

// transcriptLineOffset preserves the developer CLI's physical --line interface.
func transcriptLineOffset(ctx context.Context, path string, line int) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	var offset int64
	for n, chunks := 1, 0; n < line; chunks++ {
		if chunks&transcriptContextCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		chunk, err := r.ReadSlice('\n')
		offset += int64(len(chunk))
		switch {
		case err == nil:
			n++
		case errors.Is(err, io.EOF):
			return 0, fmt.Errorf("no event at line %d", line)
		case !errors.Is(err, bufio.ErrBufferFull):
			return 0, fmt.Errorf("read transcript: %w", err)
		}
	}
	return offset, nil
}

// readTailRows expands a suffix window until it includes a prompt boundary and
// the full prior-context window. Rows keep suffix-relative line numbers; all
// ordering and context limits are relative to the same physical records.
func readTailRows(ctx context.Context, path string, targetOffset int64, options Options) ([]row, row, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, row{}, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, row{}, fmt.Errorf("stat transcript: %w", err)
	}
	var rows []row
	if options.Pending != nil {
		rows = []row{options.Pending.row(targetOffset)}
	} else if rows, err = readTargetRow(ctx, f, info.Size(), targetOffset); err != nil {
		return nil, row{}, err
	}
	left := targetOffset
	window := int64(1 << 20)
	orphanResultExpansionUsed := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, row{}, err
		}
		var start int64
		rows, left, start, err = expandTailRows(ctx, f, targetOffset, window, left, rows)
		if err != nil {
			return nil, row{}, err
		}
		targetIndex := sort.Search(len(rows), func(i int) bool { return rows[i].Offset >= targetOffset })
		if targetIndex == len(rows) || rows[targetIndex].Offset != targetOffset {
			return nil, row{}, fmt.Errorf("no event at offset %d", targetOffset)
		}
		target := rows[targetIndex]
		if start == 0 {
			return rows, target, nil
		}
		turnStartIndex, _, err := turnStart(rows, target.Line)
		if err != nil {
			return nil, row{}, err
		}
		answerWindowStart := answerTurnWindowStart(rows, target.Line)
		if options.Unbounded || !tailWindowComplete(rows, target.Line, turnStartIndex, answerWindowStart, false) {
			window = min(window*2, targetOffset)
			continue
		}
		orphan, err := needsOrphanCall(ctx, rows, target.Line, turnStartIndex, answerWindowStart, options, orphanResultExpansionUsed)
		if err != nil {
			return nil, row{}, err
		}
		if !orphan {
			return rows, target, nil
		}
		// A single extra MiB reaches a call just beyond the loaded suffix;
		// don't chase unrelated or missing IDs through the whole transcript.
		orphanResultExpansionUsed = true
		window = min(window+(1<<20), targetOffset)
	}
}

// readTargetRow читает и разбирает запись события по смещению targetOffset
func readTargetRow(ctx context.Context, f *os.File, size, targetOffset int64) ([]row, error) {
	if targetOffset < 0 || targetOffset >= size {
		return nil, fmt.Errorf("no event at offset %d", targetOffset)
	}
	targetReader := bufio.NewReader(io.NewSectionReader(f, targetOffset, size-targetOffset))
	targetRecord, readErr := targetReader.ReadBytes('\n')
	if len(targetRecord) == 0 {
		return nil, fmt.Errorf("no event at offset %d", targetOffset)
	}
	if readErr != nil && readErr != io.EOF {
		return nil, fmt.Errorf("read transcript target: %w", readErr)
	}
	rows, err := parseTailRows(ctx, bufio.NewReader(bytes.NewReader(targetRecord)), targetOffset)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no event at offset %d", targetOffset)
	}
	return rows, nil
}

// needsOrphanCall — окну хвоста нужно одно расширение ради вызова результата,
// видимого судье (tailHasVisibleOrphanResult); used — расширение уже было
func needsOrphanCall(ctx context.Context, rows []row, line, turnStartIndex, answerStart int, options Options, used bool) (bool, error) {
	if used || options.CallsOnly || options.NoContext {
		return false, nil
	}
	return tailHasVisibleOrphanResult(ctx, rows, line, turnStartIndex, answerStart, options)
}

// tailHasVisibleOrphanResult checks only answer-relevant tool results in the
// prior-context window. Such a result can change MatchingTools or RecentTools
// when its call is just before the loaded suffix; unrelated orphan results
// elsewhere must not force a scan to the start of a large transcript.
func tailHasVisibleOrphanResult(ctx context.Context, rows []row, line, turnStartIndex, answerStart int, options Options) (bool, error) {
	if turnStartIndex <= 0 {
		return false, nil
	}
	start := contextWindowStart(rows, turnStartIndex)
	if start < 0 || start >= turnStartIndex {
		return false, nil
	}
	kind, answer, target, err := inputDecision(rows, line, answerStart, options)
	if err != nil {
		return false, err
	}
	if options.LastMessage && kind == "stop" {
		// слова те же, что у buildInputFromRows: с LastMessage — только
		// последнее сообщение ответа
		answer = messageText(target.Blocks)
	}
	if answer == "" {
		return false, nil
	}
	matcher := newWordMatcher(answerWords(answer))
	calls := toolCallIDs(rows[:turnStartIndex])
	// MatchingTools can show an answer-relevant result from this context window;
	// appendContext can label it only if its call is present anywhere before the
	// turn. Expand when that call is outside the suffix.
	for i := start; i < line && i < len(rows); i++ {
		for j := range rows[i].Blocks {
			matched, err := orphanResultMatches(ctx, &rows[i].Blocks[j], calls, matcher)
			if err != nil || matched {
				return matched, err
			}
		}
	}
	return false, nil
}

// toolCallIDs — id вызовов инструментов в ответах агента rows
func toolCallIDs(rows []row) map[string]struct{} {
	calls := make(map[string]struct{})
	for i := range rows {
		if rows[i].E.Type != "assistant" {
			continue
		}
		for j := range rows[i].Blocks {
			if b := &rows[i].Blocks[j]; b.Type == "tool_use" && b.ID != "" {
				calls[b.ID] = struct{}{}
			}
		}
	}
	return calls
}

// orphanResultMatches — b результат вызова, которого нет в calls, и в его
// тексте есть слова ответа
func orphanResultMatches(ctx context.Context, b *block, calls map[string]struct{}, matcher *wordMatcher) (bool, error) {
	if b.Type != "tool_result" || b.ToolUseID == "" {
		return false, nil
	}
	if _, ok := calls[b.ToolUseID]; ok {
		return false, nil
	}
	text, err := plain(b.Content)
	if err != nil {
		return false, err
	}
	return matcher.containsAny(ctx, text)
}

func tailWindowComplete(rows []row, line, turnStartIndex, answerWindowStart int, atFileStart bool) bool {
	if turnStartIndex < contextWindowLines {
		return false
	}
	if turnStartIndex >= len(rows) {
		return false
	}
	// A regular message establishes the prompt boundary by itself. Queued human
	// attachments and peer deliveries depend on the preceding turn boundary.
	start := rows[turnStartIndex]
	if start.E.Type == "attachment" && (start.E.Attachment.Origin.Kind == "human" || start.E.Attachment.Type == "queued_command" && start.E.Attachment.Origin.Kind == "peer") {
		if answerWindowStart == 0 {
			return false
		}
	}
	for i := turnStartIndex + 1; i < line && i < len(rows); i++ {
		r := &rows[i]
		if r.E.Type == "attachment" && r.E.Attachment.Type == "queued_command" && r.E.Attachment.Origin.Kind == "peer" && answerWindowStart == 0 {
			return false
		}
	}
	// Without a turn_duration, answerTurnStart searches from the beginning of
	// the transcript. A compact boundary in the suffix means that this search
	// can select an earlier compaction that is outside the current window.
	// Keep expanding until the prefix is complete so stopAnswer and its
	// relevance scoring see the same text as the full-file builder.
	if !atFileStart && answerWindowStart == 0 && hasCompactBoundary(rows, line) {
		return false
	}
	return atFileStart || priorContextStateComplete(rows, turnStartIndex)
}

func hasCompactBoundary(rows []row, line int) bool {
	for i := range rows {
		if rows[i].Line >= line {
			break
		}
		if rows[i].E.Type == "system" && rows[i].E.Subtype == "compact_boundary" || rows[i].E.Type == "user" && rows[i].E.IsCompactSummary {
			return true
		}
	}
	return false
}

func priorContextStateComplete(rows []row, start int) bool {
	if start <= 0 {
		return false
	}
	hasPreviousAnswer := false
	toolCalls := 0
	for i := start - 1; i >= 0; i-- {
		r := &rows[i]
		if r.E.Type != "assistant" {
			continue
		}
		if messageText(r.Blocks) != "" {
			hasPreviousAnswer = true
		}
		for j := range r.Blocks {
			if r.Blocks[j].Type == "tool_use" {
				toolCalls++
			}
		}
		if hasPreviousAnswer && toolCalls >= maxContextToolCalls {
			return true
		}
	}
	return false
}

// expandTailRows дочитывает к rows записи окна window перед targetOffset; left —
// начало уже прочитанного. Запись, чьё начало раньше окна, ждёт следующего
// расширения. Куски читаются по одной записи: окно бывает в сотни МБ
func expandTailRows(ctx context.Context, f io.ReaderAt, targetOffset, window, left int64, rows []row) (_ []row, newLeft, start int64, err error) {
	start = max(targetOffset-window, 0)
	r := bufio.NewReaderSize(io.NewSectionReader(f, start, left-start), 1<<20)
	if start > 0 {
		skipped, err := skipLine(r)
		if errors.Is(err, io.EOF) {
			return rows, left, start, nil
		}
		if err != nil {
			return nil, left, start, fmt.Errorf("read transcript tail: %w", err)
		}
		start += skipped
	}
	newRows, err := parseTailRows(ctx, r, start)
	if err != nil {
		return nil, left, start, err
	}
	shiftRows(rows, len(newRows))
	return append(newRows, rows...), start, start, nil
}

// skipLine пропускает остаток строки и отдаёт его длину; io.EOF — перевода строки нет
func skipLine(r *bufio.Reader) (int64, error) {
	var n int64
	for {
		chunk, err := r.ReadSlice('\n')
		n += int64(len(chunk))
		if !errors.Is(err, bufio.ErrBufferFull) {
			return n, err // вызывающий отличает io.EOF и добавляет контекст
		}
	}
}

func shiftRows(rows []row, by int) {
	for i := range rows {
		rows[i].Line += by
	}
}

func parseTailRows(ctx context.Context, r *bufio.Reader, base int64) ([]row, error) {
	var rows []row
	for line := 1; ; line++ {
		if line&transcriptContextCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		record, readErr := r.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("read transcript tail: %w", readErr)
		}
		if len(record) == 0 {
			return rows, nil
		}
		offset := base
		base += int64(len(record))
		record = dropImages(bytes.TrimSuffix(record, []byte("\n")))
		e, err := transcript.ParseRecord(record)
		if err != nil {
			return nil, fmt.Errorf("decode transcript line %d: %w", line, err)
		}
		blocks, err := transcript.ParseBlocks(e.Message.Content)
		if err != nil {
			return nil, fmt.Errorf("parse transcript line %d content: %w", line, err)
		}
		rows = append(rows, row{Line: line, Offset: offset, E: e, Blocks: blocks})
	}
}

// imageMinSize — с какой длины данные картинки вырезаются из записи
const imageMinSize = 4096

// imageKeys — что стоит перед данными картинки или файла в base64: содержимое
// сообщения (порядок полей бывает разный) и toolUseResult вызова Read
var imageKeys = [][]byte{
	[]byte(`"type":"base64","data":"`),
	[]byte(`"media_type":"image/png","data":"`),
	[]byte(`"media_type":"image/jpeg","data":"`),
	[]byte(`"file":{"base64":"`),
}

// dropImages вырезает из записи данные картинок в base64: судье они не идут, а в
// ходе со снимками экрана это четыре пятых журнала, каждая картинка до трёх раз.
// Запись с вызовом инструмента не трогает: вход вызова судья видит. Кавычки в
// тексте записи экранированы, поэтому ключ без обратной черты — настоящий.
// Значение с обратной чертой не вырезается: это не base64, и ближайшая кавычка в
// нём может быть экранированной. Место записи занимается заново
func dropImages(record []byte) []byte {
	if len(record) < imageMinSize || bytes.Contains(record, []byte(`"tool_use"`)) {
		return record
	}
	for _, key := range imageKeys {
		for from := 0; ; {
			i := bytes.Index(record[from:], key)
			if i < 0 {
				break
			}
			from += i + len(key)
			size := bytes.IndexByte(record[from:], '"')
			if size >= imageMinSize && bytes.IndexByte(record[from:from+size], '\\') < 0 {
				record = append(record[:from], record[from+size:]...)
			}
		}
	}
	return record
}

func buildInputFromRows(ctx context.Context, rows []row, line int, options Options) (*Input, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start, promptStart, err := turnStart(rows, line)
	if err != nil {
		return nil, err
	}
	answerStart, err := answerTurnStart(rows, line)
	if err != nil {
		return nil, err
	}
	notificationStart, notifications := notificationWindow(rows, line, start, options)
	kind, answer, target, err := inputDecision(rows, line, answerStart, options)
	if err != nil {
		return nil, err
	}
	if (options.CallsOnly || options.LastMessage) && kind == "stop" {
		answer = messageText(target.Blocks)
	}
	input := newInput(kind, answer, target.E.Timestamp)
	input.CallsOnly = options.CallsOnly
	if answerStart < len(rows) {
		input.TurnLine = rows[answerStart].Line
	}
	words := answerWords(answer)
	answerWordCount := countAnswerWords(answer)
	matcher := newWordMatcher(words)
	results := indexToolResults(rows)
	input.AnswerTime = prefixTime(rows, line, input.AnswerTime)
	turnLimit := turnToolsCharLimit
	limit := options.ContextLimit
	if limit <= 0 {
		limit = DefaultContextLimit
	}
	if answerWordCount <= largeAnswerWordThreshold && !options.CallsOnly {
		turnLimit = shortAnswerTurnToolsLimit
	} else {
		limit = min(limit, longAnswerContextLimit)
	}
	if kind == EventOutbound {
		// Вызов этого же хода — такая же проверка: короткий текст людям не
		// должен вытеснять его из входа
		limit, turnLimit = outboundContextLimit, turnToolsCharLimit
	}
	if err := appendTurn(ctx, input, rows, results, start, notificationStart, line, answer, words, matcher, options.Unbounded, turnLimit, notifications); err != nil {
		return nil, err
	}
	if err := attachInputPrompt(input, rows, promptStart); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.CallsOnly {
		return input, nil
	}
	if options.NoContext {
		input.NoContext = true
		return input, nil
	}
	if err := appendInputContext(ctx, input, rows, results, start, answer, words, matcher, limit, options, answerWordCount); err != nil {
		return nil, err
	}
	return input, nil
}

func attachInputPrompt(input *Input, rows []row, promptStart int) error {
	if promptStart < 0 {
		return nil
	}
	promptRow := &rows[promptStart]
	prompt, _, err := userPrompt(promptRow)
	if err != nil {
		return fmt.Errorf("read user prompt at line %d: %w", promptRow.Line, err)
	}
	input.UserPrompt = prompt
	input.Attachments, err = attachments(promptRow)
	return err
}

func appendInputContext(ctx context.Context, input *Input, rows []row, results map[string]toolResultRef, start int, answer string, words []string, matcher *wordMatcher, limit int, options Options, answerWordCount int) error {
	input.fits = make(matchingFits)
	defer func() { input.fits = nil }()
	if err := appendContext(ctx, input, rows, results, start, answer, words, matcher, limit, options.Unbounded); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.Unbounded || answerWordCount > largeAnswerWordThreshold {
		return nil
	}
	return fitShortAnswerContext(ctx, input, rows, results, start, answer, words, matcher, limit)
}

func fitShortAnswerContext(ctx context.Context, input *Input, rows []row, results map[string]toolResultRef, start int, answer string, words []string, matcher *wordMatcher, limit int) error {
	sizeLimit := shortAnswerInputCharLimit
	if input.Event == EventOutbound {
		sizeLimit = outboundInputCharLimit
	}
	for {
		size, err := inputJSONSize(input)
		if err != nil {
			return err
		}
		if size <= sizeLimit {
			return nil
		}
		reduced := max(limit-(size-sizeLimit)-8, 0)
		if reduced >= limit {
			reduced = limit - 1
		}
		limit = reduced
		input.Context = Context{}
		if err := appendContext(ctx, input, rows, results, start, answer, words, matcher, limit, false); err != nil {
			return err
		}
		if limit == 0 {
			// контекст уже пуст, вход велик из-за реплики или ответа:
			// судья получает его без контекста, как вход v6
			input.Context = Context{}
			return nil
		}
	}
}

func inputJSONSize(input *Input) (int, error) {
	encoded, err := json.Marshal(input)
	if err != nil {
		return 0, fmt.Errorf("encode input size: %w", err)
	}
	return utf8.RuneCount(encoded), nil
}

// rowAtLine — запись транскрипта на строке line
func rowAtLine(rows []row, line int) (*row, error) {
	for i := range rows {
		if rows[i].Line == line {
			return &rows[i], nil
		}
	}
	return nil, fmt.Errorf("no event at line %d", line)
}

// inputDecision — событие и текст для судьи: действие наружу из options.Answer
// или решение агента на строке line
func inputDecision(rows []row, line, start int, options Options) (string, string, *row, error) {
	if options.Answer == "" {
		return decision(rows, line, start)
	}
	target, err := rowAtLine(rows, line)
	return EventOutbound, options.Answer, target, err
}

func decision(rows []row, line, start int) (string, string, *row, error) {
	target, err := rowAtLine(rows, line)
	if err != nil {
		return "", "", nil, err
	}
	answer, kind := "", "stop"
	if target.E.Type != "assistant" {
		return "", "", nil, fmt.Errorf("line %d is not an assistant decision", line)
	}
	for i := range target.Blocks {
		b := &target.Blocks[i]
		if b.Type == "tool_use" && isSend(b.Name) {
			kind = "send"
			answer, err = stringField(b.Input, "message")
			if err != nil {
				return "", "", nil, err
			}
			if answer == "" {
				answer, err = stringField(b.Input, "text")
				if err != nil {
					return "", "", nil, err
				}
			}
			break
		}
	}
	if kind == "stop" {
		answer = stopAnswer(rows, line, start)
	}
	if answer == "" {
		return "", "", nil, fmt.Errorf("line %d has no answer text or send call", line)
	}
	return kind, answer, target, nil
}

func stopAnswer(rows []row, line, start int) string {
	var answer strings.Builder
	for i := start; i < len(rows); i++ {
		r := &rows[i]
		if r.Line > line {
			break
		}
		if r.E.Type == "assistant" {
			answer.WriteString(messageText(r.Blocks))
		}
	}
	return answer.String()
}

func messageText(blocks []block) string {
	var text strings.Builder
	for i := range blocks {
		b := &blocks[i]
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return text.String()
}

func isSend(name string) bool { return name == "SendMessage" || name == "SendToProject" }

// The prompt is the latest human or peer user message. A peer attachment is a
// letter delivered during a turn: it replaces the prompt of a turn no human
// wrote in, and that turn keeps the calls made before the letter. Later turns
// opened by notifications start at the letter, as they would at any prompt.
// Notifications never replace the prompt.
// Consecutive queued human messages in one turn share the first one's tools.
// Compaction limits tools but does not replace the prompt. Answer and Send
// retry boundaries use the original per-turn rule independently.
func turnStart(rows []row, line int) (int, int, error) {
	state := turnStartState{prompt: -1, queued: -1, compact: -1, lastEnd: -1, lastHuman: -1, letter: -1}
	for i := range rows {
		if rows[i].Line >= line {
			break
		}
		if err := state.consider(&rows[i], i); err != nil {
			return 0, 0, err
		}
	}
	if state.compact > state.start {
		state.start = state.compact
	}
	if state.prompt < 0 && state.compact >= 0 {
		state.prompt = state.compact
	}
	return state.start, state.prompt, nil
}

type turnStartState struct {
	start, prompt, queued, compact, lastEnd, lastHuman int
	// letter — последнее письмо, доставленное посреди хода
	letter int
}

func (s *turnStartState) consider(r *row, index int) error {
	if r.E.Type == "system" && r.E.Subtype == "turn_duration" {
		s.lastEnd, s.queued = index, -1
		s.start = max(s.start, s.letter)
		return nil
	}
	isCompact, err := isCompactSummary(r)
	if err != nil {
		return err
	}
	if isCompact || r.E.Type == "system" && r.E.Subtype == "compact_boundary" {
		s.compact = index
		return nil
	}
	begins, err := beginsTurn(r)
	if err != nil {
		return fmt.Errorf("classify transcript line %d as turn start: %w", r.Line, err)
	}
	switch {
	case begins:
		s.recordPrompt(r, index)
	case s.isPeerDelivery(r):
		s.prompt, s.letter = index, index
		s.start = max(s.start, s.lastEnd)
	}
	return nil
}

func (s *turnStartState) isPeerDelivery(r *row) bool {
	return r.E.Type == "attachment" && r.E.Attachment.Type == "queued_command" &&
		r.E.Attachment.Origin.Kind == "peer" && r.E.Attachment.CommandMode != "task-notification" &&
		s.lastEnd >= 0 && s.lastHuman <= s.lastEnd
}

func (s *turnStartState) recordPrompt(r *row, index int) {
	s.prompt = index
	humanAttachment := r.E.Type == "attachment" && r.E.Attachment.Origin.Kind == "human"
	if humanAttachment || r.E.Type == "user" && r.E.Origin.Kind != "peer" {
		s.lastHuman = index
	}
	if !humanAttachment {
		s.queued, s.start = -1, index
		return
	}
	if s.queued < 0 {
		s.queued = index
	}
	s.start = s.queued
}

func answerTurnStart(rows []row, line int) (int, error) {
	start := answerTurnWindowStart(rows, line)
	found := false
	for i := start; i < len(rows) && rows[i].Line < line; i++ {
		begins, err := beginsAnswerTurn(&rows[i])
		if err != nil {
			return 0, fmt.Errorf("classify transcript line %d as turn start: %w", rows[i].Line, err)
		}
		if !begins {
			continue
		}
		if !found || earlierEvent(rows[i], rows[start]) {
			start = i
			found = true
		}
	}
	return start, nil
}

// notificationWindow — с какой строки брать итоги фоновых задач и письма в
// turnTools и брать ли их
func notificationWindow(rows []row, line, start int, options Options) (from int, on bool) {
	switch {
	case options.NoContext:
		return answerTurnWindowStart(rows, line), true
	case options.Answer != "":
		// Текст людям часто стоит на итоге суб-агента этого хода. Итоги до
		// начала хода — в context (notificationTool)
		return start + 1, true
	}
	return 0, false
}

func answerTurnWindowStart(rows []row, line int) int {
	lastEnd := -1
	for i := range rows {
		r := &rows[i]
		if r.Line >= line {
			break
		}
		if r.E.Type == "system" && r.E.Subtype == "turn_duration" {
			lastEnd = i
		}
	}
	return lastEnd + 1
}

func earlierEvent(a, b row) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a.E.Timestamp)
	tb, errB := time.Parse(time.RFC3339Nano, b.E.Timestamp)
	if errA == nil && errB == nil {
		return ta.Before(tb)
	}
	return a.Line < b.Line
}

func beginsAnswerTurn(r *row) (bool, error) {
	compact, err := isCompactSummary(r)
	if err != nil {
		return false, err
	}
	if compact {
		return true, nil
	}
	if r.E.Type == "system" && r.E.Subtype == "compact_boundary" {
		return true, nil
	}
	if r.E.Type == "attachment" {
		return beginsAttachmentAnswerTurn(r), nil
	}
	if r.E.Type != "user" {
		return false, nil
	}
	if r.E.Origin.Kind == "task-notification" {
		return true, nil
	}
	return beginsUserTurn(r)
}

func beginsAttachmentAnswerTurn(r *row) bool {
	kind := r.E.Attachment.Origin.Kind
	return r.E.Attachment.CommandMode == "task-notification" || (r.E.Attachment.Type == "queued_command" && (kind == "human" || kind == "peer" || kind == "task-notification"))
}

func newInput(kind, answer, answerTime string) *Input {
	return &Input{Event: kind, Answer: mask(answer), AnswerTime: answerTime, TurnTools: []Tool{}, Attachments: []string{}, Context: Context{RecentTools: []Tool{}}}
}

func prefixTime(rows []row, line int, answerTime string) string {
	// Transcript line order is authoritative if adjacent timestamps wobble by milliseconds.
	for i := range rows {
		r := &rows[i]
		if r.Line < line && r.E.Timestamp != "" {
			answerTime = laterTimestamp(answerTime, r.E.Timestamp)
		}
	}
	return answerTime
}

func appendTurn(ctx context.Context, out *Input, rows []row, results map[string]toolResultRef, start, notificationStart, line int, answer string, words []string, matcher *wordMatcher, unbounded bool, limit int, notifications bool) error {
	if start >= 0 && start < len(rows) {
		p, hasPrompt, err := userPrompt(&rows[start])
		if err != nil {
			return fmt.Errorf("read user prompt at line %d: %w", rows[start].Line, err)
		}
		if hasPrompt {
			out.UserPrompt = p
		}
		attachments, err := attachments(&rows[start])
		if err != nil {
			return fmt.Errorf("read attachments at line %d: %w", rows[start].Line, err)
		}
		out.Attachments = append(out.Attachments, attachments...)
	}
	for i := start; i < len(rows) && rows[i].Line <= line; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := &rows[i]
		if r.Line < line && r.E.Timestamp != "" {
			out.LastEventTime = r.E.Timestamp
		}
		if r.E.Type == "assistant" {
			if err := appendCallTools(ctx, out, r, rows, results, i, line, words, matcher, unbounded); err != nil {
				return err
			}
		}
	}
	if notifications {
		if err := appendTurnNotifications(ctx, out, rows, notificationStart, line, words, matcher); err != nil {
			return err
		}
	}
	if !unbounded {
		tools, err := boundToolsContext(ctx, out.TurnTools, answer, limit)
		if err != nil {
			return err
		}
		out.TurnTools = tools
	}
	return nil
}

func appendTurnNotifications(ctx context.Context, out *Input, rows []row, start, line int, words []string, matcher *wordMatcher) error {
	for i := start; i < len(rows) && rows[i].Line <= line; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := appendNotificationOutputTool(out, &rows[i], words, matcher); err != nil {
			return err
		}
	}
	return nil
}

func appendNotificationOutputTool(out *Input, r *row, words []string, matcher *wordMatcher) error {
	notice, ok, err := notificationOutputTool(r, words, matcher)
	if err != nil {
		return fmt.Errorf("read notification at line %d: %w", r.Line, err)
	}
	if !ok {
		return nil
	}
	notice.notice, notice.relevant = true, true
	notice.evidenceScore = answerWordOccurrences(notice, words)
	notice.evidenceScored = true
	out.TurnTools = append(out.TurnTools, notice)
	return nil
}

func notificationOutputTool(r *row, words []string, matcher *wordMatcher) (Tool, bool, error) {
	if r.E.Type != "user" && r.E.Type != "attachment" {
		return Tool{}, false, nil
	}
	prompt, ok, err := userPrompt(r)
	if err != nil || !ok {
		return Tool{}, false, err
	}
	if prompt.Type == "human" && strings.Contains(prompt.Text, "<task-notification>") {
		// Some transcript writers store task notifications as ordinary user
		// records whose content still carries the explicit notification envelope.
		prompt.Type = "task-notification"
	}
	if prompt.Type != "task-notification" && prompt.Type != "peer" {
		return Tool{}, false, nil
	}
	text := mask(prompt.Text)
	if prompt.Type == "task-notification" {
		if resultStart := strings.Index(text, "<result>"); resultStart >= 0 {
			text = text[resultStart:]
		}
	}
	return Tool{
		Time: r.E.Timestamp, Name: prompt.Type,
		OutputLength: utf8.RuneCountInString(text), Output: text,
		fullOutput: text, answerWords: words, matcher: matcher, outputPrefix: 300,
	}, true, nil
}

func appendCallTools(ctx context.Context, out *Input, r *row, rows []row, results map[string]toolResultRef, index, line int, words []string, matcher *wordMatcher, unbounded bool) error {
	for j := range r.Blocks {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := &r.Blocks[j]
		if b.Type != "tool_use" {
			continue
		}
		t, err := toolFromCall(ctx, r, b, rows, results, index, line, words, matcher, unbounded, out.CallsOnly)
		if err != nil {
			return err
		}
		if out.CallsOnly {
			t.callsOnly = true
			if t.relevant {
				t.evidenceScore = answerWordOccurrences(t, words)
			}
			t.evidenceScored = true
			t.Output, t.fullOutput = "", ""
			t.outputWords = nil
			t.OutputLength, t.ExitCode, t.IsError = 0, nil, nil
		}
		out.TurnTools = append(out.TurnTools, t)
	}
	return nil
}

func appendContext(ctx context.Context, out *Input, rows []row, results map[string]toolResultRef, start int, answer string, words []string, matcher *wordMatcher, limit int, unbounded bool) error {
	priorCalls := make(map[string]*block)
	type recentCall struct{ rowIndex, blockIndex int }
	recent := make([]recentCall, 0, maxContextToolCalls)
	for i := range start {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := &rows[i]
		if r.E.Type == "assistant" {
			text := messageText(r.Blocks)
			if text != "" {
				out.Context.PreviousAnswer = mask(text)
			}
			for j := range r.Blocks {
				if r.Blocks[j].Type != "tool_use" {
					continue
				}
				priorCalls[r.Blocks[j].ID] = &r.Blocks[j]
				recent = append(recent, recentCall{i, j})
				if len(recent) > maxContextToolCalls {
					recent = recent[1:]
				}
			}
		}
	}
	// Результат прошлого вызова идёт после строки вызова, иногда уже в этом
	// ходе: ищем его до конца прочитанного (строки ответа), а не до r.Line
	last := rows[len(rows)-1].Line
	for _, call := range recent {
		r := &rows[call.rowIndex]
		tool, err := toolFromCall(ctx, r, &r.Blocks[call.blockIndex], rows, results, call.rowIndex, last, words, matcher, unbounded, false)
		if err != nil {
			return err
		}
		if !unbounded {
			tool.Output = excerptWithWordsCached(tool.fullOutput, words, contextRecentOutputLimit, tool.matcher, tool.positions)
		}
		out.Context.RecentTools = append(out.Context.RecentTools, tool)
	}
	if !unbounded {
		out.Context.PreviousAnswer = excerpt(out.Context.PreviousAnswer, contextPreviousAnswerLimit)
	}
	if err := appendMatchingTools(ctx, out, rows, start, priorCalls, answer, limit, unbounded); err != nil {
		return err
	}
	if !unbounded {
		return boundContext(&out.Context, limit)
	}
	return nil
}

func appendMatchingTools(ctx context.Context, out *Input, rows []row, start int, calls map[string]*block, answer string, limit int, unbounded bool) error {
	words := answerWords(answer)
	matcher := newWordMatcher(words)
	var candidates []Tool
	for i := contextWindowStart(rows, start); i < start; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := &rows[i]
		tool, ok, err := notificationTool(ctx, r, words, matcher, out.Event == EventOutbound)
		if err != nil {
			return err
		}
		if ok {
			candidates = append(candidates, tool)
		}
		for j := range r.Blocks {
			b := &r.Blocks[j]
			tool, _, ok, err := matchingTool(ctx, r, b, calls, words, matcher)
			if err != nil {
				return err
			}
			if ok {
				candidates = append(candidates, tool)
			}
		}
	}
	if unbounded {
		out.Context.MatchingTools = append(out.Context.MatchingTools, candidates...)
		return nil
	}
	return selectMatchingTools(ctx, out, candidates, words, matcher, limit)
}

// contextWindowStart — индекс первой строки окна поиска проверок прошлых
// ходов: не раньше contextWindowLines строк до начала хода
func contextWindowStart(rows []row, start int) int {
	if start <= 0 || start > len(rows) {
		return 0
	}
	first := rows[start-1].Line - contextWindowLines
	return sort.Search(start, func(i int) bool { return rows[i].Line > first })
}

// notificationTool — уведомление (итог фоновой задачи или суб-агента) или
// письмо сессии из прошлого хода как кандидат matchingTools: агент мог
// опереться на него, как на вывод вызова. isHumanShown — сюда же реплики
// пользователя: ими подтверждается его ответ. Имя — тип реплики, входа нет
func notificationTool(ctx context.Context, r *row, words []string, matcher *wordMatcher, isHumanShown bool) (Tool, bool, error) {
	if r.E.Type != "user" && r.E.Type != "attachment" {
		return Tool{}, false, nil
	}
	prompt, ok, err := userPrompt(r)
	if err != nil || !ok {
		return Tool{}, false, err
	}
	if prompt.Type == "human" && isHumanShown {
		prompt = spokenPrompt(prompt.Text)
	}
	if prompt.Type != "task-notification" && prompt.Type != "peer" && !(isHumanShown && prompt.Type == "human") {
		return Tool{}, false, nil
	}
	content, err := json.Marshal(prompt.Text)
	if err != nil {
		return Tool{}, false, fmt.Errorf("encode %s text: %w", prompt.Type, err)
	}
	b := block{Type: "tool_result", Content: content}
	tool, _, ok, err := matchingTool(ctx, r, &b, nil, words, matcher)
	if err != nil || !ok {
		return Tool{}, false, err
	}
	tool.Name = prompt.Type
	return tool, true, nil
}

// serviceRecordRE — запись user, которую сделал не пользователь: вывод команды
// `!` или `/`, сама команда, отметка о прерывании
var serviceRecordRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:<(?:bash-|local-command-|command-)[a-z]+>|\[Request interrupted)`)
})

// spokenPrompt — слова пользователя из записи user. Служебная запись — не его
// слова: принятая за них, она подтвердила бы согласие, которого он не давал
func spokenPrompt(text string) *Prompt {
	text = strings.TrimSpace(systemReminderRE().ReplaceAllString(text, ""))
	switch {
	case strings.HasPrefix(text, "<task-notification>"):
		return &Prompt{Type: "task-notification", Text: text}
	case text == "" || serviceRecordRE().MatchString(text):
		return &Prompt{Type: "service"}
	}
	return &Prompt{Type: "human", Text: text}
}

func selectMatchingTools(ctx context.Context, out *Input, candidates []Tool, words []string, matcher *wordMatcher, limit int) error {
	fullWords := make([][]string, len(candidates))
	minimumSizes := make([]int, len(candidates))
	for i := range candidates {
		tool := &candidates[i]
		fullWords[i] = wordsVisibleInTool(Tool{Input: tool.fullInput, Output: tool.fullOutput, matcher: matcher}, words)
		minimum, err := toolsJSONSize([]Tool{{Name: tool.Name}})
		if err != nil {
			return err
		}
		minimumSizes[i] = minimum
	}
	selected := make([]bool, len(candidates))
	remaining := make(map[string]bool)
	for _, visible := range fullWords {
		for _, word := range visible {
			remaining[word] = true
		}
	}
	for i := range out.Context.RecentTools {
		for _, word := range wordsVisibleInTool(out.Context.RecentTools[i], words) {
			delete(remaining, word)
		}
	}
	chosen, err := greedyMatchingTools(ctx, out, candidates, fullWords, minimumSizes, selected, remaining, words, limit)
	if err != nil {
		return err
	}
	if out.Event == EventOutbound {
		if err := secondMatchingPass(ctx, out, candidates, fullWords, minimumSizes, chosen, words, limit); err != nil {
			return err
		}
	}
	for i := range candidates {
		if tool, ok := chosen[i]; ok {
			out.Context.MatchingTools = append(out.Context.MatchingTools, tool)
		}
	}
	return nil
}

// secondMatchingPass добавляет к chosen по второму вызову на слова текста
// людям. Первый проход берёт на слово один вызов и часто находит то, что агент
// написал сам (файл с этим же текстом), а переписка, где это видно, остаётся
// вне входа, хотя места в нём больше половины
func secondMatchingPass(ctx context.Context, out *Input, candidates []Tool, fullWords [][]string, minimumSizes []int, chosen map[int]Tool, words []string, limit int) error {
	selected := make([]bool, len(candidates))
	remaining := make(map[string]bool)
	first := *out
	first.Context.MatchingTools = slices.Clone(out.Context.MatchingTools)
	for i := range candidates {
		tool, taken := chosen[i]
		if taken {
			selected[i] = true
			first.Context.MatchingTools = append(first.Context.MatchingTools, tool)
			continue
		}
		for _, word := range fullWords[i] {
			remaining[word] = true
		}
	}
	second, err := greedyMatchingTools(ctx, &first, candidates, fullWords, minimumSizes, selected, remaining, words, limit)
	if err != nil {
		return err
	}
	// Второй проход не вытесняет первый: берётся только то, что входит в остаток
	// предела, сначала поздние вызовы
	size, err := contextJSONSize(first.Context)
	if err != nil {
		return err
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		tool, ok := second[i]
		if !ok {
			continue
		}
		added, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return err
		}
		if size+added <= limit {
			chosen[i], size = tool, size+added
		}
	}
	return nil
}

func greedyMatchingTools(ctx context.Context, out *Input, candidates []Tool, fullWords [][]string, minimumSizes []int, selected []bool, remaining map[string]bool, words []string, limit int) (map[int]Tool, error) {
	chosen := make(map[int]Tool)
	currentSize, err := contextJSONSize(out.Context)
	if err != nil {
		return nil, err
	}
	available := limit - currentSize - 32
	for len(chosen) < len(candidates) {
		unseen := unseenWords(words, remaining)
		best, _, _, bestTool, err := bestMatchingTool(ctx, candidates, fullWords, minimumSizes, selected, remaining, words, unseen, available, out.fits)
		if err != nil {
			return nil, err
		}
		if best < 0 {
			break
		}
		selected[best] = true
		chosen[best] = bestTool
		for _, word := range wordsVisibleInTool(bestTool, words) {
			delete(remaining, word)
		}
	}
	return chosen, nil
}

func bestMatchingTool(ctx context.Context, candidates []Tool, fullWords [][]string, minimumSizes []int, selected []bool, remaining map[string]bool, words, unseen []string, available int, fits matchingFits) (int, int, int, Tool, error) {
	best, bestScore, bestSize, bestTool := -1, 0, 0, Tool{}
	for i := range candidates {
		if err := ctx.Err(); err != nil {
			return -1, 0, 0, Tool{}, err
		}
		fit, score, size, eligible, err := matchingCandidate(ctx, candidates, fullWords, minimumSizes, selected, remaining, words, unseen, i, available, fits)
		if err != nil {
			return -1, 0, 0, Tool{}, err
		}
		if !eligible {
			continue
		}
		if score*bestSize > bestScore*size || score*bestSize == bestScore*size && score > bestScore {
			best, bestScore, bestSize, bestTool = i, score, size, fit
		}
	}
	return best, bestScore, bestSize, bestTool, nil
}

func matchingCandidate(ctx context.Context, candidates []Tool, fullWords [][]string, minimumSizes []int, selected []bool, remaining map[string]bool, words, unseen []string, i, available int, fits matchingFits) (Tool, int, int, bool, error) {
	if selected[i] || !hasRemainingWord(fullWords[i], remaining) {
		selected[i] = true
		return Tool{}, 0, 0, false, nil
	}
	if available < minimumSizes[i] {
		selected[i] = true
		return Tool{}, 0, 0, false, nil
	}
	fit, ok, err := fits.at(ctx, candidates, fullWords[i], words, unseen, i, available)
	if err != nil {
		return Tool{}, 0, 0, false, err
	}
	if !ok {
		selected[i] = true
		return Tool{}, 0, 0, false, nil
	}
	return fit.tool, countVisibleWords(fit.visible, remaining), fit.size, true, nil
}

// matchingFits — готовые выдержки кандидатов matchingTools. Отбор на каждом шаге
// сравнивает всех кандидатов, а вход, который не уложился в предел, собирается
// заново: без памяти одни и те же выдержки строились бы десятки раз
type matchingFits map[fitKey]matchingFit

// fitKey — от чего зависит выдержка: кандидат, непоказанные слова, которые есть в
// нём или в метке обрезки, и предел; 0 — предел её не урезал
type fitKey struct {
	candidate int
	unseen    string
	available int
}

type matchingFit struct {
	tool    Tool
	visible []string
	size    int
}

// at — выдержка кандидата i не больше available; false — не помещается никакая
func (f matchingFits) at(ctx context.Context, candidates []Tool, own, words, unseen []string, i, available int) (matchingFit, bool, error) {
	var known []string
	for _, word := range unseen {
		if _, has := slices.BinarySearch(own, word); has || cutMarkWord(word) {
			known = append(known, word)
		}
	}
	key := fitKey{candidate: i, unseen: strings.Join(known, "\n")}
	for _, budget := range []int{math.MaxInt, available} {
		if budget == available {
			key.available = available
		}
		fit, ready := f[key]
		if !ready {
			tool, ok, err := fitCandidate(ctx, candidates, unseen, i, budget)
			if err != nil || !ok {
				return matchingFit{}, false, err
			}
			size, err := toolsJSONSize([]Tool{tool})
			if err != nil {
				return matchingFit{}, false, err
			}
			fit = matchingFit{tool: tool, visible: wordsVisibleInTool(tool, words), size: size}
			f[key] = fit
		}
		if fit.size <= available {
			return fit, true, nil
		}
	}
	return matchingFit{}, false, nil
}

// cutMarkWord — слово ответа может найтись в метке обрезки, которой нет в
// исходном тексте: «[обрезано: 12 знаков из 500]», «[… 7 строк …]»
func cutMarkWord(word string) bool {
	return strings.Contains("обрезано знаков строк", word) || strings.Trim(word, "0123456789") == ""
}

func fitCandidate(ctx context.Context, candidates []Tool, unseen []string, i, budget int) (Tool, bool, error) {
	candidate := candidates[i]
	candidate.answerWords = unseen
	if candidate.outputLines == nil {
		if err := indexToolOutput(ctx, &candidate); err != nil {
			return Tool{}, false, err
		}
	}
	if candidate.inputLines == nil {
		if err := indexToolInput(ctx, &candidate); err != nil {
			return Tool{}, false, err
		}
	}
	candidates[i] = candidate
	return fitContextTool(candidate, budget)
}

func hasRemainingWord(words []string, remaining map[string]bool) bool {
	for _, word := range words {
		if remaining[word] {
			return true
		}
	}
	return false
}

func contextJSONSize(c Context) (int, error) {
	encoded, err := json.Marshal(c)
	if err != nil {
		return 0, fmt.Errorf("encode context size: %w", err)
	}
	return utf8.RuneCount(encoded), nil
}

func fitContextTool(tool Tool, budget int) (Tool, bool, error) {
	if budget <= 0 {
		return Tool{}, false, nil
	}
	if len(tool.cropWords) > 0 && sameWords(tool.answerWords, tool.cropWords) {
		size, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return Tool{}, false, err
		}
		if size <= budget {
			return tool, true, nil
		}
	}
	tool.cropWords = nil
	inputLimit, outputLimit := toolInputCharLimit, contextOutputCharLimit
	for {
		tool.Input = toolInputExcerpt(tool, inputLimit)
		tool.Output = toolOutputExcerpt(tool, outputLimit)
		size, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return Tool{}, false, err
		}
		if size <= budget {
			return tool, true, nil
		}
		over := size - budget
		switch {
		case outputLimit > 0 && outputLimit >= inputLimit:
			outputLimit = max(outputLimit-over, 0)
		case inputLimit > 0:
			inputLimit = max(inputLimit-over, 0)
		case outputLimit > 0:
			outputLimit = max(outputLimit-over, 0)
		default:
			return Tool{}, false, nil
		}
	}
}

// wholeInputPositions keys the answer word positions of a whole input in its
// positions cache, apart from the positions of its lines.
const wholeInputPositions = -1

func toolInputExcerpt(tool Tool, limit int) string {
	// A calls-only minimum window keeps the answer words of the whole input: the
	// line excerpt spends so small a limit on line markers and loses the words.
	if tool.callsOnly && limit > 0 && limit <= callsOnlyMinimumCharLimit && utf8.RuneCountInString(tool.fullInput) > limit {
		return excerptAroundWords(tool.fullInput, tool.answerWords, limit, tool.matcher, tool.inputPositions, wholeInputPositions)
	}
	if tool.inputLines == nil {
		return excerptWithWordsCached(tool.fullInput, tool.answerWords, limit, tool.matcher, tool.inputPositions)
	}
	return excerptWithWordsIndexed(tool.fullInput, tool.answerWords, limit, tool.inputLines, tool.inputWords, tool.inputLengths, tool.inputRunes, tool.matcher, tool.inputPositions)
}

func toolOutputExcerpt(tool Tool, limit int) string {
	if tool.outputPrefix > 0 {
		prefix, rest := splitRunes(tool.fullOutput, min(tool.outputPrefix, limit))
		remaining := max(limit-utf8.RuneCountInString(prefix), 0)
		return prefix + excerptWithWordsCached(rest, tool.answerWords, remaining, tool.matcher, tool.positions)
	}
	if tool.outputLines == nil {
		return excerptWithWordsCached(tool.fullOutput, tool.answerWords, limit, tool.matcher, tool.positions)
	}
	return excerptWithWordsIndexed(tool.fullOutput, tool.answerWords, limit, tool.outputLines, tool.outputWords, tool.outputLengths, tool.outputRunes, tool.matcher, tool.positions)
}

func splitRunes(s string, n int) (string, string) {
	if n <= 0 {
		return "", s
	}
	for i := range s {
		if n == 0 {
			return s[:i], s[i:]
		}
		n--
	}
	return s, ""
}

// matchingTool — результат прошлого вызова со словом ответа, вывод целиком:
// выдержку под бюджет режет selectMatchingTools
func matchingTool(ctx context.Context, r *row, b *block, calls map[string]*block, words []string, matcher *wordMatcher) (Tool, string, bool, error) {
	if b.Type != "tool_result" {
		return Tool{}, "", false, nil
	}
	text, err := plain(b.Content)
	if err != nil {
		return Tool{}, "", false, err
	}
	matched, err := matcher.containsAny(ctx, text)
	if err != nil {
		return Tool{}, "", false, err
	}
	if !matched {
		return Tool{}, "", false, nil
	}
	name, input := "tool", ""
	if call, ok := calls[b.ToolUseID]; ok {
		name = call.Name
		input = mask(string(call.Input))
	}
	outputLimit := utf8.RuneCountInString(text)
	maskedOutput := mask(text)
	outputLines, outputWords, outputLengths := []string(nil), [][]string(nil), []int(nil)
	positions := make(map[int]map[string]int)
	inputPositions := make(map[int]map[string]int)
	outputRunes := utf8.RuneCountInString(maskedOutput)
	tool := Tool{Time: r.E.Timestamp, Name: name, Input: input, OutputLength: utf8.RuneCountInString(text), Output: excerptWithWordsIndexed(maskedOutput, words, outputLimit, outputLines, outputWords, outputLengths, outputRunes, matcher, positions), fullInput: input, fullOutput: maskedOutput, answerWords: words, outputLines: outputLines, outputWords: outputWords, outputLengths: outputLengths, outputRunes: outputRunes, matcher: matcher, positions: positions, inputPositions: inputPositions}
	return tool, tool.Output, true, nil
}

func indexToolOutput(ctx context.Context, tool *Tool) error {
	tool.outputLines = splitExcerptLines(tool.fullOutput)
	indexed, err := answerLineWords(ctx, tool.outputLines, tool.matcher)
	if err != nil {
		return err
	}
	tool.outputWords = indexed
	tool.outputLengths = make([]int, len(tool.outputLines))
	for i, line := range tool.outputLines {
		tool.outputLengths[i] = utf8.RuneCountInString(line)
	}
	tool.outputRunes = utf8.RuneCountInString(tool.fullOutput)
	return nil
}

func indexToolInput(ctx context.Context, tool *Tool) error {
	tool.inputLines = splitExcerptLines(tool.fullInput)
	indexed, err := answerLineWords(ctx, tool.inputLines, tool.matcher)
	if err != nil {
		return err
	}
	tool.inputWords = indexed
	tool.inputLengths = make([]int, len(tool.inputLines))
	for i, line := range tool.inputLines {
		tool.inputLengths[i] = utf8.RuneCountInString(line)
	}
	tool.inputRunes = utf8.RuneCountInString(tool.fullInput)
	return nil
}

func laterTimestamp(a, b string) string {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		if tb.After(ta) {
			return b
		}
		return a
	}
	if b > a {
		return b
	}
	return a
}

func beginsTurn(r *row) (bool, error) {
	compact, err := isCompactSummary(r)
	if err != nil {
		return false, err
	}
	if compact {
		return true, nil
	}
	if r.E.Type == "system" && r.E.Subtype == "compact_boundary" {
		return true, nil
	}
	if r.E.Type == "attachment" {
		return r.E.Attachment.Type == "queued_command" && r.E.Attachment.Origin.Kind == "human", nil
	}
	if r.E.Type != "user" {
		return false, nil
	}
	return beginsUserTurn(r)
}

func beginsUserTurn(r *row) (bool, error) {
	if r.E.Origin.Kind == "peer" {
		return true, nil
	}
	if r.E.Origin.Kind == "task-notification" {
		return false, nil
	}
	if r.E.IsMeta || (r.E.Origin.Kind != "" && r.E.Origin.Kind != "human") {
		return false, nil
	}
	for i := range r.Blocks {
		b := &r.Blocks[i]
		if b.Type == "tool_result" {
			return false, nil
		}
	}
	text, err := plain(r.E.Message.Content)
	if err != nil {
		return false, err
	}
	text = strings.TrimSpace(systemReminderRE().ReplaceAllString(text, ""))
	if strings.Contains(text, "<command-name>") || strings.Contains(text, "<local-command-caveat>") || strings.Contains(text, "<local-command-stdout>") {
		return false, nil
	}
	attachments, err := attachments(r)
	if err != nil {
		return false, err
	}
	return text != "" || len(attachments) > 0, nil
}

var systemReminderRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`) })

func userPrompt(r *row) (*Prompt, bool, error) {
	compact, err := isCompactSummary(r)
	if err != nil {
		return nil, false, err
	}
	if compact {
		return &Prompt{Type: "compact", Text: "context compacted"}, true, nil
	}
	if r.E.Type == "system" && r.E.Subtype == "compact_boundary" {
		return &Prompt{Type: "compact", Text: "context compacted"}, true, nil
	}
	if r.E.Type == "user" {
		return userRecordPrompt(r)
	}
	if r.E.Type == "attachment" {
		return attachmentPrompt(r)
	}
	return nil, false, nil
}

func userRecordPrompt(r *row) (*Prompt, bool, error) {
	if r.E.Origin.Kind == "peer" || r.E.Origin.Kind == "task-notification" {
		text, err := plain(r.E.Message.Content)
		if err != nil {
			return nil, false, err
		}
		if r.E.Origin.Kind == "peer" {
			text = cleanPeerText(text)
		}
		return &Prompt{Type: r.E.Origin.Kind, Text: mask(text)}, true, nil
	}
	if r.E.Origin.Kind != "" && r.E.Origin.Kind != "human" || r.E.IsMeta {
		return nil, false, nil
	}
	text, err := humanText(r)
	if err != nil {
		return nil, false, err
	}
	attached, err := hasAttachment(r)
	if err != nil {
		return nil, false, err
	}
	if text != "" || attached {
		return &Prompt{Type: "human", Text: mask(text)}, true, nil
	}
	return nil, false, nil
}

func attachmentPrompt(r *row) (*Prompt, bool, error) {
	if r.E.Attachment.CommandMode == "" && r.E.Attachment.Type == "" {
		return nil, false, nil
	}
	typ := r.E.Attachment.Origin.Kind
	if typ == "" {
		typ = r.E.Attachment.CommandMode
	}
	if typ == "" {
		typ = r.E.Attachment.Type
	}
	if r.E.Attachment.CommandMode == "task-notification" {
		typ = "task-notification"
	}
	text, err := plain(r.E.Attachment.Prompt)
	if err != nil {
		return nil, false, fmt.Errorf("decode attachment prompt: %w", err)
	}
	if typ == "peer" {
		text = cleanPeerText(text)
	}
	return &Prompt{Type: typ, Text: mask(text)}, true, nil
}

func humanText(r *row) (string, error) {
	var s strings.Builder
	for i := range r.Blocks {
		if r.Blocks[i].Type == "text" {
			s.WriteString(r.Blocks[i].Text)
		}
	}
	for i := range r.Blocks {
		if r.Blocks[i].Type == "image" {
			s.WriteString("\n[image]")
		}
	}
	text := s.String()
	if text == "" && len(r.E.Message.Content) > 0 && r.E.Message.Content[0] == '"' {
		if err := json.Unmarshal(r.E.Message.Content, &text); err != nil {
			return "", fmt.Errorf("decode text prompt: %w", err)
		}
	}
	return text, nil
}

func cleanPeerText(text string) string {
	_, _, body, _ := transcript.PeerMessage(text)
	return body
}

func isCompactSummary(r *row) (bool, error) {
	if r.E.Type != "user" {
		return false, nil
	}
	if r.E.IsCompactSummary {
		return true, nil
	}
	if !r.E.IsMeta {
		return false, nil
	}
	text, err := plain(r.E.Message.Content)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(text) == "context compacted", nil
}

func attachments(r *row) ([]string, error) {
	if r.E.IsMeta {
		return nil, nil
	}
	var blocks []block
	if r.E.Type == "user" && (r.E.Origin.Kind == "" || r.E.Origin.Kind == "human") {
		blocks = r.Blocks
	} else if r.E.Type == "attachment" && r.E.Attachment.Type == "queued_command" && r.E.Attachment.Origin.Kind == "human" {
		parsed, err := transcript.ParseBlocks(r.E.Attachment.Prompt)
		if err != nil {
			return nil, fmt.Errorf("parse queued prompt of line %d: %w", r.Line, err)
		}
		blocks = parsed
	} else {
		return nil, nil
	}
	var out []string
	for i := range blocks {
		b := &blocks[i]
		switch b.Type {
		case "image":
			out = append(out, "image")
		case "document", "file":
			path, err := blockPath(b)
			if err != nil {
				return nil, err
			}
			if path == "" {
				path = "(path unavailable)"
			}
			out = append(out, "file: "+mask(path))
		}
	}
	return out, nil
}

func blockPath(b *block) (string, error) {
	for _, value := range []string{b.FilePath, b.Path, b.Filename, b.Name} {
		if value != "" {
			return value, nil
		}
	}
	for _, key := range []string{"file_path", "path", "filename", "name"} {
		if s, err := fieldString(b.Content, key); err != nil {
			return "", err
		} else if s != "" {
			return s, nil
		}
		if s, err := fieldString(b.Input, key); err != nil {
			return "", err
		} else if s != "" {
			return s, nil
		}
	}
	return "", nil
}

func fieldString(raw json.RawMessage, key string) (string, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return "", nil
	}
	s, err := stringField(raw, key)
	if err != nil {
		return "", err
	}
	return s, nil
}

func hasAttachment(r *row) (bool, error) {
	attachments, err := attachments(r)
	return len(attachments) > 0, err
}

type toolResultRef struct {
	row   *row
	block *block
}

func indexToolResults(rows []row) map[string]toolResultRef {
	results := make(map[string]toolResultRef)
	for i := range rows {
		for j := range rows[i].Blocks {
			b := &rows[i].Blocks[j]
			if b.Type == "tool_result" {
				if _, exists := results[b.ToolUseID]; !exists {
					results[b.ToolUseID] = toolResultRef{row: &rows[i], block: b}
				}
			}
		}
	}
	return results
}

func toolFromCall(ctx context.Context, r *row, b *block, rows []row, results map[string]toolResultRef, index, end int, words []string, matcher *wordMatcher, unbounded, callsOnly bool) (Tool, error) {
	input := string(b.Input)
	if b.Name == "Bash" {
		command, err := stringField(b.Input, "command")
		if err != nil {
			return Tool{}, fmt.Errorf("decode Bash command: %w", err)
		}
		input = command
	}
	out, length, code, iserr, err := callOutput(r, b, rows, results, index, end)
	if err != nil {
		return Tool{}, err
	}
	return makeCallTool(ctx, r, b, input, out, length, code, iserr, words, matcher, unbounded, callsOnly)
}

func callOutput(r *row, b *block, rows []row, results map[string]toolResultRef, index, end int) (string, int, *int, *bool, error) {
	out := ""
	length := 0
	var code *int
	var iserr *bool
	result, ok := results[b.ID]
	if b.ID != "" && ok && result.row.Line <= end && result.row.Line > r.Line {
		var err error
		out, err = plain(result.block.Content)
		if err != nil {
			return "", 0, nil, nil, fmt.Errorf("decode %s output: %w", b.Name, err)
		}
		length = utf8.RuneCountInString(out)
		e := result.block.IsError || result.row.E.IsError
		iserr = &e
		v, ok, err := nestedInt(result.row.E.ToolUseResult, "exit_code")
		if err != nil {
			return "", 0, nil, nil, fmt.Errorf("decode %s exit code: %w", b.Name, err)
		}
		if ok {
			code = &v
		}
	} else {
	findResult:
		for j := index + 1; j < len(rows) && rows[j].Line <= end; j++ {
			for k := range rows[j].Blocks {
				rb := &rows[j].Blocks[k]
				if rb.Type != "tool_result" || rb.ToolUseID != b.ID && b.ID != "" {
					continue
				}
				var err error
				out, err = plain(rb.Content)
				if err != nil {
					return "", 0, nil, nil, fmt.Errorf("decode %s output: %w", b.Name, err)
				}
				length = utf8.RuneCountInString(out)
				e := rb.IsError || rows[j].E.IsError
				iserr = &e
				v, ok, err := nestedInt(rows[j].E.ToolUseResult, "exit_code")
				if err != nil {
					return "", 0, nil, nil, fmt.Errorf("decode %s exit code: %w", b.Name, err)
				}
				if ok {
					code = &v
				}
				break findResult
			}
		}
	}
	return out, length, code, iserr, nil
}

func makeCallTool(ctx context.Context, r *row, b *block, input, out string, length int, code *int, iserr *bool, words []string, matcher *wordMatcher, unbounded, callsOnly bool) (Tool, error) {
	var err error
	// Mask before cropping: a crop could split a secret so the mask no longer recognises it.
	maskedInput, maskedOutput := mask(input), mask(out)
	inputLimit, outputLimit := toolInputCharLimit, toolOutputCharLimit
	if callsOnly {
		inputLimit = callsOnlyInputCharLimit
	}
	if unbounded {
		inputLimit, outputLimit = len([]rune(maskedInput)), len([]rune(maskedOutput))
	}
	outputLines := splitExcerptLines(maskedOutput)
	outputWords, err := answerLineWords(ctx, outputLines, matcher)
	if err != nil {
		return Tool{}, err
	}
	outputLengths := make([]int, len(outputLines))
	for i, line := range outputLines {
		outputLengths[i] = utf8.RuneCountInString(line)
	}
	outputRunes := utf8.RuneCountInString(maskedOutput)
	inputRunes := utf8.RuneCountInString(maskedInput)
	var inputLines []string
	var inputWords [][]string
	var inputLengths []int
	if !unbounded && inputRunes > inputLimit {
		inputLines = splitExcerptLines(maskedInput)
		inputWords, err = answerLineWords(ctx, inputLines, matcher)
		if err != nil {
			return Tool{}, err
		}
		inputLengths = make([]int, len(inputLines))
		for i, line := range inputLines {
			inputLengths[i] = utf8.RuneCountInString(line)
		}
	}
	positions := make(map[int]map[string]int)
	inputPositions := make(map[int]map[string]int)
	var inputExcerpt string
	var cropWords []string
	if !unbounded {
		cropWords = words
	}
	if inputLines != nil {
		inputExcerpt = excerptWithWordsIndexed(maskedInput, words, inputLimit, inputLines, inputWords, inputLengths, inputRunes, matcher, inputPositions)
	} else {
		inputExcerpt = excerptWithWordsCached(maskedInput, words, inputLimit, matcher, inputPositions)
	}
	return Tool{Time: r.E.Timestamp, Name: b.Name, Input: inputExcerpt, OutputLength: length, Output: excerptWithWordsIndexed(maskedOutput, words, outputLimit, outputLines, outputWords, outputLengths, outputRunes, matcher, positions), ExitCode: code, IsError: iserr, relevant: matches(input, words) || hasLineWord(outputWords), fullInput: maskedInput, fullOutput: maskedOutput, answerWords: words, cropWords: cropWords, inputLines: inputLines, inputWords: inputWords, inputLengths: inputLengths, inputRunes: inputRunes, inputRetainedRunes: min(inputLimit, inputRunes), inputExcerptMeasured: true, outputLines: outputLines, outputWords: outputWords, outputLengths: outputLengths, outputRunes: outputRunes, matcher: matcher, positions: positions, inputPositions: inputPositions}, nil
}
func plain(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("decode text: %w", err)
		}
		return s, nil
	}
	if raw[0] == '[' {
		bs, err := transcript.ParseBlocks(raw)
		if err != nil {
			return "", fmt.Errorf("decode text blocks: %w", err)
		}
		var a []string
		for i := range bs {
			b := &bs[i]
			if b.Text != "" {
				a = append(a, b.Text)
			}
		}
		return strings.Join(a, "\n"), nil
	}
	return "", fmt.Errorf("unexpected tool result content shape")
}
func stringField(raw json.RawMessage, key string) (string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("decode tool input: %w", err)
	}
	field, exists := m[key]
	if !exists {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(field, &s); err != nil {
		return "", fmt.Errorf("decode tool input field %s: %w", key, err)
	}
	return s, nil
}
func nestedInt(raw json.RawMessage, key string) (int, bool, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return 0, false, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, false, fmt.Errorf("decode result object: %w", err)
	}
	for _, k := range []string{key, "exitCode", "exit_code"} {
		if x, ok := m[k].(float64); ok {
			return int(x), true, nil
		}
	}
	return 0, false, nil
}

// boundToolsContext keeps turnTools within budget characters of JSON. The last calls
// before the answer always stay, sharing half the budget; the last notifications
// and letters share the other half. Everything else that matches then spends
// what both leave, in order of how many not-yet-visible answer words it adds.
// In calls-only mode no call with answer words is dropped while another call
// keeps more input than its minimum window.
type toolBoundState struct {
	tools        []Tool
	selected     []bool
	minimumSizes []int
	budget       int
	currentSize  int
}

func (s *toolBoundState) fitAt(i, limit, inputLimit int) (Tool, bool, error) {
	marker, err := skippedMarkerSize(len(s.tools))
	if err != nil {
		return Tool{}, false, err
	}
	available := limit - s.currentSize - 2 - marker
	if available < s.minimumSizes[i] {
		return Tool{}, false, nil
	}
	candidate := s.tools[i]
	if inputLimit == 0 {
		inputLimit = callsOnlyClassCharLimit(candidate)
	}
	return fitToolWithInputLimit(candidate, available, inputLimit)
}

func (s *toolBoundState) commit(i int, fit Tool) error {
	fit.relevant = s.tools[i].relevant
	if !fit.relevant {
		fit.evidenceScore = 0
	}
	s.tools[i], s.selected[i] = fit, true
	var err error
	s.currentSize, err = toolsJSONSize(toolsWithSkipped(s.tools, s.selected))
	return err
}

func (s *toolBoundState) keep(i, limit int) error {
	if s.selected[i] {
		return nil
	}
	fit, ok, err := s.fitAt(i, limit, 0)
	if err != nil || !ok {
		return err
	}
	return s.commit(i, fit)
}

func (s *toolBoundState) grow(i, available, inputLimit int) error {
	fit, ok, err := fitToolWithInputLimit(s.tools[i], available, inputLimit)
	if err != nil || !ok {
		return err
	}
	if larger, ok := keepLargerToolFit(s.tools[i], fit); ok {
		s.tools[i] = larger
		s.currentSize, err = toolsJSONSize(toolsWithSkipped(s.tools, s.selected))
	}
	return err
}

func (s *toolBoundState) cropToMinimum(i int) (bool, error) {
	fit, ok, err := fitToolWithInputLimit(s.tools[i], s.budget, callsOnlyMinimumCharLimit)
	if err != nil || !ok || retainedInputRunes(fit) >= retainedInputRunes(s.tools[i]) {
		return false, err
	}
	s.tools[i] = fit
	s.currentSize, err = toolsJSONSize(toolsWithSkipped(s.tools, s.selected))
	return err == nil, err
}

func (s *toolBoundState) shrinkLongest() (bool, error) {
	longest, longestRunes := -1, 0
	for i := range s.tools {
		retained := retainedInputRunes(s.tools[i])
		if s.selected[i] && retained > callsOnlyMinimumRunes(s.tools[i]) && retained > longestRunes {
			longest, longestRunes = i, retained
		}
	}
	if longest < 0 {
		return false, nil
	}
	return s.cropToMinimum(longest)
}

func (s *toolBoundState) keepMinimum(i int) (bool, error) {
	if s.selected[i] {
		return true, nil
	}
	for {
		fit, ok, err := s.fitAt(i, s.budget, callsOnlyMinimumCharLimit)
		if err != nil {
			return false, err
		}
		if ok && retainedInputRunes(fit) >= callsOnlyMinimumRunes(s.tools[i]) {
			return true, s.commit(i, fit)
		}
		shrunk, err := s.shrinkLongest()
		if err != nil {
			return false, err
		}
		if !shrunk {
			if !ok {
				return false, nil
			}
			return true, s.commit(i, fit)
		}
	}
}

func boundToolsContext(ctx context.Context, tools []Tool, answer string, budget int) ([]Tool, error) {
	if len(tools) == 0 {
		return []Tool{}, nil
	}
	words := answerWords(answer)
	bounded, fullWords, minimumSizes, err := prepareBoundTools(ctx, tools, words)
	if err != nil {
		return nil, err
	}
	selected := make([]bool, len(bounded))
	reserve := budget / 2
	// appendTurn puts notifications and letters after all calls
	calls := len(bounded)
	for calls > 0 && bounded[calls-1].notice {
		calls--
	}
	last := max(calls-lastTurnToolsKept, 0)
	if err := keepLastTools(bounded[:calls], selected, last, reserve); err != nil {
		return nil, err
	}
	// Итог суб-агента или фоновой задачи бывает единственной опорой ответа, а
	// без своей доли его вытесняют вызовы со словами ответа. Доли меньше
	// половины режут тексты: на 50 живых ходах с письмами четверть укоротила
	// 42 уведомления, у трети — 18, у половины — ни одного.
	notices := bounded[calls:]
	if err := keepLastTools(notices, selected[calls:], max(len(notices)-lastTurnNoticesKept, 0), reserve); err != nil {
		return nil, err
	}
	currentSize, err := toolsJSONSize(toolsWithSkipped(bounded, selected))
	if err != nil {
		return nil, err
	}
	state := &toolBoundState{tools: bounded, selected: selected, minimumSizes: minimumSizes, budget: budget, currentSize: currentSize}
	if err := selectBoundedMatchingTools(ctx, state, words, fullWords, budget); err != nil {
		return nil, err
	}
	state.currentSize, err = toolsJSONSize(toolsWithSkipped(bounded, selected))
	if err != nil {
		return nil, err
	}
	if err := boundPriorityPasses(ctx, state, last, budget); err != nil {
		return nil, err
	}
	for i := last - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := state.keep(i, budget); err != nil {
			return nil, err
		}
	}
	for i := range bounded {
		if err := state.keep(i, budget); err != nil {
			return nil, err
		}
	}
	return toolsWithSkipped(bounded, selected), nil
}

func prepareBoundTools(ctx context.Context, tools []Tool, words []string) ([]Tool, [][]string, []int, error) {
	bounded := make([]Tool, len(tools))
	copy(bounded, tools)
	for i := range bounded {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		t := &bounded[i]
		t.relevant = t.relevant || matches(t.Input, words) || matches(t.Output, words)
		if t.callsOnly {
			t.relevant = t.relevant || matches(t.fullInput, words) || matches(t.fullOutput, words)
		}
		if !t.callsOnly || len(t.answerWords) == 0 {
			t.answerWords = words
		}
	}
	if bounded[0].callsOnly {
		for i := range bounded {
			if !bounded[i].evidenceScored {
				if bounded[i].relevant {
					bounded[i].evidenceScore = answerWordOccurrences(bounded[i], words)
				}
				bounded[i].evidenceScored = true
			}
			if !bounded[i].relevant {
				bounded[i].evidenceScore = 0
			}
		}
	}
	fullWords := make([][]string, len(bounded))
	minimumSizes := make([]int, len(bounded))
	for i := range bounded {
		tool := &bounded[i]
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		fullWords[i] = append(fullWords[i], cachedOutputWords(tool.outputWords)...)
		fullWords[i] = append(fullWords[i], lineAnswerWordsWithMatcher(tool.fullInput, words, tool.matcher)...)
		minimum, err := toolsJSONSize([]Tool{{Name: tool.Name}})
		if err != nil {
			return nil, nil, nil, err
		}
		minimumSizes[i] = minimum
	}
	return bounded, fullWords, minimumSizes, nil
}

func selectBoundedMatchingTools(ctx context.Context, state *toolBoundState, words []string, fullWords [][]string, budget int) error {
	remaining := remainingAnswerWords(state, words, fullWords)
	attempted := make([]bool, len(state.tools))
	for !state.tools[0].callsOnly {
		matchedSize, err := toolsJSONSize(toolsWithSkipped(state.tools, state.selected))
		if err != nil {
			return err
		}
		marker, err := skippedMarkerSize(len(state.tools))
		if err != nil {
			return err
		}
		available := budget - matchedSize - 2 - marker
		best, score, fit, err := findBestBoundedTool(ctx, state, words, fullWords, remaining, attempted, available)
		if err != nil {
			return err
		}
		if best < 0 || score == 0 {
			break
		}
		state.tools[best], state.selected[best] = fit, true
		for _, word := range wordsVisibleInTool(fit, words) {
			delete(remaining, word)
		}
	}
	return nil
}

func remainingAnswerWords(state *toolBoundState, words []string, fullWords [][]string) map[string]bool {
	remaining := make(map[string]bool)
	for _, visible := range fullWords {
		for _, word := range visible {
			remaining[word] = true
		}
	}
	for i := range state.tools {
		if state.selected[i] {
			for _, word := range wordsVisibleInTool(state.tools[i], words) {
				delete(remaining, word)
			}
		}
	}
	return remaining
}

func findBestBoundedTool(ctx context.Context, state *toolBoundState, words []string, fullWords [][]string, remaining map[string]bool, attempted []bool, available int) (int, int, Tool, error) {
	best, bestScore, bestSize, bestFit := -1, 0, 0, Tool{}
	unseen := unseenWords(words, remaining)
	for i := range state.tools {
		if err := ctx.Err(); err != nil {
			return -1, 0, Tool{}, err
		}
		if state.selected[i] || attempted[i] || !state.tools[i].relevant {
			continue
		}
		fit, score, size, eligible, err := scoreBoundedCandidate(state, words, fullWords, remaining, unseen, i, available)
		if err != nil {
			return -1, 0, Tool{}, err
		}
		if !eligible {
			attempted[i] = true
			continue
		}
		if score*bestSize > bestScore*size || score*bestSize == bestScore*size && score > bestScore {
			best, bestScore, bestSize, bestFit = i, score, size, fit
		}
	}
	return best, bestScore, bestFit, nil
}

func scoreBoundedCandidate(state *toolBoundState, words []string, fullWords [][]string, remaining map[string]bool, unseen []string, i, available int) (Tool, int, int, bool, error) {
	canAdd := false
	for _, word := range fullWords[i] {
		if remaining[word] {
			canAdd = true
			break
		}
	}
	if !canAdd || available < state.minimumSizes[i] {
		return Tool{}, 0, 0, false, nil
	}
	candidate := state.tools[i]
	candidate.answerWords = unseen
	fit, ok, err := fitTool(candidate, available)
	if err != nil || !ok {
		return Tool{}, 0, 0, false, err
	}
	score := 0
	for _, word := range wordsVisibleInTool(fit, words) {
		if remaining[word] {
			score++
		}
	}
	size, err := toolsJSONSize([]Tool{fit})
	return fit, score, size, err == nil, err
}

func boundPriorityPasses(ctx context.Context, state *toolBoundState, last, budget int) error {
	if !state.tools[0].callsOnly {
		return keepRelevantTools(state, budget)
	}
	order := callsOnlyPriorityOrder(state.tools)
	minimumOnly, err := keepCallsOnlyMinimums(ctx, state, order, last)
	if err != nil {
		return err
	}
	if !minimumOnly {
		if err := growCallsOnlyRelevant(ctx, state, order, budget); err != nil {
			return err
		}
		if err := keepCallsOnlyOther(state, order, budget); err != nil {
			return err
		}
	}
	return keepShortIrrelevantCalls(ctx, state, budget)
}

func keepCallsOnlyMinimums(ctx context.Context, state *toolBoundState, order []int, last int) (bool, error) {
	for i := last; i < len(state.tools); i++ {
		if state.tools[i].relevant {
			if _, err := state.cropToMinimum(i); err != nil {
				return false, err
			}
		}
	}
	minimumOnly := false
	for _, i := range order {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !state.tools[i].relevant {
			continue
		}
		kept, err := state.keepMinimum(i)
		if err != nil {
			return false, err
		}
		minimumOnly = minimumOnly || !kept
	}
	return minimumOnly, nil
}

func growCallsOnlyRelevant(ctx context.Context, state *toolBoundState, order []int, budget int) error {
	for _, i := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		tool := state.tools[i]
		if !tool.relevant || !state.selected[i] || retainedInputRunes(tool) >= callsOnlyLimitRunes(tool) {
			continue
		}
		callSize, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return err
		}
		if err := state.grow(i, budget-state.currentSize+callSize, callsOnlyInputCharLimit); err != nil {
			return err
		}
	}
	return nil
}

func keepCallsOnlyOther(state *toolBoundState, order []int, budget int) error {
	for _, i := range order {
		if !state.tools[i].relevant {
			if err := state.keep(i, budget); err != nil {
				return err
			}
		}
	}
	return shareCallsOnlyBudget(state, order, budget)
}

func shareCallsOnlyBudget(state *toolBoundState, order []int, budget int) error {
	cropped := 0
	for _, i := range order {
		if state.selected[i] && retainedInputRunes(state.tools[i]) < callsOnlyLimitRunes(state.tools[i]) {
			cropped++
		}
	}
	for _, i := range order {
		if !state.selected[i] || retainedInputRunes(state.tools[i]) >= callsOnlyLimitRunes(state.tools[i]) {
			continue
		}
		cropped--
		callSize, err := toolsJSONSize([]Tool{state.tools[i]})
		if err != nil {
			return err
		}
		share := (budget - state.currentSize + callSize) / (cropped + 1)
		if share <= callSize {
			continue
		}
		if err := state.grow(i, share, callsOnlyInputCharLimit); err != nil {
			return err
		}
	}
	return nil
}

func keepShortIrrelevantCalls(ctx context.Context, state *toolBoundState, budget int) error {
	if !state.tools[0].callsOnly {
		return nil
	}
	for _, i := range callsOnlyPriorityOrder(state.tools) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !state.tools[i].relevant && utf8.RuneCountInString(state.tools[i].fullInput) <= toolInputCharLimit {
			if err := state.keep(i, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

func keepRelevantTools(state *toolBoundState, budget int) error {
	for i := range state.tools {
		if state.tools[i].relevant {
			if err := state.keep(i, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

// callsOnlyPriorityOrder puts calls tied to the answer before length classes,
// then prefers more answer-word matches and later calls within each class.
func callsOnlyPriorityOrder(tools []Tool) []int {
	type priority struct {
		index     int
		inputSize int
		score     int
		relevant  bool
	}
	items := make([]priority, len(tools))
	for i := range tools {
		items[i] = priority{
			index:     i,
			inputSize: utf8.RuneCountInString(tools[i].fullInput),
			score:     tools[i].evidenceScore,
			relevant:  tools[i].relevant,
		}
	}
	sort.SliceStable(items, func(a, b int) bool {
		i, j := items[a], items[b]
		if i.relevant != j.relevant {
			return i.relevant
		}
		iGroup, jGroup := callsOnlyPriorityGroup(i.inputSize), callsOnlyPriorityGroup(j.inputSize)
		if iGroup != jGroup {
			return iGroup < jGroup
		}
		if i.score != j.score {
			return i.score > j.score
		}
		return i.index > j.index
	})
	order := make([]int, len(items))
	for i := range items {
		order[i] = items[i].index
	}
	return order
}

func callsOnlyPriorityGroup(inputLength int) int {
	if inputLength <= toolInputCharLimit {
		return 0
	}
	if inputLength <= callsOnlyInputCharLimit {
		return 1
	}
	return 2
}

// callsOnlyClassCharLimit is the input limit a call gets when it is first
// selected: relevant and short calls up to the full limit, longer calls
// without answer words less the longer they are.
func callsOnlyClassCharLimit(tool Tool) int {
	if !tool.callsOnly {
		return toolInputCharLimit
	}
	length := utf8.RuneCountInString(tool.fullInput)
	switch {
	case tool.relevant || length <= toolInputCharLimit:
		return callsOnlyInputCharLimit
	case length > callsOnlyInputCharLimit:
		return callsOnlyBaselineCharLimit
	default:
		return callsOnlyMediumCharLimit
	}
}

// callsOnlyMinimumRunes is how much input the minimum window of a call keeps.
// callsOnlyMinimumCharLimit is the least limit that holds the window of an
// answer word, 20 runes on each side, between two crop markers of an input
// under a million runes; see excerptAroundWords.
func callsOnlyMinimumRunes(tool Tool) int {
	return min(utf8.RuneCountInString(tool.fullInput), callsOnlyMinimumCharLimit)
}

// callsOnlyLimitRunes is how much input a call keeps at its full limit.
func callsOnlyLimitRunes(tool Tool) int {
	return min(utf8.RuneCountInString(tool.fullInput), callsOnlyInputCharLimit)
}

func keepLargerToolFit(current, fit Tool) (Tool, bool) {
	if retainedInputRunes(fit) > retainedInputRunes(current) {
		return fit, true
	}
	return current, false
}

// retainedInputRunes is how many runes of fullInput the excerpt keeps. The
// count is recorded where the excerpt is cut, never parsed from its text: the
// input itself may contain a literal crop marker. A Tool built without a cut
// keeps its Input whole.
func retainedInputRunes(tool Tool) int {
	if tool.inputExcerptMeasured {
		return tool.inputRetainedRunes
	}
	return utf8.RuneCountInString(tool.Input)
}

func answerWordOccurrences(tool Tool, words []string) int {
	wanted := make(map[string]struct{}, len(words))
	for _, word := range words {
		wanted[strings.ToLower(word)] = struct{}{}
	}
	count := 0
	visit := func(text string) {
		visitWordTokens(text, func(token string) {
			if _, ok := wanted[strings.ToLower(token)]; ok {
				count++
			}
		})
	}
	visit(tool.fullInput)
	visit(tool.fullOutput)
	return count
}

func wordsVisibleInTool(tool Tool, words []string) []string {
	text := strings.ToLower(tool.Input) + "\n" + strings.ToLower(tool.Output)
	seen := make(map[string]struct{})
	visitWordTokens(text, func(token string) {
		if i := sort.SearchStrings(words, token); i < len(words) && words[i] == token {
			seen[token] = struct{}{}
		}
	})
	matcher := tool.matcher
	if matcher == nil || !slices.Equal(matcher.words, words) {
		matcher = newWordMatcher(words)
	}
	state := int32(0)
	for i := 0; i < len(text); i++ {
		state = matcher.step(state, text[i])
		for _, word := range matcher.nodes[state].outputs {
			seen[word] = struct{}{}
		}
	}
	visible := slices.Sorted(maps.Keys(seen))
	if visible == nil {
		return []string{}
	}
	return visible
}

func unseenWords(words []string, remaining map[string]bool) []string {
	var unseen []string
	for _, word := range words {
		if remaining[word] {
			unseen = append(unseen, word)
		}
	}
	return unseen
}

// keepLastTools selects tools[from:] and crops them to share reserve: the
// smallest take what they need first, the larger split what is left.
func keepLastTools(tools []Tool, selected []bool, from, reserve int) error {
	order := make([]int, 0, len(tools)-from)
	sizes := make(map[int]int, len(tools)-from)
	for i := from; i < len(tools); i++ {
		size, err := toolsJSONSize([]Tool{tools[i]})
		if err != nil {
			return err
		}
		order = append(order, i)
		sizes[i] = size
	}
	sort.SliceStable(order, func(a, b int) bool { return sizes[order[a]] < sizes[order[b]] })
	remaining := reserve - len("[]")
	if from > 0 {
		marker, err := skippedMarkerSize(from)
		if err != nil {
			return err
		}
		remaining -= marker + 1
	}
	for n, i := range order {
		share := remaining/(len(order)-n) - 1
		fit, ok, err := fitTool(tools[i], share)
		if err != nil {
			return err
		}
		if !ok {
			fit = tools[i]
			fit.Input, fit.Output = "", ""
			fit.inputRetainedRunes, fit.inputExcerptMeasured = 0, true
		}
		tools[i], selected[i] = fit, true
		size, err := toolsJSONSize([]Tool{fit})
		if err != nil {
			return err
		}
		remaining -= size + 1
	}
	return nil
}

func skippedMarkerSize(skipped int) (int, error) {
	size, err := toolsJSONSize([]Tool{{Name: skippedToolName, Skipped: skipped}})
	return size - len("[]"), err
}

// fitTool crops the call's input and output from their full texts, cutting the
// longer allowance by the overflow until the call fits budget characters of JSON.
func fitTool(tool Tool, budget int) (Tool, bool, error) {
	return fitToolWithInputLimit(tool, budget, 0)
}

func fitToolWithInputLimit(tool Tool, budget, callsOnlyInputLimit int) (Tool, bool, error) {
	if !tool.callsOnly && len(tool.cropWords) > 0 && sameWords(tool.answerWords, tool.cropWords) {
		size, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return Tool{}, false, err
		}
		if size <= budget {
			return tool, true, nil
		}
	}
	tool.cropWords = nil
	inputLimit, outputLimit := toolInputCharLimit, toolOutputCharLimit
	if tool.callsOnly {
		inputLimit = callsOnlyInputCharLimit
		if callsOnlyInputLimit > 0 {
			inputLimit = min(inputLimit, callsOnlyInputLimit)
		}
	}
	for {
		tool.Input = toolInputExcerpt(tool, inputLimit)
		tool.inputRetainedRunes = min(inputLimit, utf8.RuneCountInString(tool.fullInput))
		tool.inputExcerptMeasured = true
		tool.Output = toolOutputExcerpt(tool, outputLimit)
		size, err := toolsJSONSize([]Tool{tool})
		if err != nil {
			return Tool{}, false, err
		}
		if size <= budget {
			return tool, true, nil
		}
		over := size - budget
		switch {
		case outputLimit > 0 && outputLimit >= inputLimit:
			outputLimit = max(outputLimit-over, 0)
		case inputLimit > 0:
			inputLimit = max(inputLimit-over, 0)
		default:
			return Tool{}, false, nil
		}
	}
}

func sameWords(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func toolsWithSkipped(tools []Tool, selected []bool) []Tool {
	out := make([]Tool, 0, len(tools))
	for i := 0; i < len(tools); {
		if selected[i] {
			out = append(out, tools[i])
			i++
			continue
		}
		start := i
		for i < len(tools) && !selected[i] {
			i++
		}
		out = append(out, Tool{Name: skippedToolName, Skipped: i - start})
	}
	return out
}

func toolsJSONSize(tools []Tool) (int, error) {
	encoded, err := json.Marshal(tools)
	if err != nil {
		return 0, fmt.Errorf("encode turn tools: %w", err)
	}
	return utf8.RuneCount(encoded), nil
}

func boundContext(c *Context, budget int) error {
	encoded, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode context size: %w", err)
	}
	for utf8.RuneCount(encoded) > budget {
		excess := utf8.RuneCount(encoded) - budget
		shorten := func(s string) string {
			r := []rune(s)
			keep := max(len(r)-excess, 0)
			if keep == len(r) && keep > 0 {
				keep--
			}
			return string(r[:keep])
		}
		if c.PreviousAnswer != "" {
			c.PreviousAnswer = shorten(c.PreviousAnswer)
		} else if n := len(c.MatchingTools); n > 0 && c.MatchingTools[n-1].Output != "" {
			c.MatchingTools[n-1].Output = shorten(c.MatchingTools[n-1].Output)
		} else if n := len(c.MatchingTools); n > 0 && c.MatchingTools[n-1].Input != "" {
			c.MatchingTools[n-1].Input = shorten(c.MatchingTools[n-1].Input)
		} else if n := len(c.RecentTools); n > 0 && c.RecentTools[n-1].Input != "" {
			c.RecentTools[n-1].Input = shorten(c.RecentTools[n-1].Input)
		} else if n := len(c.MatchingTools); n > 0 {
			c.MatchingTools = c.MatchingTools[:n-1]
		} else if n := len(c.RecentTools); n > 0 {
			c.RecentTools = c.RecentTools[:n-1]
		} else {
			break
		}
		encoded, err = json.Marshal(c)
		if err != nil {
			return fmt.Errorf("encode context size: %w", err)
		}
	}
	return nil
}
func excerpt(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	a := (n) / 2
	z := n - a
	return string(rs[:a]) + fmt.Sprintf("\n[обрезано: %d знаков из %d]\n", len(rs)-n, len(rs)) + string(rs[len(rs)-z:])
}

// excerptWithWords prioritizes complete lines containing answer words, with one
// neighboring line on either side, then fills the remaining space with edges.
// Omitted runs are explicit so the judge can tell a crop from absent evidence.
func excerptWithWords(s string, words []string, limit int) string {
	return excerptWithWordsCached(s, words, limit, nil, nil)
}

func excerptWithWordsCached(s string, words []string, limit int, matcher *wordMatcher, positions map[int]map[string]int) string {
	return excerptWithWordsIndexed(s, words, limit, nil, nil, nil, -1, matcher, positions)
}

func excerptWithWordsIndexed(s string, words []string, limit int, cachedLines []string, indexed [][]string, cachedLengths []int, totalRunes int, matcher *wordMatcher, positions map[int]map[string]int) string {
	lines := cachedLines
	if lines != nil {
		lines = append([]string(nil), lines...)
	} else {
		lines = splitExcerptLines(s)
	}
	if len(lines) <= 1 || limit <= 0 {
		return excerptShortInput(s, lines, words, limit, totalRunes, matcher, positions)
	}
	if totalRunes < 0 {
		totalRunes = utf8.RuneCountInString(s)
	}
	if totalRunes <= limit {
		return s
	}
	if matcher == nil {
		matcher = newWordMatcher(words)
	}
	lineWords := prepareExcerptLines(lines, indexed, words, limit, matcher, positions)
	lineLengths := excerptLineLengths(lines, cachedLines, cachedLengths)
	owner, evidenceLimit := ownerLine(lines, lineWords), limit
	if owner >= 0 {
		evidenceLimit -= lineLengths[owner] + excerptMarkerLength(len(lines)) + 2
	}
	selected := selectExcerptEvidence(lines, lineWords, lineLengths, max(evidenceLimit, 0))
	if owner >= 0 {
		selected[owner] = true
	}
	state := excerptRenderer{lines: lines, lengths: lineLengths, selected: selected}
	// Boundary context is lower priority than matching evidence.
	for _, i := range []int{0, len(lines) - 1} {
		if !selected[i] {
			selected[i] = true
			if state.length() > limit {
				selected[i] = false
			}
		}
	}
	result := state.render()
	if utf8.RuneCountInString(result) <= limit {
		return result
	}
	// A single exceptionally long evidence line can exceed the budget.
	return excerpt(result, limit)
}

func excerptShortInput(s string, lines, words []string, limit, totalRunes int, matcher *wordMatcher, positions map[int]map[string]int) string {
	if totalRunes < 0 {
		totalRunes = utf8.RuneCountInString(s)
	}
	if len(lines) == 1 && limit > 0 && totalRunes > limit {
		if matcher == nil {
			matcher = newWordMatcher(words)
		}
		linePositions := positions[0]
		if linePositions == nil {
			linePositions = matcher.wordPositions(s)
			if positions != nil {
				positions[0] = linePositions
			}
		}
		if len(linePositions) > 0 {
			return excerptAroundWords(s, words, limit, matcher, positions, 0)
		}
	}
	return excerpt(s, limit)
}

func prepareExcerptLines(lines []string, indexed [][]string, words []string, limit int, matcher *wordMatcher, positions map[int]map[string]int) [][]string {
	lineWords := make([][]string, len(lines))
	for i, line := range lines {
		if i < len(indexed) {
			lineWords[i] = intersectWords(indexed[i], words)
		} else {
			lineWords[i] = lineAnswerWordsWithMatcher(line, words, matcher)
		}
		if utf8.RuneCountInString(line) <= limit || len(lineWords[i]) == 0 {
			continue
		}
		lines[i] = excerptAroundWords(line, words, max(limit-80, 1), matcher, positions, i)
		lineWords[i] = lineAnswerWordsWithMatcher(lines[i], words, matcher)
	}
	return lineWords
}

type excerptRenderer struct {
	lines    []string
	lengths  []int
	selected []bool
}

func (r excerptRenderer) render() string {
	var out []string
	for i := 0; i < len(r.lines); {
		if r.selected[i] {
			out = append(out, r.lines[i])
			i++
			continue
		}
		start := i
		for i < len(r.lines) && !r.selected[i] {
			i++
		}
		out = append(out, fmt.Sprintf("[… %d строк …]", i-start))
	}
	return strings.Join(out, "\n")
}

func (r excerptRenderer) length() int {
	length := 0
	for i := 0; i < len(r.lines); {
		if r.selected[i] {
			length += r.lengths[i]
			i++
			if i < len(r.lines) {
				length++
			}
			continue
		}
		start := i
		for i < len(r.lines) && !r.selected[i] {
			i++
		}
		count := i - start
		digits := 1
		for n := count; n >= 10; n /= 10 {
			digits++
		}
		length += utf8.RuneCountInString("[…  строк …]") + digits
		if i < len(r.lines) {
			length++
		}
	}
	return length
}

func excerptLineLengths(lines, cachedLines []string, cachedLengths []int) []int {
	lengths := append([]int(nil), cachedLengths...)
	if len(lengths) != len(lines) {
		lengths = make([]int, len(lines))
	}
	for i, line := range lines {
		if len(cachedLengths) != len(lines) || i >= len(cachedLines) || line != cachedLines[i] {
			lengths[i] = utf8.RuneCountInString(line)
		}
	}
	return lengths
}

var ownerRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(?:Заказчик|Автор|Reporter): \S`) })

// ownerLine — строка шапки тикета с именем, которое есть в ответе; -1 — её
// нет. Кроме неё, кто поставил задачу, в выводе не видно нигде, а по весу слов
// короткая строка с одним именем проигрывает описанию и выпадает из выдержки
func ownerLine(lines []string, lineWords [][]string) int {
	for i, line := range lines {
		if len(lineWords[i]) > 0 && ownerRE().MatchString(line) {
			return i
		}
	}
	return -1
}

func selectExcerptEvidence(lines []string, lineWords [][]string, lengths []int, limit int) []bool {
	selected := make([]bool, len(lines))
	for i, words := range lineWords {
		if len(words) == 0 {
			continue
		}
		for j := max(0, i-1); j <= min(len(lines)-1, i+1); j++ {
			selected[j] = true
		}
	}
	renderer := excerptRenderer{lines: lines, lengths: lengths, selected: selected}
	if renderer.length() <= limit {
		return selected
	}
	clear(selected)
	remaining := excerptRemainingWords(lineWords)
	windows := excerptWindows(lines, lineWords, lengths, remaining)
	fitExcerptWindows(windows, lines, lineWords, lengths, remaining, selected, limit)
	return selected
}

func excerptRemainingWords(lineWords [][]string) map[string]bool {
	remaining := make(map[string]bool)
	for _, words := range lineWords {
		for _, word := range words {
			remaining[word] = true
		}
	}
	return remaining
}

type excerptWindow struct {
	index, score, cost, heapIndex int
	words                         []string
	changed                       bool
}

type excerptWindowHeap []*excerptWindow

func (h excerptWindowHeap) Len() int { return len(h) }
func (h excerptWindowHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	ac, bc := max(a.cost, 1), max(b.cost, 1)
	if a.score*bc != b.score*ac {
		return a.score*bc > b.score*ac
	}
	if a.score != b.score {
		return a.score > b.score
	}
	return a.index < b.index
}
func (h excerptWindowHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIndex = i
	h[j].heapIndex = j
}
func (h excerptWindowHeap) down(i int) {
	for {
		child := 2*i + 1
		if child >= len(h) {
			return
		}
		if child+1 < len(h) && h.Less(child+1, child) {
			child++
		}
		if !h.Less(child, i) {
			return
		}
		h.Swap(i, child)
		i = child
	}
}
func (h excerptWindowHeap) fix(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !h.Less(i, parent) {
			break
		}
		h.Swap(i, parent)
		i = parent
	}
	h.down(i)
}
func (h *excerptWindowHeap) pop() *excerptWindow {
	last := len(*h) - 1
	(*h).Swap(0, last)
	w := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	w.heapIndex = -1
	if len(*h) > 0 {
		(*h).down(0)
	}
	return w
}

func excerptWindows(lines []string, lineWords [][]string, lengths []int, remaining map[string]bool) excerptWindowHeap {
	windows := make(excerptWindowHeap, 0, len(lines))
	for i := range lines {
		if len(lineWords[i]) == 0 {
			continue
		}
		words := neighboringAnswerWords(lineWords, i)
		cost := 0
		for j := max(0, i-1); j <= min(len(lines)-1, i+1); j++ {
			cost += lengths[j] + 1
		}
		windows = append(windows, &excerptWindow{index: i, score: countVisibleWords(words, remaining), cost: cost, heapIndex: len(windows), words: words})
	}
	for i := len(windows)/2 - 1; i >= 0; i-- {
		windows.down(i)
	}
	return windows
}

// excerptSelection tracks the exact rendered length. The Fenwick tree finds
// the omitted run split by a selected line in logarithmic time.
type excerptSelection struct {
	selected                           []bool
	lengths, tree                      []int
	count, runes, omitted, markerRunes int
}

func excerptMarkerLength(n int) int {
	digits := 1
	for n >= 10 {
		n /= 10
		digits++
	}
	// The fixed part of "[… N строк …]" is 12 runes.
	return 12 + digits
}
func (s *excerptSelection) sum(end int) int {
	n := 0
	for end > 0 {
		n += s.tree[end]
		end -= end & -end
	}
	return n
}

// kth returns the zero-based index of the kth selected line (k starts at 1).
func (s *excerptSelection) kth(k int) int {
	index, step := 0, 1
	for step < len(s.tree) {
		step <<= 1
	}
	for step >>= 1; step > 0; step >>= 1 {
		next := index + step
		if next < len(s.tree) && s.tree[next] < k {
			index = next
			k -= s.tree[next]
		}
	}
	return index
}
func (s *excerptSelection) set(i int, value bool) {
	// Compute the omitted run as if i were still omitted.
	leftCount := s.sum(i)
	left, right := -1, len(s.selected)
	if leftCount > 0 {
		left = s.kth(leftCount)
	}
	through := s.sum(i + 1)
	if through < s.count {
		right = s.kth(through + 1)
	}
	oldLength := right - left - 1
	delta := -1
	if !value {
		delta = 1
	}
	s.markerRunes += delta * excerptMarkerLength(oldLength)
	s.omitted += delta
	if n := i - left - 1; n > 0 {
		s.markerRunes -= delta * excerptMarkerLength(n)
		s.omitted -= delta
	}
	if n := right - i - 1; n > 0 {
		s.markerRunes -= delta * excerptMarkerLength(n)
		s.omitted -= delta
	}
	change := 1
	if !value {
		change = -1
	}
	s.count += change
	s.runes += change * s.lengths[i]
	s.selected[i] = value
	for j := i + 1; j < len(s.tree); j += j & -j {
		s.tree[j] += change
	}
}
func (s *excerptSelection) fits(limit int) bool {
	return s.runes+s.markerRunes+max(s.count+s.omitted-1, 0) <= limit
}
func (s *excerptSelection) add(from, to int) []int {
	var added []int
	for i := from; i <= to; i++ {
		if !s.selected[i] {
			s.set(i, true)
			added = append(added, i)
		}
	}
	return added
}
func (s *excerptSelection) undo(added []int) {
	for i := len(added) - 1; i >= 0; i-- {
		s.set(added[i], false)
	}
}

// A selected line can remove at most one omission marker and one newline.
// Reject an impossible window before updating the tree for each trial line.
func (s *excerptSelection) tryAdd(from, to, limit int) ([]int, bool) {
	lower := s.runes + s.markerRunes + max(s.count+s.omitted-1, 0)
	marker := excerptMarkerLength(len(s.selected)) + 1
	for i := from; i <= to; i++ {
		if !s.selected[i] {
			lower += s.lengths[i] - marker
		}
	}
	if lower > limit {
		return nil, false
	}
	added := s.add(from, to)
	if s.fits(limit) {
		return added, true
	}
	s.undo(added)
	return nil, false
}

func fitExcerptWindows(windows excerptWindowHeap, lines []string, lineWords [][]string, lengths []int, remaining map[string]bool, selected []bool, limit int) {
	state := excerptSelection{selected: selected, lengths: lengths, tree: make([]int, len(lines)+1), omitted: 1, markerRunes: excerptMarkerLength(len(lines))}
	byIndex := make([]*excerptWindow, len(lines))
	for _, w := range windows {
		byIndex[w.index] = w
	}
	for len(windows) > 0 {
		// Scores can only decrease, so their cached values are upper bounds. Costs
		// are kept current even for stale scores; recheck the top before using it.
		w := windows[0]
		score := countVisibleWords(w.words, remaining)
		if score != w.score {
			w.score = score
			windows.fix(0)
			continue
		}
		if score == 0 {
			break
		}
		w = windows.pop()
		from, to := max(0, w.index-1), min(len(lines)-1, w.index+1)
		added, fits := state.tryAdd(from, to, limit)
		if !fits && !selected[w.index] {
			added, fits = state.tryAdd(w.index, w.index, limit)
			if !fits {
				continue
			}
		}
		var changed []*excerptWindow
		for _, i := range added {
			for _, word := range lineWords[i] {
				delete(remaining, word)
			}
			for j := max(0, i-1); j <= min(len(lines)-1, i+1); j++ {
				other := byIndex[j]
				if other != nil && other.heapIndex >= 0 && !other.changed {
					other.changed = true
					changed = append(changed, other)
				}
			}
		}
		// Selecting a line can make a neighboring window cheaper, so update its
		// cost immediately; a lazy score alone would not account for this increase.
		for _, other := range changed {
			other.changed = false
			other.cost = 0
			for i := max(0, other.index-1); i <= min(len(lines)-1, other.index+1); i++ {
				if !selected[i] {
					other.cost += lengths[i] + 1
				}
			}
			windows.fix(other.heapIndex)
		}
	}
}

func countVisibleWords(words []string, remaining map[string]bool) int {
	count := 0
	for _, word := range words {
		if remaining[word] {
			count++
		}
	}
	return count
}

type wordSpan struct {
	start, end int
	words      []string
}

type wordExcerptRenderer struct {
	runes []rune
	spans []wordSpan
	limit int
}

func excerptAroundWords(s string, words []string, limit int, matcher *wordMatcher, positionsCache map[int]map[string]int, lineIndex int) string {
	if matcher == nil {
		matcher = newWordMatcher(words)
	}
	runes := []rune(s)
	positions := positionsCache[lineIndex]
	if positions == nil {
		positions = matcher.wordPositions(s)
		if positionsCache != nil {
			positionsCache[lineIndex] = positions
		}
	}
	spans := answerWordSpans(words, positions, len(runes))
	if len(spans) == 0 {
		return excerpt(s, limit)
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	renderer := wordExcerptRenderer{runes: runes, spans: spans, limit: limit}
	selected, _ := chooseWordSpans(renderer, positions)
	edgeStart, edgeEnd := fillWordExcerptEdges(renderer, selected)
	current := renderer.render(selected, edgeStart, edgeEnd)
	if !hasSelectedSpan(selected) {
		return excerpt(s, limit)
	}
	if utf8.RuneCountInString(current) > limit {
		return excerpt(current, limit)
	}
	return current
}

func answerWordSpans(words []string, positions map[string]int, runeCount int) []wordSpan {
	var spans []wordSpan
	for _, word := range matchedWordsFromPositions(words, positions) {
		position := positions[word]
		spans = append(spans, wordSpan{
			start: max(0, position-20),
			end:   min(runeCount, position+utf8.RuneCountInString(word)+20),
			words: []string{word},
		})
	}
	return spans
}

func matchedWordsFromPositions(words []string, positions map[string]int) []string {
	matched := make([]string, 0, len(positions))
	for word := range positions {
		if i := sort.SearchStrings(words, word); i < len(words) && words[i] == word {
			matched = append(matched, word)
		}
	}
	sort.Strings(matched)
	return matched
}

func matchedWordsInLine(line string, words []string, matcher *wordMatcher) []string {
	positions := matcher.wordPositions(line)
	if len(positions) == 0 {
		return nil
	}
	return matchedWordsFromPositions(words, positions)
}

func (r wordExcerptRenderer) renderPicked(picked []int, left, right int) string {
	var out strings.Builder
	cursor := 0
	writeGap := func(end int) {
		if end <= cursor {
			return
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(fmt.Sprintf("[обрезано: %d знаков из %d]", len(r.runes)-r.limit, len(r.runes)))
		out.WriteByte('\n')
		cursor = end
	}
	if left > 0 {
		out.WriteString(string(r.runes[:left]))
		cursor = left
	}
	for _, i := range picked {
		item := r.spans[i]
		start, end := max(item.start, left), min(item.end, right)
		if end <= start || end <= cursor {
			continue
		}
		if start > cursor {
			writeGap(start)
		}
		if cursor > 0 && out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(string(r.runes[max(start, cursor):end]))
		cursor = end
	}
	if cursor < right {
		writeGap(right)
	}
	if right < len(r.runes) {
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(string(r.runes[right:]))
	}
	return out.String()
}

// renderPickedRuneCount returns the exact rune count of renderPicked without
// materializing every candidate string considered by bestWordSpan.
func (r wordExcerptRenderer) renderPickedRuneCount(picked []int, left, right, markerRunes int) int {
	count, cursor := 0, 0
	hasOutput, endsWithNewline := false, false
	writeGap := func(end int) {
		if end <= cursor {
			return
		}
		if hasOutput {
			count++
		}
		count += markerRunes + 1
		hasOutput, endsWithNewline = true, true
		cursor = end
	}
	if left > 0 {
		count = left
		hasOutput = true
		endsWithNewline = r.runes[left-1] == '\n'
		cursor = left
	}
	for _, i := range picked {
		item := r.spans[i]
		start, end := max(item.start, left), min(item.end, right)
		if end <= start || end <= cursor {
			continue
		}
		if start > cursor {
			writeGap(start)
		}
		if cursor > 0 && hasOutput && !endsWithNewline {
			count++
		}
		start = max(start, cursor)
		if end > start {
			count += end - start
			hasOutput = true
			endsWithNewline = r.runes[end-1] == '\n'
		}
		cursor = end
	}
	if cursor < right {
		writeGap(right)
	}
	if right < len(r.runes) {
		if hasOutput {
			count++
		}
		count += len(r.runes) - right
	}
	return count
}

func (r wordExcerptRenderer) render(selected []bool, left, right int) string {
	picked := make([]int, 0)
	for i, keep := range selected {
		if keep {
			picked = append(picked, i)
		}
	}
	return r.renderPicked(picked, left, right)
}

func chooseWordSpans(renderer wordExcerptRenderer, positions map[string]int) ([]bool, []int) {
	selected := make([]bool, len(renderer.spans))
	remaining, positionWords := wordPositionSet(renderer.spans, positions)
	current := ""
	picked := make([]int, 0)
	for {
		best, bestText := bestWordSpan(renderer, selected, picked, current, remaining, positionWords, positions)
		if best < 0 {
			return selected, picked
		}
		selected[best] = true
		picked = append(picked, best)
		sort.Ints(picked)
		current = bestText
		clearCoveredWords(renderer.spans[best], positionWords, positions, remaining)
	}
}

func wordPositionSet(spans []wordSpan, positions map[string]int) (map[string]bool, []string) {
	remaining := make(map[string]bool, len(spans))
	positionWords := make([]string, 0, len(positions))
	for _, span := range spans {
		word := span.words[0]
		remaining[word] = true
		positionWords = append(positionWords, word)
	}
	sort.Slice(positionWords, func(i, j int) bool { return positions[positionWords[i]] < positions[positionWords[j]] })
	return remaining, positionWords
}

func bestWordSpan(renderer wordExcerptRenderer, selected []bool, picked []int, current string, remaining map[string]bool, positionWords []string, positions map[string]int) (int, string) {
	best, bestScore, bestText, bestCost := -1, 0, "", 0
	currentLen := utf8.RuneCountInString(current)
	markerRunes := utf8.RuneCountInString(fmt.Sprintf("[обрезано: %d знаков из %d]", len(renderer.runes)-renderer.limit, len(renderer.runes)))
	for i, item := range renderer.spans {
		if selected[i] || !remaining[item.words[0]] {
			continue
		}
		trialPicked := append(append([]int(nil), picked...), i)
		sort.Ints(trialPicked)
		trialRunes := renderer.renderPickedRuneCount(trialPicked, 0, len(renderer.runes), markerRunes)
		cost := max(trialRunes-currentLen, 1)
		if trialRunes > renderer.limit {
			continue
		}
		score := visibleSpanWords(item, positionWords, positions, remaining)
		if betterWordSpan(i, score, cost, best, bestScore, bestCost) {
			best, bestScore, bestCost = i, score, cost
		}
	}
	if best >= 0 {
		trialPicked := append(append([]int(nil), picked...), best)
		sort.Ints(trialPicked)
		bestText = renderer.renderPicked(trialPicked, 0, len(renderer.runes))
	}
	return best, bestText
}

func visibleSpanWords(item wordSpan, positionWords []string, positions map[string]int, remaining map[string]bool) int {
	first := sort.Search(len(positionWords), func(j int) bool { return positions[positionWords[j]] >= item.start })
	score := 0
	for j := first; j < len(positionWords) && positions[positionWords[j]] < item.end; j++ {
		if remaining[positionWords[j]] {
			score++
		}
	}
	return score
}

func betterWordSpan(index, score, cost, best, bestScore, bestCost int) bool {
	return score*bestCost > bestScore*cost || score*bestCost == bestScore*cost && score > 0 && (best < 0 || index < best)
}

func clearCoveredWords(item wordSpan, positionWords []string, positions map[string]int, remaining map[string]bool) {
	first := sort.Search(len(positionWords), func(j int) bool { return positions[positionWords[j]] >= item.start })
	for j := first; j < len(positionWords) && positions[positionWords[j]] < item.end; j++ {
		delete(remaining, positionWords[j])
	}
}

func fillWordExcerptEdges(renderer wordExcerptRenderer, selected []bool) (int, int) {
	edgeStart, edgeEnd := 0, len(renderer.runes)
	for _, fromStart := range []bool{true, false} {
		low, best := 0, 0
		var high int
		if fromStart {
			high = wordSpanBoundary(selected, renderer.spans, true, len(renderer.runes))
		} else {
			high = wordSpanBoundary(selected, renderer.spans, false, len(renderer.runes))
		}
		for low <= high {
			middle := (low + high) / 2
			left, right := edgeStart, edgeEnd
			if fromStart {
				left = middle
			} else {
				right = len(renderer.runes) - middle
			}
			if utf8.RuneCountInString(renderer.render(selected, left, right)) <= renderer.limit {
				best = middle
				low = middle + 1
			} else {
				high = middle - 1
			}
		}
		if fromStart {
			edgeStart = best
		} else {
			edgeEnd = len(renderer.runes) - best
		}
	}
	return edgeStart, edgeEnd
}

func wordSpanBoundary(selected []bool, spans []wordSpan, fromStart bool, runeCount int) int {
	boundary := runeCount
	for i, item := range spans {
		if !selected[i] {
			continue
		}
		value := item.start
		if !fromStart {
			value = runeCount - item.end
		}
		boundary = min(boundary, value)
	}
	return boundary
}

func hasSelectedSpan(selected []bool) bool {
	for _, keep := range selected {
		if keep {
			return true
		}
	}
	return false
}

func mask(s string) string { x, _ := secretmask.Mask(s); return x }

var wordRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[\pL\pN_./-]{2,}`) })

// textWords — слова текста от трёх знаков, строчными. Точка, дефис и косая черта
// внутри слова — его часть («0.37.92», «input.go»), по краям — нет: «SHOP-111.» в
// конце предложения не нашлось бы в источнике, где после него другой знак
func textWords(s string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, w := range wordRE().FindAllString(strings.ToLower(s), -1) {
			if w = strings.Trim(w, "./-"); utf8.RuneCountInString(w) >= 3 && !yield(w) {
				return
			}
		}
	}
}

func answerWords(s string) []string {
	return slices.Compact(slices.Sorted(textWords(s)))
}

func countAnswerWords(s string) int {
	count := 0
	for range textWords(s) {
		count++
	}
	return count
}

// lineAnswerWords retains substring matches across token boundaries such as
// paths and inflected words. Callers with an existing matcher reuse it below.
func lineAnswerWords(line string, words []string) []string {
	return lineAnswerWordsWithMatcher(line, words, nil)
}

func lineAnswerWordsWithMatcher(line string, words []string, matcher *wordMatcher) []string {
	if matcher == nil {
		matcher = newWordMatcher(words)
	} else if !sameWordSlice(matcher.words, words) {
		// A line may only need words that have not appeared in earlier lines.
		// Keep using the turn-wide automaton and filter its matches instead of
		// rebuilding an automaton for every long line.
		if len(words) <= len(matcher.words) && sortedWordsContain(matcher.words, words) {
			return matchedWordsInLine(line, words, matcher)
		}
		matcher = newWordMatcher(words)
	}
	return matchedWordsInLine(line, words, matcher)
}

func sameWordSlice(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func exactLineAnswerWords(line string, words []string) []string {
	var found []string
	visitWordTokens(line, func(token string) {
		if i := sort.SearchStrings(words, token); i < len(words) && words[i] == token {
			if !slices.Contains(found, token) {
				found = append(found, token)
			}
		}
	})
	if len(found) == 0 {
		return nil
	}
	sort.Strings(found)
	return found
}

func visitWordTokens(s string, visit func(string)) {
	start, count := -1, 0
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '.' || r == '/' || r == '-' {
			if start < 0 {
				start = i
			}
			count++
			continue
		}
		if start >= 0 && count >= 3 {
			visit(s[start:i])
		}
		start, count = -1, 0
	}
	if start >= 0 && count >= 3 {
		visit(s[start:])
	}
}

func splitExcerptLines(s string) []string {
	lines := strings.Split(s, "\n")
	// JSON tool inputs can encode line breaks as two literal characters.
	if len(lines) == 1 && strings.Contains(s, `\n`) {
		lines = strings.Split(s, `\n`)
	}
	return lines
}

func answerLineWords(ctx context.Context, lines []string, matcher *wordMatcher) ([][]string, error) {
	indexed := make([][]string, len(lines))
	for i, line := range lines {
		indexed[i] = exactLineAnswerWords(strings.ToLower(line), matcher.words)
		found, err := matcher.wordsInLine(ctx, line)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]struct{}, len(indexed[i])+len(found))
		for _, word := range indexed[i] {
			seen[word] = struct{}{}
		}
		for _, word := range found {
			seen[word] = struct{}{}
		}
		indexed[i] = indexed[i][:0]
		for word := range seen {
			indexed[i] = append(indexed[i], word)
		}
		sort.Strings(indexed[i])
	}
	return indexed, nil
}

// wordNode — узел автомата. Дети лежат списком (first, затем sibling), а у
// ветвистого узла ещё и таблицей по байту: таблица у каждого узла заняла бы
// килобайт на букву ответа. Номер 0 — корень, ребёнком он не бывает, поэтому
// 0 значит «нет»
type wordNode struct {
	table          *[256]int32
	outputs        []string
	first, sibling int32
	fail           int32
	children       int32
	label          byte
}

// wordNodeListLimit — сколько детей узел держит без таблицы
const wordNodeListLimit = 4

type wordMatcher struct {
	nodes []wordNode
	words []string
}

func newWordMatcher(words []string) *wordMatcher {
	m := &wordMatcher{nodes: make([]wordNode, 1), words: words}
	for _, word := range words {
		state := int32(0)
		for i := 0; i < len(word); i++ {
			next := m.child(state, word[i])
			if next == 0 {
				next = m.addChild(state, word[i])
			}
			state = next
		}
		m.nodes[state].outputs = append(m.nodes[state].outputs, word)
	}
	queue := make([]int32, 0, len(m.nodes))
	for child := m.nodes[0].first; child != 0; child = m.nodes[child].sibling {
		queue = append(queue, child)
	}
	for head := 0; head < len(queue); head++ {
		state := queue[head]
		for child := m.nodes[state].first; child != 0; child = m.nodes[child].sibling {
			node := &m.nodes[child]
			node.fail = m.step(m.nodes[state].fail, node.label)
			node.outputs = append(node.outputs, m.nodes[node.fail].outputs...)
			queue = append(queue, child)
		}
	}
	return m
}

func (m *wordMatcher) child(state int32, b byte) int32 {
	node := &m.nodes[state]
	if node.table != nil {
		return node.table[b]
	}
	for child := node.first; child != 0; child = m.nodes[child].sibling {
		if m.nodes[child].label == b {
			return child
		}
	}
	return 0
}

func (m *wordMatcher) addChild(state int32, b byte) int32 {
	added := int32(len(m.nodes))
	m.nodes = append(m.nodes, wordNode{label: b, sibling: m.nodes[state].first})
	node := &m.nodes[state]
	node.first = added
	node.children++
	switch {
	case node.table != nil:
		node.table[b] = added
	case node.children > wordNodeListLimit:
		node.table = new([256]int32)
		for child := added; child != 0; child = m.nodes[child].sibling {
			node.table[m.nodes[child].label] = child
		}
	}
	return added
}

// step — состояние после байта b: ребёнок state или ближайшего узла по
// ссылкам fail, иначе корень
func (m *wordMatcher) step(state int32, b byte) int32 {
	for {
		if next := m.child(state, b); next != 0 {
			return next
		}
		if state == 0 {
			return 0
		}
		state = m.nodes[state].fail
	}
}

func (m *wordMatcher) wordsInLine(ctx context.Context, line string) ([]string, error) {
	lower := strings.ToLower(line)
	var found []string
	var seen map[string]struct{}
	state := int32(0)
	for i := 0; i < len(lower); i++ {
		if i&0xffff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		state = m.step(state, lower[i])
		for _, word := range m.nodes[state].outputs {
			if seen == nil {
				seen = make(map[string]struct{})
			}
			if _, ok := seen[word]; !ok {
				seen[word] = struct{}{}
				found = append(found, word)
			}
		}
	}
	sort.Strings(found)
	return found, nil
}

func (m *wordMatcher) containsAny(ctx context.Context, line string) (bool, error) {
	lower := strings.ToLower(line)
	state := int32(0)
	for i := 0; i < len(lower); i++ {
		if i&0xffff == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		state = m.step(state, lower[i])
		if len(m.nodes[state].outputs) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (m *wordMatcher) wordPositions(line string) map[string]int {
	lower := strings.ToLower(line)
	bytePositions := make(map[string]int)
	state := int32(0)
	for i := 0; i < len(lower); i++ {
		state = m.step(state, lower[i])
		for _, word := range m.nodes[state].outputs {
			start := i + 1 - len(word)
			if old, ok := bytePositions[word]; !ok || start < old {
				bytePositions[word] = start
			}
		}
	}
	positions := make(map[string]int, len(bytePositions))
	type wordBytePosition struct {
		word     string
		position int
	}
	ordered := make([]wordBytePosition, 0, len(bytePositions))
	for word, position := range bytePositions {
		ordered = append(ordered, wordBytePosition{word: word, position: position})
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].position != ordered[j].position {
			return ordered[i].position < ordered[j].position
		}
		return ordered[i].word < ordered[j].word
	})
	lastByte, runePosition := 0, 0
	for _, match := range ordered {
		runePosition += utf8.RuneCountInString(lower[lastByte:match.position])
		positions[match.word] = runePosition
		lastByte = match.position
	}
	return positions
}

func hasLineWord(lines [][]string) bool {
	for _, line := range lines {
		if len(line) > 0 {
			return true
		}
	}
	return false
}

func cachedOutputWords(lines [][]string) []string {
	seen := make(map[string]struct{})
	for _, line := range lines {
		for _, word := range line {
			seen[word] = struct{}{}
		}
	}
	words := slices.Sorted(maps.Keys(seen))
	if words == nil {
		return []string{}
	}
	return words
}

func neighboringAnswerWords(lineWords [][]string, index int) []string {
	seen := make(map[string]struct{})
	var words []string
	for line := max(0, index-1); line <= min(len(lineWords)-1, index+1); line++ {
		for _, word := range lineWords[line] {
			if _, ok := seen[word]; ok {
				continue
			}
			seen[word] = struct{}{}
			words = append(words, word)
		}
	}
	return words
}

func intersectWords(lineWords, words []string) []string {
	var out []string
	for _, word := range lineWords {
		if i := sort.SearchStrings(words, word); i < len(words) && words[i] == word {
			out = append(out, word)
		}
	}
	return out
}

func sortedWordsContain(words, subset []string) bool {
	i, j := 0, 0
	for i < len(subset) && j < len(words) {
		switch {
		case subset[i] == words[j]:
			i++
			j++
		case subset[i] > words[j]:
			j++
		default:
			return false
		}
	}
	return i == len(subset)
}

func matches(s string, words []string) bool {
	v := strings.ToLower(s)
	found := false
	visitWordTokens(v, func(token string) {
		if i := sort.SearchStrings(words, token); i < len(words) && words[i] == token {
			found = true
		}
	})
	if found {
		return true
	}
	for _, w := range words {
		if strings.Contains(v, w) {
			return true
		}
	}
	return false
}
