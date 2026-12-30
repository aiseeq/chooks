// Package unsentcheck — проверка конца хода: ответ пользователю говорит, что
// текст человеку не отправлен, а чат в этом ходе не открывали. Такой статус —
// утверждение без проверки
package unsentcheck

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/chooks/internal/tailscan"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/chooks/internal/claimcheck"
)

// claim — фраза о неотправленном тексте без существительного: «ещё не
// отправлено» (и заголовок списка в кавычках), «ты не отправил». Ищется во
// всём тексте. RE2 не знает \b для кириллицы: границы — не-буква или край
// текста
var claim = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:ещё|еще) не отправлено|(?:^|\P{L})ты (?:(?:ещё|еще) )?не отправил`)
})

// sendNegation — отрицание отправки: краткая форма «не отправлен(о)», первое
// лицо «не отправил(а)», «не ушёл/ушло». Полная форма причастия («набранный,
// но не отправленный текст») описывает, а не сообщает статус (ложная остановка
// 24.10), «не» внутри слова («ответ Ане отправлен») — не отрицание
var sendNegation = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|\P{L})(не (?:отправлен[оаы]?|отправил[аи]?|ушл[оаи]|ушёл|ушел))(?:\P{L}|$)`)
})

// textNoun — текст человеку: ответ, текст, черновик, сообщение, вопрос в
// падежных формах; глагол того же корня («провайдер ответил») — не текст
var textNoun = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|\P{L})((?:(?:ответ|текст|вопрос)(?:а|у|ом|е|ы|ов|ам|ами|ах)?|черновик(?:а|у|ом|е|и|ов|ам|ами|ах)?|сообщени(?:е|я|ю|ем|и|й|ям|ями|ях)))(?:\P{L}|$)`)
})

// clauseEnd — граница предложения: существительное за ней к отрицанию не
// относится («Счёт не отправлен. Ответ Ане ушёл»)
const clauseEnd = ".!?;\n"

// afterEnd — где кончается поиск существительного после отрицания: за запятой
// и тире идёт другое высказывание («Запрос не отправлен, поэтому ответа нет»).
// Двоеточие — не граница: за ним названо, что не ушло («Не отправлено: ответ
// Марии»). До отрицания запятая тоже не граница: «Ответ Ане, который я
// подготовил, пока не отправлен»
const afterEnd = clauseEnd + ",—–("

// question — «не отправлен ли …»: вопрос, а не статус
var question = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\s+ли(?:\P{L}|$)`) })

// nounReach — сколько знаков от отрицания до существительного в одном
// предложении: прежняя форма claim допускала 60 между ними
const nounReach = 60

// nounClaim — отрицание отправки и существительное текста в одном предложении
// в любом порядке («Не отправлен только текст Марии», «Ответ Маше пока не
// отправил»). Формы порядка слов по одной не ловились: «Не отправлен только
// текст …» не совпадало с формой «не отправлен текст». Технический приёмник
// после отрицания («не ушло в stderr») — не статус.
func nounClaim(text string) string {
	for _, loc := range sendNegation().FindAllStringSubmatchIndex(text, -1) {
		start, end := loc[2], loc[3]
		if techTarget().MatchString(text[end:]) || question().MatchString(text[end:]) {
			continue
		}
		before := lastRunes(text[strings.LastIndexAny(text[:start], clauseEnd)+1:start], nounReach)
		if found := textNoun().FindAllStringSubmatchIndex(before, -1); found != nil {
			last := found[len(found)-1]
			return before[last[2]:] + text[start:end]
		}
		after := text[end:]
		if i := strings.IndexAny(after, afterEnd); i >= 0 {
			after = after[:i]
		}
		after = firstRunes(after, nounReach)
		if found := textNoun().FindStringSubmatchIndex(after); found != nil {
			return text[start:end] + after[:found[3]]
		}
	}
	return ""
}

// lastRunes — последние n знаков строки
func lastRunes(s string, n int) string {
	r := []rune(s)
	return string(r[max(0, len(r)-n):])
}

// firstRunes — первые n знаков строки
func firstRunes(s string, n int) string {
	r := []rune(s)
	return string(r[:min(len(r), n)])
}

// chatCall — открывает ли команда Bash чат: вызов reddy (через обёртки,
// bash -c, переменную с путём), первое слово после флагов — history. Слова
// reddy и history в тексте правки, тикета или промпта — не вызов. Чтение
// кэша без сети (--offline) — не свежая проверка чата. `reddy sent` —
// всё, что пользователь отправил во все чаты, — засчитывается всегда, history
// — пока не включён sentOnly: history одного чата не видит отправленное
// другому адресату.
func chatCall(command string, sentOnly bool) bool {
	calls, err := shellcmd.Calls(command)
	var nested *shellcmd.NestedError
	if err != nil && !errors.As(err, &nested) {
		return false // shellcmd не разбирает только то, что отвергает и bash -n: такую команду оболочка не выполнила, чат не открывался
	}
	for i := range calls {
		call := &calls[i]
		if path.Base(call.Name) != "reddy" {
			continue
		}
		for j, arg := range call.Args {
			if arg != "" && arg[0] != '-' {
				if (arg == "sent" || arg == "history" && !sentOnly) && !offline(call.Args[j+1:]) {
					return true
				}
				break
			}
		}
	}
	return false
}

// offline — включён ли --offline в аргументах reddy history. Флаги — как у
// reddy (пакет flag): `-x` и `--x`, вперемешку с <чат>, действует последний,
// после `--` флагов нет, слово после --since — его значение. Негодное значение
// (`--offline=x`) reddy отвергает, и чат не открыт — тоже true. Флаг через
// переменную, массив или "$@" не виден: такой вызов засчитывается
func offline(args []string) bool {
	var on bool
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(args[i], "-"), "-"), "=")
		switch {
		case !strings.HasPrefix(args[i], "-"):
		case name == "since" && !hasValue:
			i++
		case name == "offline":
			parsed, err := strconv.ParseBool(value)
			if hasValue && err != nil {
				return true
			}
			on = !hasValue || parsed
		}
	}
	return on
}

// waitClaim — формы устаревших статусов; ищутся вне цитат:
// в кавычках они — пример или разбор самой фразы. claim ищется во всём
// тексте: «Ещё не отправлено»: … в кавычках — заголовок списка
// неотправленного (сухой прогон)
var waitClaim = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|\P{L})ты (?:(?:его|ему|ей|им|их) )?(?:(?:ещё|еще) )?не отправ(?:ил|лял)|(?:^|\P{L})(?:ждёт|ждет|ожидает) (?:(?:твоей|вашей) )?отправки`)
})

// Claim — первая фраза о неотправленном тексте в ответе, "" — её нет.
// Отрицание с существительным (nounClaim) ищется вне цитат, как waitClaim:
// «Теперь он ловит «Ответ Маше пока не отправил»» — разбор формы (ложная
// остановка 11.11 12:53)
func Claim(answer string) string {
	answer = codeSpan().ReplaceAllString(answer, " ")
	if found := firstClaim(claim(), answer); found != "" {
		return found
	}
	plain := unquote(answer)
	if found := firstClaim(waitClaim(), plain); found != "" {
		return found
	}
	return nounClaim(plain)
}

// codeSpan — текст в бэктиках: команда, шаблон или пример фразы, а не статус
// (ревизия хуков 11.11: «Хук ловит `ответ не отправлен`…»)
var codeSpan = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("`[^`\n]*`") })

// techTarget — после фразы назван технический приёмник (поток вывода, git,
// лог): «сообщение об ошибке не ушло в stderr» — про программу, не про текст
// человеку. Чат и мессенджер («не отправлен в Slack») сюда не входят
var techTarget = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^\p{L}*\s*(?:в|на)\s+(?:stderr|stdout|origin|remote|pipe|git|лог|журнал|файл)(?:\P{L}|$)`)
})

// firstClaim — первое совпадение re, за которым не назван технический приёмник
func firstClaim(re *regexp.Regexp, text string) string {
	for _, loc := range re.FindAllStringIndex(text, -1) {
		if !techTarget().MatchString(text[loc[1]:]) {
			return text[loc[0]:loc[1]]
		}
	}
	return ""
}

// quoted — цитата в «» или "" без вложенных кавычек и переноса строки
var quoted = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`«[^«»\n]*»|"[^"\n]*"`) })

// unquote убирает цитаты, вложенные — изнутри наружу: фраза в кавычках —
// разбор самих слов или пример, а не статус («письмо ждёт отправки» в
// середине цитаты)
func unquote(text string) string {
	for {
		next := quoted().ReplaceAllString(text, " ")
		if next == text {
			return text
		}
		text = next
	}
}

// Result — что хук отдаёт Claude Code
type Result struct {
	// Block — остановить конец хода, Reason — что агент прочтёт
	Block  bool
	Reason string
	// Claim — найденная фраза, "" — фразы нет и проверять нечего
	Claim string
	// Skip — почему проверка не делалась (для лога хука)
	Skip string
	// Sent — черновик ответа, совпавший с отправленным; nil — совпадения нет
	Sent *DraftMatch
	// Failure — сбой проверки (транскрипт, кэш Reddy): несделанная проверка
	// ход не держит, другая причина остановки остаётся в силе
	Failure error
}

// Event — вход Stop, нужный проверке
type Event struct {
	TranscriptPath string
	AgentID        string
	StopHookActive bool
	LastMessage    string
	// SentOnly — проверкой чата считается только `reddy sent` (настройка
	// tools.unsent_check.sent_only; переключается вместе с правилами chat и
	// write-as-user)
	SentOnly bool
	// LoadSent — отправленное пользователем за SentWindow до Now (кэш Reddy);
	// nil — сверки черновиков нет
	LoadSent func() ([]SentMessage, error)
	// Letters — файл памяти о показанных письмах (rememberLetters); пусто — первым
	// показом считается этот
	Letters string
	// Passed — тексты, прошедшие проверку до показа: о более ранних сообщениях агент уже
	// ответил там
	Passed   claimcheck.Passed
	Now      time.Time
	Location *time.Location
}

// Run проверяет конец хода. Повторный Stop после остановки
// (stop_hook_active) пропускается: подсказка уже была, а ложная фраза (письмо
// сессии, рассказ о механизме) иначе держала бы ход по кругу
func Run(event Event) Result {
	if event.AgentID != "" {
		return Result{Skip: "subagent"}
	}
	var errs []error
	drafts := Drafts(event.LastMessage)
	if len(drafts) > 0 {
		if err := rememberLetters(event.Letters, drafts, event.Now); err != nil {
			errs = append(errs, err)
		}
	}
	if event.StopHookActive {
		return Result{Skip: "stop hook active", Failure: errors.Join(errs...)}
	}
	result := Result{Claim: Claim(event.LastMessage)}
	var reasons []string
	if result.Claim != "" {
		checked, err := ChatOpened(event.TranscriptPath, event.SentOnly)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// `claude -p --no-session-persistence` (ночные шаги Сна) передаёт
			// путь, но транскрипт не пишет: проверять нечего, это не сбой
			result.Skip = "no transcript"
		case err != nil:
			errs = append(errs, err)
		case !checked:
			reasons = append(reasons, blockReason(result.Claim, event.SentOnly))
		}
	}
	if len(drafts) > 0 && event.LoadSent != nil {
		m, err := event.match(drafts)
		if err != nil {
			errs = append(errs, err)
		} else if m != nil {
			result.Sent = m
			reasons = append(reasons, sentReason(*m, event.Location)+" "+sentRepeat)
		}
	}
	// Обе причины — одной остановкой: повторный Stop пропускается
	if len(reasons) > 0 {
		if ask := claimcheck.GreenAsk(event.LastMessage); ask != "" {
			reasons = append(reasons, ask)
		}
		result.Block, result.Reason = true, strings.Join(reasons, "\n\n")
	}
	result.Failure = errors.Join(errs...)
	return result
}

// match — отправленное сообщение, на которое похож один из drafts; nil — такого нет
func (event Event) match(drafts []Text) (*DraftMatch, error) {
	sent, err := event.LoadSent()
	if err != nil {
		return nil, err
	}
	return event.matchIn(drafts, sent), nil
}

func (event Event) matchIn(drafts []Text, sent []SentMessage) *DraftMatch {
	for i := range drafts {
		drafts[i].Passed = event.Passed.At(drafts[i].To, drafts[i].Text)
	}
	if m, ok := MatchSent(drafts, sent, event.Now.Add(-SentWindow), SentThreshold); ok {
		return &m
	}
	return nil
}

// SentBefore — та же сверка до показа ответа: причина у каждого текста своя, а
// показанным он не запоминается
func SentBefore(event Event) ([]string, error) {
	drafts := Drafts(event.LastMessage)
	letters, memoryErr := readLetters(event.Letters, event.Now)
	addLetters(letters, drafts, event.Now)
	sent, err := event.LoadSent()
	if err != nil {
		return nil, errors.Join(memoryErr, err)
	}
	var reasons []string
	for i := range drafts {
		if m := event.matchIn(drafts[i:i+1], sent); m != nil {
			reasons = append(reasons, sentReason(*m, event.Location)+" Если это другое письмо или повтор нарочно, подтверди.")
		}
	}
	return reasons, memoryErr
}

func blockReason(phrase string, sentOnly bool) string {
	check := "`reddy sent` или `reddy history <чат>` не вызывались"
	open := "Вызови `reddy sent` (всё, что пользователь отправил, с первого показа черновика) или открой чат адресата (`reddy history <чат>`)"
	if sentOnly {
		check = "`reddy sent` не вызывался"
		open = "Вызови `reddy sent` (всё, что пользователь отправил, с первого показа черновика)"
	}
	return fmt.Sprintf("В ответе сказано, что текст человеку не отправлен («%s»), а отправленное в этом ходе не проверялось: %s либо вызывались только с --offline (кэш без сети). "+
		"%s, проверь, ушёл ли текст, и напиши статус по выводу. "+
		"Если фраза не про текст человеку в чате (письмо сессии, рассказ о механизме) — закончи ход как есть", phrase, check, open)
}

// ChatOpened — вызывался ли в текущем ходе Bash с `reddy … sent` или
// `reddy … history` (history — пока не sentOnly) без --offline. Ход —
// от конца предыдущего хода, последней реплики человека или запроса программы
// (`claude -p`, SDK: запись без origin); письмо сессии посреди активного хода
// чтение не сбрасывает. Начала хода нет и в предельном окне — смотрится всё окно
func ChatOpened(path string, sentOnly bool) (bool, error) {
	var checked bool
	err := tailscan.Scan(path, func(buf []byte) bool {
		var turnFound bool
		checked, turnFound = scanTurn(buf, sentOnly)
		return checked || turnFound
	})
	return checked, err
}

// scanTurn идёт по строкам с конца до начала хода
func scanTurn(buf []byte, sentOnly bool) (checked, turnFound bool) {
	lines := bytes.Split(buf, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		// Разбор JSON только у записей разговора: в хвосте мегабайты служебных
		// записей (api-request-blob)
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) && !bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"type":"attachment"`)) && !bytes.Contains(line, []byte(`"type":"system"`)) {
			continue
		}
		// Нечитаемая строка — обрезанная или дописываемая — без событий
		if events, err := transcript.NewParser().Parse(line); err == nil {
			if checked, turnFound := scanEvents(events, sentOnly); turnFound {
				return checked, true
			}
		}
	}
	return false, false
}

// scanEvents идёт по событиям одной записи с конца: вызов reddy history или
// начало хода
func scanEvents(events []transcript.Event, sentOnly bool) (checked, turnFound bool) {
	for j := len(events) - 1; j >= 0; j-- {
		event := &events[j]
		switch {
		case event.Sidechain:
		case event.Role == transcript.Note && event.Who == "system" && event.Subtype == "turn_duration":
			return false, true
		case event.Role == transcript.User || (event.Role == transcript.Note && event.Who == "prompt"):
			return false, true
		case event.Role == transcript.Peer && event.Queued:
			// Очередное письмо может прийти посреди активного хода. Если оно
			// начало новый ход, ниже встретится turn_duration предыдущего.
		case event.Role == transcript.Peer:
			return false, true
		case event.Role == transcript.Cmd && event.Who == "Bash" && chatCall(event.Text, sentOnly):
			return true, true
		}
	}
	return false, false
}
