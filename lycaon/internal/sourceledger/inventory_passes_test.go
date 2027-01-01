package sourceledger

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldPasses makes each pass report its roots and wait to be let go.
func heldPasses(st *Store) (began chan []RootSpec, release chan struct{}) {
	began, release = make(chan []RootSpec, 8), make(chan struct{})
	st.Inventory.inventoryReconcile = func(ctx context.Context, _ string, roots []RootSpec) (int, error) {
		began <- roots
		select {
		case <-release:
			return len(roots), nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return began, release
}

// Everybody who asks during a pass is answered by the one pass after it, over
// the newest roots, and a caller who leaves ends nothing for the others.
func TestCallersDuringAPassShareTheNext(t *testing.T) {
	st, ctx := openLedger(t)
	began, release := heldPasses(st)
	request := func(generation int, roots ...RootSpec) InventoryRequest {
		return InventoryRequest{ProjectID: "p1", RootsGeneration: generation, Roots: roots, Force: true}
	}
	one, two := RootSpec{ID: "r1", Path: "/one"}, RootSpec{ID: "r2", Path: "/two"}
	first := make(chan error, 1)
	go func() { first <- st.Inventory.EnsureInventory(ctx, request(1, one)) }()
	testutil.Receive(t, "first pass", began)

	var shared *inventoryPass
	for range 4 {
		pass, err := st.Inventory.joinPass(ctx, request(1, one))
		testutil.FailErr(t, "ask during the pass", err)
		if shared != nil && pass != shared {
			t.Fatal("two callers during one pass wait for different passes")
		}
		shared = pass
	}
	gone, leave := context.WithCancel(ctx)
	leave()
	if _, err := shared.call.Wait(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller who left got %v", err)
	}
	release <- struct{}{}
	testutil.FailErr(t, "first pass", testutil.Receive(t, "first caller", first))
	testutil.Receive(t, "shared pass", began)

	// Newer roots end the pass over the old ones and answer its callers too.
	newest := make(chan error, 1)
	go func() { newest <- st.Inventory.EnsureInventory(ctx, request(2, one, two)) }()
	if roots := testutil.Receive(t, "pass over the newest roots", began); len(roots) != 2 {
		t.Fatalf("the last pass read %v", roots)
	}
	for range 3 {
		if _, err := shared.call.Wait(ctx); !errors.Is(err, errPassSuperseded) {
			t.Fatalf("a caller over replaced roots got %v", err)
		}
	}
	older, err := st.Inventory.joinPass(ctx, request(1, one))
	testutil.FailErr(t, "ask over replaced roots", err)
	release <- struct{}{}
	testutil.FailErr(t, "newest roots", testutil.Receive(t, "newest caller", newest))
	_, err = older.call.Wait(ctx)
	testutil.FailErr(t, "older caller", err)
	if len(began) != 0 || len(st.Inventory.passes) != 0 {
		t.Fatalf("%d passes too many, %d kept", len(began), len(st.Inventory.passes))
	}
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 2)
	testutil.FailErr(t, "inventory state", err)
	if !state.Complete || state.FileCount != 2 {
		t.Fatalf("inventory state = %+v", state)
	}
}

// Only the project's own checkout at another position, or one that cannot be
// read, makes a branch notice mean that files moved.
func TestHeadMovedSincePassComparesTheCheckoutsOwnPosition(t *testing.T) {
	st, ctx, root := openLedgerOnDisk(t)
	position := gitstate.State{Repo: gitstate.RepoPresent, HeadCommit: "aaa", HeadRef: "main"}
	reader := &fakeGitReader{states: map[string]gitstate.State{root: position}}
	st.Git.SetGitReader(reader)
	roots := onDiskRoots(root)
	moved := func() bool { return st.Inventory.HeadMovedSincePass(ctx, "p1", roots) }
	if !moved() {
		t.Fatal("a checkout no pass has read counts as unmoved")
	}
	testutil.FailErr(t, "inventory", st.Inventory.EnsureInventory(ctx, InventoryRequest{ProjectID: "p1", RootsGeneration: 1, Roots: roots}))
	if moved() {
		t.Fatal("an unmoved checkout counts as moved")
	}
	for name, state := range map[string]gitstate.State{
		"commit": {Repo: gitstate.RepoPresent, HeadCommit: "bbb", HeadRef: "main"},
		"branch": {Repo: gitstate.RepoPresent, HeadCommit: "aaa", HeadRef: "work"},
	} {
		reader.states[root] = state
		if !moved() {
			t.Errorf("another %s counts as unmoved", name)
		}
	}
	delete(reader.states, root)
	if !moved() {
		t.Error("an unreadable position counts as unmoved")
	}
}

// A file that is written without pause keeps every pass inexact. News about
// other branches must not answer that with one pass after another.
func TestHeadMovedSincePassAfterAFileThatNeverRests(t *testing.T) {
	st, ctx, root := openLedgerOnDisk(t)
	position := gitstate.State{Repo: gitstate.RepoPresent, HeadCommit: "aaa", HeadRef: "main"}
	st.Git.SetGitReader(&fakeGitReader{states: map[string]gitstate.State{root: position}})
	content := "line\n"
	writeRootFile(t, root, "growing.log", content)
	defer st.Inventory.snapshots.ObserveSurveys(func(sourcesnapshot.SurveyEvent) {
		content += "line\n"
		writeRootFile(t, root, "growing.log", content)
	})()
	roots := onDiskRoots(root)
	testutil.FailErr(t, "inventory", st.Inventory.EnsureInventory(ctx, InventoryRequest{ProjectID: "p1", RootsGeneration: 1, Roots: roots}))
	state, err := st.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 1)
	testutil.FailErr(t, "inventory state", err)
	snapshot, err := st.Inventory.snapshots.Get(ctx, state.SnapshotID)
	testutil.FailErr(t, "read the capture", err)
	if snapshot.Quality == sourcesnapshot.CaptureExact {
		t.Fatal("the capture is exact although the file never rested")
	}
	if st.Inventory.HeadMovedSincePass(ctx, "p1", roots) {
		t.Error("an unmoved checkout counts as moved")
	}
}
