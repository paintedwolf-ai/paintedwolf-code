package sourceledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// faultySnapshots stands in for the outside snapshot port: it counts what it
// captures, can replace the scope, and can fail a capture of one folder.
type faultySnapshots struct {
	outsideSnapshotPort
	scope func(root string, omit []string) *sourcescope.Scope
	// fail answers the nth capture of root (1 is the baseline) when ok.
	fail func(n int, root string) (sourcesnapshot.Snapshot, error, bool)

	mu    sync.Mutex
	calls map[string]int
}

func (f *faultySnapshots) Ensure(ctx context.Context, req sourcesnapshot.Request) (sourcesnapshot.Snapshot, error) {
	root := req.Roots[0].Path
	f.mu.Lock()
	if f.calls == nil {
		f.calls = make(map[string]int)
	}
	f.calls[root]++
	n := f.calls[root]
	f.mu.Unlock()
	if f.fail != nil {
		if snapshot, err, ok := f.fail(n, root); ok {
			return snapshot, err
		}
	}
	return f.outsideSnapshotPort.Ensure(ctx, req)
}

func (f *faultySnapshots) OutsideScope(root string, omit []string) *sourcescope.Scope {
	if f.scope != nil {
		return f.scope(root, omit)
	}
	return f.outsideSnapshotPort.OutsideScope(root, omit)
}

func (f *faultySnapshots) captures() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.calls {
		total += n
	}
	return total
}

func installSnapshots(store *Store, fault *faultySnapshots) *faultySnapshots {
	fault.outsideSnapshotPort = store.Commands.outsideSnapshots
	store.Commands.outsideSnapshots = fault
	return fault
}

// outsideDir is a folder beyond the project, spelled as the tools resolve it.
func outsideDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside folder", err)
	return dir
}

func outsideRel(t *testing.T, abs string) string {
	t.Helper()
	rel, ok := projectroot.OutsideRel(abs)
	if !ok {
		t.Fatalf("%s has no outside-namespace path", abs)
	}
	return rel
}

func openOutsideWindow(t *testing.T, store *Store, ctx context.Context, root string, outside ...string) *OpenCommandWindow {
	t.Helper()
	specs := make([]OutsideRootSpec, 0, len(outside))
	for _, path := range outside {
		specs = append(specs, OutsideRootSpec{Path: path})
	}
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), Outside: specs, SessionID: "s1", Turn: 3,
		ToolCallID: "call-1", ToolName: "command", CommandLine: "make install",
	})
	testutil.FailErr(t, "open command window", err)
	return window
}

// storedCoverage reads a window's coverage rows, keyed by folder path.
func storedCoverage(t *testing.T, store *Store, ctx context.Context, windowID string) map[string]FolderCoverage {
	t.Helper()
	raw, err := json.Marshal([]string{windowID})
	testutil.FailErr(t, "encode window id", err)
	byWindow, err := store.Commands.windowCoverage(ctx, string(raw))
	testutil.FailErr(t, "read window coverage", err)
	out := make(map[string]FolderCoverage)
	for _, folder := range byWindow[windowID] {
		out[folder.RootID+":"+folder.Path] = folder
	}
	return out
}

func outsideKey(outside, rel string) string { return outside + ":" + rel }

func sessionWalk(t *testing.T, store *Store, ctx context.Context) WalkResult {
	t.Helper()
	walk, err := store.Walk.QueryWalk(ctx, "p1", Baseline{Kind: BaselineSession, SessionID: "s1"}, 100, 0, CommitLens{})
	testutil.FailErr(t, "walk the chat", err)
	return walk
}

func TestCommandWindowRecordsOutsideWriteRootChangesACFL16(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	outside := outsideRoot(t, store, ctx)
	dir := outsideDir(t)
	writeRootFile(t, dir, "edit.conf", "a = 1\n")
	writeRootFile(t, dir, "gone.conf", "old\n")

	window := openOutsideWindow(t, store, ctx, root, dir)
	writeRootFile(t, dir, "edit.conf", "a = 2\n")
	writeRootFile(t, dir, "sub/new.conf", "fresh\n")
	testutil.FailErr(t, "remove gone.conf", os.Remove(filepath.Join(dir, "gone.conf")))
	closeAndSettle(t, ctx, window)

	effects := effectsByPath(sessionWalk(t, store, ctx))
	want := map[string]api.SourceChangeOp{
		outsideRel(t, filepath.Join(dir, "edit.conf")):    api.SourceChangeOpWrite,
		outsideRel(t, filepath.Join(dir, "sub/new.conf")): api.SourceChangeOpCreate,
		outsideRel(t, filepath.Join(dir, "gone.conf")):    api.SourceChangeOpDelete,
	}
	for path, op := range want {
		effect, ok := effects[path]
		if !ok {
			t.Fatalf("chat review lacks %s: %+v", path, effects)
		}
		if effect.RootID != outside || effect.Op != op || effect.CommandWindowID != window.ID || effect.Cause != CauseCommandWindow ||
			effect.CaptureQuality != string(sourcesnapshot.CaptureReconciled) || effect.SessionID != "s1" || effect.Turn != 3 || effect.ToolCallID != "call-1" {
			t.Fatalf("%s effect = %+v, want an observed %s linked to the window", path, effect, op)
		}
	}
	refs, err := store.queries.ListSourceChatFiles(ctx, "s1")
	testutil.FailErr(t, "list chat references", err)
	if len(refs) != len(want) {
		t.Fatalf("chat references = %+v, want one per changed outside file", refs)
	}
	coverage := storedCoverage(t, store, ctx, window.ID)
	if got := coverage[outsideKey(outside, outsideRel(t, dir))]; got.State != api.SourceWindowCoverageComplete {
		t.Fatalf("outside coverage = %+v, want complete", coverage)
	}
	if got := coverage["r1:"]; got.State != api.SourceWindowCoverageComplete {
		t.Fatalf("attached coverage = %+v, want complete", coverage)
	}
}

// A file a tool already recorded is not recorded again by the window.
func TestCommandWindowLeavesRecordedOutsideWritesAloneACFL16(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	outside := outsideRoot(t, store, ctx)
	dir := outsideDir(t)
	window := openOutsideWindow(t, store, ctx, root, dir)
	writeRootFile(t, dir, "tool.txt", "by the tool\n")
	recordOutside(t, store, ctx, outside, "s1", outsideRel(t, filepath.Join(dir, "tool.txt")), "by the tool\n")
	closeAndSettle(t, ctx, window)
	var operations int
	testutil.FailErr(t, "count window operations", store.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_operations WHERE command_window_id = ?`, window.ID).Scan(&operations))
	if operations != 0 {
		t.Fatalf("window recorded %d operations for a write the tool recorded", operations)
	}
}

func TestOneFailingOutsideRootKeepsTheOthersChangesACFL17(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	outside := outsideRoot(t, store, ctx)
	good, bad := outsideDir(t), outsideDir(t)
	installSnapshots(store, &faultySnapshots{fail: func(n int, folder string) (sourcesnapshot.Snapshot, error, bool) {
		return sourcesnapshot.Snapshot{}, errors.New("permission denied"), n == 2 && folder == bad
	}})
	window := openOutsideWindow(t, store, ctx, root, good, bad)
	writeRootFile(t, good, "kept.txt", "kept\n")
	writeRootFile(t, bad, "unknown.txt", "unknown\n")
	closeAndSettle(t, ctx, window)

	effects := effectsByPath(sessionWalk(t, store, ctx))
	if _, ok := effects[outsideRel(t, filepath.Join(good, "kept.txt"))]; !ok {
		t.Fatalf("the healthy root's change was lost: %+v", effects)
	}
	if _, ok := effects[outsideRel(t, filepath.Join(bad, "unknown.txt"))]; ok {
		t.Fatal("the failed root reported a change it could not observe")
	}
	coverage := storedCoverage(t, store, ctx, window.ID)
	if got := coverage[outsideKey(outside, outsideRel(t, good))]; got.State != api.SourceWindowCoverageComplete {
		t.Fatalf("healthy root coverage = %+v", got)
	}
	if got := coverage[outsideKey(outside, outsideRel(t, bad))]; got.State != api.SourceWindowCoverageNotObserved || got.Reason != api.SourceWindowGapIoError {
		t.Fatalf("failed root coverage = %+v, want not observed for an I/O error", got)
	}
}

func TestEachNotObservedReasonIsStoredDistinctlyACFL17(t *testing.T) {
	missing := sourcesnapshot.Snapshot{ID: "snapshot-the-store-never-held"}
	cases := []struct {
		reason api.SourceWindowGapReason
		fail   func(n int) (sourcesnapshot.Snapshot, error, bool)
		// unconfined marks the window's command unconfined.
		unconfined bool
	}{
		{reason: api.SourceWindowGapUnconfined, unconfined: true},
		{reason: api.SourceWindowGapBaselineIncomplete, fail: func(n int) (sourcesnapshot.Snapshot, error, bool) {
			return sourcesnapshot.Snapshot{}, context.DeadlineExceeded, n == 1
		}},
		{reason: api.SourceWindowGapCanceled, fail: func(n int) (sourcesnapshot.Snapshot, error, bool) {
			return sourcesnapshot.Snapshot{}, context.Canceled, n == 2
		}},
		{reason: api.SourceWindowGapIoError, fail: func(n int) (sourcesnapshot.Snapshot, error, bool) {
			return sourcesnapshot.Snapshot{}, os.ErrPermission, n == 2
		}},
		{reason: api.SourceWindowGapSettlementFailed, fail: func(n int) (sourcesnapshot.Snapshot, error, bool) {
			return missing, nil, n == 2
		}},
		{reason: api.SourceWindowGapTimeBudget, fail: func(n int) (sourcesnapshot.Snapshot, error, bool) {
			return sourcesnapshot.Snapshot{}, context.DeadlineExceeded, n == 2
		}},
	}
	for _, tc := range cases {
		t.Run(string(tc.reason), func(t *testing.T) {
			store, ctx, root := openLedgerOnDisk(t)
			insertChat(t, store, ctx, "s1", "")
			outside := outsideRoot(t, store, ctx)
			dir := outsideDir(t)
			if tc.fail != nil {
				installSnapshots(store, &faultySnapshots{fail: func(n int, _ string) (sourcesnapshot.Snapshot, error, bool) { return tc.fail(n) }})
			}
			window := openOutsideWindow(t, store, ctx, root, dir)
			if tc.unconfined {
				window.MarkUnconfined()
			}
			writeRootFile(t, dir, "changed.txt", "changed\n")
			closeAndSettle(t, ctx, window)

			key := outsideKey(outside, outsideRel(t, dir))
			if tc.unconfined {
				key = outsideKey(outside, "")
			}
			coverage := storedCoverage(t, store, ctx, window.ID)
			if got := coverage[key]; got.State != api.SourceWindowCoverageNotObserved || got.Reason != tc.reason || len(got.Boundaries) != 0 {
				t.Fatalf("coverage = %+v, want not observed for %s", coverage, tc.reason)
			}
			walk := sessionWalk(t, store, ctx)
			if len(walk.Files) != 0 {
				t.Fatalf("an unobserved folder produced file rows: %+v", walk.Files)
			}
			// The window recorded no change, and still says what it could not see.
			if len(walk.Commands) != 1 || walk.Commands[0].ID != window.ID || len(walk.Commands[0].Coverage) == 0 {
				t.Fatalf("walk commands = %+v, want the window with its coverage", walk.Commands)
			}
		})
	}
}

func boundedScope(budgets sandbox.SurveyBudgets, floor ...string) func(string, []string) *sourcescope.Scope {
	return func(root string, _ []string) *sourcescope.Scope {
		return sourcescope.New(root, sourcescope.Options{Plane: sourcescope.Plane{Budgets: budgets}, Floor: floor})
	}
}

func writeEntries(t *testing.T, dir, sub string, count int) {
	t.Helper()
	for i := range count {
		writeRootFile(t, dir, filepath.ToSlash(filepath.Join(sub, "f"+strconv.Itoa(i)+".txt")), "entry "+strconv.Itoa(i)+"\n")
	}
}

// settledOutsideCoverage runs one window over dir with the given scope and
// returns the folder's coverage and the files its last capture held.
func settledOutsideCoverage(t *testing.T, dir string, scope func(string, []string) *sourcescope.Scope) (FolderCoverage, int) {
	t.Helper()
	store, ctx, root := openLedgerOnDisk(t)
	outside := outsideRoot(t, store, ctx)
	var captured int
	fault := installSnapshots(store, &faultySnapshots{scope: scope})
	fault.fail = func(n int, folder string) (sourcesnapshot.Snapshot, error, bool) {
		if n != 2 {
			return sourcesnapshot.Snapshot{}, nil, false
		}
		snapshot, err := fault.outsideSnapshotPort.Ensure(ctx, sourcesnapshot.Request{Roots: []sourcesnapshot.Root{{Path: folder}}, Scope: scope(folder, nil), Unwatched: true})
		captured = snapshot.FileCount
		return snapshot, err, true
	}
	window := openOutsideWindow(t, store, ctx, root, dir)
	closeAndSettle(t, ctx, window)
	// A window that compared everything and saw no change keeps no row.
	for _, folder := range window.Coverage() {
		if folder.RootID == outside && folder.Path == outsideRel(t, dir) {
			return folder, captured
		}
	}
	t.Fatalf("window coverage %+v lacks %s", window.Coverage(), dir)
	return FolderCoverage{}, 0
}

func TestEntryBudgetsBoundOutsideObservationACFL19(t *testing.T) {
	const limit = 6
	cases := []struct {
		name     string
		budgets  sandbox.SurveyBudgets
		sub      string
		boundary api.SourceWindowBoundaryReason
		path     string
	}{
		{name: "walk_entries", budgets: sandbox.SurveyBudgets{WalkEntries: limit}, boundary: api.SourceWindowBoundaryWalkBudget, path: "."},
		{name: "directory_entries", budgets: sandbox.SurveyBudgets{DirectoryEntries: limit}, sub: "d", boundary: api.SourceWindowBoundaryDirectoryCap, path: "d"},
		{name: "subtree_entries", budgets: sandbox.SurveyBudgets{SubtreeEntries: limit, WalkEntries: 100}, sub: "d", boundary: api.SourceWindowBoundarySubtreeCap, path: "d"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			atLimit := outsideDir(t)
			// Every entry counts against the budget; this folder holds exactly the limit.
			writeEntries(t, atLimit, tc.sub, limit)
			coverage, _ := settledOutsideCoverage(t, atLimit, boundedScope(tc.budgets))
			if coverage.State != api.SourceWindowCoverageComplete {
				t.Fatalf("at the limit coverage = %+v, want complete", coverage)
			}
			over := outsideDir(t)
			writeEntries(t, over, tc.sub, limit+1)
			coverage, captured := settledOutsideCoverage(t, over, boundedScope(tc.budgets))
			if coverage.State != api.SourceWindowCoveragePartial || len(coverage.Boundaries) != 1 ||
				coverage.Boundaries[0].Reason != tc.boundary || coverage.Boundaries[0].Path != tc.path {
				t.Fatalf("over the limit coverage = %+v, want partial at %s for %s", coverage, tc.path, tc.boundary)
			}
			if captured > limit {
				t.Fatalf("capture held %d files past the %d-entry budget", captured, limit)
			}
		})
	}
}

func TestPartialBoundaryReasonsAreStoredWithTheirPathsACFL17(t *testing.T) {
	t.Run("scope", func(t *testing.T) {
		dir := outsideDir(t)
		writeRootFile(t, dir, "node_modules/pkg/index.js", "x\n")
		writeRootFile(t, dir, "kept.txt", "kept\n")
		coverage, _ := settledOutsideCoverage(t, dir, boundedScope(sandbox.SurveyBudgets{WalkEntries: 100}, "node_modules"))
		if coverage.State != api.SourceWindowCoveragePartial || len(coverage.Boundaries) != 1 ||
			coverage.Boundaries[0] != (CoverageBoundary{Path: "node_modules", Reason: api.SourceWindowBoundaryScope}) {
			t.Fatalf("coverage = %+v, want partial at node_modules for scope", coverage)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every folder")
		}
		dir := outsideDir(t)
		writeRootFile(t, dir, "locked/secret.txt", "x\n")
		testutil.FailErr(t, "lock folder", os.Chmod(filepath.Join(dir, "locked"), 0))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "locked"), 0o750) })
		coverage, _ := settledOutsideCoverage(t, dir, boundedScope(sandbox.SurveyBudgets{WalkEntries: 100}))
		if coverage.State != api.SourceWindowCoveragePartial || len(coverage.Boundaries) != 1 ||
			coverage.Boundaries[0] != (CoverageBoundary{Path: "locked", Reason: api.SourceWindowBoundaryUnreadable}) {
			t.Fatalf("coverage = %+v, want partial at locked for unreadable", coverage)
		}
	})
}

// A window over a folder that holds an attached root never walks that root.
func TestOutsideRootSkipsTheFoldersItOmitsACFL19(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	outside := outsideRoot(t, store, ctx)
	dir := outsideDir(t)
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), SessionID: "s1", Turn: 1, ToolName: "command", CommandLine: "make",
		Outside: []OutsideRootSpec{{Path: dir, Omit: []string{filepath.Join(dir, "elsewhere")}}},
	})
	testutil.FailErr(t, "open command window", err)
	writeRootFile(t, dir, "elsewhere/skipped.txt", "skipped\n")
	writeRootFile(t, dir, "seen.txt", "seen\n")
	closeAndSettle(t, ctx, window)
	effects := effectsByPath(sessionWalk(t, store, ctx))
	if _, ok := effects[outsideRel(t, filepath.Join(dir, "elsewhere/skipped.txt"))]; ok {
		t.Fatal("an omitted folder was observed")
	}
	if _, ok := effects[outsideRel(t, filepath.Join(dir, "seen.txt"))]; !ok {
		t.Fatalf("the folder's own change is missing: %+v", effects)
	}
	if got := storedCoverage(t, store, ctx, window.ID)[outsideKey(outside, outsideRel(t, dir))]; got.State != api.SourceWindowCoverageComplete {
		t.Fatalf("coverage = %+v, want complete: omitted folders are not gaps", got)
	}
}

func TestWindowWithoutOutsideRootsWalksNothingBeyondTheProjectACFL19(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	fault := installSnapshots(store, &faultySnapshots{})
	window := openOutsideWindow(t, store, ctx, root)
	closeAndSettle(t, ctx, window)
	if n := fault.captures(); n != 0 {
		t.Fatalf("a window with no outside write root captured %d outside folders", n)
	}
	for key := range storedCoverage(t, store, ctx, window.ID) {
		if key != "r1:" {
			t.Fatalf("coverage names %s beyond the attached root", key)
		}
	}
}

func TestChangesPastTheBeforeImageLimitsKeepTheirRecordACFL18(t *testing.T) {
	for _, limit := range []string{"files", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			store, ctx, root := openLedgerOnDisk(t)
			insertChat(t, store, ctx, "s1", "")
			dir := outsideDir(t)
			const files = 4
			for i := range files {
				writeRootFile(t, dir, "f"+strconv.Itoa(i)+".txt", "before "+strconv.Itoa(i)+"\n")
			}
			if limit == "files" {
				store.Commands.retention.files = 1
			} else {
				store.Commands.retention.bytes = int64(len("before 0\n"))
			}
			window := openOutsideWindow(t, store, ctx, root, dir)
			for i := range files {
				writeRootFile(t, dir, "f"+strconv.Itoa(i)+".txt", "after "+strconv.Itoa(i)+"\n")
			}
			closeAndSettle(t, ctx, window)

			rows, err := store.sqlDB.QueryContext(ctx, `SELECT v.capture_state, v.capture_reason FROM source_effects e
				JOIN source_operations o ON o.id = e.operation_id
				JOIN source_versions v ON v.id = e.before_version_id
				WHERE o.command_window_id = ?`, window.ID)
			testutil.FailErr(t, "read before versions", err)
			defer func() { _ = rows.Close() }()
			stored, metadataOnly := 0, 0
			for rows.Next() {
				var state, reason string
				testutil.FailErr(t, "scan before version", rows.Scan(&state, &reason))
				switch {
				case state == "stored":
					stored++
				case state == "metadata_only" && reason == "content_not_captured":
					metadataOnly++
				default:
					t.Fatalf("before version %s/%s", state, reason)
				}
			}
			testutil.FailErr(t, "read before versions", rows.Err())
			if stored != 1 || metadataOnly != files-1 {
				t.Fatalf("before versions: %d stored, %d metadata only; want 1 and %d", stored, metadataOnly, files-1)
			}
		})
	}
}

// storeWrites counts rows that source tables gain, lose or rewrite from now on.
func storeWrites(t *testing.T, database db.Handle) func() int {
	t.Helper()
	ctx := t.Context()
	rows, err := database.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'source_%'`)
	testutil.FailErr(t, "list source tables", err)
	var tables []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "read table name", rows.Scan(&name))
		tables = append(tables, name)
	}
	testutil.FailErr(t, "read table names", errors.Join(rows.Err(), rows.Close()))
	_, err = database.ExecContext(ctx, `CREATE TABLE counted_writes (n INTEGER NOT NULL)`)
	testutil.FailErr(t, "create counter", err)
	_, err = database.ExecContext(ctx, `INSERT INTO counted_writes VALUES (0)`)
	testutil.FailErr(t, "start counter", err)
	for _, table := range tables {
		for _, kind := range []string{"INSERT", "UPDATE", "DELETE"} {
			_, err := database.ExecContext(ctx, fmt.Sprintf(
				`CREATE TRIGGER counted_%s_%s AFTER %s ON %s BEGIN UPDATE counted_writes SET n = n + 1; END`, table, kind, kind, table))
			testutil.FailErr(t, "count writes to "+table, err)
		}
	}
	return func() int {
		var n int
		testutil.FailErr(t, "read counter", database.QueryRowContext(ctx, `SELECT n FROM counted_writes`).Scan(&n))
		return n
	}
}

// What a command stores does not grow with the files it left alone, in the project
// or in a folder outside it.
func TestACommandThatChangesNothingStoresNothingPerFile(t *testing.T) {
	stored := func(files int) int {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		dir := outsideDir(t)
		for i := range files {
			writeRootFile(t, root, fmt.Sprintf("in/%d.txt", i), fmt.Sprintf("in %d\n", i))
			writeRootFile(t, dir, fmt.Sprintf("out/%d.txt", i), fmt.Sprintf("out %d\n", i))
		}
		closeAndSettle(t, ctx, openOutsideWindow(t, store, ctx, root, dir))
		written := storeWrites(t, store.sqlDB)
		window := openOutsideWindow(t, store, ctx, root, dir)
		if got := len(windowPins(t, store, ctx, window)); got != 2*files {
			t.Fatalf("before-images kept = %d, want %d", got, 2*files)
		}
		closeAndSettle(t, ctx, window)
		return written()
	}
	if few, many := stored(2), stored(40); few != many {
		t.Fatalf("rows written beside 2 files = %d, beside 40 = %d", few, many)
	}
}

// What a command changed beyond the project before the app stopped is recorded at
// the next start without naming a command, before the next command there begins.
func TestAStopDuringACommandLeavesItsOutsideChangesToNobody(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, t.Context(), ledger.root
	insertChat(t, store, ctx, "s1", "")
	dir, parent := outsideDir(t), outsideDir(t)
	absent, exact := filepath.Join(parent, "made"), filepath.Join(parent, "exact.conf")
	writeRootFile(t, dir, "first.txt", "one\n")
	writeRootFile(t, dir, "second.txt", "one\n")
	writeRootFile(t, parent, "exact.conf", "a = 1\n")
	stopped, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), SessionID: "s1", Turn: 3, ToolName: "command",
		Outside: []OutsideRootSpec{{Path: dir}, {Path: absent}, {Path: exact, ExactFile: true, Explicit: true}},
	})
	testutil.FailErr(t, "open command window", err)
	writeRootFile(t, dir, "first.txt", "by the stopped command\n")
	writeRootFile(t, absent, "new.txt", "made\n")
	writeRootFile(t, parent, "exact.conf", "a = 2\n")

	restarted := New(ledger.sqlDB, ledger.contentDir, Timing{})
	_, err = restarted.Snapshots.Sweep(ctx, time.Now().Add(time.Hour))
	testutil.FailErr(t, "sweep file lists", err)
	testutil.FailErr(t, "sweep contents", restarted.Retention.SweepBlobs(ctx))
	next := openOutsideWindow(t, restarted, ctx, root, dir)
	writeRootFile(t, dir, "second.txt", "by the next command\n")
	testutil.FailErr(t, "record the rest", restarted.Commands.RecordInterruptedFolders(ctx))
	closeAndSettle(t, ctx, next)

	effects := newestEffects(t, restarted, ctx)
	for _, path := range []string{filepath.Join(dir, "first.txt"), filepath.Join(absent, "new.txt"), exact} {
		wantOutsideEffect(t, effects, outsideRel(t, path))
	}
	if effect := effects[outsideRel(t, filepath.Join(dir, "second.txt"))]; effect.CommandWindowID != next.ID {
		t.Fatalf("second.txt effect = %+v, want the next command's", effect)
	}
	comparison, err := restarted.Comparisons.CompareEffect(ctx, "p1", effects[outsideRel(t, filepath.Join(dir, "first.txt"))].ID)
	testutil.FailErr(t, "compare", err)
	if comparison.Before.Content != "one\n" || comparison.After.Content != "by the stopped command\n" {
		t.Fatalf("first.txt = %+v", comparison)
	}
	if left := heldStarts(t, restarted, ctx, stopped.ID); left != 0 {
		t.Fatalf("starts left after every folder was compared = %d", left)
	}
}

// A folder that cannot be read after the stop says so and is compared at a later
// start instead of passing for unchanged.
func TestAnUnreadableFolderKeepsItsInterruptedStart(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, t.Context(), ledger.root
	insertChat(t, store, ctx, "s1", "")
	dir := outsideDir(t)
	writeRootFile(t, dir, "edit.txt", "one\n")
	stopped := openOutsideWindow(t, store, ctx, root, dir)
	writeRootFile(t, dir, "edit.txt", "two\n")
	restart := func() *Store { return New(ledger.sqlDB, ledger.contentDir, Timing{}) }

	away := dir + ".away"
	testutil.FailErr(t, "take the folder away", os.Rename(dir, away))
	first := restart()
	testutil.FailErr(t, "compare without the folder", first.Commands.RecordInterruptedFolders(ctx))
	coverage := storedCoverage(t, first, ctx, stopped.ID)[outsideKey(outsideRoot(t, first, ctx), outsideRel(t, dir))]
	if coverage.State != api.SourceWindowCoverageNotObserved || heldStarts(t, first, ctx, stopped.ID) != 1 {
		t.Fatalf("an unreadable folder = %+v with %d starts", coverage, heldStarts(t, first, ctx, stopped.ID))
	}

	testutil.FailErr(t, "bring the folder back", os.Rename(away, dir))
	second := restart()
	testutil.FailErr(t, "compare the folder", second.Commands.RecordInterruptedFolders(ctx))
	wantOutsideEffect(t, newestEffects(t, second, ctx), outsideRel(t, filepath.Join(dir, "edit.txt")))
	if left := heldStarts(t, second, ctx, stopped.ID); left != 0 {
		t.Fatalf("starts left = %d", left)
	}
}

// Content that was never kept is gone for good. The next start records the change
// without it and lets go of the file list, rather than trying again for ever.
func TestAnInterruptedStartWithoutItsContentIsSettledOnce(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, t.Context(), ledger.root
	insertChat(t, store, ctx, "s1", "")
	dir := outsideDir(t)
	writeRootFile(t, dir, "edit.txt", "one\n")
	writeRootFile(t, dir, "gone.txt", "one\n")
	store.Commands.retention.files = 0
	stopped := openOutsideWindow(t, store, ctx, root, dir)
	writeRootFile(t, dir, "edit.txt", "two\n")
	testutil.FailErr(t, "remove a file", os.Remove(filepath.Join(dir, "gone.txt")))

	restarted := New(ledger.sqlDB, ledger.contentDir, Timing{})
	testutil.FailErr(t, "record the change", restarted.Commands.RecordInterruptedFolders(ctx))
	if left := heldStarts(t, restarted, ctx, stopped.ID); left != 0 {
		t.Fatalf("starts left = %d", left)
	}
	effects := newestEffects(t, restarted, ctx)
	for _, name := range []string{"edit.txt", "gone.txt"} {
		rel := outsideRel(t, filepath.Join(dir, name))
		wantOutsideEffect(t, effects, rel)
		comparison, err := restarted.Comparisons.CompareEffect(ctx, "p1", effects[rel].ID)
		testutil.FailErr(t, "compare "+name, err)
		if before := comparison.Before; before.Content != "" || before.Availability == api.SourceContentAvailabilityAvailable {
			t.Errorf("%s before the command = %+v, want content that is not available", name, before)
		}
	}
}

// A command waits for what an interrupted one left in its own folder, not for the
// comparison of another folder.
func TestACommandDoesNotWaitForAnotherInterruptedFolder(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, t.Context(), ledger.root
	insertChat(t, store, ctx, "s1", "")
	slow, other := outsideDir(t), outsideDir(t)
	stopped := openOutsideWindow(t, store, ctx, root, slow)

	restarted := New(ledger.sqlDB, ledger.contentDir, Timing{})
	reached, release := make(chan struct{}, 1), make(chan struct{})
	installSnapshots(restarted, &faultySnapshots{fail: func(_ int, folder string) (sourcesnapshot.Snapshot, error, bool) {
		if folder == slow {
			reached <- struct{}{}
			<-release
		}
		return sourcesnapshot.Snapshot{}, nil, false
	}})
	compared := make(chan error, 1)
	go func() { compared <- restarted.Commands.RecordInterruptedFolders(ctx) }()
	testutil.Receive(t, "the slow folder is being compared", reached)
	closeAndSettle(t, ctx, openOutsideWindow(t, restarted, ctx, root, other))
	close(release)
	testutil.FailErr(t, "compare the slow folder", testutil.Receive(t, "the slow folder is compared", compared))
	if left := heldStarts(t, restarted, ctx, stopped.ID); left != 0 {
		t.Fatalf("starts left = %d", left)
	}
}
