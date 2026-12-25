package cadence

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"os"
	"path/filepath"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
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
	if len(series) != len(registry.Scanners) {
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
	projectDir := t.TempDir()
	seedNonEmptyProject(t, projectDir)
	cadence := newAttachCadence(t, store, coord, registry)
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), projectDir))

	first, err := cadence.RequestFull(context.Background(), projectDir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "RequestFull", err)
	if first.ID == "" || len(first.Members) != len(registry.Scanners) || !first.Started() {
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
	if len(scans) != len(registry.Scanners) {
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

// readableSelection selects what it is told to, or cannot say.
type readableSelection struct {
	*scantest.MockRegistry
	err error
}

func (r *readableSelection) List(categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.MockRegistry.List(categories...)
}

// A selection that cannot be read changes nothing. One without scanners ends
// what the folder's scanners still owed.
func TestAnUnreadSelectionKeepsTheSeries(t *testing.T) {
	cadence, store := newTestCadence(t, newTestClock())
	registry := &readableSelection{MockRegistry: defaultTestRegistry()}
	cadence.Registry = registry
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "baseline", cadence.BaselineRoot(t.Context(), dir))
	before := requireSeriesBased(t, cadence, dir)

	registry.err = errors.New("scanners.yaml: not valid")
	if err := cadence.NoteTree(t.Context(), dir, 1); !errors.Is(err, scanbase.ErrSelectionUnread) {
		t.Fatalf("note tree = %v, want the unread selection", err)
	}
	if _, err := cadence.SecurityOverview(t.Context(), dir, nil); !errors.Is(err, scanbase.ErrSelectionUnread) {
		t.Fatalf("overview = %v, want the unread selection", err)
	}
	if after := requireSeriesBased(t, cadence, dir); len(after) != len(before) {
		t.Fatalf("series = %d, want the %d from before", len(after), len(before))
	}

	registry.err, registry.Scanners = nil, nil
	testutil.FailErr(t, "note tree", cadence.NoteTree(t.Context(), dir, 1))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical path", err)
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list series", err)
	if len(rows) != 0 {
		t.Fatalf("series = %+v, want none without a scanner", rows)
	}
}
