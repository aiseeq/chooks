package textstyle

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Маркеры документа markdown (сводка встречи перед импортом в Google Doc):
// разметка в нём разрешена, зато ключ задачи без ссылки и относительная
// дата читателю документа ничего не скажут. Заменяют ручной чек-лист из
// grep в скилле meeting-summary (import.md, «Чек-лист перед импортом»)
var (
	// RelativeDate относительная дата: документ читают в другой день
	RelativeDate = Marker{
		Description: "относительная дата",
		Fix:         "число: '14.11', 'пт 14.11'",
		Find:        findRelativeDate,
	}
	// NotXButY оборот «не X, а Y» без запятой перед «не»: чек-лист сводки
	// ловил его отдельно от «X, а не Y»
	NotXButY = sync.OnceValue(func() Marker {
		return Marker{
			Description: "оборот 'не X, а Y'",
			Fix:         "утверждение прямо, противопоставление при нужде отдельным предложением",
			Find:        RegexpFinder(regexp.MustCompile(`(?i)` + wordBoundary + `(не\s+[^,.!?\n]{1,40},\s+а\s+\p{L}+)`)),
		}
	})
)

// UnlinkedKeyDescription — имя маркера ключа задачи вне ссылки
const UnlinkedKeyDescription = "ключ задачи без ссылки"

// UnlinkedKey ключ задачи вне ссылки markdown и вне URL: в документе его не
// открыть. prefixes — ключи проектов («PROJ»); пусто — любой ключ вида
// ABC-12 (тогда находкой будут и UTF-8, SHA-256). Каждый ключ строки —
// своя находка; за номером не буква и не цифра (PROJ-1a не ключ), дефис
// можно: ветка feature/PROJ-12-fix тоже ведёт к задаче
func UnlinkedKey(prefixes []string) Marker {
	project := `[A-Z][A-Z0-9]{1,9}`
	if len(prefixes) > 0 {
		quoted := make([]string, len(prefixes))
		for i, p := range prefixes {
			quoted[i] = regexp.QuoteMeta(p)
		}
		project = `(?:` + strings.Join(quoted, "|") + `)`
	}
	// «_» не граница: ключ в курсиве markdown (_KEY-1_) — тоже ключ
	key := regexp.MustCompile(`(?:^|[^\p{L}\p{N}-])(` + project + `-\d+)`)
	return Marker{
		Description: UnlinkedKeyDescription,
		Fix:         "ссылка markdown: '[KEY-12](https://…/browse/KEY-12)'",
		Find: func(line string) string {
			if keys := findUnlinkedKeys(key, line); len(keys) > 0 {
				return keys[0]
			}
			return ""
		},
		FindAll: func(line string) []string { return findUnlinkedKeys(key, line) },
	}
}

// Тире и кавычки документа — любой такой знак, как у чек-листа сводки: в
// markdown рядом с ними обычно разметка (**итог** — …, `api` — …, 10% — …),
// и маркеры хука, ждущие букву по обе стороны, их пропускают
var (
	DocEmDash = sync.OnceValue(func() Marker {
		return Marker{
			Description: EmDash().Description,
			Fix:         EmDash().Fix,
			Find:        RegexpFinder(regexp.MustCompile(`\S*[ \t]*—[ \t]*\S*`)),
		}
	})
	DocEnDash = sync.OnceValue(func() Marker {
		return Marker{
			Description: EnDash().Description,
			Fix:         EnDash().Fix,
			Find:        RegexpFinder(regexp.MustCompile(`\S*[ \t]*–[ \t]*\S*`)),
		}
	})
	// DocQuotes пара кавычек целиком, иначе одиночная кавычка
	DocQuotes = sync.OnceValue(func() Marker {
		return Marker{
			Description: TypographicQuotes().Description,
			Fix:         TypographicQuotes().Fix,
			Find:        RegexpFinder(regexp.MustCompile(`[«“„][^«»“”„\n]*[»”“]|[«»“”„]`)),
		}
	})
)

// DocMarkers маркеры документа: тире, кавычки, обороты противопоставления,
// десятичная запятая и маркеры документа. Markdown (заголовки, списки,
// ссылки, таблицы, выделение) не нарушение. Оборот «не X, а Y» один на все
// его формы («это не X, а Y», «не из X, а из Y»): одна находка на оборот.
// prefixes — как у UnlinkedKey
func DocMarkers(prefixes []string) []Marker {
	return []Marker{
		DocEmDash(), DocEnDash(), DocQuotes(), ButNot(), NotXButY(),
		DecimalComma(), UnlinkedKey(prefixes), RelativeDate,
	}
}

// CheckDoc проверяет документ markdown построчно
func CheckDoc(text string, prefixes []string) []Finding {
	return check(text, DocMarkers(prefixes))
}

var (
	// linkedPattern ссылка markdown целиком, ссылка по сноске ([x][ref]) и
	// её определение ([ref]: url): ключ внутри них открывается
	linkedPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\[[^\]\n]*\]\([^)\s]*\)|\[[^\]\n]*\]\[[^\]\n]*\]|^\s*\[[^\]\n]*\]:\s*\S+`)
	})
	// urlPattern голый URL: ключ внутри него тоже открывается
	urlPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`https?://\S+`) })
)

// findUnlinkedKeys ищет ключи задачи вне ссылок: ссылки и URL заменяются
// пробелами той же длины, чтобы ключ рядом со ссылкой не склеился с ней.
// Правая граница — проверкой знака после номера: в RE2 нет lookahead, а
// съеденный знак отнял бы левую границу у ключа сразу за ним. Знак после
// номера — из исходной строки: в PROJ-1https://… за номером буква, хотя URL
// уже заменён пробелами. Повтор ключа в строке — одна находка
func findUnlinkedKeys(key *regexp.Regexp, line string) []string {
	bare := blankURLs(linkedPattern().ReplaceAllStringFunc(line, blank))
	var keys []string
	for _, m := range key.FindAllStringSubmatchIndex(bare, -1) {
		next, _ := utf8.DecodeRuneInString(line[m[3]:])
		found := bare[m[2]:m[3]]
		if unicode.IsLetter(next) || unicode.IsNumber(next) || slices.Contains(keys, found) {
			continue
		}
		keys = append(keys, found)
	}
	return keys
}

// blank — пробелы на месте s той же длины
func blank(s string) string { return strings.Repeat(" ", len(s)) }

// blankURLs заменяет голые URL пробелами. Скобки считаются стеком слева
// направо, «)» без открытой не в счёт. URL, открытый внутри скобки,
// кончается на «)», которая закрывает её: в «(https://x/PROJ-2)PROJ-3» ключ за
// скобкой — не часть адреса, а в «(https://x/a(b)PROJ-12)» скобка «(b)» —
// часть адреса
func blankURLs(line string) string {
	var b strings.Builder
	depth, end := 0, 0
	for {
		m := urlPattern().FindStringIndex(line[end:])
		if m == nil {
			break
		}
		start := end + m[0]
		depth = parenDepth(depth, line[end:start])
		stop := start + urlEnd(line[start:end+m[1]], depth > 0)
		b.WriteString(line[end:start])
		b.WriteString(blank(line[start:stop]))
		end = stop
	}
	b.WriteString(line[end:])
	return b.String()
}

// parenDepth — число открытых скобок после s: «)» без открытой не в счёт
func parenDepth(depth int, s string) int {
	for i := range len(s) {
		switch {
		case s[i] == '(':
			depth++
		case s[i] == ')' && depth > 0:
			depth--
		}
	}
	return depth
}

// urlEnd — длина URL. Внутри скобки (enclosed) он кончается на «)», которая
// закрывает скобку, открытую до него; скобки самого адреса парные
func urlEnd(url string, enclosed bool) int {
	if !enclosed {
		return len(url)
	}
	inner := 0
	for i := range len(url) {
		switch url[i] {
		case '(':
			inner++
		case ')':
			if inner == 0 {
				return i
			}
			inner--
		}
	}
	return len(url)
}

// Числа и единицы срока: «через 2 недели», «3 дня назад», «ближайшие 2 недели»
const (
	relCount = `(?:два|две|три|четыре|пять|пару|несколько|полтора|полторы|\d+(?:-\d+)?)`
	relUnit  = `(?:недел|дн|день|месяц|год|лет|квартал)\p{L}*`
	// relPrep необязательный предлог перед «этой неделей», «следующим
	// месяцем»: находка — оборот целиком
	relPrep = `(?:(?:на|в|во|к|до|с|со|по)\s+)?`
)

// relativeForms — формы относительной даты, по ветке на форму
var relativeForms = sync.OnceValue(func() []string {
	return []string{
		`сегодня|завтра|вчера|послезавтра|позавчера`,
		`(?:сегодняшн|завтрашн|вчерашн)\p{L}+`,
		// «эта неделя», «на следующей неделе», «к следующей неделе», «до конца
		// прошлой недели» — в ячейке таблицы и с любым предлогом
		relPrep + `(?:эт(?:а|ой|у|ом)|следующ(?:ая|ей|ую|ем)|текущ(?:ая|ей|ую|ем)|прошл(?:ая|ой|ую|ом)|` +
			`будущ(?:ая|ей|ую|ем)|нынешн(?:яя|ей|юю|ем)|ближайш(?:ая|ей|ую))\s+недел(?:я|и|е|ю)`,
		// «на той неделе» — следующая или прошлая. «К концу той недели»,
		// «в течение той недели» после даты («релиз 16.11; к концу той недели»)
		// — отсылка к ней, «на той же неделе» — к уже сказанной: не находки
		`на\s+той\s+неделе`,
		// «в следующем месяце», «со следующего квартала», «в этом году»
		relPrep + `(?:эт(?:от|ом|ого)|следующ(?:ий|ем|его)|текущ(?:ий|ем|его)|прошл(?:ый|ом|ого)|` +
			`будущ(?:ий|ем|его)|нынешн(?:ий|ем|его)|ближайш(?:ий|ем|его))\s+(?:месяц|квартал|год)\p{L}*`,
		// «к концу недели», «в начале месяца», «до конца года»
		`(?:к|в|до)\s+(?:конц|начал)[уеа]\s+(?:недели|месяца|квартала|года)`,
		`на\s+днях|на\s+неделе`,
		`в\s+ближайш(?:ие\s+(?:дни|недели|месяцы)|ее\s+время)`,
		relCount + `\s+` + relUnit + `\s+назад|(?:неделю|месяц|год)\s+назад`,
		`ближайш\p{L}+\s+` + relCount + `\s+` + relUnit,
		`(?:в|на)\s+(?:эти|этих|следующие|следующих|ближайшие|ближайших|прошлые|прошлых)\s+выходн\p{L}+`,
	}
})

// spanForms — срок: «через неделю», «спустя 2 дня», «неделю спустя», «в
// течение недели». С «после» («через неделю после релиза») срок идёт от
// события, а не от дня встречи: не находка
var spanForms = sync.OnceValue(func() []string {
	return []string{
		`(?:через|спустя)\s+(?:неделю|день|месяц|полгода|год)`,
		`(?:через|спустя)\s+` + relCount + `\s+` + relUnit,
		`(?:` + relCount + `\s+` + relUnit + `|неделю|месяц|год)\s+спустя`,
		`в\s+течение\s+недели`,
	}
})

var (
	relativeWordPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `(` + strings.Join(relativeForms(), "|") + `)(?:[^\p{L}\p{N}]|$)`)
	})
	spanPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `(` + strings.Join(spanForms(), "|") + `)(?:[^\p{L}\p{N}]|$)`)
	})
	// eventAfter — после срока событие: «через неделю после релиза»
	eventAfter = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\s+после(?:[^\p{L}\p{N}]|$)`) })
	// weekendPattern «к выходным», «до выходных» — срок, он всегда
	// конкретный. «В выходные», «на выходных» без определителя — категория
	// дней («начисления в выходные», «просадку на выходных поймают алерты»):
	// не находки
	weekendPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `(к\s+выходным|до\s+выходных)(?:[^\p{L}\p{N}]|$)`)
	})
	// outputAfter — «выходным», «выходных» перед существительным из
	// короткого списка — прилагательное, не дни: «к выходным данным», «до
	// выходных полей». Список закрытый: другое слово после оборота («к
	// выходным клиентам отдадим», «к выходным дням», «к выходным нам») оборот
	// не оправдывает, это срок
	outputAfter = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)^\s+(?:данн(?:ым|ых)|параметр(?:ам|ов)|пол(?:ям|ей)|файл(?:ам|ов)|` +
			`ос(?:ям|ей)|значени(?:ям|й)|сигнал(?:ам|ов)|порт(?:ам|ов)|поток(?:ам|ов)|код(?:ам|ов)|канал(?:ам|ов))(?:[^\p{L}\p{N}]|$)`)
	})
	// genitiveWord — существительное в родительном после «среду», «год»:
	// «среда окружения» — окружение, «ближайший год выпуска» — признак, не
	// срок. Те же слова — именительный множественного («в среду сборки
	// падали»), поэтому у среды слово оправдывает оборот только в конце фразы
	// (genitiveEnd), а у года — только после «ближайший год» без предлога.
	// Остальные слова в родительном («на неделе моды») оборот не оправдывают:
	// лишняя находка смотрится глазами, а пропуск оставит дату в сводке
	genitiveWord = `(?:окружения|разработки|исполнения|выполнения|тестирования|сборки|выпуска|рождения|основания)`
	genitiveYear = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^\s+` + genitiveWord + `(?:[^\p{L}\p{N}]|$)`) })
	// genitiveEnd — за словом конец фразы: конец строки или знак препинания,
	// кроме дефиса («в среду сборки-релиза», «в среду сборки - упали» —
	// фраза идёт дальше)
	genitiveEnd = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^\s+` + genitiveWord + `\s*(?:[^\P{P}-]|$)`) })
	// verbBefore — перед оборотом глагол: «Упали в среду сборки.», «Упал в
	// среду сборки.», «Обновим в среду окружения, потом релиз», «Сделаю в
	// среду сборки», «Надо обновить в среду окружения.» — порядок слов
	// обратный, оборот — срок. Существительное с таким окончанием («Секрет в
	// среду окружения», «Сигнал в среду…») даёт лишнюю находку: она дешевле
	// пропуска срока. Окончания, частые у существительных, сужены: -ат только
	// после шипящей («держат», «решат», но не «сертификат»), -ю не после «и»,
	// «у», «ь», «ю» («версию», «переменную», «статью», «последнюю»), кроме
	// глаголов на -ирую, -зую («тестирую», «использую»)
	verbBefore = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\p{L}+(?:ли|ем|им|ут|ют|ит|ет|ла|ло|[аеёиоуыя]л|ят|[жшчщ]ат|` +
			`[аеоялнр]ю|(?:ир|з)ую|ть|ти|чь|ться|тись|чься)\s+$`)
	})
	// nearestYear — «ближайший год» в именительном без предлога
	nearestYear = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^ближайший\s+год$`) })
	// elidedWeek «на следующей», «на прошлой» без «неделе» после уже
	// названной недели: «на этой неделе тесты, на следующей релиз»
	elidedWeek = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `(на\s+(?:следующей|прошлой))(?:[^\p{L}\p{N}]|$)`)
	})
	// weekWord — «неделя» с начала слова: «понедельник» не неделя
	weekWord = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])недел`) })
	// everyWeek — «раз в неделю», «раз в пять недель», «раз в несколько
	// недель», «каждую неделю», «каждые две недели», «каждую вторую неделю»
	// перед словом недели: повтор, не неделя
	everyWeek = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:раз\s+в|кажд\p{L}*)(?:\s+(?:две|три|четыре|пять|шесть|пару|полторы|несколько|` +
			`втор(?:ую|ой|ые)|треть(?:ю|ей|и)|\d+))?\s*$`)
	})
	// byWeeks — «по неделям»: разбивка, не неделя. «По неделе 16.11» —
	// неделя названа
	byWeeks = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `по\s+неделям(?:[^\p{L}\p{N}]|$)`)
	})
	// ownNoun — своё существительное после «на следующей», «на прошлой»
	ownNoun = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)^\s+(?:неделе|встрече|итерации|строке|странице|версии|планёрке|планерке|задаче|` +
			`стадии|фазе|ступени|сессии|синхронизации|проверке|ретроспективе|демонстрации|ретро)(?:[^\p{L}\p{N}]|$)`)
	})
	// unitAfter — за числом с точкой или диапазоном от него единица в любой
	// форме: «1.5 часа», «2.5%», «1.5-2 часа», «1.5 - 2 дня», «3.5
	// человека» — не дата. Только у одной цифры после точки: «14.11»,
	// «05.11», «1.10» — дата и перед единицей («14.11 неделя релиза», «14.11
	// - 2 часа на ревью» — дата и срок работы), а две цифры не месяца («1.25
	// часа», «13.00») датой не считает уже dateHead. Формы перечислены:
	// «час\p{L}*» взял бы «часть», «раз\p{L}*» — «разбор»
	unitAfter = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)^[ \t,]*(?:с\s+)?\d{1,2}\.\d(?:\s*[-–]\s*\d+(?:\.\d+)?)?\s*(?:%|` +
			unitWord + `(?:[^\p{L}\p{N}]|$))`)
	})
	// weekdayPattern день недели с предлогом, полным именем или сокращением
	// (пн, вт). Без предлога день в сводке — расписание («понедельник и
	// четверг, 15:00»), «по четвергам» — повтор: не находки. «Среда» — только
	// в формах дня («в среду», «к среде», «до среды»): «среда», «в среде» в
	// тексте обычно окружение, а с «этот», «следующий» («в следующую среду»)
	// — день. «Выходные» — только с «эти», «следующие»: «начисления в
	// выходные» — категория дней
	weekdayPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary +
			`((?:в|во|к|ко|до|с|со|по|после|на)\s+(?:` + weekdayWhich + `\s+)?(?:понедельник\p{L}*|вторник\p{L}*|четверг\p{L}*|пятниц\p{L}*|` +
			`суббот\p{L}*|воскресень\p{L}*)|(?:в|на)\s+среду|к\s+среде|(?:до|с|со|после)\s+среды|(?:в|к|до|с|со|после|на)\s+` + weekdayWhich + `\s+(?:среду|среде|среды)|` +
			`(?:в|во|к|ко|до|с|со|по|после|на)\s+(?:пн|вт|ср|чт|пт|сб|вс))(?:[^\p{L}\p{N}]|$)`)
	})
	// weekdayRange «с понедельника по пятницу», «с пн до пт» — будни
	// целиком, устойчивое имя рабочей недели в расписании, как «в
	// выходные»: не находка. Другие пары дней («со среды по пятницу», «с
	// понедельника по воскресенье») — отрезок конкретной недели («в отпуске
	// со среды по пятницу»), как и будни с определителем («со следующего
	// понедельника по пятницу»): находки
	weekdayRange = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)` + wordBoundary + `с\s+(?:понедельник\p{L}*|пн)\s+(?:по|до)\s+(?:пятниц\p{L}*|пт)(?:[^\p{L}\p{N}]|$)`)
	})
	// weekdayDated — после дня недели дата: «в пятницу 14.11», «в пятницу,
	// 14.11», «в среду 9 декабря». Число без даты («3 задачи», «11:00») и дата
	// с «с» («в понедельник, с 20 сентября начинает» — другой срок) — нет.
	// Дата в скобках («в пятницу (20.11)») — пояснение к обороту, как у
	// periodDated: оборот остаётся находкой (решение пользователя 16.11)
	weekdayDated = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[ \t,]*` + dateHead) })
	// periodDated — после оборота дата через пробел: «в конце недели 16 -
	// 20.11», «на неделе с 09.11». Дата в скобках или после запятой у
	// оборота — пояснение, оборот остаётся находкой, как в чек-листе
	// meeting-summary («на этой неделе (02.11 - 08.11)», «завтра (17.11)»;
	// решение пользователя 16.11)
	periodDated = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\s+(?:с\s+)?` + dateHead) })
)

// unitWord — единица после числа: время, деньги, объём, люди, разы
const unitWord = `(?:час(?:а|ов|ам|ами|ах|ик|ика|иков)?|ч|сутки|суток|день|дня|дней|дням|дн|недел(?:я|и|ь|ю|е|ям)|` +
	`месяц(?:а|ев)?|мин(?:ута|уты|уту|ут)?|сек(?:унда|унды|унду|унд)?|млн|млрд|тыс(?:яча|ячи|яч)?|[гмк]б|[gmk]b|` +
	`человек(?:а)?|чел|человеко-\p{L}+|sp|k|раза?)`

// dateHead — начало даты: «14.11», «14.1», «16 - 20.11», «9 декабря»,
// «2026-11-20». После точки — месяц 1–12, за ним не цифра: время «13.00»,
// «10.30» — не дата. Число с единицей («1.5 часа») отсекает unitAfter
const dateHead = `(?:\d{4}-\d{2}-\d{2}|(?:\d{1,2}\s*[-–]\s*)?\d{1,2}(?:\.(?:0?[1-9]|1[0-2])(?:[^\p{N}]|$)|` +
	`\s+(?:январ|феврал|март|апрел|ма|июн|июл|август|сентябр|октябр|ноябр|декабр)[яа](?:[^\p{L}\p{N}]|$)))`

// weekdayWhich — «этот», «следующий» перед днём недели во всех нужных формах
const weekdayWhich = `(?:этот|эту|этого|этой|этому|следующий|следующую|следующего|следующей|следующему|` +
	`прошлый|прошлую|прошлого|прошлой|прошлому|ближайший|ближайшую|ближайшего|ближайшей|ближайшему)`

// findRelativeDate ищет относительную дату, одну на строку: самый левый
// оборот. Оборот с датой после него («в пятницу 14.11», «в конце недели 16 -
// 20.11») — не находка
func findRelativeDate(line string) string {
	days := weekdayRange().ReplaceAllStringFunc(line, blank)
	turn, at := "", len(line)
	for _, c := range []struct {
		pattern, dated *regexp.Regexp
		text           string
		excused        func(before, turn, rest string) bool
	}{
		{relativeWordPattern(), periodDated(), line, func(_, turn, rest string) bool {
			return nearestYear().MatchString(turn) && genitiveYear().MatchString(rest)
		}},
		{spanPattern(), periodDated(), line, func(_, _, rest string) bool { return eventAfter().MatchString(rest) }},
		{weekendPattern(), periodDated(), line, func(_, _, rest string) bool { return outputAfter().MatchString(rest) }},
		{elidedWeek(), periodDated(), line, func(before, _, rest string) bool {
			return !weekNamed(before) || ownNoun().MatchString(rest)
		}},
		{weekdayPattern(), weekdayDated(), days, func(before, day, rest string) bool {
			return strings.HasSuffix(day, "ам") || strings.HasSuffix(day, "ям") ||
				lastWordIs(day, "сред") && genitiveEnd().MatchString(rest) && !verbBefore().MatchString(before)
		}},
	} {
		if found, start := firstUndated(c.pattern, c.dated, c.text, c.excused); start < at {
			turn, at = found, start
		}
	}
	return turn
}

// weekNamed — в тексте до оборота названа неделя: слово с «недел» не после
// «раз в», «каждую» (everyWeek) и не «по неделям» (byWeeks)
func weekNamed(before string) bool {
	before = byWeeks().ReplaceAllStringFunc(before, blank)
	for _, m := range weekWord().FindAllStringIndex(before, -1) {
		if !everyWeek().MatchString(before[:m[0]]) {
			return true
		}
	}
	return false
}

// lastWordIs — последнее слово оборота начинается со stem: «ближайший год»,
// «в среду»
func lastWordIs(turn, stem string) bool {
	words := strings.Fields(strings.ToLower(turn))
	return strings.HasPrefix(words[len(words)-1], stem)
}

// firstUndated — первый оборот группы 1 pattern и его начало, после
// которого нет даты по dated и который excused не оправдывает по тексту до
// оборота, самому обороту и остатку строки. Нет такого — "" и len(line)
func firstUndated(pattern, dated *regexp.Regexp, line string, excused func(before, turn, rest string) bool) (string, int) {
	for _, loc := range pattern.FindAllStringSubmatchIndex(line, -1) {
		before, turn, rest := line[:loc[2]], line[loc[2]:loc[3]], line[loc[3]:]
		if !(dated.MatchString(rest) && !unitAfter().MatchString(rest)) && !excused(before, turn, rest) {
			return turn, loc[2]
		}
	}
	return "", len(line)
}
