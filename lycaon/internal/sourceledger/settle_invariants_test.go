package sourceledger

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestCommandWindowStartInventoryContainsEveryEarlierWrite verifies I2 (and I1)
// for command window start anchoring: over generated bursts of creates, writes,
// renames, deletes, and nested directories issued with no pause before
// OpenCommandWindow on a watched root with a provable barrier, the start
// inventory named by the window equals the tree on disk and takes zero timed waits.
func TestCommandWindowStartInventoryContainsEveryEarlierWrite(t *testing.T) {
	ctx := t.Context()
	ledger := openDiskLedger(t)
	store := ledger.store
	root := ledger.root
	t.Cleanup(func() { _ = store.Snapshots.Close() })

	// Enable real start settlement (openDiskLedger zeroes it for synthetic tests).
	store.Commands.startQuietWait = sourcesnapshot.QuietWait

	writeRootFile(t, root, "seed.go", "package seed\n")
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)

	rng := rand.New(rand.NewPCG(301, 302))
	live := []string{"seed.go"}
	seq := 0

	for round := range 10 {
		burstSize := 1 + rng.IntN(5)
		for range burstSize {
			seq++
			op := rng.IntN(5)
			switch {
			case op == 0 || len(live) == 0:
				rel := fmt.Sprintf("cmd_%03d.go", seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package cmd // %d\n", seq))
				live = append(live, rel)
			case op == 1:
				rel := fmt.Sprintf("dir_%d/sub_%d/cmd_%03d.go", rng.IntN(3), rng.IntN(2), seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package sub // %d\n", seq))
				live = append(live, rel)
			case op == 2:
				idx := rng.IntN(len(live))
				writeRootFile(t, root, live[idx], fmt.Sprintf("package cmd // edit %d\n", seq))
			case op == 3:
				idx := rng.IntN(len(live))
				oldRel := live[idx]
				newRel := fmt.Sprintf("mv_%d/c_%03d.go", rng.IntN(3), seq)
				newAbs := filepath.Join(root, filepath.FromSlash(newRel))
				testutil.FailErr(t, "mkdir rename target", os.MkdirAll(filepath.Dir(newAbs), 0o755))
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, filepath.FromSlash(oldRel)), newAbs))
				live[idx] = newRel
			default:
				idx := rng.IntN(len(live))
				testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, filepath.FromSlash(live[idx]))))
				live = append(live[:idx], live[idx+1:]...)
			}
		}

		window := openTestWindow(t, store, ctx, root, fmt.Sprintf("echo round-%d", round))
		startSnapID := window.window.currentStart()

		want := make(map[string]string)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			want[filepath.ToSlash(rel)] = sourceblob.ContentSHA(data)
			return nil
		})
		testutil.FailErr(t, "walk disk", err)

		got := make(map[string]string)
		testutil.FailErr(t, "read start snapshot", store.Snapshots.ForEachEntry(ctx, startSnapID, func(entry sourcesnapshot.Entry) error {
			got[entry.Path] = entry.SHA256
			return nil
		}))

		testutil.FailErr(t, "close window", window.Close(ctx))
		<-window.Settled()

		if len(got) != len(want) {
			t.Fatalf("round %d start inventory count = %d, want %d\ngot=%v\nwant=%v", round, len(got), len(want), got, want)
		}
		for path, wantHash := range want {
			if got[path] != wantHash {
				t.Fatalf("round %d path %q hash = %q, want %q", round, path, got[path], wantHash)
			}
		}
	}
}

type recordedInventoryRequest struct {
	commandsInventoryPort
	last chan InventoryRequest
}

func (r recordedInventoryRequest) EnsureInventory(ctx context.Context, req InventoryRequest) error {
	select {
	case r.last <- req:
	default:
	}
	return r.commandsInventoryPort.EnsureInventory(ctx, req)
}

func readSnapshotHashes(t *testing.T, ctx context.Context, store *Store, snapshotID string) map[string]string {
	t.Helper()
	got := make(map[string]string)
	testutil.FailErr(t, "read start snapshot", store.Snapshots.ForEachEntry(ctx, snapshotID, func(entry sourcesnapshot.Entry) error {
		got[entry.Path] = entry.SHA256
		return nil
	}))
	return got
}

func setupCommandWindowStartLedger(t *testing.T, ctx context.Context, watch func(testing.TB, string), quietWait time.Duration) (*Store, string) {
	t.Helper()
	ledger := openDiskLedger(t)
	store, root := ledger.store, ledger.root
	t.Cleanup(func() { _ = store.Snapshots.Close() })
	store.Commands.startQuietWait = quietWait
	writeRootFile(t, root, "seed.go", "package seed\n")
	if watch != nil {
		watch(t, root)
	}
	forceTestPass(t, store, ctx, root)
	return store, root
}

func assertStartSnapshotFileHash(t *testing.T, ctx context.Context, store *Store, snapshotID, relPath, content string) {
	t.Helper()
	got := readSnapshotHashes(t, ctx, store, snapshotID)
	wantHash := sourceblob.ContentSHA([]byte(content))
	if got[relPath] != wantHash {
		t.Fatalf("%s hash = %q, want %q", relPath, got[relPath], wantHash)
	}
}

// TestCommandWindowStartForcesAuthoritativeReadUnlessDeliveryProven verifies
// that anchorStart uses incremental capture without timed grace when delivery
// is proven (SettleQuiet), and forces an authoritative VerifyContent read
// whenever delivery cannot be proven (SettleUnsettled under blocked observer
// delivery while watcher coverage is complete, SettleUnproven, and SettleUnwatched).
func TestCommandWindowStartForcesAuthoritativeReadUnlessDeliveryProven(t *testing.T) {
	t.Run("proven watched root uses incremental capture without timed wait", func(t *testing.T) {
		ctx := t.Context()
		store, root := setupCommandWindowStartLedger(t, ctx, repochangetest.Watch, sourcesnapshot.QuietWait)

		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "proven.go", "package proven\n")
		window := openTestWindow(t, store, ctx, root, "echo proven")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if repochange.PlatformBarrierOrdered {
			if req.Force {
				t.Fatal("proven watched start set Force = true, want false")
			}
			if req.Verify.Normalized() != sourcesnapshot.VerifyStat {
				t.Fatalf("proven watched start Verify = %q, want VerifyStat", req.Verify)
			}
		} else {
			if !req.Force {
				t.Fatal("unproven platform watched start set Force = false, want true")
			}
			if req.Verify != sourcesnapshot.VerifyContent {
				t.Fatalf("unproven platform watched start Verify = %q, want VerifyContent", req.Verify)
			}
		}
		assertStartSnapshotFileHash(t, ctx, store, window.window.currentStart(), "proven.go", "package proven\n")
		closeAndSettle(t, ctx, window)
	})

	t.Run("watched root with blocked delivery forces authoritative read despite trusted coverage", func(t *testing.T) {
		ctx := t.Context()
		store, root := setupCommandWindowStartLedger(t, ctx, repochangetest.Watch, 120*time.Millisecond)
		prevState, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(onDiskRoots(root)), 0)
		testutil.FailErr(t, "seed inventory state", err)
		if prevState.SnapshotID == "" {
			t.Fatal("expected non-empty seed snapshot ID")
		}

		if !repochange.Coverage(root).Complete {
			t.Fatal("expected watcher coverage to be complete for watched root")
		}
		if got := sourcesnapshot.ChangeTokenTrusted([]sourcesnapshot.Root{{Path: root}}); got != repochange.PlatformBarrierOrdered {
			t.Fatalf("ChangeTokenTrusted = %v, want %v (PlatformBarrierOrdered)", got, repochange.PlatformBarrierOrdered)
		}

		entered, release := repochangetest.HoldDeliverySynced(t, root)
		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "blocked_before_open.go", "package blocked\n")
		repochange.NotifyWorktreeDebounced(ctx, root, []string{"blocked_before_open.go"}, repochange.SourceWatcher)
		repochangetest.AwaitDeliveryHeld(t, entered, release)
		window := openTestWindow(t, store, ctx, root, "echo blocked")
		if !repochange.Coverage(root).Complete {
			t.Fatal("expected watcher coverage to remain complete while delivery is blocked")
		}
		startSnapID := window.window.currentStart()
		release()

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if !req.Force {
			t.Fatal("unsettled watched start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unsettled watched start Verify = %q, want VerifyContent", req.Verify)
		}
		if startSnapID == prevState.SnapshotID {
			t.Fatalf("unsettled watched start reused stale snapshot %q", startSnapID)
		}
		assertStartSnapshotFileHash(t, ctx, store, startSnapID, "blocked_before_open.go", "package blocked\n")
		closeAndSettle(t, ctx, window)
	})

	t.Run("unproven barrier forces authoritative read without timed wait", func(t *testing.T) {
		ctx := t.Context()
		repochangetest.DisableSentinel(t)
		store, root := setupCommandWindowStartLedger(t, ctx, repochangetest.Watch, sourcesnapshot.QuietWait)

		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "unproven_before_open.go", "package unproven\n")
		window := openTestWindow(t, store, ctx, root, "echo unproven")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if !req.Force {
			t.Fatal("unproven start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unproven start Verify = %q, want VerifyContent", req.Verify)
		}
		assertStartSnapshotFileHash(t, ctx, store, window.window.currentStart(), "unproven_before_open.go", "package unproven\n")
		closeAndSettle(t, ctx, window)
	})

	t.Run("unwatched root forces authoritative read", func(t *testing.T) {
		ctx := t.Context()
		store, root := setupCommandWindowStartLedger(t, ctx, nil, sourcesnapshot.QuietWait)

		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "unwatched_before_open.go", "package unwatched\n")
		window := openTestWindow(t, store, ctx, root, "echo unwatched")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if !req.Force {
			t.Fatal("unwatched start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unwatched start Verify = %q, want VerifyContent", req.Verify)
		}
		assertStartSnapshotFileHash(t, ctx, store, window.window.currentStart(), "unwatched_before_open.go", "package unwatched\n")
		closeAndSettle(t, ctx, window)
	})
}

// TestEnsureInventoryVerifyContentCoalescingAndSuspension verifies:
//  1. A command-start VerifyContent request joining an active VerifyStat pass
//     waits for the covering VerifyContent rerun.
//  2. A subsequent eager VerifyStat refresh for the same generation cannot
//     downgrade the queued VerifyContent rerun.
//  3. SuspendInventory cancels an in-flight pass and a roots-generation change
//     after resume runs a fresh pass rather than serving the stale baseline.
func TestEnsureInventoryVerifyContentCoalescingAndSuspension(t *testing.T) {
	t.Run("VerifyContent waiter joins active VerifyStat pass and survives eager VerifyStat refresh", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })

		writeRootFile(t, root, "seed.go", "package seed\n")
		watchDelayed(t, root)
		roots := onDiskRoots(root)
		testutil.FailErr(t, "seed inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Wait: true,
		}))

		pass1Entered := make(chan struct{})
		releasePass1 := make(chan struct{})
		var passCount atomic.Int64
		var once sync.Once
		store.Inventory.commands = beforePassCompletes{
			inventoryCommandsPort: store.Inventory.commands,
			before: func() {
				passCount.Add(1)
				once.Do(func() {
					close(pass1Entered)
					<-releasePass1
				})
			},
		}

		// Start an active cheap (VerifyStat) pass.
		pass1Done := make(chan error, 1)
		go func() {
			pass1Done <- store.Inventory.EnsureInventory(ctx, InventoryRequest{
				ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyStat, Wait: true,
			})
		}()
		testutil.AwaitClosed(t, "VerifyStat pass enters", pass1Entered)

		// Only the covering pass can see this write.
		writeRootFile(t, root, "written_during_stat_pass.go", "package during\n")

		// Command-start authoritative request joins the active VerifyStat job.
		authDone := make(chan error, 1)
		go func() {
			authDone <- store.Inventory.EnsureInventory(ctx, InventoryRequest{
				ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyContent, Wait: true,
			})
		}()

		scopeKey := (InventoryRequest{ProjectID: "p1", Roots: roots}).scopeKey()
		testutil.WaitFor(t, "VerifyContent merged onto active job", func() bool {
			store.Inventory.inventoryMu.Lock()
			defer store.Inventory.inventoryMu.Unlock()
			active := store.Inventory.inventoryJobs[scopeKey]
			return active != nil && active.request.Verify == sourcesnapshot.VerifyContent
		})

		select {
		case err := <-authDone:
			t.Fatalf("VerifyContent waiter returned before pass 1 finished: %v", err)
		default:
		}

		// An eager VerifyStat refresh for the same generation must NOT downgrade VerifyContent.
		testutil.FailErr(t, "eager VerifyStat refresh", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyStat, Wait: false,
		}))
		store.Inventory.inventoryMu.Lock()
		active := store.Inventory.inventoryJobs[scopeKey]
		gotVerify := sourcesnapshot.Verify("")
		if active != nil {
			gotVerify = active.request.Verify
		}
		store.Inventory.inventoryMu.Unlock()
		if gotVerify != sourcesnapshot.VerifyContent {
			t.Fatalf("eager VerifyStat downgraded queued Verify to %q, want VerifyContent", gotVerify)
		}

		// Release pass 1; the job must loop and execute the covering VerifyContent rerun.
		close(releasePass1)
		testutil.FailErr(t, "pass 1 finished", testutil.Receive(t, "pass 1 done", pass1Done))
		testutil.FailErr(t, "VerifyContent waiter finished", testutil.Receive(t, "VerifyContent done", authDone))

		if got := passCount.Load(); got < 2 {
			t.Fatalf("inventory pass count = %d, want >= 2 (stat pass + covering VerifyContent rerun)", got)
		}
		state, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 1)
		testutil.FailErr(t, "inventory state after VerifyContent rerun", err)
		gotHashes := readSnapshotHashes(t, ctx, store, state.SnapshotID)
		wantHash := sourceblob.ContentSHA([]byte("package during\n"))
		if gotHashes["written_during_stat_pass.go"] != wantHash {
			t.Fatalf("written_during_stat_pass.go hash = %q, want %q", gotHashes["written_during_stat_pass.go"], wantHash)
		}
	})

	t.Run("suspension during roots-generation change does not serve stale baseline", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		roots := onDiskRoots(root)
		testutil.FailErr(t, "gen 1 inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Wait: true,
		}))
		gen1State, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 1)
		testutil.FailErr(t, "gen 1 state", err)

		resume, err := store.Inventory.SuspendInventory(ctx, "p1")
		testutil.FailErr(t, "suspend inventory", err)

		if err := store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 2, Roots: roots, Wait: true,
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("EnsureInventory while suspended = %v, want context.Canceled", err)
		}

		writeRootFile(t, root, "gen2.go", "package gen2\n")
		resume()

		testutil.FailErr(t, "gen 2 inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 2, Roots: roots, Wait: true,
		}))
		gen2State, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 2)
		testutil.FailErr(t, "gen 2 state", err)
		if gen2State.CompletedGeneration != 2 {
			t.Fatalf("CompletedGeneration = %d, want 2", gen2State.CompletedGeneration)
		}
		if gen2State.SnapshotID == gen1State.SnapshotID {
			t.Fatalf("gen 2 reused stale gen 1 snapshot %q", gen2State.SnapshotID)
		}
		gotHashes := readSnapshotHashes(t, ctx, store, gen2State.SnapshotID)
		wantHash := sourceblob.ContentSHA([]byte("package gen2\n"))
		if gotHashes["gen2.go"] != wantHash {
			t.Fatalf("gen2.go hash = %q, want %q", gotHashes["gen2.go"], wantHash)
		}
	})
}

func watchDelayed(t testing.TB, root string) {
	t.Helper()
	repochangetest.ControlStream(t, root, repochange.SettleUnproven)
	repochangetest.Watch(t, root)
}

// Complete coverage alone cannot prove that a disk edit has reached the watcher.
func TestAuthoritativeBoundariesDoNotReuseStaleInventoryOnDelayedEvent(t *testing.T) {
	ctx := t.Context()
	store, root := setupCommandWindowStartLedger(t, ctx, watchDelayed, sourcesnapshot.QuietWait)
	roots := onDiskRoots(root)
	beforeState, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 0)
	testutil.FailErr(t, "before state", err)

	edit := func(path, body string) {
		t.Helper()
		before := sourcesnapshot.ChangeToken(snapshotRoots(roots))
		writeRootFile(t, root, path, body)
		if got := sourcesnapshot.ChangeToken(snapshotRoots(roots)); got != before {
			t.Fatalf("ChangeToken moved before delivery of %s: got %q, want %q", path, got, before)
		}
	}
	edit("delayed_start.go", "package delayed // start\n")
	// 1. Command window start (authoritative boundary) must not reuse old inventory.
	window := openTestWindow(t, store, ctx, root, "echo delayed")
	startSnap := window.window.currentStart()
	if startSnap == beforeState.SnapshotID {
		t.Fatalf("command start reused stale snapshot %q despite delayed edit", startSnap)
	}
	assertStartSnapshotFileHash(t, ctx, store, startSnap, "delayed_start.go", "package delayed // start\n")

	// 2. Edit again during the command with ChangeToken still held; close
	// settlement must observe the edit rather than reusing the start inventory.
	edit("delayed_close.go", "package delayed // close\n")
	closeAndSettle(t, ctx, window)
	afterClose, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 0)
	testutil.FailErr(t, "after close state", err)
	if afterClose.SnapshotID == startSnap {
		t.Fatalf("command close reused stale start snapshot %q despite delayed edit", afterClose.SnapshotID)
	}
	assertStartSnapshotFileHash(t, ctx, store, afterClose.SnapshotID, "delayed_close.go", "package delayed // close\n")

	// 3. VerificationState (authoritative boundary) must observe a further
	// delayed edit even when ChangeToken has not moved.
	revBefore, rootDigest := SettledVerificationState(ctx, store.Inventory, root)
	if revBefore == "" || rootDigest == "" {
		t.Fatalf("SettledVerificationState before delayed edit = (%q, %q), want non-empty", revBefore, rootDigest)
	}
	edit("delayed_verify.go", "package delayed // verify\n")
	revAfter, rootDigestAfter := SettledVerificationState(ctx, store.Inventory, root)
	if revAfter == "" || revAfter == revBefore || rootDigestAfter != rootDigest {
		t.Fatalf("SettledVerificationState after delayed edit = (%q, %q), want new revision on %q (before=%q)",
			revAfter, rootDigestAfter, rootDigest, revBefore)
	}

	// 4. Verify ChangeTokenTrusted distinguishes coverage from freshness and
	// that non-forced scheduling-hint reuse is bounded on unproven platforms.
	if !sourcesnapshot.WatcherCoverageComplete(snapshotRoots(roots)) {
		t.Fatal("expected WatcherCoverageComplete to be true for watched root")
	}
	if sourcesnapshot.ChangeTokenTrusted(snapshotRoots(roots)) {
		t.Fatal("ChangeTokenTrusted trusts a watch that cannot prove its delivery")
	}
	now := afterClose.CompletedAt
	store.Inventory.inventoryNow = func() time.Time { return now }
	if !store.Inventory.inventoryStateReusable(afterClose, roots) {
		t.Fatal("expected bounded scheduling-hint reuse within CoverageRevalidationInterval")
	}
	now = afterClose.CompletedAt.Add(repochange.CoverageRevalidationInterval + time.Second)
	if store.Inventory.inventoryStateReusable(afterClose, roots) {
		t.Fatal("an unproven watch reused inventory past CoverageRevalidationInterval")
	}
}

// TestCommandWindowStartMeasuredCost logs real command window start duration
// and timed-wait count on a 500-file tree.
func TestCommandWindowStartMeasuredCost(t *testing.T) {
	ctx := t.Context()
	ledger := openDiskLedger(t)
	store, root := ledger.store, ledger.root
	t.Cleanup(func() { _ = store.Snapshots.Close() })
	store.Commands.startQuietWait = sourcesnapshot.QuietWait

	for i := range 500 {
		writeRootFile(t, root, fmt.Sprintf("pkg_%02d/file_%03d.go", i%20, i), fmt.Sprintf("package pkg%02d\n// file %d\n", i%20, i))
	}
	repochangetest.Watch(t, root)
	forceTestPass(t, store, ctx, root)

	// Measure cold first_open before any prior open, then repeat_open on the same ledger.
	t1 := time.Now()
	w1 := openTestWindow(t, store, ctx, root, "echo first")
	firstOpenDur := time.Since(t1)
	closeAndSettle(t, ctx, w1)

	t2 := time.Now()
	w2 := openTestWindow(t, store, ctx, root, "echo repeat")
	repeatOpenDur := time.Since(t2)
	closeAndSettle(t, ctx, w2)

	// Measure standalone anchorStart on a separate fresh 500-file fixture.
	anchorLedger := openDiskLedger(t)
	anchorStore, anchorRoot := anchorLedger.store, anchorLedger.root
	t.Cleanup(func() { _ = anchorStore.Snapshots.Close() })
	anchorStore.Commands.startQuietWait = sourcesnapshot.QuietWait
	for i := range 500 {
		writeRootFile(t, anchorRoot, fmt.Sprintf("pkg_%02d/file_%03d.go", i%20, i), fmt.Sprintf("package pkg%02d\n// file %d\n", i%20, i))
	}
	repochangetest.Watch(t, anchorRoot)
	forceTestPass(t, anchorStore, ctx, anchorRoot)

	tAnchor := time.Now()
	_, err := anchorStore.Commands.anchorStart(ctx, "p1", onDiskRoots(anchorRoot))
	anchorDur := time.Since(tAnchor)
	testutil.FailErr(t, "anchorStart", err)

	t.Logf("500-file command window start (ordered=%v): first_open=%v repeat_open=%v standalone_anchorStart=%v",
		repochange.PlatformBarrierOrdered, firstOpenDur, repeatOpenDur, anchorDur)
}

// A command's last write belongs to its window whatever the watcher has to say
// about it by then, and whether the window closes or only falls idle.
func TestWindowClaimsTheLastWriteWhateverTheWatcherAnswers(t *testing.T) {
	quiet := func(t testing.TB, root string) {
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		repochangetest.Watch(t, root)
	}
	watchers := map[string]struct {
		watch func(testing.TB, string)
		// turn is what becomes of the watcher after the window opened.
		turn func(ctx context.Context, t testing.TB, root string)
	}{
		"delivers":        {quiet, func(ctx context.Context, _ testing.TB, root string) { deliverWrites(ctx, root, "gen.txt") }},
		"stops settling":  {quiet, func(_ context.Context, t testing.TB, root string) { repochangetest.StallStream(t, root) }},
		"proves no order": {watchDelayed, nil},
		"is closed":       {quiet, func(_ context.Context, _ testing.TB, root string) { repochange.CloseRoot(root) }},
		"never ran":       {nil, nil},
	}
	endings := map[string]func(*testing.T, context.Context, *Store, *OpenCommandWindow){
		"closes": func(t *testing.T, ctx context.Context, _ *Store, window *OpenCommandWindow) {
			closeAndSettle(t, ctx, window)
		},
		"falls idle": func(t *testing.T, ctx context.Context, store *Store, window *OpenCommandWindow) {
			window.ReleaseOpener(ctx)
			testutil.WaitFor(t, "the window falls idle", func() bool {
				open := store.Commands.OpenSessionWindows("p1", "s1")
				return len(open) == 1 && !open[0].Active
			})
		},
	}
	for name, watcher := range watchers {
		for ending, end := range endings {
			t.Run(name+"/"+ending, func(t *testing.T) {
				ctx := t.Context()
				store, root := setupCommandWindowStartLedger(t, ctx, watcher.watch, sourcesnapshot.QuietWait)
				elapsed := make(chan time.Time)
				close(elapsed)
				setWindowTimer(store.Commands, func() <-chan time.Time { return elapsed })
				window := openTestWindow(t, store, ctx, root, "./gen.sh")
				writeRootFile(t, root, "gen.txt", "generated\n")
				if watcher.turn != nil {
					watcher.turn(ctx, t, root)
				}
				end(t, ctx, store, window)
				if effect := newestEffects(t, store, ctx)["gen.txt"]; effect.CommandWindowID != window.ID {
					t.Fatalf("the last write = %+v, want window %s", effect, window.ID)
				}
			})
		}
	}
}

// Without its start a window cannot tell what its command created, so it does
// not call its folder observed.
func TestWindowWithoutItsStartObservedNothing(t *testing.T) {
	ctx := t.Context()
	store, root := setupCommandWindowStartLedger(t, ctx, nil, sourcesnapshot.QuietWait)
	window := openTestWindow(t, store, ctx, root, "./gen.sh")
	window.window.moveStart("a start that is gone")
	writeRootFile(t, root, "gen.txt", "generated\n")
	closeAndSettle(t, ctx, window)
	coverage := window.Coverage()
	stored, err := store.Commands.CommandWindows(ctx, []string{window.ID})
	testutil.FailErr(t, "read the settled window", err)
	for name, folders := range map[string][]FolderCoverage{"result": coverage, "record": stored[window.ID].Coverage} {
		if len(folders) != 1 || folders[0].State != api.SourceWindowCoverageNotObserved || folders[0].Reason != api.SourceWindowGapBaselineIncomplete {
			t.Errorf("%s coverage = %+v, want the folder not observed", name, folders)
		}
	}
}

// Once the watcher has delivered everything, a window's start and end check no
// file's content again, and take no pass at all where its word is proof.
func TestWindowOnASettledWatcherChecksNoFileAgain(t *testing.T) {
	ctx := t.Context()
	store, root := setupCommandWindowStartLedger(t, ctx, func(t testing.TB, root string) {
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		repochangetest.Watch(t, root)
	}, sourcesnapshot.QuietWait)
	proof := sourcesnapshot.ChangeTokenTrusted([]sourcesnapshot.Root{{Path: root}})
	for _, moment := range []string{"start", "end"} {
		req, err := store.Commands.boundaryRequest(ctx, "p1", onDiskRoots(root))
		testutil.FailErr(t, "request at the "+moment, err)
		if req.Force == proof || req.Verify == sourcesnapshot.VerifyContent {
			t.Errorf("%s request = force %v, verify %q, with delivery proven %v", moment, req.Force, req.Verify, proof)
		}
		writeRootFile(t, root, "gen.txt", "generated\n")
		deliverWrites(ctx, root, "gen.txt")
	}
}
