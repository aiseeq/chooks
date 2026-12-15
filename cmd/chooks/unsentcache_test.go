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

func at(now time.Time) func() time.Time {
	return func() time.Time { return now }
}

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
		if _, err := c.load(at(now), key, countingFill(&calls, 3)); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("запусков reddy при прежнем ключе: %d, want 1", calls.Load())
	}
	if _, err := c.load(at(cacheNow.Add(-time.Second)), key, countingFill(&calls, 3)); err != nil {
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
		if _, err := c.load(at(cacheNow), key, fill); err != nil {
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
			if got, err := c.load(at(cacheNow), key, fill); err != nil || len(got) != 2 {
				t.Errorf("load: %d сообщений, %v", len(got), err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("запусков при параллельных промахах: %d, want 1", calls.Load())
	}
}

// Часы читаются под mutex: запрос, ждущий чужого чтения, свою метку ещё не
// снял, и опоздавший не выглядит откатом часов (сценарий 4)
func TestSentCacheClockUnderLock(t *testing.T) {
	var c sentCache
	var calls, ticks atomic.Int32
	clock := func() time.Time { ticks.Add(1); return cacheNow }
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	var wg sync.WaitGroup
	fill := func() ([]unsentcheck.SentMessage, error) {
		calls.Add(1)
		wg.Go(func() {
			if _, err := c.load(clock, key, countingFill(&calls, 1)); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(50 * time.Millisecond)
		if ticks.Load() != 1 {
			t.Errorf("чтений часов до освобождения mutex: %d, want 1", ticks.Load())
		}
		return nil, nil
	}
	if _, err := c.load(clock, key, fill); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("запусков reddy: %d, want 1", calls.Load())
	}
}

// Метка кэша — стенное время: с монотонным показанием перевод системных
// часов назад не виден (сценарий 2)
func TestSentCacheWallClock(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	if _, err := c.load(time.Now, fixedKey(sentKey{}), countingFill(&calls, 1)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.at.String(), "m=") {
		t.Fatalf("метка кэша с монотонным показанием: %s", c.at)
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
				_, _ = c.load(at(cacheNow), tc.key, tc.fill(&calls))
			}
			if calls.Load() != 2 {
				t.Fatalf("запусков: %d, want 2", calls.Load())
			}
		})
	}
}

// Относительный REDDY_SKIP — от каталога запроса, как у самого reddy; базы
// разных HOME с одинаковыми метками — разные ключи (сценарий 5)
func TestReddySentKeyPaths(t *testing.T) {
	stamp := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	newHome := func() string {
		home := t.TempDir()
		db := filepath.Join(home, ".local", "share", "reddy", "reddy.db")
		if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(db, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return home
	}
	keyOf := func(home, dir, skip string) sentKey {
		t.Helper()
		r := hookctx.New(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, []string{"HOME=" + home, "REDDY_SKIP=" + skip}, dir, 1, 1)
		k, err := reddySentKey(r, "/bin/reddy")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	home, dir := newHome(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "skip"), []byte("chat"), 0o600); err != nil {
		t.Fatal(err)
	}
	if k := keyOf(home, dir, "skip"); !k.skip.exists {
		t.Errorf("относительный REDDY_SKIP снят не из каталога запроса: %+v", k)
	}
	absent := filepath.Join(dir, "absent")
	if keyOf(home, dir, absent) == keyOf(newHome(), dir, absent) {
		t.Error("разные базы с одинаковыми метками дали один ключ")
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

// Прогрев: ключ сменился — один запуск, Stop с тем же ключом берёт готовое;
// ключ прежний — без запуска (тикет time-norm-job-chooks-unsent-check-1214)
func TestSentCachePrewarm(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	k1 := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	k2 := fixedKey(sentKey{db: fileStamp{size: 2, exists: true}})
	for i, step := range []struct {
		key     func() (sentKey, error)
		ran     bool
		calls   int32
		comment string
	}{
		{k1, true, 1, "пустой кэш"},
		{k1, false, 1, "ключ прежний"},
		{k2, true, 2, "база сменилась"},
	} {
		ran, err := c.prewarm(at(cacheNow), step.key, countingFill(&calls, 3))
		if err != nil {
			t.Fatal(err)
		}
		if ran != step.ran || calls.Load() != step.calls {
			t.Fatalf("шаг %d (%s): ran=%v, запусков %d, want %v, %d", i, step.comment, ran, calls.Load(), step.ran, step.calls)
		}
	}
	got, err := c.load(at(cacheNow.Add(time.Minute)), k2, countingFill(&calls, 3))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || calls.Load() != 2 {
		t.Fatalf("Stop после прогрева: сообщений %d, запусков %d, want 3, 2", len(got), calls.Load())
	}
}

// Stop опередил прогрев (сценарий 1 противника): Stop заполнил кэш, прогрев
// с тем же ключом — без второго запуска, и пока Stop читает, и после
func TestSentCachePrewarmAfterStop(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	release, entered := make(chan struct{}), make(chan struct{})
	stopDone := make(chan error, 1)
	go func() {
		_, err := c.load(at(cacheNow), key, func() ([]unsentcheck.SentMessage, error) {
			close(entered)
			<-release
			return countingFill(&calls, 1)()
		})
		stopDone <- err
	}()
	<-entered
	prewarmDone := make(chan bool, 1)
	go func() {
		ran, err := c.prewarm(at(cacheNow), key, countingFill(&calls, 1))
		if err != nil {
			t.Error(err)
		}
		prewarmDone <- ran
	}()
	close(release)
	if err := <-stopDone; err != nil {
		t.Fatal(err)
	}
	if ran := <-prewarmDone; ran || calls.Load() != 1 {
		t.Fatalf("прогрев во время Stop: ran=%v, запусков %d, want false, 1", ran, calls.Load())
	}
}

// Второй прогрев во время первого не стартует и не ждёт его
func TestSentCachePrewarmSingle(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	key := fixedKey(sentKey{db: fileStamp{size: 1, exists: true}})
	release, entered := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := c.prewarm(at(cacheNow), key, func() ([]unsentcheck.SentMessage, error) {
			close(entered)
			<-release
			return countingFill(&calls, 1)()
		})
		first <- err
	}()
	<-entered
	second := make(chan error, 1)
	go func() {
		ran, err := c.prewarm(at(cacheNow), fixedKey(sentKey{db: fileStamp{size: 2, exists: true}}), countingFill(&calls, 1))
		if err == nil && ran {
			err = errors.New("второй прогрев запустил reddy")
		}
		second <- err
	}()
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("второй прогрев ждёт первый")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("запусков %d, want 1", calls.Load())
	}
}

// Ключ не снять — прогрев без запуска, с ошибкой для лога
func TestSentCachePrewarmKeyError(t *testing.T) {
	var c sentCache
	var calls atomic.Int32
	ran, err := c.prewarm(at(cacheNow), func() (sentKey, error) { return sentKey{}, errors.New("нет базы Reddy") }, countingFill(&calls, 1))
	if err == nil || ran || calls.Load() != 0 {
		t.Fatalf("ran=%v err=%v запусков %d", ran, err, calls.Load())
	}
}
