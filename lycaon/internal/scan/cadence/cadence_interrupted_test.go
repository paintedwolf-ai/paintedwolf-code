package cadence

import (
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Wherever an attachment stops, the scanners it stored get their baseline from
// the schedule alone, and the next change is scanned by each of them.
func TestAttachmentStoppedAfterAnyWriteStillScansTheNextChange(t *testing.T) {
	stored := false
	for writes := 0; ; writes++ {
		clock := newTestClock()
		cadence, store := newTestCadence(t, clock)
		dir := t.TempDir()
		seedNonEmptyProject(t, dir)
		lift := stopSeriesWritesAfter(t, store, writes)
		attachErr := cadence.BaselineRoot(t.Context(), dir)
		if left := lift(); attachErr == nil && left > 0 {
			break
		}
		t.Logf("attachment stopped after %d writes: %v", writes, attachErr)
		canonical, err := scanbase.CanonicalPath(dir)
		testutil.FailErr(t, "canonical root", err)
		rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
		testutil.FailErr(t, "read stored scanners", err)
		if len(rows) == 0 {
			if attachErr == nil {
				t.Fatal("nothing was stored and no error returned")
			}
			continue
		}
		stored = true
		clock.Advance(scanbase.DispatchClaimTTL)
		restarted, store := restartCadence(t, cadence, store)
		requireWorkDue(t, store, canonical, "restart")
		requireNextChangeScanned(t, restarted, store, clock, dir)
	}
	if !stored {
		t.Fatal("no stop left a stored scanner")
	}
}

// stopSeriesWritesAfter refuses every write of a scanner's row after the first
// n. The returned function allows them again and reports how many were left.
func stopSeriesWritesAfter(t *testing.T, store *scanbase.SQLStore, n int) func() int {
	t.Helper()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := store.DB().ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, "limit scanner writes", err)
	}
	exec(`CREATE TABLE series_writes_left (n INTEGER NOT NULL)`)
	exec(`INSERT INTO series_writes_left (n) VALUES (?)`, n)
	exec(`CREATE TRIGGER stop_series_writes BEFORE INSERT ON scan_series BEGIN
		SELECT RAISE(ABORT, 'stopped here') FROM series_writes_left WHERE n = 0;
		UPDATE series_writes_left SET n = n - 1;
	END`)
	return func() int {
		t.Helper()
		var left int
		testutil.FailErr(t, "read writes left", store.DB().QueryRowContext(t.Context(), `SELECT n FROM series_writes_left`).Scan(&left))
		exec(`DROP TRIGGER stop_series_writes`)
		exec(`DROP TABLE series_writes_left`)
		return left
	}
}
