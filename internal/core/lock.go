package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
)

// ErrLockBusy — блокировку держит другой процесс дольше, чем можно ждать
var ErrLockBusy = errors.New("locked by another process")

// LockFile берёт исключительный flock файла и ждёт его не дольше deadline.
// Хук ограничен таймаутом Claude Code: ожидание без срока за процессом,
// который держит блокировку (под свопом или остановленным), съело бы весь
// таймаут, и Claude Code выбросил бы вывод хука
func LockFile(ctx context.Context, file *os.File, deadline time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lockCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := filelock.LockFile(lockCtx, file, filelock.Exclusive); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: %w", file.Name(), ErrLockBusy)
		}
		return err
	}
	// Замок мог освободиться уже после отмены: снимет его вызывающий, закрыв файл
	return ctx.Err()
}
