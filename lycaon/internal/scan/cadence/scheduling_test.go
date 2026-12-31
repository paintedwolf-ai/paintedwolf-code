package cadence

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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

// A write between a pass request and its dispatch settles on its own time; the
// requested pass still starts at once.
func TestCadenceWriteDoesNotDelayARequestedPass(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	ctx, root := t.Context(), t.TempDir()
	testutil.FailErr(t, "attach root", cadence.BaselineRoot(ctx, root))
	canonical, err := scanbase.CanonicalPath(root)
	testutil.FailErr(t, "canonical root", err)
	cadence.mu.Lock()
	passID, _, err := (fullPassAdmission{c: cadence}).admitLocked(ctx, canonical, []string{canonical}, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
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

// A missing attached folder does not spin the quick-look retry loop: its
// warning is logged once, passes stay on the 1-minute idle interval, and when
// the folder reappears it is baselined without a write.
func TestMissingAttachedRootRestsOnIdleLoopAndBaselinesOnReturn(t *testing.T) {
	clock := newTestClock()
	cadence, store, _ := newProjectCadence(t, clock)
	cadence.Gates.Gates.Cadence.WriteBurstSettleMs = 4000
	cadence.Gates.Gates.Cadence.ReconcileIntervalMs = 60000

	healthy := t.TempDir()
	seedNonEmptyProject(t, healthy)
	missing := filepath.Join(t.TempDir(), "not-mounted-yet")
	cadence.AttachedRoots = func(context.Context) ([]string, error) {
		return []string{healthy, missing}, nil
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// First tick baselines the healthy folder and notes the missing folder once.
	cadence.Tick(t.Context())
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	if !cadence.resumed {
		t.Fatal("cadence.resumed = false with only a missing attached folder")
	}
	if got := strings.Count(logs.String(), "attached scan root is missing"); got != 1 {
		t.Fatalf("missing-root warning count after startup = %d, want 1\nlogs:\n%s", got, logs.String())
	}

	// Step the test clock across 5 minutes using the cadence's own wake delay;
	// passes must stay on the 1-minute idle loop (not the 4-second quick look).
	idle := cadence.Gates.Gates.Cadence.ReconcileInterval()
	const stretch = 5 * time.Minute
	var elapsed time.Duration
	passes := 0
	for elapsed < stretch {
		delay := testNextWake(t.Context(), cadence, idle)
		if delay != idle {
			t.Fatalf("pass %d wake delay = %s, want idle interval %s", passes+1, delay, idle)
		}
		clock.Advance(delay)
		elapsed += delay
		passes++
		if startable, _ := (rootDispatcher{c: cadence}).planDispatch(t.Context(), nil); len(startable) != 0 {
			t.Fatalf("pass %d startable while idle = %v, want none", passes, startable)
		}
	}
	if passes > int(stretch/idle) {
		t.Fatalf("passes over %s = %d, want at most %d", stretch, passes, int(stretch/idle))
	}
	if got := strings.Count(logs.String(), "attached scan root is missing"); got != 1 {
		t.Fatalf("missing-root warning count after %d idle passes = %d, want 1\nlogs:\n%s", passes, got, logs.String())
	}

	// When the missing folder reappears without any write notification, the next
	// idle pass baselines it and the next change scans as a delta.
	testutil.FailErr(t, "create missing root", os.MkdirAll(missing, 0o700))
	seedNonEmptyProject(t, missing)
	canonicalMissing, err := scanbase.CanonicalPath(missing)
	testutil.FailErr(t, "canonical missing root", err)

	clock.Advance(idle)
	cadence.Tick(t.Context())
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonicalMissing)
	testutil.FailErr(t, "list series after return", err)
	if len(rows) == 0 {
		t.Fatal("missing folder has no series rows after returning on idle pass")
	}
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	rows, err = store.Series.ListSeriesForPath(t.Context(), canonicalMissing)
	testutil.FailErr(t, "list baselined series", err)
	for _, row := range rows {
		if row.LastCoveredSnapshotID == "" {
			t.Fatalf("series %s missing baseline after return: %+v", row.ScannerID, row)
		}
	}
	requireNextChangeScanned(t, cadence, store, clock, missing)
}
