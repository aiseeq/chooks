package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/unsentcheck"
)

var cacheNow = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func fixedKey(k sentKey) func() (sentKey, error) {
	return func() (sentKey, error) { return k, nil }
}

func countingFill(calls *atomic.Int32, n int) func() ([]unsentcheck.SentMessage, error) {
	return func() ([]unsentcheck.SentMessage, error) {
		calls.Add(1)
		return make([]unsentcheck.SentMessage, n), nil
	}
}

// Ключ прежний — reddy не запускается и через 5 минут; часы назад —
// промах: кэш не знает сообщений раньше своего окна (сценарии 1–2 противника)
func TestSentCacheHitAndClockBack(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	for _, now := range []time.Time{cacheNow, cacheNow.Add(5 * time.Minute)} {
		if _, err := c.load(now, key, countingFill(&calls, 3)); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("запусков reddy при прежнем ключе: %d, want 1", calls.Load())
	}
	if _, err := c.load(cacheNow.Add(-time.Hour), key, countingFill(&calls, 3)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("часы назад: запусков %d, want 2", calls.Load())
	}
}

// Запись в базу во время чтения: ключ снят до reddy, после записи он
// другой — следующий вызов читает заново (сценарий 3)
func TestSentCacheKeyBeforeFill(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	size := int64(1)
	key := func() (sentKey, error) { return sentKey{db: fileStamp{size: size, exists: true}}, nil }
	fill := func() ([]unsentcheck.SentMessage, error) {
		calls.Add(1)
		size++ // синхронизация Reddy пишет, пока reddy sent читает
		return nil, nil
	}
	for range 2 {
		if _, err := c.load(cacheNow, key, fill); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("запусков после записи во время чтения: %d, want 2", calls.Load())
	}
}

// Параллельные промахи с одним ключом — один запуск reddy, второй вызов
// ждёт и берёт результат первого (сценарий 4)
func TestSentCacheConcurrentMiss(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	fill := func() ([]unsentcheck.SentMessage, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return make([]unsentcheck.SentMessage, 2), nil
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if got, err := c.load(cacheNow, key, fill); err != nil || len(got) != 2 {
				t.Errorf("load: %d сообщений, %v", len(got), err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("запусков при параллельных промахах: %d, want 1", calls.Load())
	}
}

// Сбой reddy, ключ не снят, вывод больше предела — в кэш не идут
// (сценарий 7 и сбои)
func TestSentCacheNotStored(t *testing.T) {
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	cases := []struct {
		name string
		key  func() (sentKey, error)
		fill func(*atomic.Int32) func() ([]unsentcheck.SentMessage, error)
	}{
		{"сбой reddy", key, func(calls *atomic.Int32) func() ([]unsentcheck.SentMessage, error) {
			return func() ([]unsentcheck.SentMessage, error) { calls.Add(1); return nil, errors.New("killed") }
		}},
		{"ключ не снят", func() (sentKey, error) { return sentKey{}, errors.New("нет базы") }, func(calls *atomic.Int32) func() ([]unsentcheck.SentMessage, error) {
			return countingFill(calls, 1)
		}},
		{"больше предела", key, func(calls *atomic.Int32) func() ([]unsentcheck.SentMessage, error) {
			return countingFill(calls, sentCacheMax+1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c sentCache
			var calls atomic.Int32
			for range 2 {
				_, _ = c.load(cacheNow, tc.key, tc.fill(&calls))
			}
			if calls.Load() != 2 {
				t.Fatalf("запусков: %d, want 2", calls.Load())
			}
		})
	}
}

// Ключ меняется от базы, журнала WAL, файла и пути пропуска (REDDY_SKIP),
// но не от -shm: он меняется и при чтении (сценарии 5–6)
func TestReddySentKey(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "reddy")
	db := filepath.Join(dir, "reddy.db")
	skip := filepath.Join(home, ".config", "reddy", "skip")
	for _, p := range []string{db, skip} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	request := func(env ...string) hookctx.Context {
		return hookctx.New(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, append([]string{"HOME=" + home}, env...), home, 1, 1)
	}
	keyOf := func(r hookctx.Context) sentKey {
		t.Helper()
		k, err := reddySentKey(r, "/bin/reddy")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	base := keyOf(request())
	if base.skipPath != skip || !base.skip.exists {
		t.Fatalf("путь пропуска по умолчанию: %+v", base)
	}
	if err := os.WriteFile(db+"-shm", []byte("shm"), 0o600); err != nil {
		t.Fatal(err)
	}
	if keyOf(request()) != base {
		t.Error("-shm изменил ключ")
	}
	// пустой -wal держит любой открытый reddy, даже на чтение (замер 09.12
	// 06:04): данных в нём нет
	if err := os.WriteFile(db+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if keyOf(request()) != base {
		t.Error("пустой -wal изменил ключ")
	}
	if keyOf(request("REDDY_SKIP="+filepath.Join(home, "other"))) == base {
		t.Error("REDDY_SKIP не изменил ключ")
	}
	for _, p := range []string{db + "-wal", skip, db} {
		before := keyOf(request())
		if err := os.WriteFile(p, []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if keyOf(request()) == before {
			t.Errorf("%s изменён, ключ прежний", filepath.Base(p))
		}
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if _, err := reddySentKey(request(), "/bin/reddy"); err == nil {
		t.Error("без базы Reddy ключ снят")
	}
}
