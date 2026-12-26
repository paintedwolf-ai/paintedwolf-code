package cadence

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Large or whole-tree writes before a scanner has a baseline survive a restart
// and a failed first scan, while NoteTree alone still records only a baseline.
func TestPreBaselineWriteBatchesAndWholeTreeSurviveRestartAndFailure(t *testing.T) {
	writeFiles := func(t *testing.T, dir string, start, count int) []string {
		t.Helper()
		paths := make([]string, 0, count)
		for i := range count {
			rel := fmt.Sprintf("f%03d.go", start+i)
			testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(dir, rel), []byte("package main\n"), 0o644))
			paths = append(paths, rel)
		}
		return paths
	}

	cases := []struct {
		name     string
		wantKind api.ScanTargetKind
		apply    func(t *testing.T, ctx context.Context, c *Service, dir string) []string
	}{
		{
			name:     "7_paths",
			wantKind: api.ScanTargetPaths,
			apply: func(t *testing.T, ctx context.Context, c *Service, dir string) []string {
				paths := writeFiles(t, dir, 0, 7)
				testutil.FailErr(t, "NoteWrites 7", noteCadenceWrites(ctx, c, dir, paths))
				return paths
			},
		},
		{
			name:     "8_paths",
			wantKind: api.ScanTargetFull,
			apply: func(t *testing.T, ctx context.Context, c *Service, dir string) []string {
				paths := writeFiles(t, dir, 0, 8)
				testutil.FailErr(t, "NoteWrites 8", noteCadenceWrites(ctx, c, dir, paths))
				return nil
			},
		},
		{
			name:     "500_paths",
			wantKind: api.ScanTargetFull,
			apply: func(t *testing.T, ctx context.Context, c *Service, dir string) []string {
				paths := writeFiles(t, dir, 0, 500)
				testutil.FailErr(t, "NoteWrites 500", noteCadenceWrites(ctx, c, dir, paths))
				return nil
			},
		},
		{
			name:     "1_path_then_500",
			wantKind: api.ScanTargetFull,
			apply: func(t *testing.T, ctx context.Context, c *Service, dir string) []string {
				first := writeFiles(t, dir, 0, 1)
				testutil.FailErr(t, "NoteWrites 1", noteCadenceWrites(ctx, c, dir, first))
				rest := writeFiles(t, dir, 1, 500)
				testutil.FailErr(t, "NoteWrites 500", noteCadenceWrites(ctx, c, dir, rest))
				return nil
			},
		},
		{
			name:     "whole_tree",
			wantKind: api.ScanTargetFull,
			apply: func(t *testing.T, ctx context.Context, c *Service, dir string) []string {
				writeFiles(t, dir, 0, 2)
				testutil.FailErr(t, "NoteWrites wholeTree", noteCadenceWrites(ctx, c, dir, []string{"."}))
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			registry := cadence.Registry.(*scantest.MockRegistry)
			registry.Contracts = map[string]scancatalog.ScannerContract{
				"lycaon-sast": brokenBundledContract("lycaon-sast"),
			}
			dir := t.TempDir()
			seedNonEmptyProject(t, dir)
			canonical, err := scanbase.CanonicalPath(dir)
			testutil.FailErr(t, "CanonicalPath", err)

			testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(ctx, dir))
			wantPaths := tc.apply(t, ctx, cadence, dir)
			clock.Advance(5 * time.Second)
			cadence.Tick(ctx)
			completeCadenceScans(t, cadence, store)

			// Repair scanner and restart before the first scan runs.
			registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")
			restarted := New(store, cadence.Coordinator, registry, cadence.Settings, cadence.Gates, cadence.Triggers)
			restarted.Now = clock.Now
			restarted.AttachedRoots = func(context.Context) ([]string, error) { return []string{dir}, nil }

			restarted.Tick(ctx)
			sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
			if len(sastScans) != 1 || sastScans[0].TargetKind != tc.wantKind {
				t.Fatalf("first scan = %+v, want 1 scan with TargetKind=%s", sastScans, tc.wantKind)
			}
			if wantPaths != nil && !slices.Equal(sastScans[0].TargetPaths, wantPaths) {
				t.Fatalf("first scan TargetPaths = %v, want %v", sastScans[0].TargetPaths, wantPaths)
			}

			// Fail the first scan; demand must survive and retry with the same target kind.
			for _, failed := range endOpenScans(t, store, api.CodeScanStatusFailed) {
				restarted.OnTerminal(ctx, failed)
			}
			row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
			testutil.FailErr(t, "GetSeries after failed first scan", err)
			if row.LastCoveredSnapshotID != "" || len(row.DesiredPaths) == 0 {
				t.Fatalf("row after failed first scan = %+v, want empty baseline and retained demand", row)
			}

			clock.Advance(10 * time.Second)
			restarted.Tick(ctx)
			sastScans = scansForScanner(t, store, canonical, "lycaon-sast")
			if len(sastScans) != 2 {
				t.Fatalf("scans after retry = %d, want 2", len(sastScans))
			}
			for _, s := range sastScans {
				if s.TargetKind != tc.wantKind {
					t.Fatalf("retry scan TargetKind = %s, want %s", s.TargetKind, tc.wantKind)
				}
			}
			completeCadenceScans(t, restarted, store)

			row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
			testutil.FailErr(t, "GetSeries after retry complete", err)
			if row.LastCoveredSnapshotID == "" || len(row.DesiredPaths) != 0 {
				t.Fatalf("row after completion = %+v, want baseline set and no desired paths", row)
			}
		})
	}

	t.Run("note_tree_alone_baselines_without_scanning", func(t *testing.T) {
		ctx := t.Context()
		clock := newTestClock()
		cadence, store := newTestCadence(t, clock)
		dir := t.TempDir()
		seedNonEmptyProject(t, dir)
		canonical, err := scanbase.CanonicalPath(dir)
		testutil.FailErr(t, "CanonicalPath", err)

		testutil.FailErr(t, "NoteTree", cadence.NoteTree(ctx, dir, 1))
		clock.Advance(time.Minute)
		cadence.Tick(ctx)
		if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 0 {
			t.Fatalf("NoteTree alone enqueued %d scans, want 0", len(got))
		}
		requireSeriesBased(t, cadence, dir)
	})
}

// Terminal settlement handles every CodeScanStatus explicitly, both with and
// without a waiting full pass.
func TestPreBaselineTerminalStatusesWithAndWithoutWaitingFullPass(t *testing.T) {
	cases := []struct {
		name         string
		status       api.CodeScanStatus
		failureCode  string
		wantBaseline bool
		wantOwed     bool
		wantFailures int
	}{
		{name: "complete", status: api.CodeScanStatusComplete, wantBaseline: true},
		{name: "failed", status: api.CodeScanStatusFailed, failureCode: scanbase.FailureEngine, wantOwed: true, wantFailures: 1},
		{name: "timed_out", status: api.CodeScanStatusTimedOut, failureCode: scanbase.FailureTimeout, wantOwed: true, wantFailures: 1},
		{name: "interrupted_by_shutdown", status: api.CodeScanStatusCanceled, failureCode: scanbase.FailureInterrupted, wantOwed: true, wantFailures: 1},
		{name: "stopped_by_person", status: api.CodeScanStatusCanceled, failureCode: "SCAN_CANCELED", wantBaseline: true},
		{name: "superseded", status: api.CodeScanStatusSuperseded, failureCode: "SCAN_SUPERSEDED"},
	}

	for _, withFullPass := range []bool{false, true} {
		mode := "no_full_pass"
		if withFullPass {
			mode = "with_full_pass"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				clock := newTestClock()
				cadence, store, registry, _, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)

				registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")
				cadence.Tick(ctx)
				sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
				if len(sastScans) != 1 {
					t.Fatalf("enqueued scans = %d, want 1", len(sastScans))
				}

				if withFullPass {
					row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
					testutil.FailErr(t, "GetSeries before full pass", err)
					row.DesiredPassID = "pass-waiting"
					row.DesiredPaths = []string{"stale.go"}
					testutil.FailErr(t, "UpsertSeries waiting pass", store.Series.UpsertSeries(ctx, *row))
				}

				for _, ended := range endOpenScans(t, store, tc.status) {
					ended.FailureCode = tc.failureCode
					cadence.OnTerminal(ctx, ended)
				}

				row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
				testutil.FailErr(t, "GetSeries after terminal", err)
				if withFullPass {
					if tc.status != api.CodeScanStatusComplete && !slices.Equal(row.DesiredPaths, []string{"edited.go", "stale.go"}) {
						t.Fatalf("with full pass waiting, DesiredPaths = %v, want [edited.go stale.go]", row.DesiredPaths)
					}
					if row.ConsecutiveFailures != 0 {
						t.Fatalf("with full pass waiting, ConsecutiveFailures = %d, want 0", row.ConsecutiveFailures)
					}
					return
				}

				if (row.LastCoveredSnapshotID != "") != tc.wantBaseline {
					t.Fatalf("baseline recorded = %v, want %v (row=%+v)", row.LastCoveredSnapshotID != "", tc.wantBaseline, row)
				}
				if (len(row.DesiredPaths) > 0) != tc.wantOwed {
					t.Fatalf("owed paths = %v, wantOwed=%v", row.DesiredPaths, tc.wantOwed)
				}
				if row.ConsecutiveFailures != tc.wantFailures {
					t.Fatalf("ConsecutiveFailures = %d, want %d", row.ConsecutiveFailures, tc.wantFailures)
				}
				if tc.name == "stopped_by_person" {
					clock.Advance(time.Minute)
					cadence.Tick(ctx)
					if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 1 {
						t.Fatalf("person-stopped scan restarted on idle tick: count=%d, want 1", len(got))
					}
				}
			})
		}
	}
}

// A row whose baseline snapshot is gone uses the same owed-path logic (including
// retaining paths if the scan fails), and a changed directory target expands to
// the files under that directory.
func TestMissingSnapshotRetainsFailedOwedPathsAndExpandsChangedFolder(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	sub := filepath.Join(dir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))
	testutil.FailErr(t, "write sub/a.go", os.WriteFile(filepath.Join(sub, "a.go"), []byte("package sub\n"), 0o644))
	testutil.FailErr(t, "write sub/b.go", os.WriteFile(filepath.Join(sub, "b.go"), []byte("package sub\n"), 0o644))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(ctx, dir))
	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries", err)
	row.LastCoveredSnapshotID = "snapshot-no-longer-present"
	testutil.FailErr(t, "UpsertSeries missing snapshot", store.Series.UpsertSeries(ctx, *row))

	testutil.FailErr(t, "NoteWrites folder", noteCadenceWrites(ctx, cadence, dir, []string{"sub"}))
	clock.Advance(5 * time.Second)
	cadence.Tick(ctx)

	sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"sub/a.go", "sub/b.go"}) {
		t.Fatalf("folder write scan = %+v, want targets [sub/a.go sub/b.go]", sastScans)
	}

	for _, failed := range endOpenScans(t, store, api.CodeScanStatusFailed) {
		cadence.OnTerminal(ctx, failed)
	}
	row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after failed missing-snapshot scan", err)
	if !slices.Equal(row.DesiredPaths, []string{"sub/a.go", "sub/b.go"}) {
		t.Fatalf("DesiredPaths after failed missing-snapshot scan = %v, want [sub/a.go sub/b.go]", row.DesiredPaths)
	}

	clock.Advance(10 * time.Second)
	cadence.Tick(ctx)
	completeCadenceScans(t, cadence, store)
	row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after retry complete", err)
	if row.LastCoveredSnapshotID == "snapshot-no-longer-present" || row.LastCoveredSnapshotID == "" {
		t.Fatalf("LastCoveredSnapshotID after retry = %q, want new snapshot", row.LastCoveredSnapshotID)
	}
}

// When the baseline snapshot lookup fails with a non-missing error during
// terminal settlement, settleTerminal returns the error without mutating the
// row so reconcileActive settles it later.
func TestBaselineLookupErrorDuringSettlementDefersToReconcileActive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      api.CodeScanStatus
		failureCode string
		wantRescan  bool
	}{
		{name: "failed_scan_retains_owed_path", status: api.CodeScanStatusFailed, failureCode: scanbase.FailureEngine, wantRescan: true},
		{name: "person_stopped_scan_does_not_restart", status: api.CodeScanStatusCanceled, failureCode: "SCAN_CANCELED", wantRescan: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			dir := t.TempDir()
			seedNonEmptyProject(t, dir)
			testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\n"), 0o644))
			canonical, err := scanbase.CanonicalPath(dir)
			testutil.FailErr(t, "CanonicalPath", err)

			testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(ctx, dir))
			row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
			testutil.FailErr(t, "GetSeries", err)
			row.LastCoveredSnapshotID = "snapshot-no-longer-present"
			testutil.FailErr(t, "UpsertSeries gone snapshot", store.Series.UpsertSeries(ctx, *row))

			testutil.FailErr(t, "NoteWrites a.go", noteCadenceWrites(ctx, cadence, dir, []string{"a.go"}))
			clock.Advance(5 * time.Second)
			cadence.Tick(ctx)
			sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
			if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"a.go"}) {
				t.Fatalf("initial scan = %+v, want 1 scan for a.go", sastScans)
			}

			var ended api.CodeScan
			for _, s := range endOpenScans(t, store, tc.status) {
				if s.ScannerID == "lycaon-sast" {
					s.FailureCode = tc.failureCode
					ended = s
				}
			}
			// Simulate a transient lookup failure during settlement via a canceled context.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			if err := (seriesPlanner{c: cadence}).settleTerminal(canceledCtx, ended); err == nil {
				t.Fatal("settleTerminal succeeded despite transient snapshot lookup error")
			}
			row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
			testutil.FailErr(t, "GetSeries after deferred settlement", err)
			if row.ActiveScanID != ended.ID {
				t.Fatalf("ActiveScanID after failed lookup = %q, want %q retained for reconcileActive", row.ActiveScanID, ended.ID)
			}

			// Later reconcileActive succeeds and settles the scan properly.
			(seriesPlanner{c: cadence}).reconcileActive(ctx)
			clock.Advance(time.Minute)
			cadence.Tick(ctx)

			sastScans = scansForScanner(t, store, canonical, "lycaon-sast")
			if tc.wantRescan {
				if len(sastScans) != 2 {
					t.Fatalf("scans after deferred failed settlement = %d, want 2 (retried a.go)", len(sastScans))
				}
				completeCadenceScans(t, cadence, store)
			} else if len(sastScans) != 1 {
				t.Fatalf("person-stopped scan restarted after deferred settlement: count=%d, want 1", len(sastScans))
			}
		})
	}
}

func TestManualFullScanFailurePreservesPreBaselineOwedPaths(t *testing.T) {
	cases := []struct {
		name           string
		passStatus     api.CodeScanStatus
		displaceActive bool
		restartAfter   bool
	}{
		{name: "failed", passStatus: api.CodeScanStatusFailed},
		{name: "timed_out", passStatus: api.CodeScanStatusTimedOut},
		{name: "displaced_first_scan", passStatus: api.CodeScanStatusFailed, displaceActive: true},
		{name: "restart_in_between", passStatus: api.CodeScanStatusFailed, restartAfter: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := newTestClock()
			cadence, store, registry, dir, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)
			registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")

			if tc.displaceActive {
				// Start the first path scan, then displace it with a manual full pass.
				cadence.Tick(ctx)
				if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 1 {
					t.Fatalf("initial path scans = %d, want 1", len(got))
				}
				_, err := cadence.RequestFull(ctx, dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
				testutil.FailErr(t, "RequestFull displacing active", err)
				for _, ended := range endOpenScans(t, store, api.CodeScanStatusCanceled) {
					cadence.OnTerminal(ctx, ended)
				}
			} else {
				_, err := cadence.RequestFull(ctx, dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
				testutil.FailErr(t, "RequestFull", err)
			}

			// Dispatch the manual full pass.
			cadence.Tick(ctx)
			scans := scansForScanner(t, store, canonical, "lycaon-sast")
			wantBefore := 1
			if tc.displaceActive {
				wantBefore = 2
			}
			if len(scans) != wantBefore {
				t.Fatalf("scans after manual pass dispatch = %d, want %d", len(scans), wantBefore)
			}
			if scans[0].TargetKind != api.ScanTargetFull {
				t.Fatalf("manual pass target kind = %s, want full", scans[0].TargetKind)
			}

			if tc.restartAfter {
				// Simulate a host restart while the manual full pass is active.
				cadence = New(store, cadence.Coordinator, registry, cadence.Settings, cadence.Gates, cadence.Triggers)
				cadence.Now = clock.Now
			}

			// Fail or time out the manual full pass.
			for _, ended := range endOpenScans(t, store, tc.passStatus) {
				cadence.OnTerminal(ctx, ended)
			}

			if tc.restartAfter {
				// Simulate another restart after settlement before the retry tick.
				cadence = New(store, cadence.Coordinator, registry, cadence.Settings, cadence.Gates, cadence.Triggers)
				cadence.Now = clock.Now
			}

			// Advance past backoff and tick with no further writes: edited.go must be scanned.
			clock.Advance(time.Minute)
			cadence.Tick(ctx)
			scans = scansForScanner(t, store, canonical, "lycaon-sast")
			if len(scans) != wantBefore+1 {
				t.Fatalf("scans after retry tick = %d, want %d", len(scans), wantBefore+1)
			}
			retry := scans[0]
			if !slices.Equal(retry.TargetPaths, []string{"edited.go"}) {
				t.Fatalf("retry scan target paths = %v, want [edited.go]", retry.TargetPaths)
			}
		})
	}
}

func TestFailedRunRetriesGrowBackoffToLimitAndResetOnSuccess(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store, registry, _, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)
	registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")

	wantDelays := []time.Duration{
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		64 * time.Second,
		120 * time.Second,
		120 * time.Second,
	}

	for i, wantDelay := range wantDelays {
		attempt := i + 1
		cadence.Tick(ctx)
		if got := len(scansForScanner(t, store, canonical, "lycaon-sast")); got != attempt {
			t.Fatalf("attempt %d: enqueued scans = %d, want %d", attempt, got, attempt)
		}
		failAt := clock.Now()
		for _, ended := range endOpenScans(t, store, api.CodeScanStatusFailed) {
			cadence.OnTerminal(ctx, ended)
		}
		row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
		testutil.FailErr(t, "GetSeries after failed run", err)
		if row.ConsecutiveFailures != attempt {
			t.Fatalf("attempt %d: ConsecutiveFailures = %d, want %d", attempt, row.ConsecutiveFailures, attempt)
		}
		if gotDelay := row.DueAt.Sub(failAt); gotDelay != wantDelay {
			t.Fatalf("attempt %d: retry delay = %v, want %v", attempt, gotDelay, wantDelay)
		}
		// Advancing less than the backoff interval must not start the next attempt.
		if wantDelay > 4*time.Second {
			clock.Advance(4 * time.Second)
			cadence.Tick(ctx)
			if got := len(scansForScanner(t, store, canonical, "lycaon-sast")); got != attempt {
				t.Fatalf("attempt %d: retried early after 4s (scans=%d)", attempt, got)
			}
			clock.Advance(wantDelay - 4*time.Second)
		} else {
			clock.Advance(wantDelay)
		}
	}

	// Next attempt succeeds and resets ConsecutiveFailures back to 0.
	cadence.Tick(ctx)
	completeCadenceScans(t, cadence, store)
	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after success", err)
	if row.ConsecutiveFailures != 0 {
		t.Fatalf("ConsecutiveFailures after success = %d, want 0", row.ConsecutiveFailures)
	}
}

func TestFullPassUnavailableDispatchKeepsOwedPathsUntilRepaired(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store, registry, dir, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)

	// Request a manual full pass while lycaon-sast is still broken; dispatching
	// the full pass hits markUnavailableDispatch and must keep edited.go owed.
	_, err := cadence.RequestFull(ctx, dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "RequestFull with broken scanner", err)
	cadence.Tick(ctx)
	completeCadenceScans(t, cadence, store)

	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after unavailable full pass", err)
	if !row.Unavailable() {
		t.Fatalf("expected lycaon-sast unavailable after broken full pass, got %+v", row)
	}
	if !slices.Equal(row.DesiredPaths, []string{"edited.go"}) {
		t.Fatalf("DesiredPaths after unavailable full pass = %v, want [edited.go]", row.DesiredPaths)
	}

	// Once repaired, ticking with no further writes must scan edited.go.
	registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")
	clock.Advance(time.Minute)
	cadence.Tick(ctx)

	sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"edited.go"}) {
		t.Fatalf("scans after repair = %+v, want 1 scan for [edited.go]", sastScans)
	}
}

func TestUnreadableSelectionPreservesSeriesAndScanHistory(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(ctx, dir))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// v2\n"), 0o644))
	testutil.FailErr(t, "NoteWrites", noteCadenceWrites(ctx, cadence, dir, []string{"main.go"}))
	clock.Advance(5 * time.Second)
	cadence.Tick(ctx)
	completeCadenceScans(t, cadence, store)

	beforeSeries, err := store.Series.ListSeriesForPath(ctx, canonical)
	testutil.FailErr(t, "ListSeriesForPath before unread", err)
	beforeScans, err := store.Reads.ListByCanonicalPath(ctx, canonical)
	testutil.FailErr(t, "ListByCanonicalPath before unread", err)
	if len(beforeSeries) == 0 || len(beforeScans) == 0 {
		t.Fatalf("expected baseline series (%d) and scans (%d)", len(beforeSeries), len(beforeScans))
	}

	// Simulate an unreadable half-edited scanners.yaml via an UnreadSelection registry.
	baseReg := cadence.Registry
	cadence.Registry = &unreadSelectionRegistry{
		CodeScannerRegistry: baseReg,
		unread:              fmt.Errorf("could not read scanners.yaml: yaml: line 2: did not find expected node content"),
	}
	cadence.Tick(ctx)
	if err := noteCadenceWrites(ctx, cadence, dir, []string{"main.go"}); err == nil {
		t.Fatal("expected NoteWrites while unread to return unread selection error")
	}
	clock.Advance(time.Minute)
	cadence.Tick(ctx)

	afterSeries, err := store.Series.ListSeriesForPath(ctx, canonical)
	testutil.FailErr(t, "ListSeriesForPath after unread", err)
	afterScans, err := store.Reads.ListByCanonicalPath(ctx, canonical)
	testutil.FailErr(t, "ListByCanonicalPath after unread", err)
	if len(afterSeries) != len(beforeSeries) {
		t.Fatalf("series count after unreadable selection = %d, want %d (must remove nothing)", len(afterSeries), len(beforeSeries))
	}
	if len(afterScans) != len(beforeScans) {
		t.Fatalf("scan history count after unreadable selection = %d, want %d (must remove nothing)", len(afterScans), len(beforeScans))
	}
}

type unreadSelectionRegistry struct {
	scanbase.CodeScannerRegistry
	unread error
}

func (r *unreadSelectionRegistry) SelectForProject(_ context.Context, _ string, _ ...api.ScanCategory) scanbase.Selection {
	return scanbase.UnreadSelection(nil, r.unread)
}
