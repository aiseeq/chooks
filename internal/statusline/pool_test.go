package statusline

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/accounts"
)

// Темп — сумма шагов за окно на часы истории. Неделя, начатая до журнала,
// даёт только базу; начатая после — считается от нуля
func TestPoolRate(t *testing.T) {
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	old := now.Add(4 * 24 * time.Hour)             // неделя началась 3 дня назад, до журнала
	fresh := now.Add(7*24*time.Hour - 2*time.Hour) // началась 2 ч назад
	steps := []limitStep{
		{At: now.Add(-20 * time.Hour), ResetsAt: old, SevenDay: 60},
		{At: now.Add(-10 * time.Hour), ResetsAt: old, SevenDay: 70},
		{At: now.Add(-time.Hour), ResetsAt: old, SevenDay: 80},
		{At: now.Add(-30 * time.Minute), ResetsAt: fresh, SevenDay: 4},
	}
	rate, span, err := poolRate(steps, now)
	if err != nil {
		t.Fatal(err)
	}
	if span != 20*time.Hour || rate != 24.0/20 {
		t.Errorf("темп %v%%/ч за %v, ожидалось 1.2%%/ч за 20 ч", rate, span)
	}
	if _, _, err := poolRate(steps[2:], now); !errors.Is(err, errShortHistory) {
		t.Errorf("короткая история: %v", err)
	}
}

// Хвост большого журнала читается с первой целой строки
func TestReadRecentStepsTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits-history.jsonl")
	line := `{"at":"2026-10-22T10:00:00Z","sevenDayResetsAt":"2026-10-26T10:00:00Z","sevenDayUsedPercentage":5}` + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat(line, historyTail/len(line)+50)), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 11, 0, 0, 0, time.UTC)
	steps, err := readRecentSteps(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(steps); n == 0 || n > historyTail/len(line) {
		t.Errorf("шагов в хвосте: %d", n)
	}
}

func TestReadRecentStepsStopsAfterWindowBaselines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits-history.jsonl")
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	resets := now.Add(100 * time.Hour)
	var log strings.Builder
	for i := 100; i > 0; i-- {
		at := now.Add(-poolRateWindow - time.Duration(i)*time.Hour)
		fmt.Fprintf(&log, `{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":%d}`+"\n", at.Format(time.RFC3339), resets.Format(time.RFC3339), i)
	}
	for i, ago := range []time.Duration{2 * time.Hour, time.Hour} {
		at := now.Add(-ago)
		fmt.Fprintf(&log, `{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":%d}`+"\n", at.Format(time.RFC3339), resets.Format(time.RFC3339), 101+i)
	}
	// Неделя другой учётки началась в окне: базы у неё нет, чтение её не ждёт
	fresh := now.Add(-10 * time.Hour)
	fmt.Fprintf(&log, `{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":1}`+"\n", fresh.Format(time.RFC3339), fresh.Add(weekWindow).Format(time.RFC3339))
	if err := os.WriteFile(path, []byte(log.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	steps, err := readRecentSteps(path, now)
	if err != nil {
		t.Fatal(err)
	}
	// Две записи окна, база недели и первая запись старше запаса — на ней чтение остановилось
	if len(steps) != 5 {
		t.Fatalf("got %d steps, want three window records, the baseline and the stop record: %#v", len(steps), steps)
	}
	if !steps[0].At.Equal(now.Add(-poolRateWindow-2*time.Hour)) || !steps[1].At.Equal(now.Add(-poolRateWindow-time.Hour)) || !steps[2].At.Equal(now.Add(-2*time.Hour)) || !steps[3].At.Equal(now.Add(-time.Hour)) || !steps[4].At.Equal(fresh) {
		t.Fatalf("unexpected chronological steps and baseline: %#v", steps)
	}
}

func TestReadRecentStepsMatchesFullReadSemantics(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	resets := now.Add(100 * time.Hour).Format(time.RFC3339)
	row := func(at time.Time, used int) string {
		return fmt.Sprintf(`{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":%d}`, at.Format(time.RFC3339), resets, used)
	}
	valid := strings.Join([]string{
		row(now.Add(-2*time.Hour+time.Minute), 21),
		row(now.Add(-2*time.Hour), 20),
		row(now.Add(-time.Hour), 22),
	}, "\n") // intentionally no final newline
	path := filepath.Join(t.TempDir(), "limits-history.jsonl")
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	got, gotErr := readRecentSteps(path, now)
	want, wantErr := readRecentStepsFull(path)
	if gotErr != nil || wantErr != nil {
		t.Fatalf("errors: recent=%v, full=%v", gotErr, wantErr)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recent steps = %#v, full sorted steps = %#v", got, want)
	}

	for name, contents := range map[string]string{
		"malformed row":  strings.Replace(valid, row(now.Add(-time.Hour), 22), "{broken", 1),
		"blank row":      strings.Replace(valid, row(now.Add(-time.Hour), 22), "", 1),
		"truncated last": valid + "\n" + `{"at":"2026-12-12T11:00:00Z"`,
		"final blank":    valid + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			stale := row(now.Add(-poolRateWindow-time.Hour-time.Minute), 0) + "\n"
			if err := os.WriteFile(path, []byte(stale+contents), 0o644); err != nil {
				t.Fatal(err)
			}
			_, gotErr := readRecentSteps(path, now)
			_, wantErr := readRecentStepsFull(path)
			if (gotErr == nil) != (wantErr == nil) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
				t.Fatalf("errors: recent=%v, full=%v", gotErr, wantErr)
			}
		})
	}
}

// readRecentStepsFull reproduces the former forward scanner for semantic
// comparisons in tests.
func readRecentStepsFull(path string) ([]limitStep, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	var steps []limitStep
	for line := 1; scanner.Scan(); line++ {
		var step limitStep
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			return nil, fmt.Errorf("limits history %s tail line %d: %w", path, line, err)
		}
		steps = append(steps, step)
	}
	return steps, scanner.Err()
}

// Частичный сброс недели — шаг вниз: расход считается от него, а не от
// прежнего максимума
func TestPoolRateAfterPartialReset(t *testing.T) {
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	resets := now.Add(4 * 24 * time.Hour)
	steps := []limitStep{
		{At: now.Add(-10 * time.Hour), ResetsAt: resets, SevenDay: 100},
		{At: now.Add(-5 * time.Hour), ResetsAt: resets, SevenDay: 50},
		{At: now.Add(-time.Hour), ResetsAt: resets, SevenDay: 60},
	}
	rate, span, err := poolRate(steps, now)
	if err != nil {
		t.Fatal(err)
	}
	if span != 10*time.Hour || rate != 1 {
		t.Errorf("темп %v%%/ч за %v, ожидалось 1%%/ч за 10 ч", rate, span)
	}
}

// Строка «Пул учёток» при пустоте — когда и до чьего сброса сколько часов,
// без входов учёток
func TestPoolTextDry(t *testing.T) {
	now := time.Date(2026, 11, 15, 22, 47, 0, 0, time.UTC)
	store := &accounts.Store{Accounts: []accounts.Account{{Email: "y@protonmail.com"}, {Email: "x@work.example"}}}
	dry := now.Add(90 * time.Hour)
	f := PoolForecast{Forecast: accounts.Forecast{
		Rate: 1, Pace: accounts.PaceOver, DryAt: dry, RefillAt: dry.Add(40 * time.Hour), RefillEmail: "x@work.example",
	}, RateSpanHours: 72}
	got := poolText(store, f, accounts.Unit{Scale: 2}, now)
	if want := "Пул учёток: темп 48% в сутки (за 72 ч); пул кончится " + accounts.ShortTimeIn(dry, now.Location()) + ", до сброса work.example 40 ч"; got != want {
		t.Errorf("строка пула:\n%s\nожидалось\n%s", got, want)
	}
}

// Темп пула от чтения с конца совпадает с темпом от полного чтения: база недели
// и начало окна берутся из записей старше окна, даже когда перед окном перерыв
// журнала дольше запаса (ноутбук спал) или база у недели одна и старая
func TestReadRecentStepsPoolRateMatchesFull(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	from := now.Add(-poolRateWindow)
	weekA := now.Add(100 * time.Hour)
	weekB := now.Add(30 * time.Hour)
	row := func(at, resets time.Time, used int) string {
		return fmt.Sprintf(`{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":%d}`, at.Format(time.RFC3339), resets.Format(time.RFC3339), used)
	}
	cases := map[string][]string{
		"перерыв перед окном": {
			row(from.Add(-30*time.Hour), weekA, 5),
			row(from.Add(-5*time.Hour), weekA, 10),
			row(now.Add(-2*time.Hour), weekA, 20),
			row(now.Add(-time.Hour), weekA, 22),
		},
		// Замер API записан на секунду раньше отрисовки, но позже неё в файле
		// (время замера — до сетевого запроса): база — поздняя по времени
		"перестановка на секунду у базы": {
			row(now.Add(-74*time.Hour), now.Add(90*time.Hour), 20),
			row(now.Add(-74*time.Hour-time.Second), now.Add(90*time.Hour), 21),
			row(now.Add(-time.Hour), now.Add(90*time.Hour), 51),
		},
		// После поздней по файлу базы — запись старше неё в пределах запаса:
		// настоящая база (позже по времени) лежит раньше в файле
		"запись старше базы в пределах запаса": {
			row(now.Add(-74*time.Hour), now.Add(90*time.Hour), 20),
			row(now.Add(-74*time.Hour-20*time.Minute), now.Add(90*time.Hour), 19),
			row(now.Add(-74*time.Hour-10*time.Minute), now.Add(90*time.Hour), 21),
			row(now.Add(-time.Hour), now.Add(90*time.Hour), 51),
		},
		"база второй недели старше запаса": {
			row(from.Add(-20*time.Hour), weekB, 40),
			row(from.Add(-2*time.Hour), weekA, 9),
			row(from.Add(-30*time.Minute), weekA, 10),
			row(from.Add(time.Hour), weekA, 12),
			row(now.Add(-3*time.Hour), weekB, 45),
			row(now.Add(-time.Hour), weekA, 15),
		},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "limits-history.jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := readRecentSteps(path, now)
			if err != nil {
				t.Fatal(err)
			}
			full, err := readRecentStepsFull(path)
			if err != nil {
				t.Fatal(err)
			}
			gotRate, gotSpan, gotErr := poolRate(got, now)
			wantRate, wantSpan, wantErr := poolRate(full, now)
			if gotRate != wantRate || gotSpan != wantSpan || !errors.Is(gotErr, wantErr) {
				t.Fatalf("темп с конца %v за %v (%v), полный %v за %v (%v)", gotRate, gotSpan, gotErr, wantRate, wantSpan, wantErr)
			}
		})
	}
}

// Класс прогноза один на все отрисовки минуты: пересчитывается по сроку, новой
// записи журнала и смене учётки; битый файл и часы, ушедшие назад, — тоже
func TestSharedPoolPace(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	resets := now.Add(5 * 24 * time.Hour)
	line := func(ago time.Duration, used int) string {
		return fmt.Sprintf(`{"at":%q,"sevenDayResetsAt":%q,"sevenDayUsedPercentage":%d}`+"\n",
			now.Add(-ago).Format(time.RFC3339), resets.Format(time.RFC3339), used)
	}
	// Подложенный класс отличим от посчитанного: по журналу запас есть
	const planted, counted = accounts.PaceOver, accounts.PaceSafe
	for _, tt := range []struct {
		name  string
		saved func(*savedPoolPace)
		raw   string
		want  accounts.Pace
	}{
		{name: "свежий", saved: func(s *savedPoolPace) { s.At = now.Add(-poolPaceFresh + 2*time.Second) }, want: planted},
		{name: "срок вышел", saved: func(s *savedPoolPace) { s.At = now.Add(-poolPaceFresh) }, want: counted},
		{name: "из будущего", saved: func(s *savedPoolPace) { s.At = now.Add(time.Second) }, want: counted},
		{name: "журнал вырос", saved: func(s *savedPoolPace) { s.History-- }, want: counted},
		{name: "другая учётка", saved: func(s *savedPoolPace) { s.Active = "personal@example.com" }, want: counted},
		{name: "битый файл", raw: "{", want: counted},
		{name: "класс не числом", raw: fmt.Sprintf(`{"at":%q,"active":"work@example.com","historyBytes":%d,"pace":"over"}`,
			now.Format(time.RFC3339), len(line(10*time.Hour, 10)+line(time.Hour, 11))), want: counted},
		{name: "файла нет", want: counted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			limits := filepath.Join(t.TempDir(), "limits.json")
			history := line(10*time.Hour, 10) + line(time.Hour, 11)
			if err := os.WriteFile(limitsHistory(limits), []byte(history), 0o644); err != nil {
				t.Fatal(err)
			}
			store := &accounts.Store{Active: "u-work", Accounts: []accounts.Account{{UUID: "u-work", Email: "work@example.com"}}}
			raw := []byte(tt.raw)
			if tt.saved != nil {
				saved := savedPoolPace{At: now, Active: store.ActiveEmail(), History: int64(len(history)), Pace: planted}
				tt.saved(&saved)
				var err error
				if raw, err = json.Marshal(saved); err != nil {
					t.Fatal(err)
				}
			}
			if len(raw) > 0 {
				if err := os.WriteFile(poolPaceFile(limits), raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := &limitsSnapshot{}
			got, saveErr, err := sharedPoolPace(store, snapshot, limits, now)
			if err != nil || saveErr != nil || got != tt.want {
				t.Fatalf("класс %v (%v, %v), ожидался %v", got, saveErr, err, tt.want)
			}
			// Следующая отрисовка берёт класс из файла, а не считает заново
			next := savedPoolPace{At: now.Add(time.Second), Active: store.ActiveEmail(), History: int64(len(history))}
			var kept savedPoolPace
			if data, err := os.ReadFile(poolPaceFile(limits)); err != nil || json.Unmarshal(data, &kept) != nil || !kept.covers(next) || kept.Pace != got {
				t.Errorf("сохранено %+v (%v), следующей отрисовке не годится", kept, err)
			}
		})
	}
}
