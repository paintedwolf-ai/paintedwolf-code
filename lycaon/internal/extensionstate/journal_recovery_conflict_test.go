package extensionstate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestJournalRecoverReportsConflictAndPreservesBothFilesOnInterveningEdit(t *testing.T) {
	ctx := t.Context()

	t.Run("desired modified in between keeps both files", func(t *testing.T) {
		rawDB := testdbfixture.Open(t, "ext-journal-desired-conflict.db")
		j := NewSQLJournal(rawDB)
		dir := t.TempDir()
		desiredPath := filepath.Join(dir, "extensions.yaml")
		lockPath := filepath.Join(dir, "extensions.lock.yaml")

		prevDesired := []byte("desired: old\n")
		nextDesired := []byte("desired: staged\n")
		editedDesired := []byte("desired: user-edit\n")
		prevLock := []byte("lock: old\n")
		nextLock := []byte("lock: staged\n")

		testutil.FailErr(t, "write edited desired", os.WriteFile(desiredPath, editedDesired, 0o600))
		testutil.FailErr(t, "write staged lock", os.WriteFile(lockPath, nextLock, 0o600))

		_, err := j.Prepare(ctx, Operation{
			Scope:       api.ExtensionsScopeProject,
			ProjectDir:  dir,
			DesiredPath: desiredPath,
			LockPath:    lockPath,
			PrevDesired: prevDesired,
			NextDesired: nextDesired,
			PrevLock:    prevLock,
			NextLock:    nextLock,
		})
		testutil.FailErr(t, "prepare", err)

		err = j.Recover(ctx, nil, nil)
		if !errors.Is(err, ErrRecoveryConflict) {
			t.Fatalf("Recover err = %v, want ErrRecoveryConflict", err)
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
	})

	t.Run("lock modified in between keeps desired untouched too", func(t *testing.T) {
		rawDB := testdbfixture.Open(t, "ext-journal-lock-conflict.db")
		j := NewSQLJournal(rawDB)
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

		_, err := j.Prepare(ctx, Operation{
			Scope:       api.ExtensionsScopeProject,
			ProjectDir:  dir,
			DesiredPath: desiredPath,
			LockPath:    lockPath,
			PrevDesired: prevDesired,
			NextDesired: nextDesired,
			PrevLock:    prevLock,
			NextLock:    nextLock,
		})
		testutil.FailErr(t, "prepare", err)

		err = j.Recover(ctx, nil, nil)
		if !errors.Is(err, ErrRecoveryConflict) {
			t.Fatalf("Recover err = %v, want ErrRecoveryConflict", err)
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
	})

	t.Run("partial staged write with no external edit restores cleanly", func(t *testing.T) {
		rawDB := testdbfixture.Open(t, "ext-journal-partial-restore.db")
		j := NewSQLJournal(rawDB)
		dir := t.TempDir()
		desiredPath := filepath.Join(dir, "extensions.yaml")
		lockPath := filepath.Join(dir, "extensions.lock.yaml")

		prevDesired := []byte("desired: old\n")
		nextDesired := []byte("desired: staged\n")
		prevLock := []byte("lock: old\n")
		nextLock := []byte("lock: staged\n")

		testutil.FailErr(t, "write staged desired", os.WriteFile(desiredPath, nextDesired, 0o600))
		testutil.FailErr(t, "write prev lock", os.WriteFile(lockPath, prevLock, 0o600))

		_, err := j.Prepare(ctx, Operation{
			Scope:       api.ExtensionsScopeProject,
			ProjectDir:  dir,
			DesiredPath: desiredPath,
			LockPath:    lockPath,
			PrevDesired: prevDesired,
			NextDesired: nextDesired,
			PrevLock:    prevLock,
			NextLock:    nextLock,
		})
		testutil.FailErr(t, "prepare", err)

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
	})
}
