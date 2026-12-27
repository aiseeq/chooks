package cloudsession

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLockTimeoutKeepsUserMessage(t *testing.T) {
	copyPath := filepath.Join(t.TempDir(), "copy")
	lockPath := copyPath + ".lock"
	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = (Launcher{Copy: copyPath}).lock(ctx)
	if err == nil || !strings.Contains(err.Error(), "копию "+copyPath+" держит другой запуск") {
		t.Fatalf("сообщение о занятой копии потеряно: %v", err)
	}
	if !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("не сохранилась причина срока: %v", err)
	}
}
