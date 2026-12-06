//go:build unix

package db

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func assertPrivateStoreFiles(t *testing.T, dbPath string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		path := dbPath + suffix
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat "+filepath.Base(path), err)
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", filepath.Base(path), got)
		}
	}
}

func TestOpenDatabaseAndSidecarsFileMode0600UnderAmbientUmask022(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	dir := filepath.Join(t.TempDir(), "profile")
	dbPath := filepath.Join(dir, "store.db")

	store, err := Open(dbPath)
	testutil.FailErr(t, "open fresh store", err)

	dirInfo, err := os.Stat(dir)
	testutil.FailErr(t, "stat profile dir", err)
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("profile dir mode = %04o, want 0700", got)
	}
	assertPrivateStoreFiles(t, dbPath)

	testutil.FailErr(t, "close fresh store", store.Close())

	// Reopen under ambient umask 0022 and write so SQLite regenerates -wal and -shm.
	reopened, err := Open(dbPath)
	testutil.FailErr(t, "reopen store", err)
	t.Cleanup(func() { _ = reopened.Close() })

	_, err = reopened.ExecContext(t.Context(), `
		INSERT INTO projects (id, last_opened_at, created_at)
		VALUES ('reopen-mode-check', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "write after reopen", err)
	assertPrivateStoreFiles(t, dbPath)
}

func TestOpenTightensPermissiveExistingStoreAndSidecarsUnderAmbientUmask022(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	dbPath := filepath.Join(t.TempDir(), "store.db")
	initial, err := Open(dbPath)
	testutil.FailErr(t, "open initial store", err)
	testutil.FailErr(t, "close initial store", initial.Close())

	// Simulate an existing profile with permissive 0644 database and -shm modes.
	testutil.FailErr(t, "chmod db 0644", os.Chmod(dbPath, 0o644))
	testutil.FailErr(t, "seed permissive -shm", os.WriteFile(dbPath+"-shm", nil, 0o644))
	testutil.FailErr(t, "chmod -shm 0644", os.Chmod(dbPath+"-shm", 0o644))

	reopened, err := Open(dbPath)
	testutil.FailErr(t, "reopen permissive store", err)
	t.Cleanup(func() { _ = reopened.Close() })

	_, err = reopened.ExecContext(t.Context(), `
		INSERT INTO projects (id, last_opened_at, created_at)
		VALUES ('tighten-mode-check', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "write after tightening", err)
	assertPrivateStoreFiles(t, dbPath)
}

func TestOpenRejectsUnwritableStoreDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	dir := filepath.Join(t.TempDir(), "readonly")
	testutil.FailErr(t, "mkdir readonly", os.Mkdir(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err := Open(filepath.Join(dir, "store.db"))
	if err == nil {
		t.Fatal("Open succeeded in a read-only directory")
	}
	var incompatible *StoreIncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("Open error = %v, want StoreIncompatibleError", err)
	}
	if incompatible.Reason != RecoveryReasonStorageUnavailable {
		t.Fatalf("reason = %q, want %q", incompatible.Reason, RecoveryReasonStorageUnavailable)
	}
}
