package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/akit/v2/taskstate"
)

// tk transfer заводит задачу Jira из файла тикета: в неё уходят заголовок,
// разделы до «## Журнал» и записи note других сессий. Отбор — тот же, что у
// скрипта переноса

// transferID — тикет, который переносит вызов i: tk transfer <id>. ok — это
// перенос; id "" у него — имя придёт при запуске (xargs)
func (p *commandPlan) transferID(i int) (id string, ok bool) {
	c := &p.calls[i]
	if c.Name != "tk" || len(c.Args) == 0 || c.Args[0] != "transfer" ||
		slices.ContainsFunc(c.Args, func(a string) bool { return a == "--dry-run" || a == "-h" || a == "--help" }) {
		return "", false
	}
	if ids := ticketWords(c.Args[1:]); len(ids) > 0 {
		if strings.ContainsAny(ids[0], "{}%@") { // место для имени у xargs -I
			return "", true
		}
		return ids[0], true
	}
	return "", len(c.Via) > 0
}

// ticketWords — слова вызова tk после подкоманды без флагов и их значений
func ticketWords(args []string) []string {
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case !strings.HasPrefix(a, "-"):
			words = append(words, a)
		case !strings.Contains(a, "=") && a != "--journal":
			i++
		}
	}
	return words
}

// ticketSlug — имя тикета без даты и приоритета: tk принимает и его, и полное
// имя файла
func ticketSlug(id string) string {
	base := strings.TrimSuffix(filepath.Base(id), ".md")
	if parts := taskstate.FilenameParts(base + ".md"); parts != nil {
		return parts[len(parts)-1]
	}
	return base
}

// transferText — текст будущей задачи Jira: файл тикета, а у тикета, который
// заводит эта же команда, — заголовок и heredoc её tk new. Прочее изменение
// тикета в команде и имя из переменной текста до запуска не дают: Rebuilt
func (p *commandPlan) transferText(i int, id string) (text string, unreadable []string) {
	split := func(file, by string) (string, []string) {
		p.rebuilt = append(p.rebuilt, Rebuilt{File: file, By: by})
		return "", nil
	}
	if id == "" || unexpanded(id) {
		return split("", "tk transfer")
	}
	slug, created := ticketSlug(id), ""
	for j := range p.calls[:i] {
		c := &p.calls[j]
		if c.Name != "tk" {
			if by := p.changesTicket(j, slug); by != "" {
				return split("тикета "+id, by)
			}
			continue
		}
		if len(c.Args) < 2 || !slices.ContainsFunc(ticketWords(c.Args[1:]), func(w string) bool { return unexpanded(w) || ticketSlug(w) == slug }) {
			continue
		}
		switch {
		case c.Args[0] == "new":
			if created = p.newTicketText(j); created == "" {
				return split("тикета "+id, "tk new")
			}
		case c.Args[0] == "set" && slices.ContainsFunc(c.Args, func(a string) bool {
			return strings.HasPrefix(a, "--text") || strings.HasPrefix(a, "--title")
		}):
			return split("тикета "+id, "tk set")
		}
	}
	if created != "" {
		return created, nil
	}
	body, err := readTicket(p.cwds[i], id)
	if err != nil {
		unreadable = []string{err.Error()}
	}
	return body, unreadable
}

// changesTicket — имя вызова i, если он пишет файл тикета slug
func (p *commandPlan) changesTicket(i int, slug string) string {
	names := func(word string) bool { return p.namesTicket(word, slug) }
	name, words := filepath.Base(p.calls[i].Name), p.words(i)
	var changed bool
	switch {
	case slices.ContainsFunc(p.written, func(w writtenFile) bool { return w.index == i && names(w.raw) }):
		changed = true
	case name == "sub":
		// sub OLD NEW FILE... или блоки с именами файлов в heredoc
		changed = mentionsTicket(p.inlineText(i), slug) || len(words) > 2 && slices.ContainsFunc(words[2:], names)
	case name == "cp" || name == "mv" || name == "install":
		changed = len(words) > 0 && names(words[len(words)-1])
	case programName(name):
		text, ok := p.programText(i)
		changed = (!ok || programWrites().MatchString(text)) && (mentionsTicket(p.inlineText(i)+"\n"+text, slug) ||
			slices.ContainsFunc(words, func(w string) bool { return !strings.ContainsAny(w, " \n") && names(w) }))
	}
	if !changed {
		return ""
	}
	return name
}

var ticketFile = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`docs/tasks/[\w.-]+\.md`)
})

// mentionsTicket — в тексте назван файл тикета slug: полным именем, шаблоном
// или папкой тикетов. Другой тикет по полному имени — не он
func mentionsTicket(text, slug string) bool {
	rest := ticketFile().ReplaceAllStringFunc(text, func(file string) string {
		if ticketSlug(file) == slug {
			return file
		}
		return ""
	})
	return strings.Contains(rest, "docs/tasks") ||
		regexp.MustCompile(`(?:[0-9]{8}-[0-9]{4}-(?:[A-Z]+-)*|[*?]-?)`+regexp.QuoteMeta(slug)+`(?:\.md|\*)`).MatchString(rest)
}

var wordVariable = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\$\{?([A-Za-z_]\w*)`)
})

// namesTicket — слово называет файл тикета само или через переменную: её
// значение ищем в команде. Переменной без присваивания (while read) хватает
// упоминания тикета в команде
func (p *commandPlan) namesTicket(word, slug string) bool {
	if mentionsTicket(word, slug) {
		return true
	}
	for _, v := range wordVariable().FindAllStringSubmatch(filepath.Base(word), -1) {
		values := regexp.MustCompile(`(?:\b`+v[1]+`=|\bfor\s+`+v[1]+`\s+in\s)([^\n;&]*)`).FindAllStringSubmatch(p.command, -1)
		if len(values) == 0 && mentionsTicket(p.command, slug) {
			return true
		}
		for _, value := range values {
			if mentionsTicket(value[1], slug) || strings.Contains(value[1], "$(tk ") {
				return true
			}
		}
	}
	return false
}

// newTicketText — текст тикета из tk new --title '…' --text - <<'EOF'; ""
// — заголовок или текст берутся не из самого вызова
func (p *commandPlan) newTicketText(i int) string {
	c := &p.calls[i]
	value := func(flag string) string {
		if at := slices.Index(c.Args, flag); at >= 0 && at+1 < len(c.Args) {
			return c.Args[at+1]
		}
		return ""
	}
	title := value("--title")
	at := slices.IndexFunc(c.Redirs, func(r shellcmd.Redir) bool { return r.Op == "<<" || r.Op == "<<-" })
	if title == "" || unexpanded(title) || value("--text") != "-" || at < 0 {
		return ""
	}
	body := strings.TrimSpace(c.Redirs[at].Body)
	if unexpanded(body) && !p.heredocQuoted(c.Redirs[at]) {
		return ""
	}
	if !strings.Contains("\n"+body, "\n## ") {
		return title + "\n" + body
	}
	return ticketForPeople("# "+title+"\n"+body, "")
}

// heredocQuoted — ограничитель heredoc в кавычках: в теле нет подстановок. Имя
// ограничителя — строка после тела; одно имя бывает у нескольких heredoc, свой —
// последний перед телом. Не найти его — подстановки возможны
func (p *commandPlan) heredocQuoted(r shellcmd.Redir) bool {
	if r.BodyStart < 0 || r.BodyStart+len(r.Body) > len(p.command) {
		return false
	}
	end, _, _ := strings.Cut(strings.TrimLeft(p.command[r.BodyStart+len(r.Body):], "\t\n"), "\n")
	if end = strings.TrimSpace(end); end == "" {
		return false
	}
	marks := regexp.MustCompile(`(?m)<<-?\s*(['"\\]?)`+regexp.QuoteMeta(end)+`(?:['"\s;&|)>]|$)`).FindAllStringSubmatch(p.command[:r.BodyStart], -1)
	return len(marks) > 0 && marks[len(marks)-1][1] != ""
}

// readTicket — текст тикета id для людей. Папка тикетов — как у tk: дерево
// кода, где лежит cwd, у worktree — основное дерево, вне git — ближайшая выше
func readTicket(cwd, id string) (string, error) {
	if cwd == "" {
		return "", fmt.Errorf("тикет %s: папка команды до запуска не известна", id)
	}
	for _, root := range ticketRoots(cwd) {
		t, err := taskstate.Find(filepath.Join(root, "docs", "tasks"), id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("тикет %s: %w", id, err)
		}
		body, err := os.ReadFile(t.Path)
		if err != nil {
			return "", fmt.Errorf("тикет %s: %w", id, err)
		}
		return ticketForPeople(string(body), filepath.Base(root)), nil
	}
	return "", fmt.Errorf("тикет %s из %s не найден", id, cwd)
}

func ticketRoots(cwd string) []string {
	out, err := exec.Command("git", "-C", cwd, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir").Output()
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); err == nil && len(lines) == 2 {
		roots := []string{lines[0]}
		if main := gitroot.MainFromCommon(lines[1]); main != "" && main != lines[0] {
			roots = append(roots, main)
		}
		return roots
	}
	var roots []string
	for root := cwd; ; root = filepath.Dir(root) {
		roots = append(roots, root)
		if root == filepath.Dir(root) {
			return roots
		}
	}
}

var ticketNote = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^- [0-9-]+ [0-9:]+ note — ([^ :]+)`)
})

// ticketForPeople — части тикета, которые уходят в Jira: статус, заказчик и
// записи мастера project и служб остаются внутри
func ticketForPeople(body, project string) string {
	var out []string
	section, journal, take := false, false, false
	for line := range strings.Lines(body) {
		line = strings.TrimRight(line, "\n")
		title, isTitle := strings.CutPrefix(line, "# ")
		switch {
		case isTitle && !section:
			if len(out) == 0 {
				out = append(out, title)
			}
			continue
		case strings.HasPrefix(line, "## "):
			section, journal, take = true, strings.HasPrefix(line, "## Журнал"), false
		case journal && strings.HasPrefix(line, "- "):
			m := ticketNote().FindStringSubmatch(line)
			take = m != nil && m[1] != project+"-master" && !slices.Contains([]string{"aguard", "graft", "worker", "tk"}, m[1])
		}
		if section && !journal || take {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
