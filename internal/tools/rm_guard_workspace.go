package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const rmWorkspaceHeader = "rm рабочей папки Bash: Claude Code спросит пользователя и будет ждать ответа. Перепиши команду:"

// globTail хвост /* или /** цели, который Claude Code снимает перед сверкой
var globTail = regexp.MustCompile(`(/\*+)+/*$`)

// workspaceReasons третья форма: цель rm или rmdir — рабочая папка Bash или
// её родитель. Claude Code 2.1.312 останавливает такую команду запросом «This
// command would remove a workspace directory» и в bypassPermissions (сверено
// прогоном claude -p, таблица в тесте). Рабочая папка — cwd Bash на начало
// команды; cd перед rm он учитывает, только если команда начинается с
// cd <абсолютный путь> в рабочую папку сессии и дальше идут одни && (сверено
// на 2.1.323). Цель с /* на конце он сверяет ещё и с дополнительными рабочими
// папками (--add-dir) — этого хук не повторяет
//
// rms — вызовы rm и rmdir с имени утилиты; s нужна для ведущего cd
func (t *RmGuardTool) workspaceReasons(s *shScript, cwd string, rms [][]shWord) ([]string, error) {
	if cwd == "" {
		return nil, nil
	}
	var reasons []string
	seen := map[string]bool{}
	for _, base := range t.leadingCd(s, cwd) {
		hits, err := t.workspaceHits(rms, base)
		if err != nil && base != cwd {
			// папка cd вне рабочих — догадка хука, её сбой не выключает проверку
			t.Logger().Debug("workspace check from cd dir skipped", "dir", base, "error", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			if !seen[h] {
				seen[h] = true
				reasons = append(reasons, h)
			}
		}
	}
	return reasons, nil
}

// workspaceHits причины отказа для целей вызовов rm, сверенных от рабочей папки cwd
func (t *RmGuardTool) workspaceHits(rms [][]shWord, cwd string) ([]string, error) {
	dirs, err := workspaceDirs(cwd)
	if err != nil {
		return nil, err
	}
	var reasons []string
	for _, words := range rms {
		targets, err := t.workspaceTargets(words, cwd, dirs)
		if err != nil {
			return nil, err
		}
		for _, target := range targets {
			reasons = append(reasons, t.workspaceHint(words, target, dirs[0]))
		}
	}
	return reasons, nil
}

// workspaceDirs рабочая папка как есть и без символических ссылок
func workspaceDirs(cwd string) ([]string, error) {
	dirs := []string{path.Clean(cwd)}
	real, err := realPath(dirs[0])
	if err != nil {
		return nil, err
	}
	if real != dirs[0] {
		dirs = append(dirs, real)
	}
	return dirs, nil
}

// workspaceTargets цели вызова rm (words с имени утилиты), которые от
// каталога base попадают в одну из папок dirs или её родителя
func (t *RmGuardTool) workspaceTargets(words []shWord, base string, dirs []string) ([]string, error) {
	var targets []string
	options := true
	for _, w := range words[1:] {
		if w.redirect {
			continue
		}
		if options && w.raw == "--" {
			options = false
			continue
		}
		if options && strings.HasPrefix(w.raw, "-") {
			continue
		}
		target, hit, err := t.workspaceTarget(w, base, dirs)
		if err != nil {
			return nil, err
		}
		if hit {
			targets = append(targets, target)
		}
	}
	return targets, nil
}

// leadingCd рабочие папки, от которых Claude Code может сверять цели. Без
// ведущего cd <абсолютный путь> в цепочке из одних && — cwd. cd в рабочую
// папку сессии он учитывает — папка cd. cd в папку вне рабочих Claude Code
// 2.1.323 под bypassPermissions не учитывает и останавливает rm, задевший
// рабочую папку от исходного cwd, запросом «multiple operations … require
// approval: cd …, rm …» (CHANGELOG 2.1.323: «judged an rm from the wrong
// folder»). Хуку видны не все рабочие папки (additionalDirectories из
// settings, /add-dir в беседе), поэтому cd, не опознанный как рабочий,
// сверяем от обеих: лишний отказ дешевле окна разрешения
func (t *RmGuardTool) leadingCd(s *shScript, cwd string) []string {
	dir, ok := leadingCdDir(s)
	if !ok {
		return []string{cwd}
	}
	if t.inSessionDirs(dir) {
		return []string{dir}
	}
	return []string{cwd, dir}
}

// inSessionDirs каталог опознан как лежащий в рабочей папке сессии: папке
// проекта (CLAUDE_PROJECT_DIR) или одной из --add-dir процесса CLAUDE_PID,
// с раскрытыми ссылками. Папка проекта неизвестна — сессию не определить, cd
// считаем рабочим, как до 2.1.323. Сбой чтения ссылок или --add-dir — папка
// не опознана: проверка не выключается, а сверяет от обеих папок
func (t *RmGuardTool) inSessionDirs(dir string) bool {
	project, ok := t.lookupEnv("CLAUDE_PROJECT_DIR")
	if !ok || project == "" {
		return true
	}
	dirForms := t.pathForms(dir)
	if t.withinAny(dirForms, project) {
		return true
	}
	pid, _ := t.lookupEnv("CLAUDE_PID")
	extra, err := t.addDirs(pid)
	if err != nil {
		t.Logger().Warn("session add-dirs unknown, cd treated as outside", "pid", pid, "error", err)
		return false
	}
	return t.withinAny(dirForms, extra...)
}

// withinAny одна из форм каталога лежит в одном из корней (корни — и без ссылок)
func (t *RmGuardTool) withinAny(dirForms []string, roots ...string) bool {
	for _, r := range roots {
		for _, rf := range t.pathForms(r) {
			for _, df := range dirForms {
				if within(df, rf) {
					return true
				}
			}
		}
	}
	return false
}

// pathForms путь как есть и без ссылок; сбой realpath — только как есть
func (t *RmGuardTool) pathForms(p string) []string {
	p = path.Clean(p)
	real, err := realPath(p)
	if err != nil {
		t.Logger().Debug("realpath failed", "path", p, "error", err)
		return []string{p}
	}
	if real != p {
		return []string{p, real}
	}
	return []string{p}
}

// within путь p — каталог root или лежит в нём
func within(p, root string) bool {
	p, root = path.Clean(p), path.Clean(root)
	return p == root || root == "/" || strings.HasPrefix(p, root+"/")
}

// leadingCdDir каталог ведущего cd <абсолютный путь>, если всё остальное
// соединено &&
func leadingCdDir(s *shScript) (string, bool) {
	if s.group || s.function {
		return "", false
	}
	var top []shCommand
	for _, c := range s.cmds {
		if !c.nested {
			top = append(top, c)
		}
	}
	if len(top) < 2 || len(top[0].words) != 2 || commandName(top[0].words[0].raw) != "cd" {
		return "", false
	}
	for _, c := range top[1:] {
		if c.sep != "&&" {
			return "", false
		}
	}
	dir := top[0].words[1]
	if strings.ContainsAny(dir.text, "$`~") || !strings.HasPrefix(unquoteWord(dir.text), "/") {
		return "", false
	}
	return unquoteWord(dir.text), true
}

// workspaceTarget абсолютный путь цели и попала ли она в рабочую папку или
// её родителя. Корень, каталог верхнего уровня и домашний Claude Code
// останавливает как критические — их не трогаем
func (t *RmGuardTool) workspaceTarget(w shWord, cwd string, dirs []string) (string, bool, error) {
	target, ok := t.literalTarget(w, cwd)
	if !ok {
		return "", false, nil
	}
	bare := globTail.ReplaceAllString(target, "")
	if bare == "" {
		bare = "/"
	}
	if strings.ContainsAny(bare, "*?[") {
		return "", false, nil
	}
	candidates := []string{bare}
	if bare != target {
		real, err := realPath(bare)
		if err != nil {
			return "", false, err
		}
		if real != bare {
			candidates = append(candidates, real)
		}
	}
	for _, p := range candidates {
		if p == "/" || path.Dir(p) == "/" || t.homeOrAbove(p) {
			return "", false, nil
		}
		for _, d := range dirs {
			if within(d, p) {
				return target, true, nil
			}
		}
	}
	return "", false, nil
}

// literalTarget цель как абсолютный путь от cwd с раскрытой ~; цели с
// переменными и подстановками разбирают первые две формы
func (t *RmGuardTool) literalTarget(w shWord, cwd string) (string, bool) {
	if strings.ContainsAny(w.text, "$`") || strings.ContainsRune(w.raw, substMark) || braceExpansion.MatchString(w.text) {
		return "", false
	}
	target := unquoteWord(w.text)
	if target == "~" || strings.HasPrefix(target, "~/") {
		home, ok := t.lookupEnv("HOME")
		if !ok || home == "" {
			return "", false
		}
		target = home + target[1:]
	}
	if target == "" || strings.HasPrefix(target, "~") {
		return "", false
	}
	if !path.IsAbs(target) {
		target = path.Join(cwd, target)
	}
	return path.Clean(target), true
}

// realPath путь без символических ссылок; несуществующий путь Claude Code
// сверяет как есть, и мы так же
func realPath(p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return p, nil
	}
	if err != nil {
		return "", fmt.Errorf("realpath %s: %w", p, err)
	}
	return real, nil
}

// homeOrAbove путь — домашний каталог или его предок
func (t *RmGuardTool) homeOrAbove(p string) bool {
	home, ok := t.lookupEnv("HOME")
	if !ok || home == "" {
		return false
	}
	return within(home, p)
}

// workspaceHint что сделать: уйти из удаляемой папки отдельным вызовом cd и
// удалить следующим вызовом (rm — отдельным вызовом, ~/.claude/CLAUDE.md)
func (t *RmGuardTool) workspaceHint(words []shWord, target, cwd string) string {
	away := "<папка вне удаляемой>"
	if project, ok := t.lookupEnv("CLAUDE_PROJECT_DIR"); ok && project != "" &&
		project != target && !strings.HasPrefix(path.Clean(project)+"/", target+"/") {
		away = path.Clean(project)
	}
	rm := strings.Trim(rmInvocation(words, -1, ""), "`")
	return fmt.Sprintf("`%s` удаляет %s — рабочую папку Bash %s или её родителя. Сначала отдельным вызовом `cd %s`, потом отдельным вызовом `%s`",
		rm, target, cwd, away, rm)
}
