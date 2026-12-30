package cadence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCadenceDeadlineWakesWithoutAnotherWrite(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	cadence.Now = nil
	cadence.Gates.Gates.Cadence.WriteBurstSettleMs = 100
	root := t.TempDir()
	testutil.FailErr(t, "attach root", cadence.BaselineRoot(t.Context(), root))
	canonical, err := scanbase.CanonicalPath(root)
	testutil.FailErr(t, "canonical root", err)
	scantest.RunService(t, cadence.Run)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "note source", noteCadenceWrites(t.Context(), cadence, root, []string{"main.go"}))
	testutil.WaitFor(t, "all three scans are recorded", func() bool {
		rows, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
		return err == nil && len(rows) == 3
	})
}

func TestCadenceSleepsAfterBaseline(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	cadence.Now = nil
	testutil.FailErr(t, "attach root", cadence.BaselineRoot(t.Context(), t.TempDir()))
	database := &scantest.CountedDB{Handle: store.DB()}
	restarted := New(scanbase.NewSQLStore(database), cadence.Coordinator, cadence.Registry, cadence.Settings, cadence.Gates, cadence.Triggers)
	restarted.Scopes = cadence.Scopes
	scantest.RunService(t, restarted.Run)
	testutil.WaitFor(t, "the cadence reads its baseline", func() bool { return database.Reads.Load() > 0 })
	scantest.AssertQuiet(t, database)
}

func TestCadenceDeadlinesIgnoreWorkBlockedByActiveScan(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	cadence.Now = nil
	root := t.TempDir()
	testutil.FailErr(t, "insert active scan", store.Runs.Insert(t.Context(), api.CodeScan{
		ID: "active", CanonicalPath: root, ScannerID: "mock", Status: api.CodeScanStatusRunning,
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, SourceSnapshotID: "snapshot",
	}, nil, ""))
	testutil.FailErr(t, "record pending successor", store.Series.UpsertSeries(t.Context(), scanbase.SeriesRow{
		CanonicalPath: root, ScannerID: "mock", DueAt: time.Now().Add(-time.Second),
		DesiredTrigger: api.ScanTriggerWriteBurst, DesiredPaths: []string{"main.go"},
	}))
	if delay := (rootDispatcher{c: cadence}).nextWake(t.Context(), time.Minute); delay != time.Minute {
		t.Fatalf("active scan kept dispatch hot: next wake %s", delay)
	}
	row, err := store.Series.GetSeries(t.Context(), root, "mock")
	testutil.FailErr(t, "read series", err)
	row.DispatchToken = "abandoned"
	row.ClaimHeartbeatAt = time.Now().Add(-scanbase.DispatchClaimTTL + 2*time.Second)
	testutil.FailErr(t, "record dispatch lease", store.Series.UpsertSeries(t.Context(), *row))
	if delay := (rootDispatcher{c: cadence}).nextWake(t.Context(), time.Minute); delay <= 0 || delay > 2*time.Second {
		t.Fatalf("dispatch recovery deadline = %s", delay)
	}
}

// A write between a pass request and its dispatch settles on its own time; the
// requested pass still starts at once.
func TestCadenceWriteDoesNotDelayARequestedPass(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	ctx, root := t.Context(), t.TempDir()
	testutil.FailErr(t, "attach root", cadence.BaselineRoot(ctx, root))
	canonical, err := scanbase.CanonicalPath(root)
	testutil.FailErr(t, "canonical root", err)
	cadence.mu.Lock()
	passID, err := (fullPassAdmission{c: cadence}).admitLocked(ctx, canonical, []string{canonical}, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	cadence.mu.Unlock()
	testutil.FailErr(t, "admit pass", err)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "note source", noteCadenceWrites(ctx, cadence, root, []string{"main.go"}))
	cadence.Tick(ctx)
	rows, err := store.Series.ListSeriesForPath(ctx, canonical)
	testutil.FailErr(t, "read series", err)
	pass, err := store.FullPasses.FullPass(ctx, passID)
	testutil.FailErr(t, "read requested pass", err)
	if pass == nil || len(rows) == 0 || len(pass.Members) != len(rows) {
		t.Fatalf("pass %s members = %+v, want %d series members", passID, pass, len(rows))
	}
	passScans, err := store.FullPasses.PassScans(ctx, passID)
	testutil.FailErr(t, "read pass scans", err)
	if len(passScans) != len(rows) {
		t.Fatalf("pass %s started %d scans for %d series", passID, len(passScans), len(rows))
	}
	started := make(map[string]bool, len(passScans))
	for _, sc := range passScans {
		started[sc.ScannerID] = true
	}
	for _, row := range rows {
		if !started[row.ScannerID] {
			t.Fatalf("requested pass %s missing started scan for scanner %s", passID, row.ScannerID)
		}
	}
}
