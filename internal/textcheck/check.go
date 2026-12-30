// Package textcheck проверяет текст для людей до того, как его увидит пользователь:
// все проверки, которые иначе вернули бы ответ после показа, одним списком
package textcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// Check — проверка одного файла
type Check struct {
	Hook                claimcheck.Hook
	Session, Transcript string
	// Name — имя сессии, только для журнала
	Name string
	Now  time.Time
	// Sent — причина, по которой текст похож на уже отправленный; пусто — не похож.
	// Ошибка — сверено не полностью
	Sent func(answer string) (string, error)
}

// Finding — замечание к тексту. Факт подтверждается и судье: он знает о нём дальше
type Finding struct {
	Text   string `json:"text"`
	IsFact bool   `json:"is_fact,omitempty"`
}

// Report — итог проверки: без замечаний и до конца — текст можно показывать
type Report struct {
	Findings []Finding `json:"findings,omitempty"`
	// Partial — судья сверил не всё: после подтверждения остаток проверяется снова
	Partial bool `json:"partial,omitempty"`
	// Warnings — что сверить не удалось
	Warnings []string `json:"warnings,omitempty"`
}

// IsPassed — замечаний нет, и проверено всё
func (r Report) IsPassed() bool { return len(r.Findings) == 0 && !r.Partial }

// pending — замечания, которые ждут подтверждения, к файлу с содержимым Key
type pending struct {
	Key string `json:"key"`
	// At — когда текст сверен с отправленным: подтверждают его позже
	At time.Time `json:"at"`
	Report
}

// Run проверяет answer — фрагмент ответа, каким его увидит пользователь. confirmed —
// подтверждения замечаний прошлого запуска, «номер — чем и когда проверено»
func (c Check) Run(ctx context.Context, answer string, confirmed []string) (Report, error) {
	found, err := claimcheck.ReadyDraft(answer)
	if err != nil {
		return Report{}, err
	}
	var report Report
	at := c.Now
	if len(confirmed) > 0 {
		open, err := c.confirm(answer, confirmed)
		if err != nil {
			return Report{}, err
		}
		at = open.At
		if open.Partial {
			// Время, отправка и версия уже подтверждены: остались факты
			if report, err = c.facts(ctx, answer); err != nil {
				return Report{}, err
			}
		}
		report.Warnings = open.Warnings
	} else if report, err = c.all(ctx, answer, found); err != nil {
		return Report{}, err
	}
	if !report.IsPassed() {
		return report, c.store(&pending{Key: contentKey(answer), At: at, Report: report})
	}
	if err := c.Hook.PassTexts(c.Session, found, at); err != nil {
		return Report{}, err
	}
	return report, c.store(nil)
}

func (c Check) all(ctx context.Context, answer string, found claimcheck.Draft) (Report, error) {
	// Переписка с сетью читается полминуты, судья думает до полутора
	var reason string
	var sentErr error
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		reason, sentErr = c.Sent(answer)
	}()
	report, err := c.facts(ctx, answer)
	<-sent
	if err != nil {
		return Report{}, err
	}
	add := func(format string, args ...any) {
		report.Findings = append(report.Findings, Finding{Text: fmt.Sprintf(format, args...)})
	}
	for _, m := range c.Hook.LateIn(found, c.Now) {
		add("Время «%s» позже текущего, сейчас %s. Время проверки исправь по `date`; срок или будущее событие подтверди.", m.Text, c.Now.Format("15:04"))
	}
	if sentErr != nil {
		report.Warnings = append(report.Warnings, "сверка с отправленным: "+sentErr.Error())
	}
	if reason != "" {
		add("%s", reason)
	}
	unseen, missing, err := c.Hook.UnseenLines(ctx, c.Transcript, found)
	if err != nil {
		report.Warnings = append(report.Warnings, "версия текста с проверенной агентом не сверена: "+err.Error())
	}
	for _, id := range missing {
		add("Записи агента `%s` из строки «Проверил» нет: проверь номер.", id)
	}
	for _, line := range unseen {
		add("Этой строки агент из «Проверил» не видел: «%s». Изменились смысл, факт, число, адресат или просьба — отдай текст ему ещё раз; правку оформления подтверди.", line)
	}
	return report, nil
}

func (c Check) facts(ctx context.Context, answer string) (Report, error) {
	facts, isPartial, err := c.Hook.JudgeTexts(ctx, claimcheck.StopEvent{SessionID: c.Session, Name: c.Name, TranscriptPath: c.Transcript, LastMessage: answer})
	if err != nil {
		return Report{}, fmt.Errorf("факты не сверены, судья не ответил: %w", err)
	}
	report := Report{Partial: isPartial}
	for _, f := range facts {
		report.Findings = append(report.Findings, Finding{IsFact: true, Text: fmt.Sprintf("Утверждение без проверки в этой сессии: «%s». Чем проверить: %s.", f.Claim, f.Evidence)})
	}
	if report.Partial && len(facts) == 0 {
		// Названного судьёй в тексте не нашлось: повтор может кончиться тем же, поэтому
		// замечание можно и подтвердить
		return Report{Findings: []Finding{{Text: "Судья сверил не весь текст. Запусти проверку ещё раз; повторится — сверь факты сам и подтверди."}}}, nil
	}
	return report, nil
}

// numbered — «1 — письмо в 12:05»
var numbered = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\s*№?\s*(\d{1,2})\s*(?:[—–)]|[-:.]\s)\s*(\S.*)$`)
})

// confirm принимает подтверждения: у каждого замечания своё, и файл с тех пор тот же
func (c Check) confirm(answer string, confirmed []string) (pending, error) {
	path, err := c.path()
	if err != nil {
		return pending{}, err
	}
	var open pending
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &open)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return pending{}, fmt.Errorf("read text check findings: %w", err)
	}
	if open.Key != contentKey(answer) {
		return pending{}, errors.New("подтверждать нечего: файл изменился или ещё не проверялся. Запусти проверку без --confirmed")
	}
	how := map[int]string{}
	for _, line := range confirmed {
		m := numbered().FindStringSubmatch(line)
		if m == nil && len(open.Findings) == 1 && strings.TrimSpace(line) != "" {
			how[1] = strings.TrimSpace(line)
			continue
		}
		if m == nil {
			return pending{}, fmt.Errorf("подтверждение без номера: %q, нужно «1 — чем и когда проверено»", line)
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 1 || n > len(open.Findings) {
			return pending{}, fmt.Errorf("замечания №%s нет, всего их %d", m[1], len(open.Findings))
		}
		how[n] = m[2]
	}
	var reply, left []string
	for i, f := range open.Findings {
		switch {
		case how[i+1] == "":
			left = append(left, strconv.Itoa(i+1))
		case f.IsFact:
			// Факты в списке первые: их номера те же, что у возврата судьи
			reply = append(reply, fmt.Sprintf("ПОДТВЕРДИЛОСЬ: %d — %s", i+1, how[i+1]))
		}
	}
	if len(left) > 0 {
		return pending{}, fmt.Errorf("не подтверждены замечания: %s", strings.Join(left, ", "))
	}
	if len(reply) > 0 {
		if err := c.Hook.StoreReply(c.Session, strings.Join(reply, "\n")); err != nil {
			return pending{}, err
		}
	}
	return open, nil
}

func contentKey(answer string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(answer)))
	return hex.EncodeToString(sum[:16])
}

func (c Check) path() (string, error) {
	if c.Session == "" || c.Session != filepath.Base(c.Session) || c.Session == "." || c.Session == ".." {
		return "", fmt.Errorf("bad session id %q", c.Session)
	}
	return filepath.Join(c.Hook.StateDir, "text-check", c.Session+".json"), nil
}

// store запоминает замечания; nil — их больше нет
func (c Check) store(open *pending) error {
	path, err := c.path()
	if err != nil {
		return err
	}
	if open == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("drop text check findings: %w", err)
		}
		return nil
	}
	data, err := json.Marshal(open)
	if err != nil {
		return fmt.Errorf("encode text check findings: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("text check dir: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("write text check findings: %w", err)
	}
	return nil
}

// Message — итог словами для агента
func (r Report) Message() string {
	var b strings.Builder
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "⚠️ %s\n", w)
	}
	if r.IsPassed() {
		b.WriteString("Замечаний нет: показывай текст из файла без изменений.\n")
		return b.String()
	}
	b.WriteString("Текст пока не показывай.\n")
	for i, f := range r.Findings {
		fmt.Fprintf(&b, "%d. %s\n", i+1, f.Text)
	}
	b.WriteString("Неверное исправь, отдай текст свежему агенту и проверь снова. Верное сверь и подтверди: та же команда и на каждый номер --confirmed '<номер> — <чем и когда проверено>'.\n")
	if r.Partial {
		b.WriteString("Судья сверил не всё: после подтверждения он проверит остальное.\n")
	}
	return b.String()
}
