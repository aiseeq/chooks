package claimcheck

// Мера раунда 4 io-freeze-user-freeze. Вход по хвосту совпадает с входом по
// всему файлу, когда результат вызова в окне, а сам вызов за ним (живой случай:
// копия транскрипта, CC_R4_LIVE=путь:строка); ответ, дописанный позже
// начала ожидания, находится без чтения истории; чтение на живых
// транскриптах ограничено (CC_R4_READ=пути через :)

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	r4Prompt = `{"type":"user","message":{"content":"original"}}` + "\n"
	r4Answer = `{"type":"assistant","message":{"content":[{"type":"text","text":"zebra"}]}}` + "\n"
	r4Call   = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"old","input":{"file":"file"}}]}}` + "\n"
	r4Result = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"old","content":"zebra"}]}}` + "\n"
	r4Turn   = `{"type":"system","subtype":"turn_duration"}` + "\n"
)

var (
	r4Q    = strings.ReplaceAll(r4Prompt, "original", "current")
	r4Big  = `{"type":"system","pad":"` + strings.Repeat("x", 1<<20) + `"}` + "\n"
	r4Hist = strings.Repeat(`{"type":"system"}`+"\n", 2050) + strings.ReplaceAll(r4Answer, "zebra", "early") +
		strings.ReplaceAll(r4Call, "old", "t1") + strings.ReplaceAll(r4Call, "old", "t2")
)

func r4Equal(t *testing.T, want, got *Input) {
	t.Helper()
	a, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) {
		return
	}
	var ma, mb map[string]json.RawMessage
	if err := json.Unmarshal(a, &ma); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &mb); err != nil {
		t.Fatal(err)
	}
	for k, v := range ma {
		if !bytes.Equal(v, mb[k]) {
			t.Errorf("%s: whole file %.300s, tail %.300s", k, v, mb[k])
		}
	}
}

func TestTailInputOutsideCallMatchesWholeFile(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r4.jsonl")
	prior := r4Call + r4Big + r4Hist + r4Result + r4Turn + r4Q
	if err := os.WriteFile(path, []byte(prior+r4Answer), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, opt := range []Options{{}, {LastMessage: true}} {
		want, err := BuildInput(ctx, path, strings.Count(prior, "\n")+1, opt)
		if err != nil {
			t.Fatal(err)
		}
		got, err := BuildInputAtOffset(ctx, path, int64(len(prior)), opt)
		if err != nil {
			t.Fatal(err)
		}
		r4Equal(t, want, got)
	}
}

// Ответ дописан в транскрипт уже после начала ожидания (Stop пришёл раньше
// записи): хук его находит, а первый проход не читает историю дальше
// tailscan.Max: предыдущий ответ с текстом в окне перекрывает всё раннее, и
// 64 МБ истории не читаются
func TestStopInputLateAnswerReadsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r4.jsonl")
	if err := os.WriteFile(path, []byte(r4Prompt+strings.Repeat(r4Big, 64)+r4Hist+r4Turn+r4Q), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_, _ = f.WriteString(r4Answer)
		_ = f.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	before := readChars(t)
	input, err := testHook(t, nil).stopInput(ctx, StopEvent{TranscriptPath: path, LastMessage: "zebra", Draft: "zebra"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if input.Answer != "zebra" || input.UserPrompt == nil || input.UserPrompt.Text != "current" {
		t.Fatalf("answer %q, prompt %+v", input.Answer, input.UserPrompt)
	}
	if read := readChars(t) - before; read > 8<<20 {
		t.Fatalf("read %d MB on a 64 MB history", read>>20)
	}
}

// Живой случай из сверки 30 транскриптов: f7.jsonl:4256 (копия)
func TestTailInputLiveOutsideCall(t *testing.T) {
	spec := os.Getenv("CC_R4_LIVE")
	if spec == "" {
		t.Skip("set CC_R4_LIVE=path:line")
	}
	i := strings.LastIndexByte(spec, ':')
	path := spec[:i]
	line, err := strconv.Atoi(spec[i+1:])
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	off, err := transcriptLineOffset(ctx, path, line)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range []Options{{}, {LastMessage: true}} {
		want, err := BuildInput(ctx, path, line, opt)
		if err != nil {
			t.Fatal(err)
		}
		got, err := BuildInputAtOffset(ctx, path, off, opt)
		if err != nil {
			t.Fatal(err)
		}
		r4Equal(t, want, got)
	}
}

// Путь хука на 5 последних ответах каждого файла читает не больше 160 МБ и в
// среднем не больше 48 МБ (f119dba: 4–130 МБ на последнем ответе)
func TestTailInputLiveReadBounded(t *testing.T) {
	list := os.Getenv("CC_R4_READ")
	if list == "" {
		t.Skip("set CC_R4_READ")
	}
	var total, n int64
	for path := range strings.SplitSeq(list, ":") {
		for _, off := range r4LastAnswers(t, path, 5) {
			before := readChars(t)
			if _, err := BuildInputAtOffset(context.Background(), path, off, Options{}); err != nil {
				t.Fatal(err)
			}
			read := readChars(t) - before
			total += read
			n++
			if read > 160<<20 {
				t.Errorf("%s@%d: read %d MB", filepath.Base(path), off, read>>20)
			}
		}
	}
	if n == 0 {
		t.Fatal("no answers")
	}
	t.Logf("answers %d, mean read %d MB", n, total/n>>20)
	if total/n > 48<<20 {
		t.Errorf("mean read %d MB > 48 MB", total/n>>20)
	}
}

func r4LastAnswers(t *testing.T, path string, k int) []int64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	start := max(info.Size()-16<<20, 0)
	buf := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil {
		t.Fatal(err)
	}
	var out []int64
	for pos := 0; pos < len(buf); {
		i := bytes.IndexByte(buf[pos:], '\n')
		if i < 0 {
			break
		}
		line := buf[pos : pos+i]
		if (start == 0 || pos > 0) && bytes.Contains(line, []byte(`"type":"assistant"`)) && bytes.Contains(line, []byte(`"type":"text"`)) {
			out = append(out, start+int64(pos))
		}
		pos += i + 1
	}
	return out[max(len(out)-k, 0):]
}
