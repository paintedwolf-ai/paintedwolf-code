package recovery_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		rec, err := c.PreserveInterruptedWorkingStorage("worker", "round", "view", "base", source, nil, recovery.PhaseActiveMutation, "", nil, nil, true, "stopped")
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

// A record the file system cannot read may be whole, so its work is not kept a second time.
func TestInterruptedWorkStopsAtARecordTheFileSystemCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name, view string
		want       error
		before     func(t *testing.T, record string)
	}{
		{"not_a_file", "view", syscall.EISDIR, func(t *testing.T, record string) {
			t.Helper()
			testutil.FailErr(t, "remove record", os.Remove(record))
			testutil.FailErr(t, "folder in its place", os.Mkdir(record, 0o700))
		}},
		{"name_too_long", strings.Repeat("v", 300), syscall.ENAMETOOLONG, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			save := func() (*recovery.InterruptedWorkingRecord, error) {
				return fx.coord.PreserveInterruptedWorkingStorage("worker", "round", tc.view, "base", t.TempDir(), nil, recovery.PhaseActiveMutation, "", nil, nil, true, "stopped")
			}
			if tc.before != nil {
				rec, err := save()
				testutil.FailErr(t, "first copy", err)
				tc.before(t, rec.QuarantineDir+".json")
			}
			if rec, err := save(); rec != nil || !errors.Is(err, tc.want) {
				t.Fatalf("saved %+v, %v, want %v", rec, err, tc.want)
			}
		})
	}
}
