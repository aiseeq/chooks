package skillreload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/chooks/internal/core"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// watched — скилл или файл инструкций в контексте сессии и что о нём уже
// сказано
type watched struct {
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	Path     string    `json:"path"`          // файл на диске
	Dir      string    `json:"dir,omitempty"` // каталог скилла
	LoadedAt time.Time `json:"loaded_at"`
	// Base — хеш текста, который сейчас у агента в контексте; сам текст —
	// в хранилище текстов. От него считается следующий diff
	Base string `json:"base"`
	// Snapshot и LoadBase — хеш снимка последнего вызова скилла и база,
	// выбранная при вызове: сжатие подкладывает тот же снимок, и база
	// возвращается к нему
	Snapshot string `json:"snapshot,omitempty"`
	LoadBase string `json:"load_base,omitempty"`
	// LoadBaseAt — время вызова, к тексту которого возвращается база: после
	// сжатия «текст в контексте от» — это время, а не прошлой выдачи
	LoadBaseAt time.Time `json:"load_base_at,omitzero"`
	// Delivered — хеш текста скилла, правку к которому хук после этого вызова
	// уже выдал. Base от него уводит только сжатие, вернувшее прежний текст:
	// новый вызов и другой текст, который агент узнал сам, поле стирают
	Delivered string `json:"delivered,omitempty"`
	// Native — Claude Code сам следит за файлом и покажет агенту ближайшую
	// правку заметкой «changed on disk»: хук ждёт её, а не пишет второй раз
	Native bool `json:"native,omitempty"`
	// Deferred — хеш текста, правку к которому хук оставил Claude Code, и
	// место транскрипта в тот момент. Нет заметки после ответа модели —
	// Claude Code правку пропустил, и её доносит хук
	Deferred   string `json:"deferred,omitempty"`
	DeferredAt int64  `json:"deferred_at,omitempty"`
}

// moveBase — агент узнал текст файла не из выдачи хука. Другой текст — прежняя
// выдача больше не последнее, что он видел, и повтором уже не станет
func (w *watched) moveBase(base string) {
	w.Base = base
	if w.Delivered != base {
		w.Delivered = ""
	}
}

// Виды отслеживаемых файлов
const (
	kindSkill  = "skill"
	kindMemory = "memory"
)

// stateSchema — версия записи. Запись прежнего вида (только хеши скиллов)
// перечитывается с начала транскрипта: тексты в контексте берутся из снимков
const stateSchema = 2

// sessionState — что хук знает о сессии (или субагенте): докуда прочитан
// транскрипт и какие файлы у агента в контексте, по пути файла
type sessionState struct {
	Schema     int                 `json:"schema"`
	Transcript string              `json:"transcript"`
	Offset     int64               `json:"offset"`
	Files      map[string]*watched `json:"files"`
	// LastAssistant — место последнего ответа модели в транскрипте: после
	// него Claude Code уже показал бы свою заметку
	LastAssistant int64 `json:"last_assistant,omitempty"`
	// CompactAt — время последнего сжатия: список инструкций сразу после
	// него Claude Code не отслеживает
	CompactAt time.Time `json:"compact_at"`
	// Announced — хеши SKILL.md, о которых напомнил хук схемы 1, по
	// каталогу скилла: та правка уже объявлена, второй раз её не показывать
	Announced map[string]string `json:"announced,omitempty"`
	// Skills — записи прежней версии, читаются только при переходе
	Skills map[string]schema1Skill `json:"skills,omitempty"`
}

// schema1Skill — запись скилла в схеме 1
type schema1Skill struct {
	Notified string `json:"notified,omitempty"`
}

// newSessionState — пустая запись
func newSessionState() sessionState {
	return sessionState{Schema: stateSchema, Files: map[string]*watched{}}
}

// stateTTL — сколько хранить запись сессии без событий. Сессии живут днями
// и продолжаются через --resume; запись в несколько килобайт не мешает
const stateTTL = 30 * 24 * time.Hour

// cleanupEvery — чистка давних записей не чаще раза в сутки: обход каталога в
// 9153 файла стоил первому событию сессии 41,5 мс против 9,2 (стенд 06.11,
// load 10), а первых событий за сутки 05.11 было 22% отправок запроса. Срок
// хранения в 30 суток сутки запаздывания не меняют
const cleanupEvery = 24 * time.Hour

// cleanupMark — метка прошлой чистки в каталоге записей; точка в начале — вне
// имён записей `<сессия>.json`
const cleanupMark = ".last-cleanup"

// lockWait — сколько ждать блокировку записи: UserPromptSubmit и
// PostToolBatch срабатывают почти одновременно, и без неё напоминание ушло бы
// дважды. Оба держат её миллисекунды
const lockWait = time.Second

// DefaultStateDir — каталог записей: $XDG_STATE_HOME/chooks/skill-reload.
// Не каталог времени выполнения: сессию продолжают после перезагрузки
func StateDir(request hookctx.Context) (string, error) {
	base, err := request.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "skill-reload"), nil
}

// stateFileName — имя записи сессии или её субагента
func stateFileName(sessionID, agentID string) (string, error) {
	session := safeName(sessionID)
	if session == "" {
		return "", fmt.Errorf("invalid session id %q: %w", sessionID, os.ErrInvalid)
	}
	if agentID == "" {
		return session + ".json", nil
	}
	agent := safeName(agentID)
	if agent == "" {
		return "", fmt.Errorf("invalid agent id %q: %w", agentID, os.ErrInvalid)
	}
	return session + "." + agent + ".json", nil
}

// safeName не пускает в имя файла разделители пути: идентификатор пришёл извне
func safeName(id string) string {
	name := filepath.Base(strings.TrimSpace(id))
	if name == "." || name == string(filepath.Separator) || strings.ContainsAny(name, "/\\") {
		return ""
	}
	return name
}

// lockedState — открытая под блокировкой запись сессии
type lockedState struct {
	file *os.File
	// size — длина файла: save не делает его короче
	size  int
	State sessionState
	Fresh bool // записи не было: сессия встречена впервые
	// Recovered — запись была испорчена (оборванная запись) и заменена
	// пустой: транскрипт читается заново с начала
	Recovered error
}

// openState открывает запись сессии под исключительной блокировкой,
// ожидая её не дольше lockDeadline
func openState(ctx context.Context, dir, name string, lockDeadline time.Time) (*lockedState, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create state dir: %w", err)
	}
	path := filepath.Join(dir, name)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open state %s: %w", path, err)
	}
	if err := core.LockFile(ctx, file, lockDeadline); err != nil {
		file.Close()
		return nil, fmt.Errorf("state is locked by another hook: %w", err)
	}

	data, err := io.ReadAll(file)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot read state %s: %w", path, err)
	}
	locked := &lockedState{file: file, size: len(data)}
	if len(data) == 0 {
		locked.Fresh = true
		locked.State = newSessionState()
		return locked, nil
	}
	if err := json.Unmarshal(data, &locked.State); err != nil {
		// Явный failover: сессия читается заново с начала транскрипта, как
		// встреченная впервые; сбой уходит в лог через Recovered
		locked.Fresh = true
		locked.State = newSessionState()
		locked.Recovered = fmt.Errorf("state %s unreadable, rescanning transcript: %w", path, err)
		return locked, nil
	}
	if locked.State.Schema != stateSchema {
		locked.State = migrate(locked.State)
	}
	if locked.State.Files == nil {
		locked.State.Files = map[string]*watched{}
	}
	return locked, nil
}

// migrate переводит запись прежней версии: транскрипт читается заново с
// начала, а правки, о которых прежняя версия уже напомнила, запоминаются,
// чтобы не объявить их второй раз
func migrate(old sessionState) sessionState {
	state := newSessionState()
	for dir, skill := range old.Skills {
		if skill.Notified == "" {
			continue
		}
		if state.Announced == nil {
			state.Announced = map[string]string{}
		}
		state.Announced[filepath.Join(dir, skillFileName)] = skill.Notified
	}
	return state
}

// save записывает запись на место старой, не снимая блокировку. Размер файла
// не уменьшается: короче прежней запись добивается пробелами, которые JSON
// пропускает. Truncate на btrfs /home стоял секунды, когда ФС занята
// (замер 21.11 за 55 мин: truncate до 3,2 с, запись на месте — до 1,7 мс; тикет
// hook-slow-1120)
func (l *lockedState) save() error {
	data, err := json.Marshal(l.State)
	if err != nil {
		return fmt.Errorf("cannot encode state: %w", err)
	}
	if pad := l.size - len(data); pad > 0 {
		data = append(data, bytes.Repeat([]byte{' '}, pad)...)
	}
	if _, err := l.file.WriteAt(data, 0); err != nil {
		return fmt.Errorf("cannot write state %s: %w", l.file.Name(), err)
	}
	l.size = len(data)
	return nil
}

// close снимает блокировку
func (l *lockedState) close() {
	l.file.Close()
}

// readStateUnlocked читает чужую запись без блокировки — для засева форка.
// Нет записи — пустое состояние
func readStateUnlocked(dir, name string) (sessionState, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return sessionState{}, nil
	}
	if err != nil {
		return sessionState{}, fmt.Errorf("cannot read state: %w", err)
	}
	var state sessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return sessionState{}, fmt.Errorf("cannot decode state %s: %w", name, err)
	}
	if state.Schema != stateSchema {
		return sessionState{}, fmt.Errorf("state %s has schema %d, want %d", name, state.Schema, stateSchema)
	}
	return state, nil
}

// ErrNoState — записи сессии нет или она ещё пуста: хук skill-reload сессию не
// встречал (выключен, не зарегистрирован или сессия только началась)
var ErrNoState = errors.New("skill reload state not found")

// SkillCalled сообщает, есть ли в записи главного агента сессии вызванный
// скилл из names. Запись ведут UserPromptSubmit и PostToolBatch: вызов прошлого
// хода виден по PostToolBatch того же хода; снимок, подложенный сжатием,
// вызов не отменяет. Субагенты пишут свои записи, их вызовы не в счёт.
// save перезаписывает файл на месте (WriteAt), поэтому чтение —
// под той же блокировкой, ожидая её не дольше deadline. Файл не создаётся:
// нет записи — ErrNoState
func SkillCalledContext(ctx context.Context, dir, sessionID string, names []string, deadline time.Time) (bool, error) {
	fileName, err := stateFileName(sessionID, "")
	if err != nil {
		return false, err
	}
	path := filepath.Join(dir, fileName)
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("%s: %w", path, ErrNoState)
	}
	if err != nil {
		return false, fmt.Errorf("cannot open state %s: %w", path, err)
	}
	defer filelock.Unlock(file)
	if err := core.LockFile(ctx, file, deadline); err != nil {
		return false, fmt.Errorf("state is locked by another hook: %w", err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return false, fmt.Errorf("cannot read state %s: %w", path, err)
	}
	if len(data) == 0 {
		return false, fmt.Errorf("%s is empty: %w", path, ErrNoState)
	}
	var state sessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return false, fmt.Errorf("cannot decode state %s: %w", path, err)
	}
	if state.Schema != stateSchema {
		return false, fmt.Errorf("state %s has schema %d, want %d", path, state.Schema, stateSchema)
	}
	for _, w := range state.Files {
		if w.Kind == kindSkill && slices.Contains(names, w.Name) {
			return true, nil
		}
	}
	return false, nil
}

// cleanupDue отвечает, пора ли чистить, и сразу двигает метку: одновременные
// события видят её свежей и обход не повторяют. Хук, убитый посреди чистки,
// доделает её через сутки: за это время набегает лишь суточная порция файлов.
// Метка не прочитана или не записана — чистка идёт, сбой уходит вызывающему
func cleanupDue(dir string, now time.Time) (bool, error) {
	mark := filepath.Join(dir, cleanupMark)
	info, err := os.Stat(mark)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true, fmt.Errorf("cannot read cleanup mark: %w", err)
	}
	if err == nil {
		// Метка из будущего (часы перевели назад) чистку не откладывает
		if age := now.Sub(info.ModTime()); age >= 0 && age < cleanupEvery {
			return false, nil
		}
	}
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		return true, fmt.Errorf("cannot write cleanup mark: %w", err)
	}
	if err := os.Chtimes(mark, now, now); err != nil {
		return true, fmt.Errorf("cannot stamp cleanup mark: %w", err)
	}
	return true, nil
}

// cleanupStale удаляет файлы каталога (записи сессий, тексты), не тронутые
// дольше stateTTL. Так уходят и брошенные временные файлы текстов: имя у них от
// хеша, второй записи с ним может не быть, и atomicfile их не найдёт
func cleanupStale(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot list state dir: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if now.Sub(info.ModTime()) < stateTTL {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CleanupStale удаляет давние записи и тексты с указанным временем отсчёта.
func CleanupStale(stateDir, textsDir string, now time.Time) error {
	return errors.Join(
		wrapCleanupError("state", cleanupStale(stateDir, now)),
		wrapCleanupError("texts", cleanupStale(textsDir, now)),
	)
}

func wrapCleanupError(kind string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("cleanup %s: %w", kind, err)
}
