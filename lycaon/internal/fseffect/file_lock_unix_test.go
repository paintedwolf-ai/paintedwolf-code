//go:build unix

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileLockExclusiveCreateTryAndUnlock(t *testing.T) {
	t.Parallel()

	if !SupportsFileLock() {
		t.Fatal("SupportsFileLock must be true on unix")
	}
	var nilLock *FileLock
	if err := nilLock.Unlock(); err != nil {
		t.Fatalf("nil FileLock.Unlock: %v", err)
	}

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "parent.lock")
	parent, err := LockFile(lockPath)
	if err != nil {
		t.Fatalf("LockFile: %v", err)
	}
	if _, err := TryLockFile(lockPath); !errors.Is(err, ErrFileLockBusy) {
		t.Fatalf("TryLockFile while held: got %v, want ErrFileLockBusy", err)
	}
	if err := parent.Unlock(); err != nil {
		t.Fatalf("parent.Unlock: %v", err)
	}
	if err := parent.Unlock(); err != nil {
		t.Fatalf("double Unlock: %v", err)
	}

	reacquired, err := TryLockFile(lockPath)
	if err != nil {
		t.Fatalf("TryLockFile after unlock: %v", err)
	}
	if err := reacquired.Unlock(); err != nil {
		t.Fatalf("reacquired.Unlock: %v", err)
	}

	exclPath := filepath.Join(dir, "sibling.lease")
	excl, err := CreateExclusiveFileLock(exclPath)
	if err != nil {
		t.Fatalf("CreateExclusiveFileLock: %v", err)
	}
	if _, err := CreateExclusiveFileLock(exclPath); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate CreateExclusiveFileLock: got %v, want os.ErrExist", err)
	}
	if _, err := TryLockFile(exclPath); !errors.Is(err, ErrFileLockBusy) {
		t.Fatalf("TryLockFile on exclusive lease: got %v, want ErrFileLockBusy", err)
	}
	if err := excl.Unlock(); err != nil {
		t.Fatalf("excl.Unlock: %v", err)
	}
}
