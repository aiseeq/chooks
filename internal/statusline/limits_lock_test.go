package statusline

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLockFileWaitsForOtherFileDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".limits.lock")
	holder, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		unlock, err := lockFile(path)
		if unlock != nil {
			unlock()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("замок взят до освобождения: %v", err)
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
		t.Fatal("замок не освободился")
	}
}
