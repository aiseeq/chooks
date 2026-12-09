package marks

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/akit/transcript"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Причины флага
const (
	ReasonNoDate     = "нет date"     // в ходе не было вывода date
	ReasonAfterDate  = "позже date"   // метка позже последнего date хода больше чем на минуту
	ReasonAfterWrite = "позже записи" // метка позже времени записи сообщения
)

// dateSlack — на сколько метка может обогнать последний date хода: метка в
// минутах, date — с секундами
const dateSlack = time.Minute

const (
	ReasonRuleForward = "вперёд"
	ReasonRuleBack    = "назад без источника"
)

// Flag — метка, которую хук вернул бы агенту
type Flag struct {
	Ref      string    `json:"ref"`
	Mark     Mark      `json:"mark"`
	LastDate time.Time `json:"last_date,omitzero"`
	Written  time.Time `json:"written"`
	Reasons  []string  `json:"reasons"`
}

// RuleFlag — результат второго, экспериментального правила.
type RuleFlag struct {
	Ref     string    `json:"ref"`
	Reason  string    `json:"reason"`
	Mark    Mark      `json:"mark"`
	Written time.Time `json:"written"`
	Text    string    `json:"text"`
}

type visibleText struct {
	At   time.Time
	Text string
}

// Turn — ход с итоговым сообщением: от реплики, письма или уведомления до
// конца ответа (нарезка claimcheck.ClassifyTurnLine)
type Turn struct {
	Ref       string        `json:"ref"` // tl-ссылка итогового сообщения
	StartLine int           `json:"start_line"`
	EndLine   int           `json:"end_line"`
	Written   time.Time     `json:"written"`
	LastDate  time.Time     `json:"last_date,omitzero"`
	Text      string        `json:"-"`
	Marks     []Mark        `json:"marks,omitempty"`
	Flags     []Flag        `json:"flags,omitempty"`
	RuleFlags []RuleFlag    `json:"rule_flags,omitempty"`
	Context   []visibleText `json:"-"`
	// Unmarked — строки статуса без метки проверки (номера строк сообщения)
	Unmarked []int `json:"unmarked,omitempty"`
	// Covered — в сообщении есть метка проверки вне этих строк: строки
	// статуса без метки могли быть под ней
	Covered bool `json:"covered,omitempty"`
}

// CheckRule применяет holdout-правило к меткам проверки в ходе.
func CheckRule(t *Turn) {
	for _, m := range t.Marks {
		if !m.Checked() {
			continue
		}
		delta := m.Time.Sub(t.Written)
		reason := ""
		// до 30 с вперёд — округление до ближайшей минуты: разметчики
		// расходились на 25 с (fed786ea:989), тикет marks-rule-holdout
		if delta > 30*time.Second {
			reason = ReasonRuleForward
		} else if delta < -time.Minute && !hasRecentClock(t.Context, t.Written, m.Time.Format("15:04")) {
			reason = ReasonRuleBack
		}
		if reason != "" {
			text := ""
			lines := t.Lines()
			if m.Line >= 0 && m.Line < len(lines) {
				text = lines[m.Line]
			}
			t.RuleFlags = append(t.RuleFlags, RuleFlag{Ref: t.Ref, Reason: reason, Mark: m, Written: t.Written, Text: text})
		}
	}
}

func hasRecentClock(context []visibleText, written time.Time, clock string) bool {
	for _, item := range context {
		age := written.Sub(item.At)
		if age <= 0 || age > 30*time.Minute {
			continue
		}
		if strings.Contains(item.Text, clock) {
			return true
		}
	}
	return false
}

// Lines — строки итогового сообщения
func (t Turn) Lines() []string { return strings.Split(t.Text, "\n") }

// File — итог разбора одного транскрипта
type File struct {
	Turns []Turn
	// Open — ход без конца (идёт сейчас или оборван): хук на нём не срабатывал
	Open int
	// Bad — строки, которые не разобрать (запись дописывается), FirstBad —
	// ошибка первой из них
	Bad      int
	FirstBad error
}

// Check — флаги меток хода по последнему date и времени записи
func Check(t *Turn) {
	for i := range t.Marks {
		m := &t.Marks[i]
		if !m.Checked() {
			continue
		}
		var reasons []string
		if t.LastDate.IsZero() {
			reasons = append(reasons, ReasonNoDate)
		} else if m.Time.Sub(t.LastDate) > dateSlack {
			reasons = append(reasons, ReasonAfterDate)
		}
		if m.Time.After(t.Written) {
			reasons = append(reasons, ReasonAfterWrite)
		}
		if len(reasons) > 0 {
			t.Flags = append(t.Flags, Flag{Ref: t.Ref, Mark: *m, LastDate: t.LastDate, Written: t.Written, Reasons: reasons})
		}
	}
	checked := map[int]bool{}
	anyChecked := false
	for i := range t.Marks {
		if m := &t.Marks[i]; m.Checked() {
			checked[m.Line] = true
			anyChecked = true
		}
	}
	fenced := false
	for i, line := range t.Lines() {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		// строка статуса в блоке кода — пример или цитата, не статус
		if !fenced && StatusLine(line) && !checked[i] {
			t.Unmarked = append(t.Unmarked, i)
		}
	}
	t.Covered = anyChecked && len(t.Unmarked) > 0
}

// turnState — накопленное в текущем ходе
type turnState struct {
	begun     bool
	start     int
	dateCalls map[string]*time.Location // вызов date — пояс его вывода без пояса
	lastDate  time.Time
	final     transcript.Event
	finalDate time.Time // последний date до итогового сообщения
	finalOpen bool      // после итогового текста ещё не было других событий
	any       bool      // в ходе был ответ агента или вызов
}

func newTurnState(start int) turnState {
	return turnState{start: start, dateCalls: map[string]*time.Location{}}
}

func (s *turnState) add(ev *transcript.Event, loc *time.Location) error {
	switch ev.Role {
	case transcript.Agent:
		if strings.TrimSpace(ev.Text) == "" {
			return nil
		}
		s.any = true
		if s.finalOpen && ev.MessageID != "" && ev.MessageID == s.final.MessageID {
			s.final.Text += "\n" + ev.Text
			return nil
		}
		s.final, s.finalDate, s.finalOpen = *ev, s.lastDate, true
		return nil
	case transcript.Cmd:
		s.any = true
		if ev.Who == "Bash" && IsDateCommand(ev.Text) {
			s.dateCalls[ev.CallID] = DateZone(ev.Text, loc)
		}
	case transcript.Out:
		// вывод date годен и у упавшей команды: «date; false»
		if bare, ok := s.dateCalls[ev.CallID]; ok {
			at, ok, err := DateOutput(ev.Text, ev.Time, bare, loc)
			if err != nil {
				return err
			}
			if ok && at.After(s.lastDate) {
				s.lastDate = at
			}
		}
	}
	if ev.Role != transcript.Think {
		s.finalOpen = false
	}
	return nil
}

// ScanFile режет транскрипт на ходы и разбирает итоговое сообщение каждого.
// id — короткий id сессии для tl-ссылок (8 знаков)
func ScanFile(path, id string, loc *time.Location) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close()
	return Scan(f, id, loc)
}

// Scan — ScanFile по уже открытому потоку
func Scan(r io.Reader, id string, loc *time.Location) (File, error) {
	var out File
	var history []visibleText
	parser := transcript.NewParser()
	rd := bufio.NewReaderSize(r, 1<<20)
	state := newTurnState(1)
	for line := 1; ; line++ {
		raw, err := rd.ReadBytes('\n')
		if len(raw) > 0 {
			out.consume(parser, &state, raw, line, id, loc, &history)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("read transcript line %d: %w", line, err)
		}
	}
	if state.any {
		out.Open++
	}
	return out, nil
}

// skip считает строку, которую не разобрать, и помнит первую ошибку
func (out *File) skip(line int, err error) {
	out.Bad++
	if out.FirstBad == nil {
		out.FirstBad = fmt.Errorf("line %d: %w", line, err)
	}
}

// addAll — события одной строки jsonl; боковая ветка (суб-агент в
// транскрипте сессии) не разговор сессии
func (s *turnState) addAll(events []transcript.Event, line int, loc *time.Location) error {
	for i := range events {
		ev := &events[i]
		if ev.Sidechain {
			continue
		}
		ev.Line = line
		if err := s.add(ev, loc); err != nil {
			return err
		}
	}
	return nil
}

func (out *File) consume(parser *transcript.Parser, state *turnState, raw []byte, line int, id string, loc *time.Location, history *[]visibleText) {
	raw = bytes.TrimRight(raw, "\r\n")
	if len(raw) == 0 {
		return
	}
	kind, err := claimcheck.ClassifyTurnLine(raw)
	if err != nil {
		out.skip(line, err)
		return
	}
	if kind == claimcheck.TurnBegins && !state.begun {
		// события до первой реплики хода в ход не входят (answerTurnStart)
		*state = newTurnState(line)
		state.begun = true
	}
	if events, err := parser.Parse(raw); err != nil {
		out.skip(line, err)
	} else {
		if err := state.addAll(events, line, loc); err != nil {
			out.skip(line, err)
		}
		for i := range events {
			ev := &events[i]
			if visibleSource(ev) {
				*history = append(*history, visibleText{At: ev.Time.In(loc), Text: ev.Text})
				cutoff := ev.Time.Add(-31 * time.Minute)
				first := 0
				for first < len(*history) && (*history)[first].At.Before(cutoff) {
					first++
				}
				*history = (*history)[first:]
			}
		}
	}
	if kind != claimcheck.TurnEnds {
		return
	}
	if state.final.Line > 0 {
		t := Turn{
			Ref:       fmt.Sprintf("%s:%d", id, state.final.Line),
			StartLine: state.start,
			EndLine:   line,
			Written:   state.final.Time.In(loc),
			LastDate:  state.finalDate,
			Text:      state.final.Text,
		}
		t.Context = append([]visibleText(nil), (*history)...)
		if t.Marks, err = Marks(t.Text, t.Written, loc); err != nil {
			out.skip(state.final.Line, err)
		}
		Check(&t)
		CheckRule(&t)
		out.Turns = append(out.Turns, t)
	}
	*state = newTurnState(line + 1)
}

// visibleSource — событие, чьё время агент мог увидеть, а не написать сам:
// вывод инструмента, реплика человека, письмо, уведомление. Свой текст,
// рассуждение и ввод вызова агента источником метки не считаются.
func visibleSource(ev *transcript.Event) bool {
	if ev.Sidechain || strings.TrimSpace(ev.Text) == "" {
		return false
	}
	switch ev.Role {
	case transcript.Agent, transcript.Think, transcript.Cmd:
		return false
	}
	return true
}
