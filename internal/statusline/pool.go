package statusline

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/aiseeq/chooks/internal/accounts"
	"github.com/aiseeq/chooks/internal/atomicfile"
	"github.com/aiseeq/chooks/internal/hookctx"
)

// Темп расхода пула — сумма шагов доли всех учёток из журнала
// limits-history.jsonl за окно, в процентах недели одной учётки в час
const (
	// poolRateWindow — окно темпа: трое суток. Сутки — одна ночь Сна и один
	// рабочий день: ночь тратит до 20% недели, и темп по суткам скачет
	// вдвое. Неделя запаздывает: режим работы меняется за дни (22.10 — три
	// учётки вместо одной). Трое суток — три дневных цикла, и смену режима
	// темп догоняет за пару дней
	poolRateWindow = 72 * time.Hour
	// poolRateMin — по истории короче темп не считается
	poolRateMin = 6 * time.Hour
	// historyTail — сколько хвоста журнала читает отрисовка: шагов за трое
	// суток — сотни строк, около 20 КБ; полный журнал растёт без конца
	historyTail = 256 << 10
	// historyDisorder — насколько запись журнала может быть старше записи,
	// дописанной до неё: время замера берётся до сетевого запроса и загрузки
	// учёток (секунды), запас — и на переход часов назад
	historyDisorder = time.Hour
)

// errShortHistory — истории шагов меньше poolRateMin
var errShortHistory = errors.New("limits history is too short for the pool pace")

// poolRate — темп расхода всех учёток, % недели учётки в час. Неделя
// узнаётся по сбросу. Шаг считается от прошлого шага своей недели, шаг вниз
// (частичный сброс) — расход ноль, рост после него — от сброшенной доли; первый
// шаг недели — от нуля, если неделя началась после начала окна и журнала
// (раньше журнала доля недели не наблюдалась), иначе он только база. Окно
// начинается не раньше первого шага журнала
func poolRate(steps []limitStep, now time.Time) (float64, time.Duration, error) {
	from := now.Add(-poolRateWindow)
	sorted := append([]limitStep(nil), steps...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At.Before(sorted[j].At) })
	if len(sorted) == 0 {
		return 0, 0, errShortHistory
	}
	start := from
	if sorted[0].At.After(from) {
		start = sorted[0].At
	}
	span := now.Sub(start)
	if span < poolRateMin {
		return 0, span, errShortHistory
	}
	last := map[int64]float64{}
	spent := 0.0
	for _, st := range sorted {
		key := st.ResetsAt.Unix()
		prev, seen := last[key]
		last[key] = st.SevenDay
		if st.At.Before(from) || st.At.After(now) {
			continue
		}
		if !seen {
			if st.ResetsAt.Add(-weekWindow).Before(start) {
				continue
			}
			prev = 0
		}
		spent += max(0, st.SevenDay-prev)
	}
	return spent / span.Hours(), span, nil
}

// readRecentSteps читает хвост журнала шагов: первая неполная строка
// хвоста пропускается
func readRecentSteps(path string, now time.Time) ([]limitStep, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the limits history: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cannot read the limits history: %w", err)
	}
	off := max(info.Size()-historyTail, int64(0))
	data, err := io.ReadAll(io.NewSectionReader(f, off, info.Size()-off))
	if err != nil {
		return nil, fmt.Errorf("cannot read the limits history: %w", err)
	}
	if off > 0 {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			data = data[nl+1:]
		} else {
			return nil, fmt.Errorf("cannot read the limits history: %w", io.EOF)
		}
	}
	start := recentStart(data, now)
	// Оставшаяся часть читается прежним путём: те же строки, ошибки и номера
	// строк хвоста, что у полного чтения
	var steps []limitStep
	scanner := bufio.NewScanner(bytes.NewReader(data[start:]))
	for line := bytes.Count(data[:start], []byte{'\n'}) + 1; scanner.Scan(); line++ {
		var step limitStep
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			return nil, fmt.Errorf("limits history %s tail line %d: %w", path, line, err)
		}
		steps = append(steps, step)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cannot read the limits history: %w", err)
	}
	return steps, nil
}

// recentStart — начало строки хвоста data, с которой темпу пула на момент now
// хватает записей
func recentStart(data []byte, now time.Time) int {
	// poolRate берёт из записей старше окна начало окна (первая запись журнала)
	// и базу каждой недели окна (её поздняя по At запись до окна). Записи идут
	// почти по времени (historyDisorder), поэтому чтение с конца
	// останавливается на записи старше окна и всех баз недель окна, начатых до
	// окна, на этот запас: раньше в файле позднее базы ничего нет. Сама эта
	// запись остаётся. У недели, начатой в окне, записей до окна нет: сброс
	// недели — не дальше 168 ч от замера
	from := now.Add(-poolRateWindow)
	cutoff := from.Add(-historyDisorder)
	need := map[int64]bool{}           // недели окна, начатые до окна
	base := map[int64]time.Time{}      // поздняя по At запись недели до окна
	ready := func(at time.Time) bool { // старше всех баз на запас: позже базы не найдётся
		for key := range need {
			b, ok := base[key]
			if !ok || !at.Before(b.Add(-historyDisorder)) {
				return false
			}
		}
		return true
	}
	start, end := 0, len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	for end >= 0 {
		lineStart := bytes.LastIndexByte(data[:end], '\n') + 1
		start = lineStart
		var step limitStep
		if json.Unmarshal(data[lineStart:end], &step) == nil {
			key := step.ResetsAt.Unix()
			if !step.At.Before(from) {
				if step.ResetsAt.Add(-weekWindow).Before(from) {
					need[key] = true
				}
			} else {
				if b, ok := base[key]; !ok || step.At.After(b) {
					base[key] = step.At
				}
				if step.At.Before(cutoff) && ready(step.At) {
					break
				}
			}
		}
		end = lineStart - 1
	}
	return start
}

// PoolForecast — прогноз пула по снимку и журналу шагов на диске
type PoolForecast struct {
	accounts.Forecast
	Pace string `json:"pace"`
	// RateSpanHours — сколько часов истории дало темп (не больше окна)
	RateSpanHours float64 `json:"rateSpanHours"`
	HorizonHours  float64 `json:"horizonHours"`
}

// forecastPool считает прогноз пула учёток store по снимку snapshot
func forecastPool(store *accounts.Store, snapshot *limitsSnapshot, historyPath string, now time.Time) (PoolForecast, error) {
	steps, err := readRecentSteps(historyPath, now)
	if err != nil {
		return PoolForecast{}, err
	}
	rate, span, err := poolRate(steps, now)
	if err != nil {
		return PoolForecast{}, err
	}
	usage := accountUsage(snapshot, now)
	f := store.Forecast(usage, rate, now)
	pastTracks(f.Tracks, usage, steps, now)
	return PoolForecast{Forecast: f, Pace: f.Pace.String(), RateSpanHours: span.Hours(), HorizonHours: accounts.PoolHorizon.Hours()}, nil
}

// forecastPoolPace performs only the calculation used by the statusline color.
// Building account tracks and a rotation plan is needed by the limits report,
// but neither is displayed in the statusline.
func forecastPoolPace(store *accounts.Store, snapshot *limitsSnapshot, historyPath string, now time.Time) (accounts.Pace, error) {
	steps, err := readRecentSteps(historyPath, now)
	if err != nil {
		return accounts.PaceSafe, err
	}
	rate, _, err := poolRate(steps, now)
	if err != nil {
		return accounts.PaceSafe, err
	}
	return store.ForecastPace(accountUsage(snapshot, now), rate, now), nil
}

// poolPaceFresh — сколько отрисовки всех сессий берут готовый класс прогноза:
// строку статуса зовут тысячи раз в час, а класс меняется раз в сутки, и сама
// модель шагает по 10 минут
const poolPaceFresh = time.Minute

// savedPoolPace — класс прогноза пула рядом со снимком лимитов. Годен, пока
// прежние активная учётка и размер журнала шагов и не вышел poolPaceFresh
type savedPoolPace struct {
	At      time.Time     `json:"at"`
	Active  string        `json:"active"`
	History int64         `json:"historyBytes"`
	Pace    accounts.Pace `json:"pace"`
}

func poolPaceFile(snapshot string) string {
	return filepath.Join(filepath.Dir(snapshot), "pool-pace.json")
}

// sharedPoolPace отдаёт сохранённый класс прогноза, а устаревший считает
// заново и сохраняет. Сбой сохранения класс не отменяет: он возвращается
// вместе с ошибкой записи
func sharedPoolPace(store *accounts.Store, snapshot *limitsSnapshot, limitsPath string, now time.Time) (p accounts.Pace, saveErr, err error) {
	history := limitsHistory(limitsPath)
	want := savedPoolPace{At: now, Active: store.ActiveEmail()}
	if info, err := os.Stat(history); err == nil {
		want.History = info.Size()
	}
	path := poolPaceFile(limitsPath)
	// Нет файла или он не разобран — класс считается заново и файл заменяется
	if data, err := os.ReadFile(path); err == nil {
		var saved savedPoolPace
		if json.Unmarshal(data, &saved) == nil && saved.covers(want) {
			return saved.Pace, nil, nil
		}
	}
	want.Pace, err = forecastPoolPace(store, snapshot, history, now)
	if err != nil {
		return want.Pace, nil, err
	}
	data, err := json.Marshal(want)
	if err != nil {
		return want.Pace, fmt.Errorf("failed to encode the pool pace: %w", err), nil
	}
	return want.Pace, atomicfile.Write(path, data, 0o644), nil
}

// covers — годен ли сохранённый класс для отрисовки want; запись из будущего
// (часы перевели назад) не годится
func (s savedPoolPace) covers(want savedPoolPace) bool {
	age := want.At.Sub(s.At)
	return s.Active == want.Active && s.History == want.History && age >= 0 && age < poolPaceFresh
}

// poolText — прогноз пула строкой сводки
func poolText(store *accounts.Store, f PoolForecast, unit accounts.Unit, now time.Time) string {
	head := fmt.Sprintf("Пул учёток: темп %s в сутки (за %.0f ч); ", unit.Percent(f.Rate*24), f.RateSpanHours)
	var text string
	switch f.Forecast.Pace {
	case accounts.PaceOver:
		text = fmt.Sprintf("пул кончится %s, до сброса %s %.0f ч", accounts.ShortTimeIn(f.DryAt, now.Location()), store.ShortName(f.RefillEmail), f.RefillAt.Sub(f.DryAt).Hours())
	case accounts.PaceNear:
		text = fmt.Sprintf("до %s хватит впритык: при темпе на четверть выше пул кончится", accounts.ShortTimeIn(now.Add(accounts.PoolHorizon), now.Location()))
	default:
		text = fmt.Sprintf("до %s хватит с запасом", accounts.ShortTimeIn(now.Add(accounts.PoolHorizon), now.Location()))
	}
	if f.MixedTiers {
		text += "; тарифы учёток разные, а доли недели прогноз считает равными"
	}
	return head + text
}

// WritePoolJSON печатает прогноз пула JSON для страницы Сна
func WritePoolJSON(w io.Writer, request hookctx.Context) error {
	paths, err := accounts.DefaultPaths(request)
	if err != nil {
		return err
	}
	store, err := accounts.Load(paths)
	if err != nil {
		return err
	}
	path, snapshot, _, err := readLimits(request)
	if err != nil {
		return err
	}
	f, err := forecastPool(store, snapshot, limitsHistory(path), time.Now())
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	return enc.Encode(f)
}

// pastTracks дописывает в начало путей учёток шаги их нынешней недели за
// окно темпа: прошлое для графика пула. Неделя узнаётся по сбросу
func pastTracks(tracks []accounts.Track, usage map[string]accounts.Usage, steps []limitStep, now time.Time) {
	from := now.Add(-poolRateWindow)
	for i := range tracks {
		resets := usage[tracks[i].Email].Week.ResetsAt
		if resets.IsZero() {
			continue
		}
		var past []accounts.Point
		for _, st := range steps {
			if st.ResetsAt.Equal(resets) && !st.At.Before(from) && st.At.Before(now) {
				past = append(past, accounts.Point{At: st.At, Used: st.SevenDay})
			}
		}
		sort.SliceStable(past, func(a, b int) bool { return past[a].At.Before(past[b].At) })
		tracks[i].Points = append(past, tracks[i].Points...)
	}
}
