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
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedHeadSHA struct{ sha string }

func (f fixedHeadSHA) HeadSHA(context.Context, string) (string, error) { return f.sha, nil }

func seedNonEmptyProject(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
}

func defaultTestRegistry() *scantest.MockRegistry {
	return &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sca", CategoryList: []api.ScanCategory{api.ScanCategorySCA, api.ScanCategorySecurity}},
		&scantest.MockScanner{IDVal: "lycaon-secrets", CategoryList: []api.ScanCategory{api.ScanCategorySecret, api.ScanCategorySecurity}},
		&scantest.MockScanner{IDVal: "lycaon-sast", CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity}},
	}}
}

func newAttachCadence(t *testing.T, store *scanbase.SQLStore, coord scanbase.ScanCoordinator, registry scanbase.CodeScannerRegistry) *Service {
	t.Helper()
	secStore, err := settings.NewSecurityScannersStoreAt(filepath.Join(t.TempDir(), "missing.yaml"))
	testutil.FailErr(t, "security scanners store", err)
	return New(store, coord, registry, secStore, scancfg.DefaultGatesConfig(), nil)
}

// requireSeriesBased asserts every selected scanner holds the root's current
// generation as its base and returns the rows.
func requireSeriesBased(t *testing.T, cadence *Service, projectDir string) []scanbase.SeriesRow {
	t.Helper()
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "CanonicalPath", err)
	series, err := cadence.series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "ListSeriesForPath", err)
	if len(series) == 0 {
		t.Fatal("scan series missing")
	}
	for _, row := range series {
		if row.LastCoveredSnapshotID == "" || row.LastCoveredExecutionFingerprint == "" {
			t.Fatalf("scanner %q has no base after attach: %+v", row.ScannerID, row)
		}
		if row.DispatchToken != "" || !row.DueAt.IsZero() {
			t.Fatalf("scanner %q still armed after attach: %+v", row.ScannerID, row)
		}
	}
	return series
}

func TestAttachRecordsEveryScannersBaseWithoutScanning(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "baseline.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, fixedHeadSHA{sha: "deadbeef"})
	registry := defaultTestRegistry()
	selected, err := registry.List()
	testutil.FailErr(t, "list scanners", err)
	projectDir := t.TempDir()
	seedNonEmptyProject(t, projectDir)

	cadence := newAttachCadence(t, store, coord, registry)
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), projectDir))
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "CanonicalPath", err)
	scans, err := store.Reads.ListByCanonicalPath(context.Background(), canonical)
	testutil.FailErr(t, "ListByCanonicalPath", err)
	if len(scans) != 0 {
		t.Fatalf("attach scanned %d rows; automatic scanning is incremental only", len(scans))
	}
	series := requireSeriesBased(t, cadence, projectDir)
	if len(series) != len(selected) {
		t.Fatalf("series = %d, want one per selected scanner", len(series))
	}
	snapshot, _, err := coord.PublishSourceGeneration(context.Background(), canonical)
	testutil.FailErr(t, "publish generation", err)
	for _, row := range series {
		if row.LastCoveredSnapshotID != snapshot.ID {
			t.Fatalf("scanner %q base = %q, want the attach generation %q", row.ScannerID, row.LastCoveredSnapshotID, snapshot.ID)
		}
	}
}

func TestAttachOnEmptyRootStillRecordsABase(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "baseline-empty.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	cadence := newAttachCadence(t, store, coord, defaultTestRegistry())
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), projectDir))
	requireSeriesBased(t, cadence, projectDir)
}

func TestRequestFullScansEveryAdmittedFileOnce(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "baseline-full.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	registry := defaultTestRegistry()
	selected, err := registry.List()
	testutil.FailErr(t, "list scanners", err)
	projectDir := t.TempDir()
	seedNonEmptyProject(t, projectDir)
	cadence := newAttachCadence(t, store, coord, registry)
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), projectDir))

	first, err := cadence.RequestFull(context.Background(), projectDir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "RequestFull", err)
	if first.ID == "" || len(first.Members) != len(selected) || !first.Started() {
		t.Fatalf("full pass = %+v, want one started scan per scanner", first)
	}
	for _, member := range first.Members {
		scan := member.Scan
		if scan == nil || scan.TargetKind != api.ScanTargetFull || scan.Trigger != api.ScanTriggerManual || scan.AssessmentID != first.ID {
			t.Fatalf("full pass member = %+v", member)
		}
	}

	// A second request while the pass runs joins it: no new rows.
	second, err := cadence.RequestFull(context.Background(), projectDir, []string{"lycaon-sast"}, api.ScanTriggerScanPack, scanbase.FullScanContext{})
	testutil.FailErr(t, "RequestFull again", err)
	if second.ID != first.ID {
		t.Fatalf("second request did not join the running pass: %+v", second)
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "CanonicalPath", err)
	scans, err := store.Reads.ListByCanonicalPath(context.Background(), canonical)
	testutil.FailErr(t, "ListByCanonicalPath", err)
	if len(scans) != len(selected) {
		t.Fatalf("scan rows = %d, want the one running pass", len(scans))
	}
}

func TestRequestFullRejectsAScannerThatIsNotSelected(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "baseline-unknown.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()
	seedNonEmptyProject(t, projectDir)
	cadence := newAttachCadence(t, store, coord, defaultTestRegistry())
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), projectDir))

	_, err := cadence.RequestFull(context.Background(), projectDir, []string{"not-a-scanner"}, api.ScanTriggerManual, scanbase.FullScanContext{})
	var selection *scancatalog.ErrInvalidScanEngineSelection
	if !errors.As(err, &selection) {
		t.Fatalf("unknown scanner error = %v", err)
	}
	if _, err := cadence.RequestFull(context.Background(), projectDir, nil, api.ScanTriggerWriteBurst, scanbase.FullScanContext{}); err == nil {
		t.Fatal("an automatic trigger must not start a full pass")
	}
}

func scansForScanner(t *testing.T, store *scanbase.SQLStore, canonical, scannerID string) []api.CodeScan {
	t.Helper()
	all, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
	testutil.FailErr(t, "ListByCanonicalPath", err)
	var out []api.CodeScan
	for _, scan := range all {
		if scan.ScannerID == scannerID {
			out = append(out, scan)
		}
	}
	return out
}

func setupBrokenScannerWriteBeforeBaseline(t *testing.T, clock *testClock) (*Service, *scanbase.SQLStore, *scantest.MockRegistry, string, string) {
	t.Helper()
	ctx := t.Context()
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
	testutil.FailErr(t, "write edited.go", os.WriteFile(filepath.Join(dir, "edited.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "NoteWrites edited.go", noteCadenceWrites(ctx, cadence, dir, []string{"edited.go"}))
	clock.Advance(5 * time.Second)
	cadence.Tick(ctx)
	completeCadenceScans(t, cadence, store)

	if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 0 {
		t.Fatalf("broken lycaon-sast enqueued %d scans before repair", len(got))
	}
	return cadence, store, registry, dir, canonical
}

// A write observed before a scanner has a baseline is scanned once after the
// scanner is repaired and the process restarts; if that scan fails, the paths
// stay owed until a later scan completes.
func TestChangesBeforeFirstBaselineScannedAfterRepairAndRestart(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store, registry, dir, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)

	registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")
	restarted := New(store, cadence.Coordinator, registry, cadence.Settings, cadence.Gates, cadence.Triggers)
	restarted.Now = clock.Now
	restarted.AttachedRoots = func(context.Context) ([]string, error) {
		return []string{dir}, nil
	}

	restarted.Tick(ctx)
	sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"edited.go"}) {
		t.Fatalf("scans after restart = %+v, want one scan targeting edited.go", sastScans)
	}

	// If the first scan fails, the paths stay owed and no baseline is recorded.
	for _, failed := range endOpenScans(t, store, api.CodeScanStatusFailed) {
		restarted.OnTerminal(ctx, failed)
	}
	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after failed pre-baseline scan", err)
	if row.LastCoveredSnapshotID != "" || !slices.Equal(row.DesiredPaths, []string{"edited.go"}) {
		t.Fatalf("row after failed pre-baseline scan = %+v, want empty baseline and desired edited.go", row)
	}

	clock.Advance(10 * time.Second)
	restarted.Tick(ctx)
	sastScans = scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 2 || !slices.Equal(sastScans[1].TargetPaths, []string{"edited.go"}) {
		t.Fatalf("scans after retry = %+v, want second scan targeting edited.go", sastScans)
	}
	completeCadenceScans(t, restarted, store)

	row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after completed retry", err)
	if row.LastCoveredSnapshotID == "" || len(row.DesiredPaths) != 0 {
		t.Fatalf("row after completed retry = %+v, want baseline set and no desired paths", row)
	}
	clock.Advance(time.Minute)
	restarted.Tick(ctx)
	if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 2 {
		t.Fatalf("scans after idle tick = %d, want no extra scan", len(got))
	}
}

// The same pre-baseline write is scanned once after scanner repair without a
// process restart.
func TestChangesBeforeFirstBaselineScannedAfterRepairWithoutRestart(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store, registry, _, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)

	registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")
	cadence.Tick(ctx)
	sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"edited.go"}) {
		t.Fatalf("scans after repair = %+v, want one scan targeting edited.go", sastScans)
	}
	completeCadenceScans(t, cadence, store)

	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after completion", err)
	if row.LastCoveredSnapshotID == "" || len(row.DesiredPaths) != 0 {
		t.Fatalf("row after completion = %+v, want baseline set and no desired paths", row)
	}
	clock.Advance(time.Minute)
	cadence.Tick(ctx)
	if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 1 {
		t.Fatalf("scans after idle tick = %d, want 1", len(got))
	}
}

// A pre-baseline write also survives a folder disappearing while the scanner is
// repaired and is scanned once without another edit when the folder returns.
func TestChangesBeforeFirstBaselineSurviveTemporarilyMissingFolder(t *testing.T) {
	ctx := t.Context()
	clock := newTestClock()
	cadence, store, registry, dir, canonical := setupBrokenScannerWriteBeforeBaseline(t, clock)
	cadence.AttachedRoots = func(context.Context) ([]string, error) {
		return []string{dir}, nil
	}

	away := filepath.Join(t.TempDir(), "moved-away")
	testutil.FailErr(t, "move folder away", os.Rename(dir, away))
	registry.Contracts["lycaon-sast"] = healthyBundledContract("lycaon-sast")

	// Ticks while missing fail generation capture and keep edited.go owed.
	clock.Advance(time.Minute)
	cadence.Tick(ctx)
	if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 0 {
		t.Fatalf("scans while folder missing = %d, want 0", len(got))
	}
	row, err := store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries while missing", err)
	if row.LastCoveredSnapshotID != "" || !slices.Equal(row.DesiredPaths, []string{"edited.go"}) {
		t.Fatalf("row while missing = %+v, want empty baseline and desired edited.go", row)
	}

	// Bring the folder back without another write; the next tick scans edited.go once.
	testutil.FailErr(t, "restore folder", os.Rename(away, dir))
	clock.Advance(2 * time.Minute)
	cadence.Tick(ctx)
	sastScans := scansForScanner(t, store, canonical, "lycaon-sast")
	if len(sastScans) != 1 || !slices.Equal(sastScans[0].TargetPaths, []string{"edited.go"}) {
		t.Fatalf("scans after folder return = %+v, want one scan targeting edited.go", sastScans)
	}
	completeCadenceScans(t, cadence, store)

	row, err = store.Series.GetSeries(ctx, canonical, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after folder return", err)
	if row.LastCoveredSnapshotID == "" || len(row.DesiredPaths) != 0 {
		t.Fatalf("row after folder return = %+v, want baseline set and no desired paths", row)
	}
	clock.Advance(time.Minute)
	cadence.Tick(ctx)
	if got := scansForScanner(t, store, canonical, "lycaon-sast"); len(got) != 1 {
		t.Fatalf("scans after idle tick = %d, want 1", len(got))
	}
}
