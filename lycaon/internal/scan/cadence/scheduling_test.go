package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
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

func testNextWake(ctx context.Context, cadence *Service, recovery time.Duration) time.Duration {
	_, nextAt := (rootDispatcher{c: cadence}).evaluateScheduled(ctx, nil)
	if nextAt.IsZero() {
		return recovery
	}
	remaining := nextAt.Sub(nowUTC(cadence))
	if remaining <= 0 {
		return min(recovery, time.Nanosecond)
	}
	return min(recovery, remaining)
}

func TestCadenceDeadlinesIgnoreWorkBlockedByActiveScan(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	cadence.Now = nil
	root := t.TempDir()
	testutil.FailErr(t, "insert active scan", store.Runs.Insert(t.Context(), api.CodeScan{
		ID: "active", CanonicalPath: root, ScannerID: "lycaon-sast", Status: api.CodeScanStatusRunning,
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, SourceSnapshotID: "snapshot",
	}, nil, ""))
	testutil.FailErr(t, "record pending successor", store.Series.UpsertSeries(t.Context(), scanbase.SeriesRow{
		CanonicalPath: root, ScannerID: "lycaon-sast", DueAt: time.Now().Add(-time.Second),
		DesiredTrigger: api.ScanTriggerWriteBurst, DesiredPaths: []string{"main.go"},
	}))
	if delay := testNextWake(t.Context(), cadence, time.Minute); delay != time.Minute {
		t.Fatalf("active scan kept dispatch hot: next wake %s", delay)
	}
	row, err := store.Series.GetSeries(t.Context(), root, "lycaon-sast")
	testutil.FailErr(t, "read series", err)
	row.DispatchToken = "abandoned"
	row.ClaimHeartbeatAt = time.Now().Add(-scanbase.DispatchClaimTTL + 2*time.Second)
	testutil.FailErr(t, "record dispatch lease", store.Series.UpsertSeries(t.Context(), *row))
	if delay := testNextWake(t.Context(), cadence, time.Minute); delay <= 0 || delay > 2*time.Second {
		t.Fatalf("dispatch recovery deadline = %s", delay)
	}
}

type toggleSelectionRegistry struct {
	scanbase.CodeScannerRegistry
	mu     sync.Mutex
	unread error
	reads  atomic.Int32
}

func (r *toggleSelectionRegistry) SelectForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) scanbase.Selection {
	r.reads.Add(1)
	r.mu.Lock()
	err := r.unread
	r.mu.Unlock()
	if err != nil {
		return scanbase.UnreadSelection(nil, &scancatalog.UnreadSelectionError{Cause: err})
	}
	return scanbase.SelectedScanners(ctx, r.CodeScannerRegistry, projectDir, categories...)
}

func (r *toggleSelectionRegistry) setUnread(err error) {
	r.mu.Lock()
	r.unread = err
	r.mu.Unlock()
}

// A due scanner that cannot start because its scan still runs or because the
// selection cannot be read must not cause Run to busy-loop on dispatch starts.
func TestCadenceDoesNotSpinWhenDueRowCannotStart(t *testing.T) {
	t.Run("while a scan runs", func(t *testing.T) {
		cadence, store, registry := newProjectCadence(t, newTestClock())
		cadence.Now = nil
		cadence.Gates.Gates.Cadence.WriteBurstSettleMs = 20
		registry.Scanners = registry.Scanners[:1]
		scannerID := registry.Scanners[0].ID()
		root := t.TempDir()
		testutil.FailErr(t, "insert active scan", store.Runs.Insert(t.Context(), api.CodeScan{
			ID: "active", CanonicalPath: root, ScannerID: scannerID, Status: api.CodeScanStatusRunning,
			Categories: []api.ScanCategory{api.ScanCategorySecurity}, SourceSnapshotID: "snapshot",
		}, nil, ""))
		testutil.FailErr(t, "record due row", store.Series.UpsertSeries(t.Context(), scanbase.SeriesRow{
			CanonicalPath: root, ScannerID: scannerID, DueAt: time.Now().Add(-time.Second),
			DesiredTrigger: api.ScanTriggerWriteBurst, DesiredPaths: []string{"main.go"},
		}))
		database := &scantest.CountedDB{Handle: store.DB()}
		restarted := New(scanbase.NewSQLStore(database), cadence.Coordinator, cadence.Registry, cadence.Settings, cadence.Gates, cadence.Triggers)
		restarted.Scopes = cadence.Scopes
		before := scanWork.Count("root_dispatches")
		scantest.RunService(t, restarted.Run)
		testutil.WaitFor(t, "cadence runs one pass", func() bool { return database.Reads.Load() > 0 })
		scantest.AssertQuiet(t, database)
		if got := scanWork.Count("root_dispatches") - before; got != 0 {
			t.Fatalf("root_dispatches while scan runs = %d, want 0", got)
		}
	})

	t.Run("while selection cannot be read", func(t *testing.T) {
		cadence, store := newTestCadence(t, newTestClock())
		cadence.Now = nil
		cadence.Gates.Gates.Cadence.WriteBurstSettleMs = 50
		root := t.TempDir()
		reg := &toggleSelectionRegistry{CodeScannerRegistry: cadence.Registry, unread: errors.New("permission denied")}
		cadence.Registry = reg
		testutil.FailErr(t, "record due row", store.Series.UpsertSeries(t.Context(), scanbase.SeriesRow{
			CanonicalPath: root, ScannerID: "lycaon-sast", DueAt: time.Now().Add(-time.Second),
			DesiredTrigger: api.ScanTriggerWriteBurst, DesiredPaths: []string{"main.go"},
		}))
		before := scanWork.Count("root_dispatches")
		if roots := (rootDispatcher{c: cadence}).dueRoots(t.Context()); len(roots) != 0 {
			t.Fatalf("dueRoots with unreadable selection = %v, want empty", roots)
		}
		if delay := testNextWake(t.Context(), cadence, time.Minute); delay <= 0 || delay > 50*time.Millisecond {
			t.Fatalf("nextWake with unreadable selection = %s, want within WriteBurstSettle (50ms)", delay)
		}
		reg.reads.Store(0)
		scantest.RunService(t, cadence.Run)
		testutil.WaitFor(t, "cadence retries unreadable selection on timer", func() bool {
			return reg.reads.Load() >= 2
		})
		if got := scanWork.Count("root_dispatches") - before; got != 0 {
			t.Fatalf("root_dispatches while selection unreadable = %d, want 0", got)
		}
	})
}

// Starting with an unreadable selection leaves resume open; once the selection
// becomes readable again, the cadence schedules the folder without any write.
func TestCadenceResumeRecoversWhenSelectionBecomesReadableWithoutWrite(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	cadence.Now = nil
	cadence.Gates.Gates.Cadence.WriteBurstSettleMs = 30
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	cadence.AttachedRoots = func(context.Context) ([]string, error) {
		return []string{dir}, nil
	}
	reg := &toggleSelectionRegistry{CodeScannerRegistry: cadence.Registry, unread: errors.New("temporarily unreadable")}
	cadence.Registry = reg

	scantest.RunService(t, cadence.Run)
	testutil.WaitFor(t, "cadence attempts startup resume while selection is unreadable", func() bool {
		return reg.reads.Load() >= 1
	})
	scans, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
	testutil.FailErr(t, "list scans while unreadable", err)
	if len(scans) != 0 {
		t.Fatalf("scans started while selection unreadable = %d, want 0", len(scans))
	}

	reg.setUnread(nil)
	testutil.WaitFor(t, "baseline recorded once selection becomes readable", func() bool {
		rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
		if err != nil || len(rows) == 0 {
			return false
		}
		for _, row := range rows {
			if row.LastCoveredSnapshotID == "" {
				return false
			}
		}
		return true
	})
}
