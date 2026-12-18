package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/timearg"
	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/akit/v2/transcriptdb"
	"github.com/spf13/cobra"

	"github.com/aiseeq/chooks/internal/marks"
)

const marksDryRunLong = `Сухой прогон проверки меток времени для Stop-хука claim-stop, без хука и
без модели. Читает транскрипты Claude Code за окно (без суб-агентов), режет
их на ходы как вход судьи claim-stop (от реплики, письма пира или уведомления
до turn_duration) и в итоговом сообщении хода (последний текст агента)
находит метки «на ЧЧ:ММ», «на 09:05 CET», «проверил в 12:59».

Каждая метка проверки сверяется с последним выводом date в ходе до
сообщения (вызов Bash со словом date и временем в выводе; пояс вывода и
UTC записи учтены) и с временем записи сообщения. Флаг:
  нет date      — в ходе date не было;
  позже date    — метка позже последнего date больше чем на минуту;
  позже записи  — метка позже времени записи сообщения.
Метки после «перенёс», «срок», «таймер»… (план), «актуальны», «обновлён»,
«записан»… (источник), в кавычках и коде (цитата) не сверяются, только
считаются. Метка вне строки статуса сверяется с классом «текст».

Второй счёт — строки статуса (начинаются с ✅ ⏳ ⚠️ ❓) без метки проверки:
верхняя граница класса «факт без метки», без суждения, есть ли в строке факт.

С --rule дополнительно выводится holdout-счёт: метка флагуется, если она
опережает запись больше чем на 30 секунд; либо отстаёт больше чем на минуту
и её ЧЧ:ММ не встречалось в видимом тексте этой сессии за предыдущие 30 минут.
Видимый текст — вывод команд, реплики человека, уведомления и письма;
свой текст агента, рассуждение и ввод вызова источником не считаются.

Ссылки — как в tl: <id8>:<строка jsonl>.`

// marksOptions — окно и сессии прогона
type marksOptions struct {
	home         string
	since, until time.Time
	sessions     []string
	loc          *time.Location
	rule         bool
}

// marksSession — разобранный транскрипт одной сессии
type marksSession struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	marks.File
}

// marksReport — итог прогона
type marksReport struct {
	Since        time.Time           `json:"since"`
	Until        time.Time           `json:"until,omitzero"`
	Sessions     []string            `json:"sessions"`
	Files        int                 `json:"files"`
	Turns        int                 `json:"turns"`
	Flagged      int                 `json:"turns_flagged"`
	Reasons      map[string]int      `json:"flags_by_reason"`
	Classes      map[string]int      `json:"marks_by_class"`
	Flags        []marks.Flag        `json:"flags"`
	RuleFlags    []marks.RuleFlag    `json:"rule_flags,omitempty"`
	SessionStats []marksSessionStats `json:"session_stats,omitempty"`
	RuleEnabled  bool                `json:"-"`
	Skipped      []marks.Flag        `json:"not_checked"`
	Status       marksStatus         `json:"status_lines"`
	Open         int                 `json:"open_turns"`
	Bad          int                 `json:"bad_lines"`
	FirstBad     string              `json:"first_bad,omitempty"`
}

type marksSessionStats struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Turns          int    `json:"turns"`
	TurnsWithMarks int    `json:"turns_with_marks"`
}

// marksStatus — второй счёт: строки статуса без метки
type marksStatus struct {
	Lines   int              `json:"lines"`
	Turns   int              `json:"turns"`
	Covered int              `json:"lines_in_marked_messages"`
	Refs    []marksStatusRef `json:"refs"`
}

type marksStatusRef struct {
	Ref     string `json:"ref"`
	Text    string `json:"text"`
	Covered bool   `json:"covered,omitempty"`
}

func newMarksDryRunCmd() *cobra.Command {
	var since, until string
	var sessions []string
	var asJSON, rule bool
	cmd := &cobra.Command{
		Use:   "marks-dryrun [--since 7d] [--until T] [--session NAME ...] [--json]",
		Short: "Сухой прогон проверки меток «на ЧЧ:ММ» против date хода, без хука и модели",
		Long:  marksDryRunLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			opts := marksOptions{home: home, sessions: sessions, loc: time.Local, rule: rule}
			now := time.Now()
			if opts.since, err = timearg.Parse(since, now); err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			if until != "" {
				if opts.until, err = timearg.Parse(until, now); err != nil {
					return fmt.Errorf("--until: %w", err)
				}
			}
			report, err := runMarksDryRun(opts)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			return report.print(cmd.OutOrStdout(), opts.loc)
		},
	}
	cmd.Flags().StringVar(&since, "since", "7d", "начало окна, формы tl: 30m, 7d, 12:05, 25.10, \"25.10 12:05\", RFC3339")
	cmd.Flags().StringVar(&until, "until", "", "конец окна, те же формы (по умолчанию — сейчас)")
	cmd.Flags().StringArrayVar(&sessions, "session", nil, "имя сессии (agent-name) или префикс id от 8 знаков из tl --all; можно несколько, без флага — все")
	cmd.Flags().BoolVar(&asJSON, "json", false, "вывести отчёт JSON")
	cmd.Flags().BoolVar(&rule, "rule", false, "дополнительно применить holdout-правило меток")
	return cmd
}

// runMarksDryRun разбирает транскрипты окна. Имя сессии — agent-name файла,
// как у tl: у одной сессии за неделю несколько jsonl (рестарты)
func runMarksDryRun(opts marksOptions) (marksReport, error) {
	return runMarksDryRunWithLookup(opts, marksSessionMetadataLookup, os.Stderr)
}

var marksSessionMetadataLookup sessionMetaLookup = func(home string, sources []transcript.Source) (map[string]sessionFileMeta, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, _, err := transcriptdb.Connect("chooks", home)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(sources))
	for i, src := range sources {
		paths[i] = src.Path
	}
	rows, err := client.SelectTSV(ctx, transcriptdb.Query{
		Name:   "marks-session-meta",
		SQL:    "SELECT path, name, toUnixTimestamp64Milli(start_ts) FROM " + client.DB() + ".files FINAL WHERE path IN {paths:Array(String)}",
		Params: map[string]string{"paths": transcriptdb.Strings(paths)},
	})
	if err != nil {
		return nil, err
	}
	meta := make(map[string]sessionFileMeta, len(rows))
	for _, row := range rows {
		if len(row) != 3 {
			return nil, fmt.Errorf("transcript index returned %d fields, want 3", len(row))
		}
		ms, err := strconv.ParseInt(row[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("transcript index start time: %w", err)
		}
		meta[row[0]] = sessionFileMeta{Name: row[1], First: time.UnixMilli(ms)}
	}
	// файлов, которых в индексе нет (свежая сессия), в карте нет: их
	// метаданные дочитываются из файла по одному, остальные — из индекса
	return meta, nil
}

type sessionFileMeta struct {
	Name  string
	First time.Time
}

type sessionMetaLookup func(string, []transcript.Source) (map[string]sessionFileMeta, error)

func runMarksDryRunWithLookup(opts marksOptions, lookup sessionMetaLookup, stderr io.Writer) (marksReport, error) {
	sources, err := transcript.AllSourcesWindow(opts.home, opts.since, opts.until, "", false, false)
	if err != nil {
		return marksReport{}, fmt.Errorf("list transcripts: %w", err)
	}
	report := marksReport{Since: opts.since, Until: opts.until, Sessions: opts.sessions, Reasons: map[string]int{}, Classes: map[string]int{}, RuleEnabled: opts.rule}
	metadata, lookupErr := lookup(opts.home, sources)
	if lookupErr != nil {
		fmt.Fprintf(stderr, "chooks marks-dryrun: transcript index: %v; reading transcript metadata from files instead\n", lookupErr)
		metadata = nil
	}
	var parsed []marksSession
	for _, src := range sources {
		meta, indexed := metadata[src.Path]
		if indexed {
			if sessionFileStartsAfter(meta, opts.until) {
				continue
			}
		} else {
			fullMeta, readErr := transcript.Read(src.Path, func([]byte) bool { return false }, func(transcript.Event) {})
			if readErr != nil {
				return report, fmt.Errorf("%s: %w", src.Path, readErr)
			}
			meta.Name = fullMeta.Name
		}
		if len(opts.sessions) > 0 && !sessionSelected(opts.sessions, meta.Name, src.ID) {
			continue
		}
		file, err := marks.ScanFile(src.Path, shortID(src.ID), opts.loc)
		if err != nil {
			return report, fmt.Errorf("%s: %w", src.Path, err)
		}
		parsed = append(parsed, marksSession{ID: shortID(src.ID), Name: meta.Name, File: file})
	}
	report.Files = len(parsed)
	var turns []marks.Turn
	for _, s := range parsed {
		report.Open += s.Open
		report.Bad += s.Bad
		if s.FirstBad != nil && report.FirstBad == "" {
			report.FirstBad = s.ID + " " + s.FirstBad.Error()
		}
		stats := marksSessionStats{ID: s.ID, Name: s.Name}
		for i := range s.Turns {
			if t := &s.Turns[i]; t.Written.Before(opts.since) || !opts.until.IsZero() && t.Written.After(opts.until) {
				continue
			}
			turns = append(turns, s.Turns[i])
			stats.Turns++
			if len(s.Turns[i].Marks) > 0 {
				stats.TurnsWithMarks++
			}
		}
		if opts.rule && stats.Turns > 0 {
			report.SessionStats = append(report.SessionStats, stats)
		}
	}
	sort.SliceStable(turns, func(i, j int) bool { return turns[i].Written.Before(turns[j].Written) })
	report.add(turns, opts.rule)
	return report, nil
}

func sessionFileStartsAfter(meta sessionFileMeta, until time.Time) bool {
	return !until.IsZero() && !meta.First.IsZero() && meta.First.After(until)
}

func sessionSelected(selectors []string, name, id string) bool {
	for _, selector := range selectors {
		if selector == name || len(selector) >= 8 && strings.HasPrefix(id, selector) {
			return true
		}
	}
	return false
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (r *marksReport) add(turns []marks.Turn, rule bool) {
	r.Turns = len(turns)
	for ti := range turns {
		t := &turns[ti]
		if len(t.Flags) > 0 {
			r.Flagged++
		}
		r.Flags = append(r.Flags, t.Flags...)
		if rule {
			r.RuleFlags = append(r.RuleFlags, t.RuleFlags...)
		}
		for fi := range t.Flags {
			for _, reason := range t.Flags[fi].Reasons {
				r.Reasons[reason]++
			}
		}
		for _, m := range t.Marks {
			r.Classes[m.Class]++
			if !m.Checked() {
				r.Skipped = append(r.Skipped, marks.Flag{Ref: t.Ref, Mark: m, LastDate: t.LastDate, Written: t.Written})
			}
		}
		if len(t.Unmarked) > 0 {
			r.Status.Turns++
		}
		lines := t.Lines()
		for _, i := range t.Unmarked {
			r.Status.Lines++
			if t.Covered {
				r.Status.Covered++
			}
			r.Status.Refs = append(r.Status.Refs, marksStatusRef{Ref: t.Ref, Text: marks.Short(lines[i], 120), Covered: t.Covered})
		}
	}
}

func clock(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(loc).Format("02.01 15:04:05")
}

func (r marksReport) print(w io.Writer, loc *time.Location) error {
	var b strings.Builder
	until := "сейчас"
	if !r.Until.IsZero() {
		until = clock(r.Until, loc)
	}
	sessions := "все"
	if len(r.Sessions) > 0 {
		sessions = strings.Join(r.Sessions, ", ")
	}
	fmt.Fprintf(&b, "Окно %s — %s, сессии: %s, файлов %d\n\n", clock(r.Since, loc), until, sessions, r.Files)
	fmt.Fprintf(&b, "Флаги (%d):\n", len(r.Flags))
	for i := range r.Flags {
		f := &r.Flags[i]
		fmt.Fprintf(&b, "%s  «%s» = %s  date %s  запись %s  %s  [%s]\n", f.Ref, f.Mark.Text, f.Mark.Time.In(loc).Format("15:04"),
			clock(f.LastDate, loc), clock(f.Written, loc), strings.Join(f.Reasons, ", "), f.Mark.Class)
	}
	if r.RuleEnabled {
		fmt.Fprintf(&b, "\nФлаги holdout-правила (%d):\n", len(r.RuleFlags))
		for i := range r.RuleFlags {
			f := &r.RuleFlags[i]
			fmt.Fprintf(&b, "%s  %s  «%s»  запись %s  %s\n", f.Ref, f.Reason, f.Mark.Text, clock(f.Written, loc), strings.TrimSpace(f.Text))
		}
	}
	fmt.Fprintf(&b, "\nНе сверялись (план, источник, цитата, другой день) (%d):\n", len(r.Skipped))
	for i := range r.Skipped {
		f := &r.Skipped[i]
		fmt.Fprintf(&b, "%s  «%s»  запись %s  [%s]\n", f.Ref, f.Mark.Text, clock(f.Written, loc), f.Mark.Class)
	}
	fmt.Fprintf(&b, "\nСтроки статуса без метки (%d):\n", r.Status.Lines)
	for _, s := range r.Status.Refs {
		note := ""
		if s.Covered {
			note = "  [в сообщении есть метка]"
		}
		fmt.Fprintf(&b, "%s  %s%s\n", s.Ref, s.Text, note)
	}
	fmt.Fprintf(&b, "\nИтоги:\n")
	fmt.Fprintf(&b, "  ходов %d, с флагом %d; флагов %d: %s\n", r.Turns, r.Flagged, len(r.Flags), counts(r.Reasons,
		marks.ReasonNoDate, marks.ReasonAfterDate, marks.ReasonAfterWrite))
	fmt.Fprintf(&b, "  метки по классам: %s\n", counts(r.Classes, marks.ClassStatus, marks.ClassText, marks.ClassPlan,
		marks.ClassSource, marks.ClassQuote, marks.ClassOther))
	fmt.Fprintf(&b, "  строк статуса без метки %d в %d ходах, из них %d в сообщениях с меткой в другой строке\n",
		r.Status.Lines, r.Status.Turns, r.Status.Covered)
	fmt.Fprintf(&b, "  ходов без конца (хук не срабатывал) %d, строк не разобрано %d\n", r.Open, r.Bad)
	if r.FirstBad != "" {
		fmt.Fprintf(&b, "  первая неразобранная: %s\n", r.FirstBad)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func counts(m map[string]int, keys ...string) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}
