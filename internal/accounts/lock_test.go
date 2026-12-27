package accounts

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFlockUsesSharedFileLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rotation.lock")
	holder, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := flock(path, false); err != nil || ok {
		t.Fatalf("занятый замок: ok=%v, err=%v", ok, err)
	}

	got := make(chan error, 1)
	go func() {
		unlock, ok, err := flock(path, true)
		if unlock != nil {
			unlock()
		}
		if err == nil && !ok {
			err = os.ErrInvalid
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("ожидающий замок взят до освобождения: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ожидающий замок не освободился")
	}
}
