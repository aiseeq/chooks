package skillreload

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// skillFileName — файл скилла в его каталоге. Соседние файлы скилл
// подгружает инструментом Read, а за прочитанными файлами Claude Code следит
// сам (вложение edited_text_file); снимком остаётся только SKILL.md
const skillFileName = "SKILL.md"

// fileView — отслеживаемый файл в момент проверки в том виде, в каком он
// попал бы в контекст агента
type fileView struct {
	Exists  bool
	Text    string
	ModTime time.Time
	Name    string // имя скилла по шапке; у файла инструкций пусто
}

// viewer — файл в момент проверки: на диске у хука, по истории в сухом прогоне
type viewer func(kind, path string) (fileView, error)

func pathFor(abs func(string) string, path string) string {
	if abs == nil {
		return path
	}
	return abs(path)
}

// diskView читает отслеживаемый файл с диска. Отсутствующий файл — не ошибка:
// скилл удалён или лежал во временном каталоге, показывать нечего
func diskView(kind, path string) (fileView, error) {
	return diskViewAt(kind, path, path)
}

// diskViewAt открывает файл по openPath, а рендерит по path из записи:
// ${CLAUDE_SKILL_DIR} в контексте сессии — каталог, каким его записал
// Claude Code, а openPath — тот же путь, разрешённый от cwd запроса
func diskViewAt(kind, openPath, path string) (fileView, error) {
	info, err := os.Stat(openPath)
	if errors.Is(err, fs.ErrNotExist) {
		return fileView{}, nil
	}
	if err != nil {
		return fileView{}, fmt.Errorf("cannot stat %s: %w", openPath, err)
	}
	raw, err := os.ReadFile(openPath)
	if errors.Is(err, fs.ErrNotExist) {
		return fileView{}, nil
	}
	if err != nil {
		return fileView{}, fmt.Errorf("cannot read %s: %w", openPath, err)
	}
	view := fileView{Exists: true, ModTime: info.ModTime()}
	view.Text, view.Name = render(kind, path, raw)
	return view, nil
}

// render приводит файл к виду текста в контексте и называет скилл
func render(kind, path string, raw []byte) (text, name string) {
	if kind == kindSkill {
		dir := filepath.Dir(path)
		return renderBody(raw, dir), skillName(dir, raw)
	}
	return renderMemory(raw), ""
}

// renderMemory приводит файл инструкций к виду в контексте: Claude Code
// убирает HTML-комментарии и пробелы по краям
func renderMemory(raw []byte) string {
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	var out strings.Builder
	for {
		start := strings.Index(text, "<!--")
		if start < 0 {
			break
		}
		end := strings.Index(text[start:], "-->")
		if end < 0 {
			break
		}
		out.WriteString(text[:start])
		text = text[start+end+len("-->"):]
	}
	out.WriteString(text)
	return strings.TrimSpace(out.String())
}

// skillFile — SKILL.md на диске сейчас
type skillFile struct {
	Path string
	Raw  []byte
}

// readSkillFile читает SKILL.md каталога скилла
func readSkillFile(dir string) (skillFile, error) {
	path := filepath.Join(dir, skillFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return skillFile{}, fmt.Errorf("cannot read skill file: %w", err)
	}
	return skillFile{Path: path, Raw: raw}, nil
}

// contentHash — хеш содержимого файла: по нему, а не по времени изменения,
// видно правку. Время меняют и Сон, и выкладка конфигурации без правки текста
func contentHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// renderBody приводит SKILL.md к виду снимка в контексте: без шапки,
// ${CLAUDE_SKILL_DIR} заменён каталогом, пробелы по краям сняты
func renderBody(raw []byte, dir string) string {
	_, body := splitFrontmatter(string(raw))
	body = strings.ReplaceAll(body, "${CLAUDE_SKILL_DIR}", dir)
	return strings.TrimSpace(body)
}

// splitFrontmatter отделяет шапку YAML (между строками ---) от тела
func splitFrontmatter(text string) (string, string) {
	text = strings.TrimPrefix(text, "\uFEFF")
	if !strings.HasPrefix(text, "---\n") && !strings.HasPrefix(text, "---\r\n") {
		return "", text
	}
	_, rest, _ := strings.Cut(text, "\n")
	for offset := 0; offset < len(rest); {
		end := strings.IndexByte(rest[offset:], '\n')
		line := rest[offset:]
		next := len(rest)
		if end >= 0 {
			line = rest[offset : offset+end]
			next = offset + end + 1
		}
		if strings.TrimRight(line, "\r") == "---" {
			return rest[:offset], rest[next:]
		}
		offset = next
	}
	// Шапка не закрыта: телом считается весь файл, как без шапки
	return "", text
}

// skillName — имя, под которым скилл вызывают: name из шапки, иначе имя
// каталога; у скиллов плагинов — с приставкой плагина
func skillName(dir string, raw []byte) string {
	name := filepath.Base(dir)
	frontmatter, _ := splitFrontmatter(string(raw))
	for line := range strings.SplitSeq(frontmatter, "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), ":")
		if ok && strings.TrimSpace(key) == "name" {
			if v := strings.Trim(strings.TrimSpace(value), `"'`); v != "" {
				name = v
			}
			break
		}
	}
	if plugin := pluginName(dir); plugin != "" && !strings.Contains(name, ":") {
		return plugin + ":" + name
	}
	return name
}

// pluginName — имя плагина для каталога вида
// ~/.claude/plugins/cache/<маркет>/<плагин>/<версия>/skills/<скилл>
func pluginName(dir string) string {
	parts := strings.Split(filepath.ToSlash(dir), "/")
	for i := 0; i+6 < len(parts); i++ {
		if parts[i] == "plugins" && parts[i+1] == "cache" && parts[i+5] == "skills" {
			return parts[i+3]
		}
	}
	return ""
}

// placeholderRe — подстановки Claude Code в тексте скилла (2.1.308, nBe):
// экранированный \$, $ARGUMENTS[N], $ARGUMENTS, $N и именованный аргумент
var placeholderRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\\\$|\$ARGUMENTS\[\d+\]|\$ARGUMENTS|\$\d+|\$[A-Za-z_][A-Za-z0-9_]*`)
})

// matchesRendered — снимок получен из текста файла подстановкой аргументов
// вызова: на месте подстановок в снимке может стоять что угодно. Аргументов
// вызова хук не знает, поэтому сверяет текст файла как шаблон
func matchesRendered(fileText, snapshot string) bool {
	if !placeholderRe().MatchString(fileText) {
		return false
	}
	var pattern strings.Builder
	pattern.WriteString(`\A`)
	last := 0
	for _, loc := range placeholderRe().FindAllStringIndex(fileText, -1) {
		pattern.WriteString(regexp.QuoteMeta(fileText[last:loc[0]]))
		if fileText[loc[0]:loc[1]] == `\$` {
			// Claude Code убирает обратную косую черту, $ остаётся буквой
			pattern.WriteString(regexp.QuoteMeta("$"))
		} else {
			pattern.WriteString(`(?s:.*?)`)
		}
		last = loc[1]
	}
	pattern.WriteString(regexp.QuoteMeta(fileText[last:]))
	pattern.WriteString(`\z`)
	re, err := regexp.Compile(pattern.String())
	return err == nil && re.MatchString(snapshot)
}
