package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/transcript"
	"github.com/aiseeq/chooks/internal/marks"
)

// writeMarksSession кладёт транскрипт сессии name с ходом без date и
// следующими ходами more (время записи UTC, итоговое сообщение)
func writeMarksSession(t *testing.T, home, uuid, name, utc, final string, more ...[2]string) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "-home-u")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{`{"type":"agent-name","agentName":"` + name + `"}`}
	for _, turn := range append([][2]string{{utc, final}}, more...) {
		text, err := json.Marshal(turn[1])
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines,
			`{"type":"user","promptId":"p1","timestamp":"`+turn[0]+`","message":{"role":"user","content":"проверь"}}`,
			`{"type":"assistant","timestamp":"`+turn[0]+`","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":`+string(text)+`}]}}`,
			`{"type":"system","subtype":"turn_duration","timestamp":"`+turn[0]+`"}`)
	}
	if err := os.WriteFile(filepath.Join(dir, uuid+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func marksTestLookup(names map[string]string) sessionMetaLookup {
	return func(_ string, sources []transcript.Source) (map[string]sessionFileMeta, error) {
		out := make(map[string]sessionFileMeta, len(sources))
		for _, src := range sources {
			out[src.Path] = sessionFileMeta{Name: names[src.ID]}
		}
		return out, nil
	}
}

func TestMarksDryRunSessionsAndReport(t *testing.T) {
	home := t.TempDir()
	cet := time.FixedZone("CET", 3600)
	// у лида два файла (рестарт), третий — чужая сессия, четвёртый — вне окна
	writeMarksSession(t, home, "aaaaaaaa-1111-2222-3333-444444444444", "lead", "2026-12-08T11:41:47Z", "✅ Тикет, на 13:00 CET.\n⏳ Боец работает.")
	writeMarksSession(t, home, "bbbbbbbb-1111-2222-3333-444444444444", "lead", "2026-12-08T12:00:00Z", "✅ Перенёс на 22:20.")
	writeMarksSession(t, home, "cccccccc-1111-2222-3333-444444444444", "chooks-master", "2026-12-08T12:00:00Z", "✅ на 13:00")
	writeMarksSession(t, home, "dddddddd-1111-2222-3333-444444444444", "lead", "2026-11-01T12:00:00Z", "✅ на 13:00")
	opts := marksOptions{home: home, since: time.Date(2026, 12, 1, 0, 0, 0, 0, cet), sessions: []string{"lead"}, loc: cet}
	lookup := marksTestLookup(map[string]string{"aaaaaaaa": "lead", "bbbbbbbb": "lead", "cccccccc": "chooks-master", "dddddddd": "lead"})
	report, err := runMarksDryRunWithLookup(opts, lookup, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Files != 3 || report.Turns != 2 || report.Flagged != 1 || len(report.Flags) != 1 {
		t.Fatalf("report = %+v", report)
	}
	f := report.Flags[0]
	if f.Ref != "aaaaaaaa:3" || strings.Join(f.Reasons, ",") != marks.ReasonNoDate+","+marks.ReasonAfterWrite {
		t.Fatalf("flag = %+v", f)
	}
	if report.Reasons[marks.ReasonNoDate] != 1 || report.Reasons[marks.ReasonAfterWrite] != 1 || report.Classes[marks.ClassPlan] != 1 || len(report.Skipped) != 1 {
		t.Fatalf("counts = %v %v %v", report.Reasons, report.Classes, report.Skipped)
	}
	if report.Status.Lines != 2 || report.Status.Turns != 2 || report.Status.Covered != 1 || report.Status.Refs[0].Ref != "aaaaaaaa:3" {
		t.Fatalf("status = %+v", report.Status)
	}
	var out bytes.Buffer
	if err := report.print(&out, cet); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"aaaaaaaa:3  «на 13:00 CET» = 13:00  date —  запись 08.12 12:41:47  нет date, позже записи  [статус]",
		"bbbbbbbb:3  «на 22:20»  запись 08.12 13:00:00  [план]",
		"aaaaaaaa:3  ⏳ Боец работает.  [в сообщении есть метка]",
		"ходов 2, с флагом 1; флагов 1: нет date 1, позже date 0, позже записи 1",
		"сессии: lead, файлов 3",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	// без --session — все сессии; --until режет ходы по времени записи
	writeMarksSession(t, home, "eeeeeeee-1111-2222-3333-444444444444", "dream", "2026-12-08T11:00:00Z", "✅ на 12:00",
		[2]string{"2026-12-08T12:30:00Z", "✅ на 13:30"})
	opts.sessions = nil
	opts.until = time.Date(2026, 12, 8, 12, 50, 0, 0, cet)
	report, err = runMarksDryRunWithLookup(opts, marksTestLookup(map[string]string{
		"aaaaaaaa": "lead", "bbbbbbbb": "lead", "cccccccc": "chooks-master", "dddddddd": "lead", "eeeeeeee": "dream",
	}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Turns != 2 || report.Flags[0].Ref != "eeeeeeee:3" || report.Flags[1].Ref != "aaaaaaaa:3" {
		t.Fatalf("all sessions report = %+v", report)
	}
}

func TestMarksDryRunCommandJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeMarksSession(t, home, "aaaaaaaa-1111-2222-3333-444444444444", "lead", time.Now().UTC().Format(time.RFC3339), "✅ на 00:00 UTC")
	oldLookup := marksSessionMetadataLookup
	marksSessionMetadataLookup = marksTestLookup(map[string]string{"aaaaaaaa": "lead"})
	t.Cleanup(func() { marksSessionMetadataLookup = oldLookup })
	cmd := newMarksDryRunCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--since", "1h", "--session", "lead", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var report marksReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if report.Files != 1 || report.Turns != 1 || len(report.Sessions) != 1 {
		t.Fatalf("report = %s", out.String())
	}
	cmd = newMarksDryRunCmd()
	cmd.SetArgs([]string{"--since", "вчера"})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--since") {
		t.Fatalf("err = %v", err)
	}
}

func TestMarksDryRunIndexUnavailableFallsBackOnce(t *testing.T) {
	home := t.TempDir()
	writeMarksSession(t, home, "aaaaaaaa-1111-2222-3333-444444444444", "lead", "2026-12-08T11:41:47Z", "✅ на 13:00 CET")
	opts := marksOptions{home: home, since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), sessions: []string{"lead"}, loc: time.UTC}
	var stderr bytes.Buffer
	report, err := runMarksDryRunWithLookup(opts, func(string, []transcript.Source) (map[string]sessionFileMeta, error) {
		return nil, errors.New("stub index unavailable")
	}, &stderr)
	if err != nil || report.Files != 1 || report.Turns != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if got := strings.Count(stderr.String(), "transcript index:"); got != 1 {
		t.Fatalf("warning count=%d stderr=%q", got, stderr.String())
	}
}

func TestMarksDryRunUsesIndexedRenamedNameAndSkipsAfterUntil(t *testing.T) {
	home := t.TempDir()
	id := "aaaaaaaa-1111-2222-3333-444444444444"
	writeMarksSession(t, home, id, "old-name", "2026-12-01T10:00:00Z", "✅ на 10:01")
	path := filepath.Join(home, ".claude", "projects", "-home-u", id+".jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{"type":"agent-name","agentName":"new-name"}` + "\n")
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	writeMarksSession(t, home, "bbbbbbbb-1111-2222-3333-444444444444", "future", "2026-12-04T10:00:00Z", "✅ на 10:01")
	opts := marksOptions{home: home, since: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), until: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), sessions: []string{"new-name"}, loc: time.UTC}
	lookup := func(_ string, sources []transcript.Source) (map[string]sessionFileMeta, error) {
		out := make(map[string]sessionFileMeta, len(sources))
		for _, src := range sources {
			if src.ID == "aaaaaaaa" {
				out[src.Path] = sessionFileMeta{Name: "new-name", First: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
			} else {
				out[src.Path] = sessionFileMeta{Name: "future", First: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
			}
		}
		return out, nil
	}
	report, err := runMarksDryRunWithLookup(opts, lookup, &bytes.Buffer{})
	if err != nil || report.Files != 1 || report.Turns != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestMarksSessionFirstEventWindow(t *testing.T) {
	until := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		meta  sessionFileMeta
		until time.Time
		want  bool
	}{
		{"after", sessionFileMeta{First: until.Add(time.Nanosecond)}, until, true},
		{"at boundary", sessionFileMeta{First: until}, until, false},
		{"unknown", sessionFileMeta{}, until, false},
		{"no until", sessionFileMeta{First: until.Add(time.Hour)}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionFileStartsAfter(tc.meta, tc.until)
			if got != tc.want {
				t.Fatalf("sessionFileStartsAfter()=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestMarksSessionSelection(t *testing.T) {
	for _, tc := range []struct {
		selector string
		want     bool
	}{{"lead", true}, {"aaaaaaaa", true}, {"aaaaaaaa-1111", true}, {"other", false}, {"aaaaaaa", false}} {
		if got := sessionSelected([]string{tc.selector}, "lead", "aaaaaaaa-1111-2222-3333-444444444444"); got != tc.want {
			t.Errorf("selector %q = %v, want %v", tc.selector, got, tc.want)
		}
	}
}

// Файл, которого нет в индексе (свежая сессия), дочитывается из файла сам;
// остальные берут имя из индекса и не читаются ради него
func TestMarksDryRunReadsOnlyUnindexedFiles(t *testing.T) {
	home := t.TempDir()
	writeMarksSession(t, home, "aaaaaaaa-1111-2222-3333-444444444444", "lead", "2026-12-01T10:00:00Z", "✅ на 10:01")
	writeMarksSession(t, home, "bbbbbbbb-1111-2222-3333-444444444444", "lead", "2026-12-01T11:00:00Z", "✅ на 11:01")
	opts := marksOptions{home: home, since: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), sessions: []string{"lead"}, loc: time.UTC}
	lookup := func(_ string, sources []transcript.Source) (map[string]sessionFileMeta, error) {
		out := map[string]sessionFileMeta{}
		for _, src := range sources {
			if src.ID == "aaaaaaaa" {
				out[src.Path] = sessionFileMeta{Name: "lead", First: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
			}
		}
		return out, nil
	}
	var stderr bytes.Buffer
	report, err := runMarksDryRunWithLookup(opts, lookup, &stderr)
	if err != nil || report.Files != 2 || report.Turns != 2 || stderr.Len() != 0 {
		t.Fatalf("report=%+v err=%v stderr=%q", report, err, stderr.String())
	}
}
