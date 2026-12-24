package extensionstate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Recovery may take back only what the operation itself wrote. Every other
// content of the state files belongs to the person, absence included.
func TestRecoveryLeavesEveryContentItDidNotWrite(t *testing.T) {
	t.Parallel()
	const edited = "# written by hand\n"
	for _, previouslyGone := range []bool{false, true} {
		for _, applied := range []bool{false, true} {
			for _, desired := range []string{"previous", "next", edited, ""} {
				for _, lock := range []string{"previous", "next", edited, ""} {
					sqlDB := journalDB(t)
					journal := NewSQLJournal(sqlDB)
					op := journalOp(t, t.TempDir())
					op.NextDesired, op.NextLock = []byte("next"), []byte("next")
					op.PrevDesiredGone, op.PrevLockGone = previouslyGone, previouslyGone
					previous := ""
					if !previouslyGone {
						previous = "previous"
						op.PrevDesired, op.PrevLock = []byte(previous), []byte(previous)
					}
					id, err := journal.Begin(t.Context(), op)
					testutil.FailErr(t, "begin", err)
					if applied {
						testutil.FailErr(t, "mark files applied", journal.FilesApplied(t.Context(), id))
					}
					putState(t, op.DesiredPath, desired)
					putState(t, op.LockPath, lock)

					testutil.FailErr(t, "recover", journal.Recover(t.Context(), nil, nil))

					if journalPresent(t, sqlDB, id) {
						t.Fatalf("settled operation remained, desired %q lock %q", desired, lock)
					}
					if got := stateText(t, op.DesiredPath); got != desired {
						t.Errorf("desired %q lock %q previous %q applied %t: desired became %q", desired, lock, previous, applied, got)
					}
					wantLock := lock
					if !applied && desired == previous && lock == "next" {
						wantLock = previous
					}
					if got := stateText(t, op.LockPath); got != wantLock {
						t.Errorf("desired %q lock %q previous %q applied %t: lock became %q", desired, lock, previous, applied, got)
					}
				}
			}
		}
	}
}

func TestRefusedPublicationKeepsTheHandEdit(t *testing.T) {
	t.Parallel()
	sqlDB := journalDB(t)
	owner := &Owner{Journal: NewSQLJournal(sqlDB)}
	projectDir := t.TempDir()
	path := filepath.Join(projectDir, "extensions.yaml")
	op := journalOp(t, projectDir)
	op.DesiredPath, op.LockPath, op.NextLock = path, "", nil
	id, err := owner.Journal.Begin(t.Context(), op)
	testutil.FailErr(t, "begin", err)
	const edited = "format: 1\ndisabled: [guidance/mine]\n"
	testutil.FailErr(t, "edit by hand", os.WriteFile(path, []byte(edited), 0o600))
	if err := writeStateFile(path, op.NextDesired, stateFile{Missing: true}); err == nil {
		t.Fatal("publication replaced a file written meanwhile")
	}
	testutil.FailErr(t, "recover before the next change", owner.recover(t.Context()))
	if got := stateText(t, path); got != edited {
		t.Fatalf("hand edit became %q", got)
	}
	if journalPresent(t, sqlDB, id) {
		t.Fatal("settled operation remained in the journal")
	}
}

func putState(t *testing.T, path, text string) {
	t.Helper()
	if text == "" {
		return
	}
	testutil.FailErr(t, "write state", os.WriteFile(path, []byte(text), 0o600))
}

func stateText(t *testing.T, path string) string {
	t.Helper()
	data, err := readCommitted(path)
	testutil.FailErr(t, "read state", err)
	return string(data)
}
