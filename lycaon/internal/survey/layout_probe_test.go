package survey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestLayoutSnapshotScalesByFoldingCompleteRollups(t *testing.T) {
	const (
		groupCount    = 200
		filesPerGroup = 500
		groupCap      = 32
	)
	entries := make([]sourcecatalog.Entry, 0, groupCount*(filesPerGroup+1))
	for group := range groupCount {
		dir := fmt.Sprintf("component-%03d", group)
		entries = append(entries, sourcecatalog.Entry{RootID: "r1", Path: dir, Name: dir, IsDir: true})
		for file := range filesPerGroup {
			name := fmt.Sprintf("file-%03d.go", file)
			entries = append(entries, sourcecatalog.Entry{
				RootID: "r1", Path: dir + "/" + name, Parent: dir, Name: name, Size: 100,
			})
		}
	}
	snapshot := sourcecatalog.NewSnapshot([]sourcecatalog.Root{{ID: "r1", Path: "/repo"}}, entries)
	records, examined, coverage, err := layoutRecordsFromSnapshot(t.Context(), "layout", snapshot, "r1", ".", ".", nil, groupCap, nil)
	testutil.FailErr(t, "layout snapshot", err)
	if examined != len(entries) || coverage.EntriesExamined != len(entries) {
		t.Fatalf("examined = %d coverage=%d want %d", examined, coverage.EntriesExamined, len(entries))
	}
	if coverage.Groups != groupCount || coverage.GroupsFolded != groupCount-(groupCap-1) {
		t.Fatalf("coverage = %+v", coverage)
	}
	if len(records) != groupCap {
		t.Fatalf("records = %d want %d", len(records), groupCap)
	}
	if coverage.Resolution != "subtree_rollups" || coverage.InventoryEntries != len(entries) {
		t.Fatalf("coverage = %+v", coverage)
	}
	if got := records[0]; got.Kind != "rollup" || !strings.Contains(got.Body[0], "overview groups=200 folded_groups=") {
		t.Fatalf("first record = %+v, want complete overview before drill records", got)
	}
}

func TestShallowLayoutIsCompleteAtImmediateChildResolution(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"browser", "dom", "js"} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(filepath.Join(root, dir, "deep"), 0o755))
	}
	testutil.FailErr(t, "write readme", os.WriteFile(filepath.Join(root, "README.md"), []byte("hello"), 0o644))
	records, total, coverage, err := shallowLayoutRecords("layout", root, ".", ".", string(sourcecatalog.StateWarming), nil, 96)
	testutil.FailErr(t, "shallow layout", err)
	if total != 4 || len(records) != 4 {
		t.Fatalf("total=%d records=%d, want four immediate children", total, len(records))
	}
	if coverage.Resolution != "immediate_children" || coverage.InventoryState != "warming" || coverage.GroupsFolded != 0 {
		t.Fatalf("coverage = %+v", coverage)
	}
}

func TestLayoutProbeFileAltitudeDoesNotBuildInventory(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "main.go")
	testutil.FailErr(t, "write file", os.WriteFile(file, []byte("package main\n"), 0o644))
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true, RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true}}})
	scope := Scope{Boundary: boundary, ToolCtx: tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
	}}
	records, total, coverage, err := runLayoutProbe(context.Background(), Probe{Label: "layout"}, "main.go", scope, 96)
	testutil.FailErr(t, "file layout", err)
	if total != 1 || len(records) != 1 || records[0].Path != "main.go" {
		t.Fatalf("records=%+v total=%d", records, total)
	}
	if coverage.Altitude != "file" || coverage.Resolution != "file" || coverage.InventoryState != "not_needed" {
		t.Fatalf("coverage = %+v", coverage)
	}
}

func TestLayoutProbeOfAnUnfinishedInventoryListsOnlyReadableChildren(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir pkg/sub", os.MkdirAll(filepath.Join(root, "pkg", "sub"), 0o755))
	testutil.FailErr(t, "write pkg/keep.go", os.WriteFile(filepath.Join(root, "pkg", "keep.go"), []byte("package pkg\n"), 0o644))
	testutil.FailErr(t, "write pkg/hidden.txt", os.WriteFile(filepath.Join(root, "pkg", "hidden.txt"), []byte("secret\n"), 0o644))
	readable := func(rel string, _ bool) bool { return !strings.HasSuffix(rel, "hidden.txt") }

	records, total, coverage, err := shallowLayoutRecords("layout", filepath.Join(root, "pkg"), "pkg", "pkg", string(sourcecatalog.StateWarming), readable, 96)
	testutil.FailErr(t, "shallow layout", err)
	if coverage.Altitude != "directory" || coverage.Resolution != "immediate_children" || coverage.InventoryState != string(sourcecatalog.StateWarming) {
		t.Fatalf("coverage = %+v, want directory/immediate_children/warming", coverage)
	}
	if total != 2 || len(records) != 2 || records[0].Path != "pkg/sub" || records[1].Path != "pkg/keep.go" {
		t.Fatalf("total=%d records=%+v, want pkg/sub and pkg/keep.go", total, records)
	}
}

func TestLayoutInventoryStateSeparatesUnfinishedFromFailed(t *testing.T) {
	unresolved := fmt.Errorf("catalog root r1: %w: %w", sourcecatalog.ErrRefreshUnresolved, context.Canceled)
	failed := errors.New("walk permission denied")
	for _, tc := range []struct {
		name     string
		snapshot sourcecatalog.Snapshot
		settled  bool
		err      error
		want     string
		wantErr  error
	}{
		{name: "current", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateReady}, settled: true, want: "ready"},
		{name: "overtaken, nothing to build", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Moving: true}, want: "stale"},
		{name: "older snapshot, refresh ended without a list", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateReady}, want: "stale"},
		{name: "older snapshot, refresh still running", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Refreshing: true}, want: "warming"},
		{name: "first build stopped", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateWarming}, err: unresolved, want: "warming"},
		{name: "first build still running", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateWarming, Refreshing: true}, err: context.DeadlineExceeded, want: "warming"},
		{name: "first build failed", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateFailed}, err: failed, wantErr: failed},
		{name: "failed, next build still running", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateFailed, Refreshing: true}, err: context.DeadlineExceeded, want: "failed"},
		{name: "failed, wait ended before the next build", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateFailed}, err: context.DeadlineExceeded, want: "failed"},
		{name: "failed, next build stopped", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateFailed}, err: unresolved, want: "failed"},
		{name: "first build not begun, wait ended", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateWarming}, err: context.DeadlineExceeded, want: "warming"},
		{name: "older snapshot, wait ended", snapshot: sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Refreshing: true, Moving: true}, want: "warming"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := layoutInventoryState(tc.snapshot, tc.settled, tc.err)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("state = (%q, %v), want (%q, %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// The reason a list failed reaches the reader beside the state, and only then.
func TestAFailedInventorySaysWhy(t *testing.T) {
	for _, reason := range []string{"", "walk permission denied"} {
		coverage := ProbeCoverage{Altitude: "root", Resolution: "immediate_children", InventoryState: "failed", InventoryError: reason}
		digest := buildDigest(Bundle{ID: "layout"}, ".", nil, evidence.Ledger{}, coverage)
		response := buildRepoResponse(&RunResult{Coverage: coverage, Digest: digest})
		if response.InventoryError != reason || strings.Contains(digest, "inventory_error=") != (reason != "") || !strings.Contains(response.Digest, reason) {
			t.Errorf("reason %q: response %+v", reason, response)
		}
	}
}

// While a change is on its way the layout shows what the folder holds now. The
// first request after its delivery has the whole layout again.
func TestLayoutIsWholeOnTheFirstRequestAfterADelivery(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, "pkg", "sub"), 0o755))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "pkg", "sub", "old.go"), []byte("package sub\n"), 0o644))
	repochangetest.Acquire(t)
	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	repochange.EnsureRoot(t.Context(), root)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	testutil.WaitFor(t, "root watch is complete", func() bool { return repochange.Coverage(root).Complete })
	deliver := repochange.UseDebounce(t.Context(), time.Hour)
	t.Cleanup(deliver)

	// The catalog of the process is the one that hears deliveries.
	project := "layout-" + filepath.Base(root)
	roots := []sourcecatalog.Root{{ID: "r1", Path: root}}
	_, settled, err := sourcecatalog.Process().ObserveWithin(t.Context(), project, roots, time.Minute)
	testutil.FailErr(t, "build the list", err)
	if !settled {
		t.Fatal("the list of a quiet project is not settled")
	}
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true, RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true}}})
	scope := Scope{Boundary: boundary, ToolCtx: tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID, ProjectID: project},
	}}
	layout := func(target string) ([]evidence.Record, int, ProbeCoverage) {
		t.Helper()
		recs, total, coverage, err := runLayoutProbe(t.Context(), Probe{Label: "layout"}, target, scope, 96)
		testutil.FailErr(t, "layout", err)
		return recs, total, coverage
	}

	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "pkg", "late.go"), []byte("package pkg\n"), 0o644))
	repochange.NotifyWorktreeDebounced(t.Context(), root, []string{"pkg/late.go"}, repochange.SourceWatcher)
	staleRecs, staleTotal, staleCov := layout(".")
	if staleCov.InventoryState != "stale" || staleCov.Resolution != "immediate_children" {
		t.Fatalf("layout during the delivery = %+v, want the immediate children beside a stale inventory", staleCov)
	}
	if staleTotal != 1 || len(staleRecs) != 1 || staleRecs[0].Path != "pkg" || staleRecs[0].Kind != "dir" {
		t.Fatalf("stale layout records = (total=%d, recs=%+v), want only immediate child pkg", staleTotal, staleRecs)
	}
	deliver()
	readyRecs, readyTotal, readyCov := layout(".")
	if readyCov.InventoryState != "ready" || readyCov.Resolution != "subtree_rollups" || readyCov.InventoryEntries != 4 {
		t.Fatalf("first layout after the delivery = %+v, want all four entries of a ready inventory", readyCov)
	}
	if readyTotal != readyCov.EntriesExamined || readyTotal != 4 || len(readyRecs) != 1 || readyRecs[0].Path != "pkg" || len(readyRecs[0].Body) == 0 ||
		!strings.Contains(readyRecs[0].Body[0], "files=2") ||
		!strings.Contains(readyRecs[0].Body[0], "pkg/late.go") ||
		!strings.Contains(readyRecs[0].Body[0], "pkg/sub/old.go") {
		t.Fatalf("ready root layout records = (total=%d, recs=%+v), want four entries in one pkg rollup including pkg/late.go and pkg/sub/old.go", readyTotal, readyRecs)
	}
	pkgRecs, _, _ := layout("pkg")
	seenPkgPaths := map[string]bool{}
	for _, rec := range pkgRecs {
		seenPkgPaths[rec.Path] = true
	}
	if !seenPkgPaths["pkg/late.go"] || !seenPkgPaths["pkg/sub"] {
		t.Fatalf("ready pkg layout paths = %v, want pkg/late.go and pkg/sub", seenPkgPaths)
	}
}
