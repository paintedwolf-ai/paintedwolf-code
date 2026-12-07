//go:build unix

package db

import (
	"context"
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

func TestOpenCustomDatabasePathUnderSymlinkedParentDirectory(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	realDir := filepath.Join(base, "real-profile")
	linkDir := filepath.Join(base, "link-profile")
	testutil.FailErr(t, "mkdir real dir", os.Mkdir(realDir, 0o700))
	testutil.FailErr(t, "symlink parent dir", os.Symlink(realDir, linkDir))

	dbPath := filepath.Join(linkDir, "custom.db")
	store, err := Open(dbPath)
	testutil.FailErr(t, "open custom store path", err)
	t.Cleanup(func() { _ = store.Close() })

	assertPrivateStoreFiles(t, dbPath)
}

func TestOpenRefusesSymlinkSidecarWithoutTouchingTarget(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	dbPath := filepath.Join(base, "store.db")
	initial, err := Open(dbPath)
	testutil.FailErr(t, "open initial store", err)
	testutil.FailErr(t, "close initial store", initial.Close())

	outside := filepath.Join(base, "outside-target.txt")
	testutil.FailErr(t, "write outside target", os.WriteFile(outside, []byte("keep-mode"), 0o644))
	testutil.FailErr(t, "chmod outside target 0644", os.Chmod(outside, 0o644))

	sidecar := dbPath + "-shm"
	testutil.FailErr(t, "symlink -shm to outside target", os.Symlink(outside, sidecar))

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("Open succeeded with a symlinked -shm sidecar")
	}
	var incompatible *StoreIncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("Open error = %v, want StoreIncompatibleError", err)
	}
	if incompatible.Reason != RecoveryReasonStorageUnavailable {
		t.Fatalf("reason = %q, want %q", incompatible.Reason, RecoveryReasonStorageUnavailable)
	}

	// Verify the symlink target's permissions were NOT altered and the sidecar was NOT deleted.
	targetInfo, err := os.Stat(outside)
	testutil.FailErr(t, "stat outside target", err)
	if got := targetInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("outside target mode = %04o, want untouched 0644", got)
	}
	linkInfo, err := os.Lstat(sidecar)
	testutil.FailErr(t, "lstat symlink sidecar", err)
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("sidecar mode = %v, want preserved symlink", linkInfo.Mode())
	}
}

func TestOpenRefusesNonRegularSidecarWithoutTouchingMode(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	dbPath := filepath.Join(base, "store.db")
	initial, err := Open(dbPath)
	testutil.FailErr(t, "open initial store", err)
	testutil.FailErr(t, "close initial store", initial.Close())

	sidecar := dbPath + "-shm"
	testutil.FailErr(t, "mkfifo -shm", syscall.Mkfifo(sidecar, 0o644))
	testutil.FailErr(t, "chmod fifo 0644", os.Chmod(sidecar, 0o644))

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("Open succeeded with a FIFO -shm sidecar")
	}
	var incompatible *StoreIncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("Open error = %v, want StoreIncompatibleError", err)
	}
	if incompatible.Reason != RecoveryReasonStorageUnavailable {
		t.Fatalf("reason = %q, want %q", incompatible.Reason, RecoveryReasonStorageUnavailable)
	}

	fifoInfo, err := os.Lstat(sidecar)
	testutil.FailErr(t, "lstat fifo sidecar", err)
	if got := fifoInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("fifo sidecar mode = %04o, want untouched 0644", got)
	}
}

func TestOpenRefusesHardLinkedSidecarWithoutTouchingTarget(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	dbPath := filepath.Join(base, "store.db")
	initial, err := Open(dbPath)
	testutil.FailErr(t, "open initial store", err)
	testutil.FailErr(t, "close initial store", initial.Close())

	outside := filepath.Join(base, "outside-hardlink-target.txt")
	testutil.FailErr(t, "write outside target", os.WriteFile(outside, []byte("keep-mode"), 0o644))
	testutil.FailErr(t, "chmod outside target 0644", os.Chmod(outside, 0o644))

	sidecar := dbPath + "-shm"
	testutil.FailErr(t, "hardlink -shm to outside target", os.Link(outside, sidecar))

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("Open succeeded with a hard-linked -shm sidecar")
	}
	var incompatible *StoreIncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("Open error = %v, want StoreIncompatibleError", err)
	}
	if incompatible.Reason != RecoveryReasonStorageUnavailable {
		t.Fatalf("reason = %q, want %q", incompatible.Reason, RecoveryReasonStorageUnavailable)
	}

	targetInfo, err := os.Stat(outside)
	testutil.FailErr(t, "stat outside hardlink target", err)
	if got := targetInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("outside hardlink target mode = %04o, want untouched 0644", got)
	}
	if _, err := os.Lstat(sidecar); err != nil {
		t.Fatalf("hard-linked sidecar unexpectedly removed: %v", err)
	}
}

func TestOpenFailureAfterEmptyCreateAllowsCleanRetry(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	dbPath := filepath.Join(t.TempDir(), "retry.db")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := OpenWithOptions(canceled, dbPath, UpgradeHooks{}, StoreOptions{}); err == nil {
		t.Fatal("OpenWithOptions succeeded with canceled context")
	}

	info, err := os.Stat(dbPath)
	testutil.FailErr(t, "stat prepared empty store after canceled open", err)
	if info.Size() != 0 {
		t.Fatalf("prepared store size = %d, want 0", info.Size())
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("prepared store mode = %04o, want 0600", got)
	}

	// Next retry must cleanly initialize the empty 0600 store without treating it as corrupt.
	store, err := Open(dbPath)
	testutil.FailErr(t, "retry open after canceled open", err)
	t.Cleanup(func() { _ = store.Close() })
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

func TestVerifyPrivateStoreFilesRejectsPermissiveAndLinkedSidecars(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	dbPath := filepath.Join(base, "store.db")
	testutil.FailErr(t, "write db", os.WriteFile(dbPath, []byte("x"), 0o600))
	testutil.FailErr(t, "chmod db 0600", os.Chmod(dbPath, 0o600))
	testutil.FailErr(t, "verify private db", verifyPrivateStoreFiles(dbPath))

	shmPath := dbPath + "-shm"
	testutil.FailErr(t, "write permissive -shm", os.WriteFile(shmPath, []byte("x"), 0o644))
	testutil.FailErr(t, "chmod permissive -shm", os.Chmod(shmPath, 0o644))
	if err := verifyPrivateStoreFiles(dbPath); err == nil {
		t.Fatal("verifyPrivateStoreFiles accepted 0644 -shm sidecar")
	}

	// Hard-linked 0600 sidecar must also be rejected without modifying the target.
	testutil.FailErr(t, "remove permissive -shm", os.Remove(shmPath))
	outside := filepath.Join(base, "outside.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("x"), 0o600))
	testutil.FailErr(t, "chmod outside 0600", os.Chmod(outside, 0o600))
	testutil.FailErr(t, "hardlink -shm", os.Link(outside, shmPath))
	if err := verifyPrivateStoreFiles(dbPath); err == nil {
		t.Fatal("verifyPrivateStoreFiles accepted hard-linked -shm sidecar")
	}
}
