package claimcheck

// Мера тикета io-freeze-user-freeze: вход судьи хука (BuildInputAtOffset)
// совпадает с входом по всему файлу (BuildInput) на пяти последних ответах
// каждого файла CC_EQUIV_FILES (через двоеточие; копии живых транскриптов,
// их готовит accept.sh мастера). Без переменной — пропуск

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestHookInputEquivalence(t *testing.T) {
	list := os.Getenv("CC_EQUIV_FILES")
	if list == "" {
		t.Skip("set CC_EQUIV_FILES")
	}
	same, diff := 0, 0
	for path := range strings.SplitSeq(list, ":") {
		type hit struct {
			line   int
			offset int64
		}
		var hits []hit
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReaderSize(f, 1<<20)
		var offset int64
		for n := 1; ; n++ {
			b, err := r.ReadBytes('\n')
			if len(b) == 0 {
				break
			}
			if bytes.Contains(b, []byte(`"type":"assistant"`)) && bytes.Contains(b, []byte(`"type":"text"`)) {
				hits = append(hits, hit{n, offset})
			}
			offset += int64(len(b))
			if err != nil {
				break
			}
		}
		_ = f.Close()
		if len(hits) > 5 {
			hits = hits[len(hits)-5:]
		}
		for _, h := range hits {
			for _, opt := range []Options{{}, {LastMessage: true}} {
				want, err1 := BuildInput(context.Background(), path, h.line, opt)
				got, err2 := BuildInputAtOffset(context.Background(), path, h.offset, opt)
				if (err1 == nil) != (err2 == nil) {
					t.Logf("DIFF err %s:%d %v / %v", path, h.line, err1, err2)
					diff++
					continue
				}
				if err1 != nil {
					continue
				}
				a, _ := json.Marshal(want)
				b, _ := json.Marshal(got)
				if bytes.Equal(a, b) {
					same++
				} else {
					diff++
					var ma, mb map[string]json.RawMessage
					_ = json.Unmarshal(a, &ma)
					_ = json.Unmarshal(b, &mb)
					var keys []string
					for k := range ma {
						if !bytes.Equal(ma[k], mb[k]) {
							keys = append(keys, k)
						}
					}
					t.Logf("DIFF %s:%d last=%v len %d/%d keys %v", path, h.line, opt.LastMessage, len(a), len(b), keys)
				}
			}
		}
	}
	t.Logf("same %d diff %d", same, diff)
	if diff > 0 || same == 0 {
		t.Errorf("hook input differs from full-file input: same %d, diff %d", same, diff)
	}
}
