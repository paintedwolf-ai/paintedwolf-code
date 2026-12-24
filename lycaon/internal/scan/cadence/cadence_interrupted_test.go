package cadence

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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
		restarted := New(scanbase.NewSQLStore(store.DB()), cadence.Coordinator, cadence.Registry, cadence.Settings, cadence.Gates, cadence.Triggers)
		restarted.Scopes, restarted.Now = cadence.Scopes, clock.Now
		clock.Advance(scanbase.DispatchClaimTTL)
		restarted.Tick(t.Context())
		requireNextChangeScanned(t, restarted, store, clock, dir)
	}
	if !stored {
		t.Fatal("no stop left a stored scanner")
	}
}

// The first caller to see a root stores its scanners; each owes its baseline
// whether or not the attachment has asked for it yet.
func TestScannersOweTheirBaselineWhoeverStoresThem(t *testing.T) {
	for name, first := range map[string]func(context.Context, *Service, string) error{
		"inventory": func(ctx context.Context, c *Service, dir string) error { return c.NoteTree(ctx, dir, 1) },
		"write": func(ctx context.Context, c *Service, dir string) error {
			return noteCadenceWrites(ctx, c, dir, []string{"main.go"})
		},
		"pass over one scanner": func(ctx context.Context, c *Service, dir string) error {
			_, err := c.RequestFull(ctx, dir, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			dir := t.TempDir()
			seedNonEmptyProject(t, dir)
			testutil.FailErr(t, "store scanners", first(t.Context(), cadence, dir))
			cadence.Tick(t.Context())
			completeCadenceScans(t, cadence, store)
			requireNextChangeScanned(t, cadence, store, clock, dir)
		})
	}
}

func requireNextChangeScanned(t *testing.T, cadence *Service, store *scanbase.SQLStore, clock *testClock, dir string) {
	t.Helper()
	ctx := t.Context()
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "next.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "note change", noteCadenceWrites(ctx, cadence, dir, []string{"next.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(ctx)
	scans, err := store.Reads.ListByCanonicalPath(ctx, canonical)
	testutil.FailErr(t, "read scans", err)
	var scanned []string
	for _, scan := range scans {
		if slices.Equal(scan.TargetPaths, []string{"next.go"}) {
			scanned = append(scanned, scan.ScannerID)
		}
	}
	slices.Sort(scanned)
	var selected []string
	for _, scanner := range scanbase.ListSelectedScanners(ctx, cadence.Registry, canonical) {
		selected = append(selected, scanner.ID)
	}
	slices.Sort(selected)
	if !slices.Equal(scanned, selected) {
		t.Fatalf("the next change was scanned by %v, want %v", scanned, selected)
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
