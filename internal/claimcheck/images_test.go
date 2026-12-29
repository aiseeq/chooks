package claimcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDropImages(t *testing.T) {
	data := strings.Repeat("iVBOR+/8", imageMinSize/8)
	for _, tc := range []struct{ name, record, want string }{
		{"screenshot", `{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","data":"` + data + `","media_type":"image/png"}},{"type":"text","text":"снимок"}]}}`,
			`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","data":"","media_type":"image/png"}},{"type":"text","text":"снимок"}]}}`},
		{"media type first, two images", `{"a":[{"type":"base64","media_type":"image/png","data":"` + data + `"},{"type":"base64","media_type":"image/jpeg","data":"` + data + data + `"}]}`,
			`{"a":[{"type":"base64","media_type":"image/png","data":""},{"type":"base64","media_type":"image/jpeg","data":""}]}`},
		{"file read", `{"toolUseResult":{"type":"image","file":{"base64":"` + data + `","type":"image/png"}}}`, `{"toolUseResult":{"type":"image","file":{"base64":"","type":"image/png"}}}`},
		{"quoted in a text", `{"text":"{\"type\":\"base64\",\"data\":\"` + data + `\"}"}`, ""},
		{"input of a call", `{"content":[{"type":"tool_use","input":{"file":{"base64":"` + data + `"}}}]}`, ""},
		{"input of a call, spaced", `{"content":[{"type": "tool_use","input":{"file":{"base64":"` + data + `"}}}]}`, ""},
		{"escaped quote in the value", `{"file":{"base64":"` + data + `\"tail"}}`, ""},
		{"short", `{"source":{"type":"base64","data":"iVBOR"},"pad":"` + data + `"}`, ""},
		{"no closing quote", `{"source":{"type":"base64","data":"` + data, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == "" {
				tc.want = tc.record
			}
			if got := string(dropImages([]byte(tc.record))); got != tc.want {
				t.Fatalf("got %.300s\nwant %.300s", got, tc.want)
			}
		})
	}
}

// heapPeakReader отдаёт data и на каждых step прочитанных байтах замеряет живую память
type heapPeakReader struct {
	data        string
	step, next  int64
	start, peak uint64
}

func (r *heapPeakReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.next {
		r.next = off + r.step
		r.peak = max(r.peak, liveHeap())
	}
	return strings.NewReader(r.data).ReadAt(p, off) //nolint:wrapcheck // io.EOF вызывающий сравнивает
}

func liveHeap() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Окно с картинками читается по записи: целиком в памяти оно не оказывается и во время чтения
func TestExpandTailRowsReadsByRecord(t *testing.T) {
	const images, size = 64, 512 << 10
	data := strings.Repeat(`{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"`+strings.Repeat("A", size)+`","media_type":"image/png"}}]}}`+"\n", images)
	r := &heapPeakReader{data: data, step: 4 << 20, start: liveHeap()}
	end := int64(len(data))
	rows, _, _, err := expandTailRows(context.Background(), r, end, end, end, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != images {
		t.Errorf("%d rows, want %d", len(rows), images)
	}
	if grown, limit := int64(r.peak)-int64(r.start), end/4; grown > limit {
		t.Errorf("%d bytes held while reading a window of %d", grown, end)
	}
}

// Длинный ход со снимками: вход тот же, что без них, начало хода найдено там же,
// а картинки в памяти не остаются
func TestBuildInputDoesNotKeepImages(t *testing.T) {
	ctx := context.Background()
	const images, size = 40, 256 << 10
	write := func(data string) (path string, turn, answer int64) {
		t.Helper()
		var b strings.Builder
		for i := range contextWindowLines + 50 {
			fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-01-01T09:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":"запись %d"}]}}`+"\n", i)
		}
		b.WriteString(`{"type":"system","subtype":"turn_duration","timestamp":"2026-01-01T09:59:00Z"}` + "\n")
		turn = int64(b.Len())
		b.WriteString(`{"type":"user","origin":{"kind":"human"},"timestamp":"2026-01-01T10:00:00Z","message":{"role":"user","content":"проверь экран"}}` + "\n")
		for i := range images {
			fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-01-01T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"u%d","name":"Read","input":{"file_path":"/tmp/%d.png"}}]}}`+"\n", i, i)
			fmt.Fprintf(&b, `{"type":"user","timestamp":"2026-01-01T10:01:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"u%d","content":[{"type":"image","source":{"type":"base64","data":"%s","media_type":"image/png"}},{"type":"text","text":"экран %d открылся"}]}]},"toolUseResult":{"type":"image","file":{"base64":"%s"}}}`+"\n", i, data, i, data)
		}
		answer = int64(b.Len())
		b.WriteString(`{"type":"assistant","timestamp":"2026-01-01T10:02:00Z","message":{"role":"assistant","content":[{"type":"text","text":"Экран 7 открылся."}]}}` + "\n")
		path = filepath.Join(t.TempDir(), "session.jsonl")
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		return path, turn, answer
	}
	encode := func(path string, turn, answer int64) string {
		t.Helper()
		in, err := BuildInputAtOffset(ctx, path, answer, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if in.TurnOffset != turn {
			t.Errorf("turn offset %d, want %d", in.TurnOffset, turn)
		}
		out, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	path, turn, answer := write(strings.Repeat("A", size))
	got := encode(path, turn, answer)
	if want := encode(write("")); got != want {
		t.Errorf("images changed the input:\n%.600s\nwant\n%.600s", got, want)
	}
	if !strings.Contains(got, "экран 7 открылся") {
		t.Errorf("the turn is not in the input: %.600s", got)
	}

	before := liveHeap()
	rows, _, err := readTailRows(ctx, path, answer, Options{})
	if err != nil {
		t.Fatal(err)
	}
	kept := int64(liveHeap()) - int64(before)
	runtime.KeepAlive(rows)
	if limit := int64(images * size / 2); kept > limit {
		t.Errorf("%d bytes kept for a turn with %d bytes of images", kept, 2*images*size)
	}
}
