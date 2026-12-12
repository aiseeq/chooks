package marks

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// dateCommandRE — date на месте команды: в начале, после ; & | ( ` или
// перевода строки, можно после присваиваний («TZ=UTC date»); не «--date=»,
// не «update», не аргумент («grep date f»)
var dateCommandRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("(?:^|[;&|(`\\n])\\s*(?:\\w+=\\S*\\s+)*date(?:$|[\\s;&|)`])")
})

// utcDateRE — date, чей вывод без пояса — UTC: «date -u», «date +%T --utc»,
// «TZ=UTC date»; ключ ищется только в аргументах того же date
var utcDateRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("(?:TZ=(?:UTC0?|GMT|Etc/UTC)\\s+(?:\\w+=\\S*\\s+)*date(?:$|[\\s;&|)`])|(?:^|[\\s;&|(`])date(?:\\s+[^;&|)`\\n]*)?\\s(?:-u|--utc|--universal)(?:$|[\\s;&|)`]))")
})

// IsDateCommand — команда Bash вызывает date
func IsDateCommand(command string) bool { return dateCommandRE().MatchString(command) }

// DateZone — пояс вывода date без пояса: UTC у date -u, --utc и TZ=UTC,
// иначе loc
func DateZone(command string, loc *time.Location) *time.Location {
	if utcDateRE().MatchString(command) {
		return time.UTC
	}
	return loc
}

// clockRE — время суток в выводе: 09:30, 09:30:12, 09:30:12.123, с AM/PM и
// поясом (CET, UTC, +01:00, Z). Группы: 1–3 — часы, минуты, секунды, 4 —
// AM/PM, 5 — пояс
var clockRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^\d:])(\d{1,2}):(\d{2})(?::(\d{2}))?(?:[.,]\d+)?(?:\s?([AaPp][Mm]))?(?:\s?(Z|[+-]\d{2}:?\d{2}|[A-Z]{3,4})\b)?`)
})

// dateWindow — насколько вывод date может быть раньше записи вывода: команда
// после date бывает долгой
const dateWindow = 2 * time.Hour

// DateOutput — время проверки из вывода команды с date, записанного в
// written. Берётся время суток не позже записи (с допуском минута) и не
// раньше её на dateWindow; время с поясом (вывод date '+%T %Z') важнее
// времени без пояса (строки tl после date), из равных — самое позднее.
// Время записи jsonl — UTC, вывод date — в своём поясе: сравниваются
// моменты, не цифры. Время без пояса — в поясе bare (DateZone команды),
// итог — в loc. ok=false — времени в выводе нет: это не проверка часов.
// Ошибка — число времени не разобралось
func DateOutput(output string, written time.Time, bare, loc *time.Location) (time.Time, bool, error) {
	var best time.Time
	bestZoned := false
	for _, m := range clockRE().FindAllStringSubmatch(output, -1) {
		hour, minute, second, err := clockOf(m[1], m[2], m[3])
		if err != nil {
			return time.Time{}, false, fmt.Errorf("date output: %w", err)
		}
		switch strings.ToUpper(m[4]) {
		case "PM":
			if hour < 12 {
				hour += 12
			}
		case "AM":
			if hour == 12 {
				hour = 0
			}
		}
		if hour > 23 || minute > 59 || second > 59 {
			continue
		}
		zone := zoneLocation(m[5], nil)
		zoned := zone != nil
		if !zoned {
			zone = bare
		}
		at := nearestClock(hour, minute, second, zone, written)
		if at.After(written.Add(time.Minute)) || at.Before(written.Add(-dateWindow)) {
			continue
		}
		if best.IsZero() || zoned && !bestZoned || zoned == bestZoned && at.After(best) {
			best, bestZoned = at, zoned
		}
	}
	if best.IsZero() {
		return time.Time{}, false, nil
	}
	return best.In(loc), true, nil
}
