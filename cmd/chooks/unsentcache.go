package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/chooks/internal/hookctx"
	"github.com/aiseeq/chooks/internal/unsentcheck"
)

// sentCacheMax — больше сообщений в кэш не кладётся: за неделю у
// пользователя сотни, массовая синхронизация не держит память демона
const sentCacheMax = 20000

// reddySentCache — вывод reddy sent в памяти демона (тикет
// time-norm-job-chooks-unsent-check: вызов reddy стоит 0,3–2 с, p95 хука
// 1,4 с при планке 100 мс). В процессе CLI кэш живёт один вызов
var reddySentCache sentCache

// sentCache хранит последний успешный вывод reddy sent и ключ, снятый до
// его запуска: запись в базу во время чтения меняет ключ, и следующий
// вызов читает заново. Заполнение идёт под mutex: параллельный промах ждёт
// и берёт свежий результат, а старое чтение не перезаписывает новое
type sentCache struct {
	mu       sync.Mutex
	key      sentKey
	at       time.Time
	messages []unsentcheck.SentMessage
	ok       bool
	// prewarming — идёт фоновое обновление (prewarm): второе не стартует
	prewarming atomic.Bool
}

// fileStamp — mtime и размер файла; exists=false — файла нет
type fileStamp struct {
	mtime  time.Time
	size   int64
	exists bool
}

// sentKey — от чего зависит вывод reddy sent --offline: база Reddy и её
// журнал WAL (-shm — индекс журнала, меняется и при чтении, в ключ не
// входит), список пропуска чатов (путь из REDDY_SKIP и сам файл) и сам reddy
type sentKey struct {
	reddy, dbPath, skipPath string
	db, wal, skip           fileStamp
}

// load — сообщения из кэша, если ключ прежний и часы не шли назад (окно
// отбирается от Now, а кэш не знает сообщений раньше своего окна); иначе
// fill и, при успехе, кэш с ключом до fill. Ключ не снять — без кэша.
// Часы читаются под mutex: параллельные запросы берут его не по порядку
// своих Now, и Now запроса раньше метки — ещё не откат. Время стенное
// (Round снимает монотонное показание): по монотонному откат не виден
func (c *sentCache) load(clock func() time.Time, key func() (sentKey, error), fill func() ([]unsentcheck.SentMessage, error)) ([]unsentcheck.SentMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := clock().Round(0)
	k, keyErr := key()
	if keyErr == nil && c.ok && c.key == k && !now.Before(c.at) {
		return slices.Clone(c.messages), nil
	}
	messages, err := fill()
	if err != nil {
		return nil, err
	}
	c.ok = keyErr == nil && len(messages) <= sentCacheMax
	if c.ok {
		c.key, c.at, c.messages = k, now, slices.Clone(messages)
	} else {
		c.messages = nil
	}
	return messages, nil
}

// prewarm — фоновое обновление кэша, когда ключ сменился: Stop после записи
// в базу берёт готовый вывод, а не ждёт reddy (тикет
// time-norm-job-chooks-unsent-check-1214: днём любая запись в reddy.db
// сбрасывала кэш, и 5,6% Stop ждали reddy 0,6–2 с). Одновременно идёт одно
// обновление; ключ прежний — без запуска и без копии вывода, которую дал бы
// load. Ключ снова сверяет load под mutex: Stop, заполнивший кэш раньше,
// второго запуска не даёт. ran — reddy запускался
func (c *sentCache) prewarm(clock func() time.Time, key func() (sentKey, error), fill func() ([]unsentcheck.SentMessage, error)) (ran bool, err error) {
	if !c.prewarming.CompareAndSwap(false, true) {
		return false, nil
	}
	defer c.prewarming.Store(false)
	k, err := key()
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	fresh := c.ok && c.key == k
	c.mu.Unlock()
	if fresh {
		return false, nil
	}
	_, err = c.load(clock, key, func() ([]unsentcheck.SentMessage, error) {
		ran = true
		return fill()
	})
	return ran, err
}

// reddySentKey — ключ кэша по окружению запроса: база — в
// $HOME/.local/share/reddy (reddy store.DefaultDir), список пропуска — из
// REDDY_SKIP или $XDG_CONFIG_HOME/reddy/skip ($HOME/.config без него), как
// у reddy skip.Path; относительный путь — от каталога, где запустится reddy,
// а не от каталога демона
func reddySentKey(request hookctx.Context, reddy string) (sentKey, error) {
	home := request.Path(hookctx.EnvHome)
	if home == "" {
		return sentKey{}, errors.New("HOME не задан")
	}
	skipPath, ok := request.LookupEnv("REDDY_SKIP")
	if !ok {
		config := request.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(home, ".config")
		}
		skipPath = filepath.Join(config, "reddy", "skip")
	}
	if skipPath != "" && !filepath.IsAbs(skipPath) {
		skipPath = filepath.Join(request.ChildDir(), skipPath)
	}
	db := filepath.Join(home, ".local", "share", "reddy", "reddy.db")
	key := sentKey{reddy: reddy, dbPath: db, skipPath: skipPath}
	var err error
	for _, f := range []struct {
		path  string
		stamp *fileStamp
	}{{db, &key.db}, {db + "-wal", &key.wal}, {skipPath, &key.skip}} {
		if *f.stamp, err = stampOf(f.path); err != nil {
			return sentKey{}, err
		}
	}
	if !key.db.exists {
		return sentKey{}, errors.New("нет базы Reddy")
	}
	// пустой -wal держит любой открытый reddy, даже на чтение, и убирает
	// при закрытии: данных в нём нет, а ключ прыгал бы (промахи 09.12
	// 05:12–05:46). Данные после сброса WAL - в mtime самой базы
	if key.wal.size == 0 {
		key.wal = fileStamp{}
	}
	return key, nil
}

func stampOf(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, fmt.Errorf("stat %s: %w", path, err)
	}
	return fileStamp{mtime: info.ModTime(), size: info.Size(), exists: true}, nil
}
