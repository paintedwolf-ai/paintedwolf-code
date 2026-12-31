package extensionstate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestJournalRecoverReportsConflictAndAllowsSubsequentChanges(t *testing.T) {
	t.Run("desired modified in between keeps both files, settles with notice once, and unblocks same and other project", testJournalRecoverDesiredConflict)
	t.Run("lock modified in between keeps desired untouched and settles with notice", testJournalRecoverLockConflict)
	t.Run("partial staged write with no external edit restores cleanly", testJournalRecoverPartialWrite)
}

func testJournalRecoverDesiredConflict(t *testing.T) {
	ctx := t.Context()
	sqlDB := journalDB(t)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO projects(id, name, last_opened_at, created_at) VALUES('proj-2','P2','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed proj-2", err)
	j := NewSQLJournal(sqlDB)
	var notices []RecoveryConflictNotice
	j.OnConflict = func(_ context.Context, n RecoveryConflictNotice) {
		notices = append(notices, n)
	}
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	desiredPath := filepath.Join(dir1, "extensions.yaml")
	lockPath := filepath.Join(dir1, "extensions.lock.yaml")

	prevDesired := []byte("desired: old\n")
	nextDesired := []byte("desired: staged\n")
	editedDesired := []byte("desired: user-edit\n")
	prevLock := []byte("lock: old\n")
	nextLock := []byte("lock: staged\n")

	testutil.FailErr(t, "write edited desired", os.WriteFile(desiredPath, editedDesired, 0o600))
	testutil.FailErr(t, "write staged lock", os.WriteFile(lockPath, nextLock, 0o600))

	id, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir1,
		DesiredPath: desiredPath,
		LockPath:    lockPath,
		PrevDesired: prevDesired,
		NextDesired: nextDesired,
		PrevLock:    prevLock,
		NextLock:    nextLock,
	})
	testutil.FailErr(t, "begin", err)

	testutil.FailErr(t, "recover settled conflict", j.Recover(ctx, nil, nil))
	if journalPresent(t, sqlDB, id) {
		t.Fatal("conflicting operation remained pending in journal")
	}
	if len(notices) != 1 || notices[0].Path != desiredPath || notices[0].OperationID != id {
		t.Fatalf("conflict notices = %+v, want 1 notice for %s (%s)", notices, desiredPath, id)
	}
	gotDesired, readErr := os.ReadFile(desiredPath)
	testutil.FailErr(t, "read desired", readErr)
	if string(gotDesired) != string(editedDesired) {
		t.Fatalf("desired overwritten: got %q, want %q", gotDesired, editedDesired)
	}
	gotLock, readErr := os.ReadFile(lockPath)
	testutil.FailErr(t, "read lock", readErr)
	if string(gotLock) != string(nextLock) {
		t.Fatalf("lock modified despite desired conflict: got %q, want %q", gotLock, nextLock)
	}

	// Subsequent recovery succeeds cleanly with zero additional notices.
	testutil.FailErr(t, "recover after conflict closed", j.Recover(ctx, nil, nil))
	if len(notices) != 1 {
		t.Fatalf("conflict notice emitted more than once: %+v", notices)
	}

	// Later change in the SAME project succeeds.
	sameNext := []byte("desired: after-conflict\n")
	sameNextLock := []byte("lock: after-conflict\n")
	sameID, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir1,
		DesiredPath: desiredPath,
		LockPath:    lockPath,
		PrevDesired: editedDesired,
		NextDesired: sameNext,
		PrevLock:    nextLock,
		NextLock:    sameNextLock,
	})
	testutil.FailErr(t, "begin same project", err)
	testutil.FailErr(t, "write same desired", os.WriteFile(desiredPath, sameNext, 0o600))
	testutil.FailErr(t, "write same lock", os.WriteFile(lockPath, sameNextLock, 0o600))
	testutil.FailErr(t, "recover same project", j.Recover(ctx, nil, nil))
	if journalPresent(t, sqlDB, sameID) {
		t.Fatal("same-project operation remained pending after recover")
	}

	// Later change in ANOTHER project also succeeds.
	otherDesired := filepath.Join(dir2, "extensions.yaml")
	otherLock := filepath.Join(dir2, "extensions.lock.yaml")
	otherNext := []byte("desired: proj2\n")
	otherNextLock := []byte("lock: proj2\n")
	otherID, err := j.Begin(ctx, Operation{
		Scope:           api.ExtensionsScopeProject,
		ProjectID:       "proj-2",
		ProjectDir:      dir2,
		DesiredPath:     otherDesired,
		LockPath:        otherLock,
		PrevDesiredGone: true,
		PrevLockGone:    true,
		NextDesired:     otherNext,
		NextLock:        otherNextLock,
	})
	testutil.FailErr(t, "begin other project", err)
	testutil.FailErr(t, "write other desired", os.WriteFile(otherDesired, otherNext, 0o600))
	testutil.FailErr(t, "write other lock", os.WriteFile(otherLock, otherNextLock, 0o600))
	testutil.FailErr(t, "recover other project", j.Recover(ctx, nil, nil))
	if journalPresent(t, sqlDB, otherID) {
		t.Fatal("other-project operation remained pending after recover")
	}
}

func testJournalRecoverLockConflict(t *testing.T) {
	ctx := t.Context()
	sqlDB := journalDB(t)
	j := NewSQLJournal(sqlDB)
	var notices []RecoveryConflictNotice
	j.OnConflict = func(_ context.Context, n RecoveryConflictNotice) {
		notices = append(notices, n)
	}
	dir := t.TempDir()
	desiredPath := filepath.Join(dir, "extensions.yaml")
	lockPath := filepath.Join(dir, "extensions.lock.yaml")

	prevDesired := []byte("desired: old\n")
	nextDesired := []byte("desired: staged\n")
	prevLock := []byte("lock: old\n")
	nextLock := []byte("lock: staged\n")
	editedLock := []byte("lock: user-edit\n")

	testutil.FailErr(t, "write staged desired", os.WriteFile(desiredPath, nextDesired, 0o600))
	testutil.FailErr(t, "write edited lock", os.WriteFile(lockPath, editedLock, 0o600))

	id, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir,
		DesiredPath: desiredPath,
		LockPath:    lockPath,
		PrevDesired: prevDesired,
		NextDesired: nextDesired,
		PrevLock:    prevLock,
		NextLock:    nextLock,
	})
	testutil.FailErr(t, "begin", err)

	testutil.FailErr(t, "recover settled lock conflict", j.Recover(ctx, nil, nil))
	if journalPresent(t, sqlDB, id) {
		t.Fatal("conflicting lock operation remained pending in journal")
	}
	if len(notices) != 1 || notices[0].Path != lockPath {
		t.Fatalf("lock conflict notices = %+v, want 1 notice for %s", notices, lockPath)
	}
	gotDesired, readErr := os.ReadFile(desiredPath)
	testutil.FailErr(t, "read desired", readErr)
	if string(gotDesired) != string(nextDesired) {
		t.Fatalf("desired modified before checking lock conflict: got %q, want %q", gotDesired, nextDesired)
	}
	gotLock, readErr := os.ReadFile(lockPath)
	testutil.FailErr(t, "read lock", readErr)
	if string(gotLock) != string(editedLock) {
		t.Fatalf("lock overwritten: got %q, want %q", gotLock, editedLock)
	}
}

func testJournalRecoverPartialWrite(t *testing.T) {
	ctx := t.Context()
	sqlDB := journalDB(t)
	j := NewSQLJournal(sqlDB)
	dir := t.TempDir()
	desiredPath := filepath.Join(dir, "extensions.yaml")
	lockPath := filepath.Join(dir, "extensions.lock.yaml")

	prevDesired := []byte("desired: old\n")
	nextDesired := []byte("desired: staged\n")
	prevLock := []byte("lock: old\n")
	nextLock := []byte("lock: staged\n")

	testutil.FailErr(t, "write staged desired", os.WriteFile(desiredPath, nextDesired, 0o600))
	testutil.FailErr(t, "write prev lock", os.WriteFile(lockPath, prevLock, 0o600))

	_, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir,
		DesiredPath: desiredPath,
		LockPath:    lockPath,
		PrevDesired: prevDesired,
		NextDesired: nextDesired,
		PrevLock:    prevLock,
		NextLock:    nextLock,
	})
	testutil.FailErr(t, "begin", err)

	testutil.FailErr(t, "recover partial", j.Recover(ctx, nil, nil))
	gotDesired, readErr := os.ReadFile(desiredPath)
	testutil.FailErr(t, "read desired", readErr)
	if string(gotDesired) != string(prevDesired) {
		t.Fatalf("desired = %q, want restored %q", gotDesired, prevDesired)
	}
	gotLock, readErr := os.ReadFile(lockPath)
	testutil.FailErr(t, "read lock", readErr)
	if string(gotLock) != string(prevLock) {
		t.Fatalf("lock = %q, want restored %q", gotLock, prevLock)
	}
}
