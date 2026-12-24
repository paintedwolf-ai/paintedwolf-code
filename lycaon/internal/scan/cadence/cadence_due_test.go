package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scanner without a baseline, claim, running scan or known fault is always
// due, whoever stored it and however its first scan ends. So the next change is
// scanned by every scanner.
func TestScannerWithoutABaselineIsAlwaysDue(t *testing.T) {
	const broken = "lycaon-sca"
	type journey struct {
		cadence   *Service
		store     *scanbase.SQLStore
		dir       string
		canonical string
	}
	requestFull := func(scannerIDs ...string) func(context.Context, *Service, string) error {
		return func(ctx context.Context, c *Service, dir string) error {
			_, err := c.RequestFull(ctx, dir, scannerIDs, api.ScanTriggerManual, scanbase.FullScanContext{})
			return err
		}
	}
	first := map[string]func(context.Context, *Service, string) error{
		"attachment": func(ctx context.Context, c *Service, dir string) error { return c.BaselineRoot(ctx, dir) },
		"inventory":  func(ctx context.Context, c *Service, dir string) error { return c.NoteTree(ctx, dir, 1) },
		"write": func(ctx context.Context, c *Service, dir string) error {
			return noteCadenceWrites(ctx, c, dir, []string{"main.go"})
		},
		"full pass":             requestFull(),
		"pass over one scanner": requestFull("lycaon-sast"),
	}
	end := func(status api.CodeScanStatus) func(*testing.T, *journey) {
		return func(t *testing.T, j *journey) {
			for _, scan := range endOpenScans(t, j.store, status) {
				j.cadence.OnTerminal(t.Context(), scan)
				requireWorkDue(t, j.store, j.canonical, "a scan that is "+string(status))
			}
		}
	}
	restart := func(t *testing.T, j *journey) {
		j.cadence, j.store = restartCadence(t, j.cadence, j.store)
	}
	for name, tc := range map[string]struct {
		broken bool
		steps  []func(*testing.T, *journey)
	}{
		"complete":  {steps: []func(*testing.T, *journey){end(api.CodeScanStatusComplete)}},
		"failed":    {steps: []func(*testing.T, *journey){end(api.CodeScanStatusFailed)}},
		"timed out": {steps: []func(*testing.T, *journey){end(api.CodeScanStatusTimedOut)}},
		"canceled":  {steps: []func(*testing.T, *journey){end(api.CodeScanStatusCanceled)}},
		"canceled by a restart": {steps: []func(*testing.T, *journey){func(t *testing.T, j *journey) {
			endOpenScans(t, j.store, api.CodeScanStatusCanceled)
			restart(t, j)
		}}},
		"scanner mended by a restart": {broken: true, steps: []func(*testing.T, *journey){
			end(api.CodeScanStatusComplete),
			func(t *testing.T, j *journey) {
				j.cadence.Registry.(*scantest.MockRegistry).Contracts = nil
				restart(t, j)
			},
		}},
		"scanner mended while running": {broken: true, steps: []func(*testing.T, *journey){
			end(api.CodeScanStatusFailed),
			func(_ *testing.T, j *journey) { j.cadence.Registry.(*scantest.MockRegistry).Contracts = nil },
		}},
	} {
		for caller, store := range first {
			t.Run(caller+"/"+name, func(t *testing.T) {
				clock := newTestClock()
				cadence, sqlStore := newTestCadence(t, clock)
				if tc.broken {
					cadence.Registry.(*scantest.MockRegistry).Contracts = map[string]scancatalog.ScannerContract{broken: brokenBundledContract(broken)}
				}
				j := &journey{cadence: cadence, store: sqlStore, dir: t.TempDir()}
				seedNonEmptyProject(t, j.dir)
				var err error
				j.canonical, err = scanbase.CanonicalPath(j.dir)
				testutil.FailErr(t, "canonical root", err)
				testutil.FailErr(t, "store scanners", store(t.Context(), j.cadence, j.dir))
				requireWorkDue(t, j.store, j.canonical, caller)
				for _, step := range tc.steps {
					step(t, j)
					requireWorkDue(t, j.store, j.canonical, name)
					j.cadence.Tick(t.Context())
					requireWorkDue(t, j.store, j.canonical, name+" and a schedule pass")
				}
				requireNextChangeScanned(t, j.cadence, j.store, clock, j.dir)
			})
		}
	}
}

func TestChangeHeldForAnUnusableScannerIsScannedAfterARestart(t *testing.T) {
	const scanner = "lycaon-sca"
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	dir := t.TempDir()
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)

	registry := cadence.Registry.(*scantest.MockRegistry)
	registry.Contracts = map[string]scancatalog.ScannerContract{scanner: brokenBundledContract(scanner)}
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"main.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	registry.Contracts = nil
	_, store = restartCadence(t, cadence, store)
	requireWorkDue(t, store, canonical, "restart")
	requireScannedByAll(t, cadence, store, canonical, "main.go")
}

// unreadableRegistry stands for scanner settings that can't be read for a while.
// Meanwhile it returns the readable scanners.
type unreadableRegistry struct {
	*scantest.MockRegistry
	unread   error
	readable []string
}

func (r *unreadableRegistry) ListForProject(_ context.Context, _ string, categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	scanners, err := r.List(categories...)
	if r.unread == nil {
		return scanners, err
	}
	return slices.DeleteFunc(scanners, func(scanner scanbase.ScannerMeta) bool {
		return !slices.Contains(r.readable, scanner.ID)
	}), r.unread
}

// While the settings can't be read, no scanner is retired and those that can be
// read go on. Afterwards every scanner has scanned the change.
func TestUnreadableScannerSettingsRetireNothing(t *testing.T) {
	for name, readable := range map[string][]string{"none readable": nil, "one readable": {"lycaon-sast"}} {
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store := newTestCadence(t, clock)
			registry := &unreadableRegistry{MockRegistry: cadence.Registry.(*scantest.MockRegistry), readable: readable}
			cadence.Registry = registry
			dir := t.TempDir()
			testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
			canonical, err := scanbase.CanonicalPath(dir)
			testutil.FailErr(t, "canonical root", err)
			before, err := store.Series.ListSeriesForPath(t.Context(), canonical)
			testutil.FailErr(t, "read scanners", err)

			registry.unread = errors.New("scanner settings can't be read")
			seedNonEmptyProject(t, dir)
			testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"main.go"}))
			clock.Advance(time.Minute)
			cadence.Tick(t.Context())
			requireScannedBy(t, store, canonical, "main.go", readable)
			for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
				cadence.OnTerminal(t.Context(), scan)
			}
			after, err := store.Series.ListSeriesForPath(t.Context(), canonical)
			testutil.FailErr(t, "read scanners again", err)
			if len(after) != len(before) {
				t.Fatalf("%d of %d scanners are left while the settings can't be read", len(after), len(before))
			}

			registry.unread = nil
			clock.Advance(time.Minute)
			cadence.Tick(t.Context())
			requireScannedByAll(t, cadence, store, canonical, "main.go")
		})
	}
}

// A folder first seen while nothing can be read is not taken for one without scanners.
func TestAttachReportsUnreadableScannerSettings(t *testing.T) {
	cadence, _ := newTestCadence(t, newTestClock())
	unread := errors.New("scanner settings can't be read")
	cadence.Registry = &unreadableRegistry{MockRegistry: cadence.Registry.(*scantest.MockRegistry), unread: unread}
	dir := t.TempDir()
	if err := cadence.BaselineRoot(t.Context(), dir); !errors.Is(err, unread) {
		t.Fatalf("attach error = %v, want %v", err, unread)
	}
	if _, err := cadence.SecurityOverview(t.Context(), dir, nil); !errors.Is(err, unread) {
		t.Fatalf("overview error = %v, want %v", err, unread)
	}
}

func requireWorkDue(t *testing.T, store *scanbase.SQLStore, canonical, after string) {
	t.Helper()
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "read scanners", err)
	if len(rows) == 0 {
		t.Fatalf("no scanner is stored after %s", after)
	}
	for _, row := range rows {
		owes := row.WantsDispatch() || (row.LastCoveredSnapshotID == "" && row.ActiveScanID == "")
		if owes && row.DispatchToken == "" && !row.Unavailable() && row.DueAt.IsZero() {
			t.Fatalf("after %s nothing makes %s due: %+v", after, row.ScannerID, row)
		}
	}
}

// restartCadence replaces the process: only the database outlives it. The new
// one settles finished scans and runs the schedule once, as its loop does.
func restartCadence(t *testing.T, cadence *Service, store *scanbase.SQLStore) (*Service, *scanbase.SQLStore) {
	t.Helper()
	next := scanbase.NewSQLStore(store.DB())
	restarted := New(next, cadence.Coordinator, cadence.Registry, cadence.Settings, cadence.Gates, cadence.Triggers)
	restarted.Scopes, restarted.Now = cadence.Scopes, cadence.Now
	seriesPlanner{c: restarted}.reconcileActive(t.Context())
	restarted.Tick(t.Context())
	return restarted, next
}

func endOpenScans(t *testing.T, store *scanbase.SQLStore, status api.CodeScanStatus) []api.CodeScan {
	t.Helper()
	var ended []api.CodeScan
	for {
		claimed, err := store.Runs.ClaimNext(t.Context())
		if errors.Is(err, scanbase.ErrNoPendingScans) {
			return ended
		}
		testutil.FailErr(t, "claim scan", err)
		var won bool
		if status == api.CodeScanStatusComplete {
			won, err = store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
		} else {
			won, err = store.Runs.FinalizeFailure(t.Context(), claimed, status, "", string(status))
		}
		testutil.FailErr(t, "end scan", err)
		if !won {
			t.Fatalf("scan %s ended without its claim", claimed.ID)
		}
		scan, err := store.Reads.Get(t.Context(), claimed.ID)
		testutil.FailErr(t, "read ended scan", err)
		ended = append(ended, *scan)
	}
}

func requireNextChangeScanned(t *testing.T, cadence *Service, store *scanbase.SQLStore, clock *testClock, dir string) {
	t.Helper()
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "next.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"next.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	requireScannedByAll(t, cadence, store, canonical, "next.go")
}

func requireScannedByAll(t *testing.T, cadence *Service, store *scanbase.SQLStore, canonical, path string) {
	t.Helper()
	scanners, err := scanbase.ListSelectedScanners(t.Context(), cadence.Registry, canonical)
	testutil.FailErr(t, "read selected scanners", err)
	var selected []string
	for _, scanner := range scanners {
		selected = append(selected, scanner.ID)
	}
	requireScannedBy(t, store, canonical, path, selected)
}

func requireScannedBy(t *testing.T, store *scanbase.SQLStore, canonical, path string, want []string) {
	t.Helper()
	scans, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
	testutil.FailErr(t, "read scans", err)
	var scanned []string
	for _, scan := range scans {
		if slices.Equal(scan.TargetPaths, []string{path}) {
			scanned = append(scanned, scan.ScannerID)
		}
	}
	slices.Sort(scanned)
	if want = slices.Sorted(slices.Values(want)); !slices.Equal(scanned, want) {
		t.Fatalf("%s was scanned by %v, want %v", path, scanned, want)
	}
}
