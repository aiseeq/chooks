package unsentcheck

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// fullName — имя и фамилия, каждое с заглавной буквы: «Мария Петрова»,
// «Anna Li». Группа и бот так названы редко, их слова — в serviceWords
var fullName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(\p{Lu}\p{Ll}+) (\p{Lu}\p{Ll}+)$`)
})

// serviceWords — слова из названий групп и ботов
var serviceWords = []string{"bot", "support", "chat", "team", "group", "channel", "dev", "test", "office", "news",
	"бот", "поддержка", "чат", "команда", "группа", "канал", "офис", "новости", "отдел", "проект"}

// patronymic — отчество латиницей; фамилии на «-евич» тоже подходят, и это сомнение
var patronymic = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:[oe]vi?ch|[oei]vna|ichna)$`) })

// isOtherPerson — чат chat личный и принадлежит не адресату to. Вид чата reddy sent
// не отдаёт, поэтому да — только когда и адресат, и чат названы именем и фамилией, а
// фамилии явно разные. Сомнение — нет: черновик сверяют как раньше
func isOtherPerson(to, chat string) bool {
	person, ok := personOf(to)
	if !ok {
		return false
	}
	owner, ok := personOf(chat)
	if !ok || isService(chat) {
		return false
	}
	// «Иван Алексеевич» и «Иван Петров» — может быть, один человек
	if isAlike(person[0], owner[0]) && (patronymic().MatchString(person[1]) || patronymic().MatchString(owner[1])) {
		return false
	}
	// Фамилия бывает и первой
	return !isAlike(person[1], owner[1]) && !isAlike(person[1], owner[0]) && !isAlike(person[0], owner[1])
}

// isService — в названии чата есть служебное слово, в том числе в пояснении: «Мария
// Петрова (группа)»
func isService(chat string) bool {
	words := strings.Fields(nonWord().ReplaceAllString(strings.ToLower(chat), " "))
	return slices.ContainsFunc(words, func(w string) bool { return slices.Contains(serviceWords, w) })
}

// personOf — имя и фамилия латиницей; пояснение после запятой, скобки и черты — не
// часть имени: «Мария Петрова, личный чат», «Maria Petrova | отпуск»
func personOf(name string) ([2]string, bool) {
	if i := strings.IndexAny(name, ",(|*"); i >= 0 {
		name = name[:i]
	}
	m := fullName().FindStringSubmatch(strings.TrimSpace(strings.Join(strings.Fields(name), " ")))
	if m == nil || isService(m[0]) {
		return [2]string{}, false
	}
	return [2]string{latin(m[1]), latin(m[2])}, true
}

// isAlike — одно имя в разной записи: «Алексеевич» — «Alekseevich», «Зелёный» —
// «Zeleny»: правок не больше трети длины
func isAlike(a, b string) bool {
	return distance(a, b)*3 <= max(len(a), len(b))
}

var latinLetters = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e", 'ж': "zh", 'з': "z", 'и': "i", 'й': "y",
	'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f",
	'х': "kh", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

func latin(name string) string {
	var b strings.Builder
	for _, r := range name {
		r = unicode.ToLower(r)
		if s, ok := latinLetters[r]; ok {
			b.WriteString(s)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// distance — расстояние Левенштейна
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := diagonal
			if a[i] != b[j] {
				cost++
			}
			diagonal = row[j+1]
			row[j+1] = min(cost, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(b)]
}
