package recovery_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInterruptedWorkSurvivesUnreadableRecordAndRetry(t *testing.T) {
	fx := newRecoveryFixture(t)
	source := t.TempDir()
	path := filepath.Join(source, "unsealed")
	save := func(c *recovery.Coordinator) *recovery.InterruptedWorkingRecord {
		t.Helper()
		rec, err := c.PreserveInterruptedWorkingStorage("worker", "round", "view", "base", source, recovery.PhaseActiveMutation, "", nil, true, "stopped")
		testutil.FailErr(t, "save interrupted bytes", err)
		return rec
	}
	testutil.FailErr(t, "original bytes", os.WriteFile(path, []byte("one"), 0o600))
	first := save(fx.coord)
	record := first.QuarantineDir + ".json"
	testutil.FailErr(t, "unreadable record", os.WriteFile(record, []byte("{"), 0o600))
	testutil.FailErr(t, "remaining bytes", os.WriteFile(path, []byte("two"), 0o600))
	reopen := func(boot string) *recovery.Coordinator {
		t.Helper()
		_, _, c, err := reopenRecoveryStores(t, fx, boot)
		testutil.FailErr(t, "reopen", err)
		return c
	}
	second := save(reopen("second"))
	if again := save(reopen("third")); first.ID == second.ID || again.ID != second.ID {
		t.Fatalf("records %q, %q, %q", first.ID, second.ID, again.ID)
	}
	for file, want := range map[string]string{
		record: "{",
		filepath.Join(first.QuarantineDir, "backing", "unsealed"):  "one",
		filepath.Join(second.QuarantineDir, "backing", "unsealed"): "two",
	} {
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", file, got, err)
		}
	}
}

func TestWholeTreeCannotClaimToHaveCopiedASocket(t *testing.T) {
	fx := newRecoveryFixture(t)
	dir := t.TempDir()
	t.Chdir(dir)
	listener, err := net.Listen("unix", "socket")
	testutil.FailErr(t, "listen", err)
	defer listener.Close()
	rec, err := fx.coord.PreserveWholeWorkingTree("worker", "round", "view", "interrupted", dir)
	if rec != nil || !errors.Is(err, recovery.ErrWorkingEntryUnsupported) {
		t.Fatalf("reported captured special entry: %+v %v", rec, err)
	}
	if _, err := os.Lstat("socket"); err != nil {
		t.Fatalf("source lost: %v", err)
	}
}
