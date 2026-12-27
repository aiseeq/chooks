package claimcheck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func holdFlock(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestAcquireSlotBusyUntilContextEnds(t *testing.T) {
	dir := t.TempDir()
	holdFlock(t, filepath.Join(dir, "slot-0.lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := acquireSlot(ctx, dir, 1, 10*time.Millisecond)
	if !errors.Is(err, errQueueTimeout) {
		t.Fatalf("ожидалась ошибка очереди, получено %v", err)
	}
	if time.Since(started) < 60*time.Millisecond {
		t.Fatal("место сочли свободным до конца срока")
	}
}

func TestLockWithinBusyUntilContextEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "send.lock")
	holdFlock(t, path)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err := lockWithin(ctx, path)
	if !errors.Is(err, errQueueTimeout) {
		t.Fatalf("ожидалась ошибка очереди, получено %v", err)
	}
}

func TestWithFileLockWaitsForOtherFileDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	holder := holdFlock(t, path)
	called := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- withFileLock(path, func() error {
			close(called)
			return nil
		})
	}()
	select {
	case <-called:
		t.Fatal("функция выполнилась под занятой блокировкой")
	case <-time.After(50 * time.Millisecond):
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
	case <-time.After(30 * time.Second):
		t.Fatal("функция не дождалась блокировку")
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
