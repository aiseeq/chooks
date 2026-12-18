package understandcheck

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/chooks/internal/core"
)

// Kind — какое действие уносит слово пользователя дальше
type Kind string

// Виды действий, на которых стоит проверка (исследование лида 02.11, отчёт
// ive/report.md §7: все пойманные ошибки — там, где слово уходит другим или
// в правило)
const (
	KindSend  Kind = "send"  // SendMessage: письмо другой сессии или агенту
	KindAgent Kind = "agent" // Agent: бриф суб-агенту
	KindRule  Kind = "rule"  // Edit, Write или правка из Bash файла инструкций
	// KindReply — ответ пользователю с пересказом и планом: хук его не видит,
	// вид нужен разбору исторических случаев, где ошибка была в ответе
	KindReply Kind = "reply"
)

// Title — название вида для судьи
func (k Kind) Title() string {
	switch k {
	case KindSend:
		return "письмо другой сессии (SendMessage)"
	case KindAgent:
		return "задание суб-агенту (Agent)"
	case KindRule:
		return "правка файла инструкций агентов"
	case KindReply:
		return "ответ пользователю: как агент понял реплику и что делает"
	}
	return string(k)
}

// Case — действие агента в ходе после реплики пользователя и то, что было
// после: следующая реплика пользователя нужна разметке сухого прогона
type Case struct {
	ID      string    `json:"id"`
	Session string    `json:"session"`
	Name    string    `json:"name,omitempty"`
	Time    time.Time `json:"ts"`
	Kind    Kind      `json:"kind"`
	Tool    string    `json:"tool"`
	// File — файл инструкций у KindRule
	File string `json:"file,omitempty"`
	// Human — реплика пользователя, начавшая ход; HumanAt — её время
	Human   string    `json:"human"`
	HumanAt time.Time `json:"human_at"`
	// Prev — последний текст агента до реплики: на него отвечал пользователь
	Prev   string `json:"prev"`
	Action string `json:"action"`
	// Next — следующая реплика пользователя в сессии после действия, NextAt — её время
	Next   string    `json:"next,omitempty"`
	NextAt time.Time `json:"next_at,omitzero"`
}

// instructionFile — путь к файлу инструкций агентов: CLAUDE.md, AGENTS.md,
// скиллы, правила, память проектов, журнал решений, промпты Сна, настройки и
// хуки Claude Code
var instructionFile = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|/)(?:CLAUDE\.md|AGENTS\.md|SKILL\.md)$|/\.claude/(?:skills|rules|agents|hooks|improve/prompts)/|/\.claude/projects/[^/]+/memory/|/\.claude/(?:decisions\.md|settings(?:\.local)?\.json)$|/\.claude/codex/(?:frag|manifest)/|/\.claude/codex/constitution\.md$|/\.config/(?:chooks/config\.yaml|models/approved|cl(?:/|$))`)
})

// IsInstructionFile — путь ведёт к файлу инструкций агентов
func IsInstructionFile(path string) bool {
	return instructionFile().MatchString(filepath.Clean(path))
}

// bashPath — путь к файлу инструкций в команде Bash; переменная в пути
// ($HOME, ${D}) — его часть
var bashPath = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`[~$\w{}./-]*(?:CLAUDE\.md|AGENTS\.md|SKILL\.md|\.claude/(?:skills|rules|agents|hooks|improve/prompts)/[\w./-]+|\.claude/projects/[^/\s]+/memory/[\w./-]+|\.claude/decisions\.md|\.claude/settings(?:\.local)?\.json|\.claude/codex/(?:frag|manifest)/[\w./-]+|\.claude/codex/constitution\.md|\.config/chooks/config\.yaml|\.config/models/approved|\.config/cl/[\w./-]+)`)
})

// bashEditor — команда правит файлы, названные в ней: sub из akit, sed -i,
// perl -i, tee. Ищется в тексте, и слово в кавычках тоже срабатывает: это один
// лишний вызов судьи. Исключения по разбору оболочки пробовались и сняты (тикет
// understand-bash-editor-quoted, aa76883, 93aa24c): пропускали настоящие правки,
// а на 132 случаях за 7 дней не сработали ни разу. Имя редактора — и в
// кавычках, после пути, \, = и обратного апострофа (bash -c "sub …", ~/bin/sub,
// E=sub); флаг -i и --in-place у sed и perl — в любом месте до конца простой
// команды: строка в кавычках и перенос через \ её не кончают, -i внутри
// кавычек не флаг (тикет understand-bash-editor-missed-forms). Лишнее
// срабатывание стоит вызова судьи, и только когда в команде назван файл
// инструкций
var bashEditor = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[\s;&|(\x60'"\\/=])(?:sub|tee)(?:[\s;'"\x60]|$)|(?:\b|\\n)(?:sed|perl)\b(?:'[^']*'|"[^"]*"|\\\n|[^|;&\n'"])*\s(?:-\w*i|--in-place)`)
})

// bashRedirect — перенаправление вывода в файл инструкций
var bashRedirect = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`>{1,2}\s*["']?(` + bashPath().String() + `)`) })

func warnBashError(stderr io.Writer, err error) {
	if err == nil || stderr == nil {
		return
	}
	logger, logErr := core.NewLoggerTo(core.DefaultLoggerConfig(), stderr)
	if logErr == nil {
		// Вывод по умолчанию — stderr запроса: файла нет, Close ничего не закрывает
		defer logger.Close()
		logger.Warn("не удалось разобрать команду Bash для поиска правки инструкции", "error", err)
	}
}

func bashRuleFileForHome(command, home string) (string, error) {
	file, ok, err := parsedBashRuleFile(command, home)
	if err != nil {
		return textBashRuleFile(command), err
	}
	if ok {
		if file != "" {
			if text := textBashRuleFile(command); text != "" {
				return text, nil
			}
		}
		return file, nil
	}
	return textBashRuleFile(command), nil
}

// parsedBashRuleFile ищет видимую запись в командах оболочки. false означает,
// что разбор не дал надёжного ответа и нужен прежний консервативный поиск.
func parsedBashRuleFile(command, home string) (string, bool, error) {
	calls, err := shellcmd.Calls(command)
	if err != nil {
		return "", false, fmt.Errorf("разбор команды оболочки: %w", err)
	}
	if opaqueShellWrite(command, calls) {
		return "", false, nil
	}
	cwd := ""
	for i := range calls {
		call := &calls[i]
		if file := massEdit(calls, i, cwd, home); file != "" {
			return file, true, nil
		}
		if call.Name == "cd" {
			next := ""
			for _, arg := range call.Args {
				if !strings.HasPrefix(arg, "-") {
					// второй cd считается от первого: cd ~/.claude && cd rules
					next = shellAbs(arg, cwd, home)
					break
				}
			}
			cwd = next
			continue
		}
		if call.Name == "git" {
			if file := gitRuleWrite(*call, cwd, home); file != "" {
				return file, true, nil
			}
		}
		if file := shellWrite(*call, cwd, home); file != "" {
			return file, true, nil
		}
	}
	if textBashRuleFile(command) != "" && !knownReadOnlyShellCommand(calls) {
		return "", false, nil
	}
	return "", true, nil
}

// knownReadOnlyShellCommand подавляет старый текстовый поиск только для
// однозначного чтения: иначе он принимает слово grep за имя редактора.
func knownReadOnlyShellCommand(calls []shellcmd.Call) bool {
	if len(calls) == 0 {
		return false
	}
	seen := false
	for i := range calls {
		call := &calls[i]
		if len(call.Via) != 0 || (call.Name != "cat" && call.Name != "grep" && call.Name != "head" && call.Name != "tail" && call.Name != "tee") {
			return false
		}
		// путь из переменной ("$F") разбор не видит: куда пишут tee и >,
		// неизвестно, решает прежний текстовый поиск
		if hasExpansion(call.Args) || redirectExpands(call.Redirs) {
			return false
		}
		if call.Name == "grep" || call.Name == "tee" {
			seen = true
		}
	}
	return seen
}

// massEdit цель массовой правки, когда файлы находит сама команда: find или
// fd с -exec редактора (find ~/.claude/rules -exec sed -i … {} \;) и
// редактор под xargs (grep -rl x ~/.claude/rules | xargs sed -i …). Цель —
// каталог поиска или файл инструкций в словах поиска (find . -name CLAUDE.md)
func massEdit(calls []shellcmd.Call, index int, cwd, home string) string {
	c := calls[index]
	var search []string
	switch {
	case c.Name == "find" || c.Name == "fd" || c.Name == "fdfind":
		exec := -1
		for i, a := range c.Args {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-x", "-X", "--exec", "--exec-batch":
				exec = i
			}
			if exec >= 0 {
				break
			}
		}
		if exec < 0 || !editsInPlace(c.Args[exec+1:]) {
			return ""
		}
		search = c.Args[:exec]
	case slices.Contains(c.Via, "xargs") && editsInPlace(append([]string{c.Name}, c.Args...)):
		for i := range calls[:index] {
			prev := &calls[i]
			search = append(search, prev.Args...)
		}
	default:
		return ""
	}
	for _, w := range search {
		if strings.HasPrefix(w, "-") {
			continue
		}
		if isRulePath(w, cwd, home) || isRulePath(filepath.Join(w, "x"), cwd, home) {
			return shellAbs(w, cwd, home)
		}
	}
	return ""
}

// editsInPlace слова команды правят файлы на месте: sed -i, perl -i, sub,
// tee, sponge
func editsInPlace(words []string) bool {
	editor, inplace := false, false
	for _, w := range words {
		switch filepath.Base(w) {
		case "sub", "tee", "sponge":
			return true
		case "sed", "perl", "ruby":
			editor = true
		}
		if strings.HasPrefix(w, "-i") || strings.HasPrefix(w, "-pi") || strings.HasPrefix(w, "--in-place") {
			inplace = true
		}
	}
	return editor && inplace
}

func hasExpansion(words []string) bool {
	for _, w := range words {
		if strings.ContainsAny(w, "$`") {
			return true
		}
	}
	return false
}

func redirectExpands(redirs []shellcmd.Redir) bool {
	for _, r := range redirs {
		if strings.ContainsAny(r.Target, "$`") {
			return true
		}
	}
	return false
}

func textBashRuleFile(command string) string {
	if m := bashRedirect().FindStringSubmatch(command); m != nil {
		return m[1]
	}
	if bashEditor().MatchString(command) {
		// последний путь — файл правки: первые бывают каталогом в cd
		if all := bashPath().FindAllString(command, -1); len(all) > 0 {
			return all[len(all)-1]
		}
	}
	return ""
}

func shellAbs(file, cwd, home string) string {
	file = strings.Trim(strings.TrimSpace(file), "\"'")
	if strings.HasPrefix(file, "~/") {
		if home != "" {
			return filepath.Clean(filepath.Join(home, file[2:]))
		}
		return file
	}
	if filepath.IsAbs(file) {
		return filepath.Clean(file)
	}
	if cwd != "" {
		return filepath.Clean(filepath.Join(cwd, file))
	}
	return file
}

func isRulePath(file, cwd, home string) bool {
	path := shellAbs(file, cwd, home)
	if !filepath.IsAbs(path) {
		// .claude/rules/x.md от неизвестного каталога: шаблоны путей
		// инструкций ждут / перед .claude
		path = "/" + path
	}
	return IsInstructionFile(path)
}

func shellWrite(c shellcmd.Call, cwd, home string) string {
	if file := redirectRuleWrite(c.Redirs, cwd, home); file != "" {
		return file
	}
	args := make([]string, 0, len(c.Args))
	for _, arg := range c.Args {
		if !strings.HasPrefix(arg, "-") {
			args = append(args, arg)
		}
	}
	candidates := shellWriteCandidates(c, args, cwd, home)
	for _, file := range candidates {
		if isRulePath(file, cwd, home) {
			return shellAbs(file, cwd, home)
		}
	}
	return ""
}

func redirectRuleWrite(redirs []shellcmd.Redir, cwd, home string) string {
	for _, redir := range redirs {
		switch redir.Op {
		case ">", ">>", ">|", "&>", "&>>", ">&":
			// 2>&1, >&- — дескриптор, не файл
			if strings.Trim(redir.Target, "0123456789-") == "" {
				continue
			}
			if isRulePath(redir.Target, cwd, home) {
				return shellAbs(redir.Target, cwd, home)
			}
		}
	}
	return ""
}

func shellWriteCandidates(c shellcmd.Call, args []string, cwd, home string) []string {
	var candidates []string
	switch c.Name {
	case "cp", "mv", "install", "ln":
		candidates = copyTargets(c.Args, args, cwd, home)
	case "tee", "sponge":
		candidates = args
	case "sub":
		if len(args) > 2 {
			candidates = args[2:]
		}
	case "sed", "perl":
		if inplaceArg(c.Args, c.Name) && len(args) > 0 {
			candidates = args[1:]
		}
	case "python", "python2", "python3", "pypy", "node", "nodejs":
		candidates = scriptedWrites(c.Args, c.Redirs)
	}
	return candidates
}

func inplaceArg(args []string, name string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-i") || strings.HasPrefix(arg, "--in-place") || (name == "perl" && strings.HasPrefix(arg, "-pi")) {
			return true
		}
	}
	return false
}

var scriptWrite = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:open\s*\(\s*[r]?['"]([^'"]+)['"]\s*,\s*['"][wax+])|Path\s*\(\s*['"]([^'"]+)['"]\s*\)\s*\.write_text\s*\(|writeFile(?:Sync)?\s*\(\s*['"]([^'"]+)['"]`)
})

func scriptedWrites(args []string, redirs []shellcmd.Redir) []string {
	var joined strings.Builder
	joined.WriteString(strings.Join(args, " "))
	for _, redir := range redirs {
		if redir.Op == "<<" || redir.Op == "<<-" {
			joined.WriteString("\n" + redir.Body)
		}
	}
	script := joined.String()
	aliases := make(map[string]string)
	for _, m := range scriptPathAlias().FindAllStringSubmatch(script, -1) {
		aliases[m[1]] = m[2]
	}
	var files []string
	for _, m := range scriptWrite().FindAllStringSubmatch(script, -1) {
		for _, g := range m[1:] {
			if g != "" {
				files = append(files, g)
				break
			}
		}
	}
	for _, m := range scriptVariableWrite().FindAllStringSubmatch(script, -1) {
		for _, name := range m[1:] {
			if file := aliases[name]; file != "" {
				files = append(files, file)
			}
		}
	}
	// путь собран в скрипте (expanduser, Path.home()/…, f-строка, shutil,
	// os.replace): запись видна, цель нет — любой путь инструкций в тексте
	// скрипта считается её целью; лишний вызов судьи дешевле пропуска
	if scriptWriteMarker().MatchString(script) {
		// путь — целая строка в кавычках или отдельный аргумент (sys.argv):
		// «CLAUDE.md» в прозе внутри строки скрипта не цель
		for _, m := range scriptQuotedPath().FindAllStringSubmatch(script, -1) {
			files = append(files, m[1])
		}
		files = append(files, args...)
		for _, m := range scriptJoinedPath().FindAllStringSubmatch(script, -1) {
			files = append(files, "~/.claude/"+m[1]+"/x")
		}
	}
	return files
}

// scriptWriteMarker признак записи в файл в скрипте python или node
var scriptWriteMarker = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`['"](?:[wax]|r\+)[bt+]*['"]|mode\s*=|\.write_(?:text|bytes)\s*\(|writeFile|appendFile|shutil\.(?:copy|move)|os\.(?:replace|rename)\s*\(`)
})

// scriptQuotedPath строковый литерал целиком из пути инструкций
var scriptQuotedPath = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`['"](` + bashPath().String() + `)['"]`) })

// scriptJoinedPath путь инструкций по частям: Path.home()/'.claude'/'rules',
// os.path.join(home, '.claude', 'skills')
var scriptJoinedPath = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`['"]\.claude['"]\s*[/,]\s*['"](skills|rules|agents|hooks)['"]`)
})

var scriptPathAlias = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^\s*([A-Za-z_]\w*)\s*=\s*['"]([^'"]+)['"]`) })
var scriptVariableWrite = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:open\s*\(\s*([A-Za-z_]\w*)\s*,\s*['"][wax+])|Path\s*\(\s*([A-Za-z_]\w*)\s*\)\s*\.write_text\s*\(`)
})

func gitRuleWrite(c shellcmd.Call, cwd, home string) string {
	args := c.Args
	gitDir := cwd
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-C" {
			gitDir = shellAbs(args[i+1], cwd, home)
			i++
		}
	}
	sep := -1
	verb := ""
	for i, arg := range args {
		if arg == "--" {
			sep = i
			break
		}
		if arg == "checkout" || arg == "restore" {
			verb = arg
		}
	}
	if sep >= 0 && verb != "" {
		return rulePathInArgs(args[sep+1:], gitDir, home)
	}
	if sep < 0 {
		for i, arg := range args {
			// git checkout HEAD~1 CLAUDE.md: без -- ревизия и пути вперемешку,
			// ревизия на файл инструкций не похожа
			if arg == "restore" || arg == "checkout" {
				return rulePathInArgs(args[i+1:], gitDir, home)
			}
		}
	}
	return ""
}

// copyTargets пути, в которые пишут cp, mv, install, ln: последний операнд,
// а если это каталог инструкций (cp x.md ~/.claude/rules/, -t DIR,
// --target-directory=DIR) — файлы в нём. CLAUDE.md, скопированный в /tmp,
// правкой не считается: каталог-цель сам не из инструкций
func copyTargets(all, operands []string, cwd, home string) []string {
	dir := ""
	for i, a := range all {
		switch {
		case a == "-t" && i+1 < len(all):
			dir = all[i+1]
		case strings.HasPrefix(a, "--target-directory="):
			dir = strings.TrimPrefix(a, "--target-directory=")
		}
	}
	sources := operands
	if dir == "" {
		if len(operands) < 2 {
			return nil
		}
		dir = operands[len(operands)-1]
		sources = operands[:len(operands)-1]
	}
	targets := []string{dir}
	if !isRulePath(filepath.Join(dir, "x"), cwd, home) {
		return targets
	}
	for _, src := range sources {
		if src == dir {
			continue
		}
		targets = append(targets, filepath.Join(dir, filepath.Base(src)))
	}
	return targets
}

func rulePathInArgs(args []string, cwd, home string) string {
	for _, path := range args {
		if isRulePath(path, cwd, home) {
			return shellAbs(path, cwd, home)
		}
	}
	return ""
}

var opaqueWrite = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[;&|]\s*)(?:eval|exec)\b|\|\s*(?:ba|z|k)?sh\b|\$\{?\w+\}?/[^\s;&|]*`)
})

func opaqueShellWrite(command string, calls []shellcmd.Call) bool {
	if opaqueWrite().MatchString(command) {
		return true
	}
	for i := range calls {
		c := &calls[i]
		if c.Name == "" || c.Offset < 0 {
			return true
		}
	}
	return false
}

// Collector собирает случаи из событий одного транскрипта по порядку
type Collector struct {
	Session, Name string
	Home          string
	Stderr        io.Writer
	cases         []Case
	// open — случаи хода, ждущие следующей реплики пользователя
	open []int
	// humans — реплики, на которые агент ещё не ответил концом хода:
	// пользователь пишет несколько подряд, пока агент работает, и действие
	// отвечает не обязательно на последнюю (случай 8 лида: «снижать Luna» в
	// 16:07, письма в 16:13 после двух реплик о строке статуса)
	humans   []string
	humanAt  time.Time
	answered bool
	prev     string
	inTurn   bool
	// lastFinal — последний текст агента, которым кончился ход (end_turn):
	// его видел пользователь, когда писал; lastText — любой последний текст
	lastFinal, lastText string
	// anchored — неотвеченные реплики идут после завершённого ответа агента,
	// который виден в событиях: prev и начало реплик известны. Нет — события
	// начались посреди реплик (окно хвоста транскрипта)
	anchored bool
	// peerLast — последний ход начат письмом другой сессии
	peerLast bool
}

// maxHumans — сколько неотвеченных реплик подряд отдавать судье
const maxHumans = 4

// Add обрабатывает следующее событие транскрипта
func (c *Collector) Add(e transcript.Event) {
	if e.Sidechain {
		return
	}
	switch e.Role {
	case transcript.User, transcript.Ask:
		text := strings.TrimSpace(e.Shown())
		if text == "" {
			return
		}
		for _, i := range c.open {
			c.cases[i].Next = text
			c.cases[i].NextAt = e.Time
		}
		c.open = nil
		if c.answered || len(c.humans) == 0 {
			c.anchored = c.answered
			c.humans = nil
			c.prev = c.lastFinal
			if c.prev == "" {
				c.prev = c.lastText
			}
			c.answered = false
		}
		c.humans = append(c.humans, text)
		if len(c.humans) > maxHumans {
			c.humans = c.humans[len(c.humans)-maxHumans:]
		}
		c.humanAt = e.Time
		c.inTurn = true
		c.peerLast = false
	case transcript.Peer:
		// письмо другой сессии начинает ход не по слову пользователя; письмо
		// посреди хода, пока реплики не отвечены, ход не меняет: агент ещё
		// исполняет их (противник Terra 02.11, сценарий 1)
		if c.answered || len(c.humans) == 0 {
			c.inTurn = false
			c.peerLast = true
		}
	case transcript.Agent:
		t := strings.TrimSpace(e.Text)
		if t == "" {
			return
		}
		c.lastText = t
		if e.Reply != nil && e.Reply.StopReason == "end_turn" {
			c.lastFinal = t
			c.answered = true
		}
	case transcript.Cmd:
		if !c.inTurn {
			return
		}
		kind, file, action, ok := classifyForHome(e.Who, e.Raw, c.Home, c.Stderr)
		if !ok {
			return
		}
		c.cases = append(c.cases, Case{
			ID:      fmt.Sprintf("%s:%d", c.Session, e.Line),
			Session: c.Session,
			Name:    c.Name,
			Time:    e.Time,
			Kind:    kind,
			Tool:    e.Who,
			File:    file,
			Human:   c.human(),
			HumanAt: c.humanAt,
			Prev:    c.prev,
			Action:  action,
		})
		c.open = append(c.open, len(c.cases)-1)
	}
}

// Cases — собранные случаи
func (c *Collector) Cases() []Case {
	return c.cases
}

// Turn — ход к моменту после последнего события: что отдать судье
type Turn struct {
	// InTurn — ход начат репликой пользователя, не письмом другой сессии
	InTurn  bool
	Human   string
	HumanAt time.Time
	Prev    string
	// Anchored — реплики идут после завершённого ответа агента в событиях
	Anchored bool
	// Decided — событий хватает: ход начат письмом другой сессии или реплики
	// пользователя идут после завершённого ответа агента
	Decided bool
}

// Turn — текущий ход по событиям, поданным в Add
func (c *Collector) Turn() Turn {
	return Turn{
		InTurn:   c.inTurn,
		Human:    c.human(),
		HumanAt:  c.humanAt,
		Prev:     c.prev,
		Anchored: c.anchored,
		Decided:  c.peerLast || (c.inTurn && c.anchored),
	}
}

// classify решает, уносит ли вызов инструмента слово пользователя дальше, и
// собирает текст действия для судьи
func classifyForHome(tool string, raw json.RawMessage, home string, stderr io.Writer) (Kind, string, string, bool) {
	file := ""
	if command, ok := bashCommand(tool, raw); ok {
		var err error
		file, err = bashRuleFileForHome(command, home)
		warnBashError(stderr, err)
	}
	return classifyWithBash(tool, raw, file)
}

func bashCommand(tool string, raw json.RawMessage) (string, bool) {
	if tool != "Bash" {
		return "", false
	}
	var input map[string]any
	if json.Unmarshal(raw, &input) != nil {
		return "", false
	}
	command, _ := input["command"].(string)
	return command, true
}

func classifyWithBash(tool string, raw json.RawMessage, bashFile string) (Kind, string, string, bool) {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return "", "", "", false
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	switch tool {
	case "SendMessage":
		message := str("message")
		if message == "" {
			// чистая подписка notify_when_idle: слов не несёт
			return "", "", "", false
		}
		return KindSend, "", "Кому: " + str("to") + "\n" + message, true
	case "Agent", "Task":
		header := "Тип: " + str("subagent_type") + "\nОписание: " + str("description") + "\n"
		return KindAgent, "", header + str("prompt"), true
	case "Edit":
		file := str("file_path")
		if !IsInstructionFile(file) {
			return "", "", "", false
		}
		return KindRule, file, "Файл: " + file + "\nБыло:\n" + str("old_string") + "\nСтало:\n" + str("new_string"), true
	case "Write":
		file := str("file_path")
		if !IsInstructionFile(file) {
			return "", "", "", false
		}
		return KindRule, file, "Файл: " + file + " (записан целиком)\n" + str("content"), true
	case "Bash":
		command := str("command")
		file := bashFile
		if file == "" {
			return "", "", "", false
		}
		return KindRule, file, "Команда:\n" + command, true
	}
	return "", "", "", false
}

// human — неотвеченные реплики пользователя: одна — как есть, несколько —
// по порядку с номерами
func (c *Collector) human() string {
	if len(c.humans) == 1 {
		return c.humans[0]
	}
	var b strings.Builder
	for i, h := range c.humans {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[реплика %d из %d]\n%s", i+1, len(c.humans), h)
	}
	return b.String()
}
