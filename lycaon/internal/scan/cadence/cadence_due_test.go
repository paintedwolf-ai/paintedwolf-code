package cadence

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	type course struct {
		broken bool
		steps  []func(*testing.T, *journey)
	}
	courses := map[string]course{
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
	}
	for _, status := range api.CodeScanStatusTerminalValues() {
		courses[string(status)] = course{steps: []func(*testing.T, *journey){end(status)}}
	}
	for name, tc := range courses {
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
				for _, scan := range endOpenScans(t, j.store, api.CodeScanStatusComplete) {
					j.cadence.OnTerminal(t.Context(), scan)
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

// projectRegistry answers for a project as the host's registry does: while the
// selection can't be read, the stored scanners stay selected.
type projectRegistry struct {
	*scantest.MockRegistry
	series *scanbase.SeriesStore
	unread error
}

func (r *projectRegistry) SelectForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) scanbase.Selection {
	scanners, err := r.List(categories...)
	if err != nil {
		return scanbase.UnreadSelection(nil, err)
	}
	if r.unread == nil {
		return scanbase.ReadSelection(scanners)
	}
	stored, err := r.series.ScannerIDsForPath(ctx, projectDir)
	if err != nil {
		return scanbase.UnreadSelection(nil, err)
	}
	return scanbase.UnreadSelection(slices.DeleteFunc(scanners, func(scanner scanbase.ScannerMeta) bool { return !slices.Contains(stored, scanner.ID) }), r.unread)
}

func newProjectCadence(t *testing.T, clock *testClock) (*Service, *scanbase.SQLStore, *projectRegistry) {
	t.Helper()
	cadence, store := newTestCadence(t, clock)
	registry := &projectRegistry{MockRegistry: cadence.Registry.(*scantest.MockRegistry), series: store.Series}
	cadence.Registry = registry
	return cadence, store, registry
}

// While the selection can't be read, the stored scanners go on, none is added or
// retired, and the overview says why. Afterwards the selection applies again.
func TestUnreadableSelectionKeepsTheStoredScanners(t *testing.T) {
	clock := newTestClock()
	cadence, store, registry := newProjectCadence(t, clock)
	all := registry.Scanners
	registry.Scanners = all[:len(all)-1]
	dir := t.TempDir()
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	before, err := store.Series.ScannerIDsForPath(t.Context(), dir)
	testutil.FailErr(t, "read scanners", err)

	registry.Scanners = all
	registry.unread = errors.New("broken settings")
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"main.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	requireScannedBy(t, store, canonical, "main.go", before)
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	overview, err := cadence.SecurityOverview(t.Context(), dir, nil, nil)
	testutil.FailErr(t, "overview", err)
	if overview.SelectionUnread != "broken settings" || len(overview.Scanners) != len(before) {
		t.Errorf("overview = %+v, want the cause and scanners %v", overview, before)
	}
	pass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "scan by hand", err)
	if got := pass.ScannerIDs(); !slices.Equal(got, before) {
		t.Errorf("scan by hand runs %v, want %v", got, before)
	}
	var unread *scancatalog.UnreadSelectionError
	added := all[len(all)-1].ID()
	if _, err := cadence.RequestFull(t.Context(), dir, []string{added}, api.ScanTriggerManual, scanbase.FullScanContext{}); !errors.As(err, &unread) {
		t.Errorf("scan by %s = %v, want the cause", added, err)
	}

	registry.unread = nil
	testutil.FailErr(t, "attach after the repair", cadence.BaselineRoot(t.Context(), dir))
	after, err := store.Series.ScannerIDsForPath(t.Context(), dir)
	testutil.FailErr(t, "read scanners after the repair", err)
	if len(after) != len(all) {
		t.Fatalf("scanners after the repair = %v, want all %d", after, len(all))
	}
}

// A scanner that is turned off leaves the schedule at once. So settings that
// break before its running scan ends do not bring it back.
func TestScannerTurnedOffWhileItsScanRunsStaysOff(t *testing.T) {
	clock := newTestClock()
	cadence, store, registry := newProjectCadence(t, clock)
	all := registry.Scanners
	off := all[len(all)-1].ID()
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	_, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "start scans", err)

	registry.Scanners = all[:len(all)-1]
	testutil.FailErr(t, "turn the scanner off", cadence.ApplySelection(t.Context()))
	left, err := store.Series.ScannerIDsForPath(t.Context(), dir)
	testutil.FailErr(t, "read scanners", err)
	if len(left) != len(all)-1 || slices.Contains(left, off) {
		t.Fatalf("scanners = %v, want all but %s", left, off)
	}
	registry.Scanners, registry.unread = all, errors.New("broken settings")
	ended := endOpenScans(t, store, api.CodeScanStatusComplete)
	if len(ended) != len(all) {
		t.Fatalf("%d scans ended, want the running scan of every scanner", len(ended))
	}
	for _, scan := range ended {
		cadence.OnTerminal(t.Context(), scan)
	}

	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(dir, "next.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"next.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	requireScannedBy(t, store, canonical, "next.go", left)
}

// A project opened while its selection can't be read has none from before.
func TestUnreadableSelectionOfANewProjectSchedulesNothing(t *testing.T) {
	cadence, store, registry := newProjectCadence(t, newTestClock())
	registry.unread = errors.New("broken settings")
	dir := t.TempDir()
	_, scanErr := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	for step, err := range map[string]error{"attach": cadence.BaselineRoot(t.Context(), dir), "scan by hand": scanErr} {
		var unread *scancatalog.UnreadSelectionError
		if !errors.As(err, &unread) {
			t.Errorf("%s = %v, want the cause", step, err)
		}
	}
	stored, err := store.Series.ScannerIDsForPath(t.Context(), dir)
	testutil.FailErr(t, "read scanners", err)
	overview, err := cadence.SecurityOverview(t.Context(), dir, nil, nil)
	testutil.FailErr(t, "overview", err)
	if len(stored) != 0 || overview.SelectionUnread != "broken settings" || len(overview.Scanners) != 0 {
		t.Fatalf("stored %v, overview %+v, want no scanner and the cause", stored, overview)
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
	restarted.Scopes, restarted.Now, restarted.AttachedRoots = cadence.Scopes, cadence.Now, cadence.AttachedRoots
	seriesPlanner{c: restarted}.reconcileActive(t.Context())
	restarted.Tick(t.Context())
	return restarted, next
}

func endOpenScans(t *testing.T, store *scanbase.SQLStore, status api.CodeScanStatus) []api.CodeScan {
	t.Helper()
	if status == api.CodeScanStatusSuperseded {
		return supersedePendingScans(t, store)
	}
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

// supersedePendingScans redirects every scan to finished compatible evidence.
func supersedePendingScans(t *testing.T, store *scanbase.SQLStore) []api.CodeScan {
	t.Helper()
	roots, err := store.Series.ListRoots(t.Context())
	testutil.FailErr(t, "read roots", err)
	var ended []api.CodeScan
	for _, root := range roots {
		open, err := store.Reads.OpenScansForPath(t.Context(), root)
		testutil.FailErr(t, "read open scans", err)
		for _, scan := range open {
			evidence := scan
			evidence.ID, evidence.Status, evidence.AssessmentID = "evidence-"+scan.ID, api.CodeScanStatusComplete, ""
			testutil.FailErr(t, "insert evidence", store.Runs.Insert(t.Context(), evidence, evidence.TargetPaths, ""))
			won, err := store.Runs.MarkPendingSuperseded(t.Context(), scan.ID, evidence.ID)
			testutil.FailErr(t, "supersede scan", err)
			if !won {
				t.Fatalf("scan %s was no longer pending", scan.ID)
			}
			latest, err := store.Reads.Get(t.Context(), scan.ID)
			testutil.FailErr(t, "read superseded scan", err)
			ended = append(ended, *latest)
		}
	}
	return ended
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
	var selected []string
	for _, scanner := range scanbase.SelectedScanners(t.Context(), cadence.Registry, canonical).Scanners(func(cause *scancatalog.UnreadSelectionError) {
		t.Fatalf("read selected scanners: %v", cause)
	}) {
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

// Turning off the last scanner of a folder removes every row; turning it back on
// (with or without a restart in between) still discovers the attached folder,
// records its baseline, and scans the next write.
func TestTurningOffLastScannerAndBackOnScansNextWrite(t *testing.T) {
	for _, withRestart := range []bool{false, true} {
		name := "without restart"
		if withRestart {
			name = "with restart"
		}
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store, registry := newProjectCadence(t, clock)
			all := append([]scanbase.CodeScanner(nil), registry.Scanners...)
			dir := t.TempDir()
			seedNonEmptyProject(t, dir)
			cadence.AttachedRoots = func(context.Context) ([]string, error) {
				return []string{dir}, nil
			}
			testutil.FailErr(t, "initial baseline", cadence.BaselineRoot(t.Context(), dir))
			for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
				cadence.OnTerminal(t.Context(), scan)
			}

			registry.Scanners = nil
			testutil.FailErr(t, "turn all scanners off", cadence.ApplySelection(t.Context()))
			if rows, err := store.Series.ScannerIDsForPath(t.Context(), dir); err != nil || len(rows) != 0 {
				t.Fatalf("rows after turning all off = %v (err=%v), want none", rows, err)
			}

			registry.Scanners = all
			if withRestart {
				cadence, store = restartCadence(t, cadence, store)
			} else {
				testutil.FailErr(t, "turn scanners back on", cadence.ApplySelection(t.Context()))
				clock.Advance(time.Minute)
				cadence.Tick(t.Context())
			}
			for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
				cadence.OnTerminal(t.Context(), scan)
			}
			requireNextChangeScanned(t, cadence, store, clock, dir)
		})
	}
}

// Replacing selected scanners retires deselected rows and stores new ones in one
// transaction: a failure storing the new scanner rolls back deleting the old one
// and suppresses the change notification.
func TestSyncLockedReplacesSelectionInOneTransaction(t *testing.T) {
	clock := newTestClock()
	cadence, store, registry := newProjectCadence(t, clock)
	if len(registry.Scanners) < 2 {
		t.Fatalf("fixture has %d scanners, want at least 2", len(registry.Scanners))
	}
	first, second := registry.Scanners[0], registry.Scanners[1]
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	registry.Scanners = []scanbase.CodeScanner{first}
	testutil.FailErr(t, "baseline first", cadence.BaselineRoot(t.Context(), dir))

	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	_, err = store.DB().ExecContext(t.Context(),
		`CREATE TRIGGER abort_sync_insert BEFORE INSERT ON scan_series WHEN NEW.scanner_id = '`+second.ID()+`' BEGIN SELECT RAISE(ABORT, 'injected sync abort'); END`)
	testutil.FailErr(t, "install sync abort trigger", err)

	registry.Scanners = []scanbase.CodeScanner{second}
	changed := store.Series.Changed.Wake()
	select {
	case <-changed:
	default:
	}
	if err := cadence.ApplySelection(t.Context()); err == nil || !strings.Contains(err.Error(), "injected sync abort") {
		t.Fatalf("ApplySelection err = %v, want injected sync abort", err)
	}
	select {
	case <-changed:
		t.Fatal("Changed notified despite rolled-back SyncSeries")
	default:
	}
	stored, err := store.Series.ScannerIDsForPath(t.Context(), canonical)
	testutil.FailErr(t, "read scanners after rollback", err)
	if !slices.Equal(stored, []string{first.ID()}) {
		t.Fatalf("stored scanners after rollback = %v, want [%s]", stored, first.ID())
	}

	_, err = store.DB().ExecContext(t.Context(), `DROP TRIGGER abort_sync_insert`)
	testutil.FailErr(t, "drop sync abort trigger", err)
	changed = store.Series.Changed.Wake()
	testutil.FailErr(t, "switch selection", cadence.ApplySelection(t.Context()))
	select {
	case <-changed:
	default:
		t.Fatal("expected change notification from committed SyncSeries")
	}
	stored, err = store.Series.ScannerIDsForPath(t.Context(), canonical)
	testutil.FailErr(t, "read scanners", err)
	if !slices.Equal(stored, []string{second.ID()}) {
		t.Fatalf("stored scanners = %v, want [%s]", stored, second.ID())
	}
}

// NoteWrites and NoteTree persist all scanners for a folder in one transaction:
// a failure on the second scanner rolls back the first scanner's update too.
func TestNoteWritesAndNoteTreeStoreAllScannersAtOnce(t *testing.T) {
	clock := newTestClock()
	cadence, store, registry := newProjectCadence(t, clock)
	if len(registry.Scanners) < 2 {
		t.Fatalf("fixture has %d scanners, want at least 2", len(registry.Scanners))
	}
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "baseline", cadence.BaselineRoot(t.Context(), dir))
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	secondID := registry.Scanners[1].ID()
	installAbort := func() {
		t.Helper()
		_, err := store.DB().ExecContext(t.Context(),
			`CREATE TRIGGER abort_second_update BEFORE UPDATE ON scan_series WHEN NEW.scanner_id = '`+secondID+`' BEGIN SELECT RAISE(ABORT, 'injected batch abort'); END`)
		testutil.FailErr(t, "install update abort trigger", err)
	}
	dropAbort := func() {
		t.Helper()
		_, err := store.DB().ExecContext(t.Context(), `DROP TRIGGER abort_second_update`)
		testutil.FailErr(t, "drop update abort trigger", err)
	}

	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "batch.go"), []byte("package main\n"), 0o600))
	installAbort()
	changed := store.Series.Changed.Wake()
	select {
	case <-changed:
	default:
	}
	if err := noteCadenceWrites(t.Context(), cadence, dir, []string{"batch.go"}); err == nil || !strings.Contains(err.Error(), "injected batch abort") {
		t.Fatalf("NoteWrites err = %v, want injected batch abort", err)
	}
	select {
	case <-changed:
		t.Fatal("Changed notified despite rolled-back NoteWrites")
	default:
	}
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list after aborted writes", err)
	for _, row := range rows {
		if len(row.DesiredPaths) != 0 {
			t.Fatalf("scanner %s kept partial DesiredPaths %v after rolled-back NoteWrites", row.ScannerID, row.DesiredPaths)
		}
	}
	dropAbort()

	testutil.FailErr(t, "note writes", noteCadenceWrites(t.Context(), cadence, dir, []string{"batch.go"}))
	rows, err = store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list after writes", err)
	for _, row := range rows {
		if !slices.Equal(row.DesiredPaths, []string{"batch.go"}) {
			t.Fatalf("scanner %s DesiredPaths = %v, want [batch.go]", row.ScannerID, row.DesiredPaths)
		}
	}

	testutil.FailErr(t, "note tree baseline", cadence.NoteTree(t.Context(), dir, 10))
	installAbort()
	changed = store.Series.Changed.Wake()
	select {
	case <-changed:
	default:
	}
	if err := cadence.NoteTree(t.Context(), dir, 200); err == nil || !strings.Contains(err.Error(), "injected batch abort") {
		t.Fatalf("NoteTree err = %v, want injected batch abort", err)
	}
	select {
	case <-changed:
		t.Fatal("Changed notified despite rolled-back NoteTree")
	default:
	}
	rows, err = store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list after aborted tree", err)
	for _, row := range rows {
		if row.LastFileCount != 10 {
			t.Fatalf("scanner %s LastFileCount = %d after rolled-back NoteTree, want 10", row.ScannerID, row.LastFileCount)
		}
	}
	dropAbort()

	testutil.FailErr(t, "note tree drift", cadence.NoteTree(t.Context(), dir, 200))
	rows, err = store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list after tree", err)
	for _, row := range rows {
		if row.LastFileCount != 200 {
			t.Fatalf("scanner %s LastFileCount = %d, want 200", row.ScannerID, row.LastFileCount)
		}
	}
}

// Adding a second scanner to a folder that already has a row still reconciles
// on restart even when ApplySelection failed or the process stopped before it,
// so the newly added scanner baselines first and scans the next write.
func TestAddingSecondScannerAfterFailedApplyOrStopScansNextWrite(t *testing.T) {
	for _, failApply := range []bool{true, false} {
		name := "stop before apply then restart"
		if failApply {
			name = "apply fails then restart"
		}
		t.Run(name, func(t *testing.T) {
			clock := newTestClock()
			cadence, store, registry := newProjectCadence(t, clock)
			if len(registry.Scanners) < 2 {
				t.Fatalf("fixture has %d scanners, want at least 2", len(registry.Scanners))
			}
			first, second := registry.Scanners[0], registry.Scanners[1]
			dir := t.TempDir()
			seedNonEmptyProject(t, dir)
			cadence.AttachedRoots = func(context.Context) ([]string, error) {
				return []string{dir}, nil
			}
			registry.Scanners = []scanbase.CodeScanner{first}
			testutil.FailErr(t, "baseline first", cadence.BaselineRoot(t.Context(), dir))
			for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
				cadence.OnTerminal(t.Context(), scan)
			}

			registry.Scanners = []scanbase.CodeScanner{first, second}
			if failApply {
				_, err := store.DB().ExecContext(t.Context(),
					`CREATE TRIGGER abort_apply_second BEFORE INSERT ON scan_series WHEN NEW.scanner_id = '`+second.ID()+`' BEGIN SELECT RAISE(ABORT, 'injected apply abort'); END`)
				testutil.FailErr(t, "install apply abort trigger", err)
				if err := cadence.ApplySelection(t.Context()); err == nil || !strings.Contains(err.Error(), "injected apply abort") {
					t.Fatalf("ApplySelection err = %v, want injected apply abort", err)
				}
				_, err = store.DB().ExecContext(t.Context(), `DROP TRIGGER abort_apply_second`)
				testutil.FailErr(t, "drop apply abort trigger", err)
			}

			cadence, store = restartCadence(t, cadence, store)
			for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
				cadence.OnTerminal(t.Context(), scan)
			}
			requireNextChangeScanned(t, cadence, store, clock, dir)
		})
	}
}

// An attached root whose path fails resolution with a non-missing error during
// resume is logged and left unresumed so the quick-look retry reconciles it
// once the folder is readable.
func TestResumeRetriesUnreadableAttachedRoot(t *testing.T) {
	clock := newTestClock()
	cadence, store, _ := newProjectCadence(t, clock)
	unreadable := filepath.Join(t.TempDir(), "not-a-dir-yet")
	testutil.FailErr(t, "write placeholder file", os.WriteFile(unreadable, []byte("x"), 0o600))
	cadence.AttachedRoots = func(context.Context) ([]string, error) {
		return []string{unreadable}, nil
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cadence.Tick(t.Context())
	if !strings.Contains(logs.String(), "skip unreadable attached scan root") {
		t.Fatalf("warn log = %q, want unreadable attached root warning", logs.String())
	}
	if cadence.resumed {
		t.Fatal("cadence.resumed = true despite unreadable attached root")
	}

	testutil.FailErr(t, "remove placeholder file", os.Remove(unreadable))
	testutil.FailErr(t, "create root", os.MkdirAll(unreadable, 0o700))
	seedNonEmptyProject(t, unreadable)
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	if !cadence.resumed {
		t.Fatal("cadence.resumed = false after attached root became readable")
	}
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	requireNextChangeScanned(t, cadence, store, clock, unreadable)
}

// When listing attached folders fails once during ApplySelection on an already
// started service, resumed is cleared so the next healthy tick creates the new
// scanner's baseline without any write and the next edit scans as a delta.
func TestApplySelectionRootsFailureRetriesOnNextTickWithoutWrite(t *testing.T) {
	clock := newTestClock()
	cadence, store, registry := newProjectCadence(t, clock)
	if len(registry.Scanners) < 2 {
		t.Fatalf("fixture has %d scanners, want at least 2", len(registry.Scanners))
	}
	first, second := registry.Scanners[0], registry.Scanners[1]
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	var rootsErr error
	cadence.AttachedRoots = func(context.Context) ([]string, error) {
		if rootsErr != nil {
			return nil, rootsErr
		}
		return []string{dir}, nil
	}
	registry.Scanners = []scanbase.CodeScanner{first}
	testutil.FailErr(t, "baseline first", cadence.BaselineRoot(t.Context(), dir))
	cadence.Tick(t.Context())
	if !cadence.resumed {
		t.Fatal("cadence.resumed = false after initial tick")
	}
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}

	registry.Scanners = []scanbase.CodeScanner{first, second}
	rootsErr = errors.New("projects store temporarily unavailable")
	if err := cadence.ApplySelection(t.Context()); err == nil || !strings.Contains(err.Error(), "projects store temporarily unavailable") {
		t.Fatalf("ApplySelection err = %v, want projects store error", err)
	}
	if cadence.resumed {
		t.Fatal("cadence.resumed = true after failed ApplySelection")
	}

	rootsErr = nil
	clock.Advance(time.Minute)
	cadence.Tick(t.Context())
	if !cadence.resumed {
		t.Fatal("cadence.resumed = false after healthy retry tick")
	}
	for _, scan := range endOpenScans(t, store, api.CodeScanStatusComplete) {
		cadence.OnTerminal(t.Context(), scan)
	}
	requireNextChangeScanned(t, cadence, store, clock, dir)
}
