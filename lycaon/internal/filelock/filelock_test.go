package filelock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExplicitUnlockReleasesWhileHandleStaysOpen(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "nested", "advisory.lock")

	f1, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(f1): %v", err)
	}
	defer func() { _ = f1.Close() }()

	f2, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(f2): %v", err)
	}
	defer func() { _ = f2.Close() }()

	locked, err := TryExclusive(f1)
	if err != nil || !locked {
		t.Fatalf("TryExclusive(f1) = (%v, %v), want (true, nil)", locked, err)
	}
	if got, err := TryExclusive(f2); err != nil || got {
		t.Fatalf("TryExclusive(f2) while f1 locked = (%v, %v), want (false, nil)", got, err)
	}
	if got, err := TryShared(f2); err != nil || got {
		t.Fatalf("TryShared(f2) while f1 exclusive = (%v, %v), want (false, nil)", got, err)
	}

	// Unlock f1 while keeping f1 open; f2 must immediately acquire exclusive ownership.
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	locked, err = TryExclusive(f2)
	if err != nil || !locked {
		t.Fatalf("TryExclusive(f2) after Unlock(f1) with f1 open = (%v, %v), want (true, nil)", locked, err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestSharedLocksBlockExclusiveUntilFinalRelease(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "shared.lock")

	s1, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(s1): %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(s2): %v", err)
	}
	defer func() { _ = s2.Close() }()

	ex, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(ex): %v", err)
	}
	defer func() { _ = ex.Close() }()

	if ok, err := TryShared(s1); err != nil || !ok {
		t.Fatalf("TryShared(s1) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := TryShared(s2); err != nil || !ok {
		t.Fatalf("TryShared(s2) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := TryExclusive(ex); err != nil || ok {
		t.Fatalf("TryExclusive(ex) with two shared holders = (%v, %v), want (false, nil)", ok, err)
	}

	if err := Unlock(s1); err != nil {
		t.Fatalf("Unlock(s1): %v", err)
	}
	if ok, err := TryExclusive(ex); err != nil || ok {
		t.Fatalf("TryExclusive(ex) with one shared holder remaining = (%v, %v), want (false, nil)", ok, err)
	}

	if err := Unlock(s2); err != nil {
		t.Fatalf("Unlock(s2): %v", err)
	}
	if ok, err := TryExclusive(ex); err != nil || !ok {
		t.Fatalf("TryExclusive(ex) after all shared holders unlocked = (%v, %v), want (true, nil)", ok, err)
	}
	if err := Unlock(ex); err != nil {
		t.Fatalf("Unlock(ex): %v", err)
	}
}

func TestCloseReleasesLockWithoutExplicitUnlock(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "close.lock")

	f1, err := Open(lockPath)
	if err != nil {
		t.Fatalf("Open(f1): %v", err)
	}
	if ok, err := TryExclusive(f1); err != nil || !ok {
		_ = f1.Close()
		t.Fatalf("TryExclusive(f1) = (%v, %v), want (true, nil)", ok, err)
	}

	f2, err := Open(lockPath)
	if err != nil {
		_ = f1.Close()
		t.Fatalf("Open(f2): %v", err)
	}
	defer func() { _ = f2.Close() }()

	if err := f1.Close(); err != nil {
		t.Fatalf("Close(f1): %v", err)
	}
	if ok, err := TryExclusive(f2); err != nil || !ok {
		t.Fatalf("TryExclusive(f2) after f1.Close() = (%v, %v), want (true, nil)", ok, err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
	// Closing f1 already invalidated its descriptor; ensure Unlock reports an error.
	if err := Unlock(f1); err == nil {
		t.Fatal("Unlock on closed file unexpectedly succeeded")
	}
	_ = os.Remove(lockPath)
}
