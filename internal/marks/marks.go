// Package marks — метки времени «на ЧЧ:ММ» в сообщениях агента: разбор, класс
// и метки позже отправки сообщения (Late). Без модели: только разбор текста
package marks

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/mdfence"
)

// Классы меток. Сверяются статус и текст; остальные — не метка проверки и
// только считаются
const (
	ClassStatus = "статус"      // метка в строке статуса (✅ ⏳ ⚠️ ❓)
	ClassText   = "текст"       // метка вне строки статуса: не отличить от времени события
	ClassPlan   = "план"        // плановое время: «перенёс на 22:20»
	ClassSource = "источник"    // время источника: «данные актуальны на 13:01»
	ClassQuote  = "цитата"      // внутри «…», `…`, "…" или блока кода
	ClassOther  = "другой день" // явная дата дальше полусуток от записи
)

// Mark — метка времени в итоговом сообщении
type Mark struct {
	Text  string    `json:"text"`
	Time  time.Time `json:"time"`
	Class string    `json:"class"`
	// Line — строка сообщения, где стоит метка, с 0
	Line int `json:"line"`
}

// Checked — метка проверки: её сверяют с date и временем записи
func (m Mark) Checked() bool { return m.Class == ClassStatus || m.Class == ClassText }

const notLetter = `(?:^|[^\p{L}\p{N}_])`

// zonePattern — пояс рядом со временем; после кириллицы \b в RE2 не срабатывает
const zonePattern = `(?:CET|CEST|UTC|GMT|MSK)\b|мск|по\s+Кипру|\+\d{2}:?\d{2}\b`

// markRE: «на 09:05», «на 09:05 CET», «На 08.12 13:00», «проверил в 12:59».
// Час — две цифры, как у date: «на 3:37» — игровое время партии sc2go.
// Группы: 1 — предлог, 2–3 — день и месяц, 4–6 — часы, минуты, секунды, 7 — пояс
// (имя, «по Кипру» или «+02:00»; «-13:00» — конец интервала «на 12:05-13:00», не пояс)
var markRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)` + notLetter + `((?:(?:на|в)\s+)|\s*)(?:(\d{1,2})\.(\d{2})(?:\.\d{2,4})?\s+(?:в\s+)?)?(\d{2}):(\d{2})(?::(\d{2}))?(?:\s*(` + zonePattern + `))?`)
})

var bareMarkContextRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)по\s+date\s+сейчас\s*$`) })

// checkWordRE — «в ЧЧ:ММ» метка только после слова проверки: «проверил в 12:59»
var checkWordRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)провер\p{L}*\s*$`) })

// planRE — слово прямо перед «на» (через одно слово самое большее), после
// которого время плановое: «перенёс на 22:20», «поставил таймер на 13:30»
var planRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}])(перен[её]с\p{L}*|перенести|переношу|отлож\p{L}*|назнач\p{L}*|запланир\p{L}*|сдвин\p{L}*|таймер\p{L}*|будильник\p{L}*|постав\p{L}*|сто[ия]т|срок\p{L}*|дедлайн\p{L}*)(\s+\S+)?\s*$`)
})

// sourceRE — слово перед «на» (через два слова самое большее), после
// которого время источника: «данные актуальны на 13:01»
var sourceRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}])(актуальн\p{L}*|обновл\p{L}*|записан\p{L}*|снят\p{L}*|снимок\p{L}*|выгрузк\p{L}*)(\s+\S+){0,2}\s*$`)
})

// labelRE — «(на ЧЧ:ММ)» в скобках и «проверил … на» — метка проверки,
// какое бы слово ни стояло раньше
var labelRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)(\(\s*|провер\p{L}*(\s+\S+){0,2}\s*)$`) })

// zoneOffsets — пояса, которые пишут в метках и выводит date
var zoneOffsets = sync.OnceValue(func() map[string]int {
	return map[string]int{"CET": 1, "CEST": 2, "UTC": 0, "GMT": 0, "Z": 0, "MSK": 3, "МСК": 3, "EET": 2, "EEST": 3, "КИПРУ": 2}
})

// Marks — метки итогового сообщения, записанного в written; loc — местный
// пояс. Ошибка — число в метке не разобралось; метки до неё отданы
func Marks(text string, written time.Time, loc *time.Location) ([]Mark, error) {
	var out []Mark
	for number, line := range mdfence.Lines(text) {
		if line.Kind == mdfence.FenceLine {
			continue
		}
		for _, m := range markRE().FindAllStringSubmatchIndex(line.Raw, -1) {
			if parentheticalConversion(line.Raw, m[2]) {
				continue
			}
			mark, ok, err := lineMark(line.Raw, m, written, loc)
			if err != nil {
				return out, fmt.Errorf("message line %d: %w", number-1, err)
			}
			if !ok {
				continue
			}
			mark.Line = number - 1
			// Код по одному отступу (Block 0) — текст: так сдвигают и строки статуса
			if line.Block > 0 {
				mark.Class = ClassQuote
			}
			out = append(out, mark)
		}
	}
	return out, nil
}

var priorClockRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:\d{1,2}\.\d{2}\s+)?\d{2}:\d{2}(?::\d{2})?(?:\s*(?:` + zonePattern + `))?\s*$`)
})

// parentheticalConversion — время в скобках сразу после другого времени: тот же
// момент в другом поясе, «12:00 мск (11:00 по Кипру)», отдельная метка не нужна
func parentheticalConversion(line string, start int) bool {
	open := strings.LastIndex(line[:start], "(")
	if open < 0 || strings.Contains(line[open:start], ")") {
		return false
	}
	return priorClockRE().MatchString(line[:open])
}

// lineMark — метка по совпадению markRE; ok=false — не метка («в» без
// слова проверки, 25:00)
func lineMark(line string, m []int, written time.Time, loc *time.Location) (Mark, bool, error) {
	group := func(n int) string {
		if m[2*n] < 0 {
			return ""
		}
		return line[m[2*n]:m[2*n+1]]
	}
	prefix := line[:m[2]]
	// без «на»: «(12:00 CET)» — только с поясом (иначе «(02:17)» — время
	// таймера в списке), «по date сейчас 12:49»
	bareInParens := m[0] < len(line) && line[m[0]] == '(' && group(7) != ""
	if strings.TrimSpace(group(1)) == "" && !bareInParens && !bareMarkContextRE().MatchString(prefix) {
		return Mark{}, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(group(1)), "в") && !checkWordRE().MatchString(prefix) {
		return Mark{}, false, nil
	}
	hour, minute, second, err := clockOf(group(4), group(5), group(6))
	if err != nil {
		return Mark{}, false, err
	}
	if hour > 23 || minute > 59 || second > 59 {
		return Mark{}, false, nil
	}
	zoneName := strings.ToUpper(strings.TrimSpace(group(7)))
	if strings.EqualFold(zoneName, "по Кипру") {
		zoneName = "КИПРУ"
	}
	zone := zoneLocation(zoneName, loc)
	if zoneName == "КИПРУ" {
		if nicosia, err := time.LoadLocation("Asia/Nicosia"); err == nil {
			zone = nicosia
		}
	}
	var at time.Time
	if group(2) != "" {
		day, month, _, err := clockOf(group(2), group(3), "")
		if err != nil {
			return Mark{}, false, err
		}
		local := written.In(zone)
		at = time.Date(local.Year(), time.Month(month), day, hour, minute, second, 0, zone)
	} else {
		at = nearestClock(hour, minute, second, zone, written)
	}
	mark := Mark{Text: strings.TrimSpace(line[m[2]:m[1]]), Time: at.In(loc), Class: classify(line, prefix, at, written)}
	return mark, true, nil
}

func classify(line, prefix string, at, written time.Time) string {
	label := labelRE().MatchString(prefix)
	switch {
	case quoted(prefix):
		return ClassQuote
	case !label && planRE().MatchString(prefix):
		return ClassPlan
	case !label && sourceRE().MatchString(prefix):
		return ClassSource
	case at.Sub(written).Abs() > 12*time.Hour:
		return ClassOther
	case StatusLine(line):
		return ClassStatus
	}
	return ClassText
}

// quoted — позиция после prefix внутри «…», `…` или "…"
func quoted(prefix string) bool {
	return strings.Count(prefix, "«") > strings.Count(prefix, "»") ||
		strings.Count(prefix, "`")%2 == 1 || strings.Count(prefix, `"`)%2 == 1
}

// statusSigns — знаки строки статуса; ⚠ — с селектором варианта и без
var statusSigns = sync.OnceValue(func() []string { return []string{"✅", "⏳", "⚠", "❓"} })

// StatusLine — строка начинается знаком статуса, возможно после маркера
// списка или выделения
func StatusLine(line string) bool {
	s := strings.TrimSpace(line)
	for _, p := range []string{"- ", "* ", "**", "> "} {
		s = strings.TrimSpace(strings.TrimPrefix(s, p))
	}
	for _, sign := range statusSigns() {
		if strings.HasPrefix(s, sign) {
			return true
		}
	}
	return false
}

func zoneLocation(name string, loc *time.Location) *time.Location {
	if offset, ok := zoneOffsets()[name]; ok {
		return time.FixedZone(name, offset*3600)
	}
	if strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") {
		digits := strings.ReplaceAll(name[1:], ":", "")
		if len(digits) == 4 {
			h, errH := strconv.Atoi(digits[:2])
			mm, errM := strconv.Atoi(digits[2:])
			if errH == nil && errM == nil {
				offset := h*3600 + mm*60
				if name[0] == '-' {
					offset = -offset
				}
				return time.FixedZone(name, offset)
			}
		}
	}
	return loc
}

// nearestClock — время суток в поясе zone, ближайшее к ref: метка в 23:59
// у записи в 00:01 — вчерашняя
func nearestClock(hour, minute, second int, zone *time.Location, ref time.Time) time.Time {
	local := ref.In(zone)
	best := time.Time{}
	for _, day := range []int{-1, 0, 1} {
		at := time.Date(local.Year(), local.Month(), local.Day()+day, hour, minute, second, 0, zone)
		if best.IsZero() || at.Sub(ref).Abs() < best.Sub(ref).Abs() {
			best = at
		}
	}
	return best
}

// clockOf — три числа из групп regexp (часы, минуты, секунды или день и
// месяц); пустая третья группа — необязательные секунды — 0
func clockOf(first, second, third string) (a, b, c int, err error) {
	if third == "" {
		third = "0"
	}
	var errs [3]error
	a, errs[0] = strconv.Atoi(first)
	b, errs[1] = strconv.Atoi(second)
	c, errs[2] = strconv.Atoi(third)
	if err = errors.Join(errs[:]...); err != nil {
		return 0, 0, 0, fmt.Errorf("clock %s:%s:%s: %w", first, second, third, err)
	}
	return a, b, c, nil
}
