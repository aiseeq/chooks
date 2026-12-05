package skillreload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/core"
)

// Event — событие хука, после которого проверяются файлы сессии
type Event struct {
	SessionID      string
	AgentID        string // пусто — основной разговор
	AgentType      string // "fork" — субагент с копией контекста родителя
	TranscriptPath string // транскрипт основного разговора
}

// Result — итог проверки
type Result struct {
	Notices  []Notice
	NewLoads int  // загрузок скиллов и инструкций в новой части транскрипта
	Pending  bool // транскрипт дочитан не до конца, выдача отложена
	// Warnings — сбои, после которых проверка всё же состоялась: испорченная
	// запись прочитана заново, нечитаемая строка транскрипта пропущена,
	// давние записи не убраны
	Warnings []error
}

// Checker проверяет файлы сессии на событии хука
type Checker struct {
	StateDir string
	Context  context.Context
	// Abs resolves a relative path of a tracked file (state of older versions)
	// as the hook request does (hookctx.Context.Abs); nil keeps it as given,
	// so the OS resolves it from the process cwd
	Abs func(string) string
	// ScanBudget — сколько времени дать чтению транскрипта за одно событие.
	// Первое чтение сессии в сотни МБ растягивается на несколько событий.
	// Ноль — без ограничения
	ScanBudget time.Duration
	// Deadline — когда проверка должна уступить: хук ограничен таймаутом
	// Claude Code, а напоминание необязательно. Ожидание блокировки и чтение
	// транскрипта не заходят за него. Нулевое — без общего срока
	Deadline time.Time
	Now      func() time.Time
	// Location — пояс времени в тексте выдачи: у хука — пояс запроса
	// (hookctx.Context.Location); nil — time.Local
	Location *time.Location
	// Substage сообщает текущую подстадию для журнала таймаутов хука.
	Substage func(string)
	// ClaimNotice атомарно забирает сохранённое непустое напоминание для выдачи.
	// false означает, что вызывающий уже отказался ждать итог.
	ClaimNotice func() bool
	// StartCleanup запускает суточную чистку вне процесса хука.
	// nil добавляет предупреждение: внутренний пакет не запускает процессы.
	StartCleanup func(stateDir, textsDir string, now time.Time) error
	store        textStore
}

// ErrNoTime — срок проверки наступил до её начала или до сохранения напоминания
var ErrNoTime = errors.New("skill reload check skipped: hook budget spent")

// forkAgentType — тип субагента, который наследует контекст родителя вместе
// со снимками скиллов: в его транскрипте этих вызовов нет
const forkAgentType = "fork"

var defaultCheckContext = context.Background()

// Check дочитывает транскрипт, запоминает, какие тексты у агента в
// контексте, и возвращает правки, которых агент ещё не видел. Событие без
// транскрипта проверять не по чему — пустой итог
func (c Checker) Check(event Event) (Result, error) {
	ctx := c.Context
	if ctx == nil {
		ctx = defaultCheckContext
	}
	transcript := transcriptFor(event)
	if transcript == "" {
		return Result{}, nil
	}
	name, err := stateFileName(event.SessionID, event.AgentID)
	if err != nil {
		return Result{}, err
	}
	if !c.Deadline.IsZero() && !c.now().Before(c.Deadline) {
		return Result{}, ErrNoTime
	}
	c.substage("lock")
	locked, err := openState(ctx, c.StateDir, name, c.within(c.now().Add(lockWait)))
	if err != nil {
		return Result{}, err
	}
	defer locked.close()

	var result Result
	if locked.Recovered != nil {
		result.Warnings = append(result.Warnings, locked.Recovered)
	}
	state := &locked.State
	if locked.Fresh {
		c.substage("fresh")
		result.Warnings = append(result.Warnings, c.prepareFresh(event, state)...)
	}

	c.substage("scan")
	scan, err := c.update(state, transcript)
	if err != nil {
		// Прочитанное до сбоя сохраняется: следующее событие продолжит с него
		expired := c.expired(ctx)
		c.substage("save")
		err = errors.Join(err, locked.save())
		if expired {
			err = errors.Join(err, ErrNoTime)
		}
		return Result{}, err
	}
	result.Pending = !scan.Complete
	result.Warnings = append(result.Warnings, scan.Broken...)
	c.substage("apply")
	store := c.store
	if store == nil {
		store = newDirStore(c.StateDir)
	}
	view := func(kind, path string) (fileView, error) { return diskViewAt(kind, pathFor(c.Abs, path), path) }
	t := tracker{state: state, store: store, view: view, resolvePath: c.Abs, loc: c.Location}
	for _, ev := range scan.Events {
		if ev.Kind == evSkillLoad || ev.Kind == evMemoryLoad {
			result.NewLoads++
		}
		if err := t.apply(ev); err != nil {
			result.Warnings = append(result.Warnings, fmt.Errorf("%s: %w", ev.Path, err))
		}
	}

	return c.finishCheck(ctx, locked, state, t, result)
}

// finishCheck выдаёт напоминания и сохраняет состояние. Если хук уже ушёл,
// возвращает состояние к снимку до выдачи, чтобы напоминание пришло снова.
func (c Checker) finishCheck(ctx context.Context, locked *lockedState, state *sessionState, t tracker, result Result) (Result, error) {
	// Недочитанный транскрипт может ниже держать новый вызов того же скилла
	// или заметку Claude Code: выдача по старому месту была бы ложной.
	var beforeNotices []byte
	if !result.Pending {
		if c.ClaimNotice != nil {
			var err error
			beforeNotices, err = json.Marshal(state)
			if err != nil {
				return Result{}, fmt.Errorf("не удалось сохранить снимок состояния перед выдачей: %w", err)
			}
		}
		c.substage("notices")
		notices, warnings := t.notices(c.now())
		result.Notices = notices
		result.Warnings = append(result.Warnings, warnings...)
	}
	// Когда транскрипт ещё не дочитан либо выдачи нет, сохранение смещения
	// позволяет продолжить чтение следующим событием. Не сохраняем только
	// состояние с уже вычисленным напоминанием: иначе оно будет потеряно.
	if len(result.Notices) > 0 && c.expired(ctx) {
		return Result{}, ErrNoTime
	}
	c.substage("save")
	if err := locked.save(); err != nil {
		// Без записи та же правка придёт ещё раз — лишнее лучше
		// пропущенного, поэтому итог отдаётся
		result.Warnings = append(result.Warnings, err)
	} else if len(result.Notices) > 0 && c.ClaimNotice != nil && !c.ClaimNotice() {
		// Декодируем в чистую структуру: Unmarshal поверх заполненных карт
		// оставил бы ключи и поля, появившиеся при вычислении напоминания.
		var restored sessionState
		if err := json.Unmarshal(beforeNotices, &restored); err != nil {
			return Result{}, fmt.Errorf("не удалось восстановить состояние после брошенной выдачи: %w", err)
		}
		*state = restored
		if err := locked.save(); err != nil {
			return Result{}, fmt.Errorf("не удалось сохранить откат брошенного напоминания: %w", err)
		}
		return Result{}, nil
	}
	return result, nil
}

func (c Checker) substage(name string) {
	if c.Substage != nil {
		c.Substage(name)
	}
}

func (c Checker) expired(ctx context.Context) bool {
	return ctx.Err() != nil || (!c.Deadline.IsZero() && !c.now().Before(c.Deadline))
}

// prepareFresh готовит запись впервые встреченной сессии: убирает давние
// записи и тексты и засевает форк текстами родителя
func (c Checker) prepareFresh(event Event, state *sessionState) []error {
	var errs []error
	cleanupNow := c.now()
	due, err := cleanupDue(c.StateDir, cleanupNow)
	if err != nil {
		errs = append(errs, err)
	}
	if due {
		if c.StartCleanup == nil {
			errs = append(errs, errors.New("skill reload cleanup launcher is not set"))
		} else if err := c.StartCleanup(c.StateDir, newDirStore(c.StateDir).dir, cleanupNow); err != nil {
			errs = append(errs, fmt.Errorf("cannot start stale skill reload cleanup: %w", err))
		}
	}
	if event.AgentID == "" || event.AgentType != forkAgentType {
		return errs
	}
	parentName, err := stateFileName(event.SessionID, "")
	if err != nil {
		return append(errs, err)
	}
	parent, err := readStateUnlocked(c.StateDir, parentName)
	if err != nil {
		return append(errs, fmt.Errorf("fork %s inherits no files: %w", event.AgentID, err))
	}
	for path, file := range parent.Files {
		copied := *file
		// Отложенная правка родителя — про его ход, не про форк
		copied.Deferred = ""
		copied.DeferredAt = 0
		state.Files[path] = &copied
	}
	return errs
}

// update дочитывает транскрипт с прошлого места. Транскрипта субагента ещё
// может не быть — тогда читать нечего
func (c Checker) update(state *sessionState, transcript string) (scanResult, error) {
	info, err := os.Stat(transcript)
	if errors.Is(err, fs.ErrNotExist) {
		return scanResult{Offset: state.Offset, Complete: true}, nil
	}
	if err != nil {
		return scanResult{}, fmt.Errorf("cannot stat transcript: %w", err)
	}
	if state.Transcript != transcript || info.Size() < state.Offset {
		// Транскрипт другой или переписан: всё, что о нём знали, недействительно.
		// У новой записи транскрипта ещё нет, а тексты форка взяты у родителя
		if state.Transcript != "" {
			state.Files = map[string]*watched{}
			state.LastAssistant = 0
			state.CompactAt = time.Time{}
		}
		state.Transcript = transcript
		state.Offset = 0
	}

	var deadline time.Time
	if c.ScanBudget > 0 {
		deadline = c.within(c.now().Add(c.ScanBudget))
	} else if !c.Deadline.IsZero() {
		deadline = c.Deadline
	}
	scan, err := scanTranscript(transcript, state.Offset, deadline, false)
	state.Offset = scan.Offset
	return scan, err
}

// skillNameFromDir — имя скилла без файла: по каталогу
func skillNameFromDir(dir string) string {
	return skillName(dir, nil)
}

// transcriptFor — транскрипт агента события: у субагента свой файл рядом
// с транскриптом основного разговора
func transcriptFor(event Event) string {
	return core.AgentTranscript(event.TranscriptPath, event.AgentID)
}

// Format — текст для контекста агента, по абзацу на файл; время — в поясе
// машины (time.Local)
func Format(notices []Notice) string {
	return FormatIn(notices, time.Local)
}

// FormatIn — Format со временем в поясе loc: у хука — пояс запроса
// (hookctx.Context.Location), а не процесса, который его обслуживает
func FormatIn(notices []Notice, loc *time.Location) string {
	parts := make([]string, 0, len(notices))
	for i := range notices {
		parts = append(parts, notices[i].format(loc))
	}
	return strings.Join(parts, noticeSeparator)
}

// noticeSeparator — между выдачами по файлам
const noticeSeparator = "\n\n"

func (n *Notice) format(loc *time.Location) string {
	var subject, reload string
	// Файл изменён не позже, чем текст попал в контекст: Claude Code отдал
	// старую копию (субагенту — CLAUDE.md из кеша родителя), «после того»
	// было бы неправдой
	stale := !n.ChangedAt.After(n.LoadedAt)
	if n.Kind == kindSkill {
		subject = fmt.Sprintf("Скилл %s изменён после того, как попал тебе в контекст (текст в контексте от %s, файл изменён %s)",
			n.Name, timeIn(n.LoadedAt, loc), timeIn(n.ChangedAt, loc))
		if stale {
			subject = fmt.Sprintf("Текст скилла %s у тебя в контексте старше файла: Claude Code передал старую копию (текст попал в контекст %s, файл изменён %s)",
				n.Name, timeIn(n.LoadedAt, loc), timeIn(n.ChangedAt, loc))
		}
		reload = fmt.Sprintf("Вызови Skill %s заново, прежде чем работать по нему.", n.Name)
	} else {
		subject = fmt.Sprintf("Файл инструкций %s изменён на диске после того, как попал тебе в контекст (текст в контексте от %s, файл изменён %s)",
			n.Path, timeIn(n.LoadedAt, loc), timeIn(n.ChangedAt, loc))
		if stale {
			subject = fmt.Sprintf("Текст файла инструкций %s у тебя в контексте старше файла: Claude Code передал старую копию (текст попал в контекст %s, файл изменён %s)",
				n.Path, timeIn(n.LoadedAt, loc), timeIn(n.ChangedAt, loc))
		}
		reload = fmt.Sprintf("Перечитай его (Read %s), прежде чем работать дальше.", n.Path)
	}
	switch {
	case n.Overflow:
		sections := "разделы не определены"
		if len(n.Sections) > 0 {
			sections = "изменены разделы: «" + strings.Join(n.Sections, "», «") + "»"
		}
		return fmt.Sprintf("%s: правка (diff %.1f КБ) не поместилась в эту выдачу, %s. %s Иначе она придёт целиком следующей выдачей.",
			subject, float64(n.DiffBytes)/1024, sections, reload)
	case n.Lost:
		return subject + ": текст, бывший у тебя в контексте, не сохранился, правку не посчитать. " + reload
	case n.Diff == "" && len(n.Full)+len(n.Dropped) > 0:
		return n.formatSections(subject)
	case n.Diff == "":
		sections := "разделы не определены"
		if len(n.Sections) > 0 {
			sections = "изменены разделы: «" + strings.Join(n.Sections, "», «") + "»"
		}
		return fmt.Sprintf("%s: правка большая (diff %.1f КБ), %s. %s", subject, float64(n.DiffBytes)/1024, sections, reload)
	}
	return subject + ". Ниже правка от текста у тебя в контексте; действует сразу, перечитывать не нужно.\n```diff\n" + n.Diff + "```"
}

// formatSections — большая правка разделами целиком: каждый изменённый
// раздел в том виде, в каком он сейчас на диске, удалённый — строкой
func (n *Notice) formatSections(subject string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s. Правка большая (diff %.1f КБ), поэтому ниже изменённые разделы целиком, как они сейчас на диске; они заменяют прежний текст этих разделов у тебя в контексте, остальное не менялось, перечитывать не нужно.",
		subject, float64(n.DiffBytes)/1024)
	for _, s := range n.Full {
		f := fence(s.Text)
		fmt.Fprintf(&out, "\n\nРаздел «%s»:\n%smarkdown\n%s\n%s", s.Title, f, s.Text, f)
	}
	for _, title := range n.Dropped {
		fmt.Fprintf(&out, "\n\nРаздел «%s» удалён.", title)
	}
	return out.String()
}

// localTime — время в поясе машины с его именем
func localTime(t time.Time) string {
	return timeIn(t, time.Local)
}

// timeIn — время в поясе loc с его именем
func timeIn(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("02.01 15:04 MST")
}

// within — срок t, не позже общего срока проверки
func (c Checker) within(t time.Time) time.Time {
	if !c.Deadline.IsZero() && c.Deadline.Before(t) {
		return c.Deadline
	}
	return t
}

func (c Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	// Время пишется в запись сессии со смещением: пояс — запроса, как у CLI
	if c.Location != nil {
		return time.Now().In(c.Location)
	}
	return time.Now()
}
